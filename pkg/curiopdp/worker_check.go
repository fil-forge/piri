package curiopdp

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/fx"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/pdp/roles"
)

// registryCheckTimeout bounds the start-up read of the registry.
const registryCheckTimeout = 30 * time.Second

// registryWorkerChecked is the result of checkRegistryWorker. provideEngine
// takes it, so the check runs before harmonytask.New recovers and starts tasks
// that would send from the eth_keys pdp key.
type registryWorkerChecked struct{}

type workerCheckParams struct {
	fx.In

	DB       *harmonydb.DB
	Eth      ethchain.EthClient
	Rotation *RotationTarget `optional:"true"`
}

// checkRegistryWorker refuses to start the node when the eth_keys pdp key maps
// to an active provider whose registry worker is another address. That is the
// state a worker rotation leaves when it stops after changeServiceProvider
// lands and before the key swap: every message from the old key would revert,
// and Curio defers a data set for a day after a failed nextProvingPeriod.
//
// A node with no pdp key yet, an unregistered key, or a registry that cannot
// be read starts as before; provisionPDPState checks the keys themselves.
func checkRegistryWorker(p workerCheckParams) (registryWorkerChecked, error) {
	ctx, cancel := context.WithTimeout(context.Background(), registryCheckTimeout)
	defer cancel()

	var stored []string
	if err := p.DB.Select(ctx, &stored, `SELECT address FROM eth_keys WHERE role = 'pdp'`); err != nil {
		return registryWorkerChecked{}, fmt.Errorf("reading pdp eth_keys: %w", err)
	}
	if len(stored) != 1 {
		return registryWorkerChecked{}, nil
	}
	info, err := roles.ProviderByLocalKey(ctx, p.DB, p.Eth)
	if err != nil {
		log.Warnw("could not read the registry to check the pdp key is the provider's worker; starting anyway", "error", err)
		return registryWorkerChecked{}, nil
	}
	var rotatingTo *common.Address
	if p.Rotation != nil {
		rotatingTo = &p.Rotation.Address
	}
	return registryWorkerChecked{}, registryWorkerMismatch(common.HexToAddress(stored[0]), info, rotatingTo)
}

// registryWorkerMismatch returns an error when info is an active provider whose
// worker is neither local, the eth_keys pdp key, nor rotatingTo, the key a
// rotation in progress is moving to.
func registryWorkerMismatch(local common.Address, info contract.ServiceProviderRegistryServiceProviderInfoView, rotatingTo *common.Address) error {
	if info.ProviderId == nil || info.ProviderId.Sign() == 0 || !info.Info.IsActive {
		return nil
	}
	worker := info.Info.ServiceProvider
	if worker == local || (rotatingTo != nil && worker == *rotatingTo) {
		return nil
	}
	return fmt.Errorf("eth_keys holds pdp key %s but the registry worker of provider %s is %s, so the registry would reject every proving message; finish the rotation with 'piri wallet rotate-worker' and the wallet file of %s",
		local.Hex(), info.ProviderId, worker.Hex(), worker.Hex())
}
