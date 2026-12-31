package evm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	codecevm "github.com/shinzonetwork/shinzo-evidence-codec/evm"
	"github.com/shinzonetwork/shinzo-evidence-codec/merkle"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"
	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/utils"
	"github.com/sourcenetwork/defradb/node"
)

// chainPrefixFromConfig derives the collection prefix (e.g. "Ethereum__Mainnet")
// from the chain name and network. It returns config.ErrChainUnset when cfg is
// nil or either field is empty, so no caller gets a prefix it did not configure.
//
// The name and network are already confined to an upper-case letter followed by
// letters and digits by config.ValidateChainNames, which every config load path
// and cmd/build_schema enforce, so the prefix is a valid GraphQL identifier
// fragment without any sanitization here.
func chainPrefixFromConfig(cfg *config.Config) (string, error) {
	if cfg == nil || cfg.Chain.Name == "" || cfg.Chain.Network == "" {
		return "", config.ErrChainUnset
	}
	return fmt.Sprintf("%s__%s", cfg.Chain.Name, cfg.Chain.Network), nil
}

// Converter is the EVM chain-specific knowledge layer. It implements
// chains.Converter by transforming raw block data (BlockBundle) into
// []DocumentGroup, generating the chain schema, and answering progress
// queries against the local DefraDB instance.
//
// Converter never stores a *node.Node — it receives one explicitly on each
// progress-query call, keeping it stateless and testable without a live DB.
//
// Coexistence (Phase C): the original build helpers were moved here from
// pkg/defra/block_handler.go. BlockHandler.Store (Phase D) consumes the
// DocumentGroups produced by this converter. Phase G removes any
// remaining duplicates.
type Converter struct {
	collections *CollectionNames
	cfg         *config.Config

	// chain, tokens and extractor are set in tokens mode. chain is the CAIP-2 chain ID, which decides
	// how a block's time is read. tokens are the listed token addresses as 40 lower-case hex digits,
	// in byte order. extractor is the generator version each statement names.
	chain     string
	tokens    []string
	extractor string
}

// Compile-time guarantee that Converter implements chains.Converter.
var _ chains.Converter = (*Converter)(nil)

// NewConverter creates a Converter for the chain and mode cfg names. It
// returns config.ErrChainUnset when cfg is nil or has no chain name or network,
// and config.ErrInvalidContractAddress for a token address that is not 20 bytes
// of hex.
func NewConverter(cfg *config.Config) (*Converter, error) {
	collections, err := collectionNamesFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	c := &Converter{collections: collections, cfg: cfg}
	if collections.tokenMode() {
		c.chain = fmt.Sprintf("eip155:%d", cfg.Chain.ChainID)
		c.extractor = config.Version
		for _, t := range cfg.Chain.Tokens {
			addr, err := config.ContractAddress(t.Address)
			if err != nil {
				return nil, err
			}
			c.tokens = append(c.tokens, addr)
		}
		slices.Sort(c.tokens)
	}
	return c, nil
}

// Convert implements chains.Converter. It type-asserts rawBlock to *BlockBundle
// and builds DocumentGroups for block, transactions, logs, and access list
// entries. The data maps contain only field values — cross-document link fields
// (_blockID, _transactionID) are NOT set here; BlockHandler.Store resolves them
// via the returned LinkStamper: links derivable from already-recorded state are
// stamped into the docs before each write, and each write's docIDs are
// recorded afterwards to resolve later groups.
//
// Each group is tagged with BatchSize (from config) and BlockNumField (the
// field name holding the block number in each doc map). The signature
// collection name is returned inside the ConversionResult; the signature
// document itself is built later by BlockHandler during signing.
//
// In tokens mode it builds the header and the listed tokens' evidence instead
// (convertTokens).
func (c *Converter) Convert(
	_ context.Context,
	rawBlock any,
) (chains.ConversionResult, error) {
	bundle, ok := rawBlock.(*BlockBundle)
	if !ok {
		return chains.ConversionResult{}, fmt.Errorf("converter: expected *BlockBundle, got %T", rawBlock)
	}
	if bundle == nil || bundle.Block == nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: nil block in bundle")
	}

	blockInt, err := utils.HexToInt(bundle.Block.Number)
	if err != nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: parse block number: %w", err)
	}
	if c.collections.tokenMode() {
		return c.convertTokens(bundle, blockInt)
	}

	blockData := c.buildBlockData(bundle.Block, blockInt)
	txDocs := c.buildTransactionDocs(bundle)
	receiptMap := c.buildReceiptMap(bundle.Receipts)
	logDocs := c.buildLogDocs(bundle.Transactions, receiptMap)
	aleDocs, aleParentRefs := c.buildALEDocs(bundle.Transactions, blockInt)

	defaultBatch := c.maxDocsPerTxn()

	groups := []chains.DocumentGroup{
		{
			Collection:      c.collections.Block,
			Docs:            []map[string]any{blockData},
			BatchSize:       defaultBatch,
			BlockNumField:   constants.NumberFieldName,
			BlockHashField:  constants.HashFieldName,
			ParentHashField: ParentHashFieldName,
		},
	}
	if len(txDocs) > 0 {
		groups = append(groups, chains.DocumentGroup{
			Collection:    c.collections.Transaction,
			Docs:          txDocs,
			BatchSize:     c.txBatchSize(defaultBatch),
			BlockNumField: constants.BlockNumberFieldName,
		})
	}
	if len(logDocs) > 0 {
		groups = append(groups, chains.DocumentGroup{
			Collection:    c.collections.Log,
			Docs:          logDocs,
			BatchSize:     c.logBatchSize(defaultBatch),
			BlockNumField: constants.BlockNumberFieldName,
		})
	}
	if len(aleDocs) > 0 {
		groups = append(groups, chains.DocumentGroup{
			Collection:    c.collections.AccessListEntry,
			Docs:          aleDocs,
			BatchSize:     c.aleBatchSize(defaultBatch),
			BlockNumField: constants.BlockNumberFieldName,
		})
	}

	stamper := newEvmLinkStamper(c.collections, aleParentRefs)

	return chains.ConversionResult{
		Groups:              groups,
		SignatureCollection: c.collections.BlockSignature,
		LinkStamper:         stamper,
	}, nil
}

// convertTokens builds the tokens-mode groups, Header, Evidence and
// StateCapture in that order, and the block's statement. The Evidence and
// StateCapture groups are present even when empty, so a store can purge what a
// failed attempt left in their tables at the height.
func (c *Converter) convertTokens(bundle *BlockBundle, blockInt int64) (chains.ConversionResult, error) {
	if bundle.Block.Header == nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: block %d has no decoded header", blockInt)
	}
	raw, header, timestamp, err := c.readHeader(bundle.Block.Header)
	if err != nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: block %d header: %w", blockInt, err)
	}
	blockHash := header.Hash.Hex()

	defaultBatch := c.maxDocsPerTxn()
	groups := []chains.DocumentGroup{{
		Collection:      c.collections.Header,
		Docs:            []map[string]any{headerDoc(blockInt, raw, header, timestamp)},
		BatchSize:       defaultBatch,
		BlockNumField:   constants.NumberFieldName,
		BlockHashField:  constants.HashFieldName,
		ParentHashField: ParentHashFieldName,
	}}

	evidence, claims, err := c.buildEvidence(bundle, blockInt, blockHash)
	if err != nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: block %d evidence: %w", blockInt, err)
	}
	groups = append(groups,
		chains.DocumentGroup{
			Collection:    c.collections.Evidence,
			Docs:          evidence,
			BatchSize:     defaultBatch,
			BlockNumField: constants.BlockNumberFieldName,
		},
		chains.DocumentGroup{
			Collection:    c.collections.StateCapture,
			Docs:          buildStateCaptureDocs(bundle.StateCaptures, blockInt, blockHash),
			BatchSize:     defaultBatch,
			BlockNumField: constants.BlockNumberFieldName,
		},
	)

	captures := make([]statement.Capture, len(bundle.StateCaptures))
	for i, capture := range bundle.StateCaptures {
		captures[i] = statement.Capture{Asset: capture.Asset, Value: capture.Value.String(), ProofHash: sha256.Sum256(capture.Proof)}
	}
	encoded, err := statement.Statement{
		Chain:        c.chain,
		Number:       header.Number,
		Hash:         blockHash,
		ParentHash:   header.ParentHash.Hex(),
		ParentNumber: header.Number - 1,
		Timestamp:    timestamp,
		Status:       statement.StatusFinalized,
		Extractor:    c.extractor,
		Filter:       statement.FilterContractLog,
		HeaderHash:   sha256.Sum256(raw),
		Items:        uint64(len(bundle.Receipts)),
		Claims:       claims,
		Captures:     captures,
	}.Encode()
	if err != nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: block %d statement: %w", blockInt, err)
	}

	return chains.ConversionResult{
		Groups:              groups,
		SignatureCollection: c.collections.BlockAttestation,
		BlockLast:           true,
		Statement:           encoded,
	}, nil
}

// readHeader returns the RLP-encoded header, the header as the evidence codec
// reads it from those bytes, and the block time in milliseconds as the codec
// reads it for the chain.
func (c *Converter) readHeader(h *ethtypes.Header) ([]byte, codecevm.Header, uint64, error) {
	raw, err := rlp.EncodeToBytes(h)
	if err != nil {
		return nil, codecevm.Header{}, 0, err
	}
	header, err := codecevm.HeaderFromRaw(raw)
	if err != nil {
		return nil, codecevm.Header{}, 0, err
	}
	timestamp, err := codecevm.BlockTime(c.chain, header)
	if err != nil {
		return nil, codecevm.Header{}, 0, err
	}
	return raw, header, timestamp, nil
}

// headerDoc builds the Header document. raw is the RLP-encoded header, so
// keccak256(raw) is hash, and timestamp is in milliseconds.
func headerDoc(blockInt int64, raw []byte, header codecevm.Header, timestamp uint64) map[string]any {
	return map[string]any{
		constants.NumberFieldName: blockInt,
		constants.HashFieldName:   header.Hash.Hex(),
		ParentHashFieldName:       header.ParentHash.Hex(),
		TimestampFieldName:        int64(timestamp), //nolint:gosec // a Unix time in milliseconds
		RawFieldName:              hex.EncodeToString(raw),
	}
}

// buildEvidence returns, in token order, an Evidence document for each listed
// token that emitted a log in the block and a statement claim for every listed
// token. A record's index is its receipt's position in the block, which the
// fetcher's check against the receipts root makes its trie index.
func (c *Converter) buildEvidence(bundle *BlockBundle, blockInt int64, blockHash string) ([]map[string]any, []statement.Claim, error) {
	receipts := gethReceipts(bundle.Receipts)
	transactions := bundle.Block.GethTransactions

	// positions holds, per log address, the positions of the transactions that emitted a log from it.
	positions := make(map[string][]uint64)
	for i, receipt := range receipts {
		for _, l := range receipt.Logs {
			address := hex.EncodeToString(l.Address[:])
			if p := positions[address]; len(p) == 0 || p[len(p)-1] != uint64(i) {
				positions[address] = append(p, uint64(i))
			}
		}
	}

	var docs []map[string]any
	claims := make([]statement.Claim, len(c.tokens))
	for k, token := range c.tokens {
		indices := positions[token]
		claims[k] = statement.Claim{Asset: token, Count: uint64(len(indices)), Root: merkle.Root(nil)}
		if len(indices) == 0 {
			continue
		}
		records := make([]codecevm.Record, len(indices))
		for j, i := range indices {
			records[j] = codecevm.Record{Index: i, Receipt: encodedItem(receipts, i), Transaction: encodedItem(transactions, i)}
		}
		encoded, root, err := codecevm.EncodeRecords(records)
		if err != nil {
			return nil, nil, fmt.Errorf("token %s records: %w", token, err)
		}
		proof, err := codecevm.BuildProof(receipts, transactions, indices)
		if err != nil {
			return nil, nil, fmt.Errorf("token %s proof: %w", token, err)
		}
		claims[k].Root = root
		docs = append(docs, map[string]any{
			constants.BlockNumberFieldName: blockInt,
			constants.BlockHashFieldName:   blockHash,
			AssetFieldName:                 token,
			RecordsFieldName:               hex.EncodeToString(encoded),
			ProofFieldName:                 hex.EncodeToString(proof),
		})
	}
	return docs, claims, nil
}

// buildStateCaptureDocs returns one StateCapture document per capture, with the
// supply in decimal base units.
func buildStateCaptureDocs(captures []StateCapture, blockInt int64, blockHash string) []map[string]any {
	docs := make([]map[string]any, len(captures))
	for i, capture := range captures {
		docs[i] = map[string]any{
			constants.BlockNumberFieldName: blockInt,
			constants.BlockHashFieldName:   blockHash,
			AssetFieldName:                 capture.Asset,
			ValueFieldName:                 capture.Value.String(),
			ProofFieldName:                 hex.EncodeToString(capture.Proof),
		}
	}
	return docs
}

// encodedItem returns the consensus encoding of list's item at index i, which is
// the value the list's trie holds at that index.
func encodedItem(list ethtypes.DerivableList, i uint64) []byte {
	var buf bytes.Buffer
	list.EncodeIndex(int(i), &buf) //nolint:gosec // i is a position in list
	return buf.Bytes()
}

// maxDocsPerTxn returns the configured default batch size for BlockHandler.
func (c *Converter) maxDocsPerTxn() int {
	if c.cfg != nil && c.cfg.Indexer.MaxDocsPerTxn > 0 {
		return c.cfg.Indexer.MaxDocsPerTxn
	}
	return 1000 //nolint:mnd
}

// lowestBlockQueryLimit returns the configured row-window size for the
// lowest-block number query (converter.lowest_block_query_limit).
func (c *Converter) lowestBlockQueryLimit() int {
	if c.cfg != nil && c.cfg.Converter.LowestBlockQueryLimit > 0 {
		return c.cfg.Converter.LowestBlockQueryLimit
	}
	return config.DefaultLowestBlockQueryLimit
}

func (c *Converter) txBatchSize(defaultBatch int) int {
	if c.cfg != nil && c.cfg.Indexer.MaxTxDocsPerBatch > 0 {
		return c.cfg.Indexer.MaxTxDocsPerBatch
	}
	return defaultBatch
}

func (c *Converter) logBatchSize(defaultBatch int) int {
	if c.cfg != nil && c.cfg.Indexer.MaxLogDocsPerBatch > 0 {
		return c.cfg.Indexer.MaxLogDocsPerBatch
	}
	return defaultBatch
}

func (c *Converter) aleBatchSize(defaultBatch int) int {
	if c.cfg != nil && c.cfg.Indexer.MaxALEDocsPerBatch > 0 {
		return c.cfg.Indexer.MaxALEDocsPerBatch
	}
	return defaultBatch
}

// buildTransactionDocs builds data maps for all non-nil transactions in the bundle.
func (c *Converter) buildTransactionDocs(bundle *BlockBundle) []map[string]any {
	var docs []map[string]any
	for _, tx := range bundle.Transactions {
		if tx == nil {
			continue
		}
		docs = append(docs, c.buildTransactionData(tx))
	}
	return docs
}

// buildReceiptMap indexes receipts by transaction hash for log iteration.
func (c *Converter) buildReceiptMap(receipts []*TransactionReceipt) map[string]*TransactionReceipt {
	m := make(map[string]*TransactionReceipt)
	for _, receipt := range receipts {
		if receipt != nil {
			m[receipt.TransactionHash] = receipt
		}
	}
	return m
}

// buildLogDocs builds data maps for all logs found in the receipts.
func (c *Converter) buildLogDocs(txs []*Transaction, receiptMap map[string]*TransactionReceipt) []map[string]any {
	var docs []map[string]any
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		receipt, ok := receiptMap[tx.Hash]
		if !ok || receipt == nil {
			continue
		}
		for i := range receipt.Logs {
			docs = append(docs, c.buildLogData(&receipt.Logs[i]))
		}
	}
	return docs
}

// buildALEDocs builds data maps for all access list entries across transactions.
// It also returns a parallel slice of parent transaction hashes (one per doc)
// used by the LinkStamper to resolve _transactionID links without requiring a
// transactionHash field on the ALE schema.
//
// A transaction may legally repeat an access-list entry: EIP-2930 does not
// require uniqueness and each repeat just costs gas again on-chain. Repeats
// inside one tx carry the same address, block number, storage keys and parent
// tx hash, so they produce content-identical documents, and content-addressed
// docIDs can hold at most one document per unique content — emitting a repeat
// is a statement the store cannot honour and it makes the whole batch's write
// fail with "already exists". Each repeat is therefore dropped here so the
// emitted set is exactly the store's writable document set. The RPC/fetch
// layer keeps chain-data fidelity intact; this is the correct seam because
// Transaction.AccessList is consumed nowhere else.
func (c *Converter) buildALEDocs(txs []*Transaction, blockInt int64) ([]map[string]any, []string) {
	var docs []map[string]any
	var parentRefs []string
	seen := make(map[string]struct{})
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		for i := range tx.AccessList {
			ale := &tx.AccessList[i]
			key := aleDocKey(tx.Hash, ale)
			if _, dup := seen[key]; dup {
				logger.Sugar.Debugf("converter: block %d: dropping repeated access-list entry for %s in tx %s; its document is content-identical to one already emitted",
					blockInt, ale.Address, tx.Hash)
				continue
			}
			seen[key] = struct{}{}
			docs = append(docs, c.buildALEData(ale, blockInt))
			parentRefs = append(parentRefs, tx.Hash)
		}
	}
	return docs, parentRefs
}

// aleDocKey builds the identity of an access-list entry document within one
// Convert call: parent tx hash, address, and storage keys joined in chain
// order. The tx hash is load-bearing — the same address and keys brought by
// two different transactions resolve to different _transactionID links and
// therefore different content-addressed docIDs, so both must be kept; repeats
// across blocks never collide either, since the block number is part of the
// document content. Storage-key order is preserved because document content
// is order-sensitive, and the separators cannot occur in hex input so the
// components stay unambiguous.
func aleDocKey(txHash string, ale *AccessListEntry) string {
	return txHash + "|" + ale.Address + "|" + strings.Join(ale.StorageKeys, ",")
}

// GetSchema implements chains.Converter. It delegates to the schema loader,
// which concatenates embedded .graphql files and swaps the chain prefix.
func (c *Converter) GetSchema() (string, error) {
	return c.collections.MergedSDL()
}

// GetCollections implements chains.Converter.
func (c *Converter) GetCollections() []string {
	return c.collections.AllCollections()
}

// Collections implements chains.Converter.
func (c *Converter) Collections() chains.Collections {
	return c.collections
}

// GetHighestStoredBlockNumber implements chains.Converter. The shared
// block-number query keeps the tip query at a single row (corruption at the
// highest block indicates a writer bug, not purge residue).
func (c *Converter) GetHighestStoredBlockNumber(ctx context.Context, n *node.Node) (int64, error) {
	return chains.QueryBlockNumber(ctx, n, c.collections.BlockCollection(), constants.NumberFieldName, "DESC", "GetHighestStoredBlockNumber", chains.HighestBlockQueryLimit)
}

// GetLowestStoredBlockNumber implements chains.Converter.
func (c *Converter) GetLowestStoredBlockNumber(ctx context.Context, n *node.Node) (int64, error) {
	return chains.QueryBlockNumber(ctx, n, c.collections.BlockCollection(), constants.NumberFieldName, "ASC", "GetLowestStoredBlockNumber", c.lowestBlockQueryLimit())
}

// GetStoredBlockNumbers implements chains.Converter.
func (c *Converter) GetStoredBlockNumbers(ctx context.Context, n *node.Node, from int64) ([]int64, error) {
	return chains.QueryStoredBlockNumbers(ctx, n, c.collections.BlockCollection(), constants.NumberFieldName, from)
}

// GetDocIDsByBlockRange implements chains.Converter. It returns document IDs
// for every relevant collection whose block-number field falls in [from, to]
// inclusive. SnapshotSignature is excluded; BlockSignature is included.
func (c *Converter) GetDocIDsByBlockRange(ctx context.Context, n *node.Node, from, to int64) (map[string][]string, error) {
	result := make(map[string][]string)
	for _, col := range c.BlockRangeCollections() {
		docIDs, err := chains.QueryCollectionDocIDs(ctx, n, col.Name, col.Field, from, to)
		if err != nil {
			return nil, fmt.Errorf("query docIDs for %s: %w", col.Name, err)
		}
		if len(docIDs) > 0 {
			result[col.Name] = docIDs
		}
	}
	return result, nil
}

// BlockRangeCollections implements chains.Converter.
func (c *Converter) BlockRangeCollections() []chains.BlockRangeCollection {
	cols := []chains.BlockRangeCollection{
		{Name: c.collections.Block, Field: constants.NumberFieldName},
		{Name: c.collections.Transaction, Field: constants.BlockNumberFieldName},
		{Name: c.collections.Log, Field: constants.BlockNumberFieldName},
		{Name: c.collections.AccessListEntry, Field: constants.BlockNumberFieldName},
	}
	if c.collections.tokenMode() {
		cols = []chains.BlockRangeCollection{
			{Name: c.collections.Header, Field: constants.NumberFieldName},
			{Name: c.collections.Evidence, Field: constants.BlockNumberFieldName},
			{Name: c.collections.StateCapture, Field: constants.BlockNumberFieldName},
		}
	}
	cols = append(cols, chains.BlockRangeCollection{Name: c.collections.BlockSignatureCollection(), Field: constants.BlockNumberFieldName})
	return cols
}

// --- Build helpers (data maps only; Document creation deferred to BlockHandler.Store) ---

// buildBlockData builds the data map for a block document.
func (c *Converter) buildBlockData(block *Block, blockInt int64) map[string]any {
	return map[string]any{
		constants.HashFieldName:   block.Hash,
		constants.NumberFieldName: blockInt,
		TimestampFieldName:        block.Timestamp,
		ParentHashFieldName:       block.ParentHash,
		DifficultyFieldName:       block.Difficulty,
		"totalDifficulty":         block.TotalDifficulty,
		GasUsedFieldName:          block.GasUsed,
		GasLimitFieldName:         block.GasLimit,
		"baseFeePerGas":           block.BaseFeePerGas,
		NonceFieldName:            block.Nonce,
		MinerFieldName:            block.Miner,
		"size":                    block.Size,
		StateRootFieldName:        block.StateRoot,
		Sha3UnclesFieldName:       block.Sha3Uncles,
		TransactionsRootFieldName: block.TransactionsRoot,
		ReceiptsRootFieldName:     block.ReceiptsRoot,
		LogsBloomFieldName:        block.LogsBloom,
		ExtraDataFieldName:        block.ExtraData,
		MixHashFieldName:          block.MixHash,
		"uncles":                  block.Uncles,
	}
}

// buildTransactionData builds the data map for a transaction document.
// Link fields (_blockID) are NOT set here; BlockHandler.Store resolves them
// after AddDocument assigns the block's persistent docID.
func (c *Converter) buildTransactionData(tx *Transaction) map[string]any {
	txBlockNum, _ := strconv.ParseInt(tx.BlockNumber, 10, 64)
	return map[string]any{
		constants.HashFieldName:        tx.Hash,
		constants.BlockNumberFieldName: txBlockNum,
		constants.BlockHashFieldName:   tx.BlockHash,
		TransactionIndexFieldName:      tx.TransactionIndex,
		"from":                         tx.From,
		"to":                           tx.To,
		"value":                        tx.Value,
		"gas":                          tx.Gas,
		"gasPrice":                     tx.GasPrice,
		"maxFeePerGas":                 tx.MaxFeePerGas,
		"maxPriorityFeePerGas":         tx.MaxPriorityFeePerGas,
		"input":                        tx.Input,
		NonceFieldName:                 tx.Nonce,
		TypeFieldName:                  tx.Type,
		"chainId":                      tx.ChainID,
		"v":                            tx.V,
		"r":                            tx.R,
		"s":                            tx.S,
		"yParity":                      tx.YParity,
		GasUsedFieldName:               tx.GasUsed,
		CumulativeGasUsedFieldName:     tx.CumulativeGasUsed,
		EffectiveGasPriceFieldName:     tx.EffectiveGasPrice,
		StatusFieldName:                tx.Status,
	}
}

// buildLogData builds the data map for a log document.
// Link fields (_blockID, _transactionID) are NOT set here; BlockHandler.Store
// resolves them after AddDocument assigns the block and tx docIDs.
func (c *Converter) buildLogData(logEntry *Log) map[string]any {
	logBlockNum, _ := utils.HexToInt(logEntry.BlockNumber)
	return map[string]any{
		AddressFieldName:               logEntry.Address,
		"topics":                       logEntry.Topics,
		"data":                         logEntry.Data,
		constants.BlockNumberFieldName: logBlockNum,
		TransactionHashFieldName:       logEntry.TransactionHash,
		TransactionIndexFieldName:      logEntry.TransactionIndex,
		constants.BlockHashFieldName:   logEntry.BlockHash,
		"logIndex":                     logEntry.LogIndex,
		"removed":                      fmt.Sprintf("%v", logEntry.Removed),
	}
}

// buildALEData builds the data map for an access list entry document.
// Link fields (_transactionID) are NOT set here; the LinkStamper resolves
// them after AddDocument assigns the tx docID, using the parent refs
// parallel array passed to newEvmLinkStamper.
func (c *Converter) buildALEData(ale *AccessListEntry, blockNumber int64) map[string]any {
	return map[string]any{
		AddressFieldName:               ale.Address,
		constants.BlockNumberFieldName: blockNumber,
		StorageKeysFieldName:           ale.StorageKeys,
	}
}
