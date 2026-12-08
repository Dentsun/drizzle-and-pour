package scenarios

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/jsonapi"
)

// BankTransferTwice: bank-sim delivers a $100.00 ACH webhook twice (its duplicate_webhook fault), and the customer's
// bank asks for the same transfer again under the same key. The account shows $100.00 once. It turns bank-sim's faults
// off when it ends: bank-sim cannot say which were on, so any other switch is off too.
var BankTransferTwice = Scenario{Name: "bank-transfer-twice", NoCard: true, Run: bankTransferTwice}

// postedWithin covers accounts-api acknowledging bank-sim's webhook, which is when a deposit is posted.
const postedWithin = time.Minute

func bankTransferTwice(ctx context.Context, s Stack, a Account, _ Card) (r Result, err error) {
	if err := s.setBankFaults(ctx, map[string]any{"duplicate_webhook": true}); err != nil {
		return r, err
	}
	defer func() {
		back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, s.setBankFaults(back, map[string]any{}))
	}()
	key := "scenario:" + uuid.NewString()
	first, err := s.bankTransfer(ctx, a, 10000, key, http.StatusCreated)
	if err != nil {
		return r, err
	}
	again, err := s.bankTransfer(ctx, a, 10000, key, http.StatusOK)
	if err != nil {
		return r, err
	}
	if again != first {
		return r, fmt.Errorf("the repeated transfer is %s, want bank-sim's first %s", again, first)
	}
	if err := s.await(ctx, "the ACH deposit is posted", postedWithin, func(ctx context.Context) (bool, error) {
		posted, _, err := s.balance(ctx, a)
		return posted == 10000, err
	}); err != nil {
		return r, err
	}
	// A repeated webhook arrives straight away; 20 polls (5s at drizzlectl's 250ms) give it time to land wrongly.
	for range 20 {
		if err := s.pause(ctx); err != nil {
			return r, err
		}
	}
	return r, s.wantBalance(ctx, a, 10000, 0)
}

func (s Stack) setBankFaults(ctx context.Context, faults map[string]any) error {
	return s.call(ctx, http.MethodPut, s.BankSimURL+"/v1/faults", "", faults, nil)
}

// bankTransfer has bank-sim record an inbound ACH credit for the account under key and send its webhook; want is 201
// for a new transfer and 200 for a repeat of the key. It returns bank-sim's transfer ID.
func (s Stack) bankTransfer(ctx context.Context, a Account, amountMinor int64, key string, want int) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	got, err := jsonapi.CallStatus(ctx, s.HTTP, http.MethodPost, s.BankSimURL+"/v1/transfers", "", key,
		map[string]any{"account_id": a.ID, "amount_minor": amountMinor}, &out)
	if err != nil {
		return "", err
	}
	if got != want {
		return "", fmt.Errorf("bank transfer %s answered HTTP %d, want %d", out.ID, got, want)
	}
	return out.ID, nil
}

// balance reads the account's posted and held minor units.
func (s Stack) balance(ctx context.Context, a Account) (posted, held int64, err error) {
	var b struct {
		Posted int64 `json:"posted_minor"`
		Held   int64 `json:"held_minor"`
	}
	err = s.call(ctx, http.MethodGet, s.AccountsURL+"/v1/accounts/"+url.PathEscape(a.ID), a.Bearer, nil, &b)
	return b.Posted, b.Held, err
}
