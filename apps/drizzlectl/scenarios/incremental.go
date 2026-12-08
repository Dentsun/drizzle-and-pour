package scenarios

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"time"

	moov "github.com/moov-io/iso8583"

	"github.com/Dentsun/drizzle-and-pour/platform/iso8583"
)

// Incremental: $100.00 plus a $50.00 increment is one hold of $150.00; clearing $142.00 posts $142.00 and releases the
// hold.
var Incremental = Scenario{Name: "incremental", Funding: 20000, Run: incremental}

func incremental(ctx context.Context, s Stack, a Account, c Card) (r Result, err error) {
	if r.LifecycleID, err = s.tap(ctx, c, 10000); err != nil {
		return r, err
	}
	code, err := s.increment(ctx, r.LifecycleID, c, 5000)
	if err != nil {
		return r, err
	}
	if code != "00" {
		return r, fmt.Errorf("increment answered %q, want 00", code)
	}
	if err := s.wantBalance(ctx, a, 20000, 15000); err != nil {
		return r, err
	}
	if err := s.wantHolds(ctx, a, Hold{r.LifecycleID, 15000}); err != nil {
		return r, err
	}
	if err := s.capture(ctx, r.LifecycleID, 14200, true); err != nil {
		return r, err
	}
	if err := s.closed(ctx, &r); err != nil {
		return r, err
	}
	if err := s.wantBalance(ctx, a, 5800, 0); err != nil {
		return r, err
	}
	return r, s.wantHolds(ctx, a)
}

// increment sends an incremental 0100 (DE48 INC) for an approved lifecycle straight to card-auth and returns its
// response code. network-sim's control API cannot send one: it sends only a first authorization on a new lifecycle.
// The increment is on the lifecycle network-sim opened, so a capture against it is still queued through network-sim.
// shortcut: the 0100 goes straight to card-auth, not through network-sim; move it into network-sim when Shop3 or Allowance need incrementals (ADR 0067).
func (s Stack) increment(ctx context.Context, lifecycleID string, c Card, amountMinor int64) (string, error) {
	var stanBytes [4]byte
	if _, err := rand.Read(stanBytes[:]); err != nil {
		return "", err
	}
	// STANs of the simulator count up from 1; these start at 900000, so no (DE32, DE11, DE7) is shared.
	stan := fmt.Sprintf("%06d", 900000+binary.BigEndian.Uint32(stanBytes[:])%100000)
	msg := moov.NewMessage(iso8583.Spec())
	msg.MTI("0100")
	for de, v := range map[int]string{
		2: c.Number, 3: "000000", 4: fmt.Sprint(amountMinor), 7: s.Clock.Now().UTC().Format("0102150405"), 11: stan, 14: c.Expiry,
		18: coffeeMCC, 22: "071", 32: "100001", 37: fmt.Sprintf("%012s", stan), 41: "E2E00001", 42: coffeeShop, 43: "E2E harness",
		48: "INC", 49: "840", 62: lifecycleID,
	} {
		if err := msg.Field(de, v); err != nil {
			return "", fmt.Errorf("increment DE%d: cannot be set", de) // never the value: DE2 is a card number
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cl, err := iso8583.Dial(ctx, s.CardAuthAddr, nil)
	if err != nil {
		return "", fmt.Errorf("increment: dial card-auth at %s: %w", s.CardAuthAddr, err)
	}
	defer func() { _ = cl.Close() }()
	reply, err := cl.Send(ctx, msg)
	if err != nil {
		return "", fmt.Errorf("increment: no reply from card-auth: %w", err)
	}
	code, _ := reply.GetString(39)
	return code, nil
}
