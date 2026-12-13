package main

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

func (op paymentOperation) request(order map[string]any, email, scenario string) paymentRequest {
	return paymentRequest{OrderID: op.OrderID, AttemptID: op.MerchantNumber, MerchantNumber: op.MerchantNumber,
		ProviderID: op.ProviderID, AccountKey: op.AccountKey, Email: email, Scenario: scenario,
		RefundNumber: op.RefundNumber, AmountCents: op.Amount, Currency: "RUB", ExpiresAt: order["expires_at"].(time.Time)}
}

func validPaymentResult(op paymentOperation, result paymentResult) bool {
	switch result.State {
	case "DECLINED":
		if result.Final {
			return true // A proved refusal of this mutation grants no tickets or money.
		}
	case "PENDING", "SUCCEEDED", "CANCELLED", "REFUNDED":
	default:
		return false
	}
	if result.MerchantNumber != op.MerchantNumber || result.AmountCents != op.Amount || result.Currency != "RUB" || op.ProviderID != "" && result.ProviderID != op.ProviderID {
		return false
	}
	if (result.State == "SUCCEEDED" || result.State == "PENDING") && result.ProviderID == "" {
		return false
	}
	if result.State == "SUCCEEDED" || result.State == "REFUNDED" || result.State == "CANCELLED" {
		if !result.Final {
			return false
		}
	}
	if result.PaymentURL != "" {
		u, err := url.Parse(result.PaymentURL)
		if op.Provider != "sber" || err != nil || u.Scheme != "https" || u.Hostname() != "ecomtest.sberbank.ru" || u.Port() != "" && u.Port() != "443" || u.User != nil || u.Fragment != "" {
			return false
		}
	}
	return true
}

func (b *business) executePaymentClaim(parent context.Context, claim *paymentClaim) error {
	// An accepted intent outlives the browser and the short gRPC deadline. Every
	// external sequence is bounded below its 45-second database lease.
	ctx := otel.GetTextMapPropagator().Extract(context.WithoutCancel(parent), propagation.MapCarrier(claim.op.Trace))
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx, span := otel.Tracer("orders-service").Start(ctx, "payment.reconcile")
	defer span.End()
	order, err := one(ctx, b.db, "SELECT * FROM business_orders WHERE id=$1", claim.op.OrderID)
	if err != nil {
		return err
	}
	in := claim.op.request(order, claim.email, claim.scenario)
	var result paymentResult
	if claim.op.Kind == "payment" {
		if claim.first {
			result, err = claim.provider.Register(ctx, in)
		} else {
			result, err = claim.provider.Status(ctx, in)
			if claim.op.Provider == "mock" && claim.op.Retries < 8 && claim.op.Status != "MANUAL_REVIEW" && (order["status"] == "EXPIRED" || order["status"] == "CANCELLED") {
				result, err = claim.provider.Cancel(ctx, in)
			}
		}
	} else if claim.op.Strategy == "legacy" {
		var refundID string
		refundID, err = b.legacyRefund(ctx, in.OrderID, in.Scenario)
		result = paymentResult{ProviderID: in.ProviderID, MerchantNumber: in.MerchantNumber, RefundID: refundID, AmountCents: in.AmountCents, Currency: "RUB", State: "REFUNDED", Final: true}
		if providerErrorCode(err) == "MOCK_DECLINED" {
			result, err = paymentResult{State: "DECLINED", Final: true}, nil
		}
	} else if claim.first {
		if claim.op.Strategy == "cancel" {
			result, err = claim.provider.Cancel(ctx, in)
			if err == nil && result.State == "SUCCEEDED" {
				in.ProviderID = result.ProviderID
				result, err = claim.provider.Refund(ctx, refundRequest{in, claim.op.RefundNumber})
			}
		} else {
			result, err = claim.provider.Refund(ctx, refundRequest{in, claim.op.RefundNumber})
		}
	} else {
		// Reconciliation precedes every retry. RefundNumber and the entire amount
		// remain unchanged; both adapters guarantee replay of this exact refund.
		result, err = claim.provider.Status(ctx, in)
		if claim.op.Provider == "mock" && claim.op.Strategy == "cancel" && claim.op.Retries < 8 && claim.op.Status != "MANUAL_REVIEW" && (err != nil || result.State != "REFUNDED" && result.State != "CANCELLED") {
			result, err = claim.provider.Cancel(ctx, in)
		} else if err == nil && result.State == "SUCCEEDED" && claim.op.Retries < 8 && claim.op.Status != "MANUAL_REVIEW" {
			in.ProviderID = result.ProviderID
			result, err = claim.provider.Refund(ctx, refundRequest{in, claim.op.RefundNumber})
		} else if err == nil && result.State == "SUCCEEDED" {
			err = problem{502, "PAYMENT_MANUAL_REVIEW"}
		}
	}
	if err == nil && !validPaymentResult(claim.op, result) {
		err = problem{502, "PAYMENT_RESULT_INVALID"}
	}
	applyCtx, stopApply := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stopApply()
	if applyErr := b.applyPaymentResult(applyCtx, claim, result, err); applyErr != nil {
		// If the external effect succeeded but the local transaction rolled back,
		// retain the same attempt and recover by status, never by registration.
		b.db.Exec(applyCtx, "UPDATE business_payment_operations SET status='UNKNOWN',uncertain_seen=true,reason='PAYMENT_STORAGE_UNAVAILABLE',lease_token='',lease_until=NULL,next_check_at=now(),updated_at=now() WHERE id=$1 AND lease_token=$2", claim.op.ID, claim.op.LeaseToken)
		return applyErr
	}
	if err != nil {
		return err
	}
	if result.State == "DECLINED" {
		if claim.op.Provider == "mock" {
			if claim.op.Kind == "refund" {
				return problem{502, "MOCK_DECLINED"}
			}
			return problem{502, "MOCK_FAILED"}
		}
		return problem{502, "SBER_REJECTED"}
	}
	return nil
}

func retryPaymentDelay(retries int32) time.Duration {
	if retries > 7 {
		return 5 * time.Minute
	}
	if retries < 1 {
		return 2 * time.Second
	}
	return time.Second * time.Duration(1<<uint(retries-1))
}

func (b *business) applyPaymentResult(ctx context.Context, claim *paymentClaim, result paymentResult, providerErr error) error {
	tx, err := b.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	order, err := one(ctx, tx, "SELECT *,expires_at>clock_timestamp() AS reserve_active FROM business_orders WHERE id=$1 FOR UPDATE", claim.op.OrderID)
	if err != nil {
		return err
	}
	row, err := one(ctx, tx, "SELECT * FROM business_payment_operations WHERE id=$1 FOR UPDATE", claim.op.ID)
	if err != nil {
		return err
	}
	op := operationRow(row)
	if op.Final || op.LeaseToken != claim.op.LeaseToken {
		return nil // A newer claimant owns recovery; stale responses cannot regress it.
	}
	// An unpaid status cannot resolve a refund of an already confirmed charge.
	if providerErr == nil && op.Kind == "refund" && order["status"] == "PAID" && result.State == "PENDING" && op.Status != "MANUAL_REVIEW" {
		providerErr = problem{502, "REFUND_STATUS_UNRESOLVED"}
	}
	if providerErr != nil {
		status, reason, retries := "UNKNOWN", providerErrorCode(providerErr), op.Retries+1
		if retries >= 8 || strings.Contains(reason, "IDENTITY_MISMATCH") || reason == "PAYMENT_RESULT_INVALID" || reason == "SBER_INVALID_RESPONSE" || reason == "PAYMENT_MANUAL_REVIEW" {
			status = "MANUAL_REVIEW"
		}
		_, err = tx.Exec(ctx, "UPDATE business_payment_operations SET status=$2,reason=$3,uncertain_seen=true,retry_count=$4,next_check_at=now()+$5::interval,lease_token='',lease_until=NULL,updated_at=now() WHERE id=$1", op.ID, status, reason, retries, retryPaymentDelay(retries).String())
		paymentReconciliationErrors.WithLabelValues(op.Provider, op.Kind).Inc()
		if err != nil {
			return err
		}
		return paymentCommit(ctx, tx)
	}
	status, final, reason, delay, retries := result.State, result.Final, "", 2*time.Second, int32(0)
	if op.Kind == "refund" && result.State == "DECLINED" {
		if result.Final && !op.Uncertain {
			if _, err = tx.Exec(ctx, "DELETE FROM business_refund_attempts WHERE order_id=$1", op.OrderID); err != nil {
				return err
			}
		} else {
			status, final, reason = "UNKNOWN", false, "REFUND_DECLINE_AFTER_UNCERTAINTY"
			retries, delay = op.Retries+1, retryPaymentDelay(op.Retries+1)
			if retries >= 8 {
				status = "MANUAL_REVIEW"
			}
		}
	}
	if op.Kind == "refund" && (result.State == "PENDING" || result.State == "SUCCEEDED") {
		status, final = "PENDING", false
	}
	if !final && (order["status"] == "EXPIRED" || order["status"] == "CANCELLED") && (result.State == "PENDING" || result.State == "DECLINED") {
		retries, delay, reason = op.Retries+1, retryPaymentDelay(op.Retries+1), "PAYMENT_UNRESOLVED_AFTER_EXPIRY"
		if retries >= 8 {
			status = "MANUAL_REVIEW"
		}
	}
	if op.Kind == "refund" && op.Status == "MANUAL_REVIEW" && result.State != "REFUNDED" && result.State != "CANCELLED" {
		status, final, reason, retries, delay = "MANUAL_REVIEW", false, op.Reason, op.Retries, 5*time.Minute
	}
	if op.Kind == "payment" && result.State == "SUCCEEDED" {
		if order["status"] == "RESERVED" && order["reserve_active"] != true {
			if err = b.releaseExpired(ctx, tx, op.OrderID); err != nil {
				return err
			}
			order["status"] = "EXPIRED"
		}
		var cancellation bool
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM business_refund_attempts WHERE order_id=$1)", op.OrderID).Scan(&cancellation); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "UPDATE business_orders SET payment_id=$2 WHERE id=$1", op.OrderID, result.ProviderID); err != nil {
			return err
		}
		order["payment_id"] = result.ProviderID
		if order["status"] == "RESERVED" && !cancellation {
			var confirmed bool
			if confirmed, err = b.completePayment(ctx, tx, order); err != nil {
				return err
			}
			if confirmed {
				paymentConfirmationDelay.WithLabelValues(op.Provider).Observe(time.Since(op.CreatedAt).Seconds())
			} else {
				if err = b.releaseExpired(ctx, tx, op.OrderID); err != nil {
					return err
				}
				order["status"] = "EXPIRED"
				if err = b.ensureCompensation(ctx, tx, order, op, result.ProviderID); err != nil {
					return err
				}
			}
		} else if order["status"] != "PAID" {
			if err = b.ensureCompensation(ctx, tx, order, op, result.ProviderID); err != nil {
				return err
			}
		}
	}
	if result.State == "REFUNDED" || result.State == "CANCELLED" {
		if op.Kind == "refund" {
			if err = b.completeCancellation(ctx, tx, order, result.RefundID); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, "UPDATE business_payment_operations SET status=$2,final=true,lease_token='',lease_until=NULL,updated_at=now() WHERE order_id=$1 AND kind='payment' AND merchant_number=$3 AND provider=$4 AND environment=$5 AND account_key=$6 AND (NOT final OR status='SUCCEEDED')", op.OrderID, result.State, op.MerchantNumber, op.Provider, op.Environment, op.AccountKey); err != nil {
				return err
			}
		} else {
			var requested bool
			if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM business_refund_attempts WHERE order_id=$1)", op.OrderID).Scan(&requested); err != nil {
				return err
			}
			if requested || result.State == "REFUNDED" {
				if err = b.completeCancellation(ctx, tx, order, result.RefundID); err != nil {
					return err
				}
				if _, err = tx.Exec(ctx, "UPDATE business_payment_operations SET status=$2,final=true,lease_token='',lease_until=NULL,reason='',updated_at=now() WHERE order_id=$1 AND kind='refund' AND NOT final", op.OrderID, result.State); err != nil {
					return err
				}
			}
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE business_payment_operations SET status=$2,final=$3,reason=$4,
 provider_id=CASE WHEN $5='' THEN provider_id ELSE $5 END,form_url=CASE WHEN $6='' THEN form_url ELSE $6 END,
 retry_count=$8,next_check_at=now()+$7::interval,lease_token='',lease_until=NULL,updated_at=now() WHERE id=$1`,
		op.ID, status, final, reason, result.ProviderID, result.PaymentURL, delay.String(), retries); err != nil {
		return err
	}
	return paymentCommit(ctx, tx)
}

func (b *business) completePayment(ctx context.Context, tx pgx.Tx, order map[string]any) (bool, error) {
	updated, err := tx.Exec(ctx, "UPDATE business_orders SET status='PAID' WHERE id=$1 AND status='RESERVED' AND expires_at>clock_timestamp()", order["id"])
	if err != nil {
		return false, err
	}
	if updated.RowsAffected() == 0 {
		return false, nil
	}
	items, err := records(ctx, tx, "SELECT * FROM business_items WHERE order_id=$1 ORDER BY offer_id", order["id"])
	if err != nil {
		return false, err
	}
	for _, item := range items {
		for i := int32(0); i < item["quantity"].(int32); i++ {
			if _, err = tx.Exec(ctx, "INSERT INTO business_tickets(code,order_id,offer_id,vendor_id) VALUES($1,$2,$3,$4)", uuid.NewString(), order["id"], item["offer_id"], item["vendor_id"]); err != nil {
				return false, err
			}
		}
	}
	return true, b.event(ctx, tx, "order.paid", order["id"].(string))
}

func (b *business) ensureCompensation(ctx context.Context, tx pgx.Tx, order map[string]any, payment paymentOperation, providerID string) error {
	if _, err := tx.Exec(ctx, "INSERT INTO business_refund_attempts(order_id) VALUES($1) ON CONFLICT DO NOTHING", order["id"]); err != nil {
		return err
	}
	refund, err := latestPaymentOperation(ctx, tx, order["id"].(string), "refund")
	if err != nil {
		return err
	}
	if refund == nil || refund.Final && refund.Status == "DECLINED" {
		strategy := "refund"
		if payment.Provider == "mock" {
			strategy = "cancel"
		}
		refund, err = newPaymentOperation(ctx, tx, order, "refund", strategy)
		if err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, "UPDATE business_payment_operations SET provider_id=$2,next_check_at=now() WHERE id=$1", refund.ID, providerID)
	return err
}

func (b *business) completeCancellation(ctx context.Context, tx pgx.Tx, order map[string]any, refundID string) error {
	if refundID != "" {
		if _, err := tx.Exec(ctx, "UPDATE business_orders SET refund_id=$2 WHERE id=$1", order["id"], refundID); err != nil {
			return err
		}
	}
	if order["status"] == "CANCELLED" || order["status"] == "EXPIRED" {
		return nil
	}
	var used bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM business_tickets WHERE order_id=$1 AND status='REDEEMED')", order["id"]).Scan(&used); err != nil {
		return err
	}
	if used {
		return problem{409, "TICKET_ALREADY_REDEEMED"}
	}
	if _, err := tx.Exec(ctx, "UPDATE business_orders SET status='CANCELLED' WHERE id=$1", order["id"]); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE business_tickets SET status='REVOKED' WHERE order_id=$1", order["id"]); err != nil {
		return err
	}
	if _, err := records(ctx, tx, "SELECT o.id FROM business_offers o JOIN business_items i ON i.offer_id=o.id WHERE i.order_id=$1 ORDER BY o.id FOR UPDATE OF o", order["id"]); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE business_offers o SET available=o.available+i.quantity FROM business_items i WHERE i.order_id=$1 AND i.offer_id=o.id", order["id"]); err != nil {
		return err
	}
	return b.event(ctx, tx, "order.cancelled", order["id"].(string))
}

func (b *business) reconcilePaymentOnce(ctx context.Context) (bool, error) {
	tx, err := b.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	// Claim the order first, preserving the same lock order as pay/cancel/redeem.
	rows, err := records(ctx, tx, `SELECT p.* FROM business_payment_operations p JOIN business_orders o ON o.id=p.order_id
 WHERE NOT p.final AND p.next_check_at<=now() AND (p.lease_until IS NULL OR p.lease_until<=now())
 ORDER BY p.next_check_at,p.created_at LIMIT 1 FOR UPDATE OF o SKIP LOCKED`)
	if err != nil || len(rows) == 0 {
		return false, err
	}
	op := operationRow(rows[0])
	claim, err := b.claimPaymentOperation(ctx, tx, &op, "", "", false)
	if err != nil {
		return false, err
	}
	if err = paymentCommit(ctx, tx); err != nil {
		return false, err
	}
	if claim != nil {
		return true, b.executePaymentClaim(ctx, claim)
	}
	return true, nil
}

func (b *business) paymentRecovery(ctx context.Context) {
	for ctx.Err() == nil {
		b.reconcilePaymentOnce(ctx)
		b.refreshPaymentMetrics(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}
