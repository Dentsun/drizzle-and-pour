//go:build integration

package service

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	moov "github.com/moov-io/iso8583"
	gootel "go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/cardauthtest"
	"github.com/Dentsun/drizzle-and-pour/services/card-auth/internal/db"
)

const (
	testPAN  = "9999421234567890"
	acquirer = "00012345"
	txTime   = "1204153045"
)

var (
	testKey = []byte(strings.Repeat("k", 32))
	// spans records every span of the test binary, so a test can read the root span of a message.
	spans = tracetest.NewSpanRecorder()
)

func TestMain(m *testing.M) {
	// A real tracer provider gives each message a valid span, so the events carry a traceparent.
	gootel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	os.Exit(cardauthtest.Main(m))
}

// env is one card-auth against a real Postgres, a real listener and in-process fakes of policy and the ledger. The
// handler's pool has two connections, so a handler that takes a second one inside a transaction deadlocks here.
type env struct {
	t            *testing.T
	h            *Handler
	srv          *iso8583.Server
	db           *cardauthtest.DB
	policy       *cardauthtest.FakePolicy
	ledger       *cardauthtest.FakeLedger
	policyClient policyv1.PolicyServiceClient
	ledgerClient ledgerv1.LedgerServiceClient
	opts         Options
}

// roomy deadlines keep a loaded laptop from turning a concurrency test into a timeout test; the deadline and latency
// tests set the real ones. Both give the void_pending mark a second, so Postgres write latency under load cannot
// swallow the 91.
func roomyOptions() Options {
	return Options{PANKey: testKey, Deadline: 2 * time.Second, PolicyBudget: time.Second, LedgerBudget: time.Second, MarkBudget: time.Second, VoidInterval: time.Hour, CardQueueDepth: 32}
}

func realOptions() Options {
	return Options{PANKey: testKey, Deadline: 80 * time.Millisecond, PolicyBudget: 20 * time.Millisecond, LedgerBudget: 30 * time.Millisecond, MarkBudget: time.Second, VoidInterval: time.Hour, CardQueueDepth: 32}
}

func newEnv(t *testing.T, funds int64, opts Options) *env {
	t.Helper()
	return newEnvAt(t, funds, opts, clock.System())
}

// newEnvAt is newEnv on a clock the test controls.
func newEnvAt(t *testing.T, funds int64, opts Options, clk clock.Clock) *env {
	t.Helper()
	database := cardauthtest.New(t)
	policy, policyClient := cardauthtest.StartFakePolicy(t)
	ledger, ledgerClient := cardauthtest.StartFakeLedger(t, funds)
	h, err := New(database.AppPool(2), database.AppPool(2), clk, policyClient, ledgerClient, opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := iso8583.NewServer(h.Handle, func(err error) { t.Logf("server: %v", err) })
	if err := srv.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return &env{t: t, h: h, srv: srv, db: database, policy: policy, ledger: ledger, policyClient: policyClient, ledgerClient: ledgerClient, opts: opts}
}

// warmMarkPool connects the mark pool ahead, as card-auth's main does: a mark budget is too short to dial.
func (e *env) warmMarkPool() {
	e.t.Helper()
	var warm []*pgxpool.Conn
	for range e.h.markPool.Config().MaxConns {
		c, err := e.h.markPool.Acquire(context.Background())
		if err != nil {
			e.t.Fatal(err)
		}
		warm = append(warm, c)
	}
	for _, c := range warm {
		c.Release()
	}
}

func (e *env) client() *iso8583.Client {
	e.t.Helper()
	c, err := iso8583.Dial(context.Background(), e.srv.Addr(), func(err error) { e.t.Logf("client: %v", err) })
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = c.Close() })
	return c
}

func trySend(c *iso8583.Client, m *moov.Message, timeout time.Duration) (*moov.Message, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return c.Send(ctx, m)
}

func (e *env) send(c *iso8583.Client, m *moov.Message) *moov.Message {
	e.t.Helper()
	r, err := trySend(c, m, 5*time.Second)
	if err != nil {
		e.t.Fatalf("send: %v", err)
	}
	return r
}

func code(m *moov.Message) string {
	c, _ := m.GetString(39)
	return c
}

func mti(m *moov.Message) string {
	s, _ := m.GetMTI()
	return s
}

func lc(n int) string { return fmt.Sprintf("%015d", n) }

func stanOf(n int) string { return fmt.Sprintf("%06d", n) }

// tap builds a 0100.
type tap struct {
	lifecycle string
	stan      string
	amount    int64
	de48      string
	mcc       string
	procCode  string
	currency  string
	pan       string
	drop      []int
	de15      string // the business date, MMDD; empty leaves DE15 out
}

func (p tap) msg() *moov.Message {
	or := func(v, def string) string {
		if v == "" {
			return def
		}
		return v
	}
	m := moov.NewMessage(iso8583.Spec())
	m.MTI("0100")
	fields := map[int]string{
		2: or(p.pan, testPAN), 3: or(p.procCode, "000000"), 4: fmt.Sprint(p.amount), 7: txTime, 11: or(p.stan, "000001"), 14: "2912",
		18: or(p.mcc, "5814"), 32: acquirer, 41: "TERM0001", 42: "MERCHANT0000001", 43: "CORNER COFFEE",
		49: or(p.currency, "840"), 62: p.lifecycle,
	}
	if p.de48 != "" {
		fields[48] = p.de48
	}
	if p.de15 != "" {
		fields[15] = p.de15
	}
	for _, de := range p.drop {
		delete(fields, de)
	}
	for de, v := range fields {
		if err := m.Field(de, v); err != nil {
			panic(err)
		}
	}
	return m
}

func (p tap) key() string { return "auth|" + acquirer + "|" + or6(p.stan) + "|" + txTime }

func or6(s string) string {
	if s == "" {
		return "000001"
	}
	return s
}

// reversal builds a 0400 for the lifecycle; newTotal below 0 leaves DE95 out, a full reversal.
func reversal(lifecycle, stan string, newTotal int64) *moov.Message {
	m := moov.NewMessage(iso8583.Spec())
	m.MTI("0400")
	de90, err := iso8583.OriginalData("0100", "000001", txTime, acquirer)
	if err != nil {
		panic(err)
	}
	for de, v := range map[int]string{7: txTime, 11: stan, 32: acquirer, 62: lifecycle, 90: de90, 49: "840"} {
		if err := m.Field(de, v); err != nil {
			panic(err)
		}
	}
	if newTotal >= 0 {
		if err := iso8583.SetNewTotal(m, newTotal); err != nil {
			panic(err)
		}
	}
	return m
}

func revKey(stan string) string { return "rev|" + acquirer + "|" + stan + "|" + txTime }

func (e *env) row(key string) db.AuthMessage {
	e.t.Helper()
	row, err := db.New(e.db.Owner).GetMessage(context.Background(), key)
	if err != nil {
		e.t.Fatalf("row %s: %v", key, err)
	}
	return row
}

func (e *env) rowCount() int {
	e.t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(context.Background(), "select count(*) from auth_messages").Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

type outboxRow struct {
	ID            uuid.UUID
	AggregateType string
	AggregateID   string
	EventType     string
	Payload       []byte
	Traceparent   *string
}

// outbox returns the events of one type, or all of them for "".
func (e *env) outbox(eventType string) []outboxRow {
	e.t.Helper()
	rows, err := e.db.Owner.Query(context.Background(),
		`select id, aggregate_type, aggregate_id, event_type, payload, traceparent from outbox where ($1 = '' or event_type = $1) order by id`, eventType)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.ID, &r.AggregateType, &r.AggregateID, &r.EventType, &r.Payload, &r.Traceparent); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (r outboxRow) into(t *testing.T, msg proto.Message) {
	t.Helper()
	var env eventsv1.Envelope
	if err := proto.Unmarshal(r.Payload, &env); err != nil {
		t.Fatal(err)
	}
	if err := env.GetPayload().UnmarshalTo(msg); err != nil {
		t.Fatal(err)
	}
}

// insertRow writes a message row as the table owner, for tests that need a state a handler would not leave.
func (e *env) insertRow(key, kind, lifecycle, stan, status string, amount int64, created time.Time) {
	e.t.Helper()
	_, err := e.db.Owner.Exec(context.Background(),
		`insert into auth_messages (dedupe_key, kind, lifecycle_id, stan, amount_minor, status, created_at, updated_at) values ($1,$2,$3,$4,$5,$6,$7,$7)`,
		key, kind, lifecycle, stan, amount, status, created)
	if err != nil {
		e.t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func percentile(d []time.Duration, p float64) time.Duration {
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[min(len(s)-1, int(float64(len(s))*p))]
}

// oneShot sends m on a client of its own and returns "code/DE38": identical requests in flight at once need separate
// connections, because one client keeps a single waiter per request.
func (e *env) oneShot(m func() *moov.Message) func() (string, error) {
	return func() (string, error) {
		c, err := iso8583.Dial(context.Background(), e.srv.Addr(), nil)
		if err != nil {
			return "", err
		}
		defer func() { _ = c.Close() }()
		r, err := trySend(c, m(), 10*time.Second)
		if err != nil {
			return "", err
		}
		a, _ := r.GetString(38)
		return code(r) + "/" + a, nil
	}
}
