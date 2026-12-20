package defrasdk

import (
	"context"
	"sync/atomic"

	sdk "github.com/sourcenetwork/defradb-go-sdk"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
)

// Txn is the part of a transaction the generator uses. Go DefraDB's
// client.Txn and its mocks satisfy it too.
type Txn interface {
	GetCollectionByName(ctx context.Context, name client.CollectionName, opts ...options.Enumerable[options.GetCollectionByNameOptions]) (client.Collection, error)
	GetCollections(ctx context.Context, opts ...options.Enumerable[options.GetCollectionsOptions]) ([]client.Collection, error)
	Commit() error
	Discard()
}

// NewTxn begins a transaction; its writes land when it commits.
func (d *DB) NewTxn(readOnly bool) (Txn, error) {
	native, err := d.native.TransactionCreate(readOnly)
	if err != nil {
		return nil, wrapErr("new_txn", err)
	}
	return &txn{native: native}, nil
}

type txn struct {
	native *sdk.Transaction
	// done is set once Commit or Discard released the handle. Callers defer
	// Discard after Commit, and the SDK must not see the freed handle again.
	done atomic.Bool
}

func (t *txn) GetCollectionByName(
	_ context.Context,
	name client.CollectionName,
	_ ...options.Enumerable[options.GetCollectionByNameOptions],
) (client.Collection, error) {
	found, err := getCollections(t.native, options.GetCollections().SetCollectionName(string(name)))
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, client.NewErrCollectionNotFoundForName(string(name))
	}
	return found[0], nil
}

func (t *txn) GetCollections(
	_ context.Context,
	opts ...options.Enumerable[options.GetCollectionsOptions],
) ([]client.Collection, error) {
	return getCollections(t.native, opts...)
}

func (t *txn) Commit() error {
	if t.done.Swap(true) {
		return errNotSupported("Commit after Commit or Discard")
	}
	_, err := t.native.Commit()
	return wrapErr("commit", err)
}

func (t *txn) Discard() {
	if t.done.Swap(true) {
		return
	}
	t.native.Discard()
}
