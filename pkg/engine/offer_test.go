package engine_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// offerLimit is a pass's limit no test's files reach.
const offerLimit = 1 << 20

// passOver is an offload pass over files of the unit's share, which registers
// nothing and whose share is not being removed unless the test says so.
func passOver(t *testing.T, u *unit, files ...entity.FileID) (offload.Deps, offload.Pass) {
	t.Helper()
	d, p, err := u.e.OffloadPass(u.share.ID, files, offerLimit)
	if err != nil {
		t.Fatal(err)
	}
	p.Register = func([]journal.Offer) func() { return func() {} }
	p.Removed = func() bool { return false }
	return d, p
}

// outcomes is each result's outcome.
func outcomes(rs []workqueue.Result) []workqueue.Outcome {
	out := make([]workqueue.Outcome, len(rs))
	for i, r := range rs {
		out[i] = r.Outcome
	}
	return out
}

// RFC 8 §6.4: a pass takes its files' guards in file-identity order, so two
// passes over the same files named in opposite orders never wait on each
// other in a cycle. Taken in the caller's order, the two would deadlock.
func TestPassesOverFilesInOppositeOrdersNeverDeadlock(t *testing.T) {
	u := newUnit(t)
	a, b := u.create(t, "a"), u.create(t, "b")
	u.write(t, a, 0, []byte("aaaa"))
	u.write(t, b, 0, []byte("bbbb"))

	// The backstop: a deadlock holds both passes until it cancels them.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	const rounds = 1000
	for i := range rounds {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, files := range [][]entity.FileID{{a, b}, {b, a}} {
			d, p := passOver(t, u, files...)
			wg.Go(func() {
				<-start
				offload.Run(ctx, d, p)
			})
		}
		close(start)
		wg.Wait()
		if ctx.Err() != nil {
			t.Fatalf("round %d of %d: two passes over {a, b} and {b, a} still waited at the backstop: they deadlocked", i, rounds)
		}
	}
}

// RFC 8 §6.3 (Capture): a pass commits its files' pending existence before
// the offer, and a write staged after that commit is above the file's
// Through, so it is not offered: its existence has not committed.
func TestAWriteAfterTheCaptureIsNotOffered(t *testing.T) {
	u := newUnit(t)
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("aaaa"))

	d, p := passOver(t, u, f)
	capture := p.Capture
	p.Capture = func(ctx context.Context, files []entity.FileID) ([]journal.Capture, func(), error) {
		throughs, unlock, err := capture(ctx, files)
		if err == nil {
			if n := len(u.e.Pending(f)); n != 0 {
				t.Errorf("after the capture %d operations of the file are pending, want its existence committed", n)
			}
			u.write(t, f, 8, []byte("bbbb"))
		}
		return throughs, unlock, err
	}
	var dirty []journal.Extent
	p.Register = func(offers []journal.Offer) func() {
		for _, o := range offers {
			for _, x := range o.Dirty {
				dirty = append(dirty, x.Extent)
			}
		}
		return func() {}
	}
	offload.Run(t.Context(), d, p)

	if want := []journal.Extent{{Off: 0, Len: 4}}; !slices.Equal(dirty, want) {
		t.Errorf("offered %v, want %v: the write after the capture is above Through", dirty, want)
	}
}

// RFC 8 §6.4: the pass registers its offers while it still holds every
// file's guard, so a removal waiting on a guard finds the pass registered;
// the registry's release runs once, when the pass returns, the guards then
// released.
func TestRegisterRunsUnderTheGuardsAndReleasesOnce(t *testing.T) {
	u := newUnit(t)
	a, b := u.create(t, "a"), u.create(t, "b")
	u.write(t, a, 0, []byte("aaaa"))
	u.write(t, b, 0, []byte("bbbb"))

	d, p := passOver(t, u, a, b)
	registered, releases := 0, 0
	p.Register = func([]journal.Offer) func() {
		registered++
		for _, f := range []entity.FileID{a, b} {
			if !u.e.GuardTaken(f) {
				t.Errorf("at Register the guard of %v is free, want it held by the pass", f)
			}
		}
		return func() {
			releases++
			for _, f := range []entity.FileID{a, b} {
				if u.e.GuardTaken(f) {
					t.Errorf("at the registry's release the guard of %v is held, want it released", f)
				}
			}
		}
	}
	offload.Run(t.Context(), d, p)

	if registered != 1 || releases != 1 {
		t.Errorf("Register ran %d times and its release %d, want each once", registered, releases)
	}
}

// RFC 8 §8.3: a pass whose share is being removed puts nothing and ends
// each file Done; otherwise a file whose dirty content was offered and not
// reported is Retry.
func TestARemovedShareEndsEachFileDone(t *testing.T) {
	u := newUnit(t)
	a, b := u.create(t, "a"), u.create(t, "b")
	u.write(t, a, 0, []byte("aaaa"))
	u.write(t, b, 0, []byte("bbbb"))

	for _, c := range []struct {
		removed bool
		want    workqueue.Outcome
	}{
		{false, workqueue.Retry},
		{true, workqueue.Done},
	} {
		d, p := passOver(t, u, a, b)
		p.Removed = func() bool { return c.removed }
		got := outcomes(offload.Run(t.Context(), d, p))
		if want := []workqueue.Outcome{c.want, c.want}; !slices.Equal(got, want) {
			t.Errorf("removed %v: outcomes %v, want %v", c.removed, got, want)
		}
	}
}

// RFC 8 §6.3 (Capture): a capture whose existence commit fails offers
// nothing and ends the pass Retry for each file, with the failure.
func TestAFailedCaptureOffersNothingAndRetries(t *testing.T) {
	db := &failingKV{}
	db.left.Store(-1)
	u := newUnitOver(t, func(k kv.KV) kv.KV { db.KV = k; return db })
	a, b := u.create(t, "a"), u.create(t, "b")
	u.write(t, a, 0, []byte("aaaa"))
	u.write(t, b, 0, []byte("bbbb"))
	db.left.Store(0)

	d, p := passOver(t, u, a, b)
	p.Register = func([]journal.Offer) func() {
		t.Error("Register ran for a pass whose capture failed, want nothing offered")
		return func() {}
	}
	// The capture's commit is retried until its deadline: the bound ends it.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	rs := offload.Run(ctx, d, p)

	for i, r := range rs {
		if r.Outcome != workqueue.Retry || r.Err == nil {
			t.Errorf("file %d: %v, %v; want Retry with the capture's failure", i, r.Outcome, r.Err)
		}
	}
	if len(rs) != 2 {
		t.Errorf("%d results, want one per file", len(rs))
	}
}
