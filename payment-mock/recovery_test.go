package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func recoveryDatabase(t *testing.T) (*server, *pgxpool.Pool, string) {
	t.Helper()
	connection := os.Getenv("PAYMENT_TEST_DATABASE_URL")
	if connection == "" {
		t.Skip("set PAYMENT_TEST_DATABASE_URL for isolated refund recovery checks")
	}
	db, err := database(context.Background(), connection)
	if err != nil {
		t.Fatal("isolated PostgreSQL fixture unavailable")
	}
	t.Cleanup(db.Close)
	id := "refund-recovery-" + uuid.NewString()
	t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM payment_mock.effects WHERE order_id=$1", id) })
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &server{db: db}, db, id
}

func recoveryCall(t *testing.T, s *server, kind, id string) result {
	t.Helper()
	in := request{OrderID: id, Amount: 390000, Scenario: "success"}
	if kind == "payment" {
		in.Currency = "RUB"
	}
	raw, _ := json.Marshal(in)
	r := httptest.NewRequest(http.MethodPost, "/v1/"+kind+"s", bytes.NewReader(raw))
	r.Header.Set("Idempotency-Key", kind+":"+id)
	r.Header.Set("Cookie", "private-cookie-fixture")
	w := httptest.NewRecorder()
	s.handle(kind)(w, r)
	var saved result
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &saved) != nil {
		t.Fatal("fixture payment/refund was not committed")
	}
	return saved
}

func recoveryLookup(s *server, id string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.lookup(w, httptest.NewRequest(http.MethodGet, "/v1/payments/"+url.PathEscape(id), nil))
	return w
}

func recoverySnapshot(t *testing.T, db *pgxpool.Pool, id string) string {
	t.Helper()
	var snapshot string
	if err := db.QueryRow(context.Background(), "SELECT coalesce(jsonb_agg(to_jsonb(e) ORDER BY kind),'[]'::jsonb)::text FROM payment_mock.effects e WHERE order_id=$1", id).Scan(&snapshot); err != nil {
		t.Fatal("cannot verify immutable fixture effects")
	}
	return snapshot
}

func TestLookupRecoversConfirmedRefundReadOnlyAfterLostResponses(t *testing.T) {
	s, db, id := recoveryDatabase(t)
	paid := recoveryCall(t, s, "payment", id)
	var refunded result
	// Each response is discarded by the caller; all eight POSTs share one persisted effect.
	for lost := 0; lost < 8; lost++ {
		current := recoveryCall(t, s, "refund", id)
		if lost > 0 && current.RefundID != refunded.RefundID {
			t.Fatal("idempotent refund created a second effect")
		}
		refunded = current
	}
	before := recoverySnapshot(t, db, id)
	restarted, err := database(context.Background(), os.Getenv("PAYMENT_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal("fixture restart failed")
	}
	defer restarted.Close()
	w := recoveryLookup(&server{db: restarted}, id)
	var found result
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &found) != nil || found.RefundID == "" || found.RefundID != refunded.RefundID {
		t.Fatal("confirmed full refund is absent from read-only lookup after eight dropped responses")
	}
	if found.PaymentID != paid.PaymentID || found.Status != "SUCCEEDED" || found.OrderID != id || found.Amount != 390000 || !found.Mock || found.Cancelled {
		t.Fatal("refund lookup changed the original payment contract")
	}
	if before != recoverySnapshot(t, db, id) {
		t.Fatal("read-only reconciliation changed historical effects")
	}
}

func TestLookupRejectsCorruptConfirmedRefund(t *testing.T) {
	for _, scenario := range []string{"order_id", "amount", "row_amount", "missing_refund_id", "invalid_refund_id", "status", "mock", "payment_id", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			s, db, id := recoveryDatabase(t)
			recoveryCall(t, s, "payment", id)
			refund := recoveryCall(t, s, "refund", id)
			rowAmount := int64(390000)
			switch scenario {
			case "order_id":
				refund.OrderID = "other-order"
			case "amount":
				refund.Amount--
			case "row_amount":
				rowAmount--
			case "missing_refund_id":
				refund.RefundID = ""
			case "invalid_refund_id":
				refund.RefundID = "https://ecomtest.sberbank.ru/pp/pay_ru?orderId=private-link-fixture"
			case "status":
				refund.Status = "PENDING"
			case "mock":
				refund.Mock = false
			case "payment_id":
				refund.PaymentID = "unexpected-payment"
			case "cancelled":
				refund.Cancelled = true
			}
			raw, _ := json.Marshal(refund)
			if _, err := db.Exec(context.Background(), "UPDATE payment_mock.effects SET amount_cents=$2,result=$3 WHERE kind='refund' AND order_id=$1", id, rowAmount, raw); err != nil {
				t.Fatal("corruption fixture could not be prepared")
			}
			before := recoverySnapshot(t, db, id)
			w := recoveryLookup(s, id)
			if w.Code != 503 || !bytes.Contains(w.Body.Bytes(), []byte("INVALID_PROVIDER_RESULT")) || bytes.Contains(w.Body.Bytes(), []byte("refund_id")) {
				t.Fatal("corrupt refund was accepted as an authoritative result")
			}
			if before != recoverySnapshot(t, db, id) {
				t.Fatal("lookup rewrote corrupted historical data")
			}
		})
	}
}

func TestLookupRejectsCorruptSavedPayment(t *testing.T) {
	for _, scenario := range []string{"order_id", "row_amount", "missing_payment_id", "unexpected_refund_id", "unknown_field", "null_field"} {
		t.Run(scenario, func(t *testing.T) {
			s, db, id := recoveryDatabase(t)
			payment := recoveryCall(t, s, "payment", id)
			rowAmount := int64(390000)
			switch scenario {
			case "order_id":
				payment.OrderID = "other-order"
			case "row_amount":
				rowAmount--
			case "missing_payment_id":
				payment.PaymentID = ""
			case "unexpected_refund_id":
				payment.RefundID = "unverified-refund"
			}
			raw, _ := json.Marshal(payment)
			if scenario == "unknown_field" {
				raw = bytes.Replace(raw, []byte(`"mock":true`), []byte(`"mock":true,"unknown":"untrusted"`), 1)
			}
			if scenario == "null_field" {
				raw = bytes.Replace(raw, []byte(`"mock":true`), []byte(`"mock":true,"refund_id":null`), 1)
			}
			if _, err := db.Exec(context.Background(), "UPDATE payment_mock.effects SET amount_cents=$2,result=$3 WHERE kind='payment' AND order_id=$1", id, rowAmount, raw); err != nil {
				t.Fatal("payment corruption fixture could not be prepared")
			}
			before := recoverySnapshot(t, db, id)
			w := recoveryLookup(s, id)
			if w.Code != 503 || !bytes.Contains(w.Body.Bytes(), []byte("INVALID_PROVIDER_RESULT")) {
				t.Fatal("corrupt saved payment was accepted by lookup")
			}
			if before != recoverySnapshot(t, db, id) {
				t.Fatal("lookup rewrote corrupted payment data")
			}
		})
	}
}

func TestCancellationTombstoneLookupContract(t *testing.T) {
	for _, withPayment := range []bool{false, true} {
		name := "without_payment"
		if withPayment {
			name = "after_payment"
		}
		t.Run(name, func(t *testing.T) {
			s, db, id := recoveryDatabase(t)
			var paid result
			if withPayment {
				paid = recoveryCall(t, s, "payment", id)
			}
			cancel := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, "/v1/payments/"+id+"/cancel", strings.NewReader(`{"amount_cents":390000}`))
				r.Header.Set("Idempotency-Key", "refund:"+id)
				w := httptest.NewRecorder()
				s.lookup(w, r)
				return w
			}
			first, repeat := cancel(), cancel()
			if first.Code != 200 || repeat.Code != 200 || first.Body.String() != repeat.Body.String() {
				t.Fatal("tombstone replay changed")
			}
			before := recoverySnapshot(t, db, id)
			w := recoveryLookup(s, id)
			if !withPayment {
				if w.Code != 404 || !bytes.Contains(w.Body.Bytes(), []byte("PAYMENT_NOT_FOUND")) {
					t.Fatal("tombstone without payment changed the 404 contract")
				}
			} else {
				var found, cancelled result
				json.Unmarshal(w.Body.Bytes(), &found)
				json.Unmarshal(first.Body.Bytes(), &cancelled)
				if w.Code != 200 || found.PaymentID != paid.PaymentID || found.Status != "SUCCEEDED" || found.RefundID == "" || found.RefundID != cancelled.RefundID {
					t.Fatal("full cancellation refund was not visible through payment lookup")
				}
			}
			if before != recoverySnapshot(t, db, id) {
				t.Fatal("tombstone lookup changed effects")
			}
			body, _ := json.Marshal(request{OrderID: id, Amount: 390000, Currency: "RUB"})
			r := httptest.NewRequest(http.MethodPost, "/v1/payments", bytes.NewReader(body))
			r.Header.Set("Idempotency-Key", "payment:"+id)
			rejected := httptest.NewRecorder()
			s.handle("payment")(rejected, r)
			if rejected.Code != 409 || !bytes.Contains(rejected.Body.Bytes(), []byte("PAYMENT_CANCELLED")) {
				t.Fatal("tombstone allowed a later payment")
			}
		})
	}
}

func TestPaymentDiagnosticsExcludeUntrustedIdentifiers(t *testing.T) {
	s, db, _ := recoveryDatabase(t)
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previousProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previousProvider); provider.Shutdown(context.Background()) })
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	identifiers := []string{"private-order-token-fixture", "https://ecomtest.sberbank.ru/pp/pay_ru?orderId=private-link-fixture"}
	for _, id := range identifiers {
		t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM payment_mock.effects WHERE order_id=$1", id) })
		recoveryCall(t, s, "payment", id)
	}
	recoveryLookup(s, identifiers[0])
	r := httptest.NewRequest(http.MethodPost, "/v1/payments/"+identifiers[0]+"/cancel", strings.NewReader(`{"amount_cents":390000}`))
	r.Header.Set("Idempotency-Key", "refund:"+identifiers[0])
	s.lookup(httptest.NewRecorder(), r)
	appFields := 0
	for _, span := range recorder.Ended() {
		for _, field := range span.Attributes() {
			if field.Key != "app.request" && field.Key != "app.response" {
				continue
			}
			appFields++
			for _, secret := range append(identifiers, "private-cookie-fixture") {
				if strings.Contains(field.Value.AsString(), secret) {
					t.Error("untrusted identifier leaked into structural diagnostic span")
				}
			}
			var fields map[string]any
			if json.Unmarshal([]byte(field.Value.AsString()), &fields) != nil {
				t.Error("structural diagnostic JSON missing")
			}
			for key := range fields {
				switch key {
				case "operation", "status", "amount_cents", "currency", "scenario", "mock", "cancelled", "payment_present", "refund_present":
				default:
					t.Error("diagnostic field is outside the safe allowlist")
				}
			}
		}
	}
	if appFields < 8 {
		t.Error("structural diagnostics were removed")
	}
	for _, secret := range append(identifiers, "private-cookie-fixture") {
		if strings.Contains(logs.String(), secret) {
			t.Error("untrusted identifier leaked into operation logs")
		}
	}
	metrics := httptest.NewRecorder()
	newTelemetry("payment-mock").metrics().ServeHTTP(metrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, secret := range identifiers {
		if strings.Contains(metrics.Body.String(), secret) {
			t.Error("untrusted identifier became a metric label")
		}
	}
}
