package journal_test

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// durableFormat parses the fixture's durable format file.
func durableFormat(t *testing.T, f *journaltest.Fixture) raw.Format {
	t.Helper()
	b, err := f.Seam.Durable(format.FormatFileName)
	if err != nil {
		t.Fatalf("read the durable format file: %v", err)
	}
	ff, err := raw.ParseFormat(b)
	if err != nil {
		t.Fatalf("parse the durable format file: %v", err)
	}
	return ff
}

// firstSegment returns the name and durable bytes of the fixture's first
// segment file, in name order.
func firstSegment(t *testing.T, f *journaltest.Fixture) (string, []byte) {
	t.Helper()
	names, err := f.Seam.List()
	if err != nil {
		t.Fatalf("list the journal directory: %v", err)
	}
	slices.Sort(names)
	for _, name := range names {
		if kind, _ := format.ClassifyName(name); kind != format.NameSegment {
			continue
		}
		b, err := f.Seam.Durable(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if len(b) < format.SegmentHeaderSize || bytes.Equal(b[:format.SegmentHeaderSize], make([]byte, format.SegmentHeaderSize)) {
			continue // an untaken spare, named as a segment with a zero header
		}
		return name, b
	}
	t.Fatal("the journal holds no taken segment")
	return "", nil
}

// recordHeaderAt returns the first record header of kind in b, or fails.
func recordHeaderAt(t *testing.T, b []byte, kind format.Kind) []byte {
	t.Helper()
	for off := int64(format.SegmentHeaderSize); off+format.RecordHeaderSize <= int64(len(b)); off += format.RecordAlign {
		if string(b[off:off+4]) == "DJR1" && format.Kind(b[off+4]) == kind {
			return b[off : off+format.RecordHeaderSize]
		}
	}
	t.Fatalf("no record of kind %s in the segment", kind)
	return nil
}

// suspendedTruncateMarker returns the single truncate marker Since yields.
func suspendedTruncateMarker(t *testing.T, h *journal.Handle, id journal.FileID) journal.Change {
	t.Helper()
	var got []journal.Change
	for ch, err := range h.Since(t.Context(), id, journal.Version{}) {
		if err != nil {
			t.Fatalf("Since: %v", err)
		}
		if ch.Kind == journal.ChangeTruncate {
			got = append(got, ch)
		}
	}
	if len(got) != 1 {
		t.Fatalf("truncate markers = %+v, want one", got)
	}
	return got[0]
}

// With the installation's active journal format at version 1, a journal
// writes version-1 format files, segment headers and catalogs, keeps record
// byte 5 zero even when the call carries a suspended-times mask, and keeps
// it zero across a crash.
func TestActiveFormatVersion1WritesVersion1(t *testing.T) {
	f := journaltest.NewWithOptions(t, nil, journal.WithFormatVersion(journal.MinFormatVersion))
	id := journaltest.File(0)
	if _, err := f.Share(0).Truncate(journal.WithSuspended(t.Context(), journal.TimeModify), id, 4); err != nil {
		t.Fatalf("Truncate: %v", err)
	}

	if ff := durableFormat(t, f); ff.Version != journal.MinFormatVersion {
		t.Fatalf("format file version = %d, want %d", ff.Version, journal.MinFormatVersion)
	}
	if got := suspendedTruncateMarker(t, f.Share(0), id); got.Suspend != 0 {
		t.Errorf("live truncate marker mask = %#x, want 0 under active format version 1", got.Suspend)
	}
	_, b := firstSegment(t, f)
	if got := binary.LittleEndian.Uint16(b[4:6]); got != journal.MinFormatVersion {
		t.Errorf("segment header version = %d, want %d", got, journal.MinFormatVersion)
	}
	if got := recordHeaderAt(t, b, format.KindTruncate)[5]; got != 0 {
		t.Errorf("truncate record suspended-times mask = %#x, want 0", got)
	}

	f.Crash()
	if got := suspendedTruncateMarker(t, f.Share(0), id); got.Suspend != 0 {
		t.Errorf("replayed truncate marker mask = %#x, want 0 under active format version 1", got.Suspend)
	}
}

// With the installation's active journal format at version 2, a journal
// writes version-2 format files, segment headers and records, carrying the
// suspended-times mask in record byte 5 across a crash.
func TestActiveFormatVersion2WritesVersion2(t *testing.T) {
	f := journaltest.NewWithOptions(t, nil, journal.WithFormatVersion(journal.FormatVersion))
	id := journaltest.File(0)
	if _, err := f.Share(0).Truncate(journal.WithSuspended(t.Context(), journal.TimeModify), id, 4); err != nil {
		t.Fatalf("Truncate: %v", err)
	}

	if ff := durableFormat(t, f); ff.Version != journal.FormatVersion {
		t.Fatalf("format file version = %d, want %d", ff.Version, journal.FormatVersion)
	}
	if got := suspendedTruncateMarker(t, f.Share(0), id); got.Suspend != journal.TimeModify {
		t.Errorf("live truncate marker mask = %#x, want %#x", got.Suspend, journal.TimeModify)
	}
	_, b := firstSegment(t, f)
	if got := binary.LittleEndian.Uint16(b[4:6]); got != journal.FormatVersion {
		t.Errorf("segment header version = %d, want %d", got, journal.FormatVersion)
	}
	if got := recordHeaderAt(t, b, format.KindTruncate)[5]; got != uint8(journal.TimeModify) {
		t.Errorf("truncate record suspended-times mask = %#x, want %#x", got, journal.TimeModify)
	}

	f.Crash()
	if got := suspendedTruncateMarker(t, f.Share(0), id); got.Suspend != journal.TimeModify {
		t.Errorf("replayed truncate marker mask = %#x, want %#x", got.Suspend, journal.TimeModify)
	}
}

// The catalog a seal writes follows the active journal format version: layout
// 1 with no mask under version 1, layout 2 carrying the mask under version 2.
func TestSealedCatalogFollowsActiveFormatVersion(t *testing.T) {
	const segCap = 8 << 10
	for _, c := range []struct {
		name    string
		version uint16
		want    journal.TimeMask
		layout  uint16
	}{
		{"version 1", journal.MinFormatVersion, 0, 1},
		{"version 2", journal.FormatVersion, journal.TimeModify, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := journaltest.NewWithSegmentCapOptions(t, segCap, nil, journal.WithFormatVersion(c.version))
			f.WaitSpares()
			id := journaltest.File(0)
			if _, err := f.Share(0).Truncate(journal.WithSuspended(t.Context(), journal.TimeModify), id, 4); err != nil {
				t.Fatalf("Truncate: %v", err)
			}
			if _, err := f.Share(0).WriteAt(t.Context(), id, 0, make([]byte, segCap+1024), 0); err != nil {
				t.Fatalf("WriteAt: %v", err)
			}
			f.WaitSeals()
			f.Reopen()
			if got := f.J.Stats().Recovery.CatalogSegments; got == 0 {
				t.Fatal("the reopened journal read no segment by its catalog")
			}

			var found bool
			names, err := f.Seam.List()
			if err != nil {
				t.Fatalf("list the journal directory: %v", err)
			}
			for _, name := range names {
				kind, segID := format.ClassifyName(name)
				if kind != format.NameSegment {
					continue
				}
				b, err := f.Seam.Durable(name)
				if err != nil {
					t.Fatalf("read %s: %v", name, err)
				}
				ff, err := format.ReadFooter(bytes.NewReader(b), int64(len(b)), journal.JournalID(f.ID()), segID)
				if err != nil {
					continue
				}
				found = true
				trailer := len(b) - int(raw.TrailerSize)
				if got := binary.LittleEndian.Uint16(b[trailer+4 : trailer+6]); got != c.layout {
					t.Errorf("catalog layout version = %d, want %d", got, c.layout)
				}
				var sawTruncate bool
				for _, e := range ff.Entries {
					want := journal.TimeMask(0)
					if e.Kind == format.KindTruncate {
						want = c.want
						sawTruncate = true
					}
					if e.Suspend != want {
						t.Errorf("catalog entry of kind %s mask = %#x, want %#x", e.Kind, e.Suspend, want)
					}
				}
				if !sawTruncate {
					t.Error("the sealed catalog holds no truncate entry")
				}
				break
			}
			if !found {
				t.Fatal("no sealed segment with a readable footer was found")
			}
		})
	}
}
