package node_test

import (
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// failFirstFill starts a seamed node with the pool's first spare make held,
// arms rules on the seam, then lets the make run into them.
func failFirstFill(t *testing.T, rules ...kit.Rule) (*nodetest.Harness, *kit.Seam) {
	t.Helper()
	h, seam := seamed(t, 0)
	held := seam.HoldFirst(t, kit.OpCreate, "*.spare.tmp")
	startedUnready(t, h)
	t.Cleanup(held.Release)
	select {
	case <-held.Reached():
	case <-time.After(30 * time.Second):
		t.Fatal("the pool's first make never reached the seam")
	}
	if err := seam.Schedule(rules...); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	held.Release()
	return h, seam
}

// journalState is the read-only flag, the content spares and the conditions
// of the node's one journal.
func journalState(h *nodetest.Harness) (readOnly bool, spares int, conds []string) {
	for _, js := range h.Node().Engine().Stats().Journals {
		if js.Stats != nil {
			readOnly = js.Stats.ReadOnly.ReadOnly
			spares = js.Stats.Spares
		}
		for _, c := range js.Conditions {
			conds = append(conds, c.Name)
		}
	}
	return readOnly, spares, conds
}

// journalCondition returns the node's one journal condition named name.
func journalCondition(h *nodetest.Harness, name string) (engine.Condition, bool) {
	for _, js := range h.Node().Engine().Stats().Journals {
		for _, c := range js.Conditions {
			if c.Name == name {
				return c, true
			}
		}
	}
	return engine.Condition{}, false
}

// stuckStarting polls readiness for 10 s of real time, advancing the node's
// clock 10 s per poll so any timer of the node's could fire, and fails if it
// never leaves starting.
func stuckStarting(t *testing.T, h *nodetest.Harness, what string) {
	t.Helper()
	api, _ := h.Node().Addrs()
	deadline := time.Now().Add(10 * time.Second)
	polls := 0
	for {
		got := get(t, api, "/health/ready")
		if got != starting {
			t.Logf("%s: readiness left starting: %+v", what, got)
			return
		}
		if time.Now().After(deadline) {
			ro, spares, conds := journalState(h)
			t.Fatalf("%s: readiness after %d polls and %v of node clock: got %+v, want it out of starting; "+
				"engine SparesReady=%v, journal read-only=%v, content spares=%d, conditions=%v",
				what, polls, time.Duration(polls)*10*time.Second, got,
				h.Node().Engine().SparesReady(), ro, spares, conds)
		}
		polls++
		h.Clock().Advance(10 * time.Second)
		time.Sleep(50 * time.Millisecond)
	}
}

// A journal that turns read-only before its pool's first fill ends makes no
// more spares, so the node must not wait on them: it leaves starting, and
// journal_read_only names the state.
func TestReadinessLeavesStartingOnceTheJournalTurnsReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		rule kit.Rule
	}{
		{"EROFS on the spare's create", kit.Failing(kit.OpCreate, "*.spare.tmp", 0, syscall.EROFS)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := failFirstFill(t, tc.rule)
			deadline := time.Now().Add(30 * time.Second)
			for {
				if ro, _, _ := journalState(h); ro {
					break
				}
				if time.Now().After(deadline) {
					ro, spares, conds := journalState(h)
					t.Fatalf("the journal never turned read-only: read-only=%v spares=%d conditions=%v", ro, spares, conds)
				}
				time.Sleep(10 * time.Millisecond)
			}
			stuckStarting(t, h, "a journal read-only before its first fill")
			if _, ok := journalCondition(h, "journal_read_only"); !ok {
				t.Errorf("the journal's conditions do not name journal_read_only: %+v", h.Node().Engine().Stats().Journals)
			}
		})
	}
}

// A first fill that keeps failing names its error in journal_spares_unready
// while the node stays starting; once the device recovers, the pool's timed
// retry makes the spares, the condition clears and readiness leaves starting.
func TestFirstFillFailureNamesItsErrorUntilItRecovers(t *testing.T) {
	h, seam := failFirstFill(t, kit.Failing(kit.OpCreate, "*.spare.tmp", 0, syscall.EIO))

	deadline := time.Now().Add(30 * time.Second)
	for {
		if c, ok := journalCondition(h, "journal_spares_unready"); ok {
			if !errors.Is(c.Cause, syscall.EIO) {
				t.Fatalf("journal_spares_unready cause = %v, want the EIO", c.Cause)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the failed first fill raised no journal_spares_unready: %+v", h.Node().Engine().Stats().Journals)
		}
		time.Sleep(10 * time.Millisecond)
	}
	api, _ := h.Node().Addrs()
	if got := get(t, api, "/health/ready"); got != starting {
		t.Fatalf("readiness with the first fill failing: got %+v, want %+v", got, starting)
	}

	// The device recovers: the next timed retry makes the spares.
	if err := seam.Schedule(); err != nil {
		t.Fatalf("clear the fault: %v", err)
	}
	stuckStarting(t, h, "a node whose first fill failed until its device recovered")
	if c, ok := journalCondition(h, "journal_spares_unready"); ok {
		t.Fatalf("journal_spares_unready still raised after the fill recovered: %+v", c)
	}
}

// A first make that fails once, on a device that then recovers, must not hold
// the node at starting: an unready node takes no traffic, so no take kicks
// the pool again, and nothing else retries the make.
func TestReadinessLeavesStartingAfterAFailedFirstMake(t *testing.T) {
	for _, tc := range []struct {
		name string
		rule kit.Rule
	}{
		{"EIO on the spare's create", kit.Failing(kit.OpCreate, "*.spare.tmp", 1, syscall.EIO)},
		{"EMFILE on the spare's create", kit.Failing(kit.OpCreate, "*.spare.tmp", 1, syscall.EMFILE)},
		{"one directory sync refused", kit.Failing(kit.OpSyncDir, "*", 1, syscall.EIO)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := failFirstFill(t, tc.rule)
			stuckStarting(t, h, "a node whose pool's first make failed once")
		})
	}
}
