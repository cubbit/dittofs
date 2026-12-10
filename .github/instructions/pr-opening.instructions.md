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
finished only in part is named, not closed. On every target, also link the PR to each issue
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

### Subtasks with no issue

Many subtasks have no GitHub issue yet. A PR that finishes one names it instead, by RFC and
subtask id, on one line of its own in the body, so the burn-up can credit it and give the PR
an estimate. A PR that does not name the subtasks it works on counts as work with no
estimate.

```text
Closes: RFC 8 T3.4, T3.5, RFC 23 T3.6
Part of: RFC 1 T7.2
```

- `Closes:`, with the colon, at the start of the line: the subtasks this PR finishes.
  `Part of:` the same way names a subtask it finishes only in part. Each keyword appears
  at most once.
- `RFC <n>` opens a group; every id after it, up to the next `RFC`, belongs to that RFC.
- An id is `T<epic>.<n>` exactly as its document writes it: `T3.4`, a split row
  `T4.2a`, or `T7.2` for epic 7a, since an epic split into parts numbers its
  subtasks once across them. Never the bare `3.4` or `E3-4`.
- If an RFC ever has more than one plan, the plan's slug, from its file name
  `rfc-<n>-<slug>-plan.md`, follows the number: `RFC 8 journal-only-engine T3.4`. With one
  plan, leave it out.
- One PR may carry both `Closes #<N>` lines and one `Closes:` line.
- A subtask with an issue that this PR finishes only in part is named `Part of #<N>`, on a
  line of its own, never on the `Part of:` line.
- No keyword fires on these lines and nothing links them: GitHub ignores them, only the
  burn-up reads them.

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
- A subtask finished only in part (`Part of #<N>`, `Part of:`) names its remainder here.
- Nothing left out: delete the section rather than leave it empty.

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

Always assign the PR to yourself. Do not enable auto-merge when you open it. Arm it
(`gh pr merge <PR> --auto`) only once its current head is approved and it has no open review
thread:

```bash
gh api graphql -F n=<PR> -f query='query($n:Int!){repository(owner:"cubbit",name:"dittofs"){
  pullRequest(number:$n){headRefOid reviews(last:50){nodes{state commit{oid}}}
  reviewThreads(first:100){nodes{isResolved}}}}}' \
  --jq '.data.repository.pullRequest | .headRefOid as $h
    | {approved: any(.reviews.nodes[]; .state == "APPROVED" and .commit.oid == $h),
       open: [.reviewThreads.nodes[] | select(.isResolved | not)] | length}'
```

Arm it when this prints `{"approved":true,"open":0}`.

Before a push that changes an armed PR's own commits, disarm it (`gh pr merge <PR> --disable-auto`),
and arm it again only when the new head is approved, after the delta round
([`REVIEW.md`](../../REVIEW.md) §3), with no open thread.

Why: the repository keeps an approval of an older head, and the merge queue requires
an approving review, green checks and signed commits, but not resolved threads. So a PR
armed at open, or before a delta round, merges on a stale approval or with a thread still
open. Arming on the approved head with no open thread narrows both gaps; a thread opened
while the PR is armed still merges open, so disarm the PR when one opens. A thread kept open
on purpose, such as a private security note, holds the PR until the maintainer resolves it.
