package evm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/gorilla/websocket"
	codecevm "github.com/shinzonetwork/shinzo-evidence-codec/evm"
	"github.com/sourcenetwork/defradb/client"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
)

func testConfig() *config.Config {
	return &config.Config{
		Chain: config.ChainConfig{
			Name:    "Ethereum",
			Network: "Mainnet",
		},
		Geth: config.GethConfig{},
		Indexer: config.IndexerConfig{
			MaxDocsPerTxn:      1000,
			MaxTxDocsPerBatch:  100,
			MaxLogDocsPerBatch: 100,
			MaxALEDocsPerBatch: 100,
			ReceiptWorkers:     8,
		},
	}
}

func fakeHash(seed string) string {
	h := sha256.Sum256([]byte(seed))
	return "0x" + hex.EncodeToString(h[:])
}

func fakeBlock(num int64) *Block {
	return &Block{
		Hash:             fakeHash("block-" + big.NewInt(num).String()),
		Number:           "0x" + big.NewInt(num).Text(16),
		Timestamp:        "1640995200",
		ParentHash:       "0x0000000000000000000000000000000000000000000000000000000000000000",
		Difficulty:       "1000000",
		TotalDifficulty:  "1000000",
		GasUsed:          "21000",
		GasLimit:         "8000000",
		Nonce:            "0x0",
		Miner:            "0x0000000000000000000000000000000000000001",
		Size:             "1024",
		StateRoot:        "0x0000000000000000000000000000000000000000000000000000000000000001",
		Sha3Uncles:       "0x1dcc4de8dec75d7aab85b567b6ccd41ad312451b948a7413f0a142fd40d49347",
		TransactionsRoot: "0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421",
		ReceiptsRoot:     "0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421",
		LogsBloom:        "0x00",
		ExtraData:        "0x",
		MixHash:          "0x0000000000000000000000000000000000000000000000000000000000000000",
	}
}

func fakeTx(hash string) Transaction {
	return Transaction{
		Hash:      hash,
		BlockHash: "0x0000000000000000000000000000000000000000000000000000000000000001",
		From:      "0x0000000000000000000000000000000000000001",
		To:        "0x0000000000000000000000000000000000000002",
		Value:     "0x3e8",
		Gas:       "0x5208",
		GasPrice:  "0x3b9aca00",
		Input:     "0x",
		Nonce:     "0x0",
		Type:      "0x0",
		V:         "0x1b",
		R:         "0x1111111111111111111111111111111111111111111111111111111111111111",
		S:         "0x2222222222222222222222222222222222222222222222222222222222222222",
	}
}

func fakeBlockWithTxs(num int64, txs ...Transaction) *Block {
	b := fakeBlock(num)
	b.Transactions = txs
	return b
}

func fakeReceipt(txHash string, blockNum int64) *TransactionReceipt {
	return &TransactionReceipt{
		TransactionHash:   txHash,
		TransactionIndex:  "0x0",
		BlockHash:         fakeHash("block-" + big.NewInt(blockNum).String()),
		BlockNumber:       "0x" + big.NewInt(blockNum).Text(16),
		From:              "0x0000000000000000000000000000000000000001",
		To:                "0x0000000000000000000000000000000000000002",
		CumulativeGasUsed: "0x5208",
		GasUsed:           "0x5208",
		Status:            "0x1",
	}
}

// gethBundle returns a tokens-mode block bundle with one transaction per entry of logs, each
// receipt emitting that entry's logs. The consensus twins (Header, GethTransactions, GethReceipt)
// and the header's roots agree by construction, so the root checks and the evidence verification
// pass; the stored-form fields mirror what the raw conversion produces.
func gethBundle(t *testing.T, num int64, logs ...[]*ethtypes.Log) *BlockBundle {
	t.Helper()
	txs := make(ethtypes.Transactions, len(logs))
	receipts := make(ethtypes.Receipts, len(logs))
	for i, txLogs := range logs {
		to := common.Address{1}
		txs[i] = ethtypes.NewTx(&ethtypes.LegacyTx{
			Nonce: uint64(i), To: &to, Value: big.NewInt(1), Gas: 21000, GasPrice: big.NewInt(1),
		})
		receipts[i] = &ethtypes.Receipt{
			Status: ethtypes.ReceiptStatusSuccessful, CumulativeGasUsed: uint64(21000 * (i + 1)), Logs: txLogs,
		}
	}
	header := &ethtypes.Header{Number: big.NewInt(num), Difficulty: big.NewInt(0), Time: 1_700_000_000}
	gethBlock := ethtypes.NewBlock(header, &ethtypes.Body{Transactions: txs}, receipts, trie.NewStackTrie(nil))
	served := gethBlock.Header()

	block := &Block{
		Hash:             gethBlock.Hash().Hex(),
		Number:           big.NewInt(num).String(),
		Timestamp:        fmt.Sprintf("%d", served.Time),
		StateRoot:        served.Root.Hex(),
		Header:           served,
		GethTransactions: txs,
		Transactions:     make([]Transaction, len(txs)),
	}

	bundle := &BlockBundle{Block: block}
	var logIndex uint
	for i, r := range receipts {
		r.TxHash, r.BlockHash, r.BlockNumber, r.TransactionIndex = txs[i].Hash(), gethBlock.Hash(), big.NewInt(num), uint(i)
		for _, l := range r.Logs {
			l.TxHash, l.BlockHash, l.BlockNumber, l.TxIndex, l.Index = r.TxHash, r.BlockHash, uint64(num), uint(i), logIndex
			logIndex++
		}

		txHash := txs[i].Hash().Hex()
		toHex := ""
		if to := txs[i].To(); to != nil {
			toHex = to.Hex()
		}
		storedLogs := make([]Log, len(r.Logs))
		for j, l := range r.Logs {
			topics := make([]string, len(l.Topics))
			for k, topic := range l.Topics {
				topics[k] = topic.Hex()
			}
			storedLogs[j] = Log{
				Address:          l.Address.Hex(),
				Topics:           topics,
				Data:             common.Bytes2Hex(l.Data),
				BlockNumber:      block.Number,
				TransactionHash:  txHash,
				TransactionIndex: i,
				BlockHash:        block.Hash,
				LogIndex:         int(l.Index), //nolint:gosec // indices are bounded by block gas limits
			}
		}

		block.Transactions[i] = Transaction{
			Hash:             txHash,
			BlockHash:        block.Hash,
			BlockNumber:      block.Number,
			From:             "0x0000000000000000000000000000000000000002",
			To:               toHex,
			Value:            "1",
			Gas:              "21000",
			GasPrice:         "1",
			Input:            "0x",
			Nonce:            big.NewInt(int64(i)).String(),
			TransactionIndex: i,
			Type:             "0",
			Status:           true,
		}
		bundle.Transactions = append(bundle.Transactions, &block.Transactions[i])
		bundle.Receipts = append(bundle.Receipts, &TransactionReceipt{
			TransactionHash:   txHash,
			TransactionIndex:  big.NewInt(int64(i)).String(),
			BlockHash:         block.Hash,
			BlockNumber:       block.Number,
			CumulativeGasUsed: fmt.Sprintf("%d", 21000*(i+1)),
			GasUsed:           "21000",
			Status:            "1",
			Logs:              storedLogs,
			GethReceipt:       r,
		})
	}
	return bundle
}

// storeTestBlockDoc writes a single block document through the same write
// path used in production (buildBlockData → NewDocFromMap → AddDocument).
func storeTestBlockDoc(ctx context.Context, t *testing.T, td *testutils.TestDefraDB, c *Converter, num int64) string {
	t.Helper()

	txn, err := td.Node.DB.NewTxn(false)
	require.NoError(t, err)

	col, err := txn.GetCollectionByName(ctx, c.collections.Block)
	require.NoError(t, err)

	doc, err := client.NewDocFromMap(ctx, c.buildBlockData(fakeBlock(num), num), col.Version())
	require.NoError(t, err)

	require.NoError(t, col.AddDocument(ctx, doc))
	require.NoError(t, txn.Commit())

	return doc.ID().String()
}

// storeResidueBlockDoc writes a block document without a number field,
// simulating the numberless rows left behind by purge residue or P2P
// replication that the block-number queries must exclude. The seed keeps the
// content unique — DefraDB derives DocIDs from document content, so identical
// residue documents would collide on the same DocID.
func storeResidueBlockDoc(ctx context.Context, t *testing.T, td *testutils.TestDefraDB, c *Converter, seed int64) string {
	t.Helper()

	txn, err := td.Node.DB.NewTxn(false)
	require.NoError(t, err)

	col, err := txn.GetCollectionByName(ctx, c.collections.Block)
	require.NoError(t, err)

	data := c.buildBlockData(fakeBlock(seed), seed)
	delete(data, constants.NumberFieldName)

	doc, err := client.NewDocFromMap(ctx, data, col.Version())
	require.NoError(t, err)

	require.NoError(t, col.AddDocument(ctx, doc))
	require.NoError(t, txn.Commit())

	return doc.ID().String()
}

type fakeRPCClient struct {
	latestNum      *big.Int
	latestErr      error
	block          *Block
	blockErr       error
	receiptsByHash map[string][]*TransactionReceipt
	batchErr       error
	txReceipt      *TransactionReceipt
	txErr          error
	closed         bool

	headerByHash    *ethtypes.Header
	headerByHashErr error
	headerByHashFn  func(ctx context.Context, hash string) (*ethtypes.Header, error)

	finalizedNum int64
	finalizedErr error
	finalizedFn  func(ctx context.Context) (int64, error)

	finalizedHeight    int64
	finalizedHeightErr error

	blockFn     func(ctx context.Context, n *big.Int) (*Block, error)
	batchFn     func(ctx context.Context, hash string) ([]*TransactionReceipt, error)
	txReceiptFn func(ctx context.Context, hash string) (*TransactionReceipt, error)
	proofFn     func(ctx context.Context, account common.Address, slots []string, blockHash string) (codecevm.AccountProof, error)
}

func (f *fakeRPCClient) GetLatestBlockNumber(_ context.Context) (*big.Int, error) {
	return f.latestNum, f.latestErr
}

func (f *fakeRPCClient) GetBlockByNumber(ctx context.Context, n *big.Int) (*Block, error) {
	if f.blockFn != nil {
		return f.blockFn(ctx, n)
	}
	return f.block, f.blockErr
}

func (f *fakeRPCClient) GetHeaderByHash(ctx context.Context, hash string) (*ethtypes.Header, error) {
	if f.headerByHashFn != nil {
		return f.headerByHashFn(ctx, hash)
	}
	return f.headerByHash, f.headerByHashErr
}

func (f *fakeRPCClient) GetBlockReceipts(ctx context.Context, blockHash string) ([]*TransactionReceipt, error) {
	if f.batchFn != nil {
		return f.batchFn(ctx, blockHash)
	}
	receipts, found := f.receiptsByHash[blockHash]
	if !found {
		return nil, f.batchErr
	}
	return receipts, f.batchErr
}

func (f *fakeRPCClient) GetTransactionReceipt(ctx context.Context, hash string) (*TransactionReceipt, error) {
	if f.txReceiptFn != nil {
		return f.txReceiptFn(ctx, hash)
	}
	return f.txReceipt, f.txErr
}

func (f *fakeRPCClient) GetFinalizedBlockNumber(ctx context.Context) (int64, error) {
	if f.finalizedFn != nil {
		return f.finalizedFn(ctx)
	}
	return f.finalizedNum, f.finalizedErr
}

func (f *fakeRPCClient) GetFinalizedHeight(_ context.Context) (int64, error) {
	return f.finalizedHeight, f.finalizedHeightErr
}

func (f *fakeRPCClient) GetProof(ctx context.Context, account common.Address, slots []string, blockHash string) (codecevm.AccountProof, error) {
	if f.proofFn != nil {
		return f.proofFn(ctx, account, slots, blockHash)
	}
	return codecevm.AccountProof{}, errors.New("no proof stubbed")
}

func (f *fakeRPCClient) Close() error {
	f.closed = true
	return nil
}

// TestMain initializes the console-only logger for the package tests so
// DefraDB startup does not write a logs directory into the source tree.
func TestMain(m *testing.M) {
	logger.InitConsoleOnly(true)
	os.Exit(m.Run())
}

// --- EthereumClient test infrastructure (shared across client test files) ---

// Test-local constants shared across the client test files.
const (
	// ethGetBlockByNumber is used in multiple tests, so define it as a constant for easy updates if needed.
	ethGetBlockByNumber = "eth_getBlockByNumber"

	// ethGetTransactionReceipt is used in multiple tests, so define it as a constant for easy updates if needed.
	ethGetTransactionReceipt = "eth_getTransactionReceipt"

	// ethGetBlockReceipts is used in multiple tests, so define it as a constant for easy updates if needed.
	ethGetBlockReceipts = "eth_getBlockReceipts"

	// ethChainID and ethNetVersion are the two chain-identity probe methods used by the mock servers.
	ethChainID    = "eth_chainId"
	ethNetVersion = "net_version"

	// ethGetBlockByHash is used in tests to identify the by-hash block retrieval RPC call.
	ethGetBlockByHash = "eth_getBlockByHash"

	// ethGetBlockTagFinalized and ethGetBlockTagSafe are the special block
	// tags served to / requested from the finalized-height fetch.
	ethGetBlockTagFinalized = "finalized"
	ethGetBlockTagSafe      = "safe"

	testBlockNumber = 100
)

// testBlockNumberHex is the fixture block number's hex form. The single source
// of truth is testBlockNumber: the mock server serves the hex form on the
// wire while assertions compare against the decimal form.
var testBlockNumberHex = fmt.Sprintf("0x%x", testBlockNumber)

type jsonRPCRequest struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	ID     any             `json:"id"`
}

func newMockRPCServer(handler func(method string, params json.RawMessage) (any, error)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		result, err := handler(req.Method, req.Params)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32000, "message": err.Error()},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}

		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func simpleRPCServer() *httptest.Server {
	return newMockRPCServer(func(method string, _ json.RawMessage) (any, error) {
		switch method {
		case ethChainID, ethNetVersion:
			return "0x1", nil
		default:
			return "0x1", nil
		}
	})
}

// requestedBlockTag extracts the first eth_getBlockByNumber param as a block
// tag string ("latest", "finalized", "safe"); ok is false for hex numbers,
// null, and unparseable params.
func requestedBlockTag(params json.RawMessage) (string, bool) {
	var rawParams []json.RawMessage
	if err := json.Unmarshal(params, &rawParams); err != nil || len(rawParams) == 0 {
		return "", false
	}
	var tag string
	if err := json.Unmarshal(rawParams[0], &tag); err != nil {
		return "", false
	}
	return tag, true
}

func fullBlockResponse(number string, txs []any) map[string]any {
	// Empty trie root hash — must match empty transaction list
	emptyTrieRoot := "0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421"
	block := map[string]any{
		constants.NumberFieldName: number,
		constants.HashFieldName:   "0x0000000000000000000000000000000000000000000000000000000000000001",
		ParentHashFieldName:       "0x0000000000000000000000000000000000000000000000000000000000000000",
		NonceFieldName:            "0x0000000000000000",
		Sha3UnclesFieldName:       "0x1dcc4de8dec75d7aab85b567b6ccd41ad312451b948a7413f0a142fd40d49347",
		LogsBloomFieldName:        "0x" + fmt.Sprintf("%0512x", 0),
		TransactionsRootFieldName: emptyTrieRoot,
		StateRootFieldName:        "0x0000000000000000000000000000000000000000000000000000000000000000",
		ReceiptsRootFieldName:     "0x0000000000000000000000000000000000000000000000000000000000000000",
		MinerFieldName:            "0x0000000000000000000000000000000000000000",
		DifficultyFieldName:       "0x0",
		"totalDifficulty":         "0x0",
		ExtraDataFieldName:        "0x",
		"size":                    "0x100",
		GasLimitFieldName:         "0x1000000",
		GasUsedFieldName:          "0x5208",
		TimestampFieldName:        "0x60000000",
		MixHashFieldName:          "0x0000000000000000000000000000000000000000000000000000000000000000",
		"uncles":                  []any{},
	}
	if txs != nil {
		block["transactions"] = txs
	} else {
		block["transactions"] = []any{}
	}
	return block
}

var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(_ *http.Request) bool { return true },
}

// newWSMockServer creates an httptest.Server that upgrades to WebSocket and
// handles JSON-RPC messages, simulating an Ethereum node.
func newWSMockServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}

			var req jsonRPCRequest
			if err := json.Unmarshal(msg, &req); err != nil {
				return
			}

			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  "0x1",
			}
			respBytes, _ := json.Marshal(resp)
			if err := conn.WriteMessage(websocket.TextMessage, respBytes); err != nil {
				return
			}
		}
	}))
}

// newHangingWSServer returns a server that accepts the TCP connection and the
// HTTP upgrade request, then never responds: a hermetic black-hole for the
// WebSocket handshake. The handler blocks on its request context, which is
// cancelled when the server is closed.
func newHangingWSServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
}

// assertDeadlineError requires err to stem from the dial context's deadline —
// either the context sentinel or the socket-deadline sentinel. The WS dialer
// materialises a context deadline as a connection read/write deadline, so the
// handshake surfaces os.ErrDeadlineExceeded (not the context's own sentinel).
func assertDeadlineError(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected a deadline-related error, got: %v", err)
	}
}

// convertForALE converts a synthetic block bundle and extracts the ALE group
// plus its stamper's parent refs (one per ALE doc) for assertions.
func convertForALE(t *testing.T, c *Converter, bundle *BlockBundle) (*chains.DocumentGroup, []string) {
	t.Helper()

	result, err := c.Convert(context.Background(), bundle)
	require.NoError(t, err)

	var aleGroup *chains.DocumentGroup
	for i := range result.Groups {
		if result.Groups[i].Collection == c.collections.AccessListEntry {
			aleGroup = &result.Groups[i]
			break
		}
	}
	require.NotNil(t, aleGroup, "should have an ALE group")

	stamper, ok := result.LinkStamper.(*evmLinkStamper)
	require.True(t, ok, "LinkStamper must be an *evmLinkStamper")

	return aleGroup, stamper.aleParentRefs
}
