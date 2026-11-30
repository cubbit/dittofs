package model

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

func cloneSpec(dst, n int64) journal.CloneSpec {
	return journal.CloneSpec{Src: fid(9), SrcOff: 3, DstOff: dst, Len: n, AsOf: ver(5)}
}

// A clone target stops holding its destination range as a deallocate does,
// and leaves a marker of its own kind that keeps the spec.
func TestCloneTargetDeallocatesAndMarksWithItsSpec(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 10), 0, ver(1), nil))
	spec := cloneSpec(2, 4)
	ok(t, m.CloneTarget(shareA, fid(1), spec, ver(2), nil))

	equalSpans(t, heldSpans(t, m, fid(1)), []span{{0, 2, 1, false}, {6, 4, 1, false}})
	equalChanges(t, markers(t, m, fid(1), ver(1)), []journal.Change{
		{Kind: journal.ChangeCloneTarget, Extent: ext(2, 4), Version: ver(2), Clone: &spec},
	})
}

// A zero-length clone target removes nothing and is refused with
// ErrZeroLength, as a deallocate is.
func TestZeroLengthCloneTargetIsRefused(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 10), 0, ver(1), nil))
	diverged(t, m.CloneTarget(shareA, fid(1), cloneSpec(3, 0), ver(2), nil))
	ok(t, m.CloneTarget(shareA, fid(1), cloneSpec(3, 0), journal.Version{}, journal.ErrZeroLength))
	equalSpans(t, heldSpans(t, m, fid(1)), []span{{0, 10, 1, false}})
}

// Settle drops a clone target's marker with the other removals', and a
// clone target after the settled version keeps its own.
func TestSettleDropsACloneTargetMarker(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 10), 0, ver(1), nil))
	ok(t, m.CloneTarget(shareA, fid(1), cloneSpec(0, 2), ver(2), nil))
	second := cloneSpec(4, 2)
	ok(t, m.CloneTarget(shareA, fid(1), second, ver(3), nil))
	ok(t, m.Settle(shareA, fid(1), ver(2)))

	equalChanges(t, markers(t, m, fid(1), ver(1)), []journal.Change{
		{Kind: journal.ChangeCloneTarget, Extent: ext(4, 2), Version: ver(3), Clone: &second},
	})
}

// A clone target is durable on return: a crash keeps its effect and brings its
// marker, spec included, back; a journal whose marker lost the spec, or came
// back as a plain deallocate, diverges.
func TestCrashKeepsACloneTargetAndItsSpec(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 10), 0, ver(1), nil))
	ok(t, m.CloneTarget(shareA, fid(1), cloneSpec(2, 4), ver(2), nil))
	j := clone(m)
	ok(t, m.Crash())
	ok(t, m.Reopen(ver(10)))
	ok(t, m.Compare(t.Context(), shareA, modelView{j, shareA}))

	plain := New()
	ok(t, plain.WriteAt(shareA, fid(1), 0, fill('A', 10), 0, ver(1), nil))
	ok(t, plain.Deallocate(shareA, fid(1), ext(2, 4), ver(2), nil))
	diverged(t, m.Compare(t.Context(), shareA, modelView{plain, shareA}))

	other := New()
	ok(t, other.WriteAt(shareA, fid(1), 0, fill('A', 10), 0, ver(1), nil))
	ok(t, other.CloneTarget(shareA, fid(1), cloneSpec(2, 3), ver(2), nil))
	diverged(t, m.Compare(t.Context(), shareA, modelView{other, shareA}))
}

// A clone target settled before a crash may or may not bring its marker back,
// as any settled removal's: either answer is accepted, the effect stays.
func TestSettledCloneTargetMarkerMayComeBackAfterACrash(t *testing.T) {
	setup := func() *Model {
		m := New()
		ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 10), 0, ver(1), nil))
		ok(t, m.Sync(shareA, []journal.FileID{fid(1)}, nil))
		ok(t, m.CloneTarget(shareA, fid(1), cloneSpec(0, 2), ver(2), nil))
		ok(t, m.Settle(shareA, fid(1), ver(2)))
		ok(t, m.Crash())
		ok(t, m.Reopen(ver(10)))
		return m
	}
	gone := New()
	ok(t, gone.WriteAt(shareA, fid(1), 2, fill('A', 8), 0, ver(1), nil))
	ok(t, setup().Compare(t.Context(), shareA, modelView{gone, shareA}))

	back := New()
	ok(t, back.WriteAt(shareA, fid(1), 0, fill('A', 10), 0, ver(1), nil))
	ok(t, back.CloneTarget(shareA, fid(1), cloneSpec(0, 2), ver(2), nil))
	ok(t, setup().Compare(t.Context(), shareA, modelView{back, shareA}))
}

// A journal whose clone target marker lost the source offset or the version
// the clone is as of, in Since or in the index, diverges.
func TestCloneTargetSpecFieldsAreEachCompared(t *testing.T) {
	for name, edit := range map[string]func(*journal.CloneSpec){
		"SrcOff": func(s *journal.CloneSpec) { s.SrcOff = 0 },
		"AsOf":   func(s *journal.CloneSpec) { s.AsOf = journal.Version{} },
		"Src":    func(s *journal.CloneSpec) { s.Src = fid(8) },
	} {
		m := New()
		ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 10), 0, ver(1), nil))
		ok(t, m.CloneTarget(shareA, fid(1), cloneSpec(2, 4), ver(2), nil))
		j := New()
		ok(t, j.WriteAt(shareA, fid(1), 0, fill('A', 10), 0, ver(1), nil))
		spec := cloneSpec(2, 4)
		edit(&spec)
		ok(t, j.CloneTarget(shareA, fid(1), spec, ver(2), nil))
		if m.Compare(t.Context(), shareA, modelView{j, shareA}) == nil {
			t.Errorf("a marker without its %s was accepted", name)
		}
	}
}
