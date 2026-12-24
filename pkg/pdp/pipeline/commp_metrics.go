package pipeline

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/fx"
)

// StartCommPMetrics exports the commP stage's entry queue through the meter:
// how many accepted blobs are waiting out the delay, how many are due with no
// task yet, and how long the oldest of those has been due. Held blobs are the
// delay working as configured. Due blobs should be claimed within a poll of
// the task engine, so a due count that grows, or an oldest age past a few
// minutes, means claims have stopped: the engine is down, or every poll finds
// other work first.
//
// The claimed blobs, those whose task has not yet recorded a commP, are the
// running tasks plus those waiting for a slot. Their oldest age past the delay
// stays near one commP's duration while the cap keeps up. The engine claims
// only while a slot is free, so a burst larger than the cap grows both the
// claimed and the due ages until it drains.
func StartCommPMetrics(ctx context.Context, meter metric.Meter, task *CommPTask) error {
	held, err := meter.Int64ObservableGauge(
		"piri_pdp_commp_held_blobs",
		metric.WithDescription("Accepted blobs waiting out the commP delay before a commP task may claim them"),
		metric.WithUnit("{blob}"),
	)
	if err != nil {
		return fmt.Errorf("create held blobs gauge: %w", err)
	}
	due, err := meter.Int64ObservableGauge(
		"piri_pdp_commp_due_blobs",
		metric.WithDescription("Accepted blobs past the commP delay that no commP task has claimed"),
		metric.WithUnit("{blob}"),
	)
	if err != nil {
		return fmt.Errorf("create due blobs gauge: %w", err)
	}
	oldest, err := meter.Float64ObservableGauge(
		"piri_pdp_commp_due_blobs_oldest_seconds",
		metric.WithDescription("How long the oldest unclaimed blob has been past the commP delay"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return fmt.Errorf("create oldest due blob gauge: %w", err)
	}

	claimed, err := meter.Int64ObservableGauge(
		"piri_pdp_commp_claimed_blobs",
		metric.WithDescription("Blobs whose commP task is running or waiting for a slot"),
		metric.WithUnit("{blob}"),
	)
	if err != nil {
		return fmt.Errorf("create claimed blobs gauge: %w", err)
	}
	oldestClaimed, err := meter.Float64ObservableGauge(
		"piri_pdp_commp_claimed_blobs_oldest_seconds",
		metric.WithDescription("How long the oldest blob whose commP task has not finished has been past the commP delay"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return fmt.Errorf("create oldest claimed blob gauge: %w", err)
	}
	maxTasks, err := meter.Int64ObservableGauge(
		"piri_pdp_commp_max_tasks",
		metric.WithDescription("How many commP tasks the node runs at once"),
		metric.WithUnit("{task}"),
	)
	if err != nil {
		return fmt.Errorf("create max tasks gauge: %w", err)
	}

	reg, err := meter.RegisterCallback(
		func(ctx context.Context, o metric.Observer) error {
			o.ObserveInt64(maxTasks, int64(task.maxTasks))
			b, err := task.backlog(ctx)
			if err != nil {
				log.Warnw("measuring commp backlog", "error", err)
				return nil
			}
			o.ObserveInt64(held, b.held)
			o.ObserveInt64(due, b.due)
			o.ObserveFloat64(oldest, b.oldestDue.Seconds())
			o.ObserveInt64(claimed, b.claimed)
			o.ObserveFloat64(oldestClaimed, b.oldestClaimed.Seconds())
			return nil
		},
		held,
		due,
		oldest,
		claimed,
		oldestClaimed,
		maxTasks,
	)
	if err != nil {
		return fmt.Errorf("register commp metrics callback: %w", err)
	}

	go func() {
		<-ctx.Done()
		if err := reg.Unregister(); err != nil {
			log.Warnw("failed to unregister commp metrics callback", "error", err)
		}
	}()
	return nil
}

// registerCommPMetrics exports the commP entry queue for the life of the
// app, on the global meter the serve command configures before wiring.
func registerCommPMetrics(lc fx.Lifecycle, task *CommPTask) {
	ctx, cancel := context.WithCancel(context.Background())
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			meter := otel.GetMeterProvider().Meter("github.com/fil-forge/piri/pkg/pdp/pipeline")
			return StartCommPMetrics(ctx, meter, task)
		},
		OnStop: func(context.Context) error {
			cancel()
			return nil
		},
	})
}

// The outcome attribute of piri_pdp_commp_task_duration_seconds.
const (
	// commpOutcomeOK labels a run that read and hashed the blob, recorded its
	// commP and handed the row on to aggregation.
	commpOutcomeOK = "ok"
	// commpOutcomeReused labels a run that did the same with a commP that was
	// already known, and hashed nothing: one calculated during the upload or
	// by an earlier run, or the piece CID the blob is named by. It takes
	// milliseconds, so it is kept apart from the runs that hash.
	commpOutcomeReused = "reused"
	// commpOutcomeSkipped labels a run that had nothing to compute: the
	// removal sweep had cancelled the row, or an earlier attempt had already
	// recorded the commP. It costs a query or two, so it is kept apart from
	// the runs that hash.
	commpOutcomeSkipped = "skipped"
	// commpOutcomeError labels a run that failed and will be retried.
	commpOutcomeError = "error"
)

// commpTaskMetrics records the commP task runs on this node: how many run
// now, to compare with piri_pdp_commp_max_tasks, and how long each took, by
// outcome. A running count at the cap means every commP slot is busy. The
// duration of the ok runs is what one commP costs, and with the hashed bytes
// counter it gives the rate one task hashes at.
type commpTaskMetrics struct {
	running  atomic.Int64
	duration metric.Float64Histogram
}

func newCommPTaskMetrics(meter metric.Meter) (*commpTaskMetrics, error) {
	m := &commpTaskMetrics{}
	duration, err := meter.Float64Histogram(
		"piri_pdp_commp_task_duration_seconds",
		metric.WithDescription("How long a commP task run took, by outcome"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300),
	)
	if err != nil {
		return nil, fmt.Errorf("create commp task duration histogram: %w", err)
	}
	m.duration = duration
	if _, err := meter.Int64ObservableGauge(
		"piri_pdp_commp_running_tasks",
		metric.WithDescription("commP tasks running on this node now"),
		metric.WithUnit("{task}"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(m.running.Load())
			return nil
		}),
	); err != nil {
		return nil, fmt.Errorf("create commp running tasks gauge: %w", err)
	}
	return m, nil
}

// start counts one task run as running until the returned function records
// its outcome. A nil receiver records nothing.
func (m *commpTaskMetrics) start(ctx context.Context) func(outcome string) {
	if m == nil {
		return func(string) {}
	}
	m.running.Add(1)
	began := time.Now()
	return func(outcome string) {
		m.running.Add(-1)
		m.duration.Record(context.WithoutCancel(ctx), time.Since(began).Seconds(),
			metric.WithAttributes(attribute.String("outcome", outcome)))
	}
}

type commpBacklog struct {
	held          int64
	due           int64
	oldestDue     time.Duration
	claimed       int64
	oldestClaimed time.Duration
}

// backlog measures the unclaimed, settled pipeline rows against the current
// delay: those still held by it and those due, with how long the oldest due
// row has waited past its due time. A row whose blob has a removal pending
// is left out, as the claims leave it out: it is the sweep's to cancel, and
// counting it as due would show claims stalled while they are working.
//
// It also counts the claimed rows with no commP yet whose task is still in
// harmony_task, running or waiting for a slot, with how long the oldest has
// been past its due time, or zero if a raised delay puts that time ahead. A
// row whose task gave up after its last retry keeps its commp_task_id but has
// no task left, so it is not counted as waiting.
func (t *CommPTask) backlog(ctx context.Context) (commpBacklog, error) {
	var rows []struct {
		Held          int64   `db:"held"`
		Due           int64   `db:"due"`
		Oldest        float64 `db:"oldest"`
		Claimed       int64   `db:"claimed"`
		OldestClaimed float64 `db:"oldest_claimed"`
	}
	if err := t.db.Select(ctx, &rows, `
		WITH unclaimed AS (
		    SELECT created_at,
		           created_at + make_interval(secs => $1::double precision) AS due_at
		    FROM pdp_blob_pipeline
		    WHERE commp_task_id IS NULL AND aggregate_root IS NULL AND NOT staged
		      AND NOT EXISTS (SELECT 1 FROM pdp_pending_piece_removals r WHERE r.digest = pdp_blob_pipeline.digest)
		), claimed AS (
		    SELECT created_at + make_interval(secs => $1::double precision) AS due_at
		    FROM pdp_blob_pipeline
		    WHERE commp_task_id IS NOT NULL AND commp IS NULL
		      AND EXISTS (SELECT 1 FROM harmony_task h WHERE h.id = pdp_blob_pipeline.commp_task_id)
		)
		SELECT (SELECT count(*) FROM unclaimed WHERE due_at > now()) AS held,
		       (SELECT count(*) FROM unclaimed WHERE due_at <= now()) AS due,
		       coalesce((SELECT extract(epoch FROM now() - min(due_at)) FROM unclaimed WHERE due_at <= now()), 0)::double precision AS oldest,
		       (SELECT count(*) FROM claimed) AS claimed,
		       greatest(coalesce((SELECT extract(epoch FROM now() - min(due_at)) FROM claimed), 0), 0)::double precision AS oldest_claimed
	`, t.delaySeconds()); err != nil {
		return commpBacklog{}, fmt.Errorf("measuring commp backlog: %w", err)
	}
	if len(rows) == 0 {
		return commpBacklog{}, nil
	}
	return commpBacklog{
		held:          rows[0].Held,
		due:           rows[0].Due,
		oldestDue:     time.Duration(rows[0].Oldest * float64(time.Second)),
		claimed:       rows[0].Claimed,
		oldestClaimed: time.Duration(rows[0].OldestClaimed * float64(time.Second)),
	}, nil
}
