package service

import (
	"context"
	"net/url"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/fil-forge/filecoin-services/go/eip712"
	signer "github.com/fil-forge/piri-signing-service/pkg/types"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/lotus/api"
	filtypes "github.com/filecoin-project/lotus/chain/types"
	logging "github.com/ipfs/go-log/v2"
	"go.opentelemetry.io/otel"
	"golang.org/x/sync/singleflight"

	// curio infra
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/chainsched"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/tasks/message"

	"github.com/fil-forge/libforge/syncutil"
	appconfig "github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/piecesize"
	"github.com/fil-forge/piri/pkg/pdp/smartcontracts"
	"github.com/fil-forge/piri/pkg/pdp/tasks"
	"github.com/fil-forge/piri/pkg/pdp/types"
	"github.com/fil-forge/piri/pkg/store/acceptancestore"
	"github.com/fil-forge/piri/pkg/store/allocationstore"
	"github.com/fil-forge/piri/pkg/store/blobstore"
	"github.com/fil-forge/piri/pkg/store/receiptstore"
)

var log = logging.Logger("pdp/service")

var _ types.API = (*PDPService)(nil)

type ChainClient interface {
	ChainHead(ctx context.Context) (*filtypes.TipSet, error)
	ChainNotify(ctx context.Context) (<-chan []*api.HeadChange, error)
	StateGetRandomnessDigestFromBeacon(ctx context.Context, randEpoch abi.ChainEpoch, tsk filtypes.TipSetKey) (abi.Randomness, error)
}

type EthClient interface {
	tasks.SenderETHClient
	tasks.MessageWatcherEthClient
	bind.ContractBackend
}

type PDPService struct {
	cfg      appconfig.PDPServiceConfig
	id       ucan.Issuer
	endpoint url.URL
	address  common.Address
	// blobstore is the staging store: blobs that arrived without their digest
	// are staged and settled in it, and read through it.
	blobstore       *blobstore.StagingStore
	acceptanceStore acceptancestore.AcceptanceStore
	allocationStore allocationstore.AllocationStore
	receiptStore    receiptstore.ReceiptStore
	chainClient     ChainClient

	// ethClient lets Curio's contract.FSRegister sign/send the registerProvider
	// tx and read the wallet balance (via BalanceAt) — no Lotus node required.
	ethClient ethchain.EthClient

	// db is the single DB surface — Curio harmonydb (Postgres), backing every
	// PDP table (pipeline + piece/commP mapping + parked pieces).
	db *harmonydb.DB

	// cancels counts the pipeline rows the removal sweep cancels; nil records
	// nothing.
	cancels *pipelineCancelMetrics
	// commPHashed counts the bytes the commP hasher reads; nil records
	// nothing.
	commPHashed *commPHashMetrics
	// removals records what removals of aggregated blobs cost; nil records
	// nothing.
	removals *removalMetrics

	name string

	pieceResolver types.PieceResolverAPI
	pieceReader   types.PieceReaderAPI
	proofCache    ProofCacheStore

	// curio infra (replaces piri sender/engine/chainScheduler)
	sender         *message.SenderETH
	chainScheduler *chainsched.CurioChainSched

	signingService signer.SigningService

	commPGroup singleflight.Group

	// uploadLocks serializes the PUTs of one upload, so a retry that overlaps
	// the PUT it retries waits for it instead of racing it.
	uploadLocks syncutil.KeyedMutex

	edc              *eip712.ExtraDataEncoder
	verifierContract smartcontracts.Verifier
	serviceContract  smartcontracts.Service
	registryContract smartcontracts.Registry

	maxPieceSizeLog2Cache bigIntCache

	// pieceSize is the read-through piece size limit. It is a Policy rather
	// than a resolved value so an operator retuning
	// pdp.piece.max_padded_size takes effect without a restart.
	pieceSize piecesize.Policy
}

func New(
	cfg appconfig.PDPServiceConfig,
	id ucan.Issuer,
	endpoint url.URL,
	db *harmonydb.DB, // curio harmonydb — single DB surface
	bs *blobstore.StagingStore,
	acceptanceStore acceptancestore.AcceptanceStore,
	allocationStore allocationstore.AllocationStore,
	receiptStore receiptstore.ReceiptStore,
	resolver types.PieceResolverAPI,
	reader types.PieceReaderAPI,
	sender *message.SenderETH,
	chainScheduler *chainsched.CurioChainSched,
	chainClient ChainClient,
	ethClient ethchain.EthClient,
	signingService signer.SigningService,
	edc *eip712.ExtraDataEncoder,
	verifier smartcontracts.Verifier,
	serviceContract smartcontracts.Service,
	registryContract smartcontracts.Registry,
	pieceSize piecesize.Policy,
	proofCache ProofCacheStore,
) (*PDPService, error) {
	meter := otel.GetMeterProvider().Meter("github.com/fil-forge/piri/pkg/pdp/service")
	cancels, err := newPipelineCancelMetrics(meter)
	if err != nil {
		return nil, err
	}
	commPHashed, err := newCommPHashMetrics(meter)
	if err != nil {
		return nil, err
	}
	removals, err := newRemovalMetrics(meter)
	if err != nil {
		return nil, err
	}
	return &PDPService{
		cfg:              cfg,
		id:               id,
		endpoint:         endpoint,
		address:          cfg.OwnerAddress,
		db:               db,
		cancels:          cancels,
		commPHashed:      commPHashed,
		removals:         removals,
		name:             types.ServiceLabel,
		pieceResolver:    resolver,
		pieceReader:      reader,
		proofCache:       proofCache,
		blobstore:        bs,
		acceptanceStore:  acceptanceStore,
		allocationStore:  allocationStore,
		receiptStore:     receiptStore,
		sender:           sender,
		chainScheduler:   chainScheduler,
		chainClient:      chainClient,
		ethClient:        ethClient,
		signingService:   signingService,
		edc:              edc,
		verifierContract: verifier,
		serviceContract:  serviceContract,
		registryContract: registryContract,
		pieceSize:        pieceSize,
	}, nil
}
