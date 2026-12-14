package pool

// bucket is the retry budget of one store in one direction, in tenths of a
// token so a long run of refunds stays exact (RFC 3 §2.4). It starts full,
// and is guarded by the half's lock. Only an error retry calls take: a
// throttled retry takes no token either, since throttling is backpressure and
// not failure, and is bounded apart by maxThrottledAttempts, under the store's
// lowered throttle limit (RFC 3 §2.4).
//
// decision: slow-tail retries and verification re-gets are outside the retry
// budget. The budget exists to stop retries piling onto a failing store;
// neither kind is a response to failure, and charging them drains a healthy
// store's budget. A re-get is bounded at one per fetch transfer, a slow-tail
// retry at one per transfer and at tail's share of the store's transfers over
// its window (RFC 3 §2.4). Charge them, against a refill sized to the measured
// slow-tail rate, if a store is seen answering slow-tail retries more slowly
// than first attempts even within that share.
type bucket struct{ tenths, capacity int64 }

// newBucket is a full bucket for a half of pool workers.
func newBucket(pool int) bucket {
	c := int64(pool) * tokenTenths
	return bucket{tenths: c, capacity: c}
}

// take spends a token for an error retry and reports whether the retry may
// run. It refuses with less than a whole token left, and refuses a background
// retry while the bucket holds no more than the reserve, a quarter of the
// capacity, which only demand retries spend (RFC 3 §2.4). The reserve is
// checked before the take: a background retry is granted whenever the bucket
// holds more than the reserve and at least one token, and its take may leave
// the bucket below the reserve.
func (b *bucket) take(demand bool) bool {
	// decision: below a pool of 4 workers the reserve rounds to under one
	// token, so such a pool holds no reserve for demand: a failing background
	// transfer can spend the whole bucket, and a demand retry then finds none.
	// It holds because only an explicit setting gets a pool that small, and the
	// RFC's rule keeps a pool of 1 its one background retry. Small pools in real
	// use overturn it: then reserve at least one token for demand when the pool
	// can spare one.
	if b.tenths < tokenTenths || (!demand && b.tenths <= b.capacity/reserveDen) {
		return false
	}
	b.tenths -= tokenTenths
	return true
}

// refund returns a tenth of a token for a transfer that succeeded without an
// error retry, up to the capacity.
func (b *bucket) refund() {
	b.tenths = min(b.tenths+refundTenths, b.capacity)
}
