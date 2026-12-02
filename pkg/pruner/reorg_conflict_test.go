package pruner

// reorg_conflict_test.go reproduces the maintenance overlap deterministically:
// a real prune cycle is in-flight (blocked inside its first collection purge
// by the injected hook) and therefore holds the mutation gate, when a reorg
// rollback arrives on the same store. The rollback must wait out the cycle,
// never start a soft-delete under it, and both must finish with truthful
// accounting: blocks counted once, nothing parked, and zero conflict retries,
// because serialization removes the conflict before the retry layer would
// ever see it. The bitcoin adapter is used because the property under test is
// adapter-independent, and the purge range (100..104) versus the orphan
// height (105) mirrors the overlap shape of same-store, same-collection,
// disjoint-docID maintenance writes.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra/mutationgate"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
)

// TestReorgRollbackWaitsForInFlightPurge pins the serialization contract end
// to end: the rollback waits for a genuinely in-flight prune cycle instead of
// racing its purges, then soft-deletes the verified orphan, while the cycle's
// accounting stays exact and the roller's conflict layer stays cold.
func TestReorgRollbackWaitsForInFlightPurge(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	ctx := context.Background()
	c := newBitcoinPrunerChain(t)
	td := newBitcoinPrunerStore(t, c)

	// Seven signed heights against MaxBlocks 2: the counted drain purges
	// 100..104 and keeps 105..106, so the orphan at 105 sits in the kept
	// range, disjoint from the purged heights.
	identityCtx := insertBitcoinSignedHeights(t, td, c, 100, 106)

	// Populate the queue the way the production tracker does: one entry per
	// stored height, the block doc in its slot, the signature in the
	// batch-sig slot, the children under their collection names.
	queue := NewIndexerQueue()
	blockCol := c.Collections().BlockCollection()
	sigCol := c.Collections().BlockSignatureCollection()
	for height := int64(100); height <= 106; height++ {
		docIDs, err := c.GetDocIDsByBlockRange(ctx, td.Node, height, height)
		require.NoError(t, err, "docID sweep at height %d", height)
		blockIDs := docIDs[blockCol]
		require.Len(t, blockIDs, 1, "one block doc at height %d", height)
		sigIDs := docIDs[sigCol]
		require.Len(t, sigIDs, 1, "one signature doc at height %d", height)
		others := make(map[string][]string, len(docIDs))
		for colName, ids := range docIDs {
			if colName == blockCol || colName == sigCol || len(ids) == 0 {
				continue
			}
			others[colName] = ids
		}
		require.NoError(t, queue.TrackBlockDocIDs(height, blockIDs[0], others, sigIDs[0]))
	}
	require.Equal(t, 7, queue.Len())

	p := NewPruner(&config.PrunerConfig{Enabled: true, MaxBlocks: 2, PruneHistory: false}, td.Node, c)
	p.SetQueue(queue)
	// Route loopCycle straight to the counted drain path: the incident shape
	// is a running cycle's purge, not a startup cleanup.
	p.startupCleanupDone = true

	roller, err := defra.NewReorgRoller(td.Node, c)
	require.NoError(t, err)

	gate := mutationgate.NewGate()
	p.SetGate(gate)
	roller.SetMutationGate(gate)

	// Hold the cycle inside its first collection purge: the hook closes
	// purgeStarted once the cycle is mid-purge, then blocks until released,
	// so the gate is held by a genuinely in-flight prune rather than by a
	// synthetic holder.
	purgeStarted := make(chan struct{})
	releasePurge := make(chan struct{})
	var startedOnce sync.Once
	p.purgeHook = func(_ context.Context, _ string, _ []string) error {
		startedOnce.Do(func() { close(purgeStarted) })
		<-releasePurge
		return nil
	}

	cycleDone := make(chan error, 1)
	go func() { cycleDone <- p.loopCycle(ctx) }()

	select {
	case <-purgeStarted:
	case err := <-cycleDone:
		t.Fatalf("prune cycle finished before reaching its purge: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("prune cycle never reached its purge")
	}

	rollbackDone := make(chan error, 1)
	go func() {
		rollbackDone <- roller.RollbackBlocks(identityCtx, 105, 105, map[int64]string{
			105: pruneHash("chain-105"),
		})
	}()

	select {
	case err := <-rollbackDone:
		t.Fatalf("rollback ran while the in-flight purge held the gate: %v", err)
	case <-time.After(200 * time.Millisecond): //nolint:mnd
	}

	stored, err := roller.GetStoredBlockHash(ctx, 105)
	require.NoError(t, err)
	assert.Equal(t, pruneHash("block-105"), stored,
		"no soft-delete may start while the purge cycle holds the gate")

	close(releasePurge)
	select {
	case err := <-cycleDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("prune cycle did not complete after the hook released")
	}
	select {
	case err := <-rollbackDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("rollback did not complete after the cycle released the gate")
	}

	// The cycle's accounting stays truthful: five blocks counted exactly
	// once, the purge succeeded so nothing is parked, and this direction
	// never defers (the rollback waits, the cycle never does).
	metrics := p.GetMetrics()
	assert.Equal(t, int64(5), metrics.TotalBlocksPruned)
	assert.Greater(t, metrics.TotalDocsPruned, int64(0))
	assert.Equal(t, int64(0), metrics.TotalGateDeferrals)
	assert.Equal(t, 2, queue.Len())
	assert.Equal(t, 0, queue.PendingCount())

	// The orphan was soft-deleted once the rollback finally ran, the purged
	// heights are gone for good, and the kept neighbor survived.
	stored, err = roller.GetStoredBlockHash(ctx, 105)
	require.NoError(t, err)
	assert.Empty(t, stored,
		"the verified orphan must be soft-deleted after the cycle released the gate")

	remnants, err := c.GetDocIDsByBlockRange(ctx, td.Node, 100, 104)
	require.NoError(t, err)
	assert.Empty(t, remnants, "the drained heights must be hard-purged")

	kept, err := c.GetDocIDsByBlockRange(ctx, td.Node, 106, 106)
	require.NoError(t, err)
	assert.NotEmpty(t, kept, "the kept height must survive the overlap")

	// Serialization removed the conflict outright: the roller's retry layer
	// never fired.
	assert.Equal(t, int64(0), roller.ConflictRetries())
	assert.Equal(t, int64(0), roller.ConflictExhausted())

	// Cycles resume normally once nobody holds the gate: the next cycle
	// finds only the two kept entries, purges nothing and counts nothing.
	require.NoError(t, p.loopCycle(ctx))
	assert.Equal(t, int64(5), p.GetMetrics().TotalBlocksPruned,
		"the resumed cycle must not recount anything")
}
