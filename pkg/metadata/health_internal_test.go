package metadata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/google/uuid"
)

// openWatched opens a measured store over a fresh in-memory Badger reached
// through a fault wrapper, its health windows read from a test clock.
func openWatched(t *testing.T) (*Store, *kvtest.FaultKV, *sim.TestClock, *metrics.Registry) {
	t.Helper()
	faults := kvtest.NewFaultKV(memKV(t))
	if err := Init(context.Background(), faults, uuid.New()); err != nil {
		t.Fatal(err)
	}
	clk := sim.NewTestClock(time.Unix(0, 0))
	reg := metrics.New("test", "test")
	s, err := Open(context.Background(), faults, Metrics(reg), Clock(clk))
	if err != nil {
		t.Fatal(err)
	}
	return s, faults, clk, reg
}

// condition is the store's condition named name, and whether it raises one.
func condition(s *Store, name string) (health.Condition, bool) {
	conds := s.Conditions(nil)
	i := slices.IndexFunc(conds, func(c health.Condition) bool { return c.Name == name })
	if i < 0 {
		return health.Condition{}, false
	}
	return conds[i], true
}

// A store whose KV calls fail raises metadata_store_unhealthy on the node's
// scope once they have failed for failingFor, each failure within failingFor
// of the one before, and counts each in metadata_kv_failures_total; a
// success does not end the run, failingFor with no failure clears it, and a
// failure after a longer gap starts a new run. A transaction's own error is
// no failure.
func TestHealthUnhealthyOnceCallsFailForTheWindow(t *testing.T) {
	s, faults, clk, reg := openWatched(t)
	ctx := context.Background()
	update := func() error {
		return s.kv.Update(ctx, func(tx kv.Txn) error { return tx.Set(idKey(byte(IDClient)), encodeCounter(1)) })
	}
	unhealthy := func() bool {
		_, ok := condition(s, conditionUnhealthy)
		return ok
	}

	own := errors.New("the transaction's own error")
	if err := s.kv.Update(ctx, func(kv.Txn) error { return own }); !errors.Is(err, own) {
		t.Fatalf("an update returning its own error: %v, want it", err)
	}
	if got := value(t, reg, "metadata_kv_failures_total"); got != 0 {
		t.Errorf("metadata_kv_failures_total after a transaction's own error = %v, want 0", got)
	}

	injected := errors.New("injected store failure")
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpUpdate, Key: "*", Action: sim.FaultAction{Err: injected}})
	if err != nil {
		t.Fatal(err)
	}
	faults.SetFault(sched)
	const step = failingFor / 2
	for i := range 3 {
		if i > 0 {
			clk.Advance(step)
		}
		if err := update(); !errors.Is(err, injected) {
			t.Fatalf("an update with the store failing: %v, want %v", err, injected)
		}
		if failed := time.Duration(i) * step; failed < failingFor && unhealthy() {
			t.Errorf("unhealthy after %v of failures, want it only from %v", failed, failingFor)
		}
	}
	c, ok := condition(s, conditionUnhealthy)
	if !ok || c.Subject != (health.Subject{Scope: health.ScopeNode}) || !errors.Is(c.Cause, injected) {
		t.Fatalf("after %v of failures: %+v (raised %v), want %s on the node's scope, its cause %v", failingFor, c, ok, conditionUnhealthy, injected)
	}
	if got := value(t, reg, "metadata_kv_failures_total"); got != 3 {
		t.Errorf("metadata_kv_failures_total after three failed updates = %v, want 3", got)
	}

	faults.SetFault(nil)
	if err := update(); err != nil {
		t.Fatalf("an update once the store answers: %v", err)
	}
	if !unhealthy() {
		t.Error("cleared by one success right after the last failure, want it held until failingFor passes with none")
	}
	clk.Advance(failingFor + time.Second)
	if unhealthy() {
		t.Errorf("still unhealthy %v after the last failure, want it cleared", failingFor+time.Second)
	}

	faults.SetFault(sched)
	for i := range 2 {
		if i > 0 {
			clk.Advance(step)
		}
		if err := update(); !errors.Is(err, injected) {
			t.Fatalf("an update with the store failing again: %v, want %v", err, injected)
		}
	}
	if unhealthy() {
		t.Errorf("unhealthy %v into a run that began past the window, want the run counted from its own first failure", step)
	}
}

// An update whose function panics, a panic its caller recovers, has
// returned: the store stays healthy past failingFor with nothing outstanding.
func TestHealthAnUpdateThatPanicsHasReturned(t *testing.T) {
	s, _, clk, _ := openWatched(t)
	func() {
		defer func() { _ = recover() }()
		_ = s.kv.Update(context.Background(), func(kv.Txn) error { panic("a bug in the update") })
	}()
	const idle = 2 * failingFor
	clk.Advance(idle)
	if c, ok := condition(s, conditionUnhealthy); ok {
		t.Errorf("%v after an update that panicked: %+v, want no %s", idle, c, conditionUnhealthy)
	}
}

// An update the KV has not answered raises metadata_store_unhealthy once it
// has been outstanding for failingFor with no update returning, with no
// failure counted, and clears it once the update returns. The stall holds
// the update on the store's clock, as a Badger commit waiting on a sync that
// does not come holds it with no context to end it. An idle store raises
// nothing however long since its last update returned, and an update that
// begins after such an idle counts its failingFor from its own begin.
func TestHealthUnhealthyWhileAnUpdateStallsForTheWindow(t *testing.T) {
	s, faults, clk, reg := openWatched(t)
	for range 3 {
		if err := s.kv.Update(context.Background(), func(tx kv.Txn) error { return tx.Set(idKey(byte(IDClient)), encodeCounter(1)) }); err != nil {
			t.Fatalf("an update with the store answering: %v", err)
		}
	}
	const idle = 2 * failingFor
	clk.Advance(idle)
	if c, ok := condition(s, conditionUnhealthy); ok {
		t.Fatalf("a store idle for %v with every update returned: %+v, want no %s", idle, c, conditionUnhealthy)
	}

	// stall is longer than failingFor, and a duration nothing else waits on,
	// so its arming is this update's.
	const stall = failingFor + 7*time.Second
	sched, err := sim.NewSchedule(1, clk, sim.Rule{Op: kvtest.OpUpdate, Key: "*", Action: sim.FaultAction{Delay: stall}})
	if err != nil {
		t.Fatal(err)
	}
	armed := clk.Armed(stall)
	faults.SetFault(sched)
	returned := make(chan error, 1)
	go func() {
		returned <- s.kv.Update(context.Background(), func(tx kv.Txn) error { return tx.Set(idKey(byte(IDClient)), encodeCounter(1)) })
	}()
	select {
	case <-armed:
	case <-time.After(10 * time.Second):
		t.Fatal("the update never reached the stall")
	}
	faults.SetFault(nil)
	if c, ok := condition(s, conditionUnhealthy); ok {
		t.Fatalf("an update just begun after %v idle: %+v, want %s only %v after its begin", idle, c, conditionUnhealthy, failingFor)
	}

	clk.Advance(failingFor - time.Second)
	if c, ok := condition(s, conditionUnhealthy); ok {
		t.Fatalf("an update outstanding for %v: %+v, want %s only from %v", failingFor-time.Second, c, conditionUnhealthy, failingFor)
	}
	clk.Advance(time.Second)
	c, ok := condition(s, conditionUnhealthy)
	if !ok || c.Subject != (health.Subject{Scope: health.ScopeNode}) || !errors.Is(c.Cause, errStalled) {
		t.Fatalf("an update outstanding for %v: %+v (raised %v), want %s on the node's scope, its cause %v", failingFor, c, ok, conditionUnhealthy, errStalled)
	}
	if got := value(t, reg, "metadata_kv_failures_total"); got != 0 {
		t.Errorf("metadata_kv_failures_total with the update still outstanding = %v, want 0", got)
	}

	clk.Advance(stall - failingFor)
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("the stalled update once released: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stalled update never returned once released")
	}
	if c, ok := condition(s, conditionUnhealthy); ok {
		t.Errorf("after the stalled update returned: %+v, want no %s", c, conditionUnhealthy)
	}
}

// metadata_store_degraded is raised while at least conflictRatio of a whole
// conflict window's attempts conflicted, over at least conflictMinAttempts,
// and cleared by a whole window under the ratio; a window with fewer
// attempts raises nothing however many conflicted.
func TestHealthDegradedWhileAWholeWindowConflicts(t *testing.T) {
	s, _, clk, _ := openWatched(t)
	ctx := context.Background()
	key := idKey(byte(IDClient))
	plain := func() {
		t.Helper()
		if err := s.kv.Update(ctx, func(tx kv.Txn) error { return tx.Set(key, encodeCounter(1)) }); err != nil {
			t.Fatal(err)
		}
	}
	// conflicted is three attempts, one of them conflicting: an update whose
	// key another update writes between its read and its commit, which then
	// runs again, and that other update.
	conflicted := func() {
		t.Helper()
		attempts := 0
		if err := s.kv.Update(ctx, func(tx kv.Txn) error {
			if _, err := tx.Get(key); err != nil && !errors.Is(err, kv.ErrNotFound) {
				return err
			}
			if attempts++; attempts == 1 {
				plain()
			}
			return tx.Set(key, encodeCounter(2))
		}); err != nil {
			t.Fatal(err)
		}
		if attempts != 2 {
			t.Fatalf("the conflicting update ran %d times, want 2", attempts)
		}
	}
	degraded := func() bool {
		_, ok := condition(s, conditionDegraded)
		return ok
	}

	conflicted()
	clk.Advance(conflictWindow)
	if degraded() {
		t.Error("degraded over a window of 3 attempts, a third conflicting, want nothing under the minimum attempts")
	}

	// 50 conflicted and 50 plain: 200 attempts, a quarter conflicting.
	for range conflictMinAttempts / 2 {
		conflicted()
		plain()
	}
	if degraded() {
		t.Error("degraded before the conflicting window closed, want the last whole window's verdict")
	}
	clk.Advance(conflictWindow)
	c, ok := condition(s, conditionDegraded)
	if !ok || c.Subject != (health.Subject{Scope: health.ScopeNode}) || !errors.Is(c.Cause, kv.ErrConflict) {
		t.Fatalf("over a whole window of 200 attempts, 50 conflicting: %+v (raised %v), want %s on the node's scope, its cause a conflict",
			c, ok, conditionDegraded)
	}

	// One plain update more: 201 attempts, 50 conflicting, under a quarter.
	for range conflictMinAttempts / 2 {
		conflicted()
		plain()
	}
	plain()
	clk.Advance(conflictWindow)
	if degraded() {
		t.Error("still degraded over a whole window of 201 attempts, 50 conflicting, want it cleared under the ratio")
	}

	// 25 conflicted and 25 plain: exactly the minimum attempts, exactly a
	// quarter conflicting, so both bounds are met.
	for range conflictMinAttempts / 4 {
		conflicted()
		plain()
	}
	clk.Advance(conflictWindow)
	if !degraded() {
		t.Errorf("over a whole window of exactly %d attempts, a quarter conflicting: not degraded, want degraded at the minimum", conflictMinAttempts)
	}
}

// A failure is an error of the backend's, less a conflict and a transaction
// past the limits, however they are wrapped; a call its caller's deadline cut
// counts, as does a commit refused below the free-space floor. A cancelled
// call is never Failed: kv.Observed decides that.
func TestKVFailureLeavesOutWhatSaysNothingOfTheStore(t *testing.T) {
	injected := errors.New("injected store failure")
	for _, c := range []struct {
		name string
		d    kv.Done
		want bool
	}{
		{"the backend's error", kv.Done{Err: injected, Failed: true}, true},
		{"a call its caller's deadline cut", kv.Done{Err: context.DeadlineExceeded, Failed: true}, true},
		{"a commit refused below the store's free-space floor", kv.Done{Err: fmt.Errorf("badgerkv: 0 bytes free, below the store's floor: %w", syscall.ENOSPC), Failed: true}, true},
		{"the transaction's own error", kv.Done{Err: injected}, false},
		{"a conflict its caller's deadline ended", kv.Done{Err: errors.Join(kv.ErrConflict, context.DeadlineExceeded), Failed: true}, false},
		{"a transaction past the limits", kv.Done{Err: fmt.Errorf("commit: %w", kv.ErrTooLarge), Failed: true}, false},
	} {
		if got := kvFailure(c.d); got != c.want {
			t.Errorf("kvFailure of %s (%v): %v, want %v", c.name, c.d.Err, got, c.want)
		}
	}
}
