// Package unread holds the journal's records whose bytes no read attempt
// returned, and the segments they make suspect.
package unread

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/readretry"
)

// Kind distinguishes a record's body from a header the journal can hold
// alone: a body waits for its block, while a header-only record — a removal,
// an offloaded one or a loss — never had bytes to read.
type Kind uint8

const (
	// Content is a record body.
	Content Kind = iota
	// HeaderOnly is a record header without its body.
	HeaderOnly
)

// Ref names one unread range of one segment, and the kind of record it holds.
// Its identity is (Segment, Off): marking and clearing find the same entry
// regardless of the Kind or Len a later pass carries. File names the file the
// record belongs to — a Content record's, or a file-gated header-only one's —
// and is zero for a kind that names no file (a forget) or where the caller
// does not know it.
// The set keeps a known File: a later mark carrying one fills in an entry that
// lacks it, and a mark without one never drops it. Tag is the share the
// record belongs to — the owner of the file-gated kinds, and the only gate a
// forget record has, for a forget names every file of its tag.
type Ref struct {
	core.SegmentRange
	Kind Kind
	File core.FileID
	Tag  core.ShareTag
	// Direct says the journal must read this record's bytes bypassing the
	// page cache alone: a hold whose origin is an unproven-tail first read,
	// whose bytes the cache may show whole while the device holds nothing
	// of them. The recovery seat sets it on the records the tail proof
	// held; a runtime gate that reads a Direct ref may apply its effect
	// only from a direct read's bytes.
	Direct bool
	// OpenFed says the open's own feed registered this record's liveness
	// (a removal the catalog fed on its entry's word is one the open's Rec
	// registration covers). A runtime re-apply of the record must not
	// register it again: the liveness tracker counts every registration,
	// so a double would leave a stale unit behind one release and the
	// segment would never retire.
	OpenFed bool
	// Verified says the record's bytes HAVE read since the mark and the
	// read was judged — verifying at run time, or resolved by the open's tail
	// proof whatever its verdict: its unread (suspect) state has ended, while its file or tag
	// GATE stands until its effect applies — nowhere, at run time, for the
	// kinds with no runtime application rule, which the next open's scan
	// owns. RFC 28 section 3.3 ends the unread state on the read ("until
	// the record reads... by whatever access") and keeps the gate the
	// same sentence serves on, so the two states are separable and this
	// flag is the seam: SuspectSegments counts only unverified refs,
	// FilesUnread and TagsUnread count verified gates too, and a segment
	// holding a verified ref still pins its segment against a retirement
	// by Holds (the record must survive for the next open's apply).
	Verified bool
	// Record, Seq and Version are the record's kind, sequence number and
	// content version as the header or catalog entry naming it gives them:
	// what an acknowledgement of the record decides its effect by. Zero
	// where the marking pass knew no more than the range; a later mark
	// carrying them fills them in, and one without never drops them.
	Record  format.Kind
	Seq     core.Seq
	Version core.Version
	// Tried is the journal clock's Elapsed when the range was marked unread
	// or last handed out by Due: the time its next periodic re-read counts
	// from. The set stamps it; a caller's value is ignored.
	Tried time.Duration
}

// Set holds the journal's records whose bytes no read attempt returned,
// keyed by the segment and file offset each record's range starts at.
//
// ponytail: in-memory only, so a restart forgets what was unread and the
// open meets it again by reading — the seed an open hands the journal the
// core serves (State.Unread) is the one hand-off there is; one map under one
// mutex, O(1) per access, with atomic empty-state counters keeping the common
// read-path queries — nothing unread — lock-free. Upgrade to a sharded map if
// a profile shows the mutex contended while unread ranges are held.
//
// ponytail: Try marks a range after its read returns, so a mark landing
// after Retired(seg) of the same segment re-creates the entry and leaves
// the segment suspect for good, and the same ordering leaves a stale mark
// after a concurrent success: two Trys on a marked range, one reading bytes
// and clearing it while the other still in its read fails and marks it
// again, leave the range unread and its segment suspect after a read
// returned bytes, until the next access clears it. The set relies on its
// caller never retiring a segment while a read of it is in flight and on
// the next access following a concurrent failure. The re-read worker has
// the same window: its read clears a range on bytes alone and it marks the
// range again when they do not verify, so an Acknowledge or a retire landing
// between the two brings the range back until the next pass prunes it.
// Upgrade to a mark conditional on the segment still being live and on
// nothing having cleared the range since the read started, once a caller
// exists that retires or races on one.
type Set struct {
	// decision: mu is a leaf: every critical section is map and counter
	// work, and the read a Try makes runs with it released.
	mu      sync.Mutex
	entries map[core.SegmentID]map[int64]Ref
	// files counts, per file, the HeaderOnly refs whose file is known: a
	// header-only record's effect cannot be told without reading it, so a
	// file that holds one serves no read until it reads. A content ref is
	// not counted — its own extent is refused by the read on it, and an
	// offloaded one resolves as Remote rather than failing the file.
	// tags counts the same, but per share tag, for the kinds that name no
	// file of their own — a forget — so an unread one gates every file of
	// its tag.
	files map[core.FileID]int
	tags  map[core.ShareTag]int
	// pending holds the files a drop left to do in a segment an unread
	// record pins (SetPending): each serves no read, as a file an unread
	// header-only record gates, until a later drop does it.
	pending map[core.FileID]bool
	// suspect counts the segments holding a ref no read has answered, the
	// figure Stats serves and the selector prunes; holds counts every
	// segment holding any ref at all, verified gates included, the figure
	// a retirement consults: a verified gate's record must survive for the
	// next open's apply, so its segment never unlinks while the gate
	// stands.
	holds   map[core.SegmentID]int
	suspect atomic.Int64
	// total counts the held refs, fileGates the distinct files gated by
	// files or pending, tagGates the tags gated, and contentRefs the held
	// Content refs. The read path checks these before taking mu, so queries
	// with nothing unread return without taking mu; each is maintained under
	// mu.
	total       atomic.Int64
	fileGates   atomic.Int64
	tagGates    atomic.Int64
	contentRefs atomic.Int64
	clk         core.Clock
	// suspected receives, without blocking, each time a segment becomes
	// suspect, so a worker idle while nothing is unread wakes.
	suspected chan struct{}
}

// New returns an empty set reading the journal's clock.
func New(clk core.Clock) *Set {
	return &Set{
		entries:   map[core.SegmentID]map[int64]Ref{},
		files:     map[core.FileID]int{},
		tags:      map[core.ShareTag]int{},
		pending:   map[core.FileID]bool{},
		holds:     map[core.SegmentID]int{},
		clk:       clk,
		suspected: make(chan struct{}, 1),
	}
}

// Seed adds every ref a caller already holds unread — the records an open met
// with no read returning their bytes — as if each had been marked. Seeding a
// range the set already holds changes nothing.
func (s *Set) Seed(refs []Ref) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ref := range refs {
		s.markLocked(ref)
	}
}

// Mark records ref as unread, as the journal's own read paths hold a record
// whose bytes a read could not return. Marking a range twice counts it once.
func (s *Set) Mark(ref Ref) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markLocked(ref)
}

// Clear drops the range starting at ref.Off of ref.Segment, if it is unread:
// the answer a read that returned the range's bytes gives.
func (s *Set) Clear(ref Ref) {
	if s.total.Load() == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ref, ok := s.entries[ref.Segment][ref.Off]; ok {
		s.dropLocked(ref)
	}
}

// Verify ends ref's unread state alone: its bytes have read and verified, so
// its segment stops being suspect and Stats stops counting it, while the
// file-or-tag gate a held kind still owns stays — the gate lifts only when
// the record's effect applies, which for the kinds with no runtime rule is
// the next open's scan. A ref the set does not hold is nothing to verify.
func (s *Set) Verify(ref Ref) {
	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.entries[ref.Segment][ref.Off]
	if !ok || held.Verified {
		return
	}
	held.Verified = true
	s.entries[ref.Segment][ref.Off] = held
	if !anyUnverified(s.entries[ref.Segment]) {
		s.suspect.Add(-1)
	}
}

// FilesUnread reports whether file id holds a header-only record no read
// returned, or a drop left it pending (SetPending): every read of the file
// fails until that record reads, or that drop is done.
func (s *Set) FilesUnread(id core.FileID) bool {
	if s.fileGates.Load() == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.files[id] > 0 || s.pending[id]
}

// SetPending makes file id unread, on, or ends that, off: the gate a drop
// sets on a file whose extents it could not drop because an unread record
// pins their segment. It holds no ref and pins no segment, and it is not
// the record's to lift: a read of the pinning record leaves it standing,
// and only the drop that finishes the file's extents clears it. Setting it
// twice sets it once.
func (s *Set) SetPending(id core.FileID, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		if !s.pending[id] {
			if s.files[id] == 0 {
				s.fileGates.Add(1)
			}
			s.pending[id] = true
		}
	} else if s.pending[id] {
		delete(s.pending, id)
		if s.files[id] == 0 {
			s.fileGates.Add(-1)
		}
	}
}

// TagsUnread reports whether the share tag holds one of the same records:
// a forget record names no file of its own, so an unread one gates every
// file of its tag.
func (s *Set) TagsUnread(tag core.ShareTag) bool {
	if s.tagGates.Load() == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tags[tag] > 0
}

// FileRefs returns every HeaderOnly ref gating file id or its share tag, in
// the order the marks landed. A runtime mark enters the set through Mark as
// the open's seed enters through Seed, so a caller retrying the file's gates
// reads the refs from the set — the one home the two paths share.
func (s *Set) FileRefs(id core.FileID, tag core.ShareTag) []Ref {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Ref
	for _, offs := range s.entries {
		for _, ref := range offs {
			if ref.Kind != HeaderOnly {
				continue
			}
			if ref.File == id || (ref.File == (core.FileID{}) && ref.Tag != 0 && ref.Tag == tag) {
				out = append(out, ref)
			}
		}
	}
	return out
}

// Files returns the files of share tag whose gate a header-only record holds,
// read since or not (FilesUnread), each once, in no order: a file whose every
// record is one of them has nothing in the index.
func (s *Set) Files(tag core.ShareTag) []core.FileID {
	if s.fileGates.Load() == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[core.FileID]bool{}
	var out []core.FileID
	for _, offs := range s.entries {
		for _, ref := range offs {
			if ref.Kind != HeaderOnly || ref.File == (core.FileID{}) || ref.Tag != tag || seen[ref.File] {
				continue
			}
			seen[ref.File] = true
			out = append(out, ref.File)
		}
	}
	return out
}

// ContentRefs returns every Content ref of file id the set holds, verified
// or not, in no order. The caller judges which of them live — a ref whose
// extent another record superseded is dead (RFC 28 section 3.3's own rule),
// its bytes never serve and it must not gate the file — and retries them.
func (s *Set) ContentRefs(id core.FileID) []Ref {
	if s.contentRefs.Load() == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Ref
	for _, offs := range s.entries {
		for _, ref := range offs {
			if ref.Kind == Content && ref.File == id {
				out = append(out, ref)
			}
		}
	}
	return out
}

// Try reads ref's bytes through the bound's retries and keeps the custody
// the set exists to hold: a range no attempt reads is marked unread, and a
// range that reads is cleared, so the next access of it goes to the block
// store alone.
//
// A range already unread gets one attempt only — it has failed once, so
// nothing but the one quick try is spent asking the device again — while a
// range no read has failed yet gets readretry.Attempts of them: a fresh
// failure may be the transient one the bound was written for. Both run
// inside the bound's window, on the journal's clock.
//
// The set keeps its record even when a context ends the retries: a range
// whose bytes no attempt read is unread whatever ended them, so one whose
// read failed before the context did is marked — while nothing is marked of
// a context that ended before any attempt started, since no read ever
// failed. The context's error is returned when it is what ended the
// retries, bare, so the caller answers at its deadline with its own
// cancellation; a context ending during the last permitted attempt returns
// that attempt's failure, wrapped in ErrUnreadable, as the bound does: the
// attempt, not the context, was what spent it. A read ending in nil has
// said everything — bytes or none — and the range is cleared whatever it
// was before.
func (s *Set) Try(ctx context.Context, ref Ref, read func() ([]byte, error)) ([]byte, error) {
	attempts := readretry.Attempts
	if s.Unread(ref) {
		attempts = 1
	}
	var b []byte
	tried, err := readretry.Do(ctx, s.clk, attempts, func() (err error) {
		b, err = read()
		return err
	})
	switch {
	case err == nil:
		s.clear(ref)
		return b, nil
	case ctx.Err() != nil && errors.Is(err, ctx.Err()):
		if tried > 0 {
			s.mark(ref)
		}
		return nil, err
	default:
		s.mark(ref)
		return nil, fmt.Errorf("%w: segment %d offset %d: %w",
			core.ErrUnreadable, ref.Segment, ref.Off, err)
	}
}

// Gated reports whether the range starting at ref.Off of ref.Segment is one
// the set holds at all, verified or not: the runtime retry reads this, for
// a verified gate of a no-apply kind is as much a gate as an unverified
// one — only the record's actual apply (or the next open's kinds pass)
// ends it, never a read alone.
func (s *Set) Gated(ref Ref) bool {
	if s.total.Load() == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.entries[ref.Segment][ref.Off]
	return ok
}

// Unread reports whether the range starting at ref.Off of ref.Segment is one
// the open met unread and no read has answered since.
func (s *Set) Unread(ref Ref) bool {
	if s.total.Load() == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.entries[ref.Segment][ref.Off]
	return ok && !held.Verified
}

// Direct reports whether the ref the set holds at ref's (segment, offset)
// is one whose origin is an unproven-tail first read: only the device's own
// bytes — a direct read — may clear it (RFC 28 section 3.3's tail rule). A
// ref the set does not hold answers false.
func (s *Set) Direct(ref Ref) bool {
	if s.total.Load() == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.entries[ref.Segment][ref.Off]
	return ok && held.Direct
}

// Suspect reports whether seg holds any unread range, so a caller writing a
// fresh copy of it must expect torn or missing bodies. A verified gate does
// not make its segment suspect — its record's bytes have read — but holds it
// against retirement all the same (Holds).
func (s *Set) Suspect(seg core.SegmentID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ref := range s.entries[seg] {
		if !ref.Verified {
			return true
		}
	}
	return false
}

// Holds reports whether seg holds any unread record at all, verified gates
// included: the retirement guards read it, for a verified gate's segment
// must survive until the next open applies the record's effect.
func (s *Set) Holds(seg core.SegmentID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries[seg]) > 0
}

// Ranges returns seg's unread ranges as SegmentRange values, sorted by file
// offset. The slice is a copy: mutating or appending to it leaves the set
// unchanged.
func (s *Set) Ranges(seg core.SegmentID) []core.SegmentRange {
	refs := s.Refs(seg)
	ranges := make([]core.SegmentRange, len(refs))
	for i, ref := range refs {
		ranges[i] = ref.SegmentRange
	}
	return ranges
}

// Refs is Ranges with the kind of record each range holds, sorted by file
// offset. The slice is a copy.
func (s *Set) Refs(seg core.SegmentID) []Ref {
	s.mu.Lock()
	defer s.mu.Unlock()
	refs := make([]Ref, 0, len(s.entries[seg]))
	for _, ref := range s.entries[seg] {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Off < refs[j].Off })
	return refs
}

// Retired drops every unread range of seg: the segment is gone from the
// node, so none of its unread remains. Retiring a segment the set never saw
// changes nothing.
func (s *Set) Retired(seg core.SegmentID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	offs := s.entries[seg]
	if len(offs) == 0 {
		return
	}
	for _, ref := range offs {
		s.dropLocked(ref)
	}
}

// PruneDead drops the unread ranges of seg at the listed offsets, each judged
// dead by the caller — RFC 28 section 3.3's rule that a dead unread content
// record, one that backs no held or retained extent, pins nothing and keeps
// its segment unselected. An unread header-only record is never dead, so no
// caller lists one; the suspect count moves only when the segment's last
// unread range goes. A segment the set no longer holds — a concurrent clear
// retired it first — is a no-op, its count already moved.
func (s *Set) PruneDead(seg core.SegmentID, offs []int64) {
	if len(offs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.entries[seg]
	if m == nil {
		return // a concurrent clear took the segment first
	}
	for _, off := range offs {
		if ref, ok := m[off]; ok {
			s.dropLocked(ref)
		}
	}
}

// Due returns every unread range whose last try is at least every before
// now, stamping each as tried at now, so a periodic re-read reads a range
// once per period whatever else reads it. next is Next's answer once the
// ranges handed out are stamped.
//
// ponytail: Due and Next each walk the whole set under the mutex, about
// three walks a re-read pass, which a set of a few unread ranges never
// notices. Upgrade to a heap of ranges by due time once a profile shows a
// pass holding the mutex against reads.
func (s *Set) Due(now, every time.Duration) (due []Ref, next time.Duration) {
	if s.suspect.Load() == 0 {
		return nil, now + every
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, offs := range s.entries {
		for off, ref := range offs {
			if ref.Verified || ref.Tried+every > now {
				continue
			}
			ref.Tried = now
			offs[off] = ref
			due = append(due, ref)
		}
	}
	return due, s.nextLocked(now, every)
}

// Next returns the Elapsed at which the earliest unread range comes due, from
// each range's own last try, or now+every when none is unread.
func (s *Set) Next(now, every time.Duration) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextLocked(now, every)
}

func (s *Set) nextLocked(now, every time.Duration) time.Duration {
	next, any := time.Duration(0), false
	for _, offs := range s.entries {
		for _, ref := range offs {
			if ref.Verified {
				continue
			}
			if at := ref.Tried + every; !any || at < next {
				next, any = at, true
			}
		}
	}
	if !any {
		return now + every
	}
	return next
}

// Attempted stamps ref's range as tried at now: the time a re-read of it
// ended, which its next periodic re-read counts from.
func (s *Set) Attempted(ref Ref, now time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.entries[ref.Segment][ref.Off]; ok {
		held.Tried = now
		s.entries[ref.Segment][ref.Off] = held
	}
}

// Suspected returns a channel that receives once a segment becomes suspect
// after the last receive.
func (s *Set) Suspected() <-chan struct{} { return s.suspected }

// becameSuspect counts one more suspect segment and wakes Suspected.
func (s *Set) becameSuspect() {
	s.suspect.Add(1)
	select {
	case s.suspected <- struct{}{}:
	default:
	}
}

// SuspectSegments returns how many distinct segments hold unread ranges.
// SuspectSegments is a maintained value, never a walk: its atomic read takes
// no lock, so Stats may read it while a mark or a clear holds the set's own.
func (s *Set) SuspectSegments() int {
	return int(s.suspect.Load())
}

// mark records ref as unread. Marking a range twice counts it once.
func (s *Set) mark(ref Ref) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markLocked(ref)
}

// markLocked is mark under the lock the caller holds. A re-mark of a range
// the set already holds fills a missing file, and makes a verified entry
// unread again: its last read failed.
func (s *Set) markLocked(ref Ref) {
	offs := s.entries[ref.Segment]
	if held, ok := offs[ref.Off]; ok {
		switch {
		case held.File == (core.FileID{}) && ref.File != (core.FileID{}):
			old := held
			held.File = ref.File
			if held.Tag == 0 {
				held.Tag = ref.Tag
			}
			offs[ref.Off] = held
			s.dropFile(old)
			s.noteFile(held)
		case held.Tag == 0 && ref.Tag != 0:
			held.Tag = ref.Tag
			offs[ref.Off] = held
			if held.File == (core.FileID{}) {
				s.noteFile(held)
			}
		}
		if held.Record == 0 && ref.Record != 0 {
			held.Record, held.Seq, held.Version = ref.Record, ref.Seq, ref.Version
			offs[ref.Off] = held
		}
		if held.Verified && !ref.Verified {
			// A read that fails again after the record read is unread
			// again: the gate stood throughout, but the segment is suspect.
			if !anyUnverified(offs) {
				s.becameSuspect()
			}
			held.Verified = false
			held.Tried = s.clk.Elapsed()
			offs[ref.Off] = held
		}
		return
	}
	ref.Tried = s.clk.Elapsed()
	if offs == nil {
		offs = map[int64]Ref{}
		s.entries[ref.Segment] = offs
	}
	if !ref.Verified && !anyUnverified(offs) {
		// The per-segment gauge: this mark is the segment's first
		// unverified ref, so the count names the segment once, not per
		// record.
		s.becameSuspect()
	}
	s.holds[ref.Segment]++
	offs[ref.Off] = ref
	s.total.Add(1)
	if ref.Kind == Content {
		s.contentRefs.Add(1)
	}
	s.noteFile(ref)
}

// noteFile counts ref against its file — and, for a forget, its tag — when
// it is a HeaderOnly ref, the counts FilesUnread and TagsUnread read. Only
// the kinds whose effect the journal cannot tell without their bytes gate
// here. A content ref gates its file too, but through the datapath's
// contentUnread, which judges its liveness against the index.
func (s *Set) noteFile(ref Ref) {
	if ref.Kind != HeaderOnly {
		return
	}
	if ref.File != (core.FileID{}) {
		if s.files[ref.File] == 0 && !s.pending[ref.File] {
			s.fileGates.Add(1)
		}
		s.files[ref.File]++
	}
	// A header-only ref that names no file of its own — a forget — gates
	// its tag: every file of the share serves no read until it reads.
	if ref.File == (core.FileID{}) && ref.Tag != 0 {
		if s.tags[ref.Tag] == 0 {
			s.tagGates.Add(1)
		}
		s.tags[ref.Tag]++
	}
}

// dropFile uncounts ref's file and tag, when they are ones noteFile counted.
func (s *Set) dropFile(ref Ref) {
	if ref.Kind != HeaderOnly {
		return
	}
	if ref.File != (core.FileID{}) {
		if n := s.files[ref.File]; n <= 1 {
			if n == 1 && !s.pending[ref.File] {
				s.fileGates.Add(-1)
			}
			delete(s.files, ref.File)
		} else {
			s.files[ref.File] = n - 1
		}
	}
	if ref.File == (core.FileID{}) && ref.Tag != 0 {
		if n := s.tags[ref.Tag]; n <= 1 {
			if n == 1 {
				s.tagGates.Add(-1)
			}
			delete(s.tags, ref.Tag)
		} else {
			s.tags[ref.Tag] = n - 1
		}
	}
}

// clear drops the range starting at ref.Off of ref.Segment, if it is unread.
func (s *Set) clear(ref Ref) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.entries[ref.Segment][ref.Off]; ok {
		s.dropLocked(held)
	}
}

// dropLocked removes one held ref under the lock the caller holds: the entry
// goes, its file and tag counts go with it, the segment's hold and — while
// the ref was unverified — its suspect count go too.
func (s *Set) dropLocked(ref Ref) {
	offs := s.entries[ref.Segment]
	held, ok := offs[ref.Off]
	if !ok {
		return
	}
	delete(offs, ref.Off)
	s.total.Add(-1)
	if held.Kind == Content {
		s.contentRefs.Add(-1)
	}
	s.dropFile(held)
	s.holds[ref.Segment]--
	if s.holds[ref.Segment] <= 0 {
		delete(s.holds, ref.Segment)
	}
	if !held.Verified && !anyUnverified(offs) {
		s.suspect.Add(-1)
	}
	if len(offs) == 0 {
		delete(s.entries, ref.Segment)
	}
}

// anyUnverified reports whether offs still holds an unverified ref after the
// drop its caller made: the gauge falls only when the last unverified ref of
// the segment goes.
func anyUnverified(offs map[int64]Ref) bool {
	for _, held := range offs {
		if !held.Verified {
			return true
		}
	}
	return false
}
