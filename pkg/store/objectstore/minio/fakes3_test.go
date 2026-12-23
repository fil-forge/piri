package minio

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// fakeS3 answers the S3 calls a Put makes and discards the bytes it receives,
// so a test can measure what the client side of an upload allocates without a
// MinIO server.
type fakeS3 struct {
	server       *httptest.Server
	singlePuts   atomic.Int64
	partPuts     atomic.Int64
	bytesWritten atomic.Int64
}

func newFakeS3(t testing.TB) *fakeS3 {
	t.Helper()
	f := &fakeS3{}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	n, _ := io.Copy(io.Discard, r.Body)
	// A body sent with a streaming signature is framed in signed chunks; the
	// header gives the size of the data inside them.
	if decoded, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64); err == nil {
		n = decoded
	}
	query := r.URL.Query()
	key := strings.Trim(r.URL.Path, "/")
	isBucket := !strings.Contains(key, "/")
	switch {
	case r.Method == http.MethodHead && isBucket:
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && query.Has("uploads"):
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>%s</Key><UploadId>upload</UploadId></InitiateMultipartUploadResult>`, key)
	case r.Method == http.MethodPut && query.Has("partNumber"):
		f.partPuts.Add(1)
		f.bytesWritten.Add(n)
		w.Header().Set("ETag", `"part"`)
	case r.Method == http.MethodPost && query.Has("uploadId"):
		fmt.Fprintf(w, `<CompleteMultipartUploadResult><Bucket>bucket</Bucket><Key>%s</Key><ETag>"object"</ETag></CompleteMultipartUploadResult>`, key)
	case r.Method == http.MethodPut && !isBucket:
		f.singlePuts.Add(1)
		f.bytesWritten.Add(n)
		w.Header().Set("ETag", `"object"`)
	default:
		http.Error(w, "fakeS3 does not handle "+r.Method+" "+r.URL.String(), http.StatusNotImplemented)
	}
}

func (f *fakeS3) newStore(t testing.TB) *Store {
	t.Helper()
	store, err := New(strings.TrimPrefix(f.server.URL, "http://"), "bucket", minio.Options{
		Creds: credentials.NewStaticV4("access", "secret", ""),
		// A region skips the bucket location lookup.
		Region: "us-east-1",
	})
	if err != nil {
		t.Fatalf("creating store against fakeS3: %v", err)
	}
	return store
}
