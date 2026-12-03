package model

import (
	"context"
	"strings"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// A torn write changes nothing the journal serves, before or after a crash,
// and the write after it is made as if none had been.
func TestATornWriteChangesNothingAndTheNextWriteIsAboveIt(t *testing.T) {
	p := newPlayed(t)
	if err := runText(t, p, `
write f=0 len=8 b=1
sync f=0
torn_write off=8
write f=0 off=8 len=8 b=2
read f=0 len=16
write f=0 off=16 len=8 b=3
sync f=0
crash
read f=0 len=24
`); err != nil {
		t.Fatal(err)
	}
	if p.torn {
		t.Fatal("the tear is still armed after the write it was armed for")
	}
}

// A tear armed behind no write has no segment to name: it does nothing and
// says so, and nothing is armed.
func TestTornWriteArmsOnlyBehindAWrite(t *testing.T) {
	p := newPlayed(t)
	r := StartRun(t.Context(), p, New(), false)
	step := func(s Step) {
		t.Helper()
		if err := r.Step(s); err != nil {
			t.Fatalf("%s: %v", fmtStep(s), err)
		}
	}

	step(Step{Op: OpTornWrite, Off: 8})
	if !r.Skipped() || p.torn {
		t.Fatalf("a torn_write before any write: skipped=%v armed=%v, want it skipped and nothing armed", r.Skipped(), p.torn)
	}
	step(Step{Op: OpWrite, Len: 8, Byte: 1})
	step(Step{Op: OpTornWrite, Off: 8})
	if r.Skipped() || !p.torn {
		t.Fatalf("a torn_write behind a write: skipped=%v armed=%v, want it armed", r.Skipped(), p.torn)
	}
}

// tearAnswers is a played journal whose torn write is answered with answer
// instead of the device's error.
type tearAnswers struct {
	*played
	answer error
}

func (a tearAnswers) Share(i int) Handle { return tearHandle{a.played.Share(i), a} }

type tearHandle struct {
	Handle
	a tearAnswers
}

func (h tearHandle) WriteAt(ctx context.Context, id journal.FileID, off int64, p []byte, mtime int64) (journal.Version, error) {
	v, err := h.Handle.WriteAt(ctx, id, off, p, mtime)
	if err == syscall.EIO {
		return journal.Version{}, h.a.answer
	}
	return v, err
}

// A write the tear fired on must fail with the device's error: one refused
// with any other error, here as closed, is a divergence naming the rule. A tear
// that left the write whole is judged as a whole write.
func TestATornWriteAnsweredOtherwiseDiverges(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer error
	}{
		{"refused as closed", journal.ErrClosed},
	} {
		err := runText(t, tearAnswers{newPlayed(t), c.answer}, "write f=0 len=8\ntorn_write off=8\nwrite f=0 off=8 len=8")
		if err == nil || !strings.Contains(err.Error(), "want the device's error") {
			t.Errorf("%s: got %v, want a divergence naming the device's error", c.name, err)
		}
	}
}

// A tear fires on a write that reaches a segment: one refused, or of nothing,
// is no write the tear could fire on.
func TestATearOnAWriteThatReachesNoSegmentDiverges(t *testing.T) {
	m := New()
	if err := m.WriteAt(1, fileOf(0), 0, []byte{1}, 0, journal.Version{Counter: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := m.WriteTorn(1, fileOf(0), 0, nil, 0, syscall.EIO); err == nil {
		t.Error("a tear fired on a zero-length write was accepted")
	}
	if err := m.WriteTorn(2, fileOf(0), 8, []byte{8}, 0, syscall.EIO); err == nil {
		t.Error("a tear fired on a write through the share that does not hold the file was accepted")
	}
	if err := m.WriteTorn(1, fileOf(0), 8, []byte{8}, 0, syscall.EIO); err != nil {
		t.Errorf("a tear on a write that reaches a segment: %v", err)
	}
}

// An advance decides nothing: the unsynced write may survive the crash or be
// lost, and the played journal chooses either.
func TestAnAdvanceClaimsNoDurability(t *testing.T) {
	for seed := range 8 {
		p := newPlayed(t)
		steps := []Step{
			{Op: OpWrite, Len: 8, Byte: 1}, {Op: OpAdvance, Off: 2},
			CrashStep(CrashLost, uint64(seed)), {Op: OpRead, Len: 8},
		}
		if _, err := runSteps(t.Context(), p, steps); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
}

// Failed windows leave no record in doubt: a crash after more of them than
// the search takes is made, not skipped for the records they dropped.
func TestACrashAfterManyFailedWindowsRuns(t *testing.T) {
	p := newPlayed(t)
	r := StartRun(t.Context(), p, New(), false)
	var steps []Step
	for i := range crashSearchable + 1 {
		steps = append(steps,
			Step{Op: OpWrite, Off: int64(i) * 16, Len: 8, Byte: 1},
			Step{Op: OpFailWindow},
			Step{Op: OpSync},
		)
	}
	steps = append(steps, CrashStep(CrashLost, 0))
	for i, s := range steps {
		if err := r.Step(s); err != nil {
			t.Fatalf("step %d %s: %v", i, fmtStep(s), err)
		}
	}
	if r.idle.restarts != 0 || r.restarts != 1 {
		t.Fatalf("after %d failed windows the crash was skipped %d times and made %d times, want made once", crashSearchable+1, r.idle.restarts, r.restarts)
	}
}
