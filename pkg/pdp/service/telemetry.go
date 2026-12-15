package service

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var (
	tracer = otel.Tracer("github.com/fil-forge/piri/pkg/pdp/service")
)

// pipelineCancelMetrics counts the pipeline rows the removal sweep cancels
// before they are folded into an aggregate, by whether the blob's commP had
// been computed, with the row's age at cancellation. A row cancelled before
// commP is a blob the commP delay saved the work for; the age histogram is
// the node's own age-at-deletion distribution, which is what sets the delay.
type pipelineCancelMetrics struct {
	cancelled metric.Int64Counter
	age       metric.Float64Histogram
}

const (
	// stageBeforeCommP labels a cancellation of a row whose commP was never
	// computed: the blob cost the pipeline nothing.
	stageBeforeCommP = "before_commp"
	// stageAfterCommP labels a cancellation of a row whose commP was
	// computed and whose piece was parked, but which was not yet aggregated.
	stageAfterCommP = "after_commp"
)

func newPipelineCancelMetrics(meter metric.Meter) (*pipelineCancelMetrics, error) {
	cancelled, err := meter.Int64Counter(
		"piri_pdp_pipeline_cancelled",
		metric.WithDescription("Pipeline rows the removal sweep cancelled before aggregation, by whether the blob's commP had been computed"),
		metric.WithUnit("{blob}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create pipeline cancelled counter: %w", err)
	}
	age, err := meter.Float64Histogram(
		"piri_pdp_pipeline_cancelled_age_seconds",
		metric.WithDescription("Age of a pipeline row, since the blob's acceptance, when the removal sweep cancelled it"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(60, 300, 900, 1800, 3600, 7200, 21600, 86400, 604800),
	)
	if err != nil {
		return nil, fmt.Errorf("create pipeline cancelled age histogram: %w", err)
	}
	return &pipelineCancelMetrics{cancelled: cancelled, age: age}, nil
}

// removalMetrics shows what a removal costs once its blob is in an
// aggregate: the bytes a root keeps proving after their blobs were released,
// because another sub-piece of the root is still live, and the on-chain
// retirements of roots whose every sub-piece was released.
type removalMetrics struct {
	retainedBytes metric.Int64Gauge
	retired       metric.Int64Counter
}

func newRemovalMetrics(meter metric.Meter) (*removalMetrics, error) {
	retainedBytes, err := meter.Int64Gauge(
		"piri_pdp_removed_retained_bytes",
		metric.WithDescription("Padded bytes of released blobs still stored and proven because their aggregate root holds a live sub-piece, as of the last removal sweep"),
		metric.WithUnit("By"),
	)
	if err != nil {
		return nil, fmt.Errorf("create removed retained bytes gauge: %w", err)
	}
	retired, err := meter.Int64Counter(
		"piri_pdp_roots_retired",
		metric.WithDescription("Aggregate roots the removal sweep scheduled for on-chain deletion, every sub-piece of each released"),
		metric.WithUnit("{root}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create roots retired counter: %w", err)
	}
	return &removalMetrics{retainedBytes: retainedBytes, retired: retired}, nil
}

// sweep records one removal sweep: the bytes it left in roots that stay, and
// the roots it retired. A nil receiver records nothing.
func (m *removalMetrics) sweep(ctx context.Context, retainedBytes, retired int64) {
	if m == nil {
		return
	}
	m.retainedBytes.Record(ctx, retainedBytes)
	m.retired.Add(ctx, retired)
}

// record counts one cancelled row. A nil receiver records nothing, so a
// service built without metrics (tests) needs no guard at the call site.
func (m *pipelineCancelMetrics) record(ctx context.Context, age time.Duration, hashed bool) {
	if m == nil {
		return
	}
	stage := stageBeforeCommP
	if hashed {
		stage = stageAfterCommP
	}
	attrs := metric.WithAttributes(attribute.String("stage", stage))
	m.cancelled.Add(ctx, 1, attrs)
	m.age.Record(ctx, age.Seconds(), attrs)
}
