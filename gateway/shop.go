package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"example.com/netdosuga/gateway/api"
	"example.com/netdosuga/gateway/internal/observe"
	"fmt"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"
)

//go:embed web/*
var webFiles embed.FS

// Content-derived URLs invalidate an older browser cache on every UI change.
var webIndex = func() []byte {
	data, _ := webFiles.ReadFile("web/index.html")
	page := string(data)
	for _, name := range []string{"app.js", "style.css"} {
		asset, _ := webFiles.ReadFile("web/" + name)
		digest := sha256.Sum256(asset)
		page = strings.ReplaceAll(page, `"/`+name+`"`, fmt.Sprintf(`"/%s?v=%x"`, name, digest[:8]))
	}
	return []byte(page)
}()

var shopRoutes = map[string]string{
	"GET /api/v1/shop/catalog":                    "catalog.list",
	"GET /api/v1/shop/applications":               "applications.list",
	"POST /api/v1/shop/applications":              "applications.create",
	"POST /api/v1/shop/applications/{id}/approve": "applications.approve",
	"POST /api/v1/shop/applications/{id}/reject":  "applications.reject",
	"GET /api/v1/shop/offers":                     "offers.list",
	"GET /api/v1/shop/offers/{id}":                "offers.get",
	"PATCH /api/v1/shop/offers/{id}":              "offers.update",
	"POST /api/v1/shop/offers/{id}/publish":       "offers.publish",
	"POST /api/v1/shop/offers/{id}/unpublish":     "offers.unpublish",
	"GET /api/v1/shop/admin/vendors":              "admin.vendors",
	"GET /api/v1/shop/cart":                       "cart.get",
	"POST /api/v1/shop/cart/items":                "cart.add",
	"DELETE /api/v1/shop/cart/items/{id}":         "cart.remove",
	"POST /api/v1/shop/orders":                    "orders.create",
	"GET /api/v1/shop/orders":                     "orders.list",
	"GET /api/v1/shop/orders/{id}":                "orders.get",
	"POST /api/v1/shop/orders/{id}/pay":           "orders.pay",
	"POST /api/v1/shop/orders/{id}/cancel":        "orders.cancel",
	"POST /api/v1/shop/tickets/{id}/redeem":       "tickets.redeem",
	"GET /api/v1/shop/sales":                      "sales.get",
}

func (g *gateway) shop(operation string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := otel.Tracer("gateway").Start(ctx, r.Pattern, trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		traceID := span.SpanContext().TraceID().String()
		started := time.Now()
		responseStatus := 200
		var requestPayload, responsePayload map[string]any
		defer func() {
			g.recordShop(ctx, operation, r.Method, r.Pattern, responseStatus, started, requestPayload, responsePayload)
		}()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		hostname, _ := os.Hostname()
		w.Header().Set("X-Gateway-Instance", hostname)
		fail := func(httpCode int, code, message string) {
			responseStatus = httpCode
			responsePayload = map[string]any{"status": httpCode}
			observe.Error(ctx, errors.New(message))
			w.WriteHeader(httpCode)
			json.NewEncoder(w).Encode(map[string]any{"demo": true, "code": code, "message": message, "trace_id": traceID})
		}
		callback := operation == "payments.sber_callback"
		if !callback && !mutationGuard(r) {
			fail(403, "FORBIDDEN", "Запрос с другого сайта запрещён")
			return
		}
		body := map[string]any{}
		limit := int64(65536)
		if callback {
			limit = 4096
			mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || mediaType != "application/json" || r.URL.RawQuery != "" {
				fail(400, "INVALID_ARGUMENT", "expected callback JSON")
				return
			}
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			fail(400, "INVALID_ARGUMENT", "request body exceeds limit")
			return
		}
		if callback {
			var valid bool
			body, valid = decodeSberCallback(raw)
			if !valid {
				fail(400, "INVALID_ARGUMENT", "invalid callback JSON")
				return
			}
		} else if len(strings.TrimSpace(string(raw))) > 0 {
			decoder := json.NewDecoder(strings.NewReader(string(raw)))
			decoder.UseNumber()
			if err := decoder.Decode(&body); err != nil || body == nil || decoder.Decode(&struct{}{}) != io.EOF {
				fail(400, "INVALID_ARGUMENT", "expected one JSON object")
				return
			}
		}
		if operation == "catalog.list" {
			for _, key := range []string{"city", "category"} {
				if value := r.URL.Query().Get(key); value != "" {
					body[key] = value
				}
			}
		}
		if !callback && operation != "catalog.list" {
			if code, reason := validateShopSession(ctx, r, operation); code != 200 {
				fail(code, reason, reason)
				return
			}
		}
		requestPayload = body
		encoded, _ := json.Marshal(body)
		// Business transactions include the payment mock's own bounded deadline.
		deadline := g.timeout
		if deadline < 5*time.Second {
			deadline = 5 * time.Second
		}
		callCtx, cancel := context.WithTimeout(ctx, deadline)
		defer cancel()
		if cookie, err := r.Cookie("nd_session"); !callback && err == nil {
			callCtx = metadata.AppendToOutgoingContext(callCtx, "authorization", "Bearer "+cookie.Value)
		}
		key := r.Header.Get("Idempotency-Key")
		if callback {
			key = ""
		}
		result, err := g.client.Shop(callCtx, &api.ShopRequest{Operation: operation, Id: r.PathValue("id"), BodyJson: string(encoded), IdempotencyKey: key})
		if err != nil {
			if status.Code(err) == codes.DeadlineExceeded {
				fail(504, "DEADLINE_EXCEEDED", "business dependency timed out")
			} else {
				fail(502, "DEPENDENCY_ERROR", "business dependency failed")
			}
			return
		}
		var response map[string]any
		if result.Status < 200 || result.Status > 599 || json.Unmarshal([]byte(result.BodyJson), &response) != nil || response == nil {
			fail(502, "DEPENDENCY_ERROR", "invalid business response")
			return
		}
		if !validPaymentLinks(response) {
			fail(502, "DEPENDENCY_ERROR", "invalid payment response")
			return
		}
		if callback && result.Status < 300 {
			response = map[string]any{"accepted": true}
		}
		response["demo"], response["trace_id"] = true, traceID
		w.Header().Set("X-Order-Instance", result.InstanceId)
		if result.Status >= 400 {
			observe.Error(ctx, errors.New("business operation rejected"))
		}
		responseStatus = int(result.Status)
		responsePayload = response
		w.WriteHeader(int(result.Status))
		json.NewEncoder(w).Encode(response)
	}
}
func (g *gateway) registerShop(mux *http.ServeMux, metrics *observe.HTTPMetrics) {
	for route, operation := range map[string]string{"POST /api/v1/auth/login": "login", "POST /api/v1/auth/register": "register", "POST /api/v1/auth/logout": "logout", "GET /api/v1/auth/session": "session", "GET /api/v1/auth/me": "session"} {
		mux.Handle(route, metrics.Wrap(strings.SplitN(route, " ", 2)[1], g.auth(operation)))
	}
	for route, operation := range shopRoutes {
		mux.Handle(route, metrics.Wrap(strings.SplitN(route, " ", 2)[1], g.shop(operation)))
	}
	mux.Handle("POST /api/v1/payments/sber/callback", metrics.Wrap("/api/v1/payments/sber/callback", g.shop("payments.sber_callback")))
	mux.Handle("POST /api/v1/shop/offers/{id}/photo", metrics.Wrap("/api/v1/shop/offers/{id}/photo", http.HandlerFunc(g.uploadPhoto)))
	mux.Handle("GET /photos/", metrics.Wrap("/photos/", http.StripPrefix("/photos/", http.FileServer(http.Dir(observe.Env("PHOTO_DIR", "./photos"))))))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Write(webIndex)
	})
	for _, name := range []string{"app.js", "admin.js", "catalog.js", "style.css"} {
		mux.HandleFunc("GET /"+name, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			if strings.HasSuffix(name, ".js") {
				w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			} else {
				w.Header().Set("Content-Type", "text/css; charset=utf-8")
			}
			data, _ := webFiles.ReadFile("web/" + name)
			w.Write(data)
		})
	}
}
