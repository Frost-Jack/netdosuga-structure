package main

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"example.com/netdosuga/identity-service/internal/observe"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	logger := observe.Logger("identity-service")
	stopTracing, err := observe.Tracing(ctx, "identity-service")
	if err != nil {
		return err
	}
	defer func() {
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		stopTracing(shutdown)
	}()
	poolConfig, err := pgxpool.ParseConfig(cfg.databaseURL)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	if cfg.tlsConfig != nil {
		if poolConfig.ConnConfig.TLSConfig == nil || poolConfig.ConnConfig.TLSConfig.InsecureSkipVerify || poolConfig.ConnConfig.TLSConfig.ServerName == "" {
			return errors.New("production requires PostgreSQL TLS with hostname verification")
		}
		for _, fallback := range poolConfig.ConnConfig.Fallbacks {
			if fallback.TLSConfig == nil || fallback.TLSConfig.InsecureSkipVerify || fallback.TLSConfig.ServerName == "" {
				return errors.New("production PostgreSQL fallback must use hostname verification")
			}
		}
	}
	poolConfig.ConnConfig.Tracer = observe.QueryTracer{}
	poolConfig.ConnConfig.ValidateConnect = pgconn.ValidateConnectTargetSessionAttrsReadWrite
	poolConfig.ConnConfig.RuntimeParams["search_path"] = "identity"
	poolConfig.ConnConfig.ConnectTimeout = cfg.connectTimeout
	poolConfig.MaxConns = cfg.maxConns
	poolConfig.MinConns = cfg.minConns
	db, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return err
	}
	defer db.Close()
	startup, stopStartup := context.WithTimeout(ctx, cfg.startupTimeout)
	err = migrate(startup, db, true)
	if err == nil && cfg.seedDemo {
		err = seed(startup, db)
	}
	stopStartup()
	if err != nil {
		logger.Error("database initialization failed")
		return err
	}
	store := &postgresStore{db: db}
	svc := newService(store, cfg.sessionTTL, cfg.registrationMin)
	s := &server{service: svc, attempts: map[string]limitEntry{}}
	mux := http.NewServeMux()
	metrics := observe.NewHTTPMetrics("identity-service")
	observe.Endpoints(mux, metrics, func(c context.Context) error { return observe.Writable(c, db) })
	s.routes(mux, metrics)
	srv := &http.Server{Addr: cfg.httpAddr, Handler: observe.HTTPHandler(mux, "identity.http"), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	httpListener, err := net.Listen("tcp", cfg.httpAddr)
	if err != nil {
		return err
	}
	defer httpListener.Close()
	grpcListener, err := net.Listen("tcp", cfg.grpcAddr)
	if err != nil {
		return err
	}
	defer grpcListener.Close()
	if cfg.tlsConfig != nil {
		httpListener = tls.NewListener(httpListener, cfg.tlsConfig.Clone())
	}
	grpcServer := newGRPCServer(s, cfg.tlsConfig)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		cleanupSessions(ctx, store, cfg.cleanupInterval, logger)
	}()
	serverErrors := make(chan error, 2)
	go func() { serverErrors <- srv.Serve(httpListener) }()
	go func() { serverErrors <- grpcServer.Serve(grpcListener) }()
	logger.Info("service started", "http_addr", cfg.httpAddr, "grpc_addr", cfg.grpcAddr)
	select {
	case <-ctx.Done():
	case err = <-serverErrors:
		cancel()
	}
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	grpcDone := make(chan struct{})
	go func() { grpcServer.GracefulStop(); close(grpcDone) }()
	if srv.Shutdown(shutdown) != nil {
		srv.Close()
	}
	select {
	case <-grpcDone:
	case <-shutdown.Done():
		grpcServer.Stop()
	}
	<-workerDone
	logger.Info("service stopped")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func main() {
	if err := run(); err != nil {
		observe.Logger("identity-service").Error("service failed", "error", "startup or runtime failure")
		os.Exit(1)
	}
}
