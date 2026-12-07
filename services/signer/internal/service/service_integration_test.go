//go:build integration

package service_test

import (
	"context"
	"encoding/hex"
	"math/big"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/idempotencytest"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/policy"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/service"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/signertest"
)

func TestMain(m *testing.M) { os.Exit(signertest.Main(m)) }

const chainID = 31337

var (
	token     = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")
	recipient = common.Address{0x44}
	cfg       = policy.Config{
		Domain:     usdc.Domain{Name: "USDC", Version: "2", ChainID: chainID, Token: token},
		Recipients: map[common.Address]bool{recipient: true},
		CapBase:    usdc.BaseFromCents(1_000),
	}
	treasuryPurpose = signerv1.KeyPurpose_KEY_PURPOSE_TREASURY
	depositPurpose  = signerv1.KeyPurpose_KEY_PURPOSE_DEPOSIT
)

type fixture struct {
	svc  *service.Service
	keys *signertest.Keys
	db   *signertest.DB
}

func setup(t *testing.T) fixture {
	t.Helper()
	d := signertest.New(t)
	k := signertest.NewKeys()
	return fixture{svc: service.New(d.AppPool(2), k, cfg, clock.NewFake(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))), keys: k, db: d}
}

func (f fixture) createKey(t *testing.T, label string, purpose signerv1.KeyPurpose) common.Address {
	t.Helper()
	resp, err := f.svc.CreateKey(t.Context(), &signerv1.CreateKeyRequest{Label: label, Purpose: purpose})
	if err != nil {
		t.Fatal(err)
	}
	return common.HexToAddress(resp.GetKey().GetAddress())
}

func (f fixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.db.Owner.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func reason(t *testing.T, err error) signerv1.SignerReason {
	t.Helper()
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.PermissionDenied {
		t.Fatalf("err = %v, want PermissionDenied", err)
	}
	for _, d := range st.Details() {
		if e, ok := d.(*signerv1.SignerError); ok {
			return e.GetReason()
		}
	}
	t.Fatalf("refusal %v carries no SignerError", err)
	return 0
}

func transferRequest(t *testing.T, key string, base int64) *signerv1.SignTransactionRequest {
	t.Helper()
	data, err := usdc.PackTransfer(recipient, base)
	if err != nil {
		t.Fatal(err)
	}
	return &signerv1.SignTransactionRequest{
		IdempotencyKey: key, KeyLabel: "treasury", ChainId: chainID, Nonce: 4, To: token.Hex(), Data: data,
		GasLimit: 100_000, MaxFeePerGas: 2_000_000_000, MaxPriorityFeePerGas: 1_000_000_000,
	}
}

func TestCreateKey_Duplicate(t *testing.T) {
	f := setup(t)
	idempotencytest.Duplicate(t, func() (string, error) {
		resp, err := f.svc.CreateKey(t.Context(), &signerv1.CreateKeyRequest{Label: "dep:acct-1", Purpose: depositPurpose})
		return resp.GetKey().String(), err
	})
	if generated, _ := f.keys.Counts(); generated != 1 {
		t.Errorf("%d keys generated, want 1", generated)
	}
	if n := f.count(t, "select count(*) from keys"); n != 1 {
		t.Errorf("%d key rows, want 1", n)
	}
}

func TestCreateKey_Concurrent(t *testing.T) {
	f := setup(t)
	idempotencytest.Concurrent(t, 8, func() (string, error) {
		resp, err := f.svc.CreateKey(t.Context(), &signerv1.CreateKeyRequest{Label: "treasury", Purpose: treasuryPurpose})
		return resp.GetKey().String(), err
	})
	if generated, _ := f.keys.Counts(); generated != 1 {
		t.Errorf("%d keys generated, want 1", generated)
	}
	if n := f.count(t, "select count(*) from keys"); n != 1 {
		t.Errorf("%d key rows, want 1", n)
	}
}

func TestCreateKey_SameLabelOtherPurpose_Refused(t *testing.T) {
	f := setup(t)
	f.createKey(t, "dep:acct-1", depositPurpose)
	f.createKey(t, "treasury", treasuryPurpose)
	for _, req := range []*signerv1.CreateKeyRequest{
		{Label: "dep:acct-1", Purpose: treasuryPurpose},
		{Label: "treasury", Purpose: depositPurpose},
	} {
		if _, err := f.svc.CreateKey(t.Context(), req); reason(t, err) != signerv1.SignerReason_SIGNER_REASON_KEY_REUSED {
			t.Errorf("%v: err = %v, want KEY_REUSED", req, err)
		}
	}
}

func TestCreateKey_TreasuryPurposeOnlyUnderTreasuryLabel(t *testing.T) {
	f := setup(t)
	for _, req := range []*signerv1.CreateKeyRequest{
		{Label: "treasury-2", Purpose: treasuryPurpose},
		{Label: "treasury", Purpose: depositPurpose},
	} {
		if _, err := f.svc.CreateKey(t.Context(), req); reason(t, err) != signerv1.SignerReason_SIGNER_REASON_MALFORMED {
			t.Errorf("%v: err = %v, want MALFORMED", req, err)
		}
	}
}

// A key the HSM made just before a crash, with no row yet, is adopted rather than made again (the HSM refuses a
// taken label).
func TestCreateKey_KeyInStoreWithoutRow_Adopted(t *testing.T) {
	f := setup(t)
	addr, err := f.keys.GenerateKey("dep:acct-2")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.createKey(t, "dep:acct-2", depositPurpose); got != addr {
		t.Fatalf("address = %s, want the existing key's %s", got, addr)
	}
}

func TestGetAddress(t *testing.T) {
	f := setup(t)
	addr := f.createKey(t, "treasury", treasuryPurpose)
	resp, err := f.svc.GetAddress(t.Context(), &signerv1.GetAddressRequest{Label: "treasury"})
	if err != nil || resp.GetKey().GetAddress() != addr.Hex() || resp.GetKey().GetPurpose() != treasuryPurpose {
		t.Fatalf("GetAddress = %v, %v", resp, err)
	}
	_, err = f.svc.GetAddress(t.Context(), &signerv1.GetAddressRequest{Label: "dep:nobody"})
	if got := reason(t, err); got != signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY {
		t.Fatalf("reason = %s, want UNKNOWN_KEY", got)
	}
}

func signTransaction(t *testing.T, f fixture, req *signerv1.SignTransactionRequest) func() (string, error) {
	return func() (string, error) {
		resp, err := f.svc.SignTransaction(t.Context(), req)
		return hex.EncodeToString(resp.GetRawTx()) + " " + resp.GetTxHash(), err
	}
}

func TestSignTransaction_Duplicate(t *testing.T) {
	f := setup(t)
	treasury := f.createKey(t, "treasury", treasuryPurpose)
	req := transferRequest(t, "settlement:2026-12-06:1", 500)
	idempotencytest.Duplicate(t, signTransaction(t, f, req))
	assertSignedOnce(t, f, req, treasury)
}

func TestSignTransaction_Concurrent(t *testing.T) {
	f := setup(t)
	treasury := f.createKey(t, "treasury", treasuryPurpose)
	req := transferRequest(t, "settlement:2026-12-06:1", 500)
	idempotencytest.Concurrent(t, 8, signTransaction(t, f, req))
	assertSignedOnce(t, f, req, treasury)
}

// assertSignedOnce checks one approval row, one HSM signature, and a raw transaction from the treasury that carries
// the request.
func assertSignedOnce(t *testing.T, f fixture, req *signerv1.SignTransactionRequest, treasury common.Address) {
	t.Helper()
	if n := f.count(t, "select count(*) from sign_log where reason is null"); n != 1 {
		t.Errorf("%d approval rows, want 1", n)
	}
	if _, signed := f.keys.Counts(); signed != 1 {
		t.Errorf("%d HSM signatures, want 1", signed)
	}
	resp, err := f.svc.SignTransaction(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(resp.GetRawTx()); err != nil {
		t.Fatal(err)
	}
	from, err := types.Sender(types.LatestSignerForChainID(big.NewInt(chainID)), &tx)
	if err != nil || from != treasury || tx.Hash().Hex() != resp.GetTxHash() || tx.Nonce() != req.GetNonce() || *tx.To() != token {
		t.Fatalf("signed tx from %s (%v), hash %s vs %s, nonce %d, to %s", from, err, tx.Hash().Hex(), resp.GetTxHash(), tx.Nonce(), tx.To())
	}
}

func TestSignTransaction_SameKeyOtherFields_Refused(t *testing.T) {
	f := setup(t)
	f.createKey(t, "treasury", treasuryPurpose)
	if _, err := f.svc.SignTransaction(t.Context(), transferRequest(t, "settlement:2026-12-06:1", 500)); err != nil {
		t.Fatal(err)
	}
	_, err := f.svc.SignTransaction(t.Context(), transferRequest(t, "settlement:2026-12-06:1", 501))
	if got := reason(t, err); got != signerv1.SignerReason_SIGNER_REASON_KEY_REUSED {
		t.Fatalf("reason = %s, want KEY_REUSED", got)
	}
	if _, signed := f.keys.Counts(); signed != 1 {
		t.Errorf("%d HSM signatures, want 1", signed)
	}
}

func TestSignTransaction_MissingIdempotencyKey_InvalidArgument(t *testing.T) {
	f := setup(t)
	f.createKey(t, "treasury", treasuryPurpose)
	_, err := f.svc.SignTransaction(t.Context(), transferRequest(t, "", 500))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
	if n := f.count(t, "select count(*) from sign_log"); n != 0 {
		t.Errorf("%d sign_log rows, want 0", n)
	}
}

func TestSignLog_RecordsRefusals(t *testing.T) {
	f := setup(t)
	f.createKey(t, "treasury", treasuryPurpose)
	req := transferRequest(t, "settlement:2026-12-06:1", usdc.BaseFromCents(1_000)+1)
	for range 2 {
		_, err := f.svc.SignTransaction(t.Context(), req)
		if got := reason(t, err); got != signerv1.SignerReason_SIGNER_REASON_OVER_CAP {
			t.Fatalf("reason = %s, want OVER_CAP", got)
		}
	}
	var method, label, stored string
	var response []byte
	if err := f.db.Owner.QueryRow(t.Context(), "select method, key_label, reason, response from sign_log where idempotency_key = $1",
		req.GetIdempotencyKey()).Scan(&method, &label, &stored, &response); err != nil {
		t.Fatal(err)
	}
	if method != "SignTransaction" || label != "treasury" || stored != "SIGNER_REASON_OVER_CAP" || response != nil {
		t.Fatalf("sign_log row = %s %s %s %x", method, label, stored, response)
	}
	if n := f.count(t, "select count(*) from sign_log"); n != 1 {
		t.Errorf("%d sign_log rows, want 1", n)
	}
	if _, signed := f.keys.Counts(); signed != 0 {
		t.Errorf("%d HSM signatures for a refusal, want 0", signed)
	}

	// An unknown key is refused and logged as well.
	_, err := f.svc.SignTransaction(t.Context(), &signerv1.SignTransactionRequest{IdempotencyKey: "x:1", KeyLabel: "dep:nobody"})
	if got := reason(t, err); got != signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY {
		t.Fatalf("reason = %s, want UNKNOWN_KEY", got)
	}
	if n := f.count(t, "select count(*) from sign_log where reason = 'SIGNER_REASON_UNKNOWN_KEY'"); n != 1 {
		t.Errorf("%d UNKNOWN_KEY rows, want 1", n)
	}
}

func authorizationRequest(deposit, treasury common.Address) *signerv1.SignTransferAuthorizationRequest {
	nonce := crypto.Keccak256Hash([]byte("sweep:0xabc:0"))
	return &signerv1.SignTransferAuthorizationRequest{
		IdempotencyKey: "sweep:0xabc:0:1", KeyLabel: "dep:acct-1", From: deposit.Hex(), To: treasury.Hex(),
		ValueBase: 10_004_999, ValidBefore: 4_000_000_000, Nonce: nonce[:],
	}
}

func signAuthorization(t *testing.T, f fixture, req *signerv1.SignTransferAuthorizationRequest) func() (string, error) {
	return func() (string, error) {
		resp, err := f.svc.SignTransferAuthorization(t.Context(), req)
		return hex.EncodeToString(resp.GetSignature()), err
	}
}

func TestSignTransferAuthorization_Duplicate(t *testing.T) {
	f := setup(t)
	req := authorizationRequest(f.createKey(t, "dep:acct-1", depositPurpose), f.createKey(t, "treasury", treasuryPurpose))
	idempotencytest.Duplicate(t, signAuthorization(t, f, req))
	assertAuthorizedOnce(t, f, req)
}

func TestSignTransferAuthorization_Concurrent(t *testing.T) {
	f := setup(t)
	req := authorizationRequest(f.createKey(t, "dep:acct-1", depositPurpose), f.createKey(t, "treasury", treasuryPurpose))
	idempotencytest.Concurrent(t, 8, signAuthorization(t, f, req))
	assertAuthorizedOnce(t, f, req)
}

// assertAuthorizedOnce checks one approval row, one HSM signature, and a signature by the deposit key over the
// authorization's digest.
func assertAuthorizedOnce(t *testing.T, f fixture, req *signerv1.SignTransferAuthorizationRequest) {
	t.Helper()
	if n := f.count(t, "select count(*) from sign_log where reason is null"); n != 1 {
		t.Errorf("%d approval rows, want 1", n)
	}
	if _, signed := f.keys.Counts(); signed != 1 {
		t.Errorf("%d HSM signatures, want 1", signed)
	}
	resp, err := f.svc.SignTransferAuthorization(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := usdc.TransferAuthorizationDigest(cfg.Domain, usdc.Authorization{
		From: common.HexToAddress(req.GetFrom()), To: common.HexToAddress(req.GetTo()), Value: req.GetValueBase(),
		ValidBefore: int64(req.GetValidBefore()), Nonce: common.BytesToHash(req.GetNonce()), //nolint:gosec // G115: a test constant
	})
	if err != nil {
		t.Fatal(err)
	}
	sig := slices.Clone(resp.GetSignature())
	if len(sig) != 65 || (sig[64] != 27 && sig[64] != 28) {
		t.Fatalf("signature = %x, want 65 bytes with v 27 or 28", sig)
	}
	sig[64] -= 27
	pub, err := crypto.SigToPub(digest[:], sig)
	if err != nil || crypto.PubkeyToAddress(*pub).Hex() != req.GetFrom() {
		t.Fatalf("signature does not recover to %s: %v", req.GetFrom(), err)
	}
}

func TestSyncAllowList_MatchesConfig(t *testing.T) {
	f := setup(t)
	if _, err := f.db.Owner.Exec(t.Context(), "insert into allow_list values ($1, now())", common.Address{0x99}.Hex()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.svc.SyncAllowList(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := f.db.Owner.Query(t.Context(), "select address from allow_list")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		got = append(got, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{recipient.Hex()}) {
		t.Fatalf("allow_list = %v, want only %s", got, recipient.Hex())
	}
}
