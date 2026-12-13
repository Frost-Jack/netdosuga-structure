package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type sberCallback struct {
	ProviderID, MerchantNumber string
}

// The documented callback is unsigned. It can only schedule an independent status query.
func DecodeSberCallback(data []byte) (sberCallback, error) {
	var body struct {
		MDOrder     string `json:"mdOrder"`
		OrderNumber string `json:"orderNumber"`
		Operation   string `json:"operation"`
		Status      *int   `json:"status"`
	}
	if len(data) > sberMaxBody || validateSberJSON(data) != nil {
		return sberCallback{}, bad("INVALID_SBER_CALLBACK")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || len(fields) != 4 {
		return sberCallback{}, bad("INVALID_SBER_CALLBACK")
	}
	for _, key := range []string{"mdOrder", "orderNumber", "operation", "status"} {
		if _, ok := fields[key]; !ok {
			return sberCallback{}, bad("INVALID_SBER_CALLBACK")
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || !sberUUID(body.MDOrder) || !sberUUID(body.OrderNumber) || body.Status == nil || (*body.Status != 0 && *body.Status != 1) {
		return sberCallback{}, bad("INVALID_SBER_CALLBACK")
	}
	switch body.Operation {
	case "created", "approved", "deposited", "reversed", "refunded", "declinedByTimeout":
	default:
		return sberCallback{}, bad("INVALID_SBER_CALLBACK")
	}
	return sberCallback{ProviderID: body.MDOrder, MerchantNumber: body.OrderNumber}, nil
}

// Reject duplicate object members and trailing JSON before decoding financial fields.
func validateSberJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var value func() error
	value = func() error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delimiter, ok := token.(json.Delim)
		if !ok {
			if token == nil {
				return fmt.Errorf("null JSON parameters are unsupported")
			}
			return nil
		}
		switch delimiter {
		case '{':
			seen := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				folded := strings.ToLower(name)
				if !ok || seen[folded] {
					return fmt.Errorf("invalid JSON object")
				}
				for _, canonical := range []string{"errorCode", "orderId", "formUrl", "orderNumber", "orderStatus", "actionCode", "amount", "currency", "terminalId", "attributes", "name", "value", "paymentAmountInfo", "approvedAmount", "depositedAmount", "refundedAmount", "paymentState", "operations", "type", "externalRefundId", "mdOrder", "operation", "status"} {
					if folded == strings.ToLower(canonical) && name != canonical {
						return fmt.Errorf("noncanonical JSON field")
					}
				}
				seen[folded] = true
				if err := value(); err != nil {
					return err
				}
			}
		case '[':
			for decoder.More() {
				if err := value(); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("invalid JSON value")
		}
		_, err = decoder.Token()
		return err
	}
	if err := value(); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("invalid JSON document")
	}
	return nil
}
