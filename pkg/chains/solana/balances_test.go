package solana

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	bin "github.com/gagliardetto/binary"
	solana "github.com/gagliardetto/solana-go"
	tokenprogram "github.com/gagliardetto/solana-go/programs/token"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// The token accounts in getMultipleAccounts_finalized_usdt.json, the answer of api.mainnet-beta.solana.com at slot
// 483233442 for the USDT mint and these accounts, in this order, and their owners. heldOwner's only USDT account is
// heldAccount in getTokenAccountsByOwner_finalized_usdt.json, the same endpoint's answer at slot 485000264.
const (
	heldAccount   = "8hnVkd24Gp7s1QYVPBQSayS4uLokKEj1Uq6NFjk6PibK"
	frozenAccount = "8kakg9XGMyuBcbk21r2NZYYzBhAUNLv8R9FMeYeqXRV5"
	closedAccount = "Ck8X63CQXsM8qBGrWk9H1kuBsrELE48biaPJjGce1ZbT"
	heldOwner     = "A3znyaRYUvi7GbQv1pp9CqqiVo7anddU9rPKFH55V28R"
	frozenOwner   = "3G8aCzbJDdBcdynD7PMy6vDj7HERF12XukDC2FVWyWax"
	// usdtAuthority is both the mint authority and the freeze authority of USDT.
	usdtAuthority = "Q6XprfkF8RQQKoQVG33xT88H7wi8Uk1B1CC7YAs69Gi"
)

// fixtureServer answers getTokenAccountsByOwner, getMultipleAccounts and getBlock with the fixtures, after answering the
// first notAvailable getBlock calls that the block is not available.
func fixtureServer(t *testing.T, notAvailable int) *fakeRPCServer {
	t.Helper()
	var blockCalls atomic.Int32
	return newFakeRPCServer(t, func(method string) (int, http.Header, string) {
		switch method {
		case "getTokenAccountsByOwner":
			return 0, nil, jsonRPCResult(t, fixtureResult(t, "getTokenAccountsByOwner_finalized_usdt.json"))
		case "getMultipleAccounts":
			return 0, nil, jsonRPCResult(t, fixtureResult(t, "getMultipleAccounts_finalized_usdt.json"))
		case "getBlock":
			if int(blockCalls.Add(1)) <= notAvailable {
				return 0, nil, jsonRPCErrorEnvelope(rpcCodeBlockNotAvailable, "Block not available for slot 483233442")
			}
			return 0, nil, jsonRPCResult(t, fixtureResult(t, "getBlock_finalized_none.json"))
		}
		return 0, nil, ""
	})
}

func TestFetcher_ReadBalances(t *testing.T) {
	tests := []struct {
		name string
		// notAvailable is how many getBlock calls the node answers that the block is not available.
		notAvailable     int
		accounts, owners []string
		// readOptions are the options the accounts are read with.
		readOptions string
	}{
		{
			name:        "the node has the block",
			accounts:    []string{closedAccount, frozenAccount, heldAccount},
			readOptions: `{"commitment":"finalized","encoding":"base64"}`,
		},
		{
			name:         "the node has the block when asked again",
			notAvailable: 2,
			accounts:     []string{closedAccount, frozenAccount, heldAccount},
			readOptions:  `{"commitment":"finalized","encoding":"base64"}`,
		},
		{
			name:        "an owner's account found by its lookup",
			accounts:    []string{closedAccount, frozenAccount},
			owners:      []string{heldOwner},
			readOptions: `{"commitment":"finalized","encoding":"base64","minContextSlot":485000264}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := fixtureServer(t, tt.notAvailable)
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
				Owners: tt.owners,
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
// no earlier than the latest lookup, and a read of more accounts than one call takes is refused before reading.
func TestFetcher_ReadBalances_Owners(t *testing.T) {
	_, fixture, err := testClient(t, fixtureServer(t, 0).URL).GetFinalAccounts(t.Context(), make([]solana.PublicKey, 4), 0)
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
	key := solana.MustPublicKeyFromBase58
	type lookup struct {
		slot     uint64
		accounts []solana.PublicKey
	}

	tests := []struct {
		name     string
		accounts []string
		// lookups are each owner's lookup, by owner.
		lookups  map[string]lookup
		want     []statement.Account
		wantSlot uint64
		wantErr  error
	}{
		{
			name:    "an owner's account",
			lookups: map[string]lookup{heldOwner: {500, []solana.PublicKey{key(heldAccount)}}},
			want:    []statement.Account{heldEntry}, wantSlot: 500,
		},
		{
			name:     "an account asked for and found",
			accounts: []string{heldAccount},
			lookups:  map[string]lookup{heldOwner: {500, []solana.PublicKey{key(heldAccount)}}},
			want:     []statement.Account{heldEntry}, wantSlot: 500,
		},
		{
			name:     "an owner with no accounts",
			lookups:  map[string]lookup{pubkeyOf(9): {500, nil}},
			wantSlot: 500,
		},
		{
			name:     "an account closed after its lookup",
			lookups:  map[string]lookup{heldOwner: {500, []solana.PublicKey{key(closedAccount)}}},
			wantSlot: 500,
		},
		{
			name:     "an account passed to an owner not asked for after its lookup",
			lookups:  map[string]lookup{heldOwner: {500, []solana.PublicKey{key(frozenAccount)}}},
			wantSlot: 500,
		},
		{
			name: "an account passed to another owner asked for after its lookup",
			// frozenOwner is looked up first, at the higher slot.
			lookups: map[string]lookup{
				heldOwner:   {500, []solana.PublicKey{key(frozenAccount)}},
				frozenOwner: {700, nil},
			},
			want: []statement.Account{frozenEntry}, wantSlot: 700,
		},
		{
			name:    "the most accounts one call reads",
			lookups: map[string]lookup{heldOwner: {500, many}},
			want:    manyEntries, wantSlot: 500,
		},
		{
			name:     "more accounts than one call reads",
			accounts: []string{heldAccount},
			lookups:  map[string]lookup{heldOwner: {500, many}},
			wantErr:  chains.ErrTooManyAccounts,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			read, readSlot := false, uint64(0)
			client := &fakeSlotClient{
				tokenAccountsFn: func(_ context.Context, owner solana.PublicKey) (uint64, []solana.PublicKey, error) {
					l, ok := tt.lookups[owner.String()]
					require.True(t, ok, "a lookup of an owner not asked for")
					return l.slot, l.accounts, nil
				},
				accountsFn: func(_ context.Context, keys []solana.PublicKey, minSlot uint64) (uint64, []*Account, error) {
					read, readSlot = true, minSlot
					accounts := []*Account{mint}
					for _, k := range keys[1:] {
						accounts = append(accounts, node[k.String()])
					}
					return 800, accounts, nil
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
				require.False(t, read, "the accounts were read")
				return
			}
			require.NoError(t, err)
			require.Equal(t, owners, got.Owners)
			require.Equal(t, tt.want, got.Accounts)
			require.Equal(t, tt.wantSlot, readSlot)
		})
	}
}

func TestFetcher_ReadBalances_Rejects(t *testing.T) {
	_, fixture, err := testClient(t, fixtureServer(t, 0).URL).GetFinalAccounts(t.Context(), make([]solana.PublicKey, 4), 0)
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
		// 31 ones decode to 31 zero bytes.
		{name: "an address of 31 bytes", token: usdtMint, account: strings.Repeat("1", 31), wantErr: chains.ErrInvalidAccount},
		{
			name: "a wallet", token: usdtMint, account: "3G8aCzbJDdBcdynD7PMy6vDj7HERF12XukDC2FVWyWax",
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

func TestClient_GetFinalAccounts_FewerThanAsked(t *testing.T) {
	// The fixture answers four accounts.
	_, _, err := testClient(t, fixtureServer(t, 0).URL).GetFinalAccounts(t.Context(), make([]solana.PublicKey, 5), 0)
	require.ErrorContains(t, err, "returned 4 accounts for 5 keys")
}
