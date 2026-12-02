package model

import "testing"

// A fail_window step has a segment to arm only once a write is held: before
// one, or after the last byte is removed, it does nothing and says so.
func TestFailWindowArmsOnlyBehindAWrite(t *testing.T) {
	p := newPlayed(t)
	r := StartRun(t.Context(), p, New(), false)
	step := func(s Step) {
		t.Helper()
		if err := r.Step(s); err != nil {
			t.Fatalf("%s: %v", fmtStep(s), err)
		}
	}

	step(Step{Op: OpFailWindow})
	if !r.Skipped() || p.armed {
		t.Fatalf("a fail_window before any write: skipped=%v armed=%v, want it skipped and nothing armed", r.Skipped(), p.armed)
	}

	step(Step{Op: OpWrite, File: 0, Len: 8, Byte: 1})
	step(Step{Op: OpFailWindow})
	if r.Skipped() || !p.armed {
		t.Fatalf("a fail_window behind a write: skipped=%v armed=%v, want it armed", r.Skipped(), p.armed)
	}

	p.armed = false
	step(Step{Op: OpDelete, File: 0})
	step(Step{Op: OpFailWindow})
	if !r.Skipped() || p.armed {
		t.Fatalf("a fail_window after the only file was deleted: skipped=%v armed=%v, want it skipped", r.Skipped(), p.armed)
	}
}
