package defra

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	client "github.com/sourcenetwork/defradb/client"

	shinzoerrors "github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
)

func noopBackoff() func(int) time.Duration {
	return func(int) time.Duration { return 0 }
}

// newCounterRoller builds a roller whose conflict counters record into a
// manual reader, so the tests can assert on the exact counter values the
// production dashboard would see.
func newCounterRoller(t *testing.T) (*ReorgRoller, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	meter := provider.Meter("test")
	retries, err := meter.Int64Counter("shinzo.generator.rollback.conflicts")
	require.NoError(t, err)
	exhausted, err := meter.Int64Counter("shinzo.generator.rollback.conflict.exhausted")
	require.NoError(t, err)
	return &ReorgRoller{
		backoff:           noopBackoff(),
		conflictRetries:   retries,
		conflictExhausted: exhausted,
	}, reader
}

// counterValue collects the reader and returns the summed value of one
// counter and whether the counter was reported at all.
func counterValue(t *testing.T, reader *sdkmetric.ManualReader, name string) (int64, bool) {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &collected))
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != name {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			var total int64
			for _, dp := range sum.DataPoints {
				total += dp.Value
			}
			return total, true
		}
	}
	return 0, false
}

// TestRollbackSoftDeleteDoc_RetriesConflictThenSucceeds pins the transient
// conflict handling: a concurrent purge transaction can conflict with a
// rollback soft-delete, and one conflict must be retried in a fresh delete
// transaction instead of stopping indexing.
func TestRollbackSoftDeleteDoc_RetriesConflictThenSucceeds(t *testing.T) {
	t.Parallel()
	r, reader := newCounterRoller(t)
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

	conflicts, ok := counterValue(t, reader, "shinzo.generator.rollback.conflicts")
	require.True(t, ok, "the retry must be counted")
	assert.Equal(t, int64(1), conflicts)
	_, ok = counterValue(t, reader, "shinzo.generator.rollback.conflict.exhausted")
	assert.False(t, ok, "a recovered conflict must not count as exhausted")
}

// TestRollbackSoftDeleteDoc_FailsImmediatelyOnOtherErrors keeps the
// fail-closed contract: only transaction conflicts are transient. An index
// corruption or any other error must surface on the first attempt, never
// retried into silence.
func TestRollbackSoftDeleteDoc_FailsImmediatelyOnOtherErrors(t *testing.T) {
	t.Parallel()
	r, reader := newCounterRoller(t)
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

	_, ok := counterValue(t, reader, "shinzo.generator.rollback.conflicts")
	assert.False(t, ok, "a non-conflict failure must not count as a conflict")
	_, ok = counterValue(t, reader, "shinzo.generator.rollback.conflict.exhausted")
	assert.False(t, ok)
}

// TestRollbackSoftDeleteDoc_ConflictExhaustionFailsClosed pins the retry
// budget: a conflict persisting through the full budget fails the rollback
// loudly so the caller keeps its stop-indexing behavior.
func TestRollbackSoftDeleteDoc_ConflictExhaustionFailsClosed(t *testing.T) {
	t.Parallel()
	r, reader := newCounterRoller(t)
	calls := 0
	r.deleteFn = func(_ context.Context, _ client.Collection, _ string) (bool, error) {
		calls++
		return false, fmt.Errorf("transaction conflict. Please retry") //nolint:err113
	}

	_, err := r.softDeleteDoc(context.Background(), nil, "TestCollection", "bae-doc-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "persisted through 3 retries")
	assert.Equal(t, rollbackDeleteRetries+1, calls, "the initial attempt plus the full retry budget")

	conflicts, ok := counterValue(t, reader, "shinzo.generator.rollback.conflicts")
	require.True(t, ok)
	assert.Equal(t, int64(rollbackDeleteRetries), conflicts)
	exhausted, ok := counterValue(t, reader, "shinzo.generator.rollback.conflict.exhausted")
	require.True(t, ok)
	assert.Equal(t, int64(1), exhausted)
}

// TestRollbackSoftDeleteDoc_AlreadyGoneIsNoOpSuccess pins the idempotency
// contract of per-document deletes: the range query that selects the docIDs
// excludes soft-deleted documents, so an already-deleted or unresolvable
// document can only mean another actor reached the goal state between
// selection and delete, and a resumed rollback must treat it as a no-op
// success instead of failing closed on its own prior progress.
func TestRollbackSoftDeleteDoc_AlreadyGoneIsNoOpSuccess(t *testing.T) {
	t.Parallel()
	r, reader := newCounterRoller(t)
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
	assert.True(t, shinzoerrors.IsErrDocumentDeleted(errors.New("a document with the given ID has been deleted")))

	_, ok := counterValue(t, reader, "shinzo.generator.rollback.conflicts")
	assert.False(t, ok, "a no-op success must not count as a conflict")
	_, ok = counterValue(t, reader, "shinzo.generator.rollback.conflict.exhausted")
	assert.False(t, ok)
}
