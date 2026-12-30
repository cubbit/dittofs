# Epic 9: control plane v2 — the provisioning file

**Sources:** [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) §2.4 (the provisioning file,
whole), §2.2 (the file's path, a bootstrap fact), Appendix C (its key joins with its first reader),
§8 (the provisioning series, as amended to RFC 25's gauge name) and §9's rows "§2.4 provisioning",
"§2.4 all or nothing", "§2.4 secrets", "§2.4 source, not hash" and "§2.4 system fields";
[RFC 23](../docs/internals/rfcs/rfc-23-control-plane.md) §3.6 (provisioned records), §4.1 (the
`managed` part of a resource body, the `reload-provisioning` action, `identity.ntlm`'s check on a
provisioning apply), §4.6 (an operation the runner drives), §4.7 (`managed`, `names`), §2.2 step 4
(the apply at start), §2.4 (what a node reports, the applied source among it), §6 (the audit, a
host-started apply's actor) and §7 (the CLI);
[RFC 25](../docs/internals/rfcs/rfc-25-observability.md) §3.9's `provisioning_refused` condition
and its edit of RFC 13 §8's gauge; [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md)
§2.3 (`Managed`, `ProvisionSource`, `Retired`, `NodeStatus.Provisioned`, `AuditRecord`), §3
(`WriteMeta.More`, `ControlPlaneTx`'s provisioning reads and writes), §4.2 (`PV‖source`,
`PV‖source‖kind‖name`, `RT‖kind‖name`, and `Managed` on a quota) and §2.3.2 (`DeleteShare`'s
snapshot disposition); the provisioning shapes [RFC 12](../docs/internals/rfcs/rfc-12-snapshots.md)
§3.2, [RFC 26](../docs/internals/rfcs/rfc-26-catalog-backups.md) §4.2 and
[RFC 27](../docs/internals/rfcs/rfc-27-namespace-migration.md) §3.2 show; RFC 23's plan §1.5 and §6.1.
RFC 16 §2.3, §3 and §4.2, RFC 23 §2.2, §2.4, §3.6 and §6, RFC 13 §2.4, §8 and §9, and RFC 25 §11
were amended for this epic in its breakdown's pull request (§9).
**Track:** B.
**Epic 9 estimate: 10 subtasks, 31.5 man-days.**
**Depends on:** E2 (the records and `Write`), E3 (the start's steps, the runner, node status), E4
(the write rows, the problem table, the resource bodies), E5 (an admin signed in), E6 (`dfsctl
node`), E7 (the harness's rows through the API) and X3 (`settings.Table.Check` in the write path).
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
- a reload, through the API or `dfsctl node reload-provisioning` as an operation, or on `SIGHUP`,
  applies a changed file, or leaves every record as it was and raises `provisioning_refused`;
- every resource body carries `managed`, and a write to a declared field of a managed record answers
  `409` `managed`, naming the source;
- the node reports the source, revision and hash it applied, and exports the provisioning series;
- RFC 13 §9's provisioning rows pass through the API, in their single-node parts.

### 1.1 In scope

The file's decoder and hash; the managed mark, its index and the source record in the store; the
API's refusal of managed records and the `managed` body part; the API's write cores callable outside
a request; the apply's name resolution and judging, then its one transaction; removal and prune; the
apply at start, its health condition, node report and series; the `reload-provisioning` route,
runner kind, signal and CLI command; RFC 13 §9's rows; the guide's section on the file.

### 1.2 Out of scope

- **Snapshot policies** in the file, which RFC 13 §2.4 lists: there is no snapshot resource. The
  ledger's row "The snapshot resource" (RFC 12's plan) owns it, as that row says, and that plan
  adds the kind to the file when it adds the resource.
- **The retired marker, whole (R29):** the `Retired` record, its write, the apply's report of a
  retired record and of an item that refers to one, and "§2.4 all or nothing"'s moved namespace. In
  v1.0-rc no path deletes a managed record by an operation the API allows: an API delete of one is
  refused `409` (R19), a prune's own removal writes no marker, and a move's release is RFC 27's,
  which has no implementation. So it would be code only a test calls. The ledger's row for
  `rehome`, `accept-copy` and the move resource (RFC 27's plan) owns it.
- **A new namespace's first claim:** RFC 27's `Claim` does not exist, and the ledger's row "A new
  namespace's first claim" (RFC 27's plan) defers it; a namespace a file creates serves held, as
  any namespace does until then.
- **"§2.4 system fields"' re-home and backup-location halves:** re-home is RFC 27's and the
  backup location RFC 26's, in the ledger's rows for them. This epic proves the rule on a share's
  `spec.namespace`, a create-only field, on a system write to a managed share, and on a `status`
  field declared in the file (R5, R21, R41).
- **"§2.4 source, not hash"'s second node:** the cluster row of the ledger. A single node restarted
  on an older file proves the stale refusal here (R24).
- **The audit's volume at scale** (RFC 23 §13 item 2): the ledger's row, RFC 25's plan's. Its
  trigger is this epic's landing; this epic writes one audit record per record written, as RFC 23
  §6 requires.
- **Netgroups, export policies and memberships in the file,** which RFC 13 §2.4's list does not
  name: D10.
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
| rule 2, fuzz every decoder of untrusted bytes ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | T9.1, T9.4 | the file's decoder (`FuzzProvisioningFile`), asserting no panic and that a decoded file's canonical form decodes to the same file; the new record codecs (managed mark, source) beside E2's targets |
| rule 3, observability follows RFC 25 | T9.8 | `config_provisioning_applied_timestamp_seconds` and `config_provisioning_refused_total{reason}`, and the `provisioning_refused` condition in RFC 25 §3.9's registry (D7); no label names a record or a secret |
| rule 4, profiling | all | every node and API test runs under `internal/prof`'s leak check; RFC 13 names no allocation budget, so no allocations-per-operation assertion |
| rule 5, public interface and internals ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | T9.2, T9.6, T9.8, T9.10 | each rule is asserted at its consumer: a managed record by the API's `409` to a write, an applied setting by the component running it, a refused file by the start's error and the condition on `/api/v1/health`, never by the mark alone |
| rule 6, known failures shrink ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | none | `unit` keeps no `known.yaml`, so every test lands green with its subtask |
| rule 7, v2 ignores v1 | none | v1 had no provisioning file; the start's seeding of defaults that RFC 23 Appendix B's row names is not brought back |
| rule 8, real dependencies for properties of those dependencies ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | T9.6, T9.8 | "nothing half-applied" runs on Badger under `t.TempDir()` with the commit faulted by `kvtest`'s wrapper; the stale refusal restarts a node over the same Badger directory; the directory's confirmation of a Kerberos name runs at the integration tier |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T9.2, T9.3, T9.4, T9.5, T9.6, T9.9 | the `decision:` and `ponytail:` markers §4 names, at their code sites; RFC 13 §2.4's own `ponytail:` (no watch) at the reload's entry |
| rule 10, a test must be able to fail ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | each subtask's tests name the break that fails them; the "source, not hash" row is written so a design owning records by hash fails it, as RFC 13 §9 says |
| rule 11, a symbol is exported only if RFC 23's interface uses it | T9.2, T9.5, T9.9 | `apiv1.Managed`, the body's `managed` field and `apiv1.OpReloadProvisioning` are wire types; `internal/node/api` gains one method the node calls, `(*Server).Provision` (D2); the node gains one, `(*Node).ReloadProvisioning`, which `dfs start`'s `SIGHUP` handler calls (D8); the decoder and the plan stay unexported |
| rule 12, each subtask creates only what it declares | all | the bootstrap key lands with the start that reads it (T9.8), not with the decoder; the write cores T9.3 extracts land with the routes that already call them, their second caller with T9.5; the `Retired` marker is not built, since nothing in v1.0-rc writes one (§1.2) |

## 3. Requirements and invariants

Every obligation RFC 13 §2.4, RFC 23 §3.6 and the sections they cite place on this epic.

**The file**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | The file's path is a bootstrap fact, read from the host's file or the environment, and joins Appendix C's table with this, its first reader | MUST | RFC 13 §2.2, Appendix C | T9.8 |
| R2 | The file declares records by their API names — settings at any scope, remote stores, namespaces, shares, users, groups, grants, quotas — in the same shape the management API accepts, each kind a map keyed by the record's declaring name (its own name; for a namespace or a remote store a name the file gives it; for a grant or a quota its share's name and its principal's kind and name; a setting by its key, nested under its scope's item); an item refers to another only by that name, never by an ID, a principal with its kind (user or group); snapshot policies are out (§1.2) | MUST | RFC 13 §2.4; RFC 16 §2.3 (`Retired`, for the spelling) | T9.4, T9.5 |
| R3 | The file declares a source name, stable across edits, and a revision, a number its author raises with every edit, as its top-level `source` and `revision` keys, beside `prune` and `prune_snapshots` | MUST | RFC 13 §2.4 | T9.4 |
| R4 | A provisioning file never holds a secret value: it names one by reference, an environment variable or a file on the host, and applying seals the value into a `Secret` record as the API would | MUST NOT | RFC 13 §2.4, §7 | T9.3, T9.4, T9.6 |
| R5 | A file that declares a system field is refused at validation | MUST | RFC 13 §2.4; RFC 23 §4.1 (`status`) | T9.4 |
| R6 | Node-scoped records a file declares apply only to the node that reads it; every other scope is installation-wide | invariant | RFC 13 §2.4 | T9.5, T9.7 |

**Applying**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R7 | At start and on every reload, the node validates the whole file with the API's validator before writing anything | MUST | RFC 13 §2.4, §6 | T9.5 |
| R8 | The apply resolves every name to its record inside its own transaction; a name that resolves to no record the store holds or the file declares refuses the file, a directory principal not yet resolved among them; a reference to a record the file does not declare that an API call has since deleted or renamed refuses the whole file, the start or reload naming the missing record | MUST | RFC 13 §2.4 | T9.5, T9.8 |
| R9 | Each declared record is written as the API would: created if absent, replaced if it differs (a record already in the store under the declaring name included, which the write then marks); records the file does not declare are left alone. A namespace on a node composing the remote tier is the exception: the plan refuses it, unavailable and final, since its keys are made before the transaction (the RFC 5 plan's §6.1 row, which this epic owns) | MUST | RFC 13 §2.4 | T9.6 |
| R10 | A file that fails validation, or whose change the API would refuse (a bound setting with content behind it, for one), is refused whole: at start the node refuses to start; on reload the running records stay as they were and the node reports a health condition naming the record and the reason. Nothing is half-applied | MUST | RFC 13 §2.4 | T9.5, T9.6, T9.8, T9.9 |
| R11 | Three cases are reported and the rest applied: a refused prune, a declared record the control plane retired, and a create-only field whose value differs | MUST | RFC 13 §2.4 | T9.6 (create-only), T9.7 (prune); the retired case RFC 27's plan (§1.2) |
| R12 | The file is applied at start step 4, after the records are read and before `apply` hands any component its first settings | MUST | RFC 23 §2.2 (step 4) | T9.8 |
| R13 | At start, an item whose write needs a component not yet started refuses the whole file, and the start stops with a reason naming the item and the component it waits for; a managed item the file leaves unchanged writes nothing and consults no component; a write whose follow-on is a runner operation (a prune's removal) waits on none | MUST | RFC 23 §2.2 (step 4) | T9.8 |
| R14 | A reload is an explicit request through the API, a signal, or a start; the node reports the source, revision and hash it applied | MUST | RFC 13 §2.4 (table, "reload"); RFC 23 §2.4 | T9.8, T9.9 |
| R15 | A provisioning apply writes `identity.ntlm` through the settings route's own check, as the API would | MUST | RFC 23 §4.1 | T9.3, T9.6 |
| R16 | Every record the apply writes commits with its audit record, in the same transaction (`WriteMeta.More`); for an apply no call started, at start or on a signal, the actor is the host and the record's request names the file's path on the host and the source's name and revision | MUST | RFC 23 §6; RFC 16 §2.3 (`AuditRecord`), §3 (`WriteMeta`) | T9.1, T9.6, T9.8 |

**Ownership**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R17 | Each record the file writes is marked managed, with the source name, the revision and the content hash that wrote it: the record's `Managed` field, on a user, group, share, grant, namespace and setting (RFC 16 §2.3) and a quota (§4.2), a remote store's mark on its settings, each with its `PV‖source‖kind‖name` row; only a provisioning apply writes it, and an import or a move's arrival writes it zero | MUST | RFC 13 §2.4; RFC 16 §2.3, §4.2; RFC 23 §3.6 | T9.1, T9.6 |
| R18 | Ownership follows the source name, never the hash: the next revision of the same source applies to the records the last one wrote | invariant | RFC 13 §2.4, §9 "§2.4 source, not hash" | T9.6 |
| R19 | The API refuses a write to a declared field of a managed record, and its delete, with `409` `managed`, naming the source in the problem's `names` | MUST | RFC 13 §2.4; RFC 23 §3.6, §4.7 | T9.2 |
| R20 | The API accepts, and the control plane writes, a system field of a managed record as of any other, and a create-only change through an allowed operation | MUST | RFC 13 §2.4; RFC 23 §3.6 | T9.2 |
| R21 | A create-only field takes the file's value when the record is created; afterwards a file whose value differs is not applied but reported as a health condition naming the field and both values | MUST | RFC 13 §2.4 | T9.6 |
| R22 | Each resource body carries `managed`: the source name and revision, or absent | MUST | RFC 23 §3.6, §4.1 | T9.2 |
| R23 | A file declaring a record managed by another source name is refused; the record changes source only after the first source stops declaring it; a health condition on the refusing node | MUST | RFC 13 §2.4 (table) | T9.6 |
| R24 | A source applied at a revision below the one recorded (`ProvisionSource`, at `PV‖source`, never deleted) is refused as stale, so a node restarted with an older copy never reverts a newer edit, even after a revision that declared nothing; a health condition naming both revisions | MUST | RFC 13 §2.4 (table); RFC 16 §2.3, §4.2 | T9.1, T9.6, T9.8 |
| R25 | A source applied at the recorded revision with a different hash is refused: one revision is one content; a health condition | MUST | RFC 13 §2.4 (table) | T9.6 |

**Removal**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R26 | A record removed from the file stays, and stops being managed | MUST | RFC 13 §2.4 (table) | T9.7 |
| R27 | With `prune: true` in the file a record removed from it is deleted instead, subject to the same refusals as an API delete; a share through `DeleteShare`, with the snapshot disposition `prune_snapshots` names: `refuse`, the default, `delete` or `detach`. A share already `being removed` or `retired` counts as deleted | MUST | RFC 13 §2.4 (table); RFC 16 §2.3.2 | T9.7 |
| R28 | A refused prune never refuses a start or a reload: the record stays managed and the node reports a health condition naming it and the refusal | MUST | RFC 13 §2.4 (table) | T9.7 |
| R29 | The control plane's deletion of a managed record by an operation the API allows records a retired marker (`Retired`, at `RT‖kind‖name`) with the source name, none for a removal the source's own prune started; a reload does not re-create the record, reports it and any item that refers to it until the file stops declaring it, and then deletes the marker | MUST | RFC 13 §2.4 (table); RFC 16 §2.3, §4.2; RFC 27 §2.2 step 9 | RFC 27's plan: no v1.0-rc path writes a marker (§1.2) |

**The reload**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R30 | `POST /nodes/{id}:reload-provisioning` is an `admin` action that starts an operation, answered `202` with its `Location` | MUST | RFC 23 §3.6, §4.1 (action table), §4.6 | T9.9 |
| R31 | The reload's operation is driven by the node's runner; its steps are recorded durably and each is idempotent | MUST | RFC 23 §4.6 | T9.9 |
| R32 | One reload per node at a time: a second while one runs is refused `409` `operation_running`, naming it; `:cancel` answers `409` `not_cancellable` | MUST | RFC 23 §4.6 | T9.9 |
| R33 | For an operation the CLI prints its ID and, with `--wait`, follows it to its end; its reference is generated from the command definitions | invariant | RFC 23 §7 | T9.9 |

**Observability**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R34 | The node exports when it last applied a file, `config_provisioning_applied_timestamp_seconds` (gauge), and the applies refused by reason, `config_provisioning_refused_total` (counter); no label carries a record or a secret | MUST | RFC 13 §8 | T9.8 |
| R35 | The node-status record holds the source name, revision and content hash of the last file the node applied (`NodeStatus.Provisioned`), none when its bootstrap names no file; a refused file leaves the last applied one; the hash is in no series | MUST | RFC 23 §2.4; RFC 16 §2.3; RFC 13 §8 | T9.1, T9.8 |
| R36 | A refused or reported apply raises `provisioning_refused`, a node condition, degraded | MUST | RFC 25 §3.9 | T9.8 |

**RFC 13 §9's rows**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R37 | "§2.4 provisioning": a start with a file declaring a namespace, two shares and a setting creates all four, marked managed; a share's edit through the API refused, naming the file; a changed file reloaded applies; the first share removed without `prune` stays, unmanaged; the second removed with `prune: true` set in the same edit is gone once its removal ends | test row | RFC 13 §9 | T9.10 |
| R38 | "§2.4 all or nothing": a reload of a file with one valid change and one invalid record, then of one changing a bound setting with content behind it, changes nothing, the condition names the record, and the same file at start refuses the start | test row | RFC 13 §9; its moved-namespace half RFC 27's (§1.2) | T9.10 |
| R39 | "§2.4 secrets": a remote store whose credential is an environment variable; the file holds no value, the record references a sealed `Secret`, and no API answer or log shows the value | test row | RFC 13 §9 | T9.10 |
| R40 | "§2.4 source, not hash": a file applied, edited with its revision raised and reloaded, applies; a restart on the earlier revision is refused as stale and no record reverts; the same revision with other content is refused | test row | RFC 13 §9; its second node the cluster row (§1.2) | T9.10 |
| R41 | "§2.4 system fields", its single-node part: a system write to a provisioned share (`:quiesce`, its state) is accepted and the next reload reports nothing, so a design that refuses every write to a managed record fails it; the share's `spec.namespace` changed in the file, in place of the RFC's re-home, is reported, not applied; a `status` field declared in the file is refused at validation | test row | RFC 13 §9; its re-home and location halves RFC 27's and RFC 26's (§1.2) | T9.10 |

## 4. Decisions this epic takes

**D1. The owner: RFC 23's plan, as its epic 9.** The loader writes every record through the API's
validator and write rows (RFC 13 §2.4, "a merge through the API"), `reload-provisioning` is one of
RFC 23 §4.1's actions and a runner operation (§4.6), the apply at start is RFC 23 §2.2's step 4, and
the `managed` code, the problem's `names` and the body's `managed` part are RFC 23 §3.6 and §4.7's.
RFC 13's plan would own only the bootstrap key, which T9.8 adds to `pkg/bootstrap` in that plan's
way. Prior art: Kubernetes' server-side apply puts field ownership in the API server, not in a
client (from memory).

**D2. The apply lives in `internal/node/api`, on the API's own write cores.** The apply is "as the
API would", so it calls the code each route runs rather than restating it. Today that code runs
inside the HTTP `write` closure over a `request`; T9.3 splits each declarable kind's handler into a
core of `(ctx, tx, in)` that the route and the apply both call over one transaction, with the
pre-write steps (a secret's seal, a store patch's preparation) run before the transaction on inputs
that a conflict retry does not change. The apply runs as a synthetic `admin` caller in its
context, so role-gated keys (`identity.ntlm`) judge it as they judge an admin, and it never waits
for its own write to be applied (`awaitApplied`), which at start nothing reconciles yet.
`(*Server).Provision(ctx, file, actor)` is the one method the node calls besides `New`, `Start`,
`Stop` and `Close`; `decision:` at it, withdrawn if a second caller outside the node appears.
As built, a provisioned secret's seal runs inside the apply's one audited `Write`, once per
declaring name, a retry reusing it, since the store has no read-only view to seal before it
from (`decision:` at `sealProvisioned`).

**D3. The file's shape is the RFCs' own.** YAML, as the bootstrap is, read strictly (an unknown key
refused, as RFC 13 §6 refuses one). The four top-level keys RFC 13 §2.4 names; settings as nested
keys at the scope they sit under; each record kind a map keyed by the record's declaring name, as
RFC 12 §3.2 (`shares: photos: namespace: photos`), RFC 26 §4.2 (`locations: same-bucket:`) and RFC
27 §3.2 show; an item's fields the spec the kind's create or `PUT` accepts, and the settings at its
scope nested under it. One item names another by its declaring name (a share its namespace, a
namespace its store, a grant or a quota its principal), resolved to the ID inside the apply's
transaction (RFC 13 §2.4, R8). A grant or a quota names its principal with exactly one of `user:`
or `group:`, so `group: staff` and `user: staff` are two principals. Prior art: Terraform's state
carries a `lineage` and a rising `serial` and refuses an older serial (from memory), the model for
R3 and R24.

**D4. The content hash is over the canonical form, not the bytes.** SHA-256 of the decoded file
re-encoded in a fixed order (kinds, then each kind's items by declaring name), so a comment or a
re-indent is not a new content and does not trip R25. `decision:` at the hash; withdraw it if
operators expect a whitespace edit at one revision to be refused.

**D5. One transaction per apply, its reads inside it.** The apply reads every record it judges, its
source's records (`ManagedBy`) and its source record through the `Write`'s own tracked reads, and
commits its writes, marks, index rows and audit records in that one `Write`, so a concurrent API
write conflicts and retries rather than being lost, and "nothing is half-applied" holds through a
crash. A plan that exceeds the store's transaction limits (RFC 16 §4.1's `Limits`) is refused whole
with reason `too_large`, naming the limit. `ponytail:` at the apply: one transaction bounds a file to
what the store commits at once; batch it with a durable cursor once a file past the limit is needed
(O4).

**D6. The gauge's name is RFC 25's.** RFC 25 §11's audit renamed RFC 13 §8's
`config_provisioning_applied` to `config_provisioning_applied_timestamp_seconds`, the hash going to
the node-status record; RFC 13 §8 now carries that name.

**D7. One condition for every report.** RFC 25 §3.9 lists one, `provisioning_refused`. A refused
apply and each of R11's reported cases raise it, its detail naming the case, the record and the
reason; `config_provisioning_refused_total{reason}` counts only refused applies, by a closed set:
`invalid`, `refused`, `other_source`, `stale`, `same_revision`, `unresolved` (R8), `unavailable`
(R13), `too_large` (D5). The condition clears at the next apply that reports nothing.

**D8. `SIGHUP` applies at once, outside the runner: a deliberate departure from RFC 23 §4.6.** RFC
23 §4.6 says a provisioning reload "is driven by the operation runner", and RFC 23 §4.1 makes the
API's reload an operation, which T9.9 builds. A signal starts no operation: an operation no call
started reads as the schedule (RFC 23 §4.6), while RFC 23 §6 audits a signal's apply as the host's.
So on `SIGHUP` the node reads the file and calls `Provision` with the host as actor, as at start;
one apply runs at a time on a node, the signal's and the runner's step sharing one lock. The
`decision:` at the handler names the ceiling: a signal's apply has no operation record, so no
`GET /operations` progress, and a crash during it resumes nothing (the one transaction leaves
nothing half-applied, and the operator sends the signal again); in a cluster it is claimed by no
one, which is right, since it applies one node's file. Withdraw it, and start a host-actor
operation, if operators need to follow a signal's apply as an operation. `dfs start` installs the
handler before the node starts, since Go's default for `SIGHUP` is to exit; it handles no other use
of it today.

**D9. A user's password is not a declared field.** RFC 23 §3.5 sets a password by `:set-password`,
an action, not a write of the user's spec, so a provisioned user is created with no password and an
administrator sets one; `:set-password` on a managed user is accepted (R20). `decision:` at the
managed check (T9.2); withdraw it if RFC 13 §2.4 is amended to let a file name a password by
reference.

**D10. A file declares only the kinds RFC 13 §2.4 lists.** Netgroups, export policies and group
memberships are API resources RFC 13 §2.4's list does not name, so a file cannot declare them in
v1.0-rc and the decoder refuses each as an unknown kind (T9.4). A share's create body carries its
export policy, as `POST /shares` requires, so a share item states it as the create does; after the
create, the policy is the export-policy resource's, written through the API. A provisioned group's
members and a netgroup are written through the API. `decision:` at the decoder's kind table;
withdraw it when RFC 13 §2.4's list gains a kind.

**D11. The store's marks are RFC 16's.** `Managed` on each declarable record with its
`PV‖source‖kind‖name` index row, `ProvisionSource` at `PV‖source`, never deleted,
`NodeStatus.Provisioned`, and `WriteMeta.More` for an apply's further audit records, as amended in
RFC 16 §2.3, §3 and §4.2 (the user's decision on O1). RFC 16's `Retired` and `RT‖kind‖name` are
built with their first writer, RFC 27's move (§1.2). Prior art: Kubernetes keeps field ownership in
the object it guards (`managedFields`), not in a side table (from memory).

**D12. Every spec field of a managed record is declared.** A file's item is the kind's whole spec
(D3), a field it leaves out taking its default, so every spec field of a managed record is a
declared field and `Managed` needs no field list. A declared remote store has no record of its own,
so the apply marks every setting at its scope, and the API refuses a write of any setting there,
and the store's delete (R19). A namespace's settings are its spec too, so the API refuses a write of
any setting at a managed namespace's scope, its own mark or not. A share's settings are not its
spec: each setting there keeps its own mark. So the API refuses a write of any setting at a store or
namespace scope a provisioning file declares.

**D13. A secret is sealed again only when its value changed.** Each apply reads the reference's
value, unseals the current version and seals a new one only when they differ, so an unchanged file
writes nothing (R9) and a rotated value is picked up at the next apply. A prune deletes the secrets
its record owns, as the API's delete of that record does. An `env:` reference reads the node
process's environment, which a reload cannot change; `ponytail:` at the resolver, until operators
need a rotated value without a restart, when `file:` is the answer.

**D14. Node scope on more than one node.** An item at node scope names the node by the bootstrap's
identity of the node applying it, and an item naming another node is refused (`invalid`). Removal
and prune act only on the applying node's node-scoped records, so node B's apply never unmarks
node A's. With one node, the rule is tested by an item naming a node ID other than its own.

**D15. The same revision and hash is no change.** An apply finding the recorded revision and hash
writes nothing but the applying node's node-scoped items that differ, and succeeds. This is what
lets the runner's step rerun after a crash between the apply's commit and the operation's (RFC 23
§4.6's idempotent step), and a second node apply an identical file. As built, the same revision
and hash runs the whole plan and writes whatever differs, which a managed record's refusal of API
writes keeps to node-scoped items, records unmarked since and changed secrets (`decision:` at
`provision`).

## 5. Target tree

```text
pkg/metadata/entity/control.go     + Managed on User, Group, Share, ShareGrant, Quota, Setting  T9.1
pkg/metadata/entity/namespace.go   + Managed on Namespace                                       T9.1
pkg/metadata/entity/node.go        + NodeStatus.Provisioned                                     T9.1
pkg/metadata/entity/provision.go   Managed, ProvisionSource                                     T9.1
pkg/metadata/entity/write.go       + WriteMeta.More                                             T9.1
pkg/metadata/kv/keys/keys.go       + KindPV 0x4E                                                T9.1
pkg/metadata/                      codecs, fuzz targets, golden vectors, ControlPlaneTx methods T9.1
pkg/node/apiv1/envelope.go         + Resource.Managed, apiv1.Managed                            T9.2
pkg/node/apiv1/opkind.go           + OpReloadProvisioning                                       T9.9
pkg/node/apiv1/openapi.json        regenerated                                                  T9.2, T9.9
internal/node/api/managed.go       the refusal of writes to managed records                     T9.2
internal/node/api/res_*.go         each declarable kind's write core, callable over one tx      T9.3
internal/node/api/provision.go     the file's decoder, canonical form and hash                  T9.4
internal/node/api/provision_plan.go   name resolution and judging                               T9.5
internal/node/api/provision_apply.go  the one Write, refusals, (*Server).Provision              T9.6, T9.7
internal/node/api/res_nodes.go     + :reload-provisioning                                       T9.9
internal/node/provision.go         the apply at start and on SIGHUP, report, series, condition  T9.8, T9.9
internal/node/node.go              + the reload's runner step row                               T9.9
pkg/bootstrap/                     + provisioning.file (Appendix C's row)                       T9.8
cmd/dfs/commands/start.go          + SIGHUP                                                     T9.9
cmd/dfsctl/commands/node/          + reload-provisioning                                        T9.9
docs/guide/cli.md                  regenerated                                                  T9.9
docs/guide/configuration.md        + the provisioning file                                      T9.10
internal/node/provision_test.go    RFC 13 §9's rows through the API                             T9.10
```

## 6. Subtasks

### T9.1 The managed mark and the source record in the store

**Subtask T9.1 estimate: 4.5 man-days.**

- **Track:** B. **Depends on:** none.
- **Covers:** R16 (`WriteMeta.More`), R17, R24 (the source record), R35 (the node-status field).
- **Deliverables:** in `pkg/metadata/entity`, RFC 16 §2.3's `Managed` on `User`, `Group`,
  `Share`, `ShareGrant`, `Namespace` and `Setting`, and on `Quota` (§4.2); `ProvisionSource`;
  `NodeStatus.Provisioned`; `WriteMeta.More`. Their codecs in `pkg/metadata`, each record's schema
  version raised so an older reader refuses it (RFC 13 §2.3), the `PV` (0x4E) kind code in
  `pkg/metadata/kv/keys/keys.go`, the `PV‖source‖kind‖name` index written and deleted with every
  mark, fuzz targets and golden vectors; `ControlPlaneTx`'s `ProvisionSource`,
  `PutProvisionSource` and `ManagedBy` (RFC 16 §3), and `Nodes.PutNodeStatus` carrying
  `Provisioned`; an import's writes leaving `Managed` zero (D11). Consumed by T9.2 (the mark), T9.6
  (the source record, the index, `More`) and T9.8 (the status).
- **Acceptance criteria:**
  - a record written with a mark reads back with it and has its index row; rewritten with the zero
    mark, it has none;
  - every changed codec refuses a truncated value and a newer schema version;
  - a `Write` with three audit records in `More` commits all of them or none;
  - `metadatatest`'s suite passes over Badger and the in-memory KV.
- **Tests:** codec round trips against golden bytes, so a codec that drops the mark fails;
  `FuzzManagedMark` and `FuzzProvisionSource`, each asserting no panic and that a decoded value
  re-encodes to bytes that decode to it; a `metadatatest` row writing and clearing a mark and
  reading `ManagedBy`, which fails if the index row is not deleted with the mark.

### T9.2 The API refuses writes to managed records

**Subtask T9.2 estimate: 3.5 man-days.**

- **Track:** B. **Depends on:** T9.1.
- **Covers:** R19, R20, R22.
- **Deliverables:** `apiv1.Managed{Source string; Revision uint64}` and `Resource.Managed
  *apiv1.Managed` (`json:"managed"`, `null` when absent), filled by every resource's read; a
  `managed` reader on each write row, reading the record's mark in the write's transaction (for a
  remote store, the marks of its settings, D12); `managed.go`: one check in the write path refusing
  a write that changes a spec field of a managed record (D12), and its delete, with `409` `managed`,
  `names` holding the source; system fields, create-only changes through allowed actions and
  `:set-password` pass. `openapi.json`, its wire test and the client's resources follow. The check stays in the
  write adapter, ahead of T9.3's cores, which carry none; T9.6's apply, the cores' other caller,
  refuses another source's record by its own rule (R23).
- **Acceptance criteria:**
  - a `PUT`, `PATCH` and `DELETE` of a managed share, user, group, grant, quota, namespace, remote
    store and setting each answer `409` `managed` naming the source, and commit nothing but the
    refusal's audit record;
  - a status write the system makes to a managed record (a share's state through `:quiesce`), and a
    `:set-password` of a managed user, are accepted;
  - every resource's `GET` carries `managed`, `null` on an unmanaged record.
- **Tests:** table-driven over every route that writes a declarable kind, through `nodetest` with
  an admin in the request context; a row added to the route table without a `managed` reader fails
  the table's totality assertion. The problem table's existing totality test covers the code.
- **Rules:** `decision:` at the check for `:set-password` (D9).

### T9.3 The API's write cores, callable over one transaction

**Subtask T9.3 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T9.2.
- **Covers:** R4 (the seal before the transaction), R15 (`identity.ntlm`'s rule in the core).
- **Deliverables:** for each declarable kind (user, group, share with its create's export policy,
  grant, quota, namespace, remote store, setting), the handler split into a core over `(ctx, tx,
  in)`, which the route's `write` closure calls unchanged and the apply calls over its one
  transaction; the pre-write steps (a secret's seal, `prepareStorePatch`) as functions run before
  a transaction on inputs that a retry does not change; the caller read from the context, so a
  synthetic admin caller judges as an admin (D2). Consumed by T9.5.
- **Acceptance criteria:**
  - every existing route test passes unchanged;
  - two cores of different kinds run in one `Write` commit together, or neither does.
- **Tests:** the route tests, unchanged, prove the routes still call the cores; one test runs a
  share's and a grant's core in one `Write` with the commit faulted and finds neither.
- **Rules:** rule 12: the cores land with the routes as their caller.

### T9.4 The file's decoder, canonical form and hash

**Subtask T9.4 estimate: 3 man-days.**

- **Track:** B. **Depends on:** none.
- **Covers:** R2, R3, R4, R5.
- **Deliverables:** `provision.go`: `decodeProvisioning([]byte, secretKinds) (provisioningFile, error)`, the settings table answering which keys name a secret, reading
  D3's shape strictly, each item decoded with its kind's own request decoder, so the file and the
  API accept one shape; a reference between items kept as a declaring name, a principal with its
  `user:` or `group:` kind, for T9.5 to resolve; a secret field accepted only as a reference
  (`env:` or `file:`), a value refused naming the field; a `status` part refused at validation; the
  canonical form and its SHA-256 (D4). Consumed by T9.5.
- **Acceptance criteria:**
  - a misspelled key, an unknown kind (a netgroup, an export policy and a membership among them,
    D10), a missing `source` or `revision`, a principal with no kind or with both, a secret value
    and a `status` field each refuse the file, naming the key or field;
  - two files differing only in comments, indentation and item order hash equal; a changed value
    hashes differently.
- **Tests:** table-driven refusals; `FuzzProvisioningFile` over seeds of every kind, asserting no
  panic and that the canonical form of a decoded file decodes to the same file. A decoder that
  accepted a secret value fails the refusal row; one that hashed bytes fails the canonical row.
- **Rules:** `decision:` at the hash (D4) and at the kind table (D10).

### T9.5 The apply's plan: name resolution and judging

**Subtask T9.5 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T9.3, T9.4.
- **Covers:** R2, R6, R7, R8, R10 (refused on judging).
- **Deliverables:** `provision_plan.go`: inside a given transaction, the plan of a decoded file:
  each declaring name resolved to its record, in the order remote store, namespace, user and group,
  share, grant and quota, setting, a name declared in the same file resolving to the record the
  plan will create; a name that resolves to nothing, a directory principal not yet resolved and a
  referent the API deleted or renamed among them, refused `unresolved`, naming it (R8); an item at
  another node's scope refused `invalid` (D14); every item judged through T9.3's cores and
  `Check`, a refusal naming the item and the reason (R7, R10). The plan lists, per item, create,
  replace, unchanged or create-only-differs. Consumed by T9.6.
- **Acceptance criteria:**
  - a file with one invalid item, an unresolved name, or one change the API refuses (a bound
    setting with content behind it) yields a refusal naming the item, and nothing is written;
  - a grant naming a directory group not yet resolved is refused `unresolved`;
  - with a user and a group both named `staff`, a grant to `group: staff` resolves to the group;
  - a grant naming a user the file does not declare, applied, then the user deleted through the
    API: the unchanged file's plan is refused `unresolved`, naming the user.
- **Tests:** through `nodetest` over the in-memory KV, one row per refusal and per resolution
  case above; a plan that resolved a principal by name alone fails the `staff` row.
- **Rules:** none of its own beyond §2's.

### T9.6 The apply's commit: marks, refusals and retry

**Subtask T9.6 estimate: 3.5 man-days.**

- **Track:** B. **Depends on:** T9.1, T9.5.
- **Covers:** R4 (the seal), R9, R10 (nothing half-applied), R11 (the create-only case), R15,
  R16, R17, R18, R21, R23, R24, R25.
- **Deliverables:** `provision_apply.go`: `(*Server).Provision(ctx, file, actor) (Report, error)`
  (D2), built unexported as `provision` until T9.8 calls it (`decision:` at it). Inside one `Write` (D5) it reads the source record and refuses another source's record
  (R23), a lower revision (R24) and the same revision with another hash (R25), and treats the same
  revision and hash as no change (D15); builds T9.5's plan; creates or replaces each item that
  differs, marking it with the source, revision and hash; seals each secret whose value changed
  (D13); writes `identity.ntlm` through its rule (R15); records the source's revision and hash; and
  commits one audit record per record written, the first in `Audit` and the rest in `More` (R16).
  A create-only field whose value differs is left and reported (R21). The `Report` lists what was
  applied and each reported case, consumed by T9.7, T9.8 and T9.9.
- **Acceptance criteria:**
  - a file applied twice writes nothing the second time and raises no generation;
  - a record already in the store under a declared name is replaced and marked;
  - the next revision of the same source replaces the records the last one wrote;
  - an API write committed between the apply's read and its commit makes the apply retry, and is
    not lost;
  - every record written has one audit record in the same commit, its actor the caller's;
  - a file whose plan exceeds the store's transaction limits is refused whole with `too_large`,
    naming the limit.
- **Tests:** through `nodetest` over the in-memory KV: the refusals R23, R24 and R25, the
  idempotent re-apply, the adoption, the create-only report, the concurrent write; on Badger under
  `t.TempDir()`, the commit faulted by `kvtest`'s wrapper after the first record's keys: nothing of
  the file is readable after (rule 8); a file past `Limits` refused with nothing written, and the
  largest file one `Write` commits measured and recorded at the `ponytail:` (O4). A design that owns
  records by hash fails the revision row.
- **Rules:** `decision:` at `Provision` (D2); `ponytail:` at the one `Write` (D5) and at the `env:`
  resolver (D13).

### T9.7 Removal and prune

**Subtask T9.7 estimate: 2.5 man-days.**

- **Track:** B. **Depends on:** T9.6.
- **Covers:** R6 (removal on one node), R11 (refused prune), R26, R27, R28.
- **Deliverables:** in the apply, over `ManagedBy`: a record the source marks and the file no longer
  declares loses its mark (R26), or with `prune: true` is deleted through its kind's delete core, a
  share through `DeleteShare` with `prune_snapshots`'s disposition, a user or group through its
  deletion's mark, its secrets' sealed versions kept as the API's delete keeps them (R27, D13;
`ponytail:` at `removeUndeclared`); only the applying node's
  node-scoped records are touched (D14); a share `being removed` or `retired` counts as deleted; a
  prune the API refuses leaves the record managed and is reported (R28).
- **Acceptance criteria:**
  - a record removed from a file without `prune` reads back unmanaged and an API write to it is
    accepted;
  - with `prune: true` a share's removal starts, and once the runner ends it the share is gone; one
    the delete refuses stays managed, the reload is not refused, and the report names the share and
    the refusal.
- **Tests:** through `nodetest`, the runner driving the removal to its end; a reload during a
  removal applies nothing to the share.

### T9.8 The apply at start, its report, series and condition

**Subtask T9.8 estimate: 2.5 man-days.**

- **Track:** B. **Depends on:** T9.6.
- **Covers:** R1, R8 (at restart), R10 (at start), R12, R13, R14 (the report), R16 (the host
  actor), R24 (at restart), R34, R35, R36.
- **Deliverables:** `provisioning.file` in `pkg/bootstrap`, a clean absolute path, unset by
  default, with its row in RFC 13 Appendix C and `docs/guide/configuration.md`'s key table;
  `internal/node/provision.go`: at the top of start step 4 (`readRecords`), before the counters, the
  shares and `apply` are read, the node reads the file when the key is set and calls `Provision`
  with the host as actor; a refused file stops the start with the refusal's error. A prune's
  removals commit their mark there and the runner drives them once it starts, as an API delete's
  (R13). The node keeps the last applied source, revision and hash in memory and puts them in every
  status write (`NodeStatus.Provisioned`); after every apply it sets the gauge, counts a refusal by
  D7's reason, and raises or clears `provisioning_refused`.
- **Acceptance criteria:**
  - a node with a refused file does not start, and no record changed;
  - a restart over a store where a grant's undeclared user was deleted through the API refuses the
    start `unresolved`, naming the user;
  - with `identity.directory.realm` recorded, a file declaring a new user whose Kerberos name is in
    that realm refuses the start with `unavailable`, naming the user and the directory, in `unit`,
    where no directory runs; the same item applied by a reload once the node serves is the
    integration tier's, against the real directory RFC 18's plan's integration tests run (rule 8);
  - a node with a valid file starts with every component holding the file's settings from its first
    `Apply`;
  - `GET /nodes/{id}` shows the applied source, revision and hash, and the last applied one after a
    refused reload; the series carry no record or secret label;
  - the audit records of a start's apply name the host as actor, the file's path and the revision.
- **Tests:** a start over a refused file asserts the start's error and an unchanged store; a
  setting declared in the file is asserted as the running component's value, not the record's
  (rule 5); a restart over the same Badger directory with the file's revision lowered is refused
  as stale.

### T9.9 The reload: route, operation, signal and CLI

**Subtask T9.9 estimate: 2.5 man-days.**

- **Track:** B. **Depends on:** T9.8.
- **Covers:** R10 (on reload), R14 (the triggers), R30, R31, R32, R33.
- **Deliverables:** `apiv1.OpReloadProvisioning` (`node.reload-provisioning`); `POST
  /nodes/{id}:reload-provisioning`, `admin`, `202` with the operation's `Location`; the runner's
  step row in `internal/node/node.go`, which reads the file, calls `Provision` with the caller as
  actor and records the outcome, a rerun idempotent by D15; `SIGHUP` in `dfs start`, applying at
  once with the host as actor, under the lock the step takes (D8); `dfsctl node reload-provisioning
  <node> [--wait]`; `docs/guide/cli.md` and `openapi.json` regenerated.
- **Acceptance criteria:**
  - an operator's call is refused `403`; an admin's starts an operation that ends `succeeded`, or
    `failed` carrying the refusal's problem, every record unchanged;
  - a second call while one runs answers `409` `operation_running`; `:cancel` answers `409`
    `not_cancellable`;
  - the node killed after the apply commits and before the operation's end, restarted, resumes the
    operation, which succeeds without applying again.
- **Tests:** through `nodetest`: the route's roles, the operation's two ends, the one-per-target
  refusal; the crash row restarts the node over the same Badger directory; `SIGHUP` delivered to a
  `dfs start` child process applies a changed file, read through the API and the audit's host
  actor; the CLI's row in `clisuite`.
- **Rules:** RFC 13 §2.4's `ponytail:` (no watch) at the reload's entry; D8's `decision:` at the
  `SIGHUP` handler.

### T9.10 RFC 13 §9's provisioning rows, and the guide

**Subtask T9.10 estimate: 3.5 man-days.**

- **Track:** B. **Depends on:** T9.7, T9.9.
- **Covers:** R37, R38, R39, R40, R41.
- **Deliverables:** `internal/node/provision_test.go`: the five rows, each through the API against
  the node `node.New` builds, signed in as an admin, with E7's harness; the guide's section in
  `docs/guide/configuration.md`, with an example file declaring a remote store, a namespace, a
  share, a grant and a setting, how to reload it, and that a file declares every record it refers
  to (O10).
- **Acceptance criteria:**
  - the five rows pass in `unit`, in their single-node parts (§1.2);
  - the guide's example file is decoded by a test, so the guide cannot drift from the shape.
- **Tests:** the rows themselves; "§2.4 source, not hash" fails a design owning records by hash,
  and "§2.4 system fields"' `:quiesce` step fails one refusing every write to a managed record,
  each named in a comment.

## 7. Order of work

```mermaid
flowchart TD
  T9_1["T9.1 Mark and source record"]
  T9_1 --> T9_2["T9.2 API refuses managed writes"]
  T9_2 --> T9_3["T9.3 Write cores over one tx"]
  T9_4["T9.4 File decoder and hash"]
  T9_3 & T9_4 --> T9_5["T9.5 Plan: resolution, judging"]
  T9_1 & T9_5 --> T9_6["T9.6 Commit, refusals, retry"]
  T9_6 --> C1(["after T9.6: a file applies through the API"])
  T9_6 --> T9_7["T9.7 Removal and prune"]
  T9_6 --> T9_8["T9.8 Apply at start, report, series"]
  T9_8 --> T9_9["T9.9 Reload: route, runner, signal, CLI"]
  T9_9 --> C2(["after T9.9: a reload works end to end"])
  T9_7 & T9_9 --> T9_10["T9.10 RFC 13 §9 rows, guide"]
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
  class C1,C2 sync
```

T9.1 and T9.4 wait on nothing and can start at once. T9.7 and T9.8 can run in parallel after T9.6.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T9.1, T9.2 | 8 | — | the mark and the API's refusal, their first consumer |
| 2 | T9.3 | 3 | PR 1 | the routes' cores split out, every route test unchanged |
| 3 | T9.4 | 3 | — | the decoder alone, a pure function and its fuzz target |
| 4 | T9.5, T9.6, T9.7 | 9 | PRs 2 and 3 | the whole apply: plan, one transaction, removal and prune |
| 5 | T9.8, T9.9, T9.10 | 8.5 | PR 4 | the triggers, the report and the rows that run through them |

PRs 1 and 3 can be open together. A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **O1. Where the marks live — decided (the user, 2026-12-10).** Amended in this epic's breakdown
  pull request: RFC 16 §2.3's `Managed`, `ProvisionSource`, `Retired` and `NodeStatus.Provisioned`,
  §3's `WriteMeta.More` and `ControlPlaneTx` methods, §4.2's `PV‖source`, `PV‖source‖kind‖name` and
  `RT‖kind‖name`, and RFC 23 §2.4's and §3.6's text (D11). `Retired` is RFC 27's to build (§1.2).
- **O2. The gauge's name — decided.** RFC 13 §8 now names RFC 25's
  `config_provisioning_applied_timestamp_seconds`, and RFC 25 §11's applied row is dropped (D6).
- **O3. The audit actor of an apply no call started — decided.** The host, as for the break-glass
  reset, its request naming the file's path and the source's name and revision: RFC 23 §6 and RFC
  16 §2.3's `AuditRecord` amended (R16). So `SIGHUP` applies at once rather than as an operation
  (D8).
- **O4. The size of one transaction — open, a measurement.** D5 refuses a file that exceeds the
  store's transaction limits, and T9.6's tests cover that refusal. RFC 23 §13 item 2 imagines a
  reload of 10⁴ shares; whether that fits one Badger transaction, with one audit record per record,
  is unmeasured. T9.6 measures the largest file one `Write` commits and records it at the
  `ponytail:`.
- **O5. Netgroups, export policies and memberships — decided:** out for v1.0-rc, as RFC 13 §2.4's
  list has it (D10).
- **O6. The file's key names — decided:** `source` and `revision`, named in RFC 13 §2.4 beside
  `prune` and `prune_snapshots` (D3).
- **O7. How one item names another — decided (the user, 2026-12-10).** By declaring name: RFC 13
  §2.4 says each kind is keyed by name, items refer to each other by name, a principal with its
  kind, the apply resolves the names inside its transaction, and an unresolved name, a directory
  principal not yet resolved among them, refuses the file (R2, R8, D3).
- **O8. RFC 13 §9's "§2.4 provisioning" row — decided.** The row removes one share without
  `prune`, which stays unmanaged, and another with `prune: true` set in the same edit, which is gone
  once its removal ends (R37).
- **O9. What a start cannot apply yet — decided.** RFC 23 §2.2 step 4 says such an item refuses the
  whole file and the start stops naming the item and the component it waits for, and how the
  operator recovers (R13, D7's `unavailable`).
- **O10. A referent removed through the API — decided (the user, 2026-12-10).** A reference to a
  record the file does not declare that no longer resolves refuses the whole file, and the start or
  reload names the missing record; RFC 13 §2.4 says so and that an operator declares what the file
  refers to (R8). The guide in T9.10 says it too.
- **The figure least certain** is T9.3's, since how much of each kind's handler splits cleanly
  from its `request` is not known until it is tried.
