package wallet

import (
	"fmt"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	leveldb "github.com/ipfs/go-ds-leveldb"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/fil-forge/piri/pkg/config"
	"github.com/fil-forge/piri/pkg/store/local/keystore"
	"github.com/fil-forge/piri/pkg/wallet"
)

var RemoveCmd = &cobra.Command{
	Use:   "remove <address>",
	Args:  cobra.ExactArgs(1),
	Short: "Remove an address from the wallet.",
	Long: `Deletes the key for <address> from the piri wallet. The key is gone from
this node afterwards, so back it up first.

The command refuses to remove pdp.owner_address, the key the node proves
with. After 'piri wallet rotate-worker', remove the previous wallet with it:
that wallet stays the payee, so keep a backup. It controls the node's
earnings and is the only wallet that can rotate the worker again or remove
the provider.

Stop piri serve first: it holds the wallet open.`,
	Example: "piri wallet remove --yes 0x1234...",
	RunE:    doRemove,
}

func init() {
	RemoveCmd.Flags().Bool("yes", false, "Confirm that the key is backed up and can be deleted from this node.")
}

func doRemove(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()

	if !common.IsHexAddress(args[0]) {
		return fmt.Errorf("invalid address: %s", args[0])
	}
	addr := common.HexToAddress(args[0])

	owner := viper.GetString("pdp.owner_address")
	if !common.IsHexAddress(owner) {
		return fmt.Errorf("pdp.owner_address is not set, so the worker key is unknown; pass the node's config with --config")
	}
	if common.HexToAddress(owner) == addr {
		return fmt.Errorf("%s is pdp.owner_address, the key this node proves with; it cannot be removed", addr.Hex())
	}

	cfg, err := config.Load[config.LocalConfig]()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	pdpDs, err := leveldb.NewDatastore(filepath.Join(cfg.Repo.DataDir, "wallet"), nil)
	if err != nil {
		return err
	}
	defer pdpDs.Close()
	keyStore, err := keystore.NewKeyStore(pdpDs)
	if err != nil {
		return err
	}
	wlt, err := wallet.NewWallet(keyStore)
	if err != nil {
		return err
	}

	has, err := wlt.Has(ctx, addr)
	if err != nil {
		return err
	}
	if !has {
		return fmt.Errorf("the wallet has no key for %s", addr.Hex())
	}
	if yes, _ := cmd.Flags().GetBool("yes"); !yes {
		cmd.PrintErrf("Back up the key of %s first. If it is this node's payee, it controls the node's earnings and is the only wallet that can rotate the worker again or remove the provider.\n", addr.Hex())
		return fmt.Errorf("run again with --yes to delete %s from this node", addr.Hex())
	}

	if err := wlt.Delete(ctx, addr); err != nil {
		return err
	}
	cmd.PrintErrf("Removed %s from the piri wallet.\n", addr.Hex())
	return nil
}
