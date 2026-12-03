package tron

import (
	"fmt"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// Collection name constants for the default Tron Mainnet chain.
const (
	DefaultCollectionBlock             = DefaultCollectionPrefix + "__Block"
	DefaultCollectionTransaction       = DefaultCollectionPrefix + "__Transaction"
	DefaultCollectionLog               = DefaultCollectionPrefix + "__Log"
	DefaultCollectionInternalTransfer  = DefaultCollectionPrefix + "__InternalTransfer"
	DefaultCollectionBlockSignature    = DefaultCollectionPrefix + "__BlockSignature"
	DefaultCollectionSnapshotSignature = DefaultCollectionPrefix + "__SnapshotSignature"
)

// CollectionNames holds the dynamically generated Tron collection names for
// a chain. It implements chains.Collections for the generic schema loader,
// BlockHandler, pruner, and snapshotter.
//
// In tokens mode only Header, Evidence, StateCapture and BlockAttestation are
// set. Header takes Block's place as the table the chain's heights are read
// from, and BlockAttestation takes BlockSignature's.
//
// Every collection except SnapshotSignature must declare an @index on its
// block-number field (number on Block and Header, blockNumber elsewhere): the
// pruner orders and filters by it, and GetDocIDsByBlockRange queries it.
type CollectionNames struct {
	prefix            string
	Block             string
	BlockSignature    string
	SnapshotSignature string
	Transaction       string
	InternalTransfer  string
	Log               string

	Header           string
	Evidence         string
	StateCapture     string
	BlockAttestation string
}

// Compile-time guarantee that CollectionNames implements chains.Collections.
var _ chains.Collections = (*CollectionNames)(nil)

// NewCollectionNames creates Tron collection names using the given prefix
// (e.g. "Tron__Mainnet").
func NewCollectionNames(prefix string) *CollectionNames {
	return &CollectionNames{
		prefix:            prefix,
		Block:             fmt.Sprintf("%s__Block", prefix),
		BlockSignature:    fmt.Sprintf("%s__BlockSignature", prefix),
		SnapshotSignature: fmt.Sprintf("%s__SnapshotSignature", prefix),
		Transaction:       fmt.Sprintf("%s__Transaction", prefix),
		InternalTransfer:  fmt.Sprintf("%s__InternalTransfer", prefix),
		Log:               fmt.Sprintf("%s__Log", prefix),
	}
}

// NewTokenCollectionNames creates the tokens-mode collection names: Header,
// Evidence, StateCapture and BlockAttestation.
func NewTokenCollectionNames(prefix string) *CollectionNames {
	return &CollectionNames{
		prefix:           prefix,
		Header:           fmt.Sprintf("%s__Header", prefix),
		Evidence:         fmt.Sprintf("%s__Evidence", prefix),
		StateCapture:     fmt.Sprintf("%s__StateCapture", prefix),
		BlockAttestation: fmt.Sprintf("%s__BlockAttestation", prefix),
	}
}

// collectionNamesFromConfig returns the collection names for cfg's chain and
// mode. A nil config gives the full-mode names of Tron Mainnet.
func collectionNamesFromConfig(cfg *config.Config) *CollectionNames {
	prefix := chainPrefixFromConfig(cfg)
	if cfg != nil && cfg.Chain.Mode == config.ChainModeTokens {
		return NewTokenCollectionNames(prefix)
	}
	return NewCollectionNames(prefix)
}

// tokenMode reports whether the names are tokens-mode names.
func (c *CollectionNames) tokenMode() bool {
	return c.Header != ""
}

// Prefix returns the chain prefix (e.g. "Tron__Mainnet").
func (c *CollectionNames) Prefix() string {
	return c.prefix
}

// NewCollectionsFromConfig creates the Tron collection names for the chain
// and mode cfg names. It keeps the adapter's lenient contract: a nil config or empty
// chain name/network falls back to the Tron default prefix, so it only ever
// errors to satisfy the ChainFactories signature.
func NewCollectionsFromConfig(cfg *config.Config) (chains.Collections, error) {
	return collectionNamesFromConfig(cfg), nil
}

// AllCollections returns all collection names as a slice in P2P filter
// order, mirroring the EVM layout.
func (c *CollectionNames) AllCollections() []string {
	if c.tokenMode() {
		return []string{c.Header, c.Evidence, c.StateCapture, c.BlockAttestation}
	}
	return []string{
		c.Block,
		c.BlockSignature,
		c.SnapshotSignature,
		c.Transaction,
		c.Log,
		c.InternalTransfer,
	}
}

// BlockCollection implements chains.Collections. It returns the collection
// name that stores block documents: Header in tokens mode, Block otherwise.
func (c *CollectionNames) BlockCollection() string {
	if c.tokenMode() {
		return c.Header
	}
	return c.Block
}

// SnapshotSignatureCollection implements chains.Collections. It returns the
// collection name that stores snapshot signature documents, empty in tokens
// mode, which has no snapshots.
func (c *CollectionNames) SnapshotSignatureCollection() string {
	return c.SnapshotSignature
}

// BlockSignatureCollection implements chains.Collections. It returns the
// collection name that stores block signature documents: BlockAttestation in
// tokens mode, BlockSignature otherwise.
func (c *CollectionNames) BlockSignatureCollection() string {
	if c.tokenMode() {
		return c.BlockAttestation
	}
	return c.BlockSignature
}

// DefaultCollections returns all default collection names as a slice.
func DefaultCollections() []string {
	return []string{
		DefaultCollectionBlock,
		DefaultCollectionBlockSignature,
		DefaultCollectionSnapshotSignature,
		DefaultCollectionTransaction,
		DefaultCollectionLog,
		DefaultCollectionInternalTransfer,
	}
}
