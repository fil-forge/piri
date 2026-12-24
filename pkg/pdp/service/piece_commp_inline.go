package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash"
	"sync"
	"time"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/tasks/pdpv0"
	commcid "github.com/filecoin-project/go-fil-commcid"
	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/multiformats/go-multihash"

	"github.com/fil-forge/piri/pkg/database/harmonytx"
	"github.com/fil-forge/piri/pkg/pdp/types"
)

// recordCommpTimeout bounds how long recording an upload's commP can delay
// its response, waiting for a database connection included. Giving up costs
// one read of the blob by the commP task.
const recordCommpTimeout = 250 * time.Millisecond

// inlineHash is the hash an upload is verified with. It feeds the same bytes
// to a commP calculator. A calculator error never fails the upload: it only
// means that finish returns no commP.
//
// The calculator starts a goroutine per tree layer (23 for a 230 MB blob), and
// starts them again if it is written to after a Reset. close stops them for
// good, even while a request to the store is still reading the upload.
type inlineHash struct {
	hash.Hash

	mu   sync.Mutex
	calc *commp.Calc // nil once finished or closed
	n    int64       // bytes given to both hashes
	err  error       // the calculator's first error
}

func newInlineHash(h hash.Hash) *inlineHash {
	return &inlineHash{Hash: h, calc: commp.NewCalcWithSnapshot(commp.SnapshotLayerIndex(pdpv0.PaddedReadSize))}
}

func (h *inlineHash) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.calc != nil && h.err == nil {
		if _, h.err = h.calc.Write(p); h.err == nil {
			h.n += int64(len(p))
		}
	}
	return h.Hash.Write(p)
}

// finish returns the commP and proof cache layer of the bytes written, once
// it has checked that they are the size bytes that digest names.
func (h *inlineHash) finish(digest multihash.Multihash, size uint64) (types.CalculateCommPResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return types.CalculateCommPResponse{}, h.err
	}
	if h.calc == nil {
		return types.CalculateCommPResponse{}, errors.New("the commP calculator is closed")
	}
	want, err := multihash.Decode(digest)
	if err != nil {
		return types.CalculateCommPResponse{}, fmt.Errorf("decoding digest: %w", err)
	}
	if uint64(h.n) != size || !bytes.Equal(h.Hash.Sum(nil), want.Digest) {
		return types.CalculateCommPResponse{}, fmt.Errorf("the %d bytes hashed are not the %d bytes of the blob", h.n, size)
	}
	pieceCID, paddedSize, layer, err := finishCommp(h.calc, size)
	h.stop()
	return types.CalculateCommPResponse{
		PieceCID:   pieceCID,
		RawSize:    int64(size),
		PaddedSize: int64(paddedSize),
		CacheLayer: layer,
		Hashed:     true,
	}, err
}

// close stops the calculator and returns how many bytes it was given.
func (h *inlineHash) close() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stop()
	return h.n
}

func (h *inlineHash) stop() {
	if h.calc != nil {
		h.calc.Reset()
		h.calc = nil
	}
}

// recordInlineCommp saves the commP and proof cache layer calculated while
// the blob was uploaded, so that neither the commP task nor the save-cache
// task reads it back. The upload has completed by now, so a failure is logged
// and the commP task calculates both. A nil h records nothing.
func (p *PDPService) recordInlineCommp(ctx context.Context, h *inlineHash, digest multihash.Multihash, size uint64) {
	if h == nil {
		return
	}
	res, err := h.finish(digest, size)
	if err == nil {
		// The client may hang up once its last byte is sent.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordCommpTimeout)
		defer cancel()
		err = p.storeCommp(ctx, digest, res)
	}
	if err != nil {
		log.Warnw("recording the commP of an upload; the commP task will read the blob", "blob", digest.String(), "error", err)
	}
}

// storeCommp records the blob's commP and layer together, or neither. It
// holds the blob's lock and writes only while the blob has a claim: whatever
// drops the last claim queues a removal, and the removal takes the same lock
// before it deletes the commP, which drops the layer too. It does not wait
// for the lock, which the removal holds while it deletes from the store.
func (p *PDPService) storeCommp(ctx context.Context, digest multihash.Multihash, res types.CalculateCommPResponse) error {
	v1, _, err := commcid.PieceCidV1FromV2(res.PieceCID)
	if err != nil {
		return fmt.Errorf("deriving v1 piece CID from %s: %w", res.PieceCID, err)
	}
	return harmonytx.Run(ctx, p.db, func(ctx context.Context, tx *harmonydb.Tx) error {
		if locked, err := p.allocationStore.TryLockBlob(ctx, digest); err != nil {
			return err
		} else if !locked {
			return errors.New("the blob is locked")
		}
		if claimed, err := p.blobHasClaims(ctx, digest); err != nil || !claimed {
			return err
		}
		n, err := tx.Exec(`
			INSERT INTO pdp_piece_mh_to_commp (mhash, size, commp, commp_v1) VALUES ($1, $2, $3, $4)
			ON CONFLICT DO NOTHING
		`, []byte(digest), res.RawSize, res.PieceCID.String(), v1.String())
		if err != nil {
			return fmt.Errorf("recording commP: %w", err)
		}
		if n == 0 {
			// A layer stored for any piece but the recorded one would stay
			// when the blob is removed.
			var recorded string
			if err := tx.QueryRow(`SELECT commp FROM pdp_piece_mh_to_commp WHERE mhash = $1`, []byte(digest)).Scan(&recorded); err != nil {
				return fmt.Errorf("reading the recorded commP: %w", err)
			}
			if recorded != res.PieceCID.String() {
				log.Errorw("the commP recorded for a blob is not the commP of its data", "blob", digest.String(), "recorded", recorded, "calculated", res.PieceCID)
				return nil
			}
		}
		if !needsCacheLayer(res.PaddedSize) {
			return nil
		}
		return p.addCacheLayer(ctx, res.PieceCID, res.CacheLayer)
	})
}
