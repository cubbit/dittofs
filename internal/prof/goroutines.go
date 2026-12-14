package prof

import (
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Goroutines snapshots the goroutines running now, for a harness that checks
// goroutines alone: inside a test a Watch already covers, a second Watch would
// fail both. The function it returns waits up to wait for the goroutines
// started since to end, and returns the stacks of those still running.
func Goroutines() func(wait time.Duration) []string {
	before := goroutineIDs()

	return func(wait time.Duration) []string {
		for deadline := time.Now().Add(wait); ; time.Sleep(poll) {
			left := leakedGoroutines(before)
			if len(left) == 0 || time.Now().After(deadline) {
				return left
			}
		}
	}
}

// goroutines returns every live goroutine's stack, keyed by goroutine id.
func goroutines() map[uint64]string {
	out := make(map[uint64]string)
	for block := range strings.SplitSeq(string(dump()), "\n\n") {
		header, _, _ := strings.Cut(block, "\n")
		rest, ok := strings.CutPrefix(header, "goroutine ")
		if !ok {
			continue
		}

		idText, _, _ := strings.Cut(rest, " ")
		id, err := strconv.ParseUint(idText, 10, 64)
		if err != nil {
			continue
		}
		out[id] = block
	}

	return out
}

// goroutineIDs returns the id of every live goroutine.
func goroutineIDs() map[uint64]struct{} {
	ids := make(map[uint64]struct{})
	for id := range goroutines() {
		ids[id] = struct{}{}
	}

	return ids
}

// dump returns every goroutine's stack. The buffer grows until the dump fits:
// runtime.Stack truncates rather than reporting how much it needed, and a
// truncated dump silently drops goroutines.
func dump() []byte {
	for size := 1 << 16; ; size *= 2 {
		buf := make([]byte, size)
		if n := runtime.Stack(buf, true); n < size {
			return buf[:n]
		}
	}
}

// finishedGoroutine reports whether stack is a goroutine that has finished
// its entry function, by returning or by runtime.Goexit, and is only
// unwinding through the runtime's exit stub. The runtime may keep such a g in
// a dump until it reaps it, so a watch that counts it blames the test for a
// goroutine that cannot run again.
//
// decision: such a goroutine is not a leak, however long the runtime takes to
// reap it. Withdraw this if the runtime stops leaving finished goroutines in
// dumps.
func finishedGoroutine(stack string) bool {
	_, rest, _ := strings.Cut(stack, "\n")
	frame, _, _ := strings.Cut(rest, "\n")
	// The exit stub prints with and without the runtime package qualifier
	// depending on the toolchain.
	return strings.HasPrefix(frame, "runtime.goexit") || strings.HasPrefix(frame, "goexit(")
}

// leakedGoroutines returns the stacks of the goroutines live now that were not
// in before.
//
// decision: no live goroutine is exempt, not even one the standard library
// starts on first use and keeps for the life of the process: a test that is
// the first user of os/signal is blamed for its goroutines, and on macOS for
// its descriptors too, which no goroutine filter could excuse. Start such a
// package before the watch, in Watch itself, once a watched test needs one.
// A goroutine that has returned from its entry function is not live
// (finishedGoroutine).
func leakedGoroutines(before map[uint64]struct{}) []string {
	return leakedFrom(before, goroutines())
}

// leakedFrom is leakedGoroutines over a snapshot, so the finished-goroutine
// exemption can be tested without racing the runtime's reaper.
func leakedFrom(before map[uint64]struct{}, current map[uint64]string) []string {
	var leaked []string
	for id, stack := range current {
		if _, ok := before[id]; ok {
			continue
		}
		if finishedGoroutine(stack) {
			continue
		}
		leaked = append(leaked, stack)
	}
	return leaked
}
