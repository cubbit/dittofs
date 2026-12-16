package history

import (
	"encoding/json"
	"os"
	"testing"
	"time"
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
