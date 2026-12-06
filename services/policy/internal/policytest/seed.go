package policytest

import (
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
func (d *DB) Used(spender uuid.UUID) int64 {
	d.t.Helper()
	var n int64
	if err := d.Owner.QueryRow(context.Background(),
		`select coalesce(sum(used_minor), 0) from limit_usage where spender_id = $1 and usage_date = $2`, spender, Day).Scan(&n); err != nil {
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
