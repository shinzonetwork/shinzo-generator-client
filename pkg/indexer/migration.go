package indexer

import (
	"context"
	"fmt"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defradb"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/migrate"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/schema"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/snapshot"
)

// migrateStore moves a Go DefraDB store onto defradb.rs, if there is one. The imported blocks are
// signed again with P2P off, so no host gets one whose signature still names its old CIDs.
func (i *ChainIndexer) migrateStore(ctx context.Context, cfg *config.Config) error {
	pending, err := i.prepareMigration(ctx, cfg)
	if err != nil || pending == nil {
		return err
	}
	offline := *cfg
	offline.DefraDB.P2P.Enabled = false
	// Closed on an error too, so a retry opens the store itself.
	defer i.closeDefra()
	ctx, err = i.initDefra(ctx, &offline, false)
	if err != nil {
		return err
	}
	return i.finishMigration(ctx, cfg, pending)
}

// prepareMigration converts a Go DefraDB store before the node opens it. Nil means none.
func (i *ChainIndexer) prepareMigration(ctx context.Context, cfg *config.Config) (*migrate.Pending, error) {
	sdl, err := schema.LoadSchemaSDLForChain(i.converter.Collections())
	if err != nil {
		return nil, fmt.Errorf("load schema for migration: %w", err)
	}
	in := migrate.PrepareInput{
		StorePath: cfg.DefraDB.Store.Path,
		Schema:    sdl,
		SaveIdentity: func() error {
			_, err := defradb.OpenKeyring(cfg)
			return err
		},
	}
	if cfg.Snapshot.Enabled {
		in.SnapshotDir = cfg.Snapshot.Dir
	}
	pending, err := migrate.Prepare(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("migrate Go DefraDB store: %w", err)
	}
	return pending, nil
}

// finishMigration imports the converted store and signs it again. ctx carries the node identity.
func (i *ChainIndexer) finishMigration(ctx context.Context, cfg *config.Config, pending *migrate.Pending) error {
	blocks, err := newBlockHandlerFn(i.defraNode, cfg.Indexer.MaxDocsPerTxn)
	if err != nil {
		return fmt.Errorf("create block handler for migration: %w", err)
	}
	in := migrate.FinishInput{
		Node:        i.defraNode,
		Collections: i.converter.Collections(),
		DocIDs:      i.converter,
		Blocks:      blocks,
		TokensMode:  cfg.Chain.Mode == config.ChainModeTokens,
	}
	if cfg.Snapshot.Enabled {
		in.Snapshots = snapshot.New(&cfg.Snapshot, i.defraNode, i.converter)
		in.SnapshotDir = cfg.Snapshot.Dir
	}
	if err := pending.Finish(ctx, in); err != nil {
		return fmt.Errorf("finish Go DefraDB store migration: %w", err)
	}
	return nil
}
