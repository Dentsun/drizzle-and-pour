// Package pourtest is pour's test harness: Postgres over platform/pgtest (one container per test binary, a migrated
// pour database per test), a fake network-sim that serves clearing files, a builder for those files, fake policy and
// ledger clients for posting, and a client for the Compose Temporal. Import it only from integration tests: it starts
// containers.
package pourtest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/services/pour/db/migrations"
)

var cfg = pgtest.Config{AppRole: "pour_app", Migrations: migrations.FS}

// Main starts Postgres, creates the pour_app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(pourtest.Main(m)) }, in a file tagged integration.
func Main(m *testing.M) int { return pgtest.Main(m, cfg) }

// DB is one migrated test database. Owner ran the migrations; AppPool opens pools as pour_app, the role the service uses.
type DB = pgtest.DB

// New creates a database, applies every migration and opens the owner pool. It closes with the test.
func New(t *testing.T) *DB {
	t.Helper()
	return pgtest.New(t)
}

// HMACSecret returns 32 random bytes for DRIZZLE_PAN_HMAC_KEY, new for every test.
func HMACSecret(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// NetworkSim is a fake network-sim serving GET /v1/clearing-files/{date}: the body set for the date, or 404 when none
// is set. It counts the GETs per date.
type NetworkSim struct {
	URL string

	mu    sync.Mutex
	files map[string][]byte
	gets  map[string]int
}

// StartNetworkSim starts the fake; it stops with the test.
func StartNetworkSim(t *testing.T) *NetworkSim {
	t.Helper()
	n := &NetworkSim{files: map[string][]byte{}, gets: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date, ok := strings.CutPrefix(r.URL.Path, "/v1/clearing-files/")
		if !ok || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		n.mu.Lock()
		n.gets[date]++
		body, found := n.files[date]
		n.mu.Unlock()
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	n.URL = srv.URL
	return n
}

// Serve sets the body served for date, replacing any earlier one (a corrected file).
func (n *NetworkSim) Serve(date string, body []byte) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.files[date] = body
}

// Gets is how many times date was requested.
func (n *NetworkSim) Gets(date string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.gets[date]
}

// Record is one clearing record as network-sim writes it, card number in the clear.
type Record struct {
	Seq              int32  `json:"seq"`
	LifecycleID      string `json:"lifecycle_id"`
	Kind             string `json:"kind"`
	PAN              string `json:"pan"`
	AmountMinor      int64  `json:"amount_minor"`
	Currency         string `json:"currency"`
	InterchangeMinor int64  `json:"interchange_minor"`
	Final            bool   `json:"final"`
	MCC              string `json:"mcc"`
	Merchant         string `json:"merchant"`
	ApprovalCode     string `json:"approval_code,omitempty"`
}

// Trailer is the file's last line.
type Trailer struct {
	Type             string `json:"type"`
	RecordCount      int    `json:"record_count"`
	PurchasesMinor   int64  `json:"purchases_minor"`
	RefundsMinor     int64  `json:"refunds_minor"`
	InterchangeMinor int64  `json:"interchange_minor"`
	NetMinor         int64  `json:"net_minor"`
	SHA256           string `json:"sha256"`
}

// File writes a clearing file as network-sim does: a header for headerDate, the records, and a correct trailer, which
// spoil (when not nil) may then change, to stand in for network-sim's faults.
func File(t *testing.T, headerDate string, records []Record, spoil func(*Trailer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	line := func(v any) {
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			t.Fatal(err)
		}
	}
	line(map[string]any{"type": "header", "file_id": "NS-" + headerDate, "business_date": headerDate, "version": 1})
	tr := Trailer{Type: "trailer", RecordCount: len(records)}
	for _, r := range records {
		line(struct {
			Type string `json:"type"`
			Record
		}{"record", r})
		if r.Kind == "refund" {
			tr.RefundsMinor += r.AmountMinor
		} else {
			tr.PurchasesMinor += r.AmountMinor
		}
		tr.InterchangeMinor += r.InterchangeMinor
	}
	tr.NetMinor = tr.PurchasesMinor - tr.RefundsMinor - tr.InterchangeMinor
	sum := sha256.Sum256(buf.Bytes())
	tr.SHA256 = hex.EncodeToString(sum[:])
	if spoil != nil {
		spoil(&tr)
	}
	line(tr)
	return buf.Bytes()
}

// BadTotal is network-sim's bad_control_total fault: the totals change and the hash still matches.
func BadTotal(tr *Trailer) { tr.PurchasesMinor++; tr.NetMinor++ }

// Temporal dials the Compose Temporal at 127.0.0.1:${DRIZZLE_TEMPORAL_PORT:-7233}, namespace default, and closes the
// client with the test. It skips when Temporal is not reachable, and fails instead when CI is set, so a CI job that
// forgot to start it cannot pass silently.
func Temporal(t *testing.T) client.Client {
	t.Helper()
	port := os.Getenv("DRIZZLE_TEMPORAL_PORT")
	if port == "" {
		port = "7233"
	}
	addr := net.JoinHostPort("127.0.0.1", port)
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second) //nolint:gosec // G704: the local Temporal port the test run names
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("Temporal not reachable at %s (%v): the CI job must start it first", addr, err)
		}
		t.Skipf("Temporal not reachable at %s (%v): run make up STACKS=\"postgres temporal\" first", addr, err)
	}
	_ = conn.Close()
	c, err := client.Dial(client.Options{HostPort: addr, Namespace: "default"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}
