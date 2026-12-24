package service

import (
	"context"
	"fmt"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/proof"
	"github.com/filecoin-project/curio/market/indexstore"
	"github.com/filecoin-project/curio/tasks/pdpv0"
	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/ipfs/go-cid"

	"github.com/fil-forge/piri/pkg/pdp/types"
)

// ProofCacheStore stores the layer of merkle nodes that Curio proves a large
// piece from.
type ProofCacheStore interface {
	AddPDPLayer(ctx context.Context, pieceCidV2 cid.Cid, layer []indexstore.NodeDigest) error
}

// needsCacheLayer reports whether a piece is proven from a cache layer: only
// one above Curio's cache threshold is.
func needsCacheLayer(paddedSize int64) bool {
	return paddedSize > int64(proof.MIN_PADDED_PIECE_SIZE_FOR_CACHE)
}

// addCacheLayer stores a layer that a commP calculation returned, in the
// caller's transaction when the context carries one.
func (p *PDPService) addCacheLayer(ctx context.Context, pieceCID cid.Cid, hashes [][32]byte) error {
	layerIdx := commp.SnapshotLayerIndex(pdpv0.PaddedReadSize)
	layer := make([]indexstore.NodeDigest, len(hashes))
	for i, hash := range hashes {
		layer[i] = indexstore.NodeDigest{Layer: layerIdx, Index: int64(i), Hash: hash}
	}
	return p.proofCache.AddPDPLayer(ctx, pieceCID, layer)
}

func (p *PDPService) ParkPiece(ctx context.Context, params types.ParkPieceRequest) error {
	needsLayer := needsCacheLayer(params.PaddedSize)
	_, err := p.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		// 1. Create a long-term parked piece entry (marked complete since it's already in PDPStore).
		var pieceID int64
		if err := tx.QueryRow(
			`INSERT INTO parked_pieces (piece_cid, piece_padded_size, piece_raw_size, long_term, complete)
			 VALUES ($1, $2, $3, TRUE, TRUE) RETURNING id`,
			params.PieceCID.String(), int64(params.PaddedSize), int64(params.RawSize)).Scan(&pieceID); err != nil {
			return false, fmt.Errorf("failed to create parked_pieces entry: %w", err)
		}

		// 2. Create a parked piece ref pointing at PDPStore.
		dataURL := fmt.Sprintf("pdpstore://%s", params.Blob.String())
		var refID int64
		if err := tx.QueryRow(
			`INSERT INTO parked_piece_refs (piece_id, data_url, long_term, data_headers)
			 VALUES ($1, $2, TRUE, '{}'::jsonb) RETURNING ref_id`,
			pieceID, dataURL).Scan(&refID); err != nil {
			return false, fmt.Errorf("failed to create parked_piece_refs entry: %w", err)
		}

		// 3. Create a reference in pdp_piecerefs. Flagging a piece that needs
		// no layer would cost a SaveCache task that builds nothing.
		if _, err := tx.Exec(
			`INSERT INTO pdp_piecerefs (service, piece_cid, piece_ref, needs_save_cache) VALUES ($1, $2, $3, $4)`,
			p.name, params.PieceCID.String(), refID, needsLayer); err != nil {
			return false, fmt.Errorf("failed to create pdp_piecerefs entry: %w", err)
		}

		return true, nil
	})
	if err != nil {
		return fmt.Errorf("failed to park piece: %w", err)
	}

	// Store the layer only once the ref is committed: the database drops a
	// layer along with the piece's last ref, so one stored for a piece that is
	// never parked would stay for good. A commP recorded with an upload has
	// its layer stored already and passes none here. The SaveCache task the
	// ref is flagged for checks the layer, and reads the piece to build it if
	// it is missing, so a failure here costs only that read.
	if needsLayer && len(params.CacheLayer) > 0 {
		if err := p.addCacheLayer(ctx, params.PieceCID, params.CacheLayer); err != nil {
			log.Warnw("storing a parked piece's proof cache layer; the save-cache task will build it", "piece", params.PieceCID, "error", err)
		}
	}
	return nil
}
