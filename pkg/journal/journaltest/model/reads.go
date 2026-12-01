package model

import (
	"fmt"
	"math/bits"
	"slices"
)

// scaled returns the version a pick of 0 to 255 names between the start and
// v: the same scaling a settle and a data-path fill use.
func scaled(v version, pick uint8) version {
	hi, lo := bits.Mul64(v.Counter, uint64(pick))
	v.Counter, _ = bits.Div64(hi, lo, 255)
	return v
}

// readBack runs a read-back step: one call of Since, Extents, Files or
// DirtyFiles through the step's share, answered against the model at once.
// Compare reads the same calls after every step; the step is the same demand
// made on the file or share the sequence chose, with its counts in Note.
//
// A read of a file another share holds is refused with ErrOtherShare, as a
// read is (see readRefusal). Files and DirtyFiles name no file, so cannot be
// refused.
//
// decision: DirtyFiles is held to its set of files only. Its write time is
// the injected clock's reading when the oldest dirty byte was written, which
// the model records nowhere, and Compare does not check it either; the fuzz
// clock never advances, so a wrong time would also be constant. Overturned by
// a model that keeps each record's write time.
func (r *Run) readBack(s Step) error {
	m, tag, id := r.m, tagOf(s.Share), fileOf(s.File)
	v := wrapView(r.tgt.View(s.Share), &r.s)
	f := m.files[id]
	st := derive(&file{id: id}, all) // no record: an unwritten file reads as empty
	if f != nil {
		st = derive(f, all)
	}
	spans := extentsOf(st.spans, func(h heldRun) extent { return h.ext })

	switch s.Op {
	case OpSince:
		from := scaled(m.maxSeen, s.Pick)
		sv, err := readSince(r.ctx, id, v, from)
		if err != nil || (f != nil && f.tag != tag) {
			return r.readRefusal("since", tag, id, err)
		}
		if d := sinceDiffers(sv, spans, st); d != "" {
			return m.mismatch("since", id, "%s", d)
		}
		r.note = fmt.Sprintf("changes=%d", len(sv.writes)+len(sv.markers))

	case OpExtents:
		es, err := v.Extents(id)
		if err != nil || (f != nil && f.tag != tag) {
			return r.readRefusal("extents", tag, id, err)
		}
		o := &observation{}
		if err := o.addExtents(es); err != nil {
			return m.mismatch("extents", id, "%v", err)
		}
		if want := merge(slices.Clone(spans)); !slices.Equal(o.extents, want) {
			return m.mismatch("extents", id, "returned %v, the model holds %v", o.extents, want)
		}
		r.note = fmt.Sprintf("extents=%d", len(es))

	case OpFiles, OpDirtyFiles:
		wantFiles, wantDirty, retained := m.listed(tag)
		want, extra, got, name := wantFiles, map[fileID]bool(nil), map[fileID]bool{}, "Files"
		if s.Op == OpFiles {
			for id := range v.Files() {
				got[id] = true
			}
		} else {
			want, extra, name = wantDirty, retained, "DirtyFiles"
			for id := range v.DirtyFiles() {
				got[id] = true
			}
		}
		if d := setDiff(want, got, extra); d != "" {
			return m.mismatch(name, fileID{}, "share %d: %s %s", tag, name, d)
		}
		r.note = fmt.Sprintf("files=%d", len(got))
	}
	return nil
}
