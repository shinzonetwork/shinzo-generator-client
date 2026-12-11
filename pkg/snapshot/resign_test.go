package snapshot

import (
	"bytes"
	"context"
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/sourcenetwork/defradb/crypto"
	"github.com/stretchr/testify/require"
)

func TestResignFile(t *testing.T) {
	const name = "snapshot_700_702.kvsnap.gz"
	td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
	insertTestBlocks(t, td, 700, 702)
	for i := int64(700); i <= 702; i++ {
		insertBlockSignature(t, td, i, hex.EncodeToString(bytes.Repeat([]byte{uint8(i - 699)}, 32))) //nolint:gosec
	}
	oldCtx, _ := newIdentityCtx(t, crypto.KeyTypeEd25519)
	dir := t.TempDir()
	s := New(&config.SnapshotConfig{Dir: dir, BlocksPerFile: 1000}, td.Node, newTestChainFromNode(t, td))
	s.ctx = oldCtx
	require.NoError(t, s.createKVSnapshot(oldCtx, 700, 702))

	tests := []struct {
		name    string
		ctx     context.Context
		file    string
		wantErr error
	}{
		{name: "no identity", ctx: context.Background(), file: name, wantErr: errNoSigningIdentity},
		{name: "missing file", ctx: oldCtx, file: "snapshot_1_2.kvsnap.gz"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.ResignFile(tt.ctx, tt.file)
			require.Error(t, err)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			}
		})
	}

	newCtx, newIdent := newIdentityCtx(t, crypto.KeyTypeEd25519)
	require.NoError(t, s.ResignFile(newCtx, name))

	ids, err := s.querySnapshotSignatureDocIDs(context.Background(), name)
	require.NoError(t, err)
	require.Len(t, ids, 1, "old signature doc should be replaced")

	sigs, err := QuerySnapshotSignatures(context.Background(), td.Node, testSnapshotSignatureCollection)
	require.NoError(t, err)
	sig := sigs[name]
	require.NotNil(t, sig)
	pubHex := hex.EncodeToString(newIdent.PublicKey().Raw())
	require.Equal(t, pubHex, sig.SignatureIdentity, "signed by the new identity")

	root, err := hex.DecodeString(sig.MerkleRoot)
	require.NoError(t, err)
	sigValue, err := hex.DecodeString(sig.SignatureValue)
	require.NoError(t, err)
	pub, err := crypto.PublicKeyFromString(crypto.KeyTypeEd25519, sig.SignatureIdentity)
	require.NoError(t, err)
	fileHash := gunzipHash(t, filepath.Join(dir, name))
	valid, err := pub.Verify(SnapshotSigningMessage(root, fileHash), sigValue)
	require.NoError(t, err)
	require.True(t, valid, "signature covers root plus file hash")
}
