package curiopdp

import (
	"context"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	logging "github.com/ipfs/go-log/v2"
	"go.uber.org/fx"

	"github.com/filecoin-project/curio/harmony/harmonydb"

	appconfig "github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/service"
	"github.com/fil-forge/piri/pkg/wallet"
)

var log = logging.Logger("curiopdp")

// RotationTarget names the key a worker rotation is moving to. piri wallet
// rotate-worker supplies it so the node can start while eth_keys already holds
// the new key and pdp.owner_address still names the previous one, which is the
// state an interrupted rotation leaves behind.
type RotationTarget struct {
	Address common.Address
}

type provisionParams struct {
	fx.In

	Lifecycle fx.Lifecycle
	DB        *harmonydb.DB
	Wallet    *wallet.LocalWallet
	Config    appconfig.PDPServiceConfig
	Label     service.ServiceLabel
	Rotation  *RotationTarget `optional:"true"`
}

// provisionPDPState seeds the Curio harmonydb rows that Curio's PDP code expects
// to already exist but Piri's flow doesn't otherwise populate:
//
//   - eth_keys (role='pdp'): message.SenderETH (every PDP tx) and
//     contract.FSRegister (registration) sign by reading the private key from
//     this table, NOT from Piri's wallet.
//   - pdp_services (service_label = the node's service.ServiceLabel): FK
//     target for pdp_data_sets / pdp_data_set_creates / pdp_piece_uploads /
//     pdp_piecerefs, so the row must exist before CreateProofSet or a piece
//     upload.
//
// Runs as an OnStart hook so it executes after the owner key is in the keystore
// (imported before fxApp.Start during `piri init`, or already persisted in the
// serve path) and before any task/init step needs it. Idempotent. Mirrors
// Curio's own provisioning in web/api/webrpc/pdp.go.
//
// It also refuses to start when pdp.owner_address, the wallet and eth_keys
// disagree (see checkPDPKey), instead of running with a stale key. The hook
// runs after the task engine is built, so checkRegistryWorker makes the
// eth_keys part of that check first.
func provisionPDPState(p provisionParams) {
	lc, db, wlt, owner, label := p.Lifecycle, p.DB, p.Wallet, p.Config.OwnerAddress, p.Label
	var rotatingTo *common.Address
	if p.Rotation != nil {
		rotatingTo = &p.Rotation.Address
	}
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			keys, err := wlt.List(ctx)
			if err != nil {
				return fmt.Errorf("listing wallet keys: %w", err)
			}
			var ownerKey *wallet.Key
			for _, k := range keys {
				if k.Address == owner {
					ownerKey = k
					break
				}
			}

			// eth_keys (role='pdp')
			var stored []string
			if err := db.Select(ctx, &stored, `SELECT address FROM eth_keys WHERE role = 'pdp' ORDER BY address`); err != nil {
				return fmt.Errorf("reading pdp eth_keys: %w", err)
			}
			insert, err := checkPDPKey(owner, ownerKey != nil, stored, rotatingTo)
			if err != nil {
				return err
			}
			if insert {
				if _, err := db.Exec(ctx,
					`INSERT INTO eth_keys (address, private_key, role) VALUES ($1, $2, 'pdp')`,
					owner.Hex(), ownerKey.PrivateKey,
				); err != nil {
					return fmt.Errorf("provisioning owner key into eth_keys: %w", err)
				}
				log.Infow("provisioned owner key into eth_keys", "address", owner.Hex(), "role", "pdp")
			}

			// pdp_services row for the node's service label. The pubkey here is
			// a placeholder (the dataset-create path verifies its EIP-712 signature
			// on-chain, not against this row); the upload-auth path will eventually
			// need the real service pubkey.
			var hasSvc bool
			if err := db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pdp_services WHERE service_label = $1)`, string(label)).Scan(&hasSvc); err != nil {
				return fmt.Errorf("checking for existing pdp_services row: %w", err)
			}
			if !hasSvc {
				if _, err := db.Exec(ctx,
					`INSERT INTO pdp_services (service_label, pubkey) VALUES ($1, $2)`,
					string(label), ownerKey.PublicKey,
				); err != nil {
					return fmt.Errorf("provisioning pdp_services row: %w", err)
				}
				log.Infow("provisioned pdp_services row", "service_label", string(label))
			}
			return nil
		},
	})
}

// checkPDPKey decides whether the node may start with the keys it has. owner is
// pdp.owner_address, inKeystore reports whether piri's wallet holds its key,
// and stored lists the eth_keys role='pdp' addresses. It returns insert=true
// when eth_keys is empty and the owner key should be copied into it.
//
// Curio's tasks send from the eth_keys pdp key and PDPService sends from
// pdp.owner_address, so the node starts only when the two agree. The one
// exception is rotatingTo, the new key of a worker rotation that is being
// finished.
func checkPDPKey(owner common.Address, inKeystore bool, stored []string, rotatingTo *common.Address) (insert bool, err error) {
	if !inKeystore {
		return false, fmt.Errorf("pdp.owner_address %s has no key in the piri wallet; import it with 'piri wallet import', or, if 'piri wallet rotate-worker' was interrupted, run it again", owner.Hex())
	}
	if len(stored) == 0 {
		return true, nil
	}
	return false, checkStoredPDPKeys(owner, stored, rotatingTo)
}

// checkStoredPDPKeys returns an error unless stored, the eth_keys role='pdp'
// addresses, is empty or holds exactly owner (or rotatingTo). It needs only
// the database and the config, so checkRegistryWorker runs it before the task
// engine is built.
func checkStoredPDPKeys(owner common.Address, stored []string, rotatingTo *common.Address) error {
	switch len(stored) {
	case 0:
		return nil
	case 1:
	default:
		return fmt.Errorf("eth_keys holds %d pdp keys (%s); Curio's tasks would send from any of them. Keep only pdp.owner_address %s",
			len(stored), strings.Join(stored, ", "), owner.Hex())
	}
	key := common.HexToAddress(stored[0])
	if key == owner {
		return nil
	}
	if rotatingTo != nil && key == *rotatingTo {
		return nil
	}
	return fmt.Errorf("eth_keys holds pdp key %s but pdp.owner_address is %s, so Curio's tasks and piri would send from different keys; if 'piri wallet rotate-worker' was interrupted, run it again to finish. If the rotation finished and 'piri init' regenerated this config, give init the wallet file of %s with --wallet-file and the old wallet with --payee-address. Otherwise set pdp.owner_address to %s",
		key.Hex(), owner.Hex(), key.Hex(), key.Hex())
}
