package journal_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// rebuildFixture opens a fixture journal holding one synced write, shuts it
// down and makes every read of its format file fail, the state an operator
// acknowledges before RebuildFormat. It returns the fixture and the write.
func rebuildFixture(t *testing.T) (*journaltest.Fixture, journal.FileID, []byte) {
	t.Helper()
	return rebuildFixtureWith(t)
}

// rebuildFixtureWith is rebuildFixture with opts added to the journal's
// options.
func rebuildFixtureWith(t *testing.T, opts ...journal.Option) (*journaltest.Fixture, journal.FileID, []byte) {
	t.Helper()
	f := journaltest.NewWithOptions(t, nil, opts...)
	h, id := f.Share(0), journaltest.File(0)
	p := bytes.Repeat([]byte("rebuild "), 512)
	if _, err := h.WriteAt(t.Context(), id, 0, p, 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	f.Shutdown()
	if err := f.Seam.Schedule(kit.Failing(kit.OpRead, format.FormatFileName, 0, syscall.EIO)); err != nil {
		t.Fatalf("schedule the format file's failure: %v", err)
	}
	return f, id, p
}

// takenSegments returns the names of the fixture directory's segments whose
// header slot holds a take's header, the ones a rebuild reads evidence from.
func takenSegments(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("list %s: %v", dir, err)
	}
	var out []string
	for _, e := range ents {
		if kind, _ := format.ClassifyName(e.Name()); kind != format.NameSegment {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if len(b) >= format.SegmentHeaderSize && !bytes.Equal(b[:format.SegmentHeaderSize], make([]byte, format.SegmentHeaderSize)) {
			out = append(out, e.Name())
		}
	}
	if len(out) == 0 {
		t.Fatalf("the fixture directory holds no taken segment")
	}
	return out
}

// headerSlot names segment name's header slot as an acknowledged range.
func headerSlot(name string) journal.SegmentRange {
	_, id := format.ClassifyName(name)
	return journal.SegmentRange{Segment: id, Off: 0, Len: format.SegmentHeaderSize}
}

// formatWrites counts the creations of the temporary format file, the first
// step of every whole-file replace.
func formatWrites(f *journaltest.Fixture) int {
	return f.Seam.CallsFor(kit.OpCreate, format.FormatTmpName)
}

// An unreadable format file is rebuilt from the segments that name the
// journal, and the journal then opens with its synced write readable.
func TestRebuildFormatRestoresAnUnreadableFormat(t *testing.T) {
	f, id, p := rebuildFixture(t)
	err := f.TryReopen()
	var ure *journal.UnreadableRangesError
	if !errors.As(err, &ure) || !ure.Format {
		t.Fatalf("Open over an unreadable format file returned %v, want an UnreadableRangesError naming the format file", err)
	}
	f.Shutdown()

	// A new installation, so the file read back can only be the rebuilt one.
	install := journal.InstallationID{'r', 'e', 'b', 'u', 'i', 'l', 't'}
	if err := journal.RebuildFormat(t.Context(), f.Dir, f.ID(), install, 0, nil, journal.WithStorage(f.Seam.FS())); err != nil {
		t.Fatalf("RebuildFormat: %v", err)
	}
	f.Seam.SetFault(nil)
	got, err := os.ReadFile(filepath.Join(f.Dir, format.FormatFileName))
	if err != nil {
		t.Fatalf("read the rebuilt format file: %v", err)
	}
	ff, err := format.DecodeFormatFile(got)
	if err != nil || ff.Version != format.MinFormatVersion || ff.Identity != f.ID() || ff.Installation != install {
		t.Fatalf("the rebuilt format file decodes to %+v, %v, want version %d, identity %x and installation %x", ff, err, format.MinFormatVersion, f.ID(), install)
	}
	f.Reopen()
	buf := make([]byte, len(p))
	if _, _, _, _, err := f.Share(0).ReadAt(t.Context(), id, 0, buf); err != nil || !bytes.Equal(buf, p) {
		t.Fatalf("ReadAt after the rebuild = %v, bytes match %v, want the synced write", err, bytes.Equal(buf, p))
	}
}

// A journal whose active version is 1 and whose taken segments name version 1
// has its unreadable format file rebuilt at version 1, the higher of the
// active version and the version its headers name.
func TestRebuildFormatWritesTheVersionOfItsHeaders(t *testing.T) {
	f, _, _ := rebuildFixture(t)
	for _, name := range takenSegments(t, f.Dir) {
		path := filepath.Join(f.Dir, name)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		h, err := raw.ParseSegmentHeader(b[:format.SegmentHeaderSize])
		if err != nil {
			t.Fatalf("parse %s's header: %v", name, err)
		}
		v1 := raw.SegmentHeader{Version: 1, Identity: h.Identity, ID: h.ID, Predecessor: h.Predecessor}.Bytes()
		copy(b[:format.SegmentHeaderSize], v1)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatalf("rewrite %s's header: %v", name, err)
		}
	}

	if err := journal.RebuildFormat(t.Context(), f.Dir, f.ID(), journaltest.FixtureInstall, 0, nil, journal.WithStorage(f.Seam.FS())); err != nil {
		t.Fatalf("RebuildFormat: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(f.Dir, format.FormatFileName))
	if err != nil {
		t.Fatalf("read the rebuilt format file: %v", err)
	}
	ff, err := format.DecodeFormatFile(got)
	if err != nil {
		t.Fatalf("decode the rebuilt format file: %v", err)
	}
	if ff.Version != 1 {
		t.Errorf("rebuilt format version = %d, want 1, the highest version its headers name", ff.Version)
	}
}

// A journal whose active format is version 2 and whose surviving headers all
// name version 1 has its unreadable format file rebuilt at version 2, the
// active version, and opens again.
func TestRebuildFormatWritesTheActiveVersionOverOlderHeaders(t *testing.T) {
	f, id, p := rebuildFixtureWith(t, journal.WithFormatVersion(journal.FormatVersion))
	for _, name := range takenSegments(t, f.Dir) {
		path := filepath.Join(f.Dir, name)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		h, err := raw.ParseSegmentHeader(b[:format.SegmentHeaderSize])
		if err != nil {
			t.Fatalf("parse %s's header: %v", name, err)
		}
		v1 := raw.SegmentHeader{Version: 1, Identity: h.Identity, ID: h.ID, Predecessor: h.Predecessor}.Bytes()
		copy(b[:format.SegmentHeaderSize], v1)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatalf("rewrite %s's header: %v", name, err)
		}
	}

	opts := []journal.Option{journal.WithStorage(f.Seam.FS()), journal.WithFormatVersion(journal.FormatVersion)}
	if err := journal.RebuildFormat(t.Context(), f.Dir, f.ID(), journaltest.FixtureInstall, 0, nil, opts...); err != nil {
		t.Fatalf("RebuildFormat: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(f.Dir, format.FormatFileName))
	if err != nil {
		t.Fatalf("read the rebuilt format file: %v", err)
	}
	ff, err := format.DecodeFormatFile(got)
	if err != nil {
		t.Fatalf("decode the rebuilt format file: %v", err)
	}
	if ff.Version != journal.FormatVersion {
		t.Errorf("rebuilt format version = %d, want the active version %d", ff.Version, journal.FormatVersion)
	}
	f.Seam.SetFault(nil)
	f.Reopen()
	buf := make([]byte, len(p))
	if _, _, _, _, err := f.Share(0).ReadAt(t.Context(), id, 0, buf); err != nil || !bytes.Equal(buf, p) {
		t.Fatalf("ReadAt after the rebuild = %v, bytes match %v, want the synced write", err, bytes.Equal(buf, p))
	}
}

// A segment copied in from another journal refuses the rebuild as a wrong
// mount and leaves the format file unwritten.
func TestRebuildFormatRefusesAForeignSegment(t *testing.T) {
	f, _, _ := rebuildFixture(t)
	var foreign journal.JournalID
	copy(foreign[:], "another journal")
	const id = 900000
	seg, err := f.Seam.FS().Create(format.SegmentName(id))
	if err != nil {
		t.Fatalf("create the copied-in segment: %v", err)
	}
	if _, err := seg.WriteAt(format.AppendSegmentHeader(nil, format.SegmentHeader{Identity: foreign, ID: id, Stream: 0}), 0); err != nil {
		t.Fatalf("write the copied-in segment's header: %v", err)
	}
	if err := seg.Sync(); err != nil {
		t.Fatalf("sync the copied-in segment: %v", err)
	}
	_ = seg.Close()

	before := formatWrites(f)
	err = journal.RebuildFormat(t.Context(), f.Dir, f.ID(), journaltest.FixtureInstall, 0, nil, journal.WithStorage(f.Seam.FS()))
	if !errors.Is(err, journal.ErrIdentityMismatch) {
		t.Fatalf("RebuildFormat beside a foreign segment returned %v, want the identity mismatch naming it", err)
	}
	if got := formatWrites(f); got != before {
		t.Fatalf("the refused rebuild wrote the format file %d times, want none", got-before)
	}
}

// The header rules: an unreadable header the acknowledgement does not cover
// blocks the rebuild; one it covers names nothing, so the records behind it
// decide; and where no segment names the identity the journal is lost.
func TestRebuildFormatHeaderRules(t *testing.T) {
	t.Run("an unacknowledged unreadable header blocks", func(t *testing.T) {
		f, _, _ := rebuildFixture(t)
		seg := takenSegments(t, f.Dir)[0]
		if err := f.Seam.Schedule(
			kit.Failing(kit.OpRead, format.FormatFileName, 0, syscall.EIO),
			kit.Failing(kit.OpRead, seg, 0, syscall.EIO),
		); err != nil {
			t.Fatalf("schedule: %v", err)
		}
		before := formatWrites(f)
		err := journal.RebuildFormat(t.Context(), f.Dir, f.ID(), journaltest.FixtureInstall, 0, nil, journal.WithStorage(f.Seam.FS()))
		var ure *journal.UnreadableRangesError
		if !errors.As(err, &ure) || len(ure.Ranges) != 1 || ure.Ranges[0] != headerSlot(seg) {
			t.Fatalf("RebuildFormat over an unreadable header returned %v, want an UnreadableRangesError naming %v", err, headerSlot(seg))
		}
		if got := formatWrites(f); got != before {
			t.Fatalf("the blocked rebuild wrote the format file %d times, want none", got-before)
		}
	})

	t.Run("every header acknowledged, the records name the journal", func(t *testing.T) {
		f, _, _ := rebuildFixture(t)
		segs := takenSegments(t, f.Dir)
		rules := []kit.Rule{kit.Failing(kit.OpRead, format.FormatFileName, 0, syscall.EIO)}
		var acked []journal.SegmentRange
		for _, s := range segs {
			// Only the header slot's reads fail: the first reads of each
			// segment are its header's, every attempt the bound makes, and
			// the record read after them passes.
			rules = append(rules, kit.Failing(kit.OpRead, s, 3, syscall.EIO))
			acked = append(acked, headerSlot(s))
		}
		if err := f.Seam.Schedule(rules...); err != nil {
			t.Fatalf("schedule: %v", err)
		}
		before := formatWrites(f)
		if err := journal.RebuildFormat(t.Context(), f.Dir, f.ID(), journaltest.FixtureInstall, 0, acked, journal.WithStorage(f.Seam.FS())); err != nil {
			t.Fatalf("RebuildFormat with every header acknowledged: %v", err)
		}
		if got := formatWrites(f); got != before+1 {
			t.Fatalf("the rebuild wrote the format file %d times, want once", got-before)
		}
	})

	t.Run("an acknowledged header naming the journal names nothing", func(t *testing.T) {
		f, _, _ := rebuildFixture(t)
		// Every real segment unreadable whole and its header acknowledged, so
		// none names the journal; beside them, a header-only segment whose
		// verifying header names the journal, acknowledged too.
		rules := []kit.Rule{kit.Failing(kit.OpRead, format.FormatFileName, 0, syscall.EIO)}
		var acked []journal.SegmentRange
		for _, s := range takenSegments(t, f.Dir) {
			rules = append(rules, kit.Failing(kit.OpRead, s, 0, syscall.EIO))
			acked = append(acked, headerSlot(s))
		}
		const id = 900001
		seg, err := f.Seam.FS().Create(format.SegmentName(id))
		if err != nil {
			t.Fatalf("create the header-only segment: %v", err)
		}
		if _, err := seg.WriteAt(format.AppendSegmentHeader(nil, format.SegmentHeader{Identity: f.ID(), ID: id}), 0); err != nil {
			t.Fatalf("write its header: %v", err)
		}
		_ = seg.Close()
		acked = append(acked, headerSlot(format.SegmentName(id)))
		if err := f.Seam.Schedule(rules...); err != nil {
			t.Fatalf("schedule: %v", err)
		}
		before := formatWrites(f)
		err = journal.RebuildFormat(t.Context(), f.Dir, f.ID(), journaltest.FixtureInstall, 0, acked, journal.WithStorage(f.Seam.FS()))
		if !errors.Is(err, journal.ErrNoJournal) {
			t.Fatalf("RebuildFormat whose only naming header is acknowledged returned %v, want ErrNoJournal: an acknowledged header never names the journal", err)
		}
		if got := formatWrites(f); got != before {
			t.Fatalf("the refused rebuild wrote the format file %d times, want none", got-before)
		}
	})

	t.Run("no segment names the identity", func(t *testing.T) {
		f, _, _ := rebuildFixture(t)
		var acked []journal.SegmentRange
		for _, s := range takenSegments(t, f.Dir) {
			acked = append(acked, headerSlot(s))
		}
		var lost journal.JournalID
		copy(lost[:], "a journal never here")
		before := formatWrites(f)
		err := journal.RebuildFormat(t.Context(), f.Dir, lost, journaltest.FixtureInstall, 0, acked, journal.WithStorage(f.Seam.FS()))
		if !errors.Is(err, journal.ErrNoJournal) {
			t.Fatalf("RebuildFormat where no segment names the identity returned %v, want ErrNoJournal reporting the journal lost", err)
		}
		if got := formatWrites(f); got != before {
			t.Fatalf("the refused rebuild wrote the format file %d times, want none", got-before)
		}
	})

	t.Run("a generation this binary cannot write", func(t *testing.T) {
		f, _, _ := rebuildFixture(t)
		before := formatWrites(f)
		err := journal.RebuildFormat(t.Context(), f.Dir, f.ID(), journaltest.FixtureInstall, 7, nil, journal.WithStorage(f.Seam.FS()))
		if !errors.Is(err, journal.ErrUnknownFormat) {
			t.Fatalf("RebuildFormat with generation 7 returned %v, want ErrUnknownFormat", err)
		}
		if got := formatWrites(f); got != before {
			t.Fatalf("the refused rebuild wrote the format file %d times, want none", got-before)
		}
	})
}

// A format file naming a version this binary does not read is a newer
// binary's: the rebuild refuses it with ErrUnknownFormat and never writes a
// file of its own version over it, beside segments whose headers name the
// journal.
func TestRebuildFormatLeavesANewerVersionsFile(t *testing.T) {
	f, _, _ := rebuildFixture(t)
	f.Seam.SetFault(nil)
	ff, err := f.Seam.FS().Open(format.FormatFileName)
	if err != nil {
		t.Fatalf("open the format file: %v", err)
	}
	newer := raw.Format{Version: 4, Identity: f.ID(), Installation: journaltest.FixtureInstall}.Bytes()
	if _, err := ff.WriteAt(newer, 0); err != nil {
		t.Fatalf("write the newer format file: %v", err)
	}
	if err := errors.Join(ff.Sync(), ff.Close()); err != nil {
		t.Fatalf("sync the newer format file: %v", err)
	}

	before := formatWrites(f)
	err = journal.RebuildFormat(t.Context(), f.Dir, f.ID(), journaltest.FixtureInstall, 0, nil, journal.WithStorage(f.Seam.FS()))
	if !errors.Is(err, journal.ErrUnknownFormat) {
		t.Fatalf("RebuildFormat over a future-version format file returned %v, want ErrUnknownFormat", err)
	}
	if got := formatWrites(f); got != before {
		t.Fatalf("the refused rebuild wrote the format file %d times, want none: a newer version's file is never overwritten", got-before)
	}
}
