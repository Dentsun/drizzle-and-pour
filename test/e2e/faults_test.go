//go:build e2e

package e2e

import "testing"

// Duplicate messages: network-sim sends every 0100 twice with the same STAN. card-auth answers the copy from the first
// reply, so the tap holds its amount once.
func TestFaults_DuplicateMessagesGiveOneHoldAndOneReply(t *testing.T) {
	cust, c := funded(t, 10000)
	stack.SetFaults(t, map[string]any{"duplicate_messages": true})
	t.Cleanup(func() { stack.SetFaults(t, map[string]any{}) })

	tap := stack.Authorize(t, c, 450, coffeeShop)
	if tap.ResponseCode != "00" || tap.ApprovalCode == "" || tap.TimedOut {
		t.Fatalf("tap %+v, want one 00 with an approval code", tap)
	}
	wantBalance(t, cust, 10000, 450)
	if holds := stack.Holds(t, cust); len(holds) != 1 || holds[0].LifecycleID != tap.LifecycleID {
		t.Errorf("holds %+v, want one on lifecycle %s", holds, tap.LifecycleID)
	}
}
