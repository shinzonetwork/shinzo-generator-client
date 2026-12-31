package solana

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	bin "github.com/gagliardetto/binary"
	solana "github.com/gagliardetto/solana-go"
	tokenprogram "github.com/gagliardetto/solana-go/programs/token"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// tokenAccountSize is the data length of a token account under the token program. solana-go exports the mint's,
// tokenprogram.MINT_SIZE, and no constant for this one.
const tokenAccountSize = 165

// maxAccountsPerCall is the most accounts one getMultipleAccounts call reads.
const maxAccountsPerCall = 100

// ReadBalances implements chains.BalanceReader in tokens mode. token, accounts and owners are 32-byte addresses in
// base58, as statements write them, and accounts are token accounts: one that does not exist holds nothing and has no
// owner.
//
// Each owner's token accounts of token are looked up first, at the newest finalized slot, and LookupNumber is the
// lowest slot of those lookups. One getMultipleAccounts call then reads the mint, the accounts asked for and the
// accounts found, at the newest finalized slot and no earlier than any lookup. The statement's hashes are those of the
// block at that slot. An account found stays in the read if one of owners still holds it at that slot. An account that
// an owner opens or receives after its lookup is not in the read.
//
// When the read names one owner and no accounts, one JSON-RPC batch reads the mint and all of the owner's accounts with
// their data (GetFinalOwnerAccounts). It can then cover more accounts than one getMultipleAccounts call takes, and
// LookupNumber is the slot of the read.
//
// A provider can answer from a node behind the slot asked for: getMultipleAccounts below the latest lookup's slot, the
// two calls of the batch at different slots, or getBlock without the block or its transactions' statuses yet. The read
// then asks again every skipVerifyDelay until it gets an answer or ctx ends.
func (f *Fetcher) ReadBalances(ctx context.Context, token string, accounts, owners []string) (statement.Balances, error) {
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
	slot, lookup, keys, read, err := f.readAccounts(ctx, mint, accounts, owners)
	if err != nil {
		return statement.Balances{}, err
	}
	supply, authorities, err := readMint(read[0])
	if err != nil {
		return statement.Balances{}, fmt.Errorf("token %s: %w", token, err)
	}
	balances := statement.Balances{Chain: chain, Token: token, Number: slot, Supply: supply, Authorities: authorities}
	balances.Owners, balances.LookupNumber = slices.Sorted(slices.Values(owners)), lookup
	for i, key := range keys {
		address := key.String()
		entry, err := readTokenAccount(address, read[i+1], mint)
		if err != nil {
			return statement.Balances{}, fmt.Errorf("account %s: %w", address, err)
		}
		// An account found for an owner is left out when it was closed, or passed to an owner not asked for, before
		// the read.
		if !slices.Contains(accounts, address) && !slices.Contains(owners, entry.Owner) {
			continue
		}
		balances.Accounts = append(balances.Accounts, entry)
	}
	block, err := f.client.GetBlockHeader(ctx, slot)
	// The accounts were read at slot, so the chain has a block there. A node that cannot return it yet is behind.
	for isMissingSlotError(err) || stderrors.Is(err, errBlockStatusPending) {
		if waitErr := sleepCtx(ctx, f.skipVerifyDelay); waitErr != nil {
			return statement.Balances{}, fmt.Errorf("wait for the block at slot %d: %w: %w", slot, waitErr, err)
		}
		block, err = f.client.GetBlockHeader(ctx, slot)
	}
	if err != nil {
		return statement.Balances{}, err
	}
	balances.Hash, balances.ParentHash = block.Blockhash, block.PreviousBlockhash
	return balances, nil
}

// readAccounts reads mint and the accounts a read of accounts and owners covers, as ReadBalances describes. slot is the
// slot of the read, and lookup the lowest slot of the owners' lookups, 0 without owners. keys are the accounts' keys in
// ascending order of their addresses as statements write them, and read is the mint followed by the accounts in that
// order.
func (f *Fetcher) readAccounts(ctx context.Context, mint solana.PublicKey, accounts, owners []string) (slot, lookup uint64, keys []solana.PublicKey, read []*Account, err error) {
	accountKeys, err := publicKeys(accounts)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	ownerKeys, err := publicKeys(owners)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	if len(ownerKeys) == 1 && len(accountKeys) == 0 {
		slot, keys, read, err = f.client.GetFinalOwnerAccounts(ctx, ownerKeys[0], mint)
		for stderrors.Is(err, errSlotsDiffer) {
			if err := sleepCtx(ctx, f.skipVerifyDelay); err != nil {
				return 0, 0, nil, nil, fmt.Errorf("wait for one slot of the mint and owner %s: %w", ownerKeys[0], err)
			}
			slot, keys, read, err = f.client.GetFinalOwnerAccounts(ctx, ownerKeys[0], mint)
		}
		return slot, slot, keys, read, err
	}
	lookup, minSlot, keys, err := f.accountsToRead(ctx, mint, accountKeys, ownerKeys)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	slot, read, err = f.client.GetFinalAccounts(ctx, append([]solana.PublicKey{mint}, keys...), minSlot)
	for stderrors.Is(err, errMinContextSlot) {
		if err := sleepCtx(ctx, f.skipVerifyDelay); err != nil {
			return 0, 0, nil, nil, fmt.Errorf("wait for the node to reach slot %d: %w", minSlot, err)
		}
		slot, read, err = f.client.GetFinalAccounts(ctx, append([]solana.PublicKey{mint}, keys...), minSlot)
	}
	return slot, lookup, keys, read, err
}

// publicKeys parses addresses written as statements write Solana addresses, and refuses any other form with
// chains.ErrInvalidAccount.
func publicKeys(addresses []string) ([]solana.PublicKey, error) {
	keys := make([]solana.PublicKey, len(addresses))
	for i, address := range addresses {
		key, err := solana.PublicKeyFromBase58(address)
		if err != nil {
			return nil, fmt.Errorf("%w: %q", chains.ErrInvalidAccount, address)
		}
		keys[i] = key
	}
	return keys, nil
}

// accountsToRead looks up each owner's token accounts of mint at the newest finalized slot. lowest and highest are the
// lowest and highest slots of the lookups, both 0 without owners. keys are the keys of accounts and of the accounts
// found, each once, in ascending order of their addresses as statements write them.
func (f *Fetcher) accountsToRead(ctx context.Context, mint solana.PublicKey, accounts, owners []solana.PublicKey) (lowest, highest uint64, keys []solana.PublicKey, err error) {
	keys = slices.Clone(accounts)
	for i, owner := range owners {
		slot, found, err := f.client.GetFinalTokenAccounts(ctx, owner, mint)
		if err != nil {
			return 0, 0, nil, fmt.Errorf("owner %s: %w", owner, err)
		}
		if i == 0 || slot < lowest {
			lowest = slot
		}
		highest = max(highest, slot)
		keys = append(keys, found...)
	}
	slices.SortFunc(keys, func(a, b solana.PublicKey) int { return strings.Compare(a.String(), b.String()) })
	keys = slices.CompactFunc(keys, solana.PublicKey.Equals)
	if len(keys)+1 > maxAccountsPerCall {
		return 0, 0, nil, fmt.Errorf("%w: %d accounts and the mint", chains.ErrTooManyAccounts, len(keys))
	}
	return lowest, highest, keys, nil
}

// readMint returns a mint's supply and its authorities, in the order of their roles, as a statement lists them.
func readMint(a *Account) (string, []statement.Authority, error) {
	mint, err := decodeMint(a)
	if err != nil {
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
