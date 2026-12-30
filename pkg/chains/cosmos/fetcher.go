package cosmos

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// blockSource is the native Cosmos block reader (Client in production).
type blockSource interface {
	Connect(ctx context.Context) error
	FetchBlock(ctx context.Context, height int64) (*Block, error)
}

// Fetcher implements chains.Fetcher for cosmos-evm chains: each height is
// fetched from the EVM JSON-RPC and the native Cosmos APIs concurrently and
// returned as one *Bundle. The chain tip comes from the EVM side.
type Fetcher struct {
	evm    chains.Fetcher
	cosmos blockSource
}

// Compile-time guarantee that Fetcher implements chains.Fetcher.
var _ chains.Fetcher = (*Fetcher)(nil)

// NewFetcher composes an EVM fetcher and a Cosmos block source.
func NewFetcher(evmFetcher chains.Fetcher, cosmos blockSource) *Fetcher {
	return &Fetcher{evm: evmFetcher, cosmos: cosmos}
}

// NewFetcherFromConfig builds the EVM fetcher from the injected EVM chain
// family (geth section) and the Cosmos client from the cosmos section.
func NewFetcherFromConfig(cfg *config.Config, evmFactories chains.ChainFactories) (*Fetcher, error) {
	evmFetcher, err := evmFactories.Fetcher(evmConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("cosmos fetcher: EVM fetcher: %w", err)
	}
	timeout := time.Duration(cfg.Cosmos.RequestTimeoutSeconds) * time.Second
	return NewFetcher(evmFetcher, NewClient(cfg.Cosmos.RPCURL, cfg.Cosmos.LCDURL, cfg.Cosmos.ChainID, timeout)), nil
}

// Connect implements chains.Fetcher: it connects the EVM side, then checks
// that the Cosmos endpoints serve one chain.
func (f *Fetcher) Connect(ctx context.Context) error {
	if err := f.evm.Connect(ctx); err != nil {
		return err
	}
	return f.cosmos.Connect(ctx)
}

// FetchBlock implements chains.Fetcher. EVM errors (including not-found,
// which drives the processor's retry policy) are returned unwrapped.
func (f *Fetcher) FetchBlock(ctx context.Context, height int64) (any, error) {
	var (
		wg              sync.WaitGroup
		evmRaw          any
		cosmosBlock     *Block
		evmErr, cosmErr error
	)
	wg.Add(2) //nolint:mnd // two concurrent fetches
	go func() {
		defer wg.Done()
		evmRaw, evmErr = f.evm.FetchBlock(ctx, height)
	}()
	go func() {
		defer wg.Done()
		cosmosBlock, cosmErr = f.cosmos.FetchBlock(ctx, height)
	}()
	wg.Wait()
	if evmErr != nil {
		return nil, evmErr
	}
	if cosmErr != nil {
		return nil, cosmErr
	}
	return &Bundle{EVM: evmRaw, Cosmos: cosmosBlock}, nil
}

// FetchHighestBlockNumber implements chains.Fetcher.
func (f *Fetcher) FetchHighestBlockNumber(ctx context.Context) (int64, error) {
	return f.evm.FetchHighestBlockNumber(ctx)
}

// FetchBlockHeaderByHash implements chains.Fetcher. The EVM block hash is
// the CometBFT header hash, so the EVM side serves the reorg walk-back.
func (f *Fetcher) FetchBlockHeaderByHash(ctx context.Context, hash string) (chains.BlockHeader, error) {
	return f.evm.FetchBlockHeaderByHash(ctx, hash)
}

// FetchFinalizedBlockNumber implements chains.Fetcher.
func (f *Fetcher) FetchFinalizedBlockNumber(ctx context.Context) (int64, error) {
	return f.evm.FetchFinalizedBlockNumber(ctx)
}

// Close implements chains.Fetcher.
func (f *Fetcher) Close() error {
	return f.evm.Close()
}
