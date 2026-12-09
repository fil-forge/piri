package service

import (
	"context"
	"net/url"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/stretchr/testify/require"

	appconfig "github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/types"
)

// Registration hands Curio the configured payee, so a new node can be paid in
// a wallet other than the one that submits proofs. An unset payee is the
// node's own address.
func TestRegisterProviderNamesThePayee(t *testing.T) {
	owner := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	payee := common.HexToAddress("0x00000000000000000000000000000000000000bb")
	usdfc := common.HexToAddress("0x00000000000000000000000000000000000000cc")

	for _, tc := range []struct {
		name       string
		configured common.Address
		want       common.Address
	}{
		{name: "configured payee", configured: payee, want: payee},
		{name: "unset payee", want: owner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotPayee common.Address
			var gotOffering contract.PDPOfferingData
			var gotName, gotDescription string
			fakeRegister(t, func(_ context.Context, _ *harmonydb.DB, _ ethchain.EthClient, payee common.Address, name, description string, offering contract.PDPOfferingData, _ map[string]string) error {
				gotPayee, gotName, gotDescription, gotOffering = payee, name, description, offering
				return nil
			})
			endpoint, err := url.Parse("https://piri.example.com")
			require.NoError(t, err)
			svc := &PDPService{
				cfg: appconfig.PDPServiceConfig{
					OwnerAddress: owner,
					PayeeAddress: tc.configured,
					Contracts:    appconfig.ContractAddresses{PaymentToken: usdfc},
				},
				address:          owner,
				endpoint:         *endpoint,
				registryContract: &mockRegistry{isRegistered: false},
			}

			res, err := svc.RegisterProvider(t.Context(), types.RegisterProviderParams{
				Name:        "did:web:piri.example.com",
				Description: "Forge Service Operator",
			})
			require.NoError(t, err)

			require.Equal(t, tc.want, gotPayee)
			require.Equal(t, tc.want, res.Payee)
			require.Equal(t, owner, res.Address)
			require.Equal(t, "did:web:piri.example.com", gotName)
			require.Equal(t, "Forge Service Operator", gotDescription)
			require.Equal(t, "https://piri.example.com", gotOffering.ServiceURL)
			require.Equal(t, usdfc, gotOffering.PaymentTokenAddress)
		})
	}
}

func fakeRegister(t *testing.T, f func(context.Context, *harmonydb.DB, ethchain.EthClient, common.Address, string, string, contract.PDPOfferingData, map[string]string) error) {
	t.Helper()
	orig := fsRegisterWithPayee
	fsRegisterWithPayee = f
	t.Cleanup(func() { fsRegisterWithPayee = orig })
}
