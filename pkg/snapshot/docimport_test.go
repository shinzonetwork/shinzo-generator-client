package snapshot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	node "github.com/shinzonetwork/shinzo-generator-client/pkg/defrasdk"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/stretchr/testify/require"
)

// linkedSDL has a child collection that sorts before its parent, like AccessListEntry and Transaction.
const linkedSDL = `
type Tx {
	hash: String
	entries: [Entry]
}
type Entry {
	address: String
	tx: Tx
}`

// docIDs returns the sorted docIDs, plus any link fields, of every doc in col.
func docIDs(t *testing.T, n *node.Node, col string, fields ...string) []string {
	t.Helper()
	q := fmt.Sprintf("query { %s { _docID %s } }", col, strings.Join(fields, " "))
	res := n.DB.ExecRequest(context.Background(), q)
	require.Empty(t, res.GQL.Errors)
	raw, err := json.Marshal(res.GQL.Data)
	require.NoError(t, err)
	var data map[string][]map[string]any
	require.NoError(t, json.Unmarshal(raw, &data))
	var out []string
	for _, doc := range data[col] {
		row := fmt.Sprint(doc["_docID"])
		for _, f := range fields {
			row += " " + fmt.Sprint(doc[f])
		}
		out = append(out, row)
	}
	sort.Strings(out)
	return out
}

// writeExport writes db's linkedSDL docs as the backup JSON ImportDocs reads, children first.
func writeExport(t *testing.T, db importDB) string {
	t.Helper()
	res := db.ExecRequest(context.Background(), `query { Entry { _docID address _txID } Tx { _docID hash } }`)
	require.Empty(t, res.GQL.Errors)
	raw, err := json.Marshal(res.GQL.Data)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "export.json")
	require.NoError(t, os.WriteFile(p, raw, 0o600))
	return p
}

// A collection can link to itself, as a Solana inner instruction does to its outer one.
func TestImportDocs_SelfLinks(t *testing.T) {
	ctx := context.Background()
	const sdl = `type Step {
	name: String
	parent: Step @relation(name: "step_parent")
}`
	dst := testutils.SetupTestDefraDBWithSchema(t, sdl)
	// Each child comes before its parent in the file.
	p := filepath.Join(t.TempDir(), "payload.json")
	require.NoError(t, os.WriteFile(p, []byte(`{"Step": [
		{"_docID": "s3", "name": "c", "_parentID": "s2"},
		{"_docID": "s2", "name": "b", "_parentID": "s1"},
		{"_docID": "s1", "name": "a"}
	]}`), 0o600))
	n, err := ImportDocs(ctx, dst.Node.DB, p)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	res := dst.Node.DB.ExecRequest(ctx, `query { Step(filter: {name: {_eq: "c"}}) { parent { name parent { name } } } }`)
	require.Empty(t, res.GQL.Errors)
	raw, err := json.Marshal(res.GQL.Data)
	require.NoError(t, err)
	require.JSONEq(t, `{"Step": [{"parent": {"name": "b", "parent": {"name": "a"}}}]}`, string(raw))
}

func TestImportDocs_LinkOnlyDuplicates(t *testing.T) {
	ctx := context.Background()
	src := testutils.SetupTestDefraDBWithSchema(t, linkedSDL)
	for _, h := range []string{"0x1", "0x2"} {
		require.Empty(t, src.Node.DB.ExecRequest(ctx, fmt.Sprintf(`mutation { add_Tx(input: {hash: %q}) { _docID } }`, h)).GQL.Errors)
	}
	for _, tx := range docIDs(t, src.Node, "Tx") {
		m := fmt.Sprintf(`mutation { add_Entry(input: {address: "0xa", tx: %q}) { _docID } }`, tx)
		require.Empty(t, src.Node.DB.ExecRequest(ctx, m).GQL.Errors)
	}
	export := writeExport(t, src.Node.DB)

	dst := testutils.SetupTestDefraDBWithSchema(t, linkedSDL)
	n, err := ImportDocs(ctx, dst.Node.DB, export)
	require.NoError(t, err)
	require.Equal(t, 4, n)
	require.Equal(t, docIDs(t, src.Node, "Tx", "hash"), docIDs(t, dst.Node, "Tx", "hash"))
	require.Equal(t, docIDs(t, src.Node, "Entry", "_txID"), docIDs(t, dst.Node, "Entry", "_txID"))

	// A node holding one parent, as an interrupted import leaves it, gets the other docs only.
	partial := testutils.SetupTestDefraDBWithSchema(t, linkedSDL)
	require.Empty(t, partial.Node.DB.ExecRequest(ctx, `mutation { add_Tx(input: {hash: "0x1"}) { _docID } }`).GQL.Errors)
	for _, want := range []int{3, 0} {
		n, err = ImportDocs(ctx, partial.Node.DB, export)
		require.NoError(t, err)
		require.Equal(t, want, n)
		require.Equal(t, docIDs(t, src.Node, "Entry", "_txID"), docIDs(t, partial.Node, "Entry", "_txID"))
	}

	// A deleted doc can't be added again, so the import has to fail, not pass as complete.
	deleted := testutils.SetupTestDefraDBWithSchema(t, linkedSDL)
	require.Empty(t, deleted.Node.DB.ExecRequest(ctx, `mutation { add_Tx(input: {hash: "0x1"}) { _docID } }`).GQL.Errors)
	require.Empty(t, deleted.Node.DB.ExecRequest(ctx, `mutation { delete_Tx(filter: {hash: {_eq: "0x1"}}) { _docID } }`).GQL.Errors)
	_, err = ImportDocs(ctx, deleted.Node.DB, export)
	require.ErrorContains(t, err, "Tx docs")
}

func TestImportKV_ChainRoundTripKeepsDocIDs(t *testing.T) {
	ctx := context.Background()
	names := evm.NewCollectionNames(evm.DefaultCollectionPrefix)
	src := testutils.SetupTestDefraDB(t, names)
	insertTestBlocks(t, src, 700, 702)
	dir := t.TempDir()
	s := New(&config.SnapshotConfig{Dir: dir, BlocksPerFile: 1000}, src.Node, newTestChainFromNode(t, src))
	_, _, err := s.writeKVSnapshotFile(ctx, filepath.Join(dir, "snap.kvsnap.gz"), 700, 702)
	require.NoError(t, err)

	dst := testutils.SetupTestDefraDB(t, names)
	_, err = ImportKV(ctx, dst.Node, filepath.Join(dir, "snap.kvsnap.gz"))
	require.NoError(t, err)
	for _, col := range []string{names.Block, names.Transaction, names.Log} {
		want := docIDs(t, src.Node, col)
		require.NotEmpty(t, want, col)
		require.Equal(t, want, docIDs(t, dst.Node, col), col)
	}
}

func TestImportDocs_Errors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		payload string
		wantErr error
	}{
		{name: "array root", payload: `[]`, wantErr: ErrPayloadShape},
		{name: "collection not an array", payload: `{"Tx": {}}`, wantErr: ErrPayloadShape},
		{name: "trailing data", payload: `{"Tx": []} {}`, wantErr: ErrPayloadShape},
		{
			name:    "links in a loop",
			payload: `{"A": [{"_docID": "a1", "_bID": "b1"}], "B": [{"_docID": "b1", "_aID": "a1"}]}`,
			wantErr: ErrRelationCycle,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := filepath.Join(t.TempDir(), "payload.json")
			require.NoError(t, os.WriteFile(p, []byte(tt.payload), 0o600))
			_, err := ImportDocs(context.Background(), nil, p)
			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}
