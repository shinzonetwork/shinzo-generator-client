// Package migrate moves a generator off a Go DefraDB store onto defradb.rs at startup.
//
// Prepare runs before the node opens its store: the bundled defra-migrate tool exports the Go
// store, v1 snapshot files move to the snapshot dir's go-backup, then the old store is renamed to
// <store>.go-backup. Finish runs once the node is up: it imports the export and signs every
// migrated block and snapshot again, since the re-created docs have new CIDs. The snapshotter
// rebuilds the v1 ranges the store still holds. A work dir next to the store holds the
// export and marks a migration that hasn't finished, so a restart picks it up.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/snapshot"
)

const (
	// ToolEnv names the defra-migrate binary when it isn't on PATH as toolName.
	ToolEnv  = "DEFRA_MIGRATE_BIN"
	toolName = "defra-migrate"

	backupSuffix      = ".go-backup"
	snapshotBackupDir = "go-backup"
	readyFile         = "ready"
	payloadFile       = "store.v2.gz"
	schemaFile        = "schema.graphql"
	snapshotGlob      = "snapshot_*.kvsnap.gz"
	v1SnapshotVersion = 1
)

var (
	// ErrNoTool means a Go store needs migrating but the defra-migrate binary can't be found.
	ErrNoTool = errors.New("defra-migrate not found: put it on PATH or set " + ToolEnv)
	// ErrRolledBack means a Go store is back at the store path while a migration is pending.
	ErrRolledBack = errors.New("Go store found while a migration is pending: delete the .migrate dir next to it to start over")
	// ErrBackupExists means the old store can't be moved aside because its backup name is taken.
	ErrBackupExists = errors.New("backup of the old store already exists: move it away first")
)

// PrepareInput is what Prepare needs.
type PrepareInput struct {
	StorePath string
	// SnapshotDir is the snapshot directory, or "" when snapshots are off.
	SnapshotDir string
	// Schema is the generator's merged SDL, which the tool applies to the old store.
	Schema string
	// SaveIdentity makes sure the node identity sits outside the store before it moves.
	SaveIdentity func() error
}

// Pending is a migration whose export is ready and whose old store is out of the way.
type Pending struct {
	workDir string
}

// Prepare converts a Go store at in.StorePath, or picks up a migration a restart cut short. It
// returns nil when there's nothing to migrate.
func Prepare(ctx context.Context, in PrepareInput) (*Pending, error) {
	store := filepath.Clean(in.StorePath)
	work := workDir(store)
	if exists(filepath.Join(work, readyFile)) {
		// A Go store back at the path means someone rolled back by hand, so it isn't cleared.
		if isGo, err := IsGoStore(store); err != nil || isGo {
			return nil, errors.Join(err, fmt.Errorf("%s: %w", store, ErrRolledBack))
		}
		// The new store holds a partial import, so it starts over from the saved export.
		logger.Sugar.Infof("Migration: resuming the import of %s", filepath.Join(work, payloadFile))
		if err := os.RemoveAll(store); err != nil {
			return nil, fmt.Errorf("clear partial store %s: %w", store, err)
		}
		if err := restoreSnapshots(store, in.SnapshotDir); err != nil {
			return nil, err
		}
		return &Pending{workDir: work}, nil
	}

	isGo, err := IsGoStore(store)
	if err != nil || !isGo {
		return nil, err
	}
	backup := store + backupSuffix
	if exists(backup) {
		return nil, fmt.Errorf("%s: %w", backup, ErrBackupExists)
	}
	tool, err := findTool()
	if err != nil {
		return nil, err
	}
	logger.Sugar.Infof("Migration: %s holds a Go DefraDB store, converting it with %s", store, tool)

	if in.SaveIdentity != nil {
		if err := in.SaveIdentity(); err != nil {
			return nil, fmt.Errorf("save node identity before moving the store: %w", err)
		}
	}
	if err := os.RemoveAll(work); err != nil {
		return nil, fmt.Errorf("clear stale work dir: %w", err)
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		return nil, fmt.Errorf("make work dir: %w", err)
	}
	schemaPath := filepath.Join(work, schemaFile)
	if err := os.WriteFile(schemaPath, []byte(in.Schema), 0o600); err != nil {
		return nil, fmt.Errorf("write schema: %w", err)
	}

	err = runTool(ctx, tool, "store", "--badger-dir", store, "--schema", schemaPath, "--out", filepath.Join(work, payloadFile))
	if err != nil {
		return nil, fmt.Errorf("export Go store: %w", err)
	}
	if in.SnapshotDir != "" {
		if err := setAsideV1Snapshots(in.SnapshotDir); err != nil {
			return nil, err
		}
	}

	if err := os.Rename(store, backup); err != nil {
		return nil, fmt.Errorf("move old store to %s: %w", backup, err)
	}
	if err := os.WriteFile(filepath.Join(work, readyFile), nil, 0o600); err != nil {
		return nil, fmt.Errorf("mark export ready: %w", err)
	}
	if err := restoreSnapshots(store, in.SnapshotDir); err != nil {
		return nil, err
	}
	logger.Sugar.Infof("Migration: old store kept at %s, delete it once you're happy", backup)
	return &Pending{workDir: work}, nil
}

// setAsideV1Snapshots moves every v1 snapshot file in dir to dir/go-backup. Their docIDs can't
// be rebuilt from raw KVs, so the snapshotter makes them again from the migrated store instead.
func setAsideV1Snapshots(dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, snapshotGlob))
	if err != nil {
		return err
	}
	for _, f := range files {
		version, err := snapshot.SnapshotFileVersion(f)
		if err != nil {
			return fmt.Errorf("read %s: %w", f, err)
		}
		if version != v1SnapshotVersion {
			continue
		}
		dst := filepath.Join(dir, snapshotBackupDir, filepath.Base(f))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return fmt.Errorf("make snapshot backup dir: %w", err)
		}
		if err := os.Rename(f, dst); err != nil {
			return fmt.Errorf("set aside %s: %w", f, err)
		}
		logger.Sugar.Infof("Migration: moved v1 snapshot %s to %s, its range is rebuilt if the store still holds it", filepath.Base(f), snapshotBackupDir)
	}
	return nil
}

// restoreSnapshots hard links a snapshot dir that sat inside the old store back into place, since
// it moved to the backup with the store. The files are only read from here on, so links are safe.
func restoreSnapshots(store, snapDir string) error {
	if snapDir == "" {
		return nil
	}
	rel, err := filepath.Rel(store, filepath.Clean(snapDir))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	src := filepath.Join(store+backupSuffix, rel)
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		r, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(snapDir, r)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		return os.Link(path, dst)
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("restore snapshots from %s: %w", src, err)
	}
	return nil
}

// PayloadPath is the store export Finish imports.
func (p *Pending) PayloadPath() string {
	return filepath.Join(p.workDir, payloadFile)
}

// done removes the work dir, which ends the migration.
func (p *Pending) done() error {
	return os.RemoveAll(p.workDir)
}

func workDir(store string) string {
	return filepath.Join(filepath.Dir(store), "."+filepath.Base(store)+".migrate")
}

func findTool() (string, error) {
	if p := os.Getenv(ToolEnv); p != "" {
		return p, nil
	}
	p, err := exec.LookPath(toolName)
	if err != nil {
		return "", ErrNoTool
	}
	return p, nil
}

// runTool runs defra-migrate with GOWORK off, since it is its own module.
func runTool(ctx context.Context, tool string, args ...string) error {
	cmd := exec.CommandContext(ctx, tool, args...) //nolint:gosec // the operator picks the tool
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", tool, args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
