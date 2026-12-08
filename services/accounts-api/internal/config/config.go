// Package config reads accounts-api's DRIZZLE_ environment variables.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/prune"
	"github.com/Dentsun/drizzle-and-pour/platform/ratelimit"
)

// MinJWTKeyBytes is the shortest HS256 key accepted: the size of the hash output.
const MinJWTKeyBytes = 32

// MinPANKeyBytes is the shortest card number HMAC key accepted: the size of the hash output.
const MinPANKeyBytes = 32

// MinWebhookSecretBytes is the shortest bank webhook secret accepted, the same floor bank-sim applies.
const MinWebhookSecretBytes = 16

// Config is accounts-api's runtime configuration.
type Config struct {
	// Addr is the HTTP listen address (DRIZZLE_ACCOUNTS_ADDR, default 127.0.0.1:8090).
	Addr string
	// PG connects as the accounts_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password and
	// database come only from DRIZZLE_ACCOUNTS_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// JWTKey signs customer tokens (DRIZZLE_ACCOUNTS_JWT_KEY, required, at least 32 bytes).
	JWTKey []byte
	// PANKey keys the HMAC that stores a card number (DRIZZLE_PAN_HMAC_KEY, required, at least 32 bytes). The variable's
	// bytes are used as they are, not hex-decoded; card-auth and pour must read it the same way (ADR 0042).
	PANKey []byte
	// LedgerTarget is the ledger's gRPC address (DRIZZLE_LEDGER_TARGET, default localhost:9101).
	LedgerTarget string
	// TreasuryTarget is treasury's gRPC address, for the deposit address in usdc_visible mode (DRIZZLE_TREASURY_TARGET,
	// default localhost:9131).
	TreasuryTarget string
	// BankWebhookSecret verifies the bank webhook's signature (DRIZZLE_ACCOUNTS_BANK_WEBHOOK_SECRET, required, at least
	// 16 bytes). bank-sim signs with the same value.
	BankWebhookSecret []byte
	// Brokers are the Kafka bootstrap servers, for the card events behind activity and merchant names (DRIZZLE_KAFKA_BROKERS,
	// comma or space separated, default localhost:19092).
	Brokers []string
	// TrustedProxies are the peers whose X-Forwarded-For names the client the sign-up and log-in limits are keyed on
	// (DRIZZLE_TRUSTED_PROXIES, a CIDR list, read only with DRIZZLE_TRUST_FORWARDED_FOR=1). Nil keys on the peer address.
	TrustedProxies []netip.Prefix
	// IPBurst replaces the per-address burst of sign-up and log-in (DRIZZLE_ACCOUNTS_IP_BURST); 0 keeps the server's.
	IPBurst int
	// PruneOutboxAfter and PruneInboxAfter are how long outbox and inbox rows are kept before the daily prune deletes
	// them (DRIZZLE_ACCOUNTS_PRUNE_OUTBOX_AFTER and DRIZZLE_ACCOUNTS_PRUNE_INBOX_AFTER, Go durations, defaults 168h and
	// 336h).
	PruneOutboxAfter, PruneInboxAfter time.Duration
}

// Load reads the configuration; empty or unset variables mean the default, except the keys and the webhook secret, which
// have none.
func Load() (Config, error) {
	cfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	cfg.User = env("DRIZZLE_ACCOUNTS_PG_USER", "accounts_app")
	cfg.Password = env("DRIZZLE_ACCOUNTS_PG_PASSWORD", "accounts_app")
	cfg.Database = env("DRIZZLE_ACCOUNTS_PG_DATABASE", "accounts")
	key := []byte(os.Getenv("DRIZZLE_ACCOUNTS_JWT_KEY"))
	switch {
	case len(key) == 0:
		return Config{}, errors.New("config: DRIZZLE_ACCOUNTS_JWT_KEY is required")
	case len(key) < MinJWTKeyBytes:
		return Config{}, fmt.Errorf("config: DRIZZLE_ACCOUNTS_JWT_KEY must be at least %d bytes", MinJWTKeyBytes)
	}
	panKey := []byte(os.Getenv("DRIZZLE_PAN_HMAC_KEY"))
	switch {
	case len(panKey) == 0:
		return Config{}, errors.New("config: DRIZZLE_PAN_HMAC_KEY is required")
	case len(panKey) < MinPANKeyBytes:
		return Config{}, fmt.Errorf("config: DRIZZLE_PAN_HMAC_KEY must be at least %d bytes", MinPANKeyBytes)
	}
	webhookSecret := []byte(os.Getenv("DRIZZLE_ACCOUNTS_BANK_WEBHOOK_SECRET"))
	if len(webhookSecret) < MinWebhookSecretBytes {
		return Config{}, fmt.Errorf("config: DRIZZLE_ACCOUNTS_BANK_WEBHOOK_SECRET is required and must be at least %d bytes; bank-sim signs with the same value", MinWebhookSecretBytes)
	}
	trusted, err := trustedProxies()
	if err != nil {
		return Config{}, err
	}
	burst := 0
	if v := os.Getenv("DRIZZLE_ACCOUNTS_IP_BURST"); v != "" {
		if burst, err = strconv.Atoi(v); err != nil || burst < 1 {
			return Config{}, errors.New("config: DRIZZLE_ACCOUNTS_IP_BURST must be a whole number of 1 or more")
		}
	}
	pruneOutbox, err := prune.After("DRIZZLE_ACCOUNTS_PRUNE_OUTBOX_AFTER", prune.OutboxAfter)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	pruneInbox, err := prune.After("DRIZZLE_ACCOUNTS_PRUNE_INBOX_AFTER", prune.InboxAfter)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return Config{
		TrustedProxies: trusted, IPBurst: burst, PruneOutboxAfter: pruneOutbox, PruneInboxAfter: pruneInbox,
		Addr: env("DRIZZLE_ACCOUNTS_ADDR", "127.0.0.1:8090"), PG: cfg, JWTKey: key, PANKey: panKey,
		LedgerTarget: env("DRIZZLE_LEDGER_TARGET", "localhost:9101"), TreasuryTarget: env("DRIZZLE_TREASURY_TARGET", "localhost:9131"),
		BankWebhookSecret: webhookSecret,
		Brokers:           strings.FieldsFunc(env("DRIZZLE_KAFKA_BROKERS", "localhost:19092"), func(r rune) bool { return r == ',' || unicode.IsSpace(r) }),
	}, nil
}

// trustedProxies reads DRIZZLE_TRUSTED_PROXIES when DRIZZLE_TRUST_FORWARDED_FOR is set. One without the other is refused:
// a list that is silently ignored, or a flag that trusts nobody, would leave the limits keyed on the wrong address.
func trustedProxies() ([]netip.Prefix, error) {
	trust := false
	if v := os.Getenv("DRIZZLE_TRUST_FORWARDED_FOR"); v != "" {
		var err error
		if trust, err = strconv.ParseBool(v); err != nil {
			return nil, errors.New("config: DRIZZLE_TRUST_FORWARDED_FOR must be 1 or 0")
		}
	}
	list := os.Getenv("DRIZZLE_TRUSTED_PROXIES")
	switch {
	case trust && list == "":
		return nil, errors.New("config: DRIZZLE_TRUST_FORWARDED_FOR=1 needs DRIZZLE_TRUSTED_PROXIES, the proxies' CIDR prefixes")
	case !trust && list != "":
		return nil, errors.New("config: DRIZZLE_TRUSTED_PROXIES is read only with DRIZZLE_TRUST_FORWARDED_FOR=1")
	case !trust:
		return nil, nil
	}
	prefixes, err := ratelimit.ParsePrefixes(list)
	if err != nil {
		return nil, fmt.Errorf("config: DRIZZLE_TRUSTED_PROXIES: %w", err)
	}
	return prefixes, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
