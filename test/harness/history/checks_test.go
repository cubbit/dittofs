package history

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/report"
)

func checkCell(name, result string) report.Cell {
	return report.Cell{Name: name, Result: result, Note: "`cmd` exited 1"}
}

func renderScore(t *testing.T, r Report, format string) string {
	t.Helper()
	var b bytes.Buffer
	if err := r.Write(&b, format); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// All nightly checks passing are listed in the thread reply, Markdown and
// text, and do not change the title.
func TestScoreChecksAllPass(t *testing.T) {
	r := Score([]report.Run{{Name: "r", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 9, 1),
		checkCell("deadcode", report.Passed),
		checkCell("lint-extra", report.Passed),
	}}}, nil)
	if got := r.slackTitle(); !strings.Contains(got, "Conformance score: 90.0% overall (first run)") || strings.Contains(got, "checks:") {
		t.Errorf("title = %q, want unchanged title", got)
	}
	for _, want := range []string{
		":white_check_mark: deadcode: passed",
		":white_check_mark: lint-extra: passed",
	} {
		if s := renderScore(t, r, "slack"); !strings.Contains(s, want) {
			t.Errorf("slack lacks %q:\n%s", want, s)
		}
		if s := renderScore(t, r, "text"); !strings.Contains(s, want) {
			t.Errorf("text lacks %q:\n%s", want, s)
		}
		if s := renderScore(t, r, "md"); !strings.Contains(s, want) {
			t.Errorf("md lacks %q:\n%s", want, s)
		}
		doc := renderThread(t, r)
		found := false
		for _, bl := range doc.Blocks {
			if bl.Text != nil && strings.Contains(bl.Text.Text, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("thread blocks lack %q: %+v", want, doc.Blocks)
		}
	}
}

// A failed check names why in the reply and Markdown, and flags the title.
func TestScoreChecksFailureAndTitle(t *testing.T) {
	r := Score([]report.Run{{Name: "r", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 9, 1),
		checkCell("deadcode", report.Failed),
		checkCell("lint-extra", report.Failed),
	}}}, nil)
	r.SetCheckDetail("deadcode", "2 new findings")
	r.SetCheckDetail("lint-extra", "stale baseline rule")
	title := r.slackTitle()
	if !strings.Contains(title, "· checks: deadcode failed, lint-extra failed") {
		t.Errorf("title = %q, want failed checks suffix", title)
	}
	slack := renderScore(t, r, "slack")
	for _, want := range []string{
		":x: deadcode: failed (2 new findings)",
		":x: lint-extra: failed (stale baseline rule)",
	} {
		if !strings.Contains(slack, want) {
			t.Errorf("slack lacks %q:\n%s", want, slack)
		}
	}
	md := renderScore(t, r, "md")
	if !strings.Contains(md, "## Nightly checks") || !strings.Contains(md, ":x: deadcode: failed (2 new findings)") {
		t.Errorf("md lacks failed check:\n%s", md)
	}
	var doc Report
	if err := json.Unmarshal([]byte(renderScore(t, r, "json")), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Checks) != 2 || doc.Checks[0].Detail != "2 new findings" || doc.Checks[1].Detail != "stale baseline rule" {
		t.Errorf("json checks = %+v", doc.Checks)
	}
}

// A planned check no run wrote is shown as not run and flags the title.
func TestScoreChecksPlannedNotRun(t *testing.T) {
	r := ScorePlanned(nil, nil, []string{"deadcode", "lint-extra"})
	for _, c := range r.Checks {
		if c.Result != report.NotRun {
			t.Errorf("%s = %q, want not run", c.Name, c.Result)
		}
	}
	if title := r.slackTitle(); !strings.Contains(title, "checks: deadcode not run, lint-extra not run") {
		t.Errorf("title = %q", title)
	}
	if s := renderScore(t, r, "slack"); !strings.Contains(s, ":white_medium_square: deadcode: not run") {
		t.Errorf("slack:\n%s", s)
	}
}

// With no check cell planned or run, no nightly checks section appears.
func TestScoreNoChecksNoSection(t *testing.T) {
	r := Score([]report.Run{{Name: "r", Cells: []report.Cell{mkSlackCell("pjdfstest/badger/3", 9, 1)}}}, nil)
	if len(r.Checks) != 0 {
		t.Fatalf("checks = %+v, want none", r.Checks)
	}
	if s := renderScore(t, r, "slack"); strings.Contains(s, "Nightly checks") {
		t.Errorf("unexpected checks section:\n%s", s)
	}
	if s := renderScore(t, r, "md"); strings.Contains(s, "Nightly checks") {
		t.Errorf("unexpected md checks section:\n%s", s)
	}
}

// When only checks ran, every format still reports them and the title says no
// conformance cell ran.
func TestScoreChecksWithoutConformance(t *testing.T) {
	r := Score([]report.Run{{Name: "r", Cells: []report.Cell{
		checkCell("deadcode", report.Failed),
		checkCell("lint-extra", report.Passed),
	}}}, nil)
	if title := r.slackTitle(); !strings.Contains(title, "no conformance cell ran") || !strings.Contains(title, "checks: deadcode failed") {
		t.Errorf("title = %q", title)
	}
	for _, format := range []string{"text", "slack", "md", "slack-thread"} {
		s := renderScore(t, r, format)
		if !strings.Contains(s, "deadcode") || !strings.Contains(s, "lint-extra") {
			t.Errorf("%s lacks checks:\n%s", format, s)
		}
	}
}

// Checks stay in the plain-text fallback ahead of a truncation cut.
func TestScoreChecksSurviveTruncation(t *testing.T) {
	var cells []report.Cell
	for i := 0; i < 800; i++ {
		name := fmt.Sprintf("pynfs/reboot/badger/%03d%s", i, strings.Repeat("x", 60))
		cells = append(cells, mkSlackCell(name, 1, 0))
	}
	cells = append(cells, checkCell("deadcode", report.Passed), checkCell("lint-extra", report.Failed))
	r := Score([]report.Run{{Name: "new", Cells: cells}}, nil)
	title := r.slackTitle()
	if !strings.Contains(title, "checks: lint-extra failed") {
		t.Errorf("title = %q", title)
	}
	slack := renderScore(t, r, "slack")
	if !strings.Contains(slack, "Nightly checks") || !strings.Contains(slack, ":x: lint-extra: failed") {
		t.Errorf("truncated slack lost checks:\n%.500s", slack)
	}
}

// ClassifyCheck reads the lint-extra stale marker and otherwise reports new
// G115 findings.
func TestClassifyCheckLintExtra(t *testing.T) {
	cases := []struct {
		name string
		log  string
		want string
	}{
		{"empty", "", ""},
		{"tool error", "[dt] $ test/lint-extra/g115.sh\n[dt] exit 127 after 1ms\ngolangci-lint: command not found\n", ""},
		{"typecheck error", "Error: typecheck: pkg/x.go:1:1: undefined: X\n", ""},
		{"new finding", "pkg/x.go:4:2: G115: integer overflow conversion int -> uint8 (gosec)\n", "new G115 findings"},
		{"stale rule", "g115: a baseline rule matches nothing: update it\n", "stale baseline rule"},
	}
	for _, tc := range cases {
		if got := ClassifyCheck("lint-extra", []byte(tc.log)); got != tc.want {
			t.Errorf("%s: ClassifyCheck = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := ClassifyCheck("other", []byte("anything")); got != "" {
		t.Errorf("unknown check = %q, want empty", got)
	}
}

// The lint-extra stale marker stays in the script the classifier reads.
func TestLintExtraMarkerMatchesScript(t *testing.T) {
	data, err := os.ReadFile("../../../test/lint-extra/g115.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), lintExtraStaleMarker) {
		t.Errorf("g115.sh lacks stale marker %q", lintExtraStaleMarker)
	}
}

// A skipped check is listed but does not flag the title like a failure.
func TestScoreChecksSkippedTitle(t *testing.T) {
	r := Score([]report.Run{{Name: "r", Cells: []report.Cell{
		checkCell("lint-extra", report.Skipped),
	}}}, nil)
	if title := r.slackTitle(); strings.Contains(title, "checks:") {
		t.Errorf("skipped check flagged title: %q", title)
	}
}
