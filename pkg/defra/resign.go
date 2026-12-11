package defra

import (
	"context"
	"errors"
	"fmt"

	"github.com/sourcenetwork/defradb/client"
)

// errCIDCount means a block's docs didn't all have a CID to sign.
var errCIDCount = errors.New("CID count doesn't match doc count")

// ResignInput is one migrated block to sign again.
type ResignInput struct {
	BlockNumber int64
	BlockHash   string
	// DocIDs are the block's data docs, the block doc included, found in Collections.
	DocIDs              []string
	Collections         []string
	SignatureCollection string
	// OldSignatures are the BlockSignature docIDs deleted once the new one is stored.
	OldSignatures []string
}

// ResignBlock stores a BlockSignature over the CIDs a block's docs have now, then deletes the old
// ones. Migrated docs are re-created, so the signature they came with names CIDs no node has.
func (h *BlockHandler) ResignBlock(ctx context.Context, in ResignInput) error {
	cids, err := h.waitForCIDs(ctx, in.BlockNumber, in.DocIDs, in.Collections)
	if err != nil {
		return fmt.Errorf("block %d: collect CIDs: %w", in.BlockNumber, err)
	}
	if len(cids) != len(in.DocIDs) {
		return fmt.Errorf("block %d: %d CIDs for %d docs: %w", in.BlockNumber, len(cids), len(in.DocIDs), errCIDCount)
	}
	if _, err := h.signBlockOverCIDs(ctx, in.BlockNumber, in.BlockHash, len(in.DocIDs), cids, in.SignatureCollection); err != nil {
		return fmt.Errorf("block %d: sign: %w", in.BlockNumber, err)
	}
	if len(in.OldSignatures) == 0 {
		return nil
	}

	txn, err := h.db.NewTxn(false)
	if err != nil {
		return fmt.Errorf("block %d: delete old signatures: %w", in.BlockNumber, err)
	}
	col, err := txn.GetCollectionByName(ctx, in.SignatureCollection)
	if err != nil {
		txn.Discard()
		return fmt.Errorf("block %d: get %s: %w", in.BlockNumber, in.SignatureCollection, err)
	}
	for _, raw := range in.OldSignatures {
		docID, err := client.NewDocIDFromString(raw)
		if err != nil {
			txn.Discard()
			return fmt.Errorf("block %d: old signature %s: %w", in.BlockNumber, raw, err)
		}
		if _, err := col.DeleteDocument(ctx, docID); err != nil {
			txn.Discard()
			return fmt.Errorf("block %d: delete old signature %s: %w", in.BlockNumber, raw, err)
		}
	}
	if err := txn.Commit(); err != nil {
		return fmt.Errorf("block %d: delete old signatures: %w", in.BlockNumber, err)
	}
	return nil
}
