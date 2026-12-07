//go:build integration

package transfer_test

import (
	"context"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

// A ramp attempt is signed by the node as the provider (Anvil account 5), never by the signer, and is stored before it
// is sent; a settlement still goes to the signer.
func TestRamp_TransferSign_UsesUnlockedSigner_NotSigner(t *testing.T) {
	e := treasurytest.Start(t)
	e.Acts.Unlocked = e.Chain
	provider := e.Anvil.Accounts[5]
	const rampKey, cents = "ramp:liq:2026-12-04", 700
	e.Anvil.SetBalanceOf(provider, usdc.BaseFromCents(cents))
	in, err := transfer.RampIntent(rampKey, provider, e.Anvil.Token, e.Treasury, usdc.BaseFromCents(cents), e.Clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transfer.Plan(context.Background(), e.Pool, e.Chain, in); err != nil {
		t.Fatal(err)
	}
	before := e.Anvil.BalanceOf(e.Treasury)

	at, err := e.Acts.Sign(context.Background(), rampKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	if n := e.Signer.Signings(); n != 0 {
		t.Fatalf("the signer made %d signatures for a ramp, want 0", n)
	}
	if stored := e.Attempts(t, rampKey); len(stored) != 1 || stored[0].RawTx == nil || *stored[0].TxHash != at.TxHash {
		t.Fatalf("stored attempts %+v, want attempt 1 with its bytes before any send", stored)
	}
	if err := e.Acts.Submit(context.Background(), rampKey, 1); err != nil {
		t.Fatal(err)
	}
	e.Anvil.Mine(10)
	o := e.AwaitConfirm(t, rampKey)
	if o.TxHash != at.TxHash || e.Anvil.BalanceOf(e.Treasury)-before != usdc.BaseFromCents(cents) {
		t.Fatalf("outcome %+v, treasury up %d, want the signed hash and %d base units", o, e.Anvil.BalanceOf(e.Treasury)-before, usdc.BaseFromCents(cents))
	}

	e.Settle(t, key, recipient(t), 100)
	if _, err := e.Acts.Sign(context.Background(), key, 1); err != nil {
		t.Fatal(err)
	}
	if n := e.Signer.Signings(); n != 1 {
		t.Fatalf("the signer made %d signatures after a settlement, want 1", n)
	}
}
