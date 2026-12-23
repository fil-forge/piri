package minio

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mib = 1 << 20

// zeros is an endless stream of zero bytes. Wrapped in an io.LimitReader it
// is not seekable, like the request body of an upload, so minio-go cannot
// read parts of it in place and must buffer them.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// TestPutRequests checks which S3 requests a Put of each size makes: one
// streaming PUT up to 16 MiB, and 8 MiB parts above that.
func TestPutRequests(t *testing.T) {
	type requests struct {
		SinglePuts, PartPuts, BytesWritten int64
	}
	cases := []struct {
		size     int64
		expected requests
	}{
		{size: 1 * mib, expected: requests{SinglePuts: 1, BytesWritten: 1 * mib}},
		{size: 16 * mib, expected: requests{SinglePuts: 1, BytesWritten: 16 * mib}},
		{size: 16*mib + 1, expected: requests{PartPuts: 3, BytesWritten: 16*mib + 1}},
		{size: 254 * mib, expected: requests{PartPuts: 32, BytesWritten: 254 * mib}},
	}
	for _, tc := range cases {
		t.Run(byteSize(tc.size), func(t *testing.T) {
			fake := newFakeS3(t)
			store := fake.newStore(t)

			err := store.Put(context.Background(), "key", uint64(tc.size), io.LimitReader(zeros{}, tc.size))
			require.NoError(t, err)

			assert.Equal(t, tc.expected, requests{
				SinglePuts:   fake.singlePuts.Load(),
				PartPuts:     fake.partPuts.Load(),
				BytesWritten: fake.bytesWritten.Load(),
			})
		})
	}
}

// TestPutMemory bounds what one Put allocates. Uploads run concurrently and
// each holds its buffers until it ends, so this bound times the number of
// uploads in flight is what uploads cost the node. minio-go's parallel path
// with 4 threads of 16 MiB parts allocated 66 MiB for a 17 MiB object.
func TestPutMemory(t *testing.T) {
	cases := []struct {
		size     int64
		maxBytes uint64
	}{
		{size: 16 * mib, maxBytes: 4 * mib},
		{size: 17 * mib, maxBytes: 24 * mib},
		{size: 64 * mib, maxBytes: 32 * mib},
	}
	for _, tc := range cases {
		t.Run(byteSize(tc.size), func(t *testing.T) {
			store := newFakeS3(t).newStore(t)
			// Warm up the HTTP connection and client state, so the
			// measured Put counts only what each upload allocates.
			require.NoError(t, store.Put(context.Background(), "warmup", 1, io.LimitReader(zeros{}, 1)))

			allocated := measureAllocated(func() {
				err := store.Put(context.Background(), "key", uint64(tc.size), io.LimitReader(zeros{}, tc.size))
				require.NoError(t, err)
			})

			assert.LessOrEqual(t, allocated, tc.maxBytes, "bytes allocated by one Put")
		})
	}
}

func measureAllocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func byteSize(size int64) string {
	if size%mib == 0 {
		return fmt.Sprintf("%d MiB", size/mib)
	}
	return fmt.Sprintf("%d bytes", size)
}
