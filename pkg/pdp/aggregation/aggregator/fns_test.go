package aggregator_test

import (
	"io"
	"math/rand"
	"testing"
	"time"

	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"

	libpiece "github.com/fil-forge/libforge/piece"
	"github.com/fil-forge/piri/pkg/pdp/aggregation/aggregator"
)

// Human-friendly byte sizes
const (
	MB = 1 << 20
)

// randomPiece produces a piri Piece for the given unpadded size by
// hashing random bytes through go-fil-commp-hashhash — the same recipe
// libstoracha's testutil.RandomPiece used.
func randomPiece(t *testing.T, unpaddedSize int64) libpiece.Piece {
	t.Helper()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	dataReader := io.LimitReader(r, unpaddedSize)

	calc := &commp.Calc{}
	n, err := io.Copy(calc, dataReader)
	require.NoError(t, err, "failed copying data into commp.Calc")
	require.Equal(t, unpaddedSize, n)

	commP, _, err := calc.Digest()
	require.NoError(t, err, "failed to compute commP")

	p, err := libpiece.FromCommitmentAndSize(commP, uint64(unpaddedSize))
	require.NoError(t, err, "failed building piece from commP")
	return p
}

func TestAppend(t *testing.T) {
	tests := []struct {
		name string
		// unpadded sizes
		pieceSizes []int64
		// total padded size of pieces left in no aggregate (still buffered)
		expectedLeftoverSize uint64
		expectedAggCount     int
		// minAggregate is the fold threshold; zero means 128 MiB, which
		// every case above the "configurable threshold" group relies on.
		minAggregate uint64
		// shippedDefault folds with the zero Policy, which reads
		// DefaultMinAggregateSize, instead of minAggregate.
		shippedDefault bool
	}{
		//
		// generally happy path
		//
		{
			name:                 "Single piece <128MB remains buffered (no aggregate)",
			pieceSizes:           []int64{32 * MB},
			expectedLeftoverSize: 64 * MB, // after rounding
			expectedAggCount:     0,
		},
		{
			name: "Two pieces together exceed 128MB => 1 aggregate, buffer cleared",
			pieceSizes: []int64{
				32 * MB, // ~64MB padded
				32 * MB, // ~64MB padded => total ~128MB => triggers an aggregate
			},
			expectedLeftoverSize: 0,
			expectedAggCount:     1,
		},
		{
			name: "Three pieces => first two trigger an aggregate, third remains in buffer",
			pieceSizes: []int64{
				32 * MB, // ~64MB padded
				32 * MB, // ~64MB padded => crossing 128MB threshold
				32 * MB, // this stays in the buffer after the first aggregate is formed
			},
			// By the time the 2nd piece is processed, we cross 128MB => an aggregate is created.
			// The 3rd piece goes into a new empty buffer => 64MB remains there.
			expectedLeftoverSize: 64 * MB,
			expectedAggCount:     1,
		},
		{
			name: "Four pieces => triggers two aggregates, ending with empty buffer",
			pieceSizes: []int64{
				32 * MB, // ~64MB padded
				32 * MB, // ~64MB padded => triggers first aggregate
				32 * MB, // ~64MB padded
				32 * MB, // ~64MB padded => triggers second aggregate
			},
			expectedLeftoverSize: 0,
			expectedAggCount:     2,
		},
		{
			name: "Two large pieces >128MB each => immediate aggregate per piece",
			pieceSizes: []int64{
				130 * MB, // > 128MB => triggers immediate
				200 * MB, // also > 128MB => triggers immediate
			},
			expectedLeftoverSize: 0,
			expectedAggCount:     2,
		},
		//
		// edge cases.
		//
		{
			name:                 "No pieces => no leftovers, no aggregates",
			pieceSizes:           []int64{},
			expectedLeftoverSize: 0,
			expectedAggCount:     0,
		},
		{
			name: "Single piece ==64MB => triggers immediate aggregate (exact threshold)",
			// Exactly 64MB unpadded is already a power of two, so its padded size
			// is 128MB. That hits the total >= 128MB path inside Append.
			pieceSizes:           []int64{64 * MB},
			expectedLeftoverSize: 0,
			expectedAggCount:     1,
		},
		{
			name: "Single piece just under 128MB => remains in buffer, no aggregates",
			// 63MB unpadded rounds up to 64MB padded, but it's still a single piece.
			pieceSizes:           []int64{63 * MB},
			expectedLeftoverSize: 64 * MB, // after rounding
			expectedAggCount:     0,
		},
		{
			name: "Single piece exactly 128MB => triggers immediate aggregate",
			// A piece right at the threshold gets flushed immediately.
			pieceSizes:           []int64{128 * MB},
			expectedLeftoverSize: 0,
			expectedAggCount:     1,
		},
		{
			name: "Single piece >128MB but <256MB => triggers immediate aggregate",
			// Because the piece's padded size > 128MB => aggregator flushes right away.
			pieceSizes:           []int64{200 * MB},
			expectedLeftoverSize: 0,
			expectedAggCount:     1,
		},
		{
			name: "Single piece 192MB => triggers immediate aggregate",
			// By definition, a piece this large is also flushed right away as it pads to 256MB.
			pieceSizes:           []int64{192 * MB},
			expectedLeftoverSize: 0,
			expectedAggCount:     1,
		},
		{
			name: "Two small pieces that sum exactly 128MB => one aggregate, empty buffer",
			pieceSizes: []int64{
				63 * MB, // each might become ~64MB padded
				63 * MB, // combined crosses threshold
			},
			// The aggregator hits >=128MB on the second piece => flushes => buffer resets.
			expectedLeftoverSize: 0,
			expectedAggCount:     1,
		},
		{
			name: "Two small pieces slightly over 128MB => flush once, leftover in new buffer",
			pieceSizes: []int64{
				70 * MB, // each might become ~128MB padded
				70 * MB, // second piece triggers flush, but check leftover logic
			},
			// Because the first piece alone is >128MB padded, it flushes immediately,
			// leaving a fresh buffer that gets the second piece => second piece also
			// flushes. The net effect is typically two immediate aggregates if 70MB
			// rounds to 128MB. If you want them combined, pick sizes that together
			// cross 128 but not individually.
			expectedLeftoverSize: 0,
			expectedAggCount:     2,
		},
		{
			name: "Multiple pieces cause multiple flushes",
			pieceSizes: []int64{
				32 * MB, // ~64MB padded
				32 * MB, // crosses 128 => flush #1
				40 * MB, // alone remains in buffer since <128MB padded
				90 * MB, // once buffer + 90 crosses threshold => flush #2
				70 * MB, // new buffer, triggers flush #3
			},
			expectedLeftoverSize: 0,
			expectedAggCount:     3,
		},
		{
			name: "Single piece over the threshold flushes immediately",
			// Not an error. Append deliberately does not re-check piece
			// sizes: that is enforced at ingest by blob/allocate and
			// AllocatePiece, so a piece this large cannot reach the fold in
			// production. Here it simply exceeds the threshold and becomes
			// its own single-piece aggregate.
			pieceSizes:           []int64{300 * MB},
			expectedLeftoverSize: 0,
			expectedAggCount:     1,
		},
		//
		// configurable threshold
		//
		{
			name: "Lowered threshold splits what the default would buffer",
			// Two 32 MB pieces pad to 64 MB each. At 128 MiB this is exactly
			// one aggregate; at 64 MiB each piece crosses the threshold on
			// its own.
			pieceSizes:           []int64{32 * MB, 32 * MB},
			minAggregate:         64 * MB,
			expectedLeftoverSize: 0,
			expectedAggCount:     2,
		},
		{
			name: "Raised threshold keeps buffering what 128 MiB would flush",
			// Same input as the 128 MiB case that yields one aggregate; at
			// 512 MiB the 128 MB of padded data stays buffered.
			pieceSizes:           []int64{32 * MB, 32 * MB},
			minAggregate:         512 * MB,
			expectedLeftoverSize: 128 * MB,
			expectedAggCount:     0,
		},
		{
			name: "Raised threshold merges pieces 128 MiB would split",
			// Four 32 MB pieces pad to 256 MB total: two aggregates at
			// 128 MiB, one at 256 MiB.
			pieceSizes:           []int64{32 * MB, 32 * MB, 32 * MB, 32 * MB},
			minAggregate:         256 * MB,
			expectedLeftoverSize: 0,
			expectedAggCount:     1,
		},
		//
		// shipped default (8 MiB)
		//
		{
			name: "Default: an 8 MB blob is a piece of its own",
			// 8 MB unpadded pads to 16 MB, which is over the threshold.
			pieceSizes:           []int64{8 * MB, 8 * MB},
			shippedDefault:       true,
			expectedLeftoverSize: 0,
			expectedAggCount:     2,
		},
		{
			name: "Default: small blobs pool until they reach 8 MB",
			// Each 1 MB blob pads to 2 MB: four make one aggregate and the
			// fifth waits for more.
			pieceSizes:           []int64{1 * MB, 1 * MB, 1 * MB, 1 * MB, 1 * MB},
			shippedDefault:       true,
			expectedLeftoverSize: 2 * MB,
			expectedAggCount:     1,
		},
		{
			name: "Default: a blob that pads to exactly 8 MB flushes with the buffer",
			// 5 MB pads to 8 MB, which is not over the threshold, so it joins
			// the buffered 1 MB blob and the two leave as one aggregate.
			pieceSizes:           []int64{1 * MB, 5 * MB},
			shippedDefault:       true,
			expectedLeftoverSize: 0,
			expectedAggCount:     1,
		},
	}

	for _, tc := range tests {
		tc := tc // capture tc
		t.Run(tc.name, func(t *testing.T) {
			// NB(forrest): run these in parallel since creating MBs of data isn't exactly "fast".
			t.Parallel()

			// Build the input pieces
			var pieces []libpiece.Piece
			for _, size := range tc.pieceSizes {
				pieces = append(pieces, randomPiece(t, size))
			}

			// Call the function under test
			threshold := tc.minAggregate
			if threshold == 0 {
				threshold = 128 * MB
			}
			policy := aggregator.NewPolicy(func() uint64 { return threshold })
			if tc.shippedDefault {
				policy = aggregator.Policy{}
			}

			aggregates, err := aggregator.Append(pieces, policy)
			require.NoError(t, err, "Append returned an unexpected error")

			// Check how many aggregates were formed
			if tc.expectedAggCount == 0 {
				require.Empty(t, aggregates,
					"expected no aggregates but got some")
			} else {
				require.Len(t, aggregates, tc.expectedAggCount,
					"number of aggregates does not match expectation")
			}

			// Pieces absent from every aggregate are still buffered; check
			// their total padded size after all pieces are processed.
			aggregated := make(map[cid.Cid]struct{})
			for _, a := range aggregates {
				for _, p := range a.Pieces {
					aggregated[p.Link] = struct{}{}
				}
			}
			var leftover uint64
			for _, p := range pieces {
				if _, ok := aggregated[p.CID()]; !ok {
					leftover += p.PaddedSize()
				}
			}
			require.EqualValues(t, tc.expectedLeftoverSize, leftover,
				"leftover (buffered) size did not match expectation")
		})
	}
}
