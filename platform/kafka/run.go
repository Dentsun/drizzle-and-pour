package kafka

import (
	"context"
	"errors"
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

// MaxAttempts is how many times a record that fails permanently is handled before it goes to the dead-letter topic.
const MaxAttempts = 5

// deadLetterTimeout bounds the dead-letter write, because franz-go retries a produce for ever by default.
const deadLetterTimeout = 10 * time.Second

type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// Permanent marks a handler error as one that retrying cannot fix (a record that does not decode, an id that does not
// parse, a constraint it can never satisfy). Only such a record is dead-lettered; every other failure is retried until
// it clears, because a dead-lettered valid event is lost to the service.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

// IsPermanent reports whether err, or an error it wraps, was marked with Permanent.
func IsPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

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
// retried with a growing pause (capped at two seconds). A failure marked Permanent goes to the record's dead-letter
// topic after MaxAttempts, an error is logged and the drizzle_consumer_dead_letters_total counter rises (the alert),
// and the loop moves on so one bad record cannot stall its partition. Any other failure is retried until it clears
// or ctx ends: the partition waits, and nothing is dead-lettered or committed. The offsets are committed only after
// every record of a poll has been handled or dead-lettered; a commit that fails is logged and the next poll or a
// redelivery covers it, which the consumer's inbox makes safe.
// Run returns an error when the dead-letter topic cannot be written within ten seconds; the offset is not committed,
// so a restart handles the record again.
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
				slog.Warn("kafka commit failed, records may be delivered again", "err", err)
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
	for attempt := 1; ; attempt++ {
		if err = attemptOnce(ctx, h, r); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Warn("kafka handler failed", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset, "attempt", attempt, "permanent", IsPermanent(err), "err", err)
		if IsPermanent(err) && attempt >= MaxAttempts {
			break
		}
		if !sleep(ctx, pause(attempt)) {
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
	if attempt >= 6 { // 100 ms doubled five times is already past the cap; a larger shift would overflow
		return 2 * time.Second
	}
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
	ctx, cancel := context.WithTimeout(ctx, deadLetterTimeout)
	defer cancel()
	res := c.dlq.ProduceSync(ctx, &kgo.Record{Topic: r.Topic + DeadLetterSuffix, Key: r.Key, Value: r.Value, Headers: hdrs})
	return res.FirstErr()
}
