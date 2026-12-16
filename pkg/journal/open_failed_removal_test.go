package journal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// failRemoval returns a closed journal holding kept, synced, as the content of
// id, whose device turned read-only under remove: the removal's record is on
// the directory's failed list while its bytes stay on disk.
func failRemoval(t *testing.T, id FileID, kept []byte, remove func(context.Context, *Handle) error) *assembledJournal {
	t.Helper()
	f := newAssembledJournal(t)
	j := f.open(t)
	withLimit(t, j)
	h := shareOf(t, j, 1)
	writeAtReady(t, h, id, 0, kept)
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync the content: %v", err)
	}
	var rules []kit.Rule
	for _, op := range []string{kit.OpSync, kit.OpCreate, kit.OpRename, kit.OpRemove, kit.OpSyncDir} {
		rules = append(rules, kit.Failing(op, "*", 0, syscall.EROFS))
	}
	if err := f.seam.Schedule(rules...); err != nil {
		t.Fatalf("schedule the read-only device: %v", err)
	}
	if err := remove(t.Context(), h); !errors.Is(err, ErrJournalReadOnly) {
		t.Fatalf("the removal on the read-only device returned %v, want ErrJournalReadOnly", err)
	}
	f.seam.SetFault(nil)
	if err := j.Close(); err != nil {
		t.Fatalf("close the read-only journal: %v", err)
	}
	return f
}

// TestAFailedRemovalLeavesAJournalThatReopens opens the journal twice after a
// failed removal. The first open settles the failed record; the second reads
// what the first left, and must not refuse it. The content the removal named
// still reads at both: its caller was told it failed.
func TestAFailedRemovalLeavesAJournalThatReopens(t *testing.T) {
	id, kept := fileOf(1), payload(40)
	for name, remove := range map[string]func(context.Context, *Handle) error{
		"truncate": func(ctx context.Context, h *Handle) error { _, err := h.Truncate(ctx, id, 8); return err },
		"deallocate": func(ctx context.Context, h *Handle) error {
			_, err := h.Deallocate(ctx, id, core.Extent{Off: 8, Len: 8})
			return err
		},
		"delete": func(ctx context.Context, h *Handle) error { _, err := h.Delete(ctx, id); return err },
		"clone target": func(ctx context.Context, h *Handle) error {
			_, err := h.CloneTarget(ctx, id, core.CloneSpec{Src: fileOf(2), DstOff: 8, Len: 8})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := failRemoval(t, id, kept, remove)
			for _, open := range []string{"first", "second"} {
				j := f.publicOpen(t, nil)
				p := make([]byte, len(kept))
				n, missing, _, _, err := shareOf(t, j, 1).ReadAt(t.Context(), id, 0, p)
				if err != nil || n != len(kept) || len(missing) != 0 || string(p) != string(kept) {
					t.Errorf("after the %s reopen the content reads n %d, missing %+v, err %v, want its %d bytes whole: the removal failed", open, n, missing, err, len(kept))
				}
				if err := j.Close(); err != nil {
					t.Fatalf("close after the %s reopen: %v", open, err)
				}
			}
		})
	}
}

// TestAFailedRemovalStaysFailedInANewProcess repacks the journal after the
// open that recorded the failed removal, or after a later one, then opens a
// copy of it elsewhere, where the failed list is empty as in a new process.
// The removals reach past the content, so nothing but the segment holding the
// removal's record keeps the loss record that names it: dropped first, it
// leaves the next process to apply a removal its caller was told failed.
func TestAFailedRemovalStaysFailedInANewProcess(t *testing.T) {
	id := fileOf(1)
	for name, remove := range map[string]func(context.Context, *Handle) error{
		"truncate": func(ctx context.Context, h *Handle) error { _, err := h.Truncate(ctx, id, 1000); return err },
		"deallocate": func(ctx context.Context, h *Handle) error {
			_, err := h.Deallocate(ctx, id, core.Extent{Off: 100, Len: 8})
			return err
		},
	} {
		for _, opens := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/opens=%d", name, opens), func(t *testing.T) {
				f := failRemoval(t, id, payload(40), remove)
				for n := range opens {
					j := f.publicOpen(t, nil)
					if n == opens-1 {
						if _, err := j.Repack(t.Context(), 1<<30, RepackScope{}); err != nil {
							t.Fatalf("Repack: %v", err)
						}
					}
					if err := j.Close(); err != nil {
						t.Fatalf("close reopen %d: %v", n+1, err)
					}
				}

				dir := t.TempDir()
				if err := os.CopyFS(dir, os.DirFS(f.dir)); err != nil {
					t.Fatalf("copy the journal: %v", err)
				}
				seam, err := kit.NewSeam(dir)
				if err != nil {
					t.Fatalf("the copy's seam could not be made: %v", err)
				}
				t.Cleanup(seam.Abandon)
				j := (&assembledJournal{seam: seam, dir: dir, id: f.id}).publicOpen(t, nil)
				for ch, err := range shareOf(t, j, 1).Since(t.Context(), id, Version{}) {
					if err != nil || ch.Kind != core.ChangeWrite {
						t.Errorf("a new process replays kind %v over %+v, err %v, want the content's write alone: the removal failed", ch.Kind, ch.Extent, err)
					}
				}
			})
		}
	}
}
