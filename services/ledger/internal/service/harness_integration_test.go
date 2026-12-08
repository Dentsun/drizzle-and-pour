//go:build integration

package service_test

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	ledgerv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/ledger/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/ledgertest"
	"github.com/Dentsun/drizzle-and-pour/services/ledger/internal/service"
)

func TestMain(m *testing.M) { os.Exit(ledgertest.Main(m)) }

// env is one migrated database with the service on a real listener, called through a real gRPC client.
type env struct {
	db     *ledgertest.DB
	client ledgerv1.LedgerServiceClient
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := ledgertest.New(t)
	return &env{db: d, client: serve(t, d.App)}
}

// serve runs the service on pool behind a real listener and returns a client that calls it.
func serve(t *testing.T, pool *pgxpool.Pool) ledgerv1.LedgerServiceClient {
	t.Helper()
	return serveLedger(t, service.New(pool))
}

// serveLedger is serve for a Ledger the test has set up, a hook on it for instance.
func serveLedger(t *testing.T, l *service.Ledger) ledgerv1.LedgerServiceClient {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpcx.NewServer()
	ledgerv1.RegisterLedgerServiceServer(srv.Server, l)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, lis); close(done) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		cancel()
		<-done
	})
	return ledgerv1.NewLedgerServiceClient(conn)
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func debit(code string, minor int64) *ledgerv1.Entry {
	return &ledgerv1.Entry{AccountCode: code, Direction: ledgerv1.Direction_DIRECTION_DEBIT, AmountMinor: minor}
}

func credit(code string, minor int64) *ledgerv1.Entry {
	return &ledgerv1.Entry{AccountCode: code, Direction: ledgerv1.Direction_DIRECTION_CREDIT, AmountMinor: minor}
}

func reference(t *testing.T, kv map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(kv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *env) post(ctx context.Context, key, typ string, ref *structpb.Struct, entries ...*ledgerv1.Entry) (*ledgerv1.PostTransactionResponse, error) {
	return e.client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{
		IdempotencyKey: key, Type: typ, BusinessDate: "2026-12-04", Entries: entries, Reference: ref,
	})
}

func (e *env) mustPost(t *testing.T, key, typ string, entries ...*ledgerv1.Entry) *ledgerv1.Transaction {
	t.Helper()
	resp, err := e.post(ctxT(t), key, typ, nil, entries...)
	if err != nil {
		t.Fatalf("post %s: %v", key, err)
	}
	return resp.Transaction
}

func (e *env) mustCreate(t *testing.T, code string) {
	t.Helper()
	if _, err := e.client.CreateAccount(ctxT(t), &ledgerv1.CreateAccountRequest{Code: code}); err != nil {
		t.Fatalf("create %s: %v", code, err)
	}
}

func (e *env) posted(t *testing.T, code string) int64 {
	t.Helper()
	resp, err := e.client.GetBalance(ctxT(t), &ledgerv1.GetBalanceRequest{Account: &ledgerv1.GetBalanceRequest_AccountCode{AccountCode: code}})
	if err != nil {
		t.Fatalf("get balance %s: %v", code, err)
	}
	return resp.Balance.PostedMinor
}

func (e *env) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(ctxT(t), "select count(*) from "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) assertTrialBalance(t *testing.T) (debitNormal int64) {
	t.Helper()
	d, c, err := e.db.TrialBalance(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if d != c {
		t.Fatalf("trial balance: debit-normal %d != credit-normal %d", d, c)
	}
	return d
}

func requireRefusal(t *testing.T, err error, code codes.Code, reason commonv1.Reason) {
	t.Helper()
	if status.Code(err) != code || service.ReasonOf(err) != reason {
		t.Fatalf("got %v (reason %s), want %s with reason %s", err, service.ReasonOf(err), code, reason)
	}
}
