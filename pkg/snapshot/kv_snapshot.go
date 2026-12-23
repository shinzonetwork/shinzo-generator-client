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
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
)

// kvSnapshotVersion is the payload format: 2 is document backup JSON that BasicImport reads.
// Version 1 (raw Badger KVs) is converted with tools/defra-migrate.
const kvSnapshotVersion = 2

// errLinksMissing means the link query didn't return a doc the export is writing.
var errLinksMissing = errors.New("doc missing from its link query")

// kvSnapshotHeader is written at the start of a .kvsnap.gz file.
type kvSnapshotHeader struct {
	Magic               string   `json:"magic"`
	Version             int      `json:"version"`
	StartBlock          int64    `json:"start_block"`
	EndBlock            int64    `json:"end_block"`
	CreatedAt           string   `json:"created_at"`
	BlockSigMerkleRoots []string `json:"block_sig_merkle_roots,omitempty"`
}

// createKVSnapshot exports the documents of a block range to a binary file.
func (s *Snapshotter) createKVSnapshot(ctx context.Context, startBlock, endBlock int64) error {
	filename := fmt.Sprintf("snapshot_%d_%d.kvsnap.gz", startBlock, endBlock)
	filePath := filepath.Join(s.cfg.Dir, filename)

	roots, contentHash, err := s.writeKVSnapshotFile(ctx, filePath, startBlock, endBlock)
	if err != nil {
		return err
	}

	in := signInput{Filename: filename, StartBlock: startBlock, EndBlock: endBlock, Roots: roots, ContentHash: contentHash}
	if err := s.signSnapshotWithRoots(ctx, in); err != nil {
		return fmt.Errorf("snapshot signing failed for %s: %w", filename, err)
	}

	return nil
}

// writeKVSnapshotFile writes the snapshot to a temp file and atomically renames it. It returns the
// block sig roots and the sha256 of the decompressed file.
func (s *Snapshotter) writeKVSnapshotFile(ctx context.Context, filePath string, startBlock, endBlock int64) ([][]byte, []byte, error) {
	tmpPath := filePath + ".tmp"

	f, err := os.Create(filepath.Clean(tmpPath))
	if err != nil {
		return nil, nil, fmt.Errorf("create file: %w", err)
	}

	gw := gzip.NewWriter(f)
	committed := false
	defer func() {
		if !committed {
			_ = gw.Close()
			_ = f.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	roots, err := s.writeKVSnapshotContents(ctx, io.MultiWriter(gw, h), startBlock, endBlock)
	if err != nil {
		return nil, nil, err
	}

	if err := gw.Close(); err != nil {
		return nil, nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(filepath.Clean(tmpPath))
		return nil, nil, err
	}

	committed = true
	if err := os.Rename(filepath.Clean(tmpPath), filepath.Clean(filePath)); err != nil {
		_ = os.Remove(filepath.Clean(tmpPath))
		return nil, nil, err
	}

	return roots, h.Sum(nil), nil
}

// writeKVSnapshotContents writes the length-prefixed header and then the document JSON payload.
func (s *Snapshotter) writeKVSnapshotContents(ctx context.Context, gw io.Writer, startBlock, endBlock int64) ([][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	roots, _, err := s.getBlockSigMerkleRoots(ctx, startBlock, endBlock)
	if err != nil {
		logger.Sugar.Warnf("KV snapshot: failed to get block sig roots: %v", err)
	}

	var rootsHex []string
	for _, r := range roots {
		rootsHex = append(rootsHex, hex.EncodeToString(r))
	}

	header := kvSnapshotHeader{
		Magic:               constants.HeaderMagicValue,
		Version:             kvSnapshotVersion,
		StartBlock:          startBlock,
		EndBlock:            endBlock,
		CreatedAt:           time.Now().UTC().Format(time.RFC3339),
		BlockSigMerkleRoots: rootsHex,
	}
	headerBytes, err := json.Marshal(header)
	if err != nil {
		return nil, fmt.Errorf("marshal header: %w", err)
	}

	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(headerBytes))) //nolint:gosec
	if _, err := gw.Write(lenBuf[:]); err != nil {
		return nil, err
	}
	if _, err := gw.Write(headerBytes); err != nil {
		return nil, err
	}

	totalDocs, err := s.exportCollectionDocs(ctx, gw, startBlock, endBlock)
	if err != nil {
		return nil, err
	}

	logger.Sugar.Infof("KV snapshot written (%d documents)", totalDocs)

	return roots, nil
}

// exportCollectionDocs writes the range's documents as `{<collection>: [<doc incl _docID>]}`,
// the backup JSON BasicImport reads. Collection names and docIDs are resolved via
// chain.GetDocIDsByBlockRange; collections are sorted for deterministic file bytes.
func (s *Snapshotter) exportCollectionDocs(ctx context.Context, w io.Writer, startBlock, endBlock int64) (int, error) {
	if s.converter == nil {
		return 0, fmt.Errorf("chain not initialized")
	}
	docIDsByCollection, err := s.converter.GetDocIDsByBlockRange(ctx, s.defraNode, startBlock, endBlock)
	if err != nil {
		return 0, fmt.Errorf("failed to get docIDs for blocks in range %d-%d: %w", startBlock, endBlock, err)
	}

	collections := make([]string, 0, len(docIDsByCollection))
	for name, docIDs := range docIDsByCollection {
		if len(docIDs) > 0 {
			collections = append(collections, name)
		}
	}
	sort.Strings(collections)

	if _, err := io.WriteString(w, "{"); err != nil {
		return 0, err
	}
	totalDocs := 0
	for i, colName := range collections {
		if i > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return 0, err
			}
		}
		n, err := s.writeCollectionDocs(ctx, w, colName, docIDsByCollection[colName])
		if err != nil {
			return 0, err
		}
		totalDocs += n
		logger.Sugar.Debugf("Exported %d docs for %s", n, colName)
	}
	if _, err := io.WriteString(w, "}"); err != nil {
		return 0, err
	}

	return totalDocs, nil
}

// exportBatchSize is how many docIDs one link query names.
const exportBatchSize = 500

// writeCollectionDocs writes `"<colName>":[...]` with each doc shaped like Go BasicExport output.
func (s *Snapshotter) writeCollectionDocs(ctx context.Context, w io.Writer, colName string, docIDs []string) (int, error) {
	col, err := s.defraNode.DB.GetCollectionByName(ctx, colName)
	if err != nil {
		return 0, fmt.Errorf("get collection %s: %w", colName, err)
	}

	nameJSON, err := json.Marshal(colName)
	if err != nil {
		return 0, err
	}
	if _, err := fmt.Fprintf(w, "%s:[", nameJSON); err != nil {
		return 0, err
	}

	links := linkFieldNames(col)
	for start := 0; start < len(docIDs); start += exportBatchSize {
		batch := docIDs[start:min(start+exportBatchSize, len(docIDs))]
		linkValues, err := s.queryLinks(ctx, linkQuery{Collection: colName, Fields: links, DocIDs: batch})
		if err != nil {
			return 0, err
		}
		for i, rawID := range batch {
			docMap, err := exportDocMap(ctx, col, rawID)
			if err != nil {
				return 0, fmt.Errorf("export %s doc %s: %w", colName, rawID, err)
			}
			maps.Copy(docMap, linkValues[rawID])
			docJSON, err := json.Marshal(docMap)
			if err != nil {
				return 0, err
			}
			if start+i > 0 {
				docJSON = append([]byte{','}, docJSON...)
			}
			if _, err := w.Write(docJSON); err != nil {
				return 0, err
			}
		}
	}

	if _, err := io.WriteString(w, "]"); err != nil {
		return 0, err
	}
	return len(docIDs), nil
}

// linkFieldNames returns a collection's relation ID fields, like _blockID. GetDocument's map leaves
// them out, and without them an import creates docs unlinked and under other docIDs.
func linkFieldNames(col client.Collection) []string {
	var out []string
	for _, f := range col.Version().Fields {
		if f.Kind == client.FieldKind_DocID && f.Name != request.DocIDFieldName {
			out = append(out, f.Name)
		}
	}
	return out
}

// linkQuery is what queryLinks needs.
type linkQuery struct {
	Collection string
	Fields     []string
	DocIDs     []string
}

// queryLinks returns each doc's non-null link fields, by docID. Every docID must come back, so a
// doc never leaves without its links.
func (s *Snapshotter) queryLinks(ctx context.Context, in linkQuery) (map[string]map[string]any, error) {
	if len(in.Fields) == 0 || len(in.DocIDs) == 0 {
		return nil, nil
	}
	ids, err := json.Marshal(in.DocIDs)
	if err != nil {
		return nil, err
	}
	q := fmt.Sprintf(`query { %s(docID: %s) { _docID %s } }`,
		in.Collection, ids, strings.Join(in.Fields, " "))
	res := s.defraNode.DB.ExecRequest(ctx, q)
	if len(res.GQL.Errors) > 0 {
		return nil, fmt.Errorf("query %s links: %w", in.Collection, errors.Join(res.GQL.Errors...))
	}
	raw, err := json.Marshal(res.GQL.Data)
	if err != nil {
		return nil, err
	}
	var data map[string][]map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("decode %s links: %w", in.Collection, err)
	}
	out := make(map[string]map[string]any, len(in.DocIDs))
	for _, doc := range data[in.Collection] {
		id, _ := doc[request.DocIDFieldName].(string)
		vals := map[string]any{}
		for _, f := range in.Fields {
			if v, ok := doc[f]; ok && v != nil {
				vals[f] = v
			}
		}
		out[id] = vals
	}
	for _, id := range in.DocIDs {
		if _, ok := out[id]; !ok {
			return nil, fmt.Errorf("%s doc %s: %w", in.Collection, id, errLinksMissing)
		}
	}
	return out, nil
}

// exportDocMap reads one document as a map with `_docID`/`_docIDNew` set, as BasicExport does.
func exportDocMap(ctx context.Context, col client.Collection, rawID string) (map[string]any, error) {
	docID, err := client.NewDocIDFromString(rawID)
	if err != nil {
		return nil, fmt.Errorf("parse docID: %w", err)
	}
	doc, err := col.GetDocument(ctx, docID)
	if err != nil {
		return nil, fmt.Errorf("get document: %w", err)
	}
	docMap, err := doc.ToMap()
	if err != nil {
		return nil, fmt.Errorf("document to map: %w", err)
	}
	// A field the doc never had reads back as nil, and importing it as null changes the docID.
	maps.DeleteFunc(docMap, func(_ string, v any) bool { return v == nil })
	docMap[request.DocIDFieldName] = rawID
	docMap[request.NewDocIDFieldName] = rawID
	return docMap, nil
}
