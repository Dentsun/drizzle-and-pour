//go:build integration

package scanner_test

import (
	"context"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	enumspb "go.temporal.io/api/enums/v1"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/scanner"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/sweep"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/treasurytest"
)

func TestMain(m *testing.M) { os.Exit(treasurytest.Main(m)) }

type fixture struct {
	*treasurytest.Env
	scan    *scanner.Scanner
	starter *treasurytest.FakeStarter
}

// setup starts an Env and seeds the scanner's cursor at the head, before any deposit is made. The seed is ten blocks
// past the StartCents mint, so a reorg step-back (at most ten blocks) never reaches it and posts it as capital.
func setup(t *testing.T) *fixture {
	t.Helper()
	e := treasurytest.Start(t)
	f := &fixture{Env: e, starter: &treasurytest.FakeStarter{}}
	f.scan = e.Scanner(f.starter)
	e.Anvil.Mine(10)
	f.tick(t)
	return f
}

func (f *fixture) tick(t *testing.T) {
	t.Helper()
	if err := f.scan.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

// customer opens a deposit address and a ledger account for accountID.
func (f *fixture) customer(t *testing.T, accountID string) common.Address {
	t.Helper()
	addr := f.DepositAddress(t, accountID)
	f.Ledger.AddAccount("customer:" + accountID)
	return addr
}

func stranger(t *testing.T) common.Address {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return crypto.PubkeyToAddress(k.PublicKey)
}

func ref(d db.Deposit) string { return sweep.Ref(d.TxHash, d.LogIndex) }

// postsWithKey are the postings made under key.
func (f *fixture) postsWithKey(key string) []*ledgerv1.PostTransactionRequest {
	var out []*ledgerv1.PostTransactionRequest
	for _, p := range f.Ledger.Posts() {
		if p.GetIdempotencyKey() == key {
			out = append(out, p)
		}
	}
	return out
}

func (f *fixture) eventsOfType(t *testing.T, typ string) []treasurytest.Event {
	t.Helper()
	var out []treasurytest.Event
	for _, ev := range f.Events(t) {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func (f *fixture) setCursor(t *testing.T, block uint64, hash string) {
	t.Helper()
	if _, err := f.DB.Owner.Exec(context.Background(), `update chain_cursor set last_block = $1, last_hash = $2`, block, hash); err != nil {
		t.Fatal(err)
	}
}

// requireOnePosting checks that key was posted once, of typ, debit to credit for cents.
func (f *fixture) requireOnePosting(t *testing.T, key, typ, debit, credit string, cents int64) {
	t.Helper()
	posts := f.postsWithKey(key)
	if len(posts) != 1 {
		t.Fatalf("%d postings under %s, want 1 (all postings: %v)", len(posts), key, f.Ledger.Posts())
	}
	p := posts[0]
	e := p.GetEntries()
	if p.GetType() != typ || len(e) != 2 || e[0].GetAccountCode() != debit || e[0].GetDirection() != ledgerv1.Direction_DIRECTION_DEBIT ||
		e[1].GetAccountCode() != credit || e[0].GetAmountMinor() != cents || e[1].GetAmountMinor() != cents || p.GetBusinessDate() == "" {
		t.Fatalf("posting %v, want %s: %s D / %s C %d cents with a business date", p, typ, debit, credit, cents)
	}
}

func TestScanner_DepositCreditedOnceAtTenConfirmations(t *testing.T) {
	f := setup(t)
	addr := f.customer(t, "acct-1")
	tx := f.Deposit(t, addr, 10_000_000) // one confirmation
	f.tick(t)
	d := f.DepositOf(t, tx)
	if d.Status != "detected" || d.Kind != "deposit" || d.Address != addr.Hex() {
		t.Fatalf("after one block the row is %+v, want a detected deposit to %s", d, addr.Hex())
	}
	f.Anvil.Mine(8) // nine
	f.tick(t)
	if d := f.DepositOf(t, tx); d.Status != "detected" || len(f.Ledger.Posts()) != 0 {
		t.Fatalf("at nine confirmations: %s with %d postings, want detected and none", d.Status, len(f.Ledger.Posts()))
	}
	f.Anvil.Mine(1) // ten
	f.tick(t)
	f.tick(t)
	d = f.DepositOf(t, tx)
	if d.Status != "credited" || d.BlockTime == nil {
		t.Fatalf("at ten confirmations: %+v, want credited with its block time", d)
	}
	f.requireOnePosting(t, "dep:"+ref(d), "deposit_usdc", "deposit_usdc", "customer:acct-1", 1000)
	if got := f.eventsOfType(t, "deposit.detected"); len(got) != 1 || got[0].AggregateType != "deposit" || got[0].AggregateID != ref(d) {
		t.Fatalf("deposit.detected events %+v, want one on aggregate deposit %s", got, ref(d))
	}
	confirmed := f.eventsOfType(t, "deposit.confirmed")
	if len(confirmed) != 1 || confirmed[0].AggregateID != ref(d) {
		t.Fatalf("deposit.confirmed events %+v, want one keyed %s", confirmed, ref(d))
	}
	if p := confirmed[0].Payload.(*eventsv1.DepositConfirmed); p.GetAccountId() != "acct-1" || p.GetLedgerAccountCode() != "customer:acct-1" ||
		p.GetCreditedMinor() != 1000 || p.GetDustBase() != 0 || p.GetAmountBase() != 10_000_000 {
		t.Fatalf("deposit.confirmed %v", p)
	}
	ids := map[string]bool{}
	for _, s := range f.starter.Starts() {
		if s.WorkflowIDReusePolicy != enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE {
			t.Fatalf("sweep started with %v, want REJECT_DUPLICATE", s.WorkflowIDReusePolicy)
		}
		ids[s.ID] = true
	}
	if len(ids) != 1 || !ids[sweep.IntentKey(ref(d))] {
		t.Fatalf("sweeps started %v, want only %s", ids, sweep.IntentKey(ref(d)))
	}
}

func TestScanner_SweepTransferCancelled_NotStartedAgain(t *testing.T) {
	requireSweepNotStartedAgain(t, "cancelled")
}

func TestScanner_SweepTransferUnverified_NotStartedAgain(t *testing.T) {
	requireSweepNotStartedAgain(t, "unverified")
}

// requireSweepNotStartedAgain ends a credited deposit's sweep transfer with status and checks that the scanner does
// not start that sweep again.
func requireSweepNotStartedAgain(t *testing.T, status string) {
	t.Helper()
	f := setup(t)
	tx := f.Deposit(t, f.customer(t, "acct-1"), 10_000_000)
	f.Anvil.Mine(9)
	f.tick(t)
	f.tick(t)
	d := f.DepositOf(t, tx)
	if d.Status != "credited" || len(f.starter.Starts()) == 0 {
		t.Fatalf("deposit %s with %d sweep starts, want credited and started", d.Status, len(f.starter.Starts()))
	}
	if _, err := f.DB.Owner.Exec(context.Background(), `insert into transfers
		(intent_key, kind, from_address, to_address, amount_base, nonce, call_to, call_data, gas_limit, status, created_at, updated_at)
		values ($1, 'sweep', $2, $3, 1, 0, $3, '', 1, $4, now(), now())`,
		sweep.IntentKey(ref(d)), d.Address, f.Treasury.Hex(), status); err != nil {
		t.Fatal(err)
	}
	before := len(f.starter.Starts())
	f.tick(t)
	if after := len(f.starter.Starts()); after != before {
		t.Fatalf("%d sweep starts after the transfer ended %s, want %d (no new start)", after, status, before)
	}
}

func TestScanner_DuplicateLog_OnePosting(t *testing.T) {
	f := setup(t)
	addr := f.customer(t, "acct-1")
	before, err := f.Chain.BlockHeader(context.Background(), f.head(t))
	if err != nil {
		t.Fatal(err)
	}
	tx := f.Deposit(t, addr, 10_000_000)
	f.tick(t)
	// An overlapping poll: the cursor goes back before the deposit, with a valid hash, and the log is read again.
	f.setCursor(t, before.Number.Uint64(), before.Hash().Hex())
	f.tick(t)
	f.Anvil.Mine(9)
	f.tick(t)
	f.setCursor(t, before.Number.Uint64(), before.Hash().Hex())
	f.tick(t)
	if n := len(f.Deposits(t)); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
	d := f.DepositOf(t, tx)
	f.requireOnePosting(t, "dep:"+ref(d), "deposit_usdc", "deposit_usdc", "customer:acct-1", 1000)
	if n := len(f.eventsOfType(t, "deposit.detected")); n != 1 {
		t.Fatalf("%d deposit.detected, want 1", n)
	}
}

func (f *fixture) head(t *testing.T) uint64 {
	t.Helper()
	h, err := f.Chain.Head(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestScanner_RescanSameBlocks_NoNewCredit(t *testing.T) {
	f := setup(t)
	addr := f.customer(t, "acct-1")
	tx := f.Deposit(t, addr, 10_000_000)
	f.Anvil.Mine(9)
	f.tick(t)
	d := f.DepositOf(t, tx)
	key := "dep:" + ref(d)
	if d.Status != "credited" || f.Ledger.Calls(key) != 1 {
		t.Fatalf("%s with %d calls, want credited after one", d.Status, f.Ledger.Calls(key))
	}
	// A cursor hash that is not canonical makes the scanner step back over the deposit's block.
	f.setCursor(t, f.head(t), "0xnot-canonical")
	f.tick(t)
	f.tick(t)
	if d := f.DepositOf(t, tx); d.Status != "credited" || f.Ledger.Calls(key) != 1 || len(f.Ledger.Posts()) != 1 {
		t.Fatalf("after the rescan: %s, %d calls, %d postings; want credited, 1, 1", d.Status, f.Ledger.Calls(key), len(f.Ledger.Posts()))
	}
	var last uint64
	if err := f.DB.Owner.QueryRow(context.Background(), `select last_block from chain_cursor`).Scan(&last); err != nil || last != f.head(t) {
		t.Fatalf("cursor at %d (%v), want back at the head %d", last, err, f.head(t))
	}
}

func TestScanner_ReorgBeforeTen_Orphaned_NothingCredited(t *testing.T) {
	f := setup(t)
	addr := f.customer(t, "acct-1")
	tx := f.Deposit(t, addr, 10_000_000)
	f.Anvil.Mine(2)
	f.tick(t)
	f.Anvil.Reorg(3) // the deposit's block and the two after it
	f.Anvil.Mine(10)
	f.tick(t)
	f.tick(t)
	if d := f.DepositOf(t, tx); d.Status != "orphaned" {
		t.Fatalf("after the reorg the row is %s, want orphaned", d.Status)
	}
	if n := len(f.Ledger.Posts()); n != 0 {
		t.Fatalf("%d postings, want none", n)
	}
	if n := len(f.eventsOfType(t, "deposit.confirmed")); n != 0 {
		t.Fatalf("%d deposit.confirmed, want none", n)
	}
	if n := len(f.starter.Starts()); n != 0 {
		t.Fatalf("%d sweeps started, want none", n)
	}
}

func TestScanner_SameLogMinedAgainAfterReorg_CreditedOnce(t *testing.T) {
	f := setup(t)
	addr := f.customer(t, "acct-1")
	tx := f.Deposit(t, addr, 10_000_000)
	f.tick(t)
	mined, _, err := f.Anvil.Client.TransactionByHash(context.Background(), tx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := mined.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	f.Anvil.Reorg(1)
	f.tick(t)
	if d := f.DepositOf(t, tx); d.Status != "orphaned" {
		t.Fatalf("after the reorg the row is %s, want orphaned", d.Status)
	}
	if err := f.Chain.Send(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	f.Anvil.Mine(1)
	f.tick(t)
	if d := f.DepositOf(t, tx); d.Status != "detected" {
		t.Fatalf("mined again, the row is %s, want detected again", d.Status)
	}
	f.Anvil.Mine(9)
	f.tick(t)
	f.tick(t)
	d := f.DepositOf(t, tx)
	if d.Status != "credited" {
		t.Fatalf("row %s, want credited", d.Status)
	}
	f.requireOnePosting(t, "dep:"+ref(d), "deposit_usdc", "deposit_usdc", "customer:acct-1", 1000)
	if n := len(f.Ledger.Posts()); n != 1 {
		t.Fatalf("%d postings, want 1", n)
	}
}

func TestScanner_SubCentDust_StoredOnRow(t *testing.T) {
	f := setup(t)
	addr := f.customer(t, "acct-1")
	tx := f.Deposit(t, addr, 10_004_999)
	f.Anvil.Mine(9)
	f.tick(t)
	d := f.DepositOf(t, tx)
	if d.Status != "credited" || d.AmountBase != 10_004_999 || d.CreditedMinor != 1000 || d.DustBase != 4999 {
		t.Fatalf("row %+v, want credited 1000 cents with 4999 dust", d)
	}
	f.requireOnePosting(t, "dep:"+ref(d), "deposit_usdc", "deposit_usdc", "customer:acct-1", 1000)
}

func TestScanner_UnderOneCent_NotPostedNotSwept(t *testing.T) {
	f := setup(t)
	addr := f.customer(t, "acct-1")
	tx := f.Deposit(t, addr, 4_000)
	f.Anvil.Mine(9)
	f.tick(t)
	f.tick(t)
	d := f.DepositOf(t, tx)
	if d.Status != "dust" || d.CreditedMinor != 0 || d.DustBase != 4_000 {
		t.Fatalf("row %+v, want dust with 4000 dust base", d)
	}
	if n := len(f.Ledger.Posts()); n != 0 {
		t.Fatalf("%d postings, want none (the ledger refuses zero)", n)
	}
	if n := len(f.starter.Starts()); n != 0 {
		t.Fatalf("%d sweeps started, want none", n)
	}
	confirmed := f.eventsOfType(t, "deposit.confirmed")
	if len(confirmed) != 1 {
		t.Fatalf("%d deposit.confirmed, want 1", len(confirmed))
	}
	if p := confirmed[0].Payload.(*eventsv1.DepositConfirmed); p.GetCreditedMinor() != 0 || p.GetDustBase() != 4_000 {
		t.Fatalf("deposit.confirmed %v, want credited 0 and dust 4000", p)
	}
}

func TestScanner_UnknownSenderToTreasury_Suspense(t *testing.T) {
	f := setup(t)
	from := stranger(t)
	f.Deposit(t, from, 2_500_000) // a mint to an address that is not ours: not recorded
	tx := f.SendToken(t, from, f.Treasury, 2_500_000)
	f.Anvil.Mine(9)
	f.tick(t)
	f.tick(t)
	if n := len(f.Deposits(t)); n != 1 {
		t.Fatalf("%d rows, want only the transfer to treasury", n)
	}
	d := f.DepositOf(t, tx)
	if d.Kind != "suspense_in" || d.Status != "credited" || d.Sender != from.Hex() {
		t.Fatalf("row %+v, want a credited suspense_in from %s", d, from.Hex())
	}
	f.requireOnePosting(t, "sus:"+ref(d), "suspense_in", "treasury_usdc", "suspense", 250)
	if n := len(f.Events(t)); n != 0 {
		t.Fatalf("%d events, want none: deposit events are for customer deposits", n)
	}
}

func TestScanner_MintToTreasury_PostsCapitalOnce(t *testing.T) {
	f := setup(t)
	tx := f.Deposit(t, f.Treasury, 5_000_000_000)
	f.Anvil.Mine(9)
	f.tick(t)
	f.tick(t)
	f.Anvil.Mine(1)
	f.tick(t)
	d := f.DepositOf(t, tx)
	if d.Kind != "capital" || d.Status != "credited" {
		t.Fatalf("row %+v, want credited capital", d)
	}
	f.requireOnePosting(t, "cap:"+ref(d), "capital", "treasury_usdc", "equity_capital", 500_000)
	if n := len(f.Ledger.Posts()); n != 1 {
		t.Fatalf("%d postings, want 1", n)
	}
}

func TestScanner_UnknownCustomer_RetriedNotStuck(t *testing.T) {
	f := setup(t)
	noAccount := f.DepositAddress(t, "acct-new")
	known := f.customer(t, "acct-1")
	txNew := f.Deposit(t, noAccount, 1_000_000)
	txKnown := f.Deposit(t, known, 2_000_000)
	f.Anvil.Mine(9)
	f.tick(t)
	dNew, dKnown := f.DepositOf(t, txNew), f.DepositOf(t, txKnown)
	if dNew.Status != "confirmed" || dKnown.Status != "credited" {
		t.Fatalf("statuses %s and %s, want the unknown customer's confirmed and the other credited on the same tick", dNew.Status, dKnown.Status)
	}
	f.tick(t)
	if calls := f.Ledger.Calls("dep:" + ref(dNew)); calls != 2 {
		t.Fatalf("%d posting calls for the unknown customer, want one per tick (2)", calls)
	}
	f.Ledger.AddAccount("customer:acct-new")
	f.tick(t)
	if d := f.DepositOf(t, txNew); d.Status != "credited" {
		t.Fatalf("after the account opened: %s, want credited", d.Status)
	}
	f.requireOnePosting(t, "dep:"+ref(dNew), "deposit_usdc", "deposit_usdc", "customer:acct-new", 100)
}
