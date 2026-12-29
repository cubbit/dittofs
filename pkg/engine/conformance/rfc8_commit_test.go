//go:build engine_conformance

package conformance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The group commit syncs a file in the journal before it commits its
// existence: once the File record carries a size, the bytes under it survive
// a crash, and read back after it.
func TestRFC8A_SyncBeforeExistence(t *testing.T) {
	f := enginetest.New(t)
	h, id := f.File("a")
	p := []byte("its size commits only after its sync")
	write(t, f, id, 0, p)
	f.Clock.Advance(enginetest.Settings.ExistenceAge)
	eventually(t, "the group commit commits the write's size", func() bool { return f.Committed(h).Size == int64(len(p)) })
	if !durable(f, p) {
		t.Fatal("the size is committed while the bytes under it are not durable")
	}
	f.Crash()
	if got := read(t, f, id, 0, len(p)); !bytes.Equal(got, p) {
		t.Errorf("after the crash: read %q, want %q", got, p)
	}
}

// A Commit over an overwrite of committed content returns only once the
// overwrite's existence has committed: the File record carries it when
// Commit answers. The half left: the offloaded range, and the read failing
// as Lost after the record is dropped, are the engine's second part's, which
// offloads; the 64-file batch in one transaction is the group commit's row.
func TestRFC8A_OverwriteWaitsForExistence(t *testing.T) {
	f := enginetest.New(t)
	h, id := f.File("a")
	write(t, f, id, 0, []byte("committed"))
	f.Clock.Advance(enginetest.Settings.ExistenceAge)
	eventually(t, "the first write's existence commits", func() bool { return f.Committed(h).Size == 9 })
	at := f.Committed(h).Applied
	write(t, f, id, 0, []byte("overwrite"))
	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, 9); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if got := f.Committed(h).Applied; got.Compare(at) <= 0 {
		t.Errorf("Commit answered with applied still %v: the overwrite's existence had not committed", got)
	}
}

// Under a store that commits nothing, a Commit over an append answers after
// its sync, and one over an overwrite of committed content answers ErrDelay
// at its deadline, never success.
func TestRFC8A_StalledStore(t *testing.T) {
	f := enginetest.New(t)
	h, id := f.File("a")
	write(t, f, id, 0, []byte("committed"))
	f.Clock.Advance(enginetest.Settings.ExistenceAge)
	eventually(t, "the first write's existence commits", func() bool { return f.Committed(h).Size == 9 })
	f.Stall()

	write(t, f, id, 9, []byte("appended"))
	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, id, 9, 8); err != nil {
		t.Errorf("an append's Commit under a stalled store: %v", err)
	}
	write(t, f, id, 0, []byte("overwrite"))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, _, err := f.E.Commit(ctx, f.Share.ID, id, 0, 9)
	var d *vfserr.Delay
	if !errors.As(err, &d) || d.Cause != vfserr.DelayCommit {
		t.Errorf("an overwrite's Commit under a stalled store: %v, want ErrDelay(DelayCommit)", err)
	}
}

// 64 writers flushing while chmod rewrites random files' records at 10³/s,
// B7's storm: every flush is answered within its deadline, none waiting past
// it on another file's conflict, and the split costs at most log₂ G extra
// transactions for each file a chmod made conflict.
func TestRFC8A_GroupCommit(t *testing.T) {
	// The writers flush until the storm has split batches often enough to
	// show the split's cost. How many flushes that takes depends on how often
	// a chmod lands inside a flush's window, which a host's speed sets, so
	// the writers are bounded by budget rather than by a count of rounds: no
	// clock can be injected into how the scheduler interleaves them, and
	// reaching budget short of splitsWanted is the assertion's failure.
	const splitsWanted, deadline, budget = 32, 2 * time.Second, time.Minute
	f := enginetest.New(t)
	type file struct {
		h  entity.Handle
		id entity.FileID
	}
	files := make([]file, 64)
	for i := range files {
		h, id := f.File(fmt.Sprintf("f%d", i))
		files[i] = file{h, id}
		write(t, f, id, 0, []byte("committed"))
	}
	f.Clock.Advance(enginetest.Settings.ExistenceAge)
	eventually(t, "every file's first write commits", func() bool { return f.Committed(files[63].h).Size == 9 })
	before := f.E.Stats().GroupCommitSplits

	stop := make(chan struct{})
	var chmods atomic.Int64
	var storm sync.WaitGroup
	storm.Add(1)
	go func() {
		defer storm.Done()
		tick := time.NewTicker(time.Millisecond) // paces the load at B7's rate
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			// The injected clock keeps pace, so a file the split left failing
			// alone is retried once its backoff runs out.
			f.Clock.Advance(time.Millisecond)
			h := files[rand.IntN(len(files))].h
			if _, err := f.FS.Store.Files().SetAttrs(context.Background(), f.FS.Admin, h, entity.Attrs{}.WithMode(uint32(0o600+i%2)), nil, nil, nil); err == nil {
				chmods.Add(1)
			}
		}
	}()
	giveUp, stopGivingUp := context.WithTimeout(t.Context(), budget)
	defer stopGivingUp()
	var flushes sync.WaitGroup
	for _, fl := range files {
		flushes.Add(1)
		go func() {
			defer flushes.Done()
			for n := 0; giveUp.Err() == nil && f.E.Stats().GroupCommitSplits-before < splitsWanted; n++ {
				write(t, f, fl.id, 0, []byte(fmt.Sprintf("overwrite%d", n%10)))
				ctx, cancel := context.WithTimeout(t.Context(), deadline)
				_, _, err := f.E.Commit(ctx, f.Share.ID, fl.id, 0, 10)
				cancel()
				if err != nil {
					t.Errorf("a flush beside the chmods: %v", err)
					return
				}
			}
		}()
	}
	flushes.Wait()
	close(stop)
	storm.Wait()

	splits, n := f.E.Stats().GroupCommitSplits-before, chmods.Load()
	if splits < splitsWanted {
		t.Errorf("%d batch splits beside %d chmods, want %d: too few flushes met a conflict for the row to check the split", splits, n, splitsWanted)
	}
	// A chmod makes at most one file conflict, and each conflicting file
	// costs at most log₂ G splits.
	lg := int64(bits.Len(uint(enginetest.Settings.GroupCommitMaxFiles - 1)))
	if splits > n*lg {
		t.Errorf("%d splits beside %d chmods, want at most %d: log₂ G = %d a conflicting file", splits, n, n*lg, lg)
	}
}

// A sync window the journal fails is reported to the file's next Commit as a
// success with a verifier other than the write's and a raised loss sequence,
// the write it dropped reads as the file did before it (RFC 8 §5.1), and the
// verifier after a new write is that write's.
func TestRFC8A_FailedWindow(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	before := []byte("synced before the window")
	write(t, f, id, 0, before)
	if _, _, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, 0); err != nil {
		t.Fatalf("Commit of the first write: %v", err)
	}
	v := write(t, f, id, 0, []byte("in a failed window"))
	f.FailNextWindow()
	cv, seq, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, 0)
	if err != nil || cv == v || seq == 0 {
		t.Errorf("Commit over a failed window: verifier %x, sequence %d, %v; want success, other than %x, raised", cv, seq, err, v)
	}
	if got := read(t, f, id, 0, len(before)); !bytes.Equal(got, before) {
		t.Errorf("a read over the write the window dropped: %q, want the bytes before it, %q", got, before)
	}
	w := write(t, f, id, 0, []byte("after it"))
	if cw, _, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, 0); err != nil || cw != w {
		t.Errorf("the Commit after a new write: %x, %v; want the write's %x", cw, err, w)
	}
}
