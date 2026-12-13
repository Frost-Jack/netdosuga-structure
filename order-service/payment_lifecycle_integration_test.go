package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"example.com/netdosuga/order-service/api"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type lifecycleProvider struct {
	identity                                        providerIdentity
	register, status, cancel                        func(paymentRequest) (paymentResult, error)
	refund                                          func(refundRequest) (paymentResult, error)
	registrations, statuses, refunds, cancellations atomic.Int32
}

func (p *lifecycleProvider) Identity() providerIdentity { return p.identity }
func lifecycleResult(r paymentRequest, state string) paymentResult {
	id := r.ProviderID
	if id == "" {
		id = uuid.NewSHA1(uuid.NameSpaceOID, []byte(r.MerchantNumber)).String()
	}
	return paymentResult{ProviderID: id, MerchantNumber: r.MerchantNumber, AmountCents: r.AmountCents, Currency: "RUB", State: state, Final: state == "SUCCEEDED" || state == "REFUNDED" || state == "CANCELLED"}
}
func (p *lifecycleProvider) Register(_ context.Context, r paymentRequest) (paymentResult, error) {
	p.registrations.Add(1)
	if p.register != nil {
		return p.register(r)
	}
	result := lifecycleResult(r, "PENDING")
	result.PaymentURL = "https://ecomtest.sberbank.ru/pp/pay_ru?orderId=" + result.ProviderID
	return result, nil
}
func (p *lifecycleProvider) Status(_ context.Context, r paymentRequest) (paymentResult, error) {
	p.statuses.Add(1)
	if p.status != nil {
		return p.status(r)
	}
	return lifecycleResult(r, "SUCCEEDED"), nil
}
func (p *lifecycleProvider) Refund(_ context.Context, r refundRequest) (paymentResult, error) {
	p.refunds.Add(1)
	if p.refund != nil {
		return p.refund(r)
	}
	out := lifecycleResult(r.Payment, "REFUNDED")
	out.RefundID = r.RefundNumber
	return out, nil
}
func (p *lifecycleProvider) Cancel(_ context.Context, r paymentRequest) (paymentResult, error) {
	p.cancellations.Add(1)
	if p.cancel != nil {
		return p.cancel(r)
	}
	return lifecycleResult(r, "CANCELLED"), nil
}

type lifecycleFixture struct {
	t   *testing.T
	db  *pgxpool.Pool
	b   *business
	p   *lifecycleProvider
	ctx context.Context
}

func newLifecycleFixture(t *testing.T) *lifecycleFixture {
	p := &lifecycleProvider{identity: providerIdentity{"sber", "test", "fixture-account"}}
	db := regressionDatabase(t)
	return &lifecycleFixture{t: t, db: db, b: &business{db: db, provider: p}, p: p, ctx: context.WithValue(context.Background(), customerEmailKey{}, "buyer@example.com")}
}
func (f *lifecycleFixture) call(actor, op, id, body string) (map[string]any, error) {
	return f.b.command(f.ctx, &api.ShopRequest{Actor: actor, Operation: op, Id: id, IdempotencyKey: uuid.NewString(), BodyJson: body}, actorRole(actor))
}
func (f *lifecycleFixture) must(actor, op, id, body string) map[string]any {
	f.t.Helper()
	out, err := f.call(actor, op, id, body)
	if err != nil {
		f.t.Fatalf("%s: %v", op, err)
	}
	return out
}
func (f *lifecycleFixture) checkout(actor string) map[string]any {
	f.t.Helper()
	f.must(actor, "cart.add", "", `{"offer_id":"offer-demo-1","quantity":1}`)
	return f.must(actor, "orders.create", "", `{}`)["order"].(map[string]any)
}
func (f *lifecycleFixture) due(id string) {
	f.t.Helper()
	if _, err := f.db.Exec(f.ctx, "UPDATE business_payment_operations SET next_check_at=clock_timestamp()-interval '1 second' WHERE order_id=$1 AND NOT final", id); err != nil {
		f.t.Fatal(err)
	}
}
func (f *lifecycleFixture) step() {
	f.t.Helper()
	if _, err := f.b.reconcilePaymentOnce(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}
func (f *lifecycleFixture) paid() map[string]any {
	f.t.Helper()
	o := f.checkout("customer-demo")
	id := o["id"].(string)
	f.must("customer-demo", "orders.pay", id, `{}`)
	f.due(id)
	f.step()
	return f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
}

func TestPaymentLifecycleDatabase(t *testing.T) {
	t.Run("checkout_binds_provider_and_mode_switch_preserves_old_mock", func(t *testing.T) {
		f := newLifecycleFixture(t)
		var mockCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mockCalls.Add(1)
			var in map[string]any
			json.NewDecoder(r.Body).Decode(&in)
			json.NewEncoder(w).Encode(map[string]any{"mock": true, "status": "SUCCEEDED", "order_id": in["order_id"], "amount_cents": in["amount_cents"], "payment_id": "old-mock-payment"})
		}))
		defer server.Close()
		f.b.provider = nil
		f.b.client = server.Client()
		f.b.base = server.URL
		old := f.checkout("customer-demo")
		f.b.provider = f.p
		paid := f.must("customer-demo", "orders.pay", old["id"].(string), `{}`)["order"].(map[string]any)
		if paid["status"] != "PAID" || paid["payment"].(map[string]any)["provider"] != "mock" || mockCalls.Load() != 1 || f.p.registrations.Load() != 0 {
			t.Fatal("mode switch rerouted old mock reservation")
		}
		fresh := f.checkout("customer-demo")
		id := fresh["id"].(string)
		if fresh["payment"].(map[string]any)["provider"] != "sber" || fresh["payment_account_key"] != nil {
			t.Fatal("checkout binding/private fields")
		}
		if _, err := f.call("customer-demo", "orders.pay", id, `{"scenario":"success"}`); err != (problem{400, "SCENARIO_NOT_ALLOWED"}) {
			t.Fatal("bank scenario accepted", err)
		}
		f.must("customer-demo", "orders.pay", id, `{}`)
		owner := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		admin := f.must("admin-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		if owner["payment"].(map[string]any)["form_url"] == nil || admin["payment"].(map[string]any)["form_url"] != nil || owner["reserve_active"] != nil {
			t.Fatal("payment URL/temporary field visibility")
		}
		before := f.p.statuses.Load()
		if _, err := f.call("customer-two", "orders.get", id, `{}`); err != forbidden() || f.p.statuses.Load() != before {
			t.Fatal("cross-owner reconciliation", err)
		}
		f.p = &lifecycleProvider{identity: providerIdentity{"sber", "test", "different-account"}}
		f.b.provider = f.p
		changed := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)["payment"].(map[string]any)
		if changed["status"] != "MANUAL_REVIEW" || changed["form_url"] != nil || f.p.registrations.Load() != 0 || f.p.statuses.Load() != 0 {
			t.Fatal("changed merchant reused stale payment URL")
		}
		f.due(id)
		f.step()
	})
	t.Run("two_replicas_one_registration_and_stable_attempt", func(t *testing.T) {
		f := newLifecycleFixture(t)
		o := f.checkout("customer-demo")
		id := o["id"].(string)
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		f.p.register = func(r paymentRequest) (paymentResult, error) {
			close(started)
			<-release
			return lifecycleResult(r, "PENDING"), nil
		}
		go func() { _, err := f.call("customer-demo", "orders.pay", id, `{}`); done <- err }()
		<-started
		other := &business{db: f.db, provider: f.p}
		result, err := other.command(f.ctx, &api.ShopRequest{Actor: "customer-demo", Operation: "orders.pay", Id: id}, "customer")
		close(release)
		if err != nil {
			t.Fatal(err)
		}
		if err = <-done; err != nil {
			t.Fatal(err)
		}
		if result["order"].(map[string]any)["payment"].(map[string]any)["attempt_number"] != int64(1) || f.p.registrations.Load() != 1 {
			t.Fatal("duplicate active registration")
		}
		f.due(id)
		f.step()
		f.must("customer-demo", "orders.pay", id, `{}`)
		if f.p.registrations.Load() != 1 {
			t.Fatal("paid order re-registered")
		}
	})
	t.Run("late_charge_after_resale_refunds_without_touching_new_reservation", func(t *testing.T) {
		f := newLifecycleFixture(t)
		if _, err := f.db.Exec(f.ctx, "UPDATE business_offers SET capacity=1,available=1 WHERE id='offer-demo-1'"); err != nil {
			t.Fatal(err)
		}
		o := f.checkout("customer-demo")
		id := o["id"].(string)
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		f.p.register = func(r paymentRequest) (paymentResult, error) {
			close(started)
			<-release
			return lifecycleResult(r, "SUCCEEDED"), nil
		}
		go func() { _, err := f.call("customer-demo", "orders.pay", id, `{}`); done <- err }()
		<-started
		if _, err := f.db.Exec(f.ctx, "UPDATE business_orders SET expires_at=now()-interval '1 second' WHERE id=$1", id); err != nil {
			t.Fatal(err)
		}
		if err := f.b.expire(f.ctx); err != nil {
			t.Fatal(err)
		}
		second := f.checkout("customer-two")
		close(release)
		if err := <-done; err != (problem{409, "RESERVATION_EXPIRED"}) {
			t.Fatal("late payment result", err)
		}
		f.due(id)
		f.step()
		first := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		var stock int
		if err := f.db.QueryRow(f.ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&stock); err != nil {
			t.Fatal(err)
		}
		if first["status"] != "EXPIRED" || len(first["tickets"].([]map[string]any)) != 0 || stock != 0 || f.p.refunds.Load() != 1 || second["status"] != "RESERVED" {
			t.Fatal("late compensation touched resold inventory")
		}
		if first["payment"].(map[string]any)["form_url"] != nil {
			t.Fatal("expired payment URL exposed")
		}
	})
	t.Run("payment_confirmed_before_expiry_issues_once", func(t *testing.T) {
		f := newLifecycleFixture(t)
		o := f.paid()
		id := o["id"].(string)
		if _, err := f.db.Exec(f.ctx, "UPDATE business_orders SET expires_at=now()-interval '1 second' WHERE id=$1", id); err != nil {
			t.Fatal(err)
		}
		if err := f.b.expire(f.ctx); err != nil {
			t.Fatal(err)
		}
		after := f.must("customer-demo", "orders.pay", id, `{}`)["order"].(map[string]any)
		if after["status"] != "PAID" || len(after["tickets"].([]map[string]any)) != 1 || f.p.refunds.Load() != 0 || f.p.registrations.Load() != 1 {
			t.Fatal("confirmed payment changed at expiry")
		}
	})
	t.Run("uncertain_refund_reconciles_then_reuses_same_full_refund_number", func(t *testing.T) {
		f := newLifecycleFixture(t)
		o := f.paid()
		id := o["id"].(string)
		ticket := o["tickets"].([]map[string]any)[0]["code"].(string)
		firstNumber := ""
		f.p.refund = func(r refundRequest) (paymentResult, error) {
			if firstNumber == "" {
				firstNumber = r.RefundNumber
				return paymentResult{}, problem{504, "SBER_TIMEOUT"}
			}
			if r.RefundNumber != firstNumber || r.Payment.AmountCents != 150000 {
				t.Error("refund identity changed")
			}
			out := lifecycleResult(r.Payment, "REFUNDED")
			out.RefundID = r.RefundNumber
			return out, nil
		}
		if _, err := f.call("customer-demo", "orders.cancel", id, `{}`); err == nil {
			t.Fatal("uncertain refund accepted")
		}
		if _, err := f.call("vendor-demo", "tickets.redeem", ticket, `{}`); err != (problem{409, "REFUND_PENDING"}) {
			t.Fatal("refund fence missing", err)
		}
		statuses := f.p.statuses.Load()
		f.due(id)
		f.step()
		cancelled := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		if cancelled["status"] != "CANCELLED" || f.p.refunds.Load() != 2 || f.p.statuses.Load() <= statuses {
			t.Fatal("refund did not reconcile/replay safely")
		}
		f.must("customer-demo", "orders.cancel", id, `{}`)
		if f.p.refunds.Load() != 2 {
			t.Fatal("repeated full refund")
		}
	})
	t.Run("bounded_unknown_refunds_enter_manual_review_and_only_read_status", func(t *testing.T) {
		f := newLifecycleFixture(t)
		o := f.paid()
		id := o["id"].(string)
		f.p.refund = func(refundRequest) (paymentResult, error) { return paymentResult{}, problem{504, "SBER_TIMEOUT"} }
		f.call("customer-demo", "orders.cancel", id, `{}`)
		for i := 0; i < 8; i++ {
			f.due(id)
			f.b.reconcilePaymentOnce(f.ctx)
		}
		before := f.p.refunds.Load()
		f.due(id)
		f.b.reconcilePaymentOnce(f.ctx)
		order := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		if order["refund"].(map[string]any)["status"] != "MANUAL_REVIEW" || before != 8 || f.p.refunds.Load() != before {
			t.Fatal("manual refund repeated mutation", before, f.p.refunds.Load())
		}
		f.b.refreshPaymentMetrics(f.ctx)
		rows, err := records(f.ctx, f.db, "SELECT * FROM business_payment_review WHERE order_id=$1", id)
		if err != nil || len(rows) != 1 {
			t.Fatal("operator queue", err)
		}
		for _, key := range []string{"account_key", "form_url", "trace_context", "email"} {
			if _, ok := rows[0][key]; ok {
				t.Fatal("operator queue exposes private field", key)
			}
		}
	})
	t.Run("expired_pending_bank_operation_backs_off_and_still_catches_late_charge", func(t *testing.T) {
		f := newLifecycleFixture(t)
		o := f.checkout("customer-demo")
		id := o["id"].(string)
		f.must("customer-demo", "orders.pay", id, `{}`)
		f.p.status = func(r paymentRequest) (paymentResult, error) { return lifecycleResult(r, "PENDING"), nil }
		f.db.Exec(f.ctx, "UPDATE business_orders SET expires_at=now()-interval '1 second' WHERE id=$1", id)
		f.b.expire(f.ctx)
		for i := 0; i < 8; i++ {
			f.due(id)
			f.step()
		}
		order := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		if order["payment"].(map[string]any)["status"] != "MANUAL_REVIEW" || f.p.registrations.Load() != 1 || f.p.refunds.Load() != 0 {
			t.Fatal("expired processing operation disappeared or repeated")
		}
		f.p.status = nil
		f.due(id)
		f.step()
		f.due(id)
		f.step()
		if f.p.refunds.Load() != 1 {
			t.Fatal("late charge was not compensated")
		}
	})
	t.Run("terminal_refund_invalidates_inflight_payment_status_lease", func(t *testing.T) {
		f := newLifecycleFixture(t)
		o := f.checkout("customer-demo")
		id := o["id"].(string)
		f.must("customer-demo", "orders.pay", id, `{}`)
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		f.p.status = func(r paymentRequest) (paymentResult, error) {
			close(started)
			<-release
			return lifecycleResult(r, "SUCCEEDED"), nil
		}
		f.due(id)
		go func() { _, err := f.call("customer-demo", "orders.get", id, `{}`); done <- err }()
		<-started
		f.p.cancel = func(r paymentRequest) (paymentResult, error) {
			out := lifecycleResult(r, "REFUNDED")
			out.RefundID = uuid.NewString()
			return out, nil
		}
		f.must("customer-demo", "orders.cancel", id, `{}`)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		after := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		if after["status"] != "CANCELLED" || after["payment"].(map[string]any)["status"] != "REFUNDED" || len(after["tickets"].([]map[string]any)) != 0 {
			t.Fatal("stale status resurrected refunded payment")
		}
	})
	t.Run("callback_only_schedules_known_pair_without_provider_HTTP", func(t *testing.T) {
		f := newLifecycleFixture(t)
		o := f.checkout("customer-demo")
		id := o["id"].(string)
		f.must("customer-demo", "orders.pay", id, `{}`)
		var bankID, merchant string
		if err := f.db.QueryRow(f.ctx, "SELECT provider_id,merchant_number FROM business_payment_operations WHERE order_id=$1", id).Scan(&bankID, &merchant); err != nil {
			t.Fatal(err)
		}
		f.db.Exec(f.ctx, "UPDATE business_payment_operations SET next_check_at=now()+interval '1 minute',updated_at=now()-interval '3 seconds' WHERE order_id=$1", id)
		body := fmt.Sprintf(`{"mdOrder":%q,"orderNumber":%q,"operation":"deposited","status":1}`, bankID, merchant)
		result, err := f.b.sberCallback(f.ctx, body)
		if err != nil || result["accepted"] != true || len(result) != 1 {
			t.Fatal("callback response", err)
		}
		if f.p.statuses.Load() != 0 || f.p.refunds.Load() != 0 {
			t.Fatal("callback made provider call")
		}
		var due bool
		if err = f.db.QueryRow(f.ctx, "SELECT next_check_at<=now() FROM business_payment_operations WHERE order_id=$1", id).Scan(&due); err != nil || !due {
			t.Fatal("known callback not scheduled", err)
		}
		unknown := strings.Replace(body, bankID, uuid.NewString(), 1)
		if _, err = f.b.sberCallback(f.ctx, unknown); err != nil {
			t.Fatal(err)
		}
		if _, err = f.b.sberCallback(f.ctx, strings.TrimSuffix(body, "}")+`,"signature":"invalid"}`); err == nil {
			t.Fatal("invented signature accepted")
		}
	})
}

func TestPaymentResultDatabaseRejectsContradictions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*paymentResult)
	}{
		{"amount", func(r *paymentResult) { r.AmountCents-- }}, {"currency", func(r *paymentResult) { r.Currency = "USD" }},
		{"merchant_number", func(r *paymentResult) { r.MerchantNumber = uuid.NewString() }}, {"bank_id", func(r *paymentResult) { r.ProviderID = uuid.NewString() }},
		{"unknown_state", func(r *paymentResult) { r.State = "UNKNOWN_NEW_STATUS" }}, {"nonfinal_success", func(r *paymentResult) { r.Final = false }},
		{"foreign_form_url", func(r *paymentResult) { r.PaymentURL = "https://example.com/charge" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			o := f.checkout("customer-demo")
			id := o["id"].(string)
			f.must("customer-demo", "orders.pay", id, `{}`)
			f.p.status = func(r paymentRequest) (paymentResult, error) {
				out := lifecycleResult(r, "SUCCEEDED")
				tc.change(&out)
				return out, nil
			}
			f.due(id)
			order := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
			if order["status"] != "RESERVED" || len(order["tickets"].([]map[string]any)) != 0 || order["payment"].(map[string]any)["status"] != "MANUAL_REVIEW" || f.p.refunds.Load() != 0 {
				t.Fatal("contradictory provider fact changed financial state")
			}
		})
	}
}

func TestMockRefundStatusRecoveryDatabase(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		paymentFirst bool
	}{
		{"actual_refund_lost_eight_responses_restarts_and_recovers_without_POST", true},
		{"manual_refund_status_recovers_read_only_with_terminal_payment_unchanged", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			var refundPosts atomic.Int32
			var showRefund atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					id := strings.TrimPrefix(r.URL.Path, "/v1/payments/")
					body := map[string]any{"mock": true, "status": "SUCCEEDED", "order_id": id, "amount_cents": 150000, "payment_id": "durable-mock-payment"}
					if showRefund.Load() && refundPosts.Load() > 0 {
						body["refund_id"] = "durable-mock-refund"
					}
					json.NewEncoder(w).Encode(body)
					return
				}
				var in map[string]any
				json.NewDecoder(r.Body).Decode(&in)
				if r.URL.Path == "/v1/refunds" {
					refundPosts.Add(1) // One idempotent provider effect; its response is lost.
					fmt.Fprint(w, `{"mock":`)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"mock": true, "status": "SUCCEEDED", "order_id": in["order_id"], "amount_cents": in["amount_cents"], "payment_id": "durable-mock-payment"})
			}))
			defer server.Close()
			f.b.provider = nil
			f.b.base, f.b.client = server.URL, server.Client()
			order := f.checkout("customer-demo")
			id := order["id"].(string)
			f.must("customer-demo", "orders.pay", id, `{}`)
			f.call("customer-demo", "orders.cancel", id, `{}`)
			for i := 0; i < 7; i++ {
				f.due(id)
				f.b.reconcilePaymentOnce(f.ctx)
			}
			if refundPosts.Load() != 8 {
				t.Fatal("refund retry budget", refundPosts.Load())
			}
			showRefund.Store(true)
			f.b = &business{db: f.db, base: server.URL, client: server.Client()}
			if scenario.paymentFirst {
				// Preserve coverage of the original payment status arriving first.
				if _, err := f.db.Exec(f.ctx, "UPDATE business_payment_operations SET final=false,status='UNKNOWN',next_check_at=now() WHERE order_id=$1", id); err != nil {
					t.Fatal(err)
				}
			} else {
				var paymentStatus, refundStatus string
				var paymentFinal, refundFinal bool
				if err := f.db.QueryRow(f.ctx, "SELECT status,final FROM business_payment_operations WHERE order_id=$1 AND kind='payment'", id).Scan(&paymentStatus, &paymentFinal); err != nil {
					t.Fatal(err)
				}
				if err := f.db.QueryRow(f.ctx, "SELECT status,final FROM business_payment_operations WHERE order_id=$1 AND kind='refund'", id).Scan(&refundStatus, &refundFinal); err != nil {
					t.Fatal(err)
				}
				if paymentStatus != "SUCCEEDED" || !paymentFinal || refundStatus != "MANUAL_REVIEW" || refundFinal {
					t.Fatal("recovery fixture is not terminal payment plus manual refund", paymentStatus, paymentFinal, refundStatus, refundFinal)
				}
				if _, err := f.db.Exec(f.ctx, "UPDATE business_payment_operations SET next_check_at=now() WHERE order_id=$1 AND kind='refund'", id); err != nil {
					t.Fatal(err)
				}
			}
			f.step()
			recovered := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
			var unfinished int
			if err := f.db.QueryRow(f.ctx, "SELECT count(*) FROM business_payment_operations WHERE order_id=$1 AND NOT final", id).Scan(&unfinished); err != nil {
				t.Fatal(err)
			}
			if recovered["status"] != "CANCELLED" || recovered["refund_id"] != "durable-mock-refund" || refundPosts.Load() != 8 || unfinished != 0 {
				t.Fatal("authoritative refund status did not finish payment and refund without another POST", recovered["status"], refundPosts.Load(), unfinished)
			}
			f.must("customer-demo", "orders.cancel", id, `{}`)
			f.step()
			var stock, cancelledEvents, paidEvents int
			if err := f.db.QueryRow(f.ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&stock); err != nil {
				t.Fatal(err)
			}
			if err := f.db.QueryRow(f.ctx, "SELECT count(*) FILTER(WHERE payload->>'event_type'='order.cancelled'),count(*) FILTER(WHERE payload->>'event_type'='order.paid') FROM business_outbox WHERE payload->>'order_id'=$1", id).Scan(&cancelledEvents, &paidEvents); err != nil {
				t.Fatal(err)
			}
			tickets := recovered["tickets"].([]map[string]any)
			if len(tickets) != 1 || tickets[0]["status"] != "REVOKED" || stock != 100 || cancelledEvents != 1 || paidEvents != 1 || refundPosts.Load() != 8 {
				t.Fatal("read-only refund recovery duplicated effects or left a usable ticket", stock, cancelledEvents, paidEvents, refundPosts.Load())
			}
		})
	}
}

func TestPaymentLeaseRecoveryDatabase(t *testing.T) {
	t.Run("expired_lease_second_replica_recovers_and_ignores_late_register_response", func(t *testing.T) {
		f := newLifecycleFixture(t)
		o := f.checkout("customer-demo")
		id := o["id"].(string)
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		f.p.register = func(r paymentRequest) (paymentResult, error) {
			close(started)
			<-release
			return lifecycleResult(r, "PENDING"), nil
		}
		go func() { _, err := f.call("customer-demo", "orders.pay", id, `{}`); done <- err }()
		<-started
		if _, err := f.db.Exec(f.ctx, "UPDATE business_payment_operations SET lease_until=now()-interval '1 second',next_check_at=now() WHERE order_id=$1", id); err != nil {
			t.Fatal(err)
		}
		second := &business{db: f.db, provider: f.p}
		if _, err := second.reconcilePaymentOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		order := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		var paidEvents int
		f.db.QueryRow(f.ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'order_id'=$1 AND payload->>'event_type'='order.paid'", id).Scan(&paidEvents)
		if order["status"] != "PAID" || order["payment"].(map[string]any)["status"] != "SUCCEEDED" || len(order["tickets"].([]map[string]any)) != 1 || f.p.registrations.Load() != 1 || paidEvents != 1 {
			t.Fatal("late response replaced recovered financial result")
		}
	})
}

func TestPaymentMigrationDatabase(t *testing.T) {
	t.Run("schema006_unfinished_intents_and_terminal_mock_orders_keep_identity", func(t *testing.T) {
		db := regressionDatabaseVersion(t, 6)
		ctx := context.Background()
		for _, o := range []struct {
			id, state, payment, refund string
			intent                     bool
		}{
			{"old-reserved", "RESERVED", "", "", false}, {"old-unknown", "RESERVED", "", "", true},
			{"old-refund", "PAID", "existing-payment", "", true}, {"old-cancelled", "CANCELLED", "", "", true},
			{"old-expired", "EXPIRED", "", "", true}, {"old-refunded", "CANCELLED", "old-payment", "old-refund", true},
		} {
			if _, err := db.Exec(ctx, "INSERT INTO business_orders(id,customer_id,status,total_cents,commission_cents,idempotency_key,payment_id,refund_id) VALUES($1,'customer-demo',$2,100,10,$1,NULLIF($3,''),NULLIF($4,''))", o.id, o.state, o.payment, o.refund); err != nil {
				t.Fatal(err)
			}
			if o.intent {
				if _, err := db.Exec(ctx, "INSERT INTO business_payment_attempts(order_id,amount_cents) VALUES($1,100)", o.id); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, err := db.Exec(ctx, "INSERT INTO business_refund_attempts(order_id,attempt_count) VALUES('old-refund',3)"); err != nil {
			t.Fatal(err)
		}
		if err := migrate(ctx, db); err != nil {
			t.Fatal(err)
		}
		var bindings, unknown, refunds, closed int
		if err := db.QueryRow(ctx, "SELECT count(*) FROM business_orders WHERE payment_provider='mock' AND payment_environment='local' AND payment_account_key='mock'").Scan(&bindings); err != nil || bindings != 6 {
			t.Fatal("old bindings", bindings, err)
		}
		db.QueryRow(ctx, "SELECT count(*) FROM business_payment_operations WHERE order_id='old-unknown' AND status='UNKNOWN' AND NOT final AND started").Scan(&unknown)
		db.QueryRow(ctx, "SELECT count(*) FROM business_payment_operations WHERE order_id='old-refund' AND kind='refund' AND status='UNKNOWN' AND NOT final AND started AND uncertain_seen").Scan(&refunds)
		db.QueryRow(ctx, "SELECT count(*) FROM business_payment_operations WHERE order_id IN ('old-expired','old-cancelled','old-refunded') AND final").Scan(&closed)
		if unknown != 1 || refunds != 1 || closed != 3 {
			t.Fatal("upgrade lost unfinished intents or reopened terminal fences", unknown, refunds, closed)
		}
		if err := migrate(ctx, db); err != nil {
			t.Fatal(err)
		}
		bank := &lifecycleProvider{identity: providerIdentity{"sber", "test", "fixture-account"}}
		b := &business{db: db, provider: bank}
		result, err := b.command(ctx, &api.ShopRequest{Actor: "customer-demo", Operation: "orders.get", Id: "old-reserved"}, "customer")
		if err != nil || result["order"].(map[string]any)["payment"].(map[string]any)["provider"] != "mock" || bank.registrations.Load() != 0 || bank.statuses.Load() != 0 {
			t.Fatal("migration routed existing order to bank", err)
		}
	})
}

func TestPaymentCallbackOrderDatabase(t *testing.T) {
	t.Run("duplicate_and_reverse_order_callbacks_never_regress_or_duplicate_paid", func(t *testing.T) {
		f := newLifecycleFixture(t)
		o := f.checkout("customer-demo")
		id := o["id"].(string)
		f.must("customer-demo", "orders.pay", id, `{}`)
		var bankID, merchant string
		f.db.QueryRow(f.ctx, "SELECT provider_id,merchant_number FROM business_payment_operations WHERE order_id=$1", id).Scan(&bankID, &merchant)
		for _, op := range []string{"deposited", "created", "deposited"} {
			body := fmt.Sprintf(`{"mdOrder":%q,"orderNumber":%q,"operation":%q,"status":1}`, bankID, merchant, op)
			if _, err := f.b.sberCallback(f.ctx, body); err != nil {
				t.Fatal(err)
			}
		}
		if f.p.statuses.Load() != 0 {
			t.Fatal("callback issued bank request")
		}
		f.due(id)
		f.step()
		before := f.p.statuses.Load()
		late := fmt.Sprintf(`{"mdOrder":%q,"orderNumber":%q,"operation":"created","status":0}`, bankID, merchant)
		for i := 0; i < 2; i++ {
			if _, err := f.b.sberCallback(f.ctx, late); err != nil {
				t.Fatal(err)
			}
		}
		order := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		var events int
		f.db.QueryRow(f.ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'order_id'=$1 AND payload->>'event_type'='order.paid'", id).Scan(&events)
		if order["status"] != "PAID" || len(order["tickets"].([]map[string]any)) != 1 || events != 1 || f.p.statuses.Load() != before {
			t.Fatal("late callback regressed or duplicated payment")
		}
	})
}

func TestPaymentHistoricalStatusDatabase(t *testing.T) {
	for _, state := range []string{"paid", "refunded", "cancelled_without_charge"} {
		t.Run(state+"_status_survives_provider_change", func(t *testing.T) {
			f := newLifecycleFixture(t)
			var order map[string]any
			expected := "SUCCEEDED"
			if state == "cancelled_without_charge" {
				order = f.checkout("customer-demo")
				id := order["id"].(string)
				f.must("customer-demo", "orders.pay", id, `{}`)
				order = f.must("customer-demo", "orders.cancel", id, `{}`)["order"].(map[string]any)
				expected = "CANCELLED"
			} else {
				order = f.paid()
				if state == "refunded" {
					order = f.must("customer-demo", "orders.cancel", order["id"].(string), `{}`)["order"].(map[string]any)
					expected = "REFUNDED"
				}
			}
			id := order["id"].(string)
			var pending int
			if err := f.db.QueryRow(f.ctx, "SELECT count(*) FROM business_payment_operations WHERE order_id=$1 AND NOT final", id).Scan(&pending); err != nil || pending != 0 {
				t.Fatal("historical fixture has pending work", pending, err)
			}
			beforeRegistrations, beforeStatuses, beforeRefunds := f.p.registrations.Load(), f.p.statuses.Load(), f.p.refunds.Load()
			f.b.provider = nil // Global mode changed to mock; the old merchant is unavailable.
			changed := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
			payment := changed["payment"].(map[string]any)
			if changed["status"] != order["status"] || payment["status"] != expected || payment["final"] != true || payment["form_url"] != nil {
				t.Fatal("configuration change regressed historical financial status", payment["status"], payment["final"])
			}
			if f.p.registrations.Load() != beforeRegistrations || f.p.statuses.Load() != beforeStatuses || f.p.refunds.Load() != beforeRefunds {
				t.Fatal("historical read called unavailable provider")
			}
			if state == "paid" {
				if len(changed["tickets"].([]map[string]any)) != 1 || changed["tickets"].([]map[string]any)[0]["status"] != "VALID" {
					t.Fatal("historical paid ticket hidden or changed")
				}
				pendingCancel := f.must("customer-demo", "orders.cancel", id, `{}`)["order"].(map[string]any)
				if pendingCancel["refund"].(map[string]any)["status"] != "MANUAL_REVIEW" || f.p.refunds.Load() != beforeRefunds {
					t.Fatal("old merchant refund was rerouted")
				}
			}
		})
	}
}
