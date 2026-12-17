package main

import (
	"context"
	"crypto/tls"
	"net"
	"time"

	"example.com/netdosuga/identity-service/api"
	"example.com/netdosuga/identity-service/internal/observe"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpccredentials "google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type grpcIdentity struct {
	api.UnimplementedIdentityServiceServer
	server *server
}

func grpcError(err error) error {
	switch err {
	case nil:
		return nil
	case errInvalidCredentials:
		return status.Error(codes.InvalidArgument, err.Error())
	case errWrongPassword, errUnauthenticated:
		return status.Error(codes.Unauthenticated, err.Error())
	case errEmailExists:
		return status.Error(codes.AlreadyExists, err.Error())
	case errInternal:
		return status.Error(codes.Internal, err.Error())
	case errRateLimited:
		return status.Error(codes.ResourceExhausted, err.Error())
	default:
		return status.Error(codes.Unavailable, "UNAVAILABLE")
	}
}

func grpcResponse(result sessionResult) *api.SessionResponse {
	u := result.User
	return &api.SessionResponse{
		User:         &api.User{Id: u.ID, Email: u.Email, Name: u.Name, Role: u.Role, CreatedAt: u.CreatedAt.UTC().Format(time.RFC3339Nano)},
		SessionToken: result.Token,
		ExpiresAt:    result.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
}

func (g *grpcIdentity) Register(ctx context.Context, req *api.RegisterRequest) (*api.SessionResponse, error) {
	host := ""
	if p, ok := peer.FromContext(ctx); ok {
		host, _, _ = net.SplitHostPort(p.Addr.String())
	}
	if !g.server.allowed("register:" + host) {
		return nil, grpcError(errRateLimited)
	}
	result, err := g.server.service.register(ctx, credentials{Email: req.GetEmail(), Password: req.GetPassword(), Name: req.GetName(), Role: req.GetRole()})
	if err != nil {
		return nil, grpcError(err)
	}
	return grpcResponse(result), nil
}

func (g *grpcIdentity) Login(ctx context.Context, req *api.LoginRequest) (*api.SessionResponse, error) {
	result, err := g.server.service.login(ctx, credentials{Email: req.GetEmail(), Password: req.GetPassword()})
	if err != nil {
		return nil, grpcError(err)
	}
	return grpcResponse(result), nil
}

func (g *grpcIdentity) Logout(ctx context.Context, req *api.SessionRequest) (*api.LogoutResponse, error) {
	if err := g.server.service.logout(ctx, req.GetSessionToken()); err != nil {
		return nil, grpcError(err)
	}
	return &api.LogoutResponse{}, nil
}

func (g *grpcIdentity) ValidateSession(ctx context.Context, req *api.SessionRequest) (*api.SessionResponse, error) {
	result, err := g.server.service.resolve(ctx, req.GetSessionToken())
	if err != nil {
		return nil, grpcError(err)
	}
	return grpcResponse(result), nil
}

func (g *grpcIdentity) GetCurrentUser(ctx context.Context, req *api.SessionRequest) (*api.SessionResponse, error) {
	return g.ValidateSession(ctx, req)
}

var grpcRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "netdosuga_identity_grpc_requests_total", Help: "Identity gRPC request outcomes",
}, []string{"method", "code"})

var grpcDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name: "netdosuga_identity_grpc_request_duration_seconds", Help: "Identity gRPC request latency",
}, []string{"method"})

func init() { prometheus.MustRegister(grpcRequests, grpcDuration) }

func grpcObserve(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	start := time.Now()
	md, _ := metadata.FromIncomingContext(ctx)
	carrier := propagation.MapCarrier{}
	for _, key := range []string{"traceparent", "tracestate"} {
		values := md.Get(key)
		if len(values) == 1 {
			carrier[key] = values[0]
		}
	}
	ctx = propagation.TraceContext{}.Extract(ctx, carrier)
	ctx, span := otel.Tracer("identity-service").Start(ctx, info.FullMethod, trace.WithSpanKind(trace.SpanKindServer))
	defer span.End()
	out, err := handler(ctx, req)
	code := status.Code(err)
	span.SetAttributes(attribute.String("rpc.system", "grpc"), attribute.String("rpc.method", info.FullMethod), attribute.Int("rpc.grpc.status_code", int(code)))
	if err != nil {
		observe.Error(ctx, err)
	}
	grpcRequests.WithLabelValues(info.FullMethod, code.String()).Inc()
	grpcDuration.WithLabelValues(info.FullMethod).Observe(time.Since(start).Seconds())
	observe.Operation("identity-service", info.FullMethod, start, err != nil)
	observe.Log(ctx, observe.Logger("identity-service"), "grpc auth request", "operation", info.FullMethod, "status", code.String(), "duration_ms", time.Since(start).Milliseconds())
	return out, err
}

func newGRPCServer(s *server, tlsConfig *tls.Config) *grpc.Server {
	options := []grpc.ServerOption{grpc.MaxRecvMsgSize(4096), grpc.UnaryInterceptor(grpcObserve)}
	if tlsConfig != nil {
		options = append(options, grpc.Creds(grpccredentials.NewTLS(tlsConfig.Clone())))
	}
	srv := grpc.NewServer(options...)
	api.RegisterIdentityServiceServer(srv, &grpcIdentity{server: s})
	return srv
}
