package defra

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	client "github.com/sourcenetwork/defradb/client"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra/mutationgate"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
)

func noopBackoff() func(int) time.Duration {
	return func(int) time.Duration { return 0 }
}

// TestRollbackSoftDeleteChunk_RetriesConflictThenSucceeds pins the transient
// conflict handling: a concurrent purge transaction can conflict with a
// rollback soft-delete, and one conflict must be retried in a fresh delete
// transaction instead of stopping indexing.
func TestRollbackSoftDeleteChunk_RetriesConflictThenSucceeds(t *testing.T) {
	t.Parallel()
	r := &ReorgRoller{backoff: noopBackoff()}
	calls := 0
	r.deleteFn = func(_ context.Context, _ client.Collection, _ map[string]any) (int64, error) {
		calls++
		if calls == 1 {
			return 0, fmt.Errorf("transaction conflict. Please retry") //nolint:err113
		}
		return 3, nil
	}

	err := r.softDeleteChunk(context.Background(), nil, "TestCollection", map[string]any{}, 3)
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Equal(t, int64(1), r.ConflictRetries())
	assert.Equal(t, int64(0), r.ConflictExhausted())
}

// TestRollbackSoftDeleteChunk_FailsImmediatelyOnOtherErrors keeps the
// fail-closed contract: only transaction conflicts are transient. An index
// corruption or any other error must surface on the first attempt, never
// retried into silence.
func TestRollbackSoftDeleteChunk_FailsImmediatelyOnOtherErrors(t *testing.T) {
	t.Parallel()
	r := &ReorgRoller{backoff: noopBackoff()}
	calls := 0
	r.deleteFn = func(_ context.Context, _ client.Collection, _ map[string]any) (int64, error) {
		calls++
		return 0, fmt.Errorf("corrupted index: delete and recreate the index") //nolint:err113
	}

	err := r.softDeleteChunk(context.Background(), nil, "TestCollection", map[string]any{}, 3)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "soft-delete documents from TestCollection")
	assert.Contains(t, err.Error(), "corrupted index")
	assert.Equal(t, 1, calls, "a non-conflict error must not be retried")
	assert.Equal(t, int64(0), r.ConflictRetries())
}

// TestRollbackSoftDeleteChunk_ConflictExhaustionFailsClosed pins the retry
// budget: a conflict persisting through the full budget fails the rollback
// loudly so the caller keeps its stop-indexing behavior.
func TestRollbackSoftDeleteChunk_ConflictExhaustionFailsClosed(t *testing.T) {
	t.Parallel()
	r := &ReorgRoller{backoff: noopBackoff()}
	calls := 0
	r.deleteFn = func(_ context.Context, _ client.Collection, _ map[string]any) (int64, error) {
		calls++
		return 0, fmt.Errorf("transaction conflict. Please retry") //nolint:err113
	}

	err := r.softDeleteChunk(context.Background(), nil, "TestCollection", map[string]any{}, 3)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "persisted through 3 retries")
	assert.Equal(t, rollbackDeleteRetries+1, calls, "the initial attempt plus the full retry budget")
	assert.Equal(t, int64(rollbackDeleteRetries), r.ConflictRetries())
	assert.Equal(t, int64(1), r.ConflictExhausted())
}

// TestRollbackBlocks_WaitsForMutationGate reproduces the incident shape
// deterministically: while a maintenance path holds the mutation gate (here
// standing in for a prune purge in progress), the rollback must wait, and it
// must soft-delete the verified orphan once the gate frees.
func TestRollbackBlocks_WaitsForMutationGate(t *testing.T) {
	t.Parallel()
	td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))

	handler, err := NewBlockHandler(td.Node, 1000)
	require.NoError(t, err)

	converter := newTestConverter(t)
	roller, err := NewReorgRoller(td.Node, converter)
	require.NoError(t, err)

	g := mutationgate.NewGate()
	roller.SetMutationGate(g)

	ctx := ctxWithIdentity(t)
	_, err = handler.Store(ctx, buildGroups(t, mockBlock("0x834"), nil, nil)) // 2100
	require.NoError(t, err)
	_, err = handler.Store(ctx, buildGroups(t, mockBlock("0x835"), nil, nil)) // 2101, the orphan
	require.NoError(t, err)

	release, err := g.Acquire(context.Background())
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		done <- roller.RollbackBlocks(ctx, 2101, 2101, rollbackChainHashes(2101))
	}()

	select {
	case err := <-done:
		t.Fatalf("rollback ran while the gate was held: %v", err)
	case <-time.After(200 * time.Millisecond): //nolint:mnd
	}

	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("rollback did not complete after the gate was released")
	}

	// The orphan was soft-deleted: default queries exclude soft-deleted
	// documents, so the height reports as no longer stored.
	stored, err := roller.GetStoredBlockHash(ctx, 2101)
	require.NoError(t, err)
	assert.Empty(t, stored, "the verified orphan must be soft-deleted once the rollback runs")
}
