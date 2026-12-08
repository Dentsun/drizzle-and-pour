//go:build integration

package migrations_test

import (
	"slices"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/ledgertest"
)

// The daily prune deletes from the outbox and inbox; nothing else of this service's may lose a row (ADR 0114).
func TestPrune_RoleDeletesOnlyItsOwnTables(t *testing.T) {
	if got, want := ledgertest.New(t).AppDeletes(), []string{"outbox"}; !slices.Equal(got, want) {
		t.Fatalf("the app role may delete from %v, want only %v", got, want)
	}
}
