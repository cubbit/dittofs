package reclaim

import (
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
	// decision: mu is a leaf: it guards the two maps alone, nothing is
	// called while it is held, and a waiter waits on a flight's channel
	// with it released. Overturned by a callback run under it.
	mu       sync.Mutex
	flights  map[core.SegmentID]*flight
	dropping map[dropKey]int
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
	return &CutGuard{flights: map[core.SegmentID]*flight{}, dropping: map[dropKey]int{}}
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
