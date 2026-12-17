package main

import (
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://demo:demo@localhost/test")
	t.Setenv("APP_ENV", "local")
	t.Setenv("SESSION_TTL", "2h")
	cfg, err := loadConfig()
	if err != nil || cfg.sessionTTL != 2*time.Hour || !cfg.seedDemo || cfg.registrationMin != 8 {
		t.Fatal("unexpected local config", cfg, err)
	}
	t.Setenv("APP_ENV", "test")
	cfg, err = loadConfig()
	if err != nil || cfg.seedDemo || cfg.registrationMin != 15 {
		t.Fatal("invalid test config", cfg, err)
	}
	t.Setenv("SESSION_TTL", "0s")
	if _, err = loadConfig(); err == nil {
		t.Fatal("invalid session TTL accepted")
	}
	t.Setenv("SESSION_TTL", "2h")
	t.Setenv("DATABASE_MAX_CONNS", "0")
	if _, err = loadConfig(); err == nil {
		t.Fatal("invalid pool accepted")
	}
	t.Setenv("DATABASE_MAX_CONNS", "10")
	t.Setenv("APP_ENV", "production")
	t.Setenv("TLS_CERT_FILE", "")
	t.Setenv("TLS_KEY_FILE", "")
	if _, err = loadConfig(); err == nil {
		t.Fatal("production allowed missing TLS certificate")
	}
}
