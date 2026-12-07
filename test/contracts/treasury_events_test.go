package contracts_test

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
)

// Each payload goes through an Envelope the way the outbox sends it: wrapped in Any, marshalled, read back, unpacked.
func TestEnvelope_TreasurySettlementReconPayloadsRoundTrip(t *testing.T) {
	const (
		hash   = "0x7f3c1d9e5a2b4c6d8e0f1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f"
		from   = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
		to     = "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"
		cancel = "cancel:settlement:2026-12-04"
	)
	payloads := map[string]proto.Message{
		"deposit.detected": &eventsv1.DepositDetected{
			AccountId: "0190a1b2-c3d4-7e5f-8a6b-000000000001", Address: from, TxHash: hash, LogIndex: 3,
			AmountBase: 10_004_999, BlockNumber: 120,
		},
		"deposit.confirmed": &eventsv1.DepositConfirmed{
			AccountId: "0190a1b2-c3d4-7e5f-8a6b-000000000001", LedgerAccountCode: "customer:0190a1b2-c3d4-7e5f-8a6b-000000000001",
			TxHash: hash, LogIndex: 3, AmountBase: 10_004_999, CreditedMinor: 1000, DustBase: 4999, BlockNumber: 120,
		},
		"sweep.confirmed": &eventsv1.SweepConfirmed{
			AccountId: "0190a1b2-c3d4-7e5f-8a6b-000000000001", IntentKey: "sweep:" + hash + ":3",
			DepositTxHash: hash, DepositLogIndex: 3, TxHash: hash, AmountBase: 10_000_000, BlockNumber: 131,
		},
		"transfer.confirmed": &eventsv1.TransferConfirmed{
			IntentKey: "settlement:2026-12-04", Kind: "settlement", From: from, To: to, AmountBase: 123_450_000, Nonce: 7,
			TxHash: hash, BlockNumber: 140,
		},
		"transfer.failed": &eventsv1.TransferFailed{IntentKey: "settlement:2026-12-04", Reason: "refused", CancelIntentKey: cancel,
			Kind: "settlement", BusinessDate: "2026-12-04"},
		"settlement.confirmed": &eventsv1.SettlementConfirmed{
			BusinessDate: "2026-12-04", NetMinor: 12_345, TransferIntentKey: "settlement:2026-12-04", TxHash: hash,
		},
		"settlement.blocked": &eventsv1.SettlementBlocked{BusinessDate: "2026-12-04", Reason: "advice_mismatch"},
		"settlement.exception": &eventsv1.SettlementException{
			BusinessDate: "2026-12-04", Type: "advice_mismatch", ExpectedMinor: 12_345, ActualMinor: 12_445,
		},
		"recon.completed": &eventsv1.ReconCompleted{
			BusinessDate: "2026-12-04", RunNo: 1, BlockNumber: 150, ExceptionsOpened: 2, PendingCount: 1,
		},
		"recon.exception.opened": &eventsv1.ReconExceptionOpened{
			ExceptionId: "0190a1b2-c3d4-7e5f-8a6b-0000000000e1", BusinessDate: "2026-12-04", Type: "asset_break",
			Ref: "", Detail: "ledger and chain differ",
		},
	}
	for typ, inner := range payloads {
		t.Run(typ, func(t *testing.T) {
			payload, err := anypb.New(inner)
			if err != nil {
				t.Fatal(err)
			}
			in := &eventsv1.Envelope{
				EventId:     "0190a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b",
				Type:        typ,
				OccurredAt:  timestamppb.New(time.Date(2026, 12, 4, 7, 0, 1, 0, time.UTC)),
				AggregateId: "2026-12-04",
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
