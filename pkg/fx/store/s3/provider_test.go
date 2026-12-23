package s3

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/internal/testutil"
	"github.com/fil-forge/piri/pkg/store/objectstore"
	minio_store "github.com/fil-forge/piri/pkg/store/objectstore/minio"
)

func TestNewStoresPlacesObjects(t *testing.T) {
	if os.Getenv("CI") != "" && runtime.GOOS == "darwin" {
		t.Skip("testcontainers not supported on darwin in CI")
	}
	endpoint := testutil.StartMinioContainer(t)

	testCases := []struct {
		description  string
		bucketPrefix string
		path         string
		bucket       string
		pdpKey       string
		ipniKey      string
	}{
		{description: `bucket prefix "piri-"`, bucketPrefix: "piri-", bucket: "piri-pdp", pdpKey: "blob", ipniKey: "ipni/advert"},
		{description: `path "fil-one/piri-0/"`, path: "fil-one/piri-0/", bucket: "fil-one", pdpKey: "piri-0/pdp/blob", ipniKey: "piri-0/ipni/advert"},
	}
	for _, tc := range testCases {
		t.Run(fmt.Sprintf("%s keeps the objects in %s", tc.description, tc.bucket), func(t *testing.T) {
			ctx := t.Context()
			stores, err := NewStores(app.StorageConfig{S3: &app.S3Config{
				Endpoint:     endpoint,
				BucketPrefix: tc.bucketPrefix,
				Path:         tc.path,
				Credentials:  app.Credentials{AccessKeyID: "minioadmin", SecretAccessKey: "minioadmin"},
				Insecure:     true,
			}})
			require.NoError(t, err)
			put(ctx, t, stores.PDP, "blob")
			put(ctx, t, stores.IPNI, "advert")

			bucket, err := minio_store.New(endpoint, tc.bucket, minio.Options{
				Creds: credentials.NewStaticV4("minioadmin", "minioadmin", ""),
			})
			require.NoError(t, err)
			var keys []string
			for key, err := range bucket.ListPrefix(ctx, "") {
				require.NoError(t, err)
				keys = append(keys, key)
			}
			require.ElementsMatch(t, []string{tc.pdpKey, tc.ipniKey}, keys)
		})
	}
}

// Every store NewStores builds takes the part settings from the config. The
// server answers no part until all five have arrived, one more than the default
// sends at once, and at the default part size there are only two.
func TestNewStoresUploadParts(t *testing.T) {
	const concurrency, partSize = 5, 5 << 20
	for name, cfg := range map[string]app.S3Config{
		"bucket prefix": {BucketPrefix: "piri-"},
		"path":          {Path: "fil-one/piri-0/"},
	} {
		t.Run(name, func(t *testing.T) {
			var parts atomic.Int64
			release := make(chan struct{}, concurrency)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				_, _ = io.Copy(io.Discard, req.Body)
				query := req.URL.Query()
				w.Header().Set("ETag", `"etag"`)
				switch {
				case query.Has("location"):
					_, _ = io.WriteString(w, "<LocationConstraint>us-east-1</LocationConstraint>")
				case query.Has("uploads"):
					_, _ = io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>upload</UploadId></InitiateMultipartUploadResult>")
				case query.Has("partNumber"):
					if parts.Add(1) == concurrency {
						for range concurrency {
							release <- struct{}{}
						}
					}
					select {
					case <-release:
					case <-req.Context().Done():
					}
				case query.Has("uploadId"):
					_, _ = io.WriteString(w, "<CompleteMultipartUploadResult><Bucket>blobs</Bucket><ETag>etag</ETag></CompleteMultipartUploadResult>")
				}
			}))
			t.Cleanup(srv.Close)
			cfg.Endpoint = strings.TrimPrefix(srv.URL, "http://")
			cfg.Credentials = app.Credentials{AccessKeyID: "minioadmin", SecretAccessKey: "minioadmin"}
			cfg.Insecure = true
			cfg.UploadPartConcurrency = concurrency
			cfg.UploadPartSize = partSize
			stores, err := NewStores(app.StorageConfig{S3: &cfg})
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			data := make([]byte, concurrency*partSize)
			for _, store := range []objectstore.Store{stores.PDP, stores.IPNI} {
				parts.Store(0)
				require.NoError(t, store.Put(ctx, "key", uint64(len(data)), bytes.NewReader(data)))
				require.EqualValues(t, concurrency, parts.Load())
			}
		})
	}
}

func put(ctx context.Context, t *testing.T, store objectstore.Store, key string) {
	data := []byte("hello")
	require.NoError(t, store.Put(ctx, key, uint64(len(data)), bytes.NewReader(data)))
}
