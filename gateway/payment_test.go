package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/netdosuga/gateway/api"
	"example.com/netdosuga/gateway/internal/observe"
)

func TestPaymentResponsePrivacy(t *testing.T) {
	mockShopIdentity(t)
	client := &shopClient{result: &api.ShopResponse{Status: 200, BodyJson: `{"order":{"status":"RESERVED"}}`}}
	g := &gateway{client: client}
	mux := http.NewServeMux()
	g.registerShop(mux, observe.NewHTTPMetrics("privacy-test"))
	for _, path := range []string{"/", "/?payment_return=1", "/api/v1/shop/orders"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, shopAuthRequest(httptest.NewRequest("GET", path, nil), "customer"))
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("payment page/response lacks privacy headers: status=%d", w.Code)
		}
	}
}

func TestSberCallbackBoundary(t *testing.T) {
	valid := `{"mdOrder":"a67b0ced-c9a4-4cfb-bce3-b9595afaafc1","orderNumber":"b67b0ced-c9a4-4cfb-bce3-b9595afaafc1","operation":"deposited","status":1}`
	metrics := observe.NewHTTPMetrics("callback-test")
	for _, tc := range []struct {
		name, body, content string
		want                int
	}{
		{"valid", valid, "application/json", 200},
		{"failed operation", strings.Replace(valid, `"status":1`, `"status":0`, 1), "application/json", 200},
		{"signature", strings.Replace(valid, `"status":1`, `"status":1,"signature":"untrusted"`, 1), "application/json", 400},
		{"checksum", strings.Replace(valid, `"status":1`, `"status":1,"checksum":"untrusted"`, 1), "application/json", 400},
		{"url", strings.Replace(valid, `"status":1`, `"status":1,"url":"http://127.0.0.1"`, 1), "application/json", 400},
		{"duplicate", strings.Replace(valid, `"status":1`, `"status":1,"status":0`, 1), "application/json", 400},
		{"unknown operation", strings.Replace(valid, "deposited", "paid", 1), "application/json", 400},
		{"subscription", strings.Replace(valid, "deposited", "subscriptionCreated", 1), "application/json", 400},
		{"additional parameters", strings.Replace(valid, `"status":1`, `"status":1,"additionalParams":{}`, 1), "application/json", 400},
		{"bad merchant ID", strings.Replace(valid, "b67b0ced-c9a4-4cfb-bce3-b9595afaafc1", "merchant-order", 1), "application/json", 400},
		{"zero ID", strings.Replace(valid, "a67b0ced-c9a4-4cfb-bce3-b9595afaafc1", "00000000-0000-0000-0000-000000000000", 1), "application/json", 400},
		{"unknown status", strings.Replace(valid, `"status":1`, `"status":2`, 1), "application/json", 400},
		{"string status", strings.Replace(valid, `"status":1`, `"status":"1"`, 1), "application/json", 400},
		{"bad bank ID", strings.Replace(valid, "a67b0ced-c9a4-4cfb-bce3-b9595afaafc1", "other", 1), "application/json", 400},
		{"missing field", strings.Replace(valid, `,"status":1`, "", 1), "application/json", 400},
		{"null", "null", "application/json", 400},
		{"array", "[]", "application/json", 400},
		{"trailing object", valid + `{}`, "application/json", 400},
		{"too large", strings.Repeat(" ", 4096) + valid, "application/json", 400},
		{"wrong content type", valid, "text/plain", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &shopClient{result: &api.ShopResponse{Status: 200, BodyJson: `{"accepted":true}`}}
			g := &gateway{client: client}
			mux := http.NewServeMux()
			g.registerShop(mux, metrics)
			r := httptest.NewRequest("POST", "/api/v1/payments/sber/callback", strings.NewReader(tc.body))
			r.Header.Set("Content-Type", tc.content)
			r.Header.Set("Authorization", "Bearer ignored")
			r.Header.Set("Idempotency-Key", "ignored")
			r.AddCookie(&http.Cookie{Name: "nd_session", Value: "ignored"})
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("callback status=%d, expected=%d", w.Code, tc.want)
			}
			if tc.want == 400 && client.request != nil {
				t.Fatal("invalid callback reached business service")
			}
			if tc.want == 200 && (client.request == nil || client.request.Operation != "payments.sber_callback" || client.authorization != "" || client.request.Actor != "" || client.request.IdempotencyKey != "") {
				t.Fatal("callback identity or operation was not isolated")
			}
		})
	}
}

func TestSberPaymentURLBoundary(t *testing.T) {
	mockShopIdentity(t)
	valid := "https://ecomtest.sberbank.ru/pp/pay_ru?orderId=a67b0ced-c9a4-4cfb-bce3-b9595afaafc1"
	for _, tc := range []struct {
		name, link string
		want       int
	}{
		{"valid", valid, 200},
		{"encoded query key", strings.Replace(valid, "orderId", "order%49d", 1), 200},
		{"http", strings.Replace(valid, "https:", "http:", 1), 502},
		{"foreign", strings.Replace(valid, "ecomtest.sberbank.ru", "other.test", 1), 502},
		{"userinfo", strings.Replace(valid, "https://", "https://user@", 1), 502},
		{"port", strings.Replace(valid, ".ru/", ".ru:443/", 1), 502},
		{"fragment", valid + "#ignored", 502},
		{"extra query", valid + "&returnUrl=other", 502},
		{"wrong page", strings.Replace(valid, "pay_ru", "pay", 1), 502},
		{"bad ID", strings.Replace(valid, "a67b0ced-c9a4-4cfb-bce3-b9595afaafc1", "other", 1), 502},
		{"zero ID", strings.Replace(valid, "a67b0ced-c9a4-4cfb-bce3-b9595afaafc1", "00000000-0000-0000-0000-000000000000", 1), 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &shopClient{result: &api.ShopResponse{Status: 200, BodyJson: `{"order":{"status":"RESERVED","payment":{"provider":"sber","environment":"test","status":"PENDING","form_url":"` + tc.link + `"}}}`}}
			g := &gateway{client: client}
			w := httptest.NewRecorder()
			g.shop("orders.get")(w, shopAuthRequest(httptest.NewRequest("GET", "/api/v1/shop/orders/order", nil), "customer"))
			if w.Code != tc.want {
				t.Fatalf("payment URL boundary status=%d, expected=%d", w.Code, tc.want)
			}
			if tc.want == 502 && strings.Contains(w.Body.String(), tc.link) {
				t.Fatal("unsafe payment URL echoed")
			}
		})
	}
}

func TestSberLinkStateBoundary(t *testing.T) {
	mockShopIdentity(t)
	for _, tc := range []struct{ name, status, payment, refund string }{
		{"cancelled", "CANCELLED", `"status":"PENDING"`, ""},
		{"expired", "EXPIRED", `"status":"DECLINED","final":false`, ""},
		{"merchant changed", "RESERVED", `"status":"MANUAL_REVIEW","reason":"PROVIDER_CONFIG_CHANGED"`, ""},
		{"final attempt", "RESERVED", `"status":"DECLINED","final":true`, ""},
		{"pending final", "RESERVED", `"status":"PENDING","final":true`, ""},
		{"refund pending", "RESERVED", `"status":"PENDING"`, `,"refund":{"status":"PENDING"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &shopClient{result: &api.ShopResponse{Status: 200, BodyJson: `{"payment_mode":"sber-test","order":{"status":"` + tc.status + `","payment":{"provider":"sber","environment":"test",` + tc.payment + `,"form_url":"https://ecomtest.sberbank.ru/pp/pay_ru?orderId=a67b0ced-c9a4-4cfb-bce3-b9595afaafc1"}` + tc.refund + `}}`}}
			w := httptest.NewRecorder()
			(&gateway{client: client}).shop("orders.get")(w, shopAuthRequest(httptest.NewRequest("GET", "/api/v1/shop/orders/order", nil), "customer"))
			if w.Code != 502 || strings.Contains(w.Body.String(), "form_url") || strings.Contains(w.Body.String(), "ecomtest.sberbank.ru") {
				t.Fatal("inactive or incompatible attempt exposed a payment link")
			}
		})
	}
}
