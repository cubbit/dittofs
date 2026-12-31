# Epic 12: engine offload red rows and test foundations

**Sources:** [RFC 8](../docs/internals/rfcs/rfc-8-engine.md) §15's composition rule (its opening
paragraph and the two MUST NOTs under §15.3) and these rows: §15.1's "§3.2 no gate is safety",
"§6.8 per-block reporting", "§4.1 verifier inputs" (the offloaded loss), "§6.4 guard across a
removal", "§8.3 transfer survives a removal", "§2.5 restart re-offer", "§2.5 journal gone" and "§2.5
attach after a device loss" (the acknowledgement), "§2.5 metadata reconcile", "§2.5 `Bind` takes over
the reconcile's handle", "§2.5 unsuitable journal at start", "§2.5 unread range at start", "§2.5
reseed gates offer and eviction", "§6.6 minted names and intents", "§6.7 widening", "§6.7 stretch
ends", "§9.1 clone keeps writes outside its extent" (offload half), "§9.1 no pre-clone fill" (a
demand read's leg), "§6.4 guard is not a fence", "§7.1 stale ref", "§7.1 the order", "§7.2
streaming, verified", "§7.2 fill cannot fail a read", "§7.2 fill loses to a write", "§7.7
re-resolution", "§5.1 durable commits", "§5.1 overwrite waits for existence" (offload half), "§7.6
zero ref under an overwrite", "§9.1 Lost source run carried", "§9.1 one source state", "§2.5 clone
resumed at a full limit" (remote half), "§10.2 retry later", "§10.4 destroyed material"; §15.2's
"§11.1 health per direction", "§11.1 offload health", "§11.1 `stranded_export_failed`", "§10
occupancy triggers eviction", "§10.2 refusal loop", "§10.3 repack reserve", "§10.2.1 pacing law",
"§2.3 removal during a reconcile", "§2.5 join", "§8.1 removal wedge" (the undecodable ref), "§11.4
drain names its blocker", "§1.1 no cross-share slowdown" (cold reads), "§6.1.1 a stuck run"; §15.3's
"§2.5 reseed" and "§2.4 settings" (`Min`, `Target` and the migration report);
[RFC 14](../docs/internals/rfcs/rfc-14-open-state.md) §12's L9, which tests §9.3;
[RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §6's V20 (its offload half);
[RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md) §4.6 and §4.7, the known-failure entry and
its grading.
**Track:** the team.
**Epic 12 estimate: 8 subtasks, 25 man-days.**
**Depends on:** **S1**, interfaces frozen (epic 11): the rows build `Settings` and `Share` with the
fields T11.2 and T11.3 freeze (no field has a zero-value default, so every fixture passes RFC 13's
proposed values from `enginetest.Settings` and `enginetest.ShareSettings`), read the `Stats` fields
and `WaitOffloaded` T11.4 freezes, and key a journal's scheduler figures by shard
(`JournalStats.Work`, `entity.ShardID`, never a `TenantID`). The **epic issues** of epics 14 to 20,
which every `known.yaml` entry names, created through `epic-breakdown` Step 6.3 under roadmap epic
#5487 before this epic's first pull request lands.
**Blocks:** every later epic through **S2**: epics 13, 15 and 17 start there; epics 14 to 20 each
make a fixture refusal real, rewrite the messages it moves, turn their rows green and remove their
entries (§6's catalogues name which).

---

## 1. Goal

Epic 12 writes every conformance row this part of the engine must pass, red, over the first part's
fixture, and gives that fixture the options a row asks for the components that do not exist yet.
Each red row fails at one named check and is one entry of `test/engine/offload-known.yaml` (D9), so CI grades it
from the first pull request and the epic that turns it green removes the entry.

**At the end of the epic:**

- `engine-offload` runs 51 new top-level tests (48 rows, §10.4's split in two, D6, and the red
  halves of `TestRFC8C_Settings` and `TestV20` as tests of their own, D5), each graded known at its
  named check through one entry per test, or one per subtest of a test whose legs are subtests (D9),
  and `engine-conformance` runs as it did;
- `enginetest` takes `WithCarver`, `WithChain`, `WithSyncer` and `WithRefs`, each refusing by name
  while its component cannot be composed, in an order a table test pins, and the fixture controls
  the rows call, each refusing by name the same way until the epic that needs it builds it;
- #5757's four entries and the two #5261 entries are as they were.

### 1.1 In scope

The rows and the halves of rows listed in **Sources**, written whole as their RFC rows read, less
the legs §1.2 names; their `offload-known.yaml` entries (D9); the fixture's component options and the refusing
controls the rows call; the §3.2 row's first form (D4).

### 1.2 Out of scope

- Making a refusal real, and turning a row green: the epic named in each row's catalogue line in
  §6. The carver and chain options are made real by epic 15, the syncer option and the gates'
  switch by epic 16, `WithRefs` and a second journal device by epic 19, each control by the epic
  named where it is listed.
- Running every Group A row again under the gates' switch (D4): epic 16, which builds the switch,
  turns each `TestRFC8A_*` row into a function taking the fixture's options, and gives each
  subtest that then fails its own entry, the first part's red rows keeping their parents' issues
  (#5757, #5261).
- The in-memory journal's offload calls (`Offload`, `OffloadMany`, `Release`, `MarkOffloaded`,
  `Unmark`) and the three 7b calls (`DropOlder`, `Reconciled`, `AcknowledgeUnreadable`): each joins
  the in-memory journal with the epic that first calls it, after its journal suite row.
- §15.2's "§2.3 unbind and drop" leg with a pass in flight: epic 16, inside
  `TestRFC8A_UnbindThenDropLeavesNoEntryForTheTag`, green, in the change that runs passes.
- The module checks of RFC 8 §6.1.1, §6.3 and §7.4 (`unit` tests of `pkg/workqueue`, `offload/` and
  the speculator), RFC 6 §11.2's "K floor" row and O1's crash leg: epics 13, 15 and 17.
- "§2.1 remote required": the RFC 23 plan's epic 3, through the node.
- The journal plan's system scenarios and the RFC 21 and RFC 22 remote-outage rows: `e2e`, which
  keeps no known list, so the integration epic writes them green.
- Legs already deferred elsewhere, each under its row of the offload plan's §6.1 ledger: the "shard
  handed away and back" leg of "§4.1 verifier inputs", the replica and promotion legs of "§2.5
  metadata reconcile" and the replicated rejoin of "§2.5 journal gone" (the cluster stage, row "The
  cluster rules"); the snapshot-capture visit of "§2.5 metadata reconcile" (RFC 12, row
  "Snapshot-hold ordering in the pipeline"); the pre-warm leg of "§9.1 no pre-clone fill" (unowned,
  row "`PreWarm` and the speculator's pre-warm"); the store's `Recheck` (RFC 9, row "Detecting
  bucket-setting drift"), for which "§11.1 health per direction" raises the store's drift as
  `Recheck` would; "§2.5 restart re-offer"'s cluster leg, the first object kept unrecorded with
  its intent until its epoch is superseded and then collected (the cluster stage, #6580; on a
  single node the restart abandons the intent, RFC 6 §7.6, and the row checks that).

### 1.3 Names used here

- **S1**, interfaces frozen: the end of epic 11, the offload part's surface with stub bodies.
- **S2**, red rows in CI: the end of this epic; epics 13, 15 and 17 start there.
- **S5**, offload components built: the RFC 2 to RFC 5 plans' implementation epics.
- **S6**, journal offload half built: the journal plan's epics 9b and 7b.
- **S7**, node composition built: the end of epic 21.
- **The first part**: the journal-only engine, epics 1 to 10 of RFC 8's first plan, whose fixture
  and rows this epic extends.
- **The integration epic**, epic 21: the node composes offload.
- **#5757**: the issue the first part's four share-limit and clone entries name; epic 18 closes it.
- **#5261**: the issue the first part's two lost-tail entries name.

## 2. How the general rules apply

The rules are those of [the offload plan's §1.5](rfc-8-offload-engine-plan.md#15-general-rules-for-each-epic),
cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, **Independent unit tests** ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | T12.1 | the rows run over the first part's fixture and its real journal, `kvstore` and open state; a component reaches a row only through the fixture's composition (D1), never a double |
| rule 2, **Fuzz the key and ref decoders the queue's rebuild reads** | T12.6 | no decoder is written here; "§8.1 removal wedge" plants the undecodable ref epic 14's fuzz target also feeds |
| rule 3, **Observability follows RFC 25** | T12.4, T12.6, T12.7 | rows read conditions and counters only through `Stats`, as the first part's rows do, by the names RFC 8 §11.1 and §14 give them |
| rule 4, **Profiling** | all | every row runs under the fixture's `prof.Watch`; the component refusal fires before the journal opens, so a refused row leaks nothing |
| rule 5, **Public interface and internals** ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | each row asserts where a caller meets the value: a read's bytes or error, a write's answer, a condition in `Stats`, the store's covering lookup through `f.FS.Store` |
| rule 6, **Known failures shrink** | all | each row lands with its entry; D3 says which check its message names |
| rule 7, **v2 ignores v1, and the engine imports only what RFC 0 §1.2 allows** | all | rows and controls import only the engine, `enginetest`, `entity`, `openstate`, `vfs`, `sim`, `pkg/workqueue`, the remote tier's contract `pkg/remote` with RFC 4's in-memory store `pkg/remote/memory` (D2's amendment), `kv/keys` for reading a store key, `pkg/metadata` for the store's views and errors, `pkg/journal` for a handle's `Sync`, RFC 5's `pkg/transform/keys` for its errors, and the standard library; no production import changes |
| rule 8, **Real dependencies for properties of those dependencies** ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | T12.2, T12.4 | durability and restart rows run over the real journal with its crash seam; the remote store a row asks for is RFC 4's in-memory store under its fault wrapper, which RFC 4's suite holds (R2) |
| rule 9, **Code comment conventions** ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T12.1 | D1's `decision:` at the refusal; no RFC 8 marker belongs to a test |
| rule 10, **A test must be able to fail** ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | every row is red when it lands and graded known on its message; the refusal order has its own table test (T12.1); the rows' own assertions first fail when their components land (§9) |
| rule 11, **A symbol is exported only if the RFC's interface uses it** | none | no production symbol is added; options and controls are test API in `enginetest` |
| rule 12, **Each subtask creates only what it declares** | all | each option and control lands with the first row that calls it, its body refusing by name (D1); a helper one file uses stays in that file |

## 3. Requirements and invariants

Every obligation the RFCs place on this epic. The rows' requirements are RFC test rows: the epic
writes each as its row reads, less the legs §1.2 sends elsewhere, and the epic named in §6's
catalogue makes it pass. The behaviour each row checks is that epic's to build.

**The composition**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Every row runs against the engine as production composes it: the real journal, the real metadata store and open-state table, and each component as the node's content wiring builds it | MUST | RFC 8 §15; plan §1.4 | T12.1 |
| R2 | A sink that always succeeds never stands in for the remote store of a Group A row | MUST NOT | RFC 8 §15 (under §15.3) | T12.1, T12.2, T12.3, T12.4, T12.5 |
| R3 | "§8.3 transfer survives a removal" runs two passes in flight at once, never a single-file rig | MUST NOT | RFC 8 §15 (under §15.3) | T12.2 |
| R4 | Until its components exist, a row that needs one fails at one named check, the fixture's refusal of the missing component | MUST | plan §1.4 | T12.1 |

**The entries**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R5 | Each red row is one entry naming the test exactly, never a pattern, with `status` `fail`, `fix` `planned`, `category` `feature`, never `intermittent`, a `reason`, and `issue` quoted, naming the epic issue of the epic that turns it green | MUST | RFC 29 §4.7; `CLAUDE.md` "By kind"; `test/engine/known.yaml`'s header | T12.2 to T12.8 |
| R6 | Each entry's `message` is the text of the check that fails, specific enough that no other failure contains it | MUST | RFC 29 §4.7; `CLAUDE.md` "By kind" | T12.1 to T12.8 |
| R7 | A red half of a test that passes is a new top-level test in an `engine_offload` file, with its own entry, never a subtest of the green test: a parent failing through known subtests is graded known whatever its body did, and the green test's file belongs to v1.0-rc's suite (D9) | MUST | RFC 29 §4.6 (a parent failing only through known subtests is known) | T12.5, T12.8 |
| R8 | #5757's four entries and the two #5261 entries stay as they are, not re-pointed | MUST | plan §1.4 | T12.5 |

**Group A rows, the offload path**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R9 | §6.8 per-block reporting: the second of three block commits fails, and the journal marks exactly the first and third blocks' extents | test row | RFC 8 §15.1 | T12.2 |
| R10 | §6.4 guard across a removal: an offer waits for a truncate stalled between its journal step and its transaction, and no ref lies past `size` after both | test row | RFC 8 §15.1 | T12.2 |
| R11 | §6.4 guard is not a fence: two engines each believing it is primary for one file, with separate guards; the store refuses the stale primary's commits on both paths | test row | RFC 8 §15.1 | T12.2 |
| R12 | §6.6 minted names and intents: a retried put keeps its name and bytes, a new pass mints a new name, a removed intent fails the commit and the content is re-offered, a delayed delete touches no committed block | test row | RFC 8 §15.1 | T12.2 |
| R13 | §6.7 widening: a release of an offloaded neighbour succeeds mid-pass, the pass widened over it reads the neighbour's frozen old bytes (RFC 8 §6.7, RFC 1 §3.3), and the new refs read correctly | test row | RFC 8 §15.1 | T12.2 |
| R14 | §6.7 stretch ends: passes cut by `limit` report no byte past `consumed`, restart at a content boundary, chunk as one pass over the file would, and the tail is offloaded within the age ceiling | test row | RFC 8 §15.1 | T12.2 |
| R15 | §8.3 transfer survives a removal: a stalled upload completes after a truncate below its extent, the commit drops refs past the new size, drops a straddler whole and re-offers its outside part, and the extent reads past end of file; both commit orders; again with deallocate, release and a clone onto the file | test row | RFC 8 §15.1 | T12.2 |
| R16 | §5.1 overwrite waits for existence, the offload half: an overwrite inside an offloaded extent answers only after an existence commit wrote its overwrite record, and once the journal's record is dropped the range fails as **Lost**, never the offloaded bytes | test row | RFC 8 §15.1 | T12.2 |
| R17 | §5.1 durable commits: a crash of the metadata store's host after an offload commit is reported and marked leaves every marked extent covered by a committed ref | test row | RFC 8 §15.1 | T12.2 |
| R18 | §2.5 restart re-offer: a crash between put and commit re-offers under a new name and reads are correct, and on a single node the restart abandons the first object's intent and writes its block record retired (RFC 6 §7.6); the cluster leg, where the first object stays unrecorded with its intent until its epoch is superseded, is the cluster stage's (#6580); a crash between commit and `report` re-offers every chunk, its commit writes no ref, its block is born dead and the extents become evictable | test row | RFC 8 §15.1 | T12.2 |

**Group A rows, reads, clones and fills**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R19 | §7.1 stale ref: an overwrite committed and then lost before its offload reads **Lost**, with no get issued, and the rest reads the first write | test row | RFC 8 §15.1 | T12.3 |
| R20 | §7.1 the order: a commit, report and release between a read's journal step and its metadata step leaves the read returning the bytes, not **Lost** | test row | RFC 8 §15.1 | T12.3 |
| R21 | §7.2 streaming, verified: with the fifth chunk of a cold read corrupt, the first four reach the writer, no byte of the fifth does, and the read fails as corrupt | test row | RFC 8 §15.1 | T12.3 |
| R22 | §7.2 fill cannot fail a read: a failing `Fill` leaves the read returning the fetched bytes | test row | RFC 8 §15.1 | T12.3 |
| R23 | §7.2 fill loses to a write: a write landing while a fetch is stalled survives the fill | test row | RFC 8 §15.1 | T12.3 |
| R24 | §7.7 re-resolution: a chunk relocated twice reads; a truncate between resolution and get reads past end of file; a ranged read failing verification is corrupt, not re-resolved | test row | RFC 8 §15.1 | T12.3 |
| R25 | §7.6 zero ref under an overwrite: data written over an offloaded extent of zeros answers data to `SEEK_HOLE` and to an allocated-range query | test row | RFC 8 §15.1 | T12.3 |
| R26 | §9.1 clone keeps writes outside its extent, the offload half: every acknowledged write outside the cloned extent still reads back after it is offloaded and evicted | test row | RFC 8 §15.1 | T12.3 |
| R27 | §9.1 no pre-clone fill, a demand read's leg: a fill stalled across a clone onto the file installs nothing, and the extent reads the source's bytes | test row | RFC 8 §15.1; plan §1.4 | T12.3 |
| R28 | §9.1 Lost source run carried: a clone of a source whose overwrite was lost reads **Lost** there and the source elsewhere, never zeros or the stale ref | test row | RFC 8 §15.1 | T12.3 |
| R29 | §9.1 one source state: with `K` forced small, source writes between batches answer `ErrDelay` and the destination equals the source at the clone's start while an offload of the source commits; the self-clone, unlink and stalled-`Release` legs as the row writes them | test row | RFC 8 §15.1 | T12.3 |

**Group A rows, restart**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R30 | §4.1 verifier inputs, the offloaded loss: losing an extent already offloaded leaves the verifier unchanged | test row | RFC 8 §15.1 | T12.4 |
| R31 | §2.5 journal gone, the acknowledgement: once the loss is acknowledged both shares serve, `journal_lost` clears and the unoffloaded extent reads **Lost**, never zeros; a loss acknowledged, reattached and lost again raises `journal_lost` | test row | RFC 8 §15.1 | T12.4 |
| R32 | §2.5 attach after a device loss, the acknowledgement: the new journal's counter is raised above the share's version limit `S‖id‖vl` and its floor, the limit written as a tracked max-write, the incarnation and verifier changed, and a share whose `rm` row reads offloaded not attached | test row | RFC 8 §15.1 | T12.4 |
| R33 | §2.5 metadata reconcile, single node: each piece strictly below its version dropped and resolved as §2.5 says, each operation on an unvisited file visiting it first, the group commit, gating, `DropOlder` refusal, crash and read-only legs as the row writes them | test row | RFC 8 §15.1 | T12.4 |
| R34 | §2.5 `Bind` takes over the reconcile's handle: one handle of the tag, the counter above the imported ref before the share serves, and every held-lock ordering of the row, including the failed `Bind` and `Drop` legs | test row | RFC 8 §15.1 | T12.4 |
| R35 | §2.5 unsuitable journal at start, two devices: `Start` succeeds and the other device's share serves, and the `Close`, failed-start, emptied-directory, `Unbind` and failed-recovery legs | test row | RFC 8 §15.1 | T12.4 |
| R36 | §2.5 unread range at start: the other journal's share serves, the first's are unattached with `journal_range_unreadable`, retried at 60 s, attach once the range reads or is acknowledged, and switch to unsuitable on `ErrUnsuitableStorage` | test row | RFC 8 §15.1 | T12.4 |
| R37 | §2.5 reseed gates offer and eviction: a crash after an offload commit with its record unsynced, with the journal full, puts nothing again and evicts no extent before the reseed visits its file; a bit whose ref was deleted is reported as a ledger mismatch, cleared with `Unmark` and offered again, and never evicted before that offer commits | test row | RFC 8 §15.1 | T12.4 |

**Group A rows, capacity and material, and the gates**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R38 | §2.5 clone resumed at a full limit, the remote half: a clone crashed after its copies synced and before its phase 1, on a share at its journal limit with the remote down, is resumed by the restart's `Start`; an open of the destination answers `ErrDelay` with `DelayCapacity`, and a write into the source extent is held as capacity, `ErrDelay` with `DelayCapacity`, never `DelayClone`, which SMB answers `STATUS_FILE_LOCK_CONFLICT`; once the remote returns the clone finishes and both files serve | test row | RFC 8 §15.1; RFC 22 §16.5 checks the SMB status | T12.5 |
| R39 | §10.2 retry later, the store legs: dirty bytes with the remote reachable answer `ErrDelay`, never `ErrNoSpace`, and succeed once offload and repack free space; with the remote unreachable past the deadline, `ErrDelay` throughout and success once it returns; a quota refusal answers `ErrNoSpace` at once, the store error reaching the engine as `ErrDenied`; a `413` and a `403` answer `ErrNoSpace` at once, and succeed once the limit is lifted or the credential restored | test row | RFC 8 §15.1 | T12.5 |
| R40 | §10.4 destroyed material: a data key destroyed while the journal holds chunks its blocks cover leaves those extents without their bit, not evicted, offloaded again under current material and read back, and a remote-only chunk it covered reads **Lost**, not corrupt; the master key wrapping a pinned data key destroyed between pin and Commit refuses the commit; a pinned material's key record marked destroyed between pin and Commit refuses the commit, abandons the attempt, commits no block under that material and offers the extents again under current material; a destroy between Commit and Mark leaves the extents unmarked; a crash after a destroy and before its `Unmark` is cleared by the reseed before any of those extents is evicted; the current material destroyed with no replacement refuses the next pass at Intent, puts nothing and leaves the content dirty and held | test row | RFC 8 §15.1 | T12.5 |
| R41 | §3.2 no gate is safety: with suspension, pins and health gating off and eviction as eager as possible, every other Group A check passes | test row | RFC 8 §15.1 | T12.5 |

**Group B rows**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R42 | §11.1 health per direction: failing puts stop passes while **Remote** reads succeed and only a put condition is reported; drift stops puts, not reads | test row | RFC 8 §15.2 | T12.6 |
| R43 | §11.1 offload health: offload commits that all conflict raise an offload condition, distinct from remote-unreachable, before the journal fills | test row | RFC 8 §15.2 | T12.6 |
| R44 | §11.1 `stranded_export_failed`: an export refused by the directory names the tag while service continues, and clears once a retry succeeds | test row | RFC 8 §15.2 | T12.6 |
| R45 | §11.4 drain names its blocker: `WaitOffloaded` returns at its deadline naming the failing file and `file_offload_failing`, never the truncated one | test row | RFC 8 §15.2 | T12.6 |
| R46 | §6.1.1 a stuck run, over the engine's instances: `work_queue_stalled` names the source and tenant within twice `RunTimeout`, `engine_work_runs_overdue_total` rises, the other tenant's work runs, and liveness fails within 60 s with every slot of a source overdue and an entry of it due whose key is in no run; the row's second source dispatching throughout and its lost-dispatch-wakeup leg are epic 13's single-instance `pkg/workqueue` tests, the latter out of any engine row's reach | test row | RFC 8 §15.2 | T12.6 |
| R47 | §2.5 join: `Close` with an offload parked in a stalled put closes no component while the pass runs | test row | RFC 8 §15.2 | T12.6 |
| R48 | §8.1 removal wedge, the undecodable ref: a truncate over an undecodable ref record and a clone from an undecodable source record retry at the backoff cap, `removal_stalled` names each, other removals complete, and both finish once repaired | test row | RFC 8 §15.2 | T12.6 |
| R49 | §10 occupancy triggers eviction: a journal at its maximum with filled, offloaded content evicts and accepts a write | test row | RFC 8 §15.2 | T12.7 |
| R50 | §10.2 refusal loop: a write at capacity succeeds after eviction and repack, and with dirty content after offload, eviction and repack | test row | RFC 8 §15.2 | T12.7 |
| R51 | §10.3 repack reserve: repack of another share's released segments proceeds and frees space for a third share | test row | RFC 8 §15.2 | T12.7 |
| R52 | §10.2.1 pacing law: with *M* half-way between *S* and *L* at drain rate *r*, a write of *n* bytes is delayed *n* / 2*r* within 10 %, and zero below *S*; the delay is read from `engine_pacing_seconds`, which records the delay the law computed, not the time waited on the test clock, so the row's clock steps cannot move it past the tolerance | test row | RFC 8 §15.2 | T12.7 |
| R53 | §2.3 removal during a reconcile: `Unbind` cancels and waits for the share's visit, `Drop` closes the handle after it, no `DropOlder` runs on a closed handle, the other share's files finish, `Reconciled` is called and `journal_unreconciled` clears; `Drop` follows `Unbind`'s return, so it cannot close during the visit `Unbind` waited for, and a `DropOlder` on a closed handle fails its visit, which keeps `journal_unreconciled` raised, so its clearing is that leg's check | test row | RFC 8 §15.2 | T12.7 |
| R54 | §1.1 no cross-share slowdown, cold reads: one share saturated with writes and cold reads leaves every other share's p99 within its unloaded bound, and `engine_lock_wait_seconds` shows no area whose wait grows with the loaded share's rate | test row | RFC 8 §15.2 | T12.7 |

**Group C and other plans' rows**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R55 | §2.5 reseed: a ledger bit no ref justifies is reported and cleared, its extent re-offered rather than released, and other files' extents evicted as soon as their visit ends | test row | RFC 8 §15.3 | T12.8 |
| R56 | §2.4 settings, the pool half: an invalid chunking setting is refused and the earlier settings kept, and a changed profile is reported as a migration | test row | RFC 8 §15.3; RFC 2 §3.6, §3.7 | T12.8 |
| R57 | L9: an open and a lock on a file never stop its extent's eviction or reclamation | test row | RFC 14 §12 (L9), §9.3 | T12.8 |
| R58 | V20, the offload half: a full journal of dirty bytes answers `ErrDelay(DelayCapacity)` and succeeds once offload frees space; still `ErrDelay` with the store unreachable past the deadline; `ErrNoSpace` at once with the store denying puts | test row | RFC 17 §6 | T12.8 |

## 4. Decisions this epic takes

- **D1, a component option takes no argument, and refuses by name until the fixture can build it.**
  The fixture composes the engine as production does (R1), through the node's content wiring, so an
  option says which component a row needs, never hands one in: `WithCarver()`, `WithChain()`,
  `WithSyncer()`, `WithRefs()`. `New` checks them in that fixed order, right after applying the
  options and before the journal's `Init`, and fails the row at the first it cannot build, with
  `fixture: the <component> is not composed`; a row asking for several therefore meets one stable
  check (R4, R6). Every control a row calls that depends on something not built yet refuses the
  same way, `fixture: <what> is not built`, at its call, so a row taking no option fails at its
  first such control. The epic that can build the component replaces the refusal with the
  composition, in one place (`components.go`). The options stay after that, defaulting off,
  because the first part's rows assume no offload (§9). A `decision:` marker at the refusal names
  it the stand-in until S5 and S6, withdrawn when the last refusal goes. The other way, writing
  each row only up to the component it needs, would leave its check unwritten until the green
  epic. Prior art: the first part's rows, which all failed at the journal's `Init` until the
  journal had one, and `journalOnly`, which fails a control by name under the fake journal.
- **D2, rows and controls speak the engine's, the store's and `sim`'s types only, and a control's
  signature is frozen only where a row reaches it at S2.** At S2 the component packages may not
  exist, and a test imports only packages that do, so a control takes `entity`, `engine`, `vfs`,
  `sim` and standard-library values. Most rows refuse at `New`, so the controls they call after it
  never run at S2: their names and signatures here are a proposal, and the epic that makes each
  real may change it and rewrite the rows' calls in the same change. The controls a row does reach
  at S2 (`WithDevices`, `WithoutGates`, `AcknowledgeLoss`, `ReopenOwingReconcile`, `BlockNextRun`)
  are frozen as written, since their refusals are messages. Where the fixture
  already has a control (`FailUpdatesSetting`, `FailUpdatesAfter`, `HoldNextWrite`, `FaultStore`,
  `Seam.SetFault`, `Crash`, `HoldBatches`, `NewWithSmallBatches`, `f.FS.Store`, `HandleOf`), a row
  uses it. Prior art: none found.
- **D3, a message is the first check a row meets now.** A row's `message` at S2 is its first
  refusal (D1), or, for a row that reaches its own check, that check's failure text. `reason`
  names the RFC row and what it waits for in plain words. Prior art: the first part's entries.
- **D4, the §3.2 row lands as its gates' refusal; the rerun of every Group A row is epic 16's.**
  "§3.2 no gate is safety" reruns every other Group A check with the gates off. Until the gates'
  switch exists that rerun checks nothing, so here `TestRFC8A_NoGateIsSafety` composes one fixture
  with `WithoutGates()`, which refuses with `fixture: the gates' switch is not built`, and its entry
  names epic 16's issue. Epic 16, with the switch, turns every `TestRFC8A_*` row into a function
  taking the fixture's options, every `enginetest.New` in it appending them, runs each as a
  subtest of the §3.2 row, and gives each subtest that then fails its own entry. Converting the
  first part's rows now would churn green entries for a rerun that cannot run. Prior art: `overBoth`
  in `internal/vfs/integration`, which reruns each row over two compositions.
- **D5, a row that already has a first-part test gets its own test, except two that extend one.**
  "§2.5 journal gone", "§2.5 attach after a device loss", "§2.5 unsuitable journal at start", "§5.1
  overwrite waits for existence", "§8.1 removal wedge" and "§1.1 no cross-share slowdown" have green
  first-part tests holding their other halves, so each red half is a new test beside it: a red leg
  inside the green test would hide it. So do the remote halves of
  `TestRFC8A_CloneResumedAtAFullLimit` and `TestRFC8A_RetryLaterAtTheShareLimit`: both assert in
  their own bodies, and the grader counts a parent failing through known subtests as known whatever
  its body did (`failedThroughSubtests`), so a red subtest would excuse any failure of the body
  until epic 18, and #5757's message would pin nothing. The halves of the two extensions
  (`TestRFC8C_Settings`, `TestV20`) are new tests beside them too, not subtests: their parents' files
  carry `engine_conformance`, which a row of this epic never touches (D9, R7).
  `TestRFC8C_SettingsPoolHalf` is a top-level test in `rfc8_halves_test.go`; `TestV20OffloadHalf` is
  a top-level test in `internal/vfs/integration/offload_rows_test.go`, under `engine_offload`, run
  on its own rather than through `overBoth`, since the offload half has nothing to check over the
  fake journal and would double its entries. Prior art: none found.
- **D6, "§10.4 destroyed material" is two tests.** Its crash leg (a crash before `Unmark`, cleared
  by the reseed) turns green with the reseed, the rest with eviction, so the leg is its own test
  with its own entry. Prior art: none found.
- **D7, "§2.4 settings" refuses an invalid `Target` at `Bind`, not `Min ≥ Target` at `Apply`.** RFC
  2 §3.2 makes `Min` `Target / 4`, so no setting configures `Min ≥ Target`, and `Target` is a
  namespace's setting, which reaches the engine with the share at `Bind`, not with `Settings` at
  `Apply`. The leg configures a `Target` the carver's validation refuses (RFC 2 §3.7) and asserts
  `Bind` refuses it and keeps the share's earlier settings. The RFC row's wording is epic 16's to
  amend (§9). Prior art: none found.

- **D8, the fixture also carries controls another plan's rows need.** RFC 5's epic 11 writes its
  engine rows on this fixture after S7, and asks for a restart onto fresh key material, a wrapped
  provider, read-ahead off and the codec's recorded outputs (T12.1). They are listed here so the
  epic building each component builds its control with it, rather than RFC 5's rows growing a
  second fixture: `RestartWithFreshKeys` and `WrapKeys` in epic 15's T15.5, with `WithChain`;
  `Recorder` in epic 16's T16.1, with `WithSyncer`; `WithoutReadahead` in epic 17's T17.6, with
  read-ahead. Each refuses by name until then (D1), and each takes its final signature from
  the epic that builds it (D2). Prior art: none found.

- **D9, the offload rows run in their own suite, `engine-offload`, never in `engine-conformance`.**
  While v1.0-rc was in test, v1.0's work could not change v1.0-rc's tests: a row of this epic carries
  the build tag `engine_offload` and never `engine_conformance`, runs in the `engine-offload` suite
  of `test/suites.yaml` (`go test -race -tags=engine_offload ./pkg/engine/conformance/...`, format
  go-json, tier pr), and its entry lives in `test/engine/offload-known.yaml`, never in
  `test/engine/known.yaml`, which keeps v1.0-rc's entries as they are. A row whose legs are subtests
  has an entry per subtest and none of its own. A row file cannot see the `engine_conformance`
  helpers, so it keeps its own copies of the four it needs. Wherever this plan's epics say
  `known.yaml` of one of this epic's rows, they mean `offload-known.yaml`. Every row is a top-level
  test in an `engine_offload` file, never a subtest of a test in an `engine_conformance` file, the
  halves D5 adds beside first-part tests included. The change that lands `TestV20OffloadHalf`
  (T12.8) adds `./internal/vfs/integration/...` to the `engine-offload` suite's `cmd`, since the
  suite runs only `./pkg/engine/conformance/...` until then. The two suites fold into
  one, the tag and the known file with them, once v1.0.0-rc1 is cut and its suite may change again: the freeze ended with rc1, and the fold is due, tracked in #9389.
  Prior art: `engine-soak`, its own tag and known file beside `engine-conformance`.
- **D2's amendment (user decision, 2026-12-11).** The remote store a row faults is RFC 4's in-memory
  store under its own fault wrapper, `memory.Wrapper`, reached through `Remote()`: no `sim.Fault`
  adapter for it, and no recorder of its calls; a row reads puts and deletes from the store's own
  state and deletes through its `Delete`. `CrashStore()` is the store host's crash R17 names, refusing
  by name until built. Rows and controls may therefore import `pkg/remote` and `pkg/remote/memory`.

## 5. Target tree

On `feat/storage-v2`.

```text
pkg/engine/enginetest/
  components.go           T12.1  WithCarver, WithChain, WithSyncer, WithRefs; missing() and refuse(); D1's decision:
  components_test.go      T12.1  the refusal order's table
  remote.go               T12.2  Remote, the in-memory remote store under its fault wrapper; BlockRecords
  offload.go              T12.2  the pass and pause controls; T12.3 the read, fill, batch and chunk controls
  fixture.go              T12.5  CrashAll, beside Crash
  restart.go              T12.4  WithDevices, the acknowledgements, a journal owing a reconcile
  material.go             T12.5  the material controls; WithoutGates
  work.go                 T12.6  BlockNextRun, Liveness
  remote.go               T12.6  FlowHealth, beside Remote
  salvage.go              T12.6  SalvageTo, LeaveTag
  fixture.go              T12.6  PutRecord, beside FaultStore
pkg/engine/conformance/
  rfc8_offload_test.go    T12.2  the offload-path rows
  rfc8_remote_test.go     T12.3  the read, clone and fill rows
  rfc8_restart_test.go    T12.4  the restart rows
  rfc8_material_test.go   T12.5  §10.4's two tests and the §3.2 row
  rfc8_halves_test.go     T12.5  the two remote-half tests; T12.8 TestRFC8C_SettingsPoolHalf
  rfc8_health_test.go     T12.6  the health, drain and scheduler rows, with the ref-record corruption they use
  rfc8_space_test.go      T12.7  the local-space and isolation rows
  rfc8_reseed_test.go     T12.8  §15.3's reseed row
  rfc14_test.go           T12.8  L9
internal/vfs/integration/offload_rows_test.go  T12.8  TestV20OffloadHalf, under engine_offload
test/engine/offload-known.yaml  T12.2 to T12.8  one entry per red test or subtest (D9)
test/suites.yaml        T12.8  ./internal/vfs/integration/... in engine-offload's cmd (D9)
```

## 6. Subtasks

Each row subtask lists its rows as a catalogue: the test, what it asks of the fixture, its message
at S2 (D3) and the epic whose issue its entry names. "c, ch, s" stands for `WithCarver()`,
`WithChain()`, `WithSyncer()`; those rows' message is `fixture: the carver is not composed`
("carver" in the tables).

### T12.1 The component options and their refusal

**Subtask T12.1 estimate: 2 man-days.**

- **Track:** the team. **Depends on:** S1.
- **Covers:** R1, R2, R4, R6.
- **Deliverables:** in `enginetest/components.go`:
  ```go
  func WithCarver() Option // RFC 2's carver and assembler, as the content wiring builds them
  func WithChain() Option  // RFC 5's chain over keystest's in-memory keys.Provider
  func WithSyncer() Option // RFC 3's syncer over RFC 4's in-memory store, through codec.Store, under RFC 4's fault wrapper
  func WithRefs() Option   // RFC 16 §3.1's Refs over kvstore
  ```
  An unexported `missing(asked, built []component) (component, bool)`, the first asked component
  not built, in the order carver, chain, syncer, `Refs`; `newFixture` calls it right after applying
  the options and before `journal.Init`, and `refuse(what string)` is the one place the refusal text
  is formed, which every later control calls (D1). D1's `decision:` at `refuse`. Consumed by T12.2
  to T12.8's rows; made real by epics 15 (carver, chain), 16 (syncer) and 19 (`Refs`).

  Four controls RFC 5's plan asks for its engine rows (its epic 11), proposed (D2) and refusing by
  name until the epic named builds each; no row of this epic calls them, so each lands with the
  epic that builds it or with RFC 5's first row, whichever comes first (D8):
  - `RestartWithFreshKeys()`, a restart over the same metadata store, journal directory and remote
    store onto a new `keystest` in-memory provider; epic 15, with `WithChain`;
  - `WrapKeys(wrap)`, the chain's provider wrapped by a fault wrapper (kind 3) the test supplies,
    its parameter typed in RFC 5's `keys.Provider` once that contract exists; epic 15;
  - `WithoutReadahead() Option`, read-ahead off for every share the fixture binds, since
    `ShareSettings` refuses a zero `ReadaheadBlocks` (epic 11's T11.3); epic 17, with read-ahead;
  - `Recorder()`, what the codec under the syncer option recorded (RFC 4's outputs, such as its
    verification failures), read after the fact; epic 16, with `WithSyncer`.
- **Acceptance criteria:**
  - A fixture built with no new option composes as today: every first-part row and entry grades as
    it did.
  - A row asking for any of the four fails at `New`, opening nothing, with exactly the text above
    for the first one missing in order, whatever else it asks for.
  - Nothing in `enginetest` imports a component package.
- **Tests:** `TestMissingIsInOrder`, untagged, a table over `missing` (each subset asked, each
  subset built) asserting the component it names (catches a swapped order, which every row's
  message hides while the carver is missing, R4, R6). The first part's run, unchanged, catches a
  composition this subtask disturbed (R1). No double.
- **Rules:** rule 9, D1's marker.

### T12.2 Group A rows of the offload path

**Subtask T12.2 estimate: 4 man-days.**

- **Track:** the team. **Depends on:** T12.1.
- **Covers:** R2, R3, R5, R6, R9 to R18.
- **Deliverables:** ten rows in `rfc8_offload_test.go` and their entries. Controls (D2, proposed;
  made real by epic 16): `(*Fixture).Remote() *memory.Wrapper`, RFC 4's in-memory store under its
  fault wrapper, on which a row injects `memory.Rule`s with `Fail`, `Lose`, `Cut`, `Flip` or `Hold`,
  deletes through the store's own `Delete` and reads what is stored through `List` and `Get` (D2's
  amendment); `RunPass(ctx context.Context, share entity.ShareID) error` and `RunPassUpTo(ctx,
  share, limit int64) error`, the offer cut at `limit`, both answering their refusal as an error,
  never failing the test, so a row may run them in a goroutine, and both promising that the limit
  bounds the offer's total across files (RFC 1 §3.3), that a pass skips a file a running pass
  already holds (RFC 8 §6.1, one run per key), and that a pass leaves no re-run behind; `PrimaryPair() *Fixture`, a second
  engine over the same metadata store and remote store, with a journal directory and a guard of its
  own; `CrashStore()`, a power loss of the metadata store's host, the store keeping only what it made
  durable, refusing with `fixture: the metadata store host's crash is not built` until epic 19 builds it
  with T19.5 (D2's amendment). Offload commits are faulted with
  `FailUpdatesSetting` and `FaultStore` on the store's described keys (`B‖*`, `F‖*‖rm‖*`, as
  `keys.Describe` joins them), and refs read through `f.FS.Store`. Real from the start:
  `BlockRecords(name entity.BlockName) (intent, block bool)`, whether the store holds a put intent
  and a block record for a name, read from the store's keys; and `Evict(id entity.FileID) error`,
  brought forward from T12.3 because two rows here release, the file's offloaded extents released
  through the real journal's `Release`, its failures returned rather than failing the test. The journal's bits are read through `Offloaded(id entity.FileID)
  []entity.Extent`, the extents of file id the real journal's `Inspect` reports with the offloaded
  bit set, real from the start: `engine.Handle`, which `HandleOf` returns, declares no call that
  reads the bits, and a method only a test calls would fail `TestRFC8C_DeclaredInterfaces`.

  | Row | Test | Asks | Message at S2 | Green |
  | --- | --- | --- | --- | --- |
  | §6.8 per-block reporting | `TestRFC8A_PerBlockReporting` | c, ch, s | carver | 16 |
  | §6.4 guard across a removal | `TestRFC8A_GuardAcrossARemoval` | c, ch, s | carver | 16 |
  | §6.4 guard is not a fence | `TestRFC8A_GuardIsNotAFence` | c, ch, s; `PrimaryPair` | carver | cluster stage (#6580) |
  | §6.6 minted names and intents | `TestRFC8A_MintedNamesAndIntents` | c, ch, s | carver | 16 |
  | §6.7 widening | `TestRFC8A_Widening` | c, ch, s | carver | 16 |
  | §6.7 stretch ends | `TestRFC8A_StretchEnds` | c, ch, s | carver | 16 |
  | §8.3 transfer survives a removal | `TestRFC8A_TransferSurvivesARemoval` | c, ch, s; two files, two passes held | carver | 16 |
  | §5.1 overwrite waits for existence, offload half | `TestRFC8A_OverwriteOfAnOffloadedExtentWaitsForExistence` | c, ch, s | carver | 16 |
  | §5.1 durable commits | `TestRFC8A_DurableCommits` | c, ch, s | carver | 19 |
  | §2.5 restart re-offer | `TestRFC8A_RestartReoffer` | c, ch, s | carver | 19 |
- **Acceptance criteria:**
  - Each row is written whole as R9 to R18 state it, and graded known at its message.
  - `TestRFC8A_TransferSurvivesARemoval` holds two passes in flight at once, over two files (R3).
  - No row's remote store answers every put as stored (R2): the syncer option's store is RFC 4's
    in-memory one under its fault wrapper.
- **Tests:** the ten rows, red. Doubles: RFC 4's in-memory store, kind 2 (RFC 4's suite), under
  its fault wrapper, kind 3; the fixture's fault `kv.KV`, kind 3.
- **Rules:** rule 8, `RestartReoffer` crashes the real journal through its seam, and `DurableCommits`
  the store's host through `CrashStore`, so R17 is written whole.

### T12.3 Group A rows of reads, clones and fills

**Subtask T12.3 estimate: 4.5 man-days.**

- **Track:** the team. **Depends on:** T12.2.
- **Covers:** R2, R5, R6, R19 to R29.
- **Deliverables:** eleven rows in `rfc8_remote_test.go` and their entries. Controls (D2, proposed;
  made real by epic 17): `FailNextFill(err error) (fired <-chan struct{})` at the journal's `Fill`,
  closed once the fault fired; `HoldBetweenReadSteps() (entered <-chan struct{}, release func())`;
  `HoldAfterResolution() (entered <-chan struct{}, next, release func())`, a read held after each
  resolution of its refs, the first and every re-resolution, before its get reaches the store, so a
  relocation or a truncate meanwhile leaves the get an absent block; `HoldNextRelease() (entered
  <-chan struct{}, release func())` on a clone's `CloneHold.Release`, open state's `CloneClose`;
  `ClosedReports() []Closed`, every close open state's table reported to its Sink, an orphan's
  included, where "open state reports the source an orphan" is read, and
  `UnlinkThroughOpens(ctx, name, id) error`, an unlink with the file's durable opens taken from
  open state's table, as the service does, both real from the start (the rows may not import
  `pkg/openstate`), `ClosedReports` under
  the opt-in `WithCloseReports()`, which makes the table's Sink the fixture's recording `Sink`;
  without it the Sink records nothing, so the first part's rows run as before; `HoldBetweenBatches()
  (entered <-chan struct{}, release func())`, in `fixture.go` beside `HoldBatches`, the removal loop
  held at the traced span of a clone's second phase-2 batch, a fixture-only control; `ChunkAt(id entity.FileID, off int64) (block remote.Name, at
  int64)`, the block and position of the chunk covering `off`, from its chunk record, where a row
  aims a `Flip`; `Relocate(ctx context.Context, id entity.FileID, chunk int) error` (a chunk moved
  to a new block and the old one swept; it stays refused until RFC 9 builds GC's relocation, epic
  17's D2); `Evict(id entity.FileID) error` landed
  with T12.2 and is real: the journal's `Release` already works; the engine's own eviction, `evict`
  and its loop, is epic 18's, and no row here needs it. Fetches are held and chunks corrupted with
  `Hold` and `Flip` rules on `Remote()`; `K` is forced small with `NewWithSmallBatches` at 14 entries,
  which leaves the store's key budget at nine, the least above the seven one item needs
  (`keyBudget`), so a phase-2 batch takes one item of each kind.

  | Row | Test | Asks | Message at S2 | Green |
  | --- | --- | --- | --- | --- |
  | §7.1 stale ref | `TestRFC8A_StaleRef` | c, ch, s | carver | 17 |
  | §7.1 the order | `TestRFC8A_TheOrderOfAReadsSteps` | c, ch, s | carver | 17 |
  | §7.2 streaming, verified | `TestRFC8A_StreamingVerified` | c, ch, s | carver | 17 |
  | §7.2 fill cannot fail a read | `TestRFC8A_FillCannotFailARead` | c, ch, s | carver | 17 |
  | §7.2 fill loses to a write | `TestRFC8A_FillLosesToAWrite` | c, ch, s | carver | 17 |
  | §7.7 re-resolution | `TestRFC8A_Reresolution` | c, ch, s | carver | 17 |
  | §7.7 re-resolution, relocation leg | `TestRFC8A_ReresolutionRelocation`, split out by epic 17's T17.9, not one of this epic's tests | c, ch, s | carver | RFC 9 (epic 17's D2) |
  | §7.6 zero ref under an overwrite | `TestRFC8A_ZeroRefUnderAnOverwrite` | c, ch, s | carver | 17 |
  | §9.1 clone keeps writes outside its extent, offload half | `TestRFC8A_CloneKeepsWritesOutsideItsExtentOffloaded` | c, ch, s | carver | 17 |
  | §9.1 no pre-clone fill, demand read | `TestRFC8A_NoPreCloneFill` | c, ch, s | carver | 17 |
  | §9.1 Lost source run carried | `TestRFC8A_LostSourceRunCarried` | c, ch, s | carver | 17 |
  | §9.1 one source state | `TestRFC8A_OneSourceState` | c, ch, s | carver | 17 |
- **Acceptance criteria:**
  - Each row is written whole as R19 to R29 state it, and graded known at its message.
  - "§7.1 the order"'s "swap the two steps in a test build" is the row's own verification, done by
    epic 17 when it turns the row green, not a second test.
- **Tests:** the eleven rows, red. Doubles as T12.2.
- **Rules:** none beyond §2.

### T12.4 Group A rows of restart

**Subtask T12.4 estimate: 5 man-days.**

- **Track:** the team. **Depends on:** T12.2.
- **Covers:** R2, R5, R6, R30 to R37.
- **Deliverables:** eight rows in `rfc8_restart_test.go` and their entries. In `restart.go`,
  frozen (D2): `WithDevices(n int) Option`, refusing `n` above 1 with `fixture: a second journal
  device is not built`; `AcknowledgeLoss(dir string) error`, the store record bound to the lost
  `JournalID`, refusing with `fixture: the lost-journal acknowledgement is not built`;
  `ReopenOwingReconcile()`, refusing with `fixture: a journal owing a reconcile is not built`.
  Proposed, each refusing with its own text: `AcknowledgeRange(dir, segment string, off, n int64)
  error`, the segment named as `journal_range_unreadable` names it, made real by RFC 28's plan with
  the acknowledgement's trigger (epic 19's D9, deferral issue #6586); `HoldNextVisit(id
  entity.FileID) (entered <-chan struct{}, release func())`, epic 19's T19.3;
  `HoldReconcileAfterMarkCheck()` and `HoldReconcileBeforeClose()` (the two holds of R34, each
  `(entered <-chan struct{}, release func())`), T19.12; `ImportRef(share entity.ShareID, id
  entity.FileID, version uint64)`, T19.10; `DeviceOf(share entity.ShareID) string` (the second
  device's directory), T19.6; `DropRefs(id entity.FileID)` (a file's refs deleted behind the journal,
  for the reseed legs), T19.2; `RefuseOpensOn(dir, on)`, `RefuseOpens` for one device, for R35's
  failed-start leg, T19.6; `CrashAllAfter(change func())` and `RestartAllAnsweringStart(change func())
  error`, restarts that hand `Start` every bound share, for R32's rm-row legs and R35's failed-start
  leg, epic 18's T18.10 with `CrashAll`. Every hold is armed before the reopen or restart whose walk would
  pass its point, one hold per file at a time. Real from the start: `RestartAnsweringStart(change
  func()) error`, a restart that answers Start's error, for the failed-start leg of R35, with
  `ErrMatchedUpdate`, the injected refusal of `FailUpdatesSetting`; `JournalOpenTimes()`, the
  clock's time at each open of the journal, for R36's 60 s retry; `WithJournalMax(n, segmentCap)`, the
  journal's `MaxBytes` over a small segment cap, refused below its streams' and spare's footprint, which the rows that fill the journal (R33's eviction leg, R37, R51, R55)
  run with, owned here as the journal's own setting; `WithEngineSettings(s)`, the engine settings a
  row runs with in place of `Settings` (R36's unique 60 s wait, R51's background repack off);
  `ShareOpens(tag) int64`, the journal `Share` opens of a tag by every process, read through the
  fixture's open callback, which R34's one handle and handle opened after the close are asserted on;
  `CrashAfter(change func())`, a crash with a change made while no process runs, and `Unstall()`,
  for R32's device lost under a stalled store; `EvictOn(tag, id)`, `Evict` on another share's
  handle, for R54's cold reads. An unreadable range is a `Seam.SetFault` rule.

  | Row | Test | Asks | Message at S2 | Green |
  | --- | --- | --- | --- | --- |
  | §4.1 verifier inputs, offloaded loss | `TestRFC8A_VerifierUnchangedByAnOffloadedLoss` | c, ch, s | carver | 19 |
  | §2.5 journal gone, acknowledgement | `TestRFC8A_JournalGoneAcknowledged` | `AcknowledgeLoss` | `fixture: the lost-journal acknowledgement is not built` | 19 |
  | §2.5 attach after a device loss, acknowledgement | `TestRFC8A_AttachAfterDeviceLossAcknowledged` | `AcknowledgeLoss` | as above | 19 |
  | §2.5 metadata reconcile | `TestRFC8A_MetadataReconcile` | c, ch, s, `WithRefs` | carver | 19 |
  | §2.5 `Bind` takes over the reconcile's handle | `TestRFC8A_BindTakesOverTheReconcilesHandle` | `ReopenOwingReconcile` | `fixture: a journal owing a reconcile is not built` | 19 |
  | §2.5 unsuitable journal at start, two devices | `TestRFC8A_UnsuitableJournalAtStartBesideAServedDevice` | `WithDevices(2)` | `fixture: a second journal device is not built` | 19 |
  | §2.5 unread range at start | `TestRFC8A_UnreadRangeAtStart` | `WithDevices(2)` | as above | 19 |
  | §2.5 reseed gates offer and eviction | `TestRFC8A_ReseedGatesOfferAndEviction` | c, ch, s, `WithRefs` | carver | 19 |
- **Acceptance criteria:**
  - Each row is written whole as R30 to R37 state it, less §1.2's cluster and RFC 12 legs, and
    graded known at its message.
  - The first part's `TestRFC8A_JournalGone`, `TestRFC8A_AttachAfterDeviceLoss` and
    `TestRFC8A_UnsuitableJournalAtStart` are untouched and green (D5).
  - Legs written narrower than their RFC row, each for the reason given, which the epic turning
    the row green settles: R33's eviction leg is driven by the engine's eviction on occupancy, never
    the fixture's `Evict`, which calls the journal's `Release` and would skip the visit; the
    operations-visit-first legs pin no sentinel file, since every hold is armed before the reopen,
    so a visit is held whether the walk or the operation begins it and an operation that skips it
    answers while the hold is on; R34's "the handle is closed
    once" has no fixture record of closes, only of opens (`ShareOpens`); R36's condition is checked
    to name the segment, not the range, as `journal_range_unreadable`'s detail has no fixed form yet,
    and the acknowledged leg acknowledges the whole segment, which `FailReads` makes unreadable,
    rather than a range read from the condition, which carries no structured range.
- **Tests:** the eight rows, red. Doubles: the fixture's fault `kv.KV` and the journal's crash
  seam, kind 3.
- **Rules:** rule 8, every leg runs over the real journal on a real directory.

### T12.5 Group A rows of capacity and material, and the §3.2 row

**Subtask T12.5 estimate: 2.5 man-days.**

- **Track:** the team. **Depends on:** T12.2.
- **Covers:** R2, R5 to R8, R38 to R41.
- **Deliverables:** `TestRFC8A_CloneResumedAtAFullLimitWithTheRemoteDown` beside
  `TestRFC8A_CloneResumedAtAFullLimit`, and `TestRFC8A_RetryLaterAtTheStore` beside
  `TestRFC8A_RetryLaterAtTheShareLimit`, each a test of its own with its own entry (D5), the parents
  and their #5757 entries untouched (R8). The parent's restart hands `Start` only `f.Share` while
  its clone sits on the second share, so the resume it names never runs (its entry says so); the
  clone test restarts through `CrashAll(opts ...kit.CrashOption)`, in `fixture.go` beside `Crash`, a
  `Crash` whose restart hands `Start` every share the fixture had bound, proposed (D2) and made real
  by epic 18 with the row.
  `TestRFC8A_DestroyedMaterial` and `TestRFC8A_DestroyedMaterialCrashBeforeUnmark` (D6) and
  `TestRFC8A_NoGateIsSafety` (D4) in `rfc8_material_test.go`. In `material.go`: `WithoutGates()
  Option`, frozen, refusing with `fixture: the gates' switch is not built` until epic 16; proposed,
  made real by epic 18: `DestroyDataKey(ns entity.NamespaceID)`, `DestroyMasterKey()`,
  `MarkRecordDestroyed(ns entity.NamespaceID)`, `DestroyCurrent(ns entity.NamespaceID)`,
  `HoldBetweenPinAndCommit()`, `HoldBetweenCommitAndMark()`, `MarkRecordDestroyed`'s sibling
  `MaterialDestroyed(err error) bool`, the provider's destroyed-material error checked in the
  fixture, as the rows may not import `pkg/transform/keys`; `DestroyDataKey` and
  `MarkRecordDestroyed` install a fresh current data key, `DestroyCurrent` none, and
  `DestroyDataKey` waits for nothing, so the data-key leg waits for the notice's `Unmark` through
  the journal's bits and a destroy made under `HoldBetweenCommitAndMark` cannot deadlock on it;
  and `HoldNextUnmark() (entered <-chan struct{}, release func())`, the destroy notice held after it
  records the material destroyed and before it takes the lock its `Unmark` shares with Mark's check
  (RFC 8 §10.4), made real by epic 18's T18.6, whose commit-to-mark leg holds it throughout, and used
  by epic 19's crash row, which crashes while it holds. The quota, `413`, `403` and outage legs
  are `Fail` rules on `Remote()`.

  | Row | Test | Asks | Message at S2 | Green |
  | --- | --- | --- | --- | --- |
  | §2.5 clone resumed at a full limit, remote half | `TestRFC8A_CloneResumedAtAFullLimitWithTheRemoteDown` | c, ch, s; `CrashAll` | carver | 18 |
  | §10.2 retry later, store legs | `TestRFC8A_RetryLaterAtTheStore` | c, ch, s | carver | 18 |
  | §10.4 destroyed material | `TestRFC8A_DestroyedMaterial` | c, ch, s | carver | 18 |
  | §10.4 destroyed material, crash before `Unmark` | `TestRFC8A_DestroyedMaterialCrashBeforeUnmark` | c, ch, s, `WithRefs`; `HoldNextUnmark` (18) | carver | 19 |
  | §3.2 no gate is safety | `TestRFC8A_NoGateIsSafety` | `WithoutGates` | `fixture: the gates' switch is not built` | 16 |
- **Acceptance criteria:**
  - Each row is written whole as R38 to R40 state it and graded known at its message.
  - The two #5757 parents are unchanged and still graded by their own entries, on their own
    messages (read in the run's report); no new test's failure excuses theirs.
  - The clone test's restart hands `Start` both shares, so the resume runs in `Start`, not in a
    later `Bind`.
- **Tests:** the five, red. Doubles as T12.2, and `keystest`'s in-memory `keys.Provider`, kind 2
  (RFC 5's suite).
- **Rules:** rule 6, the #5757 entries stay for epic 18, whose pull request closes #5757.

### T12.6 Group B rows of health, drain and the scheduler

**Subtask T12.6 estimate: 3 man-days.**

- **Track:** the team. **Depends on:** T12.2.
- **Covers:** R5, R6, R42 to R48.
- **Deliverables:** seven rows in `rfc8_health_test.go` and their entries. In `work.go`, frozen:
  `BlockNextRun(source string, shard entity.ShardID) (release func())`, refusing with `fixture: the
  engine's work queue is not built` until epic 14, its release also registered with the test's
  cleanup. Proposed, in `work.go`: `Liveness() error`, the watchdog's verdict over the scheduler's
  loops on the fixture's clock, refusing with `fixture: the work scheduler's watchdog is not built`,
  made real by epic 14's T14.1. Proposed, in `remote.go`: `FlowHealth(d remote.Direction) error`, the share's syncer flow's
  `Health(d)`, the store's own state the rows read instead of the engine's `Stats`, refusing with
  `fixture: the share's syncer flow is not built`, made real by epic 16's T16.1. Proposed, in `salvage.go`,
  made real by epic 20's T20.3: `SalvageTo(dir string)`, refusing with `fixture: the salvage export
  is not built`, and `LeaveTag(tag journal.ShareTag, n int64)`, n bytes left on the real journal
  under a tag no share record names, for the next restart to strand, refusing with `fixture: the
  stranded-tag writer is not built`. Real and frozen, in `fixture.go` beside `FaultStore`:
  `PutRecord(key, value []byte) (restore func())`, a record written at key outside any engine
  transaction and restored by the returned func or the test's cleanup. Drift is raised through a rule on
  `Remote()`, made real by epic 16. No control drops a dispatch wakeup: that leg of "§6.1.1 a stuck run"
  is epic 13's single-instance test, which epic 14's T14.9 names in the row's place.
  In `rfc8_health_test.go`, used there only: an undecodable value written at a file's ref key
  through `PutRecord` and restored, kind 3, as `TestRFC8B_RemovalWedge`'s `refsFault` does for the
  truncate. The stranded tag is left with `LeaveTag`, over the real journal: the first
  part strands a tag only in unit tests over `FakeJournal` (`leaveTag` in `strand_start_test.go`),
  which no row can reuse. The row asks `WithChain`, since epic 20 seals every stranded export with a
  fresh salvage key wrapped under the master key (its D8), and an export with no master key fails
  for that reason instead of the one the row sets. The export is refused by naming a path under a
  regular file, which refuses even a root process. An
  offered reader that fails every read is a `Seam.SetFault` rule on the file's segment. Rows read
  conditions from `Stats()` in every scope, the node's, the journal's and each share's, and the scheduler's figures from
  `JournalStats.Work` by source and shard.

  | Row | Test | Asks | Message at S2 | Green |
  | --- | --- | --- | --- | --- |
  | §11.1 health per direction | `TestRFC8B_HealthPerDirection` | c, ch, s; `FlowHealth` (epic 16) | carver | 20 |
  | §11.1 offload health | `TestRFC8B_OffloadHealth` | c, ch, s | carver | 20 |
  | §11.1 `stranded_export_failed` | `TestRFC8B_StrandedExportFailed` | ch; `LeaveTag`, `SalvageTo` | `fixture: the chain is not composed` | 20 |
  | §11.4 drain names its blocker | `TestRFC8B_DrainNamesItsBlocker` | c, ch, s | carver | 20 |
  | §6.1.1 a stuck run | `TestRFC8B_AStuckRun` | `BlockNextRun`, `Liveness` | `fixture: the engine's work queue is not built` | 14, then 20 (`work_queue_stalled`) |
  | §2.5 join | `TestRFC8B_JoinWaitsForAPassInAStalledPut` | c, ch, s | carver | 16 |
  | §8.1 removal wedge, undecodable ref | `TestRFC8B_RemovalWedgeUndecodableRef` | none | `the removal source reports no retry of the wedged file` | 14 |
- **Acceptance criteria:**
  - Each row is written whole as R42 to R48 state it and graded known at its message.
  - `TestRFC8B_RemovalWedgeUndecodableRef` asserts first that the wedged removal retries at the
    backoff cap, read from `JournalStats.Work["removal"]` for the file's shard, which T11.4's stub
    leaves empty, so it is red at that assertion; it then asserts the clone-onto leg, the
    `removal_stalled` condition per file and the other removals completing. Red at S2, it turns
    green in epic 14, whose issue its entry names; if it passes at S2 it lands green with no
    entry, and epic 14 keeps it green.
  - `TestRFC8B_AStuckRun` covers the stuck run over the engine's instances only, every slot of a
    source held by overdue runs among them; its reason says the lost-wakeup leg is epic 13's
    single-instance test.
- **Tests:** the seven rows, red. Doubles: kind 3 around the fixture's `kv.KV` and the remote
  store.
- **Rules:** rule 2, the corrupted ref is the input epic 14's fuzz target also feeds; rule 3, rows
  read conditions and counters through `Stats`.

### T12.7 Group B rows of local space and isolation

**Subtask T12.7 estimate: 2.5 man-days.**

- **Track:** the team. **Depends on:** T12.4.
- **Covers:** R5, R6, R49 to R54.
- **Deliverables:** six rows in `rfc8_space_test.go` and their entries. Proposed, made real by
  epic 18: `MeasuredDrain() float64`, the drain rate *r* as the engine reads it.

  | Row | Test | Asks | Message at S2 | Green |
  | --- | --- | --- | --- | --- |
  | §10 occupancy triggers eviction | `TestRFC8B_OccupancyTriggersEviction` | c, ch, s | carver | 18 |
  | §10.2 refusal loop | `TestRFC8B_RefusalLoop` | c, ch, s | carver | 18 |
  | §10.3 repack reserve | `TestRFC8B_RepackReserveOverReleasedSegments` | c, ch, s | carver | 18 |
  | §10.2.1 pacing law | `TestRFC8B_PacingLaw` | c, ch, s | carver | 18 |
  | §2.3 removal during a reconcile | `TestRFC8B_RemovalDuringAReconcile` | `ReopenOwingReconcile` | `fixture: a journal owing a reconcile is not built` | 19 |
  | §1.1 no cross-share slowdown, cold reads | `TestRFC8B_NoCrossShareSlowdownColdReads` | c, ch, s | carver | 17 |
- **Acceptance criteria:**
  - Each row is written whole as R49 to R54 state it and graded known at its message.
  - The pacing law's delay is read on the fixture's test clock, never slept (`CLAUDE.md`,
    "Synchronise on events"); the cold-read row measures latency as the first part's
    `TestRFC8B_NoCrossShareSlowdown` does, with the same stated ceiling.
- **Tests:** the six rows, red. Doubles as T12.2.
- **Rules:** none beyond §2.

### T12.8 Group C rows and the other plans' rows

**Subtask T12.8 estimate: 1.5 man-days.**

- **Track:** the team. **Depends on:** T12.4.
- **Covers:** R5 to R7, R55 to R58.
- **Deliverables:** `TestRFC8C_Reseed` in `rfc8_reseed_test.go`; `TestRFC8C_SettingsPoolHalf`, a
  top-level test in `rfc8_halves_test.go` beside `TestRFC8C_Settings` (D5, D7); `TestRFC14_L9` in
  `rfc14_test.go`, through the fixture's open-state table, evicting through epic 18's loop on
  occupancy, as `TestRFC8B_OccupancyTriggersEviction` does, never through T12.3's `Evict`, so it
  needs nothing of T12.3; `TestV20OffloadHalf`, a top-level test in
  `internal/vfs/integration/offload_rows_test.go` under `engine_offload`, run on its own rather than
  through `overBoth`, passing the options to `enginetest.New`, with `./internal/vfs/integration/...`
  added to the `engine-offload` suite's `cmd` (D9); their entries. Every file this subtask writes
  carries `engine_offload`, and none of them is an `engine_conformance` file. Proposed, made real by epic
  16's T16.9: `SetNamespaceTarget(ns entity.NamespaceID, target int64)` in `space.go`, the
  namespace's chunking Target written underneath the engine, for `TestRFC8C_SettingsPoolHalf`.

  | Row | Test | Asks | Message at S2 | Green |
  | --- | --- | --- | --- | --- |
  | §2.5 reseed | `TestRFC8C_Reseed` | c, ch, s, `WithRefs` | carver | 19 |
  | §2.4 settings, pool half | `TestRFC8C_SettingsPoolHalf` | c, ch, s | carver | 16 |
  | L9 | `TestRFC14_L9` | c, ch, s | carver | 18 |
  | V20, offload half | `TestV20OffloadHalf` | c, ch, s | carver | 18 |
- **Acceptance criteria:**
  - Each row is written whole as R55 to R58 state it and graded known at its message;
    `TestRFC8C_Settings` and `TestV20` are unchanged and stay green, and `engine-conformance` runs
    as it did.
- **Tests:** the four, red.
- **Rules:** none beyond §2.

## 7. Order of work

```mermaid
flowchart TD
  S1(["S1 interfaces frozen"]):::sync --> T12_1["T12.1 component options"]
  T12_1 --> T12_2["T12.2 offload-path rows"]
  T12_2 --> T12_3["T12.3 read, clone and fill rows"]
  T12_2 --> T12_4["T12.4 restart rows"]
  T12_2 --> T12_5["T12.5 capacity, material, §3.2"]
  T12_2 --> T12_6["T12.6 health, drain, scheduler rows"]
  T12_4 --> T12_7["T12.7 local space and isolation rows"]
  T12_4 --> T12_8["T12.8 Group C, L9, V20"]
  T12_2 --> C1(["after T12.2: the refusal shape is proved in CI"]):::sync
  T12_3 & T12_5 & T12_6 & T12_7 & T12_8 --> S2(["S2 red rows in CI"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T12.1 is the blocker; T12.2 proves the refusal and the entry shape in CI before the other row
subtasks copy it. T12.3, T12.4, T12.5 and T12.6 can then run side by side.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T12.1, T12.2 | 6 | — | the options and their first rows, which prove the refusal in CI |
| 2 | T12.3, T12.5 | 7 | PR 1 | reads, clones, capacity, material and the gates: the rows over the remote store's faults |
| 3 | T12.4, T12.7, T12.8 | 9 | PR 1 | restart, reconcile and local space, sharing `restart.go`'s controls |
| 4 | T12.6 | 3 | PR 1 | health, drain and the scheduler; can be open beside PRs 2 and 3 |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **Every row here was reviewed by reading only (the user's rule, 2026-12-14).** Each row lands red
  behind a refused control, so none of its assertions has run. Whoever turns a row green
  break-checks it against a wrong engine, breaking the behaviour the row guards and watching the row
  fail on its assertion, and fixes the row in the same change if it cannot fail on a wrong engine or
  cannot pass on a right one.

- **The plan's four #5757 test names are not the suite's.** The plan names `TestRFC8A_Clone` and
  `TestRFC8B_SharedJournal` among #5757's entries; `known.yaml` lists
  `TestRFC8A_CloneRetryLaterAtTheDestinationLimit` and `TestRFC8B_SharedJournalRetryLaterAtTheLimit`,
  beside `TestRFC8A_RetryLaterAtTheShareLimit` and `TestRFC8A_CloneResumedAtAFullLimit`. This epic
  leaves the four as `known.yaml` has them (R8); epic 18 closes #5757 against those names.
- **The one-source-state row clones 16 MiB, not the RFC row's 1 GiB (user decision, 2026-12-14).**
  The fixture's journal holds 64 MiB, so 1 GiB cannot be held dirty or copied. The departure is
  accepted on three conditions, all met by `TestRFC8A_OneSourceState/batches`: at least four
  batches. `NewWithSmallBatches` at 14 entries, a limit that leaves K at nine once `keyBudget` sets
  its five fixed records aside, gives one item per kind per batch, as any K below 54 does
  (`resumeBatch` reserves four keys and splits the rest over five kinds of ten keys). So the batch
  count follows the carved chunks, not K: only [0, 15 MiB) is carved before the clone, and the row
  asserts at least four carved chunks, at the fixture's 256 KiB Target that epic 15 composes, so a
  carver at a larger Target fails with a clear message rather than cloning in one batch. The hold
  is between batch 1 and batch 2, through `HoldBetweenBatches`, not before batch 1, and the row
  asserts the clone's cursor then lies past 0 and not past the far write; the far write stands at
  90 % of the clone, as the RFC's [900, 901 MiB) does of 1 GiB. The row clones 1 GiB once the
  fixture's journal can hold it.
- **"§3.2 no gate is safety" stays red until the Group A rerun under no gates exists (user
  decision, 2026-12-14).** `TestRFC8A_NoGateIsSafety` ends in `t.Error("the Group A rerun under
  no gates is not built")`, so the switch landing alone cannot turn it green. Its entry's message
  is today the switch's refusal, the first check it meets (D3); epic 16, building the switch,
  rewrites it to the rerun's failure, and the change that builds the rerun removes that failure.
- **"§3.2 no gate is safety" turns green with the last Group A row, not with epic 16.** Epic 16
  builds the gates' switch and the rerun, and splits the row's entry into its failing subtests'
  (D4); the parent passes only once every row it reruns does, at epic 22 at the latest. The plan's
  epic 16 "Done when" lists it; epic 16's document says the narrower thing. Epic 16 also measures
  the suite's run time, which the rerun roughly doubles under `-race`, against the cell's 30-minute
  timeout.
- **RFC 8 §15.3's "§2.4 settings" configures `Min ≥ Target` and has `Apply` refuse it**, while RFC
  2 §3.2 makes `Min` unconfigurable and `Target` a namespace's setting that reaches the engine at
  `Bind`. D7 tests a refused `Target` at `Bind`; epic 16, which turns the row green, proposes the
  RFC row's rewording in its pull request.
- **Whether the component options' default flips** once offload is composed (the first part's
  rows assume none): the integration epic decides, with the composition it builds (D1).
- **A row is written before it can run past its refusal**, so its own assertions have never failed
  when it lands, and `CLAUDE.md`'s "break the code and watch it fail on the assertion" cannot be
  done here. The epic that makes a row's refusal real does it as it rewrites the message (plan rule
  6), and the epic that turns it green again before removing the entry. A leg may meet a detail its
  RFC row did not foresee; that epic corrects it in its pull request and says so, and a correction
  that weakens what the RFC row asserts is an RFC amendment, not a test edit.
- **The salvage leg of "§2.5 metadata reconcile"** (a stranded tag's export runs during the
  reconcile) needs epic 20's export, so the row may stay red after epic 19 until epic 20 lands;
  whichever lands second removes the entry.
- **Estimate.** 25 man-days in 8 subtasks against the plan's 24 in 7: the restart rows (two of the
  RFC's longest) are a subtask of their own, and the §3.2 rerun moved to epic 16 (D4).
