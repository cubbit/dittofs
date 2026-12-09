package engine

import (
	"reflect"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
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
