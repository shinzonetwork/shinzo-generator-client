package indexer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/pruner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func newManualReaderMeter(t *testing.T) (*sdkmetric.ManualReader, metric.Meter) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		require.NoError(t, provider.Shutdown(context.Background()))
	})
	return reader, provider.Meter("test")
}

func collectServiceMetrics(t *testing.T, reader *sdkmetric.ManualReader) []metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	var metrics []metricdata.Metrics
	for _, sm := range rm.ScopeMetrics {
		metrics = append(metrics, sm.Metrics...)
	}
	return metrics
}

func metricByName(t *testing.T, metrics []metricdata.Metrics, name string) metricdata.Metrics {
	t.Helper()
	for _, m := range metrics {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("metric %q not found", name)
	return metricdata.Metrics{}
}

func TestServiceMetrics_PrunerCycleDuration(t *testing.T) {
	t.Parallel()
	reader, meter := newManualReaderMeter(t)
	sm := newServiceMetrics(meter)

	events := []pruner.CycleEvent{
		{Duration: 12 * time.Millisecond},
		{Blocks: 2, Duration: 1500 * time.Microsecond},
		{Duration: 0},
		{Err: errors.New("prune cycle failed"), Duration: 3 * time.Millisecond},
	}
	for _, ev := range events {
		sm.observePrunerCycle(ev)
	}

	got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.cycle.duration")
	assert.Equal(t, "ms", got.Unit)
	hist, ok := got.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, hist.DataPoints, 1)
	dp := hist.DataPoints[0]
	assert.Equal(t, uint64(len(events)), dp.Count)
	assert.InDelta(t, 16.5, dp.Sum, 1e-9)
}

func TestServiceMetrics_PrunerCycleBlocks(t *testing.T) {
	t.Parallel()
	reader, meter := newManualReaderMeter(t)
	sm := newServiceMetrics(meter)

	blockSum := func() int64 {
		t.Helper()
		got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.cycle.blocks")
		assert.Equal(t, "{block}", got.Unit)
		sum, ok := got.Data.(metricdata.Sum[int64])
		require.True(t, ok)
		assert.True(t, sum.IsMonotonic)
		require.Len(t, sum.DataPoints, 1)
		return sum.DataPoints[0].Value
	}

	sm.observePrunerCycle(pruner.CycleEvent{Blocks: 3, Docs: 3, Duration: time.Millisecond})
	assert.Equal(t, int64(3), blockSum())

	sm.observePrunerCycle(pruner.CycleEvent{Blocks: 2, Docs: 2, Duration: 2 * time.Millisecond})
	assert.Equal(t, int64(5), blockSum())

	sm.observePrunerCycle(pruner.CycleEvent{Duration: time.Millisecond})
	assert.Equal(t, int64(5), blockSum())

	sm.observePrunerCycle(pruner.CycleEvent{Blocks: 1, Docs: 1, Duration: time.Millisecond})
	assert.Equal(t, int64(6), blockSum())
}

func TestServiceMetrics_PrunerCycleDocs(t *testing.T) {
	t.Parallel()
	reader, meter := newManualReaderMeter(t)
	sm := newServiceMetrics(meter)

	sumByName := func(name string) int64 {
		t.Helper()
		got := metricByName(t, collectServiceMetrics(t, reader), name)
		sum, ok := got.Data.(metricdata.Sum[int64])
		require.True(t, ok)
		assert.True(t, sum.IsMonotonic)
		require.Len(t, sum.DataPoints, 1)
		return sum.DataPoints[0].Value
	}
	docSum := func() int64 {
		t.Helper()
		got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.cycle.docs")
		assert.Equal(t, "{doc}", got.Unit)
		return sumByName("shinzo.pruner.cycle.docs")
	}

	sm.observePrunerCycle(pruner.CycleEvent{Blocks: 3, Docs: 12, Duration: time.Millisecond})
	assert.Equal(t, int64(12), docSum())

	sm.observePrunerCycle(pruner.CycleEvent{Blocks: 2, Docs: 4, Duration: time.Millisecond})
	assert.Equal(t, int64(16), docSum())

	sm.observePrunerCycle(pruner.CycleEvent{Duration: time.Millisecond})
	assert.Equal(t, int64(16), docSum())

	sm.observePrunerCycle(pruner.CycleEvent{Blocks: 1, Docs: 0, Duration: time.Millisecond})
	assert.Equal(t, int64(16), docSum())
	assert.Equal(t, int64(6), sumByName("shinzo.pruner.cycle.blocks"))
}
