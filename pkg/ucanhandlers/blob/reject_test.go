package blob

import (
	"context"
	"testing"

	"github.com/fil-forge/libforge/commands/blob"
	"github.com/fil-forge/libforge/testutil"
	"github.com/fil-forge/ucantone/did"
	ucanerrors "github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/ipfs/go-cid"
	"github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/internal/testutil/pdpfake"
	"github.com/fil-forge/piri/pkg/store"
	"github.com/fil-forge/piri/pkg/store/acceptancestore"
	"github.com/fil-forge/piri/pkg/store/acceptancestore/acceptance"
	"github.com/fil-forge/piri/pkg/store/allocationstore"
	"github.com/fil-forge/piri/pkg/store/allocationstore/allocation"
)

type rejectWorld struct {
	deps    RejectDeps
	allocs  *allocationstore.Store
	accepts *acceptancestore.Store
	pieces  *pdpfake.Pieces
}

// request rejects the space's current allocation of digest, as a reject by
// allocation link does once it has found it.
func (w *rejectWorld) request(t *testing.T, space did.DID, digest multihash.Multihash) *RejectRequest {
	t.Helper()
	req := &RejectRequest{Space: space, Digest: digest}
	if alloc, err := w.allocs.Get(t.Context(), digest, space); err == nil {
		req.Allocation = alloc.Allocation
	} else {
		require.ErrorIs(t, err, store.ErrNotFound)
	}
	return req
}

func newRejectWorld(t *testing.T) *rejectWorld {
	t.Helper()
	// Separate backends per store — production namespaces them; a shared
	// flat datastore would leak allocation rows into acceptance scans.
	w := &rejectWorld{
		allocs:  allocationstore.NewDatastoreStore(dssync.MutexWrap(datastore.NewMapDatastore())),
		accepts: acceptancestore.NewDatastoreStore(dssync.MutexWrap(datastore.NewMapDatastore())),
		pieces:  pdpfake.NewPieces(),
	}
	w.deps = RejectDeps{
		Allocations: w.allocs,
		Acceptances: w.accepts,
		Pieces:      w.pieces,
		Tx:          store.NoTransaction{},
	}
	return w
}

func TestReject_ParkedBlobDeletesBytes(t *testing.T) {
	w := newRejectWorld(t)
	digest := testutil.RandomMultihash(t)
	space := testutil.RandomDID(t)

	require.NoError(t, w.allocs.Put(t.Context(), allocation.Allocation{
		Allocation: testutil.RandomCID(t),
		Space:      space,
		Blob:       blob.Blob{Digest: digest, Size: 4},
		Cause:      testutil.RandomCID(t),
	}))
	w.pieces.Put(digest, []byte("data"))

	require.NoError(t, Reject(t.Context(), w.deps, w.request(t, space, digest)))

	_, err := w.allocs.Get(t.Context(), digest, space)
	require.ErrorIs(t, err, store.ErrNotFound, "allocation deleted")
	require.Len(t, w.pieces.Removed(), 1, "sole allocation gone — bytes released")

	// Idempotent.
	require.NoError(t, Reject(t.Context(), w.deps, w.request(t, space, digest)))
}

func TestReject_UnknownBlobIsSuccess(t *testing.T) {
	w := newRejectWorld(t)
	require.NoError(t, Reject(t.Context(), w.deps, &RejectRequest{
		Space:  testutil.RandomDID(t),
		Digest: testutil.RandomMultihash(t),
	}))
}

func TestReject_AcceptedBlobRefused(t *testing.T) {
	w := newRejectWorld(t)
	digest := testutil.RandomMultihash(t)
	space := testutil.RandomDID(t)

	require.NoError(t, w.allocs.Put(t.Context(), allocation.Allocation{
		Allocation: testutil.RandomCID(t),
		Space:      space,
		Blob:       blob.Blob{Digest: digest, Size: 4},
		Cause:      testutil.RandomCID(t),
	}))
	require.NoError(t, w.accepts.Put(t.Context(), acceptance.Acceptance{
		Space:     space,
		Blob:      acceptance.Blob{Digest: digest, Size: 4},
		Cause:     testutil.RandomCID(t),
		PDPAccept: promise.AwaitOK{Task: testutil.RandomCID(t)},
		Site:      testutil.RandomCID(t),
	}))
	w.pieces.Put(digest, []byte("data"))

	err := Reject(t.Context(), w.deps, w.request(t, space, digest))
	require.Error(t, err)
	var named ucanerrors.Named
	require.ErrorAs(t, err, &named)
	require.Equal(t, blob.BlobAcceptedErrorName, named.Name())

	_, err = w.allocs.Get(t.Context(), digest, space)
	require.NoError(t, err, "allocation untouched on refusal")
	require.Empty(t, w.pieces.Removed(), "accepted bytes never touched")
}

// The BlobAccepted guard is scoped to the invoking space, not the digest:
// another space accepting the same content-addressed bytes must never
// strand this space's parked allocation (RFC: multi-tenant liveness).
func TestReject_OtherSpaceAcceptanceDoesNotBlock(t *testing.T) {
	w := newRejectWorld(t)
	digest := testutil.RandomMultihash(t)
	rejecting := testutil.RandomDID(t)
	accepted := testutil.RandomDID(t)

	require.NoError(t, w.allocs.Put(t.Context(), allocation.Allocation{
		Allocation: testutil.RandomCID(t),
		Space:      rejecting,
		Blob:       blob.Blob{Digest: digest, Size: 4},
		Cause:      testutil.RandomCID(t),
	}))
	require.NoError(t, w.accepts.Put(t.Context(), acceptance.Acceptance{
		Space:     accepted,
		Blob:      acceptance.Blob{Digest: digest, Size: 4},
		Cause:     testutil.RandomCID(t),
		PDPAccept: promise.AwaitOK{Task: testutil.RandomCID(t)},
		Site:      testutil.RandomCID(t),
	}))
	w.pieces.Put(digest, []byte("data"))

	require.NoError(t, Reject(t.Context(), w.deps, w.request(t, rejecting, digest)),
		"another space's acceptance must not block the reject")

	_, err := w.allocs.Get(t.Context(), digest, rejecting)
	require.ErrorIs(t, err, store.ErrNotFound, "rejecting space's allocation deleted")
	_, err = w.accepts.Get(t.Context(), digest, accepted)
	require.NoError(t, err, "other space's acceptance untouched")
	require.Empty(t, w.pieces.Removed(), "bytes retained for the accepting space")
}

func TestReject_OtherSpaceAllocationRetainsBytes(t *testing.T) {
	w := newRejectWorld(t)
	digest := testutil.RandomMultihash(t)
	abandoning := testutil.RandomDID(t)
	uploading := testutil.RandomDID(t)

	require.NoError(t, w.allocs.Put(t.Context(), allocation.Allocation{
		Allocation: testutil.RandomCID(t),
		Space:      abandoning,
		Blob:       blob.Blob{Digest: digest, Size: 4},
		Cause:      testutil.RandomCID(t),
	}))
	require.NoError(t, w.allocs.Put(t.Context(), allocation.Allocation{
		Allocation: testutil.RandomCID(t),
		Space:      uploading,
		Blob:       blob.Blob{Digest: digest, Size: 4},
		Cause:      testutil.RandomCID(t),
	}))
	w.pieces.Put(digest, []byte("data"))

	require.NoError(t, Reject(t.Context(), w.deps, w.request(t, abandoning, digest)))

	_, err := w.allocs.Get(t.Context(), digest, abandoning)
	require.ErrorIs(t, err, store.ErrNotFound, "abandoning space's allocation deleted")
	_, err = w.allocs.Get(t.Context(), digest, uploading)
	require.NoError(t, err, "other space's allocation retained")
	require.Empty(t, w.pieces.Removed(), "shared bytes retained while another allocation lives")

	// The last allocation going releases the bytes.
	require.NoError(t, Reject(t.Context(), w.deps, w.request(t, uploading, digest)))
	require.Len(t, w.pieces.Removed(), 1)
}

// receivedMeanwhile returns the pending record as it was before its data was
// received, as a reject that reads it just before the upload completes does.
type receivedMeanwhile struct{ *allocationstore.Store }

func (r receivedMeanwhile) GetPending(ctx context.Context, link cid.Cid) (allocation.Pending, error) {
	p, err := r.Store.GetPending(ctx, link)
	p.Digest = nil
	return p, err
}

// The reject did not lock the blob it learned of last, so what it reads of
// the blob's claims may be out of date. It asks for the bytes to be removed,
// and the removal sweep, which locks the blob, keeps them if they are claimed.
func TestRejectAllocation_AsksForRemovalOfABlobReceivedMeanwhile(t *testing.T) {
	w := newRejectWorld(t)
	ctx := t.Context()
	p := allocation.Pending{
		Allocation: testutil.RandomCID(t),
		Space:      testutil.RandomDID(t),
		Size:       4,
		DigestCode: multihash.SHA2_256,
		Cause:      testutil.RandomCID(t),
		UploadID:   "upload",
		Digest:     testutil.RandomMultihash(t),
	}
	require.NoError(t, w.allocs.PutPending(ctx, p))
	require.NoError(t, w.allocs.Put(ctx, allocation.Allocation{
		Allocation: testutil.RandomCID(t),
		Space:      testutil.RandomDID(t),
		Blob:       blob.Blob{Digest: p.Digest, Size: 4},
		Cause:      testutil.RandomCID(t),
	}))
	w.deps.Pending = receivedMeanwhile{w.allocs}
	w.deps.Uploads = w.pieces

	require.NoError(t, RejectAllocation(ctx, w.deps, p.Allocation))
	require.Contains(t, w.pieces.Removed(), p.Digest)
}
