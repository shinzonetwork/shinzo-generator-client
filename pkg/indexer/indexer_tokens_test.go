package indexer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/tron"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/sourcenetwork/defradb/acp/identity"
	"github.com/sourcenetwork/defradb/crypto"
	"github.com/sourcenetwork/defradb/node"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTokensModeIndexer returns a tokens-mode indexer over fetcher, with a test DefraDB.
func newTokensModeIndexer(t *testing.T, fetcher *testutils.MockFetcher) *ChainIndexer {
	t.Helper()
	collections := evm.NewCollectionNames(evm.DefaultCollectionPrefix)
	td := testutils.SetupTestDefraDB(t, collections)
	converter := chainConverter()
	converter.CollectionsFn = func() chains.Collections { return collections }
	handler, err := defra.NewBlockHandler(td.Node, 1000)
	require.NoError(t, err)
	return &ChainIndexer{
		cfg: &config.Config{
			Chain:   config.ChainConfig{Mode: config.ChainModeTokens},
			Indexer: config.IndexerConfig{ConcurrentBlocks: 2},
		},
		fetcher:      fetcher,
		converter:    converter,
		blockHandler: handler,
		defraNode:    td.Node,
	}
}

// In tokens mode the indexer fetches no block above the finalized height and asks for that height
// every chain.finalized_poll_interval_ms, or every FinalizedPollInterval when it is unset. Each run
// is timed from its first poll to its last, so start-up time does not count.
func TestRunConcurrentIndexing_TokensModeDispatchesFinalizedOnly(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)
	cases := []struct {
		name     string
		pollMs   int64
		interval time.Duration // polls come at least this far apart
		polls    int           // the run stops at this poll
	}{
		{name: "default interval", interval: FinalizedPollInterval, polls: 2},
		{name: "configured interval", pollMs: 10, interval: 10 * time.Millisecond, polls: 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var polled []time.Time
			fetcher := &testutils.MockFetcher{
				FetchFinalizedBlockNumberFn: func(context.Context) (int64, error) {
					polled = append(polled, time.Now())
					if len(polled) == tc.polls {
						cancel()
					}
					return 5000, nil
				},
			}
			indexer := newTokensModeIndexer(t, fetcher)
			indexer.cfg.Chain.FinalizedPollIntervalMs = tc.pollMs

			err := indexer.runConcurrentIndexing(ctx, 5001, indexer.cfg)
			assert.Empty(t, fetcher.FetchBlockCalls)
			require.ErrorIs(t, err, context.Canceled)
			require.Len(t, polled, tc.polls)
			for i := 1; i < len(polled); i++ {
				assert.GreaterOrEqual(t, polled[i].Sub(polled[i-1]), tc.interval)
			}
			if tc.pollMs != 0 {
				// At FinalizedPollInterval the last poll could come no sooner than this after the first.
				assert.Less(t, polled[len(polled)-1].Sub(polled[0]), time.Duration(tc.polls-1)*FinalizedPollInterval)
			}
		})
	}
}

// In tokens mode the indexer keeps fetching a height whose fetch fails, instead of passing it.
func TestRunConcurrentIndexing_TokensModeRetriesFailedHeights(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)
	fetcher := &testutils.MockFetcher{
		FetchBlockFn:                func(context.Context, int64) (any, error) { return nil, errors.New("fetch failed") },
		FetchFinalizedBlockNumberFn: func(context.Context) (int64, error) { return 5001, nil },
	}
	indexer := newTokensModeIndexer(t, fetcher)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	require.ErrorIs(t, indexer.runConcurrentIndexing(ctx, 5001, indexer.cfg), context.DeadlineExceeded)
	assert.Greater(t, len(fetcher.FetchBlockCalls), MaxRPCRetries)
}

// In tokens mode a reorg stops indexing instead of rolling back.
func TestRunConcurrentIndexing_TokensModeStopsOnReorg(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)
	var orphanFetched atomic.Bool
	fetcher := &testutils.MockFetcher{
		FetchBlockFn: func(_ context.Context, height int64) (any, error) {
			if height == 100 && orphanFetched.CompareAndSwap(false, true) {
				return &servedBlock{height: 100, hash: orphanHash(100), parentHash: canonicalHash(99)}, nil
			}
			return &servedBlock{height: height, hash: canonicalHash(height), parentHash: canonicalHash(height - 1)}, nil
		},
		FetchBlockHeaderFn:          headerLookup(canonicalHashIndex(95, 115)),
		FetchFinalizedBlockNumberFn: func(context.Context) (int64, error) { return 110, nil },
	}
	indexer := newTokensModeIndexer(t, fetcher)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.ErrorIs(t, indexer.runConcurrentIndexing(ctx, 100, indexer.cfg), ErrReorgStopped)
}

// A tokens-mode restart resumes at the lowest unstored height the pruner still keeps and never
// skips ahead; full mode skips ahead when the gap to the tip exceeds the start buffer. listFrom is
// the lowest height the converter is asked to list (0: none).
func TestResolveStartHeight(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		mode        string
		startHeight int
		maxBlocks   int64
		stored      []int64
		want        int64
		listFrom    int64
	}{
		{name: "tokens mode, gap below the highest", mode: config.ChainModeTokens, startHeight: 100, maxBlocks: 1000, stored: []int64{100, 101, 103, 104}, want: 102, listFrom: 100},
		{name: "tokens mode, no gap", mode: config.ChainModeTokens, startHeight: 100, maxBlocks: 1000, stored: []int64{100, 101, 102}, want: 103, listFrom: 100},
		{name: "tokens mode, start height never stored", mode: config.ChainModeTokens, startHeight: 100, maxBlocks: 1000, stored: []int64{101, 102}, want: 100, listFrom: 100},
		{name: "tokens mode, gap below the retained heights", mode: config.ChainModeTokens, startHeight: 100, maxBlocks: 4, stored: []int64{100, 102, 103, 104, 105}, want: 106, listFrom: 102},
		{name: "tokens mode, gap at the lowest retained height", mode: config.ChainModeTokens, startHeight: 100, maxBlocks: 4, stored: []int64{100, 101, 103, 104, 105}, want: 102, listFrom: 102},
		{name: "full mode", mode: config.ChainModeFull, stored: []int64{100, 101, 102}, want: 990},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var listedFrom int64
			indexer := &ChainIndexer{
				converter: &testutils.MockConverter{
					GetHighestStoredBlockNumberFn: func(context.Context, *node.Node) (int64, error) {
						return tc.stored[len(tc.stored)-1], nil
					},
					GetStoredBlockNumbersFn: func(_ context.Context, _ *node.Node, from int64) ([]int64, error) {
						listedFrom = from
						return slices.DeleteFunc(slices.Clone(tc.stored), func(h int64) bool { return h < from }), nil
					},
				},
				fetcher: &testutils.MockFetcher{
					FetchHighestBlockNumberFn: func(context.Context) (int64, error) { return 1000, nil },
				},
			}
			cfg := &config.Config{
				Chain:   config.ChainConfig{Mode: tc.mode},
				Indexer: config.IndexerConfig{StartBuffer: 10, StartHeight: tc.startHeight, ConcurrentBlocks: 2},
				Pruner:  config.PrunerConfig{MaxBlocks: tc.maxBlocks},
			}

			got, err := indexer.resolveStartHeight(context.Background(), cfg)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.listFrom, listedFrom)
		})
	}
}

// Tokens mode refuses a config without a start height, or whose retention is below the heights
// dispatch can run ahead, when the indexer is created, before any startup work.
func TestCreateIndexer_TokensModeConfig(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		startHeight int
		maxBlocks   int64
		wantErr     error
	}{
		{name: "max_blocks equal to the dispatch window", startHeight: 100, maxBlocks: 4},
		{name: "without a start height", maxBlocks: 1000, wantErr: ErrStartHeightUnset},
		{name: "max_blocks below the dispatch window", startHeight: 100, maxBlocks: 3, wantErr: ErrRetentionBelowDispatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Chain:   config.ChainConfig{Mode: config.ChainModeTokens},
				Indexer: config.IndexerConfig{StartHeight: tc.startHeight, ConcurrentBlocks: 2},
				Pruner:  config.PrunerConfig{MaxBlocks: tc.maxBlocks},
			}
			_, err := CreateIndexer(cfg, evm.Factories())
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

// A tokens-mode start on an empty store begins at start_height. A store whose highest height cannot
// be read fails the start with the query's error: here it holds only a Header without a number,
// which GetHighestStoredBlockNumber reports as chains.ErrBlockNumberCorrupt.
func TestResolveStartHeight_TokensModeHighestStored(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		numberless bool
		want       int64
		wantErr    error
	}{
		{name: "empty store", want: 100},
		{name: "highest height unreadable", numberless: true, wantErr: chains.ErrBlockNumberCorrupt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Chain: config.ChainConfig{
					Name: "Ethereum", Network: "Mainnet", ChainID: 1, Mode: config.ChainModeTokens,
					Tokens:               []config.Token{{Address: "0x8d0d000ee44948fc98c9b98a4fa4921476f08b0d", SupplySlot: "0x35"}},
					StateCaptureInterval: 1,
				},
				Indexer: config.IndexerConfig{StartHeight: 100, ConcurrentBlocks: 2},
				Pruner:  config.PrunerConfig{MaxBlocks: 1000},
			}
			converter, err := evm.NewConverter(cfg)
			require.NoError(t, err)
			sdl, err := converter.GetSchema()
			require.NoError(t, err)
			td := testutils.SetupTestDefraDBWithSchema(t, sdl)
			if tc.numberless {
				headers := converter.Collections().BlockCollection()
				res := td.Node.DB.ExecRequest(context.Background(), fmt.Sprintf(`mutation { add_%s(input: {hash: "0x05"}) { _docID } }`, headers))
				require.Empty(t, res.GQL.Errors)
			}
			indexer := &ChainIndexer{
				converter: converter,
				defraNode: td.Node,
				fetcher: &testutils.MockFetcher{
					FetchHighestBlockNumberFn: func(context.Context) (int64, error) { return 1000, nil },
				},
			}

			got, err := indexer.resolveStartHeight(context.Background(), cfg)
			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.want, got)
		})
	}
}

// Tokens mode starts only with a secp256k1 node identity, the key type an attestation's ES256K
// signature needs; full mode starts with any.
func TestCheckTokensIdentity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		mode    string
		keyType crypto.KeyType
		wantErr error
	}{
		{config.ChainModeTokens, crypto.KeyTypeSecp256k1, nil},
		{config.ChainModeTokens, crypto.KeyTypeSecp256r1, ErrIdentityKeyType},
		{config.ChainModeTokens, crypto.KeyTypeEd25519, ErrIdentityKeyType},
		{config.ChainModeFull, crypto.KeyTypeSecp256r1, nil},
	}
	for _, tc := range cases {
		id, err := identity.Generate(tc.keyType)
		require.NoError(t, err)
		assert.ErrorIs(t, checkTokensIdentity(tc.mode, id), tc.wantErr, "%s %s", tc.mode, tc.keyType)
	}
}

// Tokens mode starts only on a build with a version; full mode starts on any build.
func TestCheckTokensBuild(t *testing.T) {
	t.Parallel()
	cases := []struct {
		mode    string
		version string
		wantErr error
	}{
		{config.ChainModeTokens, config.DevVersion, ErrDevBuildInTokensMode},
		{config.ChainModeTokens, "v0.8.0-ethereum-mainnet", nil},
		{config.ChainModeFull, config.DevVersion, nil},
	}
	for _, tc := range cases {
		assert.ErrorIs(t, checkTokensBuild(tc.mode, tc.version), tc.wantErr, "%s %s", tc.mode, tc.version)
	}
}

// initHealthServer serves the fetcher's state proofs in tokens mode only, behind the schema routes'
// authentication, and not at all when that authentication is none. The fetcher is not connected, so
// an authenticated, well-formed read that reaches it is answered 502 with its error. An unset
// chain.mode is full mode.
func TestInitHealthServer_StateEndpoint(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)
	cases := []struct {
		name        string
		mode        string
		authMode    string
		wantNoKey   int
		wantWithKey int
	}{
		{"full", config.ChainModeFull, constants.SchemaAuthModeToken, http.StatusNotFound, http.StatusNotFound},
		{"unset", "", constants.SchemaAuthModeToken, http.StatusNotFound, http.StatusNotFound},
		{"tokens", config.ChainModeTokens, constants.SchemaAuthModeToken, http.StatusUnauthorized, http.StatusBadGateway},
		{"tokens, schema auth none", config.ChainModeTokens, constants.SchemaAuthModeNone, http.StatusNotFound, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Chain: config.ChainConfig{Name: "Ethereum", Network: "Mainnet", ChainID: 1, Mode: tc.mode},
				Indexer: config.IndexerConfig{
					HealthServerPort: freeHealthPort(t),
					SchemaAuthMode:   tc.authMode,
					SchemaAPIKeys:    []string{"state-key"},
				},
			}
			if tc.mode == config.ChainModeTokens {
				cfg.Chain.Tokens = []config.Token{{Address: "0x8d0d000ee44948fc98c9b98a4fa4921476f08b0d", SupplySlot: "0x35"}}
				cfg.Chain.StateCaptureInterval = 1
			}
			converter, err := evm.NewConverter(cfg)
			require.NoError(t, err)
			fetcher, err := evm.NewFetcherFromConfig(cfg)
			require.NoError(t, err)
			indexer := &ChainIndexer{cfg: cfg, converter: converter, fetcher: fetcher}
			require.NoError(t, indexer.initHealthServer(cfg))
			t.Cleanup(func() { _ = indexer.healthServer.Stop(context.Background()) })

			url := fmt.Sprintf("http://localhost:%d/api/v1/state", cfg.Indexer.HealthServerPort)
			body := `{"blockHash":"0x` + strings.Repeat("ab", 32) + `","address":"0x8d0d000ee44948fc98c9b98a4fa4921476f08b0d","slots":["0x35"]}`
			post := func(key string) (int, string) {
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(body))
				if err != nil {
					return 0, err.Error()
				}
				if key != "" {
					req.Header.Set("Authorization", "Bearer "+key)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return 0, err.Error()
				}
				defer func() { _ = resp.Body.Close() }()
				answer, _ := io.ReadAll(resp.Body)
				return resp.StatusCode, string(answer)
			}
			assert.Eventually(t, func() bool { status, _ := post(""); return status == tc.wantNoKey },
				5*time.Second, 50*time.Millisecond, "POST /api/v1/state without credentials")
			status, answer := post("state-key")
			assert.Equal(t, tc.wantWithKey, status)
			if tc.wantWithKey == http.StatusBadGateway {
				assert.Contains(t, answer, "fetcher not connected")
			}
		})
	}
}

// initHealthServer serves the fetcher's balance reads in tokens mode only, behind the schema routes'
// authentication, and not at all when that authentication is none. The fetcher is not connected, so
// an authenticated, well-formed read that reaches it is answered 502 with its error.
func TestInitHealthServer_BalancesEndpoint(t *testing.T) {
	t.Parallel()
	logger.InitConsoleOnly(true)
	cases := []struct {
		name        string
		mode        string
		authMode    string
		wantNoKey   int
		wantWithKey int
	}{
		{"full", config.ChainModeFull, constants.SchemaAuthModeToken, http.StatusNotFound, http.StatusNotFound},
		{"tokens", config.ChainModeTokens, constants.SchemaAuthModeToken, http.StatusUnauthorized, http.StatusBadGateway},
		{"tokens, schema auth none", config.ChainModeTokens, constants.SchemaAuthModeNone, http.StatusNotFound, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Chain: config.ChainConfig{
					Name: "Tron", Network: "Mainnet", Adapter: "tron", Mode: tc.mode, StateCaptureInterval: 1,
					Tokens: []config.Token{{Address: "a614f803b6fd780986a42c78ec9c7f77e6ded13c"}},
				},
				Indexer: config.IndexerConfig{
					HealthServerPort: freeHealthPort(t),
					SchemaAuthMode:   tc.authMode,
					SchemaAPIKeys:    []string{"balances-key"},
				},
			}
			fetcher, err := tron.NewFetcherFromConfig(cfg)
			require.NoError(t, err)
			indexer := &ChainIndexer{cfg: cfg, converter: tron.NewConverter(cfg), fetcher: fetcher}
			require.NoError(t, indexer.initHealthServer(cfg))
			t.Cleanup(func() { _ = indexer.healthServer.Stop(context.Background()) })

			url := fmt.Sprintf("http://localhost:%d/api/v1/balances", cfg.Indexer.HealthServerPort)
			body := `{"token":"a614f803b6fd780986a42c78ec9c7f77e6ded13c","accounts":["0fa695d6b065707cb4e0ef73b751c93347682bf2"]}`
			post := func(key string) (int, string) {
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(body))
				if err != nil {
					return 0, err.Error()
				}
				if key != "" {
					req.Header.Set("Authorization", "Bearer "+key)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return 0, err.Error()
				}
				defer func() { _ = resp.Body.Close() }()
				answer, _ := io.ReadAll(resp.Body)
				return resp.StatusCode, string(answer)
			}
			assert.Eventually(t, func() bool { status, _ := post(""); return status == tc.wantNoKey },
				5*time.Second, 50*time.Millisecond, "POST /api/v1/balances without credentials")
			status, answer := post("balances-key")
			assert.Equal(t, tc.wantWithKey, status)
			if tc.wantWithKey == http.StatusBadGateway {
				assert.Contains(t, answer, "fetcher not connected")
			}
		})
	}
}

// StartIndexing gives the block handler the node identity, so a statement signed on a context that
// carries none, as a balances request's does, is signed with the node's key.
func TestStartIndexing_SignsStatementsWithNodeIdentity(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	logger.InitConsoleOnly(true)
	indexer := startSignMessagesIndexer(t, "test-secret-for-statements-123", testDefraRandomURL, testDefraP2PDisabled,
		func() *httptest.Server { return newMockRPCServerForIntegration(make(chan struct{}, 100)) })

	signer, _, err := indexer.blockHandler.SignStatement(context.Background(), []byte("statement"))
	require.NoError(t, err)
	nodeKey, err := indexer.GetNodePublicKey()
	require.NoError(t, err)
	assert.Equal(t, nodeKey, signer)
}
