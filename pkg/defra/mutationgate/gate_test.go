package mutationgate_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra/mutationgate"
)

func TestGate_AcquireExcludesTryAcquire(t *testing.T) {
	t.Parallel()
	g := mutationgate.NewGate()
	ctx := context.Background()

	release, err := g.Acquire(ctx)
	require.NoError(t, err)
	require.NotNil(t, release)

	_, err = g.TryAcquire(ctx, 20*time.Millisecond)
	require.ErrorIs(t, err, mutationgate.ErrGateHeld)

	release()

	release2, err := g.TryAcquire(ctx, time.Second)
	require.NoError(t, err)
	require.NotNil(t, release2)
	release2()

	assert.Equal(t, int64(1), g.Blocking(), "only the Acquire call counts as blocking")
	assert.GreaterOrEqual(t, g.Deferrals(), int64(1), "the timed-out TryAcquire must be counted")
}

func TestGate_TryAcquireWaitsForRelease(t *testing.T) {
	t.Parallel()
	g := mutationgate.NewGate()
	ctx := context.Background()

	release, err := g.Acquire(ctx)
	require.NoError(t, err)

	go func() {
		time.Sleep(50 * time.Millisecond) //nolint:mnd
		release()
	}()

	release2, err := g.TryAcquire(ctx, time.Second)
	require.NoError(t, err, "a release inside the wait window must satisfy the acquire")
	require.NotNil(t, release2)
	release2()
}

func TestGate_AcquireRespectsContextCancel(t *testing.T) {
	t.Parallel()
	g := mutationgate.NewGate()

	release, err := g.Acquire(context.Background())
	require.NoError(t, err)
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = g.Acquire(ctx)
	require.ErrorIs(t, err, context.Canceled)

	_, err = g.TryAcquire(ctx, time.Second)
	require.ErrorIs(t, err, context.Canceled)
}

func TestGate_TryAcquireZeroTimeoutGrantsFreeGate(t *testing.T) {
	t.Parallel()
	g := mutationgate.NewGate()

	release, err := g.TryAcquire(context.Background(), 0)
	require.NoError(t, err, "a free gate must grant immediately even with a zero timeout")
	require.NotNil(t, release)
	release()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = g.TryAcquire(ctx, 0)
	require.ErrorIs(t, err, context.Canceled)
}
