package app

import (
	"go.uber.org/fx"

	"github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/curiopdp"
	"github.com/fil-forge/piri/pkg/fx/store/filesystem"
	"github.com/fil-forge/piri/pkg/wallet"
)

// RotationModule composes the graph `piri wallet rotate-worker` runs: the
// node's database, chain clients and wallet, and Curio's sender with only its
// send task and receipt watcher. No proving, aggregation or settlement task
// runs, so nothing sends from the old worker while the registry changes it.
func RotationModule(cfg app.AppConfig) fx.Option {
	return fx.Module("rotation",
		fx.Supply(cfg.Identity),
		fx.Supply(cfg.Storage),
		fx.Supply(cfg.Storage.KeyStore),
		fx.Supply(cfg.PDPService),
		chainClients,
		machineID,
		filesystem.KeyStoreModule,
		wallet.Module,
		curiopdp.SenderModule,
	)
}
