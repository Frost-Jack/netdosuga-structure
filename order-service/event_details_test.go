package main

import (
	"context"
	"encoding/json"
	"example.com/netdosuga/order-service/api"
	"testing"
	"time"
)

func TestEventDetailsValidation(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		valid      bool
	}{
		{"starts_at", `"2027-05-01T19:00:00+03:00"`, true},
		{"starts_at", `""`, true},
		{"starts_at", `"next week"`, false},
		{"venue", `123`, false},
		{"venue", `"Театр"`, true},
		{"image_url", `"https://example.com/poster.jpg"`, true},
		{"image_url", `""`, true},
		{"image_url", `"javascript:alert(1)"`, false},
		{"image_url", `"http://example.com/photo"`, false},
		{"image_url", `"https://user:secret@example.com/photo"`, false},
	} {
		_, err := eventDetailValue(tc.key, json.RawMessage(tc.value))
		if (err == nil) != tc.valid {
			t.Errorf("%s %s: %v", tc.key, tc.value, err)
		}
	}
}

func TestEventDetailsDatabase(t *testing.T) {
	db := regressionDatabase(t)
	ctx := context.Background()
	b := &business{db: db}
	body := `{"title":"Планетарий","description":"Сеанс","city":"Москва","category":"Наука","price_cents":150000,"capacity":100,"starts_at":"2027-05-01T19:00:00+03:00","venue":"Малый зал","address":"Лесная, 10","image_url":"https://example.com/photo.jpg"}`
	_, err := b.command(ctx, &api.ShopRequest{Actor: "vendor-two", Operation: "offers.update", Id: "offer-demo-1", BodyJson: body}, "vendor")
	if err == nil {
		t.Fatal("foreign organizer updated event")
	}
	_, err = b.command(ctx, &api.ShopRequest{Actor: "vendor-demo", Operation: "offers.update", Id: "offer-demo-1", BodyJson: body}, "vendor")
	if err != nil {
		t.Fatal(err)
	}
	var venue, image string
	var date time.Time
	if err = db.QueryRow(ctx, "SELECT venue,image_url,starts_at FROM business_offers WHERE id='offer-demo-1'").Scan(&venue, &image, &date); err != nil {
		t.Fatal(err)
	}
	if venue != "Малый зал" || image != "https://example.com/photo.jpg" || date.UTC().Hour() != 16 {
		t.Fatalf("lost metadata: %s %s %s", venue, image, date)
	}
	result, err := b.command(ctx, &api.ShopRequest{Operation: "catalog.list"}, "public")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, offer := range result["offers"].([]map[string]any) {
		if offer["id"] == "offer-demo-1" && offer["venue"] == venue {
			found = true
		}
	}
	if !found {
		t.Fatal("metadata missing from catalogue")
	}
}
