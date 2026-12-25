package pipeline

import (
	"context"
	"fmt"
	"time"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"

	libpiece "github.com/fil-forge/libforge/piece"

	"github.com/fil-forge/piri/pkg/pdp/aggregation/aggregator"
	"github.com/fil-forge/piri/pkg/pdp/promise"
)

const AggregateTaskName = "PDPAggregate"

// AggregateTask folds commP'd pipeline rows into aggregates. Each run folds
// EVERY unaggregated row — the buffer is derived from pdp_blob_pipeline
// rather than persisted, and Max=1 serializes folds so two tasks never
// aggregate the same rows. So the commp task's handoff spawns a task for a
// piece only when it finds none waiting to run; otherwise the piece joins the
// waiting task (both recorded in agg_task_id). Rows below the aggregation
// threshold stay buffered (aggregate_root NULL) until later pieces push
// them over.
//
// The fold runs in a single transaction with the candidate rows locked
// (FOR UPDATE) so the removal sweep's cancel — DELETE WHERE aggregate_root
// IS NULL — serializes against it: a row is either cancelled before the
// fold reads it, or folded and no longer cancellable. Without the lock a
// row could be deleted after the fold read it, producing an aggregate that
// proves deleted bytes.
type AggregateTask struct {
	db        *harmonydb.DB
	submitter RootSubmitter
	policy    aggregator.Policy

	add promise.Promise[harmonytask.AddTaskFunc]
}

func NewAggregateTask(db *harmonydb.DB, submitter RootSubmitter, policy aggregator.Policy) *AggregateTask {
	return &AggregateTask{db: db, submitter: submitter, policy: policy}
}

// spawn hands the blob's piece to a PDPAggregate task, deduped on agg_task_id:
// one that is waiting to run if there is one, else a new one. The caller has
// committed the row's commp. Best-effort; IAmBored recovers lost spawns.
func (t *AggregateTask) spawn(ctx context.Context, blob multihash.Multihash) {
	joined, err := t.join(ctx, blob)
	if err != nil {
		log.Warnw("joining a waiting aggregate task; spawning one", "blob", blob.String(), "error", err)
	}
	if joined {
		return
	}
	t.add.Val(ctx)(func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) {
		n, err := tx.Exec(`
			UPDATE pdp_blob_pipeline SET agg_task_id = $1
			WHERE digest = $2 AND agg_task_id IS NULL AND aggregate_root IS NULL
		`, id, []byte(blob))
		return n > 0, err
	})
}

// join records a waiting task as the one that folds the blob's piece, and
// reports whether there was one. A task with no owner has yet to run, so it
// reads the rows after this statement and finds this one, even if it is
// claimed meanwhile. A task with an owner may have read them already, and one
// that has failed would hold the piece back until its retry. The order lets
// the lookup use an index however many tasks are queued.
func (t *AggregateTask) join(ctx context.Context, blob multihash.Multihash) (bool, error) {
	n, err := t.db.Exec(ctx, `
		UPDATE pdp_blob_pipeline p SET agg_task_id = w.id
		FROM (
			SELECT id FROM harmony_task
			WHERE name = $1 AND owner_id IS NULL AND retries = 0
			ORDER BY update_time LIMIT 1
		) w
		WHERE p.digest = $2 AND p.agg_task_id IS NULL AND p.aggregate_root IS NULL
	`, AggregateTaskName, []byte(blob))
	return n > 0, err
}

func (t *AggregateTask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	var roots []cid.Cid
	if _, err := t.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		roots = roots[:0]

		var rows []struct {
			Blob  []byte `db:"digest"`
			Commp string `db:"commp"`
		}
		if err := tx.Select(&rows, `
			SELECT digest, commp FROM pdp_blob_pipeline
			WHERE commp IS NOT NULL AND aggregate_root IS NULL
			ORDER BY created_at, digest
			FOR UPDATE
		`); err != nil {
			return false, fmt.Errorf("loading unaggregated pieces: %w", err)
		}
		if len(rows) == 0 {
			return false, nil
		}

		pieces := make([]libpiece.Piece, 0, len(rows))
		digestsByPiece := make(map[string][][]byte, len(rows))
		for _, r := range rows {
			digestsByPiece[r.Commp] = append(digestsByPiece[r.Commp], r.Blob)
			c, err := cid.Parse(r.Commp)
			if err != nil {
				return false, fmt.Errorf("parsing piece cid %s: %w", r.Commp, err)
			}
			p, err := libpiece.FromCID(c)
			if err != nil {
				return false, fmt.Errorf("decoding piece %s: %w", r.Commp, err)
			}
			pieces = append(pieces, p)
		}

		aggregates, err := aggregator.Append(pieces, t.policy)
		if err != nil {
			return false, fmt.Errorf("folding aggregates: %w", err)
		}
		if len(aggregates) == 0 {
			// Below threshold: rows stay buffered until more pieces arrive.
			return false, nil
		}

		for _, a := range aggregates {
			digests := make([][]byte, len(a.Pieces))
			for i, p := range a.Pieces {
				link := p.Link.String()
				queue := digestsByPiece[link]
				if len(queue) == 0 {
					return false, fmt.Errorf("aggregate %s holds piece %s, which no loaded row has", a.Root, link)
				}
				digests[i], digestsByPiece[link] = queue[0], queue[1:]
			}
			if err := storeAggregate(tx, a, digests); err != nil {
				return false, fmt.Errorf("storing aggregate %s: %w", a.Root, err)
			}
			roots = append(roots, a.Root)
			log.Infow("aggregate created", "root", a.Root.String(), "pieces", len(a.Pieces))
		}
		return true, nil
	}, harmonydb.OptionRetry()); err != nil {
		return false, err
	}

	if len(roots) > 0 {
		// Submission-row insert is idempotent and the manager heals missing
		// rows from aggregate_root marks, so a crash here loses nothing.
		if err := t.submitter.Submit(ctx, roots...); err != nil {
			return false, fmt.Errorf("submitting aggregates: %w", err)
		}
	}
	return true, nil
}

func (t *AggregateTask) CanAccept(ids []harmonytask.TaskID, engine *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	return ids, nil
}

func (t *AggregateTask) TypeDetails() harmonytask.TaskTypeDetails {
	return harmonytask.TaskTypeDetails{
		Max:  taskhelp.Max(1), // serialize folds — the derived buffer requires it
		Name: AggregateTaskName,
		Cost: resources.Resources{
			Cpu: 1,
			Ram: 64 << 20,
		},
		MaxFailures: 50,
		RetryWait:   taskhelp.RetryWaitLinear(5*time.Second, 5*time.Second),
		MayFollow:   []string{CommPTaskName},
		// Scavenge pieces whose aggregation spawn was lost, e.g. when the
		// process died between the commP result and the spawn.
		IAmBored: func(add harmonytask.AddTaskFunc) error {
			add(func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) {
				n, err := tx.Exec(`
					UPDATE pdp_blob_pipeline SET agg_task_id = $1
					WHERE digest = (
						SELECT digest FROM pdp_blob_pipeline
						WHERE commp IS NOT NULL AND aggregate_root IS NULL AND agg_task_id IS NULL
						ORDER BY created_at LIMIT 1
					)
				`, id)
				return n > 0, err
			})
			return nil
		},
	}
}

func (t *AggregateTask) Adder(taskFunc harmonytask.AddTaskFunc) {
	t.add.Set(taskFunc)
}

var _ = harmonytask.Reg(&AggregateTask{})
var _ harmonytask.TaskInterface = &AggregateTask{}
