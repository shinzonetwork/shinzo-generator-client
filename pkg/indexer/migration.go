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
	in := migrate.FinishInput{
		Node:        i.defraNode,
		Collections: i.converter.Collections(),
		DocIDs:      i.converter,
		Blocks:      i.blockHandler,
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
