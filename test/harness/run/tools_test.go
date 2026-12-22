package run

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/cubbit/dittofs/test/harness/fixture"
	"github.com/cubbit/dittofs/test/harness/registry"
	"github.com/cubbit/dittofs/test/harness/report"
)

// Suites of the test tools: pjd runs pjdfstest's tests, found below {tools},
// and pynfs by its path there; only runs pjdfstest's tests alone, in two
// cells.
const toolsSuite = `suites:
  pjd:
    cmd: [ "sh {test}", "{tools}/pynfs/bin/pynfs-4.1 {test}" ]
    tests: "{tools}/pjdfstest/tests/*/*.t"
  only:
    cmd: "sh {test} {p}"
    tests: "{tools}/pjdfstest/tests/*/*.t"
    matrix: { p: [a, b] }
  plain: { cmd: "true" }
`

// The walk pjdfstest's misc.sh does to find its binary, from the directory of
// the test that sources it up to /.
const miscSh = `maindir=${dir:-$(dirname "$0")}
while [ "$maindir" != / ]; do
	if [ -f "$maindir/pjdfstest" -a -x "$maindir/pjdfstest" ]; then
		break
	fi
	maindir=$(cd $maindir/../; pwd)
done
"$maindir/pjdfstest" "$maindir"
`

// fakeTools writes pjdfstest and pynfs under dir as nix builds them, the
// pjdfstest binary in bin and beside its tests in share/pjdfstest, and returns
// the file their programs record each call in.
func fakeTools(t *testing.T, dir string) string {
	t.Helper()
	calls := filepath.Join(dir, "calls")
	test := "#!/bin/sh\ndir=`dirname $0`\n. ${dir}/../misc.sh\n"
	binary := "#!/bin/sh\necho \"pjdfstest $1\" >> " + calls + "\n"
	files := map[string]string{
		"pjdfstest/bin/pjdfstest":                        binary,
		"pjdfstest/share/pjdfstest/pjdfstest":            binary,
		"pjdfstest/share/pjdfstest/tests/misc.sh":        miscSh,
		"pjdfstest/share/pjdfstest/tests/conf":           "",
		"pjdfstest/share/pjdfstest/tests/chmod/00.t":     test,
		"pjdfstest/share/pjdfstest/tests/chmod/01.t":     test,
		"pjdfstest/share/pjdfstest/tests/chmod/notes.md": "",
		"pjdfstest/share/pjdfstest/tests/open/00.t":      test + "exit 1\n",
		"pynfs/bin/pynfs-4.0":                            "#!/bin/sh\necho \"pynfs-4.0 $*\" >> " + calls + "\n",
		"pynfs/bin/pynfs-4.1":                            "#!/bin/sh\necho \"pynfs-4.1 $*\" >> " + calls + "\n",
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return calls
}

// fakeNix puts a nix on PATH that prints the fake tools' directories for
// their packages, and fails when a credential only dt's services read reaches
// it, and returns the file it records each call in.
func fakeNix(t *testing.T, outs string) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "nix.log")
	script := "#!/bin/sh\n[ -z \"$LOCALSTACK_AUTH_TOKEN$LOCALSTACK_API_KEY\" ] || { echo \"a LocalStack credential reached nix\" >&2; exit 1; }\n" +
		"echo \"$(pwd -P) $*\" >> " + log + "\ncase \"$2\" in\n" +
		".#pjdfstest) echo " + filepath.Join(outs, "pjdfstest") + " ;;\n" +
		".#pynfs) echo " + filepath.Join(outs, "pynfs") + " ;;\n*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "nix"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DT_IN_CONTAINER", "")
	t.Setenv("LOCALSTACK_AUTH_TOKEN", "withheld") // the fake refuses to run with it
	t.Setenv("LOCALSTACK_API_KEY", "withheld")
	return log
}

func lines(t *testing.T, file string) []string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// {tools} is laid out from what nix builds of the flake's pjdfstest and
// pynfs, in the repository: pjdfstest's tests find its binary through it,
// each test is named by its path below the tests directory and runs by its
// file, and pynfs runs by its path there. A suite that doesn't name {tools}
// never builds them.
func TestToolsFromNix(t *testing.T) {
	root, r := repo(t, toolsSuite, nil)
	outs := t.TempDir()
	calls := fakeTools(t, outs)
	nixLog := fakeNix(t, outs)

	if rep, _ := runTarget(t, root, r, "plain", false); rep.Outcomes[0].Result != report.Passed {
		t.Fatalf("plain: %+v", rep.Outcomes)
	}
	if _, err := os.Stat(nixLog); err == nil {
		t.Error("a suite without {tools} built them")
	}

	rep, _ := runTarget(t, root, r, "pjd", false)
	tools := filepath.Join(rep.Dir, "tools")
	o := rep.Outcomes[0]
	open := filepath.Join(tools, "pjdfstest", "tests", "open", "00.t")
	if o.Result != report.Failed || o.Note != "open/00.t: `sh "+open+"` exited 1" {
		t.Errorf("outcome %+v", o)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	wantNix := []string{
		real + " build .#pjdfstest --no-link --print-out-paths",
		real + " build .#pynfs --no-link --print-out-paths",
	}
	if got := lines(t, nixLog); !slices.Equal(got, wantNix) {
		t.Errorf("nix calls %q, want %q", got, wantNix)
	}
	var want []string
	for _, test := range []string{"chmod/00.t", "chmod/01.t", "open/00.t"} {
		want = append(want, "pjdfstest "+filepath.Join(tools, "pjdfstest"),
			"pynfs-4.1 "+filepath.Join(tools, "pjdfstest", "tests", filepath.FromSlash(test)))
	}
	if got := lines(t, calls); !slices.Equal(got, want) {
		t.Errorf("calls\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A suite gets only the tools it names, each laid out once per run: a
// pjdfstest suite runs without pynfs, and its second cell keeps the first's
// link.
func TestToolsOnlyNamed(t *testing.T) {
	root, r := repo(t, toolsSuite, nil)
	outs := t.TempDir()
	fakeTools(t, outs)
	if err := os.RemoveAll(filepath.Join(outs, "pynfs")); err != nil {
		t.Fatal(err)
	}
	nixLog := fakeNix(t, outs)
	rep, _ := runTarget(t, root, r, "only", false)
	if len(rep.Outcomes) != 2 {
		t.Fatalf("outcomes %+v", rep.Outcomes)
	}
	for _, o := range rep.Outcomes {
		if o.Result != report.Failed || !strings.HasPrefix(o.Note, "open/00.t: ") {
			t.Errorf("outcome %+v", o)
		}
	}
	if got := lines(t, nixLog); len(got) != 1 || !strings.HasSuffix(got[0], " build .#pjdfstest --no-link --print-out-paths") {
		t.Errorf("nix calls %q", got)
	}
	if _, err := os.Lstat(filepath.Join(rep.Dir, "tools", "pynfs")); err == nil {
		t.Error("pynfs was laid out for a suite that doesn't name it")
	}
}

// {tools}/pjdfstest links to pjdfstest's share/pjdfstest, its binary beside
// its tests, and {tools}/pynfs to pynfs. A link already there is kept and
// nothing is built for it, so laying out again never removes what another
// cell uses. Inside dtc the links are to the image's copies, and nix isn't
// called.
func TestToolsLayout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the tools are laid out where they run")
	}
	dtcTools = t.TempDir()
	t.Cleanup(func() { dtcTools = "/opt" })
	fakeTools(t, dtcTools)
	nixLog := fakeNix(t, t.TempDir())
	t.Setenv("DT_IN_CONTAINER", "1")
	tools := t.TempDir()
	links := map[string]string{
		"pjdfstest": filepath.Join(dtcTools, "pjdfstest", "share", "pjdfstest"),
		"pynfs":     filepath.Join(dtcTools, "pynfs"),
	}
	for range 2 {
		if err := layOutTools(context.Background(), t.TempDir(), tools, []string{"pjdfstest", "pynfs"}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		for name, target := range links {
			if got, err := os.Readlink(filepath.Join(tools, name)); err != nil || got != target {
				t.Errorf("%s: link to %q, %v; want %q", name, got, err, target)
			}
		}
		dtcTools = t.TempDir() // no tools here: laying out again builds nothing
	}
	for _, p := range []string{"pjdfstest/pjdfstest", "pjdfstest/tests/misc.sh", "pjdfstest/tests/chmod/00.t", "pynfs/bin/pynfs-4.1"} {
		if _, err := os.Stat(filepath.Join(tools, filepath.FromSlash(p))); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	if _, err := os.Stat(nixLog); err == nil {
		t.Error("nix was called inside dtc")
	}
}

// {tools}/cthon04 is a copy its user can write, though nix's store holds the
// tool read-only: general cps its sources to the mount, keeping their modes.
// A copy already there is kept.
func TestToolsCopyCthon04(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the tools are laid out where they run")
	}
	dtcTools = t.TempDir()
	t.Cleanup(func() { dtcTools = "/opt" })
	tree := filepath.Join(dtcTools, "cthon04", "share", "cthon04")
	for _, d := range []string{filepath.Join(dtcTools, "cthon04", "bin"), filepath.Join(tree, "general")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tree, "general", "Makefile"), []byte("copy:\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DT_IN_CONTAINER", "1")
	tools := t.TempDir()
	for range 2 {
		if err := layOutTools(context.Background(), t.TempDir(), tools, []string{"cthon04"}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		dtcTools = t.TempDir() // no tools here: laying out again keeps the copy
	}
	info, err := os.Lstat(filepath.Join(tools, "cthon04"))
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Fatalf("{tools}/cthon04 is %v; want a directory", info.Mode())
	}
	makefile := filepath.Join(tools, "cthon04", "general", "Makefile")
	if info, err = os.Stat(makefile); err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o200 == 0 {
		t.Errorf("%s is %v; want it writable by its owner", makefile, info.Mode())
	}
	if data, err := os.ReadFile(makefile); err != nil || string(data) != "copy:\n" {
		t.Errorf("%s holds %q, %v", makefile, data, err)
	}
}

// The registry's pjdfstest and pynfs cells each name the one tool they use,
// and pynfs's command runs pynfs-4.{minor} from it, selecting all and the
// flags of the tests RFC 21 §13 expects to fail that its minor's tree holds,
// or the tests a run names, unchanged. Its minor-2 option runs pynfs-4.1 at
// minor 2 as minor 1 selects, its Kerberos option runs pynfs-4.0 over krb5,
// leaving GSS6 out, and its reboot option, nightly, selects the reboot flag
// at minors 0 and 1, with {restart} as pynfs's serverhelper.
func TestRegistryNamesItsTools(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the tools are laid out where they run")
	}
	dtcTools = t.TempDir()
	t.Cleanup(func() { dtcTools = "/opt" })
	calls := fakeTools(t, dtcTools)
	t.Setenv("DT_IN_CONTAINER", "1")
	tools := t.TempDir()
	if err := layOutTools(context.Background(), t.TempDir(), tools, []string{"pynfs"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	r, err := registry.Load("../../..")
	if err != nil {
		t.Fatal(err)
	}
	// What each pynfs cell runs, by its option and minor: the pynfs it
	// calls, the minor version it asks for, its security flavour, the
	// arguments before its selection and what a run naming no tests selects.
	type pynfs struct{ bin, minor, security, before, all string }
	want := map[string]pynfs{
		"/0":        {"pynfs-4.0", "0", "sys", "", "all delegations writedelegations fairlocks noREBT8 CIDCF2 LKU6c LOCK11g LOCK13a LOCK8c LOOKP6 RD13 RD4 RD9g SATT1a SATT1s SATT9 WRT10g"},
		"/1":        {"pynfs-4.1", "1", "sys", "", "all courteous destroy_session callback exchange_id"},
		"minor-2/2": {"pynfs-4.1", "2", "sys", "", "all courteous destroy_session callback exchange_id COPY5"},
		"kerberos/": {"pynfs-4.0", "0", "krb5", "", "all gss noGSS6"},
		"reboot/0":  {"pynfs-4.0", "0", "sys", "--serverhelper /fixture/restart ", "reboot"},
		"reboot/1":  {"pynfs-4.1", "1", "sys", "--serverhelper /fixture/restart ", "reboot"},
	}
	for _, unit := range []struct{ suite, option, tier string }{{"pjdfstest", "", "pr"}, {"pynfs", "", "pr"}, {"pynfs", "minor-2", "pr"}, {"pynfs", "kerberos", "pr"}, {"pynfs", "reboot", "nightly"}} {
		cells, err := Select("../../..", r, unit.suite, unit.option, unit.tier, nil, nil, nil)
		if err != nil || len(cells) == 0 {
			t.Fatalf("%s %s: %+v, %v", unit.suite, unit.option, cells, err)
		}
		for _, c := range cells {
			if got := c.Unit.Tools(); !slices.Equal(got, []string{unit.suite}) {
				t.Errorf("%s names the tools %q", c.Name, got)
			}
			if unit.suite != "pynfs" {
				continue
			}
			w, ok := want[unit.option+"/"+c.Matrix["minor"]]
			if !ok {
				t.Errorf("%s: no pynfs cell expected at option %q, minor %q", c.Name, unit.option, c.Matrix["minor"])
				continue
			}
			matrix := c.Unit.Matrix.Fill(c.Matrix)
			spec, err := cellFixture(*c.Unit.Fixture, matrix)
			if err != nil {
				t.Fatal(err)
			}
			vals := map[string]string{"tools": tools, "out": "/out"}
			maps.Copy(vals, matrix)
			for _, k := range fixture.Placeholders(spec) {
				vals[k] = "/fixture/" + k
			}
			vals["server"], vals["nfs-port"] = "10.0.0.1", "12049"
			for _, sel := range []struct{ names, want string }{{c.Unit.Names, w.all}, {"LOCK1 OPEN2", "LOCK1 OPEN2"}} {
				argv, err := fill(c.Unit.Cmd[0], vals, map[string][]string{"names": strings.Fields(sel.names)})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(calls); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil {
					t.Fatalf("%s: %v: %s", c.Name, err, out)
				}
				data, err := os.ReadFile(calls)
				if err != nil {
					t.Fatalf("%s didn't run pynfs: %v", c.Name, err)
				}
				prefix := w.bin + " 10.0.0.1:12049/export --minorversion " + w.minor + " "
				got := strings.TrimSpace(string(data))
				if !strings.HasPrefix(got, prefix) || !strings.Contains(got, " --security "+w.security+" ") || !strings.HasSuffix(got, "/out/junit.xml "+w.before+sel.want) {
					t.Errorf("%s naming %q ran %q, want %s at minor %s over %s with %q selecting %q", c.Name, sel.names, got, w.bin, w.minor, w.security, w.before, sel.want)
				}
			}
			if w.security != "krb5" {
				continue
			}
			env, err := suiteEnv(c.Unit, c.Tier, vals, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, kv := range []string{"KRB5_CONFIG=/fixture/krb5-conf", "KRB5CCNAME=/fixture/krb5-ccache"} {
				if !slices.Contains(env, kv) {
					t.Errorf("%s's environment %q, want %s", c.Name, env, kv)
				}
			}
		}
	}
}

// Tests below {tools} are chosen by name or file name when the cell runs, so
// selecting them builds nothing; a name that picks none leaves the cell not
// run, with nothing run.
func TestToolsSelect(t *testing.T) {
	root, r := repo(t, toolsSuite, nil)
	outs := t.TempDir()
	calls := fakeTools(t, outs)
	nixLog := fakeNix(t, outs)
	run := func(names ...string) (Report, string) {
		t.Helper()
		cells, err := Select(root, r, "pjd", "", "pr", nil, nil, names)
		if err != nil || len(cells) != 1 || !slices.Equal(cells[0].Tests, names) {
			t.Fatalf("%q: cells %+v, %v", names, cells, err)
		}
		if _, err := os.Stat(nixLog); err == nil {
			t.Fatal("selecting tests built the tools")
		}
		var out bytes.Buffer
		rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(nixLog)
		return rep, out.String()
	}

	rep, out := run("chmod/00.t")
	if rep.Outcomes[0].Result != report.Passed || strings.Contains(out, "chmod/01.t") || len(lines(t, calls)) != 2 {
		t.Errorf("chmod/00.t: %+v\n%s", rep.Outcomes[0], out)
	}
	_ = os.Remove(calls)
	rep, _ = run("00.t")
	if o := rep.Outcomes[0]; o.Result != report.Failed || !strings.HasPrefix(o.Note, "open/00.t: ") || len(lines(t, calls)) != 4 {
		t.Errorf("00.t: %+v", o)
	}
	_ = os.Remove(calls)
	rep, _ = run("chmod/00.t", "chmod/99.t")
	if o := rep.Outcomes[0]; o.Result != report.NotRun || o.Note != `no test "chmod/99.t" in {tools}/pjdfstest/tests/*/*.t` || rep.Status() != 2 {
		t.Errorf("chmod/99.t: %+v", o)
	}
	if _, err := os.Stat(calls); err == nil {
		t.Error("a test ran though a name picked none")
	}
}

// When the tools can't be had, the cell doesn't run, and says why: what nix
// built lacks a tool's programs, or nix failed, or isn't installed.
func TestToolsMissing(t *testing.T) {
	root, r := repo(t, toolsSuite, nil)
	outs := t.TempDir()
	fakeTools(t, outs)
	if err := os.RemoveAll(filepath.Join(outs, "pynfs", "bin")); err != nil {
		t.Fatal(err)
	}
	fakeNix(t, outs)
	rep, _ := runTarget(t, root, r, "pjd", false)
	if o := rep.Outcomes[0]; o.Result != report.NotRun || !strings.HasPrefix(o.Note, "the test tools: ") || !strings.Contains(o.Note, filepath.Join("pynfs", "bin")) || rep.Status() != 2 {
		t.Errorf("no pynfs programs: %+v", o)
	}

	nix := t.TempDir()
	if err := os.WriteFile(filepath.Join(nix, "nix"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", nix)
	rep, _ = runTarget(t, root, r, "pjd", false)
	if o := rep.Outcomes[0]; o.Result != report.NotRun || o.Note != "the test tools: `nix build .#pjdfstest --no-link --print-out-paths` exited 1" {
		t.Errorf("nix failed: %+v", o)
	}

	t.Setenv("PATH", t.TempDir())
	rep, _ = runTarget(t, root, r, "pjd", false)
	if o := rep.Outcomes[0]; o.Result != report.NotRun || !strings.Contains(o.Note, "nix isn't installed") {
		t.Errorf("no nix: %+v", o)
	}
}

// The dtc image checks each tool out at the revision flake.lock pins for its
// source, so its copies under /opt, which dt takes inside dtc, are what nix
// builds elsewhere. A revision changed on one side only fails.
func TestDtcToolsMatchFlakeLock(t *testing.T) {
	lock, err := os.ReadFile("../../../flake.lock")
	if err != nil {
		t.Fatal(err)
	}
	dockerfile, err := os.ReadFile("../docker/dev.Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range pinDrift(lock, dockerfile) {
		t.Error(d)
	}
	changed := strings.Replace(string(dockerfile), "PYNFS_REV=", "PYNFS_REV=0", 1)
	if d := pinDrift(lock, []byte(changed)); len(d) != 1 || !strings.Contains(d[0], "PYNFS_REV=0") {
		t.Errorf("a changed revision gives %q", d)
	}
}

// pinDrift compares, for each tool dt has, the revision flake.lock pins for
// its NAME-src input with the NAME_REV the Dockerfile checks out, and says
// how each differs.
func pinDrift(lock, dockerfile []byte) []string {
	var l struct {
		Nodes map[string]struct{ Locked struct{ Rev string } }
	}
	if err := json.Unmarshal(lock, &l); err != nil {
		return []string{"flake.lock: " + err.Error()}
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(registry.ToolDirs)) {
		input, arg := name+"-src", strings.ToUpper(name)+"_REV"
		pinned := l.Nodes[input].Locked.Rev
		m := regexp.MustCompile(`(?m)^ARG ` + arg + `=(\S+)\r?$`).FindSubmatch(dockerfile)
		switch {
		case pinned == "":
			out = append(out, "flake.lock pins no "+input)
		case m == nil:
			out = append(out, "the Dockerfile sets no "+arg)
		case string(m[1]) != pinned:
			out = append(out, fmt.Sprintf("the Dockerfile has %s=%s, but flake.lock pins %s at %s", arg, m[1], input, pinned))
		}
	}
	return out
}

// The images build with the Go release the root module's toolchain line
// names, as the workflows read it there, and so does the operator's module:
// moving that one line moves them all. A golang tag or a toolchain line that
// differs fails, and so does a golangci-lint pin other than the dtc image's.
func TestImagesUseTheModuleToolchain(t *testing.T) {
	read := func(path string) []byte {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	files := map[string][]byte{}
	for _, f := range []string{"go.mod", "k8s/dittofs-operator/go.mod", "Dockerfile", "Dockerfile.foundationdb", "k8s/dittofs-operator/Dockerfile", "test/harness/docker/dev.Dockerfile"} {
		files[f] = read(f)
	}
	for _, d := range toolchainDrift(files) {
		t.Error(d)
	}
	for _, c := range []struct{ path, old, new string }{
		{"k8s/dittofs-operator/Dockerfile", "golang:", "golang:0"},
		{"Dockerfile.foundationdb", "golang:", "golang:0"},
		{"k8s/dittofs-operator/go.mod", "toolchain go", "toolchain go0"},
		{"Dockerfile", "FROM alpine", "FROM golang:0"}, // a later stage
	} {
		changed := maps.Clone(files)
		changed[c.path] = bytes.Replace(files[c.path], []byte(c.old), []byte(c.new), 1)
		if d := toolchainDrift(changed); len(d) != 1 || !strings.Contains(d[0], c.path) {
			t.Errorf("%q for %q in %s gives %q", c.new, c.old, c.path, d)
		}
	}
	want := regexp.MustCompile(`golangci-lint@(v[0-9.]+)`).FindSubmatch(files["test/harness/docker/dev.Dockerfile"])[1]
	for f, pin := range map[string]string{
		".github/workflows/tests.yml":          `(?m)^\s+repo: golangci/golangci-lint\r?\n\s+tag: (v[0-9.]+)\r?$`,
		"k8s/dittofs-operator/Makefile":        `(?m)^GOLANGCI_LINT_VERSION \?= (v[0-9.]+)\r?$`,
		"test/lint-extra/generate-baseline.sh": `(?m)^go run github\.com/golangci/golangci-lint/v2/cmd/golangci-lint@(v[0-9.]+) \\`,
	} {
		ms := regexp.MustCompile(pin).FindAllSubmatch(read(f), -1)
		if len(ms) == 0 {
			t.Errorf("%s pins no golangci-lint", f)
		}
		for _, m := range ms {
			if !bytes.Equal(m[1], want) {
				t.Errorf("%s pins golangci-lint %s, want %s", f, m[1], want)
			}
		}
	}
}

// Every step that sets up Go, in a workflow or a composite action, takes its
// release from a go.mod whose toolchain line TestImagesUseTheModuleToolchain
// checks: setup-go sets GOTOOLCHAIN=local, so a step that names a version
// itself, or none, builds with whatever release that gives it.
func TestWorkflowsUseTheModuleToolchain(t *testing.T) {
	root := filepath.Join("..", "..", "..", ".github")
	files := map[string][]byte{}
	for _, glob := range []string{"workflows/*.y*ml", "actions/*/action.y*ml"} {
		paths, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(glob)))
		if err != nil {
			t.Fatal(err)
		}
		if len(paths) == 0 {
			t.Fatalf("no file matches .github/%s", glob)
		}
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				t.Fatal(err)
			}
			files[filepath.ToSlash(rel)] = data
		}
	}
	for _, d := range goSetupDrift(files) {
		t.Error(d)
	}
	const cached = "uses: ./.github/actions/go-cache"
	for _, c := range []struct{ path, old, new string }{
		{"workflows/journal-platforms.yml", cached, cached + "\n        with:\n          go-version: 1.26.x"},
		{"workflows/tests.yml", "go-version-file: go.mod", "go-version: 1.26.x"},
		{"workflows/tests.yml", "go-version-file: go.mod", "check-latest: true"}, // the runner's own Go
		{"actions/go-cache/action.yml", "go-version-file: ${{", "go-version: ${{"},
		{"actions/go-cache/action.yml", "default: go.mod", "default: ''"}, // every caller naming none floats
		{"workflows/tests.yml", "go-version-file: go.mod", "go-version-file: pkg/remote/testdata/walk/go.mod"},
	} {
		changed := maps.Clone(files)
		changed[c.path] = bytes.Replace(files[c.path], []byte(c.old), []byte(c.new), 1)
		if d := goSetupDrift(changed); len(d) != 1 || !strings.Contains(d[0], c.path) {
			t.Errorf("%q for %q in %s gives %q", c.new, c.old, c.path, d)
		}
	}
}

// goSetupDrift names each step of files, by path, that sets up Go, through
// setup-go or the go-cache action, from anything but a checked go.mod.
func goSetupDrift(files map[string][]byte) []string {
	var out []string
	for _, path := range slices.Sorted(maps.Keys(files)) {
		var walk func(v any)
		walk = func(v any) {
			switch v := v.(type) {
			case []any:
				for _, e := range v {
					walk(e)
				}
			case map[string]any:
				for _, k := range slices.Sorted(maps.Keys(v)) {
					walk(v[k])
				}
				uses, _ := v["uses"].(string)
				cached := uses == "./.github/actions/go-cache"
				if !cached && !strings.HasPrefix(uses, "actions/setup-go@") {
					return
				}
				with, _ := v["with"].(map[string]any)
				file, named := with["go-version-file"]
				if !named && cached {
					file = "go.mod" // the action's default
				}
				from := []any{"go.mod", "k8s/dittofs-operator/go.mod"}
				if path == "actions/go-cache/action.yml" {
					from = []any{"${{ inputs.go-version-file }}"} // its callers', checked at each
				}
				if version, ok := with["go-version"]; ok || !slices.Contains(from, file) {
					out = append(out, fmt.Sprintf("%s: %s has go-version %v and go-version-file %v, want go-version-file alone, one of %v", path, uses, version, file, from))
				}
			}
		}
		var doc any
		if err := yaml.Unmarshal(files[path], &doc); err != nil {
			out = append(out, path+": "+err.Error())
		}
		walk(doc)
		if path == "actions/go-cache/action.yml" {
			top, _ := doc.(map[string]any)
			inputs, _ := top["inputs"].(map[string]any)
			input, _ := inputs["go-version-file"].(map[string]any)
			if def := input["default"]; def != "go.mod" {
				out = append(out, fmt.Sprintf("%s: go-version-file defaults to %v, want go.mod, the default its callers are read with", path, def))
			}
		}
	}
	return out
}

// The envtest the operator cell gets in CI is the Kubernetes minor of the
// operator's k8s.io/api, the one a local make test picks, so a bump of either
// alone fails here instead of testing against another API server.
func TestEnvtestFollowsTheOperatorsKubernetes(t *testing.T) {
	read := func(path string) []byte {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	api := regexp.MustCompile(`(?m)^\s+k8s\.io/api v0\.(\d+)\.`).FindSubmatch(read("k8s/dittofs-operator/go.mod"))
	tag := regexp.MustCompile(`(?m)^\s+tag: envtest-v1\.(\d+)\.\d+\r?$`).FindSubmatch(read(".github/workflows/tests.yml"))
	if api == nil || tag == nil {
		t.Fatalf("k8s.io/api in the operator's go.mod: %q; envtest's tag in tests.yml: %q", api, tag)
	}
	if !bytes.Equal(api[1], tag[1]) {
		t.Errorf("tests.yml fetches envtest 1.%s, but the operator's k8s.io/api is 1.%s", tag[1], api[1])
	}
}

// toolchainDrift says how each of files, by path, differs from go.mod's
// toolchain release: another module's toolchain line, or the golang image
// tag of any of a Dockerfile's stages.
func toolchainDrift(files map[string][]byte) []string {
	toolchain := regexp.MustCompile(`(?m)^toolchain go(\S+)\r?$`)
	golang := regexp.MustCompile(`(?m)^FROM .*\bgolang:([0-9.]+)\b`)
	m := toolchain.FindSubmatch(files["go.mod"])
	if m == nil {
		return []string{"go.mod has no toolchain line"}
	}
	want := string(m[1])
	var out []string
	for _, path := range slices.Sorted(maps.Keys(files)) {
		re := golang
		switch {
		case path == "go.mod":
			continue
		case strings.HasSuffix(path, "go.mod"):
			re = toolchain
		}
		got := re.FindAllSubmatch(files[path], -1)
		if got == nil {
			out = append(out, path+" names no Go release")
		}
		for _, g := range got {
			if string(g[1]) != want {
				out = append(out, fmt.Sprintf("%s has Go %s, but go.mod's toolchain is go%s", path, g[1], want))
			}
		}
	}
	return out
}
