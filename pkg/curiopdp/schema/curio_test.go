package schema_test

import (
	"bufio"
	"os"
	"strings"
	"testing"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/internal/testutil"
)

// piriOwnTables are Piri tables that share a name with a Curio table but
// have their own shape.
var piriOwnTables = map[string]bool{
	"ipni_head": true,
}

// TestSchemaCoversCurio checks Piri's curated schema against the migrations
// of the Curio module in go.mod. Curio's tasks run their SQL on Piri's
// schema, so a Curio column or table Piri lacks fails at runtime, not at
// build. Every Curio table is either in Piri's schema with all of Curio's
// columns, or listed in testdata/curio_tables_left_out.txt.
func TestSchemaCoversCurio(t *testing.T) {
	piri := columns(t, testutil.NewHarmonyDB(t))
	curio := columns(t, testutil.NewCurioHarmonyDB(t))
	leftOut := readLeftOut(t)

	for table, curioCols := range curio {
		piriCols, held := piri[table]
		if leftOut[table] {
			assert.False(t, held, "table %s is in Piri's schema and in the left-out list; drop it from the list", table)
			continue
		}
		if !held {
			t.Errorf("Curio table %s is missing: add it to a Piri migration, or to testdata/curio_tables_left_out.txt if no Curio code Piri runs uses it", table)
			continue
		}
		if piriOwnTables[table] {
			continue
		}
		for col, typ := range curioCols {
			got, ok := piriCols[col]
			if assert.True(t, ok, "column %s.%s (%s) is missing: add it to a Piri migration", table, col, typ) {
				assert.Equal(t, typ, got, "column %s.%s type", table, col)
			}
		}
	}
	for table := range leftOut {
		assert.Contains(t, curio, table, "left-out table %s is no longer in Curio; drop it from the list", table)
	}
}

// columns maps each table in the database's schema to its columns' types.
func columns(t *testing.T, db *harmonydb.DB) map[string]map[string]string {
	t.Helper()
	var rows []struct {
		Table  string `db:"table_name"`
		Column string `db:"column_name"`
		Type   string `db:"data_type"`
	}
	require.NoError(t, db.Select(t.Context(), &rows, `
		SELECT table_name, column_name, data_type
		FROM information_schema.columns
		WHERE table_schema = current_schema()`))
	tables := map[string]map[string]string{}
	for _, r := range rows {
		if tables[r.Table] == nil {
			tables[r.Table] = map[string]string{}
		}
		tables[r.Table][r.Column] = r.Type
	}
	return tables
}

func readLeftOut(t *testing.T) map[string]bool {
	t.Helper()
	f, err := os.Open("testdata/curio_tables_left_out.txt")
	require.NoError(t, err)
	defer f.Close()
	leftOut := map[string]bool{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		leftOut[line] = true
	}
	require.NoError(t, s.Err())
	return leftOut
}
