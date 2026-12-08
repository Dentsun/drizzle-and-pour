//go:build integration

package sim_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/networksimtest"
	"github.com/Dentsun/drizzle-and-pour/sims/network-sim/internal/sim"
)

// A sale is captured or reversed, never both, however the two requests interleave. Each case pauses the first request
// at a barrier, sends the second until it finishes or waits on a lock, then lets the first go on.
func TestCaptureRacingReversal_NeverBothRecorded(t *testing.T) {
	cases := []struct {
		name string
		// pause sets a barrier for the first request and returns whether it waits there, and the call that lifts it.
		pause    func(t *testing.T, e *env) (held func() bool, release func())
		captured bool // whether the capture is the request that wins
	}{
		{name: "reversal checked, its row not yet written", pause: holdTable("reversals")},
		{name: "reversal on the wire", pause: holdReversalReply},
		{name: "capture checked, its record not yet written", pause: holdTable("clearing_records"), captured: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, 2*time.Second)
			e.issuer.Handle = networksimtest.Decline("00")
			held, release := tc.pause(t, e) // before the first send: the issuer reads Handle unguarded by the test
			id := e.auth(t, 450).LifecycleID
			final := true
			capture := func() error {
				_, err := e.sim.QueueCapture(t.Context(), "capture-1", coffee, sim.CaptureRequest{LifecycleID: id, AmountMinor: 450, Final: &final}, true)
				return err
			}
			reverse := func() error { _, err := e.sim.ReverseForMerchant(t.Context(), coffee, id); return err }
			first, second := reverse, capture
			if tc.captured {
				first, second = capture, reverse
			}

			firstCall := start(first)
			waitUntil(t, held, nil)
			waiting := lockWaiters(t, e)
			secondCall := start(second)
			waitUntil(t, func() bool { return lockWaiters(t, e) > waiting }, secondCall)
			release()
			firstErr, secondErr := firstCall.wait(t), secondCall.wait(t)

			if firstErr != nil || !errors.Is(secondErr, sim.ErrInvalidState) {
				t.Errorf("first request: %v; second: %v; want the first to succeed and the second refused as invalid state", firstErr, secondErr)
			}
			var records, reversals int
			if err := e.db.Owner.QueryRow(context.Background(),
				"select (select count(*) from clearing_records where lifecycle_id = $1), (select count(*) from reversals where lifecycle_id = $1)", id,
			).Scan(&records, &reversals); err != nil {
				t.Fatal(err)
			}
			if (records > 0) == (reversals > 0) || (records > 0) != tc.captured {
				t.Errorf("lifecycle %s has %d clearing records and %d reversals, want only one, from the first request", id, records, reversals)
			}
		})
	}
}

// holdTable blocks writes to table, so the request that writes it next waits there with its reads done.
func holdTable(table string) func(*testing.T, *env) (func() bool, func()) {
	return func(t *testing.T, e *env) (func() bool, func()) {
		tx, err := e.db.Owner.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(context.Background(), "lock table "+table+" in share mode"); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		release := func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
		t.Cleanup(release)
		return func() bool { return lockWaiters(t, e) > 0 }, release
	}
}

// holdReversalReply makes the issuer sit on the 0400, so the reversal is sent and not yet answered.
func holdReversalReply(t *testing.T, e *env) (func() bool, func()) {
	reached, gate := make(chan struct{}), make(chan struct{})
	var reachedOnce, releaseOnce sync.Once
	approve := e.issuer.Handle
	e.issuer.Handle = func(req *moov.Message) *moov.Message {
		if mti(req) == "0400" {
			reachedOnce.Do(func() { close(reached) })
			<-gate
		}
		return approve(req)
	}
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return func() bool {
		select {
		case <-reached:
			return true
		default:
			return false
		}
	}, release
}

type call struct {
	done chan struct{}
	err  error
}

func start(f func() error) *call {
	c := &call{done: make(chan struct{})}
	go func() { defer close(c.done); c.err = f() }()
	return c
}

func (c *call) finished() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *call) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-c.done:
		return c.err
	case <-time.After(10 * time.Second):
		t.Fatal("the request did not finish")
		return nil
	}
}

// waitUntil returns once cond holds or c, when set, has finished.
func waitUntil(t *testing.T, cond func() bool, c *call) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if (c != nil && c.finished()) || cond() {
			return
		}
	}
	t.Fatal("the barrier was not reached within 10s")
}

func lockWaiters(t *testing.T, e *env) int {
	t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(context.Background(),
		"select count(*) from pg_stat_activity where datname = current_database() and wait_event_type = 'Lock'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
