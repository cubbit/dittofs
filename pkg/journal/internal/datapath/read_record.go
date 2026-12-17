package datapath

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/readretry"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// recordVerdict is what reading one record whole showed.
type recordVerdict uint8

const (
	// recordVerifies is a record whose header decodes at its place, matches
	// the index entries that sent the read there, and whose body matches the
	// header's payload checksum.
	recordVerifies recordVerdict = iota + 1
	// recordHeaderDamaged is a record whose header does not decode at its
	// place: a checksum, a field or the place it names is wrong, and none of
	// its fields can be trusted.
	recordHeaderDamaged
	// recordMismatch is a record whose header decodes but disagrees with the
	// index entries that sent the read there: another file, kind, version,
	// sequence number or extent.
	recordMismatch
	// recordBodyBad is a record whose header decodes and matches, and whose
	// body does not match the header's payload checksum.
	recordBodyBad
)

// recordBufs holds the buffers records are read into, each a *[]byte grown to
// the largest record it has held, so a warm read allocates no buffer.
//
// ponytail: a buffer as large as a segment's largest record can sit in the
// pool until a GC clears it, one per concurrent reader at most. Upgrade to
// size classes, or to dropping a buffer above a bound instead of pooling it,
// when a heap profile shows pooled read buffers.
var recordBufs = sync.Pool{New: func() any { return new([]byte) }}

// recordBuf returns *bp resliced to n bytes, regrown when it holds fewer.
// Bytes of an earlier record past n are never part of what it returns.
func recordBuf(bp *[]byte, n int64) []byte {
	if int64(cap(*bp)) < n {
		*bp = make([]byte, n)
	}
	*bp = (*bp)[:n]
	return *bp
}

// readRecord reads the record at at of file id whole through st into *bp and
// verifies it against pieces, the index entries of id that name it. Its first
// read takes the header and the body the pieces need, so a record the pieces
// cover whole costs one storage read; it decodes the header at its own place
// and checks it against every piece, reads whatever of the body the first
// read did not reach, then verifies the whole body against the header's
// payload checksum. It returns the record's payload only when every check
// passed; otherwise payload is nil and verdict says which check failed. h is
// the decoded header, and zero when the header did not decode. mtime is the
// modification time a write record carries: 0 for a fill, and whenever the
// record does not verify. payload aliases
// *bp: the caller copies it out before it hands *bp back to recordBufs.
//
// err is an I/O error, a short read, a closed stream or a cancelled ctx: it
// shows nothing about the record, so the verdict is zero and the caller
// changes nothing. A segment that is gone comes back as an error matching
// segment.ErrSegmentGone, which segmentGone tells apart.
//
// Each call takes one segment reference, makes its one or two reads through
// it (two only when the pieces end before the record does) and releases it,
// so nothing is held when it returns: a retirement of the segment that begins
// while the record is read waits for the reference, and one that began before
// finds the read refused with segment.ErrSegmentGone.
func (c *Core) readRecord(ctx context.Context, st *segment.Stream, id core.FileID, at index.RecordAt, pieces []index.Placed, bp *[]byte) (payload []byte, h format.RecordHeader, mtime int64, verdict recordVerdict, err error) {
	if err = ctx.Err(); err != nil {
		return nil, format.RecordHeader{}, 0, 0, err
	}
	ref, err := st.AcquireRead(at.Segment)
	if err != nil {
		return nil, format.RecordHeader{}, 0, 0, fmt.Errorf("datapath: reading the record at segment %d offset %d: %w", at.Segment, at.Offset, err)
	}
	// The one reference is released before readRecord returns, so before the
	// caller hands a record that fails a check to Corrupt, whose append domain
	// ranks above the storage guard.
	defer ref.Release()
	// The first read is sized from the pieces, never past the segment's cap,
	// and must reach at least the header; the header alone decides the body.
	off := int64(at.Offset)
	first := min(format.RecordHeaderSize+coveredBody(pieces), max(c.set.Cap()-off, format.RecordHeaderSize))
	buf := recordBuf(bp, first)
	got, err := readAtLeast(ref, at.Segment, buf, off, format.RecordHeaderSize)
	if err != nil {
		return nil, format.RecordHeader{}, 0, 0, err
	}
	identity := st.Identity()
	h, derr := format.DecodeRecordHeader(buf[:format.RecordHeaderSize], identity, at.Segment, off)
	if derr != nil {
		return nil, format.RecordHeader{}, 0, recordHeaderDamaged, nil
	}
	// The overrun check comes before the body is sized from the header: a
	// record whose body the segment cannot hold is bad on its header alone,
	// as the scan rules it.
	//
	// decision: the bound is the cap of the segment set the streams roll at,
	// not the size of the segment's file, which the read does not learn. It
	// holds because the set's cap is fixed for a journal's life: segments
	// written under a larger one would have their records past this one
	// refused as damaged. Overturned by a segment size that can change
	// between opens, which would bound by the segment's own recorded size.
	if int64(at.Offset)+h.Size() > c.set.Cap() {
		return nil, format.RecordHeader{}, 0, recordHeaderDamaged, nil
	}
	if !headerMatches(h, id, pieces) {
		return nil, h, 0, recordMismatch, nil
	}
	// ponytail: the whole body is read and checked however few of its bytes
	// the read asks for, because the one payload checksum covers the whole
	// payload and no byte of it may be handed out unchecked: a 4 KiB read of
	// a 1 MiB record reads and verifies the megabyte. Upgrade to a payload
	// checksum per 64 KiB of payload, a format change, when warm small-read
	// rates over large records miss their target.
	need := format.RecordHeaderSize + h.BodySize()
	if int64(got) < need {
		// The rest of the body, after the bytes the first read kept.
		if int64(cap(*bp)) < need {
			grown := make([]byte, need)
			copy(grown, buf[:got])
			*bp = grown
		}
		*bp = (*bp)[:need]
		if err = readFull(ref, at.Segment, (*bp)[got:need], off+int64(got)); err != nil {
			return nil, format.RecordHeader{}, 0, 0, err
		}
		buf = *bp
	}
	rb, verr := format.VerifyRecordBody(buf[format.RecordHeaderSize:need], identity, h)
	if verr != nil {
		return nil, h, 0, recordBodyBad, nil
	}
	return rb.Payload, h, rb.MTime, recordVerifies, nil
}

// readRecordHeld reads a record as readRecord does, through the unread set:
// a record no read has returned yet gets the bound's full attempts, one
// already unread gets one — it has failed — and a read that fails marks the
// record unread and answers ErrUnreadable, never a verdict on bytes no
// attempt returned and never the bytes of what the record superseded. A read
// that returns bytes clears the record, whatever the verdict over them then
// is: an unread record is not a record that does not verify, and one whose
// bytes do not verify takes the corrupt path like any other — except a ref
// the tail proof held (Direct), which reads the device alone, header first
// and then the whole record, both through the direct path, and is never
// served or cleared at run time: device bytes alone prove nothing on the
// device (RFC 28 section 3.3's tail rule), so the next open's tail proof
// re-appends the record from them and its file serves the synced copy. A
// failed, short or non-verifying direct read marks the ref unread and
// answers ErrUnreadable; device bytes that verify end its suspect state
// (Verify) and answer ErrUnreadable too — the record stays a gate, its
// segment held against sealing and retirement, until the next open.
//
// decision: a Direct ref whose device bytes read but do not verify is marked
// unread (the file refuses, the segment stays suspect) rather than taking the
// buffered corrupt path, and resolveUnread's verdict over the same bytes
// (torn, or corrupt below a mark's Through) is not reached. RFC 28 section
// 3.3's tail rule lets nothing but verifying device bytes end the suspect
// state, and a corrupt verdict would clear the hold; refusing is the
// fail-closed direction. Overturned by a rule that lets the open's proof
// judge a held tail record's non-verifying device bytes at run time.
//
// decision: a Direct ref is never served at run time, even from device bytes
// that verify, because the record has no synced copy: a failed tail sync
// leaves no proof of it on the device, and the page cache or the device's own
// buffer may be all that holds it. Overturned by a run-time re-append that
// serves once the copy's own sync returns. A verified Direct ref still reads
// the device on every access, two direct reads each: the re-probe is what
// re-marks the ref suspect when the device fails again, and it costs only
// while an unhealed tail hold is polled. Overturned by that cost in a profile.
//
// A cancellation and a retired segment answer as readRecord's and mark
// nothing: the read was never the device's to answer, or the record has
// moved where the caller follows it.
//
// The 3-or-1 attempt choice is unread.Set.Try's own rule too; this carries
// it rather than delegating because the calls differ beside it — a read
// must hand back a verdict on bytes that came back bad rather than an
// error, and a segment gone mid-read reaches its own leg instead of
// marking the record unread. Overturned by a Try variant that takes the
// read's classification per attempt.
func (c *Core) readRecordHeld(ctx context.Context, st *segment.Stream, id core.FileID, at index.RecordAt, pieces []index.Placed, bp *[]byte) (payload []byte, h format.RecordHeader, mtime int64, verdict recordVerdict, err error) {
	// The range carries no length: the pieces size the read, not the record —
	// a fill's span runs past it, a partial read's stops short — and a mark
	// follows a read that returned no header to take the length from. A zero
	// length names exactly the record at its offset.
	ref := unread.Ref{SegmentRange: core.SegmentRange{Segment: at.Segment, Off: int64(at.Offset)},
		Kind: unread.Content, File: id}
	// A Direct-marked ref answers the tail-origin rule: the set's stored
	// entry carries the flag, not the fresh ref, so the question reads the
	// set. Only a direct read — the device's own bytes, past the page
	// cache — may clear it, for the cache can hold whole the bytes the
	// device dropped (RFC 28 section 3.3, rows 1971/1972's shape: a cached
	// read may never clear a write the device lost).
	direct := c.unread.Direct(ref)
	attempts := readretry.Attempts
	if c.unread.Unread(ref) {
		attempts = 1
	}
	var (
		lastErr  error
		complete bool
	)
	if direct {
		first, aerr := st.AcquireRead(at.Segment)
		if aerr != nil {
			return nil, format.RecordHeader{}, 0, 0, fmt.Errorf("%w: the record at segment %d offset %d: %v",
				core.ErrUnreadable, at.Segment, at.Offset, aerr)
		}
		defer first.Release()
		// The device's own bytes, judged — not merely asked for. A device
		// that answers zeros or stale bytes over a write it dropped clears
		// nothing: the direct answer must DECODE and VERIFY before the
		// hold may end (RFC 28 section 3.3's tail rule — the same
		// judgement tailOnDevice makes and the same reason). The probe
		// reads the header first to learn the record's whole size, then the
		// whole record in one direct read, bounded by the segment cap.
		hb := make([]byte, format.RecordHeaderSize)
		hn, herr0 := first.ReadAtDirect(hb, int64(at.Offset))
		if herr0 == nil || errors.Is(herr0, io.EOF) {
			if int64(hn) >= format.RecordHeaderSize {
				if h, hd := format.DecodeRecordHeader(hb, c.identity, at.Segment, int64(at.Offset)); hd == nil {
					size := min(h.Size(), max(c.set.Cap()-int64(at.Offset), format.RecordHeaderSize))
					whole := make([]byte, size)
					dn, derr := first.ReadAtDirect(whole, int64(at.Offset))
					// The body is sliced only over bytes the second read
					// returned: a failed or short read keeps the record
					// unread and never serves short.
					if (derr == nil || errors.Is(derr, io.EOF)) && int64(dn) >= h.Size() &&
						headerMatches(h, id, pieces) {
						_, vberr := format.VerifyRecordBody(whole[format.RecordHeaderSize:dn], c.identity, h)
						if vberr == nil {
							// The device's own bytes verify: the record is
							// no longer unread, but it has no synced copy, so
							// it stays a refusal until the next open's tail
							// proof re-appends it.
							c.unread.Verify(ref)
							return nil, format.RecordHeader{}, 0, 0, fmt.Errorf("%w: the record at segment %d offset %d awaits its re-append",
								core.ErrUnreadable, at.Segment, at.Offset)
						}
					}
				}
			}
		}
		derr := herr0
		if derr == nil {
			derr = errDirectNoVerify
		}
		// The device did not answer verifying bytes: the tail-origin hold
		// stands, exactly as a failed buffered read does below — be the
		// error its own or the checksum's word over zeros.
		c.unread.Mark(ref)
		return nil, format.RecordHeader{}, 0, 0, fmt.Errorf("%w: the record at segment %d offset %d: %v",
			core.ErrUnreadable, at.Segment, at.Offset, derr)
	}
	_, _ = readretry.Do(ctx, c.clock, attempts, func() error {
		var rerr error
		payload, h, mtime, verdict, rerr = c.readRecord(ctx, st, id, at, pieces, bp)
		lastErr, complete = rerr, true
		return rerr
	})
	if lastErr == nil && complete {
		// A read ending in nil has said everything — bytes or none — and the
		// record is cleared whatever the verdict over them is.
		c.unread.Clear(ref)
		return payload, h, mtime, verdict, nil
	}
	if isCtxErr(ctx.Err()) {
		// The context's error is returned bare, the bound's own answer: a
		// record whose read failed before the cancellation still failed, so
		// it is held as unread, and nothing was marked of a read that never
		// ran.
		if complete && !segmentGone(lastErr) {
			c.unread.Mark(ref)
		}
		return nil, format.RecordHeader{}, 0, 0, ctx.Err()
	}
	if lastErr != nil && segmentGone(lastErr) {
		return nil, format.RecordHeader{}, 0, 0, lastErr
	}
	if complete {
		c.unread.Mark(ref)
		return nil, format.RecordHeader{}, 0, 0, fmt.Errorf("%w: the record at segment %d offset %d: %w",
			core.ErrUnreadable, at.Segment, at.Offset, lastErr)
	}
	// No attempt ran: the bound itself refused the whole read.
	return nil, format.RecordHeader{}, 0, 0, core.ErrUnreadable
}

// isCtxErr reports whether err is a cancellation or a deadline.
func isCtxErr(err error) bool {
	return err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

// errDirectNoVerify is the direct probe's verdict over bytes that read
// but do not verify: not the device's error, but the answer the checksum
// gave, so the refusal names a judgement rather than a fault.
var errDirectNoVerify = errors.New("the device's bytes do not verify")

// coveredBody is the body a write record holding every piece of pieces needs
// at least: its modification time and its payload up to the end of the last
// piece. A fill's body has no modification time, so the guess reads 8 bytes
// past a fill's covered payload, which the body the header decides leaves out.
func coveredBody(pieces []index.Placed) int64 {
	var end int64
	for _, pc := range pieces {
		end = max(end, int64(pc.Skip)+pc.Extent.Len)
	}
	return format.RecordHeader{Kind: format.KindWrite, Extent: core.Extent{Len: end}}.BodySize()
}

// headerMatches reports whether h is the record every piece of pieces names:
// a record with a payload, of file id, of the piece's version and sequence
// number, whose extent places the piece's first byte at the piece's Skip into
// its payload and holds the whole piece.
//
// decision: the header is checked against the index entry that sent the read
// there, not against a catalog: the running journal keeps no catalog in
// memory, and the index entry carries the fields the check compares: file,
// version, sequence number and placement. Kind is checked only as write or
// fill. A journal rebuilt from a catalog compares against the entries its
// recovery placed in the index, which are the catalog's. Overturned by a
// catalog kept in memory, which would then be the one compared.
func headerMatches(h format.RecordHeader, id core.FileID, pieces []index.Placed) bool {
	if h.Kind != format.KindWrite && h.Kind != format.KindFill {
		return false
	}
	if h.File != id {
		return false
	}
	for _, pc := range pieces {
		skip := int64(pc.Skip)
		if pc.Version != h.Version || pc.Seq != h.Seq || h.Extent.Off+skip != pc.Extent.Off || skip+pc.Extent.Len > h.Extent.Len {
			return false
		}
	}
	return true
}

// readFull reads len(b) bytes of seg at off through ref, a reference to seg.
// A read that fills b and also reports io.EOF read every byte asked for; a
// read that does not fill b, with no error or with io.EOF, ran past the end of
// the segment's file and is an io.ErrUnexpectedEOF.
func readFull(ref segment.Ref, seg core.SegmentID, b []byte, off int64) error {
	_, err := readAtLeast(ref, seg, b, off, len(b))
	return err
}

// readAtLeast reads up to len(b) bytes of seg at off through ref, a reference
// to seg, and returns how many it read. A read that reaches least bytes, with
// no error or with io.EOF, read what was needed; one that stops short of
// least that way ran past the end of the segment's file and is an
// io.ErrUnexpectedEOF; any other error is returned wrapped, whatever was read.
func readAtLeast(ref segment.Ref, seg core.SegmentID, b []byte, off int64, least int) (int, error) {
	n, err := ref.ReadAt(b, off)
	if n >= least && errors.Is(err, io.EOF) {
		err = nil
	}
	switch {
	case n < least && (err == nil || errors.Is(err, io.EOF)):
		return n, fmt.Errorf("datapath: reading %d bytes of segment %d at %d: %w: %d read", len(b), seg, off, io.ErrUnexpectedEOF, n)
	case err != nil:
		return n, fmt.Errorf("datapath: reading %d bytes of segment %d at %d: %w", len(b), seg, off, err)
	}
	return n, nil
}

// segmentGone reports whether err is a read of a segment that no longer
// exists. The descriptor cache answers a segment whose file it no longer finds
// with segment.ErrSegmentGone when it opens it, and a read through a
// descriptor it already holds keeps reading an unlinked file, so no read
// reaches here with the storage's own fs.ErrNotExist.
func segmentGone(err error) bool {
	return errors.Is(err, segment.ErrSegmentGone)
}
