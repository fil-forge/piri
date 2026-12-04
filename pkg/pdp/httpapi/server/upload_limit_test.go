package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/fil-forge/piri/pkg/pdp/httpapi/server/middleware"
)

const largeUploadSize = 64 << 20

// uploadServer serves PUT /upload behind an uploadLimiter of one slot. The
// handler reads the body, then holds its slot until the test releases it.
type uploadServer struct {
	url     string
	reader  *sdkmetric.ManualReader
	started chan struct{}
	release chan struct{}
}

func newUploadServer(t *testing.T) *uploadServer {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	limiter, err := newUploadLimiter(1, sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"))
	require.NoError(t, err)

	s := &uploadServer{reader: reader, started: make(chan struct{}, 1), release: make(chan struct{})}
	e := echo.New()
	e.HTTPErrorHandler = middleware.CustomHTTPErrorHandler
	e.PUT("/upload", func(c *echo.Context) error {
		if _, err := io.Copy(io.Discard, c.Request().Body); err != nil {
			return err
		}
		s.started <- struct{}{}
		<-s.release
		return c.NoContent(http.StatusNoContent)
	}, limiter.middleware)
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)
	s.url = server.URL + "/upload"
	return s
}

// holdSlot starts an upload and returns once its handler holds the only
// slot. The upload ends when the test closes s.release.
func (s *uploadServer) holdSlot(t *testing.T) <-chan *http.Response {
	t.Helper()
	done := make(chan *http.Response, 1)
	go func() {
		res, err := put(s.url, 1)
		if err != nil {
			t.Errorf("holding upload: %v", err)
		}
		done <- res
	}()
	<-s.started
	return done
}

// put uploads size zero bytes from a stream that is not seekable, like a
// client sending a piece.
func put(url string, size int64) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPut, url, io.LimitReader(zeroReader{}, size))
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res, nil
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestUploadLimiterRefusesUploadOverTheLimit(t *testing.T) {
	s := newUploadServer(t)
	s.holdSlot(t)
	t.Cleanup(func() { close(s.release) })

	res, err := put(s.url, largeUploadSize)
	require.NoError(t, err, "the client must receive the 503, not a broken connection")

	assert.Equal(t,
		map[string]string{"status": res.Status, "Retry-After": res.Header.Get("Retry-After")},
		map[string]string{"status": "503 Service Unavailable", "Retry-After": "10"},
	)
}

func TestUploadLimiterAdmitsUploadOnceASlotIsFree(t *testing.T) {
	s := newUploadServer(t)
	held := s.holdSlot(t)
	s.release <- struct{}{}
	<-held

	go func() { s.release <- struct{}{} }()
	res, err := put(s.url, largeUploadSize)
	require.NoError(t, err)

	assert.Equal(t, http.StatusNoContent, res.StatusCode)
}

func TestUploadLimiterMetrics(t *testing.T) {
	s := newUploadServer(t)
	s.holdSlot(t)
	t.Cleanup(func() { close(s.release) })
	_, err := put(s.url, 1)
	require.NoError(t, err)

	assert.Equal(t,
		map[string]float64{
			"piri_pdp_piece_uploads_limit":             1,
			"piri_pdp_piece_uploads_in_flight":         1,
			"piri_pdp_piece_uploads{outcome=admitted}": 1,
			"piri_pdp_piece_uploads{outcome=rejected}": 1,
			"piri_pdp_piece_upload_slot_seconds":       0,
		},
		collectMetrics(t, s.reader),
	)
}

// The slot seconds of an upload are added when it ends, so their rate over
// a window is the average number of uploads in flight in it.
func TestUploadLimiterCountsSlotSeconds(t *testing.T) {
	s := newUploadServer(t)
	held := s.holdSlot(t)
	time.Sleep(100 * time.Millisecond)
	s.release <- struct{}{}
	<-held

	assert.GreaterOrEqual(t, collectMetrics(t, s.reader)["piri_pdp_piece_upload_slot_seconds"], 0.1)
}

// The limiter guards the upload route that RegisterRoutes serves.
func TestUploadRouteIsLimited(t *testing.T) {
	limiter, err := newUploadLimiter(1, sdkmetric.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	limiter.slots <- struct{}{}
	passthrough := func(next echo.HandlerFunc) echo.HandlerFunc { return next }
	h := &PDPHandler{jwtMiddleware: passthrough, uploads: limiter}
	e := echo.New()
	e.HTTPErrorHandler = middleware.CustomHTTPErrorHandler
	h.RegisterRoutes(e)
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)

	res, err := put(server.URL+"/pdp/piece/upload/7f1d6c8e-5f0a-4b8e-9d33-1c2b3a4d5e6f", 1)
	require.NoError(t, err)

	assert.Equal(t, http.StatusServiceUnavailable, res.StatusCode)
}

func TestNewUploadLimiterRejectsNonPositiveLimit(t *testing.T) {
	for _, limit := range []int{0, -1} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			_, err := newUploadLimiter(limit, sdkmetric.NewMeterProvider().Meter("test"))
			assert.ErrorContains(t, err, "must be positive")
		})
	}
}

// collectMetrics reads every metric the reader holds, keyed by name and, for
// a data point with an outcome, the outcome.
func collectMetrics(t *testing.T, reader *sdkmetric.ManualReader) map[string]float64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	values := map[string]float64{}
	key := func(name string, attrs attribute.Set) string {
		if outcome, ok := attrs.Value("outcome"); ok {
			return fmt.Sprintf("%s{outcome=%s}", name, outcome.AsString())
		}
		return name
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					values[key(m.Name, dp.Attributes)] += float64(dp.Value)
				}
			case metricdata.Sum[float64]:
				for _, dp := range data.DataPoints {
					values[key(m.Name, dp.Attributes)] += dp.Value
				}
			case metricdata.Gauge[int64]:
				for _, dp := range data.DataPoints {
					values[key(m.Name, dp.Attributes)] = float64(dp.Value)
				}
			}
		}
	}
	return values
}
