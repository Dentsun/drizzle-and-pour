package opsauth_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/opsauth"
)

// testPassword is the shortest password accepted, built so no literal looks like a key.
var testPassword = strings.Repeat("p", opsauth.MinPasswordBytes)

// serve starts a server that requires user "ops" and testPassword, with only the health service, and returns its address.
func serve(t *testing.T) string {
	t.Helper()
	t.Setenv("DRIZZLE_OPS_USER", "ops")
	t.Setenv("DRIZZLE_OPS_PASSWORD", testPassword)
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
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, lis) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return lis.Addr().String()
}

// client dials addr, sending the credentials in the environment the way every caller does.
func client(t *testing.T, addr, user, password string) grpc_health_v1.HealthClient {
	t.Helper()
	t.Setenv("DRIZZLE_OPS_USER", user)
	t.Setenv("DRIZZLE_OPS_PASSWORD", password)
	t.Setenv("DRIZZLE_OPS_AUTH_REQUIRED", "")
	cfg, err := opsauth.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), cfg.DialOption())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return grpc_health_v1.NewHealthClient(conn)
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

// call makes one unary and one stream call and returns their codes.
func call(t *testing.T, h grpc_health_v1.HealthClient) (unary, stream codes.Code) {
	t.Helper()
	_, err := h.Check(ctx(t), &grpc_health_v1.HealthCheckRequest{})
	unary = status.Code(err)
	w, err := h.Watch(ctx(t), &grpc_health_v1.HealthCheckRequest{})
	if err == nil {
		_, err = w.Recv()
	}
	return unary, status.Code(err)
}

func TestOpsAuth_NoCredentials_Unauthenticated(t *testing.T) {
	addr := serve(t)
	if u, s := call(t, client(t, addr, "", "")); u != codes.Unauthenticated || s != codes.Unauthenticated {
		t.Fatalf("no credentials: unary %v, stream %v; want Unauthenticated for both", u, s)
	}
}

func TestOpsAuth_WrongPassword_Unauthenticated(t *testing.T) {
	addr := serve(t)
	for name, cred := range map[string][2]string{
		"wrong password": {"ops", strings.Repeat("x", 32)},
		"wrong user":     {"admin", testPassword},
	} {
		if u, s := call(t, client(t, addr, cred[0], cred[1])); u != codes.Unauthenticated || s != codes.Unauthenticated {
			t.Errorf("%s: unary %v, stream %v; want Unauthenticated for both", name, u, s)
		}
	}
}

func TestOpsAuth_RightCredentials_Served(t *testing.T) {
	addr := serve(t)
	if u, s := call(t, client(t, addr, "ops", testPassword)); u != codes.OK || s != codes.OK {
		t.Fatalf("right credentials: unary %v, stream %v; want OK for both", u, s)
	}
}

func TestOpsAuth_RequiredButUnset_RefusesToStart(t *testing.T) {
	for name, env := range map[string][3]string{ // user, password, required
		"required and unset":        {"", "", "1"},
		"a user without a password": {"ops", "", ""},
		"a password without a user": {"", testPassword, ""},
		"a short password":          {"ops", testPassword[:31], ""},
		"required is not a bool":    {"", "", "yes"},
	} {
		t.Setenv("DRIZZLE_OPS_USER", env[0])
		t.Setenv("DRIZZLE_OPS_PASSWORD", env[1])
		t.Setenv("DRIZZLE_OPS_AUTH_REQUIRED", env[2])
		_, err := opsauth.FromEnv()
		if err == nil {
			t.Errorf("%s: FromEnv accepted it", name)
			continue
		}
		if env[1] != "" && strings.Contains(err.Error(), env[1]) {
			t.Errorf("%s: the error repeats the password", name)
		}
	}
}

func TestOpsAuth_Unset_IsOpen(t *testing.T) {
	for _, v := range []string{"DRIZZLE_OPS_USER", "DRIZZLE_OPS_PASSWORD", "DRIZZLE_OPS_AUTH_REQUIRED"} {
		t.Setenv(v, "")
	}
	cfg, err := opsauth.FromEnv()
	if err != nil || len(cfg.ServerOptions()) != 0 {
		t.Fatalf("unset: %v, %d server options; want no error and no interceptor", err, len(cfg.ServerOptions()))
	}
}
