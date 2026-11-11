//go:build integration
// +build integration

package golden

// The evm tokens-mode spec: the evm spec with a fetcher built from the case's
// tokens-mode config and the four tables tokens mode stores.

import (
	"bytes"
	"context"
	"net/http/httptest"
	"testing"

	"github.com/sourcenetwork/defradb/acp/identity"
	"github.com/sourcenetwork/defradb/crypto"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
)

// usd1 is the USD1 contract on Ethereum and BSC; its total supply is in
// storage slot 0x35 on both.
const usd1 = "0x8d0d000ee44948fc98c9b98a4fa4921476f08b0d"

// evmTokensSpec implements chainSpec for a tokens-mode evm chain. captures is
// how many supply captures each of the case's blocks carries.
type evmTokensSpec struct {
	evmSpec
	cfg      *config.Config
	captures int
}

// tokensConfig is a tokens-mode config listing USD1, capturing its supply at
// every height that is a multiple of interval.
func tokensConfig(name string, chainID uint64, interval int64) *config.Config {
	return &config.Config{
		Chain: config.ChainConfig{
			Name: name, Network: "Mainnet", Mode: config.ChainModeTokens, ChainID: chainID,
			Tokens:               []config.Token{{Address: usd1, SupplySlot: "0x35"}},
			StateCaptureInterval: interval,
		},
		Indexer: config.IndexerConfig{MaxDocsPerTxn: 1000, ReceiptWorkers: 8},
	}
}

// goldenIdentity is a fixed secp256k1 identity, so the attestations a
// tokens-mode case signs are the same on every run.
func goldenIdentity(t *testing.T) identity.FullIdentity {
	t.Helper()
	key, err := crypto.PrivateKeyFromBytes(crypto.KeyTypeSecp256k1, bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)
	ident, err := identity.FromPrivateKey(key)
	require.NoError(t, err)
	return ident
}

func (s evmTokensSpec) server(t *testing.T, fixtures []chainFixture, mode receiptMode) *httptest.Server {
	return newFixtureRPCServer(evmFixtures(t, fixtures), mode.failBatchReceipts, s.cfg.Chain.ChainID).Server
}

// fetcher builds the fetcher from the case's config and connects it, as
// production does.
func (s evmTokensSpec) fetcher(t *testing.T, serverURL string) chains.Fetcher {
	cfg := *s.cfg
	cfg.Geth.NodeURL = serverURL
	fetcher, err := evm.NewFetcherFromConfig(&cfg)
	require.NoError(t, err)
	require.NoError(t, fetcher.Connect(context.Background()), "connect to the fixture server")
	return fetcher
}

func (s evmTokensSpec) assertCoverage(t *testing.T, raw any) {
	bundle, ok := raw.(*evm.BlockBundle)
	require.True(t, ok, "expected *evm.BlockBundle, got %T", raw)
	require.Len(t, bundle.StateCaptures, s.captures, "supply captures at block %s", bundle.Block.Number)
}

func (evmTokensSpec) goldens() []goldenCollectionSpec {
	return evmTokenGoldenCollections
}

// evmTokenGoldenCollections are the tables a tokens-mode case freezes.
var evmTokenGoldenCollections = []goldenCollectionSpec{
	{
		name:   "header",
		column: func(c chains.Collections) string { return c.(*evm.CollectionNames).Header },
		fields: []string{"number", "hash", "parentHash", "timestamp", "raw"},
	},
	{
		name:   "evidence",
		column: func(c chains.Collections) string { return c.(*evm.CollectionNames).Evidence },
		fields: []string{"blockNumber", "blockHash", "asset", "records", "proof"},
	},
	{
		name:   "stateCapture",
		column: func(c chains.Collections) string { return c.(*evm.CollectionNames).StateCapture },
		fields: []string{"blockNumber", "blockHash", "asset", "value", "proof"},
	},
	{
		name:   "blockAttestation",
		column: func(c chains.Collections) string { return c.(*evm.CollectionNames).BlockAttestation },
		fields: []string{"blockNumber", "blockHash", "statement", "signatureType", "signer", "signature"},
	},
}
