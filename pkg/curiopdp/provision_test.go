package curiopdp

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/stretchr/testify/require"
)

func TestCheckPDPKey(t *testing.T) {
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	next := common.HexToAddress("0x2222222222222222222222222222222222222222")
	other := common.HexToAddress("0x3333333333333333333333333333333333333333")

	tests := []struct {
		name       string
		inKeystore bool
		stored     []string
		rotatingTo *common.Address
		wantInsert bool
		wantErr    string
	}{
		{name: "first start copies the owner key", inKeystore: true, wantInsert: true},
		{name: "eth_keys holds the owner", inKeystore: true, stored: []string{owner.Hex()}},
		{name: "owner key missing from the wallet", stored: []string{owner.Hex()}, wantErr: "has no key in the piri wallet"},
		{name: "eth_keys holds another key", inKeystore: true, stored: []string{other.Hex()}, wantErr: "eth_keys holds pdp key " + other.Hex() + " but pdp.owner_address is " + owner.Hex()},
		{name: "eth_keys holds two keys", inKeystore: true, stored: []string{owner.Hex(), next.Hex()}, wantErr: "eth_keys holds 2 pdp keys"},
		{name: "rotation holds the new key", inKeystore: true, stored: []string{next.Hex()}, rotatingTo: &next},
		{name: "rotation to a different key", inKeystore: true, stored: []string{other.Hex()}, rotatingTo: &next, wantErr: "eth_keys holds pdp key " + other.Hex()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			insert, err := checkPDPKey(owner, tc.inKeystore, tc.stored, tc.rotatingTo)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantInsert, insert)
		})
	}
}

func TestRegistryWorkerMismatch(t *testing.T) {
	old := common.HexToAddress("0x1111111111111111111111111111111111111111")
	next := common.HexToAddress("0x2222222222222222222222222222222222222222")
	provider := func(worker common.Address, active bool) contract.ServiceProviderRegistryServiceProviderInfoView {
		return contract.ServiceProviderRegistryServiceProviderInfoView{
			ProviderId: big.NewInt(7),
			Info:       contract.ServiceProviderRegistryStorageServiceProviderInfo{ServiceProvider: worker, IsActive: active},
		}
	}

	tests := []struct {
		name       string
		info       contract.ServiceProviderRegistryServiceProviderInfoView
		rotatingTo *common.Address
		wantErr    string
	}{
		{name: "unregistered key", info: contract.ServiceProviderRegistryServiceProviderInfoView{}},
		{name: "inactive provider", info: provider(next, false)},
		{name: "the key is the worker", info: provider(old, true)},
		{name: "the worker moved to another key", info: provider(next, true), wantErr: "the registry worker of provider 7 is " + next.Hex()},
		{name: "a rotation to the worker is finishing", info: provider(next, true), rotatingTo: &next},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := registryWorkerMismatch(old, tc.info, tc.rotatingTo)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}
