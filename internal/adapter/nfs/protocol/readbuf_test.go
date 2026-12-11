package protocol

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// Lend of more bytes than the buffer Read was handed panics and releases the
// buffer, rather than cutting it into capacity Read never wrote, which on a
// buffer from the pool holds an earlier READ's bytes. Catches the guard
// dropped, which lends the stale bytes with no panic, and the release
// dropped, which leaves the buffer reserved for good.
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
			t.Errorf("after Lend the read pool holds %d bytes, want 0: the buffer was not released", n)
		}
	}()
	Lend(buf, read+1)
}
