package protocol

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// Lend of more bytes than the buffer Read was handed panics and releases the
// buffer, where a cut alone would lend a pooled one's earlier bytes.
func TestLendPastTheBytesReadPanicsAndReleases(t *testing.T) {
	budget := resources.NewWaitBudget("read", 1<<20)
	const read = 4
	buf := ReadBuffer(resources.NewBufPool(budget), read)
	if cap(buf.B) <= read {
		t.Fatalf("the read buffer has no capacity past its %d bytes, so a cut past them would panic anyway", read)
	}
	defer func() {
		if recover() == nil {
			t.Errorf("Lend of %d bytes into a buffer of %d did not panic", read+1, read)
		}
		if n := budget.Reserved(); n != 0 {
			t.Errorf("after Lend the pool holds %d bytes, want 0: the buffer was not released", n)
		}
	}()
	Lend(buf, read+1)
}

// A READ that read no byte lends nothing and gives its buffer back.
func TestLendOfNoByteReleasesTheBuffer(t *testing.T) {
	budget := resources.NewWaitBudget("read", 1<<20)
	buf := ReadBuffer(resources.NewBufPool(budget), 4)
	if budget.Reserved() == 0 {
		t.Fatal("the read buffer is charged to no pool")
	}
	if lent := Lend(buf, 0); lent != nil || budget.Reserved() != 0 {
		t.Errorf("Lend of no byte = %v, the pool holding %d bytes; want nil and 0", lent, budget.Reserved())
	}
}

// A READ has a buffer of its own where the pool refuses the charge, where there is
// no pool, and where it asks no byte, which would keep one from another READ.
func TestAReadOutsideThePoolHasItsOwnBuffer(t *testing.T) {
	small, large := resources.NewWaitBudget("read", 1), resources.NewWaitBudget("read", 1<<20)
	for _, c := range []struct {
		name string
		pool *resources.BufPool
		n    int
	}{
		{"past the pool", resources.NewBufPool(small), 4096},
		{"with no pool", nil, 4096},
		{"of no byte", resources.NewBufPool(large), 0},
	} {
		buf := ReadBuffer(c.pool, c.n)
		if held := small.Reserved() + large.Reserved(); len(buf.B) != c.n || held != 0 {
			t.Errorf("%s: a buffer of %d bytes, %d charged; want %d and none", c.name, len(buf.B), held, c.n)
		}
		Lend(buf, 0)
	}
}
