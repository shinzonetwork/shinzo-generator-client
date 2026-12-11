package snapshot

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/sourcenetwork/defradb/crypto"
	"github.com/stretchr/testify/require"
)

// gunzipHash returns the sha256 of a gzip file's decompressed bytes.
func gunzipHash(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(path))
	require.NoError(t, err)
	gr, err := gzip.NewReader(bytes.NewReader(b))
	require.NoError(t, err)
	h := sha256.New()
	_, err = io.Copy(h, gr)
	require.NoError(t, err)
	return h.Sum(nil)
}

func TestCreateKVSnapshot_SignsContentHash(t *testing.T) {
	td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
	insertTestBlocks(t, td, 700, 702)
	for i := int64(700); i <= 702; i++ {
		insertBlockSignature(t, td, i, hex.EncodeToString(bytes.Repeat([]byte{uint8(i - 699)}, 32))) //nolint:gosec
	}
	identCtx, _ := newIdentityCtx(t, crypto.KeyTypeEd25519)
	dir := t.TempDir()
	s := New(&config.SnapshotConfig{Dir: dir, BlocksPerFile: 1000}, td.Node, newTestChainFromNode(t, td))
	s.ctx = identCtx
	require.NoError(t, s.createKVSnapshot(identCtx, 700, 702))

	sigs, err := QuerySnapshotSignatures(context.Background(), td.Node, testSnapshotSignatureCollection)
	require.NoError(t, err)
	sig := sigs["snapshot_700_702.kvsnap.gz"]
	require.NotNil(t, sig)
	root, err := hex.DecodeString(sig.MerkleRoot)
	require.NoError(t, err)
	sigValue, err := hex.DecodeString(sig.SignatureValue)
	require.NoError(t, err)
	pub, err := crypto.PublicKeyFromString(crypto.KeyTypeEd25519, sig.SignatureIdentity)
	require.NoError(t, err)

	fileHash := gunzipHash(t, filepath.Join(dir, "snapshot_700_702.kvsnap.gz"))
	other := sha256.Sum256([]byte("other content"))
	tests := []struct {
		name      string
		hash      []byte
		wantValid bool
	}{
		{name: "file hash verifies", hash: fileHash, wantValid: true},
		{name: "other content fails", hash: other[:]},
		{name: "root alone fails", hash: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			valid, _ := pub.Verify(SnapshotSigningMessage(root, tt.hash), sigValue)
			require.Equal(t, tt.wantValid, valid)
		})
	}
}
