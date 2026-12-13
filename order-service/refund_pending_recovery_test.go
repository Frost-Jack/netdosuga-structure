package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSberRefundUnresolvedStatusDatabase(t *testing.T) {
	for _, scenario := range []struct{ name, mode string }{
		{"stale_created_and_processing_reach_manual_then_read_only_refund_confirmation", "pending"},
		{"nonfinal_declined_reaches_manual_then_read_only_refund_confirmation", "declined"},
		{"alternating_errors_and_stale_pending_reach_manual_then_read_only_refund_confirmation", "mixed"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			sberTestEnv(t)
			configured, err := newSberProviderFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			bank := configured.(*sberProvider)
			merchant, refundNumber := "", ""
			registrations, refundPosts, recoveryChecks := 0, 0, 0
			showRefund := false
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
				case strings.HasSuffix(r.URL.Path, "/refund.do"):
					refundPosts++
					refundNumber = request["jsonParams"].(map[string]any)["externalRefundId"].(string)
					return nil, context.DeadlineExceeded // Effect may exist; its response was lost.
				case strings.HasSuffix(r.URL.Path, "/getOrderStatusExtended.do"):
					state := 2
					if showRefund {
						state = 4
					} else if refundPosts > 0 {
						recoveryChecks++
						if scenario.mode == "mixed" && recoveryChecks%2 == 1 {
							return nil, context.DeadlineExceeded
						}
						state = 0
						if recoveryChecks%2 == 0 {
							state = 5
						}
						if scenario.mode == "declined" {
							state = 6
						}
					}
					status := sberTestStatus(state)
					status["orderNumber"], status["amount"] = merchant, 150000
					info := status["paymentAmountInfo"].(map[string]any)
					if state == 2 || state == 4 {
						info["approvedAmount"], info["depositedAmount"] = 150000, 150000
					}
					if state == 4 {
						info["refundedAmount"] = 150000
						status["operations"] = []map[string]any{{"type": "REFUND", "externalRefundId": refundNumber, "amount": 150000, "actionCode": 0}}
					}
					body = status
				default:
					t.Fatal("unexpected bank method")
				}
				raw, _ := json.Marshal(body)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})
			bank.client.Transport = wire
			f.b.provider = bank
			order := f.checkout("customer-demo")
			id := order["id"].(string)

			f.must("customer-demo", "orders.pay", id, `{}`)
			f.due(id)
			f.step()
			paid := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
			if paid["status"] != "PAID" || len(paid["tickets"].([]map[string]any)) != 1 {
				t.Fatal("fixture did not establish the paid local order before refund")
			}
			if _, err = f.call("customer-demo", "orders.cancel", id, `{}`); err != (problem{504, "SBER_TIMEOUT"}) {
				t.Fatal("lost refund fixture", err)
			}
			var status string
			var retries int
			for i := 0; i < 10; i++ {
				f.due(id)
				f.b.reconcilePaymentOnce(context.Background())
				if err = f.db.QueryRow(f.ctx, "SELECT status,retry_count FROM business_payment_operations WHERE order_id=$1 AND kind='refund'", id).Scan(&status, &retries); err != nil {
					t.Fatal(err)
				}
				if status == "MANUAL_REVIEW" {
					break
				}
			}
			if status != "MANUAL_REVIEW" || retries != 8 || recoveryChecks != 7 {
				t.Fatal("unconfirmed paid refund reset its uncertainty budget", status, retries)
			}
			var next, updated time.Time
			if err = f.db.QueryRow(f.ctx, "SELECT next_check_at,updated_at FROM business_payment_operations WHERE order_id=$1 AND kind='refund'", id).Scan(&next, &updated); err != nil {
				t.Fatal(err)
			}
			if next.Sub(updated) < time.Minute {
				t.Fatal("manual refund remained on the normal two-second polling schedule")
			}
			pending := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
			tickets := pending["tickets"].([]map[string]any)
			if pending["status"] != "PAID" || len(tickets) != 1 || tickets[0]["status"] != "VALID" {
				t.Fatal("unconfirmed refund regressed the paid order or changed ticket state")
			}
			if _, err = f.call("vendor-demo", "tickets.redeem", tickets[0]["code"].(string), `{}`); err != (problem{409, "REFUND_PENDING"}) {
				t.Fatal("uncertain refund did not fence redemption", err)
			}
			for i := 0; i < 3; i++ {
				f.due(id)
				f.b.reconcilePaymentOnce(context.Background())
			}
			var uncertain bool
			if err = f.db.QueryRow(f.ctx, "SELECT status,retry_count,uncertain_seen FROM business_payment_operations WHERE order_id=$1 AND kind='refund'", id).Scan(&status, &retries, &uncertain); err != nil {
				t.Fatal(err)
			}
			if status != "MANUAL_REVIEW" || retries < 8 || !uncertain {
				t.Fatal("stale status erased manual review or uncertainty history", status, retries, uncertain)
			}
			if refundPosts != 1 || registrations != 1 {
				t.Fatal("stale/manual status repeated financial mutation", refundPosts, registrations)
			}
			showRefund = true
			restarted, err := newSberProviderFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			restarted.(*sberProvider).client.Transport = wire
			f.b = &business{db: f.db, provider: restarted}
			f.due(id)
			f.step()
			f.step()
			recovered := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
			var stock, events, unfinished int
			if err = f.db.QueryRow(f.ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&stock); err != nil {
				t.Fatal(err)
			}
			if err = f.db.QueryRow(f.ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'order_id'=$1 AND payload->>'event_type'='order.cancelled'", id).Scan(&events); err != nil {
				t.Fatal(err)
			}
			if err = f.db.QueryRow(f.ctx, "SELECT count(*) FROM business_payment_operations WHERE order_id=$1 AND NOT final", id).Scan(&unfinished); err != nil {
				t.Fatal(err)
			}
			if recovered["status"] != "CANCELLED" || recovered["refund"].(map[string]any)["status"] != "REFUNDED" || recovered["tickets"].([]map[string]any)[0]["status"] != "REVOKED" || stock != 100 || events != 1 || unfinished != 0 || refundPosts != 1 {
				t.Fatal("later authoritative full refund did not settle once without another POST", stock, events, unfinished, refundPosts)
			}
		})
	}
}
