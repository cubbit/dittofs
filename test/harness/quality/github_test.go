package quality

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// The files under testdata are GitHub's answers to the queries this package
// sends, recorded with gh api graphql on 16 Dec 2026 and only indented since.
// Some ask for smaller pages than the client does, to record a next page:
// merged-8155-first-5-reviews.json asks mergedQuery for 5 reviews a pull
// request, the bugs pages ask bugsQuery for 4 issues a page, and
// issues-2026-first-1.json asks it for 1 issue of every issue closed in
// 2026, a search that finds more than 1,000.
func answer(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A merged pull request's rounds are the distinct commits reviewed by someone
// other than its author and not by a bot, so the author's replies to threads
// and a bot's review of a commit no person reviewed add none. On 15 Dec 2026
// between 09:00 and 10:00 UTC six pull requests merged; on 13 Oct 2026
// between 07:00 and 16:00 eight did, some of them reviewed by a bot.
func TestParseMergedRounds(t *testing.T) {
	for _, c := range []struct {
		file   string
		rounds map[int]int
	}{
		{"merged-2026-12-15.json", map[int]int{8230: 1, 8223: 1, 8221: 3, 8193: 2, 8192: 3, 8155: 6}},
		{"merged-2026-10-13.json", map[int]int{3088: 2, 3087: 1, 3085: 1, 3084: 1, 3054: 1, 3053: 1, 3049: 0, 2936: 3}},
	} {
		t.Run(c.file, func(t *testing.T) {
			p, err := parseMerged(answer(t, c.file))
			if err != nil {
				t.Fatal(err)
			}
			if p.found != len(c.rounds) || p.next != "" || len(p.items) != len(c.rounds) {
				t.Fatalf("parseMerged: %d pull requests of %d found, next %q; want %d of %d, no next page", len(p.items), p.found, p.next, len(c.rounds), len(c.rounds))
			}
			for _, pr := range p.items {
				want, ok := c.rounds[pr.Number]
				if !ok {
					t.Errorf("parseMerged read #%d, which the answer doesn't hold", pr.Number)
					continue
				}
				if got := pr.Rounds(); got != want {
					t.Errorf("#%d by %s: %d rounds over %d reviews, want %d", pr.Number, pr.Author, got, len(pr.Reviews), want)
				}
				if pr.moreReviews != "" {
					t.Errorf("#%d: reviews go on from %q, want all read", pr.Number, pr.moreReviews)
				}
			}
		})
	}
}

// A pull request whose reviews go on past the page it came with says where
// they go on from, and the reviews read from there make up the rest: one
// merged on 15 Dec 2026, read 5 reviews at a time and then the 46 left, has
// the 6 rounds it has when all 51 come at once.
func TestParseMergedReviewsGoOn(t *testing.T) {
	p, err := parseMerged(answer(t, "merged-8155-first-5-reviews.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.items) != 1 || p.items[0].Number != 8155 {
		t.Fatalf("parseMerged read %+v, want #8155 alone", p.items)
	}
	pr := p.items[0]
	if len(pr.Reviews) != 5 || pr.moreReviews == "" {
		t.Fatalf("#8155: %d reviews, going on from %q; want 5 and a cursor", len(pr.Reviews), pr.moreReviews)
	}
	rest, next, err := parseReviews(answer(t, "reviews-8155-rest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 46 || next != "" {
		t.Fatalf("parseReviews: %d reviews, next %q; want 46 and no more", len(rest), next)
	}
	pr.Reviews = append(pr.Reviews, rest...)
	if got := pr.Rounds(); got != 6 {
		t.Errorf("#8155 read in two pages: %d rounds, want 6", got)
	}
}

// A revert is a pull request whose title's first word is revert. Of the two
// merged pull requests whose titles hold the word, the one titled "Revert
// <number>: ..." is one, and the one that re-applies what a commit reverted
// is not.
func TestRevert(t *testing.T) {
	p, err := parseMerged(answer(t, "merged-revert-titles.json"))
	if err != nil {
		t.Fatal(err)
	}
	var reverts []int
	for _, pr := range p.items {
		if pr.Revert() {
			reverts = append(reverts, pr.Number)
		}
	}
	if len(p.items) != 2 || !slices.Equal(reverts, []int{849}) {
		t.Errorf("of %d pull requests, reverts %v; want #849 of 2", len(p.items), reverts)
	}
	for _, c := range []struct {
		title string
		want  bool
	}{
		{`Revert "fix(smb): honour CREATE AllocationSize"`, true},
		{"revert(engine): drop the spare pool", true},
		{"revert: drop the spare pool", true},
		{"Reverted the spare pool, then fixed it", false},
		{"fix(smb): re-apply the gates a revert dropped", false},
		{`Revert "Revert "fix(smb): honour CREATE AllocationSize""`, false},
	} {
		if got := (PR{Title: c.title}).Revert(); got != c.want {
			t.Errorf("Revert of %q = %v, want %v", c.title, got, c.want)
		}
	}
}

// A bug is fixed by the merged pull request that closed it last, and is
// flaky when labelled so. On 14 Dec 2026 between 08:00 and 11:00 UTC six bug
// issues closed: five by a merged pull request, four of them flaky, and one,
// flaky too, by hand. Read 4 to a page, the two pages hold the same.
func TestParseBugs(t *testing.T) {
	want := []Bug{
		{Number: 8114, ClosedAt: at(t, "2026-12-14T10:06:29Z"), Flaky: true, FixedBy: 8122},
		{Number: 8091, ClosedAt: at(t, "2026-12-14T10:40:20Z"), Flaky: true, FixedBy: 8099},
		{Number: 8068, ClosedAt: at(t, "2026-12-14T10:49:10Z"), Flaky: true, FixedBy: 8096},
		{Number: 8059, ClosedAt: at(t, "2026-12-14T09:53:28Z"), FixedBy: 8057},
		{Number: 8003, ClosedAt: at(t, "2026-12-14T10:06:29Z"), Flaky: true, FixedBy: 8101},
		{Number: 7996, ClosedAt: at(t, "2026-12-14T09:09:11Z"), Flaky: true},
	}
	p, err := parseBugs(answer(t, "bugs-2026-12-14.json"))
	if err != nil {
		t.Fatal(err)
	}
	same := func(a, b Bug) bool {
		return a.Number == b.Number && a.ClosedAt.Equal(b.ClosedAt) && a.Flaky == b.Flaky && a.FixedBy == b.FixedBy
	}
	if !slices.EqualFunc(p.items, want, same) || p.found != 6 || p.next != "" {
		t.Errorf("parseBugs: %+v of %d, next %q; want %+v of 6, no next page", p.items, p.found, p.next, want)
	}
	first, err := parseBugs(answer(t, "bugs-2026-12-14-page-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := parseBugs(answer(t, "bugs-2026-12-14-page-2.json"))
	if err != nil {
		t.Fatal(err)
	}
	if first.next == "" || second.next != "" {
		t.Errorf("pages' next: %q, then %q; want a cursor, then none", first.next, second.next)
	}
	if got := append(first.items, second.items...); !slices.EqualFunc(got, want, same) {
		t.Errorf("two pages: %+v, want %+v", got, want)
	}
	fixed, flaky := Week{Bugs: p.items}.Fixed()
	if fixed != 5 || flaky != 4 {
		t.Errorf("Fixed: %d, %d flaky; want 5, 4 flaky", fixed, flaky)
	}

	// A label's name is matched as GitHub matches it, whatever its case.
	renamed, err := parseBugs([]byte(strings.ReplaceAll(string(answer(t, "bugs-2026-12-14.json")), `"name": "flaky"`, `"name": "Flaky"`)))
	if err != nil || !slices.EqualFunc(renamed.items, want, same) {
		t.Errorf("parseBugs with the label written Flaky: %+v, %v; want %+v", renamed.items, err, want)
	}
}

// An answer that carries errors, as one to a query GitHub refuses, is an
// error with their messages, whatever data it holds.
func TestParseErrors(t *testing.T) {
	body := answer(t, "error.json")
	if _, err := parseMerged(body); err == nil || !strings.Contains(err.Error(), "Field must have selections") {
		t.Errorf("parseMerged of an error answer: %v, want its message", err)
	}
	if _, err := parseBugs(body); err == nil || !strings.Contains(err.Error(), "Field must have selections") {
		t.Errorf("parseBugs of an error answer: %v, want its message", err)
	}
	if _, _, err := parseReviews(body); err == nil || !strings.Contains(err.Error(), "Field must have selections") {
		t.Errorf("parseReviews of an error answer: %v, want its message", err)
	}
}

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A review whose commit is gone is a round of its own, and when the author's
// account is gone, a reviewer whose account is gone too is still a reviewer.
func TestRoundsUnknown(t *testing.T) {
	for _, c := range []struct {
		name string
		pr   PR
		want int
	}{
		{"two reviews of commits gone", PR{Author: "a", Reviews: []Review{{Author: "b"}, {Author: "c"}, {Author: "b", Commit: "c1"}}}, 3},
		{"the author's account gone", PR{Reviews: []Review{{Author: "", Commit: "c1"}, {Author: "b", Commit: "c2"}, {Author: "b", Commit: "c2"}}}, 2},
	} {
		if got := c.pr.Rounds(); got != c.want {
			t.Errorf("%s: %d rounds, want %d", c.name, got, c.want)
		}
	}
}

// The client asks GitHub's GraphQL API with the token, one search page after
// another from the cursor each gives, follows a pull request's reviews past
// its first page, keeps only what the window holds, and refuses a search
// that finds more than it can list. A refused query and an error status are
// errors. Its answers are the recorded ones the parsers are tested on.
func TestClient(t *testing.T) {
	var asked []string // each search's query, and each reviews read's pull request and cursor
	// decision: this server answers recorded JSON in GitHub's place, as
	// history's tests do, so the test proves what the client asks for and
	// does with those answers, not that GitHub answers so.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" || r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "not a GraphQL request with the token", http.StatusUnauthorized)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		q, _ := req.Variables["q"].(string)
		after, _ := req.Variables["after"].(string)
		var file string
		switch {
		case req.Query == reviewsQuery:
			asked = append(asked, "reviews "+req.Variables["owner"].(string)+"/"+req.Variables["name"].(string)+" "+jsonText(req.Variables["number"])+" "+after)
			file = "reviews-8155-rest.json"
		case strings.Contains(q, "base:down"):
			http.Error(w, "the gateway's page", http.StatusBadGateway)
			return
		case strings.Contains(q, "base:broken"):
			file = "error.json"
		case after != "" && after != "Y3Vyc29yOjQ=":
			http.Error(w, "no recorded page after "+after, http.StatusNotFound)
			return
		case req.Query == mergedQuery && strings.Contains(q, "base:develop"):
			file = "merged-2026-12-15.json"
		case req.Query == mergedQuery && strings.Contains(q, "base:release"):
			file = "merged-8155-first-5-reviews.json"
		case req.Query == bugsQuery && strings.Contains(q, "closed:2026-01-01"):
			file = "issues-2026-first-1.json"
		case req.Query == bugsQuery && after == "":
			file = "bugs-2026-12-14-page-1.json"
		case req.Query == bugsQuery && after == "Y3Vyc29yOjQ=":
			file = "bugs-2026-12-14-page-2.json"
		default:
			http.Error(w, "no recorded answer", http.StatusNotFound)
			return
		}
		if req.Query != reviewsQuery {
			asked = append(asked, q+" after "+after)
		}
		_, _ = w.Write(answer(t, file))
	}))
	defer srv.Close()
	t.Setenv("GITHUB_GRAPHQL_URL", srv.URL+"/graphql")
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	t.Setenv("GITHUB_TOKEN", "tok")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	window := func(start, end string) Window { return Window{at(t, start), at(t, end)} }
	numbers := func(prs []PR) []int {
		var n []int
		for _, p := range prs {
			n = append(n, p.Number)
		}
		return n
	}

	// Of the six merged from 09:00 to 10:00, the three before 09:30.
	asked = nil
	prs, err := c.Merged(ctx, "develop", window("2026-12-15T09:00:00Z", "2026-12-15T09:30:00Z"))
	if err != nil || !slices.Equal(numbers(prs), []int{8223, 8192, 8155}) {
		t.Errorf("Merged before 09:30: %v, %v; want 8223, 8192, 8155", numbers(prs), err)
	}
	if want := []string{"repo:o/r is:pr is:merged base:develop merged:2026-12-15T09:00:00Z..2026-12-15T09:30:00Z after "}; !slices.Equal(asked, want) {
		t.Errorf("asked %q, want %q", asked, want)
	}

	// The reviews past the first five are read from where they go on.
	asked = nil
	prs, err = c.Merged(ctx, "release", window("2026-12-15T09:00:00Z", "2026-12-15T10:00:00Z"))
	if err != nil || len(prs) != 1 || len(prs[0].Reviews) != 51 || prs[0].Rounds() != 6 {
		t.Errorf("Merged with reviews past a page: %+v, %v; want 8155 with 51 reviews, 6 rounds", prs, err)
	}
	if len(asked) != 2 || asked[1] != "reviews o/r 8155 Y3Vyc29yOnYyOpO0MjAyNi0xMi0xNFQxNTowNjoxNVq0MjAyNi0xMi0xNFQxNTowNjoxNVrPAAAAAXl9WTE=" {
		t.Errorf("asked %q, want the search, then 8155's reviews from the first page's cursor", asked)
	}

	// Two pages of bugs, the second asked from the first's cursor, and of the
	// six closed from 08:00 to 11:00, the four from 09:30 to 10:45.
	asked = nil
	bugs, err := c.Bugs(ctx, window("2026-12-14T09:30:00Z", "2026-12-14T10:45:00Z"))
	var got []int
	for _, b := range bugs {
		got = append(got, b.Number)
	}
	if err != nil || !slices.Equal(got, []int{8114, 8091, 8059, 8003}) {
		t.Errorf("Bugs from 09:30 to 10:45: %v, %v; want 8114, 8091, 8059, 8003", got, err)
	}
	q := "repo:o/r is:issue label:bug closed:2026-12-14T09:30:00Z..2026-12-14T10:45:00Z"
	if want := []string{q + " after ", q + " after Y3Vyc29yOjQ="}; !slices.Equal(asked, want) {
		t.Errorf("asked %q, want %q", asked, want)
	}

	for _, e := range []struct {
		name string
		do   func() error
		want string
	}{
		{"a search that finds more than it lists", func() error {
			_, err := c.Bugs(ctx, window("2026-01-01T00:00:00Z", "2026-12-16T00:00:00Z"))
			return err
		}, "found 2921, more than the 1000"},
		{"a refused query", func() error {
			_, err := c.Merged(ctx, "broken", window("2026-12-15T09:00:00Z", "2026-12-15T10:00:00Z"))
			return err
		}, "Field must have selections"},
		{"an error status", func() error {
			_, err := c.Merged(ctx, "down", window("2026-12-15T09:00:00Z", "2026-12-15T10:00:00Z"))
			return err
		}, "502 Bad Gateway"},
		{"a branch that would add a qualifier", func() error {
			_, err := c.Merged(ctx, "develop is:open", window("2026-12-15T09:00:00Z", "2026-12-15T10:00:00Z"))
			return err
		}, "is not a branch name"},
	} {
		if err := e.do(); err == nil || !strings.Contains(err.Error(), e.want) {
			t.Errorf("%s: %v, want an error naming %q", e.name, err, e.want)
		}
	}

	for _, repo := range []string{"o", "o/r is:open", "/r"} {
		t.Setenv("GITHUB_REPOSITORY", repo)
		if _, err := FromEnv(); err == nil {
			t.Errorf("FromEnv with GITHUB_REPOSITORY %q succeeded, want it refused", repo)
		}
	}
}

// jsonText is a JSON value as text.
func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
