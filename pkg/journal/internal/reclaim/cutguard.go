package reclaim

import (
	"cmp"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// CutGuard orders a drop's cut of a record against the repack copies of it.
// A copy takes a new sequence number and keeps its source's version, so a
// loss record naming the source never reaches the copy: a copy appended
// before the cut and repointed after it would stand on disk holding the
// dropped bytes, and serve them again after a restart (RFC 1 section 3.3,
// "a repack copy whose held check ran before it is abandoned").
//
// The two sides meet under the file's append domain. A unit that appends a
// copy of a file's pieces out of a segment opens a flight for that segment
// and file first, under the domain, and the pass ends the flight once the
// unit has repointed or abandoned its copies. A drop, under the domain,
// waits out any flight over its record's segment and file — the pieces have
// then moved to the copy, and the drop reads them again there — and marks
// the record dropping before it lets the domain go; the copier, under the
// domain, copies nothing of a record marked dropping, so no copy starts
// between the drop's look and its cut.
//
// A nil *CutGuard guards nothing: the copier copies and the drop never
// waits, the wiring a test that drives the copier alone takes.
type CutGuard struct {
	// decision: mu is a leaf: it guards the guard's four maps alone, nothing
	// is called while it is held, and a waiter waits on a flight's channel
	// with it released. Overturned by a callback run under it.
	mu       sync.Mutex
	flights  map[core.SegmentID]*flight
	dropping map[dropKey]int
	// wants holds, per file and version, the extents a drop has begun
	// cutting — a drop raises its piece before it first reads the piece's
	// placements — and moved holds, per file and version, the placements a
	// repack unit has moved one of those pieces away from, each entry the
	// whole piece as the unit read it, so a later drop of the same piece
	// can name the source a copy displaced however many units passed in
	// between. A want spans the failed calls too, so a unit that repoints
	// after a drop refused a source's loss record leaves the source
	// findable for the retry.
	wants map[pieceKey][]wantedExtent
	moved map[pieceKey][]index.Piece
	// reported holds, per file and version, the moved-away sources whose
	// loss a DropSuperseded pending answer has already reported with the bit
	// written here, so the repeat dropping the copy reports nothing twice.
	reported map[pieceKey][]reportedSource
}

// reportedSource is one moved-away source whose pending answer reported its
// loss, with the offloaded bit the event carried.
type reportedSource struct {
	piece     index.Piece
	offloaded bool
}

// pieceKey is the identity a drop names its piece by: the file whose content
// it is and the content's version. The extents hang off it, so two pieces of
// one file at one version keep separate wants and chain their moves over the
// same row.
type pieceKey struct {
	file    core.FileID
	version core.Version
}

// wantedExtent is one extent a drop wants the moves of, with the number of
// drops asking: one piece can be raised by each of several drops, and a
// mark set between two extents of one file and version raises both.
type wantedExtent struct {
	off, n int64
	ref    int
	// sticky counts refs left by calls that ended pending or in error, for
	// a retry to ride on: a successful call's unwant clears them with its
	// own ref so a repeated drop leaves no want behind.
	sticky int
}

type flight struct {
	files map[core.FileID]bool
	done  chan struct{}
}

type dropKey struct {
	file core.FileID
	rec  index.RecordAt
}

// NewCutGuard returns a guard with no flight and no drop.
func NewCutGuard() *CutGuard {
	return &CutGuard{flights: map[core.SegmentID]*flight{}, dropping: map[dropKey]int{},
		wants: map[pieceKey][]wantedExtent{}, moved: map[pieceKey][]index.Piece{},
		reported: map[pieceKey][]reportedSource{}}
}

// begin opens the flight of seg for file, before the copier appends a copy
// of file's pieces out of seg. The caller holds file's append domain.
func (g *CutGuard) begin(seg core.SegmentID, file core.FileID) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	f := g.flights[seg]
	if f == nil {
		f = &flight{files: map[core.FileID]bool{}, done: make(chan struct{})}
		g.flights[seg] = f
	}
	f.files[file] = true
}

// end closes seg's flight, waking every drop that waits on it: the unit's
// copies are repointed, or abandoned with the source still holding them.
func (g *CutGuard) end(seg core.SegmentID) {
	if g == nil {
		return
	}
	g.mu.Lock()
	f := g.flights[seg]
	delete(g.flights, seg)
	g.mu.Unlock()
	if f != nil {
		close(f.done)
	}
}

// dropped reports whether rec of file is marked dropping. The caller holds
// file's append domain.
func (g *CutGuard) dropped(file core.FileID, rec index.RecordAt) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dropping[dropKey{file, rec}] > 0
}

// Hold is the drop's half, called under file's append domain. Where a unit
// has copies of file's pieces out of rec's segment in flight, it answers the
// flight's channel, closed when the flight ends, and marks nothing: the
// caller lets the domain go, waits, and reads its pieces again. Otherwise it
// marks rec dropping and answers the release that ends the mark, which the
// caller runs once its cut is in the index; until then no copy of rec
// starts.
func (g *CutGuard) Hold(file core.FileID, rec index.RecordAt) (wait <-chan struct{}, release func()) {
	if g == nil {
		return nil, func() {}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if f := g.flights[rec.Segment]; f != nil && f.files[file] {
		return f.done, nil
	}
	k := dropKey{file, rec}
	g.dropping[k]++
	var once sync.Once
	return nil, func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.dropping[k]--; g.dropping[k] <= 0 {
				delete(g.dropping, k)
			}
		})
	}
}

// Want raises a drop's interest in the moves of the piece (off, n) of file
// at version v, and answers the release that ends it. Raised before the drop
// first reads the piece's placements, it makes every repack that moves the
// piece — while the drop runs and after a failed call alike — record the
// placement it moved away from, where the drop's own reading can no longer
// find it. The release runs when the drop has cut the piece and named every
// place it ever sat: a copy of a cut piece copies nothing, so nothing after
// it is recorded. A drop that never completes leaves its want, and with it
// the moves it gathered, for its retry's wants to ride on.
func (g *CutGuard) Want(file core.FileID, e core.Extent, v core.Version) (unwant func()) {
	if g == nil {
		return func() {}
	}
	g.mu.Lock()
	k := pieceKey{file, v}
	for i := range g.wants[k] {
		if g.wants[k][i].off == e.Off && g.wants[k][i].n == e.Len {
			g.wants[k][i].ref++
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() { g.unwant(k, e) })
			}
		}
	}
	g.wants[k] = append(g.wants[k], wantedExtent{off: e.Off, n: e.Len, ref: 1})
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() { g.unwant(k, e) })
	}
}

// KeepWant marks one ref of the drop's want on (file, extent, version) as
// left by a call that ended pending or in error, so the next successful
// call's unwant clears it with its own instead of leaving the want behind.
func (g *CutGuard) KeepWant(file core.FileID, e core.Extent, v core.Version) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	ws := g.wants[pieceKey{file, v}]
	for i := range ws {
		if ws[i].off == e.Off && ws[i].n == e.Len {
			if ws[i].sticky < ws[i].ref {
				ws[i].sticky++
			}
			return
		}
	}
}

func (g *CutGuard) unwant(k pieceKey, e core.Extent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ws := g.wants[k]
	for i := range ws {
		if ws[i].off == e.Off && ws[i].n == e.Len {
			ws[i].ref--
			ws[i].ref -= ws[i].sticky
			ws[i].sticky = 0
			if ws[i].ref <= 0 {
				g.wants[k] = slices.Delete(ws, i, i+1)
				if len(g.wants[k]) == 0 {
					delete(g.wants, k)
					delete(g.moved, k)
					delete(g.reported, k)
				}
			}
			return
		}
	}
}

// wantsLocked reports whether some drop wants the moves of a piece of file at
// version v overlapping extent e. The caller holds mu.
func (g *CutGuard) wantsLocked(file core.FileID, e core.Extent, v core.Version) bool {
	for _, w := range g.wants[pieceKey{file, v}] {
		if piecesOverlap(w.off, w.n, e.Off, e.Len) {
			return true
		}
	}
	return false
}

// noteMoved records sc — a source piece a unit's repoint is moving away, as
// the unit read it — when some drop wants the moves of the piece it belongs
// to, so the drop can name the source its copy displaced. Where no drop
// wants the piece, nothing is recorded: the ledger holds the pieces drops
// ask for and nothing else.
func (g *CutGuard) noteMoved(file core.FileID, sc index.Piece) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.wantsLocked(file, sc.Extent, sc.Version) {
		return
	}
	k := pieceKey{file, sc.Version}
	if slices.Contains(g.moved[k], sc) {
		return
	}
	g.moved[k] = append(g.moved[k], sc)
}

// MovedFrom answers every recorded placement a repack moved a piece of file
// at version v, overlapping extent e, away from — the sources its copies
// displaced while some drop wanted the piece — in the order the units moved
// them. The answer is a copy, so the caller owns it.
func (g *CutGuard) MovedFrom(file core.FileID, e core.Extent, v core.Version) []index.Piece {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	ms := g.moved[pieceKey{file, v}]
	var out []index.Piece
	for _, q := range ms {
		if piecesOverlap(q.Extent.Off, q.Extent.Len, e.Off, e.Len) {
			out = append(out, q)
		}
	}
	return out
}

// MarkMovedReported records that a pending answer or a settled cut reported
// the moved-away source p's loss with bit offloaded, so a later drop of the
// copy it moved to reports nothing twice.
func (g *CutGuard) MarkMovedReported(file core.FileID, p index.Piece, offloaded bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	k := pieceKey{file, p.Version}
	for i := range g.reported[k] {
		if g.reported[k][i].piece == p {
			g.reported[k][i].offloaded = offloaded
			return
		}
	}
	g.reported[k] = append(g.reported[k], reportedSource{piece: p, offloaded: offloaded})
}

// MovedReported reports whether a pending answer already reported moved
// sources covering p's whole extent at p's version and offloaded bit.
func (g *CutGuard) MovedReported(file core.FileID, p index.Piece) bool {
	if g == nil || p.Extent.Len <= 0 {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var cover []core.Extent
	end := p.Extent.Off + p.Extent.Len
	for _, r := range g.reported[pieceKey{file, p.Version}] {
		if r.offloaded != p.Offloaded {
			continue
		}
		lo, hi := max(p.Extent.Off, r.piece.Extent.Off), min(end, r.piece.Extent.Off+r.piece.Extent.Len)
		if lo < hi {
			cover = append(cover, core.Extent{Off: lo, Len: hi - lo})
		}
	}
	slices.SortFunc(cover, func(a, b core.Extent) int { return cmp.Compare(a.Off, b.Off) })
	cursor := p.Extent.Off
	for _, e := range cover {
		if e.Off > cursor {
			return false
		}
		if e.Off+e.Len > cursor {
			cursor = e.Off + e.Len
		}
		if cursor >= end {
			return true
		}
	}
	return cursor >= end
}

// ForgetMoved drops the recorded placement p of file: a loss record names it
// durably, it is still where the piece sits and the drop cutting there names
// it itself, or the segment holding it has left the set and nothing of it
// can serve again.
func (g *CutGuard) ForgetMoved(file core.FileID, p index.Piece) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	k := pieceKey{file, p.Version}
	g.moved[k] = slices.DeleteFunc(g.moved[k], func(q index.Piece) bool { return q == p })
}

func piecesOverlap(aOff, aLen, bOff, bLen int64) bool {
	return aOff < bOff+bLen && bOff < aOff+aLen
}

// SetCutGuard wires g into the copier before any pass runs.
func (c *Copier) SetCutGuard(g *CutGuard) { c.guard = g }

// SetCutGuard wires g into the pass's copier before any pass runs.
func (p *Pass) SetCutGuard(g *CutGuard) { p.cop.SetCutGuard(g) }

// SetBeforeRepoint installs f, run as a unit holds its copies durable and not
// yet repointed, so a test can act inside the window the cut guard closes.
// It must be installed before any pass runs.
//
// decision: an exported setter with no production caller, because the row
// that holds the window plants its records through the journal package's
// own fixtures, which cannot reach this package's test files. Overturned
// when that row moves into this package.
func (p *Pass) SetBeforeRepoint(f func(core.SegmentID)) { p.beforeRepoint = f }
