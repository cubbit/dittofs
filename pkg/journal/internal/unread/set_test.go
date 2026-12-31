package unread

import (
	"math/rand"
	"reflect"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

func TestTwoRecordsKeepSegmentSuspect(t *testing.T) {
	s := New(kit.NewStopwatchClock())
	s.mark(Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 0, Len: 10}, Kind: Content})
	s.mark(Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 64, Len: 20}, Kind: HeaderOnly})

	want := []core.SegmentRange{{Segment: 7, Off: 0, Len: 10}, {Segment: 7, Off: 64, Len: 20}}
	if got := s.Ranges(7); !reflect.DeepEqual(got, want) {
		t.Errorf("Ranges(7) after two marks = %v, want %v", got, want)
	}
	wantRefs := []Ref{{SegmentRange: want[0], Kind: Content}, {SegmentRange: want[1], Kind: HeaderOnly}}
	if got := s.Refs(7); !reflect.DeepEqual(got, wantRefs) {
		t.Errorf("Refs(7) after two marks = %v, want %v", got, wantRefs)
	}

	s.clear(Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 0, Len: 10}, Kind: Content})
	if got := s.Suspect(7); !got {
		t.Errorf("Suspect(7) with one record still unread = %v, want true", got)
	}
	if got := s.SuspectSegments(); got != 1 {
		t.Errorf("SuspectSegments() with one record left = %d, want 1", got)
	}

	s.clear(Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 64, Len: 20}, Kind: HeaderOnly})
	if got := s.Suspect(7); got {
		t.Errorf("Suspect(7) after clearing both records = %v, want false", got)
	}
	if got := s.SuspectSegments(); got != 0 {
		t.Errorf("SuspectSegments() after clearing both records = %d, want 0", got)
	}
}

func TestFastPathsAndCountersStayBalanced(t *testing.T) {
	s := New(kit.NewStopwatchClock())
	id := core.NewFileID([16]byte{9})
	const tag = core.ShareTag(3)
	content := Ref{SegmentRange: core.SegmentRange{Segment: 1, Off: 0, Len: 8}, Kind: Content, File: id, Direct: true}
	header := Ref{SegmentRange: core.SegmentRange{Segment: 1, Off: 64, Len: 8}, Kind: HeaderOnly, File: id}
	forget := Ref{SegmentRange: core.SegmentRange{Segment: 2, Off: 0, Len: 8}, Kind: HeaderOnly, Tag: tag}

	if s.FilesUnread(id) || s.TagsUnread(tag) || s.Direct(content) || s.Unread(content) || s.Gated(content) || len(s.ContentRefs(id)) != 0 {
		t.Fatal("an empty set reported a gate")
	}

	s.Mark(content)
	if !s.Direct(content) || !s.Unread(content) || !s.Gated(content) {
		t.Fatalf("a marked content ref: direct %v unread %v gated %v, want all true", s.Direct(content), s.Unread(content), s.Gated(content))
	}
	if got := s.ContentRefs(id); len(got) != 1 || got[0].Segment != content.Segment || got[0].Off != content.Off || got[0].Kind != content.Kind {
		t.Fatalf("ContentRefs = %v, want the marked ref at (%d, %d)", got, content.Segment, content.Off)
	}
	s.Verify(content)
	if s.Unread(content) || !s.Gated(content) {
		t.Fatalf("a verified ref: unread %v gated %v, want false and true", s.Unread(content), s.Gated(content))
	}
	s.Clear(content)
	if s.Gated(content) || s.Unread(content) || len(s.ContentRefs(id)) != 0 {
		t.Fatal("a cleared content ref still answers gated, unread or present")
	}

	s.Mark(header)
	if !s.FilesUnread(id) || s.TagsUnread(tag) {
		t.Fatalf("a marked header-only file ref: file %v tag %v, want true and false", s.FilesUnread(id), s.TagsUnread(tag))
	}
	s.SetPending(id, true)
	s.SetPending(id, true)
	if !s.FilesUnread(id) {
		t.Fatal("the pending gate left the file unread")
	}
	s.SetPending(id, false)
	if !s.FilesUnread(id) {
		t.Fatal("clearing pending dropped the file's own gate")
	}
	s.Clear(header)
	if s.FilesUnread(id) {
		t.Fatal("a cleared header-only ref still gates its file")
	}
	s.SetPending(id, true)
	if !s.FilesUnread(id) {
		t.Fatal("SetPending alone did not gate the file")
	}
	s.SetPending(id, false)
	if s.FilesUnread(id) {
		t.Fatal("cleared pending still gates the file")
	}

	s.Mark(forget)
	if !s.TagsUnread(tag) {
		t.Fatal("a marked forget ref did not gate its tag")
	}
	s.Clear(forget)
	if s.TagsUnread(tag) {
		t.Fatal("a cleared forget ref still gates its tag")
	}

	// A later mark filling the File of a tag-gated header-only ref moves the
	// gate from the tag to the file and drops the tag gate with the ref.
	s.Mark(Ref{SegmentRange: core.SegmentRange{Segment: 3, Off: 0, Len: 8}, Kind: HeaderOnly, Tag: tag})
	if !s.TagsUnread(tag) || s.FilesUnread(id) {
		t.Fatalf("the tag-gated ref: tag %v file %v, want true and false", s.TagsUnread(tag), s.FilesUnread(id))
	}
	filled := Ref{SegmentRange: core.SegmentRange{Segment: 3, Off: 0, Len: 8}, Kind: HeaderOnly, File: id, Tag: tag}
	s.Mark(filled)
	if !s.FilesUnread(id) || s.TagsUnread(tag) {
		t.Fatalf("the filled ref: file %v tag %v, want true and false", s.FilesUnread(id), s.TagsUnread(tag))
	}
	s.Clear(filled)
	if s.FilesUnread(id) || s.TagsUnread(tag) {
		t.Fatalf("the cleared filled ref: file %v tag %v, want both false", s.FilesUnread(id), s.TagsUnread(tag))
	}
}

func TestMarkTwiceCountsOnce(t *testing.T) {
	s := New(kit.NewStopwatchClock())
	ref := Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 32, Len: 8}, Kind: Content}
	s.mark(ref)
	s.mark(ref)

	if got := len(s.Ranges(7)); got != 1 {
		t.Errorf("len(Ranges(7)) after marking the same ref twice = %d, want 1", got)
	}
	if got := s.SuspectSegments(); got != 1 {
		t.Errorf("SuspectSegments() after marking the same ref twice = %d, want 1", got)
	}
}

func TestRetiredDropsEntriesAndGauge(t *testing.T) {
	s := New(kit.NewStopwatchClock())
	seven := Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 0, Len: 10}, Kind: Content}
	eight := Ref{SegmentRange: core.SegmentRange{Segment: 8, Off: 16, Len: 20}, Kind: HeaderOnly}
	s.mark(seven)
	s.mark(eight)

	s.Retired(7)
	if got := s.Unread(seven); got {
		t.Errorf("Unread(segment 7's ref) after Retired(7) = %v, want false", got)
	}
	if got := s.Unread(eight); !got {
		t.Errorf("Unread(segment 8's ref) after Retired(7) = %v, want true", got)
	}
	if got := s.SuspectSegments(); got != 1 {
		t.Errorf("SuspectSegments() after Retired(7) = %d, want 1 (segment 8 unread)", got)
	}

	s.Retired(99)
	if got := s.SuspectSegments(); got != 1 {
		t.Errorf("SuspectSegments() after Retired(99) = %d, want 1 (nothing to drop)", got)
	}
	if got := s.Unread(eight); !got {
		t.Errorf("Unread(segment 8's ref) after Retired(99) = %v, want true", got)
	}
}

func TestRangesIsACopy(t *testing.T) {
	s := New(kit.NewStopwatchClock())
	s.mark(Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 0, Len: 10}, Kind: Content})
	s.mark(Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 64, Len: 20}, Kind: HeaderOnly})

	got := s.Ranges(7)
	got[0].Len = 999
	grown := append(got, core.SegmentRange{})
	grown[1].Len = 777

	want := []core.SegmentRange{{Segment: 7, Off: 0, Len: 10}, {Segment: 7, Off: 64, Len: 20}}
	if again := s.Ranges(7); !reflect.DeepEqual(again, want) {
		t.Errorf("Ranges(7) after mutating an earlier result = %v, want %v", again, want)
	}
}

func TestGaugeMatchesDistinctSegmentsConcurrently(t *testing.T) {
	const goroutines, segments = 8, 16
	s := New(kit.NewStopwatchClock())

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(g) + 1))
			for i := 0; i < 1000; i++ {
				seg := core.SegmentID(1 + rng.Intn(segments))
				ref := Ref{SegmentRange: core.SegmentRange{Segment: seg, Off: int64(8 * rng.Intn(32))}}
				switch rng.Intn(3) {
				case 0:
					s.mark(ref)
				case 1:
					s.clear(ref)
				case 2:
					s.Suspect(seg)
				}
			}
		}(g)
	}
	wg.Wait()

	want := 0
	for seg := 1; seg <= segments; seg++ {
		if len(s.Ranges(core.SegmentID(seg))) > 0 {
			want++
		}
	}
	if got := s.SuspectSegments(); got != want {
		t.Errorf("SuspectSegments() = %d, want %d distinct segments holding entries", got, want)
	}
}

// TestSuspectSegmentsAllocatesNothing guards against an allocating read: a
// locked int fetch the gauge stops being would show up as a per-call
// allocation on every poller. It cannot catch a walk — ranging a map
// allocates nothing — so the maintained-value rule is covered by the
// distinct-segments test above instead.
func TestSuspectSegmentsAllocatesNothing(t *testing.T) {
	s := New(kit.NewStopwatchClock())
	for seg := 0; seg < 100; seg++ {
		for off := int64(0); off < 1000; off++ {
			s.mark(Ref{SegmentRange: core.SegmentRange{Segment: core.SegmentID(seg + 1), Off: off * 64, Len: 32}})
		}
	}

	allocs := testing.AllocsPerRun(100, func() { _ = s.SuspectSegments() })
	if allocs != 0 {
		t.Errorf("SuspectSegments() allocates %v times per call, want 0", allocs)
	}
}

func TestMarkKeepsAKnownFile(t *testing.T) {
	s := New(kit.NewStopwatchClock())
	rng := core.SegmentRange{Segment: 7, Off: 32, Len: 8}
	file := core.NewFileID([16]byte{1})
	s.mark(Ref{SegmentRange: rng, Kind: Content})
	s.mark(Ref{SegmentRange: rng, Kind: Content, File: file})
	if got := s.Refs(7)[0].File; got != file {
		t.Errorf("File after a later mark carrying one = %v, want %v", got, file)
	}
	s.mark(Ref{SegmentRange: rng, Kind: Content})
	if got := s.Refs(7)[0].File; got != file {
		t.Errorf("File after a mark carrying none = %v, want %v kept", got, file)
	}
}

// TestFilesNamesEachUnreadFileOnce holds that Files names a file with two
// header-only records once, and leaves out a file whose content alone is
// unread, a record that names no file and another share's.
func TestFilesNamesEachUnreadFileOnce(t *testing.T) {
	s := New(kit.NewStopwatchClock())
	twice, content, other := core.NewFileID([16]byte{1}), core.NewFileID([16]byte{2}), core.NewFileID([16]byte{3})
	for i, ref := range []Ref{
		{Kind: HeaderOnly, File: twice, Tag: 1},
		{Kind: HeaderOnly, File: twice, Tag: 1},
		{Kind: Content, File: content, Tag: 1},
		{Kind: HeaderOnly, Tag: 1},
		{Kind: HeaderOnly, File: other, Tag: 2},
	} {
		ref.SegmentRange = core.SegmentRange{Segment: 7, Off: int64(i) * 64, Len: 8}
		s.mark(ref)
	}
	if got, want := s.Files(1), []core.FileID{twice}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files(1) = %v, want %v", got, want)
	}
}

// TestAReFailedVerifiedRecordIsSuspectAgain holds that a read failing after
// the record read puts it back in the suspect count: the gate stood
// throughout, but the segment holds a record no read returned again.
func TestAReFailedVerifiedRecordIsSuspectAgain(t *testing.T) {
	s := New(kit.NewStopwatchClock())
	ref := Ref{SegmentRange: core.SegmentRange{Segment: 7, Off: 0, Len: 10}, Kind: Content}
	s.mark(ref)
	s.Verify(ref)
	if got := s.SuspectSegments(); got != 0 {
		t.Fatalf("SuspectSegments after the verifying read = %d, want 0", got)
	}
	s.mark(ref)
	if got := s.SuspectSegments(); got != 1 {
		t.Errorf("SuspectSegments after the read failed again = %d, want 1", got)
	}
	if !s.Suspect(7) || !s.Holds(7) || !s.Unread(ref) {
		t.Errorf("the re-failed record is suspect %v holds %v unread %v, want all true", s.Suspect(7), s.Holds(7), s.Unread(ref))
	}
}
