# RFC 2 — the carver: implementation plan

**Scope:** all of [RFC 2, the carver](../docs/internals/rfcs/rfc-2-carver.md): the chunker,
the carver, chunk and block identity, and the block assembler. Its status is `draft`, not
`deferred`, and the whole RFC is planned. Related RFCs, all **constraints only**:
- [RFC 0](../docs/internals/rfcs/rfc-0-data-lifecycle.md) (§1.2, §2.1, §2.2, §5.2) and
  [RFC 1](../docs/internals/rfcs/rfc-1-journal.md) (§3.2, §3.3: holes and offers), which shape
  the carver's inputs; [RFC 28](../docs/internals/rfcs/rfc-28-journal-format.md) is not touched.
- [RFC 3](../docs/internals/rfcs/rfc-3-syncer.md), [RFC 4](../docs/internals/rfcs/rfc-4-remote-tier.md)
  and [RFC 5](../docs/internals/rfcs/rfc-5-transforms.md), the other three components of the
  offload programme, each with its own plan: the seams this plan assumes with them are in §3.2
  and §4.2.
- [RFC 8](../docs/internals/rfcs/rfc-8-engine.md), whose offload part composes the carver and the
  assembler (§2.1, §2.4, §2.6, §6.2 to §6.7, §7.8); that composition is
  [`rfc-8-offload-engine-plan.md`](rfc-8-offload-engine-plan.md)'s, being written alongside this one.
- [RFC 6](../docs/internals/rfcs/rfc-6-block-metadata.md) (§3.5 zero refs, §4.1 one commit per block),
  [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) (relocation mints a new name),
  [RFC 12](../docs/internals/rfcs/rfc-12-snapshots.md), [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md)
  (Appendix B: `Target`, the block target, the keys), [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md)
  (§4.2.1, the namespace ID's raw bytes), [RFC 26](../docs/internals/rfcs/rfc-26-catalog-backups.md),
  [RFC 27](../docs/internals/rfcs/rfc-27-namespace-migration.md) (§2.4, §2.7: imports and re-homes).
- [RFC 25](../docs/internals/rfcs/rfc-25-observability.md) and [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md):
  the rules every epic follows (§1.5 rules 3 and 6).

**Tracks:** A, B and C (§3.4).
**Programme:** [#5488](https://github.com/cubbit/dittofs/issues/5488), "offload: RFC 2–5 and the
engine's offload part", release v1.1; roadmap epic [#3618](https://github.com/cubbit/dittofs/issues/3618).
It builds on the journal-only engine, #3119's stage 3
([`rfc-8-journal-only-engine-plan.md`](rfc-8-journal-only-engine-plan.md)), and on the journal
([`rfc-1-journal-plan.md`](rfc-1-journal-plan.md)). Composing the carver into the engine and the
node is the RFC 8 offload plan's, so this plan's integration keeps only what is the carver's own,
and what waits on that composition is planned after a synchronisation point named for it (§3.2).
GC (RFC 9) is not in the programme.
**Naming:** **v1** is `pkg/block/carver` and `pkg/block/chunker`, with the rest of the v1 block
tier, deleted by #3119's stage 4 (D8 of [`rfc-16-store-cutover-stage4-plan.md`](rfc-16-store-cutover-stage4-plan.md),
PR #5484). **v2** is the carver RFC 2 describes, built here at a new path, `pkg/carver`, as the
programme decided for all four offload components; nothing waits on #5484.
**Cross-plan contract:** the five offload plans agreed one contract after their joint review: the
synchronisation points are the RFC 8 offload plan's, cited as `RFC 8 offload plan S<x> <name>`
(§3.2); the node's content wiring (`internal/node/content`) imports the carver, as amended RFC 0
§1.2 (#5774) lets a composer import an implementation; one nightly `fuzz` suite, the golden-vector script and
the corpus fetch are registered here and shared (§1.4).
**RFC 2 amendments in this pull request:** §5.1, §5.7: the dedup lookup lands with its first
caller, the dedup oracle, and the first release's `Add` takes no lookup and returns no error
(D3); P2, A3, A7, §2.4, §5.1 and §5.4: a block must close early at the key budget `K`, counting
the keys of the zero refs its commit writes (those outside every block's span join the nearest
block) and the per-block and per-file keys, and counts as a short block that A3 does not limit;
no chunk passes `K` alone, because the caller ends a stretch, as real, before one could, down to
one byte past its start (§2.4), so a commit is never split, and RFC 6 §5.2's floor makes every
stretch progress (D3); §3.2, §3.3, §3.4, §3.5: *m* switches at `Target` on the chunk's length
before the byte under test, a passing byte ends its chunk, the first byte tested is at index
`Min` − 1, and an end at the key budget moves a stretch's start; §3.7 and §9: both keys are
`[32]byte`, an all-zero chunk-ID key is refused, and the chunking key must agree with the
encryption flag, an all-zero one refused, with a fuzz check (D4); §1.1 and §1.2: the carver may
import RFC 16's `entity` package, a contract under amended RFC 0 §1.2, its root package is its
contract and its code lives in subpackages, and a chunk's hash is an `entity.ChunkHash` (D1,
D9); §5.6: randomised assembly hides nothing (§6); §9.1, §10.1, §10.3, §10.4, §10.5, §10.6: the
allocation counts run per pull request and skip under the race detector, the golden vectors'
second architecture and the full-size fault sweep nightly, and K4 on the corpus by hand, with
edit stability checked per change on seeded input, one byte inserted, every chunk starting more
than 2 × `Max` past the edit kept, as §9's B4 row says; K4's target excuses the chunks within 2 × `Max` of the end
of each chain of shared cuts at `Max` past the edit, which random input never makes (§1.4). This pull request merges after
the RFC 8 offload plan's (#5528) and after #5774, which carries the RFC 0 §1.2 amendment rule 7
cites.
**Transition:** new installations only, as #3119 decided. v1 and v2 never run in one binary, so no
name carries a version, and v2 neither reads nor migrates anything v1 wrote. No epic touches v1
code.
**Inputs settled with the user (Step 0):** the RFC path; v1 and its deletion; the related RFCs as
constraints only; the branch, `develop`; the programme #5488; no dashboards; the output path; the
whole RFC planned; the package path and the deferral of what has no caller in v1.1. **Defaults used:** none beyond those. Epic issues are not created before this
plan merges; epic 2 needs none (§1.4).

---

## 1. Introduction

### 1.1 What we are building

The carver and the block assembler of RFC 2's "Start here" and §1: pure functions from bytes to
chunk boundaries and IDs, and from chunk streams to block plans, with the block name of §4.2. They
read no disk, call no network and hold no state (RFC 2 §1.1, §1.3), so every epic tests them with a
byte slice and a closure.

| v1 | v2 |
| --- | --- |
| `pkg/block/chunker` | `pkg/carver/internal/chunker` (D1, D2) |
| `pkg/block/carver`, block assembly included (RFC 2 Appendix A, last row) | `pkg/carver`, the contract, with `pkg/carver/carve` and `pkg/carver/assembler` (D1) |
| the chunk profile per share, from the host file (RFC 13 Appendix A, row C1) | `Target` per namespace, a bound setting (RFC 13 Appendix B): its settings section declared in `pkg/carver/section` by epic 3, its validator calling epic 1's check of a `Target` alone, added to the node's table by the RFC 8 offload plan's epic 21 |
| `blockstore.journal.chunk_size`, `.chunk_max` | dropped (RFC 13 Appendix C's dropped keys) |
| on-disk content cut by v1 | none: new installations only |

**Dependency limits.** RFC 2 §1.1, as amended here, allows the standard library, a BLAKE3
implementation and RFC 16's `entity` package, a contract (D9), and an import test enforces it
from epic 1. The repository already depends on
`lukechampine.com/blake3`, which has the key-derivation and keyed modes and the extendable output
RFC 2 §3.2 and §4.2 use (`go.mod` on `feat/storage-v2`, v1.4.1: `DeriveKey`, `New` with a
key, `Hasher.XOF`); `pkg/metadata/entity/fold.go` imports it too, so #5484's deletion of v1 keeps
it. Epic 2 checks each mode against an independent vector.

### 1.2 How the plan is organised

Epics 1 and 2 are the team's and run first: the frozen surface, and the test components every
later epic checks against (a reference chunker written straight from RFC 2 §3.2, golden vectors
computed by an independent implementation, seeded inputs and the corpus). Three middle epics
follow RFC 2's seams, one per track: the chunker (§3, §6), the carver with chunk and block
identity (§2, §4, §7), and the block assembler (§5). Composing the carver into the engine is the RFC 8 offload plan's
(its epics 15 and 21), so this plan's one integration epic, epic 6, freezes the default `Target`
once a pass runs end to end (S3). Epic 7 runs what no per-change suite runs: the benchmarks on
the reference box, fuzzing at full size, the second architecture.

### 1.3 What epic 1 must deliver

The exported surface of D1's packages, frozen at S1, which is RFC 8 offload plan S1a "carver
interface agreed", with stub bodies. S1 is final: epic 1 also settles the assembler inputs the
pipeline supplies (D3): the key budget `K` with each chunk's worst-case keys, a zero ref's
included, and a commit's per-block and per-file keys (RFC 2 P2, §5.1 as amended), the lookup (deferred), the all-zero flag and each chunk's age.

- `carver`, the root, is the contract (D1): the settings value's type, `Chunk` (§1.2), the
  assembler's chunk input and plan types, and the error set of §1.2, §3.7, §7 and §10.2. It
  declares no function, and the engine imports only it.
- `carve`: the settings value's constructor from a namespace's `Target`, its encryption flag,
  its chunking key and its chunk-ID key (RFC 2 §3.2, §3.7, §4.1, §6; D4); the check of a `Target`
  alone (§3.7's three `Target` refusals), which the settings constructor calls and `Target`'s
  settings section calls with no key material (epic 3); `Cut` (§1.2, §2.1, §2.2,
  §2.4); the chunk-ID function and the block name (§4.1, §4.2), which the node's content wiring
  hands the RFC 8 pipeline and RFC 4's codec as functions, for its read checks (RFC 4 §3.4) and
  its whole-block read (D9).
- `assembler`: the concrete fold of §5.1, with no lookup and no error in the first release, and
  its constructor, which refuses a block target out of §5.2's range (D2, D3).
- RFC 2 §1.1's import test over every package of the tree, test packages included in its
  allowlist (rule 7), following the `go/build` walk of the journal's `TestImportRule` on
  `feat/storage-v2`, which the engine's import walk repeats with a per-package allowlist. v1's
  `pkg/block/carver/foreign_imports_test.go` is not the model (rule 7).

The chunker's boundary search stays internal (D2): no consumer outside the carver calls it.
Nothing in epic 1 declares an interface: the engine declares its own over the root's types
(RFC 8 §2.1), and the node's content wiring hands it `carve`'s functions and the fold.

### 1.4 What epic 2 must deliver

**No red suite, and no epic issue needed for it.** RFC 2's suites paragraph (§10.6, as amended
here) puts every check in `unit`, and the allocation counts in an option of `unit` named for the
carver, `carver-allocs`, `tier: pr`. Neither keeps a `known.yaml`, so no test of this plan lands
red: each lands green with the epic that makes it pass.

**Registered by epic 2** in `test/suites.yaml`, each with its line in RFC 2's suites paragraph and
`docs/internals/testing.md` regenerated with `dt docs`. A group lists suites, not options
(`groups:` in `test/suites.yaml` on `feat/storage-v2`), and epic 2's one suite is shared, so the `carver`
group comes with the carver's own suite, `carver-bench`, in epic 7, as the RFC 3 and RFC 4 plans
register `syncer` and `remote`.
- `unit`'s `carver-allocs` option, `tier: pr`, running the allocation counts by name, as
  `adapter-allocs` does (in `test/suites.yaml` on `feat/storage-v2`; develop has no such
  option). The allocation tests skip under `-race`, as the adapters' do, so `unit`'s raced run
  skips them and `carver-allocs` is the only place they count.
- The one nightly `fuzz` suite of the offload plans, a `go test -fuzz` per target, with the
  reference chunker's own bounds property as its first target; epics 3 to 5 add theirs, and the
  RFC 4, 5 and 8 plans add their own targets and their RFCs' suites-paragraph lines.

§1.5's instruction says epic issues exist before epic 2's pull request because red tests name
them; here no test is red, so that clause has nothing to apply to.

**The scenario catalogue, by source.** Each check lands in the epic named:
- RFC 2 §9's rows: the chunker rows in epic 3; the carver and name rows in epic 4; the consumer
  rows in the plans of their consumers (§6.1).
- RFC 2 §5.7's check table, and A1 to A7: epic 5.
- RFC 2 §10.1's golden, property, differential and fault kinds, §10.2's edge cases and §10.3's
  fault sweep: epic 3 for the chunker's, epic 4 for the carver's, sized for `unit` as D8 says.
- RFC 2 §10.4's per-change counts, as amended: epics 3 and 4; §9.1's K1 to K5 and §10.5's
  targets: epic 7.
- RFC 2 "Start here"'s five scenarios: each is one of the rows above, run as written.
- From v1's history, as regression checks the rows above already make: RFC 2 Appendix A.1 (masks
  that ignore `Target`), A.2 (warm-up over the whole chunk), and the "not yet" answer of
  Appendix A's sixth row.

**The test components**, in `pkg/carver/internal/carvetest`:
- **The reference chunker**: RFC 2 §3.2's derivation written literally, one byte at a time, by an
  engineer other than epic 3's. It is the independent implementation §9's derivation row and
  §10.1's differential kind ask for, and computes the golden boundaries (D6).
- **The golden vectors** of D6, from one script, and the check of the BLAKE3 library's three
  modes against them. The RFC 5 plan adds its chain-ID vector to the same script.
- **Seeded inputs** of RFC 2 §10.2's content kinds.
- **The corpus** fetch and cache, for K4 and K5 (D7), which RFC 5's plan reuses.

The awkward readers of RFC 2 §10.2 are `testing/iotest`'s and an `io.MultiReader` over an error
reader; the one `iotest` lacks, zero bytes with no error, is a few lines in epic 4's tests.

### 1.5 General rules for each epic

> **Instruction for whoever expands an epic into its detailed description and subtasks,
> human or AI:**
>
> - **Creating an epic from this plan: use the `epic-breakdown` skill.** Whenever the user
>   asks to create an epic from this plan, or to expand, detail or break one down, run the
>   `epic-breakdown` skill (`.claude/skills/epic-breakdown/SKILL.md`) on this plan and that
>   epic, rather than writing the epic document freehand. It extracts the RFC's MUST and
>   MUST NOT into numbered requirements, estimates each subtask in man-days and suggests
>   the pull requests. A human doing it by hand follows the same skill.
> - **Epic and subtask, nothing else.** The units of work are the epic and its subtasks,
>   with subtask ids `<e>.<n>` (`subtask 4.3`, or `T4.3` for short), assigned by the epic
>   document. No other word names
>   them: not task, ticket, story, step or phase, in headings, tables, ids or prose.
> - **The epic stands alone for what to build.** Its requirements, subtasks and decisions
>   are in the epic document itself, which never refers to this plan for them or says "see
>   the plan": the RFC sections it implements, the interfaces it builds on, the
>   subtasks, and a short legend of the names it borrows from this plan (E1, E2, S1, the
>   integration epic, …). It cites the numbered rules below, without copying them, in a
>   table of how each applies: each row names its rule by number and bold title, which
>   says what the rule requires, and the table links this §1.5 with a full link (the
>   plan's path and the section's anchor) and the `CLAUDE.md` sections that hold a rule,
>   so the epic reads alone and its reader can still open each rule's text in one click.
> - **The epic document records decisions, not progress, like this plan.** It has no
>   status fields, no checkboxes to tick and no sections to keep up to date as the work
>   goes on. It is revised through a pull request only when a decision changes.
> - **Subtasks are not pull requests.** A subtask is ideally up to 5 man-days. The owner
>   ships subtasks as they see fit, one pull request each or several together; the epic
>   document only suggests a grouping, each suggested pull request ideally up to 15
>   man-days. Cut and group by logic, readability, dependencies and a deliverable that can
>   be named, not to hit a number.
> - **Every subtask states how it meets each rule that applies to it.** A rule that does
>   not apply is named, with the reason.
> - **In the issue tracker, once each document merges,** following `epic-breakdown`
>   Step 6, their one description. Issues point at the documents and copy nothing; once
>   created, their `Estimate` and blocked-by links are the current estimate and
>   dependencies, and the documents are not revised to follow them. The
>   epic issues exist before E2's pull request lands, because each red test's
>   `known.yaml` entry names one; subtask issues come once their epic document has
>   merged. The release an epic ships in is set by the RFC's roadmap epic that its epic
>   issue sits under, never in a document and never on the epic issue on its own: the epic
>   issue and its subtask issues copy that roadmap epic's milestone, and an epic changes
>   release only by moving under the roadmap epic of the other release.

1. **Independent unit tests.** Each epic carries its own unit tests, over epic 2's components
   and the packages of the epics it depends on once landed. The carver needs no test double at
   all (RFC 2 §1.3); the assembler takes no lookup in the first release, and once the dedup oracle
   adds one, its tests pass a function over a map (RFC 2 §5.7). E1 declares no
   internal interface for a test to stand in for (rule 12).
2. **Fuzz tests where relevant** (`CLAUDE.md`, "Writing tests", "By kind"). The carver parses
   nothing off a disk or a wire, so its fuzz targets are RFC 2 §10.1's properties: random bytes and
   random valid settings into the chunker and `Cut`, asserting §8's C2 to C4 and C7 and agreement
   with the reference chunker; random settings into the settings constructor, asserting §3.7's
   refusals; random chunk streams into the assembler, asserting §5.7's A1, A2 and A4 to A7.
3. **Observability follows RFC 25, with RFC 2's exception.** RFC 2 §1.1 limits the carver's
   dependencies, and §2.3 with RFC 25 §2.8 says it keeps no counters: its caller derives the
   `carver_` series. So no epic here takes a logger, a registry or a tracer, and the bridge to RFC
   25 is the engine's, not this plan's integration epics' (§6.1).
4. **Profiling.** No package starts a goroutine or opens a descriptor, so leak checks do not
   apply. The hot paths carry allocation assertions: the boundary search and `Cut` (RFC 2 §10.4),
   and the assembler's memory against chunk size (RFC 2 §5.5). They run in `unit`'s
   `carver-allocs` option on every pull request (§1.4).
5. **Public interface and internals.** Tests cover the internal chunker and the exported surface.
   A value carried to a consumer outside this plan (a chunk ID into RFC 4's header, a plan into
   the RFC 8 pipeline) is tested at that consumer (`CLAUDE.md`, "Verifying a change"; RFC 2
   §10.1's last paragraph). No concurrency test: RFC 2 §10.1 says there is nothing two calls share.
6. **Known failures shrink.** No suite here keeps a `known.yaml` (§1.4), so no test lands red; a
   test written ahead of its code waits in its epic's branch. This departs from `CLAUDE.md`'s
   "A test written before its code lands red, as a known failure": CI does not confirm such a
   test fails on its assertion, so the epic's author breaks the code it guards and watches it
   fail before the pull request (rule 10).
7. **v2 ignores v1, and imports only what RFC 0 §1.2 allows.** No import of, copy from, or
   behavioural dependence on v1's `pkg/block/carver` or `pkg/block/chunker`, its code and its
   measurements' code included. Amended RFC 0 §1.2 (#5774) lets a component import another
   component's contract, never its implementation, and checks the imports transitively. Epic
   1's import test applies it with RFC 2 §1.1: it walks every package of the tree and all that
   each one imports, transitively, test packages included, against an allowlist per package.
   - `pkg/carver`, the contract, may import the standard library and `pkg/metadata/entity`, the
     value types RFC 16 §2 keeps in one package, which is a contract (D9). Its own imports,
     BLAKE3 and `github.com/google/uuid`, come with it.
   - `pkg/carver/carve` and `pkg/carver/assembler` may also import BLAKE3, the root and the
     carver's internal packages.
   - `pkg/carver/section` may import the root and `pkg/carver/carve`, and nothing else. It never imports
     `pkg/settings`, `pkg/metrics` or `pkg/health`: each holds a contract and its implementation
     together, so under amended RFC 0 §1.2 it counts as an implementation, and only the two
     composers import it (the split is tracked in #5775). The section states `Target`'s row as
     plain values, and the node's content wiring registers it and hands the carver each
     namespace's `Target` as a plain value. `pkg/carver` never imports the section.
   - The node's content wiring (`internal/node/content`) imports the carver, as RFC 0 §1.2 lets
     a composer do. The carver never imports it.

   No package copies a provider's types or errors to avoid an import. v1 is deleted by #5484.
8. **Real dependencies for properties of those dependencies** (`CLAUDE.md`, "Writing tests").
   Three checks need the real thing: the golden vectors on a second CPU architecture (RFC 2 §10.1
   "Architecture", B2), the speed measures on the reference box and on two CPU architectures
   (RFC 2 §9.1 K1 to K3), and the
   default `Target` measured through the real offload path (RFC 2 Appendix C). Everything else is
   a pure function of bytes and settings.
9. **Code comment conventions** (`CLAUDE.md`, "Code comments"). RFC 2 §6's `ponytail:` goes at
   the keyed gear table's construction, and §5.2's `decision:` at the block-target check.
10. **A test must be able to fail** (`CLAUDE.md`, "Writing tests"), and nothing else would catch
    the change it guards. The golden vectors guard the derivation; agreement with the reference
    chunker guards nothing the goldens do not unless it runs over random input and settings,
    which is why it is a property.
11. **A symbol is exported only if the RFC's interface uses it.** The one importer is the RFC 8
    pipeline; RFC 4's codec calls the chunk-ID and name functions only as functions the engine
    hands it, and imports nothing of the carver (§1.3, D9). Everything exported is frozen at S1; the chunker is
    internal.
12. **Each subtask creates only what it declares.** No empty package and no stub without a
    caller, except epic 1's exported surface, whose stub bodies are frozen at S1 before their
    callers, the RFC 8 offload plan's epics 15 and 21, exist (§1.3): `internal/chunker` lands with epic 3, `internal/carvetest` with epic 2, each with its
    first consumer. The dedup lookup lands with the dedup oracle (RFC 2 §5.1, as amended).

## 2. Epics at a glance

| # | Epic | Content | Subtasks | Man-days | Track | Blocks |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | **Interfaces** ⛔ | the exported surface of `carver`, `carve` and `assembler`, stubbed, the pipeline's inputs settled; the error set; the §1.1 import test | 4 | 3.75 | team | **everything** |
| 2 | **Test foundations** ⛔ | the reference chunker, the golden-vector script and the BLAKE3 modes check, seeded inputs, the corpus fetch; `carver-allocs` and the nightly `fuzz` suite registered | 5 | 8.5 | team | 3, 4, 5, 7 |
| 3 | **The chunker** ⛔ | settings derivation and refusal, `Target`'s settings section, the gear tables, the boundary search | 7 | 12.5 | A | 4, 7 |
| 4 | **The carver and identity** | `Cut`, artificial ends, errors, chunk IDs, block names | 7 | 13.5 | B | 6, 7 |
| 5 | **The block assembler** | the fold without a lookup, P1 to P6, the key budget, the short last block, the block-target range | 7 | 10.5 | C | 6, 7 |
| 6 | **Integration: the default `Target` on the real path** 🔀 | RFC 2 Appendix C's measurement plan through the composed pipeline; §11's default frozen before the release writes content | planned after S3 | planned after S3 | team | 7 |
| 7 | **E2E green** | K1 to K3 nightly on the reference box and a second architecture, K4 and K5 by hand, full-size runs nightly | 5 | 8.5 | team | — |
| | **Total** | | **35** | **57.25** | | |

**Plan estimate: 35 subtasks, 57.25 man-days, not counting epic 6.**

RFC 2 is 1,635 lines, which gives N = 4. Its cohesive areas are three: the chunker and the
carver, RFC 2 §1.2's two layers, and the block assembler, which §1 and §5 make a separate layer.
The block name joins the carver, since §1.2 puts all of §4 there, rather than make a fourth epic
of about two man-days. Composing the carver into the engine is not an epic here: it is the RFC 8
offload plan's epics 15 and 21 (§6.1).

⛔ = blocker: other epics cannot finish until this one has delivered.
🔀 = synchronisation point: the team converges, or the epic waits on what another plan delivers.

## 3. Synchronisation points, blockers and the split

### 3.1 Dependency graph

```mermaid
flowchart TD
  E1["E1 Interfaces ⛔"]:::blocker --> S1(["S1 = RFC 8 offload plan S1a carver interface agreed"]):::sync
  S1 --> E2["E2 Test foundations ⛔"]:::blocker --> S2(["S2 reference and goldens in place"]):::sync
  subgraph A["Track A"]
    E3["E3 The chunker ⛔"]:::blocker
  end
  subgraph B["Track B"]
    E4["E4 The carver and identity"]
  end
  subgraph C["Track C"]
    E5["E5 The block assembler"]
  end
  S2 --> E3 & E4 & E5
  E3 -. "the boundary search, for Cut" .-> E4
  E4 & E5 --> S3(["S3 = RFC 8 offload plan S3 a pass runs end to end"]):::sync
  X6(["RFC 8 offload plan S6: journal epic 9b, #3379"]):::sync -. "Offload, OffloadMany" .-> S3
  S3 --> E6["E6 The default Target on the real path 🔀"]:::sync
  E2 & E3 & E4 & E5 --> E7["E7 E2E green"]
  E6 -. "the default frozen closes it" .-> E7
  classDef blocker stroke:#c0392b,stroke-width:3px
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

### 3.2 Synchronisation points

The points the offload plans share are the RFC 8 offload plan's, by its names. This plan's S1
and S3 are two of them; S2 is its own.

- **S1 🔀 RFC 8 offload plan S1a carver interface agreed** (end of epic 1). The team reviews every
  exported signature with the RFC 8 offload plan's and RFC 4 plan's authors, since their code
  calls it. It is final: the inputs the pipeline supplies to the fold are settled in epic 1
  (D3), not after it. §6 point 2 does not move it: it is the node's table.
- **S2 🔀 Reference and goldens in place** (end of epic 2). The reference chunker agrees with the
  golden tables and boundaries; the BLAKE3 modes match the independent vectors; the inputs, the
  corpus fetch and the two suites exist. Epics 3, 4 and 5 start. The golden boundaries freeze on
  amended RFC 2 §3.2's reading, the length counting only the bytes before the byte under test;
  another reading would move every boundary, a migration (RFC 2 §3.6).
- **S3 🔀 RFC 8 offload plan S3 a pass runs end to end** (external). A workload written through
  the journal is offloaded through the carver, the assembler and the syncer, with offers bounded
  and widened as RFC 8 §6.7 says; it is the end of the RFC 8 offload plan's epic 16. It needs
  epics 4 and 5 landed (its S5, with RFC 3's syncer), and its S6, the journal's offload half: on
  `feat/storage-v2` the journal's `Offload` and `OffloadMany` are declared and answer
  `ErrNotImplemented` until the journal plan's epic 9b (#3379) lands.
  Epic 6 starts here.

### 3.3 Blockers

| Epic | Blocks | Why |
| --- | --- | --- |
| ⛔ E1 | every epic | the frozen surface every test calls |
| ⛔ E2 | E3, E4, E5, E7 | the reference chunker, goldens, inputs, corpus fetch and suites |
| ⛔ E3 | E4 (`Cut`, dotted), E7 | `Cut` asks the chunker for every boundary; E7 benchmarks it |
| E4 | S3, E7 | the pipeline calls `Cut` and the name; E7 benchmarks `Cut` |
| E5 | S3, E7 | the pipeline drives the fold; E7 fuzzes it at full size |
| E6 | E7 (dotted) | E7 closes once the default is frozen; nothing else in it waits |
| S3 (external) | E6 | the composed pipeline the sweep runs through; it waits on the journal plan's epic 9b (#3379) |

**Release gate.** Epic 6 lands before the release writes content: RFC 2 §3.6 makes a later change
of the default a migration. The programme holds it as a v1.1 release gate in #5488.

### 3.4 Splitting the work

- **Track A — the chunker.** Epic 3, from S2. It lands the boundary search first, since track B's
  `Cut` needs it, then the keyed tables, `Target`'s settings section and the conformance rows. After
  it, epic 7's K1 benchmark and the second-architecture cell.
- **Track B — the carver and identity.** Epic 4, from S2. Until epic 3's boundary search lands it
  builds what needs no chunker: the chunk-ID function, the block name and its golden vector, the
  fault-sweep harness. Then `Cut`, its edge cases and faults. After it, epic 7's K2 and K3 and the
  full-size fuzz runs.
- **Track C — the assembler.** Epic 5, from S2; it needs nothing of tracks A and B, since its
  tests fold synthetic chunk streams. After it, epic 7's K4 and K5 reports, then epic 6 at S3.
- **Where the team converges.** Epics 1 and 2 at the start; epic 6 at S3. Once epic 7's pieces
  are done, tracks A and B have nothing left in this plan, and track C waits on S3: those idle
  stretches are named here and filled outside this plan.

## 4. Implementation decisions

### 4.1 Directory layout

```text
pkg/carver/                    E1: the contract: the settings value's type, Chunk, plan types, errors
pkg/carver/carve/              E1 → E4: the settings constructor, Cut, chunk ID, block name
pkg/carver/imports_test.go     E1: RFC 2 §1.1's import rule over the tree
pkg/carver/internal/chunker/   E3: gear tables, masks, the boundary search
pkg/carver/internal/carvetest/ E2: reference chunker, seeded inputs, golden script, corpus fetch
pkg/carver/section/            E3: Target's settings row as plain values, no pkg/settings
pkg/carver/assembler/          E1 → E5: the fold of RFC 2 §5
pkg/carver/*/testdata/         E2: golden vectors; E3 to E5: fuzz seeds
```

### 4.2 Decisions

- **D1. The carver lives at `pkg/carver`**, the chunker internal to it, as the programme decided
  for the four offload components (`pkg/carver`, `pkg/syncer`, `pkg/remote`, `pkg/transform`). It
  starts without waiting on #5484, and the import test covers the whole tree from one root.
  The root package is the carver's contract, its value types and errors, and the code lives in
  subpackages (`carve`, `assembler`), as RFC 8 §2.8 has `pkg/transform` do: the engine holds the
  carver through `Deps` and imports only the root, and the node's content wiring imports the
  rest (amended RFC 0 §1.2).
  Prior art: the journal-only engine plan, which built v2 beside v1 at `pkg/block/enginev2` until
  #3645 deleted v1 and moved v2 to the plain name; `pkg/carver` needs no such move.
  Applied by epic 1.
- **D2. The chunker is an internal package; the assembler is a concrete type.** RFC 2 §1.2's
  shapes are indicative. No consumer outside the carver calls the boundary search, so it is not
  exported; the package boundary still keeps RFC 2 §1.2's two layers apart, since the carver
  sees no fingerprint. RFC 2 §5.1 shows `Assembler` as an interface; the engine declares its own
  interface over the concrete type, so the lookup added with deduplication is additive and costs
  no migration. Prior art: restic's `chunker` package exports one chunker type and keeps its
  tables internal (from memory); Go's "return concrete types" convention. Applied by epics 1, 3
  and 5.
- **D3. The pipeline's inputs to the fold are settled at S1.** The dedup lookup is not one: it
  lands with the dedup oracle (RFC 2 §5.1 as amended), so the first release's fold carries every
  chunk that is not all zeros, and returns no error. Each chunk's input carries its all-zero
  flag, set by the caller, which holds the bytes in `emit` (the assembler never sees bytes, RFC 2
  §5.5), and the time of its oldest byte, supplied by the caller; `Finish` takes the current time
  from the engine's clock (RFC 2 §5.4). The journal's offer carries versions and no time
  (`journal.Offer` on `feat/storage-v2`); its one age is per file, the oldest dirty write
  `Handle.DirtyFiles` yields. Deriving a chunk's age
  is the RFC 8 offload plan's Carve state (its epic 15), and the fold only takes it: in v1.1 each
  chunk's age is its file's oldest dirty write, never younger than the truth, so A3's ceiling
  holds and a short block may go out earlier than needed. The `ponytail:` for it goes where the
  Carve state assigns the age, and a time per extent is a ledger row (§6.1). The fold also takes
  the key budget `K` and, per chunk, the worst-case keys it adds to the block's commit, a zero
  ref's included, with the commit's per-block and per-file keys, counted by the caller (RFC 8
  §6.3); it charges the per-block keys once a block and the per-file keys once for each file in
  it, and closes a block early, at a chunk boundary, before a chunk that would pass `K` (RFC 2
  P2, A7 as amended); the pipeline cutting a plan after the fold instead would duplicate P1's
  chunk boundaries in the engine. No chunk passes `K` alone: the RFC 8 offload plan's Carve state
  ends a stretch, as real, before any extent of at most `Max` bytes would replace refs past it
  (RFC 2 §2.4, P2 as amended), so the fold never splits a commit and RFC 6 §4.1's one transaction
  per block holds. No floor on `K` replaces that end: refs can be one byte long, so `Max` bytes
  can lie under 2²⁰ refs at the default (RFC 2 §5.2). RFC 6 §5.2's floor, a `K` that holds one
  1-byte chunk's commit, checked at start by the RFC 8 offload plan's epic 15, is what lets every
  stretch progress. The engine must read `K`: `kvstore`
  computes it at open from the backend's limits and exports no accessor
  (`keyBudget` in `pkg/metadata/kvstore/budget.go`, called at open in `store.go`, on `feat/storage-v2`); the RFC 8 offload
  plan's epic 15 adds the accessor and is its first reader ("early close within `K`"). Prior
  art: none found. Applied by epics 1 and 5.
- **D4. The settings constructor takes the encryption flag beside the keys**, since the carver
  cannot otherwise know it for RFC 2 §3.2's refusal of a keyed table. It refuses a chunking key
  without encryption and encryption without a key or with an all-zero one (RFC 2 §3.7 as amended), and builds the table itself, so no
  inconsistent pair can be built (C10's cutter half). Both keys are `[32]byte`, and it refuses an
  all-zero chunk-ID key (RFC 2 §3.7 as amended): the zero key is what a key that was never drawn
  looks like, and it is public, so every ID cut under it is computable by anyone and only a
  migration undoes it. With a `[32]byte` key, `key[:]` is never nil, so
  `lukechampine.com/blake3`'s `New(32, key[:])` hashes keyed under the zero key, not unkeyed: a
  test of the refusal must not expect the unkeyed hash. The constructor's fuzz target asserts the refusal. Prior art: none
  found. Applied by epics 1 and 3.
- **D5. A reader that makes no progress 100 times in a row fails `Cut` with `io.ErrNoProgress`**
  (RFC 2 §10.2 leaves the bound open). Prior art: `bufio.Reader`, the same bound and error (from
  memory). Applied by epic 4.
- **D6. The goldens come from implementations the code under test does not share**, from one
  script in `carvetest`. The gear tables, a chunk ID and a block name are computed with BLAKE3's
  reference implementation (its `b3sum` tool or its official Python binding, named once with the
  commands beside the vectors). The name vector's chain ID is computed by the script from RFC 5
  §2.8's byte table, as RFC 2 §9's golden-name row requires, not committed as opaque bytes; the
  RFC 5 plan adds its own chain-ID vector to the same script, which must agree with it. Boundaries come from
  epic 2's reference chunker. Prior art: BLAKE3's own `test_vectors.json`, produced by its
  reference implementation (from memory). Applied by epic 2.
- **D7. The corpus is public tarballs pinned by SHA-256, fetched once and cached outside the
  repository**, by one fetch in `carvetest` the RFC 5 plan reuses. K4 and K5 need "real files of
  several kinds" (RFC 2 §9.1), and a check may not fetch (RFC 2 §1.3), so they run only in a
  `manual` suite; the per-change edit stability runs on seeded input (RFC 2 §10.4 as amended).
  Prior art: `golang.org/x/benchmarks` fetches its inputs (from memory). Applied by epics 2 and 7.
- **D8. Under `-short`, only RFC 2 §10.3's fault sweep runs a reduced size**, and its full size
  runs nightly (epic 7). The sweep at every byte offset is quadratic in the stretch; under
  `-short` it covers every chunk end and buffer refill, one byte either side, and a seeded sample
  of other offsets, at the smallest valid `Target`. The linear rows keep RFC 2's sizes on every
  pull request: §10.4's average chunk size over 256 MiB of seeded input at every profile, one pass
  of the boundary search, and §9's 64 MiB of zeros at every `Target`. Prior art: Go's own `testing.Short()` convention in the standard library's tests.
  Applied by epics 3 and 4.
- **D9. Chunk and block identity use `entity`'s types.** A chunk ID is an `entity.ChunkHash`.
  The block name takes the scope as an `entity.NamespaceID` and the chunk IDs as
  `entity.ChunkHash` values, and returns an `entity.BlockName` (RFC 2 §4.1, §4.2).
  `pkg/metadata/entity` holds the value types RFC 16 §2 keeps in one package. It is a contract,
  so amended RFC 0 §1.2 lets the carver import it, and forbids a copy of its types (rule 7).
  The engine then passes the store's values with no conversion, and the zero `ChunkHash` is a
  zero ref (`ChunkRef.IsZeroRef` in `pkg/metadata/entity/content.go` on `feat/storage-v2`). The nonce and
  the chain ID stay `[16]byte` and `[32]byte`, as RFC 2 §4.2 and RFC 5 §3.1 (`Attempt.ID`)
  type them. The name draws no nonce. The engine calls it, and hands it and the chunk-ID
  function to RFC 4's codec as functions (the RFC 4 plan's D3), so the codec does not import
  the carver. Prior art: none found. Applied by epics 1 and 4.

### 4.3 Knowingly simple implementations

- **The keyed gear table** (RFC 2 §6's `ponytail:`): its ceiling and upgrade are the RFC's,
  carried at the table's construction (rule 9). Epic 3. The upgrade is a ledger row (§6.1).
- **Each chunk's age is its file's oldest dirty write** (D3): never younger than the truth, so
  a short block may go out before it must. The `ponytail:` sits where the RFC 8 offload plan's
  epic 15 assigns the age; the time per extent is a ledger row (§6.1).

## 5. The epics in detail

### Epic 1 — Interfaces ⛔

**Epic 1 estimate: 4 subtasks, 3.75 man-days.**

The surface §1.3 lists, with stub bodies, reviewed at S1, which is final. **Owns:** RFC 2 §1.1
(the import rule), §1.2's split into packages, §5.1's inputs as the pipeline supplies them.
**Done when:** the import test passes over the tree, and the surface, the fold's inputs included,
is agreed with the RFC 8 offload plan's and RFC 4 plan's authors.

**Expected content:**
- `carver`, the root: the settings value's type, `Chunk`, the assembler's chunk input and plan
  types, the errors.
- `carve`: the settings constructor, `Cut`, the chunk-ID and name functions.
- `assembler`: the fold's type and constructor, with D3's inputs, the
  key budget among them.
- The import test, transitive, with its allowlist per package (rule 7).

### Epic 2 — Test foundations ⛔

**Epic 2 estimate: 5 subtasks, 8.5 man-days.**

The components and the two suites of §1.4; no red test. **Owns:** RFC 2 §1.3 (checks need no
fixture), §10.1's golden kind's inputs, §10.6's suites as amended. **Done when:** the reference
chunker matches the tables of D6; the BLAKE3 library's three modes match D6's vectors; the inputs
have their tests; `carver-allocs` and the nightly `fuzz` suite run, named in RFC 2's suites
paragraph.

**Expected content:**
- The reference chunker, literal from RFC 2 §3.2, by an engineer other than epic 3's.
- The golden-vector script of D6 and the check of the BLAKE3 modes against it.
- Seeded inputs of RFC 2 §10.2's content kinds.
- The corpus fetch and cache of D7.
- `unit`'s `carver-allocs` option and the nightly `fuzz` suite registered, with the reference
  chunker's bounds property as the first target; `dt docs` regenerated.

### Epic 3 — The chunker ⛔

**Epic 3 estimate: 7 subtasks, 12.5 man-days.**

The boundary function and its settings. **Owns:** RFC 2 §3.1 to §3.5, §3.7, §3.8, §6 (the tables
and the cutter's refusal); `Target`'s settings section. **Done when:** RFC 2 §9's chunker
rows; B1 to B5 (§3.1); C2, C3, C10's cutter half, and C4's bounds on what the chunker returns
(§8); §10.4's counts for the chunker; §10.2's settings edge cases; `Target`'s settings section
declares its row as RFC 13 Appendix B states it, namespace-scoped and bound, in
`pkg/carver/section`, and validates it through epic 1's check of a `Target` alone, so the RFC 13 plan's Appendix B check (`TestAppendixBMatchesTheTable`) passes once
the RFC 8 offload plan's epic 21 adds the section to the node's table (§6 point 2).

**Expected content:**
- The settings derivation and refusal, an all-zero chunk-ID key among the refusals with its fuzz
  target, whose seeds in `testdata/fuzz/` hold an all-zero chunk-ID key, an all-zero chunking key
  with encryption and a chunking key without it, since random input never draws a zero key (RFC 2
  §3.7 as amended, D4), and the mask derived from `Target` with its start-up check.
- `Target`'s settings section in `pkg/carver/section`, namespace-scoped and bound, its validator
  calling the check of a `Target` alone, since a settings validator holds no key material (the
  keys are RFC 5's key table), as the RFC 3 plan does for the syncer's in
  `pkg/syncer/section`. The section states the row as plain values and imports only the root and `carve`;
  the node's content wiring, a composer, registers it in `pkg/settings` and passes each
  namespace's `Target` to the carver as a plain value; `pkg/carver` stays the standard library,
  BLAKE3 and `entity` (RFC 2 §1.1, rule 7). Once the node's table
  holds it, a bound key is recorded at the namespace's creation by `settings.Table.Bound`
  (`pkg/settings/bound.go`).
- The unkeyed and keyed gear tables, with §6's `ponytail:` at the keyed one.
- Edit stability on seeded input, one byte inserted: §9's B4 row, at every profile (§10.4 as amended).
- The boundary search with normalisation and the 64-byte warm-up, landed first for track B.
- §9's chunker rows, repetitive input among them, sized by D8.
- Property fuzzing against the reference chunker, in the `fuzz` suite; the allocation count.
- K1's benchmark function, run by epic 7.

### Epic 4 — The carver and identity

**Epic 4 estimate: 7 subtasks, 13.5 man-days.**

`Cut` over one stretch, and the names of §4. **Owns:** RFC 2 §2.1, §2.2, §2.4, §4.1 to §4.3, §7.
**Done when:** RFC 2 §9's carver and name rows; C1, C7, and C4's last chunk at a real or an
artificial stretch end (§8); §10.2's stretch-shape, buffer-edge, reader and content cases;
§10.3's fault sweep, sized by D8, and its two-buffer-size determinism; §10.4's counts for `Cut`
and the name vector; RFC 5 §8.2 T17's carver half: the same file cut under two namespaces'
chunk-ID keys gives disjoint chunk IDs, none equal to the unkeyed hash of its chunk.

**Expected content:**
- The chunk-ID function and the block name with its golden vector, first, while epic 3 lands.
- `Cut`: the refill loop, borrowed bytes, `consumed`, the buffer-size refusal.
- The artificial end, checked as offers re-offered from `consumed` against one long stretch.
- Errors: a reader or `emit` failure, no short chunk, D5's bound.
- The edge cases of RFC 2 §10.2.
- §10.3's sweep; property fuzzing of C1, C4, C7, in the `fuzz` suite.
- K2 and K3's benchmark functions, and the allocation count.

### Epic 5 — The block assembler

**Epic 5 estimate: 7 subtasks, 10.5 man-days.**

The fold of RFC 2 §5, without the dedup lookup (D3). **Owns:** RFC 2 §5.1 to §5.7. **Done when:**
RFC 2 §5.7's A1 to A7 and every row of its check table but the two that need the lookup, the key
budget row included (RFC 2 §5.7 as amended); §10.2's block-target edge cases.

**Expected content:**
- The constructor and the block-target range, with §5.2's `decision:` at the check.
- The fold: whole chunks, the target in carried bytes, the count cap (P1, P2, P4, P5).
- The key budget: the early close at `K` with zero refs' and per-block and per-file keys counted,
  which counts as a short block A3 does not limit; the P2 key-budget check's three cases, the
  last a chunk whose keys are exactly `K` alone in its block (P2, A3, A7 as amended).
- Zero refs (P3); repeats within a block (P6), carried once as the store's block commit requires:
  `kvstore.BlockCommit` keeps carried chunks apart from refs, and its commit refuses a chunk
  carried twice (`BlockCommit` in `pkg/metadata/kvstore/offload.go` on `feat/storage-v2`).
- Packing across files, contiguous per file; the short last block and its age (§5.3, §5.4).
- The plan holds no bytes (§5.5), with the memory check; fuzzing of A1, A2, A4 to A7.

### Epic 6 — Integration: the default `Target` on the real path 🔀

**Epic 6 estimate: planned after S3.**

RFC 2 §11's one open question, answered through the pipeline the RFC 8 offload plan composes. It
lands before the release writes content (§3.3, release gate). **Owns:** RFC 2 §11, Appendix C's
measurement plan, §9.1's rule for full-stack benchmarks. **Done when:** Appendix C's plan has run
on the K5 corpus and the default `Target` is frozen in RFC 2 and RFC 13 Appendix B.

**Expected content:**
- The sweep of Appendix C's measurement plan, through the composed pipeline, with its report.
- The default frozen, or changed, in both RFCs.

### Epic 7 — E2E green

**Epic 7 estimate: 5 subtasks, 8.5 man-days.**

What no per-change suite runs (RFC 2 §10.6's last sentence). **Owns:** RFC 2 §9.1, §10.5, §10.6.
**Done when:** K1 to K3 run nightly after merge on the reference box, each failing below its
§10.5 ratio to BLAKE3 measured in the same run, and recorded there with §10.6's fields, and are
recorded, not gated, on the second architecture; K4 and K5 recorded by hand on the reference box over D7's corpus; the golden
vectors and allocation counts green on the second architecture nightly; D8's full sizes run
nightly; RFC 2's suites paragraph names each new suite.

**Expected content:**
- The `carver` group and its `carver-bench` suite (RFC 29 §4.10). Its nightly cell runs on the
  reference box, the dedicated host (`needs: [linux, host:dedicated]`, `metrics: go-bench`, as
  `journal-bench-data`): K1 to K3 with §10.6's SIMD and toolchain fields, each checked against its
  §10.5 ratio, in the shape of RFC 29's `TestBLAKE3FasterThanSHA256`. That is the K1 after merge
  RFC 2 §10.4 relies on: a warm-up over the whole chunk drops K1 from over 20× BLAKE3 to about
  2×, under the 10× target. The host runs develop's latest commit, so the series starts when the
  carver reaches develop.
- `carver-bench`'s `arm64` option, nightly on the harness's `macos` host, arm64
  (`needs: [macos]`): the golden vectors and the allocation counts, gated; K1 to K3 recorded and
  not checked, as `journal-bench-data` records its figures, since K2's 90 % target sits about 6 %
  under the 96 % measured on arm64 (RFC 2 Appendix A.2), a margin a noisy neighbour on the shared
  hosted runner crosses with no code change.
- `carver-bench`'s `corpus` option, `tier: manual`: K4 and K5 over D7's corpus, reported against
  §10.5, since a check may not fetch (RFC 2 §1.3).
- D8's full-size sweep in a nightly cell.
- RFC 2's suites paragraph and `docs/internals/testing.md` regenerated with `dt docs`.

## 6. Risks and open points

1. **RFC 2 amendments still proposed** — pending the user's answer, proposed to RFC 2's author;
   RFC 2 is `draft`. The plan follows RFC 2 as written meanwhile:
   - §2.3: `carver_chunk_size_bytes`'s buckets become RFC 25 §2.6's `size` set, as RFC 25 §11's
     audit asks.
   - §5.1: the Go block reads "indicative, as §1.2's", and the fold is a concrete type (D2); the
     plan's shape names refs apart from carried entries, which P6 needs.
   - Appendix A: once #5484 deletes v1, its table describes nothing; proposed: keep A.1 and A.2 as
     the measurements behind §3.2 and §3.4, and drop the table.
2. **`Target`'s key is `carver.target`, settled** (the user's decision, 2026-11-26): RFC 13's plan gives the block target to RFC 4 and the
   keys to RFC 5, and leaves an undeclared Appendix B section to its component's plan. Epic 3
   declares the section in `pkg/carver/section`, validated through the check of a `Target`
   alone; the RFC 8 offload plan's epic 21 adds
   it to the node's table (§6.1). The Appendix B check reads a key only in RFC 13's key form,
   lower case and dotted (`keyForm` in `internal/node/appendixb_test.go`), and fails a table key with no row
   (`TestAppendixBMatchesTheTable`). Appendix B's row writes `Target`, which is not one, so epic 21
   registers the section under `carver.target` and renames that row to it in the same change.
   Epic 3's section uses the key from the start.
3. **Burn-down whose size cannot be known**: epic 6's sweep depends on what the pipeline costs to
   run per `Target`; epic 7's second-architecture cell is macOS arm64, the one non-x86 host the
   harness has (`test/suites.yaml`).

### 6.1 Deferral ledger

| Deferred | Why | Owner | Trigger |
| --- | --- | --- | --- |
| Composing the carver into the engine: `Deps.Carver` (absent from the engine's `Deps` on `feat/storage-v2`), the per-namespace settings value at the Carve state, the `internal/node/content` entry for `pkg/carver` in the engine's import walk, `TestImportRule`'s allowlist (§1.2) | the node's content wiring (RFC 8 §2.6) | RFC 8 offload plan, epics 15 and 21 | those epics land |
| Deriving and exporting the `carver_` series of RFC 2 §2.3 (§1.5 rule 3) | the carver keeps no counters; its caller derives them (RFC 25 §2.8) | RFC 8 offload plan, epic 15 | the Carve state calls `Cut` |
| RFC 2 §2.4's real end at the key budget (P2 as amended), its two exceptions, the age and widening back, and RFC 8 §6.7's run widening (§1.4) | they are the caller's decisions | RFC 8 offload plan, epic 15 | the pipeline offers runs |
| RFC 2 §5.3's "a block never mixes two flows or two namespaces", and §10.1's checks at the consumer, whole chunks and copies made before `emit` returns (§1.5 rule 5) | the pipeline decides what one assembler folds and what `emit` keeps | RFC 8 offload plan, epic 15 | its Assemble state lands |
| Recording which settings produced a namespace's content and reporting a change as a migration (RFC 2 §3.6, RFC 8 §2.4, RFC 13 §5.3) (§1.4) | the engine's validator row, as RFC 13's plan assigns it; the record itself is `settings.Table.Bound`'s once the node's table holds `Target`, declared bound | RFC 8 offload plan, epic 16 (its D11) | the engine applies settings |
| `Target`'s settings section, `pkg/carver/section`, added to the node's table (`newTable`), and RFC 13 Appendix B's check passing with it (§6 point 2) | the node's composition is the RFC 8 offload plan's; Appendix B's row is renamed to `carver.target` with the registration | RFC 8 offload plan, epic 21 | epic 21 lands |
| Re-cutting or refusing an imported chunk longer than `Max` (RFC 2 §3.6, C9, §9's consumer row) (§1.4) | the import and re-home paths are RFC 27's | RFC 27 | a plan for RFC 27 is written |
| The namespace keys: the chunk-ID key drawn for every namespace and never rotated (RFC 2 §4.1), the chunking key drawn only for an encrypting one, refused by fingerprint and never rotated with the data keys (RFC 2 §6, C10's namespace half) (§1.3, D4) | the key table and namespace keys are RFC 5's; the carver takes keys as inputs | RFC 5 | its namespace keys land |
| C8 and C11: the nonce drawn from a cryptographic source, the name minted once with its put intent, a plan refused under another namespace's key (RFC 2 §4.2, §4.3; §9's consumer row) (D9) | the intent step is the pipeline's (RFC 8 §6.6), over `kvstore`'s built `Intend` (`pkg/metadata/kvstore/offload.go:69`) | RFC 8 offload plan, epic 15 | its Intent state lands |
| The block-target key in RFC 13's table and RFC 13 §9's "§6 block target range" row (RFC 2 §5.2; epic 5 keeps the constructor's refusal as a defence) | the block target is a remote-store setting (RFC 13's scope table) | RFC 4 plan, epic 7 | its remote-store settings land |
| The dedup lookup and the adopted disposition, with §5.7's two rows that need it, and §4.3's matching rules (D3; RFC 2 §5.1 as amended) | no caller in v1.1: deduplication is off in the first release, and RFC 8 §6.5 leaves re-adding it to a later RFC | unowned | deduplication is re-added, post-v1 |
| RFC 2 §6's keyed PRF upgrade of the keyed gear table (§4.3) | the RFC's `ponytail:` | unowned | a deployment must hide which files it holds from a bucket reader |
| Setting each chunk's all-zero flag from the bytes `emit` hands over, and the consumer check that a chunk with any non-zero byte is never flagged: a wrong flag makes it a zero ref that no block stores (D3; §1.5 rule 5) | the caller holds the bytes; the assembler never sees them (RFC 2 §5.5) | RFC 8 offload plan, epic 15 | its Carve state lands |
| A time per extent for each chunk's age, in place of its file's oldest dirty write, and removing the Carve state's `ponytail:` (RFC 2 §5.1, §5.4; D3, §4.3) | the journal reports one age per file and none per extent; the file's age is never younger than the truth, so A3 holds | the journal plan ([`rfc-1-journal-plan.md`](rfc-1-journal-plan.md)), which has no epic for it yet | short blocks put before their age ceiling show up as a measured cost in put count |
| A held plan's outcome: what a pass returns for a file whose only unreported extents are in the short last plan `Finish` held back (RFC 2 §5.4), which RFC 8 §6.3 now makes `Retry`, backed off and counted toward O6's five failed passes, so a file appended slowly raises `file_offload_failing` while healthy (epic 5, §9 point 3) | a contract decision of RFC 8 §6.3, not the fold's; decided: such a file returns `Done`, its extents stay **Dirty**, and `offloadDue` offers it again when its bytes reach the target or its age the maximum age (RFC 8 §6.2). `WaitOffloaded` and the upload drain judge by dirty bytes, never by the `Done` result (RFC 8 §11.4), so a held tail never reads as offloaded | RFC 8 | the RFC 8 offload plan's epic 15 implements the per-file outcome and O6's count, with a test row that a held tail returns `Done` and is offered again; epic 20's T20.6 adds a row that a held tail keeps `WaitOffloaded` waiting |
| Randomised assembly (RFC 2 §5.6) (epic 5) | sequential assembly is the RFC's proposal; changing it needs no migration | unowned | a measured locality or put-size need, since §6 says it hides nothing, post-v1 |

## 7. RFC coverage

| RFC section | Epic(s) |
| --- | --- |
| RFC 2 "Start here", "In short", "Background", Appendix B (prior art) | explanatory; the scenarios run as §1.4 says |
| RFC 2 §1, §1.1 | E1 |
| RFC 2 §1.2 | E1 (packages), E3 (chunker), E4 (carver) |
| RFC 2 §1.3 | E2 |
| RFC 2 §2.1, §2.2, §2.4 | E4; ledger (the age and widening) |
| RFC 2 §2.3 | ledger (RFC 8 offload plan); §6 point 1 |
| RFC 2 §3.1 to §3.5, §3.7, §3.8 | E3 |
| RFC 2 §3.6 | E3 (`Target` declared bound), E6 (default frozen in time); ledger (recording, imports) |
| RFC 2 §4.1, §4.2 | E4; ledger (the keys, the nonce, the intent) |
| RFC 2 §4.3 | E4 (the scope in the name); ledger (matching, C11) |
| RFC 2 §5.1 | E1 (inputs), E5; ledger (the lookup) |
| RFC 2 §5.2 to §5.7 | E5; ledger (§5.3's per-share rule, §5.6, the lookup's rows) |
| RFC 2 §6 | E3; ledger (the keys, the PRF upgrade) |
| RFC 2 §7 | E4 |
| RFC 2 §8 | E3 (C2, C3, C10's cutter half, C4's bounds on the chunker), E4 (C1, C7, C4's last chunk at a stretch end); ledger (C8, C9, C10's namespace half, C11) |
| RFC 2 §9 | E3 (chunker rows), E4 (carver and name rows); ledger (consumer rows) |
| RFC 2 §9.1 | E3, E4 (benchmark functions); E6 (full-stack rule); E7 (runs) |
| RFC 2 §10.1 to §10.3 | E2 (components), E3, E4; ledger (§10.1's consumer checks) |
| RFC 2 §10.4 | E3, E4 (as amended) |
| RFC 2 §10.5 | E7 |
| RFC 2 §10.6 | E2 (suites), E7 |
| RFC 2 §11, Appendix C | E6 |
| RFC 2 Appendix A | E2 (regression checks); §6 point 1 (rewrite) |
| RFC 0 §1.2 | E2 (no fixture), rule 1; rule 7 (as amended by #5774) |
| RFC 0 §2.1, §2.2 | E4, E5 |
| RFC 0 §5.2 | constraint on `Cut`'s callers; ledger |
| RFC 1 §3.2, §3.3 | constraint on `Cut`'s callers; E4 |
| RFC 4 §3.2, §3.4 | E1, E4 (the chunk-ID and name functions the engine computes for its codec) |
| RFC 5 §2.8, Appendix B.2 | E2 (the chain ID by hand), E3, E4 (keys as inputs); ledger |
| RFC 5 §8.2 T17 | E4 (disjoint chunk IDs across namespaces); ledger (a plan refused under another namespace's key, RFC 8 offload plan epic 15) |
| RFC 6 §3.5, §4.1 | E5 |
| RFC 6 §5.2 | E1, E5 (the key budget, RFC 2 P2 as amended) |
| RFC 8 §2.1, §2.6, §6.3, §6.5 | E1, E5; ledger |
| RFC 8 §2.4, §6.2, §6.6, §6.7, §7.8 | ledger (RFC 8 offload plan) |
| RFC 13 Appendix A, Appendix B | E3 (`Target`'s section); ledger (the node's table) |
| RFC 16 §4.2.1 | E4 |
| RFC 25 §2.6, §2.8 | rule 3; §6 point 1 |
| RFC 27 §2.4, §2.7 | ledger |
| RFC 29 §4.9, §4.10 | E2, E7 |
