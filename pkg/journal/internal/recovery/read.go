// Package recovery rebuilds the journal's state at open. Its attach pass
// lists the directory once, unlinks the spare temporaries, classifies every
// segment header and reports the id high-water mark; every read it makes is
// bounded by internal/readretry, and each byte range no bounded read
// completed is collected here for the open to refuse on.
package recovery

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/readretry"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// errHeldUnread is a body read the open holds as an unread record instead of
// answering: the caller met a record a verifying header or catalog names, so
// the record is held (reader.hold) and the reads that consumed it skip it,
// never judging bytes no read returned.
var errHeldUnread = errors.New("recovery: a record held unread")

// unreadKindFor classifies a record's kind for the unread set: only a record
// whose body is its file's content — a write or a fill — is a Content ref,
// its own extent the read refuses. Every other kind is HeaderOnly: a
// removal, its marker served only when its bytes are, and a clone target's
// spec no read has checked — so the file it names serves no read until the
// record reads, and never a removal whose loss would bring back what it
// removed. All four hold sites read this one classifier, so a kind's class
// cannot differ by the pass that held it.
func unreadKindFor(k format.Kind) unread.Kind {
	if k == format.KindWrite || k == format.KindFill {
		return unread.Content
	}
	return unread.HeaderOnly
}

// reader is the open's one reach into its directory: every read the open
// makes goes through it, so a read the device cannot complete is retried by
// the bound and, when no attempt reads, collected rather than judged. It
// belongs to one open and is not safe for concurrent use.
//
// A format file's failed read is the caller's to answer, never the
// reader's: ReadFormat runs under the same bound and knows the one file it
// asked for, so it judges the failure on the read's own error rather than
// consulting a flag here.
type reader struct {
	ctx context.Context
	fs  storage.FS
	clk core.Clock
	log *slog.Logger

	// unread holds each segment range no bounded read completed that no
	// record names: the open refuses on every range it holds, for an unread
	// range nothing names is never truncated, cut off as torn or counted a
	// spare.
	unread []core.SegmentRange

	// held holds one ref per record the open met unread whose bytes a
	// verifying header or catalog names: the record's extents stay held and
	// its segment suspect, and the journal the open serves retries it.
	held []unread.Ref

	// acked are the ranges the acknowledgement this open runs for names,
	// and ackedHit each read inside one of them no bounded attempt
	// completed, which the reader passed over instead of collecting
	// (passOver): the parts of those ranges nothing names.
	acked    []core.SegmentRange
	ackedHit []core.SegmentRange

	// slot holds the handle of the file slotName names, the reader's one
	// cached open: consecutive reads of one segment take it instead of an
	// open, and a read of another name closes it for the new file's own.
	slotName string
	slot     storage.File
}

// newReader returns the open's reader over fs, running under ctx and on
// clk. log takes the open's logger; nil discards.
func newReader(ctx context.Context, fs storage.FS, clk core.Clock, log *slog.Logger) *reader {
	return &reader{ctx: ctx, fs: fs, clk: clk, log: log}
}

// warnUnreadable warns of the error that exhausted the read of name, the
// last one the bound made, before the range is collected: a refusal the
// open raises on a read its own logs never name gives an operator nothing
// to steer a repair by. The warning names the file and the error, never a
// verdict — the collected range is the open's to answer with.
func (r *reader) warnUnreadable(name string, err error) {
	if r.log == nil {
		return
	}
	r.log.Warn("journal open: a read its bound could not complete",
		"name", name, "err", err)
}

// ReadAt reads len(buf) bytes of the file name at offset off. A read that
// ends in io.EOF completed to the file's own end and is passed through: the
// bytes a short file does not hold are the file's length, not a fault of the
// device. Any other error the bound's attempts did not clear is collected —
// the file as the format's, a segment's bytes as their range — and returned,
// except when the open's own context ended the retries: that says nothing
// about the device, so it is only returned.
//
// The read takes the handle the reader holds for name when it was the last
// name read, opening the file only for a name it holds none for.
//
// ponytail: interleaved reads of two segments still pay an open per switch.
// Upgrade to a bounded map of handles when a profile shows that thrash.
func (r *reader) ReadAt(name string, buf []byte, off int64) (n int, err error) {
	return r.readAt(name, buf, off, true, false)
}

// ScanAt is ReadAt for the windows a segment's scan walks: a window the open
// refuses on is narrowed to the bytes no read returns and followed through
// the failing run it ends in, so the refusal names the run whole, whether or
// not an acknowledgement runs for the open (readAt).
func (r *reader) ScanAt(name string, buf []byte, off int64) (n int, err error) {
	return r.readAt(name, buf, off, true, true)
}

// readBody reads the bytes a record's verifying header or catalog names its
// body at, through the same bound ReadAt takes, and collects nothing on a
// failure: the record is one the open holds as unread (hold) rather than an
// unnamed range the open refuses on, for a header that read chose this exact
// range for a record the open must not skip.
func (r *reader) readBody(name string, buf []byte, off int64) (int, error) {
	return r.readAt(name, buf, off, false, false)
}

// readAt is ReadAt with the collect flag answering whether a failure the
// bound did not clear names an unnamed range the open refuses on (true) or a
// range the caller holds as an unread record (false), and scan whether the
// read is a scan window, whose refusal names the failing run whole.
func (r *reader) readAt(name string, buf []byte, off int64, collect, scan bool) (n int, err error) {
	n, endOfFile, err := r.bounded(name, buf, off)
	switch {
	case endOfFile:
		return n, io.EOF
	case err == nil:
		return n, nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return n, err
	}

	// decision: a transient fault on a read at open keeps the journal
	// closed. An open that holds an unread record, the suspect segment
	// and the unread file until the device reads again is the later change
	// that replaces this refusal; until then the range is collected — the
	// open refuses on what it could not read rather than opening with
	// holes it would have to serve — and no byte of it is classed,
	// truncated or reported as lost. Withdrawn when an unread record can
	// be held instead of refused.
	if errors.Is(err, segment.ErrNoDescriptor) {
		// A refused descriptor is the caller's own budget, not the
		// device's answer: no byte failed to read, and a range collected
		// here would name a device fault the seam never made. The branch
		// sits before both arms below — the open's own collection and the
		// body read's hold — so a budget refusal is collected by nobody;
		// the body read's hold sites still hold any other error they
		// meet, and it is the fold's Held answer over them that keeps a
		// held record from misleading a diff. The caller reading through
		// the journal's cache answers the refusal itself (Verify's doc
		// names the rule); an open of its own directory meets one only
		// while another reader of the budget holds one, its own readers
		// being its only holders otherwise.
		return n, err
	}
	// A segment gone answers as itself in both arms below, collected and
	// held by nobody: the body-read arm's hold sites hold every other
	// non-context error they meet — and it is that hold the caller's
	// withholder reads, not this carve-out, that keeps an aside the
	// reclamation raced from misleading a diff.
	if segmentGoneClass(err) {
		return n, err
	}
	r.warnUnreadable(name, err)
	if !collect {
		// A body read the caller holds as an unread record names no range
		// of the open's own: the refusal over an unread record is the
		// record's, not a range nothing names.
		return n, err
	}
	// The format file is read by ReadFormat, which answers its own failure;
	// every name here is a segment the open reaches through the pass.
	_, id := format.ClassifyName(name)
	window := core.SegmentRange{Segment: id, Off: off, Len: int64(len(buf))}
	acked := r.touchesAcked(window)
	if !acked && !scan {
		r.unreadable(window)
		return n, err
	}
	failed, nerr := r.narrow(name, buf, off)
	if nerr != nil || (len(failed) == 0 && !acked) {
		// The context ended the narrowing, a piece met the file's end, or no
		// acknowledgement runs for this open and the fault cleared between
		// attempts: the window is collected whole, as an unnarrowed failure is.
		r.unreadable(window)
		return n, err
	}
	if len(failed) == 0 {
		// Every piece read on its own: the fault cleared between attempts.
		return len(buf), nil
	}
	ranges := make([]core.SegmentRange, len(failed))
	for i, f := range failed {
		ranges[i] = core.SegmentRange{Segment: id, Off: off + f.Off, Len: f.Len}
	}
	if acked && r.passOver(ranges, buf, off) {
		return len(buf), nil
	}
	// The open refuses: a scan window names each failing run whole, the run
	// that reaches the window's end followed past it, so the operator sees in
	// one call every byte an acknowledgement would drop.
	for _, sr := range ranges {
		if scan {
			sr = r.extend(name, r.joinPassed(sr), off+int64(len(buf)))
		}
		r.unreadable(sr)
	}
	return n, err
}

// joinPassed answers sr with the runs the open already passed over
// (passOver) that end where it starts joined on: they are the same failing
// run, read in windows, and the refusal names it whole.
func (r *reader) joinPassed(sr core.SegmentRange) core.SegmentRange {
	for i := len(r.ackedHit) - 1; i >= 0; i-- {
		if a := r.ackedHit[i]; a.Segment == sr.Segment && a.Off+a.Len == sr.Off {
			sr = core.SegmentRange{Segment: sr.Segment, Off: a.Off, Len: a.Len + sr.Len}
		}
	}
	return sr
}

// extend answers sr, a failing run ending where the window it was found in
// ends at windowEnd, followed past that end for as long as the bytes still
// fail: read in narrowUnit pieces up to the next sector boundary and in
// sectors beyond, with the tail of the last failing sector trimmed on the
// record grid, as narrow trims a run's. A run that ends inside its window is
// answered unchanged. Only a refused read is extended, so a read that
// completes pays nothing.
//
// The run stops at the file's size, so a fault that outlasts the file cannot
// carry it on.
//
// ponytail: probes a long run sector by sector, each under the read bound.
// Upgrade to a doubling probe when a profile shows a refused open over a
// segment-long failing run slow.
func (r *reader) extend(name string, sr core.SegmentRange, windowEnd int64) core.SegmentRange {
	if sr.Off+sr.Len != windowEnd {
		return sr
	}
	size, ok := r.sizeOf(name)
	if !ok {
		return sr
	}
	var scratch [sectorUnit]byte
	sectorStep := false
	for {
		end := sr.Off + sr.Len
		if end >= size {
			break
		}
		step := int64(narrowUnit)
		if end%sectorUnit == 0 {
			step = sectorUnit
		}
		step = min(step, size-end)
		n, eof, err := r.bounded(name, scratch[:step], end)
		if err == nil || (eof && int64(n) < step) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			break
		}
		sr.Len += step
		sectorStep = step == sectorUnit
	}
	if sectorStep {
		last := sectorStart(sr.Off + sr.Len - 1)
		for sr.Off+sr.Len > max(last, sr.Off) && r.keep(name, scratch[:narrowUnit], sr.Off+sr.Len-narrowUnit, 0) {
			sr.Len -= narrowUnit
		}
	}
	return sr
}

// touchesAcked reports whether sr shares a byte with a range the
// acknowledgement this open runs for names: only such a failed read may be
// passed over (passOver), whatever its narrowed runs.
func (r *reader) touchesAcked(sr core.SegmentRange) bool {
	return slices.ContainsFunc(r.acked, func(a core.SegmentRange) bool {
		return a.Segment == sr.Segment && a.Off < sr.Off+sr.Len && sr.Off < a.Off+a.Len
	})
}

// sectorUnit is the piece a failed window is first read again in: the
// smallest unit a block device fails a read in.
const sectorUnit = 512

// narrowUnit is the finest piece the edges of a failing run are read again
// in: the 8-byte record grid every header starts on, so a run never reaches
// into a readable record's first slot.
const narrowUnit = 8

// sectorStart and sectorEnd are the sector-grid boundaries at or before, and
// after, the file offset off.
func sectorStart(off int64) int64 { return off / sectorUnit * sectorUnit }
func sectorEnd(off int64) int64   { return sectorStart(off) + sectorUnit }

// narrow reads buf, whose bounded read at off failed, again a sector at a
// time, keeping the bytes of every sector that reads, and answers the runs of
// sectors that still fail, as extents relative to off, each trimmed on the
// record grid of the readable bytes at its two edges — read again and kept
// too. A piece that meets the file's end, or a read the context ends,
// answers an error: the caller collects the window whole.
//
// decision: a failed window of the scan, or one touching an acknowledged
// range, is re-read in pieces rather than judged whole, after the open has
// already failed on it, so only the bytes no read returns
// are filled or named and a readable record sharing the window with them
// stays readable (RFC 28 section 3.3: "the segment's readable records stay
// held"). A read that completes is never narrowed. A real device fails whole
// sectors, so the runs are its failing sectors; a device behind a cache, or
// the fault seam, fails finer, and a run's edges follow it down to
// narrowUnit. A sector inside a run, between two that fail, is taken as
// failing whole, so a device that fails finer than a sector and leaves a
// record readable inside a run of failing sectors loses it. Overturned by a
// device whose failed reads are not repeatable piece by piece, or one that
// fails less than a whole sector inside a failing run.
func (r *reader) narrow(name string, buf []byte, off int64) ([]core.Extent, error) {
	var failed []core.Extent
	for lo := int64(0); lo < int64(len(buf)); {
		hi := min(sectorEnd(off+lo)-off, int64(len(buf)))
		n, eof, err := r.bounded(name, buf[lo:hi], off+lo)
		switch {
		case eof && int64(n) < hi-lo:
			return nil, io.EOF
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return nil, err
		case err != nil:
			if k := len(failed); k > 0 && failed[k-1].Off+failed[k-1].Len == lo {
				failed[k-1].Len += hi - lo
			} else {
				failed = append(failed, core.Extent{Off: lo, Len: hi - lo})
			}
		}
		lo = hi
	}
	for i := range failed {
		f := &failed[i]
		// The run's first sector: its readable head, on the record grid.
		first := min(sectorEnd(off+f.Off)-off, f.Off+f.Len)
		for f.Off < first && r.keep(name, buf, off, f.Off) {
			f.Off += narrowUnit
			f.Len -= narrowUnit
		}
		// The run's last sector: its readable tail.
		last := max(sectorStart(off+f.Off+f.Len-1)-off, f.Off)
		for f.Off+f.Len > last && r.keep(name, buf, off, f.Off+f.Len-narrowUnit) {
			f.Len -= narrowUnit
		}
	}
	return slices.DeleteFunc(failed, func(e core.Extent) bool { return e.Len <= 0 }), nil
}

// sizeOf answers the size of the file name, opened for the answer alone, and
// whether it could be read.
func (r *reader) sizeOf(name string) (int64, bool) {
	f, err := r.fs.Open(name)
	if err != nil {
		return 0, false
	}
	size, err := f.Size()
	return size, errors.Join(err, f.Close()) == nil
}

// keep reads the narrowUnit bytes of buf at lo — buf holding the window at
// off — again on their own, keeping them in buf where the read returns them
// all, and reports whether it did.
func (r *reader) keep(name string, buf []byte, off, lo int64) bool {
	hi := min(lo+narrowUnit, int64(len(buf)))
	n, eof, err := r.bounded(name, buf[lo:hi], off+lo)
	return err == nil && (!eof || int64(n) >= hi-lo)
}

// bounded is one read of len(buf) bytes of the file name at off under the
// open's bound, answering the bytes read, whether the read reached the
// file's end, and the error no bounded attempt cleared.
func (r *reader) bounded(name string, buf []byte, off int64) (n int, endOfFile bool, err error) {
	// decision: an I/O error suspends, a bad checksum discards. A failed
	// read returned no bytes, so the device may return them later or after
	// a repair; a record that does not verify returned wrong bytes, and no
	// retry fixes them. The failed read is therefore retried here and,
	// when no attempt reads, collected below — never classed as zeros,
	// torn or corrupt. Revisit if a device is ever seen returning an I/O
	// error for a torn write.
	//
	// decision: no timer retries a failed read; only this bound starts
	// another attempt, and nothing waits out the fault. A read blocked in
	// the kernel cannot be cancelled, and the kernel has already retried
	// before returning the error, so the window bounds starting an
	// attempt, not the total: with attempts of similar length the total
	// stays under about twice it.
	_, err = readretry.Do(r.ctx, r.clk, readretry.Attempts, func() error {
		f := r.slot
		if r.slotName != name || f == nil {
			if r.slot != nil {
				// The replaced handle's own close error is dropped: the
				// read the slot existed for is under another name now, and
				// a close that failed releases nothing the caller needs.
				_ = r.slot.Close()
				r.slotName, r.slot = "", nil
			}
			// The open stays per attempt, as this bound always made it: an
			// open the device does not answer is started again, and one no
			// bounded attempt completes takes the caller's error below.
			var ferr error
			if f, ferr = r.fs.Open(name); ferr != nil {
				return ferr
			}
			r.slotName, r.slot = name, f
		}
		var rerr error
		n, rerr = f.ReadAt(buf, off)
		if errors.Is(rerr, io.EOF) {
			endOfFile = true
			return nil
		}
		if rerr != nil {
			// A handle whose read ever failed is never reused: the bound's
			// next attempt opens fresh, as every attempt did before the
			// slot, so a fault on the open or on the read sees the same
			// shape. The close's own error is dropped, as every attempt's
			// was: the read is the caller's, not the close's.
			_ = f.Close()
			r.slotName, r.slot = "", nil
		}
		return rerr
	})
	return n, endOfFile, err
}

// passOver answers a read whose failing runs are ranges — the bytes of the
// window at off no bounded read returned, narrowed (narrow) — when every run
// lies inside a range the acknowledgement names: it fills those runs' bytes
// with bytes that verify as nothing — every byte 0xFF, never zeros, so a scan
// reads them as a bad range and resynchronises past it rather than as an
// unwritten tail — keeps the bytes the window's other pieces read, and
// records the runs as the parts of the ranges nothing names. A run not
// wholly inside one answers false and fills nothing.
//
// decision: only a failing run the operator acknowledged whole is passed
// over: the acknowledgement declares its bytes lost, and a byte it does not
// name that no read returns would be dropped without having been declared
// (RFC 28 section 3.3). A run reaching past the acknowledged range refuses
// the open, and the refusal names it whole (extend), so the operator
// acknowledges every byte of it in one call. Overturned by a device whose
// failing runs cannot be named whole.
func (r *reader) passOver(ranges []core.SegmentRange, buf []byte, off int64) bool {
	for _, sr := range ranges {
		if !slices.ContainsFunc(r.acked, func(a core.SegmentRange) bool {
			return a.Segment == sr.Segment && a.Off <= sr.Off && sr.Off+sr.Len <= a.Off+a.Len
		}) {
			return false
		}
	}
	for _, sr := range ranges {
		piece := buf[sr.Off-off : sr.Off-off+sr.Len]
		for i := range piece {
			piece[i] = 0xFF
		}
		r.ackedHit = append(r.ackedHit, sr)
	}
	return true
}

// AckedUnnamed returns every read the reader passed over inside an
// acknowledged range (passOver), in the order they were made.
func (r *reader) AckedUnnamed() []core.SegmentRange { return r.ackedHit }

// segmentGoneClass reports whether err is the answer of a segment that left
// the directory or closed for reclamation: the fold beside a running
// journal reads one, and a hold is never the answer to it.
func segmentGoneClass(err error) bool {
	return errors.Is(err, segment.ErrSegmentGone) || errors.Is(err, fs.ErrNotExist)
}

// Close releases the handle the reader holds, if it holds one: the handle
// ReadAt kept for the last name it read. The owner of the reader defers it,
// so every read its phases made runs under it; a reader whose slot is
// already empty closes nothing and answers nil.
func (r *reader) Close() error {
	if r.slot == nil {
		return nil
	}
	err := r.slot.Close()
	r.slotName, r.slot = "", nil
	return err
}

// unreadable collects sr as a range no bounded read completed. A range an
// earlier failed read already collected contains is not named twice: a scan
// that narrows a failed read to fewer bytes of the same place fails the same
// bytes again, and the open names them once.
func (r *reader) unreadable(sr core.SegmentRange) {
	if !slices.ContainsFunc(r.unread, func(o core.SegmentRange) bool {
		return o.Segment == sr.Segment && o.Off <= sr.Off && sr.Off+sr.Len <= o.Off+o.Len
	}) {
		r.unread = append(r.unread, sr)
	}
}

// hold collects ref as a record the open met unread: its extents stay held,
// nothing is dropped, no loss record is appended and its segment stays
// suspect until a read of the record returns bytes. One record is held once.
func (r *reader) hold(ref unread.Ref) {
	if !slices.ContainsFunc(r.held, func(o unread.Ref) bool {
		return o.Segment == ref.Segment && o.Off == ref.Off
	}) {
		r.held = append(r.held, ref)
	}
}

// openSegment opens the segment id's file as the open's other reaches into
// storage do: under the same bound every read takes, so an open the device
// does not answer is started again and, when no bounded attempt completes,
// collected — the file whole, for an open reaches every byte of the segment
// and names no range of its own, the same name a size it could not measure
// takes. The sync the flows that open a segment make happens on the handle
// between the open and the read, so the open stays this method's and the
// reads below the flow's own.
func (r *reader) openSegment(id core.SegmentID) (storage.File, error) {
	name := format.SegmentName(id)
	var f storage.File
	_, err := readretry.Do(r.ctx, r.clk, readretry.Attempts, func() error {
		var ferr error
		f, ferr = r.fs.Open(name)
		return ferr
	})
	switch {
	case err == nil:
		return f, nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err
	}
	r.warnUnreadable(name, err)
	r.unreadable(core.SegmentRange{Segment: id, Off: 0, Len: math.MaxInt64})
	return nil, err
}

// ReadAtDirect reads len(buf) bytes of the segment file name holds at off
// directly — off the device, past the page cache — through the open file f,
// under the same bound ReadAt takes: a direct read the device does not answer
// is started again, and a read that ends in io.EOF completed to the file's
// own end, coming back as ReadAt's short read does.
//
// A read no bounded attempt completed answers with refused set — the verdict
// is the caller's rule to apply, never a parameter the caller hands in: the
// reader warns of the fault but collects no range on the caller's behalf, so
// a caller that kept no copy cannot silently turn a device fault into a
// verdict by passing a flag. A caller whose refusal keeps the journal closed
// collects the range itself and refuses the open on it, as the marker flow
// does — a seal no read the device showed may prove nothing; the tail's
// re-read of a record whose first read verified answers lost, its collected
// proof ruled elsewhere, for the record's copy is kept and the re-append
// writes it back.
//
// decision: the open stays the caller's, not one opened per attempt inside
// the bound. The read proves the bytes a sync carried to the device, and
// the flows sync the segment between opening it and reading — the marker
// its marker, the tail its records — so a fresh handle per attempt would
// read beside the very sync the flow made on the handle it holds. The bound
// retries the read over the handle the flow owns, as the direct read's own
// contract leaves the refusal's meaning to the tail check. Overturned if a
// platform is found whose direct reads answer differently per handle.
func (r *reader) ReadAtDirect(f storage.File, name string, buf []byte, off int64) (n int, refused bool, err error) {
	endOfFile := false
	_, err = readretry.Do(r.ctx, r.clk, readretry.Attempts, func() error {
		var rerr error
		n, rerr = f.ReadAtDirect(buf, off)
		if errors.Is(rerr, io.EOF) {
			endOfFile = true
			return nil
		}
		return rerr
	})
	switch {
	case endOfFile:
		return n, false, io.EOF
	case err == nil:
		return n, false, nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return n, false, err
	}
	r.warnUnreadable(name, err)
	return n, true, err
}

// holdsUnreadExcept reports whether this open holds any unread ref on segment id:
// the tail proof reads it before settling a segment's fate, for a segment
// holding a record no read returned is never emptied or cut by this open —
// its lose and loss legs would judge bytes nobody returned. except names the
// offsets the proof itself holds, which its own verdicts settle, so the
// question answers over the earlier phases' holds alone.
func (r *reader) holdsUnreadExcept(id core.SegmentID, except map[int64]bool) bool {
	for _, ref := range r.held {
		if ref.Segment == id && !except[ref.Off] {
			return true
		}
	}
	return false
}

// Unreadable returns each byte range no bounded read completed, in the
// order the reads that failed were made. The open refuses on what it
// collected; an empty answer is an open that read everything it reached for.
func (r *reader) Unreadable() []core.SegmentRange {
	return r.unread
}

// Held returns each record the open held as unread, in the order the reads
// that failed were made. A successful open hands them to the journal it
// serves, which retries them; a refused open carries them nowhere.
func (r *reader) Held() []unread.Ref {
	return r.held
}

// releaseHeld answers the holds the tail proof settled — the records whose
// bytes it read and judged, whatever the verdict: a resolved CONTENT hold
// whose pieces the index holds clears whole, for it serves now; a resolved
// HEADER-ONLY hold flips to Verified and stays in the held set, for its
// effect — a removal, a clone, a loss — applies nowhere at this open and
// the served journal must keep refusing the file until the runtime
// re-apply of an apply kind (or the next open's kinds pass) consumes the
// record; the record the proof did not resolve keeps its hold unread.
// The emptying's fences read the held set either way, so a held or
// verified record's segment is never cut or copied over by this open.
func (r *reader) releaseHeld(seg core.SegmentID, offs map[int64]bool) {
	if len(offs) == 0 {
		return
	}
	kept := r.held[:0]
	for _, ref := range r.held {
		switch {
		case ref.Segment != seg || !offs[ref.Off]:
			kept = append(kept, ref) // not one of the resolved
		case ref.Kind == unread.HeaderOnly && !ref.Verified:
			ref.Verified = true // the read answered: the gate stays, verified
			kept = append(kept, ref)
		case ref.Kind == unread.HeaderOnly:
			// decision: an already Verified header-only ref is kept, never
			// dropped, by a second release. The proof's two release sites
			// resolve disjoint offsets of a segment, so none reaches a
			// ref the other verified today; keeping it is what holds the
			// file gate should that change.
			kept = append(kept, ref)
		}
		// A resolved Content hold serves from the index now: it goes whole.
	}
	r.held = kept
}
