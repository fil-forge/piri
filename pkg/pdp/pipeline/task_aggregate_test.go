package pipeline

import (
	"testing"

	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/pdp/aggregation/aggregator"
)

// queueTask inserts a harmony_task row, owned when a run of it has started.
func (p testPipeline) queueTask(t *testing.T, id int, name string, started bool) {
	t.Helper()
	var owner *int
	if started {
		_, err := p.db.Exec(t.Context(), `
			INSERT INTO harmony_machines (id, host_and_port, cpu, ram, gpu) VALUES (1, 'node', 1, 1, 0)
			ON CONFLICT DO NOTHING
		`)
		require.NoError(t, err)
		one := 1
		owner = &one
	}
	_, err := p.db.Exec(t.Context(), `
		INSERT INTO harmony_task (id, name, posted_time, added_by, owner_id) VALUES ($1, $2, now(), 1, $3)
	`, id, name, owner)
	require.NoError(t, err)
}

// hashed inserts a pipeline row whose commP is known, and returns its blob.
func (p testPipeline) hashed(t *testing.T, seed string) multihash.Multihash {
	t.Helper()
	blob, v2, _ := testBlobAndPiece(t, seed)
	_, err := p.db.Exec(t.Context(), `
		INSERT INTO pdp_blob_pipeline (digest, commp) VALUES ($1, $2)
	`, []byte(blob), v2)
	require.NoError(t, err)
	return blob
}

func (p testPipeline) aggTask(t *testing.T, blob multihash.Multihash) *int64 {
	t.Helper()
	var id *int64
	require.NoError(t, p.db.QueryRow(t.Context(), `
		SELECT agg_task_id FROM pdp_blob_pipeline WHERE digest = $1
	`, []byte(blob)).Scan(&id))
	return id
}

// TestAggregateSpawn: a piece joins an aggregate task that is waiting to run,
// which will fold it with the rest. A task that has started may have read the
// rows already, and one that failed waits before it runs again, so the piece
// gets a new one, as it does when only other kinds of task wait.
func TestAggregateSpawn(t *testing.T) {
	// fakeAdder numbers the tasks it adds from 1.
	const waiting, added = int64(500), int64(1)
	for name, tc := range map[string]struct {
		queue func(t *testing.T, p testPipeline)
		want  int64
	}{
		"no task": {queue: func(*testing.T, testPipeline) {}, want: added},
		"task waiting": {
			queue: func(t *testing.T, p testPipeline) { p.queueTask(t, 500, AggregateTaskName, false) },
			want:  waiting,
		},
		"task started": {
			queue: func(t *testing.T, p testPipeline) { p.queueTask(t, 500, AggregateTaskName, true) },
			want:  added,
		},
		"task waiting to retry": {
			queue: func(t *testing.T, p testPipeline) {
				p.queueTask(t, 500, AggregateTaskName, false)
				_, err := p.db.Exec(t.Context(), `UPDATE harmony_task SET retries = 1 WHERE id = 500`)
				require.NoError(t, err)
			},
			want: added,
		},
		"one started and one waiting": {
			queue: func(t *testing.T, p testPipeline) {
				p.queueTask(t, 499, AggregateTaskName, true)
				p.queueTask(t, 500, AggregateTaskName, false)
			},
			want: waiting,
		},
		"another kind of task waiting": {
			queue: func(t *testing.T, p testPipeline) { p.queueTask(t, 500, CommPTaskName, false) },
			want:  added,
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newTestPipeline(t)
			agg := NewAggregateTask(p.db, nil, aggregator.Policy{})
			agg.Adder(fakeAdder(t, p.db))
			tc.queue(t, p)
			blob := p.hashed(t, "blob")

			agg.spawn(t.Context(), blob)

			got := p.aggTask(t, blob)
			require.NotNil(t, got, "a task folds the piece")
			require.Equal(t, tc.want, *got)
		})
	}
}
