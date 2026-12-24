package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/ipfs/go-cid"
	"github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	blobcmd "github.com/fil-forge/libforge/commands/blob"
	"github.com/fil-forge/libforge/testutil"
	"github.com/fil-forge/ucantone/ucan/promise"

	appconfig "github.com/fil-forge/piri/pkg/config/app"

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

// testHead is the chain head the sweep tests see. seedDataSet schedules a
// proving period whose challenge window is still ahead of it.
const testHead = 990

func testChainHead(context.Context) (int64, error) { return testHead, nil }

// noopChain is a chain on which every send succeeds.
var noopChain = removalChain{
	send: func(context.Context, uint64, []uint64) (common.Hash, error) {
		return common.HexToHash("0xdead"), nil
	},
	head: testChainHead,
}

// sentDeletions is one schedulePieceDeletions transaction the sweep sent.
type sentDeletions struct {
	DataSet  uint64
	PieceIDs []uint64
}

// recordingSend stands in for the chain and records each send. Every send
// gets its own transaction hash, as real sends do: the sweep stamps it on
// the piece rows and inserts it into message_waits_eth.
func recordingSend(sent *[]sentDeletions) removalChain {
	return removalChain{
		send: func(_ context.Context, dataSet uint64, pieceIDs []uint64) (common.Hash, error) {
			*sent = append(*sent, sentDeletions{DataSet: dataSet, PieceIDs: slices.Clone(pieceIDs)})
			return common.BigToHash(big.NewInt(int64(len(*sent)))), nil
		},
		head: testChainHead,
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
	w.seedDataSet(t, 1)
}

// seedDataSet creates data set dataSet and the add message its piece rows
// reference, with a proving period whose challenge window [1000, 1005) is
// still ahead of testHead. Idempotent.
func (w *removalWorld) seedDataSet(t *testing.T, dataSet int64) {
	t.Helper()
	_, err := w.db.Exec(t.Context(), `
		INSERT INTO message_waits_eth (signed_tx_hash, tx_status)
		VALUES ('0xadd', 'confirmed') ON CONFLICT DO NOTHING
	`)
	require.NoError(t, err)
	_, err = w.db.Exec(t.Context(), `
		INSERT INTO pdp_data_sets (id, create_message_hash, service, prove_at_epoch, challenge_window)
		VALUES ($1, '0xadd', $2, 1000, 5) ON CONFLICT DO NOTHING
	`, dataSet, types.ServiceLabel)
	require.NoError(t, err)
}

// seedPieceRow stages a live sub-piece row under (data_set=1, piece_id),
// mirroring a confirmed addPieces.
func (w *removalWorld) seedPieceRow(t *testing.T, pieceID int64, rootV1, subV1 string, offset, pieceRef int64) {
	t.Helper()
	w.seedPieceRowIn(t, 1, pieceID, rootV1, subV1, offset, pieceRef)
}

// seedPieceRowIn is seedPieceRow for any data set.
func (w *removalWorld) seedPieceRowIn(t *testing.T, dataSet, pieceID int64, rootV1, subV1 string, offset, pieceRef int64) {
	t.Helper()
	w.seedDataSet(t, dataSet)
	_, err := w.db.Exec(t.Context(), `
		INSERT INTO pdp_data_set_pieces
			(data_set, piece, add_message_hash, add_message_index, piece_id,
			 sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref)
		VALUES ($1, $2, '0xadd', 0, $3, $4, $5, 1024, $6)
	`, dataSet, rootV1, pieceID, subV1, offset, pieceRef)
	require.NoError(t, err)
}

// seedReleasedRoot stores a blob proven on chain as the only sub-piece of
// root pieceID in dataSet, then releases it, so the sweep finds the root
// retirable.
func (w *removalWorld) seedReleasedRoot(t *testing.T, dataSet, pieceID int64) multihash.Multihash {
	t.Helper()
	seed := fmt.Sprintf("%d-%d", dataSet, pieceID)
	blob := mustMultihash(t, "blob-"+seed)
	commpV2, commpV1 := testPiece(t, "piece-"+seed)
	_, rootV1 := testPiece(t, "root-"+seed)
	require.NoError(t, w.bs.Put(t.Context(), blob, 4, bytes.NewReader([]byte("data"))))
	w.seedMapping(t, blob, commpV2, commpV1)
	ref := w.seedParkedChain(t, commpV2)
	w.seedPieceRowIn(t, dataSet, pieceID, rootV1, commpV1, 0, ref)
	require.NoError(t, w.svc.RemovePiece(t.Context(), blob))
	return blob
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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

	_, err := w.bs.Get(t.Context(), blob)
	require.ErrorIs(t, err, store.ErrNotFound, "never-aggregated bytes deleted by the sweep")
	require.Zero(t, w.count(t, "pdp_pending_piece_removals"))

	// Idempotent after finalization.
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))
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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopChain))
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

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopChain))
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

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopChain))
	require.Equal(t, 1, w.count(t, "pdp_blob_pipeline"), "a row with a live settle task is not cancelled")
	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"), "removal waits")

	// The settle task finishes: the blob is settled and the task is gone.
	_, err = w.db.Exec(ctx, `UPDATE pdp_blob_pipeline SET staged = false WHERE digest = $1`, []byte(blob))
	require.NoError(t, err)
	_, err = w.db.Exec(ctx, `DELETE FROM harmony_task WHERE id = 43`)
	require.NoError(t, err)

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopChain))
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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))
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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

		require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

		require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

	var sent []sentDeletions
	removeRoot := recordingSend(&sent)
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), removeRoot))

	require.Empty(t, sent, "root has a live sub-piece — not retired")
	_, err := w.bs.Get(t.Context(), blobA)
	require.NoError(t, err, "bytes retained while the root is being proven")
	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"))

	// Releasing the last sub-piece triggers exactly one on-chain retirement.
	require.NoError(t, w.svc.RemovePiece(t.Context(), blobB))
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), removeRoot))
	require.Len(t, sent, 1)

	// Deletion tx in flight (rm_message_hash stamped) — nothing to finalize,
	// and the root must not be re-scheduled.
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), removeRoot))
	require.Len(t, sent, 1)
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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

	retained, recorded := collect(retainedBytesMetric)
	require.True(t, recorded)
	require.Zero(t, retained)
}

func TestSweep_ReportsNoRetainedBytesWithNothingPending(t *testing.T) {
	w := setupRemovalTest(t)
	collect := w.sweepMetrics(t)
	w.seedSharedRoot(t)

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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
	failingChain := removalChain{
		send: func(context.Context, uint64, []uint64) (common.Hash, error) { return common.Hash{}, errSend },
		head: testChainHead,
	}

	require.ErrorIs(t, w.svc.processPendingRemovals(t.Context(), failingChain), errSend)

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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

	var sent []sentDeletions
	removeRoot := recordingSend(&sent)
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), removeRoot))
	require.Len(t, sent, 1)

	// The tx failed: Curio clears the stamp.
	_, err := w.db.Exec(t.Context(), `UPDATE pdp_data_set_pieces SET rm_message_hash = NULL`)
	require.NoError(t, err)

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), removeRoot))
	require.Len(t, sent, 2, "cleared stamp reschedules the retirement")
}

// TestSweep_BatchesRetirementsPerDataSet: the sweep schedules every
// retirable root of a data set in one schedulePieceDeletions transaction,
// one transaction per data set, piece IDs in ascending order.
func TestSweep_BatchesRetirementsPerDataSet(t *testing.T) {
	w := setupRemovalTest(t)
	for _, pieceID := range []int64{3, 1, 2} {
		w.seedReleasedRoot(t, 1, pieceID)
	}
	for _, pieceID := range []int64{5, 4} {
		w.seedReleasedRoot(t, 2, pieceID)
	}

	var sent []sentDeletions
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), recordingSend(&sent)))

	require.Equal(t, []sentDeletions{
		{DataSet: 1, PieceIDs: []uint64{1, 2, 3}},
		{DataSet: 2, PieceIDs: []uint64{4, 5}},
	}, sent)
}

// TestSweep_BatchStampsEveryPiece: each piece row of a batch carries the
// hash of the transaction that scheduled it, and the transaction is tracked
// in message_waits_eth, so Curio can confirm or clear the whole batch.
func TestSweep_BatchStampsEveryPiece(t *testing.T) {
	w := setupRemovalTest(t)
	w.seedReleasedRoot(t, 1, 1)
	w.seedReleasedRoot(t, 1, 2)
	w.seedReleasedRoot(t, 2, 1)

	var sent []sentDeletions
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), recordingSend(&sent)))

	type stamp struct {
		DataSet int64  `db:"data_set"`
		PieceID int64  `db:"piece_id"`
		RmHash  string `db:"rm_message_hash"`
		Status  string `db:"tx_status"`
	}
	var stamps []stamp
	require.NoError(t, w.db.Select(t.Context(), &stamps, `
		SELECT p.data_set, p.piece_id, p.rm_message_hash, m.tx_status
		FROM pdp_data_set_pieces p
		JOIN message_waits_eth m ON m.signed_tx_hash = p.rm_message_hash
		ORDER BY p.data_set, p.piece_id
	`))
	firstTx := strings.ToLower(common.BigToHash(big.NewInt(1)).Hex())
	secondTx := strings.ToLower(common.BigToHash(big.NewInt(2)).Hex())
	require.Equal(t, []stamp{
		{DataSet: 1, PieceID: 1, RmHash: firstTx, Status: "pending"},
		{DataSet: 1, PieceID: 2, RmHash: firstTx, Status: "pending"},
		{DataSet: 2, PieceID: 1, RmHash: secondTx, Status: "pending"},
	}, stamps)
}

// TestSweep_SplitsIntoTransactions: a data set with more retirable roots
// than RemovalConfig.MaxBatchSize gets several transactions in one sweep.
func TestSweep_SplitsIntoTransactions(t *testing.T) {
	w := setupRemovalTest(t)
	w.svc.cfg.Removal.MaxBatchSize = 2
	for _, pieceID := range []int64{1, 2, 3} {
		w.seedReleasedRoot(t, 1, pieceID)
	}

	var sent []sentDeletions
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), recordingSend(&sent)))

	require.Equal(t, []sentDeletions{
		{DataSet: 1, PieceIDs: []uint64{1, 2}},
		{DataSet: 1, PieceIDs: []uint64{3}},
	}, sent)
}

// TestSweep_SchedulesWhileDeletionsInFlight: deletions already queued on
// chain do not hold back new ones; Curio drains them all together after the
// challenge window closes.
func TestSweep_SchedulesWhileDeletionsInFlight(t *testing.T) {
	w := setupRemovalTest(t)
	// Piece 9 of data set 1 was scheduled for deletion, for example through
	// the RemoveRoot HTTP API, and Curio has not drained it yet.
	_, rootV1 := testPiece(t, "root-in-flight")
	commpV2, subV1 := testPiece(t, "piece-in-flight")
	w.seedPieceRowIn(t, 1, 9, rootV1, subV1, 0, w.seedParkedChain(t, commpV2))
	_, err := w.db.Exec(t.Context(), `
		INSERT INTO message_waits_eth (signed_tx_hash, tx_status) VALUES ('0xinflight', 'confirmed')
	`)
	require.NoError(t, err)
	_, err = w.db.Exec(t.Context(), `
		UPDATE pdp_data_set_pieces SET rm_message_hash = '0xinflight' WHERE piece_id = 9
	`)
	require.NoError(t, err)
	w.seedReleasedRoot(t, 1, 1)

	var sent []sentDeletions
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), recordingSend(&sent)))

	require.Equal(t, []sentDeletions{{DataSet: 1, PieceIDs: []uint64{1}}}, sent)
}

// TestSweep_ResumesOnceNextPeriodScheduled: a data set held after its
// challenge window closed gets its batch once Curio has scheduled the next
// proving period.
func TestSweep_ResumesOnceNextPeriodScheduled(t *testing.T) {
	w := setupRemovalTest(t)
	w.seedReleasedRoot(t, 1, 1)
	_, err := w.db.Exec(t.Context(), `UPDATE pdp_data_sets SET prove_at_epoch = 980`)
	require.NoError(t, err)

	var sent []sentDeletions
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), recordingSend(&sent)))
	require.Empty(t, sent, "held while the next period is not scheduled")
	_, err = w.db.Exec(t.Context(), `UPDATE pdp_data_sets SET prove_at_epoch = 1000`)
	require.NoError(t, err)
	require.NoError(t, w.svc.processPendingRemovals(t.Context(), recordingSend(&sent)))

	require.Equal(t, []sentDeletions{{DataSet: 1, PieceIDs: []uint64{1}}}, sent)
}

// TestSweep_HoldsUntilNextPeriodScheduled: between the close of a data
// set's challenge window and the scheduling of its next proving period,
// Curio drains the queue and then sends nextProvingPeriod. A batch sent in
// that gap would block nextProvingPeriod again, so the data set is held.
func TestSweep_HoldsUntilNextPeriodScheduled(t *testing.T) {
	testCases := map[string]*int64{
		"its challenge window has closed": ptrTo(int64(980)),
		"no proving period is scheduled":  nil,
	}
	for desc, proveAt := range testCases {
		t.Run(fmt.Sprintf("holds a data set when %s", desc), func(t *testing.T) {
			w := setupRemovalTest(t)
			w.seedReleasedRoot(t, 1, 1)
			_, err := w.db.Exec(t.Context(), `UPDATE pdp_data_sets SET prove_at_epoch = $1`, proveAt)
			require.NoError(t, err)

			var sent []sentDeletions
			require.NoError(t, w.svc.processPendingRemovals(t.Context(), recordingSend(&sent)))

			require.Empty(t, sent)
		})
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestRemovalMaxBatchSize(t *testing.T) {
	testCases := []struct {
		configured uint
		want       int
	}{
		{configured: 0, want: appconfig.DefaultRemovalMaxBatchSize},
		{configured: 7, want: 7},
	}
	for _, tc := range testCases {
		t.Run(fmt.Sprintf("configured %d", tc.configured), func(t *testing.T) {
			svc := &PDPService{cfg: appconfig.PDPServiceConfig{Removal: appconfig.RemovalConfig{MaxBatchSize: tc.configured}}}
			require.Equal(t, tc.want, svc.removalMaxBatchSize())
		})
	}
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

	require.NoError(t, w.svc.processPendingRemovals(t.Context(), noopChain))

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

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopChain))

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

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopChain))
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

// TestSweep_KnownCommPWaitsForALiveTask: with the commP recorded at upload, a
// blob released while a settle or commp task holds its row has a mapping and
// no parked piece. The task may still park the piece, so its bytes stay until
// it is done.
func TestSweep_KnownCommPWaitsForALiveTask(t *testing.T) {
	w := setupRemovalTest(t)
	ctx := t.Context()
	blob := mustMultihash(t, "blob-known-inflight")
	commpV2, commpV1 := testPiece(t, "piece-known-inflight")
	require.NoError(t, w.bs.Put(ctx, blob, 4, bytes.NewReader([]byte("data"))))
	w.seedMapping(t, blob, commpV2, commpV1)
	w.seedPipeline(t, blob, "", "")
	_, err := w.db.Exec(ctx, `
		INSERT INTO harmony_task (id, posted_time, added_by, name)
		VALUES (42, now(), 1, 'PDPCommP')
	`)
	require.NoError(t, err)
	require.NoError(t, w.svc.RemovePiece(ctx, blob))

	require.NoError(t, w.svc.processPendingRemovals(ctx, noopChain))
	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"), "removal waits")
	_, err = w.bs.Get(ctx, blob)
	require.NoError(t, err, "bytes the task may park are kept")

	_, err = w.db.Exec(ctx, `DELETE FROM harmony_task WHERE id = 42`)
	require.NoError(t, err)
	require.NoError(t, w.svc.processPendingRemovals(ctx, noopChain))
	require.Zero(t, w.count(t, "pdp_pending_piece_removals"))
	require.Zero(t, w.count(t, "pdp_piece_mh_to_commp"))
	_, err = w.bs.Get(ctx, blob)
	require.ErrorIs(t, err, store.ErrNotFound)
}

// TestReleaseConfirmedRemoval_LeavesABlobBackInThePipeline: a blob accepted
// and released again after the sweep looked for its pipeline row has a new
// row, which a task may hold. The next pass cancels it.
func TestReleaseConfirmedRemoval_LeavesABlobBackInThePipeline(t *testing.T) {
	w := setupRemovalTest(t)
	ctx := t.Context()
	blob := mustMultihash(t, "blob-back")
	commpV2, commpV1 := testPiece(t, "piece-back")
	require.NoError(t, w.bs.Put(ctx, blob, 4, bytes.NewReader([]byte("data"))))
	w.seedMapping(t, blob, commpV2, commpV1)
	_, err := w.db.Exec(ctx, `
		INSERT INTO pdp_pending_piece_removals (digest, confirmed_at) VALUES ($1, now())
	`, []byte(blob))
	require.NoError(t, err)
	w.seedPipeline(t, blob, "", "")

	require.NoError(t, w.svc.releaseConfirmedRemoval(ctx, blob, commpV2))

	require.Equal(t, 1, w.count(t, "pdp_pending_piece_removals"))
	require.Equal(t, 1, w.count(t, "pdp_piece_mh_to_commp"))
	_, err = w.bs.Get(ctx, blob)
	require.NoError(t, err)
}

// TestSweep_RemovesAnUnparkedTwinOfALivePiece: two blobs that differ only in
// trailing zeros can share a v1 commP. Removing one that was never parked
// deletes it at once, and leaves the root the other is proven in alone.
func TestSweep_RemovesAnUnparkedTwinOfALivePiece(t *testing.T) {
	w := setupRemovalTest(t)
	ctx := t.Context()
	live, twin := mustMultihash(t, "blob-live"), mustMultihash(t, "blob-twin")
	commpV2, commpV1 := testPiece(t, "piece-shared")
	twinV2, err := commcid.PieceCidV2FromV1(cid.MustParse(commpV1), 1023)
	require.NoError(t, err)
	_, rootV1 := testPiece(t, "root-shared")
	for _, blob := range []multihash.Multihash{live, twin} {
		require.NoError(t, w.bs.Put(ctx, blob, 4, bytes.NewReader([]byte("data"))))
	}
	w.seedMapping(t, live, commpV2, commpV1)
	w.seedPieceRow(t, 7, rootV1, commpV1, 0, w.seedParkedChain(t, commpV2))
	w.seedMapping(t, twin, twinV2.String(), commpV1)
	require.NoError(t, w.svc.RemovePiece(ctx, twin))

	var sent []sentDeletions
	require.NoError(t, w.svc.processPendingRemovals(ctx, recordingSend(&sent)))

	require.Empty(t, sent, "the live blob's root is not retired")
	require.Zero(t, w.count(t, "pdp_pending_piece_removals"))
	require.Equal(t, 1, w.count(t, "pdp_data_set_pieces"))
	require.Equal(t, 1, w.count(t, "pdp_piecerefs"))
	_, err = w.bs.Get(ctx, twin)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = w.bs.Get(ctx, live)
	require.NoError(t, err)
}
