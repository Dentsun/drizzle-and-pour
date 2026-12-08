package ramp_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/ramp"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

func TestRamp_OtherChain_Refused(t *testing.T) {
	acts := &transfer.Activities{Unlocked: &chain.EVM{}}
	if _, err := ramp.NewMock(1, nil, nil, acts, common.Address{}, common.Address{}, common.Address{}, clock.System()); err == nil {
		t.Fatal("NewMock on chain 1 was accepted")
	}
	if _, err := ramp.NewMock(chain.LocalChainID, nil, nil, &transfer.Activities{}, common.Address{}, common.Address{}, common.Address{}, clock.System()); err == nil {
		t.Fatal("NewMock without an unlocked signer was accepted")
	}
	if _, err := ramp.NewMock(chain.LocalChainID, nil, nil, acts, common.Address{}, common.Address{}, common.Address{}, clock.System()); err != nil {
		t.Fatalf("NewMock on Anvil's chain: %v", err)
	}
}

func newMock(t *testing.T) *ramp.Mock {
	t.Helper()
	m, err := ramp.NewMock(chain.LocalChainID, nil, nil, &transfer.Activities{Unlocked: &chain.EVM{}}, common.Address{}, common.Address{}, common.Address{}, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// The delay holds the send for its length; the injected failure then refuses before anything is stored (the nil pool
// would panic), counts as a provider failure, and is used up. A send whose context ends during the delay stops there.
func TestRampProvider_DelaySwitchSlowsTheSend(t *testing.T) {
	m := newMock(t)
	m.SetFaults(ramp.Faults{Delay: 50 * time.Millisecond, FailNext: 1})
	start := time.Now()
	_, err := m.Send(context.Background(), "ramp:liq:2026-12-04", 1)
	if took := time.Since(start); took < 50*time.Millisecond {
		t.Fatalf("send took %s, want at least the 50ms delay", took)
	}
	if !errors.Is(err, ramp.ErrFailed) {
		t.Fatalf("send with an injected failure: %v, want ErrFailed", err)
	}
	if f := m.Faults(); f.FailNext != 0 || f.Delay != 50*time.Millisecond {
		t.Fatalf("faults after the send %+v, want the failure used up and the delay kept", f)
	}

	m.SetFaults(ramp.Faults{Delay: time.Minute, FailNext: 1})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := m.Send(ctx, "ramp:liq:2026-12-04", 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("send cancelled during the delay: %v, want the context's error", err)
	}
	if f := m.Faults(); f.FailNext != 1 {
		t.Fatalf("faults %+v, want the failure still armed: a cancelled send never reached it", f)
	}
}

// A bank refusal (any 4xx) counts as a provider failure; a 5xx is retried uncounted.
func TestRamp_BankSim_RefusalCountsUnavailableRetries(t *testing.T) {
	var code int
	var gotKey, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Idempotency-Key")
		buf := make([]byte, 64)
		n, _ := r.Body.Read(buf)
		gotBody = string(buf[:n])
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"error":"insufficient_funds"}`))
	}))
	defer srv.Close()
	bank := ramp.NewBankSim(srv.URL)
	for _, c := range []struct {
		code    int
		ok      bool
		counted bool
	}{{201, true, false}, {200, true, false}, {422, false, true}, {409, false, true}, {400, false, true}, {503, false, false}, {500, false, false}} {
		code = c.code
		err := bank.Debit(context.Background(), "ramp:liq:2026-12-04", 4200)
		if (err == nil) != c.ok || errors.Is(err, ramp.ErrFailed) != c.counted {
			t.Errorf("%d: err %v, want ok %v counted %v", c.code, err, c.ok, c.counted)
		}
	}
	if gotKey != "ramp:liq:2026-12-04" || gotBody != `{"amount_minor":4200}` {
		t.Fatalf("request key %q body %q, want the order key and the amount", gotKey, gotBody)
	}
}
