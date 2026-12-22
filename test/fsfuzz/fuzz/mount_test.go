//go:build linux

package fuzz

import (
	"errors"
	"fmt"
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

// Generator 3 draws gen 2's options plus the SMB dialect: every set is
// deterministic, inside the domain and satisfies each option's Needs.
func TestGeneratorV3DrawsMountOptions(t *testing.T) {
	for _, proto := range []string{"smb", "nfs"} {
		pr, err := ProtocolFor(proto)
		if err != nil {
			t.Fatal(err)
		}
		for round := uint64(1); round <= 1000; round++ {
			p, err := Generate(proto, 3, round)
			if err != nil {
				t.Fatalf("%s round %d: %v", proto, round, err)
			}
			q, err := Generate(proto, 3, round)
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
			rp, err := ParsePlan(strings.NewReader(p.Format()))
			if err != nil {
				t.Fatalf("%s round %d: parse: %v", proto, round, err)
			}
			if !maps.Equal(p.MountOptions, rp.MountOptions) {
				t.Fatalf("%s round %d: options did not round-trip: %v then %v", proto, round, p.MountOptions, rp.MountOptions)
			}
		}
	}
}

// Generator 3 has generator 1's tree and steps, so a gen-3-only divergence is
// the mount's.
func TestGeneratorV3KeepsV1Steps(t *testing.T) {
	for _, proto := range []string{"smb", "nfs"} {
		for round := uint64(1); round <= 200; round++ {
			p1, err := Generate(proto, 1, round)
			if err != nil {
				t.Fatal(err)
			}
			p3, err := Generate(proto, 3, round)
			if err != nil {
				t.Fatal(err)
			}
			if p1.Root != p3.Root || !reflect.DeepEqual(p1.Tree, p3.Tree) || !reflect.DeepEqual(p1.Steps, p3.Steps) {
				t.Fatalf("%s round %d: gen 3 changed the plan", proto, round)
			}
		}
	}
}

// Every older SMB dialect is reachable, and generator 2 never draws the
// dialect it was released without.
func TestGeneratorV3DrawsEveryDialect(t *testing.T) {
	if LatestGen < 3 {
		t.Fatalf("LatestGen = %d, want at least 3 so the default run draws the dialect", LatestGen)
	}
	seen := map[string]bool{}
	for round := uint64(1); round <= 5000; round++ {
		p, err := Generate("smb", 3, round)
		if err != nil {
			t.Fatal(err)
		}
		if v := p.MountOptions["vers"]; v != "" {
			seen[v] = true
		}
	}
	for _, want := range []string{"2.1", "3.0", "3.02"} {
		if !seen[want] {
			t.Errorf("vers=%s never drawn in 5000 rounds (saw %v)", want, seen)
		}
	}
	for round := uint64(1); round <= 2000; round++ {
		p, err := Generate("smb", 2, round)
		if err != nil {
			t.Fatal(err)
		}
		if v, ok := p.MountOptions["vers"]; ok {
			t.Fatalf("gen 2 round %d drew vers=%s", round, v)
		}
	}
}

// A sealed mount needs SMB3: seal=yes is invalid with 2.1, valid from 3.0,
// and no generated round pairs them.
func TestSealNeedsSMB3(t *testing.T) {
	pr, err := ProtocolFor("smb")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		opts map[string]string
		want bool
	}{
		{map[string]string{"vers": "2.1", "seal": "yes"}, false},
		{map[string]string{"vers": "3.0", "seal": "yes"}, true},
		{map[string]string{"vers": "3.02", "seal": "yes"}, true},
		{map[string]string{"vers": "2.1", "seal": "no"}, true},
		{map[string]string{"seal": "yes"}, true},
	} {
		if got := pr.ValidMountOptions(c.opts); got != c.want {
			t.Errorf("ValidMountOptions(%v) = %v, want %v", c.opts, got, c.want)
		}
	}
	for round := uint64(1); round <= 5000; round++ {
		p, err := Generate("smb", 3, round)
		if err != nil {
			t.Fatal(err)
		}
		if p.MountOptions["vers"] == "2.1" && p.MountOptions["seal"] == "yes" {
			t.Fatalf("round %d drew seal with SMB 2.1: %v", round, p.MountOptions)
		}
	}
}

// Rounds within one MountEpoch share a drawn set, so a run remounts once per
// epoch; the next epoch draws again.
func TestMountEpochGroupsRounds(t *testing.T) {
	pr, _ := ProtocolFor("smb")
	for base := uint64(0); base < 100; base += MountEpoch {
		want := drawMountOptions(pr, LatestGen, base)
		for r := base; r < base+MountEpoch; r++ {
			if got := drawMountOptions(pr, LatestGen, r); !maps.Equal(got, want) {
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
		"cache": "strict", "nolease": "no", "rsize": "4096",
	})), ",")
	for _, want := range []string{"cache=strict", "rsize=4096"} {
		if !strings.Contains(","+got+",", ","+want+",") {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	for _, gone := range []string{"cache=none", "nolease", "rsize=1048576"} {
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

// mountState decides a remount from what it believes is mounted.
func TestMountState(t *testing.T) {
	var m mountState
	if !m.needs(nil) {
		t.Fatal("the first mount was skipped")
	}
	m.done(map[string]string{"cache": "strict"})
	if m.needs(map[string]string{"cache": "strict"}) {
		t.Fatal("the same set was remounted")
	}
	if !m.needs(nil) {
		t.Fatal("a changed set was not remounted")
	}
	m.unknown()
	if !m.needs(map[string]string{"cache": "strict"}) {
		t.Fatal("an unknown mount was trusted")
	}
	if m.current() != nil {
		t.Fatalf("current %v, want nil after unknown", m.current())
	}
}

// A mount error names its side only when it is a MountError.
func TestMountRefusalSide(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &MountError{Side: SideDut, Err: errors.New("bad option")})
	if side, ok := mountRefusalSide(err); !ok || side != SideDut {
		t.Fatalf("side %q, ok %v; want dut", side, ok)
	}
	if _, ok := mountRefusalSide(errors.New("plain")); ok {
		t.Fatal("a plain error named a side")
	}
}

// The shrink candidates are ordered by option name and skip a set that
// breaks a Needs rule, so a replay reports the same minimal set.
func TestMountOptionShrinksAreDeterministic(t *testing.T) {
	p := &Plan{Proto: "smb", MountOptions: map[string]string{"rsize": "4096", "cache": "strict"}}
	got := mountOptionShrinks(p)
	if len(got) != 2 {
		t.Fatalf("%d candidates, want 2", len(got))
	}
	if _, ok := got[0].MountOptions["cache"]; ok {
		t.Fatal("the first candidate did not drop the first sorted option")
	}
	if _, ok := got[1].MountOptions["rsize"]; ok {
		t.Fatal("the second candidate did not drop the second sorted option")
	}

	q := &Plan{Proto: "nfs", MountOptions: map[string]string{"ac": "yes", "sync": "no"}}
	sh := mountOptionShrinks(q)
	if len(sh) != 1 || sh[0].MountOptions["ac"] != "yes" {
		t.Fatalf("candidates %v; want only the one that keeps ac and drops sync", sh)
	}
}

// A known entry with a where only excuses its signature under that option
// set; the same signature under another set stays a finding.
func TestKnownWhere(t *testing.T) {
	k := &Known{Entries: []KnownEntry{
		{Signature: "open:errno:EACCES/OK", Reason: "cached writes only", Issue: "#1", Where: map[string]string{"cache": "strict"}},
	}}
	for _, mine := range []map[string]string{
		{"cache": "strict", "rsize": "1048576"},
		// Where scopes by the options it names, so another rsize under the
		// same cache is still that entry's.
		{"cache": "strict", "rsize": "4096"},
	} {
		if !k.Match("open:errno:EACCES/OK", mine) {
			t.Errorf("the entry did not match its own cache: %v", mine)
		}
	}
	if k.Match("open:errno:EACCES/OK", map[string]string{"cache": "none", "rsize": "1048576"}) {
		t.Error("the entry matched another cache value")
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
	// wrote records a write, which the first look observes; the second look
	// then has no write since it, so only a flush can explain a difference.
	wrote := func(c *comparer) {
		c.slotPath["s"] = "f0"
		c.markWrites(Step{Op: "pwrite", Args: map[string]string{"slot": "s"}})
		c.compareStat(s, "f0", f(100), f(100))
	}
	look := func(c *comparer) (*Divergence, []string) {
		wrote(c)
		return c.compareStat(s, "f0", f(200), f(100))
	}
	if dv, notes := look(newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})); dv != nil || len(notes) == 0 {
		t.Fatalf("caching: diverge %v, notes %v; want a note", dv, notes)
	}
	if dv, _ := look(newComparer("smb", "sd", testResolver())); dv == nil {
		t.Fatal("without caching the advance must diverge")
	}
	// A write since the last look makes the advance the server's fact.
	c := newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	wrote(c)
	c.dirty["f0"] = true
	if dv, _ := c.compareStat(s, "f0", f(200), f(100)); dv == nil {
		t.Fatal("a write since the last look was excused as caching")
	}
	// A go-back is not a caching artefact.
	c = newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	wrote(c)
	if dv, _ := c.compareStat(s, "f0", f(50), f(100)); dv == nil {
		t.Fatal("a go-back was excused as caching")
	}
	// A path never written cannot be a flush-timing difference.
	c = newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	c.compareStat(s, "f0", f(100), f(100))
	if dv, _ := c.compareStat(s, "f0", f(200), f(100)); dv == nil {
		t.Fatal("an unwritten path's advance was excused")
	}
}

func TestParseRefusesImpossibleMountOptions(t *testing.T) {
	for _, line := range []string{
		"# fsfuzz plan proto=nfs gen=2 round=1 root=open mount-options=sync=no\n",
		"# fsfuzz plan gen=2 round=1 root=open mount-options=cache=\n",
		"# fsfuzz plan gen=2 round=1 root=open mount-options=vers=3.0\n",
		"# fsfuzz plan gen=3 round=1 root=open mount-options=seal=yes,vers=2.1\n",
	} {
		if _, err := ParsePlan(strings.NewReader(line)); err == nil {
			t.Errorf("%q was accepted", strings.TrimSpace(line))
		}
	}
	// An explicit default is a no-op and stays valid.
	if _, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=nfs gen=2 round=1 root=open mount-options=sync=yes\n")); err != nil {
		t.Errorf("sync=yes was refused: %v", err)
	}
	// A generator that can draw the dialect accepts it.
	if _, err := ParsePlan(strings.NewReader("# fsfuzz plan gen=3 round=1 root=open mount-options=vers=3.02\n")); err != nil {
		t.Errorf("gen 3 vers=3.02 was refused: %v", err)
	}
}

// A DUT refusal is a divergence only while its liveness is known and it is
// alive, and a scoped known entry excuses it; anything else is a round that
// could not run.
func TestClassifyMountFailure(t *testing.T) {
	eff := map[string]string{"cache": "strict"}
	refuse := &MountError{Side: SideDut, Err: errors.New("bad option")}
	if d, _ := classifyMountFailure(refuse, true, true, nil, eff); d == nil || d.Sig != "mount:refused" {
		t.Fatalf("diverge %v; want mount:refused", d)
	}
	if d, _ := classifyMountFailure(refuse, true, false, nil, eff); d != nil {
		t.Fatal("a dead DUT was reported as a refusal")
	}
	if d, _ := classifyMountFailure(refuse, false, true, nil, eff); d != nil {
		t.Fatal("a refusal on a fixture without liveness was reported")
	}
	known := &Known{Entries: []KnownEntry{{Signature: "mount:refused", Reason: "r", Issue: "#1",
		Where: map[string]string{"cache": "strict"}}}}
	if _, isKnown := classifyMountFailure(refuse, true, true, known, eff); !isKnown {
		t.Fatal("a scoped known entry did not excuse the refusal")
	}
	if _, isKnown := classifyMountFailure(refuse, true, true, known, map[string]string{"cache": "none"}); isKnown {
		t.Fatal("the known entry excused another option set")
	}
}

// A copy destination and a directory whose entries changed are "written" for
// the caching rule: a server that does not advance their mtime stays a
// divergence, not a note.
func TestCachingDoesNotExcuseWritesToOtherPaths(t *testing.T) {
	f := func(mtime int64) *StatOut {
		return &StatOut{Type: "file", Size: 1, Nlink: 1, Perm: 0o644, UID: 1, GID: 1, Mtime: mtime}
	}
	c := newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	dst := Step{Op: "stat", Args: map[string]string{"path": "d0/dst"}}
	c.compareStat(dst, "d0/dst", f(100), f(100))
	c.slotPath["src"] = "d0/src"
	c.slotPath["dst"] = "d0/dst"
	c.markWrites(Step{Op: "copy_file_range", Args: map[string]string{"slot": "src", "slot2": "dst"}})
	if dv, _ := c.compareStat(dst, "d0/dst", f(200), f(100)); dv == nil {
		t.Fatal("a server that did not advance a copy destination's mtime was excused")
	}

	c = newComparer("nfs", "", testResolver(), map[string]string{"ac": "yes"})
	dir := Step{Op: "stat", Args: map[string]string{"path": "d0"}}
	dirStat := func(mtime int64) *StatOut {
		return &StatOut{Type: "dir", Size: 1, Nlink: 2, Perm: 0o755, UID: 1, GID: 1, Mtime: mtime}
	}
	c.compareStat(dir, "d0", dirStat(100), dirStat(100))
	c.markWrites(Step{Op: "mkdir", Args: map[string]string{"path": "d0/x"}})
	if dv, _ := c.compareStat(dir, "d0", dirStat(200), dirStat(100)); dv == nil {
		t.Fatal("a server that did not advance a directory's mtime was excused")
	}
}

// A write through one hard-link name keeps a look at another strict, even
// when the two names were never looked at together.
func TestCachingTracksHardLinkNames(t *testing.T) {
	f := func(mtime int64) *StatOut {
		return &StatOut{Type: "file", Size: 1, Nlink: 2, Perm: 0o644, UID: 1, GID: 1, Mtime: mtime}
	}
	c := newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	b := Step{Op: "stat", Args: map[string]string{"path": "b"}}
	c.compareStat(b, "b", f(100), f(100))
	c.addLink("a", "b")
	c.slotPath["a"] = "a"
	c.markWrites(Step{Op: "pwrite", Args: map[string]string{"slot": "a"}})
	if dv, _ := c.compareStat(b, "b", f(200), f(100)); dv == nil {
		t.Fatal("a write through the other hard link was excused")
	}

	// Three names: linking a-b after a-c must make b and c one object too.
	c = newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	cc := Step{Op: "stat", Args: map[string]string{"path": "c"}}
	c.compareStat(cc, "c", f(100), f(100))
	c.addLink("a", "c")
	c.addLink("a", "b")
	c.slotPath["b"] = "b"
	c.markWrites(Step{Op: "pwrite", Args: map[string]string{"slot": "b"}})
	if dv, _ := c.compareStat(cc, "c", f(200), f(100)); dv == nil {
		t.Fatal("a write through b was excused at c")
	}
}

// A rename carries the write mark to the new name: the moved file's mtime
// must still be the server's fact.
func TestRenameKeepsWriteMark(t *testing.T) {
	f := func(mtime int64) *StatOut {
		return &StatOut{Type: "file", Size: 1, Nlink: 1, Perm: 0o644, UID: 1, GID: 1, Mtime: mtime}
	}
	c := newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	c.seed("f0", "mtime", 0)
	c.slotPath["s"] = "f0"
	c.markWrites(Step{Op: "pwrite", Args: map[string]string{"slot": "s"}})
	c.move("f0", "d0/f0")
	s := Step{Op: "stat", Args: map[string]string{"path": "d0/f0"}}
	if dv, _ := c.compareStat(s, "d0/f0", f(20_000_000), f(0)); dv == nil {
		t.Fatal("a rename dropped the write mark")
	}
}

// NFS exports a case-sensitive filesystem: a look at F0 must not clear f0's
// write mark.
func TestNFSCaseNamesAreDistinct(t *testing.T) {
	c := newComparer("nfs", "", testResolver(), map[string]string{"ac": "yes"})
	c.written["f0"] = true
	c.dirty["f0"] = true
	if c.takeDirty("F0") {
		t.Fatal("an NFS case variant was taken as the written name")
	}
	if !c.takeDirty("f0") {
		t.Fatal("f0's own write mark was lost")
	}
}

// Forgetting a name drops its marks on SMB (names fold) but not on NFS,
// where F0 and f0 are different files.
func TestForgetUsesTheProtocolCaseRule(t *testing.T) {
	nfs := newComparer("nfs", "", testResolver())
	nfs.dirty["f0"] = true
	nfs.forget("F0")
	if !nfs.dirty["f0"] {
		t.Fatal("NFS forgot an unrelated case variant's write")
	}
	smb := newComparer("smb", "sd", testResolver())
	smb.dirty["f0"] = true
	smb.forget("F0")
	if smb.dirty["f0"] {
		t.Fatal("SMB kept a case alias's write mark")
	}
}

// A namespace step keeps the next look strict but does not claim the path
// had data written, so a flush cannot explain its mtime.
func TestNamespaceStepsAreNotWrites(t *testing.T) {
	c := newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	c.markWrites(Step{Op: "mkdir", Args: map[string]string{"path": "d0/x"}})
	if !c.takeDirty("d0") {
		t.Fatal("a directory whose entry was created is not strict")
	}
	if c.wasWritten("d0") {
		t.Fatal("a namespace step counted as a data write")
	}
}

// Creation and explicit times keep a look strict but are not data writes.
func TestCreateAndUtimeAreNotWrites(t *testing.T) {
	c := newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	c.markWrites(Step{Op: "open", Args: map[string]string{"path": "d0/new", "flags": "O_CREAT|O_EXCL"}})
	if !c.takeDirty("d0/new") {
		t.Fatal("a created file's next look is not strict")
	}
	if c.wasWritten("d0/new") {
		t.Fatal("a create counted as a data write")
	}
	c.markWrites(Step{Op: "utimensat", Args: map[string]string{"path": "d0/new", "mtime": "now"}})
	if !c.takeDirty("d0/new") {
		t.Fatal("utimensat's next look is not strict")
	}
	if c.wasWritten("d0/new") {
		t.Fatal("utimensat counted as a data write")
	}
}

// A hard-link group survives a rename whose name has upper case on SMB.
func TestHardLinkGroupSurvivesCaseFoldedRename(t *testing.T) {
	f := func(mtime int64) *StatOut {
		return &StatOut{Type: "file", Size: 1, Nlink: 2, Perm: 0o644, UID: 1, GID: 1, Mtime: mtime}
	}
	c := newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	c.addLink("a", "F1")
	c.move("F1", "g")
	c.seed("g", "mtime", 0)
	c.slotPath["a"] = "a"
	c.markWrites(Step{Op: "pwrite", Args: map[string]string{"slot": "a"}})
	s := Step{Op: "stat", Args: map[string]string{"path": "g"}}
	if dv, _ := c.compareStat(s, "g", f(2_000_000_000), f(0)); dv == nil {
		t.Fatal("a hard-link write after a folded rename was excused")
	}
}

// A write both sides refused keeps the next look strict but is not a data
// write, so it cannot excuse a later mtime.
func TestFailedWriteIsNotWritten(t *testing.T) {
	c := newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	c.slotPath["s"] = "f0"
	c.markWrites(Step{Op: "pwrite", Args: map[string]string{"slot": "s"}}, false)
	if !c.takeDirty("f0") {
		t.Fatal("a failed write's next look is not strict")
	}
	if c.wasWritten("f0") {
		t.Fatal("a failed write counted as a data write")
	}
}

// A rename must not carry the replaced target's write mark onto the new name.
func TestRenameDropsReplacedTargetMark(t *testing.T) {
	c := newComparer("smb", "sd", testResolver(), map[string]string{"actimeo": "600"})
	c.written["b"], c.dirty["b"] = true, true
	c.move("a", "b")
	if c.takeDirty("b") || c.wasWritten("b") {
		t.Fatal("the replaced target's marks survived the rename")
	}
}

// Generator 6 draws the NFS version per epoch: 4.0 and 4.1 both appear, the
// default 3 is never written in a header, and every round in an epoch agrees.
func TestGeneratorV6DrawsNFSVers(t *testing.T) {
	seen := map[string]bool{}
	for round := uint64(1); round <= 2000; round++ {
		p, err := Generate("nfs", 6, round)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		q, err := Generate("nfs", 6, round)
		if err != nil {
			t.Fatal(err)
		}
		if p.Format() != q.Format() {
			t.Fatalf("round %d: a rerun drew a different plan", round)
		}
		if v, ok := p.MountOptions["vers"]; ok {
			if v == "3" {
				t.Fatalf("round %d wrote the default vers=3 in its header", round)
			}
			seen[v] = true
		}
		if round > 1 && round/MountEpoch == (round-1)/MountEpoch {
			prev, err := Generate("nfs", 6, round-1)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := nfsProtocol.Effective(p.MountOptions)["vers"], nfsProtocol.Effective(prev.MountOptions)["vers"]; got != want {
				t.Fatalf("round %d vers %s, round %d vers %s in the same epoch", round, got, round-1, want)
			}
		}
	}
	for _, want := range []string{"4.0", "4.1"} {
		if !seen[want] {
			t.Errorf("2000 rounds never drew vers=%s", want)
		}
	}
}

// A plan cannot carry vers before generator 6, and generator 6 accepts every
// domain value.
func TestParseNFSVersSince(t *testing.T) {
	if _, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=nfs gen=5 round=1 root=open mount-options=vers=4.1\n")); err == nil {
		t.Error("gen 5 plan accepted vers=4.1")
	}
	for _, vers := range []string{"3", "4.0", "4.1"} {
		head := "# fsfuzz plan proto=nfs gen=6 round=1 root=open mount-options=vers=" + vers + "\n"
		if _, err := ParsePlan(strings.NewReader(head)); err != nil {
			t.Errorf("gen 6 vers=%s refused: %v", vers, err)
		}
	}
	if _, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=nfs gen=6 round=1 root=open mount-options=vers=4.2\n")); err == nil {
		t.Error("gen 6 plan accepted vers=4.2")
	}
	if _, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=nfs gen=8 round=1 root=open mount-options=vers=4.2\n")); err == nil {
		t.Error("gen 8 plan accepted vers=4.2")
	}
	if _, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=nfs gen=9 round=1 root=open mount-options=vers=4.2\n")); err != nil {
		t.Errorf("gen 9 vers=4.2 refused: %v", err)
	}
}

// The minimiser can drop a drawn vers from a gen-6 plan: the resulting plan
// still validates under the default v3 base.
func TestMountOptionShrinksDropNFSVers(t *testing.T) {
	p := &Plan{Proto: "nfs", Gen: 6, Round: 1, Root: "open", MountOptions: map[string]string{"vers": "4.1"}}
	sh := mountOptionShrinks(p)
	if len(sh) != 1 || len(sh[0].MountOptions) != 0 {
		t.Fatalf("candidates %v; want one with vers dropped", sh)
	}
	if _, err := ParsePlan(strings.NewReader(sh[0].Format())); err != nil {
		t.Errorf("candidate without vers is invalid: %v", err)
	}
}

// Generator 7 draws the remaining NFSv3 client options: every value is
// reachable, the attribute options require ac and exclude each other, and
// older generators never draw them.
func TestGeneratorV7DrawsNFSOptions(t *testing.T) {
	pr, err := ProtocolFor("nfs")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]map[string]bool{}
	for round := uint64(1); round <= 20000; round++ {
		p, err := Generate("nfs", 7, round)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		q, err := Generate("nfs", 7, round)
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(p.MountOptions, q.MountOptions) {
			t.Fatalf("round %d is not deterministic: %v then %v", round, p.MountOptions, q.MountOptions)
		}
		if !pr.ValidMountOptions(p.MountOptions) {
			t.Fatalf("round %d drew invalid options %v", round, p.MountOptions)
		}
		if _, err := ParsePlan(strings.NewReader(p.Format())); err != nil {
			t.Fatalf("round %d round-trip: %v", round, err)
		}
		if p.MountOptions["actimeo"] != "" || p.MountOptions["acreg"] != "" ||
			p.MountOptions["acdir"] != "" || p.MountOptions["retrans"] != "" {
			if p.MountOptions["ac"] != "yes" && (p.MountOptions["actimeo"] != "" || p.MountOptions["acreg"] != "" || p.MountOptions["acdir"] != "") {
				t.Fatalf("round %d drew attribute options without ac=yes: %v", round, p.MountOptions)
			}
			if p.MountOptions["actimeo"] != "" && (p.MountOptions["acreg"] != "" || p.MountOptions["acdir"] != "") {
				t.Fatalf("round %d drew actimeo with acreg/acdir: %v", round, p.MountOptions)
			}
		}
		for _, k := range []string{"retrans", "actimeo", "acreg", "acdir"} {
			if v := p.MountOptions[k]; v != "" {
				if seen[k] == nil {
					seen[k] = map[string]bool{}
				}
				seen[k][v] = true
			}
		}
	}
	want := map[string][]string{
		"retrans": {"5"},
		"actimeo": {"0", "600"},
		"acreg":   {"0-3", "60-600"},
		"acdir":   {"0-3", "60-600"},
	}
	for k, vals := range want {
		for _, v := range vals {
			if !seen[k][v] {
				t.Errorf("%s=%s never drawn in 20000 rounds (saw %v)", k, v, seen[k])
			}
		}
	}
	for round := uint64(1); round <= 2000; round++ {
		p, err := Generate("nfs", 6, round)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"retrans", "actimeo", "acreg", "acdir", "squash"} {
			if _, ok := p.MountOptions[k]; ok {
				t.Fatalf("gen 6 round %d drew %s", round, k)
			}
		}
	}
}

// The attribute options are refused outside ac, and with each other.
func TestNFSAttributeOptionRules(t *testing.T) {
	pr, err := ProtocolFor("nfs")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		opts map[string]string
		want bool
	}{
		{map[string]string{"actimeo": "0"}, false},
		{map[string]string{"ac": "yes", "actimeo": "0"}, true},
		{map[string]string{"ac": "yes", "acreg": "0-3"}, true},
		{map[string]string{"ac": "yes", "actimeo": "0", "acreg": "0-3"}, false},
		{map[string]string{"ac": "yes", "actimeo": "0", "acdir": "0-3"}, false},
		{map[string]string{"ac": "no", "acreg": "0-3"}, false},
	} {
		if got := pr.ValidMountOptions(c.opts); got != c.want {
			t.Errorf("ValidMountOptions(%v) = %v, want %v", c.opts, got, c.want)
		}
	}
}

// Generator 8 draws every squash mode, limits squash=all to the root-owned
// roots, and never draws squash before generator 8.
func TestGeneratorV8DrawsSquash(t *testing.T) {
	pr, err := ProtocolFor("nfs")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	squashed := 0
	for round := uint64(1); round <= 20000; round++ {
		p, err := Generate("nfs", 8, round)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if !pr.ValidMountOptions(p.MountOptions) {
			t.Fatalf("round %d drew invalid options %v", round, p.MountOptions)
		}
		if _, err := ParsePlan(strings.NewReader(p.Format())); err != nil {
			t.Fatalf("round %d round-trip: %v", round, err)
		}
		if v := p.MountOptions["squash"]; v != "" {
			seen[v] = true
			squashed++
			if v == "all" && p.Root != "open" && p.Root != "sticky" {
				t.Fatalf("round %d drew root %s under squash=all", round, p.Root)
			}
		}
	}
	for _, v := range []string{"root", "all"} {
		if !seen[v] {
			t.Errorf("squash=%s never drawn in 20000 rounds", v)
		}
	}
	if squashed == 0 {
		t.Fatal("no round drew squash")
	}
	if _, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=nfs gen=8 round=1 root=private mount-options=squash=all\n")); err == nil {
		t.Fatal("all-squashed plan with a private root parsed")
	}
	if _, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=nfs gen=8 round=1 root=private mount-options=squash=root\n")); err != nil {
		t.Errorf("root-squashed plan with a private root was refused: %v", err)
	}
	for round := uint64(1); round <= 2000; round++ {
		p, err := Generate("nfs", 7, round)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := p.MountOptions["squash"]; ok {
			t.Fatalf("gen 7 round %d drew squash", round)
		}
	}
}

// ac=yes with actimeo=0 caches no attributes, and the minimiser refuses a
// squash=all plan on a root that all-squash cannot set up.
func TestCachesAttributesAndSquashRootGate(t *testing.T) {
	if nfsProtocol.CachesAttributes(map[string]string{"ac": "yes", "actimeo": "0"}) {
		t.Error("ac=yes,actimeo=0 reported attribute caching")
	}
	if !nfsProtocol.CachesAttributes(map[string]string{"ac": "yes"}) {
		t.Error("ac=yes with default actimeo reported no attribute caching")
	}
	p := &Plan{Proto: "nfs", Gen: 8, Round: 1, Root: "private", MountOptions: map[string]string{"squash": "all"}}
	if stepsAllowed(&nfsProtocol, p) {
		t.Error("stepsAllowed accepted squash=all with a private root")
	}
	p.MountOptions = map[string]string{"squash": "root"}
	if !stepsAllowed(&nfsProtocol, p) {
		t.Error("stepsAllowed refused squash=root with a private root")
	}
}
