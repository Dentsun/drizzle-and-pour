package usdc

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
)

func TestSplitBase_WholeCentsAndDust(t *testing.T) {
	for _, tc := range []struct{ base, cents, dust int64 }{
		{10_000_000, 1000, 0},
		{10_004_999, 1000, 4999},
		{9_999, 0, 9_999},
		{0, 0, 0},
	} {
		cents, dust := SplitBase(tc.base)
		if cents != tc.cents || dust != tc.dust {
			t.Errorf("SplitBase(%d) = %d, %d; want %d, %d", tc.base, cents, dust, tc.cents, tc.dust)
		}
	}
}

func TestBaseFromCents(t *testing.T) {
	for cents, want := range map[int64]int64{0: 0, 1: 10_000, 1000: 10_000_000, 123_456: 1_234_560_000} {
		if got := BaseFromCents(cents); got != want {
			t.Errorf("BaseFromCents(%d) = %d, want %d", cents, got, want)
		}
	}
}

func TestMethodSelectors(t *testing.T) {
	for name, want := range map[string]string{
		"transfer":                  "a9059cbb",
		"balanceOf":                 "70a08231",
		"mint":                      "40c10f19",
		"transferWithAuthorization": "e3ee160e",
	} {
		if got := common.Bytes2Hex(ABI().Methods[name].ID); got != want {
			t.Errorf("selector of %s = %s, want %s", name, got, want)
		}
	}
}

func TestTransferTopic(t *testing.T) {
	want := crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	if TransferTopic() != want {
		t.Errorf("TransferTopic = %s, want %s", TransferTopic(), want)
	}
}

func TestTransferWithAuthorizationTypeHash(t *testing.T) {
	// The value MockUSDC.sol exposes as TRANSFER_WITH_AUTHORIZATION_TYPEHASH.
	want := common.HexToHash("0x7c7c6cdb67a18743f49ec6fa9b35f50d52ed05cbed4cc592e13b44501c1a2267")
	if transferAuthorizationTypeHash != want {
		t.Errorf("type hash = %s, want %s", transferAuthorizationTypeHash, want)
	}
}

// go-ethereum's own EIP-712 encoder is the independent check on the hand-written digest.
func TestTransferAuthorizationDigest_MatchesEIP712Reference(t *testing.T) {
	domain := NewDomain(31337, common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3"))
	auth := Authorization{
		From: common.HexToAddress("0x1111111111111111111111111111111111111111"), To: common.HexToAddress("0x2222222222222222222222222222222222222222"),
		Value: 10_004_999, ValidAfter: 0, ValidBefore: 1_900_000_000, Nonce: crypto.Keccak256Hash([]byte("sweep:1")),
	}
	typed := apitypes.TypedData{
		Types: apitypes.Types{
			"EIP712Domain": {{Name: "name", Type: "string"}, {Name: "version", Type: "string"}, {Name: "chainId", Type: "uint256"}, {Name: "verifyingContract", Type: "address"}},
			"TransferWithAuthorization": {
				{Name: "from", Type: "address"}, {Name: "to", Type: "address"}, {Name: "value", Type: "uint256"},
				{Name: "validAfter", Type: "uint256"}, {Name: "validBefore", Type: "uint256"}, {Name: "nonce", Type: "bytes32"},
			},
		},
		PrimaryType: "TransferWithAuthorization",
		Domain: apitypes.TypedDataDomain{
			Name: domain.Name, Version: domain.Version, ChainId: math.NewHexOrDecimal256(domain.ChainID), VerifyingContract: domain.Token.Hex(),
		},
		Message: apitypes.TypedDataMessage{
			"from": auth.From.Hex(), "to": auth.To.Hex(), "value": big.NewInt(auth.Value), "validAfter": big.NewInt(auth.ValidAfter),
			"validBefore": big.NewInt(auth.ValidBefore), "nonce": auth.Nonce[:],
		},
	}
	want, _, err := apitypes.TypedDataAndHash(typed)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := TransferAuthorizationDigest(domain, auth); err != nil || got != common.BytesToHash(want) {
		t.Errorf("digest = %s, %v, want %x", got, err, want)
	}
}

func TestTransferAuthorizationDigest_RejectsNegatives(t *testing.T) {
	domain := NewDomain(31337, common.Address{})
	for _, auth := range []Authorization{{Value: -5}, {ValidAfter: -5}, {ValidBefore: -5}} {
		if _, err := TransferAuthorizationDigest(domain, auth); err == nil {
			t.Errorf("digest of %+v: want an error", auth)
		}
	}
}

func TestPackUnpack_RoundTrips(t *testing.T) {
	to := common.HexToAddress("0x2222222222222222222222222222222222222222")
	data, err := PackTransfer(to, 42)
	if err != nil {
		t.Fatal(err)
	}
	gotTo, gotValue, err := UnpackTransfer(data)
	if err != nil || gotTo != to || gotValue != 42 {
		t.Errorf("UnpackTransfer = %s, %d, %v", gotTo, gotValue, err)
	}

	auth := Authorization{From: common.Address{1}, To: to, Value: 7, ValidAfter: 1, ValidBefore: 2, Nonce: common.Hash{3}}
	sig := Signature{V: 28, R: common.Hash{4}, S: common.Hash{5}}
	data, err = PackTransferWithAuthorization(auth, sig)
	if err != nil {
		t.Fatal(err)
	}
	gotAuth, gotSig, err := UnpackTransferWithAuthorization(data)
	if err != nil || gotAuth != auth || gotSig != sig {
		t.Errorf("UnpackTransferWithAuthorization = %+v, %+v, %v", gotAuth, gotSig, err)
	}

	if _, err := PackTransfer(to, -1); err == nil {
		t.Error("PackTransfer accepted a negative amount")
	}
	if _, _, err := UnpackTransfer(data); err == nil {
		t.Error("UnpackTransfer accepted transferWithAuthorization call data")
	}
}

func TestUnpackBalance_RejectsOverflow(t *testing.T) {
	if got, err := UnpackBalance(common.LeftPadBytes(big.NewInt(1234).Bytes(), 32)); err != nil || got != 1234 {
		t.Errorf("UnpackBalance = %d, %v", got, err)
	}
	if _, err := UnpackBalance(common.LeftPadBytes(new(big.Int).Lsh(big.NewInt(1), 70).Bytes(), 32)); err == nil {
		t.Error("UnpackBalance accepted a balance over int64")
	}
}

func TestUnpackTransferLog(t *testing.T) {
	from, to := common.Address{1}, common.Address{2}
	log := types.Log{
		Topics: []common.Hash{TransferTopic(), common.BytesToHash(from[:]), common.BytesToHash(to[:])},
		Data:   common.LeftPadBytes(big.NewInt(99).Bytes(), 32),
	}
	gotFrom, gotTo, value, err := UnpackTransferLog(log)
	if err != nil || gotFrom != from || gotTo != to || value != 99 {
		t.Errorf("UnpackTransferLog = %s, %s, %d, %v", gotFrom, gotTo, value, err)
	}
	log.Topics[0] = common.Hash{9}
	if _, _, _, err := UnpackTransferLog(log); err == nil {
		t.Error("UnpackTransferLog accepted another event")
	}
}

func TestSignatureFromBytes_SplitsAndChecksV(t *testing.T) {
	raw := make([]byte, 65)
	for i := range raw[:64] {
		raw[i] = byte(i + 1)
	}
	for _, v := range []byte{27, 28} {
		raw[64] = v
		sig, err := SignatureFromBytes(raw)
		if err != nil {
			t.Fatalf("v=%d: %v", v, err)
		}
		if sig.V != v || sig.R != common.BytesToHash(raw[:32]) || sig.S != common.BytesToHash(raw[32:64]) {
			t.Fatalf("v=%d: got %+v", v, sig)
		}
	}
	for _, v := range []byte{0, 1, 29} {
		raw[64] = v
		if _, err := SignatureFromBytes(raw); err == nil {
			t.Errorf("v=%d was accepted, want 27 or 28 only", v)
		}
	}
	if _, err := SignatureFromBytes(raw[:64]); err == nil {
		t.Error("a 64-byte signature was accepted")
	}
}
