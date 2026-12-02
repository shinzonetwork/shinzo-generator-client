package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// This file holds the bitcoin adapter's own config surface: the adapter
// name, its default values, the BitcoinConfig struct with its auth rules,
// and the BITCOIN_* environment overrides. Keeping an adapter's additions
// in their own file leaves config.go carrying single-line hooks instead of
// scattered hunks, so future merges stop reconciling the same regions. A
// new chain adapter should follow this layout: one config_<adapter>.go
// beside its config_<adapter>_test.go.

// Default Bitcoin config values.
const (
	// BitcoinAdapter is the chain adapter name for Bitcoin Core JSON-RPC indexing.
	BitcoinAdapter = "bitcoin"

	// DefaultBitcoinConfirmationDepth is the default finality floor for the
	// bitcoin adapter: the finalized height is the tip minus this many blocks.
	DefaultBitcoinConfirmationDepth = 6

	// maxBitcoinConfirmationDepth is the approved upper bound for
	// confirmation_depth. A reorg deeper than the floor fails loudly, which is
	// the intended operator-visible event for extraordinary forks, so an extreme
	// floor only hides that event.
	maxBitcoinConfirmationDepth = 100

	// DefaultBitcoinDialTimeoutSeconds is the default startup dial timeout for
	// bitcoin RPC connections.
	DefaultBitcoinDialTimeoutSeconds = 10
)

// BitcoinConfig represents Bitcoin Core RPC configuration.
type BitcoinConfig struct {
	// RPCURL is the Bitcoin Core JSON-RPC endpoint, HTTP POST mode.
	RPCURL string `yaml:"rpc_url"` // (env: BITCOIN_RPC_URL)
	// RPCUser and RPCPassword are the Bitcoin Core basic-auth credentials.
	// Bitcoin Core accepts only basic auth or cookie auth (no API-key header
	// support), so one mechanism must be configured.
	RPCUser     string `yaml:"rpc_user"`     // (env: BITCOIN_RPC_USER)
	RPCPassword string `yaml:"rpc_password"` // (env: BITCOIN_RPC_PASSWORD)
	// CookiePath points at Bitcoin Core's .cookie file and is used when user
	// and password are unset. The cookie file is re-read when its mtime
	// changes, so a stale-cookie window of up to ~30 seconds after the
	// daemon rotates the file is expected.
	CookiePath string `yaml:"cookie_path"` // (env: BITCOIN_COOKIE_PATH)
	// APIKey enables a per-request auth header for hosted providers. It is
	// not usable against Bitcoin Core itself, which lacks API-key auth.
	// APIKeyType lowercased is the header name; empty falls back to the
	// client's default header name.
	APIKey     string `yaml:"api_key"`      // (env: BITCOIN_API_KEY)
	APIKeyType string `yaml:"api_key_type"` // (env: BITCOIN_API_KEY_TYPE)
	// ConfirmationDepth is the finality floor: the finalized height is the
	// tip minus this depth. 0 or negative = DefaultBitcoinConfirmationDepth.
	ConfirmationDepth int `yaml:"confirmation_depth"` // (env: BITCOIN_CONFIRMATION_DEPTH)
	// ArchiveRPCURL is an optional fallback endpoint on an unpruned node,
	// used to fetch blocks the primary node has pruned. Pruned nodes
	// discard block and undo data below their prune height, so verbosity-3
	// lookups below it fail and route here for the full payload.
	ArchiveRPCURL string `yaml:"archive_rpc_url"` // (env: BITCOIN_ARCHIVE_RPC_URL)
	// DialTimeoutSeconds bounds the startup RPC dial phase. 0 or negative =
	// DefaultBitcoinDialTimeoutSeconds.
	DialTimeoutSeconds int `yaml:"dial_timeout_seconds"` // (env: BITCOIN_DIAL_TIMEOUT_SECONDS)
}

// applyBitcoinEnvOverrides applies Bitcoin environment variable overrides.
// The numeric overrides use the erroring parse path rather than a silent
// ignore: confirmation depth is a safety setting, so a mistyped value must
// fail the load instead of quietly falling back to the yaml number. Zero and
// negative values stay accepted; applyDefaults normalizes them to the
// defaults exactly as the yaml contract promises.
func applyBitcoinEnvOverrides(cfg *Config) error {
	if btcRPCURL := os.Getenv("BITCOIN_RPC_URL"); btcRPCURL != "" {
		cfg.Bitcoin.RPCURL = btcRPCURL
	}
	if btcUser := os.Getenv("BITCOIN_RPC_USER"); btcUser != "" {
		cfg.Bitcoin.RPCUser = btcUser
	}
	if btcPassword := os.Getenv("BITCOIN_RPC_PASSWORD"); btcPassword != "" {
		cfg.Bitcoin.RPCPassword = btcPassword
	}
	if btcCookiePath := os.Getenv("BITCOIN_COOKIE_PATH"); btcCookiePath != "" {
		cfg.Bitcoin.CookiePath = btcCookiePath
	}
	if btcAPIKey := os.Getenv("BITCOIN_API_KEY"); btcAPIKey != "" {
		cfg.Bitcoin.APIKey = btcAPIKey
	}
	if btcAPIKeyType := os.Getenv("BITCOIN_API_KEY_TYPE"); btcAPIKeyType != "" {
		cfg.Bitcoin.APIKeyType = btcAPIKeyType
	}
	if btcArchiveURL := os.Getenv("BITCOIN_ARCHIVE_RPC_URL"); btcArchiveURL != "" {
		cfg.Bitcoin.ArchiveRPCURL = btcArchiveURL
	}
	if btcDepth := os.Getenv("BITCOIN_CONFIRMATION_DEPTH"); btcDepth != "" {
		n, err := strconv.Atoi(btcDepth)
		if err != nil {
			return fmt.Errorf("invalid BITCOIN_CONFIRMATION_DEPTH value %q: %w", btcDepth, err)
		}
		cfg.Bitcoin.ConfirmationDepth = n
	}
	if btcDialTimeout := os.Getenv("BITCOIN_DIAL_TIMEOUT_SECONDS"); btcDialTimeout != "" {
		n, err := strconv.Atoi(btcDialTimeout)
		if err != nil {
			return fmt.Errorf("invalid BITCOIN_DIAL_TIMEOUT_SECONDS value %q: %w", btcDialTimeout, err)
		}
		cfg.Bitcoin.DialTimeoutSeconds = n
	}
	return nil
}

// AuthConfigured reports whether Bitcoin Core authentication is present:
// user+password basic auth or a cookie file. Bitcoin Core denies
// unauthenticated RPC.
func (b *BitcoinConfig) AuthConfigured() bool {
	return (b.RPCUser != "" && b.RPCPassword != "") || b.CookiePath != ""
}

// validateBitcoinConfig enforces the bitcoin adapter's operator-facing rules.
func validateBitcoinConfig(b *BitcoinConfig) error {
	if strings.TrimSpace(b.RPCURL) == "" {
		return fmt.Errorf("bitcoin.rpc_url is required: set rpc_url (env: BITCOIN_RPC_URL)")
	}

	if !b.AuthConfigured() {
		return fmt.Errorf("bitcoin RPC requires authentication: set rpc_user+rpc_password or cookie_path (env: BITCOIN_RPC_USER, BITCOIN_RPC_PASSWORD, BITCOIN_COOKIE_PATH)")
	}

	// The approved range is 6..100 inclusive. Zero and negative values are
	// always replaced by DefaultBitcoinConfirmationDepth in applyDefaults
	// before validation runs through LoadConfig.
	if b.ConfirmationDepth < DefaultBitcoinConfirmationDepth || b.ConfirmationDepth > maxBitcoinConfirmationDepth {
		return fmt.Errorf("bitcoin.confirmation_depth must be in %d..%d inclusive, got %d", DefaultBitcoinConfirmationDepth, maxBitcoinConfirmationDepth, b.ConfirmationDepth)
	}
	return nil
}
