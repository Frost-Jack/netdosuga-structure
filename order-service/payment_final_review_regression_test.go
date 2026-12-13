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
	"time"
)

func TestPaymentTerminalHistoryDatabase(t *testing.T) {
	for _, state := range []string{"DECLINED", "CANCELLED"} {
		t.Run("cancel_preserves_latest_final_"+state+"_payment_record", func(t *testing.T) {
			f := newLifecycleFixture(t)
			var authorizations, cancellations atomic.Int32
			if state == "DECLINED" {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/cancel") {
						cancellations.Add(1)
						var in struct {
							Amount int64 `json:"amount_cents"`
						}
						json.NewDecoder(r.Body).Decode(&in)
						id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/payments/"), "/cancel")
						json.NewEncoder(w).Encode(map[string]any{"mock": true, "status": "SUCCEEDED", "order_id": id, "amount_cents": in.Amount, "cancelled": true})
						return
					}
					authorizations.Add(1)
					w.WriteHeader(503)
					fmt.Fprint(w, `{"mock":true,"code":"MOCK_PROVIDER_ERROR"}`)
				}))
				defer server.Close()
				f.b.provider = nil
				f.b.base, f.b.client = server.URL, server.Client()
			} else {
				f.p.status = func(r paymentRequest) (paymentResult, error) { return lifecycleResult(r, "CANCELLED"), nil }
			}
			order := f.checkout("customer-demo")
			id := order["id"].(string)
			_, err := f.call("customer-demo", "orders.pay", id, `{}`)
			if state == "DECLINED" {
				if err != (problem{502, "MOCK_FAILED"}) {
					t.Fatal("definite mock decline fixture", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				f.due(id)
				f.step()
			}
			var before, after string
			var actual string
			var final bool
			if err = f.db.QueryRow(f.ctx, "SELECT to_jsonb(p)::text,status,final FROM business_payment_operations p WHERE order_id=$1 AND kind='payment'", id).Scan(&before, &actual, &final); err != nil {
				t.Fatal(err)
			}
			if actual != state || !final {
				t.Fatal("payment fixture is not the expected terminal state", actual, final)
			}
			cancelled := f.must("customer-demo", "orders.cancel", id, `{}`)["order"].(map[string]any)
			f.must("customer-demo", "orders.cancel", id, `{}`)
			if err = f.db.QueryRow(f.ctx, "SELECT to_jsonb(p)::text FROM business_payment_operations p WHERE order_id=$1 AND kind='payment'", id).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if before != after {
				t.Fatal("ordinary cancellation rewrote an already final payment record", state)
			}
			var stock, events int
			if err = f.db.QueryRow(f.ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&stock); err != nil {
				t.Fatal(err)
			}
			if err = f.db.QueryRow(f.ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'order_id'=$1 AND payload->>'event_type'='order.cancelled'", id).Scan(&events); err != nil {
				t.Fatal(err)
			}
			if cancelled["status"] != "CANCELLED" || len(cancelled["tickets"].([]map[string]any)) != 0 || stock != 100 || events != 1 || f.p.refunds.Load() != 0 {
				t.Fatal("no-charge cancellation changed financial or inventory effects", stock, events)
			}
			if state == "DECLINED" && (authorizations.Load() != 1 || cancellations.Load() != 1) {
				t.Fatal("mock cancellation was repeated", authorizations.Load(), cancellations.Load())
			}
		})
	}
}

func fixtureSberCallback(t *testing.T, f *lifecycleFixture, id string) string {
	t.Helper()
	var bankID, merchant string
	if err := f.db.QueryRow(f.ctx, "SELECT provider_id,merchant_number FROM business_payment_operations WHERE order_id=$1 AND kind='payment'", id).Scan(&bankID, &merchant); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"mdOrder":%q,"orderNumber":%q,"operation":"deposited","status":1}`, bankID, merchant)
}

func TestSberCallbackScheduleDatabase(t *testing.T) {
	t.Run("real_pending_registration_schedule_accelerates_once_without_HTTP", func(t *testing.T) {
		f := newLifecycleFixture(t)
		order := f.checkout("customer-demo")
		id := order["id"].(string)
		f.must("customer-demo", "orders.pay", id, `{}`)
		body := fixtureSberCallback(t, f, id)
		var updated, before, after, duplicate time.Time
		if err := f.db.QueryRow(f.ctx, "SELECT updated_at,next_check_at FROM business_payment_operations WHERE order_id=$1 AND kind='payment'", id).Scan(&updated, &before); err != nil {
			t.Fatal(err)
		}
		if before.Sub(updated) != 2*time.Second {
			t.Fatal("registration fixture does not have the live two-second polling schedule")
		}
		if _, err := f.b.sberCallback(f.ctx, body); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRow(f.ctx, "SELECT next_check_at FROM business_payment_operations WHERE order_id=$1 AND kind='payment'", id).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if !after.Before(before) || after.Before(updated.Add(time.Second)) {
			t.Fatal("callback failed to accelerate real pending schedule within its one-second floor")
		}
		if _, err := f.b.sberCallback(f.ctx, body); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRow(f.ctx, "SELECT next_check_at FROM business_payment_operations WHERE order_id=$1 AND kind='payment'", id).Scan(&duplicate); err != nil {
			t.Fatal(err)
		}
		if !after.Equal(duplicate) || f.p.statuses.Load() != 0 || f.p.refunds.Load() != 0 {
			t.Fatal("duplicate callback bypassed scheduling throttle or called provider")
		}
	})
	for _, guard := range []struct {
		name, status string
		retries      int
		final, lease bool
	}{
		{"backoff", "UNKNOWN", 1, false, false}, {"manual", "MANUAL_REVIEW", 0, false, false},
		{"active_lease", "PENDING", 0, false, true}, {"final", "SUCCEEDED", 0, true, false},
	} {
		t.Run(guard.name+"_preserves_schedule_and_provider_silence", func(t *testing.T) {
			f := newLifecycleFixture(t)
			order := f.checkout("customer-demo")
			id := order["id"].(string)
			f.must("customer-demo", "orders.pay", id, `{}`)
			body := fixtureSberCallback(t, f, id)
			if _, err := f.db.Exec(f.ctx, "UPDATE business_payment_operations SET updated_at=now()-interval '3 seconds',next_check_at=now()+interval '1 minute',status=$2,retry_count=$3,final=$4,lease_until=CASE WHEN $5 THEN now()+interval '45 seconds' ELSE NULL END WHERE order_id=$1", id, guard.status, guard.retries, guard.final, guard.lease); err != nil {
				t.Fatal(err)
			}
			var before, after string
			if err := f.db.QueryRow(f.ctx, "SELECT to_jsonb(p)::text FROM business_payment_operations p WHERE order_id=$1", id).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if _, err := f.b.sberCallback(f.ctx, body); err != nil {
				t.Fatal(err)
			}
			if err := f.db.QueryRow(f.ctx, "SELECT to_jsonb(p)::text FROM business_payment_operations p WHERE order_id=$1", id).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if before != after || f.p.statuses.Load() != 0 || f.p.refunds.Load() != 0 {
				t.Fatal("callback bypassed operation guard", guard.name)
			}
		})
	}
}

func TestReservationExpiryOfferLockDatabase(t *testing.T) {
	t.Run("locked_offer_does_not_block_independent_expired_reserve", func(t *testing.T) {
		db := regressionDatabase(t)
		ctx := context.Background()
		for i, id := range []string{"locked-offer-expiry", "independent-expiry"} {
			offer := fmt.Sprintf("offer-demo-%d", i+1)
			if _, err := db.Exec(ctx, "INSERT INTO business_orders(id,customer_id,status,total_cents,commission_cents,idempotency_key,expires_at) VALUES($1,'customer-demo','RESERVED',100,10,$1,now()-($2::int * interval '1 minute'))", id, 2-i); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(ctx, "INSERT INTO business_items VALUES($1,$2,'vendor-demo','Expiry lock fixture',1,100,100,10)", id, offer); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(ctx, "UPDATE business_offers SET capacity=1,available=0 WHERE id=$1", offer); err != nil {
				t.Fatal(err)
			}
		}
		lock, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Rollback(ctx)
		if _, err = lock.Exec(ctx, "SELECT id FROM business_offers WHERE id='offer-demo-1' FOR UPDATE"); err != nil {
			t.Fatal(err)
		}
		b := &business{db: db}
		if err = b.expire(ctx); err == nil {
			t.Fatal("locked expiry did not report its diagnostic failure")
		}
		var first, second string
		var firstStock, secondStock, events int
		if err = db.QueryRow(ctx, "SELECT status FROM business_orders WHERE id='locked-offer-expiry'").Scan(&first); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT status FROM business_orders WHERE id='independent-expiry'").Scan(&second); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&firstStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-2'").Scan(&secondStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'event_type'='order.expired'").Scan(&events); err != nil {
			t.Fatal(err)
		}
		if first != "RESERVED" || second != "EXPIRED" || firstStock != 0 || secondStock != 1 || events != 1 {
			t.Fatal("one inventory lock blocked independent expiry or partially released locked reserve", first, second, firstStock, secondStock, events)
		}
		if err = b.expire(ctx); err == nil {
			t.Fatal("still locked expiry lost its diagnostic failure")
		}
		if err = lock.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err = b.expire(ctx); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT sum(available) FROM business_offers WHERE id IN ('offer-demo-1','offer-demo-2')").Scan(&firstStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'event_type'='order.expired'").Scan(&events); err != nil {
			t.Fatal(err)
		}
		if firstStock != 2 || events != 2 {
			t.Fatal("locked expiry failed to catch up exactly once", firstStock, events)
		}
	})
}

func TestOfferNumericDatabase(t *testing.T) {
	t.Run("null_capacity_is_rejected_without_stock_change_and_integer_zero_remains_valid", func(t *testing.T) {
		f := newLifecycleFixture(t)
		var capacity, available int
		if err := f.db.QueryRow(f.ctx, "SELECT capacity,available FROM business_offers WHERE id='offer-demo-1'").Scan(&capacity, &available); err != nil {
			t.Fatal(err)
		}
		body := `{"title":"Capacity fixture","description":"Capacity fixture description","city":"Fixture city","category":"Fixture category","price_cents":150000,"capacity":null}`
		if _, err := f.call("vendor-demo", "offers.update", "offer-demo-1", body); err != (problem{400, "INVALID_AMOUNT_OR_CAPACITY"}) {
			t.Error("null capacity was not rejected as a noninteger", err)
		}
		var afterCapacity, afterAvailable int
		if err := f.db.QueryRow(f.ctx, "SELECT capacity,available FROM business_offers WHERE id='offer-demo-1'").Scan(&afterCapacity, &afterAvailable); err != nil {
			t.Fatal(err)
		}
		if afterCapacity != capacity || afterAvailable != available {
			t.Error("null capacity changed persisted capacity or inventory", afterCapacity, afterAvailable)
		}
		valid := strings.Replace(body, `"capacity":null`, `"capacity":0`, 1)
		if _, err := f.call("vendor-demo", "offers.update", "offer-demo-1", valid); err != nil {
			t.Fatal("valid integer zero was rejected with no occupied seats", err)
		}
		if err := f.db.QueryRow(f.ctx, "SELECT capacity,available FROM business_offers WHERE id='offer-demo-1'").Scan(&afterCapacity, &afterAvailable); err != nil {
			t.Fatal(err)
		}
		if afterCapacity != 0 || afterAvailable != 0 {
			t.Fatal("integer zero did not remain a valid capacity with no occupied seats")
		}
	})
}
