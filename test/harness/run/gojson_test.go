package run

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/test/harness/fixture"
	"github.com/cubbit/dittofs/test/harness/plan"
	"github.com/cubbit/dittofs/test/harness/registry"
	"github.com/cubbit/dittofs/test/harness/report"
)

// goModule is a module with tests that pass, fail, skip and fail in a
// subtest.
var goModule = map[string]string{
	"go.mod": "module example.com/m\n\ngo 1.21\n",
	"a/a_test.go": `package a

import "testing"

func TestPass(t *testing.T) {}
func TestFail(t *testing.T) { t.Fatal("broke") }
func TestSkip(t *testing.T) { t.Skip("nothing to check here") }
func TestParent(t *testing.T) {
	t.Run("good", func(t *testing.T) {})
	t.Run("bad", func(t *testing.T) { t.Fatal("sub broke") })
}
`,
}

// goRun runs target of a go-json registry y in a module of files, choosing
// tests, and returns the outcome and what the run printed.
func goRun(t *testing.T, y string, files map[string]string, tests ...string) (report.Cell, string, string) {
	t.Helper()
	root, r := anyRepo(t, y, files)
	cells, err := Select(root, r, "g", "", "pr", nil, nil, tests)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out})
	if err != nil {
		t.Fatal(err)
	}
	return rep.Outcomes[0], out.String(), rep.Dir
}

// Each test and subtest is a test case: a failed one fails the cell, and the
// note counts them and names the failed ones, without a parent whose subtest
// failed. The tests' own output passes through as go test -v prints it, and
// the events stay in a file.
func TestGoJSONGradesEachTest(t *testing.T) {
	o, out, dir := goRun(t, "suites:\n  g: { cmd: go test ./..., format: go-json }\n", goModule)
	if want := "2 passed, 3 failed, 1 skipped: TestFail, TestParent/bad"; o.Result != report.Failed || o.Note != want {
		t.Errorf("outcome %+v, want failed with %q", o, want)
	}
	if !strings.Contains(out, "--- FAIL: TestFail") || strings.Contains(out, `"Action"`) {
		t.Errorf("output isn't go test -v's:\n%s", out)
	}
	if events, err := os.ReadFile(filepath.Join(dir, "g", "go-test-1.json")); err != nil || !bytes.Contains(events, []byte(`"Action":"fail"`)) {
		t.Errorf("events file: %v", err)
	}
}

// -count=1 is added, so a second run doesn't replay the first from the cache.
func TestGoJSONNeverReplaysTheCache(t *testing.T) {
	files := map[string]string{"go.mod": goModule["go.mod"], "a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestPass(t *testing.T) {}\n"}
	root, r := anyRepo(t, "suites:\n  g: { cmd: go test ./..., format: go-json }\n", files)
	cells, err := Select(root, r, "g", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		var out bytes.Buffer
		if _, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "(cached)") {
			t.Fatalf("run %d replayed the cache:\n%s", i+1, out.String())
		}
	}
}

// A cell where no test ran didn't run, as when its -run matched nothing; a
// run of only skips passes, since skips aren't graded.
func TestGoJSONNothingRanAndSkips(t *testing.T) {
	y := "suites:\n  g: { cmd: go test ./..., format: go-json }\n"
	if o, _, _ := goRun(t, "suites:\n  g: { cmd: go test -run NoSuchTest ./..., format: go-json }\n", goModule); o.Result != report.NotRun || o.Note != "no tests ran" {
		t.Errorf("-run matching nothing: %+v", o)
	}
	if o, _, _ := goRun(t, y, goModule, "TestPass", "TestSkip"); o.Result != report.Passed || o.Note != "1 passed, 0 failed, 1 skipped" {
		t.Errorf("named tests, one a skip: %+v", o)
	}
}

// A TEST name no test ran under is named in the note, even when another name
// ran: the cell didn't run, or failed when a test failed. A subtest's name is
// checked whole, so a parent that ran doesn't hide its mistyped subtest.
func TestGoJSONNamedTestsThatDidntRun(t *testing.T) {
	y := "suites:\n  g: { cmd: go test ./..., format: go-json }\n"
	for _, c := range []struct {
		names        []string
		result, note string
	}{
		{[]string{"TestPass", "TestTypo"}, report.NotRun, "1 passed, 0 failed, 0 skipped; TestTypo didn't run"},
		{[]string{"TestParent/typo"}, report.NotRun, "1 passed, 0 failed, 0 skipped; TestParent/typo didn't run"},
		{[]string{"TestFail", "TestTypo"}, report.Failed, "0 passed, 1 failed, 0 skipped: TestFail; TestTypo didn't run"},
	} {
		if o, _, _ := goRun(t, y, goModule, c.names...); o.Result != c.result || o.Note != c.note {
			t.Errorf("%s: %+v, want %s with %q", strings.Join(c.names, " "), o, c.result, c.note)
		}
	}
}

// A test that failed under one of a cell's commands failed the cell, even
// when a later command passed it.
func TestGoJSONKeepsAFailure(t *testing.T) {
	files := map[string]string{"go.mod": goModule["go.mod"], "f/f_test.go": `package f

import (
	"os"
	"testing"
)

func TestFlip(t *testing.T) {
	if _, err := os.Stat("failed"); err != nil {
		_ = os.WriteFile("failed", nil, 0o644)
		t.Fatal("fails the first time")
	}
}
`}
	o, _, _ := goRun(t, "suites:\n  g: { cmd: [go test ./..., go test ./...], format: go-json }\n", files)
	if want := "0 passed, 1 failed, 0 skipped: TestFlip"; o.Result != report.Failed || o.Note != want {
		t.Errorf("outcome %+v, want failed with %q", o, want)
	}
}

// A package that doesn't build fails the cell and says so.
func TestGoJSONBuildFailure(t *testing.T) {
	files := map[string]string{"go.mod": goModule["go.mod"], "b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { undefined() }\n"}
	o, _, _ := goRun(t, "suites:\n  g: { cmd: go test ./..., format: go-json }\n", files)
	if o.Result != report.Failed || !strings.Contains(o.Note, "example.com/m/b: build failed") {
		t.Errorf("outcome %+v", o)
	}
}

// A process left holding the events file can't hold dt: it reads to the
// file's end once the command exits, and the leftover is killed.
func TestFollowedIgnoresLeftovers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the leftover is started through sh")
	}
	var res results
	var out bytes.Buffer
	start := time.Now()
	pidFile := filepath.Join(t.TempDir(), "pid")
	cmd := exec.CommandContext(context.Background(), "sh", "-c", `sleep 30 & echo $! > `+pidFile+`; echo '{"Action":"pass","Package":"p","Test":"TestA"}'`)
	killTree(cmd)
	if _, err := followed(cmd, filepath.Join(t.TempDir(), "events.json"), &res, &out); err != nil {
		t.Fatal(err)
	}
	pid, _ := os.ReadFile(pidFile)
	if n, err := strconv.Atoi(strings.TrimSpace(string(pid))); err != nil {
		t.Errorf("leftover pid %q: %v", pid, err)
	} else {
		// A killed leftover lingers until init reaps it; one left alive
		// sleeps on for 30 seconds.
		p, _ := os.FindProcess(n)
		for end := time.Now().Add(5 * time.Second); p.Signal(syscall.Signal(0)) == nil && time.Now().Before(end); {
			time.Sleep(50 * time.Millisecond)
		}
		if p.Signal(syscall.Signal(0)) == nil {
			_ = p.Kill()
			t.Error("the leftover outlived the command")
		}
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %s: the leftover held dt", took)
	}
	if res.tests["p TestA"] != "pass" {
		t.Errorf("events read: %v", res.tests)
	}
}

// {packages} lists the packages whose tests the tag changes, and finding none
// is an error.
func TestGoPackages(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":            goModule["go.mod"],
		"a/a_test.go":       "package a\n",
		"b/b_test.go":       "package b\n",
		"b/b_tag_test.go":   "//go:build integration\n\npackage b\n",
		"c/c.go":            "package c\n",
		"c/c_tag_test.go":   "//go:build integration\n\npackage c\n",
		"d/d_other_test.go": "//go:build other\n\npackage d\n",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := goPackages(root, "integration")
	if want := []string{"example.com/m/b", "example.com/m/c"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %q, %v, want %q", got, err, want)
	}
	if _, err := goPackages(root, "nosuchtag"); err == nil {
		t.Error("a tag that changes nothing gave no error")
	}
}

// The integration suite runs the KMIP key provider's live tests: its packages
// include the key provider's, and it needs the KMIP service, without which
// those tests skip. A tag dropped from their file, or the need from the
// registry, would leave them out of every run with nothing going red. The
// listing runs with no module cache, no proxy and the toolchain running the
// test, as on a runner whose cache is cold and whose every download fails.
func TestIntegrationRunsTheKMIPTests(t *testing.T) {
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	r, err := registry.Load("../../..")
	if err != nil {
		t.Fatal(err)
	}
	u := r.Suite("integration")
	if !slices.Contains(u.Needs, "service:kmip") {
		t.Errorf("integration needs %q, without service:kmip", u.Needs)
	}
	pkgs, err := goPackages("../../..", u.Packages.Tag)
	if err != nil {
		t.Fatal(err)
	}

	const keyProvider = "github.com/cubbit/dittofs/pkg/keyprovider"
	if !slices.Contains(pkgs, keyProvider) {
		t.Errorf("integration's packages leave out %s: %q", keyProvider, pkgs)
	}
}

// changeModule is a module in a new repository whose first commit is the
// branch base, and a function that checks out a new branch from base and
// commits a change there: each file named written, or removed when its body
// is "". The tests' patterns are ./pkg/...: the root package and other are
// outside them.
func changeModule(t *testing.T) (string, func(change map[string]string)) {
	t.Helper()
	// A git hook running the tests exports GIT_DIR and the like, which would
	// point these commands, and dt's, at the repository being committed to.
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GIT_") {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		pre := []string{"-C", root, "-c", "user.name=dt", "-c", "user.email=dt@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}
		if out, err := exec.Command("git", append(pre, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(files map[string]string) {
		t.Helper()
		for name, body := range files {
			p := filepath.Join(root, name)
			if body == "" {
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(map[string]string{
		"go.mod":                goModule["go.mod"],
		"m.go":                  "package m\n",
		"pkg/a/a.go":            "package a\n",
		"pkg/a/a_test.go":       "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n",
		"pkg/a/testdata/in.txt": "in\n",
		"pkg/a/e2e/e2e_test.go": "//go:build e2e\n\npackage e2e\n",
		"pkg/a/old/old.go":      "package old\n",
		"pkg/b/b.go":            "package b\n\nimport _ \"embed\"\n\n//go:embed files/x.txt\nvar X string\n",
		"pkg/b/b_test.go":       "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
		"pkg/b/files/x.txt":     "x\n",
		"other/other.go":        "package other\n",
	})
	git("init", "-q", "-b", "base")
	git("add", ".")
	git("commit", "-q", "-m", "base")
	return root, func(change map[string]string) {
		t.Helper()
		git("checkout", "-q", "-B", "change", "base")
		write(change)
		git("add", "-A")
		git("commit", "-q", "--allow-empty", "-m", "change")
	}
}

// --changed's packages are those of the patterns with a file changed since
// the base: a Go file's own, the nearest above any other file, and every one
// for a go.mod change, a file no package is above, or with no base. A plan
// under .planning counts for none. A package outside the patterns, one whose
// files all need a tag, and one deleted aren't any.
func TestChangedPackages(t *testing.T) {
	root, commit := changeModule(t)
	all := []string{"./pkg/..."}
	a, b := "example.com/m/pkg/a", "example.com/m/pkg/b"
	cases := []struct {
		name     string
		change   map[string]string
		patterns []string
		want     []string
	}{
		{"a Go file: its package", map[string]string{"pkg/a/a.go": "package a\n\nvar V int\n"}, all, []string{a}},
		{"a testdata file: its package", map[string]string{"pkg/a/testdata/in.txt": "changed\n"}, all, []string{a}},
		{"a Go file in testdata: its package", map[string]string{"pkg/a/testdata/fixture.go": "package fixture\n"}, all, []string{a}},
		{"a Go file under _: its package", map[string]string{"pkg/a/_x/x.go": "package x\n"}, all, []string{a}},
		{"a Go file under .: its package", map[string]string{"pkg/a/.x/x.go": "package x\n"}, all, []string{a}},
		{"an embedded file below: the nearest package", map[string]string{"pkg/b/files/x.txt": "changed\n"}, all, []string{b}},
		{"a moved file: both packages", map[string]string{"pkg/b/files/x.txt": "", "pkg/a/testdata/x.txt": "x\n"}, all, []string{a, b}},
		{"go.mod: every package", map[string]string{"go.mod": goModule["go.mod"] + "\n// changed\n"}, all, all},
		{"a file in no package: every package", map[string]string{"scripts/env.sh": "x\n"}, all, all},
		{"a file in a directory whose name starts like the plans': every package", map[string]string{".planning-x/x.md": "x\n"}, all, all},
		{"a plan: none", map[string]string{".planning/x.md": "x\n"}, all, nil},
		{"a plan and a Go file: its package", map[string]string{".planning/x.md": "x\n", "pkg/a/a.go": "package a\n\nvar V int\n"}, all, []string{a}},
		{"a plan, with the root package in the patterns: none", map[string]string{".planning/x.md": "x\n"}, []string{"./..."}, nil},
		{"a file at the root, in no package of the patterns: every package", map[string]string{"README.md": "x\n"}, all, all},
		{"outside the patterns: none", map[string]string{"other/other.go": "package other\n\nvar V int\n"}, all, nil},
		{"files that all need a tag: none", map[string]string{"pkg/a/e2e/e2e_test.go": "//go:build e2e\n\npackage e2e\n\nvar V int\n"}, all, nil},
		{"a pattern naming a package whose files all need a tag: none", map[string]string{"pkg/a/e2e/e2e_test.go": "//go:build e2e\n\npackage e2e\n\nvar V int\n"}, []string{"./pkg/a/e2e"}, nil},
		{"a deleted package: none", map[string]string{"pkg/a/old/old.go": ""}, all, nil},
		{"nothing: none", nil, all, nil},
		{"nothing, with the root package in the patterns: none", nil, []string{"./..."}, nil},
		{"go.sum, with the root package in the patterns: every package", map[string]string{"go.sum": "x\n"}, []string{"./..."}, []string{"./..."}},
	}
	for _, c := range cases {
		commit(c.change)
		if got, err := changedPackages(root, "base", c.patterns); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, %v, want %q", c.name, got, err, c.want)
		}
	}
	if got, err := changedPackages(root, "", all); err != nil || !slices.Equal(got, all) {
		t.Errorf("no base: got %q, %v, want %q", got, err, all)
	}
	if _, err := changedPackages(root, "nosuchref", all); err == nil || !strings.Contains(err.Error(), "git diff nosuchref...HEAD") {
		t.Errorf("a base that isn't here: %v", err)
	}
}

// changedRun runs the cells of g, or of its option, in a changeModule with
// pkg/a changed, or nothing when change is false, and returns the outcome and
// what the run printed.
func changedRun(t *testing.T, change bool, option string, o Options) (report.Cell, string) {
	t.Helper()
	root, commit := changeModule(t)
	if change {
		commit(map[string]string{"pkg/a/a.go": "package a\n\nvar V int\n"})
	} else {
		commit(nil)
	}
	r, err := registry.Parse(root, []byte(head+`suites:
  g:
    cmd: go test {packages}
    format: go-json
    packages: { patterns: [./pkg/...] }
    options:
      own: { cmd: go test ./pkg/b }
      mixed: { cmd: ["go test {packages}", go test ./pkg/b] }
      tagged: { packages: { tag: nosuchtag } }
`))
	if err != nil {
		t.Fatal(err)
	}
	cells, err := Select(root, r, "g", option, "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	o.Root, o.Results, o.Out = root, filepath.Join(root, "results"), &out
	rep, err := Run(context.Background(), cells, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Outcomes) != 1 {
		t.Fatalf("outcomes %+v", rep.Outcomes)
	}
	return rep.Outcomes[0], out.String()
}

// ran lists the tests a cell passed, as package.Test, sorted.
func ran(o report.Cell) []string {
	var names []string
	for _, tc := range o.Tests {
		if tc.Status == report.Passed {
			names = append(names, strings.Join(append(slices.Clone(tc.Suite), tc.Name), "."))
		}
	}
	slices.Sort(names)
	return names
}

// With --changed the cell tests the changed package alone, and without it
// every package of the patterns, as written.
func TestChangedNarrowsPackages(t *testing.T) {
	if o, _ := changedRun(t, true, "", Options{Changed: true, Base: "base"}); o.Result != report.Passed || !slices.Equal(ran(o), []string{"example.com/m/pkg/a.TestA"}) {
		t.Errorf("--changed: %+v", o)
	}
	o, out := changedRun(t, true, "", Options{Base: "base"})
	if o.Result != report.Passed || !slices.Equal(ran(o), []string{"example.com/m/pkg/a.TestA", "example.com/m/pkg/b.TestB"}) {
		t.Errorf("without --changed: %+v", o)
	}
	if !strings.Contains(out, " ./pkg/...\n") {
		t.Errorf("without --changed, the patterns aren't the command's:\n%s", out)
	}
}

// The shards deal the packages of the patterns between them, each once and as a
// cell of its own name, and deal what --changed left. A shard left with none is
// skipped and passes. A cell with no patterns to deal, and --coverage, are
// refused rather than run whole.
func TestShardDealsPackages(t *testing.T) {
	const a, b = "example.com/m/pkg/a.TestA", "example.com/m/pkg/b.TestB"
	for _, c := range []struct {
		what    string
		changed bool
		shard   Shard
		name    string
		want    []string
	}{
		{"the first of three", false, Shard{1, 3}, "g/shard-1", []string{a}},
		{"the third of three", false, Shard{3, 3}, "g/shard-3", []string{b}},
		{"the first of the changed", true, Shard{1, 3}, "g/shard-1", []string{a}},
		{"the third of the changed: none", true, Shard{3, 3}, "g/shard-3", nil},
	} {
		o, _ := changedRun(t, true, "", Options{Base: "base", Changed: c.changed, Shard: c.shard, CI: true})
		if o.Result != report.Passed || o.Name != c.name || !slices.Equal(ran(o), c.want) {
			t.Errorf("%s: cell %s %s ran %v, want %s passed with %v (%s)", c.what, o.Name, o.Result, ran(o), c.name, c.want, o.Note)
		}
	}
	whole := Cell{Cell: plan.Cell{Name: "own"}, Unit: &registry.Suite{Name: "own", Cmd: registry.Commands{{Line: "go test ./pkg/b"}}, Packages: &registry.Packages{Patterns: []string{"./pkg/..."}}}}
	if _, err := Run(context.Background(), []Cell{whole}, Options{Shard: Shard{1, 2}}); err == nil || !strings.Contains(err.Error(), "own has none to deal") {
		t.Errorf("a cell that takes no packages: %v, want a refusal", err)
	}
	if _, err := Run(context.Background(), nil, Options{Shard: Shard{1, 2}, Coverage: true}); err == nil || !strings.Contains(err.Error(), "cannot combine with --shard") {
		t.Errorf("--coverage: %v, want a refusal", err)
	}
}

// Every package with tests is in exactly one shard, however many there are: one
// whose tests are all external, or all in the race build, too.
func TestShardPackages(t *testing.T) {
	root, commit := changeModule(t)
	commit(map[string]string{
		"pkg/c/c.go":      "package c\n",
		"pkg/c/c_test.go": "package c_test\n\nimport \"testing\"\n\nfunc TestC(t *testing.T) {}\n",
		"pkg/d/d.go":      "package d\n",
		"pkg/d/d_test.go": "//go:build race\n\npackage d\n\nimport \"testing\"\n\nfunc TestD(t *testing.T) {}\n",
		"pkg/e/e.go":      "package e\n",
	})
	want := []string{"example.com/m/pkg/a", "example.com/m/pkg/b", "example.com/m/pkg/c", "example.com/m/pkg/d"}
	for n := 1; n <= len(want)+1; n++ {
		var got []string
		for i := 1; i <= n; i++ {
			pkgs, err := shardPackages(root, []string{"./pkg/..."}, Shard{i, n})
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, pkgs...)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%d shards hold %q, want %q", n, got, want)
		}
	}
}

// A package added moves no other to another shard: a failure is
// counted per cell, so a test that moved would start its count again.
func TestAPackageKeepsItsShard(t *testing.T) {
	root, commit := changeModule(t)
	shards := func() map[string]int {
		of := map[string]int{}
		for i := 1; i <= 2; i++ {
			pkgs, err := shardPackages(root, []string{"./pkg/..."}, Shard{i, 2})
			if err != nil {
				t.Fatal(err)
			}
			for _, pkg := range pkgs {
				of[pkg] = i
			}
		}
		return of
	}
	before := shards()
	// go list puts it between a and b.
	commit(map[string]string{"pkg/aa/x_test.go": "package x\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n"})
	after := shards()
	if len(before) != 2 || len(after) != 3 {
		t.Fatalf("the shards hold %v, then %v with one more package; want 2 packages, then 3", before, after)
	}
	for pkg, i := range before {
		if after[pkg] != i {
			t.Errorf("%s moved from shard %d to %d when pkg/aa was added", pkg, i, after[pkg])
		}
	}
}

// With nothing changed, the command is skipped and the cell passes with that
// note, so the run exits 0, not 2 for having run nothing. No go test runs.
func TestChangedNothingSkips(t *testing.T) {
	o, out := changedRun(t, false, "", Options{Changed: true, Base: "base", CI: true})
	skipped := []report.Test{{Name: "go test {packages}", Status: report.Skipped, Message: "no change to check"}}
	if o.Result != report.Passed || o.Note != "no change to check: no package changed since base" || !reflect.DeepEqual(o.Tests, skipped) {
		t.Errorf("outcome %+v", o)
	}
	if (Report{Outcomes: []report.Cell{o}}).Status() != 0 {
		t.Error("the run doesn't exit 0")
	}
	if strings.Contains(out, "[dt] $ go test") || !strings.Contains(out, "[dt] skipped, no change to check: go test {packages}") {
		t.Errorf("output:\n%s", out)
	}
}

// --changed narrows only a cell whose every command takes {packages}: an
// option with a command of its own runs whatever changed, and so does one
// that mixes the two, whole.
func TestChangedLeavesOtherCommands(t *testing.T) {
	if o, _ := changedRun(t, false, "own", Options{Changed: true, Base: "base"}); o.Result != report.Passed || !slices.Equal(ran(o), []string{"example.com/m/pkg/b.TestB"}) {
		t.Errorf("own command: %+v", o)
	}
	if o, _ := changedRun(t, false, "mixed", Options{Changed: true, Base: "base"}); o.Result != report.Passed || !slices.Equal(ran(o), []string{"example.com/m/pkg/a.TestA", "example.com/m/pkg/b.TestB", "example.com/m/pkg/b.TestB"}) {
		t.Errorf("mixed commands: %+v", o)
	}
}

// A base the checkout can't diff against leaves the cell not run, never
// passed as if nothing changed.
func TestChangedWithoutTheBase(t *testing.T) {
	if o, _ := changedRun(t, true, "", Options{Changed: true, Base: "nosuchref"}); o.Result != report.NotRun || !strings.Contains(o.Note, "git diff nosuchref...HEAD") {
		t.Errorf("outcome %+v", o)
	}
}

// --packages runs exactly the packages it's given, in place of the patterns
// and of --changed's selection, and it narrows only a cell whose every
// command takes {packages}.
func TestPackagesOverrideNarrows(t *testing.T) {
	// a change exists, so --changed would pick pkg/a: --packages must win over it.
	if o, _ := changedRun(t, true, "", Options{Changed: true, Base: "base", Packages: []string{"./pkg/b"}}); o.Result != report.Passed || !slices.Equal(ran(o), []string{"example.com/m/pkg/b.TestB"}) {
		t.Errorf("--packages over --changed: %+v", o)
	}
	if o, _ := changedRun(t, false, "", Options{Base: "base", Packages: []string{"./pkg/..."}}); o.Result != report.Passed || !slices.Equal(ran(o), []string{"example.com/m/pkg/a.TestA", "example.com/m/pkg/b.TestB"}) {
		t.Errorf("--packages without a change: %+v", o)
	}
	// an option with a command of its own doesn't take {packages}: --packages is ignored there, not an error.
	if o, _ := changedRun(t, false, "own", Options{Base: "base", Packages: []string{"./pkg/a"}}); o.Result != report.Passed || !slices.Equal(ran(o), []string{"example.com/m/pkg/b.TestB"}) {
		t.Errorf("own command keeps its packages: %+v", o)
	}
	// a cell where only some commands take {packages} keeps its patterns, as --changed does.
	if o, _ := changedRun(t, false, "mixed", Options{Base: "base", Packages: []string{"./pkg/a"}}); o.Result != report.Passed || !slices.Equal(ran(o), []string{"example.com/m/pkg/a.TestA", "example.com/m/pkg/b.TestB", "example.com/m/pkg/b.TestB"}) {
		t.Errorf("--packages on a mixed cell: %+v", o)
	}
	// a cell whose packages come from a build tag keeps go list's answer for that tag.
	if o, _ := changedRun(t, false, "tagged", Options{Base: "base", Packages: []string{"./pkg/a"}}); slices.Contains(ran(o), "example.com/m/pkg/a.TestA") {
		t.Errorf("--packages on a tag cell: %+v", o)
	}
	// --changed with nothing changed passes as \"no change to check\"; with --packages, the given ones run regardless.
	if o, _ := changedRun(t, false, "", Options{Changed: true, Base: "base", Packages: []string{"./pkg/a"}}); o.Result != report.Passed || !slices.Equal(ran(o), []string{"example.com/m/pkg/a.TestA"}) {
		t.Errorf("--packages with nothing changed: %+v", o)
	}
}

// fakeSudo puts a sudo on the PATH that drops -n, resets the environment as
// sudo does, marks it, and runs the rest as the user, so the root path runs
// without real sudo. As root, dt takes the plain path, so there's nothing to
// test. It returns the file where each call writes the directory it started
// in and its arguments, a line each, and then an empty line.
func fakeSudo(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the root path runs through sudo, as a user that isn't root")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\n{ pwd -P; printf '%s\\n' \"$@\" ''; } >> '" + calls + "'\n[ \"$1\" = -n ] && shift\nexec env -i DT_FAKE_SUDO=1 \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// withBins adds the dfs and dfsctl a root suite needs built, as stubs.
func withBins(files map[string]string) map[string]string {
	out := map[string]string{"cmd/dfs/main.go": "package main\n\nfunc main() {}\n", "cmd/dfsctl/main.go": "package main\n\nfunc main() {}\n"}
	for k, v := range files {
		out[k] = v
	}
	return out
}

// rootModule has a package that checks how it was run, and two packages named
// nfs, one at a versioned path, which go names nfs.test both.
var rootModule = withBins(map[string]string{
	"go.mod": goModule["go.mod"],
	"a/a_test.go": `package a

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHow(t *testing.T) {
	for k, want := range map[string]string{
		"DT_FAKE_SUDO": "1", "DT_SPACES": "two words", "DT_QUOTE": "it's",
		"DITTOFS_E2E_SKIP_KERBEROS": "", "GOPROXY": "", "GOFLAGS": "", "GOCACHE": "", "GOMODCACHE": "", "TMPDIR": "",
	} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for _, name := range []string{"dfs", "dfsctl"} {
		if _, err := os.Stat(filepath.Join(os.Getenv("DITTOFS_E2E_BIN"), name)); err != nil {
			t.Errorf("DITTOFS_E2E_BIN lacks %s: %v", name, err)
		}
	}
	if wd, _ := os.Getwd(); filepath.Base(wd) != "a" {
		t.Errorf("ran in %s, not the package's directory", wd)
	}
}

func TestOther(t *testing.T) {}
`,
	"nfs/v3/v3_test.go":     "package nfs\n\nimport \"testing\"\n\nfunc TestV3(t *testing.T) {}\n",
	"other/nfs/nfs_test.go": "package nfs\n\nimport \"testing\"\n\nfunc TestOtherNFS(t *testing.T) {}\n",
})

const rootSuite = `suites:
  g:
    cmd: go test ./...
    format: go-json
    needs: [root]
    env: { DT_SPACES: "two words", DT_QUOTE: "it's" }
`

// The root path runs every package's binary through go test's -exec under
// sudo, two packages named nfs included, in its package's directory, with the
// suite's environment, quotes and spaces intact, and DITTOFS_E2E_BIN, but none
// of the caller's own variables, Go's settings included, and leaves only its
// events behind; TEST names reach the binaries as -run. The -exec it prints
// names the suite's variables without their values.
func TestRootPath(t *testing.T) {
	fakeSudo(t)
	t.Setenv("DITTOFS_E2E_SKIP_KERBEROS", "1")
	o, out, dir := goRun(t, rootSuite, rootModule)
	if o.Result != report.Passed || o.Note != "4 passed, 0 failed, 0 skipped" {
		t.Errorf("outcome %+v\n%s", o, out)
	}
	if strings.Contains(out, "two words") || !strings.Contains(out, "DT_SPACES=$DT_SPACES") {
		t.Errorf("the -exec printed shows a variable's value, or not its name:\n%s", out)
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "g")); len(left) != 1 || left[0].Name() != "go-test-1.json" {
		t.Errorf("left in the cell's results: %v", left)
	}
	if o, _, _ := goRun(t, rootSuite, rootModule, "TestHow", "TestV3"); o.Result != report.Passed || o.Note != "2 passed, 0 failed, 0 skipped" {
		t.Errorf("with TEST names: %+v", o)
	}
}

// Cancelling the root path sends SIGINT, so the tests' own cleanup runs, and
// the cell didn't run: an interrupt is no failure.
func TestRootPathCancel(t *testing.T) {
	fakeSudo(t)
	dir := t.TempDir()
	started, cleaned := filepath.Join(dir, "started"), filepath.Join(dir, "cleaned")
	files := withBins(map[string]string{"go.mod": goModule["go.mod"], "w/w_test.go": `package w

import (
	"os"
	"os/signal"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)
	go func() {
		<-c
		_ = os.WriteFile(os.Getenv("DT_CLEANED"), nil, 0o644)
		os.Exit(1)
	}()
	os.Exit(m.Run())
}

func TestWait(t *testing.T) {
	_ = os.WriteFile(os.Getenv("DT_STARTED"), nil, 0o644)
	time.Sleep(time.Minute)
}
`})
	y := "suites:\n  g: { cmd: go test ./..., format: go-json, needs: [root], env: { DT_STARTED: \"" + started + "\", DT_CLEANED: \"" + cleaned + "\" } }\n"
	root, r := anyRepo(t, y, files)
	cells, err := Select(root, r, "g", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	rep, err := Run(ctx, cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &bytes.Buffer{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cleaned); err != nil {
		t.Error("the tests' cleanup didn't run: they weren't interrupted")
	}
	if o := rep.Outcomes[0]; o.Result != report.NotRun || !strings.Contains(o.Note, "interrupted") || rep.Status() != 2 {
		t.Errorf("outcome %+v, status %d", o, rep.Status())
	}
}

// A go-json cell stopped at its limit failed, as a test that timed out does,
// and the test binary go test started is gone when the cell ends: where a
// running process holds its directory, the module's temporary directory
// couldn't be removed after the test otherwise.
func TestGoJSONCellLimit(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	files := map[string]string{"go.mod": goModule["go.mod"], "w/w_test.go": `package w

import (
	"os"
	"testing"
	"time"
)

func TestWait(t *testing.T) {
	_ = os.WriteFile(os.Getenv("DT_STARTED"), nil, 0o644)
	time.Sleep(time.Minute)
}
`}
	root, r := anyRepo(t, "suites:\n  g: { cmd: go test ./..., format: go-json, env: { DT_STARTED: "+strconv.Quote(started)+" } }\n", files)
	o := runLimited(t, root, r, "g", started).Outcomes[0]
	if o.Result != report.Failed || !strings.Contains(o.Note, "stopped at the cell's limit") {
		t.Errorf("outcome %+v", o)
	}
}

// A suite run as root that its limit stops fails, a grace later, even when its
// tests take the interrupt and then hang, as a cleanup unmounting a wedged
// mount does: dt kills the go command it started, which needs no root, and
// nothing left running holds the tests' output, a file, open.
func TestRootPathCellLimit(t *testing.T) {
	fakeSudo(t)
	old := sudoGrace
	sudoGrace = time.Second
	t.Cleanup(func() { sudoGrace = old })
	started := filepath.Join(t.TempDir(), "started")
	files := withBins(map[string]string{"go.mod": goModule["go.mod"], "w/w_test.go": `package w

import (
	"os"
	"os/signal"
	"testing"
	"time"
)

func TestHang(t *testing.T) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)
	_ = os.WriteFile(os.Getenv("DT_STARTED"), nil, 0o644)
	<-c
	time.Sleep(time.Minute)
}
`})
	y := "suites:\n  g: { cmd: go test ./..., format: go-json, needs: [root], env: { DT_STARTED: \"" + started + "\" } }\n"
	root, r := anyRepo(t, y, files)
	o := runLimited(t, root, r, "g", started).Outcomes[0]
	fi, err := os.Stat(started)
	if err != nil {
		t.Fatalf("the test never started: %+v", o)
	}
	// Timed from the file's writing, which reaches the cell's limit: the hang
	// is a minute; the grace after the limit, a second.
	if took := time.Since(fi.ModTime()); took > 40*time.Second {
		t.Errorf("took %s after the limit: dt waited for the hung tests", took)
	}
	if o.Result != report.Failed || !strings.Contains(o.Note, "TestHang") || !strings.Contains(o.Note, "stopped at the cell's limit") {
		t.Errorf("outcome %+v", o)
	}
}

// A package that fails outside any test fails the cell, named as such: one
// whose TestMain exits non-zero after its tests pass, and one whose goroutine
// panics before any test. A test that calls os.Exit(0) fails, since go test
// passes -test.paniconexit0. The same on both paths.
func TestOutsideAnyTest(t *testing.T) {
	files := withBins(map[string]string{
		"go.mod":        goModule["go.mod"],
		"tm/tm_test.go": "package tm\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) { m.Run(); os.Exit(3) }\n\nfunc TestFine(t *testing.T) {}\n",
		"gp/gp_test.go": "package gp\n\nimport (\n\t\"os\"\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestMain(m *testing.M) {\n\tgo func() { panic(\"boom\") }()\n\ttime.Sleep(time.Second)\n\tos.Exit(m.Run())\n}\n\nfunc TestNever(t *testing.T) {}\n",
		"ex/ex_test.go": "package ex\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestExit0(t *testing.T) { os.Exit(0) }\n",
	})
	check := func(t *testing.T, needs string) {
		o, out, _ := goRun(t, "suites:\n  g: { cmd: go test ./..., format: go-json, needs: ["+needs+"] }\n", files)
		for _, want := range []string{"TestExit0", "example.com/m/gp: failed outside any test", "example.com/m/tm: failed outside any test"} {
			if o.Result != report.Failed || !strings.Contains(o.Note, want) {
				t.Errorf("note %q lacks %q\n%s", o.Note, want, out)
			}
		}
	}
	t.Run("as the user", func(t *testing.T) { check(t, "") })
	t.Run("as root", func(t *testing.T) {
		fakeSudo(t)
		check(t, "root")
	})
}

// TEST names select subtests too: each element of a name is anchored, and
// names are joined with |. A subtest is named alone, since one pattern for
// several names would filter each matched test's subtests.
func TestRunPatternSubtests(t *testing.T) {
	for names, want := range map[string]string{"TestParent/bad": "^TestParent$/^bad$", "TestA TestB": "^TestA$|^TestB$"} {
		if got := runPattern(strings.Fields(names)); got != want {
			t.Errorf("pattern for %s: %q, want %q", names, got, want)
		}
	}
	root, r := anyRepo(t, "suites:\n  g: { cmd: go test ./..., format: go-json }\n", goModule)
	if _, err := Select(root, r, "g", "", "pr", nil, nil, []string{"TestPass", "TestParent/bad"}); err == nil || err.Error() != "name subtests one at a time" {
		t.Errorf("a subtest among other names: %v", err)
	}
	o, _, _ := goRun(t, "suites:\n  g: { cmd: go test ./..., format: go-json }\n", goModule, "TestParent/bad")
	if o.Result != report.Failed || o.Note != "0 passed, 2 failed, 0 skipped: TestParent/bad" {
		t.Errorf("outcome %+v", o)
	}
}

// -exec takes a word in quotes whole, so a value with spaces or a quote is
// quoted with the quote it doesn't hold; one with both can't be passed.
func TestExecQuote(t *testing.T) {
	for w, want := range map[string]string{"plain": "plain", "two words": "'two words'", "it's": `"it's"`, "": "''"} {
		if got, err := execQuote(w); err != nil || got != want {
			t.Errorf("execQuote(%q) = %q, %v, want %q", w, got, err, want)
		}
	}
	if _, err := execQuote(`it's "both"`); err == nil {
		t.Error("a word with both quotes passed")
	}
}

// A service whose variables aren't set falls back to the local service's,
// which reach the tests' environment: here KMIP's, from the file dt services
// writes, pointing at a listener of the test's own.
func TestGoJSONServiceEnv(t *testing.T) {
	t.Setenv("DITTOFS_TEST_KMIP", "")
	t.Setenv("DITTOFS_TEST_KMIP_ENDPOINT", "")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	files := map[string]string{
		"go.mod":                      goModule["go.mod"],
		"test/harness/state/kmip.env": "DITTOFS_TEST_KMIP=1\nDITTOFS_TEST_KMIP_ENDPOINT=" + l.Addr().String() + "\n",
		"k/k_test.go": `package k

import (
	"os"
	"testing"
)

func TestEndpoint(t *testing.T) {
	if os.Getenv("DITTOFS_TEST_KMIP") != "1" || os.Getenv("DITTOFS_TEST_KMIP_ENDPOINT") == "" {
		t.Error("the local KMIP's variables didn't reach the tests")
	}
}
`,
	}
	o, out, _ := goRun(t, "suites:\n  g: { cmd: go test ./..., format: go-json, needs: [\"service:kmip\"] }\n", files)
	if o.Result != report.Passed {
		t.Errorf("outcome %+v\n%s", o, out)
	}
}

// A credential only dt's services read, set in dt's own environment, never
// reaches a cell's tests.
func TestGoJSONWithholdsServiceCredentials(t *testing.T) {
	t.Setenv("LOCALSTACK_AUTH_TOKEN", "withheld")
	t.Setenv("LOCALSTACK_API_KEY", "withheld")
	files := map[string]string{
		"go.mod": goModule["go.mod"],
		"k/k_test.go": `package k

import (
	"os"
	"testing"
)

func TestWithheld(t *testing.T) {
	for _, k := range []string{"LOCALSTACK_AUTH_TOKEN", "LOCALSTACK_API_KEY"} {
		if v, ok := os.LookupEnv(k); ok {
			t.Errorf("%s reached the tests as %q, want it unset", k, v)
		}
	}
}
`,
	}
	o, out, _ := goRun(t, "suites:\n  g: { cmd: go test ./..., format: go-json }\n", files)
	if o.Result != report.Passed {
		t.Errorf("outcome %+v, want the cell passed with the credential withheld\n%s", o, out)
	}
}

// dfs and dfsctl are built once per run, for every root cell of it.
func TestBinOncePerRun(t *testing.T) {
	fakeSudo(t)
	files := withBins(map[string]string{"go.mod": goModule["go.mod"], "a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n"})
	y := "groups: { both: [g, h] }\nsuites:\n  g: { cmd: go test ./a/..., format: go-json, needs: [root] }\n  h: { cmd: go test ./a/..., format: go-json, needs: [root] }\n"
	root, r := anyRepo(t, y, files)
	cells, err := Select(root, r, "both", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "[dt] $ go build"); n != 1 || rep.Status() != 0 {
		t.Errorf("%d builds, status %d\n%s", n, rep.Status(), out.String())
	}
}

// A suite that names another program of the checkout as {bin}/NAME gets it
// built into {bin} as the user, beside dfs and dfsctl, and runs it from there.
func TestBinNamedProgram(t *testing.T) {
	fakeSudo(t)
	mark := filepath.Join(t.TempDir(), "mark")
	files := withBins(map[string]string{
		"go.mod": goModule["go.mod"],
		"test/fsfuzz/cmd/fsfuzz/main.go": `package main

import (
	"os"
	"path/filepath"
)

func main() {
	dir := filepath.Dir(os.Args[0])
	for _, n := range []string{"dfs", "dfsctl"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			os.Exit(1)
		}
	}
	_ = os.WriteFile(os.Getenv("DT_MARK"), nil, 0o644)
}
`,
	})
	y := "suites:\n  g: { cmd: [\"{bin}/fsfuzz\"], needs: [root], env: { DT_MARK: \"" + mark + "\" } }\n"
	o, _, _ := goRun(t, y, files)
	if o.Result != report.Passed {
		t.Fatalf("outcome %+v", o)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Errorf("fsfuzz did not run from {bin}: %v", err)
	}
}

// When dfs or dfsctl doesn't build, the root cell didn't run, and its log
// has the build's output.
func TestBinBuildFailure(t *testing.T) {
	fakeSudo(t)
	files := withBins(map[string]string{"go.mod": goModule["go.mod"], "a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n"})
	files["cmd/dfs/main.go"] = "package main\n\nfunc main() { notDefined() }\n"
	o, _, dir := goRun(t, "suites:\n  g: { cmd: go test ./..., format: go-json, needs: [root] }\n", files)
	log, _ := os.ReadFile(filepath.Join(dir, "logs", "g.log"))
	if o.Result != report.NotRun || !strings.Contains(o.Note, "{bin} didn't build") || !strings.Contains(string(log), "notDefined") {
		t.Errorf("outcome %+v\nlog:\n%s", o, log)
	}
}

// withCoverage inserts the profile flags and drops -race, and leaves a
// command without a profile untouched.
func TestWithCoverage(t *testing.T) {
	got, err := withCoverage([]string{"go", "test", "-race", "-short", "./..."}, "/tmp/c.txt")
	if err != nil {
		t.Fatalf("withCoverage: %v", err)
	}
	want := []string{"go", "test", "-covermode=set", "-coverpkg=./pkg/...,./internal/...", "-coverprofile=/tmp/c.txt", "-short", "./..."}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("withCoverage = %q, want %q", got, want)
	}
	if _, err := withCoverage([]string{"sh", "-c", "go test ./..."}, "/tmp/c.txt"); err == nil {
		t.Error("withCoverage accepted a command that does not start `go test`")
	}
}

// A coverage run writes the cell's merged profile, in set mode, and names
// the package it instrumented.
func TestCoverageRunWritesMergedProfile(t *testing.T) {
	t.Setenv("DT_IN_CONTAINER", "")
	files := map[string]string{
		"go.mod":               goModule["go.mod"],
		"internal/a/a.go":      "package a\n\nfunc Add(a, b int) int { return a + b }\n",
		"internal/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n",
	}
	root, r := anyRepo(t, "suites:\n  g: { cmd: go test ./..., format: go-json }\n", files)
	cells, err := Select(root, r, "g", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out, Coverage: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Outcomes[0].Result != report.Passed {
		t.Fatalf("outcome %+v, want passed; output:\n%s", rep.Outcomes[0], out.String())
	}
	body, err := os.ReadFile(filepath.Join(rep.Dir, "g", "coverage.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(body), "mode: set\n") || !strings.Contains(string(body), "internal/a/a.go") {
		t.Fatalf("coverage.txt = %q", body)
	}
}

// A base root go-json cell with --coverage builds a covered dfs under
// {bin}/cover, forwards GOCOVERDIR and DITTOFS_E2E_BIN to the tests, and
// merges the server's counters into a set-mode profile.
func TestCoverageCoversRootServer(t *testing.T) {
	t.Setenv("DT_IN_CONTAINER", "")
	fakeSudo(t)
	files := withBins(map[string]string{
		"go.mod":          "module example.com/m\n\ngo 1.21\n",
		"internal/a/a.go": "package a\n\nfunc Work() int { return 42 }\n",
		"pkg/x/x.go":      "package x\n",
		"cmd/dfs/main.go": `package main

import "example.com/m/internal/a"

func main() { _ = a.Work() }
`,
		"internal/a/run_test.go": `package a

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRunServer(t *testing.T) {
	if os.Getenv("GOCOVERDIR") == "" {
		t.Fatal("GOCOVERDIR is not set")
	}
	bin := filepath.Join(os.Getenv("DITTOFS_E2E_BIN"), "dfs")
	cmd := exec.Command(bin)
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", bin, err)
	}
	marker := filepath.Join(os.Getenv("GOCOVERDIR"), fmt.Sprintf("dfs-start.%d", cmd.Process.Pid))
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatalf("writing start marker: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("running %s: %v", bin, err)
	}
}
`,
	})
	root, r := anyRepo(t, "suites:\n  g: { cmd: go test -race ./..., format: go-json, needs: [root] }\n", files)
	cells, err := Select(root, r, "g", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out, Coverage: true})
	if err != nil {
		t.Fatal(err)
	}
	if o := rep.Outcomes[0]; o.Result != report.Passed {
		t.Fatalf("outcome %+v, want passed; output:\n%s", o, out.String())
	}
	body, err := os.ReadFile(filepath.Join(rep.Dir, "g", "coverage.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(body), "mode: set\n") || !strings.Contains(string(body), "internal/a/a.go") || !strings.Contains(string(body), " 1\n") {
		t.Fatalf("coverage.txt = %q", body)
	}
	if strings.Contains(string(body), "cmd/dfs") {
		t.Fatalf("coverage.txt includes cmd/dfs despite the -pkg filter:\n%s", body)
	}
	if _, err := os.Stat(filepath.Join(rep.Dir, "g", "covdata")); err != nil {
		t.Fatalf("covdata directory missing: %v", err)
	}
	if !strings.Contains(out.String(), "-coverpkg=./pkg/...,./internal/...,./cmd/dfs/...") {
		t.Fatalf("covered build line missing -coverpkg with cmd/dfs:\n%s", out.String())
	}
	if strings.Contains(out.String(), " -race") {
		t.Fatalf("covered cell kept -race:\n%s", out.String())
	}
}

// A covered root server that wrote no counters leaves the cell failed with no
// profile, rather than an empty profile uploaded as complete.
func TestCoverageRootServerWithoutCountersFails(t *testing.T) {
	t.Setenv("DT_IN_CONTAINER", "")
	fakeSudo(t)
	files := withBins(map[string]string{
		"go.mod":          "module example.com/m\n\ngo 1.21\n",
		"pkg/x/x.go":      "package x\n",
		"a/a_test.go":     "package a\n\nimport \"testing\"\n\nfunc TestPass(t *testing.T) {}\n",
		"cmd/dfs/main.go": "package main\n\nfunc main() {}\n",
	})
	root, r := anyRepo(t, "suites:\n  g: { cmd: go test ./..., format: go-json, needs: [root] }\n", files)
	cells, err := Select(root, r, "g", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out, Coverage: true})
	if err != nil {
		t.Fatal(err)
	}
	if o := rep.Outcomes[0]; o.Result != report.Failed || !strings.Contains(o.Note, "no covered server start recorded") {
		t.Fatalf("outcome %+v, want failed naming the missing start marker; output:\n%s", o, out.String())
	}
	if _, err := os.Stat(filepath.Join(rep.Dir, "g", "coverage.txt")); !os.IsNotExist(err) {
		t.Fatalf("coverage.txt written with no counters: %v", err)
	}
}

// A covered root server whose covdata yields a profile with no coverable
// statements fails the cell and writes no coverage.txt.
func TestCoverageRootServerEmptyProfileFails(t *testing.T) {
	t.Setenv("DT_IN_CONTAINER", "")
	fakeSudo(t)
	root, r := anyRepo(t, "suites:\n  g: { cmd: go test ./..., format: go-json, needs: [root] }\n", withBins(map[string]string{
		"go.mod":          "module example.com/m\n\ngo 1.21\n",
		"pkg/x/x.go":      "package x\n",
		"cmd/dfs/main.go": "package main\n\nfunc main() {}\n",
		"a/a_test.go": `package a

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRunServer(t *testing.T) {
	bin := filepath.Join(os.Getenv("DITTOFS_E2E_BIN"), "dfs")
	cmd := exec.Command(bin)
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", bin, err)
	}
	marker := filepath.Join(os.Getenv("GOCOVERDIR"), fmt.Sprintf("dfs-start.%d", cmd.Process.Pid))
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatalf("writing start marker: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("running %s: %v", bin, err)
	}
}
`,
	}))
	cells, err := Select(root, r, "g", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out, Coverage: true})
	if err != nil {
		t.Fatal(err)
	}
	if o := rep.Outcomes[0]; o.Result != report.Failed || !strings.Contains(o.Note, "no coverage blocks") {
		t.Fatalf("outcome %+v, want failed naming the empty profile; output:\n%s", o, out.String())
	}
	if _, err := os.Stat(filepath.Join(rep.Dir, "g", "coverage.txt")); !os.IsNotExist(err) {
		t.Fatalf("coverage.txt left behind for empty profile: %v", err)
	}
}

// A retry of a covered root cell keeps its counters apart from the first
// pass's profile.
func TestCoverageRootServerRetryKeepsFirstPass(t *testing.T) {
	t.Setenv("DT_IN_CONTAINER", "")
	fakeSudo(t)
	marker := filepath.Join(t.TempDir(), "attempt")
	y := "suites:\n  g: { cmd: go test ./..., format: go-json, needs: [root], env: { DT_MARKER: " + strconv.Quote(marker) + " } }\n"
	root, r := anyRepo(t, y, withBins(map[string]string{
		"go.mod":     "module example.com/m\n\ngo 1.21\n",
		"pkg/x/x.go": "package x\n",
		"pkg/a/a.go": `package a

func Work() int { return 1 }

func RetryOnly() int { return 2 }
`,
		"cmd/dfs/main.go": `package main

import (
	"os"

	"example.com/m/pkg/a"
)

func main() {
	if len(os.Args) > 1 {
		a.RetryOnly()
		return
	}
	a.Work()
}
`,
		"a/a_test.go": `package a

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRunServer(t *testing.T) {
	bin := filepath.Join(os.Getenv("DITTOFS_E2E_BIN"), "dfs")
	marker := os.Getenv("DT_MARKER")
	args := []string(nil)
	if _, err := os.Stat(marker); os.IsNotExist(err) {
		if err := os.WriteFile(marker, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		args = []string{"retry"}
	}
	cmd := exec.Command(bin, args...)
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", bin, err)
	}
	startMarker := filepath.Join(os.Getenv("GOCOVERDIR"), fmt.Sprintf("dfs-start.%d", cmd.Process.Pid))
	if err := os.WriteFile(startMarker, nil, 0o644); err != nil {
		t.Fatalf("writing start marker: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("running %s: %v", bin, err)
	}
	t.Fatal("once")
}
`,
	}))
	cells, err := Select(root, r, "g", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out, Coverage: true, Retry: 1})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(rep.Dir, "g")
	body, err := os.ReadFile(filepath.Join(dir, "coverage.txt"))
	if err != nil {
		t.Fatalf("no first-pass profile: %v", err)
	}
	var work, retry string
	for _, line := range strings.Split(string(body), "\n") {
		if strings.Contains(line, "pkg/a/a.go:3.") {
			work = line
		}
		if strings.Contains(line, "pkg/a/a.go:5.") {
			retry = line
		}
	}
	if work == "" || !strings.HasSuffix(work, " 1") {
		t.Fatalf("first-pass Work block = %q in profile:\n%s", work, body)
	}
	if retry == "" || !strings.HasSuffix(retry, " 0") {
		t.Fatalf("retry-only RetryOnly block = %q, want count 0 in first-pass profile:\n%s", retry, body)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "covdata-retry-1"))
	if err != nil {
		t.Fatalf("retry did not get its own covdata directory: %v; outcome %+v\noutput:\n%s", err, rep.Outcomes[0], out.String())
	}
	var meta, counters bool
	for _, e := range entries {
		meta = meta || strings.HasPrefix(e.Name(), "covmeta.")
		counters = counters || strings.HasPrefix(e.Name(), "covcounters.")
	}
	if !meta || !counters {
		t.Fatalf("retry covdata has meta=%v counters=%v; want the retried server's files there", meta, counters)
	}
}

// serverCoverage refuses a profile when a recorded server start (dfs-start.pid)
// has no covcounters file, so one process's counters cannot mask a lost
// server's data.
func TestServerCoverageRequiresCounterPerStart(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	cov := filepath.Join(out, "covdata")
	if err := os.MkdirAll(cov, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{fixture.StartMarkerPrefix + "123": "", "covmeta.x": "", "covcounters.x.456.1": ""} {
		if err := os.WriteFile(filepath.Join(cov, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tester := tester{ctx: t.Context(), root: dir, vals: map[string]string{"out": out}, coverage: true, out: &bytes.Buffer{}}
	err := tester.serverCoverage()
	if err == nil || !strings.Contains(err.Error(), "pid 123") {
		t.Fatalf("serverCoverage with a missing started pid: %v, want pid 123 named", err)
	}
}

// A run without --coverage writes no profile and adds no coverage flags.
func TestNoCoverageWritesNoProfile(t *testing.T) {
	files := map[string]string{
		"go.mod":               goModule["go.mod"],
		"internal/a/a.go":      "package a\n\nfunc Add(a, b int) int { return a + b }\n",
		"internal/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n",
	}
	o, out, dir := goRun(t, "suites:\n  g: { cmd: go test ./..., format: go-json }\n", files)
	if o.Result != report.Passed {
		t.Fatalf("outcome %+v", o)
	}
	if strings.Contains(out, "-covermode") {
		t.Errorf("a plain run added coverage flags:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "g", "coverage.txt")); !os.IsNotExist(err) {
		t.Errorf("coverage.txt written without --coverage: %v", err)
	}
}

// A command that wrote no profile stops the merge, so the cell has none.
func TestMergeCoverageNeedsEveryProfile(t *testing.T) {
	dir := t.TempDir()
	tester := tester{vals: map[string]string{"out": dir}, coverage: true}
	err := tester.mergeCoverage(1)
	if err == nil || !strings.Contains(err.Error(), "command 1 wrote no profile") {
		t.Fatalf("mergeCoverage with no profile: %v, want a missing-command error", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "coverage-1.txt"), []byte("mode: set\ngithub.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 1 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = tester.mergeCoverage(2)
	if err == nil || !strings.Contains(err.Error(), "command 2 wrote no profile") {
		t.Fatalf("mergeCoverage with one of two profiles: %v, want command 2 named", err)
	}
}

// A retry writes its own profile, and the merge keeps the first pass's.
// A failed test runs again under the command it failed in alone: another
// command's own -run or -skip leaves it out, and the retry's -run would put it
// back. Catches a retry that gives every command every failed test.
func TestRetryRunsATestUnderTheCommandItFailedIn(t *testing.T) {
	t.Setenv("DT_IN_CONTAINER", "")
	root, r := anyRepo(t, "suites:\n  g: { cmd: [go test -skip=^TestA$ ./..., go test -short -run=^TestA$ ./...], format: go-json }\n", map[string]string{
		"go.mod": goModule["go.mod"],
		"a/a_test.go": `package a

import (
	"os"
	"testing"
)

func TestA(t *testing.T) {
	if !testing.Short() {
		t.Error("TestA ran under the first command")
	}
	if _, err := os.Stat("ran"); err != nil {
		_ = os.WriteFile("ran", nil, 0o644)
		t.Fatal("once")
	}
}

func TestB(t *testing.T) {}
`,
	})
	cells, err := Select(root, r, "g", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out, Retry: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.Outcomes[0]; got.Result != report.Passed {
		t.Errorf("a test that passes when its own command runs it again: the cell is %s (%s), want passed", got.Result, got.Note)
	}
	for file, want := range map[string]bool{"go-test-1-retry-1.json": false, "go-test-2-retry-1.json": true} {
		if _, err := os.Stat(filepath.Join(rep.Dir, "g", file)); (err == nil) != want {
			t.Errorf("%s is there: %v, want %v: only the second command ran TestA", file, err == nil, want)
		}
	}
}

func TestRetryProfileStaysOutOfMerge(t *testing.T) {
	t.Setenv("DT_IN_CONTAINER", "")
	files := map[string]string{
		"go.mod":               goModule["go.mod"],
		"internal/a/a.go":      "package a\n\nfunc Add(a, b int) int { return a + b }\n",
		"internal/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { t.Fatal(\"bad\") }\n",
	}
	root, r := anyRepo(t, "suites:\n  g: { cmd: go test ./..., format: go-json }\n", files)
	cells, err := Select(root, r, "g", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rep, err := Run(context.Background(), cells, Options{Root: root, Results: filepath.Join(root, "results"), Out: &out, Coverage: true, Retry: 1})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(rep.Dir, "g")
	merged, err := os.ReadFile(filepath.Join(dir, "coverage.txt"))
	if err != nil {
		t.Fatalf("the first pass wrote no merged profile: %v", err)
	}
	first, err := os.ReadFile(filepath.Join(dir, "coverage-1.txt"))
	if err != nil {
		t.Fatalf("the first pass wrote no per-command profile: %v", err)
	}
	if !bytes.Equal(merged, first) {
		t.Fatalf("the retry changed the merged profile:\nmerged:\n%s\nfirst:\n%s", merged, first)
	}
	if _, err := os.Stat(filepath.Join(dir, "coverage-1-retry-1.txt")); err != nil {
		t.Fatalf("the retry did not write its own profile: %v", err)
	}
}
