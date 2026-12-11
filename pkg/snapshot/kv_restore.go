package snapshot

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	node "github.com/sourcenetwork/defradb-go-sdk"
)

// ErrUnsupportedSnapshotVersion is returned for a snapshot whose payload format ImportKV cannot read.
var ErrUnsupportedSnapshotVersion = errors.New("unsupported snapshot version")

// ImportResult holds the block range of an import operation.
type ImportResult struct {
	StartBlock int64 `json:"start_block"`
	EndBlock   int64 `json:"end_block"`
}

// ImportKV reads a v2 .kvsnap.gz file and imports its documents with ImportDocs.
func ImportKV(ctx context.Context, defraNode *node.Node, filePath string) (*ImportResult, error) {
	f, err := os.Open(filepath.Clean(filePath))
	if err != nil {
		return nil, fmt.Errorf("open snapshot: %w", err) //nolint: err113
	}
	defer func() { _ = f.Close() }()

	gr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("gzip reader: %w", err) //nolint: err113
	}
	defer func() { _ = gr.Close() }()

	// Read header (length-prefixed JSON)
	var lenBuf [4]byte
	if _, readErr := io.ReadFull(gr, lenBuf[:]); readErr != nil {
		return nil, fmt.Errorf("read header length: %w", readErr) //nolint: err113
	}
	headerLen := binary.BigEndian.Uint32(lenBuf[:])

	headerBytes := make([]byte, headerLen)
	if _, readErr := io.ReadFull(gr, headerBytes); readErr != nil {
		return nil, fmt.Errorf("read header: %w", readErr) //nolint: err113
	}

	var header kvSnapshotHeader
	if unmarshalErr := json.Unmarshal(headerBytes, &header); unmarshalErr != nil {
		return nil, fmt.Errorf("parse header: %w", unmarshalErr) //nolint: err113
	}

	if header.Magic != constants.HeaderMagicValue {
		return nil, fmt.Errorf("invalid snapshot magic: %q (expected %q)", header.Magic, constants.HeaderMagicValue) //nolint: err113
	}

	logger.Sugar.Infof("Importing KV snapshot: blocks %d-%d (version=%d, created=%s)",
		header.StartBlock, header.EndBlock, header.Version, header.CreatedAt)

	if header.Version != kvSnapshotVersion {
		return nil, fmt.Errorf("%w: got version %d, want %d; convert it with tools/defra-migrate",
			ErrUnsupportedSnapshotVersion, header.Version, kvSnapshotVersion)
	}

	if err := importPayload(ctx, defraNode, gr); err != nil {
		return nil, err
	}

	logger.Sugar.Infof("KV import complete for blocks %d-%d", header.StartBlock, header.EndBlock)

	return &ImportResult{
		StartBlock: header.StartBlock,
		EndBlock:   header.EndBlock,
	}, nil
}

// importPayload spools the payload to a temp file, since ImportDocs reads it more than once.
func importPayload(ctx context.Context, defraNode *node.Node, payload io.Reader) error {
	tmp, err := os.CreateTemp("", "kvsnap-*.json")
	if err != nil {
		return fmt.Errorf("create temp payload: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	if _, err := io.Copy(tmp, payload); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp payload: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp payload: %w", err)
	}

	if _, err := ImportDocs(ctx, defraNode.DB, tmp.Name()); err != nil {
		return fmt.Errorf("import docs: %w", err)
	}
	return nil
}

// RebuildAllIndexes rebuilds indexes for all collections after bulk KV import.
// Call this once after importing all snapshots, not after each individual import.
func RebuildAllIndexes(ctx context.Context, defraNode *node.Node, collections []string) error {
	for _, colName := range collections {
		if err := defraNode.DB.RebuildCollectionIndexes(ctx, colName); err != nil {
			return fmt.Errorf("failed to rebuild indexes for %s: %w", colName, err)
		}
	}
	return nil
}
