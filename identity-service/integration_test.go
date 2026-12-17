package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestIdentityDatabase(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, e := pgxpool.New(ctx, url)
	if e != nil {
		t.Fatal(e)
	}
	defer admin.Close()
	name := "identity_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, e = admin.Exec(ctx, "CREATE SCHEMA "+name); e != nil {
		t.Fatal(e)
	}
	defer admin.Exec(ctx, "DROP SCHEMA "+name+" CASCADE")
	cfg, e := pgxpool.ParseConfig(url)
	if e != nil {
		t.Fatal(e)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	db, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if _, e = db.Exec(ctx, strings.TrimPrefix(schema, "CREATE SCHEMA IF NOT EXISTS identity;")); e != nil {
		t.Fatal(e)
	}
	legacyToken := strings.Repeat("a", 64)
	if _, e = db.Exec(ctx, "INSERT INTO users(id,email,name,role,password_hash) VALUES('legacy','legacy@example.test','Legacy','customer','fixture')"); e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(ctx, "INSERT INTO sessions(token_hash,user_id,expires_at) VALUES($1,'legacy',now()+interval '1 hour')", hashToken(legacyToken)); e != nil {
		t.Fatal(e)
	}
	if e = migrate(ctx, db, false); e != nil {
		t.Fatal(e)
	}
	if e = seed(ctx, db); e != nil {
		t.Fatal(e)
	}
	s := &server{service: newService(&postgresStore{db: db}, 24*time.Hour, 8), attempts: map[string]limitEntry{}}
	if e = migrate(ctx, db, false); e != nil {
		t.Fatal(e)
	}
	replica := newService(&postgresStore{db: db}, 24*time.Hour, 8)
	if result, err := replica.resolve(ctx, legacyToken); err != nil || result.User.ID != "legacy" || result.User.CreatedAt.IsZero() {
		t.Fatal("legacy session lost during migration", err)
	}
	call := func(path, body, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1"
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		if path == "/v1/session" || path == "/v1/logout" {
			s.resolve(w, r)
		} else {
			s.auth(w, r)
		}
		return w
	}
	var token string
	for _, role := range []string{"customer", "vendor"} {
		body := fmt.Sprintf(`{"email":"%s@example.local","password":"demo12345","name":"Demo","role":"%s"}`, role, role)
		w := call("/v1/register", body, "")
		if w.Code != 201 {
			t.Fatal(w.Code, w.Body.String())
		}
		var out struct {
			Token string `json:"session_token"`
		}
		json.Unmarshal(w.Body.Bytes(), &out)
		token = out.Token
		if token == "" {
			t.Fatal("missing token")
		}
		var hash, storedRole string
		if err := db.QueryRow(ctx, "SELECT role,password_hash FROM users WHERE email=$1", role+"@example.local").Scan(&storedRole, &hash); err != nil {
			t.Fatal(err)
		}
		if storedRole != role || bcrypt.CompareHashAndPassword([]byte(hash), []byte("demo12345")) != nil {
			t.Fatal("stored role or password hash does not match registration")
		}
	}
	if w := call("/v1/login", `{"email":"vendor@example.local","password":"incorrect"}`, ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := call("/v1/session", "", token); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	var rawStored int
	if e = db.QueryRow(ctx, "SELECT count(*) FROM sessions WHERE token_hash=$1", token).Scan(&rawStored); e != nil || rawStored != 0 {
		t.Fatal("raw token persisted", e)
	}
	if w := call("/v1/logout", "", token); w.Code != 204 {
		t.Fatal(w.Code)
	}
	if w := call("/v1/logout", "", token); w.Code != 204 {
		t.Fatal("logout is not idempotent", w.Code)
	}
	if w := call("/v1/session", "", token); w.Code != 401 {
		t.Fatal("logout did not revoke", w.Code)
	}
	w := call("/v1/login", `{"email":"buyer@netdosuga.local","password":"demo12345"}`, "")
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var out struct {
		Token string `json:"session_token"`
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	if _, e = db.Exec(ctx, "UPDATE sessions SET expires_at=now()-interval '1 second' WHERE token_hash=$1", hashToken(out.Token)); e != nil {
		t.Fatal(e)
	}
	if w := call("/v1/session", "", out.Token); w.Code != 401 {
		t.Fatal("expired session accepted")
	}
	t.Run("N04 normalized login key and window", func(t *testing.T) {
		for n := range 20 {
			body := `{"email":" CUSTOMER@EXAMPLE.LOCAL ","password":"wrong-password"}`
			if n%2 == 0 {
				body = `{"email":"customer@example.local","password":"wrong-password"}`
			}
			if w := call("/v1/login", body, ""); w.Code != 401 {
				t.Fatalf("attempt %d returned %d", n+1, w.Code)
			}
		}
		if _, err := replica.login(ctx, credentials{Email: "customer@example.local", Password: "wrong-password"}); err != errRateLimited {
			t.Fatal("shared rate limit did not apply", err)
		}
		if w := call("/v1/login", `{"email":"customer@example.local","password":"wrong-password"}`, ""); w.Code != 429 {
			t.Fatalf("attempt 21 returned %d", w.Code)
		}
		if _, err := db.Exec(ctx, "UPDATE login_attempts SET expires_at=now()-interval '1 second' WHERE account_hash=$1", hashToken("customer@example.local")); err != nil {
			t.Fatal(err)
		}
		if w := call("/v1/login", `{"email":"customer@example.local","password":"wrong-password"}`, ""); w.Code != 401 {
			t.Fatalf("expired window returned %d", w.Code)
		}
	})
	t.Run("N04 successful login resets the counter", func(t *testing.T) {
		key := hashToken("vendor@example.local")
		if _, err := db.Exec(ctx, "INSERT INTO login_attempts(account_hash,attempts,expires_at) VALUES($1,19,now()+interval '1 minute') ON CONFLICT(account_hash) DO UPDATE SET attempts=19,expires_at=excluded.expires_at", key); err != nil {
			t.Fatal(err)
		}
		if w := call("/v1/login", `{"email":"vendor@example.local","password":"demo12345"}`, ""); w.Code != 200 {
			t.Fatalf("valid attempt at limit returned %d", w.Code)
		}
		var count int
		if err := db.QueryRow(ctx, "SELECT count(*) FROM login_attempts WHERE account_hash=$1", key).Scan(&count); err != nil || count != 0 {
			t.Fatal("successful login did not clear failed attempts")
		}
	})
	t.Run("concurrent registration and current user", func(t *testing.T) {
		input := credentials{Email: "  PARALLEL@example.test ", Name: "Parallel", Role: "customer", Password: "long-test-password"}
		type outcome struct {
			result sessionResult
			err    error
		}
		results := make(chan outcome, 2)
		for _, instance := range []*service{s.service, replica} {
			go func(svc *service) { result, err := svc.register(ctx, input); results <- outcome{result, err} }(instance)
		}
		var successful sessionResult
		var success, conflicts int
		for range 2 {
			result := <-results
			switch result.err {
			case nil:
				success++
				successful = result.result
			case errEmailExists:
				conflicts++
			default:
				t.Fatal(result.err)
			}
		}
		if success != 1 || conflicts != 1 {
			t.Fatalf("success=%d conflicts=%d", success, conflicts)
		}
		current, err := replica.resolve(ctx, successful.Token)
		if err != nil || current.User.Email != "parallel@example.test" || current.User.ID != successful.User.ID || current.User.CreatedAt.IsZero() || current.Token != "" {
			t.Fatal("invalid current user", err)
		}
		if _, err = replica.resolve(ctx, strings.Repeat("b", 64)); err != errUnauthenticated {
			t.Fatal("unknown token accepted", err)
		}
		if _, err = replica.login(ctx, credentials{Email: "unknown@example.test", Password: "incorrect"}); err != errWrongPassword {
			t.Fatal("unknown account returned distinct error", err)
		}
		if _, err = replica.register(ctx, credentials{Email: "admin@example.test", Name: "Admin", Role: "admin", Password: "long-test-password"}); err != errInvalidCredentials {
			t.Fatal("admin registration accepted", err)
		}
	})
	t.Run("seed preserves password and cleanup", func(t *testing.T) {
		var before, after string
		if e = db.QueryRow(ctx, "SELECT password_hash FROM users WHERE id='customer-demo'").Scan(&before); e != nil {
			t.Fatal(e)
		}
		t.Setenv("MVP_SEED_PASSWORD", "different-demo-password")
		if e = seed(ctx, db); e != nil {
			t.Fatal(e)
		}
		if e = db.QueryRow(ctx, "SELECT password_hash FROM users WHERE id='customer-demo'").Scan(&after); e != nil || before != after {
			t.Fatal("seed overwrote credentials", e)
		}
		if e = (&postgresStore{db: db}).cleanup(ctx); e != nil {
			t.Fatal(e)
		}
		var count int
		if e = db.QueryRow(ctx, "SELECT count(*) FROM sessions WHERE expires_at<=now()").Scan(&count); e != nil || count != 0 {
			t.Fatal("expired sessions remain", e)
		}
	})
	testGRPC(t, s)
}
