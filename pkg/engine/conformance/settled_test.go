//go:build engine_offload

package conformance

import (
	"testing"
	"time"
)

// settled waits, in real time, for cond to hold, failing the row naming what
// never did once the backstop passes: the offload rows' eventually, whose
// waits on a pass, a fetch or a notice may run longer than the
// engine_conformance rows' bound.
func settled(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(backstop); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, backstop)
		}
	}
}
