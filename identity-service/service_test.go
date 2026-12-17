package main

import (
	"context"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type stubStore struct {
	identityStore
	registered              user
	passwordHash, tokenHash string
	loginUser               user
	loginHash               string
	findErr                 error
	rateAllowed             bool
	rateErr                 error
	sessionCount            int
}

func (s *stubStore) register(_ context.Context, u user, passwordHash, tokenHash string, ttl time.Duration) (sessionResult, error) {
	s.registered = u
	s.passwordHash = passwordHash
	s.tokenHash = tokenHash
	return sessionResult{User: u, ExpiresAt: time.Now().Add(ttl)}, nil
}

func (s *stubStore) allowLogin(context.Context, string) (bool, error) {
	return s.rateAllowed, s.rateErr
}
func (s *stubStore) resetLogin(context.Context, string) error { return nil }
func (s *stubStore) findUser(context.Context, string) (user, string, error) {
	return s.loginUser, s.loginHash, s.findErr
}
func (s *stubStore) createSession(_ context.Context, u user, hash string, ttl time.Duration) (sessionResult, error) {
	s.sessionCount++
	s.tokenHash = hash
	return sessionResult{User: u, ExpiresAt: time.Now().Add(ttl)}, nil
}

func TestServiceRegistrationPolicy(t *testing.T) {
	ctx := context.Background()
	store := &stubStore{}
	svc := newService(store, time.Hour, 15)
	for _, input := range []credentials{
		{Email: "a@example.test", Name: "Name", Role: "admin", Password: "long-test-password"},
		{Email: "a@example.test", Name: "Name", Role: "vendor", Password: "demo12345"},
	} {
		if _, err := svc.register(ctx, input); err != errInvalidCredentials {
			t.Fatal("registration policy was bypassed", err)
		}
	}
	password := "long-test-password"
	result, err := svc.register(ctx, credentials{Email: " A@Example.Test ", Name: " Name ", Role: "vendor", Password: password})
	if err != nil {
		t.Fatal(err)
	}
	if store.registered.Email != "a@example.test" || store.registered.Name != "Name" || store.registered.Role != "vendor" || store.registered.ID == "" {
		t.Fatal("invalid stored user")
	}
	if !validToken(result.Token) || store.tokenHash != hashToken(result.Token) || store.passwordHash == password || bcrypt.CompareHashAndPassword([]byte(store.passwordHash), []byte(password)) != nil {
		t.Fatal("invalid credential storage")
	}
}

func TestServiceLoginOutcomes(t *testing.T) {
	ctx := context.Background()
	password := "test-password"
	hash, err := (cryptoSecurity{}).hashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	c := credentials{Email: "a@example.test", Password: password}
	for _, tc := range []struct {
		name  string
		store stubStore
		want  error
	}{
		{"known", stubStore{rateAllowed: true, loginUser: user{ID: "by-id", Role: "customer"}, loginHash: hash}, nil},
		{"incorrect", stubStore{rateAllowed: true, loginHash: "invalid"}, errWrongPassword},
		{"unknown", stubStore{rateAllowed: true, findErr: errNotFound}, errWrongPassword},
		{"database unavailable", stubStore{rateAllowed: true, findErr: errUnavailable}, errUnavailable},
		{"limiter unavailable", stubStore{rateErr: errUnavailable}, errUnavailable},
		{"rate limited", stubStore{}, errRateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newService(&tc.store, time.Hour, 15)
			result, err := svc.login(ctx, c)
			if err != tc.want {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err == nil {
				if result.User.ID != "by-id" || tc.store.sessionCount != 1 || tc.store.tokenHash != hashToken(result.Token) {
					t.Fatal("successful login did not persist a session")
				}
			} else if tc.store.sessionCount != 0 || result.Token != "" {
				t.Fatal("failed login created a session")
			}
		})
	}
}
