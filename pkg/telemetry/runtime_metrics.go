package telemetry

import (
	"fmt"
	"os"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/semconv/v1.45.0/goconv"
)

// runtimeMetricsOptInEnv is the variable OpenTelemetry's Go runtime
// instrumentation reads its opt-in metrics from. It is experimental: a
// release of the instrumentation may rename it or the metrics it lists.
const runtimeMetricsOptInEnv = "OTEL_GO_X_RUNTIME_METRICS_OPTIN"

// runtimeMetricsOptIn are the runtime metrics that explain where the
// process's CPU goes and are off by default: CPU time by state, which gives
// the share garbage collection takes and the time it stops the process, and
// the count of GC cycles. The distribution of individual GC pauses,
// go.memory.gc.pause.duration, is left off: it costs about 160 series per
// node for a question these two already answer, whether pauses grow.
var runtimeMetricsOptIn = []string{
	goconv.CPUTimeObservable{}.Name(),
	goconv.MemoryGCCyclesObservable{}.Name(),
}

// optInRuntimeMetrics adds runtimeMetricsOptIn to the opt-in variable,
// keeping any the operator listed. It must run before the runtime
// instrumentation starts and before its producer is created: both read the
// variable once.
func optInRuntimeMetrics() error {
	listed := strings.Split(os.Getenv(runtimeMetricsOptInEnv), ",")
	for _, name := range runtimeMetricsOptIn {
		if !containsTrimmed(listed, name) {
			listed = append(listed, name)
		}
	}
	value := strings.Trim(strings.Join(listed, ","), ",")
	if err := os.Setenv(runtimeMetricsOptInEnv, value); err != nil {
		return fmt.Errorf("opting in to go runtime metrics: %w", err)
	}
	return nil
}

// startRuntimeMetrics exports the Go runtime's memory, goroutine, GC and CPU
// metrics through provider. The runtime's scheduling latency histogram comes
// from runtime.NewProducer, which the metric readers take.
func startRuntimeMetrics(provider metric.MeterProvider) error {
	if err := runtime.Start(runtime.WithMeterProvider(provider)); err != nil {
		return fmt.Errorf("starting go runtime metrics: %w", err)
	}
	return nil
}

// runtimeMetricViews keep the detailed class of the runtime's memory and CPU
// time, which the instrumentation drops by default. Without it the heap is
// summed into one "other" series with the runtime's metadata, and the GC's
// CPU time is one series that does not show how much of it the goroutines
// handling requests paid as mark assists. The memory view adds 12 series and
// the CPU view 8.
func runtimeMetricViews() []sdkmetric.View {
	scope := runtime.ScopeName
	memoryUsed := goconv.MemoryUsed{}
	cpuTime := goconv.CPUTimeObservable{}
	return []sdkmetric.View{
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: memoryUsed.Name(), Scope: instrumentation.Scope{Name: scope}},
			sdkmetric.Stream{AttributeFilter: attribute.NewAllowKeysFilter(
				memoryUsed.AttrMemoryType("").Key,
				memoryUsed.AttrMemoryDetailedType("").Key,
			)},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: cpuTime.Name(), Scope: instrumentation.Scope{Name: scope}},
			sdkmetric.Stream{AttributeFilter: attribute.NewAllowKeysFilter(
				cpuTime.AttrCPUState("").Key,
				cpuTime.AttrCPUDetailedState("").Key,
			)},
		),
	}
}

func containsTrimmed(values []string, want string) bool {
	for _, v := range values {
		if strings.TrimSpace(v) == want {
			return true
		}
	}
	return false
}
