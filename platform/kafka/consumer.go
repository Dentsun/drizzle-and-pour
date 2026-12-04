// Package kafka is the franz-go consumer helper services use to read events.
package kafka

import (
	"context"
	"fmt"

	"github.com/twmb/franz-go/pkg/kgo"
)

// Record is one consumed message: the aggregate ID as Key, the raw protobuf bytes as Value, and
// the "type" and "traceparent" headers Debezium adds. A repeated header keeps its last value.
type Record struct {
	Topic     string
	Partition int32
	Offset    int64
	Key       []byte
	Value     []byte
	Headers   map[string]string
}

// Consumer reads topics as part of a consumer group and commits offsets only when told to,
// so a service can commit after its database commit.
type Consumer struct {
	cl *kgo.Client
}

// NewConsumer joins group on topics, starting from the oldest record when the group has no offset.
func NewConsumer(brokers []string, group string, topics ...string) (*Consumer, error) {
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topics...),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.DisableAutoCommit(),
	)
	if err != nil {
		return nil, fmt.Errorf("kafka: new consumer: %w", err)
	}
	return &Consumer{cl: cl}, nil
}

// Poll blocks until at least one record arrives or ctx ends. A cancelled ctx returns ctx.Err().
func (c *Consumer) Poll(ctx context.Context) ([]Record, error) {
	fetches := c.cl.PollFetches(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if errs := fetches.Errors(); len(errs) > 0 {
		return nil, fmt.Errorf("kafka: poll %s[%d]: %w", errs[0].Topic, errs[0].Partition, errs[0].Err)
	}
	var out []Record
	fetches.EachRecord(func(r *kgo.Record) {
		h := make(map[string]string, len(r.Headers))
		for _, hd := range r.Headers {
			h[hd.Key] = string(hd.Value)
		}
		out = append(out, Record{Topic: r.Topic, Partition: r.Partition, Offset: r.Offset, Key: r.Key, Value: r.Value, Headers: h})
	})
	return out, nil
}

// Commit commits the offsets of every record Poll has returned so far.
func (c *Consumer) Commit(ctx context.Context) error {
	if err := c.cl.CommitUncommittedOffsets(ctx); err != nil {
		return fmt.Errorf("kafka: commit: %w", err)
	}
	return nil
}

// Close leaves the group and releases the connections.
func (c *Consumer) Close() { c.cl.Close() }
