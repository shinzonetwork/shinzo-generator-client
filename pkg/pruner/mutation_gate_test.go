package pruner

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra/mutationgate"
)

func TestTimedCycle_DefersWhileGateHeld(t *testing.T) {
	p := NewPruner(&config.PrunerConfig{Enabled: true}, nil, nil)
	g := mutationgate.NewGate()
	p.SetGate(g)
	p.gateTimeout = 20 * time.Millisecond
	ctx := context.Background()

	release, err := g.Acquire(ctx)
	require.NoError(t, err)

	ran := false
	err = p.timedCycle(ctx, func(context.Context) error {
		ran = true
		return nil
	})
	assert.ErrorIs(t, err, ErrGateDeferred)
	assert.False(t, ran, "a deferred cycle must not run its operation")
	assert.Equal(t, int64(1), p.GetMetrics().TotalGateDeferrals)

	release()

	err = p.timedCycle(ctx, func(context.Context) error {
		ran = true
		return nil
	})
	require.NoError(t, err)
	assert.True(t, ran)
	assert.Equal(t, int64(1), p.GetMetrics().TotalGateDeferrals, "the successful cycle must not count as a deferral")
}

func TestLoopCycle_StartupCleanupDeferralKeepsFlag(t *testing.T) {
	p := NewPruner(&config.PrunerConfig{Enabled: true, MaxBlocks: 2}, nil, nil)
	g := mutationgate.NewGate()
	p.SetGate(g)
	p.gateTimeout = 20 * time.Millisecond
	ctx := context.Background()

	release, err := g.Acquire(ctx)
	require.NoError(t, err)

	require.NoError(t, p.loopCycle(ctx))
	assert.False(t, p.startupCleanupDone,
		"a deferred startup cleanup must not open the counted drain: the next tick retries it")

	release()

	require.NoError(t, p.loopCycle(ctx))
	assert.True(t, p.startupCleanupDone)
}

func TestGateCycle_CountsDeferrals(t *testing.T) {
	p := NewPruner(&config.PrunerConfig{Enabled: true}, nil, nil)
	g := mutationgate.NewGate()
	p.SetGate(g)
	p.gateTimeout = 10 * time.Millisecond

	release, err := g.Acquire(context.Background())
	require.NoError(t, err)
	defer release()

	_, err = p.gateCycle(context.Background())
	require.ErrorIs(t, err, ErrGateDeferred)
	assert.Equal(t, int64(1), p.GetMetrics().TotalGateDeferrals)
}

func TestGate_NilGateKeepsPathsUngated(t *testing.T) {
	p := NewPruner(&config.PrunerConfig{Enabled: true}, nil, nil)

	release, err := p.gateCycle(context.Background())
	require.NoError(t, err)
	require.NotNil(t, release)
	release()

	release, err = p.gateBlocking(context.Background())
	require.NoError(t, err)
	require.NotNil(t, release)
	release()
}
