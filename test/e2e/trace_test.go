//go:build e2e

package e2e

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

// requireTracing skips when the services were started without an OTLP endpoint (make test-e2e sets one and starts the
// observability stack), or fails when CI is set, so a job that forgot it cannot pass silently.
func requireTracing(t *testing.T) {
	t.Helper()
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" {
		return
	}
	if os.Getenv("CI") != "" {
		t.Fatal("OTEL_EXPORTER_OTLP_ENDPOINT is not set: the services export no traces")
	}
	t.Skip("OTEL_EXPORTER_OTLP_ENDPOINT is not set: run make test-e2e, which starts the observability stack")
}

// tappedTrace taps a funded card once and returns the tap and the ID Tempo holds for its trace. The trace is found by
// the lifecycle ID on card-auth's span, which is independent of anything the event carries.
func tappedTrace(t *testing.T) (harness.Outcome, string) {
	t.Helper()
	requireTracing(t)
	_, c := funded(t, 10000)
	tap := stack.Authorize(t, c, 450, coffeeShop)
	if tap.ResponseCode != "00" {
		t.Fatalf("tap answered %q, want 00", tap.ResponseCode)
	}
	traceID, root := stack.FindTrace(t, tap.LifecycleID)
	if root != "card-auth" {
		t.Errorf("the trace starts in %q, want card-auth: network-sim has no trace context to send", root)
	}
	t.Logf("tap %s is trace %s: open it in Grafana, Explore, Tempo", tap.LifecycleID, traceID)
	return tap, traceID
}

// A trace is the receipt for one tap across services: one trace holds spans from card-auth, policy and the ledger.
func TestTrace_OneTapSpansCardAuthPolicyLedger(t *testing.T) {
	_, traceID := tappedTrace(t)
	got := stack.WaitForServices(t, traceID, "card-auth", "policy", "ledger")
	t.Logf("trace %s holds spans from %v", traceID, got)
}

// The event leg: the card.authorized event for the tap carries a traceparent header in the same trace.
func TestTrace_EventHeaderCarriesTraceparent(t *testing.T) {
	tap, traceID := tappedTrace(t)

	c, err := kafka.NewConsumer(stack.KafkaBrokers, "e2e-trace-"+uuid.NewString(), "drizzle.auth.v1")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	for {
		recs, err := c.Poll(ctx)
		for _, r := range recs {
			var env eventsv1.Envelope
			var ev eventsv1.CardAuthorized
			if proto.Unmarshal(r.Value, &env) != nil || env.GetType() != "card.authorized" || env.GetPayload().UnmarshalTo(&ev) != nil || ev.GetLifecycleId() != tap.LifecycleID {
				continue
			}
			got, err := harness.TraceIDOf(r.Headers["traceparent"])
			if err != nil {
				t.Fatalf("the card.authorized event has no usable traceparent header: %v", err)
			}
			if got != traceID {
				t.Fatalf("the event's trace is %s, the tap's trace in Tempo is %s", got, traceID)
			}
			t.Logf("card.authorized for %s carries traceparent %s", tap.LifecycleID, r.Headers["traceparent"])
			return
		}
		if err != nil {
			t.Fatalf("no card.authorized event for lifecycle %s on drizzle.auth.v1 (%v): check make connectors", tap.LifecycleID, err)
		}
	}
}
