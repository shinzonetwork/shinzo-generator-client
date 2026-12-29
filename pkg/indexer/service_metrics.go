package indexer

import (
	"context"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/pruner"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/snapshot"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

// serviceMetrics exports pruner and snapshotter cycle telemetry on the
// indexer meter scope. The constructor takes the meter so tests can supply
// instruments backed by a manual reader without replacing the global provider.
type serviceMetrics struct {
	prunerCycleDuration    metric.Float64Histogram
	prunerCycleBlocks      metric.Int64Counter
	prunerCycleDocs        metric.Int64Counter
	prunerDocsInvalid      metric.Int64Counter
	prunerDocsParked       metric.Int64Gauge
	prunerCycleFailures    metric.Int64Counter
	snapshotCycleDuration  metric.Float64Histogram
	snapshotCycleSnapshots metric.Int64Counter
}

// newServiceMetrics builds the bridge that turns pruner and snapshotter cycle
// events into OTel measurements.
func newServiceMetrics(meter metric.Meter) *serviceMetrics {
	prunerCycleDuration, err := meter.Float64Histogram("shinzo.pruner.cycle.duration",
		metric.WithDescription("Duration of every completed pruner cycle, including zero-work and failed cycles."),
		metric.WithUnit("ms"),
		metric.WithExplicitBucketBoundaries(0, 5, 10, 25, 50, 75, 100, 250, 500, 750, 1000, 2500, 5000, 7500, 10000, 30000, 60000, 120000, 300000), //nolint:mnd
	)
	if err != nil {
		otel.Handle(err)
	}
	prunerCycleBlocks, err := meter.Int64Counter("shinzo.pruner.cycle.blocks",
		metric.WithDescription("Blocks removed by each completed pruner cycle."),
		metric.WithUnit("{block}"),
	)
	if err != nil {
		otel.Handle(err)
	}
	prunerCycleDocs, err := meter.Int64Counter("shinzo.pruner.cycle.docs",
		metric.WithDescription("Documents removed by each completed pruner cycle."),
		metric.WithUnit("{doc}"),
	)
	if err != nil {
		otel.Handle(err)
	}
	prunerDocsInvalid, err := meter.Int64Counter("shinzo.pruner.docs.invalid",
		metric.WithDescription("Malformed docIDs encountered by completed pruner cycles; repeated retries count again."),
		metric.WithUnit("{doc}"),
	)
	if err != nil {
		otel.Handle(err)
	}
	prunerDocsParked, err := meter.Int64Gauge("shinzo.pruner.docs.parked",
		metric.WithDescription("DocIDs parked for purge retry after each completed pruner cycle."),
		metric.WithUnit("{doc}"),
	)
	if err != nil {
		otel.Handle(err)
	}
	prunerCycleFailures, err := meter.Int64Counter("shinzo.pruner.cycle.failures",
		metric.WithDescription("Completed pruner cycles whose timed operation returned an error."),
		metric.WithUnit("{cycle}"),
	)
	if err != nil {
		otel.Handle(err)
	}
	snapshotCycleDuration, err := meter.Float64Histogram("shinzo.snapshot.cycle.duration",
		metric.WithDescription("Duration of every completed snapshot cycle, including no-op and failed cycles."),
		metric.WithUnit("ms"),
	)
	if err != nil {
		otel.Handle(err)
	}
	snapshotCycleSnapshots, err := meter.Int64Counter("shinzo.snapshot.cycle.snapshots",
		metric.WithDescription("Snapshots created by each completed snapshot cycle."),
		metric.WithUnit("{snapshot}"),
	)
	if err != nil {
		otel.Handle(err)
	}

	return &serviceMetrics{
		prunerCycleDuration:    prunerCycleDuration,
		prunerCycleBlocks:      prunerCycleBlocks,
		prunerCycleDocs:        prunerCycleDocs,
		prunerDocsInvalid:      prunerDocsInvalid,
		prunerDocsParked:       prunerDocsParked,
		prunerCycleFailures:    prunerCycleFailures,
		snapshotCycleDuration:  snapshotCycleDuration,
		snapshotCycleSnapshots: snapshotCycleSnapshots,
	}
}

// observePrunerCycle exports one completed prune cycle. It runs on the pruner
// loop goroutine and must stay cheap: only instrument calls belong here.
func (m *serviceMetrics) observePrunerCycle(ev pruner.CycleEvent) {
	m.prunerCycleDuration.Record(context.Background(), float64(ev.Duration)/float64(time.Millisecond))
	m.prunerCycleBlocks.Add(context.Background(), ev.Blocks)
	m.prunerCycleDocs.Add(context.Background(), ev.Docs)
	m.prunerDocsInvalid.Add(context.Background(), ev.Invalid)
	m.prunerDocsParked.Record(context.Background(), ev.Parked)
	if ev.Err != nil {
		m.prunerCycleFailures.Add(context.Background(), 1)
	}
}

// observeSnapshotCycle exports one completed snapshot cycle. It runs on the
// snapshotter loop goroutine and must stay cheap: only instrument calls belong
// here.
func (m *serviceMetrics) observeSnapshotCycle(ev snapshot.CycleEvent) {
	m.snapshotCycleDuration.Record(context.Background(), float64(ev.Duration)/float64(time.Millisecond))
	m.snapshotCycleSnapshots.Add(context.Background(), int64(ev.Snapshots))
}
