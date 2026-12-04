//go:build !race

package prof

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// sink holds a planted buffer past the end of the test body, as a component
// that never drops what it allocated would.
var sink []byte

// plantRetained allocates n bytes, touches every page so they are really
// committed, and keeps them in sink until the test ends.
func plantRetained(t *testing.T, n int) {
	t.Helper()

	sink = make([]byte, n)
	for i := 0; i < n; i += 4096 {
		sink[i] = 1
	}
	t.Cleanup(func() { sink = nil })
}

func TestWatchFailsOnRetainedHeap(t *testing.T) {
	rec := newRecorder(t)

	Watch(rec, Options{})
	plantRetained(t, 64<<20)
	rec.finish()

	if !rec.Failed() {
		t.Fatal("64 MiB still reachable at the end of the test did not fail the watch")
	}
	if !strings.Contains(rec.failure(), "heap") {
		t.Errorf("the failure does not say the heap grew:\n%s", rec.failure())
	}
	if _, err := os.Stat(filepath.Join(rec.dir, "heap.pb.gz")); err != nil {
		t.Errorf("no heap profile written: %v", err)
	}
}

func TestWatchFailsOnRetainedHeapAfterEarlierGarbage(t *testing.T) {
	garbage := make([]byte, 64<<20)
	for i := 0; i < len(garbage); i += 4096 {
		garbage[i] = 1
	}
	garbage = nil
	_ = garbage
	rec := newRecorder(t)

	Watch(rec, Options{})
	plantRetained(t, 64<<20)
	rec.finish()

	if !rec.Failed() {
		t.Fatal("64 MiB retained by the test did not fail the watch when 64 MiB of garbage preceded it")
	}
}

func TestWatchHeapSlackAllowsGrowthWithinIt(t *testing.T) {
	rec := newRecorder(t)

	Watch(rec, Options{HeapSlack: 128 << 20})
	plantRetained(t, 64<<20)
	rec.finish()

	if rec.Failed() {
		t.Fatalf("64 MiB retained under a 128 MiB slack failed the watch:\n%s", rec.failure())
	}
}

// TestLiveHeapSeesARetainedAllocation: LiveHeap counts what a live buffer
// holds and only that, so a check measuring a structure's heap reads a real
// figure. Two ways it can go wrong, each caught by one side of the bound:
// the wrong statistic — one that counts what was ever allocated, not what is
// still reachable — shows once the 16 MiB of garbage that dies between the
// two reads lands inside the difference; a missing collection leaves the
// garbage uncounted too, by the same 16 MiB. The upper bound holds room for
// the collection's own movement around the buffer, a pointer-holding live
// object dying between the two reads, and nothing more.
func TestLiveHeapSeesARetainedAllocation(t *testing.T) {
	before := LiveHeap()
	buf := make([]byte, 32<<20)
	garbage := make([]byte, 16<<20)
	for i := 0; i < len(garbage); i += 4096 {
		garbage[i] = 1
	}
	garbage = nil
	after := LiveHeap()
	runtime.KeepAlive(buf)
	runtime.KeepAlive(garbage)
	if d := after - before; d < 30<<20 || d > 32<<20+2<<20 {
		t.Fatalf("LiveHeap saw %d bytes at a 32 MiB buffer kept alive beside 16 MiB of garbage dropped", d)
	}
}

// heldByCleanup is what the child test's cleanup closes over: enough that
// the watch's heap check fails while the cleanup still holds it.
const heldByCleanup = 64 << 20

// childCleanup runs, in a fresh process, a watched test whose cleanup closes
// over heldByCleanup bytes, registered through Cleanup when through is set
// and through t.Cleanup otherwise. The real testing package runs the
// cleanups, since what it keeps after a cleanup has run is what is checked;
// a recorder would keep what it chose.
func childCleanup(t *testing.T, name string, through bool) (out []byte, failed bool) {
	t.Helper()

	if os.Getenv("PROF_CLEANUP_CHILD") != "" {
		Watch(t, Options{})
		held := make([]byte, heldByCleanup)
		for i := 0; i < len(held); i += 4096 {
			held[i] = 1
		}
		hold := func() { runtime.KeepAlive(held) }
		if through {
			Cleanup(t, hold)
		} else {
			t.Cleanup(hold)
		}
		return nil, false
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+name+"$", "-test.timeout=0")
	cmd.Env = append(os.Environ(), "PROF_CLEANUP_CHILD=1")
	out, err := cmd.CombinedOutput()
	return out, err != nil
}

// A cleanup registered through Cleanup holds nothing once it has run, so a
// watched test whose stop closes over a large structure passes the heap
// check.
func TestCleanupLetsGoOnceItHasRun(t *testing.T) {
	out, failed := childCleanup(t, "TestCleanupLetsGoOnceItHasRun", true)
	if failed {
		t.Fatalf("a watched test whose cleanup, registered through Cleanup, held %d bytes failed:\n%s", heldByCleanup, out)
	}
}

// decision: a plain t.Cleanup keeps what it closes over reachable at the
// watch's check, which is why Cleanup exists. When this fails, the testing
// package lets go of a cleanup once it has run, and Cleanup can go.
func TestAPlainCleanupHoldsOnAfterItRuns(t *testing.T) {
	out, failed := childCleanup(t, "TestAPlainCleanupHoldsOnAfterItRuns", false)
	if os.Getenv("PROF_CLEANUP_CHILD") != "" {
		return
	}
	if !failed || !strings.Contains(string(out), "live heap grew") {
		t.Fatalf("a watched test whose plain t.Cleanup held %d bytes passed the heap check, want it to fail on the heap:\n%s", heldByCleanup, out)
	}
}
