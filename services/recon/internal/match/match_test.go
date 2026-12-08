package match_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/services/recon/internal/match"
)

const (
	date = "2026-12-05"
	addr = "0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65"
)

// cleanDay is a settled day with a purchase (5.40, 0.10 interchange) and a refund (1.00): net 4.30, paid and posted,
// and 10.004999 USDC deposited (1000 cents credited, 4999 base units of dust).
func cleanDay() match.Day {
	return match.Day{
		Date:  date,
		Batch: &pourv1.Batch{BusinessDate: date, Status: "settled", NetMinor: 430, AdviceNetMinor: 430},
		Records: []*pourv1.ClearingRecord{
			{FileId: "f", Seq: 1, Kind: "purchase", AmountMinor: 540, InterchangeMinor: 10, Status: "posted", LedgerTransactionId: "tx1"},
			{FileId: "f", Seq: 2, Kind: "refund", AmountMinor: 100, Status: "posted", LedgerTransactionId: "tx2"},
			{FileId: "f", Seq: 3, Kind: "purchase", AmountMinor: 700, Status: "unknown_card"},
		},
		NetworkPayable: map[string]*ledgerv1.Transaction{
			"tx1": {Id: "tx1", Entries: []*ledgerv1.Entry{
				{AccountCode: "customer:a", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: 540},
				{AccountCode: "network_payable", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: 530},
				{AccountCode: "interchange_revenue", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: 10},
			}},
			"tx2": {Id: "tx2", Entries: []*ledgerv1.Entry{
				{AccountCode: "network_payable", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: 100},
				{AccountCode: "customer:a", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: 100},
			}},
		},
		Advice:   &match.Advice{NetMinor: 430, SettlementAddress: addr},
		Transfer: &treasuryv1.Transfer{IntentKey: "settlement:" + date, Kind: "settlement", To: "0x15d34aaf54267db7d7c367839aaf71a00a2c6a65", AmountBase: 4_300_000, Status: "confirmed"},
		Chain:    &treasuryv1.GetOnChainBalancesResponse{BlockNumber: 90, TreasuryBase: 50_000_000, DepositAddressesBase: 4999, DustBase: 4999},
		Ledger:   match.Balances{TreasuryUSDCMinor: 4000, DepositUSDCMinor: 1000},
	}
}

func types(fs []match.Finding) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Type + "|" + f.Ref
	}
	return out
}

func TestCheck_CleanDay_NoFindings(t *testing.T) {
	if got := match.Check(cleanDay()); len(got) != 0 {
		t.Fatalf("findings %v, want none", got)
	}
}

func TestCheck_ZeroNetworkPayableLeg_Matches(t *testing.T) {
	d := cleanDay()
	d.Records[0].InterchangeMinor = 540
	d.NetworkPayable["tx1"].Entries = d.NetworkPayable["tx1"].Entries[:1]
	d.Batch.NetMinor, d.Advice.NetMinor = -100, -100
	d.Batch.Status = "receivable"
	if got := match.Check(d); len(got) != 0 {
		t.Fatalf("findings %v, want none", got)
	}
}

// takeBackDay is cleanDay with the refund taking back 3 of its 100: network_payable gives 97 and interchange_revenue 3.
func takeBackDay(networkPayableDebit int64) match.Day {
	d := cleanDay()
	d.Records[1].InterchangeMinor = 3
	d.NetworkPayable["tx2"].Entries = []*ledgerv1.Entry{
		{AccountCode: "network_payable", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: networkPayableDebit},
		{AccountCode: "interchange_revenue", Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: 100 - networkPayableDebit},
		{AccountCode: "customer:a", Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: 100},
	}
	return d
}

func TestCheck_RefundTakeBack_Matches(t *testing.T) {
	if got := match.Check(takeBackDay(97)); len(got) != 0 {
		t.Fatalf("findings %v, want none", got)
	}
}

func TestCheck_RefundTakeBack_FullDebit_Flagged(t *testing.T) {
	if got, want := types(match.Check(takeBackDay(100))), []string{"unmatched_clearing|f:2"}; !slices.Equal(got, want) {
		t.Fatalf("findings %v, want %v", got, want)
	}
}

func TestCheck_Records(t *testing.T) {
	missing := cleanDay()
	delete(missing.NetworkPayable, "tx2")
	wrong := cleanDay()
	wrong.NetworkPayable["tx1"].Entries[1].AmountMinor = 540
	flipped := cleanDay()
	flipped.NetworkPayable["tx2"].Entries[0].Direction = ledgerv1.Direction_DIRECTION_CREDIT
	for name, c := range map[string]struct {
		day  match.Day
		want string
	}{"missing": {missing, "unmatched_clearing|f:2"}, "amount": {wrong, "unmatched_clearing|f:1"}, "direction": {flipped, "unmatched_clearing|f:2"}} {
		t.Run(name, func(t *testing.T) {
			if got := types(match.Check(c.day)); !slices.Equal(got, []string{c.want}) {
				t.Fatalf("findings %v, want [%s]", got, c.want)
			}
		})
	}
}

// The ops timeline finds a payment's exceptions by its lifecycle ID in the detail.
func TestCheck_UnmatchedClearing_DetailNamesTheLifecycle(t *testing.T) {
	missing, wrong := cleanDay(), cleanDay()
	delete(missing.NetworkPayable, "tx2")
	missing.Records[1].LifecycleId = "lc-refund"
	wrong.NetworkPayable["tx1"].Entries[1].AmountMinor = 540
	wrong.Records[0].LifecycleId = "lc-purchase"
	for lifecycle, day := range map[string]match.Day{"lc-refund": missing, "lc-purchase": wrong} {
		got := match.Check(day)
		if len(got) != 1 || !strings.Contains(got[0].Detail, lifecycle) {
			t.Errorf("findings %v, want one whose detail names %s", got, lifecycle)
		}
	}
}

func TestCheck_Settlement(t *testing.T) {
	want := []string{"batch_transfer_mismatch|settlement:" + date}
	for name, spoil := range map[string]func(*match.Day){
		"no transfer":   func(d *match.Day) { d.Transfer = nil },
		"not confirmed": func(d *match.Day) { d.Transfer.Status = "submitted" },
		"amount":        func(d *match.Day) { d.Transfer.AmountBase++ },
		"recipient":     func(d *match.Day) { d.Transfer.To = "0x0000000000000000000000000000000000000001" },
	} {
		t.Run(name, func(t *testing.T) {
			d := cleanDay()
			spoil(&d)
			if got := types(match.Check(d)); !slices.Equal(got, want) {
				t.Fatalf("findings %v, want %v", got, want)
			}
		})
	}
}

func TestCheck_SettlementNotDue_NoTransferNeeded(t *testing.T) {
	for name, spoil := range map[string]func(*match.Day){
		"net zero": func(d *match.Day) {
			d.Records = nil
			d.Batch.NetMinor, d.Advice.NetMinor = 0, 0
		},
		"settling": func(d *match.Day) {
			d.Batch.Status = "settling"
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := cleanDay()
			d.Transfer = nil
			spoil(&d)
			if got := match.Check(d); len(got) != 0 {
				t.Fatalf("findings %v, want none", got)
			}
		})
	}
}

func TestCheck_Advice(t *testing.T) {
	want := []string{"advice_mismatch|"}
	t.Run("differs", func(t *testing.T) {
		d := cleanDay()
		d.Advice.NetMinor = 530
		if got := types(match.Check(d)); !slices.Contains(got, want[0]) {
			t.Fatalf("findings %v, want %v", got, want)
		}
	})
	t.Run("none", func(t *testing.T) {
		d := cleanDay()
		d.Batch.Status, d.Advice, d.Transfer = "computed", nil, nil
		if got := types(match.Check(d)); !slices.Equal(got, want) {
			t.Fatalf("findings %v, want %v", got, want)
		}
	})
	t.Run("net not known yet", func(t *testing.T) {
		for _, b := range []*pourv1.Batch{{Status: "running"}, {Status: "blocked", BlockReason: "unknown_card"}, {Status: "blocked", BlockReason: "bad_file"}} {
			d := cleanDay()
			d.Batch, d.Advice, d.Records, d.Transfer = b, nil, nil, nil
			if got := match.Check(d); len(got) != 0 {
				t.Fatalf("batch %v: findings %v, want none", b, got)
			}
		}
	})
}

func TestCheck_Assets(t *testing.T) {
	t.Run("off-ledger outflow", func(t *testing.T) {
		d := cleanDay()
		d.Chain.TreasuryBase -= 1_000_000
		got := match.Check(d)
		if !slices.Equal(types(got), []string{"asset_break|"}) {
			t.Fatalf("findings %v, want [asset_break|]", got)
		}
		if want := "ledger 50004999 base, chain 49004999 base, in flight 0 base"; got[0].Detail != want {
			t.Fatalf("detail %q, want %q", got[0].Detail, want)
		}
	})
	t.Run("one base unit of dust missing", func(t *testing.T) {
		d := cleanDay()
		d.Chain.DustBase--
		if got := types(match.Check(d)); !slices.Equal(got, []string{"asset_break|"}) {
			t.Fatalf("findings %v, want [asset_break|]", got)
		}
	})
	t.Run("in flight explains the gap", func(t *testing.T) {
		d := cleanDay()
		// A deposit seen but not credited is on chain only; a settlement sent but not posted has left the chain only;
		// a sweep moves money between the two sides recon adds up.
		d.Chain.DepositAddressesBase += 2_000_000
		d.Chain.TreasuryBase -= 700_000
		d.Chain.Pending = []*treasuryv1.Pending{
			{Kind: "deposit", Ref: "0xd:0", AmountBase: 2_000_000},
			{Kind: "settlement", Ref: "settlement:2026-12-06", AmountBase: 700_000},
			{Kind: "sweep", Ref: "sweep:0xe:1", AmountBase: 3_000_000},
		}
		if got := match.Check(d); len(got) != 0 {
			t.Fatalf("findings %v, want none", got)
		}
	})
}

func bankCash(key string, dir ledgerv1.Direction, minor int64) *ledgerv1.Transaction {
	return &ledgerv1.Transaction{Id: key, IdempotencyKey: key, Entries: []*ledgerv1.Entry{{AccountCode: "bank_cash", Direction: dir, AmountMinor: minor}}}
}

// bankDay adds a bank that holds 50.00 after a 100.00 deposit, a 20.00 return of it and a 30.00 ramp debit, all
// posted in the ledger's bank_cash.
func bankDay() match.Day {
	d := cleanDay()
	d.Bank = &match.Statement{ClosingBalanceMinor: 5000, Entries: []match.StatementEntry{
		{ID: "bt_1", Kind: "transfer", AmountMinor: 10000, Ref: "c"},
		{ID: "rt_1", Kind: "return", AmountMinor: -2000, Ref: "bt_1"},
		{ID: "db_1", Kind: "debit", AmountMinor: -3000, Ref: "ramp:liq:" + date},
	}}
	d.BankCash = []*ledgerv1.Transaction{
		bankCash("ach:bt_1", ledgerv1.Direction_DIRECTION_DEBIT, 10000),
		bankCash("achr:rt_1", ledgerv1.Direction_DIRECTION_CREDIT, 2000),
		bankCash("ramp:liq:"+date+":out", ledgerv1.Direction_DIRECTION_CREDIT, 3000),
	}
	return d
}

func TestCheck_Bank(t *testing.T) {
	for name, c := range map[string]struct {
		spoil   func(*match.Day)
		want    []string
		pending []string
	}{
		"clean":             {func(*match.Day) {}, nil, nil},
		"closing differs":   {func(d *match.Day) { d.Bank.ClosingBalanceMinor++ }, []string{"bank_mismatch|"}, nil},
		"transfer unposted": {func(d *match.Day) { d.BankCash = d.BankCash[1:] }, nil, []string{"bank_transfer|bt_1|100000000"}},
		"return unposted":   {func(d *match.Day) { d.BankCash = slices.Delete(d.BankCash, 1, 2) }, nil, []string{"bank_return|rt_1|-20000000"}},
		"debit unposted":    {func(d *match.Day) { d.BankCash = d.BankCash[:2] }, nil, []string{"bank_debit|db_1|-30000000"}},
		"posting without a bank entry": {func(d *match.Day) {
			d.BankCash = append(d.BankCash, bankCash("fund:1", ledgerv1.Direction_DIRECTION_DEBIT, 100))
		}, []string{"bank_mismatch|"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			d := bankDay()
			c.spoil(&d)
			if got := types(match.Check(d)); !slices.Equal(got, c.want) {
				t.Fatalf("findings %v, want %v", got, c.want)
			}
			var pending []string
			for _, p := range match.BankPending(d) {
				pending = append(pending, fmt.Sprintf("%s|%s|%d", p.GetKind(), p.GetRef(), p.GetAmountBase()))
			}
			if !slices.Equal(pending, c.pending) {
				t.Fatalf("pending %v, want %v", pending, c.pending)
			}
		})
	}
}

func TestBacking(t *testing.T) {
	for name, c := range map[string]struct {
		b    match.Balances
		dust int64
		want string
	}{
		"exact to the base unit":   {match.Balances{CustomerMinor: 5000, TreasuryUSDCMinor: 4999}, 10_000, ""},
		"one base unit short":      {match.Balances{CustomerMinor: 5000, TreasuryUSDCMinor: 4999}, 9_999, "customer liabilities 50000000 base, backing 49999999 base"},
		"dust, bank and transit":   {match.Balances{CustomerMinor: 5000, TreasuryUSDCMinor: 3000, DepositUSDCMinor: 1000, BankCashMinor: 500, RampInTransitMinor: 499}, 10_000, ""},
		"one cent less in transit": {match.Balances{CustomerMinor: 5000, TreasuryUSDCMinor: 3000, DepositUSDCMinor: 1000, BankCashMinor: 500, RampInTransitMinor: 498}, 10_000, "customer liabilities 50000000 base, backing 49990000 base"},
	} {
		t.Run(name, func(t *testing.T) {
			f, ok := match.Backing(c.b, c.dust)
			if ok != (c.want != "") || f.Detail != c.want {
				t.Fatalf("finding %v %v, want %q", f, ok, c.want)
			}
		})
	}
}

// An overdrawn customer owes Drizzle: it adds nothing to the liabilities and never offsets the other customers.
func TestLedgerBalances_OverdrawnCustomerDoesNotOffset(t *testing.T) {
	b := match.LedgerBalances([]*ledgerv1.Balance{
		{AccountCode: "customer:a", PostedMinor: 3001},
		{AccountCode: "customer:a:agent:x", PostedMinor: 2000},
		{AccountCode: "customer:b", PostedMinor: -100},
		{AccountCode: "treasury_usdc", PostedMinor: 4999},
		{AccountCode: "bank_cash", PostedMinor: 1},
	})
	want := match.Balances{CustomerMinor: 5001, TreasuryUSDCMinor: 4999, BankCashMinor: 1}
	if b != want {
		t.Fatalf("balances %+v, want %+v", b, want)
	}
}
