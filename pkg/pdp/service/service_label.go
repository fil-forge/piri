package service

import (
	"context"
	"fmt"
	"time"

	"github.com/filecoin-project/curio/harmony/harmonydb"

	"github.com/fil-forge/piri/pkg/pdp/types"
)

// ServiceLabel is the PDP service label this node reads and writes in the
// pdp_* tables. ProvideServiceLabel resolves it from the database.
type ServiceLabel string

const resolveServiceLabelTimeout = 30 * time.Second

// ProvideServiceLabel resolves the node's PDP service label at startup.
func ProvideServiceLabel(db *harmonydb.DB) (ServiceLabel, error) {
	ctx, cancel := context.WithTimeout(context.Background(), resolveServiceLabelTimeout)
	defer cancel()
	return ResolveServiceLabel(ctx, db)
}

// ResolveServiceLabel returns the label of the node's pdp_services row:
// types.LegacyServiceLabel for a database created before the rename,
// types.ServiceLabel otherwise, including a fresh database where
// provisioning has not inserted the row yet. Every pdp_* row carrying a label
// references pdp_services(service_label), so the parent row tells which label
// the node's proof sets and pieces are stored under.
func ResolveServiceLabel(ctx context.Context, db *harmonydb.DB) (ServiceLabel, error) {
	var labels []string
	if err := db.Select(ctx, &labels, `
		SELECT service_label FROM pdp_services
		WHERE service_label IN ($1, $2)
		ORDER BY service_label
	`, types.ServiceLabel, types.LegacyServiceLabel); err != nil {
		return "", fmt.Errorf("reading PDP service label from pdp_services: %w", err)
	}

	switch len(labels) {
	case 0:
		log.Infow("using PDP service label for a fresh database", "service_label", types.ServiceLabel)
		return types.ServiceLabel, nil
	case 1:
		log.Infow("using PDP service label found in pdp_services", "service_label", labels[0])
		return ServiceLabel(labels[0]), nil
	default:
		return "", fmt.Errorf("pdp_services holds rows for both %q and %q; Piri writes only one, so remove the row this node does not use",
			types.ServiceLabel, types.LegacyServiceLabel)
	}
}
