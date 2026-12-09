package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const sleepyTest = "package p\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestX(t *testing.T) {\n\ttime.Sleep(time.Second)\n}\n"

// dt flaky scan PATH walks the directory for test files, leaves testdata
// out, and prints each suspect as FILE:LINE: SCENARIO: why.
func TestFlakyScanPath(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a", "x_test.go"), sleepyTest)
	writeFile(t, filepath.Join(dir, "a", "x.go"), strings.Replace(sleepyTest, "TestX(t *testing.T)", "X()", 1))
	writeFile(t, filepath.Join(dir, "a", "testdata", "y_test.go"), sleepyTest)

	out, err := dt(t, "flaky", "scan", dir)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "a", "x_test.go") + ":9: S1: "
	if !strings.HasPrefix(out, want) || strings.Count(out, "\n") != 1 {
		t.Errorf("dt flaky scan %s:\n%s\nwant one line starting %q", dir, out, want)
	}
}

// With no path, dt flaky scan reads the test files the branch adds or
// changes since --base, and none other.
func TestFlakyScanBase(t *testing.T) {
	gitless(t)
	checkout(t)
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		pre := []string{"-C", root, "-c", "user.name=dt", "-c", "user.email=dt@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}
		if out, err := exec.Command("git", append(pre, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	writeFile(t, filepath.Join(root, "old", "x_test.go"), sleepyTest)
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "base")
	writeFile(t, filepath.Join(root, "new", "x_test.go"), sleepyTest)
	git("add", ".")
	git("commit", "-q", "-m", "branch")

	out, err := dt(t, "flaky", "scan", "--base", "HEAD~1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, filepath.Join("new", "x_test.go")+":9: S1: ") || strings.Contains(out, "old") {
		t.Errorf("dt flaky scan --base HEAD~1:\n%s\nwant the new file's sleep only", out)
	}
}
