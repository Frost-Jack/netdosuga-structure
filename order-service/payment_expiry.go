package main

import (
	"bytes"
	"context"
	"encoding/json"
	"example.com/netdosuga/order-service/api"
	"example.com/netdosuga/order-service/internal/observe"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// Compatibility helper for the autonomous provider's existing unit contract.
func (b *business) payment(ctx context.Context, kind, id string, amount int64, scenario string) (string, error) {
	p := &mockPaymentProvider{client: b.client, base: b.base}
	in := paymentRequest{OrderID: id, MerchantNumber: id, AmountCents: amount, Currency: "RUB", Scenario: scenario}
	var out paymentResult
	var err error
	if kind == "refunds" {
		out, err = p.Refund(ctx, refundRequest{Payment: in})
	} else {
		out, err = p.Register(ctx, in)
	}
	if err != nil {
		return "", err
	}
	if out.State == "DECLINED" {
		if kind == "refunds" {
			return "", problem{502, "MOCK_DECLINED"}
		}
		return "", problem{502, "MOCK_FAILED"}
	}
	if kind == "refunds" {
		return out.RefundID, nil
	}
	return out.ProviderID, nil
}

// Expiry is entirely local. Provider recovery runs independently, including after
// these seats have been sold again; it can only compensate the original payment.
func (b *business) releaseExpired(ctx context.Context, tx pgx.Tx, id string) error {
	return b.releaseExpiredWithInventoryLock(ctx, tx, id, false)
}

func (b *business) releaseExpiredWithInventoryLock(ctx context.Context, tx pgx.Tx, id string, nowait bool) error {
	query := "SELECT o.id FROM business_offers o JOIN business_items i ON i.offer_id=o.id WHERE i.order_id=$1 ORDER BY o.id FOR UPDATE OF o"
	if nowait {
		query += " NOWAIT"
	}
	if _, err := records(ctx, tx, query, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE business_offers o SET available=o.available+i.quantity FROM business_items i WHERE i.order_id=$1 AND i.offer_id=o.id", id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE business_orders SET status='EXPIRED' WHERE id=$1", id); err != nil {
		return err
	}
	return b.event(ctx, tx, "order.expired", id)
}

type expiryPosition struct {
	expiresAt time.Time
	id        string
}

func (b *business) expire(parent context.Context) error {
	return b.expireBatch(parent, &expiryPosition{})
}

func (b *business) expireBatch(parent context.Context, position *expiryPosition) error {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	attempted := []string{}
	var firstError error
	for completed := 0; completed < 20; {
		tx, err := b.db.Begin(ctx)
		if err != nil {
			return err
		}
		var after *time.Time
		if position.id != "" {
			after = &position.expiresAt
		}
		rows, err := records(ctx, tx, "SELECT id,expires_at FROM business_orders WHERE status='RESERVED' AND expires_at<=clock_timestamp() AND NOT(id=ANY($1::text[])) AND ($2::timestamptz IS NULL OR (expires_at,id)>($2,$3)) ORDER BY expires_at,id LIMIT 1 FOR UPDATE SKIP LOCKED", attempted, after, position.id)
		if err != nil {
			tx.Rollback(ctx)
			return err
		}
		if len(rows) == 0 {
			tx.Rollback(ctx)
			if position.id != "" {
				*position = expiryPosition{}
				continue
			}
			return firstError
		}
		id := rows[0]["id"].(string)
		// Advance even on rollback or timeout so a poisoned head cannot restart
		// every background pass. Wrapping still retries earlier unavailable rows.
		*position = expiryPosition{expiresAt: rows[0]["expires_at"].(time.Time), id: id}
		attempted = append(attempted, id)
		if err = b.releaseExpiredWithInventoryLock(ctx, tx, id, true); err == nil {
			err = paymentCommit(ctx, tx)
		}
		tx.Rollback(ctx)
		if err == nil {
			completed++
		}
		if err != nil && firstError == nil {
			firstError = err
		}
	}
	return firstError
}

func (b *business) reservationExpiry(ctx context.Context) {
	position := expiryPosition{}
	for ctx.Err() == nil {
		if err := b.expireBatch(ctx, &position); err != nil {
			slog.Error("reservation expiry retry")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (b *business) prepareCancel(ctx context.Context, r *api.ShopRequest, role string) error {
	if role != "customer" {
		return forbidden()
	}
	tx, e := b.db.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	o, e := one(ctx, tx, "SELECT customer_id,status FROM business_orders WHERE id=$1 FOR UPDATE", r.Id)
	if e != nil {
		return e
	}
	if o["customer_id"] != r.Actor {
		return forbidden()
	}
	if o["status"] == "PAID" {
		used, e := records(ctx, tx, "SELECT code FROM business_tickets WHERE order_id=$1 AND status='REDEEMED'", r.Id)
		if e != nil {
			return e
		}
		if len(used) > 0 {
			return problem{409, "TICKET_ALREADY_REDEEMED"}
		}
	}
	if o["status"] == "RESERVED" || o["status"] == "PAID" {
		if _, e = tx.Exec(ctx, "INSERT INTO business_refund_attempts(order_id) VALUES($1) ON CONFLICT(order_id) DO UPDATE SET attempt_count=business_refund_attempts.attempt_count+1", r.Id); e != nil {
			return e
		}
	}
	return tx.Commit(ctx)
}

// Migration-marked pre-MVP payments were stateless local fixtures, with no provider effect.
// Their original refund adapter stays isolated from strict persisted MVP payment/refund records.
func (b *business) legacyRefund(ctx context.Context, id, scenario string) (resultID string, resultErr error) {
	ctx, span := otel.Tracer("orders-service").Start(ctx, "payment.legacy_refund")
	defer func() {
		if resultErr != nil {
			observe.Error(ctx, resultErr)
		}
		span.End()
	}()
	if scenario == "" {
		scenario = "success"
	}
	payload, _ := json.Marshal(map[string]string{"scenario": scenario})
	req, e := http.NewRequestWithContext(ctx, "POST", b.legacyBase+"/mock/refunds", bytes.NewReader(payload))
	if e != nil {
		return "", problem{502, "MOCK_FAILED"}
	}
	req.Header.Set("Content-Type", "application/json")
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
	res, e := b.client.Do(req)
	if e != nil {
		return "", problem{504, "MOCK_TIMEOUT"}
	}
	defer res.Body.Close()
	var out struct {
		Mock   bool   `json:"mock"`
		Status string `json:"status"`
		Code   string `json:"code"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&out) != nil || !out.Mock {
		return "", problem{502, "MOCK_FAILED"}
	}
	if res.StatusCode == 503 && out.Code == "MOCK_PAYMENT_ERROR" {
		return "", problem{502, "MOCK_DECLINED"}
	}
	if res.StatusCode != 200 || out.Status != "DEMO_SUCCEEDED" {
		return "", problem{502, "MOCK_FAILED"}
	}
	return "legacy-refund:" + id, nil
}
