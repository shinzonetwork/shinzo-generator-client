package pruner

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/sourcenetwork/defradb/node"
	"github.com/stretchr/testify/require"
)

// testSchema defines a simple schema for pruner integration tests.
const testSchema = `
type TestBlock {
	number: Int @index
	hash: String
}

type TestTx {
	blockNumber: Int @index
	txHash: String
}
`

const timeout = 10 * time.Second

// testBlockColName is the block collection name in the test schema.
// testTxColName is the dependent collection name.
const (
	testBlockColName = "TestBlock"
	testTxColName    = "TestTx"
)

// testChain implements chains.Converter against a real DefraDB node,
// using GQL queries to fetch block ranges and docIDs. It mirrors the
// pattern used by BlockHandler but with test-schema collection names.
type testChain struct {
	node *node.Node
}

func (tc *testChain) Convert(_ context.Context, _ any) (chains.ConversionResult, error) {
	return chains.ConversionResult{}, nil
}

func (tc *testChain) GetSchema() (string, error) {
	return testSchema, nil
}

func (tc *testChain) GetLowestStoredBlockNumber(ctx context.Context, _ *node.Node) (int64, error) {
	// Mirrors the evm converter's contract: the `_geq: 0` filter excludes
	// numberless rows (purge residue) so they cannot fill the limit-1 window.
	query := fmt.Sprintf(`query { %s (filter: {number: {_geq: 0}}, order: {number: ASC}, limit: 1) { number }}`, testBlockColName)
	return tc.queryBlockNumber(ctx, query)
}

func (tc *testChain) GetHighestStoredBlockNumber(ctx context.Context, _ *node.Node) (int64, error) {
	query := fmt.Sprintf(`query { %s (filter: {number: {_geq: 0}}, order: {number: DESC}, limit: 1) { number }}`, testBlockColName)
	return tc.queryBlockNumber(ctx, query)
}

func (tc *testChain) GetStoredBlockNumbers(_ context.Context, _ *node.Node, _ int64) ([]int64, error) {
	return nil, nil
}

func (tc *testChain) GetDocIDsByBlockRange(ctx context.Context, _ *node.Node, from, to int64) (map[string][]string, error) {
	result := make(map[string][]string)

	for _, col := range []struct {
		name  string
		field string
	}{
		{testBlockColName, "number"},
		{testTxColName, "blockNumber"},
	} {
		query := fmt.Sprintf(
			`query { %s(filter: {%s: {_geq: %d, _leq: %d}}) { _docID } }`,
			col.name, col.field, from, to,
		)
		res := tc.node.DB.ExecRequest(ctx, query)
		if len(res.GQL.Errors) > 0 {
			return nil, fmt.Errorf("query %s: %w", col.name, res.GQL.Errors[0])
		}

		data, ok := res.GQL.Data.(map[string]any)
		if !ok {
			continue
		}

		var docs []any
		switch typed := data[col.name].(type) {
		case []any:
			docs = typed
		case []map[string]any:
			docs = make([]any, len(typed))
			for i, d := range typed {
				docs[i] = d
			}
		default:
			continue
		}

		for _, doc := range docs {
			m, ok := doc.(map[string]any)
			if !ok {
				continue
			}
			if docID, ok := m["_docID"].(string); ok {
				result[col.name] = append(result[col.name], docID)
			}
		}
	}

	return result, nil
}

func (tc *testChain) GetCollections() []string {
	return []string{testBlockColName, testTxColName}
}

// Collections returns EVM collection names with the "Test" prefix so the
// pruner can resolve collection names via the chains.Collections interface.
func (tc *testChain) Collections() chains.Collections {
	return evm.NewCollectionNames("Test")
}

func (tc *testChain) queryBlockNumber(ctx context.Context, query string) (int64, error) {
	result := tc.node.DB.ExecRequest(ctx, query)
	if len(result.GQL.Errors) > 0 {
		return 0, fmt.Errorf("query failed: %w", result.GQL.Errors[0])
	}

	data, ok := result.GQL.Data.(map[string]any)
	if !ok {
		return 0, fmt.Errorf("block not found")
	}

	var block map[string]any
	switch arr := data[testBlockColName].(type) {
	case []any:
		if len(arr) == 0 {
			return 0, fmt.Errorf("block not found")
		}
		block, _ = arr[0].(map[string]any)
	case []map[string]any:
		if len(arr) == 0 {
			return 0, fmt.Errorf("block not found")
		}
		block = arr[0]
	default:
		return 0, fmt.Errorf("block not found")
	}

	switch v := block["number"].(type) {
	case float64:
		return int64(v), nil
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	}
	return 0, fmt.Errorf("invalid number type")
}

// startTestNode creates a real DefraDB node with the test schema.
func startTestNode(t *testing.T) *node.Node {
	t.Helper()
	td := testutils.SetupTestDefraDBWithSchema(t, testSchema)
	return td.Node
}

// newTestChain creates a testChain backed by the given node.
func newTestChain(n *node.Node) *testChain {
	return &testChain{node: n}
}

// newTestPruner creates a Pruner wired to a testChain. testChain.Collections()
// returns EVM collection names with the "Test" prefix, yielding block names
// like "Test__Block", but the test schema uses "TestBlock", so we override
// the field directly (accessible because tests are in package pruner).
// Returns the testChain as well for tests that need direct chain queries.
func newTestPruner(cfg *config.PrunerConfig, n *node.Node) (*Pruner, *testChain) {
	tc := newTestChain(n)
	p := NewPruner(cfg, n, tc)
	p.blockCollection = testBlockColName
	return p, tc
}

// insertTestBlock inserts a TestBlock and optionally TestTx docs into the DB.
// Returns the block docID.
func insertTestBlock(t *testing.T, n *node.Node, blockNum int64, txCount int) string {
	t.Helper()
	ctx := context.Background()
	// Insert block
	mutation := fmt.Sprintf(`mutation { add_TestBlock(input: [{number: %d, hash: "hash%d"}]) { _docID } }`, blockNum, blockNum)
	result := n.DB.ExecRequest(ctx, mutation)
	require.Empty(t, result.GQL.Errors, "insert block %d failed: %v", blockNum, result.GQL.Errors)

	// Extract docID from the returned list
	blockDocID := ""
	if data, ok := result.GQL.Data.(map[string]any); ok {
		raw := data["add_TestBlock"]
		switch v := raw.(type) {
		case []any:
			if len(v) > 0 {
				if m, ok := v[0].(map[string]any); ok {
					blockDocID, _ = m["_docID"].(string)
				}
			}
		case []map[string]any:
			if len(v) > 0 {
				blockDocID, _ = v[0]["_docID"].(string)
			}
		}
	}

	// Insert transactions
	for i := range txCount {
		txMutation := fmt.Sprintf(`mutation { add_TestTx(input: [{blockNumber: %d, txHash: "tx%d_%d"}]) { _docID } }`, blockNum, blockNum, i)
		txResult := n.DB.ExecRequest(ctx, txMutation)
		require.Empty(t, txResult.GQL.Errors, "insert tx %d_%d failed: %v", blockNum, i, txResult.GQL.Errors)
	}

	return blockDocID
}

// insertTestTx inserts a TestTx document at blockNumber and returns its docID.
// Used to plant documents whose block doc does not exist (purge-crash
// leftovers) and to capture docIDs for soft-delete setups.
func insertTestTx(t *testing.T, n *node.Node, blockNum int64, txIndex int) string {
	t.Helper()
	mutation := fmt.Sprintf(`mutation { add_TestTx(input: [{blockNumber: %d, txHash: "tx%d_%d"}]) { _docID } }`, blockNum, blockNum, txIndex)
	return execSingleDocID(t, n, mutation, "add_TestTx")
}

// execSingleDocID runs a mutation and returns the _docID of its single
// created document.
func execSingleDocID(t *testing.T, n *node.Node, mutation, field string) string {
	t.Helper()
	ctx := context.Background()
	result := n.DB.ExecRequest(ctx, mutation)
	require.Empty(t, result.GQL.Errors, "mutation failed: %v", result.GQL.Errors)

	data, ok := result.GQL.Data.(map[string]any)
	require.True(t, ok, "unexpected mutation payload")

	var rows []any
	switch typed := data[field].(type) {
	case []any:
		rows = typed
	case []map[string]any:
		for _, r := range typed {
			rows = append(rows, r)
		}
	default:
		require.FailNowf(t, "unexpected mutation payload", "field %s: %T", field, data[field])
	}
	require.Len(t, rows, 1, "expected exactly one created document")
	row, ok := rows[0].(map[string]any)
	require.True(t, ok, "unexpected row payload")
	docID, ok := row["_docID"].(string)
	require.True(t, ok, "missing _docID")
	return docID
}

// softDeleteDocs soft-deletes documents by docID the way the rollback roller
// does, through DeleteDocumentsWithFilter on a default-visible selection.
// Soft-deleted docs re-add identical content only after a hard purge, which
// is the observable that distinguishes reclaimed from merely hidden docs.
func softDeleteDocs(t *testing.T, n *node.Node, collectionName string, docIDs []string) {
	t.Helper()
	if len(docIDs) == 0 {
		return
	}
	col, err := n.DB.GetCollectionByName(context.Background(), collectionName)
	require.NoError(t, err)
	conditions := make([]any, len(docIDs))
	for i, id := range docIDs {
		conditions[i] = id
	}
	filter := map[string]any{"_docID": map[string]any{"_in": conditions}}
	_, err = col.DeleteDocumentsWithFilter(context.Background(), filter)
	require.NoError(t, err)
}

// reAddBlockDoc attempts to re-create a block document with identical
// content and reports whether DefraDB refused it. A refusal naming the
// deleted document proves the doc is soft-deleted; acceptance after a
// cleanup proves the cleanup hard-purged it.
func reAddBlockDoc(t *testing.T, n *node.Node, blockNum int64) (errText string, refused bool) {
	t.Helper()
	ctx := context.Background()
	mutation := fmt.Sprintf(`mutation { add_TestBlock(input: [{number: %d, hash: "hash%d"}]) { _docID } }`, blockNum, blockNum)
	result := n.DB.ExecRequest(ctx, mutation)
	if len(result.GQL.Errors) == 0 {
		return "", false
	}
	return fmt.Sprintf("%v", result.GQL.Errors[0]), true
}

// countDocs queries and returns the number of docs in the given collection.
func countDocs(t *testing.T, n *node.Node, collectionName string) int {
	t.Helper()
	ctx := context.Background()
	query := fmt.Sprintf(`query { %s { _docID } }`, collectionName)
	result := n.DB.ExecRequest(ctx, query)
	if len(result.GQL.Errors) > 0 {
		return 0
	}
	data, ok := result.GQL.Data.(map[string]any)
	if !ok {
		return 0
	}
	raw := data[collectionName]
	switch docs := raw.(type) {
	case []any:
		return len(docs)
	case []map[string]any:
		return len(docs)
	}
	return 0
}

// seedQueueFile writes a queue file at path with entries for blocks from..to,
// the way a previous run would have checkpointed it.
func seedQueueFile(t *testing.T, path string, from, to int64) {
	t.Helper()
	// LoadFromFile both binds the queue to the path and loads whatever the
	// file holds onto it, so the seed must not build on an existing file.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	q := NewIndexerQueue()
	_, err := q.LoadFromFile(path)
	require.NoError(t, err)
	for i := from; i <= to; i++ {
		require.NoError(t, q.TrackBlockDocIDs(i, docIDPrefix+"-550e8400-e29b-41d4-a716-446655440000", nil, ""))
	}
	require.NoError(t, q.Save())
}

// loadPrunerWithQueue simulates a fresh process: a new pruner with a queue
// reloaded from the file at path. wantCount guards that the restart saw the
// expected snapshot.
func loadPrunerWithQueue(t *testing.T, n *node.Node, path string, maxBlocks int64, wantCount int) (*Pruner, *IndexerQueue) {
	t.Helper()
	p, _ := newTestPruner(&config.PrunerConfig{Enabled: true, MaxBlocks: maxBlocks, PruneHistory: false}, n)
	q := NewIndexerQueue()
	count, err := q.LoadFromFile(path)
	require.NoError(t, err)
	require.Equal(t, wantCount, count)
	p.SetQueue(q)
	return p, q
}

// BlockRangeCollections lists the test collections.
func (tc *testChain) BlockRangeCollections() []chains.BlockRangeCollection {
	return []chains.BlockRangeCollection{
		{Name: testBlockColName, Field: "number"},
		{Name: testTxColName, Field: "blockNumber"},
	}
}
