package migrate

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/snapshot"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	logger.InitConsoleOnly(false)
	os.Exit(m.Run())
}

// writeSnapshot writes a snapshot file with the given header version and an empty payload.
func writeSnapshot(t *testing.T, path string, version int) {
	t.Helper()
	header, err := json.Marshal(map[string]any{"magic": constants.HeaderMagicValue, "version": version})
	require.NoError(t, err)
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(header))) //nolint:gosec
	_, _ = gw.Write(lenBuf[:])
	_, _ = gw.Write(header)
	_, _ = gw.Write([]byte("{}"))
	require.NoError(t, gw.Close())
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o600))
}

// fakeTool writes a defra-migrate stand-in that copies v2File to --out, or fails when told to.
func fakeTool(t *testing.T, v2File string, fail bool) string {
	t.Helper()
	exit := "0"
	if fail {
		exit = "1"
	}
	script := `#!/bin/sh
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--out" ]; then out="$2"; fi
  shift
done
[ "` + exit + `" = "1" ] && { echo "tool broke" >&2; exit 1; }
cp "` + v2File + `" "$out"
`
	p := filepath.Join(t.TempDir(), "defra-migrate")
	require.NoError(t, os.WriteFile(p, []byte(script), 0o700)) //nolint:gosec
	return p
}

// layout is one generator's dirs: a store, its parent and a snapshot dir.
type layout struct {
	parent, store, snapshots, v2 string
}

func newLayout(t *testing.T) layout {
	t.Helper()
	parent := t.TempDir()
	l := layout{
		parent:    parent,
		store:     filepath.Join(parent, ".defra"),
		snapshots: filepath.Join(parent, "snapshots"),
		v2:        filepath.Join(t.TempDir(), "v2.kvsnap.gz"),
	}
	writeSnapshot(t, l.v2, 2)
	return l
}

func (l layout) goStore(t *testing.T) {
	t.Helper()
	require.NoError(t, os.MkdirAll(l.store, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(l.store, "KEYREGISTRY"), []byte("x"), 0o600))
}

func (l layout) input(saved *bool) PrepareInput {
	return PrepareInput{
		StorePath:    l.store,
		SnapshotDir:  l.snapshots,
		Schema:       "type A { a: Int }",
		SaveIdentity: func() error { *saved = true; return nil },
	}
}

func TestPrepare_GoStore(t *testing.T) {
	l := newLayout(t)
	l.goStore(t)
	writeSnapshot(t, filepath.Join(l.snapshots, "snapshot_1_10.kvsnap.gz"), 1)
	writeSnapshot(t, filepath.Join(l.snapshots, "snapshot_11_20.kvsnap.gz"), 2)
	t.Setenv(ToolEnv, fakeTool(t, l.v2, false))

	saved := false
	p, err := Prepare(context.Background(), l.input(&saved))
	require.NoError(t, err)
	require.NotNil(t, p)
	require.True(t, saved)
	require.FileExists(t, p.PayloadPath())
	require.FileExists(t, filepath.Join(l.store+backupSuffix, "KEYREGISTRY"))
	require.NoDirExists(t, l.store)

	require.NoFileExists(t, filepath.Join(l.snapshots, "snapshot_1_10.kvsnap.gz"), "v1 set aside")
	v, err := snapshot.SnapshotFileVersion(filepath.Join(l.snapshots, snapshotBackupDir, "snapshot_1_10.kvsnap.gz"))
	require.NoError(t, err)
	require.Equal(t, 1, v)
	require.FileExists(t, filepath.Join(l.snapshots, "snapshot_11_20.kvsnap.gz"), "v2 stays")
	require.NoFileExists(t, filepath.Join(l.snapshots, snapshotBackupDir, "snapshot_11_20.kvsnap.gz"))

	// A restart before Finish clears the partial new store and resumes.
	require.NoError(t, os.MkdirAll(filepath.Join(l.store, "sst"), 0o700))
	p2, err := Prepare(context.Background(), l.input(&saved))
	require.NoError(t, err)
	require.NotNil(t, p2)
	require.NoDirExists(t, l.store)
}

// The shipped config keeps snapshots inside the store, so they move to the backup with it.
func TestPrepare_SnapshotsInsideStore(t *testing.T) {
	l := newLayout(t)
	l.goStore(t)
	l.snapshots = filepath.Join(l.store, "snapshots")
	writeSnapshot(t, filepath.Join(l.snapshots, "snapshot_1_10.kvsnap.gz"), 1)
	t.Setenv(ToolEnv, fakeTool(t, l.v2, false))

	saved := false
	for _, run := range []string{"first run", "resume"} {
		p, err := Prepare(context.Background(), l.input(&saved))
		require.NoError(t, err, run)
		require.NotNil(t, p, run)
		require.NoFileExists(t, filepath.Join(l.snapshots, "snapshot_1_10.kvsnap.gz"), run)
		require.FileExists(t, filepath.Join(l.snapshots, snapshotBackupDir, "snapshot_1_10.kvsnap.gz"), run)
		require.NoFileExists(t, filepath.Join(l.store, "KEYREGISTRY"), run)
	}
	require.FileExists(t, filepath.Join(l.store+backupSuffix, "snapshots", snapshotBackupDir, "snapshot_1_10.kvsnap.gz"))
}

func TestPrepare_Refusals(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, l layout)
		tool     func(t *testing.T, l layout) string
		wantErr  error
		wantText string
	}{
		{
			name:    "no tool",
			setup:   func(t *testing.T, l layout) { l.goStore(t) },
			tool:    func(*testing.T, layout) string { return "" },
			wantErr: ErrNoTool,
		},
		{
			name: "backup name taken",
			setup: func(t *testing.T, l layout) {
				l.goStore(t)
				require.NoError(t, os.MkdirAll(l.store+backupSuffix, 0o700))
			},
			tool:    func(t *testing.T, l layout) string { return fakeTool(t, l.v2, false) },
			wantErr: ErrBackupExists,
		},
		{
			name:     "tool fails",
			setup:    func(t *testing.T, l layout) { l.goStore(t) },
			tool:     func(t *testing.T, l layout) string { return fakeTool(t, l.v2, true) },
			wantText: "tool broke",
		},
		{
			name: "rolled back while pending",
			setup: func(t *testing.T, l layout) {
				l.goStore(t)
				require.NoError(t, os.MkdirAll(workDir(l.store), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(workDir(l.store), readyFile), nil, 0o600))
			},
			tool:    func(t *testing.T, l layout) string { return fakeTool(t, l.v2, false) },
			wantErr: ErrRolledBack,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := newLayout(t)
			tt.setup(t, l)
			t.Setenv(ToolEnv, tt.tool(t, l))
			t.Setenv("PATH", t.TempDir())

			saved := false
			p, err := Prepare(context.Background(), l.input(&saved))
			require.Error(t, err)
			require.Nil(t, p)
			if tt.wantErr != nil {
				require.True(t, errors.Is(err, tt.wantErr), err.Error())
			}
			require.Contains(t, err.Error(), tt.wantText)
			require.FileExists(t, filepath.Join(l.store, "KEYREGISTRY"), "the Go store stays put")
		})
	}
}

func TestPrepare_NothingToDo(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
	}{
		{name: "missing store"},
		{name: "defradb.rs store", files: map[string]string{"MANIFEST": "rglt", "LOCK": ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := newLayout(t)
			for name, body := range tt.files {
				require.NoError(t, os.MkdirAll(l.store, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(l.store, name), []byte(body), 0o600))
			}
			saved := false
			p, err := Prepare(context.Background(), l.input(&saved))
			require.NoError(t, err)
			require.Nil(t, p)
			require.False(t, saved)
			require.NoDirExists(t, workDir(l.store))
		})
	}
}
