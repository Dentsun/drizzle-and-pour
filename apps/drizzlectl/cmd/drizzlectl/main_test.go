package main

import (
	"context"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/opsauth"
)

func TestOpsAuth_DialOpsSendsTheCredentialsFromTheEnvironment(t *testing.T) {
	t.Setenv("DRIZZLE_OPS_USER", "ops")
	t.Setenv("DRIZZLE_OPS_PASSWORD", strings.Repeat("p", opsauth.MinPasswordBytes))
	t.Setenv("DRIZZLE_OPS_AUTH_REQUIRED", "")
	auth, err := opsauth.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpcx.NewServer(auth.ServerOptions()...)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, lis) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	check := func() codes.Code {
		conn, err := dialOps(lis.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_, err = grpc_health_v1.NewHealthClient(conn).Check(t.Context(), &grpc_health_v1.HealthCheckRequest{})
		return status.Code(err)
	}
	if c := check(); c != codes.OK {
		t.Fatalf("with the credentials in the environment: %v, want OK", c)
	}
	t.Setenv("DRIZZLE_OPS_USER", "")
	t.Setenv("DRIZZLE_OPS_PASSWORD", "")
	if c := check(); c != codes.Unauthenticated {
		t.Fatalf("without them: %v, want Unauthenticated", c)
	}
}
