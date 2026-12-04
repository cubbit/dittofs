package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/test/harness/registry"
	"github.com/cubbit/dittofs/test/harness/report"
)

// A suite's lists per version are imported one by one, each with --where,
// whose values are trimmed: an entry that differs only in where's values
// merges into one, and a list imported without --where adds its own entries.
// Rows outside a table of tests are reported, and a --where with no axis or
// an empty value is refused.
func TestKnownImport(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "known.yaml")
	md := func(name, body string) string {
		path := filepath.Join(dir, name)
		writeFile(t, path, "| Test Name | Category | Reason | Issue |\n|---|---|---|---|\n"+body)
		return path
	}
	v3 := md("v3.md", "| x | proto | same | - |\n| z | feature | on 3 | - |\n\n| Status | Meaning |\n|---|---|\n| **Expected** | fix planned |\n")
	v4 := md("v4.md", "| x | proto | same | - |\n| z | feature | on 4 | - |\n")
	all := md("all.md", "| x | proto | same | - |\n")

	out, err := dt(t, "known", "import", v3, file, "--where", "nfs=3")
	if err != nil {
		t.Fatal(err)
	}
	if want := "left out \"Status\": not in a table of tests\nleft out \"**Expected**\": not in a table of tests\n"; out != want {
		t.Errorf("output %q, want %q", out, want)
	}
	for _, args := range [][]string{{v4, file, "--where", "nfs=4, 4.1"}, {all, file}} {
		if _, err := dt(t, append([]string{"known", "import"}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	entry := func(test, category, reason, where string) string {
		return "- test: " + test + "\n  status: fail\n  fix: wontfix\n  category: " + category + "\n  reason: " + reason + "\n" + where
	}
	want := entry("x", "proto", "same", "  where: {nfs: [\"3\", \"4\", \"4.1\"]}\n") +
		entry("z", "feature", "on 3", "  where: {nfs: [\"3\"]}\n") +
		entry("z", "feature", "on 4", "  where: {nfs: [\"4\", \"4.1\"]}\n") +
		entry("x", "proto", "same", "")
	if string(data) != want {
		t.Errorf("known file\n%s\nwant\n%s", data, want)
	}

	for _, where := range []string{"nfs", "nfs=3,"} {
		if _, err := dt(t, "known", "import", v3, file, "--where", where); err == nil || !strings.Contains(err.Error(), "expected AXIS=V") {
			t.Errorf("--where %s: got %v", where, err)
		}
	}
}

// dt known baseline writes smbtorture's baseline file in the checkout from a
// cell of the latest run, or of the run it names, and refuses another suite.
func TestKnownBaseline(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "test", "suites.yaml"), "")
	writeFile(t, filepath.Join(root, baselineFile), "")
	t.Chdir(root)
	results := filepath.Join(root, "test", "harness", "results")
	for _, name := range []string{"20261019T100000Z-aaaaaaaa", "20261019T110000Z-bbbbbbbb"} {
		_, commit, _ := strings.Cut(name, "-")
		tests := []report.Test{{Name: "smb2.connect", Status: report.Passed}}
		run := report.Run{Name: name, Commit: commit, Cells: []report.Cell{
			{Name: "smbtorture/memory", Result: "passed", Tests: tests},
			{Name: "pjdfstest/memory", Result: "passed", Tests: tests},
		}}
		if err := run.Write(filepath.Join(results, run.Name)); err != nil {
			t.Fatal(err)
		}
	}
	written := func() string {
		data, err := os.ReadFile(baselineFile)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	if _, err := dt(t, "known", "baseline", "smbtorture/memory"); err != nil || !strings.Contains(written(), "**DittoFS Commit:** bbbbbbbb\n") {
		t.Errorf("the latest run: %v\n%s", err, written())
	}
	if _, err := dt(t, "known", "baseline", "smbtorture/memory", "20261019T100000Z-aaaaaaaa"); err != nil || !strings.Contains(written(), "**DittoFS Commit:** aaaaaaaa\n") {
		t.Errorf("a named run: %v\n%s", err, written())
	}
	if _, err := dt(t, "known", "baseline", "pjdfstest/memory"); err == nil || !strings.Contains(written(), "aaaaaaaa") {
		t.Errorf("another suite: got %v\n%s", err, written())
	}
}

// dt known grade grades one failure as dt run grades it: a test named by its
// file name or its path, against the suite's known file and the quarantine
// list, at --tier, which picks the tests it runs. It prints the grade and the
// entry's issue and exits 0, or prints new and exits 1. A test the tier
// doesn't run, a suite of several cells and a name that picks several tests
// are errors, exit status 3, as is a test the suite doesn't have.
func TestKnownGrade(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "test", "suites.yaml"), "version: 1\ndefaults: { format: exit, tier: pr, timeout: { test: 30m, cell: 60m } }\nsuites:\n"+
		"  s: { cmd: \"true {test}\", tests: \"t/*/*.sh\", select: { pr: \"a*.sh\" }, known: k.yaml }\n"+
		"  m: { cmd: \"true {test} {v}\", tests: \"t/*/*.sh\", matrix: { v: [\"1\", \"2\"] }, known: k.yaml }\n")
	writeFile(t, filepath.Join(root, "k.yaml"),
		"- { test: t/x/a.sh, status: fail, fix: planned, category: bug, reason: r, issue: '#12', message: ': line 2: x' }\n"+
			"- { test: t/x/w.sh, status: fail, fix: wontfix, category: env, reason: r }\n")
	writeFile(t, filepath.Join(root, filepath.FromSlash(registry.QuarantinePath)),
		"- { suite: s, test: t/x/ab.sh, issue: '#34', expires: "+time.Now().AddDate(0, 0, 30).Format(time.DateOnly)+" }\n")
	for _, test := range []string{"x/a.sh", "x/ab.sh", "x/w.sh", "y/w.sh"} {
		writeFile(t, filepath.Join(root, "t", filepath.FromSlash(test)), "")
	}
	t.Chdir(root)

	for _, c := range []struct {
		args   []string
		out    string
		status exitStatus // 0 for none
	}{
		{[]string{"s", "a.sh", "`run` exited 1: line 2: x -y"}, "known #12\n", 0},
		{[]string{"s", "t/x/a.sh", "`run` exited 1: line 3: x -y"}, "new\n", 1},
		{[]string{"s", "ab.sh", "anything"}, "quarantined #34\n", 0},
		{[]string{"--tier", "merge", "s", "t/x/w.sh", "anything"}, "known\n", 0},
		{[]string{"m/2", "a.sh", ": line 2: x"}, "known #12\n", 0},
	} {
		out, err := dt(t, append([]string{"known", "grade"}, c.args...)...)
		var status exitStatus
		if errors.As(err, &status) != (c.status != 0) || status != c.status || out != c.out {
			t.Errorf("dt known grade %s: %q, %v; want %q, exit status %d", strings.Join(c.args, " "), out, err, c.out, c.status)
		}
	}
	for args, want := range map[string]string{
		"s|w.sh|m":              `no test "w.sh" in s`,
		"m|a.sh|m":              "m has 2 cells with a.sh: name one",
		"--tier|merge|s|w.sh|m": "w.sh names 2 tests of s: name one by its path",
		"s|z.sh|m":              `no test "z.sh" in s`,
	} {
		var status exitStatus
		if _, err := dt(t, append([]string{"known", "grade"}, strings.Split(args, "|")...)...); err == nil || errors.As(err, &status) || !strings.Contains(err.Error(), want) {
			t.Errorf("dt known grade %s: %v, want an error containing %q", strings.ReplaceAll(args, "|", " "), err, want)
		}
	}
}
