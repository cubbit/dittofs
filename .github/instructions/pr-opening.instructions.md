---
applyTo: "**"
excludeAgent: "code-review"
---

# Opening a pull request

These rules apply when a PR is opened, and when its title or description is edited later.

## Target and branch

PRs target `develop`, the one development branch and the default (the branching strategy is
in [`docs/internals/contributing.md`](../../docs/internals/contributing.md#branches-and-releases)).
A stacked PR targets the PR below it (below). Branch from a fresh `origin/develop` and rebase
onto it before pushing; never merge `develop` in. The pre-push hook compares with
`origin/develop` unless `DITTOFS_PREPUSH_BASE=origin/<base>` names another base, as a stacked
PR's does; pass `dt run --base origin/<base>` there too.

## Title and description

Follow [`.github/pull_request_template.md`](../pull_request_template.md), including the
guidance in its comments, and the ground rules of
[`pr-commenting.instructions.md`](pr-commenting.instructions.md). If the PR fixes an issue,
the body carries `Closes #<N>`. That keyword fires only on `develop`, the default
branch: on any other target, close the issue by hand after the PR merges. A PR that finishes a subtask
of an epic closes that subtask's issue the same way, one `Closes #<N>` line per subtask, on
any target: that line is what credits the PR to the subtask on the burn-up. A subtask
finished only in part is named with `Part of #<N>`, not closed. On every target, also link the PR to each issue
it closes from the issue's or the PR's sidebar ("Development"), so the issue shows the PR:
on `develop` the keyword creates that link itself, so check it is there; on any other target
the sidebar or the API creates it. From a script or an agent:

```bash
pr=$(gh pr view <PR> -R cubbit/dittofs --json id -q .id)
issue=$(gh issue view <N> -R cubbit/dittofs --json id -q .id)
gh api graphql -f query="mutation{addCloseIssueReferences(input:{issueId:\"$issue\",pullRequestIds:[\"$pr\"]}){clientMutationId}}"
```

`removeCloseIssueReferences`, with the same input, removes a link added this way; a link the
`Closes` keyword created goes only by editing the PR body. `closingIssuesReferences` on the
PR and `closedByPullRequestsReferences` on the issue read the links.

Never mention Claude Code or
AI tooling, and add no `Co-Authored-By` lines for AI.

### A fix closes its issue

A PR that fixes a defect which reached `develop` or a release closes an issue labelled `bug`,
with `flaky` or `regression` when one of them applies: `Closes #<N>`, or `Part of #<N>` when
it fixes the defect only in part. If there is no such issue yet, open it first, as
[`issue-opening.instructions.md`](issue-opening.instructions.md) says, and give the issue
the labels it lacks. That is how defects are counted, so it holds whatever the title's type:

- a `fix(...)` PR names its issue, or the `PR issue` check fails it;
- a `test(...)` PR that makes a flaky test reliable closes that test's `flaky` issue; the
  check warns when the title or the body speaks of a flake and no `flaky` issue is named.

A defect that never reached `develop`, such as one in a PR still open, needs no issue. When
such a PR still takes `fix(...)`, as a fix of a lower PR in a stack does, give it the
`no-bug-issue` label and say why in the body.

### Name the issue

The burn-up reads GitHub's issues alone. It credits a PR to the issues its body names, each on
a line of its own, and gives it their `Estimate`; a PR that names no issue counts as work with
no estimate.

```text
Closes #<N>
Part of #<M>
```

- `Closes #<N>`: an issue this PR finishes.
- `Part of #<N>`, at the start of the line: an issue it finishes only in part.
- For a subtask, name the subtask's own issue: its epic's gives the PR no estimate once the
  epic is sized by its subtasks.
- A subtask id alone (`RFC 8 T3.4`) credits nothing. When the subtask has no issue yet, ask for
  all the subtask issues of its epic to be created (the `epic-breakdown` skill, Step 6) and name
  this subtask's.

### Out of scope

When the PR leaves something out, the body carries an `Out of scope` section, a table
with one row per thing a reviewer would reasonably have expected this PR to do and that
it does not, and the reason it was left out:

```markdown
## Out of scope

| Out of scope | Reason |
| --- | --- |
| Retry on a transient S3 error in the syncer | Changes the failure contract; needs its own review |
```

- A row is only something that was in reach of the change: part of the issue, the
  subtask or the original ask, a case the change visibly leaves unhandled, or a
  follow-up a reviewer would otherwise ask for. Not a list of everything the PR does not
  touch.
- The reason says why it is not here: too big for this PR, needs a decision first,
  blocked on another PR, belongs to another RFC or epic, judged not worth doing. "Later"
  alone is not a reason.
- A subtask finished only in part (`Part of #<N>`) names its remainder here.
- Nothing left out: delete the section rather than leave it empty.

### Verification evidence

The template's `Testing` section opens with two fields, and the `PR evidence` check fails
the PR while either is missing or empty, keeps the template's placeholder, or says
`not applicable` with no reason:

```markdown
- **Fails without the fix:** `TestReaddirAfterCookieReset`, run on the base:
  `readdir_test.go:41: got 2 entries, want 3`
- **Ran:** `go test -race ./pkg/nfs/...` locally; CI on this PR; ditto-run job 412 on ditto
```

- **Fails without the fix**: for a fix, run the new test on the base with only the test
  added (stash the fix, or add the test to a checkout of the base), and quote the line it
  fails on: the assertion, not the log. A test that passes there does not test the fix. Any
  other PR may show its new test failing on the base the same way.
- **Ran**: each test command, and where it ran: local (dtc included), CI, or the
  `ditto-run` job number on ditto or, with `--bench`, on bench. Only runs you made.
- A field that does not apply says `not applicable: <why>`: a docs-only change, or a
  refactor with no change in behavior, for Fails without the fix.
- Below the two fields, the section carries what else a reviewer needs, such as new tests
  by the behavior they protect, break checks or a flaky-hunt verdict, and does not repeat
  the fields.

## Stack or not

Stack a PR on another one only when they must merge in order: this PR builds on code that
is still in another open PR. PRs that merely touch the same area are not stacked; each
targets the integration branch.

Before opening, look at what is already open:

```bash
gh pr list --state open --json number,title,author,headRefName,baseRefName
git log --oneline origin/<target>..HEAD   # commits from another PR's branch here = stacked already
```

If a stack looks warranted, **ask the user to confirm it** before creating the PR, naming
the PR it would sit on and the merge order.

A stacked PR targets the branch below it (`--base <branch-below>`) and says
`Stacked on #<M>; merge after it.` in its description. For its pre-push hook, set
`DITTOFS_PREPUSH_BASE=origin/<branch-below>`.

Prefer adding it to a GitHub stack on the PR below: when that one merges, GitHub retargets
the upper PR onto the integration branch and rebases it, but auto-merge does not carry over,
so arm it again then, under the rule below. A plain branch-on-branch PR gets no auto-merge until
it targets the integration branch, since nothing gates a merge into the branch below, and its
retarget is manual:

```bash
git fetch origin
git rebase -S --onto origin/<target> origin/<branch-below>
git push --force-with-lease
gh pr edit <PR> --base <target>
```

## Commands

```bash
git fetch origin && git rebase -S origin/<target>
git push -u origin <branch>
gh pr create --base <target> --assignee @me --title "..." --body-file <file>
```

Always assign the PR to yourself. Do not enable auto-merge when you open it. Arm it only once
its current head is approved and it has no open review thread. Arm it with the script, from the
checkout:

```bash
scripts/arm-pr.sh <PR>          # check, print the verdict, and arm on a pass
scripts/arm-pr.sh --check <PR>  # check and print the verdict only
```

It prints `{"approved":...,"blocked":[...],"head":...,"open":...}` and arms only on `"approved":true`,
`"blocked":[]` and `"open":0`,
with `--match-head-commit` on the head it checked, so a push between the check and the arm
cannot be armed unchecked. Do not arm with a bare `gh pr merge <PR> --auto`.

The check counts each writer's latest verdict, so an approval from an account without write
access does not count, and neither does one followed by a request for changes. It counts any
thread it did not fetch as open. It is necessary, not sufficient: it matches only the tag, in any
case and with any white space between its two words, wherever it stands in a body, a quote or a
code block too, and reads no bot's review body, none of the PR author's own review bodies or
threads, no body of an `APPROVED` review, of a thread only its first comment, and no
Conversation-tab comment, so read those for a blocking point before you arm.

After you address a review, resolve each thread you answered or fixed, an `issue (blocking)`
one included, outdated or not, then ask for the next round, as [`REVIEW.md`](../../REVIEW.md) §3
says: the reviewer resolves none. Leave a bot's `issue (blocking)` thread to another writer, who
checks the fix, an `objection (blocking)` thread to its objector (`REVIEW.md` §2a), and a §2
thread to a maintainer. The script reads the tags too: it refuses while a person, on any head, has
a review body or a thread's first comment, the thread resolved or not, naming an
`issue (blocking)` or `objection (blocking)` that no later approval of theirs follows, a body or
comment edited after that approval counting from its edit; a re-requested reviewer still counts.
Neither a dismissed review nor any thread it opened holds anything. An approving review's body
holds nothing, and a thread it opened holds only from an edit made after that approval. An
approval counts by time, whatever head it names: the head gate is the writer's approval of the
current head above. A bot never approves, so its tagged thread holds until someone other than
the PR's author or the bot resolves it. GitHub lets only the PR's author and writers resolve a
thread, so that is a writer; whether they checked the fix, the check cannot tell. A deleted
account, which GitHub answers as `ghost`, is held as a bot is, and its resolve settles nothing.
Past 100 threads or 100 reviews it never arms, which fails closed. Then read every review body
and thread yourself, check that a writer's latest review approves the current head and no
writer's latest review requests changes, and arm with
`gh pr merge <PR> --auto --match-head-commit <head>`, where `<head>` is the `head` the script
printed. Taking it from that same answer, not from a later `gh pr view`, keeps a push made while you
read from being armed unread.

Any push changes the head, a rebase included. Before a push to an armed PR, disarm it
(`gh pr merge <PR> --disable-auto`). Arm it again only when a writer has approved the new
head and no thread is open. After a rebase whose `git range-diff` shows no change to the PR's
own commits, the reviewer re-approves without a new round, if nothing of theirs still blocks
(`REVIEW.md` §3). GitHub sends the
reviewer no notice of a rebase, so ask for it: `gh pr edit <PR> --add-reviewer <login>`, with the
approved SHA and the new head in a comment, so the reviewer can run the `git range-diff`.

Why: the repository keeps an approval of an older head, and the merge queue requires
an approving review, green checks and signed commits, but not resolved threads. So a PR
armed at open, or before a delta round, merges on a stale approval or with a thread still
open. Arming on the approved head with no open thread narrows both gaps; a thread opened
while the PR is armed still merges open, so disarm the PR when one opens. A thread naming a
security finding's class (`REVIEW.md` §2) stays open until a maintainer resolves it, and a
person's blocking tag in it holds the PR until they approve after it; a maintainer's resolve
settles the thread, not that tag, while a bot's tag goes with its thread, as above. When the
reviewer cannot approve, a writer dismisses that review, with its reason. GitHub dismisses only a
review that approved or requested changes, so for a tag in a comment review a maintainer checks
the fix, reads every review body and thread, and arms by hand as above, with
`gh pr merge <PR> --auto --match-head-commit <head>` on the `head` that
`scripts/arm-pr.sh --check <PR>` printed, never a bare `--auto`, with the reason in a comment.
