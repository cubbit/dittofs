package pool

import "testing"

func TestBucketHoldsTheReserveForDemand(t *testing.T) {
	const pool, reserve = 128, 32 // a quarter of 128 tokens
	for _, c := range []struct {
		name           string
		demand         bool
		want, wantRest int // takes granted from full, then to demand after them
	}{
		{"background then demand", false, pool - reserve, reserve},
		{"demand only", true, pool, 0},
	} {
		b := newBucket(pool)
		got := 0
		for b.take(c.demand) {
			got++
		}
		if got != c.want {
			t.Errorf("%s: takes from full = %d, want %d", c.name, got, c.want)
		}
		rest := 0
		for b.take(true) {
			rest++
		}
		if rest != c.wantRest {
			t.Errorf("%s: demand takes after the first run = %d, want %d", c.name, rest, c.wantRest)
		}
		if b.take(false) || b.take(true) {
			t.Errorf("%s: take on an empty bucket = true, want false", c.name)
		}
	}
}

func TestBucketRefundsATenthUpToCapacity(t *testing.T) {
	const pool = 128
	b := newBucket(pool)
	for b.take(true) {
	}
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
	got := 0
	for b.take(true) {
		got++
	}
	if got != pool {
		t.Fatalf("takes after refilling from empty = %d, want %d", got, pool)
	}
}

func TestBucketOfASmallPoolStillRetriesBackground(t *testing.T) {
	b := newBucket(1)
	if !b.take(false) {
		t.Fatalf("background take on a full bucket of one token = false, want true")
	}
	if b.take(true) {
		t.Fatalf("take after the one token = true, want false")
	}
}

// One store's bucket in each half: draining the put direction's leaves the
// get direction's full.
func TestBucketPerDirectionIsApart(t *testing.T) {
	const pool = 8
	put, get := newBucket(pool), newBucket(pool)
	for put.take(true) {
	}
	if get.tenths != get.capacity {
		t.Fatalf("get bucket after draining the put bucket = %d tenths, want full %d", get.tenths, get.capacity)
	}
	got := 0
	for get.take(true) {
		got++
	}
	if got != pool {
		t.Fatalf("get takes after draining the put bucket = %d, want %d", got, pool)
	}
}
