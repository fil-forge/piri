package service

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/pdp/smartcontracts"
	"github.com/fil-forge/piri/pkg/pdp/types"
)

func TestRequireProviderRegistered(t *testing.T) {
	testCases := []struct {
		name         string
		isRegistered bool
		isApproved   bool
		wantErr      string
	}{
		{name: "provider registered and approved", isRegistered: true, isApproved: true},
		{name: "provider registered but not approved", isRegistered: true, isApproved: false},
		{name: "provider not registered", isRegistered: false, wantErr: "provider is not registered"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Registration status is read purely from the contracts; no DB
			// is involved on the Curio-based core.
			service := &PDPService{
				name: types.ServiceLabel,
				registryContract: &mockRegistry{
					isRegistered: tc.isRegistered,
					providerInfo: &smartcontracts.ProviderInfo{ID: big.NewInt(1)},
				},
				serviceContract: &mockServiceContract{approved: tc.isApproved},
			}

			err := service.RequireProviderRegistered(context.Background())

			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestGetProviderStatusReportsRegistryRoles(t *testing.T) {
	local := common.HexToAddress("0x1111111111111111111111111111111111111111")
	worker := common.HexToAddress("0x2222222222222222222222222222222222222222")
	payee := common.HexToAddress("0x3333333333333333333333333333333333333333")
	service := &PDPService{
		address: local,
		registryContract: &mockRegistry{
			isRegistered: true,
			providerInfo: &smartcontracts.ProviderInfo{ID: big.NewInt(7), ServiceProvider: worker, Payee: payee, IsActive: true},
		},
		serviceContract: &mockServiceContract{approved: true},
	}

	status, err := service.GetProviderStatus(context.Background())
	require.NoError(t, err)
	require.Equal(t, local, status.Owner)
	require.Equal(t, worker, status.RegisteredWorker)
	require.Equal(t, payee, status.Payee)
}

// mockRegistry implements smartcontracts.Registry for testing
type mockRegistry struct {
	isRegistered bool
	providerInfo *smartcontracts.ProviderInfo
}

func (m *mockRegistry) IsRegisteredProvider(ctx context.Context, provider common.Address) (bool, error) {
	return m.isRegistered, nil
}

func (m *mockRegistry) GetProviderByAddress(ctx context.Context, provider common.Address) (*smartcontracts.ProviderInfo, error) {
	return m.providerInfo, nil
}

func (m *mockRegistry) Address() common.Address {
	return common.Address{}
}

// mockServiceContract implements smartcontracts.Service for testing; only
// IsProviderApproved and GetDataSet are expected to be called.
type mockServiceContract struct {
	smartcontracts.Service
	approved bool
	dataSet  *smartcontracts.DataSetInfo
}

func (m *mockServiceContract) GetDataSet(ctx context.Context, dataSetId *big.Int) (*smartcontracts.DataSetInfo, error) {
	return m.dataSet, nil
}

func (m *mockServiceContract) IsProviderApproved(ctx context.Context, providerId *big.Int) (bool, error) {
	return m.approved, nil
}
