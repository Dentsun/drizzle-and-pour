package match_test

import (
	"slices"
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
