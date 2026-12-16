package quality

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// write writes files, by their slash-separated paths, under dir.
func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// checkout is a checkout's files that hold one baseline of each kind, and
// some that look like one and are not.
func checkout() map[string]string {
	return map[string]string{
		// Two //nolint directives; a string, a spaced comment and a block
		// comment that only mention one are not directives.
		"pkg/a/a.go": `package a

import "fmt"

//nolint:errcheck // the writer is a buffer
func A() {
	fmt.Println("//nolint")
	x := 1 //nolint:ineffassign // read by the debugger
	_ = x
	// nolint is not a directive with a space
	/* nolint */
}
`,
		// One time.Sleep call, one in a comment that is not, and three Skip
		// calls on a T and a B.
		"pkg/a/a_test.go": `package a

import (
	"testing"
	"time"
)

func TestA(t *testing.T) {
	time.Sleep(time.Millisecond)
	// time.Sleep(time.Second) in a comment is not a call
	if testing.Short() {
		t.Skip("short")
	}
	t.Skipf("why %d", 1)
}

// decision: the benchmark needs a server this package doesn't start.
func BenchmarkA(b *testing.B) { b.SkipNow() }
`,
		// time imported under another name: its Sleep is one call; another
		// type's Sleep is not.
		"pkg/b/b_test.go": `package b

import (
	"testing"
	tm "time"
)

type sleeper struct{}

func (sleeper) Sleep() {}

func TestB(t *testing.T) {
	tm.Sleep(1)
	var s sleeper
	s.Sleep()
}
`,
		// A helper that imports testing skips too; a time.Sleep outside a
		// test file is not a test's.
		"pkg/b/helper.go": `package b

import (
	"testing"
	"time"
)

func Need(tb testing.TB) {
	time.Sleep(1)
	tb.Skip("no server")
}
`,
		// A decoder's Skip, in a test file that doesn't import testing.
		"pkg/c/codec_test.go": `package c

type decoder struct{}

func (d *decoder) Skip(n int) {}

func decode(d *decoder) { d.Skip(4) }
`,
		// What the go tool leaves out is left out here too.
		"pkg/c/testdata/x_test.go":     "package x\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestX(t *testing.T) { time.Sleep(1); t.Skip() } //nolint:all\n",
		".hidden/y_test.go":            "package y\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestY(t *testing.T) { time.Sleep(1); t.Skip() } //nolint:all\n",
		"_tools/z_test.go":             "package z\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestZ(t *testing.T) { time.Sleep(1); t.Skip() } //nolint:all\n",
		"pkg/c/testdata/broken.go":     "package broken\n\nfunc {\n",
		"pkg/c/testdata/.golangci.yml": "linters: { exclusions: { rules: [ { path: x } ] } }\n",
		// Six exclusion rules at the root: two, three, and one in an older
		// configuration's issues section; a configuration below the root
		// is not the repository's.
		".golangci.yml": `version: "2"
linters:
  exclusions:
    rules:
      - path: a.go
        linters: [errcheck]
      - path: b.go
        text: "unused"
`,
		".golangci-nightly.yml": `version: "2"
linters:
  exclusions:
    warn-unused: true
    rules:
      # BEGIN GENERATED BASELINE
      - { path: "a.go", linters: [gosec], source: "x" }
      - { path: "b.go", linters: [gosec], source: "y" }
      - { path: "c.go", linters: [gosec], source: "z" }
      # END GENERATED BASELINE
`,
		".golangci-old.yaml": "issues:\n  exclude-rules:\n    - path: _test\\.go\n      linters: [gosec]\n",
		"sub/.golangci.yml":  "linters: { exclusions: { rules: [ { path: x }, { path: y } ] } }\n",
		// Known files a suite and an option name, one named twice: three
		// known failures, one with a field this dt doesn't know, and one
		// expected skip. A known key outside a suite or an option names no
		// known file.
		"test/suites.yaml": `version: 1
defaults: { known: test/a/missing.yaml }
suites:
  a:
    cmd: "true"
    known: test/a/known.yaml
    options:
      o: { cmd: "true", known: test/a/known-o.yaml }
  b: { cmd: "true", known: ./test/a/known.yaml }
`,
		"test/a/known.yaml": `# a known file
- { test: TestA, status: fail, fix: planned, category: bug, reason: r, issue: "#1" }
- { test: TestB, status: fail, fix: wontfix, category: env, reason: r }
- { test: TestC, status: skip, fix: wontfix, category: env, reason: r }
`,
		"test/a/known-o.yaml":          "- { test: TestD, status: fail, fix: wontfix, category: env, reason: r, later: field }\n",
		"test/harness/quarantine.yaml": "- { suite: a, test: TestE, issue: \"#2\", expires: 2027-01-31 }\n- { suite: a, test: TestF, issue: \"#3\", expires: 2027-01-31 }\n",
	}
}

// Each baseline counts what the checkout holds and nothing that only looks
// like it: //nolint directives, the root's lint exclusion rules, time.Sleep
// calls in test files, Skip calls in files that import testing, and the
// entries of the known files and the quarantine list.
func TestCountBaselines(t *testing.T) {
	all := Baselines{Nolint: 2, Exclusions: 6, Sleeps: 2, Skips: 4, Known: 3, ExpectedSkips: 1, Quarantined: 2}
	for _, c := range []struct {
		name    string
		change  map[string]string // files written over the checkout's, "" to remove one
		want    Baselines
		wantErr string
	}{
		{name: "one of each kind", want: all},
		{name: "no quarantine list", change: map[string]string{"test/harness/quarantine.yaml": ""}, want: Baselines{Nolint: 2, Exclusions: 6, Sleeps: 2, Skips: 4, Known: 3, ExpectedSkips: 1}},
		{name: "a known file the registry names is missing", change: map[string]string{"test/a/known-o.yaml": ""}, wantErr: "test/a/known-o.yaml"},
		{name: "a Go file that doesn't parse", change: map[string]string{"pkg/d/d.go": "package d\n\nfunc {\n"}, wantErr: "pkg/d/d.go"},
		{name: "no registry", change: map[string]string{"test/suites.yaml": ""}, wantErr: "test/suites.yaml"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			files := checkout()
			for name, text := range c.change {
				if text == "" {
					delete(files, name)
					continue
				}
				files[name] = text
			}
			write(t, dir, files)
			got, err := CountBaselines(os.DirFS(dir))
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("CountBaselines = %+v, %v; want an error naming %s", got, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("CountBaselines = %+v, want %+v", got, c.want)
			}
		})
	}
}

// At counts the baselines at the last commit on the first-parent line before
// the time given, from git: a side branch's commit merged later is not on
// that line, and the working tree's changes and untracked files never count.
// Of the commit's files, a symbolic link to a test file and a test file in a
// testdata directory are not counted, as the go tool doesn't build them.
func TestAt(t *testing.T) {
	repo := t.TempDir()
	git := func(date string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=dt", "-c", "user.email=dt@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		if date != "" {
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	sleeps := func(n int) string {
		return "package a\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestA(t *testing.T) {\n" + strings.Repeat("\ttime.Sleep(1)\n", n) + "}\n"
	}
	git("", "init", "-q")
	write(t, repo, map[string]string{"test/suites.yaml": "version: 1\nsuites: {}\n", "a_test.go": sleeps(1), "README.md": "x\n", "pkg/testdata/x_test.go": sleeps(4)})
	if err := os.Symlink("a_test.go", filepath.Join(repo, "link_test.go")); err != nil {
		t.Fatal(err)
	}
	git("2026-12-01T10:00:00Z", "add", "-A")
	git("2026-12-01T10:00:00Z", "commit", "-qm", "first")
	first := git("", "rev-parse", "HEAD")
	git("", "checkout", "-qb", "side")
	write(t, repo, map[string]string{"a_test.go": sleeps(3)})
	git("2026-12-04T10:00:00Z", "commit", "-qam", "side")
	git("", "checkout", "-q", "-")
	git("2026-12-08T10:00:00Z", "merge", "-q", "--no-ff", "-m", "merge", "side")
	merge := git("", "rev-parse", "HEAD")
	// Changes git doesn't hold: neither counts.
	write(t, repo, map[string]string{"a_test.go": sleeps(7), "b_test.go": sleeps(5)})

	ctx := context.Background()
	for _, c := range []struct {
		before string
		commit string
		sleeps int
	}{
		{"2026-12-05T00:00:00Z", first, 1},
		{"2026-12-09T00:00:00Z", merge, 3},
	} {
		commit, b, err := At(ctx, repo, "HEAD", at(t, c.before))
		if err != nil {
			t.Fatalf("At %s: %v", c.before, err)
		}
		if commit != c.commit || b.Sleeps != c.sleeps {
			t.Errorf("At %s = %s, %d sleeps; want %s, %d", c.before, commit, b.Sleeps, c.commit, c.sleeps)
		}
	}
	if commit, _, err := At(ctx, repo, "HEAD", at(t, "2026-11-30T00:00:00Z")); err == nil || !strings.Contains(err.Error(), "no commit") {
		t.Errorf("At before the first commit = %s, %v; want no commit", commit, err)
	}
}

// readObjects takes git cat-file --batch's answer apart by each object's
// size, and refuses one that doesn't end where its size says or claims more
// than a file the baselines read can be.
func TestReadObjects(t *testing.T) {
	const a, b = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	for _, c := range []struct {
		name, answer string
		want         []string // each name and content given, as name=content
		wantErr      string
	}{
		{"two files", a + " blob 9\npackage a\n" + b + " blob 0\n\n", []string{"a.go=package a", "b.yaml="}, ""},
		{"a content longer than its size", a + " blob 7\npackage a\n" + b + " blob 0\n\n", nil, "doesn't end where its size says"},
		{"a size past the bound", a + " blob 99999999999\n", nil, "blob 99999999999"},
		{"an object git doesn't have", a + " missing\n", nil, "missing"},
		{"another object than asked", b + " blob 0\n\n", nil, b},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			err := readObjects(bufio.NewReader(strings.NewReader(c.answer)), []string{"a.go", "b.yaml"}, []string{a, b}, func(name string, data []byte) error {
				got = append(got, name+"="+strings.TrimSuffix(string(data), "\n"))
				return nil
			})
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("readObjects = %q, %v; want an error naming %q", got, err, c.wantErr)
				}
				return
			}
			if err != nil || strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Errorf("readObjects = %q, %v; want %q", got, err, c.want)
			}
		})
	}
}
