//go:build journal_conformance

package conformance

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// TestPlacement_ReopenKeepsAFilesStream checks the placement's durable half:
// a file's stream is chosen once, and a journal that crashed and reopened
// puts the file's next record on the stream its surviving records name, not
// on the one the room would give a file chosen afresh.
//
// The first file fills the lower stream, so the file under test places on
// the other; the reopen leaves every stream's room equal, where a file
// chosen afresh takes the lowest, so only a placement the open seeded from
// the file's records puts the second record back.
func TestPlacement_ReopenKeepsAFilesStream(t *testing.T) {
	const size = 64 << 10

	f := journaltest.New(t)

	filler := writeSynced(t, f, 0, 0, 0, 2*size)
	first := writeSynced(t, f, 0, 1, 0, size)
	want := streamOf(t, f, entryAt(t, f, first.id, 0).Location.Segment, true)
	if fillerStream := streamOf(t, f, entryAt(t, f, filler.id, 0).Location.Segment, true); want == fillerStream || want == 0 {
		t.Fatalf("precondition: the file under test is on stream %d beside the filler's %d, want a stream above 0 the filler does not hold", want, fillerStream)
	}

	f.Crash()

	second := writeSynced(t, f, 0, 1, size, size)
	got := streamOf(t, f, entryAt(t, f, second.id, size).Location.Segment, true)
	if got != want {
		t.Fatalf("after a crash and reopen the file's next record is on stream %d, want stream %d its earlier record names", got, want)
	}
	wantBytes(t, f.Share(0), first.id, 0, first.p)
	wantBytes(t, f.Share(0), second.id, size, second.p)
}
