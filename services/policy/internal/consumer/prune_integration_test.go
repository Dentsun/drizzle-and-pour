//go:build integration

package consumer_test

import (
	"slices"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/policytest"
)

// The daily prune deletes from the outbox and inbox; nothing else of this service's may lose a row (ADR 0114).
func TestPrune_RoleDeletesOnlyItsOwnTables(t *testing.T) {
	if got, want := policytest.New(t).AppDeletes(), []string{"inbox"}; !slices.Equal(got, want) {
		t.Fatalf("the app role may delete from %v, want only %v", got, want)
	}
}
