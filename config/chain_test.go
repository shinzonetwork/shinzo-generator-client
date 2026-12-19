package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testChain names a chain that validateConfig accepts.
var testChain = ChainConfig{Name: "Ethereum", Network: "Mainnet", ChainID: 1, Adapter: DefaultChainAdapter}

func TestLoadConfig_ChainRequired(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		chain   string
		wantErr error
	}{
		// Every chain must name itself: validateChainConfig rejects a
		// missing section, name, or network with ErrChainUnset, and an
		// EVM chain additionally needs its chain ID.
		{name: "no chain section", chain: "", wantErr: ErrChainUnset},
		{name: "no network", chain: "chain:\n  name: \"Ethereum\"\n  chain_id: 1\n", wantErr: ErrChainUnset},
		{name: "no name", chain: "chain:\n  network: \"Mainnet\"\n  chain_id: 1\n", wantErr: ErrChainUnset},
		{name: "no chain id", chain: "chain:\n  name: \"Ethereum\"\n  network: \"Mainnet\"\n", wantErr: ErrChainIDUnset},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			configPath := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(configPath, []byte(tt.chain+"defradb:\n  embedded: true\n"), 0o600))

			_, err := LoadConfig(configPath)
			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestValidateChainNames(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		chain   string
		network string
		wantErr error
	}{
		{name: "capitalized words", chain: "Ethereum", network: "Mainnet"},
		{name: "lower-case first letter", chain: "Ethereum", network: "mainnet", wantErr: ErrInvalidChainName},
		{name: "digits after the first letter", chain: "Base2", network: "Sepolia1"},
		{name: "space", chain: "Arbitrum One", network: "Mainnet", wantErr: ErrInvalidChainName},
		{name: "hyphen", chain: "Ethereum", network: "Ethereum-Sepolia", wantErr: ErrInvalidChainName},
		{name: "underscore", chain: "Arbitrum_One", network: "Mainnet", wantErr: ErrInvalidChainName},
		{name: "starts with a digit", chain: "Ethereum", network: "1Mainnet", wantErr: ErrInvalidChainName},
		{name: "non-ASCII letter", chain: "Éthereum", network: "Mainnet", wantErr: ErrInvalidChainName},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.ErrorIs(t, ValidateChainNames(tt.chain, tt.network), tt.wantErr)
		})
	}
}

func TestLoadConfig_InvalidChainName(t *testing.T) {
	t.Setenv("CHAIN_NAME", "Arbitrum One")
	_, err := LoadConfig("config.yaml")
	require.ErrorIs(t, err, ErrInvalidChainName)
}

func TestApplyChainEnvOverrides_ChainID(t *testing.T) {
	t.Setenv("CHAIN_ID", "11155111")
	cfg := &Config{Chain: testChain}
	require.NoError(t, applyChainEnvOverrides(cfg))
	require.Equal(t, uint64(11155111), cfg.Chain.ChainID)

	t.Setenv("CHAIN_ID", "sepolia")
	require.Error(t, applyChainEnvOverrides(cfg))
}

func TestValidateConfig_ChainMode(t *testing.T) {
	t.Parallel()
	usd1 := Token{Address: "0x8d0d000ee44948fc98c9b98a4fa4921476f08b0d", SupplySlot: "0x2"}
	const usdtMint = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"
	cases := []struct {
		name      string
		mode      string
		tokens    []Token
		interval  int64
		pollMs    int64
		snapshots bool
		incoming  bool
		tron      bool
		bitcoin   bool
		solana    bool
		wantErr   error
	}{
		{name: "full by default", mode: ""},
		{name: "full", mode: ChainModeFull},
		{name: "tokens", mode: ChainModeTokens, tokens: []Token{usd1, {Address: "8D0D000EE44948FC98C9B98A4FA4921476F08B0E", SupplySlot: "0x0"}}, interval: 1},
		{name: "unknown mode", mode: "logs", wantErr: ErrInvalidChainMode},
		{name: "tokens mode without tokens", mode: ChainModeTokens, interval: 1, wantErr: ErrNoTokens},
		{name: "tokens in full mode", mode: ChainModeFull, tokens: []Token{usd1}, wantErr: ErrTokenKeyInFullMode},
		{name: "state capture interval in full mode", mode: ChainModeFull, interval: 1, wantErr: ErrTokenKeyInFullMode},
		{name: "finalized poll interval in full mode", mode: ChainModeFull, pollMs: 500, wantErr: ErrTokenKeyInFullMode},
		{name: "invalid address", mode: ChainModeTokens, tokens: []Token{{Address: "0x8d0d", SupplySlot: "0x2"}}, interval: 1, wantErr: ErrInvalidContractAddress},
		{name: "same address twice", mode: ChainModeTokens, tokens: []Token{usd1, {Address: "8D0D000EE44948FC98C9B98A4FA4921476F08B0D", SupplySlot: "0x3"}}, interval: 1, wantErr: ErrDuplicateToken},
		{name: "token without a supply slot", mode: ChainModeTokens, tokens: []Token{{Address: usd1.Address}}, interval: 1, wantErr: ErrInvalidSupplySlot},
		{name: "state capture interval below 1", mode: ChainModeTokens, tokens: []Token{usd1}, wantErr: ErrInvalidStateCaptureInterval},
		{name: "finalized poll interval in tokens mode", mode: ChainModeTokens, tokens: []Token{usd1}, interval: 1, pollMs: 500},
		{name: "finalized poll interval below 0", mode: ChainModeTokens, tokens: []Token{usd1}, interval: 1, pollMs: -1, wantErr: ErrInvalidFinalizedPollInterval},
		{name: "snapshots in full mode", mode: ChainModeFull, snapshots: true},
		{name: "snapshots in tokens mode", mode: ChainModeTokens, tokens: []Token{usd1}, interval: 1, snapshots: true, wantErr: ErrSnapshotsInTokensMode},
		{name: "incoming documents in full mode", mode: ChainModeFull, incoming: true},
		{name: "incoming documents in tokens mode", mode: ChainModeTokens, tokens: []Token{usd1}, interval: 1, incoming: true, wantErr: ErrAcceptIncomingInTokensMode},
		{name: "wallets on evm", mode: ChainModeTokens, tokens: []Token{{Address: usd1.Address, SupplySlot: "0x2", Wallets: []string{usd1.Address}}}, interval: 1, wantErr: ErrTokenKeyNotRead},
		{name: "tokens mode with the tron adapter", mode: ChainModeTokens, tokens: []Token{{Address: usd1.Address, Wallets: []string{usd1.Address}}}, interval: 1, tron: true},
		{name: "supply slot on tron", mode: ChainModeTokens, tokens: []Token{usd1}, interval: 1, tron: true, wantErr: ErrTokenKeyNotRead},
		{name: "wallet with its tron prefix", mode: ChainModeTokens, tokens: []Token{{Address: usd1.Address, Wallets: []string{"41" + usd1.Address[2:]}}}, interval: 1, tron: true, wantErr: ErrInvalidContractAddress},
		{name: "wallet listed twice", mode: ChainModeTokens, tokens: []Token{{Address: usd1.Address, Wallets: []string{usd1.Address, strings.ToUpper(usd1.Address[2:])}}}, interval: 1, tron: true, wantErr: ErrDuplicateWallet},
		{name: "tokens mode with the bitcoin adapter", mode: ChainModeTokens, tokens: []Token{usd1}, interval: 1, bitcoin: true, wantErr: ErrInvalidChainMode},
		{name: "full mode with the tron adapter", mode: ChainModeFull, tron: true},
		{name: "tokens mode with the solana adapter", mode: ChainModeTokens, tokens: []Token{{Address: usdtMint}}, solana: true},
		{name: "contract address on solana", mode: ChainModeTokens, tokens: []Token{{Address: usd1.Address}}, solana: true, wantErr: ErrInvalidMintAddress},
		{name: "mint address cut short", mode: ChainModeTokens, tokens: []Token{{Address: usdtMint[:40]}}, solana: true, wantErr: ErrInvalidMintAddress},
		{name: "supply slot on solana", mode: ChainModeTokens, tokens: []Token{{Address: usdtMint, SupplySlot: "0x2"}}, solana: true, wantErr: ErrTokenKeyNotRead},
		{name: "wallets on solana", mode: ChainModeTokens, tokens: []Token{{Address: usdtMint, Wallets: []string{usdtMint}}}, solana: true, wantErr: ErrTokenKeyNotRead},
		{name: "state capture interval on solana", mode: ChainModeTokens, tokens: []Token{{Address: usdtMint}}, interval: 1, solana: true, wantErr: ErrTokenKeyNotRead},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &Config{Chain: testChain}
			cfg.Chain.Mode = tt.mode
			cfg.Chain.Tokens = tt.tokens
			cfg.Chain.StateCaptureInterval = tt.interval
			cfg.Chain.FinalizedPollIntervalMs = tt.pollMs
			cfg.Snapshot.Enabled = tt.snapshots
			cfg.DefraDB.P2P.AcceptIncoming = tt.incoming
			cfg.DefraDB.Embedded = true
			cfg.Indexer.SchemaAuthMode = constants.SchemaAuthModeToken
			if tt.tron {
				cfg.Chain.Adapter = TronChainAdapter
				cfg.Tron.NodeURL = "https://tron.example"
				cfg.Tron.GRPCURL = "https://grpc.tron.example"
			}
			if tt.bitcoin {
				cfg.Chain.Adapter = BitcoinAdapter
				cfg.Bitcoin.RPCURL, cfg.Bitcoin.RPCUser, cfg.Bitcoin.RPCPassword = "https://bitcoin.example", "user", "password"
				cfg.Bitcoin.ConfirmationDepth = 6
			}
			if tt.solana {
				cfg.Chain.Adapter = SolanaAdapter
				cfg.Solana.NodeURL = "https://solana.example"
				cfg.Solana.Commitment = "finalized"
			}
			require.ErrorIs(t, validateConfig(cfg), tt.wantErr)
		})
	}
}

// ContractAddress takes either letter case, with or without 0x, and refuses anything that is not
// 20 bytes of hex.
func TestContractAddress(t *testing.T) {
	t.Parallel()
	const usd1 = "8d0d000ee44948fc98c9b98a4fa4921476f08b0d"
	cases := []struct {
		name    string
		raw     string
		want    string
		wantErr error
	}{
		{name: "lower case with 0x", raw: "0x" + usd1, want: usd1},
		{name: "upper case without 0x", raw: strings.ToUpper(usd1), want: usd1},
		{name: "short", raw: "0x8d0d", wantErr: ErrInvalidContractAddress},
		{name: "long", raw: "0x" + usd1 + "00", wantErr: ErrInvalidContractAddress},
		{name: "not hex", raw: "0x" + usd1[:39] + "g", wantErr: ErrInvalidContractAddress},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ContractAddress(tt.raw)
			require.ErrorIs(t, err, tt.wantErr)
			require.Equal(t, tt.want, got)
		})
	}
}

// The tokens-mode keys load from YAML under the names config.yaml documents.
func TestLoadConfig_TokensMode(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
chain:
  name: "Bsc"
  network: "Mainnet"
  chain_id: 56
  mode: "tokens"
  tokens:
    - address: "0x8d0d000ee44948fc98c9b98a4fa4921476f08b0d"
      supply_slot: "0x2"
  state_capture_interval: 100
  finalized_poll_interval_ms: 250
defradb:
  url: "http://localhost:9181"
`), 0o600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	require.Equal(t, []Token{{Address: "0x8d0d000ee44948fc98c9b98a4fa4921476f08b0d", SupplySlot: "0x2"}}, cfg.Chain.Tokens)
	require.Equal(t, int64(100), cfg.Chain.StateCaptureInterval)
	require.Equal(t, int64(250), cfg.Chain.FinalizedPollIntervalMs)
}

func TestApplyChainEnvOverrides_Mode(t *testing.T) {
	t.Setenv("CHAIN_MODE", ChainModeTokens)
	t.Setenv("CHAIN_TOKENS", " 0xaa:0x1, 0xbb : 0x2 ")
	t.Setenv("CHAIN_STATE_CAPTURE_INTERVAL", "10")
	t.Setenv("CHAIN_FINALIZED_POLL_INTERVAL_MS", "250")
	cfg := &Config{Chain: testChain}
	require.NoError(t, applyChainEnvOverrides(cfg))
	require.Equal(t, ChainModeTokens, cfg.Chain.Mode)
	require.Equal(t, []Token{{Address: "0xaa", SupplySlot: "0x1"}, {Address: "0xbb", SupplySlot: "0x2"}}, cfg.Chain.Tokens)
	require.Equal(t, int64(10), cfg.Chain.StateCaptureInterval)
	require.Equal(t, int64(250), cfg.Chain.FinalizedPollIntervalMs)

	t.Setenv("CHAIN_TOKENS", "0xaa:0x1,0xbb")
	require.ErrorIs(t, applyChainEnvOverrides(cfg), ErrInvalidChainTokensEnv)

	t.Setenv("CHAIN_TOKENS", "0xaa:0x1")
	t.Setenv("CHAIN_STATE_CAPTURE_INTERVAL", "ten")
	require.Error(t, applyChainEnvOverrides(cfg))

	t.Setenv("CHAIN_STATE_CAPTURE_INTERVAL", "10")
	t.Setenv("CHAIN_FINALIZED_POLL_INTERVAL_MS", "fast")
	require.Error(t, applyChainEnvOverrides(cfg))
}

func TestApplyChainEnvOverrides_FileWallets(t *testing.T) {
	t.Setenv("CHAIN_TOKENS", "0xaa:")
	cfg := &Config{Chain: ChainConfig{Adapter: TronChainAdapter, Tokens: []Token{{Address: "0xaa", Wallets: []string{"0xcc"}}}}}
	require.ErrorIs(t, applyChainEnvOverrides(cfg), ErrChainTokensEnvDropsWallets)
}

// The container image runs with the shipped config, so it must name a chain the generator accepts.
func TestLoadConfig_ShippedConfig(t *testing.T) {
	t.Setenv("SCHEMA_AUTH_MODE", "none")
	t.Setenv("GETH_RPC_URL", "") // empty counts as unset: the shipped placeholder must survive
	cfg, err := LoadConfig("config.yaml")
	require.NoError(t, err)
	require.Equal(t, uint64(1), cfg.Chain.ChainID)
}

// Each shipped per-chain config must load, name its chain, carry the chain ID
// the RPC is checked against, and keep its store (and the snapshots inside it)
// separate from every other chain's.
func TestLoadConfig_ShippedChainConfigs(t *testing.T) {
	// Env overrides win over the file; clear the ones a developer's .env may set.
	for _, k := range []string{"CHAIN_NAME", "CHAIN_NETWORK", "CHAIN_ID", "CHAIN_ADAPTER", "GETH_RPC_URL", "GETH_WS_URL", "DEFRADB_STORE_PATH"} {
		t.Setenv(k, "")
	}
	t.Setenv("SCHEMA_AUTH_MODE", "none")

	cases := []struct {
		file, name, network, store string
		chainID                    uint64
	}{
		{"config_bsc.yaml", "BSC", "Mainnet", "./.defra-bsc", 56},
		{"config_polygon.yaml", "Polygon", "Mainnet", "./.defra-polygon", 137},
		{"config_polygon_amoy.yaml", "Polygon", "Amoy", "./.defra-polygon-amoy", 80002},
		{"config_avalanche.yaml", "Avalanche", "Mainnet", "./.defra-avalanche", 43114},
		{"config_celo.yaml", "Celo", "Mainnet", "./.defra-celo", 42220},
		{"config_kaia.yaml", "Kaia", "Mainnet", "./.defra-kaia", 8217},
	}
	stores := map[string]string{}
	for _, tc := range cases {
		cfg, err := LoadConfig(tc.file)
		require.NoError(t, err, tc.file)
		assert.Equal(t, tc.name, cfg.Chain.Name, tc.file)
		assert.Equal(t, tc.network, cfg.Chain.Network, tc.file)
		assert.Equal(t, tc.chainID, cfg.Chain.ChainID, tc.file)
		assert.Equal(t, DefaultChainAdapter, cfg.Chain.Adapter, tc.file)
		assert.Equal(t, tc.store, cfg.DefraDB.Store.Path, tc.file)
		assert.Equal(t, tc.store+"/snapshots", cfg.Snapshot.Dir, "%s: snapshots live inside the chain's own store", tc.file)
		assert.Equal(t, "${GETH_RPC_URL}", cfg.Geth.NodeURL,
			"%s: the endpoint comes from GETH_RPC_URL, so an image started without it fails instead of using a public node", tc.file)
		assert.GreaterOrEqual(t, int64(cfg.Snapshot.MaxSnapshots)*cfg.Snapshot.BlocksPerFile, cfg.Pruner.MaxBlocks,
			"%s: snapshots must cover the pruner's retention window", tc.file)
		prev, dup := stores[tc.store]
		assert.False(t, dup, "%s shares its store with %s", tc.file, prev)
		stores[tc.store] = tc.file
	}
}
