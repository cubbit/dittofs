//go:build linux

package fuzz

import (
	"io"
	"maps"
	"reflect"
	"strings"
	"testing"
)

// A drawn set is deterministic, inside the domain and satisfies every
// option's Needs, for both protocols; and some round draws one at all.
func TestGeneratorV2DrawsMountOptions(t *testing.T) {
	for _, proto := range []string{"smb", "nfs"} {
		pr, err := ProtocolFor(proto)
		if err != nil {
			t.Fatal(err)
		}
		drawn := 0
		for round := uint64(1); round <= 1000; round++ {
			p, err := Generate(proto, 2, round)
			if err != nil {
				t.Fatalf("%s round %d: %v", proto, round, err)
			}
			q, err := Generate(proto, 2, round)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(p.MountOptions, q.MountOptions) {
				t.Fatalf("%s round %d is not deterministic: %v then %v", proto, round, p.MountOptions, q.MountOptions)
			}
			eff := pr.Effective(p.MountOptions)
			for k, v := range p.MountOptions {
				if !pr.HasMountValue(k, v) {
					t.Fatalf("%s round %d draws %s=%s outside the domain", proto, round, k, v)
				}
				if o := pr.MountOption(k); o != nil && o.Needs != nil && !o.Needs(eff) {
					t.Fatalf("%s round %d draws %s=%s though Needs rejects %v", proto, round, k, v, eff)
				}
			}
			// A generated plan still formats and parses back with its options.
			rp, err := ParsePlan(strings.NewReader(p.Format()))
			if err != nil {
				t.Fatalf("%s round %d: parse: %v", proto, round, err)
			}
			if !maps.Equal(p.MountOptions, rp.MountOptions) {
				t.Fatalf("%s round %d: options did not round-trip: %v then %v", proto, round, p.MountOptions, rp.MountOptions)
			}
			if len(p.MountOptions) > 0 {
				drawn++
			}
		}
		if drawn == 0 {
			t.Fatalf("%s: no round in 1..1000 drew an option", proto)
		}
	}
}

// Drawing options does not move a single step: round N has gen 1's tree and
// steps in gen 2, so a gen-2-only divergence is the mount's.
func TestGeneratorV2KeepsV1Steps(t *testing.T) {
	for _, proto := range []string{"smb", "nfs"} {
		for round := uint64(1); round <= 200; round++ {
			p1, err := Generate(proto, 1, round)
			if err != nil {
				t.Fatal(err)
			}
			p2, err := Generate(proto, 2, round)
			if err != nil {
				t.Fatal(err)
			}
			if p1.Root != p2.Root || !reflect.DeepEqual(p1.Tree, p2.Tree) || !reflect.DeepEqual(p1.Steps, p2.Steps) {
				t.Fatalf("%s round %d: gen 2 changed the plan", proto, round)
			}
		}
	}
}

// Rounds within one MountEpoch share a drawn set, so a run remounts once per
// epoch; the next epoch draws again.
func TestMountEpochGroupsRounds(t *testing.T) {
	pr, _ := ProtocolFor("smb")
	for base := uint64(0); base < 100; base += MountEpoch {
		want := drawMountOptions(pr, base)
		for r := base; r < base+MountEpoch; r++ {
			if got := drawMountOptions(pr, r); !maps.Equal(got, want) {
				t.Fatalf("round %d: options %v, epoch %d has %v", r, got, base, want)
			}
		}
	}
}

// A drawn value replaces the fixed one: the base token with the same key is
// dropped, a negated flag emits nothing, and a renamed token (noac/ac) swaps
// cleanly.
func TestMergeMountOptions(t *testing.T) {
	base := []string{"vers=3.1.1", "cache=none", "nolease", "nohandlecache", "actimeo=0", "rsize=1048576", "noperm"}
	got := strings.Join(MergeMountOptions(base, smbProtocol.MountEdits(map[string]string{
		"cache": "strict", "nolease": "no", "vers": "2.1", "rsize": "4096",
	})), ",")
	for _, want := range []string{"cache=strict", "vers=2.1", "rsize=4096"} {
		if !strings.Contains(","+got+",", ","+want+",") {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	for _, gone := range []string{"cache=none", "nolease", "vers=3.1.1", "rsize=1048576"} {
		if strings.Contains(","+got+",", ","+gone+",") {
			t.Errorf("%s survived in %s", gone, got)
		}
	}

	nfs := []string{"noac", "lookupcache=none", "sync", "local_lock=none"}
	got = strings.Join(MergeMountOptions(nfs, nfsProtocol.MountEdits(map[string]string{
		"ac": "yes", "sync": "no", "lookupcache": "all",
	})), ",")
	for _, want := range []string{"ac", "lookupcache=all", "async"} {
		if !strings.Contains(","+got+",", ","+want+",") {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	for _, gone := range []string{"noac", "lookupcache=none", "sync"} {
		if strings.Contains(","+got+",", ","+gone+",") {
			t.Errorf("%s survived in %s", gone, got)
		}
	}
}

type mountHooks struct {
	n    int
	err  error
	last map[string]string
}

func (mountHooks) CleanRef(string) error            { return nil }
func (mountHooks) CleanDut(string) error            { return nil }
func (mountHooks) ResetDut(map[string]string) error { return nil }
func (mountHooks) DutAlive() (bool, string)         { return true, "" }
func (mountHooks) Ticket(string, string) error      { return nil }
func (h *mountHooks) Remount(opts map[string]string) error {
	h.n++
	h.last = opts
	return h.err
}

// EnsureMount remounts only when the set changes, and a refused mount puts
// the fixed set back.
func TestEnsureMountRemountsOnlyOnChange(t *testing.T) {
	h := &mountHooks{}
	r := &Runner{hooks: h}
	opts := map[string]string{"cache": "strict"}
	if err := r.EnsureMount(opts); err != nil {
		t.Fatal(err)
	}
	if h.n != 1 || !maps.Equal(h.last, opts) {
		t.Fatalf("first mount: %d remounts, last %v", h.n, h.last)
	}
	if err := r.EnsureMount(opts); err != nil {
		t.Fatal(err)
	}
	if h.n != 1 {
		t.Fatalf("same set remounted: %d", h.n)
	}
	if err := r.EnsureMount(nil); err != nil {
		t.Fatal(err)
	}
	if h.n != 2 || h.last != nil {
		t.Fatalf("changed set: %d remounts, last %v", h.n, h.last)
	}
}

func TestRefusedMountRestoresFixedSet(t *testing.T) {
	h := &mountHooks{err: io.ErrUnexpectedEOF}
	r := &Runner{hooks: h}
	if err := r.EnsureMount(map[string]string{"cache": "loose"}); err == nil {
		t.Fatal("a refused mount was accepted")
	}
	if h.n != 2 || h.last != nil {
		t.Fatalf("%d remounts, last %v; want the refused one and a restore of nil", h.n, h.last)
	}
	if r.MountedOptions() != nil {
		t.Fatalf("mounted options %v after a refused mount", r.MountedOptions())
	}
}

// A known entry with a where only excuses its signature under that option
// set; the same signature under another set stays a finding.
func TestKnownWhere(t *testing.T) {
	k := &Known{Entries: []KnownEntry{
		{Signature: "open:errno:EACCES/OK", Reason: "v2.1 only", Issue: "#1", Where: map[string]string{"vers": "2.1"}},
	}}
	for _, mine := range []map[string]string{
		{"vers": "2.1", "cache": "none"},
		// Where scopes by the options it names, so another cache value under
		// the same vers is still that entry's.
		{"vers": "2.1", "cache": "strict"},
	} {
		if !k.Match("open:errno:EACCES/OK", mine) {
			t.Errorf("the entry did not match its own vers: %v", mine)
		}
	}
	if k.Match("open:errno:EACCES/OK", map[string]string{"vers": "3.1.1", "cache": "none"}) {
		t.Error("the entry matched another vers")
	}
}

// A caching client makes one mtime relation time-dependent: a look with no
// write may see advanced or unchanged. That alone becomes a note; without
// caching it stays a divergence, and a go-back is never excused.
func TestCachingMtimeIsANote(t *testing.T) {
	s := Step{Op: "stat", Args: map[string]string{"path": "f0"}}
	f := func(mtime int64) *StatOut {
		return &StatOut{Type: "file", Size: 1, Nlink: 1, Perm: 0o644, UID: 1, GID: 1, Mtime: mtime}
	}
	look := func(c *comparer) (*Divergence, []string) {
		c.compareStat(s, "f0", f(100), f(100))
		return c.compareStat(s, "f0", f(200), f(100))
	}
	if dv, notes := look(newComparer("smb", "sd", testResolver(), map[string]string{"cache": "strict"})); dv != nil || len(notes) == 0 {
		t.Fatalf("caching: diverge %v, notes %v; want a note", dv, notes)
	}
	if dv, _ := look(newComparer("smb", "sd", testResolver())); dv == nil {
		t.Fatal("without caching the advance must diverge")
	}
	// A go-back is not a caching artefact.
	c := newComparer("smb", "sd", testResolver(), map[string]string{"cache": "strict"})
	c.compareStat(s, "f0", f(100), f(100))
	if dv, _ := c.compareStat(s, "f0", f(50), f(100)); dv == nil {
		t.Fatal("a go-back was excused as caching")
	}
}

type divergeAlways struct{ sig string }

func (d divergeAlways) Run(p *Plan) *Result {
	return &Result{Plan: p, Diverge: &Divergence{Sig: d.sig}}
}

// The minimiser returns the mount options to the fixed set when the round
// diverges the same way without them.
func TestMinimizeDropsMountOptions(t *testing.T) {
	p := &Plan{Proto: "smb", Gen: 2, Round: 1, Root: "open",
		MountOptions: map[string]string{"cache": "strict", "vers": "2.1"},
		Steps:        []Step{{User: "alice", Op: "stat", Args: map[string]string{"path": "f0"}}, {User: "bob", Op: "stat", Args: map[string]string{"path": "f1"}}}}
	first := &Result{Plan: p, Diverge: &Divergence{Sig: "stat:size"}}
	m := Minimize(divergeAlways{"stat:size"}, first, io.Discard)
	if len(m.Plan.MountOptions) != 0 {
		t.Fatalf("options survived minimisation: %v", m.Plan.MountOptions)
	}
}
