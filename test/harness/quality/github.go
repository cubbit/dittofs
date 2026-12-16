package quality

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// PR is a pull request merged in the week, and the reviews left on it.
type PR struct {
	Number   int
	Title    string
	Author   string // "" for a deleted account
	MergedAt time.Time
	Reviews  []Review
	// moreReviews is the cursor its reviews go on from, "" once all are read.
	moreReviews string
}

// Review is one review of a pull request: who left it, whether that is a
// bot, and the commit it was left on, "" when that commit is gone.
type Review struct {
	Author string
	Bot    bool
	Commit string
}

// revertTitle is the title of a pull request that reverts an earlier one: its
// first word is revert, as in GitHub's own Revert "TITLE", Revert #N: why, or
// a conventional commit of type revert. relandTitle is GitHub's revert of a
// revert, which lands the change again.
var (
	revertTitle = regexp.MustCompile(`(?i)^revert\b`)
	relandTitle = regexp.MustCompile(`(?i)^revert\s+"revert\b`)
)

// Revert reports whether p reverts an earlier change, as its title says.
//
// decision: only the title counts. A pull request that undoes part of an
// earlier one under another type, as a fix that restores what a merge
// dropped, is not a revert here: no field says so reliably. GitHub's revert
// of a revert lands the change again, so it is not one either.
func (p PR) Revert() bool {
	return revertTitle.MatchString(p.Title) && !relandTitle.MatchString(p.Title)
}

// Rounds is how many review rounds p went through: the distinct commits on
// which someone other than its author, and not a bot, left a review. A review
// whose commit is gone is a round of its own, and when the author's account
// is gone, so its name is "", no review is taken for the author's.
//
// decision: a round is a commit reviewed, not a review. A reply to a review
// thread is a review by its writer, and the author's replies are most of the
// reviews on a pull request; two reviewers of one commit are one round.
func (p PR) Rounds() int {
	rounds := 0
	var commits []string
	for _, r := range p.Reviews {
		switch {
		case r.Bot, p.Author != "" && r.Author == p.Author:
		case r.Commit == "":
			rounds++
		case !slices.Contains(commits, r.Commit):
			commits = append(commits, r.Commit)
			rounds++
		}
	}
	return rounds
}

// Bug is an issue labelled bug, closed in the week.
type Bug struct {
	Number   int
	ClosedAt time.Time
	Flaky    bool // it is labelled flaky as well
	FixedBy  int  // the merged pull request that closed it, 0 when none did
}

// searchLimit is the most results a search lists, however many it finds.
const searchLimit = 1000

// The queries the client sends. A search lists 100 results a page, and a
// pull request's first 100 reviews come with it; reviewsQuery reads the
// rest of a pull request's.
const (
	mergedQuery = `query($q: String!, $after: String) {
  search(query: $q, type: ISSUE, first: 100, after: $after) {
    issueCount
    pageInfo { hasNextPage endCursor }
    nodes {
      ... on PullRequest {
        number
        title
        mergedAt
        author { login }
        reviews(first: 100) {
          pageInfo { hasNextPage endCursor }
          nodes { author { __typename login } commit { oid } }
        }
      }
    }
  }
}`
	reviewsQuery = `query($owner: String!, $name: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviews(first: 100, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes { author { __typename login } commit { oid } }
      }
    }
  }
}`
	bugsQuery = `query($q: String!, $after: String) {
  search(query: $q, type: ISSUE, first: 100, after: $after) {
    issueCount
    pageInfo { hasNextPage endCursor }
    nodes {
      ... on Issue {
        number
        closedAt
        labels(first: 100) { nodes { name } }
        timelineItems(itemTypes: [CLOSED_EVENT], last: 1) {
          nodes { ... on ClosedEvent { closer { __typename ... on PullRequest { number merged } } } }
        }
      }
    }
  }
}`
)

type pageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

// next is the cursor of the page after, "" on the last.
func (p pageInfo) next() string {
	if !p.HasNextPage {
		return ""
	}
	return p.EndCursor
}

type actor struct {
	Typename string `json:"__typename"`
	Login    string `json:"login"`
}

type reviewConnection struct {
	PageInfo pageInfo `json:"pageInfo"`
	Nodes    []struct {
		Author *actor `json:"author"`
		Commit *struct {
			OID string `json:"oid"`
		} `json:"commit"`
	} `json:"nodes"`
}

func (c reviewConnection) reviews() []Review {
	out := make([]Review, 0, len(c.Nodes))
	for _, n := range c.Nodes {
		var r Review
		if n.Author != nil {
			r.Author, r.Bot = n.Author.Login, n.Author.Typename == "Bot"
		}
		if n.Commit != nil {
			r.Commit = n.Commit.OID
		}
		out = append(out, r)
	}
	return out
}

// page is one page of a search: its results, how many the search found in
// all, and the cursor of the next page, "" on the last.
type page[T any] struct {
	items []T
	found int
	next  string
}

// response is a GraphQL answer: its data, or the errors that stopped it.
type response struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// decode reads a GraphQL answer's data into v, or returns its errors.
func decode(body []byte, v any) error {
	var r response
	if err := json.Unmarshal(body, &r); err != nil {
		return err
	}
	if len(r.Errors) > 0 {
		msgs := make([]string, len(r.Errors))
		for i, e := range r.Errors {
			msgs[i] = e.Message
		}
		return errors.New(strings.Join(msgs, "; "))
	}
	if len(r.Data) == 0 || string(r.Data) == "null" {
		return errors.New("the answer holds no data")
	}
	return json.Unmarshal(r.Data, v)
}

// parseMerged reads a page of mergedQuery's answer.
func parseMerged(body []byte) (page[PR], error) {
	var data struct {
		Search struct {
			IssueCount int      `json:"issueCount"`
			PageInfo   pageInfo `json:"pageInfo"`
			Nodes      []struct {
				Number   int              `json:"number"`
				Title    string           `json:"title"`
				MergedAt time.Time        `json:"mergedAt"`
				Author   *actor           `json:"author"`
				Reviews  reviewConnection `json:"reviews"`
			} `json:"nodes"`
		} `json:"search"`
	}
	if err := decode(body, &data); err != nil {
		return page[PR]{}, err
	}
	p := page[PR]{found: data.Search.IssueCount, next: data.Search.PageInfo.next()}
	for _, n := range data.Search.Nodes {
		if n.Number == 0 {
			continue // a result that isn't a pull request
		}
		pr := PR{Number: n.Number, Title: n.Title, MergedAt: n.MergedAt, Reviews: n.Reviews.reviews(), moreReviews: n.Reviews.PageInfo.next()}
		if n.Author != nil {
			pr.Author = n.Author.Login
		}
		p.items = append(p.items, pr)
	}
	return p, nil
}

// parseReviews reads reviewsQuery's answer: the reviews, and the cursor they
// go on from, "" when there are no more.
func parseReviews(body []byte) ([]Review, string, error) {
	var data struct {
		Repository struct {
			PullRequest *struct {
				Reviews reviewConnection `json:"reviews"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := decode(body, &data); err != nil {
		return nil, "", err
	}
	if data.Repository.PullRequest == nil {
		return nil, "", errors.New("no such pull request")
	}
	c := data.Repository.PullRequest.Reviews
	return c.reviews(), c.PageInfo.next(), nil
}

// parseBugs reads a page of bugsQuery's answer.
func parseBugs(body []byte) (page[Bug], error) {
	var data struct {
		Search struct {
			IssueCount int      `json:"issueCount"`
			PageInfo   pageInfo `json:"pageInfo"`
			Nodes      []struct {
				Number   int       `json:"number"`
				ClosedAt time.Time `json:"closedAt"`
				Labels   struct {
					Nodes []struct {
						Name string `json:"name"`
					} `json:"nodes"`
				} `json:"labels"`
				TimelineItems struct {
					Nodes []struct {
						Closer *struct {
							Typename string `json:"__typename"`
							Number   int    `json:"number"`
							Merged   bool   `json:"merged"`
						} `json:"closer"`
					} `json:"nodes"`
				} `json:"timelineItems"`
			} `json:"nodes"`
		} `json:"search"`
	}
	if err := decode(body, &data); err != nil {
		return page[Bug]{}, err
	}
	p := page[Bug]{found: data.Search.IssueCount, next: data.Search.PageInfo.next()}
	for _, n := range data.Search.Nodes {
		if n.Number == 0 {
			continue // a result that isn't an issue
		}
		b := Bug{Number: n.Number, ClosedAt: n.ClosedAt}
		for _, l := range n.Labels.Nodes {
			b.Flaky = b.Flaky || strings.EqualFold(strings.TrimSpace(l.Name), "flaky")
		}
		// The last close is the one that holds: an issue reopened and closed
		// again was closed by whatever closed it last.
		if events := n.TimelineItems.Nodes; len(events) > 0 {
			if c := events[len(events)-1].Closer; c != nil && c.Typename == "PullRequest" && c.Merged {
				b.FixedBy = c.Number
			}
		}
		p.items = append(p.items, b)
	}
	return p, nil
}

// Client asks GitHub's GraphQL API about one repository.
type Client struct {
	url, token, owner, name string
	http                    *http.Client
}

// maxAnswer bounds one answer's size: a page of 100 pull requests with 100
// reviews each is some 2 MiB.
const maxAnswer = 32 << 20

// FromEnv is a client for the repository GITHUB_REPOSITORY names, DittoFS's
// by default, at GITHUB_GRAPHQL_URL, GitHub's by default, with the token in
// GITHUB_TOKEN.
func FromEnv() (Client, error) {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		return Client{}, errors.New("reading pull requests and issues needs a token in GITHUB_TOKEN, as GITHUB_TOKEN=$(gh auth token)")
	}
	repo := cmp.Or(os.Getenv("GITHUB_REPOSITORY"), "cubbit/dittofs")
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || !repoName.MatchString(owner) || !repoName.MatchString(name) {
		return Client{}, fmt.Errorf("GITHUB_REPOSITORY %q is not OWNER/NAME", repo)
	}
	return Client{cmp.Or(os.Getenv("GITHUB_GRAPHQL_URL"), "https://api.github.com/graphql"), token, owner, name, &http.Client{Timeout: 2 * time.Minute}}, nil
}

// post sends one query and returns the answer's body.
func (c Client) post(ctx context.Context, query string, vars map[string]any) ([]byte, error) {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAnswer {
		return nil, fmt.Errorf("POST %s: the answer is over %d bytes", c.url, maxAnswer)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("POST %s: %s", c.url, resp.Status)
	}
	return data, nil
}

// search runs one search query page by page and returns every result parse
// reads, refusing a search that finds more than it can list.
func search[T any](ctx context.Context, c Client, query, q string, parse func([]byte) (page[T], error)) ([]T, error) {
	var items []T
	var after *string // null for the first page
	for {
		body, err := c.post(ctx, query, map[string]any{"q": q, "after": after})
		if err != nil {
			return nil, err
		}
		p, err := parse(body)
		if err != nil {
			return nil, fmt.Errorf("search %q: %w", q, err)
		}
		if p.found > searchLimit {
			return nil, fmt.Errorf("search %q found %d, more than the %d a search lists", q, p.found, searchLimit)
		}
		items = append(items, p.items...)
		if p.next == "" {
			return items, nil
		}
		after = &p.next
	}
}

// repoName and branchName match the names a search query is built from, so
// none can add a qualifier of its own.
var (
	repoName   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	branchName = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

// CheckBranch refuses a name that isn't a branch's, as one with a space or a
// quote, which a search query would read as more than the branch.
func CheckBranch(name string) error {
	if !branchName.MatchString(name) {
		return fmt.Errorf("%q is not a branch name", name)
	}
	return nil
}

// Merged returns the pull requests merged into base in w, each with all its
// reviews.
func (c Client) Merged(ctx context.Context, base string, w Window) ([]PR, error) {
	if err := CheckBranch(base); err != nil {
		return nil, err
	}
	q := fmt.Sprintf("repo:%s/%s is:pr is:merged base:%s merged:%s", c.owner, c.name, base, w.search())
	prs, err := search(ctx, c, mergedQuery, q, parseMerged)
	if err != nil {
		return nil, err
	}
	prs = slices.DeleteFunc(prs, func(p PR) bool { return !w.Holds(p.MergedAt) })
	for i := range prs {
		for prs[i].moreReviews != "" {
			body, err := c.post(ctx, reviewsQuery, map[string]any{"owner": c.owner, "name": c.name, "number": prs[i].Number, "after": prs[i].moreReviews})
			if err != nil {
				return nil, err
			}
			more, next, err := parseReviews(body)
			if err != nil {
				return nil, fmt.Errorf("reviews of #%d: %w", prs[i].Number, err)
			}
			prs[i].Reviews, prs[i].moreReviews = append(prs[i].Reviews, more...), next
		}
	}
	return prs, nil
}

// Bugs returns the issues labelled bug that were closed in w.
func (c Client) Bugs(ctx context.Context, w Window) ([]Bug, error) {
	q := fmt.Sprintf("repo:%s/%s is:issue label:bug closed:%s", c.owner, c.name, w.search())
	bugs, err := search(ctx, c, bugsQuery, q, parseBugs)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(bugs, func(b Bug) bool { return !w.Holds(b.ClosedAt) }), nil
}
