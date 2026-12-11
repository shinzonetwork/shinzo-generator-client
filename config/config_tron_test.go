package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// neutralizeTronEnv pins the TRON_* variables to empty strings so ambient shell
// or .env values cannot leak into a test. godotenv does not override variables
// that are already set, and applyEnvOverrides skips empty values.
func neutralizeTronEnv(t *testing.T) {
	t.Helper()
	t.Setenv("TRON_RPC_URL", "")
	t.Setenv("TRON_SOLIDITY_RPC_URL", "")
	t.Setenv("TRON_GRPC_URL", "")
	t.Setenv("TRON_GRPC_API_KEY", "")
	t.Setenv("TRON_API_KEY", "")
	t.Setenv("TRON_API_KEY_TYPE", "")
	t.Setenv("TRON_DIAL_TIMEOUT_SECONDS", "")
}

func TestValidateConfig_Tron(t *testing.T) {
	t.Parallel()
	// One table for the tron validation contract: a complete tron config
	// passes, a missing or whitespace-only node URL reports the offending
	// field, tokens mode also needs the gRPC URL, and the evm adapter keeps
	// passing with an entirely empty tron section (the section stays inert
	// outside the tron adapter).
	tests := []struct {
		name    string
		adapter string
		mode    string
		nodeURL string
		grpcURL string
		wantErr string
	}{
		{"tron with node url", TronChainAdapter, "", "https://api.trongrid.io", "", ""},
		{"tron without node url", TronChainAdapter, "", "", "", "tron.node_url"},
		{"tron with whitespace-only node url", TronChainAdapter, "", "   ", "", "tron.node_url"},
		{"tron tokens mode with grpc url", TronChainAdapter, ChainModeTokens, "https://api.trongrid.io", "https://grpc.trongrid.io:443", ""},
		{"tron tokens mode without grpc url", TronChainAdapter, ChainModeTokens, "https://api.trongrid.io", "", "tron.grpc_url"},
		{"evm with empty tron section", DefaultChainAdapter, "", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &Config{}
			cfg.DefraDB.Embedded = true
			cfg.Chain.Adapter = tt.adapter
			cfg.Chain.Mode = tt.mode
			if tt.mode == ChainModeTokens {
				cfg.Chain.Tokens = []Token{{Address: "a614f803b6fd780986a42c78ec9c7f77e6ded13c"}}
				cfg.Chain.StateCaptureInterval = 1
			}
			cfg.Tron.NodeURL = tt.nodeURL
			cfg.Tron.GRPCURL = tt.grpcURL
			cfg.Indexer.SchemaAuthMode = constants.SchemaAuthModeToken

			err := validateConfig(cfg)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestApplyDefaults_TronDialTimeoutSeconds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input int
		want  int
	}{
		{"unset", 0, DefaultTronDialTimeoutSeconds},
		{"negative", -5, DefaultTronDialTimeoutSeconds},
		{"preset preserved", 42, 42},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &Config{Tron: TronConfig{DialTimeoutSeconds: tt.input}}
			applyDefaults(cfg)
			assert.Equal(t, tt.want, cfg.Tron.DialTimeoutSeconds, "Tron.DialTimeoutSeconds")
		})
	}
}

func TestApplyEnvOverrides_TronConfig(t *testing.T) {
	cfg := &Config{}
	t.Setenv("TRON_RPC_URL", "https://api.trongrid.io")
	t.Setenv("TRON_SOLIDITY_RPC_URL", "https://solidity.tron.example.test")
	t.Setenv("TRON_GRPC_URL", "https://grpc.tron.example.test:443")
	t.Setenv("TRON_GRPC_API_KEY", "grpc-key-123")
	t.Setenv("TRON_API_KEY", "key-123")
	t.Setenv("TRON_API_KEY_TYPE", "X-Api-Key")
	t.Setenv("TRON_DIAL_TIMEOUT_SECONDS", "30")
	require.NoError(t, applyEnvOverrides(cfg))

	assert.Equal(t, "https://api.trongrid.io", cfg.Tron.NodeURL, "Tron.NodeURL")
	assert.Equal(t, "https://solidity.tron.example.test", cfg.Tron.SolidityURL, "Tron.SolidityURL")
	assert.Equal(t, "https://grpc.tron.example.test:443", cfg.Tron.GRPCURL, "Tron.GRPCURL")
	assert.Equal(t, "grpc-key-123", cfg.Tron.GRPCAPIKey, "Tron.GRPCAPIKey")
	assert.Equal(t, "key-123", cfg.Tron.APIKey, "Tron.APIKey")
	assert.Equal(t, "X-Api-Key", cfg.Tron.APIKeyType, "Tron.APIKeyType")
	assert.Equal(t, 30, cfg.Tron.DialTimeoutSeconds, "Tron.DialTimeoutSeconds")
}

func TestApplyEnvOverrides_TronInvalidTimeoutIgnored(t *testing.T) {
	cfg := &Config{Tron: TronConfig{DialTimeoutSeconds: 7}}
	t.Setenv("TRON_DIAL_TIMEOUT_SECONDS", "not_a_number")
	require.NoError(t, applyEnvOverrides(cfg))

	assert.Equal(t, 7, cfg.Tron.DialTimeoutSeconds, "invalid env value should be ignored, preset preserved")
}

func TestLoadConfig_TronAdapter(t *testing.T) {
	neutralizeTronEnv(t)
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config-tron.yaml")

	configContent := `
chain:
  name: "Tron"
  network: "Mainnet"
  chain_id: 0
  adapter: "tron"
tron:
  node_url: "https://api.trongrid.io"
defradb:
  embedded: true
`

	require.NoError(t, os.WriteFile(configPath, []byte(configContent), 0o600))

	cfg, err := LoadConfig(configPath)
	require.NoError(t, err)
	assert.Equal(t, "tron", cfg.Chain.Adapter, "Chain.Adapter")
	assert.Equal(t, "https://api.trongrid.io", cfg.Tron.NodeURL, "Tron.NodeURL")
	assert.Equal(t, DefaultTronDialTimeoutSeconds, cfg.Tron.DialTimeoutSeconds, "Tron.DialTimeoutSeconds default")

	// A tron config that omits chain.name must default to Tron, not
	// Ethereum: otherwise collections derive the Ethereum__Mainnet prefix
	// from the tron adapter's own SDL.
	namelessPath := filepath.Join(tempDir, "config-tron-noname.yaml")
	namelessContent := `
chain:
  network: "Mainnet"
  adapter: "tron"
tron:
  node_url: "https://api.trongrid.io"
defradb:
  embedded: true
`
	require.NoError(t, os.WriteFile(namelessPath, []byte(namelessContent), 0o600))

	nameless, err := LoadConfig(namelessPath)
	require.NoError(t, err)
	assert.Equal(t, "Tron", nameless.Chain.Name, "Chain.Name tron default")
	assert.Equal(t, "Mainnet", nameless.Chain.Network, "Chain.Network default")
	assert.Equal(t, "tron", nameless.Chain.Adapter, "Chain.Adapter")
}

func TestLoadConfig_RepositoryTronConfigFile(t *testing.T) {
	neutralizeTronEnv(t)

	// Guards the shipped deployment file: it must keep parsing and passing
	// validateConfig as the config schema evolves. The tron section ships
	// empty endpoints; validateConfig rejects an empty tron.node_url, so the
	// test supplies TRON_RPC_URL exactly as a deployment would before the
	// loader runs. Empty values in the env-neutralized variables stay empty,
	// which keeps the "solidity_url empty = same host as node_url" contract.
	t.Setenv("TRON_RPC_URL", "https://api.trongrid.io")
	t.Setenv("DEFRADB_P2P_PINC_HUBS", "hub1")
	cfg, err := LoadConfig("config_tron.yaml")
	require.NoError(t, err)
	assert.Equal(t, "tron", cfg.Chain.Adapter, "Chain.Adapter")
	assert.Equal(t, "Mainnet", cfg.Chain.Network, "Chain.Network")
	assert.Equal(t, "https://api.trongrid.io", cfg.Tron.NodeURL, "Tron.NodeURL from env")
	assert.Equal(t, "", cfg.Tron.SolidityURL, "Tron.SolidityURL empty = node_url host")
	assert.Equal(t, "", cfg.Tron.APIKeyType, "Tron.APIKeyType empty = TronGrid header")
	assert.Equal(t, DefaultTronDialTimeoutSeconds, cfg.Tron.DialTimeoutSeconds, "Tron.DialTimeoutSeconds")
	assert.Equal(t, 60, cfg.Indexer.BlocksPerMinute, "Indexer.BlocksPerMinute")
}
