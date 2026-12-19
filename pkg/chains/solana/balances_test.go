package solana

import (
	"context"
	"net/http"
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
// 483233442 for the USDT mint and these accounts, in this order.
const (
	heldAccount   = "8hnVkd24Gp7s1QYVPBQSayS4uLokKEj1Uq6NFjk6PibK"
	frozenAccount = "8kakg9XGMyuBcbk21r2NZYYzBhAUNLv8R9FMeYeqXRV5"
	closedAccount = "Ck8X63CQXsM8qBGrWk9H1kuBsrELE48biaPJjGce1ZbT"
	// usdtAuthority is both the mint authority and the freeze authority of USDT.
	usdtAuthority = "Q6XprfkF8RQQKoQVG33xT88H7wi8Uk1B1CC7YAs69Gi"
)

// fixtureServer answers getMultipleAccounts and getBlock with the fixtures read at slot 483233442, after answering the
// first notAvailable getBlock calls that the block is not available.
func fixtureServer(t *testing.T, notAvailable int) *fakeRPCServer {
	t.Helper()
	var blockCalls atomic.Int32
	return newFakeRPCServer(t, func(method string) (int, http.Header, string) {
		switch method {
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
		notAvailable int
	}{
		{name: "the node has the block"},
		{name: "the node has the block when asked again", notAvailable: 2},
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

			got, err := f.ReadBalances(t.Context(), usdtMint, []string{closedAccount, frozenAccount, heldAccount})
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
				Accounts: []statement.Account{
					{Address: heldAccount, Owner: "A3znyaRYUvi7GbQv1pp9CqqiVo7anddU9rPKFH55V28R", Balance: "1807449788838198"},
					{Address: frozenAccount, Owner: "3G8aCzbJDdBcdynD7PMy6vDj7HERF12XukDC2FVWyWax", Balance: "124115246971", Frozen: true},
					{Address: closedAccount, Balance: "0"},
				},
			}, got)
			require.Contains(t, srv.requestBody(t, "getMultipleAccounts"),
				`"params":[["`+usdtMint+`","`+heldAccount+`","`+frozenAccount+`","`+closedAccount+`"],`+
					`{"commitment":"finalized","encoding":"base64"}]`)
			require.Contains(t, srv.requestBody(t, "getBlock"), `"params":[483233442,`)
			require.Contains(t, srv.requestBody(t, "getBlock"), `"transactionDetails":"none"`)
		})
	}
}

func TestFetcher_ReadBalances_Rejects(t *testing.T) {
	_, fixture, err := testClient(t, fixtureServer(t, 0).URL).GetFinalAccounts(t.Context(), make([]solana.PublicKey, 4))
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
		// read is the node's answer, nil when the node must not be asked.
		read    []*Account
		wantErr error
	}{
		{name: "a token the config does not list", token: pubkeyOf(7), account: heldAccount, wantErr: chains.ErrUnlistedToken},
		{name: "an address in another chain's form", token: usdtMint, account: "0fa695d6b065707cb4e0ef73b751c93347682bf2", wantErr: chains.ErrInvalidAccount},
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
			client := &fakeSlotClient{accountsFn: func(context.Context, []solana.PublicKey) (uint64, []*Account, error) {
				require.NotNil(t, tt.read, "the node was asked")
				return 483233442, tt.read, nil
			}}
			f := &Fetcher{client: client, network: defaultNetwork, tokens: []config.Token{{Address: usdtMint}}}
			_, err := f.ReadBalances(t.Context(), tt.token, []string{tt.account})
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
	_, _, err := testClient(t, fixtureServer(t, 0).URL).GetFinalAccounts(t.Context(), make([]solana.PublicKey, 5))
	require.ErrorContains(t, err, "returned 4 accounts for 5 keys")
}
