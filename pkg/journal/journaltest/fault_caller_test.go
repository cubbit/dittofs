package journaltest

import (
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/sim"
)

// The seam names the caller of each call it faults, and this package's own
// functions are those callers: the walker skips the kit frames below them, so
// a test here is the nearest a rule's Caller comes to the code it names.

// callerA opens the file, writes one byte, and closes it: a named caller
// whose package-qualified frame sits on the seam's stack at the write.
func callerA(s *kit.Seam, name string) error {
	f, err := s.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	_, err = f.WriteAt([]byte("a"), 0)
	return err
}

// callerB is callerA's second name apart, running the same operations so a
// rule armed on one caller leaves the other's calls alone.
func callerB(s *kit.Seam, name string) error {
	f, err := s.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	_, err = f.WriteAt([]byte("b"), 0)
	return err
}

// createFile creates the file the helpers write, before any fault is armed.
func createFile(t *testing.T, f *Fixture, name string) {
	t.Helper()

	if _, err := f.Seam.Create(name); err != nil {
		t.Fatalf("create of %s under no fault: got %v, want nil", name, err)
	}
}

// TestFailNextFromFailsOnlyTheNamedCallersCall checks that a fault armed on
// a caller fails that caller's next call alone: another caller's matching
// calls pass and do not consume the one-shot.
func TestFailNextFromFailsOnlyTheNamedCallersCall(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	createFile(t, f, "a")

	f.FailNextFrom("*journaltest.callerA*", kit.OpWrite, "*", 1)

	if err := callerB(f.Seam, "a"); err != nil {
		t.Fatalf("callerB's write under a fault armed on callerA: got %v, want nil", err)
	}
	if err := callerA(f.Seam, "a"); !errors.Is(err, syscall.EIO) {
		t.Fatalf("callerA's first write under the fault armed on it: got %v, want EIO", err)
	}
	if err := callerA(f.Seam, "a"); err != nil {
		t.Fatalf("callerA's second write after the one-shot fired: got %v, want nil", err)
	}
}

// TestACallSitePatternOutsideTheJournalNeverFires checks that the walk ends at
// the journal's edge: a rule naming a frame above it, a testing frame every
// call runs under, fires on nothing.
func TestACallSitePatternOutsideTheJournalNeverFires(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	createFile(t, f, "a")

	fault, err := sim.NewSchedule(1, nil, sim.Rule{
		Op: "*", Key: "*", Caller: "*testing.*",
		Action: sim.FaultAction{Err: syscall.EIO},
	})
	if err != nil {
		t.Fatalf("schedule of a rule naming testing frames: got %v, want nil", err)
	}
	f.Seam.SetFault(fault)

	if err := callerA(f.Seam, "a"); err != nil {
		t.Fatalf("callerA's write under a rule naming frames outside the journal: got %v, want nil", err)
	}
}

// writeFailer is an inline fault that fails every write. It takes no call
// sites, so the seam must consult it through At, as it did before sites.
type writeFailer struct{}

func (writeFailer) At(op string, key []byte) (delay time.Duration, tearAfter int, err error) {
	if op != kit.OpWrite {
		return 0, 0, nil
	}
	return 0, 0, syscall.EIO
}

// TestAFaultWithoutSitesStillConsultsUnchanged checks that an inline fault
// still fires across callers: the site path is for a fault that asks for it.
func TestAFaultWithoutSitesStillConsultsUnchanged(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	createFile(t, f, "a")

	f.Seam.SetFault(writeFailer{})

	if err := callerA(f.Seam, "a"); !errors.Is(err, syscall.EIO) {
		t.Fatalf("callerA's write under the inline fault: got %v, want EIO", err)
	}
	if err := callerB(f.Seam, "a"); !errors.Is(err, syscall.EIO) {
		t.Fatalf("callerB's write under the inline fault: got %v, want EIO", err)
	}
}

// TestFaultFiredReportsWhetherTheArmedFaultHasActed checks the answer a row
// discriminates a proven steal on: false after the arm and over another
// caller's passing call, true once the armed fault has answered a call, and
// true still after the seam's fault is cleared, for a row that asks after a
// pass that must not meet the arm. The cleared answer also pins the reference
// FailNext keeps: either arm answers what it armed, and FailNext's own arm
// answers over the call it fails.
func TestFaultFiredReportsWhetherTheArmedFaultHasActed(t *testing.T) {
	f := bareFixture(t, nil, FixtureSegmentCap, nil)
	createFile(t, f, "a")

	f.FailNextFrom("*journaltest.callerA*", kit.OpWrite, "*", 1)

	if f.FaultFired() {
		t.Fatal("FaultFired after the arm, before any call: got true, want false")
	}
	if err := callerB(f.Seam, "a"); err != nil {
		t.Fatalf("callerB's write under a fault armed on callerA: got %v, want nil", err)
	}
	if f.FaultFired() {
		t.Fatal("FaultFired after a call of another caller passed: got true, want false")
	}
	if err := callerA(f.Seam, "a"); !errors.Is(err, syscall.EIO) {
		t.Fatalf("callerA's write under the fault armed on it: got %v, want EIO", err)
	}
	if !f.FaultFired() {
		t.Fatal("FaultFired after the armed fault answered a call: got false, want true")
	}

	f.Seam.SetFault(nil)
	if !f.FaultFired() {
		t.Fatal("FaultFired with the seam's fault cleared: got false, want true")
	}

	f.FailNext(kit.OpWrite, "*", 1)
	if f.FaultFired() {
		t.Fatal("FaultFired right after FailNext's own arm, before a call: got true, want false")
	}
	if err := callerA(f.Seam, "a"); !errors.Is(err, syscall.EIO) {
		t.Fatalf("callerA's write under FailNext's arm: got %v, want EIO", err)
	}
	if !f.FaultFired() {
		t.Fatal("FaultFired after FailNext's arm failed a call: got false, want true")
	}
}
