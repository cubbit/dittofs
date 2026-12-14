//go:build engine_offload

// Under engine_offload, package conformance holds the engine's offload rows
// (RFC 8 §15): every one that fails is a known failure, listed in
// test/engine/offload-known.yaml until the epic its entry names turns it green.
package conformance

import (
	"testing"
	"time"
)

// backstop bounds every wait on an event, so a row whose event never comes
// fails naming it rather than hanging.
const backstop = time.Minute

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
