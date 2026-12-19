package solana

import (
	"context"
	stderrors "errors"
	"fmt"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// nextBlockGetter returns the lowest slot above slot that holds a block, and that block's parent slot: Client.NextBlock
// on the main endpoint, Client.NextBlockFromArchive on the archive endpoint.
type nextBlockGetter func(ctx context.Context, slot uint64) (next, parent uint64, err error)

// fetchFinalBlock reads the block at slot in tokens mode, where the client reads at the finalized commitment. A slot
// below the main endpoint's ledger floor is read from the archive endpoint. When the endpoint that was read has no
// block at slot, checkSkipped decides whether the chain skipped it.
func (f *Fetcher) fetchFinalBlock(ctx context.Context, slot uint64) (*Block, error) {
	block, err := f.client.GetBlock(ctx, slot)
	nextBlock := nextBlockGetter(f.client.NextBlock)
	if stderrors.Is(err, errBlockCleanedUp) {
		block, err = f.client.GetBlockFromArchive(ctx, slot)
		nextBlock = f.client.NextBlockFromArchive
	}
	switch {
	case err == nil:
		return block, nil
	case isMissingSlotError(err):
		return nil, checkSkipped(ctx, slot, err, nextBlock)
	}
	return nil, markUnavailable(fmt.Errorf("slot %d: %w", slot, err))
}

// checkSkipped returns chains.ErrHeightSkipped when the first block above slot has its parent below slot: that block
// is final, so the chain moved past slot without a block. Any other outcome wraps missing, the error of the read that
// found no block at slot: the endpoint lacks a block it should have, or has no final block above slot yet, and a later
// read can tell.
func checkSkipped(ctx context.Context, slot uint64, missing error, nextBlock nextBlockGetter) error {
	next, parent, err := nextBlock(ctx, slot)
	if err != nil {
		return markUnavailable(fmt.Errorf("slot %d: %w; read the block after it: %w", slot, missing, err))
	}
	if parent < slot {
		return fmt.Errorf("slot %d: block %d has parent %d: %w", slot, next, parent, chains.ErrHeightSkipped)
	}
	return fmt.Errorf("slot %d: %w; block %d has parent %d", slot, missing, next, parent)
}

// markUnavailable wraps err with chains.ErrNodeUnavailable when waiting on the endpoint clears it: a 429, 502, 503 or
// 504 answer, or a connection that timed out, was refused, reset or closed, or hit a temporary DNS failure.
func markUnavailable(err error) error {
	httpErr, isHTTP := stderrors.AsType[*httpStatusError](err)
	if (isHTTP && chains.StatusUnavailable(httpErr.status)) || chains.ConnectionUnavailable(err) {
		return fmt.Errorf("%w: %w", chains.ErrNodeUnavailable, err)
	}
	return err
}
