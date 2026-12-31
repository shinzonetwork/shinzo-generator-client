package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
)

// A block stored block-last succeeds again only when its header is already stored, and is never
// signed again: it was committed with its attestation. Another "already exists" error fails it.
func TestStoreWithRetry_StoredBlockLastIsNotSignedAgain(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		storeErr    error
		wantSuccess bool
	}{
		{"header stored", defra.ErrHeaderStored, true},
		{"another write already exists", errors.New("block already exists"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var signed atomic.Int64
			storer := &mockBlockStorer{
				storeFn: func(_ context.Context, _ chains.ConversionResult) (*defra.BlockCreationResult, error) {
					return nil, tc.storeErr
				},
				signExistingFn: func(_ context.Context, _ chains.ConversionResult, _ string, _ int64) (string, error) {
					signed.Add(1)
					return "mock-sig-id", nil
				},
			}
			p := NewConcurrentBlockProcessor(nil, nil, storer, nil, 1, 0)

			result := p.storeWithRetry(context.Background(), 5001, chains.ConversionResult{BlockLast: true})
			p.signWg.Wait()
			assert.Equal(t, tc.wantSuccess, result.Success)
			assert.Zero(t, signed.Load())
		})
	}
}

// Dispatch waits while the finalized height is unknown, stops at it, and moves on as it rises.
func TestProcessBlocks_DispatchesFinalizedOnly(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	var finalized atomic.Int64
	finalized.Store(-1)
	var mu sync.Mutex
	var highestFetched int64
	fetched := func() int64 {
		mu.Lock()
		defer mu.Unlock()
		return highestFetched
	}
	fetcher := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, height int64) (any, error) {
			mu.Lock()
			highestFetched = max(highestFetched, height)
			mu.Unlock()
			return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
		},
		FetchFinalizedBlockNumberFn: func(context.Context) (int64, error) {
			if f := finalized.Load(); f >= 0 {
				return f, nil
			}
			return 0, errors.New("finalized tag not served")
		},
	}
	p := NewConcurrentBlockProcessor(fetcher, chainConverter(), &mockBlockStorer{}, &mockReorgHandler{}, 2, 0)
	p.DispatchFinalizedOnly(0)

	rec := &commitRecorder{}
	cancel, errCh := runProcessor(p, 100, rec.record)
	defer cancel()

	assert.Never(t, func() bool { return fetched() > 0 }, 2*FinalizedPollInterval, 50*time.Millisecond,
		"nothing is dispatched while the finalized height is unknown")

	finalized.Store(102)
	waitForCommits(t, rec, 3, errCh)
	assert.Never(t, func() bool { return fetched() > 102 }, 2*FinalizedPollInterval, 50*time.Millisecond)

	finalized.Store(104)
	waitForCommits(t, rec, 5, errCh)
	assert.Equal(t, []int64{100, 101, 102, 103, 104}, rec.snapshot())
	cancel()
	assert.ErrorIs(t, <-errCh, context.Canceled)
}

// A height whose convert or store fails is retried until it succeeds and committed in order; each
// fails twice here, so a single retry is not enough.
func TestProcessBlocks_RetriesFailedHeights(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	fetcher := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, height int64) (any, error) {
			return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
		},
	}
	var converts101, stores102 atomic.Int64
	converter := chainConverter()
	convert := converter.ConvertFn
	converter.ConvertFn = func(ctx context.Context, raw any) (chains.ConversionResult, error) {
		if raw.(*servedBlock).height == 101 && converts101.Add(1) <= 2 {
			return chains.ConversionResult{}, errors.New("convert failed")
		}
		return convert(ctx, raw)
	}
	storer := &mockBlockStorer{
		storeFn: func(_ context.Context, result chains.ConversionResult) (*defra.BlockCreationResult, error) {
			if extractBlockHash(result.Groups) == canonicalHash(102) && stores102.Add(1) <= 2 {
				return nil, errors.New("store failed")
			}
			return &defra.BlockCreationResult{BlockID: "mock-block-id"}, nil
		},
	}
	p := NewConcurrentBlockProcessor(fetcher, converter, storer, &mockReorgHandler{}, 2, 0)
	p.RetryFailedHeights()

	rec := &commitRecorder{}
	cancel, errCh := runProcessor(p, 100, rec.record)
	defer cancel()

	waitForCommits(t, rec, 4, errCh)
	assert.Equal(t, []int64{100, 101, 102, 103}, rec.snapshot()[:4])
	assert.Equal(t, int64(3), converts101.Load())
	assert.Equal(t, int64(3), stores102.Load())
	cancel()
	assert.ErrorIs(t, <-errCh, context.Canceled)
}

// While a height's store is retried in place, no height DefaultWorkersAhead*workers or more above it
// is stored; once it succeeds, the later heights follow in order.
func TestProcessBlocks_RetriedStoreHoldsBackDispatch(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	const workers = 2
	fetcher := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, height int64) (any, error) {
			return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
		},
	}
	var (
		mu            sync.Mutex
		highestStored int64
		stores101     atomic.Int64
		released      atomic.Bool
	)
	storer := &mockBlockStorer{
		storeFn: func(_ context.Context, result chains.ConversionResult) (*defra.BlockCreationResult, error) {
			height := blockNumOfResult(result)
			if height == 101 {
				stores101.Add(1)
				if !released.Load() {
					return nil, errors.New("store failed")
				}
			}
			mu.Lock()
			highestStored = max(highestStored, height)
			mu.Unlock()
			return &defra.BlockCreationResult{BlockID: "mock-block-id"}, nil
		},
	}
	p := NewConcurrentBlockProcessor(fetcher, chainConverter(), storer, &mockReorgHandler{}, workers, 0)
	p.RetryFailedHeights()

	rec := &commitRecorder{}
	cancel, errCh := runProcessor(p, 100, rec.record)
	defer cancel()

	// The second attempt at 101 comes FailedHeightRetryDelay after the first, long enough for a
	// dispatch that is not held back to store far past it.
	require.Eventually(t, func() bool { return stores101.Load() >= 2 }, 5*time.Second, 10*time.Millisecond)
	mu.Lock()
	assert.Less(t, highestStored, int64(101+workers*DefaultWorkersAhead))
	mu.Unlock()

	released.Store(true)
	waitForCommits(t, rec, 10, errCh)
	assert.Equal(t, []int64{100, 101, 102, 103, 104, 105, 106, 107, 108, 109}, rec.snapshot()[:10])
	cancel()
	assert.ErrorIs(t, <-errCh, context.Canceled)
}

// A height that has failed for stuckHeightLimit stops the run with ErrHeightStuck. The limit is set
// so the first failure already exceeds it.
func TestProcessBlocks_StopsOnStuckHeight(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	fetcher := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, height int64) (any, error) {
			return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
		},
	}
	converter := chainConverter()
	convert := converter.ConvertFn
	converter.ConvertFn = func(ctx context.Context, raw any) (chains.ConversionResult, error) {
		if raw.(*servedBlock).height == 101 {
			return chains.ConversionResult{}, errors.New("convert failed")
		}
		return convert(ctx, raw)
	}
	p := NewConcurrentBlockProcessor(fetcher, converter, &mockBlockStorer{}, &mockReorgHandler{}, 2, 0)
	p.RetryFailedHeights()
	p.stuckHeightLimit = time.Nanosecond

	cancel, errCh := runProcessor(p, 100, func(int64) {})
	defer cancel()

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, ErrHeightStuck)
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not stop")
	}
}

// A height whose fetch fails because the node is unavailable keeps retrying past stuckHeightLimit,
// and is committed once the node answers.
func TestProcessBlocks_RetriesUnavailableNode(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	var fetches101 atomic.Int64
	fetcher := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, height int64) (any, error) {
			if height == 101 && fetches101.Add(1) <= MaxRPCRetries {
				return nil, fmt.Errorf("%w: connection refused", chains.ErrNodeUnavailable)
			}
			return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
		},
	}
	p := NewConcurrentBlockProcessor(fetcher, chainConverter(), &mockBlockStorer{}, &mockReorgHandler{}, 2, 0)
	p.RetryFailedHeights()
	p.stuckHeightLimit = time.Nanosecond

	rec := &commitRecorder{}
	cancel, errCh := runProcessor(p, 100, rec.record)
	defer cancel()

	waitForCommits(t, rec, 3, errCh)
	assert.Equal(t, []int64{100, 101, 102}, rec.snapshot()[:3])
	cancel()
	assert.ErrorIs(t, <-errCh, context.Canceled)
}

// Heights the fetcher reports as skipped are not retried, and the run commits the heights above
// them in order. The run starts on a skipped height and the skipped heights fill the dispatch
// window, so no store completes before the run has moved past them. The stuck limit is set so
// that retrying a skipped height would stop the run at once.
func TestProcessBlocks_MovesPastSkippedHeights(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	const workers = 2
	const next = 100 + workers*DefaultWorkersAhead
	fetcher := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, height int64) (any, error) {
			switch {
			case height < next:
				return nil, fmt.Errorf("slot %d: %w", height, chains.ErrHeightSkipped)
			case height == next:
				return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(99)}, nil
			}
			return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
		},
	}
	p := NewConcurrentBlockProcessor(fetcher, chainConverter(), &mockBlockStorer{}, &mockReorgHandler{}, workers, 0)
	p.RetryFailedHeights()
	p.stuckHeightLimit = time.Nanosecond

	rec := &commitRecorder{}
	cancel, errCh := runProcessor(p, 100, rec.record)
	defer cancel()

	waitForCommits(t, rec, 2, errCh)
	assert.Equal(t, []int64{next, next + 1}, rec.snapshot()[:2])
	cancel()
	assert.ErrorIs(t, <-errCh, context.Canceled)
}

// A height retried in place logs a Warn per failure until it has failed for
// stuckHeightReportInterval, then an Error at most once per interval, and an Info when it succeeds
// after an Error. It swaps the package logger, so it does not run in parallel.
func TestRetryInPlace_ReportsStuckHeight(t *testing.T) {
	tests := []struct {
		name       string
		failFor    time.Duration
		failure    error
		wantErrors []time.Duration
		wantInfos  int
	}{
		{name: "clears within the interval", failFor: 3 * time.Second, failure: errors.New("store failed")},
		{name: "stuck", failFor: 150 * time.Second, failure: errors.New("store failed"), wantErrors: []time.Duration{63 * time.Second, 123 * time.Second}, wantInfos: 1},
		{name: "node unavailable", failFor: 150 * time.Second, failure: fmt.Errorf("%w: connection refused", chains.ErrNodeUnavailable), wantErrors: []time.Duration{63 * time.Second, 123 * time.Second}, wantInfos: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			orig := logger.Sugar
			logger.Sugar = zap.New(core).Sugar()
			t.Cleanup(func() { logger.Sugar = orig })

			synctest.Test(t, func(t *testing.T) {
				p := NewConcurrentBlockProcessor(nil, nil, nil, nil, 1, 0)
				p.RetryFailedHeights()
				start := time.Now()
				result := p.retryInPlace(context.Background(), func() *BlockResult {
					if time.Since(start) < tt.failFor {
						return &BlockResult{BlockNum: 101, Error: tt.failure}
					}
					return &BlockResult{BlockNum: 101, Success: true}
				})
				require.True(t, result.Success)

				at := map[zapcore.Level][]time.Duration{}
				for _, e := range logs.All() {
					at[e.Level] = append(at[e.Level], e.Time.Sub(start))
				}
				assert.Equal(t, tt.wantErrors, at[zap.ErrorLevel])
				warns := at[zap.WarnLevel]
				require.NotEmpty(t, warns)
				assert.Less(t, warns[len(warns)-1], stuckHeightReportInterval, "no Warn once the height is logged as stuck")
				assert.Len(t, at[zap.InfoLevel], tt.wantInfos)
			})
		})
	}
}

// A processor set to stop on reorgs stops the run with ErrReorgStopped and rolls nothing back,
// whether the reorg shows as a parent hash that breaks from the stored block or as a different
// block found stored after a failed store.
// Time the node is unavailable does not count toward the stuck limit.
func TestProcessBlocks_OutageDoesNotCountTowardStuckLimit(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)
	const outage = 15 * time.Minute

	// outageFetcher fails height 101 as unavailable for the outage, then with an ordinary error for
	// the next ordinary fetches, or for every fetch if ordinary is negative.
	outageFetcher := func(ordinary int) (*testutils.MockFetcher, func() time.Time) {
		var mu sync.Mutex
		start := time.Now()
		var lastUnavailable time.Time
		fetcher := &testutils.MockFetcher{
			FetchBlockFn: func(_ context.Context, height int64) (any, error) {
				mu.Lock()
				defer mu.Unlock()
				if height == 101 {
					if time.Since(start) < outage {
						lastUnavailable = time.Now()
						return nil, fmt.Errorf("%w: connection refused", chains.ErrNodeUnavailable)
					}
					if ordinary != 0 {
						ordinary--
						return nil, errors.New("block 101 receipts: null answer")
					}
				}
				return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
			},
		}
		return fetcher, func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return lastUnavailable
		}
	}

	t.Run("recovers after the outage", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fetcher, _ := outageFetcher(MaxRPCRetries)
			p := NewConcurrentBlockProcessor(fetcher, chainConverter(), &mockBlockStorer{}, &mockReorgHandler{}, 2, 0)
			p.RetryFailedHeights()
			rec := &commitRecorder{}
			cancel, errCh := runProcessor(p, 100, rec.record)
			defer cancel()

			deadline := time.After(time.Hour)
			for len(rec.snapshot()) < 3 {
				select {
				case err := <-errCh:
					t.Fatalf("the run stopped: %v", err)
				case <-deadline:
					t.Fatal("height 101 was not stored within an hour")
				case <-time.After(time.Minute):
				}
			}
			assert.Equal(t, []int64{100, 101, 102}, rec.snapshot()[:3])
			cancel()
			assert.ErrorIs(t, <-errCh, context.Canceled)
		})
	})

	t.Run("stops a full limit after the outage", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fetcher, lastUnavailable := outageFetcher(-1)
			p := NewConcurrentBlockProcessor(fetcher, chainConverter(), &mockBlockStorer{}, &mockReorgHandler{}, 2, 0)
			p.RetryFailedHeights()
			cancel, errCh := runProcessor(p, 100, func(int64) {})
			defer cancel()

			var err error
			select {
			case err = <-errCh:
			case <-time.After(time.Hour):
				t.Fatal("the run did not stop within an hour")
			}
			require.ErrorIs(t, err, ErrHeightStuck)
			failingAfterOutage := time.Since(lastUnavailable())
			assert.GreaterOrEqual(t, failingAfterOutage, StuckHeightLimit)
			assert.Less(t, failingAfterOutage, StuckHeightLimit+2*MaxFailedHeightRetryDelay)
		})
	})
}

func TestReorgProcessor_StopOnReorgRollsNothingBack(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		fetcher       func() *testutils.MockFetcher
		storer        *mockBlockStorer
		stored        map[int64]string
		wantDetection int64
	}{
		{
			name: "parent hash breaks",
			fetcher: func() *testutils.MockFetcher {
				var orphanFetched atomic.Bool
				return &testutils.MockFetcher{
					FetchBlockFn: func(_ context.Context, height int64) (any, error) {
						if height == 100 && orphanFetched.CompareAndSwap(false, true) {
							return &servedBlock{height: 100, hash: orphanHash(100), parentHash: canonicalHash(99)}, nil
						}
						return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
					},
					FetchBlockHeaderFn: headerLookup(canonicalHashIndex(95, 115)),
				}
			},
			storer:        &mockBlockStorer{},
			stored:        map[int64]string{99: canonicalHash(99)},
			wantDetection: 101,
		},
		{
			name:    "stale block after a failed store",
			fetcher: func() *testutils.MockFetcher { return canonicalOnlyFetcher(95, 115) },
			storer: &mockBlockStorer{
				storeFn: func(context.Context, chains.ConversionResult) (*defra.BlockCreationResult, error) {
					return nil, fmt.Errorf("store failed")
				},
			},
			stored:        map[int64]string{99: canonicalHash(99), 100: orphanHash(100)},
			wantDetection: 100,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger.InitConsoleOnly(true)
			reorg := &mockReorgHandler{storedHashes: tc.stored}
			p := NewConcurrentBlockProcessor(tc.fetcher(), chainConverter(), tc.storer, reorg, 1, 0)
			p.StopOnReorg()

			var reports []reorgReport
			p.OnReorg(func(detectedAt, depth int64) {
				reports = append(reports, reorgReport{detectedAt: detectedAt, depth: depth})
			})

			_, errCh := runProcessor(p, 100, nil)
			select {
			case err := <-errCh:
				require.ErrorIs(t, err, ErrReorgStopped)
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for the reorg to stop the run")
			}
			assert.Empty(t, reorg.calls())
			// The collector may observe cancellation a beat late and detect
			// one further mismatch on the buffered results, so only the
			// first report is deterministic: it carries the held-back height
			// whose check failed first, and every report stays depth 0
			// because a stop resolves no fork point.
			require.NotEmpty(t, reports)
			assert.Equal(t, tc.wantDetection, reports[0].detectedAt)
			for _, r := range reports {
				assert.Zero(t, r.depth, "a stop-on-reorg detection resolves no fork point, so depth stays 0")
			}
		})
	}
}
