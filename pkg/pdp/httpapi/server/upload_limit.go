package server

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/labstack/echo/v5"
	"go.opentelemetry.io/otel/attribute"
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
	slots      chan struct{}
	inFlight   metric.Int64UpDownCounter
	uploads    metric.Int64Counter
	slotsInUse metric.Float64Counter
}

// Outcomes of an upload's request for a slot, the outcome attribute of
// piri_pdp_piece_uploads.
var (
	uploadAdmitted = metric.WithAttributes(attribute.String("outcome", "admitted"))
	uploadRejected = metric.WithAttributes(attribute.String("outcome", "rejected"))
)

// newUploadLimiter exports what an operator needs to tell whether maxUploads
// is enough for the load: the limit, how many uploads it admits and refuses,
// and how much of it uploads use on average. The in-flight gauge is sampled
// once per scrape and misses bursts between scrapes; the slot-seconds counter
// does not, because its rate is the average number of uploads in flight over
// the whole interval.
func newUploadLimiter(maxUploads int, meter metric.Meter) (*uploadLimiter, error) {
	if maxUploads <= 0 {
		return nil, fmt.Errorf("max concurrent uploads must be positive, got %d", maxUploads)
	}
	if _, err := meter.Int64ObservableGauge(
		"piri_pdp_piece_uploads_limit",
		metric.WithDescription("Piece uploads the node receives at once, pdp.piece.max_concurrent_uploads"),
		metric.WithUnit("{upload}"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(int64(maxUploads))
			return nil
		}),
	); err != nil {
		return nil, fmt.Errorf("create piece uploads limit gauge: %w", err)
	}
	inFlight, err := meter.Int64UpDownCounter(
		"piri_pdp_piece_uploads_in_flight",
		metric.WithDescription("Piece uploads being received"),
		metric.WithUnit("{upload}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create piece uploads in flight counter: %w", err)
	}
	uploads, err := meter.Int64Counter(
		"piri_pdp_piece_uploads",
		metric.WithDescription("Piece upload requests, by whether a slot was free (admitted) or all pdp.piece.max_concurrent_uploads were taken and the request was refused with 503 (rejected)"),
		metric.WithUnit("{upload}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create piece uploads counter: %w", err)
	}
	slotsInUse, err := meter.Float64Counter(
		"piri_pdp_piece_upload_slot_seconds",
		metric.WithDescription("Time admitted piece uploads held their slots, summed over uploads and added when each ends; its rate is the average number of uploads in flight"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("create piece upload slot seconds counter: %w", err)
	}
	// Export every series from the start. Prometheus reads a counter's first
	// sample as its starting point, so an increase that creates the series
	// would never show in rate() or increase().
	ctx := context.Background()
	uploads.Add(ctx, 0, uploadAdmitted)
	uploads.Add(ctx, 0, uploadRejected)
	slotsInUse.Add(ctx, 0)
	return &uploadLimiter{
		slots:      make(chan struct{}, maxUploads),
		inFlight:   inFlight,
		uploads:    uploads,
		slotsInUse: slotsInUse,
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
			l.uploads.Add(ctx, 1, uploadRejected)
			c.Response().Header().Set("Retry-After", strconv.Itoa(int(uploadRetryAfter.Seconds())))
			// The body is left unread. Go's HTTP server closes the connection
			// after answering rather than reading a large body to the end.
			return types.NewErrorf(types.KindUnavailable,
				"node is receiving %d uploads, its limit; retry later", cap(l.slots))
		}
		admitted := time.Now()
		l.uploads.Add(ctx, 1, uploadAdmitted)
		l.inFlight.Add(ctx, 1)
		defer func() {
			l.inFlight.Add(ctx, -1)
			l.slotsInUse.Add(ctx, time.Since(admitted).Seconds())
			<-l.slots
		}()
		return next(c)
	}
}
