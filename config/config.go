package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
	"github.com/mr-tron/base58"
	codecevm "github.com/shinzonetwork/shinzo-evidence-codec/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"gopkg.in/yaml.v3"
)

// CollectionName is the legacy collection name for the shinzo network.
const CollectionName = "shinzo"

var (
	// ErrInvalidChainMode is returned for a chain.mode the generator does not run.
	ErrInvalidChainMode = errors.New("unsupported chain.mode")

	// ErrNoTokens is returned in tokens mode when chain.tokens lists no token.
	ErrNoTokens = errors.New("chain.tokens must list at least one token in tokens mode")

	// ErrTokenKeyInFullMode is returned, wrapped with the key's name, when full mode sets a key that only
	// tokens mode reads.
	ErrTokenKeyInFullMode = errors.New("only tokens mode takes this key")

	// ErrInvalidContractAddress is returned for a token address that is not 20 bytes of hex.
	ErrInvalidContractAddress = errors.New("chain.tokens addresses must be 20 bytes of hex")

	// ErrInvalidMintAddress is returned for a Solana token address that is not 32 bytes in base58.
	ErrInvalidMintAddress = errors.New("chain.tokens addresses on solana must be mint addresses of 32 bytes in base58")

	// ErrDuplicateToken is returned in tokens mode when chain.tokens lists one address twice, in either
	// letter case, with or without 0x.
	ErrDuplicateToken = errors.New("chain.tokens lists a token twice")

	// ErrInvalidSupplySlot is returned for a token whose supply_slot is not a 0x-prefixed hex storage slot
	// of at most 32 bytes.
	ErrInvalidSupplySlot = errors.New("chain.tokens supply_slot must be a 0x-prefixed hex storage slot of at most 32 bytes")

	// ErrTokenKeyNotRead is returned for a tokens-mode key the chain's adapter does not read:
	// supply_slot on tron, wallets on evm, and supply_slot, wallets and chain.state_capture_interval on solana.
	ErrTokenKeyNotRead = errors.New("the chain's adapter does not read this token key")

	// ErrDuplicateWallet is returned when a token lists one wallet twice, in either letter case, with or
	// without 0x.
	ErrDuplicateWallet = errors.New("a token lists a wallet twice")

	// ErrInvalidStateCaptureInterval is returned in tokens mode on evm and tron when
	// chain.state_capture_interval is below 1.
	ErrInvalidStateCaptureInterval = errors.New("chain.state_capture_interval must be at least 1 in tokens mode")

	// ErrInvalidFinalizedPollInterval is returned in tokens mode when chain.finalized_poll_interval_ms is
	// negative.
	ErrInvalidFinalizedPollInterval = errors.New("chain.finalized_poll_interval_ms must not be negative in tokens mode")

	// ErrInvalidChainTokensEnv is returned for a CHAIN_TOKENS entry that is not address:supply_slot.
	ErrInvalidChainTokensEnv = errors.New("CHAIN_TOKENS entries must be address:supply_slot")

	// ErrChainTokensEnvDropsWallets is returned when CHAIN_TOKENS is set and the config file's chain.tokens list
	// wallets, which CHAIN_TOKENS cannot express.
	ErrChainTokensEnvDropsWallets = errors.New("CHAIN_TOKENS cannot list wallets, so it cannot replace chain.tokens that list some")

	// ErrSnapshotsInTokensMode is returned when snapshots are enabled in tokens mode, whose schema has
	// no SnapshotSignature table to sign them in.
	ErrSnapshotsInTokensMode = errors.New("snapshot.enabled must be false in tokens mode")

	// ErrAcceptIncomingInTokensMode is returned when defradb.p2p.accept_incoming is true in tokens mode.
	// Another generator's Header for a block has the same document ID as this generator's, so a
	// replicated one would be taken as stored and leave the height without this generator's attestation.
	ErrAcceptIncomingInTokensMode = errors.New("defradb.p2p.accept_incoming must be false in tokens mode")

	// ErrCommitmentInTokensMode is returned when solana.commitment is not finalized in tokens mode, which
	// signs final blocks only.
	ErrCommitmentInTokensMode = errors.New("solana.commitment must be finalized in tokens mode")
)

// Chain modes. Full mode indexes every block, transaction, log and access-list entry. Tokens mode
// stores, per block, the raw header, each listed token's transactions and receipts with their proof
// (Evidence), the tokens' total supplies every chain.state_capture_interval blocks (StateCapture),
// and the block's signed statement (BlockAttestation).
const (
	ChainModeFull   = "full"
	ChainModeTokens = "tokens"
)

// DefaultLowestBlockQueryLimit is the default row window for the lowest-block
// number query when converter.lowest_block_query_limit is unset. A window > 1
// lets the query skip purge residue with a missing or unparsable number.
const DefaultLowestBlockQueryLimit = 1

// DevVersion is the version the generator carries when the build injects
// no version via -ldflags.
const DevVersion = "dev"

var (
	// Version is the generator version, for example "v0.7.0-ethereum-mainnet",
	// set at build time via -ldflags (see the Makefile build target and the
	// Dockerfile builder stage); "dev" when built without injection.
	Version = DevVersion //nolint:gochecknoglobals // set at build time via -ldflags
	// SupportedChainAdapters is the adapter allowlist consumed by validateConfig.
	// Later chain integrations append their adapter and union this list.
	SupportedChainAdapters = []string{DefaultChainAdapter, TronChainAdapter, BitcoinAdapter, SolanaAdapter, CosmosChainAdapter} //nolint:gochecknoglobals // fixed allowlist, same pattern as Version
)

var (
	// ErrChainUnset is returned when the config does not name the chain to index.
	ErrChainUnset = errors.New("chain.name and chain.network are required")
	// ErrChainIDUnset is returned when the config of an EVM chain has no chain ID.
	ErrChainIDUnset = errors.New("chain.chain_id is required for EVM chains")
	// ErrInvalidChainName is returned when the chain name or network cannot be part of a collection name.
	ErrInvalidChainName = errors.New("chain name and network must each be an upper-case letter followed by letters or digits")
)

const (
	// DefaultChainAdapter is the default chain adapter type, used when chain.adapter is unset.
	DefaultChainAdapter = "evm"
	// TronChainAdapter is the chain adapter for Tron indexing, used in the SupportedChainAdapters
	// allowlist and the tron-specific defaults.
	TronChainAdapter = "tron"
	// CosmosChainAdapter indexes a Cosmos SDK chain with an EVM module (e.g.
	// ShinzoHub, Kava): the EVM JSON-RPC (geth section) and the native
	// CometBFT/REST APIs (cosmos section) of the same chain. It names the
	// binary's directory (cmd/block_poster/cosmos) and its default config
	// (config_cosmos.yaml); release tags split at their first "-", so it
	// cannot be "cosmos-evm".
	CosmosChainAdapter = "cosmos"
)

// Default ports of a cosmos-evm node, used to derive endpoint URLs from
// CosmosConfig.Host.
const (
	DefaultCosmosEVMRPCPort = 8545
	DefaultCosmosRPCPort    = 26657
	DefaultCosmosLCDPort    = 1317
)

// DefaultTronDialTimeoutSeconds is the default HTTP client timeout for the Tron
// wallet API when tron.dial_timeout_seconds is unset, zero or negative.
const DefaultTronDialTimeoutSeconds = 10

// DefaultCosmosRequestTimeoutSeconds is the default timeout of each CometBFT
// and Cosmos REST request. Without one, an endpoint that accepts a connection
// and never answers would hold a block worker indefinitely.
const DefaultCosmosRequestTimeoutSeconds = 30

// DefraDBP2PConfig represents P2P configuration for DefraDB.
type DefraDBP2PConfig struct {
	BootstrapPeers      []string `yaml:"bootstrap_peers"`
	ListenAddr          string   `yaml:"listen_addr"`
	Enabled             bool     `yaml:"enabled"`
	AcceptIncoming      bool     `yaml:"accept_incoming"`
	MaxRetries          int      `yaml:"max_retries"`
	RetryBaseDelayMs    int      `yaml:"retry_base_delay_ms"`
	ReconnectIntervalMs int      `yaml:"reconnect_interval_ms"`
	EnableAutoReconnect bool     `yaml:"enable_auto_reconnect"`
	// ResourceMemoryMiB is the memory budget the libp2p resource manager may allot across all
	// peers and streams. Zero leaves libp2p's autoscaled defaults in place, which size themselves
	// from the memory the process can see - the host machine's, not the container's cgroup limit -
	// and produce arbitrary per-peer stream ceilings. Keep this below GOMEMLIMIT.
	ResourceMemoryMiB int `yaml:"resource_memory_mib"`
	// ResourceFileDescriptors is the file descriptor budget for the resource manager. Only read
	// when ResourceMemoryMiB is set.
	ResourceFileDescriptors int `yaml:"resource_file_descriptors"`
	// MaxStreamsPerPeer caps the concurrent streams a single peer may open in each direction.
	// Too low and peers get their streams reset with network.StreamResourceLimitExceeded (4098);
	// CAR exchange, bitswap and pubsub all share these connections.
	MaxStreamsPerPeer int `yaml:"max_streams_per_peer"`
	// AllowlistCIDRs are IPv4/IPv6 CIDRs (e.g. "10.244.0.0/16") whose connections bypass the
	// resource manager's limits, including the per-IP connection cap. Use it for trusted hosts
	// that reach this node through one shared source address, such as in-cluster pods behind SNAT.
	AllowlistCIDRs []string `yaml:"allowlist_cidrs"`
	// MaxConnsPerIP caps concurrent connections from one IPv4 address (or IPv6 /56). Zero keeps
	// libp2p's default of 8.
	MaxConnsPerIP int `yaml:"max_conns_per_ip"`
}

// DefraDBStoreConfig represents store configuration for DefraDB.
type DefraDBStoreConfig struct {
	Path string `yaml:"path"`
	// Badger memory configuration
	BlockCacheMB int64 `yaml:"block_cache_mb"`
	MemTableMB   int64 `yaml:"memtable_mb"`
	IndexCacheMB int64 `yaml:"index_cache_mb"`
	// Badger compaction configuration
	NumCompactors           int `yaml:"num_compactors"`
	NumLevelZeroTables      int `yaml:"num_level_zero_tables"`
	NumLevelZeroTablesStall int `yaml:"num_level_zero_tables_stall"`
	// Badger value log configuration
	ValueLogFileSizeMB int64 `yaml:"value_log_file_size_mb"` // Size of each vlog file (default 64MB).
}

// DefraDBConfig represents DefraDB configuration.
type DefraDBConfig struct {
	URL           string             `yaml:"url"`
	KeyringSecret string             `yaml:"keyring_secret"`
	Embedded      bool               `yaml:"embedded"`
	P2P           DefraDBP2PConfig   `yaml:"p2p"`
	Store         DefraDBStoreConfig `yaml:"store"`
}

// Host returns the DefraDB host URL for backward compatibility.
func (d *DefraDBConfig) Host() string {
	return d.URL
}

// ChainConfig represents the chain being indexed.
type ChainConfig struct {
	Name                    string  `yaml:"name"`                       // e.g. "Ethereum", "Arbitrum", "Optimism", "Avalanche"
	Network                 string  `yaml:"network"`                    // e.g. "Mainnet", "Testnet"
	ChainID                 uint64  `yaml:"chain_id"`                   // EVM chain ID the RPC must report from eth_chainId, e.g. 1 for Ethereum mainnet (env: CHAIN_ID)
	Hub                     string  `yaml:"hub"`                        // ShinzoHub hostname only: no scheme, no port (e.g. "testnet.shinzo.network")
	Adapter                 string  `yaml:"adapter"`                    // chain adapter: "evm" (default), "tron", "bitcoin", "solana" or "cosmos" (env: CHAIN_ADAPTER)
	Mode                    string  `yaml:"mode"`                       // the chain mode; empty means ChainModeFull (env: CHAIN_MODE)
	Tokens                  []Token `yaml:"tokens"`                     // tokens mode: the tokens to track (env: CHAIN_TOKENS, address:supply_slot pairs, comma-separated; the slot is empty on tron and solana)
	StateCaptureInterval    int64   `yaml:"state_capture_interval"`     // tokens mode: blocks between total-supply captures, at least 1; unset on solana (env: CHAIN_STATE_CAPTURE_INTERVAL)
	FinalizedPollIntervalMs int64   `yaml:"finalized_poll_interval_ms"` // tokens mode: milliseconds between finalized-height polls once dispatch has reached that height; 0 means 1 s (env: CHAIN_FINALIZED_POLL_INTERVAL_MS)
}

// Token is one chain.tokens entry. Addresses are 20 bytes of hex, either case, with or without 0x; a
// Tron address is without its 41 prefix, and a Solana address is the token's mint in base58.
type Token struct {
	Address    string   `yaml:"address"`     // the contract's address
	SupplySlot string   `yaml:"supply_slot"` // evm: the storage slot of the token's total supply, 0x-prefixed hex
	Wallets    []string `yaml:"wallets"`     // tron: the addresses whose balances are read with the total supply
}

// GethConfig represents Geth node configuration.
type GethConfig struct {
	NodeURL    string `yaml:"node_url"`
	WsURL      string `yaml:"ws_url"`
	APIKey     string `yaml:"api_key"`
	APIKeyType string `yaml:"api_key_type"`
	// DialTimeoutSeconds bounds the startup RPC/WS dial phase when positive.
	// 0 or negative = unbounded dial; the caller's context governs.
	DialTimeoutSeconds int `yaml:"dial_timeout_seconds"`
}

// TronConfig represents Tron wallet API (java-tron FullNode/SolidityNode) configuration.
type TronConfig struct {
	NodeURL     string `yaml:"node_url"`     // FullNode HTTP base URL, e.g. "https://api.trongrid.io" (env: TRON_RPC_URL)
	SolidityURL string `yaml:"solidity_url"` // SolidityNode base URL; empty = same host as node_url, TronGrid serves /walletsolidity/* there (env: TRON_SOLIDITY_RPC_URL)
	GRPCURL     string `yaml:"grpc_url"`     // tokens mode: SolidityNode gRPC endpoint, https://host:port, or http:// for one without TLS (env: TRON_GRPC_URL)
	GRPCAPIKey  string `yaml:"grpc_api_key"` // Sent on every gRPC call when set, under the same header name as api_key (env: TRON_GRPC_API_KEY)
	APIKey      string `yaml:"api_key"`      // Sent on every HTTP request when set; header name from api_key_type, default TRON-PRO-API-KEY (env: TRON_API_KEY)
	// APIKeyType overrides the header name the API keys ride in. Empty keeps
	// the TronGrid standard TRON-PRO-API-KEY; custom gateways use their own
	// header name (env: TRON_API_KEY_TYPE).
	APIKeyType string `yaml:"api_key_type"`
	// DialTimeoutSeconds bounds each HTTP and gRPC call when positive.
	// 0 or negative = DefaultTronDialTimeoutSeconds (env: TRON_DIAL_TIMEOUT_SECONDS).
	DialTimeoutSeconds int `yaml:"dial_timeout_seconds"`
}

// CosmosConfig holds the native Cosmos endpoints used by the cosmos-evm
// chain adapter. The EVM endpoint stays in the geth section.
type CosmosConfig struct {
	// Host is a single node hostname (no scheme, no port). When set, every
	// empty endpoint below and geth.node_url are derived from it on the
	// default ports (EVM 8545, CometBFT 26657, REST 1317); explicit URLs win.
	Host   string `yaml:"host"`    // e.g. "testnet.shinzo.network" (env: COSMOS_HOST)
	RPCURL string `yaml:"rpc_url"` // CometBFT RPC base URL, e.g. "http://host:26657" (env: COSMOS_RPC_URL)
	LCDURL string `yaml:"lcd_url"` // Cosmos REST (LCD) base URL, e.g. "http://host:1317" (env: COSMOS_LCD_URL)
	// ChainID is the Cosmos chain ID both endpoints must serve: CometBFT's
	// node_info.network and the REST blocks' chain_id. It is not derived from
	// chain.chain_id: Kava's is "kava_2222-10" for EVM chain 2222.
	ChainID string `yaml:"chain_id"` // e.g. "91273001" (env: COSMOS_CHAIN_ID)
	// RequestTimeoutSeconds bounds each CometBFT/REST request when positive.
	// 0 or negative = DefaultCosmosRequestTimeoutSeconds.
	RequestTimeoutSeconds int `yaml:"request_timeout_seconds"` // (env: COSMOS_REQUEST_TIMEOUT_SECONDS)
}

// IndexerConfig represents indexer configuration.
type IndexerConfig struct {
	StartHeight        int    `yaml:"start_height"`
	ConcurrentBlocks   int    `yaml:"concurrent_blocks"`
	ReceiptWorkers     int    `yaml:"receipt_workers"`
	MaxDocsPerTxn      int    `yaml:"max_docs_per_txn"`
	MaxTxDocsPerBatch  int    `yaml:"max_tx_docs_per_batch"`
	MaxLogDocsPerBatch int    `yaml:"max_log_docs_per_batch"`
	MaxALEDocsPerBatch int    `yaml:"max_ale_docs_per_batch"`
	BlocksPerMinute    int    `yaml:"blocks_per_minute"`
	HealthServerPort   int    `yaml:"health_server_port"`
	OpenBrowserOnStart bool   `yaml:"open_browser_on_start"`
	StartBuffer        int    `yaml:"start_buffer"`
	SchemaAuthMode     string `yaml:"schema_auth_mode"`
	// SchemaAPIKeys are the accepted bearer tokens for the /api/v1/schema/* endpoints.
	//
	// ⚠ IMPORTANT: This field uses yaml:"-", which means YAML configuration is SILENTLY IGNORED.
	// Keys MUST be provided via the SCHEMA_API_KEYS environment variable as a comma-separated list.
	// Setting this field in config.yaml will NOT work — the server will start with zero keys,
	// causing ALL schema requests to return 503 Service Unavailable (fail-closed auth).
	SchemaAPIKeys []string `yaml:"-"`
}

// LoggerConfig represents logger configuration.
type LoggerConfig struct {
	Development bool `yaml:"development"`
}

// PrunerConfig represents pruner configuration for removing old documents.
type PrunerConfig struct {
	Enabled         bool  `yaml:"enabled"`
	MaxBlocks       int64 `yaml:"max_blocks"`      // Number of blocks to retain
	DocsPerBlock    int   `yaml:"docs_per_block"`  // Average docs per block (~1057 on Ethereum mainnet)
	PruneThreshold  int64 `yaml:"prune_threshold"` // Deprecated: kept for backward compatibility, unused by pruner
	IntervalSeconds int   `yaml:"interval_seconds"`
	PruneHistory    bool  `yaml:"prune_history"`
	// MaxBlocksPerCycle caps how many blocks one cycle may delete. A cycle's wall time scales with
	// what it deletes, so without a cap a large backlog produces a cycle long enough that the queue
	// cannot be checkpointed for hours. Zero leaves a queue cycle unbounded. Startup and filter
	// prunes clear their whole backlog in one cycle, in batches of this size (50 when zero).
	MaxBlocksPerCycle int64 `yaml:"max_blocks_per_cycle"`
}

// MaxDocs returns the effective maximum document count: max_blocks * docs_per_block.
func (c *PrunerConfig) MaxDocs() int64 {
	return c.MaxBlocks * int64(c.DocsPerBlock)
}

// SetDefaults fills in zero-value fields with sensible defaults.
func (c *PrunerConfig) SetDefaults() {
	if c.MaxBlocks <= 0 {
		c.MaxBlocks = 10000
	}
	if c.DocsPerBlock <= 0 {
		c.DocsPerBlock = 1000
	}
	if c.IntervalSeconds <= 0 {
		c.IntervalSeconds = 60
	}
}

// DefaultMaxSnapshots is the default number of snapshot files retained when max_snapshots is unset.
const DefaultMaxSnapshots = 100

// SnapshotConfig holds snapshot configuration.
type SnapshotConfig struct {
	Enabled         bool   `yaml:"enabled"`
	Dir             string `yaml:"dir"`
	BlocksPerFile   int64  `yaml:"blocks_per_file"`
	IntervalSeconds int    `yaml:"interval_seconds"`
	// MaxSnapshots is the number of newest snapshot files to retain; older files
	// (and their companion signature docs) are purged. 0 = DefaultMaxSnapshots,
	// -1 = unlimited (no purge).
	MaxSnapshots int `yaml:"max_snapshots"`
}

// SetDefaults applies default values for unset fields.
func (c *SnapshotConfig) SetDefaults() {
	if c.Dir == "" {
		c.Dir = "./snapshots"
	}
	if c.BlocksPerFile <= 0 {
		c.BlocksPerFile = 1000
	}
	if c.IntervalSeconds <= 0 {
		c.IntervalSeconds = 60
	}
	if c.MaxSnapshots == 0 {
		c.MaxSnapshots = DefaultMaxSnapshots
	}
}

// ConverterConfig represents chain converter configuration.
type ConverterConfig struct {
	// LowestBlockQueryLimit is the row-window size for the lowest-block
	// number query. Purge residue can leave rows with a missing or
	// unparseable number; a window > 1 lets the scan skip them.
	// Default 1 = legacy single-row query.
	LowestBlockQueryLimit int `yaml:"lowest_block_query_limit"`
}

// SetDefaults applies default values for unset fields.
func (c *ConverterConfig) SetDefaults() {
	if c.LowestBlockQueryLimit <= 0 {
		c.LowestBlockQueryLimit = DefaultLowestBlockQueryLimit
	}
}

// Config represents the main configuration structure.
type Config struct {
	Chain     ChainConfig     `yaml:"chain"`
	DefraDB   DefraDBConfig   `yaml:"defradb"`
	Geth      GethConfig      `yaml:"geth"`
	Tron      TronConfig      `yaml:"tron"`    // inert when chain.adapter is not set to "tron"
	Bitcoin   BitcoinConfig   `yaml:"bitcoin"` // inert when chain.adapter is not set to "bitcoin"
	Solana    SolanaConfig    `yaml:"solana"`  // inert when chain.adapter is not set to "solana"
	Cosmos    CosmosConfig    `yaml:"cosmos"`  // inert unless chain.adapter is "cosmos"
	Indexer   IndexerConfig   `yaml:"indexer"`
	Pruner    PrunerConfig    `yaml:"pruner"`
	Snapshot  SnapshotConfig  `yaml:"snapshot"`
	Converter ConverterConfig `yaml:"converter"`
	Logger    LoggerConfig    `yaml:"logger"`
}

// LoadConfig loads configuration from a YAML file and environment variables.
func LoadConfig(path string) (*Config, error) {
	// Load .env file if it exists.
	_ = godotenv.Load()

	// Load YAML config.
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	// Apply environment variable overrides.
	if err := applyEnvOverrides(&cfg); err != nil {
		return nil, err
	}

	// Apply default values.
	applyDefaults(&cfg)

	// Validate configuration.
	if err := validateConfig(&cfg); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	if err := validateChainConfig(&cfg); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	return &cfg, nil
}

// applyDefaults sets default values for optional configuration. Chain
// name/network are deliberately NOT defaulted: the collection prefix is
// built from both, so validateConfig rejects a config missing either one
// instead of inventing a prefix the operator never configured.
func applyDefaults(cfg *Config) {
	applyCosmosHostDefaults(cfg)
	// The adapter default comes first so the chain-name default below can
	// follow the adapter: a Tron or Bitcoin deployment that omits chain.name
	// must not end up with collection prefixes built from another adapter's
	// SDL. Only these two adapters name their chain; EVM and Solana
	// deployments must set chain.name themselves, and validateChainConfig
	// rejects an unnamed one. The literals stay local to config: the depguard
	// boundary forbids importing pkg/chains here, and "Ethereum" was
	// hardcoded the same way.
	if cfg.Chain.Adapter == "" {
		cfg.Chain.Adapter = DefaultChainAdapter
	}
	if cfg.Chain.Name == "" && cfg.Chain.Adapter == TronChainAdapter {
		cfg.Chain.Name = "Tron"
	}
	if cfg.Chain.Name == "" && cfg.Chain.Adapter == BitcoinAdapter {
		cfg.Chain.Name = "Bitcoin"
	}
	if cfg.Indexer.ConcurrentBlocks <= 0 {
		cfg.Indexer.ConcurrentBlocks = 8
	}
	if cfg.Indexer.ReceiptWorkers <= 0 {
		cfg.Indexer.ReceiptWorkers = 16
	}
	if cfg.Indexer.MaxDocsPerTxn <= 0 {
		cfg.Indexer.MaxDocsPerTxn = 1000
	}
	// Per-collection batch sizes default to 0, meaning "use MaxDocsPerTxn".
	if cfg.Indexer.HealthServerPort == 0 {
		cfg.Indexer.HealthServerPort = 8080
	}
	if cfg.Indexer.StartBuffer <= 0 {
		cfg.Indexer.StartBuffer = 100
	}
	if cfg.Indexer.SchemaAuthMode == "" {
		cfg.Indexer.SchemaAuthMode = constants.SchemaAuthModeToken
	}

	// Solana defaults (inert when chain.adapter is evm).
	applySolanaDefaults(cfg)

	// Tron defaults. Applied unconditionally; inert when chain.adapter is evm.
	if cfg.Tron.DialTimeoutSeconds <= 0 {
		cfg.Tron.DialTimeoutSeconds = DefaultTronDialTimeoutSeconds
	}

	// Cosmos defaults. Applied unconditionally; inert unless chain.adapter is cosmos.
	if cfg.Cosmos.RequestTimeoutSeconds <= 0 {
		cfg.Cosmos.RequestTimeoutSeconds = DefaultCosmosRequestTimeoutSeconds
	}

	// Pruner defaults.
	cfg.Pruner.SetDefaults()

	// Snapshot defaults.
	cfg.Snapshot.SetDefaults()

	// Converter defaults.
	cfg.Converter.SetDefaults()

	// Bitcoin defaults.
	if cfg.Bitcoin.ConfirmationDepth <= 0 {
		cfg.Bitcoin.ConfirmationDepth = DefaultBitcoinConfirmationDepth
	}
	if cfg.Bitcoin.DialTimeoutSeconds <= 0 {
		cfg.Bitcoin.DialTimeoutSeconds = DefaultBitcoinDialTimeoutSeconds
	}
}

// applyCosmosHostDefaults fills empty cosmos-evm endpoint URLs from
// cosmos.host. Explicit URLs (YAML or env) are never replaced.
func applyCosmosHostDefaults(cfg *Config) {
	host := strings.TrimSpace(cfg.Cosmos.Host)
	if host == "" {
		return
	}
	if strings.TrimSpace(cfg.Geth.NodeURL) == "" {
		cfg.Geth.NodeURL = fmt.Sprintf("http://%s:%d", host, DefaultCosmosEVMRPCPort)
	}
	if strings.TrimSpace(cfg.Cosmos.RPCURL) == "" {
		cfg.Cosmos.RPCURL = fmt.Sprintf("http://%s:%d", host, DefaultCosmosRPCPort)
	}
	if strings.TrimSpace(cfg.Cosmos.LCDURL) == "" {
		cfg.Cosmos.LCDURL = fmt.Sprintf("http://%s:%d", host, DefaultCosmosLCDPort)
	}
}

// validateCosmosConfig enforces the cosmos-evm adapter's endpoint rules,
// after cosmos.host derivation: both native endpoints and an EVM endpoint
// are required.
func validateCosmosConfig(cfg *Config) error {
	if strings.TrimSpace(cfg.Cosmos.RPCURL) == "" || strings.TrimSpace(cfg.Cosmos.LCDURL) == "" {
		return fmt.Errorf("chain adapter %q requires cosmos.host, or cosmos.rpc_url and cosmos.lcd_url (env: COSMOS_HOST, COSMOS_RPC_URL, COSMOS_LCD_URL)", CosmosChainAdapter)
	}
	if strings.TrimSpace(cfg.Geth.NodeURL) == "" && strings.TrimSpace(cfg.Geth.WsURL) == "" {
		return fmt.Errorf("chain adapter %q requires cosmos.host, or a geth node_url/ws_url (env: GETH_RPC_URL, GETH_WS_URL)", CosmosChainAdapter)
	}
	if strings.TrimSpace(cfg.Cosmos.ChainID) == "" {
		return fmt.Errorf("chain adapter %q requires cosmos.chain_id (env: COSMOS_CHAIN_ID)", CosmosChainAdapter)
	}
	return nil
}

// validateConfig validates the configuration.
func validateConfig(cfg *Config) error {
	if !slices.Contains(SupportedChainAdapters, cfg.Chain.Adapter) {
		return fmt.Errorf("chain adapter %q not yet implemented: supported adapters are %s",
			cfg.Chain.Adapter, strings.Join(SupportedChainAdapters, ", "))
	}
	if err := validateAdapterConfig(cfg); err != nil {
		return err
	}

	// Validate the chain-name format as soon as both parts are known, before
	// unrelated settings, so a typo like "Arbitrum One" surfaces on its own.
	// Presence is enforced later by validateChainConfig: adapters may leave
	// the name empty here (tron defaults it, EVM chains must name themselves).
	if cfg.Chain.Name != "" && cfg.Chain.Network != "" {
		if err := ValidateChainNames(cfg.Chain.Name, cfg.Chain.Network); err != nil {
			return err
		}
	}
	if err := validateChainMode(cfg.Chain); err != nil {
		return err
	}
	if cfg.Chain.Mode == ChainModeTokens && cfg.Snapshot.Enabled {
		return ErrSnapshotsInTokensMode
	}
	if cfg.Chain.Mode == ChainModeTokens && cfg.DefraDB.P2P.AcceptIncoming {
		return ErrAcceptIncomingInTokensMode
	}

	if cfg.Indexer.StartHeight < 0 {
		return fmt.Errorf("start_height must be >= 0")
	}

	if err := validateP2PConnLimits(cfg.DefraDB.P2P); err != nil {
		return err
	}

	switch cfg.Indexer.SchemaAuthMode {
	case constants.SchemaAuthModeNone, constants.SchemaAuthModeToken, constants.SchemaAuthModeMTLS:
	default:
		return fmt.Errorf("invalid SCHEMA_AUTH_MODE %q: must be one of none, token, mtls", cfg.Indexer.SchemaAuthMode)
	}

	// When using an external DefraDB instance (embedded=false), a URL is required.
	// Embedded DefraDB can run on a random port when URL is empty.
	if !cfg.DefraDB.Embedded && strings.TrimSpace(cfg.DefraDB.URL) == "" {
		return fmt.Errorf("external DefraDB requires a non-empty url")
	}

	if cfg.Snapshot.MaxSnapshots < -1 {
		return fmt.Errorf("max_snapshots must be >= -1 (0 = default %d, -1 = unlimited)", DefaultMaxSnapshots)
	}

	// Snapshot coverage must span the pruner retention window so blocks purged
	// from DefraDB remain recoverable from on-disk snapshots. Skipped when the
	// pruner is disabled (no retention window to cover), the snapshotter is
	// disabled (no snapshots to cover it), or max_snapshots is unlimited (-1).
	if cfg.Snapshot.Enabled && cfg.Pruner.Enabled && cfg.Snapshot.MaxSnapshots > 0 {
		coverage := int64(cfg.Snapshot.MaxSnapshots) * cfg.Snapshot.BlocksPerFile
		if coverage < cfg.Pruner.MaxBlocks {
			return fmt.Errorf(
				"snapshot coverage (max_snapshots=%d * blocks_per_file=%d = %d) must be >= pruner max_blocks=%d: increase max_snapshots or blocks_per_file, lower max_blocks, or set max_snapshots: -1",
				cfg.Snapshot.MaxSnapshots, cfg.Snapshot.BlocksPerFile, coverage, cfg.Pruner.MaxBlocks,
			)
		}
	}

	return nil
}

// validateAdapterConfig enforces the settings the chosen adapter needs.
func validateAdapterConfig(cfg *Config) error {
	switch cfg.Chain.Adapter {
	case TronChainAdapter:
		if strings.TrimSpace(cfg.Tron.NodeURL) == "" {
			return fmt.Errorf("tron adapter requires a non-empty tron.node_url (env: TRON_RPC_URL)")
		}
		if cfg.Chain.Mode == ChainModeTokens && strings.TrimSpace(cfg.Tron.GRPCURL) == "" {
			return fmt.Errorf("tron adapter requires a non-empty tron.grpc_url in tokens mode (env: TRON_GRPC_URL)")
		}
	case BitcoinAdapter:
		return validateBitcoinConfig(&cfg.Bitcoin)
	case SolanaAdapter:
		return validateSolanaConfig(cfg)
	case CosmosChainAdapter:
		return validateCosmosConfig(cfg)
	}
	return nil
}

// validateChainConfig validates the chain identity: it must name the chain and
// network it indexes, and an EVM chain must carry its chain ID. The name format
// is checked in validateConfig as soon as both parts are present. Called by
// LoadConfig after defaults, so the tron adapter's default name applies first;
// validateConfig stays chain-agnostic so it can be exercised against a
// partially filled Config.
func validateChainConfig(cfg *Config) error {
	if cfg.Chain.Name == "" || cfg.Chain.Network == "" {
		return ErrChainUnset
	}
	// chain_id is the EVM chain ID. cosmos-evm chains have one too (their EVM
	// module's eth_chainId); other chain families identify their chain differently.
	if (cfg.Chain.Adapter == DefaultChainAdapter || cfg.Chain.Adapter == CosmosChainAdapter) && cfg.Chain.ChainID == 0 {
		return ErrChainIDUnset
	}
	return nil
}

// chainNamePattern is an upper-case letter followed by letters or digits, which keeps collection
// names such as Ethereum__Mainnet__Block valid GraphQL with "__" as an unambiguous separator. The
// upper-case first letter refuses a typo like mainnet that would create a second set of collections.
var chainNamePattern = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)

// ValidateChainNames returns ErrInvalidChainName unless the chain name and network can be
// joined into collection names.
func ValidateChainNames(name, network string) error {
	if !chainNamePattern.MatchString(name) || !chainNamePattern.MatchString(network) {
		return fmt.Errorf("%w: got %q and %q", ErrInvalidChainName, name, network)
	}
	return nil
}

// validateChainMode checks chain.mode and the keys only tokens mode reads. Full mode sets none of
// them, since they would have no effect there.
func validateChainMode(c ChainConfig) error {
	switch c.Mode {
	case "", ChainModeFull:
		if len(c.Tokens) > 0 {
			return fmt.Errorf("chain.tokens: %w", ErrTokenKeyInFullMode)
		}
		if c.StateCaptureInterval != 0 {
			return fmt.Errorf("chain.state_capture_interval: %w", ErrTokenKeyInFullMode)
		}
		if c.FinalizedPollIntervalMs != 0 {
			return fmt.Errorf("chain.finalized_poll_interval_ms: %w", ErrTokenKeyInFullMode)
		}
	case ChainModeTokens:
		if !SupportsTokensMode(c.Adapter) {
			return fmt.Errorf("%w: the %q adapter has no tokens mode", ErrInvalidChainMode, c.Adapter)
		}
		if len(c.Tokens) == 0 {
			return ErrNoTokens
		}
		tokenAddress := ContractAddress
		if c.Adapter == SolanaAdapter {
			tokenAddress = mintAddress
		}
		seen := make(map[string]bool, len(c.Tokens))
		for _, t := range c.Tokens {
			addr, err := tokenAddress(t.Address)
			if err != nil {
				return err
			}
			if seen[addr] {
				return fmt.Errorf("%w: %q", ErrDuplicateToken, t.Address)
			}
			seen[addr] = true
			if err := validateToken(c.Adapter, t); err != nil {
				return fmt.Errorf("token %s: %w", t.Address, err)
			}
		}
		// A Solana statement carries no state, so there is nothing to capture.
		switch {
		case c.Adapter == SolanaAdapter && c.StateCaptureInterval != 0:
			return fmt.Errorf("chain.state_capture_interval: %w", ErrTokenKeyNotRead)
		case c.Adapter != SolanaAdapter && c.StateCaptureInterval < 1:
			return fmt.Errorf("%w: got %d", ErrInvalidStateCaptureInterval, c.StateCaptureInterval)
		}
		if c.FinalizedPollIntervalMs < 0 {
			return fmt.Errorf("%w: got %d", ErrInvalidFinalizedPollInterval, c.FinalizedPollIntervalMs)
		}
	default:
		return fmt.Errorf("%w: got %q", ErrInvalidChainMode, c.Mode)
	}
	return nil
}

// SupportsTokensMode reports whether adapter can run in tokens mode.
func SupportsTokensMode(adapter string) bool {
	return adapter == DefaultChainAdapter || adapter == TronChainAdapter || adapter == SolanaAdapter
}

// validateToken checks the keys adapter reads a token's supply with: the proven storage slot on evm,
// and on tron, which proves no storage, the wallets read along with the supply. Solana reads neither.
func validateToken(adapter string, t Token) error {
	if adapter == SolanaAdapter {
		if t.SupplySlot != "" {
			return fmt.Errorf("supply_slot: %w", ErrTokenKeyNotRead)
		}
		if len(t.Wallets) > 0 {
			return fmt.Errorf("wallets: %w", ErrTokenKeyNotRead)
		}
		return nil
	}
	if adapter == TronChainAdapter {
		if t.SupplySlot != "" {
			return fmt.Errorf("supply_slot: %w", ErrTokenKeyNotRead)
		}
		return validateWallets(t.Wallets)
	}
	if len(t.Wallets) > 0 {
		return fmt.Errorf("wallets: %w", ErrTokenKeyNotRead)
	}
	if _, err := codecevm.ParseStorageKey(t.SupplySlot); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidSupplySlot, err)
	}
	return nil
}

func validateWallets(wallets []string) error {
	seen := make(map[string]bool, len(wallets))
	for _, w := range wallets {
		wallet, err := ContractAddress(w)
		if err != nil {
			return err
		}
		if seen[wallet] {
			return fmt.Errorf("%w: %q", ErrDuplicateWallet, w)
		}
		seen[wallet] = true
	}
	return nil
}

// ContractAddress returns a contract address as 40 lower-case hex digits without 0x, the form tokens
// mode names a token by in its documents and statements. It accepts either letter case, with or
// without 0x, and returns ErrInvalidContractAddress for anything that is not 20 bytes of hex.
func ContractAddress(raw string) (string, error) {
	addr := strings.TrimPrefix(strings.ToLower(raw), "0x")
	if len(addr) != 40 || strings.Trim(addr, "0123456789abcdef") != "" {
		return "", fmt.Errorf("%w: got %q", ErrInvalidContractAddress, raw)
	}
	return addr, nil
}

// mintAddress returns raw, a Solana mint address, unchanged, and ErrInvalidMintAddress when raw is not 32 bytes in
// base58. Base58 writes each 32-byte address one way only, so unlike ContractAddress there is nothing to normalize.
func mintAddress(raw string) (string, error) {
	if mint, err := base58.Decode(raw); err != nil || len(mint) != 32 {
		return "", fmt.Errorf("%w: got %q", ErrInvalidMintAddress, raw)
	}
	return raw, nil
}

// applyEnvOverrides applies environment variable overrides to the config.
func applyEnvOverrides(cfg *Config) error {
	if err := applyDefraEnvOverrides(cfg); err != nil {
		return err
	}
	if err := applyChainEnvOverrides(cfg); err != nil {
		return err
	}
	applyIndexerEnvOverrides(cfg)
	applySchemaEnvOverrides(cfg)
	applyPrunerEnvOverrides(cfg)
	applySnapshotEnvOverrides(cfg)
	applyConverterEnvOverrides(cfg)

	if loggerDebug := os.Getenv("LOGGER_DEBUG"); loggerDebug != "" {
		if debug, err := strconv.ParseBool(loggerDebug); err == nil {
			cfg.Logger.Development = debug
		}
	}

	return nil
}

// applyDefraEnvOverrides applies DefraDB-related environment variable overrides.
func applyDefraEnvOverrides(cfg *Config) error {
	if defraURL := os.Getenv("DEFRADB_URL"); defraURL != "" {
		cfg.DefraDB.URL = defraURL
	} else if host := os.Getenv("DEFRADB_HOST"); host != "" {
		if port := os.Getenv("DEFRADB_PORT"); port != "" {
			cfg.DefraDB.URL = fmt.Sprintf("http://%s:%s", host, port)
		} else {
			cfg.DefraDB.URL = fmt.Sprintf("http://%s:9181", host)
		}
	}

	if keyringSecret := os.Getenv("DEFRADB_KEYRING_SECRET"); keyringSecret != "" {
		cfg.DefraDB.KeyringSecret = keyringSecret
	}
	if p2pEnabled := os.Getenv("DEFRADB_P2P_ENABLED"); p2pEnabled != "" {
		if parsed, err := strconv.ParseBool(p2pEnabled); err == nil {
			cfg.DefraDB.P2P.Enabled = parsed
		}
	}
	if listenAddr := os.Getenv("DEFRADB_P2P_LISTEN_ADDR"); listenAddr != "" {
		cfg.DefraDB.P2P.ListenAddr = listenAddr
	}
	if acceptIncoming := os.Getenv("DEFRADB_P2P_ACCEPT_INCOMING"); acceptIncoming != "" {
		if parsed, err := strconv.ParseBool(acceptIncoming); err == nil {
			cfg.DefraDB.P2P.AcceptIncoming = parsed
		}
	}
	if err := applyP2PLimitEnvOverrides(&cfg.DefraDB.P2P); err != nil {
		return err
	}
	if storePath := os.Getenv("DEFRADB_STORE_PATH"); storePath != "" {
		cfg.DefraDB.Store.Path = storePath
	}
	if blockCacheMB := os.Getenv("DEFRADB_BLOCK_CACHE_MB"); blockCacheMB != "" {
		if n, err := strconv.ParseInt(blockCacheMB, 10, 64); err == nil {
			cfg.DefraDB.Store.BlockCacheMB = n
		}
	}
	if memtableMB := os.Getenv("DEFRADB_MEMTABLE_MB"); memtableMB != "" {
		if n, err := strconv.ParseInt(memtableMB, 10, 64); err == nil {
			cfg.DefraDB.Store.MemTableMB = n
		}
	}
	if indexCacheMB := os.Getenv("DEFRADB_INDEX_CACHE_MB"); indexCacheMB != "" {
		if n, err := strconv.ParseInt(indexCacheMB, 10, 64); err == nil {
			cfg.DefraDB.Store.IndexCacheMB = n
		}
	}
	if numCompactors := os.Getenv("DEFRADB_NUM_COMPACTORS"); numCompactors != "" {
		if n, err := strconv.Atoi(numCompactors); err == nil {
			cfg.DefraDB.Store.NumCompactors = n
		}
	}
	if numL0Tables := os.Getenv("DEFRADB_NUM_LEVEL_ZERO_TABLES"); numL0Tables != "" {
		if n, err := strconv.Atoi(numL0Tables); err == nil {
			cfg.DefraDB.Store.NumLevelZeroTables = n
		}
	}
	if numL0TablesStall := os.Getenv("DEFRADB_NUM_LEVEL_ZERO_TABLES_STALL"); numL0TablesStall != "" {
		if n, err := strconv.Atoi(numL0TablesStall); err == nil {
			cfg.DefraDB.Store.NumLevelZeroTablesStall = n
		}
	}

	return nil
}

// envPositiveInt reads name as a positive integer, reporting whether it was set at all.
// It returns an error rather than silently ignoring a bad value: a mistyped resource limit
// would otherwise be replaced by a default an order of magnitude from what was intended,
// and the node would run with limits nobody chose.
func envPositiveInt(name string) (int, bool, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return 0, false, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false, fmt.Errorf("invalid %s value %q: %w", name, raw, err)
	}
	if n <= 0 {
		return 0, false, fmt.Errorf("invalid %s value %q: must be positive", name, raw)
	}
	return n, true, nil
}

// applyChainEnvOverrides applies chain and adapter-specific environment variable overrides.
func applyChainEnvOverrides(cfg *Config) error {
	if chainName := os.Getenv("CHAIN_NAME"); chainName != "" {
		cfg.Chain.Name = chainName
	}
	if chainNetwork := os.Getenv("CHAIN_NETWORK"); chainNetwork != "" {
		cfg.Chain.Network = chainNetwork
	}
	if raw := os.Getenv("CHAIN_ID"); raw != "" {
		id, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid CHAIN_ID value %q: %w", raw, err)
		}
		cfg.Chain.ChainID = id
	}
	if shinzoHubHost := os.Getenv("SHINZOHUB_REST_BASE"); shinzoHubHost != "" {
		cfg.Chain.Hub = shinzoHubHost
	}
	if chainAdapter := os.Getenv("CHAIN_ADAPTER"); chainAdapter != "" {
		cfg.Chain.Adapter = chainAdapter
	}
	if err := applyGethEnvOverrides(cfg); err != nil {
		return err
	}
	applyTronEnvOverrides(cfg)
	err := applyBitcoinEnvOverrides(cfg)
	if err != nil {
		return err
	}
	applySolanaEnvOverrides(cfg)
	return nil
}

// applyGethEnvOverrides applies Geth environment variable overrides.
func applyGethEnvOverrides(cfg *Config) error {
	if err := applyTokensEnvOverrides(cfg); err != nil {
		return err
	}
	if gethRPCURL := os.Getenv("GETH_RPC_URL"); gethRPCURL != "" {
		cfg.Geth.NodeURL = gethRPCURL
	}
	if gethWsURL := os.Getenv("GETH_WS_URL"); gethWsURL != "" {
		cfg.Geth.WsURL = gethWsURL
	}
	if gethAPIKey := os.Getenv("GETH_API_KEY"); gethAPIKey != "" {
		cfg.Geth.APIKey = gethAPIKey
	}
	if gethAPIKeyType := os.Getenv("GETH_API_KEY_TYPE"); gethAPIKeyType != "" {
		cfg.Geth.APIKeyType = gethAPIKeyType
	}
	if gethDialTimeout := os.Getenv("GETH_DIAL_TIMEOUT_SECONDS"); gethDialTimeout != "" {
		if n, err := strconv.Atoi(gethDialTimeout); err == nil {
			cfg.Geth.DialTimeoutSeconds = n
		}
	}
	applyCosmosEnvOverrides(cfg)
	return nil
}

// applyCosmosEnvOverrides applies cosmos-evm native endpoint overrides.
func applyCosmosEnvOverrides(cfg *Config) {
	if host := os.Getenv("COSMOS_HOST"); host != "" {
		cfg.Cosmos.Host = host
	}
	if rpcURL := os.Getenv("COSMOS_RPC_URL"); rpcURL != "" {
		cfg.Cosmos.RPCURL = rpcURL
	}
	if lcdURL := os.Getenv("COSMOS_LCD_URL"); lcdURL != "" {
		cfg.Cosmos.LCDURL = lcdURL
	}
	if chainID := os.Getenv("COSMOS_CHAIN_ID"); chainID != "" {
		cfg.Cosmos.ChainID = chainID
	}
	if raw := os.Getenv("COSMOS_REQUEST_TIMEOUT_SECONDS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			cfg.Cosmos.RequestTimeoutSeconds = n
		}
	}
}

// applyTronEnvOverrides applies Tron environment variable overrides.
func applyTronEnvOverrides(cfg *Config) {
	if tronRPCURL := os.Getenv("TRON_RPC_URL"); tronRPCURL != "" {
		cfg.Tron.NodeURL = tronRPCURL
	}
	if tronSolidityURL := os.Getenv("TRON_SOLIDITY_RPC_URL"); tronSolidityURL != "" {
		cfg.Tron.SolidityURL = tronSolidityURL
	}
	if tronGRPCURL := os.Getenv("TRON_GRPC_URL"); tronGRPCURL != "" {
		cfg.Tron.GRPCURL = tronGRPCURL
	}
	if tronGRPCAPIKey := os.Getenv("TRON_GRPC_API_KEY"); tronGRPCAPIKey != "" {
		cfg.Tron.GRPCAPIKey = tronGRPCAPIKey
	}
	if tronAPIKey := os.Getenv("TRON_API_KEY"); tronAPIKey != "" {
		cfg.Tron.APIKey = tronAPIKey
	}
	if tronAPIKeyType := os.Getenv("TRON_API_KEY_TYPE"); tronAPIKeyType != "" {
		cfg.Tron.APIKeyType = tronAPIKeyType
	}
	if tronDialTimeout := os.Getenv("TRON_DIAL_TIMEOUT_SECONDS"); tronDialTimeout != "" {
		if n, err := strconv.Atoi(tronDialTimeout); err == nil {
			cfg.Tron.DialTimeoutSeconds = n
		}
	}
}

// applyTokensEnvOverrides applies the environment variable overrides of chain.mode and the chain keys
// only tokens mode reads.
func applyTokensEnvOverrides(cfg *Config) error {
	if mode := os.Getenv("CHAIN_MODE"); mode != "" {
		cfg.Chain.Mode = mode
	}
	if raw := os.Getenv("CHAIN_TOKENS"); raw != "" {
		for _, t := range cfg.Chain.Tokens {
			if len(t.Wallets) > 0 {
				return fmt.Errorf("%w: token %q", ErrChainTokensEnvDropsWallets, t.Address)
			}
		}
		var tokens []Token
		for entry := range strings.SplitSeq(raw, ",") {
			address, slot, ok := strings.Cut(entry, ":")
			if !ok {
				return fmt.Errorf("%w: got %q", ErrInvalidChainTokensEnv, entry)
			}
			tokens = append(tokens, Token{Address: strings.TrimSpace(address), SupplySlot: strings.TrimSpace(slot)})
		}
		cfg.Chain.Tokens = tokens
	}
	if raw := os.Getenv("CHAIN_STATE_CAPTURE_INTERVAL"); raw != "" {
		interval, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid CHAIN_STATE_CAPTURE_INTERVAL value %q: %w", raw, err)
		}
		cfg.Chain.StateCaptureInterval = interval
	}
	if raw := os.Getenv("CHAIN_FINALIZED_POLL_INTERVAL_MS"); raw != "" {
		interval, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid CHAIN_FINALIZED_POLL_INTERVAL_MS value %q: %w", raw, err)
		}
		cfg.Chain.FinalizedPollIntervalMs = interval
	}
	return nil
}

// applyIndexerEnvOverrides applies indexer environment variable overrides.
func applyIndexerEnvOverrides(cfg *Config) {
	if startHeight := os.Getenv("INDEXER_START_HEIGHT"); startHeight != "" {
		if h, err := strconv.Atoi(startHeight); err == nil {
			cfg.Indexer.StartHeight = h
		}
	}
	if concurrentBlocks := os.Getenv("INDEXER_CONCURRENT_BLOCKS"); concurrentBlocks != "" {
		if n, err := strconv.Atoi(concurrentBlocks); err == nil {
			cfg.Indexer.ConcurrentBlocks = n
		}
	}
	if receiptWorkers := os.Getenv("INDEXER_RECEIPT_WORKERS"); receiptWorkers != "" {
		if n, err := strconv.Atoi(receiptWorkers); err == nil {
			cfg.Indexer.ReceiptWorkers = n
		}
	}
	if maxDocsPerTxn := os.Getenv("INDEXER_MAX_DOCS_PER_TXN"); maxDocsPerTxn != "" {
		if n, err := strconv.Atoi(maxDocsPerTxn); err == nil {
			cfg.Indexer.MaxDocsPerTxn = n
		}
	}
	if v := os.Getenv("INDEXER_MAX_TX_DOCS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Indexer.MaxTxDocsPerBatch = n
		}
	}
	if v := os.Getenv("INDEXER_MAX_LOG_DOCS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Indexer.MaxLogDocsPerBatch = n
		}
	}
	if v := os.Getenv("INDEXER_MAX_ALE_DOCS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Indexer.MaxALEDocsPerBatch = n
		}
	}
	if blocksPerMinute := os.Getenv("INDEXER_BLOCKS_PER_MINUTE"); blocksPerMinute != "" {
		if n, err := strconv.Atoi(blocksPerMinute); err == nil {
			cfg.Indexer.BlocksPerMinute = n
		}
	}
	if healthPort := os.Getenv("INDEXER_HEALTH_SERVER_PORT"); healthPort != "" {
		if n, err := strconv.Atoi(healthPort); err == nil {
			cfg.Indexer.HealthServerPort = n
		}
	}
	if startBuffer := os.Getenv("INDEXER_START_BUFFER"); startBuffer != "" {
		if n, err := strconv.Atoi(startBuffer); err == nil {
			cfg.Indexer.StartBuffer = n
		}
	}
}

func applySchemaEnvOverrides(cfg *Config) {
	if mode := os.Getenv("SCHEMA_AUTH_MODE"); mode != "" {
		cfg.Indexer.SchemaAuthMode = mode
	}
	if keys := os.Getenv("SCHEMA_API_KEYS"); keys != "" {
		raw := strings.Split(keys, ",")
		trimmed := make([]string, 0, len(raw))
		for _, k := range raw {
			k = strings.TrimSpace(k)
			if k != "" {
				trimmed = append(trimmed, k)
			}
		}
		cfg.Indexer.SchemaAPIKeys = trimmed
	}
}

// applyPrunerEnvOverrides applies pruner environment variable overrides.
func applyPrunerEnvOverrides(cfg *Config) {
	if prunerEnabled := os.Getenv("PRUNER_ENABLED"); prunerEnabled != "" {
		if enabled, err := strconv.ParseBool(prunerEnabled); err == nil {
			cfg.Pruner.Enabled = enabled
		}
	}
	if prunerMaxBlocks := os.Getenv("PRUNER_MAX_BLOCKS"); prunerMaxBlocks != "" {
		if n, err := strconv.ParseInt(prunerMaxBlocks, 10, 64); err == nil {
			cfg.Pruner.MaxBlocks = n
		}
	}
	if prunerThreshold := os.Getenv("PRUNER_PRUNE_THRESHOLD"); prunerThreshold != "" {
		if n, err := strconv.ParseInt(prunerThreshold, 10, 64); err == nil {
			cfg.Pruner.PruneThreshold = n
		}
	}
	if prunerInterval := os.Getenv("PRUNER_INTERVAL_SECONDS"); prunerInterval != "" {
		if n, err := strconv.Atoi(prunerInterval); err == nil {
			cfg.Pruner.IntervalSeconds = n
		}
	}
}

// applySnapshotEnvOverrides applies snapshot environment variable overrides.
func applySnapshotEnvOverrides(cfg *Config) {
	if snapshotEnabled := os.Getenv("SNAPSHOT_ENABLED"); snapshotEnabled != "" {
		if enabled, err := strconv.ParseBool(snapshotEnabled); err == nil {
			cfg.Snapshot.Enabled = enabled
		}
	}
	if snapshotDir := os.Getenv("SNAPSHOT_DIR"); snapshotDir != "" {
		cfg.Snapshot.Dir = snapshotDir
	}
	if blocksPerFile := os.Getenv("SNAPSHOT_BLOCKS_PER_FILE"); blocksPerFile != "" {
		if n, err := strconv.ParseInt(blocksPerFile, 10, 64); err == nil {
			cfg.Snapshot.BlocksPerFile = n
		}
	}
	if snapshotInterval := os.Getenv("SNAPSHOT_INTERVAL_SECONDS"); snapshotInterval != "" {
		if n, err := strconv.Atoi(snapshotInterval); err == nil {
			cfg.Snapshot.IntervalSeconds = n
		}
	}
	if snapshotMaxSnapshots := os.Getenv("SNAPSHOT_MAX_SNAPSHOTS"); snapshotMaxSnapshots != "" {
		if n, err := strconv.Atoi(snapshotMaxSnapshots); err == nil {
			cfg.Snapshot.MaxSnapshots = n
		}
	}
}

// applyConverterEnvOverrides applies converter environment variable overrides.
func applyConverterEnvOverrides(cfg *Config) {
	if v := os.Getenv("CONVERTER_LOWEST_BLOCK_QUERY_LIMIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Converter.LowestBlockQueryLimit = n
		}
	}
}

// validateP2PConnLimits rejects a malformed allowlist or per-IP cap at startup, so a typo is a
// config error rather than a node that silently keeps refusing the hosts it was meant to admit.
func validateP2PConnLimits(p2p DefraDBP2PConfig) error {
	if p2p.MaxConnsPerIP < 0 {
		return fmt.Errorf("invalid defradb.p2p.max_conns_per_ip %d: must be >= 0 (0 keeps libp2p's default of 8)", p2p.MaxConnsPerIP)
	}
	for _, cidr := range p2p.AllowlistCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return fmt.Errorf("invalid defradb.p2p.allowlist_cidrs entry %q: want a CIDR such as 10.244.0.0/16: %w", cidr, err)
		}
	}
	return nil
}

// splitCommaList splits a comma-separated env value, trimming spaces and dropping empty entries.
func splitCommaList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// applyP2PLimitEnvOverrides applies the libp2p resource-manager and connection-limit env overrides.
func applyP2PLimitEnvOverrides(p2p *DefraDBP2PConfig) error {
	if n, ok, err := envPositiveInt("DEFRADB_P2P_RESOURCE_MEMORY_MIB"); err != nil {
		return err
	} else if ok {
		p2p.ResourceMemoryMiB = n
	}
	if n, ok, err := envPositiveInt("DEFRADB_P2P_RESOURCE_FILE_DESCRIPTORS"); err != nil {
		return err
	} else if ok {
		p2p.ResourceFileDescriptors = n
	}
	if n, ok, err := envPositiveInt("DEFRADB_P2P_MAX_STREAMS_PER_PEER"); err != nil {
		return err
	} else if ok {
		p2p.MaxStreamsPerPeer = n
	}
	if n, ok, err := envPositiveInt("DEFRADB_P2P_MAX_CONNS_PER_IP"); err != nil {
		return err
	} else if ok {
		p2p.MaxConnsPerIP = n
	}
	if cidrs, ok := os.LookupEnv("DEFRADB_P2P_ALLOWLIST_CIDRS"); ok {
		p2p.AllowlistCIDRs = splitCommaList(cidrs)
	}
	return nil
}
