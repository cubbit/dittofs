package history

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cubbit/dittofs/test/harness/report"
)

// mkSlackCell is a conformance cell with passed and failed tests.
func mkSlackCell(name string, passed, failed int) report.Cell {
	c := report.Cell{Name: name, Result: report.Passed}
	if failed > 0 {
		c.Result = report.Failed
	}
	for i := 0; i < passed; i++ {
		c.Tests = append(c.Tests, testResult("p", report.Passed, "", ""))
	}
	for i := 0; i < failed; i++ {
		c.Tests = append(c.Tests, testResult("f", report.Failed, "", ""))
	}
	return c
}

// A no-change night is a short post: one headline, a change count and no cell
// rows that did not change.
func TestScoreSlackNoChange(t *testing.T) {
	current := report.Run{Name: "new", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 9, 1),
		mkSlackCell("pynfs/badger/0", 5, 0),
		mkSlackCell("wpts/badger-s3/1", 3, 0),
	}}
	previous := report.Run{Name: "old", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 9, 1),
		mkSlackCell("pynfs/badger/0", 5, 0),
		mkSlackCell("wpts/badger-s3/1", 3, 0),
	}}
	var b bytes.Buffer
	if err := Score([]report.Run{current}, []report.Run{previous}).Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	if n := len(strings.Split(strings.TrimRight(s, "\n"), "\n")); n > 8 {
		t.Errorf("no-change slack is %d lines, want at most 8:\n%s", n, s)
	}
	if !strings.Contains(s, "no change") {
		t.Errorf("no-change slack lacks the trend:\n%s", s)
	}
	if strings.Contains(s, "pjdfstest/badger/3:") {
		t.Errorf("unchanged cell listed:\n%s", s)
	}
	if strings.Contains(s, "cells changed:") {
		t.Errorf("cells changed count still printed:\n%s", s)
	}
}

// A changed night names the changed cells, their before and after, and uses
// pp for the change, as the md report does.
func TestScoreSlackChanged(t *testing.T) {
	current := report.Run{Name: "new", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 8, 2),
		mkSlackCell("pynfs/reboot/badger/0", 5, 0),
		mkSlackCell("pynfs/badger/1", 4, 0),
	}}
	previous := report.Run{Name: "old", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 10, 0),
		mkSlackCell("pynfs/badger/1", 4, 0),
	}}
	r := Score([]report.Run{current}, []report.Run{previous})
	var b bytes.Buffer
	if err := r.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	if !strings.Contains(s, "pjdfstest/badger/3") || !strings.Contains(s, "80.0%") {
		t.Errorf("changed cell not named with its figure:\n%s", s)
	}
	if !strings.Contains(s, "-20.0 pp") || strings.Contains(s, "-20.0%") {
		t.Errorf("change not rendered in pp:\n%s", s)
	}
	if title := r.slackTitle(); !strings.Contains(title, " pp") {
		t.Errorf("title not rendered in pp: %q", title)
	}
	doc := renderThread(t, r)
	found := false
	for _, bl := range doc.Blocks {
		for _, row := range bl.Rows {
			if len(row) >= 4 && row[0].Text == "pjdfstest/badger/3" {
				found = true
				if !strings.Contains(row[3].Text, "-20.0 pp") {
					t.Errorf("table change %q, want pp", row[3].Text)
				}
			}
		}
	}
	if !found {
		t.Errorf("changed cell row missing from thread table: %+v", doc.Blocks)
	}
	var md bytes.Buffer
	if err := r.Write(&md, "md"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md.String(), "-20.0 pp") {
		t.Errorf("md trend differs from slack:\n%s", md.String())
	}
	if !strings.Contains(s, "pynfs/reboot/badger/0") || !strings.Contains(s, "new") {
		t.Errorf("new cell not named:\n%s", s)
	}
	if strings.Contains(s, "pynfs/badger/1:") {
		t.Errorf("unchanged cell listed:\n%s", s)
	}
	if strings.Contains(s, "cells changed:") {
		t.Errorf("cells changed count still printed:\n%s", s)
	}
}

type slackThreadDoc struct {
	Title  string `json:"title"`
	Text   string `json:"text"`
	Link   string `json:"link"`
	Blocks []struct {
		Type string `json:"type"`
		Text *struct {
			Text string `json:"text"`
		} `json:"text"`
		Elements []struct {
			Text string `json:"text"`
		} `json:"elements"`
		Rows [][]struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"rows"`
	} `json:"blocks"`
}

func renderThread(t *testing.T, r Report) slackThreadDoc {
	t.Helper()
	var b bytes.Buffer
	if err := r.Write(&b, "slack-thread"); err != nil {
		t.Fatal(err)
	}
	var doc slackThreadDoc
	if err := json.Unmarshal(b.Bytes(), &doc); err != nil {
		t.Fatalf("slack-thread is not JSON: %v\n%s", err, b.String())
	}
	return doc
}

// The thread's parent is one recap line with the overall and per-protocol
// figures, and its reply is a table with one row per headline.
func TestScoreSlackThread(t *testing.T) {
	current := report.Run{Name: "new", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 8, 2),
		mkSlackCell("pynfs/reboot/badger/0", 5, 0),
		mkSlackCell("wpts/badger-s3/1", 4, 0),
	}}
	previous := report.Run{Name: "old", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 10, 0),
		mkSlackCell("wpts/badger-s3/1", 4, 0),
	}}
	r := Score([]report.Run{current}, []report.Run{previous})
	r.Link = "https://github.com/o/r/actions/runs/1/attempts/1"
	doc := renderThread(t, r)

	if !strings.Contains(doc.Title, "overall") || !strings.Contains(doc.Title, "NFS") || !strings.Contains(doc.Title, "SMB") {
		t.Errorf("title lacks the recap: %q", doc.Title)
	}
	if strings.Contains(doc.Title, "\n") {
		t.Errorf("title is not one line: %q", doc.Title)
	}
	if doc.Link != r.Link {
		t.Errorf("link %q, want %q", doc.Link, r.Link)
	}
	if doc.Text == "" {
		t.Error("thread has no text fallback")
	}
	var table [][]struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	for _, bl := range doc.Blocks {
		if bl.Type == "table" && len(bl.Rows) > 0 {
			table = bl.Rows
			break
		}
	}
	if len(table) < 3 {
		t.Fatalf("summary table has %d rows, want header + overall + protocols: %+v", len(table), doc.Blocks)
	}
	seen := map[string]bool{}
	for _, row := range table {
		if len(row) > 0 {
			seen[row[0].Text] = true
		}
	}
	for _, want := range []string{"Overall", "NFS", "SMB"} {
		if !seen[want] {
			t.Errorf("summary table lacks %q: %+v", want, seen)
		}
	}
	if !strings.Contains(doc.Text, "full report") {
		t.Errorf("text fallback lacks the link: %q", doc.Text)
	}
}

// The recap title names a no-change night, a first run and a skipped-only
// protocol without inventing a figure.
func TestScoreSlackThreadTitle(t *testing.T) {
	cell := mkSlackCell("pjdfstest/badger/3", 9, 1)
	prev := report.Run{Name: "old", Cells: []report.Cell{cell}}
	now := report.Run{Name: "new", Cells: []report.Cell{cell}}
	if title := Score([]report.Run{now}, []report.Run{prev}).slackTitle(); !strings.Contains(title, "overall (no change)") || !strings.Contains(title, "NFS 90.0% (no change)") {
		t.Errorf("no-change title: %q", title)
	}
	if title := Score([]report.Run{now}, nil).slackTitle(); !strings.Contains(title, "first run") {
		t.Errorf("first-run title: %q", title)
	}
	skip := report.Run{Name: "new", Cells: []report.Cell{{Name: "pynfs/badger/0", Result: report.Passed, Tests: []report.Test{
		testResult("s", report.Skipped, report.Skipped, report.ExpectedSkip),
	}}}}
	if title := Score([]report.Run{skip}, nil).slackTitle(); !strings.Contains(title, "NFS — ") {
		t.Errorf("skipped-only title: %q", title)
	}
	drop := report.Run{Name: "new", Cells: []report.Cell{mkSlackCell("pjdfstest/badger/3", 8, 2)}}
	if title := Score([]report.Run{drop}, []report.Run{prev}).slackTitle(); !strings.HasPrefix(title, ":x: ") {
		t.Errorf("regressed title: %q", title)
	}
	// A compared line that falls to no counted test says so, not "first run".
	counted := report.Run{Name: "old", Cells: []report.Cell{mkSlackCell("pynfs/badger/0", 9, 1)}}
	skips := report.Run{Name: "new", Cells: []report.Cell{{
		Name: "pynfs/badger/0", Result: report.Passed, Tests: []report.Test{
			testResult("s", report.Skipped, report.Skipped, report.ExpectedSkip),
		},
	}}}
	r := Score([]report.Run{skips}, []report.Run{counted})
	if title := r.slackTitle(); !strings.Contains(title, "NFS — (no counted test)") || strings.Contains(title, "first run") {
		t.Errorf("no-counted-test title: %q", title)
	}
	doc := renderThread(t, r)
	if table := doc.Blocks; len(table) == 0 {
		t.Fatal("no blocks")
	} else {
		found := false
		for _, bl := range table {
			for _, row := range bl.Rows {
				if len(row) >= 4 && row[0].Text == "NFS" {
					found = true
					if row[3].Text != "no counted test" {
						t.Errorf("NFS change cell %q, want no counted test", row[3].Text)
					}
				}
			}
		}
		if !found {
			t.Errorf("no NFS row in thread table: %+v", table)
		}
	}
	// A previous night with only expected skips says so too.
	onlySkips := report.Run{Name: "old", Cells: []report.Cell{{
		Name: "pynfs/badger/0", Result: report.Passed, Tests: []report.Test{
			testResult("s", report.Skipped, report.Skipped, report.ExpectedSkip),
		},
	}}}
	if title := Score([]report.Run{now}, []report.Run{onlySkips}).slackTitle(); !strings.Contains(title, "none counted before") {
		t.Errorf("previous skip-only title: %q", title)
	}
	// A new compared line with no counted test says so, not "first run".
	newSkips := report.Run{Name: "new", Cells: []report.Cell{
		cell,
		{Name: "wpts/badger-s3/1", Result: report.Passed, Tests: []report.Test{
			testResult("s", report.Skipped, report.Skipped, report.ExpectedSkip),
		}},
	}}
	r = Score([]report.Run{newSkips}, []report.Run{prev})
	if title := r.slackTitle(); !strings.Contains(title, "SMB — (no counted test)") || strings.Contains(title, "first run") {
		t.Errorf("new zero-test title: %q", title)
	}
	doc = renderThread(t, r)
	smbFound := false
	for _, bl := range doc.Blocks {
		for _, row := range bl.Rows {
			if len(row) >= 4 && row[0].Text == "SMB" {
				smbFound = true
				if row[3].Text != "no counted test" {
					t.Errorf("SMB change cell %q, want no counted test", row[3].Text)
				}
			}
		}
	}
	if !smbFound {
		t.Errorf("no SMB row in thread table: %+v", doc.Blocks)
	}
}

// Without a link the thread has no link field and no full-report line.
func TestScoreSlackThreadNoLink(t *testing.T) {
	r := Score([]report.Run{{Name: "new", Cells: []report.Cell{mkSlackCell("pjdfstest/badger/3", 9, 1)}}}, nil)
	doc := renderThread(t, r)
	if doc.Link != "" || strings.Contains(doc.Text, "full report: <") {
		t.Errorf("link without --link: %q, %q", doc.Link, doc.Text)
	}
}

// A run with nothing counted still yields a valid thread whose title says so.
func TestScoreSlackThreadNothing(t *testing.T) {
	r := Score([]report.Run{{Name: "r", Cells: []report.Cell{{Name: "unit", Result: report.Passed}}}}, nil)
	doc := renderThread(t, r)
	if !strings.Contains(doc.Title, "no conformance cell ran") || !strings.Contains(doc.Text, "no conformance cell ran") {
		t.Errorf("nothing: %q, %q", doc.Title, doc.Text)
	}
}

// An over-long Slack message keeps whole lines, says how many it dropped and
// never cuts the link.
func TestScoreSlackTruncated(t *testing.T) {
	var now, before []report.Cell
	for i := 0; i < 800; i++ {
		name := fmt.Sprintf("pynfs/reboot/badger/%03d%s", i, strings.Repeat("x", 60))
		now = append(now, mkSlackCell(name, 1, 0))
		c := mkSlackCell(name, 0, 1)
		before = append(before, c)
	}
	r := Score([]report.Run{{Name: "new", Cells: now}}, []report.Run{{Name: "old", Cells: before}})
	link := "https://github.com/cubbit/dittofs/actions/runs/1/attempts/1"
	r.Link = link
	var b bytes.Buffer
	if err := r.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	if len(s) > slackLimit {
		t.Errorf("slack is %d bytes, over the limit", len(s))
	}
	if !strings.Contains(s, "more lines in the full report") || !strings.Contains(s, "<"+link+"|Actions run summary>") {
		t.Errorf("truncation path: %q", s[max(0, len(s)-200):])
	}
	if !strings.HasSuffix(s, "|Actions run summary>\n") {
		t.Errorf("link is not the last line: %q", s[max(0, len(s)-100):])
	}
}

// A changed night still sends one table: Slack allows one block per message.
func TestScoreSlackThreadOneTable(t *testing.T) {
	current := report.Run{Name: "new", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 8, 2),
		mkSlackCell("pynfs/reboot/badger/0", 5, 0),
	}}
	previous := report.Run{Name: "old", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 10, 0),
	}}
	doc := renderThread(t, Score([]report.Run{current}, []report.Run{previous}))
	tables := 0
	var rows [][]struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	for _, bl := range doc.Blocks {
		if bl.Type == "table" {
			tables++
			rows = bl.Rows
		}
	}
	if tables != 1 {
		t.Fatalf("changed night has %d tables, want 1", tables)
	}
	seen := map[string]bool{}
	change := ""
	for _, row := range rows {
		if len(row) > 0 {
			seen[row[0].Text] = true
			if row[0].Text == "pjdfstest/badger/3" && len(row) > 3 {
				change = row[3].Text
			}
		}
	}
	if !seen["pjdfstest/badger/3"] || !seen["pynfs/reboot/badger/0"] {
		t.Errorf("changed cells missing from the one table: %+v", seen)
	}
	if !strings.Contains(change, "passed") {
		t.Errorf("moved cell lacks its passed delta: %q", change)
	}
}

// A table with more rows than Slack allows is capped, with a note to the report.
func TestScoreSlackThreadTableCap(t *testing.T) {
	var now, before []report.Cell
	for i := 0; i < 200; i++ {
		name := fmt.Sprintf("pynfs/reboot/badger/%03d", i)
		now = append(now, mkSlackCell(name, 1, 0))
		before = append(before, mkSlackCell(name, 0, 1))
	}
	doc := renderThread(t, Score([]report.Run{{Name: "new", Cells: now}}, []report.Run{{Name: "old", Cells: before}}))
	for _, bl := range doc.Blocks {
		if bl.Type != "table" {
			continue
		}
		if len(bl.Rows) > 100 {
			t.Errorf("table has %d rows, want at most 100", len(bl.Rows))
		}
		for ri, row := range bl.Rows {
			for ci, cell := range row {
				if cell.Text == "" {
					t.Errorf("row %d cell %d has empty text: %+v", ri, ci, row)
				}
			}
		}
		last := bl.Rows[len(bl.Rows)-1]
		if len(last) == 0 || !strings.Contains(last[0].Text, "more in the full report") {
			t.Errorf("capped table lacks the note: %+v", bl.Rows[len(bl.Rows)-1])
		}
	}
}

// Two cells that change in opposite directions leave the suite's total the
// same; the suite and both cells must still be named.
func TestScoreSlackCancellingCells(t *testing.T) {
	previous := report.Run{Name: "old", Cells: []report.Cell{
		mkSlackCell("pynfs/badger/0", 5, 0),
		mkSlackCell("pynfs/memory/0", 4, 1),
	}}
	current := report.Run{Name: "new", Cells: []report.Cell{
		mkSlackCell("pynfs/badger/0", 4, 1),
		mkSlackCell("pynfs/memory/0", 5, 0),
	}}
	var b bytes.Buffer
	if err := Score([]report.Run{current}, []report.Run{previous}).Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	if !strings.Contains(s, "pynfs/badger/0") || !strings.Contains(s, "pynfs/memory/0") {
		t.Errorf("cancelling cells not named:\n%s", s)
	}
	if !strings.Contains(s, "breakdown: 1 changed") {
		t.Errorf("changed suite not counted:\n%s", s)
	}
}

// A planned cell that no run wrote is "not run" once, not also a gone line.
func TestScoreSlackPlannedNotRunOnce(t *testing.T) {
	prev := report.Run{Name: "old", Cells: []report.Cell{mkSlackCell("pynfs/badger/0", 1, 0)}}
	r := ScorePlanned(nil, []report.Run{prev}, []string{"pynfs/badger/0"})
	var b bytes.Buffer
	if err := r.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	if !strings.Contains(s, "pynfs/badger/0: not run") || strings.Contains(s, "gone: pynfs/badger/0") {
		t.Errorf("planned cell not listed as not run only:\n%s", s)
	}
}

// Folding equal percentages keeps per-protocol lines when a protocol has its
// own drop marker.
func TestScoreSlackFoldKeepsProtocolMarker(t *testing.T) {
	current := report.Run{Name: "new", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 9, 1),
		mkSlackCell("wpts/badger-s3/1", 9, 1),
		mkSlackCell("wpts/badger-s3/2", 9, 1),
	}}
	previous := report.Run{Name: "old", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 10, 0),
		mkSlackCell("wpts/badger-s3/1", 10, 0),
	}}
	r := Score([]report.Run{current}, []report.Run{previous})
	var b bytes.Buffer
	if err := r.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	if !strings.Contains(s, ":x: NFS conformance") {
		t.Errorf("NFS drop marker missing:\n%s", s)
	}
	if !strings.Contains(s, "SMB conformance:") || strings.Contains(s, ":x: SMB") {
		t.Errorf("SMB line missing or wrongly marked:\n%s", s)
	}
	if strings.Contains(s, ":x: Conformance") {
		t.Errorf("overall line wrongly marked:\n%s", s)
	}
	if !strings.HasPrefix(r.slackTitle(), ":x: ") {
		t.Errorf("title not marked: %q", r.slackTitle())
	}
	doc := renderThread(t, r)
	seen := map[string]bool{}
	for _, bl := range doc.Blocks {
		for _, row := range bl.Rows {
			if len(row) > 0 {
				seen[row[0].Text] = true
			}
		}
	}
	for _, want := range []string{"Overall", "NFS", "SMB"} {
		if !seen[want] {
			t.Errorf("folded table lacks %q: %+v", want, seen)
		}
	}
}

// An unchanged cell with only expected skips is quiet; a planned not-run cell
// is still listed once.
func TestScoreSlackSkipOnlyCellQuiet(t *testing.T) {
	skipCell := report.Cell{Name: "pynfs/badger/1", Result: report.Passed, Tests: []report.Test{
		testResult("s", report.Skipped, report.Skipped, report.ExpectedSkip),
	}}
	current := report.Run{Name: "new", Cells: []report.Cell{
		skipCell,
		mkSlackCell("pjdfstest/badger/3", 9, 1),
	}}
	previous := report.Run{Name: "old", Cells: []report.Cell{
		skipCell,
		mkSlackCell("pjdfstest/badger/3", 9, 1),
	}}
	r := ScorePlanned([]report.Run{current}, []report.Run{previous}, []string{"pynfs/badger/2"})
	var b bytes.Buffer
	if err := r.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	if strings.Contains(s, "pynfs/badger/1:") {
		t.Errorf("unchanged skip-only cell listed:\n%s", s)
	}
	if !strings.Contains(s, "pynfs/badger/2: not run") {
		t.Errorf("planned not-run cell missing:\n%s", s)
	}
	doc := renderThread(t, r)
	var notes strings.Builder
	for _, bl := range doc.Blocks {
		if bl.Text != nil {
			notes.WriteString(bl.Text.Text)
			notes.WriteByte('\n')
		}
		for _, el := range bl.Elements {
			notes.WriteString(el.Text)
			notes.WriteByte('\n')
		}
	}
	if strings.Contains(notes.String(), "pynfs/badger/1:") {
		t.Errorf("unchanged skip-only cell in thread notes:\n%s", notes.String())
	}
	if !strings.Contains(notes.String(), "pynfs/badger/2: not run") {
		t.Errorf("planned not-run cell missing from thread notes:\n%s", notes.String())
	}
}

// A one-protocol night prints one headline, not the overall line twice.
func TestScoreSlackOneHeadline(t *testing.T) {
	r := Score([]report.Run{{Name: "new", Cells: []report.Cell{mkSlackCell("pjdfstest/badger/3", 9, 1)}}},
		[]report.Run{{Name: "old", Cells: []report.Cell{mkSlackCell("pjdfstest/badger/3", 9, 1)}}})
	var b bytes.Buffer
	if err := r.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	if !strings.Contains(s, "NFS conformance:") || strings.Contains(s, "\nConformance:") {
		t.Errorf("one headline not merged:\n%s", s)
	}
	// Two protocols with the same figure collapse to the overall headline.
	r = Score([]report.Run{{Name: "new", Cells: []report.Cell{
		mkSlackCell("pjdfstest/badger/3", 5, 0),
		mkSlackCell("wpts/badger-s3/1", 5, 0),
	}}}, nil)
	b.Reset()
	if err := r.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	s = b.String()
	if !strings.HasPrefix(s, "Conformance:") || strings.Contains(s, "NFS conformance:") || strings.Contains(s, "SMB conformance:") {
		t.Errorf("equal protocols did not collapse:\n%s", s)
	}
}

// fitSlack's last-resort cut keeps UTF-8 valid and never drops the link.
func TestFitSlackEdge(t *testing.T) {
	if s := fitSlack(strings.Repeat("é", 60), "", 21); !utf8.ValidString(s) {
		t.Errorf("cut splits a rune: %q", s)
	}
	link := "full report: <https://x|Actions run summary>"
	if s := fitSlack(strings.Repeat("a", 300), link, 200); !strings.Contains(s, link) {
		t.Errorf("cut drops the link: %q", s)
	}
	body := strings.Repeat("a", 10)
	if s := fitSlack(body, "", len(body)+1); len(s) != len(body)+1 {
		t.Errorf("exact boundary is %d bytes, want %d", len(s), len(body)+1)
	}
	long := strings.Repeat("a", 500) + "\nsecond line"
	for limit := len(link) + 1; limit <= len(link)+slackFitMargin+50; limit++ {
		out := fitSlack(long, link, limit)
		if len(out) > limit {
			t.Errorf("fitSlack(limit=%d) is %d bytes, over the limit", limit, len(out))
		}
		if !strings.Contains(out, link) {
			t.Errorf("fitSlack(limit=%d) drops the link: %q", limit, out)
		}
	}
}

// Slack markup in a cell name is escaped, and the link's markup is not.
func TestScoreSlackEscapes(t *testing.T) {
	r := Score([]report.Run{{Name: "new", Cells: []report.Cell{mkSlackCell("pjdfstest/badger/3&<x>", 1, 0)}}}, nil)
	r.Link = "https://x/a?b=1&c=2"
	var b bytes.Buffer
	if err := r.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	if !strings.Contains(s, "&amp;&lt;x&gt;") {
		t.Errorf("cell not escaped:\n%s", s)
	}
	if !strings.Contains(s, "<https://x/a?b=1&amp;c=2|Actions run summary>") {
		t.Errorf("link escaped wrong:\n%s", s)
	}
}
