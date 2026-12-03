package tron

import (
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	codectron "github.com/shinzonetwork/shinzo-evidence-codec/tron"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

const finalBlockNumber = 88527859

// finalBlock is mainnet block 88527859: its bytes as the gRPC API returned them, and each transaction's ID and logs.
type finalBlock struct {
	raw      []byte
	header   codectron.Header
	receipts []*TransactionInfo
}

func loadFinalBlock(t *testing.T) finalBlock {
	t.Helper()
	f, err := os.Open("testdata/block_88527859.json.gz")
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	require.NoError(t, err)
	var doc struct {
		Block    string             `json:"block"`
		Receipts []*TransactionInfo `json:"receipts"`
	}
	require.NoError(t, json.NewDecoder(z).Decode(&doc))
	raw, err := hex.DecodeString(strings.TrimPrefix(doc.Block, "0x"))
	require.NoError(t, err)
	rawHeader, _, err := codectron.SplitBlock(raw)
	require.NoError(t, err)
	header, err := codectron.HeaderFromRaw(rawHeader)
	require.NoError(t, err)
	return finalBlock{raw: raw, header: header, receipts: doc.Receipts}
}

// fakeFinalClient answers every height with the same block and receipts.
type fakeFinalClient struct {
	height      int64
	heightErr   error
	newest      []byte
	newestErr   error
	block       []byte
	blockErr    error
	receipts    []*TransactionInfo
	receiptsErr error
}

func (f fakeFinalClient) GetFinalHeight(context.Context) (int64, error) { return f.height, f.heightErr }

func (f fakeFinalClient) GetNewestFinalBlock(context.Context) ([]byte, error) {
	return f.newest, f.newestErr
}

func (f fakeFinalClient) GetFinalBlock(context.Context, int64) ([]byte, error) {
	return f.block, f.blockErr
}

func (f fakeFinalClient) GetFinalReceipts(context.Context, int64) ([]*TransactionInfo, error) {
	return f.receipts, f.receiptsErr
}

// tokensFetcher returns a tokens-mode fetcher that takes no readings.
func tokensFetcher(final finalBlockClient) *Fetcher {
	f := NewFetcher(&fakeTronClient{})
	f.tokensMode, f.final, f.reader = true, final, &tokenReader{interval: finalBlockNumber * 2}
	return f
}

func TestFetchFinalBlock(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	shuffled := slices.Clone(block.receipts)
	slices.Reverse(shuffled)

	raw, err := tokensFetcher(fakeFinalClient{block: block.raw, receipts: shuffled}).FetchBlock(context.Background(), finalBlockNumber)
	require.NoError(t, err)
	bundle, ok := raw.(*TokensBundle)
	require.True(t, ok)
	assert.Equal(t, block.header, bundle.Header)
	assert.Len(t, bundle.Transactions, 171)
	assert.Equal(t, block.receipts, bundle.Receipts, "receipts must be in the order of the transactions")
}

// A block carries its readings when they were read at that block, which only its parent tells from another block at the
// same height.
func TestFetchFinalBlock_Readings(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	for name, tc := range map[string]struct {
		parent common.Hash
		want   []TokenReading
		missed int64
	}{
		"the block's parent": {block.header.ParentID, testReadings(), 0},
		"another parent":     {common.HexToHash("0x01"), nil, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := tokensFetcher(fakeFinalClient{block: block.raw, receipts: block.receipts})
			reader, counts := testReader(t, &answerCaller{answers: []any{answerAt(finalBlockNumber, tc.parent)}})
			reader.interval, f.reader = 1, reader
			bundle, err := f.fetchFinalBlock(context.Background(), finalBlockNumber)
			require.NoError(t, err)
			assert.Equal(t, tc.want, bundle.Readings)
			assert.Equal(t, tc.missed, counts()["missed"])
		})
	}
}

// A block whose download fails after its reading is fetched again with the same reading, or with none when it was missed,
// since the node may be past the block by then. The next block is read in between. A miss is counted once.
func TestFetchFinalBlock_KeepsTheReading(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	for name, tc := range map[string]struct {
		answer []byte
		want   []TokenReading
		missed int64
	}{
		"a reading":                  {answerAt(finalBlockNumber, block.header.ParentID), testReadings(), 0},
		"a node past the height":     {answerAt(finalBlockNumber+1, block.header.ID), nil, 2},
		"a reading at another block": {answerAt(finalBlockNumber, common.HexToHash("0x01")), nil, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := &answerCaller{answers: []any{tc.answer, answerAt(finalBlockNumber+1, block.header.ID)}}
			reader, counts := testReader(t, client)
			reader.interval = 1
			f := tokensFetcher(fakeFinalClient{blockErr: errors.New("refused")})
			f.reader = reader
			_, err := f.fetchFinalBlock(t.Context(), finalBlockNumber)
			require.Error(t, err)
			_, err = reader.readAt(t.Context(), finalBlockNumber+1)
			require.NoError(t, err)

			f.final = fakeFinalClient{block: block.raw, receipts: block.receipts}
			bundle, err := f.fetchFinalBlock(t.Context(), finalBlockNumber)
			require.NoError(t, err)
			assert.Equal(t, tc.want, bundle.Readings)
			assert.Equal(t, tc.missed, counts()["missed"])
			assert.Equal(t, 2, client.calls)
			assert.NotContains(t, reader.outcomes, int64(finalBlockNumber), "a fetched block's reading must not be kept")
		})
	}
}

func TestFetchFinalBlock_Rejects(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	// The last byte of the block is in its header's witness signature, and the first transaction starts at byte 2.
	truncated := block.raw[:len(block.raw)-1]
	changed := slices.Clone(block.raw)
	changed[100]++

	for name, tc := range map[string]struct {
		height  int64
		client  fakeFinalClient
		wantErr error
	}{
		"another height":            {finalBlockNumber + 1, fakeFinalClient{block: block.raw, receipts: block.receipts}, errBlockHeight},
		"a changed transaction":     {finalBlockNumber, fakeFinalClient{block: changed, receipts: block.receipts}, errTransactionsRoot},
		"a receipt missing":         {finalBlockNumber, fakeFinalClient{height: finalBlockNumber, block: block.raw, receipts: block.receipts[1:]}, errMissingReceipt},
		"a null receipt":            {finalBlockNumber, fakeFinalClient{height: finalBlockNumber, block: block.raw, receipts: append([]*TransactionInfo{nil}, block.receipts[1:]...)}, errMissingReceipt},
		"a block that is cut short": {finalBlockNumber, fakeFinalClient{block: truncated, receipts: block.receipts}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := tokensFetcher(tc.client).FetchBlock(context.Background(), tc.height)
			require.Error(t, err)
			require.NotErrorIs(t, err, chains.ErrNodeUnavailable)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
		})
	}
}

// Only what waiting clears is marked as an unavailable node, for the block and for the receipts.
func TestFetchFinalBlock_Unavailable(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"HTTP 429":                {&httpStatusError{status: http.StatusTooManyRequests}, true},
		"HTTP 503":                {&httpStatusError{status: http.StatusServiceUnavailable}, true},
		"HTTP 400":                {&httpStatusError{status: http.StatusBadRequest}, false},
		"HTTP 500":                {&httpStatusError{status: http.StatusInternalServerError}, false},
		"a refused connection":    {&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, true},
		"gRPC unavailable":        {status.Error(codes.Unavailable, ""), true},
		"gRPC deadline exceeded":  {status.Error(codes.DeadlineExceeded, ""), true},
		"gRPC resource exhausted": {status.Error(codes.ResourceExhausted, ""), true},
		"gRPC unauthenticated":    {status.Error(codes.Unauthenticated, ""), false},
		"gRPC unimplemented":      {status.Error(codes.Unimplemented, ""), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wrapped := fmt.Errorf("call: %w", tc.err)
			_, err := tokensFetcher(fakeFinalClient{blockErr: wrapped}).FetchBlock(context.Background(), finalBlockNumber)
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.want, errors.Is(err, chains.ErrNodeUnavailable), "reading the block")

			_, err = tokensFetcher(fakeFinalClient{block: block.raw, receiptsErr: wrapped}).FetchBlock(context.Background(), finalBlockNumber)
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.want, errors.Is(err, chains.ErrNodeUnavailable), "reading the receipts")
		})
	}
}

// A block or receipts an endpoint lacks are waited on only while the endpoint's newest final block is below them.
func TestFetchFinalBlock_Behind(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	for name, tc := range map[string]struct {
		height  int64
		client  fakeFinalClient
		wantErr error
		want    bool
	}{
		"a block above the gRPC endpoint's newest":   {finalBlockNumber + 1, fakeFinalClient{newest: block.raw, blockErr: errUnknownFinalBlock}, errUnknownFinalBlock, true},
		"a block the gRPC endpoint has reached":      {finalBlockNumber, fakeFinalClient{newest: block.raw, blockErr: errUnknownFinalBlock}, errUnknownFinalBlock, false},
		"a gRPC endpoint without a newest block":     {finalBlockNumber + 1, fakeFinalClient{blockErr: errUnknownFinalBlock}, errUnknownFinalBlock, false},
		"receipts above the wallet API's newest":     {finalBlockNumber, fakeFinalClient{height: finalBlockNumber - 1, block: block.raw}, errMissingReceipt, true},
		"receipts of a block the wallet API reached": {finalBlockNumber, fakeFinalClient{height: finalBlockNumber, block: block.raw}, errMissingReceipt, false},
		"an unavailable gRPC endpoint's newest":      {finalBlockNumber + 1, fakeFinalClient{newestErr: status.Error(codes.Unavailable, ""), blockErr: errUnknownFinalBlock}, errUnknownFinalBlock, true},
		"an unavailable wallet API's newest":         {finalBlockNumber, fakeFinalClient{heightErr: &httpStatusError{status: http.StatusServiceUnavailable}, block: block.raw}, errMissingReceipt, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := tokensFetcher(tc.client).FetchBlock(context.Background(), tc.height)
			require.ErrorIs(t, err, tc.wantErr)
			for _, probeErr := range []error{tc.client.newestErr, tc.client.heightErr} {
				if probeErr != nil {
					require.ErrorIs(t, err, probeErr, "the height read's error is kept")
				}
			}
			assert.Equal(t, tc.want, errors.Is(err, chains.ErrNodeUnavailable))
		})
	}
}

// newGRPCFake serves unary gRPC calls without TLS and returns the endpoint's URL.
func newGRPCFake(t *testing.T, answer func(ctx context.Context, method string, request []byte) ([]byte, error)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // a listener of the test process
	require.NoError(t, err)
	server := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}), grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		var request []byte
		if err := stream.RecvMsg(&request); err != nil {
			return err
		}
		method, _ := grpc.MethodFromServerStream(stream)
		response, err := answer(stream.Context(), method, request)
		if err != nil {
			return err
		}
		return stream.SendMsg(response)
	}))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return "http://" + listener.Addr().String()
}

// newFinalBlockNode serves the wallet API of a mainnet node that has the block with ID blockID at finalBlockNumber, to
// requests with the wallet API's key of tokensModeConfig.
func newFinalBlockNode(t *testing.T, blockID string, receipts []*TransactionInfo) *httptest.Server {
	t.Helper()
	return newWalletFake(t, func(path string, header http.Header, body []byte) (int, []byte) {
		switch {
		case !slices.Equal(header.Values("X-Token"), []string{"http-key"}):
			return http.StatusUnauthorized, nil
		case path == endpointGetBlockByNum && string(body) == `{"num":0}`:
			return http.StatusOK, []byte(blockJSON(genesisBlockIDs["Mainnet"], 0, 0, ""))
		case path == endpointGetBlockByNum && string(body) == fmt.Sprintf(`{"num":%d}`, finalBlockNumber):
			return http.StatusOK, []byte(blockJSON(blockID, finalBlockNumber, 0, ""))
		case path == endpointSolidityGetBlock && string(body) == `{"detail":false}`:
			return http.StatusOK, []byte(blockJSON(blockID, finalBlockNumber, 0, ""))
		case path == endpointSolidityGetTxInfoByBlockNum && string(body) == fmt.Sprintf(`{"num":%d}`, finalBlockNumber):
			b, err := json.Marshal(receipts)
			if err != nil {
				return http.StatusInternalServerError, nil
			}
			return http.StatusOK, b
		}
		return http.StatusNotFound, nil
	})
}

func tokensModeConfig(nodeURL, grpcURL string) *config.Config {
	return &config.Config{
		Chain: config.ChainConfig{Name: "Tron", Network: "Mainnet", Adapter: "tron", Mode: config.ChainModeTokens, StateCaptureInterval: finalBlockNumber * 2},
		Tron:  config.TronConfig{NodeURL: nodeURL, GRPCURL: grpcURL, APIKey: "http-key", GRPCAPIKey: "grpc-key", APIKeyType: "X-Token"},
	}
}

// A connected tokens-mode fetcher reads the final height, the block and its receipts from a node, the block over gRPC.
// Each endpoint gets its own key only.
func TestFetcher_TokensMode_Node(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	node := newFinalBlockNode(t, hex.EncodeToString(block.header.ID[:]), block.receipts)
	endpoint := newGRPCFake(t, func(ctx context.Context, method string, request []byte) ([]byte, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		if key := md.Get("x-token"); !slices.Equal(key, []string{"grpc-key"}) {
			return nil, status.Errorf(codes.Unauthenticated, "keys %v", key)
		}
		switch {
		case method == grpcGetNowBlock && len(request) == 0:
			return block.raw, nil
		case method == grpcGetBlockByNum && hex.EncodeToString(request) == "08f3a79b2a": // field 1 is 88527859
			return block.raw, nil
		case method == grpcGetBlockByNum:
			return nil, nil
		}
		return nil, status.Error(codes.Unimplemented, method)
	})
	f, err := NewFetcherFromConfig(tokensModeConfig(node.URL, endpoint))
	require.NoError(t, err)
	require.NoError(t, f.Connect(context.Background()))
	t.Cleanup(func() { _ = f.Close() })

	height, err := f.FetchFinalizedBlockNumber(context.Background())
	require.NoError(t, err)
	assert.Equal(t, int64(finalBlockNumber), height)
	raw, err := f.FetchBlock(context.Background(), finalBlockNumber)
	require.NoError(t, err)
	bundle, ok := raw.(*TokensBundle)
	require.True(t, ok)
	assert.Equal(t, block.header, bundle.Header)
	assert.Len(t, bundle.Receipts, 171)

	_, err = f.FetchBlock(context.Background(), finalBlockNumber+1)
	assert.ErrorIs(t, err, errUnknownFinalBlock)
}

// The client's own errors keep the cause that tells an outage from a refusal.
func TestNodeUnavailable_ClientErrors(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // a listener of the test process
	require.NoError(t, err)
	closed := "http://" + listener.Addr().String()
	require.NoError(t, listener.Close())

	client := NewClient(closed, "", "", "", 0)
	_, err = client.GetFinalReceipts(context.Background(), finalBlockNumber)
	assert.True(t, nodeUnavailable(err), "HTTP: %v", err)

	require.NoError(t, client.dialGRPC(closed, ""))
	t.Cleanup(func() { _ = client.Close() })
	_, err = client.GetFinalBlock(context.Background(), finalBlockNumber)
	assert.True(t, nodeUnavailable(err), "gRPC: %v", err)
}

// A gRPC call the endpoint never answers fails after the client's timeout, as an outage.
func TestClient_GRPCTimeout(t *testing.T) {
	t.Parallel()
	endpoint := newGRPCFake(t, func(ctx context.Context, _ string, _ []byte) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	client := NewClient("", "", "", "", 50*time.Millisecond)
	require.NoError(t, client.dialGRPC(endpoint, ""))
	t.Cleanup(func() { _ = client.Close() })
	_, err := client.GetFinalBlock(t.Context(), finalBlockNumber)
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	assert.True(t, nodeUnavailable(err))
	assert.Equal(t, "timeout", rpcErrorType(err))
	assert.Equal(t, "grpc_error", rpcErrorType(status.Error(codes.PermissionDenied, "")))
}

func TestFetcher_TokensMode_ConnectRejects(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	serve := func(answer []byte, err error) func(t *testing.T) string {
		return func(t *testing.T) string {
			t.Helper()
			return newGRPCFake(t, func(context.Context, string, []byte) ([]byte, error) { return answer, err })
		}
	}
	for name, tc := range map[string]struct {
		blockID  string
		endpoint func(t *testing.T) string
		wantErr  error
	}{
		"no endpoint":                     {"", func(*testing.T) string { return "" }, errGRPCURL},
		"an endpoint without a scheme":    {"", func(*testing.T) string { return "grpc.example.test:443" }, errGRPCURL},
		"an endpoint with another scheme": {"", func(*testing.T) string { return "grpc://grpc.example.test:443" }, errGRPCURL},
		"an endpoint of another network":  {strings.Repeat("ab", 32), serve(block.raw, nil), errNetworkMismatch},
		"an endpoint that refuses":        {"", serve(nil, status.Error(codes.PermissionDenied, "")), nil},
		"an endpoint without blocks":      {"", serve(nil, nil), nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, err := NewFetcherFromConfig(tokensModeConfig(newFinalBlockNode(t, tc.blockID, nil).URL, tc.endpoint(t)))
			require.NoError(t, err)
			err = f.Connect(context.Background())
			require.Error(t, err)
			assert.Nil(t, f.client, "a failed Connect must not retain the client, so a retry runs the check again")
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
		})
	}
}

// Connect refuses a solidity endpoint whose newest final block is not the node's block at that height.
func TestFetcher_TokensMode_ConnectRejectsSolidity(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	node := newFinalBlockNode(t, hex.EncodeToString(block.header.ID[:]), nil)
	solidity := newWalletFake(t, func(path string, _ http.Header, body []byte) (int, []byte) {
		if path == endpointSolidityGetBlock && string(body) == `{"detail":false}` {
			return http.StatusOK, []byte(blockJSON(strings.Repeat("ab", 32), finalBlockNumber, 0, ""))
		}
		return http.StatusNotFound, nil
	})
	endpoint := newGRPCFake(t, func(context.Context, string, []byte) ([]byte, error) { return block.raw, nil })
	cfg := tokensModeConfig(node.URL, endpoint)
	cfg.Tron.SolidityURL = solidity.URL

	f, err := NewFetcherFromConfig(cfg)
	require.NoError(t, err)
	require.ErrorIs(t, f.Connect(context.Background()), errNetworkMismatch)
	assert.Nil(t, f.client)
}
