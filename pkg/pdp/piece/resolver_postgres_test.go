package piece_test

import (
	"bytes"
	"testing"

	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/libforge/testutil"

	piritestutil "github.com/fil-forge/piri/pkg/internal/testutil"
	"github.com/fil-forge/piri/pkg/pdp/piece"
)

// Blobs that differ only in trailing zeros can share a v1 commP, which Curio's
// save-cache task looks a piece up by. The one that is parked is the answer,
// whichever was recorded first, and a blob that is not parked is not remembered
// as the answer.
func TestResolveToBlob_PrefersTheParkedOfTwoBlobsWithOneV1CommP(t *testing.T) {
	ctx := t.Context()
	db := piritestutil.NewHarmonyDB(t)
	resolver, err := piece.NewStoreResolver(piece.StoreResolverParams{DB: db})
	require.NoError(t, err)
	v1, err := commcid.DataCommitmentV1ToCID(bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)

	unparked, parked := testutil.RandomMultihash(t), testutil.RandomMultihash(t)
	unparkedV2, err := commcid.PieceCidV2FromV1(v1, 1023)
	require.NoError(t, err)
	parkedV2, err := commcid.PieceCidV2FromV1(v1, 1024)
	require.NoError(t, err)

	_, err = db.Exec(ctx, `
		INSERT INTO pdp_piece_mh_to_commp (mhash, size, commp, commp_v1) VALUES ($1, 1023, $2, $3)
	`, []byte(unparked), unparkedV2.String(), v1.String())
	require.NoError(t, err)
	got, ok, err := resolver.ResolveToBlob(ctx, v1.Hash())
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, unparked, got, "the only blob there is")

	_, err = db.Exec(ctx, `
		INSERT INTO pdp_piece_mh_to_commp (mhash, size, commp, commp_v1) VALUES ($1, 1024, $2, $3)
	`, []byte(parked), parkedV2.String(), v1.String())
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO pdp_services (id, pubkey, service_label) VALUES (1, $1, 'any-service')`, []byte{1})
	require.NoError(t, err)
	_, err = db.Exec(ctx, `
		WITH piece AS (
			INSERT INTO parked_pieces (piece_cid, piece_padded_size, piece_raw_size, long_term, complete)
			VALUES ($1, 2048, 1024, TRUE, TRUE) RETURNING id
		), ref AS (
			INSERT INTO parked_piece_refs (piece_id, data_url, long_term, data_headers)
			SELECT id, 'pdpstore://any-blob', TRUE, '{}'::jsonb FROM piece RETURNING ref_id
		)
		INSERT INTO pdp_piecerefs (service, piece_cid, piece_ref) SELECT 'any-service', $1, ref_id FROM ref
	`, parkedV2.String())
	require.NoError(t, err)

	got, ok, err = resolver.ResolveToBlob(ctx, v1.Hash())
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, parked, got)
}
