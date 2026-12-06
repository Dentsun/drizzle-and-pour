//go:build integration

package api

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/networksimtest"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

// newRedialEnv is newEnv with the issuer reached through a Redialer, as the service reaches card-auth.
func newRedialEnv(t *testing.T) *env {
	t.Helper()
	db := networksimtest.New(t)
	issuer := networksimtest.StartIssuer(t)
	clk := clock.NewFake(time.Date(2026, 12, 5, 10, 30, 15, 0, time.UTC))
	pool := db.AppPool(4)
	r := iso8583.NewRedialer(issuer.Addr(), nil)
	t.Cleanup(func() { _ = r.Close() })
	s, err := sim.New(pool, clk, r, sim.Options{AcquirerID: "100001", ReplyTimeout: 5 * time.Second, RetryPause: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	h := New(s, pool, clk)
	return &env{db: db, issuer: issuer, handler: h, srv: h.Routes(), clock: clk}
}

func TestNetworkSim_RedialsAfterCardAuthRestart(t *testing.T) {
	e := newRedialEnv(t)
	if status, body := e.do(http.MethodPost, "/v1/authorizations", "before", tap); status != http.StatusOK || !strings.Contains(body, `"response_code":"00"`) {
		t.Fatalf("before the restart: %d %s", status, body)
	}

	e.issuer.Stop()
	// A tap while card-auth is down ends in a stored timeout, and teaches the client the connection is gone.
	if status, body := e.do(http.MethodPost, "/v1/authorizations", "during", tap); status != http.StatusOK || !strings.Contains(body, `"timed_out":true`) {
		t.Fatalf("during the outage: %d %s, want 200 with timed_out", status, body)
	}

	e.issuer.Restart(t)
	status, body := e.do(http.MethodPost, "/v1/authorizations", "after", tap)
	if status != http.StatusOK || !strings.Contains(body, `"response_code":"00"`) || strings.Contains(body, "timed_out") {
		t.Errorf("after the restart: %d %s, want an approval without a restart of the simulator", status, body)
	}
}

func TestNetworkSim_InFlightDuringDrop_EndsInStoredReply(t *testing.T) {
	e := newRedialEnv(t)
	seen := make(chan struct{})
	var once sync.Once
	e.issuer.Handle = func(req *moov.Message) *moov.Message {
		if m, _ := req.GetMTI(); m == "0100" {
			once.Do(func() { close(seen) })
			return nil // the reply never comes: the connection drops instead
		}
		reply, _ := iso8583.NewReply(req, "00")
		return reply
	}

	type result struct {
		status int
		body   string
	}
	done := make(chan result, 1)
	go func() {
		status, body := e.do(http.MethodPost, "/v1/authorizations", "k1", tap)
		done <- result{status, body}
	}()
	<-seen
	e.issuer.Stop()
	e.issuer.Restart(t) // within the reversal's retry pause, so the timeout reversal gets through

	var got result
	select {
	case got = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the call in flight at the drop did not return")
	}
	if got.status != http.StatusOK || !strings.Contains(got.body, `"timed_out":true`) || !strings.Contains(got.body, `"timeout_reversal_code":"00"`) {
		t.Fatalf("%d %s, want 200 with a timeout answered by a 00 timeout reversal", got.status, got.body)
	}
	if n := e.sent("0100"); n != 1 {
		t.Errorf("%d 0100 messages reached card-auth, want 1: nothing is resent under a new STAN", n)
	}
	if n := e.sent("0400"); n != 1 {
		t.Errorf("%d 0400 messages reached card-auth, want the one timeout reversal", n)
	}
	if n := e.count(t, "authorizations"); n != 1 {
		t.Errorf("%d authorizations, want 1", n)
	}

	sent := len(e.issuer.Received())
	if status, body := e.do(http.MethodPost, "/v1/authorizations", "k1", tap); status != http.StatusOK || body != got.body || len(e.issuer.Received()) != sent {
		t.Errorf("retry: %d %s, %d messages after %d, want the stored reply and no new message", status, body, len(e.issuer.Received()), sent)
	}
}
