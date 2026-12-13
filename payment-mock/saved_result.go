package main

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
)

// Persisted rows and their JSON must identify the same successful full effect.
// Lookup never repairs or rewrites historical effects.
func savedResult(raw []byte, kind, id string, amount int64) (result, bool) {
	var fields map[string]json.RawMessage
	var value result
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &value) != nil {
		return result{}, false
	}
	for key, field := range fields {
		if bytes.Equal(bytes.TrimSpace(field), []byte("null")) {
			return result{}, false
		}
		switch key {
		case "mock", "payment_id", "refund_id", "order_id", "amount_cents", "status", "cancelled":
		default:
			return result{}, false
		}
	}
	if !value.Mock || value.Status != "SUCCEEDED" || value.OrderID != id || amount <= 0 || value.Amount != amount || value.Cancelled {
		return result{}, false
	}
	if kind == "payment" {
		return value, savedEffectID(value.PaymentID, "mock_payment_") && value.RefundID == ""
	}
	return value, kind == "refund" && savedEffectID(value.RefundID, "mock_refund_") && value.PaymentID == ""
}

func savedEffectID(value, prefix string) bool {
	id, err := uuid.Parse(strings.TrimPrefix(value, prefix))
	return err == nil && id != uuid.Nil && value == prefix+id.String()
}
