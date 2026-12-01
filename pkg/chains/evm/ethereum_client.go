package evm

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/utils"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
)

const (
	// ZeroAddress is the Ethereum zero address used as fallback for unsigned transactions.
	ZeroAddress = "0x0000000000000000000000000000000000000000"
)

var (
	// errWSDialAborted reports that a WebSocket dial ended because the
	// caller's context died mid-dial: construction was aborted by shutdown,
	// not by an unreachable endpoint. The underlying context sentinel
	// (context.Canceled / DeadlineExceeded / os.ErrDeadlineExceeded) stays
	// wrapped and remains errors.Is-detectable alongside this sentinel.
	errWSDialAborted = stderrors.New("WebSocket dial aborted")
	// errNoClientAvailable reports that no RPC transport is connected: both the
	// WebSocket and HTTP clients are unset, so the request cannot be served.
	errNoClientAvailable = stderrors.New("no client available")
)

// EthereumClient wraps both JSON-RPC and fallback HTTP client.
type EthereumClient struct {
	httpClient   *ethclient.Client
	wsClient     *ethclient.Client
	adapter      ClientAdapter
	nodeURL      string
	wsURL        string
	apiKey       string
	apiKeyHeader string
	rpcErrors    metric.Int64Counter
}

// NewEthereumClient creates a new JSON-RPC Ethereum client with HTTP and
// WebSocket support, using the default ClientAdapter (the Ethereum/BSC
// behaviour). See NewEthereumClientForChain for the full dial contract.
func NewEthereumClient(ctx context.Context, httpNodeURL, wsURL, apiKey, apiKeyHeader string, dialTimeout time.Duration) (*EthereumClient, error) {
	return NewEthereumClientForChain(ctx, httpNodeURL, wsURL, apiKey, apiKeyHeader, dialTimeout, "")
}

// NewEthereumClientForChain creates a new JSON-RPC Ethereum client whose
// chain-specific behaviour comes from the ClientAdapter resolved by
// adapterForChain(chainName); unknown or empty names fall back to the
// default adapter, which reproduces the Ethereum and BSC behaviour exactly.
//
// The provided context governs the dial phase and is NOT retained by the
// returned client (dial-only per go-ethereum's rpc.Dial contract); its
// cancellation or expiry before or while connecting fails the constructor,
// so a partially connected client is never returned. When dialTimeout is
// positive, it bounds the WebSocket dial phase exclusively, freshly derived
// from the caller's context (go-ethereum's HTTP dial is lazy and performs
// no handshake at construction, so no separate budget is needed); a
// WS-phase timeout with the caller's context alive and HTTP connected
// degrades to HTTP-only mode instead of failing. A non-positive dialTimeout
// leaves the WebSocket dial unbounded, with the caller's context solely
// governing.
func NewEthereumClientForChain(ctx context.Context, httpNodeURL, wsURL, apiKey, apiKeyHeader string, dialTimeout time.Duration, chainName string) (*EthereumClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.NewRPCConnectionFailed("rpc", "NewEthereumClient", "all endpoints",
			fmt.Errorf("dial context cancelled before connecting: %w", err))
	}

	rpcErrors, meterErr := otel.Meter("github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm").Int64Counter("shinzo.generator.rpc.errors",
		metric.WithDescription("Failed Ethereum JSON-RPC calls, by rpc.method and error.type. Not-yet-mined blocks are not counted."),
		metric.WithUnit("{error}"),
	)
	if meterErr != nil {
		otel.Handle(meterErr)
	}

	client := &EthereumClient{
		nodeURL:      httpNodeURL,
		wsURL:        wsURL,
		apiKey:       apiKey,
		apiKeyHeader: apiKeyHeader,
		adapter:      adapterForChain(chainName),
		rpcErrors:    rpcErrors,
	}

	// Normalize header name from env (e.g., "x-goog-api-key", "x-api-key")
	headerName := normalizeHeaderName(apiKeyHeader)

	// Establish HTTP client with API key authentication
	if httpNodeURL != "" {
		var httpClient *ethclient.Client
		var err error

		if apiKey != "" {
			logger.Sugar.Infof("Creating HTTP client with API key authentication for %s", utils.RedactEndpoint(httpNodeURL))
			// Create RPC client with custom headers for API key authentication using modern approach
			var rpcClient *ethrpc.Client
			rpcClient, err = ethrpc.DialOptions(ctx, httpNodeURL, ethrpc.WithHTTPClient(&http.Client{
				Transport: &apiKeyTransport{
					apiKey:       apiKey,
					apiKeyHeader: headerName,
					base:         http.DefaultTransport,
				},
			}))
			if err != nil {
				err = utils.RedactHTTPError(err)
				logger.Sugar.Errorf("Failed to create HTTP client with API key: %v", err)
				return nil, errors.NewRPCConnectionFailed("rpc", "NewEthereumClient", httpNodeURL, err)
			}
			httpClient = ethclient.NewClient(rpcClient)
			logger.Sugar.Info("HTTP client with API key created successfully")
		} else {
			logger.Sugar.Info("Creating HTTP client without API key")
			// Standard connection without API key
			httpClient, err = ethclient.DialContext(ctx, httpNodeURL)
			if err != nil {
				return nil, errors.NewRPCConnectionFailed("rpc", "NewEthereumClient", httpNodeURL, utils.RedactHTTPError(err))
			}
		}
		client.httpClient = httpClient
	}

	// Establish WebSocket client with API key authentication if provided
	if wsURL != "" {
		if err := client.connectWebSocket(ctx, wsURL, apiKey, headerName, dialTimeout); err != nil {
			return nil, err
		}
	}

	// Fail fast when the caller's context died mid-dial (cancelled or
	// expired between dial steps): never return a "successful" client that
	// cannot serve a single request.
	if callerContextFailed(ctx) {
		cause := ctx.Err()
		if cause == nil {
			// The wall-clock deadline passed but the runtime timer has not
			// marked the context done yet (see callerContextFailed): report
			// the deadline sentinel directly.
			cause = context.DeadlineExceeded
		}
		return nil, errors.NewRPCConnectionFailed("rpc", "NewEthereumClient", "all endpoints",
			fmt.Errorf("dial context expired while connecting: %w", cause))
	}

	// Ensure at least one client is available
	if client.httpClient == nil && client.wsClient == nil {
		return nil, errors.NewRPCConnectionFailed("rpc", "NewEthereumClient", "all endpoints",
			fmt.Errorf("no valid connections established - both HTTP (%s) and WebSocket (%s) failed",
				utils.RedactEndpoint(httpNodeURL), utils.RedactEndpoint(wsURL)))
	}

	return client, nil
}

// connectWebSocket establishes the WebSocket client and stores it on c,
// trying the API-key header path, the GCP query-parameter path, and the
// unauthenticated fallback. All attempts share one WebSocket-phase budget
// freshly derived from the caller's context when dialTimeout is positive, so
// earlier phases can never starve it. Failure resolution is explicit at each
// dial site: a dead caller context aborts construction, an HTTP client
// connected under a live caller context degrades to HTTP-only mode, and
// otherwise the failure propagates.
func (c *EthereumClient) connectWebSocket(ctx context.Context, wsURL, apiKey, headerName string, dialTimeout time.Duration) error {
	logger.Sugar.Infof("Attempting WebSocket connection to %s", utils.RedactEndpoint(wsURL))

	wsCtx := ctx
	if dialTimeout > 0 {
		var cancel context.CancelFunc
		wsCtx, cancel = context.WithTimeout(ctx, dialTimeout)
		defer cancel()
	}

	if apiKey != "" {
		return c.connectWebSocketWithAPIKey(ctx, wsCtx, wsURL, apiKey, headerName)
	}
	return c.connectWebSocketPlain(ctx, wsCtx, wsURL)
}

// connectWebSocketWithAPIKey dials with the API-key header (or the GCP query
// parameter), falling back to an unauthenticated dial only on non-context
// errors — a context-class failure is final, since the fallback cannot
// succeed on a dead caller context or an expired WS-phase budget.
func (c *EthereumClient) connectWebSocketWithAPIKey(ctx, wsCtx context.Context, wsURL, apiKey, headerName string) error {
	logger.Sugar.Infof("Creating WebSocket connection with %s header", headerName)
	wsClient, err := createWebSocketWithHeaders(wsCtx, wsURL, apiKey, headerName)
	if err != nil {
		if isContextError(err) {
			// Resolve immediately: no further dial attempt is worthwhile.
			// Classify from the error and the wall-clock deadline, not from
			// a bare ctx.Err() read: the WS dialer arms a socket deadline
			// from the context deadline, and the kernel can surface
			// os.ErrDeadlineExceeded before the runtime timer marks the
			// context done — a racy ctx.Err() read would lose the abort
			// sentinel and degrade instead.
			if callerContextFailed(ctx) || c.httpClient == nil {
				return errors.NewRPCConnectionFailed("rpc", "NewEthereumClient", wsURL,
					fmt.Errorf("%w: %w", errWSDialAborted, err))
			}
			warnHTTPOnlyDegrade(err)
			return nil
		}
		logger.Sugar.Warnf("Failed to establish WebSocket connection with API key header: %v", err)
		// Try fallback without API key
		logger.Sugar.Info("Trying standard WebSocket connection as fallback")
		wsClient, err = ethclient.DialContext(wsCtx, wsURL)
		if err != nil {
			err = utils.RedactHTTPError(err)
			logger.Sugar.Errorf("Failed to establish WebSocket connection: %v", err)
			// Same classification as the first dial: a deadline-class error
			// must never silently drop the abort sentinel (the socket
			// deadline can beat the runtime timer — see callerContextFailed),
			// and HTTP degradation requires the caller's context to be alive.
			if isContextError(err) && (callerContextFailed(ctx) || c.httpClient == nil) {
				return errors.NewRPCConnectionFailed("rpc", "NewEthereumClient", wsURL,
					fmt.Errorf("%w: %w", errWSDialAborted, err))
			}
			if c.httpClient != nil {
				warnHTTPOnlyDegrade(err)
				return nil
			}
			return errors.NewRPCConnectionFailed("rpc", "NewEthereumClient", wsURL,
				fmt.Errorf("WebSocket connection failed with both API key and standard methods: %w", err))
		}
		logger.Sugar.Info("WebSocket fallback connection successful")
	} else {
		logger.Sugar.Info("WebSocket connection with API key header successful")
	}
	c.wsClient = wsClient
	return nil
}

// connectWebSocketPlain dials the unauthenticated WebSocket endpoint.
func (c *EthereumClient) connectWebSocketPlain(ctx, wsCtx context.Context, wsURL string) error {
	wsClient, err := ethclient.DialContext(wsCtx, wsURL)
	if err != nil {
		err = utils.RedactHTTPError(err)
		logger.Sugar.Errorf("Failed to establish WebSocket connection: %v", err)
		// Classify from the error and the wall-clock deadline, not from a
		// bare ctx.Err() read: the WS dialer arms a socket deadline from the
		// context deadline, and the kernel can surface os.ErrDeadlineExceeded
		// before the runtime timer marks the context done — a racy ctx.Err()
		// read would lose the abort sentinel and degrade instead.
		if isContextError(err) && (callerContextFailed(ctx) || c.httpClient == nil) {
			return errors.NewRPCConnectionFailed("rpc", "NewEthereumClient", wsURL,
				fmt.Errorf("%w: %w", errWSDialAborted, err))
		}
		if c.httpClient != nil {
			warnHTTPOnlyDegrade(err)
			return nil
		}
		return errors.NewRPCConnectionFailed("rpc", "NewEthereumClient", wsURL, err)
	}
	logger.Sugar.Info("Standard WebSocket connection successful")
	c.wsClient = wsClient
	return nil
}

// warnHTTPOnlyDegrade logs that construction proceeds without WebSocket
// after a final dial failure — the caller's context is alive and an HTTP
// client is connected, so startup degrades to HTTP-only mode.
func warnHTTPOnlyDegrade(err error) {
	if isContextError(err) {
		logger.Sugar.Warn("WebSocket dial timed out, will use HTTP-only mode (may have reduced performance)")
	} else {
		logger.Sugar.Warn("WebSocket unavailable, will use HTTP-only mode (may have reduced performance)")
	}
}

// apiKeyTransport adds API key header to HTTP requests.
type apiKeyTransport struct {
	apiKey       string
	apiKeyHeader string
	base         http.RoundTripper
}

func (t *apiKeyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	logger.Sugar.Debugf("HTTP Request: %s %s", req.Method, utils.RedactEndpoint(req.URL.String()))
	headerName := t.apiKeyHeader
	logger.Sugar.Debugf("Setting %s header: %s", headerName, maskAPIKey(t.apiKey, t.apiKey))
	req.Header.Set(headerName, t.apiKey)

	// Log request headers (excluding sensitive data)
	logger.Sugar.Debugf("Request headers: Content-Type=%s, User-Agent=%s",
		req.Header.Get("Content-Type"), req.Header.Get("User-Agent"))

	resp, err := t.base.RoundTrip(req)
	if err != nil {
		logger.Sugar.Debugf("HTTP request failed: %v", err)
	} else {
		logger.Sugar.Debugf("HTTP response: %s (Content-Length: %s)",
			resp.Status, resp.Header.Get("Content-Length"))
		logger.Sugar.Debugf("HTTP request successful, status: %s", resp.Status)
	}
	return resp, err
}

// GetBlockByNumber fetches a block by number.
func (c *EthereumClient) GetBlockByNumber(ctx context.Context, blockNumber *big.Int) (*Block, error) {
	client := c.getPreferredClient()
	if client == nil {
		return nil, errNoClientAvailable
	}

	block, err := c.fetchAndConvertBlock(ctx, blockNumber)
	c.countRPCError(ctx, "eth_getBlockByNumber", err)
	if err != nil {
		return nil, fmt.Errorf("failed to get block %v: %w", blockNumber, utils.RedactHTTPError(err))
	}

	return block, nil
}

// fetchAndConvertBlock fetches and converts a block through the adapter:
// the raw eth_getBlockByNumber response plus adapter decoding when the
// adapter declares NeedsRawBlock, today's ethclient typed decode otherwise.
// Errors are returned unwrapped so callers keep their existing wrapping.
func (c *EthereumClient) fetchAndConvertBlock(ctx context.Context, blockNumber *big.Int) (*Block, error) {
	if c.getAdapter().NeedsRawBlock() {
		rawBlock, err := c.fetchRawBlockByNumber(ctx, blockNumber)
		if err != nil {
			return nil, err
		}
		return c.convertRawBlock(rawBlock)
	}

	client := c.getPreferredClient()
	if client == nil {
		return nil, errNoClientAvailable
	}
	gethBlock, err := client.BlockByNumber(ctx, blockNumber)
	if err != nil {
		return nil, err
	}
	return c.convertGethBlock(gethBlock), nil
}

// fetchRawBlockByNumber fetches the raw eth_getBlockByNumber response with
// full transaction objects, bypassing ethclient's typed decoder so unknown
// transaction envelopes cannot fail the fetch. An empty result or a JSON
// null maps to ethereum.NotFound, mirroring ethclient's behaviour for
// missing blocks.
func (c *EthereumClient) fetchRawBlockByNumber(ctx context.Context, blockNumber *big.Int) (json.RawMessage, error) {
	client := c.getPreferredClient()
	if client == nil {
		return nil, errNoClientAvailable
	}

	blockNumArg := "latest"
	if blockNumber != nil {
		blockNumArg = hexutil.EncodeBig(blockNumber)
	}

	var raw json.RawMessage
	if err := client.Client().CallContext(ctx, &raw, "eth_getBlockByNumber", blockNumArg, true); err != nil {
		return nil, err
	}

	// An empty result or a JSON null both mean the block does not exist,
	// matching ethclient's missing-block behaviour without paying for a
	// header decode here: convertRawBlock parses the full header anyway.
	if len(raw) == 0 || string(raw) == "null" {
		return nil, ethereum.NotFound
	}
	return raw, nil
}

// rawBlockMeta carries the RPC-provided values no go-ethereum type can
// recompute faithfully once chain-unique header fields are dropped by the
// tolerant header decode: the block hash, size, total difficulty, uncle
// hashes, and the raw transaction objects kept alongside their decoded form.
type rawBlockMeta struct {
	Hash            *common.Hash      `json:"hash"`
	Size            *hexutil.Uint64   `json:"size"`
	TotalDifficulty *hexutil.Big      `json:"totalDifficulty"`
	Uncles          []common.Hash     `json:"uncles"`
	Transactions    []json.RawMessage `json:"transactions"`
}

// convertRawBlock converts a raw eth_getBlockByNumber response into our
// Block type. The header is decoded tolerantly (chain-unique fields are
// ignored), the block hash, size, total difficulty and uncle hashes come
// from the RPC response instead of being recomputed, and transactions come
// from the adapter's DecodeTransactions with each raw tx object kept
// alongside its decoded form for the adapter hooks. Each transaction's hash
// also comes from the response: a mapped envelope re-derives a different
// RLP hash, and the receipt merge plus the log join key on the node's hash.
func (c *EthereumClient) convertRawBlock(rawBlock json.RawMessage) (*Block, error) {
	var head *ethtypes.Header
	if err := json.Unmarshal(rawBlock, &head); err != nil {
		return nil, fmt.Errorf("failed to decode raw block header: %w", err)
	}
	if head == nil {
		return nil, ethereum.NotFound
	}
	if head.Number == nil {
		return nil, fmt.Errorf("raw block header has no number")
	}

	var meta rawBlockMeta
	if err := json.Unmarshal(rawBlock, &meta); err != nil {
		return nil, fmt.Errorf("failed to decode raw block metadata: %w", err)
	}

	txs, err := c.getAdapter().DecodeTransactions(meta.Transactions)
	if err != nil {
		return nil, fmt.Errorf("failed to decode raw block transactions: %w", err)
	}

	// The skeleton block reuses convertGethBlock's exact field formatting
	// for header-derived values; values the tolerant header decode cannot
	// recompute faithfully are overridden from the RPC response below.
	skeleton := ethtypes.NewBlockWithHeader(head)
	block := c.convertGethBlock(skeleton)

	if meta.Hash != nil {
		block.Hash = meta.Hash.Hex()
	}
	if meta.Size != nil {
		block.Size = fmt.Sprintf("%d", uint64(*meta.Size))
	}
	if meta.TotalDifficulty != nil {
		block.TotalDifficulty = (*big.Int)(meta.TotalDifficulty).String()
	}
	if len(meta.Uncles) > 0 {
		uncles := make([]string, len(meta.Uncles))
		for i, uncle := range meta.Uncles {
			uncles[i] = uncle.Hex()
		}
		block.Uncles = uncles
	}

	rawTxs := meta.Transactions
	if len(rawTxs) != len(txs) {
		return nil, fmt.Errorf("raw block %s: adapter decoded %d transactions but the response carries %d raw tx objects",
			block.Hash, len(txs), len(rawTxs))
	}

	blockNumber := head.Number.Uint64()
	for i, tx := range txs {
		block.Transactions = append(block.Transactions, *c.convertTransactionWithRaw(tx, rawTxs[i], block.Hash, blockNumber, i))
	}

	return block, nil
}

// GetHeaderByHash fetches only the header of the block with the given
// 0x-prefixed content hash; no transactions are fetched or decoded, so the
// walk-back descent pays one header per step instead of a full block
// download, and chains whose transactions use custom types (OP/Base 0x7e,
// Arbitrum 100-106, ZKsync 0x71) cannot fail the typed transaction decoder
// on the walk-back path. Not-found surfaces with its message preserved
// (ethclient reports the node's "block not found" or the ethereum.NotFound
// sentinel, both reading "not found") so pkg/errors.IsErrNotFound classifies
// it and the caller's retry logic matches by-number fetches; a malformed
// hash fails normalizeBlockHash as a caller bug, not a not-found.
func (c *EthereumClient) GetHeaderByHash(ctx context.Context, hash string) (*ethtypes.Header, error) {
	client := c.getPreferredClient()
	if client == nil {
		return nil, errNoClientAvailable
	}
	blockHash, err := normalizeBlockHash(hash)
	if err != nil {
		return nil, err
	}

	header, err := client.HeaderByHash(ctx, blockHash)
	c.countRPCError(ctx, "eth_getBlockByHash", err)
	if err != nil {
		return nil, fmt.Errorf("failed to get header by hash %s: %w", hash, utils.RedactHTTPError(err))
	}

	return header, nil
}

// normalizeBlockHash validates a 0x-prefixed 32-byte block-hash string.
// common.HexToHash silently mis-pads wrong-length input, so the round trip
// through common.Hash.Hex() is the shape check: it matches only exact
// 0x + 64 lowercase hex characters.
func normalizeBlockHash(hash string) (common.Hash, error) {
	trimmed := strings.TrimSpace(hash)
	h := common.HexToHash(trimmed)
	if h.Hex() != strings.ToLower(trimmed) {
		return common.Hash{}, fmt.Errorf("block hash %q: not a 0x-prefixed %d-byte hex hash", trimmed, common.HashLength)
	}
	return h, nil
}

// wireTxHash extracts the node-reported transaction hash from a raw tx
// object. An adapter that maps a non-standard envelope onto the closest
// standard one re-derives a different RLP hash, so the response's own hash
// field is the only faithful identifier, and the fetcher's receipt
// coverage check, receipt merge, per-tx receipt lookups, and log join all
// key on the node's hash. A missing or malformed hash yields "", letting
// the caller keep the re-derived hash rather than fail the fetch.
func wireTxHash(rawTx json.RawMessage) string {
	if len(rawTx) == 0 {
		return ""
	}
	var wire struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(rawTx, &wire); err != nil {
		return ""
	}
	h, err := normalizeBlockHash(wire.Hash)
	if err != nil {
		return ""
	}
	return h.Hex()
}

// wireTxType extracts the node-reported transaction type from a raw tx
// object and renders it in the decimal string format the typed path emits.
// An adapter that maps a non-standard envelope onto the closest standard
// one carries the substituted envelope's type, so the response's own value
// is the faithful one. A missing, malformed, or out-of-range type yields
// "", letting the caller keep the envelope's type rather than fail the
// fetch.
func wireTxType(rawTx json.RawMessage) string {
	if len(rawTx) == 0 {
		return ""
	}
	var wire struct {
		Type *hexutil.Uint64 `json:"type"`
	}
	if err := json.Unmarshal(rawTx, &wire); err != nil || wire.Type == nil {
		return ""
	}
	return fmt.Sprintf("%d", uint64(*wire.Type))
}

// GetFinalizedBlockNumber returns the finalized chain height, falling back to
// the safe height when the node rejects the finalized tag (older nodes,
// unfinalized chains). Both tags failing is an error; callers (the reorg
// walk-back) respond with their hard cap. The error messages keep "not
// found" where the node reports it, so pkg/errors.IsErrNotFound keeps
// classifying unavailable tags the same way as missing blocks.
func (c *EthereumClient) GetFinalizedBlockNumber(ctx context.Context) (int64, error) {
	finalizedNum, finalizedErr := c.headerNumberForTag(ctx, ethrpc.FinalizedBlockNumber)
	if finalizedErr == nil {
		return finalizedNum, nil
	}
	safeNum, safeErr := c.headerNumberForTag(ctx, ethrpc.SafeBlockNumber)
	if safeErr == nil {
		return safeNum, nil
	}
	return 0, fmt.Errorf("finalized block number unavailable: %w; safe fallback also failed: %w", finalizedErr, safeErr)
}

// headerNumberForTag resolves a special block tag ("finalized", "safe") to
// its height via a header-only eth_getBlockByNumber fetch. A nil header or a
// header without a block number is malformed and reported as an error rather
// than height 0.
func (c *EthereumClient) headerNumberForTag(ctx context.Context, tag ethrpc.BlockNumber) (int64, error) {
	client := c.getPreferredClient()
	if client == nil {
		return 0, errNoClientAvailable
	}

	header, err := client.HeaderByNumber(ctx, big.NewInt(tag.Int64()))
	c.countRPCError(ctx, "eth_getBlockByNumber", err)
	if err != nil {
		return 0, fmt.Errorf("failed to get %s header: %w", tag, utils.RedactHTTPError(err))
	}
	if header == nil || header.Number == nil {
		return 0, fmt.Errorf("%s header has no block number", tag)
	}
	return header.Number.Int64(), nil
}

// GetNetworkID returns the network ID.
func (c *EthereumClient) GetNetworkID(ctx context.Context) (*big.Int, error) {
	client := c.getPreferredClient()
	if client == nil {
		return nil, errNoClientAvailable
	}

	id, err := client.NetworkID(ctx)
	c.countRPCError(ctx, "net_version", utils.RedactHTTPError(err))
	return id, utils.RedactHTTPError(err)
}

// GetChainID returns the chain ID the endpoint reports from eth_chainId.
func (c *EthereumClient) GetChainID(ctx context.Context) (*big.Int, error) {
	client := c.getPreferredClient()
	if client == nil {
		return nil, errNoClientAvailable
	}

	id, err := client.ChainID(ctx)
	c.countRPCError(ctx, "eth_chainId", err)
	return id, utils.RedactHTTPError(err)
}

// GetLatestBlockNumber returns just the latest block number (not the offset block).
func (c *EthereumClient) GetLatestBlockNumber(ctx context.Context) (*big.Int, error) {
	client := c.getPreferredClient()
	if client == nil {
		return nil, errNoClientAvailable
	}

	latestHeader, err := client.HeaderByNumber(ctx, nil)
	c.countRPCError(ctx, "eth_getBlockByNumber", err)
	if err != nil {
		return nil, fmt.Errorf("failed to get latest header: %w", utils.RedactHTTPError(err))
	}

	return latestHeader.Number, nil
}

// GetTransactionReceipt fetches a transaction receipt by hash.
func (c *EthereumClient) GetTransactionReceipt(ctx context.Context, txHash string) (*TransactionReceipt, error) {
	client := c.getPreferredClient()
	if client == nil {
		return nil, errNoClientAvailable
	}

	hash := common.HexToHash(txHash)
	receipt, err := client.TransactionReceipt(ctx, hash)
	c.countRPCError(ctx, "eth_getTransactionReceipt", err)
	if err != nil {
		return nil, fmt.Errorf("failed to get transaction receipt: %w", utils.RedactHTTPError(err))
	}
	return c.convertGethReceipt(receipt), nil
}

// GetBlockReceipts fetches all receipts for a block in a single RPC call,
// pinned to the block's content hash. The hash parameter keeps the receipts
// on the same branch as the block the caller already holds: a reorg between
// the block fetch and the receipt fetch can no longer serve receipts from
// the new chain's differently numbered block.
func (c *EthereumClient) GetBlockReceipts(ctx context.Context, blockHash string) ([]*TransactionReceipt, error) {
	client := c.getPreferredClient()
	if client == nil {
		return nil, errNoClientAvailable
	}
	receipts, err := client.BlockReceipts(ctx, ethrpc.BlockNumberOrHashWithHash(common.HexToHash(blockHash), false))
	c.countRPCError(ctx, "eth_getBlockReceipts", err)
	if err != nil {
		return nil, fmt.Errorf("failed to get block receipts for block hash %s: %w", blockHash, utils.RedactHTTPError(err))
	}
	result := make([]*TransactionReceipt, len(receipts))
	for i, receipt := range receipts {
		result[i] = c.convertGethReceipt(receipt)
	}
	return result, nil
}

// convertGethReceipt converts go-ethereum receipt to our custom receipt type.
func (c *EthereumClient) convertGethReceipt(receipt *ethtypes.Receipt) *TransactionReceipt {
	if receipt == nil {
		return nil
	}

	// Convert logs.
	logs := make([]Log, len(receipt.Logs))
	for i, log := range receipt.Logs {
		logs[i] = c.convertGethLog(log)
	}

	return &TransactionReceipt{
		TransactionHash:   receipt.TxHash.Hex(),
		TransactionIndex:  fmt.Sprintf("%d", receipt.TransactionIndex),
		BlockHash:         receipt.BlockHash.Hex(),
		BlockNumber:       receipt.BlockNumber.String(),
		CumulativeGasUsed: fmt.Sprintf("%d", receipt.CumulativeGasUsed),
		GasUsed:           fmt.Sprintf("%d", receipt.GasUsed),
		EffectiveGasPrice: getEffectiveGasPrice(receipt),
		ContractAddress:   getContractAddress(receipt),
		Logs:              logs,
		Status:            getReceiptStatus(receipt),
	}
}

// convertGethLog converts go-ethereum log to our custom log type.
func (c *EthereumClient) convertGethLog(log *ethtypes.Log) Log {
	// Convert topics
	topics := make([]string, len(log.Topics))
	for i, topic := range log.Topics {
		topics[i] = topic.Hex()
	}

	return Log{
		Address:          log.Address.Hex(),
		Topics:           topics,
		Data:             common.Bytes2Hex(log.Data),
		BlockNumber:      fmt.Sprintf("%d", log.BlockNumber),
		TransactionHash:  log.TxHash.Hex(),
		TransactionIndex: int(log.TxIndex), //nolint:gosec
		BlockHash:        log.BlockHash.Hex(),
		LogIndex:         int(log.Index), //nolint:gosec
		Removed:          log.Removed,
	}
}

// Helper functions for receipt conversion.
func getContractAddress(receipt *ethtypes.Receipt) string {
	if receipt.ContractAddress == (common.Address{}) {
		return ""
	}
	return receipt.ContractAddress.Hex()
}

// getReceiptStatus maps the receipt's execution outcome to the converted
// decimal "1"/"0" format. Pre-Byzantium receipts carry a post-state root
// instead of a status field, and go-ethereum leaves Status at its zero
// value for them, so a non-empty PostState would otherwise be read as
// failed. Root-only receipts are indexed as successful, matching how
// explorers report pre-Byzantium transactions.
func getReceiptStatus(receipt *ethtypes.Receipt) string {
	if len(receipt.PostState) > 0 {
		return "1"
	}
	if receipt.Status == ethtypes.ReceiptStatusSuccessful {
		return "1"
	}
	return "0"
}

// getEffectiveGasPrice formats the receipt's effective gas price as a decimal
// string, matching the GasUsed formatting. Nodes that omit the field
// (EffectiveGasPrice nil) yield an empty string.
func getEffectiveGasPrice(receipt *ethtypes.Receipt) string {
	if receipt.EffectiveGasPrice == nil {
		return ""
	}
	return receipt.EffectiveGasPrice.String()
}

// convertGethBlock converts go-ethereum Block to our custom Block type.
func (c *EthereumClient) convertGethBlock(gethBlock *ethtypes.Block) *Block {
	if gethBlock == nil {
		return nil
	}

	// Convert transactions.
	transactions := make([]Transaction, 0, len(gethBlock.Transactions()))

	for i, tx := range gethBlock.Transactions() {
		localTx := c.convertTransaction(tx, gethBlock, i)
		transactions = append(transactions, *localTx)
	}

	// Convert uncles.
	uncles := make([]string, len(gethBlock.Uncles()))
	for i, uncle := range gethBlock.Uncles() {
		uncles[i] = uncle.Hash().Hex()
	}

	// Convert the block.
	return &Block{
		Hash:             gethBlock.Hash().Hex(),
		Number:           fmt.Sprintf("%d", gethBlock.NumberU64()),
		Timestamp:        fmt.Sprintf("%d", gethBlock.Time()),
		ParentHash:       gethBlock.ParentHash().Hex(),
		Difficulty:       gethBlock.Difficulty().String(),
		TotalDifficulty:  "", // Will be populated separately if needed
		GasUsed:          fmt.Sprintf("%d", gethBlock.GasUsed()),
		GasLimit:         fmt.Sprintf("%d", gethBlock.GasLimit()),
		BaseFeePerGas:    getBaseFeePerGas(gethBlock),
		Nonce:            fmt.Sprintf("%d", gethBlock.Nonce()),
		Miner:            gethBlock.Coinbase().Hex(),
		Size:             fmt.Sprintf("%d", gethBlock.Size()),
		StateRoot:        gethBlock.Root().Hex(),
		Sha3Uncles:       gethBlock.UncleHash().Hex(),
		TransactionsRoot: gethBlock.TxHash().Hex(),
		ReceiptsRoot:     gethBlock.ReceiptHash().Hex(),
		LogsBloom:        common.Bytes2Hex(gethBlock.Bloom().Bytes()),
		ExtraData:        common.Bytes2Hex(gethBlock.Extra()),
		MixHash:          gethBlock.MixDigest().Hex(),
		Uncles:           uncles,
		Transactions:     transactions,
	}
}

// convertTransaction safely converts a single transaction from a typed
// block, where no raw tx JSON exists.
func (c *EthereumClient) convertTransaction(tx *ethtypes.Transaction, gethBlock *ethtypes.Block, index int) *Transaction {
	return c.convertTransactionWithRaw(tx, nil, gethBlock.Hash().Hex(), gethBlock.NumberU64(), index)
}

// convertTransactionWithRaw is the shared transaction conversion core.
// rawTx carries the raw JSON tx object when the block came from the raw
// fetch path (nil on the typed path), letting the adapter override the
// sender via ResolveFrom and populate YParity.
func (c *EthereumClient) convertTransactionWithRaw(tx *ethtypes.Transaction, rawTx json.RawMessage, blockHash string, blockNumber uint64, index int) *Transaction {
	// The adapter's explicit sender wins; otherwise recover the sender via
	// GetFromAddress with the zero address fallback.
	var fromAddrStr string
	if from, ok := c.getAdapter().ResolveFrom(tx, rawTx); ok {
		fromAddrStr = from
	} else {
		fromAddr, fromErr := GetFromAddress(tx)
		switch {
		case fromErr != nil:
			// For unsigned transactions or other errors, use zero address.
			logger.Sugar.Warnf("Warning: Failed to convert transaction %s: %v", tx.Hash().Hex(), fromErr)
			fromAddrStr = ZeroAddress
		case fromAddr != nil:
			fromAddrStr = fromAddr.Hex()
		default:
			fromAddrStr = ZeroAddress
		}
	}
	toAddr := getToAddress(tx)

	// Handle different transaction types.
	var gasPrice *big.Int
	switch tx.Type() {
	case ethtypes.LegacyTxType, ethtypes.AccessListTxType:
		gasPrice = tx.GasPrice()
	case ethtypes.DynamicFeeTxType:
		// For EIP-1559 transactions, use effective gas price if available.
		// Fall back to gas fee cap if not.
		gasPrice = tx.GasFeeCap()
	default:
		// For unknown transaction types, try to get gas price.
		// If it fails, we'll catch it in the calling function.
		gasPrice = tx.GasPrice()
	}

	// Extract signature components.
	v, r, s := tx.RawSignatureValues()

	// Get access list for EIP-2930/EIP-1559 transactions.
	accessList := make([]AccessListEntry, 0)
	if tx.AccessList() != nil {
		for _, entry := range tx.AccessList() {
			storageKeys := make([]string, len(entry.StorageKeys))
			for i, key := range entry.StorageKeys {
				storageKeys[i] = key.Hex()
			}
			accessList = append(accessList, AccessListEntry{
				Address:     entry.Address.Hex(),
				StorageKeys: storageKeys,
			})
		}
	}

	// The raw response's hash field is the authoritative identifier on the
	// raw path: an adapter-mapped envelope re-derives a different RLP hash,
	// while the receipt merge, the per-tx receipt lookups, and the log join
	// key on the node's hash. An unusable wire hash keeps the re-derived
	// one rather than failing the fetch.
	txHash := tx.Hash().Hex()
	if wire := wireTxHash(rawTx); wire != "" {
		txHash = wire
	}

	// The response's type field wins for the same reason: a mapped
	// envelope carries its substituted type, while the node reported the
	// real one. An unusable wire type keeps the envelope's type.
	txType := fmt.Sprintf("%d", tx.Type())
	if wire := wireTxType(rawTx); wire != "" {
		txType = wire
	}

	localTx := Transaction{
		Hash:                 txHash,
		BlockHash:            blockHash,
		BlockNumber:          fmt.Sprintf("%d", blockNumber),
		From:                 fromAddrStr,
		To:                   toAddr,
		Value:                tx.Value().String(),
		Gas:                  fmt.Sprintf("%d", tx.Gas()),
		GasPrice:             gasPrice.String(),
		MaxFeePerGas:         getMaxFeePerGas(tx),
		MaxPriorityFeePerGas: getMaxPriorityFeePerGas(tx),
		Input:                "0x" + common.Bytes2Hex(tx.Data()),
		Nonce:                fmt.Sprintf("%d", tx.Nonce()),
		TransactionIndex:     index,
		Type:                 txType,
		ChainID:              getChainID(tx),
		AccessList:           accessList,
		V:                    v.String(),
		R:                    r.String(),
		S:                    s.String(),
		YParity:              c.getAdapter().YParity(tx, rawTx),
		Status:               true, // signed payloads carry no execution outcome, so status defaults to true; the fetcher's receipt merge overwrites it with the executed result
	}

	return &localTx
}

// GetFromAddress recovers the sender address from a transaction.
func GetFromAddress(tx *ethtypes.Transaction) (*common.Address, error) {
	chainID := tx.ChainId()

	// Handle pre-EIP-155 transactions (before block 2,675,000).
	if chainID == nil || chainID.Sign() <= 0 {
		// Use HomesteadSigner for pre-EIP-155 transactions
		homesteadSigner := ethtypes.HomesteadSigner{}
		if from, err := ethtypes.Sender(homesteadSigner, tx); err == nil {
			return &from, nil
		}

		// Fallback to FrontierSigner for even older transactions.
		frontierSigner := ethtypes.FrontierSigner{}
		if from, err := ethtypes.Sender(frontierSigner, tx); err == nil {
			return &from, nil
		}

		return nil, fmt.Errorf("unable to recover sender from pre-EIP-155 transaction")
	}

	// Try different signers to handle various transaction types (post-EIP-155).
	signers := []ethtypes.Signer{
		ethtypes.LatestSignerForChainID(chainID),
		ethtypes.NewEIP155Signer(chainID),
		ethtypes.NewLondonSigner(chainID),
	}

	for _, signer := range signers {
		if from, err := ethtypes.Sender(signer, tx); err == nil {
			return &from, nil
		}
	}

	return nil, fmt.Errorf("no sender (from) address found")
}

func getToAddress(tx *ethtypes.Transaction) string {
	if tx.To() == nil {
		return "" // Contract creation
	}
	return tx.To().Hex()
}

// getBaseFeePerGas extracts base fee from EIP-1559 blocks.
func getBaseFeePerGas(block *ethtypes.Block) string {
	if block.BaseFee() == nil {
		return "" // Not an EIP-1559 block
	}
	return block.BaseFee().String()
}

// getMaxFeePerGas extracts max fee per gas from EIP-1559 transactions.
func getMaxFeePerGas(tx *ethtypes.Transaction) string {
	if tx.Type() == ethtypes.DynamicFeeTxType {
		return tx.GasFeeCap().String()
	}
	return ""
}

// getMaxPriorityFeePerGas extracts max priority fee per gas from EIP-1559 transactions.
func getMaxPriorityFeePerGas(tx *ethtypes.Transaction) string {
	if tx.Type() == ethtypes.DynamicFeeTxType {
		return tx.GasTipCap().String()
	}
	return ""
}

// getChainID extracts chain ID from transaction.
func getChainID(tx *ethtypes.Transaction) string {
	if tx.ChainId() == nil {
		return ""
	}
	return tx.ChainId().String()
}

// Close closes the connections.
func (c *EthereumClient) Close() error {
	if c.httpClient != nil {
		c.httpClient.Close()
	}
	if c.wsClient != nil {
		c.wsClient.Close()
	}
	return nil
}

// getAdapter returns the client's ClientAdapter, falling back to the
// default adapter when unset so zero-value clients keep the Ethereum/BSC
// behaviour instead of panicking on a nil interface.
func (c *EthereumClient) getAdapter() ClientAdapter {
	if c.adapter == nil {
		return defaultAdapter
	}
	return c.adapter
}

// getPreferredClient returns WebSocket client if available, otherwise HTTP client.
// Prioritizes WebSocket for real-time blockchain data streaming.
func (c *EthereumClient) getPreferredClient() *ethclient.Client {
	if c.wsClient != nil {
		return c.wsClient
	}
	if c.httpClient != nil {
		return c.httpClient
	}

	logger.Sugar.Error("No client available - both WebSocket and HTTP connections failed")
	return nil
}

// normalizeHeaderName converts apiKeyType to lowercase header name.
// Pass the actual header name in env (e.g., "x-goog-api-key", "x-api-key").
func normalizeHeaderName(apiKeyType string) string {
	return strings.ToLower(strings.TrimSpace(apiKeyType))
}

// isGCPProvider checks if the header indicates GCP (uses query param for WS).
func isGCPProvider(headerName string) bool {
	return strings.Contains(headerName, "goog")
}

// createWebSocketWithHeaders creates a WebSocket connection with API key header
// For GCP, appends the API key as a query parameter instead of using headers.
// The provided context governs the dial and handshake (the gorilla dialer
// forwards a context deadline onto the socket, bounding the handshake read).
func createWebSocketWithHeaders(ctx context.Context, wsURL, apiKey, apiKeyHeader string) (*ethclient.Client, error) {
	// Check if this is GCP - GCP uses query parameter for WebSocket
	if isGCPProvider(apiKeyHeader) {
		logger.Sugar.Infof("Using GCP WebSocket authentication with query parameter")
		// Append API key as query parameter for GCP
		separator := "?"
		if strings.Contains(wsURL, "?") {
			separator = "&"
		}
		wsURLWithKey := fmt.Sprintf("%s%skey=%s", wsURL, separator, apiKey)
		logger.Sugar.Debugf("WebSocket URL with key: %s", maskAPIKey(wsURLWithKey, apiKey))

		rpcClient, err := ethrpc.DialContext(ctx, wsURLWithKey)
		if err != nil {
			return nil, fmt.Errorf("failed to dial GCP WebSocket: %w", utils.RedactHTTPError(err))
		}
		logger.Sugar.Info("GCP WebSocket connection established successfully")
		return ethclient.NewClient(rpcClient), nil
	}

	// Use configured header name
	headerName := normalizeHeaderName(apiKeyHeader)

	// Create http.Header with API key.
	headers := http.Header{}
	headers.Set(headerName, apiKey)

	// Create custom dialer with API key header.
	logger.Sugar.Debugf("Creating WebSocket with %s header", headerName)
	rpcClient, err := ethrpc.DialOptions(ctx, wsURL,
		ethrpc.WithHeaders(headers),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to dial WebSocket with %s header: %w", headerName, utils.RedactHTTPError(err))
	}

	logger.Sugar.Infof("WebSocket connection established successfully with %s header", headerName)
	return ethclient.NewClient(rpcClient), nil
}

// countRPCError counts a failed RPC call. Not-yet-mined blocks and canceled
// calls are expected outcomes, not failures.
func (c *EthereumClient) countRPCError(ctx context.Context, method string, err error) {
	if c.rpcErrors == nil || err == nil || stderrors.Is(err, ethereum.NotFound) || stderrors.Is(err, context.Canceled) {
		return
	}
	c.rpcErrors.Add(ctx, 1, metric.WithAttributes(
		semconv.RPCMethod(method),
		attribute.String("error.type", rpcErrorType(err)),
	))
}

const (
	jsonRPCMethodNotFound = -32601
)

// rpcErrorType maps err to error.type value, so dashboards can separate method_not_found errors (e.g. a node without eth_getBlockReceipts).
func rpcErrorType(err error) string {
	if rpcErr, ok := stderrors.AsType[ethrpc.Error](err); ok {
		if rpcErr.ErrorCode() == jsonRPCMethodNotFound {
			return "method_not_found"
		}
		return "rpc_error"
	}
	if httpErr, ok := stderrors.AsType[ethrpc.HTTPError](err); ok {
		if httpErr.StatusCode == http.StatusTooManyRequests {
			return "rate_limited"
		}
		return "http_error"
	}
	if isContextError(err) {
		return "timeout"
	}
	return "_OTHER"
}

// isContextError reports whether err was caused by context cancellation or
// deadline expiry. Both context sentinels and the socket-deadline sentinel are
// accepted: the WS dialer materialises a context deadline as a connection
// read/write deadline, surfacing os.ErrDeadlineExceeded instead of the
// context's own sentinel.
func isContextError(err error) bool {
	return stderrors.Is(err, context.Canceled) ||
		stderrors.Is(err, context.DeadlineExceeded) ||
		stderrors.Is(err, os.ErrDeadlineExceeded)
}

// callerContextFailed reports whether the caller's context is dead for the
// constructor's purposes: cancelled, its deadline timer already fired, or —
// closing a classification race — its deadline has passed on the wall clock.
// The WS dialer arms a socket deadline from the context deadline, and the
// kernel can surface os.ErrDeadlineExceeded a hair before the runtime timer
// marks the context done; a plain ctx.Err() read at that instant still
// reports a live context, which would wrongly degrade an aborted startup to
// HTTP-only mode. Kernel and runtime timers never fire early, so "now is at
// or past the deadline" reliably identifies the caller deadline as the one
// that expired. A context without a deadline can only fail via cancellation,
// which ctx.Err() catches deterministically.
func callerContextFailed(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

// maskAPIKey masks the API key in URLs for logging.
func maskAPIKey(url, apiKey string) string {
	if apiKey == "" || len(apiKey) < 8 {
		return url
	}
	masked := apiKey[:4] + "****" + apiKey[len(apiKey)-4:]
	return strings.ReplaceAll(url, apiKey, masked)
}
