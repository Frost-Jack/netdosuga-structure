package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"example.com/netdosuga/identity-service/internal/observe"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Keep the original table and column order for existing databases and fixtures.
const schema = `CREATE SCHEMA IF NOT EXISTS identity;
CREATE TABLE IF NOT EXISTS users(id text PRIMARY KEY,email text UNIQUE NOT NULL,name text NOT NULL,role text NOT NULL CHECK(role IN ('customer','vendor','admin')),password_hash text NOT NULL);
CREATE TABLE IF NOT EXISTS sessions(token_hash text PRIMARY KEY,user_id text NOT NULL REFERENCES users(id),expires_at timestamptz NOT NULL);
CREATE INDEX IF NOT EXISTS sessions_expiry ON sessions(expires_at);`

const upgrade = `
ALTER TABLE users ADD COLUMN IF NOT EXISTS created_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE users ADD COLUMN IF NOT EXISTS updated_at timestamptz NOT NULL DEFAULT now();
CREATE UNIQUE INDEX IF NOT EXISTS users_normalized_email ON users(lower(email));
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS id uuid NOT NULL DEFAULT gen_random_uuid();
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS created_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS revoked_at timestamptz;
CREATE UNIQUE INDEX IF NOT EXISTS sessions_id ON sessions(id);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user_id);
CREATE INDEX IF NOT EXISTS sessions_revoked ON sessions(revoked_at) WHERE revoked_at IS NOT NULL;
CREATE TABLE IF NOT EXISTS login_attempts(account_hash text PRIMARY KEY, attempts integer NOT NULL CHECK(attempts > 0), expires_at timestamptz NOT NULL);
CREATE INDEX IF NOT EXISTS login_attempts_expiry ON login_attempts(expires_at);`

func migrate(ctx context.Context, db *pgxpool.Pool, createSchema bool) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialize migrations even when multiple service replicas start together.
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(402739185)"); err != nil {
		return err
	}
	if createSchema {
		if _, err = tx.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS identity"); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations(version integer PRIMARY KEY)"); err != nil {
		return err
	}
	var applied bool
	if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=1)").Scan(&applied); err != nil {
		return err
	}
	if !applied {
		if _, err = tx.Exec(ctx, schema[len("CREATE SCHEMA IF NOT EXISTS identity;"):]); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, upgrade); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "INSERT INTO schema_migrations(version) VALUES(1)"); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

type postgresStore struct{ db *pgxpool.Pool }

func (p *postgresStore) register(ctx context.Context, u user, passwordHash, tokenHash string, ttl time.Duration) (sessionResult, error) {
	// Account and initial session are committed together, so failed session creation cannot leave a partial registration.
	var ttlExpiry time.Time
	err := p.db.QueryRow(ctx, `WITH new_user AS (
 INSERT INTO users(id,email,name,role,password_hash) VALUES($1,$2,$3,$4,$5) RETURNING id,created_at
 ), new_session AS (
 INSERT INTO sessions(token_hash,user_id,expires_at)
 SELECT $6,id,now()+($7::bigint * interval '1 microsecond') FROM new_user RETURNING expires_at
 ) SELECT new_user.created_at,new_session.expires_at FROM new_user CROSS JOIN new_session`,
		u.ID, u.Email, u.Name, u.Role, passwordHash, tokenHash, ttl.Microseconds()).Scan(&u.CreatedAt, &ttlExpiry)
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" && (pe.ConstraintName == "users_email_key" || pe.ConstraintName == "users_normalized_email") {
			return sessionResult{}, errEmailExists
		}
		return sessionResult{}, errUnavailable
	}
	return sessionResult{User: u, ExpiresAt: ttlExpiry}, nil
}

func (p *postgresStore) findUser(ctx context.Context, email string) (user, string, error) {
	var u user
	var hash string
	err := p.db.QueryRow(ctx, "SELECT id,email,name,role,password_hash,created_at FROM users WHERE lower(email)=$1", email).Scan(&u.ID, &u.Email, &u.Name, &u.Role, &hash, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return user{}, "", errNotFound
	}
	if err != nil {
		return user{}, "", errUnavailable
	}
	return u, hash, nil
}

func (p *postgresStore) createSession(ctx context.Context, u user, tokenHash string, ttl time.Duration) (sessionResult, error) {
	result := sessionResult{User: u}
	err := p.db.QueryRow(ctx, "INSERT INTO sessions(token_hash,user_id,expires_at) VALUES($1,$2,now()+($3::bigint * interval '1 microsecond')) RETURNING expires_at", tokenHash, u.ID, ttl.Microseconds()).Scan(&result.ExpiresAt)
	if err != nil {
		return sessionResult{}, errUnavailable
	}
	return result, nil
}

func (p *postgresStore) resolveSession(ctx context.Context, tokenHash string) (sessionResult, error) {
	var result sessionResult
	u := &result.User
	err := p.db.QueryRow(ctx, "SELECT u.id,u.email,u.name,u.role,u.created_at,s.expires_at FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.token_hash=$1 AND s.expires_at>now() AND s.revoked_at IS NULL", tokenHash).Scan(&u.ID, &u.Email, &u.Name, &u.Role, &u.CreatedAt, &result.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return sessionResult{}, errUnauthenticated
	}
	if err != nil {
		return sessionResult{}, errUnavailable
	}
	return result, nil
}

func (p *postgresStore) revokeSession(ctx context.Context, tokenHash string) error {
	if _, err := p.db.Exec(ctx, "UPDATE sessions SET revoked_at=now() WHERE token_hash=$1 AND revoked_at IS NULL", tokenHash); err != nil {
		return errUnavailable
	}
	return nil
}

func (p *postgresStore) allowLogin(ctx context.Context, account string) (bool, error) {
	var count int
	err := p.db.QueryRow(ctx, `INSERT INTO login_attempts(account_hash,attempts,expires_at) VALUES($1,1,now()+interval '1 minute')
 ON CONFLICT(account_hash) DO UPDATE SET
 attempts=CASE WHEN login_attempts.expires_at<=now() THEN 1 ELSE least(login_attempts.attempts+1,21) END,
 expires_at=CASE WHEN login_attempts.expires_at<=now() THEN excluded.expires_at ELSE login_attempts.expires_at END
 RETURNING attempts`, account).Scan(&count)
	if err != nil {
		return false, errUnavailable
	}
	return count <= 20, nil
}

func (p *postgresStore) resetLogin(ctx context.Context, account string) error {
	if _, err := p.db.Exec(ctx, "DELETE FROM login_attempts WHERE account_hash=$1", account); err != nil {
		return errUnavailable
	}
	return nil
}

func (p *postgresStore) cleanup(ctx context.Context) error {
	if _, err := p.db.Exec(ctx, "DELETE FROM sessions WHERE expires_at<=now() OR revoked_at<=now()-interval '1 day'"); err != nil {
		return err
	}
	_, err := p.db.Exec(ctx, "DELETE FROM login_attempts WHERE expires_at<=now()")
	return err
}

func cleanupSessions(ctx context.Context, p *postgresStore, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cycle, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := p.cleanup(cycle); err != nil && ctx.Err() == nil {
				logger.Error("session maintenance failed")
			}
			cancel()
		}
	}
}

func seed(ctx context.Context, db *pgxpool.Pool) error {
	password := observe.Env("MVP_SEED_PASSWORD", "demo12345")
	if len(password) < 8 || len(password) > 72 {
		return fmt.Errorf("MVP_SEED_PASSWORD must be 8..72 bytes")
	}
	hash, err := (cryptoSecurity{}).hashPassword(password)
	if err != nil {
		return err
	}
	for _, u := range []user{
		{ID: "customer-demo", Email: "buyer@netdosuga.local", Name: "Покупатель", Role: "customer"},
		{ID: "customer-two", Email: "buyer2@netdosuga.local", Name: "Покупатель 2", Role: "customer"},
		{ID: "vendor-demo", Email: "vendor@netdosuga.local", Name: "Организатор", Role: "vendor"},
		{ID: "vendor-two", Email: "vendor2@netdosuga.local", Name: "Организатор 2", Role: "vendor"},
		{ID: "admin-demo", Email: "admin@netdosuga.local", Name: "Модератор", Role: "admin"},
	} {
		if _, err = db.Exec(ctx, "INSERT INTO users(id,email,name,role,password_hash) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING", u.ID, u.Email, u.Name, u.Role, hash); err != nil {
			return err
		}
	}
	return nil
}
