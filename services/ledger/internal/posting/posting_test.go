package posting

import (
	"errors"
	"testing"

	"github.com/Dentsun/drizzle-and-pour/platform/money"
)

func usd(minor int64) money.Amount { return money.Amount{Minor: minor, Currency: "USD"} }

func d(code string, minor int64) Entry {
	return Entry{AccountCode: code, Direction: Debit, Amount: usd(minor)}
}
func c(code string, minor int64) Entry {
	return Entry{AccountCode: code, Direction: Credit, Amount: usd(minor)}
}

var allTypes = []Type{
	Capital, DepositUSDC, Sweep, DepositACH, ACHReturn, Clearing, Refund,
	RampOut, RampIn, SuspenseIn, Settlement, Adjustment, AgentAllocate, AgentReturn,
}

// A valid posting for each type, taken from the design's rule table.
var valid = map[Type][]Entry{
	Capital:       {d("treasury_usdc", 100), c("equity_capital", 100)},
	DepositUSDC:   {d("deposit_usdc", 100), c("customer:alice", 100)},
	Sweep:         {d("treasury_usdc", 100), c("deposit_usdc", 100)},
	DepositACH:    {d("bank_cash", 100), c("customer:alice", 100)},
	ACHReturn:     {d("customer:alice", 100), c("bank_cash", 100)},
	Clearing:      {d("customer:alice", 100), c("network_payable", 97), c("interchange_revenue", 3)},
	Refund:        {d("network_payable", 97), d("interchange_revenue", 3), c("customer:alice", 100)},
	RampOut:       {d("ramp_in_transit", 100), c("bank_cash", 100)},
	RampIn:        {d("treasury_usdc", 100), c("ramp_in_transit", 100)},
	SuspenseIn:    {d("treasury_usdc", 100), c("suspense", 100)},
	Settlement:    {d("network_payable", 100), c("treasury_usdc", 100)},
	Adjustment:    {d("suspense", 100), c("customer:alice", 100)},
	AgentAllocate: {d("customer:alice", 100), c("customer:alice:agent:bot", 100)},
	AgentReturn:   {d("customer:alice:agent:bot", 100), c("customer:alice", 100)},
}

var adjustmentReference = map[string]any{"reason": "typo in clearing amount", "authorized_by": "ops-lead"}

func referenceFor(t Type) map[string]any {
	if t == Adjustment {
		return adjustmentReference
	}
	return map[string]any{}
}

func TestValidate_AcceptsEachTypesOwnPosting(t *testing.T) {
	for _, typ := range allTypes {
		if err := Validate(typ, valid[typ], referenceFor(typ)); err != nil {
			t.Errorf("%s: %v", typ, err)
		}
	}
}

func TestValidate_UnknownTypeIsInvalid(t *testing.T) {
	err := Validate("barter", valid[Capital], nil)
	if !errors.Is(err, ErrInvalidPosting) {
		t.Fatalf("got %v, want ErrInvalidPosting", err)
	}
}

// Each type may debit and credit only its own accounts: swapping the sides of every valid posting is refused,
// except for adjustment, which may touch any account.
func TestValidate_ForbiddenSides(t *testing.T) {
	for _, typ := range allTypes {
		if typ == Adjustment {
			continue
		}
		flipped := make([]Entry, 0, len(valid[typ]))
		for _, e := range valid[typ] {
			if e.Direction == Debit {
				e.Direction = Credit
			} else {
				e.Direction = Debit
			}
			flipped = append(flipped, e)
		}
		if err := Validate(typ, flipped, nil); !errors.Is(err, ErrInvalidPosting) {
			t.Errorf("%s with the sides swapped: got %v, want ErrInvalidPosting", typ, err)
		}
	}
}

func TestValidate_RejectsAccountsOutsideTheRule(t *testing.T) {
	tests := []struct {
		name    string
		typ     Type
		entries []Entry
	}{
		{"capital into a customer", Capital, []Entry{d("treasury_usdc", 100), c("customer:alice", 100)}},
		{"sweep from the wrong wallet", Sweep, []Entry{d("bank_cash", 100), c("deposit_usdc", 100)}},
		{"clearing credits a customer", Clearing, []Entry{d("network_payable", 100), c("customer:alice", 100)}},
		{"settlement debits revenue", Settlement, []Entry{d("interchange_revenue", 100), c("treasury_usdc", 100)}},
		{"unknown account code", Capital, []Entry{d("treasury_usdc", 100), c("petty_cash", 100)}},
		{"deposit credits two systems", DepositUSDC, []Entry{d("deposit_usdc", 100), c("suspense", 100)}},
	}
	for _, tt := range tests {
		if err := Validate(tt.typ, tt.entries, nil); !errors.Is(err, ErrInvalidPosting) {
			t.Errorf("%s: got %v, want ErrInvalidPosting", tt.name, err)
		}
	}
}

func TestOnlyClearingAndACHReturnDebitACustomer(t *testing.T) {
	// Debiting a customer against any credit that the type could accept: try every system account on the credit side.
	credits := []string{"treasury_usdc", "deposit_usdc", "bank_cash", "ramp_in_transit", "network_payable", "suspense", "interchange_revenue", "equity_capital"}
	for _, typ := range allTypes {
		if typ == Adjustment {
			continue // may debit a customer, but only within available funds: enforced with the balance update
		}
		accepted := false
		for _, cr := range credits {
			if Validate(typ, []Entry{d("customer:alice", 100), c(cr, 100)}, nil) == nil {
				accepted = true
			}
		}
		want := typ == Clearing || typ == ACHReturn
		if accepted != want {
			t.Errorf("%s: debits a customer = %v, want %v", typ, accepted, want)
		}
	}
	if FundsChecked(Clearing) || FundsChecked(ACHReturn) {
		t.Error("clearing and ach_return record money already owed and must not be funds-checked")
	}
	if !FundsChecked(Adjustment) {
		t.Error("an adjustment that debits a customer must be funds-checked")
	}
}

func TestValidate_Adjustment(t *testing.T) {
	entries := valid[Adjustment]
	tests := []struct {
		name string
		ref  map[string]any
		ok   bool
	}{
		{"both present", adjustmentReference, true},
		{"nil reference", nil, false},
		{"no reason", map[string]any{"authorized_by": "ops-lead"}, false},
		{"no authorizer", map[string]any{"reason": "typo"}, false},
		{"blank reason", map[string]any{"reason": "  ", "authorized_by": "ops-lead"}, false},
		{"blank authorizer", map[string]any{"reason": "typo", "authorized_by": ""}, false},
		{"non-string reason", map[string]any{"reason": 7, "authorized_by": "ops-lead"}, false},
	}
	for _, tt := range tests {
		err := Validate(Adjustment, entries, tt.ref)
		if tt.ok && err != nil {
			t.Errorf("%s: %v", tt.name, err)
		}
		if !tt.ok && !errors.Is(err, ErrInvalidPosting) {
			t.Errorf("%s: got %v, want ErrInvalidPosting", tt.name, err)
		}
	}
}

func TestValidate_AdjustmentMayTouchAnyAccount(t *testing.T) {
	entries := []Entry{d("customer:alice", 5), d("equity_capital", 5), c("bank_cash", 10)}
	if err := Validate(Adjustment, entries, adjustmentReference); err != nil {
		t.Fatal(err)
	}
}

func TestValidate_Unbalanced(t *testing.T) {
	tests := map[string][]Entry{
		"debits exceed credits": {d("treasury_usdc", 100), c("equity_capital", 99)},
		"credits exceed debits": {d("treasury_usdc", 99), c("equity_capital", 100)},
		"one entry":             {d("treasury_usdc", 100)},
		"no entries":            nil,
		"debits only":           {d("treasury_usdc", 50), d("bank_cash", 50)},
	}
	for name, entries := range tests {
		if err := Validate(Capital, entries, nil); !errors.Is(err, ErrUnbalanced) {
			t.Errorf("%s: got %v, want ErrUnbalanced", name, err)
		}
	}
}

func TestValidate_BadAmountsAndDirections(t *testing.T) {
	tests := map[string][]Entry{
		"zero amount":     {d("treasury_usdc", 0), c("equity_capital", 0)},
		"negative amount": {d("treasury_usdc", -100), c("equity_capital", -100)},
		"bad direction":   {{AccountCode: "treasury_usdc", Direction: "X", Amount: usd(100)}, c("equity_capital", 100)},
		"empty code":      {d("", 100), c("equity_capital", 100)},
	}
	for name, entries := range tests {
		if err := Validate(Capital, entries, nil); !errors.Is(err, ErrInvalidPosting) {
			t.Errorf("%s: got %v, want ErrInvalidPosting", name, err)
		}
	}
}

func TestValidate_MixedOrUnsupportedCurrency(t *testing.T) {
	eur := Entry{AccountCode: "equity_capital", Direction: Credit, Amount: money.Amount{Minor: 100, Currency: "EUR"}}
	if err := Validate(Capital, []Entry{d("treasury_usdc", 100), eur}, nil); !errors.Is(err, ErrInvalidPosting) {
		t.Errorf("mixed currency: got %v, want ErrInvalidPosting", err)
	}
	e1 := Entry{AccountCode: "treasury_usdc", Direction: Debit, Amount: money.Amount{Minor: 100, Currency: "EUR"}}
	if err := Validate(Capital, []Entry{e1, eur}, nil); !errors.Is(err, ErrInvalidPosting) {
		t.Errorf("all EUR: got %v, want ErrInvalidPosting (ledger is USD only)", err)
	}
}

func TestValidate_AmountSumOverflowIsRefused(t *testing.T) {
	big := int64(1) << 62
	entries := []Entry{d("treasury_usdc", big), d("bank_cash", big), d("ramp_in_transit", big), c("equity_capital", 1)}
	if err := Validate(Capital, entries, nil); err == nil {
		t.Fatal("overflowing sum must not be accepted")
	}
}

func TestIsCustomerCode(t *testing.T) {
	for code, want := range map[string]bool{
		"customer:alice": true, "customer:0190-abc": true,
		"customer:": false, "customer": false, "treasury_usdc": false, "Customer:x": false, "": false,
	} {
		if got := IsCustomerCode(code); got != want {
			t.Errorf("IsCustomerCode(%q) = %v, want %v", code, got, want)
		}
	}
}

func TestDelta_PostedMovesInTheNormalDirection(t *testing.T) {
	tests := []struct {
		kind string
		dir  Direction
		want int64
	}{
		{"asset", Debit, 50}, {"asset", Credit, -50},
		{"expense", Debit, 50}, {"expense", Credit, -50},
		{"liability", Credit, 50}, {"liability", Debit, -50},
		{"revenue", Credit, 50}, {"revenue", Debit, -50},
		{"equity", Credit, 50}, {"equity", Debit, -50},
	}
	for _, tt := range tests {
		if got := Delta(tt.kind, tt.dir, 50); got != tt.want {
			t.Errorf("Delta(%s, %s) = %d, want %d", tt.kind, tt.dir, got, tt.want)
		}
	}
}

func TestValidate_EntryCountCap(t *testing.T) {
	pairs := func(n int) []Entry {
		var es []Entry
		for range n / 2 {
			es = append(es, d("treasury_usdc", 1), c("equity_capital", 1))
		}
		return es
	}
	if err := Validate(Capital, pairs(MaxEntries), nil); err != nil {
		t.Fatalf("%d balanced entries: %v", MaxEntries, err)
	}
	if err := Validate(Capital, pairs(MaxEntries+2), nil); !errors.Is(err, ErrInvalidPosting) {
		t.Fatalf("%d entries: got %v, want ErrInvalidPosting", MaxEntries+2, err)
	}
}

func TestFundsChecked_AgentPostings(t *testing.T) {
	for _, typ := range []Type{AgentAllocate, AgentReturn} {
		if !FundsChecked(typ) {
			t.Errorf("%s debits a customer-side account and must be funds-checked", typ)
		}
	}
}

func TestPosting_AgentPostings_RefuseCrossCustomer(t *testing.T) {
	tests := []struct {
		name    string
		typ     Type
		entries []Entry
	}{
		{"allocate to another customer's agent", AgentAllocate, []Entry{d("customer:alice", 100), c("customer:bob:agent:bot", 100)}},
		{"return from another customer's agent", AgentReturn, []Entry{d("customer:bob:agent:bot", 100), c("customer:alice", 100)}},
		{"allocate between two main accounts", AgentAllocate, []Entry{d("customer:alice", 100), c("customer:bob", 100)}},
		{"allocate between two agents of one customer", AgentAllocate, []Entry{d("customer:alice:agent:a", 100), c("customer:alice:agent:b", 100)}},
		{"allocate from an agent to its main", AgentAllocate, []Entry{d("customer:alice:agent:bot", 100), c("customer:alice", 100)}},
		{"return from main to an agent", AgentReturn, []Entry{d("customer:alice", 100), c("customer:alice:agent:bot", 100)}},
		{"allocate from a system account", AgentAllocate, []Entry{d("suspense", 100), c("customer:alice:agent:bot", 100)}},
		{"agent with an empty name", AgentAllocate, []Entry{d("customer:alice", 100), c("customer:alice:agent:", 100)}},
		{"agent id that embeds another agent", AgentAllocate, []Entry{d("customer:a", 100), c("customer:a:agent:g:agent:h", 100)}},
		{"customer id that is a prefix of another", AgentAllocate, []Entry{d("customer:a", 100), c("customer:ab:agent:g", 100)}},
		{"extra segment in the customer code", AgentAllocate, []Entry{d("customer:a:b", 100), c("customer:a:b:agent:g", 100)}},
		{"extra segment before the agent", AgentAllocate, []Entry{d("customer:a", 100), c("customer:a:b:agent:g", 100)}},
		{"trailing space in the agent code", AgentAllocate, []Entry{d("customer:a", 100), c("customer:a:agent:g ", 100)}},
		{"trailing space in the main code", AgentReturn, []Entry{d("customer:a:agent:g", 100), c("customer:a ", 100)}},
		{"split across two customers", AgentAllocate, []Entry{d("customer:alice", 100), c("customer:alice:agent:bot", 50), c("customer:bob:agent:bot", 50)}},
	}
	for _, tt := range tests {
		if err := Validate(tt.typ, tt.entries, nil); !errors.Is(err, ErrInvalidPosting) {
			t.Errorf("%s: got %v, want ErrInvalidPosting", tt.name, err)
		}
	}
}

func TestIsAccountCode(t *testing.T) {
	for code, want := range map[string]bool{
		"customer:alice": true, "customer:0190-abc": true, "customer:alice:agent:bot": true, "customer:0190-abc:agent:0191-def": true,
		"customer:a:b": false, "customer:a:agent:": false, "customer::agent:x": false, "customer:bob:agent:m:x": false,
		"customer:a:agent:g:agent:h": false, "customer:agent:bot": false, "customer:bob ": false, "customer:bob:agent:m ": false,
		"customer:": false, "customer": false, "treasury_usdc": false, "": false,
	} {
		if got := IsAccountCode(code); got != want {
			t.Errorf("IsAccountCode(%q) = %v, want %v", code, got, want)
		}
	}
}
