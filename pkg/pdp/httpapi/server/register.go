package server

import (
	"fmt"
	"path"

	"github.com/golang-jwt/jwt/v4"
	logging "github.com/ipfs/go-log/v2"
	echojwt "github.com/labstack/echo-jwt/v5"
	"github.com/labstack/echo/v5"
	"go.opentelemetry.io/otel"

	"github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/piecesize"
	"github.com/fil-forge/piri/pkg/pdp/service"
	"github.com/fil-forge/piri/pkg/pdp/types"
)

var log = logging.Logger("pdp/api")

const (
	PDPRoutePath     = "/pdp"
	PRoofSetRoutPath = "/proof-sets"
	PiecePrefix      = "/piece"
)

type PDPHandler struct {
	Service       *service.PDPService
	jwtMiddleware echo.MiddlewareFunc
	pieceSize     piecesize.Policy
	// uploads counts the piece uploads in progress; nil counts nothing.
	uploads *uploadMetrics
}

func NewPDPHandler(service *service.PDPService, identity app.IdentityConfig, pieceSize piecesize.Policy) (*PDPHandler, error) {
	if identity.Issuer == nil {
		return nil, fmt.Errorf("missing identity signer for jwt auth")
	}
	jwtMiddleware := echojwt.WithConfig(echojwt.Config{
		SigningKey:    identity.Issuer.PublicKey(),
		SigningMethod: jwt.SigningMethodEdDSA.Alg(),
	})

	uploads, err := newUploadMetrics(otel.GetMeterProvider().Meter("github.com/fil-forge/piri/pkg/pdp/httpapi/server"))
	if err != nil {
		return nil, err
	}

	return &PDPHandler{
		Service:       service,
		jwtMiddleware: jwtMiddleware,
		pieceSize:     pieceSize,
		uploads:       uploads,
	}, nil
}

// limitUploadBody rejects an upload whose declared Content-Length already
// exceeds the piece size limit, before the handler does any database work.
//
// This is a cheap early exit, not the real enforcement: a chunked request
// declares no length (ContentLength < 0), so the authoritative check remains
// the per-upload verifyread bound, which cuts the stream off at the first
// byte past the size the allocation declared.
//
// The limit is read per request rather than baked in at registration so that
// retuning pdp.piece.max_padded_size takes effect without a restart.
func (p *PDPHandler) limitUploadBody(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if declared := c.Request().ContentLength; declared > 0 {
			if err := p.pieceSize.CheckRaw(uint64(declared)); err != nil {
				return types.WrapError(types.KindPayloadTooLarge, "upload body too large", err)
			}
		}
		return next(c)
	}
}

func (p *PDPHandler) RegisterRoutes(e *echo.Echo) {
	pdpGroup := e.Group(PDPRoutePath)
	authenticated := pdpGroup.Group("", p.jwtMiddleware)

	// /pdp/proof-sets
	proofSets := authenticated.Group(PRoofSetRoutPath)
	proofSets.POST("", p.handleCreateProofSet)
	proofSets.GET("/created/:txHash", p.handleGetProofSetCreationStatus)

	// /pdp/proof-sets/:proofSetID
	proofSets.GET("/:proofSetID", p.handleGetProofSet)
	proofSets.DELETE("/:proofSetID", p.handleDeleteProofSet)
	proofSets.GET("", p.handleListProofSet)
	proofSets.GET("/:proofSetID/state", p.handleGetProofSetState)

	// /pdp/proof-sets/:proofSetID/roots
	roots := proofSets.Group("/:proofSetID/roots")
	roots.POST("", p.handleAddRootToProofSet)
	roots.GET("/:rootID", p.handleGetProofSetRoot)
	roots.DELETE("/:rootID", p.handleDeleteRootFromProofSet)

	// /pdp/ping
	pdpGroup.GET("/ping", p.handlePing)

	// /pdp/piece
	authenticated.POST(PiecePrefix, p.handlePreparePiece)
	// trackUploadInProgress goes first, so it counts the upload until the
	// handler has stored it, refusals by limitUploadBody included.
	pdpGroup.PUT(path.Join(PiecePrefix, "/upload/:uploadUUID"), p.handlePieceUpload, p.uploads.trackUploadInProgress, p.limitUploadBody)
	authenticated.GET(PiecePrefix, p.handleFindPiece)

	// /pdp/provider
	authenticated.POST(path.Join("/provider/register"), p.handleRegisterProvider)
	authenticated.GET(path.Join("/provider/status"), p.handleGetProviderStatus)
}
