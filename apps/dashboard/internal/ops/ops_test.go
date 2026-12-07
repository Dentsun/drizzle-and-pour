package ops_test

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/apps/dashboard/internal/ops"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

func TestOps_KeyFromBatchUpdatedAt(t *testing.T) {
	at := time.Date(2026, 12, 5, 23, 59, 1, 123456000, time.UTC)
	if got, want := ops.Key("resume", "2026-12-05", at), "ops:resume:2026-12-05:1796515141123456"; got != want {
		t.Fatalf("Key = %q, want %q", got, want)
	}
	if ops.Key("resume", "2026-12-05", at) == ops.Key("resume", "2026-12-05", at.Add(time.Microsecond)) {
		t.Fatal("a batch that changed (updated_at one microsecond later) gave the same key")
	}
	if ops.Key("resume", "2026-12-05", at) == ops.Key("retry", "2026-12-05", at) {
		t.Fatal("two actions on the same batch state gave the same key")
	}
}

func TestOnce_SameKey_RunsOnce(t *testing.T) {
	var o ops.Once
	var runs atomic.Int32
	call := func() (string, error) {
		return o.Do("k", func() (string, error) { return fmt.Sprintf("run %d", runs.Add(1)), nil })
	}
	idempotencytest.Concurrent(t, 8, call)
	idempotencytest.Duplicate(t, call)
	if n := runs.Load(); n != 1 {
		t.Fatalf("%d runs for one key, want 1", n)
	}
}

func TestOnce_FailedCall_IsForgotten(t *testing.T) {
	var o ops.Once
	if _, err := o.Do("k", func() (string, error) { return "", errors.New("unavailable") }); err == nil {
		t.Fatal("want the call's error")
	}
	got, err := o.Do("k", func() (string, error) { return "sent", nil })
	if err != nil || got != "sent" {
		t.Fatalf("second try = %q, %v; want the new call to run", got, err)
	}
}

func TestOnce_ForgetsTheOldestKeyPastTheLimit(t *testing.T) {
	var o ops.Once
	runs := 0
	run := func(key string) {
		_, _ = o.Do(key, func() (string, error) { runs++; return key, nil })
	}
	for i := range 1025 {
		run(fmt.Sprint(i))
	}
	run("1024")
	run("0")
	if runs != 1026 {
		t.Fatalf("%d runs, want 1026: the newest key remembered, the oldest forgotten", runs)
	}
}
