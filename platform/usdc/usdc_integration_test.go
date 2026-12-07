//go:build integration

package usdc_test

import (
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
)

// A freshly generated key signs the digest, and the token accepts it: the hand-written EIP-712 matches the contract.
func TestTransferAuthorizationDigest_AcceptedByToken(t *testing.T) {
	a := anviltest.Start(t)
	token := a.DeployToken()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	from, to := crypto.PubkeyToAddress(key.PublicKey), common.Address{0xaa}
	a.Mint(from, 10_004_999)

	auth := usdc.Authorization{From: from, To: to, Value: 10_004_999, ValidAfter: 0, ValidBefore: 4_000_000_000, Nonce: crypto.Keccak256Hash([]byte("sweep:1"))}
	domain := usdc.NewDomain(anviltest.ChainID, token)
	digest, err := usdc.TransferAuthorizationDigest(domain, auth)
	if err != nil {
		t.Fatal(err)
	}

	var separator common.Hash
	out, err := a.Client.CallContract(t.Context(), ethereum.CallMsg{To: &token, Data: usdc.ABI().Methods["DOMAIN_SEPARATOR"].ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	separator.SetBytes(out)
	if separator != domain.Separator() {
		t.Fatalf("domain separator = %s, the token says %s", domain.Separator(), separator)
	}

	raw, err := crypto.Sign(digest[:], key)
	if err != nil {
		t.Fatal(err)
	}
	sig := usdc.Signature{V: raw[64] + 27, R: common.BytesToHash(raw[:32]), S: common.BytesToHash(raw[32:64])}
	data, err := usdc.PackTransferWithAuthorization(auth, sig)
	if err != nil {
		t.Fatal(err)
	}

	// The deployer pays the gas, as treasury does for a sweep.
	receipt := a.WaitReceipt(a.Send(ethereum.CallMsg{From: a.Deployer, To: &token, Data: data}))
	if a.BalanceOf(to) != 10_004_999 || a.BalanceOf(from) != 0 {
		t.Fatalf("balances after the authorization: to = %d, from = %d", a.BalanceOf(to), a.BalanceOf(from))
	}
	var transfers int
	for _, log := range receipt.Logs {
		if len(log.Topics) > 0 && log.Topics[0] == usdc.TransferTopic() {
			transfers++
			if gotFrom, gotTo, value, err := usdc.UnpackTransferLog(*log); err != nil || gotFrom != from || gotTo != to || value != 10_004_999 {
				t.Errorf("transfer log = %s, %s, %d, %v", gotFrom, gotTo, value, err)
			}
		}
	}
	if transfers != 1 {
		t.Errorf("%d Transfer logs, want 1", transfers)
	}

	// The same nonce again reverts, and the nonce reads as used.
	out, err = a.Client.CallContract(t.Context(), ethereum.CallMsg{To: &token, Data: usdc.PackAuthorizationState(from, auth.Nonce)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if used, err := usdc.UnpackAuthorizationState(out); err != nil || !used {
		t.Fatalf("authorizationState = %v, %v; want used", used, err)
	}
	a.Mint(from, 10_004_999)
	hash := a.Send(ethereum.CallMsg{From: a.Deployer, To: &token, Data: data, Gas: 200_000})
	if r := a.WaitMined(hash); r.Status != types.ReceiptStatusFailed {
		t.Fatalf("replay status = %d, want failed", r.Status)
	}
}
