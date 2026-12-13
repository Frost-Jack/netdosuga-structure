package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"example.com/netdosuga/order-service/api"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

type paymentOperation struct {
	ID, OrderID, Kind, Provider, Environment, AccountKey string
	MerchantNumber, ProviderID, RefundNumber, Strategy   string
	Status, FormURL, Reason, LeaseToken                  string
	Number, Amount                                       int64
	Final, Started, Uncertain                            bool
	Retries                                              int32
	CreatedAt, UpdatedAt, NextCheckAt                    time.Time
	LeaseUntil                                           *time.Time
	Trace                                                map[string]string
}

type paymentClaim struct {
	op       paymentOperation
	provider paymentProvider
	first    bool
	email    string
	scenario string
}

type customerEmailKey struct{}

func stringField(row map[string]any, key string) string {
	s, _ := row[key].(string)
	return s
}

func operationRow(row map[string]any) paymentOperation {
	op := paymentOperation{
		ID: stringField(row, "id"), OrderID: stringField(row, "order_id"), Kind: stringField(row, "kind"),
		Provider: stringField(row, "provider"), Environment: stringField(row, "environment"), AccountKey: stringField(row, "account_key"),
		MerchantNumber: stringField(row, "merchant_number"), ProviderID: stringField(row, "provider_id"), RefundNumber: stringField(row, "refund_number"),
		Strategy: stringField(row, "strategy"), Status: stringField(row, "status"), FormURL: stringField(row, "form_url"),
		Reason: stringField(row, "reason"), LeaseToken: stringField(row, "lease_token"),
		Number: row["attempt_number"].(int64), Amount: row["amount_cents"].(int64),
		Final: row["final"].(bool), Started: row["started"].(bool), Uncertain: row["uncertain_seen"].(bool),
		Retries: row["retry_count"].(int32), CreatedAt: row["created_at"].(time.Time), UpdatedAt: row["updated_at"].(time.Time), NextCheckAt: row["next_check_at"].(time.Time),
	}
	if deadline, ok := row["lease_until"].(time.Time); ok {
		op.LeaseUntil = &deadline
	}
	data, _ := json.Marshal(row["trace_context"])
	json.Unmarshal(data, &op.Trace)
	return op
}

func latestPaymentOperation(ctx context.Context, tx pgx.Tx, id, kind string) (*paymentOperation, error) {
	rows, err := records(ctx, tx, "SELECT * FROM business_payment_operations WHERE order_id=$1 AND kind=$2 ORDER BY attempt_number DESC LIMIT 1 FOR UPDATE", id, kind)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	op := operationRow(rows[0])
	return &op, nil
}

func (b *business) activePaymentIdentity() providerIdentity {
	if b.provider != nil {
		return b.provider.Identity()
	}
	return providerIdentity{"mock", "local", "mock"}
}

func (b *business) paymentMode() string {
	if b.activePaymentIdentity().Provider == "sber" {
		return "sber-test"
	}
	return "mock"
}

func (b *business) providerFor(op paymentOperation) (paymentProvider, error) {
	identity := providerIdentity{op.Provider, op.Environment, op.AccountKey}
	if identity == (providerIdentity{"mock", "local", "mock"}) {
		return &mockPaymentProvider{client: b.client, base: b.base}, nil
	}
	if b.provider != nil && b.provider.Identity() == identity {
		return b.provider, nil
	}
	return nil, problem{409, "PROVIDER_CONFIG_CHANGED"}
}

func newPaymentOperation(ctx context.Context, tx pgx.Tx, order map[string]any, kind, strategy string) (*paymentOperation, error) {
	var number int64
	if err := tx.QueryRow(ctx, "SELECT COALESCE(max(attempt_number),0)+1 FROM business_payment_operations WHERE order_id=$1 AND kind=$2", order["id"], kind).Scan(&number); err != nil {
		return nil, err
	}
	id := uuid.NewString()
	merchant, providerID, refundNumber := id, stringField(order, "payment_id"), ""
	if kind == "refund" {
		refundNumber = id
		payment, err := latestPaymentOperation(ctx, tx, order["id"].(string), "payment")
		if err != nil {
			return nil, err
		}
		if payment != nil {
			merchant, providerID = payment.MerchantNumber, payment.ProviderID
		}
	}
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	// Only the trace parent is needed for recovery; baggage and tracestate can
	// contain caller-controlled text and must not become stored bank context.
	stored, _ := json.Marshal(map[string]string{"traceparent": carrier.Get("traceparent")})
	row, err := one(ctx, tx, `INSERT INTO business_payment_operations
 (id,order_id,kind,attempt_number,provider,environment,account_key,merchant_number,provider_id,refund_number,strategy,amount_cents,status,trace_context)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) RETURNING *`,
		id, order["id"], kind, number, order["payment_provider"], order["payment_environment"], order["payment_account_key"], merchant, providerID, refundNumber, strategy, order["total_cents"], "PENDING", stored)
	if err != nil {
		return nil, err
	}
	op := operationRow(row)
	return &op, nil
}

func (b *business) claimPaymentOperation(ctx context.Context, tx pgx.Tx, op *paymentOperation, email, scenario string, interactive bool) (*paymentClaim, error) {
	if op == nil || op.Final || op.LeaseUntil != nil && op.LeaseUntil.After(time.Now()) || op.Started && op.NextCheckAt.After(time.Now()) && !(interactive && op.Provider == "mock" && op.Status != "MANUAL_REVIEW") {
		return nil, nil
	}
	provider, err := b.providerFor(*op)
	if err != nil {
		_, saveErr := tx.Exec(ctx, "UPDATE business_payment_operations SET status='MANUAL_REVIEW',reason='PROVIDER_CONFIG_CHANGED',next_check_at=now()+interval '5 minutes',updated_at=now() WHERE id=$1", op.ID)
		return nil, saveErr
	}
	claim := &paymentClaim{op: *op, provider: provider, first: !op.Started, email: email, scenario: scenario}
	claim.op.LeaseToken = uuid.NewString()
	_, err = tx.Exec(ctx, "UPDATE business_payment_operations SET started=true,lease_token=$2,lease_until=now()+interval '45 seconds',status=CASE WHEN NOT started AND kind='payment' THEN 'REGISTERING' ELSE status END,updated_at=now() WHERE id=$1", op.ID, claim.op.LeaseToken)
	return claim, err
}

func paymentCommit(ctx context.Context, tx pgx.Tx) error {
	ctx, span := otel.Tracer("orders-service").Start(ctx, "transaction.commit")
	defer span.End()
	return tx.Commit(ctx)
}

func (b *business) decorateOrder(ctx context.Context, tx pgx.Tx, order map[string]any, actor string) error {
	payment := map[string]any{"provider": order["payment_provider"], "environment": order["payment_environment"], "status": "NOT_STARTED", "final": false}
	var cancellation bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM business_refund_attempts WHERE order_id=$1)", order["id"]).Scan(&cancellation); err != nil {
		return err
	}
	_, providerErr := b.providerFor(paymentOperation{Provider: order["payment_provider"].(string), Environment: order["payment_environment"].(string), AccountKey: order["payment_account_key"].(string)})
	if order["status"] == "PAID" {
		payment["status"], payment["final"] = "SUCCEEDED", true
	}
	if order["refund_id"] != nil {
		payment["status"], payment["final"] = "REFUNDED", true
	}
	unfinished := false
	for _, kind := range []string{"payment", "refund"} {
		rows, err := records(ctx, tx, "SELECT status,final,form_url,reason,attempt_number FROM business_payment_operations WHERE order_id=$1 AND kind=$2 ORDER BY attempt_number DESC LIMIT 1", order["id"], kind)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			continue
		}
		op := rows[0]
		unfinished = unfinished || op["final"] != true
		view := map[string]any{"status": op["status"], "final": op["final"], "attempt_number": op["attempt_number"]}
		if reason := stringField(op, "reason"); reason != "" {
			view["reason"] = reason
		}
		if kind == "payment" {
			for k, value := range view {
				payment[k] = value
			}
			if !cancellation && providerErr == nil && order["customer_id"] == actor && order["status"] == "RESERVED" && order["reserve_active"] == true && (op["status"] == "PENDING" || op["status"] == "DECLINED" && op["final"] == false) && stringField(op, "form_url") != "" {
				payment["form_url"] = op["form_url"]
			}
		} else {
			order["refund"] = view
		}
	}
	if providerErr != nil && (unfinished || order["status"] == "RESERVED") {
		payment["status"], payment["final"], payment["reason"] = "MANUAL_REVIEW", false, "PROVIDER_CONFIG_CHANGED"
	}
	order["payment"] = payment
	delete(order, "payment_provider")
	delete(order, "payment_environment")
	delete(order, "payment_account_key")
	delete(order, "reserve_active")
	return nil
}

func (b *business) paymentOrderResult(ctx context.Context, id, actor, role string) (map[string]any, error) {
	tx, err := b.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	order, err := loadOrder(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if order["customer_id"] != actor && role != "admin" {
		return nil, forbidden()
	}
	if err = b.decorateOrder(ctx, tx, order, actor); err != nil {
		return nil, err
	}
	return map[string]any{"order": order}, paymentCommit(ctx, tx)
}

func validatePaymentBody(body map[string]json.RawMessage, provider string) error {
	for field := range body {
		if field != "scenario" {
			return bad("INVALID_PAYMENT_REQUEST")
		}
	}
	if _, exists := body["scenario"]; exists && provider != "mock" {
		return bad("SCENARIO_NOT_ALLOWED")
	}
	return validatePaymentScenario(body)
}

func validatePaymentScenario(body map[string]json.RawMessage) error {
	if raw, exists := body["scenario"]; exists {
		var value *string
		if json.Unmarshal(raw, &value) != nil || value == nil {
			return bad("INVALID_SCENARIO")
		}
	}
	switch text(body, "scenario") {
	case "", "success", "error", "delay", "timeout":
		return nil
	}
	return bad("INVALID_SCENARIO")
}

func (b *business) paymentCommand(ctx context.Context, request *api.ShopRequest, role string, body map[string]json.RawMessage) (map[string]any, error) {
	if role != "customer" && (request.Operation != "orders.get" || role != "admin") {
		return nil, forbidden()
	}
	tx, err := b.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	order, err := one(ctx, tx, "SELECT *,expires_at>clock_timestamp() AS reserve_active FROM business_orders WHERE id=$1 FOR UPDATE", request.Id)
	if err != nil {
		return nil, err
	}
	if order["customer_id"] != request.Actor && role != "admin" {
		return nil, forbidden()
	}
	if request.Operation != "orders.get" {
		if err = validatePaymentBody(body, order["payment_provider"].(string)); err != nil {
			return nil, err
		}
	}
	expired := order["status"] == "RESERVED" && order["reserve_active"] != true
	if expired {
		if err = b.releaseExpired(ctx, tx, request.Id); err != nil {
			return nil, err
		}
		order["status"] = "EXPIRED"
	}
	var op *paymentOperation
	if request.Operation == "orders.pay" && !expired {
		if order["status"] != "RESERVED" && order["status"] != "PAID" {
			return nil, problem{409, "INVALID_STATE"}
		}
		var pending bool
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM business_refund_attempts WHERE order_id=$1)", request.Id).Scan(&pending); err != nil {
			return nil, err
		}
		if pending {
			return nil, problem{409, "CANCELLATION_PENDING"}
		}
		if order["status"] == "RESERVED" {
			op, err = latestPaymentOperation(ctx, tx, request.Id, "payment")
			if err == nil && (op == nil || op.Final && (op.Status == "DECLINED" || op.Status == "CANCELLED")) {
				op, err = newPaymentOperation(ctx, tx, order, "payment", "refund")
			}
			if err != nil {
				return nil, err
			}
			if _, err = tx.Exec(ctx, "INSERT INTO business_payment_attempts(order_id,amount_cents) VALUES($1,$2) ON CONFLICT DO NOTHING", request.Id, order["total_cents"]); err != nil {
				return nil, err
			}
		}
	}
	if request.Operation == "orders.cancel" && !expired {
		if order["status"] != "RESERVED" && order["status"] != "PAID" && order["status"] != "CANCELLED" {
			return nil, problem{409, "INVALID_STATE"}
		}
		if order["status"] != "CANCELLED" {
			var used bool
			if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM business_tickets WHERE order_id=$1 AND status='REDEEMED')", request.Id).Scan(&used); err != nil {
				return nil, err
			}
			if used {
				return nil, problem{409, "TICKET_ALREADY_REDEEMED"}
			}
			if _, err = tx.Exec(ctx, "INSERT INTO business_refund_attempts(order_id) VALUES($1) ON CONFLICT DO NOTHING", request.Id); err != nil {
				return nil, err
			}
			payment, lookupErr := latestPaymentOperation(ctx, tx, request.Id, "payment")
			if lookupErr != nil {
				return nil, lookupErr
			}
			if order["status"] == "RESERVED" && payment == nil {
				if err = b.completeCancellation(ctx, tx, order, ""); err != nil {
					return nil, err
				}
			} else {
				op, err = latestPaymentOperation(ctx, tx, request.Id, "refund")
				if err == nil && (op == nil || op.Final && op.Status == "DECLINED") {
					strategy := "refund"
					if order["status"] == "RESERVED" {
						strategy = "cancel"
					}
					if order["legacy_fixture_payment"] == true && order["payment_id"] == nil {
						strategy = "legacy"
					}
					op, err = newPaymentOperation(ctx, tx, order, "refund", strategy)
				}
				if err != nil {
					return nil, err
				}
			}
		}
	}
	if request.Operation == "orders.get" {
		op, err = latestPaymentOperation(ctx, tx, request.Id, "refund")
		if err == nil && (op == nil || op.Final) {
			op, err = latestPaymentOperation(ctx, tx, request.Id, "payment")
		}
		if err != nil {
			return nil, err
		}
	}
	email, _ := ctx.Value(customerEmailKey{}).(string)
	claim, err := b.claimPaymentOperation(ctx, tx, op, email, text(body, "scenario"), request.Operation != "orders.get")
	if err != nil {
		return nil, err
	}
	if err = paymentCommit(ctx, tx); err != nil {
		return nil, err
	}
	if claim != nil {
		err = b.executePaymentClaim(ctx, claim)
		if err != nil && request.Operation != "orders.get" {
			return nil, err
		}
	} else if op != nil && op.Provider == "mock" && op.LeaseUntil != nil && op.LeaseUntil.After(time.Now()) && request.Operation != "orders.get" {
		b.waitForMockOperation(ctx, op.ID)
	}
	if expired && request.Operation != "orders.get" {
		return nil, problem{409, "RESERVATION_EXPIRED"}
	}
	result, err := b.paymentOrderResult(ctx, request.Id, request.Actor, role)
	if err == nil && request.Operation == "orders.pay" && result["order"].(map[string]any)["status"] == "EXPIRED" {
		return nil, problem{409, "RESERVATION_EXPIRED"}
	}
	return result, err
}

func (b *business) waitForMockOperation(parent context.Context, id string) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		var running bool
		if err := b.db.QueryRow(ctx, "SELECT lease_until>now() FROM business_payment_operations WHERE id=$1", id).Scan(&running); err != nil || !running {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func providerErrorCode(err error) string {
	var known problem
	if errors.As(err, &known) {
		return known.code
	}
	return "PAYMENT_STORAGE_UNAVAILABLE"
}
