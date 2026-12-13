package main

import "context"

// The documented callback is unsigned and grants no financial rights. A known
// pair can bring an existing healthy check forward, no earlier than one second
// after its last update.
func (b *business) sberCallback(ctx context.Context, raw string) (map[string]any, error) {
	callback, err := DecodeSberCallback([]byte(raw))
	if err != nil {
		return nil, err
	}
	_, err = b.db.Exec(ctx, `UPDATE business_payment_operations SET next_check_at=greatest(now(),updated_at+interval '1 second')
 WHERE provider='sber' AND environment='test' AND provider_id=$1 AND merchant_number=$2
 AND NOT final AND retry_count=0 AND status<>'MANUAL_REVIEW'
 AND (lease_until IS NULL OR lease_until<=now())
 AND next_check_at>greatest(now(),updated_at+interval '1 second')`, callback.ProviderID, callback.MerchantNumber)
	if err != nil {
		return nil, err
	}
	return map[string]any{"accepted": true}, nil
}
