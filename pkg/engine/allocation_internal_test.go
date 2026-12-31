package engine

import (
	"math/rand/v2"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// unitRun is what one unit of a file holds: no run, or a class and the store
// span its run came from, none when a stroke painted it.
type unitRun struct {
	held, hole bool
	from       entity.Extent
}

// Settled runs hold, unit by unit, what painting each stroke in turn over the
// store's runs leaves, over seeded sets of both: the class of the latest
// stroke over the unit, else the store's run with its span, else no run. They
// stay in offset order, none empty, none overlapping and none cut where the
// stroke or the store's run goes on, and settling again changes nothing.
func TestSettledRunsMatchPaintingEachStrokeInTurn(t *testing.T) {
	const (
		trials     = 3000
		units      = 32 // small, so strokes overlap often
		maxStrokes = 12
		maxLen     = 10
		seed       = 11
	)
	rng := rand.New(rand.NewPCG(seed, 0))
	for trial := range trials {
		a := allocation{lo: rng.Int64N(units / 4), hi: units - rng.Int64N(units/4)}
		var want [units]unitRun
		var by [units]int // the stroke or store run that holds the unit, 0 for none
		drawn := 0
		for at := a.lo; at < a.hi; {
			s := seg{off: at, end: min(at+1+rng.Int64N(maxLen), a.hi), hole: rng.IntN(2) == 0}
			at = s.end
			if rng.IntN(5) == 0 {
				continue // no run here
			}
			s.sp = entity.Span{Extent: entity.Extent{Offset: s.off, Length: s.end - s.off}, Class: entity.Carved}
			a.segs = append(a.segs, s)
			drawn++
			for i := s.off; i < s.end; i++ {
				want[i] = unitRun{held: true, hole: s.hole, from: s.sp.Extent}
				by[i] = drawn
			}
		}
		for range rng.IntN(maxStrokes) {
			o, hole := rng.Int64N(units), rng.IntN(2) == 0
			e := min(o+rng.Int64N(maxLen), units)
			a.paint(o, e, hole)
			drawn++
			for i := max(o, a.lo); i < min(e, a.hi); i++ {
				want[i] = unitRun{held: true, hole: hole}
				by[i] = drawn
			}
		}
		runs := 0
		for i, d := range by {
			if d != 0 && (i == 0 || by[i-1] != d) {
				runs++
			}
		}
		strokes := a.strokes
		for pass := range 2 {
			a.settle()
			var got [units]unitRun
			last := a.lo
			for _, s := range a.segs {
				if s.off < last || s.end <= s.off || s.end > a.hi {
					t.Fatalf("trial %d, pass %d: run [%d, %d) after one ending at %d, in the window [%d, %d)", trial, pass, s.off, s.end, last, a.lo, a.hi)
				}
				last = s.end
				for i := s.off; i < s.end; i++ {
					got[i] = unitRun{held: true, hole: s.hole, from: s.sp.Extent}
				}
			}
			if len(a.segs) != runs {
				t.Fatalf("trial %d, pass %d: strokes %+v leave %d runs, want %d", trial, pass, strokes, len(a.segs), runs)
			}
			if got != want {
				t.Fatalf("trial %d, pass %d: strokes %+v over the store's runs hold\n%+v, want\n%+v", trial, pass, strokes, got, want)
			}
		}
	}
}
