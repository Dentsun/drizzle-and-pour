package harness

import (
	"net/http"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// defaultRampProvider is Anvil's account 5, the local mock ramp provider Compose and the host-process treasury use.
const defaultRampProvider = "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc"

// RampProviderAddress is the mock ramp provider's wallet: DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS, else Anvil's account 5.
// Its transfers to treasury are the Ramp orders' USDC.
func RampProviderAddress() common.Address {
	return common.HexToAddress(envOr("DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS", defaultRampProvider))
}

// BankEntry is one line of bank-sim's statement.
type BankEntry struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`         // transfer, return or debit
	AmountMinor int64  `json:"amount_minor"` // negative for a return or a debit
	Ref         string `json:"ref"`          // a debit's Idempotency-Key
}

// BankStatement is bank-sim's statement: the closing balance is cumulative, the entries are the day's.
type BankStatement struct {
	ClosingMinor int64       `json:"closing_balance_minor"`
	Entries      []BankEntry `json:"entries"`
}

// BankTransfer has bank-sim record an inbound ACH credit for the customer's account under key and send its webhook to
// accounts-api; want is 201 for a new transfer and 200 for a repeat of the key. It returns bank-sim's transfer ID.
func (s *Stack) BankTransfer(t testing.TB, c Customer, amountMinor int64, key string, want int) string {
	t.Helper()
	var out struct {
		ID string `json:"id"`
	}
	callRaw(t, 30*time.Second, http.MethodPost, s.BankSimURL+"/v1/transfers", "", key,
		map[string]any{"account_id": c.AccountID, "amount_minor": amountMinor}, want, &out)
	return out.ID
}

// ReturnTransfer has bank-sim return an earlier transfer in full under returnID and send the return's webhook; want is
// 201 for a new return and 200 for a repeat of returnID.
func (s *Stack) ReturnTransfer(t testing.TB, transferID, returnID string, want int) {
	t.Helper()
	callWithin(t, 30*time.Second, http.MethodPost, s.BankSimURL+"/v1/returns", "", map[string]string{"transfer_id": transferID, "return_id": returnID}, want, nil)
}

// Statement reads bank-sim's statement for today (UTC), the date recon reads it for.
func (s *Stack) Statement(t testing.TB) BankStatement {
	t.Helper()
	var out BankStatement
	callWithin(t, 30*time.Second, http.MethodGet, s.BankSimURL+"/v1/statements/"+time.Now().UTC().Format(time.DateOnly), "", nil, http.StatusOK, &out)
	return out
}

// SetBankFaults replaces bank-sim's fault switches as a set: a switch left out is off.
func (s *Stack) SetBankFaults(t testing.TB, faults map[string]any) {
	t.Helper()
	callWithin(t, 30*time.Second, http.MethodPut, s.BankSimURL+"/v1/faults", "", faults, http.StatusOK, nil)
}

// Fund puts amountMinor on the customer's account the way a customer's bank does: bank-sim sends an ACH credit, and
// Fund waits until accounts-api has posted it. Every bank_cash posting then has its bank-sim entry, so recon's bank leg
// stays clean. It returns bank-sim's transfer ID.
func (s *Stack) Fund(t testing.TB, c Customer, amountMinor int64) string {
	t.Helper()
	before := s.Balance(t, c).Posted
	id := s.BankTransfer(t, c, amountMinor, "e2e:"+uuid.NewString(), http.StatusCreated)
	Eventually(t, "the ACH deposit is posted to the customer", time.Minute, func() bool { return s.Balance(t, c).Posted == before+amountMinor })
	return id
}
