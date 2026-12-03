package service

import (
	"testing"

	"github.com/stretchr/testify/require"

	piritestutil "github.com/fil-forge/piri/pkg/internal/testutil"
	"github.com/fil-forge/piri/pkg/pdp/types"
)

// A node finds the proof set stored under types.ServiceLabel. Otherwise piri
// init would create a new one on chain.
func TestListProofSetsFindsProofSetUnderServiceLabel(t *testing.T) {
	ctx := t.Context()
	db := piritestutil.NewHarmonyDB(t)
	_, err := db.Exec(ctx, `
		INSERT INTO pdp_services (pubkey, service_label) VALUES ($1, $2), ($3, 'other')
	`, []byte{1}, types.ServiceLabel, []byte{2})
	require.NoError(t, err)
	_, err = db.Exec(ctx, `
		INSERT INTO message_waits_eth (signed_tx_hash, tx_status)
		VALUES ('0xadd', 'confirmed'), ('0xother', 'confirmed')
	`)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `
		INSERT INTO pdp_data_sets (id, create_message_hash, service)
		VALUES (7, '0xadd', $1), (8, '0xother', 'other')
	`, types.ServiceLabel)
	require.NoError(t, err)

	svc := &PDPService{db: db, name: types.ServiceLabel}
	proofSets, err := svc.ListProofSets(ctx)
	require.NoError(t, err)

	proofSetIDs := make([]uint64, 0, len(proofSets))
	for _, proofSet := range proofSets {
		proofSetIDs = append(proofSetIDs, proofSet.ID)
	}
	require.Equal(t, []uint64{7}, proofSetIDs)
}
