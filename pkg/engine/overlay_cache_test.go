package engine

import (
	"reflect"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// The overlay cache is only a cache: after every mutation of the pending
// operations it must answer exactly what replay answers.
func TestOverlayCacheFollowsPendingOps(t *testing.T) {
	at := time.Unix(100, 0)
	check := func(fe *fileEntry, step string) {
		t.Helper()
		got, pending := fe.overlayView()
		want, wantPending := replay(fe.ops)
		if !reflect.DeepEqual(got, want) || pending != wantPending {
			t.Fatalf("%s: overlay = %+v pending %v, want %+v pending %v", step, got, pending, want, wantPending)
		}
	}

	fe := &fileEntry{}
	fe.insert(pendingOp{version: journal.Version{Counter: 1}, kind: opWrite, extent: journal.Extent{Off: 0, Len: 4}, at: at, setsMtime: true})
	check(fe, "one write")

	fe.insert(pendingOp{version: journal.Version{Counter: 2}, kind: opWrite, extent: journal.Extent{Off: 4, Len: 4}, at: at.Add(time.Second)})
	check(fe, "an appended write")

	fe.ops[0].dropped = true
	fe.drops++
	check(fe, "a dropped write")

	// Removing a live op changes the length; the cache must follow even
	// though nothing was dropped.
	live := &fileEntry{}
	live.insert(pendingOp{version: journal.Version{Counter: 1}, kind: opWrite, extent: journal.Extent{Off: 0, Len: 100}, at: at})
	live.insert(pendingOp{version: journal.Version{Counter: 2}, kind: opWrite, extent: journal.Extent{Off: 4, Len: 4}, at: at})
	check(live, "two live writes")
	live.ops = live.ops[1:]
	check(live, "a live first write removed")

	fe.ops = fe.ops[1:]
	check(fe, "a removed write")

	fe.ops[0].claimed = true
	fe.dropWrite(0)
	check(fe, "a write dropped through dropWrite")

	// A second read with no mutation is served from the cache and must agree.
	check(fe, "a cached read")

	// An insert below the newest version after a removal restores the length
	// and the last version; only insert's invalidation catches it.
	mid := &fileEntry{}
	mid.insert(pendingOp{version: journal.Version{Counter: 1}, kind: opWrite, extent: journal.Extent{Off: 0, Len: 4}, at: at})
	mid.insert(pendingOp{version: journal.Version{Counter: 3}, kind: opWrite, extent: journal.Extent{Off: 8, Len: 4}, at: at})
	check(mid, "two writes")
	mid.dropWrite(0)
	mid.insert(pendingOp{version: journal.Version{Counter: 2}, kind: opWrite, extent: journal.Extent{Off: 4, Len: 100}, at: at})
	check(mid, "a write inserted below the newest after a removal")
}

// Pending overwrites below the offset asked cost WrittenPast no allocation,
// so an attribute read of a file under random overwrites does not copy and
// sort every pending run.
func TestWrittenPastMergesNoRunBelowTheOffset(t *testing.T) {
	const runs, size, stride = 1000, 4096, 8192
	var o Overlay
	for i := range int64(runs) {
		o.Write(entity.ExtentOf(i*stride, i*stride+size))
	}
	end := int64(runs) * stride
	if got := testing.AllocsPerRun(10, func() {
		if n := o.WrittenPast(end); n != 0 {
			t.Fatalf("WrittenPast(%d) = %d, want 0: every run ends below it", end, n)
		}
	}); got != 0 {
		t.Errorf("WrittenPast past %d runs allocates %v objects, want 0", runs, got)
	}
	// The last run straddles the offset: only its bytes from there on count.
	if got := o.WrittenPast(end - stride + 1); got != size-1 {
		t.Errorf("WrittenPast one byte into the last run = %d, want %d", got, size-1)
	}
}
