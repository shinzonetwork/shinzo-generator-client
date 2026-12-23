package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defracontext"
	node "github.com/shinzonetwork/shinzo-generator-client/pkg/defrasdk"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/sourcenetwork/defradb/acp/identity"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/crypto"
)

// SnapshotSignatureData holds the cryptographic signature for a snapshot file.
//
//nolint:revive // name is intentionally descriptive; renaming would break external references
type SnapshotSignatureData struct {
	Version             int      `json:"version"`
	SnapshotFile        string   `json:"snapshot_file"`
	StartBlock          int64    `json:"start_block"`
	EndBlock            int64    `json:"end_block"`
	MerkleRoot          string   `json:"merkle_root"`
	BlockCount          int      `json:"block_count"`
	SignatureType       string   `json:"signature_type"`
	SignatureIdentity   string   `json:"signature_identity"`
	SignatureValue      string   `json:"signature_value"`
	CreatedAt           string   `json:"created_at"`
	BlockSigMerkleRoots []string `json:"block_sig_merkle_roots,omitempty"`
}

// SnapshotSigningMessage is what a snapshot signature signs: the merkle root, then the sha256 of
// the decompressed file. The hash isn't stored, a host recomputes it from the file it downloaded,
// and it covers the header so the block range is signed too.
func SnapshotSigningMessage(merkleRoot, contentHash []byte) []byte {
	msg := make([]byte, 0, len(merkleRoot)+len(contentHash))
	return append(append(msg, merkleRoot...), contentHash...)
}

// ComputeSnapshotMerkleRoot computes a Merkle root from per-block block signature
// Merkle roots. The input must be sorted by block number (ascending).
// This mirrors the algorithm in defradb/internal/core/block/block_signing.go.
func ComputeSnapshotMerkleRoot(blockSigMerkleRoots [][]byte) []byte {
	if len(blockSigMerkleRoots) == 0 {
		return nil
	}

	hashes := make([][]byte, len(blockSigMerkleRoots))
	for i, root := range blockSigMerkleRoots {
		hash := sha256.Sum256(root)
		hashes[i] = hash[:]
	}

	combined := make([]byte, 64) //nolint:mnd
	for len(hashes) > 1 {
		newLen := (len(hashes) + 1) / 2 //nolint:mnd
		newHashes := make([][]byte, 0, newLen)
		for i := 0; i < len(hashes); i += 2 { //nolint:mnd
			if i+1 < len(hashes) {
				copy(combined[:32], hashes[i])   //nolint:mnd
				copy(combined[32:], hashes[i+1]) //nolint:mnd
				hash := sha256.Sum256(combined)
				newHashes = append(newHashes, hash[:])
			} else {
				newHashes = append(newHashes, hashes[i])
			}
		}
		hashes = newHashes
	}

	return hashes[0]
}

// getBlockSigMerkleRoots queries DefraDB for block signature Merkle roots
// in the given block range, returned sorted by blockNumber ASC.
func (s *Snapshotter) getBlockSigMerkleRoots(ctx context.Context, startBlock, endBlock int64) (roots [][]byte, count int, err error) {
	query := fmt.Sprintf(
		`query { %s(filter: {blockNumber: {_geq: %d, _leq: %d}}, order: {blockNumber: ASC}) { merkleRoot } }`,
		s.blockSigCollection, startBlock, endBlock,
	)

	result := s.defraNode.DB.ExecRequest(ctx, query)
	if len(result.GQL.Errors) > 0 {
		return nil, 0, fmt.Errorf("query block signatures: %w", result.GQL.Errors[0]) //nolint: err113
	}

	data, ok := result.GQL.Data.(map[string]any)
	if !ok {
		return nil, 0, nil
	}

	raw := data[s.blockSigCollection]
	if raw == nil {
		return nil, 0, nil
	}

	var docs []map[string]any
	switch typed := raw.(type) {
	case []any:
		for _, d := range typed {
			if m, ok := d.(map[string]any); ok {
				docs = append(docs, m)
			}
		}
	case []map[string]any:
		docs = typed
	default:
		return nil, 0, nil
	}

	roots = make([][]byte, 0, len(docs))
	for _, doc := range docs {
		mrStr, ok := doc[constants.MerkleRootFieldName].(string)
		if !ok || mrStr == "" {
			continue
		}
		mrBytes, hexErr := hex.DecodeString(mrStr)
		if hexErr != nil {
			logger.Sugar.Warnf("Snapshot signing: invalid merkleRoot hex %q: %v", mrStr, hexErr)
			continue
		}
		roots = append(roots, mrBytes)
	}

	return roots, len(docs), nil
}

// signMerkleRoot signs the given Merkle root using the identity from context.
// Returns signature type, identity string, and signature bytes.
func signMerkleRoot(ctx context.Context, merkleRoot []byte) (sigType, sigIdentity string, sigValue []byte, err error) {
	rawIdent, ok := defracontext.IdentityFrom(ctx)
	if !ok {
		return "", "", nil, fmt.Errorf("no identity in context") //nolint: err113
	}

	fullIdent, ok := rawIdent.(identity.FullIdentity)
	if !ok {
		return "", "", nil, fmt.Errorf("identity is not a full identity (no private key)") //nolint: err113
	}

	switch fullIdent.PrivateKey().Type() { //nolint:exhaustive // unsupported key types handled by default case
	case crypto.KeyTypeSecp256k1:
		sigType = constants.Secp256k1ValueString
	case crypto.KeyTypeEd25519:
		sigType = constants.Ed25519ValueString
	default:
		return "", "", nil, fmt.Errorf("unsupported key type: %v", fullIdent.PrivateKey().Type()) //nolint: err113
	}

	sigValue, err = fullIdent.PrivateKey().Sign(merkleRoot)
	if err != nil {
		return "", "", nil, fmt.Errorf("sign merkle root: %w", err)
	}

	sigIdentity = fullIdent.PublicKey().String()
	return sigType, sigIdentity, sigValue, nil
}

// createSnapshotSignatureDoc creates a SnapshotSignature document in DefraDB.
func (s *Snapshotter) createSnapshotSignatureDoc(ctx context.Context, sig *SnapshotSignatureData) error {
	txn, err := s.defraNode.DB.NewTxn(false)
	if err != nil {
		return fmt.Errorf("new txn: %w", err)
	}

	col, err := txn.GetCollectionByName(ctx, s.snapshotSigCollection)
	if err != nil {
		txn.Discard()
		return fmt.Errorf("get collection: %w", err)
	}

	data := map[string]any{
		"startBlock":                         sig.StartBlock,
		"endBlock":                           sig.EndBlock,
		constants.MerkleRootFieldName:        sig.MerkleRoot,
		"blockCount":                         sig.BlockCount,
		constants.SignatureTypeFieldName:     sig.SignatureType,
		constants.SignatureIdentityFieldName: sig.SignatureIdentity,
		constants.SignatureValueFieldName:    sig.SignatureValue,
		"snapshotFile":                       sig.SnapshotFile,
		constants.CreatedAtFieldName:         sig.CreatedAt,
		"blockSigMerkleRoots":                sig.BlockSigMerkleRoots,
	}

	doc, err := client.NewDocFromMap(ctx, data, col.Version())
	if err != nil {
		txn.Discard()
		return fmt.Errorf("create doc from map: %w", err)
	}

	if err := col.AddDocument(ctx, doc); err != nil {
		txn.Discard()
		return fmt.Errorf("create doc: %w", err)
	}

	if err := txn.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	return nil
}

// QuerySnapshotSignatures queries DefraDB for all SnapshotSignature documents,
// and returns them keyed by snapshot filename for easy lookup.
func QuerySnapshotSignatures(ctx context.Context, defraNode *node.Node, snapshotSigCollection string) (map[string]*SnapshotSignatureData, error) {
	if snapshotSigCollection == "" {
		return nil, nil // nolint:nilnil // This is a legitimate empty result, not an error.
	}

	docs, err := fetchSnapshotSignatureDocs(ctx, defraNode, snapshotSigCollection)
	if err != nil {
		return nil, err
	}

	sigs := make(map[string]*SnapshotSignatureData, len(docs))
	for _, doc := range docs {
		sig := parseSnapshotSignatureDoc(doc)
		if sig.SnapshotFile != "" {
			sigs[sig.SnapshotFile] = sig
		}
	}

	return sigs, nil
}

// fetchSnapshotSignatureDocs executes the GraphQL query and returns raw documents.
func fetchSnapshotSignatureDocs(ctx context.Context, defraNode *node.Node, snapshotSigCollection string) ([]map[string]any, error) {
	query := fmt.Sprintf(
		`query { %s { startBlock endBlock merkleRoot blockCount signatureType signatureIdentity signatureValue snapshotFile createdAt blockSigMerkleRoots } }`,
		snapshotSigCollection,
	)

	result := defraNode.DB.ExecRequest(ctx, query)
	if len(result.GQL.Errors) > 0 {
		return nil, fmt.Errorf("query snapshot signatures: %w", result.GQL.Errors[0])
	}

	data, ok := result.GQL.Data.(map[string]any)
	if !ok {
		return nil, nil
	}

	raw := data[snapshotSigCollection]
	if raw == nil {
		return nil, nil
	}

	var docs []map[string]any
	switch typed := raw.(type) {
	case []any:
		for _, d := range typed {
			if m, ok := d.(map[string]any); ok {
				docs = append(docs, m)
			}
		}
	case []map[string]any:
		docs = typed
	}

	return docs, nil
}

// parseSnapshotSignatureDoc maps a raw GraphQL document to a SnapshotSignatureData.
func parseSnapshotSignatureDoc(doc map[string]any) *SnapshotSignatureData {
	sig := &SnapshotSignatureData{Version: 1}

	if v, ok := doc["snapshotFile"].(string); ok {
		sig.SnapshotFile = v
	}
	if v, ok := doc["startBlock"].(int64); ok {
		sig.StartBlock = v
	}
	if v, ok := doc["endBlock"].(int64); ok {
		sig.EndBlock = v
	}
	if v, ok := doc[constants.MerkleRootFieldName].(string); ok {
		sig.MerkleRoot = v
	}
	if v, ok := doc["blockCount"].(int64); ok {
		sig.BlockCount = int(v)
	}
	if v, ok := doc[constants.SignatureTypeFieldName].(string); ok {
		sig.SignatureType = v
	}
	if v, ok := doc[constants.SignatureIdentityFieldName].(string); ok {
		sig.SignatureIdentity = v
	}
	if v, ok := doc[constants.SignatureValueFieldName].(string); ok {
		sig.SignatureValue = v
	}
	if v, ok := doc[constants.CreatedAtFieldName].(string); ok {
		sig.CreatedAt = v
	}

	sig.BlockSigMerkleRoots = parseBlockSigMerkleRoots(doc["blockSigMerkleRoots"])

	return sig
}

// parseBlockSigMerkleRoots extracts the blockSigMerkleRoots field from a raw document value.
func parseBlockSigMerkleRoots(raw any) []string {
	if raw == nil {
		return nil
	}
	switch typed := raw.(type) {
	case []any:
		roots := make([]string, 0, len(typed))
		for _, item := range typed {
			if s, ok := item.(string); ok {
				roots = append(roots, s)
			}
		}
		return roots
	case []string:
		return typed
	default:
		return nil
	}
}

// signInput is what signSnapshotWithRoots needs.
type signInput struct {
	Filename   string
	StartBlock int64
	EndBlock   int64
	// Roots are the pre-queried block sig roots, so a concurrent block commit can't change them.
	Roots       [][]byte
	ContentHash []byte
}

// signSnapshotWithRoots signs a snapshot over its block sig roots and content hash.
func (s *Snapshotter) signSnapshotWithRoots(ctx context.Context, in signInput) error {
	startBlock, endBlock, roots := in.StartBlock, in.EndBlock, in.Roots
	if len(roots) == 0 {
		logger.Sugar.Warnf("Snapshot signing: no block signatures found for blocks %d-%d, skipping signing", startBlock, endBlock)
		return nil
	}

	// Compute snapshot Merkle root
	snapshotRoot := ComputeSnapshotMerkleRoot(roots)
	if snapshotRoot == nil {
		return fmt.Errorf("failed to compute snapshot merkle root") //nolint: err113
	}

	// Sign
	sigType, sigIdentity, sigValue, err := signMerkleRoot(ctx, SnapshotSigningMessage(snapshotRoot, in.ContentHash))
	if err != nil {
		logger.Sugar.Warnf("Snapshot signing: %v, skipping signing", err)
		return nil
	}

	// Convert block sig roots to hex strings for storage
	blockSigRootStrs := make([]string, len(roots))
	for i, r := range roots {
		blockSigRootStrs[i] = hex.EncodeToString(r)
	}

	sig := &SnapshotSignatureData{
		Version:             1,
		SnapshotFile:        in.Filename,
		StartBlock:          startBlock,
		EndBlock:            endBlock,
		MerkleRoot:          hex.EncodeToString(snapshotRoot),
		BlockCount:          len(roots),
		SignatureType:       sigType,
		SignatureIdentity:   sigIdentity,
		SignatureValue:      hex.EncodeToString(sigValue),
		CreatedAt:           time.Now().UTC().Format(time.RFC3339),
		BlockSigMerkleRoots: blockSigRootStrs,
	}

	if err := s.createSnapshotSignatureDoc(ctx, sig); err != nil {
		logger.Sugar.Warnf("Snapshot signing: failed to create DefraDB document: %v", err)
		// Don't fail the whole operation - sidecar was written successfully
	}

	logger.Sugar.Infof("Snapshot signed: %s (merkle: %s, blocks: %d, signer: %s)",
		in.Filename, sig.MerkleRoot[:16]+"...", len(roots), sigIdentity[:16]+"...")
	return nil
}
