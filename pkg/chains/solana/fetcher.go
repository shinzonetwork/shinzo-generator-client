package solana

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"sync"
	"time"

	solana "github.com/gagliardetto/solana-go"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
)

// rpcClient abstracts the subset of *Client methods used by the fetcher. It
// exists so tests can inject a lightweight fake without dialing a real RPC
// endpoint. *Client satisfies this interface.
type rpcClient interface {
	GetBlock(ctx context.Context, slot uint64) (*Block, error)
	GetBlockFromArchive(ctx context.Context, slot uint64) (*Block, error)
	NextBlock(ctx context.Context, slot uint64) (next, parent uint64, err error)
	NextBlockFromArchive(ctx context.Context, slot uint64) (next, parent uint64, err error)
	GetSlot(ctx context.Context) (uint64, error)
	GetFinalizedSlot(ctx context.Context) (uint64, error)
	GetGenesisHash(ctx context.Context) (string, error)
	GetBlockHeader(ctx context.Context, slot uint64) (*Block, error)
	GetFinalAccounts(ctx context.Context, keys []solana.PublicKey, minSlot uint64) (uint64, []*Account, error)
	GetFinalTokenAccounts(ctx context.Context, owner, mint solana.PublicKey) (uint64, []solana.PublicKey, error)
	GetFinalOwnerAccounts(ctx context.Context, owner, mint solana.PublicKey) (uint64, []solana.PublicKey, []*Account, error)
	Close() error
}

// slotGetter abstracts the by-slot block fetch used for verification
// refetches: the main endpoint for the live path, the archive endpoint for
// the pruned path. Each call site passes the getter that produced the miss.
type slotGetter func(ctx context.Context, slot uint64) (*Block, error)

// Compile-time guarantees: the concrete client satisfies the test seam, and
// Fetcher satisfies the chain-agnostic fetcher and balance reader contracts.
var (
	_ rpcClient            = (*Client)(nil)
	_ chains.Fetcher       = (*Fetcher)(nil)
	_ chains.BalanceReader = (*Fetcher)(nil)
)

// maxHeaderCacheEntries bounds the blockhash-to-header cache serving
// FetchBlockHeaderByHash. The generic walk-back it serves is depth-bounded
// by the processor, so entries older than one walk-back window can never be
// requested again; the bound keeps a long-running indexer from growing the
// map without limit.
const maxHeaderCacheEntries = 128

// skipVerifyAttempts bounds the verification refetches before a near-tip
// miss may be declared a permanent skip.
const skipVerifyAttempts = 3

// skipVerifyWindow is how far below the tip (in slots) a miss is still
// considered a possible confirmation race: the getBlock ran before the slot
// was visible at the configured commitment, and the tip read afterwards can
// already sit past it (intra-node timing, or cross-backend skew on
// load-balanced providers). Deeper misses cannot be not-yet-visible, so
// they skip without verification and deep backfill keeps today's cost.
const skipVerifyWindow = 64

// Fetcher is the RPC I/O layer for Solana. It fetches full-fidelity block
// data (block + transactions + metadata + rewards) from the chain node and
// queries the on-chain tip, classifying permanently-skipped slots into
// ErrHeightSkipped so the indexer can advance past them.
//
// Fetcher is safe for concurrent use across different slots; the
// orchestration layer is responsible for parallel fan-out.
type Fetcher struct {
	client       rpcClient
	headerCacheM sync.Mutex
	headerCache  map[string]chains.BlockHeader

	// Connection-config fields populated by NewFetcherFromConfig. When
	// non-empty, Connect(ctx) builds the RPC client using these values.
	// dialTimeout bounds the Connect health check when positive; non-positive
	// values leave connectivity unbounded (the caller's context governs).
	// The low-level NewFetcher constructor sets client directly and leaves
	// these blank, making Connect a no-op.
	nodeURL      string
	archiveURL   string
	apiKey       string
	apiKeyType   string
	wsURL        string
	commitment   string
	maxTxVersion uint64
	rewards      bool
	dialTimeout  time.Duration

	// network is the chain.network value Connect pins the endpoint to via
	// the genesis-hash table. Empty defaults to Mainnet at construction.
	network string

	// tokensMode is set for a tokens-mode chain, which reads final blocks
	// only and judges a missing slot by the parent of the block after it
	// (fetchFinalBlock).
	tokensMode bool

	// tokens are the mints a tokens-mode chain lists, the only ones
	// ReadBalances reads.
	tokens []config.Token

	// skipAttempts and skipVerifyDelay carry the near-tip verification
	// budget: how many refetches a would-be skip verdict must survive and
	// how far apart they run. Attempts come from the package constant, the
	// pacing from solana.skip_verify_delay_ms; the config layer normalizes
	// non-positive values to its default, so only configs built in Go can
	// carry a zero pacing (refetches then run back-to-back). Tests shrink
	// or zero the fields to keep exhausted-verification cases fast.
	skipAttempts    int
	skipVerifyDelay time.Duration

	// notifier drives the WS slotSubscribe hint gate. nil unless Connect
	// launched one (wsURL configured); all methods are nil-safe.
	notifier *slotNotifier
}

// NewFetcher creates a Fetcher wrapping the given RPC client. Intended for
// tests; production wiring uses NewFetcherFromConfig + Connect. It seeds the
// verification pacing from the config default, which is the single source of
// truth for the near-tip verification budget.
func NewFetcher(client rpcClient) *Fetcher {
	return &Fetcher{
		client:          client,
		skipAttempts:    skipVerifyAttempts,
		skipVerifyDelay: time.Duration(config.DefaultSolanaSkipVerifyDelayMs) * time.Millisecond,
	}
}

// NewFetcherFromConfig creates a Fetcher from the given config without
// dialing the RPC endpoint. Call Connect(ctx) to establish the connection
// before using FetchBlock/FetchHighestBlockNumber.
func NewFetcherFromConfig(cfg *config.Config) (*Fetcher, error) {
	if cfg == nil {
		return nil, errors.NewConfigurationError("solana", "NewFetcherFromConfig", "config is nil", "", nil)
	}
	maxTxVersion := uint64(cfg.Solana.MaxSupportedTransactionVersion) //nolint:gosec // config validation normalizes this to a positive default
	network := cfg.Chain.Network
	if network == "" {
		network = defaultNetwork
	}
	return &Fetcher{
		nodeURL:         cfg.Solana.NodeURL,
		archiveURL:      cfg.Solana.ArchiveRPCURL,
		apiKey:          cfg.Solana.APIKey,
		apiKeyType:      cfg.Solana.APIKeyType,
		wsURL:           cfg.Solana.WsURL,
		commitment:      cfg.Solana.Commitment,
		maxTxVersion:    maxTxVersion,
		rewards:         cfg.Solana.RewardsEnabled() && cfg.Chain.Mode != config.ChainModeTokens,
		dialTimeout:     time.Duration(cfg.Solana.DialTimeoutSeconds) * time.Second,
		network:         network,
		tokensMode:      cfg.Chain.Mode == config.ChainModeTokens,
		tokens:          cfg.Chain.Tokens,
		skipAttempts:    skipVerifyAttempts,
		skipVerifyDelay: time.Duration(cfg.Solana.SkipVerifyDelayMs) * time.Millisecond,
	}, nil
}

// errNetworkMismatch reports that the endpoint serves a cluster other than
// the configured one, established by the genesis-hash check in Connect.
// There is no normalization step: the SDK decodes the reported hash into its
// base58 hash type, so the value reaching this comparison is always canonical
// base58, and a gateway that pads or mangles the hash fails closed at the
// decode with a clear error instead.
var errNetworkMismatch = stderrors.New("node serves another chain")

// Connect builds the RPC client and verifies the endpoint's cluster
// identity before the generator indexes anything: the genesis-hash probe
// pins the endpoint to the chain.network the config names, so a Mainnet
// config pointed at a devnet URL fails at startup instead of indexing
// devnet slots under Mainnet collection names, the same hole the EVM
// adapter's chain-id check and the Tron adapter's genesis-blockID check
// close. The probe also serves as the transport health check: one cheap
// round trip validates URL, auth, and TLS reachability in a proactive call,
// so HTTP dialing never sits idle until index time. The expected hash is
// resolved before any request, so an unsupported network fails closed
// without touching the endpoint. In tokens mode Connect also refuses a
// listed token that is not a mint of the token program (checkMints). No-op
// when the fetcher was built via NewFetcher.
func (f *Fetcher) Connect(ctx context.Context) error {
	if f.client != nil {
		return nil
	}
	if f.dialTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.dialTimeout)
		defer cancel()
	}
	expected, ok := genesisHashes[f.network]
	if !ok {
		return errors.NewConfigurationError("chain", "Connect",
			fmt.Sprintf("unsupported solana network: the genesis check covers %s", strings.Join(SupportedNetworks(), ", ")),
			f.network, nil)
	}
	client, err := NewClient(ctx, ClientOptions{
		RPCURL:                         f.nodeURL,
		ArchiveRPCURL:                  f.archiveURL,
		Commitment:                     f.commitment,
		MaxSupportedTransactionVersion: f.maxTxVersion,
		Rewards:                        f.rewards,
		APIKey:                         f.apiKey,
		APIKeyType:                     f.apiKeyType,
		DialTimeoutSeconds:             dialTimeoutSeconds(f.dialTimeout),
	})
	if err != nil {
		return fmt.Errorf("create solana client: %w", err)
	}
	genesis, err := client.GetGenesisHash(ctx)
	if err != nil {
		_ = client.Close()
		return errors.NewRPCConnectionFailed("solana", "Fetcher.Connect", f.nodeURL,
			fmt.Errorf("read genesis hash: %w", err))
	}
	if genesis != expected {
		_ = client.Close()
		return fmt.Errorf("endpoint reports genesis hash %s, but network %q expects %s: %w",
			genesis, f.network, expected, errNetworkMismatch)
	}
	if f.tokensMode {
		if err := checkMints(ctx, client, f.tokens); err != nil {
			_ = client.Close()
			return err
		}
	}
	f.client = client

	// Soft-fail WS hint gate: the connection loop owns dialing and retries
	// forever with capped backoff, so a websocket failure here never blocks
	// startup; FetchBlock simply fetches blind until hints flow.
	if f.wsURL != "" {
		f.notifier = newSlotNotifier(f.wsURL, f.apiKey, f.apiKeyType)
		// WithoutCancel detaches the notifier from this ctx, which may be a
		// dial-timeout ctx that is cancelled as soon as Connect returns; the
		// notifier must outlive it and shut down only via Fetcher.Close.
		f.notifier.start(context.WithoutCancel(ctx))
	}
	return nil
}

// dialTimeoutSeconds converts the fetcher's dial budget back into the
// whole-second unit ClientOptions expects, so the transport's per-phase
// budgets honor the configured dial_timeout_seconds instead of silently
// staying at the client-side default. Non-positive durations pass through
// unchanged and re-activate that default.
func dialTimeoutSeconds(dialTimeout time.Duration) int {
	return int(dialTimeout / time.Second)
}

// FetchBlock implements chains.Fetcher. It fetches the block at the given
// height (the slot) and classifies missing-block outcomes:
//
//   - null / skipped / missing while strictly below the confirmed tip →
//     ErrHeightSkipped (permanent: no block will ever exist there), but
//     only after near-tip misses survive verification refetches: the
//     original getBlock can race the tip read (the block becomes visible
//     between the two calls, or a load-balanced backend's views skew), so
//     a would-be skip is re-fetched before it is finalized
//   - same outcomes at or above the tip → transient not-found error (the
//     slot may simply not be visible yet; the processor's not-found loop
//     waits for it)
//   - pruned below the node's ledger floor → archive endpoint when
//     configured, otherwise a hard error so operators learn that deep
//     backfill needs SOLANA_ARCHIVE_RPC_URL
//
// When Connect launched the WS hint gate (ws_url configured), FetchBlock
// first waits for a slotSubscribe notification at or above the slot:
// advisory readiness at processed commitment, bounded by the stall timeout
// (silence flips to immediate blind fetches). Without the gate, or once the
// gate is open, the behavior is byte-identical to the classification rules
// above. The tip query in classifyMissingSlot and the archive route are
// never gated.
//
// On success the block's header fields are remembered for the generic reorg
// walk-back (FetchBlockHeaderByHash); Solana has no header-only by-hash RPC,
// so the walk-back consumes an in-process cache of already-fetched blocks.
//
// In tokens mode fetchFinalBlock replaces all of this except the archive
// route: it does not wait on the WS gate, compares no tip and caches no
// headers, and judges a missing slot by the parent of the first block above
// it.
func (f *Fetcher) FetchBlock(ctx context.Context, height int64) (any, error) {
	return f.fetchBlock(ctx, height)
}

// fetchBlock performs the hinted fetch and skip/transient classification
// for FetchBlock, split out so the public method stays a thin wrapper.
func (f *Fetcher) fetchBlock(ctx context.Context, height int64) (any, error) {
	if f.client == nil {
		return nil, fmt.Errorf("fetcher not connected: call Connect(ctx) before FetchBlock")
	}
	if height < 0 {
		return nil, fmt.Errorf("invalid height %d: slot numbers are non-negative", height)
	}
	slot := uint64(height) //nolint:gosec // guarded non-negative above

	if f.tokensMode {
		block, err := f.fetchFinalBlock(ctx, slot)
		if err != nil {
			return nil, err
		}
		return block, nil
	}

	if err := f.waitSlotHinted(ctx, slot); err != nil {
		return nil, err
	}

	block, err := f.client.GetBlock(ctx, slot)
	if err == nil {
		f.rememberBlockHeader(block)
		return block, nil
	}

	if stderrors.Is(err, errBlockCleanedUp) {
		return f.fetchPrunedBlock(ctx, slot)
	}

	if isMissingSlotError(err) {
		block, cerr := f.classifyMissingSlot(ctx, slot, err, f.client.GetBlock)
		f.rememberBlockHeader(block)
		return block, cerr
	}

	return nil, err
}

// waitSlotHinted blocks until the slot was observed as processed by the WS
// hint gate, or fetching is otherwise safe to attempt: gate disabled, stall
// timeout expired (blind mode), or notifier stopped: each returns
// immediately. Only ctx cancellation produces an error.
func (f *Fetcher) waitSlotHinted(ctx context.Context, slot uint64) error {
	return f.notifier.AwaitHint(ctx, slot)
}

// fetchPrunedBlock routes a block below the main node's ledger floor to the
// archive endpoint. Without an archive endpoint the block cannot be
// recovered by waiting, so the failure propagates: the operator must
// configure SOLANA_ARCHIVE_RPC_URL for backfill; treating it as skipped
// would silently drop live data.
func (f *Fetcher) fetchPrunedBlock(ctx context.Context, slot uint64) (any, error) {
	block, err := f.client.GetBlockFromArchive(ctx, slot)
	if err == nil {
		f.rememberBlockHeader(block)
		return block, nil
	}

	if stderrors.Is(err, errArchiveNotConfigured) {
		return nil, fmt.Errorf(
			"slot %d pruned below the node's ledger floor and no archive endpoint configured: set SOLANA_ARCHIVE_RPC_URL for backfill: %w",
			slot, err)
	}

	if isMissingSlotError(err) {
		block, cerr := f.classifyMissingSlot(ctx, slot, err, f.client.GetBlockFromArchive)
		f.rememberBlockHeader(block)
		return block, cerr
	}

	return nil, err
}

// rememberBlockHeader records a fetched block's header fields for the
// generic reorg walk-back, nil-safe so both the success path and the
// verified-skip recovery path can call it unconditionally.
func (f *Fetcher) rememberBlockHeader(block *Block) {
	if block == nil {
		return
	}
	f.rememberHeader(chains.BlockHeader{
		Number:     int64(block.Slot), //nolint:gosec // confirmed slots stay far below int64 max
		Hash:       block.Blockhash,
		ParentHash: block.PreviousBlockhash,
	})
}

// classifyMissingSlot decides between permanent skip and transient
// not-found: only slots the confirmed tip has moved beyond can be skipped,
// anything at or above the tip stays transient (it may simply not be
// visible yet).
//
// The tip read races with the getBlock that produced the miss, so a
// near-tip miss is verified before the verdict becomes final: up to
// skipAttempts refetches, the first immediate and the rest paced by
// skipVerifyDelay. A recovered block returns as a normal fetch; ambiguous
// outcomes (transport errors, a cancelled wait) stay transient, so a skip
// verdict only issues after every refetch came back missing. Misses beyond
// skipVerifyWindow slots below the tip cannot be not-yet-visible and skip
// without refetches, keeping deep backfill cheap. The tip is read once: a
// moving boundary inside the loop would re-introduce the race.
func (f *Fetcher) classifyMissingSlot(ctx context.Context, slot uint64, cause error, refetch slotGetter) (*Block, error) {
	tip, tipErr := f.client.GetSlot(ctx)
	if tipErr != nil {
		// Without a usable tip the slot cannot be classified as a permanent
		// skip; a conservative transient error keeps the slot in the
		// processor's not-found waiting loop until the next attempt.
		return nil, transientNotFound(slot, fmt.Errorf("tip query failed: %w", tipErr))
	}
	if slot >= tip {
		return nil, transientNotFound(slot, cause)
	}
	if tip-slot > skipVerifyWindow {
		return nil, f.skipVerdict(slot, tip, 0)
	}
	for attempt := 1; attempt <= f.skipAttempts; attempt++ {
		if attempt > 1 {
			if err := sleepCtx(ctx, f.skipVerifyDelay); err != nil {
				return nil, transientNotFound(slot, err)
			}
		}
		block, refetchErr := refetch(ctx, slot)
		if refetchErr == nil {
			if block != nil {
				return block, nil
			}
			continue
		}
		if !isMissingSlotError(refetchErr) {
			return nil, transientNotFound(slot, refetchErr)
		}
	}
	return nil, f.skipVerdict(slot, tip, f.skipAttempts)
}

// skipVerdict produces the permanent-skip error. The attempt count tells
// operators how much verification the verdict survived (0 means the slot
// sat far enough below the tip that no refetch was needed).
func (f *Fetcher) skipVerdict(slot, tip uint64, attempts int) error {
	return fmt.Errorf("slot %d below confirmed tip %d after %d verification fetches: %w",
		slot, tip, attempts, ErrHeightSkipped)
}

// sleepCtx waits for the delay or returns the context's error, whichever
// comes first.
func sleepCtx(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// isMissingSlotError reports which transport outcomes need tip-based
// classification: skip codes from the node, plus the null-result sentinel
// for blocks not yet visible at the configured commitment.
func isMissingSlotError(err error) bool {
	return stderrors.Is(err, errSlotSkipped) ||
		stderrors.Is(err, errBlockNotAvailable) ||
		stderrors.Is(err, errNotConfirmed)
}

// transientNotFound produces the "waiting for the chain" error: its message
// carries "not found" so the processor's existing not-found retry policy
// (infinite, throttled) handles it with zero processor special-casing.
func transientNotFound(slot uint64, cause error) error {
	return fmt.Errorf("slot %d not found: %w", slot, cause)
}

// FetchBlockHeaderByHash implements chains.Fetcher. Solana nodes offer no
// header-only by-hash RPC, so the fetcher answers from its in-process cache
// of already-fetched blocks (every FetchBlock success remembers its header
// fields). The generic walk-back only follows hashes of blocks the indexer
// fetched earlier in this process, and its window is depth-bounded
// (maxHeaderCacheEntries), so the cache covers every reachable step. An
// unknown hash surfaces as a not-found error recognized by
// pkg/errors.IsErrNotFound, matching by-height fetch retry semantics.
func (f *Fetcher) FetchBlockHeaderByHash(_ context.Context, hash string) (chains.BlockHeader, error) {
	if f.client == nil {
		return chains.BlockHeader{}, fmt.Errorf("fetcher not connected: call Connect(ctx) before FetchBlockHeaderByHash")
	}
	if header, ok := f.headerForHash(hash); ok {
		return header, nil
	}
	return chains.BlockHeader{}, fmt.Errorf("block header %s not found: fetched blockhash not in the walk-back cache", hash)
}

// headerForHash performs the thread-safe cache lookup for
// FetchBlockHeaderByHash.
func (f *Fetcher) headerForHash(hash string) (chains.BlockHeader, bool) {
	f.headerCacheM.Lock()
	defer f.headerCacheM.Unlock()
	header, ok := f.headerCache[hash]
	return header, ok
}

// rememberHeader records the fetched block's header fields under its own
// blockhash. The cache is dropped wholesale once it reaches capacity: the
// generic walk-back window (depth 64 in the processor) is far smaller than
// the bound, so a wholesale drop can never strand an active walk-back, and
// a deterministic reset beats an arbitrary selective eviction.
func (f *Fetcher) rememberHeader(header chains.BlockHeader) {
	if header.Hash == "" {
		return
	}
	f.headerCacheM.Lock()
	defer f.headerCacheM.Unlock()
	if f.headerCache == nil {
		f.headerCache = make(map[string]chains.BlockHeader, maxHeaderCacheEntries)
	}
	if len(f.headerCache) >= maxHeaderCacheEntries {
		f.headerCache = make(map[string]chains.BlockHeader, maxHeaderCacheEntries)
	}
	f.headerCache[header.Hash] = header
}

// FetchHighestBlockNumber implements chains.Fetcher. The current tip at the
// configured commitment: for Solana the slot is the height.
func (f *Fetcher) FetchHighestBlockNumber(ctx context.Context) (int64, error) {
	slot, err := f.currentSlot(ctx)
	if err != nil {
		return 0, err
	}
	return int64(slot), nil //nolint:gosec // confirmed slots stay far below int64 max
}

// currentSlot issues the tip query for FetchHighestBlockNumber.
func (f *Fetcher) currentSlot(ctx context.Context) (uint64, error) {
	if f.client == nil {
		return 0, fmt.Errorf("fetcher not connected: call Connect(ctx) before FetchHighestBlockNumber")
	}
	slot, err := f.client.GetSlot(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get highest slot: %w", err)
	}
	return slot, nil
}

// FetchFinalizedBlockNumber implements chains.Fetcher. The finalized tip is
// the generic reorg walk-back floor: finalized slots never reorg, so no
// slot below it can be rolled back from under the walk.
func (f *Fetcher) FetchFinalizedBlockNumber(ctx context.Context) (int64, error) {
	if f.client == nil {
		return 0, fmt.Errorf("fetcher not connected: call Connect(ctx) before FetchFinalizedBlockNumber")
	}
	slot, err := f.client.GetFinalizedSlot(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get finalized slot: %w", err)
	}
	return int64(slot), nil //nolint:gosec // finalized slots stay far below int64 max
}

// Close implements chains.Fetcher. It stops the WS hint gate (releasing any
// FetchBlock waiters) and closes the underlying RPC client.
func (f *Fetcher) Close() error {
	f.notifier.stop()
	if f.client != nil {
		return f.client.Close()
	}
	return nil
}
