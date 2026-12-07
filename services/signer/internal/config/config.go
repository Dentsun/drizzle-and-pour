// Package config reads the signer's DRIZZLE_ environment variables.
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/drizzle-and-pour/platform/pg"
	"github.com/Dentsun/drizzle-and-pour/platform/usdc"
	"github.com/Dentsun/drizzle-and-pour/services/signer/internal/policy"
)

// Config is the signer's runtime configuration.
type Config struct {
	// PG connects as the signer_app role. Host and port come from DRIZZLE_PG_HOST and _PORT; the user, password and
	// database come only from DRIZZLE_SIGNER_PG_*, because DRIZZLE_PG_USER is the table owner.
	PG pg.Config
	// Addr is the gRPC listen address (DRIZZLE_SIGNER_ADDR, default 127.0.0.1:9141).
	Addr string
	// Policy is what may be signed:
	//   - the chain (DRIZZLE_CHAIN_ID, default 31337) and token (DRIZZLE_USDC_ADDRESS, default the first deployment from
	//     Anvil's account 0), shared with the other Drizzle services;
	//   - the token's EIP-712 name and version (DRIZZLE_SIGNER_EIP712_NAME and _VERSION, default USDC and 2);
	//   - the recipients a transfer may pay (DRIZZLE_SIGNER_ALLOWED_RECIPIENTS, comma separated, default Anvil's
	//     account 4, network-sim's local settlement wallet);
	//   - the largest transfer in cents (DRIZZLE_SIGNER_CAP_MINOR, default 10000000, 100,000 USDC).
	Policy policy.Config
	// HSM is the PKCS#11 token holding the keys.
	HSM HSM
	// TLS is the mTLS server side; there is no plaintext mode (ADR 0083).
	TLS TLS
}

// TLS names the signer's certificate and key (DRIZZLE_SIGNER_TLS_CERT and _KEY) and the CA a client certificate must
// chain to (DRIZZLE_SIGNER_TLS_CLIENT_CA), PEM file paths, all required.
type TLS struct {
	Cert, Key, ClientCA string
}

// HSM says where the keys are: the PKCS#11 library (DRIZZLE_HSM_LIB, default SoftHSM2's on Debian), the token label
// (DRIZZLE_HSM_TOKEN, default drizzle) and the user PIN (DRIZZLE_HSM_PIN, required, from the environment only).
type HSM struct {
	Lib, Token, PIN string
}

const (
	defaultUSDCAddress = "0x5FbDB2315678afecb367f032d93F642f64180aa3"
	defaultRecipients  = "0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65"
)

var walletAddress = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// Load reads the configuration; empty or unset variables mean the default.
func Load() (Config, error) {
	pgCfg, err := pg.LoadConfig()
	if err != nil {
		return Config{}, err
	}
	pgCfg.User = env("DRIZZLE_SIGNER_PG_USER", "signer_app")
	pgCfg.Password = env("DRIZZLE_SIGNER_PG_PASSWORD", "signer_app")
	pgCfg.Database = env("DRIZZLE_SIGNER_PG_DATABASE", "signer")

	cfg := Config{
		PG:   pgCfg,
		Addr: env("DRIZZLE_SIGNER_ADDR", "127.0.0.1:9141"),
		HSM: HSM{
			Lib:   env("DRIZZLE_HSM_LIB", "/usr/lib/softhsm/libsofthsm2.so"),
			Token: env("DRIZZLE_HSM_TOKEN", "drizzle"),
			PIN:   os.Getenv("DRIZZLE_HSM_PIN"),
		},
		TLS: TLS{Cert: os.Getenv("DRIZZLE_SIGNER_TLS_CERT"), Key: os.Getenv("DRIZZLE_SIGNER_TLS_KEY"), ClientCA: os.Getenv("DRIZZLE_SIGNER_TLS_CLIENT_CA")},
	}
	if cfg.HSM.PIN == "" {
		return Config{}, errors.New("config: DRIZZLE_HSM_PIN is required")
	}
	if cfg.TLS.Cert == "" || cfg.TLS.Key == "" || cfg.TLS.ClientCA == "" {
		return Config{}, errors.New("config: DRIZZLE_SIGNER_TLS_CERT, _KEY and DRIZZLE_SIGNER_TLS_CLIENT_CA are required (make certs)")
	}
	chainID, err := strconv.ParseInt(env("DRIZZLE_CHAIN_ID", "31337"), 10, 64)
	if err != nil || chainID < 1 {
		return Config{}, fmt.Errorf("config: DRIZZLE_CHAIN_ID must be a positive integer, got %q", os.Getenv("DRIZZLE_CHAIN_ID"))
	}
	token := env("DRIZZLE_USDC_ADDRESS", defaultUSDCAddress)
	if !walletAddress.MatchString(token) {
		return Config{}, errors.New("config: DRIZZLE_USDC_ADDRESS must be 0x and 40 hex digits")
	}
	cfg.Policy.Domain = usdc.Domain{
		Name: env("DRIZZLE_SIGNER_EIP712_NAME", "USDC"), Version: env("DRIZZLE_SIGNER_EIP712_VERSION", "2"),
		ChainID: chainID, Token: common.HexToAddress(token),
	}
	cfg.Policy.Recipients = map[common.Address]bool{}
	for _, r := range strings.Split(env("DRIZZLE_SIGNER_ALLOWED_RECIPIENTS", defaultRecipients), ",") {
		if r = strings.TrimSpace(r); !walletAddress.MatchString(r) {
			return Config{}, errors.New("config: DRIZZLE_SIGNER_ALLOWED_RECIPIENTS must be addresses (0x and 40 hex digits), comma separated")
		}
		cfg.Policy.Recipients[common.HexToAddress(r)] = true
	}
	capMinor, err := strconv.ParseInt(env("DRIZZLE_SIGNER_CAP_MINOR", "10000000"), 10, 64)
	if err != nil || capMinor < 1 || capMinor > math.MaxInt64/usdc.BaseUnitsPerCent {
		return Config{}, fmt.Errorf("config: DRIZZLE_SIGNER_CAP_MINOR must be a positive number of cents, got %q", os.Getenv("DRIZZLE_SIGNER_CAP_MINOR"))
	}
	cfg.Policy.CapBase = usdc.BaseFromCents(capMinor)
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
