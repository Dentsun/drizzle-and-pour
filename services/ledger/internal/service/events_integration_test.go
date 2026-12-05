//go:build integration

package service_test

import (
	"bytes"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

const (
	evHoldPlaced    = "hold.placed"
	evHoldChanged   = "hold.changed"
	evHoldReleased  = "hold.released"
	evTxPosted      = "transaction.posted"
	evOverdrawn     = "account.overdrawn"
	reasonReversed  = eventsv1.HoldReleased_REASON_REVERSED
	reasonExpired   = eventsv1.HoldReleased_REASON_EXPIRED
	reasonCaptured  = eventsv1.HoldReleased_REASON_CAPTURED
	earlyHoldExpiry = -2 * time.Hour // relative to holdExpiry: a hold that expires before the others
)

type outboxRow struct {
	ID          uuid.UUID
	Aggregate   string
	Key         string
	Type        string
	Payload     []byte
	Traceparent *string
}

// outboxRows returns the outbox rows of the given event types (all when none given) in insertion order: the IDs are UUIDv7.
func (e *env) outboxRows(t *testing.T, types ...string) []outboxRow {
	t.Helper()
	rows, err := e.db.Owner.Query(ctxT(t), `
		select id, aggregate_type, aggregate_id, event_type, payload, traceparent from outbox
		 where coalesce(cardinality($1::text[]), 0) = 0 or event_type = any($1) order by id`, types)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.ID, &r.Aggregate, &r.Key, &r.Type, &r.Payload, &r.Traceparent); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// unpack decodes the row's envelope, checks it agrees with the row, and decodes the payload into msg.
func unpack[M proto.Message](t *testing.T, r outboxRow, msg M) M {
	t.Helper()
	var env eventsv1.Envelope
	if err := proto.Unmarshal(r.Payload, &env); err != nil {
		t.Fatalf("outbox %s: payload is not an Envelope: %v", r.ID, err)
	}
	if env.EventId != r.ID.String() || env.Type != r.Type || env.AggregateId != r.Key || env.OccurredAt.CheckValid() != nil {
		t.Fatalf("outbox %s: envelope %v disagrees with the row (%s, %s)", r.ID, &env, r.Type, r.Key)
	}
	if err := env.Payload.UnmarshalTo(msg); err != nil {
		t.Fatalf("outbox %s: payload is not a %s: %v", r.ID, msg.ProtoReflect().Descriptor().FullName(), err)
	}
	return msg
}

// only returns the one outbox row of eventType, failing if there are none or several.
func (e *env) only(t *testing.T, eventType string) outboxRow {
	t.Helper()
	rows := e.outboxRows(t, eventType)
	if len(rows) != 1 {
		t.Fatalf("%d %s events, want 1", len(rows), eventType)
	}
	return rows[0]
}

func (e *env) releases(t *testing.T) []*eventsv1.HoldReleased {
	t.Helper()
	var out []*eventsv1.HoldReleased
	for _, r := range e.outboxRows(t, evHoldReleased) {
		out = append(out, unpack(t, r, &eventsv1.HoldReleased{}))
	}
	return out
}

func (e *env) requireEventCounts(t *testing.T, want map[string]int) {
	t.Helper()
	got := map[string]int{}
	for _, r := range e.outboxRows(t) {
		got[r.Type]++
	}
	for typ := range want {
		if got[typ] != want[typ] {
			t.Fatalf("outbox event counts = %v, want %v", got, want)
		}
	}
	for typ := range got {
		if _, ok := want[typ]; !ok {
			t.Fatalf("outbox event counts = %v, want %v", got, want)
		}
	}
}

// requireEventsMatchState replays the published events and compares them with the database: every place, increment
// and posting has exactly one event, and per hold, placed plus incremented less released equals what the hold holds.
// A duplicate event, or a missing one, breaks one of the equalities.
func (e *env) requireEventsMatchState(t *testing.T) {
	t.Helper()
	replayed := map[string]int64{}
	var placed, changed, posted int
	for _, r := range e.outboxRows(t) {
		switch r.Type {
		case evHoldPlaced:
			m := unpack(t, r, &eventsv1.HoldPlaced{})
			replayed[m.LifecycleId] += m.AmountMinor
			placed++
		case evHoldChanged:
			m := unpack(t, r, &eventsv1.HoldChanged{})
			replayed[m.LifecycleId] += m.IncrementMinor
			changed++
		case evHoldReleased:
			m := unpack(t, r, &eventsv1.HoldReleased{})
			replayed[m.LifecycleId] -= m.ReleasedMinor
		case evTxPosted:
			unpack(t, r, &eventsv1.TransactionPosted{})
			posted++
		case evOverdrawn:
			m := unpack(t, r, &eventsv1.AccountOverdrawn{})
			if m.AvailableMinor >= 0 || m.AvailableMinor != m.PostedMinor-m.HeldMinor {
				t.Fatalf("account.overdrawn with available %d (posted %d held %d)", m.AvailableMinor, m.PostedMinor, m.HeldMinor)
			}
		default:
			t.Fatalf("unexpected event type %s", r.Type)
		}
	}
	rows, err := e.db.Owner.Query(ctxT(t), "select lifecycle_id, held_minor from holds")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var lifecycle string
		var held int64
		if err := rows.Scan(&lifecycle, &held); err != nil {
			t.Fatal(err)
		}
		if replayed[lifecycle] != held {
			t.Errorf("hold %s: events replay to held %d, the hold holds %d", lifecycle, replayed[lifecycle], held)
		}
		delete(replayed, lifecycle)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for lifecycle, v := range replayed {
		t.Errorf("events name hold %s (replay %d) but it does not exist", lifecycle, v)
	}
	for _, c := range []struct {
		what string
		got  int
		want int
	}{
		{"hold.placed", placed, e.eventCount(t, "place")},
		{"hold.changed", changed, e.eventCount(t, "increment")},
		{"transaction.posted", posted, e.count(t, "transactions")},
	} {
		if c.got != c.want {
			t.Errorf("%d %s events, want %d", c.got, c.what, c.want)
		}
	}
}

// overdrawnClearings counts the captures whose stored answer is overdrawn.
func (e *env) overdrawnClearings(t *testing.T) int {
	t.Helper()
	return e.countWhere(t, "select count(*) from transactions where reference->>'ledger_overdrawn' = 'true'")
}

func TestOutbox_WrittenInSameTransaction(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)

	// xmin is the ID of the transaction that wrote a row version: an event and its change must share it.
	sameTx := func(eventType, table, where string) string {
		t.Helper()
		var same bool
		var xid string
		q := fmt.Sprintf(`select (select xmin::text from outbox where event_type = $1) = (select xmin::text from %s where %s),
		                         (select xmin::text from outbox where event_type = $1)`, table, where)
		if err := e.db.Owner.QueryRow(ctxT(t), q, eventType).Scan(&same, &xid); err != nil {
			t.Fatal(err)
		}
		if !same {
			t.Fatalf("%s was written in another database transaction than its %s change", eventType, table)
		}
		return xid
	}
	xidPosted := sameTx(evTxPosted, "transactions", "true")

	e.mustPlace(t, "hold:L1", alice, "L1", 300)
	xidPlaced := sameTx(evHoldPlaced, "holds", "lifecycle_id = 'L1'")
	e.mustIncrement(t, "inc:L1:1", "L1", 100)
	xidChanged := sameTx(evHoldChanged, "holds", "lifecycle_id = 'L1'")
	e.mustRelease(t, "rel:L1:1", "L1", 50, "")
	var releasedSame bool
	err := e.db.Owner.QueryRow(ctxT(t), `select (select xmin::text from outbox where event_type = 'hold.released') = (select xmin::text from holds where lifecycle_id = 'L1')`).Scan(&releasedSame)
	if err != nil || !releasedSame {
		t.Fatalf("hold.released shares a transaction with the hold change: %v, %v", releasedSame, err)
	}
	if xidPosted == xidPlaced || xidPlaced == xidChanged {
		t.Fatalf("calls shared a transaction (%s, %s, %s): the check proves nothing", xidPosted, xidPlaced, xidChanged)
	}
}

// fault is where an injected failure strikes: an insert into tables, immediately or when the transaction commits.
type fault struct {
	name     string
	tables   []string
	deferred bool
}

// injectFault makes every insert into the fault's tables raise an error.
func (e *env) injectFault(t *testing.T, f fault) {
	t.Helper()
	sql := `create function fail_insert() returns trigger language plpgsql as $$ begin raise exception 'injected failure'; end $$;`
	for _, table := range f.tables {
		if f.deferred {
			sql += ` create constraint trigger fail_` + table + ` after insert on ` + table + ` deferrable initially deferred for each row execute function fail_insert();`
		} else {
			sql += ` create trigger fail_` + table + ` before insert on ` + table + ` for each row execute function fail_insert();`
		}
	}
	if _, err := e.db.Owner.Exec(ctxT(t), sql); err != nil {
		t.Fatal(err)
	}
}

func (e *env) removeFault(t *testing.T, f fault) {
	t.Helper()
	sql := ""
	for _, table := range f.tables {
		sql += "drop trigger fail_" + table + " on " + table + "; "
	}
	if _, err := e.db.Owner.Exec(ctxT(t), sql+"drop function fail_insert()"); err != nil {
		t.Fatal(err)
	}
}

// A failure after the event insert rolls back the change as well as the event, and a failure of the change's own
// commit, after the events were inserted, rolls back the events: nothing is published for a change that did not happen.
func TestOutbox_RollbackLeavesNoEvent(t *testing.T) {
	for _, f := range []fault{
		{"outbox insert fails", []string{"outbox"}, false},
		{"outbox commit fails", []string{"outbox"}, true},
		{"state commit fails after the event insert", []string{"transactions", "hold_events"}, true},
	} {
		t.Run(f.name, func(t *testing.T) {
			e := newEnv(t)
			alice := e.customer(t, "alice", 1000)
			e.mustPlace(t, "hold:A", alice, "A", 300)
			e.placeExpiring(t, "hold:E", alice, "E", 100, holdExpiry.AsTime().Add(earlyHoldExpiry))
			holdA := e.hold(t, "A")
			ctx := ctxT(t)
			calls := map[string]func() error{
				"post": func() error {
					_, err := e.post(ctx, "dep:2", "deposit_usdc", nil, debit("deposit_usdc", 500), credit("customer:alice", 500))
					return err
				},
				"place":     func() error { _, err := e.place(ctx, "hold:P", alice, "P", 200); return err },
				"increment": func() error { _, err := e.increment(ctx, "inc:A:1", "A", 100); return err },
				"release":   func() error { _, err := e.release(ctx, "rel:A:1", "A", 50, ""); return err },
				"capture":   func() error { _, err := e.capture(ctx, "clr:A:1", "A", alice, 100, 0, false); return err },
				"expire":    func() error { _, err := e.expire(ctx, holdExpiry.AsTime().Add(earlyHoldExpiry+time.Hour)); return err },
			}
			names := []string{"post", "place", "increment", "release", "capture", "expire"}
			tables := []string{"transactions", "entries", "holds", "hold_events", "outbox"}
			snapshot := func() []int {
				var out []int
				for _, tb := range tables {
					out = append(out, e.count(t, tb))
				}
				return out
			}
			before, balance := snapshot(), e.balance(t, "customer:alice")

			e.injectFault(t, f)
			for _, name := range names {
				if err := calls[name](); status.Code(err) != codes.Internal {
					t.Fatalf("%s = %v, want an Internal error from the injected failure", name, err)
				}
			}
			if after := snapshot(); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Fatalf("row counts %v after the failed calls, want %v (%v): a change or an event outlived the other", after, before, tables)
			}
			if b := e.balance(t, "customer:alice"); !proto.Equal(b, balance) {
				t.Fatalf("balance %v after the failed calls, want %v", b, balance)
			}
			e.requireHoldUnchanged(t, holdA)
			e.db.AssertHeldMatchesActiveHolds(t)

			// The keys were not burned: with the fault gone every call succeeds once and writes its events.
			e.removeFault(t, f)
			for _, name := range names {
				if err := calls[name](); err != nil {
					t.Fatalf("%s after the fault: %v", name, err)
				}
			}
			e.requireEventCounts(t, map[string]int{evTxPosted: 3, evHoldPlaced: 3, evHoldChanged: 1, evHoldReleased: 3})
			e.requireEventsMatchState(t)
		})
	}
}

func TestEvents_HoldPlaced(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	hold := e.mustPlace(t, "hold:L1", alice, "L1", 300)

	r := e.only(t, evHoldPlaced)
	got := unpack(t, r, &eventsv1.HoldPlaced{})
	want := &eventsv1.HoldPlaced{HoldId: hold.Id, LifecycleId: "L1", AccountId: alice, AmountMinor: 300, ExpiresAt: holdExpiry}
	if !proto.Equal(got, want) {
		t.Fatalf("hold.placed = %v, want %v", got, want)
	}
	if r.Aggregate != "hold" || r.Key != alice || r.Traceparent != nil {
		t.Fatalf("row = aggregate %s key %s traceparent %v, want hold %s and none", r.Aggregate, r.Key, r.Traceparent, alice)
	}
}

func TestEvents_HoldChanged(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	e.mustPlace(t, "hold:L1", alice, "L1", 300)
	e.mustIncrement(t, "inc:L1:1", "L1", 150)
	e.mustIncrement(t, "inc:L1:2", "L1", 50)

	rows := e.outboxRows(t, evHoldChanged)
	if len(rows) != 2 {
		t.Fatalf("%d hold.changed events, want 2", len(rows))
	}
	for i, want := range []*eventsv1.HoldChanged{
		{LifecycleId: "L1", AccountId: alice, IncrementMinor: 150, NewAmountMinor: 450, IncrementKey: "inc:L1:1"},
		{LifecycleId: "L1", AccountId: alice, IncrementMinor: 50, NewAmountMinor: 500, IncrementKey: "inc:L1:2"},
	} {
		if got := unpack(t, rows[i], &eventsv1.HoldChanged{}); !proto.Equal(got, want) {
			t.Fatalf("hold.changed %d = %v, want %v", i, got, want)
		}
		if rows[i].Aggregate != "hold" || rows[i].Key != alice {
			t.Fatalf("row = %s/%s, want hold/%s", rows[i].Aggregate, rows[i].Key, alice)
		}
	}
}

func TestEvents_HoldReleased(t *testing.T) {
	released := func(lifecycle, account string, minor, remaining int64, reason eventsv1.HoldReleased_Reason) *eventsv1.HoldReleased {
		return &eventsv1.HoldReleased{LifecycleId: lifecycle, AccountId: account, ReleasedMinor: minor, RemainingHeldMinor: remaining, Reason: reason}
	}
	e := newEnv(t)
	alice := e.customer(t, "alice", 10000)
	var want []*eventsv1.HoldReleased

	e.mustPlace(t, "hold:R", alice, "R", 1000)
	e.mustIncrement(t, "inc:R:1", "R", 300)
	e.mustRelease(t, "void:R:1", "R", 0, "inc:R:1") // the increment's void
	voided := released("R", alice, 300, 1000, reasonReversed)
	voided.IncrementKey = "inc:R:1" // only an increment void names its increment
	want = append(want, voided)
	e.mustRelease(t, "rel:R:1", "R", 200, "") // partial
	want = append(want, released("R", alice, 200, 800, reasonReversed))
	e.mustRelease(t, "rel:R:2", "R", 0, "") // the rest
	want = append(want, released("R", alice, 800, 0, reasonReversed))

	e.placeExpiring(t, "hold:X", alice, "X", 400, holdExpiry.AsTime().Add(-time.Hour))
	e.mustExpire(t, holdExpiry.AsTime().Add(-time.Minute))
	want = append(want, released("X", alice, 400, 0, reasonExpired))

	e.mustPlace(t, "hold:C1", alice, "C1", 500)
	e.mustCapture(t, "clr:C1:1", "C1", alice, 200, 0, false) // partial capture releases what it posts
	want = append(want, released("C1", alice, 200, 300, reasonCaptured))
	e.mustCapture(t, "clr:C1:2", "C1", alice, 100, 0, true) // final capture releases whatever is left
	want = append(want, released("C1", alice, 300, 0, reasonCaptured))

	got := e.releases(t)
	if len(got) != len(want) {
		t.Fatalf("%d hold.released events, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if !proto.Equal(got[i], want[i]) {
			t.Errorf("hold.released %d = %v, want %v", i, got[i], want[i])
		}
	}
	for _, r := range e.outboxRows(t, evHoldReleased) {
		if r.Aggregate != "hold" || r.Key != alice {
			t.Fatalf("row = %s/%s, want hold/%s", r.Aggregate, r.Key, alice)
		}
	}
	e.requireEventsMatchState(t)
}

func TestEvents_TransactionPosted(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 0)
	tx := e.mustPost(t, "dep:1", "deposit_usdc", debit("deposit_usdc", 700), credit("customer:alice", 700))
	_, err := e.post(ctxT(t), "cap:1", "capital", reference(t, map[string]any{"memo": "do-not-copy-me"}), debit("treasury_usdc", 50), credit("equity_capital", 50))
	if err != nil {
		t.Fatal(err)
	}

	rows := e.outboxRows(t, evTxPosted)
	if len(rows) != 2 {
		t.Fatalf("%d transaction.posted events, want 2", len(rows))
	}
	deposit := unpack(t, rows[0], &eventsv1.TransactionPosted{})
	if deposit.TransactionId != tx.Id || deposit.Type != "deposit_usdc" || !deposit.PostedAt.AsTime().Equal(tx.CreatedAt.AsTime()) || len(deposit.Entries) != 2 {
		t.Fatalf("transaction.posted = %v, want transaction %v", deposit, tx)
	}
	for i, en := range deposit.Entries {
		id := e.accountID(t, tx.Entries[i].AccountCode)
		wantDir := eventsv1.Direction_DIRECTION_CREDIT
		if tx.Entries[i].Direction == ledgerv1.Direction_DIRECTION_DEBIT {
			wantDir = eventsv1.Direction_DIRECTION_DEBIT
		}
		if en.AccountId != id || en.Direction != wantDir || en.AmountMinor != 700 {
			t.Fatalf("entry %d = %v, want account %s %s 700", i, en, id, wantDir)
		}
	}
	if rows[0].Aggregate != "ledger" || rows[0].Key != alice {
		t.Fatalf("a customer posting is keyed %s/%s, want ledger/%s", rows[0].Aggregate, rows[0].Key, alice)
	}
	if bytes.Contains(rows[1].Payload, []byte("do-not-copy-me")) {
		t.Fatal("the reference leaked into the event")
	}
	if want := e.accountID(t, "treasury_usdc"); rows[1].Aggregate != "ledger" || rows[1].Key != want {
		t.Fatalf("a system-only posting is keyed %s/%s, want ledger/%s (its first entry's account)", rows[1].Aggregate, rows[1].Key, want)
	}
	e.requireEventsMatchState(t)
}

func (e *env) accountID(t *testing.T, code string) string {
	t.Helper()
	var id string
	if err := e.db.Owner.QueryRow(ctxT(t), "select id::text from accounts where code = $1", code).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// account.overdrawn follows the one rule: a posting that debits a customer leaves posted minus held below zero.
func TestEvents_AccountOverdrawnOnlyWhenAvailableBelowZero(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	e.mustPost(t, "clr:exact", "clearing", debit("customer:alice", 1000), credit("network_payable", 1000))
	if n := len(e.outboxRows(t, evOverdrawn)); n != 0 {
		t.Fatalf("a clearing that leaves exactly zero wrote %d account.overdrawn events", n)
	}
	e.mustPost(t, "dep:2", "deposit_usdc", debit("deposit_usdc", 500), credit("customer:alice", 500))
	e.mustPost(t, "clr:held", "clearing", debit("customer:alice", 100), credit("network_payable", 100))
	e.mustPost(t, "dep:3", "deposit_usdc", debit("deposit_usdc", 50), credit("customer:alice", 50))
	if _, err := e.post(ctxT(t), "adj:1", "adjustment", reference(t, map[string]any{"reason": "goodwill", "authorized_by": "ops"}), debit("customer:alice", 100), credit("equity_capital", 100)); err != nil {
		t.Fatal(err)
	}
	if n := len(e.outboxRows(t, evOverdrawn)); n != 0 {
		t.Fatalf("%d account.overdrawn events before any overdraft", n)
	}

	tx := e.mustPost(t, "clr:over", "clearing", debit("customer:alice", 500), credit("network_payable", 500))
	r := e.only(t, evOverdrawn)
	got := unpack(t, r, &eventsv1.AccountOverdrawn{})
	want := &eventsv1.AccountOverdrawn{AccountId: alice, TransactionId: tx.Id, PostedMinor: -150, HeldMinor: 0, AvailableMinor: -150}
	if !proto.Equal(got, want) {
		t.Fatalf("account.overdrawn = %v, want %v", got, want)
	}
	if r.Aggregate != "ledger" || r.Key != alice {
		t.Fatalf("row = %s/%s, want ledger/%s", r.Aggregate, r.Key, alice)
	}

	// A credit that leaves the account still negative does not overdraw it again.
	e.mustPost(t, "dep:4", "deposit_usdc", debit("deposit_usdc", 20), credit("customer:alice", 20))
	// An ACH return is the other type that may overdraw.
	tx = e.mustPost(t, "ach:1", "ach_return", debit("customer:alice", 30), credit("bank_cash", 30))
	rows := e.outboxRows(t, evOverdrawn)
	if len(rows) != 2 {
		t.Fatalf("%d account.overdrawn events, want 2", len(rows))
	}
	if got := unpack(t, rows[1], &eventsv1.AccountOverdrawn{}); got.TransactionId != tx.Id || got.AvailableMinor != -160 {
		t.Fatalf("second account.overdrawn = %v, want the ach_return with available -160", got)
	}
}

// Money held by active holds counts: posted 1000, held 600, a clearing of 500 leaves available -100.
func TestEvents_AccountOverdrawnCountsHeldFunds(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	e.mustPlace(t, "hold:L1", alice, "L1", 600)
	tx := e.mustPost(t, "clr:1", "clearing", debit("customer:alice", 500), credit("network_payable", 500))
	got := unpack(t, e.only(t, evOverdrawn), &eventsv1.AccountOverdrawn{})
	want := &eventsv1.AccountOverdrawn{AccountId: alice, TransactionId: tx.Id, PostedMinor: 500, HeldMinor: 600, AvailableMinor: -100}
	if !proto.Equal(got, want) {
		t.Fatalf("account.overdrawn = %v, want %v", got, want)
	}
}

func TestEvents_CaptureEmitsPostingReleaseAndOverdrawn(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	e.mustPlace(t, "hold:L1", alice, "L1", 400)

	// A tip above the hold is posted, and the customer's available funds end below zero.
	resp := e.mustCapture(t, "clr:L1", "L1", alice, 1200, 20, true)
	requireCaptured(t, resp, matched, true)
	if got := e.countWhere(t, "select count(*) from outbox"); got != 1+1+1+1+1 { // deposit + place + posting + release + overdrawn
		t.Fatalf("%d events, want 5", got)
	}
	over := unpack(t, e.only(t, evOverdrawn), &eventsv1.AccountOverdrawn{})
	want := &eventsv1.AccountOverdrawn{AccountId: alice, TransactionId: resp.Transaction.Id, PostedMinor: -200, HeldMinor: 0, AvailableMinor: -200}
	if !proto.Equal(over, want) {
		t.Fatalf("account.overdrawn = %v, want %v", over, want)
	}
	posted := unpack(t, e.outboxRows(t, evTxPosted)[1], &eventsv1.TransactionPosted{})
	if posted.TransactionId != resp.Transaction.Id || posted.Type != "clearing" || len(posted.Entries) != 3 {
		t.Fatalf("clearing event = %v", posted)
	}
	if rel := e.releases(t); len(rel) != 1 || rel[0].Reason != reasonCaptured || rel[0].ReleasedMinor != 400 {
		t.Fatalf("releases = %v, want one CAPTURED of 400", rel)
	}

	// Held money that the capture releases is not a shortfall: 1000 posted, 600 held, a final capture of 700.
	e2 := newEnv(t)
	bob := e2.customer(t, "bob", 1000)
	e2.mustPlace(t, "hold:L1", bob, "L1", 600)
	requireCaptured(t, e2.mustCapture(t, "clr:L1", "L1", bob, 700, 0, true), matched, false)
	if n := len(e2.outboxRows(t, evOverdrawn)); n != 0 {
		t.Fatalf("%d account.overdrawn events for a capture that leaves 300 available", n)
	}
	e2.requireEventsMatchState(t)
}

func TestEvents_LateAndForcePostedClearingsPostOnly(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	e.mustRelease(t, "rev:T", "T", 0, "") // a tombstone
	late := e.mustCapture(t, "clr:T", "T", alice, 100, 0, true)
	force := e.mustCapture(t, "clr:F", "F", alice, 100, 0, true)
	requireCaptured(t, late, ledgerv1.MatchKind_MATCH_KIND_LATE, false)
	requireCaptured(t, force, ledgerv1.MatchKind_MATCH_KIND_FORCE_POST, false)
	e.requireEventCounts(t, map[string]int{evTxPosted: 3}) // the deposit and two clearings; no hold event
	e.requireEventsMatchState(t)
}

func TestEvents_NoEventForTombstonesNoOpsAndRefusals(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 1000)
	base := map[string]int{evTxPosted: 1}
	ctx := ctxT(t)

	e.mustRelease(t, "rev:L1", "L1", 0, "") // a tombstone: a hold born reversed, with zero amounts
	e.requireEventCounts(t, base)
	if _, err := e.place(ctx, "hold:L1", alice, "L1", 100); err == nil { // refused behind the tombstone
		t.Fatal("place behind a tombstone succeeded")
	}
	e.mustRelease(t, "void:L2:1", "L2", 0, "inc:L2:1") // a void with no hold
	e.requireEventCounts(t, base)

	e.mustPlace(t, "hold:L3", alice, "L3", 300)
	e.mustRelease(t, "void:L3:9", "L3", 0, "inc:L3:9") // a void of an increment that never landed: tombstone event only
	if _, err := e.increment(ctx, "inc:L3:9", "L3", 50); err == nil {
		t.Fatal("a late increment after its void succeeded")
	}
	base[evHoldPlaced] = 1
	e.requireEventCounts(t, base)

	if _, err := e.place(ctx, "hold:BIG", alice, "BIG", 9999); err == nil { // INSUFFICIENT_FUNDS
		t.Fatal("overspending place succeeded")
	}
	if _, err := e.increment(ctx, "inc:L3:2", "L3", 9999); err == nil {
		t.Fatal("overspending increment succeeded")
	}
	if _, err := e.increment(ctx, "inc:NONE:1", "NONE", 10); err == nil {
		t.Fatal("increment without a hold succeeded")
	}
	if _, err := e.post(ctx, "bad", "clearing", nil, debit("customer:alice", 5), credit("treasury_usdc", 5)); err == nil {
		t.Fatal("a misfit posting succeeded")
	}
	if _, err := e.post(ctx, "unbal", "clearing", nil, debit("customer:alice", 5), credit("network_payable", 4)); err == nil {
		t.Fatal("an unbalanced posting succeeded")
	}
	if _, err := e.client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{IdempotencyKey: "x"}); err == nil {
		t.Fatal("an invalid place succeeded")
	}
	e.requireEventCounts(t, base)

	// Releasing a hold that holds nothing releases nothing: capture it away first, then release what is left.
	e.mustPlace(t, "hold:Z", alice, "Z", 100)
	e.mustCapture(t, "clr:Z:1", "Z", alice, 100, 0, false) // posts 100, releases 100, the hold stays active with 0 held
	base[evHoldPlaced], base[evTxPosted], base[evHoldReleased] = 2, 2, 1
	e.requireEventCounts(t, base)
	e.mustRelease(t, "rel:Z", "Z", 0, "")
	e.requireEventCounts(t, base)

	// No hold expires before its time, and nothing at all expired means no event.
	e.mustExpire(t, holdExpiry.AsTime().Add(-time.Hour))
	e.requireEventCounts(t, base)
	e.requireEventsMatchState(t)
}

// A repeated key returns the stored result and writes no second event, for every mutating call.
func TestOutbox_ReplayWritesNoSecondEvent(t *testing.T) {
	e := newEnv(t)
	alice := e.customer(t, "alice", 3000)
	ctx := ctxT(t)
	early := holdExpiry.AsTime().Add(earlyHoldExpiry)
	calls := []struct {
		name string
		do   func() error
	}{
		{"post", func() error {
			_, err := e.post(ctx, "dep:r", "deposit_usdc", nil, debit("deposit_usdc", 10), credit("customer:alice", 10))
			return err
		}},
		{"place", func() error { _, err := e.place(ctx, "hold:P", alice, "P", 100); return err }},
		{"increment", func() error { _, err := e.increment(ctx, "inc:P:1", "P", 10); return err }},
		{"partial release", func() error { _, err := e.release(ctx, "rel:P:1", "P", 20, ""); return err }},
		{"increment void", func() error { _, err := e.release(ctx, "void:P:1", "P", 0, "inc:P:1"); return err }},
		{"full release", func() error { _, err := e.release(ctx, "rel:P:2", "P", 0, ""); return err }},
		{"tombstone", func() error { _, err := e.release(ctx, "rev:Q", "Q", 0, ""); return err }},
		{"capture", func() error { _, err := e.capture(ctx, "clr:K:1", "K", alice, 50, 1, false); return err }},
		{"final capture", func() error { _, err := e.capture(ctx, "clr:K:2", "K", alice, 50, 1, true); return err }},
		{"force post", func() error { _, err := e.capture(ctx, "clr:F:1", "F", alice, 60, 0, true); return err }},
		{"expire", func() error { _, err := e.expire(ctx, early.Add(time.Minute)); return err }},
		{"post overdrawing", func() error {
			_, err := e.post(ctx, "clr:r", "clearing", nil, debit("customer:alice", 5000), credit("network_payable", 5000))
			return err
		}},
	}
	e.placeExpiring(t, "hold:E", alice, "E", 70, early)
	e.mustPlace(t, "hold:K", alice, "K", 200)
	for _, c := range calls {
		if err := c.do(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		before := e.outboxRows(t)
		if err := c.do(); err != nil {
			t.Fatalf("%s repeated: %v", c.name, err)
		}
		if after := e.outboxRows(t); len(after) != len(before) {
			t.Errorf("%s: a repeat wrote %d more events", c.name, len(after)-len(before))
		}
	}
	e.requireEventsMatchState(t)
}

// Sixteen callers race each call with one key: the effect, and its event, happen once.
func TestOutbox_ConcurrentDuplicatesWriteOneEvent(t *testing.T) {
	const callers = 16
	e := newEnv(t)
	alice := e.customer(t, "alice", 3000)
	ctx := ctxT(t)
	e.mustPlace(t, "hold:K", alice, "K", 500)
	e.mustPlace(t, "hold:P", alice, "P", 500)
	e.placeExpiring(t, "hold:E", alice, "E", 70, holdExpiry.AsTime().Add(earlyHoldExpiry))

	// In an order that keeps every call affordable; the clearing goes last and overdraws.
	for _, call := range []func() (string, error){
		func() (string, error) { h, err := e.place(ctx, "hold:N", alice, "N", 100); return wireOr(h, err) },
		func() (string, error) { h, err := e.increment(ctx, "inc:P:1", "P", 30); return wireOr(h, err) },
		func() (string, error) { h, err := e.release(ctx, "rel:P:1", "P", 40, ""); return wireOr(h, err) },
		func() (string, error) {
			r, err := e.capture(ctx, "clr:K:1", "K", alice, 100, 0, true)
			return wireOr(r.GetTransaction(), err)
		},
		func() (string, error) {
			r, err := e.post(ctx, "clr:c", "clearing", nil, debit("customer:alice", 9000), credit("network_payable", 9000))
			return wireOr(r.GetTransaction(), err)
		},
	} {
		idempotencytest.Concurrent(t, callers, call)
	}
	var wg sync.WaitGroup
	for range callers { // the answers differ by caller by design (one expires the hold); the events are what count
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = e.expire(ctx, holdExpiry.AsTime().Add(earlyHoldExpiry+time.Hour)) }()
	}
	wg.Wait()

	// transaction.posted: deposit, capture, clearing. hold.placed: K, P, E, N. hold.released: partial release, capture, expiry.
	e.requireEventCounts(t, map[string]int{evTxPosted: 3, evOverdrawn: 1, evHoldPlaced: 4, evHoldChanged: 1, evHoldReleased: 3})
	e.requireEventsMatchState(t)
}

func wireOr(m proto.Message, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return wire(m)
}

// A capture and an expiry race for one hold: whoever wins, the held money is released once, with the winner's reason.
func TestOutbox_CaptureRacingExpireReleasesOnceWithTheWinnersReason(t *testing.T) {
	const rounds = 30
	e := newEnv(t)
	alice := e.customer(t, "alice", 100000)
	ctx := ctxT(t)
	for round := range rounds {
		lifecycle := fmt.Sprintf("L%d", round)
		e.mustPlace(t, "hold:"+lifecycle, alice, lifecycle, 500)
		var wg sync.WaitGroup
		var resp *ledgerv1.CaptureHoldResponse
		var capErr, expErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			resp, capErr = e.capture(ctx, "clr:"+lifecycle, lifecycle, alice, 100, 0, true)
		}()
		go func() { defer wg.Done(); <-start; _, expErr = e.expire(ctx, afterExpiry) }()
		close(start)
		wg.Wait()
		if capErr != nil || expErr != nil {
			t.Fatalf("round %d: capture %v, expire %v", round, capErr, expErr)
		}
		wantReason := reasonCaptured
		if resp.MatchKind == late {
			wantReason = reasonExpired
		}
		var got []*eventsv1.HoldReleased
		for _, r := range e.releases(t) {
			if r.LifecycleId == lifecycle {
				got = append(got, r)
			}
		}
		if len(got) != 1 || got[0].ReleasedMinor != 500 || got[0].RemainingHeldMinor != 0 || got[0].Reason != wantReason {
			t.Fatalf("round %d (capture %s): releases %v, want one of 500 with reason %s", round, resp.MatchKind, got, wantReason)
		}
	}
	e.requireEventsMatchState(t)
}

func TestOutbox_LedgerAppStillCannotUpdateOrBeyondItsGrants(t *testing.T) {
	e := newEnv(t)
	e.customer(t, "alice", 100)
	ctx := ctxT(t)
	if _, err := e.db.App.Exec(ctx, "update outbox set event_type = 'x'"); err == nil {
		t.Fatal("ledger_app updated the outbox")
	}
	if _, err := e.db.App.Exec(ctx, "truncate outbox"); err == nil {
		t.Fatal("ledger_app truncated the outbox")
	}
	if _, err := e.db.App.Exec(ctx, "delete from outbox where false"); err != nil {
		t.Fatalf("ledger_app may prune the outbox, but delete failed: %v", err)
	}
}
