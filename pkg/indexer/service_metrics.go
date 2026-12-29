package indexer

import (
	"context"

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
	snapshotCycleFailures  metric.Int64Counter
	snapshotCycleSnapshots metric.Int64Counter
}

// cycleDurationBucketBoundaries covers both quick and multi-minute service
// cycles in seconds, so long cycles remain visible beyond the default buckets.
var cycleDurationBucketBoundaries = []float64{0, 0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10, 30, 60, 120, 300} //nolint:mnd,gochecknoglobals // Read-only boundaries in seconds shared by both cycle histograms.

// newServiceMetrics builds the bridge that turns pruner and snapshotter cycle
// events into OTel measurements.
func newServiceMetrics(meter metric.Meter) *serviceMetrics {
	prunerCycleDuration, err := meter.Float64Histogram("shinzo.pruner.cycle.duration",
		metric.WithDescription("Duration of every completed pruner cycle, including zero-work and failed cycles."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(cycleDurationBucketBoundaries...),
	)
	if err != nil {
		otel.Handle(err)
	}
	prunerCycleBlocks, err := meter.Int64Counter("shinzo.pruner.cycle.blocks",
		metric.WithDescription("Blocks drained or pruned by completed cycles, including drains whose purge failed and was parked for retry."),
		metric.WithUnit("{block}"),
	)
	if err != nil {
		otel.Handle(err)
	}
	prunerCycleDocs, err := meter.Int64Counter("shinzo.pruner.cycle.docs",
		metric.WithDescription("Documents purged by counted prune passes; excludes uncounted retries of parked docIDs."),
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
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(cycleDurationBucketBoundaries...),
	)
	if err != nil {
		otel.Handle(err)
	}
	snapshotCycleFailures, err := meter.Int64Counter("shinzo.snapshot.cycle.failures",
		metric.WithDescription("Completed snapshot cycles whose timed operation returned an error."),
		metric.WithUnit("{cycle}"),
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

	sm := &serviceMetrics{
		prunerCycleDuration:    prunerCycleDuration,
		prunerCycleBlocks:      prunerCycleBlocks,
		prunerCycleDocs:        prunerCycleDocs,
		prunerDocsInvalid:      prunerDocsInvalid,
		prunerDocsParked:       prunerDocsParked,
		prunerCycleFailures:    prunerCycleFailures,
		snapshotCycleDuration:  snapshotCycleDuration,
		snapshotCycleFailures:  snapshotCycleFailures,
		snapshotCycleSnapshots: snapshotCycleSnapshots,
	}
	// Seed the failure series before services start so a first-cycle failure
	// has a zero baseline for increase and rate queries.
	sm.prunerCycleFailures.Add(context.Background(), 0)
	sm.snapshotCycleFailures.Add(context.Background(), 0)
	return sm
}

// observePrunerCycle exports one completed prune cycle. It runs on the pruner
// loop goroutine and must stay cheap: only instrument calls belong here.
func (m *serviceMetrics) observePrunerCycle(ev pruner.CycleEvent) {
	m.prunerCycleDuration.Record(context.Background(), ev.Duration.Seconds())
	m.prunerCycleBlocks.Add(context.Background(), ev.Blocks)
	m.prunerCycleDocs.Add(context.Background(), ev.Docs)
	m.prunerDocsInvalid.Add(context.Background(), ev.Invalid)
	m.prunerDocsParked.Record(context.Background(), ev.Parked)
	failures := int64(0)
	if ev.Err != nil {
		failures = 1
	}
	m.prunerCycleFailures.Add(context.Background(), failures)
}

// observeSnapshotCycle exports one completed snapshot cycle. It runs on the
// snapshotter loop goroutine and must stay cheap: only instrument calls belong
// here.
func (m *serviceMetrics) observeSnapshotCycle(ev snapshot.CycleEvent) {
	m.snapshotCycleDuration.Record(context.Background(), ev.Duration.Seconds())
	m.snapshotCycleSnapshots.Add(context.Background(), int64(ev.Snapshots))
	failures := int64(0)
	if ev.Err != nil {
		failures = 1
	}
	m.snapshotCycleFailures.Add(context.Background(), failures)
}
