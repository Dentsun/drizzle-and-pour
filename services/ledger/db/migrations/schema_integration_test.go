//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/ledgertest"
)

func TestMain(m *testing.M) { os.Exit(ledgertest.Main(m)) }

const (
	checkViolation         = "23514"
	uniqueViolation        = "23505"
	insufficientPrivilege  = "42501"
	seededSystemAccountNum = 8
)

func pgCode(t *testing.T, err error) string {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("want a Postgres error, got %v", err)
	}
	return pgErr.Code
}

func insertTransaction(ctx context.Context, t *testing.T, tx pgx.Tx, key string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := tx.QueryRow(ctx,
		`insert into transactions (idempotency_key, type, business_date, reference) values ($1, 'capital', '2026-12-04', '{}') returning id`,
		key).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func insertEntry(ctx context.Context, t *testing.T, tx pgx.Tx, txID uuid.UUID, code, direction string, amount int64) {
	t.Helper()
	_, err := tx.Exec(ctx,
		`insert into entries (transaction_id, account_id, direction, amount_minor) select $1, id, $3, $4 from accounts where code = $2`,
		txID, code, direction, amount)
	if err != nil {
		t.Fatal(err)
	}
}

func countTransactions(ctx context.Context, t *testing.T, d *ledgertest.DB) int {
	t.Helper()
	var n int
	if err := d.Owner.QueryRow(ctx, `select count(*) from transactions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// All three tests below connect as ledger_app and use raw SQL, so the service code cannot be what refuses.

func TestDB_UnbalancedInsertRejectedAtCommit(t *testing.T) {
	ctx := context.Background()
	d := ledgertest.New(t)

	tx, err := d.App.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := insertTransaction(ctx, t, tx, "unbalanced")
	insertEntry(ctx, t, tx, id, "treasury_usdc", "D", 100)
	insertEntry(ctx, t, tx, id, "equity_capital", "C", 99)
	err = tx.Commit(ctx)
	if err == nil || !strings.Contains(err.Error(), "is unbalanced") || pgCode(t, err) != checkViolation {
		t.Fatalf("commit of D 100 / C 99: want an 'unbalanced' check violation, got %v", err)
	}
	if n := countTransactions(ctx, t, d); n != 0 {
		t.Fatalf("%d transactions persisted after the refused commit", n)
	}

	tx, err = d.App.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id = insertTransaction(ctx, t, tx, "balanced")
	insertEntry(ctx, t, tx, id, "treasury_usdc", "D", 100)
	insertEntry(ctx, t, tx, id, "equity_capital", "C", 100)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("a balanced transaction must commit: %v", err)
	}
}

func TestDB_ZeroEntryTransactionRejected(t *testing.T) {
	ctx := context.Background()
	d := ledgertest.New(t)

	tx, err := d.App.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	insertTransaction(ctx, t, tx, "empty")
	err = tx.Commit(ctx)
	if err == nil || !strings.Contains(err.Error(), "is unbalanced") || pgCode(t, err) != checkViolation {
		t.Fatalf("commit of a transaction with no entries: want an 'unbalanced' check violation, got %v", err)
	}
}

func TestDB_SingleEntryTransactionRejected(t *testing.T) {
	ctx := context.Background()
	d := ledgertest.New(t)

	tx, err := d.App.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := insertTransaction(ctx, t, tx, "single")
	insertEntry(ctx, t, tx, id, "treasury_usdc", "D", 100)
	err = tx.Commit(ctx)
	if err == nil || !strings.Contains(err.Error(), "is unbalanced") || pgCode(t, err) != checkViolation {
		t.Fatalf("commit of a single entry: want an 'unbalanced' check violation, got %v", err)
	}
}

func TestAppendOnly_UpdateDeleteRefused(t *testing.T) {
	ctx := context.Background()
	d := ledgertest.New(t)

	refused := []string{
		`update entries set amount_minor = 1`,
		`delete from entries`,
		`truncate entries`,
		`update transactions set type = 'x'`,
		`delete from transactions`,
		`update hold_events set amount_minor = 1`,
		`delete from hold_events`,
		`update accounts set kind = 'asset'`,
		`delete from accounts`,
	}
	for _, stmt := range refused {
		_, err := d.App.Exec(ctx, stmt)
		if err == nil || pgCode(t, err) != insufficientPrivilege {
			t.Errorf("%q as ledger_app: want permission denied, got %v", stmt, err)
		}
	}

	// The role is not locked out of everything: balances stay writable.
	if _, err := d.App.Exec(ctx, `update balances set version = version + 1`); err != nil {
		t.Fatalf("ledger_app must be able to update balances: %v", err)
	}
}

func TestDB_SecondVoidOfAnIncrementRejected(t *testing.T) {
	ctx := context.Background()
	d := ledgertest.New(t)

	var holdID uuid.UUID
	err := d.Owner.QueryRow(ctx, `
		insert into holds (account_id, lifecycle_id, authorized_minor, held_minor, status, expires_at)
		select id, 'L1', 100, 100, 'active', now() from accounts where code = 'suspense' returning id`).Scan(&holdID)
	if err != nil {
		t.Fatal(err)
	}
	insert := func(key, kind string, voidsKey *string) error {
		_, err := d.Owner.Exec(ctx,
			`insert into hold_events (hold_id, idempotency_key, kind, amount_minor, voids_key) values ($1, $2, $3, 0, $4)`,
			holdID, key, kind, voidsKey)
		return err
	}
	inc := "inc:L1:1"

	if err := insert("void:A", "reverse", &inc); err != nil {
		t.Fatal(err)
	}
	if err := insert("void:B", "reverse", &inc); err == nil || pgCode(t, err) != uniqueViolation {
		t.Fatalf("a second void of the same increment: want a unique violation, got %v", err)
	}
	if err := insert("inc:L1:2", "increment", &inc); err == nil || pgCode(t, err) != checkViolation {
		t.Fatalf("voids_key on an increment row: want a check violation, got %v", err)
	}
	for _, key := range []string{"void:C", "void:D"} {
		if err := insert(key, "reverse", nil); err != nil {
			t.Fatalf("a reverse row with no voids_key must be allowed: %v", err)
		}
	}
}

func seededChart(ctx context.Context, t *testing.T, d *ledgertest.DB) map[string]string {
	t.Helper()
	rows, err := d.Owner.Query(ctx, `
		select a.code, a.kind from accounts a join balances b on b.account_id = a.id
		 where b.posted_minor = 0 and b.held_minor = 0 and b.version = 0`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var code, kind string
		if err := rows.Scan(&code, &kind); err != nil {
			t.Fatal(err)
		}
		got[code] = kind
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestMigrations_UpDownUp(t *testing.T) {
	ctx := context.Background()
	want := map[string]string{
		"treasury_usdc": "asset", "deposit_usdc": "asset", "bank_cash": "asset", "ramp_in_transit": "asset",
		"network_payable": "liability", "suspense": "liability",
		"interchange_revenue": "revenue", "equity_capital": "equity",
	}
	assertSeeded := func(d *ledgertest.DB) {
		t.Helper()
		got := seededChart(ctx, t, d)
		if len(got) != seededSystemAccountNum {
			t.Fatalf("got %d seeded accounts with a zero balance row, want %d: %v", len(got), seededSystemAccountNum, got)
		}
		for code, kind := range want {
			if got[code] != kind {
				t.Errorf("account %s: kind %q, want %q", code, got[code], kind)
			}
		}
		var id uuid.UUID
		if err := d.Owner.QueryRow(ctx, `select id from accounts where code = 'treasury_usdc'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if id != uuid.MustParse("00000000-0000-7000-8000-000000000001") {
			t.Errorf("treasury_usdc id is %s; system IDs are fixed", id)
		}
	}

	d := ledgertest.NewEmpty(t)
	d.Up()
	assertSeeded(d)

	d.Down()
	var leftover []string
	rows, err := d.Owner.Query(ctx, `
		select relname from pg_class c join pg_namespace n on n.oid = c.relnamespace
		 where n.nspname = 'public' and c.relkind in ('r', 'v', 'S') and relname <> 'goose_db_version' and relname <> 'goose_db_version_id_seq'
		union all
		select proname from pg_proc p join pg_namespace n on n.oid = p.pronamespace where n.nspname = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		leftover = append(leftover, name)
	}
	rows.Close()
	if len(leftover) > 0 {
		t.Fatalf("down left objects behind: %v", leftover)
	}

	d.Up()
	assertSeeded(d)
}

func TestMigration_FailsClearlyWithoutRole(t *testing.T) {
	ctx := context.Background()
	d := ledgertest.NewEmpty(t)

	// Tests in this package run one after another, so the role is back before the next test starts.
	if _, err := d.Owner.Exec(ctx, `alter role ledger_app rename to ledger_app_away`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Owner.Exec(context.Background(), `alter role ledger_app_away rename to ledger_app`)
	})

	err := d.TryUp()
	if err == nil || !strings.Contains(err.Error(), "role ledger_app does not exist") {
		t.Fatalf("want a clear missing-role error, got %v", err)
	}
}

// The entries trigger, not the transactions one, is what fires when an entry is added to an old transaction.
func TestDB_LateUnbalancingEntryRejected(t *testing.T) {
	ctx := context.Background()
	d := ledgertest.New(t)

	tx, err := d.App.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := insertTransaction(ctx, t, tx, "old")
	insertEntry(ctx, t, tx, id, "treasury_usdc", "D", 100)
	insertEntry(ctx, t, tx, id, "equity_capital", "C", 100)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	tx, err = d.App.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	insertEntry(ctx, t, tx, id, "bank_cash", "D", 5)
	err = tx.Commit(ctx)
	if err == nil || !strings.Contains(err.Error(), "is unbalanced") {
		t.Fatalf("an entry that unbalances a committed transaction must be refused at commit, got %v", err)
	}
}

// A session can create a temp table named entries; an unqualified `from entries` inside the trigger
// function would read it instead of public.entries and see a fake balanced pair.
func TestDB_TempTableCannotShadowEntries(t *testing.T) {
	ctx := context.Background()
	d := ledgertest.New(t)

	tx, err := d.App.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `create temp table entries (transaction_id uuid, direction char(1), amount_minor bigint) on commit drop`); err != nil {
		t.Fatal(err)
	}
	var id uuid.UUID
	err = tx.QueryRow(ctx,
		`insert into public.transactions (idempotency_key, type, business_date, reference) values ('shadow', 'capital', '2026-12-04', '{}') returning id`).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	// The unqualified name now means the temp table: a fake balanced pair.
	if _, err := tx.Exec(ctx, `insert into entries values ($1, 'D', 1), ($1, 'C', 1)`, id); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx,
		`insert into public.entries (transaction_id, account_id, direction, amount_minor) select $1, id, 'D', 1000000 from public.accounts where code = 'treasury_usdc'`, id)
	if err != nil {
		t.Fatal(err)
	}
	err = tx.Commit(ctx)
	if err == nil || !strings.Contains(err.Error(), "is unbalanced") {
		t.Fatalf("commit with a shadowed entries table: want an 'unbalanced' refusal, got %v", err)
	}
	if n := countTransactions(ctx, t, d); n != 0 {
		t.Fatalf("%d transactions persisted", n)
	}
}
