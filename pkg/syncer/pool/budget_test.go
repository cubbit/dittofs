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
		{"pool 2", 2, 1, 1},
		{"pool 1", 1, 0, 1},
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

// Refunds that lift the bucket to just under a token above the reserve leave
// background refused; the next refund lets one background take through.
func TestBucketBackgroundJustAboveTheReserve(t *testing.T) {
	const pool = 128
	b := newBucket(pool)
	drain(&b, false, 2*pool)
	reserve := b.capacity / reserveDen
	if b.tenths != reserve {
		t.Fatalf("tenths after background drained = %d, want the reserve %d", b.tenths, reserve)
	}
	for range tokenTenths - 1 {
		b.refund()
	}
	if b.take(false) {
		t.Fatalf("background take at %d tenths, the reserve %d plus nine, = true, want false", b.tenths, reserve)
	}
	b.refund()
	if !b.take(false) {
		t.Fatalf("background take at %d tenths, a token above the reserve, = false, want true", b.tenths)
	}
	if b.tenths != reserve {
		t.Fatalf("tenths after that take = %d, want the reserve %d", b.tenths, reserve)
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
