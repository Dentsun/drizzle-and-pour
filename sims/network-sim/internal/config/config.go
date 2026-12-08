// Package config reads network-sim's DRIZZLE_ environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
)

// Config is network-sim's runtime configuration.
type Config struct {
	// PG connects as the network_sim_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password
	// and database come only from DRIZZLE_NETWORK_SIM_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// Addr is the HTTP listen address of the control API (DRIZZLE_NETWORK_SIM_ADDR, default 127.0.0.1:8091).
	Addr string
	// CardAuthAddr is where the ISO 8583 messages go (DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR, default 127.0.0.1:8583).
	CardAuthAddr string
	// AcquirerID is DE32, 1 to 11 digits (DRIZZLE_NETWORK_SIM_ACQUIRER_ID, default 100001).
	AcquirerID string
	// ReplyTimeout is how long the simulator waits for a 0110 before it counts a timeout
	// (DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT, default 2s).
	ReplyTimeout time.Duration
	// MerchantKeys are the acquirer API keys by merchant ID (DRIZZLE_NETWORK_SIM_MERCHANT_KEYS, `ID=key,ID=key`). Start-up makes
	// them the only valid keys. The default is Shop3's public development key; never expose a simulator that uses it.
	MerchantKeys map[string]string
	// DevMerchantKeys is true when the variable was unset, so the public development key is in use.
	DevMerchantKeys bool
	// MerchantOrigins are the browser origins allowed to call the payment-token route, by merchant ID
	// (DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS, `ID=origin,ID=origin`, an ID may repeat). Start-up makes them the only
	// allowed origins. The default is Shop3's local page, http://localhost:8082.
	MerchantOrigins map[string][]string
	// Interchange is the starting value of the interchange switch: "rules", "flat" or "off"
	// (DRIZZLE_NETWORK_SIM_INTERCHANGE, default rules). The control API sets it at run time.
	Interchange string
	// ChainID and SettlementAddress are where the settlement advice says to pay USDC (DRIZZLE_NETWORK_SIM_CHAIN_ID,
	// default 31337, local Anvil; DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS, default a development wallet, Anvil's account 4).
	ChainID           int64
	SettlementAddress string
	// RPCURL and TokenAddress are what the watcher reads the settlement wallet's USDC through (DRIZZLE_NETWORK_SIM_RPC_URL,
	// default local Anvil; DRIZZLE_NETWORK_SIM_TOKEN_ADDRESS, default the first deployment from Anvil's account 0).
	RPCURL       string
	TokenAddress string
}

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	pgCfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	pgCfg.User = env("DRIZZLE_NETWORK_SIM_PG_USER", "network_sim_app")
	pgCfg.Password = env("DRIZZLE_NETWORK_SIM_PG_PASSWORD", "network_sim_app")
	pgCfg.Database = env("DRIZZLE_NETWORK_SIM_PG_DATABASE", "network_sim")

	cfg := Config{
		PG:           pgCfg,
		Addr:         env("DRIZZLE_NETWORK_SIM_ADDR", "127.0.0.1:8091"),
		CardAuthAddr: env("DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR", "127.0.0.1:8583"),
		AcquirerID:   env("DRIZZLE_NETWORK_SIM_ACQUIRER_ID", "100001"),
	}
	if n := len(cfg.AcquirerID); n < 1 || n > 11 || strings.Trim(cfg.AcquirerID, "0123456789") != "" {
		return Config{}, fmt.Errorf("config: DRIZZLE_NETWORK_SIM_ACQUIRER_ID must be 1 to 11 digits, got %q", cfg.AcquirerID)
	}
	if cfg.MerchantKeys, err = parseMerchantKeys(env("DRIZZLE_NETWORK_SIM_MERCHANT_KEYS", defaultMerchantKeys)); err != nil {
		return Config{}, err
	}
	cfg.DevMerchantKeys = os.Getenv("DRIZZLE_NETWORK_SIM_MERCHANT_KEYS") == ""
	if cfg.MerchantOrigins, err = parseMerchantOrigins(env("DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS", defaultMerchantOrigins)); err != nil {
		return Config{}, err
	}
	switch cfg.Interchange = env("DRIZZLE_NETWORK_SIM_INTERCHANGE", "rules"); cfg.Interchange {
	case "rules", "flat", "off":
	default:
		return Config{}, fmt.Errorf(`config: DRIZZLE_NETWORK_SIM_INTERCHANGE must be "rules", "flat" or "off", got %q`, cfg.Interchange)
	}
	if cfg.ChainID, err = strconv.ParseInt(env("DRIZZLE_NETWORK_SIM_CHAIN_ID", "31337"), 10, 64); err != nil || cfg.ChainID < 1 {
		return Config{}, fmt.Errorf("config: DRIZZLE_NETWORK_SIM_CHAIN_ID must be a positive integer, got %q", os.Getenv("DRIZZLE_NETWORK_SIM_CHAIN_ID"))
	}
	if cfg.SettlementAddress = env("DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS", defaultSettlementAddress); !walletAddress.MatchString(cfg.SettlementAddress) {
		return Config{}, errors.New("config: DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS must be 0x and 40 hex digits")
	}
	if cfg.TokenAddress = env("DRIZZLE_NETWORK_SIM_TOKEN_ADDRESS", defaultTokenAddress); !walletAddress.MatchString(cfg.TokenAddress) {
		return Config{}, errors.New("config: DRIZZLE_NETWORK_SIM_TOKEN_ADDRESS must be 0x and 40 hex digits")
	}
	cfg.RPCURL = env("DRIZZLE_NETWORK_SIM_RPC_URL", "http://127.0.0.1:8545")
	if u, err := url.Parse(cfg.RPCURL); err != nil || u.Host == "" || !slices.Contains([]string{"http", "https"}, u.Scheme) {
		return Config{}, errors.New("config: DRIZZLE_NETWORK_SIM_RPC_URL must be an http or https URL")
	}
	cfg.ReplyTimeout, err = time.ParseDuration(env("DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT", "2s"))
	if err != nil || cfg.ReplyTimeout <= 0 {
		return Config{}, fmt.Errorf("config: DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT must be a positive duration such as 2s, got %q", os.Getenv("DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT"))
	}
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// defaultSettlementAddress is Anvil's account 4, a well-known development wallet; the testnet session sets a fresh one by env.
const defaultSettlementAddress = "0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65"

// defaultTokenAddress is where the mock token lands when Anvil's account 0 deploys it first (ADR 0069).
const defaultTokenAddress = "0x5FbDB2315678afecb367f032d93F642f64180aa3" //nolint:gosec // a contract address, not a credential; gitleaks:allow

var walletAddress = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// defaultMerchantKeys gives Shop3 the development key its own default configuration sends, so the two start together.
const defaultMerchantKeys = "SHOP30000000001=dev-acquirer-key-not-a-secret-0000"

const minMerchantKeyLen = 24

// defaultMerchantOrigins is Shop3's page at its default port, the one its local stack and its browser tests use.
const defaultMerchantOrigins = "SHOP30000000001=http://localhost:8082"

// parseMerchantOrigins reads `ID=origin,ID=origin`. An origin is written exactly as a browser sends it: a lowercase
// http or https scheme and host, an optional port other than the scheme's default (a browser drops :80 and :443),
// nothing after. The browser's Origin is compared as a plain string, so any other spelling could never match, and `*`
// or `null` would let any page in.
func parseMerchantOrigins(s string) (map[string][]string, error) {
	origins := map[string][]string{}
	for _, pair := range strings.Split(s, ",") {
		id, origin, ok := strings.Cut(strings.TrimSpace(pair), "=")
		u, err := url.Parse(origin)
		if !ok || id == "" || err != nil || !slices.Contains([]string{"http", "https"}, u.Scheme) || u.Host == "" ||
			origin != u.Scheme+"://"+u.Host || origin != strings.ToLower(origin) ||
			u.Port() == map[string]string{"http": "80", "https": "443"}[u.Scheme] {
			return nil, errors.New("config: DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS entries are ID=origin, an origin such as http://localhost:8082 with no path, no trailing slash, no capitals and no default port")
		}
		if slices.Contains(origins[id], origin) {
			return nil, errors.New("config: DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS repeats an origin for a merchant")
		}
		origins[id] = append(origins[id], origin)
	}
	return origins, nil
}

// parseMerchantKeys reads `ID=key,ID=key`. Keys are at least minMerchantKeyLen characters and no two merchants share one.
func parseMerchantKeys(s string) (map[string]string, error) {
	keys := map[string]string{}
	seen := map[string]bool{}
	for _, pair := range strings.Split(s, ",") {
		id, key, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || id == "" || len(key) < minMerchantKeyLen || strings.ContainsAny(key, " \t") {
			return nil, fmt.Errorf("config: DRIZZLE_NETWORK_SIM_MERCHANT_KEYS entries are ID=key with a key of at least %d characters and no spaces", minMerchantKeyLen)
		}
		if _, dup := keys[id]; dup || seen[key] {
			return nil, errors.New("config: DRIZZLE_NETWORK_SIM_MERCHANT_KEYS repeats a merchant or a key")
		}
		keys[id], seen[key] = key, true
	}
	return keys, nil
}
