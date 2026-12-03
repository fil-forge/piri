package service

import (
	"testing"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/stretchr/testify/require"

	piritestutil "github.com/fil-forge/piri/pkg/internal/testutil"
	"github.com/fil-forge/piri/pkg/pdp/types"
)

func TestResolveServiceLabel(t *testing.T) {
	testCases := []struct {
		name           string
		existingLabels []string
		expectedLabel  ServiceLabel
	}{
		{name: "fresh database", existingLabels: nil, expectedLabel: types.ServiceLabel},
		{name: "database with a legacy row", existingLabels: []string{types.LegacyServiceLabel}, expectedLabel: types.LegacyServiceLabel},
		{name: "database with a current row", existingLabels: []string{types.ServiceLabel}, expectedLabel: types.ServiceLabel},
		{name: "database with an unrelated row", existingLabels: []string{"other"}, expectedLabel: types.ServiceLabel},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db := piritestutil.NewHarmonyDB(t)
			seedServices(t, db, tc.existingLabels...)

			label, err := ResolveServiceLabel(t.Context(), db)
			require.NoError(t, err)
			require.Equal(t, tc.expectedLabel, label)
		})
	}
}

func TestResolveServiceLabelRejectsBothLabels(t *testing.T) {
	db := piritestutil.NewHarmonyDB(t)
	seedServices(t, db, types.LegacyServiceLabel, types.ServiceLabel)

	_, err := ResolveServiceLabel(t.Context(), db)
	require.ErrorContains(t, err, "pdp_services holds rows for both")
}

// A node keeps finding the proof set its database holds, whichever label the
// database was created with. Otherwise piri init would create a new one.
func TestListProofSetsFindsProofSetUnderResolvedLabel(t *testing.T) {
	for _, existingLabel := range []string{types.LegacyServiceLabel, types.ServiceLabel} {
		t.Run(existingLabel, func(t *testing.T) {
			ctx := t.Context()
			db := piritestutil.NewHarmonyDB(t)
			seedServices(t, db, existingLabel)
			_, err := db.Exec(ctx, `
				INSERT INTO message_waits_eth (signed_tx_hash, tx_status)
				VALUES ('0xadd', 'confirmed')
			`)
			require.NoError(t, err)
			_, err = db.Exec(ctx, `
				INSERT INTO pdp_data_sets (id, create_message_hash, service)
				VALUES (7, '0xadd', $1)
			`, existingLabel)
			require.NoError(t, err)

			label, err := ResolveServiceLabel(ctx, db)
			require.NoError(t, err)
			svc := &PDPService{db: db, name: string(label)}
			proofSets, err := svc.ListProofSets(ctx)
			require.NoError(t, err)

			proofSetIDs := make([]uint64, 0, len(proofSets))
			for _, proofSet := range proofSets {
				proofSetIDs = append(proofSetIDs, proofSet.ID)
			}
			require.Equal(t, []uint64{7}, proofSetIDs)
		})
	}
}

// seedServices inserts one pdp_services row per label, each with its own
// owner key, as provisioning on different nodes would leave them.
func seedServices(t *testing.T, db *harmonydb.DB, labels ...string) {
	t.Helper()
	for i, label := range labels {
		_, err := db.Exec(t.Context(), `
			INSERT INTO pdp_services (pubkey, service_label) VALUES ($1, $2)
		`, []byte{byte(i + 1)}, label)
		require.NoError(t, err)
	}
}
