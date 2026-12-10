package tron

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"math/big"
	"net/http"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	codectron "github.com/shinzonetwork/shinzo-evidence-codec/tron"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/shinzonetwork/shinzo-generator-client/config"
)

// tokenCode returns the code of a token whose supply is supply. balanceOf returns the supply plus the wallet's address
// as a number, so each wallet has its own balance.
func tokenCode(supply int) []byte {
	return program.New().Push(supply).Push(4).Op(vm.CALLDATALOAD, vm.ADD).Push(0).Op(vm.MSTORE).Return(0, common.HashLength).Bytes()
}

// The code runs in one simulated creation. It returns the block's number, the parent's hash and each token's values, and
// nothing at all when a token does not answer a call with one word.
func TestReadCode(t *testing.T) {
	t.Parallel()
	tokenA, tokenB, wallet := common.HexToAddress("0xaa"), common.HexToAddress("0xbb"), common.HexToAddress("0x05")
	parent := common.HexToHash("0x0000000001")
	for name, tc := range map[string]struct {
		codeB []byte // nil for an address without a contract
		want  []*big.Int
	}{
		"every token answers":          {tokenCode(2000), []*big.Int{big.NewInt(77), parent.Big(), big.NewInt(1000), big.NewInt(1005), big.NewInt(2000)}},
		"a token without a contract":   {nil, nil},
		"a token that reverts":         {program.New().Push(common.HashLength).Push(0).Op(vm.REVERT).Bytes(), nil},
		"a token that answers 2 words": {program.New().Return(0, 2*common.HashLength).Bytes(), nil},
		"a token that answers nothing": {program.New().Op(vm.STOP).Bytes(), nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
			require.NoError(t, err)
			db.SetCode(tokenA, tokenCode(1000), 0)
			db.SetCode(tokenB, tc.codeB, 0)
			got, _, _, err := runtime.Create(readCode([]trackedToken{{contract: tokenA, wallets: []common.Address{wallet}}, {contract: tokenB}}), &runtime.Config{
				State:       db,
				BlockNumber: big.NewInt(77),
				GetHashFn: func(n uint64) common.Hash {
					if n == 76 {
						return parent
					}
					return common.Hash{}
				},
			})
			require.NoError(t, err)
			assert.Equal(t, wordsOf(tc.want...), got)
		})
	}
}

// wordsOf returns values as 32-byte words.
func wordsOf(values ...*big.Int) []byte {
	var b []byte
	for _, v := range values {
		b = append(b, common.BigToHash(v).Bytes()...)
	}
	return b
}

// answerCaller gives its answers in order.
type answerCaller struct {
	answers []any // []byte or error
	calls   int
}

func (c *answerCaller) CallFinalState(context.Context, []byte) ([]byte, error) {
	answer := c.answers[c.calls]
	c.calls++
	if err, ok := answer.(error); ok {
		return nil, err
	}
	b, _ := answer.([]byte)
	return b, nil
}

// testWallet is the wallet testReader reads for both tokens.
const testWallet = "66426c7ac3d98b29191063833345b6bc540d7278"

// testReader returns a reader of USDT and USD1 with one wallet each, every 10 blocks, which retries at once, and a function
// that reads its counters: attempts by result, and missed captures under "missed".
func testReader(t *testing.T, client constantCaller) (*tokenReader, func() map[string]int64) {
	t.Helper()
	r, err := newTokenReader(config.ChainConfig{
		StateCaptureInterval: 10,
		Tokens:               []config.Token{{Address: usdt, Wallets: []string{testWallet}}, {Address: usd1, Wallets: []string{testWallet}}},
	}, 2)
	require.NoError(t, err)
	r.client, r.retryDelay = client, 0

	metrics := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metrics)).Meter("test")
	r.readings, err = meter.Int64Counter("readings")
	require.NoError(t, err)
	r.missed, err = meter.Int64Counter("missed")
	require.NoError(t, err)
	return r, func() map[string]int64 {
		var rm metricdata.ResourceMetrics
		require.NoError(t, metrics.Collect(t.Context(), &rm))
		counts := map[string]int64{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				sum, ok := m.Data.(metricdata.Sum[int64])
				require.True(t, ok)
				for _, dp := range sum.DataPoints {
					key := m.Name
					if result, ok := dp.Attributes.Value("result"); ok {
						key = result.AsString()
					}
					counts[key] += dp.Value
				}
			}
		}
		return counts
	}
}

// answerAt is a node's answer at block number: USD1's supply 10 and the wallet's balance 4, then USDT's supply 94 and
// the wallet's balance 3.
func answerAt(number int64, parent common.Hash) []byte {
	return wordsOf(big.NewInt(number), parent.Big(), big.NewInt(10), big.NewInt(4), big.NewInt(94), big.NewInt(3))
}

func TestTokenReader_ReadAt(t *testing.T) {
	t.Parallel()
	parent := common.HexToHash("0x01")
	refused := errors.New("refused")
	for name, tc := range map[string]struct {
		height  int64
		answers []any
		wantOK  bool
		counts  map[string]int64
	}{
		"at the height":                  {20, []any{answerAt(20, parent)}, true, map[string]int64{"read": 1}},
		"not a capture height":           {21, nil, false, map[string]int64{}},
		"a node one block behind":        {20, []any{answerAt(19, parent), answerAt(20, parent)}, true, map[string]int64{"other_block": 1, "read": 1}},
		"a node past the height":         {20, []any{answerAt(21, parent)}, false, map[string]int64{"other_block": 1, "missed": 2}},
		"an error, then the height":      {20, []any{refused, answerAt(20, parent)}, true, map[string]int64{"rpc_error": 1, "read": 1}},
		"an error every time":            {20, []any{refused, refused, refused}, false, map[string]int64{"rpc_error": 3, "missed": 2}},
		"an answer that is a word short": {20, []any{answerAt(20, parent)[32:], answerAt(20, parent)}, true, map[string]int64{"call_failed": 1, "read": 1}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := &answerCaller{answers: tc.answers}
			r, counts := testReader(t, client)
			got, err := r.readAt(context.Background(), tc.height)
			require.NoError(t, err)
			var want blockReading
			if tc.wantOK {
				want = blockReading{number: 20, parent: parent, tokens: testReadings()}
			}
			assert.Equal(t, want, got)
			assert.Equal(t, tc.counts, counts())
			assert.Equal(t, len(tc.answers), client.calls)
		})
	}
}

// Tokens and wallets are read in address order, the one a statement and a reading have them in, whatever the config's.
func TestTokenReader_Order(t *testing.T) {
	t.Parallel()
	low, high := common.HexToAddress("0x05"), common.HexToAddress(testWallet)
	r, err := newTokenReader(config.ChainConfig{StateCaptureInterval: 10, Tokens: []config.Token{{Address: usdt, Wallets: []string{high.Hex(), low.Hex()}}, {Address: usd1}}}, 2)
	require.NoError(t, err)
	r.client = &answerCaller{answers: []any{wordsOf(big.NewInt(20), big.NewInt(1), big.NewInt(10), big.NewInt(94), big.NewInt(1), big.NewInt(2))}}
	got, err := r.read(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []TokenReading{
		{Asset: usd1, Reading: codectron.Reading{Supply: big.NewInt(10), Wallets: []codectron.WalletBalance{}}},
		{Asset: usdt, Reading: codectron.Reading{Supply: big.NewInt(94), Wallets: []codectron.WalletBalance{{Address: low, Balance: big.NewInt(1)}, {Address: high, Balance: big.NewInt(2)}}}},
	}, got.tokens)
	assert.Equal(t, []tokenCall{
		{common.HexToAddress(usd1), totalSupplySelector},
		{common.HexToAddress(usdt), totalSupplySelector},
		{common.HexToAddress(usdt), append(slices.Clone(balanceOfSelector), common.LeftPadBytes(low[:], 32)...)},
		{common.HexToAddress(usdt), append(slices.Clone(balanceOfSelector), common.LeftPadBytes(high[:], 32)...)},
	}, tokenCalls(r.tokens))
}

// testReadings are the readings answerAt encodes, in token order.
func testReadings() []TokenReading {
	reading := func(supply, balance int64) codectron.Reading {
		return codectron.Reading{
			Supply:  big.NewInt(supply),
			Wallets: []codectron.WalletBalance{{Address: common.HexToAddress(testWallet), Balance: big.NewInt(balance)}},
		}
	}
	return []TokenReading{{Asset: usd1, Reading: reading(10, 4)}, {Asset: usdt, Reading: reading(94, 3)}}
}

// A read cut short by a stopping generator fails the fetch and is not counted.
func TestTokenReader_ReadAt_Stopping(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r, counts := testReader(t, &answerCaller{answers: []any{context.Canceled}})
	_, err := r.readAt(ctx, 20)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, counts())
}

// A reading is kept until a height window or more above it is read.
func TestTokenReader_Keep(t *testing.T) {
	t.Parallel()
	r := &tokenReader{outcomes: map[int64]blockReading{}, window: 2}
	for _, height := range []int64{10, 11, 12} {
		r.keep(height, blockReading{})
	}
	assert.Equal(t, []int64{11, 12}, slices.Sorted(maps.Keys(r.outcomes)))
}

// The client simulates a contract creation from the zero address, and a call without a result, or one the node marks
// FAILED, fails with the node's message.
func TestClient_CallFinalState(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		response string
		want     []byte
		wantErr  string
	}{
		"a result": {`{"result":{"result":true},"constant_result":["0a0b"],"transaction":{"ret":[{}]}}`, []byte{0x0a, 0x0b}, ""},
		"a revert": {`{"result":{"result":true,"message":"` + hex.EncodeToString([]byte("REVERT opcode executed")) + `"},"constant_result":[""]}`, nil, "REVERT opcode executed"},
		"reverted": {`{"result":{"result":true,"message":"` + hex.EncodeToString([]byte("REVERT opcode executed")) + `"},"constant_result":["0a0b"],"transaction":{"ret":[{"ret":"FAILED"}]}}`, nil, "reports it failed REVERT opcode executed"},
		"no list":  {`{"result":{"code":"CONTRACT_VALIDATE_ERROR"}}`, nil, "returned nothing"},
		"failed":   {`{"result":{"result":false},"constant_result":["0a0b"]}`, nil, "reports it failed"},
		"not hex":  {`{"result":{"result":true},"constant_result":["0x0a"]}`, nil, "invalid byte"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := newWalletFake(t, func(path string, _ http.Header, body []byte) (int, []byte) {
				var request map[string]string
				if path != "/walletsolidity/triggerconstantcontract" || json.Unmarshal(body, &request) != nil ||
					request["owner_address"] != "410000000000000000000000000000000000000000" || request["data"] != "6001" || len(request) != 2 {
					return http.StatusBadRequest, nil
				}
				return http.StatusOK, []byte(tc.response)
			})
			got, err := NewClient(server.URL, "", "", "", 0).CallFinalState(context.Background(), []byte{0x60, 0x01})
			if tc.wantErr != "" {
				require.ErrorIs(t, err, errCallFailed)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
