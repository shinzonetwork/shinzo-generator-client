package indexer

// reorg_stats_test.go covers the OnReorg callback the reorg stats are fed
// from: a resolved reorg reports the detection height (the held-back block
// whose continuity check failed) and the depth of the orphan range the
// rollback covers, a run without a reorg reports nothing, and the report
// fires even when the rollback itself has not run yet.

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
)

// reorgReport is one OnReorg callback delivery, shared by the reorg stats
// tests.
type reorgReport struct {
	detectedAt int64
	depth      int64
}

func TestReorgStats_RollbackReportsDetectionHeightAndDepth(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	var orphanFetched atomic.Bool
	fetcher := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, height int64) (any, error) {
			if height == 100 && orphanFetched.CompareAndSwap(false, true) {
				return &servedBlock{height: 100, hash: orphanHash(100), parentHash: canonicalHash(99)}, nil
			}
			return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
		},
		FetchBlockHeaderFn: headerLookup(canonicalHashIndex(95, 115)),
	}

	rec := &commitRecorder{}
	reorg := &mockReorgHandler{storedHashes: map[int64]string{99: canonicalHash(99)}}
	p := NewConcurrentBlockProcessor(fetcher, chainConverter(), &mockBlockStorer{}, reorg, 1, 0)

	var reports []reorgReport
	p.OnReorg(func(detectedAt, depth int64) {
		reports = append(reports, reorgReport{detectedAt: detectedAt, depth: depth})
	})

	cancel, errCh := runProcessor(p, 100, rec.record)
	defer cancel()

	waitForCommits(t, rec, 6, errCh)
	cancel()
	err := <-errCh
	assert.ErrorIs(t, err, context.Canceled)

	// The orphan at 100 chains on stored 99, so the continuity check breaks
	// first at canonical 101: that held-back height is the detection height,
	// not the fork point.
	require.Len(t, reports, 1)
	assert.Equal(t, int64(101), reports[0].detectedAt)

	// The depth is the dispatched tip minus the fork point, the same orphan
	// range the rollback covered.
	calls := reorg.calls()
	require.Len(t, calls, 1)
	assert.Equal(t, calls[0].to-calls[0].from+1, reports[0].depth,
		"depth must equal the dispatched tip minus the fork point of the rollback range")
}

func TestReorgStats_NoReorgReportsNothing(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	fetcher := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, height int64) (any, error) {
			return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
		},
		FetchBlockHeaderFn: headerLookup(canonicalHashIndex(95, 115)),
	}

	rec := &commitRecorder{}
	reorg := &mockReorgHandler{storedHashes: map[int64]string{99: canonicalHash(99)}}
	p := NewConcurrentBlockProcessor(fetcher, chainConverter(), &mockBlockStorer{}, reorg, 1, 0)

	var reports []reorgReport
	p.OnReorg(func(detectedAt, depth int64) {
		reports = append(reports, reorgReport{detectedAt: detectedAt, depth: depth})
	})

	cancel, errCh := runProcessor(p, 100, rec.record)
	defer cancel()

	waitForCommits(t, rec, 4, errCh)
	cancel()
	err := <-errCh
	assert.ErrorIs(t, err, context.Canceled)

	assert.Empty(t, reports, "a run without a reorg must not report one")
}

func TestReorgStats_UnsetCallbackIsSafe(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	p := NewConcurrentBlockProcessor(nil, nil, nil, nil, 1, 0)

	// No OnReorg was registered: the report must be a no-op, not a panic.
	p.reportReorg(101, 5)
}
