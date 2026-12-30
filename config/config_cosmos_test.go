package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeCosmosConfig writes a minimal cosmos-evm config with the given extra
// YAML (geth and cosmos sections) and returns its path.
func writeCosmosConfig(t *testing.T, sections string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := "chain:\n  name: \"Kava\"\n  network: \"Mainnet\"\n  adapter: \"cosmos\"\n  chain_id: 2222\ndefradb:\n  embedded: true\n" + sections
	require.NoError(t, os.WriteFile(path, []byte(yaml), 0o600))
	return path
}

// clearCosmosEnv isolates a test from GETH_*/COSMOS_* in the developer's
// environment and .env: an empty value counts as unset in the overrides.
func clearCosmosEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"GETH_RPC_URL", "GETH_WS_URL", "COSMOS_HOST", "COSMOS_RPC_URL", "COSMOS_LCD_URL", "COSMOS_CHAIN_ID",
		"COSMOS_REQUEST_TIMEOUT_SECONDS", "CHAIN_NAME", "CHAIN_NETWORK", "CHAIN_ID", "CHAIN_ADAPTER", "SCHEMA_AUTH_MODE",
	} {
		t.Setenv(k, "")
	}
}

// withCosmosChainID is clearCosmosEnv for tests about other settings: it
// supplies the required cosmos.chain_id from the environment.
func withCosmosChainID(t *testing.T) {
	t.Helper()
	clearCosmosEnv(t)
	t.Setenv("COSMOS_CHAIN_ID", "kava_2222-10")
}

func TestLoadConfig_CosmosRequiresCosmosChainID(t *testing.T) {
	clearCosmosEnv(t)
	_, err := LoadConfig(writeCosmosConfig(t, "cosmos:\n  host: \"node.example\"\n"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cosmos.chain_id")
}

func TestLoadConfig_CosmosChainID(t *testing.T) {
	clearCosmosEnv(t)
	cfg, err := LoadConfig(writeCosmosConfig(t, "cosmos:\n  host: \"node.example\"\n  chain_id: \"kava_2222-10\"\n"))
	require.NoError(t, err)
	assert.Equal(t, "kava_2222-10", cfg.Cosmos.ChainID)

	t.Setenv("COSMOS_CHAIN_ID", "kava_2222-11")
	cfg, err = LoadConfig(writeCosmosConfig(t, "cosmos:\n  host: \"node.example\"\n  chain_id: \"kava_2222-10\"\n"))
	require.NoError(t, err)
	assert.Equal(t, "kava_2222-11", cfg.Cosmos.ChainID, "COSMOS_CHAIN_ID overrides the file")
}

func TestLoadConfig_CosmosHostDerivesEndpoints(t *testing.T) {
	withCosmosChainID(t)
	cfg, err := LoadConfig(writeCosmosConfig(t, "cosmos:\n  host: \"node.example\"\n"))
	require.NoError(t, err)
	assert.Equal(t, "http://node.example:8545", cfg.Geth.NodeURL)
	assert.Equal(t, "http://node.example:26657", cfg.Cosmos.RPCURL)
	assert.Equal(t, "http://node.example:1317", cfg.Cosmos.LCDURL)
}

func TestLoadConfig_CosmosExplicitURLsWinOverHost(t *testing.T) {
	withCosmosChainID(t)
	cfg, err := LoadConfig(writeCosmosConfig(t,
		"geth:\n  node_url: \"https://evm.example\"\ncosmos:\n  host: \"node.example\"\n  rpc_url: \"https://rpc.example\"\n"))
	require.NoError(t, err)
	assert.Equal(t, "https://evm.example", cfg.Geth.NodeURL)
	assert.Equal(t, "https://rpc.example", cfg.Cosmos.RPCURL)
	assert.Equal(t, "http://node.example:1317", cfg.Cosmos.LCDURL, "only the empty endpoint is derived")
}

func TestLoadConfig_CosmosEnvOverrides(t *testing.T) {
	withCosmosChainID(t)
	t.Setenv("COSMOS_RPC_URL", "https://rpc.env")
	t.Setenv("COSMOS_LCD_URL", "https://lcd.env")
	t.Setenv("GETH_RPC_URL", "https://evm.env")
	t.Setenv("COSMOS_REQUEST_TIMEOUT_SECONDS", "7")
	cfg, err := LoadConfig(writeCosmosConfig(t, ""))
	require.NoError(t, err)
	assert.Equal(t, "https://rpc.env", cfg.Cosmos.RPCURL)
	assert.Equal(t, "https://lcd.env", cfg.Cosmos.LCDURL)
	assert.Equal(t, "https://evm.env", cfg.Geth.NodeURL)
	assert.Equal(t, 7, cfg.Cosmos.RequestTimeoutSeconds)
}

func TestLoadConfig_CosmosValidation(t *testing.T) {
	tests := []struct {
		name     string
		sections string
		wantErr  string
	}{
		{"no native endpoints", "geth:\n  node_url: \"https://evm.example\"\n", "cosmos.rpc_url and cosmos.lcd_url"},
		{"lcd missing", "geth:\n  node_url: \"https://evm.example\"\ncosmos:\n  rpc_url: \"https://rpc.example\"\n", "cosmos.rpc_url and cosmos.lcd_url"},
		{"no evm endpoint", "cosmos:\n  rpc_url: \"https://rpc.example\"\n  lcd_url: \"https://lcd.example\"\n", "geth node_url/ws_url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withCosmosChainID(t)
			_, err := LoadConfig(writeCosmosConfig(t, tt.sections))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestLoadConfig_CosmosRequiresChainID(t *testing.T) {
	withCosmosChainID(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("chain:\n  name: \"Kava\"\n  network: \"Mainnet\"\n  adapter: \"cosmos\"\ndefradb:\n  embedded: true\ncosmos:\n  host: \"node.example\"\n"), 0o600))
	_, err := LoadConfig(path)
	require.ErrorIs(t, err, ErrChainIDUnset)
}

func TestLoadConfig_ShippedCosmosConfigs(t *testing.T) {
	for _, tc := range []struct {
		file, prefix  string
		chainID       uint64
		cosmosChainID string
		env           map[string]string
	}{
		// The cosmos adapter's default config (ShinzoHub testnet), which release builds require.
		{"config_cosmos.yaml", "Shinzohub__Testnet", 91273001, "91273001", nil},
		// Kava ships no endpoints: they come from the environment.
		{"config_kava.yaml", "Kava__Mainnet", 2222, "kava_2222-10", map[string]string{
			"GETH_RPC_URL": "https://evm.kava.example", "COSMOS_RPC_URL": "https://rpc.kava.example", "COSMOS_LCD_URL": "https://lcd.kava.example",
		}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			clearCosmosEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cfg, err := LoadConfig(tc.file)
			require.NoError(t, err)
			assert.Equal(t, CosmosChainAdapter, cfg.Chain.Adapter)
			assert.Equal(t, tc.prefix, cfg.Chain.Name+"__"+cfg.Chain.Network)
			assert.Equal(t, tc.chainID, cfg.Chain.ChainID)
			assert.Equal(t, tc.cosmosChainID, cfg.Cosmos.ChainID)
			assert.NotEmpty(t, cfg.Geth.NodeURL)
			assert.NotEmpty(t, cfg.Cosmos.RPCURL)
			assert.NotEmpty(t, cfg.Cosmos.LCDURL)
		})
	}
}

// TestLoadConfig_KavaRequiresEndpoints pins that config_kava.yaml carries no
// public endpoint: started without the endpoint env vars, it fails at load
// instead of indexing from a rate-limited public node.
func TestLoadConfig_KavaRequiresEndpoints(t *testing.T) {
	withCosmosChainID(t)
	_, err := LoadConfig("config_kava.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "COSMOS_RPC_URL")

	// The CometBFT and REST URLs alone are not enough: the EVM endpoint is required too.
	t.Setenv("COSMOS_RPC_URL", "https://rpc.kava.example")
	t.Setenv("COSMOS_LCD_URL", "https://lcd.kava.example")
	_, err = LoadConfig("config_kava.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GETH_RPC_URL")
}

func TestLoadConfig_CosmosRequestTimeoutDefault(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		want       int
	}{
		{name: "unset", want: DefaultCosmosRequestTimeoutSeconds},
		{name: "zero", line: "  request_timeout_seconds: 0\n", want: DefaultCosmosRequestTimeoutSeconds},
		{name: "negative", line: "  request_timeout_seconds: -5\n", want: DefaultCosmosRequestTimeoutSeconds},
		{name: "explicit", line: "  request_timeout_seconds: 12\n", want: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withCosmosChainID(t)
			cfg, err := LoadConfig(writeCosmosConfig(t, "cosmos:\n  host: \"node.example\"\n"+tc.line))
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.Cosmos.RequestTimeoutSeconds)
		})
	}
}
