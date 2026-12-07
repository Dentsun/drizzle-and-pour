package contracts_test

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	pourv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/pour/v1"
	treasuryv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/treasury/v1"
)

// Each payload goes through an Envelope the way the outbox sends it: wrapped in Any, marshalled, read back, unpacked.
func TestEnvelope_BankRampPayloadsRoundTrip(t *testing.T) {
	payloads := map[string]proto.Message{
		"bank_transfer.applied": &eventsv1.BankTransferApplied{
			BankTransferId: "bt_0190a1b2c3d47e5f8a6b7c8d9e0f1a2b", AccountId: "0190a1b2-c3d4-7e5f-8a6b-000000000001",
			Kind: "deposit", AmountMinor: 10_000,
		},
		"bank_transfer.applied (return, overdrawn)": &eventsv1.BankTransferApplied{
			BankTransferId: "ret_0190a1b2c3d47e5f8a6b7c8d9e0f1a2b", AccountId: "0190a1b2-c3d4-7e5f-8a6b-000000000001",
			Kind: "return", AmountMinor: 10_000, Overdrawn: true,
		},
		"ramp.completed": &eventsv1.RampCompleted{
			IntentKey: "ramp:liq:2026-12-04", AmountMinor: 3_500,
			TxHash: "0x7f3c1d9e5a2b4c6d8e0f1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f",
		},
		"settlement.exception (ramp_failed)": &eventsv1.SettlementException{
			BusinessDate: "2026-12-04", Type: "ramp_failed", ExpectedMinor: 3_500, ActualMinor: 0,
		},
	}
	for name, inner := range payloads {
		t.Run(name, func(t *testing.T) {
			payload, err := anypb.New(inner)
			if err != nil {
				t.Fatal(err)
			}
			in := &eventsv1.Envelope{
				EventId:     "0190a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b",
				Type:        name,
				OccurredAt:  timestamppb.New(time.Date(2026, 12, 4, 7, 0, 1, 0, time.UTC)),
				AggregateId: "k1",
				Payload:     payload,
			}
			b, err := proto.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			var out eventsv1.Envelope
			if err := proto.Unmarshal(b, &out); err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(in, &out) {
				t.Fatalf("envelope changed:\n in: %v\nout: %v", in, &out)
			}
			got, err := out.Payload.UnmarshalNew()
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(inner, got) {
				t.Fatalf("payload changed:\n in: %v\nout: %v", inner, got)
			}
		})
	}
}

func fieldOf(t *testing.T, m proto.Message, name string, num protoreflect.FieldNumber, kind protoreflect.Kind) {
	t.Helper()
	d := m.ProtoReflect().Descriptor()
	f := d.Fields().ByName(protoreflect.Name(name))
	if f == nil {
		t.Fatalf("%s has no field %q", d.Name(), name)
	}
	if f.Number() != num || f.Kind() != kind {
		t.Errorf("%s.%s = number %d kind %v, want number %d kind %v", d.Name(), name, f.Number(), f.Kind(), num, kind)
	}
}

// The new fields are additive: they take the next free numbers, so no existing reader changes.
func TestTreasuryAndPourContracts_M6FieldsAreAdditive(t *testing.T) {
	fieldOf(t, &treasuryv1.EnsureLiquidityResponse{}, "ramp_status", 4, protoreflect.StringKind)
	fieldOf(t, &treasuryv1.EnsureLiquidityResponse{}, "ramp_order_key", 5, protoreflect.StringKind)
	fieldOf(t, &treasuryv1.EnsureLiquidityResponse{}, "ready", 1, protoreflect.BoolKind)
	fieldOf(t, &treasuryv1.EnsureLiquidityResponse{}, "balance_minor", 2, protoreflect.Int64Kind)
	fieldOf(t, &treasuryv1.EnsureLiquidityResponse{}, "shortfall_minor", 3, protoreflect.Int64Kind)

	fieldOf(t, &pourv1.Batch{}, "updated_at", 10, protoreflect.MessageKind)
	fieldOf(t, &pourv1.ListBatchesRequest{}, "from", 1, protoreflect.StringKind)
	fieldOf(t, &pourv1.ListBatchesRequest{}, "to", 2, protoreflect.StringKind)
	fieldOf(t, &pourv1.ListBatchesResponse{}, "batches", 1, protoreflect.MessageKind)
}

func TestPourService_HasListBatches(t *testing.T) {
	var found bool
	methods := pourv1.PourService_ServiceDesc.Methods
	for _, m := range methods {
		if m.MethodName == "ListBatches" {
			found = true
		}
	}
	if !found {
		t.Fatal("PourService has no ListBatches")
	}
}
