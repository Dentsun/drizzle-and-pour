// Package cli is drizzlectl's command layer. It holds no logic of its own: each command is a call to accounts-api,
// network-sim or the ledger's funding posting, with the reply printed as plain lines (ADR 0056).
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/fund"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

const (
	defaultAccountsURL  = "http://127.0.0.1:8090"
	defaultLedgerTarget = "127.0.0.1:9101"
	defaultPourTarget   = "127.0.0.1:9121"
	defaultSimURL       = "http://127.0.0.1:8091"
	defaultMerchant     = "SIMCOFFEE000001" // MCC 5814
)

const usage = `usage: drizzlectl <command> [flags]

  signup   --email E --password P
  login    --email E --password P        stores a 15-minute session under the user's config directory
  card issue   --account ID
  sub-account create --account ID --name N --ref R [--allocate 20.00]
  fund     --account ID --amount 100.00 --key K [--reason R] [--authorized-by A]
  tap      --card NUMBER --expiry YYMM --amount 4.50 [--merchant ID]
  status   --account ID
  scenario NAME                          approved-tap, decline-matrix, duplicate-request, race-last-funds, reversal
  capture  --lifecycle ID --amount 5.40 [--final=false]
                                         queue a clearing record on network-sim's open business date
  close-day [--days N]                   cut the open day's file and have pour close it, N days in a row (1 to 31)

environment: DRIZZLE_ACCOUNTS_URL (` + defaultAccountsURL + `), DRIZZLE_LEDGER_TARGET (` + defaultLedgerTarget + `), DRIZZLE_NETWORK_SIM_URL (` + defaultSimURL + `), DRIZZLE_POUR_TARGET (` + defaultPourTarget + `)`

// Deps is everything a command touches outside the process, so a test can replace each part.
type Deps struct {
	Getenv     func(string) string
	HTTP       *http.Client
	ConfigDir  string // holds session.json
	Clock      clock.Clock
	DialLedger func(target string) (fund.Ledger, func() error, error)
	DialPour   func(target string) (closeday.Pour, func() error, error)
	Operator   string        // who funding is attributed to; empty means "drizzlectl"
	Poll       time.Duration // the wait between taps while a scenario waits for policy
	Stdout     io.Writer
	Stderr     io.Writer
}

type app struct {
	Deps
	accountsURL, ledgerTarget, simURL, pourTarget string
}

// usageError is a mistake in how the command was called: it exits 2 and prints the usage.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

// Run executes one command and returns the process exit code: 0 done, 1 failed, 2 misused.
func Run(ctx context.Context, args []string, d Deps) int {
	a := &app{Deps: d}
	a.accountsURL = a.env("DRIZZLE_ACCOUNTS_URL", defaultAccountsURL)
	a.ledgerTarget = a.env("DRIZZLE_LEDGER_TARGET", defaultLedgerTarget)
	a.simURL = a.env("DRIZZLE_NETWORK_SIM_URL", defaultSimURL)
	a.pourTarget = a.env("DRIZZLE_POUR_TARGET", defaultPourTarget)
	if a.Operator == "" {
		a.Operator = "drizzlectl"
	}
	err := a.dispatch(ctx, args)
	var misuse usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &misuse):
		_, _ = fmt.Fprintf(a.Stderr, "drizzlectl: %v\n\n%s\n", err, usage)
		return 2
	default:
		_, _ = fmt.Fprintf(a.Stderr, "drizzlectl: %v\n", err)
		return 1
	}
}

func (a *app) env(name, def string) string {
	if v := a.Getenv(name); v != "" {
		return strings.TrimRight(v, "/")
	}
	return def
}

func (a *app) dispatch(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError{"no command"}
	}
	name, rest := args[0], args[1:]
	switch name {
	case "signup":
		return a.signup(ctx, rest)
	case "login":
		return a.login(ctx, rest)
	case "card":
		return a.sub(ctx, name, rest, map[string]func(context.Context, []string) error{"issue": a.cardIssue})
	case "sub-account":
		return a.sub(ctx, name, rest, map[string]func(context.Context, []string) error{"create": a.subaccountCreate})
	case "fund":
		return a.fund(ctx, rest)
	case "tap":
		return a.tap(ctx, rest)
	case "status":
		return a.status(ctx, rest)
	case "scenario":
		return a.scenario(ctx, rest)
	case "capture":
		return a.capture(ctx, rest)
	case "close-day":
		return a.closeDay(ctx, rest)
	}
	return usageError{fmt.Sprintf("unknown command %q", name)}
}

func (a *app) sub(ctx context.Context, group string, args []string, subs map[string]func(context.Context, []string) error) error {
	if len(args) > 0 {
		if run, ok := subs[args[0]]; ok {
			return run(ctx, args[1:])
		}
	}
	return usageError{fmt.Sprintf("%s: unknown or missing subcommand", group)}
}

// flags parses args into a FlagSet that takes no positional arguments, and checks every name in required was given.
func flags(name string, args []string, required []string, define func(*flag.FlagSet)) (*flag.FlagSet, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	define(fs)
	if err := fs.Parse(args); err != nil {
		return nil, usageError{name + ": " + err.Error()}
	}
	if fs.NArg() != 0 {
		return nil, usageError{fmt.Sprintf("%s: unexpected argument %q", name, fs.Arg(0))}
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	for _, r := range required {
		if !given[r] || fs.Lookup(r).Value.String() == "" {
			return nil, usageError{fmt.Sprintf("%s: --%s is required", name, r)}
		}
	}
	return fs, nil
}

func (a *app) printf(format string, v ...any) { _, _ = fmt.Fprintf(a.Stdout, format, v...) }
