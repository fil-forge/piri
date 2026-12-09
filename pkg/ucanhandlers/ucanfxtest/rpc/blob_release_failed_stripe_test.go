package rpc_test

import (
	"testing"
	"time"

	"github.com/fil-forge/libforge/commands/blob"
	"github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/testutil"
	"github.com/fil-forge/ucantone/did"
	edm "github.com/fil-forge/ucantone/errors/datamodel"
	"github.com/fil-forge/ucantone/execution"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/command"
	"github.com/fil-forge/ucantone/ucan/delegation"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/fil-forge/ucantone/ucan/receipt"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
)

// A stripe that failed after this node accepted its piece was never stored,
// so the space has no removal to issue. The release names the failed
// /stripe/accept task as its cause, and the request carries that invocation,
// its failure receipt and the space's /stripe/add. The task names the
// /blob/accept of each slot, and the node releases only a claim one of them
// made, for a put into an allocation made for that /stripe/add.

var stripeAccept = command.MustParse("/stripe/accept")

// stripeAcceptOf is the /stripe/accept that issuer issues to itself for a
// stripe in space whose slots are accepted by the tasks accepts.
func stripeAcceptOf(t *testing.T, issuer ucan.Issuer, space did.DID, accepts []cid.Cid, options ...invocation.Option) ucan.Invocation {
	t.Helper()
	promises := make([]any, 0, len(accepts))
	for _, task := range accepts {
		promises = append(promises, map[string]any{promise.AwaitOKTag: task})
	}
	return testutil.Must(invocation.InvokeMap(issuer, issuer.DID(), stripeAccept,
		map[string]any{"space": space.String(), "_accept": promises},
		append([]invocation.Option{invocation.WithAudience(issuer.DID()), invocation.WithNoNonce()}, options...)...,
	))(t)
}

// failureOf is the receipt executor issues for a task that failed.
func failureOf(t *testing.T, executor ucan.Issuer, task ucan.Invocation) ucan.Receipt {
	t.Helper()
	return testutil.Must(receipt.IssueErr(executor, task.Task().Link(),
		&edm.ErrorModel{ErrorName: "PieceNotAccepted", Message: "a storage node did not accept its piece"}))(t)
}

// stripeAddOf is the /stripe/add that issuer issues over space.
func stripeAddOf(t *testing.T, issuer ucan.Issuer, space did.DID, options ...invocation.Option) ucan.Invocation {
	t.Helper()
	return testutil.Must(stripe.Add.Invoke(issuer, space,
		&stripe.AddArguments{Scheme: stripe.Copies(3), Size: 64, DigestCode: multihash.SHA2_256},
		options...,
	))(t)
}

// stripePiece is a piece this node accepted for a stripe a space added.
type stripePiece struct {
	space  did.DID
	digest multihash.Multihash
	// add is the space's /stripe/add, the cause of the piece's allocation.
	add ucan.Invocation
	// accept is the /blob/accept task that made the node's claim.
	accept cid.Cid
}

// seedStripePiece allocates a piece without a digest for add, uploads it and
// accepts it, as the upload service does for a slot of a stripe.
func (s *RPCSuite) seedStripePiece(t *testing.T, space did.DID, add ucan.Invocation) stripePiece {
	t.Helper()
	return s.seedStripePieceOf(t, space, add, testutil.RandomBytes(t, 64))
}

// seedStripePieceOf is seedStripePiece for a piece with the bytes data.
func (s *RPCSuite) seedStripePieceOf(t *testing.T, space did.DID, add ucan.Invocation, data []byte) stripePiece {
	t.Helper()
	b := s.allocateUnhashedFor(t, space, data, add.Task().Link())
	s.upload(t, b)
	accept, rcpt := s.accept(t, b, []ucan.Invocation{b.put}, []ucan.Receipt{putReceipt(t, b, b.putter, b.digest)})
	assertReceiptOK(t, rcpt)
	return stripePiece{space: space, digest: b.digest, add: add, accept: accept.Task().Link()}
}

// forger signs with its own key and says it is another party.
type forger struct {
	ucan.Issuer
	as did.DID
}

func (f forger) DID() did.DID { return f.as }

// failedStripeRequest is what a release for a stripe that failed carries
// beside the release: the /stripe/accept that is its cause, the receipts, and
// any /stripe/add with the delegations that prove it.
type failedStripeRequest struct {
	cause    ucan.Invocation
	receipts []ucan.Receipt
	adds     []ucan.Invocation
	proofs   []ucan.Delegation
}

// sendFailedStripeRelease releases digest from space for r.cause.
func (s *RPCSuite) sendFailedStripeRelease(t *testing.T, space did.DID, digest multihash.Multihash, r failedStripeRequest) ucan.Receipt {
	t.Helper()
	service := s.ServiceID.DID()
	proof := testutil.Must(delegation.Delegate(
		s.ServiceID, s.UploadServiceIdentity.DID(), service, blob.Release.Command,
	))(t)
	release := testutil.Must(blob.Release.Invoke(
		s.UploadServiceIdentity,
		service,
		&blob.ReleaseArguments{Space: space, Digest: digest, Cause: r.cause.Task().Link()},
		invocation.WithAudience(service),
		invocation.WithProofs(proof.Link()),
	))(t)
	resp, err := s.RPCClient(t).Execute(execution.NewRequest(t.Context(), release,
		execution.WithDelegations(append([]ucan.Delegation{proof}, r.proofs...)...),
		execution.WithInvocations(append([]ucan.Invocation{r.cause}, r.adds...)...),
		execution.WithReceipts(r.receipts...),
	))
	require.NoError(t, err)
	return resp.Receipt()
}

func (s *RPCSuite) TestBlobRelease_FailedStripe_ReleasesThePieceAcceptedForIt() {
	for name, issue := range map[string]func(t *testing.T) (ucan.Invocation, []ucan.Delegation){
		"added by the space": func(t *testing.T) (ucan.Invocation, []ucan.Delegation) {
			return stripeAddOf(t, testutil.Bob, testutil.Bob.DID()), nil
		},
		// The add was sent an hour ago, and its stripe has only now failed.
		"added by an agent of the space, some time ago": func(t *testing.T) (ucan.Invocation, []ucan.Delegation) {
			proof := testutil.Must(delegation.Delegate(testutil.Bob, testutil.Alice.DID(), testutil.Bob.DID(), stripe.Add.Command))(t)
			add := stripeAddOf(t, testutil.Alice, testutil.Bob.DID(), invocation.WithProofs(proof.Link()),
				invocation.WithExpiration(ucan.UnixTimestamp(time.Now().Add(-time.Hour).Unix())))
			return add, []ucan.Delegation{proof}
		},
	} {
		s.Run(name, func() {
			t := s.T()
			space := testutil.Bob.DID()
			add, proofs := issue(t)
			piece := s.seedStripePiece(t, space, add)
			// The stripe has three slots, and this node accepted one of them.
			// The task was issued when the stripe was added, and has expired.
			cause := stripeAcceptOf(t, s.UploadServiceIdentity, space,
				[]cid.Cid{testutil.RandomCID(t), piece.accept, testutil.RandomCID(t)},
				invocation.WithExpiration(ucan.UnixTimestamp(time.Now().Add(-time.Hour).Unix())))

			rcpt := s.sendFailedStripeRelease(t, space, piece.digest, failedStripeRequest{
				cause:    cause,
				receipts: []ucan.Receipt{failureOf(t, s.UploadServiceIdentity, cause)},
				adds:     []ucan.Invocation{add},
				proofs:   proofs,
			})

			assertReceiptOK(t, rcpt)
			_, err := s.Acceptances.Get(t.Context(), piece.digest, space)
			require.Error(t, err, "acceptance released")
			require.Contains(t, s.Pieces.Removed(), piece.digest)
		})
	}
}

func (s *RPCSuite) TestBlobRelease_FailedStripe_LeavesABlobTheSpaceHasNotAccepted() {
	t := s.T()
	space := testutil.Bob.DID()
	data := testutil.RandomBytes(t, 64)
	digest := testutil.Must(multihash.Sum(data, multihash.SHA2_256, -1))(t)
	s.allocate(t, space, digest, uint64(len(data)))
	add := stripeAddOf(t, testutil.Bob, space)
	cause := stripeAcceptOf(t, s.UploadServiceIdentity, space, []cid.Cid{testutil.RandomCID(t)})

	rcpt := s.sendFailedStripeRelease(t, space, digest, failedStripeRequest{
		cause:    cause,
		receipts: []ucan.Receipt{failureOf(t, s.UploadServiceIdentity, cause)},
		adds:     []ucan.Invocation{add},
	})

	assertReceiptOK(t, rcpt)
	spaces, err := s.Allocations.ListSpaces(t.Context(), digest)
	require.NoError(t, err)
	require.Equal(t, []did.DID{space}, spaces, "an allocation that was not accepted is a reject's to drop")
	require.NotContains(t, s.Pieces.Removed(), digest)
}

// The upload service names the accept of an ordinary blob as a slot of a
// stripe, and signs a failure for it. The blob was not allocated for the
// space's /stripe/add, so its claim stays.
func (s *RPCSuite) TestBlobRelease_FailedStripe_LeavesABlobNotAllocatedForTheStripe() {
	t := s.T()
	space := testutil.Bob.DID()
	b := s.allocateUnhashed(t, space, testutil.RandomBytes(t, 64))
	s.upload(t, b)
	accept, accepted := s.accept(t, b, []ucan.Invocation{b.put}, []ucan.Receipt{putReceipt(t, b, b.putter, b.digest)})
	assertReceiptOK(t, accepted)
	cause := stripeAcceptOf(t, s.UploadServiceIdentity, space, []cid.Cid{accept.Task().Link()})

	rcpt := s.sendFailedStripeRelease(t, space, b.digest, failedStripeRequest{
		cause:    cause,
		receipts: []ucan.Receipt{failureOf(t, s.UploadServiceIdentity, cause)},
		adds:     []ucan.Invocation{stripeAddOf(t, testutil.Bob, space)},
	})

	assertReceiptFailure(t, rcpt, blob.InvalidCauseErrorName)
	s.assertClaimRetained(t, space, b.digest)
}

// Two stripes of a space can share a piece, and both are put to this node.
// The space has one allocation for the content, which is the one last
// accepted, so the stripe that was accepted last and failed releases it.
func (s *RPCSuite) TestBlobRelease_FailedStripe_ReleasesAPieceAnotherStripePutFirst() {
	t := s.T()
	space := testutil.Bob.DID()
	data := testutil.RandomBytes(t, 64)
	s.seedStripePieceOf(t, space, stripeAddOf(t, testutil.Bob, space), data)
	piece := s.seedStripePieceOf(t, space, stripeAddOf(t, testutil.Bob, space), data)

	cause := stripeAcceptOf(t, s.UploadServiceIdentity, space, []cid.Cid{piece.accept})
	rcpt := s.sendFailedStripeRelease(t, space, piece.digest, failedStripeRequest{
		cause:    cause,
		receipts: []ucan.Receipt{failureOf(t, s.UploadServiceIdentity, cause)},
		adds:     []ucan.Invocation{piece.add},
	})

	assertReceiptOK(t, rcpt)
	_, err := s.Acceptances.Get(t.Context(), piece.digest, space)
	require.Error(t, err, "acceptance released")
}

func (s *RPCSuite) TestBlobRelease_FailedStripe_InvalidCause() {
	upload := s.UploadServiceIdentity
	// whole is a request that would release the piece.
	whole := func(t *testing.T, piece stripePiece) failedStripeRequest {
		cause := stripeAcceptOf(t, upload, piece.space, []cid.Cid{piece.accept})
		return failedStripeRequest{
			cause:    cause,
			receipts: []ucan.Receipt{failureOf(t, upload, cause)},
			adds:     []ucan.Invocation{piece.add},
		}
	}
	for name, build := range map[string]func(t *testing.T, piece stripePiece) failedStripeRequest{
		// Nothing says how the stripe ended.
		"when the request holds no receipt of the task": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.receipts = nil
			return r
		},
		// The stripe was stored: its pieces are removed by the space.
		"when the task succeeded": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.receipts = []ucan.Receipt{testutil.Must(receipt.IssueOK(upload, r.cause.Task().Link(), &blob.ReleaseOK{}))(t)}
			return r
		},
		// Someone other than the upload service says the stripe failed.
		"when the receipt is issued by another party": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.receipts = []ucan.Receipt{failureOf(t, testutil.Mallory, r.cause)}
			return r
		},
		// The receipt names the upload service and is signed by someone else.
		"when the receipt's signature is not its issuer's": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.receipts = []ucan.Receipt{failureOf(t, forger{testutil.Mallory, upload.DID()}, r.cause)}
			return r
		},
		// The task names the upload service and is signed by someone else.
		"when the task's signature is not its issuer's": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.cause = stripeAcceptOf(t, forger{testutil.Mallory, upload.DID()}, piece.space, []cid.Cid{piece.accept})
			r.receipts = []ucan.Receipt{failureOf(t, upload, r.cause)}
			return r
		},
		// The task is not the upload service's own.
		"when the task is issued by another party": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.cause = stripeAcceptOf(t, testutil.Mallory, piece.space, []cid.Cid{piece.accept})
			r.receipts = []ucan.Receipt{failureOf(t, testutil.Mallory, r.cause)}
			return r
		},
		// A stripe that failed in one space must not drop another's claim.
		"when the stripe is in another space": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.cause = stripeAcceptOf(t, upload, testutil.Mallory.DID(), []cid.Cid{piece.accept})
			r.receipts = []ucan.Receipt{failureOf(t, upload, r.cause)}
			return r
		},
		// The claim was made for another stripe.
		"when the task does not name the accept that made the claim": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.cause = stripeAcceptOf(t, upload, piece.space, []cid.Cid{testutil.RandomCID(t), testutil.RandomCID(t)})
			r.receipts = []ucan.Receipt{failureOf(t, upload, r.cause)}
			return r
		},
		"when the task names no accept": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.cause = stripeAcceptOf(t, upload, piece.space, nil)
			r.receipts = []ucan.Receipt{failureOf(t, upload, r.cause)}
			return r
		},
		// Nothing shows that the space asked for the stripe.
		"when the request holds no stripe add": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.adds = nil
			return r
		},
		// The space added a stripe, and the piece was allocated for another.
		"when the piece was allocated for another stripe add": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.adds = []ucan.Invocation{stripeAddOf(t, testutil.Bob, piece.space)}
			return r
		},
		"when the stripe add is over another space": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.adds = []ucan.Invocation{stripeAddOf(t, testutil.Mallory, testutil.Mallory.DID())}
			return r
		},
		"when the request holds two stripe adds": func(t *testing.T, piece stripePiece) failedStripeRequest {
			r := whole(t, piece)
			r.adds = append(r.adds, stripeAddOf(t, testutil.Bob, piece.space))
			return r
		},
	} {
		s.Run("fails "+name, func() {
			t := s.T()
			space := testutil.Bob.DID()
			piece := s.seedStripePiece(t, space, stripeAddOf(t, testutil.Bob, space))

			rcpt := s.sendFailedStripeRelease(t, space, piece.digest, build(t, piece))

			assertReceiptFailure(t, rcpt, blob.InvalidCauseErrorName)
			s.assertClaimRetained(t, space, piece.digest)
		})
	}
}

// The stripe add names the space and carries no delegation from it: the
// allocation was made for a task the space never authorized.
func (s *RPCSuite) TestBlobRelease_FailedStripe_InvalidCause_UnauthorizedAdd() {
	t := s.T()
	space := testutil.Bob.DID()
	piece := s.seedStripePiece(t, space, stripeAddOf(t, testutil.Mallory, space))
	cause := stripeAcceptOf(t, s.UploadServiceIdentity, space, []cid.Cid{piece.accept})

	rcpt := s.sendFailedStripeRelease(t, space, piece.digest, failedStripeRequest{
		cause:    cause,
		receipts: []ucan.Receipt{failureOf(t, s.UploadServiceIdentity, cause)},
		adds:     []ucan.Invocation{piece.add},
	})

	assertReceiptFailure(t, rcpt, blob.InvalidCauseErrorName)
	s.assertClaimRetained(t, space, piece.digest)
}
