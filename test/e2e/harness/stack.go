// Package harness starts the Drizzle services as host processes for the end-to-end tests (ADR 0048). The tests need
// `make host-stack` to have run: Postgres, Kafka, Kafka Connect, Temporal, Anvil with the mock token and the signer (it needs
// cgo and SoftHSM2, so it is never a host process) are the containers, and the migrations and connectors are applied.
// Each service is built from source into a temporary directory and started with the same environment variables a
// deployment would set, so what runs is what ships. With DRIZZLE_E2E_EXTERNAL=1 nothing is started: the services are the
// containers of the services stack (ADR 0057) on their default host ports. Nothing here is imported by a service.
package harness

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/Dentsun/drizzle-and-pour/apps/drizzlectl/fund"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

// ErrInfraDown means Postgres, Kafka, Kafka Connect, Temporal, Anvil or the signer is not reachable: the Compose stack is not up.
var ErrInfraDown = errors.New("harness: the Compose stack is not running (make host-stack, or DRIZZLE_E2E_EXTERNAL=1 make test-e2e)")

// Host ports of the services. They are the defaults of each service's own configuration.
const (
	ledgerAddr     = "127.0.0.1:9101"
	ledgerMetrics  = "127.0.0.1:9102"
	policyAddr     = "127.0.0.1:9111"
	accountsAddr   = "127.0.0.1:8090"
	cardAuthAddr   = "127.0.0.1:8583"
	networkSimAddr = "127.0.0.1:8091"
	pourAddr       = "127.0.0.1:9121"
	treasuryAddr   = "127.0.0.1:9131"
	// signerAddr is always a container: no host process listens here.
	signerAddr = "127.0.0.1:9141"
)

// chainURL is the Compose Anvil, which the host-process treasury and the tests share; DRIZZLE_ANVIL_PORT moves it like Compose.
func chainURL() string {
	return "http://" + net.JoinHostPort("127.0.0.1", envOr("DRIZZLE_ANVIL_PORT", "8545"))
}

// InvariantInterval is how often the ledger checks its invariants in a harness run (its own default; each check scans
// the whole ledger, so a shorter one would compete with a load run for the database); the load test waits two of them
// after a run, so a check that began after the last tap has finished.
const InvariantInterval = time.Minute

// shopMerchantID is Shop3's merchant, whose acquirer key a run chooses.
const shopMerchantID = "SHOP30000000001"

// Stack is the running services and clients for the ones a test talks to.
type Stack struct {
	AccountsURL      string
	LedgerMetricsURL string
	// KafkaBrokers and TempoURL are where the test reads events and traces; they follow the same DRIZZLE_* port variables Compose does.
	KafkaBrokers  []string
	TempoURL      string
	NetworkSimURL string
	// ChainURL is the Compose Anvil's JSON-RPC endpoint; treasury and the tests read the same chain.
	ChainURL string
	// MerchantKey is Shop3's acquirer API key for this run, random like the other secrets.
	MerchantKey string
	Ledger      ledgerv1.LedgerServiceClient
	Pour        pourv1.PourServiceClient
	Treasury    treasuryv1.TreasuryServiceClient
	Funder      fund.Funder

	procs []*proc
	conns []*grpc.ClientConn
	dir   string
	// ctl is drizzlectl, built on first use (DrizzleCtl).
	ctl struct {
		once sync.Once
		bin  string
		dir  string
		err  error
	}
}

type proc struct {
	name string
	cmd  *exec.Cmd
	log  string
	done chan struct{}
}

// ExternalEnv, set to 1, makes Start use the services that are already running instead of starting its own.
const ExternalEnv = "DRIZZLE_E2E_EXTERNAL"

// Start builds and starts ledger, policy, accounts-api, card-auth, network-sim, pour and treasury, in that order, and waits for
// each to listen. Call Stop when done. It returns ErrInfraDown when the Compose stack (Postgres, Kafka, Connect, Temporal, Anvil
// or the signer) is missing.
func Start(ctx context.Context) (*Stack, error) {
	if err := checkInfra(); err != nil {
		return nil, err
	}
	if os.Getenv(ExternalEnv) == "1" {
		return attach(ctx)
	}
	for _, a := range []string{ledgerAddr, ledgerMetrics, policyAddr, accountsAddr, cardAuthAddr, networkSimAddr, pourAddr, treasuryAddr} {
		if c, err := net.DialTimeout("tcp", a, 300*time.Millisecond); err == nil {
			_ = c.Close()
			return nil, fmt.Errorf("harness: %s is already in use: stop the process that holds it before running the end-to-end tests", a)
		}
	}
	root, err := repoRoot()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "drizzle-e2e-")
	if err != nil {
		return nil, err
	}
	// Both are random per run so no literal sits in the repo, and accounts-api, policy and card-auth all read the one value.
	panKey, jwtKey, merchantKey := randomHex(32), randomHex(32), randomHex(16)
	s := &Stack{
		AccountsURL: "http://" + accountsAddr, NetworkSimURL: "http://" + networkSimAddr, ChainURL: chainURL(), MerchantKey: merchantKey, dir: dir,
		LedgerMetricsURL: "http://" + ledgerMetrics + "/metrics",
		KafkaBrokers:     []string{net.JoinHostPort("localhost", envOr("DRIZZLE_KAFKA_PORT", "19092"))},
		TempoURL:         "http://" + net.JoinHostPort("127.0.0.1", envOr("DRIZZLE_TEMPO_PORT", "3200")),
	}
	services := []struct {
		name, pkg, wait string
		env             []string
	}{
		{"ledger", "./services/ledger/cmd/ledger", ledgerAddr, []string{"DRIZZLE_LEDGER_ADDR=" + ledgerAddr, "DRIZZLE_LEDGER_METRICS_ADDR=" + ledgerMetrics, "DRIZZLE_LEDGER_INVARIANT_INTERVAL=" + InvariantInterval.String()}},
		{"policy", "./services/policy/cmd/policy", policyAddr, []string{"DRIZZLE_POLICY_ADDR=" + policyAddr}},
		{"accounts-api", "./services/accounts-api/cmd/accounts-api", accountsAddr, []string{
			"DRIZZLE_ACCOUNTS_ADDR=" + accountsAddr, "DRIZZLE_ACCOUNTS_JWT_KEY=" + jwtKey, "DRIZZLE_PAN_HMAC_KEY=" + panKey, "DRIZZLE_LEDGER_TARGET=" + ledgerAddr,
		}},
		{"card-auth", "./services/card-auth/cmd/card-auth", cardAuthAddr, []string{
			"DRIZZLE_CARD_AUTH_ADDR=" + cardAuthAddr, "DRIZZLE_PAN_HMAC_KEY=" + panKey, "DRIZZLE_LEDGER_TARGET=" + ledgerAddr, "DRIZZLE_POLICY_TARGET=" + policyAddr,
		}},
		{"network-sim", "./sims/network-sim/cmd/network-sim", networkSimAddr, []string{
			"DRIZZLE_NETWORK_SIM_ADDR=" + networkSimAddr, "DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR=" + cardAuthAddr,
			"DRIZZLE_NETWORK_SIM_MERCHANT_KEYS=" + shopMerchantID + "=" + merchantKey,
		}},
		{"pour", "./services/pour/cmd/pour", pourAddr, []string{
			"DRIZZLE_POUR_ADDR=" + pourAddr, "DRIZZLE_PAN_HMAC_KEY=" + panKey, "DRIZZLE_LEDGER_TARGET=" + ledgerAddr, "DRIZZLE_POLICY_TARGET=" + policyAddr,
			"DRIZZLE_NETWORK_SIM_URL=http://" + networkSimAddr, "DRIZZLE_TEMPORAL_TARGET=" + net.JoinHostPort("localhost", envOr("DRIZZLE_TEMPORAL_PORT", "7233")),
		}},
		// The chain URL is set here, not inherited: a testnet URL in the developer's environment must not reach the e2e run.
		{"treasury", "./services/treasury/cmd/treasury", treasuryAddr, []string{
			"DRIZZLE_TREASURY_ADDR=" + treasuryAddr, "DRIZZLE_LEDGER_TARGET=" + ledgerAddr, "DRIZZLE_SIGNER_TARGET=" + signerAddr,
			"DRIZZLE_CHAIN_RPC_URL=" + chainURL(), "DRIZZLE_TEMPORAL_TARGET=" + net.JoinHostPort("localhost", envOr("DRIZZLE_TEMPORAL_PORT", "7233")),
		}},
	}
	for _, svc := range services {
		bin := filepath.Join(dir, svc.name)
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		build := exec.CommandContext(ctx, "go", "build", "-o", bin, svc.pkg) //nolint:gosec // a package path from the table above
		build.Dir = root
		if out, err := build.CombinedOutput(); err != nil {
			s.Stop()
			return nil, fmt.Errorf("harness: go build %s: %w\n%s", svc.pkg, err, out)
		}
		p, err := startProc(svc.name, bin, root, filepath.Join(dir, svc.name+".log"), svc.env)
		if err != nil {
			s.Stop()
			return nil, err
		}
		s.procs = append(s.procs, p)
		if err := waitListening(ctx, p, svc.wait, 90*time.Second); err != nil {
			s.Dump(os.Stderr)
			s.Stop()
			return nil, err
		}
	}
	if err := s.dialClients(); err != nil {
		s.Stop()
		return nil, err
	}
	return s, nil
}

// attach uses the services of the services stack. The shop's acquirer key is the one the stack was started with
// (DRIZZLE_NETWORK_SIM_MERCHANT_KEYS, the variable Compose reads), because the harness did not generate it.
func attach(ctx context.Context) (*Stack, error) {
	merchantKey, err := shopKeyFrom(os.Getenv("DRIZZLE_NETWORK_SIM_MERCHANT_KEYS"))
	if err != nil {
		return nil, fmt.Errorf("harness: %s=1: %w", ExternalEnv, err)
	}
	for _, a := range []string{ledgerAddr, ledgerMetrics, policyAddr, accountsAddr, cardAuthAddr, networkSimAddr, pourAddr, treasuryAddr, signerAddr} {
		if err := waitDial(ctx, a, 30*time.Second); err != nil {
			return nil, fmt.Errorf("harness: %s=1 but %s is not listening, is the services stack up? %w", ExternalEnv, a, err)
		}
	}
	s := &Stack{
		AccountsURL: "http://" + accountsAddr, NetworkSimURL: "http://" + networkSimAddr, ChainURL: chainURL(), MerchantKey: merchantKey,
		LedgerMetricsURL: "http://" + ledgerMetrics + "/metrics",
		KafkaBrokers:     []string{net.JoinHostPort("localhost", envOr("DRIZZLE_KAFKA_PORT", "19092"))},
		TempoURL:         "http://" + net.JoinHostPort("127.0.0.1", envOr("DRIZZLE_TEMPO_PORT", "3200")),
	}
	if err := s.dialClients(); err != nil {
		s.Stop()
		return nil, err
	}
	return s, nil
}

// shopKeyFrom finds Shop3's key in an `ID=key,ID=key` list.
func shopKeyFrom(list string) (string, error) {
	for _, pair := range strings.Split(list, ",") {
		if id, key, ok := strings.Cut(strings.TrimSpace(pair), "="); ok && id == shopMerchantID && key != "" {
			return key, nil
		}
	}
	return "", fmt.Errorf("DRIZZLE_NETWORK_SIM_MERCHANT_KEYS has no %s entry (make test-e2e sets it)", shopMerchantID)
}

func (s *Stack) dialClients() error {
	for _, c := range []struct {
		target string
		set    func(*grpc.ClientConn)
	}{
		{ledgerAddr, func(c *grpc.ClientConn) { s.Ledger = ledgerv1.NewLedgerServiceClient(c) }},
		{pourAddr, func(c *grpc.ClientConn) { s.Pour = pourv1.NewPourServiceClient(c) }},
		{treasuryAddr, func(c *grpc.ClientConn) { s.Treasury = treasuryv1.NewTreasuryServiceClient(c) }},
	} {
		conn, err := grpc.NewClient(c.target, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return err
		}
		s.conns = append(s.conns, conn)
		c.set(conn)
	}
	s.Funder = fund.Funder{Ledger: s.Ledger, Clock: clock.System()}
	return nil
}

// Stop ends every process, last started first, and closes the clients.
func (s *Stack) Stop() {
	for _, c := range s.conns {
		_ = c.Close()
	}
	for i := len(s.procs) - 1; i >= 0; i-- {
		s.procs[i].stop()
	}
	_ = os.RemoveAll(s.dir)
	if s.ctl.dir != "" {
		_ = os.RemoveAll(s.ctl.dir)
	}
}

// Dump prints the last lines of every service's log, for a failing test.
func (s *Stack) Dump(w io.Writer) {
	for _, p := range s.procs {
		_, _ = fmt.Fprintf(w, "---- %s (last lines of %s)\n", p.name, p.log)
		for _, line := range tail(p.log, 25) {
			_, _ = fmt.Fprintln(w, line)
		}
	}
}

func startProc(name, bin, dir, logPath string, env []string) (*proc, error) {
	logFile, err := os.Create(logPath) //nolint:gosec // a path under the run's own temporary directory
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin) //nolint:gosec // the binary this harness just built
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("harness: start %s: %w", name, err)
	}
	p := &proc{name: name, cmd: cmd, log: logPath, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		_ = logFile.Close()
		close(p.done)
	}()
	return p, nil
}

// stop asks for a clean exit and kills the process when it does not come (Windows cannot signal a process).
func (p *proc) stop() {
	if err := p.cmd.Process.Signal(os.Interrupt); err != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.done:
	case <-time.After(15 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func waitDial(ctx context.Context, addr string, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			return c.Close()
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func waitListening(ctx context.Context, p *proc, addr string, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		select {
		case <-p.done:
			return fmt.Errorf("harness: %s exited before it listened on %s (see its log %s)", p.name, addr, p.log)
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond); err == nil {
			_ = c.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("harness: %s did not listen on %s within %s (see its log %s)", p.name, addr, within, p.log)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func checkInfra() error {
	host := envOr("DRIZZLE_PG_HOST", "localhost")
	for _, t := range []struct{ host, port string }{
		{host, envOr("DRIZZLE_PG_PORT", "5432")},
		{"localhost", envOr("DRIZZLE_KAFKA_PORT", "19092")},
		{"localhost", envOr("DRIZZLE_CONNECT_PORT", "19083")},
		{"localhost", envOr("DRIZZLE_TEMPORAL_PORT", "7233")},
		{"127.0.0.1", envOr("DRIZZLE_ANVIL_PORT", "8545")},
		{"127.0.0.1", strings.TrimPrefix(signerAddr, "127.0.0.1:")},
	} {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(t.host, t.port), 2*time.Second)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInfraDown, err)
		}
		_ = c.Close()
	}
	return nil
}

func repoRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("harness: cannot locate the source tree")
	}
	return filepath.Abs(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// tail returns the last n lines of a file; a missing file has none.
func tail(path string, n int) []string {
	f, err := os.Open(path) //nolint:gosec // a log this harness created
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		lines = append(lines, strings.TrimRight(sc.Text(), "\r"))
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return lines
}
