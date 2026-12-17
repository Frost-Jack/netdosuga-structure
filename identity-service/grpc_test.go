package main

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"example.com/netdosuga/identity-service/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// Use the actual serialized gRPC transport with a disposable PostgreSQL schema.
func testGRPC(t *testing.T, s *server) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	srv := newGRPCServer(s, nil)
	go srv.Serve(listener)
	defer srv.Stop()
	conn, err := grpc.NewClient("passthrough:///identity", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := api.NewIdentityServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req := &api.RegisterRequest{Email: "grpc@example.test", Name: "gRPC", Role: "vendor", Password: "test-grpc-password"}
	registered, err := client.Register(ctx, req)
	if err != nil || registered.GetUser().GetRole() != "vendor" || len(registered.GetSessionToken()) != 64 {
		t.Fatal("registration failed", err)
	}
	if _, err = client.Register(ctx, req); status.Code(err) != codes.AlreadyExists {
		t.Fatal("duplicate registration", err)
	}
	login, err := client.Login(ctx, &api.LoginRequest{Email: req.Email, Password: req.Password})
	if err != nil || login.GetUser().GetId() != registered.GetUser().GetId() {
		t.Fatal("login failed", err)
	}
	session := &api.SessionRequest{SessionToken: login.GetSessionToken()}
	current, err := client.GetCurrentUser(ctx, session)
	if err != nil || current.GetUser().GetId() != login.GetUser().GetId() || current.GetSessionToken() != "" || current.GetUser().GetCreatedAt() == "" {
		t.Fatal("current user failed", err)
	}
	if _, err = client.ValidateSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	if _, err = client.Logout(ctx, session); err != nil {
		t.Fatal(err)
	}
	if _, err = client.Logout(ctx, session); err != nil {
		t.Fatal(err)
	}
	if _, err = client.ValidateSession(ctx, session); status.Code(err) != codes.Unauthenticated {
		t.Fatal("revocation failed", err)
	}
	if _, err = client.ValidateSession(ctx, &api.SessionRequest{SessionToken: strings.Repeat("0", 64)}); status.Code(err) != codes.Unauthenticated {
		t.Fatal("unknown token", err)
	}
	if _, err = client.Login(ctx, &api.LoginRequest{Email: req.Email, Password: "incorrect"}); status.Code(err) != codes.Unauthenticated {
		t.Fatal("wrong password", err)
	}
}
