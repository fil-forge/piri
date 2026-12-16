package curiopdp

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/curio/lib/filecoinpayment"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/config/app"
)

func TestSetContractAddresses_SettlesAgainstTheConfiguredFilecoinPay(t *testing.T) {
	payments := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	var cfg app.PDPServiceConfig
	cfg.Contracts.Payments = payments

	SetContractAddresses(cfg)

	got, err := filecoinpayment.PaymentContractAddress()
	require.NoError(t, err)
	require.Equal(t, payments, got)
}
