package aggregator

// DefaultMinAggregateSize is 8 MiB.
//
// A blob whose padded size is above it is added on-chain as a piece of its
// own, so its removal retires that piece and waits on no other blob. A
// smaller blob shares an aggregate, which is retired only once every blob in
// it has been removed. A lower threshold gives more blobs a piece of their
// own, at the cost of more pieces on-chain and more addRoots transactions for
// the same bytes; it also shortens the wait before a small blob is provable.
const DefaultMinAggregateSize uint64 = 8 << 20

// MinAllowedAggregateSize is the floor for the configured threshold. Below
// this the on-chain cost per byte stops being amortized in any meaningful
// way.
const MinAllowedAggregateSize uint64 = 1 << 20

// MaxAllowedAggregateSize is the structural ceiling on the threshold.
//
// Append flushes once buffered pieces reach the threshold, and the piece that
// crosses it is itself at most one threshold in size (anything larger becomes
// its own aggregate immediately). So the worst-case aggregate is twice the
// threshold. NewAggregate zero-pads through
// zerocomm.PieceComms[TrailingZeros64(size)-7], a 35-entry table, which tops
// out at 2^41 — so a threshold of 2^40 puts the worst case exactly at that
// bound and anything larger could not be padded.
//
// This is far above any useful setting; the practical ceiling is how long an
// operator is willing to make a blob wait before it becomes provable.
const MaxAllowedAggregateSize uint64 = 1 << 40

// Policy is a read-through handle on the aggregation threshold, which an
// operator may retune at runtime. The zero Policy reports the default, so it
// is usable unset.
type Policy struct {
	read func() uint64
}

// NewPolicy builds a Policy from a function returning the current threshold.
// The function is called on every fold, not snapshotted.
func NewPolicy(read func() uint64) Policy {
	return Policy{read: read}
}

// MinAggregateSize is the padded size at which buffered pieces are folded
// into an aggregate.
func (p Policy) MinAggregateSize() uint64 {
	if p.read == nil {
		return DefaultMinAggregateSize
	}
	if v := p.read(); v > 0 {
		return v
	}
	return DefaultMinAggregateSize
}
