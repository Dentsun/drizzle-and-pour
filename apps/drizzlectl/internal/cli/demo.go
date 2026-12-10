package cli

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"runtime/debug"
	"strings"
	"time"
)

// maxBankPolls bounds the wait for bank-sim's webhook to be acknowledged: 240 polls at the default 250ms is a minute.
const maxBankPolls = 240

// fundACH has bank-sim send an inbound transfer to the account, as the customer's bank would, and waits until accounts-api
// has acknowledged bank-sim's webhook, which is when the deposit is posted. The bank's Idempotency-Key is fund:<key>, so a
// repeat is the same transfer: bank-sim answers with its current status instead of sending a second one.
func (a *app) fundACH(ctx context.Context, key, account string, cents int64) error {
	body := struct {
		AccountID string `json:"account_id"`
		Amount    int64  `json:"amount_minor"`
	}{account, cents}
	var t struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	for range maxBankPolls {
		if err := a.call(ctx, "POST", a.bankSimURL+"/v1/transfers", "", "fund:"+key, body, &t); err != nil {
			return err
		}
		switch t.Status {
		case "delivered":
			a.printf("bank_transfer_id %s\nstatus %s\n", t.ID, t.Status)
			return nil
		case "failed":
			return fmt.Errorf("bank transfer %s failed: accounts-api refused its webhook, so nothing was added; fund again with a new --key", t.ID)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(a.Poll):
		}
	}
	return fmt.Errorf("bank transfer %s is still %s after %d polls: accounts-api has not acknowledged its webhook", t.ID, t.Status, maxBankPolls)
}

// cardUpdate sets a card's blocked categories and daily limit. Both are absolute values, so a repeat changes nothing.
func (a *app) cardUpdate(ctx context.Context, args []string) error {
	var id, mccs, daily string
	fs, err := flags("card update", args, []string{"card"}, func(fs *flag.FlagSet) {
		fs.StringVar(&id, "card", "", "")
		fs.StringVar(&mccs, "block-mcc", "", "")
		fs.StringVar(&daily, "daily-limit", "", "")
	})
	if err != nil {
		return err
	}
	patch := map[string]any{}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "block-mcc":
			blocked := []string{} // an empty value clears the list
			if mccs != "" {
				blocked = strings.Split(mccs, ",")
			}
			for _, m := range blocked {
				if len(m) != 4 || !digits(m) {
					err = usageError{fmt.Sprintf("card update: --block-mcc wants four-digit codes separated by commas, got %q", m)}
				}
			}
			patch["blocked_mccs"] = blocked
		case "daily-limit":
			if cents, perr := ParseAmount(daily); perr != nil {
				err = usageError{"card update: " + perr.Error()}
			} else {
				patch["daily_limit_minor"] = cents
			}
		}
	})
	if err != nil {
		return err
	}
	if len(patch) == 0 {
		return usageError{"card update: give --block-mcc or --daily-limit"}
	}
	bearer, err := a.loadSession()
	if err != nil {
		return err
	}
	if err := a.call(ctx, "PATCH", a.accountsURL+"/v1/cards/"+url.PathEscape(id), bearer, "", patch, nil); err != nil {
		return err
	}
	a.printf("card_id %s\nupdated\n", id)
	return nil
}

// version prints the program, its module version, the Go version and the commit it was built from.
func (a *app) version() error {
	read := a.BuildInfo
	if read == nil {
		read = debug.ReadBuildInfo
	}
	bi, ok := read()
	if !ok {
		a.printf("drizzlectl (no build information)\n")
		return nil
	}
	v := bi.Main.Version
	if v == "" {
		v = "(devel)"
	}
	line := fmt.Sprintf("drizzlectl %s %s", v, bi.GoVersion)
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			line += " commit " + s.Value[:min(12, len(s.Value))]
		case "vcs.modified":
			if s.Value == "true" {
				line += " (modified)"
			}
		}
	}
	a.printf("%s\n", line)
	return nil
}
