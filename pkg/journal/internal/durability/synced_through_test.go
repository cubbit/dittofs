package durability

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// TestSyncedThroughNamesAFailedWindowsRecordsOwed holds SyncedThrough to a
// segment whose failed sync moved its unsynced record out of the ledger into
// a pending window: the record is still owed, so the segment answers the
// point its syncs reached, below the record, never the -1 of a segment owed
// nothing.
func TestSyncedThroughNamesAFailedWindowsRecordsOwed(t *testing.T) {
	fr := newFailRig(t, nil)
	f := file(1)
	fr.publish(t, f, 0, "aaaa")
	if _, err := fr.d.Sync(context.Background(), f); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	owed, _ := fr.publish(t, f, 8, "bbbb")

	// The worker fails the window under f's domain, so holding the domain
	// keeps the window pending, its record in it.
	taken := func() int {
		fr.domains.mu.Lock()
		defer fr.domains.mu.Unlock()
		return fr.domains.taken
	}
	unlock := fr.domains.Lock(f)
	fr.failSyncOf(t, owed.Segment, errors.New("sync boom"))
	before := taken()
	done := fr.syncAsync(context.Background(), f)
	eventually(t, "the worker to ask for f's domain", func() bool { return taken() > before })

	got := fr.d.SyncedThrough(0, owed.Segment)
	unlock()
	var se *core.SyncError
	if err := <-done; !errors.As(err, &se) {
		t.Fatalf("the Sync that met the failed window returned %v, want a SyncError", err)
	}
	fr.awaitResolved(t)

	if got < 0 || got > owed.Off {
		t.Fatalf("SyncedThrough = %d while the failed window holds the record at offset %d: want the synced point, at or below the record", got, owed.Off)
	}
}
