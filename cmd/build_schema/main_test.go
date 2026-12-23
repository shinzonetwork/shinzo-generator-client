package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/tron"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRun_EthereumMainnetSchema(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Ethereum", "--network", "Mainnet"}, &buf))
	sdl := buf.String()
	assert.NotEmpty(t, sdl)
	for _, typeName := range evm.DefaultCollections() {
		assert.Contains(t, sdl, typeName)
	}
}

func TestRun_WithChain(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Arbitrum", "--network", "Mainnet"}, &buf))
	sdl := buf.String()
	assert.NotEmpty(t, sdl)
	assert.NotContains(t, sdl, evm.DefaultCollectionPrefix)
	assert.Contains(t, sdl, "Arbitrum__Mainnet__Block")
}

func TestRun_ChainReplacesAllCollectionTypes(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Optimism", "--network", "Mainnet"}, &buf))
	sdl := buf.String()
	collections := evm.NewCollectionNames("Optimism__Mainnet")
	for _, name := range collections.AllCollections() {
		assert.Contains(t, sdl, name)
	}
}

func TestRun_InvalidFlag(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.Error(t, run([]string{"build_schema", "--nonexistent"}, &buf))
}

func TestRun_EthereumMainnetOutputMatchesFacade(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Ethereum", "--network", "Mainnet"}, &buf))
	expected, err := evm.NewCollectionNames(evm.DefaultCollectionPrefix).MergedSDL()
	require.NoError(t, err)
	assert.Equal(t, expected, buf.String())
}

func TestRun_OutputWithChainMatchesFacade(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Arbitrum", "--network", "Mainnet"}, &buf))
	expected, err := evm.NewCollectionNames("Arbitrum__Mainnet").MergedSDL()
	require.NoError(t, err)
	assert.Equal(t, expected, buf.String())
}

func TestRun_ExplicitEVMAdapter(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Ethereum", "--network", "Mainnet", "--adapter", config.DefaultChainAdapter}, &buf))
	assert.Contains(t, buf.String(), "Ethereum__Mainnet__Block")
}

func TestRun_SolanaAdapter(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Solana", "--network", "Devnet", "--adapter", config.SolanaAdapter}, &buf))
	assert.Contains(t, buf.String(), "Solana__Devnet__Block")
	assert.NotContains(t, buf.String(), evm.DefaultCollectionPrefix)
}

func TestRun_SolanaSingleFile(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Solana", "--network", "Mainnet", "--adapter", config.SolanaAdapter, "--file", "block.graphql"}, &buf))
	assert.Contains(t, buf.String(), "type Solana__Mainnet__Block")
	assert.NotContains(t, buf.String(), "type Solana__Mainnet__Transaction")
}

func TestRun_SolanaListFiles(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Solana", "--network", "Mainnet", "--adapter", config.SolanaAdapter, "--list-files"}, &buf))
	output := strings.TrimSpace(buf.String())
	assert.NotEmpty(t, output)
	assert.Contains(t, output, "transaction.graphql")
	assert.NotContains(t, output, "accessListEntry.graphql")
}

func TestRun_ExplicitTronAdapter(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Tron", "--network", "Mainnet", "--adapter", config.TronChainAdapter}, &buf))
	assert.Contains(t, buf.String(), "Tron__Mainnet__Block")
}

func TestRun_TronMainnetSchema(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Tron", "--network", "Mainnet", "--adapter", config.TronChainAdapter}, &buf))
	sdl := buf.String()
	expected, err := tron.NewCollectionNames(tron.DefaultCollectionPrefix).MergedSDL()
	require.NoError(t, err)
	assert.Equal(t, expected, sdl)
	for _, typeName := range tron.DefaultCollections() {
		assert.Contains(t, sdl, typeName)
	}
}

func TestRun_Mode(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Bsc", "--network", "Mainnet", "--mode", "tokens"}, &buf))
	expected, err := evm.NewTokenCollectionNames("Bsc__Mainnet").MergedSDL()
	require.NoError(t, err)
	assert.Equal(t, expected, buf.String())

	err = run([]string{"build_schema", "--chain", "Bsc", "--network", "Mainnet", "--mode", "logs"}, &buf)
	require.ErrorIs(t, err, config.ErrInvalidChainMode)

	buf.Reset()
	require.NoError(t, run([]string{"build_schema", "--chain", "Tron", "--network", "Nile", "--adapter", config.TronChainAdapter, "--mode", "tokens"}, &buf))
	expected, err = tron.NewTokenCollectionNames("Tron__Nile").MergedSDL()
	require.NoError(t, err)
	assert.Equal(t, expected, buf.String())

	err = run([]string{"build_schema", "--chain", "Bitcoin", "--network", "Mainnet", "--adapter", config.BitcoinAdapter, "--mode", "tokens"}, &buf)
	require.ErrorIs(t, err, config.ErrInvalidChainMode)
}

func TestRun_UnknownAdapterFails(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	err := run([]string{"build_schema", "--chain", "Ethereum", "--network", "Mainnet", "--adapter", "litecoin"}, &buf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `chain adapter "litecoin" not supported`)
	assert.Contains(t, err.Error(), "evm, tron, bitcoin, solana")
	assert.Empty(t, buf.String())
}

func TestRun_ExplicitBitcoinAdapter(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Bitcoin", "--network", "Signet", "--adapter", config.BitcoinAdapter}, &buf))
	sdl := buf.String()
	assert.NotEmpty(t, sdl)
	assert.Contains(t, sdl, "Bitcoin__Signet__Block")
	assert.Contains(t, sdl, "Bitcoin__Signet__TxInput")
	assert.NotContains(t, sdl, evm.DefaultCollectionPrefix, "no EVM leak in the bitcoin schema")

	var bufFiles bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Bitcoin", "--network", "Mainnet", "--adapter", config.BitcoinAdapter, "--list-files"}, &bufFiles))
	assert.Contains(t, bufFiles.String(), "txInput.graphql", "bitcoin adapter must list its own collection files")
}

func TestRun_ExplicitCosmosAdapter(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Kava", "--network", "Mainnet", "--adapter", config.CosmosChainAdapter}, &buf))
	sdl := buf.String()
	for _, table := range []string{"Block", "Transaction", "CosmosTransaction", "CosmosMessage", "CosmosEvent"} {
		assert.Contains(t, sdl, "type Kava__Mainnet__"+table+" ", "cosmos schema must declare %s", table)
	}
	assert.NotContains(t, sdl, evm.DefaultCollectionPrefix, "no Ethereum prefix leak in the cosmos schema")
}

func TestRun_SingleFile(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Ethereum", "--network", "Mainnet", "--file", "block.graphql"}, &buf))
	sdl := buf.String()
	assert.NotEmpty(t, sdl)
	assert.Contains(t, sdl, "Ethereum__Mainnet__Block")
	assert.NotContains(t, sdl, "type Ethereum__Mainnet__Transaction")
}

func TestRun_SingleFileWithChain(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--file", "block.graphql", "--chain", "Arbitrum", "--network", "Mainnet"}, &buf))
	sdl := buf.String()
	assert.NotContains(t, sdl, "Ethereum__Mainnet")
	assert.Contains(t, sdl, "Arbitrum__Mainnet__Block")
}

func TestRun_SingleFileNotFound(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.Error(t, run([]string{"build_schema", "--chain", "Ethereum", "--network", "Mainnet", "--file", "nonexistent.graphql"}, &buf))
}

func TestRun_ListFiles(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--chain", "Ethereum", "--network", "Mainnet", "--list-files"}, &buf))
	output := strings.TrimSpace(buf.String())
	assert.NotEmpty(t, output)
	lines := strings.Split(output, "\n")
	files, err := evm.NewCollectionNames(evm.DefaultCollectionPrefix).CollectionFiles()
	require.NoError(t, err)
	expected := make([]string, 0, len(files))
	for _, f := range files {
		expected = append(expected, f.File)
	}
	assert.Equal(t, expected, lines)
}

func TestRun_ListFilesIgnoresChain(t *testing.T) {
	t.Parallel()
	var bufEthereum, bufArbitrum bytes.Buffer
	require.NoError(t, run([]string{"build_schema", "--list-files", "--chain", "Ethereum", "--network", "Mainnet"}, &bufEthereum))
	require.NoError(t, run([]string{"build_schema", "--list-files", "--chain", "Arbitrum", "--network", "Mainnet"}, &bufArbitrum))
	assert.Equal(t, bufEthereum.String(), bufArbitrum.String())
}

func TestRun_PrefixFlagFails(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	err := run([]string{"build_schema", "--prefix", "Arbitrum__Mainnet"}, &buf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--prefix is no longer supported")
	assert.Contains(t, err.Error(), "--chain, --network, and --adapter")
	assert.Empty(t, buf.String())
}

func TestRun_ChainAndNetworkRequired(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string
	}{
		{name: "neither", args: []string{"build_schema"}},
		{name: "no network", args: []string{"build_schema", "--chain", "BSC"}},
		{name: "no chain", args: []string{"build_schema", "--network", "Testnet"}},
		{name: "list files", args: []string{"build_schema", "--list-files"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			require.ErrorIs(t, run(tc.args, &buf), errChainFlagsUnset)
			assert.Empty(t, buf.String())
		})
	}
}

func TestRun_InvalidChainName(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	err := run([]string{"build_schema", "--chain", "Arbitrum One", "--network", "Mainnet"}, &buf)
	require.ErrorIs(t, err, config.ErrInvalidChainName)
	assert.Empty(t, buf.String())
}
