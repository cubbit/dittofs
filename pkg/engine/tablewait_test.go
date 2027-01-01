package engine_test

import (
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
)

// tableHeld is how long, on the engine's clock, the waiting Bind is held.
const tableHeld = 3 * time.Second

// With offload off, as on a default node, a Bind that waits for the share
// table's lock records no wait: the share_table series stays empty.
func TestBindRecordsNoTableWaitWithOffloadOff(t *testing.T) {
	u := enginetest.NewUnit(t, enginetest.UnitOptions{Unbound: true, OpenState: true})

	hold := u.E.HoldTable()
	var once sync.Once
	release := func() { once.Do(hold) }
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() { done <- u.E.Bind(t.Context(), u.Share) }()
	// With offload off nothing the engine counts shows the Bind blocked, so
	// the row waits for a goroutine blocked on the mutex in lockTable.
	blockedIn(t, "sync.(*Mutex).Lock", "(*Engine).lockTable")
	u.Clock.Advance(tableHeld)
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Bind with offload off: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the held Bind never returned once the lock was released")
	}
	if w := u.E.Stats().ShareTableLockWaits; w.Count != 0 || w.Total != 0 {
		t.Errorf("share_table waits with offload off: %d totalling %v, want none", w.Count, w.Total)
	}
}
