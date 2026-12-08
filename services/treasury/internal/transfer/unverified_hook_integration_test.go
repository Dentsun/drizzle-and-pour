//go:build integration

package transfer_test

import (
	"context"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

func TestMarkUnverified_OnUnverified_CountsTheTransitionOnce(t *testing.T) {
	e := treasurytest.Start(t)
	counted := 0
	e.Acts.OnUnverified = func() { counted++ }
	e.Settle(t, key, recipient(t), 300)
	e.SignAndSubmit(t, key, 1)

	if _, err := e.DB.Owner.Exec(context.Background(), `revoke insert on outbox from treasury_app`); err != nil {
		t.Fatal(err)
	}
	if err := e.Acts.MarkUnverified(context.Background(), key); err == nil {
		t.Fatal("MarkUnverified succeeded without the outbox, want an error")
	}
	if counted != 0 {
		t.Fatalf("counted %d for a transaction that rolled back, want 0", counted)
	}

	if _, err := e.DB.Owner.Exec(context.Background(), `grant insert on outbox to treasury_app`); err != nil {
		t.Fatal(err)
	}
	markUnverified(t, e, key) // the second call is a retry after the commit
	if counted != 1 {
		t.Fatalf("counted %d after one transfer ended unverified and a retry, want 1", counted)
	}
}
