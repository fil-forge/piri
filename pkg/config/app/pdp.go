package app

import (
	"crypto/ecdsa"
	"math/big"
	"net/url"
	"runtime"
	"time"

	"github.com/ethereum/go-ethereum/common"
	signerclient "github.com/fil-forge/piri-signing-service/pkg/client"

	"github.com/fil-forge/piri/pkg/pdp/aggregation/aggregator"
	"github.com/fil-forge/piri/pkg/pdp/aggregation/commp"
)

type ContractAddresses struct {
	Verifier         common.Address
	ProviderRegistry common.Address
	Service          common.Address
	ServiceView      common.Address
	Payments         common.Address
	PaymentToken     common.Address
}

type PDPServiceConfig struct {
	// Users address, which owns a proof set and sends messages to the ContractAddress
	OwnerAddress common.Address
	// The URL endpoint of a lotus node used for interaction with chain state.
	LotusEndpoint *url.URL
	// Bearer token sent in the Authorization header on requests to
	// LotusEndpoint. Empty means no Authorization header.
	LotusAuthToken string
	// Signing service configuration used to sign PDP operations
	SigningService SigningServiceConfig
	// Smart contract addresses
	Contracts ContractAddresses
	// Filecoin chain ID (314 for mainnet, 314159 for calibration)
	ChainID *big.Int
	// PayerAddress is the Storacha Owned address that pays SPs
	PayerAddress common.Address
	// PayeeAddress receives this node's Filecoin Pay rail payments. It is
	// written to the provider registry when the node first registers, and
	// defaults to OwnerAddress.
	PayeeAddress common.Address
	// StorageTermsID selects the FWSS storage terms record a new data set is
	// created under. Nil creates data sets with the legacy CreateDataSet
	// payload. An all-zero ID is an explicit choice of record zero and uses
	// the storage terms payload.
	StorageTermsID *common.Hash
	// Piece bounds the size of a single piece this node will accept
	Piece PieceConfig
	// Aggregation contains aggregation manager configuration
	Aggregation AggregationConfig
	// Gas contains gas fee limit configuration
	Gas GasConfig
	// Removal bounds how the removal sweep schedules on-chain piece deletions
	Removal RemovalConfig
}

// DefaultRemovalMaxBatchSize is the default for RemovalConfig.MaxBatchSize.
// Curio drains scheduled removals 100 at a time with processPieceDeletions,
// and only after the challenge window closes, while PDPVerifier refuses
// nextProvingPeriod until the queue is empty. A batch of 100 costs one drain
// transaction, the least any removal costs a proving period.
const DefaultRemovalMaxBatchSize = 100

// RemovalConfig bounds how the removal sweep schedules on-chain piece
// deletions.
type RemovalConfig struct {
	// MaxBatchSize is the most pieces the sweep schedules for deletion from
	// one data set in one schedulePieceDeletions transaction. The sweep sends
	// no new batch for a data set while an earlier one is still queued on
	// chain, so this is also the most pieces removed per proving period.
	MaxBatchSize uint
}

// PieceConfig bounds the size of a single piece this node will accept.
type PieceConfig struct {
	// MaxPaddedSize is the largest padded (FR32 merkle tree) size a single
	// piece may occupy, in bytes; always a power of two. Zero means the
	// default, so the zero value is usable.
	MaxPaddedSize uint64
}

// GasConfig configures per-message-type gas fee limits.
// Values are in wei. A value of 0 means no limit (default).
type GasConfig struct {
	MaxFee    GasMaxFeeConfig
	RetryWait time.Duration
}

// GasMaxFeeConfig holds per-message-type maximum gas fees in wei.
type GasMaxFeeConfig struct {
	Prove         uint
	ProvingPeriod uint
	ProvingInit   uint
	AddRoots      uint
	Default       uint
}

// DefaultGasConfig returns a GasConfig with no limits set (all zero).
func DefaultGasConfig() GasConfig {
	return GasConfig{
		RetryWait: 5 * time.Minute,
	}
}

// SigningServiceConfig configures the signing service for PDP operations
type SigningServiceConfig struct {
	// Client is the ucantone-backed signing-service client. Exactly one of
	// Client and PrivateKey must be set.
	Client *signerclient.Client
	// PrivateKey for in-process signing (if using local signer).
	// NB: this should only be used for development purposes.
	PrivateKey *ecdsa.PrivateKey
}

// AggregationConfig configures the PDP aggregation system.
type AggregationConfig struct {
	CommP      CommpConfig
	Aggregator AggregatorConfig
	Manager    AggregateManagerConfig
}

type CommpConfig struct {
	// Delay is how long an accepted blob waits before its commP is computed
	// and it enters aggregation. Zero means no delay.
	Delay    time.Duration
	JobQueue JobQueueConfig
}

type AggregatorConfig struct {
	// MinAggregateSize is the padded size at which buffered pieces are
	// folded into an aggregate; a power of two. Zero means the default.
	MinAggregateSize uint64
	JobQueue         JobQueueConfig
}

type AggregateManagerConfig struct {
	// PollInterval is how often the aggregation manager flushes its buffer.
	PollInterval time.Duration
	// MaxBatchSize is the maximum number of aggregates per batch submission.
	BatchSize uint
	JobQueue  JobQueueConfig
}
type JobQueueConfig struct {
	// The number of jobs the queue can process in parallel.
	Workers uint
	// The number of times a job can be retried before being considered failed.
	Retries uint
	// The duration between successive retries
	RetryDelay time.Duration
}

// DefaultJobQueueConfig returns a JobQueueConfig with sensible defaults.
func DefaultJobQueueConfig() JobQueueConfig {
	return JobQueueConfig{
		Workers:    uint(runtime.NumCPU()),
		Retries:    50,
		RetryDelay: 10 * time.Second,
	}
}

// DefaultAggregateManagerConfig returns an AggregateManagerConfig with sensible defaults.
func DefaultAggregateManagerConfig() AggregateManagerConfig {
	return AggregateManagerConfig{
		PollInterval: 30 * time.Second,
		BatchSize:    10,
		JobQueue: JobQueueConfig{
			Workers:    3,
			Retries:    50,
			RetryDelay: time.Minute,
		},
	}
}

// DefaultAggregationConfig returns an AggregationConfig with sensible defaults.
func DefaultAggregationConfig() AggregationConfig {
	return AggregationConfig{
		CommP: CommpConfig{Delay: commp.DefaultDelay, JobQueue: DefaultJobQueueConfig()},
		Aggregator: AggregatorConfig{
			MinAggregateSize: aggregator.DefaultMinAggregateSize,
			JobQueue:         DefaultJobQueueConfig(),
		},
		Manager: DefaultAggregateManagerConfig(),
	}
}
