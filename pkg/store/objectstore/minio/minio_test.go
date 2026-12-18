package minio

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	logging "github.com/ipfs/go-log/v2"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
	tcminio "github.com/testcontainers/testcontainers-go/modules/minio"

	"github.com/fil-forge/piri/pkg/internal/testutil"
	"github.com/fil-forge/piri/pkg/store/objectstore"
)

func TestBucketCreation(t *testing.T) {
	t.Run("create new bucket", func(t *testing.T) {
		bucketName := uniqueBucketName(t.Name())
		store := createTestStore(t, bucketName)
		require.NotNil(t, store)
	})

	t.Run("use existing bucket", func(t *testing.T) {
		bucketName := uniqueBucketName(t.Name())

		// Create first store (creates bucket)
		store1 := createTestStore(t, bucketName)
		require.NotNil(t, store1)

		// Create second store (uses existing bucket)
		store2, err := New(minioEndpoint(t), bucketName, minio.Options{
			Creds:  credentials.NewStaticV4("minioadmin", "minioadmin", ""),
			Secure: false,
		})
		require.NoError(t, err)
		require.NotNil(t, store2)
	})
}

// The MinIO container starts on first use, so tests that need no server,
// such as those against fakeS3, run without Docker.
var (
	containerOnce sync.Once
	container     *tcminio.MinioContainer
	endpoint      string
	containerErr  error
)

// minioEndpoint returns the address of the shared MinIO container, starting
// it on the first call. Without Docker it skips the test, or fails it in CI.
func minioEndpoint(tb testing.TB) string {
	tb.Helper()
	containerOnce.Do(func() {
		ctx := context.Background()
		container, containerErr = testutil.RunMinioContainer(ctx)
		if containerErr != nil {
			return
		}
		endpoint, containerErr = container.ConnectionString(ctx)
	})
	if containerErr != nil {
		if os.Getenv("CI") != "" {
			tb.Fatalf("starting MinIO container: %v", containerErr)
		}
		tb.Skipf("MinIO unavailable: %v", containerErr)
	}
	return endpoint
}

func TestMain(m *testing.M) {
	if os.Getenv("CI") != "" && runtime.GOOS == "darwin" {
		fmt.Println("Skipping darwin tests, testcontainers not supported in CI")
		os.Exit(0)
	}
	logging.SetDebugLogging()

	code := m.Run()

	if container != nil {
		if err := container.Terminate(context.Background()); err != nil {
			panic(fmt.Sprintf("Failed to terminate container: %v", err))
		}
	}

	os.Exit(code)
}

func createTestStore(t *testing.T, bucketName string) *Store {
	store, err := New(minioEndpoint(t), bucketName, minio.Options{
		Creds:  credentials.NewStaticV4("minioadmin", "minioadmin", ""),
		Secure: false,
	})
	require.NoError(t, err)
	require.NotNil(t, store)
	require.True(t, store.client.IsOnline())
	return store
}

func uniqueBucketName(testName string) string {
	// S3 bucket naming rules:
	// - Must be 3-63 characters
	// - Can only contain lowercase letters, numbers, and hyphens
	// - Cannot start or end with hyphen
	// - Cannot contain underscores or consecutive hyphens
	sanitized := strings.ToLower(testName)
	sanitized = strings.ReplaceAll(sanitized, "/", "-")
	sanitized = strings.ReplaceAll(sanitized, "_", "-")
	sanitized = strings.ReplaceAll(sanitized, " ", "-")

	// Remove any non-alphanumeric characters except hyphens
	var result []rune
	for _, r := range sanitized {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			result = append(result, r)
		}
	}
	sanitized = string(result)

	// Ensure no consecutive hyphens
	for strings.Contains(sanitized, "--") {
		sanitized = strings.ReplaceAll(sanitized, "--", "-")
	}

	// Trim hyphens from start and end
	sanitized = strings.Trim(sanitized, "-")

	// Create bucket name with timestamp
	ts := fmt.Sprintf("%d", time.Now().UnixNano())
	bucketName := fmt.Sprintf("test-%s-%s", sanitized, ts[len(ts)-8:])

	// Ensure max 63 chars
	if len(bucketName) > 63 {
		// Keep last 8 chars of timestamp and adjust test name
		maxTestNameLen := 63 - 6 - 8 // "test-" (5) + "-" (1) + timestamp (8)
		if len(sanitized) > maxTestNameLen {
			sanitized = sanitized[:maxTestNameLen]
		}
		bucketName = fmt.Sprintf("test-%s-%s", sanitized, ts[len(ts)-8:])
	}

	return bucketName
}

// An object over 16 MiB goes up in parts from a body that cannot be seeked,
// as an upload's request body cannot, and must come back byte for byte.
func TestPutMultipartRoundTrip(t *testing.T) {
	ctx := t.Context()
	store := createTestStore(t, uniqueBucketName(t.Name()))
	data := make([]byte, 17<<20)
	for i := range data {
		data[i] = byte(i * 7)
	}

	require.NoError(t, store.Put(ctx, "large", uint64(len(data)), io.LimitReader(bytes.NewReader(data), int64(len(data)))))
	obj, err := store.Get(ctx, "large")
	require.NoError(t, err)
	defer obj.Body().Close()
	got, err := io.ReadAll(obj.Body())
	require.NoError(t, err)

	require.True(t, bytes.Equal(data, got), "the object read back differs from the one written")
}

func TestMove(t *testing.T) {
	ctx := t.Context()
	store := createTestStore(t, uniqueBucketName(t.Name()))
	get := func(key string) ([]byte, error) {
		obj, err := store.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		defer obj.Body().Close()
		return io.ReadAll(obj.Body())
	}

	data := []byte("staged bytes")
	require.NoError(t, store.Put(ctx, "staged-one", uint64(len(data)), bytes.NewReader(data)))
	require.NoError(t, store.Move(ctx, "staged-one", "blob/one.data"))
	got, err := get("blob/one.data")
	require.NoError(t, err)
	require.Equal(t, data, got)
	_, err = get("staged-one")
	require.ErrorIs(t, err, objectstore.ErrNotExist, "the source is removed")

	t.Run("a move already made succeeds", func(t *testing.T) {
		require.NoError(t, store.Move(ctx, "staged-one", "blob/one.data"))
	})

	t.Run("a move interrupted after the copy is finished", func(t *testing.T) {
		require.NoError(t, store.Put(ctx, "staged-two", uint64(len(data)), bytes.NewReader(data)))
		require.NoError(t, store.Put(ctx, "blob/two.data", uint64(len(data)), bytes.NewReader(data)))
		require.NoError(t, store.Move(ctx, "staged-two", "blob/two.data"))
		_, err := get("staged-two")
		require.ErrorIs(t, err, objectstore.ErrNotExist)
	})

	t.Run("moving nothing fails", func(t *testing.T) {
		require.ErrorIs(t, store.Move(ctx, "staged-none", "blob/none.data"), objectstore.ErrNotExist)
	})
}

func TestKeyPrefix(t *testing.T) {
	ctx := t.Context()
	bucketName := uniqueBucketName(t.Name())
	bucket := createTestStore(t, bucketName)
	store, err := New(minioEndpoint(t), bucketName, minio.Options{
		Creds:  credentials.NewStaticV4("minioadmin", "minioadmin", ""),
		Secure: false,
	}, WithKeyPrefix("piri-0/pdp/"))
	require.NoError(t, err)

	data := []byte("hello")
	put := func(t *testing.T, s *Store, key string) {
		require.NoError(t, s.Put(ctx, key, uint64(len(data)), bytes.NewReader(data)))
	}
	existsInBucket := func(t *testing.T, key string) bool {
		exists, err := bucket.Exists(ctx, key)
		require.NoError(t, err)
		return exists
	}

	t.Run("Put writes under the prefix", func(t *testing.T) {
		put(t, store, "put")
		require.True(t, existsInBucket(t, "piri-0/pdp/put"))
	})

	t.Run("Get reads under the prefix", func(t *testing.T) {
		put(t, bucket, "piri-0/pdp/get")
		obj, err := store.Get(ctx, "get")
		require.NoError(t, err)
		defer obj.Body().Close()
		got, err := io.ReadAll(obj.Body())
		require.NoError(t, err)
		require.Equal(t, data, got)
	})

	t.Run("Exists checks under the prefix", func(t *testing.T) {
		put(t, bucket, "piri-0/pdp/exists")
		exists, err := store.Exists(ctx, "exists")
		require.NoError(t, err)
		require.True(t, exists)
	})

	t.Run("Delete removes under the prefix", func(t *testing.T) {
		put(t, bucket, "piri-0/pdp/delete")
		require.NoError(t, store.Delete(ctx, "delete"))
		require.False(t, existsInBucket(t, "piri-0/pdp/delete"))
	})

	t.Run("Move stays under the prefix", func(t *testing.T) {
		put(t, store, "staged")
		require.NoError(t, store.Move(ctx, "staged", "moved"))
		require.True(t, existsInBucket(t, "piri-0/pdp/moved"))
	})

	t.Run("ListPrefix yields keys without the prefix", func(t *testing.T) {
		put(t, bucket, "piri-0/pdp/list/a")
		put(t, bucket, "other/list/b")
		var keys []string
		for key, err := range store.ListPrefix(ctx, "list/") {
			require.NoError(t, err)
			keys = append(keys, key)
		}
		require.Equal(t, []string{"list/a"}, keys)
	})
}
