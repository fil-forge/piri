package server

import (
	"context"
	"fmt"

	"github.com/labstack/echo/v5"
	"go.opentelemetry.io/otel/metric"
)

// uploadMetrics counts the piece uploads in progress: PUT
// /pdp/piece/upload/:uploadUUID requests from the moment the route takes them
// until the handler returns, which is after the bytes are hashed and written
// to the blob store. Each upload in progress holds the object store's write
// buffers, so the count, times the buffers one upload holds, accounts for
// most of a busy node's memory. A count that grows while the upload rate
// stays flat means each upload takes longer.
type uploadMetrics struct {
	inProgress metric.Int64UpDownCounter
}

func newUploadMetrics(meter metric.Meter) (*uploadMetrics, error) {
	inProgress, err := meter.Int64UpDownCounter(
		"piri_pdp_piece_uploads_in_progress",
		metric.WithDescription("Piece uploads (PUT /pdp/piece/upload/:uploadUUID) the node is receiving and storing now"),
		metric.WithUnit("{upload}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create piece uploads in progress counter: %w", err)
	}
	return &uploadMetrics{inProgress: inProgress}, nil
}

// trackUploadInProgress counts the request as an upload in progress until
// next returns. A nil receiver counts nothing.
func (m *uploadMetrics) trackUploadInProgress(next echo.HandlerFunc) echo.HandlerFunc {
	if m == nil {
		return next
	}
	return func(c *echo.Context) error {
		ctx := context.WithoutCancel(c.Request().Context())
		m.inProgress.Add(ctx, 1)
		defer m.inProgress.Add(ctx, -1)
		return next(c)
	}
}
