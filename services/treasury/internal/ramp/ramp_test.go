package ramp_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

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
