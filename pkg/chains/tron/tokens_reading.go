package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"
	codectron "github.com/shinzonetwork/shinzo-evidence-codec/tron"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
)

// readingAttempts is how many times the read at a capture height is tried.
const readingAttempts = 3

// errOtherBlock is returned for a read that ran on another block than the one
// asked for.
var errOtherBlock = errors.New("node read the tokens at another block")

// errCallFailed is returned when the simulated call returns anything but the
// values it was made for, as it does when a token refuses a call.
var errCallFailed = errors.New("simulated call failed")

// trackedToken is a listed token and the wallets whose balances are read with
// its supply.
type trackedToken struct {
	asset    string // 40 lower-case hex digits
	contract common.Address
	wallets  []common.Address // ascending
}

// TokenReading is a listed token's supply and wallet balances at a block.
type TokenReading struct {
	Asset   string // the token's address as 40 lower-case hex digits
	Reading codectron.Reading
}

// constantCaller runs code on the node's newest final state without storing
// anything, and returns what the code returns.
type constantCaller interface {
	CallFinalState(ctx context.Context, code []byte) ([]byte, error)
}

// tokenReader reads the listed tokens' supplies every interval blocks. A node
// answers contract reads for its newest final block only, so a block's supplies
// can be read just while it is that block. One simulated call returns every
// value with the number and the parent of the block it started on. When the next
// block becomes final during the call, the values can be that block's: the node
// looks up its newest final state for each one. Generators that read at another
// moment then sign other values, and the reading does not count.
type tokenReader struct {
	client     constantCaller
	tokens     []trackedToken // in byte order of their addresses
	code       []byte         // readCode of tokens
	interval   int64
	retryDelay time.Duration // the wait before the second attempt; each later one waits that much longer
	// readings counts the read attempts by result, and missed each token left without a capture.
	readings metric.Int64Counter
	missed   metric.Int64Counter

	// outcomes are the readings at recent capture heights, without tokens when one was missed. A height whose
	// fetch or convert fails is fetched again, and the read cannot be repeated then. An outcome is kept until a
	// height window or more above it is read: only a height not yet stored is fetched again, and none is that far
	// below the newest one fetched.
	mu       sync.Mutex
	outcomes map[int64]blockReading
	window   int64
}

func newTokenReader(chain config.ChainConfig, window int64) (*tokenReader, error) {
	r := &tokenReader{interval: chain.StateCaptureInterval, retryDelay: time.Second, outcomes: make(map[int64]blockReading), window: window}
	for _, t := range chain.Tokens {
		asset, err := config.ContractAddress(t.Address)
		if err != nil {
			return nil, err
		}
		token := trackedToken{asset: asset, contract: common.HexToAddress(asset)}
		for _, w := range t.Wallets {
			wallet, err := config.ContractAddress(w)
			if err != nil {
				return nil, fmt.Errorf("token %s wallet: %w", asset, err)
			}
			token.wallets = append(token.wallets, common.HexToAddress(wallet))
		}
		slices.SortFunc(token.wallets, common.Address.Cmp)
		r.tokens = append(r.tokens, token)
	}
	slices.SortFunc(r.tokens, func(a, b trackedToken) int { return strings.Compare(a.asset, b.asset) })
	r.code = readCode(tokenCalls(r.tokens))

	meter := otel.Meter("github.com/shinzonetwork/shinzo-generator-client/pkg/chains/tron")
	var err error
	r.readings, err = meter.Int64Counter("shinzo.generator.supply.readings",
		metric.WithDescription("Reads of the listed tokens' supplies at capture heights, by result: read, rpc_error, call_failed or other_block. A read cut short by a stopping generator is not counted."),
		metric.WithUnit("{attempt}"),
	)
	if err != nil {
		otel.Handle(err)
	}
	r.missed, err = meter.Int64Counter("shinzo.generator.supply.missed",
		metric.WithDescription("Tokens left without a supply capture at a capture height after every attempt failed."),
		metric.WithUnit("{capture}"),
	)
	if err != nil {
		otel.Handle(err)
	}
	return r, nil
}

// blockReading is what one read returns: the block it ran on, the block's
// parent, and the tokens' values there.
type blockReading struct {
	number uint64
	parent common.Hash
	tokens []TokenReading
}

// readAt reads the tokens at height, which must be the node's newest final
// block. The reading has no tokens when height is not a capture height or no
// attempt succeeded. While its outcome is kept, every call for height returns
// the same reading. readAt fails only when ctx ends, so a stopping generator does not
// return a block missing captures it could have made.
func (r *tokenReader) readAt(ctx context.Context, height int64) (blockReading, error) {
	if height%r.interval != 0 {
		return blockReading{}, nil
	}
	r.mu.Lock()
	outcome, done := r.outcomes[height]
	r.mu.Unlock()
	if done {
		return outcome, nil
	}
	var err error
	for attempt := range readingAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return blockReading{}, ctx.Err()
			case <-time.After(time.Duration(attempt) * r.retryDelay):
			}
		}
		var reading blockReading
		reading, err = r.read(ctx)
		if ctx.Err() != nil {
			return blockReading{}, ctx.Err()
		}
		if err == nil && reading.number != uint64(height) { //nolint:gosec // a height is never negative
			err = fmt.Errorf("%w: %d", errOtherBlock, reading.number)
		}
		r.readings.Add(ctx, 1, metric.WithAttributes(attribute.String("result", readingResult(err))))
		if err == nil {
			r.keep(height, reading)
			return reading, nil
		}
		// Once the node is past height, no later read can be at it.
		if reading.number > uint64(height) { //nolint:gosec // a height is never negative
			break
		}
	}
	r.keep(height, blockReading{})
	r.miss(ctx, height, err)
	return blockReading{}, nil
}

// keep makes reading the outcome at height, and drops the outcomes window or
// more heights below it.
func (r *tokenReader) keep(height int64, reading blockReading) {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.outcomes, func(h int64, _ blockReading) bool { return h <= height-r.window })
	r.outcomes[height] = reading
}

// miss records that the block at height has no captures.
func (r *tokenReader) miss(ctx context.Context, height int64, err error) {
	r.missed.Add(ctx, int64(len(r.tokens)))
	logger.Sugar.Warnf("Block %d: no supply captures: %v", height, err)
}

// readingResult names the result of a read attempt for the result attribute of
// shinzo.generator.supply.readings.
func readingResult(err error) string {
	switch {
	case err == nil:
		return "read"
	case errors.Is(err, errOtherBlock):
		return "other_block"
	case errors.Is(err, errCallFailed):
		return "call_failed"
	default:
		return "rpc_error"
	}
}

// read reads every token in one call.
func (r *tokenReader) read(ctx context.Context) (blockReading, error) {
	answer, err := r.client.CallFinalState(ctx, r.code)
	if err != nil {
		return blockReading{}, err
	}
	if want := (headWords + len(tokenCalls(r.tokens))) * common.HashLength; len(answer) != want {
		return blockReading{}, fmt.Errorf("%w: it returned %d bytes, want %d", errCallFailed, len(answer), want)
	}
	var words []*big.Int
	for word := range slices.Chunk(answer, common.HashLength) {
		words = append(words, new(big.Int).SetBytes(word))
	}
	reading := blockReading{number: words[0].Uint64(), parent: common.BigToHash(words[1])}
	values := words[headWords:]
	for _, t := range r.tokens {
		token := codectron.Reading{Supply: values[0], Wallets: make([]codectron.WalletBalance, len(t.wallets))}
		for i, wallet := range t.wallets {
			token.Wallets[i] = codectron.WalletBalance{Address: wallet, Balance: values[1+i]}
		}
		values = values[1+len(t.wallets):]
		reading.tokens = append(reading.tokens, TokenReading{Asset: t.asset, Reading: token})
	}
	return reading, nil
}

// readBalances reads token's supply and owner, and the balance and frozen flag of
// each of accounts, which must be in ascending order, in one call on top of the
// node's newest final block. As tokenReader says, the values are that block's
// only when it is still the newest final block once the call ends; ReadBalances
// checks it. The statement has every field set but Chain and Hash.
func (r *tokenReader) readBalances(ctx context.Context, token trackedToken, accounts []common.Address) (statement.Balances, error) {
	calls := balanceCalls(token.contract, accounts)
	answer, err := r.client.CallFinalState(ctx, readCode(calls))
	if err != nil {
		return statement.Balances{}, err
	}
	if want := (headWords + len(calls)) * common.HashLength; len(answer) != want {
		return statement.Balances{}, fmt.Errorf("%w: it returned %d bytes, want %d", errCallFailed, len(answer), want)
	}
	words := slices.Collect(slices.Chunk(answer, common.HashLength))
	values := words[headWords:]
	if owner := new(big.Int).SetBytes(values[1]); owner.BitLen() > 8*common.AddressLength {
		return statement.Balances{}, fmt.Errorf("%w: owner %#x is not an address", errCallFailed, owner)
	}
	b := statement.Balances{
		Token:       token.asset,
		Number:      new(big.Int).SetBytes(words[0]).Uint64(),
		ParentHash:  common.BytesToHash(words[1]).Hex(),
		Supply:      new(big.Int).SetBytes(values[0]).String(),
		Authorities: []statement.Authority{{Role: statement.RoleOwner, Address: hex.EncodeToString(values[1][12:])}},
	}
	for i, account := range accounts {
		balance, flag := new(big.Int).SetBytes(values[2+2*i]), new(big.Int).SetBytes(values[3+2*i])
		if flag.BitLen() > 1 {
			return statement.Balances{}, fmt.Errorf("%w: frozen flag of %s is %s", errCallFailed, account.Hex(), flag)
		}
		b.Accounts = append(b.Accounts, statement.Account{
			Address: hex.EncodeToString(account.Bytes()),
			Balance: balance.String(),
			Frozen:  flag.Sign() == 1,
		})
	}
	return b, nil
}

// ReadBalances implements chains.BalanceReader in tokens mode. Statements write a
// Tron address as 40 lower-case hex digits, and token and accounts must be
// written the same way. The token must answer Tether's owner() and
// getBlackListStatus(address), as USDT does; the read of one that does not
// fails. A read counts when the node's newest final block after the call is the
// block the call ran on, with the same parent, and the statement's hash is that
// block's ID. Otherwise a block became final during the call, and the read is
// made again until one counts or ctx ends. A Tron address holds its tokens
// itself, so a read naming owners is refused.
func (f *Fetcher) ReadBalances(ctx context.Context, token string, accounts, owners []string) (statement.Balances, error) {
	if f.client == nil {
		return statement.Balances{}, fmt.Errorf("fetcher not connected: call Connect(ctx) before ReadBalances")
	}
	if len(owners) > 0 {
		return statement.Balances{}, chains.ErrOwnersUnsupported
	}
	i := slices.IndexFunc(f.reader.tokens, func(t trackedToken) bool { return t.asset == token })
	if i < 0 {
		return statement.Balances{}, fmt.Errorf("%w: %s", chains.ErrUnlistedToken, token)
	}
	chain, err := chainID(f.network)
	if err != nil {
		return statement.Balances{}, err
	}
	addresses := make([]common.Address, len(accounts))
	for j, account := range accounts {
		// An account asked in another form would come back written differently from the request.
		if canonical, err := config.ContractAddress(account); err != nil || canonical != account {
			return statement.Balances{}, fmt.Errorf("%w: %q", chains.ErrInvalidAccount, account)
		}
		addresses[j] = common.HexToAddress(account)
	}
	slices.SortFunc(addresses, common.Address.Cmp)
	for {
		b, err := f.reader.readBalances(ctx, f.reader.tokens[i], addresses)
		if err != nil {
			return statement.Balances{}, err
		}
		header, err := newestFinalHeader(ctx, f.final)
		if err != nil {
			return statement.Balances{}, err
		}
		if header.Number == b.Number && header.ParentID.Hex() == b.ParentHash {
			b.Chain, b.Hash = chain, header.ID.Hex()
			return b, nil
		}
		select {
		case <-ctx.Done():
			return statement.Balances{}, fmt.Errorf("%w: %w: the read ran on block %d with parent %s, the node's newest final block is %d with parent %s",
				ctx.Err(), errOtherBlock, b.Number, b.ParentHash, header.Number, header.ParentID.Hex())
		case <-time.After(f.reader.retryDelay):
		}
	}
}

// Function selectors of the calls a read makes: TRC-20's totalSupply and balanceOf, and owner and getBlackListStatus,
// which Tether's contract answers.
var (
	totalSupplySelector        = []byte{0x18, 0x16, 0x0d, 0xdd} //nolint:gochecknoglobals // a constant
	balanceOfSelector          = []byte{0x70, 0xa0, 0x82, 0x31} //nolint:gochecknoglobals // a constant
	ownerSelector              = []byte{0x8d, 0xa5, 0xcb, 0x5b} //nolint:gochecknoglobals // a constant
	getBlackListStatusSelector = []byte{0x59, 0xbf, 0x1a, 0xbe} //nolint:gochecknoglobals // a constant
)

// headWords is how many words a read's answer starts with before the values:
// the number of the block and the hash of its parent.
const headWords = 2

// tokenCall is a call that returns one 32-byte word.
type tokenCall struct {
	contract common.Address
	data     []byte
}

// tokenCalls returns the calls of one read, in the order of its values: each
// token's supply, then its wallets' balances.
func tokenCalls(tokens []trackedToken) []tokenCall {
	var calls []tokenCall
	for _, t := range tokens {
		calls = append(calls, tokenCall{t.contract, totalSupplySelector})
		for _, wallet := range t.wallets {
			data := slices.Concat(balanceOfSelector, common.LeftPadBytes(wallet.Bytes(), common.HashLength))
			calls = append(calls, tokenCall{t.contract, data})
		}
	}
	return calls
}

// balanceCalls returns the calls of a read of token's balances, in the order of
// its values: the supply, the owner, then each account's balance and frozen flag.
func balanceCalls(token common.Address, accounts []common.Address) []tokenCall {
	calls := []tokenCall{{token, totalSupplySelector}, {token, ownerSelector}}
	for _, account := range accounts {
		argument := common.LeftPadBytes(account.Bytes(), common.HashLength)
		calls = append(calls,
			tokenCall{token, slices.Concat(balanceOfSelector, argument)},
			tokenCall{token, slices.Concat(getBlackListStatusSelector, argument)})
	}
	return calls
}

// readCode returns EVM code that makes calls and returns the number of the block
// it runs on, the parent's hash and each call's word. It returns nothing when a
// call fails or returns anything but one word.
func readCode(calls []tokenCall) []byte {
	const word = common.HashLength
	size := (headWords + len(calls)) * word
	callData := size // in memory past the answer

	p := program.New()
	p.Push(1) // the stack keeps 1 while every call has returned one word
	for i, call := range calls {
		p.Mstore(call.data, uint32(callData)) //nolint:gosec // a few kilobytes at most
		p.StaticCall(nil, call.contract, callData, len(call.data), (headWords+i)*word, word)
		p.Op(vm.RETURNDATASIZE).Push(word).Op(vm.EQ, vm.AND, vm.AND)
	}
	p.Op(vm.NUMBER).Push(0).Op(vm.MSTORE)
	p.Push(1).Op(vm.NUMBER, vm.SUB, vm.BLOCKHASH).Push(word).Op(vm.MSTORE)
	p.Push(size).Op(vm.MUL).Push(0).Op(vm.RETURN)
	return p.Bytes()
}
