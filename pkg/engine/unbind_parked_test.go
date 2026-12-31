package engine_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// A clone waiting for the guard of a truncate that waits for its retry ends
// with ErrStale once an Unbind of its share begins: the Unbind leaves the
// truncate and its guard for the Drop, so the two would wait for each other
// for good. The clone leaves no registration, and the Drop frees the guard.
func TestUnbindEndsACloneWaitingForAParkedTruncate(t *testing.T) {
	x := &refusedRemove{}
	u := cloneUnitWith(t, unitConfig{deps: []func(*engine.Deps){onRemove(x.remove)}})
	x.clock = u.clock
	// The source is another share's, so only the destination's Unbind ends it.
	other := u.bindShare(t, "other", u.share.Namespace)
	src := (&rig{starter: &starter{fs: u.fs}}).fileIn(t, engine.Share{ID: other}, "src")
	if _, err := u.e.Write(t.Context(), other, src, 0, fill(16, 's'), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatal(err)
	}
	f := u.truncatable(t, "f")
	u.conflicted(t, x, f)

	// Below the size the truncate cuts to, so the two do not overlap.
	cloned := make(chan error, 1)
	go func() { cloned <- u.e.Clone(t.Context(), other, src, u.share.ID, f, vfserr.Extent{Len: 2}) }()
	eventually(t, "the clone is registered", func() bool {
		_, d := u.e.Registrations(f)
		return d == 1
	})

	if err := returned(t, "Unbind", u.unbinding(t)); err != nil {
		t.Fatalf("Unbind = %v, want nil", err)
	}

	if err := returned(t, "the clone", cloned); !isStale(err) {
		t.Errorf("the clone the Unbind ended = %v, want ErrStale", err)
	}

	s, _ := u.e.Registrations(src)
	if _, d := u.e.Registrations(f); s != 0 || d != 0 {
		t.Errorf("the ended clone left %d source and %d destination registrations, want none", s, d)
	}

	if u.guarded(f) != 1 {
		t.Error("the parked truncate lost its guard before the Drop")
	}

	if err := u.e.Drop(t.Context(), u.share.ID, u.share.Tag); err != nil {
		t.Fatal(err)
	}

	if u.guarded(f) != 0 {
		t.Error("the truncate's guard is still held after the Drop")
	}
}

// A truncate that failed at the store and that an Unbind then leaves for the
// Drop no longer counts as failing: nothing retries it, so a quiet node does not
// fence, and a write to another share is acknowledged (RFC 8 §11.2).
func TestARemovalAnUnbindParksDoesNotFenceTheNode(t *testing.T) {
	u := newUnit(t, onRemove(func(context.Context, engine.Existence, entity.ShareID, entity.FileID,
		uint64, metadata.RemoveOp, []metadata.PendingOp,
	) error {
		return errInjected
	}))
	f := u.truncatable(t, "f")
	other := u.bindShare(t, "other", u.share.Namespace)
	g := entity.NewFileID()

	if err := u.e.Truncate(t.Context(), u.share.ID, f, 4); err == nil {
		t.Fatal("the truncate the store failed answered nil, want its failure")
	}

	u.until(t, "a retry of the truncate counts as failing", func() bool {
		_, failing := u.e.FenceBusy()
		return failing
	})

	if err := returned(t, "Unbind", u.unbinding(t)); err != nil {
		t.Fatalf("Unbind = %v, want nil", err)
	}

	u.clock.Advance(time.Minute)

	if _, err := u.e.Write(t.Context(), other, g, 0, []byte("x"), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Errorf("a write to another share a minute after the Unbind = %v, want it acknowledged", err)
	}

	if n := u.e.Stats().SelfFences; n != 0 {
		t.Errorf("the node fenced %d times, want 0", n)
	}
}

// A removal's run still at the store when an Unbind begins fails after it: the
// Unbind waits for the run before it takes the removal out of the count.
func TestARemovalFailingDuringAnUnbindDoesNotStayFailing(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	u := newUnit(t, onRemove(func(context.Context, engine.Existence, entity.ShareID, entity.FileID,
		uint64, metadata.RemoveOp, []metadata.PendingOp,
	) error {
		if calls.Add(1) == 2 { // the first retry
			close(entered)
			<-release
		}
		return errInjected
	}))
	f := u.truncatable(t, "f")

	if err := u.e.Truncate(t.Context(), u.share.ID, f, 4); err == nil {
		t.Fatal("the truncate the store failed answered nil, want its failure")
	}

	u.until(t, "the truncate is tried again", func() bool { return calls.Load() == 2 })
	within(t, "the retry is at the store", entered)

	joining := make(chan struct{})
	u.e.OnJoining(func(what string) {
		if what == "a removal batch" {
			close(joining)
		}
	})
	unbound := u.unbinding(t)
	within(t, "the Unbind waits for the retry", joining)
	close(release)

	if err := returned(t, "Unbind", unbound); err != nil {
		t.Fatalf("Unbind = %v, want nil", err)
	}

	if _, failing := u.e.FenceBusy(); failing {
		t.Error("the removal counts as failing after the Unbind, want it left out")
	}
}

// An Unbind takes the removals it parks out of the self-fence's count as it
// begins, not once its waits end: with work of the share still in flight, and
// after a canceled Unbind, a quiet node does not fence on them.
func TestAParkedRemovalDoesNotFenceWhileTheUnbindWaits(t *testing.T) {
	u := newUnit(t, onRemove(func(context.Context, engine.Existence, entity.ShareID, entity.FileID,
		uint64, metadata.RemoveOp, []metadata.PendingOp,
	) error {
		return errInjected
	}))
	f := u.truncatable(t, "f")
	other := u.bindShare(t, "other", u.share.Namespace)

	if err := u.e.Truncate(t.Context(), u.share.ID, f, 4); err == nil {
		t.Fatal("the truncate the store failed answered nil, want its failure")
	}

	u.until(t, "a retry of the truncate counts as failing", func() bool {
		_, failing := u.e.FenceBusy()
		return failing
	})

	leave, err := u.e.EnterForTest(u.share.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer leave()

	ctx, cancel := context.WithCancel(t.Context())
	u.e.OnJoining(func(string) { cancel() })

	if err := u.e.Unbind(ctx, u.share.ID, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("the Unbind canceled in its wait = %v, want its context's error", err)
	}

	u.clock.Advance(time.Minute)

	if _, err := u.e.Write(t.Context(), other, entity.NewFileID(), 0, []byte("x"), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Errorf("a write to another share a minute after the canceled Unbind = %v, want it acknowledged", err)
	}
}

// A removal's run at the store as an Unbind begins fails while the Unbind still
// waits for other work: the run takes the removal out of the count as it ends.
func TestARunFailingWhileTheUnbindWaitsDoesNotStayFailing(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	u := newUnit(t, onRemove(func(context.Context, engine.Existence, entity.ShareID, entity.FileID,
		uint64, metadata.RemoveOp, []metadata.PendingOp,
	) error {
		if calls.Add(1) == 2 { // the first retry
			close(entered)
			<-release
		}
		return errInjected
	}))
	f := u.truncatable(t, "f")

	if err := u.e.Truncate(t.Context(), u.share.ID, f, 4); err == nil {
		t.Fatal("the truncate the store failed answered nil, want its failure")
	}

	u.until(t, "the truncate is tried again", func() bool { return calls.Load() == 2 })
	within(t, "the retry is at the store", entered)

	leave, err := u.e.EnterForTest(u.share.ID)
	if err != nil {
		t.Fatal(err)
	}

	joining := make(chan struct{})
	u.e.OnJoining(func(what string) {
		if what == "work in flight" {
			close(joining)
		}
	})
	unbound := u.unbinding(t)
	within(t, "the Unbind waits for the work in flight", joining)
	close(release)

	if err := u.e.JoinRemovals(t.Context(), u.share.ID); err != nil {
		t.Fatal(err)
	}

	eventually(t, "the removal leaves the count while the Unbind waits", func() bool {
		_, failing := u.e.FenceBusy()
		return !failing
	})

	leave()

	if err := returned(t, "Unbind", unbound); err != nil {
		t.Errorf("Unbind = %v, want nil", err)
	}
}

// A truncate in flight as an Unbind begins, refused for good by a store that then
// fails the commit of the file's earlier writes, leaves that commit to the Drop:
// it does not count as failing while the Unbind waits for other work.
func TestACallFailingWhileTheUnbindWaitsDoesNotStayFailing(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var down atomic.Bool
	u := newUnit(t, func(d *engine.Deps) { d.Existence = storeDown{d.Existence, &down, new(atomic.Int64)} },
		onRemove(func(context.Context, engine.Existence, entity.ShareID, entity.FileID,
			uint64, metadata.RemoveOp, []metadata.PendingOp,
		) error {
			close(entered)
			<-release
			return merrs.NewInvalidArgumentError("injected: the removal refused")
		}))
	f := u.truncatable(t, "f")
	u.write(t, f, 0, fill(16, 'b'))

	truncated := make(chan error, 1)
	go func() { truncated <- u.e.Truncate(t.Context(), u.share.ID, f, 4) }()
	within(t, "the truncate is at the store", entered)

	leave, err := u.e.EnterForTest(u.share.ID)
	if err != nil {
		t.Fatal(err)
	}

	joining := make(chan struct{})
	u.e.OnJoining(func(what string) {
		if what == "work in flight" {
			close(joining)
		}
	})
	unbound := u.unbinding(t)
	within(t, "the Unbind waits for the work in flight", joining)
	down.Store(true)
	close(release)

	if err := returned(t, "the truncate", truncated); err == nil {
		t.Error("the truncate the store refused answered nil, want its refusal")
	}

	if _, failing := u.e.FenceBusy(); failing {
		t.Error("the commit left to the Drop counts as failing while the Unbind waits, want it left out")
	}

	leave()

	if err := returned(t, "Unbind", unbound); err != nil {
		t.Errorf("Unbind = %v, want nil", err)
	}
}

// A clone an Unbind waits for is still tried, so its failure at the store keeps
// counting: the node fences while the store refuses every write.
func TestACloneFailingWhileTheUnbindWaitsStillCounts(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	u := clonedUnit(t, onClone(func(ctx context.Context, next engine.Existence, op metadata.CloneOp, p []metadata.PendingOp) error {
		if down.Load() {
			return errInjected
		}
		return next.Clone(ctx, op, p)
	}))
	src := u.committedFile(t, "src", fill(16, 's'))
	dst := u.create(t, "dst")
	cloned := u.startClone(context.Background(), src, dst, vfserr.Extent{Len: 16})
	u.until(t, "the clone counts as failing", func() bool {
		_, failing := u.e.FenceBusy()
		return failing && u.e.RemovalStalled(dst)
	})

	ctx, cancel := context.WithCancel(t.Context())
	u.e.OnJoining(func(string) { cancel() })

	if err := u.e.Unbind(ctx, u.share.ID, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("the Unbind canceled in its wait = %v, want its context's error", err)
	}

	if _, failing := u.e.FenceBusy(); !failing {
		t.Error("the clone still tried counts as failing no more, want it counted")
	}

	down.Store(false)

	if err := u.answered(t, "the clone", cloned); err != nil {
		t.Errorf("the clone on the healed store = %v, want nil", err)
	}
}

// storeDown is the store with every write transaction of the engine failing
// while down is set.
type storeDown struct {
	engine.Existence
	down   *atomic.Bool
	probes *atomic.Int64 // the Probes that failed
}

func (x storeDown) Commit(ctx context.Context, p []metadata.PendingExistence, m *metadata.MarksWrite) (map[entity.FileID]error, error) {
	if x.down.Load() {
		return nil, errInjected
	}
	return x.Existence.Commit(ctx, p, m)
}

func (x storeDown) Remove(ctx context.Context, s entity.ShareID, f entity.FileID, epoch uint64,
	op metadata.RemoveOp, p []metadata.PendingOp, m *metadata.MarksWrite,
) error {
	if x.down.Load() {
		return errInjected
	}
	return x.Existence.Remove(ctx, s, f, epoch, op, p, m)
}

func (x storeDown) Probe(ctx context.Context, j [16]byte) error {
	if x.down.Load() {
		x.probes.Add(1)
		return errInjected
	}
	return x.Existence.Probe(ctx, j)
}

// The probe a parked removal made while the marks could not be written stops
// counting with it, so nothing is failing once the store answers again.
func TestAProbeAnUnbindParksDoesNotStayFailing(t *testing.T) {
	var down atomic.Bool
	var probes atomic.Int64
	u := newUnit(t, func(d *engine.Deps) { d.Existence = storeDown{d.Existence, &down, &probes} })
	f := u.truncatable(t, "f")

	down.Store(true)
	u.write(t, f, 0, fill(16, 'b'))

	if err := u.e.Truncate(t.Context(), u.share.ID, f, 4); err == nil {
		t.Fatal("the truncate the store failed answered nil, want its failure")
	}

	first := probes.Load() // the call's own, which counts for no retry
	u.until(t, "a retry of the truncate probes the store", func() bool { return probes.Load() > first })

	if err := returned(t, "Unbind", u.unbinding(t)); err != nil {
		t.Fatalf("Unbind = %v, want nil", err)
	}

	down.Store(false)
	u.until(t, "nothing counts as failing on the healed store", func() bool {
		_, failing := u.e.FenceBusy()
		return !failing
	})
}

// A Close commits a file it asked for with no wait on the file's age, though a
// commit of an earlier version of the file is answered after the Close asked: that
// answer ends its own ask, not the Close's. The clock never moves.
func TestACommitAnsweredDuringCloseLeavesTheClosesAsk(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	enter, open := sync.OnceFunc(func() { close(entered) }), sync.OnceFunc(func() { close(release) })

	var held entity.FileID

	u := newUnit(t, onCommit(func(ctx context.Context, next engine.Existence, p []metadata.PendingExistence,
		marks *metadata.MarksWrite,
	) (map[entity.FileID]error, error) {
		for _, e := range p {
			if e.File == held {
				enter()
				<-release
			}
		}

		return next.Commit(ctx, p, marks)
	}))
	t.Cleanup(open)

	held = u.create(t, "held")
	f := u.truncatable(t, "f")
	earlier := u.j.NextVersion() // above every version of f committed, below the write to come

	u.write(t, held, 0, []byte("x"))

	ctx, cancel := context.WithCancel(t.Context())
	committed := make(chan error, 1)
	go func() { committed <- u.e.CommitExistence(ctx, u.share.ID, held) }()

	within(t, "the batch before the Close's is in its commit", entered)
	cancel() // the call ends, so the Close does not wait for it; its batch goes on

	if err := returned(t, "the held commit's call", committed); !errors.Is(err, context.Canceled) {
		t.Fatalf("the held commit's call = %v, want its context's error", err)
	}

	u.write(t, f, 0, []byte("y"))

	commitThrough, err := u.e.EnteredCommitThrough(u.share.ID)
	if err != nil {
		t.Fatal(err)
	}

	closed := make(chan error, 1)
	go func() { closed <- u.e.Close(context.Background()) }()

	eventually(t, "the Close asks for the file", func() bool { return u.e.DueNow(u.rec, f) })

	if err := commitThrough(t.Context(), f, earlier); err != nil {
		t.Fatalf("a commit of what the store already holds = %v, want nil", err)
	}

	if !u.e.DueNow(u.rec, f) {
		t.Error("the answered commit took back the Close's ask")
	}

	open()

	if err := returned(t, "the Close", closed); err != nil {
		t.Errorf("Close = %v, want nil", err)
	}
}
