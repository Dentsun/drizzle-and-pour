// Package consumer turns the exceptions other services publish into rows of recon's exception queue.
package consumer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/inbox"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/match"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/queue"
)

// Name is recon's inbox consumer name and its Kafka consumer group.
const Name = "recon"

// Topics are the topics recon reads.
var Topics = []string{"drizzle.clearing.v1", "drizzle.settlement.v1", "drizzle.transfer.v1"}

// Consumer opens exceptions from events.
type Consumer struct {
	pool  *pgxpool.Pool
	inbox inbox.Inbox
	clock clock.Clock
}

// New returns a Consumer over a pool that connects as recon_app.
func New(pool *pgxpool.Pool, clk clock.Clock) *Consumer {
	return &Consumer{pool: pool, inbox: inbox.New(Name), clock: clk}
}

// Handle is a kafka.Handler: it decodes the record's Envelope and opens its exception in one transaction with its inbox
// row, so a redelivery opens nothing. Every other event type is skipped.
func (c *Consumer) Handle(ctx context.Context, r kafka.Record) error {
	var env eventsv1.Envelope
	if err := proto.Unmarshal(r.Value, &env); err != nil {
		return kafka.Permanent(fmt.Errorf("decode envelope at %s[%d]@%d: %w", r.Topic, r.Partition, r.Offset, err))
	}
	eventID, err := uuid.Parse(env.GetEventId())
	if err != nil {
		return kafka.Permanent(fmt.Errorf("event id %q: %w", env.GetEventId(), err))
	}
	var (
		msg     proto.Message
		finding func() (string, match.Finding)
	)
	switch env.GetType() {
	case "clearing.exception":
		m := &eventsv1.ClearingException{}
		msg, finding = m, func() (string, match.Finding) { return m.GetBusinessDate(), clearing(m) }
	case "settlement.exception":
		m := &eventsv1.SettlementException{}
		msg, finding = m, func() (string, match.Finding) {
			return m.GetBusinessDate(), match.Finding{Type: m.GetType(), Detail: fmt.Sprintf("expected %d minor, actual %d minor", m.GetExpectedMinor(), m.GetActualMinor())}
		}
	case "transfer.failed":
		m := &eventsv1.TransferFailed{}
		msg, finding = m, func() (string, match.Finding) { return m.GetBusinessDate(), transferFailed(m) }
	default:
		return nil
	}
	if err := env.GetPayload().UnmarshalTo(msg); err != nil {
		return kafka.Permanent(fmt.Errorf("decode %s payload: %w", env.GetType(), err))
	}
	day, f := finding()
	date, err := time.Parse(queue.DateLayout, day)
	if err != nil {
		return kafka.Permanent(fmt.Errorf("%s business date %q: %w", env.GetType(), day, err))
	}
	return classify(pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		_, err := c.inbox.Handle(ctx, tx, eventID, func() error {
			_, err := queue.Open(ctx, tx, c.clock.Now(), date, f)
			return err
		})
		return err
	}))
}

// clearing refers a record-level exception to its record and a bad file to the file.
func clearing(m *eventsv1.ClearingException) match.Finding {
	if m.GetSeq() == 0 {
		return match.Finding{Type: m.GetType(), Ref: m.GetFileId(), Detail: m.GetDetail()}
	}
	return match.Finding{Type: m.GetType(), Ref: fmt.Sprintf("%s:%d", m.GetFileId(), m.GetSeq()), Detail: "lifecycle " + m.GetLifecycleId()}
}

func transferFailed(m *eventsv1.TransferFailed) match.Finding {
	detail := m.GetKind() + " " + m.GetReason()
	if m.GetCancelIntentKey() != "" {
		detail += "; nonce cancelled by " + m.GetCancelIntentKey()
	}
	return match.Finding{Type: "transfer_failed", Ref: m.GetIntentKey(), Detail: detail}
}

// classify marks an event the database refuses by a constraint (SQLSTATE class 23) as one a retry cannot fix.
func classify(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "23") {
		return kafka.Permanent(err)
	}
	return err
}
