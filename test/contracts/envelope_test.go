// Package contracts_test exercises the generated protobuf code. It lives outside gen/ because
// `make gen` wipes that directory so that code for a deleted proto cannot linger.
package contracts_test

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
)

func TestEnvelopeRoundTrip(t *testing.T) {
	inner := timestamppb.New(time.Date(2026, 12, 4, 7, 0, 0, 0, time.UTC))
	payload, err := anypb.New(inner)
	if err != nil {
		t.Fatal(err)
	}
	in := &eventsv1.Envelope{
		EventId:     "0190a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b",
		Type:        "card.authorized",
		OccurredAt:  timestamppb.New(time.Date(2026, 12, 4, 7, 0, 1, 0, time.UTC)),
		AggregateId: "0190a1b2-c3d4-7e5f-8a6b-000000000001",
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
		t.Fatalf("round trip changed the message:\n in: %v\nout: %v", in, &out)
	}
	var got timestamppb.Timestamp
	if err := out.Payload.UnmarshalTo(&got); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(inner, &got) {
		t.Fatalf("payload changed: %v", &got)
	}
}
