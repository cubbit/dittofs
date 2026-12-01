package model

import (
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// lateSpent wraps the played target so its Spent answers a version above the
// version limit once, on the first answer after a version was issued since
// arming: the answer after a write, not the check a step starts with.
type lateSpent struct {
	*played
	arm *struct {
		on bool
		at journal.Version // the version issued when armed
	}
}

func (l lateSpent) Spent() journal.Version {
	if l.arm.on && l.j.Issued() != l.arm.at {
		l.arm.on = false
		return journal.Version{Counter: 1 << 40}
	}
	return l.played.Spent()
}

// The write an offload step makes inside its callback is judged on the spent
// versions first, as OpWrite's is: a spent mismatch fails the step.
func TestOffloadCallbackWriteChecksSpentVersions(t *testing.T) {
	p := newPlayed(t)
	l := lateSpent{played: p, arm: &struct {
		on bool
		at journal.Version
	}{}}
	r := StartRun(t.Context(), l, New(), false)
	for _, s := range []Step{{Op: OpWrite, Len: 4}, {Op: OpSetVersionLimit, Off: 1000}} {
		if err := r.Step(s); err != nil {
			t.Fatal(err)
		}
	}
	l.arm.on, l.arm.at = true, p.j.Issued()
	err := r.Step(Step{Op: OpOffload, Pick: 1, Off: 20, Len: 4, Byte: 'x'})
	diverged(t, err)
	if want := "spent version"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want the %q divergence", err, want)
	}
}
