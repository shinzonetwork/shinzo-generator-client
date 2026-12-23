package snapshot

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defracontext"
)

var (
	errNoSigningIdentity = errors.New("no signing identity in context")
	errNoBlockSigRoots   = errors.New("snapshot header has no block sig roots")
)

// ResignFile signs a snapshot file in the snapshot dir again, over its header's block sig roots and
// its content hash, replacing the SnapshotSignature docs it had. Migration runs it on every file,
// since v1 signatures cover the merkle root alone.
func (s *Snapshotter) ResignFile(ctx context.Context, filename string) error {
	if _, ok := defracontext.IdentityFrom(ctx); !ok {
		return errNoSigningIdentity
	}
	header, contentHash, err := readSnapshotFile(filepath.Join(s.cfg.Dir, filename))
	if err != nil {
		return fmt.Errorf("%s: %w", filename, err)
	}
	if len(header.BlockSigMerkleRoots) == 0 {
		return fmt.Errorf("%s: %w", filename, errNoBlockSigRoots)
	}
	roots := make([][]byte, 0, len(header.BlockSigMerkleRoots))
	for _, r := range header.BlockSigMerkleRoots {
		b, err := hex.DecodeString(r)
		if err != nil {
			return fmt.Errorf("%s: block sig root %q: %w", filename, r, err)
		}
		roots = append(roots, b)
	}
	s.deleteSnapshotSignatureDoc(ctx, filename)
	return s.signSnapshotWithRoots(ctx, signInput{
		Filename:    filename,
		StartBlock:  header.StartBlock,
		EndBlock:    header.EndBlock,
		Roots:       roots,
		ContentHash: contentHash,
	})
}

// DropSignature deletes a snapshot file's SnapshotSignature docs. Migration runs it for v1 files
// it set aside, so hosts aren't pointed at files that are gone.
func (s *Snapshotter) DropSignature(ctx context.Context, filename string) {
	s.deleteSnapshotSignatureDoc(ctx, filename)
}

// readSnapshotFile returns a snapshot's header and the sha256 of the whole decompressed file.
func readSnapshotFile(path string) (*kvSnapshotHeader, []byte, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, fmt.Errorf("gzip reader: %w", err)
	}
	defer func() { _ = gr.Close() }()
	h := sha256.New()
	r := io.TeeReader(gr, h)

	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, nil, fmt.Errorf("read header length: %w", err)
	}
	headerBytes := make([]byte, binary.BigEndian.Uint32(lenBuf[:]))
	if _, err := io.ReadFull(r, headerBytes); err != nil {
		return nil, nil, fmt.Errorf("read header: %w", err)
	}
	var header kvSnapshotHeader
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return nil, nil, fmt.Errorf("parse header: %w", err)
	}
	if header.Magic != constants.HeaderMagicValue {
		return nil, nil, fmt.Errorf("invalid snapshot magic: %q", header.Magic) //nolint:err113
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		return nil, nil, fmt.Errorf("read payload: %w", err)
	}
	return &header, h.Sum(nil), nil
}

// SnapshotFileVersion returns a snapshot file's payload version, so migration knows which files
// are still v1.
func SnapshotFileVersion(path string) (int, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return 0, fmt.Errorf("gzip reader: %w", err)
	}
	defer func() { _ = gr.Close() }()
	var lenBuf [4]byte
	if _, err := io.ReadFull(gr, lenBuf[:]); err != nil {
		return 0, fmt.Errorf("read header length: %w", err)
	}
	headerBytes := make([]byte, binary.BigEndian.Uint32(lenBuf[:]))
	if _, err := io.ReadFull(gr, headerBytes); err != nil {
		return 0, fmt.Errorf("read header: %w", err)
	}
	var header kvSnapshotHeader
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return 0, fmt.Errorf("parse header: %w", err)
	}
	return header.Version, nil
}
