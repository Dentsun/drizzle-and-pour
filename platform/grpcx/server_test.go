package grpcx

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

type harness struct {
	srv    *Server
	client grpc_health_v1.HealthClient
	cancel context.CancelFunc
	done   chan error
}

func start(t *testing.T) *harness {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := &harness{srv: NewServer(), client: grpc_health_v1.NewHealthClient(conn), cancel: cancel, done: make(chan error, 1)}
	go func() { h.done <- h.srv.Serve(ctx, lis) }()
	return h
}

func (h *harness) status(t *testing.T, service string) grpc_health_v1.HealthCheckResponse_ServingStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := h.client.Check(ctx, &grpc_health_v1.HealthCheckRequest{Service: service})
	if err != nil {
		t.Fatalf("Check(%q): %v", service, err)
	}
	t.Logf("Check(%q) = %s", service, resp.Status)
	return resp.Status
}

func TestHealthServingByDefault(t *testing.T) {
	h := start(t)
	if got := h.status(t, ""); got != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("got %s, want SERVING", got)
	}
}

func TestSetServingDrains(t *testing.T) {
	h := start(t)
	const svc = "drizzle.ledger.v1.LedgerService"

	h.srv.SetServing(svc, true)
	if got := h.status(t, svc); got != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("got %s, want SERVING", got)
	}
	h.srv.SetServing(svc, false)
	if got := h.status(t, svc); got != grpc_health_v1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("got %s, want NOT_SERVING", got)
	}
	h.srv.SetServing("", false)
	if got := h.status(t, ""); got != grpc_health_v1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("overall: got %s, want NOT_SERVING", got)
	}
}

func TestUnknownServiceIsNotFound(t *testing.T) {
	h := start(t)
	_, err := h.client.Check(context.Background(), &grpc_health_v1.HealthCheckRequest{Service: "nope"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("got %v, want NotFound", err)
	}
}

func TestServeStopsGracefullyOnCancel(t *testing.T) {
	h := start(t)
	h.status(t, "")

	h.cancel()
	select {
	case err := <-h.done:
		if err != nil {
			t.Fatalf("Serve returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

func TestServeReturnsListenerError(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = lis.Close()
	if err := NewServer().Serve(context.Background(), lis); err == nil {
		t.Fatal("want error from closed listener")
	}
}

func TestServeWithCancelledContextReturnsNil(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 50 {
		if err := NewServer().Serve(ctx, lis); err != nil {
			t.Fatalf("Serve returned %v, want nil", err)
		}
		if lis, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
	}
	_ = lis.Close()
}
