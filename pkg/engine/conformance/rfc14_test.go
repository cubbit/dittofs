//go:build engine_conformance

package conformance

import (
	"bytes"
	"testing"
)

// RFC 14's rows the engine layer checks, through the fixture's open-state
// table.

// L9: an open and a lock held on a file never stop its extent's eviction or
// the reclamation of its segments (RFC 14 §9.3). The file is evicted by the
// engine's own loop on occupancy, as TestRFC8B_OccupancyTriggersEviction
// fills the journal, never by the fixture's Evict.
func TestRFC14_L9(t *testing.T) {
	f := offloadFixture(t, atRowMax())
	_, id := f.File("held")
	p := pattern(fileSize, 470)
	write(t, f, id, 0, p)
	ageOut(f)
	offPass(t, f)
	if len(f.Offloaded(id)) == 0 {
		t.Fatal("the held file is not offloaded; the row needs its extent evictable")
	}
	f.HoldOpenAndLock(id, pageSize)
	freed := journalOf(t, f).Counters.FreedBytes

	fillWithFilled(t, f)
	_, next := f.File("next")
	settled(t, "the held file's extent is evicted", func() bool {
		_ = boundedWrite(t, f, f.Share.ID, next, 0, pattern(fileSize, 471))
		return len(f.Offloaded(id)) == 0
	})
	if got := journalOf(t, f).Counters.FreedBytes; got <= freed {
		t.Errorf("the journal freed %d bytes, want above %d: the held file's segments were not reclaimed", got, freed)
	}
	if got := read(t, f, id, 0, int(fileSize)); !bytes.Equal(got, p) {
		t.Error("the held file reads other than its bytes after its eviction")
	}
}
