package engine_test

import (
	"context"
	"errors"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// RFC 8 §8.1: a release refused before the journal dropped anything answers
// a Delay, the file's bytes still held, and one run again commits.
func TestAReleaseRefusedBeforeItsJournalStepIsADelay(t *testing.T) {
	refuse := func(l journal.Limit) func(*testing.T, *unit, *conflictingRemove, entity.FileID) (context.Context, func()) {
		return func(t *testing.T, u *unit, _ *conflictingRemove, _ entity.FileID) (context.Context, func()) {
			if err := u.j.Refuse(enginetest.CallDelete, refusalErr(l)); err != nil {
				t.Fatal(err)
			}
			// Past its deadline on the engine's clock, so it waits for no raise.
			return clockCtx{Context: t.Context(), now: u.clock.Now()}, func() {
				if err := u.j.Refuse(enginetest.CallDelete, nil); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, tc := range []struct {
		name   string
		refuse func(*testing.T, *unit, *conflictingRemove, entity.FileID) (context.Context, func()) // the call's context, and what ends the refusal
		want   vfserr.DelayCause
	}{
		{"the call ended behind another removal", func(t *testing.T, u *unit, x *conflictingRemove, f entity.FileID) (context.Context, func()) {
			x.on.Store(true)
			if err := u.e.Truncate(t.Context(), u.share.ID, f, 4); !isDelay(err, vfserr.DelayConflict) {
				t.Fatalf("a truncate whose phase 1 conflicts: %v, want a Delay", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx, func() {
				x.on.Store(false)
				u.until(t, "the truncate's guard released", func() bool { return !u.e.GuardHeld(f) })
			}
		}, vfserr.DelayCommit},
		{"no headroom", refuse(journal.LimitHeadroom), vfserr.DelayCapacity},
		{"nothing left to free", func(t *testing.T, u *unit, x *conflictingRemove, f entity.FileID) (context.Context, func()) {
			// A journal that repacks, with nothing to free: the repack path
			// ends the refusal in no space, within a live call.
			u.j.SegmentCap(4*mib, 0)
			_, end := refuse(journal.LimitHeadroom)(t, u, x, f)
			return t.Context(), end
		}, vfserr.DelayCapacity},
		{"no version", refuse(journal.LimitVersion), vfserr.DelayCommit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := &conflictingRemove{}
			u := newUnit(t, onRemove(x.remove))
			f := u.unlinked(t, enginetest.NewReservations(t))
			ctx, end := tc.refuse(t, u, x, f)
			retry, err := u.e.Delete(ctx, u.share.ID, f)
			if retry != nil || !isDelay(err, tc.want) {
				t.Fatalf("Delete = channel %v, %v; want no channel and a Delay of cause %v", retry != nil, err, tc.want)
			}
			if got := u.read(t, f, 0, 4); string(got) != string(fill(4, 'a')) {
				t.Errorf("the file reads %q after the refusal, want its bytes held", got)
			}
			end()
			if retry, err := u.e.Delete(t.Context(), u.share.ID, f); retry != nil || err != nil {
				t.Errorf("the release run again = channel %v, %v; want it committed", retry != nil, err)
			}
		})
	}
}

// RFC 8 §8.1: a release that failed once the journal may have dropped the
// file's bytes answers no Delay, so its caller does not run it again.
func TestAReleaseFailedByItsJournalStepOrAfterIsNoDelay(t *testing.T) {
	refused := onRemove(func(_ context.Context, _ engine.Existence, _ entity.ShareID, _ entity.FileID, _ uint64, _ metadata.RemoveOp, _ []metadata.PendingOp) error {
		return merrs.NewInvalidArgumentError("injected: the removal refused")
	})
	for _, tc := range []struct {
		name string
		deps []func(*engine.Deps)
		fail func(*unit)
		want error
	}{
		{"a read-only journal", nil, func(u *unit) { u.j.ReadOnly(syscall.EIO) }, vfserr.ErrUnavailable},
		{"a removal the store refuses", []func(*engine.Deps){refused}, func(*unit) {}, vfserr.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUnit(t, tc.deps...)
			f := u.unlinked(t, enginetest.NewReservations(t))
			tc.fail(u)
			retry, err := u.e.Delete(t.Context(), u.share.ID, f)
			if retry != nil || !errors.Is(err, tc.want) || errors.As(err, new(*vfserr.Delay)) {
				t.Errorf("Delete = channel %v, %v; want no channel and %v, no Delay", retry != nil, err, tc.want)
			}
		})
	}
}
