package service

import (
	"bytes"
	"context"
	"testing"

	"github.com/fil-forge/libforge/testutil"
	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/multiformats/go-multicodec"
	mh "github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestCountingReader_CountsEveryByteOfABlobWhoseCommPIsComputed(t *testing.T) {
	data := testutil.RandomBytes(t, 64<<10)
	reader := &countingReader{r: bytes.NewReader(data)}

	_, _, err := doCommp(randomMultihash(t, data), reader, uint64(len(data)))
	require.NoError(t, err)

	require.EqualValues(t, len(data), reader.n)
}

func TestCountingReader_CountsNothingForAPieceCIDBlob(t *testing.T) {
	data := testutil.RandomBytes(t, 64<<10)
	calc := &commp.Calc{}
	_, err := calc.Write(data)
	require.NoError(t, err)
	digest, _, err := calc.Digest()
	require.NoError(t, err)
	pieceMh, err := mh.Encode(digest, uint64(multicodec.Fr32Sha256Trunc254Padbintree))
	require.NoError(t, err)
	reader := &countingReader{r: bytes.NewReader(data)}

	_, _, err = doCommp(pieceMh, reader, uint64(len(data)))
	require.NoError(t, err)

	require.Zero(t, reader.n)
}

func TestCommPHashMetrics_ExportsTheHashedBytesUnderTheDocumentedName(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	m, err := newCommPHashMetrics(provider.Meter("test"))
	require.NoError(t, err)

	m.record(t.Context(), 3)
	m.record(t.Context(), 5)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, metric := range sm.Metrics {
			if sum, ok := metric.Data.(metricdata.Sum[int64]); ok {
				got[metric.Name] = sum.DataPoints[0].Value
			}
		}
	}
	require.Equal(t, map[string]int64{"piri_pdp_commp_hashed_bytes": 8}, got)
}
