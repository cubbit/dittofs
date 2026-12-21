package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/report"
)

// Nightly checks appear in the score thread, with their failure detail read
// from the failed cell's log and a fallback to its note when the log is missing.
func TestScoreNightlyChecks(t *testing.T) {
	results := filepath.Join(t.TempDir(), "results")
	deadcodeLog := "deadcode: new finding(s) not in test/deadcode/baseline.txt:\n" +
		"example.com/x/pkg\tDead\n" +
		"deadcode: wire or delete new findings; run dt deadcode --update only for stale entries\n"
	lintLog := "g115: a baseline rule matches nothing: update it\n"
	run := report.Run{Name: "20261220T040000Z-nightly", Cells: []report.Cell{
		{Name: "pjdfstest/badger/3", Result: report.Passed, Tests: []report.Test{{Name: "p", Status: report.Passed}}},
		{Name: "deadcode", Result: report.Failed, Log: "logs/deadcode.log", Note: "`dt deadcode` exited 1"},
		{Name: "lint-extra", Result: report.Failed, Log: "logs/lint-extra.log", Note: "`test/lint-extra/g115.sh` exited 1"},
	}}
	dir := filepath.Join(results, run.Name)
	if err := run.Write(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs", "deadcode.log"), []byte(deadcodeLog), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs", "lint-extra.log"), []byte(lintLog), 0o644); err != nil {
		t.Fatal(err)
	}
	execScore := func(args ...string) (string, string, error) {
		var out, errOut bytes.Buffer
		root := newRoot(&out)
		root.SetErr(&errOut)
		root.SetArgs(append(args, "--results", results))
		err := root.Execute()
		return out.String(), errOut.String(), err
	}
	out, errOut, err := execScore("score", run.Name, "--planned", "deadcode,lint-extra,pjdfstest/badger/3",
		"--format", "slack-thread")
	if err != nil {
		t.Fatal(err)
	}
	if out == "" {
		t.Fatalf("empty output, stderr: %s", errOut)
	}
	var thread struct {
		Title  string `json:"title"`
		Text   string `json:"text"`
		Blocks []struct {
			Text *struct {
				Text string `json:"text"`
			} `json:"text"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal([]byte(out), &thread); err != nil {
		t.Fatalf("slack-thread JSON: %v\n%s", err, out)
	}
	if !strings.Contains(thread.Title, "checks: deadcode failed, lint-extra failed") {
		t.Errorf("title = %q, want failed checks suffix", thread.Title)
	}
	for _, want := range []string{
		":x: deadcode: failed (1 new finding)",
		":x: lint-extra: failed (stale baseline rule)",
	} {
		if !strings.Contains(thread.Text, want) {
			t.Errorf("text lacks %q:\n%s", want, thread.Text)
		}
		found := false
		for _, bl := range thread.Blocks {
			if bl.Text != nil && strings.Contains(bl.Text.Text, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("blocks lack %q: %+v", want, thread.Blocks)
		}
	}

	// A missing log falls back to the cell's note without failing dt score.
	if err := os.Remove(filepath.Join(dir, "logs", "lint-extra.log")); err != nil {
		t.Fatal(err)
	}
	out, _, err = execScore("score", run.Name, "--format", "slack")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, ":x: lint-extra: failed (`test/lint-extra/g115.sh` exited 1)") {
		t.Errorf("missing log fallback missing:\n%s", out)
	}
}

// dt score reads the latest run, or the runs named, scores their conformance
// cells, and compares them with --previous; several runs merge by cell. A
// format it doesn't write is an error, and no run at all is a note and no
// failure.
func TestScore(t *testing.T) {
	results := filepath.Join(t.TempDir(), "results")
	write := func(name string, passed, failed int) {
		c := report.Cell{Name: "pjdfstest/badger/3", Result: report.Failed}
		for i := 0; i < passed; i++ {
			c.Tests = append(c.Tests, report.Test{Name: "p", Status: report.Passed})
		}
		for i := 0; i < failed; i++ {
			c.Tests = append(c.Tests, report.Test{Name: "f", Status: report.Failed})
		}
		if err := (report.Run{Name: name, Cells: []report.Cell{c}}).Write(filepath.Join(results, name)); err != nil {
			t.Fatal(err)
		}
	}
	write("20261020T100000Z-old", 1, 1)
	write("20261021T100000Z-new", 3, 1)

	run := func(args ...string) (string, string, error) {
		var out, errOut bytes.Buffer
		root := newRoot(&out)
		root.SetErr(&errOut)
		root.SetArgs(append(args, "--results", results))
		err := root.Execute()
		return out.String(), errOut.String(), err
	}
	out, _, err := run("score")
	if err != nil || !strings.Contains(out, "NFS conformance: 75.0% (3 / 4; 0 skipped)") ||
		!strings.Contains(out, "pjdfstest/badger/3: 75.0% (3 / 4; 0 skipped)") || !strings.Contains(out, "no previous run") {
		t.Errorf("latest: %v\n%s", err, out)
	}
	out, _, err = run("score", "--previous", "20261020T100000Z-old")
	if err != nil || !strings.Contains(out, "+25.0 pp, +2 passed, +2 total") {
		t.Errorf("previous: %v\n%s", err, out)
	}
	out, _, err = run("score", "20261021T100000Z-new", "20261020T100000Z-old", "--planned", "pynfs/badger/0", "--format", "json")
	var got struct {
		Compared bool
		Lines    []struct {
			Name  string
			Tests struct{ Passed, Failed int }
		}
	}
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || got.Compared {
		t.Errorf("json: %v\n%s", err, out)
	}
	seen := map[string]bool{}
	for _, l := range got.Lines {
		seen[l.Name] = true
		if l.Name == "Conformance" && l.Tests.Passed != 3 {
			t.Errorf("merged conformance passed %d, want the newer run's 3\n%s", l.Tests.Passed, out)
		}
	}
	if !seen["Conformance"] || !seen["pynfs/badger/0"] {
		t.Errorf("json lacks the headline or the planned cell: %v\n%s", seen, out)
	}
	md := filepath.Join(t.TempDir(), "score.md")
	if _, _, err := run("score", "--md", md); err != nil {
		t.Fatalf("--md: %v", err)
	}
	if data, err := os.ReadFile(md); err != nil || !strings.Contains(string(data), "| Conformance") || !strings.Contains(string(data), "| pjdfstest/badger/3 | cell |") {
		t.Errorf("--md: %q, %v", data, err)
	}
	if _, _, err := run("score", "no-such-run"); err == nil {
		t.Error("unreadable named run: no error")
	}
	if _, _, err := run("score", "--format", "xml"); err == nil {
		t.Error("unknown format: no error")
	}
	if _, _, err := run("score", "--ci", "--previous", "x"); err == nil {
		t.Error("--ci and --previous: no error")
	}
	link := "https://github.com/cubbit/dittofs/actions/runs/1/attempts/1"
	out, _, err = run("score", "--previous", "20261020T100000Z-old", "--format", "slack", "--link", link)
	if err != nil || !strings.Contains(out, "<"+link+"|Actions run summary>") {
		t.Errorf("slack link: %v\n%s", err, out)
	}
	out, _, err = run("score", "--previous", "20261020T100000Z-old", "--format", "slack-thread", "--link", link)
	var thread struct{ Title, Text, Link string }
	if err != nil || json.Unmarshal([]byte(out), &thread) != nil || thread.Link != link || !strings.Contains(thread.Text, "full report") {
		t.Errorf("slack-thread: %v\n%s", err, out)
	}
	longLink := "https://x/" + strings.Repeat("a", 2000)
	for _, args := range [][]string{
		{"score", "--format", "text", "--link", link},
		{"score", "--format", "md", "--link", link},
		{"score", "--format", "json", "--link", link},
		{"score", "--format", "slack", "--link", "ftp://x"},
		{"score", "--format", "slack", "--link", "https://a b"},
		{"score", "--format", "slack", "--link", "https://a|b"},
		{"score", "--format", "slack", "--link", "notaurl"},
		{"score", "--format", "slack", "--link", longLink},
	} {
		if _, _, err := run(args...); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	empty := filepath.Join(t.TempDir(), "none")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	var out2, errOut bytes.Buffer
	root := newRoot(&out2)
	root.SetErr(&errOut)
	root.SetArgs([]string{"score", "--results", empty})
	if err := root.Execute(); err != nil || !strings.Contains(errOut.String(), "no run in "+empty) {
		t.Errorf("no run: %v, out %q, err %q", err, out2.String(), errOut.String())
	}
}
