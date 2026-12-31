package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// Allocation is the longest run from off of file f of share s that is all
// hole or all data, the file's pending operations applied to block
// metadata's committed runs: a write makes data, a deallocate a hole, and a
// truncate the end of file. It never asks the journal, which cannot tell a
// hole from an evicted extent. Past the end of file the span is empty. A
// limit above 0 is how many bytes past off the caller needs: the span stops
// at off+limit, and the store is asked no further.
//
// decision: a run is answered Hole for a hole and Uncarved for data, with no
// ref, since a caller reads only hole against data. Answer Carved with its
// ref once a caller needs where the data lives.
func (e *Engine) Allocation(ctx context.Context, s entity.ShareID, f entity.FileID, off, limit int64) (entity.Span, error) {
	if off < 0 || limit < 0 {
		return entity.Span{}, vfserr.ErrInvalid
	}

	b, err := e.enter(s)
	if err != nil {
		return entity.Span{}, err
	}
	defer b.gate.leave()
	// A held file answers SEEK_DATA and SEEK_HOLE as Read answers: its committed
	// metadata lacks the backlog the re-run has yet to apply.
	if e.unapplied.has(unappliedKey{share: s, file: f}) {
		return entity.Span{}, vfserr.ErrIO
	}
	stop := entity.EndOfFile // where the span stops: off+limit, or where a clone's destination extent starts past off
	if limit > 0 {
		stop = entity.Extent{Offset: off, Length: limit}.End()
	}
	if fe := e.files.lockOf(f); fe != nil {
		err := fe.refuseRead(entity.Extent{Offset: off, Length: 1})
		for _, r := range fe.regs {
			if r.dst && r.Offset > off {
				stop = min(stop, r.Offset)
			}
		}
		e.files.unlock(f, fe)
		if err != nil {
			return entity.Span{}, err
		}
	}
	sp, err := e.spanFrom(ctx, s, f, off, stop)
	return sp, lateErr(err)
}

// spanFrom is Allocation's span from off, ending at stop at the latest, f's
// pending operations read at each pass after the store, which is asked for
// no run past stop.
func (e *Engine) spanFrom(ctx context.Context, s entity.ShareID, f entity.FileID, off, stop int64) (entity.Span, error) {
	cursor, class := off, -1 // class: -1 unset, 0 data, 1 hole
	// ponytail: one store call per committed run a pending write spans, each
	// loading the store's window, so N alternating runs under one write cost
	// N+1 calls. Jump the cursor past the extent a pending write covers once
	// a profile shows Allocation over fragmented files.
	for {
		if err := ctx.Err(); err != nil {
			return entity.Span{}, err
		}
		gen := e.files.removals.Load()
		run, hole, err := e.d.Existence.Allocation(ctx, s, f, cursor, stop-cursor)
		if err != nil {
			return entity.Span{}, e.storeErr(err)
		}
		// The pending operations are read after the store, and the pass is
		// read again if any committed operation left an entry between the
		// two reads: then every operation the store does not hold is in the
		// entry, and replaying one it already holds changes nothing. That
		// holds only because operations leave an entry in version order,
		// oldest first, which every commit path must keep.
		//
		// decision: each pass reads the store and the entry afresh, so a
		// commit landing between two passes is seen by the later one only; a
		// run stitched across passes is right at each pass but not one
		// snapshot, and can answer a hole over data written during the call:
		// committed hole [0, 4k) and data [4k, 8k), the first pass sees the
		// hole, then a write to [0, 4k) and a deallocate of [4k, 8k) are
		// staged, and the second pass sees a hole at 4k, so Allocation(0)
		// answers hole [0, 8k). Both operations are concurrent with the call.
		// Hold one version across passes, as Read's asOf does, if a caller
		// needs the run as of one instant.
		end := run.End()
		a := allocation{eof: math.MaxInt64}
		if run.Length == 0 {
			a.eof, end = cursor, math.MaxInt64 // nothing committed from cursor on
		} else {
			a.segs = []seg{{off: cursor, end: end, hole: hole}}
		}
		// Only [cursor, min(end, stop)) is read back below: strokes are
		// kept within it alone, the end of file followed whole.
		a.lo, a.hi = cursor, min(end, stop)
		// The operations are walked in place under the entry's lock, which
		// a write takes too: under it a pass only notes what each paints in
		// the window, and settle works the runs out once it is released.
		//
		// ponytail: every pending operation of the file is walked on each
		// pass, though only those over the window paint, so a write's charge
		// costs O(pending operations) comparisons. Index the entry's
		// operations by offset once a profile shows the walk.
		if fe := e.files.lockOf(f); fe != nil {
			for _, op := range fe.ops {
				if !op.dropped {
					a.apply(op)
				}
			}
			e.files.unlock(f, fe)
		}
		if e.files.removals.Load() != gen {
			continue // an operation committed mid-pass: read both again
		}
		a.settle()
		at, h, ok := a.classAt(cursor)
		if !ok {
			return span(off, cursor, class == 1), nil
		}
		if class == -1 {
			class = b2i(h)
		} else if b2i(h) != class {
			return span(off, cursor, class == 1), nil
		}
		// Past the committed run, what the store holds is unknown here, the
		// end of file included: the next pass reads it.
		runEnd := min(a.runFrom(at), end)
		if runEnd < end || runEnd >= a.eof || runEnd >= stop {
			return span(off, min(runEnd, a.eof, stop), class == 1), nil
		}
		cursor = runEnd // the committed run ended; the next may continue this class
	}
}

func span(off, end int64, hole bool) entity.Span {
	c := entity.Uncarved
	if hole || end == off {
		c = entity.Hole
	}
	return entity.Span{Extent: entity.Extent{Offset: off, Length: end - off}, Class: c}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// seg is a run of one class: hole or data. sp is the store's span it came
// from, which Read classifies; a run a pending operation painted has none.
type seg struct {
	off, end int64
	hole     bool
	sp       entity.Span
}

// stroke is an extent an operation makes all hole or all data.
type stroke struct {
	off, end int64
	hole     bool
}

// allocation is what a file holds within the window [lo, hi): runs of hole
// and data, and where the file ends, which is followed outside the window too.
// The operations applied show in segs once settle has run.
type allocation struct {
	segs    []seg    // in offset order, none overlapping
	strokes []stroke // what the operations applied paint over segs, oldest first
	eof     int64    // math.MaxInt64: past every run here
	lo, hi  int64    // the window paint keeps strokes in
}

// apply notes what op paints over the runs: a write makes data, extending the file and
// leaving a hole between its end and the write; a deallocate makes a hole
// within the file; a truncate moves the end of file, a hole filling any
// extension; a clone's journal step makes its extent a hole, extending the
// file to its end, which its copies then paint.
func (a *allocation) apply(op pendingOp) {
	o, e := op.extent.Off, opEnd(op.extent)
	switch op.kind {
	case opWrite:
		if o > a.eof {
			a.paint(a.eof, o, true)
		}
		a.paint(o, e, false)
		if a.eof != math.MaxInt64 {
			a.eof = max(a.eof, e)
		}
	case opDeallocate:
		a.paint(o, min(e, a.eof), true)
	case opClone:
		// The extent reads as a hole until its copies, each a write after
		// it, are painted over it; the file reaches the extent's end, a hole
		// filling any gap before the extent.
		if o > a.eof {
			a.paint(a.eof, o, true)
		}
		a.paint(o, e, true)
		if a.eof != math.MaxInt64 {
			a.eof = max(a.eof, e)
		}
	case opTruncate:
		if o > a.eof {
			a.paint(a.eof, o, true)
		}
		a.eof = o
	}
}

// opEnd is where x ends, capped so a length to the end of file does not wrap.
func opEnd(x journal.Extent) int64 {
	return entity.Extent{Offset: x.Off, Length: x.Len}.End()
}

// paint makes [o, e) all of one class, within the window, over what earlier
// calls painted. It drops the latest strokes it hides whole, so overwrites of
// one extent keep one stroke.
func (a *allocation) paint(o, e int64, hole bool) {
	o, e = max(o, a.lo), min(e, a.hi)
	if o >= e {
		return
	}
	n := len(a.strokes)
	for n > 0 && o <= a.strokes[n-1].off && a.strokes[n-1].end <= e {
		n--
	}
	a.strokes = append(a.strokes[:n], stroke{off: o, end: e, hole: hole})
}

// settle paints the strokes over segs, in O(n log n) of the two together. The
// ends of both cut the window into cells, each of one class; the strokes go
// newest first, each taking the cells no newer one took. A run a stroke splits
// keeps its store span whole; Read clips a carved piece's Ref to the piece.
func (a *allocation) settle() {
	if len(a.strokes) == 0 {
		return
	}
	cuts := make([]int64, 0, 2*(len(a.strokes)+len(a.segs)))
	for _, p := range a.strokes {
		cuts = append(cuts, p.off, p.end)
	}
	for _, s := range a.segs {
		cuts = append(cuts, s.off, s.end)
	}
	slices.Sort(cuts)
	cuts = slices.Compact(cuts)

	// next leads from a cell to the first one at or after it that no stroke
	// took: a cell not taken leads to itself.
	next := make([]int, len(cuts))
	for i := range next {
		next[i] = i
	}
	free := func(i int) int {
		for next[i] != i {
			next[i] = next[next[i]]
			i = next[i]
		}
		return i
	}
	took := make([]int, len(cuts)) // by cell, the stroke that took it, counted from 1
	for k, p := range slices.Backward(a.strokes) {
		i, _ := slices.BinarySearch(cuts, p.off)
		for i = free(i); cuts[i] < p.end; i = free(i) {
			took[i] = k + 1
			next[i] = i + 1
		}
	}

	out := make([]seg, 0, len(cuts)-1)
	under := a.segs // the runs that end past the cell
	last := 0       // the stroke that took the cell before
	for i, k := range took[:len(took)-1] {
		off, end := cuts[i], cuts[i+1]
		for len(under) > 0 && under[0].end <= off {
			under = under[1:]
		}
		switch {
		case k != 0 && k == last:
			out[len(out)-1].end = end
		case k != 0:
			out = append(out, seg{off: off, end: end, hole: a.strokes[k-1].hole})
		case len(under) > 0 && under[0].off <= off:
			s := under[0]
			s.off, s.end = off, end
			out = append(out, s)
		}
		last = k
	}
	a.segs, a.strokes = out, nil
}

// classAt is the run holding at, before the end of file: its index, and
// whether it is a hole. ok false: at is past the end of file, or in no run.
func (a *allocation) classAt(at int64) (i int, hole, ok bool) {
	if at >= a.eof {
		return 0, false, false
	}
	for i, s := range a.segs {
		if s.off <= at && at < s.end {
			return i, s.hole, true
		}
	}
	return 0, false, false
}

// runFrom is where the class of run i stops: the end of the last adjoining
// run of its class.
func (a *allocation) runFrom(i int) int64 {
	end, hole := a.segs[i].end, a.segs[i].hole
	for _, s := range a.segs[i+1:] {
		if s.off != end || s.hole != hole {
			break
		}
		end = s.end
	}
	return end
}

// storeErr is the content methods' answer for an error the store returned:
// its ErrStale, the file gone, as ErrStale; its ErrDelay, which block
// metadata's reads answer only for an extent a running clone still writes,
// as a Delay with DelayClone; the context's own error as itself; anything
// else unavailable, logged at Error.
func (e *Engine) storeErr(err error) error {
	switch {
	case errors.Is(err, entity.ErrStale):
		return fmt.Errorf("engine: block metadata: %v: %w", err, vfserr.ErrStale)
	case errors.Is(err, entity.ErrDelay):
		return &vfserr.Delay{Cause: vfserr.DelayClone}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	e.d.Logger.Error("block metadata call failed", "err", err)
	return fmt.Errorf("engine: block metadata: %v: %w", err, vfserr.ErrUnavailable)
}
