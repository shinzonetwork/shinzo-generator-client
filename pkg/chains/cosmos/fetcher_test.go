package cosmos

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	pkgerrors "github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
)

const lagHeight = 5708560

// Answers of a node one block behind lagHeight, and of one that pruned it.
const (
	restBehindBody   = `{"code":3,"message":"invalid height: requested height 5708560 but height must not be less than 1 or greater than the current height 5708559","details":[]}`
	cometBehindBody  = `{"jsonrpc":"2.0","id":-1,"error":{"code":-32603,"message":"Internal error","data":"height 5708560 must be less than or equal to the current blockchain height 5708559"}}`
	cometNoResults   = `{"jsonrpc":"2.0","id":-1,"error":{"code":-32603,"message":"Internal error","data":"could not find results for height #5708560"}}`
	cometPrunedBody  = `{"jsonrpc":"2.0","id":-1,"error":{"code":-32603,"message":"Internal error","data":"height 5708560 is not available, lowest height is 5800000"}}`
	restPrunedBody   = `{"code":3,"message":"height 5708560 is not available, lowest height is 5800000","details":[]}`
	cometInternalErr = `{"jsonrpc":"2.0","id":-1,"error":{"code":-32603,"message":"Internal error","data":"database closed"}}`
)

// answerServer answers every request with status and body.
func answerServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

// cosmosAnswers is one Cosmos client whose REST or CometBFT side (or neither)
// gives a fixed answer while the other serves the fixtures.
type cosmosAnswers struct {
	name   string
	rest   bool // the REST side answers, else CometBFT
	status int
	body   string
}

func (a cosmosAnswers) client(t *testing.T) *Client {
	t.Helper()
	fixtures := newFixtureServer(t, nil).URL
	answering := answerServer(t, a.status, a.body).URL
	if a.rest {
		return NewClient(fixtures, answering, 0)
	}
	return NewClient(answering, fixtures, 0)
}

var behindAnswers = []cosmosAnswers{ //nolint:gochecknoglobals // read-only test table
	{name: "REST behind", rest: true, status: http.StatusInternalServerError, body: restBehindBody},
	{name: "CometBFT behind", status: http.StatusInternalServerError, body: cometBehindBody},
	{name: "CometBFT results not saved", status: http.StatusInternalServerError, body: cometNoResults},
	{name: "CometBFT behind with status 200", status: http.StatusOK, body: cometBehindBody},
}

var failingAnswers = []cosmosAnswers{ //nolint:gochecknoglobals // read-only test table
	{name: "REST pruned", rest: true, status: http.StatusInternalServerError, body: restPrunedBody},
	{name: "CometBFT pruned", status: http.StatusInternalServerError, body: cometPrunedBody},
	{name: "CometBFT pruned with status 200", status: http.StatusOK, body: cometPrunedBody},
	{name: "CometBFT internal error", status: http.StatusInternalServerError, body: cometInternalErr},
}

func TestClientFetchBlock_NodeBehindIsNotFound(t *testing.T) {
	t.Parallel()
	for _, answers := range behindAnswers {
		t.Run(answers.name, func(t *testing.T) {
			t.Parallel()
			_, err := answers.client(t).FetchBlock(context.Background(), lagHeight)
			require.ErrorIs(t, err, ErrHeightNotYetAvailable)
			assert.True(t, pkgerrors.IsErrNotFound(err), "the processor must wait for the height: %v", err)
		})
	}
}

func TestClientFetchBlock_PrunedOrFailingIsNotNotFound(t *testing.T) {
	t.Parallel()
	for _, answers := range failingAnswers {
		t.Run(answers.name, func(t *testing.T) {
			t.Parallel()
			_, err := answers.client(t).FetchBlock(context.Background(), lagHeight)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrHeightNotYetAvailable)
			assert.False(t, pkgerrors.IsErrNotFound(err), "waiting never clears this: %v", err)
		})
	}
}

func TestHeightNotYetAvailable_LongBodyBeyondPreview(t *testing.T) {
	t.Parallel()
	// The marker sits past the quoted preview; the whole body must be matched.
	padded := `{"padding":"` + strings.Repeat("x", 2*errorBodyPreviewBytes) + `","message":` + restBehindBody + `}`
	client := cosmosAnswers{rest: true, status: http.StatusInternalServerError, body: padded}.client(t)
	_, err := client.FetchBlock(context.Background(), lagHeight)
	require.ErrorIs(t, err, ErrHeightNotYetAvailable)
}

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
	fetcher := NewFetcher(fakeEVM{block: evmBlock}, NewClient(server.URL, server.URL, 0))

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
