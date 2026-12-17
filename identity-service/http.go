package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"example.com/netdosuga/identity-service/internal/observe"
)

type limitEntry struct {
	count int
	until time.Time
}

type server struct {
	service  *service
	mu       sync.Mutex
	attempts map[string]limitEntry
}

func (s *server) allowed(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.attempts {
		if !now.Before(v.until) {
			delete(s.attempts, k)
		}
	}
	v, exists := s.attempts[key]
	if !exists {
		if len(s.attempts) >= 10000 {
			return false
		}
		v.until = now.Add(time.Minute)
	}
	if v.count >= 20 {
		return false
	}
	v.count++
	s.attempts[key] = v
	return true
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if v != nil {
		json.NewEncoder(w).Encode(v)
	}
}

func failure(w http.ResponseWriter, status int, code string) {
	write(w, status, map[string]string{"code": code, "message": code})
}

func authFailure(w http.ResponseWriter, err error) {
	switch err {
	case errInvalidCredentials:
		failure(w, 400, err.Error())
	case errWrongPassword, errUnauthenticated:
		failure(w, 401, err.Error())
	case errEmailExists:
		failure(w, 409, err.Error())
	case errInternal:
		failure(w, 500, err.Error())
	case errRateLimited:
		w.Header().Set("Retry-After", "60")
		failure(w, 429, err.Error())
	default:
		failure(w, 503, "UNAVAILABLE")
	}
}

func decode(w http.ResponseWriter, r *http.Request, c *credentials) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(c) != nil || d.Decode(&struct{}{}) != io.EOF {
		failure(w, 400, "INVALID_JSON")
		return false
	}
	return true
}

func (s *server) auth(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if !decode(w, r, &c) {
		return
	}
	if r.URL.Path == "/v1/register" {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if !s.allowed("register:" + host) {
			authFailure(w, errRateLimited)
			return
		}
		result, err := s.service.register(r.Context(), c)
		if err != nil {
			authFailure(w, err)
			return
		}
		write(w, 201, result)
		return
	}
	result, err := s.service.login(r.Context(), c)
	if err != nil {
		authFailure(w, err)
		return
	}
	write(w, 200, result)
}

func bearer(r *http.Request) string {
	parts := strings.Fields(r.Header.Get("Authorization"))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || !validToken(parts[1]) {
		return ""
	}
	return parts[1]
}

func (s *server) resolve(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	if r.URL.Path == "/v1/logout" {
		if err := s.service.logout(r.Context(), token); err != nil {
			authFailure(w, err)
			return
		}
		write(w, 204, nil)
		return
	}
	result, err := s.service.resolve(r.Context(), token)
	if err != nil {
		authFailure(w, err)
		return
	}
	write(w, 200, result)
}

func (s *server) routes(mux *http.ServeMux, metrics *observe.HTTPMetrics) {
	for _, route := range []string{"POST /v1/register", "POST /v1/login", "GET /v1/session", "POST /v1/logout"} {
		path := strings.Split(route, " ")[1]
		handler := http.HandlerFunc(s.auth)
		if path == "/v1/session" || path == "/v1/logout" {
			handler = s.resolve
		}
		mux.Handle(route, metrics.Wrap(path, observe.AuthDiagnostic(path, handler)))
	}
}
