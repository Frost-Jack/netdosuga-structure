package main

import (
	"context"
	"errors"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
)

type user struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

type credentials struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Name     string `json:"name"`
	Role     string `json:"role"`
}

type sessionResult struct {
	User      user      `json:"user"`
	Token     string    `json:"session_token,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

var (
	errInvalidCredentials = errors.New("INVALID_CREDENTIALS")
	errUnauthenticated    = errors.New("UNAUTHENTICATED")
	errWrongPassword      = errors.New("INVALID_CREDENTIALS")
	errEmailExists        = errors.New("EMAIL_EXISTS")
	errRateLimited        = errors.New("RATE_LIMITED")
	errUnavailable        = errors.New("UNAVAILABLE")
	errInternal           = errors.New("INTERNAL")
	errNotFound           = errors.New("NOT_FOUND")
)

func validate(c *credentials, register bool) bool {
	return validateCredentials(c, register, 8)
}

func validateCredentials(c *credentials, register bool, minimum int) bool {
	c.Email = strings.ToLower(strings.TrimSpace(c.Email))
	if len(c.Email) > 254 || !utf8.ValidString(c.Email) || len(c.Password) < 8 || len(c.Password) > 72 || !utf8.ValidString(c.Password) {
		return false
	}
	a, err := mail.ParseAddress(c.Email)
	if err != nil || a.Address != c.Email {
		return false
	}
	if register {
		c.Name = strings.TrimSpace(c.Name)
		return c.Name != "" && len(c.Name) <= 128 && !strings.ContainsRune(c.Name, 0) && utf8.ValidString(c.Name) &&
			(minimum <= 8 || utf8.RuneCountInString(c.Password) >= minimum) && (c.Role == "customer" || c.Role == "vendor")
	}
	return true
}

type identityStore interface {
	register(context.Context, user, string, string, time.Duration) (sessionResult, error)
	findUser(context.Context, string) (user, string, error)
	createSession(context.Context, user, string, time.Duration) (sessionResult, error)
	resolveSession(context.Context, string) (sessionResult, error)
	revokeSession(context.Context, string) error
	allowLogin(context.Context, string) (bool, error)
	resetLogin(context.Context, string) error
}

type security interface {
	hashPassword(string) (string, error)
	verifyPassword(string, string) bool
	newID() string
	newToken() (string, error)
}

type service struct {
	store           identityStore
	security        security
	ttl             time.Duration
	registrationMin int
}

func newService(store identityStore, ttl time.Duration, minimum int) *service {
	return &service{store: store, security: cryptoSecurity{}, ttl: ttl, registrationMin: minimum}
}

func (s *service) register(ctx context.Context, c credentials) (sessionResult, error) {
	if !validateCredentials(&c, true, s.registrationMin) {
		return sessionResult{}, errInvalidCredentials
	}
	_, span := otel.Tracer("identity-service").Start(ctx, "password.hash")
	password, err := s.security.hashPassword(c.Password)
	span.End()
	if err != nil {
		return sessionResult{}, errInternal
	}
	u := user{ID: s.security.newID(), Email: c.Email, Name: c.Name, Role: c.Role}
	token, err := s.security.newToken()
	if err != nil {
		return sessionResult{}, errInternal
	}
	ctx, span = otel.Tracer("identity-service").Start(ctx, "session.create")
	defer span.End()
	result, err := s.store.register(ctx, u, password, hashToken(token), s.ttl)
	if err != nil {
		return sessionResult{}, err
	}
	result.Token = token
	return result, nil
}

func (s *service) login(ctx context.Context, c credentials) (sessionResult, error) {
	if !validateCredentials(&c, false, 8) {
		return sessionResult{}, errInvalidCredentials
	}
	allowed, err := s.store.allowLogin(ctx, hashToken(c.Email))
	if err != nil {
		return sessionResult{}, err
	}
	if !allowed {
		return sessionResult{}, errRateLimited
	}
	u, hash, err := s.store.findUser(ctx, c.Email)
	if err != nil && !errors.Is(err, errNotFound) {
		return sessionResult{}, err
	}
	if errors.Is(err, errNotFound) {
		hash = "$2a$10$C6UzMDM.H6dfI/f/IKcEe.5J2t7.8e6gOSM1P7LkWcFKgLtSCKQHe"
	}
	_, span := otel.Tracer("identity-service").Start(ctx, "password.verify")
	matched := s.security.verifyPassword(hash, c.Password)
	span.End()
	if errors.Is(err, errNotFound) || !matched {
		return sessionResult{}, errWrongPassword
	}
	token, err := s.security.newToken()
	if err != nil {
		return sessionResult{}, errInternal
	}
	if err = s.store.resetLogin(ctx, hashToken(c.Email)); err != nil {
		return sessionResult{}, err
	}
	ctx, span = otel.Tracer("identity-service").Start(ctx, "session.create")
	defer span.End()
	result, err := s.store.createSession(ctx, u, hashToken(token), s.ttl)
	if err != nil {
		return sessionResult{}, err
	}
	result.Token = token
	return result, nil
}

func (s *service) resolve(ctx context.Context, token string) (sessionResult, error) {
	if !validToken(token) {
		return sessionResult{}, errUnauthenticated
	}
	ctx, span := otel.Tracer("identity-service").Start(ctx, "session.lookup")
	defer span.End()
	return s.store.resolveSession(ctx, hashToken(token))
}

func (s *service) logout(ctx context.Context, token string) error {
	if !validToken(token) {
		return nil
	}
	ctx, span := otel.Tracer("identity-service").Start(ctx, "session.revoke")
	defer span.End()
	return s.store.revokeSession(ctx, hashToken(token))
}
