package cosmos

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	pkgerrors "github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
)

// fakeEVM is the EVM side of a Fetcher; only FetchBlock is called.
type fakeEVM struct {
	chains.Fetcher

	block any
	err   error
}

func (f fakeEVM) FetchBlock(context.Context, int64) (any, error) { return f.block, f.err }

func TestFetcherFetchBlock_BundlesBothViews(t *testing.T) {
	t.Parallel()
	evmBlock := &struct{ Number int64 }{Number: lagHeight}
	server := newFixtureServer(t, nil)
	fetcher := NewFetcher(fakeEVM{block: evmBlock}, NewClient(server.URL, server.URL, "", 0))

	raw, err := fetcher.FetchBlock(context.Background(), lagHeight)
	require.NoError(t, err)
	bundle, ok := raw.(*Bundle)
	require.True(t, ok, "FetchBlock returns a *Bundle, got %T", raw)
	assert.Same(t, evmBlock, bundle.EVM)
	require.NotNil(t, bundle.Cosmos)
	assert.Equal(t, int64(lagHeight), bundle.Cosmos.Height)
}

func TestFetcherFetchBlock_EVMErrorWinsUnwrapped(t *testing.T) {
	t.Parallel()
	evmErr := errors.New("block not found")
	// The Cosmos side fails too; the EVM error is the one returned, as is.
	cosmos := cosmosAnswers{status: http.StatusInternalServerError, body: cometInternalErr}.client(t)
	fetcher := NewFetcher(fakeEVM{err: evmErr}, cosmos)

	_, err := fetcher.FetchBlock(context.Background(), lagHeight)
	assert.Same(t, evmErr, err)
}

func TestFetcherFetchBlock_CosmosBehindIsNotFound(t *testing.T) {
	t.Parallel()
	for _, answers := range behindAnswers {
		t.Run(answers.name, func(t *testing.T) {
			t.Parallel()
			fetcher := NewFetcher(fakeEVM{block: struct{}{}}, answers.client(t))
			_, err := fetcher.FetchBlock(context.Background(), lagHeight)
			require.ErrorIs(t, err, ErrHeightNotYetAvailable)
			assert.True(t, pkgerrors.IsErrNotFound(err), "the processor must wait for the height: %v", err)
		})
	}
}

func TestFetcherFetchBlock_CosmosPrunedIsNotNotFound(t *testing.T) {
	t.Parallel()
	for _, answers := range failingAnswers {
		t.Run(answers.name, func(t *testing.T) {
			t.Parallel()
			fetcher := NewFetcher(fakeEVM{block: struct{}{}}, answers.client(t))
			_, err := fetcher.FetchBlock(context.Background(), lagHeight)
			require.Error(t, err)
			assert.False(t, pkgerrors.IsErrNotFound(err), "waiting never clears this: %v", err)
		})
	}
}

func TestFetcherConnect_ChecksCosmosChain(t *testing.T) {
	t.Parallel()
	server := chainServer(t, "kava_2222-10", shinzohubChainID)
	fetcher := NewFetcher(connectingEVM{}, NewClient(server.URL, server.URL, shinzohubChainID, 0))
	require.Error(t, fetcher.Connect(context.Background()))
}

// connectingEVM is an EVM side whose Connect succeeds.
type connectingEVM struct {
	chains.Fetcher
}

func (connectingEVM) Connect(context.Context) error { return nil }
