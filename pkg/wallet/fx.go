package wallet

import (
	"context"
	"fmt"

	"go.uber.org/fx"

	"github.com/fil-forge/piri/pkg/config/app"
)

var Module = fx.Module("wallet",
	fx.Provide(
		fx.Annotate(
			NewWallet,
			fx.As(fx.Self()),
			fx.As(new(Wallet)),
		),
	),
	fx.Invoke(InitializeWallet),
)

// InitializeWallet refuses to start the node unless the wallet holds the key
// for pdp.owner_address, the address PDPService sends from. The curiopdp
// module checks that Curio's eth_keys agrees with it.
func InitializeWallet(lc fx.Lifecycle, cfg app.PDPServiceConfig, wlt *LocalWallet) {
	addr := cfg.OwnerAddress
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			if has, err := wlt.Has(ctx, addr); err != nil {
				return fmt.Errorf("failed to read wallet for address %s: %w", addr, err)
			} else if !has {
				return fmt.Errorf("pdp.owner_address %s has no key in the piri wallet; import it with 'piri wallet import', or, if 'piri wallet rotate-worker' was interrupted, run it again", addr)
			}
			return nil
		},
	})
}
