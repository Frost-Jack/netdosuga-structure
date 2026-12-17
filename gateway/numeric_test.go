package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/netdosuga/gateway/api"
	"google.golang.org/grpc"
)

type exactNumberClient struct {
	api.OrderServiceClient
	field   string
	request *api.ShopRequest
}

func (c *exactNumberClient) Shop(_ context.Context, request *api.ShopRequest, _ ...grpc.CallOption) (*api.ShopResponse, error) {
	c.request = request
	var body map[string]json.RawMessage
	json.Unmarshal([]byte(request.BodyJson), &body)
	var number int64
	if json.Unmarshal(body[c.field], &number) != nil {
		return &api.ShopResponse{Status: 400, BodyJson: `{"code":"INVALID_ARGUMENT"}`}, nil
	}
	return &api.ShopResponse{Status: 200, BodyJson: `{"status":"PENDING"}`}, nil
}

func TestShopExactNumericLiterals(t *testing.T) {
	mockShopIdentity(t)
	for _, tc := range []struct {
		name, field, literal, operation string
		want                            int
	}{
		{"quantity fractional boundary", "quantity", "1.0000000000000001", "cart.add", 400},
		{"price fractional boundary", "price_cents", "199.00000000000001", "offers.update", 400},
		{"capacity fractional boundary", "capacity", "2.0000000000000001", "offers.update", 400},
		{"large exact capacity", "capacity", "9007199254740993", "offers.update", 200},
		{"UI quantity", "quantity", "2", "cart.add", 200},
		{"UI price", "price_cents", "199", "offers.update", 200},
		{"UI capacity", "capacity", "12", "offers.update", 200},
		{"valid money", "price_cents", "390000", "offers.update", 200},
		{"decimal notation", "quantity", "1.0", "cart.add", 400},
		{"exponent notation", "price_cents", "1e2", "offers.update", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &exactNumberClient{field: tc.field}
			g := &gateway{client: client, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			r := httptest.NewRequest("POST", "/api/v1/shop/fixture", strings.NewReader(`{"`+tc.field+`":`+tc.literal+`}`))
			r.Header.Set("Content-Type", "application/json")
			role := "customer"
			if tc.operation == "offers.update" {
				role = "vendor"
			}
			shopAuthRequest(r, role)
			w := httptest.NewRecorder()
			g.shop(tc.operation)(w, r)
			if client.request == nil {
				t.Fatal("valid JSON did not reach business validation")
			}
			var forwarded map[string]json.RawMessage
			json.Unmarshal([]byte(client.request.BodyJson), &forwarded)
			if string(forwarded[tc.field]) != tc.literal {
				t.Error("numeric literal changed before business validation")
			}
			if w.Code != tc.want {
				t.Errorf("validation status=%d, expected=%d", w.Code, tc.want)
			}
		})
	}
}

func TestShopNumberDiagnosticAllowlist(t *testing.T) {
	output := safePayload(map[string]any{"quantity": json.Number("2"), "price_cents": json.Number("199"), "capacity": json.Number("12"), "amount_cents": json.Number("390000"), "available": json.Number("1.0000000000000001"), "token": json.Number("12345"), "count": json.Number("1e2")})
	var data map[string]json.RawMessage
	if json.Unmarshal([]byte(output), &data) != nil {
		t.Fatal("invalid diagnostic JSON")
	}
	for _, field := range []string{"quantity", "price_cents", "capacity", "amount_cents"} {
		if data[field] == nil {
			t.Error("allowed integer diagnostic disappeared")
		}
	}
	for _, field := range []string{"available", "token", "count"} {
		if data[field] != nil {
			t.Error("invalid or private diagnostic field exported")
		}
	}
}
