package tron

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/shinzonetwork/shinzo-evidence-codec/merkle"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"
	codectron "github.com/shinzonetwork/shinzo-evidence-codec/tron"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
)

const (
	usdt = "a614f803b6fd780986a42c78ec9c7f77e6ded13c"
	usd1 = "91bed8e784249c91611e61c4585c40e21fd0ace2"
)

// tokensConverter returns a tokens-mode converter that lists USDT and USD1.
func tokensConverter() *Converter {
	cfg := tronTestConfig()
	cfg.Chain.Mode = config.ChainModeTokens
	cfg.Chain.Tokens = []config.Token{{Address: "0x" + usdt}, {Address: usd1}}
	return NewConverter(cfg)
}

// finalBundle is block 88527859 as a tokens-mode fetcher returns it. It has 29 transactions with a USDT log and none with
// a USD1 log.
func finalBundle(t *testing.T) *TokensBundle {
	t.Helper()
	block := loadFinalBlock(t)
	bundle, err := tokensFetcher(fakeFinalClient{block: block.raw, receipts: block.receipts}).fetchFinalBlock(context.Background(), finalBlockNumber)
	require.NoError(t, err)
	return bundle
}

// In tokens mode a block converts to its Header, one Evidence document per listed token with transactions in the block,
// one StateCapture document per reading, and its statement, which claims every listed token in byte order.
func TestConvert_TokenMode(t *testing.T) {
	t.Parallel()
	bundle := finalBundle(t)
	bundle.Readings = testReadings()
	result, err := tokensConverter().Convert(context.Background(), bundle)
	require.NoError(t, err)
	assert.Equal(t, "Tron__Mainnet__BlockAttestation", result.SignatureCollection)
	assert.True(t, result.BlockLast)
	require.Len(t, result.Groups, 3)

	hash := bundle.Header.ID.Hex()
	header := result.Groups[0]
	assert.Equal(t, "Tron__Mainnet__Header", header.Collection)
	assert.Equal(t, []map[string]any{{
		constants.NumberFieldName: int64(finalBlockNumber),
		constants.HashFieldName:   hash,
		ParentHashFieldName:       bundle.Header.ParentID.Hex(),
		TimestampFieldName:        int64(bundle.Header.Time),
		RawFieldName:              hex.EncodeToString(bundle.RawHeader),
	}}, header.Docs)

	evidence := result.Groups[1]
	assert.Equal(t, "Tron__Mainnet__Evidence", evidence.Collection)
	require.Len(t, evidence.Docs, 1)
	doc := evidence.Docs[0]
	assert.Equal(t, usdt, doc[AssetFieldName])
	assert.Equal(t, int64(finalBlockNumber), doc[constants.BlockNumberFieldName])
	assert.Equal(t, hash, doc[constants.BlockHashFieldName])
	records, root, err := codectron.DecodeRecords(decodeHexField(t, doc, RecordsFieldName))
	require.NoError(t, err)
	require.NoError(t, codectron.VerifyRecords(bundle.Header.TransactionsRoot, records, decodeHexField(t, doc, ProofFieldName)))
	assert.Equal(t, usdtLogs(bundle), recordLogs(records))

	captures := result.Groups[2]
	assert.Equal(t, "Tron__Mainnet__StateCapture", captures.Collection)
	require.Len(t, captures.Docs, 2)
	signed := make([]statement.Capture, len(captures.Docs))
	for i, want := range testReadings() {
		doc := captures.Docs[i]
		assert.Equal(t, int64(finalBlockNumber), doc[constants.BlockNumberFieldName])
		assert.Equal(t, hash, doc[constants.BlockHashFieldName])
		assert.Equal(t, want.Asset, doc[AssetFieldName])
		assert.Equal(t, want.Reading.Supply.String(), doc[ValueFieldName])
		encoded := decodeHexField(t, doc, ProofFieldName)
		reading, err := codectron.DecodeReading(encoded)
		require.NoError(t, err)
		assert.Equal(t, want.Reading, reading)
		signed[i] = statement.Capture{Asset: want.Asset, Value: want.Reading.Supply.String(), ProofHash: sha256.Sum256(encoded)}
	}

	st, err := statement.Decode(result.Statement)
	require.NoError(t, err)
	assert.Equal(t, statement.Statement{
		Chain: "tron:728126428", Number: finalBlockNumber, Hash: hash,
		ParentHash: bundle.Header.ParentID.Hex(), ParentNumber: finalBlockNumber - 1, Timestamp: bundle.Header.Time,
		Status: statement.StatusFinalized, Extractor: config.Version, Filter: statement.FilterTronContractLog,
		HeaderHash: sha256.Sum256(bundle.RawHeader), Items: 171,
		Claims:   []statement.Claim{{Asset: usd1, Root: merkle.Root(nil)}, {Asset: usdt, Count: 29, Root: root}},
		Captures: signed,
	}, st)

	// Without readings the StateCapture group is there and empty.
	bundle.Readings = nil
	result, err = tokensConverter().Convert(context.Background(), bundle)
	require.NoError(t, err)
	require.Len(t, result.Groups, 3)
	assert.Empty(t, result.Groups[2].Docs)
}

// usdtLogs lists the USDT logs of a bundle's receipts as "transaction position: log position, data".
func usdtLogs(bundle *TokensBundle) []string {
	var logs []string
	for i, receipt := range bundle.Receipts {
		for position, l := range receipt.Log {
			if l.Address == usdt {
				logs = append(logs, fmt.Sprintf("%d: %d, %s", i, position, l.Data))
			}
		}
	}
	return logs
}

// recordLogs lists the logs of records in the form of usdtLogs.
func recordLogs(records []codectron.Record) []string {
	var logs []string
	for _, r := range records {
		for _, l := range r.Logs {
			logs = append(logs, fmt.Sprintf("%d: %d, %x", r.Index, l.Position, l.Data))
		}
	}
	return logs
}

func TestConvert_TokenMode_Rejects(t *testing.T) {
	t.Parallel()
	log := func(alter func(l *TxLog)) func(t *testing.T) (any, error) {
		return func(t *testing.T) (any, error) {
			t.Helper()
			bundle := finalBundle(t)
			i := slices.IndexFunc(bundle.Receipts, func(r *TransactionInfo) bool { return len(r.Log) > 0 && r.Log[0].Address == usdt })
			alter(&bundle.Receipts[i].Log[0])
			return tokensConverter().Convert(context.Background(), bundle)
		}
	}
	for name, tc := range map[string]struct {
		convert func(t *testing.T) (any, error)
		wantErr error
	}{
		"a topic that is not 32 bytes": {log(func(l *TxLog) { l.Topics[1] = l.Topics[1][2:] }), errMalformedLog},
		"data that is not hex":         {log(func(l *TxLog) { l.Data = "0x" }), errMalformedLog},
		"a full-mode block": {func(*testing.T) (any, error) {
			return tokensConverter().Convert(context.Background(), &BlockBundle{Block: fakeTronBlock(1)})
		}, nil},
		"an unknown network": {func(t *testing.T) (any, error) {
			t.Helper()
			c := tokensConverter()
			c.cfg.Chain.Network = "Devnet"
			return c.Convert(context.Background(), finalBundle(t))
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := tc.convert(t)
			require.Error(t, err)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
		})
	}
}

// A transaction whose contract result is not SUCCESS gets no record, even when the node serves logs for it, a malformed
// one included.
func TestConvert_TokenMode_FailedTransaction(t *testing.T) {
	t.Parallel()
	bundle := finalBundle(t)
	i := slices.IndexFunc(bundle.Receipts, func(r *TransactionInfo) bool { return len(r.Log) > 0 && r.Log[0].Address == usdt })
	bundle.Receipts[i].Log[0].Data = "0x"
	// 0x18 is the tag of contractRet, field 3 of Transaction.Result: 1 is SUCCESS, 2 is REVERT.
	at := bytes.LastIndex(bundle.Transactions[i], []byte{0x18, 0x01})
	bundle.Transactions[i] = slices.Concat(bundle.Transactions[i][:at], []byte{0x18, 0x02}, bundle.Transactions[i][at+2:])
	require.ErrorIs(t, codectron.CheckSucceeded(bundle.Transactions[i]), codectron.ErrFailed)

	result, err := tokensConverter().Convert(context.Background(), bundle)
	require.NoError(t, err)
	st, err := statement.Decode(result.Statement)
	require.NoError(t, err)
	assert.Equal(t, uint64(28), st.Claims[1].Count)
	records, _, err := codectron.DecodeRecords(decodeHexField(t, result.Groups[1].Docs[0], RecordsFieldName))
	require.NoError(t, err)
	assert.False(t, slices.ContainsFunc(records, func(r codectron.Record) bool { return r.Index == uint64(i) }))
}

// The chain ID is the one TIP-474 lists for each network.
func TestChainID(t *testing.T) {
	t.Parallel()
	for network, want := range map[string]string{"Mainnet": "tron:728126428", "Shasta": "tron:2494104990", "Nile": "tron:3448148188"} {
		got, err := chainID(network)
		require.NoError(t, err)
		assert.Equal(t, want, got, network)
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

func TestTokenMode_ReadsTokenTables(t *testing.T) {
	t.Parallel()
	cfg := tronTestConfig()
	cfg.Chain.Mode = config.ChainModeTokens
	c := NewConverter(cfg)
	td := setupTronDefraDB(t, c)
	ctx := context.Background()

	for _, add := range []string{
		fmt.Sprintf(`%s(input: {number: 7, hash: "0x07"})`, c.collections.Header),
		fmt.Sprintf(`%s(input: {number: 9, hash: "0x09"})`, c.collections.Header),
		fmt.Sprintf(`%s(input: {blockNumber: 7, asset: "a614f803b6fd780986a42c78ec9c7f77e6ded13c"})`, c.collections.Evidence),
		fmt.Sprintf(`%s(input: {blockNumber: 7, asset: "a614f803b6fd780986a42c78ec9c7f77e6ded13c"})`, c.collections.StateCapture),
		fmt.Sprintf(`%s(input: {blockNumber: 7})`, c.collections.BlockAttestation),
	} {
		res := td.Node.DB.ExecRequest(ctx, "mutation { add_"+add+" { _docID } }")
		require.Empty(t, res.GQL.Errors)
	}

	lowest, err := c.GetLowestStoredBlockNumber(ctx, td.Node)
	require.NoError(t, err)
	assert.Equal(t, int64(7), lowest)
	highest, err := c.GetHighestStoredBlockNumber(ctx, td.Node)
	require.NoError(t, err)
	assert.Equal(t, int64(9), highest)
	stored, err := c.GetStoredBlockNumbers(ctx, td.Node, 9)
	require.NoError(t, err)
	assert.Equal(t, []int64{9}, stored)

	docIDs, err := c.GetDocIDsByBlockRange(ctx, td.Node, 7, 7)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{c.collections.Header, c.collections.Evidence, c.collections.StateCapture, c.collections.BlockAttestation}, slices.Collect(maps.Keys(docIDs)))
	for name, ids := range docIDs {
		assert.Len(t, ids, 1, name)
	}
}
