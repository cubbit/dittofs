package engine_test

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
)

// A fill lost in a failed sync window loses no write: the file's next Commit
// answers its loss sequence unraised, over the real journal. The fixture
// composes no remote, so the fill reaches the handle the engine opened as a
// carved read's hand-off would place it.
func TestAFillLostInAFailedWindowRaisesNoLoss(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("read")
	h, jid := f.Handle(), journal.NewFileID(id)
	_, _, _, asOf, err := h.ReadAt(t.Context(), jid, 0, make([]byte, 4))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Fill(t.Context(), jid, 0, []byte("read"), asOf, asOf); err != nil {
		t.Fatalf("Fill = %v, want nil", err)
	}
	f.FailNextWindow()
	if _, seq, err := f.E.Commit(t.Context(), f.Share.ID, id, 0, 0); err != nil || seq != 0 {
		t.Errorf("Commit after a fill's window failed = sequence %d, %v; want 0, nil: no write was lost", seq, err)
	}
	if seq := f.E.LossSeq(f.Share.ID, id); seq != 0 {
		t.Errorf("LossSeq after a fill's window failed = %d, want 0", seq)
	}
}
