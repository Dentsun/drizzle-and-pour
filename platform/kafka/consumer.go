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
	// dlq produces dead-letter records. It is separate so only it may create topics: franz-go never creates a topic
	// unless told to, the dead-letter topic does not exist until its first record, and the consumer must not create
	// the source topics with broker defaults.
	dlq *kgo.Client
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
	dlq, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.AllowAutoTopicCreation())
	if err != nil {
		cl.Close()
		return nil, fmt.Errorf("kafka: new dead-letter producer: %w", err)
	}
	return &Consumer{cl: cl, dlq: dlq}, nil
}

// Poll blocks until at least one record arrives or ctx ends. Records are returned even when err is
// not nil (ctx ended, or one partition failed while others delivered), because the client counts
// them as polled and Commit would commit past any that are dropped. Process the records, then act on err.
func (c *Consumer) Poll(ctx context.Context) ([]Record, error) {
	return collect(ctx, c.cl.PollFetches(ctx))
}

func collect(ctx context.Context, fetches kgo.Fetches) ([]Record, error) {
	var out []Record
	fetches.EachRecord(func(r *kgo.Record) {
		h := make(map[string]string, len(r.Headers))
		for _, hd := range r.Headers {
			h[hd.Key] = string(hd.Value)
		}
		out = append(out, Record{Topic: r.Topic, Partition: r.Partition, Offset: r.Offset, Key: r.Key, Value: r.Value, Headers: h})
	})
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if errs := fetches.Errors(); len(errs) > 0 {
		return out, fmt.Errorf("kafka: poll %s[%d]: %w", errs[0].Topic, errs[0].Partition, errs[0].Err)
	}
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
func (c *Consumer) Close() {
	c.cl.Close()
	c.dlq.Close()
}
