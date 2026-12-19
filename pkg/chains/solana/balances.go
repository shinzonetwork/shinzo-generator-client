package solana

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strconv"

	bin "github.com/gagliardetto/binary"
	solana "github.com/gagliardetto/solana-go"
	tokenprogram "github.com/gagliardetto/solana-go/programs/token"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// Data lengths of a mint and of a token account under the token program.
const (
	mintSize         = 82
	tokenAccountSize = 165
)

// errNotMint means a listed token's address does not hold a mint of the token program.
var errNotMint = stderrors.New("token is not a mint of the token program")

// ReadBalances implements chains.BalanceReader in tokens mode. token and accounts are 32-byte addresses in base58, as
// statements write them, and accounts are token accounts: one that does not exist holds nothing and has no owner. The
// mint and the accounts are read in one call at the newest finalized slot, and the statement's hashes are those of the
// block at that slot. getBlock can answer that the block is not available yet for a slot the accounts were just read
// at; the read then asks again every skipVerifyDelay until it gets the block or ctx ends.
func (f *Fetcher) ReadBalances(ctx context.Context, token string, accounts []string) (statement.Balances, error) {
	if f.client == nil {
		return statement.Balances{}, fmt.Errorf("fetcher not connected: call Connect(ctx) before ReadBalances")
	}
	if !slices.ContainsFunc(f.tokens, func(t config.Token) bool { return t.Address == token }) {
		return statement.Balances{}, fmt.Errorf("%w: %s", chains.ErrUnlistedToken, token)
	}
	chain, err := chainID(f.network)
	if err != nil {
		return statement.Balances{}, err
	}
	mint, err := solana.PublicKeyFromBase58(token)
	if err != nil {
		return statement.Balances{}, fmt.Errorf("token %s: %w", token, err)
	}
	// A statement lists accounts in ascending order of their addresses as written.
	accounts = slices.Sorted(slices.Values(accounts))
	keys := []solana.PublicKey{mint}
	for _, account := range accounts {
		key, err := solana.PublicKeyFromBase58(account)
		if err != nil {
			return statement.Balances{}, fmt.Errorf("%w: %q", chains.ErrInvalidAccount, account)
		}
		keys = append(keys, key)
	}

	slot, read, err := f.client.GetFinalAccounts(ctx, keys)
	if err != nil {
		return statement.Balances{}, err
	}
	supply, authorities, err := readMint(read[0])
	if err != nil {
		return statement.Balances{}, fmt.Errorf("token %s: %w", token, err)
	}
	balances := statement.Balances{Chain: chain, Token: token, Number: slot, Supply: supply, Authorities: authorities}
	for i, account := range accounts {
		entry, err := readTokenAccount(account, read[i+1], mint)
		if err != nil {
			return statement.Balances{}, fmt.Errorf("account %s: %w", account, err)
		}
		balances.Accounts = append(balances.Accounts, entry)
	}
	block, err := f.client.GetBlockHeader(ctx, slot)
	for stderrors.Is(err, errBlockNotAvailable) {
		if err := sleepCtx(ctx, f.skipVerifyDelay); err != nil {
			return statement.Balances{}, fmt.Errorf("wait for the block at slot %d: %w", slot, err)
		}
		block, err = f.client.GetBlockHeader(ctx, slot)
	}
	if err != nil {
		return statement.Balances{}, err
	}
	balances.Hash, balances.ParentHash = block.Blockhash, block.PreviousBlockhash
	return balances, nil
}

// readMint returns a mint's supply and its authorities, in the order of their roles, as a statement lists them.
func readMint(a *Account) (string, []statement.Authority, error) {
	if a == nil || !a.Owner.Equals(solana.TokenProgramID) || len(a.Data) != mintSize {
		return "", nil, errNotMint
	}
	var mint tokenprogram.Mint
	if err := mint.UnmarshalWithDecoder(bin.NewBinDecoder(a.Data)); err != nil {
		return "", nil, err
	}
	var authorities []statement.Authority
	if mint.FreezeAuthority != nil {
		authorities = append(authorities,
			statement.Authority{Role: statement.RoleFreezeAuthority, Address: mint.FreezeAuthority.String()})
	}
	if mint.MintAuthority != nil {
		authorities = append(authorities,
			statement.Authority{Role: statement.RoleMintAuthority, Address: mint.MintAuthority.String()})
	}
	return strconv.FormatUint(mint.Supply, 10), authorities, nil
}

// readTokenAccount returns the statement's entry for the account at address, given a, the node's read of it: its owner
// as the token program records it, its balance of mint and whether it is frozen. An account that does not exist (a is
// nil) holds nothing and has no owner. An account that is not a token account of mint is refused with
// chains.ErrNotTokenAccount.
func readTokenAccount(address string, a *Account, mint solana.PublicKey) (statement.Account, error) {
	if a == nil {
		return statement.Account{Address: address, Balance: "0"}, nil
	}
	if !a.Owner.Equals(solana.TokenProgramID) || len(a.Data) != tokenAccountSize {
		return statement.Account{}, chains.ErrNotTokenAccount
	}
	var account tokenprogram.Account
	if err := account.UnmarshalWithDecoder(bin.NewBinDecoder(a.Data)); err != nil {
		return statement.Account{}, err
	}
	if !account.Mint.Equals(mint) {
		return statement.Account{}, chains.ErrNotTokenAccount
	}
	return statement.Account{
		Address: address,
		Owner:   account.Owner.String(),
		Balance: strconv.FormatUint(account.Amount, 10),
		Frozen:  account.State == tokenprogram.Frozen,
	}, nil
}
