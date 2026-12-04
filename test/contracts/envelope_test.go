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

func TestEnvelopeWithoutPayloadRoundTrip(t *testing.T) {
	for name, in := range map[string]*eventsv1.Envelope{
		"nil payload":   {EventId: "e1", Type: "card.authorized"},
		"empty message": {},
	} {
		t.Run(name, func(t *testing.T) {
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
			if out.Payload != nil {
				t.Fatalf("payload appeared from nowhere: %v", out.Payload)
			}
		})
	}
}

func TestEnvelopeUnknownPayloadTypeSurvives(t *testing.T) {
	const typeURL = "type.example.com/drizzle.unknown.v1.Thing"
	in := &eventsv1.Envelope{Payload: &anypb.Any{TypeUrl: typeURL, Value: []byte{0x08, 0x01}}}
	b, err := proto.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out eventsv1.Envelope
	if err := proto.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.Payload.GetTypeUrl() != typeURL || !proto.Equal(in, &out) {
		t.Fatalf("unknown payload not preserved: %v", &out)
	}
	if err := out.Payload.UnmarshalTo(&timestamppb.Timestamp{}); err == nil {
		t.Fatal("UnmarshalTo into the wrong message type succeeded")
	}
}
