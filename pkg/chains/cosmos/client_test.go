package cosmos

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		return NewClient(fixtures, answering, "", 0)
	}
	return NewClient(answering, fixtures, "", 0)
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

func TestConvertEvents_DropsIndexFlag(t *testing.T) {
	t.Parallel()
	// The same event from two nodes with different index-events settings.
	var indexed, unindexed []abciEvent
	require.NoError(t, json.Unmarshal([]byte(`[{"type":"transfer","attributes":[{"key":"amount","value":"5ukava","index":true}]}]`), &indexed))
	require.NoError(t, json.Unmarshal([]byte(`[{"type":"transfer","attributes":[{"key":"amount","value":"5ukava","index":false}]}]`), &unindexed))

	got := convertEvents(indexed)
	assert.Equal(t, convertEvents(unindexed), got)
	assert.JSONEq(t, `[{"key":"amount","value":"5ukava"}]`, got[0].Attributes)
}

func TestClientFetchBlock_FixtureAttributesHaveNoIndexFlag(t *testing.T) {
	t.Parallel()
	for _, height := range []int64{5708560, 23208969} {
		block := fetchFixtureBlock(t, height)
		for _, ev := range block.FinalizeEvents {
			assert.NotContains(t, ev.Attributes, `"index"`)
		}
		for _, tx := range block.Transactions {
			for _, ev := range tx.Events {
				assert.NotContains(t, ev.Attributes, `"index"`)
			}
		}
	}
}

func TestBuildDocs_FailedTxLogDoesNotChangeDocs(t *testing.T) {
	t.Parallel()
	// The same failed transaction from two nodes, one of them run with --trace.
	const height = 5708560
	docsWithLog := func(log string) []map[string]any {
		server := newFixtureServer(t, func(results map[string]any) {
			txs, ok := results["txs_results"].([]any)
			require.True(t, ok)
			require.NotEmpty(t, txs)
			tx, ok := txs[0].(map[string]any)
			require.True(t, ok)
			tx["code"] = 5
			tx["codespace"] = "sdk"
			tx["log"] = log
		})
		block, err := NewClient(server.URL, server.URL, "", 0).FetchBlock(context.Background(), height)
		require.NoError(t, err)
		txDocs, msgDocs, eventDocs := newTestConverter(t).buildDocs(block)
		return append(append(txDocs, msgDocs...), eventDocs...)
	}

	plain := docsWithLog("insufficient funds")
	traced := docsWithLog("insufficient funds\ngoroutine 1 [running]:\nmain.main()")
	assert.Equal(t, plain, traced)
	assert.EqualValues(t, 5, plain[0]["code"])
	assert.Equal(t, "sdk", plain[0]["codespace"])
	assert.NotContains(t, plain[0], "log")
}

// chainServer answers CometBFT /status with network and REST blocks/latest
// with chainID, and serves the fixtures otherwise.
func chainServer(t *testing.T, network, chainID string) *httptest.Server {
	t.Helper()
	fixtures := newFixtureServer(t, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":%q}}}`, network)
		case "/cosmos/base/tendermint/v1beta1/blocks/latest":
			_, _ = fmt.Fprintf(w, `{"block":{"header":{"chain_id":%q}}}`, chainID)
		default:
			fixtures.Config.Handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

const shinzohubChainID = "91273001" // the chain of the 5708560 fixture

func TestClientConnect_BothEndpointsOnTheChain(t *testing.T) {
	t.Parallel()
	server := chainServer(t, shinzohubChainID, shinzohubChainID)
	client := NewClient(server.URL, server.URL, shinzohubChainID, 0)
	require.NoError(t, client.Connect(context.Background()))

	_, err := client.FetchBlock(context.Background(), lagHeight)
	require.NoError(t, err)
}

func TestClientConnect_EndpointOnAnotherChainFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, network, restChainID, want string
	}{
		{name: "CometBFT on Kava", network: "kava_2222-10", restChainID: shinzohubChainID, want: "CometBFT serves network"},
		{name: "REST on Kava", network: shinzohubChainID, restChainID: "kava_2222-10", want: "REST serves chain"},
		// Both endpoints agree, but on another network than the configured one.
		{name: "both on devnet", network: "91273002", restChainID: "91273002", want: "CometBFT serves network"},
		{name: "no network", want: "CometBFT serves network"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := chainServer(t, tc.network, tc.restChainID)
			err := NewClient(server.URL, server.URL, shinzohubChainID, 0).Connect(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), shinzohubChainID)
		})
	}
}

func TestClientConnect_NoChainIDFails(t *testing.T) {
	t.Parallel()
	server := chainServer(t, shinzohubChainID, shinzohubChainID)
	require.Error(t, NewClient(server.URL, server.URL, "", 0).Connect(context.Background()))
}

func TestClientFetchBlock_BlockFromAnotherChainFails(t *testing.T) {
	t.Parallel()
	// Both endpoints report Kava, but the REST block served is ShinzoHub's.
	server := chainServer(t, "kava_2222-10", "kava_2222-10")
	client := NewClient(server.URL, server.URL, "kava_2222-10", 0)
	require.NoError(t, client.Connect(context.Background()))

	_, err := client.FetchBlock(context.Background(), lagHeight)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "REST returned chain")
}
