package main

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func addExpiredBatchFixture(t *testing.T, db *pgxpool.Pool, id, offer string, ageSeconds int) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.Exec(ctx, "INSERT INTO business_orders(id,customer_id,status,total_cents,commission_cents,idempotency_key,expires_at) VALUES($1,'customer-demo','RESERVED',100,10,$1,now()-($2::int * interval '1 second'))", id, ageSeconds); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO business_items VALUES($1,$2,'vendor-demo','Expiry batch fixture',1,100,100,10)", id, offer); err != nil {
		t.Fatal(err)
	}
}

func waitExpiryFixture(t *testing.T, db *pgxpool.Pool, id string, limit time.Duration) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		var status string
		if err := db.QueryRow(ctx, "SELECT status FROM business_orders WHERE id=$1", id).Scan(&status); err != nil {
			return false
		}
		if status == "EXPIRED" {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
	return false
}

func TestReservationExpiryBatchDatabase(t *testing.T) {
	t.Run("twenty_locked_early_reserves_do_not_starve_twenty_first_independent_order", func(t *testing.T) {
		db := regressionDatabase(t)
		ctx := context.Background()
		for i := 0; i < 20; i++ {
			addExpiredBatchFixture(t, db, fmt.Sprintf("blocked-batch-%02d", i), "offer-demo-1", 120+i)
		}
		addExpiredBatchFixture(t, db, "independent-batch-21", "offer-demo-2", 60)
		if _, err := db.Exec(ctx, "UPDATE business_offers SET capacity=20,available=0 WHERE id='offer-demo-1'; UPDATE business_offers SET capacity=1,available=0 WHERE id='offer-demo-2'"); err != nil {
			t.Fatal(err)
		}
		lock, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Rollback(ctx)
		if _, err = lock.Exec(ctx, "SELECT id FROM business_offers WHERE id='offer-demo-1' FOR UPDATE"); err != nil {
			t.Fatal(err)
		}
		b := &business{db: db}
		for pass := 0; pass < 2; pass++ {
			if err = b.expire(ctx); err == nil {
				t.Fatal("blocked batch did not report its diagnostic failure")
			}
		}
		var independent string
		var stillReserved, firstStock, secondStock, events int
		if err = db.QueryRow(ctx, "SELECT status FROM business_orders WHERE id='independent-batch-21'").Scan(&independent); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT count(*) FROM business_orders WHERE id LIKE 'blocked-batch-%' AND status='RESERVED'").Scan(&stillReserved); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&firstStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-2'").Scan(&secondStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'event_type'='order.expired'").Scan(&events); err != nil {
			t.Fatal(err)
		}
		if independent != "EXPIRED" || stillReserved != 20 || firstStock != 0 || secondStock != 1 || events != 1 {
			t.Fatal("twenty failed head records starved the independent expiry", independent, stillReserved, firstStock, secondStock, events)
		}
		if err = lock.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err = b.expire(ctx); err != nil {
			t.Fatal(err)
		}
		if err = b.expire(ctx); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT count(*) FROM business_orders WHERE status='EXPIRED'").Scan(&stillReserved); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&firstStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-2'").Scan(&secondStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'event_type'='order.expired'").Scan(&events); err != nil {
			t.Fatal(err)
		}
		if stillReserved != 21 || firstStock != 20 || secondStock != 1 || events != 21 {
			t.Fatal("unlocked batch did not expire exactly once", stillReserved, firstStock, secondStock, events)
		}
	})
	t.Run("cursor_crosses_timeboxed_poison_then_wraps_to_recovered_head_and_new_reserve", func(t *testing.T) {
		db := regressionDatabase(t)
		ctx := context.Background()
		addExpiredBatchFixture(t, db, "cursor-head", "offer-demo-1", 120)
		addExpiredBatchFixture(t, db, "cursor-independent", "offer-demo-2", 60)
		if _, err := db.Exec(ctx, "UPDATE business_offers SET capacity=1,available=0 WHERE id IN ('offer-demo-1','offer-demo-2')"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `CREATE FUNCTION block_expiry_head() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.payload->>'event_type'='order.expired' AND NEW.payload->>'order_id'='cursor-head' THEN PERFORM pg_advisory_xact_lock(81290402); END IF; RETURN NEW; END $$; CREATE TRIGGER block_expiry_head BEFORE INSERT ON business_outbox FOR EACH ROW EXECUTE FUNCTION block_expiry_head();`); err != nil {
			t.Fatal(err)
		}
		lock, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Rollback(ctx)
		if _, err = lock.Exec(ctx, "SELECT pg_advisory_xact_lock(81290402)"); err != nil {
			t.Fatal(err)
		}
		b := &business{db: db}
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { b.reservationExpiry(runCtx); close(done) }()
		defer func() { stop(); <-done }()
		if !waitExpiryFixture(t, db, "cursor-independent", 8*time.Second) {
			t.Fatal("timeboxed poisoned head prevented progress between expiry passes")
		}
		var head string
		var firstStock, secondStock int
		if err = db.QueryRow(ctx, "SELECT status FROM business_orders WHERE id='cursor-head'").Scan(&head); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&firstStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-2'").Scan(&secondStock); err != nil {
			t.Fatal(err)
		}
		if head != "RESERVED" || firstStock != 0 || secondStock != 1 {
			t.Fatal("poisoned head was partially released", head, firstStock, secondStock)
		}
		addExpiredBatchFixture(t, db, "cursor-new-control", "offer-demo-3", 30)
		if _, err = db.Exec(ctx, "UPDATE business_offers SET capacity=1,available=0 WHERE id='offer-demo-3'"); err != nil {
			t.Fatal(err)
		}
		if err = lock.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if !waitExpiryFixture(t, db, "cursor-head", 8*time.Second) || !waitExpiryFixture(t, db, "cursor-new-control", 8*time.Second) {
			t.Fatal("cursor failed to wrap to the recovered head or reach the new reserve")
		}
		stop()
		<-done
		var thirdStock, events int
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&firstStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-2'").Scan(&secondStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-3'").Scan(&thirdStock); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow(ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'event_type'='order.expired'").Scan(&events); err != nil {
			t.Fatal(err)
		}
		if firstStock != 1 || secondStock != 1 || thirdStock != 1 || events != 3 {
			t.Fatal("cursor recovery duplicated expiry effects", firstStock, secondStock, thirdStock, events)
		}
	})
}

func TestPaymentCombinedRecoveryDatabase(t *testing.T) {
	t.Run("late_charge_after_expiry_rollback_refunds_once_and_preserves_resold_paid_seat", func(t *testing.T) {
		f := newLifecycleFixture(t)
		if _, err := f.db.Exec(f.ctx, "UPDATE business_offers SET capacity=1,available=1 WHERE id='offer-demo-1'"); err != nil {
			t.Fatal(err)
		}
		first := f.checkout("customer-demo")
		id := first["id"].(string)
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		defer unblock()
		f.p.register = func(r paymentRequest) (paymentResult, error) {
			if r.OrderID == id {
				close(started)
				<-release
			}
			return lifecycleResult(r, "SUCCEEDED"), nil
		}
		go func() { _, err := f.call("customer-demo", "orders.pay", id, `{}`); done <- err }()
		<-started
		if _, err := f.db.Exec(f.ctx, `UPDATE business_orders SET expires_at=now()-interval '1 second' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.Exec(f.ctx, `CREATE FUNCTION reject_combined_expiry() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.payload->>'event_type'='order.expired' THEN RAISE EXCEPTION 'combined expiry fixture'; END IF; RETURN NEW; END $$; CREATE TRIGGER reject_combined_expiry BEFORE INSERT ON business_outbox FOR EACH ROW EXECUTE FUNCTION reject_combined_expiry();`); err != nil {
			t.Fatal(err)
		}
		if err := f.b.expire(f.ctx); err == nil {
			t.Fatal("local expiry failure was ignored")
		}
		var state string
		var stock, expiredEvents int
		if err := f.db.QueryRow(f.ctx, "SELECT status FROM business_orders WHERE id=$1", id).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRow(f.ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&stock); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRow(f.ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'event_type'='order.expired'").Scan(&expiredEvents); err != nil {
			t.Fatal(err)
		}
		if state != "RESERVED" || stock != 0 || expiredEvents != 0 {
			t.Fatal("failed expiry partially released its reserve", state, stock, expiredEvents)
		}
		if _, err := f.db.Exec(f.ctx, "DROP TRIGGER reject_combined_expiry ON business_outbox; DROP FUNCTION reject_combined_expiry()"); err != nil {
			t.Fatal(err)
		}
		if err := f.b.expire(f.ctx); err != nil {
			t.Fatal(err)
		}
		second := f.checkout("customer-two")
		secondID := second["id"].(string)
		f.must("customer-two", "orders.pay", secondID, `{}`)
		unblock()
		if err := <-done; err != (problem{409, "RESERVATION_EXPIRED"}) {
			t.Fatal("late charge result", err)
		}
		f.b = &business{db: f.db, provider: f.p}
		f.due(id)
		f.step()
		f.step()
		recovered := f.must("customer-demo", "orders.get", id, `{}`)["order"].(map[string]any)
		resold := f.must("customer-two", "orders.get", secondID, `{}`)["order"].(map[string]any)
		var originalPaid, secondPaid int
		if err := f.db.QueryRow(f.ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&stock); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRow(f.ctx, "SELECT count(*) FILTER(WHERE payload->>'event_type'='order.expired'),count(*) FILTER(WHERE payload->>'event_type'='order.paid') FROM business_outbox WHERE payload->>'order_id'=$1", id).Scan(&expiredEvents, &originalPaid); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRow(f.ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'event_type'='order.paid' AND payload->>'order_id'=$1", secondID).Scan(&secondPaid); err != nil {
			t.Fatal(err)
		}
		tickets := resold["tickets"].([]map[string]any)
		if recovered["status"] != "EXPIRED" || len(recovered["tickets"].([]map[string]any)) != 0 || recovered["refund"].(map[string]any)["status"] != "REFUNDED" || f.p.refunds.Load() != 1 || stock != 0 || resold["status"] != "PAID" || len(tickets) != 1 || tickets[0]["status"] != "VALID" || expiredEvents != 1 || originalPaid != 0 || secondPaid != 1 {
			t.Fatal("combined expiry recovery/refund altered the resold paid seat", stock, expiredEvents, originalPaid, secondPaid, f.p.refunds.Load())
		}
	})
}
