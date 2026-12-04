package kafka

import (
	"context"
	"errors"
	"testing"

	"github.com/twmb/franz-go/pkg/kgo"
)

func fetchesOf(parts ...kgo.FetchPartition) kgo.Fetches {
	return kgo.Fetches{{Topics: []kgo.FetchTopic{{Topic: "t", Partitions: parts}}}}
}

func TestCollectKeepsRecordsWhenContextEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fetches := fetchesOf(kgo.FetchPartition{Partition: 0, Records: []*kgo.Record{{Topic: "t", Offset: 7, Key: []byte("k")}}})

	recs, err := collect(ctx, fetches)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(recs) != 1 || recs[0].Offset != 7 {
		t.Fatalf("records = %+v, want the delivered record", recs)
	}
}

func TestCollectKeepsRecordsFromHealthyPartitionsOnPartialError(t *testing.T) {
	boom := errors.New("boom")
	fetches := fetchesOf(
		kgo.FetchPartition{Partition: 0, Records: []*kgo.Record{{Topic: "t", Partition: 0, Offset: 3}}},
		kgo.FetchPartition{Partition: 1, Err: boom},
	)

	recs, err := collect(context.Background(), fetches)

	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if len(recs) != 1 || recs[0].Offset != 3 {
		t.Fatalf("records = %+v, want the healthy partition's record", recs)
	}
}
