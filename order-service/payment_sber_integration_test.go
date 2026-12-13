package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"example.com/netdosuga/order-service/api"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestSberPaymentDatabase(t *testing.T) {
	t.Run("lost_register_response_status_and_full_refund_use_original_attempt", func(t *testing.T) {
		exporter := tracetest.NewInMemoryExporter()
		tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
		previousProvider, previousPropagation := otel.GetTracerProvider(), otel.GetTextMapPropagator()
		otel.SetTracerProvider(tracerProvider)
		otel.SetTextMapPropagator(propagation.TraceContext{})
		t.Cleanup(func() {
			tracerProvider.Shutdown(context.Background())
			otel.SetTracerProvider(previousProvider)
			otel.SetTextMapPropagator(previousPropagation)
		})
		db := regressionDatabase(t)
		sberTestEnv(t)
		provider, err := newSberProviderFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		bank := provider.(*sberProvider)
		merchant, refundNumber := "", ""
		registerCalls, refundCalls := 0, 0
		bank.client.Transport = sberRoundTrip(func(r *http.Request) (*http.Response, error) {
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			var body any
			switch {
			case strings.HasSuffix(r.URL.Path, "/register.do"):
				registerCalls++
				merchant = request["orderNumber"].(string)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"errorCode":`))}, nil
			case strings.HasSuffix(r.URL.Path, "/getOrderStatusExtended.do"):
				state := 2
				if refundNumber != "" {
					state = 4
				}
				status := sberTestStatus(state)
				status["orderNumber"] = merchant
				if refundNumber != "" {
					status["operations"] = []map[string]any{{"type": "REFUND", "externalRefundId": refundNumber, "amount": 390000, "actionCode": 0}}
				}
				body = status
			case strings.HasSuffix(r.URL.Path, "/refund.do"):
				refundCalls++
				params := request["jsonParams"].(map[string]any)
				refundNumber = params["externalRefundId"].(string)
				body = map[string]any{"errorCode": "0"}
			default:
				t.Errorf("unexpected provider method %s", r.URL.Path)
				body = map[string]any{"errorCode": "5"}
			}
			raw, _ := json.Marshal(body)
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		})
		b := &business{db: db, provider: bank}
		ctx, purchaseSpan := tracerProvider.Tracer("payment-fixture").Start(context.Background(), "order.payment.fixture")
		ctx = context.WithValue(ctx, customerEmailKey{}, "customer@example.com")
		call := func(op, id, body string) (map[string]any, error) {
			return b.command(ctx, &api.ShopRequest{Actor: "customer-demo", Operation: op, Id: id, IdempotencyKey: "sber-control", BodyJson: body}, "customer")
		}
		for _, body := range []string{`{"offer_id":"offer-demo-1","quantity":2}`, `{"offer_id":"offer-demo-2","quantity":1}`} {
			if _, err = call("cart.add", "", body); err != nil {
				t.Fatal(err)
			}
		}
		created, err := call("orders.create", "", `{}`)
		if err != nil {
			t.Fatal(err)
		}
		id := created["order"].(map[string]any)["id"].(string)
		if _, err = call("orders.pay", id, `{}`); err == nil {
			t.Fatal("lost response accepted")
		}
		purchaseSpan.End()
		// A reconstructed service has neither the browser's session nor its email.
		b = &business{db: db, provider: bank}
		if _, err = db.Exec(ctx, "UPDATE business_payment_operations SET next_check_at=now() WHERE order_id=$1", id); err != nil {
			t.Fatal(err)
		}
		if _, err = b.reconcilePaymentOnce(context.Background()); err != nil {
			t.Fatal("status recovery", err)
		}
		paid, err := call("orders.get", id, `{}`)
		if err != nil {
			t.Fatal(err)
		}
		order := paid["order"].(map[string]any)
		if order["status"] != "PAID" || len(order["tickets"].([]map[string]any)) != 3 || registerCalls != 1 {
			t.Fatal("payment not recovered exactly once", order["status"], registerCalls)
		}
		cancelled, err := call("orders.cancel", id, `{}`)
		if err != nil {
			t.Fatal("refund of original payment attempt failed", err)
		}
		if cancelled["order"].(map[string]any)["status"] != "CANCELLED" || refundCalls != 1 {
			t.Fatal("full refund not confirmed", refundCalls)
		}
		if _, err = call("orders.cancel", id, `{}`); err != nil {
			t.Fatal(err)
		}
		var stock, events int
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&stock); err != nil || stock != 100 {
			t.Fatal("refund stock", stock, err)
		}
		if err = db.QueryRow(ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'order_id'=$1 AND payload->>'event_type'='order.paid'", id).Scan(&events); err != nil || events != 1 {
			t.Fatal("paid events", events, err)
		}
		if refundCalls != 1 || registerCalls != 1 || merchant == id || refundNumber == merchant {
			t.Fatal(fmt.Sprintf("operation identities/effects %d/%d", registerCalls, refundCalls))
		}
		b.refreshPaymentMetrics(context.Background())
		spans := exporter.GetSpans()
		linked := false
		for _, child := range spans {
			if child.Name != "payment.sber.getOrderStatusExtended.do" || child.SpanContext.TraceID() != purchaseSpan.SpanContext().TraceID() {
				continue
			}
			for _, parent := range spans {
				if parent.Name == "payment.reconcile" && child.Parent.SpanID() == parent.SpanContext.SpanID() {
					linked = true
				}
			}
		}
		if !linked {
			t.Fatal("restarted reconciliation lost the persisted payment trace")
		}
		t.Logf("trace_id=%s path=payment.reconcile -> payment.sber.getOrderStatusExtended.do persisted_parent=true", purchaseSpan.SpanContext().TraceID())
	})
}

func TestSberRefundRestartDatabase(t *testing.T) {
	t.Run("lost_refund_response_reconstructed_service_confirms_by_status_without_POST", func(t *testing.T) {
		f := newLifecycleFixture(t)
		sberTestEnv(t)
		configured, err := newSberProviderFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		bank := configured.(*sberProvider)
		merchant, refundNumber := "", ""
		registrations, refunds := 0, 0
		wire := sberRoundTrip(func(r *http.Request) (*http.Response, error) {
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			var body any
			switch {
			case strings.HasSuffix(r.URL.Path, "/register.do"):
				registrations++
				merchant = request["orderNumber"].(string)
				body = map[string]any{"errorCode": "0", "orderId": sberTestBankID, "formUrl": "https://ecomtest.sberbank.ru/pp/pay_ru?orderId=" + sberTestBankID}
			case strings.HasSuffix(r.URL.Path, "/getOrderStatusExtended.do"):
				state := 2
				if refundNumber != "" {
					state = 4
				}
				status := sberTestStatus(state)
				status["orderNumber"], status["amount"] = merchant, 150000
				info := status["paymentAmountInfo"].(map[string]any)
				info["approvedAmount"], info["depositedAmount"] = 150000, 150000
				if refundNumber != "" {
					info["refundedAmount"] = 150000
					status["operations"] = []map[string]any{{"type": "REFUND", "externalRefundId": refundNumber, "amount": 150000, "actionCode": 0}}
				}
				body = status
			case strings.HasSuffix(r.URL.Path, "/refund.do"):
				refunds++
				refundNumber = request["jsonParams"].(map[string]any)["externalRefundId"].(string)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"errorCode":`))}, nil
			default:
				t.Fatal("unexpected bank method")
			}
			raw, _ := json.Marshal(body)
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		})
		bank.client.Transport = wire
		f.b.provider = bank
		o := f.checkout("customer-demo")
		id := o["id"].(string)
		f.must("customer-demo", "orders.pay", id, `{}`)
		f.due(id)
		f.step()
		if _, err = f.call("customer-demo", "orders.cancel", id, `{}`); err == nil {
			t.Fatal("lost refund response accepted")
		}
		restarted, err := newSberProviderFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		restarted.(*sberProvider).client.Transport = wire
		f.b = &business{db: f.db, provider: restarted}
		f.due(id)
		f.step()
		order := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		var stock int
		f.db.QueryRow(f.ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&stock)
		if order["status"] != "CANCELLED" || order["refund_id"] != refundNumber || stock != 100 || refunds != 1 || registrations != 1 {
			t.Fatal("bank refund did not reconcile after restart", order["status"], refunds, registrations, stock)
		}
	})
}

func TestSberAttemptHistoryDatabase(t *testing.T) {
	t.Run("second_attempt_refund_preserves_first_reversed_attempt", func(t *testing.T) {
		f := newLifecycleFixture(t)
		sberTestEnv(t)
		configured, err := newSberProviderFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		bank := configured.(*sberProvider)
		merchants := map[string]string{}
		firstMerchant, refundedNumber := "", ""
		registrations, refundPosts := 0, 0
		bank.client.Transport = sberRoundTrip(func(r *http.Request) (*http.Response, error) {
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			var body any
			switch {
			case strings.HasSuffix(r.URL.Path, "/register.do"):
				registrations++
				merchant := request["orderNumber"].(string)
				bankID := sberTestBankID
				if registrations == 1 {
					firstMerchant = merchant
				} else {
					bankID = sberTestRefundID
				}
				merchants[bankID] = merchant
				body = map[string]any{"errorCode": "0", "orderId": bankID, "formUrl": "https://ecomtest.sberbank.ru/pp/pay_ru?orderId=" + bankID}
			case strings.HasSuffix(r.URL.Path, "/getOrderStatusExtended.do"):
				bankID := request["orderId"].(string)
				merchant := merchants[bankID]
				state := 2
				if merchant == firstMerchant {
					state = 3
				} else if refundedNumber != "" {
					state = 4
				}
				status := sberTestStatus(state)
				status["orderNumber"], status["attributes"] = merchant, []map[string]string{{"name": "mdOrder", "value": bankID}}
				if state == 3 {
					status["operations"] = []map[string]any{{"type": "REVERSAL", "amount": 390000, "actionCode": 0}}
				}
				if state == 4 {
					status["operations"] = []map[string]any{{"type": "REFUND", "externalRefundId": refundedNumber, "amount": 390000, "actionCode": 0}}
				}
				body = status
			case strings.HasSuffix(r.URL.Path, "/refund.do"):
				refundPosts++
				if request["orderId"] != sberTestRefundID {
					t.Error("refund selected the earlier reversed payment")
				}
				refundedNumber = request["jsonParams"].(map[string]any)["externalRefundId"].(string)
				body = map[string]any{"errorCode": "0"}
			default:
				t.Fatal("unexpected bank method")
			}
			raw, _ := json.Marshal(body)
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		})
		f.b.provider = bank
		f.must("customer-demo", "cart.add", "", `{"offer_id":"offer-demo-1","quantity":2}`)
		f.must("customer-demo", "cart.add", "", `{"offer_id":"offer-demo-2","quantity":1}`)
		order := f.must("customer-demo", "orders.create", "", `{}`)["order"].(map[string]any)
		id := order["id"].(string)
		f.must("customer-demo", "orders.pay", id, `{}`)
		f.due(id)
		f.step()
		first := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		if first["status"] != "RESERVED" || first["payment"].(map[string]any)["status"] != "CANCELLED" || first["payment"].(map[string]any)["final"] != true {
			t.Fatal("validated Sber reversal did not finish the first attempt without tickets")
		}
		var firstSnapshot string
		if err = f.db.QueryRow(f.ctx, "SELECT to_jsonb(p)::text FROM business_payment_operations p WHERE order_id=$1 AND kind='payment' AND attempt_number=1", id).Scan(&firstSnapshot); err != nil {
			t.Fatal(err)
		}
		f.must("customer-demo", "orders.pay", id, `{}`)
		f.due(id)
		f.step()
		cancelled := f.must("customer-demo", "orders.cancel", id, `{}`)["order"].(map[string]any)
		var afterSnapshot, secondStatus string
		var secondFinal bool
		if err = f.db.QueryRow(f.ctx, "SELECT to_jsonb(p)::text FROM business_payment_operations p WHERE order_id=$1 AND kind='payment' AND attempt_number=1", id).Scan(&afterSnapshot); err != nil {
			t.Fatal(err)
		}
		if err = f.db.QueryRow(f.ctx, "SELECT status,final FROM business_payment_operations WHERE order_id=$1 AND kind='payment' AND attempt_number=2", id).Scan(&secondStatus, &secondFinal); err != nil {
			t.Fatal(err)
		}
		if afterSnapshot != firstSnapshot {
			t.Fatal("refund of second payment rewrote the first final payment attempt")
		}
		if cancelled["status"] != "CANCELLED" || secondStatus != "REFUNDED" || !secondFinal || registrations != 2 || refundPosts != 1 {
			t.Fatal("second payment refund did not complete exactly once")
		}
		t.Log("Sber full reversal permits a new attempt; its refund preserves the earlier final attempt")
	})
}
