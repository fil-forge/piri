package rpc_test

import (
	"bytes"
	"testing"

	"github.com/fil-forge/libforge/commands/assert"
	"github.com/fil-forge/libforge/commands/blob"
	"github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/testutil"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/delegation"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/store"
)

// /blob/release is performed by the upload service under a
// provider->upload-service delegation, mirroring /blob/accept: the subject is
// the storage provider and the space releasing its claim travels in the
// arguments. The release carries Cause, a link to the originating
// /blob/remove task; the remove envelope ships in the request container and
// the handler verifies it (right command, subject == space, digest match,
// valid proof chain rooted at the space) before dropping the claim. The
// handler deletes the space's allocation, acceptance, and location claim,
// and releases the bytes only when no space claims the digest afterward.

// selfIssuedRemove builds the /blob/remove invocation a space issues to the
// upload service. Issuer == subject == the space, so the validator accepts
// it on root authority without a proof chain.
func (s *RPCSuite) selfIssuedRemove(t *testing.T, space ucan.Issuer, digest multihash.Multihash) ucan.Invocation {
	t.Helper()
	return testutil.Must(blob.Remove.Invoke(
		space,
		space.DID(),
		&blob.RemoveArguments{Digest: digest},
		invocation.WithAudience(s.UploadServiceIdentity.DID()),
	))(t)
}

// sendRelease invokes /blob/release as the upload service (subject = the
// provider) with the given cause link, shipping the cause envelopes and any
// extra proof delegations in the request container. Pass nil causes to
// exercise the missing-envelope failure path.
func (s *RPCSuite) sendRelease(
	t *testing.T,
	space did.DID,
	digest multihash.Multihash,
	causeLink cid.Cid,
	causes []ucan.Invocation,
	extraProofs ...ucan.Delegation,
) ucan.Receipt {
	t.Helper()
	return s.sendReleaseWithMetadata(t, space, digest, causeLink, nil, causes, extraProofs...)
}

// sendReleaseWithMetadata is sendRelease with meta as the release's metadata
// (nil sends none).
func (s *RPCSuite) sendReleaseWithMetadata(
	t *testing.T,
	space did.DID,
	digest multihash.Multihash,
	causeLink cid.Cid,
	meta datamodel.Map,
	causes []ucan.Invocation,
	extraProofs ...ucan.Delegation,
) ucan.Receipt {
	t.Helper()
	service := s.ServiceID.DID()

	releaseProof := testutil.Must(delegation.Delegate(
		s.ServiceID, s.UploadServiceIdentity.DID(), service, blob.Release.Command,
	))(t)
	opts := []invocation.Option{
		invocation.WithAudience(service),
		invocation.WithProofs(releaseProof.Link()),
	}
	if meta != nil {
		opts = append(opts, invocation.WithMetadata(meta))
	}
	release := testutil.Must(blob.Release.Invoke(
		s.UploadServiceIdentity,
		service,
		&blob.ReleaseArguments{
			Space:  space,
			Digest: digest,
			Cause:  causeLink,
		},
		opts...,
	))(t)

	proofs := append([]ucan.Delegation{releaseProof}, extraProofs...)
	return s.sendInvocationWith(t, release, causes, proofs...)
}

// seedAcceptedBlob allocates and stores a random blob and accepts it for
// space via the /blob/accept flow, returning the digest. Gives the failure-path tests
// state to assert is retained.
func (s *RPCSuite) seedAcceptedBlob(t *testing.T, space did.DID) multihash.Multihash {
	t.Helper()
	service := s.ServiceID.DID()

	data := testutil.RandomBytes(t, 64)
	digest := testutil.Must(multihash.Sum(data, multihash.SHA2_256, -1))(t)
	s.allocate(t, space, digest, uint64(len(data)))
	s.Pieces.Put(digest, data)

	acceptProof := testutil.Must(delegation.Delegate(
		s.ServiceID, s.UploadServiceIdentity.DID(), service, blob.Accept.Command,
	))(t)
	accept := testutil.Must(blob.Accept.Invoke(
		s.UploadServiceIdentity,
		service,
		&blob.AcceptArguments{
			Space: space,
			Blob:  blob.SpecFromDigest(digest, uint64(len(data))),
			Put:   promise.AwaitOK{Task: testutil.RandomCID(t)},
		},
		invocation.WithAudience(service),
		invocation.WithProofs(acceptProof.Link()),
	))(t)
	assertReceiptOK(t, s.sendInvocationWithProofs(t, accept, acceptProof))
	return digest
}

// assertClaimRetained asserts a failed release left the space's acceptance
// in place and did not queue the bytes for removal.
func (s *RPCSuite) assertClaimRetained(t *testing.T, space did.DID, digest multihash.Multihash) {
	t.Helper()
	_, err := s.Acceptances.Get(t.Context(), digest, space)
	require.NoError(t, err, "acceptance retained")
	require.NotContains(t, s.Pieces.Removed(), digest, "bytes retained")
}

func (s *RPCSuite) TestBlobRelease_ReleasesClaimAndBytes() {
	t := s.T()
	service := s.ServiceID.DID()
	spaceSigner := testutil.Bob
	space := spaceSigner.DID()

	// Store a blob the usual way: allocate, upload, accept.
	data := testutil.RandomBytes(t, 64)
	digest := testutil.Must(multihash.Sum(data, multihash.SHA2_256, -1))(t)
	size := uint64(len(data))

	alloc, allocProof := s.newAllocate(t, &blob.AllocateArguments{
		Space: space,
		Blob:  blob.SpecFromDigest(digest, size),
		Cause: testutil.RandomCID(t),
	})
	assertReceiptOK(t, s.sendInvocationWithProofs(t, alloc, allocProof))
	s.Pieces.Put(digest, data)

	acceptProof := testutil.Must(delegation.Delegate(
		s.ServiceID, s.UploadServiceIdentity.DID(), service, blob.Accept.Command,
	))(t)
	accept := testutil.Must(blob.Accept.Invoke(
		s.UploadServiceIdentity,
		service,
		&blob.AcceptArguments{
			Space: space,
			Blob:  blob.SpecFromDigest(digest, size),
			Put:   promise.AwaitOK{Task: testutil.RandomCID(t)},
		},
		invocation.WithAudience(service),
		invocation.WithProofs(acceptProof.Link()),
	))(t)
	acceptOK := decodeAcceptOK(t, s.sendInvocationWithProofs(t, accept, acceptProof))

	// Remove the blob from the space, citing the space's /blob/remove.
	remove := s.selfIssuedRemove(t, spaceSigner, digest)
	assertReceiptOK(t, s.sendRelease(t, space, digest, remove.Task().Link(), []ucan.Invocation{remove}))

	// All three per-space records are gone.
	_, err := s.Allocations.Get(t.Context(), digest, space)
	require.ErrorIs(t, err, store.ErrNotFound, "allocation deleted")
	_, err = s.Acceptances.Get(t.Context(), digest, space)
	require.ErrorIs(t, err, store.ErrNotFound, "acceptance deleted")
	_, err = s.ClaimStore.Get(t.Context(), acceptOK.Site)
	require.ErrorIs(t, err, store.ErrNotFound, "location claim deleted")

	// No space claims the digest anymore — byte release was requested.
	require.Contains(t, s.Pieces.Removed(), digest)

	// Idempotent: removing again succeeds.
	assertReceiptOK(t, s.sendRelease(t, space, digest, remove.Task().Link(), []ucan.Invocation{remove}))
}

func (s *RPCSuite) TestBlobRelease_OtherSpaceRetainsBytes() {
	t := s.T()
	spaceSignerA := testutil.Bob
	spaceA := spaceSignerA.DID()
	spaceB := testutil.Mallory.DID()

	data := testutil.RandomBytes(t, 64)
	digest := testutil.Must(multihash.Sum(data, multihash.SHA2_256, -1))(t)
	size := uint64(len(data))
	service := s.ServiceID.DID()

	s.Pieces.Put(digest, data)
	acceptProof := testutil.Must(delegation.Delegate(
		s.ServiceID, s.UploadServiceIdentity.DID(), service, blob.Accept.Command,
	))(t)
	for _, space := range []did.DID{spaceA, spaceB} {
		s.allocate(t, space, digest, size)
		accept := testutil.Must(blob.Accept.Invoke(
			s.UploadServiceIdentity,
			service,
			&blob.AcceptArguments{
				Space: space,
				Blob:  blob.SpecFromDigest(digest, size),
				Put:   promise.AwaitOK{Task: testutil.RandomCID(t)},
			},
			invocation.WithAudience(service),
			invocation.WithProofs(acceptProof.Link()),
		))(t)
		assertReceiptOK(t, s.sendInvocationWithProofs(t, accept, acceptProof))
	}

	// Remove from spaceA only.
	remove := s.selfIssuedRemove(t, spaceSignerA, digest)
	assertReceiptOK(t, s.sendRelease(t, spaceA, digest, remove.Task().Link(), []ucan.Invocation{remove}))

	_, err := s.Acceptances.Get(t.Context(), digest, spaceA)
	require.ErrorIs(t, err, store.ErrNotFound, "spaceA's acceptance deleted")
	_, err = s.Acceptances.Get(t.Context(), digest, spaceB)
	require.NoError(t, err, "spaceB's acceptance retained")
	require.NotContains(t, s.Pieces.Removed(), digest,
		"spaceB still claims the digest — bytes retained")
}

func (s *RPCSuite) TestBlobRelease_DelegatedRemove() {
	t := s.T()
	spaceSigner := testutil.Bob
	space := spaceSigner.DID()
	digest := s.seedAcceptedBlob(t, space)

	// The space delegates /blob/remove to the upload service, which issues
	// the remove on the space's behalf. The handler's validator walks the
	// proof chain shipped in the request container and accepts.
	removeDlg := testutil.Must(delegation.Delegate(
		spaceSigner, s.UploadServiceIdentity.DID(), space, blob.Remove.Command,
	))(t)
	remove := testutil.Must(blob.Remove.Invoke(
		s.UploadServiceIdentity,
		space,
		&blob.RemoveArguments{Digest: digest},
		invocation.WithAudience(s.UploadServiceIdentity.DID()),
		invocation.WithProofs(removeDlg.Link()),
	))(t)

	assertReceiptOK(t, s.sendRelease(t, space, digest, remove.Task().Link(), []ucan.Invocation{remove}, removeDlg))

	_, err := s.Acceptances.Get(t.Context(), digest, space)
	require.ErrorIs(t, err, store.ErrNotFound, "acceptance deleted")
	require.Contains(t, s.Pieces.Removed(), digest)
}

func (s *RPCSuite) TestBlobRelease_UnknownCause_MissingEnvelope() {
	t := s.T()
	spaceSigner := testutil.Bob
	space := spaceSigner.DID()
	digest := s.seedAcceptedBlob(t, space)

	// Cause links a real /blob/remove, but the envelope is not shipped in
	// the request container — the handler can't resolve it.
	remove := s.selfIssuedRemove(t, spaceSigner, digest)
	rcpt := s.sendRelease(t, space, digest, remove.Task().Link(), nil)
	assertReceiptFailure(t, rcpt, blob.UnknownCauseErrorName)
	s.assertClaimRetained(t, space, digest)
}

func (s *RPCSuite) TestBlobRelease_UnknownCause_WrongCommand() {
	t := s.T()
	spaceSigner := testutil.Bob
	space := spaceSigner.DID()
	digest := s.seedAcceptedBlob(t, space)

	// The linked cause is a valid invocation, but not a /blob/remove task.
	cause := testutil.Must(assert.Equals.Invoke(
		spaceSigner,
		space,
		&assert.EqualsArguments{
			Content: digest,
			Equals:  testutil.RandomCID(t),
		},
		invocation.WithAudience(s.UploadServiceIdentity.DID()),
	))(t)

	rcpt := s.sendRelease(t, space, digest, cause.Task().Link(), []ucan.Invocation{cause})
	assertReceiptFailure(t, rcpt, blob.UnknownCauseErrorName)
	s.assertClaimRetained(t, space, digest)
}

func (s *RPCSuite) TestBlobRelease_InvalidCause_SubjectMismatch() {
	t := s.T()
	space := testutil.Bob.DID()
	digest := s.seedAcceptedBlob(t, space)

	// The remove is rooted at a different space than the one the release
	// names — one space must not be able to drop another's claim.
	remove := s.selfIssuedRemove(t, testutil.Mallory, digest)
	rcpt := s.sendRelease(t, space, digest, remove.Task().Link(), []ucan.Invocation{remove})
	assertReceiptFailure(t, rcpt, blob.InvalidCauseErrorName)
	s.assertClaimRetained(t, space, digest)
}

func (s *RPCSuite) TestBlobRelease_InvalidCause_DigestMismatch() {
	t := s.T()
	spaceSigner := testutil.Bob
	space := spaceSigner.DID()
	digest := s.seedAcceptedBlob(t, space)

	// The remove names a different digest than the release.
	remove := s.selfIssuedRemove(t, spaceSigner, testutil.RandomMultihash(t))
	rcpt := s.sendRelease(t, space, digest, remove.Task().Link(), []ucan.Invocation{remove})
	assertReceiptFailure(t, rcpt, blob.InvalidCauseErrorName)
	s.assertClaimRetained(t, space, digest)
}

func (s *RPCSuite) TestBlobRelease_InvalidCause_Unauthorized() {
	t := s.T()
	space := testutil.Bob.DID()
	digest := s.seedAcceptedBlob(t, space)

	// The remove has the right shape (subject = space, digest matches) but
	// is issued by the upload service with no delegation from the space —
	// the handler's validator step rejects it.
	remove := testutil.Must(blob.Remove.Invoke(
		s.UploadServiceIdentity,
		space,
		&blob.RemoveArguments{Digest: digest},
		invocation.WithAudience(s.UploadServiceIdentity.DID()),
		// intentionally no invocation.WithProofs(...)
	))(t)

	rcpt := s.sendRelease(t, space, digest, remove.Task().Link(), []ucan.Invocation{remove})
	assertReceiptFailure(t, rcpt, blob.InvalidCauseErrorName)
	s.assertClaimRetained(t, space, digest)
}

// A stripe is removed by the link of its record, which names no digest, so a
// release caused by a /stripe/remove carries the record in its metadata under
// the key "record", as DAG-CBOR bytes.

// rsRecord is the record of an RS 2+1 stripe with the given pieces.
func rsRecord(pieces ...multihash.Multihash) stripe.Record {
	rs := &stripe.ReedSolomonStripe{Size: 128, K: 2, CellSize: 64}
	for _, piece := range pieces {
		rs.Pieces = append(rs.Pieces, piece)
	}
	return stripe.Record{RecordUnion: stripe.RecordUnion{ReedSolomon: rs}}
}

// encodeRecord is the record as the release's metadata carries it.
func encodeRecord(t *testing.T, record stripe.Record) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, record.MarshalCBOR(&buf))
	return buf.Bytes()
}

// selfIssuedStripeRemove is the /stripe/remove of record that issuer issues
// over space with no proofs.
func (s *RPCSuite) selfIssuedStripeRemove(t *testing.T, issuer ucan.Issuer, space did.DID, record stripe.Record) ucan.Invocation {
	t.Helper()
	return testutil.Must(stripe.Remove.Invoke(
		issuer,
		space,
		&stripe.RemoveArguments{Stripe: testutil.Must(record.Link())(t)},
		invocation.WithAudience(s.UploadServiceIdentity.DID()),
	))(t)
}

// recordMetadataKey is the release metadata key the node reads a stripe
// record from (libforge's blob.StripeRecordMetadataKey).
const recordMetadataKey = "record"

// sendStripeRelease releases digest from space for the cause remove, with
// sent in the release's metadata under recordMetadataKey (nil sends no
// metadata).
func (s *RPCSuite) sendStripeRelease(t *testing.T, space did.DID, digest multihash.Multihash, remove ucan.Invocation, sent []byte, extraProofs ...ucan.Delegation) ucan.Receipt {
	t.Helper()
	var meta datamodel.Map
	if sent != nil {
		meta = datamodel.Map{recordMetadataKey: sent}
	}
	return s.sendReleaseWithMetadata(t, space, digest, remove.Task().Link(), meta, []ucan.Invocation{remove}, extraProofs...)
}

func (s *RPCSuite) TestBlobRelease_StripeRemove_ReleasesAPieceTheRecordLists() {
	for name, record := range map[string]func(digest multihash.Multihash) stripe.Record{
		"of a Reed-Solomon stripe": func(digest multihash.Multihash) stripe.Record {
			return rsRecord(testutil.RandomMultihash(s.T()), digest, testutil.RandomMultihash(s.T()))
		},
		"of a copies stripe": func(digest multihash.Multihash) stripe.Record {
			return stripe.Record{RecordUnion: stripe.RecordUnion{Copies: &stripe.CopiesStripe{Size: 64, Digest: digest, Copies: 3}}}
		},
	} {
		s.Run(name, func() {
			t := s.T()
			space := testutil.Bob
			digest := s.seedAcceptedBlob(t, space.DID())
			removed := record(digest)
			remove := s.selfIssuedStripeRemove(t, space, space.DID(), removed)

			assertReceiptOK(t, s.sendStripeRelease(t, space.DID(), digest, remove, encodeRecord(t, removed)))

			_, err := s.Acceptances.Get(t.Context(), digest, space.DID())
			require.ErrorIs(t, err, store.ErrNotFound, "acceptance deleted")
			require.Contains(t, s.Pieces.Removed(), digest)
		})
	}
}

func (s *RPCSuite) TestBlobRelease_StripeRemove_ReleasesWhenTheSpaceDelegatedTheRemoval() {
	t := s.T()
	spaceSigner := testutil.Bob
	space := spaceSigner.DID()
	digest := s.seedAcceptedBlob(t, space)
	removed := rsRecord(digest, testutil.RandomMultihash(t), testutil.RandomMultihash(t))

	// The space delegates /stripe/remove to the upload service, which issues
	// the removal on the space's behalf.
	removeDlg := testutil.Must(delegation.Delegate(
		spaceSigner, s.UploadServiceIdentity.DID(), space, stripe.Remove.Command,
	))(t)
	remove := testutil.Must(stripe.Remove.Invoke(
		s.UploadServiceIdentity,
		space,
		&stripe.RemoveArguments{Stripe: testutil.Must(removed.Link())(t)},
		invocation.WithAudience(s.UploadServiceIdentity.DID()),
		invocation.WithProofs(removeDlg.Link()),
	))(t)

	assertReceiptOK(t, s.sendStripeRelease(t, space, digest, remove, encodeRecord(t, removed), removeDlg))

	_, err := s.Acceptances.Get(t.Context(), digest, space)
	require.ErrorIs(t, err, store.ErrNotFound, "acceptance deleted")
	require.Contains(t, s.Pieces.Removed(), digest)
}

func (s *RPCSuite) TestBlobRelease_StripeRemove_InvalidCause() {
	type release struct {
		remove ucan.Invocation
		sent   []byte
	}
	for name, build := range map[string]func(t *testing.T, space ucan.Issuer, digest multihash.Multihash) release{
		// The removal names a stripe, but nothing ties it to the digest.
		"when the release carries no record": func(t *testing.T, space ucan.Issuer, digest multihash.Multihash) release {
			removed := rsRecord(digest, testutil.RandomMultihash(t), testutil.RandomMultihash(t))
			return release{s.selfIssuedStripeRemove(t, space, space.DID(), removed), nil}
		},
		// The bytes under "record" are not a stripe record.
		"when the record does not decode": func(t *testing.T, space ucan.Issuer, digest multihash.Multihash) release {
			removed := rsRecord(digest, testutil.RandomMultihash(t), testutil.RandomMultihash(t))
			return release{s.selfIssuedStripeRemove(t, space, space.DID(), removed), []byte("any-bytes")}
		},
		// A valid record followed by bytes that are not part of it.
		"when the record has trailing bytes": func(t *testing.T, space ucan.Issuer, digest multihash.Multihash) release {
			removed := rsRecord(digest, testutil.RandomMultihash(t), testutil.RandomMultihash(t))
			return release{s.selfIssuedStripeRemove(t, space, space.DID(), removed), append(encodeRecord(t, removed), 0x00)}
		},
		// The record lists the digest but is not the stripe the space removed.
		"when the record is another stripe's": func(t *testing.T, space ucan.Issuer, digest multihash.Multihash) release {
			removed := rsRecord(testutil.RandomMultihash(t), testutil.RandomMultihash(t), testutil.RandomMultihash(t))
			other := rsRecord(digest, testutil.RandomMultihash(t), testutil.RandomMultihash(t))
			return release{s.selfIssuedStripeRemove(t, space, space.DID(), removed), encodeRecord(t, other)}
		},
		// The record is the stripe removed, but the digest is not one of its pieces.
		"when the record does not list the digest": func(t *testing.T, space ucan.Issuer, digest multihash.Multihash) release {
			removed := rsRecord(testutil.RandomMultihash(t), testutil.RandomMultihash(t), testutil.RandomMultihash(t))
			return release{s.selfIssuedStripeRemove(t, space, space.DID(), removed), encodeRecord(t, removed)}
		},
		// Another space removed a stripe listing the digest: one space must
		// not drop another's claim.
		"when the removal is over another space": func(t *testing.T, _ ucan.Issuer, digest multihash.Multihash) release {
			removed := rsRecord(digest, testutil.RandomMultihash(t), testutil.RandomMultihash(t))
			return release{s.selfIssuedStripeRemove(t, testutil.Mallory, testutil.Mallory.DID(), removed), encodeRecord(t, removed)}
		},
		// The removal names the space but carries no delegation from it.
		"when the removal has no proof chain from the space": func(t *testing.T, space ucan.Issuer, digest multihash.Multihash) release {
			removed := rsRecord(digest, testutil.RandomMultihash(t), testutil.RandomMultihash(t))
			return release{s.selfIssuedStripeRemove(t, s.UploadServiceIdentity, space.DID(), removed), encodeRecord(t, removed)}
		},
	} {
		s.Run("fails "+name, func() {
			t := s.T()
			space := testutil.Bob
			digest := s.seedAcceptedBlob(t, space.DID())
			r := build(t, space, digest)

			rcpt := s.sendStripeRelease(t, space.DID(), digest, r.remove, r.sent)

			assertReceiptFailure(t, rcpt, blob.InvalidCauseErrorName)
			s.assertClaimRetained(t, space.DID(), digest)
		})
	}
}
