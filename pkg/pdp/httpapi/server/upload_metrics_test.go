package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func newRecordedUploadMetrics(t *testing.T) (*uploadMetrics, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	m, err := newUploadMetrics(provider.Meter("test"))
	require.NoError(t, err)
	return m, reader
}

// collectUploadsInProgress reads piri_pdp_piece_uploads_in_progress.
func collectUploadsInProgress(t *testing.T, reader *sdkmetric.ManualReader) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "piri_pdp_piece_uploads_in_progress" {
				return m.Data.(metricdata.Sum[int64]).DataPoints[0].Value
			}
		}
	}
	t.Fatal("piri_pdp_piece_uploads_in_progress not exported")
	return 0
}

// serveUpload runs one upload request through the tracking middleware into
// handler.
func serveUpload(t *testing.T, m *uploadMetrics, handler echo.HandlerFunc) error {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/pdp/piece/upload/x", strings.NewReader("any-bytes"))
	c := echo.New().NewContext(req, httptest.NewRecorder())
	return m.trackUploadInProgress(handler)(c)
}

func TestTrackUploadInProgress_CountsTheUploadWhileTheHandlerRuns(t *testing.T) {
	m, reader := newRecordedUploadMetrics(t)
	var during int64

	require.NoError(t, serveUpload(t, m, func(c *echo.Context) error {
		during = collectUploadsInProgress(t, reader)
		return nil
	}))

	require.EqualValues(t, 1, during)
}

func TestTrackUploadInProgress_StopsCountingWhenTheHandlerReturns(t *testing.T) {
	m, reader := newRecordedUploadMetrics(t)
	require.NoError(t, serveUpload(t, m, func(c *echo.Context) error { return nil }))

	require.Zero(t, collectUploadsInProgress(t, reader))
}

func TestTrackUploadInProgress_StopsCountingWhenTheHandlerFails(t *testing.T) {
	m, reader := newRecordedUploadMetrics(t)
	require.Error(t, serveUpload(t, m, func(c *echo.Context) error { return errors.New("any store failure") }))

	require.Zero(t, collectUploadsInProgress(t, reader))
}

func TestTrackUploadInProgress_NilCountsNothing(t *testing.T) {
	var m *uploadMetrics

	require.NoError(t, serveUpload(t, m, func(c *echo.Context) error { return nil }))
}
