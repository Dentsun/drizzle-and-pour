// Package invariantjob checks the ledger's invariants on a timer and exports the verdict as Prometheus metrics.
package invariantjob

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/replay"
)

// maxLogged caps the mismatches one tick logs, so a badly broken ledger cannot flood the log every interval.
const maxLogged = 20

// Job runs replay.Check every interval. A broken invariant is logged and counted, never a panic and never a reason
// to stop serving: the ledger keeps answering while someone looks.
type Job struct {
	pool     *pgxpool.Pool
	interval time.Duration
	metrics  metrics
}

// New returns a Job that checks the ledger behind pool every interval. Use a read-only role's pool or ledger_app's.
func New(pool *pgxpool.Pool, interval time.Duration) *Job {
	return &Job{pool: pool, interval: interval}
}

// ServeHTTP serves the metrics in the Prometheus text format.
func (j *Job) ServeHTTP(w http.ResponseWriter, r *http.Request) { j.metrics.ServeHTTP(w, r) }

// Tick checks once, logs each mismatch and updates the metrics. A check that could not read the database returns
// its error and leaves ledger_invariant_ok as it was: it learned nothing about the invariants.
func (j *Job) Tick(ctx context.Context) (replay.Report, error) {
	report, err := replay.Check(ctx, j.pool)
	if err != nil {
		if ctx.Err() != nil {
			return report, err // shutting down: a cancelled read is not a database fault
		}
		j.metrics.readFailed()
		slog.Error("ledger invariant check could not read the database", "err", err)
		return report, err
	}
	j.metrics.observe(report.OK())
	for i, m := range report.Mismatches {
		if i == maxLogged {
			slog.Error("ledger invariant broken", "more", len(report.Mismatches)-maxLogged)
			break
		}
		slog.Error("ledger invariant broken", "check", m.Check, "subject", m.Subject, "stored", m.Stored, "rebuilt", m.Rebuilt)
	}
	return report, nil
}

// Run ticks every interval, once straight away, until ctx ends.
func (j *Job) Run(ctx context.Context) {
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		_, _ = j.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// metrics is the Prometheus text exposition of the job, written by hand: three series do not justify a client library
// (ADR 0007 lists none). ok is absent until a check has run, so a job that never ran is not mistaken for a healthy one.
type metrics struct {
	mu         sync.Mutex
	checked    bool
	ok         bool
	failures   int64
	readErrors int64
}

func (m *metrics) observe(ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checked, m.ok = true, ok
	if !ok {
		m.failures++
	}
}

func (m *metrics) readFailed() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.readErrors++
}

func (m *metrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	checked, ok, failures, readErrors := m.checked, m.ok, m.failures, m.readErrors
	m.mu.Unlock()
	var b strings.Builder
	series := func(name, kind, help string, value int64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n%s %d\n", name, help, name, kind, name, value)
	}
	if checked {
		v := int64(0)
		if ok {
			v = 1
		}
		series("ledger_invariant_ok", "gauge", "1 when the last check found every invariant intact, 0 when it found a broken one.", v)
	} else {
		fmt.Fprintf(&b, "# HELP ledger_invariant_ok No check has run yet.\n# TYPE ledger_invariant_ok gauge\n")
	}
	series("ledger_invariant_failures_total", "counter", "Checks that found a broken invariant.", failures)
	series("ledger_invariant_check_errors_total", "counter", "Checks that could not read the database.", readErrors)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = io.WriteString(w, b.String())
}
