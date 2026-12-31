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
- `shipped-bug` goes on top of these, whichever of the three rows applies, when the bug is in
  a release (below).
- Add the area's or the RFC's label the area's other issues carry (`nfs`, `smb`,
  `rfc-1-journal`, …). Never `milestone`, `roadmap` or `epic`: a defect is a loose issue,
  not a container.
- An issue that is not a defect takes its own kind instead of `bug`: `enhancement`,
  `tech-debt`, `documentation`, `performance`, `security`. A security finding that must
  not be public yet is a draft item on the project board, never an issue
  ([`priorities.md`](../../docs/internals/priorities.md)).

### Bugs in a release

Add `shipped-bug` to a `bug` when a release holds the defect and its users can reach it. A
release is a tag `vX.Y.Z` or `vX.Y.Z-rcN`: a release candidate counts. The label says where
the defect got to, not how it shows, so it goes with `flaky` or `regression` too.

Both must hold:

- **The release has the faulty code.** Reproduce the defect on the tag, or read the code
  there. The commit that introduced it, when known, finds the tags that hold it.
- **A user of that release can reach it.** These are not shipped bugs:
  - a defect of a test, the harness, CI or a development tool. A `flaky` issue is a shipped
    bug only when the cause is a race in the shipped code;
  - a defect in code the release carries but does not offer, such as a feature its changelog
    section says is not available yet, or one behind a flag its docs do not name. SMB is in
    `v1.0.0-rc1`'s code but not in its scope, so an SMB defect there is no shipped bug of
    that release. A documented feature that is off by default, as NFS is there, is offered.

```bash
git fetch --tags --force origin       # --force: a release tag may have been pushed again
git tag --contains <sha> 'v*'         # the candidates: a later release may have replaced the code
git show <tag>:<file>                 # the code as that release has it
git show <tag>:CHANGELOG.md           # what that release offers, and what it says it does not
```

A `shipped-bug` issue names its releases in its body, in the lines "Body" gives below. When
an open bug turns out to be in a release, add the label and the lines then. When neither the
tag's code nor a run on it has been checked, leave the label off and say so in the body.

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

A `shipped-bug`, of any kind, has these lines too, after its kind's own fields, or anywhere in
the body of a plain `bug`, each on a line of its own:

```text
Verified in version: v1.0.0-rc1
Introduced by commit: 123abc456def
```

- `Verified in version` is required: the release's tag, exactly, and nothing else on the
  line. One line per release checked, never a list or a range. The burn-up counts the bug in
  each release named, and in none when no line matches
  `^Verified in version: (v[0-9]+\.[0-9]+\.[0-9]+(-rc[0-9]+)?)$`.
- `Introduced by commit` is optional, unless the bug is a P0 ("The commit that introduced a
  P0" below): the commit's SHA on `develop`, at least 10 digits of it, matching
  `^Introduced by commit: ([0-9a-f]{10,40})$`. Leave the line out when it is not known. It
  does not replace the `Introduced by` of a `flaky` or a `regression`, which names the pull
  request.
- Write them as plain lines, with no list mark, quote, bold or code block around them.

A plain `bug`: what happens, what should happen, and how to make it happen, with the
version or the commit.

### The commit that introduced a P0

Every `bug` whose board `Priority` is P0, of any kind, names the commit that introduced it, on
a line of its own, after its kind's own fields, or anywhere in the body of a plain `bug`:

```text
Introduced by commit: 123abc456def
```

The burn-up measures how long a P0 takes to fix from this commit's day to the day the fix
merges, and leaves out a P0 without the line.

- Write it when the issue is opened, or when the bug becomes a P0. When the commit is not known
  yet, leave the line out, never a guess: whoever fixes the bug adds it before the fix merges.
- One line, one commit: its SHA on `develop`, at least 10 digits of it, matching
  `^Introduced by commit: ([0-9a-f]{10,40})$`, as a plain line, with no list mark, quote, bold
  or code block around it. `develop` squash-merges, so it is the commit its pull request landed
  as: `gh pr view <PR> -R cubbit/dittofs --json mergeCommit --jq .mergeCommit.oid`. For a pull
  request merged into another pull request's branch, it is the commit that branch landed as.
- It is the commit that made the defect possible, not the one that showed it, and not one that
  only moved the code: `git blame -w -C` on the lines the fix changes, or `git bisect`.
- For a defect of a test, it is the commit that added the test, or the one that last changed
  what it waits on.
- For a cause outside the repository, such as a toolchain or a mirror, it is the commit that
  made the repository depend on it.
- It does not replace the `Introduced by` of a `flaky` or a `regression`, which names the pull
  request.
- An issue closed as not planned or as a duplicate needs no line.

## Assignee

Every issue opened here gets an assignee the moment it is opened: the person best placed to
fix it, who knows the code. Take the first that applies:

1. **Whoever wrote the code the defect lives in.** For a `regression`, the author of the
   `Introduced by` pull request; for a `flaky` test, the author of the pull request the
   body's `Introduced by` names; for any other defect, the author of the lines that do the
   wrong thing, found with `git blame` or `git log -L` on them. `develop` squash-merges, so
   a commit's author is its pull request's author.
2. **The area's main contributor**, when nobody fits 1, when that author is no longer on
   the team, or when others have reworked the code since: whoever has the most commits to
   the affected package over the last six months.
3. **An issue that is not a defect** goes to the area's main contributor, as in 2.

```bash
git blame -L <from>,<to> -- <file>                    # the commit that wrote the lines
gh api repos/cubbit/dittofs/commits/<sha> --jq .author.login
gh pr view <PR> -R cubbit/dittofs --json author --jq .author.login
git shortlog -sne --since=6.months -- <dir>           # the area's contributors
```

- The assignee is a team member, never a bot (Copilot, dependabot) or an outside
  contributor: when one of those wrote the code, go to the area's main contributor.
- Opening the issue does not make you its assignee: assign yourself only when the rules
  above name you.
- Name the reason on its own line in the triage comment (below): `Assignee: <login>, author
  of #<PR>` or `Assignee: <login>, main contributor to <dir>`, without the `@`, since
  assigning already notifies them.
- Nobody fits: leave it unassigned and say so in the triage comment, `Assignee: none found;
  a person needs to assign it.`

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
- A `bug` that gets P0 also needs its `Introduced by commit` line ("Body" above).
- No rule matches: leave `Priority` unset and comment
  `Triage: no rule in docs/internals/priorities.md matched; a person needs to set the priority.`

The board needs a token with the `project` scope; `gh auth refresh -s project` adds it.

```bash
# --label: bug, then flaky or regression, shipped-bug and the area's, each when it applies
url=$(gh issue create -R cubbit/dittofs --title "..." --label bug,flaky,<area> \
  --assignee <login> --body-file <file>)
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
gh issue comment "$url" --body "Triage: **P1** — Bugs P1.6: <why>
Assignee: <login>, author of #<PR>"
```

## After opening

- A flaky test that cannot be fixed now goes into
  [`quarantine.yaml`](../../test/harness/quarantine.yaml) with this issue's number and an
  expiry date (RFC 29 §4.7). The issue stays open until the fix lands and the entry goes.
- The pull request that fixes it closes it with `Closes #<N>`
  ([`pr-opening.instructions.md`](pr-opening.instructions.md)); one that fixes it in part
  says `Part of #<N>`. A `fix(...)` pull request with neither fails the `PR issue` check.
- When the fix shows the cause was another than the body says, correct `Cause`,
  `Introduced by` and `Introduced by commit` in the body before it closes: those lines are
  what gets counted.
