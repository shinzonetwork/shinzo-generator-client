package pruner

// reorg_conflict_test.go is the regression test for the prune-vs-rollback
// transaction conflict. It races a real prune cycle against a real reorg
// rollback on the same store, with no seams on either side. A rollback built
// on DeleteDocumentsWithFilter scans the collection inside one long
// transaction per chunk, overlaps the cycle's read sets and fails here with
// "transaction conflict. Please retry"; the per-doc rollback deletes per
// document in short point transactions, finishes while the cycle is still
// working, and keeps the accounting truthful. On the same collections the
// purge takes the collection write lock per chunk, the rollback the
// collection read lock per delete, and each waits at most for the other's
// current unit. The bitcoin adapter is used because the property under test
// is adapter-independent.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
)

// raceHeights keeps the purge running past the rollback, and is small enough
// that a filter-based rollback still conflicts. Check both when changing it.
const raceHeights = 600

// TestReorgRollbackDuringPurge guards the per-docID rollback: against a
// filter-based rollback it fails with a transaction conflict on the purged
// collection, and with per-doc deletes it passes. A counted queue drain and a
// rollback of a retained-height orphan run at the same time and the rollback
// must finish while the purge is still working: point deletes must not wait
// for a whole cycle. Both paths must then leave the store consistent and the
// accounting exact.
func TestReorgRollbackDuringPurge(t *testing.T) {
	logger.InitConsoleOnly(true)

	ctx := context.Background()
	c := newBitcoinPrunerChain(t)
	td := newBitcoinPrunerStore(t, c)

	// raceHeights signed heights starting at 100 against MaxBlocks 2: the
	// counted drain purges all but the last two heights, so the orphan sits
	// in the kept range, disjoint from the purged heights, as in production.
	start := int64(100)
	end := start + raceHeights - 1
	identityCtx := insertBitcoinSignedHeights(t, td, c, start, end)

	// Populate the queue the way the production tracker does: one entry per
	// stored height, the block doc in its slot, the signature in the
	// batch-sig slot, the children under their collection names.
	queue := NewIndexerQueue()
	blockCol := c.Collections().BlockCollection()
	sigCol := c.Collections().BlockSignatureCollection()
	for height := start; height <= end; height++ {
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
	require.Equal(t, int(raceHeights), queue.Len())

	p := NewPruner(&config.PrunerConfig{Enabled: true, MaxBlocks: 2, PruneHistory: false}, td.Node, c)
	p.SetQueue(queue)
	// Route loopCycle straight to the counted drain path: the overlap shape
	// is a running cycle's purge, not a startup cleanup.
	p.startupCleanupDone = true

	roller, err := defra.NewReorgRoller(td.Node, c)
	require.NoError(t, err)

	before, err := c.GetDocIDsByBlockRange(ctx, td.Node, start, start)
	require.NoError(t, err)
	firstCols := len(before)

	cycleDone := make(chan error, 1)
	go func() { cycleDone <- p.loopCycle(ctx) }()

	// Wait until the purge has committed real deletes while work clearly
	// remains: a doc of the lowest purged height is gone, yet most of the
	// drain's chunks are still ahead of it. Block docs go last, so they
	// cannot be the signal.
	purgeVisible := false
	deadline := time.Now().Add(10 * time.Second)
	for !purgeVisible {
		first, err := c.GetDocIDsByBlockRange(ctx, td.Node, start, start)
		require.NoError(t, err, "poll the lowest purged height")
		purgeVisible = len(first) < firstCols
		select {
		case err := <-cycleDone:
			t.Fatalf("prune cycle finished before its purge became observable: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("prune cycle never hard-deleted the first purged height; enlarge the fixture")
		}
	}

	// The orphan is the second-kept height: its stored hash comes from
	// pruneHash("block-N") and the passed chain hash from pruneHash("chain-N"),
	// so RollbackBlocks verifies it as a genuine orphan.
	orphan := end - 1
	rollbackDone := make(chan error, 1)
	go func() {
		rollbackDone <- roller.RollbackBlocks(identityCtx, orphan, orphan, map[int64]string{
			orphan: pruneHash(fmt.Sprintf("chain-%d", orphan)),
		})
	}()

	// Point deletes must not wait for the cycle: the rollback finishes while
	// the purge is still working through its remaining chunks. If the cycle
	// wins, the fixture is too small to hold the overlap open.
	select {
	case err := <-rollbackDone:
		require.NoError(t, err, "rollback must complete during the running purge")
	case err := <-cycleDone:
		t.Fatalf("prune cycle finished before the rollback completed; enlarge the fixture: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("rollback did not complete while the purge cycle was running")
	}

	// The purge keeps going while the rollback is verified gone.
	stored, err := roller.GetStoredBlockHash(ctx, orphan)
	require.NoError(t, err)
	assert.Empty(t, stored, "the verified orphan must be soft-deleted during the purge")

	select {
	case err := <-cycleDone:
		require.NoError(t, err)
	case <-time.After(60 * time.Second):
		t.Fatal("prune cycle did not complete")
	}

	// The cycle's accounting stays truthful: every drained block counted
	// exactly once and the purge succeeded so nothing is parked.
	metrics := p.GetMetrics()
	assert.Equal(t, int64(raceHeights-2), metrics.TotalBlocksPruned)
	assert.Greater(t, metrics.TotalDocsPruned, int64(0))
	assert.Equal(t, 2, queue.Len())
	assert.Equal(t, 0, queue.PendingCount())

	// The purged heights are gone for good and the kept neighbors survived
	// the concurrent rollback.
	remnants, err := c.GetDocIDsByBlockRange(ctx, td.Node, start, orphan-1)
	require.NoError(t, err)
	assert.Empty(t, remnants, "the drained heights must be hard-purged")

	kept, err := c.GetDocIDsByBlockRange(ctx, td.Node, end, end)
	require.NoError(t, err)
	assert.NotEmpty(t, kept, "the kept height must survive the overlap")

	// Cycles continue normally: the next cycle finds only the two kept
	// entries, purges nothing and counts nothing.
	require.NoError(t, p.loopCycle(ctx))
	assert.Equal(t, int64(raceHeights-2), p.GetMetrics().TotalBlocksPruned,
		"the resumed cycle must not recount anything")
}
