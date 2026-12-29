package protocol

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Two queries of one open would answer an entry twice if both read where the
// listing is before either moved it on.
func TestTheQueriesOfAListingTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newListing()
		if scan, err := l.Begin(t.Context()); err != nil || scan != (Scan{}) {
			t.Fatalf("the first query begins at %+v, %v; want at the start", scan, err)
		}
		began := make(chan Scan, 1)
		go func() {
			scan, _ := l.Begin(t.Context())
			began <- scan
		}()
		synctest.Wait()
		if len(began) != 0 {
			t.Error("a second query began before the first ended")
		}
		to := Scan{Pattern: "*", After: vfs.Cursor(7)}
		l.End(to)
		if scan := <-began; scan != to {
			t.Errorf("the second query begins at %+v, want where the first ended, %+v", scan, to)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := l.Begin(ctx); err == nil {
			t.Error("a query whose request is over began while another has the listing")
		}
	})
}

// Each open of a directory has an enumeration of its own, the same for every
// copy of the open.
func TestAnOpenDirectoryHasAListing(t *testing.T) {
	f := newFileIDs(1)
	one, two, file := openOf(1, 1), openOf(1, 2), openOf(1, 3)
	one.Directory, two.Directory = true, true
	var got [3]Open
	for i, o := range []Open{one, two, file} {
		id := mustOpen(t, f, o)
		first, _ := f.Get(1, id)
		again, _ := f.Get(1, id)
		if first.Listing != again.Listing {
			t.Errorf("open %d has another listing each time it is looked up", i)
		}
		got[i] = first
	}
	if got[0].Listing == nil || got[1].Listing == nil || got[0].Listing == got[1].Listing {
		t.Error("two opens of directories have no listing each of their own")
	}
	if got[2].Listing != nil {
		t.Error("an open of a file has a listing")
	}
}
