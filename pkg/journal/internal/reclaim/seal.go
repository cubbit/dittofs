package reclaim

import (
	"errors"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Sealer seals the active segments a pass needs to reach: an active segment
// is no candidate, so the bytes it holds stay out of any selection until it
// is sealed. A share-scoped pass seals each stream's open segment holding
// bytes of the share; a zero-scoped pass, which answers a journal-wide
// capacity refusal, seals each stream's open segment that would be a
// candidate once sealed. Each seal's marker is admitted from the reserved
// headroom, and at most one segment per stream stays sealed this way until it
// is retired.
//
// decision: the share-scoped rule is what RFC 1 §10 question 5 words, which
// §7.2 does not state yet. The zero-scope extension is this code's reading of
// RFC 8 §10.2, whose journal-wide refusals call Repack with a zero scope and
// need the same sealing for every stream, less a segment a liveness pin holds.
// The marker draws on the headroom, and the seals are capped at one per stream
// until repack retires it. A §7.2 text that differs — another reserve for the
// marker, or no cap of one per stream — replaces it. The cap's own ceiling: a
// sealed segment the retirement cannot take, one a hold keeps or a window
// pins, keeps its stream from sealing another until it goes.
type Sealer struct {
	streams *segment.Streams
	set     *segment.Set
	// live answers how many bytes of id's payload the index still holds. Nil
	// means no live figure is known, so any segment holding a record is worth
	// sealing.
	live func(core.SegmentID) int64
	// admit asks the headroom for the marker, drawn counts the admitted
	// draw once the seal landed and refund returns it when the seal failed.
	// All three may be nil: a sealer over a journal with no headroom to
	// draw.
	admit  func(capacity.RecordClass) (capacity.Draw, error)
	drawn  func(capacity.Draw, core.SegmentID)
	refund func(capacity.Draw)

	// decision: mu is unranked: it guards the book alone and is held across
	// one read of the set's state, whose lock is a leaf that takes nothing
	// back; the seal's I/O runs outside it, behind the entry the book already
	// carries. Withdraw the unranking if a path under it ever takes a lock
	// that could ask the sealer back.
	mu sync.Mutex
	// sealed is, per stream, the segment this sealer closed and the set has
	// not yet retired.
	sealed map[int]core.SegmentID
}

// NewSealer returns a sealer over streams and the set they share, reading the
// live bytes of a segment through live and drawing the marker's admission
// through admit, drawn and refund.
func NewSealer(streams *segment.Streams, set *segment.Set, live func(core.SegmentID) int64, admit func(capacity.RecordClass) (capacity.Draw, error), drawn func(capacity.Draw, core.SegmentID), refund func(capacity.Draw)) *Sealer {
	if streams == nil || set == nil {
		panic("reclaim: NewSealer needs its streams and its segment set")
	}
	return &Sealer{streams: streams, set: set, live: live, admit: admit, drawn: drawn, refund: refund, sealed: map[int]core.SegmentID{}}
}

// SealShare seals, on each stream that may take one, the open segment holding
// bytes of share, and returns how many it sealed. A stream whose earlier seal
// is still in the set, or whose open segment holds none of the share's bytes,
// seals nothing; a refused admission or a failed seal skips the stream and
// leaves it as it was, for the pass runs on with what it can already select.
//
// decision: SealShare does not test liveness pins: its rule qualifies an open
// segment by the share's bytes whether their records are live or dead, so a
// pin cannot make the predicate read in-flight bytes as dead. A pinned
// segment's retirement still waits on the tracker's pin count until its
// publish names the record. Overturned by a share rule narrowed to
// unreclaimed bytes, where an in-flight record's charge would read as dead.
func (s *Sealer) SealShare(share core.ShareTag) int {
	rows := s.set.Snapshot()
	n := 0
	for i := range s.streams.Len() {
		st := s.streams.Stream(i)
		id, ok := st.OpenSegment()
		if !ok || !holds(rows, id, share) {
			continue
		}
		if !s.reserve(i, id) {
			continue
		}
		if s.seal(st, i, id) {
			n++
		}
	}
	return n
}

// SealAll seals, on each stream that may take one, the open segment that
// would be a candidate once sealed, and returns how many it sealed. A stream
// whose earlier seal is still in the set, whose open segment is pinned, or
// whose open segment holds no record worth sealing, seals nothing. liveHeader
// reports whether a header-only segment holds a record a pass would carry; nil
// means no such record is known, so every header-only segment is worth
// sealing. pinned reports whether a segment holds any liveness pin; nil treats
// none as pinned.
func (s *Sealer) SealAll(liveHeader, pinned func(core.SegmentID) bool) int {
	rows := s.set.Snapshot()
	n := 0
	for i := range s.streams.Len() {
		st := s.streams.Stream(i)
		id, ok := st.OpenSegment()
		// decision: a pinned segment is skipped, so reclaimable bytes in it
		// wait for a later pass. The snapshot is read first, the pin next,
		// and the live bytes last: a record pins its segment before AddRecord
		// charges it and unpins only after publish names it, so that order
		// never judges an in-flight record dead — a pin seen set skips the
		// segment, and one already released means the later live read sees
		// the published bytes. A record pinned after the snapshot joins a
		// segment the snapshot already judged worth sealing, and its pin keeps
		// the segment held until publish names it. Overturned by a stream
		// observed pinned on every pass while its dead bytes hold the journal
		// at its limit.
		if !ok || (pinned != nil && pinned(id)) || !s.worthSealingLive(rows, id, liveHeader) {
			continue
		}
		if !s.reserve(i, id) {
			continue
		}
		if s.seal(st, i, id) {
			n++
		}
	}
	return n
}

// worthSealingLive reports whether id would pass the selector's dead-payload
// floor once sealed early: it holds records and either no payload
// (header-only records) or some of its payload is dead. A segment holding
// no record has nothing to reclaim and is skipped, as is a fully live
// payload segment: an early seal returns its free tail, after which the
// selector's floor keeps it out, and it would hold the stream's one seal
// slot until it went. A segment the set no longer holds active is skipped
// as well: it is already a candidate or gone.
//
// decision: a header-only segment is skipped while it holds a record a pass
// would carry: the selector treats a live header-only record as live, so
// sealing it would copy it into another segment and free the same storage
// every pass, never reaching a pass that frees nothing. Once its records are
// all droppable, sealing it reclaims it. Overturned by a selector that can
// tell a live header-only record from a dead one.
func (s *Sealer) worthSealingLive(rows []segment.Row, id core.SegmentID, liveHeader func(core.SegmentID) bool) bool {
	for _, r := range rows {
		if r.ID != id {
			continue
		}
		if r.State != segment.Active {
			return false
		}
		if r.RecordBytes == 0 {
			return false
		}
		net := r.RecordBytes - r.Overhead
		if net == 0 {
			return liveHeader == nil || !liveHeader(id)
		}
		return s.live == nil || net-s.live(id) > 0
	}
	return false
}

// holds reports whether the row of id holds bytes of share.
//
// decision: this is an approximation of "holds the share's unreclaimed bytes".
// No per-share, per-segment unreclaimed figure exists, so any open segment
// holding bytes of the share qualifies, including one that is fully live. Such
// a segment is sealed, then pins the stream's single slot and stays booked if
// repack cannot retire it. Overturned by a per-share per-segment unreclaimed
// figure, the same upgrade the per-segment unreclaimed figure's marker names.
func holds(rows []segment.Row, id core.SegmentID, share core.ShareTag) bool {
	for _, r := range rows {
		if r.ID == id {
			return r.Tags[share] > 0
		}
	}
	return false
}

// reserve enters id as stream i's sealed segment, unless the stream's earlier
// one is still in the set. The entry is taken before the seal's I/O, so two
// passes asking at once seal one segment, and dropped again when the seal
// fails.
func (s *Sealer) reserve(i int, id core.SegmentID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.sealed[i]; ok {
		if _, err := s.set.State(prev); err == nil {
			return false
		}
	}
	s.sealed[i] = id
	return true
}

// seal closes id on stream i early, with its marker admitted first.
func (s *Sealer) seal(st *segment.Stream, i int, id core.SegmentID) bool {
	var draw capacity.Draw
	if s.admit != nil {
		d, err := s.admit(capacity.Seal)
		if err != nil || !d.Append {
			s.release(i, id)
			return false
		}
		draw = d
	}
	if _, err := st.SealOpen(id, true); err != nil {
		if errors.Is(err, segment.ErrLedgerDisagrees) {
			// decision: the marker, footer and trailer are durable and only
			// the ledger refused, so the seal stands and its draw stands:
			// the segment's retirement credits it. Refunding would hand back
			// a charge for bytes on disk. Overturned by a ledger refusal that
			// leaves the seal unwritten, which WriteSeal answers with another
			// error.
			if s.drawn != nil {
				s.drawn(draw, id)
			}
		} else if s.refund != nil {
			s.refund(draw)
		}
		// A segment the failure ended, or another seal closed, stays booked
		// until it goes; one still open was never closed, so its stream may
		// be asked again.
		if errors.Is(err, segment.ErrNotOpenSegment) {
			s.release(i, id)
			return false
		}
		if state, serr := s.set.State(id); serr != nil || state == segment.Active {
			s.release(i, id)
		}
		return false
	}
	if s.drawn != nil {
		s.drawn(draw, id)
	}
	return true
}

// release drops stream i's booking of id.
func (s *Sealer) release(i int, id core.SegmentID) {
	s.mu.Lock()
	if s.sealed[i] == id {
		delete(s.sealed, i)
	}
	s.mu.Unlock()
}
