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

func start(t *testing.T, opts ...func(*Server)) *harness {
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
	for _, o := range opts {
		o(h.srv)
	}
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := h.client.Check(ctx, &grpc_health_v1.HealthCheckRequest{Service: "nope"})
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

// watchOverall opens a Health/Watch stream on the overall service and consumes the initial SERVING.
func (h *harness) watchOverall(t *testing.T) (grpc_health_v1.Health_WatchClient, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	w, err := h.client.Watch(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := w.Recv()
	if err != nil || resp.Status != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("first Watch message = %v, %v; want SERVING", resp, err)
	}
	return w, cancel
}

func TestServeWaitsForOpenStreamsThenReturns(t *testing.T) {
	h := start(t)
	w, cancelWatch := h.watchOverall(t)

	h.cancel()
	resp, err := w.Recv()
	if err != nil || resp.Status != grpc_health_v1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("Watch after cancel = %v, %v; want NOT_SERVING", resp, err)
	}
	select {
	case err := <-h.done:
		t.Fatalf("Serve returned %v while a stream was still open", err)
	case <-time.After(300 * time.Millisecond):
	}

	cancelWatch()
	select {
	case err := <-h.done:
		if err != nil {
			t.Fatalf("Serve returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the stream closed")
	}
}

func TestServeForcesStopAfterStopTimeout(t *testing.T) {
	h := start(t, func(s *Server) { s.StopTimeout = 200 * time.Millisecond })
	h.watchOverall(t)

	h.cancel()
	select {
	case err := <-h.done:
		if err != nil {
			t.Fatalf("Serve returned %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve stayed blocked on an open stream past StopTimeout")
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
