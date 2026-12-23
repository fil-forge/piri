package schema_test

import (
	"testing"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/internal/testutil"
)

// TestHotLookupsHaveAnIndex covers lookups that run once a task or once a
// piece, on tables that grow with the pieces a node stores. The planner is
// told to avoid sequential scans, so it picks one only when no index fits the
// query, on an empty table too.
func TestHotLookupsHaveAnIndex(t *testing.T) {
	db := testutil.NewHarmonyDB(t)
	// harmonydb takes only constant SQL, so each case holds its own query.
	for name, explain := range map[string]func(tx *harmonydb.Tx, plan *string) error{
		"piece to blob": func(tx *harmonydb.Tx, plan *string) error {
			return tx.QueryRow(`EXPLAIN (FORMAT JSON) SELECT mhash FROM pdp_piece_mh_to_commp WHERE commp = 'x'`).Scan(plan)
		},
		"commP task": func(tx *harmonydb.Tx, plan *string) error {
			return tx.QueryRow(`EXPLAIN (FORMAT JSON) SELECT digest, commp FROM pdp_blob_pipeline WHERE commp_task_id = 1`).Scan(plan)
		},
		"settle task": func(tx *harmonydb.Tx, plan *string) error {
			return tx.QueryRow(`EXPLAIN (FORMAT JSON) SELECT digest FROM pdp_blob_pipeline WHERE settle_task_id = 1`).Scan(plan)
		},
		"piece to roots": func(tx *harmonydb.Tx, plan *string) error {
			return tx.QueryRow(`EXPLAIN (FORMAT JSON) SELECT data_set, piece_id FROM pdp_data_set_pieces WHERE sub_piece = 'x'`).Scan(plan)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var plan string
			_, err := db.BeginTransaction(t.Context(), func(tx *harmonydb.Tx) (bool, error) {
				if _, err := tx.Exec(`SET LOCAL enable_seqscan = off`); err != nil {
					return false, err
				}
				return false, explain(tx, &plan)
			})
			require.NoError(t, err)
			require.Contains(t, plan, "Index")
			require.NotContains(t, plan, "Seq Scan")
		})
	}
}
