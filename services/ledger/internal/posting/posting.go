// Package posting holds the ledger's posting rules as pure Go: which accounts each transaction type may
// debit and credit, and when a set of entries is a valid posting. It knows nothing about the database.
package posting

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Dentsun/drizzle-and-pour/platform/money"
)

// Type names a posting rule.
type Type string

const (
	Capital     Type = "capital"
	DepositUSDC Type = "deposit_usdc"
	Sweep       Type = "sweep"
	DepositACH  Type = "deposit_ach"
	ACHReturn   Type = "ach_return"
	Clearing    Type = "clearing"
	Refund      Type = "refund"
	RampOut     Type = "ramp_out"
	RampIn      Type = "ramp_in"
	SuspenseIn  Type = "suspense_in"
	Settlement  Type = "settlement"
	Adjustment  Type = "adjustment"
)

// Direction is the side of an entry, stored as 'D' or 'C'.
type Direction string

const (
	Debit  Direction = "D"
	Credit Direction = "C"
)

// Account kinds, as stored in accounts.kind.
const (
	KindAsset     = "asset"
	KindLiability = "liability"
	KindRevenue   = "revenue"
	KindExpense   = "expense"
	KindEquity    = "equity"
)

// CustomerPrefix starts the code of every runtime account; the system chart has no such prefix.
const CustomerPrefix = "customer:"

// MaxEntries caps the entries in one transaction: the commit-time balance check runs per entry, so its cost grows quadratically.
const MaxEntries = 100

// Currency is the only currency v1 posts in.
const Currency = "USD"

// ErrInvalidPosting means the entries or the request do not fit the transaction type's rule.
var ErrInvalidPosting = errors.New("invalid posting")

// ErrUnbalanced means debits differ from credits, or there are fewer than two entries.
var ErrUnbalanced = errors.New("unbalanced posting")

// Entry is one line of a posting. Amount must be positive.
type Entry struct {
	AccountCode string
	Direction   Direction
	Amount      money.Amount
}

// IsCustomerCode reports whether code is "customer:<id>" with a non-empty id.
func IsCustomerCode(code string) bool {
	return strings.HasPrefix(code, CustomerPrefix) && len(code) > len(CustomerPrefix)
}

// accounts names the accounts one side of a posting may use.
type accounts struct {
	customer bool
	system   []string
	any      bool
}

func (a accounts) allows(code string) bool {
	if a.any {
		return true
	}
	if a.customer && IsCustomerCode(code) {
		return true
	}
	for _, s := range a.system {
		if s == code {
			return true
		}
	}
	return false
}

var (
	anyAccount = accounts{any: true}
	customer   = accounts{customer: true}
)

func system(codes ...string) accounts { return accounts{system: codes} }

var rules = map[Type]struct{ debit, credit accounts }{
	Capital:     {system("treasury_usdc", "bank_cash"), system("equity_capital")},
	DepositUSDC: {system("deposit_usdc"), customer},
	Sweep:       {system("treasury_usdc"), system("deposit_usdc")},
	DepositACH:  {system("bank_cash"), customer},
	ACHReturn:   {customer, system("bank_cash")},
	Clearing:    {customer, system("network_payable", "interchange_revenue")},
	Refund:      {system("network_payable", "interchange_revenue"), customer},
	RampOut:     {system("ramp_in_transit"), system("bank_cash")},
	RampIn:      {system("treasury_usdc"), system("ramp_in_transit")},
	SuspenseIn:  {system("treasury_usdc"), system("suspense")},
	Settlement:  {system("network_payable"), system("treasury_usdc")},
	Adjustment:  {anyAccount, anyAccount},
}

// FundsChecked reports whether debits to a customer account must fit within the customer's available funds.
// Clearing and ach_return record money already owed, so they may overdraw; no other type debits a customer
// except an adjustment, which may not.
func FundsChecked(t Type) bool { return t == Adjustment }

// Validate checks that entries form a valid posting of type t: at least two entries, positive amounts in
// USD, debits equal to credits, every account allowed on its side, and for an adjustment a non-empty
// reference.reason and reference.authorized_by. It returns an error wrapping ErrUnbalanced or ErrInvalidPosting.
func Validate(t Type, entries []Entry, reference map[string]any) error {
	rule, ok := rules[t]
	if !ok {
		return fmt.Errorf("%w: unknown type %q", ErrInvalidPosting, t)
	}
	if len(entries) > MaxEntries {
		return fmt.Errorf("%w: %d entries, at most %d", ErrInvalidPosting, len(entries), MaxEntries)
	}
	for _, e := range entries {
		if err := validateEntry(e); err != nil {
			return err
		}
	}
	if err := checkBalanced(entries); err != nil {
		return err
	}
	for _, e := range entries {
		side, name := rule.debit, "debit"
		if e.Direction == Credit {
			side, name = rule.credit, "credit"
		}
		if !side.allows(e.AccountCode) {
			return fmt.Errorf("%w: %s may not %s %s", ErrInvalidPosting, t, name, e.AccountCode)
		}
	}
	if t == Adjustment {
		for _, key := range []string{"reason", "authorized_by"} {
			if s, _ := reference[key].(string); strings.TrimSpace(s) == "" {
				return fmt.Errorf("%w: an adjustment needs a non-empty reference.%s", ErrInvalidPosting, key)
			}
		}
	}
	return nil
}

func validateEntry(e Entry) error {
	switch {
	case e.AccountCode == "":
		return fmt.Errorf("%w: entry has no account code", ErrInvalidPosting)
	case e.Direction != Debit && e.Direction != Credit:
		return fmt.Errorf("%w: entry on %s has direction %q, want D or C", ErrInvalidPosting, e.AccountCode, e.Direction)
	case e.Amount.Minor <= 0:
		return fmt.Errorf("%w: entry on %s has amount %d, want a positive amount", ErrInvalidPosting, e.AccountCode, e.Amount.Minor)
	case e.Amount.Currency != Currency:
		return fmt.Errorf("%w: entry on %s is in %q, the ledger posts only in %s", ErrInvalidPosting, e.AccountCode, e.Amount.Currency, Currency)
	}
	return nil
}

func checkBalanced(entries []Entry) error {
	if len(entries) < 2 {
		return fmt.Errorf("%w: %d entries, want at least 2", ErrUnbalanced, len(entries))
	}
	debits, credits := money.Amount{Currency: Currency}, money.Amount{Currency: Currency}
	for _, e := range entries {
		total := &debits
		if e.Direction == Credit {
			total = &credits
		}
		sum, err := total.Add(e.Amount)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidPosting, err)
		}
		*total = sum
	}
	if debits != credits {
		return fmt.Errorf("%w: debits %d, credits %d", ErrUnbalanced, debits.Minor, credits.Minor)
	}
	return nil
}

// Delta is how much an entry changes posted_minor on an account of the given kind. Balances are stored in
// the account's normal direction: asset and expense grow with debits, the rest with credits.
func Delta(kind string, d Direction, amountMinor int64) int64 {
	debitNormal := kind == KindAsset || kind == KindExpense
	if debitNormal == (d == Debit) {
		return amountMinor
	}
	return -amountMinor
}
