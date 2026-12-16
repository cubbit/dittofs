// Package issues posts develop's runs to GitHub: the develop-status issue,
// which holds develop's failing set and is open while an entry of it alerts,
// an issue for each test that fails 2 runs in a row, an issue labelled flaky
// for each test that fails and then passes on a retry, which develop's set
// never holds, and a commit status for a run that doesn't run in a workflow,
// as the dedicated host's (docs/internals/rfcs/rfc-29-test-harness.md).
package issues

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cubbit/dittofs/test/harness/report"
)

// label marks the develop-status issue and each failing test's issue, and
// statusTitle names the develop-status issue. A failing test's issue is titled
// "CELL TEST fails on develop".
//
// decision: an issue is found by its label and its title. The label alone
// also marks the issues the earlier alarm opened and issues people label by
// hand. A test's title names its cell, as CTRF names a test by its suite, so a
// test failing in two cells has an issue in each.
const (
	label       = "develop-red"
	statusTitle = "develop is red"
)

// flakyLabels label a flaky test's issue, titled "flaky: TEST: WHAT FAILS", as
// .github/instructions/issue-opening.instructions.md asks of every flaky
// test's issue; flakyLabel finds it.
//
// decision: no area label, as nothing in a result names its area reliably; the
// person who triages the issue adds it with its priority.
var flakyLabels = []string{"bug", flakyLabel}

const flakyLabel = "flaky"

const (
	// maxFailing is the most new failing tests a tier run may have and still
	// post an issue for each: more means something systemic broke, and the
	// develop-status issue is the one place they go.
	maxFailing = 10
	// maxFlaky is the most flaky tests a tier run may have and still post an
	// issue for each: more means something systemic broke, such as a starved
	// machine.
	//
	// decision: past it the post says so on its output only, and counts the
	// run on no open issue either, since such a run's flakes tell more about
	// the machine than about the tests, and the develop-status issue holds only
	// what turns develop red. Give the count a place there if a run past it
	// goes unnoticed.
	maxFlaky = 10
	// maxEntries is the most entries the develop-status issue keeps.
	//
	// decision: 50 keep its body under the 65,536 characters GitHub allows
	// while an entry's cell and test names stay under 600 characters
	// together. A run with more broke something systemic: its job summaries
	// name the rest, and an entry left out counts its runs from 1 again.
	maxEntries = 50
	// maxLine is the most characters of a failing line a test's issue shows,
	// and maxTitle the most of a title, which GitHub refuses longer.
	//
	// decision: the failing line goes into a public issue's body, and a flaky
	// test's title, as the test printed it, unredacted: GitHub masks secrets in
	// a job's log only. That holds while no run that posts gives a test a
	// credential that outlives the run: the fixtures make theirs for the run,
	// dt keeps LocalStack's token from every process a cell starts, and a job's
	// own token expires with the job, before the post. Redact the line here
	// before a suite reads a lasting credential.
	maxLine  = 200
	maxTitle = 256
	// maxFlakyTitle is the most characters of a flaky test's issue's title.
	//
	// decision: the rules ask for about 80, and a test's name alone takes up
	// to 60 of them, which would leave the failing line a few words. A name
	// longer than the title is cut with it: the body records the name, which
	// is how dt finds the issue again.
	maxFlakyTitle = 100
	// marker begins the last run posted and the failing set, as JSON, in a
	// comment at the end of the develop-status issue's body, where the next
	// post reads them.
	marker = "<!-- dt failing set: "
	// flakyMarker begins what a flaky test's issue keeps for the next post, a
	// flake as JSON, in a comment in its body.
	flakyMarker = "<!-- dt flaky: "
	// perPage is the most issues the API lists a page, the most it allows.
	perPage = 100
)

// Client posts to a repository's issues through GitHub's REST API.
type Client struct {
	API   string // the API's root, such as https://api.github.com
	Repo  string // owner/name
	Token string // one that can write issues
	Log   string // where the runs' logs are, such as a workflow run's page; "" when nowhere public
	Run   string // the tier run posted, as its workflow run's ID; "" for the last run's name
}

// FromEnv is the client GitHub's environment variables give: the API at
// GITHUB_API_URL, the repository GITHUB_REPOSITORY, DittoFS's by default, the
// token GITHUB_TOKEN, which must be set, and as Run and Log the workflow run
// GITHUB_RUN_ID names, and its page.
func FromEnv() (Client, error) {
	c := Client{
		API:   cmp.Or(os.Getenv("GITHUB_API_URL"), "https://api.github.com"),
		Repo:  cmp.Or(os.Getenv("GITHUB_REPOSITORY"), "cubbit/dittofs"),
		Token: os.Getenv("GITHUB_TOKEN"),
	}
	if c.Token == "" {
		return Client{}, errors.New("posting needs a token that can write issues, in GITHUB_TOKEN")
	}
	if c.Run = os.Getenv("GITHUB_RUN_ID"); c.Run != "" {
		c.Log = os.Getenv("GITHUB_SERVER_URL") + "/" + c.Repo + "/actions/runs/" + c.Run
	}
	return c, nil
}

// statusBranches are the branches whose merge and nightly runs set a commit
// status: those a push to runs the merge tier on. Only develop's post.
var statusBranches = []string{"develop", "main"}

// Check sets the commit status name on r's commit, whose full hash is sha, as
// the API takes no shorter one: success when r passed, failure when a test or
// a cell failed, and error when r couldn't run, as dt's exit statuses 0, 1
// and any other say. Its description counts the tests that passed, those that
// turned the run red, known failures, the cells that failed with no test to
// name, and the cells not run. It refuses any run but the merge and nightly
// runs of statusBranches.
func (c Client) Check(ctx context.Context, r report.Run, sha, name string, out io.Writer) error {
	if !slices.Contains(statusBranches, r.Branch) || r.Tier != "merge" && r.Tier != "nightly" {
		return fmt.Errorf("run %s is %s's %s run: only the merge and nightly runs of %s set a commit status", r.Name, cmp.Or(r.Branch, "a detached checkout"), r.Tier, strings.Join(statusBranches, ", "))
	}
	state := "error"
	switch r.Exit {
	case 0:
		state = "success"
	case 1:
		state = "failure"
	}
	var passed, red, known, failed, notRun int
	for _, cell := range r.Cells {
		tests, alone := cell.Red()
		red += len(tests)
		switch {
		case cell.Result == report.NotRun:
			notRun++
		case alone:
			failed++
		}
		for _, t := range cell.Tests {
			switch {
			case t.Status == report.Passed:
				passed++
			case t.Grade == report.Known:
				known++
			}
		}
	}
	description := fmt.Sprintf("%d passed, %d new failures, %d known", passed, red, known)
	if failed > 0 {
		description += fmt.Sprintf(", %d cells failed", failed)
	}
	if notRun > 0 {
		description += fmt.Sprintf(", %d cells not run", notRun)
	}
	body := map[string]string{"state": state, "context": name, "description": description}
	if c.Log != "" {
		body["target_url"] = c.Log
	}
	if err := c.call(ctx, http.MethodPost, "/statuses/"+sha, body, nil); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "%s on %s: %s, %s\n", name, r.Commit, state, description)
	return nil
}

// entry is one member of develop's failing set: a test's new failure or
// unexpected pass, or a cell that failed with no test to name or didn't run,
// as Kind says; in how many of its cell's runs in a row; and the test's own
// issue, once it has one.
type entry struct {
	Cell  string `json:"cell"`
	Test  string `json:"test,omitempty"` // "" for the cell itself
	Kind  string `json:"kind"`           // new, unexpected_pass, failed or not run
	Runs  int    `json:"runs"`
	Issue int    `json:"issue,omitempty"`
}

type key struct{ cell, test, kind string }

func (e entry) key() key { return key{e.Cell, e.Test, e.Kind} }

// name is the entry's cell and test, as code.
func (e entry) name() string {
	return strings.TrimSpace(report.Code(e.Cell) + " " + report.Code(e.Test))
}

// alerts reports whether the entry makes develop red: every entry does but
// a cell that didn't run in only one run in a row.
func (e entry) alerts() bool { return e.Kind != report.NotRun || e.Runs >= 2 }

// entries are a cell's members of the failing set: what turns the run red in
// it, as dt run annotates it.
func entries(c report.Cell) []entry {
	tests, alone := c.Red()
	var out []entry
	for _, t := range tests {
		kind := report.New
		if t.Grade == report.UnexpectedPass {
			kind = report.UnexpectedPass
		}
		out = append(out, entry{Cell: c.Name, Test: t.Title(), Kind: kind})
	}
	if alone {
		out = append(out, entry{Cell: c.Name, Kind: c.Result})
	}
	return out
}

// next is the failing set after one tier run's cells, sorted with the
// alerting entries first, so a cut of it keeps them. A cell that ran
// replaces its entries with its own, each counting on from the old entry of
// its test and kind; one that didn't run keeps its tests' entries, since it
// says nothing of them, and counts its own; and the entries of cells the run
// doesn't have stay as they are, so a run of one tier never clears another's.
func next(old []entry, cells map[string]report.Cell) []entry {
	before := map[key]entry{}
	for _, e := range old {
		before[e.key()] = e
	}
	now := map[key]bool{}
	var set []entry
	for _, c := range cells {
		for _, e := range entries(c) {
			if now[e.key()] {
				continue // a name with several results in the cell
			}
			now[e.key()] = true
			e.Runs, e.Issue = before[e.key()].Runs+1, before[e.key()].Issue
			set = append(set, e)
		}
	}
	for _, e := range old {
		// A cell the run doesn't have is the zero cell, which didn't run.
		if c := cells[e.Cell]; !now[e.key()] && c.Result != report.Passed && c.Result != report.Failed {
			set = append(set, e)
		}
	}
	quiet := func(e entry) int {
		if e.alerts() {
			return 0
		}
		return 1
	}
	slices.SortFunc(set, func(a, b entry) int {
		return cmp.Or(quiet(a)-quiet(b), strings.Compare(a.Cell, b.Cell), strings.Compare(a.Test, b.Test), strings.Compare(a.Kind, b.Kind))
	})
	return set
}

// Post posts runs, the cells of one tier run of develop, as each CI job writes
// the run of its own cell; a cell in several runs, a job re-run by hand, counts
// from the last run by name, and a planned cell with no run, as one whose job
// died before it wrote its results, didn't run. The develop-status issue gets
// the failing set.
// Unless more than maxFailing tests failed anew, each new failure that has
// failed 2 runs in a row gets an issue of its own, or a comment on the one open
// for it, once: the develop-status issue links it from then on. Unless more
// than maxFlaky tests are flaky, each flaky test, one that failed and then
// passed on a retry, gets an issue of its own at once, or the one open for it
// counts the run; it stays out of the failing set, so develop stays green. A
// test's issue GitHub refuses doesn't stop the rest: Post returns its error
// with any other. Post refuses any run but develop's merge and nightly runs,
// and says on out what it posted. A re-run of a tier run already posted, the
// same Run, posts nothing: the run counts once.
func (c Client) Post(ctx context.Context, runs []report.Run, planned []string, out io.Writer) error {
	runs = slices.SortedFunc(slices.Values(runs), func(a, b report.Run) int { return strings.Compare(a.Name, b.Name) })
	cells := map[string]report.Cell{}
	var last report.Run
	for _, r := range runs {
		// decision: a run is develop's when its checkout was on the branch
		// develop, so a laptop's run of develop at merge or nightly would post
		// too, given --post and a token that can write issues.
		if r.Branch != "develop" || r.Tier != "merge" && r.Tier != "nightly" {
			return fmt.Errorf("run %s is %s's %s run: only develop's merge and nightly runs post", r.Name, cmp.Or(r.Branch, "a detached checkout"), r.Tier)
		}
		for _, cell := range r.Cells {
			cells[cell.Name] = cell
		}
		last = r
	}
	for _, name := range planned {
		if _, ok := cells[name]; !ok {
			cells[name] = report.Cell{Name: name, Result: report.NotRun}
		}
	}
	failing := map[key]report.Test{}
	for _, cell := range cells {
		for _, t := range cell.Tests {
			if t.NewFailure() {
				failing[key{cell.Name, t.Title(), report.New}] = t
			}
		}
	}

	labelled, err := c.labelled(ctx, label, "all")
	if err != nil {
		return err
	}
	var status *issue
	open := map[string]int{} // each open test issue's number, by title
	for i, is := range labelled {
		switch {
		case is.Title == statusTitle:
			if status == nil {
				status = &labelled[i]
			}
		case is.State == "open" && open[is.Title] == 0:
			open[is.Title] = is.Number
		}
	}
	id := cmp.Or(c.Run, last.Name)
	var old []entry
	if status != nil {
		was, err := failingSet(status.Body)
		if err != nil {
			return fmt.Errorf("issue #%d: %w", status.Number, err)
		}
		if was.Run == id {
			// decision: a re-run of a run already posted posts nothing, so it
			// can't count the run twice. A job re-run because its machine was
			// lost therefore leaves its cell's not-run entry until the cell's
			// next run.
			_, _ = fmt.Fprintf(out, "#%d: run %s is posted already\n", status.Number, id)
			return nil
		}
		old = was.Set
		if status.State != "open" {
			// decision: a closed issue keeps only its cells not run once.
			// dt closes it only when nothing else is left, so the rest were
			// closed by hand, which clears them: that is how an entry whose
			// cell is gone, renamed or no longer planned, leaves the set.
			old = slices.DeleteFunc(old, entry.alerts)
		}
	}
	set := next(old, cells)
	more := max(0, len(set)-maxEntries)
	set = set[:len(set)-more]

	var errs []error
	for i, e := range set {
		t, now := failing[e.key()]
		if !now || e.Runs < 2 || e.Issue != 0 || len(failing) > maxFailing {
			continue
		}
		title := cut(e.Cell+" "+e.Test+" fails on develop", maxTitle)
		text := c.issueText(fmt.Sprintf("%s in %s has failed %d runs in a row on develop.", report.Code(e.Test), report.Code(e.Cell), e.Runs), t, last)
		n, did := open[title], "commented"
		if n != 0 {
			err = c.call(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/comments", n), map[string]string{"body": text}, nil)
		} else {
			var created issue
			err = c.call(ctx, http.MethodPost, "/issues", map[string]any{"title": title, "body": text, "labels": []string{label}}, &created)
			n, did = created.Number, "opened"
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		set[i].Issue = n
		_, _ = fmt.Fprintf(out, "#%d: %s, %s\n", n, did, title)
	}
	errs = append(errs, c.postFlaky(ctx, cells, last, id, out))
	return errors.Join(append(errs, c.writeStatus(ctx, status, old, set, more, last, id, out))...)
}

// postFlaky gives each flaky test in cells an issue of its own, labelled
// flakyLabels, with the fields the rules for a flaky test's issue ask for, the
// commit, log and failing line of the attempt that failed. A test with an issue
// open already gets the run counted there instead: its Seen field links the
// latest run, while the text below the fields, which dt writes once, keeps the
// first run's log, and its Rate field counts the runs it flaked in. The body
// records the run that last posted to it, so a run counts once, and on an
// issue dt opened the test it opened it for, which finds the issue however its
// title was cut. That test never changes, so a subtest's flake counted on its
// test's issue leaves the issue its test's. A test flaky in several cells, or
// two tests of one name, count once, from the first cell, and the post says so
// on out.
//
// decision: a later flake edits the issue's body and never comments, since an
// edit notifies no one: the issue's opening is its one notice, so a test that
// flakes in every run can't flood its watchers or a channel that follows the
// label. Comment, once a day at most, if a flake recurring on an open issue
// goes unnoticed.
//
// decision: a flake GitHub refused isn't posted again for its run. While the
// develop-status issue names the run, a re-post stops before reaching here,
// so the test's next flake posts it.
//
// ponytail: lists every flaky issue, the closed ones too, 147 today, only to
// link a new issue to the test's last closed one. List the open ones, and
// search the closed ones by the test's name, once the listing slows the post.
func (c Client) postFlaky(ctx context.Context, cells map[string]report.Cell, last report.Run, id string, out io.Writer) error {
	flaky := map[string]flaked{} // by name: a test flaky in several cells is posted once, from the first
	var shared []string          // what the post says of each flake counted with another
	for _, name := range slices.Sorted(maps.Keys(cells)) {
		for _, f := range flakes(cells[name]) {
			if first, ok := flaky[f.Name]; ok {
				shared = append(shared, fmt.Sprintf("%s in %s: counted with %s in %s, one issue per name\n", f.Title(), name, first.Title(), first.cell))
				continue
			}
			f.cell = name
			flaky[f.Name] = f
		}
	}
	if len(flaky) > maxFlaky {
		_, _ = fmt.Fprintf(out, "%d tests are flaky, more than %d: something systemic broke, so none gets an issue\n", len(flaky), maxFlaky)
		return nil
	}
	if len(flaky) == 0 {
		return nil
	}
	for _, s := range shared {
		_, _ = io.WriteString(out, s)
	}
	labelled, err := c.labelled(ctx, flakyLabel, "all")
	if err != nil {
		return err
	}
	seen := "develop retry, " + cmp.Or(c.Log, "run "+last.Name)
	if last.Tier == "nightly" {
		seen = "nightly, " + cmp.Or(c.Log, "run "+last.Name)
	}
	today := "" // unknown for a run with no start
	if last.Start.Unix() > 0 {
		today = last.Start.UTC().Format(time.DateOnly)
	}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(flaky)) {
		// decision: a name that isn't valid UTF-8 gets no issue, and the post
		// says so on out, as no regexp can hold it to find the test's issue.
		// dt report never passes one: it reads its runs from summary.json,
		// whose JSON replaces such bytes with U+FFFD on write and on read, so
		// a script suite's test is posted under its name with them replaced.
		// Only a caller that builds its runs itself can pass one; replace the
		// bytes here too if one ever does.
		if !utf8.ValidString(name) {
			_, _ = fmt.Fprintf(out, "%q isn't valid UTF-8, so no issue can name it: its flake isn't posted\n", name)
			continue
		}
		f := flaky[name]
		is, recurs := naming(labelled, f.names())
		was, _, _, err := lastFlake(is.Body)
		did := "updated"
		switch {
		case err != nil:
			err = fmt.Errorf("#%d: %w, so run %s isn't counted there", is.Number, err, id)
		case is.Number == 0:
			title := cut("flaky: "+name+": "+cmp.Or(what(f.Message), "fails, then passes on a retry"), maxFlakyTitle)
			body := c.flakyBody(f, last, flake{Test: name, Run: id, Runs: 1, Since: today, Seen: seen}, recurs)
			err = c.call(ctx, http.MethodPost, "/issues", map[string]any{"title": title, "body": body, "labels": flakyLabels}, &is)
			did = "opened"
		case was.Run == id:
			_, _ = fmt.Fprintf(out, "#%d: run %s is posted already, %s\n", is.Number, id, is.Title)
			continue
		default:
			now := flake{Test: was.Test, Run: id, Runs: was.Runs + 1, Since: cmp.Or(was.Since, today), Seen: seen}
			is.Body = withFlake(setField(setField(is.Body, "Rate", was.rate(), now.rate()), "Seen", was.Seen, now.Seen), now)
			err = c.call(ctx, http.MethodPatch, fmt.Sprintf("/issues/%d", is.Number), map[string]string{"body": is.Body}, nil)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// The next test of this run whose issue this is finds the run in it.
		if i := slices.IndexFunc(labelled, func(o issue) bool { return o.Number == is.Number }); i >= 0 {
			labelled[i].Body = is.Body
		} else {
			labelled = append(labelled, is)
		}
		_, _ = fmt.Fprintf(out, "#%d: %s, %s\n", is.Number, did, is.Title)
	}
	return errors.Join(errs...)
}

// flaked is a flaky test to post, the cell it is posted from, and parent, the
// top-level test of a Go subtest, whose result the cell holds in the same
// package; "" for a top-level test or a script suite's.
type flaked struct {
	report.Test
	cell, parent string
}

// names are the tests whose issue is f's, in order: its own, then its parent's.
func (f flaked) names() []string {
	if f.parent == "" {
		return []string{f.Name}
	}
	return []string{f.Name, f.parent}
}

// flakes are c's flaky tests to post, each once. A Go test is flaky with each
// of its subtests that failed, as a retry runs the whole test again: the
// subtest stands for it when one failed alone, and the test when several did,
// as the rules title a flaky test's issue. A test whose name holds a / with no
// result for what comes before it, as a script suite's, stands for itself.
func flakes(c report.Cell) []flaked {
	groups := map[string][]report.Test{} // by package and top-level name
	var order []string
	for _, t := range c.Tests {
		if !t.Flaky {
			continue
		}
		top, _, _ := strings.Cut(t.Name, "/")
		k := strings.Join(append(slices.Clone(t.Suite), top), " ")
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], t)
	}
	var out []flaked
	for _, k := range order {
		g := groups[k]
		var leaves []report.Test
		for _, t := range g {
			sub := func(u report.Test) bool { return strings.HasPrefix(u.Name, t.Name+"/") }
			same := func(u report.Test) bool { return u.Name == t.Name }
			if !slices.ContainsFunc(g, sub) && !slices.ContainsFunc(leaves, same) {
				leaves = append(leaves, t)
			}
		}
		top, _, _ := strings.Cut(g[0].Name, "/")
		if i := slices.IndexFunc(g, func(t report.Test) bool { return t.Name == top }); i >= 0 && len(leaves) > 1 {
			leaves = g[i : i+1]
		}
		parent := ""
		if slices.ContainsFunc(c.Tests, func(t report.Test) bool { return t.Name == top && slices.Equal(t.Suite, g[0].Suite) }) {
			parent = top
		}
		for _, t := range leaves {
			f := flaked{Test: t, parent: parent}
			if t.Name == top {
				f.parent = ""
			}
			out = append(out, f)
		}
	}
	return out
}

// naming is the oldest open issue of issues that is the test's issue for the
// first of names that has one, and the number of the newest closed issue that
// is the issue of any of names, 0 when none is. An issue is the issue of each
// test it names and of their parent tests, so a subtest's flake counts on an
// issue any of its test's subtests has, and so does the test's own, and the
// test notifies once. The tests an issue names are the one its body records,
// as dt writes on an issue it opens, or else those its Test field names, or
// else, with no such field or one that names no test, those its title names,
// however a person worded either: a name with no letter, digit, _, ., - or /
// before it and no letter, digit, _, . or - after it, but a . that ends the
// line; or else the test whose name dt's own title cuts short. A record that
// doesn't parse counts as none here, so the Test field or the title finds the
// issue, and postFlaky leaves it with an error. An issue labelled develop-red
// is never one: it is a failing test's. Each of names is valid UTF-8, as a
// regexp holds nothing else: postFlaky checks the test's, and its parent's
// begins it, so that one is too.
//
// decision: a . after a name ends it only at the end of the line, as a full
// stop: inside a line it can go on a longer name, as TestX/v1.2 goes on
// TestX/v1.
//
// decision: a new issue recurs after the newest closed issue that would have
// counted the flake while open, so a subtest's names its test's or a
// sibling's, as its test's names a subtest's: the same test flaked there.
//
// decision: a test is known by its name alone, as neither an issue's title nor
// its record names a package or a suite. Two packages' or two suites' tests of
// one name share an issue, and a run counts on it once; so do a script suite's
// test dir/x and a test dir of any cell, as an issue that names dir/x is dir's
// too. No suite's names do so today: name the package or the suite in both if
// that happens.
//
// decision: anyone who can open an issue can label it flaky, through the
// flaky test's issue form, and choose its title, its Test field and the record
// in its body, so dt believes issues anyone opened. While one that names a
// test is open, the test's flakes count there and dt's own issue for it,
// the one notice, doesn't open; once its author breaks the record, the test
// isn't counted at all, and the post fails on it each run, which only the
// post job's log shows. That holds because such an issue notifies the label's
// followers when it opens, and closing it ends both: the test's next flake
// opens dt's own. Trust only issues dt or a member of the repository opened,
// by the issue's author_association, if an outsider's ever takes a test's
// flakes.
func naming(issues []issue, names []string) (open issue, closed int) {
	for _, n := range names {
		named := regexp.MustCompile(`(^|[^\w./-])` + regexp.QuoteMeta(n) + `(\.?$|[^\w.-])`)
		for _, is := range issues {
			f, _, _, _ := lastFlake(is.Body)
			switch {
			case is.hasLabel(label):
			case f.Test != "" && f.Test != n && !strings.HasPrefix(f.Test, n+"/"), f.Test == "" && !named.MatchString(cmp.Or(testField(is.Body), is.Title)) && !cutInName(is.Title, n):
			case is.State != "open":
				closed = max(closed, is.Number)
			case open.Number == 0 || is.Number < open.Number:
				open = is
			}
		}
		if open.Number != 0 {
			break
		}
	}
	return open, closed
}

// testField is the value of body's Test field, "" when it has none or the
// field names no test, so the title is read instead. A first word with no
// letter or digit and no ? or (, as -, *, +, •, > and -- are, is a list mark,
// skipped when another word follows. The field names no test when its next
// word, or its first when it has no mark:
//   - has no letter or digit, as ? does, so a field of marks alone names none;
//   - has a ( before its first letter or digit, as (see title) and
//     `(see title)` do, unless the parenthesis holds a Go test's name, as
//     (TestLstat) does;
//   - is unknown, n/a or none, in any case and without the marks around it,
//     as in `unknown` or n/a., which the flaky test's issue form allows;
//   - is the form's own TestName, left in place.
//
// A _ is a name's own, so it stays, and TestName_ names a test.
//
// decision: a field whose first word is TestName, n/a or none names no test,
// though a test could have that name: none has, and its issue would still be
// found by its title.
func testField(body string) string {
	_, line := field(body, "Test")
	value := strings.TrimSpace(strings.TrimPrefix(line, "Test: "))
	letterOrDigit := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	words := strings.Fields(value)
	// decision: any word of marks before the name is a list mark, so a name
	// after a bullet or a quote's > is read as one after a - is; not a ?,
	// which says the name isn't known, nor a (, which opens a note.
	if len(words) > 1 && !strings.ContainsFunc(words[0], letterOrDigit) && !strings.ContainsAny(words[0], "?(") {
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	first := strings.TrimFunc(words[0], func(r rune) bool { return !letterOrDigit(r) && r != '_' })
	// decision: a ( before the word's first letter or digit, quoted or
	// emphasized or not, opens a note, which names no test, so the title is
	// read, unless the note is a Go test's name, as (TestLstat) is. A note of
	// other words, as (see title) is, names none, though a script suite's test
	// could have such a name: its title still finds its issue.
	if i := strings.IndexFunc(words[0], letterOrDigit); i < 0 || (strings.Contains(words[0][:i], "(") && !goTest(first)) {
		return ""
	}
	placeholder := func(p string) bool { return strings.EqualFold(first, p) }
	if first == "TestName" || slices.ContainsFunc([]string{"unknown", "n/a", "none"}, placeholder) {
		return ""
	}
	return value
}

// goTest reports whether name is a Go test's name, as go test finds one, or
// a subtest's, whose part before its first / is: Test, then nothing or a
// rune that isn't a lowercase letter, and only letters, digits and _.
func goTest(name string) bool {
	top, _, _ := strings.Cut(name, "/")
	rest, ok := strings.CutPrefix(top, "Test")
	next, _ := utf8.DecodeRuneInString(rest)
	other := func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' }
	return ok && !unicode.IsLower(next) && !strings.ContainsFunc(rest, other)
}

// cutInName reports whether title is dt's own title for name's issue, cut
// inside the name, which the title's regexp then can't find.
func cutInName(title, name string) bool {
	kept, ok := strings.CutSuffix(title, " ...")
	return ok && len([]rune(title)) == maxFlakyTitle && strings.HasPrefix("flaky: "+name+": ", kept)
}

// fileLine is the file and line a Go test's failing line begins with.
var fileLine = regexp.MustCompile(`^[\w.-]+\.go:\d+: `)

// what is what a failing message says failed: its first line, without the
// file and line.
func what(message string) string {
	return fileLine.ReplaceAllString(report.FirstLine(message), "")
}

// flakyBody is a new flaky test's issue's body: the fields the rules ask for,
// one a line, so a script can read them, then the cell, the commit and the log
// it failed at, its failing line and the test's last issue closed before, when
// it had one; then fl, for the next post. As in issueText, nothing else, since
// issues are public.
//
// decision: the Test field holds the test's name as it is, unescaped, since
// the rules' scripts read it as it is; only test code that merged names a
// test, so no stranger's Markdown reaches it.
func (c Client) flakyBody(f flaked, last report.Run, fl flake, recurs int) string {
	test := f.Name
	if pkg := strings.Join(f.Suite, " "); pkg != "" {
		if rest, ok := strings.CutPrefix(pkg, "github.com/"+c.Repo); ok && (rest == "" || rest[0] == '/') {
			pkg = "." + rest
		}
		test += " (" + pkg + ")"
	}
	suite, _, _ := strings.Cut(f.cell, "/")
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "Test: %s\nSuite: %s\nSeen: %s\nRate: %s\nIntroduced by: unknown\nCause: unknown\n\n", test, suite, fl.Seen, fl.rate())
	_, _ = fmt.Fprintf(&b, "%s failed in %s at %s on develop (%s), then passed on a retry, so develop stayed green. The failing line:\n\n    %s\n\n",
		report.Code(f.Name), report.Code(f.cell), last.Commit, cmp.Or(c.Log, "run "+last.Name), cut(report.FirstLine(f.Message), maxLine))
	if recurs != 0 {
		_, _ = fmt.Fprintf(&b, "Recurs after #%d.\n\n", recurs)
	}
	b.WriteString("dt keeps Seen and Rate current: each later flake on develop updates them, and notifies no one.\n\n")
	b.WriteString(flakeMark(fl) + "\n")
	return b.String()
}

// flake is what a flaky test's issue records for the next post: the test dt
// opened it for, "" on an issue a person opened, the run that last posted to
// it, in how many runs the test flaked since when, "" when unknown, and the
// Seen value dt wrote last.
type flake struct {
	Test  string `json:"test"`
	Run   string `json:"run"`
	Runs  int    `json:"runs"`
	Since string `json:"since"`
	Seen  string `json:"seen"`
}

// rate is the Rate value f gives, "" before any run posted.
func (f flake) rate() string {
	var n string
	switch f.Runs {
	case 0:
		return ""
	case 1:
		n = "1 develop run"
	default:
		n = fmt.Sprintf("%d develop runs", f.Runs)
	}
	if f.Since == "" {
		return n
	}
	return n + " since " + f.Since
}

// field is body's field name, its first line "name: value" outside a fenced
// code block, as a person's log in an issue can hold such a line: where the
// line begins, -1 when body has none, and the line without its line end. A
// line that begins with ``` or ~~~ opens or closes a fence.
func field(body, name string) (int, string) {
	fenced := false
	for rest := body; rest != ""; {
		line, next, _ := strings.Cut(rest, "\n")
		line = strings.TrimSuffix(line, "\r")
		if mark := strings.TrimLeft(line, " "); strings.HasPrefix(mark, "```") || strings.HasPrefix(mark, "~~~") {
			fenced = !fenced
		} else if !fenced && strings.HasPrefix(line, name+": ") {
			return len(body) - len(rest), line
		}
		rest = next
	}
	return -1, ""
}

// setField sets the value of body's field name: now goes in place of was, what
// dt wrote there last, or after what a person wrote, so theirs stays. A body
// without the field gets it first.
func setField(body, name, was, now string) string {
	prefix := name + ": "
	start, line := field(body, name)
	if start < 0 {
		return prefix + now + "\n" + body
	}
	value := strings.TrimSpace(line[len(prefix):])
	switch {
	case was != "" && strings.Contains(value, was):
		value = strings.Replace(value, was, now, 1)
	case value == "":
		value = now
	default:
		value += "; " + now
	}
	return body[:start] + prefix + value + body[start+len(line):]
}

// flakeMark is the comment that keeps f in a body. JSON escapes < and >, so
// nothing in f ends the comment.
func flakeMark(f flake) string {
	data, _ := json.Marshal(f)
	return flakyMarker + string(data) + " -->"
}

// lastFlake is what body keeps for the next post, nothing when it keeps
// nothing, and where the comment that keeps it is: body[at:end], at -1 when
// there is none. It fails when the comment holds no flake, as one a person
// edited, rather than count from nothing again.
func lastFlake(body string) (f flake, at, end int, err error) {
	at = strings.LastIndex(body, flakyMarker)
	if at < 0 {
		return f, -1, -1, nil
	}
	data, _, ok := strings.Cut(body[at+len(flakyMarker):], " -->")
	if !ok {
		return f, -1, -1, nil
	}
	end = at + len(flakyMarker) + len(data) + len(" -->")
	if err := json.Unmarshal([]byte(data), &f); err != nil {
		return flake{}, at, end, fmt.Errorf("dt's record in its body doesn't parse: %w", err)
	}
	return f, at, end, nil
}

// withFlake is body keeping f: in place of the comment that kept the last
// one, so what a person wrote after it stays, or else at its end.
func withFlake(body string, f flake) string {
	if _, at, end, _ := lastFlake(body); at >= 0 {
		return body[:at] + flakeMark(f) + body[end:]
	}
	return strings.TrimRight(body, "\r\n") + "\n\n" + flakeMark(f) + "\n"
}

// writeStatus writes the failing set to the develop-status issue, creating the
// issue the first time: open while an entry alerts, else closed. While it
// stays open, a comment says how the alerting entries changed; opening and
// closing it notify by themselves.
func (c Client) writeStatus(ctx context.Context, is *issue, old, set []entry, more int, last report.Run, id string, out io.Writer) error {
	body := statusBody(posted{id, set}, more)
	wasOpen := is != nil && is.State == "open"
	if is == nil {
		if len(set) == 0 {
			return nil
		}
		// decision: the first post creates the issue, closed unless an entry
		// alerts, so a cell that didn't run once has a place to be
		// remembered. That notifies once.
		is = &issue{}
		if err := c.call(ctx, http.MethodPost, "/issues", map[string]any{"title": statusTitle, "body": body, "labels": []string{label}}, is); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "#%d: opened, %s\n", is.Number, statusTitle)
	}
	state := "closed"
	if slices.ContainsFunc(set, entry.alerts) {
		state = "open"
	}
	if is.Body != body || is.State != state {
		if err := c.call(ctx, http.MethodPatch, fmt.Sprintf("/issues/%d", is.Number), map[string]string{"body": body, "state": state}, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "#%d: updated, %s\n", is.Number, state)
	}
	if text := changes(old, set); wasOpen && state == "open" && text != "" {
		text = fmt.Sprintf("The failing set changed at %s (%s):\n\n%s", last.Commit, cmp.Or(c.Log, "run "+last.Name), text)
		if err := c.call(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/comments", is.Number), map[string]string{"body": text}, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "#%d: commented, the failing set changed\n", is.Number)
	}
	return nil
}

// posted is what the develop-status issue keeps for the next post: the run it
// last posted and the failing set.
type posted struct {
	Run string  `json:"run"`
	Set []entry `json:"set"`
}

// statusBody is the develop-status issue's body: whether develop is red, a
// table of the failing set, and p, for the next post. JSON escapes < and >, so
// nothing in it ends the comment that holds it.
func statusBody(p posted, more int) string {
	set := p.Set
	var b strings.Builder
	if slices.ContainsFunc(set, entry.alerts) {
		b.WriteString("develop is red.\n")
	} else {
		b.WriteString("develop is green.\n")
	}
	if len(set) > 0 {
		b.WriteString("\nA new failure or an unexpected pass alerts at once, a cell that didn't run on its second run in a row. A test failing 2 runs in a row gets an issue of its own.\n\n")
		b.WriteString("| Cell | Test | Grade | Runs in a row | Issue |\n|---|---|---|---|---|\n")
		for _, e := range set {
			link := ""
			if e.Issue != 0 {
				link = fmt.Sprintf("#%d", e.Issue)
			}
			_, _ = fmt.Fprintf(&b, "| %s | %s | %s | %d | %s |\n", report.Code(e.Cell), report.Code(e.Test), e.Kind, e.Runs, link)
		}
	}
	if more > 0 {
		_, _ = fmt.Fprintf(&b, "\nand %d more, not kept: the runs' job summaries name them.\n", more)
	}
	data, _ := json.Marshal(p)
	_, _ = fmt.Fprintf(&b, "\n%s%s -->\n", marker, data)
	return b.String()
}

// failingSet is what body keeps for the next post, nothing when it keeps
// nothing.
func failingSet(body string) (posted, error) {
	var p posted
	at := strings.LastIndex(body, marker)
	if at < 0 {
		return p, nil
	}
	data, _, _ := strings.Cut(body[at+len(marker):], " -->")
	if err := json.Unmarshal([]byte(data), &p); err != nil {
		return p, fmt.Errorf("the failing set in its body: %w", err)
	}
	return p, nil
}

// changes lists how the alerting entries changed from old to set, "" when
// they didn't.
func changes(old, set []entry) string {
	alerting := func(set []entry) map[key]bool {
		m := map[key]bool{}
		for _, e := range set {
			m[e.key()] = e.alerts()
		}
		return m
	}
	was, is := alerting(old), alerting(set)
	var b strings.Builder
	for _, e := range set {
		if e.alerts() && !was[e.key()] {
			_, _ = fmt.Fprintf(&b, "- now failing: %s, %s\n", e.name(), e.Kind)
		}
	}
	for _, e := range old {
		if e.alerts() && !is[e.key()] {
			_, _ = fmt.Fprintf(&b, "- no longer failing: %s, %s\n", e.name(), e.Kind)
		}
	}
	return b.String()
}

// issueText is what a test's issue and each comment on it say: head, which
// names the test, then the commit, where the logs are and t's failing line, and
// nothing else, since issues are public. The line is an indented code block,
// which Markdown shows as it is.
func (c Client) issueText(head string, t report.Test, last report.Run) string {
	line := cut(report.FirstLine(t.Message), maxLine)
	return fmt.Sprintf("%s\n\n- Commit: %s\n- Log: %s\n\nThe failing line:\n\n    %s\n",
		head, last.Commit, cmp.Or(c.Log, "run "+last.Name), line)
}

// cut keeps s to n characters, and says when it dropped the rest.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-4]) + " ..."
	}
	return s
}

// issue is an issue as GitHub's API gives it, with the fields Post reads.
type issue struct {
	Number      int                     `json:"number"`
	Title       string                  `json:"title"`
	State       string                  `json:"state"`
	Body        string                  `json:"body"`
	Labels      []struct{ Name string } `json:"labels"`
	PullRequest *struct{}               `json:"pull_request,omitempty"` // set when it is a pull request
}

// hasLabel says whether is is labelled name.
func (is issue) hasLabel(name string) bool {
	return slices.ContainsFunc(is.Labels, func(l struct{ Name string }) bool { return l.Name == name })
}

// labelled lists every issue labelled name in state: open, closed or all. The
// API lists pull requests among them, which it leaves out.
func (c Client) labelled(ctx context.Context, name, state string) ([]issue, error) {
	var all []issue
	for page := 1; ; page++ {
		var got []issue
		if err := c.call(ctx, http.MethodGet, fmt.Sprintf("/issues?labels=%s&state=%s&per_page=%d&page=%d", name, state, perPage, page), nil, &got); err != nil {
			return nil, err
		}
		all = append(all, slices.DeleteFunc(slices.Clone(got), func(is issue) bool { return is.PullRequest != nil })...)
		if len(got) < perPage {
			return all, nil
		}
	}
}

// call sends in, as JSON, to path in the repository, and decodes the answer
// into out unless out is nil.
//
// decision: a 5xx is sent once more, for GitHub's passing outages, and
// nothing else is. A create the first attempt made anyway is then made twice,
// rare enough to close the second by hand.
func (c Client) call(ctx context.Context, method, path string, in, out any) error {
	var data []byte
	if in != nil {
		var err error
		if data, err = json.Marshal(in); err != nil {
			return err
		}
	}
	send := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, c.API+"/repos/"+c.Repo+path, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		req.Header.Set("Accept", "application/vnd.github+json")
		return http.DefaultClient.Do(req)
	}
	resp, err := send()
	if err == nil && resp.StatusCode >= 500 {
		_ = resp.Body.Close()
		resp, err = send()
	}
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %s %s", method, path, resp.Status, bytes.TrimSpace(msg))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
