package history

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/test/harness/report"
)

// Between keeps, of a listed page, the runs of the event asked for, or of
// every event but a pull request's for "", that were not cancelled and started
// in the window: at its start or after, and before its end. testdata/runs.json
// is the list's answer for develop from 9 Dec 20:00 to 10 Dec 23:00 UTC 2026,
// trimmed to the fields read: 2 nightly runs, at 22:18:18 and 22:19:57, and 24
// runs after a push, 7 of them cancelled.
func TestBetween(t *testing.T) {
	data, err := os.ReadFile("testdata/runs.json")
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Runs []workflowRun `json:"workflow_runs"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		name, event, since, until string
		want                      []int64
		count                     int // when want lists no IDs
	}{
		{"the nightlies of the whole page", "schedule", "2026-12-09T20:00:00Z", "2026-12-10T23:00:00Z", []int64{48661207580, 48418742703}, 0},
		{"a run at the start is in, one at the end out", "schedule", "2026-12-09T22:18:18Z", "2026-12-10T22:19:57Z", []int64{48418742703}, 0},
		{"a window with no nightly", "schedule", "2026-12-10T00:00:00Z", "2026-12-10T12:00:00Z", nil, 0},
		{"every event but a pull request's, none cancelled", "", "2026-12-09T20:00:00Z", "2026-12-10T23:00:00Z", nil, 19},
		{"the runs after a push, none cancelled", "push", "2026-12-09T20:00:00Z", "2026-12-10T23:00:00Z", nil, 17},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := between(page.Runs, c.event, at(c.since), at(c.until))
			if c.want == nil && c.count > 0 {
				if len(got) != c.count {
					t.Fatalf("between kept %d runs, want %d", len(got), c.count)
				}
				for _, r := range got {
					if r.Conclusion == "cancelled" || r.Event == "pull_request" {
						t.Errorf("between kept run %d, %s and %s", r.ID, r.Event, r.Conclusion)
					}
				}
				return
			}
			var ids []int64
			for _, r := range got {
				ids = append(ids, r.ID)
			}
			if len(ids) != len(c.want) {
				t.Fatalf("between kept %v, want %v", ids, c.want)
			}
			for i := range ids {
				if ids[i] != c.want[i] {
					t.Fatalf("between kept %v, want %v", ids, c.want)
				}
			}
		})
	}
}

// Between asks the list for the branch, the event and the window it was
// given, one page after another until it has listed every run the list
// holds, and reads each run it keeps; a window holding more runs than the
// list gives is an error, not a week read in part.
func TestBetweenPages(t *testing.T) {
	run := func(id int) map[string]any {
		return map[string]any{"id": id, "event": "schedule", "status": "completed", "conclusion": "success",
			"head_sha": strings.Repeat("a", 40), "created_at": fmt.Sprintf("2026-12-10T%02d:%02d:00Z", id/60, id%60)}
	}
	var total int
	var queries []string
	pages := func(page int) []map[string]any {
		var runs []map[string]any
		for id := (page-1)*runsPerPage + 1; id <= min(page*runsPerPage, total); id++ {
			runs = append(runs, run(id))
		}
		return runs
	}
	// decision: this server answers canned JSON in GitHub's place, as TestCI's
	// does, so the test proves what Between asks for, not that GitHub answers
	// so.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any
		switch p := strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/"); {
		case p == "workflows/tests.yml/runs":
			queries = append(queries, r.URL.RawQuery)
			var page int
			_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
			body = map[string]any{"total_count": total, "workflow_runs": pages(page)}
		case strings.HasSuffix(p, "/artifacts"):
			body = map[string]any{"total_count": 0, "artifacts": []any{}}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	t.Setenv("GITHUB_TOKEN", "tok")
	since, until := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	const first = "branch=feat%2Fx&status=completed&per_page=100&created=2026-12-10T00%3A00%3A00Z..2026-12-11T00%3A00%3A00Z&event=schedule&page=1"

	for _, c := range []struct {
		total, pages int
	}{
		{0, 1},
		{runsPerPage, 1},
		{runsPerPage + 1, 2},
		{2*runsPerPage + 50, 3},
	} {
		total, queries = c.total, nil
		var each int
		read, err := Between(context.Background(), "feat/x", "schedule", since, until, func(report.Run) { each++ }, io.Discard)
		if err != nil || read != (Read{Runs: c.total}) || len(queries) != c.pages || queries[0] != first {
			t.Errorf("%d runs: %+v, %v, %d pages listed, first %q; want %d runs read in %d pages, first %q", c.total, read, err, len(queries), queries[0], c.total, c.pages, first)
		}
		if each != 0 {
			t.Errorf("%d runs: %d job runs given, with no artifact", c.total, each)
		}
	}

	total, queries = maxListed+1, nil
	if read, err := Between(context.Background(), "feat/x", "schedule", since, until, func(report.Run) {}, io.Discard); err == nil || !strings.Contains(err.Error(), "1001 runs") {
		t.Errorf("a window of %d runs: %+v, %v; want an error naming them", maxListed+1, read, err)
	}
}
