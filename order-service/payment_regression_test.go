package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/netdosuga/order-service/api"
	"example.com/netdosuga/order-service/internal/observe"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func regressionDatabase(t *testing.T) *pgxpool.Pool {
	return regressionDatabaseVersion(t, 7)
}

func regressionDatabaseVersion(t *testing.T, version int) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := "regression_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	cfg.ConnConfig.Tracer = observe.QueryTracer{}
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(); admin.Exec(ctx, "DROP SCHEMA "+name+" CASCADE"); admin.Close() })
	if version == 7 {
		if err = migrate(ctx, db); err != nil {
			t.Fatal(err)
		}
	} else {
		var legacy string
		for _, name := range []string{"001_demo_receipts.sql", "002_business.sql", "003_sessions_payments_expiry.sql", "004_payment_intents.sql", "005_refund_intents.sql", "006_legacy_paid_fixture.sql"} {
			sql, e := migrationSQL(name)
			if e != nil {
				t.Fatal(e)
			}
			legacy += sql
		}
		if _, err = db.Exec(ctx, legacy+`CREATE TABLE schema_migrations(version int PRIMARY KEY,applied_at timestamptz NOT NULL DEFAULT now()); INSERT INTO schema_migrations(version) SELECT generate_series(1,6);`); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestPaymentDatabaseRegression(t *testing.T) {
	t.Run("HTTP_payment_does_not_hold_order_lock", func(t *testing.T) {
		db := regressionDatabase(t)
		ctx := context.Background()
		if _, err := db.Exec(ctx, "INSERT INTO business_orders(id,customer_id,status,total_cents,commission_cents,idempotency_key) VALUES('lock-case','customer-demo','RESERVED',100,10,'lock-case')"); err != nil {
			t.Fatal(err)
		}
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		defer unblock()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			json.NewEncoder(w).Encode(map[string]any{"mock": true, "status": "SUCCEEDED", "payment_id": "payment-lock-case", "order_id": "lock-case", "amount_cents": 100})
		}))
		defer server.Close()
		b := &business{db: db, base: server.URL, client: server.Client()}
		go func() {
			_, err := b.command(ctx, &api.ShopRequest{Actor: "customer-demo", Operation: "orders.pay", Id: "lock-case"}, "customer")
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("payment HTTP not started")
		}
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, "SET LOCAL lock_timeout='100ms'"); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, "SELECT id FROM business_orders WHERE id='lock-case' FOR UPDATE")
		tx.Rollback(ctx)
		unblock()
		<-done
		if err != nil {
			t.Fatalf("provider HTTP holds database order lock: %v", err)
		}
	})
	t.Run("poison_expiry_does_not_block_next_order", func(t *testing.T) {
		db := regressionDatabase(t)
		ctx := context.Background()
		for i, id := range []string{"poison", "next"} {
			if _, err := db.Exec(ctx, "INSERT INTO business_orders(id,customer_id,status,total_cents,commission_cents,idempotency_key,expires_at) VALUES($1,'customer-demo','RESERVED',100,10,$1,now()-($2::int * interval '1 minute'))", id, 2-i); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(ctx, "INSERT INTO business_payment_attempts(order_id,amount_cents) VALUES('poison',100)"); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"code":"DATABASE_UNAVAILABLE"}`)
		}))
		defer server.Close()
		b := &business{db: db, base: server.URL, client: server.Client()}
		_ = b.expire(ctx)
		_ = b.expire(ctx)
		var state string
		if err := db.QueryRow(ctx, "SELECT status FROM business_orders WHERE id='next'").Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "EXPIRED" {
			t.Fatalf("next expired order blocked by poison provider operation: %s", state)
		}
	})
	t.Run("SQL_poison_expiry_does_not_block_next_order", func(t *testing.T) {
		db := regressionDatabase(t)
		ctx := context.Background()
		for i, id := range []string{"poison-db", "next-db"} {
			if _, err := db.Exec(ctx, "INSERT INTO business_orders(id,customer_id,status,total_cents,commission_cents,idempotency_key,expires_at) VALUES($1,'customer-demo','RESERVED',100,10,$1,now()-($2::int * interval '1 minute'))", id, 2-i); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(ctx, "INSERT INTO business_items VALUES($1,'offer-demo-1','vendor-demo','Expiry fixture',1,100,100,10)", id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(ctx, `UPDATE business_offers SET capacity=2,available=0 WHERE id='offer-demo-1'; CREATE FUNCTION reject_one_expiry() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.payload->>'order_id'='poison-db' AND NEW.payload->>'event_type'='order.expired' THEN RAISE EXCEPTION 'expiry fixture unavailable'; END IF; RETURN NEW; END $$; CREATE TRIGGER reject_one_expiry BEFORE INSERT ON business_outbox FOR EACH ROW EXECUTE FUNCTION reject_one_expiry();`); err != nil {
			t.Fatal(err)
		}
		b := &business{db: db}
		if err := b.expire(ctx); err == nil {
			t.Fatal("SQL expiry failure was ignored")
		}
		var first, second string
		var stock, events int
		db.QueryRow(ctx, "SELECT status FROM business_orders WHERE id='poison-db'").Scan(&first)
		db.QueryRow(ctx, "SELECT status FROM business_orders WHERE id='next-db'").Scan(&second)
		db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&stock)
		db.QueryRow(ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'event_type'='order.expired'").Scan(&events)
		if first != "RESERVED" || second != "EXPIRED" || stock != 1 || events != 1 {
			t.Fatal("SQL poison blocked subsequent expiry or partially released failed order", first, second, stock, events)
		}
		if err := b.expire(ctx); err == nil {
			t.Fatal("persistent SQL expiry failure was ignored")
		}
		if _, err := db.Exec(ctx, "DROP TRIGGER reject_one_expiry ON business_outbox; DROP FUNCTION reject_one_expiry()"); err != nil {
			t.Fatal(err)
		}
		if err := b.expire(ctx); err != nil {
			t.Fatal(err)
		}
		db.QueryRow(ctx, "SELECT available FROM business_offers WHERE id='offer-demo-1'").Scan(&stock)
		db.QueryRow(ctx, "SELECT count(*) FROM business_outbox WHERE payload->>'event_type'='order.expired'").Scan(&events)
		if stock != 2 || events != 2 {
			t.Fatal("failed expiry did not catch up exactly once", stock, events)
		}
		t.Log("SQL poison preserved its reserve; next expiry committed once; removed poison caught up once")
	})
}
