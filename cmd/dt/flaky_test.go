package main

import (
	"bytes"
	"os"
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
	if !strings.Contains(out, filepath.Join("new", "x_test.go")+":9: S1: ") ||
		strings.Contains(out, filepath.Join("old", "x_test.go")) {
		t.Errorf("dt flaky scan --base HEAD~1:\n%s\nwant the new file's sleep only", out)
	}
}

// A folder that is a link is walked, a file that does not parse does not hide
// the others, and a path that is not a test file is an error.
func TestFlakyScanPathEdges(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "real", "a_test.go"), sleepyTest)
	writeFile(t, filepath.Join(dir, "real", "a_bad_test.go"), "package p\nfunc {")
	writeFile(t, filepath.Join(dir, "real", "c.go"), "package p\n")
	if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "link")); err != nil {
		t.Skip("no symlinks here:", err)
	}

	out, err := dt(t, "flaky", "scan", filepath.Join(dir, "link"))
	if err == nil {
		t.Error("a file that does not parse: want an error at the end")
	}
	if !strings.Contains(out, "a_test.go:9: S1: ") {
		t.Errorf("dt flaky scan through a link:\n%s\nwant the sleep of a_test.go", out)
	}
	if _, err := dt(t, "flaky", "scan", filepath.Join(dir, "real", "c.go")); err == nil {
		t.Error("a path that is not a _test.go file: want an error")
	}
	if err := os.Symlink(filepath.Join(dir, "real", "a_test.go"), filepath.Join(dir, "l_test.go")); err == nil {
		if _, err := dt(t, "flaky", "scan", filepath.Join(dir, "l_test.go")); err == nil {
			t.Error("a named test file that is a link: want an error, not an empty scan")
		}
	}
}

// A path that cannot be read is an error, not a file left out; and a scan with
// no path warns when a test file has changes that are not committed.
func TestFlakyScanErrorsAndWarning(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "x_test.go"), sleepyTest)
	if _, err := dt(t, "flaky", "scan", filepath.Join(dir, "x_test.go", "y_test.go")); err == nil {
		t.Error("a path under a file: want the stat error, not an empty scan")
	}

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
	writeFile(t, filepath.Join(root, "a_test.go"), sleepyTest)
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "base")
	writeFile(t, filepath.Join(root, "a_test.go"), sleepyTest+"\n// edited\n")

	var out, errOut bytes.Buffer
	cmd := newRoot(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"flaky", "scan", "--base", "HEAD"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), "not committed") || !strings.Contains(errOut.String(), "a_test.go") {
		t.Errorf("dt flaky scan with an uncommitted test change, stderr:\n%s\nwant the warning naming a_test.go", errOut.String())
	}

	// A path git would quote (a space, a non-ASCII byte) is still named.
	writeFile(t, filepath.Join(root, "sp ace", "s_test.go"), sleepyTest)
	writeFile(t, filepath.Join(root, "unicod\u00e9", "u_test.go"), sleepyTest)
	errOut.Reset()
	cmd = newRoot(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"flaky", "scan", "--base", "HEAD"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if w := errOut.String(); !strings.Contains(w, "sp ace") || !strings.Contains(w, "unicod\u00e9") {
		t.Errorf("stderr:\n%s\nwant the warning to name the files with a space and a non-ASCII byte", w)
	}
	if err := os.RemoveAll(filepath.Join(root, "sp ace")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "unicod\u00e9")); err != nil {
		t.Fatal(err)
	}

	// Files the scan would skip anyway, a deletion, and a clean tree are silent.
	git("add", ".")
	git("commit", "-q", "-m", "edit")
	writeFile(t, filepath.Join(root, "testdata", "t_test.go"), sleepyTest)
	writeFile(t, filepath.Join(root, ".hid", "h_test.go"), sleepyTest)
	if err := os.Remove(filepath.Join(root, "a_test.go")); err != nil {
		t.Fatal(err)
	}
	errOut.Reset()
	cmd = newRoot(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"flaky", "scan", "--base", "HEAD"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(errOut.String(), "not committed") {
		t.Errorf("dt flaky scan with only skipped or deleted test changes, stderr:\n%s\nwant no warning", errOut.String())
	}
}
