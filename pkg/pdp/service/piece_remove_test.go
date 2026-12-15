package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	blobcmd "github.com/fil-forge/libforge/commands/blob"
	"github.com/fil-forge/libforge/testutil"
	"github.com/fil-forge/ucantone/ucan/promise"

	piritestutil "github.com/fil-forge/piri/pkg/internal/testutil"
	"github.com/fil-forge/piri/pkg/pdp/types"
	"github.com/fil-forge/piri/pkg/store"
	"github.com/fil-forge/piri/pkg/store/acceptancestore"
	"github.com/fil-forge/piri/pkg/store/acceptancestore/acceptance"
	"github.com/fil-forge/piri/pkg/store/allocationstore"
	"github.com/fil-forge/piri/pkg/store/allocationstore/allocation"
	"github.com/fil-forge/piri/pkg/store/blobstore"
)

// These tests pin the four holes of the accepted-blob removal race (see
// ProcessPendingRemovals): pre-commp cancellation, mid-aggregation safety,
// revived-claim cancellation, and whole-root retirement. They run against a
// real harmonydb (Postgres testcontainer) with the curated PDP schema, the
// same substrate the pipeline tasks use.

type removalWorld struct {
	svc     *PDPService
	db      *harmonydb.DB
	bs      *blobstore.StagingStore
	accepts *acceptancestore.Store
	allocs  *allocationstore.Store
}

func setupRemovalTest(t *testing.T) *removalWorld {
	t.Helper()
	db := piritestutil.NewHarmonyDB(t)
	w := &removalWorld{
		db:      db,
		bs:      blobstore.NewStagingStore(blobstore.NewDatastoreStore(dssync.MutexWrap(datastore.NewMapDatastore())), NewStagingIndex(db)),
		accepts: acceptancestore.NewDatastoreStore(dssync.MutexWrap(datastore.NewMapDatastore())),
		allocs:  allocationstore.NewDatastoreStore(dssync.MutexWrap(datastore.NewMapDatastore())),
	}
	w.svc = &PDPService{
		db:              db,
		name:            types.ServiceLabel,
		blobstore:       w.bs,
		acceptanceStore: w.accepts,
		allocationStore: w.allocs,
	}
	return w
}

func noopRemoveRoot(context.Context, uint64, uint64) (common.Hash, error) {
	return common.HexToHash("0xdead"), nil
}

// stampingRemoveRoot mimics the real RemoveRoot's side effect: stamping
// rm_message_hash on every sub-piece row of the retired root.
func (w *removalWorld) stampingRemoveRoot(t *testing.T, calls *int) func(context.Context, uint64, uint64) (common.Hash, error) {
	return func(ctx context.Context, dataSet, pieceID uint64) (common.Hash, error) {
		*calls++
		_, err := w.db.Exec(ctx, `
			UPDATE pdp_data_set_pieces SET rm_message_hash = $1
			WHERE data_set = $2 AND piece_id = $3
		`, "0xdead", int64(dataSet), int64(pieceID))
		require.NoError(t, err)
		return common.HexToHash("0xdead"), nil
	}
}

func mustMultihash(t *testing.T, data string) multihash.Multihash {
	h, err := multihash.Sum([]byte(data), multihash.SHA2_256, -1)
	require.NoError(t, err)
	return h
}

// testPiece derives a valid (v2, v1) commP CID pair from a seed, the same
// way CalculateCommP does (DataCommitment → v1 → v2 with raw size).
func testPiece(t *testing.T, seed string) (commpV2, commpV1 string) {
	t.Helper()
	digest := sha256.Sum256([]byte(seed))
	digest[31] &= 0b00111111 // valid fr32 commitment: top bits clear
	v1, err := commcid.DataCommitmentV1ToCID(digest[:])
	require.NoError(t, err)
	v2, err := commcid.PieceCidV2FromV1(v1, 1024)
	require.NoError(t, err)
	return v2.String(), v1.String()
}

// --- seeding helpers (raw SQL, seeded exactly as production writes) ---

func (w *removalWorld) seedPipeline(t *testing.T, blob multihash.Multihash, commp string, aggregateRoot string) {
	t.Helper()
	var commpArg, rootArg any
	if commp != "" {
		commpArg = commp
	}
	if aggregateRoot != "" {
		rootArg = aggregateRoot
	}
	_, err := w.db.Exec(t.Context(), `
		INSERT INTO pdp_blob_pipeline (digest, commp_task_id, commp, aggregate_root)
		VALUES ($1, 42, $2, $3)
	`, []byte(blob), commpArg, rootArg)
	require.NoError(t, err)
}

func (w *removalWorld) seedMapping(t *testing.T, blob multihash.Multihash, commpV2, commpV1 string) {
	t.Helper()
	_, err := w.db.Exec(t.Context(), `
		INSERT INTO pdp_piece_mh_to_commp (mhash, size, commp, commp_v1)
		VALUES ($1, 4, $2, $3)
	`, []byte(blob), commpV2, commpV1)
	require.NoError(t, err)
}

// seedParkedChain creates the pdp_services → parked_pieces →
// parked_piece_refs → pdp_piecerefs chain as ParkPiece leaves it, returning
// the pdp_piecerefs id (needed by data-set piece rows).
func (w *removalWorld) seedParkedChain(t *testing.T, commpV2 string) int64 {
	t.Helper()
	ctx := t.Context()
	_, err := w.db.Exec(ctx, `
		INSERT INTO pdp_services (id, pubkey, service_label)
		VALUES (1, $1, $2) ON CONFLICT DO NOTHING
	`, []byte{1}, types.ServiceLabel)
	require.NoError(t, err)

	var pieceID int64
	require.NoError(t, w.db.QueryRow(ctx, `
		INSERT INTO parked_pieces (piece_cid, piece_padded_size, piece_raw_size, long_term, complete)
		VALUES ($1, 1024, 1000, TRUE, TRUE) RETURNING id
	`, commpV2).Scan(&pieceID))

	var refID int64
	require.NoError(t, w.db.QueryRow(ctx, `
		INSERT INTO parked_piece_refs (piece_id, data_url, long_term, data_headers)
		VALUES ($1, 'pdpstore://x', TRUE, '{}'::jsonb) RETURNING ref_id
	`, pieceID).Scan(&refID))

	var pieceRefID int64
	require.NoError(t, w.db.QueryRow(ctx, `
		INSERT INTO pdp_piecerefs (service, piece_cid, piece_ref)
		VALUES ($1, $2, $3) RETURNING id
	`, types.ServiceLabel, commpV2, refID).Scan(&pieceRefID))
	return pieceRefID
}

// seedAddMessage satisfies the FKs on the data-set piece tables:
// add_message_hash → message_waits_eth and data_set → pdp_data_sets(id=1).
// Idempotent.
func (w *removalWorld) seedAddMessage(t *testing.T) {
	t.Helper()
	_, err := w.db.Exec(t.Context(), `
		INSERT INTO message_waits_eth (signed_tx_hash, tx_status)
		VALUES ('0xadd', 'confirmed') ON CONFLICT DO NOTHING
	`)
	require.NoError(t, err)
	_, err = w.db.Exec(t.Context(), `
		INSERT INTO pdp_data_sets (id, create_message_hash, service)
		VALUES (1, '0xadd', $1) ON CONFLICT DO NOTHING
	`, types.ServiceLabel)
	require.NoError(t, err)
}

// seedPieceRow stages a live sub-piece row under (data_set=1, piece_id),
// mirroring a confirmed addPieces.
func (w *removalWorld) seedPieceRow(t *testing.T, pieceID int64, rootV1, subV1 string, offset, pieceRef int64) {
	t.Helper()
	w.seedAddMessage(t)
	_, err := w.db.Exec(t.Context(), `
		INSERT INTO pdp_data_set_pieces
			(data_set, piece, add_message_hash, add_message_index, piece_id,
			 sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref)
		VALUES (1, $1, '0xadd', 0, $2, $3, $4, 1024, $5)
	`, rootV1, pieceID, subV1, offset, pieceRef)
	require.NoError(t, err)
}

// count returns the row count of a table. harmonyquery only accepts literal
// query strings, hence the switch.
func (w *removalWorld) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	var err error
	ctx := t.Context()
	switch table {
	case "pdp_pending_piece_removals":
		err = w.db.QueryRow(ctx, `SELECT count(*) FROM pdp_pending_piece_removals`).Scan(&n)
	case "pdp_blob_pipeline":
		err = w.db.QueryRow(ctx, `SELECT count(*) FROM pdp_blob_pipeline`).Scan(&n)
	case "pdp_piecerefs":
		err = w.db.QueryRow(ctx, `SELECT count(*) FROM pdp_piecerefs`).Scan(&n)
	case "parked_pieces":
		err = w.db.QueryRow(ctx, `SELECT count(*) FROM parked_pieces`).Scan(&n)
	case "pdp_data_set_pieces":
		err = w.db.QueryRow(ctx, `SELECT count(*) FROM pdp_data_set_pieces`).Scan(&n)
	case "pdp_piece_mh_to_commp":
		err = w.db.QueryRow(ctx, `SELECT count(*) FROM pdp_piece_mh_to_commp`).Scan(&n)
	default:
		t.Fatalf("count: unknown table %s", table)
	}
	require.NoError(t, err)
	return n
}

// --- the regressions ---

// TestRemovePiece_NeverDeletesInline is the core contract of the redesign:
// RemovePiece only queues; the bytes survive until the sweep proves the
// pipeline is done with the blob. Idempotent.
func TestRemovePiece_NeverDeletesInline(t *testing.T) {
	w := setupRemovalTest(t)
	blob := mustMultihash(t, "blob-1")
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))

	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))

	_, err := w.bs.Get(t.Context(), blob)
	require.NoError(t, err, "RemovePiece must never delete inline")
	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"))

	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))
	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"))
}

// TestSweep_NeverAggregatedFinalizes: no claims, no pipeline row, no mapping
// — the sweep deletes the bytes on its next pass (the parked-blob reject
// case, now asynchronous).
func TestSweep_NeverAggregatedFinalizes(t *testing.T) {
	w := setupRemovalTest(t)
	blob := mustMultihash(t, "blob-1")
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	_, err := w.bs.Get(t.Context(), blob)
	require.ErrorIs(t, err, store.ErrNotFound, "never-aggregated bytes deleted by the sweep")
	require.Zero(t, w.count(t, "pdp_pending_piece_removals"))

	// Idempotent after finalization.
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))
}

// TestSweep_PreCommpPipelineEntryCancelled is the accepted-then-removed
// pre-commp hole: the blob is in the pipeline but its commp hasn't been
// computed, and no commp task is live. The sweep cancels the row (a task
// that starts later no-ops on the missing row) and only then releases the
// bytes.
func TestSweep_PreCommpPipelineEntryCancelled(t *testing.T) {
	w := setupRemovalTest(t)
	blob := mustMultihash(t, "blob-precommp")
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
	w.seedPipeline(t, blob, "", "")
	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	require.Zero(t, w.count(t, "pdp_blob_pipeline"),
		"pre-aggregation pipeline row cancelled")
	_, err := w.bs.Get(t.Context(), blob)
	require.ErrorIs(t, err, store.ErrNotFound, "bytes released after cancellation")
}

// TestSweep_InFlightCommPWaits: the commp task is still working on the blob
// when its removal is swept. The task records the mapping and parks the piece
// whatever the sweep does, so the sweep leaves the row until the task is done
// and then cleans up what the task wrote.
func TestSweep_InFlightCommPWaits(t *testing.T) {
	w := setupRemovalTest(t)
	ctx := t.Context()
	blob := mustMultihash(t, "blob-inflight")
	commpV2, commpV1 := testPiece(t, "piece-inflight")
	require.NoError(t, w.bs.Put(ctx, blob, 4, bytes.NewReader([]byte("data"))))
	w.seedPipeline(t, blob, "", "")
	_, err := w.db.Exec(ctx, `
		INSERT INTO harmony_task (id, posted_time, added_by, name)
		VALUES (42, now(), 1, 'PDPCommP')
	`)
	require.NoError(t, err)
	require.NoError(t, w.svc.RemovePiece(ctx, blob))

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopRemoveRoot))
	require.Equal(t, 1, w.count(t, "pdp_blob_pipeline"), "a row with a live commp task is not cancelled")
	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"), "removal waits")
	_, err = w.bs.Get(ctx, blob)
	require.NoError(t, err, "bytes the task is reading are kept")

	// The task finishes as CommPTask.Do does: mapping, parked piece, commp.
	w.seedMapping(t, blob, commpV2, commpV1)
	w.seedParkedChain(t, commpV2)
	_, err = w.db.Exec(ctx, `UPDATE pdp_blob_pipeline SET commp = $1 WHERE digest = $2`, commpV2, []byte(blob))
	require.NoError(t, err)
	_, err = w.db.Exec(ctx, `DELETE FROM harmony_task WHERE id = 42`)
	require.NoError(t, err)

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopRemoveRoot))
	require.Zero(t, w.count(t, "pdp_blob_pipeline"))
	require.Zero(t, w.count(t, "pdp_pending_piece_removals"))
	require.Zero(t, w.count(t, "pdp_piece_mh_to_commp"), "the task's mapping is cleaned up")
	require.Zero(t, w.count(t, "pdp_piecerefs"), "the task's parked piece is cleaned up")
	require.Zero(t, w.count(t, "parked_pieces"))
	_, err = w.bs.Get(ctx, blob)
	require.ErrorIs(t, err, store.ErrNotFound)
}

// TestSweep_InFlightSettleWaits: a staged blob's settle task is still live
// when its removal is swept. The sweep leaves the row until the task is done,
// then removes the blob from wherever the settle left it.
func TestSweep_InFlightSettleWaits(t *testing.T) {
	w := setupRemovalTest(t)
	ctx := t.Context()
	blob := mustMultihash(t, "blob-settling")
	require.NoError(t, w.bs.Put(ctx, blob, 4, bytes.NewReader([]byte("data"))))
	_, err := w.db.Exec(ctx, `
		INSERT INTO pdp_blob_pipeline (digest, staged, settle_task_id) VALUES ($1, true, 43)
	`, []byte(blob))
	require.NoError(t, err)
	_, err = w.db.Exec(ctx, `
		INSERT INTO harmony_task (id, posted_time, added_by, name)
		VALUES (43, now(), 1, 'PDPSettle')
	`)
	require.NoError(t, err)
	require.NoError(t, w.svc.RemovePiece(ctx, blob))

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopRemoveRoot))
	require.Equal(t, 1, w.count(t, "pdp_blob_pipeline"), "a row with a live settle task is not cancelled")
	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"), "removal waits")

	// The settle task finishes: the blob is settled and the task is gone.
	_, err = w.db.Exec(ctx, `UPDATE pdp_blob_pipeline SET staged = false WHERE digest = $1`, []byte(blob))
	require.NoError(t, err)
	_, err = w.db.Exec(ctx, `DELETE FROM harmony_task WHERE id = 43`)
	require.NoError(t, err)

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopRemoveRoot))
	require.Zero(t, w.count(t, "pdp_blob_pipeline"))
	require.Zero(t, w.count(t, "pdp_pending_piece_removals"))
	_, err = w.bs.Get(ctx, blob)
	require.ErrorIs(t, err, store.ErrNotFound)
}

// TestSweep_GivenUpCommPCancelled: a commp task that exhausted its retries is
// gone from harmony_task, and its row is cancelled like any pre-commp row.
func TestSweep_GivenUpCommPCancelled(t *testing.T) {
	w := setupRemovalTest(t)
	blob := mustMultihash(t, "blob-givenup")
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
	w.seedPipeline(t, blob, "", "") // commp_task_id 42, no harmony_task row
	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))
	require.Zero(t, w.count(t, "pdp_blob_pipeline"))
	require.Zero(t, w.count(t, "pdp_pending_piece_removals"))
	_, err := w.bs.Get(t.Context(), blob)
	require.ErrorIs(t, err, store.ErrNotFound)
}

// TestSweep_BufferedPieceCancelled: a commP'd piece waiting in the
// aggregation buffer (aggregate_root NULL) is cancellable — the fold locks
// its candidate rows, so a row the sweep deletes can never be folded. The
// orphaned parked chain is cleaned up by finalization.
func TestSweep_BufferedPieceCancelled(t *testing.T) {
	w := setupRemovalTest(t)
	blob := mustMultihash(t, "blob-buffered")
	commpV2, commpV1 := testPiece(t, "piece-buffered")
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
	w.seedPipeline(t, blob, commpV2, "")
	w.seedMapping(t, blob, commpV2, commpV1)
	w.seedParkedChain(t, commpV2)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	require.Zero(t, w.count(t, "pdp_blob_pipeline"), "buffered row cancelled")
	require.Zero(t, w.count(t, "pdp_pending_piece_removals"))
	require.Zero(t, w.count(t, "pdp_piecerefs"), "parked chain released")
	require.Zero(t, w.count(t, "parked_pieces"))
	_, err := w.bs.Get(t.Context(), blob)
	require.ErrorIs(t, err, store.ErrNotFound, "buffered bytes released")
}

// TestSweep_FoldedAggregateWaits is the worst-ordering hole: the blob's
// piece has been folded into an aggregate (aggregate_root set) that hasn't
// been staged yet. The sweep must NOT delete the bytes — the aggregate
// would prove deleted data on-chain — and must wait for the piece to
// surface as a sub-piece and ride the root-retirement path.
func TestSweep_FoldedAggregateWaits(t *testing.T) {
	w := setupRemovalTest(t)
	blob := mustMultihash(t, "blob-folded")
	commpV2, commpV1 := testPiece(t, "piece-folded")
	rootV2, _ := testPiece(t, "root-folded")
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
	w.seedPipeline(t, blob, commpV2, rootV2)
	w.seedMapping(t, blob, commpV2, commpV1)
	w.seedParkedChain(t, commpV2)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	_, err := w.bs.Get(t.Context(), blob)
	require.NoError(t, err, "bytes folded into an unstaged aggregate must never be deleted")
	require.Equal(t, 1, w.count(t, "pdp_blob_pipeline"),
		"folded row is not cancellable")
	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"),
		"removal waits")
}

// TestSweep_StagedUnconfirmedWaits: the piece's addPieces tx is staged but
// unconfirmed (pdp_data_set_piece_adds). The sweep waits for the chain
// watcher to settle it before classifying.
func TestSweep_StagedUnconfirmedWaits(t *testing.T) {
	w := setupRemovalTest(t)
	blob := mustMultihash(t, "blob-staged")
	commpV2, commpV1 := testPiece(t, "piece-staged")
	rootV2, rootV1 := testPiece(t, "root-staged")
	_ = rootV2
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
	w.seedMapping(t, blob, commpV2, commpV1)
	pieceRef := w.seedParkedChain(t, commpV2)
	w.seedAddMessage(t)
	_, err := w.db.Exec(t.Context(), `
		INSERT INTO pdp_data_set_piece_adds
			(data_set, piece, add_message_hash, add_message_index,
			 sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref, pieces_added)
		VALUES (1, $1, '0xadd', 0, $2, 0, 1024, $3, FALSE)
	`, rootV1, commpV1, pieceRef)
	require.NoError(t, err)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	_, err = w.bs.Get(t.Context(), blob)
	require.NoError(t, err, "bytes retained while the add is unconfirmed")
	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"))
}

// TestSweep_RevivedClaimCancelsRemoval: a racing accept (or a re-upload of
// the same content) between RemovePiece and the sweep pass makes the
// removal obsolete — the sweep cancels it and keeps the bytes.
func TestSweep_RevivedClaimCancelsRemoval(t *testing.T) {
	w := setupRemovalTest(t)

	t.Run("acceptance revives", func(t *testing.T) {
		blob := mustMultihash(t, "blob-revived-accept")
		require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
		require.NoError(t, w.svc.RemovePiece(t.Context(), blob))
		require.NoError(t, w.accepts.Put(t.Context(), acceptance.Acceptance{
			Space:     testutil.RandomDID(t),
			Blob:      acceptance.Blob{Digest: blob, Size: 4},
			Cause:     testutil.RandomCID(t),
			PDPAccept: promise.AwaitOK{Task: testutil.RandomCID(t)},
			Site:      testutil.RandomCID(t),
		}))

		require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

		_, err := w.bs.Get(t.Context(), blob)
		require.NoError(t, err, "revived blob's bytes retained")
		require.Zero(t, w.count(t, "pdp_pending_piece_removals"),
			"obsolete removal cancelled")
	})

	t.Run("allocation revives", func(t *testing.T) {
		blob := mustMultihash(t, "blob-revived-alloc")
		require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
		require.NoError(t, w.svc.RemovePiece(t.Context(), blob))
		require.NoError(t, w.allocs.Put(t.Context(), allocation.Allocation{
			Allocation: testutil.RandomCID(t),
			Space:      testutil.RandomDID(t),
			Blob:       blobcmd.Blob{Digest: blob, Size: 4},
			Cause:      testutil.RandomCID(t),
		}))

		require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

		_, err := w.bs.Get(t.Context(), blob)
		require.NoError(t, err, "re-allocated blob's bytes retained")
		require.Zero(t, w.count(t, "pdp_pending_piece_removals"),
			"obsolete removal cancelled")
	})
}

// TestSweep_LiveSubPieceRetained: with the mh→commp row seeded exactly as
// CalculateCommP writes it (raw multihash bytes) and the piece live under a
// root with another live sub-piece, the sweep must retain the bytes and not
// retire the root.
func TestSweep_LiveSubPieceRetained(t *testing.T) {
	w := setupRemovalTest(t)
	blobA, blobB := mustMultihash(t, "blob-a"), mustMultihash(t, "blob-b")
	commpA2, commpA1 := testPiece(t, "piece-a")
	commpB2, commpB1 := testPiece(t, "piece-b")
	_, rootV1 := testPiece(t, "root-ab")
	require.NoError(t, w.bs.Put(t.Context(), blobA, 5, bytes.NewReader([]byte("dataA"))))
	require.NoError(t, w.bs.Put(t.Context(), blobB, 5, bytes.NewReader([]byte("dataB"))))
	w.seedMapping(t, blobA, commpA2, commpA1)
	w.seedMapping(t, blobB, commpB2, commpB1)
	refA := w.seedParkedChain(t, commpA2)
	refB := w.seedParkedChain(t, commpB2)
	w.seedPieceRow(t, 7, rootV1, commpA1, 0, refA)
	w.seedPieceRow(t, 7, rootV1, commpB1, 1024, refB)

	// Only blobA is pending removal: the root has a live sub-piece.
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobA))

	calls := 0
	removeRoot := w.stampingRemoveRoot(t, &calls)
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), removeRoot))

	require.Zero(t, calls, "root has a live sub-piece — not retired")
	_, err := w.bs.Get(t.Context(), blobA)
	require.NoError(t, err, "bytes retained while the root is being proven")
	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"))

	// Releasing the last sub-piece triggers exactly one on-chain retirement.
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobB))
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), removeRoot))
	require.Equal(t, 1, calls)

	// Deletion tx in flight (rm_message_hash stamped) — nothing to finalize,
	// and the root must not be re-scheduled.
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), removeRoot))
	require.Equal(t, 1, calls)
	_, err = w.bs.Get(t.Context(), blobA)
	require.NoError(t, err, "bytes retained until the deletion is confirmed")
}

// sweepMetrics points w's removal metrics at a manual reader, and returns a
// collect that reads one of them, reporting whether it was ever recorded.
func (w *removalWorld) sweepMetrics(t *testing.T) (collect func(name string) (value int64, recorded bool)) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	removals, err := newRemovalMetrics(provider.Meter("test"))
	require.NoError(t, err)
	w.svc.removals = removals
	return func(name string) (int64, bool) {
		t.Helper()
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(t.Context(), &rm))
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != name {
					continue
				}
				var points []metricdata.DataPoint[int64]
				switch data := m.Data.(type) {
				case metricdata.Gauge[int64]:
					points = data.DataPoints
				case metricdata.Sum[int64]:
					points = data.DataPoints
				default:
					t.Fatalf("%s: unexpected data %T", name, m.Data)
				}
				require.Len(t, points, 1, name)
				return points[0].Value, true
			}
		}
		return 0, false
	}
}

const (
	retainedBytesMetric      = "piri_pdp_pending_removal_retained_bytes"
	deletionsScheduledMetric = "piri_pdp_root_deletions_scheduled"
)

// seedSharedRoot aggregates two blobs under one root, piece 7, and returns
// them.
func (w *removalWorld) seedSharedRoot(t *testing.T) (blobA, blobB multihash.Multihash) {
	t.Helper()
	blobA, blobB = mustMultihash(t, "blob-a"), mustMultihash(t, "blob-b")
	commpA2, commpA1 := testPiece(t, "piece-a")
	commpB2, commpB1 := testPiece(t, "piece-b")
	_, rootV1 := testPiece(t, "root-ab")
	require.NoError(t, w.bs.Put(t.Context(), blobA, 5, bytes.NewReader([]byte("dataA"))))
	require.NoError(t, w.bs.Put(t.Context(), blobB, 5, bytes.NewReader([]byte("dataB"))))
	w.seedMapping(t, blobA, commpA2, commpA1)
	w.seedMapping(t, blobB, commpB2, commpB1)
	w.seedPieceRow(t, 7, rootV1, commpA1, 0, w.seedParkedChain(t, commpA2))
	w.seedPieceRow(t, 7, rootV1, commpB1, 1024, w.seedParkedChain(t, commpB2))
	return blobA, blobB
}

// seedSecondRootOfA aggregates seedSharedRoot's blob A again, under root
// piece 8, beside a live sub-piece of another blob that is never released.
func (w *removalWorld) seedSecondRootOfA(t *testing.T) {
	t.Helper()
	_, commpA1 := testPiece(t, "piece-a")
	commpC2, commpC1 := testPiece(t, "piece-c")
	_, rootV1 := testPiece(t, "root-ac")
	ref := w.seedParkedChain(t, commpC2)
	w.seedPieceRow(t, 8, rootV1, commpA1, 0, ref)
	w.seedPieceRow(t, 8, rootV1, commpC1, 1024, ref)
}

func TestSweep_ReportsTheReleasedBytesARootWithALiveSubPieceKeeps(t *testing.T) {
	w := setupRemovalTest(t)
	collect := w.sweepMetrics(t)
	blobA, _ := w.seedSharedRoot(t)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobA))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	retained, recorded := collect(retainedBytesMetric)
	require.True(t, recorded)
	require.Equal(t, int64(1024), retained, "the padded size seedPieceRow writes")
}

func TestSweep_CountsTheBytesOfASubPieceTwoKeptRootsHoldOnce(t *testing.T) {
	w := setupRemovalTest(t)
	collect := w.sweepMetrics(t)
	blobA, _ := w.seedSharedRoot(t)
	w.seedSecondRootOfA(t)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobA))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	retained, recorded := collect(retainedBytesMetric)
	require.True(t, recorded)
	require.Equal(t, int64(1024), retained, "blob A's 1024 bytes, once")
}

func TestSweep_CountsTheBytesAKeptRootHoldsWhileAnotherRootsDeletionIsInFlight(t *testing.T) {
	w := setupRemovalTest(t)
	collect := w.sweepMetrics(t)
	blobA, _ := w.seedSharedRoot(t)
	_, commpA1 := testPiece(t, "piece-a")
	commpD2, _ := testPiece(t, "piece-d")
	_, rootV1 := testPiece(t, "root-a")
	w.seedPieceRow(t, 9, rootV1, commpA1, 0, w.seedParkedChain(t, commpD2))
	_, err := w.db.Exec(t.Context(), `UPDATE pdp_data_set_pieces SET rm_message_hash = '0xdead' WHERE piece_id = 9`)
	require.NoError(t, err)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobA))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	retained, recorded := collect(retainedBytesMetric)
	require.True(t, recorded)
	require.Equal(t, int64(1024), retained, "blob A's bytes in root 7, which blob B keeps")
}

func TestSweep_ReportsNoRetainedBytesOnceEverySubPieceOfTheRootIsReleased(t *testing.T) {
	w := setupRemovalTest(t)
	collect := w.sweepMetrics(t)
	blobA, blobB := w.seedSharedRoot(t)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobA))
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobB))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	retained, recorded := collect(retainedBytesMetric)
	require.True(t, recorded)
	require.Zero(t, retained)
}

func TestSweep_ReportsNoRetainedBytesWithNothingPending(t *testing.T) {
	w := setupRemovalTest(t)
	collect := w.sweepMetrics(t)
	w.seedSharedRoot(t)

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	retained, recorded := collect(retainedBytesMetric)
	require.True(t, recorded)
	require.Zero(t, retained)
}

func TestSweep_CountsARootDeletionScheduledOnceEverySubPieceIsReleased(t *testing.T) {
	w := setupRemovalTest(t)
	collect := w.sweepMetrics(t)
	blobA, blobB := w.seedSharedRoot(t)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobA))
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobB))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	scheduled, recorded := collect(deletionsScheduledMetric)
	require.True(t, recorded)
	require.Equal(t, int64(1), scheduled)
}

func TestSweep_CountsNoRootDeletionWhenSchedulingItFails(t *testing.T) {
	w := setupRemovalTest(t)
	collect := w.sweepMetrics(t)
	blobA, blobB := w.seedSharedRoot(t)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobA))
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobB))
	errSend := errors.New("any send failure")
	failRemoveRoot := func(context.Context, uint64, uint64) (common.Hash, error) { return common.Hash{}, errSend }

	require.ErrorIs(t, w.svc.processPendingRemovals(t.Context(), failRemoveRoot), errSend)

	_, recorded := collect(deletionsScheduledMetric)
	require.False(t, recorded, "no deletion was scheduled")
}

// TestSweep_FinalizesAfterRemovalConfirmed: once NextProvingPeriod confirms
// the deletion (removed=TRUE), the sweep finalizes — bytes, parked chain,
// mapping, piece rows, and the pending row all released.
func TestSweep_FinalizesAfterRemovalConfirmed(t *testing.T) {
	w := setupRemovalTest(t)
	blob := mustMultihash(t, "blob-confirmed")
	commpV2, commpV1 := testPiece(t, "piece-confirmed")
	_, rootV1 := testPiece(t, "root-confirmed")
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
	w.seedMapping(t, blob, commpV2, commpV1)
	ref := w.seedParkedChain(t, commpV2)
	w.seedPieceRow(t, 7, rootV1, commpV1, 0, ref)
	_, err := w.db.Exec(t.Context(), `
		UPDATE pdp_data_set_pieces SET rm_message_hash = '0xdead', removed = TRUE
	`)
	require.NoError(t, err)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	_, err = w.bs.Get(t.Context(), blob)
	require.ErrorIs(t, err, store.ErrNotFound, "bytes released once the chain confirmed the removal")
	require.Zero(t, w.count(t, "pdp_data_set_pieces"))
	require.Zero(t, w.count(t, "pdp_piecerefs"))
	require.Zero(t, w.count(t, "parked_pieces"))
	require.Zero(t, w.count(t, "pdp_piece_mh_to_commp"))
	require.Zero(t, w.count(t, "pdp_pending_piece_removals"))
}

// TestSweep_FailedRemovalRescheduled: a failed deletion tx gets its
// rm_message_hash cleared by NextProvingPeriod; the next sweep pass
// re-schedules the retirement.
func TestSweep_FailedRemovalRescheduled(t *testing.T) {
	w := setupRemovalTest(t)
	blob := mustMultihash(t, "blob-retry")
	commpV2, commpV1 := testPiece(t, "piece-retry")
	_, rootV1 := testPiece(t, "root-retry")
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
	w.seedMapping(t, blob, commpV2, commpV1)
	ref := w.seedParkedChain(t, commpV2)
	w.seedPieceRow(t, 7, rootV1, commpV1, 0, ref)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))

	calls := 0
	removeRoot := w.stampingRemoveRoot(t, &calls)
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), removeRoot))
	require.Equal(t, 1, calls)

	// The tx failed: NextProvingPeriod clears the stamp.
	_, err := w.db.Exec(t.Context(), `UPDATE pdp_data_set_pieces SET rm_message_hash = NULL`)
	require.NoError(t, err)

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), removeRoot))
	require.Equal(t, 2, calls, "cleared stamp reschedules the retirement")
}

// TestSweep_OrphanedPieceRefsFinalize: piece refs without a pipeline row are
// dead bookkeeping from a cancelled row, not in-flight aggregation — they
// must not block finalization forever.
func TestSweep_OrphanedPieceRefsFinalize(t *testing.T) {
	w := setupRemovalTest(t)
	blob := mustMultihash(t, "blob-orphanrefs")
	commpV2, commpV1 := testPiece(t, "piece-orphanrefs")
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
	w.seedMapping(t, blob, commpV2, commpV1)
	w.seedParkedChain(t, commpV2)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopRemoveRoot))

	_, err := w.bs.Get(t.Context(), blob)
	require.ErrorIs(t, err, store.ErrNotFound, "orphaned refs don't block finalization")
	require.Zero(t, w.count(t, "pdp_piecerefs"), "orphaned piece refs cleaned up")
}

// TestSweep_HeldRowCancelledUnhashed: a blob released while its pipeline row
// is still waiting out the commP delay (no task, no commP) is cancelled, its
// bytes released, and the cancellation counted as one the delay saved the
// commP for, with the row's age.
func TestSweep_HeldRowCancelledUnhashed(t *testing.T) {
	w := setupRemovalTest(t)
	ctx := t.Context()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	cancels, err := newPipelineCancelMetrics(provider.Meter("test"))
	require.NoError(t, err)
	w.svc.cancels = cancels

	blob := mustMultihash(t, "blob-held")
	require.NoError(t, w.bs.Put(ctx, blob, 4, bytes.NewReader([]byte("data"))))
	_, err = w.db.Exec(ctx, `
		INSERT INTO pdp_blob_pipeline (digest, created_at) VALUES ($1, now() - interval '10 minutes')
	`, []byte(blob))
	require.NoError(t, err)
	require.NoError(t, w.svc.RemovePiece(ctx, blob))

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopRemoveRoot))

	require.Zero(t, w.count(t, "pdp_blob_pipeline"), "the held row is cancelled")
	_, err = w.bs.Get(ctx, blob)
	require.ErrorIs(t, err, store.ErrNotFound, "bytes released without a commP")
	require.Zero(t, w.count(t, "pdp_pending_piece_removals"))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	var sawCount, sawAge bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "piri_pdp_pipeline_cancelled":
				sum := m.Data.(metricdata.Sum[int64])
				require.Len(t, sum.DataPoints, 1)
				stage, _ := sum.DataPoints[0].Attributes.Value("stage")
				require.Equal(t, stageBeforeCommP, stage.AsString())
				require.EqualValues(t, 1, sum.DataPoints[0].Value)
				sawCount = true
			case "piri_pdp_pipeline_cancelled_age_seconds":
				h := m.Data.(metricdata.Histogram[float64])
				require.Len(t, h.DataPoints, 1)
				require.EqualValues(t, 1, h.DataPoints[0].Count)
				require.InDelta(t, (10 * time.Minute).Seconds(), h.DataPoints[0].Sum, 30)
				sawAge = true
			}
		}
	}
	require.True(t, sawCount, "cancellation counted")
	require.True(t, sawAge, "cancellation age recorded")
}

// TestSweep_CancelledRowWithMappingCountsAsHashed: the commp task records the
// blob's mapping before it parks the piece and stamps the row, so a row
// cancelled with its commp unset but a mapping present (the task gave up
// between the two) still ran the hash, and is counted as after_commp.
func TestSweep_CancelledRowWithMappingCountsAsHashed(t *testing.T) {
	w := setupRemovalTest(t)
	ctx := t.Context()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	cancels, err := newPipelineCancelMetrics(provider.Meter("test"))
	require.NoError(t, err)
	w.svc.cancels = cancels

	blob := mustMultihash(t, "blob-mapped-unstamped")
	commpV2, commpV1 := testPiece(t, "piece-mapped-unstamped")
	require.NoError(t, w.bs.Put(ctx, blob, 4, bytes.NewReader([]byte("data"))))
	w.seedPipeline(t, blob, "", "") // commp_task_id 42 with no harmony_task row: the task gave up
	w.seedMapping(t, blob, commpV2, commpV1)
	require.NoError(t, w.svc.RemovePiece(ctx, blob))

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopRemoveRoot))
	require.Zero(t, w.count(t, "pdp_blob_pipeline"))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	var saw bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "piri_pdp_pipeline_cancelled" {
				continue
			}
			sum := m.Data.(metricdata.Sum[int64])
			require.Len(t, sum.DataPoints, 1)
			stage, _ := sum.DataPoints[0].Attributes.Value("stage")
			require.Equal(t, stageAfterCommP, stage.AsString(), "a mapping means the hash ran")
			saw = true
		}
	}
	require.True(t, saw)
}
