package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"example.com/netdosuga/order-service/internal/observe"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

type providerIdentity struct {
	Provider, Environment, AccountKey string
}

type paymentRequest struct {
	OrderID, AttemptID, MerchantNumber, ProviderID, AccountKey string
	Email, Scenario, RefundNumber                              string
	AmountCents                                                int64
	Currency                                                   string
	ExpiresAt                                                  time.Time
}

type refundRequest struct {
	Payment      paymentRequest
	RefundNumber string
}

type paymentResult struct {
	ProviderID, MerchantNumber, RefundID, Currency, State, PaymentURL string
	AmountCents                                                       int64
	Final                                                             bool
}

// Terminal financial facts are returned only after the provider has checked its
// authoritative identifiers, merchant account, amount, currency and financial state.
// An error never proves that an external effect did not happen.
type paymentProvider interface {
	Identity() providerIdentity
	Register(context.Context, paymentRequest) (paymentResult, error)
	Status(context.Context, paymentRequest) (paymentResult, error)
	Refund(context.Context, refundRequest) (paymentResult, error)
	Cancel(context.Context, paymentRequest) (paymentResult, error)
}

type mockPaymentProvider struct {
	client *http.Client
	base   string
}

func (p *mockPaymentProvider) Identity() providerIdentity {
	return providerIdentity{"mock", "local", "mock"}
}

func (p *mockPaymentProvider) Register(ctx context.Context, in paymentRequest) (paymentResult, error) {
	return p.mutate(ctx, "payments", in)
}

func (p *mockPaymentProvider) Refund(ctx context.Context, in refundRequest) (paymentResult, error) {
	return p.mutate(ctx, "refunds", in.Payment)
}

func (p *mockPaymentProvider) mutate(ctx context.Context, kind string, in paymentRequest) (out paymentResult, resultErr error) {
	operation := "payment.authorize"
	if kind == "refunds" {
		operation = "payment.refund"
	}
	ctx, span := otel.Tracer("orders-service").Start(ctx, operation)
	defer func() {
		if resultErr != nil {
			observe.Error(ctx, resultErr)
		}
		span.End()
	}()
	if in.Scenario == "" {
		in.Scenario = "success"
	}
	switch in.Scenario {
	case "success", "error", "delay", "timeout":
	default:
		return out, bad("INVALID_SCENARIO")
	}
	payload := map[string]any{"order_id": in.OrderID, "amount_cents": in.AmountCents, "scenario": in.Scenario}
	key := "refund:"
	if kind == "payments" {
		payload["currency"] = "RUB"
		key = "payment:"
	}
	res, err := p.call(ctx, http.MethodPost, "/v1/"+kind, key+in.OrderID, payload)
	if err != nil {
		return out, problem{504, "MOCK_TIMEOUT"}
	}
	defer res.Body.Close()
	var body struct {
		Mock      bool   `json:"mock"`
		Status    string `json:"status"`
		PaymentID string `json:"payment_id"`
		RefundID  string `json:"refund_id"`
		OrderID   string `json:"order_id"`
		Code      string `json:"code"`
		Amount    int64  `json:"amount_cents"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&body) != nil {
		return out, problem{502, "MOCK_FAILED"}
	}
	if res.StatusCode == 503 && body.Code == "MOCK_PROVIDER_ERROR" {
		return paymentResult{State: "DECLINED", Final: true}, nil
	}
	if res.StatusCode != 200 || !body.Mock || body.Status != "SUCCEEDED" || body.OrderID != in.OrderID || body.Amount != in.AmountCents {
		return out, problem{502, "MOCK_FAILED"}
	}
	out = paymentResult{ProviderID: body.PaymentID, MerchantNumber: in.MerchantNumber, RefundID: body.RefundID, AmountCents: in.AmountCents, Currency: "RUB", State: "SUCCEEDED", Final: true}
	if kind == "refunds" {
		out.ProviderID = in.ProviderID
		out.State = "REFUNDED"
		if body.RefundID == "" || len(body.RefundID) > 128 {
			return paymentResult{}, problem{502, "MOCK_FAILED"}
		}
	} else if body.PaymentID == "" || len(body.PaymentID) > 128 {
		return paymentResult{}, problem{502, "MOCK_FAILED"}
	}
	return out, nil
}

func (p *mockPaymentProvider) Status(ctx context.Context, in paymentRequest) (paymentResult, error) {
	res, err := p.call(ctx, http.MethodGet, "/v1/payments/"+url.PathEscape(in.OrderID), "", nil)
	if err != nil {
		return paymentResult{}, problem{504, "RECONCILIATION_TIMEOUT"}
	}
	defer res.Body.Close()
	var body struct {
		Mock      bool   `json:"mock"`
		Status    string `json:"status"`
		PaymentID string `json:"payment_id"`
		RefundID  string `json:"refund_id"`
		OrderID   string `json:"order_id"`
		Amount    int64  `json:"amount_cents"`
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&body) != nil || !body.Mock || body.Status != "SUCCEEDED" || body.OrderID != in.OrderID || body.Amount != in.AmountCents || body.PaymentID == "" || len(body.PaymentID) > 128 || len(body.RefundID) > 128 || in.ProviderID != "" && body.PaymentID != in.ProviderID {
		return paymentResult{}, problem{502, "RECONCILIATION_FAILED"}
	}
	state := "SUCCEEDED"
	if body.RefundID != "" {
		state = "REFUNDED"
	}
	return paymentResult{ProviderID: body.PaymentID, MerchantNumber: in.MerchantNumber, RefundID: body.RefundID, AmountCents: body.Amount, Currency: "RUB", State: state, Final: true}, nil
}

func (p *mockPaymentProvider) Cancel(ctx context.Context, in paymentRequest) (paymentResult, error) {
	res, err := p.call(ctx, http.MethodPost, "/v1/payments/"+url.PathEscape(in.OrderID)+"/cancel", "refund:"+in.OrderID, map[string]any{"amount_cents": in.AmountCents})
	if err != nil {
		return paymentResult{}, problem{504, "RECONCILIATION_TIMEOUT"}
	}
	defer res.Body.Close()
	var body struct {
		Mock      bool   `json:"mock"`
		Status    string `json:"status"`
		OrderID   string `json:"order_id"`
		Amount    int64  `json:"amount_cents"`
		RefundID  string `json:"refund_id"`
		Cancelled bool   `json:"cancelled"`
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&body) != nil || !body.Mock || body.Status != "SUCCEEDED" || body.OrderID != in.OrderID || body.Amount != in.AmountCents || !body.Cancelled {
		return paymentResult{}, problem{502, "RECONCILIATION_FAILED"}
	}
	state := "CANCELLED"
	if body.RefundID != "" {
		state = "REFUNDED"
	}
	return paymentResult{ProviderID: in.ProviderID, MerchantNumber: in.MerchantNumber, RefundID: body.RefundID, AmountCents: body.Amount, Currency: "RUB", State: state, Final: true}, nil
}

func (p *mockPaymentProvider) call(ctx context.Context, method, path, key string, payload any) (*http.Response, error) {
	var raw []byte
	if payload != nil {
		raw, _ = json.Marshal(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(p.base, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
	client := p.client
	if client == nil {
		client = &http.Client{Timeout: time.Second, Transport: observe.HTTPTransport{}}
	}
	return client.Do(req)
}
