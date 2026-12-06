//go:build e2e

package e2e

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
)

// Funding twice with one key, one after the other and then 20 at once, credits the account once (INV-5).
func TestFund_SameKey_CreditsOnce(t *testing.T) {
	cust := stack.NewCustomer(t)
	key := "e2e:" + uuid.NewString()
	credit := func() (string, error) {
		tx, err := stack.Funder.Credit(context.Background(), key, cust.LedgerKey, 10000, "e2e funding", "e2e harness")
		return tx.GetId(), err
	}
	idempotencytest.Duplicate(t, credit)
	idempotencytest.Concurrent(t, 20, credit)
	wantBalance(t, cust, 10000, 0)
}
