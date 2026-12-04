package blob

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// A traced step is a child span of its caller's span, and fails with the error
// of the step.
func TestTracedNestsAndRecordsFailure(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prevTP) })

	ctx, parent := otel.Tracer("test").Start(context.Background(), "parent")
	require.NoError(t, traced(ctx, "step.ok", func(context.Context) error { return nil }))
	boom := errors.New("boom")
	require.ErrorIs(t, traced(ctx, "step.failed", func(context.Context) error { return boom }), boom)
	parent.End()

	byName := map[string]sdktrace.ReadOnlySpan{}
	for _, sp := range rec.Ended() {
		byName[sp.Name()] = sp
	}
	for _, name := range []string{"step.ok", "step.failed"} {
		require.Contains(t, byName, name)
		require.Equal(t, parent.SpanContext().SpanID(), byName[name].Parent().SpanID())
	}
	require.NotEqual(t, codes.Error, byName["step.ok"].Status().Code)
	require.Equal(t, codes.Error, byName["step.failed"].Status().Code)
}
