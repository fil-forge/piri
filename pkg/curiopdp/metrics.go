package curiopdp

import (
	"context"
	"fmt"
	"math/big"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/curiostorage/harmonyquery"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/lib/chainsched"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/lib/proof"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/tasks/tasknames"
	chaintypes "github.com/filecoin-project/lotus/chain/types"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/fx"

	"github.com/fil-forge/piri/pkg/pdp/types"
)

// metricsQueryTimeout bounds each database read made while collecting, so a
// slow or unreachable database delays a collection instead of stalling it.
// Each query gets its own timeout.
const metricsQueryTimeout = 5 * time.Second

// taskHistoryOverlap is how far before the previous read the next read of
// harmony_task_history starts. A row's work_end is taken before the insert
// commits, so a row can become visible after a read that started later than
// its work_end; the overlap re-reads that window. Taking the max again is
// harmless.
const taskHistoryOverlap = 10 * time.Minute

// provingTaskNames are the harmonytask names whose last success is exported.
var provingTaskNames = []string{
	tasknames.PDPv0_Prove,
	tasknames.PDPv0_ProvPeriod,
	tasknames.PDPv0_InitPP,
	tasknames.PDPv0_ProcDel,
}

// chainHead holds the last tipset the chain scheduler applied. update runs
// synchronously in the scheduler's loop, so it only stores atomics.
type chainHead struct {
	seen      atomic.Bool
	epoch     atomic.Int64
	timestamp atomic.Int64 // unix seconds
}

func (h *chainHead) update(_ context.Context, _, apply *chaintypes.TipSet) error {
	if apply == nil {
		return nil
	}
	h.epoch.Store(int64(apply.Height()))
	h.timestamp.Store(int64(apply.MinTimestamp()))
	h.seen.Store(true)
	return nil
}

// load reports the last applied head, and false before the first one.
func (h *chainHead) load() (epoch, timestamp int64, ok bool) {
	if !h.seen.Load() {
		return 0, 0, false
	}
	return h.epoch.Load(), h.timestamp.Load(), true
}

// proofSetState is one proof set's proving schedule, whether Curio has given
// up proving it, and whether a scheduled-removal drain is pending for it,
// from pdp_data_sets and pdpv0_deletion_drain.
type proofSetState struct {
	ID              int64  `db:"id"`
	ProveAtEpoch    *int64 `db:"prove_at_epoch"`
	ChallengeWindow *int64 `db:"challenge_window"`
	ProvingPeriod   *int64 `db:"proving_period"`
	// UnrecoverableEpoch is set once Curio has given up proving the set.
	UnrecoverableEpoch *int64 `db:"unrecoverable_proving_failure_epoch"`
	// DrainQueuedAt is when the set was queued to drain scheduled piece
	// removals; nil when none is queued. PDPVerifier 3.5.0 rejects
	// nextProvingPeriod until the drain finishes.
	DrainQueuedAt *time.Time `db:"drain_queued_at"`
	// LastProvenEpoch is the epoch PDPVerifier last accepted a proof for the
	// set, read from the chain rather than the database; nil when the read
	// failed or the set is unrecoverable.
	LastProvenEpoch *int64 `db:"-"`
	// RetryEpoch is set when Curio has deferred the set's proving after a
	// failed nextProvingPeriod or init message, as one sent from a key the
	// registry no longer names as worker; nil when proving is not deferred.
	RetryEpoch *int64 `db:"proving_retry_epoch"`
	// UntrackedAddPiecesEpoch is the epoch the set's oldest addPieces transaction
	// confirmed at, among those that succeeded on chain but whose pieces
	// Curio has not recorded (add_message_ok TRUE, pieces_added FALSE); nil
	// when there are none.
	UntrackedAddPiecesEpoch *int64 `db:"untracked_add_pieces_confirmed_epoch"`
}

// balanceReader reads an address's FIL balance. Curio's EthClient implements
// it.
type balanceReader interface {
	BalanceAt(ctx context.Context, account common.Address, blockNumber *big.Int) (*big.Int, error)
}

// lastProvenReader reads when PDPVerifier last accepted a proof for a proof
// set. Curio's PDPVerifier binding implements it.
type lastProvenReader interface {
	GetDataSetLastProvenEpoch(opts *bind.CallOpts, setID *big.Int) (*big.Int, error)
}

// pdpMetricsSource reads what the PDP gauges report from the database.
type pdpMetricsSource interface {
	// proofSets returns every proof set this node proves.
	proofSets(ctx context.Context) ([]proofSetState, error)
	// lastTaskSuccesses returns, per task name, when a run of it last
	// completed without a retryable error on this node. Names without one
	// are absent.
	lastTaskSuccesses(ctx context.Context) (map[string]time.Time, error)
	// poolStat returns a snapshot of the database connection pool.
	poolStat() harmonyquery.PoolStat
	// oldestPendingProofCache returns how long the oldest piece whose proof
	// cache layer the save-cache task has yet to check has been parked, zero
	// when none waits.
	oldestPendingProofCache(ctx context.Context) (time.Duration, error)
	// pendingRemovals returns how many released blobs wait in
	// pdp_pending_piece_removals and how long ago the oldest was requested,
	// zero when none waits.
	pendingRemovals(ctx context.Context) (pendingRemovals, error)
	// workerBalance returns the eth_keys pdp key, which pays the gas of every
	// PDP message, and its balance in attoFIL; ok is false when eth_keys does
	// not hold exactly one pdp key.
	workerBalance(ctx context.Context) (addr common.Address, balance *big.Int, ok bool, err error)
}

// dbMetricsSource is pdpMetricsSource over the harmony database, plus
// PDPVerifier for each proof set's last proven epoch.
type dbMetricsSource struct {
	db       *harmonydb.DB
	verifier lastProvenReader
	// balances reads the worker's balance; nil leaves the balance unreported.
	balances balanceReader
	service  string
	host     string

	mu sync.Mutex
	// since is where the next task history read starts; zero until the
	// first read succeeds.
	since time.Time
	// last accumulates the latest success per task name across reads.
	last map[string]time.Time
	now  func() time.Time
}

func newDBMetricsSource(db *harmonydb.DB, service, host string, verifier lastProvenReader) *dbMetricsSource {
	return &dbMetricsSource{
		db:       db,
		verifier: verifier,
		service:  service,
		host:     host,
		last:     map[string]time.Time{},
		now:      time.Now,
	}
}

func (s *dbMetricsSource) proofSets(ctx context.Context) ([]proofSetState, error) {
	var rows []proofSetState
	// Curio's trigger on message_waits_eth sets add_message_ok once an add
	// succeeds on chain, and the receipt watcher sets pieces_added once it
	// has recorded the pieces from the receipt, normally on the next chain
	// head. The untracked adds are read through
	// idx_pdp_data_set_piece_adds_unprocessed.
	if err := s.db.Select(ctx, &rows, `
		SELECT d.id, d.prove_at_epoch, d.challenge_window, d.proving_period,
		       d.unrecoverable_proving_failure_epoch, d.proving_retry_epoch,
		       dd.created_at AS drain_queued_at,
		       ua.confirmed_epoch AS untracked_add_pieces_confirmed_epoch
		FROM pdp_data_sets d
		LEFT JOIN pdpv0_deletion_drain dd ON dd.data_set = d.id
		LEFT JOIN (
			SELECT a.data_set, min(w.confirmed_block_number) AS confirmed_epoch
			FROM pdp_data_set_piece_adds a
			JOIN message_waits_eth w ON w.signed_tx_hash = a.add_message_hash
			WHERE a.add_message_ok = TRUE AND a.pieces_added = FALSE
			GROUP BY a.data_set
		) ua ON ua.data_set = d.id
		WHERE d.service = $1
		ORDER BY d.id`, s.service); err != nil {
		return nil, fmt.Errorf("reading proof sets: %w", err)
	}
	for i := range rows {
		if rows[i].UnrecoverableEpoch != nil {
			continue
		}
		epoch, err := s.verifier.GetDataSetLastProvenEpoch(contract.EthCallOpts(ctx), big.NewInt(rows[i].ID))
		if err != nil {
			log.Warnw("reading proof set's last proven epoch", "proof_set", rows[i].ID, "error", err)
			continue
		}
		e := epoch.Int64()
		rows[i].LastProvenEpoch = &e
	}
	return rows, nil
}

// lastTaskSuccesses reads harmony_task_history incrementally: the table is
// never pruned, so rather than search all of it on every collection, each
// read only covers rows ending after the previous read started (less
// taskHistoryOverlap), and the results accumulate. Each task name is read
// with its own newest-first, single-row query so that the first, unbounded
// read walks the work_end index rather than aggregating every matching row.
//
// harmonytask records result = TRUE whenever a task's Do returns done with no
// error, which for the PDP tasks includes runs that gave up or handled a
// failure themselves; see the metric's description.
func (s *dbMetricsSource) poolStat() harmonyquery.PoolStat {
	return s.db.Stat()
}

func (s *dbMetricsSource) workerBalance(ctx context.Context) (common.Address, *big.Int, bool, error) {
	if s.balances == nil {
		return common.Address{}, nil, false, nil
	}
	var keys []string
	if err := s.db.Select(ctx, &keys, `SELECT address FROM eth_keys WHERE role = 'pdp'`); err != nil {
		return common.Address{}, nil, false, fmt.Errorf("reading the pdp key: %w", err)
	}
	if len(keys) != 1 {
		return common.Address{}, nil, false, nil
	}
	addr := common.HexToAddress(keys[0])
	balance, err := s.balances.BalanceAt(ctx, addr, nil)
	if err != nil {
		return common.Address{}, nil, false, fmt.Errorf("reading the balance of %s: %w", addr.Hex(), err)
	}
	return addr, balance, true, nil
}

func (s *dbMetricsSource) oldestPendingProofCache(ctx context.Context) (time.Duration, error) {
	var ages []float64
	// A piece waits until the save-cache task has checked its layer, or built
	// one that was missing, whether or not a task has claimed it. A waiting
	// piece that has a layer counts too: the prove task flags a piece again
	// when its layer fails validation. pdpv0's scheduler claims every waiting
	// piece within seconds, queuing a task for each however many can run, so
	// most of a backlog is claimed, and a task that hangs or keeps failing
	// holds its claim until the engine drops it. Walks
	// idx_pdp_piecerefs_needs_save_cache, oldest first, and stops at the first
	// piece above Curio's cache threshold; pdpv0 clears the flag on smaller
	// pieces without building a layer.
	if err := s.db.Select(ctx, &ages, `
		SELECT extract(epoch FROM now() - pr.created_at)::double precision
		FROM pdp_piecerefs pr
		JOIN parked_piece_refs pprf ON pprf.ref_id = pr.piece_ref
		JOIN parked_pieces pp ON pp.id = pprf.piece_id
		WHERE pr.needs_save_cache = TRUE
		  AND pp.piece_padded_size > $1
		ORDER BY pr.created_at
		LIMIT 1`, int64(proof.MIN_PADDED_PIECE_SIZE_FOR_CACHE)); err != nil {
		return 0, fmt.Errorf("reading the oldest piece waiting for its proof cache layer to be checked: %w", err)
	}
	if len(ages) == 0 {
		return 0, nil
	}
	return time.Duration(ages[0] * float64(time.Second)), nil
}

// pendingRemovals is the removal sweep's backlog.
type pendingRemovals struct {
	Count  int64
	Oldest time.Duration
}

func (s *dbMetricsSource) pendingRemovals(ctx context.Context) (pendingRemovals, error) {
	var count int64
	var oldestSeconds float64
	if err := s.db.QueryRow(ctx, `
		SELECT count(*),
		       coalesce(extract(epoch FROM now() - min(requested_at)), 0)::double precision
		FROM pdp_pending_piece_removals`).Scan(&count, &oldestSeconds); err != nil {
		return pendingRemovals{}, fmt.Errorf("reading pending piece removals: %w", err)
	}
	return pendingRemovals{Count: count, Oldest: time.Duration(oldestSeconds * float64(time.Second))}, nil
}

func (s *dbMetricsSource) lastTaskSuccesses(ctx context.Context) (map[string]time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	started := s.now()
	for _, name := range provingTaskNames {
		var rows []struct {
			WorkEnd time.Time `db:"work_end"`
		}
		qctx, cancel := context.WithTimeout(ctx, metricsQueryTimeout)
		err := s.db.Select(qctx, &rows, `
			SELECT work_end
			FROM harmony_task_history
			WHERE result = TRUE
			  AND completed_by_host_and_port = $1
			  AND name = $2
			  AND work_end > $3
			ORDER BY work_end DESC
			LIMIT 1`, s.host, name, s.since.UTC())
		cancel()
		if err != nil {
			return nil, fmt.Errorf("reading task history for %s: %w", name, err)
		}
		if len(rows) == 1 && rows[0].WorkEnd.After(s.last[name]) {
			s.last[name] = rows[0].WorkEnd
		}
	}
	s.since = started.Add(-taskHistoryOverlap)

	out := make(map[string]time.Time, len(s.last))
	for k, v := range s.last {
		out[k] = v
	}
	return out, nil
}

// startPDPMetrics exports the chain head the PDP pipeline last saw, the
// proving schedule and Curio's recorded proving failure state of this node's
// proof sets, and when the proving tasks last ran to completion. Together
// they let an alert tell a node whose chain view has stopped advancing, or
// whose proving is failing, from a healthy one; no fault is computed here.
// None of it is confirmed on-chain state.
//
// head is fed by a chain scheduler handler (see registerPDPMetrics); nothing
// is observed for it until the first tipset arrives. The proof set and task
// gauges are read from src on each collection; a failed read is logged and
// that collection skips the gauges it feeds.
//
// The pool instruments report pgx's own counters for the harmonydb pool every
// PDP task and blob/accept share, so a pool too small for the load shows up as
// acquires that waited and the time they spent waiting. They are read from the
// pool in memory and cannot fail.
func startPDPMetrics(ctx context.Context, meter metric.Meter, head *chainHead, src pdpMetricsSource) error {
	headEpoch, err := meter.Int64ObservableGauge(
		"piri_chain_head_epoch",
		metric.WithDescription("Epoch of the last tipset the PDP chain scheduler applied"),
		metric.WithUnit("{epoch}"),
	)
	if err != nil {
		return fmt.Errorf("create chain head epoch gauge: %w", err)
	}
	headTimestamp, err := meter.Int64ObservableGauge(
		"piri_chain_head_timestamp_seconds",
		metric.WithDescription("Timestamp (unix seconds) of the last tipset the PDP chain scheduler applied"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return fmt.Errorf("create chain head timestamp gauge: %w", err)
	}
	nextChallenge, err := meter.Int64ObservableGauge(
		"piri_pdp_proofset_next_challenge_epoch",
		metric.WithDescription("Challenge epoch Curio scheduled for the proof set's current proving period (pdp_data_sets.prove_at_epoch), written when the scheduling transaction is sent; not confirmed chain state"),
		metric.WithUnit("{epoch}"),
	)
	if err != nil {
		return fmt.Errorf("create next challenge epoch gauge: %w", err)
	}
	challengeWindow, err := meter.Int64ObservableGauge(
		"piri_pdp_proofset_challenge_window_epochs",
		metric.WithDescription("Length of the proof set's challenge window"),
		metric.WithUnit("{epoch}"),
	)
	if err != nil {
		return fmt.Errorf("create challenge window gauge: %w", err)
	}
	provingPeriod, err := meter.Int64ObservableGauge(
		"piri_pdp_proofset_proving_period_epochs",
		metric.WithDescription("Length of the proof set's proving period"),
		metric.WithUnit("{epoch}"),
	)
	if err != nil {
		return fmt.Errorf("create proving period gauge: %w", err)
	}
	unrecoverable, err := meter.Int64ObservableGauge(
		"piri_pdp_proofsets_unrecoverable",
		metric.WithDescription("Number of this node's proof sets Curio has stopped proving after an unrecoverable failure (pdp_data_sets.unrecoverable_proving_failure_epoch set)"),
		metric.WithUnit("{proof_set}"),
	)
	if err != nil {
		return fmt.Errorf("create unrecoverable proof sets gauge: %w", err)
	}
	deferred, err := meter.Int64ObservableGauge(
		"piri_pdp_proofsets_deferred",
		metric.WithDescription("Number of this node's proof sets whose proving Curio has deferred after a failed nextProvingPeriod or init message (pdp_data_sets.proving_retry_epoch set). Curio retries about a day later, so a deferred set misses the proving periods in between"),
		metric.WithUnit("{proof_set}"),
	)
	if err != nil {
		return fmt.Errorf("create deferred proof sets gauge: %w", err)
	}
	workerBalance, err := meter.Float64ObservableGauge(
		"piri_pdp_worker_balance_fil",
		metric.WithDescription("FIL balance of the worker, the eth_keys pdp key that pays the gas of every PDP message, by address. A worker that cannot pay misses proving deadlines"),
		metric.WithUnit("FIL"),
	)
	if err != nil {
		return fmt.Errorf("create worker balance gauge: %w", err)
	}
	lastProven, err := meter.Int64ObservableGauge(
		"piri_pdp_proofset_last_proven_epoch",
		metric.WithDescription("Epoch at which PDPVerifier last accepted a proof for the proof set, read from the chain on each collection (getDataSetLastProvenEpoch). It advances once per proving period while proving works; a value more than a proving period behind the chain head means proofs are not landing, whatever the cause"),
		metric.WithUnit("{epoch}"),
	)
	if err != nil {
		return fmt.Errorf("create last proven epoch gauge: %w", err)
	}
	drainQueued, err := meter.Int64ObservableGauge(
		"piri_pdp_proofset_deletion_drain_queued_timestamp_seconds",
		metric.WithDescription("When the proof set was queued to drain its scheduled piece removals with processPieceDeletions (unix seconds; pdpv0_deletion_drain.created_at); absent when no drain is queued. PDPVerifier 3.5.0 rejects nextProvingPeriod until the drain finishes, so an old value means proving is blocked on it"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return fmt.Errorf("create deletion drain queued gauge: %w", err)
	}
	untrackedAddPieces, err := meter.Int64ObservableGauge(
		"piri_pdp_proofset_untracked_add_pieces_confirmed_epoch",
		metric.WithDescription("Epoch at which the proof set's oldest addPieces transaction that succeeded on chain but whose pieces Curio has not recorded was confirmed (pdp_data_set_piece_adds with add_message_ok TRUE and pieces_added FALSE); absent when there is none. Curio records an add on the next chain head, so an old value means it cannot read the receipt, and a new proof set waiting on it never starts proving"),
		metric.WithUnit("{epoch}"),
	)
	if err != nil {
		return fmt.Errorf("create untracked add pieces gauge: %w", err)
	}
	taskLastSuccess, err := meter.Int64ObservableGauge(
		"piri_pdp_task_last_success_timestamp_seconds",
		metric.WithDescription("When a run of a PDP task last finished on this node without a retryable error (unix seconds); for PDPv0_Prove this includes runs that missed the window, found proving disabled or had their proof rejected, so it does not mean a proof landed"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return fmt.Errorf("create task last success gauge: %w", err)
	}
	poolConns, err := meter.Int64ObservableGauge(
		"piri_pdp_db_pool_connections",
		metric.WithDescription("Open connections in the PDP pipeline's Postgres pool, by whether a caller holds them (acquired) or they wait unused (idle)"),
		metric.WithUnit("{connection}"),
	)
	if err != nil {
		return fmt.Errorf("create pool connections gauge: %w", err)
	}
	poolMaxConns, err := meter.Int64ObservableGauge(
		"piri_pdp_db_pool_max_connections",
		metric.WithDescription("Configured maximum size of the PDP pipeline's Postgres pool"),
		metric.WithUnit("{connection}"),
	)
	if err != nil {
		return fmt.Errorf("create pool max connections gauge: %w", err)
	}
	poolAcquires, err := meter.Int64ObservableCounter(
		"piri_pdp_db_pool_acquires",
		metric.WithDescription("Connections handed out by the PDP pipeline's Postgres pool"),
		metric.WithUnit("{acquire}"),
	)
	if err != nil {
		return fmt.Errorf("create pool acquires counter: %w", err)
	}
	poolAcquireSeconds, err := meter.Float64ObservableCounter(
		"piri_pdp_db_pool_acquire_seconds",
		metric.WithDescription("Time callers spent obtaining a connection from the PDP pipeline's Postgres pool, waiting or not"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return fmt.Errorf("create pool acquire seconds counter: %w", err)
	}
	poolAcquiresWaited, err := meter.Int64ObservableCounter(
		"piri_pdp_db_pool_acquires_waited",
		metric.WithDescription("Acquires from the PDP pipeline's Postgres pool that waited for a connection to be released or opened because none was free"),
		metric.WithUnit("{acquire}"),
	)
	if err != nil {
		return fmt.Errorf("create pool acquires waited counter: %w", err)
	}
	poolAcquireWaitSeconds, err := meter.Float64ObservableCounter(
		"piri_pdp_db_pool_acquire_wait_seconds",
		metric.WithDescription("Time those acquires spent waiting for a free connection"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return fmt.Errorf("create pool acquire wait seconds counter: %w", err)
	}
	poolAcquiresCancelled, err := meter.Int64ObservableCounter(
		"piri_pdp_db_pool_acquires_cancelled",
		metric.WithDescription("Acquires from the PDP pipeline's Postgres pool abandoned because the caller's context ended before a connection was free"),
		metric.WithUnit("{acquire}"),
	)
	if err != nil {
		return fmt.Errorf("create pool acquires cancelled counter: %w", err)
	}

	proofCacheOldest, err := meter.Float64ObservableGauge(
		"piri_pdp_proof_cache_pending_oldest_seconds",
		metric.WithDescription("How long ago the oldest parked piece above 32 MiB padded whose proof cache layer, which Curio needs to prove it, the PDPv0_SaveCache task has not yet checked, or built if missing, was parked; 0 when none waits"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return fmt.Errorf("create proof cache pending gauge: %w", err)
	}

	removalsPending, err := meter.Int64ObservableGauge(
		"piri_pdp_pending_piece_removals",
		metric.WithDescription("Released blobs whose removal has not finished (pdp_pending_piece_removals). Their bytes stay stored until the pipeline lets go of them and, for a blob proven on chain, its root is removed, which waits until every blob in the root is released"),
		metric.WithUnit("{blob}"),
	)
	if err != nil {
		return fmt.Errorf("create pending removals gauge: %w", err)
	}
	removalsOldest, err := meter.Float64ObservableGauge(
		"piri_pdp_pending_piece_removals_oldest_seconds",
		metric.WithDescription("How long ago the oldest blob still in pdp_pending_piece_removals was released; 0 when none waits"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return fmt.Errorf("create oldest pending removal gauge: %w", err)
	}

	reg, err := meter.RegisterCallback(
		func(ctx context.Context, o metric.Observer) error {
			if epoch, ts, ok := head.load(); ok {
				o.ObserveInt64(headEpoch, epoch)
				o.ObserveInt64(headTimestamp, ts)
			}

			qctx, cancel := context.WithTimeout(ctx, metricsQueryTimeout)
			sets, err := src.proofSets(qctx)
			cancel()
			if err != nil {
				log.Warnw("measuring proof sets", "error", err)
			} else {
				var unrecoverableCount, deferredCount int64
				for _, ps := range sets {
					if ps.UnrecoverableEpoch != nil {
						unrecoverableCount++
						continue
					}
					if ps.RetryEpoch != nil {
						deferredCount++
					}
					attrs := metric.WithAttributes(attribute.String("proof_set", strconv.FormatInt(ps.ID, 10)))
					if ps.LastProvenEpoch != nil {
						o.ObserveInt64(lastProven, *ps.LastProvenEpoch, attrs)
					}
					if ps.DrainQueuedAt != nil {
						o.ObserveInt64(drainQueued, ps.DrainQueuedAt.Unix(), attrs)
					}
					if ps.UntrackedAddPiecesEpoch != nil {
						o.ObserveInt64(untrackedAddPieces, *ps.UntrackedAddPiecesEpoch, attrs)
					}
					// The schedule is only reported while one is set.
					if ps.ProveAtEpoch == nil {
						continue
					}
					o.ObserveInt64(nextChallenge, *ps.ProveAtEpoch, attrs)
					if ps.ChallengeWindow != nil {
						o.ObserveInt64(challengeWindow, *ps.ChallengeWindow, attrs)
					}
					if ps.ProvingPeriod != nil {
						o.ObserveInt64(provingPeriod, *ps.ProvingPeriod, attrs)
					}
				}
				o.ObserveInt64(unrecoverable, unrecoverableCount)
				o.ObserveInt64(deferred, deferredCount)
			}

			qctx, cancel = context.WithTimeout(ctx, metricsQueryTimeout)
			addr, balance, ok, err := src.workerBalance(qctx)
			cancel()
			if err != nil {
				log.Warnw("measuring the worker balance", "error", err)
			} else if ok {
				fil, _ := new(big.Float).Quo(new(big.Float).SetInt(balance), big.NewFloat(1e18)).Float64()
				o.ObserveFloat64(workerBalance, fil, metric.WithAttributes(attribute.String("address", addr.Hex())))
			}

			pool := src.poolStat()
			o.ObserveInt64(poolConns, int64(pool.AcquiredConns), metric.WithAttributes(attribute.String("state", "acquired")))
			o.ObserveInt64(poolConns, int64(pool.IdleConns), metric.WithAttributes(attribute.String("state", "idle")))
			o.ObserveInt64(poolMaxConns, int64(pool.MaxConns))
			o.ObserveInt64(poolAcquires, pool.AcquireCount)
			o.ObserveFloat64(poolAcquireSeconds, pool.AcquireDuration.Seconds())
			o.ObserveInt64(poolAcquiresWaited, pool.EmptyAcquireCount)
			o.ObserveFloat64(poolAcquireWaitSeconds, pool.EmptyAcquireWaitTime.Seconds())
			o.ObserveInt64(poolAcquiresCancelled, pool.CanceledAcquireCount)

			qctx, cancel = context.WithTimeout(ctx, metricsQueryTimeout)
			oldest, err := src.oldestPendingProofCache(qctx)
			cancel()
			if err != nil {
				log.Warnw("measuring the proof cache backlog", "error", err)
			} else {
				o.ObserveFloat64(proofCacheOldest, oldest.Seconds())
			}

			qctx, cancel = context.WithTimeout(ctx, metricsQueryTimeout)
			removals, err := src.pendingRemovals(qctx)
			cancel()
			if err != nil {
				log.Warnw("measuring the piece removal backlog", "error", err)
			} else {
				o.ObserveInt64(removalsPending, removals.Count)
				o.ObserveFloat64(removalsOldest, removals.Oldest.Seconds())
			}

			// lastTaskSuccesses times out each of its queries itself.
			if last, err := src.lastTaskSuccesses(ctx); err != nil {
				log.Warnw("measuring PDP task history", "error", err)
			} else {
				for name, at := range last {
					o.ObserveInt64(taskLastSuccess, at.Unix(), metric.WithAttributes(attribute.String("task_name", name)))
				}
			}
			return nil
		},
		headEpoch,
		headTimestamp,
		nextChallenge,
		challengeWindow,
		provingPeriod,
		unrecoverable,
		deferred,
		workerBalance,
		lastProven,
		drainQueued,
		untrackedAddPieces,
		taskLastSuccess,
		poolConns,
		poolMaxConns,
		poolAcquires,
		poolAcquireSeconds,
		poolAcquiresWaited,
		poolAcquireWaitSeconds,
		poolAcquiresCancelled,
		proofCacheOldest,
		removalsPending,
		removalsOldest,
	)
	if err != nil {
		return fmt.Errorf("register PDP metrics callback: %w", err)
	}

	go func() {
		<-ctx.Done()
		if err := reg.Unregister(); err != nil {
			log.Warnw("failed to unregister PDP metrics callback", "error", err)
		}
	}()
	return nil
}

// registerPDPMetrics hooks the chain head tracker into the chain scheduler
// (which must happen before startPipeline runs it, hence at construction) and
// exports the PDP metrics for the life of the app on the global meter the
// serve command configures before wiring. Task history is filtered to the
// engine's own machine identity, which is how harmonytask records the node
// that completed a task.
func registerPDPMetrics(lc fx.Lifecycle, db *harmonydb.DB, ec ethchain.EthClient, cs *chainsched.CurioChainSched, eng *harmonytask.TaskEngine) error {
	head := &chainHead{}
	if err := cs.AddHandler(head.update); err != nil {
		return fmt.Errorf("registering chain head metrics handler: %w", err)
	}
	verifier, err := contract.NewPDPVerifier(contract.ContractAddresses().PDPVerifier, ec)
	if err != nil {
		return fmt.Errorf("binding PDPVerifier for metrics: %w", err)
	}
	src := newDBMetricsSource(db, types.ServiceLabel, eng.Host(), verifier)
	src.balances = ec

	ctx, cancel := context.WithCancel(context.Background())
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			meter := otel.GetMeterProvider().Meter("github.com/fil-forge/piri/pkg/curiopdp")
			return startPDPMetrics(ctx, meter, head, src)
		},
		OnStop: func(context.Context) error {
			cancel()
			return nil
		},
	})
	return nil
}
