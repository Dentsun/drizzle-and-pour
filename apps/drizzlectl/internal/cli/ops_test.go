package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
)

const treasuryAddress = "0x00000000000000000000000000000000000000a1"

type treasuryFake struct {
	mu       sync.Mutex
	deposits []*treasuryv1.GetDepositAddressRequest
	balances int
	faults   []*treasuryv1.SetRampProviderFaultsRequest
	err      error
}

func (f *treasuryFake) SetRampProviderFaults(_ context.Context, in *treasuryv1.SetRampProviderFaultsRequest, _ ...grpc.CallOption) (*treasuryv1.SetRampProviderFaultsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faults = append(f.faults, in)
	if f.err != nil {
		return nil, f.err
	}
	return &treasuryv1.SetRampProviderFaultsResponse{DelayMs: in.GetDelayMs(), FailNext: in.GetFailNext()}, nil
}

func (f *treasuryFake) GetDepositAddress(_ context.Context, in *treasuryv1.GetDepositAddressRequest, _ ...grpc.CallOption) (*treasuryv1.GetDepositAddressResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deposits = append(f.deposits, in)
	if f.err != nil {
		return nil, f.err
	}
	return &treasuryv1.GetDepositAddressResponse{AccountId: in.GetAccountId(), Address: "0x00000000000000000000000000000000000000d1", LedgerAccountCode: "customer:" + in.GetAccountId()}, nil
}

func (f *treasuryFake) GetOnChainBalances(context.Context, *treasuryv1.GetOnChainBalancesRequest, ...grpc.CallOption) (*treasuryv1.GetOnChainBalancesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balances++
	if f.err != nil {
		return nil, f.err
	}
	return &treasuryv1.GetOnChainBalancesResponse{
		BlockNumber: 42, TreasuryAddress: treasuryAddress, TreasuryBase: 10_004_999, DepositAddressesBase: 4_999, DustBase: 4_999,
		Pending: []*treasuryv1.Pending{{Kind: "sweep", Ref: "0xabc:0", AmountBase: 1_000_000}},
	}, nil
}

type pourOpsFake struct {
	mu        sync.Mutex
	resumed   []string
	intentKey string // the batch's transfer_intent_key GetBatch answers
	retries   []*pourv1.RetrySettlementRequest
	resolves  []*pourv1.ResolveUnverifiedRequest
	err       error
}

func (f *pourOpsFake) GetBatch(_ context.Context, in *pourv1.GetBatchRequest, _ ...grpc.CallOption) (*pourv1.GetBatchResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &pourv1.GetBatchResponse{Batch: &pourv1.Batch{BusinessDate: in.GetBusinessDate(), Status: "blocked", BlockReason: "transfer_failed",
		TransferIntentKey: f.intentKey}}, nil
}

func (f *pourOpsFake) RetrySettlement(_ context.Context, in *pourv1.RetrySettlementRequest, _ ...grpc.CallOption) (*pourv1.RetrySettlementResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retries = append(f.retries, in)
	if f.err != nil {
		return nil, f.err
	}
	n := in.GetIdempotencyKey()[strings.LastIndex(in.GetIdempotencyKey(), ":")+1:]
	return &pourv1.RetrySettlementResponse{Batch: &pourv1.Batch{BusinessDate: in.GetBusinessDate(), Status: "settling",
		TransferIntentKey: "settlement:" + in.GetBusinessDate() + ":" + n}}, nil
}

func (f *pourOpsFake) ResolveUnverified(_ context.Context, in *pourv1.ResolveUnverifiedRequest, _ ...grpc.CallOption) (*pourv1.ResolveUnverifiedResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolves = append(f.resolves, in)
	if f.err != nil {
		return nil, f.err
	}
	key := "settlement:" + in.GetBusinessDate()
	return &pourv1.ResolveUnverifiedResponse{
		Batch:          &pourv1.Batch{BusinessDate: in.GetBusinessDate(), Status: "blocked", BlockReason: "transfer_unverified", TransferIntentKey: key},
		TransferStatus: "cancelling", CancelIntentKey: "cancel:" + key,
	}, nil
}

func (f *pourOpsFake) ResumeDay(_ context.Context, in *pourv1.ResumeDayRequest, _ ...grpc.CallOption) (*pourv1.ResumeDayResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumed = append(f.resumed, in.GetBusinessDate())
	if f.err != nil {
		return nil, f.err
	}
	return &pourv1.ResumeDayResponse{Batch: &pourv1.Batch{BusinessDate: in.GetBusinessDate(), Status: "blocked", BlockReason: "liquidity_shortfall"}}, nil
}

type reconFake struct {
	mu       sync.Mutex
	lists    []*reconv1.ListExceptionsRequest
	resolved []*reconv1.ResolveExceptionRequest
	err      error
}

func (f *reconFake) ListExceptions(_ context.Context, in *reconv1.ListExceptionsRequest, _ ...grpc.CallOption) (*reconv1.ListExceptionsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = append(f.lists, in)
	if f.err != nil {
		return nil, f.err
	}
	return &reconv1.ListExceptionsResponse{Exceptions: []*reconv1.Exception{
		{Id: "ex-1", BusinessDate: "2026-12-06", Type: "liquidity_shortfall", Status: "open", Detail: "short by 5000"},
		{Id: "ex-2", BusinessDate: "2026-12-06", Type: "asset_break", Ref: "treasury", Status: "open", Detail: "ledger above chain"},
	}}, nil
}

func (f *reconFake) ResolveException(_ context.Context, in *reconv1.ResolveExceptionRequest, _ ...grpc.CallOption) (*reconv1.ResolveExceptionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolved = append(f.resolved, in)
	if f.err != nil {
		return nil, f.err
	}
	return &reconv1.ResolveExceptionResponse{Exception: &reconv1.Exception{Id: in.GetId(), Status: "resolved", Note: in.GetNote()}}, nil
}

func TestDepositAddress_PrintsAddress(t *testing.T) {
	e := newEnv(t)
	e.treasury = &treasuryFake{}
	if code := e.run("deposit-address", "--account", "acct-1"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if !strings.Contains(e.out.String(), "address 0x00000000000000000000000000000000000000d1") {
		t.Errorf("stdout %q, want the address", e.out.String())
	}
	if got := e.treasury.deposits; len(got) != 1 || got[0].GetAccountId() != "acct-1" {
		t.Errorf("requests %v, want one for acct-1", got)
	}
	if e.dialedOps["treasury"] != "127.0.0.1:9131" {
		t.Errorf("dialed %q, want the default treasury target", e.dialedOps["treasury"])
	}
}

func TestDepositAddress_TargetFromEnvAndAccountRequired(t *testing.T) {
	e := newEnv(t)
	e.treasury = &treasuryFake{}
	e.vars["DRIZZLE_TREASURY_TARGET"] = "treasury:9131"
	if code := e.run("deposit-address", "--account", "a"); code != 0 || e.dialedOps["treasury"] != "treasury:9131" {
		t.Errorf("exit %d, dialed %q, want the env target", code, e.dialedOps["treasury"])
	}
	if code := e.run("deposit-address"); code != 2 {
		t.Errorf("exit %d without --account, want 2", code)
	}
}

func TestTreasuryBalances_PrintsAddressBalancesAndDust(t *testing.T) {
	e := newEnv(t)
	e.treasury = &treasuryFake{}
	if code := e.run("treasury", "balances"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	for _, want := range []string{
		"treasury_address " + treasuryAddress, "block_number 42", "treasury_base 10004999", "treasury_usdc 10.004999",
		"deposit_addresses_base 4999", "dust_base 4999", "pending sweep 0xabc:0 1000000",
	} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("stdout %q misses %q", e.out.String(), want)
		}
	}
}

func TestTreasuryRampFaults_SendsBothSwitchesAndPrintsTheHeldState(t *testing.T) {
	e := newEnv(t)
	e.treasury = &treasuryFake{}
	if code := e.run("treasury", "ramp-faults", "--delay-ms", "1500", "--fail-next", "3"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if got := e.treasury.faults; len(got) != 1 || got[0].GetDelayMs() != 1500 || got[0].GetFailNext() != 3 {
		t.Fatalf("requests %v, want one with delay 1500 and fail-next 3", got)
	}
	if !strings.Contains(e.out.String(), "delay_ms 1500\nfail_next 3\n") {
		t.Errorf("stdout %q, want the held state", e.out.String())
	}
	// Replace semantics: no flags turns both switches off.
	if code := e.run("treasury", "ramp-faults"); code != 0 || e.treasury.faults[1].GetDelayMs() != 0 || e.treasury.faults[1].GetFailNext() != 0 {
		t.Fatalf("exit %d, request %v, want both switches off", code, e.treasury.faults[1])
	}
	if code := e.run("treasury", "ramp-faults", "--fail-next", "-1"); code != 2 || len(e.treasury.faults) != 2 {
		t.Fatalf("exit %d with a negative count, %d requests: want 2 and nothing sent", code, len(e.treasury.faults))
	}
}

func TestTreasury_UnknownSubcommandPrintsUsage(t *testing.T) {
	e := newEnv(t)
	if code := e.run("treasury", "nope"); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
}

// chainRPC is a JSON-RPC node that reports a chain ID and records which methods were called.
func chainRPC(t *testing.T, chainID string) (url string, methods func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		seen = append(seen, req.Method)
		mu.Unlock()
		result := `"0x0"`
		if req.Method == "eth_chainId" {
			result = `"` + chainID + `"`
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func TestTopUp_RefusesNonLocalChain(t *testing.T) {
	e := newEnv(t)
	e.treasury = &treasuryFake{}
	url, methods := chainRPC(t, "0x14a34") // Base Sepolia, 84532
	e.vars["DRIZZLE_CHAIN_RPC_URL"] = url
	if code := e.run("treasury", "topup", "--amount", "500.00"); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(e.err.String(), "send from a capital-source wallet") {
		t.Errorf("stderr %q, want the capital-source hint", e.err.String())
	}
	for _, m := range methods() {
		if m != "eth_chainId" {
			t.Errorf("a refused top-up called %s", m)
		}
	}
}

func TestTopUp_RefusesBadAmountBeforeAnyCall(t *testing.T) {
	e := newEnv(t)
	e.treasury = &treasuryFake{}
	url, methods := chainRPC(t, "0x7a69")
	e.vars["DRIZZLE_CHAIN_RPC_URL"] = url
	for _, amount := range []string{"0", "0.00", "-5", "1.005", "abc", ""} {
		if code := e.run("treasury", "topup", "--amount", amount); code != 2 {
			t.Errorf("amount %q: exit %d, want 2", amount, code)
		}
	}
	if code := e.run("treasury", "topup"); code != 2 {
		t.Errorf("no --amount: exit %d, want 2", code)
	}
	if len(methods()) != 0 || e.treasury.balances != 0 {
		t.Errorf("a refused amount reached the chain (%v) or treasury (%d)", methods(), e.treasury.balances)
	}
}

func TestResumeDay_SendsDate(t *testing.T) {
	e := newEnv(t)
	e.pourOps = &pourOpsFake{}
	if code := e.run("resume-day", "--date", "2026-12-06"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if got := e.pourOps.resumed; len(got) != 1 || got[0] != "2026-12-06" {
		t.Errorf("resumed %v, want [2026-12-06]", got)
	}
	if !strings.Contains(e.out.String(), "business_date 2026-12-06 status blocked block_reason liquidity_shortfall") {
		t.Errorf("stdout %q, want the batch as it stands", e.out.String())
	}
	if e.dialedOps["pour"] != "127.0.0.1:9121" {
		t.Errorf("dialed %q, want the pour target", e.dialedOps["pour"])
	}
}

func TestResumeDay_RefusesBadDateBeforeAnyCall(t *testing.T) {
	e := newEnv(t)
	e.pourOps = &pourOpsFake{}
	for _, args := range [][]string{{"resume-day"}, {"resume-day", "--date", "yesterday"}, {"resume-day", "--date", "2026-13-01"}} {
		if code := e.run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if len(e.pourOps.resumed) != 0 {
		t.Errorf("resumed %v, want none", e.pourOps.resumed)
	}
}

func TestResumeDay_ShowsPoursRefusal(t *testing.T) {
	e := newEnv(t)
	e.pourOps = &pourOpsFake{err: status.Error(codes.FailedPrecondition, "batch is not blocked")}
	if code := e.run("resume-day", "--date", "2026-12-06"); code != 1 || !strings.Contains(e.err.String(), "batch is not blocked") {
		t.Errorf("exit %d, stderr %q, want exit 1 and pour's reason", code, e.err.String())
	}
}

func TestRetrySettlement_SendsNextRetryKey(t *testing.T) {
	for _, tc := range []struct{ current, wantKey, wantIntent string }{
		{"settlement:2026-12-06", "retry:2026-12-06:2", "settlement:2026-12-06:2"},
		{"settlement:2026-12-06:2", "retry:2026-12-06:3", "settlement:2026-12-06:3"},
	} {
		e := newEnv(t)
		e.pourOps = &pourOpsFake{intentKey: tc.current}
		if code := e.run("retry-settlement", "--date", "2026-12-06", "--note", "reverted; paid again"); code != 0 {
			t.Fatalf("exit %d: %s", code, e.err.String())
		}
		got := e.pourOps.retries
		if len(got) != 1 || got[0].GetIdempotencyKey() != tc.wantKey || got[0].GetBusinessDate() != "2026-12-06" || got[0].GetNote() != "reverted; paid again" {
			t.Errorf("after %s: requests %v, want one with key %s and the note", tc.current, got, tc.wantKey)
		}
		if want := "business_date 2026-12-06 status settling transfer_intent_key " + tc.wantIntent; !strings.Contains(e.out.String(), want) {
			t.Errorf("stdout %q, want %q", e.out.String(), want)
		}
	}
}

func TestRetrySettlement_NoteRequired(t *testing.T) {
	e := newEnv(t)
	e.pourOps = &pourOpsFake{intentKey: "settlement:2026-12-06"}
	for _, args := range [][]string{{"retry-settlement", "--date", "2026-12-06"}, {"retry-settlement", "--date", "2026-12-06", "--note", " "},
		{"retry-settlement", "--note", "x"}, {"retry-settlement", "--date", "2026-13-01", "--note", "x"}} {
		if code := e.run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if len(e.pourOps.retries) != 0 {
		t.Errorf("retries %v, want none", e.pourOps.retries)
	}
}

func TestResolveUnverified_SendsKeyFromNote(t *testing.T) {
	e := newEnv(t)
	e.pourOps = &pourOpsFake{}
	const note = "no receipt on the explorer"
	if code := e.run("resolve-unverified", "--date", "2026-12-06", "--note", note); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	got := e.pourOps.resolves
	if want := "resolve-unverified:2026-12-06:" + sha256sum(note); len(got) != 1 || got[0].GetIdempotencyKey() != want || got[0].GetNote() != note {
		t.Errorf("requests %v, want one with key %s and the note", got, want)
	}
	want := "business_date 2026-12-06 status blocked block_reason transfer_unverified transfer_status cancelling cancel_intent_key cancel:settlement:2026-12-06"
	if !strings.Contains(e.out.String(), want) {
		t.Errorf("stdout %q, want %q", e.out.String(), want)
	}
	if code := e.run("resolve-unverified", "--date", "2026-12-06"); code != 2 {
		t.Errorf("exit %d without --note, want 2", code)
	}
}

func TestResolveUnverified_ShowsPoursRefusal(t *testing.T) {
	e := newEnv(t)
	e.pourOps = &pourOpsFake{err: status.Error(codes.FailedPrecondition, "still_pending: a hash is mined but not final")}
	if code := e.run("resolve-unverified", "--date", "2026-12-06", "--note", "n"); code != 1 || !strings.Contains(e.err.String(), "still_pending") {
		t.Errorf("exit %d, stderr %q, want exit 1 and pour's reason", code, e.err.String())
	}
}

func TestResolve_NoteRequired(t *testing.T) {
	e := newEnv(t)
	e.recon = &reconFake{}
	for _, args := range [][]string{{"resolve", "--id", "ex-1"}, {"resolve", "--id", "ex-1", "--note", "  "}, {"resolve", "--note", "fixed"}} {
		if code := e.run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if len(e.recon.resolved) != 0 {
		t.Errorf("resolved %v, want none", e.recon.resolved)
	}
}

func TestResolve_SendsIDNoteAndAKeyFromTheInput(t *testing.T) {
	e := newEnv(t)
	e.recon = &reconFake{}
	if code := e.run("resolve", "--id", "ex-1", "--note", "topped up by hand"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	got := e.recon.resolved[0]
	if got.GetId() != "ex-1" || got.GetNote() != "topped up by hand" || !strings.HasPrefix(got.GetIdempotencyKey(), "resolve:ex-1:") {
		t.Errorf("request %v, want id, note and a resolve:ex-1:<hash> key", got)
	}
	if e.dialedOps["recon"] != "127.0.0.1:9151" || !strings.Contains(e.out.String(), "status resolved") {
		t.Errorf("dialed %q, stdout %q", e.dialedOps["recon"], e.out.String())
	}
}

// A person who repeats the command, or two who run it at once, send the same key, so recon stores one resolution.
func TestResolve_SameInput_SameKey_DuplicateAndConcurrent(t *testing.T) {
	e := newEnv(t)
	e.recon = &reconFake{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out, errb strings.Builder
			d := e.deps(&out, &errb)
			if code := Run(context.Background(), []string{"resolve", "--id", "ex-1", "--note", "same"}, d); code != 0 {
				t.Errorf("exit %d: %s", code, errb.String())
			}
		}()
	}
	wg.Wait()
	e.run("resolve", "--id", "ex-1", "--note", "other")
	keys := map[string]int{}
	for _, r := range e.recon.resolved {
		keys[r.GetIdempotencyKey()]++
	}
	if len(e.recon.resolved) != 9 || len(keys) != 2 {
		t.Errorf("%d requests with keys %v, want 9 requests and 2 keys (one per distinct note)", len(e.recon.resolved), keys)
	}
}

func TestExceptions_OpenFilter(t *testing.T) {
	e := newEnv(t)
	e.recon = &reconFake{}
	if code := e.run("exceptions", "--date", "2026-12-06", "--open"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if code := e.run("exceptions"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.err.String())
	}
	if got := e.recon.lists; len(got) != 2 ||
		got[0].GetStatus() != "open" || got[0].GetBusinessDate() != "2026-12-06" ||
		got[1].GetStatus() != "" || got[1].GetBusinessDate() != "" {
		t.Errorf("requests %v, want the first filtered to open on the date and the second unfiltered", got)
	}
	if !strings.Contains(e.out.String(), "ex-1 2026-12-06 liquidity_shortfall open") || !strings.Contains(e.out.String(), "exceptions 2") {
		t.Errorf("stdout %q, want one line per exception and a count", e.out.String())
	}
}

func TestExceptions_RefusesBadDateBeforeAnyCall(t *testing.T) {
	e := newEnv(t)
	e.recon = &reconFake{}
	if code := e.run("exceptions", "--date", "6 Dec"); code != 2 || len(e.recon.lists) != 0 {
		t.Errorf("exit %d with %d calls, want 2 and none", code, len(e.recon.lists))
	}
}
