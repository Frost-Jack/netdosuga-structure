package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"regexp"
)

var sberBankID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func validSberPaymentPage(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Scheme != "https" || u.Host != "ecomtest.sberbank.ru" || u.User != nil || u.Fragment != "" || u.RawPath != "" || u.Path != "/pp/pay_ru" {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	bankID := query.Get("orderId")
	return err == nil && len(query) == 1 && len(query["orderId"]) == 1 && sberBankID.MatchString(bankID) && bankID != "00000000-0000-0000-0000-000000000000"
}

// The selected card-only callback is unsigned. It can only schedule a server-side
// status check; no identity or financial state is accepted from this request.
func decodeSberCallback(raw []byte) (map[string]any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return nil, false
	}
	body := map[string]any{}
	for decoder.More() {
		field, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		key, ok := field.(string)
		if _, duplicate := body[key]; !ok || duplicate {
			return nil, false
		}
		var value any
		if decoder.Decode(&value) != nil {
			return nil, false
		}
		body[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false
	}
	bankID, _ := body["mdOrder"].(string)
	orderNumber, _ := body["orderNumber"].(string)
	operation, _ := body["operation"].(string)
	status, _ := body["status"].(json.Number)
	operations := map[string]bool{"created": true, "approved": true, "deposited": true, "reversed": true, "refunded": true, "declinedByTimeout": true}
	zeroID := "00000000-0000-0000-0000-000000000000"
	return body, len(body) == 4 && sberBankID.MatchString(bankID) && bankID != zeroID && sberBankID.MatchString(orderNumber) && orderNumber != zeroID && operations[operation] && (status == "0" || status == "1")
}

func validPaymentLinks(response map[string]any) bool {
	validOrder := func(value any) bool {
		order, _ := value.(map[string]any)
		payment, _ := order["payment"].(map[string]any)
		link, present := payment["form_url"]
		if !present {
			return true
		}
		text, ok := link.(string)
		active := (payment["status"] == "PENDING" || payment["status"] == "DECLINED") && payment["final"] != true
		return ok && order["status"] == "RESERVED" && order["refund"] == nil && active && payment["provider"] == "sber" && payment["environment"] == "test" && validSberPaymentPage(text)
	}
	if !validOrder(response["order"]) {
		return false
	}
	orders, _ := response["orders"].([]any)
	for _, order := range orders {
		if !validOrder(order) {
			return false
		}
	}
	return true
}
