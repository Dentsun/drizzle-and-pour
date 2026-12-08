//go:build integration

package pg_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
)

func startPostgres(t *testing.T) (*tcpostgres.PostgresContainer, pg.Config) {
	t.Helper()
	ctr, cfg, err := pgtest.Start(context.Background(), "ledger")
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	return ctr, cfg
}

func TestPoolConnectsAndIsHealthy(t *testing.T) {
	_, cfg := startPostgres(t)
	ctx := context.Background()
	pool, err := pg.NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if err := pg.Healthy(ctx, pool); err != nil {
		t.Fatalf("Healthy: %v", err)
	}
	var one int
	if err := pool.QueryRow(ctx, "select 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("select 1: %d, %v", one, err)
	}
}

func TestHealthyFailsWhenServerStops(t *testing.T) {
	ctr, cfg := startPostgres(t)
	ctx := context.Background()
	pool, err := pg.NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := pg.Healthy(ctx, pool); err != nil {
		t.Fatalf("Healthy before stop: %v", err)
	}

	stopTimeout := 5 * time.Second
	if err := ctr.Stop(ctx, &stopTimeout); err != nil {
		t.Fatal(err)
	}

	if err := pg.Healthy(ctx, pool); err == nil {
		t.Fatal("Healthy returned nil with the server stopped")
	}
}

// recordSpans makes a recording SDK provider global for the test, so a pool built after it traces into rec.
func recordSpans(t *testing.T) (*tracetest.SpanRecorder, trace.Tracer) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	return rec, tp.Tracer("test")
}

const markerArg = "arg-must-not-leak"

// sqlcTx runs what a service handler runs: a transaction holding one sqlc-style named query with an argument.
func sqlcTx(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var got string
	if err := tx.QueryRow(ctx, "-- name: EchoArg :one\nselect $1::text", markerArg).Scan(&got); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func TestNewPool_StatementAndAcquireSpansUnderRecordingParent(t *testing.T) {
	_, cfg := startPostgres(t)
	rec, tr := recordSpans(t)
	pool, err := pg.NewPool(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	ctx, parent := tr.Start(context.Background(), "handler")
	if err := sqlcTx(ctx, pool); err != nil {
		t.Fatal(err)
	}
	parent.End()

	var names []string
	for _, s := range rec.Ended() {
		if s.Name() == "handler" {
			continue
		}
		names = append(names, s.Name())
		if s.Parent().SpanID() != parent.SpanContext().SpanID() {
			t.Errorf("span %q has parent %s, want the handler span %s", s.Name(), s.Parent().SpanID(), parent.SpanContext().SpanID())
		}
		for _, a := range s.Attributes() {
			if strings.Contains(a.Value.String(), markerArg) {
				t.Errorf("span %q attribute %s holds a query argument", s.Name(), a.Key)
			}
		}
		for _, e := range s.Events() {
			t.Errorf("span %q has event %q: the tracer records nothing but the name and status", s.Name(), e.Name)
		}
	}
	if want := []string{"pg.acquire", "pg begin", "pg EchoArg", "pg commit"}; !slices.Equal(names, want) {
		t.Errorf("spans %v, want %v in that order", names, want)
	}
}

type endSpy struct {
	noop.Span
	ended bool
}

func (s *endSpy) End(...trace.SpanEndOption) { s.ended = true }

func TestNewPool_NoSpanWithoutRecordingParent(t *testing.T) {
	_, cfg := startPostgres(t)
	rec, _ := recordSpans(t)
	pool, err := pg.NewPool(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if err := sqlcTx(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	// A sampled-out request's span does not record; the tracer must neither trace under it nor end it.
	parent := &endSpy{}
	if err := sqlcTx(trace.ContextWithSpan(context.Background(), parent), pool); err != nil {
		t.Fatal(err)
	}
	if parent.ended {
		t.Error("the tracer ended the caller's non-recording span")
	}

	if got := rec.Started(); len(got) != 0 {
		t.Errorf("%d spans started without a recording parent, first %q", len(got), got[0].Name())
	}
	if got := rec.Ended(); len(got) != 0 {
		t.Errorf("%d spans ended without a recording parent, first %q", len(got), got[0].Name())
	}
}

func TestNewPool_CancelledStatementSpanIsError(t *testing.T) {
	_, cfg := startPostgres(t)
	rec, tr := recordSpans(t)
	pool, err := pg.NewPool(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := pg.Healthy(context.Background(), pool); err != nil { // connect first, so the 20 ms are the statement's
		t.Fatal(err)
	}

	ctx, parent := tr.Start(context.Background(), "handler")
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	_, err = pool.Exec(cctx, "select pg_sleep(1)")
	cancel()
	parent.End()
	if err == nil {
		t.Fatal("pg_sleep(1) under a 20 ms context returned no error")
	}

	for _, s := range rec.Ended() {
		if s.Name() != "pg select" {
			continue
		}
		if s.Status().Code != codes.Error {
			t.Errorf("pg select status %v, want error", s.Status().Code)
		}
		if d := s.EndTime().Sub(s.StartTime()); d > 500*time.Millisecond {
			t.Errorf("pg select lasted %s, want it cut near 20ms", d)
		}
		return
	}
	t.Fatal("no pg select span")
}
