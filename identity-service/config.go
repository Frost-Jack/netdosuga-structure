package main

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"

	"example.com/netdosuga/identity-service/internal/observe"
)

type config struct {
	databaseURL, httpAddr, grpcAddr                             string
	sessionTTL, cleanupInterval, connectTimeout, startupTimeout time.Duration
	maxConns, minConns                                          int32
	registrationMin                                             int
	seedDemo                                                    bool
	tlsConfig                                                   *tls.Config
}

func loadConfig() (config, error) {
	c := config{
		databaseURL:     os.Getenv("DATABASE_URL"),
		httpAddr:        observe.Env("HTTP_ADDR", ":8084"),
		grpcAddr:        observe.Env("GRPC_ADDR", ":50054"),
		registrationMin: 15,
	}
	if c.databaseURL == "" {
		return c, fmt.Errorf("DATABASE_URL is required")
	}
	var level slog.Level
	if level.UnmarshalText([]byte(observe.Env("LOG_LEVEL", "info"))) != nil {
		return c, fmt.Errorf("invalid LOG_LEVEL")
	}
	var err error
	for _, item := range []struct {
		key      string
		target   *time.Duration
		fallback time.Duration
	}{
		{"SESSION_TTL", &c.sessionTTL, 24 * time.Hour},
		{"SESSION_CLEANUP_INTERVAL", &c.cleanupInterval, time.Hour},
		{"DATABASE_CONNECT_TIMEOUT", &c.connectTimeout, 5 * time.Second},
		{"DATABASE_STARTUP_TIMEOUT", &c.startupTimeout, 20 * time.Second},
	} {
		*item.target, err = observe.Duration(item.key, item.fallback)
		if err != nil {
			return c, err
		}
	}
	for _, item := range []struct {
		key, fallback string
		target        *int32
	}{
		{"DATABASE_MAX_CONNS", "10", &c.maxConns},
		{"DATABASE_MIN_CONNS", "0", &c.minConns},
	} {
		value, e := strconv.ParseInt(observe.Env(item.key, item.fallback), 10, 32)
		if e != nil || value < 0 {
			return c, fmt.Errorf("invalid %s", item.key)
		}
		*item.target = int32(value)
	}
	if c.maxConns < 1 || c.minConns > c.maxConns {
		return c, fmt.Errorf("invalid database pool limits")
	}
	if c.sessionTTL < time.Second {
		return c, fmt.Errorf("SESSION_TTL must be at least one second")
	}
	switch observe.Env("APP_ENV", "local") {
	case "local":
		c.registrationMin = 8
		c.seedDemo = os.Getenv("APP_ENV") == "local"
	case "test":
	case "production":
		cert, e := tls.LoadX509KeyPair(os.Getenv("TLS_CERT_FILE"), os.Getenv("TLS_KEY_FILE"))
		if e != nil {
			return c, fmt.Errorf("production requires valid TLS_CERT_FILE and TLS_KEY_FILE")
		}
		c.tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	default:
		return c, fmt.Errorf("invalid APP_ENV")
	}
	return c, nil
}
