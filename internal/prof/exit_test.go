package prof

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestFinishedGoroutine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stack string
		want  bool
	}{
		{
			name:  "goexit1",
			stack: "goroutine 6 [runnable]:\nruntime.goexit1()\n\t/usr/local/go/src/runtime/proc.go:4475 +0xb4\nruntime.goexit({})\n\t/usr/local/go/src/runtime/asm_arm64.s:1448 +0x8\n",
			want:  true,
		},
		{
			name:  "goexit",
			stack: "goroutine 6 [runnable]:\nruntime.goexit({})\n\t/usr/local/go/src/runtime/asm_arm64.s:1448 +0x8\n",
			want:  true,
		},
		{
			name:  "bare goexit",
			stack: "goroutine 6 [runnable]:\ngoexit({})\n\t/usr/local/go/src/runtime/asm_arm64.s:1448 +0x8\n",
			want:  true,
		},
		{
			name:  "live",
			stack: "goroutine 7 [chan receive]:\nexample.com/user.leak()\n\t/tmp/x.go:1 +0x1\n",
		},
		{
			name:  "Goexit running defers",
			stack: "goroutine 7 [running]:\nruntime.Goexit()\n\t/usr/local/go/src/runtime/panic.go:690 +0x1\n",
		},
		{
			name:  "user function named goexit",
			stack: "goroutine 7 [runnable]:\nexample.com/user.goexit()\n\t/tmp/x.go:1 +0x1\n",
		},
		{
			name:  "header only",
			stack: "goroutine 7 [runnable]:\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := finishedGoroutine(tc.stack); got != tc.want {
				t.Fatalf("finishedGoroutine() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLeakedFromSkipsFinishedGoroutines(t *testing.T) {
	before := map[uint64]struct{}{1: {}}
	current := map[uint64]string{
		1: "goroutine 1 [running]:\nexample.com/user.main()\n\t/tmp/x.go:1 +0x1\n",
		2: "goroutine 2 [runnable]:\nruntime.goexit1()\n\t/usr/local/go/src/runtime/proc.go:4475 +0xb4\n",
		3: "goroutine 3 [chan receive]:\nexample.com/user.leak()\n\t/tmp/x.go:2 +0x1\n",
	}

	got := leakedFrom(before, current)
	if len(got) != 1 || !strings.Contains(got[0], "user.leak") {
		t.Fatalf("leakedFrom() = %q, want only the live goroutine", got)
	}
}

func blockInFinalizer(release <-chan struct{}, started chan<- struct{}) {
	x := new(struct{ pad [64]byte })
	runtime.SetFinalizer(x, func(any) {
		close(started)
		<-release
	})
}

func blockInCleanup(release <-chan struct{}, started chan<- struct{}) {
	x := new(struct{ pad [64]byte })
	runtime.AddCleanup(x, func(struct{}) {
		close(started)
		<-release
	}, struct{}{})
}

// startLeakInFinalizer leaves an object whose finalizer starts a goroutine of
// the test's own, which the watch must still report.
func startLeakInFinalizer(release <-chan struct{}, started chan<- struct{}) {
	x := new(struct{ pad [64]byte })
	runtime.SetFinalizer(x, func(any) {
		go plantedLeak(release)
		close(started)
	})
}

// TestWatchCountsAGoroutineAFinalizerStarted checks that a goroutine a
// finalizer starts is the test's own and is still reported: the exemption
// covers only goroutines that have already returned from their entry
// function.
func TestWatchCountsAGoroutineAFinalizerStarted(t *testing.T) {
	shortSettle(t)
	release := make(chan struct{})
	started := make(chan struct{})
	t.Cleanup(func() { close(release) })
	rec := newRecorder(t)

	Watch(rec, Options{})
	startLeakInFinalizer(release, started)
	runtime.GC()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the runtime never ran the finalizer")
	}
	rec.finish()

	if !rec.Failed() {
		t.Fatal("a goroutine the finalizer started did not fail the watch")
	}
	if !strings.Contains(rec.failure(), "plantedLeak") {
		t.Errorf("the failure does not name the leaked goroutine:\n%s", rec.failure())
	}
}

// TestWatchCountsARuntimeCallbackThatOutlivesTheTest checks the other side of
// the exemption: the runtime's finalizer and cleanup goroutines are exempt only
// once they have finished. While one runs a callback it runs the test's own
// work, and a callback still running at the end is reported.
func TestWatchCountsARuntimeCallbackThatOutlivesTheTest(t *testing.T) {
	for _, tc := range []struct {
		name string
		arm  func(release <-chan struct{}, started chan<- struct{})
		want string
	}{
		{name: "finalizer", arm: blockInFinalizer, want: "runtime.runFinalizers"},
		{name: "cleanup", arm: blockInCleanup, want: "runtime.runCleanups"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortSettle(t)
			release := make(chan struct{})
			started := make(chan struct{})
			t.Cleanup(func() { close(release) })
			rec := newRecorder(t)

			Watch(rec, Options{})
			tc.arm(release, started)
			runtime.GC()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("the runtime never ran the callback")
			}
			rec.finish()

			if !rec.Failed() {
				t.Fatal("a runtime callback still running at the end did not fail the watch")
			}
			if !strings.Contains(rec.failure(), tc.want) {
				t.Errorf("the failure does not name the runtime callback goroutine:\n%s", rec.failure())
			}
		})
	}
}
