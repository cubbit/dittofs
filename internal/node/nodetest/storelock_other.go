//go:build !(linux || darwin)

package nodetest

import "testing"

// awaitStoreUnlocked waits for nothing off Linux and macOS.
//
// decision: Windows' Badger locks its directory with an exclusive handle on
// its LOCK file, not with flock(2), whose release a reference held elsewhere
// defers past the close; no other platform runs the node's tests. Withdraw it
// if a Restart is seen refused there as "Another process is using this Badger
// database".
func (h *Harness) awaitStoreUnlocked(testing.TB) {}
