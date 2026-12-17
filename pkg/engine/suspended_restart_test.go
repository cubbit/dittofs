package engine_test

import (
	"bytes"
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
				got := f.Committed(h)
				if suspend&entity.TimeModify != 0 {
					if !got.Modify.Equal(before.Modify) {
						t.Errorf("%s suspending Modify moved Modify from %v to %v across the restart",
							c.name, before.Modify, got.Modify)
					}
				} else if !got.Modify.After(before.Modify) {
					t.Errorf("%s not suspending Modify left it at %v, want it moved past %v",
						c.name, got.Modify, before.Modify)
				}
			})
		}
	}
}

func suspendName(m entity.TimeMask) string {
	if m == 0 {
		return "none"
	}
	return "modify"
}

// A clone marker whose record carries the suspended-times mask rebuilt with
// no copies yet leaves Modify alone, and the copies the rebuild makes carry
// the mask too.
func TestARebuiltCloneWithNoCopiesKeepsSuspendedModify(t *testing.T) {
	for _, suspend := range []entity.TimeMask{entity.TimeModify, 0} {
		t.Run("marker/suspend="+suspendName(suspend), func(t *testing.T) {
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
			spec := journal.CloneSpec{
				SrcShare: journal.ShareID(f.Share.ID),
				Src:      journal.NewFileID(src),
				Len:      int64(len(p)),
				AsOf:     asOf,
			}
			if _, err := f.Handle().CloneTarget(journal.WithSuspended(ctx, journal.TimeMask(suspend)),
				journal.NewFileID(dst), spec); err != nil {
				t.Fatalf("CloneTarget: %v", err)
			}
			f.Crash()

			deadline := time.Now().Add(10 * time.Second)
			for f.Committed(h).Size < int64(len(p)) {
				if time.Now().After(deadline) {
					t.Fatal("the rebuilt clone never committed its size within 10s")
				}
				f.Clock.Advance(100 * time.Millisecond)
				time.Sleep(10 * time.Millisecond)
			}
			got := f.Committed(h)
			if suspend&entity.TimeModify != 0 {
				if !got.Modify.Equal(before.Modify) {
					t.Errorf("the rebuilt clone suspending Modify moved Modify from %v to %v",
						before.Modify, got.Modify)
				}
			} else if !got.Modify.After(before.Modify) {
				t.Errorf("the rebuilt clone not suspending Modify left it at %v, want it moved past %v",
					got.Modify, before.Modify)
			}
		})
	}
}

// A clone through an open that suspended Modify keeps it after a crash leaves
// only the clone's journal marker, of the kind a rebuilt clone resumes from.
func TestASuspendedCloneKeepsModifyAcrossAMarkerRebuild(t *testing.T) {
	for _, suspend := range []entity.TimeMask{entity.TimeModify, 0} {
		t.Run("clone/suspend="+suspendName(suspend), func(t *testing.T) {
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
			before := f.Committed(h)
			f.Clock.Advance(time.Second)
			f.AwaitSpares(2)

			entered, release := f.HoldNextClone()
			cloned := make(chan error, 1)
			go func() {
				cloned <- f.E.Clone(engine.WithSuspended(ctx, suspend), f.Share.ID, src, f.Share.ID, dst,
					vfserr.Extent{Len: int64(len(p))})
			}()
			select {
			case <-entered:
			case err := <-cloned:
				t.Fatalf("clone answered %v before its phase 1", err)
			}
			f.Crash()
			release()
			if err := <-cloned; err != nil {
				t.Logf("the clone answered %v after the crash", err)
			}

			deadline := time.Now().Add(10 * time.Second)
			for f.Committed(h).Size < int64(len(p)) {
				if time.Now().After(deadline) {
					t.Fatal("the rebuilt clone never committed its size within 10s")
				}
				f.Clock.Advance(100 * time.Millisecond)
				time.Sleep(10 * time.Millisecond)
			}
			got := f.Committed(h)
			if suspend&entity.TimeModify != 0 {
				if !got.Modify.Equal(before.Modify) {
					t.Errorf("the rebuilt clone suspending Modify moved Modify from %v to %v",
						before.Modify, got.Modify)
				}
			} else if !got.Modify.After(before.Modify) {
				t.Errorf("the rebuilt clone not suspending Modify left it at %v, want it moved past %v",
					got.Modify, before.Modify)
			}
		})
	}
}
