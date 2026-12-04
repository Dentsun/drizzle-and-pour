//go:build integration

package outbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	eventsv1 "github.com/Dentsun/drizzle-and-pour/gen/drizzle/events/v1"
	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/platform/outbox"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
)

// Keep equal to the images in deploy/compose/compose.postgres.yml and compose.kafka.yml.
const (
	postgresImage = "postgres:18.7-trixie"
	kafkaImage    = "apache/kafka:4.3.2"
	connectImage  = "quay.io/debezium/connect:3.7.1.Final"
)

// The outbox and inbox tables exactly as every service creates them.
const schema = `
create table outbox (
  id uuid primary key, aggregate_type text not null, aggregate_id text not null,
  event_type text not null, payload bytea not null, traceparent text,
  created_at timestamptz not null default now()
);
create table inbox (
  consumer text not null, event_id uuid not null, processed_at timestamptz not null default now(),
  primary key (consumer, event_id)
);`

// Not the compose default, so the connector can only log in through the env vars it is given.
const (
	pgUser     = "drizzle"
	pgPassword = "not-the-default-pw"
)

// connectorName matches CONNECTOR_NAME in make/kafka.mk.
const (
	connectorName = "outbox-ledger"
	connectorFile = "../../deploy/compose/debezium/outbox.json"
	rawTopic      = "ledger.public.outbox"
)

var httpClient = &http.Client{Timeout: 10 * time.Second}

type stack struct {
	pool       *pgxpool.Pool
	brokers    []string
	connectURL string
}

// startStack runs Postgres (logical WAL), Kafka and Kafka Connect on one network with the aliases
// the committed connector JSON expects, and applies the schema to the "ledger" database.
func startStack(t *testing.T) stack {
	t.Helper()
	ctx := context.Background()

	nw, err := tcnetwork.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nw.Remove(ctx) })

	pgc, err := tcpostgres.Run(ctx, postgresImage,
		tcpostgres.WithUsername(pgUser), tcpostgres.WithPassword(pgPassword), tcpostgres.WithDatabase("ledger"),
		testcontainers.WithCmd("postgres", "-c", "wal_level=logical", "-c", "max_wal_senders=10", "-c", "max_replication_slots=10"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60*time.Second)),
		tcnetwork.WithNetwork([]string{"postgres"}, nw),
	)
	testcontainers.CleanupContainer(t, pgc)
	if err != nil {
		t.Fatal(err)
	}

	kc, err := testcontainers.Run(ctx, kafkaImage,
		testcontainers.WithEnv(map[string]string{
			"KAFKA_NODE_ID":                                  "1",
			"KAFKA_PROCESS_ROLES":                            "broker,controller",
			"KAFKA_CONTROLLER_QUORUM_VOTERS":                 "1@kafka:9093",
			"KAFKA_CONTROLLER_LISTENER_NAMES":                "CONTROLLER",
			"KAFKA_LISTENERS":                                "INTERNAL://:9092,CONTROLLER://:9093,EXTERNAL://:9094",
			"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":           "INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT,EXTERNAL:PLAINTEXT",
			"KAFKA_INTER_BROKER_LISTENER_NAME":               "INTERNAL",
			"KAFKA_NUM_PARTITIONS":                           "3",
			"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":         "1",
			"KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR": "1",
			"KAFKA_TRANSACTION_STATE_LOG_MIN_ISR":            "1",
			"KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS":         "0",
			"KAFKA_HEAP_OPTS":                                "-Xms512m -Xmx1g",
		}),
		testcontainers.WithExposedPorts("9094/tcp"),
		// The host-facing address is only known once the port is mapped, so the broker waits for it in /tmp/adv.
		testcontainers.WithEntrypoint("sh"),
		testcontainers.WithCmd("-c", `while [ ! -f /tmp/adv ]; do sleep 0.1; done; exec /__cacert_entrypoint.sh /etc/kafka/docker/run "KAFKA_ADVERTISED_LISTENERS=INTERNAL://kafka:9092,EXTERNAL://$(cat /tmp/adv)"`),
		testcontainers.WithLifecycleHooks(testcontainers.ContainerLifecycleHooks{
			PostStarts: []testcontainers.ContainerHook{func(ctx context.Context, c testcontainers.Container) error {
				if err := wait.ForMappedPort("9094/tcp").WaitUntilReady(ctx, c); err != nil {
					return err
				}
				addr, err := c.PortEndpoint(ctx, "9094/tcp", "")
				if err != nil {
					return err
				}
				if err := c.CopyToContainer(ctx, []byte(addr), "/tmp/adv", 0o644); err != nil {
					return err
				}
				return wait.ForLog("Kafka Server started").WithStartupTimeout(90*time.Second).WaitUntilReady(ctx, c)
			}},
		}),
		tcnetwork.WithNetwork([]string{"kafka"}, nw),
	)
	testcontainers.CleanupContainer(t, kc)
	if err != nil {
		t.Fatal(err)
	}

	cc, err := testcontainers.Run(ctx, connectImage,
		testcontainers.WithEnv(map[string]string{
			"BOOTSTRAP_SERVERS":                  "kafka:9092",
			"GROUP_ID":                           "drizzle-connect",
			"CONFIG_STORAGE_TOPIC":               "connect_configs",
			"OFFSET_STORAGE_TOPIC":               "connect_offsets",
			"STATUS_STORAGE_TOPIC":               "connect_statuses",
			"CONFIG_STORAGE_REPLICATION_FACTOR":  "1",
			"OFFSET_STORAGE_REPLICATION_FACTOR":  "1",
			"STATUS_STORAGE_REPLICATION_FACTOR":  "1",
			"KAFKA_HEAP_OPTS":                    "-Xms256m -Xmx512m",
			"CONNECT_CONFIG_PROVIDERS":           "env",
			"CONNECT_CONFIG_PROVIDERS_ENV_CLASS": "org.apache.kafka.common.config.provider.EnvVarConfigProvider",
			"DRIZZLE_PG_USER":                    pgUser,
			"DRIZZLE_PG_PASSWORD":                pgPassword,
		}),
		testcontainers.WithExposedPorts("8083/tcp"),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/connectors").WithPort("8083/tcp").WithStartupTimeout(180*time.Second)),
		tcnetwork.WithNetwork([]string{"connect"}, nw),
	)
	testcontainers.CleanupContainer(t, cc)
	if err != nil {
		t.Fatal(err)
	}
	connectURL, err := cc.PortEndpoint(ctx, "8083/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}

	host, err := pgc.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pport, err := pgc.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(pport.Port())
	pool, err := pg.NewPool(ctx, pg.Config{Host: host, Port: port, User: pgUser, Password: pgPassword, Database: "ledger"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, schema); err != nil {
		t.Fatal(err)
	}

	brokers, err := kafkaBrokers(ctx, kc)
	if err != nil {
		t.Fatal(err)
	}
	return stack{pool: pool, brokers: brokers, connectURL: connectURL}
}

func kafkaBrokers(ctx context.Context, kc testcontainers.Container) ([]string, error) {
	addr, err := kc.PortEndpoint(ctx, "9094/tcp", "")
	return []string{addr}, err
}

type connectorStatus struct {
	Connector struct{ State string }
	Tasks     []struct{ State, Trace string }
}

func (st connectorStatus) running() bool {
	return st.Connector.State == "RUNNING" && len(st.Tasks) == 1 && st.Tasks[0].State == "RUNNING"
}

func getConnectorStatus(connectURL string) (connectorStatus, error) {
	var st connectorStatus
	r, err := httpClient.Get(connectURL + "/connectors/" + connectorName + "/status")
	if err != nil {
		return st, err
	}
	defer func() { _ = r.Body.Close() }()
	return st, json.NewDecoder(r.Body).Decode(&st)
}

// registerConnector PUTs the committed connector config and waits until the connector and its task run.
func registerConnector(t *testing.T, connectURL string) {
	t.Helper()
	body, err := os.ReadFile(connectorFile)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPut, connectURL+"/connectors/"+connectorName+"/config", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register connector: %s: %s", resp.Status, msg)
	}

	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := getConnectorStatus(connectURL); err == nil {
			if st.running() {
				return
			}
			if len(st.Tasks) == 1 && st.Tasks[0].State == "FAILED" {
				t.Fatalf("connector task failed: %s", st.Tasks[0].Trace)
			}
		}
		time.Sleep(time.Second)
	}
	t.Fatal("connector not RUNNING within 90s")
}

func envelope(t *testing.T, id uuid.UUID, typ, aggregateID string) []byte {
	t.Helper()
	payload, err := anypb.New(wrapperspb.String("hello"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(&eventsv1.Envelope{
		EventId: id.String(), Type: typ, OccurredAt: timestamppb.Now(), AggregateId: aggregateID, Payload: payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func insertAndCommit(t *testing.T, s stack, e outbox.Event) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := outbox.Insert(ctx, tx, e); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func expectRecord(t *testing.T, c *kafka.Consumer) kafka.Record {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	recs, err := c.Poll(ctx)
	if err != nil {
		t.Fatalf("waiting for a record: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1: %+v", len(recs), recs)
	}
	return recs[0]
}

func expectSilence(t *testing.T, c *kafka.Consumer, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	recs, err := c.Poll(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected no records for %s, got %+v (err %v)", d, recs, err)
	}
}

func TestOutboxRowBecomesKafkaRecord(t *testing.T) {
	s := startStack(t)
	registerConnector(t, s.connectURL)

	c, err := kafka.NewConsumer(s.brokers, "outbox-it", "drizzle.account.v1")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	t.Run("rolled back transaction publishes nothing", func(t *testing.T) {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		err = outbox.Insert(ctx, tx, outbox.Event{
			ID: uuid.Must(uuid.NewV7()), AggregateType: "account", AggregateID: "acct-rolled-back",
			EventType: "account.created", Payload: []byte("never"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		expectSilence(t, c, 10*time.Second)
	})

	id := uuid.Must(uuid.NewV7())
	const traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	payload := envelope(t, id, "account.created", "acct-1")

	t.Run("committed row arrives with key, headers and raw bytes", func(t *testing.T) {
		insertAndCommit(t, s, outbox.Event{
			ID: id, AggregateType: "account", AggregateID: "acct-1",
			EventType: "account.created", Payload: payload, Traceparent: traceparent,
		})
		r := expectRecord(t, c)
		t.Logf("record: topic=%s key=%s headers=%v value=%d bytes", r.Topic, r.Key, r.Headers, len(r.Value))

		if r.Topic != "drizzle.account.v1" || string(r.Key) != "acct-1" {
			t.Fatalf("topic %q key %q", r.Topic, r.Key)
		}
		for k, want := range map[string]string{"id": id.String(), "type": "account.created", "traceparent": traceparent} {
			if got := r.Headers[k]; got != want {
				t.Errorf("header %s = %q, want %q", k, got, want)
			}
		}
		if !bytes.Equal(r.Value, payload) {
			t.Fatalf("value is not the raw payload bytes")
		}
		var got eventsv1.Envelope
		if err := proto.Unmarshal(r.Value, &got); err != nil {
			t.Fatal(err)
		}
		var want eventsv1.Envelope
		if err := proto.Unmarshal(payload, &want); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(&got, &want) {
			t.Fatalf("envelope differs: got %v want %v", &got, &want)
		}
	})

	t.Run("row without traceparent still publishes", func(t *testing.T) {
		id2 := uuid.Must(uuid.NewV7())
		insertAndCommit(t, s, outbox.Event{
			ID: id2, AggregateType: "account", AggregateID: "acct-2",
			EventType: "account.created", Payload: envelope(t, id2, "account.created", "acct-2"),
		})
		r := expectRecord(t, c)
		t.Logf("record: key=%s headers=%v", r.Key, r.Headers)
		if string(r.Key) != "acct-2" || r.Headers["id"] != id2.String() || r.Headers["traceparent"] != "" {
			t.Fatalf("key %q headers %v", r.Key, r.Headers)
		}
	})

	t.Run("prune delete leaves no record or tombstone and the connector keeps running", func(t *testing.T) {
		raw, err := kafka.NewConsumer(s.brokers, "outbox-it-raw", rawTopic)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()

		if _, err := s.pool.Exec(ctx, "delete from outbox"); err != nil {
			t.Fatal(err)
		}
		expectSilence(t, c, 10*time.Second)

		// WAL order puts the delete (and any tombstone) ahead of this insert, so once the insert
		// has arrived the raw topic would already hold anything the delete produced.
		id3 := uuid.Must(uuid.NewV7())
		insertAndCommit(t, s, outbox.Event{
			ID: id3, AggregateType: "account", AggregateID: "acct-3",
			EventType: "account.created", Payload: envelope(t, id3, "account.created", "acct-3"),
		})
		if r := expectRecord(t, c); string(r.Key) != "acct-3" {
			t.Fatalf("record after prune has key %q, want acct-3", r.Key)
		}
		expectSilence(t, raw, 5*time.Second)

		st, err := getConnectorStatus(s.connectURL)
		if err != nil {
			t.Fatal(err)
		}
		if !st.running() {
			t.Fatalf("connector not running after the delete: %+v", st)
		}
	})
}
