package pourtest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
)

// FakePolicy is a policy client that resolves the cards added to it. Any other method panics.
type FakePolicy struct {
	policyv1.PolicyServiceClient

	mu    sync.Mutex
	cards map[string]*policyv1.ResolveCardResponse
	calls int
}

// NewFakePolicy returns a FakePolicy that knows no card.
func NewFakePolicy() *FakePolicy {
	return &FakePolicy{cards: map[string]*policyv1.ResolveCardResponse{}}
}

// AddCard makes ResolveCard answer panHMAC with the two account IDs.
func (f *FakePolicy) AddCard(panHMAC []byte, accountID, ledgerAccountID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cards[string(panHMAC)] = &policyv1.ResolveCardResponse{AccountId: accountID, LedgerAccountId: ledgerAccountID}
}

// ResolveCard answers an added card, and an unknown one as policy does: NotFound with REASON_CARD_NOT_FOUND.
func (f *FakePolicy) ResolveCard(_ context.Context, in *policyv1.ResolveCardRequest, _ ...grpc.CallOption) (*policyv1.ResolveCardResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if r, ok := f.cards[string(in.GetPanHmac())]; ok {
		return proto.Clone(r).(*policyv1.ResolveCardResponse), nil
	}
	s, err := status.New(codes.NotFound, "card not found").WithDetails(&policyv1.PolicyError{Reason: commonv1.Reason_REASON_CARD_NOT_FOUND})
	if err != nil {
		return nil, err
	}
	return nil, s.Err()
}

// Calls is how many ResolveCard calls were made.
func (f *FakePolicy) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type captureScript struct {
	kind ledgerv1.MatchKind
	hold *ledgerv1.Hold
}

// FakeLedger is a ledger client for pour's posting and expiry. It scripts CaptureHold replies instead of matching
// holds, keeps no balances and checks no funds: the first call under a key creates a transaction and stores the reply,
// and a repeated key returns the stored reply, as the ledger does. A hold added with AddHold is the one exception to the
// scripts: ExpireHolds expires it at its expiry, and a capture of an expired one is LATE. Any method it does not
// implement panics.
type FakeLedger struct {
	ledgerv1.LedgerServiceClient

	mu       sync.Mutex
	accounts map[string]string
	scripts  map[string]captureScript
	replies  map[string]proto.Message
	effects  map[string]int
	loseOnce map[string]bool
	captures []*ledgerv1.CaptureHoldRequest
	posts    []*ledgerv1.PostTransactionRequest
	balances []*ledgerv1.GetBalanceRequest
	holds    map[string]*ledgerv1.Hold
	expiries []time.Time
}

// NewFakeLedger returns a FakeLedger with no accounts and no scripts.
func NewFakeLedger() *FakeLedger {
	return &FakeLedger{
		accounts: map[string]string{}, scripts: map[string]captureScript{}, replies: map[string]proto.Message{},
		effects: map[string]int{}, loseOnce: map[string]bool{}, holds: map[string]*ledgerv1.Hold{},
	}
}

// AddAccount makes GetBalance answer the account ID with its code.
func (f *FakeLedger) AddAccount(id, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[id] = code
}

// Reply scripts the CaptureHold reply for a lifecycle. Unscripted, the reply is FORCE_POST with no hold, as the ledger
// answers when it holds nothing for the lifecycle.
func (f *FakeLedger) Reply(lifecycleID string, kind ledgerv1.MatchKind, hold *ledgerv1.Hold) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[lifecycleID] = captureScript{kind: kind, hold: hold}
}

// AddHold puts an active hold for the lifecycle that the ledger expires once an ExpireHolds cut-off reaches expiresAt.
func (f *FakeLedger) AddHold(lifecycleID string, expiresAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holds[lifecycleID] = &ledgerv1.Hold{
		Id: uuid.NewString(), LifecycleId: lifecycleID, Status: ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE, ExpiresAt: timestamppb.New(expiresAt),
	}
}

// HoldStatus is the status of the lifecycle's hold added with AddHold.
func (f *FakeLedger) HoldStatus(lifecycleID string) ledgerv1.HoldStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.holds[lifecycleID].GetStatus()
}

// ExpireCutOffs is the as_of of every ExpireHolds call received, repeats included.
func (f *FakeLedger) ExpireCutOffs() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.expiries...)
}

// ExpireHolds expires the active holds whose expiry is at or before as_of and returns them, as the ledger does.
func (f *FakeLedger) ExpireHolds(_ context.Context, in *ledgerv1.ExpireHoldsRequest, _ ...grpc.CallOption) (*ledgerv1.ExpireHoldsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	asOf := in.GetAsOf().AsTime()
	f.expiries = append(f.expiries, asOf)
	resp := &ledgerv1.ExpireHoldsResponse{}
	for _, h := range f.holds {
		if h.GetStatus() == ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE && !h.GetExpiresAt().AsTime().After(asOf) {
			h.Status = ledgerv1.HoldStatus_HOLD_STATUS_EXPIRED
			resp.Holds = append(resp.Holds, proto.Clone(h).(*ledgerv1.Hold))
		}
	}
	return resp, nil
}

// LoseReplyOnce makes the first call under key store its effect, then fail with Unavailable: a reply lost after the
// ledger committed.
func (f *FakeLedger) LoseReplyOnce(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loseOnce[key] = true
}

// GetBalance answers an added account with its code, and any other ID with NotFound.
func (f *FakeLedger) GetBalance(_ context.Context, in *ledgerv1.GetBalanceRequest, _ ...grpc.CallOption) (*ledgerv1.GetBalanceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balances = append(f.balances, proto.Clone(in).(*ledgerv1.GetBalanceRequest))
	code, ok := f.accounts[in.GetAccountId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "account not found")
	}
	return &ledgerv1.GetBalanceResponse{Balance: &ledgerv1.Balance{AccountId: in.GetAccountId(), AccountCode: code, Currency: "USD"}}, nil
}

// CaptureHold answers with the lifecycle's script and a new clearing transaction, or replays the key's stored reply.
func (f *FakeLedger) CaptureHold(_ context.Context, in *ledgerv1.CaptureHoldRequest, _ ...grpc.CallOption) (*ledgerv1.CaptureHoldResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captures = append(f.captures, proto.Clone(in).(*ledgerv1.CaptureHoldRequest))
	r, err := f.once(in.GetIdempotencyKey(), func() proto.Message {
		s, ok := f.scripts[in.GetLifecycleId()]
		if !ok {
			s.kind = ledgerv1.MatchKind_MATCH_KIND_FORCE_POST
		}
		if h, held := f.holds[in.GetLifecycleId()]; held {
			s = captureScript{kind: ledgerv1.MatchKind_MATCH_KIND_LATE, hold: proto.Clone(h).(*ledgerv1.Hold)}
			if h.GetStatus() == ledgerv1.HoldStatus_HOLD_STATUS_ACTIVE {
				h.Status, h.CapturedMinor = ledgerv1.HoldStatus_HOLD_STATUS_CAPTURED, in.GetAmount().GetAmountMinor()
				s = captureScript{kind: ledgerv1.MatchKind_MATCH_KIND_MATCHED, hold: proto.Clone(h).(*ledgerv1.Hold)}
			}
		}
		tx := &ledgerv1.Transaction{Id: uuid.NewString(), IdempotencyKey: in.GetIdempotencyKey(), Type: "clearing", BusinessDate: in.GetBusinessDate()}
		return &ledgerv1.CaptureHoldResponse{Transaction: tx, Hold: s.hold, MatchKind: s.kind}
	})
	if err != nil {
		return nil, err
	}
	return r.(*ledgerv1.CaptureHoldResponse), nil
}

// PostTransaction creates a transaction with the request's entries, or replays the key's stored reply whatever the body.
func (f *FakeLedger) PostTransaction(_ context.Context, in *ledgerv1.PostTransactionRequest, _ ...grpc.CallOption) (*ledgerv1.PostTransactionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, proto.Clone(in).(*ledgerv1.PostTransactionRequest))
	r, err := f.once(in.GetIdempotencyKey(), func() proto.Message {
		return &ledgerv1.PostTransactionResponse{Transaction: &ledgerv1.Transaction{
			Id: uuid.NewString(), IdempotencyKey: in.GetIdempotencyKey(), Type: in.GetType(), BusinessDate: in.GetBusinessDate(),
			Entries: in.GetEntries(), Reference: in.GetReference(),
		}}
	})
	if err != nil {
		return nil, err
	}
	return r.(*ledgerv1.PostTransactionResponse), nil
}

// once runs create the first time key is seen and stores its reply; f.mu must be held.
func (f *FakeLedger) once(key string, create func() proto.Message) (proto.Message, error) {
	r, ok := f.replies[key]
	if !ok {
		r = create()
		f.replies[key] = r
		f.effects[key]++
	}
	if f.loseOnce[key] {
		delete(f.loseOnce, key)
		return nil, status.Error(codes.Unavailable, "reply lost")
	}
	return proto.Clone(r), nil
}

// Captures is every CaptureHold request received, repeats included.
func (f *FakeLedger) Captures() []*ledgerv1.CaptureHoldRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*ledgerv1.CaptureHoldRequest(nil), f.captures...)
}

// Posts is every PostTransaction request received, repeats included.
func (f *FakeLedger) Posts() []*ledgerv1.PostTransactionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*ledgerv1.PostTransactionRequest(nil), f.posts...)
}

// Balances is every GetBalance request received, repeats included.
func (f *FakeLedger) Balances() []*ledgerv1.GetBalanceRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*ledgerv1.GetBalanceRequest(nil), f.balances...)
}

// Effects is how many transactions were created under key: 1 for a posted record, however many calls carried it.
func (f *FakeLedger) Effects(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.effects[key]
}

// TxID is the ID of the transaction created under key, or "" when none was.
func (f *FakeLedger) TxID(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r := f.replies[key].(type) {
	case *ledgerv1.CaptureHoldResponse:
		return r.GetTransaction().GetId()
	case *ledgerv1.PostTransactionResponse:
		return r.GetTransaction().GetId()
	}
	return ""
}

// Keys is every key a transaction was created under.
func (f *FakeLedger) Keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := make([]string, 0, len(f.effects))
	for k := range f.effects {
		keys = append(keys, k)
	}
	return keys
}

// FakeTreasury is a treasury client for the day close: a balance check, one stored transfer per intent key, a
// scripted GetTransfer and an operator's cancel. Any method it does not implement panics.
type FakeTreasury struct {
	treasuryv1.TreasuryServiceClient

	mu           sync.Mutex
	balance      int64
	buffer       int64
	autoConfirm  bool
	autoUnverify bool
	transfers    map[string]*treasuryv1.Transfer
	effects      map[string]int
	loseOnce     map[string]bool
	startAs      map[string]string
	calls        []*treasuryv1.SendSettlementRequest
	rampStatus   string
	rampOrderKey string
	rearms       []int32
}

// NewFakeTreasury returns a FakeTreasury holding nothing, with no buffer.
func NewFakeTreasury() *FakeTreasury {
	return &FakeTreasury{transfers: map[string]*treasuryv1.Transfer{}, effects: map[string]int{}, loseOnce: map[string]bool{}, startAs: map[string]string{}}
}

// SetBalance sets treasury's USDC in cents.
func (f *FakeTreasury) SetBalance(minor int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balance = minor
}

// SetBuffer sets what treasury must hold beyond the net, in cents.
func (f *FakeTreasury) SetBuffer(minor int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buffer = minor
}

// AutoConfirm makes every new transfer confirmed at once, for tests that run the whole close.
func (f *FakeTreasury) AutoConfirm() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.autoConfirm = true
}

// AutoUnverify makes every new transfer unverified at once; it wins over AutoConfirm.
func (f *FakeTreasury) AutoUnverify() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.autoUnverify = true
}

// StartAs makes the transfer stored under key start with status; it wins over AutoConfirm and AutoUnverify.
func (f *FakeTreasury) StartAs(key, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startAs[key] = status
}

// LoseReplyOnce makes the first SendSettlement under key store its transfer, then fail with Unavailable.
func (f *FakeTreasury) LoseReplyOnce(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loseOnce[key] = true
}

// SetRamp makes EnsureLiquidity answer with this ramp_status and ramp_order_key; by default both are empty.
func (f *FakeTreasury) SetRamp(status, orderKey string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rampStatus, f.rampOrderKey = status, orderKey
}

// Rearms are the rearm values of every EnsureLiquidity request, in order.
func (f *FakeTreasury) Rearms() []int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int32(nil), f.rearms...)
}

// EnsureLiquidity answers ready when the balance covers the net plus the buffer, and the shortfall otherwise, with the
// ramp status set by SetRamp.
func (f *FakeTreasury) EnsureLiquidity(_ context.Context, in *treasuryv1.EnsureLiquidityRequest, _ ...grpc.CallOption) (*treasuryv1.EnsureLiquidityResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rearms = append(f.rearms, in.GetRearm())
	need := in.GetNetMinor() + f.buffer
	if f.balance >= need {
		return &treasuryv1.EnsureLiquidityResponse{Ready: true, BalanceMinor: f.balance, RampStatus: f.rampStatus, RampOrderKey: f.rampOrderKey}, nil
	}
	return &treasuryv1.EnsureLiquidityResponse{BalanceMinor: f.balance, ShortfallMinor: need - f.balance, RampStatus: f.rampStatus, RampOrderKey: f.rampOrderKey}, nil
}

// SendSettlement stores one transfer per intent key, submitted with a hash made from the key, and returns it again on
// a repeat. The same key with another amount or recipient is FailedPrecondition.
func (f *FakeTreasury) SendSettlement(_ context.Context, in *treasuryv1.SendSettlementRequest, _ ...grpc.CallOption) (*treasuryv1.SendSettlementResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, proto.Clone(in).(*treasuryv1.SendSettlementRequest))
	base := in.GetAmountMinor() * 10_000
	t, ok := f.transfers[in.GetIntentKey()]
	switch {
	case !ok:
		sum := sha256.Sum256([]byte(in.GetIntentKey()))
		t = &treasuryv1.Transfer{IntentKey: in.GetIntentKey(), Kind: "settlement", To: in.GetToAddress(), AmountBase: base,
			TxHash: "0x" + hex.EncodeToString(sum[:]), Status: "submitted"}
		switch {
		case f.startAs[in.GetIntentKey()] != "":
			t.Status = f.startAs[in.GetIntentKey()]
		case f.autoUnverify:
			t.Status = "unverified"
		case f.autoConfirm:
			t.Status, t.Confirmations = "confirmed", 10
		}
		f.transfers[in.GetIntentKey()] = t
		f.effects[in.GetIntentKey()]++
	case t.GetTo() != in.GetToAddress() || t.GetAmountBase() != base:
		return nil, status.Error(codes.FailedPrecondition, "intent key already names another transfer")
	}
	if f.loseOnce[in.GetIntentKey()] {
		delete(f.loseOnce, in.GetIntentKey())
		return nil, status.Error(codes.Unavailable, "reply lost")
	}
	return &treasuryv1.SendSettlementResponse{Transfer: proto.Clone(t).(*treasuryv1.Transfer)}, nil
}

// GetTransfer returns the key's transfer, or NotFound.
func (f *FakeTreasury) GetTransfer(_ context.Context, in *treasuryv1.GetTransferRequest, _ ...grpc.CallOption) (*treasuryv1.GetTransferResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.transfers[in.GetIntentKey()]
	if !ok {
		return nil, status.Error(codes.NotFound, "transfer not found")
	}
	return &treasuryv1.GetTransferResponse{Transfer: proto.Clone(t).(*treasuryv1.Transfer)}, nil
}

// CancelUnverified moves an unverified transfer to cancelling once and stores its cancel "cancel:<key>", counted as one
// effect under that key; a cancelling or final transfer is returned as it stands, with the cancel's key once there is
// one. A transfer still in flight is FailedPrecondition not_unverified. Confirm or Cancel then ends it, as treasury's
// cancel would.
func (f *FakeTreasury) CancelUnverified(_ context.Context, in *treasuryv1.CancelUnverifiedRequest, _ ...grpc.CallOption) (*treasuryv1.CancelUnverifiedResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.transfers[in.GetIntentKey()]
	if !ok {
		return nil, status.Error(codes.NotFound, "transfer not found")
	}
	cancelKey := "cancel:" + in.GetIntentKey()
	switch t.GetStatus() {
	case "intent", "submitted":
		return nil, status.Error(codes.FailedPrecondition, "not_unverified: the transfer is still in flight")
	case "unverified":
		t.Status = "cancelling"
		f.effects[cancelKey]++
	}
	resp := &treasuryv1.CancelUnverifiedResponse{Transfer: proto.Clone(t).(*treasuryv1.Transfer)}
	if f.effects[cancelKey] > 0 {
		resp.CancelIntentKey = cancelKey
	}
	return resp, nil
}

// Confirm, Fail, Cancel and Unverify set the status GetTransfer answers for key.
func (f *FakeTreasury) Confirm(key string) { f.setStatus(key, "confirmed") }

// Fail makes the key's transfer failed.
func (f *FakeTreasury) Fail(key string) { f.setStatus(key, "failed") }

// Cancel makes the key's transfer cancelled.
func (f *FakeTreasury) Cancel(key string) { f.setStatus(key, "cancelled") }

// Unverify makes the key's transfer unverified.
func (f *FakeTreasury) Unverify(key string) { f.setStatus(key, "unverified") }

func (f *FakeTreasury) setStatus(key, s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.transfers[key].Status = s
}

// Calls is every SendSettlement request received, repeats included.
func (f *FakeTreasury) Calls() []*treasuryv1.SendSettlementRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*treasuryv1.SendSettlementRequest(nil), f.calls...)
}

// Effects is how many transfers were stored under key, a cancel's included: at most 1 (INV-7).
func (f *FakeTreasury) Effects(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.effects[key]
}

// FakeRecon is a recon client whose Run stores the first reply per idempotency key. Any other method panics.
type FakeRecon struct {
	reconv1.ReconServiceClient

	mu      sync.Mutex
	replies map[string]*reconv1.RunResponse
	runs    []string
}

// NewFakeRecon returns a FakeRecon that has run nothing.
func NewFakeRecon() *FakeRecon { return &FakeRecon{replies: map[string]*reconv1.RunResponse{}} }

// Run answers the first run under the key, or a new one numbered after it.
func (f *FakeRecon) Run(_ context.Context, in *reconv1.RunRequest, _ ...grpc.CallOption) (*reconv1.RunResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, in.GetIdempotencyKey())
	r, ok := f.replies[in.GetIdempotencyKey()]
	if !ok {
		r = &reconv1.RunResponse{Run: &reconv1.ReconRun{BusinessDate: in.GetBusinessDate(), RunNo: int32(len(f.replies) + 1)}} //nolint:gosec // G115: a test makes a handful of runs
		f.replies[in.GetIdempotencyKey()] = r
	}
	return proto.Clone(r).(*reconv1.RunResponse), nil
}

// Runs is the idempotency key of every Run received, repeats included.
func (f *FakeRecon) Runs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.runs...)
}
