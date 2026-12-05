package server

import (
	"testing"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
)

func entry(code string, d ledgerv1.Direction, minor int64) *ledgerv1.Entry {
	return &ledgerv1.Entry{AccountCode: code, Direction: d, AmountMinor: minor}
}

func TestEffectOn_CreditsAddDebitsSubtractAndOtherAccountsAreIgnored(t *testing.T) {
	const mine = "customer:a"
	tx := &ledgerv1.Transaction{Entries: []*ledgerv1.Entry{
		entry(mine, ledgerv1.Direction_DIRECTION_CREDIT, 100),
		entry(mine, ledgerv1.Direction_DIRECTION_DEBIT, 30),
		entry(mine, ledgerv1.Direction_DIRECTION_UNSPECIFIED, 7),
		entry("customer:b", ledgerv1.Direction_DIRECTION_CREDIT, 999),
	}}
	if got := effectOn(mine, tx); got != 70 {
		t.Fatalf("effect = %d, want 70 (+100 -30, the unspecified and the other account's entries ignored)", got)
	}
}
