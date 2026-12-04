package service

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/curio/pdp/contract"

	"github.com/fil-forge/piri/pkg/pdp/types"
)

// fsRegisterWithPayee is Curio's registration call. Tests replace it to see
// what piri passes without signing or sending a transaction.
var fsRegisterWithPayee = contract.FSRegisterWithPayee

// RegisterProvider registers this node as a service provider by adopting Curio's
// contract.FSRegisterWithPayee: it reads the PDP signing key from the harmonydb
// eth_keys table, checks the wallet balance, then signs and sends the
// ServiceProviderRegistry.registerProvider transaction directly. The node's
// address becomes the provider, and the configured payee (pdp.payee_address,
// by default the node's own address) receives payment. There is no local
// registration-tracking table — registration state lives entirely on-chain
// (queried via GetProviderStatus).
func (p *PDPService) RegisterProvider(ctx context.Context, params types.RegisterProviderParams) (types.RegisterProviderResults, error) {
	isRegistered, err := p.registryContract.IsRegisteredProvider(ctx, p.address)
	if err != nil {
		return types.RegisterProviderResults{}, fmt.Errorf("failed to check if service provider is registered: %w", err)
	}
	if isRegistered {
		return types.RegisterProviderResults{}, types.NewError(types.KindConflict, "Provider is already registered")
	}

	// Build the on-chain PDP offering. The registry stores it as advertised
	// provider metadata; no contract reads it. The payment token is the USDFC
	// token the service pays in.
	offering := contract.PDPOfferingData{
		ServiceURL:               p.endpoint.String(),
		MinPieceSizeInBytes:      big.NewInt(1),
		MaxPieceSizeInBytes:      big.NewInt(1),
		IpniPiece:                false,
		IpniIpfs:                 false,
		StoragePricePerTibPerDay: big.NewInt(1),
		MinProvingPeriodInEpochs: big.NewInt(1),
		Location:                 "earth",
		PaymentTokenAddress:      p.cfg.Contracts.USDFCToken,
	}

	// An unset payee means this node's own address.
	payee := p.cfg.PayeeAddress
	if payee == (common.Address{}) {
		payee = p.address
	}
	if err := fsRegisterWithPayee(ctx, p.db, p.ethClient, payee, params.Name, params.Description, offering, nil); err != nil {
		return types.RegisterProviderResults{}, fmt.Errorf("failed to register provider: %w", err)
	}

	// FSRegisterWithPayee fires the transaction without tracking it;
	// registration is confirmed by polling on-chain status (see
	// GetProviderStatus).
	return types.RegisterProviderResults{
		Address: p.address,
		Payee:   payee,
	}, nil
}
