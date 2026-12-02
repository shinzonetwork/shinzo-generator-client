// Package mutationgate provides the shared gate that serializes the local
// DefraDB mutation paths the store's own transaction layer cannot order:
// the reorg rollback's soft-deletes and the pruner's purge cycles. Both run
// as separate transactions over the same embedded store, and overlapping
// them can surface a transaction conflict that stops indexing.
package mutationgate

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// ErrGateHeld reports a TryAcquire timeout: the gate is held by another
// maintenance path and the caller should defer its work to a later cycle.
var ErrGateHeld = errors.New("mutation gate held by another maintenance path")

// Gate serializes mutually exclusive DefraDB maintenance paths. It is a
// single-slot gate, not a general lock:
//
//   - The rollback path uses Acquire and blocks until the current purge
//     cycle ends, giving rollback priority without starving it.
//   - The prune paths use TryAcquire with a short timeout and defer their
//     cycle to the next tick while a rollback holds the gate.
//
// The gate is not reentrant: acquire exactly once per call path, at the
// outermost entry point. Acquire and TryAcquire both release through the
// returned function, which is safe to call regardless of which acquire
// granted it.
type Gate struct {
	ch chan struct{}

	// blocking counts the Acquire calls that were granted; deferrals counts
	// the TryAcquire calls that timed out. Both are observability counters.
	blocking  atomic.Int64
	deferrals atomic.Int64
}

// NewGate creates a free gate.
func NewGate() *Gate {
	return &Gate{ch: make(chan struct{}, 1)}
}

// Acquire blocks until the gate is free or ctx is done, and returns the
// release function. Used by paths that must proceed regardless of how long
// a running purge cycle still needs, such as the reorg rollback.
func (g *Gate) Acquire(ctx context.Context) (func(), error) {
	select {
	case g.ch <- struct{}{}:
		g.blocking.Add(1)
		return g.release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TryAcquire takes the gate once it frees within timeout, and returns the
// release function. It returns ErrGateHeld when the timeout elapses first,
// so callers can defer bounded work (a prune cycle) to a later tick instead
// of queueing behind the holder. A free gate grants immediately regardless
// of the timeout, and a cancelled ctx returns the context error.
func (g *Gate) TryAcquire(ctx context.Context, timeout time.Duration) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A free gate grants without consulting the timer: with timeout 0 both
	// select branches below would be ready and the grant would be random.
	select {
	case g.ch <- struct{}{}:
		return g.release, nil
	default:
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case g.ch <- struct{}{}:
		return g.release, nil
	case <-timer.C:
		g.deferrals.Add(1)
		return nil, ErrGateHeld
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// release returns one slot to the gate.
func (g *Gate) release() { <-g.ch }

// Blocking reports how many blocking acquisitions were granted so far.
func (g *Gate) Blocking() int64 { return g.blocking.Load() }

// Deferrals reports how many TryAcquire calls timed out so far.
func (g *Gate) Deferrals() int64 { return g.deferrals.Load() }
