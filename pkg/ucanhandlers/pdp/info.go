package pdp

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"

	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/server"
	logging "github.com/ipfs/go-log/v2"
	"github.com/multiformats/go-multihash"
	fxlib "go.uber.org/fx"

	"github.com/fil-forge/libforge/commands/pdp"
	"github.com/fil-forge/libforge/identity"
	"github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/ucan/invocation"

	libpiece "github.com/fil-forge/libforge/piece"
	pdptypes "github.com/fil-forge/piri/pkg/pdp/types"
	"github.com/fil-forge/piri/pkg/store"
	"github.com/fil-forge/piri/pkg/store/receiptstore"
)

var log = logging.Logger("storage/ucan")

// PieceResolver is the slice of the PDP piece API the pdp/info handler
// depends on.
type PieceResolver interface {
	ResolveToPiece(ctx context.Context, blob multihash.Multihash) (multihash.Multihash, bool, error)
	CalculateCommP(ctx context.Context, blob multihash.Multihash) (pdptypes.CalculateCommPResponse, error)
}

// PDPInfoDeps is the dependency set for the pdp/info UCAN method.
type PDPInfoDeps struct {
	fxlib.In
	ID       identity.Identity
	Receipts receiptstore.ReceiptStore
	Pieces   PieceResolver
}

var _ PieceResolver = (pdptypes.PieceAPI)(nil)

// PieceMismatchErrorName is the stable receipt-failure name when the
// resolved commp doesn't match the piece CID recorded in the /pdp/accept
// receipt — a hard invariant violation.
const PieceMismatchErrorName = "PieceMismatch"

func NewPDPInfoHandler(deps PDPInfoDeps) server.Route {
	return pdp.Info.Route(func(req *binding.Request[*pdp.InfoArguments], rsp *binding.Response[*pdp.InfoOK]) error {
		args := req.Task().Arguments()
		ctx := req.Context()

		// No check on who is asking: any holder of a delegation may ask
		// whether a blob is aggregated yet. The route still requires the
		// invocation to be subjected to this node and issued by someone the
		// node delegated to (see pkg/ucanhandlers), which is what the upload
		// service is granted at registration.

		// Try to resolve the blob multihash to its commp.
		resolvedCommp, found, err := deps.Pieces.ResolveToPiece(ctx, args.Blob)
		if err != nil {
			log.Errorw("failed to resolve PDP api", "error", err)
			return fmt.Errorf("failed to resolve PDP API: %w", err)
		}
		if !found {
			// commp not computed yet — compute on demand. This bypasses the
			// commP delay (pdp.aggregation.commp.delay): a caller polling
			// here during the delay pays the commP the delay exists to
			// avoid. No Forge service invokes /pdp/info today; one that
			// does should check the blob's pipeline row is due first.
			commpResp, err := deps.Pieces.CalculateCommP(ctx, args.Blob)
			if err != nil {
				log.Errorw("failed to compute commp", "digest", args.Blob.String(), "error", err)
				return fmt.Errorf("failed to compute commp: %w", err)
			}
			return rsp.SetSuccess(&pdp.InfoOK{
				Piece:      commpResp.PieceCID,
				Aggregates: []pdp.InfoAcceptedAggregate{},
			})
		}

		// commp resolved — fetch the /pdp/accept receipt to learn the
		// aggregate and inclusion proof. We rebuild the /pdp/accept
		// invocation deterministically; its Link() is the key the
		// receipt store indexed under.
		pdpAcceptInv, err := pdp.Accept.Invoke(
			deps.ID, deps.ID.DID(),
			&pdp.AcceptArguments{Blob: args.Blob},
			invocation.WithNoExpiration(),
			invocation.WithNoNonce(),
		)
		if err != nil {
			log.Errorw("building /pdp/accept invocation", "error", err)
			return fmt.Errorf("building /pdp/accept invocation: %w", err)
		}

		// The receipt is indexed under the /pdp/accept task link, and
		// rcpt.Out().Unpack() yields ok/err CBOR bytes decoded via
		// pdp.AcceptOK{}.UnmarshalCBOR.
		// TODO(forrest)[ucan1]: revisit how this lookup composes once the
		// receipt/acceptance stores are fully migrated — see #11.
		rcpt, err := deps.Receipts.GetByRan(ctx, pdpAcceptInv.Task().Link())
		if stderrors.Is(err, store.ErrNotFound) {
			// The commP is known before the blob is aggregated: from its
			// upload on, when it is calculated inline.
			return rsp.SetSuccess(&pdp.InfoOK{
				Piece:      libpiece.MultihashToCommpCID(resolvedCommp),
				Aggregates: []pdp.InfoAcceptedAggregate{},
			})
		}
		if err != nil {
			// An error looking up the receipt is unexpected (internal),
			// not a named result the client should interpret — return it.
			log.Errorw("looking up /pdp/accept receipt", "error", err)
			return err
		}
		okBytes, errBytes := rcpt.Out().Unpack()
		if errBytes != nil {
			// /pdp/accept itself failed — propagate.
			return rsp.SetFailure(errors.New(
				"PDPAcceptFailed",
				"upstream /pdp/accept receipt is a failure",
			))
		}
		var acc pdp.AcceptOK
		if err := acc.UnmarshalCBOR(bytes.NewReader(okBytes)); err != nil {
			log.Errorw("decoding /pdp/accept ok", "error", err)
			return fmt.Errorf("decoding /pdp/accept ok: %w", err)
		}

		// Sanity check: the receipt's piece CID should match what we
		// resolved from the blob multihash.
		commpCid := libpiece.MultihashToCommpCID(resolvedCommp)
		if !acc.Piece.Equals(commpCid) {
			log.Errorw("piece CID mismatch",
				"expected", commpCid, "got", acc.Piece,
			)
			return rsp.SetFailure(errors.New(
				PieceMismatchErrorName,
				"resolved piece %s != receipt piece %s", commpCid, acc.Piece,
			))
		}

		return rsp.SetSuccess(&pdp.InfoOK{
			Piece: acc.Piece,
			Aggregates: []pdp.InfoAcceptedAggregate{
				{
					Aggregate:      acc.Aggregate,
					InclusionProof: acc.InclusionProof,
				},
			},
		})
	},
	)
}
