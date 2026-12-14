//go:build engine_conformance || engine_offload

package conformance

import (
	"testing"
	"time"
)

const (
	// backstop bounds every wait on an event, so a row whose event never
	// comes fails naming it rather than hanging.
	backstop = time.Minute
	// settleBound bounds eventually's poll of a condition: the engine_conformance
	// rows' own bound, which they grade by and which stays theirs.
	settleBound = 10 * time.Second
)

// eventually waits, in real time, for cond to hold, failing the row naming
// what never did once settleBound passes: what the engine's own goroutines do
// after the test clock moves happens in real time.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(settleBound); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, settleBound)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
