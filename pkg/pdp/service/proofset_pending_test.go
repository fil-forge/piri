package service

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	piritestutil "github.com/fil-forge/piri/pkg/internal/testutil"
	"github.com/fil-forge/piri/pkg/pdp/types"
)

// PendingProofSetCreates returns this service's creations whose transaction
// has not resolved or whose proof set the watcher has not yet recorded. A
// failed creation is not pending, and GetProofSetStatus reports it as failed.
func TestPendingProofSetCreates(t *testing.T) {
	db := piritestutil.NewHarmonyDB(t)
	ctx := t.Context()
	svc := &PDPService{db: db, name: types.ServiceLabel}
	_, err := db.Exec(ctx, `INSERT INTO pdp_services (id, pubkey, service_label) VALUES (1, $1, $2), (2, $3, 'other')`, []byte{1}, types.ServiceLabel, []byte{2})
	require.NoError(t, err)

	hash := func(b byte) common.Hash {
		var h common.Hash
		for i := range h {
			h[i] = b
		}
		return h
	}
	unconfirmed, confirmedNotCreated := hash(0x01), hash(0x02)
	failed, created, otherService := hash(0x03), hash(0x04), hash(0x05)

	insert := func(tx common.Hash, service string, ok *bool, dataSetCreated bool) {
		t.Helper()
		_, err := db.Exec(ctx, `INSERT INTO message_waits_eth (signed_tx_hash, tx_status) VALUES ($1, 'pending')`, tx.Hex())
		require.NoError(t, err)
		_, err = db.Exec(ctx, `
			INSERT INTO pdp_data_set_creates (create_message_hash, ok, data_set_created, service)
			VALUES ($1, $2, $3, $4)
		`, tx.Hex(), ok, dataSetCreated, service)
		require.NoError(t, err)
	}
	yes, no := true, false
	insert(unconfirmed, types.ServiceLabel, nil, false)
	insert(confirmedNotCreated, types.ServiceLabel, &yes, false)
	insert(failed, types.ServiceLabel, &no, false)
	insert(created, types.ServiceLabel, &yes, true)
	insert(otherService, "other", nil, false)

	pending, err := svc.PendingProofSetCreates(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []common.Hash{unconfirmed, confirmedNotCreated}, pending)

	// GetProofSetStatus reports the failed creation as failed, so init's wait
	// for it stops.
	status, err := svc.GetProofSetStatus(ctx, failed)
	require.NoError(t, err)
	require.True(t, status.Failed)
	status, err = svc.GetProofSetStatus(ctx, unconfirmed)
	require.NoError(t, err)
	require.False(t, status.Failed)
}
