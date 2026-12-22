//go:build linux

package fuzz

import (
	"io"
	"path"
	"strings"
	"testing"
)

// A rename of a pool directory to another name at its depth maps every pool
// name below it onto a pool name, so later steps can still reach what moved.
func TestPoolClosedUnderSameDepthRename(t *testing.T) {
	for _, o := range Pool {
		if !o.Dir || !strings.HasPrefix(o.Path, "d") {
			continue
		}
		targets := elsewhere(o.Path)
		if s := sibling(o.Path); s != "" {
			targets = append(targets, s)
		}
		if len(targets) == 0 {
			t.Fatalf("%s has no target at its depth", o.Path)
		}
		for _, dst := range targets {
			for _, q := range Pool {
				if strings.HasPrefix(q.Path, o.Path+"/") && !inPool(dst+strings.TrimPrefix(q.Path, o.Path)) {
					t.Errorf("rename %s -> %s: %s leaves the pool", o.Path, dst, q.Path)
				}
			}
		}
	}
}

// Every tree object's parent is created before it, the tree formats and
// parses back, and the wide directory never creates the name kept for a new
// entry.
func TestTreeShape(t *testing.T) {
	for round := uint64(1); round <= 2000; round++ {
		p, _ := Generate("smb", 1, round)
		seen := map[string]bool{".": true}
		for _, o := range p.Tree {
			if !seen[path.Dir(o.Path)] {
				t.Fatalf("round %d: %s before its parent", round, o.Path)
			}
			if !inPool(o.Path) || !poolCreatable(o.Path) || o.Path == WideDir+"/new" {
				t.Fatalf("round %d: tree creates %s", round, o.Path)
			}
			seen[o.Path] = true
		}
		q, err := ParsePlan(strings.NewReader(p.Format()))
		if err != nil || len(q.Tree) != len(p.Tree) {
			t.Fatalf("round %d: %v\n%s", round, err, p.Format())
		}
	}
}

// The case the tree exists for is reached: a rename whose source is a
// directory the tree filled with a subdirectory holding a file with content,
// and one with a file open below it.
func TestNestedDirectoryRenameIsReached(t *testing.T) {
	nested, openBelow := 0, 0
	const rounds = 2000
	for round := uint64(1); round <= rounds; round++ {
		p, _ := Generate("smb", 1, round)
		opened := map[string]bool{}
		for _, s := range p.Steps {
			if s.Op == "open" {
				opened[s.Args["path"]] = true
			}
			if s.Op != "rename" {
				continue
			}
			src := s.Args["path"]
			for _, o := range p.Tree {
				if rest, ok := strings.CutPrefix(o.Path, src+"/"); ok && strings.Contains(rest, "/") && !o.Dir && o.Len != "0" {
					nested++
					break
				}
			}
			for q := range opened {
				if strings.HasPrefix(q, src+"/") {
					openBelow++
					break
				}
			}
		}
	}
	if nested < rounds/20 || openBelow < rounds/40 {
		t.Fatalf("over %d rounds: %d renames of a directory with a nested file, %d with an open file below", rounds, nested, openBelow)
	}
}

// After a rename the comparer looks at the moved objects under their new
// names against what it saw under the old ones, so a time the rename moved
// on one side only diverges; and what was below a removed name is forgotten.
func TestComparerFollowsRename(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	ok := Reply{}
	stat := func(p string, ref, dut float64) *Divergence {
		s := Step{User: "bob", Op: "stat", Args: map[string]string{"path": p}}
		d, _ := c.compare(s, Reply{Out: &Output{Stat: &StatOut{Type: "file", Mtime: int64(ref * 1e9), Ino: 7}}},
			Reply{Out: &Output{Stat: &StatOut{Type: "file", Mtime: int64(dut * 1e9), Ino: 9}}})
		return d
	}
	if d := stat("d0/d1/f0", 1000, 1000); d != nil {
		t.Fatal(d)
	}
	mv := Step{User: "bob", Op: "rename", Args: map[string]string{"path": "d0", "path2": "d1"}}
	if d, _ := c.compare(mv, ok, ok); d != nil {
		t.Fatal(d)
	}
	if d := stat("d1/d1/f0", 1000, 1000.3); d == nil || d.Sig != "stat:mtime:unchanged/advanced" {
		t.Fatalf("moved file: got %+v", d)
	}
	if _, ok := c.prev[0]["d0/d1/f0|mtime"]; ok {
		t.Fatal("the old name is still known")
	}
	rm := Step{User: "bob", Op: "rmdir", Args: map[string]string{"path": "d1"}}
	c.compare(rm, ok, ok)
	if len(c.ino[0]) != 0 || len(c.prev[0]) != 0 {
		t.Fatalf("names below a removed directory are still known: %v %v", c.ino[0], c.prev[0])
	}
}

// A time the plan set is the base of the next look: both sides keeping it is
// unchanged, one side ignoring it diverges.
func TestComparerSeedsSetTimes(t *testing.T) {
	c := newComparer("smb", "sd", testResolver())
	set := Step{User: "admin", Op: "utimensat", Args: map[string]string{"path": "f0", "atime": "OMIT", "mtime": "1500000000.123456700"}}
	c.compare(set, Reply{}, Reply{})
	st := Step{User: "bob", Op: "stat", Args: map[string]string{"path": "f0"}}
	kept := &StatOut{Type: "file", Mtime: 1500000000123456700}
	ignored := &StatOut{Type: "file", Mtime: 1700000000000000000}
	if d, _ := c.compare(st, Reply{Out: &Output{Stat: kept}}, Reply{Out: &Output{Stat: ignored}}); d == nil || d.Sig != "stat:mtime:unchanged/advanced" {
		t.Fatalf("got %+v", d)
	}
}

// After a descriptor write, a getacl of that path by another user is
// reached: whether the new descriptor lets them read it is compared.
func TestOtherUserReadsWrittenACL(t *testing.T) {
	reads, edits := 0, 0
	const rounds = 2000
	for round := uint64(1); round <= rounds; round++ {
		p, _ := Generate("smb", 1, round)
		writer := map[string]string{}
		for _, s := range p.Steps {
			switch s.Op {
			case "setacl", "setowner", "aceadd", "acedel", "aceedit":
				writer[s.Args["path"]] = s.User
				if s.Op != "setacl" && s.Op != "setowner" {
					edits++
				}
			case "getacl":
				if w, ok := writer[s.Args["path"]]; ok && w != s.User {
					reads++
				}
			}
		}
	}
	if reads < rounds/10 || edits < rounds/2 {
		t.Fatalf("over %d rounds: %d reads by another user after a write, %d ACE edits", rounds, reads, edits)
	}
}

// A mount that lost server inode numbers cannot fail the inode relation: the
// round's inode divergence is not run. (The remount that follows is the
// fixture's; with no hooks the classification is what is under test.)
func TestServerinoLossIsNotRun(t *testing.T) {
	const on = "//10.0.0.1/p /s/mnt/ref cifs rw,vers=3.1.1,serverino,soft 0 0\n" +
		"//127.0.0.1/p /s/mnt/dut cifs rw,vers=3.1.1,serverino,soft 0 0\n"
	const refOff = "//10.0.0.1/p /s/mnt/ref cifs rw,vers=3.1.1,noserverino,soft 0 0\n" +
		"//127.0.0.1/p /s/mnt/dut cifs rw,vers=3.1.1,serverino,soft 0 0\n"
	r := &Runner{env: Env{RefRoot: "/s/mnt/ref", DutRoot: "/s/mnt/dut"}, log: io.Discard}
	inode := func() *Result { return &Result{Diverge: &Divergence{Sig: "stat:inode", Field: "inode"}} }

	res := inode()
	r.checkServerino(res, on)
	if res.Diverge == nil || res.Err != nil {
		t.Fatalf("both mounts on: diverge %v, err %v", res.Diverge, res.Err)
	}
	res = inode()
	r.checkServerino(res, refOff)
	if res.Diverge != nil || res.Err == nil {
		t.Fatalf("ref off: diverge %v, err %v; want not run", res.Diverge, res.Err)
	}
	res = &Result{Diverge: &Divergence{Sig: "stat:size", Field: "size"}}
	r.checkServerino(res, refOff)
	if res.Diverge == nil || res.Err != nil {
		t.Fatalf("ref off: a size divergence became %v / %v", res.Diverge, res.Err)
	}
}

// No directory gets a second name by case alone: neither in the pool nor by
// a rename that changes a directory's case (poolSpecial says why).
func TestNoDirectoryCaseAlias(t *testing.T) {
	for _, d := range Pool {
		for _, o := range Pool {
			if d.Dir && o.Path != d.Path && strings.EqualFold(o.Path, d.Path) {
				t.Errorf("pool directory %s has the case alias %s", d.Path, o.Path)
			}
		}
	}
	for round := uint64(1); round <= 2000; round++ {
		p, _ := Generate("smb", 1, round)
		for _, s := range p.Steps {
			if s.Op == "rename" && !poolFile(s.Args["path"]) && s.Args["path2"] != s.Args["path"] &&
				strings.EqualFold(s.Args["path2"], s.Args["path"]) {
				t.Fatalf("round %d renames directory %s to %s", round, s.Args["path"], s.Args["path2"])
			}
		}
	}
}

// A known divergence lets the round go on only for an output difference at a
// step that changes nothing; after differing errnos, or at a step that
// changes the tree, the round ends there, graded known.
func TestKnownDivergenceEndsRoundWhenTreesMaySplit(t *testing.T) {
	known := &Known{Entries: []KnownEntry{
		{Signature: "getacl:owner:alice/bob", Reason: "r"},
		{Signature: "rename:errno:EACCES/OK", Reason: "r"},
		{Signature: "stat:errno:ENOENT/OK", Reason: "r"},
		{Signature: "setacl:readback:dacl", Reason: "r"},
		{Signature: "lseek:offset", Reason: "r"},
	}}
	r := &Runner{known: known}
	for _, c := range []struct {
		op, sig, field string
		ends           bool
	}{
		{"getacl", "getacl:owner:alice/bob", "owner", false},
		{"rename", "rename:errno:EACCES/OK", "errno", true},
		{"stat", "stat:errno:ENOENT/OK", "errno", true},
		{"setacl", "setacl:readback:dacl", "dacl", true}, // judged as the write it reads back
		{"lseek", "lseek:offset", "offset", true},
		{"stat", "stat:size", "size", true}, // not known
	} {
		res := &Result{}
		got := r.ends(res, Step{Op: c.op}, &Divergence{Sig: c.sig, Field: c.field})
		if got != c.ends {
			t.Errorf("%s: ends %v, want %v", c.sig, got, c.ends)
		}
		if isNew := res.Diverge != nil; isNew == known.Match(c.sig, nil) {
			t.Errorf("%s: recorded as new %v", c.sig, isNew)
		}
	}
}

// A plan file's paths, in its steps and in its tree, stay inside the round
// directory: one that is absolute or climbs out with ".." is refused before
// any worker sees it.
func TestPlanPathsStayInTheRound(t *testing.T) {
	r := &Runner{env: Env{RefRoot: "/r", DutRoot: "/d"}, resolver: testResolver()}
	for _, text := range []string{
		"01 admin  stat       ../../etc\n",
		"01 admin  stat       d0/../../x\n",
		"01 admin  rename     d0 ../d0 flags=0\n",
		"01 admin  stat       /etc\n",
		"01 admin  stat       d0/x0001\n",
		"01 admin  stat       d0/X0001\n",
		"# tree file ../x len=0 data=zero\n",
		"# tree file d0/x0001 len=0 data=zero\n",
		"# tree dir d0/x0001\n",
	} {
		p, err := ParsePlan(strings.NewReader("# fsfuzz plan gen=1 round=1 root=open\n" + text))
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		refused := false
		for i, s := range p.Steps {
			if _, err := r.resolve(1, "r1-a1", SideRef, i+1, s); err != nil {
				refused = true
			}
		}
		for _, ts := range p.Tree.SetupSteps("smb") {
			if _, err := r.resolveTree(1, "r1-a1", SideRef, ts.N, ts.Step); err != nil {
				refused = true
			}
		}
		if !refused {
			t.Errorf("%q: resolved", text)
		}
	}
	if _, err := r.resolve(1, "r1-a1", SideRef, 1, Step{Op: "stat", Args: map[string]string{"path": "d0/.hidden"}}); err != nil {
		t.Errorf("a path inside the round: %v", err)
	}
	plan := "# fsfuzz plan proto=nfs gen=5 round=1 root=open\n01 alice symlink f0 target=x0001\n"
	if _, err := ParsePlan(strings.NewReader(plan)); err == nil {
		t.Error("a symlink target naming a filler was accepted")
	}
	plan = "# fsfuzz plan gen=1 round=1 root=open\n# tree dir w fill=10001\n"
	if _, err := ParsePlan(strings.NewReader(plan)); err == nil {
		t.Error("a wide directory with more than maxFill entries was accepted")
	}
	plan = "# fsfuzz plan gen=1 round=1 root=open\n# tree dir w fill=10000\n"
	if _, err := ParsePlan(strings.NewReader(plan)); err != nil {
		t.Errorf("a wide directory with maxFill entries was refused: %v", err)
	}
}

// A file's case alias names the same object: removing or moving the object
// under its other name forgets what the alias saw, so a number the reference
// reuses is not related to it. And a rename that changes the object's id on
// one side diverges at the next look under the new name.
func TestInodeRelationFollowsAliasesAndRenames(t *testing.T) {
	ok := Reply{}
	stat := func(c *comparer, p string, ref, dut uint64) *Divergence {
		s := Step{User: "bob", Op: "stat", Args: map[string]string{"path": p}}
		d, _ := c.compare(s, Reply{Out: &Output{Stat: &StatOut{Type: "file", Ino: ref}}},
			Reply{Out: &Output{Stat: &StatOut{Type: "file", Ino: dut}}})
		return d
	}
	step := func(c *comparer, op, p, p2 string) {
		a := map[string]string{"path": p}
		if p2 != "" {
			a["path2"] = p2
		}
		if d, _ := c.compare(Step{User: "bob", Op: op, Args: a}, ok, ok); d != nil {
			t.Fatal(d)
		}
	}

	c := newComparer("smb", "sd", testResolver())
	if d := stat(c, "d0/F0", 7, 9); d != nil {
		t.Fatal(d)
	}
	step(c, "unlink", "d0/f0", "")
	if d := stat(c, "d0/f1", 7, 11); d != nil {
		t.Fatalf("unlinked under its other name, then reused: %+v", d)
	}

	c = newComparer("smb", "sd", testResolver())
	if d := stat(c, "F0", 7, 9); d != nil {
		t.Fatal(d)
	}
	step(c, "rename", "f0", "d1/f0")
	step(c, "unlink", "d1/f0", "")
	if d := stat(c, "f1", 7, 11); d != nil {
		t.Fatalf("moved under its other name, removed, then reused: %+v", d)
	}

	c = newComparer("smb", "sd", testResolver())
	if d := stat(c, "f0", 7, 9); d != nil {
		t.Fatal(d)
	}
	step(c, "rename", "f0", "f1")
	if d := stat(c, "f1", 7, 10); d == nil || d.Sig != "stat:inode" {
		t.Fatalf("a rename changed the id on DittoFS only: got %+v", d)
	}
}

// A filler is recognised by its name wherever a rename moved the wide
// directory.
func TestIsFillerFollowsRename(t *testing.T) {
	largest := 0
	for _, c := range fillCounts {
		largest = max(largest, c.V)
	}
	for _, parent := range []string{WideDir, "é", "d1/d0", ""} {
		for i := 0; i < largest; i++ {
			p := FillName(i)
			if parent != "" {
				p = parent + "/" + p
			}
			if !IsFiller(p) {
				t.Errorf("parent %q: IsFiller(%q) = false, want true", parent, p)
				break
			}
		}
	}
	if !IsFiller(FillName(maxFill - 1)) {
		t.Errorf("IsFiller(%q) = false at maxFill-1", FillName(maxFill-1))
	}
	if IsFiller(FillName(maxFill)) {
		t.Errorf("IsFiller(%q) = true at maxFill", FillName(maxFill))
	}
}

// No name the pool or the generator can produce has the shape of a filler,
// so skipping a filler by its base name never skips another object. The pool
// check covers the pool; the generated rounds sample the derived names.
func TestPoolNamesAreNotFillers(t *testing.T) {
	for _, o := range Pool {
		if err := planPath(o.Path); err != nil {
			t.Errorf("planPath(%q) = %v, want nil", o.Path, err)
		}
	}
	for _, proto := range []string{"smb", "nfs"} {
		for gen := 1; gen <= LatestGen; gen++ {
			for round := uint64(1); round <= 100; round++ {
				p, err := Generate(proto, gen, round)
				if err != nil {
					t.Fatalf("%s gen %d round %d: %v", proto, gen, round, err)
				}
				for _, o := range p.Tree {
					if err := planPath(o.Path); err != nil {
						t.Errorf("%s gen %d round %d: planPath(%q) = %v", proto, gen, round, o.Path, err)
					}
				}
				for _, s := range p.Steps {
					for _, key := range []string{"path", "path2", "target"} {
						if q := s.Args[key]; q != "" {
							if err := planPath(q); err != nil {
								t.Errorf("%s gen %d round %d: planPath(%q) = %v", proto, gen, round, q, err)
							}
						}
					}
				}
			}
		}
	}
}

// The NFS tree has no creation-time step: setbtime writes a cifs xattr.
func TestNFSSetupSkipsBtime(t *testing.T) {
	tree := Tree{{Path: "f0", Len: "0", Data: "zero"}}
	nfs := tree.SetupSteps("nfs")
	if len(nfs) == 0 {
		t.Fatal("NFS tree setup is empty")
	}
	times := false
	for _, ts := range nfs {
		if ts.Step.Op == "setbtime" {
			t.Fatal("NFS tree setup drew setbtime")
		}
		times = times || ts.Step.Op == "utimensat"
	}
	if !times {
		t.Fatal("NFS tree setup lost utimensat")
	}
	smb := tree.SetupSteps("smb")
	found := false
	for _, ts := range smb {
		found = found || ts.Step.Op == "setbtime"
	}
	if !found {
		t.Fatal("SMB tree setup lost setbtime")
	}
}

// A tree file's content is fsynced before utimensat fixes its times, so a
// delayed writeback cannot advance the mtime afterwards on one side only.
func TestTreeSetupFsyncsContentBeforeUtimensat(t *testing.T) {
	tree := Tree{{Path: "f0", Len: "1", Data: "zero"}}
	steps := tree.SetupSteps("nfs")
	pwrite, fsync, utimensat := -1, -1, -1
	for i, ts := range steps {
		switch ts.Step.Op {
		case "pwrite":
			pwrite = i
		case "fsync":
			fsync = i
		case "utimensat":
			if utimensat < 0 {
				utimensat = i
			}
		}
	}
	if pwrite < 0 || fsync <= pwrite || utimensat <= fsync {
		t.Fatalf("pwrite %d, fsync %d, utimensat %d: want pwrite < fsync < utimensat", pwrite, fsync, utimensat)
	}
}
