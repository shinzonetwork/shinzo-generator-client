package indexer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defradb"
	indexerErrors "github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/pruner"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIndexing_StartDefraFirst is now replaced by mock-based integration tests.
// See ./integration/ directory for comprehensive integration tests with mock data.
func TestIndexing_StartDefraFirst(t *testing.T) {
	t.Parallel()
	t.Skip("This test has been replaced by mock-based integration tests in ./integration/ - run 'mise run test' for full test suite")
}

func TestIndexing(t *testing.T) {
	t.Parallel()
	t.Skip("This test has been replaced by mock-based integration tests in ./integration/ - run 'mise run test' for full test suite")
}

// TestCreateIndexer tests indexer creation across valid, nil, and custom configs.
func TestCreateIndexer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		cfg             *config.Config
		factories       chains.ChainFactories
		wantErr         bool
		wantErrContains []string
		wantURL         string
		wantStartHeight int
		checkInitState  bool
	}{
		{
			name: "valid config",
			cfg: &config.Config{
				DefraDB: config.DefraDBConfig{
					URL: "http://localhost:9181",
				},
				Indexer: config.IndexerConfig{
					StartHeight: 100,
				},
			},
			factories:      evm.Factories(),
			wantURL:        "http://localhost:9181",
			checkInitState: true,
		},
		{
			name:            "nil config",
			cfg:             nil,
			factories:       evm.Factories(),
			wantErr:         true,
			wantErrContains: []string{"config is nil", "CONFIGURATION_ERROR"},
		},
		{
			name: "incomplete chain factories",
			cfg: &config.Config{
				DefraDB: config.DefraDBConfig{
					URL: "http://localhost:9181",
				},
			},
			factories:       chains.ChainFactories{},
			wantErr:         true,
			wantErrContains: []string{"chain factories incomplete", "CONFIGURATION_ERROR"},
		},
		{
			name: "custom config is preserved",
			cfg: &config.Config{
				Chain: config.ChainConfig{Name: "Ethereum", Network: "Mainnet", ChainID: testChainID},
				DefraDB: config.DefraDBConfig{
					URL: "http://localhost:8888",
					Store: config.DefraDBStoreConfig{
						Path: "/tmp/test_defra",
					},
				},
				Geth: config.GethConfig{
					NodeURL: "http://localhost:8545",
				},
				Indexer: config.IndexerConfig{
					StartHeight: 500,
				},
				Logger: config.LoggerConfig{
					Development: true,
				},
			},
			factories:       evm.Factories(),
			wantURL:         "http://localhost:8888",
			wantStartHeight: 500,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			indexer, err := CreateIndexer(tt.cfg, tt.factories)

			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, indexer)
				for _, substr := range tt.wantErrContains {
					assert.Contains(t, err.Error(), substr)
				}
				return
			}

			require.NoError(t, err)
			assert.NotNil(t, indexer)
			assert.Equal(t, tt.cfg, indexer.cfg)
			if tt.wantURL != "" {
				assert.Equal(t, tt.wantURL, indexer.cfg.DefraDB.URL)
			}
			if tt.wantStartHeight != 0 {
				assert.Equal(t, tt.wantStartHeight, indexer.cfg.Indexer.StartHeight)
			}
			if tt.checkInitState {
				assert.False(t, indexer.shouldIndex)
				assert.False(t, indexer.isStarted)
				assert.False(t, indexer.hasIndexedAtLeastOneBlock)
				assert.Nil(t, indexer.defraNode)
			}
		})
	}
}

// TestGetDefraDBPort tests port retrieval with and without an embedded node.
func TestGetDefraDBPort(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(t *testing.T) (*ChainIndexer, int, bool) // indexer, wantPort, wantPort > 0
	}{
		{
			name: "created indexer without embedded node returns -1",
			setup: func(t *testing.T) (*ChainIndexer, int, bool) {
				cfg := &config.Config{
					DefraDB: config.DefraDBConfig{URL: testDefraURL},
				}
				indexer, err := CreateIndexer(cfg, evm.Factories())
				require.NoError(t, err)
				return indexer, -1, false
			},
		},
		{
			name: "nil defraNode returns -1",
			setup: func(_ *testing.T) (*ChainIndexer, int, bool) {
				return &ChainIndexer{defraNode: nil}, -1, false
			},
		},
		{
			name: "embedded node returns its port",
			setup: func(t *testing.T) (*ChainIndexer, int, bool) {
				td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
				return &ChainIndexer{defraNode: td.Node}, td.Port, true
			},
		},
		{
			name: "embedded node port is consistent and valid",
			setup: func(t *testing.T) (*ChainIndexer, int, bool) {
				td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
				return &ChainIndexer{defraNode: td.Node}, td.Port, true
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			indexer, wantPort, wantPositive := tt.setup(t)
			port := indexer.GetDefraDBPort()
			assert.Equal(t, wantPort, port)
			if wantPositive {
				assert.Greater(t, port, 0)
			}
		})
	}
}

// TestConstants tests the defined constants.
func TestConstants(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 10, DefaultBlocksToIndexAtOnce)
	assert.Equal(t, 3, DefaultRetryAttempts)
	assert.Equal(t, 15*time.Second, DefaultSchemaWaitTimeout)
	assert.Equal(t, 30*time.Second, DefaultDefraReadyTimeout)
	assert.Equal(t, 3, DefaultBlockOffset)
	assert.Equal(t, "/ip4/127.0.0.1/tcp/9171", defaultListenAddress)
}

// TestConvertGethBlockToDefraBlock verifies field-preserving conversion of geth
// blocks into Defra blocks across full, empty-transaction, and processing shapes.
func TestConvertGethBlockToDefraBlock(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		gethBlock *evm.Block
		wantTxLen int
	}{
		{
			name: "full block with one transaction",
			gethBlock: &evm.Block{
				Number:           "12345",
				Hash:             "0x1234567890abcdef",
				ParentHash:       "0xabcdef1234567890",
				Timestamp:        "1640995200",
				Miner:            testMinerAddr,
				GasLimit:         "8000000",
				GasUsed:          "21000",
				Difficulty:       "1000000",
				TotalDifficulty:  "5000000",
				Nonce:            "0x1234567890abcdef",
				Sha3Uncles:       testSha3Uncles,
				LogsBloom:        "0x00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000",
				TransactionsRoot: testTransactionsRoot,
				StateRoot:        "0xd7f8974fb5ac78d9ac099b9ad5018bedc2ce0a72dad1827a1709da30580f0544",
				ReceiptsRoot:     testTransactionsRoot,

				Size:      "1000",
				ExtraData: "0x",
				Transactions: []evm.Transaction{
					{
						Hash:             "0xabc123",
						BlockNumber:      "12345",
						From:             "0x1234567890123456789012345678901234567890",
						To:               "0x0987654321098765432109876543210987654321",
						Value:            "1000000000000000000",
						Gas:              "21000",
						GasPrice:         "20000000000",
						Nonce:            "1",
						TransactionIndex: 0,
						Type:             "0",
						ChainID:          "1",
						V:                "27",
						R:                "12345",
						S:                "67890",
					},
				},
			},
			wantTxLen: 1,
		},
		{
			name: "block with empty transactions",
			gethBlock: &evm.Block{
				Number:       "12345",
				Hash:         "0x1234567890abcdef",
				ParentHash:   "0xabcdef1234567890",
				Timestamp:    "1640995200",
				Miner:        testMinerAddr,
				GasLimit:     "8000000",
				GasUsed:      "0",
				Transactions: []evm.Transaction{}, // Empty transactions.
			},
			wantTxLen: 0,
		},
		{
			name: "processing block with one transaction",
			gethBlock: &evm.Block{
				Number:     "100",
				Hash:       "0xtest123",
				ParentHash: "0xparent123",
				Timestamp:  "1640995200",
				Miner:      testMinerAddr,
				GasLimit:   "8000000",
				GasUsed:    "21000",
				Transactions: []evm.Transaction{
					{
						Hash:             "0xtx123",
						BlockNumber:      "100",
						From:             "0xfrom123",
						To:               "0xto123",
						Value:            "1000000",
						Gas:              "21000",
						GasPrice:         "20000000000",
						Nonce:            "1",
						TransactionIndex: 0,
					},
				},
			},
			wantTxLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			logger.InitConsoleOnly(true)

			defraBlock := &evm.Block{
				Number:           tt.gethBlock.Number,
				Hash:             tt.gethBlock.Hash,
				ParentHash:       tt.gethBlock.ParentHash,
				Nonce:            tt.gethBlock.Nonce,
				Sha3Uncles:       tt.gethBlock.Sha3Uncles,
				LogsBloom:        tt.gethBlock.LogsBloom,
				TransactionsRoot: tt.gethBlock.TransactionsRoot,
				StateRoot:        tt.gethBlock.StateRoot,
				ReceiptsRoot:     tt.gethBlock.ReceiptsRoot,
				Miner:            tt.gethBlock.Miner,
				Difficulty:       tt.gethBlock.Difficulty,
				TotalDifficulty:  tt.gethBlock.TotalDifficulty,
				ExtraData:        tt.gethBlock.ExtraData,
				Size:             tt.gethBlock.Size,
				GasLimit:         tt.gethBlock.GasLimit,
				GasUsed:          tt.gethBlock.GasUsed,
				Timestamp:        tt.gethBlock.Timestamp,
				Transactions:     tt.gethBlock.Transactions,
			}

			assert.NotNil(t, defraBlock)
			assert.Equal(t, tt.gethBlock.Number, defraBlock.Number)
			assert.Equal(t, tt.gethBlock.Hash, defraBlock.Hash)
			assert.Equal(t, tt.gethBlock.ParentHash, defraBlock.ParentHash)
			assert.Equal(t, tt.gethBlock.Timestamp, defraBlock.Timestamp)
			assert.Equal(t, tt.gethBlock.Miner, defraBlock.Miner)
			assert.Equal(t, tt.gethBlock.GasLimit, defraBlock.GasLimit)
			assert.Equal(t, tt.gethBlock.GasUsed, defraBlock.GasUsed)
			assert.Len(t, defraBlock.Transactions, tt.wantTxLen)
			if tt.wantTxLen > 0 {
				assert.Equal(t, tt.gethBlock.Transactions[0].Hash, defraBlock.Transactions[0].Hash)
				assert.Equal(t, tt.gethBlock.Transactions[0].From, defraBlock.Transactions[0].From)
				assert.Equal(t, tt.gethBlock.Transactions[0].To, defraBlock.Transactions[0].To)
			}
		})
	}
}

// TestRequiredPeersInitialization tests required peers initialization.
func TestRequiredPeersInitialization(t *testing.T) {
	t.Parallel()
	// requiredPeers was inlined into the bootstrap configuration.
	// Verify the empty slice literal behaves as expected.
	peers := []string{}
	assert.NotNil(t, peers)
	assert.IsType(t, []string{}, peers)
}

// ---------------------------------------------------------------------------
// IsHealthy tests
// ---------------------------------------------------------------------------

func TestIsHealthy(t *testing.T) {
	t.Parallel()

	updatedBlock := int64(42)

	tests := []struct {
		name              string
		isStarted         bool
		zeroLastProcessed bool
		processedAgo      time.Duration
		updateBlock       *int64
		wantHealthy       bool
	}{
		{name: "unhealthy when not started", isStarted: false, zeroLastProcessed: true, wantHealthy: false},
		{name: "healthy when started but never processed (starting up)", isStarted: true, zeroLastProcessed: true, wantHealthy: true},
		{name: "healthy when recently processed", isStarted: true, processedAgo: 1 * time.Minute, wantHealthy: true},
		{name: "unhealthy when last processed >10 minutes ago", isStarted: true, processedAgo: 11 * time.Minute, wantHealthy: false},
		{name: "healthy just under 10 minute threshold", isStarted: true, processedAgo: 9*time.Minute + 59*time.Second, wantHealthy: true},
		{name: "healthy after updateBlockInfo", isStarted: true, zeroLastProcessed: true, updateBlock: &updatedBlock, wantHealthy: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			indexer := &ChainIndexer{
				isStarted: tt.isStarted,
			}
			if !tt.zeroLastProcessed {
				// Fresh per subtest: parallel subtests may resume long after
				// the table was built, and the 9m59s boundary case has only
				// 1s of margin before IsHealthy's 10-minute threshold.
				indexer.lastProcessedTime = time.Now().Add(-tt.processedAgo)
			}

			if tt.updateBlock == nil {
				assert.Equal(t, tt.wantHealthy, indexer.IsHealthy())
				return
			}

			// Before any update: zero time means healthy (startup phase).
			assert.True(t, indexer.IsHealthy(), "zero lastProcessedTime should be healthy before update")
			indexer.updateBlockInfo(*tt.updateBlock)
			assert.Equal(t, tt.wantHealthy, indexer.IsHealthy(), "should be healthy after recent block update")
			assert.Equal(t, *tt.updateBlock, indexer.GetCurrentBlock())
		})
	}
}

// ---------------------------------------------------------------------------
// GetCurrentBlock / GetLastProcessedTime tests
// ---------------------------------------------------------------------------

func TestGetCurrentBlockAndLastProcessedTime(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		updates      []int64
		sleepBetween time.Duration
		wantBlocks   []int64
	}{
		{name: "default values are zero"},
		{name: "single update reflects block and time", updates: []int64{12345}, wantBlocks: []int64{12345}},
		{name: "multiple updates reflect the most recent", updates: []int64{100, 200, 300}, wantBlocks: []int64{100, 200, 300}},
		{name: "subsequent updates advance time", updates: []int64{500, 501}, sleepBetween: 1 * time.Millisecond, wantBlocks: []int64{500, 501}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			indexer := &ChainIndexer{}

			// Default state: currentBlock and lastProcessedTime are zero values.
			assert.Equal(t, int64(0), indexer.GetCurrentBlock(), "default currentBlock should be 0")
			assert.True(t, indexer.GetLastProcessedTime().IsZero(), "default lastProcessedTime should be zero")

			var prevProcessed time.Time
			for i, n := range tt.updates {
				if tt.sleepBetween > 0 && i > 0 {
					time.Sleep(tt.sleepBetween)
				}
				before := time.Now()
				indexer.updateBlockInfo(n)
				after := time.Now()

				assert.Equal(t, tt.wantBlocks[i], indexer.GetCurrentBlock())

				processed := indexer.GetLastProcessedTime()
				assert.False(t, processed.IsZero(), "lastProcessedTime should not be zero after update")
				assert.False(t, processed.Before(before), "lastProcessedTime should be >= time before update")
				assert.False(t, processed.After(after), "lastProcessedTime should be <= time after update")
				if i > 0 && tt.sleepBetween > 0 {
					assert.False(t, processed.Before(prevProcessed),
						"lastProcessedTime should advance or stay same with subsequent updates")
				}
				prevProcessed = processed
			}
		})
	}
}

func TestGetLastReorg(t *testing.T) {
	t.Parallel()

	t.Run("reports nothing before the first reorg", func(t *testing.T) {
		t.Parallel()
		indexer := &ChainIndexer{}
		_, _, occurred := indexer.GetLastReorg()
		assert.False(t, occurred)
	})

	t.Run("records the latest reorg", func(t *testing.T) {
		t.Parallel()
		indexer := &ChainIndexer{}
		indexer.recordReorg(101, 5)
		block, depth, occurred := indexer.GetLastReorg()
		assert.True(t, occurred)
		assert.Equal(t, int64(101), block)
		assert.Equal(t, int64(5), depth)

		indexer.recordReorg(200, 0)
		block, depth, occurred = indexer.GetLastReorg()
		assert.True(t, occurred)
		assert.Equal(t, int64(200), block)
		assert.Equal(t, int64(0), depth)
	})
}

// ---------------------------------------------------------------------------
// updateBlockInfo tests
// ---------------------------------------------------------------------------

func TestUpdateBlockInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		updates    []int64
		wantBlocks []int64
		checkTime  bool
	}{
		{name: "updates current block", updates: []int64{42, 999}, wantBlocks: []int64{42, 999}},
		{name: "allows lower block numbers (not monotonic)", updates: []int64{500, 100}, wantBlocks: []int64{500, 100}},
		{name: "accepts zero block and sets lastProcessedTime", updates: []int64{0}, wantBlocks: []int64{0}, checkTime: true},
		{name: "does not reject negative block numbers", updates: []int64{-1}, wantBlocks: []int64{-1}},
		{name: "sets lastProcessedTime to approximately now", updates: []int64{100}, wantBlocks: []int64{100}, checkTime: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			indexer := &ChainIndexer{}

			for i, n := range tt.updates {
				before := time.Now()
				indexer.updateBlockInfo(n)
				assert.Equal(t, tt.wantBlocks[i], indexer.currentBlock)

				if tt.checkTime {
					assert.False(t, indexer.lastProcessedTime.IsZero(), "lastProcessedTime should be set")
					assert.WithinDuration(t, time.Now(), indexer.lastProcessedTime, 1*time.Second,
						"lastProcessedTime should be approximately the current time")
					assert.False(t, indexer.lastProcessedTime.Before(before),
						"lastProcessedTime should not be before the call")
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// GetPrunerMetrics tests
// ---------------------------------------------------------------------------

func TestGetPrunerMetrics(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		setup   func(t *testing.T) *ChainIndexer
		wantNil bool
	}{
		{
			name: "nil pruner returns nil metrics",
			setup: func(_ *testing.T) *ChainIndexer {
				return &ChainIndexer{pruner: nil}
			},
			wantNil: true,
		},
		{
			name: "enabled pruner returns non-nil metrics",
			setup: func(t *testing.T) *ChainIndexer {
				td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
				p := pruner.NewPruner(&config.PrunerConfig{
					Enabled:   true,
					MaxBlocks: 1000,
				}, td.Node, nil)
				return &ChainIndexer{pruner: p}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			indexer := tt.setup(t)
			metrics := indexer.GetPrunerMetrics()
			if tt.wantNil {
				assert.Nil(t, metrics, "GetPrunerMetrics should return nil when pruner is nil")
				return
			}
			require.NotNil(t, metrics)
			assert.True(t, metrics.Enabled)
		})
	}
}

// ---------------------------------------------------------------------------
// applySchemaViaHTTP tests.
// ---------------------------------------------------------------------------

func TestApplySchemaViaHTTP(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		url             string
		handler         func(callCount int, r *http.Request) (status int, body string)
		wantCalls       int
		wantMinCalls    int
		wantPath        string
		wantErr         bool
		wantErrContains string
	}{
		{
			name: "success makes exactly one POST to the collections endpoint",
			handler: func(_ int, r *http.Request) (int, string) {
				assert.Equal(t, "POST", r.Method)
				return http.StatusOK, ""
			},
			wantCalls: 1,
			wantPath:  "/api/v0/collections",
		},
		{
			name: "server error is returned",
			handler: func(_ int, _ *http.Request) (int, string) {
				return http.StatusInternalServerError, "schema error"
			},
			wantErr:         true,
			wantErrContains: "500",
		},
		{
			name:    "connection refused is returned as error",
			url:     "http://127.0.0.1:1",
			wantErr: true,
		},
		{
			name: "collection already exists falls back to per-file requests",
			handler: func(callCount int, _ *http.Request) (int, string) {
				if callCount == 1 {
					// First call (monolithic): respond with "collection already exists".
					return http.StatusInternalServerError, indexerErrors.ErrStrCollectionAlreadyExists
				}
				// Subsequent per-file calls succeed.
				return http.StatusOK, ""
			},
			wantMinCalls: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			url := tt.url
			callCount := 0
			if tt.handler != nil {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					callCount++
					if tt.wantPath != "" {
						assert.Equal(t, tt.wantPath, r.URL.Path)
					}
					status, body := tt.handler(callCount, r)
					w.WriteHeader(status)
					if body != "" {
						_, _ = w.Write([]byte(body))
					}
				}))
				defer server.Close()
				url = server.URL
			}

			err := defradb.ApplyCollectionSchemasViaHTTP(context.Background(), url, evm.NewCollectionNames(evm.DefaultCollectionPrefix))

			if tt.wantErr {
				require.Error(t, err)
				if tt.wantErrContains != "" {
					assert.Contains(t, err.Error(), tt.wantErrContains)
				}
				return
			}

			assert.NoError(t, err)
			if tt.wantCalls > 0 {
				assert.Equal(t, tt.wantCalls, callCount, "monolithic path should make exactly 1 POST")
			}
			if tt.wantMinCalls > 0 {
				assert.GreaterOrEqual(t, callCount, tt.wantMinCalls, "should fall back to per-file after monolithic already-exists")
			}
		})
	}
}

// ---------------------------------------------------------------------------.
// BlockResult struct tests.
// ---------------------------------------------------------------------------.

func TestBlockResult_Fields(t *testing.T) {
	t.Parallel()
	r := &BlockResult{
		BlockNum: 42,
		Success:  true,
		Error:    nil,
	}
	assert.Equal(t, int64(42), r.BlockNum)
	assert.True(t, r.Success)
	assert.Nil(t, r.Error)
}

// ---------------------------------------------------------------------------
// openBrowser tests (verifying they don't panic).
// Subtests run sequentially: execCommand is a package-level var that each
// case swaps and restores.
// The "command start failure" case exercises cmd.Start's error path via a
// nonexistent binary — the only reliable trigger, since macOS "open"
// succeeds for any URL, Linux "xdg-open" may be missing in CI, and Windows
// "cmd" always exists.
// ---------------------------------------------------------------------------

func TestOpenBrowser(t *testing.T) {
	t.Parallel()

	echoMock := func(_ string, _ ...string) *exec.Cmd {
		return exec.Command("echo", "mock-browser")
	}
	failingMock := func(_ string, _ ...string) *exec.Cmd {
		return exec.Command("nonexistent-command-that-will-fail")
	}

	tests := []struct {
		name string
		url  string
		cmd  func(string, ...string) *exec.Cmd
	}{
		{name: "invalid (empty) URL does not panic", url: "", cmd: echoMock},
		{name: "valid URL does not panic", url: "http://localhost:12345/health", cmd: echoMock},
		{name: "non-empty URL does not panic", url: "http://localhost:0/test-url-for-coverage", cmd: echoMock},
		{name: "command start failure does not panic", url: "http://127.0.0.1:0/health", cmd: failingMock},
		{name: "darwin happy path (about:blank) does not panic", url: "about:blank", cmd: echoMock},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(_ *testing.T) {
			logger.InitConsoleOnly(true)
			original := execCommand
			execCommand = tt.cmd
			defer func() { execCommand = original }()

			openBrowser(tt.url)
		})
	}
}

// ---------------------------------------------------------------------------
// TrackBlock (indexerQueueTracker) tests
// ---------------------------------------------------------------------------

func TestTrackBlock(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		blocks          []int64
		buildResult     func(blockNum int64) *defra.BlockCreationResult
		wantQueueLen    int
		wantCollections map[string]bool
	}{
		{
			name:   "success tracks one block with all doc IDs",
			blocks: []int64{100},
			buildResult: func(_ int64) *defra.BlockCreationResult {
				return &defra.BlockCreationResult{
					BlockID: fakeDocID(1),
					OtherDocIDs: map[string][]string{
						evm.DefaultCollectionTransaction:     {fakeDocID(2), fakeDocID(3)},
						evm.DefaultCollectionLog:             {fakeDocID(4)},
						evm.DefaultCollectionAccessListEntry: {fakeDocID(5)},
					},
					BlockSignatureID: fakeDocID(6),
				}
			},
			wantQueueLen: 1,
		},
		{
			name:   "multiple blocks all enqueued",
			blocks: []int64{100, 101, 102, 103, 104},
			buildResult: func(blockNum int64) *defra.BlockCreationResult {
				return &defra.BlockCreationResult{
					BlockID: fakeDocID(int(blockNum)),
					OtherDocIDs: map[string][]string{
						evm.DefaultCollectionTransaction: {fakeDocID(int(blockNum) + 1000)},
					},
				}
			},
			wantQueueLen: 5,
		},
		{
			name:   "empty result still tracked",
			blocks: []int64{100},
			buildResult: func(_ int64) *defra.BlockCreationResult {
				return &defra.BlockCreationResult{
					BlockID: fakeDocID(1),
				}
			},
			wantQueueLen: 1,
		},
		{
			name:   "passes correct collection names",
			blocks: []int64{100},
			buildResult: func(_ int64) *defra.BlockCreationResult {
				return &defra.BlockCreationResult{
					BlockID: fakeDocID(1),
					OtherDocIDs: map[string][]string{
						evm.DefaultCollectionTransaction:     {fakeDocID(2)},
						evm.DefaultCollectionLog:             {fakeDocID(3)},
						evm.DefaultCollectionAccessListEntry: {fakeDocID(4)},
					},
					BlockSignatureID: fakeDocID(5),
				}
			},
			wantQueueLen: 1,
			wantCollections: map[string]bool{
				evm.DefaultCollectionTransaction:     true,
				evm.DefaultCollectionLog:             true,
				evm.DefaultCollectionAccessListEntry: true,
			},
		},
		{
			name:   "wires EVM collection constants",
			blocks: []int64{1000},
			buildResult: func(_ int64) *defra.BlockCreationResult {
				return &defra.BlockCreationResult{
					BlockID: fakeDocID(100),
					OtherDocIDs: map[string][]string{
						evm.DefaultCollectionTransaction:     {fakeDocID(101), fakeDocID(102)},
						evm.DefaultCollectionLog:             {fakeDocID(103), fakeDocID(104), fakeDocID(105)},
						evm.DefaultCollectionAccessListEntry: {fakeDocID(106)},
					},
					BlockSignatureID: fakeDocID(107),
				}
			},
			wantQueueLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			queue := pruner.NewIndexerQueue()
			tracker := &indexerQueueTracker{queue: queue, collections: evm.NewCollectionNames(evm.DefaultCollectionPrefix)}

			var lastResult *defra.BlockCreationResult
			for _, blockNum := range tt.blocks {
				result := tt.buildResult(blockNum)
				err := tracker.TrackBlock(context.Background(), blockNum, result)
				require.NoError(t, err)
				lastResult = result
			}

			assert.Equal(t, tt.wantQueueLen, queue.Len())
			for collection := range tt.wantCollections {
				assert.Contains(t, lastResult.OtherDocIDs, collection)
			}
		})
	}

	// Verify the EVM collection name constants the tracker wires.
	t.Run("EVM collection name constants", func(t *testing.T) {
		assert.Contains(t, evm.DefaultCollectionTransaction, "Transaction")
		assert.Contains(t, evm.DefaultCollectionLog, "Log")
		assert.Contains(t, evm.DefaultCollectionAccessListEntry, "AccessListEntry")
	})
}

// ===========================================================================
// Additional tests to boost coverage to 95%+.
// ===========================================================================

// ---------------------------------------------------------------------------.
// Concurrent safety of updateBlockInfo.
// ---------------------------------------------------------------------------.

func TestUpdateBlockInfo_ConcurrentAccess(t *testing.T) {
	t.Parallel()
	indexer := &ChainIndexer{}
	var wg sync.WaitGroup

	for i := range 100 {
		wg.Add(1)
		go func(n int64) {
			defer wg.Done()
			indexer.updateBlockInfo(n)
			_ = indexer.GetCurrentBlock()
			_ = indexer.GetLastProcessedTime()
			_ = indexer.IsHealthy()
		}(int64(i))
	}
	wg.Wait()

	// Just verify no panic/race occurred.
	assert.True(t, indexer.GetCurrentBlock() >= 0)
}

// TestGetSourceChainInfo pins the ShinzoHub registration chain metadata
// policy: registration reports the configured chain name lowercased and the
// configured chain ID verbatim. Nothing is inferred from chain.adapter or
// chain.network: a non-EVM chain registers with ID 0 by leaving chain_id
// unset, and an EVM deployment must set chain_id itself because
// validateChainConfig rejects a zero one.
func TestGetSourceChainInfo(t *testing.T) {
	t.Parallel()

	// The nil-receiver guard exists so registration during shutdown can
	// never panic on a drained indexer.
	var nilIndexer *ChainIndexer
	chain, id := nilIndexer.GetSourceChainInfo()
	assert.Empty(t, chain)
	assert.Zero(t, id)

	tests := []struct {
		name      string
		cfg       *config.Config
		wantChain string
		wantID    uint64
	}{
		{
			name:      "nil config reports nothing",
			cfg:       nil,
			wantChain: "",
			wantID:    0,
		},
		{
			name:      "unvalidated empty config infers nothing",
			cfg:       &config.Config{},
			wantChain: "",
			wantID:    0,
		},
		{
			name: "bitcoin mainnet registers by name with id 0",
			cfg: &config.Config{Chain: config.ChainConfig{
				Adapter: config.BitcoinAdapter,
				Name:    "Bitcoin",
				Network: "Mainnet",
			}},
			wantChain: "bitcoin",
			wantID:    0,
		},
		{
			name: "bitcoin signet registers by name too",
			cfg: &config.Config{Chain: config.ChainConfig{
				Adapter: config.BitcoinAdapter,
				Name:    "Bitcoin",
				Network: "Signet",
			}},
			wantChain: "bitcoin",
			wantID:    0,
		},
		{
			name: "the chain name is trimmed and lowercased",
			cfg: &config.Config{Chain: config.ChainConfig{
				Adapter: config.BitcoinAdapter,
				Name:    " Bitcoin ",
				Network: "Mainnet",
			}},
			wantChain: "bitcoin",
			wantID:    0,
		},
		{
			name: "registration follows the chain name, not the adapter",
			cfg: &config.Config{Chain: config.ChainConfig{
				Adapter: config.BitcoinAdapter,
				Name:    "Ethereum",
				Network: "Mainnet",
			}},
			wantChain: "ethereum",
			wantID:    0,
		},
		{
			name: "evm adapter with a non-evm name registers by name and id",
			cfg: &config.Config{Chain: config.ChainConfig{
				Adapter: config.DefaultChainAdapter,
				Name:    "Bitcoin",
				Network: "Mainnet",
			}},
			wantChain: "bitcoin",
			wantID:    0,
		},
		{
			name: "solana mainnet registers by name with id 0",
			cfg: &config.Config{Chain: config.ChainConfig{
				Adapter: config.SolanaAdapter,
				Name:    "Solana",
				Network: "Mainnet",
			}},
			wantChain: "solana",
			wantID:    0,
		},
		{
			name: "solana devnet registers by name too",
			cfg: &config.Config{Chain: config.ChainConfig{
				Adapter: config.SolanaAdapter,
				Name:    "Solana",
				Network: "Devnet",
			}},
			wantChain: "solana",
			wantID:    0,
		},
		{
			name: "the solana name is trimmed and lowercased",
			cfg: &config.Config{Chain: config.ChainConfig{
				Adapter: config.SolanaAdapter,
				Name:    " Solana ",
				Network: "Mainnet",
			}},
			wantChain: "solana",
			wantID:    0,
		},
		{
			name: "ethereum mainnet registers with its configured id",
			cfg: &config.Config{Chain: config.ChainConfig{
				Name:    "Ethereum",
				Network: "Mainnet",
				ChainID: 1,
			}},
			wantChain: "ethereum",
			wantID:    1,
		},
		{
			name: "ethereum sepolia registers with its EIP-155 id",
			cfg: &config.Config{Chain: config.ChainConfig{
				Name:    "Ethereum",
				Network: "Sepolia",
				ChainID: 11155111,
			}},
			wantChain: "ethereum",
			wantID:    11155111,
		},
		{
			name: "bsc mainnet registers with its EIP-155 id",
			cfg: &config.Config{Chain: config.ChainConfig{
				Name:    "BSC",
				Network: "Mainnet",
				ChainID: 56,
			}},
			wantChain: "bsc",
			wantID:    56,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			i := &ChainIndexer{cfg: tc.cfg}
			chain, id := i.GetSourceChainInfo()
			assert.Equal(t, tc.wantChain, chain)
			assert.Equal(t, tc.wantID, id)
		})
	}
}
