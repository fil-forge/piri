package pipeline

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/ipfs/go-cid"

	"github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/aggregation/manager"
	aggtypes "github.com/fil-forge/piri/pkg/pdp/aggregation/types"
	"github.com/fil-forge/piri/pkg/pdp/promise"
	pdptypes "github.com/fil-forge/piri/pkg/pdp/types"
)

const AddRootsTaskName = "PDPAddRoots"

// AddRootsTask submits a claimed batch of aggregate roots on-chain: it
// issues the piece-accept receipts, calls AddRoots (idempotent per root —
// a retried batch skips roots already staged), and retires the batch's
// pipeline and submission rows. Its IAmBored is the poll-interval flush of
// partial batches, replacing the previous manager's process loop.
type AddRootsTask struct {
	db       *harmonydb.DB
	api      pdptypes.ProofSetAPI
	proofSet pdptypes.ProofSetIDProvider
	accepter *manager.PieceAcceptor
	cfg      manager.ConfigProvider
	maxTasks int

	add promise.Promise[harmonytask.AddTaskFunc]

	boredMu   sync.Mutex
	lastBored time.Time
}

func NewAddRootsTask(
	db *harmonydb.DB,
	api pdptypes.ProofSetAPI,
	proofSet pdptypes.ProofSetIDProvider,
	accepter *manager.PieceAcceptor,
	cfg manager.ConfigProvider,
	managerCfg app.AggregateManagerConfig,
) *AddRootsTask {
	return &AddRootsTask{
		db: db, api: api, proofSet: proofSet, accepter: accepter, cfg: cfg,
		maxTasks: int(managerCfg.MaxTasks),
	}
}

func (t *AddRootsTask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	var rows []struct {
		Root string `db:"root"`
	}
	if err := t.db.Select(ctx, &rows, `
		SELECT root FROM pdp_root_submissions WHERE add_task_id = $1
	`, taskID); err != nil {
		return false, fmt.Errorf("loading claimed roots: %w", err)
	}
	if len(rows) == 0 {
		return true, nil
	}

	aggregates := make([]aggtypes.Aggregate, len(rows))
	rootStrs := make([]string, len(rows))
	for i, r := range rows {
		c, err := cid.Parse(r.Root)
		if err != nil {
			return false, fmt.Errorf("parsing root cid %s: %w", r.Root, err)
		}
		if aggregates[i], err = loadAggregate(ctx, t.db, c); err != nil {
			return false, fmt.Errorf("reading aggregate %s: %w", c, err)
		}
		rootStrs[i] = r.Root
	}

	if err := t.accepter.AcceptPieces(ctx, aggregates); err != nil {
		return false, fmt.Errorf("issuing piece-accept receipts: %w", err)
	}

	proofSetID, err := t.proofSet.ProofSetID(ctx)
	if err != nil {
		return false, fmt.Errorf("getting proof set ID: %w", err)
	}

	roots := make([]pdptypes.RootAdd, len(aggregates))
	for i, a := range aggregates {
		subRoots := make([]cid.Cid, len(a.Pieces))
		for j, p := range a.Pieces {
			subRoots[j] = p.Link
		}
		roots[i] = pdptypes.RootAdd{Root: a.Root, SubRoots: subRoots}
	}

	txHash, err := t.api.AddRoots(ctx, proofSetID, roots)
	if err != nil {
		return false, fmt.Errorf("adding roots: %w", err)
	}
	log.Infow("added roots", "count", len(roots), "tx", txHash)

	if err := t.retire(ctx, taskID, rootStrs); err != nil {
		return false, err
	}
	return true, nil
}

// retire deletes a submitted batch: staged pieces are tracked in the pdpv0
// tables from here on, so the pipeline rows (with the aggregates stored on
// them) and the submission buffer rows are done.
func (t *AddRootsTask) retire(ctx context.Context, taskID harmonytask.TaskID, roots []string) error {
	_, err := t.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		if _, err := tx.Exec(lockRootSubmissions); err != nil {
			return false, fmt.Errorf("locking root submissions: %w", err)
		}
		if _, err := tx.Exec(`
			DELETE FROM pdp_blob_pipeline WHERE aggregate_root = ANY($1)
		`, roots); err != nil {
			return false, fmt.Errorf("retiring pipeline rows: %w", err)
		}
		if _, err := tx.Exec(`
			DELETE FROM pdp_root_submissions WHERE add_task_id = $1
		`, taskID); err != nil {
			return false, fmt.Errorf("retiring submission rows: %w", err)
		}
		return true, nil
	}, harmonydb.OptionRetry())
	return err
}

// lockRootSubmissions serializes retire against healSubmissions until the
// transaction ends.
const lockRootSubmissions = `SELECT pg_advisory_xact_lock(hashtextextended('pdp_root_submissions', 0))`

// healSubmissions re-creates submission rows lost between a fold and its
// Submit call, from the pipeline rows that carry an aggregate_root, and frees
// the rows of a PDPAddRoots task the engine has given up on (it deletes a task
// after MaxFailures), so a later claim picks them up again. It takes the lock
// retire holds: a heal that ran while retire's transaction was open
// would read the pipeline rows retire is deleting and put back the submission
// row retire deleted, leaving a root with no pieces.
func healSubmissions(ctx context.Context, db *harmonydb.DB) error {
	_, err := db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		if _, err := tx.Exec(lockRootSubmissions); err != nil {
			return false, fmt.Errorf("locking root submissions: %w", err)
		}
		if _, err := tx.Exec(`
			INSERT INTO pdp_root_submissions (root)
			SELECT DISTINCT aggregate_root FROM pdp_blob_pipeline
			WHERE aggregate_root IS NOT NULL
			ON CONFLICT (root) DO NOTHING
		`); err != nil {
			return false, fmt.Errorf("healing submission rows: %w", err)
		}
		n, err := tx.Exec(`
			UPDATE pdp_root_submissions SET add_task_id = NULL
			WHERE add_task_id IS NOT NULL
			  AND NOT EXISTS (SELECT 1 FROM harmony_task WHERE id = pdp_root_submissions.add_task_id)
		`)
		if err != nil {
			return false, fmt.Errorf("reclaiming submission rows: %w", err)
		}
		if n > 0 {
			log.Warnw("reclaimed submission rows from a PDPAddRoots task the engine gave up on", "rows", n)
		}
		return true, nil
	}, harmonydb.OptionRetry())
	return err
}

func (t *AddRootsTask) CanAccept(ids []harmonytask.TaskID, engine *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	return ids, nil
}

func (t *AddRootsTask) TypeDetails() harmonytask.TaskTypeDetails {
	return harmonytask.TaskTypeDetails{
		Max:  taskhelp.Max(t.maxTasks),
		Name: AddRootsTaskName,
		Cost: resources.Resources{
			Cpu: 0, // nearly all of a task is waiting for its transaction
			Ram: 64 << 20,
		},
		MaxFailures: 50,
		RetryWait:   taskhelp.RetryWaitLinear(10*time.Second, 10*time.Second),
		// The poll-interval flush: claim any buffered roots (partial batch
		// included) once per poll interval, like the old manager loop. Rate
		// is interval-guarded because IAmBored fires on every idle scheduler
		// pass; a pass with nothing to claim rolls back without churn.
		IAmBored: func(add harmonytask.AddTaskFunc) error {
			t.boredMu.Lock()
			if time.Since(t.lastBored) < t.cfg.PollInterval() {
				t.boredMu.Unlock()
				return nil
			}
			t.lastBored = time.Now()
			t.boredMu.Unlock()

			if err := healSubmissions(context.Background(), t.db); err != nil {
				return err
			}

			batchSize := int(t.cfg.BatchSize())
			add(func(id harmonytask.TaskID, tx *harmonydb.Tx) (bool, error) {
				n, err := tx.Exec(`
					UPDATE pdp_root_submissions SET add_task_id = $1
					WHERE root IN (
						SELECT root FROM pdp_root_submissions
						WHERE add_task_id IS NULL
						ORDER BY created_at LIMIT $2
					)
				`, id, batchSize)
				return n > 0, err
			})
			return nil
		},
	}
}

func (t *AddRootsTask) Adder(taskFunc harmonytask.AddTaskFunc) {
	t.add.Set(taskFunc)
}

var _ = harmonytask.Reg(&AddRootsTask{})
var _ harmonytask.TaskInterface = &AddRootsTask{}
