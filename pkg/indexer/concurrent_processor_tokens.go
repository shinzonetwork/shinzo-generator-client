package indexer

import (
	"context"
	"fmt"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"

	stderrors "errors"
)

// DispatchFinalizedOnly bounds dispatch at the height the fetcher reports as finalized, so no
// block a reorg can still replace is indexed. Dispatch asks for that height every poll, or every
// FinalizedPollInterval when poll is 0. Call it before ProcessBlocks.
func (p *ConcurrentBlockProcessor) DispatchFinalizedOnly(poll time.Duration) {
	p.finalizedOnly = true
	p.finalizedPoll = poll
	if poll == 0 {
		p.finalizedPoll = FinalizedPollInterval
	}
}

// RetryFailedHeights makes a height whose fetch, convert or store failed retry in place, and stores
// nothing DefaultWorkersAhead*workers or more above it before it. A height that keeps failing for
// StuckHeightLimit, not counting time the node is unavailable, stops the run with ErrHeightStuck.
// A store refusal that retrying cannot clear stops the run at once. A height the fetcher reports as
// skipped is not retried, and the run moves on past it. Call it before ProcessBlocks.
func (p *ConcurrentBlockProcessor) RetryFailedHeights() {
	p.retryFailedHeights = true
	p.stuckHeightLimit = StuckHeightLimit
}

// StopOnReorg makes a detected reorg stop the run with ErrReorgStopped instead of rolling the
// orphaned heights back, so nothing stored is deleted. Call it before ProcessBlocks.
func (p *ConcurrentBlockProcessor) StopOnReorg() {
	p.stopOnReorg = true
}

// stoppedForReorg stops the run on signal when the processor stops on reorgs, and reports whether
// it did. detectedAt is the held-back height whose continuity check failed; it feeds the reorg
// stats with depth 0, since no fork point is resolved on a stop.
func (p *ConcurrentBlockProcessor) stoppedForReorg(signal reorgSignal, detectedAt int64) bool {
	if !p.stopOnReorg {
		return false
	}
	p.reportReorg(detectedAt, 0)
	p.failRun(fmt.Errorf("%w: stored block %d has hash %s, the chain has %s", ErrReorgStopped,
		signal.rollbackFrom, signal.orphanHash, signal.chainHash))
	return true
}

// retryInPlace calls attempt and, when failed heights are retried in place, again until it
// succeeds, ctx is done, the height is skipped, or a store is refused in a way retrying cannot
// clear. The wait between attempts starts at FailedHeightRetryDelay and doubles up to
// MaxFailedHeightRetryDelay. Once the height has failed for stuckHeightLimit, not counting time
// the node is unavailable, the run stops with ErrHeightStuck. Each failure logs a Warn until the
// height has failed for stuckHeightReportInterval; after that it logs an Error at most once per
// interval, and an Info when the height succeeds. It returns the last result.
func (p *ConcurrentBlockProcessor) retryInPlace(ctx context.Context, attempt func() *BlockResult) *BlockResult {
	result := attempt()
	height, failures := result.BlockNum, int64(0)
	failingSince, stuckSince := time.Now(), time.Now()
	delay := FailedHeightRetryDelay
	var lastReport time.Time
	defer func() {
		if failures > 0 {
			p.recordRetry(ctx, height, 0)
		}
		if !lastReport.IsZero() && result.Error == nil {
			logger.Sugar.Infof("Block %d succeeded after failing for %v", height, time.Since(failingSince).Round(time.Second))
		}
	}()
	for p.retryFailedHeights && result.Error != nil && !errors.IsErrDocumentDeleted(result.Error) &&
		!stderrors.Is(result.Error, defra.ErrStoredHeaderDiffers) &&
		!stderrors.Is(result.Error, chains.ErrHeightSkipped) && ctx.Err() == nil {
		failures++
		p.recordRetry(ctx, height, failures)
		if stderrors.Is(result.Error, chains.ErrNodeUnavailable) {
			stuckSince = time.Now()
		} else if stuck := time.Since(stuckSince); stuck >= p.stuckHeightLimit {
			p.failRun(fmt.Errorf("%w: block %d has failed for %v: %w", ErrHeightStuck, result.BlockNum,
				stuck.Round(time.Second), result.Error))
			return result
		}
		if failing := time.Since(failingSince); failing < stuckHeightReportInterval {
			logger.Sugar.Warnf("Block %d failed, retrying in %v: %v", result.BlockNum, delay, result.Error)
		} else if time.Since(lastReport) >= stuckHeightReportInterval {
			logger.Sugar.Errorf("Block %d has failed for %v and is still being retried: %v", height, failing.Round(time.Second), result.Error)
			lastReport = time.Now()
		}
		select {
		case <-ctx.Done():
			return result
		case <-time.After(delay):
		}
		delay = min(2*delay, MaxFailedHeightRetryDelay) //nolint:mnd
		result = attempt()
	}
	return result
}

// recordRetry notes that height has failed failures times and is being retried in place, or, with
// failures 0, that it no longer is, and sets the retry gauges to the lowest such height and its
// failures, or to 0 when no height is being retried.
func (p *ConcurrentBlockProcessor) recordRetry(ctx context.Context, height, failures int64) {
	p.retryMu.Lock()
	defer p.retryMu.Unlock()
	if failures == 0 {
		delete(p.retrying, height)
	} else {
		p.retrying[height] = failures
	}
	var lowest, lowestFailures int64
	for h, n := range p.retrying {
		if lowest == 0 || h < lowest {
			lowest, lowestFailures = h, n
		}
	}
	p.metrics.retryHeight.Record(ctx, lowest)
	p.metrics.retryFailures.Record(ctx, lowestFailures)
}

// waitForFinalized returns once the fetcher reports height as finalized, asking every
// finalizedPoll, or with ctx's error once ctx is done.
func (p *ConcurrentBlockProcessor) waitForFinalized(ctx context.Context, height int64) error {
	for height > p.finalized {
		finalized, err := p.fetcher.FetchFinalizedBlockNumber(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			logger.Sugar.Warnf("Block %d waits for dispatch: finalized height unknown: %v", height, err)
		} else {
			p.finalized = finalized
			if height <= finalized {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.finalizedPoll):
		}
	}
	return nil
}
