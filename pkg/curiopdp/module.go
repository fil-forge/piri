package curiopdp

import (
	"context"
	"fmt"

	"go.uber.org/fx"

	"github.com/filecoin-project/curio/alertmanager/curioalerting"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/lib/chainsched"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/tasks/message"
	"github.com/filecoin-project/curio/tasks/pay"
	"github.com/filecoin-project/curio/tasks/pdpv0"

	"github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/service"
	"github.com/fil-forge/piri/pkg/pdp/types"
	"github.com/fil-forge/piri/pkg/store/blobstore"
)

// taskGroup is the fx group collecting every harmonytask.TaskInterface the engine runs.
const taskGroup = `group:"curio_harmonytasks"`

// MachineIDTag names the string that identifies this node to the task engine.
// The graph that includes Module provides it; it must be unique per node and
// stable across restarts.
const MachineIDTag = `name:"harmony_machine_id"`

// Module wires Curio's pdpv0 PDP pipeline (harmonytask scheduler + init/next
// proving-period + prove tasks) into Piri, backed by Piri's S3 blobstore, eth
// client, and Lotus node. Requires Postgres (see ProvideHarmonyDB).
//
// Consumes from Piri's existing graph: ethchain.EthClient, service.ChainClient,
// blobstore.Blobstore, types.PieceResolverAPI, app.StorageConfig, and the string named by
// MachineIDTag.
//
// Deferred to e2e/devnet: provisioning the signing key into eth_keys and
// validating the watcher trigger chain end-to-end.
var Module = fx.Module("curio-pdp",
	senderProviders,
	fx.Provide(
		provideAlerting,
		provideWatcher,
		provideNextPPChainAPI,
		provideProveChainAPI,
		provideS3PieceReader,
		provideProofCache,

		// Tasks — each collected into the engine's task group.
		fx.Annotate(provideInitTask, fx.ResultTags(taskGroup)),
		fx.Annotate(provideNextTask, fx.ResultTags(taskGroup)),
		fx.Annotate(provideProveTask, fx.ResultTags(taskGroup)),
		fx.Annotate(provideSaveCacheTask, fx.ResultTags(taskGroup)),
		fx.Annotate(provideSettleTask, fx.ResultTags(taskGroup)),
		fx.Annotate(provideProcessDeletionsTask, fx.ResultTags(taskGroup)),
	),
	fx.Invoke(provisionPDPState),
	// Before startPipeline: the chain head handler must be added to the
	// chain scheduler before it runs.
	fx.Invoke(registerPDPMetrics),
	fx.Invoke(startPipeline),
)

// SenderModule runs only Curio's Ethereum sender and the watcher that records
// receipts in message_waits_eth, over the same database, eth_keys checks and
// machine identity as Module. Its task engine has no proving, aggregation or
// settlement tasks, so nothing else sends from the pdp key while it runs.
// piri wallet rotate-worker uses it to change the registry worker.
//
// Consumes ethchain.EthClient, service.ChainClient, app.StorageConfig,
// app.PDPServiceConfig, *wallet.LocalWallet and the string named by
// MachineIDTag.
var SenderModule = fx.Module("curio-pdp-sender",
	senderProviders,
	fx.Invoke(provisionPDPState),
	fx.Invoke(startMessageWatcher),
)

// senderProviders build what both modules share: the database, the chain
// scheduler, Curio's sender and its send task, the registry worker check and
// the task engine, which consumes the whole task group.
var senderProviders = fx.Provide(
	ProvideHarmonyDB,
	service.ProvideServiceLabel,
	provideChainSched,
	provideSenderBundle,
	provideSender,
	checkRegistryWorker,
	fx.Annotate(provideSendTask, fx.ResultTags(taskGroup)),
	fx.Annotate(provideEngine, fx.ParamTags("", "", MachineIDTag, taskGroup, "")),
)

// SetContractAddresses installs Piri's configured PDP contract addresses into
// Curio's contract package. Call it once at startup, before building the fx app —
// the pdpv0 task constructors resolve addresses eagerly during fx construction.
// Curio then resolves addresses from Piri's config instead of its network build
// tag / CURIO_DEVNET_* env vars.
func SetContractAddresses(cfg app.PDPServiceConfig) {
	contract.SetAddresses(contract.Addresses{
		PDPVerifier:     cfg.Contracts.Verifier,
		FWSService:      cfg.Contracts.Service,
		ServiceRegistry: cfg.Contracts.ProviderRegistry,
		USDFC:           cfg.Contracts.USDFCToken,
	})
}

// --- external-dependency adapters (Curio concrete types over Piri's services) ---

// provideChainSched: Curio's chain scheduler over Piri's Lotus node. Piri exposes
// its Lotus client as service.ChainClient (not raw api.FullNode), which carries
// ChainHead+ChainNotify (satisfies chainsched.NodeAPI) plus the randomness call.
func provideChainSched(n service.ChainClient) *chainsched.CurioChainSched { return chainsched.New(n) }

// provideAlerting: Piri has no alerting subsystem, so PDP components that require a
// curioalerting.AlertingInterface get a sink that logs each event at error
// level, such as Curio's PDP worker wallet mismatch, and drops conditions.
func provideAlerting() curioalerting.AlertingInterface { return logAlerting{} }

// provideWatcher: the async ordered PDPv0 chain watcher. It registers a handler on
// the chain scheduler at construction; the pdpv0 tasks register their per-tipset
// callbacks on it, and startPipeline runs it once all callbacks are registered.
func provideWatcher(db *harmonydb.DB, ec ethchain.EthClient, cs *chainsched.CurioChainSched, al curioalerting.AlertingInterface) *pdpv0.Watcher {
	return pdpv0.NewPDPv0Watcher(db, ec, cs, al)
}

// The proving tasks' chain APIs are satisfied by service.ChainClient too.
func provideNextPPChainAPI(n service.ChainClient) pdpv0.NextProvingPeriodTaskChainApi { return n }
func provideProveChainAPI(n service.ChainClient) pdpv0.ProveTaskChainApi              { return n }

// senderBundle keeps the (SenderETH, SendTaskETH) pair together.
type senderBundle struct {
	sender   *message.SenderETH
	sendTask *message.SendTaskETH
}

func provideSenderBundle(c ethchain.EthClient, db *harmonydb.DB) *senderBundle {
	s, st := message.NewSenderETH(c, db)
	return &senderBundle{sender: s, sendTask: st}
}

func provideSender(b *senderBundle) *message.SenderETH          { return b.sender }
func provideSendTask(b *senderBundle) harmonytask.TaskInterface { return b.sendTask }

func provideS3PieceReader(store blobstore.Blobstore, resolver types.PieceResolverAPI) pdpv0.PieceReader {
	return NewS3PieceReader(store, resolver)
}

// provideProofCache stores the proof cache layers in Piri's Postgres. The prove
// task proves a sub-piece above 32 MiB padded only from its cached layer, and
// the save-cache task builds that layer.
func provideProofCache(db *harmonydb.DB) pdpv0.ProofCacheStore { return newProofCacheStore(db) }

// --- pdpv0 pipeline tasks ---

func provideInitTask(db *harmonydb.DB, ec ethchain.EthClient, fil pdpv0.NextProvingPeriodTaskChainApi, w *pdpv0.Watcher, s *message.SenderETH) harmonytask.TaskInterface {
	return pdpv0.NewInitProvingPeriodTask(db, ec, fil, w, s)
}

func provideNextTask(db *harmonydb.DB, ec ethchain.EthClient, fil pdpv0.NextProvingPeriodTaskChainApi, w *pdpv0.Watcher, s *message.SenderETH) harmonytask.TaskInterface {
	return pdpv0.NewNextProvingPeriodTask(db, ec, fil, w, s)
}

func provideSaveCacheTask(db *harmonydb.DB, pr pdpv0.PieceReader, pc pdpv0.ProofCacheStore) harmonytask.TaskInterface {
	return &saveCacheTask{TaskPDPSaveCache: pdpv0.NewTaskPDPSaveCache(db, pr, pc), db: db}
}

func provideProveTask(db *harmonydb.DB, ec ethchain.EthClient, fil pdpv0.ProveTaskChainApi, w *pdpv0.Watcher, s *message.SenderETH, pr pdpv0.PieceReader, pc pdpv0.ProofCacheStore) harmonytask.TaskInterface {
	return pdpv0.NewProveTask(db, ec, fil, w, s, pr, pc)
}

// provideSettleTask: Curio's autonomous payment-rail settlement task (periodic singleton).
func provideSettleTask(db *harmonydb.DB, ec ethchain.EthClient, s *message.SenderETH, al curioalerting.AlertingInterface) harmonytask.TaskInterface {
	return pay.NewSettleTask(db, ec, s, al)
}

// provideProcessDeletionsTask drains a dataset's scheduled piece removals with
// processPieceDeletions. PDPVerifier 3.5.0 reverts nextProvingPeriod while that
// queue is not empty.
func provideProcessDeletionsTask(db *harmonydb.DB, ec ethchain.EthClient, fil service.ChainClient, w *pdpv0.Watcher, s *message.SenderETH) harmonytask.TaskInterface {
	return pdpv0.NewProcessDeletionsTask(db, ec, fil, w, s)
}

// --- engine + pipeline startup ---

// resourceInspector reports machine resources for the harmonytask scheduler. Piri
// never has a GPU, so it reports zero GPUs; CPU and RAM come from resources.System
// (the FFI-free probe) so the scheduler sizes work correctly.
type resourceInspector struct{}

func (resourceInspector) GetResources() (resources.Resources, error) { return resources.System(0) }

// provideEngine registers this node in harmony_machines under machineID and
// starts the task engine. harmonytask calls the value a host-and-port, but the
// engine Piri embeds only stores and compares it: it keys the machine row,
// cordon and restart requests, and the completed-by column of task history.
// It takes the result of checkRegistryWorker so that check runs first: the
// engine recovers and starts pending tasks as it is built.
func provideEngine(lc fx.Lifecycle, db *harmonydb.DB, machineID string, tasks []harmonytask.TaskInterface, _ registryWorkerChecked) (*harmonytask.TaskEngine, error) {
	// Piri runs a single machine, so it opens no peer connections: a nil
	// connector makes harmonytask use its no-op one.
	eng, err := harmonytask.New(db, tasks, machineID, nil, resourceInspector{})
	if err != nil {
		return nil, err
	}
	lc.Append(fx.Hook{OnStop: func(context.Context) error {
		eng.GracefullyTerminate()
		return nil
	}})
	return eng, nil
}

// startPipeline registers the chain watchers that drive the pipeline and starts the
// chain scheduler and the pdpv0 watcher. Depends on the engine so all task watchers
// are registered before the pdpv0 watcher starts consuming tipsets.
func startPipeline(lc fx.Lifecycle, db *harmonydb.DB, ec ethchain.EthClient, cs *chainsched.CurioChainSched, w *pdpv0.Watcher, eng *harmonytask.TaskEngine) error {
	// Watcher callback that advances dataset state (inserts init proving-period work, etc.).
	pdpv0.NewDataSetWatch(w)
	// Curio's payment-settlement confirmation watcher (registers on the pdpv0 watcher).
	pay.NewSettleWatcher(w)
	// Reconciles proving periods whose nextProvingPeriod reverted or was lost.
	pdpv0.NewProvingPeriodWatcher(w)
	// Tracks in-flight processPieceDeletions messages for the deletion-drain task.
	pdpv0.NewProcessDeletionsWatcher(w)
	// Watches message_waits_eth and records tx receipts / tx_success — required for
	// the sender's WaitForConfirmation (provider registration, create, addPieces).
	if _, err := message.NewMessageWatcherEth(db, eng, cs, ec); err != nil {
		return fmt.Errorf("starting eth message watcher: %w", err)
	}
	// TODO(e2e): register the remaining pdpv0 watchers for the full trigger chain.

	lc.Append(fx.Hook{OnStart: func(context.Context) error {
		// Start the pdpv0 watcher first (all AddWatcher calls are done by now), then
		// the chain scheduler that feeds tipsets into it.
		w.Run(context.Background())
		go cs.Run(context.Background())
		return nil
	}})
	return nil
}

// startMessageWatcher starts the receipt watcher and the chain scheduler that
// feeds it, for a graph without the pdpv0 pipeline.
func startMessageWatcher(lc fx.Lifecycle, db *harmonydb.DB, ec ethchain.EthClient, cs *chainsched.CurioChainSched, eng *harmonytask.TaskEngine) error {
	if _, err := message.NewMessageWatcherEth(db, eng, cs, ec); err != nil {
		return fmt.Errorf("starting eth message watcher: %w", err)
	}
	lc.Append(fx.Hook{OnStart: func(context.Context) error {
		go cs.Run(context.Background())
		return nil
	}})
	return nil
}

// logAlerting is the curioalerting.AlertingInterface for Curio components that
// require one. Piri has no alerting subsystem, so events go to the log at
// error level, where log-based alerting can find them.
type logAlerting struct{}

func (logAlerting) EmitEvent(_ context.Context, e curioalerting.AlertEvent) error {
	log.Errorw("curio alert", "system", e.System, "subsystem", e.Subsystem, "message", e.Message, "context", e.Context)
	return nil
}
func (logAlerting) ActivateCondition(context.Context, curioalerting.AlertCondition, string) error {
	return nil
}
func (logAlerting) ResolveCondition(context.Context, curioalerting.AlertCondition) error {
	return nil
}
