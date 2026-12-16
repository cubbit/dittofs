package quality

import (
	"errors"
	"strings"
	"testing"
)

// The week reported ends when asked, and the week before ends where it
// starts; a time at a week's start is in it, one at its end is not.
func TestWeeks(t *testing.T) {
	this, last := Weeks(at(t, "2026-12-19T04:37:00Z"))
	if !this.Start.Equal(at(t, "2026-12-12T04:37:00Z")) || !this.End.Equal(at(t, "2026-12-19T04:37:00Z")) ||
		!last.Start.Equal(at(t, "2026-12-05T04:37:00Z")) || !last.End.Equal(this.Start) {
		t.Errorf("Weeks = %v, %v; want 12 to 19 Dec 04:37, then 5 to 12 Dec 04:37", this, last)
	}
	for when, want := range map[string]bool{
		"2026-12-12T04:37:00Z": true,
		"2026-12-19T04:36:59Z": true,
		"2026-12-19T04:37:00Z": false,
		"2026-12-12T04:36:59Z": false,
	} {
		if got := this.Holds(at(t, when)); got != want {
			t.Errorf("Holds(%s) = %v, want %v", when, got, want)
		}
	}
	if got := this.search(); got != "2026-12-12T04:37:00Z..2026-12-19T04:37:00Z" {
		t.Errorf("search = %q", got)
	}
}

// A change is up or down by the difference of the values shown, or same
// when they show alike.
func TestDelta(t *testing.T) {
	for _, c := range []struct {
		now, then float64
		digits    int
		unit      string
		want      string
	}{
		{329, 330, 0, "", "down 1"},
		{321, 318, 0, "", "up 3"},
		{35, 35, 0, "", "same"},
		{1.0, 2.5, 1, "", "down 1.5"},
		{2.04, 2.01, 1, "", "same"},
		{0.118, 0.2, 2, " points", "down 0.08 points"},
		{10.0049, 9.9951, 2, " points", "same"},
		{10.006, 9.994, 2, " points", "up 0.02 points"},
		{25, 0, 2, " points", "up 25.00 points"},
	} {
		if got := delta(c.now, c.then, c.digits, c.unit); got != c.want {
			t.Errorf("delta(%v, %v, %d) = %q, want %q", c.now, c.then, c.digits, got, c.want)
		}
	}
	if got := comma(1234567); got != "1,234,567" {
		t.Errorf("comma(1234567) = %q", got)
	}
}

// summary is a week of every figure, and the week before.
func summary(t *testing.T) Summary {
	this, last := Weeks(at(t, "2026-12-19T04:37:00Z"))
	review := func(author, commit string) Review { return Review{Author: author, Commit: commit} }
	return Summary{
		This: Week{
			Window: this,
			Flakes: Flakes{Runs: 7, Skipped: 2, Results: 15230, Failed: 3, Flaky: 15},
			PRs: []PR{
				{Number: 9001, Title: `Revert "feat(x): y"`, Author: "a", Reviews: []Review{review("b", "c1")}},
				{Number: 9002, Title: "feat(x): y", Author: "a", Reviews: []Review{review("b", "c1"), review("a", "c1"), review("b", "c2")}},
				{Number: 9003, Title: "fix(z): w", Author: "b", Reviews: []Review{review("a", "c3"), review("c", "c3"), {Author: "review-bot", Bot: true, Commit: "c4"}}},
				{Number: 9004, Title: "docs: d", Author: "c"},
			},
			Bugs:      []Bug{{Number: 1, Flaky: true, FixedBy: 9002}, {Number: 2, FixedBy: 9003}, {Number: 3, Flaky: true}},
			Commit:    "a5af228fa9c8e1b2d3f4a5b6c7d8e9f0a1b2c3d4",
			Baselines: Baselines{Nolint: 35, Exclusions: 329, Sleeps: 397, Skips: 321, Known: 210, ExpectedSkips: 12, Quarantined: 1},
		},
		Last: Week{
			Window: last,
			Flakes: Flakes{Runs: 7, Results: 15000, Failed: 10, Flaky: 20},
			PRs: []PR{
				{Number: 8001, Title: "feat(a): b", Author: "a", Reviews: []Review{review("b", "d1"), review("b", "d2")}},
				{Number: 8002, Title: "fix(a): c", Author: "b", Reviews: []Review{review("a", "d3"), review("a", "d4"), review("c", "d5")}},
			},
			Bugs:      []Bug{{Number: 4, FixedBy: 8002}},
			Commit:    "1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e",
			Baselines: Baselines{Nolint: 35, Exclusions: 330, Sleeps: 400, Skips: 318, Known: 215, ExpectedSkips: 12, Quarantined: 1},
		},
	}
}

// The report gives each figure this week, what it is made of, and last
// week's beside it with the change; the baselines give the commits they were
// counted at and each count's change. A part that wasn't read says so in its
// place, with why at the end, once per part and week, and the rest is
// written as when everything was read.
func TestWrite(t *testing.T) {
	read := summary(t)
	broken := summary(t)
	token := errors.New("reading the runs' artifacts needs a token in GITHUB_TOKEN, as GITHUB_TOKEN=$(gh auth token)")
	broken.This.FlakesErr, broken.Last.FlakesErr = token, token
	broken.This.PRsErr = errors.New("POST https://api.github.com/graphql: 502 Bad Gateway\n<html>the gateway's page</html>")
	broken.Last.BaselinesErr = errors.New("no commit on HEAD before 2026-12-12T04:37:00Z: fetch its history")
	for _, c := range []struct {
		name, format string
		s            Summary
		want         string
	}{
		{"everything read", "slack", read, `*Weekly quality: 12 Dec 2026 04:37 to 19 Dec 2026 04:37 UTC, beside the week before*
Flaky tests: 0.12%, 3 failed and 15 passed only on a retry, of 15,230 results in 7 nightly runs, 2 artifacts not read (last week 0.20%, down 0.08 points)
Reverts: 25.00%, 1 of 4 merged pull requests: #9001 (last week 0.00%, up 25.00 points)
Review rounds per merged pull request: 1.0, median 1, over 4 merged pull requests (last week 2.5, down 1.5)
Bugs found after merge: 2, 1 flaky (last week 1, up 1)
Baselines at a5af228fa9, last week at 1b2c3d4e5f:
//nolint directives: 35 (same)
Lint exclusion rules: 329 (down 1)
time.Sleep calls in tests: 397 (down 3)
Skip calls in tests: 321 (up 3)
Known failures: 210 (down 5)
Expected skips: 12 (same)
Quarantined tests: 1 (same)
`},
		{"everything read", "md", read, "**Weekly quality: 12 Dec 2026 04:37 to 19 Dec 2026 04:37 UTC, beside the week before**\n\n" +
			"| Figure | This week | Last week | Change |\n| --- | ---: | ---: | --- |\n" +
			"| Flaky tests: the nightly runs' results that failed or passed only on a retry | 0.12% (3 failed and 15 passed only on a retry, of 15,230 results in 7 nightly runs, 2 artifacts not read) | 0.20% (10 failed and 20 passed only on a retry, of 15,000 results in 7 nightly runs) | down 0.08 points |\n" +
			"| Reverts: the merged pull requests that revert one | 25.00% (1 of 4 merged pull requests: #9001) | 0.00% (0 of 2 merged pull requests) | up 25.00 points |\n" +
			"| Review rounds per merged pull request: the commits someone other than its author, and not a bot, reviewed | 1.0 (median 1, over 4 merged pull requests) | 2.5 (median 2.5, over 2 merged pull requests) | down 1.5 |\n" +
			"| Bugs found after merge: the bug issues a merged pull request closed | 2 (1 flaky) | 1 (0 flaky) | up 1 |\n" +
			"| `//nolint` directives | 35 | 35 | same |\n" +
			"| Lint exclusion rules | 329 | 330 | down 1 |\n" +
			"| `time.Sleep` calls in tests | 397 | 400 | down 3 |\n" +
			"| Skip calls in tests | 321 | 318 | up 3 |\n" +
			"| Known failures | 210 | 215 | down 5 |\n" +
			"| Expected skips | 12 | 12 | same |\n" +
			"| Quarantined tests | 1 | 1 | same |\n" +
			"\nBaselines at `a5af228fa9`, last week at `1b2c3d4e5f`.\n"},
		{"parts not read", "slack", broken, `*Weekly quality: 12 Dec 2026 04:37 to 19 Dec 2026 04:37 UTC, beside the week before*
Flaky tests: not read (last week not read)
Reverts: not read (last week 0.00%)
Review rounds per merged pull request: not read (last week 2.5)
Bugs found after merge: 2, 1 flaky (last week 1, up 1)
Baselines at a5af228fa9, last week not counted:
//nolint directives: 35 (last week not read)
Lint exclusion rules: 329 (last week not read)
time.Sleep calls in tests: 397 (last week not read)
Skip calls in tests: 321 (last week not read)
Known failures: 210 (last week not read)
Expected skips: 12 (last week not read)
Quarantined tests: 1 (last week not read)
The nightly runs of this week were not read: reading the runs' artifacts needs a token in GITHUB_TOKEN, as GITHUB_TOKEN=$(gh auth token)
The nightly runs of last week were not read: reading the runs' artifacts needs a token in GITHUB_TOKEN, as GITHUB_TOKEN=$(gh auth token)
The merged pull requests of this week were not read: POST https://api.github.com/graphql: 502 Bad Gateway
The baselines of last week were not read: no commit on HEAD before 2026-12-12T04:37:00Z: fetch its history
`},
	} {
		t.Run(c.name+" as "+c.format, func(t *testing.T) {
			var b strings.Builder
			if err := c.s.Write(&b, c.format); err != nil {
				t.Fatal(err)
			}
			if got := b.String(); got != c.want {
				t.Errorf("Write %s:\n%s\nwant:\n%s", c.format, got, c.want)
			}
		})
	}
	if err := read.Write(&strings.Builder{}, "text"); err == nil {
		t.Error("Write as text succeeded, want an error naming md and slack")
	}
}

// An error's text in the Slack report can't open a link or a mention, and a
// long one is cut.
func TestWriteEscapesErrors(t *testing.T) {
	s := summary(t)
	s.This.BugsErr = errors.New("<!channel> & " + strings.Repeat("x", 2*maxError))
	var b strings.Builder
	if err := s.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	if strings.Contains(got, "<!channel>") || !strings.Contains(got, "&lt;!channel&gt; &amp; ") {
		t.Errorf("the error reached Slack unescaped:\n%s", got)
	}
	if strings.Contains(got, strings.Repeat("x", maxError)) {
		t.Errorf("the error wasn't cut to %d characters:\n%s", maxError, got)
	}
}
