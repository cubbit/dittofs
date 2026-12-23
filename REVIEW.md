# How we review PRs

This file is the contract for every reviewer of this repository, human or
agent, whatever workflow you drive (Copilot, a review council, ad-hoc reads).
Your own workflow decides *how* you review; this file decides *what may block
a merge and what may not*. How to write a comment, its tags and the review
body, is in `.github/instructions/pr-commenting.instructions.md`.

## 1. What a review is checked against

A point may block only against the repository's own record, read on the PR's
base branch. A passage the PR itself edits is under review, not authority for
it, and a base passage the PR replaces on purpose is not a contradiction
when the PR edits that passage in the same change and its description says
so: review the new text against the rest of §1 instead. A description
sentence alone replaces nothing. Cite the file and line:

- **`docs/internals/rfcs/*.md`**: the RFCs are the design authority. When a
  PR changes behavior or a ruling, an RFC section it makes false is in
  scope, even if the PR does not edit it.
- **`.planning/*.md`**: the implementation plans and epic breakdowns, and
  once a plan's issues exist, those issues (which own current status,
  estimates and dependencies). A plan or epic is **active** while any issue it
  tracks is open — an epic while one of its subtask issues is open, a plan
  while one of its epics' issues is — and **finished** once all are closed. A
  document that spawned no issues is active until the change it records has
  merged, and finished after. A finished document is a **historic archive**,
  not kept in sync with the code and no longer authority under this section,
  except for the part an active plan or open issue cites (such as a
  deferral-ledger row whose `deferred` issue is open). A finished plan that
  disagrees with later code, an amended RFC or another document is not a
  contradiction (§6). "The plan says X" names the file and line; a plan in
  your head is not a plan.
- **`CLAUDE.md`, `pr-opening.instructions.md` and
  `pr-commenting.instructions.md`**: the repo's conventions. `CLAUDE.md`'s
  "Writing tests", "Numbers in code" and "Code comments" sections are rules,
  not preferences.
  A checklist that guides a review, such as `pr-commenting`'s "What to
  check", is not a rule. `copilot.instructions.md` guides Copilot and is not
  a source.
- **The protocol specifications** the code implements (RFC 1813, RFC 7530,
  RFC 8881, RFC 7862, MS-SMB2, MS-FSCC and the like): a reply that differs
  from the section it implements is a contradiction. Quote the section.
- **The code** on the PR's base branch. For a stacked PR, that is the branch
  below it (`pr-opening.instructions.md`, "Stack or not").

If the PR makes two of these disagree, that disagreement is the finding:
cite both. The fix is the smallest edit (§6), not a preference between them.
A disagreement already on the base is a follow-up issue (§4).

## 2. What may block

A point about how the PR does its work blocks only when it is tagged
`issue (blocking)` and shows one of these two, *with the evidence quoted*:

1. **A contradiction**: the PR says or does something a source in §1 says
   otherwise about. Where the sources are silent, §5 applies. Quote the passage, or name the code path, beside your point.
2. **A break**: lost data, a crash, a security hole, a race, or a red test
   that is not a registered known failure (`CLAUDE.md`, "Writing tests").
   Name the failing path. A test the reviewer wrote is a break when it fails
   on the PR's head, checks what a §1 source or the PR itself claims, and
   either passes on the base, or checks behaviour the PR adds or a fix it
   claims to make.
   A break blocks only when the PR introduces it, exposes it, or claims to
   fix it. A break that is only on the base, in code the PR does not
   change, is a follow-up issue (§4).
   A compatibility break (wire, on-disk, API or config) or a wrong result
   on a named path is a break too, with or without a red test.
   A security hole, or a way to take a node down or exhaust its resources,
   names only its class in a public thread. Its path and evidence go to a
   maintainer in a private channel the maintainers use (a direct message on
   the team's Slack), never into a public thread or issue. A bot's finding
   reaches a maintainer through the PR's author. It still blocks: it blocks
   on a maintainer's private confirmation instead of on quoted evidence. A
   maintainer is a repository admin.

Only `issue (blocking)` and `objection (blocking)` (§2a) block. Other tags
in use, such as `must:`, `should:` or `[important]`, do not. A reviewer who
means to block uses `issue (blocking)`, or `objection (blocking)` for the
PR's goal.

Mark how you know, as `pr-commenting.instructions.md` asks: "ran it", "read
the code" or "I think". A point that rests on "I think" or "not measured" is
a question, not a blocking point, until someone runs it. A bot that posts
directly, such as Copilot code review, is named by its account; a review a
person posts is that person's (`pr-commenting.instructions.md`, "A human owns
the output"). Either review's blocking points are judged like anyone's, by
this section.

Everything else is a **suggestion**: wording, structure, a nicer shape, a
test or metric that no rule in §1 requires, a subtask someone would split
differently. Post it as `pr-commenting.instructions.md` says. The author
decides: apply it in the PR, or leave it. A suggestion the author leaves
and the reviewer still wants becomes a follow-up issue (§4). A suggestion
never blocks a merge.

A file the PR only moves or renames is reviewed as a move, not as new text.
Check with `git diff -M --summary <base>...<pr-head>` that it shows as a
`rename ... (100%)`, anything less being an edit to review, and
that every reference to the old path follows it.

### 2a. Objecting to the goal

Someone who knows where the project is going in the area the PR touches,
and thinks the PR should not exist at all, because its goal does not serve
the project rather than because of how it is done, tags the point
`objection (blocking)`. Use it sparingly: it is a judgement on the work's
purpose, not on its shape, and the rest of this file still governs the shape.

No change answers an objection: the PR is either kept or closed. State the
PR's goal in a sentence and why the project does not need it; note whether
any RFC, plan or issue asks for that goal. The author and the objector settle
it, live rather than in the thread, bringing in whoever else owns the area.
If the PR is kept, the objection is withdrawn and the review continues under
§2; the objector's approval, once that review is done, releases the hold. If
it is closed, the thread records why.

An objection to a goal that an RFC, plan or accepted issue already sets is
not this: it is a disagreement with that source, and goes to a ruling (§5).

## 3. Rounds: review the delta, not the PR again

- Every review you post is a checkpoint: an Approve, a Request changes or a
  Comment. Your next round covers what changed since, plus your blocking
  points, resolved or not, and your other threads still open. The approved
  SHA is the commit your latest review names on GitHub; the change since
  is `git diff <approved-sha>..<pr-head>`. If the PR was rebased since, use
  `git range-diff <approved-base>..<approved-sha> <base>..<pr-head>`, where
  `<approved-base>` is the commit just below the PR's own commits at the
  approved SHA (`<approved-sha>~<n>` for its `n` commits), not a merge-base,
  which falls below a parent PR's rewritten commits on a stack. The base's own
  commits then stay out of the delta. Outside the delta, two things may
  still block: a break (§2.2), and a contradiction the delta creates,
  wherever its other side lives. Any other point outside the delta is a
  follow-up issue.
- A push after an approval needs a new approval, and a blocking point
  holds the merge until its reviewer approves after raising it, whether it
  stands in a review's body or a thread's first comment, and whether the
  thread is resolved or not. Two exceptions. A dismissed review holds
  nothing, neither its body nor a thread it opened: dismissing takes write
  access and a stated reason, and is how a writer lifts a point its
  reviewer cannot settle. GitHub dismisses only a review that approved or
  requested changes, so for such a point in a comment review a maintainer
  checks the fix and arms the PR by hand, with the reason in a comment:
  `gh pr merge <PR> --auto --match-head-commit <head>` on the head that
  `scripts/arm-pr.sh --check <PR>` printed, never a bare `--auto`
  ([`pr-opening.instructions.md`](.github/instructions/pr-opening.instructions.md)). And
  an approving review settles a point in its own body or threads, unless
  the thread comment is edited after it. The author
  addresses a review, resolves each thread they answered or fixed, an
  `issue (blocking)` one included, and then asks for the next round; the
  reviewer resolves none, and raises again in that round a fix or an answer
  they do not accept. Three threads stay with others: a bot's
  `issue (blocking)` is resolved by a writer other than the author, who
  checked the fix, since a bot never approves; an `objection (blocking)` by
  its objector; and a §2 thread by a maintainer. Resolving one settles the
  thread, not a person's tag in it, which holds until they approve after it.
  A push whose `git range-diff` shows no change to the PR's own commits, such as a
  rebase, needs no new round: the reviewer re-approves the new head, if
  nothing of theirs still blocks. This
  is a convention: branch protection does not enforce it, so an approval
  at an older head still counts and auto-merge can take a pushed head
  before any delta round. So an author disarms auto-merge before any push
  to an armed PR, and arms it again only as
  [`pr-opening.instructions.md`](.github/instructions/pr-opening.instructions.md)
  says: on an approved head with no open thread.
- If you approved text and now find a break in it, say so in those words:
  "my approval at `<sha>` missed this". The break blocks; nothing else
  reopens.
- When no blocking point is open, old or new, the review is done: approve.
  A question of yours that is still open does not hold the approval, since
  a question is not a blocking point (§2).
- Cap: two reviewed heads per reviewer. After that, the author and that
  reviewer settle what is left in a quick live review, as
  `pr-commenting.instructions.md` proposes, or in a written summary of what
  is still open. What the live review does not
  settle goes to standup. The same reviewer reviews the head that carries
  what they settled, reviews any other change in that head as an ordinary
  delta, and approves it unless a blocking point of theirs is still open, one
  sent to standup included.

## 4. Reviews never add scope to an open PR

A requirement, test, metric or subtask raised in review, even a good one,
cannot be required of the PR under review unless a rule in §1 already
requires it. If the author leaves it out and the reviewer still wants it, it
becomes a follow-up issue labelled `follow-up` and with the
RFC's or epic's label (for example `rfc-20-epic-6`). The reviewer who raised
the point files it before approving and links it in the thread. An agent
reviewer drafts it for the person who runs it, who files it. A suggestion
from a bot that runs on its own, such as Copilot, needs no follow-up unless
a person adopts it on the thread; that person then files it. Standup
prioritizes it like all other work. If the author folds such a point in, the
PR reports it on its own line. A plan's estimate stays as merged, and only
standup moves it.

If the new point is big enough to change the plan, it is not review
feedback: give it its own planning PR.

## 5. Silence belongs to the author

This section covers how a PR does its work; whether the work belongs in the
project is §2a.

Where the sources in §1 are silent, the author's choice stands, unless it is
a break (§2.2). A break the PR introduces, exposes or claims to fix blocks
whether or not a source covers it. A reviewer
who thinks the choice hides a real gap shows the gap. The gap then gets
**its own document PR** (a ruling). It is not folded into the open PR, and it
does not block that PR.

## 6. Doc drift blocks, cheaply

In this repository most PRs amend the RFCs and the plans still
being implemented alongside the code, so "the text says something the code
does not" is a contradiction under §2, and the most common blocking finding
we have. Its fix is the **smallest edit** that aligns the sentence with the
code or the sibling plan, never a redesign. After an approval, §3 limits it
to the delta. Finished `.planning/` documents are excluded: they are the
historic archive of how the feature was built (§1), so drift between them and
later code or another document is not a finding, and an author is never asked
to sync them. The exception is a part that stays authority under §1 — a
deferral-ledger row whose `deferred` issue is open, or a passage an active
plan or open issue cites; a ledger row moves under `CLAUDE.md`'s deferral
rules, not as doc sync.

Authors: when a PR writes a new ruling into prose, update in the same commit
every sibling that is authority under §1 (for `.planning/`, only an active
plan or epic, a ledger row whose deferred issue is open, or a passage active
work cites). This saves the next round. A reviewer blocks on such a sibling
the PR makes false, edited or not. Wording that was already stale on the base
is a follow-up issue.

An author's fix answers the finding and adds no new claims. Edit only what
the thread asks, and cite a source instead of restating it. A new claim goes
to a new PR, or is reviewed as new scope.

## 7. Follow-ups need an owner

Standup triages every follow-up issue: keep, drop or schedule. The backlog
is reviewed weekly. An issue leaves only by a recorded decision to drop it,
or through the PR that does the work, as `CLAUDE.md` says for deferral
ledgers; nothing is closed by age alone.
