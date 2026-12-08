//go:build integration

package service_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

// The daily prune deletes from the outbox and inbox; nothing else of this service's may lose a row (ADR 0114). The
// prune itself runs as the app role on the migrated schema, as the service runs it.
func TestPrune_RoleDeletesOnlyItsOwnTables(t *testing.T) {
	db := treasurytest.New(t)
	if got, want := db.AppDeletes(), []string{"outbox"}; !slices.Equal(got, want) {
		t.Fatalf("the app role may delete from %v, want only %v", got, want)
	}
	app := db.AppPool(1)
	if _, err := outbox.Prune(context.Background(), app, time.Now(), 100); err != nil {
		t.Fatalf("outbox prune as the app role: %v", err)
	}
}
