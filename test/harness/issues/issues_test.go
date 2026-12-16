package issues

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/test/harness/report"
)

// tracker answers the calls Post makes as GitHub's REST API does: it lists
// issues by label and state a page at a time, creates, edits the fields a
// request gives and comments, and refuses a request without the token, a write
// with a token that can only read, a body or a title longer than GitHub allows,
// and a comment on a locked issue.
//
// decision: it answers as this package reads GitHub's API, and nothing checks
// it against GitHub, so a field or a limit GitHub answers otherwise goes unseen
// until a real post: try a call it learns against a real repository once.
type tracker struct {
	issues   []*tracked // issue N is issues[N-1]
	comments map[int][]string
	requests int
	outage   int // how many requests to come it answers 502 Bad Gateway
}

type tracked struct {
	issue
	labels []string
	locked bool
}

// listed is is as the API gives it, with its labels.
func (is *tracked) listed() issue {
	out := is.issue
	out.Labels = nil
	for _, l := range is.labels {
		out.Labels = append(out.Labels, struct{ Name string }{l})
	}
	return out
}

func newTracker(t *testing.T) (*tracker, Client) {
	g := &tracker{comments: map[int][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.requests++
		if g.outage > 0 {
			g.outage--
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return
		}
		switch auth := r.Header.Get("Authorization"); {
		case auth == "Bearer read-only" && r.Method != http.MethodGet:
			http.Error(w, "Resource not accessible by integration", http.StatusForbidden)
			return
		case auth != "Bearer tok" && auth != "Bearer read-only":
			http.Error(w, "Bad credentials", http.StatusUnauthorized)
			return
		}
		var in struct {
			Title, Body, State string
			Labels             []string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if len(in.Body) > 65536 || len([]rune(in.Title)) > 256 {
			http.Error(w, "body or title is too long", http.StatusUnprocessableEntity)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues")
		n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/comments"))
		if n > 0 && g.issues[n-1].locked && strings.HasSuffix(path, "/comments") {
			http.Error(w, "Issue is locked", http.StatusForbidden)
			return
		}
		var out any
		switch {
		case r.Method == http.MethodGet && path == "":
			q := r.URL.Query()
			page, _ := strconv.Atoi(q.Get("page"))
			per, _ := strconv.Atoi(q.Get("per_page"))
			all := []issue{}
			for _, is := range g.issues {
				if slices.Contains(is.labels, q.Get("labels")) && (q.Get("state") == "all" || q.Get("state") == is.State) {
					all = append(all, is.listed())
				}
			}
			out = all[min(max(page-1, 0)*per, len(all)):min(max(page, 1)*per, len(all))]
		case r.Method == http.MethodPost && path == "":
			g.issues = append(g.issues, &tracked{issue{Number: len(g.issues) + 1, Title: in.Title, Body: in.Body, State: "open"}, in.Labels, false})
			out = g.issues[len(g.issues)-1].listed()
		case r.Method == http.MethodPatch && n > 0:
			is := g.issues[n-1]
			is.Body, is.State = cmp.Or(in.Body, is.Body), cmp.Or(in.State, is.State)
			out = is.issue
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/comments"):
			g.comments[n] = append(g.comments[n], in.Body)
			out = map[string]int{"id": len(g.comments[n])}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return g, Client{API: srv.URL, Repo: "o/r", Token: "tok", Log: "https://ci.example/runs/7"}
}

// add puts an issue in the tracker, as someone or something before dt did.
func (g *tracker) add(title, state string) {
	g.issues = append(g.issues, &tracked{issue{Number: len(g.issues) + 1, Title: title, State: state}, []string{label}, false})
}

// titled are the issues titled title.
func (g *tracker) titled(title string) []*tracked {
	var out []*tracked
	for _, is := range g.issues {
		if is.Title == title {
			out = append(out, is)
		}
	}
	return out
}

// run is a run of develop named name, which begins with when it started.
func run(name, tier string, cells ...report.Cell) report.Run {
	start, _ := time.Parse("20060102T150405Z", name[:min(16, len(name))])
	return report.Run{Name: name, Start: start, Commit: name[len(name)-8:], Branch: "develop", Tier: tier, Cells: cells}
}

func newFailure(name, message string) report.Test {
	return report.Test{Name: name, Status: report.Failed, Grade: report.New, Message: message}
}

// The develop-status issue follows develop's failing set, found again by its
// label and title among the earlier alarm's issues, past the API's first page.
// The first post creates it, closed while only a cell not run once is in the
// set. A new failure, an unexpected pass and a cell that failed with no test to
// name open it, while known, quarantined, flaky and expected-skip results never
// appear: the flaky one gets an issue of its own instead. While it stays open,
// a change of the alerting set adds one comment. A run of another tier keeps
// the entries of the cells it doesn't have, a cell that didn't run keeps its
// tests' entries, and a job re-run by hand counts from its last attempt. It
// closes when the set is empty. A cell that didn't run alerts only on its
// second run in a row, remembered while the issue is closed. Closed by hand, it
// drops the entries it held, as one whose cell is gone.
func TestStatusIssue(t *testing.T) {
	g, c := newTracker(t)
	for range 100 {
		g.add("🔴 develop CI is RED", "closed")
	}
	g.add("something a person labelled", "open")
	post := func(runs ...report.Run) *tracked {
		t.Helper()
		if err := c.Post(context.Background(), runs, nil, io.Discard); err != nil {
			t.Fatal(err)
		}
		if found := g.titled(statusTitle); len(found) != 1 {
			t.Fatalf("%d develop-status issues", len(found))
		}
		return g.titled(statusTitle)[0]
	}
	// check checks the issue's state, its comments and that its table has
	// exactly rows.
	check := func(step string, is *tracked, state string, comments int, rows ...string) {
		t.Helper()
		if is.State != state || len(g.comments[is.Number]) != comments || !slices.Equal(is.labels, []string{label}) {
			t.Errorf("%s: %s with %d comments and labels %v, want %s with %d", step, is.State, len(g.comments[is.Number]), is.labels, state, comments)
		}
		if strings.Count(is.Body, "\n| `") != len(rows) {
			t.Errorf("%s: want only %q in\n%s", step, rows, is.Body)
		}
		for _, row := range rows {
			if !strings.Contains(is.Body, row) {
				t.Errorf("%s: no row %q in\n%s", step, row, is.Body)
			}
		}
	}
	green := func(name string) report.Cell { return report.Cell{Name: name, Result: report.Passed} }
	notRun := func(name string) report.Cell {
		return report.Cell{Name: name, Result: report.NotRun, Note: "the bucket refused a write"}
	}

	is := post(run("20261022T090000Z-aaaaaaa0", "merge", notRun("pynfs/badger-s3/0")))
	check("the first post, a cell not run once", is, "closed", 0, "| `pynfs/badger-s3/0` |  | not run | 1 |  |")

	pjdfstest := report.Cell{Name: "pjdfstest/badger-s3/4.1", Result: report.Failed, Tests: []report.Test{
		newFailure("chmod/12.t", "not ok 7"),
		newFailure("chmod/12.t", "not ok 8"),
		{Name: "unlink/14.t", Status: report.Skipped, RawStatus: report.Failed, Grade: report.Known},
		{Name: "rename/09.t", Status: report.Passed, Flaky: true, Retries: 1},
		{Name: "link/00.t", Status: report.Skipped, RawStatus: report.Failed, Grade: "quarantined"},
		{Name: "mkfifo/00.t", Status: report.Skipped, Grade: report.ExpectedSkip},
		{Name: "open/00.t", Status: report.Failed, RawStatus: report.Passed, Grade: report.UnexpectedPass},
	}}
	unit := report.Cell{Name: "unit", Result: report.Failed, Note: "the server exited"}
	is = post(run("20261022T100000Z-aaaaaaa1", "merge", pjdfstest, unit, green("pynfs/badger-s3/0")))
	check("a red merge run", is, "open", 0,
		"| `pjdfstest/badger-s3/4.1` | `chmod/12.t` | new | 1 |  |",
		"| `pjdfstest/badger-s3/4.1` | `open/00.t` | unexpected_pass | 1 |  |",
		"| `unit` |  | failed | 1 |  |")

	nfstest := report.Cell{Name: "nfstest/badger-s3/v3", Result: report.Failed, Tests: []report.Test{newFailure("cache: open", "FAIL")}}
	is = post(run("20261022T220000Z-aaaaaaa2", "nightly", pjdfstest, nfstest))
	check("a nightly run adds a failure", is, "open", 1,
		"| `nfstest/badger-s3/v3` | `cache: open` | new | 1 |  |",
		"| `pjdfstest/badger-s3/4.1` | `chmod/12.t` | new | 2 | #104 |",
		"| `pjdfstest/badger-s3/4.1` | `open/00.t` | unexpected_pass | 2 |  |",
		"| `unit` |  | failed | 1 |  |")
	if comment := g.comments[is.Number][0]; comment != "The failing set changed at aaaaaaa2 (https://ci.example/runs/7):\n\n- now failing: `nfstest/badger-s3/v3` `cache: open`, new\n" {
		t.Errorf("comment:\n%s", comment)
	}

	is = post(run("20261023T100000Z-aaaaaaa3", "merge", green("pjdfstest/badger-s3/4.1"), green("unit"), green("pynfs/badger-s3/0")))
	check("a green merge run, a nightly failure left", is, "open", 2, "| `nfstest/badger-s3/v3` | `cache: open` | new | 1 |  |")
	if comment := g.comments[is.Number][1]; !strings.Contains(comment, "- no longer failing: `pjdfstest/badger-s3/4.1` `chmod/12.t`, new\n") || !strings.Contains(comment, "- no longer failing: `unit`, failed\n") {
		t.Errorf("comment:\n%s", comment)
	}

	is = post(run("20261023T220000Z-aaaaaaa4", "nightly", notRun("nfstest/badger-s3/v3")))
	check("a nightly run where the failing cell didn't run", is, "open", 2,
		"| `nfstest/badger-s3/v3` | `cache: open` | new | 1 |  |",
		"| `nfstest/badger-s3/v3` |  | not run | 1 |  |")
	is = post(run("20261024T220000Z-aaaaaaa5", "nightly", nfstest))
	check("the cell runs again, still failing", is, "open", 2, "| `nfstest/badger-s3/v3` | `cache: open` | new | 2 | #105 |")

	rerun := run("20261025T230000Z-aaaaaaa6-a2", "nightly", green("nfstest/badger-s3/v3"))
	is = post(rerun, run("20261025T220000Z-aaaaaaa6", "nightly", notRun("nfstest/badger-s3/v3")))
	check("a nightly run that passes on its job's re-run", is, "closed", 2)
	if !strings.HasPrefix(is.Body, "develop is green.") {
		t.Errorf("body:\n%s", is.Body)
	}

	is = post(run("20261026T100000Z-aaaaaaa7", "merge", notRun("pynfs/badger-s3/0")))
	check("a cell not run once", is, "closed", 2, "| `pynfs/badger-s3/0` |  | not run | 1 |  |")
	is = post(run("20261026T110000Z-aaaaaaa8", "merge", notRun("pynfs/badger-s3/0")))
	check("a cell not run twice", is, "open", 2, "| `pynfs/badger-s3/0` |  | not run | 2 |  |")

	is.State = "closed"
	is = post(run("20261026T120000Z-aaaaaaa9", "merge", green("pynfs/badger-s3/1")))
	check("closed by hand", is, "closed", 2)
}

// A new failure that fails 2 runs in a row of its cell gets an issue of its
// own, labelled and titled by its cell and test, with its failing line, the
// commit and the log; one with an issue already open gets a comment there
// instead. Either is linked from the develop-status issue and posted once. An
// unexpected pass gets none, and a tier run with more than 10 new failing
// tests posts none.
func TestTestIssues(t *testing.T) {
	g, c := newTracker(t)
	g.add("pjdfstest/badger-s3/4.1 open/00.t fails on develop", "open")
	g.add("pjdfstest/badger-s3/4.1 open/01.t fails on develop", "closed")
	tests := []report.Test{
		newFailure("chmod/12.t", "\n  chmod.t: not ok 7 | mode 0644  \nthe second line"),
		newFailure("open/00.t", "not ok 1"),
		newFailure("open/01.t", "not ok 1"),
		{Name: "rename/00.t", Status: report.Failed, RawStatus: report.Passed, Grade: report.UnexpectedPass},
	}
	for i := range 7 {
		tests = append(tests, newFailure("mkdir/0"+strconv.Itoa(i)+".t", "not ok"))
	}
	tests[len(tests)-1].Message = strings.Repeat("y", 70000) // one line, longer than an issue may be
	cell := report.Cell{Name: "pjdfstest/badger-s3/4.1", Result: report.Failed, Tests: tests}
	post := func(r report.Run) {
		t.Helper()
		if err := c.Post(context.Background(), []report.Run{r}, nil, io.Discard); err != nil {
			t.Fatal(err)
		}
	}

	post(run("20261022T100000Z-bbbbbbb1", "merge", cell))
	if len(g.issues) != 3 || len(g.comments) != 0 {
		t.Fatalf("after one failing run: %d issues, comments %v", len(g.issues), g.comments)
	}
	post(run("20261022T110000Z-bbbbbbb2", "merge", cell))
	chmod := g.titled("pjdfstest/badger-s3/4.1 chmod/12.t fails on develop")
	if len(chmod) != 1 || !slices.Equal(chmod[0].labels, []string{label}) || chmod[0].Body != "`chmod/12.t` in `pjdfstest/badger-s3/4.1` has failed 2 runs in a row on develop.\n\n"+
		"- Commit: bbbbbbb2\n- Log: https://ci.example/runs/7\n\nThe failing line:\n\n    chmod.t: not ok 7 | mode 0644\n" {
		t.Fatalf("chmod/12.t's issue: %+v", chmod)
	}
	if len(g.issues) != 3+1+1+7 || len(g.titled("pjdfstest/badger-s3/4.1 open/01.t fails on develop")) != 2 || len(g.titled("pjdfstest/badger-s3/4.1 rename/00.t fails on develop")) != 0 {
		t.Errorf("%d issues, want one for each new failure without one open", len(g.issues))
	}
	if comments := g.comments[1]; len(comments) != 1 || !strings.Contains(comments[0], "`open/00.t` in `pjdfstest/badger-s3/4.1` has failed 2 runs in a row") {
		t.Errorf("open/00.t's issue's comments: %q", comments)
	}
	status := g.titled(statusTitle)[0]
	for _, row := range []string{"| `chmod/12.t` | new | 2 | #" + strconv.Itoa(chmod[0].Number) + " |", "| `open/00.t` | new | 2 | #1 |"} {
		if !strings.Contains(status.Body, row) {
			t.Errorf("no row %q in\n%s", row, status.Body)
		}
	}

	issues, comments := len(g.issues), len(g.comments[1])
	post(run("20261022T120000Z-bbbbbbb3", "merge", cell))
	if len(g.issues) != issues || len(g.comments[1]) != comments {
		t.Errorf("a third failing run posted again: %d issues, %d comments", len(g.issues), len(g.comments[1]))
	}

	cell.Name, cell.Tests = "unit", append(cell.Tests, newFailure("TestEleventh", "boom"))
	post(run("20261022T130000Z-bbbbbbb4", "merge", cell))
	post(run("20261022T140000Z-bbbbbbb5", "merge", cell))
	if len(g.issues) != issues {
		t.Errorf("11 new failing tests opened %d issues", len(g.issues)-issues)
	}
	post(run("20261022T150000Z-bbbbbbb6", "merge", report.Cell{Name: "pynfs/badger-s3/0", Result: report.Passed}))
	if len(g.issues) != issues {
		t.Errorf("a run without the failing cell opened %d issues", len(g.issues)-issues)
	}
}

// flaky is a result that failed, then passed on a retry.
func flaky(name, message string) report.Test {
	return report.Test{Name: name, Status: report.Passed, Flaky: true, Retries: 1, Message: message}
}

// flakyMark is the comment test's issue keeps after workflow run id posted to
// it, the test's flake in runs runs since 22 Oct.
func flakyMark(test, id string, runs int) string {
	return fmt.Sprintf(`<!-- dt flaky: {"test":%q,"run":%q,"runs":%d,"since":"2026-10-22","seen":"develop retry, https://ci.example/runs/%s"} -->`, test, id, runs, id)
}

// postAs posts runs of develop at merge as workflow run id, whose page is
// https://ci.example/runs/ID.
func postAs(t *testing.T, c Client, id string, runs ...report.Run) {
	t.Helper()
	c.Run, c.Log = id, "https://ci.example/runs/"+id
	if err := c.Post(context.Background(), runs, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
}

// A flaky test, one that failed on develop and passed on its retry, gets an
// issue of its own at once, as the rules for opening one ask: titled by the
// test and what failed, labelled bug and flaky, never develop-red, its fields
// first, then the cell, the commit, the log, the failing line and the test's
// last issue closed. Each later run it flakes in edits the issue's Seen and
// Rate, once however often that run is posted, and keeps what a person wrote,
// after dt's comment too, and the first run's log; nothing comments. A pull
// request labelled flaky is no
// issue of the test's, nor is a failing test's issue someone labelled flaky
// too. It never enters the develop-status issue: a run that is green but for a
// flaky test leaves develop green.
func TestFlakyIssues(t *testing.T) {
	g, c := newTracker(t)
	g.add("flaky: TestA: an old failure", "closed")
	g.issues[0].labels = flakyLabels
	g.add("unit TestA fails on develop", "open")
	g.issues[1].labels = []string{label, flakyLabel}
	g.add("fix: TestA waits on its timer", "open")
	g.issues[2].labels, g.issues[2].PullRequest = flakyLabels, &struct{}{}
	a := flaky("TestA", "\n  a_test.go:12: want 1, got 2  \nthe second line")
	a.Suite = []string{"github.com/o/r/pkg"}
	unit := report.Cell{Name: "unit", Result: report.Passed, Note: "1 flaky: pkg TestA", Tests: []report.Test{
		a, a, // a name with several results
		{Name: "TestB", Suite: a.Suite, Status: report.Passed},
	}}

	postAs(t, c, "7", run("20261022T100000Z-kkkkkkk1", "merge", unit))
	if len(g.issues) != 4 {
		t.Fatalf("after one flaky run: %d issues", len(g.issues))
	}
	is := g.issues[3]
	want := "Test: TestA (./pkg)\nSuite: unit\nSeen: develop retry, https://ci.example/runs/7\nRate: 1 develop run since 2026-10-22\nIntroduced by: unknown\nCause: unknown\n\n" +
		"`TestA` failed in `unit` at kkkkkkk1 on develop (https://ci.example/runs/7), then passed on a retry, so develop stayed green. The failing line:\n\n    a_test.go:12: want 1, got 2\n\n" +
		"Recurs after #1.\n\n" +
		"dt keeps Seen and Rate current: each later flake on develop updates them, and notifies no one.\n\n" + flakyMark("TestA", "7", 1) + "\n"
	if is.Title != "flaky: TestA: want 1, got 2" || !slices.Equal(is.labels, []string{"bug", "flaky"}) || is.Body != want {
		t.Fatalf("the flaky test's issue: %q, %v,\n%s", is.Title, is.labels, is.Body)
	}
	if len(g.titled(statusTitle)) != 0 {
		t.Errorf("a green run with a flaky test opened the develop-status issue")
	}
	postAs(t, c, "7", run("20261022T110000Z-kkkkkkk1-a2", "merge", unit))
	if len(g.issues) != 4 || is.Body != want {
		t.Errorf("the run posted again: %d issues, the body\n%s", len(g.issues), is.Body)
	}

	// A person sets the cause, and writes a note after dt's comment.
	is.Body = strings.Replace(is.Body, "Cause: unknown", "Cause: time bound", 1) + "\nThe timer is 1s.\n"
	postAs(t, c, "8", run("20261022T120000Z-kkkkkkk2", "merge", unit))
	postAs(t, c, "8", run("20261022T130000Z-kkkkkkk2-a2", "merge", unit))
	want = strings.NewReplacer(
		"runs/7\n", "runs/8\n",
		"Rate: 1 develop run since", "Rate: 2 develop runs since",
		"Cause: unknown", "Cause: time bound",
		flakyMark("TestA", "7", 1), flakyMark("TestA", "8", 2),
	).Replace(want) + "\nThe timer is 1s.\n"
	if len(g.issues) != 4 || is.Body != want || is.State != "open" {
		t.Errorf("the next run, posted twice: %d issues, %s with the body\n%s", len(g.issues), is.State, is.Body)
	}

	red := report.Cell{Name: "pynfs/badger-s3/0", Result: report.Failed, Tests: []report.Test{newFailure("OPEN1", "FAIL")}}
	postAs(t, c, "9", run("20261022T140000Z-kkkkkkk3", "merge", unit, red))
	status := g.titled(statusTitle)
	if len(status) != 1 || status[0].State != "open" || strings.Count(status[0].Body, "\n| `") != 1 || !strings.Contains(status[0].Body, "| `pynfs/badger-s3/0` | `OPEN1` | new | 1 |") {
		t.Fatalf("a red run with a flaky test: %d develop-status issues: %+v", len(status), status)
	}
	red.Result, red.Tests = report.Passed, nil
	postAs(t, c, "10", run("20261022T150000Z-kkkkkkk4", "merge", unit, red))
	if st := status[0]; st.State != "closed" || !strings.HasPrefix(st.Body, "develop is green.\n") || strings.Contains(st.Body, "TestA") {
		t.Errorf("a run green but for a flaky test: %s,\n%s", st.State, st.Body)
	}
	if len(g.issues) != 5 || len(g.comments) != 0 || !strings.Contains(is.Body, "\nRate: 4 develop runs since 2026-10-22\n") {
		t.Errorf("%d issues, comments %v, the flaky test's body\n%s", len(g.issues), g.comments, is.Body)
	}
	if g.issues[1].Body != "" {
		t.Errorf("the failing test's issue labelled flaky too was edited:\n%s", g.issues[1].Body)
	}
}

// A flaky test's issue opened by hand with no Test field gets the test's
// later flakes when its title names the test or one of its subtests, however
// it is worded, and stays found by its title: one naming two tests gets both's,
// the run counted once. The Seen and Rate a person wrote keep their values, the
// run's going after them, also in a body with CRLF line ends, and a body
// without them gets them first. A test whose name only begins the one a title
// names, up to a letter, digit, _, . or -, or whose name a person's title cuts
// short, gets an issue of its own, and so does one named in the title of an
// issue whose body records another test.
func TestFlakyIssuesOpenedByHand(t *testing.T) {
	g, c := newTracker(t)
	for _, is := range []struct{ title, body string }{
		{"flaky: TestJournalClose hangs: Close and a write wait on each other", "Seen: PR CI, https://ci.example/runs/1\r\nRate: once\r\nCause: unknown\r\n\r\nIt hangs.\r\n"},
		{"test(journal): TestRemoval's repack pass overruns 10s under -race", "It overruns."},
		{"flaky: TestSoak: a seed fails", ""},
		{"flaky: TestRaceWithClose: a write lands after Close", ""},
		{"flaky: smb2.lock.cancel: the cancel is lost", ""},
		{"flaky: smb2.read-ahead: a short read", ""},
		{"flaky: CLOSE2: hangs while LOCK1 holds the file", ""},
		{"flaky: TestCopy/sparse: a hole reads as data", ""},
		{"flaky: TestTimer: TestTicker's tick comes late", "Seen: develop retry, https://ci.example/runs/6\nRate: 1 develop run since 2026-10-22\n\n" + flakyMark("TestTimer", "6", 1) + "\n"},
		{"flaky: TestRa ...", ""},
	} {
		g.add(is.title, "open")
		g.issues[len(g.issues)-1].labels, g.issues[len(g.issues)-1].Body = flakyLabels, is.body
	}
	cell := report.Cell{Name: "unit", Result: report.Passed, Tests: []report.Test{
		flaky("TestJournalClose", ""), flaky("TestRemoval", ""), flaky("TestSoak", ""), flaky("TestSoak/seed=2", ""),
		flaky("TestRace", "race_test.go:40: a pass missed its bound"),
		flaky("smb2.lock", "lock refused"), flaky("smb2.read", "short read"), flaky("CLOSE2", ""), flaky("LOCK1", ""), flaky("TestCopy", ""),
		flaky("TestTicker", "tick_test.go:8: tick late"),
	}}
	postAs(t, c, "7", run("20261022T100000Z-nnnnnnn1", "merge", cell))
	postAs(t, c, "8", run("20261022T110000Z-nnnnnnn2", "merge", cell))

	seen, rate := "develop retry, https://ci.example/runs/8", "2 develop runs since 2026-10-22"
	counted := "Seen: " + seen + "\nRate: " + rate + "\n\n" + flakyMark("", "8", 2) + "\n"
	for i, want := range []string{
		"Seen: PR CI, https://ci.example/runs/1; " + seen + "\r\nRate: once; " + rate + "\r\nCause: unknown\r\n\r\nIt hangs.\n\n" + flakyMark("", "8", 2) + "\n",
		"Seen: " + seen + "\nRate: " + rate + "\nIt overruns.\n\n" + flakyMark("", "8", 2) + "\n",
		counted,
		"", "", "",
		counted,
		counted,
		"Seen: develop retry, https://ci.example/runs/6\nRate: 1 develop run since 2026-10-22\n\n" + flakyMark("TestTimer", "6", 1) + "\n",
		"",
	} {
		if got := g.issues[i].Body; got != want {
			t.Errorf("#%d, %s:\n%q, want\n%q", i+1, g.issues[i].Title, got, want)
		}
	}
	var opened []string
	for _, is := range g.issues[10:] {
		opened = append(opened, is.Title)
	}
	if want := []string{"flaky: TestRace: a pass missed its bound", "flaky: TestTicker: tick late", "flaky: smb2.lock: lock refused", "flaky: smb2.read: short read"}; !slices.Equal(opened, want) || len(g.comments) != 0 {
		t.Errorf("opened %q, want %q; comments %v", opened, want, g.comments)
	}
}

// A flaky test's issue opened by hand with a Test field, as the issue form
// gives it, is the issue of each test that field names, and of their parent
// tests, however it is worded, and never of a test only its title names: a
// title that names the test in another case or before a . doesn't stop the
// field finding it, nor does a . that ends the field, and a second test the
// title names in its prose gets an issue of its own. A field that names no
// test, left at the form's TestName or set to unknown, in any case and with
// a . or marks around it, counts as none, so the title finds the issue. A line
// in a fenced log is no field: a body whose only Rate line is in its log gets
// the field first, and leaves the log as it is.
func TestFlakyIssuesOpenedByHandWithATestField(t *testing.T) {
	g, c := newTracker(t)
	log := "It reads too slowly:\n\n```\nRate: 120 MB/s\nwant: 150 MB/s\n```\n"
	form := "### Fields\n\nTest: TestName (./pkg/...)\nSuite: unit\nSeen: develop retry | PR CI | nightly | local, <link to the run>\nRate: once\n"
	for _, is := range []struct{ title, body string }{
		{"flaky: TestJournalClose hangs: Close and a write wait on each other", "Test: TestJournalClose (./pkg/journal)\r\nSeen: PR CI, https://ci.example/runs/1\r\nRate: once\r\n"},
		{"flaky: OPEN5: fails while READ3 holds the file", "Test: OPEN5 (pynfs)\n"},
		{"flaky: the watcher leaks in testWatch.", "### Fields\n\nTest: `TestWatch/stop` (./pkg/watch)\n"},
		{"flaky: TestThroughput: below its floor", log},
		{"flaky: TestLease: a renewal comes late", form},
		{"flaky: TestRename: the target reads stale", "Test: unknown\n"},
		{"flaky: the cache drops an entry", "Test: TestEvict.\n"},
		{"flaky: TestSeek: an offset drifts", "Test: `Unknown`.\n"},
		{"flaky: TestStat: a size reads 0", "Test: TestName.\n"},
	} {
		g.add(is.title, "open")
		g.issues[len(g.issues)-1].labels, g.issues[len(g.issues)-1].Body = flakyLabels, is.body
	}
	cell := report.Cell{Name: "unit", Result: report.Passed, Tests: []report.Test{
		flaky("TestJournalClose", ""), flaky("OPEN5", ""), flaky("READ3", "short read"), flaky("TestWatch", ""), flaky("TestThroughput", ""),
		flaky("TestLease", ""), flaky("TestRename", ""), flaky("TestEvict", ""), flaky("TestSeek", ""),
		flaky("TestStat", ""),
	}}
	postAs(t, c, "7", run("20261022T100000Z-wwwwwww1", "merge", cell))
	postAs(t, c, "8", run("20261022T110000Z-wwwwwww2", "merge", cell))

	seen, rate, mark := "develop retry, https://ci.example/runs/8", "2 develop runs since 2026-10-22", flakyMark("", "8", 2)
	for i, want := range []string{
		"Test: TestJournalClose (./pkg/journal)\r\nSeen: PR CI, https://ci.example/runs/1; " + seen + "\r\nRate: once; " + rate + "\n\n" + mark + "\n",
		"Seen: " + seen + "\nRate: " + rate + "\nTest: OPEN5 (pynfs)\n\n" + mark + "\n",
		"Seen: " + seen + "\nRate: " + rate + "\n### Fields\n\nTest: `TestWatch/stop` (./pkg/watch)\n\n" + mark + "\n",
		"Seen: " + seen + "\nRate: " + rate + "\n" + log + "\n" + mark + "\n",
		"### Fields\n\nTest: TestName (./pkg/...)\nSuite: unit\nSeen: develop retry | PR CI | nightly | local, <link to the run>; " + seen + "\nRate: once; " + rate + "\n\n" + mark + "\n",
		"Seen: " + seen + "\nRate: " + rate + "\nTest: unknown\n\n" + mark + "\n",
		"Seen: " + seen + "\nRate: " + rate + "\nTest: TestEvict.\n\n" + mark + "\n",
		"Seen: " + seen + "\nRate: " + rate + "\nTest: `Unknown`.\n\n" + mark + "\n",
		"Seen: " + seen + "\nRate: " + rate + "\nTest: TestName.\n\n" + mark + "\n",
	} {
		if got := g.issues[i].Body; got != want {
			t.Errorf("#%d, %s:\n%q, want\n%q", i+1, g.issues[i].Title, got, want)
		}
	}
	if len(g.issues) != 10 || g.issues[9].Title != "flaky: READ3: short read" {
		t.Errorf("%d issues, the last %q, want READ3's alone opened", len(g.issues), g.issues[len(g.issues)-1].Title)
	}
}

// A Test field whose name ends in _ names that test, though without the _ it
// would be the form's TestName: the issue is found by its field, with a title
// that names no test, and no second one opens.
func TestFlakyIssueFieldNameEndingInUnderscore(t *testing.T) {
	g, c := newTracker(t)
	g.add("flaky: a cache entry is dropped", "open")
	g.issues[0].labels, g.issues[0].Body = flakyLabels, "Test: TestName_\n"
	postAs(t, c, "7", run("20261022T100000Z-wwwwwww1", "merge", report.Cell{Name: "unit", Result: report.Passed, Tests: []report.Test{flaky("TestName_", "")}}))
	if len(g.issues) != 1 || !strings.Contains(g.issues[0].Body, "Rate: 1 develop run since 2026-10-22") {
		t.Errorf("%d issues, the first's body %q, want TestName_'s flake on the one issue", len(g.issues), g.issues[0].Body)
	}
}

// An issue with no Test field whose title ends in the test's name and a full
// stop, as flaky: TestEvict. does, is the test's issue: the title finds it,
// and no second one opens.
func TestFlakyIssueTitleNameEndingInAFullStop(t *testing.T) {
	g, c := newTracker(t)
	g.add("flaky: TestEvict.", "open")
	g.issues[0].labels = flakyLabels
	postAs(t, c, "7", run("20261022T100000Z-wwwwwww1", "merge", report.Cell{Name: "unit", Result: report.Passed, Tests: []report.Test{flaky("TestEvict", "")}}))
	if len(g.issues) != 1 {
		t.Fatalf("%d issues, want TestEvict's flake on the one issue", len(g.issues))
	}
	if !strings.Contains(g.issues[0].Body, "Rate: 1 develop run since 2026-10-22") {
		t.Errorf("the first issue's body %q, want TestEvict's flake counted there", g.issues[0].Body)
	}
}

// A Test field set to n/a or none, in any case and with marks around it, to a
// mark with no letter or digit, as - or ?, or to a note in parentheses, quoted
// or emphasized or not, names no test, the same as unknown: the title finds
// the issue, and no second one opens. A name that holds none, as TestNone
// does, still names its test, found by the field.
// TestFlakyIssueFieldListMarks and TestFlakyIssueFieldOtherMarks have the
// fields written as a list item, and TestFlakyIssueFieldInParentheses a Go
// test's name in parentheses.
func TestFlakyIssueFieldPlaceholders(t *testing.T) {
	postToFieldIssues(t, []fieldIssue{
		{"flaky: TestFsync: a write is lost", "Test: -\n", "TestFsync"},
		{"flaky: TestMmap: a page reads stale", "Test: ?\n", "TestMmap"},
		{"flaky: TestLink: the count is off", "Test: n/a\n", "TestLink"},
		{"flaky: TestChmod: a mode is lost", "Test: `N/A`.\n", "TestChmod"},
		{"flaky: TestChown: the owner reads 0", "Test: none\n", "TestChown"},
		{"flaky: TestStat: a size is stale", "Test: `(see title)`\n", "TestStat"},
		{"flaky: TestRead: a byte is off", "Test: *(see title)*\n", "TestRead"},
		{"flaky: TestWrite: a block is lost", "Test: _(see title)_\n", "TestWrite"},
		{"flaky: a lookup misses", "Test: TestNone (./pkg/cache)\n", "TestNone"},
	})
}

// A Test field written as a list item, after one -, * or +, is read past the
// mark: a name there names its test, found by the field though the title
// names none, and a placeholder, a mark or a parenthesis there names none, so
// the title finds the issue. Only one mark is skipped, so a second one names
// no test, as in - - TestMknod, and a ? is no list mark, as it says the name
// isn't known. In no case does a second issue open.
func TestFlakyIssueFieldListMarks(t *testing.T) {
	postToFieldIssues(t, []fieldIssue{
		{"flaky: a rename races", "Test: - TestRename (./pkg/vfs)\n", "TestRename"},
		{"flaky: an unlink races", "Test: * TestUnlink\n", "TestUnlink"},
		{"flaky: a dir lingers", "Test: + TestRmdir\n", "TestRmdir"},
		{"flaky: TestFsync: a write is lost", "Test: - n/a\n", "TestFsync"},
		{"flaky: TestMmap: a page reads stale", "Test: * TestName (./pkg/x)\n", "TestMmap"},
		{"flaky: TestLink: the count is off", "Test: ? not sure\n", "TestLink"},
		{"flaky: TestChmod: a mode is lost", "Test: - (see title)\n", "TestChmod"},
		{"flaky: TestMkdir: a dir is missing", "Test: - - TestMknod\n", "TestMkdir"},
	})
}

// Any other word of marks before the name, as a bullet, an em dash, a quote's
// > or -- is, is a list mark too, read past as a - is: the name there names
// its test, found by the field though the title names none, and marks alone
// name none, so the title finds the issue. In no case does a second issue
// open.
func TestFlakyIssueFieldOtherMarks(t *testing.T) {
	postToFieldIssues(t, []fieldIssue{
		{"flaky: a symlink dangles", "Test: • TestSymlink\n", "TestSymlink"},
		{"flaky: a dir reads short", "Test: \u2014 TestReaddir\n", "TestReaddir"},
		{"flaky: a file stays long", "Test: > TestTruncate\n", "TestTruncate"},
		{"flaky: a time is lost", "Test: -- TestUtimes\n", "TestUtimes"},
		{"flaky: TestOpen: a handle leaks", "Test: > --\n", "TestOpen"},
	})
}

// A Test field that opens a parenthesis names no test, as (see title) and a
// note that starts with Test but holds no Go test's name don't, so the title
// finds the issue, unless the parenthesis holds a Go test's name, quoted or
// not, as (TestLstat) does: that names its test, found by the field though
// the title names none. The form's TestName there still names none. In no
// case does a second issue open.
func TestFlakyIssueFieldInParentheses(t *testing.T) {
	postToFieldIssues(t, []fieldIssue{
		{"flaky: TestStat: a size is stale", "Test: (see title)\n", "TestStat"},
		{"flaky: TestFstat: a size is stale", "Test: (Tested by hand)\n", "TestFstat"},
		{"flaky: TestOpen: a handle leaks", "Test: (TestName)\n", "TestOpen"},
		{"flaky: a link's size is stale", "Test: (TestLstat)\n", "TestLstat"},
		{"flaky: a link reads short", "Test: `(TestReadlink)` (./pkg/vfs)\n", "TestReadlink"},
	})
}

// fieldIssue is an open flaky issue a person filed, with its title, its body,
// which holds its Test field, and the test whose issue it is.
type fieldIssue struct{ title, body, test string }

// postToFieldIssues opens issues on a tracker and posts a run in which each
// one's test flakes: each issue must count its test's flake, and no issue may
// open. A run with more than maxFlaky flaky tests posts to none, so issues
// holds at most that many.
func postToFieldIssues(t *testing.T, issues []fieldIssue) {
	t.Helper()
	if len(issues) > maxFlaky {
		t.Fatalf("%d issues, more than the %d flaky tests a run posts for", len(issues), maxFlaky)
	}
	g, c := newTracker(t)
	var tests []report.Test
	for _, is := range issues {
		g.add(is.title, "open")
		g.issues[len(g.issues)-1].labels, g.issues[len(g.issues)-1].Body = flakyLabels, is.body
		tests = append(tests, flaky(is.test, ""))
	}
	cell := report.Cell{Name: "unit", Result: report.Passed, Tests: tests}
	postAs(t, c, "7", run("20261022T100000Z-wwwwwww1", "merge", cell))
	for i, is := range g.issues {
		if !strings.Contains(is.Body, "Rate: 1 develop run since 2026-10-22") {
			t.Errorf("#%d, %s: its test's flake isn't counted there:\n%s", i+1, is.Title, is.Body)
		}
	}
	if len(g.issues) != len(issues) {
		t.Errorf("%d issues, the last %q, want none opened", len(g.issues), g.issues[len(g.issues)-1].Title)
	}
}

// A retry runs a Go test again whole, so the test is flaky with each subtest
// that failed: the subtest gets the issue when one failed alone, the test when
// several did, and a subtest's flake counts on its test's open issue when it
// has none of its own, once a run, and its new issue recurs after its test's
// closed one. A script suite's tests whose names hold a / get one each, never
// their first part's, and a test flaky in two cells gets one, from the first
// cell.
func TestFlakySubtests(t *testing.T) {
	g, c := newTracker(t)
	g.add("flaky: TestOpenWrite: open returns EIO", "open")
	g.add("flaky: TestA: it failed once", "closed")
	g.issues[0].labels, g.issues[1].labels = flakyLabels, flakyLabels
	unit := report.Cell{Name: "unit", Result: report.Passed, Tests: []report.Test{
		flaky("TestA", "--- FAIL: TestA/one"), flaky("TestA/one", "a_test.go:5: one failed"), {Name: "TestA/two", Status: report.Passed},
		flaky("TestB", "b_test.go:9: x and y failed"), flaky("TestB/x", "x failed"), flaky("TestB/y", "y failed"),
		flaky("TestC", "c_test.go:3: a and b failed"), flaky("TestC/a", ""), flaky("TestC/b", ""),
	}}
	windows := report.Cell{Name: "unit/windows", Result: report.Passed, Tests: []report.Test{
		flaky("TestA", ""), flaky("TestA/one", ""), flaky("TestC", ""), flaky("TestC/c", "c failed"),
	}}
	cthon := report.Cell{Name: "cthon/badger-s3/4.0", Result: report.Passed, Tests: []report.Test{
		flaky("lock/tlocklfs", "EIO"), flaky("lock/tlock64", "EIO"),
	}}
	posix := report.Cell{Name: "posix/badger-s3", Result: report.Passed, Tests: []report.Test{flaky("open/00.t", "not ok 3")}}
	postAs(t, c, "7", run("20261022T100000Z-ppppppp1", "merge", windows, unit, cthon, posix))
	postAs(t, c, "8", run("20261022T110000Z-ppppppp2", "merge", windows, unit, cthon, posix))
	var titles []string
	for _, is := range g.issues {
		titles = append(titles, is.Title)
	}
	want := []string{
		"flaky: TestOpenWrite: open returns EIO", "flaky: TestA: it failed once", "flaky: TestA/one: one failed", "flaky: TestB: x and y failed",
		"flaky: TestC: a and b failed", "flaky: lock/tlock64: EIO", "flaky: lock/tlocklfs: EIO", "flaky: open/00.t: not ok 3",
	}
	if !slices.Equal(titles, want) {
		t.Fatalf("the issues: %q, want %q", titles, want)
	}
	if b := g.issues[2].Body; !strings.Contains(b, "\nSuite: unit\n") || !strings.Contains(b, " failed in `unit` at ") || !strings.Contains(b, "\nRecurs after #2.\n") {
		t.Errorf("TestA/one's issue:\n%s", b)
	}
	if !strings.Contains(g.issues[4].Body, "\nRate: 2 develop runs since 2026-10-22\n") {
		t.Errorf("TestC's issue, which TestC/c's flakes also name:\n%s", g.issues[4].Body)
	}
	if g.issues[0].Body != "" {
		t.Errorf("open/00.t's flake went to TestOpenWrite's issue:\n%s", g.issues[0].Body)
	}
}

// A name with a / whose package holds no result for what comes before it
// stands for itself, though another package of the cell has a test of that
// name: its flake gets an issue of its own, not that test's.
func TestFlakySubtestsOfAnotherPackage(t *testing.T) {
	g, c := newTracker(t)
	g.add("flaky: TestX: it failed once", "open")
	g.issues[0].labels = flakyLabels
	sub := flaky("TestX/sub", "x_test.go:4: sub failed")
	sub.Suite = []string{"github.com/o/r/a"}
	cell := report.Cell{Name: "unit", Result: report.Passed, Tests: []report.Test{
		{Name: "TestX", Suite: []string{"github.com/o/r/b"}, Status: report.Passed}, sub,
	}}
	postAs(t, c, "7", run("20261022T100000Z-uuuuuuu1", "merge", cell))
	if len(g.issues) != 2 || g.issues[0].Body != "" || g.issues[1].Title != "flaky: TestX/sub: sub failed" {
		t.Errorf("%d issues, the last %q; TestX's body:\n%s", len(g.issues), g.issues[len(g.issues)-1].Title, g.issues[0].Body)
	}
}

// Tests of one name flaky in two cells of a run count once, on one issue, from
// the first cell, and the post says so of the other on its output.
func TestFlakyTestsOfOneNameShareAnIssue(t *testing.T) {
	g, c := newTracker(t)
	pjdfstest := report.Cell{Name: "pjdfstest/badger-s3/4.1", Result: report.Passed, Tests: []report.Test{flaky("open/00.t", "not ok 3")}}
	posix := report.Cell{Name: "posix/badger-s3", Result: report.Passed, Tests: []report.Test{flaky("open/00.t", "not ok 5")}}
	var out strings.Builder
	if err := c.Post(context.Background(), []report.Run{run("20261022T100000Z-ooooooo1", "merge", posix, pjdfstest)}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if len(g.issues) != 1 || !strings.Contains(g.issues[0].Body, "\nSuite: pjdfstest\n") ||
		!strings.Contains(out.String(), "open/00.t in posix/badger-s3: counted with open/00.t in pjdfstest/badger-s3/4.1, one issue per name\n") {
		t.Errorf("%d issues, output %q", len(g.issues), out.String())
	}
}

// A subtest's flake counted on its test's issue leaves the issue its test's,
// so the test notifies once: the test flaky again with several subtests, or
// another subtest flaky alone, counts there too, and no second issue opens.
func TestFlakySubtestsKeepTheirTestsIssue(t *testing.T) {
	foo := func(subs ...string) report.Cell {
		cell := report.Cell{Name: "unit", Result: report.Passed, Tests: []report.Test{flaky("TestFoo", "foo_test.go:3: "+strings.Join(subs, " and ")+" failed")}}
		for _, sub := range subs {
			cell.Tests = append(cell.Tests, flaky("TestFoo/"+sub, sub+" failed"))
		}
		return cell
	}
	for _, then := range []struct {
		name string
		cell report.Cell
	}{
		{"the test flaky with several subtests again", foo("a", "b")},
		{"another subtest flaky alone", foo("d")},
	} {
		t.Run(then.name, func(t *testing.T) {
			g, c := newTracker(t)
			postAs(t, c, "7", run("20261022T100000Z-sssssss1", "merge", foo("a", "b")))
			postAs(t, c, "8", run("20261022T110000Z-sssssss2", "merge", foo("c")))
			postAs(t, c, "9", run("20261022T120000Z-sssssss3", "merge", then.cell))
			var titles []string
			for _, is := range g.issues {
				titles = append(titles, is.Title)
			}
			if len(g.issues) != 1 {
				t.Fatalf("the issues: %q, want TestFoo's one", titles)
			}
			if b := g.issues[0].Body; !strings.Contains(b, "\nRate: 3 develop runs since 2026-10-22\n") || !strings.HasSuffix(b, flakyMark("TestFoo", "9", 3)+"\n") {
				t.Errorf("TestFoo's issue after 3 runs:\n%s", b)
			}
		})
	}
}

// Subtests of one test that each flake alone, in separate develop runs, share
// the issue the first one opened, and so does the test flaky with no subtest
// failing, so the test notifies once. The record keeps naming the first
// subtest. A test whose name only begins with the test's keeps its own issue.
func TestFlakySubtestsOneAtATime(t *testing.T) {
	soak := func(sub string) report.Cell {
		return report.Cell{Name: "unit", Result: report.Passed, Tests: []report.Test{
			flaky("TestSoak", "soak_test.go:3: "+sub+" failed"), flaky("TestSoak/"+sub, sub+" failed")}}
	}
	for _, then := range []struct {
		name string
		cell report.Cell
	}{
		{"a third subtest flaky alone", soak("seed=42")},
		{"the test flaky with no subtest failing", report.Cell{Name: "unit", Result: report.Passed, Tests: []report.Test{flaky("TestSoak", "soak_test.go:9: a worker leaked")}}},
	} {
		t.Run(then.name, func(t *testing.T) {
			g, c := newTracker(t)
			long := flakyMark("TestSoakLong", "6", 1) + "\n"
			g.add("flaky: TestSoakLong: it timed out", "open")
			g.issues[0].labels, g.issues[0].Body = flakyLabels, long
			postAs(t, c, "7", run("20261022T100000Z-fffffff1", "merge", soak("seed=1")))
			postAs(t, c, "8", run("20261022T110000Z-fffffff2", "merge", soak("seed=7")))
			postAs(t, c, "9", run("20261022T120000Z-fffffff3", "merge", then.cell))
			var titles []string
			for _, is := range g.issues {
				titles = append(titles, is.Title)
			}
			if len(g.issues) != 2 {
				t.Fatalf("the issues: %q, want TestSoakLong's and TestSoak's", titles)
			}
			if b := g.issues[1].Body; !strings.Contains(b, "\nRate: 3 develop runs since 2026-10-22\n") || !strings.HasSuffix(b, flakyMark("TestSoak/seed=1", "9", 3)+"\n") {
				t.Errorf("TestSoak's issue after 3 runs:\n%s", b)
			}
			if b := g.issues[0].Body; b != long {
				t.Errorf("TestSoakLong's issue:\n%s", b)
			}
		})
	}
}

// A test whose name is longer than its issue's title keeps one issue: the body
// records the name, which finds it however the title was cut. A run with no
// start date counts with none. Once a person breaks the record, the cut title
// still finds the issue, which is left as it is, and the post says why.
func TestFlakyIssuesOfLongNames(t *testing.T) {
	g, c := newTracker(t)
	const name = "TestCompoundSequence/refuses_a_clean_mount_stacked_over_a_nobarrier_root_with_the_root_mount_ID"
	cell := report.Cell{Name: "unit", Result: report.Passed, Tests: []report.Test{flaky("TestCompoundSequence", ""), flaky(name, "seq_test.go:7: mounted")}}
	first := run("20261022T100000Z-qqqqqqq1", "merge", cell)
	first.Start = time.Time{}
	postAs(t, c, "7", first)
	if len(g.issues) != 1 || !strings.HasSuffix(g.issues[0].Title, " ...") || !strings.Contains(g.issues[0].Body, "\nRate: 1 develop run\n") {
		t.Fatalf("%d issues, the first %q:\n%s", len(g.issues), g.issues[0].Title, g.issues[0].Body)
	}
	postAs(t, c, "8", run("20261022T110000Z-qqqqqqq2", "merge", cell))
	postAs(t, c, "9", run("20261022T120000Z-qqqqqqq3", "merge", cell))
	if len(g.issues) != 1 || !strings.Contains(g.issues[0].Body, "\nRate: 3 develop runs since 2026-10-22\n") {
		t.Errorf("3 runs: %d issues, the first's body\n%s", len(g.issues), g.issues[0].Body)
	}

	broken := strings.Replace(g.issues[0].Body, `"runs":3`, `"runs":3,`, 1)
	g.issues[0].Body = broken
	c.Run, c.Log = "10", "https://ci.example/runs/10"
	err := c.Post(context.Background(), []report.Run{run("20261022T130000Z-qqqqqqq4", "merge", cell)}, nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "#1: dt's record in its body doesn't parse") || len(g.issues) != 1 || g.issues[0].Body != broken {
		t.Errorf("a broken record: %v, %d issues, the first's body\n%s", err, len(g.issues), g.issues[0].Body)
	}
}

// A tier run with more than 10 flaky tests broke something systemic: it opens
// no flaky test's issue and edits none, and says so on its output. One with 10
// posts each, counting a test with its flaky subtest once.
func TestFlakyIssuesStopAt10(t *testing.T) {
	g, c := newTracker(t)
	cell := report.Cell{Name: "unit", Result: report.Passed}
	for i := range 10 {
		name := "Test" + strconv.Itoa(i)
		cell.Tests = append(cell.Tests, flaky(name, ""), flaky(name+"/sub", ""))
	}
	var out strings.Builder
	if err := c.Post(context.Background(), []report.Run{run("20261022T100000Z-lllllll1", "merge", cell)}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if len(g.issues) != 10 {
		t.Fatalf("10 flaky tests opened %d issues", len(g.issues))
	}
	cell.Tests = append(cell.Tests, flaky("Test10", ""))
	out.Reset()
	if err := c.Post(context.Background(), []report.Run{run("20261022T110000Z-lllllll2", "merge", cell)}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if len(g.issues) != 10 || !strings.Contains(g.issues[0].Body, "\nRate: 1 develop run since") || !strings.Contains(out.String(), "11 tests are flaky, more than 10") {
		t.Errorf("11 flaky tests: %d issues, the first's body\n%s\noutput %q", len(g.issues), g.issues[0].Body, out.String())
	}
}

// A flaky test's issue GitHub refuses to edit, as one whose body would grow
// past what GitHub allows, or whose record of the last post doesn't parse, as
// one a person edited, doesn't stop the post: the other flaky tests' issues
// and the develop-status issue are still written, and Post returns the errors.
// The issue whose record doesn't parse is left as it is.
func TestFlakyIssueErrorsDontStopThePost(t *testing.T) {
	g, c := newTracker(t)
	g.add("flaky: TestFull: its log fills the body", "open")
	g.issues[0].labels, g.issues[0].Body = flakyLabels, strings.Repeat("x", 65500)
	mangled := "Rate: 2 develop runs since 2026-10-22\n\n<!-- dt flaky: {\"run\":\"6\",\"runs\":2 -->\n"
	g.add("flaky: TestMangled: a person edited dt's record", "open")
	g.issues[1].labels, g.issues[1].Body = flakyLabels, mangled
	cell := report.Cell{Name: "unit", Result: report.Failed, Tests: []report.Test{flaky("TestFull", ""), flaky("TestMangled", ""), flaky("TestNext", ""), newFailure("TestRed", "boom")}}
	err := c.Post(context.Background(), []report.Run{run("20261022T100000Z-mmmmmmm1", "merge", cell)}, nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "too long") || !strings.Contains(err.Error(), "#2: dt's record in its body doesn't parse") {
		t.Errorf("a refused edit and a mangled record: %v", err)
	}
	if g.issues[1].Body != mangled {
		t.Errorf("the issue whose record doesn't parse was edited:\n%s", g.issues[1].Body)
	}
	if next := g.titled("flaky: TestNext: fails, then passes on a retry"); len(next) != 1 || !slices.Equal(next[0].labels, flakyLabels) {
		t.Errorf("the next flaky test's issue: %+v", next)
	}
	if status := g.titled(statusTitle); len(status) != 1 || !strings.Contains(status[0].Body, "| `unit` | `TestRed` | new | 1 |") {
		t.Errorf("the develop-status issue: %+v", status)
	}
}

// A flaky test whose name isn't valid UTF-8, which only a caller that builds
// its runs itself can pass, as dt report's come through JSON, gets no issue,
// as no regexp can hold the name to find one: the post says so on its output,
// the name quoted, and goes on to the run's other flaky tests.
func TestFlakyIssueNameNotUTF8(t *testing.T) {
	g, c := newTracker(t)
	cell := report.Cell{Name: "smbtorture/badger-s3", Result: report.Passed,
		Tests: []report.Test{flaky("smb2.lock\xff", "lock refused"), flaky("smb2.read", "short read")}}
	var out strings.Builder
	if err := c.Post(context.Background(), []report.Run{run("20261022T100000Z-vvvvvvv1", "merge", cell)}, nil, &out); err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, is := range g.issues {
		titles = append(titles, is.Title)
	}
	if want := []string{"flaky: smb2.read: short read"}; !slices.Equal(titles, want) {
		t.Errorf("the issues: %q, want %q", titles, want)
	}
	if want := `"smb2.lock\xff" isn't valid UTF-8`; !strings.Contains(out.String(), want) {
		t.Errorf("output %q, want it to say %s", out.String(), want)
	}
}

// Only develop's merge and nightly runs post: a run of another branch or
// another tier is refused before anything is asked of the API.
func TestPostRefusesOtherRuns(t *testing.T) {
	g, c := newTracker(t)
	branch := run("20261022T100000Z-ccccccc1", "merge")
	branch.Branch = "feat/x"
	for _, r := range []report.Run{branch, run("20261022T100000Z-ccccccc2", "pr")} {
		if err := c.Post(context.Background(), []report.Run{run("20261022T090000Z-ccccccc0", "merge"), r}, nil, io.Discard); err == nil || g.requests != 0 {
			t.Errorf("%s's %s run: %v, %d requests", r.Branch, r.Tier, err, g.requests)
		}
	}
}

// A test's issue GitHub refuses, as a comment on a locked issue, doesn't stop
// the post: the other tests' issues and the develop-status issue are still
// written, and Post returns the error. A title longer than GitHub's 256
// characters, as a Go subtest's under its package path, is cut to fit.
func TestTestIssueErrorsDontStopThePost(t *testing.T) {
	g, c := newTracker(t)
	g.add("unit pkg TestLocked fails on develop", "open")
	g.issues[0].locked = true
	pkg := "github.com/cubbit/dittofs/pkg/engine"
	long := "TestLong/" + strings.Repeat("a_case_", 40)
	cell := report.Cell{Name: "unit", Result: report.Failed, Tests: []report.Test{
		{Name: "TestLocked", Suite: []string{"pkg"}, Status: report.Failed, Grade: report.New},
		{Name: long, Suite: []string{pkg}, Status: report.Failed, Grade: report.New},
	}}
	if err := c.Post(context.Background(), []report.Run{run("20261022T100000Z-hhhhhhh1", "merge", cell)}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := c.Post(context.Background(), []report.Run{run("20261022T110000Z-hhhhhhh2", "merge", cell)}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Errorf("a refused comment: %v", err)
	}
	status := g.titled(statusTitle)[0]
	for _, row := range []string{"| `unit` | `pkg TestLocked` | new | 2 |  |", " " + long + "` | new | 2 | #3 |"} {
		if !strings.Contains(status.Body, row) {
			t.Errorf("no row %q in\n%s", row, status.Body)
		}
	}
	if title := g.issues[2].Title; !strings.HasPrefix(title, "unit "+pkg+" "+long[:100]) || len([]rune(title)) > 256 {
		t.Errorf("the long test's issue: %q", title)
	}
}

// A re-run of a workflow run posts again, and the run counts once: the
// develop-status issue keeps the run it last posted, and a post of that run
// changes nothing. The next run counts.
func TestRerunCountsOnce(t *testing.T) {
	g, c := newTracker(t)
	cell := report.Cell{Name: "unit", Result: report.Failed, Tests: []report.Test{newFailure("TestA", "boom")}}
	post := func(workflowRun, name, runs string, issues int) {
		t.Helper()
		c.Run = workflowRun
		if err := c.Post(context.Background(), []report.Run{run(name, "merge", cell)}, nil, io.Discard); err != nil {
			t.Fatal(err)
		}
		if body := g.titled(statusTitle)[0].Body; !strings.Contains(body, "| `unit` | `TestA` | new | "+runs+" |") || len(g.issues) != issues {
			t.Errorf("run %s, %s: %d issues and\n%s", workflowRun, name, len(g.issues), body)
		}
	}
	post("7", "20261022T100000Z-iiiiiii1", "1", 1)
	post("7", "20261022T110000Z-iiiiiii1-a2", "1", 1)
	post("8", "20261022T120000Z-iiiiiii2", "2", 2)
}

// A post GitHub refuses fails, as a token that can't write issues makes it,
// so a lost alert shows as a failed job.
func TestPostFailsWhenGitHubRefuses(t *testing.T) {
	_, c := newTracker(t)
	red := func(name, test string) []report.Run {
		return []report.Run{run(name, "merge", report.Cell{Name: "unit", Result: report.Failed, Tests: []report.Test{newFailure(test, "boom")}})}
	}
	if err := c.Post(context.Background(), red("20261022T100000Z-eeeeeee1", "TestA"), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	c.Token = "read-only"
	if err := c.Post(context.Background(), red("20261022T110000Z-eeeeeee2", "TestB"), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("a refused edit: %v", err)
	}
}

// A request GitHub answers with a 5xx is sent once more, so a passing outage
// doesn't lose a post; a second 5xx in a row fails it.
func TestPostRetriesA5xxOnce(t *testing.T) {
	g, c := newTracker(t)
	red := func(name string) []report.Run {
		return []report.Run{run(name, "merge", report.Cell{Name: "unit", Result: report.Failed})}
	}
	g.outage = 1
	if err := c.Post(context.Background(), red("20261022T100000Z-ggggggg1"), nil, io.Discard); err != nil || len(g.titled(statusTitle)) != 1 {
		t.Fatalf("one 502: %v, %d develop-status issues", err, len(g.titled(statusTitle)))
	}
	g.outage = 2
	if err := c.Post(context.Background(), red("20261022T110000Z-ggggggg2"), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("two 502s in a row: %v", err)
	}
}

// However many tests fail, the develop-status issue's body stays within what
// GitHub accepts: it keeps the first entries by cell and test, so the same
// ones run after run, and says how many it left out.
func TestStatusIssueKeepsItsBodyInBounds(t *testing.T) {
	g, c := newTracker(t)
	cell := report.Cell{Name: "unit", Result: report.Failed}
	for i := 299; i >= 0; i-- {
		cell.Tests = append(cell.Tests, report.Test{Name: "Test" + strconv.Itoa(1000+i) + "/" + strings.Repeat("x", 200), Suite: []string{"github.com/cubbit/dittofs/pkg/engine"}, Status: report.Failed, Grade: report.New})
	}
	if err := c.Post(context.Background(), []report.Run{run("20261022T100000Z-ddddddd1", "merge", cell)}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	body := g.titled(statusTitle)[0].Body
	if !strings.Contains(body, "and 250 more, not kept") || !strings.Contains(body, "Test1000/") || !strings.Contains(body, "Test1049/") || strings.Contains(body, "Test1050/") {
		t.Errorf("body:\n%s", body)
	}
}

// The entries the body keeps are the alerting ones first, so a set the cut
// shortens still alerts when it should: 50 cells not run once that sort before
// a new failure leave the issue open.
func TestStatusIssueKeepsAlertingEntries(t *testing.T) {
	g, c := newTracker(t)
	cells := []report.Cell{{Name: "unit", Result: report.Failed, Tests: []report.Test{newFailure("TestA", "boom")}}}
	for i := range 50 {
		cells = append(cells, report.Cell{Name: "cthon04/" + strconv.Itoa(10+i), Result: report.NotRun})
	}
	if err := c.Post(context.Background(), []report.Run{run("20261022T100000Z-jjjjjjj1", "merge", cells...)}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if is := g.titled(statusTitle)[0]; is.State != "open" || !strings.Contains(is.Body, "| `unit` | `TestA` | new | 1 |") || !strings.Contains(is.Body, "and 1 more") {
		t.Errorf("%s:\n%s", is.State, is.Body)
	}
}

// The environment gives the API, the repository, DittoFS's by default, the
// token, which posting needs, and the workflow run, with its page as the log.
func TestFromEnv(t *testing.T) {
	t.Setenv("GITHUB_API_URL", "")
	t.Setenv("GITHUB_REPOSITORY", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITHUB_RUN_ID", "")
	if _, err := FromEnv(); err == nil {
		t.Error("no token accepted")
	}
	t.Setenv("GITHUB_TOKEN", "tok")
	if c, err := FromEnv(); err != nil || c != (Client{API: "https://api.github.com", Repo: "cubbit/dittofs", Token: "tok"}) {
		t.Errorf("%+v, %v", c, err)
	}
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	t.Setenv("GITHUB_RUN_ID", "42")
	if c, err := FromEnv(); err != nil || c.Run != "42" || c.Log != "https://github.com/cubbit/dittofs/actions/runs/42" {
		t.Errorf("%+v, %v", c, err)
	}
}

// A run's commit status is success, failure or error as dt's exit status
// says, under the name asked for, on the commit's full hash, with the run's
// test counts and its log; only the merge and nightly runs of develop and
// main set one.
func TestCheck(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "Bad credentials", http.StatusUnauthorized)
			return
		}
		var in struct {
			State, Context, Description string
			TargetURL                   string `json:"target_url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = append(got, fmt.Sprintf("%s %s %s|%s|%s|%s", r.Method, r.URL.Path, in.State, in.Context, in.Description, in.TargetURL))
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(srv.Close)
	c := Client{API: srv.URL, Repo: "o/r", Token: "tok", Log: "https://ci.example/runs/7"}
	sha := strings.Repeat("ab", 20)
	cells := []report.Cell{
		{Name: "system/dedicated", Result: report.Failed, Tests: []report.Test{
			{Name: "00-a.sh", Status: report.Passed},
			{Name: "01-b.sh", Status: report.Passed},
			newFailure("02-c.sh", "exit 1"),
			{Name: "03-d.sh", Status: report.Skipped, RawStatus: report.Failed, Grade: report.Known},
			{Name: "04-e.sh", Status: report.Failed, RawStatus: report.Passed, Grade: report.UnexpectedPass},
			{Name: "05-f.sh", Status: report.Other, Grade: report.Incomplete},
		}},
		{Name: "system/setup", Result: report.Failed},
		{Name: "system/other", Result: report.NotRun},
	}
	for exit, state := range map[int]string{0: "success", 1: "failure", 2: "error"} {
		got = nil
		r := run("20261028T100000Z-abababab", "merge", cells...)
		r.Exit = exit
		if err := c.Check(context.Background(), r, sha, "system (dedicated)", io.Discard); err != nil {
			t.Fatal(err)
		}
		want := "POST /repos/o/r/statuses/" + sha + " " + state + "|system (dedicated)|2 passed, 2 new failures, 1 known, 1 cells failed, 1 cells not run|https://ci.example/runs/7"
		if !slices.Equal(got, []string{want}) {
			t.Errorf("exit %d: %q, want %q", exit, got, want)
		}
	}
	for _, b := range []string{"main"} {
		got = nil
		r := run("20261028T100000Z-abababab", "merge")
		r.Branch = b
		if err := c.Check(context.Background(), r, sha, "system (dedicated)", io.Discard); err != nil || len(got) != 1 {
			t.Errorf("%s's merge run: %v, %q", b, err, got)
		}
	}
	got = nil
	branch := run("20261028T100000Z-abababab", "merge")
	branch.Branch = "feat/x"
	for _, r := range []report.Run{branch, run("20261028T100000Z-abababab", "pr")} {
		if err := c.Check(context.Background(), r, sha, "system (dedicated)", io.Discard); err == nil || len(got) != 0 {
			t.Errorf("%s's %s run: %v, %q", r.Branch, r.Tier, err, got)
		}
	}
}
