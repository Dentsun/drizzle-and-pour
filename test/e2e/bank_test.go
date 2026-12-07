//go:build e2e

package e2e

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

// settleWait is how long a bank message gets to arrive before a test checks that a repeat changed nothing: bank-sim
// sends each webhook straight away and repeats only after a failure.
const settleWait = 5 * time.Second

// Bank transfer sent twice: bank-sim delivers the $100.00 ACH webhook twice (its duplicate_webhook fault), and the
// customer's bank asks for the same transfer again under the same key. The account shows $100.00 once, and bank_cash
// moved by $100.00 once.
func TestScenario_BankTransferSentTwice_CreditsOnce(t *testing.T) {
	stack.SetBankFaults(t, map[string]any{"duplicate_webhook": true})
	t.Cleanup(func() { stack.SetBankFaults(t, map[string]any{}) })
	cust := stack.NewCustomer(t)
	before, _ := stack.LedgerPosted(t)

	key := "e2e:" + uuid.NewString()
	id := stack.BankTransfer(t, cust, 10000, key, http.StatusCreated)
	if again := stack.BankTransfer(t, cust, 10000, key, http.StatusOK); again != id {
		t.Fatalf("the repeated transfer is %s, want bank-sim's first %s", again, id)
	}
	harness.Eventually(t, "the ACH deposit is posted", time.Minute, func() bool { return stack.Balance(t, cust).Posted == 10000 })
	time.Sleep(settleWait)

	wantBalance(t, cust, 10000, 0)
	if d := delta(t, before, "bank_cash"); d != 10000 {
		t.Errorf("bank_cash moved by %d, want 10000, once", d)
	}
	wantBalancedLedger(t)
}

// ACH return after a tap: a $100.00 deposit, a $40.00 tap that holds, then the bank returns the deposit (twice, same
// return). The return is applied once: posted is 0, available is -$40.00, the read says overdrawn, and bank_cash is back
// where it began.
func TestScenario_AchReturn_FlagsOverdrawn(t *testing.T) {
	cust := stack.NewCustomer(t)
	c := stack.IssueCard(t, cust)
	stack.ProbeUntil(t, c, 450, coffeeShop, "51")
	before, _ := stack.LedgerPosted(t)
	deposit := stack.Fund(t, cust, 10000)
	if tap := stack.Authorize(t, c, 4000, coffeeShop); tap.ResponseCode != "00" {
		t.Fatalf("tap answered %q, want 00", tap.ResponseCode)
	}
	wantBalance(t, cust, 10000, 4000)

	returnID := "e2e-return:" + uuid.NewString()
	stack.ReturnTransfer(t, deposit, returnID, http.StatusCreated)
	stack.ReturnTransfer(t, deposit, returnID, http.StatusOK)
	harness.Eventually(t, "the ACH return is posted", time.Minute, func() bool { return stack.Balance(t, cust).Posted == 0 })
	time.Sleep(settleWait)

	got := stack.Balance(t, cust)
	if got.Posted != 0 || got.Held != 4000 || got.Available != -4000 || !got.Overdrawn {
		t.Errorf("balance %+v, want posted 0, held 4000, available -4000 and overdrawn", got)
	}
	if d := delta(t, before, "bank_cash"); d != 0 {
		t.Errorf("bank_cash moved by %d, want 0: the deposit in and its return out, each once", d)
	}
	wantBalancedLedger(t)
}
