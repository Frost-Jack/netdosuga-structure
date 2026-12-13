package main

import (
	"context"
	"encoding/json"
	"example.com/netdosuga/order-service/api"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestShopErrorMarksSpan(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.Background())
	ctx, span := provider.Tracer("test").Start(context.Background(), "Shop")
	s := &orderServer{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	reply, err := s.Shop(ctx, &api.ShopRequest{Actor: "unsupported", Operation: "orders.list"})
	span.End()
	if err != nil || reply.Status != 401 {
		t.Fatal(reply, err)
	}
	ended := recorder.Ended()
	if len(ended) != 1 || ended[0].Status().Code != codes.Error {
		t.Fatal("HTTP business error did not mark gRPC span")
	}
}

func TestBusinessIdentityAllowlist(t *testing.T) {
	s := &orderServer{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, actor := range []string{"root", "vendor-other", "customer", "admin"} {
		r, e := s.Shop(context.Background(), &api.ShopRequest{Actor: actor, Operation: "orders.list"})
		if e != nil || r.Status != 401 {
			t.Fatalf("%s: %v %v", actor, r, e)
		}
	}
	for _, actor := range []string{"customer-demo", "customer-two", "vendor-demo", "vendor-two", "admin-demo"} {
		if actorRole(actor) == "" {
			t.Fatal(actor)
		}
	}
}
func TestBusinessMalformedBody(t *testing.T) {
	for _, raw := range []string{"[]", "null", "{", "{} {}"} {
		if _, e := parseBody(raw); e == nil {
			t.Fatal(raw)
		}
	}
	m, e := parseBody(`{"quantity":1.5}`)
	if e != nil || number(m, "quantity") != -1 {
		t.Fatal("fraction accepted")
	}
}

func TestCommandsValidateBeforeOpeningTransactions(t *testing.T) {
	b := &business{}
	for _, tc := range []struct {
		request *api.ShopRequest
		want    problem
	}{
		{&api.ShopRequest{Operation: "orders.pay", Id: strings.Repeat("9", 129)}, problem{400, "INVALID_ID"}},
		{&api.ShopRequest{Operation: "orders.pay", BodyJson: `{"scenario":"unsupported"}`}, problem{400, "INVALID_SCENARIO"}},
		{&api.ShopRequest{Operation: "orders.pay", BodyJson: `[]`}, problem{400, "INVALID_JSON"}},
		{&api.ShopRequest{Operation: "orders.pay"}, problem{403, "FORBIDDEN"}},
		{&api.ShopRequest{Operation: "orders.cancel"}, problem{403, "FORBIDDEN"}},
	} {
		if _, err := b.command(context.Background(), tc.request, "vendor"); err != tc.want {
			t.Errorf("%s: got %v, want %v", tc.request.Operation, err, tc.want)
		}
	}
}
func TestPublicCatalogPassesIdentity(t *testing.T) {
	s := &orderServer{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r, _ := s.Shop(context.Background(), &api.ShopRequest{Operation: "catalog.list"})
	if r.Status == 403 {
		t.Fatal("public catalog requires identity")
	}
	var body map[string]any
	if json.Unmarshal([]byte(r.BodyJson), &body) != nil || body["demo"] != true {
		t.Fatal(r)
	}
}
func TestMockFailureScenarios(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer server.Close()
	b := &business{base: server.URL, client: server.Client()}
	for _, p := range []string{"/mock/payments", "/mock/refunds"} {
		if e := b.mock(context.Background(), p, "error"); e == nil {
			t.Fatal("failed mock accepted")
		}
	}
	if e := b.mock(context.Background(), "/mock/payments", "unknown"); e == nil {
		t.Fatal("unknown scenario accepted")
	}
}

func TestShopRequestCloneDatabase(t *testing.T) {
	t.Run("authenticated_actor_overrides_spoof_without_mutating_original_request", func(t *testing.T) {
		f := newLifecycleFixture(t)
		order := f.checkout("customer-demo")
		id := order["id"].(string)
		identity := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actor := "customer-two"
			if r.Header.Get("Authorization") == "Bearer owner-fixture" {
				actor = "customer-demo"
			}
			json.NewEncoder(w).Encode(map[string]any{"user": map[string]string{"id": actor, "role": "customer", "email": "buyer@example.com"}, "expires_at": time.Now().Add(time.Hour)})
		}))
		defer identity.Close()
		service := &orderServer{business: f.b, identityURL: identity.URL, httpClient: identity.Client(), logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
		for _, attempt := range []struct {
			token, claimedActor   string
			expectedStatus        int32
			expectedRegistrations int32
		}{
			{"foreign-fixture", "customer-demo", 403, 0},
			{"owner-fixture", "customer-two", 200, 1},
		} {
			request := &api.ShopRequest{Actor: attempt.claimedActor, Operation: "orders.pay", Id: id, IdempotencyKey: "request-must-remain-unchanged", BodyJson: `{}`}
			original := proto.Clone(request)
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+attempt.token))
			reply, err := service.Shop(ctx, request)
			if err != nil || reply.Status != attempt.expectedStatus || f.p.registrations.Load() != attempt.expectedRegistrations {
				t.Fatal("Shop did not use the authenticated owner", reply.Status, f.p.registrations.Load(), err)
			}
			if !proto.Equal(request, original) {
				t.Fatal("Shop mutated the original protobuf request")
			}
		}
	})
}

func TestPaymentOwnershipValidationDatabase(t *testing.T) {
	for _, attempt := range []struct {
		name, operation, actor string
		status                 int32
		code                   string
	}{
		{"foreign_pay_checks_ownership_before_forbidden_fields", "orders.pay", "customer-two", 403, "FORBIDDEN"},
		{"foreign_cancel_checks_ownership_before_forbidden_fields", "orders.cancel", "customer-two", 403, "FORBIDDEN"},
		{"owner_pay_still_rejects_forbidden_fields", "orders.pay", "customer-demo", 400, "INVALID_PAYMENT_REQUEST"},
		{"owner_cancel_still_rejects_forbidden_fields", "orders.cancel", "customer-demo", 400, "INVALID_PAYMENT_REQUEST"},
	} {
		t.Run(attempt.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			order := f.paid()
			id := order["id"].(string)
			identity := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]any{"user": map[string]string{"id": attempt.actor, "role": "customer", "email": "buyer@example.com"}, "expires_at": time.Now().Add(time.Hour)})
			}))
			defer identity.Close()
			service := &orderServer{business: f.b, identityURL: identity.URL, httpClient: identity.Client(), logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			snapshot := func() string {
				t.Helper()
				var state string
				if err := f.db.QueryRow(f.ctx, `SELECT jsonb_build_array(
 (SELECT to_jsonb(o) FROM business_orders o WHERE id=$1),
 (SELECT to_jsonb(o) FROM business_offers o WHERE id='offer-demo-1'),
 (SELECT jsonb_agg(to_jsonb(t) ORDER BY code) FROM business_tickets t WHERE order_id=$1),
 (SELECT jsonb_agg(to_jsonb(p) ORDER BY id) FROM business_payment_operations p WHERE order_id=$1),
 (SELECT jsonb_agg(to_jsonb(e) ORDER BY event_id) FROM business_outbox e WHERE payload->>'order_id'=$1),
 (SELECT to_jsonb(p) FROM business_payment_attempts p WHERE order_id=$1),
 (SELECT to_jsonb(r) FROM business_refund_attempts r WHERE order_id=$1))::text`, id).Scan(&state); err != nil {
					t.Fatal(err)
				}
				return state
			}
			before := snapshot()
			registrations, statuses, refunds := f.p.registrations.Load(), f.p.statuses.Load(), f.p.refunds.Load()
			request := &api.ShopRequest{Actor: "customer-demo", Operation: attempt.operation, Id: id, BodyJson: `{"offer_id":"offer-demo-1","quantity":1,"organization":"Fixture","title":"Fixture","city":"Fixture","category":"Fixture","description":"Fixture","price_cents":150000,"capacity":2}`}
			original := proto.Clone(request)
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer ownership-fixture"))
			reply, err := service.Shop(ctx, request)
			if err != nil || reply.Status != attempt.status {
				t.Fatal("wrong authorization/validation priority", reply.Status, attempt.status, err)
			}
			var result struct {
				Code string `json:"code"`
			}
			if json.Unmarshal([]byte(reply.BodyJson), &result) != nil || result.Code != attempt.code {
				t.Fatal("wrong authorization/validation error code", result.Code)
			}
			if snapshot() != before || f.p.registrations.Load() != registrations || f.p.statuses.Load() != statuses || f.p.refunds.Load() != refunds {
				t.Fatal("rejected financial request changed persisted state or provider effects")
			}
			if !proto.Equal(request, original) {
				t.Fatal("Shop mutated the original rejected request")
			}
		})
	}
}
