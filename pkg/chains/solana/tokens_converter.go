package solana

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	solana "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/base58"
	"github.com/shinzonetwork/shinzo-evidence-codec/merkle"
	codecsolana "github.com/shinzonetwork/shinzo-evidence-codec/solana"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
)

// Errors returned for a block whose header lacks a field the statement names.
var (
	errBlockTime     = stderrors.New("block time missing or negative")
	errUnknownParent = stderrors.New("parent blockhash unknown to the node")
)

// convertTokens builds the tokens-mode groups, Header then Evidence, and the block's statement. The Evidence group is
// present even when empty, so a store can purge what a failed attempt left in its table at the slot. A Solana
// statement carries no state, so StateCapture gets no group.
func (c *Converter) convertTokens(block *Block) (chains.ConversionResult, error) {
	chain, err := chainID(c.cfg.Chain.Network)
	if err != nil {
		return chains.ConversionResult{}, err
	}
	raw, err := rawHeader(block)
	if err != nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: slot %d header: %w", block.Slot, err)
	}
	mints := make([]string, len(c.cfg.Chain.Tokens))
	for i, t := range c.cfg.Chain.Tokens {
		mints[i] = t.Address
	}
	slices.Sort(mints)
	evidence, claims, err := buildEvidence(block, mints)
	if err != nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: slot %d evidence: %w", block.Slot, err)
	}
	encoded, err := statement.Statement{
		Chain:        chain,
		Number:       block.Slot,
		Hash:         block.Blockhash,
		ParentHash:   block.PreviousBlockhash,
		ParentNumber: block.ParentSlot,
		Timestamp:    uint64(time.Unix(*block.BlockTime, 0).UnixMilli()), //nolint:gosec // rawHeader refuses a negative block time
		Status:       statement.StatusFinalized,
		Extractor:    config.Version,
		Filter:       statement.FilterSolanaToken,
		HeaderHash:   sha256.Sum256(raw),
		Items:        uint64(len(block.Transactions)),
		Claims:       claims,
	}.Encode()
	if err != nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: slot %d statement: %w", block.Slot, err)
	}

	return chains.ConversionResult{
		Groups: []chains.DocumentGroup{
			{
				Collection:      c.collections.Header,
				Docs:            []map[string]any{headerDoc(block, raw)},
				BatchSize:       c.maxDocsPerTxn(),
				BlockNumField:   constants.NumberFieldName,
				BlockHashField:  constants.HashFieldName,
				ParentHashField: ParentHashFieldName,
			},
			{
				Collection:    c.collections.Evidence,
				Docs:          evidence,
				BatchSize:     c.maxDocsPerTxn(),
				BlockNumField: constants.BlockNumberFieldName,
			},
		},
		SignatureCollection: c.collections.BlockAttestation,
		BlockLast:           true,
		Statement:           encoded,
	}, nil
}

// chainID returns the CAIP-2 ID of a Solana network: "solana:" and the first 32 characters of its genesis hash.
func chainID(network string) (string, error) {
	genesis, ok := genesisHashes[network]
	if !ok {
		return "", fmt.Errorf("converter: unsupported solana network %q", network)
	}
	return "solana:" + genesis[:32], nil
}

// rawHeader returns the encoding of the block's header that a statement's header hash commits to. A statement names
// the block's time and its parent's hash, so a block without a block time is refused, and so is one whose parent
// blockhash is the zero hash (11111111111111111111111111111111 in base58), which getBlock returns when the node has
// cleaned up the parent.
func rawHeader(block *Block) ([]byte, error) {
	if block.BlockTime == nil || *block.BlockTime < 0 {
		return nil, errBlockTime
	}
	hash, err := solana.HashFromBase58(block.Blockhash)
	if err != nil {
		return nil, fmt.Errorf("blockhash %q: %w", block.Blockhash, err)
	}
	parentHash, err := solana.HashFromBase58(block.PreviousBlockhash)
	if err != nil {
		return nil, fmt.Errorf("parent blockhash %q: %w", block.PreviousBlockhash, err)
	}
	if parentHash.IsZero() {
		return nil, errUnknownParent
	}
	return codecsolana.EncodeHeader(codecsolana.Header{
		Slot:       block.Slot,
		ParentSlot: block.ParentSlot,
		Hash:       common.Hash(hash),
		ParentHash: common.Hash(parentHash),
		Time:       uint64(*block.BlockTime),
	})
}

// headerDoc builds the Header document. Its timestamp is in milliseconds.
func headerDoc(block *Block, raw []byte) map[string]any {
	return map[string]any{
		constants.NumberFieldName: int64(block.Slot), //nolint:gosec // a slot fits in int64
		constants.HashFieldName:   block.Blockhash,
		ParentNumberFieldName:     int64(block.ParentSlot), //nolint:gosec // a slot fits in int64
		ParentHashFieldName:       block.PreviousBlockhash,
		TimestampFieldName:        time.Unix(*block.BlockTime, 0).UnixMilli(),
		RawFieldName:              hex.EncodeToString(raw),
	}
}

// buildEvidence returns, in mint order, an Evidence document for each mint with records in the block and a statement
// claim for every mint. An Evidence document has no proof: nothing in a Solana block proves its records.
func buildEvidence(block *Block, mints []string) ([]map[string]any, []statement.Claim, error) {
	var docs []map[string]any
	claims := make([]statement.Claim, len(mints))
	for k, mint := range mints {
		records, err := mintRecords(block, mint)
		if err != nil {
			return nil, nil, fmt.Errorf("mint %s: %w", mint, err)
		}
		claims[k] = statement.Claim{Asset: mint, Count: uint64(len(records)), Root: merkle.Root(nil)}
		if len(records) == 0 {
			continue
		}
		encoded, root, err := codecsolana.EncodeRecords(records)
		if err != nil {
			return nil, nil, fmt.Errorf("mint %s records: %w", mint, err)
		}
		claims[k].Root = root
		docs = append(docs, map[string]any{
			constants.BlockNumberFieldName: int64(block.Slot), //nolint:gosec // a slot fits in int64
			constants.BlockHashFieldName:   block.Blockhash,
			AssetFieldName:                 mint,
			RecordsFieldName:               hex.EncodeToString(encoded),
		})
	}
	return docs, claims, nil
}

// mintRecords returns a record for each transaction in the block that succeeded and either has a token balance of mint
// or runs an SPL Token program (TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA) instruction that lists the mint or one of
// those token accounts. A failed transaction moved no tokens. Token-2022 mints are not supported, and Connect refuses
// them: their instructions go to another program, so their records would hold balances without the instructions that
// moved them.
func mintRecords(block *Block, mint string) ([]codecsolana.Record, error) {
	program := solana.TokenProgramID.String()
	var records []codecsolana.Record
	for i := range block.Transactions {
		tx := &block.Transactions[i]
		if tx.Err != "" {
			continue
		}
		accounts, err := mintAccounts(tx, mint)
		if err != nil {
			return nil, fmt.Errorf("transaction %d: %w", i, err)
		}
		named := map[string]bool{mint: true}
		for _, a := range accounts {
			named[solana.PublicKey(a.Address).String()] = true
		}
		instructions, err := tokenInstructions(tx, program, named)
		if err != nil {
			return nil, fmt.Errorf("transaction %d: %w", i, err)
		}
		if len(accounts) == 0 && len(instructions) == 0 {
			continue
		}
		signature, err := solana.SignatureFromBase58(tx.Signature)
		if err != nil {
			return nil, fmt.Errorf("transaction %d signature %q: %w", i, tx.Signature, err)
		}
		records = append(records, codecsolana.Record{
			Index:        uint64(i),
			Signature:    signature,
			Accounts:     accounts,
			Instructions: instructions,
		})
	}
	return records, nil
}

// mintAccounts returns the token accounts of mint in the transaction's token balances, in ascending address order. A
// side of the balances where the account is missing, or holds another mint, counts as 0: the account was opened or
// closed in the transaction.
func mintAccounts(tx *Transaction, mint string) ([]codecsolana.Account, error) {
	keys := committedAccountKeys(tx)
	pre, post := indexTokenBalances(tx.PreTokenBalances), indexTokenBalances(tx.PostTokenBalances)
	var accounts []codecsolana.Account
	for _, index := range unionAccountIndexes(pre, post) {
		before, after := pre[index], post[index]
		if before.Mint != mint && after.Mint != mint {
			continue
		}
		if int(index) >= len(keys) {
			return nil, fmt.Errorf("token balance names account %d of %d", index, len(keys))
		}
		address, err := solana.PublicKeyFromBase58(keys[index])
		if err != nil {
			return nil, fmt.Errorf("account %q: %w", keys[index], err)
		}
		// The owner after the transaction, or before it for an account the transaction closed.
		holder := after
		if after.Mint != mint {
			holder = before
		}
		owner, err := solana.PublicKeyFromBase58(holder.Owner)
		if err != nil {
			return nil, fmt.Errorf("account %s owner %q: %w", keys[index], holder.Owner, err)
		}
		account := codecsolana.Account{Address: address, Owner: owner}
		if account.Before, err = amount(before, mint); err != nil {
			return nil, fmt.Errorf("account %s: %w", keys[index], err)
		}
		if account.After, err = amount(after, mint); err != nil {
			return nil, fmt.Errorf("account %s: %w", keys[index], err)
		}
		accounts = append(accounts, account)
	}
	slices.SortFunc(accounts, func(a, b codecsolana.Account) int { return bytes.Compare(a.Address[:], b.Address[:]) })
	return accounts, nil
}

// amount returns the balance b holds, or 0 when b is not a balance of mint.
func amount(b TokenBalance, mint string) (uint64, error) {
	if b.Mint != mint {
		return 0, nil
	}
	return strconv.ParseUint(b.Amount, 10, 64)
}

// tokenInstructions returns the transaction's instructions to program, top-level and inner, that list one of the
// named accounts, ordered by the top-level instruction and then by when each ran within it.
func tokenInstructions(tx *Transaction, program string, named map[string]bool) ([]codecsolana.Instruction, error) {
	var out []codecsolana.Instruction
	add := func(ix Instruction, outer, inner uint64) error {
		if ix.ProgramID != program || !slices.ContainsFunc(ix.Accounts, func(a string) bool { return named[a] }) {
			return nil
		}
		accounts := make([][32]byte, len(ix.Accounts))
		for i, a := range ix.Accounts {
			key, err := solana.PublicKeyFromBase58(a)
			if err != nil {
				return fmt.Errorf("instruction %d.%d account %q: %w", outer, inner, a, err)
			}
			accounts[i] = key
		}
		data, err := base58.Decode(ix.Data)
		if err != nil {
			return fmt.Errorf("instruction %d.%d data: %w", outer, inner, err)
		}
		out = append(out, codecsolana.Instruction{Outer: outer, Inner: inner, Accounts: accounts, Data: data})
		return nil
	}
	for i, ix := range tx.Instructions {
		if err := add(ix, uint64(i), 0); err != nil {
			return nil, err
		}
	}
	for _, group := range tx.InnerInstructions {
		for k, ix := range group.Instructions {
			if err := add(ix, uint64(group.Index), uint64(k+1)); err != nil {
				return nil, err
			}
		}
	}
	slices.SortFunc(out, func(a, b codecsolana.Instruction) int {
		return cmp.Or(cmp.Compare(a.Outer, b.Outer), cmp.Compare(a.Inner, b.Inner))
	})
	return out, nil
}
