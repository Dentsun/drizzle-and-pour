package treasurytest

import (
	"context"
	"crypto/ecdsa"
	"math/big"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

// FakeSigner is an in-process signerv1.SignerServiceClient over go-ethereum keys made with crypto.GenerateKey. Like the
// real signer it is idempotent by label and by idempotency_key: a repeat returns the stored bytes and signs nothing,
// and the same key with another request is refused with KEY_REUSED. It refuses a token transfer to an address passed
// to Refuse; it does not check the rest of the real allow-list. It signs an authorization only from a DEPOSIT key and
// only to the treasury key's address, like the real signer.
type FakeSigner struct {
	chainID *big.Int
	domain  usdc.Domain

	mu       sync.Mutex
	keys     map[string]*signerv1.Key
	privs    map[string]*ecdsa.PrivateKey
	signed   map[string]signed
	auths    map[string]authSigned
	refused  map[common.Address]signerv1.SignerReason
	signings int
}

type signed struct {
	req  *signerv1.SignTransactionRequest
	resp *signerv1.SignTransactionResponse
}

var _ signerv1.SignerServiceClient = (*FakeSigner)(nil)

type authSigned struct {
	req  *signerv1.SignTransferAuthorizationRequest
	resp *signerv1.SignTransferAuthorizationResponse
}

// NewFakeSigner signs transactions for chainID and authorizations for the USDC/2 domain of token on that chain.
func NewFakeSigner(chainID uint64, token common.Address) *FakeSigner {
	return &FakeSigner{
		chainID: new(big.Int).SetUint64(chainID), domain: usdc.NewDomain(int64(chainID), token), //nolint:gosec // G115: a test chain ID
		keys: map[string]*signerv1.Key{}, privs: map[string]*ecdsa.PrivateKey{},
		signed: map[string]signed{}, auths: map[string]authSigned{}, refused: map[common.Address]signerv1.SignerReason{},
	}
}

func refusal(reason signerv1.SignerReason, msg string) error {
	st, err := status.New(codes.PermissionDenied, msg).WithDetails(&signerv1.SignerError{Reason: reason})
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return st.Err()
}

// Refuse makes the signer refuse every token transfer to to, and every other transaction sent to to (a nonce cancel
// is sent to treasury itself), with reason.
func (f *FakeSigner) Refuse(to common.Address, reason signerv1.SignerReason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refused[to] = reason
}

// Signings is how many new signatures the signer made; a repeat by idempotency key is not one.
func (f *FakeSigner) Signings() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.signings
}

// CreateKey implements signerv1.SignerServiceClient.
func (f *FakeSigner) CreateKey(_ context.Context, in *signerv1.CreateKeyRequest, _ ...grpc.CallOption) (*signerv1.CreateKeyResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if k, ok := f.keys[in.GetLabel()]; ok {
		if k.GetPurpose() != in.GetPurpose() {
			return nil, refusal(signerv1.SignerReason_SIGNER_REASON_KEY_REUSED, "label used with another purpose")
		}
		return &signerv1.CreateKeyResponse{Key: k}, nil
	}
	priv, err := crypto.GenerateKey()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	k := &signerv1.Key{Label: in.GetLabel(), Address: crypto.PubkeyToAddress(priv.PublicKey).Hex(), Purpose: in.GetPurpose()}
	f.keys[in.GetLabel()], f.privs[in.GetLabel()] = k, priv
	return &signerv1.CreateKeyResponse{Key: k}, nil
}

// GetAddress implements signerv1.SignerServiceClient.
func (f *FakeSigner) GetAddress(_ context.Context, in *signerv1.GetAddressRequest, _ ...grpc.CallOption) (*signerv1.GetAddressResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.keys[in.GetLabel()]
	if !ok {
		return nil, refusal(signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY, "unknown label")
	}
	return &signerv1.GetAddressResponse{Key: k}, nil
}

// SignTransaction implements signerv1.SignerServiceClient.
func (f *FakeSigner) SignTransaction(_ context.Context, in *signerv1.SignTransactionRequest, _ ...grpc.CallOption) (*signerv1.SignTransactionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.auths[in.GetIdempotencyKey()]; ok { // the real signer's key space is shared by both methods
		return nil, refusal(signerv1.SignerReason_SIGNER_REASON_KEY_REUSED, "idempotency key used for another request")
	}
	if s, ok := f.signed[in.GetIdempotencyKey()]; ok {
		if !proto.Equal(s.req, in) {
			return nil, refusal(signerv1.SignerReason_SIGNER_REASON_KEY_REUSED, "idempotency key used for another request")
		}
		return s.resp, nil
	}
	priv, ok := f.privs[in.GetKeyLabel()]
	if !ok {
		return nil, refusal(signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY, "unknown label")
	}
	to := common.HexToAddress(in.GetTo())
	recipient, _, err := usdc.UnpackTransfer(in.GetData())
	if err != nil {
		recipient = to
	}
	if reason, ok := f.refused[recipient]; ok {
		return nil, refusal(reason, "recipient refused")
	}
	tx, err := types.SignTx(types.NewTx(&types.DynamicFeeTx{
		ChainID: f.chainID, Nonce: in.GetNonce(), GasTipCap: big.NewInt(in.GetMaxPriorityFeePerGas()),
		GasFeeCap: big.NewInt(in.GetMaxFeePerGas()), Gas: in.GetGasLimit(), To: &to, Value: big.NewInt(in.GetValueWei()),
		Data: in.GetData(),
	}), types.LatestSignerForChainID(f.chainID), priv)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	resp := &signerv1.SignTransactionResponse{RawTx: raw, TxHash: tx.Hash().Hex()}
	f.signed[in.GetIdempotencyKey()] = signed{req: proto.Clone(in).(*signerv1.SignTransactionRequest), resp: resp}
	f.signings++
	return resp, nil
}

// SignTransferAuthorization implements signerv1.SignerServiceClient. The signature is r‖s‖v with v 27 or 28, as the
// real signer returns it.
func (f *FakeSigner) SignTransferAuthorization(_ context.Context, in *signerv1.SignTransferAuthorizationRequest, _ ...grpc.CallOption) (*signerv1.SignTransferAuthorizationResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.signed[in.GetIdempotencyKey()]; ok {
		return nil, refusal(signerv1.SignerReason_SIGNER_REASON_KEY_REUSED, "idempotency key used for another request")
	}
	if s, ok := f.auths[in.GetIdempotencyKey()]; ok {
		if !proto.Equal(s.req, in) {
			return nil, refusal(signerv1.SignerReason_SIGNER_REASON_KEY_REUSED, "idempotency key used for another request")
		}
		return s.resp, nil
	}
	k, ok := f.keys[in.GetKeyLabel()]
	if !ok || k.GetPurpose() != signerv1.KeyPurpose_KEY_PURPOSE_DEPOSIT {
		return nil, refusal(signerv1.SignerReason_SIGNER_REASON_UNKNOWN_KEY, "no deposit key has this label")
	}
	if treasury, ok := f.keys[transfer.KeyLabel]; !ok || !strings.EqualFold(in.GetTo(), treasury.GetAddress()) {
		return nil, refusal(signerv1.SignerReason_SIGNER_REASON_RECIPIENT_NOT_ALLOWED, "an authorization must pay treasury")
	}
	digest, err := usdc.TransferAuthorizationDigest(f.domain, usdc.Authorization{
		From: common.HexToAddress(in.GetFrom()), To: common.HexToAddress(in.GetTo()), Value: in.GetValueBase(),
		ValidAfter: int64(in.GetValidAfter()), ValidBefore: int64(in.GetValidBefore()), Nonce: common.BytesToHash(in.GetNonce()), //nolint:gosec // G115: a test request
	})
	if err != nil {
		return nil, refusal(signerv1.SignerReason_SIGNER_REASON_MALFORMED, err.Error())
	}
	sig, err := crypto.Sign(digest[:], f.privs[in.GetKeyLabel()])
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	sig[64] += 27
	resp := &signerv1.SignTransferAuthorizationResponse{Signature: sig}
	f.auths[in.GetIdempotencyKey()] = authSigned{req: proto.Clone(in).(*signerv1.SignTransferAuthorizationRequest), resp: resp}
	f.signings++
	return resp, nil
}
