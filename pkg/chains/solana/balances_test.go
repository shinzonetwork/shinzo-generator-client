package solana

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	bin "github.com/gagliardetto/binary"
	solana "github.com/gagliardetto/solana-go"
	tokenprogram "github.com/gagliardetto/solana-go/programs/token"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// The token accounts in getMultipleAccounts_finalized_usdt.json, the answer of api.mainnet-beta.solana.com at slot
// 483233442 for the USDT mint and these accounts, in this order, and their owners. heldOwner's only USDT account is
// heldAccount in getTokenAccountsByOwner_finalized_usdt.json, the same endpoint's answer at slot 485000264.
// fixtureServer answers that lookup at slot 483233442, since a node answers the read no earlier than the lookup.
const (
	heldAccount   = "8hnVkd24Gp7s1QYVPBQSayS4uLokKEj1Uq6NFjk6PibK"
	frozenAccount = "8kakg9XGMyuBcbk21r2NZYYzBhAUNLv8R9FMeYeqXRV5"
	closedAccount = "Ck8X63CQXsM8qBGrWk9H1kuBsrELE48biaPJjGce1ZbT"
	heldOwner     = "A3znyaRYUvi7GbQv1pp9CqqiVo7anddU9rPKFH55V28R"
	frozenOwner   = "3G8aCzbJDdBcdynD7PMy6vDj7HERF12XukDC2FVWyWax"
	// usdtAuthority is both the mint authority and the freeze authority of USDT.
	usdtAuthority = "Q6XprfkF8RQQKoQVG33xT88H7wi8Uk1B1CC7YAs69Gi"
)

// fixtureServer answers getTokenAccountsByOwner, getMultipleAccounts and getBlock with the fixtures. The first getBlock
// calls get the answers in notReady instead, one each.
func fixtureServer(t *testing.T, notReady ...string) *fakeRPCServer {
	t.Helper()
	var blockCalls atomic.Int32
	return newFakeRPCServer(t, func(method string) (int, http.Header, string) {
		switch method {
		case "getTokenAccountsByOwner":
			var lookup map[string]any
			require.NoError(t, json.Unmarshal(fixtureResult(t, "getTokenAccountsByOwner_finalized_usdt.json"), &lookup))
			lookup["context"] = map[string]any{"slot": 483233442}
			return 0, nil, jsonRPCResult(t, lookup)
		case "getMultipleAccounts":
			return 0, nil, jsonRPCResult(t, fixtureResult(t, "getMultipleAccounts_finalized_usdt.json"))
		case "getBlock":
			if call := int(blockCalls.Add(1)); call <= len(notReady) {
				return 0, nil, notReady[call-1]
			}
			return 0, nil, jsonRPCResult(t, fixtureResult(t, "getBlock_finalized_none.json"))
		}
		return 0, nil, ""
	})
}

func TestFetcher_ReadBalances(t *testing.T) {
	tests := []struct {
		name string
		// notReady are the node's answers to the first getBlock calls.
		notReady         []string
		accounts, owners []string
		// readOptions are the options the accounts are read with.
		readOptions string
		wantLookup  uint64
	}{
		{
			name:        "the node has the block",
			accounts:    []string{closedAccount, frozenAccount, heldAccount},
			readOptions: `{"commitment":"finalized","encoding":"base64"}`,
		},
		{
			name: "the node has the block when asked again",
			notReady: []string{
				jsonRPCErrorEnvelope(rpcCodeBlockNotAvailable, "Block not available for slot 483233442"),
				jsonRPCErrorEnvelope(rpcCodeSlotSkipped, "Slot 483233442 was skipped, or missing due to ledger jump to recent snapshot"),
				jsonRPCResult(t, nil),
			},
			accounts:    []string{closedAccount, frozenAccount, heldAccount},
			readOptions: `{"commitment":"finalized","encoding":"base64"}`,
		},
		{
			name: "the node has the statuses when asked again",
			notReady: []string{
				jsonRPCErrorEnvelope(rpcCodeBlockStatusNotAvailable, "Block status not yet available for slot 483233442"),
				jsonRPCErrorEnvelope(rpcCodeBlockStatusNotAvailable, "Block status not yet available for slot 483233442"),
			},
			accounts:    []string{closedAccount, frozenAccount, heldAccount},
			readOptions: `{"commitment":"finalized","encoding":"base64"}`,
		},
		{
			name:        "an owner's account found by its lookup",
			accounts:    []string{closedAccount, frozenAccount},
			owners:      []string{heldOwner},
			readOptions: `{"commitment":"finalized","encoding":"base64","minContextSlot":483233442}`,
			wantLookup:  483233442,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := fixtureServer(t, tt.notReady...)
			cfg := testConfig()
			cfg.Chain.Mode = config.ChainModeTokens
			cfg.Chain.Tokens = []config.Token{{Address: usdtMint}}
			f, err := NewFetcherFromConfig(cfg)
			require.NoError(t, err)
			f.client = testClient(t, srv.URL, func(o *ClientOptions) { o.Commitment = "finalized" })

			got, err := f.ReadBalances(t.Context(), usdtMint, tt.accounts, tt.owners)
			require.NoError(t, err)
			require.Equal(t, statement.Balances{
				Chain:      "solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp",
				Token:      usdtMint,
				Number:     483233442,
				Hash:       "5KmzsWBXEiHqRgrHLT7p8EjW5BuUoYzEMdXTwp8fvoim",
				ParentHash: "3GzjCckVcPwYaypv29923HTZ5Z7JKtkWjFkF7RpdhowC",
				Supply:     "3839902487037690",
				Authorities: []statement.Authority{
					{Role: statement.RoleFreezeAuthority, Address: usdtAuthority},
					{Role: statement.RoleMintAuthority, Address: usdtAuthority},
				},
				Owners:       tt.owners,
				LookupNumber: tt.wantLookup,
				Accounts: []statement.Account{
					{Address: heldAccount, Owner: heldOwner, Balance: "1807449788838198"},
					{Address: frozenAccount, Owner: frozenOwner, Balance: "124115246971", Frozen: true},
					{Address: closedAccount, Balance: "0"},
				},
			}, got)
			if tt.owners != nil {
				require.Contains(t, srv.requestBody(t, "getTokenAccountsByOwner"),
					`"params":["`+heldOwner+`",{"mint":"`+usdtMint+`"},`+
						`{"commitment":"finalized","dataSlice":{"length":0,"offset":0},"encoding":"base64"}]`)
			}
			require.Contains(t, srv.requestBody(t, "getMultipleAccounts"),
				`"params":[["`+usdtMint+`","`+heldAccount+`","`+frozenAccount+`","`+closedAccount+`"],`+tt.readOptions+`]`)
			require.Contains(t, srv.requestBody(t, "getBlock"), `"params":[483233442,`)
			require.Contains(t, srv.requestBody(t, "getBlock"), `"transactionDetails":"none"`)
		})
	}
}

// A read naming owners also covers each account their lookups found, and keeps it while one of the owners holds it at
// the read: an account closed, or passed to an owner not asked for, after its lookup is left out. The accounts are read
// no earlier than the latest lookup, and LookupNumber is the earliest. A read of more accounts than one call takes is
// refused before reading. One owner asked for alone has no such limit: the lookup itself returns the accounts' data.
func TestFetcher_ReadBalances_Owners(t *testing.T) {
	_, fixture, err := testClient(t, fixtureServer(t).URL).GetFinalAccounts(t.Context(), make([]solana.PublicKey, 4), 0)
	require.NoError(t, err)
	mint, held, frozen := fixture[0], fixture[1], fixture[2]
	heldEntry := statement.Account{Address: heldAccount, Owner: heldOwner, Balance: "1807449788838198"}
	frozenEntry := statement.Account{Address: frozenAccount, Owner: frozenOwner, Balance: "124115246971", Frozen: true}
	// node is what the node reads at each address; closedAccount is absent, as it no longer exists.
	node := map[string]*Account{heldAccount: held, frozenAccount: frozen}
	// many are 99 token accounts of heldOwner, which fill one call with the mint.
	var many []solana.PublicKey
	var manyEntries []statement.Account
	for i := range 99 {
		key := solana.MustPublicKeyFromBase58(pubkeyOf(byte(i + 1)))
		many, node[key.String()] = append(many, key), held
		manyEntries = append(manyEntries, statement.Account{Address: key.String(), Owner: heldOwner, Balance: heldEntry.Balance})
	}
	slices.SortFunc(manyEntries, func(a, b statement.Account) int { return strings.Compare(a.Address, b.Address) })
	// more are 100 token accounts of heldOwner, one more than fits in one call with the mint.
	more := append(slices.Clone(many), solana.MustPublicKeyFromBase58(pubkeyOf(100)))
	node[pubkeyOf(100)] = held
	moreEntries := append(slices.Clone(manyEntries), statement.Account{Address: pubkeyOf(100), Owner: heldOwner, Balance: heldEntry.Balance})
	slices.SortFunc(moreEntries, func(a, b statement.Account) int { return strings.Compare(a.Address, b.Address) })
	key := solana.MustPublicKeyFromBase58
	type lookup struct {
		slot     uint64
		accounts []solana.PublicKey
	}

	tests := []struct {
		name     string
		accounts []string
		// lookups are each owner's lookup, by owner.
		lookups map[string]lookup
		want    []statement.Account
		// wantLookup is the statement's LookupNumber, and wantSlot the slot the accounts are read at or after.
		wantLookup, wantSlot uint64
		// ownerRead is whether the owner's accounts are read with their data from its lookup.
		ownerRead bool
		// behind is how many reads the node answers before it reaches the read's slot: getMultipleAccounts below the
		// latest lookup's slot, or the batch's two calls at different slots.
		behind  int
		wantErr error
	}{
		{
			name:    "an owner's account, and an owner with none",
			lookups: map[string]lookup{heldOwner: {500, []solana.PublicKey{key(heldAccount)}}, pubkeyOf(9): {600, nil}},
			want:    []statement.Account{heldEntry}, wantLookup: 500, wantSlot: 600,
		},
		{
			name:     "an account asked for and found",
			accounts: []string{heldAccount},
			lookups:  map[string]lookup{heldOwner: {500, []solana.PublicKey{key(heldAccount)}}},
			want:     []statement.Account{heldEntry}, wantLookup: 500, wantSlot: 500,
		},
		{
			name:       "an account closed after its lookup",
			lookups:    map[string]lookup{heldOwner: {500, []solana.PublicKey{key(closedAccount)}}, pubkeyOf(9): {500, nil}},
			wantLookup: 500, wantSlot: 500,
		},
		{
			name:       "an account passed to an owner not asked for after its lookup",
			lookups:    map[string]lookup{heldOwner: {500, []solana.PublicKey{key(frozenAccount)}}, pubkeyOf(9): {500, nil}},
			wantLookup: 500, wantSlot: 500,
		},
		{
			name: "an account passed to another owner asked for after its lookup",
			// frozenOwner is looked up first, at the higher slot.
			lookups: map[string]lookup{
				heldOwner:   {500, []solana.PublicKey{key(frozenAccount)}},
				frozenOwner: {700, nil},
			},
			want: []statement.Account{frozenEntry}, wantLookup: 500, wantSlot: 700,
		},
		{
			name:    "the most accounts one call reads",
			lookups: map[string]lookup{heldOwner: {500, many}, pubkeyOf(9): {500, nil}},
			want:    manyEntries, wantLookup: 500, wantSlot: 500,
		},
		{
			name:     "more accounts than one call reads",
			accounts: []string{heldAccount},
			lookups:  map[string]lookup{heldOwner: {500, many}},
			wantErr:  chains.ErrTooManyAccounts,
		},
		{
			name: "more accounts than one call reads, of two owners",
			lookups: map[string]lookup{
				heldOwner:   {500, many},
				frozenOwner: {500, []solana.PublicKey{key(frozenAccount)}},
			},
			wantErr: chains.ErrTooManyAccounts,
		},
		{
			name:    "an owner asked for alone",
			lookups: map[string]lookup{heldOwner: {500, []solana.PublicKey{key(heldAccount)}}},
			want:    []statement.Account{heldEntry}, wantLookup: 900, ownerRead: true,
		},
		{
			name:       "an owner asked for alone, with no accounts",
			lookups:    map[string]lookup{pubkeyOf(9): {500, nil}},
			wantLookup: 900, ownerRead: true,
		},
		{
			name:    "more accounts than one call reads, of one owner asked for alone",
			lookups: map[string]lookup{heldOwner: {500, more}},
			want:    moreEntries, wantLookup: 900, ownerRead: true,
		},
		{
			name:    "a node behind the lookup's slot",
			lookups: map[string]lookup{heldOwner: {500, []solana.PublicKey{key(heldAccount)}}, pubkeyOf(9): {500, nil}},
			behind:  2,
			want:    []statement.Account{heldEntry}, wantLookup: 500, wantSlot: 500,
		},
		{
			name:    "an owner asked for alone, whose batch is answered at different slots",
			lookups: map[string]lookup{heldOwner: {500, more}},
			behind:  2,
			want:    moreEntries, wantLookup: 900, ownerRead: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			read, readSlot, ownerRead, reads := false, uint64(0), false, 0
			client := &fakeSlotClient{
				tokenAccountsFn: func(_ context.Context, owner solana.PublicKey) (uint64, []solana.PublicKey, error) {
					l, ok := tt.lookups[owner.String()]
					require.True(t, ok, "a lookup of an owner not asked for")
					return l.slot, l.accounts, nil
				},
				accountsFn: func(_ context.Context, keys []solana.PublicKey, minSlot uint64) (uint64, []*Account, error) {
					read, readSlot = true, minSlot
					if reads++; reads <= tt.behind {
						return 0, nil, errMinContextSlot
					}
					accounts := []*Account{mint}
					for _, k := range keys[1:] {
						accounts = append(accounts, node[k.String()])
					}
					return 800, accounts, nil
				},
				ownerAccountsFn: func(_ context.Context, owner solana.PublicKey) (uint64, []solana.PublicKey, []*Account, error) {
					ownerRead = true
					if reads++; reads <= tt.behind {
						return 0, nil, nil, errSlotsDiffer
					}
					keys := slices.SortedFunc(slices.Values(tt.lookups[owner.String()].accounts), func(a, b solana.PublicKey) int {
						return strings.Compare(a.String(), b.String())
					})
					accounts := []*Account{mint}
					for _, k := range keys {
						accounts = append(accounts, node[k.String()])
					}
					return 900, keys, accounts, nil
				},
				headerFn: func(context.Context, uint64) (*Block, error) {
					return &Block{Blockhash: "h", PreviousBlockhash: "p"}, nil
				},
			}
			f := &Fetcher{client: client, network: defaultNetwork, tokens: []config.Token{{Address: usdtMint}}}
			owners := slices.Sorted(maps.Keys(tt.lookups))

			got, err := f.ReadBalances(t.Context(), usdtMint, tt.accounts, owners)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.False(t, read || ownerRead, "the accounts were read")
				return
			}
			require.NoError(t, err)
			require.Equal(t, owners, got.Owners)
			require.Equal(t, tt.want, got.Accounts)
			require.Equal(t, tt.wantLookup, got.LookupNumber)
			require.Equal(t, tt.ownerRead, ownerRead)
			require.Equal(t, tt.behind+1, reads)
			if tt.ownerRead {
				require.False(t, read, "the accounts were read by getMultipleAccounts")
				require.Equal(t, uint64(900), got.Number)
				return
			}
			require.Equal(t, tt.wantSlot, readSlot)
		})
	}
}

func TestFetcher_ReadBalances_Rejects(t *testing.T) {
	_, fixture, err := testClient(t, fixtureServer(t).URL).GetFinalAccounts(t.Context(), make([]solana.PublicKey, 4), 0)
	require.NoError(t, err)
	mint, held := fixture[0], fixture[1]
	var account tokenprogram.Account
	require.NoError(t, account.UnmarshalWithDecoder(bin.NewBinDecoder(held.Data)))
	account.Mint = solana.MustPublicKeyFromBase58(pubkeyOf(7))
	otherMint, err := bin.MarshalBin(account)
	require.NoError(t, err)

	tests := []struct {
		name    string
		token   string
		account string
		owner   string
		// read is the node's answer, nil when the node must not be asked.
		read    []*Account
		wantErr error
	}{
		{name: "a token the config does not list", token: pubkeyOf(7), account: heldAccount, wantErr: chains.ErrUnlistedToken},
		{name: "an address in another chain's form", token: usdtMint, account: "0fa695d6b065707cb4e0ef73b751c93347682bf2", wantErr: chains.ErrInvalidAccount},
		{name: "an owner in another chain's form", token: usdtMint, account: heldAccount, owner: "0fa695d6b065707cb4e0ef73b751c93347682bf2", wantErr: chains.ErrInvalidAccount},
		// The owner is not looked up.
		{name: "an address in another chain's form with an owner", token: usdtMint, account: "0fa695d6b065707cb4e0ef73b751c93347682bf2", owner: heldOwner, wantErr: chains.ErrInvalidAccount},
		// 31 ones decode to 31 zero bytes.
		{name: "an address of 31 bytes", token: usdtMint, account: strings.Repeat("1", 31), wantErr: chains.ErrInvalidAccount},
		{
			name: "a wallet", token: usdtMint, account: frozenOwner,
			read: []*Account{mint, {Owner: solana.SystemProgramID}}, wantErr: chains.ErrNotTokenAccount,
		},
		{name: "the mint", token: usdtMint, account: usdtMint, read: []*Account{mint, mint}, wantErr: chains.ErrNotTokenAccount},
		{
			name: "a token account of another mint", token: usdtMint, account: heldAccount,
			read: []*Account{mint, {Owner: solana.TokenProgramID, Data: otherMint}}, wantErr: chains.ErrNotTokenAccount,
		},
		{
			name: "a token account of another token program", token: usdtMint, account: heldAccount,
			read: []*Account{mint, {Owner: solana.Token2022ProgramID, Data: held.Data}}, wantErr: chains.ErrNotTokenAccount,
		},
		{name: "a token whose address holds no mint", token: usdtMint, account: heldAccount, read: []*Account{held, held}, wantErr: errNotMint},
		{name: "a token whose mint does not exist", token: usdtMint, account: heldAccount, read: []*Account{nil, held}, wantErr: errNotMint},
		{
			name: "a mint not initialized", token: usdtMint, account: heldAccount,
			read: []*Account{{Owner: solana.TokenProgramID, Data: make([]byte, len(mint.Data))}, held}, wantErr: errNotMint,
		},
		{
			name: "a mint of another token program", token: usdtMint, account: heldAccount,
			read: []*Account{{Owner: solana.Token2022ProgramID, Data: mint.Data}, held}, wantErr: errNotMint,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeSlotClient{accountsFn: func(context.Context, []solana.PublicKey, uint64) (uint64, []*Account, error) {
				require.NotNil(t, tt.read, "the node was asked")
				return 483233442, tt.read, nil
			}}
			f := &Fetcher{client: client, network: defaultNetwork, tokens: []config.Token{{Address: usdtMint}}}
			var owners []string
			if tt.owner != "" {
				owners = []string{tt.owner}
			}
			_, err := f.ReadBalances(t.Context(), tt.token, []string{tt.account}, owners)
			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestReadMint(t *testing.T) {
	mintAuthority, freezeAuthority := solana.MustPublicKeyFromBase58(pubkeyOf(1)), solana.MustPublicKeyFromBase58(pubkeyOf(2))
	tests := []struct {
		name string
		mint tokenprogram.Mint
		want []statement.Authority
	}{
		{
			name: "both authorities",
			mint: tokenprogram.Mint{MintAuthority: &mintAuthority, Supply: 5, IsInitialized: true, FreezeAuthority: &freezeAuthority},
			want: []statement.Authority{
				{Role: statement.RoleFreezeAuthority, Address: pubkeyOf(2)},
				{Role: statement.RoleMintAuthority, Address: pubkeyOf(1)},
			},
		},
		{
			name: "no freeze authority",
			mint: tokenprogram.Mint{MintAuthority: &mintAuthority, Supply: 5, IsInitialized: true},
			want: []statement.Authority{{Role: statement.RoleMintAuthority, Address: pubkeyOf(1)}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := bin.MarshalBin(tt.mint)
			require.NoError(t, err)
			supply, authorities, err := readMint(&Account{Owner: solana.TokenProgramID, Data: data})
			require.NoError(t, err)
			require.Equal(t, "5", supply)
			require.Equal(t, tt.want, authorities)
		})
	}
}

// A node that refuses the read below its minimum slot, or answers below it, is behind the slot asked for.
func TestClient_GetFinalAccounts_Behind(t *testing.T) {
	refusing := newFakeRPCServer(t, func(string) (int, http.Header, string) {
		return 0, nil, jsonRPCErrorEnvelope(rpcCodeMinContextSlotNotReached, "Minimum context slot has not been reached")
	})
	for name, url := range map[string]string{"a refusal": refusing.URL, "an answer below the slot": fixtureServer(t).URL} {
		t.Run(name, func(t *testing.T) {
			// The fixture answers at slot 483233442.
			_, _, err := testClient(t, url).GetFinalAccounts(t.Context(), make([]solana.PublicKey, 4), 483233443)
			require.ErrorIs(t, err, errMinContextSlot)
		})
	}
}

func TestClient_GetFinalAccounts_FewerThanAsked(t *testing.T) {
	// The fixture answers four accounts.
	_, _, err := testClient(t, fixtureServer(t).URL).GetFinalAccounts(t.Context(), make([]solana.PublicKey, 5), 0)
	require.ErrorContains(t, err, "returned 4 accounts for 5 keys")
}

// batchServer answers each JSON-RPC batch with respond's answer to it, counted from 1, and returns the batches it was
// sent so far.
func batchServer(t *testing.T, respond func(batch int) string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var batches []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		batches = append(batches, string(raw))
		n := len(batches)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respond(n)))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(batches)
	}
}

// The mint and an owner's token accounts are asked for in one batch, refused with errSlotsDiffer when the node answers
// them at different slots, and come back with the accounts in ascending order of their addresses.
func TestClient_GetFinalOwnerAccounts(t *testing.T) {
	var fixture struct {
		Value []json.RawMessage `json:"value"`
	}
	require.NoError(t, json.Unmarshal(fixtureResult(t, "getMultipleAccounts_finalized_usdt.json"), &fixture))
	mint, held, frozen := fixture.Value[0], fixture.Value[1], fixture.Value[2]
	srv, batches := batchServer(t, func(batch int) string {
		// The first batch answers the owner's accounts a slot after the mint.
		ownerSlot := 500 + 2 - batch
		return fmt.Sprintf(`[{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":%d},"value":[`+
			`{"pubkey":%q,"account":%s},{"pubkey":%q,"account":%s}]}},`+
			`{"jsonrpc":"2.0","id":0,"result":{"context":{"slot":500},"value":[%s]}}]`,
			ownerSlot, frozenAccount, frozen, heldAccount, held, mint)
	})
	_, want, err := testClient(t, fixtureServer(t).URL).GetFinalAccounts(t.Context(), make([]solana.PublicKey, 4), 0)
	require.NoError(t, err)

	client, owner, mintKey := testClient(t, srv.URL), solana.MustPublicKeyFromBase58(heldOwner), solana.MustPublicKeyFromBase58(usdtMint)
	_, keys, _, err := client.GetFinalOwnerAccounts(t.Context(), owner, mintKey)
	require.ErrorIs(t, err, errSlotsDiffer)
	require.Nil(t, keys)

	slot, keys, accounts, err := client.GetFinalOwnerAccounts(t.Context(), owner, mintKey)
	require.NoError(t, err)
	require.Equal(t, uint64(500), slot)
	require.Equal(t, []solana.PublicKey{solana.MustPublicKeyFromBase58(heldAccount), solana.MustPublicKeyFromBase58(frozenAccount)}, keys)
	require.Equal(t, want[:3], accounts)
	sent := batches()
	require.Len(t, sent, 2)
	opts := `{"commitment":"finalized","encoding":"base64"}`
	require.Contains(t, sent[0], `"method":"getMultipleAccounts","params":[["`+usdtMint+`"],`+opts+`]`)
	require.Contains(t, sent[0], `"method":"getTokenAccountsByOwner","params":["`+heldOwner+`",{"mint":"`+usdtMint+`"},`+opts+`]`)
}

// A call of the batch the node refuses fails the read without asking again.
func TestClient_GetFinalOwnerAccounts_Refused(t *testing.T) {
	srv, batches := batchServer(t, func(int) string {
		return `[{"jsonrpc":"2.0","id":0,"result":{"context":{"slot":500},"value":[null]}},` +
			`{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Method requires plan upgrade"}}]`
	})
	_, keys, _, err := testClient(t, srv.URL).GetFinalOwnerAccounts(t.Context(),
		solana.MustPublicKeyFromBase58(heldOwner), solana.MustPublicKeyFromBase58(usdtMint))
	require.Nil(t, keys)
	var rpcErr *jsonrpc.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, -32602, rpcErr.Code)
	require.Len(t, batches(), 1)
}
