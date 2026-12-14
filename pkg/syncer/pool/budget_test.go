package pool

import "testing"

// drain takes from b until it refuses, at most limit times, and returns the
// takes granted, so a bucket that never refuses fails its row instead of
// hanging.
func drain(b *bucket, demand bool, limit int) int {
	n := 0
	for n < limit && b.take(demand) {
		n++
	}
	return n
}

func TestBucketHoldsTheReserveForDemand(t *testing.T) {
	for _, c := range []struct {
		name               string
		pool               int
		background, demand int // takes granted from full to background, then to demand
	}{
		{"pool 128", 128, 96, 32},
		{"pool 4", 4, 3, 1},
		{"pool 2: no reserve below four workers", 2, 2, 0},
		// A pool of one still retries background once: the reserve is checked before the take.
		{"pool 1", 1, 1, 0},
	} {
		b := newBucket(c.pool)
		if got := drain(&b, false, 2*c.pool); got != c.background {
			t.Errorf("%s: background takes from full = %d, want %d", c.name, got, c.background)
		}
		if got := drain(&b, true, 2*c.pool); got != c.demand {
			t.Errorf("%s: demand takes after them = %d, want %d", c.name, got, c.demand)
		}
		if b.take(false) || b.take(true) {
			t.Errorf("%s: take on an empty bucket = true, want false", c.name)
		}

		d := newBucket(c.pool)
		if got := drain(&d, true, 2*c.pool); got != c.pool {
			t.Errorf("%s: demand takes from full = %d, want the pool, %d", c.name, got, c.pool)
		}
	}
}

// At the reserve's edge: background is refused while the bucket holds no
// more than the reserve, and granted one tenth above it; demand is granted
// one tenth below it.
func TestBucketReserveEdge(t *testing.T) {
	const pool = 128
	capacity := int64(pool) * tokenTenths
	reserve := capacity / reserveDen
	for _, c := range []struct {
		name   string
		tenths int64
		demand bool
		want   bool
	}{
		{"background a tenth below the reserve", reserve - 1, false, false},
		{"background at the reserve", reserve, false, false},
		{"background a tenth above the reserve", reserve + 1, false, true},
		{"demand a tenth below the reserve", reserve - 1, true, true},
	} {
		b := bucket{tenths: c.tenths, capacity: capacity}
		if got := b.take(c.demand); got != c.want {
			t.Errorf("%s: take at %d tenths = %v, want %v", c.name, c.tenths, got, c.want)
		}
	}
}

func TestBucketRefundsATenthUpToCapacity(t *testing.T) {
	const pool = 128
	b := newBucket(pool)
	drain(&b, true, 2*pool)
	for i := range pool * tokenTenths {
		b.refund()
		if i == tokenTenths-2 && b.take(true) {
			t.Fatalf("take after %d refunds = true, want false: ten refunds make a token", i+1)
		}
	}
	if b.tenths != b.capacity {
		t.Fatalf("tenths after %d refunds from empty = %d, want the capacity %d", pool*tokenTenths, b.tenths, b.capacity)
	}
	b.refund()
	if b.tenths != b.capacity {
		t.Fatalf("tenths after a refund at capacity = %d, want %d", b.tenths, b.capacity)
	}
	if got := drain(&b, true, 2*pool); got != pool {
		t.Fatalf("takes after refilling from empty = %d, want %d", got, pool)
	}
}
