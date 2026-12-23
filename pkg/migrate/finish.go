package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	node "github.com/shinzonetwork/shinzo-generator-client/pkg/defrasdk"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/snapshot"
)

// progressEvery is how many re-signed blocks go by between progress logs.
const progressEvery = 1000

// docIDFinder finds a block range's docs, by collection.
type docIDFinder interface {
	GetDocIDsByBlockRange(ctx context.Context, n *node.Node, from, to int64) (map[string][]string, error)
}

type blockResigner interface {
	ResignBlock(ctx context.Context, in defra.ResignInput) error
	DropBlockSignatures(ctx context.Context, collection string, docIDs []string) error
}

type fileResigner interface {
	ResignFile(ctx context.Context, filename string) error
	DropSignature(ctx context.Context, filename string)
}

// FinishInput is what Finish needs. ctx must carry the node identity, which signs.
type FinishInput struct {
	Node        *node.Node
	Collections chains.Collections
	DocIDs      docIDFinder
	Blocks      blockResigner
	// TokensMode keeps block attestations as they are: they sign a statement, not CIDs.
	TokensMode bool
	// Snapshots re-signs snapshot files in SnapshotDir. Both are unset when snapshots are off.
	Snapshots   fileResigner
	SnapshotDir string
}

// Finish imports the export, signs every migrated block and snapshot again and ends the migration.
func (p *Pending) Finish(ctx context.Context, in FinishInput) error {
	if _, err := snapshot.ImportKV(ctx, in.Node, p.PayloadPath()); err != nil {
		return fmt.Errorf("import Go store export: %w", err)
	}
	n, files := 0, 0
	var err error
	if !in.TokensMode {
		if n, err = resignBlocks(ctx, in); err != nil {
			return err
		}
	}
	if in.Snapshots != nil && in.SnapshotDir != "" {
		if files, err = resignSnapshots(ctx, in); err != nil {
			return err
		}
	}
	if err := p.done(); err != nil {
		return fmt.Errorf("remove work dir: %w", err)
	}
	logger.Sugar.Infof("Migration: done, %d blocks and %d snapshots signed again", n, files)
	return nil
}

// resignSnapshots drops the signatures of files set aside, signs the rest again and returns how
// many it signed.
func resignSnapshots(ctx context.Context, in FinishInput) (int, error) {
	paths, err := filepath.Glob(filepath.Join(in.SnapshotDir, snapshotGlob))
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(paths))
	for _, p := range paths {
		names = append(names, filepath.Base(p))
	}
	sigs, err := snapshot.QuerySnapshotSignatures(ctx, in.Node, in.Collections.SnapshotSignatureCollection())
	if err != nil {
		return 0, fmt.Errorf("query snapshot signatures: %w", err)
	}
	for name := range sigs {
		if !slices.Contains(names, name) {
			in.Snapshots.DropSignature(ctx, name)
		}
	}
	for _, name := range names {
		if err := in.Snapshots.ResignFile(ctx, name); err != nil {
			return 0, fmt.Errorf("re-sign snapshot: %w", err)
		}
	}
	return len(names), nil
}

// oldSignature is a migrated BlockSignature doc.
type oldSignature struct {
	DocID       string `json:"_docID"`
	BlockNumber int64  `json:"blockNumber"`
	BlockHash   string `json:"blockHash"`
	CIDCount    int    `json:"cidCount"`
}

// resignBlocks signs every whole block that came with a BlockSignature again and returns how many.
// An interrupted prune can leave a signature with only part of its block, so one with fewer docs
// than the signature covered loses the signature instead.
func resignBlocks(ctx context.Context, in FinishInput) (int, error) {
	sigCol := in.Collections.BlockSignatureCollection()
	old, err := oldSignatures(ctx, in.Node, sigCol)
	if err != nil {
		return 0, err
	}
	skip := []string{sigCol, in.Collections.SnapshotSignatureCollection()}
	byBlock := map[int64][]oldSignature{}
	var blocks []int64
	for _, s := range old {
		if _, ok := byBlock[s.BlockNumber]; !ok {
			blocks = append(blocks, s.BlockNumber)
		}
		byBlock[s.BlockNumber] = append(byBlock[s.BlockNumber], s)
	}
	slices.Sort(blocks)

	signed := 0
	for i, b := range blocks {
		byCol, err := in.DocIDs.GetDocIDsByBlockRange(ctx, in.Node, b, b)
		if err != nil {
			return signed, fmt.Errorf("block %d docs: %w", b, err)
		}
		var docIDs, cols []string
		for col, ids := range byCol {
			if slices.Contains(skip, col) || len(ids) == 0 {
				continue
			}
			cols = append(cols, col)
			docIDs = append(docIDs, ids...)
		}
		sigs := byBlock[b]
		oldIDs := make([]string, 0, len(sigs))
		want := 1
		for _, s := range sigs {
			oldIDs = append(oldIDs, s.DocID)
			want = max(want, s.CIDCount)
		}
		if len(docIDs) < want {
			logger.Sugar.Warnf("Migration: block %d has %d of its %d docs, dropping its signature", b, len(docIDs), want)
			if err := in.Blocks.DropBlockSignatures(ctx, sigCol, oldIDs); err != nil {
				return signed, fmt.Errorf("block %d: %w", b, err)
			}
			continue
		}
		err = in.Blocks.ResignBlock(ctx, defra.ResignInput{
			BlockNumber:         b,
			BlockHash:           sigs[0].BlockHash,
			DocIDs:              docIDs,
			Collections:         cols,
			SignatureCollection: sigCol,
			OldSignatures:       oldIDs,
		})
		if err != nil {
			return signed, err
		}
		signed++
		if (i+1)%progressEvery == 0 {
			logger.Sugar.Infof("Migration: went through %d of %d blocks", i+1, len(blocks))
		}
	}
	return signed, nil
}

// oldSignatures reads every BlockSignature before any is replaced, so new ones aren't picked up.
func oldSignatures(ctx context.Context, n *node.Node, col string) ([]oldSignature, error) {
	res := n.DB.ExecRequest(ctx, fmt.Sprintf("query { %s { _docID blockNumber blockHash cidCount } }", col))
	if len(res.GQL.Errors) > 0 {
		return nil, fmt.Errorf("query %s: %w", col, res.GQL.Errors[0])
	}
	raw, err := json.Marshal(res.GQL.Data)
	if err != nil {
		return nil, err
	}
	var data map[string][]oldSignature
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("decode %s: %w", col, err)
	}
	return data[col], nil
}
