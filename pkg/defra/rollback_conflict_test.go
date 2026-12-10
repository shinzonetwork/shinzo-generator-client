package defra

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	client "github.com/sourcenetwork/defradb/client"

	shinzoerrors "github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
)

func noopBackoff() func(int) time.Duration {
	return func(int) time.Duration { return 0 }
}

// TestRollbackSoftDeleteDoc_RetriesConflictThenSucceeds pins the transient
// conflict handling: a concurrent purge transaction can conflict with a
// rollback soft-delete, and one conflict must be retried in a fresh delete
// transaction instead of stopping indexing.
func TestRollbackSoftDeleteDoc_RetriesConflictThenSucceeds(t *testing.T) {
	t.Parallel()
	r := &ReorgRoller{backoff: noopBackoff()}
	calls := 0
	r.deleteFn = func(_ context.Context, _ client.Collection, _ string) (bool, error) {
		calls++
		if calls == 1 {
			return false, fmt.Errorf("transaction conflict. Please retry") //nolint:err113
		}
		return true, nil
	}

	gone, err := r.softDeleteDoc(context.Background(), nil, "TestCollection", "bae-doc-1")
	require.NoError(t, err)
	assert.False(t, gone)
	assert.Equal(t, 2, calls)
	assert.Equal(t, int64(1), r.conflictRetries.Load())
	assert.Equal(t, int64(0), r.conflictExhausted.Load())
}

// TestRollbackSoftDeleteDoc_FailsImmediatelyOnOtherErrors keeps the
// fail-closed contract: only transaction conflicts are transient. An index
// corruption or any other error must surface on the first attempt, never
// retried into silence.
func TestRollbackSoftDeleteDoc_FailsImmediatelyOnOtherErrors(t *testing.T) {
	t.Parallel()
	r := &ReorgRoller{backoff: noopBackoff()}
	calls := 0
	r.deleteFn = func(_ context.Context, _ client.Collection, _ string) (bool, error) {
		calls++
		return false, fmt.Errorf("corrupted index: delete and recreate the index") //nolint:err113
	}

	_, err := r.softDeleteDoc(context.Background(), nil, "TestCollection", "bae-doc-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "soft-delete document bae-doc-1 from TestCollection")
	assert.Contains(t, err.Error(), "corrupted index")
	assert.Equal(t, 1, calls, "a non-conflict error must not be retried")
	assert.Equal(t, int64(0), r.conflictRetries.Load())
}

// TestRollbackSoftDeleteDoc_ConflictExhaustionFailsClosed pins the retry
// budget: a conflict persisting through the full budget fails the rollback
// loudly so the caller keeps its stop-indexing behavior.
func TestRollbackSoftDeleteDoc_ConflictExhaustionFailsClosed(t *testing.T) {
	t.Parallel()
	r := &ReorgRoller{backoff: noopBackoff()}
	calls := 0
	r.deleteFn = func(_ context.Context, _ client.Collection, _ string) (bool, error) {
		calls++
		return false, fmt.Errorf("transaction conflict. Please retry") //nolint:err113
	}

	_, err := r.softDeleteDoc(context.Background(), nil, "TestCollection", "bae-doc-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "persisted through 3 retries")
	assert.Equal(t, rollbackDeleteRetries+1, calls, "the initial attempt plus the full retry budget")
	assert.Equal(t, int64(rollbackDeleteRetries), r.conflictRetries.Load())
	assert.Equal(t, int64(1), r.conflictExhausted.Load())
}

// TestRollbackSoftDeleteDoc_AlreadyGoneIsNoOpSuccess pins the idempotency
// contract of per-document deletes: the range query that selects the docIDs
// excludes soft-deleted documents, so an already-deleted or unresolvable
// document can only mean another actor reached the goal state between
// selection and delete, and a resumed rollback must treat it as a no-op
// success instead of failing closed on its own prior progress.
func TestRollbackSoftDeleteDoc_AlreadyGoneIsNoOpSuccess(t *testing.T) {
	t.Parallel()
	r := &ReorgRoller{backoff: noopBackoff()}
	calls := 0
	r.deleteFn = func(_ context.Context, _ client.Collection, docID string) (bool, error) {
		calls++
		if docID == "bae-doc-1" {
			return false, client.ErrDocumentNotFoundOrNotAuthorized
		}
		return false, errors.New("a document with the given ID has been deleted") //nolint:err113
	}

	gone, err := r.softDeleteDoc(context.Background(), nil, "TestCollection", "bae-doc-1")
	require.NoError(t, err)
	assert.True(t, gone, "not-found must classify as a no-op success")

	gone, err = r.softDeleteDoc(context.Background(), nil, "TestCollection", "bae-doc-2")
	require.NoError(t, err)
	assert.True(t, gone, "already-deleted must classify as a no-op success")

	assert.Equal(t, 2, calls)
	assert.Equal(t, int64(0), r.conflictRetries.Load())
	assert.True(t, shinzoerrors.IsErrDocumentDeleted(errors.New("a document with the given ID has been deleted")))
}
