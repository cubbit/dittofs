package quality

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/report"
)

// Results as dt grades them: a pass, a failure that failed its retry too, a
// pass on the retry, a known failure, a quarantined test failing and passing,
// an expected skip, an unexpected pass, a crash dt graded new, and a test
// whose output stopped before its result.
var (
	pass        = report.Test{Name: "TestPass", Status: report.Passed}
	failed      = report.Test{Name: "TestFail", Status: report.Failed, Grade: report.New, Retries: 1}
	flaky       = report.Test{Name: "TestFlaky", Status: report.Passed, Retries: 1, Flaky: true}
	known       = report.Test{Name: "TestKnown", Status: report.Skipped, RawStatus: report.Failed, Grade: report.Known}
	quarantined = report.Test{Name: "TestQ", Status: report.Skipped, RawStatus: report.Failed, Grade: report.Quarantined}
	qPassed     = report.Test{Name: "TestQ", Status: report.Passed, Grade: report.Quarantined}
	skipped     = report.Test{Name: "TestSkip", Status: report.Skipped, Grade: report.ExpectedSkip}
	unexpected  = report.Test{Name: "TestFixed", Status: report.Failed, RawStatus: report.Passed, Grade: report.UnexpectedPass}
	crashed     = report.Test{Name: "TestCrash", Status: report.Other, Grade: report.New}
	incomplete  = report.Test{Name: "TestCut", Status: report.Other, Grade: report.Incomplete}
)

func cell(name, result string, tests ...report.Test) report.Cell {
	return report.Cell{Name: name, Result: result, Tests: tests}
}

// A result is a test that ran and that no known entry expects to fail; of
// those, a new failure failed, and a pass on the retry or a quarantined
// test's failure was flaky. A cell skipped for needs didn't run.
func TestFlakesAdd(t *testing.T) {
	for _, c := range []struct {
		name string
		runs []report.Run
		want Flakes
	}{
		{"no run", nil, Flakes{}},
		{"every grade", []report.Run{{Cells: []report.Cell{
			cell("unit", report.Failed, pass, failed, flaky, known, quarantined, qPassed, skipped, unexpected, crashed, incomplete),
		}}}, Flakes{Results: 7, Failed: 2, Flaky: 2}},
		{"one nightly's jobs, a cell skipped for needs", []report.Run{
			{Cells: []report.Cell{cell("unit", report.Passed, pass, flaky)}},
			{Cells: []report.Cell{cell("integration", report.Passed, pass, pass)}},
			{Cells: []report.Cell{cell("e2e", report.Skipped, failed, flaky)}},
		}, Flakes{Results: 4, Flaky: 1}},
		{"two nightlies", []report.Run{
			{Cells: []report.Cell{cell("unit", report.Failed, pass, failed)}},
			{Cells: []report.Cell{cell("unit", report.Passed, pass, quarantined)}},
		}, Flakes{Results: 4, Failed: 1, Flaky: 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got Flakes
			for _, r := range c.runs {
				got.Add(r)
			}
			if got != c.want {
				t.Errorf("Add = %+v, want %+v", got, c.want)
			}
		})
	}
	if got := (Flakes{Results: 400, Failed: 1, Flaky: 3}).Rate(); got != 0.01 {
		t.Errorf("Rate of 4 in 400 = %v, want 0.01", got)
	}
	if got := (Flakes{}).Rate(); got != 0 {
		t.Errorf("Rate with no result = %v, want 0", got)
	}
}

// artifact is a job's artifact as tests.yml uploads it: its run's directory,
// with the summary.json dt wrote there.
func artifact(t *testing.T, cells ...report.Cell) []byte {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "20261212T221300Z-aaaaaaaa")
	if err := (report.Run{Name: filepath.Base(dir), Cells: cells}).Write(dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	w, err := z.Create(filepath.Base(dir) + "/summary.json")
	if err == nil {
		_, err = w.Write(data)
	}
	if err == nil {
		err = z.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Nightly counts the results of the week's nightly runs as history reads
// them: their blocking cells' first attempts. It says how many runs it read
// and how many of their artifacts it couldn't, and a week with no result is
// not read rather than a rate of 0.
func TestNightly(t *testing.T) {
	downloads := map[string][]byte{
		"11": artifact(t, cell("unit", report.Failed, pass, failed, flaky)),
		"12": artifact(t, cell("pynfs/badger/0", report.Passed, pass, pass, quarantined)),
		"13": artifact(t, cell("unit", report.Failed, failed, failed)), // a re-run's, not read
		"14": artifact(t, cell("smb", report.Failed, failed)),          // a non-blocking cell's, not read
		"21": artifact(t, cell("unit", report.Passed, pass)),
	}
	artifacts := map[string][]map[string]any{
		"1": {
			{"name": "dt-run-unit-1", "archive_download_url": "/download/11"},
			{"name": "dt-run-pynfs-badger-0-1", "archive_download_url": "/download/12"},
			{"name": "dt-run-unit-2", "archive_download_url": "/download/13"},
			{"name": "dt-non-blocking-smb-1", "archive_download_url": "/download/14"},
			{"name": "dt-run-e2e-1", "expired": true, "archive_download_url": "/download/15"},
			{"name": "dt-run-fuzz-1", "archive_download_url": "/download/16"},
		},
		"2": {{"name": "dt-run-unit-1", "archive_download_url": "/download/21"}},
	}
	runs := []map[string]any{
		{"id": 2, "event": "schedule", "status": "completed", "conclusion": "success", "head_sha": strings.Repeat("b", 40), "created_at": "2026-12-13T22:13:00Z"},
		{"id": 1, "event": "schedule", "status": "completed", "conclusion": "failure", "head_sha": strings.Repeat("a", 40), "created_at": "2026-12-12T22:13:00Z"},
	}
	// decision: this server answers canned JSON in GitHub's place, as
	// history's own tests do, so the test proves what Nightly asks for and
	// does with those answers, not that GitHub answers so.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any
		switch p := strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/"); {
		case p == "workflows/tests.yml/runs":
			listed := runs
			if r.URL.Query().Get("created") != "2026-12-12T04:37:00Z..2026-12-19T04:37:00Z" {
				listed = nil
			}
			body = map[string]any{"total_count": len(listed), "workflow_runs": listed}
		case strings.HasSuffix(p, "/artifacts"):
			all := artifacts[strings.TrimSuffix(strings.TrimPrefix(p, "runs/"), "/artifacts")]
			body = map[string]any{"total_count": len(all), "artifacts": all}
		case strings.HasPrefix(r.URL.Path, "/download/") && downloads[strings.TrimPrefix(r.URL.Path, "/download/")] != nil:
			_, _ = w.Write(downloads[strings.TrimPrefix(r.URL.Path, "/download/")])
			return
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	for _, list := range artifacts {
		for _, a := range list {
			a["archive_download_url"] = srv.URL + a["archive_download_url"].(string)
		}
	}
	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	t.Setenv("GITHUB_TOKEN", "tok")

	this, last := Weeks(at(t, "2026-12-19T04:37:00Z"))
	var warned bytes.Buffer
	got, err := Nightly(context.Background(), "develop", this, &warned)
	want := Flakes{Runs: 2, Skipped: 2, Results: 7, Failed: 1, Flaky: 2}
	if err != nil || got != want {
		t.Errorf("Nightly = %+v, %v; want %+v", got, err, want)
	}
	if n := strings.Count(warned.String(), "skipped the artifact"); n != 2 {
		t.Errorf("warned of %d skipped artifacts, want the expired one and the one gone:\n%s", n, &warned)
	}

	got, err = Nightly(context.Background(), "develop", last, io.Discard)
	if err == nil || err.Error() != "no test result in 0 nightly runs" {
		t.Errorf("Nightly of a week with no run = %+v, %v; want no test result in 0 nightly runs", got, err)
	}
}
