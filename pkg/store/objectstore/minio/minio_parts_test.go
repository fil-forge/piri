package minio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/lib/verifyread"
)

// partServer answers the requests of a multipart upload in process. It holds
// every part it receives until release is closed, so a test can count the
// parts in flight together.
type partServer struct {
	release chan struct{}
	mu      sync.Mutex
	sizes   []int64
	// completed is set once an upload is completed, which stores the object.
	completed bool
}

func (s *partServer) RoundTrip(req *http.Request) (*http.Response, error) {
	body := ""
	query := req.URL.Query()
	switch {
	case req.Method == http.MethodPut:
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			return nil, err
		}
		// The body also carries the signature of each chunk.
		size, err := strconv.ParseInt(req.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.sizes = append(s.sizes, size)
		s.mu.Unlock()
		<-s.release
	case req.Method == http.MethodPost && query.Has("uploads"):
		body = "<InitiateMultipartUploadResult><UploadId>upload</UploadId></InitiateMultipartUploadResult>"
	case req.Method == http.MethodPost && query.Has("uploadId"):
		s.mu.Lock()
		s.completed = true
		s.mu.Unlock()
		body = "<CompleteMultipartUploadResult><Bucket>blobs</Bucket><ETag>etag</ETag></CompleteMultipartUploadResult>"
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Etag": {`"etag"`}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func (s *partServer) received() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.sizes...)
}

func TestPutSendsPartsAsConfigured(t *testing.T) {
	const mib = 1 << 20
	testCases := []struct {
		description string
		opts        []Option
		inFlight    int
		partSize    int64
	}{
		{description: "unset", inFlight: 4, partSize: 16 * mib},
		{description: "zero", opts: []Option{WithUploadParts(0, 0)}, inFlight: 4, partSize: 16 * mib},
		{description: "one part at a time", opts: []Option{WithUploadParts(1, 0)}, inFlight: 1, partSize: 16 * mib},
		{description: "both set", opts: []Option{WithUploadParts(6, 5*mib)}, inFlight: 6, partSize: 5 * mib},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := &partServer{release: make(chan struct{})}
				store, err := New("s3.example.com", "blobs", minio.Options{
					Creds:     credentials.NewStaticV4("minioadmin", "minioadmin", ""),
					Region:    "us-east-1",
					Transport: srv,
				}, tc.opts...)
				require.NoError(t, err)

				// One part more than are sent at once.
				size := int64(tc.inFlight+1) * tc.partSize
				done := make(chan error, 1)
				go func() {
					// A reader without ReadAt, as a blob's body is.
					body := io.MultiReader(bytes.NewReader(make([]byte, size)))
					done <- store.Put(context.Background(), "key", uint64(size), body)
				}()

				synctest.Wait()
				assert.Len(t, srv.received(), tc.inFlight, "parts in flight together")

				close(srv.release)
				require.NoError(t, <-done)
				sizes := srv.received()
				require.Len(t, sizes, tc.inFlight+1)
				for _, got := range sizes {
					require.Equal(t, tc.partSize, got)
				}
			})
		})
	}
}

// The digest and length of a body are known to be wrong only at its end. A size
// that is a whole number of parts is the one minio-go fills its last buffer
// with, and so does not read past.
func TestPutOnePartAtATimeRefusesBadBody(t *testing.T) {
	const partSize = 5 << 20
	const size = 2 * partSize
	good := make([]byte, size)
	digest := sha256.Sum256(good)
	corrupt := bytes.Clone(good)
	corrupt[0] = 1

	testCases := []struct {
		description string
		body        io.Reader
		want        error
	}{
		{description: "corrupt", body: bytes.NewReader(corrupt), want: verifyread.ErrHashMismatch},
		{description: "corrupt, EOF with the last bytes", body: iotest.DataErrReader(bytes.NewReader(corrupt)), want: verifyread.ErrHashMismatch},
		{description: "one byte too long", body: bytes.NewReader(append(bytes.Clone(good), 0)), want: verifyread.ErrSizeMismatch},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			srv := &partServer{release: make(chan struct{})}
			close(srv.release)
			store, err := New("s3.example.com", "blobs", minio.Options{
				Creds:     credentials.NewStaticV4("minioadmin", "minioadmin", ""),
				Region:    "us-east-1",
				Transport: srv,
			}, WithUploadParts(1, partSize))
			require.NoError(t, err)

			body, err := verifyread.New(tc.body, sha256.New(), digest[:], verifyread.WithExpectedSize(size))
			require.NoError(t, err)
			require.ErrorIs(t, store.Put(t.Context(), "key", size, body), tc.want)
			require.False(t, srv.completed)
		})
	}
}
