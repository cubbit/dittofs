package engine_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/assembler"
	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// offerLimit is a pass's limit no test's files reach.
const offerLimit = 1 << 20

// cutter is the carver's cut and fold, as a pass calls them.
type cutter struct{}

func (cutter) Cut(r io.Reader, base int64, s carver.Settings, buf []byte, realEnd bool, emit func(carver.Chunk, []byte) error) (int64, error) {
	return carve.Cut(r, base, s, buf, realEnd, emit)
}

func (cutter) ChunkID(s carver.Settings, p []byte) entity.ChunkHash { return carve.ChunkID(s, p) }

func (cutter) BlockName(scope entity.NamespaceID, nonce [16]byte, chain [32]byte, ids []entity.ChunkHash) entity.BlockName {
	return carve.BlockName(scope, nonce, chain, ids)
}

func (cutter) NewFold(c carver.AssemblerConfig) (offload.Fold, error) {
	f, err := assembler.New(c)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// passOver is an offload pass over files of the unit's share, which registers
// nothing and whose offered content is not removed unless the test says so,
// its blocks put through the fixture's put ports.
func passOver(t *testing.T, u *unit, files ...entity.FileID) (offload.Deps, offload.Pass) {
	t.Helper()
	d, p, err := u.e.OffloadPass(u.share.ID, files, offerLimit)
	if err != nil {
		t.Fatal(err)
	}
	p.Register = func([]journal.Offer) func() { return func() {} }
	p.Removed = func() bool { return false }
	d.Carver = cutter{}
	p.BlockTarget = carver.MinBlockTarget
	if u.puts == nil {
		u.puts = enginetest.NewPuts(t, u.fs.Store, p.Namespace, enginetest.PutsOptions{})
	}
	u.puts.Fill(&d, &p)
	return d, p
}

// backstop is a context a pass runs under in a test, so a pass that waits on
// its own guard fails the test on its assertion rather than at its timeout.
func backstop(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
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

	const rounds = 1000
	for i := range rounds {
		// Each round's backstop: a deadlock holds both passes until it
		// cancels them.
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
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
		cancel()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("round %d of %d: two passes over {a, b} and {b, a} still waited at the backstop: they deadlocked", i, rounds)
		}
	}
}

// RFC 8 §6.4: a pass over {hi, lo} whose hi guard another holds takes lo
// first and then waits on hi, since it takes them in file-identity order; a
// pass taking them in the order it was given would wait on hi with lo free.
func TestAPassTakesItsGuardsInFileIdentityOrder(t *testing.T) {
	u := newUnit(t)
	a, b := u.create(t, "a"), u.create(t, "b")
	lo, hi := a, b
	if bytes.Compare(lo[:], hi[:]) > 0 {
		lo, hi = hi, lo
	}
	u.write(t, lo, 0, []byte("aaaa"))
	u.write(t, hi, 0, []byte("bbbb"))
	unlockHi, err := u.e.OfferGuard(t.Context(), hi)
	if err != nil {
		t.Fatal(err)
	}

	d, p := passOver(t, u, hi, lo)
	ctx := backstop(t)
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		offload.Run(ctx, d, p)
	}()
	// Polls the condition itself; the deadline is the backstop.
	deadline := time.Now().Add(10 * time.Second)
	for !u.e.GuardTaken(lo) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	taken := u.e.GuardTaken(lo)
	unlockHi()
	<-ran
	if !taken {
		t.Errorf("while hi's guard was held, the pass over {hi, lo} did not take lo's: it takes guards in the order given, not by file identity")
	}
}

// A guard released by a share's drop and taken again by a removal is left to
// that removal when the pass that took it first lets its guards go.
func TestAPassReleasesOnlyTheGuardItTook(t *testing.T) {
	u := newUnit(t)
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("aaaa"))
	unlock, err := u.e.OfferGuard(t.Context(), f)
	if err != nil {
		t.Fatal(err)
	}
	u.dropped(t)
	if u.e.GuardTaken(f) {
		t.Fatal("after the share's drop the pass's guard is held, want it released")
	}
	u.e.HoldGuard(f)
	unlock()

	if !u.e.GuardHeld(f) {
		t.Error("the pass's release let go of the removal's guard, want it held by the removal")
	}
}

// A file named twice is captured and offered once, and still answered once
// per name.
func TestAFileNamedTwiceIsOfferedOnce(t *testing.T) {
	u := newUnit(t)
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("aaaa"))

	d, p := passOver(t, u, f, f)
	var offered int
	p.Register = func(offers []journal.Offer) func() {
		offered = len(offers)
		return func() {}
	}
	rs := offload.Run(backstop(t), d, p)

	if offered != 1 || len(rs) != 2 {
		t.Errorf("a pass over {f, f}: %d offers and %d results, want one offer and two results", offered, len(rs))
	}
	for i, r := range rs {
		if errors.Is(r.Err, context.DeadlineExceeded) {
			t.Errorf("result %d: %v, want the pass to end before its backstop", i, r.Err)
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
	offload.Run(backstop(t), d, p)

	if want := []journal.Extent{{Off: 0, Len: 4}}; !slices.Equal(dirty, want) {
		t.Errorf("offered %v, want %v: the write after the capture is above Through", dirty, want)
	}
}

// RFC 8 §6.4: the pass registers its offers while it still holds every
// file's guard, so a removal waiting on a guard finds the pass registered;
// the guards are released once Register returns, so a removal waits only for
// the capture; the registry's release, which the pass's caller supplies with
// Register, runs once, when the pass returns.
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
	p.Removed = func() bool {
		for _, f := range []entity.FileID{a, b} {
			if u.e.GuardTaken(f) {
				t.Errorf("after Register returned the guard of %v is held, want it released", f)
			}
		}
		return false
	}
	offload.Run(backstop(t), d, p)

	if registered != 1 || releases != 1 {
		t.Errorf("Register ran %d times and its release %d, want each once", registered, releases)
	}
}

// RFC 8 §8.3: a pass whose offered content was wholly removed puts nothing
// and ends each file Done; otherwise each file's offered content is carved,
// committed and reported, and the file is Done too.
func TestWhollyRemovedOfferedContentEndsEachFileDone(t *testing.T) {
	u := newUnit(t)
	a, b := u.create(t, "a"), u.create(t, "b")
	u.write(t, a, 0, []byte("aaaa"))
	u.write(t, b, 0, []byte("bbbb"))

	for _, c := range []struct {
		removed bool
		want    workqueue.Outcome
	}{
		{false, workqueue.Done},
		{true, workqueue.Done},
	} {
		d, p := passOver(t, u, a, b)
		p.Removed = func() bool { return c.removed }
		got := outcomes(offload.Run(backstop(t), d, p))
		if want := []workqueue.Outcome{c.want, c.want}; !slices.Equal(got, want) {
			t.Errorf("removed %v: outcomes %v, want %v", c.removed, got, want)
		}
		if carved := len(p.Stats.Carver()) != 0; carved == c.removed {
			t.Errorf("removed %v: carver_ series %v, want a carve only of content not removed", c.removed, p.Stats.Carver())
		}
	}
}

// RFC 8 §6.3 (Capture): a capture whose existence commit fails offers
// nothing and ends the pass Retry for each file, with the failure; with no
// offered content, Removed is never asked, and the guards are released.
func TestAFailedCaptureOffersNothingAndRetries(t *testing.T) {
	db := &failingKV{}
	db.left.Store(-1)
	u := newUnitOver(t, func(k kv.KV) kv.KV { db.KV = k; return db })
	a, b := u.create(t, "a"), u.create(t, "b")
	u.write(t, a, 0, []byte("aaaa"))
	u.write(t, b, 0, []byte("bbbb"))
	d, p := passOver(t, u, a, b) // composes the put ports while the store still writes
	db.left.Store(0)
	p.Register = func([]journal.Offer) func() {
		t.Error("Register ran for a pass whose capture failed, want nothing offered")
		return func() {}
	}
	p.Removed = func() bool {
		t.Error("Removed asked after a failed capture, want it asked only inside the offer")
		return true
	}
	// The capture's commit is retried until its deadline, which ends the
	// capture: the deadline is the failure the pass reports, not a backstop.
	// bounded wait is the assertion
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	rs := offload.Run(ctx, d, p)

	for i, r := range rs {
		if r.Outcome != workqueue.Retry || !errors.Is(r.Err, context.DeadlineExceeded) {
			t.Errorf("file %d: %v, %v; want Retry with the capture's deadline", i, r.Outcome, r.Err)
		}
	}
	if len(rs) != 2 {
		t.Errorf("%d results, want one per file", len(rs))
	}
	if len(u.e.Pending(a)) == 0 {
		t.Error("after the failed capture nothing of the file is pending, want its existence still uncommitted")
	}
	for _, f := range []entity.FileID{a, b} {
		if u.e.GuardTaken(f) {
			t.Errorf("after the failed capture the guard of %v is held, want it released", f)
		}
	}
}

// A pass whose deadline ends while it waits on a guard held elsewhere lets
// go of the guards it already took, so no removal of those files waits on a
// pass that has returned.
func TestAPassThatTimesOutOnAGuardReleasesTheOthers(t *testing.T) {
	u := newUnit(t)
	lo, hi := u.create(t, "a"), u.create(t, "b")
	if bytes.Compare(lo[:], hi[:]) > 0 {
		lo, hi = hi, lo
	}
	u.write(t, lo, 0, []byte("aaaa"))
	u.write(t, hi, 0, []byte("bbbb"))
	unlockHi, err := u.e.OfferGuard(t.Context(), hi)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unlockHi)

	d, p := passOver(t, u, lo, hi)
	// The pass takes lo, then waits on hi until its deadline, which ends
	// it: the deadline is the failure the pass reports, not a backstop.
	// bounded wait is the assertion
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	rs := offload.Run(ctx, d, p)

	if len(rs) != 2 || !errors.Is(rs[0].Err, context.DeadlineExceeded) {
		t.Fatalf("results %v, want two Retry with the pass's deadline", rs)
	}
	if u.e.GuardTaken(lo) {
		t.Error("after the pass's deadline the guard of lo is held, want it released")
	}
}

// The capture is the share's work: over a share an unbind has shut, it
// refuses before it commits or offers anything.
func TestACaptureOverAnUnboundShareOffersNothing(t *testing.T) {
	u := newUnit(t)
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("aaaa"))

	d, p := passOver(t, u, f)
	p.Register = func([]journal.Offer) func() {
		t.Error("Register ran for a pass over an unbound share, want nothing offered")
		return func() {}
	}
	u.unbind(t)
	rs := offload.Run(backstop(t), d, p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, vfserr.ErrStale) {
		t.Errorf("results %v, want [Retry] with the share's refusal", rs)
	}
}

// A self-fenced node commits nothing, so its capture refuses with the fence
// before it takes a guard: with the file's guard held elsewhere, a capture
// that waited for it would end at its backstop instead.
func TestACaptureOnAFencedNodeRefusesBeforeItsGuards(t *testing.T) {
	u := newFenceUnit(t)
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("aaaa"))
	d, p := passOver(t, u.unit, f) // composes the put ports before the fence stops writes
	u.fence(t)
	unlock, err := u.e.OfferGuard(t.Context(), f)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unlock)

	p.Register = func([]journal.Offer) func() {
		t.Error("Register ran for a pass on a fenced node, want nothing offered")
		return func() {}
	}
	rs := offload.Run(backstop(t), d, p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !fenced(rs[0].Err) {
		t.Errorf("results %v, want [Retry] with the fence's refusal", rs)
	}
}

// RFC 8 §6.3: an offer that fails before its callback offered nothing, so it
// ends each file Retry with its failure, without asking Removed.
func TestAFailedOfferRetries(t *testing.T) {
	u := newUnit(t)
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("aaaa"))

	d, p := passOver(t, u, f)
	d.Offers = refusedOffers{d.Offers}
	p.Removed = func() bool {
		t.Error("Removed asked after a refused offer, want it asked only inside the offer")
		return true
	}
	rs := offload.Run(backstop(t), d, p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errOfferRefused) {
		t.Errorf("results %v, want [Retry] with the offer's refusal", rs)
	}
}

var errOfferRefused = errors.New("offer refused")

// refusedOffers is a fault: every offer refuses before its callback, as one
// over a share being removed does.
type refusedOffers struct{ offload.Offers }

func (refusedOffers) OffloadMany(context.Context, []journal.Capture, int64, int64, func(context.Context, []journal.Offer, func(journal.FileID, []journal.Extent) error) error) error {
	return errOfferRefused
}

// A file a start held out of service is left out of the capture, whose commit
// would wait on it for ever and whose offer could not see a removal's unread
// marker: the pass ends, offers only the other file, which it offloads, and
// releases the guards; the file left out is Retry.
func TestAnUnappliedFileDoesNotStallThePass(t *testing.T) {
	u := newUnit(t)
	a, b := u.create(t, "a"), u.create(t, "b")
	u.write(t, a, 0, []byte("aaaa"))
	u.write(t, b, 0, []byte("bbbb"))
	u.e.HoldUnapplied(u.share.ID, a)

	d, p := passOver(t, u, a, b)
	var offered []journal.FileID
	p.Register = func(offers []journal.Offer) func() {
		for _, o := range offers {
			offered = append(offered, o.ID)
		}
		return func() {}
	}
	rs := offload.Run(backstop(t), d, p)

	for i, r := range rs {
		if errors.Is(r.Err, context.DeadlineExceeded) {
			t.Errorf("file %d: %v, want the pass to end before its backstop", i, r.Err)
		}
	}
	if got, want := outcomes(rs), []workqueue.Outcome{workqueue.Retry, workqueue.Done}; !slices.Equal(got, want) {
		t.Errorf("outcomes %v, want %v", got, want)
	}
	if !slices.Equal(offered, []journal.FileID{journal.NewFileID(b)}) {
		t.Errorf("offered %v, want only the applied file %v", offered, b)
	}
	if u.e.GuardTaken(a) {
		t.Error("after the pass the unapplied file's guard is held, want it released")
	}
}

// guardedCommits is the engine's content view keeping, at each Commit it
// passes through, whether each of files' guards was held.
type guardedCommits struct {
	offload.Store
	e     *engine.Engine
	files []entity.FileID
	held  [][]bool
}

func (s *guardedCommits) Commit(ctx context.Context, bc entity.BlockCommit) (entity.CommitResult, error) {
	held := make([]bool, len(s.files))
	for i, f := range s.files {
		held[i] = s.e.GuardTaken(f)
	}
	s.held = append(s.held, held)
	return s.Store.Commit(ctx, bc)
}

// RFC 8 §6.4: a block's commit runs under the engine's guards of every file
// it names, and releases them once it lands; the capture released its own
// before, or the commit would wait on them to the backstop. A commit outside
// the guards, or guards left held, fails a check.
func TestCommitRunsUnderItsFilesGuards(t *testing.T) {
	u := newUnit(t)
	a, b := u.create(t, "a"), u.create(t, "b")
	u.write(t, a, 0, []byte("aaaa"))
	u.write(t, b, 0, []byte("bbbb"))

	d, p := passOver(t, u, b, a)
	commits := &guardedCommits{Store: d.Store, e: u.e, files: []entity.FileID{a, b}}
	d.Store = commits
	if got, want := outcomes(offload.Run(backstop(t), d, p)), []workqueue.Outcome{workqueue.Done, workqueue.Done}; !slices.Equal(got, want) {
		t.Fatalf("outcomes %v, want %v", got, want)
	}
	if len(commits.held) != 1 || !slices.Equal(commits.held[0], []bool{true, true}) {
		t.Errorf("guards of both files at each commit %v, want one commit under both", commits.held)
	}
	if u.e.GuardTaken(a) || u.e.GuardTaken(b) {
		t.Errorf("a guard still held after the pass: a %v, b %v", u.e.GuardTaken(a), u.e.GuardTaken(b))
	}
}
