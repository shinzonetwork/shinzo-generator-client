//go:build integration
// +build integration

package golden

// The solana tokens-mode spec: a fetcher built from the case's tokens-mode
// config reads the solana case's block, whose one USDT transaction becomes the
// case's one record.

import (
	"context"
	"slices"
	"testing"

	"github.com/shinzonetwork/shinzo-evidence-codec/rule"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/solana"
)

// solanaUSDT is the USDT mint on Solana.
const solanaUSDT = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"

// solanaTokensConfig lists USDT.
func solanaTokensConfig() *config.Config {
	return &config.Config{
		Chain: config.ChainConfig{
			Name: "Solana", Network: "Mainnet", Adapter: config.SolanaAdapter, Mode: config.ChainModeTokens,
			Tokens: []config.Token{{Address: solanaUSDT}},
		},
		Indexer: config.IndexerConfig{MaxDocsPerTxn: 1000},
	}
}

// solanaTokensSpec implements chainSpec for a tokens-mode solana chain.
type solanaTokensSpec struct {
	solanaSpec
	cfg *config.Config
}

// fixtures reads the solana case's block.
func (solanaTokensSpec) fixtures(t *testing.T, _ string) []chainFixture {
	return solanaSpec{}.fixtures(t, "solana")
}

func (solanaTokensSpec) ruleConfig() rule.Config {
	return rule.Config{Chain: "solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp", Assets: []rule.Asset{{ID: solanaUSDT}}}
}

// fetcher builds the fetcher from the case's config and connects it, as
// production does.
func (s solanaTokensSpec) fetcher(t *testing.T, serverURL string) chains.Fetcher {
	cfg := *s.cfg
	cfg.Solana = config.SolanaConfig{NodeURL: serverURL, Commitment: "finalized", MaxSupportedTransactionVersion: 1}
	fetcher, err := solana.NewFetcherFromConfig(&cfg)
	require.NoError(t, err)
	require.NoError(t, fetcher.Connect(context.Background()), "connect to the fixture server")
	return fetcher
}

func (solanaTokensSpec) assertCoverage(t *testing.T, raw any) {
	block, ok := raw.(*solana.Block)
	require.True(t, ok, "expected *solana.Block, got %T", raw)
	held := slices.ContainsFunc(block.Transactions, func(tx solana.Transaction) bool {
		return tx.Err == "" && slices.ContainsFunc(tx.PostTokenBalances, func(b solana.TokenBalance) bool { return b.Mint == solanaUSDT })
	})
	require.True(t, held, "the block must hold a USDT transaction that succeeded")
}

// goldens are tokenGoldenCollections with the header's parent slot.
func (solanaTokensSpec) goldens() []goldenCollectionSpec {
	specs := slices.Clone(tokenGoldenCollections)
	specs[0].fields = []string{"number", "hash", "parentNumber", "parentHash", "timestamp", "raw"}
	return specs
}
