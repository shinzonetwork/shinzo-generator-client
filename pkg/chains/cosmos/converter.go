package cosmos

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/sourcenetwork/defradb/node"
)

// Cosmos document field names not shared with constants.
const (
	transactionHashFieldName  = "transactionHash"
	transactionIndexFieldName = "transactionIndex"
	ethereumTxHashFieldName   = "ethereumTxHash"

	// ethereumTxEventType is the event the EVM module emits for each
	// MsgEthereumTx; its ethereumTxHash attribute is the EVM transaction hash.
	ethereumTxEventType     = "ethereum_tx"
	ethereumTxHashAttribute = "ethereumTxHash"

	// Event phases: emitted by a transaction, or by the block itself
	// (FinalizeBlock on CometBFT v0.38+, BeginBlock/EndBlock on v0.37).
	eventPhaseTx       = "tx"
	eventPhaseFinalize = "finalize_block"
	eventPhaseBegin    = "begin_block"
	eventPhaseEnd      = "end_block"

	// defaultMaxDocsPerTxn mirrors the EVM converter's fallback.
	defaultMaxDocsPerTxn = 1000
)

// Converter implements chains.Converter for cosmos-evm chains. The EVM chain
// family's converter (resolved through the chains registry) builds the Block
// and EVM groups; this converter appends the CosmosTransaction,
// CosmosMessage and CosmosEvent groups for the same block and links them to
// the shared Block doc.
type Converter struct {
	evm  chains.Converter
	cols *CollectionNames
	cfg  *config.Config
}

// Compile-time guarantee that Converter implements chains.Converter.
var _ chains.Converter = (*Converter)(nil)

// NewConverter creates a Converter around the EVM chain family's converter,
// built from evmFactories, so the collection prefix is derived exactly as for
// an EVM chain. The EVM family is injected (cmd/block_poster/cosmos wires
// evm.Factories()) so this package depends only on the chains interfaces.
func NewConverter(cfg *config.Config, evmFactories chains.ChainFactories) (*Converter, error) {
	evmConverter, err := evmFactories.Converter(evmConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("cosmos converter: EVM converter: %w", err)
	}
	return &Converter{
		evm:  evmConverter,
		cols: NewCollectionNames(evmConverter.Collections()),
		cfg:  cfg,
	}, nil
}

// evmConfig returns a shallow copy of cfg that selects the EVM chain family,
// used to build the EVM half of a cosmos-evm block.
func evmConfig(cfg *config.Config) *config.Config {
	evmCfg := config.Config{}
	if cfg != nil {
		evmCfg = *cfg
	}
	evmCfg.Chain.Adapter = config.DefaultChainAdapter
	return &evmCfg
}

// Convert implements chains.Converter. rawBlock must be a *Bundle whose EVM
// and Cosmos views describe the same block (same height and hash).
func (c *Converter) Convert(ctx context.Context, rawBlock any) (chains.ConversionResult, error) {
	bundle, ok := rawBlock.(*Bundle)
	if !ok {
		return chains.ConversionResult{}, fmt.Errorf("cosmos converter: expected *Bundle, got %T", rawBlock)
	}
	if bundle == nil || bundle.EVM == nil || bundle.Cosmos == nil {
		return chains.ConversionResult{}, fmt.Errorf("cosmos converter: incomplete bundle")
	}

	result, err := c.evm.Convert(ctx, bundle.EVM)
	if err != nil {
		return chains.ConversionResult{}, err
	}
	if err := checkSameBlock(result, bundle.Cosmos); err != nil {
		return chains.ConversionResult{}, err
	}

	block := bundle.Cosmos
	txDocs, msgDocs, eventDocs := c.buildDocs(block)
	batch := c.maxDocsPerTxn()
	for _, g := range []struct {
		collection string
		docs       []map[string]any
	}{
		{c.cols.CosmosTransaction, txDocs},
		{c.cols.CosmosMessage, msgDocs},
		{c.cols.CosmosEvent, eventDocs},
	} {
		if len(g.docs) == 0 {
			continue
		}
		result.Groups = append(result.Groups, chains.DocumentGroup{
			Collection:    g.collection,
			Docs:          g.docs,
			BatchSize:     batch,
			BlockNumField: constants.BlockNumberFieldName,
		})
	}
	result.LinkStamper = newLinkStamper(result.LinkStamper, c.cols)
	return result, nil
}

// checkSameBlock guards against joining two different blocks, e.g. when the
// EVM and Cosmos endpoints point at nodes on different forks. It reads the
// EVM side from the converted Block doc, which BlockHandler.Store requires to
// be the first group.
func checkSameBlock(result chains.ConversionResult, cosmos *Block) error {
	if len(result.Groups) == 0 || len(result.Groups[0].Docs) == 0 {
		return fmt.Errorf("cosmos converter: EVM conversion produced no block doc") //nolint:err113
	}
	blockGroup := result.Groups[0]
	blockDoc := blockGroup.Docs[0]
	evmHeight, err := toInt64(blockDoc[blockGroup.BlockNumField])
	if err != nil {
		return fmt.Errorf("cosmos converter: EVM block number: %w", err)
	}
	if evmHeight != cosmos.Height {
		return fmt.Errorf("cosmos converter: EVM block %d joined with Cosmos block %d", evmHeight, cosmos.Height) //nolint:err113
	}
	evmHash, _ := blockDoc[blockGroup.BlockHashField].(string)
	if !strings.EqualFold(evmHash, cosmos.Hash) {
		return fmt.Errorf("cosmos converter: block %d hash mismatch: EVM %s, Cosmos %s", //nolint:err113
			evmHeight, evmHash, cosmos.Hash)
	}
	return nil
}

// toInt64 reads a block number stored as an integer or decimal string.
func toInt64(v any) (int64, error) {
	switch n := v.(type) {
	case int64:
		return n, nil
	case int:
		return int64(n), nil
	case string:
		return strconv.ParseInt(n, 10, 64)
	default:
		return 0, fmt.Errorf("unexpected type %T", v) //nolint:err113
	}
}

// buildDocs builds the data maps for the block's Cosmos transactions,
// messages and events. Link fields are stamped later by the linkStamper.
func (c *Converter) buildDocs(block *Block) (txDocs, msgDocs, eventDocs []map[string]any) {
	for i := range block.Transactions {
		tx := &block.Transactions[i]
		txDoc := map[string]any{
			constants.HashFieldName:        tx.Hash,
			constants.BlockHashFieldName:   block.Hash,
			constants.BlockNumberFieldName: block.Height,
			transactionIndexFieldName:      tx.Index,
			"code":                         int64(tx.Code),
			"codespace":                    tx.Codespace,
			"gasWanted":                    tx.GasWanted,
			"gasUsed":                      tx.GasUsed,
			"memo":                         tx.Memo,
			"fee":                          tx.Fee,
			"messageCount":                 len(tx.Messages),
		}
		if ethHash := ethereumTxHash(tx); ethHash != "" {
			txDoc[ethereumTxHashFieldName] = ethHash
		}
		txDocs = append(txDocs, txDoc)
		for _, msg := range tx.Messages {
			msgDocs = append(msgDocs, map[string]any{
				constants.BlockNumberFieldName: block.Height,
				transactionHashFieldName:       tx.Hash,
				transactionIndexFieldName:      tx.Index,
				"messageIndex":                 msg.Index,
				"typeUrl":                      msg.TypeURL,
				"body":                         msg.Body,
			})
		}
		for _, ev := range tx.Events {
			doc := eventDoc(block.Height, eventPhaseTx, ev)
			doc[transactionHashFieldName] = tx.Hash
			doc[transactionIndexFieldName] = tx.Index
			eventDocs = append(eventDocs, doc)
		}
	}
	for _, ev := range block.BeginEvents {
		eventDocs = append(eventDocs, eventDoc(block.Height, eventPhaseBegin, ev))
	}
	for _, ev := range block.EndEvents {
		eventDocs = append(eventDocs, eventDoc(block.Height, eventPhaseEnd, ev))
	}
	for _, ev := range block.FinalizeEvents {
		eventDocs = append(eventDocs, eventDoc(block.Height, eventPhaseFinalize, ev))
	}
	return txDocs, msgDocs, eventDocs
}

// ethereumTxHash returns the hash of the EVM transaction a Cosmos transaction
// wraps (lowercase 0x hex), read from its ethereum_tx events, or "" for a
// native Cosmos transaction. The ante handler and the message handler each
// emit an ethereum_tx event for the same hash. A wrapper carrying several
// MsgEthereumTx is linked to its first EVM transaction only.
func ethereumTxHash(tx *Transaction) string {
	var hashes []string
	for _, ev := range tx.Events {
		if ev.Type != ethereumTxEventType {
			continue
		}
		var attrs []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal([]byte(ev.Attributes), &attrs); err != nil {
			continue
		}
		for _, a := range attrs {
			if a.Key != ethereumTxHashAttribute || a.Value == "" {
				continue
			}
			h := strings.ToLower(a.Value)
			if !slices.Contains(hashes, h) {
				hashes = append(hashes, h)
			}
		}
	}
	if len(hashes) == 0 {
		return ""
	}
	if len(hashes) > 1 {
		logger.Sugar.Debugf("cosmos tx %s wraps %d EVM transactions; linking the first (%s)", tx.Hash, len(hashes), hashes[0])
	}
	return hashes[0]
}

func eventDoc(height int64, phase string, ev Event) map[string]any {
	return map[string]any{
		constants.BlockNumberFieldName: height,
		"phase":                        phase,
		"eventIndex":                   ev.Index,
		"type":                         ev.Type,
		"attributes":                   ev.Attributes,
	}
}

func (c *Converter) maxDocsPerTxn() int {
	if c.cfg != nil && c.cfg.Indexer.MaxDocsPerTxn > 0 {
		return c.cfg.Indexer.MaxDocsPerTxn
	}
	return defaultMaxDocsPerTxn
}

// GetSchema implements chains.Converter.
func (c *Converter) GetSchema() (string, error) {
	files, err := c.cols.CollectionFiles()
	if err != nil {
		return "", err
	}
	return chains.MergeSDL(files), nil
}

// GetCollections implements chains.Converter.
func (c *Converter) GetCollections() []string {
	return c.cols.AllCollections()
}

// Collections implements chains.Converter.
func (c *Converter) Collections() chains.Collections {
	return c.cols
}

// GetHighestStoredBlockNumber implements chains.Converter. The Block
// collection is shared with the EVM converter.
func (c *Converter) GetHighestStoredBlockNumber(ctx context.Context, n *node.Node) (int64, error) {
	return c.evm.GetHighestStoredBlockNumber(ctx, n)
}

// GetLowestStoredBlockNumber implements chains.Converter.
func (c *Converter) GetLowestStoredBlockNumber(ctx context.Context, n *node.Node) (int64, error) {
	return c.evm.GetLowestStoredBlockNumber(ctx, n)
}

// GetStoredBlockNumbers implements chains.Converter. The Block collection is
// shared with the EVM converter.
func (c *Converter) GetStoredBlockNumbers(ctx context.Context, n *node.Node, from int64) ([]int64, error) {
	return c.evm.GetStoredBlockNumbers(ctx, n, from)
}

// GetDocIDsByBlockRange implements chains.Converter: the EVM collections'
// docIDs plus the Cosmos collections' docIDs in [from, to].
func (c *Converter) GetDocIDsByBlockRange(ctx context.Context, n *node.Node, from, to int64) (map[string][]string, error) {
	result, err := c.evm.GetDocIDsByBlockRange(ctx, n, from, to)
	if err != nil {
		return nil, err
	}
	for _, col := range c.cols.cosmosCollections() {
		docIDs, err := queryDocIDsByBlockRange(ctx, n, col, from, to)
		if err != nil {
			return nil, fmt.Errorf("query docIDs for %s: %w", col, err)
		}
		if len(docIDs) > 0 {
			result[col] = docIDs
		}
	}
	return result, nil
}

// BlockRangeCollections implements chains.Converter: the EVM collections plus
// the Cosmos ones, which all carry blockNumber.
func (c *Converter) BlockRangeCollections() []chains.BlockRangeCollection {
	cols := c.evm.BlockRangeCollections()
	for _, name := range c.cols.cosmosCollections() {
		cols = append(cols, chains.BlockRangeCollection{Name: name, Field: constants.BlockNumberFieldName})
	}
	return cols
}

// queryDocIDsByBlockRange returns the docIDs of colName whose blockNumber is
// in [from, to], querying in chunks of heights to keep result sets bounded.
func queryDocIDsByBlockRange(ctx context.Context, n *node.Node, colName string, from, to int64) ([]string, error) {
	const chunkSize = 100
	var docIDs []string
	for chunkStart := from; chunkStart <= to; chunkStart += chunkSize {
		chunkEnd := min(chunkStart+chunkSize-1, to)
		query := fmt.Sprintf(`query { %s(filter: {%s: {_geq: %d, _leq: %d}}) { _docID } }`,
			colName, constants.BlockNumberFieldName, chunkStart, chunkEnd)
		result := n.DB.ExecRequest(ctx, query)
		if len(result.GQL.Errors) > 0 {
			return nil, fmt.Errorf("query %s [%d-%d]: %w", colName, chunkStart, chunkEnd, result.GQL.Errors[0])
		}
		data, ok := result.GQL.Data.(map[string]any)
		if !ok {
			continue
		}
		var rows []map[string]any
		switch typed := data[colName].(type) {
		case []map[string]any:
			rows = typed
		case []any:
			for _, r := range typed {
				if m, ok := r.(map[string]any); ok {
					rows = append(rows, m)
				}
			}
		}
		for _, row := range rows {
			if id, ok := row["_docID"].(string); ok && id != "" {
				docIDs = append(docIDs, id)
			}
		}
	}
	return docIDs, nil
}
