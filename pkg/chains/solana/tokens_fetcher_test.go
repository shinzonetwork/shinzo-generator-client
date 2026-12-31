package solana

import (
	"context"
	"encoding/base64"
	stderrors "errors"
	"net/http"
	"slices"
	"testing"

	bin "github.com/gagliardetto/binary"
	solana "github.com/gagliardetto/solana-go"
	tokenprogram "github.com/gagliardetto/solana-go/programs/token"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// In tokens mode a slot with no block is skipped only when the first block above it has its parent below it, on the
// endpoint that was read. A slot in a gap of the main endpoint's ledger is read from the archive endpoint. Anything
// else is retried, and errors that waiting on the endpoint clears are marked so.
func TestFetcher_FetchBlock_TokensMode(t *testing.T) {
	t.Parallel()
	const slot = 102
	rateLimited := &httpStatusError{status: http.StatusTooManyRequests}
	missing := func(context.Context, uint64) (*Block, error) { return nil, errSlotSkipped }
	held := func(context.Context, uint64) (*Block, error) { return &Block{}, nil }
	// nextBlock is an endpoint's answer for the first block above the slot.
	type nextBlock struct {
		slot, parent uint64
		err          error
	}
	cases := []struct {
		name              string
		block, archive    func(context.Context, uint64) (*Block, error)
		next, archiveNext *nextBlock // nil when that endpoint's next block must not be read
		wantBlock         bool
		wantSkipped       bool
		wantUnavailable   bool
	}{
		{name: "the next block's parent is below the slot", block: missing, next: &nextBlock{slot: 105, parent: 101}, wantSkipped: true},
		{name: "a gap in the ledger, without an archive", block: missing, next: &nextBlock{slot: 103, parent: slot}},
		{name: "a gap in the ledger, the block on the archive endpoint", block: missing, next: &nextBlock{slot: 103, parent: slot}, archive: held, wantBlock: true},
		{
			name:        "a gap in the ledger over a skipped slot, judged on the archive endpoint",
			block:       missing,
			next:        &nextBlock{slot: 201, parent: 200},
			archive:     missing,
			archiveNext: &nextBlock{slot: 103, parent: 101},
			wantSkipped: true,
		},
		{
			name:        "a gap in both ledgers",
			block:       missing,
			next:        &nextBlock{slot: 201, parent: 200},
			archive:     missing,
			archiveNext: &nextBlock{slot: 103, parent: slot},
		},
		{
			name:            "a gap in the ledger, the archive endpoint rate limited",
			block:           missing,
			next:            &nextBlock{slot: 103, parent: slot},
			archive:         func(context.Context, uint64) (*Block, error) { return nil, rateLimited },
			wantUnavailable: true,
		},
		{name: "no final block above the slot yet", block: missing, next: &nextBlock{err: errNoNextBlock}},
		{name: "the block's statuses not written yet", block: func(context.Context, uint64) (*Block, error) { return nil, errBlockStatusPending }},
		{
			name:            "rate limited reading the block",
			block:           func(context.Context, uint64) (*Block, error) { return nil, rateLimited },
			wantUnavailable: true,
		},
		{name: "rate limited reading the next block", block: missing, next: &nextBlock{err: rateLimited}, wantUnavailable: true},
		{
			name:        "below the ledger floor, judged on the archive endpoint",
			block:       func(context.Context, uint64) (*Block, error) { return nil, errBlockCleanedUp },
			archive:     missing,
			archiveNext: &nextBlock{slot: 105, parent: 101},
			wantSkipped: true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			answer := func(endpoint string, next *nextBlock) nextBlockGetter {
				return func(_ context.Context, s uint64) (uint64, uint64, error) {
					require.NotNil(t, next, "the %s endpoint's next block was read", endpoint)
					require.Equal(t, uint64(slot), s)
					return next.slot, next.parent, next.err
				}
			}
			client := &fakeSlotClient{
				blockFn:       tt.block,
				archiveFn:     tt.archive,
				nextFn:        answer("main", tt.next),
				archiveNextFn: answer("archive", tt.archiveNext),
			}
			f := testFetcher(client)
			f.tokensMode = true

			_, err := f.FetchBlock(context.Background(), slot)
			require.Equal(t, tt.wantBlock, err == nil, err)
			require.Equal(t, tt.wantSkipped, stderrors.Is(err, chains.ErrHeightSkipped), err)
			require.Equal(t, tt.wantUnavailable, stderrors.Is(err, chains.ErrNodeUnavailable), err)
		})
	}
}

// A listed token must be an initialized mint of the token program, or the generator does not start.
func TestFetcher_Connect_ChecksMints(t *testing.T) {
	t.Parallel()
	mint, err := bin.MarshalBin(tokenprogram.Mint{Supply: 5, IsInitialized: true})
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		account *Account // the account at the token's address, nil when there is none
		wantErr error
	}{
		"a mint":                {account: &Account{Owner: solana.TokenProgramID, Data: mint}},
		"a Token-2022 mint":     {account: &Account{Owner: solana.Token2022ProgramID, Data: mint}, wantErr: errNotMint},
		"a wallet":              {account: &Account{Owner: solana.SystemProgramID}, wantErr: errNotMint},
		"a token account":       {account: &Account{Owner: solana.TokenProgramID, Data: append(slices.Clone(mint), make([]byte, 165-len(mint))...)}, wantErr: errNotMint},
		"an uninitialized mint": {account: &Account{Owner: solana.TokenProgramID, Data: make([]byte, len(mint))}, wantErr: errNotMint},
		"a missing account":     {wantErr: errNotMint},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var value any
			if tc.account != nil {
				value = map[string]any{"owner": tc.account.Owner, "data": []string{base64.StdEncoding.EncodeToString(tc.account.Data), "base64"}}
			}
			srv := newFakeRPCServer(t, func(method string) (int, http.Header, string) {
				if method == "getGenesisHash" {
					return 0, nil, jsonRPCResult(t, genesisHashes["Mainnet"])
				}
				return 0, nil, jsonRPCResult(t, map[string]any{"context": map[string]any{"slot": 5}, "value": []any{value}})
			})
			cfg := testConfig()
			cfg.Chain.Mode = config.ChainModeTokens
			cfg.Chain.Tokens = []config.Token{{Address: usdtMint}}
			cfg.Solana.NodeURL = srv.URL
			f, err := NewFetcherFromConfig(cfg)
			require.NoError(t, err)

			require.ErrorIs(t, f.Connect(t.Context()), tc.wantErr)
			require.Equal(t, tc.wantErr == nil, f.client != nil)
		})
	}
}
