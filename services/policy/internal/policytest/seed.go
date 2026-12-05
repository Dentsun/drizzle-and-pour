package policytest

import (
	"cmp"
	"context"
	"time"

	"github.com/google/uuid"
)

// Day is the UTC day the seeded reservations are counted in.
var Day = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

// SeedSpender inserts a card spender as the table owner and returns its ID.
func (d *DB) SeedSpender() uuid.UUID {
	d.t.Helper()
	var id uuid.UUID
	err := d.Owner.QueryRow(context.Background(), `
		insert into spenders (kind, source_id, account_id, ledger_account_id, status, per_txn_limit_minor, daily_limit_minor)
		values ('card', uuidv7(), uuidv7(), uuidv7(), 'active', 50000, 200000) returning id`).Scan(&id)
	if err != nil {
		d.t.Fatal(err)
	}
	return id
}

// Reserve does what an authorization does to the daily limit: it counts amount on Day and records the reservation.
func (d *DB) Reserve(spender uuid.UUID, lifecycle, stan string, amount int64) {
	d.t.Helper()
	ctx := context.Background()
	if _, err := d.Owner.Exec(ctx, `
		insert into limit_usage (spender_id, usage_date, used_minor) values ($1, $2, $3)
		on conflict (spender_id, usage_date) do update set used_minor = limit_usage.used_minor + excluded.used_minor`,
		spender, Day, amount); err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `
		insert into reservations (spender_id, lifecycle_id, stan, amount_minor, open_minor, usage_date)
		values ($1, $2, $3, $4, $4, $5)`, spender, lifecycle, stan, amount, Day); err != nil {
		d.t.Fatal(err)
	}
}

// Used is the spender's counter for Day.
func (d *DB) Used(spender uuid.UUID) int64 { return d.UsedOn(spender, Day) }

// UsedOn is the spender's counter for one UTC day.
func (d *DB) UsedOn(spender uuid.UUID, day time.Time) int64 {
	d.t.Helper()
	var n int64
	if err := d.Owner.QueryRow(context.Background(),
		`select coalesce(sum(used_minor), 0) from limit_usage where spender_id = $1 and usage_date = $2`, spender, day).Scan(&n); err != nil {
		d.t.Fatal(err)
	}
	return n
}

// Reservation reads one reservation's status and open amount.
func (d *DB) Reservation(lifecycle, stan string) (status string, open int64) {
	d.t.Helper()
	if err := d.Owner.QueryRow(context.Background(),
		`select status, open_minor from reservations where lifecycle_id = $1 and stan = $2`, lifecycle, stan).Scan(&status, &open); err != nil {
		d.t.Fatal(err)
	}
	return status, open
}

// SpenderOpts describes a spender to seed. A zero field means an active card expiring in 2912 with a 500.00 per-transaction
// and 2,000.00 daily limit.
type SpenderOpts struct {
	Kind             string
	Status           string
	Expiry           string
	PerTxn, Daily    int64
	BlockedMccs      []string
	AllowedMerchants []string
	ExpiresAt        *time.Time
}

// Spender is a seeded row's identity: the card hash Authorize looks it up by and the accounts it answers with.
type Spender struct {
	ID, AccountID, LedgerAccountID uuid.UUID
	PanHMAC                        []byte
}

// SeedSpenderWith inserts a spender as the table owner. Every spender gets its own random card hash.
func (d *DB) SeedSpenderWith(o SpenderOpts) Spender {
	d.t.Helper()
	o.Kind = cmp.Or(o.Kind, "card")
	o.Status = cmp.Or(o.Status, "active")
	o.Expiry = cmp.Or(o.Expiry, "2912")
	o.PerTxn = cmp.Or(o.PerTxn, 50000)
	o.Daily = cmp.Or(o.Daily, 200000)
	if o.BlockedMccs == nil {
		o.BlockedMccs = []string{}
	}
	if o.AllowedMerchants == nil {
		o.AllowedMerchants = []string{}
	}
	a, b := uuid.New(), uuid.New()
	s := Spender{PanHMAC: append(a[:], b[:]...)}
	err := d.Owner.QueryRow(context.Background(), `
		insert into spenders (kind, source_id, account_id, ledger_account_id, pan_hmac, expiry, status, per_txn_limit_minor,
		                      daily_limit_minor, blocked_mccs, allowed_merchants, expires_at)
		values ($1, uuidv7(), uuidv7(), uuidv7(), $2, $3, $4, $5, $6, $7, $8, $9) returning id, account_id, ledger_account_id`,
		o.Kind, s.PanHMAC, o.Expiry, o.Status, o.PerTxn, o.Daily, o.BlockedMccs, o.AllowedMerchants, o.ExpiresAt).
		Scan(&s.ID, &s.AccountID, &s.LedgerAccountID)
	if err != nil {
		d.t.Fatal(err)
	}
	return s
}

// SetStatus changes a spender's status, as a card.updated event would.
func (d *DB) SetStatus(spender uuid.UUID, status string) {
	d.t.Helper()
	if _, err := d.Owner.Exec(context.Background(), `update spenders set status = $2 where id = $1`, spender, status); err != nil {
		d.t.Fatal(err)
	}
}

// AgeReservation makes a reservation look age older, as one that stayed open would.
func (d *DB) AgeReservation(lifecycle, stan string, age time.Duration) {
	d.t.Helper()
	if _, err := d.Owner.Exec(context.Background(),
		`update reservations set created_at = created_at - make_interval(secs => $3) where lifecycle_id = $1 and stan = $2`,
		lifecycle, stan, age.Seconds()); err != nil {
		d.t.Fatal(err)
	}
}

// Count runs a query that returns one count, as the table owner.
func (d *DB) Count(query string, args ...any) int {
	d.t.Helper()
	var n int
	if err := d.Owner.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		d.t.Fatal(err)
	}
	return n
}
