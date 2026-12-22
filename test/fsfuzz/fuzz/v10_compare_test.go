//go:build linux

package fuzz

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestComparerPathconfNamelen(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	s := Step{User: "alice", Op: "pathconf", Args: map[string]string{"path": "d0"}}
	if d, _ := c.compare(s, Reply{Out: &Output{Namelen: 255}}, Reply{Out: &Output{Namelen: 255}}); d != nil {
		t.Fatalf("equal namelen diverged: %+v", d)
	}
	if d, _ := c.compare(s, Reply{Out: &Output{Namelen: 255}}, Reply{Out: &Output{Namelen: 143}}); d == nil || d.Sig != "pathconf:namelen" {
		t.Fatalf("namelen diff: %+v", d)
	}
}

func TestComparerReaddirplusChecksAttributes(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	s := Step{User: "alice", Op: "readdirplus", Args: map[string]string{"path": "d0"}}
	mk := func(size int64) *Output {
		return &Output{Dir: []DirEnt{{
			Name: "f0", Type: "file",
			Stat: &StatOut{Type: "file", Size: size, Nlink: 1, Mtime: 1000 * 1e9, Ino: 7},
		}}}
	}
	if d, _ := c.compare(s, Reply{Out: mk(4)}, Reply{Out: mk(4)}); d != nil {
		t.Fatalf("equal readdirplus diverged: %+v", d)
	}
	if d, _ := c.compare(s, Reply{Out: mk(4)}, Reply{Out: mk(8)}); d == nil || d.Sig != "readdirplus:size:file" {
		t.Fatalf("readdirplus size diff: %+v", d)
	}
}

func TestComparerGetdentsAccumulatesUntilEOF(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	od := Step{User: "alice", Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "alice.h0"}
	if d, _ := c.compare(od, Reply{Out: &Output{}}, Reply{Out: &Output{}}); d != nil {
		t.Fatal(d)
	}
	gd := Step{User: "alice", Op: "getdents", Args: map[string]string{"slot": "alice.h0", "len": "512"}}
	first := &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}
	firstDut := &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}, {Name: "f1", Type: "file"}}}
	if d, _ := c.compare(gd, Reply{Out: first}, Reply{Out: firstDut}); d != nil {
		t.Fatalf("partial batch diverged before EOF: %+v", d)
	}
	// A namespace change mid-listing lets f1 differ without a divergence.
	rm := Step{User: "bob", Op: "unlink", Args: map[string]string{"path": "d0/f1"}}
	if d, _ := c.compare(rm, Reply{}, Reply{}); d != nil {
		t.Fatal(d)
	}
	eof := &Output{Eof: true}
	d, notes := c.compare(gd, Reply{Out: eof}, Reply{Out: eof})
	if d != nil {
		t.Fatalf("mutated entry should be a note, got %+v", d)
	}
	if len(notes) == 0 {
		t.Error("expected a note for the in-flux entry")
	}
}

func TestComparerGetdentsUnchangedMissingDiverges(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	c.compare(Step{Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "h0"}, Reply{Out: &Output{}}, Reply{Out: &Output{}})
	gd := Step{Op: "getdents", Args: map[string]string{"slot": "h0", "len": "512"}}
	c.compare(gd, Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}}, Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}})
	eof := &Output{Eof: true}
	d, _ := c.compare(gd, Reply{Out: eof}, Reply{Out: &Output{Dir: []DirEnt{{Name: "f1", Type: "file"}}, Eof: true}})
	if d == nil || d.Sig != "getdents:listing" {
		t.Fatalf("unchanged missing entry: %+v", d)
	}
}

// A mutation before the directory slot is opened does not excuse a missing
// entry in that slot's listing.
func TestComparerGetdentsPreOpenMutationDoesNotExcuse(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	mk := Step{User: "bob", Op: "mkdir", Args: map[string]string{"path": "d0/d1"}}
	if d, _ := c.compare(mk, Reply{}, Reply{}); d != nil {
		t.Fatal(d)
	}
	c.compare(Step{Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "h0"}, Reply{Out: &Output{}}, Reply{Out: &Output{}})
	gd := Step{Op: "getdents", Args: map[string]string{"slot": "h0", "len": "512"}}
	d, _ := c.compare(gd, Reply{Out: &Output{Dir: []DirEnt{{Name: "d1", Type: "dir"}}, Eof: true}}, Reply{Out: &Output{Eof: true}})
	if d == nil || d.Sig != "getdents:listing" {
		t.Fatalf("pre-open mutation excused missing entry: %+v", d)
	}
}

// Reopening a directory slot through open clears stale getdents state.
func TestComparerOpenClearsGetdentsAccumulator(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	c.compare(Step{Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "h0"}, Reply{Out: &Output{}}, Reply{Out: &Output{}})
	gd := Step{Op: "getdents", Args: map[string]string{"slot": "h0", "len": "512"}}
	c.compare(gd, Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}}, Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}})
	op := Step{Op: "open", Args: map[string]string{"path": "d0", "flags": "O_RDONLY", "mode": "0000"}, Out: "h0"}
	if d, _ := c.compare(op, Reply{Out: &Output{}}, Reply{Out: &Output{}}); d != nil {
		t.Fatal(d)
	}
	eof := &Output{Dir: []DirEnt{{Name: "f1", Type: "file"}}, Eof: true}
	if d, _ := c.compare(gd, Reply{Out: eof}, Reply{Out: eof}); d != nil {
		t.Fatalf("stale accumulator after open: %+v", d)
	}
}

// A mutating step between opendir and getdents allows that entry to differ
// without a divergence, and an unchanged missing entry still diverges.
func TestComparerGetdentsMidListingMutation(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	c.compare(Step{Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "h0"}, Reply{Out: &Output{}}, Reply{Out: &Output{}})
	gd := Step{Op: "getdents", Args: map[string]string{"slot": "h0", "len": "512"}}
	c.compare(gd, Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}}, Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}})
	rm := Step{User: "bob", Op: "unlink", Args: map[string]string{"path": "d0/f1"}}
	c.compare(rm, Reply{}, Reply{})
	d, notes := c.compare(gd, Reply{Out: &Output{Dir: []DirEnt{{Name: "f1", Type: "file"}}, Eof: true}}, Reply{Out: &Output{Eof: true}})
	if d != nil || len(notes) == 0 {
		t.Fatalf("mid-listing mutation: div=%+v notes=%v", d, notes)
	}
}

func TestComparerGetdentsRenamedOpenDirTracksMutation(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	c.compare(Step{Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "h0"}, Reply{Out: &Output{}}, Reply{Out: &Output{}})
	ren := Step{User: "bob", Op: "rename", Args: map[string]string{"path": "d0", "path2": "d1"}}
	if d, _ := c.compare(ren, Reply{}, Reply{}); d != nil {
		t.Fatal(d)
	}
	mk := Step{User: "bob", Op: "mkdir", Args: map[string]string{"path": "d1/d0"}}
	if d, _ := c.compare(mk, Reply{}, Reply{}); d != nil {
		t.Fatal(d)
	}
	gd := Step{Op: "getdents", Args: map[string]string{"slot": "h0", "len": "512"}}
	d, notes := c.compare(gd, Reply{Out: &Output{Dir: []DirEnt{{Name: "d0", Type: "dir"}}, Eof: true}}, Reply{Out: &Output{Eof: true}})
	if d != nil || len(notes) == 0 {
		t.Fatalf("renamed open dir mutation: div=%+v notes=%v", d, notes)
	}
}

func TestComparerGetdentsRenamedEntryTracksMutation(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	c.compare(Step{Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "h0"}, Reply{Out: &Output{}}, Reply{Out: &Output{}})
	gd := Step{Op: "getdents", Args: map[string]string{"slot": "h0", "len": "512"}}
	c.compare(gd,
		Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}},
		Reply{Out: &Output{}})
	ren := Step{User: "bob", Op: "rename", Args: map[string]string{"path": "d0/f0", "path2": "d0/f1"}}
	if d, _ := c.compare(ren, Reply{}, Reply{}); d != nil {
		t.Fatal(d)
	}
	d, notes := c.compare(gd, Reply{Out: &Output{Eof: true}}, Reply{Out: &Output{Eof: true}})
	if d != nil || len(notes) == 0 {
		t.Fatalf("renamed entry mid-listing: div=%+v notes=%v", d, notes)
	}
	// Renaming to another directory also excuses the source name.
	c = newComparer("nfs", "posix", testResolver())
	c.compare(Step{Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "h0"}, Reply{Out: &Output{}}, Reply{Out: &Output{}})
	c.compare(gd, Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}}, Reply{Out: &Output{}})
	ren2 := Step{User: "bob", Op: "rename", Args: map[string]string{"path": "d0/f0", "path2": "d1/f0"}}
	if d, _ := c.compare(ren2, Reply{}, Reply{}); d != nil {
		t.Fatal(d)
	}
	d, notes = c.compare(gd, Reply{Out: &Output{Eof: true}}, Reply{Out: &Output{Eof: true}})
	if d != nil || len(notes) == 0 {
		t.Fatalf("renamed out of dir mid-listing: div=%+v notes=%v", d, notes)
	}
}

func TestComparerGetdentsUnknownType(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	c.compare(Step{Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "h0"}, Reply{Out: &Output{}}, Reply{Out: &Output{}})
	gd := Step{Op: "getdents", Args: map[string]string{"slot": "h0", "len": "512"}}
	d, _ := c.compare(gd,
		Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}, Eof: true}},
		Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "unknown"}}, Eof: true}})
	if d != nil {
		t.Fatalf("unknown type diverged: %+v", d)
	}
}

func TestComparerLseekResetsGetdentsAccumulator(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	c.compare(Step{Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "h0"}, Reply{Out: &Output{}}, Reply{Out: &Output{}})
	gd := Step{Op: "getdents", Args: map[string]string{"slot": "h0", "len": "512"}}
	c.compare(gd, Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}}, Reply{Out: &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}}})
	ls := Step{Op: "lseek", Args: map[string]string{"slot": "h0", "off": "0", "whence": "SEEK_SET"}}
	c.compare(ls, Reply{Out: &Output{N: 0}}, Reply{Out: &Output{N: 0}})
	eof := &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}, Eof: true}
	if d, _ := c.compare(gd, Reply{Out: eof}, Reply{Out: eof}); d != nil {
		t.Fatalf("stale accumulator after lseek: %+v", d)
	}
}

func TestMinimiseOffLenClearsOff(t *testing.T) {
	p := &Plan{Proto: "nfs", Gen: 10, Round: 1, Root: "open",
		Tree:  Tree{{Path: "f0", Len: "4096", Data: "seq", Off: "8192"}},
		Steps: []Step{{User: "alice", Op: "access", Args: map[string]string{"path": "f0", "mode": "F_OK"}}},
	}
	x := fakeExec(func(q *Plan) string {
		if len(q.Tree) != 1 || q.Tree[0].Path != "f0" {
			return ""
		}
		o := q.Tree[0]
		if o.Off != "" && o.Len != "0" {
			return "x"
		}
		if o.Len == "0" && o.Off == "" {
			return "x"
		}
		return ""
	})
	res := x.Run(p)
	m := Minimize(x, res, &bytes.Buffer{})
	if _, err := ParsePlan(strings.NewReader(m.Plan.Format())); err != nil {
		t.Fatalf("minimised plan does not parse: %v\n%s", err, m.Plan.Format())
	}
	if len(m.Plan.Tree) != 1 || m.Plan.Tree[0].Len != "0" || m.Plan.Tree[0].Off != "" {
		t.Fatalf("minimised tree = %+v, want len=0 with off cleared", m.Plan.Tree)
	}
}

func TestComparerGetdentsDuplicateDiverges(t *testing.T) {
	c := newComparer("nfs", "posix", testResolver())
	c.compare(Step{Op: "opendir", Args: map[string]string{"path": "d0"}, Out: "h0"}, Reply{Out: &Output{}}, Reply{Out: &Output{}})
	gd := Step{Op: "getdents", Args: map[string]string{"slot": "h0", "len": "512"}}
	a := &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}, {Name: "f0", Type: "file"}}, Eof: true}
	b := &Output{Dir: []DirEnt{{Name: "f0", Type: "file"}}, Eof: true}
	d, _ := c.compare(gd, Reply{Out: a}, Reply{Out: b})
	if d == nil || d.Sig != "getdents:duplicate" {
		t.Fatalf("duplicate: %+v", d)
	}
}

func TestTreeSetupSparseLocal(t *testing.T) {
	dir := t.TempDir()
	r := &Runner{env: Env{RefRoot: dir, DutRoot: dir}, resolver: testResolver()}
	tree := Tree{{Path: "f0", Len: "4096", Data: "seq", Off: "8192"}}
	var buf bytes.Buffer
	for _, ts := range tree.SetupSteps("nfs") {
		req, err := r.resolveTree(9, "", SideRef, ts.N, ts.Step)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(mustJSONLine(t, req))
	}
	buf.Write(mustJSONLine(t, &Request{Step: 1, Op: "lstat", Path: filepath.Join(dir, "f0")}))
	reps := runLocalWorkerLines(t, buf.Bytes())
	for i, rep := range reps {
		if rep.Errno != 0 {
			t.Fatalf("setup step %d failed: %s", i, errName(rep.Errno))
		}
	}
	st := reps[len(reps)-1].Out.Stat
	if st == nil || st.Size != 8192+4096 {
		t.Fatalf("sparse file size = %+v, want %d", st, 8192+4096)
	}
}
