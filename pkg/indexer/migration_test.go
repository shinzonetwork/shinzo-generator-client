package indexer

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	node "github.com/shinzonetwork/shinzo-generator-client/pkg/defrasdk"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/stretchr/testify/require"
)

// writeReadyMigration leaves an exported, empty store next to store, as Prepare does.
func writeReadyMigration(t *testing.T, store string) string {
	t.Helper()
	header, err := json.Marshal(map[string]any{"magic": constants.HeaderMagicValue, "version": 2})
	require.NoError(t, err)
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(header))) //nolint:gosec
	for _, part := range [][]byte{lenBuf[:], header, []byte("{}")} {
		_, err := gw.Write(part)
		require.NoError(t, err)
	}
	require.NoError(t, gw.Close())
	work := filepath.Join(filepath.Dir(store), "."+filepath.Base(store)+".migrate")
	require.NoError(t, os.MkdirAll(work, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(work, "store.v2.gz"), buf.Bytes(), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(work, "ready"), nil, 0o600))
	return work
}

func TestMigrateStoreKeepsP2POff(t *testing.T) {
	logger.InitConsoleOnly(true)
	store := filepath.Join(t.TempDir(), "defradb")
	work := writeReadyMigration(t, store)

	cfg := &config.Config{
		Chain: config.ChainConfig{Name: "Ethereum", Network: "Mainnet", ChainID: testChainID},
		DefraDB: config.DefraDBConfig{
			URL:           testDefraRandomURL,
			KeyringSecret: "test-secret-for-keyring-12345678",
			P2P:           config.DefraDBP2PConfig{Enabled: true, ListenAddr: "/ip4/127.0.0.1/tcp/0"},
			Store:         config.DefraDBStoreConfig{Path: store},
		},
	}
	converter, err := evm.NewConverter(cfg)
	require.NoError(t, err)
	i := &ChainIndexer{cfg: cfg, converter: converter}

	var started []*node.Node
	var addresses []string
	original := newBlockHandlerFn
	newBlockHandlerFn = func(n *node.Node, maxDocs int) (*defra.BlockHandler, error) {
		started = append(started, n)
		found, err := n.DB.PeerInfo(context.Background())
		if err != nil {
			return nil, err
		}
		addresses = append(addresses, found...)
		return original(n, maxDocs)
	}
	t.Cleanup(func() { newBlockHandlerFn = original })

	require.NoError(t, i.migrateStore(context.Background(), cfg))
	require.Len(t, started, 1)
	require.Empty(t, addresses, "the migrating node listens for no peer")
	require.True(t, cfg.DefraDB.P2P.Enabled, "the real start keeps P2P on")
	require.Nil(t, i.defraNode, "the store is closed for the real start")
	require.NoDirExists(t, work)
}
