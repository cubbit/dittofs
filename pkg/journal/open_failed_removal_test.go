package journal

import (
	"context"
	"errors"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestAFailedRemovalLeavesAJournalThatReopens turns the device read-only under
// one removal, so its record joins the directory's failed list while its bytes
// stay on disk, then opens the journal twice. The first open settles the
// record; the second reads what the first left, and must not refuse it. The
// content the removal named still reads at both: its caller was told it failed.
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
