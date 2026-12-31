package solana

import (
	"context"
	stderrors "errors"
	"fmt"

	bin "github.com/gagliardetto/binary"
	solana "github.com/gagliardetto/solana-go"
	tokenprogram "github.com/gagliardetto/solana-go/programs/token"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

var (
	// errLedgerGap means the first block an endpoint has above a slot has its parent at the slot or above it. The
	// endpoint is missing blocks there, so having no block at the slot does not mean the chain skipped it.
	errLedgerGap = stderrors.New("the endpoint's ledger has a gap at the slot")
	// errNotMint means a listed token's address does not hold a mint of the token program.
	errNotMint = stderrors.New("token is not a mint of the token program")
)

// nextBlockGetter returns the lowest slot above slot that holds a block, and that block's parent slot: Client.NextBlock
// on the main endpoint, Client.NextBlockFromArchive on the archive endpoint.
type nextBlockGetter func(ctx context.Context, slot uint64) (next, parent uint64, err error)

// fetchFinalBlock reads the block at slot in tokens mode, where the client reads at the finalized commitment. A slot
// below the main endpoint's ledger floor, or in a gap of its ledger, is read from the archive endpoint.
func (f *Fetcher) fetchFinalBlock(ctx context.Context, slot uint64) (*Block, error) {
	block, err := readFinalBlock(ctx, slot, f.client.GetBlock, f.client.NextBlock)
	if !stderrors.Is(err, errBlockCleanedUp) && !stderrors.Is(err, errLedgerGap) {
		return block, err
	}
	block, archiveErr := readFinalBlock(ctx, slot, f.client.GetBlockFromArchive, f.client.NextBlockFromArchive)
	if archiveErr != nil {
		return nil, fmt.Errorf("%w; archive endpoint: %w", err, archiveErr)
	}
	return block, nil
}

// readFinalBlock reads the block at slot from one endpoint. When the endpoint has none, checkSkipped decides whether
// the chain skipped the slot.
func readFinalBlock(ctx context.Context, slot uint64, getBlock slotGetter, nextBlock nextBlockGetter) (*Block, error) {
	block, err := getBlock(ctx, slot)
	switch {
	case err == nil:
		return block, nil
	case isMissingSlotError(err):
		return nil, checkSkipped(ctx, slot, err, nextBlock)
	}
	return nil, markUnavailable(fmt.Errorf("slot %d: %w", slot, err))
}

// checkSkipped returns chains.ErrHeightSkipped when the first block above slot has its parent below slot: that block
// is final, so the chain moved past slot without a block. When its parent is slot or above, checkSkipped returns
// errLedgerGap. Every error except ErrHeightSkipped also wraps missing, the error from reading slot.
func checkSkipped(ctx context.Context, slot uint64, missing error, nextBlock nextBlockGetter) error {
	next, parent, err := nextBlock(ctx, slot)
	if err != nil {
		return markUnavailable(fmt.Errorf("slot %d: %w; read the block after it: %w", slot, missing, err))
	}
	if parent < slot {
		return fmt.Errorf("slot %d: block %d has parent %d: %w", slot, next, parent, chains.ErrHeightSkipped)
	}
	return fmt.Errorf("slot %d: %w; block %d has parent %d: %w", slot, missing, next, parent, errLedgerGap)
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

// checkMints returns an error naming the first of tokens whose address holds no mint of the token program.
func checkMints(ctx context.Context, client *Client, tokens []config.Token) error {
	keys := make([]solana.PublicKey, len(tokens))
	for i, t := range tokens {
		key, err := solana.PublicKeyFromBase58(t.Address)
		if err != nil {
			return fmt.Errorf("token %s: %w", t.Address, err)
		}
		keys[i] = key
	}
	_, accounts, err := client.GetFinalAccounts(ctx, keys, 0)
	if err != nil {
		return fmt.Errorf("read the listed tokens: %w", err)
	}
	for i, a := range accounts {
		if _, err := decodeMint(a); err != nil {
			return fmt.Errorf("token %s: %w", tokens[i].Address, err)
		}
	}
	return nil
}

// decodeMint decodes the mint in a. It returns errNotMint when a is nil, which means the account does not exist, or is
// not an initialized mint of the token program.
func decodeMint(a *Account) (tokenprogram.Mint, error) {
	var mint tokenprogram.Mint
	if a == nil || !a.Owner.Equals(solana.TokenProgramID) || len(a.Data) != tokenprogram.MINT_SIZE {
		return mint, errNotMint
	}
	if err := mint.UnmarshalWithDecoder(bin.NewBinDecoder(a.Data)); err != nil {
		return mint, err
	}
	if !mint.IsInitialized {
		return mint, errNotMint
	}
	return mint, nil
}
