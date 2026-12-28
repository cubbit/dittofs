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

// A pool that refuses the charge leaves a READ a buffer of its own.
func TestAReadPastThePoolHasItsOwnBuffer(t *testing.T) {
	budget := resources.NewWaitBudget("read", 1)
	buf := ReadBuffer(resources.NewBufPool(budget), 4096)
	if len(buf.B) != 4096 || budget.Reserved() != 0 {
		t.Errorf("a buffer of %d bytes, %d charged; want 4096 and none", len(buf.B), budget.Reserved())
	}
	Lend(buf, 0)
}
