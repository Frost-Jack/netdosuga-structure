package main

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func eventDetailValue(key string, raw json.RawMessage) (any, error) {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return nil, bad("INVALID_EVENT_DETAILS")
	}
	value = strings.TrimSpace(value)
	if key == "starts_at" {
		if value == "" {
			return nil, nil
		}
		date, err := time.Parse(time.RFC3339, value)
		if err != nil || date.Year() < 2000 || date.Year() > 2200 {
			return nil, bad("INVALID_EVENT_DETAILS")
		}
		return date, nil
	}
	limit := 300
	if key == "image_url" {
		limit = 2048
		if value != "" {
			u, err := url.Parse(value)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
				return nil, bad("INVALID_EVENT_DETAILS")
			}
		}
	}
	if len(value) > limit {
		return nil, bad("INVALID_EVENT_DETAILS")
	}
	return value, nil
}

func updateEventDetails(ctx context.Context, tx pgx.Tx, id string, body map[string]json.RawMessage) error {
	for _, key := range []string{"starts_at", "venue", "address", "image_url"} {
		if raw, present := body[key]; present {
			value, err := eventDetailValue(key, raw)
			if err != nil {
				return err
			}
			// Column names come only from the fixed allowlist above.
			if _, err = tx.Exec(ctx, "UPDATE business_offers SET "+key+"=$2 WHERE id=$1", id, value); err != nil {
				return err
			}
		}
	}
	return nil
}
