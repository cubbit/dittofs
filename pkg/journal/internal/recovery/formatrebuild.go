package recovery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// FormatEvidence is what the segment headers of a directory say about the
// journal a rebuilt format file would name, read for RebuildFormat: whether
// one segment names expect, the highest format version a verifying header of
// expect names, and the first header naming another identity.
type FormatEvidence struct {
	// Names says at least one segment names expect: a header that verifies
	// naming it, or a record at the first record slot that verifies under
	// expect's seed behind a header that names nothing or is acknowledged.
	Names bool
	// Version is the highest format version a verifying header of expect
	// names; zero where none does.
	Version uint16
	// Foreign is a segment whose verifying header names another identity,
	// and ForeignIdentity that identity; zero where none does.
	Foreign         core.SegmentID
	ForeignIdentity core.JournalID
}

// ReadFormatEvidence reads every segment header of the directory through the
// open's retry bound and answers what they say about expect. A header slot
// acknowledged over its whole length counts as naming nothing, never as
// naming expect; a header slot no bounded read completed and no
// acknowledgement covers is answered as an UnreadableRangesError naming it,
// for it may name another identity and the rebuild waits until it reads. An
// all-zero slot is an untaken spare and names nothing.
//
// ponytail: behind a header that names nothing, only the record at the first
// record slot is checked against expect's seed, not a walk of the segment, so
// a segment whose header and first record are both damaged counts as naming
// nothing even where a later record would verify. The answer errs toward the
// refusal, never toward a rebuild. Upgrade to a scan of the segment's records
// when a rebuild refused this way is met in the field.
func ReadFormatEvidence(ctx context.Context, deps Deps, expect core.JournalID, acked []core.SegmentRange) (FormatEvidence, error) {
	names, err := deps.FS.List()
	if err != nil {
		return FormatEvidence{}, err
	}
	slices.Sort(names)
	rd := newReader(ctx, deps.FS, deps.Clock, deps.Log)
	defer func() { _ = rd.Close() }()

	var ev FormatEvidence
	var blocked []core.SegmentRange
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return FormatEvidence{}, err
		}
		kind, id := format.ClassifyName(name)
		if kind != format.NameSegment {
			continue
		}
		slot := core.SegmentRange{Segment: id, Off: 0, Len: format.SegmentHeaderSize}
		ackedSlot := slices.ContainsFunc(acked, func(r core.SegmentRange) bool { return covers(r, slot) })
		b := make([]byte, format.SegmentHeaderSize)
		n, rerr := rd.readBody(name, b, 0)
		if isContextErr(rerr) {
			return FormatEvidence{}, rerr
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			if !ackedSlot {
				blocked = append(blocked, slot)
			}
			// An acknowledged header names nothing; its records may still name
			// expect.
			if recordNames(rd, name, id, expect) {
				ev.Names = true
			}
			continue
		}
		b = b[:n]
		if !anyHeaderByte(b) {
			continue // an untaken spare names nothing
		}
		h, derr := format.DecodeSegmentHeader(b, expect)
		switch {
		case derr == nil && !ackedSlot:
			ev.Names = true
			ev.Version = max(ev.Version, format.FormatVersion)
			continue
		case errors.Is(derr, format.ErrForeign) && !ackedSlot:
			if ev.Foreign == 0 {
				ev.Foreign, ev.ForeignIdentity = id, h.Identity
			}
			continue
		}
		// A header that fails its checksum, names a version this binary does
		// not read, or is acknowledged names nothing: the segment names expect
		// only by a record that verifies under expect's seed.
		if recordNames(rd, name, id, expect) {
			ev.Names = true
		}
	}
	if len(blocked) > 0 {
		return FormatEvidence{}, &core.UnreadableRangesError{Ranges: blocked}
	}
	return ev, nil
}

// recordNames reports whether the record at segment id's first record slot
// verifies under expect's seed: records are seeded with their journal's
// identity, so one that verifies names expect whatever its header says.
func recordNames(rd *reader, name string, id core.SegmentID, expect core.JournalID) bool {
	b := make([]byte, format.RecordHeaderSize)
	n, err := rd.readBody(name, b, format.SegmentHeaderSize)
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	if int64(n) < format.RecordHeaderSize {
		return false
	}
	_, derr := format.DecodeRecordHeader(b, expect, id, format.SegmentHeaderSize)
	return derr == nil
}

// covers reports whether r covers s whole: the same segment, from at or before
// s's start to at or past its end.
func covers(r, s core.SegmentRange) bool {
	return r.Segment == s.Segment && r.Off <= s.Off && r.Off+r.Len >= s.Off+s.Len
}

// ErrForeignSegment is a format rebuild refused over a segment naming
// another journal: a wrong mount or a lost journal, never repaired.
var ErrForeignSegment = errors.New("recovery: a segment names another journal")

// ForeignError names the segment whose header names another journal.
func (ev FormatEvidence) ForeignError() error {
	return fmt.Errorf("%w: segment %d names journal %x", ErrForeignSegment, ev.Foreign, ev.ForeignIdentity)
}
