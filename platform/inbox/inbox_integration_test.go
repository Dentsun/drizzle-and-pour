//go:build integration

package inbox_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/inbox"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
)

// Keep equal to the image in deploy/compose/compose.postgres.yml.
const image = "postgres:18.7-trixie"

const schema = `
create table inbox (
  consumer     text        not null,
  event_id     uuid        not null,
  processed_at timestamptz not null default now(),
  primary key (consumer, event_id)
);
create table effects (n bigserial primary key, event_id uuid not null);`

var pool *pgxpool.Pool

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, image,
		tcpostgres.WithUsername("drizzle"), tcpostgres.WithPassword("drizzle"), tcpostgres.WithDatabase("inbox"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60*time.Second)),
	)
	if err != nil {
		fmt.Println("inbox test: start postgres:", err)
		return 1
	}
	defer func() { _ = testcontainers.TerminateContainer(ctr) }()
	host, err := ctr.Host(ctx)
	if err != nil {
		fmt.Println("inbox test:", err)
		return 1
	}
	mapped, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		fmt.Println("inbox test:", err)
		return 1
	}
	port, _ := strconv.Atoi(mapped.Port())
	pool, err = pg.NewPool(ctx, pg.Config{Host: host, Port: port, User: "drizzle", Password: "drizzle", Database: "inbox"})
	if err != nil {
		fmt.Println("inbox test:", err)
		return 1
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, schema); err != nil {
		fmt.Println("inbox test: schema:", err)
		return 1
	}
	return m.Run()
}

// deliver handles id in its own transaction the way a consumer does: commit when Handle succeeds, roll back otherwise.
func deliver(ctx context.Context, in inbox.Inbox, id uuid.UUID, fn func(tx pgx.Tx) error) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ran, err := in.Handle(ctx, tx, id, func() error { return fn(tx) })
	if err != nil {
		return false, err
	}
	return ran, tx.Commit(ctx)
}

func effect(id uuid.UUID) func(tx pgx.Tx) error {
	return func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), `insert into effects (event_id) values ($1)`, id)
		return err
	}
}

func effects(t *testing.T, id uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `select count(*) from effects where event_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestInbox_RedeliveryRunsOnce(t *testing.T) {
	id := uuid.Must(uuid.NewV7())
	in := inbox.New("test")
	var ran []bool
	idempotencytest.Duplicate(t, func() (string, error) {
		r, err := deliver(context.Background(), in, id, effect(id))
		ran = append(ran, r)
		return "ok", err
	})
	if !ran[0] || ran[1] {
		t.Fatalf("ran = %v, want the first delivery only", ran)
	}
	if n := effects(t, id); n != 1 {
		t.Fatalf("%d effects, want 1", n)
	}
}

func TestInbox_ConcurrentRedeliveryRunsOnce(t *testing.T) {
	id := uuid.Must(uuid.NewV7())
	in := inbox.New("test")
	idempotencytest.Concurrent(t, 8, func() (string, error) {
		_, err := deliver(context.Background(), in, id, effect(id))
		return "ok", err
	})
	if n := effects(t, id); n != 1 {
		t.Fatalf("%d effects, want 1", n)
	}
}

func TestInbox_FailedEffectLeavesNoRecordSoRedeliveryRuns(t *testing.T) {
	id := uuid.Must(uuid.NewV7())
	in := inbox.New("test")
	boom := errors.New("boom")
	if _, err := deliver(context.Background(), in, id, func(pgx.Tx) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	ran, err := deliver(context.Background(), in, id, effect(id))
	if err != nil || !ran {
		t.Fatalf("redelivery: ran=%v err=%v, want it to run", ran, err)
	}
	if n := effects(t, id); n != 1 {
		t.Fatalf("%d effects, want 1", n)
	}
}

func TestInbox_ConsumersAreIndependent(t *testing.T) {
	id := uuid.Must(uuid.NewV7())
	for _, name := range []string{"a", "b"} {
		if ran, err := deliver(context.Background(), inbox.New(name), id, effect(id)); err != nil || !ran {
			t.Fatalf("consumer %s: ran=%v err=%v, want it to run", name, ran, err)
		}
	}
	if n := effects(t, id); n != 2 {
		t.Fatalf("%d effects, want one for each consumer", n)
	}
}

func TestInbox_NilEventIDRefused(t *testing.T) {
	if _, err := deliver(context.Background(), inbox.New("test"), uuid.Nil, effect(uuid.Nil)); err == nil {
		t.Fatal("a nil event id was accepted")
	}
}
