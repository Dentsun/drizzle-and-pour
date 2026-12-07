//go:build integration

package activity_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/accountstest"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/activity"
	"github.com/Dentsun/drizzle-and-pour/services/accounts-api/internal/db"
)

func TestMain(m *testing.M) { os.Exit(accountstest.Main(m)) }

type env struct {
	t        *testing.T
	d        *accountstest.DB
	c        *activity.Consumer
	account  uuid.UUID
	sub      uuid.UUID
	ledgerID uuid.UUID // the sub-account's ledger account
}

// newEnv migrates a database and seeds a customer, an account and a sub-account with a ledger account.
func newEnv(t *testing.T) *env {
	t.Helper()
	d := accountstest.New(t)
	e := &env{t: t, d: d, c: activity.New(d.AppPool(10)), ledgerID: uuid.New()}
	var customer uuid.UUID
	e.must(d.Owner.QueryRow(t.Context(), "insert into customers (email, password_hash) values ('a@example.com', 'x') returning id").Scan(&customer))
	e.must(d.Owner.QueryRow(t.Context(), "insert into accounts (customer_id, ledger_account_id) values ($1, $2) returning id", customer, uuid.New()).Scan(&e.account))
	e.must(d.Owner.QueryRow(t.Context(),
		`insert into subaccounts (account_id, name, reference, ledger_account_id, status, per_txn_limit_minor, daily_limit_minor, create_fingerprint)
		 values ($1, 'Shopper', 'r', $2, 'active', 100, 100, '\x00') returning id`, e.account, e.ledgerID).Scan(&e.sub))
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func at(day string, hour, minute int) time.Time {
	d, err := time.Parse("2006-01-02", day)
	if err != nil {
		panic(err)
	}
	return d.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
}

func record(t *testing.T, eventType string, occurred time.Time, payload proto.Message) kafka.Record {
	t.Helper()
	return recordWithID(t, uuid.Must(uuid.NewV7()).String(), eventType, occurred, payload)
}

func recordWithID(t *testing.T, eventID, eventType string, occurred time.Time, payload proto.Message) kafka.Record {
	t.Helper()
	body, err := anypb.New(payload)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := proto.Marshal(&eventsv1.Envelope{EventId: eventID, Type: eventType, OccurredAt: timestamppb.New(occurred), Payload: body})
	if err != nil {
		t.Fatal(err)
	}
	return kafka.Record{Topic: "drizzle.auth.v1", Value: raw}
}

func (e *env) authorized(lifecycle, merchant string, occurred time.Time) kafka.Record {
	return record(e.t, "card.authorized", occurred, &eventsv1.CardAuthorized{
		LifecycleId: lifecycle, AccountId: e.account.String(), LedgerAccountId: e.ledgerID.String(), MerchantName: merchant, ResponseCode: "00",
	})
}

func (e *env) handle(r kafka.Record) {
	e.t.Helper()
	if err := e.c.Handle(context.Background(), r); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) count(table string) int {
	e.t.Helper()
	var n int
	e.must(e.d.Owner.QueryRow(e.t.Context(), "select count(*) from "+table).Scan(&n))
	return n
}

type dayRow struct {
	day          string
	transactions int
	lastUsed     time.Time
}

func (e *env) days() []dayRow {
	e.t.Helper()
	rows, err := e.d.Owner.Query(e.t.Context(), "select day::text, transactions, last_used_at from subaccount_activity where subaccount_id = $1 order by day", e.sub)
	e.must(err)
	defer rows.Close()
	var out []dayRow
	for rows.Next() {
		var r dayRow
		e.must(rows.Scan(&r.day, &r.transactions, &r.lastUsed))
		out = append(out, r)
	}
	return out
}

func TestActivityConsumer_Redelivered_OneCount(t *testing.T) {
	e := newEnv(t)
	r := e.authorized("000000000000001", "CORNER COFFEE SF", at("2026-12-05", 9, 30))
	e.handle(r)
	e.handle(r)
	if got := e.days(); len(got) != 1 || got[0].transactions != 1 || !got[0].lastUsed.Equal(at("2026-12-05", 9, 30)) {
		t.Fatalf("days = %+v, want one day with 1 transaction", got)
	}
	var name string
	e.must(e.d.Owner.QueryRow(t.Context(), "select merchant_name from transaction_labels where lifecycle_id = '000000000000001'").Scan(&name))
	if name != "CORNER COFFEE SF" || e.count("transaction_labels") != 1 || e.count("inbox") != 1 {
		t.Fatalf("label %q, %d labels, %d inbox rows; want one each", name, e.count("transaction_labels"), e.count("inbox"))
	}
}

func TestActivityConsumer_Concurrent_OneCount(t *testing.T) {
	e := newEnv(t)
	r := e.authorized("000000000000002", "CORNER COFFEE SF", at("2026-12-05", 9, 30))
	idempotencytest.Concurrent(t, 8, func() (string, error) { return "", e.c.Handle(context.Background(), r) })
	if got := e.days(); len(got) != 1 || got[0].transactions != 1 || e.count("inbox") != 1 || e.count("transaction_labels") != 1 {
		t.Fatalf("days = %+v, %d inbox rows, %d labels; want 1 transaction and one row each", got, e.count("inbox"), e.count("transaction_labels"))
	}
}

func TestActivityConsumer_IncrementalAuth_CountsOnce(t *testing.T) {
	e := newEnv(t)
	base := e.authorized("000000000000003", "CORNER COFFEE SF", at("2026-12-05", 10, 0))
	increment := e.authorized("000000000000003", "CORNER COFFEE SF", at("2026-12-05", 10, 5))
	e.handle(increment) // the later event is delivered first: last-used still ends on the later time
	e.handle(base)
	if got := e.days(); len(got) != 1 || got[0].transactions != 1 || !got[0].lastUsed.Equal(at("2026-12-05", 10, 5)) {
		t.Fatalf("days = %+v, want 1 transaction last used 10:05", got)
	}
	if e.count("inbox") != 2 || e.count("transaction_labels") != 1 {
		t.Fatalf("%d inbox rows, %d labels; want 2 and 1", e.count("inbox"), e.count("transaction_labels"))
	}
}

func TestActivityConsumer_IncrementOnALaterDay_MovesLastUsedWithoutACount(t *testing.T) {
	e := newEnv(t)
	e.handle(e.authorized("000000000000004", "HOTEL", at("2026-12-04", 23, 58)))
	e.handle(e.authorized("000000000000004", "HOTEL", at("2026-12-05", 0, 2)))
	got := e.days()
	if len(got) != 2 || got[0].transactions != 1 || got[1].transactions != 0 || !got[1].lastUsed.Equal(at("2026-12-05", 0, 2)) {
		t.Fatalf("days = %+v, want 1 transaction on 12-04 and an empty 12-05 row that moves last-used", got)
	}
}

func TestActivityConsumer_SevenDayWindow(t *testing.T) {
	e := newEnv(t)
	for i := range 8 { // 11-28 to 12-05, one transaction a day
		day := at("2026-11-28", 0, 0).AddDate(0, 0, i).Format("2006-01-02")
		e.handle(e.authorized(fmt.Sprintf("%015d", 100+i), "SHOP", at(day, 12, 0)))
	}
	q := db.New(e.d.AppPool(2))
	rs, err := q.GetSubaccountReadSide(t.Context(), db.GetSubaccountReadSideParams{ID: e.sub, Since: pgtype.Date{Time: at("2026-11-29", 0, 0), Valid: true}})
	e.must(err)
	if rs.Transactions7d != 7 || rs.LastUsedAt == nil || !rs.LastUsedAt.Equal(at("2026-12-05", 12, 0)) {
		t.Fatalf("read side = %+v, want 7 transactions (11-28 is outside the window) last used 12-05 12:00", rs)
	}
	list, err := q.ListSubaccountsForAccount(t.Context(), db.ListSubaccountsForAccountParams{AccountID: e.account, Since: pgtype.Date{Time: at("2026-12-03", 0, 0), Valid: true}, Max: 10})
	e.must(err)
	if len(list) != 1 || list[0].Transactions7d != 3 {
		t.Fatalf("list = %+v, want one sub-account with 3 transactions since 12-03", list)
	}
}

func TestActivityConsumer_MainAccountCard_LabelOnly(t *testing.T) {
	e := newEnv(t)
	e.handle(record(t, "card.authorized", at("2026-12-05", 9, 0), &eventsv1.CardAuthorized{
		LifecycleId: "000000000000005", AccountId: e.account.String(), LedgerAccountId: uuid.NewString(), MerchantName: "BOOKS INC",
	}))
	if e.count("subaccount_activity") != 0 {
		t.Errorf("%d activity rows, want none for a main-account card", e.count("subaccount_activity"))
	}
	var sub *uuid.UUID
	var name string
	e.must(e.d.Owner.QueryRow(t.Context(), "select merchant_name, subaccount_id from transaction_labels where lifecycle_id = '000000000000005'").Scan(&name, &sub))
	if name != "BOOKS INC" || sub != nil {
		t.Errorf("label %q for sub-account %v, want BOOKS INC and null", name, sub)
	}
}

func TestActivityConsumer_NoMerchantName_StoresEmptyLabelAndStillCounts(t *testing.T) {
	e := newEnv(t)
	e.handle(e.authorized("000000000000006", "", at("2026-12-05", 9, 0)))
	var name string
	e.must(e.d.Owner.QueryRow(t.Context(), "select merchant_name from transaction_labels").Scan(&name))
	if got := e.days(); name != "" || len(got) != 1 || got[0].transactions != 1 {
		t.Fatalf("label %q, days %+v; want an empty label and 1 transaction", name, got)
	}
}

func TestActivityConsumer_SkipsDeclinedAndReversed(t *testing.T) {
	e := newEnv(t)
	e.handle(record(t, "card.declined", at("2026-12-05", 9, 0), &eventsv1.CardDeclined{LifecycleId: "000000000000007", AccountId: e.account.String(), LedgerAccountId: e.ledgerID.String()}))
	e.handle(record(t, "card.reversed", at("2026-12-05", 9, 1), &eventsv1.CardReversed{LifecycleId: "000000000000007", AccountId: e.account.String(), LedgerAccountId: e.ledgerID.String()}))
	for _, table := range []string{"subaccount_activity", "transaction_labels", "inbox"} {
		if n := e.count(table); n != 0 {
			t.Errorf("%d rows in %s, want none: declines and reversals are skipped before the inbox", n, table)
		}
	}
}

func TestActivityConsumer_BadEnvelope_Permanent(t *testing.T) {
	e := newEnv(t)
	good := &eventsv1.CardAuthorized{LifecycleId: "000000000000008", LedgerAccountId: e.ledgerID.String()}
	occurred := at("2026-12-05", 9, 0)
	for name, r := range map[string]kafka.Record{
		"undecodable value":    {Topic: "drizzle.auth.v1", Value: []byte{0xff, 0xff, 0xff}},
		"bad event id":         recordWithID(t, "not-a-uuid", "card.authorized", occurred, good),
		"bad ledger account":   record(t, "card.authorized", occurred, &eventsv1.CardAuthorized{LifecycleId: "000000000000009", LedgerAccountId: "nope"}),
		"empty ledger account": record(t, "card.authorized", occurred, &eventsv1.CardAuthorized{LifecycleId: "000000000000010"}),
		"merchant name too long for the table": record(t, "card.authorized", occurred, &eventsv1.CardAuthorized{
			LifecycleId: "000000000000011", LedgerAccountId: e.ledgerID.String(), MerchantName: strings.Repeat("x", 101),
		}),
	} {
		if err := e.c.Handle(context.Background(), r); !kafka.IsPermanent(err) {
			t.Errorf("%s: err = %v, want a permanent error", name, err)
		}
	}
	if n := e.count("transaction_labels") + e.count("subaccount_activity") + e.count("inbox"); n != 0 {
		t.Errorf("%d rows written by refused events, want none", n)
	}
}
