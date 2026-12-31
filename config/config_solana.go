package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	// SolanaAdapter is the non-EVM chain adapter name for Solana, accepted by
	// validateConfig through the SupportedChainAdapters allowlist.
	SolanaAdapter = "solana"

	// DefaultSolanaCommitment is the default commitment level used by the Solana
	// adapter for block fetching.
	DefaultSolanaCommitment = "confirmed"

	// finalizedCommitment is the commitment level of final blocks, the only one
	// tokens mode reads at.
	finalizedCommitment = "finalized"

	// DefaultSolanaMaxSupportedTxVersion is the default maxSupportedTransactionVersion
	// passed to getBlock calls. Blocks containing versioned (v0+) transactions fail
	// with RPC error -32015 unless a supported version is declared.
	DefaultSolanaMaxSupportedTxVersion = 1

	// DefaultSolanaDialTimeoutSeconds is the default startup RPC/WS dial bound for
	// the Solana adapter when solana.dial_timeout_seconds is unset, zero or negative.
	DefaultSolanaDialTimeoutSeconds = 10

	// DefaultSolanaSkipVerifyDelayMs paces the refetches that verify a would-be
	// skipped near-tip slot before the verdict becomes final: two paced refetches
	// give ~500ms of total backend-skew tolerance, a balance chosen to keep
	// near-tip skip verdicts snappy while still absorbing the lag observed in
	// the live false-skip repro. Raise it via config when provider lag is
	// larger. Only near-tip misses already below the confirmed tip enter
	// verification, so this default never touches steady-state indexing.
	DefaultSolanaSkipVerifyDelayMs = 250
)

// SolanaConfig represents Solana node configuration. It is consumed by the
// "solana" chain adapter; the "geth" section is the EVM counterpart.
type SolanaConfig struct {
	NodeURL    string `yaml:"rpc_url"`
	WsURL      string `yaml:"ws_url"`
	APIKey     string `yaml:"api_key"`
	APIKeyType string `yaml:"api_key_type"`
	// Commitment is the Solana commitment level used for block fetching.
	// Only "confirmed" and "finalized" are valid; block RPC methods reject
	// "processed". Tokens mode takes "finalized" only, and defaults to it.
	Commitment string `yaml:"commitment"`
	// MaxSupportedTransactionVersion is passed as maxSupportedTransactionVersion
	// on getBlock calls. 0 or negative = DefaultSolanaMaxSupportedTxVersion.
	MaxSupportedTransactionVersion int `yaml:"max_supported_transaction_version"`
	// Rewards controls whether per-block rewards are fetched. Nil = enabled.
	Rewards *bool `yaml:"rewards"`
	// ArchiveRPCURL optionally routes historical backfill (slots below the
	// full-node ledger floor) to an archive endpoint. Empty = disabled.
	ArchiveRPCURL string `yaml:"archive_rpc_url"`
	// DialTimeoutSeconds bounds the startup RPC/WS dial phase when positive.
	// 0 or negative = DefaultSolanaDialTimeoutSeconds (env: SOLANA_DIAL_TIMEOUT_SECONDS).
	DialTimeoutSeconds int `yaml:"dial_timeout_seconds"`
	// SkipVerifyDelayMs paces the refetches that verify a would-be skipped
	// near-tip slot before the permanent-skip verdict: slots above the tip wait
	// in the processor's not-found loop and misses far below the tip bypass
	// verification, so this knob never touches steady-state indexing. In tokens
	// mode it also paces a balance read's calls asked again while the node is
	// behind the read's slot.
	// 0 or negative = DefaultSolanaSkipVerifyDelayMs (env: SOLANA_SKIP_VERIFY_DELAY_MS).
	SkipVerifyDelayMs int `yaml:"skip_verify_delay_ms"`
}

// RewardsEnabled reports whether block rewards should be fetched. A nil
// Rewards pointer means enabled.
func (s *SolanaConfig) RewardsEnabled() bool {
	return s.Rewards == nil || *s.Rewards
}

func applySolanaDefaults(cfg *Config) {
	if strings.TrimSpace(cfg.Solana.Commitment) == "" {
		cfg.Solana.Commitment = DefaultSolanaCommitment
		if cfg.Chain.Mode == ChainModeTokens {
			cfg.Solana.Commitment = finalizedCommitment
		}
	}
	if cfg.Solana.MaxSupportedTransactionVersion <= 0 {
		cfg.Solana.MaxSupportedTransactionVersion = DefaultSolanaMaxSupportedTxVersion
	}
	if cfg.Solana.DialTimeoutSeconds <= 0 {
		cfg.Solana.DialTimeoutSeconds = DefaultSolanaDialTimeoutSeconds
	}
	if cfg.Solana.SkipVerifyDelayMs <= 0 {
		cfg.Solana.SkipVerifyDelayMs = DefaultSolanaSkipVerifyDelayMs
	}
}

func validateSolanaConfig(cfg *Config) error {
	if strings.TrimSpace(cfg.Solana.NodeURL) == "" {
		return fmt.Errorf("solana adapter requires a non-empty solana.rpc_url (env: SOLANA_RPC_URL)")
	}
	switch cfg.Solana.Commitment {
	case DefaultSolanaCommitment, finalizedCommitment:
	default:
		return fmt.Errorf(
			"invalid solana.commitment %q: must be %q or %q; block RPC methods reject %q",
			cfg.Solana.Commitment, DefaultSolanaCommitment, finalizedCommitment, "processed",
		)
	}
	if cfg.Chain.Mode == ChainModeTokens && cfg.Solana.Commitment != finalizedCommitment {
		return fmt.Errorf("%w: got %q", ErrCommitmentInTokensMode, cfg.Solana.Commitment)
	}
	// The WebSocket is an optional slot hint; a malformed URL silently degrades
	// to polling, so a typo must fail at load rather than go unnoticed. An
	// unexpanded ${VAR} placeholder is resolved by deployment envsubst and
	// cannot be judged for scheme at load time, so it is exempt.
	if wsURL := strings.TrimSpace(cfg.Solana.WsURL); wsURL != "" &&
		!strings.HasPrefix(wsURL, "${") &&
		!strings.HasPrefix(wsURL, "ws://") && !strings.HasPrefix(wsURL, "wss://") {
		return fmt.Errorf("invalid solana.ws_url %q: must use the ws:// or wss:// scheme", wsURL)
	}
	return nil
}

// applySolanaEnvOverrides applies the Solana adapter's environment variable overrides.
func applySolanaEnvOverrides(cfg *Config) {
	if solanaRPCURL := os.Getenv("SOLANA_RPC_URL"); solanaRPCURL != "" {
		cfg.Solana.NodeURL = solanaRPCURL
	}
	if solanaWsURL := os.Getenv("SOLANA_WS_URL"); solanaWsURL != "" {
		cfg.Solana.WsURL = solanaWsURL
	}
	if solanaAPIKey := os.Getenv("SOLANA_API_KEY"); solanaAPIKey != "" {
		cfg.Solana.APIKey = solanaAPIKey
	}
	if solanaAPIKeyType := os.Getenv("SOLANA_API_KEY_TYPE"); solanaAPIKeyType != "" {
		cfg.Solana.APIKeyType = solanaAPIKeyType
	}
	if solanaArchiveRPCURL := os.Getenv("SOLANA_ARCHIVE_RPC_URL"); solanaArchiveRPCURL != "" {
		cfg.Solana.ArchiveRPCURL = solanaArchiveRPCURL
	}
	if solanaCommitment := os.Getenv("SOLANA_COMMITMENT"); solanaCommitment != "" {
		cfg.Solana.Commitment = solanaCommitment
	}
	if solanaDialTimeout := os.Getenv("SOLANA_DIAL_TIMEOUT_SECONDS"); solanaDialTimeout != "" {
		if n, err := strconv.Atoi(solanaDialTimeout); err == nil {
			cfg.Solana.DialTimeoutSeconds = n
		}
	}
	if solanaSkipVerifyDelay := os.Getenv("SOLANA_SKIP_VERIFY_DELAY_MS"); solanaSkipVerifyDelay != "" {
		if n, err := strconv.Atoi(solanaSkipVerifyDelay); err == nil {
			cfg.Solana.SkipVerifyDelayMs = n
		}
	}
}
