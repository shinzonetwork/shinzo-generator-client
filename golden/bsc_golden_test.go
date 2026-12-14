//go:build integration
// +build integration

package golden

// The BSC full-mode spec: the evm spec for a chain that still serves
// totalDifficulty. Ethereum's modern nodes omit the field, so the shared
// coverage bar cannot check it; this case fails the run when the node's
// value does not reach the bundle, and the block golden freezes the digits.

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
)

// bscSpec implements chainSpec for BSC mainnet in full mode.
type bscSpec struct {
	evmSpec
}

// fetcher dials under the "BSC" chain name so the freeze rides the adapter
// registry like a real BSC client, not the default adapter the shared
// fetcher's nameless dial always resolves to.
func (bscSpec) fetcher(t *testing.T, serverURL string) chains.Fetcher {
	client, err := evm.NewEthereumClientForChain(context.Background(), serverURL, "", "", "X-Api-Key", 0, "BSC")
	require.NoError(t, err)
	return evm.NewFetcher(client, 4)
}

// assertCoverage extends the shared bundle bar with the totalDifficulty
// requirement. The stored form is a decimal string, so a positive decimal
// proves the node served a non-null value and the raw pipeline passed it
// through; an empty or zero value is the old typed pipeline's behaviour,
// which must not come back.
func (bscSpec) assertCoverage(t *testing.T, raw any) {
	bundle, ok := raw.(*evm.BlockBundle)
	require.True(t, ok, "expected *evm.BlockBundle, got %T", raw)
	assertBundleCoverage(t, bundle)

	total, ok := new(big.Int).SetString(bundle.Block.TotalDifficulty, 10)
	require.True(t, ok && total.Sign() > 0,
		"block %s: totalDifficulty %q is not a positive decimal; the node did not serve it, or the raw pipeline dropped it",
		bundle.Block.Number, bundle.Block.TotalDifficulty)
}
