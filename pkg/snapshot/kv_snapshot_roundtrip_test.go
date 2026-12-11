package snapshot

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/schema"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestKVSnapshotV2_BasicImportRoundtrip proves the hand-built v2 payload imports:
// every exported document comes back on a fresh in-memory node, reachable by its
// original _docID, with the same field values.
func TestKVSnapshotV2_BasicImportRoundtrip(t *testing.T) {
	s, td, ctx := newTestSnapshotterWithDB(t, 1000, 700, 702)

	require.NoError(t, s.createKVSnapshot(ctx, 700, 702))
	snapshotFile := filepath.Join(s.cfg.Dir, "snapshot_700_702.kvsnap.gz")

	cols := evm.NewCollectionNames(evm.DefaultCollectionPrefix)
	sdl, err := schema.LoadSchemaSDLForChain(cols)
	require.NoError(t, err)
	td2 := testutils.SetupTestDefraDBWithSchemaOpts(t, sdl, t.TempDir(), func(nb *options.NodeOptionsBuilder) {
		nb.Store().SetBadgerInMemory(true)
	})

	result, err := ImportKV(ctx, td2.Node, snapshotFile)
	require.NoError(t, err)
	assert.Equal(t, int64(700), result.StartBlock)
	assert.Equal(t, int64(702), result.EndBlock)

	want, err := newTestChainFromNode(t, td).GetDocIDsByBlockRange(ctx, td.Node, 700, 702)
	require.NoError(t, err)
	require.NotEmpty(t, want)

	got, err := newTestChainFromNode(t, td2).GetDocIDsByBlockRange(ctx, td2.Node, 700, 702)
	require.NoError(t, err)

	for colName, docIDs := range want {
		if len(docIDs) == 0 {
			continue
		}
		assert.Len(t, got[colName], len(docIDs), "%s doc count", colName)
		for _, docID := range docIDs {
			assert.Equal(t,
				docMap(ctx, t, td, colName, docID),
				docMap(ctx, t, td2, colName, docID),
				"%s doc %s", colName, docID)
		}
	}
}

// docMap reads one document as a map, the same shape the snapshot exports.
func docMap(ctx context.Context, t *testing.T, td *testutils.TestDefraDB, colName, rawID string) map[string]any {
	t.Helper()
	col, err := td.Node.DB.GetCollectionByName(ctx, colName)
	require.NoError(t, err)
	docID, err := client.NewDocIDFromString(rawID)
	require.NoError(t, err)
	doc, err := col.GetDocument(ctx, docID)
	require.NoError(t, err, "%s doc %s", colName, rawID)
	m, err := doc.ToMap()
	require.NoError(t, err)
	return m
}
