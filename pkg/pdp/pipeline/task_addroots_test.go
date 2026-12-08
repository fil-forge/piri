package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/curiopdp/schema"
	"github.com/fil-forge/piri/pkg/internal/testutil"
	"github.com/fil-forge/piri/pkg/pdp/aggregation/manager"
)

// fixedConfig flushes on every IAmBored call. The embedded interface is nil:
// a call to any other method panics.
type fixedConfig struct{ manager.ConfigProvider }

func (fixedConfig) PollInterval() time.Duration { return 0 }
func (fixedConfig) BatchSize() uint             { return 10 }

// TestAddRoots_HealDuringRetireLeavesNoSubmission: a heal that starts while
// retire's transaction is open, between its deletes and its commit, must not
// put back the submission row retire deleted. That row would name a root with
// no pieces and fail every batch it is claimed into ("aggregate ... has no
// pieces"). Both heal callers are covered, and so is a Submit that names the
// root being retired.
func TestAddRoots_HealDuringRetireLeavesNoSubmission(t *testing.T) {
	heals := map[string]func(t *testing.T, db *harmonydb.DB, task *AddRootsTask, root cid.Cid) error{
		"IAmBored flush": func(t *testing.T, db *harmonydb.DB, task *AddRootsTask, _ cid.Cid) error {
			return task.TypeDetails().IAmBored(fakeAdder(t, db))
		},
		"Submit flush": func(t *testing.T, db *harmonydb.DB, task *AddRootsTask, _ cid.Cid) error {
			task.Adder(fakeAdder(t, db))
			return NewSubmissionManager(db, fixedConfig{}, task).Submit(context.Background())
		},
		"Submit of the retiring root": func(t *testing.T, db *harmonydb.DB, task *AddRootsTask, root cid.Cid) error {
			task.Adder(fakeAdder(t, db))
			return NewSubmissionManager(db, fixedConfig{}, task).Submit(context.Background(), root)
		},
	}
	for name, heal := range heals {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := testutil.NewHarmonyDB(t)
			a := foldAll(t, db, insertPieceRows(t, db, []pieceRow{{seed: "any-blob", pieceSeed: "any-piece"}}))
			_, err := db.Exec(ctx, `INSERT INTO pdp_root_submissions (root, add_task_id) VALUES ($1, 7)`, a.Root.String())
			require.NoError(t, err)

			// Hold retire after its deletes: the trigger waits on an advisory
			// lock the test holds until the heal is blocked or done.
			_, err = db.Exec(ctx, `
				CREATE FUNCTION hold_retire() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN PERFORM pg_advisory_xact_lock(42); RETURN NULL; END $$;
				CREATE TRIGGER hold_retire AFTER DELETE ON pdp_root_submissions
				FOR EACH STATEMENT EXECUTE FUNCTION hold_retire();
			`)
			require.NoError(t, err)
			locked, release := make(chan struct{}), make(chan struct{})
			lockDone := make(chan error, 1)
			go func() {
				_, err := db.BeginTransaction(context.Background(), func(tx *harmonydb.Tx) (bool, error) {
					if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(42)`); err != nil {
						return false, err
					}
					close(locked)
					<-release
					return true, nil
				})
				lockDone <- err
			}()
			<-locked

			task := &AddRootsTask{db: db, cfg: fixedConfig{}}
			retireDone := make(chan error, 1)
			go func() { retireDone <- task.retire(context.Background(), 7, []string{a.Root.String()}) }()
			waitForBlocked(t, db, 1, nil)

			healDone := make(chan error, 1)
			go func() { healDone <- heal(t, db, task, a.Root) }()
			waitForBlocked(t, db, 2, healDone)

			close(release)
			require.NoError(t, <-lockDone)
			require.NoError(t, <-retireDone)
			require.NoError(t, <-healDone)

			var roots []string
			require.NoError(t, db.Select(ctx, &roots, `SELECT root FROM pdp_root_submissions`))
			require.Empty(t, roots)
		})
	}
}

// TestSubmit_AfterRetireLeavesNoSubmission: a fold task that stalls between
// committing its fold and calling Submit can find its root already staged by
// a heal, submitted and retired. Its late Submit must not put the root back.
func TestSubmit_AfterRetireLeavesNoSubmission(t *testing.T) {
	ctx := t.Context()
	db := testutil.NewHarmonyDB(t)
	a := foldAll(t, db, insertPieceRows(t, db, []pieceRow{{seed: "any-blob", pieceSeed: "any-piece"}}))
	// A heal staged the root and an AddRoots task claimed and retired it.
	_, err := db.Exec(ctx, `INSERT INTO pdp_root_submissions (root, add_task_id) VALUES ($1, 7)`, a.Root.String())
	require.NoError(t, err)
	task := &AddRootsTask{db: db, cfg: fixedConfig{}}
	require.NoError(t, task.retire(ctx, 7, []string{a.Root.String()}))

	require.NoError(t, NewSubmissionManager(db, fixedConfig{}, task).Submit(ctx, a.Root))

	var roots []string
	require.NoError(t, db.Select(ctx, &roots, `SELECT root FROM pdp_root_submissions`))
	require.Empty(t, roots)
}

// TestHeal_FreesRowsOfGoneTasks: the heal puts rows claimed by a task the
// engine has deleted back in the pool, and leaves a live task's rows claimed.
func TestHeal_FreesRowsOfGoneTasks(t *testing.T) {
	ctx := t.Context()
	db := testutil.NewHarmonyDB(t)
	_, err := db.Exec(ctx, `INSERT INTO harmony_task (id, posted_time, added_by, name) VALUES (7, now(), 1, 'PDPAddRoots')`)
	require.NoError(t, err)
	// Task 8 has no harmony_task row: the engine deleted it after MaxFailures.
	_, err = db.Exec(ctx, `
		INSERT INTO pdp_root_submissions (root, add_task_id)
		VALUES ('any-live-task-root', 7), ('any-gone-task-root', 8)
	`)
	require.NoError(t, err)

	require.NoError(t, healSubmissions(ctx, db))

	var rows []struct {
		Root      string `db:"root"`
		AddTaskID *int64 `db:"add_task_id"`
	}
	require.NoError(t, db.Select(ctx, &rows, `SELECT root, add_task_id FROM pdp_root_submissions ORDER BY root`))
	live := int64(7)
	require.Equal(t, []struct {
		Root      string `db:"root"`
		AddTaskID *int64 `db:"add_task_id"`
	}{{"any-gone-task-root", nil}, {"any-live-task-root", &live}}, rows)
}

// waitForBlocked waits until n statements in the test database are blocked
// on a lock, or until done has a result.
func waitForBlocked(t *testing.T, db *harmonydb.DB, n int, done chan error) {
	t.Helper()
	require.Eventually(t, func() bool {
		if len(done) > 0 {
			return true
		}
		var blocked int
		err := db.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
		`).Scan(&blocked)
		return err == nil && blocked >= n
	}, 10*time.Second, 20*time.Millisecond, "fewer than %d statements blocked on a lock", n)
}

// TestMigration13_DropsSubmissionsWithoutPieces: the 00000013 migration drops
// submission rows whose root has no pipeline rows and keeps the rest.
func TestMigration13_DropsSubmissionsWithoutPieces(t *testing.T) {
	ctx := t.Context()
	db := testutil.NewHarmonyDB(t)
	kept := foldAll(t, db, insertPieceRows(t, db, []pieceRow{{seed: "any-blob", pieceSeed: "any-piece"}}))
	// No pipeline row carries this root, as after a heal raced a retirement.
	const orphan = "any-root-without-pieces"
	_, err := db.Exec(ctx, `
		INSERT INTO pdp_root_submissions (root, add_task_id) VALUES ($1, 7), ($2, 7)
	`, kept.Root.String(), orphan)
	require.NoError(t, err)

	// The test database already ran every migration; the DELETE re-runs
	// safely. harmonydb only runs literal SQL, so EXECUTE runs the file.
	migration, err := schema.FS.ReadFile("sql/00000013-drop-orphan-root-submissions.sql")
	require.NoError(t, err)
	_, err = db.Exec(ctx, `CREATE FUNCTION run_sql(q text) RETURNS void LANGUAGE plpgsql AS $$ BEGIN EXECUTE q; END $$`)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `SELECT run_sql($1)`, string(migration))
	require.NoError(t, err)

	var roots []string
	require.NoError(t, db.Select(ctx, &roots, `SELECT root FROM pdp_root_submissions`))
	require.Equal(t, []string{kept.Root.String()}, roots)
}
