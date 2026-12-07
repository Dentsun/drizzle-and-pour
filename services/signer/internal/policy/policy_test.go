package policy_test

import (
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/policy"
)

const chainID = 31337

var (
	token     = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")
	treasury  = common.Address{0x71}
	deposit   = common.Address{0xde}
	recipient = common.Address{0x44}
	stranger  = common.Address{0x66}

	cfg = policy.Config{
		Domain:     usdc.Domain{Name: "USDC", Version: "2", ChainID: chainID, Token: token},
		Recipients: map[common.Address]bool{recipient: true},
		CapBase:    usdc.BaseFromCents(500),
	}
	treasuryKey = &policy.Key{Address: treasury, Purpose: signerv1.KeyPurpose_KEY_PURPOSE_TREASURY}
	depositKey  = &policy.Key{Address: deposit, Purpose: signerv1.KeyPurpose_KEY_PURPOSE_DEPOSIT}
)

func txRequest(to common.Address, data []byte) *signerv1.SignTransactionRequest {
	return &signerv1.SignTransactionRequest{
		IdempotencyKey: "settlement:2026-12-06:1", KeyLabel: "treasury", ChainId: chainID, Nonce: 7, To: to.Hex(),
		Data: data, GasLimit: 100_000, MaxFeePerGas: 2_000_000_000, MaxPriorityFeePerGas: 1_000_000_000,
	}
}

func transfer(t *testing.T, to common.Address, base int64) []byte {
	t.Helper()
	data, err := usdc.PackTransfer(to, base)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func sweep(t *testing.T, to common.Address) []byte {
	t.Helper()
	data, err := usdc.PackTransferWithAuthorization(usdc.Authorization{
		From: deposit, To: to, Value: 10_004_999, ValidBefore: 4_000_000_000, Nonce: common.Hash{1},
	}, usdc.Signature{V: 27, R: common.Hash{2}, S: common.Hash{3}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func wantReason(t *testing.T, got, want signerv1.SignerReason) {
	t.Helper()
	if got != want {
		t.Fatalf("reason = %s, want %s", got, want)
	}
}

func TestPolicy_TransferToAllowedRecipient_Allowed(t *testing.T) {
	req := txRequest(token, transfer(t, recipient, usdc.BaseFromCents(500)))
	tx, reason := cfg.Transaction(treasuryKey, req)
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_UNSPECIFIED)
	if tx.ChainId().Int64() != chainID || tx.Nonce() != 7 || *tx.To() != token || tx.Value().Sign() != 0 || tx.Gas() != 100_000 ||
		tx.GasFeeCap().Int64() != 2_000_000_000 || tx.GasTipCap().Int64() != 1_000_000_000 || string(tx.Data()) != string(req.GetData()) {
		t.Fatalf("transaction does not carry the request's fields: %+v", tx)
	}
}

func TestPolicy_UnknownRecipient_Refused(t *testing.T) {
	_, reason := cfg.Transaction(treasuryKey, txRequest(token, transfer(t, stranger, 1)))
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_RECIPIENT_NOT_ALLOWED)
}

func TestPolicy_OverCap_Refused(t *testing.T) {
	_, reason := cfg.Transaction(treasuryKey, txRequest(token, transfer(t, recipient, usdc.BaseFromCents(500)+1)))
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_OVER_CAP)
}

func TestPolicy_OtherContract_Refused(t *testing.T) {
	_, reason := cfg.Transaction(treasuryKey, txRequest(stranger, transfer(t, recipient, 1)))
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_TOKEN_NOT_ALLOWED)

	req := txRequest(token, transfer(t, recipient, 1))
	req.ValueWei = 1
	_, reason = cfg.Transaction(treasuryKey, req)
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_TOKEN_NOT_ALLOWED)
}

func TestPolicy_OpaqueData_Refused(t *testing.T) {
	mint, err := usdc.PackMint(recipient, 1)
	if err != nil {
		t.Fatal(err)
	}
	valid := transfer(t, recipient, 1)
	cases := map[string]struct {
		data []byte
		want signerv1.SignerReason
	}{
		"another function":      {mint, signerv1.SignerReason_SIGNER_REASON_TOKEN_NOT_ALLOWED},
		"no selector":           {[]byte{0xa9, 0x05}, signerv1.SignerReason_SIGNER_REASON_TOKEN_NOT_ALLOWED},
		"no data":               {nil, signerv1.SignerReason_SIGNER_REASON_TOKEN_NOT_ALLOWED},
		"truncated arguments":   {valid[:20], signerv1.SignerReason_SIGNER_REASON_MALFORMED},
		"trailing bytes":        {append(append([]byte{}, valid...), 0xff), signerv1.SignerReason_SIGNER_REASON_MALFORMED},
		"dirty address padding": {func() []byte { d := append([]byte{}, valid...); d[4] = 0xff; return d }(), signerv1.SignerReason_SIGNER_REASON_MALFORMED},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, reason := cfg.Transaction(treasuryKey, txRequest(token, c.data))
			wantReason(t, reason, c.want)
		})
	}
}

func TestPolicy_ZeroValueSelfTransfer_Allowed(t *testing.T) {
	tx, reason := cfg.Transaction(treasuryKey, txRequest(treasury, nil))
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_UNSPECIFIED)
	if *tx.To() != treasury || tx.Value().Sign() != 0 || len(tx.Data()) != 0 || tx.Nonce() != 7 {
		t.Fatalf("cancel transaction = %+v", tx)
	}
}

func TestPolicy_SelfTransferWithValueOrData_Refused(t *testing.T) {
	withValue := txRequest(treasury, nil)
	withValue.ValueWei = 1
	_, reason := cfg.Transaction(treasuryKey, withValue)
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_TOKEN_NOT_ALLOWED)

	_, reason = cfg.Transaction(treasuryKey, txRequest(treasury, []byte{0}))
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_TOKEN_NOT_ALLOWED)
}

func TestPolicy_SweepSubmitToTreasury_Allowed(t *testing.T) {
	_, reason := cfg.Transaction(treasuryKey, txRequest(token, sweep(t, treasury)))
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_UNSPECIFIED)
}

func TestPolicy_SweepSubmitElsewhere_Refused(t *testing.T) {
	_, reason := cfg.Transaction(treasuryKey, txRequest(token, sweep(t, recipient)))
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_RECIPIENT_NOT_ALLOWED)
}

func TestPolicy_DepositKeySigningTx_Refused(t *testing.T) {
	_, reason := cfg.Transaction(depositKey, txRequest(token, transfer(t, recipient, 1)))
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY)
	_, reason = cfg.Transaction(nil, txRequest(token, transfer(t, recipient, 1)))
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY)
}

func TestPolicy_MalformedTransaction_Refused(t *testing.T) {
	cases := map[string]func(*signerv1.SignTransactionRequest){
		"other chain":      func(r *signerv1.SignTransactionRequest) { r.ChainId = 1 },
		"bad address":      func(r *signerv1.SignTransactionRequest) { r.To = "0x1234" },
		"negative value":   func(r *signerv1.SignTransactionRequest) { r.ValueWei = -1 },
		"negative fee cap": func(r *signerv1.SignTransactionRequest) { r.MaxFeePerGas = -1 },
		"negative tip":     func(r *signerv1.SignTransactionRequest) { r.MaxPriorityFeePerGas = -1 },
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			req := txRequest(token, transfer(t, recipient, 1))
			spoil(req)
			_, reason := cfg.Transaction(treasuryKey, req)
			wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_MALFORMED)
		})
	}
}

func authRequest() *signerv1.SignTransferAuthorizationRequest {
	nonce := common.Hash{9}
	return &signerv1.SignTransferAuthorizationRequest{
		IdempotencyKey: "sweep:0xabc:0:1", KeyLabel: "dep:acct-1", From: deposit.Hex(), To: treasury.Hex(),
		ValueBase: 10_004_999, ValidAfter: 0, ValidBefore: 4_000_000_000, Nonce: nonce[:],
	}
}

func TestSignTransferAuthorization_ToTreasuryOnly(t *testing.T) {
	req := authRequest()
	digest, reason := cfg.Authorization(depositKey, &treasury, req)
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_UNSPECIFIED)
	want, err := usdc.TransferAuthorizationDigest(cfg.Domain, usdc.Authorization{
		From: deposit, To: treasury, Value: 10_004_999, ValidBefore: 4_000_000_000, Nonce: common.Hash{9},
	})
	if err != nil {
		t.Fatal(err)
	}
	if digest != want {
		t.Fatalf("digest = %s, want %s", digest, want)
	}

	other := authRequest()
	other.To = recipient.Hex()
	_, reason = cfg.Authorization(depositKey, &treasury, other)
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_RECIPIENT_NOT_ALLOWED)

	_, reason = cfg.Authorization(depositKey, nil, authRequest())
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_RECIPIENT_NOT_ALLOWED)

	_, reason = cfg.Authorization(treasuryKey, &treasury, authRequest())
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY)
	_, reason = cfg.Authorization(nil, &treasury, authRequest())
	wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY)
}

func TestSignTransferAuthorization_Malformed_Refused(t *testing.T) {
	cases := map[string]func(*signerv1.SignTransferAuthorizationRequest){
		"from is not the key":    func(r *signerv1.SignTransferAuthorizationRequest) { r.From = stranger.Hex() },
		"bad address":            func(r *signerv1.SignTransferAuthorizationRequest) { r.To = "treasury" },
		"short nonce":            func(r *signerv1.SignTransferAuthorizationRequest) { r.Nonce = r.Nonce[:31] },
		"negative value":         func(r *signerv1.SignTransferAuthorizationRequest) { r.ValueBase = -1 },
		"valid_before overflows": func(r *signerv1.SignTransferAuthorizationRequest) { r.ValidBefore = math.MaxInt64 + 1 },
		"valid_after overflows":  func(r *signerv1.SignTransferAuthorizationRequest) { r.ValidAfter = math.MaxUint64 },
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			req := authRequest()
			spoil(req)
			_, reason := cfg.Authorization(depositKey, &treasury, req)
			wantReason(t, reason, signerv1.SignerReason_SIGNER_REASON_MALFORMED)
		})
	}
}
