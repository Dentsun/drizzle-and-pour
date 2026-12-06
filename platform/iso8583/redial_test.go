package iso8583_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

func send(r *iso8583.Redialer, req *moov.Message) (*moov.Message, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return r.Send(ctx, req)
}

func restart(t *testing.T, addr string, h iso8583.Handler) *iso8583.Server {
	t.Helper()
	srv := iso8583.NewServer(h, nil)
	var err error
	for range 50 { // the old listener may take a moment to release the port
		if err = srv.Start(addr); err == nil {
			t.Cleanup(srv.Close)
			return srv
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("restart on %s: %v", addr, err)
	return nil
}

func TestRedialer_ServerRestart_NextSendDials(t *testing.T) {
	srv := startServer(t, approve)
	addr := srv.Addr()
	r := iso8583.NewRedialer(addr, nil)
	defer func() { _ = r.Close() }()
	if _, err := send(r, buildRequest(t)); err != nil {
		t.Fatalf("first send: %v", err)
	}

	srv.Close()
	// A send that races the drop can time out instead of reporting a close (the library may have queued it already),
	// so only the failure is fixed; either way the connection is then known dead.
	if _, err := send(r, buildRequest(t)); err == nil {
		t.Fatal("send during the outage succeeded")
	}
	if _, err := send(r, buildRequest(t)); !errors.Is(err, iso8583.ErrClosed) {
		t.Fatalf("second send during the outage = %v, want ErrClosed from the refused dial", err)
	}
	restart(t, addr, approve)
	if _, err := send(r, buildRequest(t)); err != nil {
		t.Errorf("send after the restart: %v", err)
	}
}

func TestRedialer_DropWhileInFlight_IsNotResent(t *testing.T) {
	var srv *iso8583.Server
	var handled atomic.Int32
	h := func(req *moov.Message) *moov.Message {
		if handled.Add(1) == 1 {
			go srv.Close()
			return nil
		}
		return approve(req)
	}
	srv = startServer(t, h)
	addr := srv.Addr()
	r := iso8583.NewRedialer(addr, nil)
	defer func() { _ = r.Close() }()

	req := buildRequest(t)
	if _, err := send(r, req); !errors.Is(err, iso8583.ErrClosed) {
		t.Fatalf("send across the drop = %v, want ErrClosed", err)
	}
	restart(t, addr, h)
	if n := handled.Load(); n != 1 {
		t.Fatalf("%d messages reached the server across the drop, want 1", n)
	}
	if _, err := send(r, req); err != nil {
		t.Fatalf("the caller's own resend: %v", err)
	}
	if n := handled.Load(); n != 2 {
		t.Errorf("%d messages handled, want 2: only the caller resends", n)
	}
}

func TestRedialer_EndedContext_DoesNotDial(t *testing.T) {
	srv := startServer(t, approve)
	r := iso8583.NewRedialer(srv.Addr(), nil)
	defer func() { _ = r.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Send(ctx, buildRequest(t)); !errors.Is(err, iso8583.ErrClosed) || !errors.Is(err, context.Canceled) {
		t.Errorf("send with an ended context = %v, want ErrClosed wrapping context.Canceled (no dial)", err)
	}
}

func TestRedialer_Closed_RefusesSends(t *testing.T) {
	srv := startServer(t, approve)
	r := iso8583.NewRedialer(srv.Addr(), nil)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := send(r, buildRequest(t)); !errors.Is(err, iso8583.ErrClosed) {
		t.Errorf("send after Close = %v, want ErrClosed", err)
	}
}
