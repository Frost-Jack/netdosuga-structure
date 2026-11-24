package main

import (
	"context"
	"encoding/json"

	"example.com/netdosuga/order-service/api"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (b *business) orders(ctx context.Context, tx pgx.Tx, r *api.ShopRequest, m map[string]json.RawMessage, op, actor, role string, result map[string]any) error {
	switch op {
	case "cart.get", "cart.add", "cart.remove":
		if role != "customer" {
			return forbidden()
		}
		if op == "cart.add" {
			q := number(m, "quantity")
			if q < 1 || q > 20 {
				return bad("INVALID_QUANTITY")
			}
			o, e := one(ctx, tx, "SELECT * FROM business_offers WHERE id=$1 AND status='PUBLISHED'", text(m, "offer_id"))
			if e != nil {
				return e
			}
			if int64(o["available"].(int32)) < q {
				return problem{409, "UNAVAILABLE_CAPACITY"}
			}
			if _, e = tx.Exec(ctx, "INSERT INTO business_cart(customer_id,offer_id,quantity) VALUES($1,$2,$3) ON CONFLICT(customer_id,offer_id) DO UPDATE SET quantity=excluded.quantity", actor, text(m, "offer_id"), q); e != nil {
				return e
			}
		}
		if op == "cart.remove" {
			if _, e := tx.Exec(ctx, "DELETE FROM business_cart WHERE customer_id=$1 AND offer_id=$2", actor, r.Id); e != nil {
				return e
			}
		}
		items, e := records(ctx, tx, "SELECT o.*,c.offer_id,c.quantity,o.price_cents*c.quantity AS total_cents FROM business_cart c JOIN business_offers o ON o.id=c.offer_id WHERE c.customer_id=$1 ORDER BY o.id", actor)
		if e != nil {
			return e
		}
		var total int64
		for _, i := range items {
			total += i["total_cents"].(int64)
		}
		result["cart"] = map[string]any{"items": items, "total_cents": total}
		result["payment_mode"] = b.paymentMode()
	case "orders.create":
		if role != "customer" {
			return forbidden()
		}
		if !valid(r.IdempotencyKey) || len(r.IdempotencyKey) > 128 {
			return bad("IDEMPOTENCY_KEY_REQUIRED")
		}
		old, e := records(ctx, tx, "SELECT id FROM business_orders WHERE customer_id=$1 AND idempotency_key=$2", actor, r.IdempotencyKey)
		if e != nil {
			return e
		}
		if len(old) > 0 {
			r.Id = old[0]["id"].(string)
		} else {
			items, e := records(ctx, tx, "SELECT o.*,c.quantity FROM business_cart c JOIN business_offers o ON o.id=c.offer_id WHERE c.customer_id=$1 ORDER BY o.id FOR UPDATE OF o", actor)
			if e != nil {
				return e
			}
			if len(items) == 0 {
				return bad("EMPTY_CART")
			}
			var total, commission int64
			for _, i := range items {
				q := int64(i["quantity"].(int32))
				if i["status"] != "PUBLISHED" || int64(i["available"].(int32)) < q {
					return problem{409, "UNAVAILABLE_CAPACITY"}
				}
				v := q * i["price_cents"].(int64)
				total += v
				commission += v / 10
			}
			r.Id = uuid.NewString()
			identity := b.activePaymentIdentity()
			if _, e = tx.Exec(ctx, "INSERT INTO business_orders(id,customer_id,status,total_cents,commission_cents,idempotency_key,payment_provider,payment_environment,payment_account_key) VALUES($1,$2,'RESERVED',$3,$4,$5,$6,$7,$8)", r.Id, actor, total, commission, r.IdempotencyKey, identity.Provider, identity.Environment, identity.AccountKey); e != nil {
				return e
			}
			for _, i := range items {
				v := int64(i["quantity"].(int32)) * i["price_cents"].(int64)
				if _, e = tx.Exec(ctx, "INSERT INTO business_items VALUES($1,$2,$3,$4,$5,$6,$7,$8)", r.Id, i["id"], i["vendor_id"], i["title"], i["quantity"], i["price_cents"], v, v/10); e != nil {
					return e
				}
				if _, e = tx.Exec(ctx, "UPDATE business_offers SET available=available-$2 WHERE id=$1", i["id"], i["quantity"]); e != nil {
					return e
				}
			}
			if _, e = tx.Exec(ctx, "DELETE FROM business_cart WHERE customer_id=$1", actor); e != nil {
				return e
			}
			if e = b.event(ctx, tx, "order.created", r.Id); e != nil {
				return e
			}
		}
		o, e := loadOrder(ctx, tx, r.Id)
		if e != nil {
			return e
		}
		if e = b.decorateOrder(ctx, tx, o, actor); e != nil {
			return e
		}
		result["order"] = o
	case "orders.list":
		if role != "customer" && role != "admin" {
			return forbidden()
		}
		rows, e := records(ctx, tx, "SELECT *,expires_at>clock_timestamp() AS reserve_active FROM business_orders WHERE customer_id=$1 OR $2 ORDER BY created_at DESC LIMIT 200", actor, role == "admin")
		if e != nil {
			return e
		}
		for _, order := range rows {
			if e = b.decorateOrder(ctx, tx, order, actor); e != nil {
				return e
			}
		}
		result["orders"] = rows
		result["payment_mode"] = b.paymentMode()
	case "tickets.redeem":
		if role != "vendor" {
			return forbidden()
		}
		t, e := one(ctx, tx, "SELECT * FROM business_tickets WHERE code=$1", r.Id)
		if e != nil {
			return e
		}
		if t["vendor_id"] != actor {
			return forbidden()
		}
		o, e := one(ctx, tx, "SELECT * FROM business_orders WHERE id=$1 FOR UPDATE", t["order_id"])
		if e != nil {
			return e
		}
		t, e = one(ctx, tx, "SELECT * FROM business_tickets WHERE code=$1 FOR UPDATE", r.Id)
		if e != nil {
			return e
		}
		if t["status"] != "VALID" || o["status"] != "PAID" {
			return problem{409, "INVALID_TICKET_STATE"}
		}
		pending, e := records(ctx, tx, "SELECT order_id FROM business_refund_attempts WHERE order_id=$1", t["order_id"])
		if e != nil {
			return e
		}
		if len(pending) > 0 {
			return problem{409, "REFUND_PENDING"}
		}
		t, e = one(ctx, tx, "UPDATE business_tickets SET status='REDEEMED' WHERE code=$1 RETURNING *", r.Id)
		if e != nil {
			return e
		}
		if e = b.event(ctx, tx, "ticket.redeemed", t["order_id"].(string)); e != nil {
			return e
		}
		result["ticket"] = t
	}
	return nil
}

func loadOrder(ctx context.Context, tx pgx.Tx, id string) (map[string]any, error) {
	o, e := one(ctx, tx, "SELECT *,expires_at>clock_timestamp() AS reserve_active FROM business_orders WHERE id=$1", id)
	if e != nil {
		return nil, e
	}
	o["items"], e = records(ctx, tx, "SELECT * FROM business_items WHERE order_id=$1 ORDER BY offer_id", id)
	if e != nil {
		return nil, e
	}
	o["tickets"], e = records(ctx, tx, "SELECT * FROM business_tickets WHERE order_id=$1 ORDER BY code", id)
	return o, e
}
