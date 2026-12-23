package minio

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
)

// Requests reuse the connections earlier ones left idle, so a second round of
// concurrent reads opens none.
func TestConcurrentReadsReuseConnections(t *testing.T) {
	const concurrent = 100
	var conns atomic.Int64
	var arrived sync.WaitGroup
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet {
			// Hold each GET until the whole round has arrived, so that they
			// are in flight together.
			arrived.Done()
			arrived.Wait()
		}
		w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", "4")
		_, _ = io.WriteString(w, "blob")
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	endpoint, err := url.Parse(srv.URL)
	require.NoError(t, err)
	store, err := New(endpoint.Host, "blobs", minio.Options{
		Creds:  credentials.NewStaticV4("minioadmin", "minioadmin", ""),
		Region: "us-east-1",
	})
	require.NoError(t, err)

	round := func() {
		arrived.Add(concurrent)
		var wg sync.WaitGroup
		for range concurrent {
			wg.Go(func() {
				obj, err := store.Get(context.Background(), "key")
				if err != nil {
					t.Errorf("get: %v", err)
					arrived.Done()
					return
				}
				body := obj.Body()
				data, err := io.ReadAll(body)
				if err != nil || string(data) != "blob" {
					t.Errorf("read %q, %v", data, err)
				}
				_ = body.Close()
			})
		}
		wg.Wait()
	}
	round()
	first := conns.Load()
	round()
	require.LessOrEqual(t, conns.Load()-first, int64(concurrent/10), "connections the second round opened; the first opened %d", first)
}
