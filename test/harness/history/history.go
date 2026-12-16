// Package history reads past dt runs, from a checkout's results or from what
// the develop runs of the tests workflow uploaded, and counts how each suite
// and each test went over them (docs/internals/rfcs/rfc-29-test-harness.md).
package history

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cubbit/dittofs/test/harness/report"
)

// reRun matches the name of a job's re-run, RUN-a2: its time, its commit and
// its attempt. The first attempt's run is the one history reads.
var reRun = regexp.MustCompile(`^[^-]+-[^-]+-a[0-9]+$`)

// Local returns the last n runs in results, oldest first, a re-run's left
// out.
func Local(results string, n int) ([]report.Run, error) {
	entries, err := os.ReadDir(results)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && !reRun.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	var runs []report.Run
	for _, name := range names[max(0, len(names)-n):] {
		r, err := report.Read(filepath.Join(results, name))
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, nil
}

// CI returns the last n finished runs of the tests workflow on branch,
// develop when it is "", oldest first, as the runs their jobs made, each with
// its own tier and OS, and the workflow run's name as dt names a run, by when
// it started and its commit; only each job's first attempt is read. A run of
// a pull request is left out, since one from a fork's branch called develop
// is listed as develop's too, and so is a cancelled run, as a push replaced
// while it waited is, with no results. Each job uploads its cell's results as
// the artifact dt-JOB-CELL-ATTEMPT, the cell's name with - for /, so with
// suite only the artifacts of its cells are read.
//
// An artifact that can't be read, as one gone or cut short, is skipped, and
// warn says so. GITHUB_API_URL and GITHUB_REPOSITORY say where the API is
// and which repository it's asked about, DittoFS's by default. Reading an
// artifact needs a token, GITHUB_TOKEN.
func CI(ctx context.Context, suite string, n int, branch string, warn io.Writer) ([]report.Run, error) {
	return CIEvent(ctx, suite, n, branch, "", warn)
}

// CIEvent is CI, with only the completed runs of the event named, such as
// schedule for the nightly. An empty event keeps every event but a pull
// request's.
func CIEvent(ctx context.Context, suite string, n int, branch, event string, warn io.Writer) ([]report.Run, error) {
	c, err := newClient(ctx)
	if err != nil {
		return nil, err
	}
	found, err := c.listRuns(n, branch, event)
	if err != nil {
		return nil, err
	}
	var runs []report.Run
	for _, w := range slices.Backward(found) {
		got, err := c.readRun(w, suite, warn)
		if err != nil {
			return nil, err
		}
		runs = append(runs, got...)
	}
	return runs, nil
}

// NewestConformance reads the newest of the last n completed scheduled runs
// that wrote a counted conformance cell, from the blocking dt-run artifacts of
// the conformance suites only. It stops there, so older nights' artifacts are
// never downloaded.
func NewestConformance(ctx context.Context, n int, branch, event string, warn io.Writer) ([]report.Run, error) {
	c, err := newClient(ctx)
	if err != nil {
		return nil, err
	}
	found, err := c.listRuns(n, branch, event)
	if err != nil {
		return nil, err
	}
	suites := ConformanceSuites()
	match := func(name string) bool {
		for _, s := range suites {
			if strings.HasPrefix(name, "dt-run-"+s+"-") {
				return true
			}
		}
		return false
	}
	for _, w := range found {
		runs, err := c.readRunFiltered(w, match, true, warn)
		if err != nil {
			return nil, err
		}
		slices.SortFunc(runs, func(a, b report.Run) int { return strings.Compare(a.Name, b.Name) })
		if HasConformance(runs) {
			return runs, nil
		}
	}
	return nil, nil
}

// Read is what Between read: the workflow runs, and the artifacts of theirs
// it skipped as gone or unreadable, each named on warn.
type Read struct{ Runs, Skipped int }

// Between reads the completed runs of the tests workflow on branch that
// started at or after since and before until, of event's runs only (every
// event but a pull request's when ""), oldest first; a cancelled run is left
// out. Of each run only the blocking cells' artifacts are read, each job's
// first attempt: a non-blocking cell never turns develop red and never posts
// its flakes. Each job's run goes to each as its artifact is read, named as
// CI names it, so a caller that only counts keeps no run.
//
// decision: one request lists the runs, and each run read costs one more for
// its artifacts' list and one for each artifact. The workflow token allows
// some 1,000 requests an hour, so a window is read run by run only where it
// holds few runs, as a week of the nightly's seven does; a week of merge
// runs, some 150 of 40 artifacts each, would take six times that.
func Between(ctx context.Context, branch, event string, since, until time.Time, each func(report.Run), warn io.Writer) (Read, error) {
	c, err := newClient(ctx)
	if err != nil {
		return Read{}, err
	}
	query := fmt.Sprintf("%s/actions/workflows/tests.yml/runs?branch=%s&status=completed&per_page=%d&created=%s",
		c.base, url.QueryEscape(cmp.Or(branch, "develop")), runsPerPage, url.QueryEscape(since.UTC().Format(time.RFC3339)+".."+until.UTC().Format(time.RFC3339)))
	if event != "" {
		query += "&event=" + url.QueryEscape(event)
	}
	var found []workflowRun
	for page, listed := 1, 0; ; page++ {
		var got struct {
			Total int           `json:"total_count"`
			Runs  []workflowRun `json:"workflow_runs"`
		}
		if err := c.getJSON(fmt.Sprintf("%s&page=%d", query, page), &got); err != nil {
			return Read{}, err
		}
		if got.Total > maxListed {
			return Read{}, fmt.Errorf("the window holds %d runs, more than the %d the list gives", got.Total, maxListed)
		}
		found = append(found, between(got.Runs, event, since, until)...)
		listed += len(got.Runs)
		if len(got.Runs) < runsPerPage || listed >= got.Total {
			break
		}
	}
	slices.SortFunc(found, func(a, b workflowRun) int { return a.CreatedAt.Compare(b.CreatedAt) })
	blocking := func(name string) bool { return strings.HasPrefix(name, "dt-run-") }
	var read Read
	for _, w := range found {
		skipped, err := c.eachRun(w, blocking, false, warn, each)
		if err != nil {
			return read, err
		}
		read.Runs++
		read.Skipped += skipped
	}
	return read, nil
}

// maxListed is the most runs the list of a workflow's runs gives for one
// filter, however many it holds.
const maxListed = 1000

// runsPerPage is the most workflow runs one page of the list holds.
const runsPerPage = 100

// between keeps the runs of a listed page that Between reads: of event, or of
// every event but a pull request's when event is "", not cancelled, and
// started at or after since and before until. The list's own filter takes
// both edges in, so a run started at until itself is left out here.
func between(runs []workflowRun, event string, since, until time.Time) []workflowRun {
	var kept []workflowRun
	for _, r := range runs {
		switch {
		case event != "" && r.Event != event, event == "" && r.Event == "pull_request":
		case r.Conclusion == "cancelled":
		case r.CreatedAt.Before(since), !r.CreatedAt.Before(until):
		default:
			kept = append(kept, r)
		}
	}
	return kept
}

// listRuns lists the last n completed runs of tests.yml on branch, newest
// first, skipping pull requests unless event names one and cancelled runs.
func (c *client) listRuns(n int, branch, event string) ([]workflowRun, error) {
	branch = url.QueryEscape(cmp.Or(branch, "develop"))
	query := fmt.Sprintf("%s/actions/workflows/tests.yml/runs?branch=%s&status=completed&per_page=100", c.base, branch)
	if event != "" {
		query += "&event=" + url.QueryEscape(event)
	}
	var found []workflowRun
	for page := 1; len(found) < n; page++ {
		var got struct {
			Runs []workflowRun `json:"workflow_runs"`
		}
		if err := c.getJSON(fmt.Sprintf("%s&page=%d", query, page), &got); err != nil {
			return nil, err
		}
		if len(got.Runs) == 0 {
			break
		}
		for _, r := range got.Runs {
			if (event != "" && r.Event == event || event == "" && r.Event != "pull_request") && r.Conclusion != "cancelled" && len(found) < n {
				found = append(found, r)
			}
		}
	}
	return found, nil
}

// Workflow returns the runs of one run of the tests workflow, by its ID, as
// CI returns a listed one's, whatever its branch and its event. A run that
// isn't there, or is still going, is an error.
func Workflow(ctx context.Context, suite string, id int64, warn io.Writer) ([]report.Run, error) {
	c, err := newClient(ctx)
	if err != nil {
		return nil, err
	}
	var w workflowRun
	if err := c.getJSON(fmt.Sprintf("%s/actions/runs/%d", c.base, id), &w); err != nil {
		return nil, err
	}
	if w.Status != "completed" {
		return nil, fmt.Errorf("run %d is %s, and its results are partial until it completes", id, w.Status)
	}
	return c.readRun(w, suite, warn)
}

// client asks the GitHub API of the repository history is about, with the
// token.
type client struct {
	ctx         context.Context
	base, token string
	http        *http.Client
}

func newClient(ctx context.Context) (*client, error) {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		return nil, errors.New("reading the runs' artifacts needs a token in GITHUB_TOKEN, as GITHUB_TOKEN=$(gh auth token)")
	}
	return &client{ctx, cmp.Or(os.Getenv("GITHUB_API_URL"), "https://api.github.com") + "/repos/" + cmp.Or(os.Getenv("GITHUB_REPOSITORY"), "cubbit/dittofs"), token, &http.Client{Timeout: 2 * time.Minute}}, nil
}

func (c *client) get(url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func (c *client) getJSON(url string, v any) error {
	data, err := c.get(url)
	if err == nil {
		err = json.Unmarshal(data, v)
	}
	return err
}

type workflowRun struct {
	ID         int64     `json:"id"`
	Event      string    `json:"event"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	HeadSHA    string    `json:"head_sha"`
	CreatedAt  time.Time `json:"created_at"`
}

// readRun reads the cells of one workflow run's artifacts, with suite only
// those of its cells, each job's run under the workflow run's name. An
// artifact that can't be read is skipped and warn says so.
func (c *client) readRun(w workflowRun, suite string, warn io.Writer) ([]report.Run, error) {
	prefix := "" // of the cells' names the artifacts read are for
	if suite != "" {
		prefix = suite + "-"
	}
	return c.readRunFiltered(w, func(name string) bool {
		return strings.HasPrefix(name, "dt-run-"+prefix) || strings.HasPrefix(name, "dt-non-blocking-"+prefix)
	}, false, warn)
}

func (c *client) readRunFiltered(w workflowRun, match func(string) bool, latest bool, warn io.Writer) ([]report.Run, error) {
	var runs []report.Run
	_, err := c.eachRun(w, match, latest, warn, func(r report.Run) { runs = append(runs, r) })
	return runs, err
}

// eachRun gives each the runs of w's artifacts whose names match, each job's
// as its artifact is read, under the workflow run's name, and returns how
// many of those artifacts it skipped: one that can't be read, as one gone or
// cut short, is skipped and warn says so.
func (c *client) eachRun(w workflowRun, match func(string) bool, latest bool, warn io.Writer, each func(report.Run)) (int, error) {
	type artifact struct {
		Name    string `json:"name"`
		Expired bool   `json:"expired"`
		URL     string `json:"archive_download_url"`
	}
	name := w.CreatedAt.UTC().Format("20060102T150405Z") + "-" + w.HeadSHA[:min(8, len(w.HeadSHA))]
	var artifacts []artifact
	for page, total := 1, 1; len(artifacts) < total; page++ {
		var got struct {
			Total     int        `json:"total_count"`
			Artifacts []artifact `json:"artifacts"`
		}
		if err := c.getJSON(fmt.Sprintf("%s/actions/runs/%d/artifacts?per_page=100&page=%d", c.base, w.ID, page), &got); err != nil {
			return 0, err
		}
		if len(got.Artifacts) == 0 {
			break
		}
		artifacts, total = append(artifacts, got.Artifacts...), got.Total
	}
	slices.SortStableFunc(artifacts, func(a, b artifact) int { return attemptOf(a.Name) - attemptOf(b.Name) })
	skipped := 0
	for _, a := range artifacts {
		if !match(a.Name) || !latest && attemptOf(a.Name) > 1 {
			continue
		}
		if a.Expired {
			_, _ = fmt.Fprintf(warn, "skipped the artifact %s of run %s: expired\n", a.Name, name)
			skipped++
			continue
		}
		data, err := c.get(a.URL)
		var jobs []report.Run
		if err == nil {
			jobs, err = jobRuns(a.Name, data, latest)
		}
		if err != nil {
			_, _ = fmt.Fprintf(warn, "skipped the artifact %s of run %s: %v\n", a.Name, name, err)
			skipped++
			continue
		}
		for _, r := range jobs {
			r.Name = name
			each(r)
		}
	}
	return skipped, nil
}

// attemptOf is the run attempt an artifact's name ends with, 1 when it
// doesn't say.
func attemptOf(name string) int {
	i := strings.LastIndexByte(name, '-')
	if i < 0 {
		return 1
	}
	n, err := strconv.Atoi(name[i+1:])
	if err != nil || n < 1 {
		return 1
	}
	return n
}

// jobRuns are the runs an artifact holds: a job's results directory, with
// the one run it made, unless it's a re-run's and latest is false.
func jobRuns(name string, data []byte, latest bool) ([]report.Run, error) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var runs []report.Run
	for _, f := range z.File {
		dir, file := path.Split(f.Name)
		if file != "summary.json" || strings.Count(dir, "/") != 1 || !latest && reRun.MatchString(strings.TrimSuffix(dir, "/")) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return nil, err
		}
		r, err := report.Parse(name+"/"+f.Name, data)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, nil
}
