package service

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/filecoin-project/curio/tasks/pdpv0"
	commcid "github.com/filecoin-project/go-fil-commcid"
	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multicodec"
	"github.com/multiformats/go-multihash"
	"github.com/yugabyte/pgx/v5"

	"github.com/fil-forge/piri/pkg/pdp/types"
)

func (p *PDPService) CalculateCommP(ctx context.Context, blob multihash.Multihash) (types.CalculateCommPResponse, error) {
	key := blob.String()

	// use singleflight to prevent duplicate commp calculations
	v, err, _ := p.commPGroup.Do(key, func() (interface{}, error) {
		// 1. check if we have already calculated commp for this piece
		var existingSize int64
		var existingCommp string
		err := p.db.QueryRow(ctx, `SELECT size, commp FROM pdp_piece_mh_to_commp WHERE mhash = $1`, []byte(blob)).Scan(&existingSize, &existingCommp)
		switch {
		case err == nil:
			pieceCID, err := cid.Parse(existingCommp)
			if err != nil {
				return types.CalculateCommPResponse{}, fmt.Errorf("failed to parse existing commp cid %s: %w", existingCommp, err)
			}
			treeHeight, _, err := commcid.PayloadSizeToV1TreeHeightAndPadding(uint64(existingSize))
			if err != nil {
				return types.CalculateCommPResponse{}, err
			}
			// The commP may have been recorded when the blob was uploaded, so
			// nothing has read the blob since, and a piece must not be proven
			// without its data.
			size, err := p.storedSize(ctx, blob)
			if err != nil {
				return types.CalculateCommPResponse{}, fmt.Errorf("finding the data of a blob whose commP is known: %w", err)
			}
			if size != existingSize {
				return types.CalculateCommPResponse{}, fmt.Errorf("the store holds %d bytes of a blob of %d", size, existingSize)
			}
			return types.CalculateCommPResponse{
				PieceCID:   pieceCID,
				RawSize:    existingSize,
				PaddedSize: int64(32) << treeHeight,
			}, nil
		case !errors.Is(err, pgx.ErrNoRows):
			return types.CalculateCommPResponse{}, fmt.Errorf("failed to read pdp_piece_mh_to_commp: %w", err)
		}
		// 2. calculate commp since we don't have it yet
		readObj, err := p.pieceReader.Read(ctx, blob)
		if err != nil {
			return types.CalculateCommPResponse{}, err
		}
		defer readObj.Data.Close()

		pieceCID, paddedSize, hashed, cacheLayer, err := doCommp(blob, readObj.Data, uint64(readObj.Size))
		p.commPHashed.record(ctx, commpSourceStore, hashed)
		if err != nil {
			return types.CalculateCommPResponse{}, err
		}

		// 3. insert into pdp_piece_mh_to_commp to avoid recalculation
		if pieceCID.Hash().HexString() != blob.HexString() {
			pv1, _, err := commcid.PieceCidV1FromV2(pieceCID)
			if err != nil {
				return types.CalculateCommPResponse{}, fmt.Errorf("failed to derive v1 piece CID from %s: %w", pieceCID, err)
			}
			if _, err := p.db.Exec(ctx, `INSERT INTO pdp_piece_mh_to_commp (mhash, size, commp, commp_v1) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
				[]byte(blob), int64(readObj.Size), pieceCID.String(), pv1.String()); err != nil {
				return types.CalculateCommPResponse{}, fmt.Errorf("failed to insert into pdp_piece_mh_to_commp: %w", err)
			}
		}

		return types.CalculateCommPResponse{
			PieceCID:   pieceCID,
			RawSize:    readObj.Size,
			PaddedSize: int64(paddedSize),
			CacheLayer: cacheLayer,
			Hashed:     hashed > 0,
		}, nil
	})

	if err != nil {
		return types.CalculateCommPResponse{}, err
	}

	return v.(types.CalculateCommPResponse), nil
}

// storedSize returns how many bytes of the blob the store holds. On an S3 store
// it costs a HEAD and no GET: opening an object only stats it, and the GET
// waits for the first read, which never comes.
func (p *PDPService) storedSize(ctx context.Context, blob multihash.Multihash) (int64, error) {
	obj, err := p.pieceReader.Read(ctx, blob)
	if err != nil {
		return 0, err
	}
	_ = obj.Data.Close()
	return obj.Size, nil
}

// doCommp returns the blob's piece CID and padded size, and how many bytes of
// data it hashed: zero when the blob's digest is already its commP, which it
// converts without reading data. From the same pass over the data it returns
// the piece's proof cache layer, nil when it hashed nothing or the piece is
// too small to have that layer.
func doCommp(blob multihash.Multihash, data io.Reader, size uint64) (cid.Cid, uint64, int64, [][32]byte, error) {
	piece, err := multihash.Decode(blob)
	if err != nil {
		return cid.Undef, 0, 0, nil, fmt.Errorf("invalid multihash: %w", err)
	}
	switch piece.Code {
	case uint64(multicodec.Sha2_256Trunc254Padded):
		// we have a pieceCID v1, convert to v2 and return padded size
		pv1, err := commcid.DataCommitmentV1ToCID(piece.Digest)
		if err != nil {
			return cid.Undef, 0, 0, nil, err
		}
		pieceCID, err := commcid.PieceCidV2FromV1(pv1, size)
		if err != nil {
			return cid.Undef, 0, 0, nil, fmt.Errorf("failed to convert pieceCid %s from v1 to v2: %w", pv1, err)
		}
		treeHeight, _, err := commcid.PayloadSizeToV1TreeHeightAndPadding(size)
		if err != nil {
			return cid.Undef, 0, 0, nil, err
		}
		paddedSize := uint64(32) << treeHeight
		return pieceCID, paddedSize, 0, nil, nil
	case uint64(multicodec.Fr32Sha256Trunc254Padbintree):
		pieceCID, err := commcid.DataCommitmentToPieceCidv2(piece.Digest, size)
		if err != nil {
			return cid.Undef, 0, 0, nil, err
		}
		treeHeight, _, err := commcid.PayloadSizeToV1TreeHeightAndPadding(size)
		if err != nil {
			return cid.Undef, 0, 0, nil, err
		}
		paddedSize := uint64(32) << treeHeight
		return pieceCID, paddedSize, 0, nil, nil
	default:
		// need to calculate commp
		cp := commp.NewCalcWithSnapshot(commp.SnapshotLayerIndex(pdpv0.PaddedReadSize))
		// Write starts a goroutine per tree layer; only Reset or Digest
		// stops them, so an early return without Reset would leak them.
		defer cp.Reset()
		written, err := io.Copy(cp, data)
		if err != nil {
			return cid.Undef, 0, written, nil, err
		}

		if uint64(written) != size {
			return cid.Undef, 0, written, nil, fmt.Errorf("failed to compute commp digest: expected %d bytes, got %d", size, written)
		}

		pieceCID, paddedSize, cacheLayer, err := finishCommp(cp, size)
		return pieceCID, paddedSize, written, cacheLayer, err
	}

}

// finishCommp returns the piece CID, padded size and proof cache layer of the
// size bytes written to cp. The layer is nil when the piece is too small to
// have one.
func finishCommp(cp *commp.Calc, size uint64) (cid.Cid, uint64, [][32]byte, error) {
	commpDigest, commpPaddedSize, snapshot, err := cp.DigestWithSnapshot()
	if err != nil {
		return cid.Undef, 0, nil, fmt.Errorf("failed to compute commp digest: %w", err)
	}

	pieceCID, err := commcid.DataCommitmentToPieceCidv2(commpDigest, size)
	if err != nil {
		return cid.Undef, 0, nil, fmt.Errorf("failed to convert commp digest to piece cid v2: %w", err)
	}

	treeHeight, _, err := commcid.PayloadSizeToV1TreeHeightAndPadding(size)
	if err != nil {
		return cid.Undef, 0, nil, err
	}

	expectedPaddedSize := uint64(32) << treeHeight
	if commpPaddedSize != expectedPaddedSize {
		return cid.Undef, 0, nil, fmt.Errorf("unexpected padded size from commp calculation: got %d, expected %d (raw size: %d)", commpPaddedSize, expectedPaddedSize, size)
	}

	var cacheLayer [][32]byte
	if snapshot != nil {
		cacheLayer = snapshot.Nodes
	}
	return pieceCID, commpPaddedSize, cacheLayer, nil
}
