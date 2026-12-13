package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// The bank specification limits each amount to 999999999999 minor units.
const sberMaxAmount int64 = 999999999999
const sberMaxBody = 64 << 10 // Bound untrusted JSON without recording its contents.

type sberResponse struct {
	ErrorCode   *string `json:"errorCode"`
	OrderID     *string `json:"orderId"`
	FormURL     string  `json:"formUrl"`
	OrderNumber string  `json:"orderNumber"`
	OrderStatus *int    `json:"orderStatus"`
	ActionCode  *int    `json:"actionCode"`
	Amount      *int64  `json:"amount"`
	Currency    string  `json:"currency"`
	TerminalID  string  `json:"terminalId"`
	Attributes  []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"attributes"`
	PaymentAmountInfo *struct {
		ApprovedAmount  *int64 `json:"approvedAmount"`
		DepositedAmount *int64 `json:"depositedAmount"`
		RefundedAmount  *int64 `json:"refundedAmount"`
		PaymentState    string `json:"paymentState"`
	} `json:"paymentAmountInfo"`
	Operations []struct {
		Type             string `json:"type"`
		Amount           *int64 `json:"amount"`
		ActionCode       *int   `json:"actionCode"`
		ExternalRefundID string `json:"externalRefundId"`
	} `json:"operations"`
}

func sberUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func (p *sberProvider) validate(r paymentRequest) error {
	if r.AccountKey != p.identity.AccountKey {
		return problem{502, "SBER_IDENTITY_MISMATCH"}
	}
	if r.OrderID == "" || !sberUUID(r.AttemptID) || r.MerchantNumber != r.AttemptID || r.Currency != "RUB" || r.AmountCents <= 0 || r.AmountCents > sberMaxAmount || (r.ProviderID != "" && !sberUUID(r.ProviderID)) || (r.RefundNumber != "" && !sberUUID(r.RefundNumber)) {
		return bad("PAYMENT_REQUEST_INVALID")
	}
	return nil
}

func sberUnknown(r paymentRequest) paymentResult {
	return paymentResult{ProviderID: r.ProviderID, MerchantNumber: r.MerchantNumber, AmountCents: r.AmountCents, Currency: r.Currency, State: "UNKNOWN"}
}

func (p *sberProvider) Register(ctx context.Context, r paymentRequest) (paymentResult, error) {
	result := sberUnknown(r)
	if err := p.validate(r); err != nil {
		return result, err
	}
	email, err := mail.ParseAddress(r.Email)
	remaining := int64(time.Until(r.ExpiresAt) / time.Second)
	if err != nil || email.Address != r.Email || len(r.Email) > 128 || remaining <= 0 || remaining > 15*60 {
		return result, bad("PAYMENT_REQUEST_INVALID")
	}
	body := map[string]any{"orderNumber": r.MerchantNumber, "amount": r.AmountCents, "currency": "643", "returnUrl": p.returnURL, "email": r.Email, "sessionTimeoutSecs": remaining}
	response, err := p.call(ctx, "register.do", body)
	if err != nil {
		return result, err
	}
	if *response.ErrorCode == "1" {
		return p.Status(ctx, r)
	}
	if *response.ErrorCode != "0" {
		return result, problem{502, "SBER_REJECTED"}
	}
	if response.OrderID == nil || !sberUUID(*response.OrderID) || !validSberPaymentURL(response.FormURL, *response.OrderID) {
		return result, problem{502, "SBER_INVALID_RESPONSE"}
	}
	result.ProviderID, result.PaymentURL, result.State = *response.OrderID, response.FormURL, "PENDING"
	return result, nil
}

func validSberPaymentURL(raw, bankID string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Scheme != "https" || u.Host != "ecomtest.sberbank.ru" || u.User != nil || u.Fragment != "" || u.RawPath != "" || u.Path != "/pp/pay_ru" || !sberUUID(bankID) {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	return err == nil && len(query) == 1 && len(query["orderId"]) == 1 && query.Get("orderId") == bankID
}

func (p *sberProvider) Status(ctx context.Context, r paymentRequest) (paymentResult, error) {
	result := sberUnknown(r)
	if err := p.validate(r); err != nil {
		return result, err
	}
	body := map[string]any{"orderNumber": r.MerchantNumber}
	if r.ProviderID != "" {
		body = map[string]any{"orderId": r.ProviderID}
	}
	response, err := p.call(ctx, "getOrderStatusExtended.do", body)
	if err != nil {
		return result, err
	}
	if *response.ErrorCode != "0" {
		return result, problem{502, "SBER_REJECTED"}
	}
	return p.checkedStatus(r, response)
}

func (p *sberProvider) checkedStatus(r paymentRequest, response sberResponse) (paymentResult, error) {
	result := sberUnknown(r)
	bankID := ""
	hasBankID := false
	for _, attr := range response.Attributes {
		if attr.Name == "mdOrder" {
			if hasBankID {
				return result, problem{502, "SBER_IDENTITY_MISMATCH"}
			}
			hasBankID = true
			bankID = attr.Value
		}
	}
	if !sberUUID(bankID) || response.OrderNumber != r.MerchantNumber || response.Amount == nil || *response.Amount != r.AmountCents || response.Currency != "643" || (r.ProviderID != "" && r.ProviderID != bankID) || (response.OrderID != nil && *response.OrderID != bankID) || (response.TerminalID != "" && response.TerminalID != p.terminal) {
		return result, problem{502, "SBER_IDENTITY_MISMATCH"}
	}
	result.ProviderID = bankID
	if response.OrderStatus == nil {
		return result, problem{502, "SBER_INVALID_RESPONSE"}
	}
	info := response.PaymentAmountInfo
	if info != nil {
		for _, amount := range []*int64{info.ApprovedAmount, info.DepositedAmount, info.RefundedAmount} {
			if amount != nil && (*amount < 0 || *amount > r.AmountCents) {
				return result, problem{502, "SBER_INVALID_RESPONSE"}
			}
		}
	}
	for _, operation := range response.Operations {
		if operation.Amount == nil || *operation.Amount < 0 || *operation.Amount > r.AmountCents || operation.ActionCode == nil {
			return result, problem{502, "SBER_INVALID_RESPONSE"}
		}
		switch operation.Type {
		case "AUTHORIZATION", "PREAUTHORIZATION", "COMPLETION", "REFUND", "REVERSAL":
		default:
			return result, problem{502, "SBER_INVALID_RESPONSE"}
		}
		if *operation.ActionCode == 0 {
			if (operation.Type == "REFUND" && *response.OrderStatus != 4) || (operation.Type == "REVERSAL" && *response.OrderStatus != 3) || operation.Type == "PREAUTHORIZATION" || ((operation.Type == "AUTHORIZATION" || operation.Type == "COMPLETION") && (*operation.Amount != r.AmountCents || (*response.OrderStatus != 2 && *response.OrderStatus != 3 && *response.OrderStatus != 4))) {
				return result, problem{502, "SBER_INVALID_RESPONSE"}
			}
		}
	}
	switch *response.OrderStatus {
	case 0, 5, 6:
		if info != nil && ((info.ApprovedAmount != nil && *info.ApprovedAmount != 0) || (info.DepositedAmount != nil && *info.DepositedAmount != 0) || (info.RefundedAmount != nil && *info.RefundedAmount != 0) || (info.PaymentState != "CREATED" && info.PaymentState != "DECLINED")) {
			return result, problem{502, "SBER_INVALID_RESPONSE"}
		}
		result.State = "PENDING"
		if *response.OrderStatus == 6 {
			// An authorization refusal does not irrevocably close the payment page.
			result.State = "DECLINED"
		}
		return result, nil
	case 2, 3, 4:
		if response.TerminalID != p.terminal || response.ActionCode == nil || *response.ActionCode != 0 || info == nil || info.ApprovedAmount == nil || info.RefundedAmount == nil {
			return result, problem{502, "SBER_INVALID_RESPONSE"}
		}
	default:
		return result, problem{502, "SBER_INVALID_RESPONSE"}
	}
	switch *response.OrderStatus {
	case 2:
		if info.PaymentState != "DEPOSITED" || *info.ApprovedAmount != r.AmountCents || *info.RefundedAmount != 0 || (info.DepositedAmount != nil && *info.DepositedAmount != r.AmountCents) {
			return result, problem{502, "SBER_INVALID_RESPONSE"}
		}
		result.State, result.Final = "SUCCEEDED", true
	case 4:
		if info.PaymentState != "REFUNDED" || *info.ApprovedAmount != r.AmountCents || *info.RefundedAmount != r.AmountCents {
			return result, problem{502, "SBER_INVALID_RESPONSE"}
		}
		if len(response.Operations) > 0 {
			matched := false
			for _, operation := range response.Operations {
				if operation.Type != "REFUND" {
					continue
				}
				if r.RefundNumber == "" || operation.ExternalRefundID != r.RefundNumber || operation.Amount == nil || *operation.Amount != r.AmountCents || operation.ActionCode == nil || *operation.ActionCode != 0 || matched {
					return result, problem{502, "SBER_IDENTITY_MISMATCH"}
				}
				matched = true
				result.RefundID = operation.ExternalRefundID
			}
			if !matched {
				return result, problem{502, "SBER_INVALID_RESPONSE"}
			}
		}
		result.State, result.Final = "REFUNDED", true
	case 3:
		if info.PaymentState != "REVERSED" || *info.RefundedAmount != 0 {
			return result, problem{502, "SBER_INVALID_RESPONSE"}
		}
		// A full, successful reversal is required; a partial operation is insufficient.
		matched := false
		for _, operation := range response.Operations {
			if operation.Type == "REVERSAL" && *operation.ActionCode == 0 {
				if *operation.Amount != r.AmountCents || matched {
					return result, problem{502, "SBER_INVALID_RESPONSE"}
				}
				matched = true
			}
		}
		if !matched {
			return result, problem{502, "SBER_INVALID_RESPONSE"}
		}
		result.State, result.Final = "CANCELLED", true
	}
	return result, nil
}

func (p *sberProvider) Refund(ctx context.Context, r refundRequest) (paymentResult, error) {
	r.Payment.RefundNumber = r.RefundNumber
	result := sberUnknown(r.Payment)
	if !sberUUID(r.RefundNumber) {
		return result, bad("PAYMENT_REQUEST_INVALID")
	}
	current, err := p.Status(ctx, r.Payment)
	if err != nil {
		return current, err
	}
	if current.Final && (current.State == "REFUNDED" || current.State == "CANCELLED") {
		current.State = "REFUNDED"
		return current, nil
	}
	if current.State != "SUCCEEDED" || !current.Final {
		return result, problem{502, "SBER_PAYMENT_NOT_PAID"}
	}
	r.Payment.ProviderID = current.ProviderID
	result.ProviderID = current.ProviderID
	response, err := p.call(ctx, "refund.do", map[string]any{"orderId": current.ProviderID, "amount": r.Payment.AmountCents, "jsonParams": map[string]string{"externalRefundId": r.RefundNumber}})
	if err != nil {
		return result, err
	}
	if *response.ErrorCode != "0" {
		// Error codes are overloaded. Neither text nor a broad code proves no effect.
		return result, problem{502, "SBER_REJECTED"}
	}
	current, err = p.Status(ctx, r.Payment)
	if err != nil {
		return current, err
	}
	if current.State == "CANCELLED" && current.Final {
		current.State = "REFUNDED"
	}
	if current.State != "REFUNDED" {
		current.State, current.Final = "UNKNOWN", false
		return current, problem{502, "SBER_REFUND_UNCONFIRMED"}
	}
	return current, nil
}

func (p *sberProvider) Cancel(ctx context.Context, r paymentRequest) (paymentResult, error) {
	current, err := p.Status(ctx, r)
	if err != nil || current.Final {
		return current, err
	}
	response, err := p.call(ctx, "decline.do", map[string]any{"orderId": current.ProviderID})
	if err != nil {
		return sberUnknown(r), err
	}
	if *response.ErrorCode != "0" {
		return sberUnknown(r), problem{502, "SBER_REJECTED"}
	}
	r.ProviderID = current.ProviderID
	// This is not a tombstone: only the authoritative subsequent status is returned.
	return p.Status(ctx, r)
}

func (p *sberProvider) call(ctx context.Context, method string, body map[string]any) (result sberResponse, resultErr error) {
	ctx, span := otel.Tracer("orders-service").Start(ctx, "payment.sber."+method, trace.WithSpanKind(trace.SpanKindClient))
	span.SetAttributes(attribute.String("http.request.method", "POST"), attribute.String("http.route", "/ecomm/gw/partner/api/v1/"+method), attribute.String("server.address", "ecomtest.sberbank.ru"), attribute.String("payment.provider", "sber"), attribute.String("payment.environment", "test"), attribute.String("payment.protocol", sberProtocol))
	defer func() {
		if resultErr != nil {
			span.SetStatus(codes.Error, "bank operation failed")
			span.RecordError(errors.New("bank operation failed"))
		}
		span.End()
	}()
	body["userName"], body["password"] = p.username, p.password
	data, err := json.Marshal(body)
	if err != nil {
		return result, problem{502, "SBER_REQUEST_INVALID"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, sberAPIBase+method, bytes.NewReader(data))
	if err != nil {
		return result, problem{502, "SBER_REQUEST_INVALID"}
	}
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	request.Header.Set("Accept", "application/json")
	// The local span links this call; caller-controlled trace state stays inside Netdosuga.
	response, err := p.client.Do(request)
	if err != nil {
		var networkError net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkError) && networkError.Timeout()) {
			return result, problem{504, "SBER_TIMEOUT"}
		}
		return result, problem{502, "SBER_UNAVAILABLE"}
	}
	defer response.Body.Close()
	span.SetAttributes(attribute.Int("http.response.status_code", response.StatusCode))
	if response.StatusCode != http.StatusOK {
		return result, problem{502, "SBER_UNAVAILABLE"}
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return result, problem{502, "SBER_INVALID_RESPONSE"}
	}
	data, err = io.ReadAll(io.LimitReader(response.Body, sberMaxBody+1))
	if err != nil || len(data) > sberMaxBody || validateSberJSON(data) != nil || json.Unmarshal(data, &result) != nil || result.ErrorCode == nil {
		return sberResponse{}, problem{502, "SBER_INVALID_RESPONSE"}
	}
	return result, nil
}
