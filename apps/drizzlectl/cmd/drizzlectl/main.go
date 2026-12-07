// Command drizzlectl is the operator CLI: sign up, log in, issue cards and sub-accounts, fund an account, tap a card, play the
// card scenarios and read a balance. Run it with no arguments for the commands.
package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/closeday"
	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/fund"
	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/internal/cli"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

func main() { os.Exit(run()) }

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	dir, err := os.UserConfigDir()
	if err != nil {
		_, _ = os.Stderr.WriteString("drizzlectl: no user config directory: " + err.Error() + "\n")
		return 1
	}
	d := cli.Deps{
		Getenv:    os.Getenv,
		HTTP:      &http.Client{Timeout: 5 * time.Minute}, // a scenario of 200 taps takes more than a minute
		ConfigDir: filepath.Join(dir, "drizzlectl"),
		Clock:     clock.System(),
		DialLedger: func(target string) (fund.Ledger, func() error, error) {
			// Plaintext gRPC: the ledger is on the same host or network in v1 (ADR 0056).
			conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				return nil, nil, err
			}
			return ledgerv1.NewLedgerServiceClient(conn), conn.Close, nil
		},
		DialPour: func(target string) (closeday.Pour, func() error, error) {
			// Plaintext gRPC, like the ledger: pour's ops port is local or on the demo network.
			conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				return nil, nil, err
			}
			return pourv1.NewPourServiceClient(conn), conn.Close, nil
		},
		DialPourOps: func(target string) (cli.PourOps, func() error, error) {
			conn, err := dialPlain(target)
			if err != nil {
				return nil, nil, err
			}
			return pourv1.NewPourServiceClient(conn), conn.Close, nil
		},
		DialTreasury: func(target string) (cli.Treasury, func() error, error) {
			conn, err := dialPlain(target)
			if err != nil {
				return nil, nil, err
			}
			return treasuryv1.NewTreasuryServiceClient(conn), conn.Close, nil
		},
		DialRecon: func(target string) (cli.Recon, func() error, error) {
			conn, err := dialPlain(target)
			if err != nil {
				return nil, nil, err
			}
			return reconv1.NewReconServiceClient(conn), conn.Close, nil
		},
		Poll:   250 * time.Millisecond,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}
	if u, err := user.Current(); err == nil {
		d.Operator = u.Username
	}
	return cli.Run(ctx, os.Args[1:], d)
}

// dialPlain opens a plaintext gRPC connection: the ops ports are local or on the demo network, like the ledger's.
func dialPlain(target string) (*grpc.ClientConn, error) {
	return grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
}
