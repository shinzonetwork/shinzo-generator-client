package solana

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
)

// ---------------------------------------------------------------------------
// NewFetcherFromConfig.
// ---------------------------------------------------------------------------

func TestNewFetcherFromConfig(t *testing.T) {
	t.Parallel()

	rewardsOff := false
	cfg := &config.Config{
		Solana: config.SolanaConfig{
			NodeURL:                        "https://api.mainnet-beta.solana.com",
			ArchiveRPCURL:                  "https://archive.example.com",
			APIKey:                         "secret",
			APIKeyType:                     "X-Api-Key",
			Commitment:                     "finalized",
			MaxSupportedTransactionVersion: 1,
			Rewards:                        &rewardsOff,
			DialTimeoutSeconds:             7,
			SkipVerifyDelayMs:              350,
		},
	}
	f, err := NewFetcherFromConfig(cfg)
	require.NoError(t, err)
	assert.Equal(t, "https://api.mainnet-beta.solana.com", f.nodeURL)
	assert.Equal(t, "https://archive.example.com", f.archiveURL)
	assert.Equal(t, "secret", f.apiKey)
	assert.Equal(t, "X-Api-Key", f.apiKeyType)
	assert.Equal(t, "finalized", f.commitment)
	assert.Equal(t, uint64(1), f.maxTxVersion)
	assert.False(t, f.rewards, "explicitly disabled rewards must stick")
	assert.Equal(t, 7*time.Second, f.dialTimeout)
	// The near-tip verification budget: attempts come from the package
	// constant, the pacing from solana.skip_verify_delay_ms; tests may
	// shrink or zero the fields per case.
	assert.Equal(t, skipVerifyAttempts, f.skipAttempts)
	assert.Equal(t, 350*time.Millisecond, f.skipVerifyDelay)
	assert.Nil(t, f.client, "must not be connected before Connect")

	// Nil Rewards pointer means enabled.
	f, err = NewFetcherFromConfig(&config.Config{
		Solana: config.SolanaConfig{NodeURL: "https://r", Commitment: "confirmed"},
	})
	require.NoError(t, err)
	assert.True(t, f.rewards)
	assert.Equal(t, "confirmed", f.commitment)
	// The pacing is read verbatim from the config: configs built in Go can
	// carry a zero (refetches then run back-to-back), while configs loaded
	// from YAML or env are normalized to the default by applySolanaDefaults.
	assert.Equal(t, time.Duration(0), f.skipVerifyDelay)
	// The configured network is the genesis-check identity; unset defaults
	// to Mainnet like the converter's prefix fallback.
	assert.Equal(t, defaultNetwork, f.network)

	f, err = NewFetcherFromConfig(&config.Config{
		Chain:  config.ChainConfig{Network: "Devnet"},
		Solana: config.SolanaConfig{NodeURL: "https://r", Commitment: "confirmed"},
	})
	require.NoError(t, err)
	assert.Equal(t, "Devnet", f.network)

	// Tokens mode reads no rewards, whatever solana.rewards says.
	f, err = NewFetcherFromConfig(&config.Config{
		Chain:  config.ChainConfig{Mode: config.ChainModeTokens},
		Solana: config.SolanaConfig{NodeURL: "https://r", Commitment: "finalized"},
	})
	require.NoError(t, err)
	assert.True(t, f.tokensMode)
	assert.False(t, f.rewards)

	cfgNil := (*config.Config)(nil)
	_, err = NewFetcherFromConfig(cfgNil)
	require.Error(t, err)
}

// TestDialTimeoutSeconds pins the duration-to-seconds conversion Connect
// feeds into ClientOptions: a configured budget must reach the HTTP
// transport instead of silently falling back to the client-side default.
func TestDialTimeoutSeconds(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 9, dialTimeoutSeconds(9*time.Second))
	assert.Equal(t, 0, dialTimeoutSeconds(0), "zero re-activates the client-side default")
	assert.Equal(t, -4, dialTimeoutSeconds(-4*time.Second), "negative re-activates the client-side default")
}

// ---------------------------------------------------------------------------
// Connect: the genesis-hash chain-identity guard.
// ---------------------------------------------------------------------------

// TestFetcher_Connect_ChecksGenesisHash pins the startup identity guard: the
// endpoint's getGenesisHash answer must match the per-network table for the
// configured chain.network, mirroring the EVM adapter's chain-id check and
// the Tron adapter's genesis-blockID check. A config pointed at another
// cluster's RPC must fail at startup, before the indexer opens its store.
func TestFetcher_Connect_ChecksGenesisHash(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		network       string
		genesisBody   string // empty means the route falls through to method-not-found
		wantNoRequest bool
		wantMismatch  bool
		wantErr       string
	}{
		{
			name:        "ServesConfiguredNetwork",
			network:     "Mainnet",
			genesisBody: jsonRPCResult(t, genesisHashes["Mainnet"]),
		},
		{
			name:         "ServesAnotherNetwork",
			network:      "Mainnet",
			genesisBody:  jsonRPCResult(t, genesisHashes["Devnet"]),
			wantMismatch: true,
			wantErr:      "endpoint reports genesis hash",
		},
		{
			name:        "RPCErrorIsConnectionFailure",
			network:     "Mainnet",
			genesisBody: jsonRPCErrorEnvelope(-32000, "server busy"),
			wantErr:     "read genesis hash",
		},
		{
			name:        "WhitespaceGatewayHashFailsClosed",
			network:     "Devnet",
			genesisBody: jsonRPCResult(t, "  "+genesisHashes["Devnet"]+"  "),
			wantErr:     "invalid hash",
		},
		{
			name:          "UnsupportedNetworkFailsClosed",
			network:       "Localnet",
			wantNoRequest: true,
			wantErr:       "Devnet, Mainnet, Testnet",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := newFakeRPCServer(t, func(method string) (int, http.Header, string) {
				if method == "getGenesisHash" && tc.genesisBody != "" {
					return 0, nil, tc.genesisBody
				}
				return 0, nil, ""
			})

			f, err := NewFetcherFromConfig(&config.Config{
				Chain:  config.ChainConfig{Name: "Solana", Network: tc.network},
				Solana: config.SolanaConfig{NodeURL: srv.URL, Commitment: "confirmed"},
			})
			require.NoError(t, err)

			err = f.Connect(context.Background())
			_, total := srv.requestHeaders(t, "getGenesisHash")
			switch {
			case tc.wantNoRequest:
				require.Error(t, err)
				assert.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, f.client, "a failed Connect must not retain the client, so a retry re-runs the check")
				assert.Equal(t, 0, total, "an unsupported network must fail closed before any request")
			case tc.wantMismatch:
				require.Error(t, err)
				assert.ErrorContains(t, err, tc.wantErr)
				assert.ErrorIs(t, err, errNetworkMismatch)
				assert.ErrorContains(t, err, genesisHashes["Devnet"])
				assert.ErrorContains(t, err, `"Mainnet"`)
				assert.False(t, errors.IsErrNotFound(err), "the mismatch must not enter the not-found retry loop")
				assert.Nil(t, f.client, "a failed Connect must not retain the client, so a retry re-runs the check")
			case tc.wantErr != "":
				require.Error(t, err)
				assert.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, f.client, "a failed Connect must not retain the client, so a retry re-runs the check")
			default:
				require.NoError(t, err)
				assert.NotNil(t, f.client)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Not-connected guards.
// ---------------------------------------------------------------------------

func TestFetcher_NotConnected(t *testing.T) {
	t.Parallel()

	f := NewFetcherFromConfigForTest()

	_, err := f.FetchBlock(context.Background(), 1)
	require.Error(t, err)
	assert.ErrorContains(t, err, "fetcher not connected")

	_, err = f.FetchHighestBlockNumber(context.Background())
	require.Error(t, err)
	assert.ErrorContains(t, err, "fetcher not connected")

	_, err = f.FetchFinalizedBlockNumber(context.Background())
	require.Error(t, err)
	assert.ErrorContains(t, err, "fetcher not connected")

	_, err = f.FetchBlockHeaderByHash(context.Background(), "abc")
	require.Error(t, err)
	assert.ErrorContains(t, err, "fetcher not connected")

	_, err = f.ReadBalances(context.Background(), "abc", nil, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "fetcher not connected")

	assert.NoError(t, f.Close())
}

// ---------------------------------------------------------------------------
// FetchBlock classification.
// ---------------------------------------------------------------------------

func TestFetcher_FetchBlock_Success(t *testing.T) {
	t.Parallel()

	want := fakeBlock(42)
	client := &fakeSlotClient{
		tip:     100,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) { return want, nil },
	}
	f := testFetcher(client)

	raw, err := f.FetchBlock(context.Background(), 42)
	require.NoError(t, err)
	assert.Same(t, want, raw.(*Block))

	assert.Equal(t, 1, client.blockCallCount())
	assert.Equal(t, 0, client.archiveCallCount())
	assert.Equal(t, 0, client.tipCallCount(), "successful fetches never query the tip")

	// Every success remembers its header for the walk-back.
	got, err := f.FetchBlockHeaderByHash(context.Background(), want.Blockhash)
	require.NoError(t, err)
	assert.Equal(t, int64(42), got.Number)
	assert.Equal(t, want.Blockhash, got.Hash)
	assert.Equal(t, want.PreviousBlockhash, got.ParentHash)
}

func TestFetcher_FetchBlock_SkippedBelowTip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
	}{
		{name: "SlotSkippedCode", err: fmt.Errorf("slot skipped: %w", errSlotSkipped)},
		{name: "BlockNotAvailableCode", err: fmt.Errorf("not available: %w", errBlockNotAvailable)},
		{name: "NullResult", err: errNotConfirmed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := &fakeSlotClient{
				tip: 1000,
				blockFn: func(_ context.Context, _ uint64) (*Block, error) {
					return nil, tc.err
				},
			}
			f := testFetcher(client)
			// Slot 999 vs tip 1000 sits inside the verification window, so
			// the skip verdict must survive the refetch budget; zero the
			// pacing delay so the exhausted loop stays fast.
			f.skipVerifyDelay = 0

			_, err := f.FetchBlock(context.Background(), 999)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrHeightSkipped, "strictly below tip means permanently skipped: %v", err)
			assert.False(t, errors.IsErrNotFound(err),
				"skipped heights must not enter the not-found retry loop")

			assert.Equal(t, 1+skipVerifyAttempts, client.blockCallCount(),
				"the original miss plus one refetch per verification attempt")
			assert.Equal(t, 1, client.tipCallCount(), "classification reads the tip once; a moving boundary would re-race")
		})
	}
}

func TestFetcher_FetchBlock_MissingAtOrAboveTip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		slot uint64
	}{
		{name: "AtTip", err: errNotConfirmed, slot: 1000},
		{name: "AboveTip", err: errNotConfirmed, slot: 1001},
		{name: "NotAvailableAboveTip", err: errBlockNotAvailable, slot: 1001},
		{name: "SkippedCodeAboveTip", err: errSlotSkipped, slot: 1002},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := &fakeSlotClient{
				tip: 1000,
				blockFn: func(_ context.Context, _ uint64) (*Block, error) {
					return nil, tc.err
				},
			}
			f := testFetcher(client)

			_, err := f.FetchBlock(context.Background(), int64(tc.slot))
			require.Error(t, err)
			assert.True(t, errors.IsErrNotFound(err),
				"at/above-tip misses are transient and must drive the processor's not-found wait: %v", err)
			assert.NotErrorIs(t, err, ErrHeightSkipped)
			assert.Equal(t, 1, client.blockCallCount(),
				"transient misses never enter the verification loop")
		})
	}
}

func TestFetcher_FetchBlock_TipQueryFails(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{
		tipErr:  fmt.Errorf("tip connection refused"),
		blockFn: func(_ context.Context, _ uint64) (*Block, error) { return nil, errSlotSkipped },
	}
	f := testFetcher(client)

	_, err := f.FetchBlock(context.Background(), 999)
	require.Error(t, err)
	assert.True(t, errors.IsErrNotFound(err),
		"unclassifiable misses stay transient and get retried, never declared skipped: %v", err)
	assert.NotErrorIs(t, err, ErrHeightSkipped)
}

// TestFetcher_FetchBlock_NearTipMissRecoversOnRefetch pins the race fix:
// the original getBlock ran before the block was visible at the configured
// commitment, and the tip read afterwards already sat past the slot. The
// first verification refetch is immediate and recovers the block, so the
// slot is fetched normally instead of being declared permanently skipped.
func TestFetcher_FetchBlock_NearTipMissRecoversOnRefetch(t *testing.T) {
	t.Parallel()

	want := &Block{Slot: 999, Blockhash: "hash-999", PreviousBlockhash: "hash-998"}
	calls := 0
	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			calls++
			if calls == 1 {
				return nil, errNotConfirmed
			}
			return want, nil
		},
	}
	f := testFetcher(client)

	raw, err := f.FetchBlock(context.Background(), 999)
	require.NoError(t, err)
	assert.Same(t, want, raw.(*Block))

	assert.Equal(t, 2, client.blockCallCount(),
		"the original miss plus the immediate verification refetch")
	assert.Equal(t, 1, client.tipCallCount())

	got, err := f.FetchBlockHeaderByHash(context.Background(), want.Blockhash)
	require.NoError(t, err)
	assert.Equal(t, int64(999), got.Number, "the recovered block feeds the walk-back cache too")
	assert.Equal(t, want.Blockhash, got.Hash)
	assert.Equal(t, want.PreviousBlockhash, got.ParentHash)
}

// TestFetcher_FetchBlock_NearTipMissRecoversAfterSkew covers the
// load-balanced-provider case: lagging backends keep answering misses for
// the first refetches and a caught-up one finally serves the block.
func TestFetcher_FetchBlock_NearTipMissRecoversAfterSkew(t *testing.T) {
	t.Parallel()

	want := &Block{Slot: 999, Blockhash: "hash-999"}
	calls := 0
	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			calls++
			if calls < 3 {
				return nil, fmt.Errorf("lagging backend: %w", errNotConfirmed)
			}
			return want, nil
		},
	}
	f := testFetcher(client)
	f.skipVerifyDelay = 0

	raw, err := f.FetchBlock(context.Background(), 999)
	require.NoError(t, err)
	assert.Same(t, want, raw.(*Block))
	assert.Equal(t, 3, client.blockCallCount(), "refetches 2 and 3 are paced by the (zeroed) delay")
}

// TestFetcher_FetchBlock_NearTipMissVerifiedSkipped pins the verdict
// contract: a near-tip miss that survives the full verification budget is
// permanently skipped, with the attempt count in the message so operators
// can see why the slot is trusted as skipped.
func TestFetcher_FetchBlock_NearTipMissVerifiedSkipped(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			return nil, errNotConfirmed
		},
	}
	f := testFetcher(client)
	f.skipVerifyDelay = 0

	_, err := f.FetchBlock(context.Background(), 999)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrHeightSkipped,
		"a miss that survives every verification refetch is permanently skipped")
	assert.Contains(t, err.Error(), "below confirmed tip 1000 after 3 verification fetches")

	assert.Equal(t, 1+skipVerifyAttempts, client.blockCallCount())
	assert.Equal(t, 1, client.tipCallCount())
}

// TestFetcher_FetchBlock_DeepPastMissSkipsWithoutVerification pins the
// backfill cost bypass: a miss far below the tip cannot be not-yet-visible,
// so it skips on the original evidence without spending refetches.
func TestFetcher_FetchBlock_DeepPastMissSkipsWithoutVerification(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			return nil, fmt.Errorf("skipped: %w", errSlotSkipped)
		},
	}
	f := testFetcher(client)

	_, err := f.FetchBlock(context.Background(), 900)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrHeightSkipped)
	assert.Contains(t, err.Error(), "after 0 verification fetches",
		"the verdict reports that no refetch was needed")
	assert.Equal(t, 1, client.blockCallCount(),
		"deep backfill keeps the single-RPC skip cost")
}

// TestFetcher_FetchBlock_VerificationTransportErrorStaysTransient pins the
// conservative rule: any refetch outcome that is not a missing-slot signal
// keeps the slot in the processor's not-found wait, never a permanent skip.
func TestFetcher_FetchBlock_VerificationTransportErrorStaysTransient(t *testing.T) {
	t.Parallel()

	calls := 0
	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			calls++
			if calls == 1 {
				return nil, errNotConfirmed
			}
			return nil, fmt.Errorf("connection refused")
		},
	}
	f := testFetcher(client)

	_, err := f.FetchBlock(context.Background(), 999)
	require.Error(t, err)
	assert.True(t, errors.IsErrNotFound(err),
		"ambiguous verification evidence must keep the slot in the not-found wait: %v", err)
	assert.NotErrorIs(t, err, ErrHeightSkipped,
		"a transport failure during verification is never a permanent verdict")
	assert.Equal(t, 2, client.blockCallCount())
}

// TestFetcher_FetchBlock_VerificationCtxCancelStaysTransient pins the
// context rule: a cancelled or expired verification wait surfaces as a
// transient error carrying the context cause, never a skip verdict.
func TestFetcher_FetchBlock_VerificationCtxCancelStaysTransient(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			return nil, errNotConfirmed
		},
	}
	f := testFetcher(client)
	f.skipVerifyDelay = 50 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()

	_, err := f.FetchBlock(ctx, 999)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NotErrorIs(t, err, ErrHeightSkipped,
		"a cancelled verification wait must never harden into a skip")
}

// TestFetcher_FetchBlock_CleanedUp_ArchiveNearTipRecovers pins that the
// pruned path verifies through the archive getter that produced the miss,
// so a near-tip pruned-slot race recovers the block too.
func TestFetcher_FetchBlock_CleanedUp_ArchiveNearTipRecovers(t *testing.T) {
	t.Parallel()

	want := &Block{Slot: 999, Blockhash: "hash-999"}
	calls := 0
	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			return nil, fmt.Errorf("cleaned: %w", errBlockCleanedUp)
		},
		archiveFn: func(_ context.Context, _ uint64) (*Block, error) {
			calls++
			if calls == 1 {
				return nil, fmt.Errorf("archive lag: %w", errNotConfirmed)
			}
			return want, nil
		},
	}
	f := testFetcher(client)

	raw, err := f.FetchBlock(context.Background(), 999)
	require.NoError(t, err)
	assert.Same(t, want, raw.(*Block))
	assert.Equal(t, 1, client.blockCallCount())
	assert.Equal(t, 2, client.archiveCallCount(),
		"the pruned path verifies through the archive getter that produced the miss")
}

func TestFetcher_FetchBlock_NegativeHeight(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{}
	f := testFetcher(client)

	_, err := f.FetchBlock(context.Background(), -1)
	require.Error(t, err)
	assert.ErrorContains(t, err, "non-negative")

	assert.Zero(t, client.blockCallCount(), "no RPC may be issued for an invalid height")
}

// ---------------------------------------------------------------------------
// FetchBlock: pruned below the node's ledger floor.
// ---------------------------------------------------------------------------

func TestFetcher_FetchBlock_CleanedUp_WithArchive(t *testing.T) {
	t.Parallel()

	want := &Block{Slot: 42}
	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			return nil, fmt.Errorf("cleaned: %w", errBlockCleanedUp)
		},
		archiveFn: func(_ context.Context, _ uint64) (*Block, error) { return want, nil },
	}
	f := testFetcher(client)

	raw, err := f.FetchBlock(context.Background(), 42)
	require.NoError(t, err)
	assert.Same(t, want, raw.(*Block))

	assert.Equal(t, 1, client.blockCallCount())
	assert.Equal(t, 1, client.archiveCallCount())
}

func TestFetcher_FetchBlock_CleanedUp_ArchiveSkipClassified(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			return nil, fmt.Errorf("cleaned: %w", errBlockCleanedUp)
		},
		archiveFn: func(_ context.Context, _ uint64) (*Block, error) {
			return nil, fmt.Errorf("archive: %w", errSlotSkipped)
		},
	}
	f := testFetcher(client)
	// Slot 999 vs tip 1000 sits inside the verification window, so the
	// archive miss is verified before the skip verdict; zero the pacing
	// delay so the exhausted loop stays fast.
	f.skipVerifyDelay = 0

	// Below tip on the archive path too: permanently skipped, but only
	// after the archive verification budget is exhausted.
	_, err := f.FetchBlock(context.Background(), 999)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrHeightSkipped)

	assert.Equal(t, 1, client.blockCallCount(), "the main endpoint answered cleaned-up and is never re-fetched")
	assert.Equal(t, 1+skipVerifyAttempts, client.archiveCallCount(),
		"the archive getter that produced the miss performs the verification refetches")
	assert.Equal(t, 1, client.tipCallCount())
}

func TestFetcher_FetchBlock_CleanedUp_NoArchive(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			return nil, fmt.Errorf("cleaned: %w", errBlockCleanedUp)
		},
	}
	f := testFetcher(client)

	_, err := f.FetchBlock(context.Background(), 42)
	require.Error(t, err)
	assert.ErrorContains(t, err, "SOLANA_ARCHIVE_RPC_URL",
		"pruned blocks are live data: the hard error directs the operator to configure the archive endpoint")
	assert.False(t, errors.IsErrNotFound(err),
		"must not retry forever on a pruned slot")
	assert.NotErrorIs(t, err, ErrHeightSkipped,
		"pruned-but-existing blocks must not be declared skipped: that would silently drop them")
}

func TestFetcher_FetchBlock_CleanedUp_ArchiveOtherError(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{
		tip: 1000,
		blockFn: func(_ context.Context, _ uint64) (*Block, error) {
			return nil, fmt.Errorf("cleaned: %w", errBlockCleanedUp)
		},
		archiveFn: func(_ context.Context, _ uint64) (*Block, error) {
			return nil, fmt.Errorf("archive connection refused")
		},
	}
	f := testFetcher(client)

	_, err := f.FetchBlock(context.Background(), 42)
	require.Error(t, err)
	assert.ErrorContains(t, err, "connection refused")
}

// ---------------------------------------------------------------------------
// FetchHighestBlockNumber / FetchFinalizedBlockNumber.
// ---------------------------------------------------------------------------

func TestFetcher_FetchHighestBlockNumber(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{tip: 424242}
	f := testFetcher(client)

	height, err := f.FetchHighestBlockNumber(context.Background())
	require.NoError(t, err)
	assert.Equal(t, int64(424242), height)
}

func TestFetcher_FetchHighestBlockNumber_Error(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{tipErr: fmt.Errorf("getSlot failed: connection refused")}
	f := testFetcher(client)

	_, err := f.FetchHighestBlockNumber(context.Background())
	require.Error(t, err)
	assert.ErrorContains(t, err, "highest slot")
}

func TestFetcher_FetchFinalizedBlockNumber(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{finalized: 424000}
	f := testFetcher(client)

	height, err := f.FetchFinalizedBlockNumber(context.Background())
	require.NoError(t, err)
	assert.Equal(t, int64(424000), height)
	assert.Equal(t, 1, client.finalizedCallCount(), "exactly one finalized getSlot per tip query")
}

func TestFetcher_FetchFinalizedBlockNumber_Error(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{finalErr: fmt.Errorf("finalized getSlot failed")}
	f := testFetcher(client)

	_, err := f.FetchFinalizedBlockNumber(context.Background())
	require.Error(t, err)
	assert.ErrorContains(t, err, "finalized slot")
}

// ---------------------------------------------------------------------------
// FetchBlockHeaderByHash: the walk-back cache.
// ---------------------------------------------------------------------------

func TestFetcher_HeaderByHash_FromCache(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{tip: 1000}
	client.blockFn = func(_ context.Context, slot uint64) (*Block, error) {
		return fakeBlockWithTxs(slot, fakeTransaction("hdr")), nil
	}
	f := testFetcher(client)

	_, err := f.FetchBlock(context.Background(), 500)
	require.NoError(t, err)

	header, err := f.FetchBlockHeaderByHash(context.Background(), testHeader(500).Hash)
	require.NoError(t, err)
	requireSlotHeader(t, header, testHeader(500))
}

func TestFetcher_HeaderByHash_UnknownHashNotFound(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{}
	f := testFetcher(client)

	_, err := f.FetchBlockHeaderByHash(context.Background(), testHeader(1).Hash)
	require.Error(t, err)
	assert.True(t, errors.IsErrNotFound(err),
		"an unknown blockhash must classify like other not-found fetch outcomes: %v", err)
}

func TestFetcher_HeaderByHash_CacheBound(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{}
	client.blockFn = func(_ context.Context, slot uint64) (*Block, error) {
		return fakeBlock(slot), nil
	}
	f := testFetcher(client)

	// Fetch 2 more slots than the bound: the cache is dropped wholesale at
	// capacity, so only the last two slots (fetched after the reset) remain.
	first := uint64(2)
	last := uint64(maxHeaderCacheEntries + 3)
	for slot := first; slot <= last; slot++ {
		_, err := f.FetchBlock(context.Background(), int64(slot))
		require.NoError(t, err)
	}

	_, err := f.FetchBlockHeaderByHash(context.Background(), testHeader(first).Hash)
	require.True(t, errors.IsErrNotFound(err), "the pre-reset entries must be gone")
	_, err = f.FetchBlockHeaderByHash(context.Background(), testHeader(last-5).Hash)
	require.True(t, errors.IsErrNotFound(err))

	for slot := last - 1; slot <= last; slot++ {
		header, err := f.FetchBlockHeaderByHash(context.Background(), testHeader(slot).Hash)
		require.NoError(t, err)
		requireSlotHeader(t, header, testHeader(slot))
	}
}

func TestFetcher_HeaderByHash_NilBlockNotCached(t *testing.T) {
	t.Parallel()

	// A nil block with no error must not poison the cache with an empty
	// hash. The typed nil keeps the fake's return honest without an
	// untyped (nil, nil) that the nilnil linter rejects.
	client := &fakeSlotClient{}
	client.blockFn = func(_ context.Context, _ uint64) (*Block, error) { return (*Block)(nil), nil }
	f := testFetcher(client)

	raw, err := f.FetchBlock(context.Background(), 7)
	require.NoError(t, err)
	assert.Nil(t, raw)

	_, err = f.FetchBlockHeaderByHash(context.Background(), "anything")
	assert.True(t, errors.IsErrNotFound(err))
}

func TestFetcher_FetchBlock_CtxErrorPassthrough(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{}
	client.blockFn = func(_ context.Context, _ uint64) (*Block, error) {
		return nil, context.Canceled
	}
	f := testFetcher(client)

	_, err := f.FetchBlock(context.Background(), 5)
	require.ErrorIs(t, err, context.Canceled)
}

// ---------------------------------------------------------------------------
// Close.
// ---------------------------------------------------------------------------

func TestFetcher_Close(t *testing.T) {
	t.Parallel()

	client := &fakeSlotClient{}
	f := testFetcher(client)
	require.NoError(t, f.Close())

	assert.Equal(t, 1, client.closeCallCount())

	// Never-connected fetcher: Close is a no-op.
	require.NoError(t, NewFetcherFromConfigForTest().Close())
}

// Wrap-error contracts exercised through the public surface.
func TestFetcher_ErrorContracts(t *testing.T) {
	t.Parallel()

	// The sentinel is disjoint from the transient not-found substring so no
	// consumer can accidentally retry on a skipped height.
	assert.False(t, errors.IsErrNotFound(ErrHeightSkipped))

	skipped := fmt.Errorf("slot %d below confirmed tip %d: %w", 5, 6, ErrHeightSkipped)
	assert.ErrorIs(t, skipped, ErrHeightSkipped)
	assert.False(t, errors.IsErrNotFound(skipped))

	transient := fmt.Errorf("slot %d not found: %w", 6, errNotConfirmed)
	assert.True(t, errors.IsErrNotFound(transient))
	assert.NotErrorIs(t, transient, ErrHeightSkipped)
}
