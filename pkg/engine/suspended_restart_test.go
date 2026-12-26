package engine_test

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// A truncate, deallocate or grow through an open that suspended Modify leaves
// it alone when a crash leaves the operation uncommitted in the journal, as
// the journal record carries the mask.
func TestASuspendedRemovalKeepsModifyAcrossARestart(t *testing.T) {
	for _, c := range []struct {
		name    string
		delay   bool
		run     func(t *testing.T, f *enginetest.Fixture, id entity.FileID, suspend entity.TimeMask) error
		initial int64
	}{
		{
			name:    "truncate down",
			delay:   true,
			initial: 8192,
			run: func(t *testing.T, f *enginetest.Fixture, id entity.FileID, suspend entity.TimeMask) error {
				return f.E.Truncate(engine.WithSuspended(t.Context(), suspend), f.Share.ID, id, 4096)
			},
		},
		{
			name:    "deallocate",
			delay:   true,
			initial: 8192,
			run: func(t *testing.T, f *enginetest.Fixture, id entity.FileID, suspend entity.TimeMask) error {
				return f.E.Deallocate(engine.WithSuspended(t.Context(), suspend), f.Share.ID, id, 0, 4096)
			},
		},
		{
			name:    "grow",
			initial: 4096,
			run: func(t *testing.T, f *enginetest.Fixture, id entity.FileID, suspend entity.TimeMask) error {
				return f.E.Truncate(engine.WithSuspended(t.Context(), suspend), f.Share.ID, id, 8192)
			},
		},
	} {
		for _, suspend := range []entity.TimeMask{entity.TimeModify, 0} {
			t.Run(c.name+"/suspend="+suspendName(suspend), func(t *testing.T) {
				f := enginetest.New(t)
				ctx := t.Context()
				f.Clock.Jump(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC).Sub(f.Clock.Now()))
				h, id := f.File("f")
				if _, err := f.E.Write(ctx, f.Share.ID, id, 0, bytes.Repeat([]byte{'a'}, int(c.initial)),
					engine.WriteOpts{Done: func() {}}); err != nil {
					t.Fatalf("write: %v", err)
				}
				if err := f.E.CommitExistence(ctx, f.Share.ID, id); err != nil {
					t.Fatalf("commit existence: %v", err)
				}
				before := f.Committed(h)
				f.Clock.Advance(time.Second)
				f.FailUpdatesAfter(0)
				err := c.run(t, f, id, suspend)
				if c.delay {
					if _, ok := err.(*vfserr.Delay); !ok {
						t.Fatalf("%s: %v, want a retry-later delay", c.name, err)
					}
				} else if err != nil {
					t.Fatalf("%s: %v", c.name, err)
				}
				f.Crash()
				assertSuspendedModify(t, suspend, before, f.Committed(h), c.name+" across the restart")
			})
		}
	}
}

// A Delete through an open that suspended Modify records the mask on its
// journal marker, which survives the crash and replays the release.
func TestADeleteRecordCarriesTheSuspendedMask(t *testing.T) {
	for _, suspend := range []entity.TimeMask{entity.TimeModify, 0} {
		t.Run("delete/suspend="+suspendName(suspend), func(t *testing.T) {
			f := enginetest.New(t)
			ctx := t.Context()
			_, id := f.File("f")
			if _, err := f.E.Write(ctx, f.Share.ID, id, 0, bytes.Repeat([]byte{'a'}, 4096),
				engine.WriteOpts{Done: func() {}}); err != nil {
				t.Fatalf("write: %v", err)
			}
			if err := f.E.CommitExistence(ctx, f.Share.ID, id); err != nil {
				t.Fatalf("commit existence: %v", err)
			}
			if _, err := f.FS.Store.Namespace().Unlink(ctx, f.FS.Admin, f.FS.Root, []byte("f"), nil); err != nil {
				t.Fatalf("unlink: %v", err)
			}
			f.FailUpdatesAfter(0)
			retry, err := f.E.Delete(engine.WithSuspended(ctx, suspend), f.Share.ID, id)
			if err != nil || retry == nil {
				t.Fatalf("Delete = %v, %v; want a pending retry channel and nil", retry, err)
			}
			var got []journal.Change
			for ch, err := range f.Handle().Since(ctx, journal.NewFileID(id), journal.Version{}) {
				if err != nil {
					t.Fatalf("Since: %v", err)
				}
				if ch.Kind == journal.ChangeDelete {
					got = append(got, ch)
				}
			}
			if len(got) != 1 || got[0].Suspend != journal.TimeMask(suspend) {
				t.Fatalf("delete markers = %+v, want one with mask %#x", got, suspend)
			}
			f.Crash()
			if _, err := f.FS.Store.Existence().Size(ctx, f.Share.ID, id); !errors.Is(err, entity.ErrStale) {
				t.Errorf("released file after the restart: %v, want it gone", err)
			}
		})
	}
}

func suspendName(m entity.TimeMask) string {
	if m == 0 {
		return "none"
	}
	return "modify"
}

// The engine converts between its suspended-times bits and the journal's, so
// the two masks must name the same times, and bits outside them are ignored.
func TestSuspendedMaskBitsMatchTheJournal(t *testing.T) {
	if journal.TimeModify != journal.TimeMask(entity.TimeModify) || journal.TimeAccess != journal.TimeMask(entity.TimeAccess) {
		t.Fatal("entity and journal suspended-time bits differ")
	}
	if got, want := engine.Suspended(engine.WithSuspended(t.Context(), ^entity.TimeMask(0))), entity.TimeModify|entity.TimeAccess; got != want {
		t.Errorf("Suspended of all-bit mask = %#x, want the defined times %#x", got, want)
	}
}

// cloneSetup is the fixture the clone rebuild tests share: a source with one
// committed write and a destination with one committed byte, the clock moved
// a second past them, and spare capacity for the copies.
type cloneSetup struct {
	f      *enginetest.Fixture
	h      entity.Handle
	src    entity.FileID
	dst    entity.FileID
	p      []byte
	asOf   journal.Version
	before entity.File
}

func newCloneSetup(t *testing.T) *cloneSetup {
	t.Helper()
	f := enginetest.New(t)
	ctx := t.Context()
	f.Clock.Jump(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC).Sub(f.Clock.Now()))
	_, src := f.File("src")
	p := bytes.Repeat([]byte{'s'}, 4096)
	if _, err := f.E.Write(ctx, f.Share.ID, src, 0, p, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write the source: %v", err)
	}
	if err := f.E.CommitExistence(ctx, f.Share.ID, src); err != nil {
		t.Fatalf("commit the source: %v", err)
	}
	h, dst := f.File("dst")
	if _, err := f.E.Write(ctx, f.Share.ID, dst, 0, []byte("x"), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write the destination: %v", err)
	}
	if err := f.E.CommitExistence(ctx, f.Share.ID, dst); err != nil {
		t.Fatalf("commit the destination: %v", err)
	}
	var asOf journal.Version
	for ch, err := range f.Handle().Since(ctx, journal.NewFileID(src), journal.Version{}) {
		if err != nil {
			t.Fatalf("Since: %v", err)
		}
		if ch.Kind == journal.ChangeWrite {
			asOf = ch.Version
		}
	}
	before := f.Committed(h)
	f.Clock.Advance(time.Second)
	f.AwaitSpares(2)
	return &cloneSetup{f: f, h: h, src: src, dst: dst, p: p, asOf: asOf, before: before}
}

// waitForCommittedSize waits for h's committed size to reach want, the
// rebuild's copies being committed in the background.
func waitForCommittedSize(t *testing.T, f *enginetest.Fixture, h entity.Handle, want int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for f.Committed(h).Size < want {
		if time.Now().After(deadline) {
			t.Fatalf("the rebuilt clone never committed its size to %d within 10s", want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// assertSuspendedModify holds a call suspending Modify to keeping before's
// modification time and one not suspending it to moving past it.
func assertSuspendedModify(t *testing.T, suspend entity.TimeMask, before, got entity.File, what string) {
	t.Helper()
	if suspend&entity.TimeModify != 0 {
		if !got.Modify.Equal(before.Modify) {
			t.Errorf("%s moved Modify from %v to %v", what, before.Modify, got.Modify)
		}
	} else if !got.Modify.After(before.Modify) {
		t.Errorf("%s left Modify at %v, want it moved past %v", what, got.Modify, before.Modify)
	}
}

// A clone marker whose record carries the suspended-times mask rebuilt with
// no copies yet leaves Modify alone, and the copies the rebuild makes carry
// the mask too.
func TestARebuiltCloneWithNoCopiesKeepsSuspendedModify(t *testing.T) {
	for _, suspend := range []entity.TimeMask{entity.TimeModify, 0} {
		t.Run("marker/suspend="+suspendName(suspend), func(t *testing.T) {
			s := newCloneSetup(t)
			spec := journal.CloneSpec{
				SrcShare: journal.ShareID(s.f.Share.ID),
				Src:      journal.NewFileID(s.src),
				Len:      int64(len(s.p)),
				AsOf:     s.asOf,
			}
			if _, err := s.f.Handle().CloneTarget(journal.WithSuspended(t.Context(), journal.TimeMask(suspend)),
				journal.NewFileID(s.dst), spec); err != nil {
				t.Fatalf("CloneTarget: %v", err)
			}
			s.f.Crash()
			waitForCommittedSize(t, s.f, s.h, int64(len(s.p)))
			assertSuspendedModify(t, suspend, s.before, s.f.Committed(s.h), "the rebuilt clone")
		})
	}
}

// A clone through an open that suspended Modify keeps it after a crash leaves
// only the clone's journal marker, of the kind a rebuilt clone resumes from.
func TestASuspendedCloneKeepsModifyAcrossAMarkerRebuild(t *testing.T) {
	for _, suspend := range []entity.TimeMask{entity.TimeModify, 0} {
		t.Run("clone/suspend="+suspendName(suspend), func(t *testing.T) {
			s := newCloneSetup(t)
			entered, release := s.f.HoldNextClone()
			cloned := make(chan error, 1)
			go func() {
				cloned <- s.f.E.Clone(engine.WithSuspended(t.Context(), suspend), s.f.Share.ID, s.src, s.f.Share.ID, s.dst,
					vfserr.Extent{Len: int64(len(s.p))})
			}()
			select {
			case <-entered:
			case err := <-cloned:
				t.Fatalf("clone answered %v before its phase 1", err)
			}
			s.f.Crash()
			release()
			if err := <-cloned; err != nil {
				t.Logf("the clone answered %v after the crash", err)
			}
			waitForCommittedSize(t, s.f, s.h, int64(len(s.p)))
			assertSuspendedModify(t, suspend, s.before, s.f.Committed(s.h), "the rebuilt clone")
		})
	}
}
