---
name: task-estimate
description: Estimate DittoFS work in man-days, the one place the scale, the number rules and the method live. Sizes an RFC with no plan yet (the figure its roadmap epic carries), each epic of a plan, each subtask of an epic document, and a loose issue (a follow-up, a deferral row, an audit epic); says where each figure goes and when a parent issue's own Estimate is cleared because its children now size it. Use whenever work is to be estimated, sized, costed or re-estimated ("estimate rfc 12", "how many man-days is epic 4", "size this issue", "/task-estimate 26"), and whenever rfc-to-epic-plan, epic-breakdown or module-audit reach their estimating step. Not for writing a plan or an epic document (rfc-to-epic-plan, epic-breakdown), or for tracking progress against an estimate (burnup).
---

# Task estimate

Every man-day figure in DittoFS's planning comes from this skill: a roadmap epic's, a plan's
epic, an epic document's subtask, an issue's `Estimate`. One scale and one method, so a rough
figure and the refined one that replaces it can be compared. The skills that write documents
(`rfc-to-epic-plan`, `epic-breakdown`, `module-audit`) own the *form* of their estimate lines
and the checks that add them up; this skill owns the *numbers*.

## The levels, and which figure counts

Work is sized at four levels, each refining the one above. A figure is a placeholder for the
level below it, until that level exists:

```mermaid
flowchart TD
  M["milestone issue (a release)<br/>no Estimate"] --> R
  R["roadmap epic: what of one RFC ships in the release<br/>Estimate until its epic issues exist"] --> E
  E["epic issue<br/>Estimate until its subtask issues exist"] --> S
  S["subtask issue<br/>Estimate, always"]
```

- **An RFC with no plan yet** is sized as a whole, and the figure goes on its **roadmap
  epic's** `Estimate` (one per release the RFC ships in, each sized for its own part).
- **A plan** sizes each **epic**; the figure is its estimate line, then its epic issue's
  `Estimate`.
- **An epic document** sizes each **subtask**; the figure is its estimate line, then its
  subtask issue's `Estimate`.
- **A loose issue** (a follow-up, a deferral-ledger row's issue, a bug worth sizing, an audit
  epic) carries its own `Estimate`.

**An issue carries its own `Estimate` only until its children carry theirs.** Once all the
epic issues of a roadmap epic exist with their `Estimate`, the roadmap epic's is cleared;
once all the subtask issues of an epic do, the epic issue's is cleared. From then on the
parent's size is the sum of its children, and an `Estimate` left beside them drifts from it
(the burn-up's Process tab lists one). A roadmap epic's loose sub-issues (a deferral row, a
follow-up) are not its epics: they never clear its `Estimate`, and each keeps its own once
sized (a deferral issue starts with none, `issues.md` 6.6). The commands are `epic-breakdown`'s `issues.md` 6.5.

**Once an issue exists, it holds the figure.** A re-estimate changes the issue's `Estimate`,
never a merged document: documents keep their first figures and are not revised to follow
the issues (`issues.md`, Step 6 opening).

## The scale

**Unit.** Man-days of one engineer, in multiples of **0.25**. This is effort, not calendar
time: no parallelism, no waiting on reviews, other epics or external dependencies. Linear: two
pieces of 2 man-days are 4 man-days. An estimate includes the work's tests, doc comments,
review fixes and whatever the plan's general rules require of it (fuzzing, metrics,
profiling, known-failure bookkeeping).

**Numbers are plain:** `2.5`, never `~2`, `2-3`, `2,5`, `+ E11` or a unit inside the
number. The document checks (`plan-check.awk`, `epic-check.awk`) refuse anything else.

| Man-days | Typical work |
| --- | --- |
| 0.25 | a very small change: wording or a comment, a minor visual tweak, a one-line default |
| 0.5 | a type or constant set with tests; a doc table; a config key |
| 1 | a small codec, or one well-specified function with edge-case tests |
| 2 | a component with a few interacting rules, or about five conformance checks |
| 3 | concurrency, crash safety or on-disk ordering in one component |
| 5 | a subsystem's core algorithm under race or crash testing; the ceiling for one subtask |

**Weight upward** for crash or durability semantics, lock ordering, per-OS code, anything
verified only with fault injection, and burn-down work whose size cannot be known in advance
(estimate it, and name it as an open point or a risk). **Weight downward** for pure
declaration work: signatures, stubs, types the RFC already states.

**Do not drop work because nothing names it:** tests and fuzz targets, CI wiring, metrics,
docs, the review or freeze step and per-platform variants each belong somewhere. Size
test-catalogue work by the number of checks the RFC names, not by the number of bullet
families.

## Sizing each level

Read the sources first: the RFC sections the work implements (the plan says *what* to build,
the RFC says how hard it is: its MUSTs, edge cases, conformance checks, concurrency rules),
and the code it changes. Large RFCs exceed one `Read`: list the headings (`rg -n '^#'
<rfc>`) and read by section, skipping none the work implements.

### A subtask (an epic document's §6, or a new subtask issue)

Place it on the scale and weight it. A subtask is ideally up to 5 man-days; one over 5 says
why it cannot be split, and one that cannot be placed on the scale is not understood yet:
split it along what it touches. The figure is the subtask's estimate line
(`epic-breakdown` Step 4 gives its form) and, once its issue exists, the issue's `Estimate`.

### An epic (a plan's §5)

The plan's epic is an outline, so its figure is a first, higher-level one; the epic
document's subtasks refine it.

1. Place each piece of the epic's expected content roughly on the scale; most land at 1–3
   man-days. Do not write per-piece figures into the plan.
2. Add the work the outline does not name but the epic owns ("Do not drop work" above).
3. Weight the sum as the scale says.

An epic "planned after Sx" is sized like any other: Sx is a blocker, and an estimate leaves
waiting out. If the interface it waits for is still open, size it on the likeliest shape and
name it among the least certain figures. The figure is the epic's estimate line
(`rfc-to-epic-plan`, "Estimate lines") and, until its subtask issues exist, its epic
issue's `Estimate`.

### An RFC with no plan (a roadmap epic's `Estimate`)

A rough figure, so the release can be sized before anyone plans the RFC. The plan replaces
it: once the plan's epic issues exist with their `Estimate`, the roadmap epic's `Estimate` is cleared.

1. **Find the units.** Cut the RFC along its own seams (its numbered sections, or the
   components it names), and call them **steps**: they are not the plan's epics, which only
   the plan cuts. An RFC split across releases is sized once per roadmap epic, for the
   part that roadmap epic's body says ships in its milestone.
2. **Break each step into pieces** of up to 5 man-days and place each on the scale; a
   bigger piece is not understood yet, so split it. Add the work no section names but the
   step owns (tests, CI wiring, fuzz targets, metrics, docs, per-platform variants), and the
   fixed epics every plan has (`rfc-to-epic-plan`, Step 2: the interfaces, the red e2e
   suite, the integration and the e2e-green epics). A part the RFC defers ("planned after",
   `status: deferred`) is still sized, marked **provisional**, with the reason; a
   provisional piece says `provisional` in its name.
3. **Add up with a script**, never by hand. Keep the table in a scratch file, one row per
   piece (`| <step>.<n> | <piece> | <man-days> |`), and sum it. The script names every
   figure that is not a plain multiple of 0.25 and exits 1, so fix those rows and run it
   again:
   ```bash
   awk -F'|' '/^\| *[0-9]+\.[0-9]+ *\|/{
       if ($4 !~ /^ *[0-9]+(\.(25|5|75))? *$/) { printf "bad figure, line %d:%s(want a multiple of 0.25, written plain: 2 or 2.5, not 2.0 or 2.50)\n", NR, $4; bad=1 }
       split($2,a,"."); s=a[1]+0; d[s]+=$4; t+=$4; if ($3 ~ /provisional/) p+=$4 }
     END{ for (k in d) printf "step %s\t%g\n", k, d[k] | "sort -k2n"; close("sort -k2n")
          printf "TOTAL\t%g\nWITHOUT PROVISIONAL\t%g\n", t, t-p; exit bad }' <table.md>
   ```

No file is written to the repository. The figure goes on the roadmap epic's `Estimate` (`issues.md` 6.5's `item-edit`), set
only when the user asks; the table goes in the report.

### A loose issue

Size it like a subtask, or, when it is bigger than 5 man-days, like an epic from its own
description. A deferral-ledger issue is sized when someone takes it up, not when the ledger
is filed (`issues.md` 6.6 creates it with no `Estimate`).

## Report

The figure and, at whatever length it takes, how it was reached: for an RFC, the step table
and its total (and the total without provisional parts, if any); for an epic, its pieces
roughly placed; for a subtask, the scale row it sits on. Name the figures least certain and
why: unknowable burn-down, external dependencies, provisional parts, assumptions. Write
no `Estimate` on GitHub unless the user asked.
