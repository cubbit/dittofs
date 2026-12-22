package engine

import (
	"reflect"
	"sync"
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

	// Onto a fresh cache, a write below the newest may not be folded: it
	// would leave its own version as the newest.
	below := &fileEntry{}
	below.insert(pendingOp{version: journal.Version{Counter: 1}, kind: opWrite, extent: journal.Extent{Off: 0, Len: 4}, at: at})
	below.insert(pendingOp{version: journal.Version{Counter: 3}, kind: opWrite, extent: journal.Extent{Off: 8, Len: 4}, at: at})
	check(below, "two writes with a gap in their versions")
	below.insert(pendingOp{version: journal.Version{Counter: 2}, kind: opWrite, extent: journal.Extent{Off: 4, Len: 4}, at: at})
	check(below, "a write inserted below the newest")

	// A write landing last after a change nothing has read since may not be
	// folded onto the cache that change made stale.
	below.dropWrite(0)
	below.insert(pendingOp{version: journal.Version{Counter: 4}, kind: opWrite, extent: journal.Extent{Off: 20, Len: 4}, at: at})
	check(below, "a write inserted last after a removal")
	below.ops[0].claimed = true
	below.dropWrite(0)
	below.insert(pendingOp{version: journal.Version{Counter: 5}, kind: opWrite, extent: journal.Extent{Off: 30, Len: 4}, at: at})
	check(below, "a write inserted last after a drop")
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

// An operation of any kind landing last on a cached overlay is folded into
// it, and leaves what a full replay leaves.
func TestOverlayFoldMatchesReplay(t *testing.T) {
	ext := func(off, n int64) journal.Extent { return journal.Extent{Off: off, Len: n} }
	at := time.Unix(100, 0)
	fe := &fileEntry{}
	fe.insert(pendingOp{version: journal.Version{Counter: 1}, kind: opWrite, extent: ext(0, 100), at: at, dropped: true})
	fe.overlayView()
	for i, tc := range []struct {
		name string
		op   pendingOp
	}{
		{"the first live write", pendingOp{kind: opWrite, extent: ext(0, 100), setsMtime: true}},
		{"a write apart from the last run", pendingOp{kind: opWrite, extent: ext(200, 100)}},
		{"a write joining the last run", pendingOp{kind: opWrite, extent: ext(300, 50)}},
		{"a write below the last run", pendingOp{kind: opWrite, extent: ext(50, 10)}},
		{"a write with a lost run", pendingOp{kind: opWrite, extent: ext(400, 100), lost: []entity.Extent{entity.ExtentOf(420, 440)}}},
		{"a deallocate", pendingOp{kind: opDeallocate, extent: ext(210, 20)}},
		{"a clone", pendingOp{kind: opClone, extent: ext(480, 100)}},
		{"a dropped write", pendingOp{kind: opWrite, extent: ext(900, 100), dropped: true}},
		{"a truncate", pendingOp{kind: opTruncate, extent: ext(250, 0), setsMtime: true}},
		{"a write past the truncate", pendingOp{kind: opWrite, extent: ext(600, 10)}},
	} {
		tc.op.version = journal.Version{Counter: uint64(i + 2)}
		tc.op.at = at.Add(time.Duration(i+1) * time.Second)
		fe.insert(tc.op)
		if !fe.overlayFresh() {
			t.Errorf("%s: the cached overlay is stale after an insert in version order, want it folded", tc.name)
		}
		got, pending := fe.overlayView()
		want, wantPending := replay(fe.ops)
		if !reflect.DeepEqual(got, want) || pending != wantPending {
			t.Fatalf("%s: overlay = %+v pending %v, want %+v pending %v", tc.name, got, pending, want, wantPending)
		}
	}
}

// An overlay handed out keeps its runs while later writes are folded into the
// cache, each joining the last run it holds. Under -race it also shows that
// no fold writes memory a reader holds.
func TestOverlayReadDuringFold(t *testing.T) {
	const writes, size = 200, 4096
	fe := &fileEntry{}
	insert := func(i int64) {
		fe.insert(pendingOp{version: journal.Version{Counter: uint64(i + 1)}, kind: opWrite, extent: journal.Extent{Off: i * size, Len: size}})
	}
	insert(0)
	var readers sync.WaitGroup
	for i := range int64(writes) {
		o, _ := fe.overlayView()
		end := (i + 1) * size
		readers.Go(func() {
			if got := o.WrittenPast(0); got != end {
				t.Errorf("overlay read after %d writes holds %d bytes, want %d", i+1, got, end)
			}
			if got := len(o.Versions); int64(got) != i+1 {
				t.Errorf("overlay read after %d writes holds %d versions, want %d", i+1, got, i+1)
			}
		})
		insert(i + 1)
	}
	readers.Wait()
}
