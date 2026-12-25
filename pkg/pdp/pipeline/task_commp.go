package pipeline

import (
	"context"
	"fmt"
	"runtime"
	"time"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/multiformats/go-multihash"
	"go.opentelemetry.io/otel"

	"github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/aggregation/commp"
	"github.com/fil-forge/piri/pkg/pdp/promise"
	"github.com/fil-forge/piri/pkg/pdp/types"
)

const CommPTaskName = "PDPCommP"

// boredClaimLimit caps the due rows one IAmBored call claims. With a delay
// set, IAmBored is how every row reaches its commP task, so it claims as many
// as are due rather than one; the cap bounds a single call when a backlog has
// built up. Tasks past the handler's Max sit unowned in harmony_task for the
// poller, on this node or another.
const boredClaimLimit = 256

// CommPTask computes a blob's commP, unless it was recorded with the upload
// (pdp.aggregation.commp.inline), and parks the piece, then hands the
// pipeline row to the aggregation stage. One task per pdp_blob_pipeline row,
// claimed via commp_task_id. Every step is idempotent — CalculateCommP
// dedups its mapping, parking is skipped when the piece already has refs,
// and the aggregation handoff dedups on agg_task_id — so a crashed task
// re-runs safely. A row whose blob is staged reaches this stage only once
// the settle task has moved the blob to its digest's key. The removal sweep
// cancels a row only while no live task holds it, so a task never records commp for a removed blob; a row cancelled
// before the task starts makes it complete as a noop.
//
// A row is due once the policy's delay has passed since it was created, and
// only a due row is claimed: by the spawn at acceptance when there is no
// delay, otherwise by IAmBored on the engine's poll. A row released before it
// is due is cancelled by the removal sweep and never costs a commP. A release
// queues the removal for the sweep rather than cancelling the row itself, so
// a row whose blob has a removal pending is not claimed either: the sweep
// decides whether to cancel the row or, if a racing accept revived the blob,
// to drop the removal and leave the row to be claimed.
//
// At most maxTasks run at once on a node, sized from the process's CPU quota
// (see commp.MaxTasks) so a burst of due blobs leaves CPU for request
// handling.
type CommPTask struct {
	db       *harmonydb.DB
	api      types.PieceAPI
	agg      *AggregateTask
	policy   commp.Policy
	maxTasks int
	metrics  *commpTaskMetrics

	add promise.Promise[harmonytask.AddTaskFunc]
}

func NewCommPTask(db *harmonydb.DB, api types.PieceAPI, agg *AggregateTask, policy commp.Policy, cfg app.CommpConfig) (*CommPTask, error) {
	procs := runtime.GOMAXPROCS(0)
	maxTasks := commp.MaxTasks(cfg.MaxTasks, procs)
	log.Infow("commp task concurrency", "max_tasks", maxTasks, "configured_max_tasks", cfg.MaxTasks, "gomaxprocs", procs)
	metrics, err := newCommPTaskMetrics(otel.GetMeterProvider().Meter("github.com/fil-forge/piri/pkg/pdp/pipeline"))
	if err != nil {
		return nil, err
	}
	return &CommPTask{db: db, api: api, agg: agg, policy: policy, maxTasks: maxTasks, metrics: metrics}, nil
}

// delaySeconds is the current delay as the seconds argument of the claim
// queries' make_interval.
func (t *CommPTask) delaySeconds() float64 {
	return t.policy.Delay().Seconds()
}

// spawn creates a PDPCommP task claiming the blob's pipeline row, if the row
// is claimable. Best-effort (AddTask swallows errors); IAmBored claims rows
// whose spawn was lost or that were not claimable yet.
func (t *CommPTask) spawn(ctx context.Context, blob multihash.Multihash) {
	t.add.Val(ctx)(func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) {
		n, err := tx.Exec(`
			UPDATE pdp_blob_pipeline SET commp_task_id = $1
			WHERE digest = $2 AND commp_task_id IS NULL AND NOT staged
			  AND created_at <= now() - make_interval(secs => $3::double precision)
			  AND NOT EXISTS (SELECT 1 FROM pdp_pending_piece_removals r WHERE r.digest = pdp_blob_pipeline.digest)
		`, id, []byte(blob), t.delaySeconds())
		return n > 0, err
	})
}

func (t *CommPTask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	finish := t.metrics.start(ctx)
	// Every return that is not a failure sets its outcome, so a run that
	// errors or panics is recorded as an error.
	outcome := commpOutcomeError
	defer func() { finish(outcome) }()

	var rows []struct {
		Blob  []byte  `db:"digest"`
		Commp *string `db:"commp"`
	}
	if err := t.db.Select(ctx, &rows, `
		SELECT digest, commp FROM pdp_blob_pipeline WHERE commp_task_id = $1
	`, taskID); err != nil {
		return false, fmt.Errorf("loading pipeline row: %w", err)
	}
	if len(rows) == 0 {
		// Row cancelled by the removal sweep (or never claimed): nothing to do.
		outcome = commpOutcomeSkipped
		return true, nil
	}
	// A commp_task_id claims exactly one row: digest is the table's primary
	// key and every claim UPDATE (spawn, IAmBored scavenge) keys on a single
	// digest. rows[0] below relies on this — a multi-row claim would strand
	// the extras, since a claimed commp_task_id is never cleared.
	blob := multihash.Multihash(rows[0].Blob)

	outcomeDone := commpOutcomeSkipped
	if rows[0].Commp == nil {
		res, err := t.api.CalculateCommP(ctx, blob)
		if err != nil {
			return false, fmt.Errorf("calculating commp for %s: %w", blob.String(), err)
		}
		outcomeDone = commpOutcomeReused
		if res.Hashed {
			outcomeDone = commpOutcomeOK
		}
		log.Infow("calculated commp", "blob", blob.String(), "piece", res.PieceCID.String())

		// Park once: a retried task (or a revived blob whose bytes are still
		// parked) must not double-insert the parked-piece chain.
		var parked bool
		if err := t.db.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM pdp_piecerefs WHERE piece_cid = $1)
		`, res.PieceCID.String()).Scan(&parked); err != nil {
			return false, fmt.Errorf("checking piece refs: %w", err)
		}
		if !parked {
			if err := t.api.ParkPiece(ctx, types.ParkPieceRequest{
				Blob:       blob,
				PieceCID:   res.PieceCID,
				RawSize:    res.RawSize,
				PaddedSize: res.PaddedSize,
				CacheLayer: res.CacheLayer,
			}); err != nil {
				return false, fmt.Errorf("parking piece: %w", err)
			}
		}

		if _, err := t.db.Exec(ctx, `
			UPDATE pdp_blob_pipeline SET commp = $1, commp_hashed_at = now() WHERE digest = $2
		`, res.PieceCID.String(), []byte(blob)); err != nil {
			return false, fmt.Errorf("recording commp: %w", err)
		}
	}

	// Handoff: give the piece to an aggregation task, a waiting one if there
	// is one. Dedup on agg_task_id; if the row vanished (cancelled) this does
	// nothing.
	t.agg.spawn(ctx, blob)
	outcome = outcomeDone
	return true, nil
}

func (t *CommPTask) CanAccept(ids []harmonytask.TaskID, engine *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	return ids, nil
}

func (t *CommPTask) TypeDetails() harmonytask.TaskTypeDetails {
	return harmonytask.TaskTypeDetails{
		Max:  taskhelp.Max(t.maxTasks),
		Name: CommPTaskName,
		Cost: resources.Resources{
			Cpu: 1,
			Ram: 256 << 20,
		},
		MaxFailures: 50,
		RetryWait:   taskhelp.RetryWaitLinear(5*time.Second, 5*time.Second),
		// Claim due rows that have no task: rows held back by the delay, and
		// rows whose spawn was lost (AddTask swallows errors, or the process
		// died between the Enqueue commit and the spawn). The engine calls
		// this on each poll in which it found no other work and this handler
		// has capacity, so a row is claimed within a poll of coming due.
		IAmBored: func(add harmonytask.AddTaskFunc) error {
			for range boredClaimLimit {
				claimed := false
				add(func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) {
					n, err := tx.Exec(`
						UPDATE pdp_blob_pipeline SET commp_task_id = $1
						WHERE commp_task_id IS NULL AND aggregate_root IS NULL AND NOT staged AND digest = (
							SELECT digest FROM pdp_blob_pipeline
							WHERE commp_task_id IS NULL AND aggregate_root IS NULL AND NOT staged
							  AND created_at <= now() - make_interval(secs => $2::double precision)
							  AND NOT EXISTS (SELECT 1 FROM pdp_pending_piece_removals r WHERE r.digest = pdp_blob_pipeline.digest)
							ORDER BY created_at LIMIT 1
						)
					`, id, t.delaySeconds())
					claimed = n > 0
					return claimed, err
				})
				if !claimed {
					break
				}
			}
			return nil
		},
	}
}

func (t *CommPTask) Adder(taskFunc harmonytask.AddTaskFunc) {
	t.add.Set(taskFunc)
}

var _ = harmonytask.Reg(&CommPTask{})
var _ harmonytask.TaskInterface = &CommPTask{}
