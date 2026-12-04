package core

import (
	"math"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// largestReply answers the most bytes one reply's charge fits under the
// pool's ceiling, so the next byte's charge is past it; 0 where no reply's
// charge fits; and, with a ceiling as large as an int64 holds, a size the
// search reached without its end wrapping negative.
func TestLargestReplyIsTheMostACeilingAdmits(t *testing.T) {
	const ceiling = 1 << 20 // a reply pool of 1 MiB
	pool := resources.NewBufPool(resources.NewWaitBudget("reply", ceiling))
	n := largestReply(pool)
	if n <= 0 || pool.Charge(n) > ceiling || pool.Charge(n+1) <= ceiling {
		t.Errorf("largestReply of a %d-byte ceiling = %d (charge %d, next %d), want the last size whose charge fits", ceiling, n, pool.Charge(n), pool.Charge(n+1))
	}
	if n := largestReply(resources.NewBufPool(resources.NewWaitBudget("reply", 1))); n != 0 {
		t.Errorf("largestReply of a 1-byte ceiling = %d, want 0: no reply's charge fits", n)
	}
	if n := largestReply(resources.NewBufPool(resources.NewWaitBudget("reply", math.MaxInt64))); n <= 0 {
		t.Errorf("largestReply of a math.MaxInt64 ceiling = %d, want a positive size", n)
	}
}
