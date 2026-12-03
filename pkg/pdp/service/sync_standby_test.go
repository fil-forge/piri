package service

import (
	"bytes"
	"context"
	"testing"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/libforge/testutil"

	"github.com/fil-forge/piri/pkg/database/harmonytx"
	"github.com/fil-forge/piri/pkg/pdp/piece"
	"github.com/fil-forge/piri/pkg/store/blobstore"
)

// These tests pin the commits that the removal sweep and the discarded-upload
// reaper make before they delete data. Under synchronous replication such a
// commit returns only once the standby holds every commit the loop read, so
// the data never goes on the strength of a row that a failover can lose.
// What they check is that a committed write precedes the delete; the wait for
// the standby is Postgres's.

// deleteHookDatastore runs onDelete before each delete it passes on.
type deleteHookDatastore struct {
	datastore.Datastore
	onDelete func()
}

func (d *deleteHookDatastore) Delete(ctx context.Context, key datastore.Key) error {
	if d.onDelete != nil {
		d.onDelete()
	}
	return d.Datastore.Delete(ctx, key)
}

// readCommitted runs read, which queries the database, from another
// goroutine and so on a connection of its own: harmonydb refuses a query
// from the stack of a goroutine inside a transaction, and that is where the
// blobstore deletes from.
func readCommitted(t *testing.T, read func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- read() }()
	require.NoError(t, <-done)
}

// The sweep deletes a released blob's bytes only once the confirmation of its
// removal is committed, so other connections already see it.
func TestFinalizeRemoval_CommitsConfirmationBeforeDeletingBytes(t *testing.T) {
	w := setupRemovalTest(t)
	ctx := t.Context()
	ds := &deleteHookDatastore{Datastore: dssync.MutexWrap(datastore.NewMapDatastore())}
	w.bs = blobstore.NewStagingStore(blobstore.NewDatastoreStore(ds), NewStagingIndex(w.db))
	w.svc.blobstore = w.bs

	data := []byte("released")
	digest := mustMultihash(t, string(data))
	require.NoError(t, w.bs.Put(ctx, digest, uint64(len(data)), bytes.NewReader(data)))
	require.NoError(t, w.svc.RemovePiece(ctx, digest))

	var confirmedAtDelete []bool
	ds.onDelete = func() {
		var confirmed bool
		readCommitted(t, func() error {
			return w.db.QueryRow(context.Background(), `
				SELECT confirmed_at IS NOT NULL FROM pdp_pending_piece_removals WHERE digest = $1
			`, []byte(digest)).Scan(&confirmed)
		})
		confirmedAtDelete = append(confirmedAtDelete, confirmed)
	}
	require.NoError(t, w.svc.finalizeRemoval(ctx, digest, ""))

	require.Equal(t, []bool{true}, confirmedAtDelete)
}

// A removal requested again after its confirmation committed, which is what a
// release between the two transactions does, keeps the bytes and stays queued
// for the next pass to confirm.
func TestFinalizeRemoval_KeepsBytesRequestedAgainAfterConfirmation(t *testing.T) {
	w := setupRemovalTest(t)
	ctx := t.Context()
	data := []byte("released twice")
	digest := mustMultihash(t, string(data))
	require.NoError(t, w.bs.Put(ctx, digest, uint64(len(data)), bytes.NewReader(data)))
	require.NoError(t, w.svc.RemovePiece(ctx, digest))

	confirmed, err := w.svc.confirmRemoval(ctx, digest)
	require.NoError(t, err)
	require.True(t, confirmed)
	require.NoError(t, w.svc.RemovePiece(ctx, digest))
	require.NoError(t, w.svc.releaseConfirmedRemoval(ctx, digest, ""))

	obj, err := w.bs.Get(ctx, digest)
	has := err == nil
	if has {
		require.NoError(t, obj.Body().Close())
	}
	require.Equal(t,
		map[string]any{"bytes kept": true, "removals queued": 1},
		map[string]any{"bytes kept": has, "removals queued": w.count(t, "pdp_pending_piece_removals")})
}

// A removal that is no longer queued is not confirmed: an UPDATE that changes
// no row does not wait for the standby.
func TestConfirmRemoval_SkipsRemovalNoLongerQueued(t *testing.T) {
	w := setupRemovalTest(t)
	confirmed, err := w.svc.confirmRemoval(t.Context(), mustMultihash(t, "never queued"))
	require.NoError(t, err)
	require.False(t, confirmed)
}

// Finalization run inside a caller's transaction would stamp the removal in
// that transaction and delete the bytes before anything commits, so it
// refuses to.
func TestFinalizeRemoval_RefusesCallerTransaction(t *testing.T) {
	w := setupRemovalTest(t)
	ctx := t.Context()
	digest := mustMultihash(t, "in a transaction")
	err := harmonytx.Run(ctx, w.db, func(ctx context.Context, _ *harmonydb.Tx) error {
		return w.svc.finalizeRemoval(ctx, digest, "")
	})
	require.ErrorContains(t, err, "called in a transaction")
}

// The reaper drops a discarded upload's data only once a write to the
// upload's row has committed.
func TestReapDiscardedUploads_CommitsWriteBeforeDroppingData(t *testing.T) {
	w := setupUploadTest(t)
	ctx := t.Context()
	ds := hookUploadBlobstore(t, w)

	data := testutil.RandomBytes(t, 64)
	p := w.allocate(t, testutil.RandomDID(t), len(data), day())
	require.NoError(t, w.svc.DiscardUpload(ctx, p.UploadID))
	require.NoError(t, w.bs.Stage(ctx, p.UploadID, uint64(len(data)), bytes.NewReader(data)))
	w.ageDiscards(t)

	before := w.rowVersion(t, p.UploadID)
	var rewrittenAtDelete []bool
	ds.onDelete = func() { rewrittenAtDelete = append(rewrittenAtDelete, w.rowVersion(t, p.UploadID) != before) }
	require.NoError(t, w.svc.reapDiscardedUploads(ctx))

	require.Equal(t, []bool{true}, rewrittenAtDelete)
}

// The reaper run inside a caller's transaction would list the uploads in that
// transaction and drop their data before anything commits, so it refuses to.
func TestReapDiscardedUploads_RefusesCallerTransaction(t *testing.T) {
	w := setupUploadTest(t)
	ctx := t.Context()
	err := harmonytx.Run(ctx, w.svc.db, func(ctx context.Context, _ *harmonydb.Tx) error {
		return w.svc.reapDiscardedUploads(ctx)
	})
	require.ErrorContains(t, err, "called in a transaction")
}

// An upload of content another upload already holds drops its own data only
// once a write to its row has committed: what says the other upload holds
// the content may be a commit that a failover loses.
func TestUploadUnhashed_DuplicateCommitsWriteBeforeDroppingData(t *testing.T) {
	w := setupUploadTest(t)
	ds := hookUploadBlobstore(t, w)
	data := testutil.RandomBytes(t, 256)
	first := w.allocate(t, testutil.RandomDID(t), len(data), day())
	require.NoError(t, w.upload(t, first, data))
	dup := w.allocate(t, testutil.RandomDID(t), len(data), day())

	before := w.rowVersion(t, dup.UploadID)
	var rewrittenAtDelete []bool
	ds.onDelete = func() { rewrittenAtDelete = append(rewrittenAtDelete, w.rowVersion(t, dup.UploadID) != before) }
	require.NoError(t, w.upload(t, dup, data))

	require.Equal(t, []bool{true}, rewrittenAtDelete)
}

// An upload discarded while it completes drops its data only once a write to
// its discarded row has committed: the discard may be a commit that a
// failover loses.
func TestUploadUnhashed_DiscardedWhileCompletingCommitsWriteBeforeDroppingData(t *testing.T) {
	w := setupUploadTest(t)
	ctx := t.Context()
	ds := hookUploadBlobstore(t, w)
	data := testutil.RandomBytes(t, 256)
	p := w.allocate(t, testutil.RandomDID(t), len(data), day())

	var afterDiscard string
	var rewrittenAtDelete []bool
	ds.onDelete = func() {
		// The discard's own drop of the data comes before afterDiscard is
		// known, and is the discarding session's to make.
		if afterDiscard != "" {
			rewrittenAtDelete = append(rewrittenAtDelete, w.rowVersion(t, p.UploadID) != afterDiscard)
		}
	}
	w.svc.allocationStore = &discardingAllocations{AllocationStore: w.allocs, discard: func() {
		require.NoError(t, w.svc.DiscardUpload(ctx, p.UploadID))
		_, err := w.allocs.ReleasePending(ctx, p)
		require.NoError(t, err)
		afterDiscard = w.rowVersion(t, p.UploadID)
	}}
	require.Error(t, w.upload(t, p, data), "the upload's allocation was released")

	require.Equal(t, []bool{true}, rewrittenAtDelete)
}

// hookUploadBlobstore puts the upload world's blobstore on a datastore whose
// deletes can be watched.
func hookUploadBlobstore(t *testing.T, w *uploadWorld) *deleteHookDatastore {
	t.Helper()
	ds := &deleteHookDatastore{Datastore: dssync.MutexWrap(datastore.NewMapDatastore())}
	w.bs = blobstore.NewStagingStore(blobstore.NewDatastoreStore(ds), NewStagingIndex(w.svc.db))
	w.svc.blobstore = w.bs
	reader, err := piece.NewStoreReader(w.bs)
	require.NoError(t, err)
	w.svc.pieceReader = reader
	return ds
}

// rowVersion returns the committed version (xmin) of the upload's row, which
// every write to the row changes.
func (w *uploadWorld) rowVersion(t *testing.T, id string) string {
	t.Helper()
	var xmin string
	readCommitted(t, func() error {
		return w.svc.db.QueryRow(context.Background(),
			`SELECT xmin::text FROM pdp_piece_uploads WHERE id = $1`, id).Scan(&xmin)
	})
	return xmin
}
