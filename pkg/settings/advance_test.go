package settings_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/sim"
)

// newAdvStore is a real Badger store under t.TempDir(), behind a FaultKV that
// fails nothing until a test sets a fault, formatted and opened.
func newAdvStore(t *testing.T) (rdStore, *kvtest.FaultKV) {
	t.Helper()

	ctx := context.Background()

	db, err := badgerkv.Open(badgerkv.Options{
		Dir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("open badger: %v", err)
	}

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close badger: %v", err)
		}
	})

	fault := kvtest.NewFaultKV(db)

	if err := metadata.Init(ctx, fault, [16]byte{1}); err != nil {
		t.Fatalf("init store: %v", err)
	}

	st, err := metadata.Open(ctx, fault)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	return rdStore{
		db:    fault,
		cp:    st.ControlPlane(),
		nodes: st.Nodes(),
	}, fault
}

// advGen is the store's settings generation, the at a pass read at.
func advGen(t *testing.T, s rdStore) uint64 {
	t.Helper()

	c, err := s.nodes.Counters(context.Background())
	if err != nil {
		t.Fatalf("counters: %v", err)
	}

	return c.Settings
}

// advStep runs Advance from prev, read at at, and Read on the same state,
// and fails unless the two agree: the snapshots differ in nothing either way,
// the pass's changes from prev are Diff's from prev to Read's snapshot in
// Diff's order, the refused sections, their errors and the rows they name are
// the same, and so are each section's Stored, the secret references and the
// scopes the walk counted.
func advStep(
	t *testing.T,
	what string,
	s rdStore,
	table settings.Table,
	node entity.NodeID,
	prev *settings.Snapshot,
	at uint64,
) (*settings.Snapshot, *settings.Pass, map[string]error) {
	t.Helper()

	adv, pass, advRefused, err := settings.Advance(
		context.Background(), s.nodes, table, node, prev, at)
	if err != nil {
		t.Fatalf("%s: Advance: %v", what, err)
	}

	read, readRefused := rdRead(t, s.nodes, table, node)

	dfWant(t, what+": Diff(Advance, Read)", settings.Diff(adv, read), nil)
	dfWant(t, what+": Diff(Read, Advance)", settings.Diff(read, adv), nil)
	dfWant(t, what+": pass.Diff(prev, Advance) against Diff(prev, Read)",
		pass.Diff(prev, adv), settings.Diff(prev, read))

	if !slices.Equal(slices.Sorted(maps.Keys(advRefused)),
		slices.Sorted(maps.Keys(readRefused))) {
		t.Fatalf("%s: Advance refused %v, Read refused %v", what, advRefused, readRefused)
	}

	for prefix, want := range readRefused {
		got := advRefused[prefix]
		if got.Error() != want.Error() {
			t.Fatalf("%s: Advance refused %s with %q, Read with %q",
				what, prefix, got.Error(), want.Error())
		}

		if g, w := settings.RefusedRows(got), settings.RefusedRows(want); !slices.Equal(g, w) {
			t.Fatalf("%s: RefusedRows of %s: Advance %v, Read %v", what, prefix, g, w)
		}
	}

	for prefix := range settings.SectionsForTest(read) {
		if got, want := adv.Stored(prefix), read.Stored(prefix); got != want {
			t.Fatalf("%s: Stored(%s) = %v, Read's %v", what, prefix, got, want)
		}
	}

	if got, want := adv.Secrets(), read.Secrets(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: Secrets() = %+v, Read's %+v", what, got, want)
	}

	if got, want := settings.ScopesForTest(adv), settings.ScopesForTest(read); got != want {
		t.Fatalf("%s: scopes %s, Read's %s", what, got, want)
	}

	return adv, pass, advRefused
}

// advShares is the shares test 1 writes, sorted so the last is the last
// scope instance in key order.
const advShares = 50

// advTable has a section of each form: one value at the installation, the
// first scope in key order; an installation value each share overrides,
// with a required key; one whose share rows may replace one field only; one
// value per share, one with a secret reference field; one value per node;
// one per journal of a node; and a node value each share overrides.
func advTable() settings.Table {
	return settings.Table{
		settings.Of("srv", settings.At(entity.ScopeInstallation), rdServerDefault()),
		settings.Of("ovs", settings.Override(entity.ScopeInstallation, entity.ScopeShare),
			rdPeer{}, settings.Required("Address")),
		settings.Of("only", settings.Override(entity.ScopeInstallation, entity.ScopeShare),
			rdServerDefault(), settings.OverrideOnly("Port")),
		settings.Of("shr", settings.At(entity.ScopeShare), rdServerDefault()),
		settings.Of("cred", settings.At(entity.ScopeShare), rdCred{},
			settings.SecretRef("Ref", entity.SecretRemoteCredential)),
		settings.Of("nod", settings.At(entity.ScopeNode), rdServerDefault()),
		settings.Of("journal", settings.PerThing(entity.ScopeNode, "journal"), rdSpare{}),
		settings.Of("ovn", settings.Override(entity.ScopeNode, entity.ScopeShare),
			rdServerDefault()),
	}
}

// advKeys is, for each scope kind, the keys test 1 writes there and the
// values it picks from, a refused one among them for most keys.
func advKeys() map[entity.ScopeKind]map[string][]string {
	ref := func(b byte) string {
		return string(refRow(entity.SecretRef{b}))
	}

	return map[entity.ScopeKind]map[string][]string{
		entity.ScopeInstallation: {
			"srv.port":    {"80", "8080", "70000"},
			"srv.host":    {`"a"`, `"b"`},
			"ovs.address": {`"x"`, `"y"`},
			"ovs.peer":    {`"p"`, `"q"`},
			"only.port":   {"81", "82"},
			"only.host":   {`"h"`, `"i"`},
		},
		entity.ScopeNode: {
			"nod.port":                {"90", "91", "0"},
			"journal.j1.spare_target": {"1", "2", `"x"`},
			"journal.j2.spare_target": {"3", "4"},
			"ovn.port":                {"100", "101"},
			"ovn.host":                {`"n"`},
			"reqt.d1.spare_target":    {"5", "6"},
			"reqt.d2.spare_target":    {"7", "8"},
		},
		entity.ScopeShare: {
			"shr.port":    {"80", "81", "70000"},
			"shr.host":    {`"s"`, `"t"`},
			"ovs.address": {`"z"`},
			"ovs.peer":    {`"r"`},
			"only.port":   {"83", "84"},
			"only.host":   {`"w"`},
			"cred.ref":    {ref(1), ref(2)},
			"cred.limit":  {"1", "11"},
			"ovn.port":    {"102", "103"},
			"req.address": {`"u"`, `"v"`},
			"req.peer":    {`"k"`, `"l"`},
		},
	}
}

// advRows tracks the rows a test wrote, with each one's generation, so it
// can overwrite and delete them through the store's own writes.
type advRows map[entity.SettingKey]uint64

func (rows advRows) put(t *testing.T, s rdStore, scope entity.SettingScope, key, value string) {
	t.Helper()

	k := entity.SettingKey{
		Scope: scope,
		Key:   key,
	}
	rows[k] = dfPut(t, s, scope, key, value, rows[k])
}

func (rows advRows) remove(t *testing.T, s rdStore, k entity.SettingKey) {
	t.Helper()

	dfDelete(t, s, k.Scope, k.Key, rows[k])
	delete(rows, k)
}

// TestAdvanceMatchesRead: over 200 seeded steps of writes, refused values,
// key deletes and share removals across every section form, each Advance
// from the last one's snapshot gives what Read gives on the same state, and
// its pass lists what Diff lists. Two sections are added with a required key,
// one value per share and one per thing of a node: rebuilding one of their
// instances still finds the key's row. Then one share of a section is refused
// and, in the next pass, another share of it changes validly.
func TestAdvanceMatchesRead(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const seed = 5563

	rng := rand.New(rand.NewPCG(seed, seed))
	s, _ := newAdvStore(t)

	table := append(advTable(),
		settings.Of("req", settings.At(entity.ScopeShare), rdPeer{},
			settings.Required("Address")),
		settings.Of("reqt", settings.PerThing(entity.ScopeNode, "disk"), rdSpare{},
			settings.Required("SpareTarget")))
	byKind := advKeys()

	// Diff compares two values by their json encoding, and lists a value
	// json cannot encode in full even against itself, so every value
	// written here must encode.
	for kind, ks := range byKind {
		for key, values := range ks {
			for _, v := range values {
				var decoded any
				if err := json.Unmarshal([]byte(v), &decoded); err != nil {
					t.Fatalf("value %s of %s at %v is not json: %v", v, key, kind, err)
				}

				if _, err := json.Marshal(decoded); err != nil {
					t.Fatalf("value %s of %s at %v does not encode: %v", v, key, kind, err)
				}
			}
		}
	}

	scopes := []entity.SettingScope{rdInstallation, rdNodeScope(rdNodeA), rdNodeScope(rdNodeB)}
	for i := 1; i <= advShares; i++ {
		scopes = append(scopes, rdShareScope(byte(i)))
	}

	first, last := scopes[0], scopes[len(scopes)-1]
	rows := advRows{}

	putAny := func(scope entity.SettingScope) {
		ks := byKind[scope.Kind]
		names := slices.Sorted(maps.Keys(ks))
		key := names[rng.IntN(len(names))]
		values := ks[key]
		rows.put(t, s, scope, key, values[rng.IntN(len(values))])
	}

	for i := range 30 {
		putAny(scopes[i%len(scopes)])
	}

	at := advGen(t, s)
	prev, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	for step := range 200 {
		for range 1 + rng.IntN(3) {
			switch p := rng.IntN(10); {
			case p < 7 || len(rows) == 0:
				putAny(scopes[rng.IntN(len(scopes))])
			case p < 9:
				written := slices.SortedFunc(maps.Keys(rows), func(a, b entity.SettingKey) int {
					if c := advCompare(a.Scope, b.Scope); c != 0 {
						return c
					}

					return cmp.Compare(a.Key, b.Key)
				})
				rows.remove(t, s, written[rng.IntN(len(written))])
			default:
				gone := rdShareScope(byte(1 + rng.IntN(advShares)))
				for k := range rows {
					if k.Scope == gone {
						rows.remove(t, s, k)
					}
				}
			}
		}

		if step%25 == 0 {
			putAny(first)
			putAny(last)
		}

		now := advGen(t, s)
		prev, _, _ = advStep(t, "step "+strconv.Itoa(step), s, table, rdNodeA, prev, at)
		at = now
	}

	// One share of shr refused in one pass, another changed validly in the
	// next: the refusal still names the first share's row, as Read's does. The
	// steps above leave other shares of shr refused, so the row is looked for.
	shareA, shareB := rdShareScope(advShares+1), rdShareScope(advShares+2)
	rows.put(t, s, shareA, "shr.port", "80")
	rows.put(t, s, shareB, "shr.port", "80")

	now := advGen(t, s)
	prev, _, _ = advStep(t, "two new shares", s, table, rdNodeA, prev, at)
	at = now

	rows.put(t, s, shareA, "shr.port", "70000")

	now = advGen(t, s)
	prev, _, _ = advStep(t, "share A refused", s, table, rdNodeA, prev, at)
	at = now

	rows.put(t, s, shareB, "shr.port", "81")

	_, _, refused := advStep(t, "share B changed", s, table, rdNodeA, prev, at)

	rowA := entity.SettingKey{
		Scope: shareA,
		Key:   "shr.port",
	}
	if got := settings.RefusedRows(refused["shr"]); !slices.Contains(got, rowA) {
		t.Fatalf("share B changed: the refused rows of shr %v, want %v among them", got, rowA)
	}
}

// advCompare orders scopes as the store's keys do.
func advCompare(a, b entity.SettingScope) int {
	if a.Kind != b.Kind {
		return int(a.Kind) - int(b.Kind)
	}

	return slices.Compare(a.ID[:], b.ID[:])
}

// TestAdvanceFirstPassIsRead: with no previous snapshot, Advance is Read and
// its pass lists every key Diff lists from nothing.
func TestAdvanceFirstPassIsRead(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()

	s.put(t, rdInstallation, "srv.port", "80")
	s.put(t, rdShareScope(1), "shr.port", "81")
	s.put(t, rdNodeScope(rdNodeA), "journal.j1.spare_target", "2")

	adv, pass, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	if got := pass.Diff(nil, adv); len(got) == 0 {
		t.Fatalf("pass.Diff(nil, first pass) lists nothing, want every key Diff lists")
	}
}

// advHook counts, per scope instance, the levels of section prefix decoded.
type advHook struct {
	prefix  string
	decoded map[entity.SettingScope]int
}

func (h *advHook) table(t settings.Table) settings.Table {
	h.decoded = make(map[entity.SettingScope]int)

	return settings.WithDecodeHookForTest(t, func(prefix string, scope entity.SettingScope) {
		if prefix == h.prefix {
			h.decoded[scope]++
		}
	})
}

// TestAdvanceDecodesOnlyAboveAt: a share whose last row is at at is not
// decoded again; the one whose row is at at+1 is, exactly once. A share
// whose row above at comes before a row below it in the walk is still read
// again.
func TestAdvanceDecodesOnlyAboveAt(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	hook := &advHook{
		prefix: "shr",
	}
	table := hook.table(advTable())

	s.put(t, rdShareScope(1), "shr.port", "81")
	s.put(t, rdShareScope(2), "shr.port", "82")
	at := s.put(t, rdShareScope(3), "shr.port", "83")

	if got := advGen(t, s); got != at {
		t.Fatalf("the last write's generation %d, the store's %d: want one", at, got)
	}

	prev, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	if moved := s.put(t, rdShareScope(2), "shr.host", `"b"`); moved != at+1 {
		t.Fatalf("the write after at is at %d, want %d", moved, at+1)
	}

	clear(hook.decoded)

	if _, _, _, err := settings.Advance(context.Background(), s.nodes, table, rdNodeA, prev,
		at); err != nil {
		t.Fatalf("Advance: %v", err)
	}

	want := map[entity.SettingScope]int{
		rdShareScope(2): 1,
	}
	if !maps.Equal(hook.decoded, want) {
		t.Fatalf("shr levels decoded %v, want share 2's once and no other", hook.decoded)
	}

	prev, _, _ = advStep(t, "share 2's host moved", s, table, rdNodeA, prev, at)
	at = advGen(t, s)

	rows := advRows{}
	rows.put(t, s, rdShareScope(1), "shr.host", `"a"`)

	now := advGen(t, s)
	prev, _, _ = advStep(t, "share 1's host written", s, table, rdNodeA, prev, at)
	at = now

	// shr.host sorts before shr.port: share 1's moved row is not its last,
	// and its row count is the same.
	rows.put(t, s, rdShareScope(1), "shr.host", `"b"`)
	advStep(t, "share 1's host above at, its port below", s, table, rdNodeA, prev, at)
}

// TestAdvanceDeleteAndRemovedShare: a deleted key and a share whose every row
// was deleted, in the middle and at the end of the walk, are listed as Diff
// lists them.
func TestAdvanceDeleteAndRemovedShare(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()
	rows := advRows{}

	for b := byte(1); b <= 4; b++ {
		rows.put(t, s, rdShareScope(b), "shr.port", "8"+strconv.Itoa(int(b)))
		rows.put(t, s, rdShareScope(b), "shr.host", `"h"`)
	}

	at := advGen(t, s)
	prev, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	rows.remove(t, s, entity.SettingKey{Scope: rdShareScope(1), Key: "shr.port"})

	for _, b := range []byte{2, 4} {
		for _, key := range []string{"shr.port", "shr.host"} {
			rows.remove(t, s, entity.SettingKey{Scope: rdShareScope(b), Key: key})
		}
	}

	read, _ := rdRead(t, s.nodes, table, rdNodeA)
	if len(settings.Diff(prev, read)) == 0 {
		t.Fatalf("Diff after the deletes lists nothing, want the deleted keys")
	}

	advStep(t, "after the deletes", s, table, rdNodeA, prev, at)
}

// TestAdvanceWideRows: a share instance of an Override rebuilt in a pass
// reads its wide value, the installation's and then the node's; a wide
// value's change, and the delete of every wide row, reach every instance. A
// share rebuilt under a refused wide value carries the section's own
// refusal, counted once.
func TestAdvanceWideRows(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()
	rows := advRows{}

	rows.put(t, s, rdShareScope(1), "ovs.peer", `"p1"`)
	rows.put(t, s, rdShareScope(2), "ovs.peer", `"p2"`)
	rows.put(t, s, rdShareScope(1), "ovn.host", `"h1"`)
	rows.put(t, s, rdShareScope(2), "ovn.host", `"h2"`)

	at := advGen(t, s)
	prev, _, refused := advStep(t, "no address", s, table, rdNodeA, nil, 0)

	if _, ok := refused["ovs"]; !ok {
		t.Fatalf("no address: refused %v, want ovs", refused)
	}

	steps := []struct {
		what  string
		write func()
	}{
		{"the installation's address", func() {
			rows.put(t, s, rdInstallation, "ovs.address", `"a"`)
		}},
		{"one share changed over the address", func() {
			rows.put(t, s, rdShareScope(2), "ovs.peer", `"p3"`)
		}},
		{"the installation's peer refused", func() {
			rows.put(t, s, rdInstallation, "ovs.peer", "5")
		}},
		{"one share changed under the refused peer", func() {
			rows.put(t, s, rdShareScope(1), "ovs.peer", `"p4"`)
		}},
		{"the installation's peer deleted", func() {
			rows.remove(t, s, entity.SettingKey{Scope: rdInstallation, Key: "ovs.peer"})
		}},
		{"the installation's rows deleted", func() {
			rows.remove(t, s, entity.SettingKey{Scope: rdInstallation, Key: "ovs.address"})
		}},
		{"this node's port", func() {
			rows.put(t, s, rdNodeScope(rdNodeA), "ovn.port", "200")
		}},
		{"another node's port", func() {
			rows.put(t, s, rdNodeScope(rdNodeB), "ovn.port", "201")
		}},
		{"one share changed over the node's port", func() {
			rows.put(t, s, rdShareScope(1), "ovn.host", `"h3"`)
		}},
		{"this node's rows deleted", func() {
			rows.remove(t, s, entity.SettingKey{Scope: rdNodeScope(rdNodeA), Key: "ovn.port"})
		}},
	}

	for _, st := range steps {
		st.write()

		now := advGen(t, s)
		prev, _, _ = advStep(t, st.what, s, table, rdNodeA, prev, at)
		at = now
	}
}

// TestAdvanceKeptSectionListedAgain: the node compares a pass against the
// snapshot it ran, where Keep put back a refused section's last value and a
// held section's old one. The pass did not touch either, yet its changes are
// Diff's from that kept snapshot: the held section's change is listed again,
// and the refused one is still refused.
func TestAdvanceKeptSectionListedAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()
	rows := advRows{}
	nodeA := rdNodeScope(rdNodeA)

	rows.put(t, s, rdInstallation, "srv.port", "80")
	rows.put(t, s, nodeA, "nod.port", "90")
	rows.put(t, s, rdShareScope(1), "shr.port", "81")

	at := advGen(t, s)
	snap1, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	rows.put(t, s, rdInstallation, "srv.port", "70000")
	rows.put(t, s, nodeA, "nod.port", "91")

	now := advGen(t, s)
	snap2, _, refused := advStep(t, "srv refused", s, table, rdNodeA, snap1, at)
	at = now

	if _, ok := refused["srv"]; !ok {
		t.Fatalf("srv refused: refused %v, want srv", refused)
	}

	// What the node runs: srv's last value, and nod held at its old one.
	ran := snap2.Keep("srv", snap1).Keep("nod", snap1)

	rows.put(t, s, rdShareScope(1), "shr.port", "84")

	snap3, pass, refused := advStep(t, "share 1 changed", s, table, rdNodeA, snap2, at)

	if _, ok := refused["srv"]; !ok {
		t.Fatalf("share 1 changed: refused %v, want srv still", refused)
	}

	read, _ := rdRead(t, s.nodes, table, rdNodeA)
	want := settings.Diff(ran, read)

	if !slices.Contains(want, dfChange("nod", "nod.port", settings.Live, nodeA)) {
		t.Fatalf("Diff from the kept snapshot %+v, want nod's port among them", want)
	}

	dfWant(t, "pass.Diff from the kept snapshot", pass.Diff(ran, snap3), want)
}

// TestAdvanceTwoSectionsOneScope: in one pass, one share loses a key of one
// section and gains a key of another, its row count unchanged: both sections
// are rebuilt.
func TestAdvanceTwoSectionsOneScope(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()
	rows := advRows{}

	rows.put(t, s, rdShareScope(1), "shr.port", "81")
	rows.put(t, s, rdShareScope(1), "shr.host", `"h"`)

	at := advGen(t, s)
	prev, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	rows.remove(t, s, entity.SettingKey{Scope: rdShareScope(1), Key: "shr.host"})
	rows.put(t, s, rdShareScope(1), "cred.limit", "3")

	advStep(t, "a key moved between sections", s, table, rdNodeA, prev, at)
}

// TestAdvanceRefusedUntouched: a section refused and untouched by a pass is
// still refused and counted once more per pass; a section refused in two
// share instances kept by one pass counts once.
func TestAdvanceRefusedUntouched(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	m := metrics.New("t", "t")
	table := advTable().WithMetrics(m)

	s.put(t, rdInstallation, "srv.port", "70000")

	series := func(component string) float64 {
		got, _ := mSeries(mGather(t, m), "dittofs_config_refused_total", map[string]string{
			"component": component,
			"reason":    "invalid",
		})

		return got
	}

	var (
		prev *settings.Snapshot
		at   uint64
	)

	for pass, want := range []float64{1, 2} {
		now := advGen(t, s)

		snap, _, refused, err := settings.Advance(context.Background(), s.nodes, table, rdNodeA,
			prev, at)
		if err != nil {
			t.Fatalf("pass %d: Advance: %v", pass+1, err)
		}

		if _, ok := refused["srv"]; !ok {
			t.Fatalf("pass %d: refused %v, want srv", pass+1, refused)
		}

		if got := series("srv"); got != want {
			t.Fatalf("pass %d: config_refused_total{srv} = %v, want %v", pass+1, got, want)
		}

		prev, at = snap, now
	}

	s.put(t, rdShareScope(1), "shr.port", "70000")
	s.put(t, rdShareScope(2), "shr.port", "70001")

	if _, _, refused, err := settings.Advance(context.Background(), s.nodes, table, rdNodeA,
		prev, at); err != nil {
		t.Fatalf("pass 3: Advance: %v", err)
	} else if _, ok := refused["shr"]; !ok {
		t.Fatalf("pass 3: refused %v, want shr", refused)
	}

	if got := series("shr"); got != 1 {
		t.Fatalf("pass 3: config_refused_total{shr} = %v, want 1 for two refused shares", got)
	}

	if got := series("srv"); got != 3 {
		t.Fatalf("pass 3: config_refused_total{srv} = %v, want 3", got)
	}
}

// TestAdvanceBadRowNoPosition: bytes that do not decode, written over a good
// row with no move of the settings generation, are refused as Read refuses
// them, and still once when a share after them changes.
func TestAdvanceBadRowNoPosition(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()

	s.put(t, rdShareScope(1), "shr.port", "81")

	at := advGen(t, s)
	prev, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	s.raw(t, rdShareScope(1), "shr.port", []byte{0xFF})

	if got := advGen(t, s); got != at {
		t.Fatalf("the raw write moved the generation from %d to %d, want no move", at, got)
	}

	prev, _, refused := advStep(t, "the row broken", s, table, rdNodeA, prev, at)

	if _, ok := refused["shr"]; !ok {
		t.Fatalf("the row broken: refused %v, want shr", refused)
	}

	// A share kept after the broken one refuses the broken row once, as
	// Read does, never once more for each kept share that follows it.
	s.put(t, rdShareScope(2), "shr.port", "82")

	advStep(t, "a share after the broken one changed", s, table, rdNodeA, prev, at)
}

// TestAdvanceUnparsedKeyNoSplit: a row whose key does not parse, between two
// rows of one share, does not split the share's rows in two, so an unchanged
// share is not decoded again.
func TestAdvanceUnparsedKeyNoSplit(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	hook := &advHook{
		prefix: "shr",
	}
	table := hook.table(advTable())
	share := rdShareScope(1)

	s.put(t, share, "shr.host", `"h"`)
	s.put(t, share, "shr.port", "81")

	// "shr.i" with no terminator sorts after shr.host and before shr.port.
	k := keys.ID([]byte{keys.KindCFG, byte(entity.ScopeShare)}, share.ID[:])
	s.rawKey(t, append(k, "shr.i"...), rdRow("1", 1))

	var seen []string

	for row, err := range s.nodes.AllSettings(context.Background(), entity.SettingKey{}) {
		switch {
		case err == nil:
			seen = append(seen, row.Key)
		case errors.Is(err, entity.ErrBadRow) && reflect.DeepEqual(row, entity.Setting{}):
			seen = append(seen, "unparsed")
		default:
			t.Fatalf("AllSettings: %v", err)
		}
	}

	if want := []string{"shr.host", "unparsed", "shr.port"}; !slices.Equal(seen, want) {
		t.Fatalf("AllSettings yields %v, want %v", seen, want)
	}

	at := advGen(t, s)
	prev, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	clear(hook.decoded)
	advStep(t, "no write", s, table, rdNodeA, prev, at)

	// advStep's Read decodes the share once; Advance must not.
	if got := hook.decoded[share]; got != 1 {
		t.Fatalf("share decoded %d times by Advance and Read, want once, by Read", got)
	}
}

// TestAdvancePrevUnchanged: Advance changes nothing of the snapshot it
// starts from, which the running components still read.
func TestAdvancePrevUnchanged(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()
	rows := advRows{}

	rows.put(t, s, rdInstallation, "srv.port", "70000")
	rows.put(t, s, rdShareScope(1), "shr.port", "81")
	rows.put(t, s, rdShareScope(2), "ovs.peer", `"p"`)
	rows.put(t, s, rdNodeScope(rdNodeA), "journal.j1.spare_target", "1")

	at := advGen(t, s)
	prev, _, refused := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)
	prevCopy, _ := rdRead(t, s.nodes, table, rdNodeA)

	sections := settings.SectionsForTest(prev)
	scopes := settings.ScopesForTest(prev)
	refusedRows := settings.RefusedRows(refused["srv"])

	stored := make(map[string]bool)
	for prefix := range sections {
		stored[prefix] = prev.Stored(prefix)
	}

	rows.put(t, s, rdShareScope(1), "shr.port", "82")
	rows.put(t, s, rdShareScope(2), "ovs.peer", `"q"`)
	rows.put(t, s, rdShareScope(3), "only.port", "83")
	rows.put(t, s, rdNodeScope(rdNodeA), "journal.j1.spare_target", "2")
	rows.remove(t, s, entity.SettingKey{Scope: rdInstallation, Key: "srv.port"})

	advStep(t, "after the writes", s, table, rdNodeA, prev, at)

	dfWant(t, "Diff(prev's copy, prev)", settings.Diff(prevCopy, prev), nil)
	dfWant(t, "Diff(prev, prev's copy)", settings.Diff(prev, prevCopy), nil)

	if got := settings.SectionsForTest(prev); !maps.Equal(got, sections) {
		t.Fatalf("prev's entries changed: %v, were %v", got, sections)
	}

	if got := settings.ScopesForTest(prev); got != scopes {
		t.Fatalf("prev's scopes %s, were %s", got, scopes)
	}

	if got := settings.RefusedRows(refused["srv"]); !slices.Equal(got, refusedRows) {
		t.Fatalf("prev's refused rows %v, were %v", got, refusedRows)
	}

	for prefix, want := range stored {
		if got := prev.Stored(prefix); got != want {
			t.Fatalf("prev's Stored(%s) = %v, was %v", prefix, got, want)
		}
	}
}

// TestAdvanceRowCountMoved: a delete leaves every row at or below at, and is
// still seen, by the share's row count.
func TestAdvanceRowCountMoved(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()
	rows := advRows{}

	rows.put(t, s, rdShareScope(1), "shr.port", "81")
	rows.put(t, s, rdShareScope(1), "shr.host", `"h"`)

	at := advGen(t, s)
	prev, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	rows.remove(t, s, entity.SettingKey{Scope: rdShareScope(1), Key: "shr.port"})

	read, _ := rdRead(t, s.nodes, table, rdNodeA)

	want := []settings.Change{dfChange("shr", "shr.port", settings.Live, rdShareScope(1))}
	if got := settings.Diff(prev, read); !slices.Equal(got, want) {
		t.Fatalf("Diff after the delete %+v, want %+v", got, want)
	}

	advStep(t, "after the delete", s, table, rdNodeA, prev, at)
}

// TestAdvancePerThing: a per-journal row's change rebuilds that journal, and
// its refusal names that journal alone; another node's journal changes
// nothing, alone or in the pass where one of this node's changes; a journal
// whose row is deleted is gone, as Read has it.
func TestAdvancePerThing(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()
	rows := advRows{}
	nodeA := rdNodeScope(rdNodeA)

	rows.put(t, s, nodeA, "journal.j1.spare_target", "1")
	rows.put(t, s, nodeA, "journal.j2.spare_target", "2")
	rows.put(t, s, rdNodeScope(rdNodeB), "journal.j1.spare_target", "3")

	at := advGen(t, s)
	prev, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	rows.put(t, s, nodeA, "journal.j1.spare_target", `"x"`)

	now := advGen(t, s)
	prev, _, refused := advStep(t, "j1 refused", s, table, rdNodeA, prev, at)
	at = now

	want := []entity.SettingKey{{Scope: nodeA, Key: "journal.j1.spare_target"}}
	if got := settings.RefusedRows(refused["journal"]); !slices.Equal(got, want) {
		t.Fatalf("j1 refused: refused rows %v, want %v", got, want)
	}

	rows.put(t, s, rdNodeScope(rdNodeB), "journal.j1.spare_target", "4")

	now = advGen(t, s)
	prev, _, _ = advStep(t, "another node's journal", s, table, rdNodeA, prev, at)
	at = now

	rows.put(t, s, nodeA, "journal.j2.spare_target", "5")
	rows.put(t, s, nodeA, "journal.j1.spare_target", "6")

	now = advGen(t, s)
	prev, _, _ = advStep(t, "both journals changed", s, table, rdNodeA, prev, at)
	at = now

	rows.put(t, s, nodeA, "journal.j1.spare_target", "7")
	rows.put(t, s, rdNodeScope(rdNodeB), "journal.j9.spare_target", "9")

	now = advGen(t, s)
	prev, _, _ = advStep(t, "both nodes' journals changed", s, table, rdNodeA, prev, at)
	at = now

	rows.remove(t, s, entity.SettingKey{Scope: nodeA, Key: "journal.j2.spare_target"})

	advStep(t, "j2's row deleted", s, table, rdNodeA, prev, at)
}

// errAdvScan is the second page's scan failure.
var errAdvScan = errors.New("kv: the second page did not read")

// TestAdvanceReaderErrorMidWalk: a scan that fails on the walk's second page
// makes Advance return the error and nothing else, as Read does, with the
// previous snapshot unchanged and no refusal counted.
func TestAdvanceReaderErrorMidWalk(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, fault := newAdvStore(t)
	m := metrics.New("t", "t")
	table := advTable().WithMetrics(m)

	s.put(t, rdInstallation, "srv.port", "70000")

	const shares = 300 // more than one 256-row page
	for i := range shares {
		s.put(
			t,
			entity.SettingScope{
				Kind: entity.ScopeShare,
				ID:   [16]byte{byte((i + 1) >> 8), byte(i + 1)},
			},
			"shr.port",
			"81",
		)
	}

	at := advGen(t, s)

	prev, _ := rdRead(t, s.nodes, table, rdNodeA)

	prevCopy, _ := rdRead(t, s.nodes, advTable(), rdNodeA)
	sections := settings.SectionsForTest(prev)

	counted := func() float64 {
		got, _ := mSeries(mGather(t, m), "dittofs_config_refused_total", map[string]string{
			"component": "srv",
			"reason":    "invalid",
		})

		return got
	}
	before := counted()

	s.put(t, rdShareScope(7), "shr.port", "82")

	sched, err := sim.NewSchedule(1, nil, sim.Rule{
		Op:    kvtest.OpScan,
		Key:   keys.Describe([]byte{keys.KindCFG}),
		From:  2,
		Count: 1,
		Action: sim.FaultAction{
			Err: errAdvScan,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	fault.SetFault(sched)

	snap, pass, refused, err := settings.Advance(context.Background(), s.nodes, table, rdNodeA,
		prev, at)
	if !errors.Is(err, errAdvScan) {
		t.Fatalf("Advance over a failed second page: err = %v, want %v", err, errAdvScan)
	}

	if snap != nil || pass != nil || refused != nil {
		t.Fatalf("Advance over a failed second page returned %v, %v, %v, want nothing",
			snap, pass, refused)
	}

	dfWant(t, "Diff(prev's copy, prev)", settings.Diff(prevCopy, prev), nil)

	if got := settings.SectionsForTest(prev); !maps.Equal(got, sections) {
		t.Fatalf("prev's entries changed: %v, were %v", got, sections)
	}

	if got := counted(); got != before {
		t.Fatalf("config_refused_total{srv} = %v after the failed pass, want %v", got, before)
	}
}

// advMarshals counts the json encodings of advCounted values.
var advMarshals atomic.Int64

// advCounted is a port whose json encoding is counted.
type advCounted uint16

func (c advCounted) MarshalJSON() ([]byte, error) {
	advMarshals.Add(1)

	return json.Marshal(uint16(c))
}

type advCountedSection struct {
	Port advCounted `json:"port" class:"live"`
}

func (advCountedSection) Validate() error {
	return nil
}

// advThingMarshals counts the json encodings of advCountedThing values.
var advThingMarshals atomic.Int64

// advCountedThing is a per-thing port whose json encoding is counted apart
// from advCounted's.
type advCountedThing uint16

func (c advCountedThing) MarshalJSON() ([]byte, error) {
	advThingMarshals.Add(1)

	return json.Marshal(uint16(c))
}

type advCountedThingSection struct {
	Port advCountedThing `json:"port" class:"live"`
}

func (advCountedThingSection) Validate() error {
	return nil
}

// TestPassDiffNarrows: the pass encodes no value of a section it did not
// rebuild, and of one share's change only that share's values, a quarter of
// what Diff encodes over four shares, with the same changes, in a section of
// one value per share and in one of one thing per share alike.
func TestPassDiffNarrows(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const shares = 4

	s, _ := newAdvStore(t)

	table := append(advTable(),
		settings.Of("cnt", settings.At(entity.ScopeShare), advCountedSection{}),
		settings.Of("cntt", settings.PerThing(entity.ScopeShare, "thing"),
			advCountedThingSection{}))
	rows := advRows{}

	for b := byte(1); b <= shares; b++ {
		rows.put(t, s, rdShareScope(b), "cnt.port", "1"+strconv.Itoa(int(b)))
		rows.put(t, s, rdShareScope(b), "cntt.t1.port", "2"+strconv.Itoa(int(b)))
	}

	at := advGen(t, s)
	prev, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	// quarter is a pass that encoded one share's values of the four Diff
	// encoded.
	quarter := func(pass, diff int64) bool {
		return pass > 0 && pass*shares == diff
	}
	none := func(pass, _ int64) bool {
		return pass == 0
	}

	steps := []struct {
		what  string
		write func()
		want  func(pass, diff int64) bool
		thing func(pass, diff int64) bool
	}{
		{"another section changed", func() {
			rows.put(t, s, rdInstallation, "srv.port", "80")
		}, none, none},
		{"one share changed", func() {
			rows.put(t, s, rdShareScope(2), "cnt.port", "99")
		}, quarter, quarter},
		{"one share's thing changed", func() {
			rows.put(t, s, rdShareScope(3), "cntt.t1.port", "98")
		}, quarter, quarter},
	}

	for _, st := range steps {
		st.write()

		now := advGen(t, s)

		snap, pass, _, err := settings.Advance(context.Background(), s.nodes, table, rdNodeA,
			prev, at)
		if err != nil {
			t.Fatalf("%s: Advance: %v", st.what, err)
		}

		read, _ := rdRead(t, s.nodes, table, rdNodeA)

		advMarshals.Store(0)
		advThingMarshals.Store(0)

		got := pass.Diff(prev, snap)
		byPass, thingsByPass := advMarshals.Swap(0), advThingMarshals.Swap(0)
		want := settings.Diff(prev, read)
		byDiff, thingsByDiff := advMarshals.Load(), advThingMarshals.Load()

		dfWant(t, st.what, got, want)

		if !st.want(byPass, byDiff) {
			t.Fatalf("%s: pass.Diff encoded %d counted values, Diff %d", st.what, byPass, byDiff)
		}

		if !st.thing(thingsByPass, thingsByDiff) {
			t.Fatalf("%s: pass.Diff encoded %d counted thing values, Diff %d",
				st.what, thingsByPass, thingsByDiff)
		}

		prev, at = snap, now
	}
}

// TestPassDiffFromAnOlderSnapshot: against a snapshot older than the pass's
// previous one, a section the pass rebuilt in part is compared whole, so a
// share that changed in an earlier pass is listed with the one this pass
// rebuilt, as Diff lists them; a nil pass is Diff, and so is a nil cur.
func TestPassDiffFromAnOlderSnapshot(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()
	rows := advRows{}

	rows.put(t, s, rdShareScope(1), "shr.port", "80")
	rows.put(t, s, rdShareScope(2), "shr.port", "80")

	at := advGen(t, s)
	older, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

	rows.put(t, s, rdShareScope(2), "shr.port", "81")

	now := advGen(t, s)
	prev, _, _ := advStep(t, "share 2 changed", s, table, rdNodeA, older, at)
	at = now

	rows.put(t, s, rdShareScope(1), "shr.port", "82")

	cur, pass, _ := advStep(t, "share 1 changed", s, table, rdNodeA, prev, at)

	want := settings.Diff(older, cur)
	if len(want) != 2 {
		t.Fatalf("Diff(older, cur) listed %v, want both shares' port", want)
	}

	dfWant(t, "pass.Diff(older, cur)", pass.Diff(older, cur), want)

	var none *settings.Pass
	dfWant(t, "a nil pass's Diff(older, cur)", none.Diff(older, cur), want)
	dfWant(t, "pass.Diff(older, nil)", pass.Diff(older, nil), settings.Diff(older, nil))
}

// TestAdvanceFallsBack: a previous snapshot built for another node is a
// first pass, and a section the previous snapshot does not hold is built and
// listed whole.
func TestAdvanceFallsBack(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s, _ := newAdvStore(t)
	table := advTable()

	s.put(t, rdInstallation, "srv.port", "80")
	s.put(t, rdShareScope(1), "shr.port", "81")
	s.put(t, rdNodeScope(rdNodeA), "nod.port", "82")
	s.put(t, rdNodeScope(rdNodeB), "nod.port", "83")

	at := advGen(t, s)

	other, _, _ := advStep(t, "node B's pass", s, table, rdNodeB, nil, 0)
	advStep(t, "node A from node B's snapshot", s, table, rdNodeA, other, at)

	short, _, _ := advStep(t, "two sections", s, table[:2], rdNodeA, nil, 0)
	advStep(t, "every section from two", s, table, rdNodeA, short, at)
}

// TestPassDiffNarrowedCostsTheChangedShares: a pass that rebuilt one share
// visits that share alone, so its Diff allocates the same at 10 shares as at
// 200 and lists that share's change only. Catches a section's every instance
// visited before the rebuilt ones are picked out.
func TestPassDiffNarrowedCostsTheChangedShares(t *testing.T) {
	prof.Watch(t, prof.Options{})

	allocs := func(shares int) float64 {
		s, _ := newAdvStore(t)
		table := advTable()
		rows := advRows{}

		for b := 1; b <= shares; b++ {
			rows.put(t, s, rdShareScope(byte(b)), "shr.port", "80")
		}

		at := advGen(t, s)
		prev, _, _ := advStep(t, "the first pass", s, table, rdNodeA, nil, 0)

		rows.put(t, s, rdShareScope(2), "shr.port", "81")

		cur, pass, _ := advStep(t, "share 2 changed", s, table, rdNodeA, prev, at)

		dfWant(t, fmt.Sprintf("pass.Diff at %d shares", shares), pass.Diff(prev, cur),
			[]settings.Change{{
				Section: "shr",
				Key:     "shr.port",
				Class:   settings.Live,
				Scope:   rdShareScope(2),
			}})

		return fewestAllocs(func() {
			pass.Diff(prev, cur)
		})
	}

	if few, many := allocs(10), allocs(200); few != many {
		t.Fatalf("pass.Diff of one changed share allocates %v times at 10 shares "+
			"and %v at 200, want the same", few, many)
	}
}

// fewestAllocs is the fewest allocations of one run of f in 50. The race
// detector makes sync.Pool drop items at random, so an average of runs moves
// by one or two allocations; the fewest is the run where the pools kept all.
func fewestAllocs(f func()) float64 {
	fewest := testing.AllocsPerRun(1, f)
	for range 49 {
		fewest = min(fewest, testing.AllocsPerRun(1, f))
	}

	return fewest
}
