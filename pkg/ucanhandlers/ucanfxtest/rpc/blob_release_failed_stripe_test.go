package rpc_test

import (
	"testing"
	"time"

	"github.com/fil-forge/libforge/commands/blob"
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
// /stripe/accept task as its cause, and the request carries that invocation
// and its failure receipt. The task names the /blob/accept of each slot, and
// the node releases only a claim one of them made.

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

// acceptOf is the /blob/accept task that made the space's claim on digest.
func (s *RPCSuite) acceptOf(t *testing.T, space did.DID, digest multihash.Multihash) cid.Cid {
	t.Helper()
	acc, err := s.Acceptances.Get(t.Context(), digest, space)
	require.NoError(t, err)
	return acc.Cause
}

// sendFailedStripeRelease releases digest from space for the cause, a
// /stripe/accept, with the receipts given in the request.
func (s *RPCSuite) sendFailedStripeRelease(t *testing.T, space did.DID, digest multihash.Multihash, cause ucan.Invocation, receipts ...ucan.Receipt) ucan.Receipt {
	t.Helper()
	service := s.ServiceID.DID()
	proof := testutil.Must(delegation.Delegate(
		s.ServiceID, s.UploadServiceIdentity.DID(), service, blob.Release.Command,
	))(t)
	release := testutil.Must(blob.Release.Invoke(
		s.UploadServiceIdentity,
		service,
		&blob.ReleaseArguments{Space: space, Digest: digest, Cause: cause.Task().Link()},
		invocation.WithAudience(service),
		invocation.WithProofs(proof.Link()),
	))(t)
	resp, err := s.RPCClient(t).Execute(execution.NewRequest(t.Context(), release,
		execution.WithDelegations(proof),
		execution.WithInvocations(cause),
		execution.WithReceipts(receipts...),
	))
	require.NoError(t, err)
	return resp.Receipt()
}

func (s *RPCSuite) TestBlobRelease_FailedStripe_ReleasesThePieceAcceptedForIt() {
	t := s.T()
	space := testutil.Bob.DID()
	digest := s.seedAcceptedBlob(t, space)
	// The stripe has three slots, and this node accepted one of them. The
	// task was issued when the stripe was added, and has since expired.
	cause := stripeAcceptOf(t, s.UploadServiceIdentity, space,
		[]cid.Cid{testutil.RandomCID(t), s.acceptOf(t, space, digest), testutil.RandomCID(t)},
		invocation.WithExpiration(ucan.UnixTimestamp(time.Now().Add(-time.Hour).Unix())))

	rcpt := s.sendFailedStripeRelease(t, space, digest, cause, failureOf(t, s.UploadServiceIdentity, cause))

	assertReceiptOK(t, rcpt)
	_, err := s.Acceptances.Get(t.Context(), digest, space)
	require.Error(t, err, "acceptance released")
	require.Contains(t, s.Pieces.Removed(), digest)
}

func (s *RPCSuite) TestBlobRelease_FailedStripe_LeavesABlobTheSpaceHasNotAccepted() {
	t := s.T()
	space := testutil.Bob.DID()
	data := testutil.RandomBytes(t, 64)
	digest := testutil.Must(multihash.Sum(data, multihash.SHA2_256, -1))(t)
	s.allocate(t, space, digest, uint64(len(data)))
	cause := stripeAcceptOf(t, s.UploadServiceIdentity, space, []cid.Cid{testutil.RandomCID(t)})

	rcpt := s.sendFailedStripeRelease(t, space, digest, cause, failureOf(t, s.UploadServiceIdentity, cause))

	assertReceiptOK(t, rcpt)
	spaces, err := s.Allocations.ListSpaces(t.Context(), digest)
	require.NoError(t, err)
	require.Equal(t, []did.DID{space}, spaces, "an allocation that was not accepted is a reject's to drop")
	require.NotContains(t, s.Pieces.Removed(), digest)
}

func (s *RPCSuite) TestBlobRelease_FailedStripe_InvalidCause() {
	type request struct {
		cause    ucan.Invocation
		receipts []ucan.Receipt
	}
	upload := s.UploadServiceIdentity
	for name, build := range map[string]func(t *testing.T, space did.DID, accept cid.Cid) request{
		// Nothing says how the stripe ended.
		"when the request holds no receipt of the task": func(t *testing.T, space did.DID, accept cid.Cid) request {
			return request{cause: stripeAcceptOf(t, upload, space, []cid.Cid{accept})}
		},
		// The stripe was stored: its pieces are removed by the space.
		"when the task succeeded": func(t *testing.T, space did.DID, accept cid.Cid) request {
			cause := stripeAcceptOf(t, upload, space, []cid.Cid{accept})
			ok := testutil.Must(receipt.IssueOK(upload, cause.Task().Link(), &blob.ReleaseOK{}))(t)
			return request{cause, []ucan.Receipt{ok}}
		},
		// Someone other than the upload service says the stripe failed.
		"when the receipt is issued by another party": func(t *testing.T, space did.DID, accept cid.Cid) request {
			cause := stripeAcceptOf(t, upload, space, []cid.Cid{accept})
			return request{cause, []ucan.Receipt{failureOf(t, testutil.Mallory, cause)}}
		},
		// The task is not the upload service's own.
		"when the task is issued by another party": func(t *testing.T, space did.DID, accept cid.Cid) request {
			cause := stripeAcceptOf(t, testutil.Mallory, space, []cid.Cid{accept})
			return request{cause, []ucan.Receipt{failureOf(t, testutil.Mallory, cause)}}
		},
		// A stripe that failed in one space must not drop another's claim.
		"when the stripe is in another space": func(t *testing.T, _ did.DID, accept cid.Cid) request {
			cause := stripeAcceptOf(t, upload, testutil.Mallory.DID(), []cid.Cid{accept})
			return request{cause, []ucan.Receipt{failureOf(t, upload, cause)}}
		},
		// The claim was made for something else: a blob, or another stripe.
		"when the task does not name the accept that made the claim": func(t *testing.T, space did.DID, _ cid.Cid) request {
			cause := stripeAcceptOf(t, upload, space, []cid.Cid{testutil.RandomCID(t), testutil.RandomCID(t)})
			return request{cause, []ucan.Receipt{failureOf(t, upload, cause)}}
		},
		"when the task names no accept": func(t *testing.T, space did.DID, _ cid.Cid) request {
			cause := stripeAcceptOf(t, upload, space, nil)
			return request{cause, []ucan.Receipt{failureOf(t, upload, cause)}}
		},
	} {
		s.Run("fails "+name, func() {
			t := s.T()
			space := testutil.Bob.DID()
			digest := s.seedAcceptedBlob(t, space)
			r := build(t, space, s.acceptOf(t, space, digest))

			rcpt := s.sendFailedStripeRelease(t, space, digest, r.cause, r.receipts...)

			assertReceiptFailure(t, rcpt, blob.InvalidCauseErrorName)
			s.assertClaimRetained(t, space, digest)
		})
	}
}
