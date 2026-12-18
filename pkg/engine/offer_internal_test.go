package engine

import (
	"math"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
)

// before is the version just below its argument: the counter down by one,
// or, at a zero counter, the epoch below's last; the zero version has none
// below and answers itself, which no write holds.
func TestBeforeIsTheVersionJustBelow(t *testing.T) {
	for _, c := range []struct{ v, want journal.Version }{
		{journal.Version{}, journal.Version{}},
		{journal.Version{Counter: 1}, journal.Version{}},
		{journal.Version{Counter: 9}, journal.Version{Counter: 8}},
		{journal.Version{Epoch: 2, Counter: 5}, journal.Version{Epoch: 2, Counter: 4}},
		{journal.Version{Epoch: 2}, journal.Version{Epoch: 1, Counter: math.MaxUint64}},
	} {
		if got := before(c.v); got != c.want {
			t.Errorf("before(%v) = %v, want %v", c.v, got, c.want)
		}
	}
}

// A pass's guard is left out of guardOf, so its own capture's commit does
// not wait on it, while a removal's guard is answered.
func TestGuardOfAnswersARemovalsGuardOnly(t *testing.T) {
	e := &Engine{files: newFiles(sim.NewTestClock(time.Unix(0, 0)))}
	f := entity.NewFileID()
	unlock, err := e.offerGuard(t.Context(), []entity.FileID{f})
	if err != nil {
		t.Fatal(err)
	}
	if ch := e.guardOf(f); ch != nil {
		t.Error("guardOf under a pass's guard answers its channel, want nil")
	}
	unlock()

	fe := e.files.lockFor(f)
	fe.guardDone = make(chan struct{})
	fe.guarded.Store(true)
	e.files.unlock(f, fe)
	if ch := e.guardOf(f); ch == nil {
		t.Error("guardOf under a removal's guard answers nil, want its channel")
	}
}
