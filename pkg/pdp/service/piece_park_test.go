package service

import (
	"context"
	"errors"
	"testing"

	"github.com/filecoin-project/curio/lib/proof"
	"github.com/filecoin-project/curio/market/indexstore"
	"github.com/filecoin-project/curio/tasks/pdpv0"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"

	piritestutil "github.com/fil-forge/piri/pkg/internal/testutil"
	"github.com/fil-forge/piri/pkg/pdp/types"
)

// brokenCacheStore fails every layer it is given, and counts them.
type brokenCacheStore struct{ calls int }

func (s *brokenCacheStore) AddPDPLayer(context.Context, cid.Cid, []indexstore.NodeDigest) error {
	s.calls++
	return errors.New("layer not saved")
}

// parkAndReadCacheFlag parks a piece of the given padded size, with a cache
// store that fails, and returns the needs_save_cache flag ParkPiece set on its
// pdp_piecerefs row and how many layers it tried to store.
func parkAndReadCacheFlag(t *testing.T, seed string, paddedSize int64) (bool, int) {
	t.Helper()
	ctx := t.Context()
	db := piritestutil.NewHarmonyDB(t)
	_, err := db.Exec(ctx, `
		INSERT INTO pdp_services (id, pubkey, service_label)
		VALUES (1, $1, $2) ON CONFLICT DO NOTHING
	`, []byte{1}, types.ServiceLabel)
	require.NoError(t, err)

	commpV2, _ := testPiece(t, seed)
	pieceCid, err := cid.Decode(commpV2)
	require.NoError(t, err)
	store := &brokenCacheStore{}
	svc := &PDPService{db: db, name: types.ServiceLabel, proofCache: store}
	require.NoError(t, svc.ParkPiece(ctx, types.ParkPieceRequest{
		Blob:       mustMultihash(t, seed),
		PieceCID:   pieceCid,
		RawSize:    paddedSize / 128 * 127,
		PaddedSize: paddedSize,
		CacheLayer: make([][32]byte, paddedSize/pdpv0.PaddedReadSize),
	}))

	var needsSaveCache bool
	require.NoError(t, db.QueryRow(ctx,
		`SELECT needs_save_cache FROM pdp_piecerefs WHERE piece_cid = $1`, commpV2).Scan(&needsSaveCache))
	return needsSaveCache, store.calls
}

// The layer failed to save, so the piece stays flagged for the save-cache task.
func TestParkPiece_FlagsAPieceAboveTheCacheThresholdForItsLayer(t *testing.T) {
	flagged, layers := parkAndReadCacheFlag(t, "large", 2*int64(proof.MIN_PADDED_PIECE_SIZE_FOR_CACHE))
	require.True(t, flagged)
	require.Equal(t, 1, layers)
}

// Curio proves a piece at or below the threshold from a full in-memory tree,
// so it never needs a layer.
func TestParkPiece_LeavesAPieceAtTheCacheThresholdUnflagged(t *testing.T) {
	flagged, layers := parkAndReadCacheFlag(t, "small", int64(proof.MIN_PADDED_PIECE_SIZE_FOR_CACHE))
	require.False(t, flagged)
	require.Zero(t, layers)
}
