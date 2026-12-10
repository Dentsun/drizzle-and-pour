// Package cli is drizzlectl's command layer. It holds no logic of its own: each command is a call to accounts-api,
// network-sim, the ledger, pour, treasury or recon, a mint on the local chain, or the card scenario steps in
// apps/drizzlectl/scenarios, with the reply printed as plain lines (ADR 0056).
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/fund"
	cardscen "github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/scenarios"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

const (
	defaultAccountsURL    = "http://127.0.0.1:8090"
	defaultLedgerTarget   = "127.0.0.1:9101"
	defaultPourTarget     = "127.0.0.1:9121"
	defaultTreasuryTarget = "127.0.0.1:9131"
	defaultReconTarget    = "127.0.0.1:9151"
	defaultSimURL         = "http://127.0.0.1:8091"
	defaultBankSimURL     = "http://127.0.0.1:9161"
	defaultCardAuthTarget = "127.0.0.1:8583"
	defaultMerchant       = cardscen.CoffeeShop
)

const usage = `usage: drizzlectl <command> [flags]

  signup   --email E --password P
  login    --email E --password P        stores a 15-minute session under the user's config directory
  card issue   --account ID
  card update  --card ID [--block-mcc 7995,5813] [--daily-limit 50.00]
                                         set the card's blocked categories and daily limit
  sub-account create --account ID --name N --ref R [--allocate 20.00]
  fund     --account ID --amount 100.00 --key K [--reason R] [--authorized-by A]
                                         an operator posting on the ledger; --via ach sends a bank transfer from bank-sim
                                         instead and waits until it is posted (no --reason or --authorized-by)
  tap      --card NUMBER --expiry YYMM --amount 4.50 [--merchant ID] [--key K]
  status   --account ID                  posted, held and available in cents, the holds, and overdrawn when it is
  scenario NAME                          play a scenario and check it; NAME is a cli one from scenario list
  scenario list                          every scenario, and whether it runs here or with a make target
  capture  --lifecycle ID --amount 5.40 [--final=false] [--key K]
                                         queue a clearing record on network-sim's open business date
  close-day [--days N]                   cut the open day's file and have pour close it, N days in a row (1 to 31)
  payouts  [--from YYYY-MM-DD] [--to YYYY-MM-DD]
                                         the outside shop's payouts from network-sim, one line per business date; the
                                         range defaults to the seven days to today (UTC), at most 31 days
  faults [JSON]                          network-sim's fault switches; a JSON object replaces them all, '{}' clears them
  deposit-address --account ID           the account's USDC deposit address, from treasury
  treasury balances                      treasury's address, USDC balances and dust at its newest confirmed block
  treasury topup --amount 500.00         mint MockUSDC to treasury on the local chain (31337) and give it gas
  treasury ramp-faults [--delay-ms N] [--fail-next N]
                                         set the mock ramp provider's delay and injected failures (a flag left out is
                                         off); refused unless the provider is the local mock
  resume-day --date YYYY-MM-DD           wake a blocked day close so it re-checks and goes on
  retry-settlement --date D --note N     pay a day again after its transfer failed or was cancelled
  resolve-unverified --date D --note N   settle a day's unverified transfer by its nonce (confirm it or cancel it)
  exceptions [--date D] [--open]         list recon's exceptions
  resolve  --id ID --note N              close an exception with a note
  version                                this build's version, Go version and commit
  help                                   this text (also --help and -h)

environment: DRIZZLE_ACCOUNTS_URL (` + defaultAccountsURL + `), DRIZZLE_LEDGER_TARGET (` + defaultLedgerTarget + `), DRIZZLE_NETWORK_SIM_URL (` + defaultSimURL + `), DRIZZLE_BANK_SIM_URL (` + defaultBankSimURL + `), DRIZZLE_POUR_TARGET (` + defaultPourTarget + `),
             DRIZZLE_TREASURY_TARGET (` + defaultTreasuryTarget + `), DRIZZLE_RECON_TARGET (` + defaultReconTarget + `), DRIZZLE_CARD_AUTH_TARGET (` + defaultCardAuthTarget + `), DRIZZLE_CHAIN_RPC_URL (` + defaultChainRPC + `), DRIZZLE_USDC_ADDRESS,
             DRIZZLE_NETWORK_SIM_MERCHANT_KEYS (the outside shop's acquirer key, for scenario outside-merchant and payouts)`

// Deps is everything a command touches outside the process, so a test can replace each part.
type Deps struct {
	Getenv     func(string) string
	HTTP       *http.Client
	ConfigDir  string // holds session.json
	Clock      clock.Clock
	DialLedger func(target string) (fund.Ledger, func() error, error)
	DialPour   func(target string) (closeday.Pour, func() error, error)
	// DialPourOps, DialTreasury and DialRecon connect the operator commands to the services' ops gRPC.
	DialPourOps  func(target string) (PourOps, func() error, error)
	DialTreasury func(target string) (Treasury, func() error, error)
	DialRecon    func(target string) (Recon, func() error, error)
	Operator     string                          // who funding is attributed to; empty means "drizzlectl"
	BuildInfo    func() (*debug.BuildInfo, bool) // the binary's build information; nil reads this binary's own
	Poll         time.Duration                   // the wait between taps while a scenario waits for policy
	Stdout       io.Writer
	Stderr       io.Writer
}

type app struct {
	Deps
	accountsURL, ledgerTarget, simURL, bankSimURL, pourTarget, treasuryTarget, reconTarget, cardAuthTarget string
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
	a.bankSimURL = a.env("DRIZZLE_BANK_SIM_URL", defaultBankSimURL)
	a.pourTarget = a.env("DRIZZLE_POUR_TARGET", defaultPourTarget)
	a.treasuryTarget = a.env("DRIZZLE_TREASURY_TARGET", defaultTreasuryTarget)
	a.reconTarget = a.env("DRIZZLE_RECON_TARGET", defaultReconTarget)
	a.cardAuthTarget = a.env("DRIZZLE_CARD_AUTH_TARGET", defaultCardAuthTarget)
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
	case "help", "--help", "-h":
		a.printf("%s\n", usage)
		return nil
	case "version":
		return a.version()
	case "signup":
		return a.signup(ctx, rest)
	case "login":
		return a.login(ctx, rest)
	case "card":
		return a.sub(ctx, name, rest, map[string]func(context.Context, []string) error{"issue": a.cardIssue, "update": a.cardUpdate})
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
	case "payouts":
		return a.payouts(ctx, rest)
	case "faults":
		return a.faults(ctx, rest)
	case "deposit-address":
		return a.depositAddress(ctx, rest)
	case "treasury":
		return a.sub(ctx, name, rest, map[string]func(context.Context, []string) error{"balances": a.treasuryBalances, "topup": a.topUp, "ramp-faults": a.rampFaults})
	case "resume-day":
		return a.resumeDay(ctx, rest)
	case "retry-settlement":
		return a.retrySettlement(ctx, rest)
	case "resolve-unverified":
		return a.resolveUnverified(ctx, rest)
	case "exceptions":
		return a.exceptions(ctx, rest)
	case "resolve":
		return a.resolve(ctx, rest)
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
