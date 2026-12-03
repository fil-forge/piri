package service

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
)

// PendingProofSetCreates returns the transaction hashes of this service's
// proof set creations that have not resolved: the transaction is not yet
// confirmed, or it succeeded and the watcher has not yet recorded the proof
// set. A creation whose transaction failed is not returned, nor is one whose
// proof set is already in pdp_data_sets.
func (p *PDPService) PendingProofSetCreates(ctx context.Context) ([]common.Hash, error) {
	var rows []struct {
		CreateMessageHash string `db:"create_message_hash"`
	}
	err := p.db.Select(ctx, &rows, `
		SELECT create_message_hash
		FROM pdp_data_set_creates
		WHERE service = $1 AND (ok IS NULL OR (ok AND NOT data_set_created))
		ORDER BY created_at, create_message_hash
	`, p.name)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve pending proof set creations: %w", err)
	}
	hashes := make([]common.Hash, 0, len(rows))
	for _, r := range rows {
		hashes = append(hashes, common.HexToHash(r.CreateMessageHash))
	}
	return hashes, nil
}
