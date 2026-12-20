package migrate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	node "github.com/shinzonetwork/shinzo-generator-client/pkg/defrasdk"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/sourcenetwork/defradb/client"
	"github.com/stretchr/testify/require"
)

var errFake = errors.New("fake failure")

type fakeDocIDs struct{ cols *evm.CollectionNames }

func (f fakeDocIDs) GetDocIDsByBlockRange(_ context.Context, _ *node.Node, from, _ int64) (map[string][]string, error) {
	return map[string][]string{
		f.cols.Block:             {fmt.Sprintf("block-%d", from)},
		f.cols.Transaction:       {fmt.Sprintf("tx-%d", from)},
		f.cols.Log:               nil,
		f.cols.BlockSignature:    {"sig"},
		f.cols.SnapshotSignature: {"snapsig"},
	}, nil
}

type fakeBlocks struct {
	got     []defra.ResignInput
	dropped []string
	err     error
}

func (f *fakeBlocks) DropBlockSignatures(_ context.Context, _ string, docIDs []string) error {
	f.dropped = append(f.dropped, docIDs...)
	return nil
}

func (f *fakeBlocks) ResignBlock(_ context.Context, in defra.ResignInput) error {
	f.got = append(f.got, in)
	return f.err
}

type fakeFiles struct {
	got     []string
	dropped []string
	err     error
}

func (f *fakeFiles) DropSignature(_ context.Context, name string) {
	f.dropped = append(f.dropped, name)
}

func (f *fakeFiles) ResignFile(_ context.Context, name string) error {
	f.got = append(f.got, name)
	return f.err
}

// addSig stores a BlockSignature doc over the two docs fakeDocIDs has and returns its docID. root
// keeps docIDs apart.
func addSig(t *testing.T, td *testutils.TestDefraDB, col string, block int64, root string) string {
	t.Helper()
	return addDoc(t, td, col, map[string]any{"blockNumber": block, "blockHash": "0xhash", "merkleRoot": root, "cidCount": 2})
}

func addDoc(t *testing.T, td *testutils.TestDefraDB, col string, data map[string]any) string {
	t.Helper()
	ctx := context.Background()
	txn, err := td.Node.DB.NewTxn(false)
	require.NoError(t, err)
	c, err := txn.GetCollectionByName(ctx, col)
	require.NoError(t, err)
	doc, err := client.NewDocFromMap(ctx, data, c.Version())
	require.NoError(t, err)
	require.NoError(t, c.AddDocument(ctx, doc))
	require.NoError(t, txn.Commit())
	return doc.ID().String()
}

func TestFinish(t *testing.T) {
	cols := evm.NewCollectionNames(evm.DefaultCollectionPrefix)

	tests := []struct {
		name       string
		noPayload  bool
		blockErr   error
		fileErr    error
		wantErr    bool
		wantBlocks []int64
		wantFiles  int
	}{
		{name: "signs blocks and files", wantBlocks: []int64{3, 5}, wantFiles: 2},
		{name: "missing payload", noPayload: true, wantErr: true},
		{name: "block fails", blockErr: errFake, wantErr: true, wantBlocks: []int64{3}},
		{name: "file fails", fileErr: errFake, wantErr: true, wantBlocks: []int64{3, 5}, wantFiles: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := testutils.SetupTestDefraDB(t, cols)
			sig5a := addSig(t, td, cols.BlockSignature, 5, "a")
			sig3 := addSig(t, td, cols.BlockSignature, 3, "b")
			sig5b := addSig(t, td, cols.BlockSignature, 5, "c")
			for _, f := range []string{"snapshot_1_10.kvsnap.gz", "snapshot_21_30.kvsnap.gz"} {
				addDoc(t, td, cols.SnapshotSignature, map[string]any{"snapshotFile": f, "merkleRoot": "r"})
			}

			work := filepath.Join(t.TempDir(), ".defra.migrate")
			p := &Pending{workDir: work}
			if !tt.noPayload {
				writeSnapshot(t, p.PayloadPath(), 2)
			}
			snapDir := t.TempDir()
			writeSnapshot(t, filepath.Join(snapDir, "snapshot_1_10.kvsnap.gz"), 2)
			writeSnapshot(t, filepath.Join(snapDir, "snapshot_11_20.kvsnap.gz"), 2)
			require.NoError(t, os.WriteFile(filepath.Join(snapDir, "other.txt"), []byte("x"), 0o600))

			blocks := &fakeBlocks{err: tt.blockErr}
			files := &fakeFiles{err: tt.fileErr}
			err := p.Finish(context.Background(), FinishInput{
				Node:        td.Node,
				Collections: cols,
				DocIDs:      fakeDocIDs{cols: cols},
				Blocks:      blocks,
				Snapshots:   files,
				SnapshotDir: snapDir,
			})

			var gotBlocks []int64
			for _, in := range blocks.got {
				gotBlocks = append(gotBlocks, in.BlockNumber)
			}
			require.Equal(t, tt.wantBlocks, gotBlocks)
			require.Len(t, files.got, tt.wantFiles)

			_, statErr := os.Stat(work)
			if tt.wantErr {
				require.Error(t, err)
				if tt.noPayload {
					require.True(t, os.IsNotExist(statErr))
					return
				}
				require.NoError(t, statErr, "work dir kept so a restart resumes")
				return
			}
			require.NoError(t, err)
			require.True(t, os.IsNotExist(statErr), "work dir removed")
			require.Equal(t, []string{"snapshot_21_30.kvsnap.gz"}, files.dropped, "set aside file's signature dropped")

			b3, b5 := blocks.got[0], blocks.got[1]
			require.Equal(t, []string{sig3}, b3.OldSignatures)
			require.ElementsMatch(t, []string{sig5a, sig5b}, b5.OldSignatures)
			require.Equal(t, cols.BlockSignature, b5.SignatureCollection)
			require.Equal(t, "0xhash", b5.BlockHash)
			require.ElementsMatch(t, []string{"block-5", "tx-5"}, b5.DocIDs, "signature docs and empty collections skipped")
			require.ElementsMatch(t, []string{cols.Block, cols.Transaction}, b5.Collections)
		})
	}
}

func TestFinish_BlocksNotSignedAgain(t *testing.T) {
	cols := evm.NewCollectionNames(evm.DefaultCollectionPrefix)

	tests := []struct {
		name       string
		tokensMode bool
		cidCount   int
		wantSigned int
		wantDrop   bool
	}{
		{name: "whole block", cidCount: 2, wantSigned: 1},
		{name: "old signature without a count", cidCount: 0, wantSigned: 1},
		{name: "half pruned block", cidCount: 3, wantDrop: true},
		{name: "tokens mode attestation", tokensMode: true, cidCount: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := testutils.SetupTestDefraDB(t, cols)
			sig := addDoc(t, td, cols.BlockSignature, map[string]any{"blockNumber": 7, "blockHash": "0xhash", "cidCount": tt.cidCount})
			p := &Pending{workDir: filepath.Join(t.TempDir(), ".defra.migrate")}
			writeSnapshot(t, p.PayloadPath(), 2)

			blocks := &fakeBlocks{}
			require.NoError(t, p.Finish(context.Background(), FinishInput{
				Node:        td.Node,
				Collections: cols,
				DocIDs:      fakeDocIDs{cols: cols},
				Blocks:      blocks,
				TokensMode:  tt.tokensMode,
			}))

			require.Len(t, blocks.got, tt.wantSigned)
			if tt.wantDrop {
				require.Equal(t, []string{sig}, blocks.dropped)
			} else {
				require.Empty(t, blocks.dropped)
			}
		})
	}
}
