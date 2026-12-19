package solana

import (
	"context"
	stderrors "errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// In tokens mode a slot with no block is skipped only when the first block above it has its parent below it, on the
// endpoint that was read. Anything else is retried, and errors that waiting on the endpoint clears are marked so.
func TestFetcher_FetchBlock_TokensMode(t *testing.T) {
	t.Parallel()
	const slot = 102
	rateLimited := &httpStatusError{status: http.StatusTooManyRequests}
	missing := func(context.Context, uint64) (*Block, error) { return nil, errSlotSkipped }
	// nextBlock is an endpoint's answer for the first block above the slot.
	type nextBlock struct {
		slot, parent uint64
		err          error
	}
	cases := []struct {
		name              string
		block, archive    func(context.Context, uint64) (*Block, error)
		next, archiveNext *nextBlock // nil when that endpoint's next block must not be read
		wantSkipped       bool
		wantUnavailable   bool
	}{
		{name: "the next block's parent is below the slot", block: missing, next: &nextBlock{slot: 105, parent: 101}, wantSkipped: true},
		{name: "the next block's parent is the slot", block: missing, next: &nextBlock{slot: 103, parent: slot}},
		{name: "no final block above the slot yet", block: missing, next: &nextBlock{err: errNoNextBlock}},
		{
			name:            "rate limited reading the block",
			block:           func(context.Context, uint64) (*Block, error) { return nil, rateLimited },
			wantUnavailable: true,
		},
		{name: "rate limited reading the next block", block: missing, next: &nextBlock{err: rateLimited}, wantUnavailable: true},
		{
			name:        "below the ledger floor, judged on the archive endpoint",
			block:       func(context.Context, uint64) (*Block, error) { return nil, errBlockCleanedUp },
			archive:     missing,
			archiveNext: &nextBlock{slot: 105, parent: 101},
			wantSkipped: true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			answer := func(endpoint string, next *nextBlock) nextBlockGetter {
				return func(_ context.Context, s uint64) (uint64, uint64, error) {
					require.NotNil(t, next, "the %s endpoint's next block was read", endpoint)
					require.Equal(t, uint64(slot), s)
					return next.slot, next.parent, next.err
				}
			}
			client := &fakeSlotClient{
				blockFn:       tt.block,
				archiveFn:     tt.archive,
				nextFn:        answer("main", tt.next),
				archiveNextFn: answer("archive", tt.archiveNext),
			}
			f := testFetcher(client)
			f.tokensMode = true

			_, err := f.FetchBlock(context.Background(), slot)
			require.Error(t, err)
			require.Equal(t, tt.wantSkipped, stderrors.Is(err, chains.ErrHeightSkipped), err)
			require.Equal(t, tt.wantUnavailable, stderrors.Is(err, chains.ErrNodeUnavailable), err)
		})
	}
}
