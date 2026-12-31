package engine_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// parkedUnit is a unit with a truncate of f to 4 bytes the store refuses, so only
// a retry frees f's guard, and none runs once the share is unbound.
type parkedUnit struct {
	*unit
	x     *refusedRemove
	f     entity.FileID
	other entity.ShareID // a second share, which stays bound
}

func newParkedUnit(t *testing.T) *parkedUnit {
	t.Helper()

	x := &refusedRemove{}
	u := clonedUnit(t, onRemove(x.remove))
	x.clock = u.clock

	p := &parkedUnit{
		unit:  u,
		x:     x,
		f:     u.truncatable(t, "parked"),
		other: u.bindShare(t, "other", u.share.Namespace),
	}

	u.write(t, p.f, 0, fill(4, 'b')) // pending below the truncate, as a commit of f waits for
	u.conflicted(t, x, p.f)
	eventually(t, "the truncate waits for its retry", func() bool {
		return u.removalWork(t).Backoff == 1
	})

	return p
}

// calling runs call on a goroutine, under a context with no deadline that ends
// with the test, so a call that hangs ends before the engine's close.
func calling(t *testing.T, call func(ctx context.Context) error) <-chan error {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	return errorOf(func() error {
		return call(ctx)
	})
}

// inside waits until n calls and clones are in share s's gate.
func (u *unit) inside(t *testing.T, s entity.ShareID, n int64) {
	t.Helper()
	eventually(t, "the call is inside the share's gate", func() bool {
		return u.e.InFlightForTest(s) == n
	})
}

// wantUnregistered fails the test if a clone is still registered on a file.
func (u *unit) wantUnregistered(t *testing.T, files ...entity.FileID) {
	t.Helper()

	for i, f := range files {
		if src, dst := u.e.Registrations(f); src+dst != 0 {
			t.Errorf(
				"file %d holds %d source and %d destination registrations, want none",
				i,
				src,
				dst,
			)
		}
	}
}

// Each call that waits for the guard of a parked truncate ends when its share
// is unbound, with the clock still: it answers ErrStale and changed nothing,
// so Unbind returns, the truncate still parked, and Drop frees it.
func TestUnbindEndsTheCallsBehindAParkedRemoval(t *testing.T) {
	type call = func(ctx context.Context, p *parkedUnit, file entity.FileID) error

	clone := func(ontoParked bool, n int64) call {
		return func(ctx context.Context, p *parkedUnit, file entity.FileID) error {
			src, dst := p.f, file
			if ontoParked {
				src, dst = file, p.f
			}

			return p.e.Clone(ctx, p.share.ID, src, p.share.ID, dst, vfserr.Extent{Len: n})
		}
	}

	for _, tc := range []struct {
		name string
		// inside is what the call holds in the gate while it waits: a clone
		// enters it once per share, and again to run.
		inside int64
		call   call
	}{
		{
			name:   "a clone onto it, over the cut",
			inside: 2,
			call:   clone(true, 16),
		},
		{
			name:   "a clone from it, below the cut",
			inside: 4,
			call:   clone(false, 4),
		},
		{
			name:   "a clone from it, over the cut",
			inside: 2,
			call:   clone(false, 16),
		},
		{
			name:   "a truncate",
			inside: 1,
			call: func(ctx context.Context, p *parkedUnit, _ entity.FileID) error {
				return p.e.Truncate(ctx, p.share.ID, p.f, 2)
			},
		},
		{
			name:   "a deallocate",
			inside: 1,
			call: func(ctx context.Context, p *parkedUnit, _ entity.FileID) error {
				return p.e.Deallocate(ctx, p.share.ID, p.f, 0, 4)
			},
		},
		{
			name:   "a release",
			inside: 1,
			call: func(ctx context.Context, p *parkedUnit, _ entity.FileID) error {
				retry, err := p.e.Delete(ctx, p.share.ID, p.f)
				if retry != nil {
					return errors.New("the release is pending")
				}

				return err
			},
		},
		{
			name:   "a commit",
			inside: 1,
			call: func(ctx context.Context, p *parkedUnit, _ entity.FileID) error {
				_, _, err := p.e.Commit(ctx, p.share.ID, p.f, 0, 4)

				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newParkedUnit(t)
			file := p.truncatable(t, "file")

			answer := calling(t, func(ctx context.Context) error {
				return tc.call(ctx, p, file)
			})
			p.inside(t, p.share.ID, tc.inside)
			p.wantParkedAcrossUnbind(t, answer)
			p.wantUnregistered(t, p.f, file)
		})
	}

	t.Run("an offload capture", func(t *testing.T) {
		p := newParkedUnit(t)
		_, pass := passOver(t, p.unit, p.f)

		answer := calling(t, func(ctx context.Context) error {
			_, unlock, err := pass.Capture(ctx, []entity.FileID{p.f})
			if err == nil {
				unlock()
			}

			return err
		})
		p.inside(t, p.share.ID, 1)
		p.wantParkedAcrossUnbind(t, answer)
	})
}

// wantParkedAcrossUnbind unbinds the share while a call, answering answer,
// waits behind the parked truncate.
func (p *parkedUnit) wantParkedAcrossUnbind(t *testing.T, answer <-chan error) {
	t.Helper()

	pending, refusals := p.e.Pending(p.f), len(p.x.times())

	if err := within(t, "Unbind", p.unbinding(t)); err != nil {
		t.Fatalf("Unbind = %v, want nil", err)
	}

	if err := within(t, "the waiting call", answer); !isStale(err) {
		t.Errorf("the waiting call = %v, want exactly ErrStale", err)
	}

	if got := p.e.Pending(p.f); !slices.Equal(got, pending) {
		t.Errorf("the file's pending operations are %v, want them as before, %v", got, pending)
	}

	if got := len(p.cloneMarkers(p.f)); got != 0 {
		t.Errorf("the journal holds %d clone markers, want none", got)
	}

	if got := len(p.x.times()); got != refusals {
		t.Errorf("the store was asked for %d removals more, want none", got-refusals)
	}

	if p.guarded(p.f) != 1 {
		t.Error("the parked truncate lost its guard before the Drop")
	}

	p.wantSlots(t, "the truncate is parked", 1)

	if err := p.e.Drop(t.Context(), p.share.ID, p.share.Tag); err != nil {
		t.Fatal(err)
	}

	if p.guarded(p.f) != 0 {
		t.Error("the truncate's guard is still held after the Drop")
	}

	p.wantSlots(t, "the share is dropped", 0)
}

// sourceIn creates a file in share s holding 16 committed bytes.
func (u *unit) sourceIn(t *testing.T, s entity.ShareID) entity.FileID {
	t.Helper()

	f := fileIn(t, u.fs, s, "source")

	_, err := u.e.Write(t.Context(), s, f, 0, fill(16, 's'), engine.WriteOpts{Done: func() {}})
	if err != nil {
		t.Fatal(err)
	}

	if err := u.e.CommitExistence(t.Context(), s, f); err != nil {
		t.Fatal(err)
	}

	return f
}

// A clone between two shares ends each wait of its first steps when either
// share is unbound, the other one's work being what it waits for: it answers
// ErrStale, lets go of both files, and the share still bound serves.
func TestUnbindOfEitherShareEndsAClonesFirstWaits(t *testing.T) {
	// across starts a clone of n bytes and unbinds share gone.
	across := func(
		t *testing.T, u *unit, srcShare entity.ShareID, src entity.FileID,
		dstShare entity.ShareID, dst entity.FileID, n int64, gone entity.ShareID, reached func(),
	) {
		t.Helper()

		stays := srcShare
		if gone == srcShare {
			stays = dstShare
		}

		answer := calling(t, func(ctx context.Context) error {
			return u.e.Clone(ctx, srcShare, src, dstShare, dst, vfserr.Extent{Len: n})
		})

		reached()

		unbound := errorOf(func() error {
			return u.e.Unbind(t.Context(), gone, false)
		})
		if err := within(t, "Unbind", unbound); err != nil {
			t.Fatalf("Unbind = %v, want nil", err)
		}

		if err := within(t, "the clone", answer); !isStale(err) {
			t.Errorf("the clone = %v, want exactly ErrStale", err)
		}

		u.wantUnregistered(t, src, dst)

		// The clone answers first, then leaves the gates one after the other.
		eventually(t, "the clone left the other share's gate", func() bool {
			return u.e.InFlightForTest(stays) == 0
		})

		_, err := u.e.Write(
			t.Context(),
			stays,
			entity.NewFileID(),
			0,
			[]byte("x"),
			engine.WriteOpts{Done: func() {}},
		)
		if err != nil {
			t.Errorf("a write to the other share = %v, want nil", err)
		}
	}

	t.Run("its registration on the destination", func(t *testing.T) {
		p := newParkedUnit(t)
		src := p.sourceIn(t, p.other)

		across(t, p.unit, p.other, src, p.share.ID, p.f, 16, p.other, func() {
			p.inside(t, p.other, 1)
		})
	})

	t.Run("its registration on the source", func(t *testing.T) {
		p := newParkedUnit(t)

		across(t, p.unit, p.share.ID, p.f, p.other, entity.NewFileID(), 16, p.other, func() {
			p.inside(t, p.other, 1)
		})
	})

	t.Run("the commit of the source", func(t *testing.T) {
		p := newParkedUnit(t)

		across(t, p.unit, p.share.ID, p.f, p.other, entity.NewFileID(), 4, p.other, func() {
			p.inside(t, p.other, 2)
		})
	})

	t.Run("the destination's guard", func(t *testing.T) {
		p := newParkedUnit(t)
		src := p.sourceIn(t, p.other)

		across(t, p.unit, p.other, src, p.share.ID, p.f, 4, p.other, func() {
			p.inside(t, p.other, 2)
		})
	})

	t.Run("a removal run of the destination", func(t *testing.T) {
		entered := make(chan struct{})
		enter := sync.OnceFunc(func() {
			close(entered)
		})
		u := newUnit(t, onResume(func(
			ctx context.Context, _ heldResume, _ entity.ShareID, _ entity.FileID,
		) (bool, error) {
			enter()
			<-ctx.Done()

			return false, ctx.Err()
		}))
		other := u.bindShare(t, "other", u.share.Namespace)
		src, dst := u.sourceIn(t, other), u.truncatable(t, "dst")

		u.cut(t, dst, 4)
		within(t, "the destination's phase 2 run began", entered)

		waiting := make(chan struct{}, 1)

		u.e.OnJoining(func(string) {
			select {
			case waiting <- struct{}{}:
			default:
			}
		})

		across(t, u, other, src, u.share.ID, dst, 16, other, func() {
			within(t, "the clone began its wait for the destination's removals", waiting)
		})
	})
}

// A clone waiting for a removal run of its destination answers as that share is
// unbound, not once the run, which the unbind does wait for, has ended.
func TestUnbindOfTheDestinationsShareEndsAClonesWaitForARun(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	enter := sync.OnceFunc(func() {
		close(entered)
	})
	free := sync.OnceFunc(func() {
		close(release)
	})
	u := newUnit(t, onResume(func(
		ctx context.Context, _ heldResume, _ entity.ShareID, _ entity.FileID,
	) (bool, error) {
		enter()

		select {
		case <-release:
			return false, errors.New("an injected phase 2 failure")
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}))
	t.Cleanup(free)

	other := u.bindShare(t, "other", u.share.Namespace)
	src := u.sourceIn(t, other)
	dst := u.truncatable(t, "dst")

	u.cut(t, dst, 4)
	within(t, "the destination's phase 2 run began", entered)

	waiting := make(chan struct{}, 1)

	u.e.OnJoining(func(string) {
		select {
		case waiting <- struct{}{}:
		default:
		}
	})

	answer := calling(t, func(ctx context.Context) error {
		return u.e.Clone(ctx, other, src, u.share.ID, dst, vfserr.Extent{Len: 16})
	})
	within(t, "the clone began its wait for the destination's removals", waiting)

	unbound := u.unbinding(t)

	if err := within(t, "the clone, the run still held", answer); !isStale(err) {
		t.Errorf("the clone = %v, want exactly ErrStale", err)
	}

	if got := len(u.cloneMarkers(dst)); got != 0 {
		t.Errorf("the journal holds %d clone markers, want 0", got)
	}

	free()

	if err := within(t, "Unbind", unbound); err != nil {
		t.Errorf("Unbind = %v, want nil", err)
	}

	u.wantUnregistered(t, src, dst)
}

// A clone waiting for its destination's journal to raise its version limit
// ends that wait when its source's share is unbound, with the answer the wait
// already gives when the destination's is: retry later.
func TestUnbindOfTheSourcesShareEndsAClonesWaitForARaise(t *testing.T) {
	var (
		src   entity.FileID
		other engine.Share
	)

	s, _ := atLimit(t, func(s *starter) {
		src = createFile(t, s, "src")

		// Of the source's namespace, as a clone needs.
		other = enginetest.AddShare(t, s.fs.Store, "other", 1<<30)
		other.Namespace = s.one.Namespace

		if err := s.e.Bind(t.Context(), other); err != nil {
			t.Fatal(err)
		}

		_, err := s.e.Write(t.Context(), s.one.ID, src, 0, []byte("abcd"),
			engine.WriteOpts{Done: func() {}})
		if err != nil {
			t.Fatal(err)
		}
	})

	// The fake refuses a reservation by the version limit only when told to.
	if err := s.j.Refuse(enginetest.CallReserve, refusalErr(journal.LimitVersion)); err != nil {
		t.Fatal(err)
	}

	dst := entity.NewFileID()
	ctx, cancel := context.WithCancel(t.Context())

	defer cancel()

	w := startCall(t, s, func() error {
		return s.e.Clone(ctx, s.one.ID, src, other.ID, dst, vfserr.Extent{Len: 4})
	})

	w.mustPark(t)

	unbound := errorOf(func() error {
		return s.e.Unbind(t.Context(), s.one.ID, false)
	})
	if err := within(t, "Unbind", unbound); err != nil {
		t.Fatalf("Unbind = %v, want nil", err)
	}

	if err := within(t, "the clone", w.done); !isDelay(err, vfserr.DelayCommit) {
		t.Errorf("the clone = %v, want ErrDelay(DelayCommit)", err)
	}

	if a, b := s.e.Registrations(src); a+b != 0 {
		t.Errorf("the source holds %d registrations, want none", a+b)
	}
}

// A clone whose destination's guard is freed as the share is unbound either
// finishes or changes nothing, and gives the guard back in both cases: once the
// share is dropped nothing holds it.
func TestAGuardFreedAsTheShareIsUnboundIsNotLeftHeld(t *testing.T) {
	const rounds = 20 // the two wake the clone in either order

	for i := range rounds {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			p := newParkedUnit(t)
			src := p.truncatable(t, "src")

			answer := calling(t, func(ctx context.Context) error {
				return p.e.Clone(ctx, p.share.ID, src, p.share.ID, p.f, vfserr.Extent{Len: 4})
			})
			p.inside(t, p.share.ID, 4)
			p.x.refuse(false)

			start := make(chan struct{})
			freed := errorOf(func() error {
				<-start
				p.clock.Advance(time.Minute)

				return nil
			})
			unbound := errorOf(func() error {
				<-start

				return p.e.Unbind(t.Context(), p.share.ID, false)
			})

			close(start)

			if err := within(t, "the clock moved", freed); err != nil {
				t.Fatal(err)
			}

			// A clone past its journal step may end at a retry, which the clock starts.
			if err := p.answered(t, "Unbind", unbound); err != nil {
				t.Fatalf("Unbind = %v, want nil", err)
			}

			want := 0

			switch err := within(t, "the clone", answer); {
			case err == nil:
				want = 1
			case !isStale(err):
				t.Fatalf("the clone = %v, want nil or exactly ErrStale", err)
			}

			if got := len(p.cloneMarkers(p.f)); got != want {
				t.Fatalf(
					"the journal holds %d clone markers, want %d for the clone's answer",
					got,
					want,
				)
			}

			if err := p.e.Drop(t.Context(), p.share.ID, p.share.Tag); err != nil {
				t.Fatal(err)
			}

			if p.guarded(p.f) != 0 {
				t.Fatal("the destination's guard is still held after the Drop")
			}

			p.wantUnregistered(t, src, p.f)
		})
	}
}

// A removal that took its file's guard and waits for a batch in flight gives the
// guard back when its share is unbound, or the source's share of a clone, and
// answers ErrStale.
func TestUnbindEndsARemovalsWaitForABatch(t *testing.T) {
	t.Run("a truncate", func(t *testing.T) {
		u, jh := newHookedUnit(t)

		u.wantBatchWaitEnded(t, jh, u.share.ID, func(ctx context.Context, f entity.FileID) error {
			return u.e.Truncate(ctx, u.share.ID, f, 4)
		})
	})

	t.Run("a clone, its source's share unbound", func(t *testing.T) {
		u, jh := newHookedUnit(t)
		other := u.bindShare(t, "other", u.share.Namespace)
		src := u.sourceIn(t, other)

		u.wantBatchWaitEnded(t, jh, other, func(ctx context.Context, f entity.FileID) error {
			return u.e.Clone(ctx, other, src, u.share.ID, f, vfserr.Extent{Len: 16})
		})
	})
}

// wantBatchWaitEnded runs remove on a file of the unit's share whose batch is
// held in its sync, and fails the test unless the unbind of share gone ends its
// wait for that batch, the guard given back.
func (u *unit) wantBatchWaitEnded(
	t *testing.T,
	jh *hookedHandle,
	gone entity.ShareID,
	remove func(ctx context.Context, f entity.FileID) error,
) {
	t.Helper()

	f := u.create(t, "f")
	u.write(t, f, 0, fill(16, 'a'))

	held, release := make(chan struct{}), make(chan struct{})

	var once atomic.Bool

	jh.sync.set(func([]journal.FileID) {
		if once.CompareAndSwap(false, true) {
			close(held)
			<-release
		}
	})

	free := sync.OnceFunc(func() {
		close(release)
	})
	t.Cleanup(free)

	committed := calling(t, func(ctx context.Context) error {
		return u.e.CommitAll(ctx, u.rec)
	})
	within(t, "the batch began", held)

	answer := calling(t, func(ctx context.Context) error {
		return remove(ctx, f)
	})
	eventually(t, "the removal holds the guard", func() bool {
		return u.guarded(f) == 1
	})

	unbound := errorOf(func() error {
		return u.e.Unbind(t.Context(), gone, false)
	})
	if err := within(t, "Unbind", unbound); err != nil {
		t.Fatalf("Unbind = %v, want nil", err)
	}

	if err := within(t, "the removal", answer); !isStale(err) {
		t.Errorf("the removal = %v, want exactly ErrStale", err)
	}

	if u.guarded(f) != 0 {
		t.Error("the refused removal left its file's guard held")
	}

	u.wantSlots(t, "the removal is refused", 0)
	free()

	if err := within(t, "the batch", committed); err != nil {
		t.Errorf("the commit of the file's write = %v, want nil", err)
	}
}

// A call that joined a clone waiting behind parked work is answered as the
// clone is when the share is unbound.
func TestUnbindAnswersTheCallThatJoinedAWaitingClone(t *testing.T) {
	p := newParkedUnit(t)
	src := p.truncatable(t, "src")
	run := func(ctx context.Context) error {
		return p.e.Clone(ctx, p.share.ID, src, p.share.ID, p.f, vfserr.Extent{Len: 4})
	}

	first := calling(t, run)
	p.inside(t, p.share.ID, 4)

	var retry <-chan error

	// The clone is joined once its first step is done, and answers DelayClone
	// until then.
	eventually(t, "the retry joined the clone", func() bool {
		joined := make(chan struct{})

		retry = calling(t, func(ctx context.Context) error {
			return run(engine.WithAdmitted(ctx, func() error {
				close(joined)

				return nil
			}))
		})

		select {
		case <-joined:
			return true
		case err := <-retry:
			if !isDelay(err, vfserr.DelayClone) {
				t.Fatalf("the retry = %v, want it to join or DelayClone", err)
			}

			return false
		}
	})

	if err := within(t, "Unbind", p.unbinding(t)); err != nil {
		t.Fatalf("Unbind = %v, want nil", err)
	}

	for what, answer := range map[string]<-chan error{
		"the clone":       first,
		"the joined call": retry,
	} {
		if err := within(t, what, answer); !isStale(err) {
			t.Errorf("%s = %v, want exactly ErrStale", what, err)
		}
	}
}

// A guard taken once a commit has asked for its batch, having found none, does
// not hang the commit: the batch skips the file, the commit then waits for the
// guard, and an unbind of the share ends that wait. A commit of the existence
// enters no gate, so the unbind ends its wait without waiting for it.
func TestUnbindEndsACommitWhoseFileWasGuardedAfterItAsked(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(ctx context.Context, u *unit, f entity.FileID) error
	}{
		{
			name: "a commit",
			call: func(ctx context.Context, u *unit, f entity.FileID) error {
				_, _, err := u.e.Commit(ctx, u.share.ID, f, 0, 16)

				return err
			},
		},
		{
			name: "a commit of its existence",
			call: func(ctx context.Context, u *unit, f entity.FileID) error {
				return u.e.CommitExistence(ctx, u.share.ID, f)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUnit(t)
			f := u.truncatable(t, "f")
			u.idle(t)

			hold := make(chan struct{})
			free := sync.OnceFunc(func() {
				close(hold)
			})
			t.Cleanup(free)
			u.e.OnLoop(func() {
				<-hold
			})

			u.write(t, f, 0, fill(16, 'b')) // over committed bytes, which a commit waits for

			answer := calling(t, func(ctx context.Context) error {
				return tc.call(ctx, u, f)
			})
			eventually(t, "the commit asked for its batch", func() bool {
				return u.e.DueNow(u.rec, f)
			})
			u.e.HoldGuard(f)
			free()

			if err := within(t, "Unbind", u.unbinding(t)); err != nil {
				t.Fatalf("Unbind = %v, want nil", err)
			}

			if err := within(t, "the commit", answer); !isStale(err) {
				t.Errorf("the commit = %v, want exactly ErrStale", err)
			}

			if got := len(u.e.Pending(f)); got != 1 {
				t.Errorf("the file holds %d pending operations, want its write", got)
			}
		})
	}
}

// A removal that waited for another's guard holds the file's guard itself while
// its own phase 1 runs, so a third cannot start beside it.
func TestARemovalThatWaitedForTheGuardHoldsIt(t *testing.T) {
	hold := make(chan struct{})
	free := sync.OnceFunc(func() {
		close(hold)
	})

	var u *unit

	held := make(chan bool, 2)
	u = newUnit(t, onRemove(func(
		ctx context.Context, next engine.Existence, s entity.ShareID, f entity.FileID,
		epoch uint64, op metadata.RemoveOp, pending []metadata.PendingOp,
	) error {
		held <- u.e.GuardHeld(f)

		<-hold

		return next.Remove(ctx, s, f, epoch, op, pending, nil)
	}))
	t.Cleanup(free)

	f := u.truncatable(t, "f")
	truncate := func(size int64) <-chan error {
		return calling(t, func(ctx context.Context) error {
			return u.e.Truncate(ctx, u.share.ID, f, size)
		})
	}

	first := truncate(8)

	if !within(t, "the first truncate's phase 1", held) {
		t.Error("the first truncate does not hold the guard")
	}

	second := truncate(4)

	u.inside(t, u.share.ID, 2)
	eventually(t, "the second truncate has its slot", func() bool {
		return u.e.SlotsInUse() == 2
	})
	free()

	if err := within(t, "the first truncate", first); err != nil {
		t.Errorf("the first truncate = %v, want nil", err)
	}

	if !within(t, "the second truncate's phase 1", held) {
		t.Error("the truncate that waited does not hold the guard")
	}

	if err := within(t, "the second truncate", second); err != nil {
		t.Errorf("the second truncate = %v, want nil", err)
	}

	if u.e.GuardHeld(f) {
		t.Error("the file is guarded with both truncates done")
	}
}

// A Close that begins while an Unbind waits for a call, with a truncate parked,
// ends the Unbind's wait and the parked work: the truncate is never tried again
// and stays unsettled in the journal, for the next start.
func TestCloseEndsAnUnbindWithParkedWork(t *testing.T) {
	p := newParkedUnit(t)
	pending, refusals := p.e.Pending(p.f), len(p.x.times())

	leave, err := p.e.EnterForTest(p.share.ID)
	if err != nil {
		t.Fatal(err)
	}

	waiting := joinOf(p.e, "work in flight")
	unbound := calling(t, func(ctx context.Context) error {
		return p.e.Unbind(ctx, p.share.ID, false)
	})

	reached(t, waiting, unbound)

	closed := closing(p.e, t.Context())

	if err := within(t, "Unbind", unbound); !errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("Unbind once Close began = %v, want ErrUnavailable", err)
	}

	leave()

	if err := within(t, "Close", closed); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}

	if got := len(p.x.times()); got != refusals {
		t.Errorf("the store was asked for %d removals more, want none", got-refusals)
	}

	p.wantSlots(t, "the engine is closed", 0)

	cut := pending[len(pending)-1].Version
	if got := p.j.Settled(journal.NewFileID(p.f)); got.Compare(cut) >= 0 {
		t.Errorf("the journal is settled through %v, want below the truncate's %v", got, cut)
	}
}

// A Drop right after an Unbind its context cut, a clone still in its phase 1,
// is refused and takes nothing from the clone: once it is done, a second Unbind
// returns and the Drop goes through.
func TestADropBeforeACloneFinishedIsRefused(t *testing.T) {
	h := newHeldPhase1(t)
	u := clonedUnit(t, onClone(h.clone))
	u.e.SetConflictBound(time.Minute) // the held phase 1 outlasts no bound

	src, dst := u.committedFile(t, "src", fill(mib, 's')), u.create(t, "dst")
	u.startCloneHeld(t, h, src, u.share.ID, dst)

	cut, cancel := context.WithCancel(t.Context())
	cancel()

	if err := u.e.Unbind(cut, u.share.ID, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("Unbind with a clone running = %v, want context.Canceled", err)
	}

	if err := u.e.Drop(t.Context(), u.share.ID, u.share.Tag); !errors.Is(err, vfserr.ErrInvalid) {
		t.Errorf("Drop with a clone running = %v, want ErrInvalid", err)
	}

	if s, _ := u.e.Registrations(src); s != 1 || u.guarded(dst) != 1 {
		t.Errorf("the refused Drop left %d source registrations and %d guards, want 1 and 1",
			s, u.guarded(dst))
	}

	h.let()

	if err := u.answered(t, "the second Unbind", u.unbinding(t)); err != nil {
		t.Fatalf("the second Unbind = %v, want nil", err)
	}

	if _, ok := u.cloneRecord(t, src, dst); ok {
		t.Error("the clone's open record is still in the store: its phase 2 had not run")
	}

	if err := u.e.Drop(t.Context(), u.share.ID, u.share.Tag); err != nil {
		t.Fatalf("Drop = %v, want nil", err)
	}

	u.wantUnregistered(t, src, dst)

	if u.guarded(dst) != 0 {
		t.Error("the destination's guard is still held after the Drop")
	}
}

// A release behind a clone that an unbind ends early gets one answer: retry
// later while its own share serves, else ErrUnavailable from its share's Drop.
func TestAReleaseBehindACloneAnUnbindEndedIsAnswered(t *testing.T) {
	// behind clones src onto the parked file and releases src behind the clone.
	behind := func(
		t *testing.T, p *parkedUnit, s entity.ShareID, src entity.FileID,
	) <-chan error {
		t.Helper()

		clone := calling(t, func(ctx context.Context) error {
			return p.e.Clone(ctx, s, src, p.share.ID, p.f, vfserr.Extent{Len: 4})
		})
		eventually(t, "the clone holds its source", func() bool {
			n, _ := p.e.Registrations(src)

			return n == 1
		})

		released, err := p.e.Delete(t.Context(), s, src)
		if released == nil || err != nil {
			t.Fatalf("Delete = %v, %v; want a pending channel and nil", released, err)
		}

		if err := within(t, "Unbind", p.unbinding(t)); err != nil {
			t.Fatalf("Unbind = %v, want nil", err)
		}

		if err := within(t, "the clone", clone); !isStale(err) {
			t.Errorf("the clone = %v, want exactly ErrStale", err)
		}

		return released
	}

	t.Run("its share still bound", func(t *testing.T) {
		p := newParkedUnit(t)
		src := p.sourceIn(t, p.other)
		released := behind(t, p, p.other, src)

		if err := p.answered(t, "the release", released); !isDelay(err, vfserr.DelayClone) {
			t.Errorf("the release = %v, want DelayClone", err)
		}

		p.wantSlots(t, "the truncate alone is parked", 1)
	})

	t.Run("its share dropped", func(t *testing.T) {
		p := newParkedUnit(t)
		src := p.truncatable(t, "src")
		released := behind(t, p, p.share.ID, src)

		if err := p.e.Drop(t.Context(), p.share.ID, p.share.Tag); err != nil {
			t.Fatal(err)
		}

		if err := within(t, "the release", released); !errors.Is(err, vfserr.ErrUnavailable) {
			t.Errorf("the release = %v, want ErrUnavailable", err)
		}

		p.wantSlots(t, "the share is dropped", 0)
	})
}

// Both shares of one clone unbound together: each Unbind returns, the clone
// refused if it changed nothing yet, and waited for past its journal step.
func TestUnbindOfBothSharesOfAClone(t *testing.T) {
	both := func(t *testing.T, u *unit, other entity.ShareID) map[string]<-chan error {
		t.Helper()

		return map[string]<-chan error{
			"the destination's Unbind": u.unbinding(t),
			"the source's Unbind": errorOf(func() error {
				return u.e.Unbind(t.Context(), other, false)
			}),
		}
	}

	t.Run("before its journal step", func(t *testing.T) {
		p := newParkedUnit(t)
		src := p.sourceIn(t, p.other)

		answer := calling(t, func(ctx context.Context) error {
			return p.e.Clone(ctx, p.other, src, p.share.ID, p.f, vfserr.Extent{Len: 4})
		})
		p.inside(t, p.other, 2)

		for what, unbound := range both(t, p.unit, p.other) {
			if err := within(t, what, unbound); err != nil {
				t.Errorf("%s = %v, want nil", what, err)
			}
		}

		if err := within(t, "the clone", answer); !isStale(err) {
			t.Errorf("the clone = %v, want exactly ErrStale", err)
		}

		p.wantUnregistered(t, src, p.f)
	})

	t.Run("past its journal step", func(t *testing.T) {
		h := newHeldPhase1(t)
		u := clonedUnit(t, onClone(h.clone))
		u.e.SetConflictBound(time.Minute) // the held phase 1 outlasts no bound

		other := u.bindShare(t, "other", u.share.Namespace)
		src, dst := u.sourceIn(t, other), entity.NewFileID() // a file the store lacks

		answer := calling(t, func(ctx context.Context) error {
			return u.e.Clone(ctx, other, src, u.share.ID, dst, vfserr.Extent{Len: 16})
		})
		within(t, "the clone's phase 1", h.entered)

		joined := joins(u.e)
		unbound := both(t, u, other)

		for what, answer := range unbound {
			waitsForTheClone(t, joined, answer)

			select {
			case err := <-answer:
				t.Fatalf("%s = %v with the clone running, want it to wait", what, err)
			default:
			}
		}

		h.let()

		for what, answer := range unbound {
			if err := u.answered(t, what, answer); err != nil {
				t.Errorf("%s = %v, want nil", what, err)
			}
		}

		if err := within(t, "the clone", answer); !isStale(err) {
			t.Errorf("the clone = %v, want exactly ErrStale, its destination gone", err)
		}

		u.wantUnregistered(t, src, dst)
	})
}
