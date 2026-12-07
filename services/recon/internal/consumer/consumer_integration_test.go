//go:build integration

package consumer_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/consumer"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/recontest"
)

func TestMain(m *testing.M) { os.Exit(recontest.Main(m)) }

type env struct {
	t *testing.T
	d *recontest.DB
	c *consumer.Consumer
}

func newEnv(t *testing.T) *env {
	d := recontest.New(t)
	return &env{t: t, d: d, c: consumer.New(d.AppPool(2), clock.NewFake(time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)))}
}

func record(t *testing.T, eventType string, payload proto.Message) kafka.Record {
	t.Helper()
	body, err := anypb.New(payload)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := proto.Marshal(&eventsv1.Envelope{EventId: uuid.Must(uuid.NewV7()).String(), Type: eventType, OccurredAt: timestamppb.Now(), Payload: body})
	if err != nil {
		t.Fatal(err)
	}
	return kafka.Record{Topic: "drizzle.test.v1", Value: raw}
}

func (e *env) handle(r kafka.Record) {
	e.t.Helper()
	if err := e.c.Handle(context.Background(), r); err != nil {
		e.t.Fatal(err)
	}
}

type row struct{ Date, Type, Ref, Detail string }

func (e *env) rows() []row {
	e.t.Helper()
	rs, err := e.d.Owner.Query(context.Background(), `select business_date::text, type, ref, detail from exceptions order by type, ref`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		if err := rs.Scan(&r.Date, &r.Type, &r.Ref, &r.Detail); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (e *env) events() int {
	e.t.Helper()
	var n int
	if err := e.d.Owner.QueryRow(context.Background(), `select count(*) from outbox where event_type = 'recon.exception.opened'`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestConsumer_Redelivered_OneRow(t *testing.T) {
	e := newEnv(t)
	r := record(t, "clearing.exception", &eventsv1.ClearingException{BusinessDate: "2026-12-05", Type: "force_post", FileId: "f", Seq: 3, LifecycleId: "lc"})
	e.handle(r)
	e.handle(r)
	if got := e.rows(); len(got) != 1 || got[0] != (row{"2026-12-05", "force_post", "f:3", "lifecycle lc"}) {
		t.Fatalf("rows %v, want one force_post f:3", got)
	}
	if n := e.events(); n != 1 {
		t.Fatalf("%d recon.exception.opened events, want 1", n)
	}
}

func TestConsumer_EventsBecomeExceptions(t *testing.T) {
	e := newEnv(t)
	for _, r := range []kafka.Record{
		record(t, "clearing.exception", &eventsv1.ClearingException{BusinessDate: "2026-12-05", Type: "bad_file", FileId: "f", Detail: "checksum"}),
		record(t, "settlement.exception", &eventsv1.SettlementException{BusinessDate: "2026-12-05", Type: "liquidity_shortfall", ExpectedMinor: 500, ActualMinor: 200}),
		// Another event about the same thing opens nothing more.
		record(t, "settlement.exception", &eventsv1.SettlementException{BusinessDate: "2026-12-05", Type: "liquidity_shortfall", ExpectedMinor: 500, ActualMinor: 300}),
		record(t, "transfer.failed", &eventsv1.TransferFailed{IntentKey: "settlement:2026-12-05", Reason: "refused", CancelIntentKey: "cancel:settlement:2026-12-05", Kind: "settlement", BusinessDate: "2026-12-05"}),
		record(t, "clearing.record.posted", &eventsv1.ClearingRecordPosted{BusinessDate: "2026-12-05"}),
	} {
		e.handle(r)
	}
	want := []row{
		{"2026-12-05", "bad_file", "f", "checksum"},
		{"2026-12-05", "liquidity_shortfall", "", "expected 500 minor, actual 200 minor"},
		{"2026-12-05", "transfer_failed", "settlement:2026-12-05", "settlement refused; nonce cancelled by cancel:settlement:2026-12-05"},
	}
	got := e.rows()
	if len(got) != len(want) {
		t.Fatalf("rows %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("row %d %v, want %v", i, got[i], want[i])
		}
	}
	if n := e.events(); n != 3 {
		t.Fatalf("%d recon.exception.opened events, want 3", n)
	}
}

func TestConsumer_BadEnvelope_Permanent(t *testing.T) {
	e := newEnv(t)
	err := e.c.Handle(context.Background(), kafka.Record{Topic: "drizzle.clearing.v1", Value: []byte("not a protobuf")})
	if !kafka.IsPermanent(err) {
		t.Fatalf("err %v, want permanent", err)
	}
}

func TestRecon_TransferFailedUnverified_OneException(t *testing.T) {
	e := newEnv(t)
	r := record(t, "transfer.failed", &eventsv1.TransferFailed{IntentKey: "settlement:2026-12-05", Reason: "unverified", Kind: "settlement", BusinessDate: "2026-12-05"})
	e.handle(r)
	e.handle(r)
	if got := e.rows(); len(got) != 1 || got[0] != (row{"2026-12-05", "transfer_failed", "settlement:2026-12-05", "settlement unverified"}) {
		t.Fatalf("rows %v, want one transfer_failed settlement:2026-12-05 with detail settlement unverified", got)
	}
	if n := e.events(); n != 1 {
		t.Fatalf("%d recon.exception.opened events, want 1", n)
	}
}
