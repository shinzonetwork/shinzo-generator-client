package evm

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
)

// The raw wire layer: everything between the node's JSON-RPC bytes and the
// package's stored representation. Tolerant mirrors of the block and receipt
// responses (eth_getBlockByNumber, eth_getTransactionReceipt,
// eth_getBlockReceipts) decode in one unmarshal pass each, then one
// normalization pass converts hex quantities to the decimal and int
// conventions the stored documents use.
//
// Every value the node computed (hash, from, type, yParity) is read from the
// response and never rederived. Unknown envelope types pass through with no
// error: an indexer needs field passthrough, not envelope semantics, and
// unknown fields are ignored by construction. Tolerance is about unknown
// envelope types, not broken responses: malformed JSON and missing identity
// fields are hard errors.
//
// The conversion is exposed as a package-level helper so the default
// adapter delegates here and any future registered adapter reuses it
// instead of duplicating it.

// rawQuantity decodes a wire QUANTITY tolerantly. hexutil.Uint64 rejects
// zero-padded hex, but real headers carry the nonce as fixed-width
// 0x0000000000000000 and some clients pad other quantities, so the raw
// mirrors parse the digits themselves: hex or decimal, any width. Absent
// (and null) stays a zero value without error.
type rawQuantity uint64

func (v *rawQuantity) UnmarshalJSON(input []byte) error {
	text := strings.TrimSpace(strings.Trim(strings.TrimSpace(string(input)), `"`))
	if text == "" || text == jsonNull {
		return nil
	}
	digits := text
	base := 10
	if strings.HasPrefix(digits, "0x") || strings.HasPrefix(digits, "0X") {
		base = 16
		digits = digits[2:]
	}
	parsed, err := strconv.ParseUint(digits, base, 64)
	if err != nil {
		return fmt.Errorf("invalid hex quantity %q: %w", text, err)
	}
	*v = rawQuantity(parsed)
	return nil
}

// rawBig decodes a wire quantity of unbounded size tolerantly, the same way
// rawQuantity does for uint64: hex or decimal digits of any width (hexutil.Big
// rejects zero-padded hex, but some clients pad values such as signature r/s),
// with an optional minus sign. Absent (and null) keeps the zero value.
type rawBig struct {
	value *big.Int
}

func (v *rawBig) UnmarshalJSON(input []byte) error {
	text := strings.TrimSpace(strings.Trim(strings.TrimSpace(string(input)), `"`))
	if text == "" || text == jsonNull {
		return nil
	}
	digits := text
	base := 10
	negative := strings.HasPrefix(digits, "-")
	if negative {
		digits = digits[1:]
	}
	if strings.HasPrefix(digits, "0x") || strings.HasPrefix(digits, "0X") {
		base = 16
		digits = digits[2:]
	}
	parsed, ok := new(big.Int).SetString(digits, base)
	if !ok {
		return fmt.Errorf("invalid hex quantity %q", text)
	}
	if negative {
		parsed.Neg(parsed)
	}
	v.value = parsed
	return nil
}

// String renders the value in decimal, the converted number format. A field
// the wire carries as null renders as the big.Int zero.
func (v *rawBig) String() string {
	if v == nil || v.value == nil {
		return "0"
	}
	return v.value.String()
}

// rawBlockObject mirrors the eth_getBlockByNumber response tolerantly.
// Pointer fields distinguish "absent" from zero so a chain that omits a
// field (Bor's totalDifficulty, modern Ethereum's totalDifficulty) stores
// an empty string instead of a fabricated zero.
type rawBlockObject struct {
	Hash             *common.Hash      `json:"hash"`
	Number           *rawBig           `json:"number"`
	Timestamp        *rawQuantity      `json:"timestamp"`
	ParentHash       *common.Hash      `json:"parentHash"`
	Difficulty       *rawBig           `json:"difficulty"`
	TotalDifficulty  *rawBig           `json:"totalDifficulty"`
	GasUsed          *rawQuantity      `json:"gasUsed"`
	GasLimit         *rawQuantity      `json:"gasLimit"`
	BaseFeePerGas    *rawBig           `json:"baseFeePerGas"`
	Nonce            *rawQuantity      `json:"nonce"`
	Miner            *common.Address   `json:"miner"`
	Size             *rawQuantity      `json:"size"`
	StateRoot        *common.Hash      `json:"stateRoot"`
	Sha3Uncles       *common.Hash      `json:"sha3Uncles"`
	TransactionsRoot *common.Hash      `json:"transactionsRoot"`
	ReceiptsRoot     *common.Hash      `json:"receiptsRoot"`
	LogsBloom        *hexutil.Bytes    `json:"logsBloom"`
	ExtraData        *hexutil.Bytes    `json:"extraData"`
	MixHash          *common.Hash      `json:"mixHash"`
	Uncles           []common.Hash     `json:"uncles"`
	Transactions     []json.RawMessage `json:"transactions"`
}

// rawAccessListEntry mirrors one EIP-2930 access-list entry of a raw tx object.
type rawAccessListEntry struct {
	Address     string   `json:"address"`
	StorageKeys []string `json:"storageKeys"`
}

// rawTxObject mirrors one transaction of the raw block response tolerantly.
// Identity fields (hash, from) stay strings so a missing or malformed value
// can be rejected explicitly; yParity is a quantity stored as a decimal,
// like v and the other numeric fields.
type rawTxObject struct {
	Hash                 string               `json:"hash"`
	Type                 *rawQuantity         `json:"type"`
	From                 string               `json:"from"`
	To                   *common.Address      `json:"to"`
	Value                *rawBig              `json:"value"`
	Gas                  *rawQuantity         `json:"gas"`
	GasPrice             *rawBig              `json:"gasPrice"`
	MaxFeePerGas         *rawBig              `json:"maxFeePerGas"`
	MaxPriorityFeePerGas *rawBig              `json:"maxPriorityFeePerGas"`
	Input                *hexutil.Bytes       `json:"input"`
	Nonce                *rawQuantity         `json:"nonce"`
	ChainID              *rawBig              `json:"chainId"`
	AccessList           []rawAccessListEntry `json:"accessList"`
	V                    *rawBig              `json:"v"`
	R                    *rawBig              `json:"r"`
	S                    *rawBig              `json:"s"`
	YParity              *rawQuantity         `json:"yParity"`
}

// rawReceiptObject mirrors an eth_getTransactionReceipt / eth_getBlockReceipts
// response object tolerantly. Pointer fields distinguish "absent" from zero,
// and the post-state root is hex-decoded so only a non-empty value reads as
// pre-Byzantium success: go-ethereum marshals the field without omitempty, so
// a post-Byzantium receipt arrives with "root":"0x" (getReceiptStatus's
// semantic, gated on length). The transaction hash is the one field that is
// not optional: it is the receipt's identity, and a receipt without it is
// refused (see convertRawReceipt).
type rawReceiptObject struct {
	TransactionHash   *common.Hash      `json:"transactionHash"`
	TransactionIndex  *rawQuantity      `json:"transactionIndex"`
	BlockHash         *common.Hash      `json:"blockHash"`
	BlockNumber       *rawQuantity      `json:"blockNumber"`
	CumulativeGasUsed *rawQuantity      `json:"cumulativeGasUsed"`
	GasUsed           *rawQuantity      `json:"gasUsed"`
	EffectiveGasPrice *rawBig           `json:"effectiveGasPrice"`
	ContractAddress   *common.Address   `json:"contractAddress"`
	Status            *rawQuantity      `json:"status"`
	Root              hexutil.Bytes     `json:"root"`
	Logs              []json.RawMessage `json:"logs"`
}

// rawLogObject mirrors one log of a raw receipt response tolerantly.
type rawLogObject struct {
	Address          *common.Address `json:"address"`
	Topics           []common.Hash   `json:"topics"`
	Data             *hexutil.Bytes  `json:"data"`
	BlockNumber      *rawQuantity    `json:"blockNumber"`
	TransactionHash  *common.Hash    `json:"transactionHash"`
	TransactionIndex *rawQuantity    `json:"transactionIndex"`
	BlockHash        *common.Hash    `json:"blockHash"`
	LogIndex         *rawQuantity    `json:"logIndex"`
	Removed          bool            `json:"removed"`
}

// ConvertRawBlock converts a raw eth_getBlockByNumber response (full txs)
// into the package's Block type. One unmarshal pass covers the header and
// the transaction array bounds; each transaction object is then unmarshaled
// once and its raw JSON released, so the same bytes are never parsed twice
// and no raw JSON is retained alongside the decoded form.
func ConvertRawBlock(rawBlock json.RawMessage) (*Block, error) {
	var raw rawBlockObject
	if err := json.Unmarshal(rawBlock, &raw); err != nil {
		return nil, fmt.Errorf("failed to decode raw block: %w", err)
	}
	if raw.Number == nil {
		return nil, fmt.Errorf("raw block header has no number")
	}
	if raw.Hash == nil {
		return nil, fmt.Errorf("raw block header has no hash")
	}

	block := &Block{
		Hash:             raw.Hash.Hex(),
		Number:           raw.Number.String(),
		Timestamp:        uint64OrEmpty(raw.Timestamp),
		ParentHash:       hashOrEmpty(raw.ParentHash),
		Difficulty:       bigOrEmpty(raw.Difficulty),
		TotalDifficulty:  bigOrEmpty(raw.TotalDifficulty),
		GasUsed:          uint64OrEmpty(raw.GasUsed),
		GasLimit:         uint64OrEmpty(raw.GasLimit),
		BaseFeePerGas:    bigOrEmpty(raw.BaseFeePerGas),
		Nonce:            uint64OrEmpty(raw.Nonce),
		Miner:            addressOrZero(raw.Miner),
		Size:             uint64OrEmpty(raw.Size),
		StateRoot:        hashOrEmpty(raw.StateRoot),
		Sha3Uncles:       hashOrEmpty(raw.Sha3Uncles),
		TransactionsRoot: hashOrEmpty(raw.TransactionsRoot),
		ReceiptsRoot:     hashOrEmpty(raw.ReceiptsRoot),
		LogsBloom:        bytesOrEmpty(raw.LogsBloom),
		ExtraData:        bytesOrEmpty(raw.ExtraData),
		MixHash:          hashOrEmpty(raw.MixHash),
		Uncles:           hashesOrEmpty(raw.Uncles),
		Transactions:     make([]Transaction, 0, len(raw.Transactions)),
	}

	for i, rawTx := range raw.Transactions {
		tx, err := convertRawTransaction(rawTx, block.Hash, block.Number, i)
		if err != nil {
			return nil, err
		}
		block.Transactions = append(block.Transactions, *tx)
	}

	return block, nil
}

// convertRawTransaction converts one raw tx object. Identity fields are the
// node's own values and are mandatory: hash, from. Unknown envelope types
// pass through carrying whatever the wire provides.
func convertRawTransaction(rawTx json.RawMessage, blockHash, blockNumber string, index int) (*Transaction, error) {
	var raw rawTxObject
	if err := json.Unmarshal(rawTx, &raw); err != nil {
		return nil, fmt.Errorf("raw transaction %d: failed to decode: %w", index, err)
	}

	rawTxHash, err := normalizeBlockHash(raw.Hash)
	if err != nil {
		return nil, fmt.Errorf("raw transaction %d: missing or malformed hash: %w", index, err)
	}
	txHash := rawTxHash.Hex()
	from, err := normalizeAddress(raw.From)
	if err != nil {
		return nil, fmt.Errorf("raw transaction %s (%d): missing or malformed from: %w", txHash, index, err)
	}

	txType := "0"
	if raw.Type != nil {
		txType = fmt.Sprintf("%d", uint64(*raw.Type))
	}

	return &Transaction{
		Hash:                 txHash,
		BlockHash:            blockHash,
		BlockNumber:          blockNumber,
		From:                 from,
		To:                   addressOrEmpty(raw.To),
		Value:                bigOrEmpty(raw.Value),
		Gas:                  uint64OrEmpty(raw.Gas),
		GasPrice:             txGasPrice(&raw),
		MaxFeePerGas:         bigOrEmpty(raw.MaxFeePerGas),
		MaxPriorityFeePerGas: bigOrEmpty(raw.MaxPriorityFeePerGas),
		Input:                inputOrEmptyHex(raw.Input),
		Nonce:                uint64OrEmpty(raw.Nonce),
		TransactionIndex:     index,
		Type:                 txType,
		ChainID:              bigOrEmpty(raw.ChainID),
		AccessList:           accessList(raw.AccessList),
		V:                    bigOrEmpty(raw.V),
		R:                    bigOrEmpty(raw.R),
		S:                    bigOrEmpty(raw.S),
		YParity:              uint64OrEmpty(raw.YParity),
		// Signed payloads carry no execution outcome, so status defaults to
		// true; the fetcher's receipt merge overwrites it with the executed
		// result.
		Status: true,
	}, nil
}

// txGasPrice is the one fee rule. A tx that carries a gasPrice field
// stores it as served: the signed price on legacy txs, the node's effective
// price min(maxFeePerGas, maxPriorityFeePerGas + baseFee) on 0x2/0x3/0x4,
// so mined dynamic-fee rows no longer store the typed pipeline's fee cap.
// Without a gasPrice, types 0x2/0x3 fall back to maxFeePerGas; unknown
// types stay empty where the raw tx omits the fee fields.
// effectiveGasPrice from the receipt merge is the authoritative fee value.
func txGasPrice(raw *rawTxObject) string {
	if raw.GasPrice != nil {
		return raw.GasPrice.String()
	}
	if raw.Type != nil && (*raw.Type == ethtypesDynamicFeeTxType || *raw.Type == ethtypesBlobTxType) && raw.MaxFeePerGas != nil {
		return raw.MaxFeePerGas.String()
	}
	return ""
}

// The two standard tx types the fee rule covers. Mirrored here as plain
// constants so the passthrough conversion needs no go-ethereum tx types.
const (
	ethtypesDynamicFeeTxType = 2
	ethtypesBlobTxType       = 3

	// jsonNull is the JSON null literal a node sends for a missing block or
	// receipt; the raw fetchers compare the raw result bytes against it.
	jsonNull = "null"
)

// convertRawReceipt unmarshals one raw receipt response object and applies
// the normalization pass, producing today's exact stored formats. The
// transaction hash is mandatory: the receipt merge keys on it, so a receipt
// without one can never be matched to its transaction and the fetch would
// keep the success default instead of the execution outcome.
func convertRawReceipt(raw json.RawMessage) (*TransactionReceipt, error) {
	var rawReceipt rawReceiptObject
	if err := json.Unmarshal(raw, &rawReceipt); err != nil {
		return nil, fmt.Errorf("failed to decode raw receipt: %w", err)
	}
	// go-ethereum marshals an unset hash as the zero value rather than an
	// absent field, so both shapes mean "unidentified" and are refused.
	if rawReceipt.TransactionHash == nil || *rawReceipt.TransactionHash == (common.Hash{}) {
		return nil, fmt.Errorf("raw receipt has no transaction hash")
	}

	logs := make([]Log, 0, len(rawReceipt.Logs))
	for i, rawLog := range rawReceipt.Logs {
		log, err := convertRawLog(rawLog)
		if err != nil {
			return nil, fmt.Errorf("failed to decode receipt log %d: %w", i, err)
		}
		logs = append(logs, *log)
	}

	receipt := &TransactionReceipt{
		TransactionHash:   hashOrEmpty(rawReceipt.TransactionHash),
		TransactionIndex:  uint64OrEmpty(rawReceipt.TransactionIndex),
		BlockHash:         hashOrEmpty(rawReceipt.BlockHash),
		BlockNumber:       uint64OrEmpty(rawReceipt.BlockNumber),
		CumulativeGasUsed: uint64OrEmpty(rawReceipt.CumulativeGasUsed),
		GasUsed:           uint64OrEmpty(rawReceipt.GasUsed),
		EffectiveGasPrice: bigOrEmpty(rawReceipt.EffectiveGasPrice),
		ContractAddress:   receiptContractAddress(rawReceipt.ContractAddress),
		Logs:              logs,
		Status:            receiptStatus(rawReceipt.Status, rawReceipt.Root),
	}
	inheritLogFieldsFromReceipt(receipt)
	return receipt, nil
}

// zeroHashHex is the all-zero hash in the converted convention.
var zeroHashHex = common.Hash{}.Hex() //nolint:gochecknoglobals // immutable constant value

// inheritLogFieldsFromReceipt fills a log's block number, block hash and
// transaction hash from its receipt when the node left them absent or zero.
// A log belongs to its receipt's transaction and block by definition, so the
// receipt is authoritative for these fields. Some nodes build logs by hand
// and leave them unset: cosmos-evm precompile logs (ShinzoHub) carry
// blockNumber 0x0. Where the node reports them correctly this is a no-op. A
// zero value is never real for these fields, but the log's transactionIndex
// and logIndex can legitimately be 0, so those are kept as the node sent them.
func inheritLogFieldsFromReceipt(receipt *TransactionReceipt) {
	for i := range receipt.Logs {
		log := &receipt.Logs[i]
		if (log.BlockNumber == "" || log.BlockNumber == "0") && receipt.BlockNumber != "" {
			log.BlockNumber = receipt.BlockNumber
		}
		if (log.BlockHash == "" || log.BlockHash == zeroHashHex) && receipt.BlockHash != "" {
			log.BlockHash = receipt.BlockHash
		}
		if (log.TransactionHash == "" || log.TransactionHash == zeroHashHex) && receipt.TransactionHash != "" {
			log.TransactionHash = receipt.TransactionHash
		}
	}
}

// convertRawLog converts one raw log object into today's stored conventions:
// checksummed address, lowercase 0x topics and hashes, bare-hex data (no 0x
// prefix), decimal block number, and int indices.
func convertRawLog(rawLog json.RawMessage) (*Log, error) {
	var raw rawLogObject
	if err := json.Unmarshal(rawLog, &raw); err != nil {
		return nil, err
	}

	topics := make([]string, len(raw.Topics))
	for i, topic := range raw.Topics {
		topics[i] = topic.Hex()
	}

	log := &Log{
		Topics:  topics,
		Data:    bytesOrEmpty(raw.Data),
		Removed: raw.Removed,
	}
	if raw.Address != nil {
		log.Address = raw.Address.Hex()
	}
	if raw.BlockNumber != nil {
		log.BlockNumber = uint64OrEmpty(raw.BlockNumber)
	}
	if raw.TransactionHash != nil {
		log.TransactionHash = raw.TransactionHash.Hex()
	}
	if raw.TransactionIndex != nil {
		log.TransactionIndex = int(uint64(*raw.TransactionIndex)) //nolint:gosec // indices are bounded by block gas limits
	}
	if raw.BlockHash != nil {
		log.BlockHash = raw.BlockHash.Hex()
	}
	if raw.LogIndex != nil {
		log.LogIndex = int(uint64(*raw.LogIndex)) //nolint:gosec // indices are bounded by block gas limits
	}
	return log, nil
}

// receiptStatusSuccess is the wire's success status value: the quantity
// "0x1" decodes to it, and the converted format renders it as "1".
const receiptStatusSuccess = 1

// receiptStatus maps the receipt's execution outcome to the converted
// decimal "1"/"0" format. A pre-Byzantium receipt carries a non-empty
// post-state root instead of a status field and is indexed as successful,
// matching how explorers report pre-Byzantium transactions. go-ethereum
// marshals the root field without omitempty, so a post-Byzantium receipt
// arrives with "root":"0x": that is empty and falls through to the status
// check, which comes second, the way getReceiptStatus ordered it.
func receiptStatus(status *rawQuantity, root hexutil.Bytes) string {
	if len(root) > 0 {
		return "1"
	}
	if status != nil && *status == receiptStatusSuccess {
		return "1"
	}
	return "0"
}

// receiptContractAddress renders the receipt's contract address in the
// converted convention: absent or zero stays empty, else checksummed hex.
func receiptContractAddress(address *common.Address) string {
	if address == nil || *address == (common.Address{}) {
		return ""
	}
	return address.Hex()
}

// attachBlockConsensus decodes the raw block response into ethtypes.Header
// and ethtypes.Transactions and attaches them to block as Header and
// GethTransactions. This is the assembly the typed pipeline performed, minus
// the second RPC: the same bytes the tolerant conversion already consumed,
// decoded by go-ethereum's own codecs, for the one consumer that needs their
// cryptographic properties. Tokens mode rebuilds the header's transaction and
// receipt roots from them, RLP-encodes the header for evidence, and verifies
// state proofs against the block's state root.
//
// The decode is strict where the mirrors are tolerant: an envelope
// go-ethereum's codec cannot parse fails here, so tokens mode cannot produce
// evidence it cannot bind to the header's roots. Full mode never calls this,
// so custom envelopes keep passing through untouched.
//
// The decoded header must also hash to the node's own block hash, the
// guarantee the typed pipeline held by construction (its block hash was the
// recomputed header hash). An answer whose header does not hash to the hash
// it claims is refused, because the root checks and the evidence build would
// otherwise commit to bytes the hash does not cover. This is what keeps
// chains whose consensus header does not hash to the RPC hash failing loudly
// in tokens mode instead of producing unverifiable evidence.
func attachBlockConsensus(rawBlock json.RawMessage, block *Block) error {
	var head ethtypes.Header
	if err := json.Unmarshal(rawBlock, &head); err != nil {
		return fmt.Errorf("consensus header: %w", err)
	}
	var body struct {
		Transactions []json.RawMessage `json:"transactions"`
	}
	if err := json.Unmarshal(rawBlock, &body); err != nil {
		return fmt.Errorf("consensus transactions: %w", err)
	}
	txs := make(ethtypes.Transactions, 0, len(body.Transactions))
	for i, rawTx := range body.Transactions {
		tx := new(ethtypes.Transaction)
		if err := tx.UnmarshalJSON(rawTx); err != nil {
			return fmt.Errorf("consensus transaction %d: %w", i, err)
		}
		txs = append(txs, tx)
	}
	if head.Hash() != common.HexToHash(block.Hash) {
		return fmt.Errorf("consensus header hashes to %s, not the block's hash %s", head.Hash().Hex(), block.Hash)
	}
	block.Header = &head
	block.GethTransactions = txs
	return nil
}

// attachReceiptConsensus decodes one raw receipt response into an
// ethtypes.Receipt and attaches it as the receipt's GethReceipt: the
// consensus form the header's receipts root covers and the evidence codec
// hashes. As with the block twins, a receipt go-ethereum's codec cannot
// parse fails the tokens-mode fetch instead of producing unverifiable
// evidence.
func attachReceiptConsensus(raw json.RawMessage, receipt *TransactionReceipt) error {
	geth := new(ethtypes.Receipt)
	if err := json.Unmarshal(raw, geth); err != nil {
		return fmt.Errorf("consensus receipt: %w", err)
	}
	receipt.GethReceipt = geth
	return nil
}

// normalizeAddress checksums a wire address via common.HexToAddress and
// rejects values the round trip cannot reproduce, so a padded or malformed
// address cannot slip through as identity.
func normalizeAddress(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	a := common.HexToAddress(trimmed)
	if !strings.EqualFold(a.Hex(), trimmed) {
		return "", fmt.Errorf("not a 0x-prefixed %d-byte hex address", common.AddressLength)
	}
	return a.Hex(), nil
}

// hashOrEmpty renders an optional wire hash; absent stays empty.
func hashOrEmpty(h *common.Hash) string {
	if h == nil {
		return ""
	}
	return h.Hex()
}

// hashesOrEmpty renders optional uncle hashes as a non-nil slice, matching
// the typed path's always-present uncles array.
func hashesOrEmpty(hashes []common.Hash) []string {
	out := make([]string, len(hashes))
	for i, h := range hashes {
		out[i] = h.Hex()
	}
	return out
}

// addressOrZero renders an optional wire address; absent keeps the typed
// path's zero-address value for an empty coinbase.
func addressOrZero(a *common.Address) string {
	if a == nil {
		return common.Address{}.Hex()
	}
	return a.Hex()
}

// addressOrEmpty renders an optional wire address; absent stays empty
// (contract creation).
func addressOrEmpty(a *common.Address) string {
	if a == nil {
		return ""
	}
	return a.Hex()
}

// uint64OrEmpty renders an optional hex quantity as a decimal string.
func uint64OrEmpty(v *rawQuantity) string {
	if v == nil {
		return ""
	}
	return fmt.Sprintf("%d", uint64(*v))
}

// bigOrEmpty renders an optional hex quantity as a big decimal string, the
// format the typed path emitted via big.Int.String(). A field the wire
// carries as null renders empty, the same as an absent one.
func bigOrEmpty(v *rawBig) string {
	if v == nil || v.value == nil {
		return ""
	}
	return v.value.String()
}

// bytesOrEmpty renders optional bytes in today's bare-hex convention (no
// 0x prefix), the format the typed path emitted for logsBloom and extraData.
func bytesOrEmpty(b *hexutil.Bytes) string {
	if b == nil {
		return ""
	}
	return common.Bytes2Hex(*b)
}

// inputOrEmptyHex renders optional calldata in the typed path's 0x-prefixed
// lowercase convention; absent calldata stores "0x".
func inputOrEmptyHex(b *hexutil.Bytes) string {
	if b == nil {
		return "0x"
	}
	return "0x" + common.Bytes2Hex(*b)
}

// accessList converts the raw tx's access list entries; absent stays nil so
// the omitempty output matches the typed path for txs without one.
func accessList(raw []rawAccessListEntry) []AccessListEntry {
	if len(raw) == 0 {
		return nil
	}
	out := make([]AccessListEntry, 0, len(raw))
	for _, entry := range raw {
		address, err := normalizeAddress(entry.Address)
		if err != nil {
			// An access-list address is not identity: a malformed one keeps
			// the wire value rather than failing the block. Real nodes serve
			// well-formed entries.
			address = entry.Address
		}
		keys := make([]string, len(entry.StorageKeys))
		for i, key := range entry.StorageKeys {
			if h, err := normalizeBlockHash(key); err == nil {
				keys[i] = h.Hex()
			} else {
				keys[i] = key
			}
		}
		out = append(out, AccessListEntry{Address: address, StorageKeys: keys})
	}
	return out
}
