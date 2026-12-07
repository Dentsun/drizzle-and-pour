package consumer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/reservations"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		permanent bool
	}{
		{"constraint violation", &pgconn.PgError{Code: "23514"}, true},
		{"wrapped unique violation", fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505"}), true},
		{"unknown reason", fmt.Errorf("hold.released: %w", reservations.ErrUnknownReason), true},
		{"counter drift", fmt.Errorf("settle: %w", reservations.ErrCounterDrift), true},
		{"already permanent", kafka.Permanent(errors.New("bad id")), true},
		{"connection refused", &pgconn.PgError{Code: "08006"}, false},
		{"serialization failure", &pgconn.PgError{Code: "40001"}, false},
		{"plain error", errors.New("pool exhausted"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := kafka.IsPermanent(classify(tc.err)); got != tc.permanent {
				t.Fatalf("permanent = %v, want %v", got, tc.permanent)
			}
		})
	}
	if classify(nil) != nil {
		t.Fatal("classify(nil) must be nil")
	}
}

// accounts-api publishes subaccount.updated(closed) with no ledger account for a sub-account that never activated; policy has
// no row to close. The nil queries prove neither path reaches the database.
func TestUpsertSubaccount_EmptyLedgerAccount(t *testing.T) {
	sub := func(status string) *eventsv1.SubaccountState {
		return &eventsv1.SubaccountState{SubaccountId: uuid.NewString(), AccountId: uuid.NewString(), Status: status}
	}
	if err := upsertSubaccount(context.Background(), nil, sub("closed")); err != nil {
		t.Fatalf("closed sub-account that never activated: %v, want nil", err)
	}
	if err := upsertSubaccount(context.Background(), nil, sub("active")); !kafka.IsPermanent(err) {
		t.Fatalf("active sub-account without a ledger account: %v, want permanent", err)
	}
}
