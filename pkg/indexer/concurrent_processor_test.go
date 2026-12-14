package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	pkgErrors "github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
)

// TestConcurrentProcessor_FetchBlockWithRetry covers the processor's
// fetchBlockWithRetry retry policy: success on first call, success after one
// retry, and exhaustion after MaxRPCRetries for persistent non-not-found errors.
// The fetcher no longer retries internally (Issue 3), so the processor is the
// sole retry authority.
func TestConcurrentProcessor_FetchBlockWithRetry(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	wantBlock := "block-data"

	cases := []struct {
		name          string
		fetchBlockFn  func(_ context.Context, _ int64) (any, error)
		finalizedOnly bool
		wantErr       bool
		wantErrSub    string
		wantSkip      bool
		wantResult    any
		wantCalls     int
	}{
		{
			name: "SuccessOnFirstCall",
			fetchBlockFn: func(_ context.Context, _ int64) (any, error) {
				return wantBlock, nil
			},
			wantResult: wantBlock,
			wantCalls:  1,
		},
		{
			name: "SuccessOnSecondAttempt",
			fetchBlockFn: func() func(_ context.Context, _ int64) (any, error) {
				calls := 0
				return func(_ context.Context, _ int64) (any, error) {
					calls++
					if calls < 2 {
						return nil, errors.New("temporary server error")
					}
					return wantBlock, nil
				}
			}(),
			wantResult: wantBlock,
			wantCalls:  2,
		},
		{
			name: "RetriesMaxTimesOnError",
			fetchBlockFn: func(_ context.Context, _ int64) (any, error) {
				return nil, errors.New("connection refused")
			},
			wantErr:    true,
			wantErrSub: "connection refused",
			wantCalls:  MaxRPCRetries,
		},
		{
			name: "SkippedHeightReturnsImmediately",
			fetchBlockFn: func(_ context.Context, _ int64) (any, error) {
				return nil, chains.ErrHeightSkipped
			},
			wantSkip:  true,
			wantCalls: 1,
		},
		{
			name: "WrappedSkippedHeightStillSkips",
			fetchBlockFn: func(_ context.Context, _ int64) (any, error) {
				return nil, fmt.Errorf("slot 5 below confirmed tip 6: %w", chains.ErrHeightSkipped)
			},
			wantSkip:  true,
			wantCalls: 1,
		},
		{
			name: "NotFoundAtFinalizedHeight",
			fetchBlockFn: func(_ context.Context, _ int64) (any, error) {
				return nil, ethereum.NotFound
			},
			finalizedOnly: true,
			wantErr:       true,
			wantErrSub:    "not found",
			wantCalls:     MaxRPCRetries,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mock := &testutils.MockFetcher{
				FetchBlockFn: tc.fetchBlockFn,
			}

			p := &ConcurrentBlockProcessor{
				fetcher:       mock,
				finalizedOnly: tc.finalizedOnly,
			}

			// Bounded so a fetch that waits on not-found forever fails the case instead of hanging.
			ctx := context.Background()
			if tc.wantErr {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
			}
			got, err := p.fetchBlockWithRetry(ctx, 42)
			switch {
			case tc.wantSkip:
				require.Error(t, err)
				require.ErrorIs(t, err, chains.ErrHeightSkipped)
				assert.False(t, pkgErrors.IsErrNotFound(err),
					"a skipped height must never be classified as a transient not-found")
			case tc.wantErr:
				require.Error(t, err)
				assert.Contains(t, err.Error(), "failed to fetch block")
				assert.Contains(t, err.Error(), tc.wantErrSub)
			default:
				require.NoError(t, err)
				assert.Equal(t, tc.wantResult, got)
			}
			assert.Len(t, mock.FetchBlockCalls, tc.wantCalls)
		})
	}
}

// ---------------------------------------------------------------------------.
// NewConcurrentBlockProcessor tests.
// ---------------------------------------------------------------------------.

func TestNewConcurrentBlockProcessor(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		workers         int
		blocksPerMinute int
	}{
		{name: "CustomValues", workers: 4, blocksPerMinute: 60},
		{name: "DefaultValues", workers: 1, blocksPerMinute: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := NewConcurrentBlockProcessor(nil, nil, nil, nil, tc.workers, tc.blocksPerMinute)
			require.NotNil(t, p)
			assert.Equal(t, tc.workers, p.workers)
			assert.Equal(t, tc.blocksPerMinute, p.blocksPerMinute)
			assert.NotNil(t, p.resultChan)
			assert.NotNil(t, p.pending)
		})
	}
}

// ---------------------------------------------------------------------------.
// fetchAndConvertBlock tests (the worker path: fetch + convert only, no
// store).
// ---------------------------------------------------------------------------.

func TestFetchAndConvertBlock_FetchFailure(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		rpcErr     error
		cancelCtx  bool
		timeout    time.Duration
		blockNum   int64
		wantErrSub string
	}{
		{
			name:       "RPCError",
			rpcErr:     fmt.Errorf("internal server error"),
			blockNum:   500,
			wantErrSub: "failed to fetch block",
		},
		{
			name:      "ContextCancelled",
			cancelCtx: true,
			blockNum:  500,
		},
		{
			name:     "DuringNotFound",
			rpcErr:   errors.New("block not found"),
			timeout:  500 * time.Millisecond,
			blockNum: 99999,
		},
		{
			name:     "DuringOtherRetry",
			rpcErr:   fmt.Errorf("temporary error"),
			timeout:  200 * time.Millisecond,
			blockNum: 88888,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger.InitConsoleOnly(true)

			td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))

			rpcServer := newMockRPCServer(func(method string, _ json.RawMessage) (any, error) {
				if tc.rpcErr != nil && method == ethGetBlockByNumber {
					return nil, tc.rpcErr
				}
				return "0x1", nil
			})
			defer rpcServer.Close()

			fetcher, converter, blockHandler := newTestProcessor(t, td, rpcServer.URL, 2)

			p := NewConcurrentBlockProcessor(fetcher, converter, blockHandler, nil, 1, 0)

			ctx := context.Background()
			if tc.cancelCtx {
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			} else if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}

			result := p.fetchAndConvertBlock(ctx, tc.blockNum)
			require.NotNil(t, result)
			assert.False(t, result.Success)
			assert.Error(t, result.Error)
			if tc.wantErrSub != "" {
				assert.Contains(t, result.Error.Error(), tc.wantErrSub)
			}
		})
	}
}

// ---------------------------------------------------------------------------.
// fetchAndConvertBlock - retry-then-success paths.
// ---------------------------------------------------------------------------.

func TestFetchAndConvertBlock_RetryThenSuccess(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name              string
		failCount         int64
		failErr           error
		blockHex          string
		blockNum          int64
		useContextTimeout bool
		timeout           time.Duration
	}{
		{
			name:              "NotFoundThenSuccess",
			failCount:         1,
			failErr:           errors.New("not found"),
			blockHex:          "0x4e20",
			blockNum:          20000,
			useContextTimeout: true,
			timeout:           15 * time.Second,
		},
		{
			name:              "OtherRPCErrorRetry",
			failCount:         2,
			failErr:           fmt.Errorf("temporary server error"),
			blockHex:          "0x7530",
			blockNum:          30000,
			useContextTimeout: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger.InitConsoleOnly(true)

			td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))

			var callCount atomic.Int64
			rpcServer := newMockRPCServer(func(method string, _ json.RawMessage) (any, error) {
				switch method {
				case ethGetBlockByNumber:
					n := callCount.Add(1)
					if n <= tc.failCount {
						return nil, tc.failErr
					}
					return fullBlockResponse(tc.blockHex, nil), nil
				case ethGetBlockReceipts:
					return []any{}, nil
				default:
					return "0x1", nil
				}
			})
			defer rpcServer.Close()

			fetcher, converter, blockHandler := newTestProcessor(t, td, rpcServer.URL, 2)

			p := NewConcurrentBlockProcessor(fetcher, converter, blockHandler, nil, 1, 0)

			var ctx context.Context
			if tc.useContextTimeout {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(context.Background(), tc.timeout)
				defer cancel()
			} else {
				ctx = context.Background()
			}

			result := p.fetchAndConvertBlock(ctx, tc.blockNum)
			require.NotNil(t, result)
			require.NoError(t, result.Error, "should succeed after retry")
			assert.True(t, result.Success)
			assert.NotEmpty(t, result.Hash, "the worker path extracts the block hash for the continuity check")
			assert.NotNil(t, result.Converted.Groups, "the conversion result travels to the commit path")
		})
	}
}

// ---------------------------------------------------------------------------.
// storeWithRetry - duplicate block / existing path (the second store of the
// same content hits already-exists and signs instead).
// ---------------------------------------------------------------------------.

func TestStoreWithRetry_DuplicateBlock(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		blockHex string
		blockNum int64
	}{
		{name: "TransactionConflict", blockHex: "0x9c40", blockNum: 40000},
		{name: "SigningQueueFull", blockHex: "0xbeef", blockNum: 0xbeef},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger.InitConsoleOnly(true)

			td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))

			rpcServer := newMockRPCServer(func(method string, _ json.RawMessage) (any, error) {
				switch method {
				case ethGetBlockByNumber:
					return fullBlockResponse(tc.blockHex, nil), nil
				case ethGetBlockReceipts:
					return []any{}, nil
				default:
					return "0x1", nil
				}
			})
			defer rpcServer.Close()

			fetcher, converter, blockHandler := newTestProcessor(t, td, rpcServer.URL, 2)

			p := NewConcurrentBlockProcessor(fetcher, converter, blockHandler, nil, 1, 0)

			converted := p.fetchAndConvertBlock(context.Background(), tc.blockNum)
			require.NoError(t, converted.Error)

			result1 := p.storeWithRetry(context.Background(), tc.blockNum, converted.Converted)
			require.True(t, result1.Success)

			result2 := p.storeWithRetry(context.Background(), tc.blockNum, converted.Converted)
			require.NotNil(t, result2)
			assert.True(t, result2.Success)

			// Drain any fire-and-forget SignExisting goroutines before the
			// defra node is torn down by cleanup.
			p.signWg.Wait()
		})
	}
}

// ---------------------------------------------------------------------------
// storeWithRetry - concurrent conflict paths.
// We trigger IsErrTransactionConflict by running multiple concurrent processors
// that try to create the same block at the same time.
// ---------------------------------------------------------------------------

func TestStoreWithRetry_ConcurrentConflict(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		numProcessors int
		cancelDelay   time.Duration
		blockHex      string
		blockNum      int64
	}{
		{
			name:          "TransactionConflictRetry",
			numProcessors: 2,
			cancelDelay:   0,
			blockHex:      "0xbeef0",
			blockNum:      0xbeef0,
		},
		{
			name:          "ConflictRetryCtxCancel",
			numProcessors: 10,
			cancelDelay:   50 * time.Millisecond,
			blockHex:      "0xeee0",
			blockNum:      0xeee0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger.InitConsoleOnly(true)
			td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))

			rpcServer := newMockRPCServer(func(method string, _ json.RawMessage) (any, error) {
				switch method {
				case ethGetBlockByNumber:
					return fullBlockResponse(tc.blockHex, nil), nil
				case ethGetBlockReceipts:
					return []any{}, nil
				default:
					return "0x1", nil
				}
			})
			defer rpcServer.Close()

			fetcher, converter, blockHandler := newTestProcessor(t, td, rpcServer.URL, 2)

			results := make([]*BlockResult, tc.numProcessors)
			processors := make([]*ConcurrentBlockProcessor, tc.numProcessors)
			var wg sync.WaitGroup

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			for i := range tc.numProcessors {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					p := NewConcurrentBlockProcessor(fetcher, converter, blockHandler, nil, 1, 0)
					processors[idx] = p
					converted := p.fetchAndConvertBlock(ctx, tc.blockNum)
					if converted.Error != nil {
						results[idx] = converted
						return
					}
					results[idx] = p.storeWithRetry(ctx, tc.blockNum, converted.Converted)
				}(i)
			}

			if tc.cancelDelay > 0 {
				time.Sleep(tc.cancelDelay)
				cancel()
			}

			wg.Wait()

			// Drain any fire-and-forget SignExisting goroutines before the
			// defra node is torn down by cleanup.
			for _, p := range processors {
				if p != nil {
					p.signWg.Wait()
				}
			}

			successCount := 0
			for i, r := range results {
				if r.Success {
					successCount++
				}
				if r.Error != nil {
					t.Logf("  Processor %d: success=%v, err=%v", i, r.Success, r.Error)
				}
			}
			t.Logf("Results: %d/%d succeeded", successCount, tc.numProcessors)
			if tc.cancelDelay > 0 {
				// The cancel can land before any processor commits, so a winner
				// is not guaranteed here. What matters is that every processor
				// that failed did so because of the cancellation.
				for i, r := range results {
					if !r.Success {
						assert.ErrorContains(t, r.Error, "context canceled",
							"processor %d failed for a non-cancellation reason", i)
					}
				}
			} else {
				assert.GreaterOrEqual(t, successCount, 1, "at least one concurrent block creation should succeed")
			}
		})
	}
}

// ---------------------------------------------------------------------------.
// storeWithRetry - signer goroutines are tracked by signWg (deterministic).
// ---------------------------------------------------------------------------.

// TestStoreWithRetry_SignersTracked proves that the fire-and-forget
// SignExisting goroutines spawned on ErrAlreadyExists are tracked by the
// processor's signWg: signWg.Wait must block until they finish. This is
// the deterministic mutation detector for the raw-`go` revert - without the
// signWg tracking, signWg.Wait returns immediately while the signer is
// still parked below. Pure mocks: no DefraDB, no RPC server.
func TestStoreWithRetry_SignersTracked(t *testing.T) {
	t.Parallel()

	signerStarted := make(chan struct{}, 8)
	releaseSigner := make(chan struct{})

	storer := &mockBlockStorer{
		// Trigger the ErrAlreadyExists path (IsErrAlreadyExists matches on
		// the "already exists" substring).
		storeFn: func(_ context.Context, _ chains.ConversionResult) (*defra.BlockCreationResult, error) {
			return nil, errors.New("already exists")
		},
		signExistingFn: func(_ context.Context, _ chains.ConversionResult, _ string, _ int64) (string, error) {
			select {
			case signerStarted <- struct{}{}:
			default:
			}
			<-releaseSigner
			return "mock-sig-id", nil
		},
	}

	p := NewConcurrentBlockProcessor(nil, nil, storer, nil, 1, 0)

	result := p.storeWithRetry(context.Background(), 5001, chains.ConversionResult{})
	require.NotNil(t, result)
	assert.True(t, result.Success, "already-exists path should report success without waiting for the signer")

	<-signerStarted

	// signWg.Wait must block while the signer is parked on releaseSigner.
	waitDone := make(chan struct{})
	go func() {
		p.signWg.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
		t.Fatal("signWg.Wait returned while the signer goroutine was still running - signer goroutines are not tracked")
	case <-time.After(200 * time.Millisecond):
	}

	close(releaseSigner)
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("signWg.Wait did not return after the signer finished")
	}
}

// TestStoreWithRetry_PartialStoreErrorFailsBlockWithoutSigner proves a
// partially-stored batch - Store's distinct "previously stored" error wrapped
// inside "partially indexed with N batch errors" - fails the block
// truthfully: no Success, the error surfaces on the result, and no
// fire-and-forget SignExisting goroutine ever starts (it could never complete
// a block missing whole groups). Pure mocks: no DefraDB, no RPC server.
func TestStoreWithRetry_PartialStoreErrorFailsBlockWithoutSigner(t *testing.T) {
	t.Parallel()

	signerStarted := make(chan struct{}, 8)

	storer := &mockBlockStorer{
		storeFn: func(_ context.Context, _ chains.ConversionResult) (*defra.BlockCreationResult, error) {
			return nil, fmt.Errorf("block 5002 partially indexed with 1 batch errors (first: Ethereum__Mainnet__AccessListEntry batch: 0 of 5 documents were previously stored)")
		},
		signExistingFn: func(_ context.Context, _ chains.ConversionResult, _ string, _ int64) (string, error) {
			select {
			case signerStarted <- struct{}{}:
			default:
			}
			return "mock-sig-id", nil
		},
	}

	p := NewConcurrentBlockProcessor(nil, nil, storer, nil, 1, 0)

	result := p.storeWithRetry(context.Background(), 5002, chains.ConversionResult{})
	require.NotNil(t, result)
	assert.False(t, result.Success, "a partially-stored batch must fail the block, not report success")
	require.Error(t, result.Error, "the partial-store error must surface on the block result")

	select {
	case <-signerStarted:
		t.Fatal("partial-store error must not spawn a SignExisting goroutine")
	case <-time.After(50 * time.Millisecond):
	}
	p.signWg.Wait()
}

// ---------------------------------------------------------------------------.
// storeWithRetry - context cancel during conflict retry wait.
// ---------------------------------------------------------------------------.

func TestStoreWithRetry_ContextCancelDuringConflictRetry(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)
	td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))

	rpcServer := newMockRPCServer(func(method string, _ json.RawMessage) (any, error) {
		switch method {
		case ethGetBlockByNumber:
			return fullBlockResponse("0xdead1", nil), nil
		case ethGetBlockReceipts:
			return []any{}, nil
		default:
			return "0x1", nil
		}
	})
	defer rpcServer.Close()

	fetcher, converter, blockHandler := newTestProcessor(t, td, rpcServer.URL, 2)

	// First, insert the block to make subsequent inserts trigger "already exists".
	p := NewConcurrentBlockProcessor(fetcher, converter, blockHandler, nil, 1, 0)
	converted := p.fetchAndConvertBlock(context.Background(), 0xdead1)
	require.NoError(t, converted.Error)
	result1 := p.storeWithRetry(context.Background(), 0xdead1, converted.Converted)
	require.True(t, result1.Success)

	// The "already exists" path doesn't go through conflict retry.
	// To actually trigger transaction conflict, we would need concurrent writes,
	// to the same transaction. This is timing-dependent.
	// The test at least exercises the code path setup.
	t.Log("Transaction conflict retry is timing-dependent; covered by concurrent block creation tests")
}

// ---------------------------------------------------------------------------.
// ProcessBlocks - cancel after delay (rate-limit, callback, and immediate variants).
// ---------------------------------------------------------------------------.

func TestProcessBlocks_CancelAfterDelay(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		workers         int
		blocksPerMinute int
		startBlock      int64
		blockBase       int64
		trackProcessed  bool
		cancelDelay     time.Duration
		failAt          int64
	}{
		{name: "ContextCancel", workers: 1, blocksPerMinute: 0, startBlock: 1001, blockBase: 1000, trackProcessed: true, cancelDelay: 500 * time.Millisecond},
		{name: "WithRateLimit_ContextCancel", workers: 1, blocksPerMinute: 600, startBlock: 2001, blockBase: 2000, trackProcessed: false, cancelDelay: 500 * time.Millisecond},
		{name: "WithNilCallback", workers: 1, blocksPerMinute: 0, startBlock: 4001, blockBase: 4000, trackProcessed: false, cancelDelay: 500 * time.Millisecond},
		{name: "CancelDuringRateLimit", workers: 1, blocksPerMinute: 1, startBlock: 7001, blockBase: 7000, trackProcessed: false, cancelDelay: 500 * time.Millisecond},
		{name: "FailedBlockInSequence", workers: 1, blocksPerMinute: 0, startBlock: 6001, blockBase: 6000, trackProcessed: true, cancelDelay: 2 * time.Second, failAt: 2},
		{name: "ImmediateCancel_NoRateLimit", workers: 1, blocksPerMinute: 0, startBlock: 100000, cancelDelay: 0},
		{name: "ImmediateCancel_WithRateLimit", workers: 1, blocksPerMinute: 30, startBlock: 100000, cancelDelay: 0},
		{name: "ImmediateCancel_MultipleWorkers", workers: 2, blocksPerMinute: 60, startBlock: 100000, cancelDelay: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger.InitConsoleOnly(true)

			td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))

			var callCount atomic.Int64
			rpcServer := newMockRPCServer(func(method string, params json.RawMessage) (any, error) {
				switch method {
				case ethGetBlockByNumber:
					n := callCount.Add(1)
					if tc.failAt > 0 && n == tc.failAt {
						return nil, fmt.Errorf("server error")
					}
					num := fmt.Sprintf("0x%x", tc.blockBase+n)
					if requested, ok := requestedBlockNumber(params); ok {
						num = fmt.Sprintf("0x%x", requested)
					}
					return fullBlockResponse(num, nil), nil
				case ethGetBlockReceipts:
					return []any{}, nil
				default:
					return "0x1", nil
				}
			})
			defer rpcServer.Close()

			fetcher, converter, blockHandler := newTestProcessor(t, td, rpcServer.URL, 2)

			p := NewConcurrentBlockProcessor(fetcher, converter, blockHandler, nil, tc.workers, tc.blocksPerMinute)

			ctx, cancel := context.WithCancel(context.Background())
			if tc.cancelDelay == 0 {
				cancel()
			} else {
				go func() {
					time.Sleep(tc.cancelDelay)
					cancel()
				}()
			}

			var (
				processed []int64
				mu        sync.Mutex
				callback  func(blockNum int64)
			)
			if tc.trackProcessed {
				callback = func(blockNum int64) {
					mu.Lock()
					processed = append(processed, blockNum)
					mu.Unlock()
				}
			}

			err := p.ProcessBlocks(ctx, tc.startBlock, callback)
			assert.ErrorIs(t, err, context.Canceled)

			if tc.trackProcessed {
				mu.Lock()
				t.Logf("Processed %d blocks before cancellation", len(processed))
				mu.Unlock()
			}
		})
	}
}

// ---------------------------------------------------------------------------.
// ProcessBlocks - tooFarAhead throttle paths.
// ---------------------------------------------------------------------------.

func TestProcessBlocks_TooFarAhead(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		slowAfter   int64
		slowDelay   time.Duration
		timeout     time.Duration
		cancelDelay time.Duration
		startBlock  int64
		blockBase   int64
	}{
		{name: "TooFarAhead", slowAfter: 3, slowDelay: 200 * time.Millisecond, cancelDelay: 2 * time.Second, startBlock: 3001, blockBase: 3000},
		{name: "CancelDuringTooFarAhead", slowAfter: 0, slowDelay: 2 * time.Second, timeout: 1 * time.Second, startBlock: 9001, blockBase: 0xbeef},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger.InitConsoleOnly(true)

			td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))

			var callCount atomic.Int64
			rpcServer := newMockRPCServer(func(method string, params json.RawMessage) (any, error) {
				switch method {
				case ethGetBlockByNumber:
					n := callCount.Add(1)
					if tc.slowAfter == 0 || n > tc.slowAfter {
						time.Sleep(tc.slowDelay)
					}
					num := fmt.Sprintf("0x%x", tc.blockBase+n)
					if requested, ok := requestedBlockNumber(params); ok {
						num = fmt.Sprintf("0x%x", requested)
					}
					return fullBlockResponse(num, nil), nil
				case ethGetBlockReceipts:
					return []any{}, nil
				default:
					return "0x1", nil
				}
			})
			defer rpcServer.Close()

			fetcher, converter, blockHandler := newTestProcessor(t, td, rpcServer.URL, 2)

			p := NewConcurrentBlockProcessor(fetcher, converter, blockHandler, nil, 1, 0)

			var ctx context.Context
			var cancel context.CancelFunc
			if tc.timeout > 0 {
				ctx, cancel = context.WithTimeout(context.Background(), tc.timeout)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
				go func() {
					time.Sleep(tc.cancelDelay)
					cancel()
				}()
			}
			defer cancel()

			err := p.ProcessBlocks(ctx, tc.startBlock, nil)
			if tc.timeout > 0 {
				assert.ErrorIs(t, err, context.DeadlineExceeded)
			} else {
				assert.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// ProcessBlocks - out-of-order completion is committed in nonce order.
// ---------------------------------------------------------------------------

// TestProcessBlocks_OutOfOrderCompletion verifies that collectResults commits
// blocks strictly in ascending nonce order even when worker results arrive
// out of order. Block 1002 is artificially slowed so that 1003–1005 complete
// first; the hold-back loop must stash them in p.pending until 1002 arrives,
// then commit 1002→1005 in a single pass. Blocks ≥1006 are parked on
// ctx.Done() so collectResults sees exactly five results.
//
// This is a pure unit test: only mocks are used (no DefraDB, no
// RPC server). State is snapshotted BEFORE cancel() to avoid races with
// parked workers waking up after cancellation.
func TestProcessBlocks_OutOfOrderCompletion(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	mc := &testutils.MockFetcher{
		FetchBlockFn: func(ctx context.Context, height int64) (any, error) {
			switch {
			case height == 1002:
				// Slow 1002 so that workers 3/4/5 finish first, producing
				// out-of-order arrival at resultChan.
				time.Sleep(250 * time.Millisecond)
				return fmt.Sprintf("0x%x", height), nil
			case height >= 1006:
				// Park extra blocks so collectResults sees no result beyond 1005.
				<-ctx.Done()
				return nil, ctx.Err()
			default:
				return fmt.Sprintf("0x%x", height), nil
			}
		},
	}

	mcConv := &testutils.MockConverter{
		ConvertFn: func(_ context.Context, _ any) (chains.ConversionResult, error) {
			return chains.ConversionResult{}, nil
		},
	}

	p := NewConcurrentBlockProcessor(mc, mcConv, &mockBlockStorer{}, nil, 4, 0)

	var (
		mu        sync.Mutex
		committed []int64
		done      = make(chan struct{})
	)
	callback := func(blockNum int64) {
		mu.Lock()
		committed = append(committed, blockNum)
		if len(committed) == 5 {
			close(done)
		}
		mu.Unlock()
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- p.ProcessBlocks(ctx, 1001, callback)
	}()

	// Wait for all 5 callbacks to fire (settled state).
	<-done

	// Race-free snapshot: capture processor state BEFORE cancel() so parked
	// workers (≥1006) waking up after cancel can't mutate pending/nextToCommit.
	p.pendingMu.Lock()
	snapNextToCommit := p.nextToCommit
	snapPendingLen := len(p.pending)
	p.pendingMu.Unlock()

	mu.Lock()
	snapCommitted := append([]int64(nil), committed...)
	mu.Unlock()

	cancel()
	err := <-errCh

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int64(1006), snapNextToCommit, "nextToCommit should have advanced past all 5 blocks")
	assert.Empty(t, snapPendingLen, "pending map should be drained after ordered commit")
	assert.Equal(t, []int64{1001, 1002, 1003, 1004, 1005}, snapCommitted,
		"committed blocks should be in strict nonce order despite out-of-order arrival")
}

// ---------------------------------------------------------------------------.
// ProcessBlocks - always-succeed (existing path) and always-fail (exhaustion).
// ---------------------------------------------------------------------------.

func TestProcessBlocks_ErrorAndExisting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		alwaysFail       bool
		blockHex         string
		timeout          time.Duration
		wantMinProcessed int64
	}{
		{name: "ExistingBlockPath", blockHex: "0x186a0", timeout: 2 * time.Second, wantMinProcessed: 1},
		{name: "BlockFetchExhaustion", alwaysFail: true, timeout: 10 * time.Second, wantMinProcessed: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger.InitConsoleOnly(true)

			td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))

			rpcServer := newMockRPCServer(func(method string, _ json.RawMessage) (any, error) {
				switch method {
				case ethGetBlockByNumber:
					if tc.alwaysFail {
						return nil, fmt.Errorf("persistent RPC error")
					}
					return fullBlockResponse(tc.blockHex, nil), nil
				case ethGetBlockReceipts:
					return []any{}, nil
				default:
					return "0x1", nil
				}
			})
			defer rpcServer.Close()

			fetcher, converter, blockHandler := newTestProcessor(t, td, rpcServer.URL, 2)

			p := NewConcurrentBlockProcessor(fetcher, converter, blockHandler, nil, 1, 0)

			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()

			var processedBlocks atomic.Int64
			err := p.ProcessBlocks(ctx, 100000, func(_ int64) {
				processedBlocks.Add(1)
			})

			assert.Error(t, err)
			if tc.wantMinProcessed > 0 {
				assert.GreaterOrEqual(t, processedBlocks.Load(), tc.wantMinProcessed)
			}
		})
	}
}

// ---------------------------------------------------------------------------.
// ProcessBlocks - shutdown drains signer goroutines before returning.
// ---------------------------------------------------------------------------.

// TestProcessBlocks_ShutdownDrainsSigners proves the production shutdown
// ordering: ProcessBlocks must not return until every spawned SignExisting
// goroutine has finished, even after the context is canceled. Under the
// raw-`go` mutation (signWg tracking reverted), ProcessBlocks returns while
// the signer is still parked - reintroducing the badger "Unclosed iterator"
// panic once the defra node is closed underneath it. Pure mocks: no DefraDB,
// no RPC server.
func TestProcessBlocks_ShutdownDrainsSigners(t *testing.T) {
	t.Parallel()

	signerStarted := make(chan struct{}, 8)
	releaseSigner := make(chan struct{})

	mc := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, height int64) (any, error) {
			return fmt.Sprintf("0x%x", height), nil
		},
	}

	mcConv := &testutils.MockConverter{
		ConvertFn: func(_ context.Context, _ any) (chains.ConversionResult, error) {
			return chains.ConversionResult{}, nil
		},
	}

	storer := &mockBlockStorer{
		storeFn: func(_ context.Context, _ chains.ConversionResult) (*defra.BlockCreationResult, error) {
			return nil, errors.New("already exists")
		},
		signExistingFn: func(_ context.Context, _ chains.ConversionResult, _ string, _ int64) (string, error) {
			select {
			case signerStarted <- struct{}{}:
			default:
			}
			<-releaseSigner
			return "mock-sig-id", nil
		},
	}

	p := NewConcurrentBlockProcessor(mc, mcConv, storer, nil, 1, 0)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- p.ProcessBlocks(ctx, 1, nil)
	}()

	// Wait until at least one signer goroutine is running and parked.
	select {
	case <-signerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a signer goroutine to start")
	}

	cancel()

	// ProcessBlocks must not return while the signer is parked: shutdown
	// drains signWg before close(resultChan)/collectWg and before whatever
	// the caller does next (StopIndexing closes the defra node there).
	select {
	case err := <-errCh:
		t.Fatalf("ProcessBlocks returned while the signer goroutine was still running (err=%v) - shutdown does not drain signers", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(releaseSigner)
	select {
	case err := <-errCh:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("ProcessBlocks did not return after the signer finished")
	}
}

// ---------------------------------------------------------------------------.
// Skipped-height tests: chains.ErrHeightSkipped must never enter the retry
// machinery, and the skip must advance the run without storing, signing, or
// re-fetching.
// ---------------------------------------------------------------------------.

// TestCheckedForDispatch_SkippedHeightRecordsHole pins the collector-side
// skip behavior: a skipped fetch is not a failure (no failure metric is
// touched), it records an apply hole so the cursor can advance past the
// height, and it returns nil so nothing is ever handed to the store pool.
func TestCheckedForDispatch_SkippedHeightRecordsHole(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	p := &ConcurrentBlockProcessor{
		applyHoles: make(map[int64]struct{}),
	}

	next := &BlockResult{
		BlockNum: 7,
		Error:    fmt.Errorf("slot 7 below confirmed tip 9: %w", chains.ErrHeightSkipped),
	}

	out := p.checkedForDispatch(context.Background(), next)
	require.Nil(t, out, "a skipped height must never be dispatched to the store pool")
	assert.Contains(t, p.applyHoles, int64(7), "the cursor must be able to advance past the skipped height")
	assert.Equal(t, int64(7), p.lastCheckedNum)
	assert.Empty(t, p.lastCheckedHash, "a skip leaves no hash to chain from")
}

// TestResolveEpisodeItem_SkippedHeightBridges pins the confirmation-wait
// skip behavior: a skipped height inside a parked wait is consumed and the
// episode state (anchor, last parked hash, refill budget) stays untouched so
// the next chained item verifies against the pre-skip hash.
func TestResolveEpisodeItem_SkippedHeightBridges(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	mock := &testutils.MockFetcher{}
	p := NewConcurrentBlockProcessor(mock, nil, nil, nil, 1, 0)
	ep := &reorgEpisode{
		baseHeight:     10,
		baseParentHash: "hash-9",
		lastParkedHash: "hash-9",
	}
	p.pendingMu.Lock()
	p.episode = ep
	p.pendingMu.Unlock()

	item := &BlockResult{BlockNum: 11, Error: chains.ErrHeightSkipped}

	p.resolveEpisodeItem(context.Background(), item, func(_ int64) {
		t.Error("onBlockProcessed must not fire for a skipped height")
	})

	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()
	assert.NotNil(t, p.episode, "a skipped height must not finalize or open the episode")
	assert.Nil(t, p.fatalErr)
	assert.Equal(t, "hash-9", ep.lastParkedHash, "the wait must keep chaining against the pre-skip hash")
	assert.Equal(t, int64(10), ep.baseHeight, "the anchor must stay on the mismatch height")
	assert.Equal(t, 0, ep.gapRefills, "a pre-classified skip bridges before any refill runs")
}

// TestResolveEpisodeItem_SkippedRefillBridges pins the refill path: when the
// wait re-fetches an unusable verification point and the refetch itself
// classifies as skipped, the wait bridges instead of failing the episode as
// fatal.
func TestResolveEpisodeItem_SkippedRefillBridges(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	skip := func(_ context.Context, _ int64) (any, error) {
		return nil, chains.ErrHeightSkipped
	}

	// The unusable parked item refetches into a fresh skip instead of a
	// usable block: the wait must bridge, not fail.
	var calls atomic.Int64
	mock := &testutils.MockFetcher{
		FetchBlockFn: func(ctx context.Context, height int64) (any, error) {
			calls.Add(1)
			return skip(ctx, height)
		},
	}
	p := NewConcurrentBlockProcessor(mock, nil, nil, nil, 1, 0)
	ep := &reorgEpisode{
		baseHeight:     10,
		baseParentHash: "hash-9",
		lastParkedHash: "hash-9",
	}
	p.pendingMu.Lock()
	p.episode = ep
	p.pendingMu.Unlock()

	item := &BlockResult{BlockNum: 11, Error: errors.New("fetch failed")}

	p.resolveEpisodeItem(context.Background(), item, nil)

	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()
	assert.NotNil(t, p.episode, "the skip verdict re-enters the episode rules and the wait stays open")
	assert.Nil(t, p.fatalErr, "a skipped refill must never fail the episode as fatal")
	assert.Equal(t, int64(10), ep.baseHeight, "the anchor must stay on the mismatch height")
	assert.Equal(t, "hash-9", ep.lastParkedHash, "the wait must keep chaining against the pre-skip hash")
	assert.Equal(t, 1, ep.gapRefills, "the refill ticks its budget before the skip verdict")
	assert.Equal(t, int64(1), calls.Load(), "the skip verdict comes back before the retry machinery spins")
}

// TestRefillEpisodeGap_SkippedNotFatal pins the refill contract directly: a
// skipped refetch hands the verdict back for the episode rules to bridge, it
// does not fail the wait, and it releases pendingMu.
func TestRefillEpisodeGap_SkippedNotFatal(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)

	mock := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, _ int64) (any, error) {
			return nil, chains.ErrHeightSkipped
		},
	}
	p := NewConcurrentBlockProcessor(mock, nil, nil, nil, 1, 0)
	ep := &reorgEpisode{baseHeight: 10, gapRefills: 1}
	p.pendingMu.Lock()
	p.episode = ep
	p.pendingMu.Unlock()

	item := &BlockResult{BlockNum: 11}
	p.pendingMu.Lock() // refillEpisodeGap is called with pendingMu held
	fresh, stop, fatal := p.refillEpisodeGap(context.Background(), ep, item)

	assert.False(t, fatal)
	assert.False(t, stop)
	require.NotNil(t, fresh)
	require.ErrorIs(t, fresh.Error, chains.ErrHeightSkipped)
	assert.Equal(t, 2, ep.gapRefills, "the refill ticks its budget before the skip verdict")
	assert.Nil(t, p.fatalErr)

	// Always returns with pendingMu released: TryLock proves it.
	assert.True(t, p.pendingMu.TryLock(), "refillEpisodeGap must release pendingMu on the skip path")
	p.pendingMu.Unlock()
}
