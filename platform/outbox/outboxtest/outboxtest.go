// Package outboxtest starts the stack that proves the outbox path (ADR 0014): Postgres with logical WAL, Kafka and
// Kafka Connect on one network, with the connector registered from the committed JSON. Integration tests of the
// outbox and of every service that writes events share it.
package outboxtest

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

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Dentsun/drizzle-and-pour/platform/kafka"
	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/pgtest"
)

// Keep equal to the images in deploy/compose/compose.kafka.yml (Postgres comes from pgtest.Image).
const (
	kafkaImage   = "apache/kafka:4.3.2"
	connectImage = "quay.io/debezium/connect:3.7.1.Final"
)

// Not the compose default, so the connector can only log in through the env vars it is given.
const (
	pgUser     = "drizzle"
	pgPassword = "not-the-default-pw"
)

// ConnectorName matches CONNECTOR_NAME in make/kafka.mk.
const ConnectorName = "outbox-ledger"

var httpClient = &http.Client{Timeout: 10 * time.Second}

// Stack is a running stack. Config and Pool are the database owner on the stack's one service database.
type Stack struct {
	Config     pg.Config
	Pool       *pgxpool.Pool
	Brokers    []string
	ConnectURL string
}

// Start runs the stack with a "ledger" database. See StartDB.
func Start(t *testing.T, setup func(ctx context.Context, owner *pgxpool.Pool) error) Stack {
	return StartDB(t, "ledger", setup)
}

// StartDB runs Postgres (logical WAL), Kafka and Kafka Connect on one network with the aliases the committed
// connector JSON expects, then calls setup to create the schema in the named database, which must be the one the
// connector file captures. Everything stops with t.
func StartDB(t *testing.T, database string, setup func(ctx context.Context, owner *pgxpool.Pool) error) Stack {
	ctx := context.Background()

	nw, err := tcnetwork.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nw.Remove(ctx) })

	pgc, err := tcpostgres.Run(ctx, pgtest.Image,
		tcpostgres.WithUsername(pgUser), tcpostgres.WithPassword(pgPassword), tcpostgres.WithDatabase(database),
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
		// Connect needs well over a minute on a CI runner; WithWaitStrategy would cap the wait at 60 s.
		testcontainers.WithWaitStrategyAndDeadline(180*time.Second, wait.ForHTTP("/connectors").WithPort("8083/tcp").WithStartupTimeout(180*time.Second)),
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
	cfg := pg.Config{Host: host, Port: port, User: pgUser, Password: pgPassword, Database: database}
	pool, err := pg.NewPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := setup(ctx, pool); err != nil {
		t.Fatal(err)
	}

	broker, err := kc.PortEndpoint(ctx, "9094/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	return Stack{Config: cfg, Pool: pool, Brokers: []string{broker}, ConnectURL: connectURL}
}

// ConnectorStatus is Kafka Connect's view of the connector.
type ConnectorStatus struct {
	Connector struct{ State string }
	Tasks     []struct{ State, Trace string }
}

func (st ConnectorStatus) Running() bool {
	return st.Connector.State == "RUNNING" && len(st.Tasks) == 1 && st.Tasks[0].State == "RUNNING"
}

func GetConnectorStatus(connectURL string) (ConnectorStatus, error) {
	return GetConnectorStatusOf(connectURL, ConnectorName)
}

// GetConnectorStatusOf is GetConnectorStatus for the connector registered under name.
func GetConnectorStatusOf(connectURL, name string) (ConnectorStatus, error) {
	var st ConnectorStatus
	r, err := httpClient.Get(connectURL + "/connectors/" + name + "/status")
	if err != nil {
		return st, err
	}
	defer func() { _ = r.Body.Close() }()
	return st, json.NewDecoder(r.Body).Decode(&st)
}

// RegisterConnector PUTs the committed connector config under ConnectorName and waits until the connector and its task run.
func RegisterConnector(t *testing.T, connectURL, connectorFile string) {
	t.Helper()
	RegisterConnectorAs(t, connectURL, ConnectorName, connectorFile)
}

// RegisterConnectorAs is RegisterConnector under another connector name, for a service whose connector file differs.
func RegisterConnectorAs(t *testing.T, connectURL, name, connectorFile string) {
	t.Helper()
	body, err := os.ReadFile(connectorFile) //nolint:gosec // a test helper: the caller names the committed connector file
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPut, connectURL+"/connectors/"+name+"/config", bytes.NewReader(body))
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
		if st, err := GetConnectorStatusOf(connectURL, name); err == nil {
			if st.Running() {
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

// ExpectRecord waits up to a minute for the next batch and requires it to hold exactly one record.
func ExpectRecord(t *testing.T, c *kafka.Consumer) kafka.Record {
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

// ExpectSilence requires that no record arrives within d.
func ExpectSilence(t *testing.T, c *kafka.Consumer, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	recs, err := c.Poll(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected no records for %s, got %+v (err %v)", d, recs, err)
	}
}
