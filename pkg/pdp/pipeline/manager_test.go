package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/config"
	piritestutil "github.com/fil-forge/piri/pkg/internal/testutil"
)

// staticConfig keeps BatchSize above anything Submit buffers so flush never
// reaches the AddRoots claim (which needs a running task engine).
type staticConfig struct{ batch uint }

func (c staticConfig) PollInterval() time.Duration { return time.Minute }
func (c staticConfig) BatchSize() uint             { return c.batch }
func (c staticConfig) Subscribe(config.Key, func(old, new any)) (func(), error) {
	return func() {}, nil
}

// TestSubmit_BuffersEachFoldedRootOnce: Submit writes one submission row per
// folded root, however often the root is submitted.
func TestSubmit_BuffersEachFoldedRootOnce(t *testing.T) {
	db := piritestutil.NewHarmonyDB(t)
	m := NewSubmissionManager(db, staticConfig{batch: 100}, &AddRootsTask{})
	ctx := context.Background()
	a := foldAll(t, db, insertPieceRows(t, db, []pieceRow{{seed: "any-blob", pieceSeed: "any-piece"}}))

	require.NoError(t, m.Submit(ctx, a.Root))
	require.NoError(t, m.Submit(ctx, a.Root))
	require.NoError(t, m.Submit(ctx))

	var roots []string
	require.NoError(t, db.Select(ctx, &roots, `SELECT root FROM pdp_root_submissions`))
	require.Equal(t, []string{a.Root.String()}, roots)
}
