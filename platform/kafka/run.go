package kafka

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	platformotel "github.com/Dentsun/drizzle-and-pour/platform/otel"
)

// MaxAttempts is how many times a record is handled before it goes to the dead-letter topic.
const MaxAttempts = 5

// DeadLetterSuffix is appended to a record's topic to name its dead-letter topic: drizzle.<aggregate>.v1.dlq.
const DeadLetterSuffix = ".dlq"

// Handler applies one record. Return nil only after its effects are committed, because the offset is committed
// right after. The context carries the span started from the record's traceparent header.
type Handler func(ctx context.Context, r Record) error

// source is what Run needs from a Consumer, so the loop can be tested without a broker.
type source interface {
	Poll(ctx context.Context) ([]Record, error)
	Commit(ctx context.Context) error
	DeadLetter(ctx context.Context, r Record, cause error) error
}

// Run polls c and passes every record to h until ctx ends, then returns nil. A record whose handler fails is
// retried with a growing pause; after MaxAttempts it goes to its dead-letter topic, an error is logged and the
// drizzle_consumer_dead_letters_total counter rises (the alert), and the loop moves on so one bad record cannot stall
// its partition. The offsets are committed only after every record of a poll has been handled or dead-lettered.
// Run returns an error when the dead-letter topic cannot be written; the offset is not committed, so a restart
// handles the record again.
func Run(ctx context.Context, c *Consumer, h Handler) error {
	return run(ctx, c, h, backoff)
}

func run(ctx context.Context, src source, h Handler, pause func(attempt int) time.Duration) error {
	for {
		recs, pollErr := src.Poll(ctx)
		for _, r := range recs {
			if err := handle(ctx, src, h, r, pause); err != nil {
				if ctx.Err() != nil {
					return nil // unhandled records stay uncommitted and are delivered again
				}
				return err
			}
		}
		if len(recs) > 0 {
			if err := src.Commit(ctx); err != nil && ctx.Err() == nil {
				return err
			}
		}
		switch {
		case ctx.Err() != nil:
			return nil
		case pollErr != nil:
			slog.Error("kafka poll failed", "err", pollErr)
			if !sleep(ctx, time.Second) {
				return nil
			}
		}
	}
}

func handle(ctx context.Context, src source, h Handler, r Record, pause func(int) time.Duration) error {
	var err error
	for attempt := 1; attempt <= MaxAttempts; attempt++ {
		if err = attemptOnce(ctx, h, r); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Warn("kafka handler failed", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset, "attempt", attempt, "err", err)
		if attempt < MaxAttempts && !sleep(ctx, pause(attempt)) {
			return ctx.Err()
		}
	}
	if derr := src.DeadLetter(ctx, r, err); derr != nil {
		return fmt.Errorf("kafka: dead-letter %s[%d]@%d: %w", r.Topic, r.Partition, r.Offset, derr)
	}
	slog.Error("kafka record dead-lettered", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset, "err", err)
	deadLetters.Add(ctx, 1, metric.WithAttributes(attribute.String("topic", r.Topic)))
	return nil
}

func attemptOnce(ctx context.Context, h Handler, r Record) error {
	ctx, span := otel.Tracer("platform/kafka").Start(platformotel.ContextWithTraceparent(ctx, r.Headers["traceparent"]),
		"consume "+r.Topic, trace.WithSpanKind(trace.SpanKindConsumer))
	defer span.End()
	err := h(ctx, r)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

var deadLetters, _ = otel.Meter("platform/kafka").Int64Counter("drizzle_consumer_dead_letters_total",
	metric.WithDescription("Records moved to a dead-letter topic after MaxAttempts failed attempts."))

func backoff(attempt int) time.Duration {
	return min(100*time.Millisecond<<(attempt-1), 2*time.Second)
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// DeadLetter writes r to its dead-letter topic with the headers it came with plus the cause, and waits for the broker.
func (c *Consumer) DeadLetter(ctx context.Context, r Record, cause error) error {
	hdrs := make([]kgo.RecordHeader, 0, len(r.Headers)+2)
	for k, v := range r.Headers {
		hdrs = append(hdrs, kgo.RecordHeader{Key: k, Value: []byte(v)})
	}
	hdrs = append(hdrs,
		kgo.RecordHeader{Key: "dlq-error", Value: []byte(cause.Error())},
		kgo.RecordHeader{Key: "dlq-source", Value: fmt.Appendf(nil, "%s[%d]@%d", r.Topic, r.Partition, r.Offset)},
	)
	res := c.cl.ProduceSync(ctx, &kgo.Record{Topic: r.Topic + DeadLetterSuffix, Key: r.Key, Value: r.Value, Headers: hdrs})
	return res.FirstErr()
}
