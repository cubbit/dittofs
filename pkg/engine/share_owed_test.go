package engine_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// writeTo writes one byte at the start of file f of share sh.
func (r *rig) writeTo(t *testing.T, sh engine.Share, f entity.FileID) error {
	t.Helper()
	_, err := r.e.Write(t.Context(), sh.ID, f, 0, []byte("x"), engine.WriteOpts{Done: func() {}})
	return err
}

// A share Start was not handed is refused by every Bind while its journal
// holds a change not applied or an unread record, or its store a clone not
// done: only a start applies them.
func TestBindRefusesAShareThatOwesAStartStep(t *testing.T) {
	for _, c := range []struct {
		name string
		owe  func(t *testing.T, r *rig, late engine.Share, f entity.FileID)
	}{
		{"a write not applied", func(t *testing.T, r *rig, late engine.Share, f entity.FileID) {
			r.writeOn(t, r.handle(t, late.Tag), f, 4096, 4096, committed)
		}},
		{"a record unread", func(t *testing.T, r *rig, late engine.Share, f entity.FileID) {
			r.writeOn(t, r.handle(t, late.Tag), f, 4096, 4096, committed)
			r.j.fail = map[string]error{"since " + fname(f): fmt.Errorf("file %v: %w", f, journal.ErrUnreadable)}
		}},
		{"a clone not done", func(t *testing.T, r *rig, late engine.Share, f entity.FileID) {
			src := r.fileIn(t, late, "src")
			r.commitSize(t, late.ID, src, 4096)
			spec := entity.CloneSpec{SrcShare: late.ID, Src: src, Len: 4096, AsOf: entity.VersionOf(1)}
			op := metadata.CloneOp{Share: late.ID, File: f, Spec: spec, Version: entity.VersionOf(7), Time: committed}
			if err := r.fs.Store.Existence().Clone(t.Context(), op, nil); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			late := r.sibling(t, "late")
			f := r.fileIn(t, late, "f")
			c.owe(t, r, late, f)
			r.begin(t)

			for i := range 2 {
				if err := r.e.Bind(t.Context(), late); !errors.Is(err, vfserr.ErrUnavailable) {
					t.Errorf("Bind %d of a share that owes a start step = %v, want ErrUnavailable", i+1, err)
				}
			}
			if r.e.Stats().Shares[late.ID].Refused == nil {
				t.Error("Stats does not name the share refused, so its node would retry the Bind")
			}
			if err := r.writeTo(t, late, f); !isDelay(err, vfserr.DelayFrozen) {
				t.Errorf("a write on the refused share = %v, want ErrDelay(DelayFrozen)", err)
			}
		})
	}
}

// A write acknowledged before a crash is kept when its share comes back after
// Start: neither the Bind nor a write after it raises the file's applied
// version past it, and the next start handed the share applies it.
func TestALateBindKeepsAWriteNotApplied(t *testing.T) {
	r := newRig(t)
	late := r.sibling(t, "late")
	f := r.fileIn(t, late, "f")
	r.writeOn(t, r.handle(t, late.Tag), f, 4096, 4096, committed)
	r.begin(t)
	if err := r.e.Bind(t.Context(), late); !errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("Bind of a share whose journal holds a write not applied = %v, want ErrUnavailable", err)
	}
	if err := r.writeTo(t, late, f); err == nil {
		if err := r.e.CommitExistence(t.Context(), late.ID, f); err != nil {
			t.Fatal(err)
		}
	}

	r.restart(t)
	r.startHanding(t, late)
	size, err := r.fs.Store.Existence().Size(t.Context(), late.ID, f)
	if err != nil || size != 8192 {
		t.Errorf("the file's size after a start handed the share is %d, %v; want 8192, the end of the write before the crash", size, err)
	}
	if err := r.writeTo(t, late, f); err != nil {
		t.Errorf("a write once a start was handed the share = %v, want it served", err)
	}
}

// A share Start was not handed is attached by Bind when all its journal holds
// is applied, or is of a file the store no longer holds.
func TestBindAttachesAShareWhoseJournalIsApplied(t *testing.T) {
	r := newRig(t)
	late := r.sibling(t, "late")
	h := r.handle(t, late.Tag)
	f := r.fileIn(t, late, "f")
	v := r.writeOn(t, h, f, 0, 4096, committed)
	pending := []metadata.PendingExistence{{Share: late.ID, File: f, Ops: []metadata.PendingOp{{
		Version: jver(v), Kind: metadata.OpWrite, Extent: entity.Extent{Length: 4096}, Mtime: committed, Ctime: committed,
	}}}}
	if failed, err := r.fs.Store.Existence().Commit(t.Context(), pending, nil); err != nil || failed[f] != nil {
		t.Fatalf("commit the write: %v, %v", err, failed[f])
	}
	r.writeOn(t, h, entity.NewFileID(), 0, 4096, committed)
	r.begin(t)

	if err := r.e.Bind(t.Context(), late); err != nil {
		t.Fatalf("Bind of a share whose journal is applied = %v, want it attached", err)
	}
	if err := r.writeTo(t, late, f); err != nil {
		t.Errorf("a write on the share = %v, want it served", err)
	}
}
