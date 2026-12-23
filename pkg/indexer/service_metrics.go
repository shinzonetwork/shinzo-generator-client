package indexer

import (
	"github.com/shinzonetwork/shinzo-generator-client/pkg/pruner"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/snapshot"
	"go.opentelemetry.io/otel/metric"
)

// serviceMetrics exports pruner and snapshotter cycle telemetry on the
// indexer meter scope. It takes the meter as an argument so tests can supply
// instruments backed by a manual reader without replacing the global provider.
type serviceMetrics struct {
	meter metric.Meter
}

// newServiceMetrics builds the bridge that turns pruner and snapshotter cycle
// events into OTel measurements.
func newServiceMetrics(meter metric.Meter) *serviceMetrics {
	return &serviceMetrics{meter: meter}
}

// observePrunerCycle exports one completed prune cycle. It runs on the pruner
// loop goroutine and must stay cheap: only instrument calls belong here.
func (m *serviceMetrics) observePrunerCycle(_ pruner.CycleEvent) {
}

// observeSnapshotCycle exports one completed snapshot cycle. It runs on the
// snapshotter loop goroutine and must stay cheap: only instrument calls belong
// here.
func (m *serviceMetrics) observeSnapshotCycle(_ snapshot.CycleEvent) {
}
