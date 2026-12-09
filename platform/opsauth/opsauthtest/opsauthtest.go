// Package opsauthtest serves a service behind the ops authentication of platform/opsauth, so a test can show that its
// RPCs refuse a caller without the operator's credentials. Import it only from tests.
package opsauthtest

import (
	"context"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/opsauth"
)

// Serve starts a server that requires the operator's credentials, lets register add the service under test, and returns
// a connection that sends no credentials and one that sends the right ones. Everything stops with the test.
func Serve(t *testing.T, register func(*grpc.Server)) (anonymous, operator *grpc.ClientConn) {
	t.Helper()
	// Built so no literal looks like a key; the least opsauth accepts.
	t.Setenv("DRIZZLE_OPS_USER", "ops")
	t.Setenv("DRIZZLE_OPS_PASSWORD", strings.Repeat("p", opsauth.MinPasswordBytes))
	t.Setenv("DRIZZLE_OPS_AUTH_REQUIRED", "1")
	cfg, err := opsauth.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpcx.NewServer(cfg.ServerOptions()...)
	register(srv.Server)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, lis) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	dial := func(opts ...grpc.DialOption) *grpc.ClientConn {
		conn, err := grpc.NewClient(lis.Addr().String(), append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, opts...)...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	return dial(), dial(cfg.DialOption())
}
