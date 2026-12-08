package blob

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"slices"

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
	"github.com/fil-forge/ucantone/ucan/command"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/promise"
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
		// invocation rooted at the space, or by the failed /stripe/accept of
		// the stripe the claim was made for. The node verifies it rather
		// than trusting the upload service's word that the claim is to go.
		acceptedBy, err := validateReleaseCause(req.Context(), deps.Resolver, req, args)
		if err != nil {
			return rsp.SetFailure(err)
		}

		if err := Release(req.Context(), deps, &ReleaseRequest{
			Space:      args.Space,
			Digest:     args.Digest,
			AcceptedBy: acceptedBy,
		}); err != nil {
			var named errors.Named
			if errors.As(err, &named) {
				return rsp.SetFailure(named)
			}
			return err
		}

		return rsp.SetSuccess(&blob.ReleaseOK{})
	})
}

// validateReleaseCause resolves the release's cause, the task linked by
// args.Cause, from the request container and verifies it justifies the
// release.
//
// A removal must have args.Space as its subject, carry a valid proof chain
// rooted at the space, and cover args.Digest: a /blob/remove names the digest,
// and a /stripe/remove names a stripe whose record, in the release's
// metadata, lists it.
//
// A /stripe/accept must have failed, as [validateFailedStripe] checks. It
// justifies releasing only a claim one of the /blob/accept tasks it names
// made, and those are returned for [Release] to check against the claim.
//
// An envelope missing from the container or a task of another command fails
// with UnknownCause; every other failure is InvalidCause.
func validateReleaseCause(
	ctx context.Context,
	resolver did.Resolver,
	req *binding.Request[*blob.ReleaseArguments],
	args *blob.ReleaseArguments,
) ([]cid.Cid, error) {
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
		return nil, blob.ErrUnknownCause
	}

	switch cause.Command() {
	case blob.Remove.Command:
		var removeArgs blob.RemoveArguments
		if err := removeArgs.UnmarshalCBOR(bytes.NewReader(cause.ArgumentsBytes())); err != nil {
			return nil, errors.New(
				blob.InvalidCauseErrorName,
				"decoding %s args: %s", blob.Remove.Command, err,
			)
		}
		if !bytes.Equal(removeArgs.Digest, args.Digest) {
			return nil, errors.New(
				blob.InvalidCauseErrorName,
				"cause digest %s is not %s",
				digestutil.Format(removeArgs.Digest), digestutil.Format(args.Digest),
			)
		}
	case stripeAcceptCommand:
		acceptedBy, err := validateFailedStripe(ctx, resolver, req, cause, args)
		if err != nil {
			return nil, errors.New(blob.InvalidCauseErrorName, "%s", err)
		}
		return acceptedBy, nil
	case stripe.Remove.Command:
		if err := checkStripeRecord(req.Invocation().MetadataBytes(), cause, args.Digest); err != nil {
			return nil, errors.New(blob.InvalidCauseErrorName, "%s", err)
		}
	default:
		return nil, blob.ErrUnknownCause
	}

	if cause.Task().Subject() != args.Space {
		return nil, errors.New(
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
		return nil, errors.New(
			blob.InvalidCauseErrorName,
			"cause not authorized: %s", err,
		)
	}
	return nil, nil
}

// stripeAcceptCommand is the command of the task that completes a stripe,
// and the keys of its arguments this node reads.
// shortcut: duplicates libforge's stripe.Accept and stripe.AcceptArguments,
// which the libforge pin predates; use them once the pin reaches a libforge
// main with libforge#113.
const (
	stripeAcceptSpaceKey  = "space"
	stripeAcceptAcceptKey = "_accept"
)

var stripeAcceptCommand = command.MustParse("/stripe/accept")

// validateFailedStripe checks that cause, a /stripe/accept task, shows the
// stripe it was to complete in args.Space failed, and returns the
// /blob/accept tasks it names, one for each slot of the stripe.
//
// The space removes nothing here: a stripe that failed was never stored. What
// ties the release to the space is the claim, which the node made for a put
// into an allocation whose cause is the space's /stripe/add. That the stripe
// failed is the upload service's to say, so the task and its failure receipt
// must both be signed by the issuer of the release. The task's time bounds
// are not checked: its receipt shows that it ran.
func validateFailedStripe(
	ctx context.Context,
	resolver did.Resolver,
	req *binding.Request[*blob.ReleaseArguments],
	cause ucan.Invocation,
	args *blob.ReleaseArguments,
) ([]cid.Cid, error) {
	issuer := req.Invocation().Issuer()
	if cause.Issuer() != issuer {
		return nil, fmt.Errorf("%s is issued by %s, not the issuer of the release %s", stripeAcceptCommand, cause.Issuer(), issuer)
	}
	if err := validator.ValidateToken(ctx, cause,
		validator.WithDIDResolver(resolver),
		validator.WithValidationTime(0),
	); err != nil {
		return nil, fmt.Errorf("verifying %s: %w", stripeAcceptCommand, err)
	}

	rcpt, ok := req.Metadata().Receipt(args.Cause)
	if !ok {
		return nil, fmt.Errorf("%s receipt for %s not in the request", stripeAcceptCommand, args.Cause)
	}
	if rcpt.Issuer() != issuer {
		return nil, fmt.Errorf("%s receipt is issued by %s, not the issuer of the release %s", stripeAcceptCommand, rcpt.Issuer(), issuer)
	}
	// A receipt is an /ucan/assert/receipt invocation on the wire; verify its
	// signature as one.
	rcptInv, err := invocation.Decode(rcpt.Bytes())
	if err != nil {
		return nil, fmt.Errorf("decoding %s receipt: %w", stripeAcceptCommand, err)
	}
	if err := validator.ValidateToken(ctx, rcptInv, validator.WithDIDResolver(resolver)); err != nil {
		return nil, fmt.Errorf("verifying %s receipt: %w", stripeAcceptCommand, err)
	}
	if rcpt.Out().IsOK() {
		return nil, fmt.Errorf("%s receipt reports that the stripe was stored", stripeAcceptCommand)
	}

	fields := datamodel.Map{}
	if err := fields.UnmarshalCBOR(bytes.NewReader(cause.ArgumentsBytes())); err != nil {
		return nil, fmt.Errorf("decoding %s args: %w", stripeAcceptCommand, err)
	}
	if space, _ := fields[stripeAcceptSpaceKey].(string); space != args.Space.String() {
		return nil, fmt.Errorf("%s is for space %s, not %s", stripeAcceptCommand, space, args.Space)
	}
	accepts, err := awaitedTasks(fields[stripeAcceptAcceptKey])
	if err != nil {
		return nil, fmt.Errorf("decoding %s args: %w", stripeAcceptCommand, err)
	}
	if len(accepts) == 0 {
		return nil, fmt.Errorf("%s names no %s task", stripeAcceptCommand, blob.Accept.Command)
	}
	return accepts, nil
}

// awaitedTasks reads a decoded list of promises of a task's success, and
// returns the tasks awaited.
func awaitedTasks(list any) ([]cid.Cid, error) {
	items := reflect.ValueOf(list)
	if !items.IsValid() || items.Kind() != reflect.Slice {
		return nil, fmt.Errorf("not a list of promises")
	}
	tasks := make([]cid.Cid, 0, items.Len())
	for i := range items.Len() {
		awaited, _ := items.Index(i).Interface().(map[string]any)
		task, ok := awaited[promise.AwaitOKTag].(cid.Cid)
		if !ok || len(awaited) != 1 {
			return nil, fmt.Errorf("item %d is not a promise of a task's success", i)
		}
		tasks = append(tasks, task)
	}
	return tasks, nil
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
	// AcceptedBy, when set, limits the release to a claim that one of these
	// `/blob/accept` tasks made. A claim another task made is refused with
	// InvalidCause, and a blob the space has not accepted is left as it is.
	AcceptedBy []cid.Cid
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
		if len(req.AcceptedBy) > 0 {
			// A stripe that failed drops only what was accepted for it. An
			// allocation that was never accepted is dropped by a reject.
			if !accepted {
				log.Infow("no claim to release for the failed stripe")
				return nil
			}
			if !slices.Contains(req.AcceptedBy, acc.Cause) {
				return errors.New(blob.InvalidCauseErrorName,
					"the claim on %s was accepted by %s, which the cause does not name",
					digestutil.Format(req.Digest), acc.Cause)
			}
		}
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
