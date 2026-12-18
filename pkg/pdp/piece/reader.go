package piece

import (
	"context"
	"errors"
	"fmt"

	"github.com/fil-forge/piri/pkg/pdp/types"
	"github.com/fil-forge/piri/pkg/store"
	"github.com/fil-forge/piri/pkg/store/blobstore"
	"github.com/multiformats/go-multihash"
)

type StoreReader struct {
	store blobstore.Blobstore
}

func NewStoreReader(store blobstore.Blobstore) (types.PieceReaderAPI, error) {
	return &StoreReader{store: store}, nil
}

func (r *StoreReader) Read(ctx context.Context, blob multihash.Multihash, options ...types.ReadPieceOption) (*types.PieceReader, error) {
	cfg := types.ReadPieceConfig{}
	cfg.ProcessOptions(options)

	var getOptions []blobstore.GetOption
	if cfg.ByteRange.Start > 0 || cfg.ByteRange.End != nil {
		getOptions = append(getOptions, blobstore.WithRange(cfg.ByteRange.Start, cfg.ByteRange.End))
	}

	obj, err := r.store.Get(ctx, blob, getOptions...)
	if err != nil {
		return nil, fmt.Errorf("reading data: %w", err)
	}

	// Note: `Size` must reflect the *total* data size, not just the requested range length.
	// Browser and CDN caching depend on knowing the full entity size for correct handling of
	// HTTP 206 Partial Content responses (Content-Range: bytes start-end/totalSize).
	// If we report only the slice length, caches can’t reassemble or resume downloads correctly,
	// ETags become inconsistent, and progress reporting breaks.
	// The range length (end-start+1) should be tracked separately if needed for Content-Length.
	return &types.PieceReader{
		Size: obj.Size(),
		Data: obj.Body(),
	}, nil
}

// Has asks the store every time: a blob can be removed, and a staged one moves
// to its digest's key, so an earlier answer says nothing about now.
//
// The object Get opens is closed unread. A MinIO object holds a goroutine
// until it is closed, and closing it before the first read sends no request.
func (r *StoreReader) Has(ctx context.Context, blob multihash.Multihash) (bool, error) {
	obj, err := r.store.Get(ctx, blob)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, types.WrapError(types.KindInternal, "failed to read data", err)
	}
	_ = obj.Body().Close()
	return true, nil
}
