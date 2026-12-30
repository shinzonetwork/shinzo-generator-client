package pruner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	pkgerrors "github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/node"
)

// ErrNoBlocks indicates that the query succeeded but no blocks were found.
var ErrNoBlocks = errors.New("no blocks found")

// ErrNoValidBlocks indicates that block documents exist in the store but none
// have a valid, parseable block number field (data corruption). Unlike
// ErrNoBlocks, this is a hard error — pruning cannot safely proceed when the
// block range is uncomputable.
var ErrNoValidBlocks = errors.New("blocks exist but none have a valid block number")

// errPruneStopped ends a batched prune early when the pruner is stopping.
var errPruneStopped = errors.New("prune stopped before the range was finished")

// defaultPruneBatchBlocks sizes range prune batches when MaxBlocksPerCycle is unset.
const defaultPruneBatchBlocks = 50

// sweepPageDocs bounds how many docIDs the retention sweep holds at once.
const sweepPageDocs = 5000

// Pruner handles periodic removal of old blockchain documents from DefraDB.
// It supports two queue types:
//   - IndexerQueue: for indexers that track docIDs at creation time
//   - EventQueue: for hosts that track docIDs from P2P replication events
//
// When no queue is set or the queue is underfilled, falls back to filter-based pruning.
type Pruner struct {
	cfg                *config.PrunerConfig
	defraNode          *node.Node
	converter          chains.Converter
	blockCollection    string
	blockSigCollection string
	queue              Queue
	stopChan           chan struct{}
	wg                 sync.WaitGroup
	mu                 sync.RWMutex

	// startupCleanupDone flips once the loop's startup cleanup first
	// succeeds. Owned by the loop goroutine (tests run it sequentially), so
	// it needs no lock of its own; see loopCycle for why it must gate the
	// counted drain.
	startupCleanupDone bool

	// Metrics
	lastPruneTime      time.Time
	totalBlocksPruned  int64
	totalDocsPruned    int64
	totalInvalidDocs   int64
	totalCycleFailures int64
	isRunning          bool

	// cycleObserver, when set, is fired after every completed prune cycle
	// with the cycle's raw facts. Guarded by mu. Bench aggregation stays out
	// of the package: the consumer decides which cycles count as work and
	// how the durations roll up.
	cycleObserver func(CycleEvent)
}

// Metrics holds pruning statistics.
type Metrics struct {
	Enabled           bool      `json:"enabled"`
	IsRunning         bool      `json:"is_running"`
	LastPruneTime     time.Time `json:"last_prune_time"`
	TotalBlocksPruned int64     `json:"total_blocks_pruned"`
	TotalDocsPruned   int64     `json:"total_docs_pruned"`
	// ParkedDocs is the docIDs currently parked for a purge retry, not a
	// lifetime total: it can fall back to zero when a retry succeeds.
	ParkedDocs int64 `json:"parked_docs"`
	// TotalInvalidDocs counts malformed docID encounters across purge
	// attempts; a docID retried and still invalid counts again. Pre-loop
	// retries during Start are included even though they emit no CycleEvent,
	// so this total can exceed the summed event invalid counts after a restart.
	TotalInvalidDocs int64 `json:"total_invalid_docs"`
	// TotalCycleFailures counts completed prune cycles whose timed operation
	// returned an error.
	TotalCycleFailures int64 `json:"total_cycle_failures"`
}

// NewPruner creates a new Pruner instance.
// The converter provides block-range queries and collection names.
func NewPruner(cfg *config.PrunerConfig, defraNode *node.Node, converter chains.Converter) *Pruner {
	p := &Pruner{
		cfg:       cfg,
		defraNode: defraNode,
		converter: converter,
		stopChan:  make(chan struct{}),
	}
	if converter != nil {
		cols := converter.Collections()
		p.blockCollection = cols.BlockCollection()
		p.blockSigCollection = cols.BlockSignatureCollection()
	}
	return p
}

// SetQueue sets the queue implementation for queue-based pruning.
func (p *Pruner) SetQueue(queue Queue) {
	p.queue = queue
}

// CycleEvent reports one completed prune cycle, startup cleanup included:
// the block/doc deltas it produced, the invalid docIDs it encountered, the
// parked inventory after the cycle, and its wall time, plus the error the
// timed operation returned. Raw facts only, so the consumer owns which
// cycles count as work and how the durations aggregate. Consumers must not
// attach the error text as a metric attribute.
type CycleEvent struct {
	Blocks   int64
	Docs     int64
	Invalid  int64
	Parked   int64
	Err      error
	Duration time.Duration
}

// SetCycleObserver registers a callback fired after every completed prune
// cycle, zeros included. It runs on the pruner's loop goroutine and must
// stay cheap. Set it before Start: the loop's startup cleanup is itself a
// prune cycle, and its facts would otherwise be missed.
func (p *Pruner) SetCycleObserver(fn func(CycleEvent)) {
	p.mu.Lock()
	p.cycleObserver = fn
	p.mu.Unlock()
}

// Start begins the pruning loop in a background goroutine.
func (p *Pruner) Start(ctx context.Context) error {
	if !p.cfg.Enabled {
		logger.Sugar.Info("Pruner is disabled")
		return nil
	}

	if p.defraNode == nil {
		logger.Sugar.Warn("Pruner requires embedded DefraDB node, skipping")
		return nil
	}

	p.mu.Lock()
	if p.isRunning {
		p.mu.Unlock()
		return nil
	}
	p.isRunning = true
	p.startupCleanupDone = false
	p.mu.Unlock()

	logger.Sugar.Debugf("Starting pruner (max_blocks=%d, docs_per_block=%d, max_docs=%d, interval=%ds)",
		p.cfg.MaxBlocks, p.cfg.DocsPerBlock, p.cfg.MaxDocs(), p.cfg.IntervalSeconds)

	// The empty-DB stale-entry discard must run here, not inside the loop's
	// startup cleanup: pruneLoop races the indexer's first block stores, so
	// an in-loop empty-DB check could drop a freshly tracked live entry.
	// Before this point nothing has been tracked, so the discard is race-free.
	if p.queue != nil {
		if err := p.discardStaleQueueEntries(ctx); err != nil {
			logger.Sugar.Warnf("Pruner started without stale-entry discard: %v", err)
		}
		// Parked docIDs from a previous run are purged here, before the loop
		// starts: their purge is docID-based and touches nothing the indexer
		// is about to write, so no startup race applies.
		if iq, ok := p.queue.(*IndexerQueue); ok {
			p.retryPendingPurges(ctx, iq)
		}
	}

	p.wg.Add(1)
	go p.pruneLoop(ctx)

	return nil
}

// Stop signals the pruner to stop and waits for it to complete.
func (p *Pruner) Stop() {
	p.mu.Lock()
	if !p.isRunning {
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()

	logger.Sugar.Infof("Pruner stopping, waiting for current operation to finish...")
	close(p.stopChan)
	p.wg.Wait()

	// Save queue to disk for fast restart
	if p.queue != nil {
		queueLen := p.queue.Len()
		logger.Sugar.Infof("Saving prune queue to disk (%d entries)...", queueLen)
		if err := p.queue.Save(); err != nil {
			logger.Sugar.Errorf("Failed to save prune queue: %v", err)
		} else {
			logger.Sugar.Infof("Prune queue saved successfully")
		}
	}

	p.mu.Lock()
	p.isRunning = false
	p.mu.Unlock()

	logger.Sugar.Info("Pruner stopped")
}

// GetMetrics returns current pruning statistics.
func (p *Pruner) GetMetrics() Metrics {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var parkedDocs int64
	if iq, ok := p.queue.(*IndexerQueue); ok {
		parkedDocs = int64(iq.PendingCount())
	}

	return Metrics{
		Enabled:            p.cfg.Enabled,
		IsRunning:          p.isRunning,
		LastPruneTime:      p.lastPruneTime,
		TotalBlocksPruned:  p.totalBlocksPruned,
		TotalDocsPruned:    p.totalDocsPruned,
		ParkedDocs:         parkedDocs,
		TotalInvalidDocs:   p.totalInvalidDocs,
		TotalCycleFailures: p.totalCycleFailures,
	}
}

// pruneLoop runs the periodic pruning check.
func (p *Pruner) pruneLoop(ctx context.Context) {
	defer p.wg.Done()

	// The first cycle runs immediately rather than waiting a full interval.
	if err := p.loopCycle(ctx); err != nil {
		logger.Sugar.Errorf("Prune cycle failed: %v", err)
	}

	ticker := time.NewTicker(time.Duration(p.cfg.IntervalSeconds) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-p.stopChan:
			return
		case <-ticker.C:
			if err := p.loopCycle(ctx); err != nil {
				logger.Sugar.Errorf("Prune cycle failed: %v", err)
			}
		}
	}
}

// loopCycle runs the startup cleanup until it first succeeds, then switches
// to the regular prune cycles. The counted queue drain must not run before
// the startup cleanup has succeeded once: a startup that failed on a
// transient query error left the entries below the DB's floor in place
// (nothing is drained on a failed range query), and the oldest-first queue
// drain would purge and count blocks that an earlier run already deleted and
// counted. The flag gates that out: the startup cleanup purges below-floor
// docIDs uncounted, and its success proves those entries are gone by the
// time the first counted drain runs. On an empty database the startup
// cleanup returns nil having purged nothing, which is fine: the empty-DB
// stale-entry discard runs in Start before tracking, so a tracked queue
// alongside an empty DB is the Start path's concern, not this gate's.
func (p *Pruner) loopCycle(ctx context.Context) error {
	if !p.startupCleanupDone {
		if err := p.timedCycle(ctx, p.startupCleanup); err != nil {
			return err
		}
		p.startupCleanupDone = true
		return nil
	}
	return p.timedCycle(ctx, p.runPrune)
}

// timedCycle runs one prune operation and reports its raw facts to the
// cycle observer. Every cycle passes through here, startup cleanup included,
// so the reported duration covers everything the node spends on a prune:
// the block range queries, the docID lookups and the purge itself. Every
// cycle fires, zeros included; deciding that only delete cycles count is
// the consumer's policy, not the package's.
func (p *Pruner) timedCycle(ctx context.Context, run func(context.Context) error) error {
	p.mu.RLock()
	blocksBefore := p.totalBlocksPruned
	docsBefore := p.totalDocsPruned
	invalidBefore := p.totalInvalidDocs
	p.mu.RUnlock()

	start := time.Now()
	err := run(ctx)
	elapsed := time.Since(start)

	p.mu.Lock()
	blocksDelta := p.totalBlocksPruned - blocksBefore
	docsDelta := p.totalDocsPruned - docsBefore
	invalidDelta := p.totalInvalidDocs - invalidBefore
	if err != nil {
		p.totalCycleFailures++
	}
	queue := p.queue
	observer := p.cycleObserver
	p.mu.Unlock()

	var parked int64
	if iq, ok := queue.(*IndexerQueue); ok {
		parked = int64(iq.PendingCount())
	}

	if observer != nil {
		observer(CycleEvent{
			Blocks:   blocksDelta,
			Docs:     docsDelta,
			Invalid:  invalidDelta,
			Parked:   parked,
			Err:      err,
			Duration: elapsed,
		})
	}
	return err
}

// runPrune executes the appropriate pruning strategy based on queue type and state.
func (p *Pruner) runPrune(ctx context.Context) error {
	if p.queue == nil {
		return p.filterBasedPrune(ctx)
	}

	switch q := p.queue.(type) {
	case *IndexerQueue:
		return p.runIndexerQueuePrune(ctx, q)
	default:
		return p.filterBasedPrune(ctx)
	}
}

// runIndexerQueuePrune drains the IndexerQueue and purges by docIDs.
// No P2P pause needed — the indexer has no concurrent P2P replication.
func (p *Pruner) runIndexerQueuePrune(ctx context.Context, q *IndexerQueue) error {
	// The queue is the only record that a document is prunable, so it is written after every cycle
	// rather than only on shutdown. A kill between checkpoints strands whatever the queue holds,
	// including entries still inside the retention target that no cycle has drained yet.
	defer func() {
		if err := q.Save(); err != nil {
			logger.Sugar.Warnf("Failed to checkpoint prune queue: %v", err)
		}
	}()

	// A purge that failed at an earlier drop point parks its docIDs; they are
	// purged here, before any new drop decision of this cycle.
	p.retryPendingPurges(ctx, q)

	blockCount := int64(q.Len())

	if blockCount <= p.cfg.MaxBlocks {
		return p.filterBasedPrune(ctx)
	}

	// Keep more than the retention target when the backlog exceeds what one cycle should delete.
	// The excess is drained over subsequent cycles, which bounds cycle wall time without changing
	// how many blocks are ultimately retained.
	keep := p.cfg.MaxBlocks
	if p.cfg.MaxBlocksPerCycle > 0 && blockCount-keep > p.cfg.MaxBlocksPerCycle {
		keep = blockCount - p.cfg.MaxBlocksPerCycle
	}
	result := q.Drain(int(keep), p.blockCollection, p.blockSigCollection)
	if result == nil {
		return nil
	}

	logger.Sugar.Infof("Pruning %d blocks (queue had %d blocks, keeping %d, target %d, prune_history=%v)",
		result.BlockCount, blockCount, keep, p.cfg.MaxBlocks, p.cfg.PruneHistory)

	err := p.purgeFromDrainResult(ctx, result)
	if err != nil {
		// The entries drained and the counters counted them once, so the
		// blocks must never be counted again; but a purge failure must not
		// silently erase the docID record either. Parking keeps it for the
		// uncounted retry, and the deferred save below makes that durable.
		q.ParkDocIDs(result.DocIDsByCollection)
		logger.Sugar.Warnf("Purge after draining %d blocks failed: %v (%d docIDs parked for uncounted retry)",
			result.BlockCount, err, q.PendingCount())
	}
	return err
}

// purgeFromDrainResult deletes documents from a DrainResult.
// Collections are purged in purgeOrder, block documents last.
// Counters are updated even when the purge fails: the entries drained and
// the blocks were counted exactly once, and the caller parks the failed
// docIDs so the uncounted retry reclaims the documents that are still
// missing, making the recorded count truthful eventually rather than never.
func (p *Pruner) purgeFromDrainResult(ctx context.Context, result *DrainResult) error {
	totalPurged, err := p.purgeByDocIDsByCollection(ctx, result.DocIDsByCollection, false)

	logger.Sugar.Infof("Prune complete: removed %d docs for %d blocks",
		totalPurged, result.BlockCount)
	p.mu.Lock()
	p.totalBlocksPruned += int64(result.BlockCount)
	p.totalDocsPruned += totalPurged
	p.lastPruneTime = time.Now()
	p.mu.Unlock()

	return err
}

// discardStaleQueueEntries drops queue entries that cannot correspond to any
// live document when the DB holds no blocks at all, hard-purging whatever the
// dropped entries still track. It runs synchronously in Start, before the
// loop goroutine and before anything is tracked: once
// tracking exists, a query that observes an empty DB can be stale, because a
// block stored between the query and the discard would be dropped while
// logged as stale. The non-empty path (entries below the DB's lowest block)
// is safe in the loop's startup cleanup, since blocks tracked after startup
// sit above the DB's pre-existing highest block, hence above lowest-1.
//
// The purge deliberately bypasses the counters, so the discard's blocks/docs
// deltas are zero by definition. It is not instrumented through timedCycle:
// the observer contract, which includes running on the loop goroutine, is not
// bent to cover a Start-time step.
func (p *Pruner) discardStaleQueueEntries(ctx context.Context) error {
	iq, ok := p.queue.(*IndexerQueue)
	if !ok {
		return nil
	}

	_, _, err := p.getBlockRange(ctx)
	switch {
	case err == nil:
		// The DB holds blocks; entry age is startupCleanup's job.
		return nil
	case errors.Is(err, ErrNoBlocks):
		// No block document is visible, so nothing the queue tracks can be a
		// live block, and the first Drain would purge and count blocks that
		// were never live. Entries can still name soft-deleted reorg orphans
		// and live non-block leftovers, which the range query cannot see and
		// which only these entries record, so the drain purges them uncounted
		// instead of just dropping. Keeping the entries themselves is not an
		// option: it would let a later Drain count blocks that no range pass
		// ever counted, so a purge failure parks the docIDs instead.
		p.discardAndPurge(ctx, iq, math.MaxInt64, "(DB has no blocks)")
		return nil
	default:
		return fmt.Errorf("check block range for stale queue entries: %w", err)
	}
}

// discardAndPurge drops queue entries at or below upTo and hard-purges the
// documents they reference, then checkpoints the queue file when anything was
// dropped. The purge deliberately bypasses the counters: the range pass
// already counted the blocks it deleted and would double count the
// overlapping docIDs here, and purgeByDocIDs reports the requested docIDs
// rather than actual deletions, so counting this pass would also inflate the
// metrics for documents that are long gone. What the purge does reclaim is
// what the range query cannot see, because range queries only return
// default-visible documents: soft-deleted reorg orphans whose entries were
// deliberately retained by the rollback, and documents left live by a purge
// that died between collections. The drained entries are the only record of
// those docIDs, so the failure path must not lose the record: a failed purge
// parks the docIDs on the queue for an uncounted retry
// (retryPendingPurges) instead of leaving them stranded forever. Keeping the
// entries themselves is not an alternative, because it would let a later
// Drain purge and count blocks that a range pass already counted, or that
// were never live at all in the empty-DB path. reason names the calling path
// in the log lines. A cancelled context skips the drain: the resulting purge
// would fail the same way, and the entries stay intact for the next run,
// which retries them uncounted.
func (p *Pruner) discardAndPurge(ctx context.Context, iq *IndexerQueue, upTo int64, reason string) {
	if ctx.Err() != nil {
		return
	}

	entries := iq.takeUpTo(upTo)
	if len(entries) == 0 {
		return
	}
	result := iq.buildDrainResult(entries, len(entries), p.blockCollection, p.blockSigCollection)
	totalEntries := result.BlockCount

	uncounted, err := p.purgeByDocIDsByCollection(ctx, result.DocIDsByCollection, false)
	if err != nil {
		// The drained entries are gone, so the parked docIDs are now the
		// only record of what may still need purging. They are persisted
		// with the queue below, so a crash cannot lose them either.
		iq.ParkDocIDs(result.DocIDsByCollection)
		logger.Sugar.Warnf("Uncounted purge of %d dropped queue entries %s failed: %v (%d docIDs parked for uncounted retry)",
			totalEntries, reason, err, iq.PendingCount())
	} else {
		logger.Sugar.Infof("Discarded %d queue entries %s; uncounted purge removed %d docs", totalEntries, reason, uncounted)
	}

	p.saveQueue(iq)
}

// retryPendingPurges purges the docIDs parked by earlier failed purge
// attempts, and parks them back when it fails again. Its purges are uncounted
// by design: parked docIDs belong either to discardAndPurge, whose blocks a
// range pass already counted or that were never live at all, or to a counted
// Drain whose purge failed, whose blocks were counted when the entries
// drained. Counting the retry would hit the same docIDs a second time.
func (p *Pruner) retryPendingPurges(ctx context.Context, iq *IndexerQueue) {
	if ctx.Err() != nil {
		return
	}

	pending := iq.TakePendingDocIDs()
	if len(pending) == 0 {
		return
	}
	purged, err := p.purgeByDocIDsByCollection(ctx, pending, false)
	if err != nil {
		// Keep the record: the taken docIDs are parked back, and the file
		// still holds them from the earlier checkpoint, so no new write is
		// needed and a later cycle retries them again.
		iq.ParkDocIDs(pending)
		logger.Sugar.Warnf("Uncounted retry of %d parked docIDs failed, keeping them parked: %v", iq.PendingCount(), err)
		return
	}
	logger.Sugar.Infof("Uncounted retry purged %d parked docs", purged)
	p.saveQueue(iq)
}

// saveQueue checkpoints the queue file, warning instead of failing: a missed
// checkpoint only widens the stranding window that the tick path's deferred
// Save or the next startup cleanup closes again.
func (p *Pruner) saveQueue(iq *IndexerQueue) {
	if err := iq.Save(); err != nil {
		logger.Sugar.Warnf("Failed to save pruned queue: %v", err)
	}
}

// startupCleanup removes blocks left over from previous runs that aren't in the queue.
// Entries at or below the DB's lowest block are drained and their docIDs
// purged without counting: those blocks cannot be live there, since the
// range query's floor sits above them. Their non-block documents can still
// be, though: a purge that died between collections leaves live logs and txs
// whose block docs are gone, and soft-deleted reorg orphans are invisible to
// range queries. The entries are the only record of those docIDs, so the
// drain must purge them, not just drop them.
// On the within-limit path the purge and Save run before the early return,
// which is exactly the path that would otherwise strand those entries. On
// the over-retention path, pruneBlockRange's success drain subsumes
// lowest-1. Its failure keeps the entries in the pruned range, since
// nothing has been counted yet and their documents may still be live, but
// the error branch still drains and purges at or below lowest-1 here: those
// blocks predate the DB's floor and cannot be live regardless of the
// prune's outcome, and leaving their entries would let the next Drain count
// blocks a previous run already deleted. A purge failure on that drain
// parks the docIDs rather than losing them.
// A failed startup cleanup does not open a window for the counted Drain:
// the loop retries this cleanup until its first success (loopCycle), so a
// transient range query failure only delays pruning by one tick.
// Entries for an empty DB are not handled here: a
// DB-observed emptiness is only trustworthy before tracking exists, so that
// discard runs synchronously in discardStaleQueueEntries instead.
func (p *Pruner) startupCleanup(ctx context.Context) error {
	lowest, highest, err := p.getBlockRange(ctx)
	if err != nil {
		if errors.Is(err, ErrNoBlocks) {
			logger.Sugar.Debugf("Startup cleanup: no existing blocks in database")
			return nil
		}
		return fmt.Errorf("startup cleanup: get block range: %w", err)
	}

	iq, isQueue := p.queue.(*IndexerQueue)

	currentCount := highest - lowest + 1
	if currentCount <= p.cfg.MaxBlocks {
		// Nothing at or below the DB's lowest block can still be live: those
		// block documents no longer exist. Their entries cannot purge
		// anything real but would be counted again by the next Drain, so the
		// drain-and-purge runs instead, which also purges the non-block
		// documents the entries track. The within-limit early return is
		// exactly the path that would otherwise strand them.
		if isQueue {
			p.discardAndPurge(ctx, iq, lowest-1, fmt.Sprintf("at or below block %d (startup cleanup)", lowest-1))
		}
		logger.Sugar.Debugf("Existing blocks %d-%d (count=%d) within limit (max_blocks=%d), no cleanup needed",
			lowest, highest, currentCount, p.cfg.MaxBlocks)
		return p.sweepBelowRetention(ctx, highest)
	}

	toPrune := currentCount - p.cfg.MaxBlocks
	cutoffBlock := lowest + toPrune - 1

	logger.Sugar.Infof("Startup cleanup: pruning blocks %d-%d (%d blocks, keeping %d-%d)",
		lowest, cutoffBlock, toPrune, cutoffBlock+1, highest)

	totalPurged, err := p.pruneInBatches(ctx, lowest, cutoffBlock)
	if err != nil {
		// Blocks below the DB's floor were gone before this run, so their
		// entries are drained and purged uncounted however the prune turned
		// out. The entries inside the failed range stay kept: their documents
		// may still be live, and a later pass counts those blocks once.
		if isQueue {
			p.discardAndPurge(ctx, iq, lowest-1, fmt.Sprintf("at or below block %d (startup cleanup, prune failed)", lowest-1))
		}
		logger.Sugar.Errorf("Startup: failed to prune blocks %d-%d: %v", lowest, cutoffBlock, err)
		return err
	}

	logger.Sugar.Infof("Startup cleanup complete: purged %d documents", totalPurged)
	return p.sweepBelowRetention(ctx, highest)
}

// filterBasedPrune checks the actual DB block count and prunes excess blocks.
// Used by the indexer queue (no P2P) and as a fallback when the queue is underfilled.
func (p *Pruner) filterBasedPrune(ctx context.Context) error {
	lowest, highest, err := p.getBlockRange(ctx)
	if err != nil {
		if errors.Is(err, ErrNoBlocks) {
			return nil
		}
		return fmt.Errorf("filter-based prune: get block range: %w", err)
	}

	dbBlockCount := highest - lowest + 1
	if dbBlockCount <= p.cfg.MaxBlocks {
		return nil
	}

	excess := dbBlockCount - p.cfg.MaxBlocks
	cutoff := lowest + excess - 1

	logger.Sugar.Infof("Filter-based prune: %d excess blocks (%d-%d), pruning %d-%d",
		excess, lowest, highest, lowest, cutoff)

	_, err = p.pruneInBatches(ctx, lowest, cutoff)
	return err
}

// checkStopped returns an error once the context is cancelled or the pruner is stopping.
func (p *Pruner) checkStopped(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.stopChan:
		return errPruneStopped
	default:
		return nil
	}
}

// sweepBelowRetention purges, uncounted, every document older than the retained window. Range
// prunes start at the lowest visible block, so they miss documents whose block is already gone and
// soft-deleted documents the queue lost track of. Indexing never resumes below the window, so
// nothing live is in reach.
func (p *Pruner) sweepBelowRetention(ctx context.Context, highest int64) error {
	floor := highest - p.cfg.MaxBlocks + 1
	var errs []error
	for _, col := range p.converter.BlockRangeCollections() {
		if err := p.sweepCollection(ctx, col, floor); err != nil {
			errs = append(errs, fmt.Errorf("sweep %s below block %d: %w", col.Name, floor, err))
		}
	}
	return errors.Join(errs...)
}

func (p *Pruner) sweepCollection(ctx context.Context, col chains.BlockRangeCollection, floor int64) error {
	previousFirst := ""
	for {
		if err := p.checkStopped(ctx); err != nil {
			return err
		}
		docIDs, err := chains.QueryDocIDsBelow(ctx, p.defraNode, col, floor, sweepPageDocs)
		if err != nil {
			return err
		}
		if len(docIDs) == 0 {
			return nil
		}
		// Without this a document the purge cannot remove would loop forever.
		if docIDs[0] == previousFirst {
			return fmt.Errorf("document %s is still there after its purge", previousFirst)
		}
		previousFirst = docIDs[0]
		if _, err := p.purgeByDocIDs(ctx, col.Name, docIDs); err != nil {
			return err
		}
	}
}

// pruneInBatches prunes [startBlock, endBlock] oldest first, holding the docIDs of one batch at a
// time. A finished batch raises the lowest stored block, so a restart resumes after it.
func (p *Pruner) pruneInBatches(ctx context.Context, startBlock, endBlock int64) (int64, error) {
	batch := p.cfg.MaxBlocksPerCycle
	if batch <= 0 {
		batch = defaultPruneBatchBlocks
	}

	var total int64
	for from := startBlock; from <= endBlock; from += batch {
		if err := p.checkStopped(ctx); err != nil {
			return total, err
		}

		to := min(from+batch-1, endBlock)
		purged, err := p.pruneBlockRange(ctx, from, to)
		total += purged
		if err != nil {
			return total, err
		}

		p.mu.Lock()
		p.totalBlocksPruned += to - from + 1
		p.totalDocsPruned += purged
		p.lastPruneTime = time.Now()
		p.mu.Unlock()
	}
	return total, nil
}

// pruneBlockRange removes all documents for blocks in [startBlock, endBlock].
// Queries docIDs from the chain, then purges each collection in purgeOrder, so
// a range cut short by a kill keeps its blocks and is pruned again next run.
//
// On success the queue entries at or below endBlock are drained and their
// docIDs hard-purged without counting. The range query only returns
// default-visible documents, so soft-deleted reorg orphans and live
// leftovers of an interrupted purge are invisible to it; their queue entries
// are the only record of those docIDs, and dropping the entries without
// purging would strand the documents forever. The purge must not count: the
// range pass already counted these blocks, and overlapping docIDs would be
// double counted (see discardAndPurge). Should this success drain's own
// purge fail, discardAndPurge parks the docIDs instead of losing them.
//
// On purge failure the entries are kept: nothing has been counted yet, since
// callers skip the metrics update when this returns an error, so a later
// range pass or Drain can still purge the documents and count each block
// exactly once.
func (p *Pruner) pruneBlockRange(ctx context.Context, startBlock, endBlock int64) (int64, error) {
	logger.Sugar.Infof("pruneBlockRange: deleting blocks %d-%d (%d blocks)",
		startBlock, endBlock, endBlock-startBlock+1)

	docIDsByCollection, err := p.converter.GetDocIDsByBlockRange(ctx, p.defraNode, startBlock, endBlock)
	if err != nil {
		return 0, fmt.Errorf("get docIDs by block range: %w", err)
	}

	totalPurged, purgeErr := p.purgeByDocIDsByCollection(ctx, docIDsByCollection, true)

	// A joined purge error means at least one collection may still hold live
	// documents, so the entries must survive for a later pass or Drain; only
	// a fully successful purge makes dropping the entries leak-free.
	if iq, ok := p.queue.(*IndexerQueue); ok && purgeErr == nil {
		p.discardAndPurge(ctx, iq, endBlock, fmt.Sprintf("at or below the range prune cutoff %d", endBlock))
	}

	logger.Sugar.Infof("pruneBlockRange: purged %d docs for blocks %d-%d", totalPurged, startBlock, endBlock)
	return totalPurged, purgeErr
}

// purgeOrder returns the collection names sorted, with the block collection last. The next run finds
// its starting point from the lowest stored block, so purging blocks first would hide any documents
// a kill left behind.
func (p *Pruner) purgeOrder(docIDsByCollection map[string][]string) []string {
	cols := make([]string, 0, len(docIDsByCollection))
	hasBlocks := false
	for col := range docIDsByCollection {
		if col == p.blockCollection {
			hasBlocks = true
			continue
		}
		cols = append(cols, col)
	}
	sort.Strings(cols)
	if hasBlocks {
		cols = append(cols, p.blockCollection)
	}
	return cols
}

// purgeByDocIDsByCollection purges documents from each collection in the map,
// in purgeOrder. Returns the total purged count
// and a joined error of any per-collection failures.
//
// keepBlocksOnError leaves the block documents in place when another collection failed. Range prunes
// need it because the lowest stored block is their only record of the range. Queue purges don't,
// since they park the failed docIDs and retry them.
func (p *Pruner) purgeByDocIDsByCollection(ctx context.Context, docIDsByCollection map[string][]string, keepBlocksOnError bool) (int64, error) {
	startTime := time.Now()
	totalPurged := int64(0)
	var errs []error

	for _, colName := range p.purgeOrder(docIDsByCollection) {
		docIDs := docIDsByCollection[colName]
		if len(docIDs) == 0 {
			continue
		}
		if keepBlocksOnError && colName == p.blockCollection && len(errs) > 0 {
			logger.Sugar.Warnf("Keeping %d block docs so the range is retried: another collection failed to purge", len(docIDs))
			continue
		}
		purged, err := p.purgeByDocIDs(ctx, colName, docIDs)
		totalPurged += purged
		if err != nil {
			errs = append(errs, fmt.Errorf("purge %s: %w", colName, err))
		}
	}

	logger.Sugar.Infof("Purge complete: removed %d docs in %v", totalPurged, time.Since(startTime))

	if len(errs) > 0 {
		return totalPurged, fmt.Errorf("collection purge errors: %w", errors.Join(errs...))
	}
	return totalPurged, nil
}

// ─── Document operations ─────────────────────────────────────────────────────

// purgeByDocIDs deletes documents by their docIDs.
// Returns the count of successfully purged documents and an error if any
// docIDs were invalid (skipped) or if the purge operation itself failed.
func (p *Pruner) purgeByDocIDs(ctx context.Context, collectionName string, docIDs []string) (int64, error) {
	if len(docIDs) == 0 {
		return 0, nil
	}

	startTime := time.Now()
	logger.Sugar.Infof("Purging %d documents from %s", len(docIDs), collectionName)

	col, err := p.defraNode.DB.GetCollectionByName(ctx, collectionName)
	if err != nil {
		return 0, fmt.Errorf("failed to get collection %s: %w", collectionName, err)
	}

	clientDocIDs := make([]client.DocID, 0, len(docIDs))
	skipped := 0
	for _, id := range docIDs {
		docID, err := client.NewDocIDFromString(id)
		if err != nil {
			logger.Sugar.Warnf("Skipping invalid docID %s: %v", id, err)
			skipped++
			continue
		}
		clientDocIDs = append(clientDocIDs, docID)
	}

	// Record the malformed encounters before attempting the purge: the
	// docIDs are invalid whether or not the remaining purge succeeds.
	if skipped > 0 {
		p.mu.Lock()
		p.totalInvalidDocs += int64(skipped)
		p.mu.Unlock()
	}

	if err := col.PurgeByDocIDs(ctx, clientDocIDs, p.cfg.PruneHistory); err != nil {
		return 0, err
	}

	count := int64(len(clientDocIDs))
	logger.Sugar.Infof("Purged %d/%d documents from %s in %v",
		count, len(docIDs), collectionName, time.Since(startTime))

	if skipped > 0 {
		return count, fmt.Errorf("skipped %d invalid docID(s) out of %d", skipped, len(docIDs))
	}
	return count, nil
}

// ─── Block number queries ────────────────────────────────────────────────────

// getBlockRange returns the lowest and highest block numbers from the chain.
// Returns (0, 0, ErrNoBlocks) if the database has no blocks (chain returns
// errors.IsErrNotFound on an empty DB).
func (p *Pruner) getBlockRange(ctx context.Context) (lowest, highest int64, err error) {
	if p.converter == nil {
		return 0, 0, ErrNoBlocks
	}
	lowest, err = p.converter.GetLowestStoredBlockNumber(ctx, p.defraNode)
	if err != nil {
		if pkgerrors.IsErrNotFound(err) {
			return 0, 0, ErrNoBlocks
		}
		if errors.Is(err, chains.ErrBlockNumberCorrupt) {
			return 0, 0, fmt.Errorf("get lowest block: %w", ErrNoValidBlocks)
		}
		return 0, 0, fmt.Errorf("get lowest block: %w", err)
	}
	highest, err = p.converter.GetHighestStoredBlockNumber(ctx, p.defraNode)
	if err != nil {
		if pkgerrors.IsErrNotFound(err) {
			return 0, 0, ErrNoBlocks
		}
		if errors.Is(err, chains.ErrBlockNumberCorrupt) {
			return 0, 0, fmt.Errorf("get highest block: %w", ErrNoValidBlocks)
		}
		return 0, 0, fmt.Errorf("get highest block: %w", err)
	}
	return lowest, highest, nil
}
