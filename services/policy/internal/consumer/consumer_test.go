package consumer

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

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
