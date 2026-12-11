package snapshot

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// ImportKV error paths (malformed / missing files)
// ---------------------------------------------------------------------------

func TestImportKV_MalformedFiles(t *testing.T) {
	tests := []struct {
		name        string
		write       func(t *testing.T, dir string) string
		errContains string
	}{
		{
			name: "missing file",
			write: func(_ *testing.T, _ string) string {
				return "/nonexistent/snapshot.kvsnap.gz"
			},
			errContains: "open snapshot",
		},
		{
			name: "invalid gzip data",
			write: func(t *testing.T, dir string) string {
				tmpFile := filepath.Join(dir, "bad.kvsnap.gz")
				err := os.WriteFile(tmpFile, []byte("not gzip data"), 0o600)
				require.NoError(t, err)
				return tmpFile
			},
			errContains: "gzip reader",
		},
		{
			name: "wrong magic in header",
			write: func(t *testing.T, dir string) string {
				// Create a valid gzip file with a header that has the wrong magic
				tmpFile := filepath.Join(dir, "bad_magic.kvsnap.gz")
				f, err := os.Create(filepath.Clean(tmpFile))
				require.NoError(t, err)

				gw := gzip.NewWriter(f)
				header := kvSnapshotHeader{
					Magic:      "XXXX",
					Version:    1,
					StartBlock: 0,
					EndBlock:   0,
				}
				require.NoError(t, writeKVSnapHeader(gw, header))
				require.NoError(t, gw.Close())
				require.NoError(t, f.Close())
				return tmpFile
			},
			errContains: "invalid snapshot magic",
		},
		{
			name: "truncated header length",
			write: func(t *testing.T, dir string) string {
				// Write a gzip file with only 2 bytes (less than the 4-byte header length)
				return writeKVSnapGz(t, dir, "truncated_len.kvsnap.gz", func(gw *gzip.Writer) {
					_, err := gw.Write([]byte{0x00, 0x01})
					require.NoError(t, err)
				})
			},
			errContains: "read header length",
		},
		{
			name: "invalid header json",
			write: func(t *testing.T, dir string) string {
				// Write a gzip file with valid 4-byte length prefix but garbage JSON
				return writeKVSnapGz(t, dir, "bad_json.kvsnap.gz", func(gw *gzip.Writer) {
					garbage := []byte("not json at all!!")
					var lenBuf [4]byte
					binary.BigEndian.PutUint32(lenBuf[:], uint32(len(garbage))) //nolint:gosec
					_, err := gw.Write(lenBuf[:])
					require.NoError(t, err)
					_, err = gw.Write(garbage)
					require.NoError(t, err)
				})
			},
			errContains: "parse header",
		},
		{
			name: "truncated header body",
			write: func(t *testing.T, dir string) string {
				// Write a gzip file with length prefix claiming 100 bytes but only 5 bytes of body
				return writeKVSnapGz(t, dir, "truncated_body.kvsnap.gz", func(gw *gzip.Writer) {
					var lenBuf [4]byte
					binary.BigEndian.PutUint32(lenBuf[:], 100) // claims 100 bytes
					_, err := gw.Write(lenBuf[:])
					require.NoError(t, err)
					_, err = gw.Write([]byte("short"))
					require.NoError(t, err)
				})
			},
			errContains: "read header",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
			ctx := context.Background()

			p := tt.write(t, t.TempDir())

			result, err := ImportKV(ctx, td.Node, p)
			require.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), tt.errContains)
		})
	}
}

// ---------------------------------------------------------------------------
// ImportKV v2 payloads (document backup JSON) and the v1 refusal
// ---------------------------------------------------------------------------

func TestImportKV_Payloads(t *testing.T) {
	tests := []struct {
		name        string
		header      kvSnapshotHeader
		payload     string
		errIs       error
		errContains string
	}{
		{
			name:    "empty v2 payload imports nothing",
			header:  kvSnapshotHeader{Magic: constants.HeaderMagicValue, Version: kvSnapshotVersion},
			payload: "{}",
		},
		{
			name: "v2 header with block sig roots",
			header: kvSnapshotHeader{
				Magic:               constants.HeaderMagicValue,
				Version:             kvSnapshotVersion,
				StartBlock:          5000,
				EndBlock:            5999,
				CreatedAt:           "2024-01-15T12:00:00Z",
				BlockSigMerkleRoots: []string{"aabb", "ccdd"},
			},
			payload: "{}",
		},
		{
			name:        "corrupt v2 payload",
			header:      kvSnapshotHeader{Magic: constants.HeaderMagicValue, Version: kvSnapshotVersion},
			payload:     "this is not backup JSON",
			errContains: "import docs",
		},
		{
			name:        "v1 raw KV snapshot is refused",
			header:      kvSnapshotHeader{Magic: constants.HeaderMagicValue, Version: 1},
			errIs:       ErrUnsupportedSnapshotVersion,
			errContains: "tools/defra-migrate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
			ctx := context.Background()

			p := writeKVSnapGz(t, t.TempDir(), "snap.kvsnap.gz", func(gw *gzip.Writer) {
				require.NoError(t, writeKVSnapHeader(gw, tt.header))
				_, err := gw.Write([]byte(tt.payload))
				require.NoError(t, err)
			})

			result, err := ImportKV(ctx, td.Node, p)
			if tt.errContains != "" {
				require.Error(t, err)
				assert.Nil(t, result)
				assert.Contains(t, err.Error(), tt.errContains)
				if tt.errIs != nil {
					assert.ErrorIs(t, err, tt.errIs)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.header.StartBlock, result.StartBlock)
			assert.Equal(t, tt.header.EndBlock, result.EndBlock)
		})
	}
}
