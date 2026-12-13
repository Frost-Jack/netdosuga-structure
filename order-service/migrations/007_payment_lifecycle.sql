-- Existing orders belong to the autonomous mock, including unpaid reservations.
-- A later configuration change must never send one of them to a bank.
ALTER TABLE business_orders ADD COLUMN payment_provider text NOT NULL DEFAULT 'mock';
ALTER TABLE business_orders ADD COLUMN payment_environment text NOT NULL DEFAULT 'local';
ALTER TABLE business_orders ADD COLUMN payment_account_key text NOT NULL DEFAULT 'mock';

CREATE TABLE business_payment_operations (
    id text PRIMARY KEY,
    order_id text NOT NULL REFERENCES business_orders(id),
    kind text NOT NULL CHECK(kind IN ('payment','refund')),
    attempt_number bigint NOT NULL,
    provider text NOT NULL,
    environment text NOT NULL,
    account_key text NOT NULL,
    merchant_number text NOT NULL,
    provider_id text NOT NULL DEFAULT '',
    refund_number text NOT NULL DEFAULT '',
    strategy text NOT NULL DEFAULT 'refund',
    amount_cents bigint NOT NULL CHECK(amount_cents>0),
    currency text NOT NULL DEFAULT 'RUB',
    status text NOT NULL,
    final boolean NOT NULL DEFAULT false,
    form_url text NOT NULL DEFAULT '',
    started boolean NOT NULL DEFAULT false,
    uncertain_seen boolean NOT NULL DEFAULT false,
    retry_count int NOT NULL DEFAULT 0,
    next_check_at timestamptz NOT NULL DEFAULT now(),
    lease_token text NOT NULL DEFAULT '',
    lease_until timestamptz,
    reason text NOT NULL DEFAULT '',
    trace_context jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(order_id,kind,attempt_number)
);
CREATE UNIQUE INDEX business_payment_merchant_number ON business_payment_operations(provider,environment,account_key,merchant_number) WHERE kind='payment';
CREATE UNIQUE INDEX business_payment_bank_id ON business_payment_operations(provider,environment,account_key,provider_id) WHERE kind='payment' AND provider='sber' AND provider_id<>'';
CREATE UNIQUE INDEX business_refund_number ON business_payment_operations(provider,environment,account_key,refund_number) WHERE kind='refund';
CREATE UNIQUE INDEX business_payment_one_active ON business_payment_operations(order_id,kind) WHERE NOT final;
CREATE INDEX business_payment_recovery ON business_payment_operations(next_check_at,created_at)
WHERE NOT final;

-- Preserve every old durable intent. Its absent response is uncertainty, not a
-- reason to authorize again. Legacy fixture payments remain explicitly isolated.
INSERT INTO business_payment_operations
(id,order_id,kind,attempt_number,provider,environment,account_key,merchant_number,
 provider_id,amount_cents,status,final,started,uncertain_seen,created_at)
SELECT md5('payment:'||o.id),o.id,'payment',1,'mock','local','mock',md5('payment:'||o.id),
 COALESCE(o.payment_id,''),o.total_cents,
 CASE WHEN o.refund_id IS NOT NULL THEN 'REFUNDED' WHEN o.status IN ('EXPIRED','CANCELLED') AND o.payment_id IS NULL THEN 'CANCELLED' WHEN o.status='PAID' AND o.payment_id IS NOT NULL THEN 'SUCCEEDED' ELSE 'UNKNOWN' END,
 o.refund_id IS NOT NULL OR (o.status IN ('EXPIRED','CANCELLED') AND o.payment_id IS NULL) OR (o.status='PAID' AND o.payment_id IS NOT NULL),true,true,
 COALESCE(a.created_at,o.created_at)
FROM business_orders o LEFT JOIN business_payment_attempts a ON a.order_id=o.id
WHERE NOT o.legacy_fixture_payment AND o.total_cents>0 AND (a.order_id IS NOT NULL OR o.payment_id IS NOT NULL);

INSERT INTO business_payment_operations
(id,order_id,kind,attempt_number,provider,environment,account_key,merchant_number,
 provider_id,refund_number,strategy,amount_cents,status,started,uncertain_seen,created_at)
SELECT md5('refund:'||o.id),o.id,'refund',1,'mock','local','mock',
 COALESCE(p.merchant_number,md5('payment:'||o.id)),COALESCE(o.payment_id,''),md5('refund:'||o.id),
 CASE WHEN o.legacy_fixture_payment THEN 'legacy' WHEN o.status='PAID' THEN 'refund' ELSE 'cancel' END,
 o.total_cents,'UNKNOWN',true,true,r.created_at
FROM business_refund_attempts r JOIN business_orders o ON o.id=r.order_id
LEFT JOIN business_payment_operations p ON p.order_id=o.id AND p.kind='payment'
WHERE o.total_cents>0 AND o.status IN ('PAID','RESERVED','EXPIRED');

-- Operator-safe queue: no credentials, account keys, personal data or payment URLs.
CREATE VIEW business_payment_review AS
SELECT order_id,merchant_number,kind,provider,environment,status,amount_cents,currency,
 attempt_number,retry_count,reason,created_at,updated_at,next_check_at,
 substring(trace_context->>'traceparent' FROM 4 FOR 32) AS trace_id
FROM business_payment_operations WHERE NOT final;
