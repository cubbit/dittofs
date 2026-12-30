# Epic 20: engine offload health, drain and salvage

**Sources:** [RFC 8](../docs/internals/rfcs/rfc-8-engine.md) §3.1 (`health`, one policy function
of its own), §11.1 (health derived from recent outcomes, per direction, the drifted store, the
share's offload conditions, the registry names the engine raises, `stranded_export_failed`), §11.2
(the remote-unavailable row), §11.4 and §12.1 (the drain figures, the oldest unoffloaded age and its
bound, `WaitOffloaded`), §2.5 step 5 (the salvage export after serving, then `Forget`), §10.4 (the
destroyed material whose dependence `material_destroyed` reports), §13's RFC 8 E12 and E21, §14 (the
drain series, the offload health logs), and §15.2's rows "§11.1 health per direction", "§11.1
offload health", "§11.1 `stranded_export_failed`" and "§11.4 drain names its blocker", with §6.3's
"O2 long outage" check for its condition half; [RFC 1](../docs/internals/rfcs/rfc-1-journal.md) §3
(a stranded tag salvaged after serving: where, what, format, protection, failure, and `Forget`
only after the export) and its "§3 stranded tag salvaged after serving" row;
[RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) §2.2 (a scratch path checked against
every journal at every start, its free space shared through one filesystem, pool or thin volume
group) with its "§2.2 scratch paths" row's salvage leg, and Appendix B's "oldest unoffloaded extent
alert" row; [RFC 25](../docs/internals/rfcs/rfc-25-observability.md) §2.5 (per-share figures and
their sum), §3.3 (a share inherits its store's conditions), §3.4 (derived, never latched) and §3.9's
rows for the six conditions this epic raises; [RFC 5](../docs/internals/rfcs/rfc-5-transforms.md)
Appendix B.2 (the salvage key) and B.4 (`material_destroyed`, with `data_loss`);
[RFC 3](../docs/internals/rfcs/rfc-3-syncer.md) §2.8 (the flow's `Healthy` and `Health`, a cause
per direction).
**Track:** A, but T20.1 to T20.3, which are track B's.
**Epic 20 estimate: 8 subtasks, 24.5 man-days.**
**Depends on:** sync point **S2**, red rows in CI (epic 12): the fixture's `SalvageTo`,
`Remote()` (faulted with `memory` rules, epic 12's D2 amendment) and `BlockNextRun`, and the four rows this epic turns green; **epic 13**'s
`workqueue.Stats` with `Stalled` (its D8, #5986) and T13.4's stall
test; **epic 14**'s age tick, which walks each binding's `DirtyFiles`; **epic 15**'s `Failures`
(its D11) and `offload.Stats` (its D14); **epic 16**'s pass outcomes per binding (`Done`, `Retry`,
`Throttled`, `result="skipped"`) and each binding's flow (its T16.3, T16.4); **epic 18**'s
destroyed-material set (its D10, T18.4); **epic 19**'s reseed read of the destroyed key records and
the `Census` view on `kvstore`; **S5**: RFC 5's salvage-key wrap (the RFC 5 plan's epic 6, T6.4,
its D13, whose configuration D5 here names) and the RFC 3 plan's epic 5, the syncer's `health.Source` in
`internal/node/content`.
**Blocks:** epic 19's "§2.5 metadata reconcile" row, whose salvage leg needs T20.3; the
integration epic, which adapts every condition this epic puts in `Stats` into the engine's
`health.Source`, loads `salvage.path` and the alert bound, and passes the content wiring's
`Salvage` and `MaterialInUse`, built here, to the engine; epic 22, whose benchmarks stop their
clocks at `WaitOffloaded`.

**Offload rows' known file (epic 12's D9):** epic 12's rows run in the `engine-offload` suite under
the `engine_offload` build tag, and their entries live in `test/engine/offload-known.yaml`, not
`test/engine/known.yaml`, which keeps v1.0-rc's entries. Where this document rewrites or removes the
`known.yaml` entry of an epic 12 row, read `offload-known.yaml`.

---

## 1. Goal

Epic 20 makes the engine say how offload is doing, wait for it, and save what a stranded journal
tag holds. It adds no gate: every figure and condition here is a report, derived from current
evidence each time `Stats` is read, and the engine's offload, eviction and reads behave exactly as
epics 15 to 18 left them.

**At the end of the epic:**

- a share whose dirty bytes have seen no offload succeed for 5 minutes reports `offload_stalled`, its
  cause saying whether the store's put direction or something else stopped it, and a file the
  pipeline has backed off reports `file_offload_failing`; both clear on their own once their
  evidence goes;
- `Stats` carries, per share and summed, dirty bytes, the drain rate over 10 s, the time to drain,
  and the oldest unoffloaded age, and `offload_age_exceeded` stands while that age is past the
  share's bound;
- each journal reports `work_queue_stalled` for every source and shard the scheduler finds stalled;
- `WaitOffloaded` returns once every byte written to the node before the call is offloaded, removed,
  released or salvaged, and at its context's end names the oldest file left and what holds it;
- every stranded tag is exported under `salvage.path` after serving starts, sealed with a fresh
  salvage key the content wiring wraps, durably, and only then forgotten; a failed export raises
  `stranded_export_failed` naming the tag and is retried while serving;
- `material_destroyed` names each namespace and material whose destroyed key something still
  depends on, or whose dependence is not yet known, and clears once nothing depends on it.

### 1.1 In scope

RFC 8 §3.1's `health` and the conditions of §11.1 that need offload; §11.4's figures and
`WaitOffloaded`; the salvage export of RFC 1 §3 and its start-time path check; the engine's
`material_destroyed` evaluation; the content wiring's two adapters these call, `Salvage` and
`MaterialInUse`; the log lines §14 names for these; the rows listed in Sources.

### 1.2 Out of scope

- The store's own `store_put_unhealthy` and `store_get_unhealthy`, and their inheritance by every
  share on the store (RFC 25 §3.3): the syncer raises them (the RFC 3 plan's epic 5 builds its
  `health.Source`), and the integration epic composes the inheritance through `Share.Store` (D1).
- `*Engine` as a `health.Source` (RFC 8 §11.1's last paragraph): the integration epic adapts
  `Stats`' conditions into it, as the offload plan's rule 7 has the node do.
- Gating offload on the flow's put health, the put-unhealthy pause and the skipped pass: epic 16.
  The refusal table's answer from the put cause: epic 18. Failing **Remote** reads distinguishably:
  epic 17.
- Naming the drifted setting in the share's condition: it arrives as RFC 3's `ErrDrift`, which
  lands with `SetDrift`'s first caller, GC's `Recheck` (the offload plan's §6.1 row "Detecting
  bucket-setting drift", owner RFC 9). This epic carries whatever cause `Health(Put)` names, so
  `ErrDrift` needs no change here when it lands.
- Exporting a tag in plaintext because its share is known to use no transforms, writing the chain
  identity beside the export, and the old-to-new `FileID` map: each needs what a recovery import
  records (the offload plan's §6.1 row "§11.2's metadata-store-lost row and the salvage's
  recovery-import side", owner RFC 26). Until then every export is sealed (D8).
- Retained versions of a held extent: none exist before snapshots, so an export holds each extent's
  one version (D7; the offload plan's §6.1 row "Snapshot-hold ordering in the pipeline", owner
  RFC 12, brings holds).
- The master-key destroy's check that no retained salvage export names the key (the offload plan's
  §6.1 row of that name, owner RFC 5's plan).
- The node's upload drain calling `WaitOffloaded` (the offload plan's §6.1 row "The node's upload
  drain calling `WaitOffloaded`", owner RFC 30's plan). `WaitOffloaded`'s first caller is epic 22.
- Loading `salvage.path` from the bootstrap file (RFC 13 Appendix C) and the alert bound from the
  settings table, passing `Salvage` and `MaterialInUse` to the engine, registering the engine's
  `health.Source` and the alert rules: the integration epic.
- RFC 8 §15.4's benchmarks, whose clocks stop at `WaitOffloaded`: epic 22.

### 1.3 Names used here

- **E2**, epic 12, red rows and test foundations: the fixture's controls and the rows listed in
  `test/engine/offload-known.yaml`.
- **S2**, red rows in CI: the end of epic 12.
- **S4**, offload complete in the fixture: epics 13 to 20 done; the integration epic starts there.
- **S5**, offload components built: the RFC 2 to RFC 5 plans' implementation epics; its parts this
  epic needs are RFC 5's salvage-key wrap and the syncer's `health.Source`.
- **S1d**, transform pipeline agreed: the RFC 5 plan's S1, which fixed the salvage-key wrap's
  signature (`keys.SalvageWrapper`).
- **The integration epic**, epic 21: the node composes offload.
- **The first part**: the journal-only engine, epics 1 to 10 of RFC 8's first plan, whose
  `strandUnclaimed`, `retryUnsuitable`, conditions and `Stats` this epic extends.
- **RFC 8 E12, E21**: invariants of RFC 8 §13, never epics.
- **O2, O6**: rows of RFC 8 §6.3's pipeline requirements and checks, never epics.

## 2. How the general rules apply

The rules are those of [the offload plan's §1.5](rfc-8-offload-engine-plan.md#15-general-rules-for-each-epic),
cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, **Independent unit tests** ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | the unit fixture over the first part's in-memory journal, RFC 3's real syncer over RFC 4's in-memory store through `codec.Store` under RFC 4's fault wrapper (kinds 2 and 3), RFC 5's real provider through `keystest`, the content wiring's real `Salvage` and `MaterialInUse` (built here, D5, D10), `kvstore` over the in-memory `kv.KV`, `t.TempDir()` for `salvage.path`, and the test clock (kind 1); no engine-side double |
| rule 2, **Fuzz the key and ref decoders the queue's rebuild reads** | none | nothing here decodes bytes the engine reads back: the salvage export is written for an operator's tools, and the tests' reader of it is test code. The format is fixed in a `decision:` (D7) |
| rule 3, **Observability follows RFC 25** | T20.4 to T20.8 | the six conditions by RFC 25 §3.9's names and scopes, in `Stats`, through the first part's `Condition` alias (the `pkg/health` contract, which #5775 made it; this epic adds no other use); `engine_dirty_bytes`, `engine_drain_bytes_per_second`, `engine_drain_seconds` and `engine_unoffloaded_oldest_seconds` filled per share and as the sum or the worst, no per-operation share label; the log lines RFC 8 §14 names |
| rule 4, **Profiling** | T20.3, T20.6, T20.8 | the engine's background loop (D14) and `WaitOffloaded` run under the fixture's `prof.Watch`; the loop left running after `Stop`, a stranded tag's handle left open, or a wait left running fails it |
| rule 5, **Public interface and internals** ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | every condition is asserted at `Stats()`, which the node's adapter reads; the export at the bytes on disk, its key unwrapped with the master key as an operator's tool would; `Forget` at the journal's `Stats().Shares`; `WaitOffloaded` at its return |
| rule 6, **Known failures shrink** | T20.3, T20.4, T20.6 | `TestRFC8B_StrandedExportFailed`, `TestRFC8B_HealthPerDirection`, `TestRFC8B_OffloadHealth` and `TestRFC8B_DrainNamesItsBlocker` leave `known.yaml` in the subtask that turns each green; T20.3 names the engine test in the reason of `test/journal/trace.yaml`'s "stranded tag salvaged after serving" row |
| rule 7, **v2 ignores v1, and the engine imports only what RFC 0 §1.2 allows** | T20.2, T20.8 | `Salvage` and `MaterialInUse` are engine-declared (D5, D10) and implemented in `internal/node/content`, so the engine imports nothing of `pkg/transform/keys/provider`, the chain's subpackages or `kvstore`'s census; `keys.MaterialID` is the `keys` contract, allowed with epic 15 |
| rule 8, **Real dependencies for properties of those dependencies** ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | T20.1, T20.3 | the export on a real directory, its syncs and renames asserted through a pass-through recorder around the real filesystem calls (D7); `Forget` over the first part's real journal on a real directory for the restart leg; the path check's Linux readers over recorded `mountinfo` and `sysfs` trees |
| rule 9, **Code comment conventions** ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T20.1 to T20.8 | RFC 1 §3's salvage `ponytail:` (every held extent) and `decision:` (after serving) at the export; this epic's markers, each named in §4 |
| rule 10, **A test must be able to fail** ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | every test names the planted break it catches; R1's "never folded" is a review rule, which the rule leaves as one |
| rule 11, **A symbol is exported only if the RFC's interface uses it** | T20.1, T20.2, T20.3, T20.7, T20.8 | exported: `Deps.SalvagePath`; `Deps.Salvage` (T20.3) with `Salvage` and `Seal` (RFC 1 §3's export, D5); `ShareSettings.OffloadAgeAlert` (RFC 13 Appendix B, D9); `Deps.MaterialInUse` (D10); `offload.Stats.OffloadedBytes`, read by the engine across its own package boundary (D11); the content wiring's two constructors. `offloadHealth`, the drain ring and the export writer are unexported |
| rule 12, **Each subtask creates only what it declares** | all | `Handle.Extents` joins `Handle` with the export that first calls it (T20.2); each `Deps` member with its first caller; `ScopeNamespace` joins the first part's scope aliases with `material_destroyed` (T20.8) |

## 3. Requirements and invariants

Every obligation the sources place on this epic, numbered so subtasks and tests can cite them.

**Offload health**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `health` is one policy function of its own, per share and per direction: it is fed outcomes and read per share, and is never folded with another policy function nor calls one | MUST NOT | RFC 8 §3.1 | T20.4 |
| R2 | The engine reads the store's state only through its flow's `Healthy(d)` and `Health(d)`, and never probes the store itself to derive health | MUST NOT | RFC 8 §11.1; RFC 3 §2.8 | T20.4 |
| R3 | Health is per direction: a put-unhealthy store raises no condition about reads, and the share reports the two directions apart, each as the store's condition the share inherits | invariant | RFC 8 §11.1; RFC 25 §3.3 | T20.4 |
| R4 | A drifted store is put-unhealthy: its passes are skipped and its share's condition carries the put direction's cause; reads carry on | MUST | RFC 8 §11.1, RFC 8 E21; RFC 3 §2.8 | T20.4 |
| R5 | Sustained inability to offload is a condition of the share, `offload_stalled`, distinguishable from the remote being unreachable: an offload failing on metadata with the remote healthy is raised too | MUST | RFC 8 §11.1, RFC 8 E12; RFC 0 §10.2; RFC 25 §3.9 | T20.4 |
| R6 | A file the pipeline has backed off as failing is a condition of the share naming the file, `file_offload_failing` | MUST | RFC 8 §11.1, §6.3 O6; RFC 25 §3.9 | T20.5 |
| R7 | Every condition is derived from current evidence each time it is read, and cleared once the evidence no longer holds, its subject's removal included; none is a flag set until something clears it | MUST, MUST NOT | RFC 25 §3.4; RFC 3 §2.8 ("health is probed, never stored as a flag") | T20.3, T20.4, T20.5, T20.7, T20.8 |
| R8 | The conditions are reported in `Stats`, per share, per journal and for the node, the namespace's as namespace-scoped, under RFC 25 §3.9's names and scopes | MUST | RFC 8 §11.1, §12.1; RFC 25 §3.9 | T20.3, T20.4, T20.5, T20.7, T20.8 |
| R9 | Ill health may slow offload attempts but never stops them without something independent observing recovery: no condition here gates anything | MUST NOT | RFC 8 §11.1 | T20.4 |
| R10 | An offload health condition raised logs at `Warn`, or `Error` for an unhealthy one, and cleared at `Info`, each with its name, subject, cause and duration, and so does a file backed off as failing | MUST | RFC 8 §14 | T20.5 |
| R11 | §11.1 health per direction: every put failing while gets succeed stops passes, **Remote** reads succeed and only a put condition is reported; drift stops puts, not reads | test row | RFC 8 §15.2 | T20.4 |
| R12 | §11.1 offload health: offload commits that all conflict with the remote healthy raise an offload condition, distinct from remote-unreachable, before the journal fills | test row | RFC 8 §15.2 | T20.4 |
| R13 | O2 long outage, the condition half: through 24 simulated hours of an unavailable remote with 10⁴ dirty files, no `file_offload_failing` is raised, exactly one `store_put_unhealthy` is, and the share reports its offload condition; the remote-unavailable row's engine answer, backing off offloads, is reported, not raised as a failing file | test row | RFC 8 §6.3, §11.2 | T20.5 |

**Drain**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R14 | Per share and summed: dirty bytes, the drain rate over a recent window, and the time to drain at that rate | MUST | RFC 8 §11.4, §14 (`engine_dirty_bytes`, `engine_drain_bytes_per_second`, `engine_drain_seconds`) | T20.7 |
| R15 | The age of the oldest unoffloaded extent each share's journal holds, from the journal's `OldestDirty` | MUST | RFC 8 §11.4, §14 (`engine_unoffloaded_oldest_seconds`); RFC 1 §3.7 | T20.7 |
| R16 | `offload_age_exceeded` is raised for a share while that age is past the share's configured bound | MUST | RFC 8 §11.4; RFC 13 Appendix B ("oldest unoffloaded extent alert"); RFC 25 §3.9 | T20.7 |
| R17 | Per-share figures carry no per-operation share label; each also has an unlabelled sum, and for an age the worst value | MUST | RFC 8 §14; RFC 25 §2.5 | T20.7 |
| R18 | `WaitOffloaded` returns once every byte written to the node before the call is offloaded; bytes removed or released after the call count as offloaded | MUST | RFC 8 §11.4, §12.1 | T20.6 |
| R19 | A wait ended by its ctx returns an error naming the oldest file still unoffloaded and its cause: the condition holding it, such as `file_offload_failing` or a put-unhealthy store, or none when offload is only behind | MUST | RFC 8 §11.4, §12.1 | T20.6 |
| R20 | §11.4 drain names its blocker: with one file whose offered reader fails every read and another truncated mid-drain, the wait returns at its deadline naming the failing file and `file_offload_failing`, never the truncated one | test row | RFC 8 §15.2 | T20.6 |

**The work scheduler**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R21 | `work_queue_stalled` is raised on the journal, naming the source and the tenant, while a run has outlived twice its run timeout or entries have been due with none dispatched for 5 minutes, as the scheduler reports it | MUST | RFC 8 §11.1, §6.1.1; RFC 25 §3.9 | T20.5 |

**Salvage**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R22 | Every stranded tag is exported for salvage **after** serving starts, while serving, and never before it: the export never withholds service | MUST | RFC 1 §3; RFC 8 §2.5 step 5 | T20.3 |
| R23 | `Forget` of a tag runs only after its export has succeeded; until then the tag stays stranded and its extents unevictable | MUST | RFC 1 §3; RFC 8 §2.5 step 5 | T20.3 |
| R24 | Exports go under `salvage.path`; at every start the path is checked against every journal and every journal against the path, one added since included, and refused if they share a device, a filesystem or free space, free space being shared within one filesystem, one pool or one thinly provisioned volume group | MUST | RFC 1 §3; RFC 13 §2.2 | T20.1 |
| R25 | A refused or unset `salvage.path` does not stop the node: each export fails as below | MUST | RFC 1 §3; RFC 13 §2.2, Appendix B (`salvage.path`) | T20.1, T20.3 |
| R26 | The export holds every held extent of the tag, read through a handle of the tag attached for the purpose | MUST | RFC 1 §3 | T20.2 |
| R27 | Per tag, the extents keyed by `FileID` and offset, each with its content version, in a directory of mode 0700 owned by the service | MUST | RFC 1 §3 | T20.2 |
| R28 | Never plaintext for a tag whose share encrypts or whose transforms the node cannot establish: sealed with a fresh salvage data key, one per export, under the AEAD that seals blocks, wrapped under the installation's current master key, the wrapped key written beside the export | MUST, MUST NOT | RFC 1 §3; RFC 5 Appendix B.2 (`salvage-key`) | T20.2 |
| R29 | An export that cannot get the master key fails, never falling back to plaintext | MUST NOT | RFC 1 §3 | T20.2, T20.3 |
| R30 | A failed export (no path, a refused one, a write error, no space, no master key, a held range that does not read) raises `stranded_export_failed` on the node naming the tag, is retried at every start and again while serving, and clears when the tag's export succeeds | MUST | RFC 1 §3; RFC 8 §11.1; RFC 25 §3.9 | T20.3 |
| R31 | §11.1 `stranded_export_failed`: with `salvage.path` on a directory whose permissions refuse the process's writes, the condition names the tag and service continues; made writable while serving, the export succeeds on its retry and the condition clears with no restart | test row | RFC 8 §15.2 | T20.3 |
| R32 | RFC 1's "§3 stranded tag salvaged after serving", its single-node legs without an import: the tag stranded and reported before serving, serving not waiting for the export, the export complete and sealed with a different key each time, failing without the master key, and an unset path, a misplaced path and a full device each a failed export that holds `Forget` back and completes once fixed; and RFC 13's "§2.2 scratch paths", its salvage leg: `salvage.path` refused at start the way a misplaced spill path is, the node serving, and the export a failed one reported as a condition | test row | RFC 1 §3; RFC 13 §9 | T20.1, T20.3 |

**Destroyed material**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R33 | The engine evaluates `material_destroyed` per namespace, naming the material ID: raised while a census entry or a journal-held chunk depends on destroyed material, or while that is not yet known; material nothing depends on raises nothing; it clears once nothing depends on it | MUST | RFC 25 §3.9; RFC 5 Appendix B.4; RFC 8 §10.4 | T20.8 |

## 4. Decisions this epic takes

- **D1, the share's direction conditions are its store's, inherited; the engine raises none per
  direction.** RFC 8 §11.1 has the share report the two directions apart, and RFC 25 §3.3 makes a
  store's condition apply to every share on it "with no second condition raised". So the syncer's
  `store_put_unhealthy` and `store_get_unhealthy` are the share's direction conditions, inherited
  through `Share.Store` by the node (the integration epic), and the engine's part is the cause it
  carries into `offload_stalled` (D2). A share-scoped copy of the store's state was rejected: it is
  the second condition RFC 25 forbids, and at 300 shares on a store it pages 300 times. No marker.
  Prior art: Kubernetes conditions on a node, which pods read without copying (from memory).
- **D2, `offload_stalled` stands while a share's dirty bytes have seen no byte offloaded for 5
  minutes.** RFC 8 §11.1's `health` is `offloadHealth` in `policy.go` (the name `health` is the
  first part's `pkg/health` import in package `engine`). Per binding it keeps the start of the
  current run without progress: the first age tick that finds the share holding dirty bytes with
  none offloaded since the run's last end. Progress is the binding's `offload.Stats.OffloadedBytes`
  (D11) risen since the previous tick, never a pass outcome: a skipped pass, a file placed in no
  pass, a wholly removed pass and a held plan all answer `Done` having offloaded nothing (epic 16's
  D2, D3 and T16.3; the RFC 2 plan's "A held plan's outcome"). A tick that finds nothing dirty ends
  the run too. So passes failing on a commit conflict, passes skipped for a put-unhealthy store,
  and passes never dispatched (a wedged scheduler, a full syncer queue) all start a run. A file
  backed off as failing (D3) is left out of the run's dirty bytes once the share has offloaded a
  byte since the file's first counted failure, the tick that first saw its count above zero: it is
  reported by its own condition, so a poison file whose batch-mates offload after it fails raises
  no `offload_stalled`, even after they drain and it is the share's last dirty file. A file no
  other file has offloaded past stays in, so a wedge where every pass fails still stands once every
  file is backed off (R5, R12). Its cause, read at `Stats`, is the flow's `Health(Put)` error, read
  at the age tick into the binding, while the store is put-unhealthy; otherwise the latest pass
  error `observe(outcome)` was given, or "no pass dispatched". So an outage and a metadata wedge
  raise one condition with different causes (R5). 5 minutes is RFC 8 §6.1.1's stall bound for the
  work queue; a `decision:` at the constant says it is fixed, not a setting, withdrawn if the
  offload-health row's journal fills before it at the reference profile. Prior art: RFC 25 §3.2's
  `offload_stalled` then `journal_full`, each raised by its own evidence.
- **D3, `file_offload_failing` is read from epic 15's `Failures`, while its file is dirty.** A file
  whose count reached O6's five, and which the binding's last age tick still found in `DirtyFiles`,
  is raised naming its `FileID`; it clears at its next `Done`, or once a removal, a release or an
  unbind takes it out of `DirtyFiles`. The `Warn` on backing off is logged where the count crosses
  five, once per crossing. The age tick also notes, per file, the tick that first saw its count
  above zero, dropped when the count returns to zero, for D2. One condition per file: RFC 25 §13's cap on FileIDs per condition is its
  own open question, for the node-status record. No marker. Prior art: none found.
- **D4, transitions are logged at the age tick.** Conditions are derived when read, so a raise or a
  clear (RFC 8 §14) is detected where the engine already looks at each binding on its clock:
  epic 14's age tick compares the binding's offload conditions with those it last logged, and logs
  each change once, at RFC 25 §3.4's level. No marker. Prior art: none found.
- **D5, the content wiring seals the export; the engine holds no salvage key (the user's decision
  on the configuration, 2026-11-26).** The engine never holds key material, so it does not call
  RFC 5's `WrapSalvageKey` itself, which returns the key. It declares:
  ```go
  // Salvage seals one salvage export (RFC 1 §3): a fresh salvage key per export, wrapped
  // under the installation's current master key and bound to export (RFC 5 Appendix B.2).
  type Salvage interface {
  	NewSeal(ctx context.Context, journal journal.JournalID, tag journal.ShareTag, export []byte) (Seal, error)
  }
  // Seal is one export's: Wrap is the wrapped key written beside it, Seal one record.
  type Seal interface {
  	Wrap() []byte
  	Seal(dst, aad, plain []byte) []byte
  }
  ```
  `internal/node/content` implements it in this epic, over RFC 5's `keys.SalvageWrapper` and the
  AEAD that seals blocks: it calls `WrapSalvageKey(ctx, export)`, seals with the key it returns, and
  drops the key with the `Seal`; the integration epic only passes it to the engine. `NewSeal`'s
  error is the provider's (no master key among them) and fails the export (R29). The wrapping
  configuration: a stranded tag has no share record (D8), so the RFC 5 plan's epic 6 §9 hands the
  choice here. The wiring wraps under the store configuration of the shares the journal serves that
  has a master key, the lowest configuration ID among them when several do. A journal that serves
  no share any more (its last share deleted, or every share re-imported under a new identity), or
  none of whose shares' configurations has a master key, takes the lowest-ID store configuration
  some namespace names that has one, so its stranded bytes can still be exported and forgotten; the
  wiring refuses only when no such configuration has a master key (D8). A store configuration no
  namespace names is not a candidate, since nothing lists the stores without a scan of every
  setting; and nothing records which journal serves a share, so every share counts as served by
  the journal. A configuration whose master key lives in a key service wraps through it, its
  `remote.kmip_client_key` unsealed for the one export (T20.3; T20.2 passed such a configuration
  over until then); any configuration's failure, a client key that does not unseal among them,
  fails the export, so a failed read never moves it under another configuration's key. RFC 5 epic
  6's D13 then reads "the configuration the content wiring names for the stranded tag's journal".
  This needs no new setting and keeps the export readable by whoever holds that journal's shares'
  key, or the installation's. Rejected: an installation-level salvage configuration named once in the bootstrap,
  explicit but a setting an operator must get right before any loss, which RFC 13 Appendix C would
  gain. Taking `journal` and `tag` keeps the choice in the wiring, so a later change rewrites one
  adapter, not the engine. A `decision:` marker at the wiring's choice.
  Prior art: a KMS envelope encryption client, which hands the caller an encryptor and never the
  data key (from memory).
- **D6, the salvage path check compares device, mount source and what shares free space, on each
  platform the journal supports.** At `Start`, before any export, the engine compares
  `salvage.path` with every `Deps.Devices` entry, through a pure function over each path's
  identity. On Linux: its `stat` device, its mount source in `/proc/self/mountinfo` (one btrfs
  filesystem, named by its UUID in `/sys/fs/btrfs` so every member device names it, or one ZFS
  pool as the dataset's prefix), and the set of leaf block devices its
  device-mapper device reaches through `/sys/block/*/slaves`, which a thin volume shares with every
  other volume of its thin pool, and an LV with every LV on its physical volumes. Two LVs on one
  physical volume but in no thin pool are refused too, which is stricter than RFC 13 §2.2 asks, and
  safe. On macOS: its `stat` device and its APFS container, the whole disk `diskN` of the mount
  source `diskNsM` that `statfs` reports, since every volume of a container shares its free space.
  On Windows: its volume serial and the disks `IOCTL_VOLUME_GET_VOLUME_DISK_EXTENTS` names, read
  through a handle to the path, which follows a junction to another volume; a path
  or journal on a Storage Spaces disk (bus type Spaces) is refused as unknown, since two thin spaces
  of one pool name different disks, which is stricter and safe. Any shared element refuses the path
  for this run, the refusal naming the journal and what it shares. RFC 28 Appendix A's platforms
  are Linux, macOS and Windows, so refusing every path elsewhere would leave a stranded tag on those
  two unexportable and never forgotten; like the journal, the engine does not build on any other
  platform, and a `decision:` says a platform joining that appendix adds its reader. The
  Storage Spaces refusal carries its own `decision:`, withdrawn if a Windows node must salvage onto
  one, and a file-backed virtual disk is refused with it, since its file may lie on a journal's
  volume. Refused as unknown too, each stricter than RFC 13 §2.2 and safe: on Linux, a mount on no
  block device and no known pool (overlay, tmpfs, a network or FUSE filesystem), so a container
  must mount a real volume for `salvage.path`; on macOS, a mount source that is no disk slice
  (a network, FUSE or autofs mount); and a leaf block device that is no disk (SCSI,
  SATA, NVMe, virtio, Xen, IDE or MMC), such as a loop device, a ZFS volume, or a network, Ceph or
  userspace block device, whose space may lie in a file or pool its slaves do not show; a dangling
  link, or any lookup error but a name not yet made, whose nearest existing ancestor is checked
  instead. `ponytail:` markers record the rest: the check is not yet shared with
  `backups.spill_path` and `events.path`; a macOS disk image reads as its own disk; a btrfs path
  under a hidden mount is matched by prefix; the check takes no context, so a hung network
  mount holds `Start`; and a disk name (an iSCSI LUN, an NVMe-oF namespace, a virtual machine's
  disk) is taken as its own disk, and a ZFS pool compared by name alone, though either may be thin
  on space a journal shares. A `salvage.path` holding a `..` element is refused, so a link
  followed by `..` cannot send the export elsewhere than the check looked. The check is the
  engine's because it holds the journal directories and is the export's only user; RFC 13 §2.2's node-level wording is met since
  the engine runs inside the node's start. Prior art: `lsblk`'s slave walk and `findmnt`'s source
  matching (from memory).
- **D7, the export is one file per tag, written whole and synced before `Forget`.** The file is
  `<salvage.path>/<journal ID hex>/tag-<tag>-<export ID hex>.salvage`, its directory mode 0700,
  written as `.tmp-<export ID hex>` and renamed once complete. It holds a header (a format version,
  the journal ID, the tag, the 16-byte export ID: the bytes the salvage key is bound to, then the
  wrap, after a 4-byte length), a sequence of records, and one end record. Each record is a kind
  byte (1), the `FileID` (16 bytes), the offset and length (8 bytes each, big-endian), the content
  version as the journal's opaque bytes after a 4-byte length, and the body after a 4-byte length,
  sealed with associated data
  `header ‖ FileID ‖ offset ‖ version ‖ index`, the index the record's place in the export from 0
  (8 bytes), so a record copied over or moved past another fails to open. The end record is a kind byte (2) and, after a 4-byte length, a body sealing the
  count of records before it (8 bytes) with associated data `header ‖ 2`, so a reader refuses a
  file with no end record, a count other than the records it read, or bytes after the end: a copy
  cut between records is never read as a whole export. The kind bytes and a record's length are
  not sealed: a reader refuses any other kind and an end record that does not open, and checks each
  record's length against its opened body. A record covers at most 1 MiB
  and one `Held` range of `ReadAt`, which is where the version comes from. A range of a listed
  extent that `ReadAt` reports `missing`, or a read error, fails the export, naming the file and the
  range: an export with a gap is not one of "every held extent" (RFC 1 §3), and the `Forget` after
  it would drop bytes a later read might still return, which may be the only copy. The next round
  lists `Extents` again, so a range the journal has since dropped as lost (its loss event records
  it) is no longer asked for, and one that reads again is exported; one that stays listed and never
  reads keeps the tag stranded and the condition raised. Each held extent has one version until RFC 12's holds retain older ones, which
  RFC 8 §2.5's "older versions included" then needs; a `decision:` at the format names both, and is
  withdrawn when RFC 26's recovery import defines the reader, which then owns the format. The file
  is synced, renamed, and its directory synced, and the directory is synced into its parent on
  every export, not only the one that made it, before `Forget` runs; a failed sync after the rename
  removes the renamed file. A failed attempt removes its `.tmp-` file, and the first round that
  finds the path accepted removes the `.tmp-` files a crash left in each open journal's directory; a
  journal that opens later is swept in its own first round. The file calls go
  through a small interface over `os`, so a pass-through recorder asserts the syncs reach the
  filesystem before `Forget` (CLAUDE.md "Outputs are not interactions"). Prior art: the
  write-to-temporary-then-rename of `git`'s object store and `rsync` (from memory).
- **D8, every export is sealed in this release.** RFC 1 §3 exports a tag in plaintext only when its
  share is known to use no transforms, but a stranded tag is by definition one no share record of
  the installation names, so nothing here can establish its share's transforms; only a recovery
  import records them (§1.2's RFC 26 row). So every export is sealed, and an installation with no
  master key fails every export and keeps its stranded tags until it has one. A `decision:` marker
  at the seal's call says so, withdrawn when RFC 26 records a stranded tag's chain identity.
  Prior art: none found.
- **D9, the alert bound rides `ShareSettings` (the user's decision, 2026-11-26).** RFC 8 §11.4 has the
  engine "raise an alert when it passes a configured bound", RFC 25 §3.9 registers
  `offload_age_exceeded` as RFC 8's condition, and RFC 25 §7 alerts on conditions, so the engine
  needs the bound, which epic 11 left to an alert rule. `ShareSettings` gains `OffloadAgeAlert
  time.Duration` (RFC 13 Appendix B's "oldest unoffloaded extent alert", share scope, live,
  proposed 1 h), validated by `validShare` as the other fields are, with the fixture and the
  wiring passing 1 h until the integration epic loads it. Adding a field to epic 11's frozen
  `ShareSettings` changes no existing one. Rejected: dropping the condition from the engine and
  letting the integration epic's alert rule read `engine_unoffloaded_oldest_seconds` against the
  bound, as epic 11 assumed, which leaves RFC 25 §3.9's row with no raiser and goes against RFC 25
  §7's "alert on conditions, not on raw metrics". No marker. Prior art: none found.
- **D10, `material_destroyed`'s dependence is asked of the content wiring, read fresh (the user's
  decision, 2026-11-26).** The candidates are the materials epic 18's set holds as destroyed (the
  notice in this incarnation, and the destroyed key records epic 19's reseed reads at start and at
  each attach). For each, the engine asks
  ```go
  // MaterialInUse is whether a census entry of id's namespace names id (RFC 25 §3.9,
  // RFC 5 §5.3), from a read begun after the call. An error leaves the answer unknown.
  MaterialInUse func(ctx context.Context, id keys.MaterialID) (bool, error)
  ```
  converting epic 18's (namespace, `entity.MaterialRef`) key to `keys.MaterialID` in one function.
  `internal/node/content` implements it in this epic over the namespace's `Census` view (epic 19);
  a cached census, such as RFC 5 epic 10's snapshot, may answer only if taken after the call, so a
  stale "not in use" cannot clear the condition. A held chunk's remote copy depends on the material
  only through a block whose record the census counts until it is pruned, and a ref keeps its
  block's record, so the census answer covers the journal-held case; a `decision:` at the evaluation
  says so, withdrawn if a block record can be pruned while a ref names it. The condition is raised
  from the moment a material joins the set, unknown, until an answer of false clears it: an error
  or a pending read keeps it raised (fail closed). A false answer is final, since no block commits
  under destroyed material (RFC 8 §10.4). A namespace whose destroyed key records the reseed has not
  yet read, at start or at the attach that binds it, raises it naming no material, cause "destroyed
  material not yet read", until the read completes. The condition's subject is the namespace
  (`ScopeNamespace`), carried in `Stats.Node.Conditions`, so `Stats` gains no field. Rejected: the
  engine declaring the `Census` view and walking it per candidate, which puts the walk in the engine
  rather than in the composer that holds both readers; and the engine reading RFC 5 epic 10's
  snapshot, which would have to exist before S4 though RFC 5 plans it after the integration epic,
  and whose 5-minute lag would let a stale answer clear the condition. Prior art: none found.
- **D11, the drain rate counts the bytes reported offloaded over 10 s.** The pipeline's report of a
  file's extents adds their bytes to `offload.Stats.OffloadedBytes`, a field epic 15's struct gains,
  and the binding keeps a ring of ten one-second buckets on `Clock.Elapsed`, filled at each report
  and read at `Stats`, with no goroutine. The rate is the ring's sum over 10 s; the summed rate is
  the shares'. Time to drain is dirty bytes over that rate, zero with nothing dirty, and the largest
  `time.Duration` with dirty bytes and no drain, which the node's adapter exports as `+Inf`; a
  `decision:` at that value. A quotient past that largest value saturates at it. The summed time
  to drain is the summed dirty bytes over the summed rate by the same rule, never a sum of the
  shares' times: shares drain side by side, and two stuck shares' largest durations added wrap
  negative. A drop in dirty bytes was rejected as the measure: a truncate or an
  overwrite moves it without offloading anything, which is also why epic 18's pacing ring, which
  samples that drop, is not reused. 10 s is RFC 8 §10.2.1's window. Prior art: Prometheus's `rate()`
  over a range (from memory).
- **D12, the oldest unoffloaded age per share is read at the age tick.** The journal's
  `OldestDirty` is per journal, so each share's figure is the oldest write time epic 14's age tick
  saw in the binding's `DirtyFiles`. A zero time, which a rebuild leaves for every file, reads as the
  journal's open time in this incarnation: an age that undercounts by the downtime, but grows from
  there, so a file still dirty one bound after the restart raises `offload_age_exceeded`, and a
  restart raises it for no share at once. The summed figure is the worst share's. A `ponytail:` at
  the figure: a share's age lags by up to one age tick, and after a restart counts from the open;
  upgrade to a per-tag `OldestDirty` in the journal's `Stats().Shares` when an alert on one share
  fires late or for another's backlog. Prior art: none found.
- **D13, `WaitOffloaded` polls the dirty files against the call's instant.** At the call it takes
  `t0 = Clock.Now()`, the clock the journal stamps write times with. It returns nil once, at an age
  tick of every journal, no served binding's `DirtyFiles` lists a file with an oldest write time at
  or before `t0`, no stranded tag holds bytes, and every recorded share's journal is attached. A
  partly offloaded file whose next dirty run predates `t0` still holds it. Removed and released
  bytes leave `DirtyFiles` (RFC 1 §3.7), so they count as offloaded; a stranded tag's bytes leave
  with its `Forget` after the export (T20.3), so salvage drains it; an unattached journal's bytes
  are on the node but unreachable, so they hold the wait, named "journal unattached". A write
  stamped at `t0` itself counts as before the call, so the wait never returns ahead of a byte
  written before it; the cost is liveness only. The journal keeps write times in one-second
  buckets that never stamp a write later than it happened (`dirtySpan`), so a write after the call
  into a file with a bucket opened within the second before it, or one made after the wall clock
  steps back, can hold the wait until offloaded; and on the test clock, which moves only when a
  test advances it, every write before the next advance is stamped `t0`. A test of a write after
  the call therefore advances the clock past one bucket first. The wait is a
  loop on `Clock.After` of the age tick, `ctx.Done()` and `Stop`, re-reading `DirtyFiles` each
  round, and registers nothing. At `ctx`'s end it returns an error that unwraps to `ctx.Err()`,
  naming the oldest file left, its share and its cause from D2's and D3's state ("behind" when
  none), or the stranded tag with `stranded_export_failed`, or the unattached journal. No version
  comparison is used: the journal's versions stay opaque outside `journalof.go`. No marker. Prior
  art: `sync(2)`, which waits for data dirty at the call, not data written after (from memory).
- **D14, one background loop exports and re-asks every 30 s.** After serving starts, one goroutine
  per engine, beside the first part's `retryUnsuitable`, runs each round: each journal's stranded
  tags in turn, then every destroyed material still unknown or errored (D10). A tag whose export
  fails raises `stranded_export_failed` and is tried again after a wait that starts at 30 s and
  doubles with each failure in a row, to 8 minutes. A tag one of the journal's `TagConflicts`
  names is refused, never exported or forgotten, since its export would miss the file recovery
  lists under the other tag (RFC 1 §3). One whose export is
  complete but whose `Forget` failed (`ErrHandleOpen`, the headroom refused, the journal read-only)
  is retried with `Forget` alone, the condition standing, its cause the `Forget` error. The
  condition is raised only while its tag is still in the journal's `Stats().Shares`. A tag stranded
  at a late attach, or again at a journal's reopen, joins the next round, and a reopen cancels a
  round on that journal mid-export. `Stop` cancels the loop and joins it before the journals close.
  A crash between an export and its `Forget` exports the tag again at the next start; a `ponytail:`
  says a second export is written rather than the first one found, upgraded to reuse a complete
  export of the same journal and tag if operators find duplicates confusing. Prior art: the first
  part's 30 s retried open.

## 5. Target tree

On `feat/storage-v2`.

```text
pkg/engine/
  deps.go                 T20.1 Deps.SalvagePath; T20.2 Salvage, Seal, Handle.Extents; T20.3 Deps.Salvage; T20.8 Deps.MaterialInUse
  types.go                T20.7 ShareSettings.OffloadAgeAlert
  share.go                T20.7 validShare refuses a non-positive OffloadAgeAlert (the first part's file)
  policy.go               T20.4 offloadHealth, RFC 8 §3.1's health (D2)
  salvage.go              T20.2 the export writer and its format (D7, D8); T20.3 the export rounds, Forget after, stranded_export_failed (D14)
  salvagepath.go          T20.1 the path check's comparison (D6), and the pure macOS and Windows parses with the Storage Spaces refusal
  salvagepath_linux.go    T20.1 stat, feeding the readers below
  salvagepath_sysfs.go    T20.1 the mountinfo and sysfs readers over an fs.FS, built on every platform so their test runs everywhere
  salvagepath_darwin.go   T20.1 stat and statfs
  salvagepath_windows.go  T20.1 the volume serial and its disks' answers
  background.go           T20.3 the 30 s loop (D14); T20.8 the material round
  health.go               T20.4 offload_stalled; T20.5 file_offload_failing, work_queue_stalled; T20.7 the drain figures and offload_age_exceeded; T20.8 ScopeNamespace, material_destroyed (the first part's file)
  drain.go                T20.6 WaitOffloaded (D13); T20.7 the drain ring and the share's age (D11, D12)
  material.go             T20.8 the dependence states over the destroyed set (epic 18's file)
  engine.go               T20.1 the check at Start; T20.3 the loop started after step 8 (the first part's file)
  removals_start.go       T20.3 strandUnclaimed's tags handed to the loop (the first part's file)
  queue.go                T20.4 the age tick feeds offloadHealth and reads Health(Put); T20.5 the transition logs (epic 14's file)
  pass.go                 T20.4 each pass outcome to observe (epic 16's file)
  offload/stats.go        T20.4 OffloadedBytes (epic 15's file)
  close.go                T20.3 Stop joins the loop
  enginetest/salvage.go   T20.3 SalvageTo and LeaveTag made real
  enginetest/fake.go      T20.2 FakeHandle.Extents
  enginetest/journal_test.go  T20.2 Extents agrees with the journal
  salvage_test.go, salvagepath_test.go, health_test.go, drain_test.go, material_test.go  T20.1 to T20.8 the unit tests
  testdata/salvagepath/   T20.1 recorded mountinfo and sysfs trees
  conformance/rfc8_health_test.go  T20.3, T20.4, T20.6 the rows green; T20.5 O2's condition legs
  export_test.go          T20.2 the filesystem recorder hook; T20.3 the export hold; T20.8 the reseed-read hold
internal/node/content/
  salvage.go              T20.2 Salvage over keys.SalvageWrapper and the block AEAD (D5)
  census.go               T20.8 MaterialInUse over the namespace's Census view (D10)
  salvage_test.go, census_test.go  T20.2, T20.8
test/engine/offload-known.yaml  T20.3, T20.4, T20.6 four entries removed
test/journal/trace.yaml   T20.3 "stranded tag salvaged after serving": its reason names the engine test
```

## 6. Subtasks

### T20.1 The salvage path check at start

**Subtask T20.1 estimate: 3.5 man-days.**

- **Track:** B. **Depends on:** S2.
- **Covers:** R24, R25, R32 (RFC 13's salvage leg).
- **Deliverables:** `Deps.SalvagePath string`, the bootstrap's `salvage.path`, which the integration
  epic passes, empty until then. In
  `salvagepath.go`, `checkSalvagePath(path string, journals []string, id func(string) (pathID,
  error)) error`, a pure comparison of each journal's `pathID` (device, the pool or filesystem
  sharing its free space, the leaf block devices or disks) against the path's, naming the journal it shares with and what it shares, beside the
  pure macOS and Windows parses. In `salvagepath_sysfs.go`, built on every platform, the Linux
  reader over an `fs.FS` rooted at `/`, so a test hands it a recorded tree, fed by
  `salvagepath_linux.go`'s stat; in `salvagepath_darwin.go` and `salvagepath_windows.go`, D6's
  thin calls into the OS feeding those parses. No `salvagepath_other.go`: like the journal, the engine
  does not build on any other platform, so a `decision:` in `salvagepath.go` says a platform
  joining RFC 28 Appendix A adds its reader. `Start` runs the check once,
  over `Deps.Devices` before its start steps, so before serving; a refused path is logged at `Warn` and an unset
  one only at `Debug`, so a node with offload off starts as before, and either is kept on the
  engine as the export's failure for T20.3, and `Start` goes on. Consumed by T20.3.
- **Acceptance criteria:**
  - A path sharing a device, a btrfs device, a ZFS pool or a thin pool with a journal is refused,
    naming that journal; a path on its own device with no shared leaf is not.
  - A journal added to `Deps.Devices` on the path's filesystem is refused at the next start, so the
    check runs in both directions.
  - On macOS a path on another volume of a journal's APFS container is refused; on Windows a path
    on a journal's volume or disk, or on a Storage Spaces disk, is refused; a path on its own volume
    and disk is not.
  - An unset path is refused as unset and logged nothing above `Debug`, and neither case fails `Start`.
- **Tests:** at `checkSalvagePath`, table-driven over hand-built `pathID` values, one row per shared
  element and one with nothing shared (catches a comparison that misses one, R24); the Linux reader
  over recorded `mountinfo` and `/sys/block` trees in `testdata/` for two btrfs subvolumes, two ZFS
  datasets of one pool, two thin volumes of one pool and two LVs on separate disks (catches a reader
  that misses a pool or a thin volume's leaves); the reader over the test's working directory
  and a salvage path not yet made beneath it, so one device (catches a reader that returns a
  per-path ID); the working directory rather than `t.TempDir()`, which may lie on tmpfs, overlay
  or a loop device the check refuses as unknown, a refusal that fails the row with `CI` set and
  skips it without; on Linux in
  `unit` and on Windows in `unit/windows` (no suite runs Go tests on macOS yet); the macOS and
  Windows parses, pure and run on every platform, over recorded mount sources for two volumes of
  one container and of two (catches a reader that compares volumes only) and over recorded disk
  extents and bus types (catches a Spaces disk accepted); at `Start`
  over the unit fixture, the journal in `t.TempDir()` and the path beneath the working directory
  (in the journal's directory on Windows, whose working directory may lie on another volume):
  `Start` returns nil, the shares serve, and the kept refusal names the journal, whether the two
  share a device or the journal's cannot be checked; without `CI`, a host where the two lie on
  separate disks or the working directory cannot be checked skips (catches a refusal that stops
  the node, R25, R32). No
  test double.
- **Rules:** rule 8, the recorded trees; rule 9, D6's `decision:` markers.

### T20.2 The export writer and its seal

**Subtask T20.2 estimate: 3.5 man-days.**

- **Track:** B. **Depends on:** S2. S5's salvage-key wrap.
- **Covers:** R26, R27, R28, R29.
- **Deliverables:** `Salvage` and `Seal` (D5), with no `Deps.Salvage` yet: it joins `Deps` with the
  writer's first caller, T20.3 (rule 12), so a node runs no salvage after this subtask;
  in `internal/node/content/salvage.go`, its implementation over `keys.SalvageWrapper` and the
  block AEAD, built by `NewSalvage` over any wrapper and by `(*Keys).Salvage` over D5's choice, with
  D5's `decision:` on the configuration. `Handle.Extents(id journal.FileID)
  ([]journal.Extent, error)`, as `*journal.Handle` has it, and `FakeHandle.Extents` with an "agrees
  with the journal" test. In `salvage.go`, `salvager.export(ctx, j Journal, id journal.JournalID,
  floor journal.Version, tag journal.ShareTag, dir string) error`: attaches a handle of the tag through `Journal.Share(tag, 0, floor)`, with no
  limit (the handle writes nothing) and the journal's floor, walks `Files` and `Extents`, reads each
  extent through `ReadAt` into one reused 1 MiB buffer, cuts records at `Held` boundaries, seals each
  through a `Seal` from `NewSeal`, and writes D7's file through the small filesystem interface,
  closing the handle before it returns. RFC 1 §3's `ponytail:` (every held extent) and D7's and D8's
  `decision:` markers. In the test package, a reader of the format that unwraps the header's wrap
  with the master key and RFC 5 epic 6's D12 associated data, as an operator's tool would, keeping
  nothing from the seal. Consumed by T20.3 and the integration epic.
- **Acceptance criteria:**
  - An exported tag holds every held extent of the tag, byte for byte after unsealing, each record
    with its `FileID`, offset and version; nothing of another tag.
  - The file ends in its sealed record count, and each record is sealed to its place (D7): a copy
    cut between records, missing a record, with a record copied over or moved past another, with
    its end record altered or with bytes after it fails the reader.
  - No plaintext byte of the tag appears in the file; the wrap unwraps with the master key; two
    exports of one tag use different keys.
  - A `NewSeal` refused for a missing master key writes nothing and leaves no `.tmp-` file.
  - The export's directory mode is 0700; a held range `ReadAt` reports missing, or fails to read,
    fails the export naming the file and the range, and leaves no `.tmp-` file.
- **Tests:** over the unit fixture's in-memory journal with three files under the stranded tag and
  one under a served tag, a 3 MiB extent among them and two versions inside one 1 MiB piece: the
  reader's output against the written bytes and versions (catches a dropped or truncated extent, a
  record split losing bytes, or a version taken from the wrong range, R26, R27); a scan of the file
  for each extent's plaintext (catches an unsealed record, R28); a garbage wrap fails the reader
  (catches a wrap nobody checks, R28); two exports' keys differ (R28); the provider with no master
  key loaded, the directory empty after (catches a plaintext fallback or a partial export, R29); a
  body moved to another record's offset fails to unseal (catches associated data that omits the
  offset, D7); a missing range from a `Seam.SetFault` rule on the file's segment (kind 3): the
  export fails naming it and the directory is empty, and with the rule lifted the next export holds
  the range (catches a gap exported as complete, R26); an allocation check that one export stays under 2 MiB at a 64 MiB extent
  (catches an extent read whole). In `content`, the adapter's key never reachable from the `Seal`
  after `NewSeal` returns, read through `export_test.go`. Doubles: the seam's fault rule; the
  provider is RFC 5's own, through `keystest`.
- **Rules:** rule 7: `Salvage` is engine-declared, its implementation in the composer; rule 9: the
  markers named.

### T20.3 The salvage rounds and `stranded_export_failed`

**Subtask T20.3 estimate: 3.5 man-days.**

- **Track:** B. **Depends on:** T20.1, T20.2.
- **Covers:** R7, R8, R22, R23, R25, R29, R30, R31, R32.
- **Deliverables:** `Deps.Salvage Salvage`. In `background.go`, the loop (D14), started after start
  step 8; in
  `salvage.go`, its export round, fed by `strandUnclaimed`'s tags at start, at a late attach and at
  a reopen: the stale `.tmp-` sweep, `salvager.export`, the syncs and renames, then `Forget`; on failure
  the tag's `stranded_export_failed` (node scope, naming the journal and the tag, its cause the
  failure, or T20.1's kept refusal), derived only while the tag holds a record. RFC 1 §3's "salvage
  runs after serving" `decision:` at the round, and D14's `ponytail:`. `Stop` cancels and joins the
  loop. `enginetest`'s `SalvageTo(dir)` made real, and `LeaveTag(tag, n)`, n bytes written on the
  real journal under a tag no share record names, which refuses with `fixture: the stranded-tag
  writer is not built` until then, both in `enginetest/salvage.go`; the entry of `TestRFC8B_StrandedExportFailed`
  removed. `test/journal/trace.yaml`'s row keeps its `owner:`, its `reason:` naming
  `TestRFC8A_StrandedTagSalvagedAfterServing` in `engine-offload` for the single-node legs and
  RFC 26 for the import's, since the journal's trace test reads its own conformance package only.
  In `internal/node/content`, the salvage wrapper unseals `remote.kmip_client_key` through the
  node's secret provider and passes it to the provider's config, so a store whose master key lives
  in a key service wraps salvage keys, and the key-service `decision:` at `salvageWrapper`, with
  `errKeyServiceOnly`, is withdrawn (D5). Only the content wiring reads the client key: unsealed
  per export, held no longer than that export's provider, never cached, and never reaching the
  engine, a log line, `Stats` or the condition's text, which names the tag only.
  Consumed by T20.6, epic 19's "§2.5 metadata reconcile" (whichever lands second removes its
  entry), and the integration epic.
- **Acceptance criteria:**
  - `Start` returns and the shares serve before any export of a stranded tag begins.
  - `Forget` of a tag is never called before its export file, its directory and any directory the
    export created are synced.
  - An unset or refused path, a write error, a full device, a missing master key and a held range
    that does not read each raise
    `stranded_export_failed` naming the tag, never fail a request, and are retried; the tag's held
    bytes stay in `Stats().Shares` until the export succeeds.
  - Fixed while serving, the tag's next try, at most 8 minutes later, exports, forgets, and the
    condition is gone at the next `Stats` with no restart; a `Forget` refused after a complete export is retried alone.
  - An installation whose only master key lives in a key service exports, its salvage key wrapped
    under that key; a client key the secret provider refuses to unseal fails the export, never
    moving it to another store.
- **Tests:**
  - `TestRFC8B_StrandedExportFailed` green: `salvage.path` a directory made mode 0500, then 0700
    while serving, the retry driven by advancing the test clock 30 s (R31). Root ignores the mode,
    and the development container runs as root, so under root the refusal comes instead from the
    fault wrapper around the filesystem interface answering `EACCES` (kind 3) and lifted at the same
    point: the test never skips.
  - `TestRFC8A_StrandedTagSalvagedAfterServing` in `engine-offload` (epic 12's D9), RFC 1's row without the import: the tag stranded and reported before serving, a read on a served share answered while
    the export is held by a per-instance hook (catches an export before serving, R22); the
    pass-through recorder showing every sync before the journal's `Forget` is reached (catches a
    `Forget` before the export is durable, R23); an unset path, T20.1's refused path, the export's
    device full (a fault wrapper around the filesystem interface returning `ENOSPC`, kind 3) and no
    master key, each a raised condition, the tag's bytes still held, `Forget` not called, and each
    completing once fixed (R25, R29, R30, R32); a held range that reports missing through the
    seam's fault rule, the same, `Forget` not called while it stands (catches a tag forgotten with
    a gap, R23).
  - A `Forget` refused once by a fault wrapper around the journal (kind 3): one export written,
    `Forget` retried alone at the tag's next try.
  - Over the first part's real journal on a real directory: a crash after the rename and before
    `Forget`, then a restart, strands and exports the tag again and forgets it, and a `.tmp-` file
    left by a crash is gone after the first round (catches a tag lost or forgotten unexported across
    a restart, R23).
  - `prof.Watch` around `Stop` (catches the loop or a tag's handle left behind).
  - At the integration tier, against the KMIP server the key provider's integration tests use: a
    share's store whose master key is in the key service wraps the salvage key, which the service
    unwraps (catches a client key left unsealed); a sealed client key of the wrong owner fails the
    export (catches a fall-through to another store).
  Doubles: kind 3 around the filesystem interface and the journal; the recorder passes every call
  through.
- **Rules:** rule 4, the leak check; rule 6, the entry removed and the trace row's reason; rule 9,
  the markers named.

### T20.4 `offloadHealth` and `offload_stalled`

**Subtask T20.4 estimate: 3 man-days.**

- **Track:** A. **Depends on:** S2, epic 16 (T16.3, T16.4), epic 15 (its D11, D14).
- **Covers:** R1, R2, R3, R4, R5, R7, R8, R9, R11, R12.
- **Deliverables:** `offload.Stats.OffloadedBytes`, added at each report (D11). In `policy.go`,
  RFC 8 §3.1's `health` as `offloadHealth`: per binding, `observe(outcome)` taking a pass outcome
  (`Done`, `Retry` with its error, `Throttled`, a skip) for the cause only, `tick(dirty bool,
  offloaded uint64, put error)` at the age tick, and `of(share) shareHealth`, the run's start and
  its cause (D2), under its own mutex, taken last and held across no call. Epic 14's age tick reads
  the binding flow's `Health(Put)` and the binding's `OffloadedBytes`, computes the dirty bytes
  outside the files D2 leaves out (with each file's first-failure tick, D3), and calls `tick`; epic 16's pass result calls `observe`; `Stats`
  derives `offload_stalled` per share from `of`, at D2's constant and `decision:`. No condition here
  gates a pass or an eviction. The entries of `TestRFC8B_HealthPerDirection` and
  `TestRFC8B_OffloadHealth` removed. Consumed by T20.5, T20.6 and the integration epic.
- **Acceptance criteria:**
  - A share whose passes all return `Retry` on commit conflicts with the store put-healthy reports
    `offload_stalled` 5 minutes after the first tick that saw it dirty, its cause the conflict, and
    still does once every file is backed off as failing; one pass that offloads a byte clears it
    at the next tick, while passes answering `Done` with nothing offloaded (skipped, held back,
    wholly removed) leave it standing.
  - A share on a put-unhealthy store with dirty bytes reports it after 5 minutes, its cause the
    flow's `Health(Put)` error; a get-unhealthy store raises nothing from the engine.
  - A share whose passes are never dispatched reports it after 5 minutes, cause "no pass
    dispatched"; a share with no dirty bytes never reports it.
- **Tests:**
  - At `offloadHealth`, table-driven over tick and outcome sequences on the test clock (kind 1): the
    5-minute edge a nanosecond short and past, a risen `offloaded` ending the run, a `Done` with
    `offloaded` unchanged not ending it, a run with ticks and no outcome, the dirty bytes gone
    (catches a run ended by an outcome that offloaded nothing, not started without outcomes, or
    kept with nothing dirty, R5, R7).
  - `TestRFC8B_HealthPerDirection` green over a `Fail` rule on the fixture's `Remote()` failing every put while
    gets succeed: passes stop, a **Remote** read succeeds, and the share's conditions are one
    `offload_stalled` whose cause is the put error, none naming reads; the drift rule as a `Recheck`
    would raise it, the same with the drift's cause, then cleared (R3, R4, R11).
  - `TestRFC8B_OffloadHealth` green: a writer at 64 KiB/s over a journal of 64 MiB, which fills it
    in about 17 minutes on the test clock, against D2's 5 minutes plus one age tick (at 1 MiB/s it
    would fill in about a minute, before any stall could stand), every offload commit conflicting
    through the fixture's `kv.KV` fault wrapper (kind 3), the store healthy; `offload_stalled`
    raised with the conflict as its cause before `journal_full`, and still raised after every file
    is backed off, and `engine_offload_passes_total` still rising while it stands (catches a
    condition that gates the passes, or one the backed-off files clear, R5, R9, R12).
  - RFC 3's syncer's probe count, read from its `Stats`, unchanged across 10³ `Stats` reads of the
    engine (catches a probe from health, R2).
  R1's "never folded, never calls another" is a review rule (rule 10); `offloadHealth` calls no
  other policy function and none calls it.
- **Rules:** rule 3, the condition by its name and scope; rule 9, D2's `decision:`.

### T20.5 `file_offload_failing`, `work_queue_stalled`, the logs and O2's conditions

**Subtask T20.5 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** T20.4, epic 15 (its D11), epic 13 (T13.4). S5's syncer
  `health.Source`.
- **Covers:** R6, R7, R8, R10, R13, R21.
- **Deliverables:** `file_offload_failing` per file from the binding's `Failures` at O6's five,
  while the last age tick found the file in `DirtyFiles` (D3), derived at `Stats`; the log line where
  a count crosses five; at each age tick, each binding's offload conditions compared with those
  last logged and every change logged once at RFC 25 §3.4's level (D4). `work_queue_stalled` per journal for
  every source and shard whose `JournalStats.Work` entry has `Stalled`, naming both. Epic 16's "O2
  long outage" check gains its condition legs. Consumed by T20.6 and the integration epic.
- **Acceptance criteria:**
  - A poison file among 10³ others reports `file_offload_failing` naming its `FileID`, and the share
    no `offload_stalled`, through O6's 10 simulated minutes, after the others have drained and it
    is the share's only dirty file (D2); the condition clears at its next `Done`, or when the file
    is removed.
  - Through 24 simulated hours of outage with 10⁴ dirty files: no `file_offload_failing`, one
    `store_put_unhealthy` from the syncer, `offload_stalled` with the put cause; all gone within one
    age tick of the store reporting healthy and the next `Done`.
  - `offload_stalled` logs its raise once at RFC 25 §3.4's level and its clear once at `Info`; so does a file backed off.
  - A stuck run of one shard raises `work_queue_stalled` for that source and shard only, and it
    clears when the run returns.
- **Tests:** epic 16's O2 test extended with the condition legs, the syncer's condition read from
  RFC 3's `health.Source` in `internal/node/content`, built in the test (R13); RFC 8 §6.3's O6
  poison file, its condition read at `Stats`, the share's `offload_stalled` absent at every tick
  through the 10 minutes (catches a stall raised once the others drain, D2), then the file deleted and the condition gone at the
  next tick (catches a poison file raising the share's stall, a count read from the wrong binding,
  or a condition outliving its file, R6, R7); the logs captured through the fixture's `slog`
  handler writing to a buffer, one line per transition across repeated `Stats` reads (catches a log
  per read, R10); epic 14's `TestRFC8B_AStuckRun` gains the assertion that the journal's conditions
  name the source and the shard, and clear (catches a condition for the wrong tenant, or latched,
  R21). R21's second clause, due entries undispatched for 5 minutes, is the scheduler's own
  `Stalled`, held by epic 13's T13.4 test; the engine only copies it. No test double beyond the
  fault wrapper around the remote store.
- **Rules:** rule 3, the logs RFC 8 §14 names and the conditions' scopes.

### T20.6 `WaitOffloaded`

**Subtask T20.6 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** T20.3, T20.5, epic 14 (the age tick).
- **Covers:** R18, R19, R20.
- **Deliverables:** in `drain.go`, `WaitOffloaded` filled (D13): `t0`, the loop on the age tick,
  `ctx.Done()` and `Stop`, the condition over every served binding's `DirtyFiles`, the stranded
  tags and the unattached journals, and the error at `ctx`'s end naming the blocker and its cause
  from T20.4's and T20.5's state. The entry of `TestRFC8B_DrainNamesItsBlocker` removed. Consumed by
  epic 22's benchmarks.
- **Acceptance criteria:**
  - With every served file offloaded, removed or released, no stranded tag and every journal
    attached, the call returns nil at the next tick.
  - Bytes written after the call do not hold it; a file with two dirty runs written before the call,
    only the first offloaded, still does.
  - At its deadline it returns an error that `errors.Is` `ctx.Err()` and names the oldest file left
    and `file_offload_failing`, a put-unhealthy store, or "behind"; a stranded tag and
    `stranded_export_failed`; or an unattached journal.
- **Tests:** `TestRFC8B_DrainNamesItsBlocker` green: one file whose offered reader fails every read
  through the journal seam's fault rule (kind 3), another truncated mid-drain, the clock advanced
  past the deadline; the error names the failing file and `file_offload_failing` and not the
  truncated one (R20). At `WaitOffloaded` over the unit fixture: a file written after the call
  while older ones drain, the call returning once the older are offloaded (catches a wait on every
  dirty byte, R18), the clock advanced past one second between the call and that write, since
  the held test clock stamps every write before the advance `t0` (D13); a write at `t0` itself
  holding the wait (catches a tie read as after the call); a file with two pre-call runs and a pass held after the first (catches a file
  counted done by its moved oldest time, R18); a file whose last plan was held back returns `Done`
  with Dirty extents (the RFC 2 plan's ledger row "A held plan's outcome"), and a `WaitOffloaded`
  called after the write keeps waiting on the held tail: it returns once the clock passes the
  maximum age and the tail is offloaded, and with the clock held, it names that file at its
  deadline (catches a drain judged by the `Done` result, R18); a file truncated to zero during the wait (catches a
  removal not counted as offloaded, R18); the store put-unhealthy at the deadline, the error naming
  it (R19); a stranded tag holding the wait until T20.3 forgets it; a journal held unsuitable at
  start holding the wait and named (catches dirty bytes on an unattached journal reported drained,
  R18); `prof.Watch` after a cancelled wait.
- **Rules:** rule 4, the leak check; rule 6, the entry removed.

### T20.7 The drain figures and `offload_age_exceeded`

**Subtask T20.7 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T20.4, epic 14 (the age tick), epic 15 (its D14).
- **Covers:** R7, R8, R14, R15, R16, R17.
- **Deliverables:** in `drain.go`, the per-binding ring over T20.4's `OffloadedBytes` (D11) and the per-share oldest age (D12) with their markers; in `health.go`,
  epic 11's `DirtyBytes`, `DrainBytesPerSecond`, `DrainTime` and `OldestUnoffloaded` filled per
  share and in `Stats` as the sum, or the worst for the age. `ShareSettings.OffloadAgeAlert` (D9)
  with `validShare`'s refusal and the fixture's and the wiring's 1 h; `offload_age_exceeded` per
  share derived at `Stats`. Consumed by the integration epic, which exports the gauges under RFC 25
  §2.5's worst-n rule.
- **Acceptance criteria:**
  - Dirty bytes per share match the journal's `Stats().Shares` and sum to the journal's.
  - At a steady offload of 4 MiB/s on the test clock the rate reads 4 MiB/s within one bucket, and
    falls to zero 10 s after offload stops; time to drain is dirty bytes over it, the largest
    duration with no drain; the summed time is the summed dirty bytes over the summed rate, the
    largest duration with two shares stuck.
  - A share's oldest age is the age of its oldest dirty write, or after a restart the time since
    the journal's open; `offload_age_exceeded` stands while it is past `OffloadAgeAlert` and clears
    once the extent is offloaded.
  - A `Bind` with `OffloadAgeAlert` zero is refused naming the share and the key.
- **Tests:** at the ring, table-driven: reports across bucket edges, a gap longer than the window,
  a report at the window's last nanosecond (catches an off-by-one bucket or a stale bucket kept,
  R14); at `Stats` over the unit fixture with two shares on one journal, one draining and one
  stuck: per-share rates and ages apart, the sum and the worst right (catches one share's figure
  reported for another, R14, R15, R17); two shares both stuck, the summed time to drain the largest
  duration and never negative (catches durations summed and wrapped, D11); a truncate dropping dirty bytes leaving the rate unchanged
  (catches a rate taken from dirty bytes falling, D11); `offload_age_exceeded` across its bound on
  the test clock (R16); a restart over the first part's real journal with a stuck file: no share
  raised at the open, the stuck one raised one bound later (catches a zero or a pre-restart age,
  D12); the share-settings refusal in `share_test.go`'s table. No test double.
- **Rules:** rule 3, the four series' fields; rule 9, D11's `decision:` and D12's `ponytail:`.

### T20.8 `material_destroyed`

**Subtask T20.8 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T20.3, T20.4, epic 18 (T18.4), epic 19 (the reseed's key-record
  read and the `Census` view).
- **Covers:** R7, R8, R33.
- **Deliverables:** `Deps.MaterialInUse` (D10), refused nil by `New`, and its implementation in
  `internal/node/content/census.go` over the namespace's `Census` view, read fresh at each call;
  in `material.go`, each candidate's state (unknown, in use, clear), asked on joining epic 18's set
  and at each round of T20.3's loop while not clear, and the "not yet read" state per namespace
  until the reseed's read for its start or attach completes; `ScopeNamespace` beside the first
  part's scope aliases; `material_destroyed` derived per namespace and material into
  `Stats.Node.Conditions`. D10's `decision:`. Consumed by the integration epic, which adapts it with
  `data_loss` severity.
- **Acceptance criteria:**
  - A destroyed data key whose blocks the census lists raises `material_destroyed` naming the
    namespace and the key's ID.
  - A destroyed key a held, unmarked chunk depends on stays raised while that chunk's block is
    recorded.
  - Until the reseed's read completes, at start and for a namespace bound later, and while
    `MaterialInUse` fails, the condition stands.
  - A destroyed key whose census was empty raises nothing once answered.
- **Tests:** at `Stats` over the unit fixture with `keystest`'s provider, the content wiring's
  `MaterialInUse` and `kvstore` on the in-memory `kv.KV`, one test per case: the census case
  (catches a condition that ignores the census, R33); the journal-held case, a chunk unmarked by
  epic 18 (catches a clear while a held chunk depends); the reseed's read held by a per-instance
  hook, at start and at a later `Bind`, the namespace's "not yet read" condition standing (catches
  a fail-open start or attach); a fault wrapper around the `Census` view failing (kind 3), the
  condition standing across rounds (catches an error read as "not in use"); the empty census, clear
  after one round driven by the test clock (catches a latched condition, R7). In `content`, a block
  committed after a first read answers in use at the next call (catches an answer from a read
  older than the call). `prof.Watch` around `Stop`.
- **Rules:** rule 4, the leak check; rule 7: `keys.MaterialID` is the contract's, the census read in
  the composer; rule 9: D10's `decision:`.

## 7. Order of work

```mermaid
flowchart TD
  S2(["S2 red rows in CI"]):::sync --> T20_1["T20.1 salvage path check"]
  S2 --> T20_2["T20.2 export writer"]
  S5(["S5 salvage-key wrap, syncer health source"]):::sync --> T20_2
  T20_1 & T20_2 --> T20_3["T20.3 salvage rounds"]
  T20_3 --> C1(["after T20.3: salvage complete; epic 19's reconcile row can close"]):::sync
  X16(["epic 16: pass outcomes, flows"]):::sync --> T20_4["T20.4 offloadHealth, offload_stalled"]
  S2 --> T20_4
  X13(["epics 13, 15: Stalled, Failures"]):::sync --> T20_5
  S5 --> T20_5
  T20_4 --> T20_5["T20.5 file_offload_failing, work_queue_stalled, logs, O2"]
  X14(["epics 14, 15: age tick, offload.Stats"]):::sync --> T20_6 & T20_7
  T20_3 & T20_5 --> T20_6["T20.6 WaitOffloaded"]
  T20_4 --> T20_7["T20.7 drain figures, age"]
  X18(["epics 18, 19: destroyed set, census"]):::sync --> T20_8
  T20_3 & T20_4 --> T20_8["T20.8 material_destroyed"]
  T20_6 & T20_7 & T20_8 --> C2(["after T20.8: epic 20's share of S4"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T20.1 to T20.3 need neither passes nor epic 16. T20.1 can start at once, T20.2 once S5's
salvage-key wrap lands, and T20.3 after both. T20.3 lands before track A reaches the reconcile row of
epic 19's T19.11. T20.6 to T20.8 can run in any order once their inputs land.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T20.1, T20.2, T20.3 | 10.5 | S5 (the salvage-key wrap) | the salvage export end to end, from the path check to `Forget`, with its two rows |
| 2 | T20.4, T20.5 | 5.5 | epic 16 | offload health and the scheduler's condition, with three rows; can be open beside PR 1 |
| 3 | T20.6, T20.7 | 5.5 | PR 1, PR 2 | the drain figures and the wait that reads them, with one row |
| 4 | T20.8 | 3 | PR 1, PR 2, epics 18 and 19 | `material_destroyed`, the one fail-closed evaluation |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

**For other plans:**

- **RFC 5 epic 10 (#5997)**: under D10, its T10.1 snapshot sums away the material, so it cannot
  answer `MaterialInUse` as it stands; the wiring reads the view fresh for each destroyed material,
  which is rare. If T10.1 kept per-material entries and a taken-at time, the two could share one
  walk.
- **RFC 5 epic 6 (#5976)**: `WrapSalvageKey`'s caller is the content wiring's `Salvage` (D5), which
  also needs RFC 5's block AEAD over a raw key, exported by `pkg/transform/encrypt` for the wiring.
  Its §9 point on the configuration is answered by D5 here, as the user decided on 2026-11-26.
- **RFC 1 §3 and RFC 5 Appendix B.2**: with D8, an installation with no master key can never
  salvage a stranded tag, so the tag's bytes stay held; RFC 1's author may want the plaintext case
  for "no namespace of the installation encrypts" too.
- **RFC 8 §10.4** says "the provider's `material_destroyed`"; RFC 25 §3.9, as the RFC 5 plan
  amends it, has the engine evaluate it. §10.4's wording should follow when next revised.
- **RFC 1 §3**: a held range that is listed by `Extents` and never reads fails every export (D7),
  so its tag stays stranded with `stranded_export_failed` raised; RFC 1 names no way out short of
  the journal dropping the range as lost. RFC 1's author may want an operator's acknowledgement
  here, as RFC 28 §3.3 has for a range that never reads at open.
- **RFC 8 §2.5 step 5** says a salvage export holds older versions; until RFC 12's holds, a held
  extent has only one (D7).
- **Epic 15 and epic 16**: `offload.Stats` gains `OffloadedBytes` (D11), and epic 14's age tick
  reads the binding flow's `Health(Put)` beside epic 16's `Healthy(Put)` (D2); both are additive.
- **Without GC** (RFC 9 deferred), no block record is pruned, so a destroyed material that ever
  sealed a block keeps `material_destroyed` raised for good, as RFC 25 §3.9 counts every census
  entry; that is fail closed, and clears once GC prunes.

**Estimate.** 24.5 man-days in 8 subtasks against the plan's 20 in 7. Added: the salvage path check's
Linux readers with the thin-pool walk, and its macOS and Windows readers (T20.1), the export's
durability legs and the key-service salvage wrap (T20.3), the content wiring's two adapters (T20.2, T20.8) and `material_destroyed`'s fail-closed states. Saved by
review: one background loop for salvage and material, one export file instead of a directory, a
polled `WaitOffloaded`, and `work_queue_stalled` folded into T20.5. The least certain figures are
T20.3, the first export over the real journal's stranded handle, and T20.8, which depends on how
epic 19's reseed exposes its key-record read.
