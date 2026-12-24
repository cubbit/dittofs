package reclaim

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// Domains is the file append domains the copy takes per file — one at a
// time — around its liveness check and append (RFC 1 §8.3). The datapath's
// own table satisfies it.
type Domains interface {
	Lock(id core.FileID) (unlock func())
}

// CorruptOutcome is what the durability layer did with a corrupt source: a
// drop, or a read served from another copy of the record. The zero value is
// no corrupt call's answer.
type CorruptOutcome uint8

const (
	// CorruptDropped is a record whose extents left the index.
	CorruptDropped CorruptOutcome = iota + 1
	// CorruptUseCopy is a record served from another copy of it.
	CorruptUseCopy
)

// Corrupter reports one corrupt source record to the durability layer and
// returns what the layer did with it. It runs with the record's file append
// domain already held.
type Corrupter func(ctx context.Context, bad BadSource) (CorruptOutcome, error)

// BadSource is one source record whose bytes the pass read but could not
// verify, so its copies are dropped instead. Extent is the record header's
// own where the header decoded; where the header's bytes were read but did
// not decode, it is the hull of the pieces the index holds at the record.
// Outcome is what the corrupt call did, zero where none ran.
type BadSource struct {
	Tag     core.ShareTag
	File    core.FileID
	Record  index.RecordAt
	Seq     core.Seq
	Version core.Version
	Extent  core.Extent
	Outcome CorruptOutcome
}

// Copied is one copy the pass appended: what it holds of which file, the
// fresh placement it landed at, and the records it was copied from — From
// names the run's first, Sources naming every source piece the placement
// covers, each carrying the record its bytes read from, so the repoint moves
// per piece without reading From.
type Copied struct {
	File    core.FileID
	Tag     core.ShareTag
	Kind    format.Kind
	Version core.Version
	Seq     core.Seq
	Extent  core.Extent
	At      time.Time
	From    index.RecordAt
	To      index.RecordAt
	Loc     segment.Location
	Sources []index.Piece
}

// Result is what one Copy appended, and the sources it dropped as corrupt.
type Result struct {
	Copies  []Copied
	Corrupt []BadSource
}

// Copier copies the live content of a claimed segment into fresh records.
type Copier struct {
	ix         *index.Index
	counters   *index.Counters
	streams    *segment.Streams
	un         *unread.Set
	tracker    *Tracker
	dom        Domains
	forgetting func(core.ShareTag) bool
	corrupt    Corrupter
	// deferred answers, per segment, the losses whose record the copy that
	// retires the segment owes — the registry the layer that defers them
	// keeps, mapped field by field. admit is the admission every appending
	// call asks before it draws, and drawn pairs an admitted draw with its
	// appended record. The three are one wiring: deferred without admit is
	// a caller bug Carry answers with an error.
	deferred    func(core.SegmentID) []DeferredLoss
	deferredOne func(core.SegmentID, core.Seq, core.Extent) (DeferredLoss, bool)
	admit       func(capacity.RecordClass) (capacity.Draw, error)
	drawn       func(capacity.Draw, core.SegmentID)
	// waitSpare waits the pool's settle for a reserve spare the roll wants,
	// the refill's event the one wait; nil keeps a refused roll the error it
	// was — the shape the tests that drive the copier alone take.
	waitSpare func(context.Context) error
	clock     core.Clock
	log       *slog.Logger

	// guard orders the copies against a drop's cut of their source
	// (CutGuard); nil guards nothing.
	guard *CutGuard
}

// NewCopier builds the pass over one journal's pieces. dom is the append
// domain table; forgetting answers whether a share is being forgotten,
// consulted per file under the file's held domain — nil treats no tag as
// forgetting, the test wiring's choice, while the core wires the share
// registry's real mark, whose set reads empty until the Forget path owning
// its setter lands. corrupt is called per corrupt source with the file's domain
// held; with a nil corrupt no handler is consulted, nothing is dropped from
// the index either way — dropping is the handler's own — and the source is
// still reported in the Result.
//
// decision: the forgetting mark this takes is a seam, not the tracker's own
// forget registration: a registration is made after the forget record is
// durable and outlives the record itself, so consulting it would miss a copy
// racing the barrier and abandon a re-attached tag's copies long after. The
// mark belongs to the share registry the Forget path writes before its
// barrier and clears when it returns; the core wires both its reader and
// its setter. Overturned when the Forget path's mark lands elsewhere than a
// func(core.ShareTag) bool the pass can hold.
//
// deferred answers, per segment, the losses whose record the copy that
// retires the segment owes — the registry the layer that defers them keeps,
// mapped field by field; nil defers nothing, the only nil wiring beside a
// nil admit and drawn, which no deferred entry ever reaches. admit is the
// admission every appending call asks before it draws — the headroom's own,
// consulted once per deferred loss under the class the repack reserve
// serves — and drawn pairs each admitted draw with the record that
// appended.
func NewCopier(ix *index.Index, c *index.Counters, st *segment.Streams, un *unread.Set, tr *Tracker, dom Domains, forgetting func(core.ShareTag) bool, corrupt Corrupter, clk core.Clock, log *slog.Logger, deferred func(core.SegmentID) []DeferredLoss, admit func(capacity.RecordClass) (capacity.Draw, error), drawn func(capacity.Draw, core.SegmentID), waitSpare func(context.Context) error) *Copier {
	return &Copier{ix: ix, counters: c, streams: st, un: un, tracker: tr, dom: dom, forgetting: forgetting, corrupt: corrupt, deferred: deferred, admit: admit, drawn: drawn, waitSpare: waitSpare, clock: clk, log: log}
}

// SetDeferredLookup installs the one-entry deferred-loss lookup the carry
// uses to refresh an entry before writing its record, avoiding a copy of the
// segment's whole deferred list per entry. Nil keeps the list scan.
func (c *Copier) SetDeferredLookup(lookup func(core.SegmentID, core.Seq, core.Extent) (DeferredLoss, bool)) {
	c.deferredOne = lookup
}

// Copy copies the live content of seg, whose claim the caller holds. The
// copies are appended but published nowhere: repoint and retirement are the
// pass's, and each copy's target segment stays pinned in the tracker from
// its append until the caller releases it with Unpin — the pass releases a
// unit's copies after its repoint or abandon — so the segment cannot retire
// before the copy is published. The whole source is read and
// checksum-verified before any part of it is copied. A source unread after
// its reads abandons the unit with nothing appended; a corrupt source is
// dropped through corrupt with the file's append domain held.
func (c *Copier) Copy(ctx context.Context, seg core.SegmentID) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	// Every stream reaches the one ledger the appended copies draw spares
	// from, so the first names it.
	sources, err := c.read(ctx, c.streams.Stream(0).Set(), seg)
	if err != nil {
		return Result{}, err
	}
	return c.append(ctx, sources)
}

// source is one record the pass holds: where it sits, the file whose pieces
// name it, and its verified header and body. bad marks a record whose bytes
// were read but did not verify — a body that fails its checksum, or a header
// that does not decode at its place, which leaves every header field zero —
// whose pieces the pass drops instead.
type source struct {
	rec  index.RecordAt
	file core.FileID
	h    format.RecordHeader
	body format.RecordBody
	bad  bool
}

// read enumerates seg's live pieces from the in-memory state and then reads
// and verifies each distinct source record whole, holding no append domain.
// Each record's bytes come through readSource, the same read a later access
// of an unread record repeats.
func (c *Copier) read(ctx context.Context, set *segment.Set, seg core.SegmentID) ([]source, error) {
	// Phase one over the in-memory pieces alone, holding no domain: the
	// files whose entries name a record of seg, and the distinct records
	// behind them.
	//
	// ponytail: per-file entry walks of the segment's own files only — the
	// registry admits a file, not a record, so each file's entries are
	// scanned for the ones naming seg. Upgrade to a records-level registry
	// when a profile shows these walks above the copies' own cost.
	if _, ok := set.Row(seg); !ok {
		return nil, fmt.Errorf("reclaim: segment %d is not in the set", seg)
	}
	fileOf := make(map[index.RecordAt]core.FileID)
	for _, file := range c.ix.FilesOfSegment(seg) {
		for _, e := range c.ix.FileEntries(file) {
			if e.Record.Segment == seg {
				if _, ok := fileOf[e.Record]; !ok {
					fileOf[e.Record] = file
				}
			}
		}
	}
	recs := make([]index.RecordAt, 0, len(fileOf))
	for r := range fileOf {
		recs = append(recs, r)
	}
	slices.SortFunc(recs, func(a, b index.RecordAt) int { return cmp.Compare(a.Offset, b.Offset) })

	// Each source read whole, with no index call in flight and no domain
	// held: a read that returns no bytes is marked unread by Try and
	// abandons the unit below, while bytes that were read and did not verify
	// take the corrupt path there, never the unread one.
	out := make([]source, 0, len(recs))
	for _, rec := range recs {
		file := fileOf[rec]
		identity := c.streams.For(file).Identity()
		b, err := c.readSource(ctx, unread.Ref{
			SegmentRange: core.SegmentRange{Segment: seg, Off: int64(rec.Offset), Len: format.RecordHeaderSize},
			Kind:         unread.Content,
			File:         file,
		})
		if err != nil {
			return nil, fmt.Errorf("reclaim: the source of segment %d: %w", seg, err)
		}
		// decision: an I/O error never reaches the corruption handler —
		// only bytes that were read and did not verify do (RFC 28 §3.3). A
		// read that returns no bytes is marked unread by Try and abandons
		// the unit; a body whose checksum fails, and equally a header whose
		// bytes were read and do not decode at their place — the unread
		// column is only for a read that returns no bytes at all — makes
		// the source corrupt instead, named by its header where the header
		// decodes and by the index identity where it cannot, whose extent is
		// the hull of the record's pieces and can cover less than the
		// record held. Overturned only if the RFC comes to drop an extent on
		// an I/O error, or to mark a read that returned bytes unread.
		src := source{rec: rec, file: file}
		if h, derr := format.DecodeRecordHeader(b[:format.RecordHeaderSize], identity, seg, int64(rec.Offset)); derr == nil {
			src.h = h
			if body, verr := format.VerifyRecordBody(b[format.RecordHeaderSize:], identity, h); verr == nil {
				src.body = body
			} else {
				src.bad = true
			}
		} else {
			src.bad = true
		}
		out = append(out, src)
	}
	return out, nil
}

// readSource reads one record of ref whole through the unread set, the same
// read the pass's first phase makes of every source: the closure Try runs
// per attempt acquires one segment ref, reads one whole record through it,
// and releases it before answering. ref carries the range, kind and metadata
// the caller knows before the read; the set holds the entry by its
// (segment, offset) identity.
func (c *Copier) readSource(ctx context.Context, ref unread.Ref) ([]byte, error) {
	identity := c.streams.For(ref.File).Identity()
	return c.un.Try(ctx, ref, func() ([]byte, error) {
		r, err := c.streams.For(ref.File).AcquireRead(ref.Segment)
		if err != nil {
			return nil, err
		}
		defer r.Release()
		head := make([]byte, format.RecordHeaderSize)
		if _, err := r.ReadAt(head, ref.Off); err != nil {
			return nil, err
		}
		h, err := format.DecodeRecordHeader(head, identity, ref.Segment, ref.Off)
		if err != nil {
			// The header's bytes were read and do not decode: the read
			// itself failed nowhere, so Try marks nothing; the truncated
			// answer names the source corrupt.
			return head, nil
		}
		body := make([]byte, h.DataSize())
		if _, err := r.ReadAt(body, ref.Off+format.RecordHeaderSize); err != nil {
			return nil, err
		}
		return append(head, body...), nil
	})
}

// append is the pass's second phase: one file at a time, at most one append
// domain held at any instant, each source's live pieces read from the index
// and copy records appended for them.
func (c *Copier) append(ctx context.Context, sources []source) (Result, error) {
	var res Result
	files := make([]core.FileID, 0, len(sources))
	seen := make(map[core.FileID]struct{}, len(sources))
	for _, s := range sources {
		if _, ok := seen[s.file]; !ok {
			seen[s.file] = struct{}{}
			files = append(files, s.file)
		}
	}
	slices.SortFunc(files, func(a, b core.FileID) int {
		aI, bI := a.Bytes(), b.Bytes()
		return bytes.Compare(aI[:], bI[:])
	})

	for _, file := range files {
		srcs := make([]source, 0, len(sources))
		for _, s := range sources {
			if s.file == file {
				srcs = append(srcs, s)
			}
		}
		// The domain is taken and released inside the closure, so the
		// deferred unlock runs on a panic through appendFile too: a
		// failing copy must not leave the file's append domain locked,
		// since every later holder of it — the durability worker's close
		// among them — would wedge on it.
		if err := func() error {
			unlock := c.dom.Lock(file)
			defer unlock()
			return c.appendFile(ctx, file, srcs, &res)
		}(); err != nil {
			return res, err
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
	}
	return res, nil
}

// appendFile copies one file's live pieces under the file's append domain,
// which the caller holds. The pieces of every good source are read from the
// index again, under the domain, so a piece released since the pass
// enumerated is not copied; a source no piece names is skipped. The pieces
// plan into runs, and each run copies as one record whose payload is
// stitched piece by piece, whatever record or skip each piece came from.
func (c *Copier) appendFile(ctx context.Context, file core.FileID, srcs []source, res *Result) error {
	tag, ok := c.ix.Owner(file)
	if !ok {
		// The forget path's drop clears the file's tag under this same
		// domain, so a Forget racing the pass reads here as the tag cleared:
		// the file is skipped as forgotten, its pieces left to the drop.
		// An error would fail the unit and strand the copies already
		// appended for earlier files over a race the forget owns.
		return nil
	}
	// The forgetting mark of the file's tag, consulted under the domain the
	// caller holds (RFC 1 §8.4): a copy whose held check ran after the mark
	// is abandoned, never appended after it — a copy of the tag appended now
	// would carry a sequence number above the forget record's, and a crash
	// would resurrect the content the forget drops. The file is abandoned
	// whole: nothing of it is appended, reported or drawn, since its tag's
	// drop is the forget's own.
	if c.forgetting != nil && c.forgetting(tag) {
		return nil
	}
	retained := c.ix.Retained(file)

	// A corrupt source is dropped before anything copies, with the file's
	// append domain held, never copied. Its identity is its header's own
	// where the header decoded; a journal issues every record a sequence
	// number from 1, so a zero one means the header's bytes were read but
	// did not decode, and the pieces the index holds at the record name it
	// instead — taken here, before corrupt drops them, and their extent can
	// span less than the record held.
	for i := range srcs {
		if !srcs[i].bad {
			continue
		}
		src := srcs[i]
		bad := BadSource{Tag: tag, File: file, Record: src.rec, Seq: src.h.Seq, Version: src.h.Version, Extent: src.h.Extent}
		pieces := c.ix.HeldAt(file, src.rec)
		for _, rt := range retained {
			if rt.Record == src.rec {
				pieces = append(pieces, rt.Piece)
			}
		}
		// decision: bytes that rot in a record nothing holds count no
		// damage and drop no extent, whichever half of the record failed
		// the verify — a body checksum no less than an undecodable header —
		// since every piece was released or superseded, the record's
		// unverifiable bytes back nothing and an empty extent names no loss
		// to record (RFC 28 §3.3). The response to corruption is to stop
		// holding what the journal holds; a record that still holds pieces
		// reaches the handler below whatever its rotten half. Overturned
		// only if a caller is ruled to need an unheld record acknowledged.
		if len(pieces) == 0 {
			continue
		}
		if bad.Seq == 0 {
			bad.Seq, bad.Version = pieces[0].Seq, pieces[0].Version
			lo, hi := pieces[0].Extent.Off, pieces[0].Extent.Off+pieces[0].Extent.Len
			for _, p := range pieces[1:] {
				lo, hi = min(lo, p.Extent.Off), max(hi, p.Extent.Off+p.Extent.Len)
			}
			bad.Extent = core.Extent{Off: lo, Len: hi - lo}
		}
		if c.corrupt != nil {
			out, err := c.corrupt(ctx, bad)
			if err != nil {
				return fmt.Errorf("reclaim: dropping the corrupt source of file %v: %w", file, err)
			}
			bad.Outcome = out
			// A source served from another copy is excluded below just the
			// same: the index was repointed at the copy, and the pass's own
			// copies are this run's, not the serving copy's.
		}
		res.Corrupt = append(res.Corrupt, bad)
	}

	var live []pieceInfo
	for i := range srcs {
		src := &srcs[i]
		if src.bad {
			continue
		}
		if c.guard.dropped(file, src.rec) {
			// A drop holds the record: its cut is coming, and a copy of
			// it now would outlive the loss record naming the source.
			continue
		}
		pieces := c.ix.HeldAt(file, src.rec)
		for _, rt := range retained {
			if rt.Record == src.rec {
				pieces = append(pieces, rt.Piece)
			}
		}
		for _, p := range pieces {
			live = append(live, pieceInfo{Piece: p, kind: src.h.Kind, mtime: src.body.MTime, src: src})
		}
	}
	slices.SortFunc(live, func(a, b pieceInfo) int {
		if n := cmp.Compare(a.Extent.Off, b.Extent.Off); n != 0 {
			return n
		}
		return cmp.Compare(a.Skip, b.Skip)
	})
	if len(live) > 0 {
		// The flight opens under the domain, before the first copy appends:
		// a drop that takes the domain after it waits for the repoint.
		c.guard.begin(live[0].src.rec.Segment, file)
	}
	for _, r := range planRuns(live) {
		if err := ctx.Err(); err != nil {
			return err
		}
		payload := make([]byte, r.extent.Len)
		var n int
		for _, p := range r.pieces {
			n += copy(payload[n:], p.src.body.Payload[p.Skip:p.Skip+uint32(p.Extent.Len)])
		}
		// A placement may take only part of the run's payload — the active
		// segment's room ran out, as it does beside the file's own writers,
		// since a copy appends on the file's stream like any write. The
		// rest continues as its own record, the way the write path's split
		// does (RFC 28 §2.2): each piece keeps the run's kind, version and
		// modification time under a sequence number of its own, and lands
		// as its own copy fact covering the sub-extent it placed.
		var placed int64
		for placed < r.extent.Len {
			if err := ctx.Err(); err != nil {
				return err
			}
			seq, err := c.counters.NextSeq()
			if err != nil {
				return err
			}
			rest := payload[placed:]
			// A run shares kind, version and mtime across its pieces; a fill
			// stays a fill, its body carrying no mtime of its own.
			h := format.RecordHeader{
				Kind:    r.pieces[0].kind,
				File:    file,
				Extent:  core.Extent{Off: r.extent.Off + placed, Len: int64(len(rest))},
				Seq:     seq,
				Version: r.pieces[0].Version,
				Tag:     tag,
			}
			body := format.RecordBody{MTime: r.pieces[0].mtime, Payload: rest}
			// decision: the copy appends unadmitted here — the pass that
			// drives the copier holds the admission and refuses a read-only
			// journal before a unit runs, so this appends only after the
			// reserve has already been drawn against. Overturned when a
			// caller reaches the copier outside the pass, which is the day
			// the admission moves in here.
			//
			// A roll refused for want of a reserve spare is the pool's
			// refill racing the unit — the admission drew a unit the
			// ready spare has gone into, and the next one is landing — so
			// the roll waits the pool's own settle once and tries again
			// before erroring: the wait parks on the refill's event, not on
			// a timer, and a refusal standing after it is a real exhaust the
			// caller is told about. Overturned by the pool's refill losing
			// its event, when the wait must go.
			roll := segment.Roll{Repack: true, Pin: c.tracker}
			pl, err := c.streams.For(file).AppendRoll(h, body, roll)
			if err != nil && c.waitSpare != nil && ctx.Err() == nil &&
				errors.Is(err, core.ErrNoSpace) && c.waitSpare(ctx) == nil {
				pl, err = c.streams.For(file).AppendRoll(h, body, roll)
			}
			if err != nil {
				return err
			}
			// decision: a stream that places nothing and reports no error
			// would turn this loop into a spin, so the answer is a unit
			// error, not a retry. Unreachable while an empty segment holds
			// every record's first piece — the stream refuses such a record
			// with ErrSegmentFull before placing — overturned by an
			// AppendRoll that returns a no-byte placement with no error.
			if pl.N <= 0 {
				// The record landed and pinned its segment; no copy fact
				// reaches the caller to carry the pin to its release.
				c.tracker.Unpin(pl.Loc.Segment)
				return fmt.Errorf("reclaim: the copy of file %v at offset %d placed %d of %d bytes", file, h.Extent.Off, pl.N, len(rest))
			}
			res.Copies = append(res.Copies, Copied{
				File:    file,
				Tag:     tag,
				Kind:    h.Kind,
				Version: r.pieces[0].Version,
				Seq:     seq,
				Extent:  core.Extent{Off: r.extent.Off + placed, Len: pl.N},
				At:      c.clock.Now(),
				From:    r.pieces[0].src.rec,
				To:      index.RecordAt{Segment: pl.Loc.Segment, Offset: uint32(pl.Loc.Off)},
				Loc:     pl.Loc,
				// The placement's sources, as re-read under the domain: each
				// live piece the bytes stitched came from, in run order,
				// carrying its own record. A piece straddling a split
				// placement names its source from both copies.
				Sources: sourcesOf(r, r.extent.Off+placed, pl.N),
			})
			placed += pl.N
		}
	}
	return nil
}

// sourcesOf returns the pieces of r that overlap [off, off+n), each carrying
// its own source record, in run order — the live pieces the copy's bytes
// stitched from.
func sourcesOf(r run, off, n int64) []index.Piece {
	var out []index.Piece
	for _, p := range r.pieces {
		if p.Extent.Off < off+n && p.Extent.Off+p.Extent.Len > off {
			out = append(out, p.Piece)
		}
	}
	return out
}

// pieceInfo is one live piece beside the two facts of its verified source the
// grouping reads: the record's content kind and the mtime its verified body
// carried. The source itself sits in src for the append step's stitch; the
// grouping never reads it.
type pieceInfo struct {
	index.Piece
	kind  format.Kind
	mtime int64
	src   *source
}

// run is one copy the plan makes: the file extent it covers, and the pieces
// it stitches in offset order, each carrying the record its bytes read from.
type run struct {
	extent core.Extent
	pieces []pieceInfo
}

// merges reports whether prev and next — neighbours in file order — copy as
// one record: next's extent begins where prev's ends, and the two share the
// keys one record's header can carry. The offloaded bit is a key, but two
// adjacent same-kind pieces with differing bits have no row: no writer marks
// the bit today.
func merges(prev, next pieceInfo) bool {
	return prev.Extent.Off+prev.Extent.Len == next.Extent.Off &&
		prev.Version == next.Version &&
		prev.kind == next.kind &&
		prev.Offloaded == next.Offloaded &&
		// Writes merge only at one mtime: a record's header spells the one
		// mtime its whole payload changed at, so two mtimes cannot ride in
		// one copy. A fill carries no mtime, so nothing separates two fills.
		(prev.kind != format.KindWrite || prev.mtime == next.mtime)
}

// planRuns groups file-sorted live pieces into copy runs: adjacent pieces
// (prev.Extent.Off+prev.Extent.Len == next.Extent.Off) merge when they share
// version, kind, offloaded bit and — for writes — mtime. Kinds never mix in
// a merge, and a gap starts a new run (RFC 1 §4.2).
//
// decision: kinds never mix, so a fill beside a write at one version stays
// two copies. A merged fill would lose its bit at the next crash: one record
// carries one kind and one offloaded mark (RFC 28 §3.2), so the reopen could
// not set the bit the fill's half needs. Ceiling: files whose writes and
// fills alternate keep one index entry per run after a pass; revisit when
// such files reach the extent bound through repack copies, which RFC 28
// §2.3's record format cannot express a fix for today.
func planRuns(pieces []pieceInfo) []run {
	var out []run
	for i := 0; i < len(pieces); {
		j := i + 1
		for j < len(pieces) && merges(pieces[j-1], pieces[j]) {
			j++
		}
		out = append(out, run{
			extent: core.Extent{
				Off: pieces[i].Extent.Off,
				Len: pieces[j-1].Extent.Off + pieces[j-1].Extent.Len - pieces[i].Extent.Off,
			},
			pieces: pieces[i:j],
		})
		i = j
	}
	return out
}
