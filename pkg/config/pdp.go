package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	signerclient "github.com/fil-forge/piri-signing-service/pkg/client"
	"github.com/fil-forge/ucantone/did"

	"github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/aggregation/aggregator"
	"github.com/fil-forge/piri/pkg/pdp/aggregation/commp"
	"github.com/fil-forge/piri/pkg/pdp/piecesize"
)

type ContractAddresses struct {
	Verifier         string `mapstructure:"verifier" validate:"required" flag:"verifier-address" toml:"verifier,omitempty"`
	ProviderRegistry string `mapstructure:"provider_registry" validate:"required" flag:"provider-registry-address" toml:"provider_registry,omitempty"`
	Service          string `mapstructure:"service" validate:"required" flag:"service-address" toml:"service,omitempty"`
	ServiceView      string `mapstructure:"service_view" validate:"required" flag:"service-view-address" toml:"service_view,omitempty"`
	Payments         string `mapstructure:"payments" flag:"payments-address" toml:"payments,omitempty"`
	// PaymentToken is the ERC-20 token this node is paid in. Curio settles the
	// Filecoin Pay rails in this token, and registration advertises it.
	PaymentToken string `mapstructure:"payment_token" flag:"payment-token-address" toml:"payment_token,omitempty"`
	// DeprecatedUSDFCToken is the name payment_token had before it was
	// renamed. Configs written by older inits still set it; ResolvePaymentToken
	// folds it into PaymentToken.
	DeprecatedUSDFCToken string `mapstructure:"usdfc_token" toml:"usdfc_token,omitempty"`
}

// ResolvePaymentToken returns the payment token address from
// pdp.contracts.payment_token and its deprecated alias
// pdp.contracts.usdfc_token. It logs a warning when the alias is set, and
// fails when both keys are set to different addresses.
func (c ContractAddresses) ResolvePaymentToken() (string, error) {
	return ResolvePaymentToken(c.PaymentToken, c.DeprecatedUSDFCToken)
}

// ResolvePaymentToken is ContractAddresses.ResolvePaymentToken for callers that
// read the two keys some other way, such as init's base config.
func ResolvePaymentToken(paymentToken, deprecatedUSDFCToken string) (string, error) {
	if deprecatedUSDFCToken == "" {
		return paymentToken, nil
	}
	if paymentToken != "" && !sameAddress(paymentToken, deprecatedUSDFCToken) {
		return "", fmt.Errorf(
			"pdp.contracts.payment_token (%s) and its deprecated alias pdp.contracts.usdfc_token (%s) name different tokens; remove usdfc_token",
			paymentToken, deprecatedUSDFCToken)
	}
	log.Warnw("pdp.contracts.usdfc_token is deprecated; rename it to pdp.contracts.payment_token",
		"usdfc_token", deprecatedUSDFCToken)
	if paymentToken != "" {
		return paymentToken, nil
	}
	return deprecatedUSDFCToken, nil
}

// sameAddress reports whether a and b spell the same address, ignoring case.
// Strings that are not addresses compare as written, so the invalid value
// reaches the address check that reports it.
func sameAddress(a, b string) bool {
	if common.IsHexAddress(a) && common.IsHexAddress(b) {
		return common.HexToAddress(a) == common.HexToAddress(b)
	}
	return a == b
}

type PDPServiceConfig struct {
	OwnerAddress   string               `mapstructure:"owner_address" validate:"required" flag:"owner-address" toml:"owner_address"`
	LotusEndpoint  string               `mapstructure:"lotus_endpoint" validate:"required" flag:"lotus-endpoint" toml:"lotus_endpoint"`
	LotusAuthToken string               `mapstructure:"lotus_auth_token" toml:"lotus_auth_token,omitempty"`
	SigningService SigningServiceConfig `mapstructure:"signing_service" validate:"required" toml:"signing_service,omitempty"`
	Contracts      ContractAddresses    `mapstructure:"contracts" validate:"required" toml:"contracts,omitempty"`
	ChainID        string               `mapstructure:"chain_id" validate:"required" flag:"chain-id" toml:"chain_id,omitempty"`
	PayerAddress   string               `mapstructure:"payer_address" validate:"required" flag:"payer-address" toml:"payer_address,omitempty"`
	PayeeAddress   string               `mapstructure:"payee_address" flag:"payee-address" toml:"payee_address,omitempty"`
	StorageTermsID string               `mapstructure:"storage_terms_id" flag:"storage-terms-id" toml:"storage_terms_id,omitempty"`
	Piece          PieceConfig          `mapstructure:"piece" toml:"piece,omitempty"`
	Aggregation    AggregationConfig    `mapstructure:"aggregation" toml:"aggregation,omitempty"`
	Gas            GasConfig            `mapstructure:"gas" toml:"gas,omitempty"`
	Removal        RemovalConfig        `mapstructure:"removal" toml:"removal,omitempty"`
}

// RemovalConfig bounds how the removal sweep schedules on-chain piece
// deletions.
type RemovalConfig struct {
	// MaxBatchSize is the most pieces the sweep schedules for deletion in one
	// schedulePieceDeletions transaction. Zero means the default.
	MaxBatchSize uint `mapstructure:"max_batch_size" toml:"max_batch_size,omitempty"`
}

func (r RemovalConfig) ToAppConfig() app.RemovalConfig {
	maxBatch := r.MaxBatchSize
	if maxBatch == 0 {
		maxBatch = app.DefaultRemovalMaxBatchSize
	}
	return app.RemovalConfig{MaxBatchSize: maxBatch}
}

// PieceConfig bounds the size of a single piece this node will accept.
type PieceConfig struct {
	// MaxPaddedSize is the largest padded (FR32 merkle tree) size a single
	// piece may occupy, in bytes. It must be a power of two, because padded
	// tree sizes always are, and it must lie within
	// [piecesize.MinPaddedSize, piecesize.CurioMaxPaddedSize] — currently
	// [256 MiB, 1 GiB]. The floor is the network default (the limit is
	// raise-only; see piecesize.MinPaddedSize); the ceiling is derived from
	// Curio's proof.MaxMemtreeSize, above which the prove task cannot build
	// a memtree.
	//
	// The raw byte limit an uploader actually sees is derived from this and
	// is smaller: a 268435456 (256 MiB) padded limit admits raw blobs up to
	// 266338304 bytes. Zero means the default.
	MaxPaddedSize uint64 `mapstructure:"max_padded_size" toml:"max_padded_size,omitempty"`
}

func (p PieceConfig) ToAppConfig() (app.PieceConfig, error) {
	maxPadded := p.MaxPaddedSize
	if maxPadded == 0 {
		maxPadded = piecesize.DefaultMaxPaddedSize
	}
	if err := piecesize.ValidatePaddedSize(maxPadded); err != nil {
		return app.PieceConfig{}, fmt.Errorf("invalid pdp.piece.max_padded_size: %w", err)
	}
	return app.PieceConfig{MaxPaddedSize: maxPadded}, nil
}

func (c PDPServiceConfig) Validate() error {
	return validateConfig(c)
}

func (c PDPServiceConfig) ToAppConfig() (app.PDPServiceConfig, error) {
	if !common.IsHexAddress(c.OwnerAddress) {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid owner address: %s", c.OwnerAddress)
	}
	lotusEndpoint, err := url.Parse(c.LotusEndpoint)
	if err != nil {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid lotus endpoint: %s: %w", c.LotusEndpoint, err)
	}
	signingServiceConfig, err := c.SigningService.ToAppConfig()
	if err != nil {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid signing service config: %s", err)
	}

	// Parse contract addresses
	if !common.IsHexAddress(c.Contracts.Verifier) {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid verifier address: %s", c.Contracts.Verifier)
	}

	if !common.IsHexAddress(c.Contracts.ProviderRegistry) {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid provider registry address: %s", c.Contracts.ProviderRegistry)
	}

	if !common.IsHexAddress(c.Contracts.Service) {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid service address: %s", c.Contracts.Service)
	}

	if !common.IsHexAddress(c.Contracts.ServiceView) {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid service view address: %s", c.Contracts.ServiceView)
	}

	if c.Contracts.Payments != "" && !common.IsHexAddress(c.Contracts.Payments) {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid payments address: %s", c.Contracts.Payments)
	}

	paymentToken, err := c.Contracts.ResolvePaymentToken()
	if err != nil {
		return app.PDPServiceConfig{}, err
	}
	if paymentToken != "" && !common.IsHexAddress(paymentToken) {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid payment token address: %s", paymentToken)
	}

	chainID := new(big.Int)
	_, ok := chainID.SetString(c.ChainID, 10)
	if !ok {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid chain ID: %s", c.ChainID)
	}

	if !common.IsHexAddress(c.PayerAddress) {
		return app.PDPServiceConfig{}, fmt.Errorf("invalid payer address: %s", c.PayerAddress)
	}

	payee := common.HexToAddress(c.OwnerAddress)
	if c.PayeeAddress != "" {
		payee, err = ParsePayeeAddress(c.PayeeAddress)
		if err != nil {
			return app.PDPServiceConfig{}, fmt.Errorf("invalid pdp.payee_address: %w", err)
		}
	}

	var storageTermsID *common.Hash
	if c.StorageTermsID != "" {
		id, err := ParseStorageTermsID(c.StorageTermsID)
		if err != nil {
			return app.PDPServiceConfig{}, fmt.Errorf("invalid pdp.storage_terms_id: %w", err)
		}
		storageTermsID = &id
	}

	pieceCfg, err := c.Piece.ToAppConfig()
	if err != nil {
		return app.PDPServiceConfig{}, fmt.Errorf("converting piece config: %w", err)
	}

	aggregationCfg, err := c.Aggregation.ToAppConfig()
	if err != nil {
		return app.PDPServiceConfig{}, fmt.Errorf("converting aggregation config: %w", err)
	}

	return app.PDPServiceConfig{
		OwnerAddress:   common.HexToAddress(c.OwnerAddress),
		LotusEndpoint:  lotusEndpoint,
		LotusAuthToken: c.LotusAuthToken,
		SigningService: signingServiceConfig,
		Contracts: app.ContractAddresses{
			Verifier:         common.HexToAddress(c.Contracts.Verifier),
			ProviderRegistry: common.HexToAddress(c.Contracts.ProviderRegistry),
			Service:          common.HexToAddress(c.Contracts.Service),
			ServiceView:      common.HexToAddress(c.Contracts.ServiceView),
			Payments:         common.HexToAddress(c.Contracts.Payments),
			PaymentToken:     common.HexToAddress(paymentToken),
		},
		ChainID:        chainID,
		PayerAddress:   common.HexToAddress(c.PayerAddress),
		PayeeAddress:   payee,
		StorageTermsID: storageTermsID,
		Piece:          pieceCfg,
		Aggregation:    aggregationCfg,
		Gas:            c.Gas.ToAppConfig(),
		Removal:        c.Removal.ToAppConfig(),
	}, nil
}

// ParseStorageTermsID parses an FWSS storage terms ID: 0x followed by exactly
// 64 hex digits. Leading zero digits are part of the ID, so a shorter value is
// refused instead of padded, and the all-zero ID is accepted as record zero.
func ParseStorageTermsID(s string) (common.Hash, error) {
	digits, ok := strings.CutPrefix(s, "0x")
	if !ok {
		digits, ok = strings.CutPrefix(s, "0X")
	}
	if !ok {
		return common.Hash{}, fmt.Errorf("%q does not start with 0x", s)
	}
	if len(digits) != 2*common.HashLength {
		return common.Hash{}, fmt.Errorf("%q has %d hex digits, want %d", s, len(digits), 2*common.HashLength)
	}
	b, err := hex.DecodeString(digits)
	if err != nil {
		return common.Hash{}, fmt.Errorf("%q is not hex: %w", s, err)
	}
	return common.BytesToHash(b), nil
}

// SigningServiceConfig configures the signing service for PDP operations
type SigningServiceConfig struct {
	// Identity of the signing service
	DID string `mapstructure:"did" toml:"did,omitempty"`
	// URL endpoint for remote signing service (if using HTTP client)
	URL string `mapstructure:"url" toml:"url,omitempty"`
	// Private key for in-process signing (if using local signer)
	// This should be a hex-encoded private key string
	// NB: this should only be used for development purposes
	PrivateKey string `mapstructure:"private_key" toml:"private_key,omitempty"`
}

func (c SigningServiceConfig) Validate() error {
	return validateConfig(c)
}

func (c SigningServiceConfig) ToAppConfig() (app.SigningServiceConfig, error) {
	// one and only one must be set
	if c.PrivateKey == "" && (c.URL == "" || c.DID == "") {
		return app.SigningServiceConfig{}, fmt.Errorf("signing service requires private_key or URL+DID")
	}
	if c.PrivateKey != "" && (c.URL != "" || c.DID != "") {
		return app.SigningServiceConfig{}, fmt.Errorf("signing service private_key and URL+DID are mutually exclusive")
	}

	if c.URL != "" && c.DID != "" {
		if _, err := url.Parse(c.URL); err != nil {
			return app.SigningServiceConfig{}, fmt.Errorf("invalid signing service URL: %s: %w", c.URL, err)
		}
		id, err := did.Parse(c.DID)
		if err != nil {
			return app.SigningServiceConfig{}, fmt.Errorf("parsing signing service DID: %s: %w", c.DID, err)
		}

		sc, err := signerclient.New(id, c.URL)
		if err != nil {
			return app.SigningServiceConfig{}, fmt.Errorf("creating signing service client: %w", err)
		}

		return app.SigningServiceConfig{
			Client: sc,
		}, nil
	} else {
		// we should only use this for development and local testing.
		privateKeyHex := strings.TrimPrefix(c.PrivateKey, "0x")
		privateKeyBytes, err := hex.DecodeString(privateKeyHex)
		if err != nil {
			return app.SigningServiceConfig{}, fmt.Errorf("failed to decode private key: %w", err)
		}

		privateKey, err := crypto.ToECDSA(privateKeyBytes)
		if err != nil {
			return app.SigningServiceConfig{}, fmt.Errorf("failed to parse private key: %w", err)
		}
		log.Warn("signing service operating with local key")
		return app.SigningServiceConfig{
			PrivateKey: privateKey,
		}, nil
	}
}

// AggregationConfig configures the PDP aggregation system.
type AggregationConfig struct {
	Settle     SettleConfig           `mapstructure:"settle" toml:"settle,omitempty"`
	CommP      CommpConfig            `mapstructure:"commp" toml:"commp,omitempty"`
	Aggregator AggregatorConfig       `mapstructure:"aggregator" toml:"aggregator,omitempty"`
	Manager    AggregateManagerConfig `mapstructure:"manager" toml:"manager,omitempty"`
}

type SettleConfig struct {
	// MaxTasks is how many staged blobs the node moves to the key of their
	// digest at once, one per PDPSettle task. Zero (the key absent) means the
	// default.
	MaxTasks uint `mapstructure:"max_tasks" toml:"max_tasks,omitzero"`
}

func (s SettleConfig) ToAppConfig() (app.SettleConfig, error) {
	maxTasks := s.MaxTasks
	if maxTasks == 0 {
		maxTasks = app.DefaultSettleMaxTasks
	}
	// A negative number in the file arrives as a huge uint, see
	// AggregateManagerConfig.ToAppConfig.
	if maxTasks > math.MaxInt32 {
		return app.SettleConfig{}, fmt.Errorf("invalid pdp.aggregation.settle.max_tasks: %d", int64(maxTasks))
	}
	return app.SettleConfig{MaxTasks: maxTasks}, nil
}

type CommpConfig struct {
	// Delay is how long an accepted blob waits before its commP is computed
	// and it enters aggregation. A blob released within the delay costs no
	// commP and adds no root. Zero means no delay; nil (the key absent) means
	// the default. A pointer so that a file written back by `setup install`
	// keeps an explicit "0s" and omits an absent key, instead of turning one
	// into the other. Dynamic.
	Delay *time.Duration `mapstructure:"delay" toml:"delay,omitempty"`
	// MaxTasks caps how many commP calculations the node runs at once. Zero
	// (the key absent) sizes it from the CPU quota at each start, see
	// commp.MaxTasks; init leaves it out so the default follows the quota of
	// wherever the node runs.
	MaxTasks uint `mapstructure:"max_tasks" toml:"max_tasks,omitzero"`
	// Inline calculates an upload's commP while it is received, so the commP
	// task does not read the blob back. omitempty, since the encoder ignores
	// omitzero on a bool.
	Inline   bool           `mapstructure:"inline" toml:"inline,omitempty"`
	JobQueue JobQueueConfig `mapstructure:"job_queue" toml:"job_queue,omitempty"`
}

type AggregatorConfig struct {
	// MinAggregateSize is the padded size at which buffered pieces are
	// folded into an aggregate and submitted on-chain, in bytes; a power of
	// two. Larger values amortize the addRoots transaction over more pieces
	// at the cost of making each blob wait longer to become provable. Zero
	// means the default.
	MinAggregateSize uint64         `mapstructure:"min_aggregate_size" toml:"min_aggregate_size,omitempty"`
	JobQueue         JobQueueConfig `mapstructure:"job_queue" toml:"job_queue,omitempty"`
}

func (a AggregatorConfig) ToAppConfig() (app.AggregatorConfig, error) {
	minAggregate := a.MinAggregateSize
	if minAggregate == 0 {
		minAggregate = aggregator.DefaultMinAggregateSize
	}
	if bits.OnesCount64(minAggregate) != 1 {
		return app.AggregatorConfig{}, fmt.Errorf(
			"invalid pdp.aggregation.aggregator.min_aggregate_size: must be a power of two, got %d", minAggregate)
	}
	if minAggregate < aggregator.MinAllowedAggregateSize || minAggregate > aggregator.MaxAllowedAggregateSize {
		return app.AggregatorConfig{}, fmt.Errorf(
			"invalid pdp.aggregation.aggregator.min_aggregate_size: %d outside [%d, %d]",
			minAggregate, aggregator.MinAllowedAggregateSize, aggregator.MaxAllowedAggregateSize)
	}

	jqcfg, err := a.JobQueue.ToAppConfig()
	if err != nil {
		return app.AggregatorConfig{}, err
	}
	return app.AggregatorConfig{
		MinAggregateSize: minAggregate,
		JobQueue:         jqcfg,
	}, nil
}

type AggregateManagerConfig struct {
	// PollInterval is how often the aggregation manager flushes its buffer.
	PollInterval time.Duration `mapstructure:"poll_interval" toml:"poll_interval,omitempty"`
	// MaxBatchSize is the maximum number of aggregates per batch submission.
	BatchSize uint `mapstructure:"batch_size" toml:"batch_size,omitempty"`
	// MaxTasks is how many AddRoots transactions the node has in flight at
	// once: each PDPAddRoots task sends one and waits for it to confirm. Zero
	// (the key absent) means the default.
	MaxTasks uint           `mapstructure:"max_tasks" toml:"max_tasks,omitzero"`
	JobQueue JobQueueConfig `mapstructure:"job_queue" toml:"job_queue,omitempty"`
}

func (a AggregateManagerConfig) ToAppConfig() (app.AggregateManagerConfig, error) {
	if a.BatchSize == 0 {
		return app.AggregateManagerConfig{}, fmt.Errorf("batch size must be greater than zero")
	}
	if a.PollInterval == 0 {
		return app.AggregateManagerConfig{}, fmt.Errorf("poll_interval must be greater than zero")
	}
	maxTasks := a.MaxTasks
	if maxTasks == 0 {
		maxTasks = app.DefaultAddRootsMaxTasks
	}
	// viper wraps a negative number in the file to a huge uint. Converted to
	// an int it would be negative again, which the task engine reads as no
	// limit.
	if maxTasks > math.MaxInt32 {
		return app.AggregateManagerConfig{}, fmt.Errorf("invalid pdp.aggregation.manager.max_tasks: %d", int64(maxTasks))
	}

	jqcfg, err := a.JobQueue.ToAppConfig()
	if err != nil {
		return app.AggregateManagerConfig{}, err
	}
	return app.AggregateManagerConfig{
		PollInterval: a.PollInterval,
		BatchSize:    a.BatchSize,
		MaxTasks:     maxTasks,
		JobQueue:     jqcfg,
	}, nil
}

type JobQueueConfig struct {
	// The number of jobs the queue can process in parallel.
	Workers uint `mapstructure:"workers" toml:"workers,omitempty"`
	// The number of times a job can be retried before being considered failed.
	Retries uint `mapstructure:"retries" toml:"retries,omitempty"`
	// The duration between successive retries
	RetryDelay time.Duration `mapstructure:"retry_delay" toml:"retry_delay,omitempty"`
}

func (j JobQueueConfig) ToAppConfig() (app.JobQueueConfig, error) {
	if j.Workers == 0 {
		return app.JobQueueConfig{}, fmt.Errorf("job_queue must have at least one worker")
	}
	if j.RetryDelay == 0 {
		return app.JobQueueConfig{}, fmt.Errorf("job_queue retry delay must be greater than zero")
	}
	return app.JobQueueConfig{
		Workers:    j.Workers,
		Retries:    j.Retries,
		RetryDelay: j.RetryDelay,
	}, nil
}

func (c AggregationConfig) ToAppConfig() (app.AggregationConfig, error) {
	settleCfg, err := c.Settle.ToAppConfig()
	if err != nil {
		return app.AggregationConfig{}, err
	}
	delay := commp.DefaultDelay
	if c.CommP.Delay != nil {
		delay = *c.CommP.Delay
	}
	if delay < 0 {
		return app.AggregationConfig{}, fmt.Errorf("invalid pdp.aggregation.commp.delay: must not be negative, got %s", delay)
	}
	if delay > commp.MaxDelay {
		return app.AggregationConfig{}, fmt.Errorf("invalid pdp.aggregation.commp.delay: %s exceeds %s", delay, commp.MaxDelay)
	}
	commpJobQueueCfg, err := c.CommP.JobQueue.ToAppConfig()
	if err != nil {
		return app.AggregationConfig{}, err
	}
	aggregatorCfg, err := c.Aggregator.ToAppConfig()
	if err != nil {
		return app.AggregationConfig{}, err
	}
	managerCfg, err := c.Manager.ToAppConfig()
	if err != nil {
		return app.AggregationConfig{}, err
	}
	return app.AggregationConfig{
		Settle: settleCfg,
		CommP: app.CommpConfig{
			Delay:               delay,
			MaxTasks:            c.CommP.MaxTasks,
			Inline:              c.CommP.Inline,
			InlineRecordTimeout: commp.InlineRecordTimeout,
			JobQueue:            commpJobQueueCfg,
		},
		Aggregator: aggregatorCfg,
		Manager:    managerCfg,
	}, nil
}

// GasConfig configures per-message-type gas fee limits.
type GasConfig struct {
	MaxFee    GasMaxFeeConfig `mapstructure:"max_fee" toml:"max_fee,omitempty"`
	RetryWait time.Duration   `mapstructure:"retry_wait" toml:"retry_wait,omitempty"`
}

// GasMaxFeeConfig holds per-message-type maximum gas fees in wei.
type GasMaxFeeConfig struct {
	Prove         uint `mapstructure:"prove" toml:"prove,omitempty"`
	ProvingPeriod uint `mapstructure:"proving_period" toml:"proving_period,omitempty"`
	ProvingInit   uint `mapstructure:"proving_init" toml:"proving_init,omitempty"`
	AddRoots      uint `mapstructure:"add_roots" toml:"add_roots,omitempty"`
	Default       uint `mapstructure:"default" toml:"default,omitempty"`
}

func (c GasConfig) ToAppConfig() app.GasConfig {
	retryWait := c.RetryWait
	if retryWait == 0 {
		retryWait = 5 * time.Minute
	}
	return app.GasConfig{
		MaxFee: app.GasMaxFeeConfig{
			Prove:         c.MaxFee.Prove,
			ProvingPeriod: c.MaxFee.ProvingPeriod,
			ProvingInit:   c.MaxFee.ProvingInit,
			AddRoots:      c.MaxFee.AddRoots,
			Default:       c.MaxFee.Default,
		},
		RetryWait: retryWait,
	}
}

// DefaultAggregationConfig returns an AggregationConfig with sensible defaults.
// These values match the viper defaults in defaults.go.
func DefaultAggregationConfig() AggregationConfig {
	return AggregationConfig{
		CommP: CommpConfig{
			Delay: ptr(commp.DefaultDelay),
			JobQueue: JobQueueConfig{
				Workers:    uint(runtime.NumCPU()),
				Retries:    50,
				RetryDelay: 10 * time.Second,
			},
		},
		Aggregator: AggregatorConfig{
			MinAggregateSize: aggregator.DefaultMinAggregateSize,
			JobQueue: JobQueueConfig{
				Workers:    uint(runtime.NumCPU()),
				Retries:    50,
				RetryDelay: 10 * time.Second,
			},
		},
		Manager: AggregateManagerConfig{
			PollInterval: 30 * time.Second,
			BatchSize:    10,
			JobQueue: JobQueueConfig{
				Workers:    3,
				Retries:    50,
				RetryDelay: time.Minute,
			},
		},
	}
}

// ptr returns a pointer to v, for optional config fields.
func ptr[T any](v T) *T { return &v }

// ParsePayeeAddress parses a payee address strictly. The registry payee
// cannot be changed through piri once a node registers, so a typo would send
// payments to an address nobody controls: the address must carry the 0x
// prefix, a mixed-case address must have a valid EIP-55 checksum, and the zero
// address (which the registry reverts on) is refused.
func ParsePayeeAddress(s string) (common.Address, error) {
	if !strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X") {
		return common.Address{}, fmt.Errorf("%q is not a 0x address", s)
	}
	mixed, err := common.NewMixedcaseAddressFromString(s)
	if err != nil {
		return common.Address{}, fmt.Errorf("%q is not a 0x address", s)
	}
	digits := s[2:]
	if digits != strings.ToLower(digits) && digits != strings.ToUpper(digits) && !mixed.ValidChecksum() {
		return common.Address{}, fmt.Errorf("%q has an invalid EIP-55 checksum", s)
	}
	addr := mixed.Address()
	if addr == (common.Address{}) {
		return common.Address{}, errors.New("the zero address cannot receive payments")
	}
	return addr, nil
}
