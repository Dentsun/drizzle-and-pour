//go:build integration

package service_test

import (
	"context"
	"testing"

	"google.golang.org/protobuf/proto"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/match"
)

const customer = "0190a1b2-c3d4-7e5f-8a6b-000000000001"

// bankEntries are three entries the ledger has applied: a 100.00 ACH deposit, a 20.00 return of it and a 30.00 ramp
// debit, leaving 50.00 at the bank.
func bankEntries() []match.StatementEntry {
	return []match.StatementEntry{
		{ID: "bt_1", Kind: "transfer", AmountMinor: 10000, Ref: customer},
		{ID: "rt_1", Kind: "return", AmountMinor: -2000, Ref: "bt_1"},
		{ID: "db_1", Kind: "debit", AmountMinor: -3000, Ref: "ramp:liq:" + date},
	}
}

// bankDay puts bankEntries on the bank and in the ledger's bank_cash, which both hold 50.00. The 80.00 still owed to
// the customer is backed by the 50.00 in treasury, the 50.00 at the bank and the 30.00 in transit.
func (e *env) bankDay() {
	e.bank.SetStatement(match.Statement{ClosingBalanceMinor: 5000, Entries: bankEntries()})
	e.postBankCash("ach:bt_1", ledgerv1.Direction_DIRECTION_DEBIT, 10000)
	e.postBankCash("achr:rt_1", ledgerv1.Direction_DIRECTION_CREDIT, 2000)
	e.postBankCash("ramp:liq:"+date+":out", ledgerv1.Direction_DIRECTION_CREDIT, 3000)
	e.ledger.SetBalance("bank_cash", 5000)
	e.ledger.SetBalance("ramp_in_transit", 3000)
	e.ledger.SetBalance("customer:"+customer, 8000)
}

func (e *env) postBankCash(key string, dir ledgerv1.Direction, minor int64) {
	e.ledger.AddBankCash(&ledgerv1.Transaction{Id: key, IdempotencyKey: key, Entries: []*ledgerv1.Entry{
		{AccountCode: "bank_cash", Direction: dir, AmountMinor: minor},
	}})
}

// The closing balance is read for the day recon runs on: it is cumulative, like the ledger's bank_cash it is held
// against, so the business date being reconciled would miss the bank's later entries.
func TestRun_BankLegMatches_Clean(t *testing.T) {
	e := newEnv(t)
	e.bankDay()
	if got := e.run("recon:" + date); got.GetExceptionsOpened() != 0 || len(got.GetPending()) != 0 {
		t.Fatalf("run %v: exceptions %v, want none and nothing pending", got, e.exceptions())
	}
	if got := e.bank.Dates(); len(got) != 1 || got[0] != "2026-12-06" {
		t.Fatalf("statement dates %v, want [2026-12-06], the run's own day", got)
	}
}

func TestRun_BankStatementDiffers_BankMismatch(t *testing.T) {
	e := newEnv(t)
	e.bankDay()
	e.bank.SetStatement(match.Statement{ClosingBalanceMinor: 5001, Entries: bankEntries()})
	if got := e.run("recon:" + date); got.GetExceptionsOpened() != 1 {
		t.Fatalf("run %v: exceptions %v, want one", got, e.exceptions())
	}
	ex := e.only(match.BankMismatch, "")
	if want := "bank 5001 minor, ledger bank_cash 5000 minor, in flight 0 minor"; ex.GetDetail() != want {
		t.Fatalf("detail %q, want %q", ex.GetDetail(), want)
	}
}

// A deposit the bank has sent but whose webhook the ledger has not applied yet is in flight: a pending item, and a
// pending_stale exception only when the next run still finds it unposted.
func TestRun_AchInFlight_PendingNotException(t *testing.T) {
	e := newEnv(t)
	e.bankDay()
	e.bank.SetStatement(match.Statement{ClosingBalanceMinor: 7500, Entries: append(bankEntries(),
		match.StatementEntry{ID: "bt_2", Kind: "transfer", AmountMinor: 2500, Ref: customer})})
	first := e.run("recon:1")
	want := &treasuryv1.Pending{Kind: "bank_transfer", Ref: "bt_2", AmountBase: 25_000_000}
	if first.GetExceptionsOpened() != 0 || len(first.GetPending()) != 1 || !proto.Equal(first.GetPending()[0], want) {
		t.Fatalf("first run %v: exceptions %v, want nothing opened and %v pending", first, e.exceptions(), want)
	}
	if second := e.run("recon:2"); second.GetExceptionsOpened() != 1 {
		t.Fatalf("second run %v, want one exception", second)
	}
	e.only(match.PendingStale, "bt_2")
}

// Regression: the ledger's bank_cash was read after the statement, so a deposit the bank recorded and the ledger
// posted between the two reads was in bank_cash but not on the statement, a false bank_mismatch.
func TestRun_BankEntryPostedMidRun_NoBankMismatch(t *testing.T) {
	e := newEnv(t)
	e.bankDay()
	e.bank.AfterRead(func() {
		e.bank.SetStatement(match.Statement{ClosingBalanceMinor: 7500, Entries: append(bankEntries(),
			match.StatementEntry{ID: "bt_2", Kind: "transfer", AmountMinor: 2500, Ref: customer})})
		e.postBankCash("ach:bt_2", ledgerv1.Direction_DIRECTION_DEBIT, 2500)
	})
	if got := e.run("recon:" + date); got.GetExceptionsOpened() != 0 || len(got.GetPending()) != 0 {
		t.Fatalf("run %v: exceptions %v, want none and nothing pending", got, e.exceptions())
	}
}

func TestRun_Rerun_BankLeg_SameResult(t *testing.T) {
	e := newEnv(t)
	e.bankDay()
	e.postBankCash("adj:1", ledgerv1.Direction_DIRECTION_CREDIT, 1)
	e.ledger.SetBalance("bank_cash", 4999)
	first := e.run("recon:1")
	again, err := e.svc.Run(context.Background(), &reconv1.RunRequest{BusinessDate: date, IdempotencyKey: "recon:1"})
	if err != nil || !proto.Equal(again.GetRun(), first) {
		t.Fatalf("same key: %v, %v; want %v", again, err, first)
	}
	if second := e.run("recon:2"); first.GetExceptionsOpened() != 1 || second.GetExceptionsOpened() != 0 || second.GetRunNo() != 2 {
		t.Fatalf("runs %v then %v, want one exception, opened by the first", first, second)
	}
	e.only(match.BankMismatch, "")
}

// backing owes customers 50.00 (a main account and its agent sub-account) and holds 49.99 in treasury plus dust base
// units on a deposit address, the same on chain, so INV-9 holds.
func (e *env) backing(dust int64) {
	e.ledger.SetBalance("customer:a", 3000)
	e.ledger.SetBalance("customer:a:agent:x", 2000)
	e.ledger.SetBalance("treasury_usdc", 4999)
	e.treasury.SetBalances(&treasuryv1.GetOnChainBalancesResponse{BlockNumber: 90, TreasuryBase: 49_990_000, DepositAddressesBase: dust, DustBase: dust})
}

// INV-8 is exact in base units: 49.99 and 10,000 base units of dust back 50.00 to the last base unit.
func TestRun_INV8_ExactBacking_Passes(t *testing.T) {
	e := newEnv(t)
	e.backing(10_000)
	if got := e.run("recon:" + date); got.GetExceptionsOpened() != 0 {
		t.Fatalf("run %v: exceptions %v, want none", got, e.exceptions())
	}
}

func TestRun_INV8_OneBaseUnitShortfall_BackingShortfall(t *testing.T) {
	e := newEnv(t)
	e.backing(9_999)
	if got := e.run("recon:" + date); got.GetExceptionsOpened() != 1 {
		t.Fatalf("run %v: exceptions %v, want one", got, e.exceptions())
	}
	ex := e.only(match.BackingShortfall, "")
	if want := "customer liabilities 50000000 base, backing 49999999 base"; ex.GetDetail() != want {
		t.Fatalf("detail %q, want %q", ex.GetDetail(), want)
	}
}

// Dust, bank cash and dollars in transit to treasury each back customer balances: 50.00 owed is backed exactly by
// 40.00 in treasury, 5.00 at the bank, 4.99 in transit and one cent of dust. One cent less in transit is a shortfall.
func TestRun_INV8_CountsDustAndRampInTransit(t *testing.T) {
	e := newEnv(t)
	e.ledger.SetBalance("customer:a", 5000)
	e.ledger.SetBalance("treasury_usdc", 4000)
	e.ledger.SetBalance("bank_cash", 500)
	e.ledger.SetBalance("ramp_in_transit", 499)
	e.postBankCash("ach:bt_0", ledgerv1.Direction_DIRECTION_DEBIT, 500)
	e.bank.SetStatement(match.Statement{ClosingBalanceMinor: 500, Entries: []match.StatementEntry{}})
	e.treasury.SetBalances(&treasuryv1.GetOnChainBalancesResponse{BlockNumber: 90, TreasuryBase: 40_000_000, DepositAddressesBase: 10_000, DustBase: 10_000})
	if got := e.run("recon:1"); got.GetExceptionsOpened() != 0 {
		t.Fatalf("run %v: exceptions %v, want none", got, e.exceptions())
	}
	e.ledger.SetBalance("ramp_in_transit", 498)
	e.run("recon:2")
	e.only(match.BackingShortfall, "")
}

// An overdrawn account (after an ACH return) owes Drizzle: it never offsets what Drizzle owes the other customers.
func TestRun_INV8_OverdrawnAccountDoesNotOffsetOthers(t *testing.T) {
	e := newEnv(t)
	e.backing(10_000)
	e.ledger.SetBalance("customer:a", 3001)
	e.ledger.SetBalance("customer:b", -100)
	e.run("recon:" + date)
	e.only(match.BackingShortfall, "")
}
