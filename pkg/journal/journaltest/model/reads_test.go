package model

import (
	"cmp"
	"context"
	"iter"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
)

// stepAll runs steps through a run on p without Compare, so a failure comes
// from the step's own answer, and returns the notes each step left.
func stepAll(t *testing.T, p Target, steps []Step) ([]string, error) {
	t.Helper()
	r := StartRun(t.Context(), p, New(), false)
	var notes []string
	for _, s := range steps {
		if err := r.Step(s); err != nil {
			return notes, err
		}
		notes = append(notes, r.Note())
	}
	return notes, nil
}

var readSetup = []Step{
	{Op: OpWrite, Off: 0, Len: 4}, {Op: OpWrite, Off: 8, Len: 4, Byte: 9},
	{Op: OpDeallocate, Off: 0, Len: 2},
}

// Each read-back step surfaces counts of an honest journal's answer.
func TestReadBackStepsSurfaceTheirCounts(t *testing.T) {
	steps := append(append([]Step{}, readSetup...),
		Step{Op: OpSince}, Step{Op: OpSince, Pick: 255}, Step{Op: OpExtents}, Step{Op: OpFiles}, Step{Op: OpDirtyFiles},
		Step{Op: OpSince, File: 1}, Step{Op: OpFiles, Share: 1})
	notes, err := stepAll(t, newPlayed(t), steps)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"changes=3", "changes=0", "extents=2", "files=1", "files=1", "changes=0", "files=0"}
	for i, w := range want {
		if got := notes[len(readSetup)+i]; got != w {
			t.Errorf("step %d: note %q, want %q", len(readSetup)+i, got, w)
		}
	}
}

// A read through the share that does not hold the file is refused, or answers
// nothing, and a read that serves the other share's file is the journal's fault.
func TestReadBackThroughAnotherShare(t *testing.T) {
	setup := []Step{{Op: OpWrite, Len: 4}}
	for _, op := range []Op{OpSince, OpExtents} {
		// setup[:1:1] caps the slice so append copies rather than sharing setup's array.
		if _, err := stepAll(t, newPlayed(t), append(setup[:1:1], Step{Op: op, Share: 1})); err != nil {
			t.Errorf("%v through the other share: %v", op, err)
		}
	}
}

// leaky serves the other share's file instead of refusing.
type leaky struct{ View }

func (l leaky) Extents(journal.FileID) ([]journal.Extent, error) {
	return []journal.Extent{{Off: 0, Len: 4}}, nil
}

type leakyTarget struct{ *played }

func (l leakyTarget) View(i int) View { return leaky{l.played.View(i)} }

func TestReadBackDemandsTheRefusal(t *testing.T) {
	_, err := stepAll(t, leakyTarget{newPlayed(t)}, []Step{{Op: OpWrite, Len: 4}, {Op: OpExtents, Share: 1}})
	diverged(t, err)
}

// faulty wraps the honest view and plants one divergence per read.
type faulty struct {
	View
	dropSince, dropExtent, dropFile, extraDirty bool
}

func (f faulty) Since(ctx context.Context, id journal.FileID, from journal.Version) iter.Seq2[journal.Change, error] {
	return func(yield func(journal.Change, error) bool) {
		skipped := !f.dropSince
		for c, err := range f.View.Since(ctx, id, from) {
			if !skipped {
				skipped = true
				continue
			}
			if !yield(c, err) {
				return
			}
		}
	}
}

func (f faulty) Extents(id journal.FileID) ([]journal.Extent, error) {
	es, err := f.View.Extents(id)
	if f.dropExtent && len(es) > 0 {
		es = es[1:]
	}
	return es, err
}

func (f faulty) Files() iter.Seq[journal.FileID] {
	return func(yield func(journal.FileID) bool) {
		if !f.dropFile {
			for id := range f.View.Files() {
				if !yield(id) {
					return
				}
			}
		}
	}
}

func (f faulty) DirtyFiles() iter.Seq2[journal.FileID, time.Time] {
	return func(yield func(journal.FileID, time.Time) bool) {
		if f.extraDirty {
			if !yield(fid(3), time.Time{}) {
				return
			}
		}
		for id, at := range f.View.DirtyFiles() {
			if !yield(id, at) {
				return
			}
		}
	}
}

type faultyTarget struct {
	*played
	f faulty
}

func (x faultyTarget) View(i int) View { f := x.f; f.View = x.played.View(i); return f }

// Each read-back step fails on its own answer, with no Compare to catch it.
func TestEachReadBackStepFailsOnItsOwnAnswer(t *testing.T) {
	for _, c := range []struct {
		op Op
		f  faulty
	}{
		{OpSince, faulty{dropSince: true}},
		{OpExtents, faulty{dropExtent: true}},
		{OpFiles, faulty{dropFile: true}},
		{OpDirtyFiles, faulty{extraDirty: true}},
	} {
		_, err := stepAll(t, faultyTarget{newPlayed(t), c.f}, append(append([]Step{}, readSetup...), Step{Op: c.op}))
		if err == nil {
			t.Errorf("%v: a planted divergence was accepted", c.op)
			continue
		}
		diverged(t, err)
	}
}

// restamped yields the honest view's changes of a file all at one version, in
// an order the test chooses: markers after extents, or extents against
// offset order.
type restamped struct {
	View
	order func(cs []journal.Change) []journal.Change
}

func (r restamped) Since(ctx context.Context, id journal.FileID, from journal.Version) iter.Seq2[journal.Change, error] {
	return func(yield func(journal.Change, error) bool) {
		var cs []journal.Change
		for c, err := range r.View.Since(ctx, id, from) {
			if err != nil {
				yield(c, err)
				return
			}
			c.Version = journal.Version{Counter: 1}
			cs = append(cs, c)
		}
		for _, c := range r.order(cs) {
			if !yield(c, nil) {
				return
			}
		}
	}
}

// byKind returns cs with the extents first (markersFirst false) or the
// markers first, each in offset order or its reverse.
func byKind(markersFirst, reverseExtents bool) func([]journal.Change) []journal.Change {
	return func(cs []journal.Change) []journal.Change {
		var ms, es []journal.Change
		for _, c := range cs {
			if c.Kind == journal.ChangeWrite {
				es = append(es, c)
			} else {
				ms = append(ms, c)
			}
		}
		slices.SortFunc(es, func(a, b journal.Change) int { return cmp.Compare(a.Extent.Off, b.Extent.Off) })
		if reverseExtents {
			slices.Reverse(es)
		}
		if markersFirst {
			return append(ms, es...)
		}
		return append(es, ms...)
	}
}

// Since's within-version order is checked: a marker after an extent of its
// version, and extents against offset order, are refused; markers first and
// extents in offset order pass.
func TestSinceChecksItsWithinVersionOrder(t *testing.T) {
	for _, c := range []struct {
		name  string
		order func([]journal.Change) []journal.Change
		pass  bool
	}{
		{"markers first, offset order", byKind(true, false), true},
		{"marker after an extent", byKind(false, false), false},
		{"extents against offset order", byKind(true, true), false},
	} {
		p := newPlayed(t)
		if _, err := stepAll(t, p, readSetup); err != nil {
			t.Fatal(err)
		}
		_, err := readSince(t.Context(), fileOf(0), restamped{p.View(0), c.order}, version{})
		switch {
		case c.pass && err != nil:
			t.Errorf("%s: got %v, want accepted", c.name, err)
		case !c.pass && err == nil:
			t.Errorf("%s: want refused, got accepted", c.name)
		}
	}
}
