package prof

import "testing"

// Cleanup registers fn as tb.Cleanup does, and lets go of fn once it has run.
// The testing package keeps every cleanup that has run reachable until the
// test ends, and a watch's checks run last of all, so what a plain cleanup
// closes over, such as the whole composition a stop is given, still counts
// as live heap at the watch's check. A cleanup that closes over a large
// structure in a watched test is registered through this one.
func Cleanup(tb testing.TB, fn func()) {
	tb.Helper()
	tb.Cleanup(func() {
		run := fn
		fn = nil
		run()
	})
}
