package wallet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	logging "github.com/ipfs/go-log/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/fx"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	pdpwallet "github.com/filecoin-project/curio/pdp/wallet"
	"github.com/filecoin-project/curio/tasks/message"

	"github.com/fil-forge/piri/cmd/cli/serve"
	"github.com/fil-forge/piri/pkg/config"
	"github.com/fil-forge/piri/pkg/curiopdp"
	"github.com/fil-forge/piri/pkg/fx/app"
	"github.com/fil-forge/piri/pkg/pdp/rotation"
	"github.com/fil-forge/piri/pkg/store/local/keystore"
	"github.com/fil-forge/piri/pkg/wallet"
)

// rotationPollInterval is how often rotate-worker checks a queued message and
// the registry.
const rotationPollInterval = 5 * time.Second

var RotateWorkerCmd = &cobra.Command{
	Use:   "rotate-worker <new-wallet-file>",
	Args:  cobra.ExactArgs(1),
	Short: "Move this node's worker to a new key and keep the current wallet as payee.",
	Long: `Makes the key in <new-wallet-file> the wallet this node submits PDP proofs
with. The current wallet stays the payee, so payments keep going to it.

The current wallet must be the provider's worker and payee in the registry.
It signs the registry's changeServiceProvider; as soon as that lands, only
the new key can prove, so the command then switches the node's sending key
and rewrites pdp.owner_address and pdp.payee_address in the config file.

Stop piri serve first: this command starts the node's message sender itself
to send the change, and runs no proving task while it does. Fund the new key with FIL for gas before running it. If the
command is interrupted, run it again with the same file; it finishes from the
state it finds and never sends a second change.

<new-wallet-file> has the format 'piri wallet import' takes.`,
	Example: "piri wallet rotate-worker --config piri-config.toml worker.hex",
	RunE:    doRotateWorker,
}

func doRotateWorker(cmd *cobra.Command, args []string) error {
	logging.SetAllLoggers(logging.LevelError)
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	keyData, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	privateKey, err := pdpwallet.ParsePrivateKeyMaterial(string(keyData))
	if err != nil {
		return fmt.Errorf("reading %s: %w", args[0], err)
	}
	newKey := keystore.KeyInfo{PrivateKey: privateKey}
	key, err := wallet.NewKey(newKey)
	if err != nil {
		return fmt.Errorf("reading %s: %w", args[0], err)
	}

	if err := serve.LoadPresets(); err != nil {
		return fmt.Errorf("loading presets: %w", err)
	}
	userCfg, err := config.Load[config.FullServerConfig]()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	appCfg, err := userCfg.ToAppConfig()
	if err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}
	cfgPath := viper.ConfigFileUsed()
	if cfgPath == "" {
		return errors.New("no config file found; pass the node's config with --config, since rotate-worker rewrites it")
	}
	for _, env := range []string{"PIRI_PDP_OWNER_ADDRESS", "PIRI_PDP_PAYEE_ADDRESS"} {
		if os.Getenv(env) != "" {
			return fmt.Errorf("%s is set and would override the config file this command rewrites; unset it first", env)
		}
	}

	// The current wallet is the configured owner, or, once an earlier run
	// rewrote the config, the configured payee.
	pdpCfg := appCfg.PDPService
	payee := pdpCfg.OwnerAddress
	if payee == key.Address {
		payee = pdpCfg.PayeeAddress
	}
	if payee == key.Address {
		return fmt.Errorf("the config names %s as both worker and payee; it has no other wallet to keep as payee", key.Address.Hex())
	}
	cmd.SilenceUsage = true

	curiopdp.SetContractAddresses(pdpCfg)
	var (
		db     *harmonydb.DB
		eth    ethchain.EthClient
		sender *message.SenderETH
		wlt    *wallet.LocalWallet
	)
	fxApp := fx.New(
		fx.NopLogger,
		// Only Curio's sender runs: no proving or settlement task can queue a
		// message from the old worker while the registry changes.
		app.RotationModule(appCfg),
		// Lets the node start while eth_keys already holds the new key, the
		// state a run interrupted after the key swap leaves.
		fx.Supply(&curiopdp.RotationTarget{Address: key.Address}),
		fx.Populate(&db, &eth, &sender, &wlt),
	)
	if err := fxApp.Err(); err != nil {
		return fmt.Errorf("building piri node: %w", err)
	}
	if err := fxApp.Start(ctx); err != nil {
		return fmt.Errorf("starting piri node (stop piri serve first): %w", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = fxApp.Stop(stopCtx)
	}()

	rotator := &rotation.Rotator{
		Node: &rotation.CurioNode{
			DB:           db,
			Eth:          eth,
			Sender:       sender,
			PollInterval: rotationPollInterval,
		},
		Keystore: wlt,
		CheckConfig: func(owner, payee common.Address) error {
			return config.CheckPDPAddresses(cfgPath, owner, payee)
		},
		WriteConfig: func(owner, payee common.Address) error {
			return config.SetPDPAddresses(cfgPath, owner, payee)
		},
		Out:          cmd.ErrOrStderr(),
		PollInterval: rotationPollInterval,
	}
	if err := rotator.Run(ctx, rotation.Params{Payee: payee, NewWorker: key.Address, NewKey: newKey}); err != nil {
		return err
	}

	out := cmd.ErrOrStderr()
	fmt.Fprintf(out, "\n%s is now this node's worker and %s stays its payee. Start piri serve again.\n", key.Address.Hex(), payee.Hex())
	fmt.Fprintf(out, "If your deployment runs piri init before piri serve, first give init the wallet file of %s with --wallet-file, in place of the old wallet and the secret it comes from, and add --payee-address %s. Otherwise init restores %s as the worker and piri serve refuses to start.\n", key.Address.Hex(), payee.Hex(), payee.Hex())
	fmt.Fprintf(out, "Back up the key of %s before removing it from this node: it controls the node's earnings and is the only wallet that can rotate the worker again or remove the provider.\n", payee.Hex())
	fmt.Fprintf(out, "Then remove it with: piri wallet remove %s\n", payee.Hex())
	return nil
}
