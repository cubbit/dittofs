package engine_test

import (
	"errors"
	"fmt"
	"maps"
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

// appliedFile writes a file of share sh to its journal and commits the write to
// the store, as before a crash that left nothing to apply.
func (r *rig) appliedFile(t *testing.T, sh engine.Share) entity.FileID {
	t.Helper()
	h := r.handle(t, sh.Tag)
	f := r.fileIn(t, sh, "f")
	v := r.writeOn(t, h, f, 0, 4096, committed)
	pending := []metadata.PendingExistence{{Share: sh.ID, File: f, Ops: []metadata.PendingOp{{
		Version: jver(v), Kind: metadata.OpWrite, Extent: entity.Extent{Length: 4096}, Mtime: committed, Ctime: committed,
	}}}}
	if failed, err := r.fs.Store.Existence().Commit(t.Context(), pending, nil); err != nil || failed[f] != nil {
		t.Fatalf("commit the write: %v, %v", err, failed[f])
	}
	return f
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
	f := r.appliedFile(t, late)
	r.writeOn(t, r.handle(t, late.Tag), entity.NewFileID(), 0, 4096, committed)
	r.begin(t)

	if err := r.e.Bind(t.Context(), late); err != nil {
		t.Fatalf("Bind of a share whose journal is applied = %v, want it attached", err)
	}
	if got := r.j.Settled(journal.NewFileID(f)); got == (journal.Version{}) {
		t.Error("the applied file is not settled, so the journal keeps its markers until the next start")
	}
	if err := r.writeTo(t, late, f); err != nil {
		t.Errorf("a write on the share = %v, want it served", err)
	}
}

// A read that fails while a Bind looks for a start step says nothing of the
// share: the Bind fails with an error its caller retries, refuses nothing, and
// the next Bind, its reads answered, attaches the share.
func TestABindWhoseReadFailsIsRetried(t *testing.T) {
	broken := errors.New("the device failed the read")
	for _, c := range []struct {
		name string
		set  func(r *rig, f entity.FileID, err error)
		want error
	}{
		{"the removals", func(r *rig, _ entity.FileID, err error) { r.content.listErr = err }, broken},
		{"a file's applied version", func(r *rig, _ entity.FileID, err error) { r.ex.appliedErr = err }, vfserr.ErrUnavailable},
		{"a file's changes", func(r *rig, f entity.FileID, err error) {
			r.j.fail = map[string]error{"since " + fname(f): err}
		}, vfserr.ErrUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			late := r.sibling(t, "late")
			f := r.appliedFile(t, late)
			r.begin(t)

			c.set(r, f, broken)
			if err := r.e.Bind(t.Context(), late); !errors.Is(err, c.want) {
				t.Errorf("Bind while the read of %s fails = %v, want %v", c.name, err, c.want)
			}
			if got := r.e.Stats().Shares[late.ID].Refused; got != nil {
				t.Errorf("Stats names the share refused with %v after a read that failed, want no refusal", got)
			}
			c.set(r, f, nil)
			if err := r.e.Bind(t.Context(), late); err != nil {
				t.Errorf("the next Bind, its reads answered, = %v, want the share attached", err)
			}
		})
	}
}

// A removal already applied that is no clone, and a clone done, leave a start
// nothing the share's writes could lose, so Bind attaches the share.
func TestBindAttachesAShareWhoseRemovalsAreApplied(t *testing.T) {
	r := newRig(t)
	late := r.sibling(t, "late")
	r.removalIn(t, late, "truncated", entity.VersionOf(7))
	src, dst := r.fileIn(t, late, "src"), r.fileIn(t, late, "dst")
	r.commitSize(t, late.ID, src, 4096)
	spec := entity.CloneSpec{SrcShare: late.ID, Src: src, Len: 4096, AsOf: entity.VersionOf(1)}
	op := metadata.CloneOp{Share: late.ID, File: dst, Spec: spec, Version: entity.VersionOf(7), Time: committed}
	if err := r.fs.Store.Existence().Clone(t.Context(), op, nil); err != nil {
		t.Fatal(err)
	}
	for done := false; !done; {
		var err error
		if done, err = r.fs.Store.Content().Resume(t.Context(), late.ID, dst, op.Version); err != nil {
			t.Fatal(err)
		}
	}
	left := map[entity.RemovalKind]bool{}
	for u, err := range r.fs.Store.Content().UnfinishedRemovals(t.Context(), late.ID, uint64(late.Shard)) {
		if err != nil {
			t.Fatal(err)
		}
		left[u.Removal.Kind] = u.Removal.Done
	}
	if want := map[entity.RemovalKind]bool{entity.RemoveTruncate: false, entity.RemoveClone: true}; !maps.Equal(left, want) {
		t.Fatalf("setup: the store lists the removals %v, by kind and whether done; want %v", left, want)
	}
	r.begin(t)

	if err := r.e.Bind(t.Context(), late); err != nil {
		t.Errorf("Bind of a share with a truncate to resume and a clone done = %v, want it attached", err)
	}
}
