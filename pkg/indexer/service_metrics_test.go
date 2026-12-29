package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/defra"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/pruner"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/snapshot"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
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

func lookupServiceMetric(metrics []metricdata.Metrics, name string) (metricdata.Metrics, bool) {
	for _, m := range metrics {
		if m.Name == name {
			return m, true
		}
	}
	return metricdata.Metrics{}, false
}

func metricByName(t *testing.T, metrics []metricdata.Metrics, name string) metricdata.Metrics {
	t.Helper()
	m, ok := lookupServiceMetric(metrics, name)
	if !ok {
		t.Fatalf("metric %q not found", name)
	}
	return m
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
		{Duration: 90 * time.Second},
	}
	for _, ev := range events {
		sm.observePrunerCycle(ev)
	}

	got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.cycle.duration")
	assert.Equal(t, "s", got.Unit)
	hist, ok := got.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, hist.DataPoints, 1)
	dp := hist.DataPoints[0]
	assert.Equal(t, uint64(len(events)), dp.Count)
	assert.InDelta(t, 90.0165, dp.Sum, 1e-9)
	assert.Equal(t, []float64{
		0, 0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75,
		1, 2.5, 5, 7.5, 10, 30, 60, 120, 300,
	}, dp.Bounds)
	require.Len(t, dp.BucketCounts, len(dp.Bounds)+1)
	slowBucket := 0
	for i, bound := range dp.Bounds {
		if bound >= 90 {
			slowBucket = i
			break
		}
	}
	assert.Equal(t, uint64(1), dp.BucketCounts[slowBucket])
	assert.Equal(t, uint64(0), dp.BucketCounts[len(dp.Bounds)])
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

// TestServiceMetrics_PrunerDocsInvalidCountsRepeatedRetries drives the
// unresolved malformed docID scenario: the docID stays parked and is retried
// every cycle, so each retry reaches the counter, while a cycle that encounters
// no invalid docID leaves it unchanged.
func TestServiceMetrics_PrunerDocsInvalidCountsRepeatedRetries(t *testing.T) {
	t.Parallel()
	td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
	converter, err := evm.NewConverter(&config.Config{
		Chain: config.ChainConfig{Name: "Ethereum", Network: "Mainnet"},
	})
	require.NoError(t, err)

	p := pruner.NewPruner(&config.PrunerConfig{
		Enabled:         true,
		MaxBlocks:       100,
		IntervalSeconds: 1,
	}, td.Node, converter)
	q := pruner.NewIndexerQueue()
	q.ParkDocIDs(map[string][]string{converter.Collections().BlockCollection(): {"not-a-valid-docid"}})
	p.SetQueue(q)

	reader, meter := newManualReaderMeter(t)
	sm := newServiceMetrics(meter)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var observed atomic.Int64
	p.SetCycleObserver(func(ev pruner.CycleEvent) {
		sm.observePrunerCycle(ev)
		if ev.Invalid > 0 && observed.Add(1) >= 2 {
			cancel()
		}
	})

	require.NoError(t, p.Start(ctx))
	defer p.Stop()
	require.Eventually(t, func() bool { return observed.Load() >= 2 }, 15*time.Second, 100*time.Millisecond)

	invalidSum := func() int64 {
		t.Helper()
		got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.docs.invalid")
		assert.Equal(t, "{doc}", got.Unit)
		sum, ok := got.Data.(metricdata.Sum[int64])
		require.True(t, ok)
		assert.True(t, sum.IsMonotonic)
		require.Len(t, sum.DataPoints, 1)
		assert.Equal(t, 0, sum.DataPoints[0].Attributes.Len())
		return sum.DataPoints[0].Value
	}

	assert.Equal(t, int64(2), invalidSum())
	sm.observePrunerCycle(pruner.CycleEvent{Duration: time.Millisecond})
	assert.Equal(t, int64(2), invalidSum())
}

func TestServiceMetrics_PrunerDocsParked(t *testing.T) {
	t.Parallel()
	reader, meter := newManualReaderMeter(t)
	sm := newServiceMetrics(meter)

	parkedValue := func() int64 {
		t.Helper()
		got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.docs.parked")
		assert.Equal(t, "{doc}", got.Unit)
		gauge, ok := got.Data.(metricdata.Gauge[int64])
		require.True(t, ok)
		require.Len(t, gauge.DataPoints, 1)
		assert.Equal(t, 0, gauge.DataPoints[0].Attributes.Len())
		return gauge.DataPoints[0].Value
	}

	sm.observePrunerCycle(pruner.CycleEvent{Duration: time.Millisecond})
	assert.Equal(t, int64(0), parkedValue())

	sm.observePrunerCycle(pruner.CycleEvent{Parked: 2, Duration: time.Millisecond})
	assert.Equal(t, int64(2), parkedValue())

	sm.observePrunerCycle(pruner.CycleEvent{Parked: 2, Duration: time.Millisecond})
	assert.Equal(t, int64(2), parkedValue())

	sm.observePrunerCycle(pruner.CycleEvent{Parked: 0, Duration: time.Millisecond})
	assert.Equal(t, int64(0), parkedValue())
}

func TestServiceMetrics_PrunerCycleFailures(t *testing.T) {
	t.Parallel()
	reader, meter := newManualReaderMeter(t)
	sm := newServiceMetrics(meter)

	failuresSum := func() int64 {
		t.Helper()
		got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.cycle.failures")
		assert.Equal(t, "{cycle}", got.Unit)
		sum, isSum := got.Data.(metricdata.Sum[int64])
		require.True(t, isSum)
		assert.True(t, sum.IsMonotonic)
		require.Len(t, sum.DataPoints, 1)
		assert.Equal(t, 0, sum.DataPoints[0].Attributes.Len())
		return sum.DataPoints[0].Value
	}

	assert.Equal(t, int64(0), failuresSum(), "the failure series must exist at zero before cycles run")

	sm.observePrunerCycle(pruner.CycleEvent{Blocks: 2, Docs: 4, Duration: time.Millisecond})
	sm.observePrunerCycle(pruner.CycleEvent{Parked: 3, Duration: time.Millisecond})
	assert.Equal(t, int64(0), failuresSum(), "successful and parked-only cycles must not increment failures")

	sm.observePrunerCycle(pruner.CycleEvent{Err: errors.New("prune cycle failed"), Duration: time.Millisecond})
	assert.Equal(t, int64(1), failuresSum())

	sm.observePrunerCycle(pruner.CycleEvent{Err: fmt.Errorf("get lowest block: %w", pruner.ErrNoValidBlocks), Duration: time.Millisecond})
	assert.Equal(t, int64(2), failuresSum())

	sm.observePrunerCycle(pruner.CycleEvent{Parked: 3, Duration: time.Millisecond})
	assert.Equal(t, int64(2), failuresSum())
}

func TestServiceMetrics_SnapshotCycleDuration(t *testing.T) {
	t.Parallel()
	reader, meter := newManualReaderMeter(t)
	sm := newServiceMetrics(meter)

	events := []snapshot.CycleEvent{
		{Duration: 0},
		{Snapshots: 1, Duration: 8 * time.Millisecond},
		{Snapshots: 0, Duration: 2500 * time.Microsecond},
		{Duration: 90 * time.Second},
	}
	for _, ev := range events {
		sm.observeSnapshotCycle(ev)
	}

	got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.snapshot.cycle.duration")
	assert.Equal(t, "s", got.Unit)
	hist, ok := got.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, hist.DataPoints, 1)
	dp := hist.DataPoints[0]
	assert.Equal(t, uint64(len(events)), dp.Count)
	assert.InDelta(t, 90.0105, dp.Sum, 1e-9)
	assert.Equal(t, []float64{
		0, 0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75,
		1, 2.5, 5, 7.5, 10, 30, 60, 120, 300,
	}, dp.Bounds)
	require.Len(t, dp.BucketCounts, len(dp.Bounds)+1)
	slowBucket := 0
	for i, bound := range dp.Bounds {
		if bound >= 90 {
			slowBucket = i
			break
		}
	}
	assert.Equal(t, uint64(1), dp.BucketCounts[slowBucket])
	assert.Equal(t, uint64(0), dp.BucketCounts[len(dp.Bounds)])
}

func TestServiceMetrics_SnapshotCycleFailures(t *testing.T) {
	t.Parallel()
	reader, meter := newManualReaderMeter(t)
	sm := newServiceMetrics(meter)

	failuresSum := func() int64 {
		t.Helper()
		got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.snapshot.cycle.failures")
		assert.Equal(t, "{cycle}", got.Unit)
		sum, isSum := got.Data.(metricdata.Sum[int64])
		require.True(t, isSum)
		assert.True(t, sum.IsMonotonic)
		require.Len(t, sum.DataPoints, 1)
		assert.Equal(t, 0, sum.DataPoints[0].Attributes.Len())
		return sum.DataPoints[0].Value
	}

	assert.Equal(t, int64(0), failuresSum(), "the failure series must exist at zero before cycles run")

	sm.observeSnapshotCycle(snapshot.CycleEvent{Duration: time.Millisecond})
	sm.observeSnapshotCycle(snapshot.CycleEvent{Snapshots: 1, Duration: time.Millisecond})
	assert.Equal(t, int64(0), failuresSum())

	sm.observeSnapshotCycle(snapshot.CycleEvent{Err: errors.New("snapshot cycle failed"), Duration: time.Millisecond})
	assert.Equal(t, int64(1), failuresSum())

	sm.observeSnapshotCycle(snapshot.CycleEvent{Err: errors.New("snapshot write failed"), Duration: time.Millisecond})
	assert.Equal(t, int64(2), failuresSum())

	sm.observeSnapshotCycle(snapshot.CycleEvent{Duration: time.Millisecond})
	assert.Equal(t, int64(2), failuresSum())
}

func TestServiceMetrics_SnapshotCycleSnapshots(t *testing.T) {
	t.Parallel()
	reader, meter := newManualReaderMeter(t)
	sm := newServiceMetrics(meter)

	snapshotSum := func() int64 {
		t.Helper()
		got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.snapshot.cycle.snapshots")
		assert.Equal(t, "{snapshot}", got.Unit)
		sum, ok := got.Data.(metricdata.Sum[int64])
		require.True(t, ok)
		assert.True(t, sum.IsMonotonic)
		require.Len(t, sum.DataPoints, 1)
		return sum.DataPoints[0].Value
	}

	sm.observeSnapshotCycle(snapshot.CycleEvent{Duration: time.Millisecond})
	assert.Equal(t, int64(0), snapshotSum())

	sm.observeSnapshotCycle(snapshot.CycleEvent{Snapshots: 1, Duration: time.Millisecond})
	assert.Equal(t, int64(1), snapshotSum())

	sm.observeSnapshotCycle(snapshot.CycleEvent{Snapshots: 1, Duration: time.Millisecond})
	sm.observeSnapshotCycle(snapshot.CycleEvent{Snapshots: 1, Duration: time.Millisecond})
	assert.Equal(t, int64(3), snapshotSum())

	sm.observeSnapshotCycle(snapshot.CycleEvent{Duration: time.Millisecond})
	assert.Equal(t, int64(3), snapshotSum())
}

// TestServiceMetrics_SnapshotCounterExceedsRetainedCap documents the
// intentional difference between the monotonic creation counter and
// GetMetrics().TotalSnapshots, which reports the retained-file count.
func TestServiceMetrics_SnapshotCounterExceedsRetainedCap(t *testing.T) {
	t.Parallel()
	td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
	converter, err := evm.NewConverter(&config.Config{
		Chain: config.ChainConfig{Name: "Ethereum", Network: "Mainnet"},
	})
	require.NoError(t, err)
	handler, err := defra.NewBlockHandler(td.Node, 1000)
	require.NoError(t, err)
	seedSnapshotMetricsBlocks(t, converter, handler, 100, 107)

	reader, meter := newManualReaderMeter(t)
	sm := newServiceMetrics(meter)
	s := snapshot.New(&config.SnapshotConfig{
		Enabled:         true,
		Dir:             t.TempDir(),
		BlocksPerFile:   2,
		IntervalSeconds: 1,
		MaxSnapshots:    2,
	}, td.Node, converter)

	var created atomic.Int64
	s.SetCycleObserver(func(ev snapshot.CycleEvent) {
		sm.observeSnapshotCycle(ev)
		created.Add(int64(ev.Snapshots))
	})

	ctx := t.Context()
	require.NoError(t, s.Start(ctx))
	defer s.Stop()

	require.Eventually(t, func() bool { return created.Load() == 4 }, 15*time.Second, 100*time.Millisecond)

	got := metricByName(t, collectServiceMetrics(t, reader), "shinzo.snapshot.cycle.snapshots")
	assert.Equal(t, "{snapshot}", got.Unit)
	sum, ok := got.Data.(metricdata.Sum[int64])
	require.True(t, ok)
	require.Len(t, sum.DataPoints, 1)
	assert.Equal(t, int64(4), sum.DataPoints[0].Value)

	m := s.GetMetrics()
	assert.Equal(t, 2, m.TotalSnapshots, "retention keeps only the cap while the counter keeps counting creations")
	assert.Equal(t, int64(107), m.LastSnapshotBlock)
	assert.Len(t, s.ListSnapshots(), 2)
}

func seedSnapshotMetricsBlocks(t *testing.T, converter chains.Converter, handler *defra.BlockHandler, start, end int64) {
	t.Helper()
	ctx := context.Background()
	for i := start; i <= end; i++ {
		result, err := converter.Convert(ctx, snapshotMetricsBundle(i))
		require.NoError(t, err)
		_, err = handler.Store(ctx, result)
		require.NoError(t, err, "store block %d", i)
	}
}

func snapshotMetricsBundle(number int64) *evm.BlockBundle {
	hash := func(seed string) string {
		h := sha256.Sum256([]byte(seed))
		return "0x" + hex.EncodeToString(h[:])
	}
	hexNum := fmt.Sprintf("0x%x", number)
	decNum := fmt.Sprintf("%d", number)
	txHash := hash(fmt.Sprintf("tx-%d", number))
	const blockHash = "0x0000000000000000000000000000000000000000000000000000000000000001"
	block := &evm.Block{
		Hash:             hash("block-" + hexNum),
		Number:           hexNum,
		Timestamp:        "1640995200",
		ParentHash:       "0x0000000000000000000000000000000000000000000000000000000000000000",
		Difficulty:       "1000000",
		TotalDifficulty:  "1000000",
		GasUsed:          "21000",
		GasLimit:         "8000000",
		Nonce:            "0x0",
		Miner:            "0x0000000000000000000000000000000000000001",
		Size:             "1024",
		StateRoot:        "0x0000000000000000000000000000000000000000000000000000000000000001",
		Sha3Uncles:       "0x1dcc4de8dec75d7aab85b567b6ccd41ad312451b948a7413f0a142fd40d49347",
		TransactionsRoot: "0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421",
		ReceiptsRoot:     "0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421",
		LogsBloom:        "0x00",
		ExtraData:        "0x",
		MixHash:          "0x0000000000000000000000000000000000000000000000000000000000000000",
	}
	tx := &evm.Transaction{
		Hash:              txHash,
		BlockHash:         blockHash,
		BlockNumber:       decNum,
		From:              "0x0000000000000000000000000000000000000001",
		To:                "0x0000000000000000000000000000000000000002",
		Value:             "1000000000000000000",
		Gas:               "21000",
		GasPrice:          "20000000000",
		Input:             "0x",
		Nonce:             "1",
		TransactionIndex:  0,
		Type:              "0",
		ChainID:           "1",
		V:                 "27",
		R:                 "0x0000000000000000000000000000000000000000000000000000000000000001",
		S:                 "0x0000000000000000000000000000000000000000000000000000000000000001",
		Status:            true,
		CumulativeGasUsed: "21000",
		EffectiveGasPrice: "20000000000",
	}
	receipt := &evm.TransactionReceipt{
		TransactionHash:   txHash,
		TransactionIndex:  "0",
		BlockHash:         blockHash,
		BlockNumber:       hexNum,
		From:              "0x0000000000000000000000000000000000000001",
		To:                "0x0000000000000000000000000000000000000002",
		CumulativeGasUsed: "21000",
		GasUsed:           "21000",
		Status:            "0x1",
		Logs: []evm.Log{{
			Address:          "0x0000000000000000000000000000000000000003",
			Topics:           []string{"0x0000000000000000000000000000000000000000000000000000000000000001"},
			Data:             "0x00",
			BlockNumber:      hexNum,
			TransactionHash:  txHash,
			TransactionIndex: 0,
			BlockHash:        blockHash,
			LogIndex:         0,
			Removed:          false,
		}},
	}
	return &evm.BlockBundle{
		Block:        block,
		Transactions: []*evm.Transaction{tx},
		Receipts:     []*evm.TransactionReceipt{receipt},
	}
}

// TestInitServices_WiresCycleObserversBeforeStart proves initServices registers
// the bridge on both real services before starting them: the pruner's startup
// cleanup reports without waiting for its long ticker, and the snapshotter
// reports the creation observed after its short interval.
func TestInitServices_WiresCycleObserversBeforeStart(t *testing.T) {
	t.Parallel()
	td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
	converter, err := evm.NewConverter(&config.Config{
		Chain: config.ChainConfig{Name: "Ethereum", Network: "Mainnet"},
	})
	require.NoError(t, err)
	handler, err := defra.NewBlockHandler(td.Node, 1000)
	require.NoError(t, err)
	seedSnapshotMetricsBlocks(t, converter, handler, 100, 101)

	reader, meter := newManualReaderMeter(t)
	cfg := &config.Config{
		DefraDB: config.DefraDBConfig{
			Store: config.DefraDBStoreConfig{Path: t.TempDir()},
		},
		Pruner: config.PrunerConfig{
			Enabled:         true,
			MaxBlocks:       1000,
			IntervalSeconds: 3600,
		},
		Snapshot: config.SnapshotConfig{
			Enabled:         true,
			Dir:             t.TempDir(),
			BlocksPerFile:   2,
			IntervalSeconds: 1,
			MaxSnapshots:    2,
		},
	}
	i := &ChainIndexer{
		cfg:            cfg,
		defraNode:      td.Node,
		converter:      converter,
		blockHandler:   handler,
		serviceMetrics: newServiceMetrics(meter),
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, i.initServices(ctx, cfg))
	require.NotNil(t, i.pruner)
	require.NotNil(t, i.snapshotter)
	defer i.snapshotter.Stop()
	defer i.pruner.Stop()

	require.Eventually(t, func() bool {
		m, ok := lookupServiceMetric(collectServiceMetrics(t, reader), "shinzo.pruner.cycle.duration")
		if !ok {
			return false
		}
		hist, ok := m.Data.(metricdata.Histogram[float64])
		return ok && len(hist.DataPoints) == 1 && hist.DataPoints[0].Count >= 1
	}, 5*time.Second, 25*time.Millisecond, "pruner startup cleanup must report without waiting for its interval")

	prunerDuration := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.cycle.duration")
	prunerHist, ok := prunerDuration.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, prunerHist.DataPoints, 1)
	assert.Equal(t, uint64(1), prunerHist.DataPoints[0].Count, "only the immediate startup cleanup cycle has run")

	blocks := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.cycle.blocks")
	blockSum, ok := blocks.Data.(metricdata.Sum[int64])
	require.True(t, ok)
	require.Len(t, blockSum.DataPoints, 1)
	assert.Equal(t, int64(0), blockSum.DataPoints[0].Value)

	parked := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.docs.parked")
	parkedGauge, ok := parked.Data.(metricdata.Gauge[int64])
	require.True(t, ok)
	require.Len(t, parkedGauge.DataPoints, 1)
	assert.Equal(t, int64(0), parkedGauge.DataPoints[0].Value)

	failures := metricByName(t, collectServiceMetrics(t, reader), "shinzo.pruner.cycle.failures")
	failuresSum, ok := failures.Data.(metricdata.Sum[int64])
	require.True(t, ok)
	require.Len(t, failuresSum.DataPoints, 1)
	assert.Equal(t, int64(0), failuresSum.DataPoints[0].Value, "a zero-work startup cycle is not a failure")

	require.Eventually(t, func() bool {
		m, ok := lookupServiceMetric(collectServiceMetrics(t, reader), "shinzo.snapshot.cycle.snapshots")
		if !ok {
			return false
		}
		sum, ok := m.Data.(metricdata.Sum[int64])
		return ok && len(sum.DataPoints) == 1 && sum.DataPoints[0].Value >= 1
	}, 15*time.Second, 50*time.Millisecond, "snapshot cycles must report through the initServices observer")

	snapshotSnapshots := metricByName(t, collectServiceMetrics(t, reader), "shinzo.snapshot.cycle.snapshots")
	snapshotSum, ok := snapshotSnapshots.Data.(metricdata.Sum[int64])
	require.True(t, ok)
	require.Len(t, snapshotSum.DataPoints, 1)
	assert.Equal(t, int64(1), snapshotSum.DataPoints[0].Value)

	snapshotDuration := metricByName(t, collectServiceMetrics(t, reader), "shinzo.snapshot.cycle.duration")
	snapshotHist, ok := snapshotDuration.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, snapshotHist.DataPoints, 1)
	assert.GreaterOrEqual(t, snapshotHist.DataPoints[0].Count, uint64(1))
	assert.Equal(t, 1, i.snapshotter.GetMetrics().TotalSnapshots)
}

// TestServiceMetrics_NoopProviderDoesNotLogOrPanic exercises construction and
// synthetic events while TestMain's no-op meter provider is installed.
func TestServiceMetrics_NoopProviderDoesNotLogOrPanic(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	orig := logger.Sugar
	logger.Sugar = zap.New(core).Sugar()
	t.Cleanup(func() { logger.Sugar = orig })

	sm := newServiceMetrics(otel.Meter("github.com/shinzonetwork/shinzo-generator-client/pkg/indexer"))
	sm.observePrunerCycle(pruner.CycleEvent{
		Blocks:   2,
		Docs:     3,
		Invalid:  1,
		Parked:   4,
		Duration: time.Millisecond,
	})
	sm.observePrunerCycle(pruner.CycleEvent{Err: errors.New("prune failed"), Duration: time.Millisecond})
	sm.observeSnapshotCycle(snapshot.CycleEvent{Snapshots: 1, Duration: time.Millisecond})
	sm.observeSnapshotCycle(snapshot.CycleEvent{Duration: 0})

	assert.Empty(t, logs.All(), "no-op instruments must not add log output")
}
