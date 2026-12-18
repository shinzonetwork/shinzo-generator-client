package evm

import ethtypes "github.com/ethereum/go-ethereum/core/types"

// AccessListEntry represents an access list entry for EIP-2930 transactions.
type AccessListEntry struct {
	Address     string   `json:"address"`
	StorageKeys []string `json:"storageKeys"`
}

// TransactionReceipt represents an Ethereum transaction receipt.
type TransactionReceipt struct {
	TransactionHash   string `json:"transactionHash"`
	TransactionIndex  string `json:"transactionIndex"`
	BlockHash         string `json:"blockHash"`
	BlockNumber       string `json:"blockNumber"`
	From              string `json:"from"`
	To                string `json:"to"`
	CumulativeGasUsed string `json:"cumulativeGasUsed"`
	GasUsed           string `json:"gasUsed"`
	EffectiveGasPrice string `json:"effectiveGasPrice"`
	ContractAddress   string `json:"contractAddress"`
	Logs              []Log  `json:"logs"`
	Status            string `json:"status"`

	// GethReceipt is the receipt as go-ethereum decoded it. Its consensus encoding is what the
	// header's receipts root covers.
	GethReceipt *ethtypes.Receipt `json:"-"`
}

// gethReceipts returns the receipts as go-ethereum decoded them, in the order given.
func gethReceipts(receipts []*TransactionReceipt) ethtypes.Receipts {
	geth := make(ethtypes.Receipts, len(receipts))
	for i, r := range receipts {
		geth[i] = r.GethReceipt
	}
	return geth
}

// Block represents an Ethereum block.
type Block struct {
	Hash             string        `json:"hash"`
	Number           string        `json:"number"`
	Timestamp        string        `json:"timestamp"`
	ParentHash       string        `json:"parentHash"`
	Difficulty       string        `json:"difficulty"`
	TotalDifficulty  string        `json:"totalDifficulty"`
	GasUsed          string        `json:"gasUsed"`
	GasLimit         string        `json:"gasLimit"`
	BaseFeePerGas    string        `json:"baseFeePerGas,omitempty"`
	Nonce            string        `json:"nonce"`
	Miner            string        `json:"miner"`
	Size             string        `json:"size"`
	StateRoot        string        `json:"stateRoot"`
	Sha3Uncles       string        `json:"sha3Uncles"`
	TransactionsRoot string        `json:"transactionsRoot"`
	ReceiptsRoot     string        `json:"receiptsRoot"`
	LogsBloom        string        `json:"logsBloom"`
	ExtraData        string        `json:"extraData"`
	MixHash          string        `json:"mixHash"`
	Uncles           []string      `json:"uncles"`
	Transactions     []Transaction `json:"transactions,omitempty"`

	// Header is the header as go-ethereum decoded it, holding every field the block hash covers.
	Header *ethtypes.Header `json:"-"`
	// GethTransactions are the transactions as go-ethereum decoded them, in block order. Their
	// consensus encoding is what the header's transactions root covers.
	GethTransactions ethtypes.Transactions `json:"-"`
}

// Transaction represents an Ethereum transaction.
type Transaction struct {
	Hash                 string            `json:"hash"`
	BlockHash            string            `json:"blockHash"`
	BlockNumber          string            `json:"blockNumber"`
	From                 string            `json:"from"`
	To                   string            `json:"to"`
	Value                string            `json:"value"`
	Gas                  string            `json:"gas"`
	GasPrice             string            `json:"gasPrice"`
	MaxFeePerGas         string            `json:"maxFeePerGas,omitempty"`
	MaxPriorityFeePerGas string            `json:"maxPriorityFeePerGas,omitempty"`
	Input                string            `json:"input"`
	Nonce                string            `json:"nonce"`
	TransactionIndex     int               `json:"transactionIndex"`
	Type                 string            `json:"type"`
	ChainID              string            `json:"chainId,omitempty"`
	AccessList           []AccessListEntry `json:"accessList,omitempty"`
	V                    string            `json:"v"`
	R                    string            `json:"r"`
	S                    string            `json:"s"`
	YParity              string            `json:"yParity,omitempty"`
	Status               bool              `json:"status"`
	GasUsed              string            `json:"gasUsed,omitempty"`
	CumulativeGasUsed    string            `json:"cumulativeGasUsed,omitempty"`
	EffectiveGasPrice    string            `json:"effectiveGasPrice,omitempty"`
	Logs                 []Log             `json:"logs,omitempty"`
}

// Log represents an Ethereum event log.
type Log struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	BlockNumber      string   `json:"blockNumber"`
	TransactionHash  string   `json:"transactionHash"`
	TransactionIndex int      `json:"transactionIndex"`
	BlockHash        string   `json:"blockHash"`
	LogIndex         int      `json:"logIndex"`
	Removed          bool     `json:"removed"`
}
