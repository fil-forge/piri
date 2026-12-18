package telemetry

import (
	"context"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	semconvhttp "go.opentelemetry.io/otel/semconv/v1.37.0/httpconv"

	"github.com/fil-forge/piri/lib/telemetry"
	"github.com/fil-forge/piri/lib/telemetry/metrics"
	"github.com/fil-forge/piri/lib/telemetry/traces"
	"github.com/fil-forge/piri/pkg/build"
	"github.com/fil-forge/piri/pkg/config/app"
)

// serviceNamespace groups Piri with the other Forge services, so their
// telemetry can be selected together without listing each service.name. It
// also becomes the prefix of the Prometheus job label: forge/piri.
const serviceNamespace = "forge"

// defaultPublishInterval is how often a metrics collector that does not
// configure an interval of its own publishes. The provider rejects an interval
// of zero, so a collector that leaves it unset gets this rather than an error.
const defaultPublishInterval = 30 * time.Second

func Setup(ctx context.Context, network string, id string, cfg app.TelemetryConfig) (*telemetry.Telemetry, error) {
	// The network is only a deployment environment for a node running against
	// a network preset. A node configured from a base config names its own.
	environment := cfg.Environment
	if environment == "" {
		environment = network
	}
	if environment == "" {
		log.Warn("neither telemetry.environment nor network configured; telemetry will use 'custom' as deployment environment")
		environment = "custom"
	}

	// Before any exporter exists, so the first failed export already goes
	// through Piri's logger.
	otel.SetErrorHandler(newErrorHandler())

	// Before the runtime producer below is created and the runtime
	// instrumentation starts: both read the opt-in list once.
	if err := optInRuntimeMetrics(); err != nil {
		return nil, err
	}

	// Build metrics collectors list
	var metricCollectors []metrics.CollectorConfig
	for _, c := range cfg.Metrics {
		publishInterval := c.PublishInterval
		if publishInterval == 0 {
			publishInterval = defaultPublishInterval
		}
		metricCollectors = append(metricCollectors, metrics.CollectorConfig{
			Endpoint:        c.Endpoint,
			Insecure:        c.Insecure,
			Headers:         c.Headers,
			PublishInterval: publishInterval,
		})
	}

	// Build trace collectors list
	var traceCollectors []traces.CollectorConfig
	for _, c := range cfg.Traces {
		traceCollectors = append(traceCollectors, traces.CollectorConfig{
			Endpoint:        c.Endpoint,
			Insecure:        c.Insecure,
			Headers:         c.Headers,
			PublishInterval: c.PublishInterval,
		})
	}

	t, err := telemetry.New(
		ctx,
		environment,
		"piri",
		build.Version,
		id,
		metrics.Config{
			Collectors: metricCollectors,
			Options: []sdkmetric.Option{
				sdkmetric.WithView(
					// custom views for http metics with more buckets for histograms
					DefaultHTTPServicerRequestDurationView,
					DefaultHTTPServerRequestBodySizeView,
					DefaultHTTPServerResponseBodySizeView,
				),
				sdkmetric.WithView(runtimeMetricViews()...),
			},
			Producers: []sdkmetric.Producer{runtime.NewProducer()},
		},
		// No sampler option: the SDK's default, ParentBased(AlwaysSample()), starts
		// a trace for every request that arrives without one and follows the
		// caller's decision when it does. OTEL_TRACES_SAMPLER overrides it, for a
		// node that needs to sample less.
		traces.Config{
			Collectors: traceCollectors,
		},
		resource.WithAttributes(semconv.ServiceNamespace(serviceNamespace)),
		// Last, so OTEL_RESOURCE_ATTRIBUTES overrides the defaults above. An
		// operator running several Piris on one host sets service.instance.id
		// to a name of their choosing instead of the DID.
		resource.WithFromEnv(),
	)
	if err != nil {
		return nil, err
	}
	if err := startRuntimeMetrics(t.Metrics); err != nil {
		return nil, err
	}
	return t, nil
}

var HTTPServerDurationBounds = []float64{
	(5 * time.Millisecond).Seconds(),
	(10 * time.Millisecond).Seconds(),
	(100 * time.Millisecond).Seconds(),
	(time.Second).Seconds(),
	(3 * time.Second).Seconds(),
	(5 * time.Second).Seconds(),
	(10 * time.Second).Seconds(),
	(30 * time.Second).Seconds(),
	(time.Minute).Seconds(),
	(2 * time.Minute).Seconds(),
	(3 * time.Minute).Seconds(),
	(5 * time.Minute).Seconds(),
	(6 * time.Minute).Seconds(),
	(7 * time.Minute).Seconds(),
	(8 * time.Minute).Seconds(),
	(9 * time.Minute).Seconds(),
	(10 * time.Minute).Seconds(),
}

const (
	KiB float64 = 1024
	MiB         = KiB * 1024
	GiB         = MiB * 1024
)

var SizeBoundaries = []float64{
	// Explicit histogram buckets for request/response body sizes (bytes), up to 1 GiB.
	KiB,
	2 * KiB,
	4 * KiB,
	8 * KiB,
	16 * KiB,
	32 * KiB,
	64 * KiB,
	128 * KiB,
	256 * KiB,
	512 * KiB,
	MiB,
	2 * MiB,
	4 * MiB,
	8 * MiB,
	16 * MiB,
	32 * MiB,
	64 * MiB,
	128 * MiB,
	256 * MiB,
	512 * MiB,
	GiB,
}

var (
	DefaultHTTPServicerRequestDurationView = sdkmetric.NewView(
		sdkmetric.Instrument{
			Name:        semconvhttp.ServerRequestDuration{}.Name(),
			Description: semconvhttp.ServerRequestDuration{}.Description(),
			Kind:        sdkmetric.InstrumentKindHistogram,
			Unit:        semconvhttp.ServerRequestDuration{}.Unit(),
		},
		sdkmetric.Stream{
			Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: HTTPServerDurationBounds,
			},
		},
	)
	DefaultHTTPServerRequestBodySizeView = sdkmetric.NewView(
		sdkmetric.Instrument{
			Name:        semconvhttp.ServerRequestBodySize{}.Name(),
			Description: semconvhttp.ServerRequestBodySize{}.Description(),
			Kind:        sdkmetric.InstrumentKindHistogram,
			Unit:        semconvhttp.ServerRequestBodySize{}.Unit(),
		},
		sdkmetric.Stream{
			Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: SizeBoundaries,
			},
		},
	)
	DefaultHTTPServerResponseBodySizeView = sdkmetric.NewView(
		sdkmetric.Instrument{
			Name:        semconvhttp.ServerResponseBodySize{}.Name(),
			Description: semconvhttp.ServerResponseBodySize{}.Description(),
			Kind:        sdkmetric.InstrumentKindHistogram,
			Unit:        semconvhttp.ServerResponseBodySize{}.Unit(),
		},
		sdkmetric.Stream{
			Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: SizeBoundaries,
			},
		},
	)
)
