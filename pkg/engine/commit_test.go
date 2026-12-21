package engine_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// verifierOf is the verifier a one-byte write of a new file answers.
func (u *unit) verifierOf(t *testing.T) vfserr.Verifier {
	t.Helper()
	v, err := u.e.Write(t.Context(), u.share.ID, entity.NewFileID(), 0, []byte("x"), engine.WriteOpts{Done: func() {}})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Writes in one process and binding answer one verifier however far the
// clock moved, and raising any one of its inputs alone answers another.
func TestTheVerifierChangesWithEachInputAndNothingElse(t *testing.T) {
	u := newUnit(t)
	node := entity.NodeID{1}
	u.e.SetPrimary(u.share.ID, node, 1, 1)
	v := u.verifierOf(t)
	u.clock.Advance(time.Hour)
	if got := u.verifierOf(t); got != v {
		t.Fatalf("an hour later the verifier is %x, want %x: the clock is not an input", got, v)
	}
	for _, c := range []struct {
		name  string
		raise func()
	}{
		{"the node", func() { u.e.SetPrimary(u.share.ID, entity.NodeID{2}, 1, 1) }},
		{"the node epoch", func() { u.e.SetPrimary(u.share.ID, node, 2, 1) }},
		{"the incarnation", func() { u.e.SetPrimary(u.share.ID, node, 1, 2) }},
		{"the process instance", u.e.NewInstance},
		{"the loss generation", func() {
			f := entity.NewFileID()
			u.write(t, f, 0, []byte("lost"))
			u.lose(f, 0, 4)
		}},
	} {
		u.e.SetPrimary(u.share.ID, node, 1, 1) // the others at their base
		base := u.verifierOf(t)
		c.raise()
		if got := u.verifierOf(t); got == base {
			t.Errorf("with %s raised alone the verifier is unchanged, %x", c.name, got)
		}
	}
	// Each input has its own place in the derivation: two that trade a step
	// between them answer two verifiers.
	u.e.SetPrimary(u.share.ID, node, 2, 1)
	a := u.verifierOf(t)
	u.e.SetPrimary(u.share.ID, node, 1, 2)
	if b := u.verifierOf(t); a == b {
		t.Errorf("node epoch 2 with incarnation 1 and the reverse answer one verifier, %x", a)
	}
}

// loseDuring is a handle whose WriteAt runs *lose, when set, once the write
// is staged, before the engine answers it: a test sets it to raise the
// journal's loss generation.
type loseDuring struct {
	engine.Handle
	lose *func()
}

func (h loseDuring) WriteAt(ctx context.Context, id journal.FileID, off int64, p []byte, mtime int64) (journal.Version, error) {
	v, err := h.Handle.WriteAt(ctx, id, off, p, mtime)
	if *h.lose != nil {
		(*h.lose)()
	}
	return v, err
}

// A write's verifier is sampled before it is staged: a loss between the
// staging and the answer leaves that write's verifier and changes the next.
func TestALossDuringAWriteShowsInTheNextVerifier(t *testing.T) {
	var lose func()
	u := newUnitWith(t, unitConfig{wrap: func(h engine.Handle) engine.Handle { return loseDuring{h, &lose} }})
	before := u.verifierOf(t)
	f := entity.NewFileID()
	u.write(t, f, 0, []byte("held"))
	lose = func() { u.lose(f, 0, 4) }
	if got := u.verifierOf(t); got != before {
		t.Errorf("the write a loss followed answered %x, want the %x sampled before it", got, before)
	}
	lose = nil
	if got := u.verifierOf(t); got == before {
		t.Errorf("the write after the loss answered the verifier from before it, %x", got)
	}
}

// committedFile is a new file of the unit's share holding n committed bytes.
func committedFile(t *testing.T, u *unit, name string, n int) entity.FileID {
	t.Helper()
	_, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, name, metadata.Regular(0o644))
	u.write(t, made.ID, 0, make([]byte, n))
	if err := u.e.CommitExistence(t.Context(), u.share.ID, made.ID); err != nil {
		t.Fatal(err)
	}
	return made.ID
}

func (l *callLog) count(c string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, x := range l.calls {
		if x == c {
			n++
		}
	}
	return n
}

// A Commit over an append syncs and makes no existence commit; one over an
// overwrite of committed content returns only once its existence commits.
func TestCommitWaitsOnlyForAnOverwrite(t *testing.T) {
	u, log := newLoggedUnit(t, 24*time.Hour, 64)
	f := committedFile(t, u, "a", 4)
	commits := log.count("commit")

	u.write(t, f, 4, []byte("tail"))
	if _, _, err := u.e.Commit(t.Context(), u.share.ID, f, 4, 4); err != nil {
		t.Fatal(err)
	}
	if n := log.count("commit") - commits; n != 0 {
		t.Errorf("an append's Commit made %d existence commits, want none", n)
	}
	if len(u.e.Pending(f)) != 1 {
		t.Errorf("the append is no longer pending: %+v", u.e.Pending(f))
	}

	u.write(t, f, 0, []byte("over"))
	if _, _, err := u.e.Commit(t.Context(), u.share.ID, f, 0, 4); err != nil {
		t.Fatal(err)
	}
	if n := log.count("commit") - commits; n != 1 {
		t.Errorf("an overwrite's Commit made %d existence commits, want 1", n)
	}
	if u.e.HasEntry(f) {
		t.Errorf("after the overwrite's Commit f still holds %+v", u.e.Pending(f))
	}
	if n := u.e.Stats().StabilityPoints; n != 2 {
		t.Errorf("engine_stability_points_total %d, want 2", n)
	}
}

// armed is a test's hook a wrapped handle runs, once the test sets it.
type armed struct{ f atomic.Pointer[func()] }

func (a *armed) set(f func()) { a.f.Store(&f) }

// run runs the hook if set, and reports whether it was.
func (a *armed) run() bool {
	f := a.f.Load()
	if f != nil {
		(*f)()
	}
	return f != nil
}

// stagingDuringSync is a handle whose first Sync once armed stages an
// operation of file f that no batch commits, as an operation staged during
// the sync.
type stagingDuringSync struct {
	engine.Handle
	stage *sync.Once
	f     *armed
}

func (h stagingDuringSync) Sync(ctx context.Context, ids ...journal.FileID) ([]entity.SyncMark, error) {
	if h.f.f.Load() != nil {
		h.stage.Do(func() { h.f.run() })
	}
	return h.Handle.Sync(ctx, ids...)
}

// A Commit over an overwrite waits for the operations staged before its
// sync, never for one staged during it.
func TestCommitWaitsOnlyBelowItsSyncsVersion(t *testing.T) {
	stage := &armed{}
	u := newUnitWith(t, unitConfig{wrap: func(h engine.Handle) engine.Handle {
		return stagingDuringSync{h, new(sync.Once), stage}
	}})
	f := committedFile(t, u, "a", 4)
	u.write(t, f, 0, []byte("over"))
	stage.set(func() { u.e.AddOp(f, unitLimit-1, true, 8, 0) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 4); err != nil {
		t.Errorf("Commit: %v; it waited for the operation staged during its sync", err)
	}
}

// stalledWhile has every existence commit wait, while stalled, until
// release is closed or its context ends.
func stalledWhile(stalled *atomic.Bool, release chan struct{}) commitFn {
	return func(ctx context.Context, next engine.Existence, p []metadata.PendingExistence, marks *metadata.MarksWrite) (map[entity.FileID]error, error) {
		if stalled.Load() {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return next.Commit(ctx, p, marks)
	}
}

// Under a store that commits nothing, an append's Commit still answers after
// its sync, and an overwrite's answers ErrDelay with DelayCommit at its
// deadline, never success.
func TestCommitUnderAStalledStore(t *testing.T) {
	stalled, release := new(atomic.Bool), make(chan struct{})
	u := newUnit(t, onCommit(stalledWhile(stalled, release)))
	t.Cleanup(func() { close(release) }) // before the group commit is closed
	over := committedFile(t, u, "over", 4)
	app := committedFile(t, u, "append", 4)
	stalled.Store(true)

	u.write(t, over, 0, []byte("over"))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, _, err := u.e.Commit(ctx, u.share.ID, over, 0, 4)
	var d *vfserr.Delay
	if !errors.As(err, &d) || d.Cause != vfserr.DelayCommit {
		t.Errorf("an overwrite's Commit under a stalled store: %v, want ErrDelay(DelayCommit)", err)
	}

	u.write(t, app, 4, []byte("tail"))
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, _, err := u.e.Commit(ctx, u.share.ID, app, 4, 4); err != nil {
		t.Errorf("an append's Commit under a stalled store: %v, want it answered", err)
	}
}

// A Commit waits only for an overwrite in the extent it names: one over an
// append beside a pending overwrite makes no existence commit.
func TestCommitWaitsOnlyInItsExtent(t *testing.T) {
	u, log := newLoggedUnit(t, 24*time.Hour, 64)
	f := committedFile(t, u, "a", 4)
	commits := log.count("commit")
	u.write(t, f, 0, []byte("over"))
	u.write(t, f, 4, []byte("tail"))
	if _, _, err := u.e.Commit(t.Context(), u.share.ID, f, 4, 4); err != nil {
		t.Fatal(err)
	}
	if n := log.count("commit") - commits; n != 0 {
		t.Errorf("a Commit of the append alone made %d existence commits, want none", n)
	}
}

// losingSync is a handle whose Sync, once armed, raises the journal's loss
// generation before it returns.
type losingSync struct {
	engine.Handle
	lose *armed
}

func (h losingSync) Sync(ctx context.Context, ids ...journal.FileID) ([]entity.SyncMark, error) {
	h.lose.run()
	return h.Handle.Sync(ctx, ids...)
}

// Commit samples its verifier after its sync: a loss during the sync shows in
// the verifier Commit answers, though not in the write's.
func TestCommitSamplesAfterItsSync(t *testing.T) {
	lose := &armed{}
	u := newUnitWith(t, unitConfig{wrap: func(h engine.Handle) engine.Handle { return losingSync{h, lose} }})
	f, g := entity.NewFileID(), u.create(t, "g")
	u.write(t, g, 0, []byte("held"))
	v, err := u.e.Write(t.Context(), u.share.ID, f, 0, []byte("x"), engine.WriteOpts{Done: func() {}})
	if err != nil {
		t.Fatal(err)
	}
	lose.set(func() { u.lose(g, 0, 4) })
	cv, seq, err := u.e.Commit(t.Context(), u.share.ID, g, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if after := u.verifierOf(t); cv == v || cv != after {
		t.Errorf("Commit answered verifier %x; want the %x sampled after the loss during its sync, not the write's %x", cv, after, v)
	}
	if seq != 1 {
		t.Errorf("Commit answered loss sequence %d for the file the sync lost, want 1", seq)
	}
}

// A Commit whose extent covers committed content waits for a recorded mark
// over what its sync returned, in a call of marks alone when no batch is due,
// and leaves the appends it does not wait for pending; one over the appends
// alone waits for nothing.
func TestCommitWaitsForTheMarksOverCommittedContent(t *testing.T) {
	u, log := newLoggedUnit(t, 24*time.Hour, 64)
	f := committedFile(t, u, "a", 4)
	commits := log.count("commit")
	u.write(t, f, 4, []byte("tail"))
	if _, _, err := u.e.Commit(t.Context(), u.share.ID, f, 4, 4); err != nil {
		t.Fatal(err)
	}
	if n := log.count("commit") - commits; n != 0 {
		t.Fatalf("a Commit of the append alone made %d existence commits, want none", n)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 0); err != nil {
		t.Fatal(err)
	}
	log.mu.Lock()
	calls, last, marks := len(log.commits)-commits, log.commits[len(log.commits)-1], log.marks[len(log.marks)-1]
	log.mu.Unlock()
	if calls != 1 || len(last) != 0 || marks == nil {
		t.Fatalf("a whole-file Commit made %d calls, the last of %d files with marks %v; want one of marks alone", calls, len(last), marks)
	}
	if len(u.e.Pending(f)) != 1 {
		t.Errorf("the append's existence is no longer pending: %+v", u.e.Pending(f))
	}
	if rec := u.j.RecordedMarks(); !slices.Equal(rec, marks.Marks) {
		t.Errorf("the journal holds %v as recorded, want %v", rec, marks.Marks)
	}
}

// Under a store that commits nothing, a whole-file Commit over committed
// content and a new append answers ErrDelay at its deadline, and one whose
// sync a mark recorded before the stall covers is answered.
func TestTheMarksWaitUnderAStalledStore(t *testing.T) {
	stalled, release := new(atomic.Bool), make(chan struct{})
	u := newUnit(t, onCommit(stalledWhile(stalled, release)))
	t.Cleanup(func() { close(release) }) // before the group commit is closed
	f := committedFile(t, u, "a", 4)
	stalled.Store(true)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 0); err != nil {
		t.Errorf("a Commit a recorded mark covers, under a stalled store: %v, want it answered", err)
	}

	u.write(t, f, 4, []byte("tail"))
	ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 0)
	var d *vfserr.Delay
	if !errors.As(err, &d) || d.Cause != vfserr.DelayCommit {
		t.Errorf("a whole-file Commit of a new append under a stalled store: %v, want ErrDelay(DelayCommit)", err)
	}
}

// endingSegment is a handle whose next Sync of file f, once armed, ends the
// journal's segment after it returns, and which counts f's syncs once on.
type endingSegment struct {
	engine.Handle
	j     *enginetest.FakeJournal
	f     journal.FileID // set before on
	on    atomic.Bool
	armed atomic.Bool
	syncs atomic.Int32
}

func (h *endingSegment) Sync(ctx context.Context, ids ...journal.FileID) ([]entity.SyncMark, error) {
	marks, err := h.Handle.Sync(ctx, ids...)
	if h.on.Load() && slices.Contains(ids, h.f) {
		h.syncs.Add(1)
		if h.armed.CompareAndSwap(true, false) {
			h.j.EndSegment()
		}
	}
	return marks, err
}

// A Commit whose record's segment ends before its marks are recorded syncs
// again for its copy's mark, and is answered once that is recorded.
func TestTheMarksWaitSyncsAgainWhenTheSegmentEnded(t *testing.T) {
	h := &endingSegment{}
	u := newUnitWith(t, unitConfig{wrap: func(x engine.Handle) engine.Handle {
		h.Handle = x
		return h
	}})
	f := committedFile(t, u, "a", 4)
	u.write(t, f, 4, []byte("tail"))
	h.j, h.f = u.j, journal.NewFileID(f)
	h.armed.Store(true)
	h.on.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 0); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if n := h.syncs.Load(); n != 2 {
		t.Errorf("f was synced %d times, want twice: once for the Commit, once for its copy's mark", n)
	}
}

// A write of marks alone that fails is retried only once its backoff has
// passed, and the Commit waiting on it answers ErrDelay meanwhile.
func TestAFailedMarksWriteBacksOff(t *testing.T) {
	var on atomic.Bool // calls of marks alone fail, counted
	var calls atomic.Int32
	u := newUnit(t, onCommit(func(ctx context.Context, next engine.Existence, p []metadata.PendingExistence, marks *metadata.MarksWrite) (map[entity.FileID]error, error) {
		if len(p) == 0 && on.Load() {
			calls.Add(1)
			return nil, metadata.ErrSyncMarks
		}
		return next.Commit(ctx, p, marks)
	}))
	f := committedFile(t, u, "a", 4)
	u.write(t, f, 4, []byte("tail"))
	on.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 0)
	var d *vfserr.Delay
	if !errors.As(err, &d) {
		t.Errorf("a Commit whose marks fail: %v, want ErrDelay", err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("the marks were tried %d times within their backoff, want once", n)
	}
	on.Store(false)
	u.clock.Advance(time.Second) // past the backoff
	ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 0); err != nil {
		t.Errorf("once the backoff passed: %v", err)
	}
}

// A call that only reads a file's entry, run while a first write has inserted
// the entry and not yet locked it, finds nothing pending rather than an entry
// with no operations.
func TestACallRacingAFilesFirstWriteFindsNothingPending(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(u *unit, f entity.FileID)
	}{
		{"Commit", func(u *unit, f entity.FileID) { _, _, _ = u.e.Commit(context.Background(), u.share.ID, f, 0, 0) }},
		{"commitNow", func(u *unit, f entity.FileID) { _ = u.e.CommitExistence(context.Background(), u.share.ID, f) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUnit(t)
			f := u.create(t, "a")
			var once sync.Once
			u.e.OnLookup(func() { once.Do(func() { tc.call(u, f) }) })
			u.write(t, f, 0, []byte("x"))
		})
	}
}

// A Commit whose extent ends past the largest offset is refused as invalid,
// not clamped to a negative end that skips the overwrite wait.
func TestACommitWhoseExtentOverflowsIsInvalid(t *testing.T) {
	u := newUnit(t)
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("x"))
	if _, _, err := u.e.Commit(t.Context(), u.share.ID, f, 1, math.MaxInt64); !errors.Is(err, vfserr.ErrInvalid) {
		t.Errorf("a Commit of [1, 1+MaxInt64): %v, want ErrInvalid", err)
	}
}

// overwritesStore counts the store's Overwrites reads and, once stall is
// set, holds each until its context ends.
type overwritesStore struct {
	reads atomic.Int64
	stall atomic.Bool
}

func (x *overwritesStore) overwrites(ctx context.Context, next engine.Existence, s entity.ShareID, f entity.FileID, xs []entity.Extent) (bool, error) {
	x.reads.Add(1)
	if x.stall.Load() {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return next.Overwrites(ctx, s, f, xs)
}

// A Commit over an overwrite of committed content reads the store once: the
// marks wait, held here by marks the store refuses, reuses that answer rather
// than asking it again for the extent.
func TestACommitOverAnOverwriteReadsTheStoreOnce(t *testing.T) {
	x := &overwritesStore{}
	m := &refusingMarks{err: metadata.ErrSyncMarks}
	u := newUnit(t, onCommit(m.commit), onOverwrites(x.overwrites))
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("committed"))
	if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
		t.Fatal(err)
	}
	m.on.Store(true)
	u.write(t, f, 0, []byte("over"))
	x.reads.Store(0)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 0); err == nil {
		t.Fatal("a Commit whose marks the store refuses succeeded")
	}
	if n := x.reads.Load(); n != 1 {
		t.Errorf("the Commit read the store %d times, want once", n)
	}
}

// RFC 8 §11.2: under a store that answers nothing, a Commit's read of what it
// overwrites ends at the caller's deadline as ErrDelay, never the context's
// error.
func TestACommitWhoseOverwritesReadStallsAnswersErrDelay(t *testing.T) {
	x := &overwritesStore{}
	u := newUnit(t, onOverwrites(x.overwrites))
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("x"))
	x.stall.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 0)
	var d *vfserr.Delay
	if !errors.As(err, &d) {
		t.Errorf("a Commit under a stalled store: %v, want ErrDelay", err)
	}
}

// CommitExistence commits a staged write's existence at once, not at the
// group commit's age: the store's File holds the write's size and charge, and
// the write's Done has run. Called again with nothing pending, it touches no
// store and runs no Done a second time.
func TestCommitExistenceCommitsThePendingWriteOnce(t *testing.T) {
	u, counts := countedUnit(t, unitConfig{}, newUnitWith)
	res := enginetest.NewReservations(t)
	h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
	o, answered := res.Opts()
	_, err := u.e.Write(t.Context(), u.share.ID, made.ID, 0, []byte("four"), o)
	answered(err)
	if err := u.e.CommitExistence(t.Context(), u.share.ID, made.ID); err != nil {
		t.Fatal(err)
	}
	got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Size != 4 || got.Charged != 4 {
		t.Errorf("committed size %d, charged %d; want the write's 4 and 4", got.Size, got.Charged)
	}
	if n := res.Outstanding(); n != 0 {
		t.Errorf("%d writes without their Done after CommitExistence", n)
	}
	counts.Take()
	counts.TakeUpdates()
	if err := u.e.CommitExistence(t.Context(), u.share.ID, made.ID); err != nil {
		t.Fatal(err)
	}
	untouched(t, counts, "a CommitExistence with nothing pending")
	if n := res.Outstanding(); n != 0 {
		t.Errorf("%d writes outstanding after the second CommitExistence, want 0", n)
	}
}

// A share with no binding answers CommitExistence as every content method
// does: a Delay with DelayFrozen, its binding still to come.
func TestCommitExistenceOnAnUnboundShareIsFrozen(t *testing.T) {
	u := newUnitWith(t, unitConfig{unbound: true})
	err := u.e.CommitExistence(t.Context(), u.share.ID, entity.NewFileID())
	var d *vfserr.Delay
	if !errors.As(err, &d) || d.Cause != vfserr.DelayFrozen {
		t.Errorf("CommitExistence on an unbound share: %v, want ErrDelay(DelayFrozen)", err)
	}
}

// A CommitExistence the caller's deadline ends while the store fails every
// commit answers ErrDelay, never the context's error, which the filesystem
// would not answer as a delay.
func TestCommitExistenceAtItsDeadlineIsADelay(t *testing.T) {
	db := &failingKV{}
	db.left.Store(-1)
	u := newUnitOver(t, func(k kv.KV) kv.KV { db.KV = k; return db })
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("four"))
	db.left.Store(0)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := u.e.CommitExistence(ctx, u.share.ID, f)
	if errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, vfserr.ErrDelay) {
		t.Errorf("CommitExistence at its deadline: %v, want ErrDelay and not the context's error", err)
	}
}

// At its deadline CommitExistence answers the file's own cause: a file whose
// existence commit conflicts answers DelayConflict, not a fixed DelayCommit.
func TestCommitExistenceAtItsDeadlineAnswersTheFilesCause(t *testing.T) {
	c := &conflicting{}
	u := newUnit(t, onCommit(c.commit))
	f := u.create(t, "a")
	c.on.Store(true)
	u.write(t, f, 0, []byte("four"))
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	err := u.e.CommitExistence(ctx, u.share.ID, f)
	if !errors.Is(err, &vfserr.Delay{Cause: vfserr.DelayConflict}) {
		t.Errorf("CommitExistence under a conflict: %v, want ErrDelay(DelayConflict)", err)
	}
	// Lifted and past the file's backoff, so the store's close finds it done.
	c.on.Store(false)
	u.clock.Advance(time.Second)
	if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
		t.Fatal(err)
	}
}

// syncGate holds one Sync of a handle, once armed: entered is closed as it
// arrives, and it waits for release, then answers err, nil passing it on.
type syncGate struct {
	*gate
	err error
}

// heldSync is a handle whose next Sync once armed waits at its gate.
type heldSync struct {
	engine.Handle
	g *atomic.Pointer[syncGate]
}

func (h heldSync) Sync(ctx context.Context, ids ...journal.FileID) ([]entity.SyncMark, error) {
	if g := h.g.Swap(nil); g != nil {
		close(g.entered)
		<-g.release
		if g.err != nil {
			return nil, g.err
		}
	}
	return h.Handle.Sync(ctx, ids...)
}

// armSync arms the next Sync of the unit's handle to wait at a gate
// answering err, released by the test's cleanup at the latest.
func armSync(t *testing.T, p *atomic.Pointer[syncGate], err error) *syncGate {
	g := &syncGate{newGate(t), err}
	p.Store(g)
	return g
}

// heldSyncUnit is a unit whose handle's syncs wait at the gate p arms.
func heldSyncUnit(t *testing.T, deps ...func(*engine.Deps)) (*unit, *atomic.Pointer[syncGate]) {
	p := new(atomic.Pointer[syncGate])
	u := newUnitWith(t, unitConfig{deps: deps, wrap: func(h engine.Handle) engine.Handle { return heldSync{h, p} }})
	return u, p
}

// readsSeen answers each Overwrites read from the store, then sends the
// answer on seen when a test waits for one.
func readsSeen(seen chan bool) overwritesFn {
	return func(ctx context.Context, next engine.Existence, s entity.ShareID, f entity.FileID, xs []entity.Extent) (bool, error) {
		over, err := next.Overwrites(ctx, s, f, xs)
		select {
		case seen <- over:
		default:
		}
		return over, err
	}
}

// commitResult is what one Commit answered.
type commitResult struct{ err error }

// commitAsync runs a Commit of [off, off+n) of f and answers on the channel.
func commitAsync(ctx context.Context, u *unit, f entity.FileID, off, n int64) <-chan commitResult {
	done := make(chan commitResult, 1)
	go func() {
		_, _, err := u.e.Commit(ctx, u.share.ID, f, off, n)
		done <- commitResult{err}
	}()
	return done
}

// commitBackstop bounds each wait of these tests on an event that the code
// under test either brings about or, broken, never does.
const commitBackstop = 10 * time.Second

// A stable write's read of what it overwrites runs while its journal sync
// does, so its Commit waits for the longer of the two, not their sum.
func TestCommitReadsWhatItOverwritesDuringItsSync(t *testing.T) {
	seen := make(chan bool)
	u, p := heldSyncUnit(t, onOverwrites(readsSeen(seen)))
	f := committedFile(t, u, "a", 4)
	u.write(t, f, 0, []byte("over"))
	g := armSync(t, p, nil)
	done := commitAsync(t.Context(), u, f, 0, 4)
	select {
	case <-g.entered:
	case <-time.After(commitBackstop):
		t.Fatal("the Commit's sync never began")
	}
	select {
	case over := <-seen:
		if !over {
			t.Errorf("the read during the sync answered %v for an overwrite of committed content, want true", over)
		}
	case <-time.After(commitBackstop):
		t.Error("the Commit's read of what it overwrites did not run while its sync was held")
	}
	g.open()
	if r := <-done; r.err != nil {
		t.Errorf("Commit: %v", r.err)
	}
}

// A read begun with the sync can miss a commit landing during it: write A
// appends, write B overwrites A, both pending, and the read sees nothing
// committed. Once a batch commits A during the sync, B overwrites committed
// content, so the Commit reads again and waits for B's existence commit.
func TestCommitWaitsForAnOverwriteWhoseContentCommittedDuringItsSync(t *testing.T) {
	seen := make(chan bool)
	held := &atomic.Pointer[gate]{}
	u, p := heldSyncUnit(t, onOverwrites(readsSeen(seen)), onCommit(heldCommit(held)))
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("aaaa"))

	// A's batch is held at the store, so A stays in f's entry, claimed.
	cg := newGate(t)
	held.Store(cg)
	committedA := make(chan error, 1)
	go func() { committedA <- u.e.CommitExistence(t.Context(), u.share.ID, f) }()
	select {
	case <-cg.entered:
	case <-time.After(commitBackstop):
		t.Fatal("A's existence commit never reached the store")
	}
	u.write(t, f, 0, []byte("bbbb"))

	sg := armSync(t, p, nil)
	done := commitAsync(t.Context(), u, f, 0, 4)
	select {
	case <-sg.entered:
	case <-time.After(commitBackstop):
		t.Fatal("the Commit's sync never began")
	}
	select {
	case over := <-seen:
		if over {
			t.Fatalf("setup: the read before A committed answered %v, want false", over)
		}
	case <-time.After(commitBackstop):
		t.Fatal("setup: the Commit's read did not run while its sync was held")
	}
	cg.open()
	if err := <-committedA; err != nil {
		t.Fatalf("setup: A's existence commit: %v", err)
	}
	if n := len(u.e.Pending(f)); n != 1 {
		t.Fatalf("setup: %d operations pending after A committed, want B alone", n)
	}
	sg.open()
	if r := <-done; r.err != nil {
		t.Fatalf("Commit: %v", r.err)
	}
	if pending := u.e.Pending(f); len(pending) != 0 {
		t.Errorf("after the Commit B is still pending %+v: its overwrite of A, committed during the sync, was not waited for", pending)
	}
}

// heldCommit holds the store's next existence commit at the gate p holds,
// once one is set; the rest pass.
func heldCommit(p *atomic.Pointer[gate]) commitFn {
	return func(ctx context.Context, next engine.Existence, pe []metadata.PendingExistence, marks *metadata.MarksWrite) (map[entity.FileID]error, error) {
		if g := p.Swap(nil); g != nil {
			close(g.entered)
			select {
			case <-g.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return next.Commit(ctx, pe, marks)
	}
}

// A sync's failure is the Commit's answer, never the failure of the read
// beside it.
func TestCommitAnswersItsSyncsFailureOverItsReads(t *testing.T) {
	read := make(chan struct{})
	var once sync.Once
	failing := func(ctx context.Context, next engine.Existence, s entity.ShareID, f entity.FileID, xs []entity.Extent) (bool, error) {
		once.Do(func() { close(read) })
		return false, errors.New("the store failed")
	}
	u, p := heldSyncUnit(t, onOverwrites(failing))
	f := committedFile(t, u, "a", 4)
	u.write(t, f, 0, []byte("over"))
	g := armSync(t, p, journal.ErrJournalReadOnly)
	done := commitAsync(t.Context(), u, f, 0, 4)
	select {
	case <-read:
	case <-time.After(commitBackstop):
		t.Fatal("setup: the Commit's read did not run while its sync was held")
	}
	g.open()
	r := <-done
	var d *vfserr.Delay
	if !errors.As(r.err, &d) || d.Cause != vfserr.DelayJournal || errors.Is(r.err, vfserr.ErrUnavailable) {
		t.Errorf("a Commit whose sync and read both failed: %v, want the sync's ErrDelay(DelayJournal)", r.err)
	}
}

// heldAroundCommit holds the store's next existence commit at the gate
// before holds, once one is set, then lets it commit and holds its return at
// the gate after holds: the store holds the batch, its settle not yet run.
func heldAroundCommit(before, after *atomic.Pointer[gate]) commitFn {
	return func(ctx context.Context, next engine.Existence, pe []metadata.PendingExistence, marks *metadata.MarksWrite) (map[entity.FileID]error, error) {
		if g := before.Swap(nil); g != nil {
			close(g.entered)
			select {
			case <-g.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		failed, err := next.Commit(ctx, pe, marks)
		if g := after.Swap(nil); g != nil {
			close(g.entered)
			<-g.release
		}
		return failed, err
	}
}

// As above, but A's batch has landed in the store and not yet settled when
// the sync returns: the entry still holds A and no counter moved, so only the
// batch in flight on the file shows the read may be stale.
func TestCommitWaitsForAnOverwriteWhoseContentCommittedButNotSettledDuringItsSync(t *testing.T) {
	seen := make(chan bool, 1)
	before, after := &atomic.Pointer[gate]{}, &atomic.Pointer[gate]{}
	u, p := heldSyncUnit(t, onOverwrites(readsSeen(seen)), onCommit(heldAroundCommit(before, after)))
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("aaaa"))

	held, landed := newGate(t), newGate(t)
	before.Store(held)
	after.Store(landed)
	committedA := make(chan error, 1)
	go func() { committedA <- u.e.CommitExistence(t.Context(), u.share.ID, f) }()
	select {
	case <-held.entered:
	case <-time.After(commitBackstop):
		t.Fatal("A's existence commit never reached the store")
	}
	u.write(t, f, 0, []byte("bbbb"))

	sg := armSync(t, p, nil)
	done := commitAsync(t.Context(), u, f, 0, 4)
	select {
	case <-sg.entered:
	case <-time.After(commitBackstop):
		t.Fatal("the Commit's sync never began")
	}
	select {
	case over := <-seen:
		if over {
			t.Fatalf("setup: the read before A committed answered %v, want false", over)
		}
	case <-time.After(commitBackstop):
		t.Fatal("setup: the Commit's read did not run while its sync was held")
	}
	held.open()
	select {
	case <-landed.entered:
	case <-time.After(commitBackstop):
		t.Fatal("setup: A's existence commit never landed")
	}
	sg.open()
	var r *commitResult
	select {
	case over := <-seen: // read again: it sees A, so the Commit waits for B's batch
		if !over {
			t.Errorf("the read after the sync answered %v with A committed, want true", over)
		}
	case got := <-done:
		r = &got
	case <-time.After(commitBackstop):
		t.Fatal("the Commit neither read again nor returned")
	}
	landed.open()
	if err := <-committedA; err != nil {
		t.Fatalf("setup: A's existence commit: %v", err)
	}
	if r == nil {
		got := <-done
		r = &got
	}
	if r.err != nil {
		t.Fatalf("Commit: %v", r.err)
	}
	if pending := u.e.Pending(f); len(pending) != 0 {
		t.Errorf("after the Commit B is still pending %+v: its overwrite of A, committed but not settled when the sync returned, was not waited for", pending)
	}
}
