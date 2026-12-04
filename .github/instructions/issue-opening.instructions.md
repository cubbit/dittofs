---
applyTo: "**"
excludeAgent: "code-review"
---

# Opening an issue

These rules apply when an issue is opened for a defect, a flaky test or a regression, and to
any other loose issue: an enhancement, tech debt, a documentation gap. They exist so that
every defect that reached `develop` can be counted, by kind and by where it came from, from
the labels alone.

Not here: an epic, its subtasks and a deferral row are opened by the `epic-breakdown` skill
([`issues.md`](../../.claude/skills/epic-breakdown/issues.md)); a `milestone` or `roadmap`
issue is opened by hand when a release is planned.

## Before opening

Search first, closed issues included, by the test's or the symbol's name:

```bash
gh issue list -R cubbit/dittofs --state all --search "<TestName> in:title,body"
```

- An open issue already covers it: comment there with the new run, never open a second one.
- A closed issue covers it and its fix merged: open a new issue that links the old one
  (`Recurs after #<old>`). A recurrence is a new defect to count, and the old fix did not
  hold.
- A defect in an open pull request's own change is not an issue: say so on that pull
  request. An issue is for what reached `develop` or a release.

## Kind and labels

Every defect carries `bug`, and at most one of the two labels that say how it shows:

| Label | When | With |
| --- | --- | --- |
| `bug` alone | The product does something wrong, and as far as anyone knows it always did | — |
| `flaky` | A test failed and passed on unchanged code: a failure that passed on retry, or a failure no one can reproduce at will. The cause may be the test or a race in the code | `bug` |
| `regression` | It worked at an earlier commit or release and no longer does | `bug` |

- A flake that a recent change introduced is `flaky`, not `regression`: the label says how
  the defect shows, and the body's `Introduced by` says where it came from.
- Add the area's or the RFC's label the area's other issues carry (`nfs`, `smb`,
  `rfc-1-journal`, …). Never `milestone`, `roadmap` or `epic`: a defect is a loose issue,
  not a container.
- An issue that is not a defect takes its own kind instead of `bug`: `enhancement`,
  `tech-debt`, `documentation`, `performance`, `security`. A security finding that must
  not be public yet is a draft item on the project board, never an issue
  ([`priorities.md`](../../docs/internals/priorities.md)).

## Title

- `flaky: <TestName>: <what fails>`, with the top-level test and the subtest if one fails
  alone: `flaky: TestSoak/seed=2: a repack pass misses its bound`.
- `regression: <area>: <what no longer works>`.
- `<area>: <what goes wrong>` for any other defect, the area as a commit scope names it:
  `nfs: READDIR skips the entry after a cookie reset`.

Name the behaviour, not the fix, and keep it under about 80 characters.

## Body

Write it for someone who has not seen the failure. A `flaky` or `regression` issue starts
with these lines, one field per line, so a script can read them; any prose follows.

A flaky test:

```text
Test: TestName (./pkg/journal)
Suite: unit
Seen: develop retry | PR CI | nightly | local, <link to the run>
Rate: <how often: "once", "3 of 50 runs with -count=50">
Introduced by: #<PR> | unknown
Cause: time bound | sleep | shared state | counting | race in the code | unknown
```

- `Suite` is the name `test/suites.yaml` gives it, as `dt` and
  [`quarantine.yaml`](../../test/harness/quarantine.yaml) use it.
- `Introduced by` is the pull request that added the test, or the one that last changed
  what it waits on when that is known. `git log --format='%h %s' -S 'func TestName' --
  <dir>` finds the first; the PR number is in the squashed subject.
- `Cause` is the first that fits, from the failure alone, before anyone fixes it; `unknown`
  is fine and gets corrected when the fix lands:
  - `time bound`: a fixed real-time limit the test or the code waits under, missed on a
    loaded host;
  - `sleep`: a fixed sleep standing in for an event;
  - `shared state`: a port, a path, a lock, a package variable or an environment variable
    another test also uses;
  - `counting`: a count of allocations, goroutines or calls that something else in the
    process also moves;
  - `race in the code`: the code under test is wrong, and the test is right to fail.
- Then the failing assertion's output, trimmed to the lines that show it.

A regression:

```text
Last good: <commit or release>
First bad: <commit or release>
Introduced by: #<PR> | unknown
```

`git bisect` between the two finds `Introduced by` when a test or a script shows the
defect. Then what used to happen, what happens now, and how to see it.

A plain `bug`: what happens, what should happen, and how to make it happen, with the
version or the commit.

## Priority

Every issue opened here gets its `Priority` on the project board (cubbit, project 20) from
[`docs/internals/priorities.md`](../../docs/internals/priorities.md), the moment it is
opened. Apply that file's rules as they stand, and its "How to apply" table first: an item
that already has a priority keeps it, and a pinned item is left alone.

- Pick the section by what the issue describes, as that file says. A `flaky` issue is
  Testing, P0 when the test runs in a shared gate (CI on `develop`, the release build, the
  nightly suite); a `regression` is Bugs, P1.6 unless a P0 rule matches first.
- Comment one line on the issue naming the rule that matched, section included, so the next
  reader can disagree with the reasoning: `Triage: **P1** — Bugs P1.6: <why>`.
- No rule matches: leave `Priority` unset and comment
  `Triage: no rule in docs/internals/priorities.md matched; a person needs to set the priority.`

The board needs a token with the `project` scope; `gh auth refresh -s project` adds it.

```bash
url=$(gh issue create -R cubbit/dittofs --title "..." --label bug,flaky,<area> --body-file <file>)
project=$(gh project view 20 --owner cubbit --format json --jq .id)
field=$(gh project field-list 20 --owner cubbit --format json \
  --jq '.fields[] | select(.name == "Priority") | .id')
option=$(gh project field-list 20 --owner cubbit --format json \
  --jq '.fields[] | select(.name == "Priority") | .options[] | select(.name | startswith("P1/")) | .id')
item=$(gh project item-add 20 --owner cubbit --url "$url" --format json --jq .id)
# item-add returns the existing item when the issue is already on the board: read its
# Priority first and leave a set one alone.
gh project item-edit --project-id "$project" --id "$item" --field-id "$field" \
  --single-select-option-id "$option"
gh issue comment "$url" --body "Triage: **P1** — Bugs P1.6: <why>"
```

## After opening

- A flaky test that cannot be fixed now goes into
  [`quarantine.yaml`](../../test/harness/quarantine.yaml) with this issue's number and an
  expiry date (RFC 29 §4.7). The issue stays open until the fix lands and the entry goes.
- The pull request that fixes it closes it with `Closes #<N>`
  ([`pr-opening.instructions.md`](pr-opening.instructions.md)); one that fixes it in part
  says `Part of #<N>`. A `fix(...)` pull request with neither fails the `PR issue` check.
- When the fix shows the cause was another than the body says, correct `Cause` and
  `Introduced by` in the body before it closes: those two lines are what gets counted.
