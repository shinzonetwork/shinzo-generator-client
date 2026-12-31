package solana

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	solana "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/base58"
	"github.com/shinzonetwork/shinzo-evidence-codec/merkle"
	codecsolana "github.com/shinzonetwork/shinzo-evidence-codec/solana"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
)

const usdtMint = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"

// tokensConverter returns a tokens-mode converter that lists USDT and the mint pubkeyOf(2).
func tokensConverter() *Converter {
	cfg := testConfig()
	cfg.Chain.Mode = config.ChainModeTokens
	cfg.Chain.Tokens = []config.Token{{Address: usdtMint}, {Address: pubkeyOf(2)}}
	return NewConverter(cfg)
}

// pubkeyOf returns the base58 key whose 32 bytes are all b.
func pubkeyOf(b byte) string {
	return solana.PublicKeyFromBytes(bytes.Repeat([]byte{b}, 32)).String()
}

// decodeKeys decodes base58 keys.
func decodeKeys(t *testing.T, encoded ...string) [][32]byte {
	t.Helper()
	out := make([][32]byte, len(encoded))
	for i, k := range encoded {
		out[i] = solana.MustPublicKeyFromBase58(k)
	}
	return out
}

// signatureOf returns the base58 signature whose 64 bytes are all b.
func signatureOf(b byte) string {
	return solana.SignatureFromBytes(bytes.Repeat([]byte{b}, 64)).String()
}

// tokensBlock returns slot 110, whose parent is slot 107, with these transactions:
//
//	0: a USDT transfer from account 9 to account 4, which it opens, run by another program (key 30), then a second one
//	   run directly; the other program also moves the mint pubkeyOf(2) between accounts 20 and 21
//	1: a failed USDT transfer
//	2: closing USDT account 7, emptied before
//	3: SetAuthority on the USDT mint, with no token balances
//	4: a transfer of the mint pubkeyOf(2) only
func tokensBlock() *Block {
	program, other := solana.TokenProgramID.String(), pubkeyOf(30)
	transferChecked := base58.Encode([]byte{12, 40, 0, 0, 0, 0, 0, 0, 0, 6})
	balance := func(index uint16, mint, owner, amount string) TokenBalance {
		return TokenBalance{AccountIndex: index, Mint: mint, Owner: owner, Amount: amount}
	}
	blockTime := int64(1_766_000_000)
	return &Block{
		Slot:              110,
		ParentSlot:        107,
		Blockhash:         pubkeyOf(100),
		PreviousBlockhash: pubkeyOf(107),
		BlockTime:         &blockTime,
		Transactions: []Transaction{
			{
				Signature:   signatureOf(1),
				AccountKeys: []string{pubkeyOf(9), pubkeyOf(4), pubkeyOf(5), pubkeyOf(20), pubkeyOf(21)},
				Instructions: []Instruction{
					{ProgramID: other, Accounts: []string{pubkeyOf(9), pubkeyOf(4), pubkeyOf(5)}, Data: "1"},
					{ProgramID: program, Accounts: []string{pubkeyOf(9), pubkeyOf(4), pubkeyOf(5)}, Data: base58.Encode([]byte{3, 10, 0, 0, 0, 0, 0, 0, 0})},
				},
				InnerInstructions: []InnerInstructionGroup{{Index: 0, Instructions: []Instruction{
					{ProgramID: program, Accounts: []string{pubkeyOf(20), pubkeyOf(2), pubkeyOf(21), pubkeyOf(5)}, Data: transferChecked},
					{ProgramID: program, Accounts: []string{pubkeyOf(9), usdtMint, pubkeyOf(4), pubkeyOf(5)}, Data: transferChecked},
				}}},
				PreTokenBalances: []TokenBalance{
					balance(0, usdtMint, pubkeyOf(5), "100"),
					balance(3, pubkeyOf(2), pubkeyOf(5), "7"),
				},
				PostTokenBalances: []TokenBalance{
					balance(0, usdtMint, pubkeyOf(5), "60"),
					balance(1, usdtMint, pubkeyOf(6), "40"),
					balance(3, pubkeyOf(2), pubkeyOf(5), "0"),
					balance(4, pubkeyOf(2), pubkeyOf(6), "7"),
				},
			},
			{
				Signature:         signatureOf(2),
				Err:               `{"InstructionError":[0,{"Custom":1}]}`,
				AccountKeys:       []string{pubkeyOf(9), pubkeyOf(4), pubkeyOf(5)},
				Instructions:      []Instruction{{ProgramID: program, Accounts: []string{pubkeyOf(9), usdtMint, pubkeyOf(4), pubkeyOf(5)}, Data: transferChecked}},
				PreTokenBalances:  []TokenBalance{balance(0, usdtMint, pubkeyOf(5), "60")},
				PostTokenBalances: []TokenBalance{balance(0, usdtMint, pubkeyOf(5), "60")},
			},
			{
				Signature:        signatureOf(3),
				AccountKeys:      []string{pubkeyOf(7), pubkeyOf(8)},
				Instructions:     []Instruction{{ProgramID: program, Accounts: []string{pubkeyOf(7), pubkeyOf(8), pubkeyOf(8)}, Data: base58.Encode([]byte{9})}},
				PreTokenBalances: []TokenBalance{balance(0, usdtMint, pubkeyOf(8), "0")},
			},
			{
				Signature:    signatureOf(4),
				AccountKeys:  []string{pubkeyOf(11)},
				Instructions: []Instruction{{ProgramID: program, Accounts: []string{usdtMint, pubkeyOf(11)}, Data: base58.Encode([]byte{6, 1, 0})}},
			},
			{
				Signature:         signatureOf(5),
				AccountKeys:       []string{pubkeyOf(20), pubkeyOf(21), pubkeyOf(5)},
				Instructions:      []Instruction{{ProgramID: program, Accounts: []string{pubkeyOf(20), pubkeyOf(2), pubkeyOf(21), pubkeyOf(5)}, Data: transferChecked}},
				PreTokenBalances:  []TokenBalance{balance(0, pubkeyOf(2), pubkeyOf(5), "7")},
				PostTokenBalances: []TokenBalance{balance(0, pubkeyOf(2), pubkeyOf(5), "0"), balance(1, pubkeyOf(2), pubkeyOf(5), "7")},
			},
		},
	}
}

// In tokens mode a block converts to its Header, one Evidence document per listed mint with transactions in the block,
// and its statement, which claims every listed mint in string order and names the block's parent slot.
func TestConvert_TokenMode(t *testing.T) {
	t.Parallel()
	block := tokensBlock()
	result, err := tokensConverter().Convert(context.Background(), block)
	require.NoError(t, err)
	assert.Equal(t, "Solana__Mainnet__BlockAttestation", result.SignatureCollection)
	assert.True(t, result.BlockLast)
	require.Len(t, result.Groups, 2)

	raw, err := codecsolana.EncodeHeader(codecsolana.Header{
		Slot: 110, ParentSlot: 107, Hash: common.Hash(decodeKeys(t, pubkeyOf(100))[0]), ParentHash: common.Hash(decodeKeys(t, pubkeyOf(107))[0]),
		Time: 1_766_000_000,
	})
	require.NoError(t, err)
	header := result.Groups[0]
	assert.Equal(t, "Solana__Mainnet__Header", header.Collection)
	assert.Equal(t, []map[string]any{{
		constants.NumberFieldName: int64(110),
		constants.HashFieldName:   pubkeyOf(100),
		ParentNumberFieldName:     int64(107),
		ParentHashFieldName:       pubkeyOf(107),
		TimestampFieldName:        int64(1_766_000_000_000),
		RawFieldName:              hex.EncodeToString(raw),
	}}, header.Docs)

	transferChecked := []byte{12, 40, 0, 0, 0, 0, 0, 0, 0, 6}
	want := []codecsolana.Record{
		{
			Index:     0,
			Signature: solana.MustSignatureFromBase58(signatureOf(1)),
			Accounts: []codecsolana.Account{
				{Address: decodeKeys(t, pubkeyOf(4))[0], Owner: decodeKeys(t, pubkeyOf(6))[0], After: 40},
				{Address: decodeKeys(t, pubkeyOf(9))[0], Owner: decodeKeys(t, pubkeyOf(5))[0], Before: 100, After: 60},
			},
			Instructions: []codecsolana.Instruction{
				{Outer: 0, Inner: 2, Accounts: decodeKeys(t, pubkeyOf(9), usdtMint, pubkeyOf(4), pubkeyOf(5)), Data: transferChecked},
				{Outer: 1, Accounts: decodeKeys(t, pubkeyOf(9), pubkeyOf(4), pubkeyOf(5)), Data: []byte{3, 10, 0, 0, 0, 0, 0, 0, 0}},
			},
		},
		{
			Index:        2,
			Signature:    solana.MustSignatureFromBase58(signatureOf(3)),
			Accounts:     []codecsolana.Account{{Address: decodeKeys(t, pubkeyOf(7))[0], Owner: decodeKeys(t, pubkeyOf(8))[0]}},
			Instructions: []codecsolana.Instruction{{Accounts: decodeKeys(t, pubkeyOf(7), pubkeyOf(8), pubkeyOf(8)), Data: []byte{9}}},
		},
		{
			Index:        3,
			Signature:    solana.MustSignatureFromBase58(signatureOf(4)),
			Accounts:     []codecsolana.Account{},
			Instructions: []codecsolana.Instruction{{Accounts: decodeKeys(t, usdtMint, pubkeyOf(11)), Data: []byte{6, 1, 0}}},
		},
	}
	evidence := result.Groups[1]
	assert.Equal(t, "Solana__Mainnet__Evidence", evidence.Collection)
	require.Len(t, evidence.Docs, 2)
	doc := evidence.Docs[1]
	assert.Equal(t, int64(110), doc[constants.BlockNumberFieldName])
	assert.Equal(t, pubkeyOf(100), doc[constants.BlockHashFieldName])
	assert.Equal(t, usdtMint, doc[AssetFieldName])
	assert.NotContains(t, doc, "proof")
	records, root, err := codecsolana.DecodeRecords(decodeHexField(t, doc, RecordsFieldName))
	require.NoError(t, err)
	assert.Equal(t, want, records)

	st, err := statement.Decode(result.Statement)
	require.NoError(t, err)
	assert.Equal(t, statement.Statement{
		Chain: "solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp", Number: 110, Hash: pubkeyOf(100),
		ParentHash: pubkeyOf(107), ParentNumber: 107, Timestamp: 1_766_000_000_000,
		Status: statement.StatusFinalized, Extractor: config.Version, Filter: statement.FilterSolanaToken,
		HeaderHash: sha256.Sum256(raw), Items: 5,
		Claims: []statement.Claim{
			{Asset: pubkeyOf(2), Count: 2, Root: claimRoot(t, evidence.Docs[0])},
			{Asset: usdtMint, Count: 3, Root: root},
		},
	}, st)
	assert.Less(t, pubkeyOf(2), usdtMint, "claims are in string order")
}

// claimRoot returns the root of an Evidence document's records.
func claimRoot(t *testing.T, doc map[string]any) [32]byte {
	t.Helper()
	_, root, err := codecsolana.DecodeRecords(decodeHexField(t, doc, RecordsFieldName))
	require.NoError(t, err)
	return root
}

// A listed mint with no transactions in the block is claimed with a count of 0 and the empty root, and gets no Evidence
// document.
func TestConvert_TokenMode_NoRecords(t *testing.T) {
	t.Parallel()
	block := tokensBlock()
	block.Transactions = block.Transactions[1:2]
	result, err := tokensConverter().Convert(context.Background(), block)
	require.NoError(t, err)
	assert.Empty(t, result.Groups[1].Docs)
	st, err := statement.Decode(result.Statement)
	require.NoError(t, err)
	assert.Equal(t, []statement.Claim{{Asset: pubkeyOf(2), Root: merkle.Root(nil)}, {Asset: usdtMint, Root: merkle.Root(nil)}}, st.Claims)
}

// A block is refused when its header or a token balance cannot be encoded, or its network has no chain ID.
func TestConvert_TokenMode_Rejects(t *testing.T) {
	t.Parallel()
	negative := int64(-1)
	for name, tc := range map[string]struct {
		alter   func(c *Converter, b *Block)
		wantErr error
	}{
		"no block time":                  {func(_ *Converter, b *Block) { b.BlockTime = nil }, errBlockTime},
		"a negative block time":          {func(_ *Converter, b *Block) { b.BlockTime = &negative }, errBlockTime},
		"a parent the node cleaned up":   {func(_ *Converter, b *Block) { b.PreviousBlockhash = solana.Hash{}.String() }, errUnknownParent},
		"a token amount that is not u64": {func(_ *Converter, b *Block) { b.Transactions[0].PostTokenBalances[0].Amount = "-1" }, nil},
		"a token balance with no owner":  {func(_ *Converter, b *Block) { b.Transactions[0].PostTokenBalances[1].Owner = "" }, nil},
		"an unknown network":             {func(c *Converter, _ *Block) { c.cfg.Chain.Network = "Localnet" }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, block := tokensConverter(), tokensBlock()
			tc.alter(c, block)
			_, err := c.Convert(context.Background(), block)
			require.Error(t, err)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
		})
	}
}

// decodeHexField returns the bytes of a document's Blob field, stored as hex.
func decodeHexField(t *testing.T, doc map[string]any, field string) []byte {
	t.Helper()
	value, ok := doc[field].(string)
	require.True(t, ok, field)
	b, err := hex.DecodeString(value)
	require.NoError(t, err, field)
	return b
}

// In tokens mode the progress queries read Header, Evidence and BlockAttestation, and the stored slots include those a
// stored header shows were skipped.
func TestTokenMode_ReadsTokenTables(t *testing.T) {
	t.Parallel()
	c := tokensConverter()
	sdl, err := c.GetSchema()
	require.NoError(t, err)
	td := testutils.SetupTestDefraDBWithSchema(t, sdl)
	ctx := context.Background()

	for _, add := range []string{
		fmt.Sprintf(`%s(input: {number: 100, parentNumber: 99, hash: "a"})`, c.collections.Header),
		fmt.Sprintf(`%s(input: {number: 104, parentNumber: 101, hash: "b"})`, c.collections.Header),
		fmt.Sprintf(`%s(input: {number: 105, parentNumber: 104, hash: "c"})`, c.collections.Header),
		fmt.Sprintf(`%s(input: {blockNumber: 104, asset: %q})`, c.collections.Evidence, usdtMint),
		fmt.Sprintf(`%s(input: {blockNumber: 104})`, c.collections.BlockAttestation),
	} {
		res := td.Node.DB.ExecRequest(ctx, "mutation { add_"+add+" { _docID } }")
		require.Empty(t, res.GQL.Errors)
	}

	lowest, err := c.GetLowestStoredBlockNumber(ctx, td.Node)
	require.NoError(t, err)
	assert.Equal(t, int64(100), lowest)
	highest, err := c.GetHighestStoredBlockNumber(ctx, td.Node)
	require.NoError(t, err)
	assert.Equal(t, int64(105), highest)

	// Slot 101 holds the parent of block 104 but is not stored, so it is not listed. Slots 102 and 103 were skipped.
	for from, want := range map[int64][]int64{
		0:   {100, 102, 103, 104, 105},
		103: {103, 104, 105},
		106: nil,
	} {
		stored, err := c.GetStoredBlockNumbers(ctx, td.Node, from)
		require.NoError(t, err)
		assert.Equal(t, want, stored, "from %d", from)
	}

	docIDs, err := c.GetDocIDsByBlockRange(ctx, td.Node, 104, 104)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{c.collections.Header, c.collections.Evidence, c.collections.BlockAttestation}, slices.Collect(maps.Keys(docIDs)))
	for name, ids := range docIDs {
		assert.Len(t, ids, 1, name)
	}
}
