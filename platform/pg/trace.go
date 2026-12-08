package pg

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "github.com/Dentsun/drizzle-and-pour/platform/pg"

// statementTracer gives each pool acquire and each statement a span, so a trace shows the wait for a connection apart
// from the time at the database. It records only a name and an error status: never SQL text or arguments, which carry
// the PAN HMAC. It traces only under a recording span, so background loops and sampled-out requests add nothing.
type statementTracer struct{ tracer trace.Tracer }

// ownSpan marks the span this tracer started, so its End never ends the caller's span.
type ownSpan struct{}

func (s statementTracer) start(ctx context.Context, name string) context.Context {
	if !trace.SpanFromContext(ctx).IsRecording() {
		return ctx
	}
	ctx, span := s.tracer.Start(ctx, name)
	return context.WithValue(ctx, ownSpan{}, span)
}

func end(ctx context.Context, err error) {
	span, ok := ctx.Value(ownSpan{}).(trace.Span)
	if !ok {
		return
	}
	if err != nil {
		span.SetStatus(codes.Error, "")
	}
	span.End()
}

func (s statementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return s.start(ctx, "pg "+statementName(data.SQL))
}

func (statementTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	end(ctx, data.Err)
}

func (s statementTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return s.start(ctx, "pg.acquire")
}

func (statementTracer) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	end(ctx, data.Err)
}

func newStatementTracer() statementTracer { return statementTracer{tracer: otel.Tracer(tracerName)} }

// statementName is sqlc's query name from its "-- name: X" first line, else the SQL's first word lower-cased.
func statementName(sql string) string {
	if rest, ok := strings.CutPrefix(sql, "-- name: "); ok {
		if f := strings.Fields(rest); len(f) > 0 {
			return f[0]
		}
		return "query"
	}
	word := strings.TrimLeft(sql, " \t\r\n")
	n := strings.IndexFunc(word, func(r rune) bool { return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') })
	if n == 0 || word == "" {
		return "query"
	}
	if n > 0 {
		word = word[:n]
	}
	return strings.ToLower(word)
}
