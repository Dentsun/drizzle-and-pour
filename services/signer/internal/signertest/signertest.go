// Package signertest is the signer's test harness: Postgres over platform/pgtest (one container per test binary, a
// migrated signer database per test) and an in-memory key store that counts what it is asked to do. Only Main starts
// a container, so unit tests may use Keys.
package signertest

import (
	"crypto/ecdsa"
	"fmt"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/services/signer/db/migrations"
)

var cfg = pgtest.Config{AppRole: "signer_app", Migrations: migrations.FS}

// Main starts Postgres, creates the signer_app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(signertest.Main(m)) }, in a file tagged integration.
func Main(m *testing.M) int { return pgtest.Main(m, cfg) }

// DB is one migrated test database. Owner ran the migrations; AppPool opens pools as signer_app.
type DB = pgtest.DB

// New creates a database, applies every migration and opens the owner pool. It closes with the test.
func New(t *testing.T) *DB {
	t.Helper()
	return pgtest.New(t)
}

// Keys is an in-memory key store with fresh go-ethereum keys. It counts key generations and signatures, so a test can
// show that a repeated request reached the store once. Safe for concurrent use.
type Keys struct {
	mu        sync.Mutex
	keys      map[string]*ecdsa.PrivateKey
	generated int
	signed    int
}

// NewKeys returns an empty store.
func NewKeys() *Keys { return &Keys{keys: map[string]*ecdsa.PrivateKey{}} }

// GenerateKey makes a key under label; a taken label fails, as in the HSM.
func (k *Keys) GenerateKey(label string) (common.Address, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.keys[label]; ok {
		return common.Address{}, fmt.Errorf("a key labelled %q already exists", label)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		return common.Address{}, err
	}
	k.keys[label] = key
	k.generated++
	return crypto.PubkeyToAddress(key.PublicKey), nil
}

// SignHash signs hash with the key under label.
func (k *Keys) SignHash(label string, hash common.Hash) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	key, ok := k.keys[label]
	if !ok {
		return nil, fmt.Errorf("no key labelled %q", label)
	}
	k.signed++
	return crypto.Sign(hash[:], key)
}

// Counts returns how many keys were generated and how many hashes signed.
func (k *Keys) Counts() (generated, signed int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.generated, k.signed
}
