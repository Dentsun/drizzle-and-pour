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
	reconv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/recon/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/opsauth"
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
	reconAddr      = "127.0.0.1:9151"
	bankSimAddr    = "127.0.0.1:9161"
	// SignerAddr is always a container: no host process listens here. It serves only mTLS clients named treasury.
	SignerAddr = "127.0.0.1:9141"
)

// chainURL is the Compose Anvil, which the host-process treasury and the tests share; DRIZZLE_ANVIL_PORT moves it like Compose.
func chainURL() string {
	return "http://" + net.JoinHostPort("127.0.0.1", envOr("DRIZZLE_ANVIL_PORT", "8545"))
}

// prometheusURL is the obs stack's Prometheus; DRIZZLE_PROMETHEUS_PORT moves it like Compose.
func prometheusURL() string {
	return "http://" + net.JoinHostPort("127.0.0.1", envOr("DRIZZLE_PROMETHEUS_PORT", "9090"))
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
	// BankSimURL is bank-sim, the customers' and Drizzle's simulated bank.
	BankSimURL string
	// PrometheusURL is the obs stack's Prometheus, which scrapes the services' OTel metrics from the Collector.
	PrometheusURL string
	// ChainURL is the Compose Anvil's JSON-RPC endpoint; treasury and the tests read the same chain.
	ChainURL string
	// MerchantKey is Shop3's acquirer API key for this run, random like the other secrets.
	MerchantKey string
	Ledger      ledgerv1.LedgerServiceClient
	Pour        pourv1.PourServiceClient
	Treasury    treasuryv1.TreasuryServiceClient
	Recon       reconv1.ReconServiceClient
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
	name, bin, dir, log, addr string
	env                       []string
	cmd                       *exec.Cmd
	done                      chan struct{}
}

// ExternalEnv, set to 1, makes Start use the services that are already running instead of starting its own.
const ExternalEnv = "DRIZZLE_E2E_EXTERNAL"

// suiteIPBurst is accounts-api's per-address sign-up and log-in burst for a test run (DRIZZLE_ACCOUNTS_IP_BURST); make
// test-e2e passes the same value to the Compose stack it attaches to.
const suiteIPBurst = "10000"

// Start builds and starts ledger, policy, accounts-api, card-auth, network-sim, bank-sim, pour, treasury and recon, in
// that order, and waits for each to listen. Call Stop when done. It returns ErrInfraDown when the Compose stack (Postgres, Kafka, Connect, Temporal, Anvil
// or the signer) is missing.
func Start(ctx context.Context) (*Stack, error) {
	if err := checkInfra(); err != nil {
		return nil, err
	}
	if os.Getenv(ExternalEnv) == "1" {
		return attach(ctx)
	}
	for _, a := range []string{ledgerAddr, ledgerMetrics, policyAddr, accountsAddr, cardAuthAddr, networkSimAddr, bankSimAddr, pourAddr, treasuryAddr, reconAddr} {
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
	panKey, jwtKey, merchantKey, webhookSecret := randomHex(32), randomHex(32), randomHex(16), randomHex(16)
	s := &Stack{
		AccountsURL: "http://" + accountsAddr, NetworkSimURL: "http://" + networkSimAddr, ChainURL: chainURL(), MerchantKey: merchantKey, dir: dir,
		BankSimURL: "http://" + bankSimAddr, PrometheusURL: prometheusURL(),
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
			"DRIZZLE_ACCOUNTS_BANK_WEBHOOK_SECRET=" + webhookSecret, "DRIZZLE_TREASURY_TARGET=" + treasuryAddr,
			// Every customer signs up and logs in from this one address; the suites make more than the per-address burst.
			"DRIZZLE_ACCOUNTS_IP_BURST=" + suiteIPBurst,
			"DRIZZLE_KAFKA_BROKERS=" + net.JoinHostPort("localhost", envOr("DRIZZLE_KAFKA_PORT", "19092")),
		}},
		{"card-auth", "./services/card-auth/cmd/card-auth", cardAuthAddr, []string{
			"DRIZZLE_CARD_AUTH_ADDR=" + cardAuthAddr, "DRIZZLE_PAN_HMAC_KEY=" + panKey, "DRIZZLE_LEDGER_TARGET=" + ledgerAddr, "DRIZZLE_POLICY_TARGET=" + policyAddr,
		}},
		{"network-sim", "./sims/network-sim/cmd/network-sim", networkSimAddr, []string{
			"DRIZZLE_NETWORK_SIM_ADDR=" + networkSimAddr, "DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR=" + cardAuthAddr,
			"DRIZZLE_NETWORK_SIM_MERCHANT_KEYS=" + shopMerchantID + "=" + merchantKey, "DRIZZLE_NETWORK_SIM_RPC_URL=" + chainURL(),
		}},
		{"bank-sim", "./sims/bank-sim/cmd/bank-sim", bankSimAddr, []string{
			"DRIZZLE_BANK_SIM_ADDR=" + bankSimAddr, "DRIZZLE_BANK_SIM_WEBHOOK_URL=http://" + accountsAddr + "/v1/webhooks/bank", "DRIZZLE_BANK_SIM_WEBHOOK_SECRET=" + webhookSecret,
		}},
		{"pour", "./services/pour/cmd/pour", pourAddr, []string{
			"DRIZZLE_POUR_ADDR=" + pourAddr, "DRIZZLE_PAN_HMAC_KEY=" + panKey, "DRIZZLE_LEDGER_TARGET=" + ledgerAddr, "DRIZZLE_POLICY_TARGET=" + policyAddr,
			"DRIZZLE_NETWORK_SIM_URL=http://" + networkSimAddr, "DRIZZLE_TEMPORAL_TARGET=" + net.JoinHostPort("localhost", envOr("DRIZZLE_TEMPORAL_PORT", "7233")),
			"DRIZZLE_POUR_TREASURY_TARGET=" + treasuryAddr, "DRIZZLE_POUR_RECON_TARGET=" + reconAddr,
			// network-sim sees the payment 10 blocks after it is mined; 2m keeps a missed confirmation from stalling a run.
			"DRIZZLE_POUR_NETWORK_CONFIRM_TIMEOUT=2m",
		}},
		// The chain URL is set here, not inherited: a testnet URL in the developer's environment must not reach the e2e run.
		{"treasury", "./services/treasury/cmd/treasury", treasuryAddr, []string{
			"DRIZZLE_TREASURY_ADDR=" + treasuryAddr, "DRIZZLE_LEDGER_TARGET=" + ledgerAddr, "DRIZZLE_SIGNER_TARGET=" + SignerAddr,
			"DRIZZLE_CHAIN_RPC_URL=" + chainURL(), "DRIZZLE_TEMPORAL_TARGET=" + net.JoinHostPort("localhost", envOr("DRIZZLE_TEMPORAL_PORT", "7233")),
			// The dev certificates make certs writes (run by host-stack); the signer container reads certs-init's copies.
			"DRIZZLE_TREASURY_TLS_CERT=" + filepath.Join(root, "deploy", "certs", "dev", "treasury.pem"),
			"DRIZZLE_TREASURY_TLS_KEY=" + filepath.Join(root, "deploy", "certs", "dev", "treasury-key.pem"),
			"DRIZZLE_TREASURY_TLS_CA=" + filepath.Join(root, "deploy", "certs", "dev", "ca.pem"),
			// The local mock ramp provider, as in Compose; the chain stack's token-deploy gives it its float.
			"DRIZZLE_TREASURY_RAMP_PROVIDER_ADDRESS=" + RampProviderAddress().Hex(), "DRIZZLE_TREASURY_RAMP_BANK_SIM_URL=http://" + bankSimAddr,
		}},
		{"recon", "./services/recon/cmd/recon", reconAddr, []string{
			"DRIZZLE_RECON_ADDR=" + reconAddr, "DRIZZLE_LEDGER_TARGET=" + ledgerAddr, "DRIZZLE_POUR_TARGET=" + pourAddr, "DRIZZLE_TREASURY_TARGET=" + treasuryAddr,
			"DRIZZLE_NETWORK_SIM_URL=http://" + networkSimAddr, "DRIZZLE_KAFKA_BROKERS=" + net.JoinHostPort("localhost", envOr("DRIZZLE_KAFKA_PORT", "19092")),
			"DRIZZLE_RECON_BANK_SIM_TARGET=http://" + bankSimAddr,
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
		p, err := startProc(&proc{name: svc.name, bin: bin, dir: root, log: filepath.Join(dir, svc.name+".log"), addr: svc.wait, env: svc.env})
		if err != nil {
			s.Stop()
			return nil, err
		}
		s.procs = append(s.procs, p)
		if err := waitListening(ctx, p, 90*time.Second); err != nil {
			s.Dump(os.Stderr)
			s.Stop()
			return nil, err
		}
	}
	if err := s.dialClients(); err != nil {
		s.Stop()
		return nil, err
	}
	if err := s.interchangeOff(ctx); err != nil {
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
	for _, a := range []string{ledgerAddr, ledgerMetrics, policyAddr, accountsAddr, cardAuthAddr, networkSimAddr, bankSimAddr, pourAddr, treasuryAddr, reconAddr, SignerAddr} {
		if err := waitDial(ctx, a, 30*time.Second); err != nil {
			return nil, fmt.Errorf("harness: %s=1 but %s is not listening, is the services stack up? %w", ExternalEnv, a, err)
		}
	}
	s := &Stack{
		AccountsURL: "http://" + accountsAddr, NetworkSimURL: "http://" + networkSimAddr, ChainURL: chainURL(), MerchantKey: merchantKey,
		BankSimURL: "http://" + bankSimAddr, PrometheusURL: prometheusURL(),
		LedgerMetricsURL: "http://" + ledgerMetrics + "/metrics",
		KafkaBrokers:     []string{net.JoinHostPort("localhost", envOr("DRIZZLE_KAFKA_PORT", "19092"))},
		TempoURL:         "http://" + net.JoinHostPort("127.0.0.1", envOr("DRIZZLE_TEMPO_PORT", "3200")),
	}
	if err := s.dialClients(); err != nil {
		s.Stop()
		return nil, err
	}
	if err := s.interchangeOff(ctx); err != nil {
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

// dialClients connects to the services' gRPC. Calls to pour and recon carry DRIZZLE_OPS_USER and DRIZZLE_OPS_PASSWORD
// when they are set, so a stack that requires ops auth is reachable too.
func (s *Stack) dialClients() error {
	opsAuth, err := opsauth.FromEnv()
	if err != nil {
		return err
	}
	none := grpc.EmptyDialOption{}
	for _, c := range []struct {
		target string
		auth   grpc.DialOption
		set    func(*grpc.ClientConn)
	}{
		{ledgerAddr, none, func(c *grpc.ClientConn) { s.Ledger = ledgerv1.NewLedgerServiceClient(c) }},
		{pourAddr, opsAuth.DialOption(), func(c *grpc.ClientConn) { s.Pour = pourv1.NewPourServiceClient(c) }},
		{treasuryAddr, none, func(c *grpc.ClientConn) { s.Treasury = treasuryv1.NewTreasuryServiceClient(c) }},
		{reconAddr, opsAuth.DialOption(), func(c *grpc.ClientConn) { s.Recon = reconv1.NewReconServiceClient(c) }},
	} {
		conn, err := grpc.NewClient(c.target, grpc.WithTransportCredentials(insecure.NewCredentials()), c.auth)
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

// WaitExited waits until the named host process has exited by itself and returns its exit code. Only a host-mode Stack
// has processes.
func (s *Stack) WaitExited(name string, within time.Duration) (int, error) {
	p, err := s.proc(name)
	if err != nil {
		return 0, err
	}
	select {
	case <-p.done:
		return p.cmd.ProcessState.ExitCode(), nil
	case <-time.After(within):
		return 0, fmt.Errorf("harness: %s still running after %s", name, within)
	}
}

// Restart starts the named host process again, with the same binary and environment, once it has exited, and waits for
// it to listen. Its log goes on in the same file.
func (s *Stack) Restart(ctx context.Context, name string) error {
	p, err := s.proc(name)
	if err != nil {
		return err
	}
	select {
	case <-p.done:
	default:
		return fmt.Errorf("harness: %s is still running; Restart only follows an exit", name)
	}
	np, err := startProc(p)
	if err != nil {
		return err
	}
	for i := range s.procs {
		if s.procs[i] == p {
			s.procs[i] = np
		}
	}
	return waitListening(ctx, np, 90*time.Second)
}

func (s *Stack) proc(name string) (*proc, error) {
	for _, p := range s.procs {
		if p.name == name {
			return p, nil
		}
	}
	return nil, fmt.Errorf("harness: no host process %q (with %s=1 the services are containers)", name, ExternalEnv)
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

// startProc starts the binary spec names and returns the running process. The log is appended to, so a restarted
// process keeps what the one before it wrote.
func startProc(spec *proc) (*proc, error) {
	logFile, err := os.OpenFile(spec.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // a path under the run's own temporary directory
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(spec.bin) //nolint:gosec // the binary this harness just built
	cmd.Dir = spec.dir
	cmd.Env = append(os.Environ(), spec.env...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("harness: start %s: %w", spec.name, err)
	}
	p := &proc{name: spec.name, bin: spec.bin, dir: spec.dir, log: spec.log, addr: spec.addr, env: spec.env, cmd: cmd, done: make(chan struct{})}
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

func waitListening(ctx context.Context, p *proc, within time.Duration) error {
	addr := p.addr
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
		{"127.0.0.1", strings.TrimPrefix(SignerAddr, "127.0.0.1:")},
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
