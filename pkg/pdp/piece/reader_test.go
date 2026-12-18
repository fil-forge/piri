package piece

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/libforge/testutil"
	"github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/store/blobstore"
	miniostore "github.com/fil-forge/piri/pkg/store/objectstore/minio"
)

// Has reflects the store as it is now: a removed blob is not reported held.
func TestStoreReaderHasFollowsTheStore(t *testing.T) {
	ctx := t.Context()
	bs := blobstore.NewDatastoreStore(dssync.MutexWrap(datastore.NewMapDatastore()))
	r, err := NewStoreReader(bs)
	require.NoError(t, err)
	data := testutil.RandomBytes(t, 32)
	digest := testutil.Must(multihash.Sum(data, multihash.SHA2_256, -1))(t)

	require.NoError(t, bs.Put(ctx, digest, uint64(len(data)), bytes.NewReader(data)))
	has, err := r.Has(ctx, digest)
	require.NoError(t, err)
	require.True(t, has)

	require.NoError(t, bs.Delete(ctx, digest))
	has, err = r.Has(ctx, digest)
	require.NoError(t, err)
	require.False(t, has, "a removed blob is not reported held")
}

// Has closes every object it opens, whatever store backs it.
func TestStoreReaderHasClosesTheObject(t *testing.T) {
	ctx := t.Context()
	bs := &closeCountingStore{Blobstore: blobstore.NewDatastoreStore(dssync.MutexWrap(datastore.NewMapDatastore()))}
	r, err := NewStoreReader(bs)
	require.NoError(t, err)
	data := testutil.RandomBytes(t, 32)
	digest := testutil.Must(multihash.Sum(data, multihash.SHA2_256, -1))(t)
	require.NoError(t, bs.Put(ctx, digest, uint64(len(data)), bytes.NewReader(data)))

	_, err = r.Has(ctx, digest)
	require.NoError(t, err)

	require.Equal(t, closeCounts{opened: 1, closed: 1}, bs.counts)
}

// A MinIO object runs a goroutine until it is closed, so Has on a held blob
// leaked one goroutine per call.
func TestStoreReaderHasLeavesNoMinioGoroutine(t *testing.T) {
	ctx := t.Context()
	r, err := NewStoreReader(blobstore.NewS3Store(newFakeS3Store(t)))
	require.NoError(t, err)
	digest := testutil.Must(multihash.Sum([]byte("held"), multihash.SHA2_256, -1))(t)

	const calls = 20
	for range calls {
		_, err := r.Has(ctx, digest)
		require.NoError(t, err)
	}

	require.Eventually(t, func() bool { return countMinioObjectGoroutines() == 0 },
		2*time.Second, 10*time.Millisecond,
		"Has left MinIO object goroutines running")
}

type closeCounts struct {
	opened, closed int
}

// closeCountingStore counts the objects Get opens and the bodies closed.
type closeCountingStore struct {
	blobstore.Blobstore
	counts closeCounts
}

func (s *closeCountingStore) Get(ctx context.Context, digest multihash.Multihash, opts ...blobstore.GetOption) (blobstore.Object, error) {
	obj, err := s.Blobstore.Get(ctx, digest, opts...)
	if err != nil {
		return nil, err
	}
	s.counts.opened++
	return &closeCountingObject{Object: obj, counts: &s.counts}, nil
}

type closeCountingObject struct {
	blobstore.Object
	counts *closeCounts
}

func (o *closeCountingObject) Body() io.ReadCloser {
	return &closeCountingBody{ReadCloser: o.Object.Body(), counts: o.counts}
}

type closeCountingBody struct {
	io.ReadCloser
	counts *closeCounts
}

func (b *closeCountingBody) Close() error {
	b.counts.closed++
	return b.ReadCloser.Close()
}

// newFakeS3Store returns a MinIO store backed by a server that reports every
// bucket and object as present. Checking that a blob is held needs only HEAD
// requests, and minio-go starts an object's goroutine before any GET.
func newFakeS3Store(t *testing.T) *miniostore.Store {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodHead {
			t.Errorf("fake S3 got %s %s, expected only HEAD requests", req.Method, req.URL)
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		w.Header().Set("Content-Length", "4")
		w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	endpoint, err := url.Parse(srv.URL)
	require.NoError(t, err)

	store, err := miniostore.New(endpoint.Host, "blobs", minio.Options{
		Creds:  credentials.NewStaticV4("minioadmin", "minioadmin", ""),
		Region: "us-east-1",
	})
	require.NoError(t, err)
	return store
}

// countMinioObjectGoroutines counts the goroutines minio-go's GetObject
// started that are still running.
func countMinioObjectGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	var count int
	for stack := range strings.SplitSeq(string(buf), "\n\n") {
		if strings.Contains(stack, "minio-go/v7.(*Client).GetObject") {
			count++
		}
	}
	return count
}
