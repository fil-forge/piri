package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/proof"
	"github.com/filecoin-project/curio/market/indexstore"
	"github.com/google/uuid"
	"github.com/ipfs/go-cid"
	"github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/multiformats/go-multicodec"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"

	blobcmd "github.com/fil-forge/libforge/commands/blob"
	"github.com/fil-forge/libforge/testutil"

	"github.com/fil-forge/piri/pkg/database/harmonytx"
	"github.com/fil-forge/piri/pkg/pdp/types"
	"github.com/fil-forge/piri/pkg/store"
	"github.com/fil-forge/piri/pkg/store/allocationstore"
	"github.com/fil-forge/piri/pkg/store/allocationstore/allocation"
	"github.com/fil-forge/piri/pkg/store/blobstore"
)

// writeInChunks writes data in pieces of n bytes, as an upload arrives.
func writeInChunks(t *testing.T, w io.Writer, data []byte, n int) {
	t.Helper()
	for len(data) > 0 {
		c := min(n, len(data))
		wrote, err := w.Write(data[:c])
		require.NoError(t, err)
		require.Equal(t, c, wrote)
		data = data[c:]
	}
}

func TestInlineHash_CalculatesWhatTheCommPTaskWould(t *testing.T) {
	threshold := int(proof.MIN_PADDED_PIECE_SIZE_FOR_CACHE.Unpadded())
	data := testutil.RandomBytes(t, 2*threshold)
	for name, size := range map[string]int{
		"small":                      1000,
		"at the cache threshold":     threshold,
		"above the cache threshold":  threshold + 1,
		"exact power of two, cached": 2 * threshold,
	} {
		t.Run(name, func(t *testing.T) {
			blob := data[:size]
			digest := randomMultihash(t, blob)
			wantCID, wantPadded, _, wantLayer, err := doCommp(digest, bytes.NewReader(blob), uint64(size))
			require.NoError(t, err)

			h := newInlineHash(sha256.New())
			writeInChunks(t, h, blob, 32<<10+7)
			got, err := h.finish(digest, uint64(size))
			require.NoError(t, err)
			require.Equal(t, types.CalculateCommPResponse{
				PieceCID: wantCID, RawSize: int64(size), PaddedSize: int64(wantPadded), CacheLayer: wantLayer, Hashed: true,
			}, got)
			require.EqualValues(t, size, h.close())
		})
	}
}

// commP is only given for exactly the bytes the digest names.
func TestInlineHash_RefusesBytesThatAreNotTheBlob(t *testing.T) {
	data := testutil.RandomBytes(t, 4096)
	digest := randomMultihash(t, data)
	for name, tc := range map[string]struct {
		written []byte
		digest  multihash.Multihash
		size    uint64
	}{
		"other bytes":    {testutil.RandomBytes(t, 4096), digest, 4096},
		"missing bytes":  {data[:4000], digest, 4096},
		"another size":   {data, digest, 4095},
		"another digest": {data, randomMultihash(t, data[:10]), 4096},
	} {
		t.Run(name, func(t *testing.T) {
			h := newInlineHash(sha256.New())
			defer h.close()
			writeInChunks(t, h, tc.written, 1000)
			_, err := h.finish(tc.digest, tc.size)
			require.ErrorContains(t, err, "are not the")
		})
	}
}

// A calculator that fails leaves the SHA-256 of the upload as it was, and
// gives no commP.
func TestInlineHash_CalculatorErrorDoesNotReachTheUpload(t *testing.T) {
	data := testutil.RandomBytes(t, 4096)
	h := newInlineHash(sha256.New())
	defer h.close()
	writeInChunks(t, h, data[:1000], 1000)
	h.err = errors.New("calculator failed")
	writeInChunks(t, h, data[1000:], 1000)

	want := sha256.Sum256(data)
	require.Equal(t, want[:], h.Sum(nil))
	_, err := h.finish(randomMultihash(t, data), uint64(len(data)))
	require.ErrorContains(t, err, "calculator failed")
}

// synctest.Test fails if a goroutine started inside it never ends, which a
// layer worker does until its calculator is reset.
func TestInlineHash_LeavesNoWorkerRunning(t *testing.T) {
	data := testutil.RandomBytes(t, 1<<20)
	digest := randomMultihash(t, data)
	for name, use := range map[string]func(t *testing.T, h *inlineHash){
		"upload that completes": func(t *testing.T, h *inlineHash) {
			_, err := h.finish(digest, uint64(len(data)))
			require.NoError(t, err)
		},
		"upload that fails": func(*testing.T, *inlineHash) {},
		"wrong bytes": func(t *testing.T, h *inlineHash) {
			_, err := h.finish(randomMultihash(t, data[:10]), uint64(len(data)))
			require.Error(t, err)
		},
		"store still reading after it returned": func(t *testing.T, h *inlineHash) {
			h.close()
			writeInChunks(t, h, data, 64<<10)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newInlineHash(sha256.New())
				writeInChunks(t, h, data, 64<<10)
				use(t, h)
				h.close()
			})
		})
	}
}

func TestInlineHash_ClosedWhileWritten(t *testing.T) {
	data := testutil.RandomBytes(t, 1<<20)
	synctest.Test(t, func(t *testing.T) {
		h := newInlineHash(sha256.New())
		go func() {
			for chunk := data; len(chunk) > 0; chunk = chunk[min(len(chunk), 4096):] {
				_, _ = h.Write(chunk[:min(len(chunk), 4096)])
			}
		}()
		_, _ = h.finish(randomMultihash(t, data), uint64(len(data)))
		h.close()
		synctest.Wait()
		require.Nil(t, h.calc, "the calculator was started again")
	})
}

// An upload that fails stops its calculator, which synctest.Test checks, and
// what it hashed is still counted.
func TestReceiveUpload_FailureStopsTheCalculatorAndCountsItsBytes(t *testing.T) {
	data := testutil.RandomBytes(t, 1<<20)
	digest := randomMultihash(t, data)
	cutOff := errors.New("connection reset")
	synctest.Test(t, func(t *testing.T) {
		m, hashed := collectHashedBytes(t)
		base := blobstore.NewDatastoreStore(dssync.MutexWrap(datastore.NewMapDatastore()))
		svc := &PDPService{blobstore: blobstore.NewStagingStore(base, nil), commPHashed: m}
		svc.cfg.Aggregation.CommP.Inline = true

		half := len(data) / 2
		body := io.MultiReader(bytes.NewReader(data[:half]), errReader{cutOff})
		err := svc.receiveUpload(t.Context(), types.PieceUpload{Data: body}, digest, int64(len(data)), multicodec.Sha2_256.String(), nil)

		require.ErrorIs(t, err, cutOff)
		require.Equal(t, map[string]int64{"upload": int64(half)}, hashed())
	})
}

// stuckBlobs is a store that does not answer when asked for a blob's lock.
type stuckBlobs struct {
	allocationstore.AllocationStore
}

func (stuckBlobs) TryLockBlob(ctx context.Context, _ multihash.Multihash) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// A database that does not answer holds up the response for the timeout and
// no longer. harmonydb connects on a transaction's first query, and this one
// makes none.
func TestRecordInlineCommp_GivesUpOnAStuckDatabase(t *testing.T) {
	data := testutil.RandomBytes(t, 4096)
	synctest.Test(t, func(t *testing.T) {
		svc := &PDPService{db: &harmonydb.DB{}, allocationStore: stuckBlobs{}}
		svc.cfg.Aggregation.CommP.InlineRecordTimeout = time.Second
		h := newInlineHash(sha256.New())
		defer h.close()
		writeInChunks(t, h, data, len(data))

		start := time.Now()
		svc.recordInlineCommp(t.Context(), h, randomMultihash(t, data), uint64(len(data)))
		require.Equal(t, time.Second, time.Since(start))
	})
}

// The tests below run uploads against a real harmonydb. Recording has no time
// limit in them.

// layerTable stores layers as the node's store does, so that the schema's
// triggers see them.
type layerTable struct{ db *harmonydb.DB }

func (s layerTable) AddPDPLayer(ctx context.Context, piece cid.Cid, layer []indexstore.NodeDigest) error {
	return harmonytx.Run(ctx, s.db, func(_ context.Context, tx *harmonydb.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO pdp_proof_cache_layers (piece_cid, layer_index, nodes) VALUES ($1, $2, $3)
			ON CONFLICT (piece_cid, layer_index) DO UPDATE SET nodes = EXCLUDED.nodes
		`, piece.String(), layer[0].Layer, make([]byte, 32*len(layer)))
		return err
	})
}

func setupInlineUploadTest(t *testing.T) *uploadWorld {
	t.Helper()
	w := setupUploadTest(t)
	w.svc.cfg.Aggregation.CommP.Inline = true
	w.svc.proofCache = layerTable{w.svc.db}
	return w
}

// cachedBlob returns data large enough to be proven from a cache layer, its
// digest and its piece CID.
func cachedBlob(t *testing.T) ([]byte, multihash.Multihash, cid.Cid) {
	t.Helper()
	data := testutil.RandomBytes(t, int(proof.MIN_PADDED_PIECE_SIZE_FOR_CACHE.Unpadded())+3)
	digest := randomMultihash(t, data)
	pieceCID, _, _, _, err := doCommp(digest, bytes.NewReader(data), uint64(len(data)))
	require.NoError(t, err)
	return data, digest, pieceCID
}

// allocateKnown allocates a blob by digest, and claims it unless claimed is
// false.
func (w *uploadWorld) allocateKnown(t *testing.T, digest multihash.Multihash, size int, claimed bool) uuid.UUID {
	t.Helper()
	alloc, err := w.svc.AllocatePiece(t.Context(), types.PieceAllocation{
		Piece: types.Piece{Name: "sha2-256", Hash: digest, Size: int64(size)},
	})
	require.NoError(t, err)
	require.True(t, alloc.Allocated)
	if claimed {
		w.claim(t, digest, size)
	}
	return alloc.UploadID
}

func (w *uploadWorld) claim(t *testing.T, digest multihash.Multihash, size int) allocation.Allocation {
	t.Helper()
	a := allocation.Allocation{
		Allocation: testutil.RandomCID(t),
		Space:      testutil.RandomDID(t),
		Blob:       blobcmd.Blob{Digest: digest, Size: uint64(size)},
		Cause:      testutil.RandomCID(t),
	}
	require.NoError(t, w.allocs.Put(t.Context(), a))
	return a
}

// recorded returns the piece recorded for the blob, empty if there is none,
// and the number of proof cache layers stored for any piece.
func (w *uploadWorld) recorded(t *testing.T, digest multihash.Multihash) (piece string, layers int) {
	t.Helper()
	require.NoError(t, w.svc.db.QueryRow(t.Context(), `
		SELECT COALESCE((SELECT commp FROM pdp_piece_mh_to_commp WHERE mhash = $1), ''),
		       (SELECT count(*) FROM pdp_proof_cache_layers)
	`, []byte(digest)).Scan(&piece, &layers))
	return piece, layers
}

func (w *uploadWorld) requireRecorded(t *testing.T, digest multihash.Multihash, wantPiece string, wantLayers int) {
	t.Helper()
	piece, layers := w.recorded(t, digest)
	require.Equal(t, wantPiece, piece)
	require.Equal(t, wantLayers, layers)
}

// bodilessReader finds every blob and fails if one is read.
type bodilessReader struct {
	types.PieceReaderAPI
	size int64
}

func (r bodilessReader) Read(context.Context, multihash.Multihash, ...types.ReadPieceOption) (*types.PieceReader, error) {
	return &types.PieceReader{Size: r.size, Data: io.NopCloser(errReader{errors.New("the blob was read again")})}, nil
}

func TestUploadInline_RecordsCommPWithoutReadingTheBlobAgain(t *testing.T) {
	data, digest, pieceCID := cachedBlob(t)
	for name, upload := range map[string]func(t *testing.T, w *uploadWorld) error{
		"known digest": func(t *testing.T, w *uploadWorld) error {
			id := w.allocateKnown(t, digest, len(data), true)
			return w.svc.UploadPiece(t.Context(), types.PieceUpload{ID: id, Data: bytes.NewReader(data)})
		},
		"unknown digest": func(t *testing.T, w *uploadWorld) error {
			return w.upload(t, w.allocate(t, testutil.RandomDID(t), len(data), day()), data)
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := setupInlineUploadTest(t)
			require.NoError(t, upload(t, w))
			w.requireRecorded(t, digest, pieceCID.String(), 1)

			w.svc.pieceReader = bodilessReader{size: int64(len(data))}
			got, err := w.svc.CalculateCommP(t.Context(), digest)
			require.NoError(t, err)
			require.Equal(t, pieceCID, got.PieceCID)
			require.False(t, got.Hashed)
		})
		t.Run(name+", setting off", func(t *testing.T) {
			w := setupInlineUploadTest(t)
			w.svc.cfg.Aggregation.CommP.Inline = false
			require.NoError(t, upload(t, w))
			w.requireRecorded(t, digest, "", 0)
		})
	}
}

// lockedBlobs is a store in which another transaction holds every blob.
type lockedBlobs struct {
	allocationstore.AllocationStore
}

func (lockedBlobs) TryLockBlob(context.Context, multihash.Multihash) (bool, error) { return false, nil }

// An upload whose commP cannot be recorded succeeds, and leaves nothing half
// recorded for the commP task to trip on.
func TestUploadInline_FailingToRecordDoesNotFailTheUpload(t *testing.T) {
	data, digest, _ := cachedBlob(t)
	for name, breakIt := range map[string]func(w *uploadWorld){
		"layer not stored": func(w *uploadWorld) { w.svc.proofCache = &brokenCacheStore{} },
		"blob locked":      func(w *uploadWorld) { w.svc.allocationStore = lockedBlobs{w.allocs} },
	} {
		t.Run(name, func(t *testing.T) {
			w := setupInlineUploadTest(t)
			breakIt(w)
			require.NoError(t, w.upload(t, w.allocate(t, testutil.RandomDID(t), len(data), day()), data))
			require.Equal(t, data, w.stored(t, digest))
			w.requireRecorded(t, digest, "", 0)
		})
	}
}

func TestRecordInlineCommp_SurvivesTheClientHangingUp(t *testing.T) {
	w := setupInlineUploadTest(t)
	data, digest, pieceCID := cachedBlob(t)
	w.claim(t, digest, len(data))
	h := newInlineHash(sha256.New())
	defer h.close()
	writeInChunks(t, h, data, 1<<20)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w.svc.recordInlineCommp(ctx, h, digest, uint64(len(data)))
	w.requireRecorded(t, digest, pieceCID.String(), 1)
}

func TestUploadInline_FailedUploadsRecordNothing(t *testing.T) {
	data, digest, _ := cachedBlob(t)

	t.Run("discarded while completing", func(t *testing.T) {
		w := setupInlineUploadTest(t)
		p := w.allocate(t, testutil.RandomDID(t), len(data), day())
		w.svc.allocationStore = &discardingAllocations{AllocationStore: w.allocs, discard: func() {
			require.NoError(t, w.svc.DiscardUpload(t.Context(), p.UploadID))
			_, err := w.allocs.ReleasePending(t.Context(), p)
			require.NoError(t, err)
		}}
		require.Error(t, w.upload(t, p, data))
		w.requireRecorded(t, digest, "", 0)
	})
	t.Run("wrong size", func(t *testing.T) {
		w := setupInlineUploadTest(t)
		require.Error(t, w.upload(t, w.allocate(t, testutil.RandomDID(t), len(data)+1, day()), data))
		w.requireRecorded(t, digest, "", 0)
	})
	t.Run("wrong digest", func(t *testing.T) {
		w := setupInlineUploadTest(t)
		named := mustMultihash(t, "other data")
		id := w.allocateKnown(t, named, len(data), true)
		require.Error(t, w.svc.UploadPiece(t.Context(), types.PieceUpload{ID: id, Data: bytes.NewReader(data)}))
		w.requireRecorded(t, digest, "", 0)
		w.requireRecorded(t, named, "", 0)
	})
	// Whatever dropped the last claim has queued a removal, which may have
	// run already and would never look for what is recorded after it.
	t.Run("claim dropped before the commP is recorded", func(t *testing.T) {
		w := setupInlineUploadTest(t)
		id := w.allocateKnown(t, digest, len(data), false)
		require.NoError(t, w.svc.UploadPiece(t.Context(), types.PieceUpload{ID: id, Data: bytes.NewReader(data)}))
		w.requireRecorded(t, digest, "", 0)
	})
}

func TestUploadInline_DuplicateRestoresTheLayer(t *testing.T) {
	w := setupInlineUploadTest(t)
	data, digest, pieceCID := cachedBlob(t)
	require.NoError(t, w.upload(t, w.allocate(t, testutil.RandomDID(t), len(data), day()), data))
	_, err := w.svc.db.Exec(t.Context(), `DELETE FROM pdp_proof_cache_layers`)
	require.NoError(t, err)

	require.NoError(t, w.upload(t, w.allocate(t, testutil.RandomDID(t), len(data), day()), data))
	w.requireRecorded(t, digest, pieceCID.String(), 1)
}

// A layer stored for a piece the blob is not mapped to would outlive the
// blob.
func TestUploadInline_KeepsAConflictingCommPAndStoresNoLayer(t *testing.T) {
	w := setupInlineUploadTest(t)
	data, digest, _ := cachedBlob(t)
	other, otherV1 := testPiece(t, "another piece")
	_, err := w.svc.db.Exec(t.Context(), `
		INSERT INTO pdp_piece_mh_to_commp (mhash, size, commp, commp_v1) VALUES ($1, $2, $3, $4)
	`, []byte(digest), len(data), other, otherV1)
	require.NoError(t, err)

	require.NoError(t, w.upload(t, w.allocate(t, testutil.RandomDID(t), len(data), day()), data))
	w.requireRecorded(t, digest, other, 0)
}

func TestUploadInline_RemovingTheBlobRemovesItsCommPAndLayer(t *testing.T) {
	w := setupInlineUploadTest(t)
	ctx := t.Context()
	data, digest, pieceCID := cachedBlob(t)
	id := w.allocateKnown(t, digest, len(data), false)
	a := w.claim(t, digest, len(data))
	require.NoError(t, w.svc.UploadPiece(ctx, types.PieceUpload{ID: id, Data: bytes.NewReader(data)}))
	w.requireRecorded(t, digest, pieceCID.String(), 1)

	require.NoError(t, w.allocs.Delete(ctx, digest, a.Space))
	require.NoError(t, w.svc.RemovePiece(ctx, digest))
	require.NoError(t, w.svc.processPendingRemovals(ctx, noopChain))

	w.requireRecorded(t, digest, "", 0)
	_, err := w.bs.Get(ctx, digest)
	require.ErrorIs(t, err, store.ErrNotFound)
}

// A commP recorded with the upload says nothing about the bytes held now.
func TestCalculateCommP_KnownCommPNeedsTheBlob(t *testing.T) {
	w := setupInlineUploadTest(t)
	data, digest, _ := cachedBlob(t)
	require.NoError(t, w.upload(t, w.allocate(t, testutil.RandomDID(t), len(data), day()), data))
	stored := w.svc.pieceReader

	w.svc.pieceReader = bodilessReader{size: int64(len(data)) - 1}
	_, err := w.svc.CalculateCommP(t.Context(), digest)
	require.ErrorContains(t, err, "the store holds")

	w.svc.pieceReader = stored
	require.NoError(t, w.bs.Delete(t.Context(), digest))
	_, err = w.svc.CalculateCommP(t.Context(), digest)
	require.ErrorIs(t, err, store.ErrNotFound)
}
