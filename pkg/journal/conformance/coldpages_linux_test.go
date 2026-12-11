//go:build journal_conformance && linux

package conformance

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// wallClock is the wall clock a journal opened outside the fixture runs on.
type wallClock struct{ origin time.Time }

func (wallClock) Now() time.Time           { return time.Now() }
func (c wallClock) Elapsed() time.Duration { return time.Since(c.origin) }
func (wallClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// TestColdSpareReadAhead checks that a stream opening a segment whose pages
// the cache dropped asks the platform for the whole segment ahead of its
// records: a journal over the platform's own storage, its spares evicted, as
// age, memory pressure or a restart leaves them, takes one small record, and
// every page of the segment the record opened comes into the cache, where a
// write alone brings in only the pages it touches. The journal is opened
// directly, not through the fixture, whose crash-simulating seam passes no
// read-ahead hint to the files under it. The hint is asynchronous, so the
// count is polled until whole, with one generous backstop.
func TestColdSpareReadAhead(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const segCap = 4 << 20

	dir := t.TempDir()
	var spares journaltest.SparesWait
	set := journal.Settings{Streams: 1}
	journaltest.SetSegmentCap(&set, segCap)
	opts := []journal.Option{
		journal.WithClock(wallClock{origin: time.Now()}),
		journal.WithSettings(set),
		journaltest.WithSparesReady(&spares),
		journaltest.SuitableMount(),
	}
	install := journal.InstallationID{'c', 'o', 'l', 'd'}
	id, err := journal.Init(t.Context(), dir, install, opts...)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	j, err := journal.Open(t.Context(), dir, journal.Version{}, id, nil, opts...)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if err := j.SetVersionLimit(journal.Version{Counter: 1 << 62}); err != nil {
		t.Fatalf("SetVersionLimit: %v", err)
	}
	if err := spares.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	h, err := j.Share(journaltest.Tag(0), 0, journal.Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// The precondition: a filesystem whose pages FADV_DONTNEED cannot drop,
	// tmpfs among them, leaves the hint nothing to prove. The pool conditions
	// its spares in the background, and a page its zeros dirtied drops only
	// once they are synced, so the eviction is retried until it holds or
	// the backstop runs out.
	evicted := time.Now().Add(30 * time.Second)
	evictPages(t, dir)
	for in, all := residentPages(t, dir); in*100 > all && time.Now().Before(evicted); in, all = residentPages(t, dir) {
		<-time.After(time.Millisecond)
		evictPages(t, dir)
	}
	if in, all := residentPages(t, dir); in*100 > all {
		t.Fatalf("%d of %d pages resident after the eviction, want at most 1%%: the check cannot see the hint; set TMPDIR to a directory on a disk-backed filesystem", in, all)
	}

	if err := journaltest.RetrySpare(func() error {
		_, err := h.WriteAt(t.Context(), journaltest.File(0), 0, make([]byte, 4096), 0)
		return err
	}); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}

	var seg string
	for _, s := range j.Inspect().Segments() {
		if !s.Sealed {
			seg = filepath.Join(dir, segmentName(s.ID))
		}
	}
	if seg == "" {
		t.Fatalf("no open segment after the write: %+v", j.Inspect().Segments())
	}
	if _, err := os.Stat(seg); err != nil {
		t.Fatalf("the open segment's file: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	in, all := residentPages(t, seg)
	for in < all && time.Now().Before(deadline) {
		<-time.After(time.Millisecond)
		in, all = residentPages(t, seg)
	}
	if in < all {
		t.Fatalf("resident pages of the open segment %s after one 4 KiB write into it: got %d, want all %d", filepath.Base(seg), in, all)
	}
}
