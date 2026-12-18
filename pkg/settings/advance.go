package settings

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Pass is what one Advance rebuilt: the entries it started from, the ones it
// returned, and, for each section it rebuilt in part, the scope instances it
// rebuilt, so Diff lists only those.
type Pass struct {
	read  map[string]*entry
	wrote map[string]*entry
	ids   map[string]map[[16]byte]bool
}

// Advance is Read for a node whose previous pass returned prev, read at the
// settings generation at: the same snapshot, refused sections and errors, with
// only the scope instances that changed since prev decoded again. It walks
// every row once and keeps a scope instance when a row of it is above at,
// when a row of it does not decode, when its row count differs from prev's,
// or when prev held it and the walk did not see it; every section's level at
// a kept instance is built again, into a copy of its entry, and the rest is
// prev's. The installation's and node's rows are held for the pass, so a
// rebuilt instance of an Override section reads its wide value, and a kept
// wide scope rebuilds every instance of such a section. A nil prev, or one
// built for another node, is a first pass: Advance is Read and every section
// is rebuilt. prev is not changed. A refused section is counted once per pass,
// as Read counts it, its refusal prev's when its entry is prev's.
//
// ponytail: one walk of every setting row per pass, with only the changed
// scope instances decoded. Read only the rows above at, through an index by
// scope kind and position in RFC 16, once the walk, the empty pass or the pass
// over one changed share key takes more than 100 ms, a tenth of the one-second
// poll.
//
// decision: a row at or below at is taken as unchanged, which holds because
// the settings generation never moves back under a running node: a restore
// makes a new share (RFC 26 §2.3), nothing rolls a share back in place (RFC 16
// §5), and a restored image is a new installation instance, whose start reads
// every row (RFC 16 §2.3). A path that restores the store in place under a
// running node overturns it.
func Advance(
	ctx context.Context,
	r entity.SettingsReader,
	table Table,
	node entity.NodeID,
	prev *Snapshot,
	at uint64,
) (*Snapshot, *Pass, map[string]error, error) {
	if prev == nil || prev.node != node {
		snap, refused, err := Read(ctx, r, table, node)
		if err != nil {
			return nil, nil, nil, err
		}

		return snap, &Pass{}, refused, nil
	}

	w := &walk{
		x:      table.index(),
		newest: Versions()[entity.FormatSettings].Max,
		table:  table,
		node:   node,
		prev:   prev.scopes,
		levels: make(map[*Section]map[levelKey]*level, len(table)),
		whole:  make(map[*Section]bool),
		ids:    make(map[*Section]map[[16]byte]bool),
	}

	for i := range table {
		if _, ok := prev.sections[table[i].prefix]; !ok {
			w.whole[&table[i]] = true
		}
	}

	for s, err := range r.AllSettings(ctx, entity.SettingKey{}) {
		if err != nil && !errors.Is(err, entity.ErrBadRow) {
			return nil, nil, nil, err
		}

		// A row whose key does not parse names no scope: Read skips it, and
		// it does not end the run of the scope it sits in.
		if s.Scope.Kind == noScope {
			continue
		}

		if n := len(w.scopes); n == 0 || w.scopes[n-1].scope != s.Scope {
			w.close()
			w.open(s.Scope)
		}

		w.scopes[len(w.scopes)-1].rows++
		w.group = append(w.group, row{
			setting: s,
			bad:     err != nil,
		})
		w.moved = w.moved || err != nil || s.Position > at
	}

	w.close()
	w.drop(nil)

	return w.finish(prev)
}

// walk is one Advance's state: the scopes seen, the prev scopes not yet
// merged against them, the rows of the scope instance being read, and what
// each section rebuilds.
type walk struct {
	x      index
	newest uint32
	table  Table
	node   entity.NodeID

	prev   []scopeRows
	scopes []scopeRows
	group  []row
	was    int
	moved  bool

	levels map[*Section]map[levelKey]*level
	whole  map[*Section]bool
	ids    map[*Section]map[[16]byte]bool
}

// row is one row the walk read, bad when it does not decode.
type row struct {
	setting entity.Setting
	bad     bool
}

// notInPrev is the prev row count of a scope prev did not hold, never a run's
// count, so the scope is always kept.
const notInPrev = -1

// open starts scope's run of rows: every prev scope before it, which the walk
// did not see, is dropped, and scope's prev row count is taken, notInPrev for
// one prev did not hold.
func (w *walk) open(scope entity.SettingScope) {
	w.drop(&scope)

	w.was = notInPrev
	if len(w.prev) > 0 && w.prev[0].scope == scope {
		w.was = w.prev[0].rows
		w.prev = w.prev[1:]
	}

	w.scopes = append(w.scopes, scopeRows{
		scope: scope,
	})
	w.moved = false
}

// drop keeps each prev scope before upTo, every one left when upTo is nil:
// the walk did not see it, so its rows were deleted.
func (w *walk) drop(upTo *entity.SettingScope) {
	for len(w.prev) > 0 && (upTo == nil || compareScopes(w.prev[0].scope, *upTo) < 0) {
		w.touch(w.prev[0].scope)
		w.prev = w.prev[1:]
	}
}

// close ends the run of the scope being read: kept when a row of it moved
// above at or does not decode, or its row count is not prev's. A kept scope's
// rows, and the installation's and the node's, go into their levels; of any
// other scope only the rows of a section rebuilt whole.
func (w *walk) close() {
	n := len(w.scopes)
	if n == 0 {
		return
	}

	scope := w.scopes[n-1].scope
	kept := w.moved || w.scopes[n-1].rows != w.was

	if kept {
		w.touch(scope)
	}

	// decision: a row of a scope not kept, other than the installation's and
	// this node's, goes into its level only when its section is already
	// rebuilt whole. That holds because the walk reads the scopes in key
	// order, kind first, and the installation and node kinds sort before
	// every per-instance kind (entity.ScopeKind), so the wide scope that makes
	// a section whole, kept or dropped, is met before any narrow row of it. A
	// wider kind sorting after a narrower one breaks this: the narrow rows
	// read before it would be missing from the whole rebuild.
	held := kept || scope.Kind == entity.ScopeInstallation ||
		scope.Kind == entity.ScopeNode && scope.ID == w.node

	for _, r := range w.group {
		if !held {
			if sec, ok := w.x.lookup(r.setting.Key); !ok || !w.whole[sec] {
				continue
			}
		}

		classify(w.levels, w.x, w.newest, r.setting, r.bad)
	}

	w.group = w.group[:0]
}

// touch marks what a kept scope rebuilds in each section: the whole section
// when the scope is its own value's, the installation or the node, and the
// scope's instance or things when the section holds one value per instance or
// per thing there. Another node's scope rebuilds nothing, as no section of
// this node reads it.
func (w *walk) touch(scope entity.SettingScope) {
	for i := range w.table {
		sec := &w.table[i]

		switch rebuild(sec, scope, w.node) {
		case rebuildWhole:
			w.whole[sec] = true
		case rebuildInstance:
			ids, ok := w.ids[sec]
			if !ok {
				ids = make(map[[16]byte]bool)
				w.ids[sec] = ids
			}

			ids[scope.ID] = true
		}
	}
}

// rebuildMode is what a kept scope rebuilds of one section.
type rebuildMode uint8

const (
	rebuildNone rebuildMode = iota
	rebuildInstance
	rebuildWhole
)

// rebuild is what a kept scope rebuilds of sec for node: nothing at a scope
// kind sec does not read or another node's scope, the scope's instance or
// things in a section with one value per instance or per thing, the whole
// section otherwise.
func rebuild(sec *Section, scope entity.SettingScope, node entity.NodeID) rebuildMode {
	kind := scope.Kind

	switch {
	case kind != sec.scope.wide && (sec.scope.form != formOverride || kind != sec.scope.narrow):
		return rebuildNone
	case kind == entity.ScopeNode && scope.ID != node:
		return rebuildNone
	case sec.scope.form == formPerThing, perInstance(sec.scope.wide), perInstance(kind):
		return rebuildInstance
	}

	return rebuildWhole
}

// compareScopes orders two scope instances as the store's keys do: by kind,
// then by ID as bytes.
func compareScopes(a, b entity.SettingScope) int {
	if a.Kind != b.Kind {
		return int(a.Kind) - int(b.Kind)
	}

	return bytes.Compare(a.ID[:], b.ID[:])
}

// finish builds the snapshot from the walk: each section rebuilt whole, in
// part, or prev's entry as it is, with the refused sections, each counted.
func (w *walk) finish(prev *Snapshot) (*Snapshot, *Pass, map[string]error, error) {
	snap := &Snapshot{
		node:     w.node,
		sections: make(map[string]*entry, len(w.table)),
		scopes:   w.scopes,
	}
	pass := &Pass{
		read:  prev.sections,
		wrote: snap.sections,
		ids:   make(map[string]map[[16]byte]bool),
	}
	refused := make(map[string]error)

	for i := range w.table {
		sec := &w.table[i]
		was := prev.sections[sec.prefix]

		e := was

		switch {
		case w.whole[sec]:
			e = build(sec, w.levels[sec], w.node)
		case w.ids[sec] != nil:
			e = w.rebuildPart(sec, was)
			pass.ids[sec.prefix] = w.ids[sec]
		}

		snap.sections[sec.prefix] = e

		var err error
		if e == was && prev.refused != nil {
			err = prev.refused[sec.prefix]
		} else {
			err = e.err()
		}

		if err != nil {
			refused[sec.prefix] = err

			// Counted as Read counts it, once per refused section per pass.
			sec.raise(err)
		}
	}

	snap.refused = maps.Clone(refused)

	return snap, pass, refused, nil
}

// rebuildPart is a copy of was with the instances or things of the kept scope
// instances built again from their levels, as build builds them, and those
// with no level left removed. It mirrors build's sequence, so a change to
// build is made here too: TestAdvanceMatchesRead compares Advance to Read.
func (w *walk) rebuildPart(sec *Section, was *entry) *entry {
	ids := w.ids[sec]
	byScope := w.levels[sec]
	e := *was

	if sec.scope.form == formPerThing {
		e.things = cloned(was.things)
		maps.DeleteFunc(e.things, func(k thingAt, _ outcome) bool {
			return ids[k.id]
		})

		for key, at := range byScope {
			if !ids[key.scope.ID] {
				continue
			}

			got := finish(sec, overlay(sec, outcome{value: sec.def}, at), at.rows, key.scope)
			nameThing(got.err, sec.prefix, key.thing)
			e.things[thingAt{
				id:    key.scope.ID,
				thing: key.thing,
			}] = got
		}

		return &e
	}

	e.instances = cloned(was.instances)
	maps.DeleteFunc(e.instances, func(id [16]byte, _ outcome) bool {
		return ids[id]
	})

	if perInstance(sec.scope.wide) {
		for key, at := range byScope {
			if ids[key.scope.ID] {
				got := overlay(sec, outcome{value: sec.def}, at)
				e.instances[key.scope.ID] = finish(sec, got, at.rows, key.scope)
			}
		}

		return &e
	}

	// An Override whose instances are per instance: each rebuilt instance is
	// decoded over the wide value before its own required keys and Validate,
	// as build does. A refused wide value is was's own, so every instance
	// carries the base's refusal itself and err counts it once.
	wideScope := entity.SettingScope{
		Kind: sec.scope.wide,
	}
	if wideScope.Kind == entity.ScopeNode {
		wideScope.ID = w.node
	}

	wide := byScope[levelKey{scope: wideScope}]

	base := overlay(sec, outcome{value: sec.def}, wide)
	if base.err != nil {
		base = was.base
	}

	var wideRows []entity.Setting
	if wide != nil {
		wideRows = wide.rows
	}

	for key, at := range byScope {
		if key.scope.Kind != sec.scope.narrow || !ids[key.scope.ID] {
			continue
		}

		e.instances[key.scope.ID] = finish(
			sec,
			overlay(sec, base, at),
			append(slices.Clone(wideRows), at.rows...),
			key.scope,
		)
	}

	return &e
}

// cloned is a copy of m, an empty map for a nil one.
func cloned[K comparable](m map[K]outcome) map[K]outcome {
	if m == nil {
		return make(map[K]outcome)
	}

	return maps.Clone(m)
}

// Diff is Diff(was, cur) for the cur of p's Advance, or a snapshot Keep made
// from it, with only what p rebuilt compared: nothing for a section whose two
// entries are one, only the rebuilt instances or things of a section whose
// entries are the ones Advance read and wrote, and the whole of any other.
// The changes are Diff's, in Diff's order, except for a value json cannot
// encode, which Diff lists in full even against itself. A nil p is Diff.
func (p *Pass) Diff(was, cur *Snapshot) []Change {
	if p == nil {
		return Diff(was, cur)
	}

	if cur == nil {
		return nil
	}

	var out []Change

	for _, prefix := range slices.Sorted(maps.Keys(cur.sections)) {
		e := cur.sections[prefix]

		var from *entry
		if was != nil {
			from = was.sections[prefix]
		}

		ids, part := p.ids[prefix]

		switch {
		case from == e:
		case part && from == p.read[prefix] && e == p.wrote[prefix]:
			out = append(out, diffEntry(from, e, cur.node, ids)...)
		default:
			out = append(out, diffEntry(from, e, cur.node, nil)...)
		}
	}

	return out
}
