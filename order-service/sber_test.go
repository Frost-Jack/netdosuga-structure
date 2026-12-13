package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const sberTestBankID = "a67b0ced-c9a4-4cfb-bce3-b9595afaafc1"
const sberTestAttemptID = "e2574f17-8532-4f15-92d9-029cb05adbbd"
const sberTestRefundID = "eccbf087-f159-4d69-b31d-00bec75c0474"

func sberTestEnv(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{
		"SBER_USERNAME": "fixture_merchant", "SBER_PASSWORD": "fixture-password", "SBER_TERMINAL_ID": "20235777", "SBER_RETURN_URL": "http://127.0.0.1:8080/?payment_return=1", "SBER_CA_FILE": "", "SBER_HTTP_TIMEOUT": "",
	} {
		t.Setenv(key, value)
	}
}

func sberTestRequest(p *sberProvider) paymentRequest {
	return paymentRequest{OrderID: "shop-order", AttemptID: sberTestAttemptID, MerchantNumber: sberTestAttemptID, AccountKey: p.Identity().AccountKey, Email: "customer@example.com", AmountCents: 390000, Currency: "RUB", ExpiresAt: time.Now().Add(15 * time.Minute)}
}

func sberTestProvider(t *testing.T, handler http.HandlerFunc) *sberProvider {
	t.Helper()
	sberTestEnv(t)
	provider, err := newSberProviderFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	p := provider.(*sberProvider)
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	transport := p.client.Transport.(*http.Transport)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport.TLSClientConfig.RootCAs = roots
	// The certificate covers example.com. Retain the immutable bank URL and Host.
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	return p
}

func sberTestStatus(state int) map[string]any {
	info := map[string]any{"approvedAmount": 390000, "depositedAmount": 390000, "refundedAmount": 0, "paymentState": "DEPOSITED"}
	if state == 0 || state == 5 || state == 6 {
		info = map[string]any{"approvedAmount": 0, "depositedAmount": 0, "refundedAmount": 0, "paymentState": "CREATED"}
	}
	if state == 4 {
		info["refundedAmount"], info["paymentState"] = 390000, "REFUNDED"
	}
	if state == 3 {
		info["paymentState"] = "REVERSED"
	}
	return map[string]any{"errorCode": "0", "orderNumber": sberTestAttemptID, "orderStatus": state, "actionCode": 0, "amount": 390000, "currency": "643", "terminalId": "20235777", "attributes": []map[string]string{{"name": "mdOrder", "value": sberTestBankID}}, "paymentAmountInfo": info}
}

func sberWriteJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

func TestSberConfigurationFailsClosed(t *testing.T) {
	for _, key := range []string{"SBER_USERNAME", "SBER_PASSWORD", "SBER_TERMINAL_ID", "SBER_RETURN_URL"} {
		t.Run("missing_"+key, func(t *testing.T) {
			sberTestEnv(t)
			t.Setenv(key, "")
			if _, err := newSberProviderFromEnv(); err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "fixture-password") {
				t.Fatalf("unsafe or missing configuration error: %v", err)
			}
		})
	}
	for _, test := range []struct{ key, value string }{
		{"SBER_USERNAME", "merchant.example"}, {"SBER_PASSWORD", strings.Repeat("a", 37)}, {"SBER_TERMINAL_ID", strings.Repeat("7", 11)},
		{"SBER_RETURN_URL", "javascript:alert(1)"}, {"SBER_RETURN_URL", "https://user:secret@example.com/"}, {"SBER_RETURN_URL", "https://example.com/#fragment"}, {"SBER_RETURN_URL", "https://%zz"}, {"SBER_RETURN_URL", "http://public.example/"}, {"SBER_RETURN_URL", "https://example.com/" + strings.Repeat("a", 2048)},
		{"SBER_HTTP_TIMEOUT", "unbounded"}, {"SBER_HTTP_TIMEOUT", "0s"}, {"SBER_HTTP_TIMEOUT", "11s"}, {"SBER_CA_FILE", "absent-ca-fixture.pem"},
	} {
		t.Run(test.key+"_invalid_"+test.value[:1], func(t *testing.T) {
			sberTestEnv(t)
			t.Setenv(test.key, test.value)
			if _, err := newSberProviderFromEnv(); err == nil || !strings.Contains(err.Error(), test.key) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("unsafe or missing configuration error: %v", err)
			}
		})
	}
	sberTestEnv(t)
	path := filepath.Join(t.TempDir(), "untrusted.pem")
	if err := os.WriteFile(path, []byte("not a certificate"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SBER_CA_FILE", path)
	if _, err := newSberProviderFromEnv(); err == nil {
		t.Fatal("invalid CA accepted")
	}
}

func TestSberIdentityAndClientPolicy(t *testing.T) {
	sberTestEnv(t)
	t.Setenv("SBER_HTTP_TIMEOUT", "3s")
	provider, err := newSberProviderFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	p := provider.(*sberProvider)
	transport := p.client.Transport.(*http.Transport)
	if p.Identity().Provider != "sber" || p.Identity().Environment != "test" || len(p.Identity().AccountKey) != 64 || transport.TLSClientConfig.InsecureSkipVerify || transport.TLSClientConfig.MinVersion != tls.VersionTLS12 || p.client.Timeout != 3*time.Second || p.client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("unsafe provider identity or client policy")
	}
	t.Setenv("SBER_PASSWORD", "rotated-fixture-password")
	rotated, _ := newSberProviderFromEnv()
	if rotated.Identity() != provider.Identity() {
		t.Fatal("password rotation changed payment namespace")
	}
	t.Setenv("SBER_TERMINAL_ID", "20235778")
	changed, _ := newSberProviderFromEnv()
	if changed.Identity() == provider.Identity() {
		t.Fatal("different terminal shares payment namespace")
	}
}

func TestSberRegisterWireContract(t *testing.T) {
	var calls atomic.Int32
	p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.Host != "ecomtest.sberbank.ru" || r.URL.Path != "/ecomm/gw/partner/api/v1/register.do" || r.Header.Get("Authorization") != "" || r.Header.Get("Baggage") != "" || r.Header.Get("Tracestate") != "" || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			t.Error("bank request violated wire contract")
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 8 || body["userName"] != "fixture_merchant" || body["password"] != "fixture-password" || body["orderNumber"] != sberTestAttemptID || body["amount"] != float64(390000) || body["currency"] != "643" || body["email"] != "customer@example.com" || body["returnUrl"] != "http://127.0.0.1:8080/?payment_return=1" {
			t.Error("bank registration values differ from persisted server values")
		}
		seconds, ok := body["sessionTimeoutSecs"].(float64)
		if !ok || seconds <= 0 || seconds > 900 {
			t.Error("bank link exceeded the reservation")
		}
		sberWriteJSON(w, map[string]string{"errorCode": "0", "orderId": sberTestBankID, "formUrl": "https://ecomtest.sberbank.ru/pp/pay_ru?orderId=" + sberTestBankID})
	})
	member, _ := baggage.NewMember("private", "must-not-reach-bank")
	bag, _ := baggage.New(member)
	result, err := p.Register(baggage.ContextWithBaggage(context.Background(), bag), sberTestRequest(p))
	if err != nil || result.State != "PENDING" || result.Final || result.ProviderID != sberTestBankID || !validSberPaymentURL(result.PaymentURL, sberTestBankID) || calls.Load() != 1 {
		t.Fatalf("registration must only create a pending payment: state=%s final=%v error=%v", result.State, result.Final, err)
	}
}

func TestSberRegistrationDuplicateRecoversByMerchantNumber(t *testing.T) {
	var calls atomic.Int32
	p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if strings.HasSuffix(r.URL.Path, "/register.do") {
			sberWriteJSON(w, map[string]string{"errorCode": "1"})
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["orderNumber"] != sberTestAttemptID || body["orderId"] != nil || r.URL.Path != "/ecomm/gw/partner/api/v1/getOrderStatusExtended.do" {
			t.Error("recovery did not use exactly the stable merchant number")
		}
		sberWriteJSON(w, sberTestStatus(0))
	})
	result, err := p.Register(context.Background(), sberTestRequest(p))
	if err != nil || calls.Load() != 2 || result.ProviderID != sberTestBankID || result.PaymentURL != "" || result.State != "PENDING" {
		t.Fatalf("registration recovery failed: state=%s final=%v error=%v", result.State, result.Final, err)
	}
}

func TestSberRequestValidationDoesNotSend(t *testing.T) {
	var calls atomic.Int32
	p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) })
	for _, mutate := range []func(*paymentRequest){
		func(r *paymentRequest) { r.AccountKey = "another-account" }, func(r *paymentRequest) { r.OrderID = "" }, func(r *paymentRequest) { r.AttemptID = "invalid" }, func(r *paymentRequest) { r.MerchantNumber = "other-attempt" }, func(r *paymentRequest) { r.Currency = "USD" }, func(r *paymentRequest) { r.AmountCents = 0 }, func(r *paymentRequest) { r.AmountCents = sberMaxAmount + 1 }, func(r *paymentRequest) { r.ProviderID = "invalid" }, func(r *paymentRequest) { r.RefundNumber = "invalid" },
	} {
		request := sberTestRequest(p)
		mutate(&request)
		if result, err := p.Status(context.Background(), request); err == nil || result.Final || result.State != "UNKNOWN" {
			t.Fatal("invalid payment identity sent to bank")
		}
	}
	for _, mutate := range []func(*paymentRequest){func(r *paymentRequest) { r.Email = "invalid" }, func(r *paymentRequest) { r.Email = "Customer <customer@example.com>" }, func(r *paymentRequest) { r.Email = strings.Repeat("c", 120) + "@example.com" }, func(r *paymentRequest) { r.ExpiresAt = time.Unix(0, 0) }, func(r *paymentRequest) { r.ExpiresAt = time.Now().Add(time.Hour) }, func(r *paymentRequest) { r.AccountKey = "other" }} {
		request := sberTestRequest(p)
		mutate(&request)
		if _, err := p.Register(context.Background(), request); err == nil {
			t.Fatal("invalid registration accepted")
		}
	}
	if _, err := p.Refund(context.Background(), refundRequest{Payment: sberTestRequest(p), RefundNumber: "invalid"}); err == nil || calls.Load() != 0 {
		t.Fatal("invalid refund sent to bank")
	}
}

func TestSberStatusFinancialContract(t *testing.T) {
	for _, state := range []int{0, 2, 4, 5, 6} {
		t.Run(fmt.Sprint(state), func(t *testing.T) {
			p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if body["orderId"] != sberTestBankID || body["orderNumber"] != nil {
					t.Error("status must use exactly the saved bank ID")
				}
				sberWriteJSON(w, sberTestStatus(state))
			})
			request := sberTestRequest(p)
			request.ProviderID = sberTestBankID
			result, err := p.Status(context.Background(), request)
			want := map[int]string{0: "PENDING", 2: "SUCCEEDED", 4: "REFUNDED", 5: "PENDING", 6: "DECLINED"}[state]
			if err != nil || result.State != want || result.Final != (state == 2 || state == 4) {
				t.Fatalf("unproven financial transition: state=%s final=%v error=%v", result.State, result.Final, err)
			}
		})
	}
	for _, test := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"amount", func(v map[string]any) { v["amount"] = 389999 }}, {"missing_amount", func(v map[string]any) { delete(v, "amount") }}, {"currency", func(v map[string]any) { v["currency"] = "978" }}, {"merchant", func(v map[string]any) { v["orderNumber"] = sberTestRefundID }}, {"bank_id", func(v map[string]any) {
			v["attributes"] = []map[string]string{{"name": "mdOrder", "value": sberTestRefundID}}
		}}, {"missing_bank_id", func(v map[string]any) { delete(v, "attributes") }}, {"duplicate_bank_id", func(v map[string]any) {
			v["attributes"] = []map[string]string{{"name": "mdOrder", "value": sberTestBankID}, {"name": "mdOrder", "value": sberTestBankID}}
		}},
		{"duplicate_empty_bank_id", func(v map[string]any) {
			v["attributes"] = []map[string]string{{"name": "mdOrder", "value": ""}, {"name": "mdOrder", "value": sberTestBankID}}
		}}, {"contradictory_top_bank_id", func(v map[string]any) { v["orderId"] = sberTestRefundID }}, {"empty_top_bank_id", func(v map[string]any) { v["orderId"] = "" }}, {"case_conflict", func(v map[string]any) { v["Amount"] = 390000 }},
		{"terminal", func(v map[string]any) { v["terminalId"] = "20235778" }}, {"missing_terminal", func(v map[string]any) { delete(v, "terminalId") }}, {"status", func(v map[string]any) { v["orderStatus"] = 9 }}, {"two_stage", func(v map[string]any) { v["orderStatus"] = 1 }}, {"missing_status", func(v map[string]any) { delete(v, "orderStatus") }}, {"action", func(v map[string]any) { v["actionCode"] = 12 }}, {"missing_action", func(v map[string]any) { delete(v, "actionCode") }}, {"missing_info", func(v map[string]any) { delete(v, "paymentAmountInfo") }},
		{"approved", func(v map[string]any) { v["paymentAmountInfo"].(map[string]any)["approvedAmount"] = 389999 }}, {"negative", func(v map[string]any) { v["paymentAmountInfo"].(map[string]any)["approvedAmount"] = -1 }}, {"zero_deposit", func(v map[string]any) { v["paymentAmountInfo"].(map[string]any)["depositedAmount"] = 0 }}, {"partial_refund", func(v map[string]any) { v["paymentAmountInfo"].(map[string]any)["refundedAmount"] = 1 }}, {"payment_state", func(v map[string]any) { v["paymentAmountInfo"].(map[string]any)["paymentState"] = "APPROVED" }},
		{"pending_with_money", func(v map[string]any) { v["orderStatus"] = 0 }},
		{"paid_with_refund_operation", func(v map[string]any) {
			v["operations"] = []map[string]any{{"type": "REFUND", "amount": 390000, "actionCode": 0, "externalRefundId": sberTestRefundID}}
		}}, {"paid_with_reversal_operation", func(v map[string]any) {
			v["operations"] = []map[string]any{{"type": "REVERSAL", "amount": 390000, "actionCode": 0}}
		}}, {"partial_authorization", func(v map[string]any) {
			v["operations"] = []map[string]any{{"type": "AUTHORIZATION", "amount": 389999, "actionCode": 0}}
		}}, {"unknown_operation", func(v map[string]any) {
			v["operations"] = []map[string]any{{"type": "NEW_UNCONFIRMED_OPERATION", "amount": 390000, "actionCode": 0}}
		}}, {"missing_operation_amount", func(v map[string]any) { v["operations"] = []map[string]any{{"type": "AUTHORIZATION", "actionCode": 0}} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				value := sberTestStatus(2)
				test.mutate(value)
				sberWriteJSON(w, value)
			})
			request := sberTestRequest(p)
			request.ProviderID = sberTestBankID
			result, err := p.Status(context.Background(), request)
			if err == nil || result.Final || result.State != "UNKNOWN" {
				t.Fatalf("untrusted financial data accepted: state=%s final=%v error=%v", result.State, result.Final, err)
			}
		})
	}
	for _, state := range []int{0, 2} {
		t.Run(fmt.Sprintf("optional_fields_%d", state), func(t *testing.T) {
			p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				value := sberTestStatus(state)
				if state == 0 {
					delete(value, "paymentAmountInfo")
					delete(value, "terminalId")
				} else {
					delete(value["paymentAmountInfo"].(map[string]any), "depositedAmount")
				}
				sberWriteJSON(w, value)
			})
			if _, err := p.Status(context.Background(), sberTestRequest(p)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSberRefundIdempotencyAndAuthoritativeConfirmation(t *testing.T) {
	var steps atomic.Int32
	p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		step := steps.Add(1)
		if step == 2 {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			params, _ := body["jsonParams"].(map[string]any)
			if r.URL.Path != "/ecomm/gw/partner/api/v1/refund.do" || body["orderId"] != sberTestBankID || body["amount"] != float64(390000) || params["externalRefundId"] != sberTestRefundID {
				t.Error("refund used mutable identity or amount")
			}
			sberWriteJSON(w, map[string]string{"errorCode": "0"})
			return
		}
		state := 2
		if step >= 3 {
			state = 4
		}
		value := sberTestStatus(state)
		if state == 4 {
			value["operations"] = []map[string]any{{"type": "REFUND", "amount": 390000, "actionCode": 0, "externalRefundId": sberTestRefundID}}
		}
		sberWriteJSON(w, value)
	})
	request := refundRequest{Payment: sberTestRequest(p), RefundNumber: sberTestRefundID}
	for i := 0; i < 2; i++ {
		result, err := p.Refund(context.Background(), request)
		if err != nil || result.State != "REFUNDED" || !result.Final || result.RefundID != sberTestRefundID {
			t.Fatalf("refund not proved: state=%s final=%v error=%v", result.State, result.Final, err)
		}
	}
	if steps.Load() != 4 {
		t.Fatal("repeat refund performed a second mutation")
	}
}

func TestSberRefundContradictionsAndPendingResult(t *testing.T) {
	for _, scenario := range []string{"unknown_initial", "not_paid", "rejected", "unconfirmed", "wrong_refund_id", "partial", "missing_operation", "duplicate_refund", "unknown_post"} {
		t.Run(scenario, func(t *testing.T) {
			var step atomic.Int32
			p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				n := step.Add(1)
				if n == 1 {
					state := 2
					if scenario == "unknown_initial" {
						state = 9
					}
					if scenario == "not_paid" {
						state = 0
					}
					sberWriteJSON(w, sberTestStatus(state))
					return
				}
				if n == 2 {
					code := "0"
					if scenario == "rejected" {
						code = "7"
					}
					sberWriteJSON(w, map[string]string{"errorCode": code})
					return
				}
				value := sberTestStatus(4)
				switch scenario {
				case "unconfirmed":
					value = sberTestStatus(2)
				case "unknown_post":
					value = sberTestStatus(9)
				case "wrong_refund_id":
					value["operations"] = []map[string]any{{"type": "REFUND", "amount": 390000, "actionCode": 0, "externalRefundId": sberTestAttemptID}}
				case "partial":
					value["paymentAmountInfo"].(map[string]any)["refundedAmount"] = 389999
				case "missing_operation":
					value["operations"] = []map[string]any{{"type": "AUTHORIZATION", "amount": 390000, "actionCode": 0}}
				case "duplicate_refund":
					value["operations"] = []map[string]any{{"type": "REFUND", "amount": 390000, "actionCode": 0, "externalRefundId": sberTestRefundID}, {"type": "REFUND", "amount": 390000, "actionCode": 0, "externalRefundId": sberTestRefundID}}
				}
				sberWriteJSON(w, value)
			})
			result, err := p.Refund(context.Background(), refundRequest{Payment: sberTestRequest(p), RefundNumber: sberTestRefundID})
			if err == nil || result.Final || result.State != "UNKNOWN" {
				t.Fatalf("uncertain refund released financial block: state=%s final=%v error=%v", result.State, result.Final, err)
			}
		})
	}
}

func TestSberCancelNeverPromisesATombstone(t *testing.T) {
	for _, scenario := range []string{"pending", "already_paid", "rejected", "unknown_initial", "full_reversal", "partial_reversal", "unproven_reversal"} {
		t.Run(scenario, func(t *testing.T) {
			var calls atomic.Int32
			p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == 2 && !strings.Contains(scenario, "reversal") {
					if r.URL.Path != "/ecomm/gw/partner/api/v1/decline.do" {
						t.Error("unexpected cancellation operation")
					}
					code := "0"
					if scenario == "rejected" {
						code = "5"
					}
					sberWriteJSON(w, map[string]string{"errorCode": code})
					return
				}
				state := 0
				if scenario == "already_paid" {
					state = 2
				}
				if scenario == "unknown_initial" {
					state = 9
				}
				value := sberTestStatus(state)
				if strings.Contains(scenario, "reversal") {
					value = sberTestStatus(3)
					if scenario != "unproven_reversal" {
						amount := 390000
						if scenario == "partial_reversal" {
							amount--
						}
						value["operations"] = []map[string]any{{"type": "REVERSAL", "amount": amount, "actionCode": 0}}
					}
				}
				sberWriteJSON(w, value)
			})
			result, err := p.Cancel(context.Background(), sberTestRequest(p))
			switch scenario {
			case "pending":
				if err != nil || result.Final || result.State != "PENDING" || calls.Load() != 3 {
					t.Fatalf("decline implied tombstone: state=%s final=%v error=%v", result.State, result.Final, err)
				}
			case "already_paid":
				if err != nil || result.State != "SUCCEEDED" || calls.Load() != 1 {
					t.Fatal("paid cancel silently switched to reverse/refund")
				}
			case "full_reversal":
				if err != nil || !result.Final || result.State != "CANCELLED" || calls.Load() != 1 {
					t.Fatal("full reversal not proved")
				}
			default:
				if err == nil || result.Final {
					t.Fatal("unconfirmed cancellation accepted")
				}
			}
		})
	}
}

func TestSberNeverFollowsRedirects(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, target := range []struct{ name, destination string }{{"same_origin", "https://ecomtest.sberbank.ru/unsafe"}, {"production", "https://epay.sberbank.ru/unsafe"}, {"loopback", "http://127.0.0.1/unsafe"}} {
			t.Run(fmt.Sprintf("%d_%s", status, target.name), func(t *testing.T) {
				var calls atomic.Int32
				p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.Header().Set("Location", target.destination)
					w.WriteHeader(status)
				})
				if result, err := p.Register(context.Background(), sberTestRequest(p)); err == nil || result.Final || calls.Load() != 1 {
					t.Fatal("redirect performed a second request or was accepted")
				}
			})
		}
	}
}

func TestSberUntrustedTLSAndOptionalCA(t *testing.T) {
	sberTestEnv(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sberWriteJSON(w, map[string]string{"errorCode": "7"}) }))
	defer server.Close()
	provider, _ := newSberProviderFromEnv()
	p := provider.(*sberProvider)
	transport := p.client.Transport.(*http.Transport)
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	if _, err := p.Status(context.Background(), sberTestRequest(p)); err == nil || err.Error() != "SBER_UNAVAILABLE" {
		t.Fatal("untrusted TLS accepted")
	}
	transport.CloseIdleConnections()
	path := filepath.Join(t.TempDir(), "fixture-ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SBER_CA_FILE", path)
	provider, err := newSberProviderFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	p = provider.(*sberProvider)
	transport = p.client.Transport.(*http.Transport)
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	defer transport.CloseIdleConnections()
	if _, err = p.Status(context.Background(), sberTestRequest(p)); err == nil || err.Error() != "SBER_REJECTED" {
		t.Fatal("explicit client CA did not establish TLS")
	}
}

type sberRoundTrip func(*http.Request) (*http.Response, error)

func (f sberRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSberTransportAndMalformedBodiesFailSafely(t *testing.T) {
	for _, test := range []struct {
		name, body, content string
		status              int
	}{
		{"html", "<secret>raw-bank-body</secret>", "text/html", 200}, {"malformed", "{", "application/json", 200}, {"missing_code", "{}", "application/json", 200}, {"numeric_code", `{"errorCode":0}`, "application/json", 200}, {"trailing", `{"errorCode":"0"} {"secret":"raw-bank-body"}`, "application/json", 200}, {"duplicate", `{"errorCode":"0","errorCode":"7"}`, "application/json", 200}, {"oversized", strings.Repeat("x", sberMaxBody+1), "application/json", 200}, {"http_error", "private-bank-message", "application/json", 503}, {"register_rejected", `{"errorCode":"7","errorMessage":"private-bank-message"}`, "application/json", 200}, {"invalid_link", `{"errorCode":"0","orderId":"` + sberTestBankID + `","formUrl":"https://attacker.example/token"}`, "application/json", 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", test.content)
				w.WriteHeader(test.status)
				io.WriteString(w, test.body)
			})
			result, err := p.Register(context.Background(), sberTestRequest(p))
			if err == nil || result.Final || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "token") || strings.Contains(err.Error(), "raw-bank-body") {
				t.Fatal("unsafe bank error")
			}
		})
	}
	for _, failure := range []error{context.DeadlineExceeded, errors.New("https://secret:password@example.com/private-bank-message")} {
		t.Run(fmt.Sprintf("transport_%T", failure), func(t *testing.T) {
			sberTestEnv(t)
			provider, _ := newSberProviderFromEnv()
			p := provider.(*sberProvider)
			p.client.Transport = sberRoundTrip(func(*http.Request) (*http.Response, error) { return nil, failure })
			if _, err := p.Register(context.Background(), sberTestRequest(p)); err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "password") {
				t.Fatal("unsafe transport error")
			}
		})
	}
}

func TestSberPaymentURLIsBoundToTestBankOrder(t *testing.T) {
	base := "https://ecomtest.sberbank.ru/pp/pay_ru?orderId=" + sberTestBankID
	if !validSberPaymentURL(base, sberTestBankID) {
		t.Fatal("documented payment URL rejected")
	}
	for _, raw := range []string{strings.Replace(base, "https:", "http:", 1), strings.Replace(base, "ecomtest.sberbank.ru", "ecomtest.sberbank.ru.attacker.example", 1), strings.Replace(base, "ecomtest.sberbank.ru", "user:password@ecomtest.sberbank.ru", 1), strings.Replace(base, "ecomtest.sberbank.ru", "ecomtest.sberbank.ru:443", 1), base + "#fragment", base + "&token=secret", base + "&orderId=" + sberTestBankID, strings.Replace(base, sberTestBankID, sberTestRefundID, 1), strings.Replace(base, "/pp/pay_ru", "/credits/pay_ru", 1), "https://%zz", strings.Replace(base, "/pp/pay_ru", "/pp/%70ay_ru", 1)} {
		if validSberPaymentURL(raw, sberTestBankID) {
			t.Fatal("untrusted payment URL accepted")
		}
	}
}

func TestSberCallbackOnlyAcceptsDocumentedTrigger(t *testing.T) {
	valid := `{"mdOrder":"` + sberTestBankID + `","orderNumber":"` + sberTestAttemptID + `","operation":"deposited","status":1}`
	decoded, err := DecodeSberCallback([]byte(valid))
	if err != nil || decoded.ProviderID != sberTestBankID || decoded.MerchantNumber != sberTestAttemptID {
		t.Fatal("valid callback trigger rejected")
	}
	for _, test := range []struct{ name, body string }{
		{"null", "null"}, {"array", "[]"}, {"malformed", "{"}, {"trailing", valid + "{}"},
		{"duplicate", strings.Replace(valid, `"status":1`, `"status":1,"status":0`, 1)},
		{"forged_signature", strings.Replace(valid, `"status":1`, `"status":1,"signature":"forged"`, 1)},
		{"forged_checksum", strings.Replace(valid, `"status":1`, `"status":1,"checksum":"forged"`, 1)},
		{"null_status", strings.Replace(valid, `"status":1`, `"status":null`, 1)},
		{"unknown_status", strings.Replace(valid, `"status":1`, `"status":2`, 1)},
		{"string_status", strings.Replace(valid, `"status":1`, `"status":"1"`, 1)},
		{"subscription", strings.Replace(valid, "deposited", "subscriptionCreated", 1)},
		{"wrong_case", strings.Replace(valid, "mdOrder", "MDOrder", 1)},
		{"invalid_bank_id", strings.Replace(valid, sberTestBankID, "invalid", 1)},
		{"invalid_merchant_id", strings.Replace(valid, sberTestAttemptID, "unknown-number", 1)},
		{"oversized", strings.Repeat("x", sberMaxBody+1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := DecodeSberCallback([]byte(test.body)); err == nil {
				t.Fatal("malformed/unsigned-extension callback accepted")
			}
		})
	}
}

func TestSberSpansContainNoBankData(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer otel.SetTracerProvider(previous)
	defer provider.Shutdown(context.Background())
	p := sberTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		sberWriteJSON(w, map[string]string{"errorCode": "7", "errorMessage": "private-bank-message"})
	})
	p.Register(context.Background(), sberTestRequest(p))
	for _, span := range recorder.Ended() {
		data := fmt.Sprint(span.Attributes(), span.Events(), span.Status())
		for _, secret := range []string{"fixture-password", "customer@example.com", "private-bank-message", sberTestBankID, sberTestAttemptID, "formUrl", "password"} {
			if strings.Contains(data, secret) {
				t.Fatal("bank data leaked into trace")
			}
		}
	}
	if len(recorder.Ended()) != 1 {
		t.Fatal("bank HTTP trace missing")
	}
}
