package model

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal"
)

// maxObserved bounds the bytes Compare accepts the journal naming for one
// file in one answer, so a journal reporting an absurd extent fails the
// comparison instead of exhausting memory.
const maxObserved = 1 << 26

type heldByte struct {
	b   byte
	ver version
}

type indexByte struct {
	ver       version
	offloaded bool
}

type sinceByte struct {
	ver   version
	mtime int64
}

// markerKey is a removal marker as compared: its kind, where the source says
// it, its extent, and its version.
type markerKey struct {
	kind journal.ChangeKind
	ext  extent
	ver  version
	// clone is a clone target's spec; zero for every other kind.
	clone journal.CloneSpec
}

// String prints the marker as the caller names it: truncate [5,EOF) @v2.
func (k markerKey) String() string {
	name := map[journal.ChangeKind]string{
		journal.ChangeTruncate:    "truncate",
		journal.ChangeDeallocate:  "deallocate",
		journal.ChangeDelete:      "delete",
		journal.ChangeCloneTarget: "clone target",
	}[k.kind]
	if name == "" {
		name = "marker"
	}
	return fmt.Sprintf("%s %s @%s", name, fmtExtent(k.ext), fmtVersion(k.ver))
}

// observation is what the journal shows of one file, read once and compared
// with every state the model allows. Each answer is kept as the runs the
// journal gave, sorted by offset, never one entry per byte.
type observation struct {
	held     []heldSpan // held bytes inside the read windows, disjoint
	missing  []extent   // missing bytes inside the read windows, disjoint
	extents  []extent   // bytes Extents names, joined
	asOf     version
	since    []sinceView // what Since yields, from each version read
	hasIndex bool        // whether the view served the index at all
	bits     []indexRun  // the index's held bytes, disjoint
	idxMark  []markerKey // the index's markers: no kind, a clone target's spec
}

// heldSpan is a stretch of held bytes a read served at one version: data
// holds the bytes, data[i] the one at ext.Off+i.
type heldSpan struct {
	ext  extent
	ver  version
	data []byte
}

// indexRun is a held entry of the index.
type indexRun struct {
	ext extent
	b   indexByte
}

// heldAt returns the byte the reads served at off, and whether they held it.
func (o *observation) heldAt(off int64) (heldByte, bool) {
	i, found := slices.BinarySearchFunc(o.held, off, func(h heldSpan, off int64) int {
		if end(h.ext) <= off {
			return -1
		}
		if h.ext.Off > off {
			return 1
		}
		return 0
	})
	if !found {
		return heldByte{}, false
	}
	h := o.held[i]
	return heldByte{h.data[off-h.ext.Off], h.ver}, true
}

// missingAt reports whether the reads reported off missing.
func (o *observation) missingAt(off int64) bool {
	_, found := slices.BinarySearchFunc(o.missing, off, func(e extent, off int64) int {
		if end(e) <= off {
			return -1
		}
		if e.Off > off {
			return 1
		}
		return 0
	})
	return found
}

// firstOverlap returns the lowest byte of e that one of es already holds,
// -1 when none does.
func firstOverlap(es []extent, e extent) int64 {
	at := int64(-1)
	for _, x := range es {
		if lo := max(x.Off, e.Off); lo < min(end(x), end(e)) && (at < 0 || lo < at) {
			at = lo
		}
	}
	return at
}

// sinceView is what Since(id, from) yielded.
type sinceView struct {
	from    version
	writes  []sinceRun // extents named as held, sorted by offset, disjoint
	markers []markerKey
}

// sinceRun is one write Since named: its extent, version and mtime.
type sinceRun struct {
	ext extent
	b   sinceByte
}

// piece is a stretch of bytes over which a check says one thing: its problem,
// "" for none.
type piece struct {
	ext     extent
	problem string
}

// firstPiece is firstRun over pieces sorted by offset that between them hold
// every byte the check covers: the first piece with a problem, joined with
// the pieces right after it that adjoin it and say the same.
func firstPiece(ps []piece) string {
	for i, p := range ps {
		if p.problem == "" {
			continue
		}
		e := p.ext
		for _, q := range ps[i+1:] {
			if q.ext.Off != end(e) || q.problem != p.problem {
				break
			}
			e.Len += q.ext.Len
		}
		return fmt.Sprintf("bytes %s: %s", fmtExtent(e), p.problem)
	}
	return ""
}

// split cuts each of the sorted, disjoint extents of base at every edge of
// the sorted, disjoint extents of each layer, and returns the pieces with
// what say makes of each: the index of the base extent it is cut from and,
// for each layer, the index of the extent covering it, -1 where none does.
func split(base []extent, layers [][]extent, say func(p extent, b int, at []int) []piece) []piece {
	var ps []piece
	js := make([]int, len(layers))
	at := make([]int, len(layers))
	for b, be := range base {
		for off := be.Off; off < end(be); {
			hi := end(be)
			for l, layer := range layers {
				for js[l] < len(layer) && end(layer[js[l]]) <= off {
					js[l]++
				}
				at[l] = -1
				if j := js[l]; j < len(layer) {
					if layer[j].Off <= off {
						at[l], hi = j, min(hi, end(layer[j]))
					} else {
						hi = min(hi, layer[j].Off)
					}
				}
			}
			ps = append(ps, say(extent{Off: off, Len: hi - off}, b, at)...)
			off = hi
		}
	}
	return ps
}

// one is a single piece saying problem over p, for a say that says one thing
// over all of it.
func one(p extent, problem string) []piece { return []piece{{p, problem}} }

// extentsOf returns the extents of xs.
func extentsOf[T any](xs []T, ext func(T) extent) []extent {
	out := make([]extent, len(xs))
	for i, x := range xs {
		out[i] = ext(x)
	}
	return out
}

// sinceFroms returns the versions Compare reads Since from for f: the start,
// and each version a record of f carries, so that a journal yielding a change
// at from, or ignoring from, is seen.
//
// ponytail: Since is read once per version, each read costing a walk of the
// file: every version up to 32 of them, then 32 spread over the file's
// versions. Read every version if a journal bug in the from filter ever slips
// between the sampled ones.
func sinceFroms(f *file) []version {
	var vs []version
	for _, r := range f.recs {
		vs = append(vs, r.ver)
	}
	slices.SortFunc(vs, version.Compare)
	vs = slices.Compact(vs)
	const most = 32
	if len(vs) > most {
		picked := make([]version, 0, most)
		for i := range most {
			picked = append(picked, vs[i*(len(vs)-1)/(most-1)])
		}
		vs = slices.Compact(picked)
	}
	return append([]version{{}}, vs...)
}

// Compare reads the journal through v, the view of share tag, and returns the
// first way it differs from the model. It compares every file of the share:
// the bytes held and their versions, the missing extents, exactly; the change
// version a read reports; what Since yields; the offloaded bit and markers of
// the index, where the view carries one; and which files the share lists and
// which it lists as dirty.
//
// Answers are compared byte by byte, never extent by extent, because where the
// journal splits held content depends on its records, which the caller cannot
// see.
//
// Compare reads the journal under ctx. If ctx ends, it returns the context's
// error, which says nothing about the journal or the caller.
//
// After a crash, Compare looks for a state the crash allows that the journal
// shows, file by file, and continues from it: the model then holds what the
// journal holds. When none matches, it reports how the state in which every
// record the crash left in doubt was kept differs, or why that state cannot be.
func (m *Model) Compare(ctx context.Context, tag shareTag, v View) error {
	const op = "compare"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("model: %s: %w", op, err)
	}
	if m.crashed {
		return m.misuse(op, fileID{}, "called between Crash and Reopen")
	}
	ids := slices.SortedFunc(maps.Keys(m.files), func(a, b fileID) int {
		x, y := a.Bytes(), b.Bytes()
		return slices.Compare(x[:], y[:])
	})
	for _, id := range ids {
		if f := m.files[id]; f.tag == tag {
			if err := m.compareFile(ctx, f, v); err != nil {
				return err
			}
		}
	}

	wantFiles, wantDirty, retained := m.listed(tag)
	gotFiles, gotDirty := map[fileID]bool{}, map[fileID]bool{}
	for id := range v.Files() {
		gotFiles[id] = true
	}
	for id := range v.DirtyFiles() {
		gotDirty[id] = true
	}
	if d := setDiff(wantFiles, gotFiles, nil); d != "" {
		return m.mismatch(op, fileID{}, "share %d: Files %s", tag, d)
	}
	if d := setDiff(wantDirty, gotDirty, retained); d != "" {
		return m.mismatch(op, fileID{}, "share %d: DirtyFiles %s", tag, d)
	}
	return nil
}

// listed returns the files of share tag the model says Files lists, those it
// says DirtyFiles lists, and those DirtyFiles may list besides: files a later
// write superseded a write of, whose content the journal may still retain.
//
// decision: a retained extent whose offloaded bit is unset lists its file in
// DirtyFiles, so a file whose held bytes a removal took may stay listed. The
// journal lifts superseded content on its durability worker's pass once the
// superseding write is durable, and no call waits for that pass (a removal
// returns once its own record is durable), so the model cannot tell when the
// listing ends and allows it for as long as a superseded write exists. Its
// ceiling: a file listed forever by superseded content the journal should
// have lifted, or whose offloaded bit is set, passes. Overturned by a journal
// that reports the worker's pending lifts, which the fixture could then wait
// out before comparing.
func (m *Model) listed(tag shareTag) (files, dirty, retained map[fileID]bool) {
	files, dirty, retained = map[fileID]bool{}, map[fileID]bool{}, map[fileID]bool{}
	for id, f := range m.files {
		if f.tag != tag {
			continue
		}
		st := derive(f, all)
		if st.holds() || len(st.markers) > 0 {
			files[id] = true
		}
		if st.dirty() {
			dirty[id] = true
		}
		if supersededWrite(f) {
			retained[id] = true
		}
	}
	return files, dirty, retained
}

// supersededWrite reports whether a write of f, held or dropped by no failed
// window, has a byte a write of a later version covers. Two writes never
// share a version, so any pair that overlaps answers yes: whichever of the
// two carries the lower version is the superseded one.
func supersededWrite(f *file) bool {
	writes := slices.DeleteFunc(slices.Clone(f.recs), func(r *record) bool {
		return r.kind != kindWrite || r.dropped || len(r.data) == 0
	})
	slices.SortFunc(writes, func(a, b *record) int { return cmp.Compare(a.ext.Off, b.ext.Off) })
	for i := 1; i < len(writes); i++ {
		if writes[i-1].ext.Off+int64(len(writes[i-1].data)) > writes[i].ext.Off {
			return true
		}
	}
	return false
}

// setDiff describes how got differs from want, where got may also hold the
// files of extra.
func setDiff(want, got, extra map[fileID]bool) string {
	for id := range want {
		if !got[id] {
			return fmt.Sprintf("omits file %x", id.Bytes())
		}
	}
	for id := range got {
		if !want[id] && !extra[id] {
			return fmt.Sprintf("lists file %x the model does not", id.Bytes())
		}
	}
	return ""
}

func (m *Model) compareFile(ctx context.Context, f *file, v View) error {
	const op = "compare"
	obs, err := observe(ctx, f, v, sinceFroms(f))
	if err != nil && ctx.Err() != nil {
		// The journal stopped because the caller's context ended: neither
		// the journal nor the caller is wrong.
		return fmt.Errorf("model: %s: %w", op, ctx.Err())
	}
	if err != nil {
		return m.mismatch(op, f.id, "%v", err)
	}
	ceiling := maxVersion(m.maxSeen, m.floor)
	if !f.unresolved {
		if d := differ(obs, derive(f, all), ceiling); d != "" {
			return m.mismatch(op, f.id, "%s", d)
		}
		return nil
	}
	orig, matched := f.recs, false
	inDoubt := len(f.items())
	defer func() {
		if !matched {
			f.recs = orig // a failed search changes nothing
		}
	}()
	fixed, shownLost := decide(f, obs)
	if d := prefixBroken(f, fixed, shownLost, m.crashKind); d != "" {
		return m.mismatch(op, f.id, "%s", d)
	}
	var items []*record
	for _, r := range f.items() {
		if _, ok := fixed[r]; !ok {
			items = append(items, r)
		}
	}
	if len(items) > maxUncertain && len(items) > inDoubt {
		return m.mismatch(op, f.id, "its answer leaves %d records in doubt, more than the %d the crash did: it serves bytes no record holds beside ones a record does", len(items), inDoubt)
	}
	if len(items) > maxUncertain {
		return m.misuse(op, f.id, "%d records the crash left in doubt that the journal's bytes cannot settle, above the %d the model can search; sync the file more often", len(items), maxUncertain)
	}
	all := uint32(1)<<len(items) - 1
	first := ""
	for mask := all; ; mask-- {
		c := candidate{fixed, items, mask}
		d := m.issuedAbove(f, c)
		if d == "" {
			d = differ(obs, c.derive(f), ceiling)
		}
		if d == "" {
			c.adopt(f, m.crashKind == CrashLost)
			matched = true
			return nil
		}
		if mask == all {
			first = d
		}
		if mask == 0 {
			break
		}
	}
	return m.mismatch(op, f.id, "no state the crash allows matches what the journal shows; with every record in doubt kept: %s", first)
}

// issuedAbove returns how candidate c keeps a record the journal cannot have
// kept, or "" when it keeps none: every version issued after a crash exceeds
// every version on disk, so a record at or above the first of them did not
// survive that crash.
func (m *Model) issuedAbove(f *file, c candidate) string {
	for _, r := range f.recs {
		if r.uncertain && c.took(r) && r.bound != (version{}) && r.ver.Compare(r.bound) >= 0 {
			return fmt.Sprintf("keeps a %s at %s, but the journal issued %s after the crash, and every version issued exceeds every version on disk", r.kind, fmtVersion(r.ver), fmtVersion(r.bound))
		}
	}
	return ""
}

// observe reads file f through v. It reads the journal around every extent any
// record of f ever wrote and every extent the journal says it holds, one byte
// wider on each side, so a held byte, a missing byte and a widened missing
// extent are all seen. It fails on answers that no state could explain.
func observe(ctx context.Context, f *file, v View, froms []version) (*observation, error) {
	o := &observation{}

	es, err := v.Extents(f.id)
	if err != nil {
		return nil, fmt.Errorf("Extents: %w", err)
	}
	if err := o.addExtents(es); err != nil {
		return nil, err
	}
	windows := slices.Clone(es)
	for _, r := range f.recs {
		if r.data != nil {
			windows = append(windows, r.ext)
		}
	}
	if len(windows) == 0 {
		windows = append(windows, extent{Off: 0, Len: 1})
	}
	for i, w := range windows {
		lo, hi := max(w.Off-1, 0), min(end(w), toEnd(0)-1)+1
		windows[i] = extent{Off: lo, Len: hi - lo}
	}
	windows = merge(windows)

	read := false
	for _, w := range windows {
		p := make([]byte, w.Len)
		_, missing, held, asOf, err := v.ReadAt(ctx, f.id, w.Off, p)
		if err != nil {
			return nil, fmt.Errorf("ReadAt %s: %w", fmtExtent(w), err)
		}
		if !read {
			o.asOf, read = asOf, true
		}
		if err := o.addRead(w, p, missing, held); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(o.held, func(a, b heldSpan) int { return cmp.Compare(a.ext.Off, b.ext.Off) })
	slices.SortFunc(o.missing, func(a, b extent) int { return cmp.Compare(a.Off, b.Off) })

	for _, from := range froms {
		sv, err := readSince(ctx, f.id, v, from)
		if err != nil {
			return nil, err
		}
		o.since = append(o.since, sv)
	}

	// The index is read only where the view carries one: a view whose
	// journal exposes no index read-out cannot answer it, so its bit and
	// markers are compared by nobody below.
	iv, indexed := v.(IndexedView)
	if !indexed {
		return o, nil
	}
	entries, err := iv.Index(f.id)
	if err != nil {
		return nil, fmt.Errorf("Index: %w", err)
	}
	o.hasIndex = true
	if err := o.addIndex(entries); err != nil {
		return nil, err
	}
	return o, nil
}

// addExtents takes what Extents answered, failing on an extent that is empty
// or would take the bytes named past maxObserved.
func (o *observation) addExtents(es []extent) error {
	var named int64 // the bytes the extents so far name, counted once each
	for _, e := range es {
		if e.Len <= 0 || e.Len > maxObserved || named+e.Len > maxObserved {
			return fmt.Errorf("Extents names %s", fmtExtent(e))
		}
		o.extents = merge(append(o.extents, e))
		named = 0
		for _, x := range o.extents {
			named += x.Len
		}
	}
	return nil
}

// addRead takes what a read of window w answered: p the bytes, missing and
// held the extents it named. It fails on an extent outside w, a byte named
// twice, and a byte of w named neither held nor missing.
func (o *observation) addRead(w extent, p []byte, missing []extent, held []journal.Held) error {
	heldExts := extentsOf(o.held, func(h heldSpan) extent { return h.ext })
	for _, h := range held {
		piece, ok := intersect(h.Extent, w)
		if !ok || piece != h.Extent {
			return fmt.Errorf("ReadAt %s reports %s held, outside the read", fmtExtent(w), fmtExtent(h.Extent))
		}
		if dup := firstOverlap(heldExts, piece); dup >= 0 {
			return fmt.Errorf("ReadAt %s reports byte %d held twice", fmtExtent(w), dup)
		}
		heldExts = append(heldExts, piece)
		o.held = append(o.held, heldSpan{piece, h.Version, p[piece.Off-w.Off : end(piece)-w.Off]})
	}
	for _, e := range missing {
		piece, ok := intersect(e, w)
		if !ok || piece != e {
			return fmt.Errorf("ReadAt %s reports %s missing, outside the read", fmtExtent(w), fmtExtent(e))
		}
		dup := firstOverlap(heldExts, piece)
		if m := firstOverlap(o.missing, piece); m >= 0 && (dup < 0 || m < dup) {
			dup = m
		}
		if dup >= 0 {
			return fmt.Errorf("ReadAt %s reports byte %d both held and missing, or missing twice", fmtExtent(w), dup)
		}
		o.missing = append(o.missing, piece)
	}
	at := w.Off
	for _, e := range merge(append(heldExts, o.missing...)) {
		if end(e) <= at {
			continue
		}
		if e.Off > at {
			break
		}
		at = end(e)
	}
	if at < end(w) {
		return fmt.Errorf("ReadAt %s reports byte %d neither held nor missing: missing must be exact", fmtExtent(w), at)
	}
	return nil
}

// addIndex takes the index's entries, failing on a held entry that is empty,
// would take the bytes named past maxObserved, or names a byte twice.
func (o *observation) addIndex(entries []journal.IndexEntry) error {
	var named int64
	var exts []extent
	for _, e := range entries {
		switch e.Kind {
		case journal.EntryHeld:
			if e.Extent.Len <= 0 || e.Extent.Len > maxObserved || named+e.Extent.Len > maxObserved {
				return fmt.Errorf("Index names %s held", fmtExtent(e.Extent))
			}
			if dup := firstOverlap(exts, e.Extent); dup >= 0 {
				return fmt.Errorf("Index holds byte %d twice", dup)
			}
			named += e.Extent.Len
			exts = append(exts, e.Extent)
			o.bits = append(o.bits, indexRun{e.Extent, indexByte{e.Version, e.Offloaded}})
		case journal.EntryMarker:
			k := markerKey{ext: e.Extent, ver: e.Version}
			if e.Clone != nil {
				k.clone = *e.Clone
			}
			o.idxMark = append(o.idxMark, k)
		}
	}
	slices.SortFunc(o.bits, func(a, b indexRun) int { return cmp.Compare(a.ext.Off, b.ext.Off) })
	return nil
}

// readSince reads Since(id, from) through v.
func readSince(ctx context.Context, id fileID, v View, from version) (sinceView, error) {
	sv := sinceView{from: from}
	var last version
	var named int64     // bytes the writes so far name, none twice
	var extentSeen bool // an extent of version last came already
	var lastOff int64   // the offset of the last extent of version last
	for c, err := range v.Since(ctx, id, from) {
		if err != nil {
			return sv, fmt.Errorf("Since from %s: %w", fmtVersion(from), err)
		}
		if c.Version.Compare(last) < 0 {
			return sv, fmt.Errorf("Since from %s yields %s after %s, out of version order", fmtVersion(from), fmtVersion(c.Version), fmtVersion(last))
		}
		if c.Version != last {
			extentSeen, lastOff = false, 0
		}
		last = c.Version
		// Within one version the markers come before the extents, and the
		// extents in offset order.
		switch {
		case c.Kind == journal.ChangeWrite && extentSeen && c.Extent.Off < lastOff:
			return sv, fmt.Errorf("Since from %s yields %s at %s after offset %d of the same version, out of offset order", fmtVersion(from), fmtExtent(c.Extent), fmtVersion(c.Version), lastOff)
		case c.Kind == journal.ChangeWrite:
			extentSeen, lastOff = true, c.Extent.Off
		// decision: a loss is exempt from the markers-first rule. The index
		// sorts a loss held at the copy among the markers, but a record that
		// fails to verify during the iteration is yielded as its losses in
		// the write's place, which is after the version's earlier extents.
		// Withdraw it if the journal yields those losses ahead of the
		// extents of their version.
		case extentSeen && c.Kind != journal.ChangeLoss:
			return sv, fmt.Errorf("Since from %s yields a marker of kind %d at %s [%s] after an extent of the same version, markers come first", fmtVersion(from), c.Kind, fmtVersion(c.Version), fmtExtent(c.Extent))
		}
		switch c.Kind {
		case journal.ChangeWrite:
			if c.Extent.Len <= 0 || c.Extent.Len > maxObserved || named+c.Extent.Len > maxObserved {
				return sv, fmt.Errorf("Since from %s names %s", fmtVersion(from), fmtExtent(c.Extent))
			}
			// The first byte of this write an earlier one named, if any.
			dup := int64(-1)
			for _, w := range sv.writes {
				if lo := max(w.ext.Off, c.Extent.Off); lo < min(end(w.ext), end(c.Extent)) && (dup < 0 || lo < dup) {
					dup = lo
				}
			}
			if dup >= 0 {
				return sv, fmt.Errorf("Since from %s names byte %d held twice", fmtVersion(from), dup)
			}
			named += c.Extent.Len
			sv.writes = append(sv.writes, sinceRun{c.Extent, sinceByte{c.Version, c.Mtime}})
		case journal.ChangeTruncate, journal.ChangeDeallocate, journal.ChangeDelete:
			sv.markers = append(sv.markers, markerKey{kind: c.Kind, ext: c.Extent, ver: c.Version})
		case journal.ChangeCloneTarget:
			if c.Clone == nil {
				return sv, fmt.Errorf("Since from %s yields a clone target at %s with no spec", fmtVersion(from), fmtVersion(c.Version))
			}
			sv.markers = append(sv.markers, markerKey{c.Kind, c.Extent, c.Version, *c.Clone})
		default:
			return sv, fmt.Errorf("Since from %s yields a change of kind %d, which the model never makes", fmtVersion(from), c.Kind)
		}
	}
	slices.SortFunc(sv.writes, func(a, b sinceRun) int { return cmp.Compare(a.ext.Off, b.ext.Off) })
	return sv, nil
}

// merge returns the extents of es sorted and with overlapping or adjacent ones
// joined.
func merge(es []extent) []extent {
	slices.SortFunc(es, func(a, b extent) int { return cmp.Compare(a.Off, b.Off) })
	var out []extent
	for _, e := range es {
		if n := len(out); n > 0 && e.Off <= end(out[n-1]) {
			hi := max(end(out[n-1]), end(e))
			out[n-1].Len = hi - out[n-1].Off
			continue
		}
		out = append(out, e)
	}
	return out
}

// differ returns the first way the observation differs from st, or "" when it
// does not. ceiling is the highest version issued or the floor, whichever is
// higher: no answer of the journal names a change above it. Each difference
// names the bytes, as the run of them that differ the same way, and the rule
// the journal broke where one is.
func differ(o *observation, st *fileState, ceiling version) string {
	spans := extentsOf(st.spans, func(h heldRun) extent { return h.ext })
	served := extentsOf(o.held, func(h heldSpan) extent { return h.ext })
	indexed := extentsOf(o.bits, func(r indexRun) extent { return r.ext })

	if d := firstPiece(split(spans, [][]extent{served, o.extents}, func(p extent, b int, at []int) []piece {
		c := st.spans[b].rec
		cl := cell{rec: c}
		switch {
		case at[0] < 0 && c.durable && c.kind == kindWrite:
			return one(p, fmt.Sprintf("held by %s, but the journal reports them missing: a synced write was lost", heldBy(cl)))
		case at[0] < 0:
			return one(p, fmt.Sprintf("held by %s, but the journal reports them missing", heldBy(cl)))
		case o.held[at[0]].ver != c.ver:
			return one(p, fmt.Sprintf("held by %s, but the journal serves them at %s", heldBy(cl), fmtVersion(o.held[at[0]].ver)))
		}
		rest := ""
		if at[1] < 0 {
			rest = "held, but Extents omits them"
		}
		h := o.held[at[0]]
		got := h.data[p.Off-h.ext.Off : end(p)-h.ext.Off]
		want := c.data[p.Off-c.ext.Off : end(p)-c.ext.Off]
		if bytes.Equal(got, want) {
			return one(p, rest)
		}
		// The bytes differ only here and there: each stretch of them says
		// one thing, other bytes or what the extents say.
		other := fmt.Sprintf("held by %s, but the journal serves other bytes there", heldBy(cl))
		var ps []piece
		for i := 0; i < len(got); {
			j, differs := i+1, got[i] != want[i]
			for j < len(got) && (got[j] != want[j]) == differs {
				j++
			}
			say := rest
			if differs {
				say = other
			}
			ps = append(ps, piece{extent{Off: p.Off + int64(i), Len: int64(j - i)}, say})
			i = j
		}
		return ps
	})); d != "" {
		return d
	}
	if d := firstPiece(split(served, [][]extent{spans}, func(p extent, b int, at []int) []piece {
		if at[0] < 0 {
			return one(p, fmt.Sprintf("served at %s, but the model holds nothing there: removed, released or never written", fmtVersion(o.held[b].ver)))
		}
		return one(p, "")
	})); d != "" {
		return d
	}
	if d := firstPiece(split(o.extents, [][]extent{spans}, func(p extent, _ int, at []int) []piece {
		if at[0] < 0 {
			return one(p, "named by Extents, but the model holds nothing there")
		}
		return one(p, "")
	})); d != "" {
		return d
	}

	// decision: asOf equals the file's change version where the model knows
	// it, and lies between it and the highest version issued or the floor
	// where it does not: a file with no index entry answers with its floor
	// bucket, and a file that had an entry at a reopen answers with anything
	// up to its bucket until it next changes, so that no read begun before
	// the reopen can still fill. Require equality after a reopen if the RFC
	// ever rebuilds an entry from its records alone.
	entry := st.holds() || len(st.markers) > 0
	switch {
	case entry && st.change != (version{}) && !st.inexact && o.asOf != st.change:
		return fmt.Sprintf("a read reports the file changed at %s, but its newest change is %s: a file with an index entry reports its change version", fmtVersion(o.asOf), fmtVersion(st.change))
	case o.asOf.Compare(st.change) < 0:
		return fmt.Sprintf("a read reports the file changed at %s, older than %s, its newest change: a stale fill would be accepted", fmtVersion(o.asOf), fmtVersion(st.change))
	case o.asOf.Compare(ceiling) > 0:
		return fmt.Sprintf("a read reports the file changed at %s, above every version issued and the floor (%s)", fmtVersion(o.asOf), fmtVersion(ceiling))
	}

	for _, sv := range o.since {
		if d := sinceDiffers(sv, spans, st); d != "" {
			return d
		}
	}

	// No index was read: the offloaded bit and the index's markers are
	// answers only the index gives, so over a view carrying none they are
	// skipped rather than compared against nothing.
	if !o.hasIndex {
		return ""
	}
	var wantIdx []markerKey
	for _, r := range st.markers {
		wantIdx = append(wantIdx, markerKey{ext: r.ext, ver: r.ver, clone: r.clone})
	}
	if d := markersDiffer("the index", o.idxMark, wantIdx); d != "" {
		return d
	}

	if d := firstPiece(split(spans, [][]extent{indexed, st.offloaded}, func(p extent, b int, at []int) []piece {
		want, bit := st.spans[b].rec.ver, at[1] >= 0
		if at[0] < 0 {
			return one(p, "held, but the index has no held entry for them")
		}
		switch got := o.bits[at[0]].b; {
		case got.ver != want:
			return one(p, fmt.Sprintf("held at %s, but the index names %s", fmtVersion(want), fmtVersion(got.ver)))
		case got.offloaded && !bit:
			return one(p, fmt.Sprintf("dirty at %s, but the index marks them offloaded: a release would evict the only copy", fmtVersion(want)))
		case !got.offloaded && bit:
			return one(p, fmt.Sprintf("offloaded at %s, but the index marks them dirty", fmtVersion(want)))
		}
		return one(p, "")
	})); d != "" {
		return d
	}
	return firstPiece(split(indexed, [][]extent{spans}, func(p extent, _ int, at []int) []piece {
		if at[0] < 0 {
			return one(p, "named held by the index, but the model holds nothing there")
		}
		return one(p, "")
	}))
}

// sinceDiffers returns how what Since yielded from sv.from differs from st:
// every held byte above from as a write, with its version and mtime, and every
// live marker above from. held is the extents of st's runs. Each byte says
// the same as every other byte of its run and of the Since write naming it,
// so the comparison runs over those pieces rather than byte by byte.
func sinceDiffers(sv sinceView, held []extent, st *fileState) string {
	from := fmtVersion(sv.from)
	want := func(r *record) (sinceByte, bool) {
		if r.ver.Compare(sv.from) <= 0 {
			return sinceByte{}, false
		}
		w := sinceByte{ver: r.ver}
		if r.kind == kindWrite {
			w.mtime = r.mtime
		}
		return w, true
	}
	named := extentsOf(sv.writes, func(w sinceRun) extent { return w.ext })
	if d := firstPiece(split(held, [][]extent{named}, func(p extent, b int, at []int) []piece {
		w, ok := want(st.spans[b].rec)
		var got sinceByte
		if at[0] >= 0 {
			got = sv.writes[at[0]].b
		}
		switch {
		case ok && at[0] < 0:
			return one(p, fmt.Sprintf("held at %s, but Since from %s omits them", fmtVersion(w.ver), from))
		case !ok && at[0] >= 0:
			return one(p, fmt.Sprintf("held at or below %s, but Since from %s names them at %s", from, from, fmtVersion(got.ver)))
		case ok && got != w:
			return one(p, fmt.Sprintf("written at %s with mtime %d, but Since from %s names them at %s with mtime %d", fmtVersion(w.ver), w.mtime, from, fmtVersion(got.ver), got.mtime))
		}
		return one(p, "")
	})); d != "" {
		return d
	}
	if d := firstPiece(split(named, [][]extent{held}, func(p extent, _ int, at []int) []piece {
		if at[0] < 0 {
			return one(p, fmt.Sprintf("named held by Since from %s, but the model holds nothing there", from))
		}
		return one(p, "")
	})); d != "" {
		return d
	}

	var markers []markerKey
	for _, r := range st.markers {
		if r.ver.Compare(sv.from) > 0 {
			markers = append(markers, markerKey{changeKind(r.kind), r.ext, r.ver, r.clone})
		}
	}
	return markersDiffer("Since from "+from, sv.markers, markers)
}

// firstRunIn is firstRun over the keys of m in order. It sorts the keys only
// once a first pass over them in any order finds a problem, so the common
// answer, no problem anywhere, costs no sort of a byte-keyed map.
func firstRunIn[V any](m map[int64]V, problem func(int64) string) string {
	clean := true
	for off := range m {
		if problem(off) != "" {
			clean = false
			break
		}
	}

	if clean {
		return ""
	}

	return firstRun(slices.Sorted(maps.Keys(m)), problem)
}

// firstRun returns the first of offs for which problem says something, with
// the run of contiguous offsets after it for which it says the same, as
// "bytes [a,b): problem"; "" when it says nothing for any.
func firstRun(offs []int64, problem func(int64) string) string {
	for i, off := range offs {
		p := problem(off)
		if p == "" {
			continue
		}
		e := extent{Off: off, Len: 1}
		for j := i + 1; j < len(offs) && offs[j] == end(e) && problem(offs[j]) == p; j++ {
			e.Len++
		}
		return fmt.Sprintf("bytes %s: %s", fmtExtent(e), p)
	}
	return ""
}

// heldBy names the record a held byte is read from, as the caller made it.
func heldBy(c cell) string {
	state := "an unsynced"
	if c.rec.durable {
		state = "a synced"
	}
	return fmt.Sprintf("%s %s at %s", state, c.rec.kind, fmtVersion(c.rec.ver))
}

func markersDiffer(source string, got, want []markerKey) string {
	order := func(a, b markerKey) int {
		if c := a.ver.Compare(b.ver); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ext.Off, b.ext.Off); c != 0 {
			return c
		}
		return cmp.Compare(a.kind, b.kind)
	}
	got, want = slices.SortedFunc(slices.Values(got), order), slices.SortedFunc(slices.Values(want), order)
	if !slices.Equal(got, want) {
		return fmt.Sprintf("%s has markers %v, the model %v", source, got, want)
	}
	return ""
}
