package defra

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/stretchr/testify/require"
)

type sigDoc struct {
	DocID             string `json:"_docID"`
	SignatureIdentity string `json:"signatureIdentity"`
}

// blockSigs returns the BlockSignature docs stored for a block.
func blockSigs(t *testing.T, h *BlockHandler, col string, block int64) []sigDoc {
	t.Helper()
	q := fmt.Sprintf("query { %s(filter: {blockNumber: {_eq: %d}}) { _docID signatureIdentity } }", col, block)
	res := h.db.ExecRequest(context.Background(), q)
	require.Empty(t, res.GQL.Errors)
	raw, err := json.Marshal(res.GQL.Data)
	require.NoError(t, err)
	var data map[string][]sigDoc
	require.NoError(t, json.Unmarshal(raw, &data))
	return data[col]
}

func TestResignBlock(t *testing.T) {
	cols := evm.NewCollectionNames(evm.DefaultCollectionPrefix)

	tests := []struct {
		name     string
		badOld   bool
		wantErr  bool
		wantSigs int
	}{
		{name: "replaces old signature", wantSigs: 1},
		{name: "bad old signature docID", badOld: true, wantErr: true, wantSigs: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := testutils.SetupTestDefraDB(t, cols)
			h, err := NewBlockHandler(td.Node, 1000)
			require.NoError(t, err)
			tracker := &mockDocIDTracker{}
			h.SetDocIDTracker(tracker)

			block := mockBlock("0x7D0") // 2000
			tx := mockTransaction("0xddd1000000000000000000000000000000000000000000000000000000000001", "2000")
			receipt := mockReceipt("0xddd1000000000000000000000000000000000000000000000000000000000001", "0x7D0")
			_, err = h.Store(ctxWithIdentity(t), buildGroups(t, block, []*evm.Transaction{tx}, []*evm.TransactionReceipt{receipt}))
			require.NoError(t, err)
			require.Len(t, tracker.trackedResults, 1)
			stored := tracker.trackedResults[0]
			require.NotEmpty(t, stored.BlockSignatureID)
			before := blockSigs(t, h, cols.BlockSignature, 2000)
			require.Len(t, before, 1)

			docIDs := []string{stored.BlockID}
			colNames := []string{cols.Block}
			for col, ids := range stored.OtherDocIDs {
				docIDs = append(docIDs, ids...)
				colNames = append(colNames, col)
			}
			old := stored.BlockSignatureID
			if tt.badOld {
				old = "not-a-docid"
			}

			err = h.ResignBlock(ctxWithIdentity(t), ResignInput{
				BlockNumber:         2000,
				BlockHash:           block.Hash,
				DocIDs:              docIDs,
				Collections:         colNames,
				SignatureCollection: cols.BlockSignature,
				OldSignatures:       []string{old},
			})
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			after := blockSigs(t, h, cols.BlockSignature, 2000)
			require.Len(t, after, tt.wantSigs)
			if tt.wantErr {
				return
			}
			require.NotEqual(t, before[0].DocID, after[0].DocID)
			require.NotEqual(t, before[0].SignatureIdentity, after[0].SignatureIdentity, "signed by the new identity")
		})
	}
}
