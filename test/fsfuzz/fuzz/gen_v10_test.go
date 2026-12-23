//go:build linux

package fuzz

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Generator 10 widens NFS domains and adds the NFS-only steps, deterministically.
func TestGeneratorV10DrawsWidenedNFS(t *testing.T) {
	ops := map[string]bool{}
	names := map[string]bool{}
	var points = map[string]bool{}
	sawOff, sawFill, sawRdirNo := false, false, false
	for round := uint64(1); round <= 20000; round++ {
		p, err := Generate("nfs", 10, round)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if round <= 200 {
			q, err := Generate("nfs", 10, round)
			if err != nil {
				t.Fatal(err)
			}
			if p.Format() != q.Format() {
				t.Fatalf("round %d: a rerun drew a different plan", round)
			}
		}
		for k, v := range p.MountOptions {
			if k == "rdirplus" && v == "no" {
				sawRdirNo = true
			}
		}
		for _, o := range p.Tree {
			if o.Off != "" && o.Off != "0" {
				sawOff = true
			}
			if o.Path == WideDir && o.Fill == 5000 {
				sawFill = true
			}
			for _, part := range strings.Split(o.Path, "/") {
				names[part] = true
			}
			if o.Len != "" {
				for _, term := range SizeTerms(o.Len) {
					points[strings.TrimLeft(term, "+")] = true
				}
			}
		}
		for _, s := range p.Steps {
			ops[s.Op] = true
			for _, k := range []string{"path", "path2", "target"} {
				if v := s.Args[k]; v != "" {
					for _, part := range strings.Split(v, "/") {
						names[part] = true
					}
				}
			}
			for _, k := range []string{"off", "off2", "len"} {
				if v := s.Args[k]; v != "" {
					for _, term := range SizeTerms(v) {
						points[strings.TrimLeft(term, "+")] = true
					}
				}
			}
		}
		if round <= 2000 {
			if _, err := ParsePlan(strings.NewReader(p.Format())); err != nil {
				t.Fatalf("round %d: parse: %v\n%s", round, err, p.Format())
			}
		}
	}
	for _, op := range []string{"access", "pathconf", "readdirplus", "opendir", "getdents"} {
		if !ops[op] {
			t.Errorf("20000 rounds never drew %s", op)
		}
	}
	for _, n := range []string{"D0", "X8", "XFF", "ENFD", "L255M"} {
		if !names[n] {
			t.Errorf("20000 rounds never drew pool name %s", n)
		}
	}
	for _, p := range []string{"2^31", "2^32", "off.max"} {
		if !points[p] {
			t.Errorf("20000 rounds never drew point %s", p)
		}
	}
	if !sawOff {
		t.Error("20000 rounds never drew a sparse tree file")
	}
	if !sawFill {
		t.Error("20000 rounds never drew a 5000-entry wide directory")
	}
	if !sawRdirNo {
		t.Error("20000 rounds never drew rdirplus=no")
	}
}

func TestGeneratorV10KeepsSMBV9Steps(t *testing.T) {
	for round := uint64(1); round <= 5000; round++ {
		p9, err := Generate("smb", 9, round)
		if err != nil {
			t.Fatal(err)
		}
		p10, err := Generate("smb", 10, round)
		if err != nil {
			t.Fatal(err)
		}
		if stepsText(p9) != stepsText(p10) {
			t.Fatalf("round %d: SMB gen 10 steps differ from gen 9:\n%s\n---\n%s", round, stepsText(p9), stepsText(p10))
		}
		if !sameMountOptions(p9.MountOptions, p10.MountOptions) {
			t.Fatalf("round %d: SMB gen 10 options differ: %v vs %v", round, p9.MountOptions, p10.MountOptions)
		}
		if treeText(p9) != treeText(p10) {
			t.Fatalf("round %d: SMB gen 10 tree differs from gen 9:\n%s\n---\n%s", round, treeText(p9), treeText(p10))
		}
	}
}

func treeText(p *Plan) string {
	var b strings.Builder
	for _, o := range p.Tree {
		b.WriteString(o.format() + "\n")
	}
	return b.String()
}

func sameMountOptions(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestEvalSizeRejectsOverflow(t *testing.T) {
	for _, expr := range []string{"off.max+1", "off.max+4096", "9223372036854775807+1"} {
		if v, err := EvalSize(expr); err == nil {
			t.Errorf("%s = %d, want overflow error", expr, v)
		}
	}
	if v, err := EvalSize("off.max"); err != nil || v != int64(^uint64(0)>>1) {
		t.Errorf("off.max = %d, %v", v, err)
	}
	if v, err := EvalSize("off.max-1"); err != nil || v != int64(^uint64(0)>>1)-1 {
		t.Errorf("off.max-1 = %d, %v", v, err)
	}
}

func TestExpandPathV10Tokens(t *testing.T) {
	if got := ExpandPath("X8"); got != string([]byte{0xe9}) {
		t.Errorf("X8 = %q, want %q", got, string([]byte{0xe9}))
	}
	if got := ExpandPath("XFF"); got != string([]byte{0xff}) {
		t.Errorf("XFF = %q, want %q", got, string([]byte{0xff}))
	}
	if got := ExpandPath("ENFD"); got != "e\u0301" {
		t.Errorf("ENFD = %q, want %q", got, "e\u0301")
	}
	if got := ExpandPath("L255M"); got != strings.Repeat("é", 127)+"a" || len(got) != 255 {
		t.Errorf("L255M = len %d %q, want 127 é then a", len(got), got)
	}
}

func TestParseGatesV10Ops(t *testing.T) {
	base := "# fsfuzz plan proto=nfs gen=10 round=1 root=open\n"
	for _, step := range []string{
		"01 alice access f0 mode=R_OK",
		"01 alice pathconf d0",
		"01 alice readdirplus d0",
		"01 alice opendir d0 -> alice.h0",
		"01 alice getdents alice.h0 len=512",
	} {
		if _, err := ParsePlan(strings.NewReader(base + step + "\n")); err != nil {
			t.Errorf("gen 10 NFS refused %q: %v", step, err)
		}
		if _, err := ParsePlan(strings.NewReader("# fsfuzz plan proto=nfs gen=9 round=1 root=open\n" + step + "\n")); err == nil {
			t.Errorf("gen 9 NFS accepted %q", step)
		}
		if _, err := ParsePlan(strings.NewReader("# fsfuzz plan gen=10 round=1 root=open\n" + step + "\n")); err == nil {
			t.Errorf("SMB accepted %q", step)
		}
	}
}

func TestNFSRdirplusMountOption(t *testing.T) {
	got := strings.Join(MergeMountOptions([]string{"vers=3"}, nfsProtocol.MountEdits(map[string]string{"rdirplus": "no"})), ",")
	if !strings.Contains(got, "nordirplus") || strings.Contains(got, ",rdirplus") {
		t.Fatalf("rdirplus=no renders %q, want nordirplus", got)
	}
	ok := "# fsfuzz plan proto=nfs gen=10 round=1 root=open mount-options=rdirplus=no\n"
	if _, err := ParsePlan(strings.NewReader(ok)); err != nil {
		t.Errorf("gen 10 rdirplus=no refused: %v", err)
	}
	old := "# fsfuzz plan proto=nfs gen=9 round=1 root=open mount-options=rdirplus=no\n"
	if _, err := ParsePlan(strings.NewReader(old)); err == nil {
		t.Error("gen 9 accepted rdirplus=no")
	}
	v4 := "# fsfuzz plan proto=nfs gen=10 round=1 root=open mount-options=vers=4.1,rdirplus=no\n"
	if _, err := ParsePlan(strings.NewReader(v4)); err != nil {
		t.Errorf("rdirplus=no refused with vers=4.1: %v", err)
	}
}

func TestCollapseNameInvertsExpandPath(t *testing.T) {
	for _, tok := range []string{"L255", "L255M", "ENFD", "X8", "XFF"} {
		if got := CollapseName(ExpandPath(tok)); got != tok {
			t.Errorf("CollapseName(ExpandPath(%q)) = %q, want %q", tok, got, tok)
		}
	}
	if got := CollapseName("f0"); got != "f0" {
		t.Errorf("CollapseName(f0) = %q, want f0", got)
	}
}

func TestExpandPathExactBytes(t *testing.T) {
	if got := ExpandPath("L255M"); got != strings.Repeat("é", 127)+"a" || len(got) != 255 {
		t.Errorf("L255M = %q (len %d), want 127 é then a (len 255)", got, len(got))
	}
	if got := ExpandPath("ENFD"); got != "e\u0301" {
		t.Errorf("ENFD = %q, want %q", got, "e\u0301")
	}
}

func TestParseDirents(t *testing.T) {
	mk := func(name string, typ byte) []byte {
		rec := make([]byte, 19+len(name)+1)
		binary.NativeEndian.PutUint16(rec[16:18], uint16(len(rec)))
		rec[18] = typ
		copy(rec[19:], name)
		return rec
	}
	buf := append(append(mk("f0", unix.DT_REG), mk("d0", unix.DT_DIR)...), mk(".", unix.DT_DIR)...)
	got := parseDirents(buf)
	want := []DirEnt{{Name: "f0", Type: "file"}, {Name: "d0", Type: "dir"}, {Name: ".", Type: "dir"}}
	if !equalDirEnts(got, want) {
		t.Errorf("parseDirents = %+v, want %+v", got, want)
	}
}

func runLocalWorker(t *testing.T, reqs []Request) []Reply {
	t.Helper()
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	for i := range reqs {
		if err := enc.Encode(&reqs[i]); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := RunWorker(WorkerConfig{User: "alice", Auth: "local"}, &in, &out); err != nil {
		t.Fatal(err)
	}
	var reps []Reply
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var r Reply
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		reps = append(reps, r)
	}
	if len(reps) != len(reqs) {
		t.Fatalf("%d replies for %d requests", len(reps), len(reqs))
	}
	return reps
}

func TestWorkerV10OpsLocal(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f0")
	fd, err := unix.Open(f, unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(fd)
	if err := os.Symlink("f0", filepath.Join(dir, "l0")); err != nil {
		t.Fatal(err)
	}
	if fd, err := unix.Open(filepath.Join(dir, "x0001"), unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o644); err == nil {
		_ = unix.Close(fd)
	} else {
		t.Fatal(err)
	}
	reqs := []Request{
		{Step: 1, Op: "access", Path: f, Mode: unix.R_OK | unix.W_OK},
		{Step: 2, Op: "pathconf", Path: dir},
		{Step: 3, Op: "opendir", Path: dir, Slot2: "ref:alice.h0"},
		{Step: 4, Op: "getdents", Slot: "ref:alice.h0", Len: 4096},
		{Step: 5, Op: "getdents", Slot: "ref:alice.h0", Len: 4096},
		{Step: 6, Op: "close", Slot: "ref:alice.h0"},
		{Step: 7, Op: "readdirplus", Path: dir},
		{Step: 8, Op: "access", Path: f, Mode: unix.X_OK},
	}
	reps := runLocalWorker(t, reqs)
	for i, want := range []int{0, 0, 0, 0, 0, 0, 0, int(unix.EACCES)} {
		if reps[i].Errno != want {
			t.Errorf("step %d: errno %s, want %s", i+1, errName(reps[i].Errno), errName(want))
		}
	}
	if reps[1].Out == nil || reps[1].Out.Namelen == 0 {
		t.Errorf("pathconf namelen: %+v", reps[1].Out)
	}
	if reps[3].Out == nil || len(reps[3].Out.Dir) == 0 || reps[3].Out.Eof {
		t.Errorf("first getdents: %+v", reps[3].Out)
	}
	if reps[4].Out == nil || !reps[4].Out.Eof {
		t.Errorf("second getdents at EOF: %+v", reps[4].Out)
	}
	if reps[6].Out == nil || len(reps[6].Out.Dir) != 3 || reps[6].Out.Dir[0].Stat == nil {
		t.Fatalf("readdirplus: %+v", reps[6].Out)
	}
	byName := map[string]DirEnt{}
	for _, e := range reps[6].Out.Dir {
		byName[e.Name] = e
	}
	if l := byName["l0"]; l.Stat == nil || l.Stat.Type != "symlink" {
		t.Errorf("readdirplus l0: %+v, want the link's own attributes", l)
	}
	if f := byName["x0001"]; f.Stat != nil {
		t.Errorf("readdirplus filler stat = %+v, want nil", f.Stat)
	}
}

// Every generated generator-10 NFS step resolves, including access modes.
func TestGeneratorV10StepsResolve(t *testing.T) {
	r := &Runner{env: Env{Proto: "nfs", RefRoot: t.TempDir(), DutRoot: t.TempDir()}, resolver: testResolver()}
	for round := uint64(1); round <= 2000; round++ {
		p, err := Generate("nfs", 10, round)
		if err != nil {
			t.Fatal(err)
		}
		r.mount.done(p.MountOptions)
		for i, s := range p.Steps {
			if _, err := r.resolve(round, "r1", SideRef, i+1, s); err != nil {
				t.Fatalf("round %d step %d %s: %v", round, i+1, FormatStep(i+1, s), err)
			}
		}
	}
}

func TestParseRefusesBadAccessModeAndOffGate(t *testing.T) {
	for _, tc := range []struct{ head, line string }{
		{"# fsfuzz plan proto=nfs gen=10 round=1 root=open", "01 alice access f0 mode=R_OK|BOGUS"},
		{"# fsfuzz plan proto=nfs gen=10 round=1 root=open", "01 alice access f0 mode=0777"},
	} {
		text := tc.head + "\n" + tc.line + "\n"
		if _, err := ParsePlan(strings.NewReader(text)); err == nil {
			t.Errorf("accepted %q", text)
		}
	}
	// off= is refused outside NFS generator 10.
	for _, head := range []string{
		"# fsfuzz plan gen=10 round=1 root=open",
		"# fsfuzz plan proto=nfs gen=9 round=1 root=open",
	} {
		text := head + "\n# tree file f0 len=1 data=zero off=4096\n"
		if _, err := ParsePlan(strings.NewReader(text)); err == nil {
			t.Errorf("accepted %q", text)
		}
	}
	ok := "# fsfuzz plan proto=nfs gen=10 round=1 root=open\n# tree file f0 len=1 data=zero off=4096\n"
	if _, err := ParsePlan(strings.NewReader(ok)); err != nil {
		t.Errorf("gen 10 NFS off= refused: %v", err)
	}
	neg := "# fsfuzz plan proto=nfs gen=10 round=1 root=open\n# tree file f0 len=1 data=zero off=-1\n"
	if _, err := ParsePlan(strings.NewReader(neg)); err == nil {
		t.Error("accepted negative off=")
	}
	dirOff := "# fsfuzz plan proto=nfs gen=10 round=1 root=open\n# tree dir d0 off=4096\n"
	if _, err := ParsePlan(strings.NewReader(dirOff)); err == nil {
		t.Error("accepted off= on a directory")
	}
	negLen := "# fsfuzz plan proto=nfs gen=10 round=1 root=open\n# tree file f0 len=0-1 data=zero\n"
	if _, err := ParsePlan(strings.NewReader(negLen)); err == nil {
		t.Error("accepted negative tree len=")
	}
	for _, head := range []string{
		"# fsfuzz plan proto=nfs gen=9 round=1 root=open",
		"# fsfuzz plan gen=10 round=1 root=open",
	} {
		text := head + "\n01 alice access X8 mode=F_OK\n"
		if _, err := ParsePlan(strings.NewReader(text)); err == nil {
			t.Errorf("accepted reserved token under %q", head)
		}
	}
}

func TestPrepareRawPaths(t *testing.T) {
	p := filepath.Join(t.TempDir(), "d0", string([]byte{0xe9}))
	req := &Request{Path: p, Path2: p + string([]byte{0xff}), Target: string([]byte{0xff})}
	prepareRawPaths(req)
	if string(req.PathRaw) != p || string(req.Path2Raw) != p+string([]byte{0xff}) || string(req.TargetRaw) != string([]byte{0xff}) {
		t.Fatalf("raw paths not populated: %+v", req)
	}
	clean := &Request{Path: "/tmp/f0"}
	prepareRawPaths(clean)
	if clean.PathRaw != nil || clean.Path2Raw != nil || clean.TargetRaw != nil {
		t.Fatalf("clean paths got raw fields: %+v", clean)
	}
}

func TestWorkerNonUTF8NameRoundTrip(t *testing.T) {
	dir := t.TempDir()
	name := string([]byte{0xe9})
	path := filepath.Join(dir, name)
	reqs := []Request{
		{Step: 1, Op: "open", Path: path, PathRaw: []byte(path), Flags: unix.O_CREAT | unix.O_WRONLY, Mode: 0o644, Slot2: "ref:alice.h0"},
		{Step: 2, Op: "close", Slot: "ref:alice.h0"},
		{Step: 3, Op: "readdir", Path: dir},
	}
	reps := runLocalWorker(t, reqs)
	if reps[0].Errno != 0 || reps[2].Errno != 0 {
		t.Fatalf("errnos %v %v", reps[0].Errno, reps[2].Errno)
	}
	found := false
	for _, e := range reps[2].Out.Dir {
		if entName(e) == name {
			found = true
		}
	}
	if !found {
		t.Fatalf("raw name missing from %+v", reps[2].Out.Dir)
	}
}

func mustJSONLine(t *testing.T, v any) []byte {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func runLocalWorkerLines(t *testing.T, data []byte) []Reply {
	t.Helper()
	var out bytes.Buffer
	if err := RunWorker(WorkerConfig{User: "admin", Auth: "local"}, bytes.NewReader(data), &out); err != nil {
		t.Fatal(err)
	}
	var reps []Reply
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var r Reply
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		reps = append(reps, r)
	}
	return reps
}
