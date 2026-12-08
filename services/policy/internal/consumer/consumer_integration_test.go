//go:build integration

package consumer_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/consumer"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/policytest"
)

func TestMain(m *testing.M) { os.Exit(policytest.Main(m)) }

type env struct {
	t *testing.T
	d *policytest.DB
	c *consumer.Consumer
}

func newEnv(t *testing.T) *env {
	d := policytest.New(t)
	return &env{t: t, d: d, c: consumer.New(d.AppPool(4))}
}

// event is one Envelope as it would arrive from Kafka; its ID is the dedupe key.
type event struct {
	id     uuid.UUID
	record kafka.Record
}

func newEvent(t *testing.T, eventType string, payload proto.Message) event {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	body, err := anypb.New(payload)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := proto.Marshal(&eventsv1.Envelope{EventId: id.String(), Type: eventType, OccurredAt: timestamppb.Now(), Payload: body})
	if err != nil {
		t.Fatal(err)
	}
	return event{id: id, record: kafka.Record{Topic: "drizzle.test.v1", Value: raw}}
}

func (e *env) handle(ev event) error { return e.c.Handle(context.Background(), ev.record) }

func (e *env) mustHandle(ev event) {
	e.t.Helper()
	if err := e.handle(ev); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) count(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.d.Owner.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

type spender struct {
	Kind, Status, Expiry          string
	PanHmac                       []byte
	AccountID, LedgerAccountID    uuid.UUID
	PerTxn, Daily, Version        int64
	BlockedMccs, AllowedMerchants []string
	ExpiresAt                     *time.Time
}

func (e *env) spender(sourceID string) spender {
	e.t.Helper()
	var s spender
	err := e.d.Owner.QueryRow(context.Background(), `
		select kind, status, coalesce(expiry, ''), pan_hmac, account_id, ledger_account_id, per_txn_limit_minor, daily_limit_minor,
		       version, blocked_mccs, allowed_merchants, expires_at from spenders where source_id = $1`, sourceID).
		Scan(&s.Kind, &s.Status, &s.Expiry, &s.PanHmac, &s.AccountID, &s.LedgerAccountID, &s.PerTxn, &s.Daily,
			&s.Version, &s.BlockedMccs, &s.AllowedMerchants, &s.ExpiresAt)
	if err != nil {
		e.t.Fatalf("spender %s: %v", sourceID, err)
	}
	return s
}

func (e *env) spenderCount() int { return e.count(`select count(*) from spenders`) }

var hmacB = bytes.Repeat([]byte{0xB2}, 32)

// cardHash is a stand-in for the card number HMAC: 32 bytes, different for every card.
func cardHash(cardID string) []byte {
	sum := sha256.Sum256([]byte(cardID))
	return sum[:]
}

func cardState(cardID string) *eventsv1.CardState {
	return &eventsv1.CardState{
		CardId: cardID, AccountId: uuid.NewString(), LedgerAccountId: uuid.NewString(), PanHmac: cardHash(cardID), Last4: "4242",
		Expiry: "2912", Status: "active", PerTxnLimitMinor: 12345, DailyLimitMinor: 67890, BlockedMccs: []string{"7995"},
	}
}

func subaccountState(subaccountID string, version int64) *eventsv1.SubaccountState {
	return &eventsv1.SubaccountState{
		SubaccountId: subaccountID, AccountId: uuid.NewString(), LedgerAccountId: uuid.NewString(), Status: "active",
		PerTxnLimitMinor: 1000, DailyLimitMinor: 5000, BlockedMccs: []string{"5967"}, AllowedMerchants: []string{"MERCHANT0000001"},
		ExpiresAt: timestamppb.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)), Version: version, CardPanHmac: hmacB, CardExpiry: "2912",
	}
}

func TestPolicy_CardCreated_CreatesSpenderWithTheEventsLimits(t *testing.T) {
	e := newEnv(t)
	card := cardState(uuid.NewString())

	e.mustHandle(newEvent(t, "card.created", &eventsv1.CardCreated{Card: card}))

	got := e.spender(card.CardId)
	if got.Kind != "card" || got.Status != "active" || got.Expiry != "2912" || !bytes.Equal(got.PanHmac, card.PanHmac) {
		t.Fatalf("spender = %+v", got)
	}
	if got.PerTxn != 12345 || got.Daily != 67890 {
		t.Fatalf("limits = %d and %d, want the event's 12345 and 67890: policy invents no defaults", got.PerTxn, got.Daily)
	}
	if got.AccountID.String() != card.AccountId || got.LedgerAccountID.String() != card.LedgerAccountId || !slices.Equal(got.BlockedMccs, []string{"7995"}) {
		t.Fatalf("spender = %+v, want the account, ledger account and blocked categories of the event", got)
	}
}

func TestPolicy_CardCreatedTwice_OneSpender(t *testing.T) {
	e := newEnv(t)
	card := cardState(uuid.NewString())

	redelivered := newEvent(t, "card.created", &eventsv1.CardCreated{Card: card})
	e.mustHandle(redelivered)
	e.mustHandle(redelivered)
	e.mustHandle(newEvent(t, "card.created", &eventsv1.CardCreated{Card: card})) // another event for the same card

	if n := e.spenderCount(); n != 1 {
		t.Fatalf("%d spenders, want 1", n)
	}
	if n := e.count(`select count(*) from inbox where event_id = $1`, redelivered.id); n != 1 {
		t.Fatalf("%d inbox rows for the redelivered event, want 1", n)
	}
}

func TestPolicy_CardCreated_ArrivingAfterAnUpdateDoesNotUndoIt(t *testing.T) {
	e := newEnv(t)
	card := cardState(uuid.NewString())
	frozen := proto.Clone(card).(*eventsv1.CardState)
	frozen.Status = "frozen"

	e.mustHandle(newEvent(t, "card.updated", &eventsv1.CardUpdated{Card: frozen}))
	e.mustHandle(newEvent(t, "card.created", &eventsv1.CardCreated{Card: card}))

	if got := e.spender(card.CardId); got.Status != "frozen" || e.spenderCount() != 1 {
		t.Fatalf("status = %s with %d spenders, want one frozen spender", got.Status, e.spenderCount())
	}
}

func TestPolicy_CardUpdated_ChangesStatusLimitsAndCategories(t *testing.T) {
	e := newEnv(t)
	card := cardState(uuid.NewString())
	e.mustHandle(newEvent(t, "card.created", &eventsv1.CardCreated{Card: card}))
	card.Status, card.PerTxnLimitMinor, card.DailyLimitMinor, card.BlockedMccs = "frozen", 100, 200, nil

	e.mustHandle(newEvent(t, "card.updated", &eventsv1.CardUpdated{Card: card}))

	got := e.spender(card.CardId)
	if got.Status != "frozen" || got.PerTxn != 100 || got.Daily != 200 || len(got.BlockedMccs) != 0 {
		t.Fatalf("spender = %+v", got)
	}
}

func TestPolicy_SubaccountCreated_BuildsTheSpenderFromTheEventAlone(t *testing.T) {
	e := newEnv(t)
	sub := subaccountState(uuid.NewString(), 1)

	e.mustHandle(newEvent(t, "subaccount.created", &eventsv1.SubaccountCreated{Subaccount: sub}))

	got := e.spender(sub.SubaccountId)
	if got.Kind != "subaccount" || got.Status != "active" || got.Version != 1 || got.PerTxn != 1000 || got.Daily != 5000 {
		t.Fatalf("spender = %+v", got)
	}
	if got.LedgerAccountID.String() != sub.LedgerAccountId || !bytes.Equal(got.PanHmac, hmacB) || got.Expiry != "2912" {
		t.Fatalf("spender = %+v, want the sub-account's ledger account, card hash and card expiry", got)
	}
	if !slices.Equal(got.AllowedMerchants, []string{"MERCHANT0000001"}) || !slices.Equal(got.BlockedMccs, []string{"5967"}) ||
		got.ExpiresAt == nil || !got.ExpiresAt.Equal(sub.ExpiresAt.AsTime()) {
		t.Fatalf("spender = %+v, want the sub-account's lists and expiry", got)
	}
}

func TestPolicy_SubaccountUpdated_IgnoresAnOlderOrEqualVersion(t *testing.T) {
	e := newEnv(t)
	sub := subaccountState(uuid.NewString(), 3)
	e.mustHandle(newEvent(t, "subaccount.updated", &eventsv1.SubaccountUpdated{Subaccount: sub}))

	for _, version := range []int64{2, 3} {
		stale := proto.Clone(sub).(*eventsv1.SubaccountState)
		stale.Version, stale.Status, stale.DailyLimitMinor = version, "frozen", 1
		e.mustHandle(newEvent(t, "subaccount.updated", &eventsv1.SubaccountUpdated{Subaccount: stale}))
		if got := e.spender(sub.SubaccountId); got.Status != "active" || got.Daily != 5000 || got.Version != 3 {
			t.Fatalf("after version %d: %+v, want the version 3 state kept", version, got)
		}
	}

	newer := proto.Clone(sub).(*eventsv1.SubaccountState)
	newer.Version, newer.Status = 4, "frozen"
	e.mustHandle(newEvent(t, "subaccount.updated", &eventsv1.SubaccountUpdated{Subaccount: newer}))
	if got := e.spender(sub.SubaccountId); got.Status != "frozen" || got.Version != 4 {
		t.Fatalf("spender = %+v, want version 4 frozen", got)
	}
}

func TestPolicy_SubaccountClosed_KeepsItsCardHashForALateClearing(t *testing.T) {
	e := newEnv(t)
	sub := subaccountState(uuid.NewString(), 1)
	e.mustHandle(newEvent(t, "subaccount.created", &eventsv1.SubaccountCreated{Subaccount: sub}))
	closed := proto.Clone(sub).(*eventsv1.SubaccountState)
	closed.Version, closed.Status, closed.CardPanHmac, closed.CardExpiry = 2, "closed", nil, ""

	e.mustHandle(newEvent(t, "subaccount.updated", &eventsv1.SubaccountUpdated{Subaccount: closed}))

	got := e.spender(sub.SubaccountId)
	if got.Status != "closed" || !bytes.Equal(got.PanHmac, hmacB) || got.Expiry != "2912" {
		t.Fatalf("spender = %+v, want closed with its card hash and expiry kept", got)
	}
}

func TestPolicy_EventsPolicyHasNoUseForAreSkipped(t *testing.T) {
	e := newEnv(t)
	for _, ev := range []event{
		newEvent(t, "hold.placed", &eventsv1.HoldPlaced{LifecycleId: "L", AmountMinor: 100}),
		newEvent(t, "hold.changed", &eventsv1.HoldChanged{LifecycleId: "L", IncrementMinor: 100}),
		newEvent(t, "card.authorized", &eventsv1.HoldPlaced{}),
	} {
		e.mustHandle(ev)
	}
	if n := e.count(`select count(*) from inbox`); n != 0 {
		t.Fatalf("%d inbox rows, want 0 for events that are skipped", n)
	}
}

func TestPolicy_UndecodableEvent_ReturnsAnErrorAndLeavesNothing(t *testing.T) {
	e := newEnv(t)
	card := cardState("not-a-uuid")
	for name, ev := range map[string]event{
		"bad id":          newEvent(t, "card.created", &eventsv1.CardCreated{Card: card}),
		"not an envelope": {record: kafka.Record{Topic: "drizzle.card.v1", Value: []byte{0xff, 0xff, 0xff}}},
	} {
		if err := e.handle(ev); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if e.spenderCount() != 0 || e.count(`select count(*) from inbox`) != 0 {
		t.Fatal("a failed event left a spender or an inbox row behind")
	}
}

// The service connects as policy_app, which can add rows but not delete them or rewrite what a reservation counted.
// Only the daily prune deletes, and only from the inbox (TestPrune_RoleDeletesOnlyItsOwnTables).
func TestPolicy_AppRoleCannotDeleteOrRewriteHistory(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 100)
	app := e.d.AppPool(1)
	for _, sql := range []string{
		`delete from reservations`,
		`update reservations set amount_minor = 1`,
		`update reservations set usage_date = usage_date + 1`,
		`delete from decisions`,
	} {
		if _, err := app.Exec(context.Background(), sql); err == nil {
			t.Errorf("policy_app ran %q", sql)
		}
	}
}

func TestPolicy_HoldReleased_RedeliveredPartialReleaseLowersTheCounterOnce(t *testing.T) {
	e := newEnv(t)
	sp := e.d.SeedSpender()
	e.d.Reserve(sp, "L", "000001", 2000)
	ev := newEvent(t, "hold.released", &eventsv1.HoldReleased{
		LifecycleId: "L", ReleasedMinor: 500, RemainingHeldMinor: 1500, Reason: eventsv1.HoldReleased_REASON_REVERSED,
	})

	e.mustHandle(ev)
	e.mustHandle(ev)

	if got := e.d.Used(sp); got != 1500 {
		t.Fatalf("counter = %d, want 1500: a redelivered event must not release twice", got)
	}
}

func TestPolicy_HoldReleased_FailureRollsBackItsInboxRow(t *testing.T) {
	e := newEnv(t)
	ev := newEvent(t, "hold.released", &eventsv1.HoldReleased{LifecycleId: "L", ReleasedMinor: 1, Reason: eventsv1.HoldReleased_REASON_UNSPECIFIED})

	if err := e.handle(ev); err == nil {
		t.Fatal("an event with no reason was applied")
	}
	if n := e.count(`select count(*) from inbox where event_id = $1`, ev.id); n != 0 {
		t.Fatalf("%d inbox rows, want 0: the redelivery must run again", n)
	}
}
