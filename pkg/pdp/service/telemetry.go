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
	// computed, by the commP task or with the upload, but which was not yet
	// aggregated.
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
// deletions of roots whose every sub-piece was released.
type removalMetrics struct {
	retainedBytes metric.Int64Gauge
	scheduled     metric.Int64Counter
}

func newRemovalMetrics(meter metric.Meter) (*removalMetrics, error) {
	retainedBytes, err := meter.Int64Gauge(
		"piri_pdp_pending_removal_retained_bytes",
		metric.WithDescription("Padded bytes of blobs pending removal still stored and proven because their aggregate root holds a live sub-piece, as of the last removal sweep; each sub-piece counted once"),
		metric.WithUnit("By"),
	)
	if err != nil {
		return nil, fmt.Errorf("create pending removal retained bytes gauge: %w", err)
	}
	scheduled, err := meter.Int64Counter(
		"piri_pdp_root_deletions_scheduled",
		metric.WithDescription("On-chain deletions the removal sweep scheduled for aggregate roots whose every sub-piece was released; a failed deletion is scheduled, and counted, again"),
		metric.WithUnit("{root}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create root deletions scheduled counter: %w", err)
	}
	return &removalMetrics{retainedBytes: retainedBytes, scheduled: scheduled}, nil
}

// recordRetained sets the bytes released blobs leave in roots that stay. A
// nil receiver records nothing.
func (m *removalMetrics) recordRetained(ctx context.Context, bytes int64) {
	if m == nil {
		return
	}
	m.retainedBytes.Record(ctx, bytes)
}

// addScheduled counts root deletions scheduled. A nil receiver records
// nothing.
func (m *removalMetrics) addScheduled(ctx context.Context, roots int64) {
	if m == nil {
		return
	}
	m.scheduled.Add(ctx, roots)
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

// The source attribute of piri_pdp_commp_hashed_bytes: where the hashed bytes
// came from.
const (
	// commpSourceUpload labels bytes hashed as they were uploaded, those of
	// uploads that then failed included.
	commpSourceUpload = "upload"
	// commpSourceStore labels bytes read back from the blob store.
	commpSourceStore = "store"
)

// commPHashMetrics counts the bytes the commP hasher is given, by source.
// Only a blob whose commP has to be computed is read back: a blob already
// mapped to its commP, or a piece CID whose digest is the commP, costs no
// hashing and adds nothing. Hashing is the CPU cost behind commP, so this
// counter is what to compare with the node's CPU use.
type commPHashMetrics struct {
	hashed metric.Int64Counter
}

func newCommPHashMetrics(meter metric.Meter) (*commPHashMetrics, error) {
	hashed, err := meter.Int64Counter(
		"piri_pdp_commp_hashed_bytes",
		metric.WithDescription("Bytes hashed for commP, by whether they were hashed during the upload or read back from the store"),
		metric.WithUnit("By"),
	)
	if err != nil {
		return nil, fmt.Errorf("create commp hashed bytes counter: %w", err)
	}
	return &commPHashMetrics{hashed: hashed}, nil
}

// record counts n bytes hashed from source. A nil receiver records nothing.
func (m *commPHashMetrics) record(ctx context.Context, source string, n int64) {
	if m == nil || n == 0 {
		return
	}
	m.hashed.Add(context.WithoutCancel(ctx), n, metric.WithAttributes(attribute.String("source", source)))
}
