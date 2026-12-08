package curiopdp

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/fx"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/pdp/contract"

	appconfig "github.com/fil-forge/piri/pkg/config/app"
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
	Config   appconfig.PDPServiceConfig
	Rotation *RotationTarget `optional:"true"`
}

// checkRegistryWorker refuses to start the node when eth_keys holds more than
// one pdp key or a key other than pdp.owner_address, or when the eth_keys pdp
// key maps to an active provider whose registry worker is another address. That is the
// state a worker rotation leaves when it stops after changeServiceProvider
// lands and before the key swap: every message from the old key would revert,
// and Curio defers a data set for a day after a failed nextProvingPeriod.
//
// A node with no pdp key yet, an unregistered key, or a registry that cannot
// be read starts as before; provisionPDPState checks the wallet holds the key.
func checkRegistryWorker(p workerCheckParams) (registryWorkerChecked, error) {
	ctx, cancel := context.WithTimeout(context.Background(), registryCheckTimeout)
	defer cancel()

	var stored []string
	if err := p.DB.Select(ctx, &stored, `SELECT address FROM eth_keys WHERE role = 'pdp' ORDER BY address`); err != nil {
		return registryWorkerChecked{}, fmt.Errorf("reading pdp eth_keys: %w", err)
	}
	var rotatingTo *common.Address
	if p.Rotation != nil {
		rotatingTo = &p.Rotation.Address
	}
	if err := checkStoredPDPKeys(p.Config.OwnerAddress, stored, rotatingTo); err != nil {
		return registryWorkerChecked{}, err
	}
	if len(stored) == 0 {
		return registryWorkerChecked{}, nil
	}
	local := common.HexToAddress(stored[0])
	info, err := providerByAddress(ctx, p.Eth, local)
	if err != nil {
		log.Warnw("could not read the registry to check the pdp key is the provider's worker; starting anyway", "error", err)
		return registryWorkerChecked{}, nil
	}
	return registryWorkerChecked{}, registryWorkerMismatch(local, info, rotatingTo)
}

// providerByAddress returns the registry record indexed by addr. The registry
// keeps a former worker's address mapped to its provider, so the record of a
// rotated provider is still found by the old key.
func providerByAddress(ctx context.Context, eth ethchain.EthClient, addr common.Address) (contract.ServiceProviderRegistryServiceProviderInfoView, error) {
	var none contract.ServiceProviderRegistryServiceProviderInfoView
	registryAddr, err := contract.ServiceRegistryAddress()
	if err != nil {
		return none, err
	}
	registry, err := contract.NewServiceProviderRegistry(registryAddr, eth)
	if err != nil {
		return none, err
	}
	return registry.GetProviderByAddress(&bind.CallOpts{Context: ctx}, addr)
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
	return fmt.Errorf("eth_keys holds pdp key %s but the registry worker of provider %s is %s, so the registry would reject every proving message; the provider's worker was changed in the registry, and this node can prove only with the key of %s",
		local.Hex(), info.ProviderId, worker.Hex(), worker.Hex())
}
