package treasurytest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/ramp"
)

// FakeBank is bank-sim's POST /v1/debits as an httptest.Server: the first debit of a key answers 201 and takes the
// amount once, a repeat with the same body answers 200 and takes nothing, the same key with another amount is 409.
// FailNext makes the next n requests answer a status instead and record nothing. Its URL goes in ramp.NewBankSim.
type FakeBank struct {
	*httptest.Server

	mu       sync.Mutex
	amounts  map[string]int64
	requests map[string]int
	effects  map[string]int
	failCode int
	failN    int
}

// NewFakeBank starts the server; it closes with the test.
func NewFakeBank(t *testing.T) *FakeBank {
	t.Helper()
	f := &FakeBank{amounts: map[string]int64{}, requests: map[string]int{}, effects: map[string]int{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.debit))
	t.Cleanup(f.Close)
	return f
}

func (f *FakeBank) debit(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	var in struct {
		AmountMinor int64 `json:"amount_minor"`
	}
	key := r.Header.Get("Idempotency-Key")
	if r.Method != http.MethodPost || r.URL.Path != "/v1/debits" || key == "" || json.NewDecoder(r.Body).Decode(&in) != nil || in.AmountMinor <= 0 {
		reply(http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests[key]++
	if f.failN > 0 {
		f.failN--
		reply(f.failCode, map[string]string{"error": http.StatusText(f.failCode)})
		return
	}
	if amount, ok := f.amounts[key]; ok {
		if amount != in.AmountMinor {
			reply(http.StatusConflict, map[string]string{"error": "idempotency_conflict"})
			return
		}
		reply(http.StatusOK, map[string]any{"amount_minor": amount})
		return
	}
	f.amounts[key] = in.AmountMinor
	f.effects[key]++
	reply(http.StatusCreated, map[string]any{"amount_minor": in.AmountMinor})
}

// FailNext makes the next n debits answer code and record nothing.
func (f *FakeBank) FailNext(code, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failCode, f.failN = code, n
}

// Requests is how many debits were asked for under key, failures and repeats included.
func (f *FakeBank) Requests(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[key]
}

// Effects is how many debits under key took money: at most one per key.
func (f *FakeBank) Effects(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.effects[key]
}

// Debited is the amount taken under key.
func (f *FakeBank) Debited(key string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.amounts[key]
}

// RampProvider is the mock ramp provider on Anvil account 5, holding float base units of the token (written to its
// balance slot: SetBalanceOf needs no mining, and mining is off), with the Env's transfer activities signing through
// the node.
func (e *Env) RampProvider(t *testing.T, float int64) (*ramp.Mock, common.Address) {
	t.Helper()
	provider := e.Anvil.Accounts[5]
	e.Anvil.SetBalanceOf(provider, float)
	e.Acts.Unlocked = e.Chain
	m, err := ramp.NewMock(anviltest.ChainID, e.Pool, e.Chain, e.Acts, provider, e.Anvil.Token, e.Treasury, e.Clock)
	if err != nil {
		t.Fatal(err)
	}
	return m, provider
}
