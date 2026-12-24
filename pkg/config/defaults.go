package config

import (
	"runtime"
	"time"

	"github.com/spf13/viper"

	"github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/aggregation/aggregator"
	"github.com/fil-forge/piri/pkg/pdp/aggregation/commp"
	"github.com/fil-forge/piri/pkg/pdp/piecesize"
)

// DefaultMinimumEgressBatchSize is the minimum allowed egress tracker batch size (10 MiB).
const DefaultMinimumEgressBatchSize int64 = 10 * 1024 * 1024

// DefaultPLCDirectory is the did:plc directory endpoint used when none is
// configured (an omitted or empty ucan.plc_directory value falls back to it).
const DefaultPLCDirectory = "https://plc.directory"

// Key is a configuration key path used with Viper.
type Key string

// PDP Piece (dynamic - can change at runtime)
const (
	PieceMaxPaddedSize Key = "pdp.piece.max_padded_size"
)

// PDP Aggregation - Settle
const (
	SettleMaxTasks Key = "pdp.aggregation.settle.max_tasks"
)

// PDP Aggregation - CommP
const (
	CommPJobQueueWorkers    Key = "pdp.aggregation.commp.job_queue.workers"
	CommPJobQueueRetries    Key = "pdp.aggregation.commp.job_queue.retries"
	CommPJobQueueRetryDelay Key = "pdp.aggregation.commp.job_queue.retry_delay"
	// CommPDelay is dynamic - can change at runtime.
	CommPDelay Key = "pdp.aggregation.commp.delay"
	// CommPMaxTasks defaults to zero: size from the CPU quota at start.
	CommPMaxTasks Key = "pdp.aggregation.commp.max_tasks"
	CommPInline   Key = "pdp.aggregation.commp.inline"
)

// PDP Aggregation - Aggregator
const (
	AggregatorJobQueueWorkers    Key = "pdp.aggregation.aggregator.job_queue.workers"
	AggregatorJobQueueRetries    Key = "pdp.aggregation.aggregator.job_queue.retries"
	AggregatorJobQueueRetryDelay Key = "pdp.aggregation.aggregator.job_queue.retry_delay"
	// AggregatorMinAggregateSize is dynamic - can change at runtime.
	AggregatorMinAggregateSize Key = "pdp.aggregation.aggregator.min_aggregate_size"
)

// PDP Aggregation - Manager (poll_interval and batch_size are dynamic - can
// change at runtime)
const (
	ManagerPollInterval Key = "pdp.aggregation.manager.poll_interval"
	ManagerBatchSize    Key = "pdp.aggregation.manager.batch_size"
	// ManagerMaxTasks is read at start, unlike the two above.
	ManagerMaxTasks           Key = "pdp.aggregation.manager.max_tasks"
	ManagerJobQueueWorkers    Key = "pdp.aggregation.manager.job_queue.workers"
	ManagerJobQueueRetries    Key = "pdp.aggregation.manager.job_queue.retries"
	ManagerJobQueueRetryDelay Key = "pdp.aggregation.manager.job_queue.retry_delay"
)

// UCAN service
const (
	UCANPLCDirectory Key = "ucan.plc_directory"
)

// PDP Gas Fee Limits (dynamic - can change at runtime)
const (
	GasMaxFeeProve         Key = "pdp.gas.max_fee.prove"
	GasMaxFeeProvingPeriod Key = "pdp.gas.max_fee.proving_period"
	GasMaxFeeProvingInit   Key = "pdp.gas.max_fee.proving_init"
	GasMaxFeeAddRoots      Key = "pdp.gas.max_fee.add_roots"
	GasMaxFeeDefault       Key = "pdp.gas.max_fee.default"
	GasRetryWait           Key = "pdp.gas.retry_wait"
)

// PDP piece removal
const (
	RemovalMaxBatchSize Key = "pdp.removal.max_batch_size"
)

var defaultValues = map[Key]any{
	PieceMaxPaddedSize: piecesize.DefaultMaxPaddedSize,

	RemovalMaxBatchSize: app.DefaultRemovalMaxBatchSize,

	SettleMaxTasks: app.DefaultSettleMaxTasks,

	CommPJobQueueWorkers:    runtime.NumCPU(),
	CommPJobQueueRetries:    50,
	CommPJobQueueRetryDelay: 10 * time.Second,
	CommPDelay:              commp.DefaultDelay,
	CommPMaxTasks:           uint(0),
	CommPInline:             false,

	AggregatorJobQueueWorkers:    runtime.NumCPU(),
	AggregatorJobQueueRetries:    50,
	AggregatorJobQueueRetryDelay: 10 * time.Second,
	AggregatorMinAggregateSize:   aggregator.DefaultMinAggregateSize,

	ManagerPollInterval:       30 * time.Second,
	ManagerBatchSize:          10,
	ManagerMaxTasks:           app.DefaultAddRootsMaxTasks,
	ManagerJobQueueWorkers:    3,
	ManagerJobQueueRetries:    50,
	ManagerJobQueueRetryDelay: time.Minute,

	UCANPLCDirectory: DefaultPLCDirectory,
}

// SetDefaults sets all viper defaults for configuration.
// Called before viper.Unmarshal() to ensure defaults are available.
func SetDefaults() {
	for k, v := range defaultValues {
		viper.SetDefault(string(k), v)
	}
}
