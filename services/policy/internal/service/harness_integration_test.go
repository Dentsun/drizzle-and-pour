//go:build integration

package service_test

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/common/v1"
	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	policyv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/policy/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/clock"
	"github.com/Dentsun/drizzle-and-pour/platform/grpcx"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/consumer"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/policytest"
	"github.com/Dentsun/drizzle-and-pour/services/policy/internal/service"
)

func TestMain(m *testing.M) { os.Exit(policytest.Main(m)) }

// env is one migrated database with the service on a real listener behind a two-connection pool, called through a real
// gRPC client. A handler that takes a second connection inside its transaction deadlocks that pool under load.
type env struct {
	t      *testing.T
	d      *policytest.DB
	clock  *clock.Fake
	policy *service.Policy
	client policyv1.PolicyServiceClient
	events *consumer.Consumer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := policytest.New(t)
	clk := clock.NewFake(policytest.Day.Add(12 * time.Hour))
	policy := service.New(d.AppPool(2), clk)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpcx.NewServer()
	policyv1.RegisterPolicyServiceServer(srv.Server, policy)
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
	return &env{t: t, d: d, clock: clk, policy: policy, client: policyv1.NewPolicyServiceClient(conn), events: consumer.New(d.AppPool(4))}
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// tap is an approvable request for s: USD, an allowed category, the card's own expiry.
func tap(s policytest.Spender, lifecycle, stan string, amount int64) *policyv1.AuthorizeRequest {
	return &policyv1.AuthorizeRequest{
		PanHmac: s.PanHMAC, Amount: &commonv1.Money{AmountMinor: amount, Currency: "USD"}, Mcc: "5411", Expiry: "2912",
		LifecycleId: lifecycle, Stan: stan, MerchantId: "MERCHANT0000001", MerchantName: "Corner Shop",
	}
}

func (e *env) authorize(req *policyv1.AuthorizeRequest) (*policyv1.AuthorizeResponse, error) {
	return e.client.Authorize(ctxT(e.t), req)
}

func (e *env) mustAuthorize(req *policyv1.AuthorizeRequest) *policyv1.AuthorizeResponse {
	e.t.Helper()
	resp, err := e.authorize(req)
	if err != nil {
		e.t.Fatalf("authorize %s/%s: %v", req.LifecycleId, req.Stan, err)
	}
	return resp
}

func (e *env) release(lifecycle, stan string) (*policyv1.ReleaseResponse, error) {
	return e.client.Release(ctxT(e.t), &policyv1.ReleaseRequest{LifecycleId: lifecycle, Stan: stan})
}

func (e *env) decision(id string) *policyv1.Decision {
	e.t.Helper()
	resp, err := e.client.GetDecision(ctxT(e.t), &policyv1.GetDecisionRequest{DecisionId: id})
	if err != nil {
		e.t.Fatalf("get decision %s: %v", id, err)
	}
	return resp.Decision
}

func (e *env) rows(table string) int { return e.d.Count("select count(*) from " + table) }

// newEvent wraps payload in an Envelope as it would arrive from Kafka.
func newEvent(t *testing.T, eventType string, payload proto.Message) kafka.Record {
	t.Helper()
	body, err := anypb.New(payload)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := proto.Marshal(&eventsv1.Envelope{EventId: uuid.NewString(), Type: eventType, OccurredAt: timestamppb.Now(), Payload: body})
	if err != nil {
		t.Fatal(err)
	}
	return kafka.Record{Topic: "drizzle.test.v1", Value: raw}
}

// releaseEvent is an unkeyed hold.released for the whole lifecycle: nothing stays held.
func releaseEvent(t *testing.T, lifecycle string, minor int64) kafka.Record {
	return newEvent(t, "hold.released", &eventsv1.HoldReleased{
		LifecycleId: lifecycle, AccountId: uuid.NewString(), ReleasedMinor: minor, Reason: eventsv1.HoldReleased_REASON_REVERSED})
}

// together starts every fn at once and returns their errors in order.
func together(fns ...func() error) []error {
	errs := make([]error, len(fns))
	start := make(chan struct{})
	done := make(chan struct{})
	for i, fn := range fns {
		go func() {
			<-start
			errs[i] = fn()
			done <- struct{}{}
		}()
	}
	close(start)
	for range fns {
		<-done
	}
	return errs
}
