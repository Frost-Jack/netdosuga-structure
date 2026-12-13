package main

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var paymentUncertain = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "netdosuga_payment_uncertain_operations", Help: "Uncertain financial operations in the durable queue"}, []string{"provider", "kind"})
var paymentOldestUncertain = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "netdosuga_payment_oldest_uncertain_seconds", Help: "Age of the oldest uncertain financial operation"}, []string{"provider", "kind"})
var paymentManualReview = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "netdosuga_payment_manual_review_operations", Help: "Financial operations requiring manual review"}, []string{"provider", "kind"})
var paymentReconciliationErrors = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "netdosuga_payment_reconciliation_errors_total", Help: "Failed provider reconciliation attempts"}, []string{"provider", "kind"})
var paymentConfirmationDelay = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "netdosuga_payment_confirmation_delay_seconds", Help: "Time from persisted payment intent to ticket confirmation", Buckets: []float64{.1, .5, 1, 2, 5, 10, 30, 60, 300, 900}}, []string{"provider"})
var refundPending = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "netdosuga_refund_pending_operations", Help: "Unfinished full refunds and cancellation fences"}, []string{"provider"})

func init() {
	prometheus.MustRegister(paymentUncertain, paymentOldestUncertain, paymentManualReview, paymentReconciliationErrors, paymentConfirmationDelay, refundPending)
	for _, provider := range []string{"mock", "sber"} {
		refundPending.WithLabelValues(provider).Set(0)
		paymentConfirmationDelay.WithLabelValues(provider)
		for _, kind := range []string{"payment", "refund"} {
			paymentUncertain.WithLabelValues(provider, kind).Set(0)
			paymentOldestUncertain.WithLabelValues(provider, kind).Set(0)
			paymentManualReview.WithLabelValues(provider, kind).Set(0)
			paymentReconciliationErrors.WithLabelValues(provider, kind).Add(0)
		}
	}
}

func (b *business) refreshPaymentMetrics(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	rows, err := records(ctx, b.db, `SELECT p.provider,p.kind,
 count(*) FILTER(WHERE p.status IN ('UNKNOWN','MANUAL_REVIEW') OR (NOT p.final AND p.kind='payment' AND o.status IN ('EXPIRED','CANCELLED'))) AS uncertain,
 COALESCE(max(extract(epoch FROM now()-p.created_at)) FILTER(WHERE p.status IN ('UNKNOWN','MANUAL_REVIEW') OR (NOT p.final AND p.kind='payment' AND o.status IN ('EXPIRED','CANCELLED'))),0)::double precision AS oldest,
 count(*) FILTER(WHERE p.status='MANUAL_REVIEW') AS manual,
 count(*) FILTER(WHERE NOT p.final) AS pending
 FROM business_payment_operations p JOIN business_orders o ON o.id=p.order_id GROUP BY p.provider,p.kind`)
	if err != nil {
		return
	}
	for _, provider := range []string{"mock", "sber"} {
		refundPending.WithLabelValues(provider).Set(0)
		for _, kind := range []string{"payment", "refund"} {
			paymentUncertain.WithLabelValues(provider, kind).Set(0)
			paymentOldestUncertain.WithLabelValues(provider, kind).Set(0)
			paymentManualReview.WithLabelValues(provider, kind).Set(0)
		}
	}
	for _, row := range rows {
		provider, kind := row["provider"].(string), row["kind"].(string)
		if provider != "mock" && provider != "sber" || kind != "payment" && kind != "refund" {
			continue
		}
		paymentUncertain.WithLabelValues(provider, kind).Set(float64(row["uncertain"].(int64)))
		paymentOldestUncertain.WithLabelValues(provider, kind).Set(row["oldest"].(float64))
		paymentManualReview.WithLabelValues(provider, kind).Set(float64(row["manual"].(int64)))
		if kind == "refund" {
			refundPending.WithLabelValues(provider).Set(float64(row["pending"].(int64)))
		}
	}
}
