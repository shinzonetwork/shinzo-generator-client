package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	codectron "github.com/shinzonetwork/shinzo-evidence-codec/tron"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// Errors for a final block whose parts do not fit together.
var (
	errBlockHeight      = errors.New("node returned another height")
	errTransactionsRoot = errors.New("transactions do not match the header's root")
	errMissingReceipt   = errors.New("transaction has no receipt")
)

// finalBlockClient is the part of *Client tokens mode reads blocks with.
type finalBlockClient interface {
	GetFinalHeight(ctx context.Context) (int64, error)
	GetFinalBlock(ctx context.Context, num int64) ([]byte, error)
	GetFinalReceipts(ctx context.Context, num int64) ([]*TransactionInfo, error)
}

// TokensBundle is what FetchBlock returns in tokens mode: a final block as the
// chain encodes it, and the receipt of each of its transactions.
type TokensBundle struct {
	RawHeader    []byte
	Header       codectron.Header
	Transactions [][]byte
	Receipts     []*TransactionInfo // in the order of Transactions
	Readings     []TokenReading     // one per listed token at a capture height whose read succeeded
}

// fetchFinalBlock reads the final block at height and its receipts, and checks
// that the block is the one its header commits to. At a capture height it reads
// the tokens first, while height is still the newest final block.
func (f *Fetcher) fetchFinalBlock(ctx context.Context, height int64) (*TokensBundle, error) {
	reading, err := f.reader.readAt(ctx, height)
	if err != nil {
		return nil, err
	}
	block, err := f.final.GetFinalBlock(ctx, height)
	if err != nil {
		return nil, markUnavailable(err)
	}
	var bundle TokensBundle
	if bundle.RawHeader, bundle.Transactions, err = codectron.SplitBlock(block); err != nil {
		return nil, fmt.Errorf("block %d: %w", height, err)
	}
	if bundle.Header, err = codectron.HeaderFromRaw(bundle.RawHeader); err != nil {
		return nil, fmt.Errorf("block %d: %w", height, err)
	}
	if bundle.Header.Number != uint64(height) { //nolint:gosec // a height is never negative
		return nil, fmt.Errorf("block %d: %w: %d", height, errBlockHeight, bundle.Header.Number)
	}
	if codectron.TransactionsRoot(bundle.Transactions) != bundle.Header.TransactionsRoot {
		return nil, fmt.Errorf("block %d: %w", height, errTransactionsRoot)
	}
	receipts, err := f.final.GetFinalReceipts(ctx, height)
	if err != nil {
		return nil, markUnavailable(err)
	}
	if bundle.Receipts, err = orderReceipts(bundle.Transactions, receipts); err != nil {
		return nil, fmt.Errorf("block %d: %w", height, err)
	}
	f.reader.forget(height)
	if len(reading.tokens) > 0 && reading.parent != bundle.Header.ParentID {
		f.reader.miss(ctx, height, fmt.Errorf("%w: its parent is %s", errOtherBlock, reading.parent))
		return &bundle, nil
	}
	bundle.Readings = reading.tokens
	return &bundle, nil
}

// orderReceipts returns the receipt of each transaction, in the order of the
// transactions. A receipt names its transaction by ID.
func orderReceipts(transactions [][]byte, receipts []*TransactionInfo) ([]*TransactionInfo, error) {
	byID := make(map[string]*TransactionInfo, len(receipts))
	for _, r := range receipts {
		if r != nil {
			byID[strings.ToLower(r.ID)] = r
		}
	}
	ordered := make([]*TransactionInfo, len(transactions))
	for i, transaction := range transactions {
		id, err := codectron.TransactionID(transaction)
		if err != nil {
			return nil, fmt.Errorf("transaction %d: %w", i, err)
		}
		receipt, ok := byID[hex.EncodeToString(id[:])]
		if !ok {
			return nil, fmt.Errorf("%w: %d of %d, %x", errMissingReceipt, i, len(transactions), id)
		}
		ordered[i] = receipt
	}
	return ordered, nil
}

// connectGRPC connects client to the gRPC endpoint and requires it to serve the
// chain the wallet API serves: the wallet API must have the endpoint's newest
// final block at its height.
func connectGRPC(ctx context.Context, client *Client, endpoint, apiKey string) error {
	if err := client.dialGRPC(endpoint, apiKey); err != nil {
		return err
	}
	block, err := client.GetNewestFinalBlock(ctx)
	if err != nil {
		return fmt.Errorf("read the gRPC endpoint's newest final block: %w", err)
	}
	raw, _, err := codectron.SplitBlock(block)
	if err != nil {
		return err
	}
	header, err := codectron.HeaderFromRaw(raw)
	if err != nil {
		return err
	}
	same, err := client.GetBlockByNum(ctx, int64(header.Number)) //nolint:gosec // a block height fits in int64
	if err != nil {
		return fmt.Errorf("read block %d to compare the endpoints: %w", header.Number, err)
	}
	if id := hex.EncodeToString(header.ID[:]); normalizeBlockID(same.BlockID) != id {
		return fmt.Errorf("gRPC endpoint has block %d as %s, the wallet API as %s: %w", header.Number, id, same.BlockID, errNetworkMismatch)
	}
	return nil
}

// markUnavailable wraps err with chains.ErrNodeUnavailable when nodeUnavailable reports it.
func markUnavailable(err error) error {
	if !nodeUnavailable(err) {
		return err
	}
	return fmt.Errorf("%w: %w", chains.ErrNodeUnavailable, err)
}

// nodeUnavailable reports whether waiting on the node clears err.
func nodeUnavailable(err error) bool {
	if httpErr, ok := errors.AsType[*httpStatusError](err); ok {
		return chains.StatusUnavailable(httpErr.status)
	}
	if grpcStatus, ok := status.FromError(err); ok {
		return slices.Contains([]codes.Code{codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted}, grpcStatus.Code())
	}
	return chains.ConnectionUnavailable(err)
}
