package blob

import (
	"bytes"
	"context"
	"fmt"

	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.uber.org/fx"

	"github.com/fil-forge/libforge/commands/blob"
	"github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/digestutil"
	"github.com/fil-forge/libforge/identity"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/server"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/validator"

	pdptypes "github.com/fil-forge/piri/pkg/pdp/types"
	"github.com/fil-forge/piri/pkg/service/publisher"
	"github.com/fil-forge/piri/pkg/store"
	"github.com/fil-forge/piri/pkg/store/acceptancestore"
	"github.com/fil-forge/piri/pkg/store/acceptancestore/acceptance"
	"github.com/fil-forge/piri/pkg/store/allocationstore"
	"github.com/fil-forge/piri/pkg/store/allocationstore/allocation"
	"github.com/fil-forge/piri/pkg/store/invocationstore"
)

// ReleaseDeps is the dependency set populated by fx for the Release handler.
type ReleaseDeps struct {
	fx.In
	ID          identity.Identity
	Resolver    did.Resolver
	Allocations AllocationRemover
	Acceptances AcceptanceRemover
	ClaimStore  invocationstore.InvocationStore
	Adverts     publisher.Withdrawer
	Pieces      PieceRemover
	// Tx runs the release's writes as one transaction.
	Tx store.Transactor
}

// AllocationRemover is the slice of allocationstore.AllocationStore the
// Remove handler depends on.
type AllocationRemover interface {
	Lock(ctx context.Context, digest multihash.Multihash, space did.DID) error
	Delete(ctx context.Context, digest multihash.Multihash, space did.DID) error
	ListSpaces(ctx context.Context, digest multihash.Multihash) ([]did.DID, error)
	GetByTask(ctx context.Context, link cid.Cid) (allocation.Allocation, error)
	ReleaseByTask(ctx context.Context, link cid.Cid) (bool, error)
}

// AcceptanceRemover is the slice of acceptancestore.AcceptanceStore the
// Remove handler depends on.
type AcceptanceRemover interface {
	Get(ctx context.Context, digest multihash.Multihash, space did.DID) (acceptance.Acceptance, error)
	Delete(ctx context.Context, digest multihash.Multihash, space did.DID) error
	ListSpaces(ctx context.Context, digest multihash.Multihash) ([]did.DID, error)
}

// PieceRemover is the slice of the PDP piece-remover API the Release handler
// depends on.
type PieceRemover interface {
	RemovePiece(ctx context.Context, blob multihash.Multihash) error
}

var (
	_ AllocationRemover = (allocationstore.AllocationStore)(nil)
	_ AcceptanceRemover = (acceptancestore.AcceptanceStore)(nil)
	_ PieceRemover      = (pdptypes.PieceRemoverAPI)(nil)
)

func NewBlobReleaseHandler(deps ReleaseDeps) server.Route {
	return blob.Release.Route(func(req *binding.Request[*blob.ReleaseArguments], rsp *binding.Response[*blob.ReleaseOK]) error {
		args := req.Task().Arguments()

		// The route's middleware has already required an invocation subjected to
		// this provider and issued by someone it delegated to (pkg/ucanhandlers).

		// The release must be caused by a /blob/remove or /stripe/remove
		// invocation rooted at the space — the node verifies it rather than
		// trusting the upload service's word that the space asked for removal.
		if err := validateReleaseCause(req.Context(), deps.Resolver, req, args); err != nil {
			return rsp.SetFailure(err)
		}

		if err := Release(req.Context(), deps, &ReleaseRequest{
			Space:  args.Space,
			Digest: args.Digest,
		}); err != nil {
			return err
		}

		return rsp.SetSuccess(&blob.ReleaseOK{})
	})
}

// validateReleaseCause resolves the release's cause, the removal task linked
// by args.Cause, from the request container and verifies it justifies the
// release. It must have args.Space as its subject, carry a valid proof chain
// rooted at the space, and cover args.Digest: a /blob/remove names the digest,
// and a /stripe/remove names a stripe whose record, in the release's
// metadata, lists it. An envelope missing from the container or a task of
// another command fails with UnknownCause; every other failure is
// InvalidCause.
func validateReleaseCause(
	ctx context.Context,
	resolver did.Resolver,
	req *binding.Request[*blob.ReleaseArguments],
	args *blob.ReleaseArguments,
) error {
	// args.Cause links the removal task, so match on the task link, not the
	// invocation envelope link.
	var cause ucan.Invocation
	for _, inv := range req.Metadata().Invocations() {
		if inv.Task().Link() == args.Cause {
			cause = inv
			break
		}
	}
	if cause == nil {
		return blob.ErrUnknownCause
	}

	switch cause.Command() {
	case blob.Remove.Command:
		var removeArgs blob.RemoveArguments
		if err := removeArgs.UnmarshalCBOR(bytes.NewReader(cause.ArgumentsBytes())); err != nil {
			return errors.New(
				blob.InvalidCauseErrorName,
				"decoding %s args: %s", blob.Remove.Command, err,
			)
		}
		if !bytes.Equal(removeArgs.Digest, args.Digest) {
			return errors.New(
				blob.InvalidCauseErrorName,
				"cause digest %s is not %s",
				digestutil.Format(removeArgs.Digest), digestutil.Format(args.Digest),
			)
		}
	case stripe.Remove.Command:
		if err := checkStripeRecord(req.Invocation().MetadataBytes(), cause, args.Digest); err != nil {
			return errors.New(blob.InvalidCauseErrorName, "%s", err)
		}
	default:
		return blob.ErrUnknownCause
	}

	if cause.Task().Subject() != args.Space {
		return errors.New(
			blob.InvalidCauseErrorName,
			"cause subject %s is not space %s", cause.Task().Subject(), args.Space,
		)
	}

	// Re-validate the cause as a standalone UCAN invocation: signature,
	// time bounds, and a proof chain rooted at the space. Proof envelopes
	// ride in the request container alongside the cause.
	if err := validator.ValidateInvocation(ctx, cause,
		validator.WithProofResolver(validator.ProofsFromContainer(req.Metadata())),
		validator.WithDIDResolver(resolver),
	); err != nil {
		return errors.New(
			blob.InvalidCauseErrorName,
			"cause not authorized: %s", err,
		)
	}
	return nil
}

// stripeRecordMetadataKey is the release metadata key holding the record of
// the stripe a /stripe/remove cause removes.
// shortcut: duplicates libforge's blob.StripeRecordMetadataKey, which the
// libforge pin predates; use it once the pin reaches a libforge main with
// libforge#113.
const stripeRecordMetadataKey = "record"

// checkStripeRecord ties a /stripe/remove cause to the release's digest. The
// removal names only the link of the stripe's record, so the release carries
// the record in its metadata. The upload service that sent it is not trusted:
// the record must be the one whose link the space signed, and list the digest
// as one of its pieces.
func checkStripeRecord(meta []byte, cause ucan.Invocation, digest multihash.Multihash) error {
	var removeArgs stripe.RemoveArguments
	if err := removeArgs.UnmarshalCBOR(bytes.NewReader(cause.ArgumentsBytes())); err != nil {
		return fmt.Errorf("decoding %s args: %w", stripe.Remove.Command, err)
	}
	fields := datamodel.Map{}
	if len(meta) > 0 {
		if err := fields.UnmarshalCBOR(bytes.NewReader(meta)); err != nil {
			return fmt.Errorf("decoding release metadata: %w", err)
		}
	}
	raw, ok := fields[stripeRecordMetadataKey].([]byte)
	if !ok {
		return fmt.Errorf("release metadata holds no stripe record")
	}
	var record stripe.Record
	r := bytes.NewReader(raw)
	if err := record.UnmarshalCBOR(r); err != nil {
		return fmt.Errorf("decoding stripe record: %w", err)
	}
	if r.Len() > 0 {
		return fmt.Errorf("stripe record is followed by %d more bytes", r.Len())
	}
	link, err := record.Link()
	if err != nil {
		return fmt.Errorf("linking stripe record: %w", err)
	}
	if link != removeArgs.Stripe {
		return fmt.Errorf("record %s is not the stripe removed, %s", link, removeArgs.Stripe)
	}
	var pieces [][]byte
	switch {
	case record.ReedSolomon != nil:
		pieces = record.ReedSolomon.Pieces
	case record.Copies != nil:
		pieces = [][]byte{record.Copies.Digest}
	}
	for _, piece := range pieces {
		if bytes.Equal(piece, digest) {
			return nil
		}
	}
	return fmt.Errorf("stripe %s has no piece %s", link, digestutil.Format(digest))
}

type ReleaseRequest struct {
	Space  did.DID
	Digest multihash.Multihash
}

// Release releases a space's claim on an accepted blob: it deletes the
// space's allocation, acceptance, and location claim for the digest, and —
// when no space holds a claim on the digest afterward — queues the bytes
// for release via the PDP piece remover. Physical deletion is always
// asynchronous: the removal machinery re-verifies zero claims and retires
// proven pieces on-chain before deleting. Idempotent: removing an unknown
// blob or an already-released claim succeeds.
func Release(ctx context.Context, deps ReleaseDeps, req *ReleaseRequest) (err error) {
	ctx, span := tracer.Start(ctx, "blob.release")
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	log := log.With("blob", digestutil.Format(req.Digest))
	log.Infof("%s space: %s", blob.Release.Command, req.Space)
	span.SetAttributes(
		attribute.Stringer("space.did", req.Space),
		attribute.Stringer("blob.digest", req.Digest),
	)

	// The release commits as a unit: the location claim and its queued
	// advertisement, the allocation, the acceptance and the request to
	// release the bytes. The space's allocation of the blob is locked first,
	// as an accept locks it, so a release and an accept of the blob in the
	// space run one after the other.
	return deps.Tx.Run(ctx, func(ctx context.Context) error {
		if err := deps.Allocations.Lock(ctx, req.Digest, req.Space); err != nil {
			log.Errorw("locking allocation", "error", err)
			return fmt.Errorf("locking allocation: %w", err)
		}
		acc, err := deps.Acceptances.Get(ctx, req.Digest, req.Space)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			log.Errorw("getting acceptance", "error", err)
			return fmt.Errorf("getting acceptance: %w", err)
		}
		accepted := err == nil
		if accepted && acc.Site.Defined() {
			// The claim's advertisement may still be queued rather than
			// published; a location for a released blob must not go out.
			// The withdrawal waits for any batch mid-publish, and a batch
			// loading its rows waits for this release to commit.
			if err := deps.Adverts.Withdraw(ctx, acc.Site); err != nil {
				log.Errorw("withdrawing location advertisement", "error", err)
				return fmt.Errorf("withdrawing location advertisement: %w", err)
			}
			if err := deps.ClaimStore.Delete(ctx, acc.Site); err != nil {
				log.Errorw("deleting location claim", "error", err)
				return fmt.Errorf("deleting location claim: %w", err)
			}
		}

		// Releasing the allocation the acceptance accepted, rather than
		// whatever is the space's allocation now, leaves a later allocation
		// of the same content alone and hands the claim to another upload of
		// it the space has not accepted yet.
		if accepted && acc.Allocation != nil {
			if _, err := deps.Allocations.ReleaseByTask(ctx, *acc.Allocation); err != nil {
				log.Errorw("releasing allocation", "error", err)
				return fmt.Errorf("releasing allocation: %w", err)
			}
		} else if err := deps.Allocations.Delete(ctx, req.Digest, req.Space); err != nil {
			log.Errorw("deleting allocation", "error", err)
			return fmt.Errorf("deleting allocation: %w", err)
		}
		if err := deps.Acceptances.Delete(ctx, req.Digest, req.Space); err != nil {
			log.Errorw("deleting acceptance", "error", err)
			return fmt.Errorf("deleting acceptance: %w", err)
		}

		// Physical deletion is gated on zero claims across all spaces, in
		// both stores: a live allocation means an upload may still be in
		// flight.
		acceptSpaces, err := deps.Acceptances.ListSpaces(ctx, req.Digest)
		if err != nil {
			log.Errorw("listing acceptance spaces", "error", err)
			return fmt.Errorf("listing acceptance spaces: %w", err)
		}
		allocSpaces, err := deps.Allocations.ListSpaces(ctx, req.Digest)
		if err != nil {
			log.Errorw("listing allocation spaces", "error", err)
			return fmt.Errorf("listing allocation spaces: %w", err)
		}
		if len(acceptSpaces) > 0 || len(allocSpaces) > 0 {
			log.Infow("blob still claimed, retaining bytes",
				"acceptances", len(acceptSpaces), "allocations", len(allocSpaces))
			return nil
		}

		if err := deps.Pieces.RemovePiece(ctx, req.Digest); err != nil {
			log.Errorw("removing piece", "error", err)
			return fmt.Errorf("removing piece: %w", err)
		}
		return nil
	})
}
