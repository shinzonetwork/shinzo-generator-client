package tron

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shinzonetwork/shinzo-evidence-codec/merkle"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"
	codectron "github.com/shinzonetwork/shinzo-evidence-codec/tron"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
)

// errMalformedLog is returned for a log whose topics or data are not hex, or
// whose topics are not 32 bytes.
var errMalformedLog = errors.New("malformed log")

// convertTokens builds the tokens-mode groups, Header, Evidence and
// StateCapture in that order, and the block's statement. The Evidence and
// StateCapture groups are present even when empty, so a store can purge what a
// failed attempt left in their tables at the height.
func (c *Converter) convertTokens(bundle *TokensBundle) (chains.ConversionResult, error) {
	header := bundle.Header
	chain, err := chainID(c.cfg.Chain.Network)
	if err != nil {
		return chains.ConversionResult{}, err
	}
	tokens, err := tokenAddresses(c.cfg.Chain.Tokens)
	if err != nil {
		return chains.ConversionResult{}, err
	}
	evidence, claims, err := buildEvidence(bundle, tokens)
	if err != nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: block %d evidence: %w", header.Number, err)
	}
	captureDocs, captures, err := buildCaptures(bundle)
	if err != nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: block %d readings: %w", header.Number, err)
	}
	encoded, err := statement.Statement{
		Chain:        chain,
		Number:       header.Number,
		Hash:         header.ID.Hex(),
		ParentHash:   header.ParentID.Hex(),
		ParentNumber: header.Number - 1,
		Timestamp:    header.Time,
		Status:       statement.StatusFinalized,
		Extractor:    config.Version,
		Filter:       statement.FilterTronContractLog,
		HeaderHash:   sha256.Sum256(bundle.RawHeader),
		Items:        uint64(len(bundle.Transactions)),
		Claims:       claims,
		Captures:     captures,
	}.Encode()
	if err != nil {
		return chains.ConversionResult{}, fmt.Errorf("converter: block %d statement: %w", header.Number, err)
	}

	return chains.ConversionResult{
		Groups: []chains.DocumentGroup{
			{
				Collection:      c.collections.Header,
				Docs:            []map[string]any{headerDoc(bundle)},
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
			{
				Collection:    c.collections.StateCapture,
				Docs:          captureDocs,
				BatchSize:     c.maxDocsPerTxn(),
				BlockNumField: constants.BlockNumberFieldName,
			},
		},
		SignatureCollection: c.collections.BlockAttestation,
		BlockLast:           true,
		Statement:           encoded,
	}, nil
}

// chainID returns the CAIP-2 ID of a Tron network. Its reference is the last 4
// bytes of the genesis block ID in decimal.
func chainID(network string) (string, error) {
	genesis, ok := genesisBlockIDs[network]
	if !ok {
		return "", fmt.Errorf("converter: unsupported tron network %q", network) //nolint:err113
	}
	reference, err := strconv.ParseUint(genesis[len(genesis)-8:], 16, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("tron:%d", reference), nil
}

// tokenAddresses returns the listed tokens' addresses as 40 lower-case hex
// digits, in byte order, the form and order a statement names them in.
func tokenAddresses(tokens []config.Token) ([]string, error) {
	addresses := make([]string, len(tokens))
	for i, t := range tokens {
		address, err := config.ContractAddress(t.Address)
		if err != nil {
			return nil, err
		}
		addresses[i] = address
	}
	slices.Sort(addresses)
	return addresses, nil
}

// headerDoc builds the Header document. Its timestamp is in milliseconds.
func headerDoc(bundle *TokensBundle) map[string]any {
	return map[string]any{
		constants.NumberFieldName: int64(bundle.Header.Number), //nolint:gosec // a block height fits in int64
		constants.HashFieldName:   bundle.Header.ID.Hex(),
		ParentHashFieldName:       bundle.Header.ParentID.Hex(),
		TimestampFieldName:        int64(bundle.Header.Time), //nolint:gosec // a Unix time in milliseconds
		RawFieldName:              hex.EncodeToString(bundle.RawHeader),
	}
}

// buildEvidence returns, in token order, an Evidence document for each token
// that emitted a log in the block and a statement claim for every token.
func buildEvidence(bundle *TokensBundle, tokens []string) ([]map[string]any, []statement.Claim, error) {
	var docs []map[string]any
	claims := make([]statement.Claim, len(tokens))
	for k, token := range tokens {
		records, indices, err := tokenRecords(bundle, token)
		if err != nil {
			return nil, nil, fmt.Errorf("token %s: %w", token, err)
		}
		claims[k] = statement.Claim{Asset: token, Count: uint64(len(records)), Root: merkle.Root(nil)}
		if len(records) == 0 {
			continue
		}
		encoded, root, err := codectron.EncodeRecords(records)
		if err != nil {
			return nil, nil, fmt.Errorf("token %s records: %w", token, err)
		}
		proof, err := codectron.BuildProof(bundle.Transactions, indices)
		if err != nil {
			return nil, nil, fmt.Errorf("token %s proof: %w", token, err)
		}
		claims[k].Root = root
		docs = append(docs, map[string]any{
			constants.BlockNumberFieldName: int64(bundle.Header.Number), //nolint:gosec // a block height fits in int64
			constants.BlockHashFieldName:   bundle.Header.ID.Hex(),
			AssetFieldName:                 token,
			RecordsFieldName:               hex.EncodeToString(encoded),
			ProofFieldName:                 hex.EncodeToString(proof),
		})
	}
	return docs, claims, nil
}

// buildCaptures returns a StateCapture document and a statement capture for
// each of the bundle's readings.
func buildCaptures(bundle *TokensBundle) ([]map[string]any, []statement.Capture, error) {
	var docs []map[string]any
	var captures []statement.Capture
	for _, r := range bundle.Readings {
		encoded, err := r.Reading.Encode()
		if err != nil {
			return nil, nil, fmt.Errorf("token %s: %w", r.Asset, err)
		}
		captures = append(captures, statement.Capture{Asset: r.Asset, Value: r.Reading.Supply.String(), ProofHash: sha256.Sum256(encoded)})
		docs = append(docs, map[string]any{
			constants.BlockNumberFieldName: int64(bundle.Header.Number), //nolint:gosec // a block height fits in int64
			constants.BlockHashFieldName:   bundle.Header.ID.Hex(),
			AssetFieldName:                 r.Asset,
			ValueFieldName:                 r.Reading.Supply.String(),
			ProofFieldName:                 hex.EncodeToString(encoded),
		})
	}
	return docs, captures, nil
}

// tokenRecords returns the records of the transactions that emitted a log from
// token, and their positions in the block. A failed transaction gets no record
// and its logs are not decoded: it moved no tokens, and the verifier refuses a
// record of one.
func tokenRecords(bundle *TokensBundle, token string) (records []codectron.Record, indices []uint64, err error) {
	fromToken := func(l TxLog) bool { return strings.EqualFold(l.Address, token) }
	for i, receipt := range bundle.Receipts {
		if !slices.ContainsFunc(receipt.Log, fromToken) {
			continue
		}
		err := codectron.CheckSucceeded(bundle.Transactions[i])
		if errors.Is(err, codectron.ErrFailed) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("transaction %d: %w", i, err)
		}
		var logs []codectron.Log
		for position, l := range receipt.Log {
			if !fromToken(l) {
				continue
			}
			decoded, err := decodeLog(l)
			if err != nil {
				return nil, nil, fmt.Errorf("transaction %d log %d: %w", i, position, err)
			}
			decoded.Position = uint64(position)
			logs = append(logs, decoded)
		}
		id, err := codectron.TransactionID(bundle.Transactions[i])
		if err != nil {
			return nil, nil, fmt.Errorf("transaction %d: %w", i, err)
		}
		records = append(records, codectron.Record{Index: uint64(i), ID: id, Logs: logs})
		indices = append(indices, uint64(i))
	}
	return records, indices, nil
}

// decodeLog decodes a log's topics and data from the hex the wallet API serves.
func decodeLog(l TxLog) (codectron.Log, error) {
	decoded := codectron.Log{Topics: make([]common.Hash, len(l.Topics))}
	for i, topic := range l.Topics {
		b, err := hex.DecodeString(topic)
		if err != nil || len(b) != common.HashLength {
			return codectron.Log{}, fmt.Errorf("%w: topic %q", errMalformedLog, topic)
		}
		decoded.Topics[i] = common.Hash(b)
	}
	var err error
	if decoded.Data, err = hex.DecodeString(l.Data); err != nil {
		return codectron.Log{}, fmt.Errorf("%w: data: %w", errMalformedLog, err)
	}
	return decoded, nil
}
