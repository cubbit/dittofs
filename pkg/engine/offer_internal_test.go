package engine

import (
	"math"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// before is the version just below its argument: the counter down by one,
// or, at a zero counter, the epoch below's last; the zero version has none
// below and answers itself, which no write holds.
func TestBeforeIsTheVersionJustBelow(t *testing.T) {
	for _, c := range []struct{ v, want journal.Version }{
		{journal.Version{}, journal.Version{}},
		{journal.Version{Counter: 1}, journal.Version{}},
		{journal.Version{Counter: 9}, journal.Version{Counter: 8}},
		{journal.Version{Epoch: 2, Counter: 5}, journal.Version{Epoch: 2, Counter: 4}},
		{journal.Version{Epoch: 2}, journal.Version{Epoch: 1, Counter: math.MaxUint64}},
	} {
		if got := before(c.v); got != c.want {
			t.Errorf("before(%v) = %v, want %v", c.v, got, c.want)
		}
	}
}
