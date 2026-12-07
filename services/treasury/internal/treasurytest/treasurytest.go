// Package treasurytest is treasury's test harness: Postgres over platform/pgtest (one container per test binary, a
// migrated treasury database per test), a private Anvil per test with the token deployed (platform/anviltest), a
// fake signer and a fake ledger. Import it only from integration tests: it starts containers.
package treasurytest

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	signerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/signer/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/anviltest"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/db/migrations"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/chain"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/db"
	"github.com/Dentsun/drizzle-and-pour/services/treasury/internal/transfer"
)

var cfg = pgtest.Config{AppRole: "treasury_app", Migrations: migrations.FS}

// Main starts Postgres, creates the treasury_app role, runs the tests and stops the container.
// Use it as: func TestMain(m *testing.M) { os.Exit(treasurytest.Main(m)) }, in a file tagged integration.
func Main(m *testing.M) int { return pgtest.Main(m, cfg) }

// DB is one migrated test database. Owner ran the migrations; AppPool opens pools as treasury_app.
type DB = pgtest.DB

// New creates a database, applies every migration and opens the owner pool. It closes with the test.
func New(t *testing.T) *DB {
	t.Helper()
	return pgtest.New(t)
}

// StartCents is the treasury's USDC at the start of every test, in cents.
const StartCents = 1_000_000

// Env is one test's treasury: database, chain, signer and ready activities. Mining is off: a test mines with
// Anvil.Mine.
type Env struct {
	DB       *DB
	Pool     *pgxpool.Pool
	Anvil    *anviltest.Anvil
	Signer   *FakeSigner
	Ledger   *FakeLedger
	Chain    *chain.EVM
	Clock    *clock.Fake
	Treasury common.Address
	Acts     *transfer.Activities
}

// Start builds an Env: a migrated database, a private Anvil with the token, and a treasury key that holds ether and
// StartCents of USDC.
func Start(t *testing.T) *Env {
	t.Helper()
	d := New(t)
	a := anviltest.Start(t)
	token := a.DeployToken()
	s := NewFakeSigner(anviltest.ChainID, token)
	k, err := s.CreateKey(context.Background(), &signerv1.CreateKeyRequest{Label: transfer.KeyLabel, Purpose: signerv1.KeyPurpose_KEY_PURPOSE_TREASURY})
	if err != nil {
		t.Fatal(err)
	}
	treasury := common.HexToAddress(k.GetKey().GetAddress())
	a.SetBalance(treasury, new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil))
	a.Mint(treasury, usdc.BaseFromCents(StartCents))
	a.SetAutomine(false)
	e := &Env{
		DB: d, Pool: d.AppPool(8), Anvil: a, Signer: s, Ledger: NewFakeLedger(), Chain: chain.NewEVM(a.Client, token),
		Clock: clock.NewFake(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)), Treasury: treasury,
	}
	e.Acts = &transfer.Activities{
		Pool: e.Pool, Chain: e.Chain, Signer: s, Clock: e.Clock, ChainID: anviltest.ChainID,
		Confirmations: 10, StuckAfter: 2 * time.Minute, ConfirmTimeout: 30 * time.Minute, MaxAttempts: 5,
	}
	return e
}

// Settle plans a settlement of cents to to under key, as SendSettlement does.
func (e *Env) Settle(t *testing.T, key string, to common.Address, cents int64) db.Transfer {
	t.Helper()
	in, err := transfer.Settlement(key, e.Treasury, e.Anvil.Token, to, usdc.BaseFromCents(cents), e.Clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	row, err := transfer.Plan(context.Background(), e.Pool, e.Chain, in)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// SignAndSubmit runs Sign then Submit for one attempt and returns the attempt.
func (e *Env) SignAndSubmit(t *testing.T, key string, attempt int) transfer.Attempt {
	t.Helper()
	at, err := e.Acts.Sign(context.Background(), key, attempt)
	if err != nil {
		t.Fatalf("sign %s#%d: %v", key, attempt, err)
	}
	if err := e.Acts.Submit(context.Background(), key, attempt); err != nil {
		t.Fatalf("submit %s#%d: %v", key, attempt, err)
	}
	return at
}

// AwaitConfirm runs Await, which must be final, and then Confirm, and returns the outcome.
func (e *Env) AwaitConfirm(t *testing.T, key string) transfer.Outcome {
	t.Helper()
	o, err := e.Acts.Await(context.Background(), key)
	if err != nil {
		t.Fatalf("await %s: %v", key, err)
	}
	if o.Verdict != transfer.Confirmed {
		t.Fatalf("await %s: verdict %s, want confirmed", key, o.Verdict)
	}
	if err := e.Acts.Confirm(context.Background(), key, o); err != nil {
		t.Fatalf("confirm %s: %v", key, err)
	}
	return o
}

// Unverified plans a settlement of cents to to under key, sends attempt 1, lets it wait past the confirm timeout so
// Await ends it unverified, and marks it so; it returns the row and the attempt. Attempt 1 stays in the node's pool,
// unmined: a test mines it, or drops it with Anvil.DropTx.
func (e *Env) Unverified(t *testing.T, key string, to common.Address, cents int64) (db.Transfer, transfer.Attempt) {
	t.Helper()
	row := e.Settle(t, key, to, cents)
	at := e.SignAndSubmit(t, key, 1)
	e.Clock.Advance(e.Acts.ConfirmTimeout)
	o, err := e.Acts.Await(context.Background(), key)
	if err != nil || o.Verdict != transfer.Unverified {
		t.Fatalf("await %s = %+v, %v, want unverified", key, o, err)
	}
	if err := e.Acts.MarkUnverified(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	return row, at
}

// TokenTransfers counts the token Transfer logs from from to to on the whole chain: a reverted transaction has none.
func (e *Env) TokenTransfers(t *testing.T, from, to common.Address) int {
	t.Helper()
	logs, err := e.Anvil.Client.FilterLogs(context.Background(), ethereum.FilterQuery{
		FromBlock: big.NewInt(0), Addresses: []common.Address{e.Anvil.Token},
		Topics: [][]common.Hash{{usdc.TransferTopic()}, {common.BytesToHash(from.Bytes())}, {common.BytesToHash(to.Bytes())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return len(logs)
}

// Deposit mints base units of the token to to and mines the block; it returns the mint's hash. It works with mining
// off, unlike anviltest's Mint.
func (e *Env) Deposit(t *testing.T, to common.Address, base int64) common.Hash {
	t.Helper()
	data, err := usdc.PackMint(to, base)
	if err != nil {
		t.Fatal(err)
	}
	hash := e.Anvil.Send(ethereum.CallMsg{From: e.Anvil.Deployer, To: &e.Anvil.Token, Data: data})
	e.Anvil.Mine(1)
	return hash
}

// SendToken sends base units of the token from from to to and mines the block; it returns the transfer's hash. A
// sender other than the deployer is impersonated and given ether for the gas.
func (e *Env) SendToken(t *testing.T, from, to common.Address, base int64) common.Hash {
	t.Helper()
	if from != e.Anvil.Deployer {
		e.Anvil.Impersonate(from)
		e.Anvil.SetBalance(from, new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	}
	data, err := usdc.PackTransfer(to, base)
	if err != nil {
		t.Fatal(err)
	}
	hash := e.Anvil.Send(ethereum.CallMsg{From: from, To: &e.Anvil.Token, Data: data})
	e.Anvil.Mine(1)
	return hash
}

// DepositAddress gives accountID a deposit key in the fake signer and stores its deposit_addresses row, as
// GetDepositAddress does, and returns the address.
func (e *Env) DepositAddress(t *testing.T, accountID string) common.Address {
	t.Helper()
	k, err := e.Signer.CreateKey(context.Background(), &signerv1.CreateKeyRequest{Label: "dep:" + accountID, Purpose: signerv1.KeyPurpose_KEY_PURPOSE_DEPOSIT})
	if err != nil {
		t.Fatal(err)
	}
	addr := common.HexToAddress(k.GetKey().GetAddress())
	if err := db.New(e.Pool).InsertDepositAddress(context.Background(), db.InsertDepositAddressParams{
		AccountID: accountID, LedgerAccountCode: "customer:" + accountID, Address: addr.Hex(), KeyLabel: "dep:" + accountID, Now: e.Clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return addr
}

// Deposits reads every stored deposits row, oldest block first.
func (e *Env) Deposits(t *testing.T) []db.Deposit {
	t.Helper()
	rows, err := e.DB.Owner.Query(context.Background(), `select * from deposits order by block_number, tx_hash, log_index`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[db.Deposit])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// DepositOf is the one stored row of a transaction; it fails the test unless there is exactly one.
func (e *Env) DepositOf(t *testing.T, txHash common.Hash) db.Deposit {
	t.Helper()
	var found []db.Deposit
	for _, d := range e.Deposits(t) {
		if d.TxHash == txHash.Hex() {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d deposits rows for %s, want 1", len(found), txHash.Hex())
	}
	return found[0]
}

// Transfer reads the stored transfer.
func (e *Env) Transfer(t *testing.T, key string) db.Transfer {
	t.Helper()
	row, err := db.New(e.DB.Owner).GetTransfer(context.Background(), key)
	if err != nil {
		t.Fatalf("transfer %s: %v", key, err)
	}
	return row
}

// Attempts reads the stored attempts of a transfer.
func (e *Env) Attempts(t *testing.T, key string) []db.TransferAttempt {
	t.Helper()
	rows, err := db.New(e.DB.Owner).ListAttempts(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// ChainNonce is the treasury's nonce at the newest block.
func (e *Env) ChainNonce(t *testing.T) uint64 {
	t.Helper()
	n, err := e.Anvil.Client.NonceAt(context.Background(), e.Treasury, nil)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// Event is one outbox row, its payload unwrapped from the envelope.
type Event struct {
	AggregateType string
	AggregateID   string
	Type          string
	Payload       proto.Message
}

// Events reads the outbox in insertion order.
func (e *Env) Events(t *testing.T) []Event {
	t.Helper()
	rows, err := e.DB.Owner.Query(context.Background(), `select aggregate_type, aggregate_id, event_type, payload from outbox order by id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var aggType, id, typ string
		var raw []byte
		if err := rows.Scan(&aggType, &id, &typ, &raw); err != nil {
			t.Fatal(err)
		}
		var env eventsv1.Envelope
		if err := proto.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		msg, err := anypb.UnmarshalNew(env.GetPayload(), proto.UnmarshalOptions{})
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, Event{AggregateType: aggType, AggregateID: id, Type: typ, Payload: msg})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
