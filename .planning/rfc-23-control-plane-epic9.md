# Epic 9: control plane v2 — the provisioning file

**Sources:** [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) §2.4 (the provisioning file,
whole), §2.2 (the file's path, a bootstrap fact), Appendix C (its key joins with its first reader),
§8 (the provisioning series) and §9's rows "§2.4 provisioning", "§2.4 all or nothing", "§2.4
secrets", "§2.4 source, not hash" and "§2.4 system fields";
[RFC 23](../docs/internals/rfcs/rfc-23-control-plane.md) §3.6 (provisioned records), §4.1 (the
`managed` part of a resource body, the `reload-provisioning` action, `identity.ntlm`'s check on a
provisioning apply), §4.6 (an operation the runner drives), §4.7 (`managed`, `names`), §2.2 step 4
(the apply at start), §2.4 (what a node reports), §6 (the audit) and §7 (the CLI);
[RFC 25](../docs/internals/rfcs/rfc-25-observability.md) §3.9's `provisioning_refused` condition
and its edit of RFC 13 §8's gauge; [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md)
§2.3.2 (`DeleteShare`'s snapshot disposition); RFC 23's plan §1.5 and §6.1.
**Track:** B.
**Epic 9 estimate: 8 subtasks, 26 man-days.**
**Depends on:** E2 (the records and `Write`), E3 (the start's steps, the runner, node status), E4
(the write rows, the problem table, the resource bodies), E5 (an admin signed in), E6 (`dfsctl
node`), E7 (the harness's rows through the API) and X3 (`settings.Table.Check` in the write path):
every one has landed. O1 (§9) blocks T9.1, and through it every subtask but T9.3.
**Blocks:** nothing in RFC 23's plan. The ledger's audit-volume row (RFC 23 §13 item 2) names this
epic's landing as its trigger.

---

## 1. Goal

An operator declares records in a file kept under version control, and a node starts in that known
state without a script of API calls. The file is applied through the API's own validator and write
path, all or nothing, at start, on `POST /nodes/{id}:reload-provisioning` and on a signal. Each
record it writes is **managed**: the API refuses to change or delete what the file declares, naming
the file's source, until the file changes and is reloaded.

**At the end of the epic:**

- `dfs start` with `provisioning.file` set applies the file before any component takes its first
  settings, and refuses to start on a file the API would refuse;
- a reload, through the API, `dfsctl node reload-provisioning` or `SIGHUP`, applies a changed file as
  an operation, or leaves every record as it was and raises `provisioning_refused`;
- every resource body carries `managed`, and a write to a declared field of a managed record answers
  `409` `managed`, naming the source;
- the node reports the source, revision and hash it applied, and exports the provisioning series;
- RFC 13 §9's provisioning rows pass through the API, in their single-node parts.

### 1.1 In scope

The file's decoder and hash; the managed, source and retired marks in the store (once O1 is
answered); the API's refusal of managed records and the `managed` body part; the apply's plan and
its one transaction; removal, prune and the retired marker for a completed share removal; the apply
at start, its health condition, node report and series; the `reload-provisioning` route, runner
kind, signal and CLI command; RFC 13 §9's rows; the guide's section on the file.

### 1.2 Out of scope

- **Snapshot policies** in the file, which RFC 13 §2.4 lists: there is no snapshot resource. The
  ledger's row "The snapshot resource" (RFC 12's plan) owns it, and that plan adds the kind to the
  file when it adds the resource.
- **The retired marker of a move's release**, and "§2.4 all or nothing"'s moved namespace: RFC 27
  has no implementation. The ledger's row for `rehome`, `accept-copy` and the move resource (RFC
  27's plan) owns them; the marker this epic writes for a completed share removal is the one they
  reuse.
- **"§2.4 system fields"' re-home and backup-location halves:** re-home is RFC 27's and the
  backup location RFC 26's, in the ledger's rows for them. This epic proves the rule on a share's
  `spec.namespace`, a create-only field, and on a `status` field declared in the file (R5, R17).
- **"§2.4 source, not hash"'s second node:** the cluster row of the ledger. A single node restarted
  on an older file proves the stale refusal here (R20).
- **The audit's volume at scale** (RFC 23 §13 item 2): the ledger's row, RFC 25's plan's. Its
  trigger is this epic's landing; this epic writes one audit record per record written, as RFC 23
  §6 requires.
- **Netgroups and export policies in the file,** which RFC 13 §2.4's list does not name: §9's O5.
- **Watching the file:** RFC 13 §2.4's `ponytail:` leaves it out until a forgotten reload shows as
  drift.

### 1.3 Names used here

- **E2**, epic 2, store records: `ControlPlaneTx`, `Write` (amendment A3's entry point), the
  record codecs.
- **E3**, epic 3, the node: `Node.Start`'s steps, the operation runner, the node-status record,
  the health registry.
- **E4**, epic 4, the management API: the write rows (`writing`), the problem table, the resource
  bodies, `openapi.json`.
- **E5**, epic 5, accounts and sign-in: the `admin` role.
- **E6**, epic 6, the CLI: `dfsctl node`, `docs/guide/cli.md`'s generator.
- **E7**, epic 7, the integration epic: RFC 23 §12's rows through the in-process harness, signed in.
- **E9**, this epic.
- **X3**, the RFC 13 plan's epic 5: `settings.Table.Check` wired into E4's write path.
- **A3**, RFC 23's plan's amendment adding `Write`, the one transactional entry point of RFC 16's
  `ControlPlane`.

## 2. How the general rules apply

The rules are those of
[RFC 23's plan, §1.5](rfc-23-control-plane-plan.md#15-general-rules-for-each-epic), cited by number
and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | the store's marks on the in-memory KV RFC 16's suite holds; the API's refusals and the apply through `internal/node/nodetest`, with the account in the request context; the file's decoder as a pure function of bytes; no test double |
| rule 2, fuzz every decoder of untrusted bytes ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | T9.1, T9.3 | the file's decoder (`FuzzProvisioningFile`), asserting no panic and that a decoded file's canonical form decodes to the same file; the new record codecs (managed mark, source, retired marker) beside E2's targets |
| rule 3, observability follows RFC 25 | T9.6 | `config_provisioning_applied_timestamp_seconds` and `config_provisioning_refused_total{reason}`, and the `provisioning_refused` condition in RFC 25 §3.9's registry (D7); no label names a record or a secret |
| rule 4, profiling | all | every node and API test runs under `internal/prof`'s leak check; RFC 13 names no allocation budget, so no allocations-per-operation assertion |
| rule 5, public interface and internals ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | T9.2, T9.4, T9.6, T9.8 | each rule is asserted at its consumer: a managed record by the API's `409` to a write, an applied setting by the component running it, a refused file by the start's error and the condition on `/api/v1/health`, never by the mark alone |
| rule 6, known failures shrink ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | none | `unit` keeps no `known.yaml`, so every test lands green with its subtask |
| rule 7, v2 ignores v1 | none | v1 had no provisioning file; the start's seeding of defaults that RFC 23 Appendix B's row names is not brought back |
| rule 8, real dependencies for properties of those dependencies ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | T9.4, T9.6 | "nothing half-applied" runs on Badger under `t.TempDir()` with the commit faulted by `kvtest`'s wrapper; the stale refusal restarts a node over the same Badger directory |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T9.3, T9.4, T9.5, T9.7 | the `decision:` and `ponytail:` markers §4 names, at their code sites; RFC 13 §2.4's own `ponytail:` (no watch) at the reload's entry |
| rule 10, a test must be able to fail ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | each subtask's tests name the break that fails them; the "source, not hash" row is written so a design owning records by hash fails it, as RFC 13 §9 says |
| rule 11, a symbol is exported only if RFC 23's interface uses it | T9.2, T9.4, T9.7 | `apiv1.Managed`, the body's `managed` field and `apiv1.OpReloadProvisioning` are wire types; `internal/node/api` gains one method the node calls, `(*Server).Provision` (D2); the decoder and the plan stay unexported |
| rule 12, each subtask creates only what it declares | all | the bootstrap key lands with the start that reads it (T9.6), not with the decoder; the retired marker with the removal that writes it (T9.5) |

## 3. Requirements and invariants

Every obligation RFC 13 §2.4, RFC 23 §3.6 and the sections they cite place on this epic.

**The file**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | The file's path is a bootstrap fact, read from the host's file or the environment, and joins Appendix C's table with this, its first reader | MUST | RFC 13 §2.2, Appendix C | T9.6 |
| R2 | The file declares records by their API names — settings at any scope, remote stores, namespaces, shares, users, groups, grants, quotas — in the same shape the management API accepts | MUST | RFC 13 §2.4 | T9.3, T9.4 |
| R3 | The file declares a source name, stable across edits, and a revision, a number its author raises with every edit | MUST | RFC 13 §2.4 | T9.3 |
| R4 | A provisioning file never holds a secret value: it names one by reference, an environment variable or a file on the host, and applying seals the value into a `Secret` record as the API would | MUST NOT | RFC 13 §2.4, §7 | T9.3, T9.4 |
| R5 | A file that declares a system field is refused at validation | MUST | RFC 13 §2.4; RFC 23 §4.1 (`status`) | T9.3 |
| R6 | Node-scoped records a file declares apply only to the node that reads it; every other scope is installation-wide | invariant | RFC 13 §2.4 | T9.4 |

**Applying**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R7 | At start and on every reload, the node validates the whole file with the API's validator before writing anything | MUST | RFC 13 §2.4, §6 | T9.4 |
| R8 | Each declared record is written as the API would: created if absent, replaced if it differs; records the file does not declare are left alone | MUST | RFC 13 §2.4 | T9.4 |
| R9 | A file that fails validation, or whose change the API would refuse (a bound setting with content behind it, for one), is refused whole: at start the node refuses to start; on reload the running records stay as they were and the node reports a health condition naming the record and the reason. Nothing is half-applied | MUST | RFC 13 §2.4 | T9.4, T9.6, T9.7 |
| R10 | Three cases are reported and the rest applied: a refused prune, a declared record the control plane retired, and a create-only field whose value differs | MUST | RFC 13 §2.4 | T9.4, T9.5 |
| R11 | The file is applied at start step 4, after the records are read and before `apply` hands any component its first settings | MUST | RFC 23 §2.2 (step 4) | T9.6 |
| R12 | A reload is an explicit request through the API, a signal, or a start; the node reports the source, revision and hash it applied | MUST | RFC 13 §2.4 (table, "reload"), §8; RFC 25 §11's edit of RFC 13 §8 | T9.6, T9.7 |
| R13 | A provisioning apply writes `identity.ntlm` through the settings route's own check, as the API would | MUST | RFC 23 §4.1 | T9.4 |
| R14 | Every record the apply writes commits with its audit record, in the same transaction | MUST | RFC 23 §6 | T9.4 |

**Ownership**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R15 | Each record the file writes is marked managed, with the source name, the revision and the content hash that wrote it | MUST | RFC 13 §2.4 | T9.1, T9.4 |
| R16 | Ownership follows the source name, never the hash: the next revision of the same source applies to the records the last one wrote | invariant | RFC 13 §2.4, §9 "§2.4 source, not hash" | T9.4 |
| R17 | The API refuses a write to a declared field of a managed record, and its delete, with `409` `managed`, naming the source in the problem's `names` | MUST | RFC 13 §2.4; RFC 23 §3.6, §4.7 | T9.2 |
| R18 | The API accepts, and the control plane writes, a system field of a managed record as of any other, and a create-only change through an allowed operation | MUST | RFC 13 §2.4; RFC 23 §3.6 | T9.2 |
| R19 | A create-only field takes the file's value when the record is created; afterwards a file whose value differs is not applied but reported as a health condition naming the field and both values | MUST | RFC 13 §2.4 | T9.4 |
| R20 | Each resource body carries `managed`: the source name and revision, or absent | MUST | RFC 23 §3.6, §4.1 | T9.2 |
| R21 | A file declaring a record managed by another source name is refused; the record changes source only after the first source stops declaring it; a health condition on the refusing node | MUST | RFC 13 §2.4 (table) | T9.4 |
| R22 | A source applied at a revision below the one recorded is refused as stale, so a node restarted with an older copy never reverts a newer edit; a health condition naming both revisions | MUST | RFC 13 §2.4 (table) | T9.4, T9.6 |
| R23 | A source applied at the recorded revision with a different hash is refused: one revision is one content; a health condition | MUST | RFC 13 §2.4 (table) | T9.4 |

**Removal**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R24 | A record removed from the file stays, and stops being managed | MUST | RFC 13 §2.4 (table) | T9.5 |
| R25 | With `prune: true` in the file a record removed from it is deleted instead, subject to the same refusals as an API delete; a share through `DeleteShare`, with the snapshot disposition `prune_snapshots` names: `refuse`, the default, `delete` or `detach`. A share already `being removed` or `retired` counts as deleted | MUST | RFC 13 §2.4 (table); RFC 16 §2.3.2 | T9.5 |
| R26 | A refused prune never refuses a start or a reload: the record stays managed and the node reports a health condition naming it and the refusal | MUST | RFC 13 §2.4 (table) | T9.5 |
| R27 | The control plane's deletion of a managed record by an operation the API allows records a retired marker with the source name; a reload does not re-create the record, and reports a health condition naming the record and the operation until the file stops declaring it | MUST | RFC 13 §2.4 (table); RFC 27 §2.2 step 9 | T9.1, T9.5; a move's release, RFC 27's plan (§1.2) |

**The reload operation**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R28 | `POST /nodes/{id}:reload-provisioning` is an `admin` action that starts an operation, answered `202` with its `Location` | MUST | RFC 23 §3.6, §4.1 (action table), §4.6 | T9.7 |
| R29 | The reload's operation is driven by the node's runner; its steps are recorded durably and each is idempotent | MUST | RFC 23 §4.6 | T9.7 |
| R30 | One reload per node at a time: a second while one runs is refused `409` `operation_running`, naming it; `:cancel` answers `409` `not_cancellable` | MUST | RFC 23 §4.6 | T9.7 |
| R31 | For an operation the CLI prints its ID and, with `--wait`, follows it to its end; its reference is generated from the command definitions | invariant | RFC 23 §7 | T9.7 |

**Observability**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R32 | The node exports when it last applied a file, `config_provisioning_applied_timestamp_seconds` (gauge), and the applies refused by reason, `config_provisioning_refused_total` (counter); no label carries a record or a secret | MUST | RFC 13 §8; RFC 25 §11's edit (D6) | T9.6 |
| R33 | The applied hash is held in the node-status record, not in a series | MUST | RFC 25 §11's edit of RFC 13 §8; RFC 23 §2.4 (O1) | T9.6 |
| R34 | A refused or reported apply raises `provisioning_refused`, a node condition, degraded | MUST | RFC 25 §3.9 | T9.6 |

**RFC 13 §9's rows**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R35 | "§2.4 provisioning": a start with a file declaring a namespace, a share and a setting creates all three, marked managed; the share's edit through the API refused, naming the file; a changed file reloaded applies; the share removed from the file stays, unmanaged; with `prune: true` it is deleted | test row | RFC 13 §9 | T9.8 |
| R36 | "§2.4 all or nothing": a reload of a file with one valid change and one invalid record, then of one changing a bound setting with content behind it, changes nothing, the condition names the record, and the same file at start refuses the start | test row | RFC 13 §9; its moved-namespace half RFC 27's (§1.2) | T9.8 |
| R37 | "§2.4 secrets": a remote store whose credential is an environment variable; the file holds no value, the record references a sealed `Secret`, and no API answer or log shows the value | test row | RFC 13 §9 | T9.8 |
| R38 | "§2.4 source, not hash": a file applied, edited with its revision raised and reloaded, applies; a restart on the earlier revision is refused as stale and no record reverts; the same revision with other content is refused | test row | RFC 13 §9; its second node the cluster row (§1.2) | T9.8 |
| R39 | "§2.4 system fields", its single-node part: a provisioned share's `spec.namespace` changed in the file is reported, not applied; a `status` field declared in the file is refused at validation | test row | RFC 13 §9; its re-home and location halves RFC 27's and RFC 26's (§1.2) | T9.8 |

## 4. Decisions this epic takes

**D1. The owner: RFC 23's plan, as its epic 9.** The loader writes every record through the API's
validator and write rows (RFC 13 §2.4, "a merge through the API"), `reload-provisioning` is one of
RFC 23 §4.1's actions and a runner operation (§4.6), the apply at start is RFC 23 §2.2's step 4, and
the `managed` code, the problem's `names` and the body's `managed` part are RFC 23 §3.6 and §4.7's.
RFC 13's plan would own only the bootstrap key, which T9.6 adds to `pkg/bootstrap` in that plan's
way. Prior art: Kubernetes' server-side apply puts field ownership in the API server, not in a
client (from memory).

**D2. The apply lives in `internal/node/api`, and the node calls it through one method.** The apply
is "as the API would", so it reuses the write rows, the settings route's `Check` and `identity.ntlm`'s
rule rather than restating them. `(*Server).Provision(ctx, file, actor)` plans and writes; the node
calls it at start and from the runner's step. `decision:` at the method: the one export the node
uses besides `New`, `Start`, `Stop` and `Close`; withdraw it if a second caller outside the node
appears, which would mean the apply has become a client.

**D3. The file's shape.** YAML, as the bootstrap is, read strictly (an unknown key refused, as RFC
13 §6 refuses one), with top-level `source`, `revision`, `prune`, `prune_snapshots` and one list per
record kind, each item the body the kind's `PUT` or create accepts, its `spec` only. RFC 13 names
`prune` and `prune_snapshots`; `source` and `revision` are this epic's names for "source name" and
"revision". Prior art: Terraform's state carries a `lineage` and a rising `serial` and refuses an
older serial (from memory), the model for R3 and R22. The key names are confirmed with the user
before T9.3 lands (§9).

**D4. The content hash is over the canonical form, not the bytes.** SHA-256 of the decoded file
re-encoded in a fixed order (kinds, then each kind's items by their name), so a comment or a
re-indent is not a new content and does not trip R23. `decision:` at the hash; withdraw it if
operators expect a whitespace edit at one revision to be refused.

**D5. One transaction per apply.** The apply's plan, its writes, its marks and its audit records commit in
one `Write`, so "nothing is half-applied" holds by the store's atomicity, including a crash. A plan
past the store's transaction limits (RFC 16 §4.1's `Limits`) is refused whole, naming the limit,
which keeps R9. `ponytail:` at the apply: one transaction bounds a file to what the store commits at
once; batch it with a durable cursor of the apply's plan once a file past the limit is needed (§9's O4
records the size).

**D6. The gauge's name is RFC 25's.** RFC 13 §8 names `config_provisioning_applied` and RFC 25 §11's
audit table renames it `config_provisioning_applied_timestamp_seconds`, with the hash in the
node-status record, since a hash is no gauge value. The epic follows RFC 25, the owner of series
names, and §9 asks for RFC 13 §8's row to be aligned.

**D7. One condition for every report.** RFC 25 §3.9 lists one, `provisioning_refused`. A refused
apply and each of R10's reported cases raise it, its detail naming the case, the record and the
reason; `config_provisioning_refused_total{reason}` counts only refused applies, by a closed set:
`invalid`, `refused`, `other_source`, `stale`, `same_revision`, `too_large`. The condition clears at
the next apply that reports nothing.

**D8. The signal is `SIGHUP`.** `dfs start` adds it to the signals it handles, and a `SIGHUP`
starts the same operation the API does. `dfs start` handles no other use of it today.

**D9. A user's password is not a declared field.** RFC 23 §3.5 sets a password by `:set-password`,
an action, not a write of the user's spec, so a provisioned user is created with no password and an
administrator sets one; `:set-password` on a managed user is accepted (R18). `decision:` at the
user's write row; withdraw it if RFC 13 §2.4 is amended to let a file name a password by reference.

## 5. Target tree

```text
pkg/metadata/entity/control.go     + the managed mark on each kind a file declares       T9.1
pkg/metadata/entity/provision.go   + the source record and the retired marker            T9.1, T9.5
pkg/metadata/kvstore/              + their codecs, fuzz targets and view methods          T9.1, T9.5
pkg/node/apiv1/envelope.go         + Resource.Managed, apiv1.Managed                      T9.2
pkg/node/apiv1/opkind.go           + OpReloadProvisioning                                 T9.7
pkg/node/apiv1/openapi.json        regenerated                                            T9.2, T9.7
internal/node/api/managed.go       the refusal of writes to managed records               T9.2
internal/node/api/provision.go     the file's decoder, canonical form and hash            T9.3
internal/node/api/provision_apply.go  the plan, its one Write, (*Server).Provision         T9.4, T9.5
internal/node/api/res_nodes.go     + :reload-provisioning                                  T9.7
internal/node/provision.go         the apply at start, the report, series and condition   T9.6
internal/node/runner.go            + the reload's step                                    T9.7
pkg/bootstrap/                     + provisioning.file (Appendix C's row)                 T9.6
cmd/dfs/commands/start.go          + SIGHUP                                               T9.7
cmd/dfsctl/commands/node/          + reload-provisioning                                  T9.7
docs/guide/cli.md                  regenerated                                            T9.7
docs/guide/configuration.md        + the provisioning file                                T9.8
internal/node/provision_test.go    RFC 13 §9's rows through the API                       T9.8
```

## 6. Subtasks

### T9.1 The managed, source and retired marks in the store

**Subtask T9.1 estimate: 3.5 man-days.**

- **Track:** B. **Depends on:** none. O1's answer (§9) fixes the records' shape before it starts.
- **Covers:** R15, R27 (the marker's record), R33 (the node-status field).
- **Deliverables:** in `pkg/metadata/entity`, a managed mark (source name, revision, hash) on each
  record kind R2 lists, a source record keyed by source name holding the revision and hash last
  applied, and a retired marker keyed by the record it names, holding the source name and the
  operation; the node-status record's applied source, revision and hash. Their codecs in
  `pkg/metadata/kvstore` with fuzz targets, and `ControlPlaneTx` reads and writes for each.
  Consumed by T9.2 (the mark), T9.4 (the source record), T9.5 (the marker) and T9.6 (the status).
- **Acceptance criteria:**
  - a record written with a mark reads back with it, and one written without reads back with none;
  - every codec refuses a truncated value and a newer schema version (RFC 13 §2.3);
  - `metadatatest`'s suite passes over Badger and the in-memory KV.
- **Tests:** codec round trips against golden bytes, so a codec that drops the mark fails;
  `FuzzManagedMark`, `FuzzProvisionSource`, `FuzzRetiredMarker`, each asserting no panic and that a
  decoded value re-encodes to bytes that decode to it.

### T9.2 The API refuses writes to managed records

**Subtask T9.2 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T9.1.
- **Covers:** R17, R18, R20.
- **Deliverables:** `apiv1.Managed{Source string; Revision uint64}` and `Resource.Managed
  *apiv1.Managed` (`json:"managed"`, `null` when absent), filled by every resource's read;
  `managed.go`: one check in the write path, after the record is read in the write's transaction,
  refusing a write that changes a declared field, and a delete, of a managed record with `409`
  `managed`, `names` holding the source; system fields and create-only changes through allowed
  actions pass. `openapi.json` regenerated. Consumed by T9.4, whose own writes pass the check by
  naming the record's source.
- **Acceptance criteria:**
  - a `PUT`, `PATCH` and `DELETE` of a managed share, user, group, grant, quota and setting each
    answer `409` `managed` naming the source, and commit nothing but the refusal's audit record;
  - a status write the system makes to a managed record (a share's state through `quiesce`), and a
    `:set-password` of a managed user, are accepted;
  - every resource's `GET` carries `managed`, `null` on an unmanaged record.
- **Tests:** table-driven over every route that writes a declarable kind, through `nodetest` with
  an admin in the request context; a row added to the route table without the check fails the
  table's totality assertion. The problem table's existing totality test covers the code.

### T9.3 The file's decoder, canonical form and hash

**Subtask T9.3 estimate: 3 man-days.**

- **Track:** B. **Depends on:** none.
- **Covers:** R2, R3, R4, R5.
- **Deliverables:** `provision.go`: `decodeProvisioning([]byte) (provisioningFile, error)` reading
  D3's shape strictly, each item decoded with its kind's own request decoder, so the file and the
  API accept one shape; a secret field accepted only as a reference (`env:` or `file:`), a value
  refused naming the field; a `status` part refused at validation; the canonical form and its
  SHA-256 (D4). Consumed by T9.4.
- **Acceptance criteria:**
  - a misspelled key, an unknown kind, a missing `source` or `revision`, a secret value and a
    `status` field each refuse the file, naming the key or field;
  - two files differing only in comments, indentation and item order hash equal; a changed value
    hashes differently.
- **Tests:** table-driven refusals; `FuzzProvisioningFile` over seeds of every kind, asserting no
  panic and that the canonical form of a decoded file decodes to the same file. A decoder that
  accepted a secret value fails the refusal row; one that hashed bytes fails the canonical row.
- **Rules:** `decision:` at the hash (D4).

### T9.4 The apply: one plan, one transaction

**Subtask T9.4 estimate: 5 man-days.**

- **Track:** B. **Depends on:** T9.1, T9.2, T9.3.
- **Covers:** R6, R7, R8, R9, R10 (the create-only case), R13, R14, R15, R16, R19, R21, R22, R23,
  R4 (the seal).
- **Deliverables:** `provision_apply.go`: `(*Server).Provision(ctx, file, actor) (Report, error)`
  (D2). It reads the source record and refuses another source's record (R21), a lower revision
  (R22) and the same revision with another hash (R23); judges every item with its kind's write row
  and `Check` before writing any; then, in one `Write` (D5), creates or replaces each item that
  differs, marks it with the source, revision and hash, seals each secret reference as the API's
  secret routes do, writes `identity.ntlm` through its rule (R13), records the source's revision and
  hash, and commits each record's audit record. Node-scoped items apply only to the calling node
  (R6). A create-only field whose value differs from the record is left and reported (R19). The
  `Report` lists what was applied and each reported case, consumed by T9.6 and T9.7.
- **Acceptance criteria:**
  - a file with one invalid item, or one change the API refuses (a bound setting with content
    behind it), commits nothing, and the error names the item and the reason;
  - a file applied twice writes nothing the second time and raises no generation;
  - the next revision of the same source replaces the records the last one wrote;
  - every record written has one audit record in the same commit, its actor the caller's.
- **Tests:** through `nodetest` over the in-memory KV: one row per refusal (R9, R21, R22, R23), the
  idempotent re-apply, the create-only report; on Badger under `t.TempDir()`, the commit faulted
  by `kvtest`'s wrapper after the first record's keys: nothing of the file is readable after
  (rule 8). A design that owns records by hash fails the revision row.
- **Rules:** `decision:` at `Provision` (D2); `ponytail:` at the one `Write` (D5).

### T9.5 Removal, prune and the retired marker

**Subtask T9.5 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T9.4.
- **Covers:** R10 (refused prune, retired record), R24, R25, R26, R27.
- **Deliverables:** in the apply's plan: a record the source marks and the file no longer declares loses its
  mark (R24), or with `prune: true` is deleted through its kind's delete row, a share through
  `DeleteShare` with `prune_snapshots`'s disposition (R25); a share `being removed` or `retired`
  counts as deleted; a prune the API refuses leaves the record managed and is reported (R26). The
  share removal's last step (E3's driving) writes a retired marker when the share is managed, and
  the apply reports, never re-creates, a declared record with a marker (R27).
- **Acceptance criteria:**
  - a record removed from a file without `prune` reads back unmanaged and an API write to it is
    accepted;
  - with `prune: true` a share is deleted; one the delete refuses stays managed, the reload is not
    refused, and the report names the share and the refusal;
  - a pruned share whose removal completed, declared again, is not re-created and is reported until
    the file stops declaring it.
- **Tests:** through `nodetest`, the runner driving the removal to its end; a reload during a
  removal applies nothing to the share. A plan that re-created a retired record fails the last row.

### T9.6 The apply at start, its report, series and condition

**Subtask T9.6 estimate: 2.5 man-days.**

- **Track:** B. **Depends on:** T9.4.
- **Covers:** R1, R9 (at start), R11, R12 (the report), R22 (at restart), R32, R33, R34.
- **Deliverables:** `provisioning.file` in `pkg/bootstrap`, a clean absolute path, unset by
  default, with its row in RFC 13 Appendix C and `docs/guide/configuration.md`'s key table;
  `internal/node/provision.go`: start step 4 reads the file when the key is set and calls `Provision`
  after the records are read and before `apply`; a refused file stops the start with the refusal's
  error. After every apply the node writes the source, revision and hash into its status record,
  sets the gauge, counts a refusal by D7's reason, and raises or clears `provisioning_refused`.
  The audit actor for an apply no call started is §9's O3.
- **Acceptance criteria:**
  - a node with a refused file does not start, and no record changed;
  - a node with a valid file starts with every component holding the file's settings from its first
    `Apply`;
  - `GET /nodes/{id}` shows the applied source, revision and hash; the series carry no record or
    secret label.
- **Tests:** a start over a refused file asserts the start's error and an unchanged store; a
  setting declared in the file is asserted as the running component's value, not the record's
  (rule 5); a restart over the same Badger directory with the file's revision lowered is refused
  as stale.

### T9.7 The reload: route, operation, signal and CLI

**Subtask T9.7 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T9.6.
- **Covers:** R9 (on reload), R12 (the triggers), R28, R29, R30, R31.
- **Deliverables:** `apiv1.OpReloadProvisioning` (`node.reload-provisioning`); `POST
  /nodes/{id}:reload-provisioning`, `admin`, `202` with the operation's `Location`; the runner's
  step, which reads the file, calls `Provision` and records the outcome, idempotent by D5's one
  transaction and the source record's revision check; `SIGHUP` in `dfs start` starting the same
  operation (D8); `dfsctl node reload-provisioning <node> [--wait]`; `docs/guide/cli.md` and
  `openapi.json` regenerated.
- **Acceptance criteria:**
  - an operator's call is refused `403`; an admin's starts an operation that ends `succeeded`, or
    `failed` carrying the refusal's problem, every record unchanged;
  - a second call while one runs answers `409` `operation_running`; `:cancel` answers `409`
    `not_cancellable`;
  - the node killed during the step and restarted resumes the operation, and the file is applied
    once.
- **Tests:** through `nodetest`: the route's roles, the operation's two ends, the one-per-target
  refusal; the crash row restarts the node over the same Badger directory; `SIGHUP` delivered to a
  `dfs start` child process starts an operation, read through the API; the CLI's row in
  `clisuite`.
- **Rules:** RFC 13 §2.4's `ponytail:` (no watch) at the reload's entry.

### T9.8 RFC 13 §9's provisioning rows, and the guide

**Subtask T9.8 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T9.5, T9.7.
- **Covers:** R35, R36, R37, R38, R39.
- **Deliverables:** `internal/node/provision_test.go`: the five rows, each through the API against
  the node `node.New` builds, signed in as an admin, with E7's harness; the guide's section in
  `docs/guide/configuration.md`, with an example file declaring a namespace, a share, a grant and a
  setting, and how to reload it.
- **Acceptance criteria:**
  - the five rows pass in `unit`, in their single-node parts (§1.2);
  - the guide's example file is decoded by a test, so the guide cannot drift from the shape.
- **Tests:** the rows themselves; each names in a comment the design RFC 13 §9 says it fails (a
  design owning by hash; one refusing every write to a managed record).

## 7. Order of work

```mermaid
flowchart TD
  O1(["O1 answered: the records' shape"]) --> T9_1["T9.1 Marks in the store"]
  T9_1 --> T9_2["T9.2 API refuses managed writes"]
  T9_3["T9.3 File decoder and hash"]
  T9_1 & T9_2 & T9_3 --> T9_4["T9.4 The apply, one transaction"]
  T9_4 --> C1(["after T9.4: a file applies through the API"])
  T9_4 --> T9_5["T9.5 Removal, prune, retired"]
  T9_4 --> T9_6["T9.6 Apply at start, report, series"]
  T9_6 --> T9_7["T9.7 Reload: route, runner, signal, CLI"]
  T9_5 & T9_7 --> T9_8["T9.8 RFC 13 §9 rows, guide"]
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
  class O1,C1 sync
```

T9.3 waits on nothing and can start at once, beside O1's answer. T9.5 and T9.6 can run in parallel
after T9.4.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T9.1, T9.2 | 6.5 | O1 | the marks and the API's refusal, their first consumer |
| 2 | T9.3 | 3 | — | the decoder alone, a pure function and its fuzz target |
| 3 | T9.4, T9.5 | 8 | PRs 1 and 2 | the whole apply: removal, prune and the retired marker |
| 4 | T9.6, T9.7, T9.8 | 8.5 | PR 3 | the triggers, the report and the rows that run through them |

PRs 1 and 2 can be open together. A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **O1. RFC 16 has no place for the marks (blocks T9.1).** RFC 13 §2.4 says what is recorded — a
  managed record's source, revision and hash, a source's last revision and hash, and a retired
  marker — and RFC 23 §2.4 and RFC 25's edit put the applied hash in the node-status record, but RFC
  16 §2.3 and §4.2 declare none of these fields or records, and RFC 23 §2.4's list does not name the
  applied source. The proposal: a `Managed` field on each declarable record, a `ProvisionSource`
  record keyed by source name, a `Retired` record keyed by the kind and ID it names, and three
  fields on `NodeStatus`, as an amendment to RFC 16 §2.3 and §4.2 and RFC 23 §2.4, written in this
  epic's first pull request once the user agrees. A remote store has no record of its own (the
  ledger's row on a store's audit change), so its mark sits on its settings rows.
- **O2. RFC 13 §8 and RFC 25 disagree on the gauge.** RFC 13 §8 still names
  `config_provisioning_applied`; RFC 25 §11's audit table renames it. D6 follows RFC 25; RFC 13 §8's
  row needs the same edit.
- **O3. No audit actor for an apply no call started.** RFC 23 §6 names an account, the host for the
  break-glass reset, and the schedule. An apply at start or on `SIGHUP` has none of them. The
  proposal: the host, as for the break-glass reset, since both act from the host with its
  bootstrap; an amendment to RFC 23 §6's actor row, needed before T9.6.
- **O4. The size of one transaction.** D5 refuses a file past the store's transaction limits.
  RFC 23 §13 item 2 imagines a reload of 10⁴ shares; whether that fits one Badger transaction is
  unmeasured. T9.4 measures the largest file one `Write` commits and records it at the `ponytail:`.
- **O5. Netgroups and export policies.** Both are API resources, and RFC 13 §2.4's list names
  neither. The epic declares neither; adding them is a question for RFC 13 §2.4.
- **O6. The file's key names** (D3), `source` and `revision`, are this epic's; the user confirms them
  before T9.3 lands.
- **The figure least certain** is T9.4's, since how much of each kind's write row runs outside an HTTP
  request without change is not known until it is tried.
