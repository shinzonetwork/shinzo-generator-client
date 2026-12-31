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
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"
	codectron "github.com/shinzonetwork/shinzo-evidence-codec/tron"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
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
			got, _, _, err := runtime.Create(readCode(tokenCalls([]trackedToken{{contract: tokenA, wallets: []common.Address{wallet}}, {contract: tokenB}})), &runtime.Config{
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

// usdtCode returns the code of a token that answers like Tether's contract: totalSupply with supply, owner with owner,
// balanceOf with the account's address plus 7, so that each account has its own balance, and getBlackListStatus with 1
// for frozen and 0 for any other account. Any other call reverts.
func usdtCode(supply int, owner, frozen common.Address) []byte {
	p := program.New()
	p.Op(vm.PUSH2).Append([]byte{0, 0}).Op(vm.JUMP) // to the dispatch below, whose position is set at the end
	answer := func(push func()) uint64 {
		_, at := p.Jumpdest()
		push()
		p.Push(0).Op(vm.MSTORE).Return(0, common.HashLength)
		return at
	}
	supplyAt := answer(func() { p.Push(supply) })
	ownerAt := answer(func() { p.Push(owner) })
	balanceAt := answer(func() { p.Push(4).Op(vm.CALLDATALOAD).Push(7).Op(vm.ADD) })
	frozenAt := answer(func() { p.Push(4).Op(vm.CALLDATALOAD).Push(frozen).Op(vm.EQ) })
	_, dispatch := p.Jumpdest()
	p.Push(0).Op(vm.CALLDATALOAD).Push(224).Op(vm.SHR)
	for _, route := range []struct {
		selector []byte
		at       uint64
	}{{totalSupplySelector, supplyAt}, {ownerSelector, ownerAt}, {balanceOfSelector, balanceAt}, {getBlackListStatusSelector, frozenAt}} {
		p.Op(vm.DUP1).Push(route.selector).Op(vm.EQ).Push(route.at).Op(vm.JUMPI)
	}
	p.Push(0).Op(vm.DUP1, vm.REVERT)
	code := p.Bytes()
	code[1], code[2] = byte(dispatch>>8), byte(dispatch)
	return code
}

// evmCaller runs a read's code in an EVM whose state holds a token's code, at block number with parent hash parent.
type evmCaller struct {
	token  common.Address
	code   []byte
	number uint64
	parent common.Hash
}

func (c evmCaller) CallFinalState(_ context.Context, code []byte) ([]byte, error) {
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		return nil, err
	}
	db.SetCode(c.token, c.code, 0)
	answer, _, _, err := runtime.Create(code, &runtime.Config{
		State:       db,
		BlockNumber: new(big.Int).SetUint64(c.number),
		GetHashFn: func(n uint64) common.Hash {
			if n == c.number-1 {
				return c.parent
			}
			return common.Hash{}
		},
	})
	return answer, err
}

// A read asks the token for its supply, its owner, and each account's balance and frozen flag, lists the accounts in
// address order whatever the order asked, and names the node's final block at the number it ran at.
func TestFetcher_ReadBalances(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	owner := common.HexToAddress("0fa695d6b065707cb4e0ef73b751c93347682bf2")
	frozen, other := common.HexToAddress("0x0b"), common.HexToAddress("0x0a")
	r, _ := testReader(t, evmCaller{token: common.HexToAddress(usdt), code: usdtCode(1000, owner, frozen), number: block.header.Number, parent: block.header.ParentID})
	f := &Fetcher{client: &fakeTronClient{}, network: defaultNetwork, reader: r, final: fakeFinalClient{newest: block.raw}}

	got, err := f.ReadBalances(t.Context(), usdt, []string{hex.EncodeToString(frozen.Bytes()), hex.EncodeToString(other.Bytes())}, nil)
	require.NoError(t, err)
	assert.Equal(t, statement.Balances{
		Chain:       "tron:728126428",
		Token:       usdt,
		Number:      finalBlockNumber,
		Hash:        block.header.ID.Hex(),
		ParentHash:  block.header.ParentID.Hex(),
		Supply:      "1000",
		Authorities: []statement.Authority{{Role: statement.RoleOwner, Address: "0fa695d6b065707cb4e0ef73b751c93347682bf2"}},
		Accounts: []statement.Account{
			{Address: hex.EncodeToString(other.Bytes()), Balance: "17"},
			{Address: hex.EncodeToString(frozen.Bytes()), Balance: "18", Frozen: true},
		},
	}, got)
}

// A read that ran on another block than the node's newest final block after it, by number or by parent, is made
// again until ctx ends, and then refused.
func TestFetcher_ReadBalances_OtherBlock(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	for name, caller := range map[string]evmCaller{
		"another parent":           {number: block.header.Number, parent: common.HexToHash("0x0102")},
		"a block below the newest": {number: block.header.Number - 1, parent: block.header.ParentID},
		"a block above the newest": {number: block.header.Number + 1, parent: block.header.ParentID},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			caller.token, caller.code = common.HexToAddress(usdt), usdtCode(1000, common.Address{}, common.Address{})
			r, _ := testReader(t, caller)
			f := &Fetcher{client: &fakeTronClient{}, network: defaultNetwork, reader: r, final: fakeFinalClient{newest: block.raw}}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()

			_, err := f.ReadBalances(ctx, usdt, nil, nil)
			require.ErrorIs(t, err, errOtherBlock)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
}

// A read that ran on a block the node had already passed when the call ended, as one does when the next block becomes
// final during the call, is made again, and the read made on the newest final block counts.
func TestFetcher_ReadBalances_ReadAgain(t *testing.T) {
	t.Parallel()
	block := loadFinalBlock(t)
	token, code := common.HexToAddress(usdt), usdtCode(1000, common.Address{}, common.Address{})
	caller := &sequenceCaller{callers: []evmCaller{
		{token: token, code: code, number: block.header.Number - 1, parent: common.HexToHash("0x0102")},
		{token: token, code: code, number: block.header.Number, parent: block.header.ParentID},
	}}
	r, _ := testReader(t, caller)
	f := &Fetcher{client: &fakeTronClient{}, network: defaultNetwork, reader: r, final: fakeFinalClient{newest: block.raw}}

	got, err := f.ReadBalances(t.Context(), usdt, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, block.header.Number, got.Number)
	assert.Equal(t, block.header.ID.Hex(), got.Hash)
	assert.Equal(t, 2, caller.calls)
}

// sequenceCaller answers its calls with callers in turn, the last one for every call after them.
type sequenceCaller struct {
	callers []evmCaller
	calls   int
}

func (c *sequenceCaller) CallFinalState(ctx context.Context, code []byte) ([]byte, error) {
	caller := c.callers[min(c.calls, len(c.callers)-1)]
	c.calls++
	return caller.CallFinalState(ctx, code)
}

// A read of a token the config does not list, of an account written otherwise than statements write it, or naming
// owners, is refused without asking the node.
func TestFetcher_ReadBalances_Rejects(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		token, account string
		owners         []string
		want           error
	}{
		"an unlisted token":        {token: testWallet, account: testWallet, want: chains.ErrUnlistedToken},
		"an account with 0x":       {token: usdt, account: "0x" + testWallet, want: chains.ErrInvalidAccount},
		"an account in upper case": {token: usdt, account: strings.ToUpper(testWallet), want: chains.ErrInvalidAccount},
		"a short account":          {token: usdt, account: testWallet[2:], want: chains.ErrInvalidAccount},
		"owners":                   {token: usdt, account: testWallet, owners: []string{testWallet}, want: chains.ErrOwnersUnsupported},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			caller := &answerCaller{}
			r, _ := testReader(t, caller)
			f := &Fetcher{client: &fakeTronClient{}, network: defaultNetwork, reader: r}

			_, err := f.ReadBalances(t.Context(), tc.token, []string{tc.account}, tc.owners)
			require.ErrorIs(t, err, tc.want)
			assert.Zero(t, caller.calls)
		})
	}
}

// An answer the token's calls cannot have given is refused.
func TestTokenReader_ReadBalances_Rejects(t *testing.T) {
	t.Parallel()
	parent := common.HexToHash("0x0102")
	owner := new(big.Int).SetBytes(common.FromHex("0fa695d6b065707cb4e0ef73b751c93347682bf2"))
	for name, answer := range map[string][]byte{
		"an account's values missing":  wordsOf(big.NewInt(77), parent.Big(), big.NewInt(1000), owner),
		"an owner wider than 20 bytes": wordsOf(big.NewInt(77), parent.Big(), big.NewInt(1000), new(big.Int).Lsh(big.NewInt(1), 160), big.NewInt(8), big.NewInt(0)),
		"a frozen flag of 2":           wordsOf(big.NewInt(77), parent.Big(), big.NewInt(1000), owner, big.NewInt(8), big.NewInt(2)),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := testReader(t, &answerCaller{answers: []any{answer}})
			_, err := r.readBalances(t.Context(), r.tokens[0], []common.Address{common.HexToAddress("0x0a")})
			require.ErrorIs(t, err, errCallFailed)
		})
	}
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
				assert.NotErrorIs(t, err, chains.ErrCPUTimeout)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// A call the node stops at its CPU time limit fails with ErrCPUTimeout, so that the caller can split the read.
func TestClient_CallFinalState_CPUTimeout(t *testing.T) {
	t.Parallel()
	message := "class org.tron.core.vm.program.Program$OutOfTimeException : CPU timeout for 'SWAP1' operation executing"
	server := newWalletFake(t, func(string, http.Header, []byte) (int, []byte) {
		return http.StatusOK, []byte(`{"result":{"code":"OTHER_ERROR","message":"` + hex.EncodeToString([]byte(message)) + `"}}`)
	})
	_, err := NewClient(server.URL, "", "", "", 0).CallFinalState(t.Context(), []byte{0x60, 0x01})
	require.ErrorIs(t, err, chains.ErrCPUTimeout)
	require.ErrorIs(t, err, errCallFailed)
}
