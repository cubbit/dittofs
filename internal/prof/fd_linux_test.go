package prof

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWatchFailsOnADescriptorNumberReusedForAnotherFile(t *testing.T) {
	shortSettle(t)
	dir := t.TempDir()
	inherited, err := os.Create(filepath.Join(dir, "inherited"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inherited.Close() })
	rec := newRecorder(t)

	Watch(rec, Options{})
	fd := inherited.Fd()
	if err := inherited.Close(); err != nil {
		t.Fatal(err)
	}
	reused, err := os.Create(filepath.Join(dir, "reused"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reused.Close() })
	if reused.Fd() != fd {
		t.Fatalf("the new file opened as descriptor %d, not the closed one's %d", reused.Fd(), fd)
	}
	rec.finish()

	if !strings.Contains(rec.failure(), "reused") {
		t.Errorf("a leaked file under a number the test inherited did not fail the watch:\n%s", rec.failure())
	}
}

func TestWatchPassesAFileRemovedWhileADescriptorOpenedBeforeItHoldsIt(t *testing.T) {
	shortSettle(t)
	path := filepath.Join(t.TempDir(), "removed")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	rec := newRecorder(t)

	Watch(rec, Options{})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	rec.finish()

	if rec.Failed() {
		t.Errorf("removing a file a descriptor from before the watch holds failed the watch:\n%s", rec.failure())
	}
}

// Listeners counts a listening socket and not the connections it accepted or
// dialled to it, and goes back once the listener closes.
func TestListenersCountsListeningSocketsOnly(t *testing.T) {
	count := func(when string) int {
		t.Helper()
		n, ok := Listeners()
		if !ok {
			t.Fatalf("Listeners %s: cannot count on a platform that lists descriptors", when)
		}
		return n
	}
	before := count("before")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listening := count("with a listener open")
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	a, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	connected := count("with a connection to it")
	_ = l.Close()
	closed := count("once it closed")
	_ = c.Close()
	_ = a.Close()

	if listening != before+1 || connected != before+1 || closed != before {
		t.Fatalf("Listeners = %d before, %d with a listener open, %d with a connection to it, %d once it closed: want %d, %d, %d, %d",
			before, listening, connected, closed, before, before+1, before+1, before)
	}
}
