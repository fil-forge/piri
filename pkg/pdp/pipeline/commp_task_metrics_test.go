package pipeline

import (
	"context"
	"errors"
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/fil-forge/piri/pkg/pdp/aggregation/aggregator"
	"github.com/fil-forge/piri/pkg/pdp/types"
)

// newRecordedCommPTaskMetrics builds commP task metrics on a reader the test
// collects from.
func newRecordedCommPTaskMetrics(t *testing.T) (*commpTaskMetrics, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	m, err := newCommPTaskMetrics(provider.Meter("test"))
	require.NoError(t, err)
	return m, reader
}

// collectRunningTasks reads piri_pdp_commp_running_tasks.
func collectRunningTasks(t *testing.T, reader *sdkmetric.ManualReader) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "piri_pdp_commp_running_tasks" {
				return m.Data.(metricdata.Gauge[int64]).DataPoints[0].Value
			}
		}
	}
	t.Fatal("piri_pdp_commp_running_tasks not exported")
	return 0
}

// collectRunsByOutcome reads the run count of each outcome from
// piri_pdp_commp_task_duration_seconds.
func collectRunsByOutcome(t *testing.T, reader *sdkmetric.ManualReader) map[string]uint64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	runs := map[string]uint64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "piri_pdp_commp_task_duration_seconds" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Histogram[float64]).DataPoints {
				outcome, _ := dp.Attributes.Value(attribute.Key("outcome"))
				runs[outcome.AsString()] = dp.Count
			}
		}
	}
	return runs
}

func TestCommPTaskMetrics_CountsTheRunsInProgress(t *testing.T) {
	m, reader := newRecordedCommPTaskMetrics(t)
	finishFirst := m.start(t.Context())
	m.start(t.Context())
	m.start(t.Context())
	finishFirst(commpOutcomeOK)

	require.EqualValues(t, 2, collectRunningTasks(t, reader))
}

func TestCommPTaskMetrics_RecordsEachFinishedRunByOutcome(t *testing.T) {
	m, reader := newRecordedCommPTaskMetrics(t)
	m.start(t.Context())(commpOutcomeOK)
	m.start(t.Context())(commpOutcomeOK)
	m.start(t.Context())(commpOutcomeError)

	require.Equal(t, map[string]uint64{commpOutcomeOK: 2, commpOutcomeError: 1}, collectRunsByOutcome(t, reader))
}

func TestCommPTaskMetrics_NilRecordsNothing(t *testing.T) {
	var m *commpTaskMetrics

	require.NotPanics(t, func() { m.start(t.Context())(commpOutcomeOK) })
}

func TestCommPTaskDo_RecordsACancelledRowAsSkipped(t *testing.T) {
	p := newTestPipeline(t)
	m, reader := newRecordedCommPTaskMetrics(t)
	p.commp.metrics = m

	_, err := p.commp.Do(t.Context(), 999, func() bool { return true })
	require.NoError(t, err)

	require.Equal(t, map[string]uint64{commpOutcomeSkipped: 1}, collectRunsByOutcome(t, reader))
}

func TestCommPTaskDo_RecordsAFailedCalculationAsAnError(t *testing.T) {
	p := newTestPipeline(t)
	m, reader := newRecordedCommPTaskMetrics(t)
	p.commp.metrics = m
	p.commp.api = failingCommP{err: errors.New("any hashing failure")}
	blob, err := multihash.Sum([]byte("any-blob"), multihash.SHA2_256, -1)
	require.NoError(t, err)
	_, err = p.db.Exec(t.Context(), `
		INSERT INTO pdp_blob_pipeline (digest, commp_task_id) VALUES ($1, 7)
	`, []byte(blob))
	require.NoError(t, err)

	_, err = p.commp.Do(t.Context(), 7, func() bool { return true })
	require.Error(t, err)

	require.Equal(t, map[string]uint64{commpOutcomeError: 1}, collectRunsByOutcome(t, reader))
}

// failingCommP is a piece API whose commP calculation fails. Calling any
// other method panics.
type failingCommP struct {
	types.PieceAPI
	err error
}

func (f failingCommP) CalculateCommP(context.Context, multihash.Multihash) (types.CalculateCommPResponse, error) {
	return types.CalculateCommPResponse{}, f.err
}

// knownCommP is a piece API that answers every blob with res, and parks
// nothing.
type knownCommP struct {
	types.PieceAPI
	res types.CalculateCommPResponse
}

func (k knownCommP) CalculateCommP(context.Context, multihash.Multihash) (types.CalculateCommPResponse, error) {
	return k.res, nil
}

func (knownCommP) ParkPiece(context.Context, types.ParkPieceRequest) error { return nil }

func TestCommPTaskDo_TellsRunsThatHashedFromThoseThatReusedACommP(t *testing.T) {
	for want, hashed := range map[string]bool{commpOutcomeOK: true, commpOutcomeReused: false} {
		t.Run(want, func(t *testing.T) {
			p := newTestPipeline(t)
			m, reader := newRecordedCommPTaskMetrics(t)
			p.commp.metrics = m
			p.commp.agg = NewAggregateTask(p.db, nil, aggregator.Policy{})
			p.commp.agg.Adder(fakeAdder(t, p.db))
			blob, v2, _ := testBlobAndPiece(t, "any-blob")
			p.commp.api = knownCommP{res: types.CalculateCommPResponse{PieceCID: cid.MustParse(v2), Hashed: hashed}}
			_, err := p.db.Exec(t.Context(), `
				INSERT INTO pdp_blob_pipeline (digest, commp_task_id) VALUES ($1, 7)
			`, []byte(blob))
			require.NoError(t, err)

			_, err = p.commp.Do(t.Context(), 7, func() bool { return true })
			require.NoError(t, err)

			require.Equal(t, map[string]uint64{want: 1}, collectRunsByOutcome(t, reader))
		})
	}
}
