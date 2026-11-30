package server

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/labstack/echo/v5"
	"go.opentelemetry.io/otel/metric"

	"github.com/fil-forge/piri/pkg/pdp/types"
)

const (
	// DefaultMaxConcurrentUploads is how many piece uploads the node receives
	// at once when pdp.piece.max_concurrent_uploads is not set. An upload
	// larger than 16 MiB holds about 16 MiB of part buffers while it is sent
	// to an S3 store, and the Go heap runs up to twice its live size between
	// collections, so 64 uploads stay within about 2 GiB.
	DefaultMaxConcurrentUploads = 64

	// uploadRetryAfter is what a refused upload is told to wait before trying
	// again. Uploads of the largest pieces take seconds, so a slot is likely
	// free by then.
	uploadRetryAfter = 10 * time.Second
)

// uploadLimiter caps the number of piece uploads received at once. Every
// upload holds memory until it ends, so without a cap a burst of uploads
// grows the heap until the node runs out of memory. An upload over the cap is
// refused with 503 and a Retry-After header instead of waiting: a waiting
// request holds its connection, and its client cannot tell it from a stalled
// one.
type uploadLimiter struct {
	slots    chan struct{}
	inFlight metric.Int64UpDownCounter
	rejected metric.Int64Counter
}

func newUploadLimiter(maxUploads int, meter metric.Meter) (*uploadLimiter, error) {
	if maxUploads <= 0 {
		return nil, fmt.Errorf("max concurrent uploads must be positive, got %d", maxUploads)
	}
	inFlight, err := meter.Int64UpDownCounter(
		"piri_pdp_piece_uploads_in_flight",
		metric.WithDescription("Piece uploads being received"),
		metric.WithUnit("{upload}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create piece uploads in flight counter: %w", err)
	}
	rejected, err := meter.Int64Counter(
		"piri_pdp_piece_uploads_rejected",
		metric.WithDescription("Piece uploads refused with 503 because the node was receiving as many as pdp.piece.max_concurrent_uploads"),
		metric.WithUnit("{upload}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create piece uploads rejected counter: %w", err)
	}
	return &uploadLimiter{
		slots:    make(chan struct{}, maxUploads),
		inFlight: inFlight,
		rejected: rejected,
	}, nil
}

// middleware admits an upload when a slot is free and holds the slot until
// the upload's handler returns.
func (l *uploadLimiter) middleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		// Metrics outlive the request, so they take no request context.
		ctx := context.Background()
		select {
		case l.slots <- struct{}{}:
		default:
			l.rejected.Add(ctx, 1)
			c.Response().Header().Set("Retry-After", strconv.Itoa(int(uploadRetryAfter.Seconds())))
			// The body is left unread. Go's HTTP server closes the connection
			// after answering rather than reading a large body to the end.
			return types.NewErrorf(types.KindUnavailable,
				"node is receiving %d uploads, its limit; retry later", cap(l.slots))
		}
		l.inFlight.Add(ctx, 1)
		defer func() {
			l.inFlight.Add(ctx, -1)
			<-l.slots
		}()
		return next(c)
	}
}
