package indexer

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defracontext"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defradb"
	indexerErrors "github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/pruner"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/server"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/signer"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/snapshot"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/utils"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/sourcenetwork/defradb/acp/identity"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/crypto"
	"github.com/sourcenetwork/defradb/node"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

var (
	// ErrMTLSNotImplemented is returned when the mTLS authentication mode is configured but not yet supported.
	ErrMTLSNotImplemented = errors.New("mTLS auth mode is not yet implemented")
	// ErrUnknownAuthMode is returned when an unrecognized schema authentication mode is provided.
	ErrUnknownAuthMode = errors.New("unknown auth mode")
	// ErrStartHeightUnset is returned in tokens mode when indexer.start_height is not set: without
	// it a restart cannot tell whether the first height was ever stored.
	ErrStartHeightUnset = errors.New("indexer.start_height must be set in tokens mode")
	// ErrRetentionBelowDispatch is returned in tokens mode when the pruner retains fewer heights than
	// dispatch can store above an unstored one, so a restart could take a never-stored height for a
	// pruned one.
	ErrRetentionBelowDispatch = errors.New("pruner.max_blocks must cover the heights dispatched ahead in tokens mode")
	// ErrDevBuildInTokensMode is returned when tokens mode starts on a build without a version: every
	// block attestation names the generator version that made it.
	ErrDevBuildInTokensMode = errors.New("tokens mode needs a build with a version injected")
	// ErrIdentityKeyType is returned when tokens mode starts with a node identity whose key is not
	// secp256k1: a block attestation carries an ES256K signature, which only that key type makes.
	ErrIdentityKeyType = errors.New("tokens mode needs a secp256k1 node identity")
	// ErrReorgStopped is returned when a processor set to stop on reorgs detects one. Tokens mode
	// stops instead of rolling back: it dispatches finalized heights only, and DefraDB refuses to
	// re-add a soft-deleted document ID, so a rolled-back height whose documents come back unchanged
	// could not be stored again.
	ErrReorgStopped = errors.New("reorg detected; indexing stopped instead of rolling back")
	// ErrHeightStuck is returned when a processor that retries failed heights in place gives up on
	// one. A restart resumes at that height.
	ErrHeightStuck = errors.New("height kept failing; indexing stopped")

	// errIndexingStopped is the cancel cause used when StopIndexing initiates a
	// clean shutdown of the indexing loop; runConcurrentIndexing maps it to a
	// nil error so a clean stop does not surface as a failure.
	errIndexingStopped = errors.New("indexing stopped")
)

const (
	// ShortDelayTime is a short delay duration used in various places to give time for operations to complete.
	ShortDelayTime = 500 * time.Millisecond // Give the server time to start.
	// DefaultBlocksToIndexAtOnce is the default number of blocks to index concurrently.
	DefaultBlocksToIndexAtOnce = 10
	// DefaultRetryAttempts is the default number of retry attempts for failed operations.
	DefaultRetryAttempts = 3
	// DefaultRetryDelay is the default delay between retry attempts.
	DefaultRetryDelay = 10 * time.Second
	// DefaultSchemaWaitTimeout is the timeout for waiting for the schema to be applied.
	DefaultSchemaWaitTimeout = 15 * time.Second
	// DefaultDefraReadyTimeout is the timeout for waiting for DefraDB to become ready.
	DefaultDefraReadyTimeout = 30 * time.Second
	// DefaultBlockOffset is the number of blocks behind the latest block to process.
	// This prevents "transaction type not supported" errors from very recent blocks.
	DefaultBlockOffset = 3
	// DefaultWorkersAhead is the number of blocks ahead of the last committed block that the processor will allow itself to get before throttling dispatch.
	DefaultWorkersAhead = 2
	// IndexingStopTimeout bounds how long StopIndexing waits for the block
	// processor to drain before closing resources anyway.
	IndexingStopTimeout = 30 * time.Second
	// IndexingStartStopTimeout bounds how long StopIndexing waits for an
	// in-flight StartIndexing to settle before tearing down anyway.
	IndexingStartStopTimeout = 30 * time.Second
	// ChainHeadPollInterval is how often the chain head is read for the lag metric.
	ChainHeadPollInterval = 30 * time.Second
)

// var requiredPeers = []string{} // Here, we can consider adding any "big peers" we need - these requiredPeers can be used as a quick start point to speed up the peer discovery process.

// defaultListenAddress is the default P2P listen address for the embedded DefraDB node.
const defaultListenAddress string = "/ip4/127.0.0.1/tcp/9171"

// ChainIndexer is the main indexer that processes blockchain blocks.
type ChainIndexer struct {
	cfg                       *config.Config
	factories                 chains.ChainFactories // Chain factories injected by the per-chain main; never a registry lookup.
	fetcher                   chains.Fetcher
	converter                 chains.Converter
	blockHandler              *defra.BlockHandler
	shouldIndex               bool
	isStarted                 bool
	hasIndexedAtLeastOneBlock bool
	defraNode                 *node.Node              // Embedded DefraDB node (nil if using external)
	networkHandler            *defradb.NetworkHandler // P2P network handler (nil if using external)
	healthServer              *server.HealthServer
	pruner                    *pruner.Pruner              // Document pruner for removing old blocks.
	snapshotter               *snapshot.Snapshotter       // Snapshot exporter for archiving blocks.
	serviceMetrics            *serviceMetrics             // OTel bridge for pruner and snapshotter cycle telemetry.
	docIDTracker              defra.DocIDTrackerInterface // Prune-queue tracker; set only when the pruner is enabled, and used by the block handler to track stored docIDs (queue entries are intentionally retained across rollbacks so the pruner can purge the soft-deleted docs).
	currentBlock              int64
	chainHead                 atomic.Int64
	lastProcessedTime         time.Time
	lastReorgBlock            int64                   // Detection height of the last reorg; guarded by mutex.
	lastReorgDepth            int64                   // Depth of the last reorg; guarded by mutex.
	reorgDetected             bool                    // True once a reorg has been detected in this process; guarded by mutex.
	indexingCancel            context.CancelCauseFunc // Cancel for the indexing loop; nil unless concurrent indexing is running.
	indexingDone              chan struct{}           // Closed when the indexing loop has fully exited; guarded by mutex.
	startInProgress           bool                    // True while StartIndexing is in its init phase (pre-handoff); guarded by mutex.
	startDone                 chan struct{}           // Closed when StartIndexing settles (returns, or hands off to the drainable indexing loop); guarded by mutex.
	initCancel                context.CancelCauseFunc // Cancels the init context of an in-flight StartIndexing; guarded by mutex, nil when no init is running.
	stopMu                    sync.Mutex              // Serializes StopIndexing bodies: the error guard's Stop and an external Stop must never teardown concurrently.
	mutex                     sync.RWMutex
}

// IsStarted returns true if the indexer has been started.
func (i *ChainIndexer) IsStarted() bool {
	i.mutex.RLock()
	defer i.mutex.RUnlock()
	return i.isStarted
}

// HasIndexedAtLeastOneBlock returns true if at least one block has been indexed.
func (i *ChainIndexer) HasIndexedAtLeastOneBlock() bool {
	i.mutex.RLock()
	defer i.mutex.RUnlock()
	return i.hasIndexedAtLeastOneBlock
}

// GetDefraDBPort returns the port of the embedded DefraDB node, or -1 if using external DefraDB.
func (i *ChainIndexer) GetDefraDBPort() int {
	i.mutex.RLock()
	defer i.mutex.RUnlock()
	if i.defraNode == nil {
		return -1
	}
	return defra.GetPort(i.defraNode)
}

// gaugeState returns the started flag, committed height and chain head.
func (i *ChainIndexer) gaugeState() (started bool, height, head int64) {
	i.mutex.RLock()
	defer i.mutex.RUnlock()
	return i.isStarted, i.currentBlock, i.chainHead.Load()
}

// observeHeight reports OTel metrics of the highest block committed in order.
func (i *ChainIndexer) observeHeight(_ context.Context, o metric.Int64Observer) error {
	if started, height, _ := i.gaugeState(); started && height > 0 {
		o.Observe(height)
	}
	return nil
}

// observeChainHead reports OTel metrics of the latest block number seen on the RPC node.
func (i *ChainIndexer) observeChainHead(_ context.Context, o metric.Int64Observer) error {
	if started, _, head := i.gaugeState(); started && head > 0 {
		o.Observe(head)
	}
	return nil
}

// observeLag reports OTel metrics of the blocks between the chain head and the committed height.
func (i *ChainIndexer) observeLag(_ context.Context, o metric.Int64Observer) error {
	if started, height, head := i.gaugeState(); started && height > 0 && head > 0 {
		o.Observe(max(head-height, 0))
	}
	return nil
}

// observePeers reports OTel metrics of the number of unique connected peers.
func (i *ChainIndexer) observePeers(ctx context.Context, o metric.Int64Observer) error {
	i.mutex.RLock()
	defer i.mutex.RUnlock()
	// Not indexing, or P2P disabled or unavailable: report no value rather than 0.
	if !i.isStarted || i.defraNode == nil || i.networkHandler == nil || !i.networkHandler.IsNetworkActive() {
		return nil
	}
	addrs, err := i.defraNode.DB.ActivePeers(ctx)
	if err != nil {
		return nil //nolint:nilerr // no need to send err to OTEL
	}
	peers, _ := defradb.BootstrapIntoPeers(addrs)
	unique := make(map[string]struct{}, len(peers))
	for _, p := range peers {
		unique[p.ID] = struct{}{}
	}
	o.Observe(int64(len(unique)))
	return nil
}

// GetDefraDBURL returns the API URL of the embedded DefraDB node, or "" when
// using external DefraDB or before the node has started.
//
// The node's own APIURL is the authoritative reachable address: an embedded
// node binds a non-loopback (machine LAN) address with a random port, so the
// bind address cannot be reconstructed from the port alone. The health server
// is initialized with this same value for its connectivity probe.
func (i *ChainIndexer) GetDefraDBURL() string {
	if i.defraNode == nil {
		return ""
	}
	return i.defraNode.APIURL
}

// CreateIndexer creates a new ChainIndexer with the provided configuration and
// the chain factories the caller injects (the per-chain main builds them from
// its adapter package). All factory fields must be set: a partial bundle is a
// configuration error here, not a dispatch failure mid-indexing. In tokens mode
// it also refuses a config without indexer.start_height, or whose
// pruner.max_blocks is below the heights dispatch can run ahead, before any
// startup work.
func CreateIndexer(cfg *config.Config, factories chains.ChainFactories) (*ChainIndexer, error) {
	if cfg == nil {
		return nil, indexerErrors.NewConfigurationError(
			"indexer",
			"CreateIndexer",
			"config is nil",
			"host=nil, port=nil",
			nil,
			indexerErrors.WithMetadata("host", "nil"),
			indexerErrors.WithMetadata("port", "nil"))
	}
	if factories.Fetcher == nil || factories.Converter == nil || factories.Collections == nil {
		return nil, indexerErrors.NewConfigurationError(
			"indexer",
			"CreateIndexer",
			"chain factories incomplete: fetcher, converter, and collections must all be set",
			fmt.Sprintf("fetcher=%t, converter=%t, collections=%t",
				factories.Fetcher != nil, factories.Converter != nil, factories.Collections != nil),
			nil)
	}
	if cfg.Chain.Mode == config.ChainModeTokens {
		if cfg.Indexer.StartHeight == 0 {
			return nil, ErrStartHeightUnset
		}
		if need := int64(cfg.Indexer.ConcurrentBlocks * DefaultWorkersAhead); cfg.Pruner.MaxBlocks < need {
			return nil, fmt.Errorf("%w: max_blocks is %d, need at least %d", ErrRetentionBelowDispatch, cfg.Pruner.MaxBlocks, need)
		}
	}
	meter := otel.Meter("github.com/shinzonetwork/shinzo-generator-client/pkg/indexer")
	i := &ChainIndexer{
		cfg:                       cfg,
		factories:                 factories,
		shouldIndex:               false,
		isStarted:                 false,
		hasIndexedAtLeastOneBlock: false,
		serviceMetrics:            newServiceMetrics(meter),
	}

	_, err := meter.Int64ObservableGauge("shinzo.generator.block.height",
		metric.WithDescription("Highest block committed in order."),
		metric.WithUnit("{block}"),
		metric.WithInt64Callback(i.observeHeight),
	)
	if err != nil {
		otel.Handle(err)
	}
	_, err = meter.Int64ObservableGauge("shinzo.p2p.peers",
		metric.WithDescription("Unique peers connected to the embedded DefraDB node."),
		metric.WithUnit("{peer}"),
		metric.WithInt64Callback(i.observePeers),
	)
	if err != nil {
		otel.Handle(err)
	}
	_, err = meter.Int64ObservableGauge("shinzo.generator.chain.head",
		metric.WithDescription("Latest block number reported by the RPC node."),
		metric.WithUnit("{block}"),
		metric.WithInt64Callback(i.observeChainHead),
	)
	if err != nil {
		otel.Handle(err)
	}
	_, err = meter.Int64ObservableGauge("shinzo.generator.block.lag",
		metric.WithDescription("Blocks between the chain head and the committed height."),
		metric.WithUnit("{block}"),
		metric.WithInt64Callback(i.observeLag),
	)
	if err != nil {
		otel.Handle(err)
	}

	return i, nil
}

// StartIndexing initializes dependencies and starts concurrent block indexing.
func (i *ChainIndexer) StartIndexing(defraStarted bool) (err error) {
	var ctx context.Context
	cfg := i.cfg

	if cfg == nil {
		return fmt.Errorf("configuration is required - use config.LoadConfig() to load configuration")
	}
	if err := checkTokensBuild(cfg.Chain.Mode, config.Version); err != nil {
		return err
	}

	cfg.DefraDB.P2P.BootstrapPeers = append(cfg.DefraDB.P2P.BootstrapPeers, []string{
		// Add any "big peers" here to speed up peer discovery.
	}...)

	logger.Sugar.Infof("Starting Shinzo Network Generator %s", config.Version)

	// Init runs against a stop-cancellable context: initDefra, Connect and
	// resolveStartHeight all honor ctx, so a concurrent StopIndexing aborts a
	// parked RPC promptly instead of leaving init doomed after a timed-out wait.
	initCtx, initCancel := context.WithCancelCause(context.Background())
	defer initCancel(nil)

	// Error guard with abort mapping: a stop-during-init cancellation
	// (errIndexingStopped cause) surfaces as a wrapped context.Canceled —
	// report nil so an aborted start doesn't look like an init failure, and
	// let the stopping StopIndexing own the teardown instead of racing it.
	defer i.finishStart(initCtx, &err)

	// Mark the start as in-flight. Registered after the error guard so LIFO
	// runs the settle defer BEFORE the guard's own StopIndexing on error
	// paths — the guard then never waits on this very start (no deadlock).
	i.beginStart(initCancel)
	defer i.markStartSettled()

	// 1. Create fetcher (no dial yet) + converter from the injected factories
	fetcher, err := i.factories.Fetcher(cfg)
	if err != nil {
		return fmt.Errorf("failed to create fetcher: %w", err)
	}
	i.fetcher = fetcher
	i.converter, err = i.factories.Converter(cfg)
	if err != nil {
		return fmt.Errorf("failed to create converter: %w", err)
	}

	// 2. Log prefix (uses converter only — no RPC needed)
	logger.Sugar.Infof("Indexing chain: %s", i.converter.Collections().Prefix())

	// 3. Connect the fetcher before DefraDB starts, so an RPC endpoint that serves another chain
	// is refused before the generator opens its store.
	if err := i.fetcher.Connect(initCtx); err != nil {
		return fmt.Errorf("failed to connect fetcher for %s %s (chain_id %d): %w",
			cfg.Chain.Name, cfg.Chain.Network, cfg.Chain.ChainID, err)
	}

	// 4. Start DefraDB (uses converter.Collections() + converter.GetCollections())
	ctx, err = i.initDefra(initCtx, cfg, defraStarted)
	if err != nil {
		return err
	}

	// 5. Create block handler (was done in adapter.Init)
	i.blockHandler, err = newBlockHandlerFn(i.defraNode, cfg.Indexer.MaxDocsPerTxn)
	if err != nil {
		return fmt.Errorf("failed to create block handler: %w", err)
	}

	// 6. Resolve start height (uses converter + fetcher, no chain param)
	nextBlockToProcess, err := i.resolveStartHeight(ctx, cfg)
	if err != nil {
		return err
	}

	// Init succeeded: indexing intent is set here, isStarted only flips on
	// once the indexing loop takes over (runConcurrentIndexing).
	i.setLifecycleFlags(true, false)
	logger.Sugar.Info("Starting indexer - will process latest blocks from Geth ", utils.RedactEndpoint(cfg.Geth.NodeURL))

	// 7. Init services (pruner/snapshot/health — now take converter)
	if err := i.initServices(ctx, cfg); err != nil {
		return err
	}

	// 8. Run concurrent indexing
	if cfg.Indexer.ConcurrentBlocks >= 1 && i.defraNode != nil {
		logger.Sugar.Infof("Using concurrent block processing with %d workers", cfg.Indexer.ConcurrentBlocks)
		return i.runConcurrentIndexing(ctx, nextBlockToProcess, cfg)
	}
	return nil
}

// initDefra starts or connects to DefraDB and returns an updated context with identity.
func (i *ChainIndexer) initDefra(ctx context.Context, cfg *config.Config, defraStarted bool) (context.Context, error) {
	if !defraStarted {

		logger.Sugar.Debugf("P2P config: ListenAddr: '%s', BootstrapPeers: %v, Enabled: %t",
			cfg.DefraDB.P2P.ListenAddr, cfg.DefraDB.P2P.BootstrapPeers, cfg.DefraDB.P2P.Enabled)

		var replicationFilter client.ReplicationFilter
		if !cfg.DefraDB.P2P.AcceptIncoming {
			replicationFilter = &indexerReplicationFilter{}
		}

		defraNode, networkHandler, err := defradb.StartDefraInstance(cfg,
			defradb.NewSchemaApplierFromDir(i.converter.Collections()), nil, replicationFilter, i.converter.GetCollections()...)
		if err != nil {
			return ctx, fmt.Errorf("failed to start DefraDB instance: %w", err)
		}
		i.mutex.Lock()
		i.defraNode = defraNode
		i.networkHandler = networkHandler
		i.mutex.Unlock()

		if err := waitForDefraDBFn(ctx, defraNode.APIURL); err != nil {
			return ctx, err
		}

		// Get the identity context for block signing. Tokens mode cannot store a block without
		// signing its attestation, so it does not start without one.
		identityCtx, err := defradb.GetIdentityContext(ctx, cfg)
		if err != nil && cfg.Chain.Mode == config.ChainModeTokens {
			return ctx, fmt.Errorf("get identity context for block attestations: %w", err)
		}
		if id, ok := defracontext.IdentityFrom(identityCtx); ok {
			if err := checkTokensIdentity(cfg.Chain.Mode, id); err != nil {
				return ctx, err
			}
		}
		if err != nil {
			logger.Sugar.Warnf("Failed to get identity context for block signing: %v (block signatures may not work)", err)
		} else {
			ctx = identityCtx
			logger.Sugar.Info("Identity context initialized for block signing")
		}
	} else {
		if err := waitForDefraDBFn(ctx, cfg.DefraDB.URL); err != nil {
			return ctx, err
		}
		if err := defradb.ApplyCollectionSchemasViaHTTP(ctx, cfg.DefraDB.URL, i.converter.Collections()); err != nil {
			return ctx, fmt.Errorf("failed to apply schema to external DefraDB: %w", err)
		}
	}

	if i.defraNode == nil {
		return ctx, fmt.Errorf("defraNode is required - external DefraDB via HTTP is no longer supported")
	}

	return ctx, nil
}

// resolveStartHeight determines the block number to start indexing from.
// Resume is always derived from the DB: the highest visible block comes from
// GetHighestStoredBlockNumber, and soft-deleted orphans are invisible to
// queries, so the DB's highest block sits at the fork point and resume lands
// just above it. The prune queue is purely a prune-tracking structure and is
// never consulted here; it intentionally retains rolled-back orphan heights
// for the pruner's later local purge, so its highest entry would push resume
// above the real DB tip.
//
// In tokens mode it resumes at the lowest unstored height the pruner still keeps:
// at or above start_height and the highest stored height - max_blocks + 1. A
// failed highest-height query stops the start, since reading it as an empty
// store would index stored heights again.
func (i *ChainIndexer) resolveStartHeight(ctx context.Context, cfg *config.Config) (int64, error) {
	configuredHeight := int64(cfg.Indexer.StartHeight)
	var highestExisting int64

	nBlock, err := i.converter.GetHighestStoredBlockNumber(ctx, i.defraNode)
	if err != nil {
		if cfg.Chain.Mode == config.ChainModeTokens && indexerErrors.GetErrorCode(err) != indexerErrors.CodeDocumentNotFound {
			return 0, fmt.Errorf("highest stored block number: %w", err)
		}
		logger.Sugar.Debugf("No existing blocks found in DB: %v", err)
	} else {
		highestExisting = nBlock
	}

	latestBlock, err := i.fetcher.FetchHighestBlockNumber(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get latest block number from RPC: %w", err)
	}
	chainTip := latestBlock
	startBuffer := int64(cfg.Indexer.StartBuffer)

	switch {
	case highestExisting > 0 && cfg.Chain.Mode == config.ChainModeTokens:
		// Only the heights from here up are read, so the list holds at most max_blocks heights
		// whether or not the pruner runs.
		from := max(configuredHeight, highestExisting-cfg.Pruner.MaxBlocks+1)
		stored, err := i.converter.GetStoredBlockNumbers(ctx, i.defraNode, from)
		if err != nil {
			return 0, fmt.Errorf("list stored block numbers: %w", err)
		}
		cfg.Indexer.StartHeight = int(lowestMissing(stored, from))
		logger.Sugar.Infof("Resuming from block %d, the lowest height not stored (highest existing: %d, chain tip: %d)", cfg.Indexer.StartHeight, highestExisting, chainTip)
	case highestExisting > 0:
		resumeFrom := highestExisting + 1
		gap := chainTip - highestExisting
		if gap > startBuffer {
			resumeFrom = chainTip - startBuffer
			logger.Sugar.Infof("Gap of %d blocks, skipping ahead to %d (chain tip: %d)", gap, resumeFrom, chainTip)
		}
		cfg.Indexer.StartHeight = int(resumeFrom)
		logger.Sugar.Infof("Resuming from block %d (highest existing: %d, chain tip: %d)", cfg.Indexer.StartHeight, highestExisting, chainTip)
	case configuredHeight > 0:
		logger.Sugar.Infof("Starting from configured height %d (chain tip: %d)", configuredHeight, chainTip)
	default:
		cfg.Indexer.StartHeight = max(int(chainTip-startBuffer), 0)
		logger.Sugar.Infof("No existing blocks, starting from %d (chain tip: %d)", cfg.Indexer.StartHeight, chainTip)
	}

	return int64(cfg.Indexer.StartHeight), nil
}

// checkTokensBuild refuses tokens mode on a build whose version is config.DevVersion.
func checkTokensBuild(mode, version string) error {
	if mode == config.ChainModeTokens && version == config.DevVersion {
		return ErrDevBuildInTokensMode
	}
	return nil
}

// checkTokensIdentity refuses tokens mode with a node identity whose key is not secp256k1.
func checkTokensIdentity(mode string, id identity.Identity) error {
	if keyType := id.PublicKey().Type(); mode == config.ChainModeTokens && keyType != crypto.KeyTypeSecp256k1 {
		return fmt.Errorf("%w: got %s", ErrIdentityKeyType, keyType)
	}
	return nil
}

// lowestMissing returns the lowest height at or above from that is not in
// stored, which is sorted ascending.
func lowestMissing(stored []int64, from int64) int64 {
	next := from
	for _, height := range stored {
		if height == next {
			next++
		} else if height > next {
			break
		}
	}
	return next
}

// newSchemaAuthenticator builds the authenticator for the schema endpoint and
// warns when token auth is fail-closed with zero API keys configured.
func newSchemaAuthenticator(cfg *config.Config) (server.Authenticator, error) {
	auth, err := newAuthenticator(cfg.Indexer.SchemaAuthMode, cfg.Indexer.SchemaAPIKeys)
	if err != nil {
		return nil, fmt.Errorf("schema auth configuration error: %w", err)
	}
	if (cfg.Indexer.SchemaAuthMode == constants.SchemaAuthModeToken || cfg.Indexer.SchemaAuthMode == "") && len(cfg.Indexer.SchemaAPIKeys) == 0 {
		logger.Sugar.Warn("schema auth is fail-closed with zero API keys configured — " +
			"all schema requests will return 503. Set SCHEMA_API_KEYS env var (comma-separated) " +
			"or set SCHEMA_AUTH_MODE=none to disable token auth")
	}
	return auth, nil
}

// initServices starts the health server, pruner, and snapshotter if configured.
func (i *ChainIndexer) initServices(ctx context.Context, cfg *config.Config) error {
	// The balances endpoint signs on a request's context, which carries no identity, so the block
	// handler keeps the node's.
	if id, ok := defracontext.IdentityFrom(ctx); ok {
		i.blockHandler.SetNodeIdentity(id)
	}
	if cfg.Indexer.HealthServerPort > 0 {
		if err := i.initHealthServer(cfg); err != nil {
			return err
		}
	}

	if cfg.Pruner.Enabled && i.defraNode != nil {
		i.pruner = pruner.NewPruner(&cfg.Pruner, i.defraNode, i.converter)
		pruneQueue := pruner.NewIndexerQueue()
		// Binds the queue to its file before anything tracks into it. Save is a no-op until this
		// runs, so without it the queue is never written and never survives a restart.
		queueFilePath := filepath.Join(cfg.DefraDB.Store.Path, "prune_queue.gob")
		restored, err := pruneQueue.LoadFromFile(queueFilePath)
		if err != nil {
			logger.Sugar.Warnf("Failed to load prune queue from disk: %v", err)
		} else if restored > 0 {
			logger.Sugar.Infof("Restored %d entries from prune queue file", restored)
		}
		i.pruner.SetQueue(pruneQueue)
		i.docIDTracker = &indexerQueueTracker{
			queue:       pruneQueue,
			collections: i.converter.Collections(),
		}
		i.blockHandler.SetDocIDTracker(i.docIDTracker)
		logger.Sugar.Infof("Prune queue ready (queue=%d, max_blocks=%d)", pruneQueue.Len(), cfg.Pruner.MaxBlocks)
		if i.serviceMetrics != nil {
			i.pruner.SetCycleObserver(i.serviceMetrics.observePrunerCycle)
		}
		if err := i.pruner.Start(ctx); err != nil {
			logger.Sugar.Warnf("Failed to start pruner: %v", err)
		}
	}

	if cfg.Snapshot.Enabled && i.defraNode != nil {
		i.snapshotter = snapshot.New(&cfg.Snapshot, i.defraNode, i.converter)
		if i.serviceMetrics != nil {
			i.snapshotter.SetCycleObserver(i.serviceMetrics.observeSnapshotCycle)
		}
		if err := i.snapshotter.Start(ctx); err != nil {
			logger.Sugar.Warnf("Failed to start snapshotter: %v", err)
		}
		if i.healthServer != nil {
			i.healthServer.SetSnapshotter(i.snapshotter)
		}
	}

	return nil
}

// initHealthServer creates and starts the health server with schema and hub endpoints configured.
func (i *ChainIndexer) initHealthServer(cfg *config.Config) error {
	// The configured address is rewritten before the API binds, so probe the bound address.
	var healthDefraURL string
	if i.defraNode != nil {
		healthDefraURL = i.defraNode.APIURL
	}
	i.healthServer = server.NewHealthServer(cfg.Indexer.HealthServerPort, i, healthDefraURL)
	if i.defraNode != nil {
		i.healthServer.SetDefraNode(i.defraNode)
	}
	if cfg.Chain.Hub != "" {
		i.healthServer.SetShinzoHubRESTBase(server.ShinzoHubAPIURL(cfg.Chain.Hub, server.ShinzoHubProtoAPIPort))
	}

	auth, err := newSchemaAuthenticator(cfg)
	if err != nil {
		return err
	}
	prefix := i.converter.Collections().Prefix()
	sdl, err := i.converter.GetSchema()
	if err != nil {
		return fmt.Errorf("load schema for chain %s: %w", prefix, err)
	}
	if err := i.healthServer.EnableSchemaEndpoint(sdl, i.converter.Collections(), auth); err != nil {
		return fmt.Errorf("enable schema endpoint: %w", err)
	}
	if i.defraNode != nil && cfg.Chain.Mode == config.ChainModeTokens {
		i.healthServer.EnableDocumentsEndpoint(func(ctx context.Context, from, to int64) (map[string][]string, error) {
			return i.converter.GetDocIDsByBlockRange(ctx, i.defraNode, from, to)
		}, func(ctx context.Context) (int64, error) {
			return i.converter.GetLowestStoredBlockNumber(ctx, i.defraNode)
		}, auth)
	}
	if prover, ok := i.fetcher.(chains.StateProver); ok && cfg.Chain.Mode == config.ChainModeTokens {
		if cfg.Indexer.SchemaAuthMode == constants.SchemaAuthModeNone {
			logger.Sugar.Warn("The state endpoint is off: schema auth mode is none, and a state request calls the RPC endpoint")
		} else {
			i.healthServer.EnableStateEndpoint(prover.ProveState, auth)
		}
	}
	if reader, ok := i.fetcher.(chains.BalanceReader); ok && cfg.Chain.Mode == config.ChainModeTokens {
		if cfg.Indexer.SchemaAuthMode == constants.SchemaAuthModeNone {
			logger.Sugar.Warn("The balances endpoint is off: schema auth mode is none, and a balances request calls the node")
		} else {
			i.healthServer.EnableBalancesEndpoint(reader.ReadBalances, i.blockHandler.SignStatement, auth)
		}
	}
	go func() {
		if err := i.healthServer.Start(); err != nil {
			logger.Sugar.Errorf("Health server failed: %v", err)
		}
	}()
	if cfg.Indexer.OpenBrowserOnStart {
		go func() {
			time.Sleep(ShortDelayTime)
			openBrowser(fmt.Sprintf("http://localhost:%d/health", cfg.Indexer.HealthServerPort))
			logger.Sugar.Infof("Opened health page in browser")
		}()
	}
	return nil
}

// runConcurrentIndexing runs the indexer with concurrent block processing.
// The context is wrapped with a cancel cause so StopIndexing can trigger a
// clean shutdown (surfaced as a nil error) while external context
// cancellation still propagates as context.Canceled.
func (i *ChainIndexer) runConcurrentIndexing(
	ctx context.Context,
	startBlock int64,
	cfg *config.Config,
) error {
	i.setLifecycleFlags(true, true)

	ctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	i.mutex.Lock()
	i.indexingCancel = cancel
	i.indexingDone = done
	i.mutex.Unlock()
	defer func() {
		cancel(nil)
		close(done)
		i.mutex.Lock()
		i.indexingCancel = nil
		i.indexingDone = nil
		i.mutex.Unlock()
	}()

	// Init is complete and indexingCancel is already registered: from here
	// the indexing drain in StopIndexing owns shutdown, so release any
	// StopIndexing parked in waitStartSettled.
	i.markStartSettled()

	// A stop that arrived during init cancelled the init context, which this
	// context derives from: bail before constructing a processor that would
	// exit immediately anyway.
	if errors.Is(context.Cause(ctx), errIndexingStopped) {
		return nil
	}

	roller, err := defra.NewReorgRoller(i.defraNode, i.converter)
	if err != nil {
		return fmt.Errorf("create reorg roller: %w", err)
	}

	processor := NewConcurrentBlockProcessor(
		i.fetcher,
		i.converter,
		i.blockHandler,
		roller,
		cfg.Indexer.ConcurrentBlocks,
		cfg.Indexer.BlocksPerMinute,
	)
	if cfg.Chain.Mode == config.ChainModeTokens {
		processor.DispatchFinalizedOnly(time.Duration(cfg.Chain.FinalizedPollIntervalMs) * time.Millisecond)
		processor.RetryFailedHeights()
		processor.StopOnReorg()
	}
	processor.OnReorg(i.recordReorg)

	headCtx, stopHead := context.WithCancel(ctx)
	var headWg sync.WaitGroup
	headWg.Go(func() { i.pollChainHead(headCtx, i.fetcher) })
	defer func() {
		stopHead()
		headWg.Wait()
	}()

	err = processor.ProcessBlocks(ctx, startBlock, func(blockNum int64) {
		i.updateBlockInfo(blockNum)
		i.mutex.Lock()
		i.hasIndexedAtLeastOneBlock = true
		i.mutex.Unlock()
	})
	if errors.Is(context.Cause(ctx), errIndexingStopped) {
		return nil
	}
	return err
}

// pollChainHead stores the chain head every ChainHeadPollInterval until ctx is
// done. A failed read stores 0, so head and lag are not reported from stale data.
func (i *ChainIndexer) pollChainHead(ctx context.Context, fetcher chains.Fetcher) {
	ticker := time.NewTicker(ChainHeadPollInterval)
	defer ticker.Stop()
	for {
		head, err := fetcher.FetchHighestBlockNumber(ctx)
		if err != nil {
			head = 0
		}
		i.chainHead.Store(head)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// beginStart marks a StartIndexing as in-flight by setting the flag, creating
// the settle channel and storing the init cancel handle, all guarded by
// i.mutex.
func (i *ChainIndexer) beginStart(initCancel context.CancelCauseFunc) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	i.startInProgress = true
	i.startDone = make(chan struct{})
	i.initCancel = initCancel
}

// markStartSettled signals that StartIndexing is no longer in its init
// phase: it has either returned or (once runConcurrentIndexing registered
// the indexing drain) handed shutdown ownership to StopIndexing's drain.
// Swap-under-mutex close makes repeated calls no-ops, so the channel is
// closed exactly once regardless of which site runs first. The stored
// init cancel is dropped without calling it: at handoff the indexing loop's
// context derives from the init context, so cancelling here would kill the
// freshly started loop — StartIndexing's own defer releases it on return.
func (i *ChainIndexer) markStartSettled() {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	if i.startDone != nil {
		close(i.startDone)
		i.startDone = nil
	}
	i.startInProgress = false
	i.initCancel = nil
}

// finishStart is StartIndexing's exit guard. A start aborted by a concurrent
// StopIndexing fails its init calls with an abort artifact — the cancellation
// can surface either as a wrapped context.Canceled (ctx.Err() returns) or as
// the errIndexingStopped cause itself (net/http propagates the context cause
// on request cancellation) — while the context cause is errIndexingStopped.
// That combination is reported as nil (a stopped start is not an init
// failure) and the teardown is left to the already-running StopIndexing
// instead of starting a second concurrent one. Genuine init failures still
// tear down residual state via StopIndexing.
func (i *ChainIndexer) finishStart(initCtx context.Context, errp *error) {
	if *errp == nil {
		return
	}
	if errors.Is(context.Cause(initCtx), errIndexingStopped) &&
		(errors.Is(*errp, context.Canceled) || errors.Is(*errp, errIndexingStopped)) {
		*errp = nil
		return
	}
	// teardown must not inherit initCtx: by the time a genuine init failure
	// reaches this guard the context may already be cancelled, and shutdown
	// operations must not be aborted by it.
	i.StopIndexing() //nolint:contextcheck // teardown needs a fresh context; initCtx is cancelled on the error path
}

// waitStartSettled blocks until an in-flight StartIndexing has settled
// (returned, or handed off to the drainable indexing loop), bounded by
// IndexingStartStopTimeout. It never holds i.mutex while waiting.
func (i *ChainIndexer) waitStartSettled() {
	i.mutex.Lock()
	inProgress, startDone := i.startInProgress, i.startDone
	i.mutex.Unlock()
	if !inProgress || startDone == nil {
		return
	}
	select {
	case <-startDone:
	case <-time.After(IndexingStartStopTimeout):
		logger.Sugar.Warn("StartIndexing still running; tearing down anyway")
	}
}

// StopIndexing halts the indexer and cleanly shuts down all subsystems.
// Calls are serialized by stopMu so the error guard's Stop and an external
// Stop — which can wake at the same moment when a parked start settles —
// never run teardown concurrently.
func (i *ChainIndexer) StopIndexing() {
	i.stopMu.Lock()
	defer i.stopMu.Unlock()

	// Abort an in-flight StartIndexing first: init calls honor the init
	// context, so a parked RPC returns promptly and the start settles instead
	// of this wait having to ride out the full timeout on a hung endpoint.
	i.mutex.Lock()
	initCancel := i.initCancel
	i.mutex.Unlock()
	if initCancel != nil {
		initCancel(errIndexingStopped)
	}

	// Wait for the aborted/in-flight StartIndexing to settle (return, or hand
	// off to the indexing loop) before touching anything it may be assigning
	// or using mid-init (fetcher, defraNode) — bounded by
	// IndexingStartStopTimeout.
	i.waitStartSettled()

	// Drain the indexing loop before any subsystem teardown: cancel the
	// indexing context and wait for the block processor (workers + signers)
	// to exit so nothing is mid-query when the fetcher/defra node close.
	i.mutex.Lock()
	cancel := i.indexingCancel
	done := i.indexingDone
	i.mutex.Unlock()

	if cancel != nil {
		cancel(errIndexingStopped)
		select {
		case <-done:
		case <-time.After(IndexingStopTimeout):
			logger.Sugar.Warn("block processor stop timed out; closing resources anyway")
		}
	}

	i.teardownSubsystems()
}

// teardownSubsystems closes and nils every owned subsystem. All steps are
// nil-checked, so a repeated serialized Stop is a benign no-op, and a
// mid-init abort still releases each component already assigned.
func (i *ChainIndexer) teardownSubsystems() {
	i.setLifecycleFlags(false, false)

	// Stop snapshotter before pruner (capture data before it's pruned)
	if i.snapshotter != nil {
		i.snapshotter.Stop()
		i.snapshotter = nil
	}

	// Stop pruner
	if i.pruner != nil {
		i.pruner.Stop()
		i.pruner = nil
	}

	// Stop health server
	if i.healthServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), DefaultRetryDelay)
		defer cancel()
		_ = i.healthServer.Stop(ctx)
	}

	// Close fetcher (closes RPC client)
	if i.fetcher != nil {
		_ = i.fetcher.Close()
		i.fetcher = nil
	}

	// Detach the node and network handler before closing them, so metric callbacks
	// wont access stopped instances.
	i.mutex.Lock()
	networkHandler, defraNode := i.networkHandler, i.defraNode
	i.networkHandler, i.defraNode = nil, nil
	i.mutex.Unlock()

	// Stop P2P network handler before closing the node
	if networkHandler != nil {
		ctx, cancel := context.WithTimeout(context.Background(), DefaultRetryDelay)
		defer cancel()
		_ = networkHandler.StopNetwork(&ctx)
	}

	// Close embedded DefraDB node if it exists
	if defraNode != nil {
		_ = defraNode.Close(context.Background())
	}
}

// IsHealthy returns true if the indexer is running and has processed blocks recently.
func (i *ChainIndexer) IsHealthy() bool {
	i.mutex.RLock()
	defer i.mutex.RUnlock()

	// Consider healthy if started and processed at least one block recently
	if !i.isStarted {
		return false
	}

	// If we've never processed a block, we're still healthy (starting up)
	if i.lastProcessedTime.IsZero() {
		return true
	}

	// Consider unhealthy if no blocks processed in last 10 minutes
	return time.Since(i.lastProcessedTime) < 10*time.Minute
}

// GetCurrentBlock returns the last processed block number.
func (i *ChainIndexer) GetCurrentBlock() int64 {
	i.mutex.RLock()
	defer i.mutex.RUnlock()
	return i.currentBlock
}

// GetLastProcessedTime returns the time at which the last block was processed.
func (i *ChainIndexer) GetLastProcessedTime() time.Time {
	i.mutex.RLock()
	defer i.mutex.RUnlock()
	return i.lastProcessedTime
}

// recordReorg stores the detection height and depth of the last reorg. It is
// invoked from the processor's collector or caller goroutine, both of which
// already take i.mutex through the onBlockProcessed callback, so no new lock
// ordering is introduced.
func (i *ChainIndexer) recordReorg(detectedAt, depth int64) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	i.lastReorgBlock = detectedAt
	i.lastReorgDepth = depth
	i.reorgDetected = true
}

// GetLastReorg returns the detection height and depth of the last reorg. The
// pair reads atomically under the mutex so block and depth always describe
// the same reorg. occurred is false until the first reorg in this process.
func (i *ChainIndexer) GetLastReorg() (block, depth int64, occurred bool) {
	i.mutex.RLock()
	defer i.mutex.RUnlock()
	return i.lastReorgBlock, i.lastReorgDepth, i.reorgDetected
}

// GetPeerInfo returns DefraDB P2P network information.
func (i *ChainIndexer) GetPeerInfo() (*server.P2PInfo, error) {
	i.mutex.RLock()
	defer i.mutex.RUnlock()

	// If no embedded DefraDB node, return nil.
	if i.defraNode == nil {
		return nil, fmt.Errorf("defra is nil - peer info not available for external DefraDB")
	}

	ctx := context.Background()

	// Use NetworkHandler to determine if P2P is active.
	networkActive := i.networkHandler != nil && i.networkHandler.IsNetworkActive()

	// Get this node's own peer info (listening addresses).
	ownAddresses, err := i.defraNode.DB.PeerInfo(ctx)
	if err != nil {
		return nil, fmt.Errorf("error fetching own peer info: %w", err)
	}
	ownPeers, _ := defradb.BootstrapIntoPeers(ownAddresses)

	var selfInfo *server.PeerInfo
	if len(ownPeers) > 0 {
		// Collect all addresses for our own peer ID.
		var addresses []string
		for _, p := range ownPeers {
			addresses = append(addresses, p.Addresses...)
		}
		selfInfo = &server.PeerInfo{
			ID:        ownPeers[0].ID,
			Addresses: addresses,
			PublicKey: extractPublicKeyFromPeerID(ownPeers[0].ID),
		}
	}

	// Get actually connected peers (may fail if P2P is not initialized).
	activePeerStrings, err := i.defraNode.DB.ActivePeers(ctx)
	if err != nil {
		activePeerStrings = nil // P2P not available, treat as no peers.
	}
	activePeers, _ := defradb.BootstrapIntoPeers(activePeerStrings)

	// Deduplicate peers by ID and merge addresses.
	peerMap := make(map[string]*server.PeerInfo)
	for _, peer := range activePeers {
		if existing, ok := peerMap[peer.ID]; ok {
			existing.Addresses = append(existing.Addresses, peer.Addresses...)
		} else {
			peerMap[peer.ID] = &server.PeerInfo{
				ID:        peer.ID,
				Addresses: peer.Addresses,
				PublicKey: extractPublicKeyFromPeerID(peer.ID),
			}
		}
	}
	serverPeerInfo := make([]server.PeerInfo, 0, len(peerMap))
	for _, p := range peerMap {
		serverPeerInfo = append(serverPeerInfo, *p)
	}

	return &server.P2PInfo{
		Self:     selfInfo,
		PeerInfo: serverPeerInfo,
		Enabled:  networkActive,
	}, nil
}

// extractPublicKeyFromPeerID attempts to extract the public key from a libp2p PeerID.
func extractPublicKeyFromPeerID(peerID string) string {
	// Parse the PeerID string into a libp2p peer.ID
	id, err := peer.Decode(peerID)
	if err != nil {
		logger.Sugar.Warnf("Failed to decode PeerID %s: %v", peerID, err)
		return ""
	}

	// Extract the public key from the PeerID.
	pubKey, err := id.ExtractPublicKey()
	if err != nil {
		logger.Sugar.Warnf("Failed to extract public key from PeerID %s: %v", peerID, err)
		return ""
	}

	// Convert public key to bytes and then to hex string.
	pubKeyBytes, err := pubKey.Raw()
	if err != nil {
		logger.Sugar.Warnf("Failed to get raw bytes from public key: %v", err)
		return ""
	}

	// Return hex-encoded public key.
	return hex.EncodeToString(pubKeyBytes)
}

// updateBlockInfo updates the current block and last processed time.
func (i *ChainIndexer) updateBlockInfo(blockNum int64) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	i.currentBlock = blockNum
	i.lastProcessedTime = time.Now()
}

// setLifecycleFlags updates shouldIndex/isStarted together under the mutex:
// health endpoints read these flags concurrently with start/stop transitions,
// so both the writers and the accessors (IsStarted, HasIndexedAtLeastOneBlock,
// IsHealthy) share i.mutex instead of touching the bare fields.
func (i *ChainIndexer) setLifecycleFlags(shouldIndex, isStarted bool) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	i.shouldIndex = shouldIndex
	i.isStarted = isStarted
}

// execCommand is a variable to allow mocking exec.Command in tests. It is used by openBrowser to launch the default web browser.
var execCommand = exec.Command //nolint:gochecknoglobals // test seam for mocking exec.Command in unit tests

// newBlockHandlerFn is a test seam for mocking defra.NewBlockHandler in StartIndexing error-path tests.
var newBlockHandlerFn = defra.NewBlockHandler //nolint:gochecknoglobals // test seam for mocking defra.NewBlockHandler in unit tests

// waitForDefraDBFn is a test seam for mocking defra.WaitForDefraDB in StartIndexing error-path tests.
var waitForDefraDBFn = defra.WaitForDefraDB //nolint:gochecknoglobals // test seam for mocking defra.WaitForDefraDB in unit tests

// openBrowser opens the specified URL in the default browser.
func openBrowser(url string) {
	var cmd *exec.Cmd

	switch runtime.GOOS {
	case "windows":
		cmd = execCommand("cmd", "/c", "start", url)
	case "darwin":
		cmd = execCommand("open", url)
	default: // linux and others
		cmd = execCommand("xdg-open", url)
	}

	if err := cmd.Start(); err != nil {
		logger.Sugar.Warnf("Failed to open browser: %v", err)
		return
	}
	logger.Sugar.Infof("Opened health page in browser: %s", url)
}

// SignMessages signs a registration message using both DefraDB and P2P keys.
func (i *ChainIndexer) SignMessages(message string) (server.DefraPKRegistration, server.PeerIDRegistration, error) {
	signedMsg, err := signer.SignWithDefraKeys(message, i.defraNode, i.cfg)
	if err != nil {
		return server.DefraPKRegistration{}, server.PeerIDRegistration{}, err
	}

	// Sign with peer ID
	peerSignedMsg, err := signer.SignWithP2PKeys(message, i.defraNode, i.cfg)
	if err != nil {
		return server.DefraPKRegistration{}, server.PeerIDRegistration{}, err
	}

	// Get node and peer public keys from signer helpers.
	nodePubKey, err := i.GetNodePublicKey()
	if err != nil {
		return server.DefraPKRegistration{}, server.PeerIDRegistration{}, fmt.Errorf("failed to get node public key: %w", err)
	}

	peerPubKey, err := i.GetPeerPublicKey()
	if err != nil {
		return server.DefraPKRegistration{}, server.PeerIDRegistration{}, fmt.Errorf("failed to get peer public key: %w", err)
	}

	return server.DefraPKRegistration{
		PublicKey:   nodePubKey,
		SignedPKMsg: signedMsg,
	}, server.PeerIDRegistration{
		PeerID:        peerPubKey,
		SignedPeerMsg: peerSignedMsg,
	}, nil
}

// SignRegistrationMessage signs a registration message using only the DefraDB identity key.
func (i *ChainIndexer) SignRegistrationMessage(message string) (server.DefraPKRegistration, error) {
	signedMsg, err := signer.SignWithDefraKeys(message, i.defraNode, i.cfg)
	if err != nil {
		return server.DefraPKRegistration{}, err
	}

	nodePubKey, err := i.GetNodePublicKey()
	if err != nil {
		return server.DefraPKRegistration{}, fmt.Errorf("failed to get node public key: %w", err)
	}

	return server.DefraPKRegistration{
		PublicKey:   nodePubKey,
		SignedPKMsg: signedMsg,
	}, nil
}

// GetSourceChainInfo returns the source chain this generator registers on
// ShinzoHub: the configured chain name lowercased and the configured chain
// ID. Nothing is inferred from chain.adapter or chain.network; a non-EVM
// chain registers with ID 0 by leaving chain_id unset.
func (i *ChainIndexer) GetSourceChainInfo() (string, uint64) {
	if i == nil || i.cfg == nil {
		return "", 0
	}

	return strings.ToLower(strings.TrimSpace(i.cfg.Chain.Name)), i.cfg.Chain.ChainID
}

// GetNodePublicKey returns the DefraDB node's public key as a hex string.
func (i *ChainIndexer) GetNodePublicKey() (string, error) {
	return signer.GetDefraPublicKey(i.defraNode, i.cfg)
}

// GetPeerPublicKey returns the P2P peer's public key as a hex string.
func (i *ChainIndexer) GetPeerPublicKey() (string, error) {
	return signer.GetP2PPublicKey(i.defraNode, i.cfg)
}

// GetPrunerMetrics returns the current pruner metrics, or nil if pruner is not enabled.
func (i *ChainIndexer) GetPrunerMetrics() *pruner.Metrics {
	if i.pruner == nil {
		return nil
	}
	metrics := i.pruner.GetMetrics()
	return &metrics
}

// newAuthenticator constructs an Authenticator based on the configured auth mode.
func newAuthenticator(mode string, keys []string) (server.Authenticator, error) {
	switch mode {
	case constants.SchemaAuthModeNone:
		return server.NoOpAuthenticator{}, nil
	case constants.SchemaAuthModeToken, "":
		return server.NewBearerAuthenticator(keys), nil
	case constants.SchemaAuthModeMTLS:
		return nil, ErrMTLSNotImplemented
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownAuthMode, mode)
	}
}

// indexerQueueTracker adapts pruner's IndexerQueue to the local DocIDTrackerInterface.
type indexerQueueTracker struct {
	queue       *pruner.IndexerQueue
	collections chains.Collections
}

func (t *indexerQueueTracker) TrackBlock(_ context.Context, blockNumber int64, result *defra.BlockCreationResult) error {
	return t.queue.TrackBlockDocIDs(blockNumber, result.BlockID, result.OtherDocIDs, result.BlockSignatureID)
}
