package telemetry

import (
	"context"
	"os"
	goruntime "runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/runtime"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestOptInRuntimeMetrics_ListsTheCPUAndGCMetrics(t *testing.T) {
	t.Setenv(runtimeMetricsOptInEnv, "")

	require.NoError(t, optInRuntimeMetrics())

	require.Equal(t, "go.cpu.time,go.memory.gc.cycles,go.memory.gc.pause.duration", os.Getenv(runtimeMetricsOptInEnv))
}

func TestOptInRuntimeMetrics_KeepsWhatTheOperatorListed(t *testing.T) {
	t.Setenv(runtimeMetricsOptInEnv, "go.any.metric, go.cpu.time")

	require.NoError(t, optInRuntimeMetrics())

	require.Equal(t, "go.any.metric, go.cpu.time,go.memory.gc.cycles,go.memory.gc.pause.duration", os.Getenv(runtimeMetricsOptInEnv))
}

// TestStartRuntimeMetrics_ExportsTheMetricsThatExplainCPUUse guards the
// opt-in: the variable is experimental, and a release of the instrumentation
// that renames it or its metrics would silently drop the GC series.
func TestStartRuntimeMetrics_ExportsTheMetricsThatExplainCPUUse(t *testing.T) {
	t.Setenv(runtimeMetricsOptInEnv, "")
	require.NoError(t, optInRuntimeMetrics())
	reader := sdkmetric.NewManualReader(sdkmetric.WithProducer(runtime.NewProducer()))
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	require.NoError(t, startRuntimeMetrics(provider))
	goruntime.GC()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	var names []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			names = append(names, m.Name)
		}
	}

	require.Subset(t, names, []string{
		"go.cpu.time",
		"go.memory.gc.cycles",
		"go.memory.gc.pause.duration",
		"go.memory.used",
		"go.memory.gc.goal",
		"go.goroutine.count",
		"go.schedule.duration",
	})
}

func TestRuntimeMetricViews_KeepTheHeapApartFromTheOtherMemoryClasses(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithView(runtimeMetricViews()...))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	require.NoError(t, startRuntimeMetrics(provider))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	var detailedTypes []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "go.memory.used" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				v, _ := dp.Attributes.Value("go.memory.detailed_type")
				detailedTypes = append(detailedTypes, v.AsString())
			}
		}
	}

	require.Contains(t, detailedTypes, "heap/objects")
}

func TestRuntimeMetricViews_KeepTheGCMarkAssistApartFromTheOtherGCWork(t *testing.T) {
	t.Setenv(runtimeMetricsOptInEnv, "")
	require.NoError(t, optInRuntimeMetrics())
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithView(runtimeMetricViews()...))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	require.NoError(t, startRuntimeMetrics(provider))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	var detailedStates []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "go.cpu.time" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[float64]).DataPoints {
				v, _ := dp.Attributes.Value("go.cpu.detailed_state")
				detailedStates = append(detailedStates, v.AsString())
			}
		}
	}

	require.Contains(t, detailedStates, "gc/mark/assist")
}
