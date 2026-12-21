//go:build integration
// +build integration

package golden

// The tron tokens-mode spec: a fetcher built from the case's tokens-mode
// config, whose blocks come from the gRPC API and whose supply readings come
// from one simulated call.

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shinzonetwork/shinzo-evidence-codec/rule"
	codectron "github.com/shinzonetwork/shinzo-evidence-codec/tron"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/tron"
)

// The USDT and USD1 contracts on Tron, and Tether's treasury wallet, without
// Tron's 41 prefix.
const (
	tronUSDT     = "a614f803b6fd780986a42c78ec9c7f77e6ded13c"
	tronUSD1     = "91bed8e784249c91611e61c4585c40e21fd0ace2"
	tronTreasury = "66426c7ac3d98b29191063833345b6bc540d7278"
)

// tronTokensConfig lists USDT with Tether's treasury wallet and USD1, read
// every 10 blocks.
func tronTokensConfig() *config.Config {
	return &config.Config{
		Chain: config.ChainConfig{
			Name: "Tron", Network: "Mainnet", Adapter: config.TronChainAdapter, Mode: config.ChainModeTokens,
			Tokens:               []config.Token{{Address: tronUSDT, Wallets: []string{tronTreasury}}, {Address: tronUSD1}},
			StateCaptureInterval: 10,
		},
		Indexer: config.IndexerConfig{MaxDocsPerTxn: 1000},
	}
}

// tronTokensSpec implements chainSpec for a tokens-mode tron chain.
type tronTokensSpec struct {
	tronSpec
	cfg *config.Config
}

func (tronTokensSpec) fixtures(t *testing.T, folder string) []chainFixture {
	return loadChainFixtures(t, folder, func(t *testing.T, raw json.RawMessage) (int64, string) {
		header := tronHeader(t, tronBlockBytes(t, raw))
		return int64(header.Number), hex.EncodeToString(header.ID[:])
	}, "golden/README.md describes its three files")
}

func (tronTokensSpec) ruleConfig() rule.Config {
	return rule.Config{Chain: "tron:728126428", Assets: []rule.Asset{{ID: tronUSDT}, {ID: tronUSD1}}}
}

// tronBlockBytes returns the protobuf-encoded block of a blocks fixture.
func tronBlockBytes(t *testing.T, raw json.RawMessage) []byte {
	var fixture struct {
		Block string `json:"block"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))
	block, err := hex.DecodeString(fixture.Block)
	require.NoError(t, err)
	return block
}

func tronHeader(t *testing.T, block []byte) codectron.Header {
	raw, _, err := codectron.SplitBlock(block)
	require.NoError(t, err)
	header, err := codectron.HeaderFromRaw(raw)
	require.NoError(t, err)
	return header
}

// server replays the case's one block on both APIs at one address: the gRPC API
// over unencrypted HTTP/2, and the wallet API as JSON.
func (s tronTokensSpec) server(t *testing.T, fixtures []chainFixture, _ receiptMode) *httptest.Server {
	require.Len(t, fixtures, 1)
	fixture := fixtures[0]
	block := tronBlockBytes(t, fixture.blockRaw)
	genesis := map[string]any{"blockID": "00000000000000001ebf88508a03865c71d452e25f4d51194196a1d22b6653dc"}
	summary := map[string]any{
		"blockID":      fixture.hash,
		"block_header": map[string]any{"raw_data": map[string]any{"number": fixture.height}},
	}

	mux := http.NewServeMux()
	for _, method := range []string{"GetNowBlock", "GetBlockByNum"} {
		mux.HandleFunc("/protocol.WalletSolidity/"+method, func(w http.ResponseWriter, _ *http.Request) { writeGRPC(w, block) })
	}
	mux.HandleFunc("/wallet/getblockbynum", func(w http.ResponseWriter, r *http.Request) {
		if body, err := io.ReadAll(r.Body); err == nil && string(body) == `{"num":0}` {
			writeTronJSON(w, genesis)
			return
		}
		writeTronJSON(w, summary)
	})
	mux.HandleFunc("/walletsolidity/getblock", func(w http.ResponseWriter, _ *http.Request) { writeTronJSON(w, summary) })
	mux.HandleFunc("/walletsolidity/gettransactioninfobyblocknum", func(w http.ResponseWriter, _ *http.Request) { writeTronJSON(w, fixture.receiptsRaw) })
	mux.HandleFunc("/walletsolidity/triggerconstantcontract", func(w http.ResponseWriter, _ *http.Request) { writeTronJSON(w, fixture.proofRaw) })

	server := httptest.NewUnstartedServer(mux)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	return server
}

// writeGRPC writes message as the successful answer to a unary gRPC call.
func writeGRPC(w http.ResponseWriter, message []byte) {
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Trailer", "Grpc-Status")
	_, _ = w.Write(append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...))
	w.Header().Set("Grpc-Status", "0")
}

// fetcher builds the fetcher from the case's config and connects it, as
// production does.
func (s tronTokensSpec) fetcher(t *testing.T, serverURL string) chains.Fetcher {
	cfg := *s.cfg
	cfg.Tron = config.TronConfig{NodeURL: serverURL, GRPCURL: serverURL}
	fetcher, err := tron.NewFetcherFromConfig(&cfg)
	require.NoError(t, err)
	require.NoError(t, fetcher.Connect(context.Background()), "connect to the fixture server")
	return fetcher
}

func (tronTokensSpec) assertCoverage(t *testing.T, raw any) {
	bundle, ok := raw.(*tron.TokensBundle)
	require.True(t, ok, "expected *tron.TokensBundle, got %T", raw)
	require.Len(t, bundle.Readings, 2, "the block must carry a reading of each token")
}

func (tronTokensSpec) goldens() []goldenCollectionSpec {
	return tokenGoldenCollections
}
