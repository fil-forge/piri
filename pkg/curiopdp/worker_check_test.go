package curiopdp

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	appconfig "github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/internal/testutil"
)

// The task engine starts pending tasks as soon as it is built, and it is built
// after checkRegistryWorker returns. A stale or extra eth_keys pdp key must
// therefore fail here, before any registry read: the test passes no chain
// client.
func TestCheckRegistryWorker_RefusesStoredKeysThatAreNotTheOwner(t *testing.T) {
	db := testutil.NewHarmonyDB(t)
	ctx := context.Background()
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	stale := common.HexToAddress("0x3333333333333333333333333333333333333333")
	params := workerCheckParams{DB: db, Config: appconfig.PDPServiceConfig{OwnerAddress: owner}}

	_, err := checkRegistryWorker(params)
	require.NoError(t, err, "a node with no pdp key yet starts")

	_, err = db.Exec(ctx, `INSERT INTO eth_keys (address, private_key, role) VALUES ($1, $2, 'pdp')`, stale.Hex(), []byte{1})
	require.NoError(t, err)
	_, err = checkRegistryWorker(params)
	require.ErrorContains(t, err, "eth_keys holds pdp key "+stale.Hex()+" but pdp.owner_address is "+owner.Hex())

	_, err = db.Exec(ctx, `INSERT INTO eth_keys (address, private_key, role) VALUES ($1, $2, 'pdp')`, owner.Hex(), []byte{2})
	require.NoError(t, err)
	_, err = checkRegistryWorker(params)
	require.ErrorContains(t, err, "eth_keys holds 2 pdp keys")
}
