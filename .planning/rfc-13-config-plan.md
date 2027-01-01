# RFC 13 — configuration v2: implementation plan

**Scope.** [RFC 13, configuration](../docs/internals/rfcs/rfc-13-configuration.md), its lifecycle on one node:
- the host's bootstrap, its loading and the node's identity;
- settings records, their scopes and the effective value across an override;
- validation, done twice by one rule set, and the bound-setting refusal;
- the binding classes, as a library the node's reconcile calls;
- the single-node version gate;
- sealed secrets, their versions and their rotation;
- RFC 13 §8's series.

What each setting means, its default and its validator stay with the component that reads it
(RFC 13 §1.1). This plan builds the machinery every component declares into, and is its one owner:
RFC 23's and RFC 18's plans consume it. Related RFCs, with how far each is in scope:

- **Only the parts RFC 13 cannot work without:**
  - [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md): the `Setting` and `Secret` records, the settings
    generation, the installation's active versions and a node's ranges (§2.3, §3,
    §4.6).
- **Constraints only:**
  - [RFC 23](../docs/internals/rfcs/rfc-23-control-plane.md) and its plan (#4050): the node, its reconcile, its
    node-status records, the API's settings routes and `dfs init` are that plan's, and call this
    one;
  - [RFC 18](../docs/internals/rfcs/rfc-18-identity.md) and its plan: identity reads sealed NT hashes, keytabs and
    the machine password, and declares the `identity.*` section;
  - [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md): `pkg/adapter/settings` is the template every section
    follows;
  - [RFC 25](../docs/internals/rfcs/rfc-25-observability.md): RFC 13 §8's series.
- **Out:**
  - the provisioning file (RFC 13 §2.4), which RFC 23's plan builds as its epic 9, and the
    backup location's record (RFC 13 §2.5, with RFC 26);
  - the scratch paths of RFC 13 §2.2, whose readers are not built yet;
  - the namespace key table (RFC 13 §7's material bullets, RFC 5's);
  - a change of a store's endpoint or credential, refused until it can be proven (D9);
  - the call that raises an active version (RFC 13 §5.5), while each format has one version;
  - the cluster rules (RFC 13 §5's two-step restart value, §5.4 and §5.5 across nodes).

**Tracks.** A, B and C, with no owner.

**Programme.** #3119, route B, on `feat/storage-v2`, and the v1.0-rc MVP issue #4053; roadmap epic
#3984. It owns the bootstrap, settings and secrets pieces RFC 23's plan had first placed in its
epics 1 to 4; that plan now consumes them (its D6, D10 and O11), and RFC 18's plan waits on its
secrets.

**Divergence from the planning skill.** There is no test-foundations epic, by the user's standing
decision for these plans. The leak check (`internal/prof`) and the KV fault wrapper (`pkg/metadata/kv/kvtest`) exist. The §1.5 instruction, copied
verbatim, says epic issues exist before "E2's pull request": that is the skill's red-suite epic,
which this plan does not have, so the clause binds no epic here.

**Naming.** v1 is today's configuration:
- `pkg/config`'s full server file and its environment overrides;
- the v1 control plane's settings tables, which RFC 23's plan deletes;
- `pkg/block/middleware/encryption/keyprovider` where it sits.

v2 is RFC 13's lifecycle. No user-visible name carries a version.

**Transition policy.** Fresh installs only (#3119, route B). A v1 key in the host file is refused at
start and names the record that replaced it.

**Defaults used from the skill's inputs:**
- output path: `.planning/rfc-13-config-plan.md`;
- dashboards: none.

**RFC amendments in this pull request.** The user agreed to A1:
- **A1. `identity.directory` is written by `admin` only, the whole record, its first value
  included** (RFC 13 Appendix B's `identity.directory` row, O9). An `operator` may otherwise keep
  the existing, correctly owned bind-credential reference, point the address at their own host and
  the trust roots at their own CA, and receive the credential; TLS does not help when they supplied
  the roots. With no domain controller address set, the realm chooses the controllers through DNS
  service records, and the base and name attributes choose which entry a name maps to, so every
  field of the record is admin's, as `identity.oidc` is. The row's text is the RFC 18 plan's pull request's, word for
  word, which carries this clause too, so the two merge cleanly in either order.
- **A2. RFC 13 §7 names the provider's full surface**: one `SecretProvider` block declares the
  built-in provider's methods, `Resolve`, `Seal`, `Versions`, `Prune` and `Delete` with their kind
  and owner and `Seal` with its `Meta`, followed by `Meta` and `Version`. `Seal` returns the sealed
  `Secret` unwritten, and its caller commits it with `ControlPlaneTx.PutSecret` inside its own
  audited `Write` (§4.4), so a secret's change commits with its audit record or not at all
  (RFC 23 §6); RFC 16 is unchanged. So the surface the RFC 18 plan's O9 freezes lives in the RFC
  rather than only here.

The amendments this plan relies on land with the plans that need them:
- the adapter `port` row and the `node-id` files, in #4050;
- a settings delete with `expect`, on `ControlPlane` and `ControlPlaneTx`, and the `Secret` view
  with its kind and owner (D10), in RFC 16 §3, in #4050, which edits that block;
- `identity.netbios_name` and its refusal of the directory's NetBIOS domain, the directory record's
  fields (its domain controller address and DNS server among them), the two secret references on
  a user, and `Secret`'s `KeyVersion` and `HandedOver` (RFC 16 §2.3), in the RFC 18 plan's pull
  request (#4058), which merges after this one (O7): until it does, this plan names them ahead of
  the RFC, and A1's row is carried by both.

## 1. Introduction

### 1.1 What we are building

RFC 13's "Start here" describes the result:
- a host file holds only the bootstrap;
- every setting is a record in the metadata store;
- a change is validated where it is written and again where it is used, and takes effect as its
  class says;
- no secret value is ever a setting.

What replaces what:

| v1 | v2 | Fate |
| --- | --- | --- |
| `pkg/config` (full server file, environment overrides, warnings on unknown keys) | `pkg/bootstrap`, the bootstrap only, unknown keys refused (D8) | stripped by RFC 23's plan's epic 1; renamed in epic 1, finished in epic 2 |
| `pkg/config/renamed_keys.go` (renamed keys refused; other unknown keys only warned) | the refused v1 keys, each naming its replacement (RFC 13 Appendix C's table): `database.*` (dropped: the metadata store is the control plane's database), `metadata.badger.*_cache_mb` (dropped), `controlplane.*` (its `port` and `tls` naming the bootstrap's API listen address and TLS, RFC 13 §2.2), `admin.*`, `kerberos.*`, `ldap.*`, `identity.*` (`machine_sid` included), `gc.*`, `snapshot.*`, `integrity.*`, `metadata.*` but the keys of Appendix C's metadata block, `blockstore.*`, the journal path naming `journals` and its five tunables dropped, `metrics.*` (the bootstrap's metrics listen address), `shutdown_timeout` (`adapters.<protocol>.drain_timeout`), and their `DITTOFS_*` forms; an upper-case `logging.level` (`use debug`) and a bare-integer `logging.rotation.max_size` (a size carries its unit) are values of keys v2 keeps, refused by the typed decode, not table rows | reworked in epic 2 |
| `pkg/metadata/kvstore/settings.go` (`Settings`, `PutSetting`, `CFGGEN`, `Setting.Schema`) | the same, with a delete and a newer schema refused; `expect` is RFC 23's plan's (its epics 1 and 2). The read across every scope, in pages from a `SettingKey` (RFC 23 §2.1), is `Nodes.AllSettings`, built by RFC 23's plan's epic 2 (D7) and nowhere else | extended in epic 3 |
| `KindSEC` reserved, no code | `Secret` records with versions and sealing | built in epic 4 |
| `pkg/block/middleware/encryption/keyprovider` | `pkg/keyprovider`, unchanged | moved in epic 1 (D5) |

**Dependency limits.** Sealing uses `keyprovider` (AES-256-GCM, key IDs, retired keys, a local key
file or KMIP) unchanged. A component's settings struct and validator live in that component's own
leaf settings package.

### 1.2 How the plan is organised

- Epic 1 declares the surface and renames `pkg/config` to `pkg/bootstrap`.
- Three middle epics on three tracks:
  - Track A: the bootstrap, the node identity and the version gate;
  - Track B: settings, validation and classes;
  - Track C: secrets.
- The integration epic wires the library into RFC 23's node and API, once they exist (S3).
- The E2E green epic runs RFC 13 §9's single-node rows end to end, once `dfs init` exists (S4).

RFC 13's suites paragraph puts its single-node rows in `unit`, and the rows needing a backup
location's lock in `integration`, which are out. No suite keeps a `known.yaml`, so each test lands
green with the epic that makes it pass.

### 1.3 What epic 1 must deliver

- **`pkg/bootstrap`**, renamed from what RFC 23's plan's epic 1 leaves of `pkg/config`, with RFC 13
  §2.2's facts (but its scratch paths) as `Bootstrap`'s fields, and its loader's signature.
- **`pkg/bootstrap`'s node identity:** `NodeID`, `InitNodeID` and `WriteMissingNodeIDs`.
- **`pkg/settings`' types:**
  - the binding classes;
  - a section, declared from a component's typed settings with its scope, its override, a class
    per key, and its options (write role, required keys, the thing a "per *thing*" scope is per,
    and the secret references it holds with their kind);
  - the table, the snapshot, `Read`, `Get`, `Diff` and `Keep`;
  - the write-path check, its `Put` and `Delete` writes, and its errors; `Check` itself, which takes the
    `ControlPlaneTx` that RFC 16 §3 declares and RFC 23's T2.4 built (§3.2). Whether the scope holds
    content is an input to the check, which its caller reads in the write's transaction, so
    `pkg/settings` declares no store interface.
- **`pkg/secrets`' provider:** RFC 13 §7's `SecretProvider`, as A2 completes it: `Seal` with its kind, role, owner and
  `Meta` (a machine password's `KeyVersion` and `HandedOver`), returning the sealed `Secret` for
  its caller's `Write` to commit, `Resolve` with the kind, role and
  owner its caller expects, `Versions`, which opens every version still held as a `Version` with its
  number and `Meta`, `Prune` and `Delete` with the kind and owner they check, and the package's own errors. These are what the RFC 18
  plan's O9 asks for.
- **The kvstore views' signatures:** the settings delete and secrets, and the `SettingKey` and `SettingsReader` types `settings.Read` takes (the read itself is RFC 23's epic 2's `Nodes.AllSettings`).

It declares no internal interface. `keyprovider.KeyProvider` already exists.

### 1.4 The test catalogue and its components

There is no test-foundations epic (see the header).

**The catalogue.** RFC 13 §9's rows, each landing in the epic named under its **Done when:** line.
Out of scope, each named in O1:
- the provisioning file's rows, which RFC 23's plan's epic 9 runs, and the backup location's rows;
- the cluster rows;
- "§2.2 scratch paths";
- "§5.2 same content" and "§5.2 backup location credential";
- "§7 rotation"'s wrapping-key half, which needs the reseal pass (§4.3);
- the namespace key rows: "§7 namespace keys", "§7 chunk-ID key", "§7 key table" and "§5.1 encryption bound";
- the engine's and the remote tier's own validator rows: "§5.3 recorded" and "§6 block target range";
- "§5 adapter port", which needs a serving adapter and the rebuild RFC 20's plan's epic 7 builds;
- "§2.2 explicit initialisation"'s recovery-import clause, which needs RFC 26.

**Scenarios from other sources:**
- a v1 key in the host file refuses the start and names its replacement (#3119, route B), in epic 2;
- a key in the node's table missing from Appendix B fails a unit test (D3), in epic 5;
- a live setting written through the API reaches the component that reads it, and a restart-class
  one lands in the restart-pending set (RFC 23 §2.4), in epic 5.

**The known-failure mechanism.** None.

**The test components:**
- the leak check;
- `kvtest`'s fault wrapper, for a commit that fails after a secret is sealed;
- `keyprovider`'s local provider, which is real, over two key files, one per role.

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


1. **Independent unit tests.** Each epic carries its own unit tests. They build on the leak check,
   `kvtest`'s fault wrapper, `keyprovider`'s local provider over key files under `t.TempDir()`, the
   implementation of an epic they depend on once it has landed, and only the test doubles
   `CLAUDE.md`'s "Writing tests" allows: the in-memory KV that RFC 16's KV suite holds, and an
   injected clock. Epic 1 declares no internal interface for a test to stand in for (§1.3).
2. **Fuzz every decoder of untrusted bytes** (`CLAUDE.md`, "Writing tests", the Fuzz paragraph,
   which states the property). For this RFC:
   - the bootstrap file;
   - the `node-id` file;
   - a setting's value, decoded strictly over its section's defaults;
   - the `Secret` record's codec and the sealed envelope.
3. **Observability follows RFC 25.** Each epic owns the series of RFC 13 §8 for what it builds:
   - settings: `config_refused_total` and `config_bound_refusals_total`. RFC 13 §8's
     `config_generation_lag_seconds{kind}` is not this plan's: RFC 23's node exports it from the
     positions it reconciles, beside its `config_generation_behind` condition (RFC 23's epic 3,
     R33);
   - secrets: `config_secrets_behind`, recorded by epic 5's reconcile, the one place that knows
     which versions this node holds;
   - versions: `format_active_version`, `format_supported_min`, `format_supported_max`.

   The provisioning series are RFC 23's plan's epic 9's, with the file. No label carries a record or a secret (RFC 13
   §8). No exception applies.
4. **Profiling.** Every test runs under the leak check, and fails on a goroutine, descriptor or heap
   growth left behind. RFC 13 names no allocation budget, so there is no allocations-per-operation
   assertion.
5. **Public interface and internals** (`CLAUDE.md`, "Verifying a change"). Tests cover the library
   and the behaviour it enables, under `-race`, at the layer that consumes a value. For example, a
   live change is proven by the component running the new value, not by the snapshot holding it; a
   sealed secret is proven by the other role's key failing to open it.
6. **Known failures shrink** (`CLAUDE.md`, "Writing tests", "By kind"). No suite RFC 13 names keeps
   a `known.yaml`, so no test lands red. Should a later epic register a cell with one, a red test
   that turns green leaves its suite's `known.yaml` in the same change, since RFC 29 §4.7 fails a run
   whose known failure passes.
7. **v2 ignores v1.** Nothing imports v1's server configuration, which RFC 23's plan's epic 1 strips
   first. What stays is kept in place and named:
   - `pkg/config`'s viper loading and its path search, renamed into `pkg/bootstrap`; epic 2 replaces
     its decoder with one strict value codec (epic 1's rule 7, epic 2's D10);
   - `renamed_keys.go`'s `checkRenamedKeys` and its table, extended with the refused keys. It sees
     only the file's keys, so refusing their `DITTOFS_*` forms is new code: a scan of the
     environment;
   - `keyprovider`, moved unchanged.
8. **Real dependencies for properties of those dependencies**, as `CLAUDE.md`'s "Writing tests"
   says. For this RFC:
   - sealing runs on real key files, one per role;
   - "a commit that fails after sealing leaves no secret behind" runs on Badger under `t.TempDir()`,
     with the commit faulted;
   - the node identity's copies are real files in real journal directories.
9. **Code comment conventions** (`CLAUDE.md`, "Code comments"). RFC 13's notes go at the code site
   that implements them: the `decision:` note of §7 (two wrapping keys). D9's refusal carries a
   `decision:` note of its own.
10. **A test must be able to fail** (`CLAUDE.md`, "Writing tests"), and nothing else would catch the
    change it guards: not the compiler, not the diff, not a later epic's tests.
11. **A symbol is exported only if RFC 13's interfaces use it, or a component declares through it.**
    `pkg/bootstrap`, `pkg/settings` and `pkg/secrets` export what the node, the API and each
    component's settings package call. All of it is frozen at S1,
    `Check` included (§3.2).
12. **Each subtask creates only what it declares.** No empty package and no stub without a caller.
    A package, an option or a test helper lands with its first consumer.

## 2. Epics at a glance

| # | Epic | Content | Subtasks | Man-days | Track | Blocks |
| --- | --- | --- | --- | --- | --- | --- |
| E1 ⛔ | The configuration surface | `pkg/config` renamed to `pkg/bootstrap`, `Bootstrap` and the node identity's signatures, `pkg/settings`' types, `pkg/secrets`' provider, the kvstore views' signatures | 7 | 8.75 | team | every epic |
| E2 | Bootstrap, node identity and versions | the loader, `--config` and `DITTOFS_CONFIG`, refused v1 keys and environment names, the launchers off refused names, `dfs config` on the bootstrap, the roles flag, the node identity, the single-node version gate, `dfsbench` on `dfs init` | 9 | 19 | A | E5; partly E3; RFC 23's epics 3, 4 and 5 (its X1) |
| E3 | Settings | a delete, sections and the table, required keys, write roles and secret references, the effective value per scope form, the write check for puts and deletes, the bound, D9, secret-reference and format-version refusals, classes and the diff, the series and the reconcile benchmark, the reconcile decoding only the changed scopes | 10 | 23 | B | E5; partly RFC 18's plan's epic 6 |
| E4 | Secrets | `Secret` records with their kind and owner, envelope sealing, `Resolve` against the expected kind, versions, rotation, D9 on the stored kind, pruning against node status, `Delete`'s signature | 8 | 12 | C | E5; partly E3; RFC 18's plan (S2); RFC 23's epics 4 and 5 (its X1) |
| E5 | Integration | the node's table, reconcile per section and the API's settings routes on this library, secrets re-resolved, "§7 rotation", Appendix B's check, RFC 13 §6's port rule, the full reconcile benchmark | 4 | 12.5 | team | E6; partly E3; RFC 23's integration epic (its X3) |
| E6 | E2E green | initialise-if-empty, off by default; the launchers on `dfs init` and the images' `init` as an explicit step, with the first run's certificate and key; RFC 13 §9's single-node rows through the API | 5 | 10 | team | — |
| | **Total** | | **43** | **85.25** | | |

**Plan estimate: 43 subtasks, 85.25 man-days.**

The skill's estimate for RFC 13's 1,221 lines is 3 middle epics (`round(1221 / 400)`), and this plan
has 3.

**Legend.** ⛔ is a blocker. "team" is an epic that belongs to no track. "Partly" means the dependent
epic starts before the blocker lands and needs it for its remaining pieces (§3.3).

## 3. Synchronisation points, blockers and the split

### 3.1 Dependency graph

```mermaid
flowchart TD
  X0(["S0 RFC 23 epic 1 stripped pkg/config"]):::sync --> E1["E1 Configuration surface ⛔"]:::blocker
  E1 --> S1(["S1 configuration surface frozen"]):::sync
  subgraph A["Track A"]
    E2["E2 Bootstrap, node identity and versions"]
  end
  subgraph B["Track B"]
    E3["E3 Settings"]
  end
  subgraph C["Track C"]
    E4["E4 Secrets"]
  end
  S1 --> E2 & E3 & E4
  E2 -. "the binary's registered ranges and the shared strict parser" .-> E3
  R2(["RFC 23 epic 2's Node and NodeStatus records"]):::sync
  R2 -. "Node record, for its ranges" .-> E2
  R2 -. "versions nodes hold" .-> E4
  E4 -. "the move, the record, sealing" .-> S2(["S2 secrets sealed, for RFC 18"]):::sync
  E4 -. "sealed secrets, for two Check tests" .-> E3
  E3 -. "write check, tracked reads" .-> R18(["RFC 18's epic 6"]):::sync
  S3(["S3 RFC 23's node reconciles and its write path exists: its epics 3 and 4"]):::sync
  R2 --> S3
  E2 & E4 --> E5["E5 Integration"]
  E3 -- "all but T3.10's swap" --> E5
  S3 -. "partly" .-> E5
  E5 -. "partly: T3.10's swap waits for T5.2 and T5.3" .-> E3
  E2 -. "X1 in RFC 23's plan: dfs start, dfs init, MakeRuntimeDir" .-> R35(["RFC 23's epics 3, 4 and 5"]):::sync
  E4 -. "X1: pkg/secrets, dfs init's first password" .-> R5(["RFC 23's epics 4 and 5"]):::sync
  S4(["S4 RFC 23's dfs init exists"]):::sync --> E6["E6 E2E green"]
  S4 -. "partly: dfsbench on dfs init" .-> E2
  E5 -. "X3 in RFC 23's plan" .-> R7(["RFC 23's integration epic"]):::sync
  E5 --> E6
  classDef blocker stroke:#c0392b,stroke-width:3px
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

### 3.2 Synchronisation points

- **S0, before this plan.** RFC 23's plan's epic 1 has stripped `pkg/config` of v1's server sections.
  Unblocks epic 1, which renames what is left to `pkg/bootstrap`.
- **S1, the configuration surface frozen.** `pkg/bootstrap`, `pkg/settings` and `pkg/secrets` build
  with stub bodies, with everything a later epic calls: `Load`, `NodeID`, `InitNodeID` and
  `WriteMissingNodeIDs`; `Of` and its options, `Read`, `Get`, `Diff`, `Keep`, the `Put` and
  `Delete` writes; `Seal` with its kind, role, owner and `Meta`, returning the `Secret` unwritten,
  `Resolve` with the expected kind, role and owner, `Versions`, and `Prune` and `Delete` with the
  expected kind and owner; the kvstore views'
  delete and secrets, and `SettingsReader`. `Check` is frozen at S1 too: it takes the `ControlPlaneTx`
  that RFC 16 §3 declares, which RFC 23's T2.4 (#4362) built on `feat/storage-v2` (#4494).
  Unblocks epics 2, 3 and 4; with S2, the RFC 18 plan's epic 2, which
  adds `pkg/secrets` to identity's `Deps`.
- **S2, secrets sealed.** A `Secret` seals, resolves and versions under each role's key. It is
  reached partway through epic 4, once the move, the record and sealing are in; rotation's `Prune`,
  which waits partly on RFC 23's epic 2, does not hold it back. It unblocks the RFC 18 plan's epic 2,
  its first epic that seals: identity's NT hashes, and later its keytab and machine password.
- **S3, outside this plan.** RFC 23's plan's S2 (its epic 3: the node starts and reconciles, with an
  `apply` slot), its epic 2's `Node` and `NodeStatus` records and its epic 4's write path, with a
  slot for `Check`, exist. Unblocks epic 5, which fills both slots; RFC 23's plan calls that X3, and
  its integration epic waits for it. Neither of RFC 23's epics 3 and 4 calls this plan's epic 3, so
  no edge runs from it to them.
- **S4, outside this plan.** RFC 23's plan's `dfs init` exists (its epic 5). Unblocks epic 6, and
  epic 2's last piece, `dfsbench` on `dfs init`; the rest of epic 2 is RFC 23's X1, which `dfs init`
  itself waits on.

### 3.3 Blockers

| Epic | Blocks | Why |
| --- | --- | --- |
| E1 ⛔ | every epic | Every epic builds on the frozen surface. |
| E2, E3 (partly: not T3.10's swap), E4 | E5 | Integration wires all three into the node and the API. |
| E1 | RFC 18's plan's epic 2 (S1) | Identity's `Deps` gain the frozen `pkg/secrets` surface there. |
| E4 | RFC 18's plan's epic 2 (S2) | Identity seals and resolves its secrets here. |
| E3 | RFC 18's plan's epic 6, partly | The NetBIOS cross-check is a tracked read through `Check`; the rest does not wait. Turning `identity.ntlm` back on is refused by #4050's settings route, not by a validator (RFC 18 plan's A13). |
| E4 | E3, partly | Two of `Check`'s tests, D9's credential reference repointed at a freshly sealed `remote credential` and D10's reference to a secret of another kind or owner, need sealed secrets; the rest of E3 does not wait. |
| E5 | E3, partly | T3.10's swap in `walkSettings` and `routeSettings` waits for T5.2 and T5.3 to merge, since they write those calls; the rest of T3.10, and T5.2 and T5.3, do not wait. |
| E2 | E3, partly | The newer-schema refusal and the block format gate read the binary's registered ranges in `pkg/settings/versions.go`, which epic 2's version gate subtask adds; E3's T3.3 imports the shared strict parser epic 2's T2.1 creates; the rest of E3 does not wait. |
| E5 | E6 | E2E green runs the wired server. |
| RFC 23's epic 2 (outside) | E2 and E4, partly | The version gate adds a node's ranges to RFC 23's `Node` record, `WriteMissingNodeIDs` reads RFC 16's `JournalID`, and `Prune` reads the versions a node holds from its `NodeStatus`. Everything else in both epics starts at S1. |
| RFC 23's epics 2, 3 and 4 (outside, S3) | E5, partly | Integration wires this library into RFC 23's reconcile and write path, in the slots those epics leave; the table and D3's check start before (§3.4). |
| E2 | RFC 23's epics 3, 4 and 5 (its X1), partly | `dfs start` reads `pkg/bootstrap` and the node identity, epic 4's local socket needs `MakeRuntimeDir`, and `dfs init` writes the identity; the rest of the three epics starts before. |
| E4 | RFC 23's epics 4 and 5 (its X1), partly | `pkg/secrets` for epic 4's success paths; `dfs init`'s first password and the API's signing key are sealed `Secret` records. |
| E5 | RFC 23's integration epic (its X3) | RFC 23's §12 rows write and reconcile settings through the wired path. |
| RFC 23's epic 5 (outside, S4) | E6; E2, partly | The initialisation and upgrade rows run `dfs init`, and so does `dfsbench`'s backend, epic 2's last piece. |

### 3.4 Splitting the work

- **Track A** takes epic 2 at S1, first of all the middle epics' work, since it is on RFC 23's
  critical path (its X1): `Load` and the node identity come first, then the rest. Once it is done,
  and epic 3's `Of` has landed, it starts epic 5's table and Appendix B check, which need no RFC 23
  piece.
- **Track B** takes epic 3 at S1, the largest.
- **Track C** takes epic 4 at S1. Its S2 is on RFC 18's critical path, and RFC 23's `dfs init`
  waits on it too (X1), so it starts with the move, the record and sealing.
- **The team converges** at epic 1 and at epic 5.

## 4. Implementation decisions

### 4.1 Directory layout

```text
pkg/bootstrap/              renamed from pkg/config: Bootstrap, Load, refused keys,          E1, E2
                            node identity
cmd/dfs/commands/           dfs start's initialise-if-empty flag, over internal/install     E6
pkg/settings/               sections, table, snapshot, Get, Check, Diff, versions, metrics   E1, E3, E2 (versions)
pkg/secrets/                Provider: Seal, Resolve, Prune, Delete; envelope                 E1, E4
pkg/keyprovider/            moved from pkg/block/middleware/encryption/keyprovider           E1
pkg/metadata/entity/        + Secret; Installation's active versions; ranges on RFC 23's Node E2, E4
pkg/metadata/kvstore/       settings: delete, newer schema refused;                         E3, E4
                            secrets (SEC)
internal/node/settings.go   the one settings table, naming every declared section           E5
internal/configunits/       the shared strict size and duration parser                      E2 (T2.1), E3
```

### 4.2 Decisions

**D1. A setting is one record per key.** There is one `Setting` record per (scope, key), as kvstore
has today and as RFC 23's plan's generic `setting` command of `dfsctl` assumes. A component's typed
settings are decoded from its rows over its defaults. This is the user's decision.
- **Prior art (from memory).** CockroachDB's `system.settings` and Consul's KV hold one row per key.
- **Applied by** epic 3.

**D2. A component declares its section; the node lists them in one table.** Each component's leaf
settings package exports its typed struct, its defaults and `Validate`. `internal/node` holds one
`settings.Table` literal naming each section with its scope, its override and a class per key. The
API's write check and reconcile both read that table. This is the user's decision.
- **Prior art (from memory).** CockroachDB registers settings from `init()`; the table here does
  the same job with no global state.
- **Applied by** epics 3 and 5.

**D3. Appendix B is checked against the table.** A unit test parses RFC 13 Appendix B and compares
it with the node's table, by key, scope, class and write role. A key declared in the table that Appendix B lacks,
or holds with another scope, class or write role, fails it: a row whose cell says "written by
`admin` only" must be declared `WriteRole(auth.Admin)`, so a section that forgets it, defaulting to
`operator`, fails the test rather than letting an `operator` write `identity.directory` or
`api.oidc_role_map`. An Appendix B section no component has declared yet
is reported, not failed (O4). It also runs RFC 13 §9's "§3 scope forms" row.
- **Prior art.** None found.
- **Applied by** epic 5.

**D4. A secret is sealed as an envelope.** Each version gets a fresh data key, which seals the value
with AES-GCM, using the role, the kind, the owner, the reference, the version and a machine
password's `HandedOver` mark (RFC 16 §2.3) as additional data, each field, and each part of the
owner (`Record.Kind`, `Record.ID`, the scope's tag and ID, `Key`), length-prefixed, so two owners
whose parts concatenate to the same bytes still differ. The role
follows from the kind (RFC 13 §7's table): `Seal` refuses a pair that does not match, so an NT hash
cannot be sealed under `storage`. `keyprovider` wraps that data key under the role's key. A sealed
value moved onto another record, role, kind, owner or version, or with its mark flipped, fails to
open. A machine password's `KeyVersion` is written with the version, outside the additional data,
and never changed (the RFC 18 plan's A10). This is the user's decision.
- **Prior art (from memory).** Vault's barrier binds each entry to its path the same way.
- **Applied by** epic 4.

**D5. `keyprovider` moves to `pkg/keyprovider`** in epic 1, unchanged but for the move, so secrets and the
transform chain share it without one importing the other's middleware tree. Its importers on
`feat/storage-v2` move with it:
- `pkg/block/middleware/encryption/decorator.go`, `decorator_test.go` and `policy.go`;
- `pkg/block/middleware/encryption/README.md`, whose relative `keyprovider/` link breaks;
- `pkg/block/middleware/ordering_test.go`;
- `docs/guide/encryption.md` and `docs/internals/encryption-design.md`;
- `test/scenarios/12-smb-encryption-roundtrip-s.sh`;
- `test/harness/run/gojson_test.go`, which holds the path as a string, so no compiler catches it.

The v1 runtime's importers go with RFC 23's plan's epic 1.
- **Prior art.** None found.
- **Applied by** epic 1.

**D6. Secrets are their own package, `pkg/secrets`,** beside `pkg/settings`. A component that holds
a secret reference imports only it. Neither package imports the other: `pkg/secrets` has its own
`ErrUnproven` for D9's refusal at `Seal`, and the API maps it and `pkg/settings`' to one answer.
- **Prior art (from memory).** Kubernetes keeps Secrets apart from ConfigMaps.
- **Applied by** epic 4.

**D7. The bootstrap file keeps its path,** `$XDG_CONFIG_HOME/dittofs/config.yaml` when that is
set, else `~/.config/dittofs/config.yaml`, with `--config`, or
else `DITTOFS_CONFIG`, naming another, through the existing viper loader, renamed into
`pkg/bootstrap`; `DITTOFS_CONFIG` is new code, since nothing reads it today. An unknown key (the
decode's `Metadata.Unused`, refused after the v1 keys among them are named, since `ErrorUnused`
fails before `Unused` is filled), a v1 key (`checkRenamedKeys`), or a `DITTOFS_*`
name that is neither a bootstrap key nor one of the variables read outside viper refuses the start.
The last is a new scan of the environment, since viper reads only the names bound from the struct
and ignores the rest. The variables read outside viper are allowed, by name or by prefix:
- `DITTOFS_CONFIG`, the file's path (RFC 23's plan's D6);
- `DITTOFS_ENCRYPTION_PASSPHRASE`, which `keyprovider`'s local provider reads (§4.3);
- `dfsctl`'s `DITTOFS_PASSWORD`, which a shell that runs both may export;
- the repository's launchers, which a server they start inherits: the prefixes `DITTOFS_TEST_*`
  (`test/harness/env.sh`, `needs`), `DITTOFS_E2E_*` and `DITTOFS_PREPUSH_*` (`dtc` forwards
  these), and the names `DITTOFS_REPO`, `DITTOFS_FDB_CLUSTER_FILE`,
  `DITTOFS_FDB_DIR`, `DITTOFS_MOUNT`, `DITTOFS_RESULTS_DIR`,
  `DITTOFS_KNOWN_FAILURES`, `DITTOFS_CLIENT_NS`, `DITTOFS_BENCH_DIR` and the Kerberos
  fixture's `DITTOFS_SPN`, `DITTOFS_UID` and `DITTOFS_GID`;
- the ten `DITTOFS_SKIP_*` names the git hooks read, which a developer's shell may export:
  `.githooks/pre-commit`'s eight, `commit-msg`'s `DITTOFS_SKIP_COMMITMSG` and `pre-push`'s
  `DITTOFS_SKIP_PREPUSH`. They are allowed by name, not as a prefix, so a production name such as
  `DITTOFS_SKIP_TLS_VERIFY` cannot hide under one;
- `DITTOFS_OTLP_ENDPOINT`, which `dfs start` reads, a provisional switch for tracing, until the
  start reads the `tracing.endpoint` setting (RFC 25 §6.3).

A key is matched exactly as RFC 13 Appendix C declares it: viper lowercases the keys it reads, so
`Logging.Level` would pass it, and the file is read once more as strict YAML (`yaml.v3` with
`KnownFields(true)`) to refuse a key that differs only in case, naming the declared one.

Kubernetes' service links are allowed by name and value together, since the scan of the repository
cannot see them. A pod gets, for every Service in its namespace, `<SVC>_SERVICE_HOST`,
`<SVC>_SERVICE_PORT[_<name>]`, `<SVC>_PORT` and `<SVC>_PORT_<n>_<PROTO>[_ADDR|_PORT|_PROTO]`, but
none for a headless Service (`ClusterIP: None`). The operator creates `<cr>-api`, `<cr>-metrics`,
one `<cr>-adapter-<type>` per adapter, which a pod started after it gets, and `<cr>-headless`,
which is headless (`k8s/dittofs-operator/pkg/resources/service.go`), so a CR named `dittofs`, as
`docs/guide/install.md`'s example is, gives every pod `DITTOFS_METRICS_PORT=tcp://<ip>:9090`. The
operator's own Services land there too: it installs into namespace `dittofs` with
`namePrefix: dittofs-operator-` (`k8s/dittofs-operator/config/default/kustomization.yaml`), where
the samples put the CR, so its `controller-manager-metrics-service` gives every pod
`DITTOFS_OPERATOR_CONTROLLER_MANAGER_METRICS_SERVICE_PORT=tcp://<ip>:8443`. The forms overlap: that
name is both a `_PORT` name and a `_SERVICE_PORT` one, as is any Service named `dittofs-…-service`.
A name of one of those forms is ignored while its value has the shape of any form the name parses
as: a `_PORT` or
`_PORT_<n>_<PROTO>` name `tcp://`, `udp://` or `sctp://` then an IP, an IPv6 one in brackets
(`tcp://[fd00::a]:9090`), and a port, an `_ADDR` or `_SERVICE_HOST` an IP, IPv6 bare, a `_PORT_<n>_<PROTO>_PORT` or `_SERVICE_PORT*` a port number, a `_PROTO`
one of `tcp`, `udp` and `sctp`. A refused v1 name holding a link's value is the link and is
ignored, since v1 never read a URL there; with any other value it refuses, naming its replacement,
a setting's name of those forms refuses as a setting, and any other `DITTOFS_*` name of those forms whose value is not a link's refuses as unknown, so a
misspelled `DITTOFS_…_PORT` is never let through by its name. A bootstrap key wins over an allowed prefix: a future key under `DITTOFS_TEST_*` is read as the key,
never ignored as a launcher's. `DITTOFS_LOGGING_LEVEL`, which `dfsbench` sets, is the bootstrap's log
level (RFC 13 §2.2), so it stays a bootstrap key.

The list cannot drift. An epic 2 test scans the repository by content, not by extension, every file
outside `_test.go` that holds a `DITTOFS_` name (Go, shell with or without a `.sh`, Compose,
`docker/`, and Markdown but `docs/internals/`, `.planning/` and `CHANGELOG.md`, which name v1's variables on
purpose), and fails on a name that is neither a bootstrap key nor allowed, nor one of the names only tests and scripts read, which the test lists and `dfs start` never reads, so a guide such as
`README.md` or `docs/guide/` that still tells a user to set a refused variable fails it and epic 2
corrects it. It exempts a bare
`DITTOFS_` prefix literal (its own, `checkEnviron`'s, the fixture's), `renamed_keys.go`'s
refusal table, which names the refused forms on purpose, `test/harness/bin/dtc`'s forward pattern, whose
`DITTOFS_SKIP_` forwards the hooks' ten names into its container, and `k8s/dittofs-operator/`, a module of its own that
RFC 23's plan's O4 moves (below). The rule for launchers is the same scan:
**every launcher in the repository drops, in epic 2, each name the scan refuses**, whichever file
holds it, so no list of files is kept. Among them today are `DITTOFS_CONTROLPLANE_SECRET`,
`DITTOFS_ADMIN_INITIAL_PASSWORD` (`docker-compose.yml`, `docker/`, `dfsbench`'s backend,
`bench/ditto/night.sh`, `scripts/setup-dittofs-demo.sh`, `test/scenarios/lib/tools/dfs-server`,
`test/posix/setup-posix.sh`, the NLM interop script, and in Go `test/harness/fixture` and
`test/e2e/helpers`), v1's `DITTOFS_GC_*` and `DITTOFS_BLOCKSTORE_JOURNAL_CHUNK_SIZE`
(`test/scenarios/57-smb-2shares-compaction-l.sh`) and `test/posix/setup-posix.sh`'s
`DITTOFS_DATABASE_SQLITE_PATH` and `DITTOFS_CACHE_PATH`. Epic 2 lands after RFC 23's plan's epic 1
(S0, through epic 1), which owns the fixture and the e2e helpers and leaves them to it. The
operator is its own module, outside the test; it still sets v1's `DITTOFS_DATABASE_*`,
`DITTOFS_LDAP_*`, `DITTOFS_CONTROLPLANE_SECRET`, `DITTOFS_ADMIN_INITIAL_PASSWORD` and
`DITTOFS_KERBEROS_MACHINE_ACCOUNT_SECRET` (`dittoserver_controller.go`), which now refuse the
start, and moving it is RFC 23's plan's O4.

`dfsbench` comes back first, so v2 is measured against v1 as early as it can be: epic 2 ends by
starting its backend through `dfs init` and `dfs start`, once RFC 23's plan has `dfs init` (S4).
Epic 6 starts `docker-compose.yml`, `docker/`, `bench/ditto/night.sh`,
`scripts/setup-dittofs-demo.sh` and the NLM interop script the same way. Dropping the first-password name opens
no window of its own: until each is moved, the launchers start no server (RFC 23's plan's D6). This is the user's decision; RFC 23's plan's D6 points here.
- **Prior art (from memory).** etcd and PostgreSQL keep a host file of the same scope.
- **Applied by** epic 2.

**D8. Packages are named after RFC 13's own words.** `pkg/bootstrap` is the host file, what a node
needs before it reaches the store. `pkg/settings` is the records in the store. `pkg/config` goes
away, so "config" no longer names two things. A component's settings package is named `settings`
too, as `pkg/adapter/settings` already is (#4000). This is the user's decision.
- **Prior art.** None found.
- **Applied by** epics 1 and 2.

**D9. A change of a remote store's endpoint, bucket, prefix or credential is refused until it can
be proven.**
RFC 13 §5.2 allows one only once the store's capability check (RFC 4 §4.11) finds the namespace's
claim (RFC 27 §2.1) at the new location. Neither exists on `feat/storage-v2`, and a check without
the claim would pass any reachable bucket, so the change is refused, naming RFC 13 §5.2, and fails
closed. The MVP (#4053) has no remote store, so it loses nothing. Each code site carries a
`decision:` note naming the rule and its overturn: both pieces built.

The refusal sits at both places a change can enter:
- **The endpoint, bucket, prefix and credential reference, at `Check`,** the fields a section's `location:"store"` struct tag marks. This goes past RFC 13 §5.1
  for the bucket and the prefix, which it refuses only while content exists: here they are refused
  with no content too, since a store with none can be deleted and created again. RFC 13 §4.2 lists the
  credential reference with the location, and §5.2 proves a new credential the same way, so
  repointing the reference at a freshly sealed `remote credential` is a change like any other. A
  store location's first value, written when the store is created, has no row at any scope before it, whatever the field's default, and passes. A default here is no old location to prove, since RFC 13 §4.2 makes these fields required with no default; a
  later put, or a delete that changes the effective value, is refused.
- **The credential, at `Seal`.** `Seal` reads the kind off the stored record, never the caller's: a
  record already there with the `remote credential` kind refuses a new version, and a reseal under
  another kind is refused as a kind change. No whole-secret delete exists until RFC 16 §3 gains
  one on `ControlPlaneTx` (§6.1), so delete-then-seal has no way in. When it lands, `Delete`
  refuses a credential a store record still names, read as a tracked read in its caller's audited
  `Write`, the transaction that deletes it, so a concurrent store create conflicts with it. A
  delete on `ControlPlane`, outside a transaction, would skip that read, so none is asked for.
  RFC 13 §7's frozen `Delete` takes no transaction, so it cannot do that: it is kept as it is until
  then, its body returning an error naming RFC 16 §3, never `nil`, and changes with that amendment
  to take the caller's `ControlPlaneTx`, as the delete it wraps does. Nothing calls it before then,
  the RFC 18 plan included, so the change costs no caller. A credential's first version,
  sealed when the store is created, passes; an identity provider's bind credential, a
  `protocol`-role secret of another kind, is not refused.
- **A first credential, through the API, is refused too, until the capability check exists**
  (#5391). The API's credential `PUT` seals each set at a fresh reference, and a credential
  `DELETE` removes the setting naming the old one, so neither `Seal`'s version nor any record
  tells a store's first credential from one set again after a delete. The `PUT` therefore runs
  the capability check on every set, and, the check not being built, refuses every one, failing
  closed. `POST /stores` takes no credential, so until the check is built no remote store holds a
  credential set through the API. The route's `decision:` names that ceiling; it is withdrawn
  with the rest of D9, and the check's claim part then runs only for a store recorded as having
  held a credential.

RFC 23's plan's credential rotation (its epic 3's runner kind) and its proven endpoint (its epic 4)
wait with it, in O1.
- **Prior art.** None found.
- **Applied by** epics 3 (`Check`) and 4 (`Seal`; `Delete` once RFC 16 has its delete, §6.1).

**D10. A reference resolves only to the secret its holder expects.** `Resolve` takes the kind, the
role and the owner from its caller, refuses a record of another kind or owner, and opens the value
with the expected kind and owner in the additional data, so the binding of D4 proves the caller's expectation rather than
echoing the record's own. A section declares each `SecretRef` field with its kind; `Seal` records
the secret's owner, the record or setting key whose field names it; and `Check` refuses a reference
to a secret of another kind or another owner. Without both, an `operator` who may write
`identity.directory` could point its bind credential at the OpenID Connect client secret or a
user's NT hash, aim the address at their own host, and receive the value, which RFC 23 §5.2 forbids
("no route writes a secret by reference alone"). D10 does not stop an `operator` keeping the
correct reference and moving the address and trust roots instead; A1 makes the whole record
admin-only, as D9 fails closed on a store's location.
- **Prior art (from memory).** Vault's policies bind a token to the paths it may read, not to
  whatever path a request names.
- **Applied by** epics 3 (`Check`) and 4 (`Resolve`, the owner).

**D11. A field added, removed or renamed in any section raises the settings format's schema
version, one number across every section, and a release writes the new version only once the
installation's active version allows it.** A strict decode refuses an unknown field and a newer
`Schema` (RFC 13 §2.3), so an older binary would hold a component a newer one's row names: a
rollback is safe only while no such row exists. Until the operator raises the active version
(RFC 13 §5.5), a newer binary keeps writing the older version, without the field, which keeps
RFC 13 §1's promise that a rollback is safe up to the raise. One write is not covered: a field a
newer binary added is a new key under a prefix the older binary declares, so setting it before the
raise makes a rollback refuse that section, until the ledger's refusal of that write (§6.1)
lands. Every section's rows carry the one
version (epic 3's D1), so `Of` needs no option for it and a raise is one event for the settings
format. The price is a wider rollback refusal past the raise: every row the newer binary rewrites
carries the new version, so an older binary refuses every section it rewrote, not only the one
that gained the field. That is accepted, since one bad row still stops only its own section and a
rollback past the raise is already the unsafe case. Until `raise-format` lands, no release renames or
removes a field with rows behind it, since an older row could no longer be read into the current
struct (epic 3's D1). No format has a second
version yet, so the rule costs nothing now: a `decision:` note at `Check` states it, and the raise
call that enforces it is the ledger's (§6.1). A rename of a `SecretRef` field also changes its
secrets' owner, the setting key naming them (D10), and would strand them; none is reachable before
the raise, which carries such a rename as a reseal under the new owner.
- **Prior art (from memory).** CockroachDB gates a new setting's use on its cluster version.
- **Applied by** epic 3, as the note; the enforcement with the raise call.

### 4.3 Knowingly simple implementations

Each carries a `ponytail:` marker at the code site:

- **Reconcile walks every setting when the generation moves, and decodes only what changed.** A walk
  of `CFG` across every scope in pages of 256 per move, through `Nodes.AllSettings` (RFC 23's epic 2,
  D7), restarted in the same pass if `CFGGEN` moved during it (RFC 23 §2.3); only the scopes holding
  a row above `at`, the `CFGGEN` the last published walk was read at (never below the reconciled
  position), a row count that moved or an undecodable row, and a scope the walk no longer sees, are
  decoded and diffed (epic 3's T3.10). T3.9's
  benchmark put the full read and diff past the first trigger, a tenth of the poll period, 100 ms:
  279 ms sparse and 563 ms dense at 10⁴ shares. On a quiet machine (each run started with the
  one-minute load average under 3 on 12 hardware threads, 1.7 to 3.7 during the runs, median of ten
  `-count=1` runs, `GOMAXPROCS=4`) the walk alone takes 47 ms and
  89 ms against 298 ms and 595 ms for the full pass (#5563), so T3.10 decodes
  less instead of adding an index. The ledger's row for the index moved to RFC 16 (§6.1). That pass
  as first built (#7575, before #8306 narrowed its diff), on a laptop with an Intel i5-1235U, took
  107.7 ms with nothing changed and 119.9 ms with one share key changed, in the dense case, over a
  walk of 93.8 ms, so the trigger below has fired and the index is due (#5563).
  - *Ceiling:* the walk, or the pass over nothing or one share key changed, at the settings count of
    10⁴ shares, once per one-second poll while writes keep the generation moving; the trigger
    is the `walk`, `scan_above/none` or `scan_above/one_share_key` case of epic 3's
    `BenchmarkReconcileScan` passing 100 ms (T3.10). Its `scan_above/one_override_key` and `scan_above/every_field` cases rebuild an
    instance of every share the write reaches, a full pass by design, and are reported with no limit;
    epic 5 grows RFC 23's `BenchmarkReconcile` (#4688) with the settings rows and the secrets pass
    and judges the full figure. Every `Secret` write raises the generation too, so a password
    change costs every node one such walk, with nothing to decode.
  - *Upgrade path:* an index by (kind, position) in RFC 16 (RFC 23 §13 item 5). It removes the walk,
    not the copy `Advance` makes of every instance of a section it rebuilds in part, which also grows
    with the shares (#5563).
  - *Epic:* 3 (T3.10).
- **The version gate is one comparison per format.** On one node, a start refuses when an active
  version lies outside the binary's range, and nothing else; a namespace's block format version
  waits with its key (§6.1). No call raises a version, since each format has one so far: a test raises one by writing
  the `Installation` record through kvstore.
  - *Ceiling:* a second node, or a format's second version.
  - *Upgrade path:* the raise call (RFC 13 §5.5), when a format gains a version; its refusal while
    a registered node lags, with RFC 15.
  - *Epic:* 2.
- **The cross-component rule is not built.** RFC 13 §6's example relates `adapters.smb.pending_timeout`
  to `migration.freeze_timeout`, which does not exist yet. RFC 13 §6's port rule is built, in
  epic 5, as code naming its three keys rather than as this rule field.
  - *Ceiling:* none until the second setting exists.
  - *Upgrade path:* a rule field on a section naming the settings it relates.
  - *Epic:* 3, as a marker only.
- **A secret's old version is pruned by its rotation's owner, once its retention ends.** The owner
  calls `Prune`; `Prune` itself reads every registered node's `NodeStatus.Secrets` and drops only
  the versions below the lowest one a node holds, so the owner's word is never trusted (RFC 13 §7's
  "only once every such node reports"). On one node that is this node's report, and
  `config_secrets_behind` counts this node's. Each kind that rotates, and who prunes it:
  - a user's password hash: RFC 23's plan's epic 5 (a password change, `:set-password`), with no
    retention, since nothing reads an old hash;
  - the API's signing key: RFC 23's plan's epic 5, once an access token's lifetime has passed since
    the switch (RFC 23 §5.3);
  - NT hashes, with no retention; a keytab and the machine password, after RFC 18 §3.3's retention:
    the RFC 18 plan (#4058), which rotates them;
  - an identity provider's bind credential, which an `admin` rotates through the API's
    secret-write route, with no retention: epic 5's reconcile, which calls `Prune` on it once
    it has written the version it now holds to `NodeStatus.Secrets`, so on one node the old
    version goes at the next reconcile; the OpenID Connect client secret's: §6.1's row "the
    OpenID Connect client secret's prune and revocation report".

  A node reports in `NodeStatus.Secrets` only the references it keeps resolved: the role keys'
  users, a keytab, the machine password, a bind credential, the OpenID Connect client secret, the
  signing key, a store's credential.
  A user's password and NT hash are resolved per sign-in and never kept, so no node reports them,
  and their owner's `Prune` at the password set drops the old version at once. A node that does not
  report a reference holds no old version of it: one it resolves first after a new version was
  written resolves that version. So `Prune` compares with no generation, and steady writes elsewhere
  never hold it back. `NodeStatus.Secrets` stays at tens of entries, whatever the user count.
  `Prune` raises no `CFGGEN`: nothing resolves a pruned version, so no node needs to read again.

  The owner also makes RFC 13 §7's report that the old credential may be revoked at its service,
  once its prune has dropped that version, as `Versions` no longer lists it, not at the call, for
  each kind that has one: epic 5's reconcile for a bind credential, revoked at
  the directory; for the OpenID Connect client secret, revoked at the identity provider; the RFC 18
  plan for a keytab and the machine password, at the domain. A password hash, an NT hash and the
  signing key have no such service.
  - *Ceiling:* a second node: a node that is down keeps its last report, and holds the prune back.
  - *Upgrade path:* RFC 15's membership decides which nodes count.
  - *Epic:* 4, and 5 for its reconcile's prune of a bind credential; the OpenID Connect client
    secret's is §6.1's row "the OpenID Connect client secret's prune and revocation report".
- **`Resolve` caches nothing.** Each call reads the `Secret` record, a store round trip (one on
  FoundationDB), and unwraps its data key locally: `keyprovider` fetches a KMIP key once at start,
  so no unwrap reaches the network.
  - *Ceiling:* that record read on a per-authentication path; the trigger is RFC 23's plan's epic 5
    sign-in benchmark, whose password check resolves a `Secret`, or the RFC 18 plan's NTLM sign-in,
    which resolves an NT hash, with the read's share past a tenth of their time.
  - *Upgrade path:* a cache of opened values keyed by reference, which reconcile replaces for each
    reference a `Secret` write moved, with the index by (kind, position) §6.1 defers to RFC 16, so a hit reads no record
    (a `SecretRef` names no version, so a key with one would still read the record to learn the
    current one); an entry is dropped when its reference is pruned or deleted. The kinds that
    path resolves are a password hash and an NT hash, which today no node keeps (above), so caching
    them changes two things: a node then reports each cached one in `NodeStatus.Secrets`, which
    grows with the users signed in, and its owner's `Prune` waits for those reports rather than
    dropping the old version at once; and an old password still verifies on a node until its next
    reconcile. So the cached references are reported in records of their own, one per reference,
    not in `NodeStatus`, since a FoundationDB value holds at most 100 kB and the users signed in
    have no bound; and a `decision:` marker at the cache bounds the old-password window by an
    entry's age, past which `Resolve` reads the record again, so a node whose reconcile stalls
    stops verifying the old password.
  - *Epic:* 4.
- **One `CFGGEN` key for every setting and secret write.** Each write raises it in its
  transaction, so writes contend on one key, and each costs every node one reconcile walk.
  - *Ceiling:* the commit rate of epic 4's benchmark, eight concurrent `Seal` and `tx.PutSecret`
    writers on Badger under `t.TempDir()`, in the `manual` tier, run with the `CFGGEN` raise and
    again without it as a baseline, compared by `benchstat` over `-count=10`; reconcile, polling once a second, folds every write of that
    second into one walk. Bulk provisioning of users reaches it first. Reconcile's side of such an
    import is the `scan_above/none` case of epic 3's `BenchmarkReconcileScan`, the empty pass, since a
    password is a `Secret`, which raises `CFGGEN` and writes no `CFG` row; a bulk import of
    share settings is the `scan_above/every_field` case, every share's every field changed, which is reported only, with no
    limit. The trigger is the run with the raise committing under half the baseline's rate.
  - *Upgrade path:* a generation per section, or secrets off `CFGGEN` with their own counter, when
    the trigger fires.
  - *Epic:* 3.
- **No reseal pass.** A role key rotates by making the next key current and keeping the old one in
  `keyprovider`'s retired keys, so every existing secret still opens. "§7 rotation"'s wrapping-key
  half waits with it (O1).
  - *Ceiling:* an old role key can never leave the bootstrap.
  - *Upgrade path:* the reseal pass of RFC 13 §7, when an operator must remove a role key.
  - *Epic:* 4.
- **One passphrase variable for every key file.** `keyprovider`'s local provider reads
  `DITTOFS_ENCRYPTION_PASSPHRASE`, so two roles kept in passphrase-protected files share one.
  - *Ceiling:* two roles cannot have distinct passphrases. The variable is readable in
    `/proc/<pid>/environ`, and nothing checks the bootstrap's or the key files' mode or owner; both
    are `keyprovider`'s today, not new here (§6.1).
  - *Upgrade path:* a per-role passphrase variable in the provider's configuration.
  - *Epic:* 4.

### 4.4 Code sketch

The sketch is illustrative: its signatures come from the cited RFC sections or existing code, and the
epic documents decide the final names.

The start: the host file, the node's identity, then the node RFC 23's plan builds (D7; A2 in #4050).

```go
func start(ctx context.Context, configFlag string) error {
	b, err := bootstrap.Load(configFlag, os.Environ()) // "" is $XDG_CONFIG_HOME/dittofs/config.yaml, else ~/.config/dittofs/config.yaml (D7)
	if err != nil {
		return err
	}
	id, err := bootstrap.NodeID(b) // reads and compares only: every copy, parsed, agrees with the others and with b's key, if any (A2)
	if err != nil {
		return err // no copy and no key, or a copy that differs, refuses; nothing rewrites a copy
	}
	// Node.Start writes a missing copy once New has opened the store, beside a journal the store
	// records at JD‖node‖device: epic 2's WriteMissingNodeIDs, called by RFC 23's plan's start (X1).
	b.Node = id
	n, err := node.New(node.Config{Bootstrap: *b, ...}) // RFC 23 §2.1, #4050's shape
	if err != nil {
		return err
	}
	if err := n.Start(ctx); err != nil { // RFC 23 §2.2's start, then reconcile until Stop; refuses outside the active versions (epic 2, §4.3)
		return err
	}
	<-ctx.Done()
	return n.Stop(context.WithoutCancel(ctx))
}

// pkg/bootstrap, the renamed pkg/config.Load (epic 2).
func Load(path string, environ []string) (*Bootstrap, error) {
	v := viper.New()
	setupViper(v, path, environ) // binds each bootstrap key from environ; no AutomaticEnv, which reads the process (epic 2's D2)
	if _, err := readConfigFile(v); err != nil {
		return nil, err
	}
	if err := checkEnviron(environ); err != nil {
		return nil, err // a DITTOFS_* name that is no bootstrap key: viper never sees it (D7)
	}
	var md mapstructure.Metadata
	var b Bootstrap
	if err := v.Unmarshal(&b, viper.DecodeHook(valueCodec), // epic 2's strict value codec (D10)
		func(dc *mapstructure.DecoderConfig) { dc.WeaklyTypedInput = false; dc.Metadata = &md }); err != nil {
		return nil, err
	}
	if err := checkRenamedKeys(md.Unused); err != nil {
		return nil, err // a v1 key, naming the record that replaced it (transition policy)
	}
	if len(md.Unused) > 0 {
		// D7's unknown-key refusal. Not ErrorUnused itself: it fails the decode
		// before md.Unused is filled, so no v1 key could be named.
		return nil, unknownKeys(md.Unused)
	}
	return &b, b.Validate() // the roles flag: both roles or refused (RFC 13 §2.2)
}
```

A section, declared by its component and listed once in the node's table (D2):

```go
// internal/node/settings.go: the one table, read by Check and by reconcile.
var Settings = settings.Table{
	settings.Of[adaptersettings.SMB]("adapters.smb",
		settings.Override(entity.ScopeInstallation, entity.ScopeNode), // installation, one record per adapter, with a node override for the port alone (RFC 13 Appendix B, RFC 23 §3.4)
		adaptersettings.DefaultSMB(), settings.OverrideOnly("Port")), // each field's class is its `class` tag (epic 1's D9); Of panics on an unclassified field
	settings.Of[adaptersettings.NFS]("adapters.nfs", /* the same */),
	settings.Of[apisettings.OIDC]("api.oidc_role_map", /* ... */,
		settings.WriteRole(auth.Admin)), // Appendix B: written by admin only
	// ...every other component's section (epic 5; identity.* is RFC 18's plan's)
}

// pkg/settings. Scope is At, PerThing (the thing a "scope, per thing" form is per, RFC 13 §3: "node,
// per journal") or Override. Options: WriteRole, the lowest role that may write the section (operator
// by default); Required, the keys with no default, which a snapshot missing one refuses (RFC 13 §4.2),
// unless the section's default is none and no row of it is stored, when neither Required nor Validate runs;
// SecretRef, a field holding a reference, with the kind it must name (D10); OverrideOnly(fields ...string),
// under an Override scope, only the named Go fields take the narrower scope's value (the adapters' Port); CheckTx[T](func(
// entity.ControlPlaneTx, settings.Write, T) error), a check that reads store state beyond settings,
// tracked, in the write's transaction, handed the write so it can return at once for a key it does
// not guard (RFC 13 §6; RFC 18's plan's E2 refusing an identity.id_range at or below the ID counters'
// marks); FormatVersion, the field whose key holds the block format version, which Check refuses
// past this node's range (RFC 13 §5.4; epic 3's D6, the one option added after epic 1's freeze).
// A field's `location:"store"` tag, beside its `class` tag, marks an endpoint, bucket, prefix or
// credential reference, which Check refuses to change (D9); no option and no export is added for it.
// Of panics on a missing or unknown class, an unknown `location` value, a FormatVersion field that is
// not an integer, a field with no explicit json name (its key is the
// field's Go name, not a lower-case setting key), a duplicate field name, or a Required,
// SecretRef, OverrideOnly or FormatVersion name that is not a field of T, so a typo fails the table's first
// test instead of making a restart or bound key live.
func Of[T interface{ Validate() error }](prefix string, scope Scope, def T, opts ...Option) Section
```

The write path: the API's settings route checks inside RFC 16's `Write`, so a related setting it
reads conflicts with a concurrent change (epic 5).

```go
func (h *settingsRoutes) put(ctx context.Context, meta entity.WriteMeta, caller entity.APIRole, s entity.Setting, expect uint64) error {
	return h.cp.Write(ctx, meta, func(tx entity.ControlPlaneTx) error {
		if err := deps.Settings.Check(tx, caller, settings.Put(s), h.holdsContent(tx)); err != nil {
			return err // config_refused_total; bound ones also config_bound_refusals_total
		}
		return tx.PutSetting(s, expect) // raises CFGGEN; a stale expect is ErrGenerationMismatch
	})
}

// A delete is checked as the change it is: to the effective value it leaves, the wider row or
// the default, so a bound key or a store location cannot change by removing an override.
func (h *settingsRoutes) delete(ctx context.Context, meta entity.WriteMeta, caller entity.APIRole, scope entity.SettingScope, key string, expect uint64) error {
	return h.cp.Write(ctx, meta, func(tx entity.ControlPlaneTx) error {
		if err := deps.Settings.Check(tx, caller, settings.Delete(scope, key), h.holdsContent(tx)); err != nil {
			return err
		}
		return tx.DeleteSetting(scope, key, expect)
	})
}

// pkg/settings (epic 3), in this order.
func (t Table) Check(tx entity.ControlPlaneTx, caller entity.APIRole, w Write, holds HoldsContent) error {
	sec, key, err := t.lookup(w.Key, w.Scope) // longest section prefix on a dot boundary; unknown key, wrong scope, newer Schema (RFC 13 §2.3)
	if err != nil {
		return err
	}
	if w.deletes() && !sec.declares(key) { // decision: the repair delete, admin-only (epic 3's D1, T3.5)
		if rank(caller) < rank(entity.RoleAdmin) {
			return ErrForbidden // whatever sec.writeRole: an operator could otherwise delete a newer binary's admin-only key
		}
		// no class for an undeclared key, so the class and bound gates below never run on it
	}
	if rank(caller) < rank(sec.writeRole) { // an explicit rank, never the names; an empty or unknown role ranks lowest, and Of panics on an unknown WriteRole
		return ErrForbidden // admin-only sections, identity.directory among them, its first value included (RFC 13 Appendix B, A1)
	}
	eff, err := sec.decodeAfter(tx, w) // the effective value after the write: a put's row, or what a delete leaves
	if err != nil {
		// strict decode, keys matched exactly as declared, over the defaults and the wider row,
		// required keys; the refusal prints no undeclared key's value and no decoder's own text
		// (epic 3's R31)
		return err
	}
	if err := sec.checkSecretRefs(tx, eff); err != nil {
		// D10: a reference to a secret of another kind or owner, or to none. Before Validate, so a
		// plaintext typed into a reference never reaches a Validate that prints it (epic 3's T3.5).
		return err
	}
	if err := sec.validate(eff); err != nil {
		// the section's own Validate, which prints no SecretRef field's value (epic 3's R31); it
		// may print another field's value, as RFC 13 §6's "got 70000" does
		return err
	}
	if err := sec.checkTx(tx, w, eff); err != nil { // the section's CheckTx, if any: RFC 18's plan's E2 refuses an id_range here
		return err
	}
	if sec.class(key) == Bound && sec.isChange(tx, w) { // a put rewriting the same value is no change (RFC 13 §5.1)
		// holds is E1's frozen func(scope); the route builds it inside Write as a closure over the
		// write's tx, so its read is tracked and conflicts with the first content write (epic 3)
		has, err := holds(w.Scope)
		if err != nil {
			return err // a store error, not a refusal: config_bound_refusals_total does not count it
		}
		if has {
			return refuseBound(w) // RFC 13 §5.1
		}
	}
	if sec.isStoreLocation(key) && sec.isChange(tx, w) { // a field marked by the `location` tag; a first value, with no row at any scope, is no change
		// decision: D9. Refused until the capability check finds the claim
		// (RFC 13 §5.2); withdraw when both are built.
		return ErrUnproven
	}
	// decision: D11. The settings format's newer schema version, one across every section, is
	// written only once the active version allows it, so a rollback before the raise meets no
	// newer-schema row; a field a newer binary added is the exception, D11's caveat (RFC 13 §1).
	return sec.checkFormatVersion(w) // a namespace's block format past this node's range (RFC 13 §5.4)
}
```

Reconcile, when `CFGGEN` moved: each change takes its class's path (RFC 23 §2.3, epic 5).

```go
func (n *Node) reconcileSettings(ctx context.Context) error {
	gen, err := n.settingsGeneration(ctx) // CFGGEN before the first walk (RFC 23 §2.3): the one generation this pass may report as applied
	if err != nil {
		return err
	}
	// n.nodes is the node view Store.Nodes() gives (RFC 23's epic 2, D7), not the API's ControlPlane; n.raw and n.at are the
	// last published walk's own snapshot, before any Keep, and the CFGGEN that walk was read at (epic 3's D7)
	var (
		raw  *settings.Snapshot
		pass *settings.Pass
		bad  map[string]error
		at   = gen
	)
	// decision: Advance trusts n.at, since CFGGEN never moves back under a running node: a restore makes a new share (RFC 26 §2.3), nothing rolls a
	// share back in place (RFC 16 §5), and a restored image is a new instance (RFC 16 §2.3, Installation.Instance), whose start reads every row.
	// Overturned by a path that restores the store in place.
	for { // each page is its own transaction: a write between two moves CFGGEN, so the walk is discarded and taken again in this pass (RFC 23 §2.3)
		raw, pass, bad, err = settings.Advance(ctx, n.nodes, node.Settings, n.id, n.raw, n.at) // ponytail: every scope's settings, read in pages, per move, only the changed scopes decoded (§4.3)
		if err != nil {
			return err // the walk itself failed; nothing is decoded yet, n.raw and n.at stay
		}
		again, err := n.settingsGeneration(ctx)
		if err != nil {
			return err
		}
		if again == at {
			break // the walk read one state, the one at; gen, older or equal, is still what the pass reports
		}
		at = again // the next walk is read at the newer counter
	}
	prev := n.settings.Load() // *settings.Snapshot, the published one the components run; nil before the first reconcile
	cur := raw
	for section, err := range bad { // decoded per section: an undecodable or newer-schema row stops only its own
		n.refused(section, err)
		if !n.started(section) { // the first reconcile has no snapshot to keep: never start on defaults
			n.hold(section) // its component does not start, so an auth or share policy cannot open on a default
			continue
		}
		cur = cur.Keep(section, prev) // prev is non-nil once the section has started
	}
	// decision: a secret resolved here is read after the last CFGGEN read, so it can be newer than gen, the generation reported; the next poll walks again and the position only lags. Overturned if a consumer needs the secret version applied to equal the reported generation.
	for section, err := range n.resolveSecrets(ctx, cur) { // before any section applies: a moved or deleted
		n.refused(section, err) // secret resolved again; one that fails (wrong kind, unwrap, a retired key gone)
		cur = n.holdOrKeep(section, cur) // fails closed: held at start, else the whole section keeps its last snapshot, Keep(section, nil).Keep(section, prev)
	}
	for _, ch := range pass.Diff(prev, cur) { // Diff(prev, cur) after the Keeps above, computed over what Advance rebuilt and every kept or held section; a nil prev: every key
		switch ch.Class {
		case settings.Live, settings.Bound: // a bound change got here only past Check's refusal
			if err := n.reconfigure(ch.Section, cur); err != nil {
				n.refused(ch.Section, err) // stops only that section, reported refused (RFC 13 §6, RFC 23 §2.4)
				cur = n.holdOrKeep(ch.Section, cur) // held at start, else the whole section keeps the snapshot it last ran
			}
		case settings.Restart:
			if !n.rebuild(ch.Section, cur) { // an adapter's port: a new adapter (settings.SMB's note)
				n.restartPending(ch.Key)
			}
		case settings.NextWrite: // nothing to apply: each write loads n.settings, tested at a consumer (epic 5)
		}
	}
	n.settings.Store(cur) // *Snapshot into the atomic.Pointer[settings.Snapshot]: Read decoded and validated each value once; Get only looks one up
	n.raw, n.at = raw, at // only once the pass published: a pass that returned an error before this (identity's apply, routing) decodes its scopes again; the next pass decodes only what moved above at; its refusals are the store's, never Keep's
	return n.reportGeneration(ctx, gen) // NodeStatus.Settings (RFC 16 §2.4)
}

func (n *Node) reconfigure(section string, cur *settings.Snapshot) error {
	switch section {
	case "adapters.smb":
		smb, err := settings.Get[adaptersettings.SMB](cur, section, n.id) // a lookup: Read merged the override and validated it; an error for a held section
		if err != nil {
			return err
		}
		return n.adapters.SMB.Reconfigure(smb)
	// ...one case per section with live keys
	}
	return fmt.Errorf("section %s has live keys and no apply", section) // never marked applied unrun
}
```

Secrets: two role keys from `pkg/keyprovider` (D5), an envelope per version (D4), versions through
RFC 16 §3's `Secret`, `PutSecret` and `PruneSecret` (epic 4).

```go
type Provider struct {
	cp   metadata.ControlPlane // reads, and Prune's write; Seal writes nothing, and Delete's write is its caller's ControlPlaneTx (§6.1)
	keys map[Role]keyprovider.KeyProvider // protocol and storage, each from its bootstrap key location
}

func (p *Provider) Seal(ctx context.Context, role Role, kind entity.SecretKind, owner entity.SecretOwner, ref entity.SecretRef, value []byte, m Meta) (entity.Secret, error) {
	if role != roleOf(kind) {
		return entity.Secret{}, ErrWrongRole // the role follows from the kind (D4)
	}
	cur, err := p.cp.Secret(ctx, ref, 0) // version 0: the current one (RFC 16 §3, #4050)
	if err != nil && !errors.Is(err, metadata.ErrNotFound) {
		return entity.Secret{}, err
	}
	if cur.Version > 0 && (kind != cur.Kind || !owner.Equal(cur.Owner)) {
		return entity.Secret{}, ErrKindChanged // a reseal never moves a secret to another kind or owner
	}
	if cur.Version > 0 && cur.Kind == entity.SecretRemoteCredential { // the stored kind, not the caller's
		// decision: D9. A remote tier's credential rotates only once the capability check
		// finds the claim (RFC 13 §5.2); withdraw when both are built. No delete exists yet
		// (§6.1); the one that lands refuses a credential a store still names, so
		// delete-then-seal cannot reach version 1.
		return entity.Secret{}, ErrUnproven // pkg/secrets' own error (D6)
	}
	next := cur.Version + 1
	dk := freshKey()                                     // one data key per version (D4)
	sealed := gcmSeal(dk, value, aad(role, kind, owner, ref, next, m.HandedOver)) // AAD: each field length-prefixed; moved or flipped, it fails to open
	wrapped, keyID, err := p.keys[role].Wrap(ctx, dk)
	if err != nil {
		return entity.Secret{}, err
	}
	return entity.Secret{ID: ref, Kind: kind, Owner: owner, Version: next, KeyID: keyID, Value: envelope(wrapped, sealed),
		KeyVersion: m.KeyVersion, HandedOver: m.HandedOver}, nil // KeyVersion outside the AAD, never changed; nothing written
}

// A caller seals before its Write and commits inside it, with the record naming ref and its
// audit record (RFC 16 §3's Write, RFC 23 §6), so a rerun of fn does not wrap again:
//
//	s, err := secrets.Seal(ctx, role, kind, owner, ref, value, m)
//	if err != nil {
//		return err
//	}
//	return cp.Write(ctx, meta, func(tx entity.ControlPlaneTx) error {
//		// ...the record or setting naming ref...
//		return tx.PutSecret(s, s.Version-1) // raises CFGGEN; a concurrent seal since: ErrGenerationMismatch, not retried
//	})

// Resolve takes the kind, role and owner its caller expects (D10); the record never supplies them.
func (p *Provider) Resolve(ctx context.Context, role Role, kind entity.SecretKind, owner entity.SecretOwner, ref entity.SecretRef) ([]byte, error) {
	if role != roleOf(kind) {
		return nil, ErrWrongRole // as Seal: no unknown role reaches p.keys
	}
	s, err := p.cp.Secret(ctx, ref, 0) // ponytail: no cache, one unwrap per call (§4.3)
	if err != nil {
		return nil, err
	}
	if s.Kind != kind || !owner.Equal(s.Owner) {
		return nil, ErrWrongKind
	}
	wrapped, sealed := open(s.Value)
	dk, err := p.keys[role].Unwrap(ctx, wrapped, s.KeyID) // a retired key ID still opens: no reseal (§4.3)
	if err != nil {
		return nil, err
	}
	return gcmOpen(dk, sealed, aad(role, kind, owner, ref, s.Version, s.HandedOver)) // the caller's kind and owner, so a mismatch also fails to open
}

// Versions opens every version still held, current first, each with its number and Meta, for a
// holder that needs them all at once, as identity's State does for a keytab and the machine
// password (the RFC 18 plan's O9). Each is checked against the caller's kind, role and owner as
// Resolve checks the current one.
func (p *Provider) Versions(ctx context.Context, role Role, kind entity.SecretKind, owner entity.SecretOwner, ref entity.SecretRef) ([]Version, error)

// Prune is called by the rotation's owner once its retention ends. It trusts no caller's
// count: it reads every registered node's NodeStatus.Secrets and drops only the versions
// below the lowest one any node holds (RFC 13 §7; on one node, this node's, §4.3).
func (p *Provider) Prune(ctx context.Context, kind entity.SecretKind, owner entity.SecretOwner, ref entity.SecretRef) error {
	if err := p.checkHolder(ctx, kind, owner, ref); err != nil { // the current version's kind and owner, as Resolve
		return err
	}
	// Never above the current version. A node reporting none of ref keeps none resolved, and one
	// that resolves it later reads the current version, so it holds nothing back (§4.3).
	held, err := p.lowestHeld(ctx, ref)
	if err != nil {
		return err
	}
	return p.cp.PruneSecret(ctx, ref, held) // every version below held
}
```

## 5. The epics in detail

### Epic 1 — The configuration surface ⛔

**Epic 1 estimate: 7 subtasks, 8.75 man-days.**

The three packages' exported surfaces and the kvstore views' signatures, frozen for the epics that
fill them in.

**Owns:** the user surface E1's breakdown (`rfc-13-config-epic1.md`) settles as RFC 13 text in
its T1.1 (Appendix C, the refusal's §6 shape, Appendix B's value conventions); RFC 13 §2.2's
facts (but its scratch paths), §5's classes and §7's provider, as declarations; RFC 16's
`Setting` and `Secret` signatures.

**Done when:** `pkg/config` is gone and `pkg/bootstrap` builds in its place, with every importer;
the three packages and the views compile with stub bodies.

**Expected content:**
- `pkg/config` renamed to `pkg/bootstrap` (D8), with every importer, `dfs config`'s commands among
  them, and `Bootstrap` holding RFC 13 §2.2's facts but its scratch paths; `NodeID`, `InitNodeID`
  and `WriteMissingNodeIDs`.
- `pkg/settings`' types: classes, section and its options, table, snapshot, `Read`, `Get`, `Diff`,
  `Keep`, `Check` with its holds-content input and its `Put` and `Delete` writes, and their errors.
- `pkg/secrets`' provider (RFC 13 §7): `Seal` with its `Meta`, returning the `Secret` its caller's
  `Write` commits with `tx.PutSecret`, `Resolve`, `Versions`, `Prune` and `Delete` with the kind and
  owner they check, and their errors.
- The kvstore settings view's delete, the secrets view, and `SettingKey` and `SettingsReader`.
- The freeze review: the surface is S1, so every symbol S1 lists is checked against its first
  caller.
- The user surface settled first, as RFC 13 text: Appendix C, the refusal's §6 shape and
  Appendix B's value conventions, on `develop` and reviewed before any code of E1 to E3 builds
  on them (E1's breakdown, its T1.1).
- `keyprovider` moved to `pkg/keyprovider`, with its importers (D5), which E1's breakdown does
  as its D3.

### Epic 2 — Bootstrap, node identity and versions

**Epic 2 estimate: 9 subtasks, 19 man-days.**

A host's file loads, refuses what is not bootstrap, and gives the node its identity. A node starts
only where its versions overlap the installation's.

**Owns:** RFC 13 §2.2 (but its scratch paths), the roles flag included; the node identity of RFC
23's plan's A2; RFC 13 §5.5, on one node (§5.4's join refusal waits with the namespace key, §6.1).

**Done when:** RFC 13 §9's rows "§2.2 no host override" and "§5.5 version gate" (its single-node
part: the old binary refuses after a raise, which the test writes through kvstore, §4.3) pass;
the §1.4 scenario assigned to epic 2 passes, its refusal naming the v1 key or variable without its
value; D7's drift test passes.

**Expected content:**
- `Load` on the renamed loader: the default path, `--config` and `DITTOFS_CONFIG`, unknown keys
  refused from `Metadata.Unused` once the v1 keys among them are named (D7); the file's fuzz target.
- The shared strict size and duration parser of RFC 13 Appendix B's grammar, in
  `internal/configunits`, which T2.1 creates, with its own table test and fuzz target, and the size encoder `dfs config show` prints with
  (it parses back through the parser), which epic 3's decode
  imports.
- The refused v1 keys, through `checkRenamedKeys` and its table (§1.1's list), and the scan of the
  environment that refuses their `DITTOFS_*` forms and any other non-bootstrap name but D7's
  allowed ones, with a test that each allowed name and prefix passes and a v1 name refuses, naming
  it without its value, since a v1 secret variable such as `DITTOFS_CONTROLPLANE_SECRET` holds one
  (D7).
- D7's drift test, scanning by content, and every launcher off the names it refuses (D7).
- `dfs config show`, `validate` and `schema`, which RFC 23's plan keeps as they are (its D13), moved
  onto the bootstrap, refusing what `Load` refuses where
  they warned before; `docs/guide/configuration.md` rewritten for the bootstrap, this epic being
  the guide's one owner, to which each later plan adds its own section (O8); and
  `docs/guide/cli.md` regenerated.
- The roles flag on `Bootstrap`, and `Load` refusing a value other than both roles (RFC 13 §2.2,
  RFC 15 §2.2); and `Load` refusing a bootstrap whose two wrapping keys are not both present, or
  whose key IDs are the same, compared without unwrapping the keys: a local key file's
  `master_key_id`, a KMIP key's `KeyUID` with its endpoint (E2's D9), since RFC 13 §7's role
  split would collapse; a copied key file or a symbolic link to one is the same key.
- Kubernetes' service links allowed by name and value shape, a bootstrap key still winning (D7),
  with a test feeding `checkEnviron` the full set a pod gets for a CR named `dittofs`, its `-api`,
  `-metrics` and `-adapter-nfs` Services' variables, and none for `-headless`, with the operator's
  `dittofs-operator-controller-manager-metrics-service` beside them, once with IPv4
  values and once with IPv6 ones (`tcp://[fd00::a]:9090`): both pass;
  `DITTOFS_METRICS_PORT=9091` and `DITTOFS_CONTROLPLANE_PORT=8080` refuse, naming their
  replacements; `DITTOFS_NFS_PORT=2049`, a name of a link's form holding no link's value, refuses
  as unknown.
- The node identity, by RFC 13 §2.2's node-identity row and RFC 28 §2.1's `node-id` file as
  #4050 amends them (its A2): `InitNodeID` writes a copy for `dfs init` and a recovery import; a
  rerun after an interrupted init adopts a copy already there only as that row says; `NodeID` reads every copy
  at start and refuses on what the row names, a copy differing from the host file's key among them,
  and ignores a leftover `node-id.tmp`; it only reads and compares, before the store is open.
  `WriteMissingNodeIDs`, which RFC 23's plan's start step 1 calls once the store is open, writes a
  missing copy, logged, through `InitNodeID`'s temporary file, sync and a publish that replaces
  no copy that is already there, only into a directory whose `format` names the journal RFC
  16's `JournalID` records for this node and device;
  a directory whose journal is not recorded gets its copy only from `dfs init` or a recovery import.
  Its tests are the node-identity clauses of RFC 13 §9's "§2.2 explicit initialisation": two copies
  that differ, no copy and no key, a torn and a flipped copy, the golden vector, and a replaced
  device left empty; and the `node-id` parser's fuzz target, seeded with those.
- The version gate (§4.3 above), over the installation's active versions; the store format's
  active version in `\x00format` is refused by `kvstore.Open`, in `node.New`, before the gate
  runs (RFC 13 §5.5); with
  `format_active_version`, `format_supported_min` and `format_supported_max`.
- Last, once RFC 23's plan has `dfs init` (S4): `dfsbench`'s backend initialises the installation,
  with its first password, through `dfs init`, and starts it with `dfs start` (D7), so v2 is
  measured against v1 from here on (RFC 23's plan's D6).

### Epic 3 — Settings

**Epic 3 estimate: 10 subtasks, 23 man-days.**

Settings are rows at their scope. A component's effective value is read through one call. A write is
checked by the component's own rules, and a change is classified for reconcile.

**Owns:** RFC 13 §2.1, §2.3, §3, §4.2, §5, §5.1 and §6; RFC 13 §5.2 as D9's refusal; RFC 13 §5.4's
refusal to advance, on one node.

**Done when:** RFC 13 §9's rows "§6 unknown field" and "§2.3 schema" pass; "§6 refused" and "§6 one
validator" pass at the library's layer, on a section declared in the test. So do one test per gate
of `Check`, each on a section or key declared in the test: the §5.1 bound refusal, for a put and
for a delete; D9's refusal of a store location's change, its credential reference repointed at a
freshly sealed `remote credential` among them once epic 4 seals (§3.3), and an initial put that
passes; D10's refusal of a reference swapped to a secret of another kind or owner, also once
epic 4 seals; the §5.4 format-version
refusal; a required key left unset; each role's write to an admin-only section and to a default
one, only an `admin`'s passing the first and an `operator`'s passing the second, an `operator`'s
first put to an admin-only section refused as its later change is (A1; the RFC 18 plan's epic 6
runs it on `identity.directory`);
a key spelled in another case than declared (`adapters.smb.Port`) refused; and an `operator`'s write to `identity.oidc.*` refused, the longest
section prefix on a dot boundary choosing `identity.oidc` over `identity.*`.

**Expected content:**
- The kvstore settings view: a delete, raising `CFGGEN` in its transaction as `PutSetting` does; a
  newer `Setting.Schema` refused (the field exists); and the benchmark
  §4.3's reconcile marker names, over RFC 23's epic 2's `Nodes.AllSettings` (every scope's rows in
  `CFG`'s key order, in pages from a `SettingKey`, where `Settings` scans one scope instance today): `Read` and `Diff` at 10⁴ shares' settings, on Badger under `t.TempDir()`, in the `manual` tier with `ReportAllocs`.
- `settings.Of` and the table: a section from a component's typed settings, defaults and
  `Validate` (D2); its required keys, the ones with no default (RFC 13 §4.2), since a strict decode
  over a full `def T` cannot tell an omitted field from its zero value; its write role, `admin`
  for the sections RFC 13 Appendix B writes by `admin` only (`identity.oidc`, `api.oidc_role_map`,
  `identity.directory`, A1, and the others RFC 23 §5.2 lists), compared by `entity.APIRole`'s order; its `PerThing` scope for Appendix B's
  "per journal" rows; its `SecretRef` fields with their kinds (D10); and `Of` refusing a class,
  a field with no explicit `json` name (whose key would be the field's Go name), a
  duplicate name after the flattening, a `Required`, `SecretRef` or `OverrideOnly` name that is not
  a field of `T`, or `OverrideOnly` outside an `Override` scope.
- The snapshot, `Read` and `Get`: `Read` decodes each section on its own, takes the installation
  value, then the narrower override, per thing where the scope is per thing, decoded strictly over
  the defaults with keys matched exactly as declared (Go's JSON decode matches field names
  case-insensitively, so the decode checks the key itself), then the required keys, then
  `Validate`, and returns the sections it could not decode as refused, so one bad row stops only
  its section; `Get` is a lookup of a value `Read` decoded, with no decode; the value's fuzz
  target. A
  duration is a string (`"30s"`) and a size a string or an integer of bytes as a JSON number; a bare
  integer for a duration is refused, since strict JSON reads `30` as 30 ns. The decode also refuses
  `null` into a non-pointer field, a duplicate key and invalid UTF-8. A size follows RFC 13 Appendix
  B's grammar, decoded through the shared strict parser, `internal/configunits`, which epic 2's
  T2.1 creates: a string is a whole number and a unit written as listed, with no space between
  them, decimal `KB` to `TB`, binary `KiB` to `TiB` or `B` (`512MiB`), and a
  JSON number an integer of bytes, exact; the string `"512"`, a fraction (`1.5GiB`, `0.1KiB`), a
  unit written another way (`1Gi`, `10m`, `1g`, `1kb`, `100mib`), a product past `uint64`
  (`17179869184GiB`) and an integer past `uint64` (`18446744073709551616`) are refused, pinned by a
  table test.
  The fuzz target seeds each case.
- `Of` requiring a class on every field, panicking on one left unclassified, so a forgotten restart
  or bound field never runs live; `Table` panicking on two sections whose prefixes overlap
  ambiguously, `lookup` choosing the longest prefix on a dot boundary.
- `Check` for the write path, given the caller's role and the write as a put or a delete, a delete
  checked against the effective value it leaves: unknown key, wrong scope (a node record setting an
  adapter field `OverrideOnly` does not name, any but the port), newer schema, the
  section's write role, D10's secret references, `Validate`, the bound refusal (RFC 13 §5.1) on its
  holds-content input, D9's refusal of a store location's change but not its first value, and a
  namespace's block format version past this node's range (RFC 13 §5.4), on the key
  RFC 4's plan declares; until then a unit test declares the key and asserts the refusal.
- `Diff`, `Keep` and the classes: live, restart, next write, bound.
- D11's `decision:` note at `Check`.
- `config_refused_total` and `config_bound_refusals_total`.
- `Advance`: reconcile's pass that decodes and diffs only the scopes with a row above the reconciled
  position, through the same walk (§4.3), its snapshot, changes and refusals those of `Read` and
  `Diff`, except one case, a value `json.Marshal` cannot encode (epic 3's D7).

### Epic 4 — Secrets

**Epic 4 estimate: 8 subtasks, 12 man-days.**

A secret is a sealed record under its role's wrapping key. It rotates as a new version, the old one
is pruned, and every version goes with the record that names it.

**Owns:** RFC 13 §7 (but its material bullets, RFC 5's, and the reseal pass, §4.3 above); RFC 13
§2.2's wrapping-key row; RFC 16's `Secret` record.

**Done when:** RFC 13 §9's rows "§7 role keys" and "§7 user secrets" pass, the second with a
`Secret` written through the kvstore view and removed by kvstore's resumable `DeleteUser` (RFC
23's plan's T2.11), its restart clause included, so it needs no RFC 18 piece; and library-layer tests pass: D9's refusal at `Seal` of a second version
of a `remote credential` and of a reseal under another kind; D10's `Resolve` refusing a reference whose record is another kind; `Prune`
keeping a version the node's status still holds; `Seal` refusing a kind under the other role; and,
under one key so `keyprovider`'s key-ID check cannot answer first, an envelope moved to another
reference, version, role, kind or owner, or with its `HandedOver` flipped, failing the GCM open
(D4); and `Versions` returning every held version with its `Meta`.

**Expected content:**
- The `Secret` record, its codec and its fuzz target, and the sealed envelope's parser and its fuzz
  target.
- `Seal` given the secret's kind, role and owner, which it records on the `Secret` and binds into
  the additional data, each field length-prefixed, as `Resolve` checks them; a kind or owner change
  refused; D9's refusal on the stored kind. It writes nothing: it returns the sealed `Secret`, which
  its caller commits with `tx.PutSecret(s, s.Version-1)` in its own `Write` (§4.4), tested by a
  `Write` whose audit record fails to commit leaving no version behind.
- Envelope sealing (D4) and `Resolve` under each role's key, given the kind its caller expects
  (D10).
- The secrets view: every `Secret` write and delete raises `CFGGEN` in its transaction (RFC 13 §5),
  but `Prune`, which drops only versions nothing resolves (§4.3 above).
- Versions: a rotation writes a new version, and `Prune`, called by the rotation's owner, drops the
  versions below the lowest one any node's `NodeStatus.Secrets` holds (§4.3 above), counted by
  `config_secrets_behind`, which epic 5 records (§1.5, rule 3).
- A `manual`-tier benchmark of eight concurrent `Seal` and `tx.PutSecret` writers on Badger under
  `t.TempDir()`, with `ReportAllocs`, run with the `CFGGEN` raise and without it as the baseline,
  compared by `benchstat` over `-count=10`,
  measuring the `CFGGEN` ceiling (§4.3).
- `Prune` refusing a reference whose kind or owner is not the caller's, as `Resolve` does.
  `Delete` keeps only its frozen signature (S1), its body returning an error naming RFC 16 §3,
  never `nil`, tested: RFC 16 §3 has no whole-secret delete, so its checks, D9's refusal among
  them, and its write inside the caller's audited `Write` wait for that amendment, asked for on
  `ControlPlaneTx` only, with which `Delete` changes to take the caller's transaction (§6.1). The commit that fails after a secret is sealed, faulted on Badger under `t.TempDir()`,
  leaves no secret behind. `DeleteUser` does not call it: kvstore deletes the
  user's `SEC` rows itself, in the transaction that deletes the user record (RFC 16 §3). The rows go
  with that record's deletion, in the last transaction of RFC 23's plan's resumable `DeleteUser`
  (its T2.11, landed), the `NTHash` reference added by the RFC 18 plan's T2.8. This epic changes
  no deletion code and runs RFC 13 §9's row over it.

### Epic 5 — Integration

**Epic 5 estimate: 4 subtasks, 12.5 man-days.**

RFC 23's node reads its settings through this library, its API writes through it, and the first
sections are declared.

**Owns:** RFC 13 §8 as a whole; RFC 13 Appendix B's check (D3).

**Done when:** RFC 13 §9's rows "§3 scope forms" and "§7 rotation" (its credential half, on one
node, rotating a bind credential, a kind a node keeps resolved and reports in
`NodeStatus.Secrets`, which this epic writes) pass; the §1.4 scenarios assigned to epic 5 pass;
a bad row in one section and a live change in another, reconciled together, leave the first
reported refused and the second applied; a next-write change is read by the component's next write;
RFC 13 §6's port rule (RFC 23's plan's §6.1 row) holds at both ends: a write making two of a
node's three ports equal, an installation value against a node's override included, is refused,
and two set to 0 pass. Its start-time half, a port equal to the bootstrap's API or metrics port
taking that adapter or the port mapper out, needs a serving adapter, and is deferred with "§5
adapter port" (§6.1).

**Expected content:**
- `internal/node/settings.go`, the one table, with RFC 23's sections (the adapters' rows and
  `connection_limit`'s are RFC 20's plan's T7.6, the `identity.*` section is RFC 18's plan's).
- RFC 23's reconcile on `settings.Diff` and `Get` (RFC 23 §2.3), in the `apply` slot RFC 23's
  plan's epic 3 leaves (its X3): a section that `Read` could not decode, or whose apply fails, stops
  only itself, keeps the snapshot
  it last ran, and is reported refused (RFC 13 §6, RFC 23 §2.4); a section with live keys and no
  apply fails rather than reading applied; and a moved or deleted secret is resolved again, the
  references it keeps resolved and their versions written to `NodeStatus.Secrets`, which `Prune`
  reads (§4.3), then, for a bind credential, `Prune` called
  and, once `Versions` no longer lists the old version, that version reported as revocable at its
  service (§4.3; the OpenID Connect client secret's is §6.1's row "the OpenID Connect client
  secret's prune and revocation report"); a section whose secret fails to resolve, of the wrong kind, failing to unwrap or
  under a retired key that is gone, held or kept on its last snapshot and reported refused, as an
  undecodable row is; the snapshot published through an `atomic.Pointer`, each section decoded once
  by reconcile, so a next-write consumer loads it with no decode and no race; a section refused at the first
  reconcile, with no snapshot to keep, holds its component unstarted rather than starting it on
  its defaults, tested by a start with one undecodable row: that component is not serving and is
  reported refused; the settings walk's consistency (RFC 23 §2.3), tested with more settings than one
  page of 256: a write landing between two pages has the walk taken again in the same pass, which
  reports the generation it read before its first walk, and the next poll reports the newer one, so
  the node never reports a generation it did not read through.
  What reconcile
  does with an adapter's change, `Reconfigure` or the rebuild a changed `port` takes, is RFC 20's
  plan's epic 7 (#4050's D12, O7).
- RFC 23's write path on `Check`, a setting's put and delete with the caller's role, in the slot
  RFC 23's plan's epic 4 leaves, and its secret writes on `pkg/secrets`, the route deriving `Seal`'s
  owner from the record it writes and checking that section's write role, sealing before its
  `Write` and committing the `Secret` with `tx.PutSecret` beside the record and its audit, as RFC 23 §5.2's "written
  as its owner is" requires.
- RFC 23's own section (its plan's epic 3) named in the table.
- D3's Appendix B test.
- The full reconcile benchmark: RFC 23's `BenchmarkReconcile` (#4688, `internal/node`) grown with
  10⁴ shares' settings and the secrets pass, its figure judged against §4.3's 100 ms ceiling. The
  `NodeStatus` write is not part of it: it runs in the node's own status loop, which reconcile
  never waits on. The secrets pass does not exist before epic 4's `Resolve`. Half a man-day, on the
  reconcile subtask.
- RFC 13 §6's port rule, as #4050 amends it, the first cross-component rule built: code naming
  its three keys in epic 3's write check, run in the write's own transaction with the other
  ports, at both scopes and on every node the write reaches, read as tracked reads, the route the
  NetBIOS cross-check takes (O3). A clash with the bootstrap's API or metrics port is found at the
  node's start, with RFC 20's plan's epic 7 (§6.1), and what it takes out is RFC 13 §6's: the adapter, or the port mapper, a sidecar
  that fails alone (RFC 20 §3.5). RFC 23's plan hands this here in its §6.1 ledger (its O7). It
  rides on the write-path subtask above, inside the epic's estimate.

### Epic 6 — E2E green

**Epic 6 estimate: 5 subtasks, 10 man-days.**

RFC 13 §9's single-node rows run against a server `node.New` builds, through the API.

**Owns:** RFC 13 §9, its single-node rows.

**Done when:** these RFC 13 §9 rows pass in `unit`:
- "§5.1 bound", for the bound settings the node's table declares, but the chain's encryption (RFC
  5, O1) and a remote store's bucket, prefix and credential reference (D9), each refused both as a
  put and as a delete of an override;
- "§5.1 share binding", whose refusal RFC 23's plan's share routes build (its epic 4), since a
  share's namespace is a field of the share record, not a setting;
- "§6 refused" and "§6 one validator", for every declared setting;
- "§7 no secret out";
- "§2.2 explicit initialisation";
- "§5.5 dead node" (single-node part);
- "§5 propagation" (single-node part).

Outside those rows, the built image's `HEALTHCHECK` on `https://localhost:8080/health/live`,
unverified, since RFC 23's plan's epic 4 serves the API over TLS on every address but loopback
(`docker-compose.yml`'s probes `/health/ready`), reports healthy
on its first start after `docker run … init`, with the certificate and key it starts with (RFC 23's plan's D13
and its §6.1 row naming this epic). No `dt` suite builds the image, so it is checked by a
`docker run … start` of the built image, read with `docker inspect`, until a suite does (§6.1):
`docker-compose.yml`'s own `healthcheck:` replaces the image's, so `docker compose up` cannot show it.

**Expected content:**
- Initialise-if-empty, a development and test option, off by default (RFC 13 §2.2), landing with its
  first caller, `dfs init`'s rows here (S4).
- The bound rows, with content written through a share.
- The §6 rows over every section the node's table declares.
- "No secret out" over a full test run's answers, exports, logs, a `/metrics` scrape and `dfs config
  show`'s output and the management audit records, read through the API, with canary values seeded
  as the store credential, the TLS key, a user's password and the API's signing key, so the check
  can fail.
- "§2.2 explicit initialisation", its pieces owned where they are built: initialise-if-empty
  above; the journal `format` file's installation ID by RFC 1's journal `Init`, which RFC 23's plan's
  `dfs init` calls; a lost store or journal reported by RFC 23's plan's start step 1; the
  node-identity clauses by epic 2's `NodeID`, `InitNodeID` and `WriteMissingNodeIDs`, run here end
  to end. Its last clause, a new identity recorded by a recovery import, waits for RFC 26 (O1).
- Propagation and the single-node upgrade rows, with RFC 23's plan's `dfs init`.
- The launchers on `dfs init`: `docker-compose.yml`, `docker/bootstrap.sh`, `bench/ditto/night.sh`,
  `scripts/setup-dittofs-demo.sh` and `test/e2e/testdata/nlm/nlm_axis_interop.sh` initialise the
  installation, with its first password, through `dfs init` before `dfs start`, as epic 2 did for
  `dfsbench` (D7). `dfs init` refuses a finished installation (RFC 23's plan's epic 5), so a
  launcher that can run again over the same installation, Compose's init service and
  `docker/bootstrap.sh` among them, runs it only while a marker file is absent, and writes the
  marker once `dfs init` exits 0; a run interrupted before the marker runs `dfs init` again, which
  resumes. The marker is the launcher's, never read by `dfs`, and lives in a volume other than the
  store's, so a store volume lost with the marker still in place refuses the start rather than
  initialising again. The opposite, a marker volume lost with the store still in place, reruns
  `dfs init`, which refuses the finished installation; the launcher then stops with "installation
  exists, marker missing" rather than leaving `docker compose up` waiting. With no `dt` suite building the image, it is checked by `docker compose up`
  run twice over the same volumes, the second start serving (§6.1). The images, `Dockerfile`, `Dockerfile.goreleaser` and `Dockerfile.prebuilt`,
  never initialise on their own: their entrypoint stays `dfs` and their `CMD` stays `dfs start`, so
  a store volume that is unbound, mistyped or mounted late refuses the start rather than minting a
  new installation (RFC 13 §2.2). Initialisation is an explicit step for them, as it is for
  the unit file (`scripts/packaging/dfs.service`), which keeps `dfs start`: `docker run … init`, with the first password
  given by reference to a file the operator mounts (RFC 23 §5.4), since D7 refuses
  `DITTOFS_ADMIN_INITIAL_PASSWORD`, then `docker run … start`, both mounting the same volumes, the
  five the images declare (`Dockerfile`'s `VOLUME`), since an `init` without them writes anonymous
  volumes that `--rm` deletes. The file is read whole, one trailing LF or CRLF dropped; an empty
  file, or one missing, refuses the step, naming the path, and never falls back to a generated
  password. `docs/guide/install.md` names both
  steps, for the images and for the packages before the unit is enabled (O8).
- The certificate and key the image and the launchers start with, host bootstrap facts (RFC 13
  §2.2), so the API, bound on a non-loopback address, serves over TLS (RFC 23 §5.3): the image
  ships none and takes the pair the operator mounts, as it takes every bootstrap fact. The
  repository's launchers generate a self-signed pair at run time, once per installation, into its
  data volume, never into the working tree or a `Dockerfile` step, and trust it by that
  certificate, with curl's or dfsctl's `--cacert`, never `-k` or `--tls-skip-verify`,
  since `docker/bootstrap.sh`'s first call sends the admin password. The certificate names the
  host; the image's `HEALTHCHECK` probe alone does not verify it, since it reads one word and
  sends nothing. RFC 23's plan hands this
  here in its §6.1 ledger (its D13). It rides on the launchers' subtask, inside the epic's
  estimate.

## 6. Risks and open points

- **O1. Deferred scope.**
  - The provisioning file (RFC 13 §2.4) is RFC 23's plan's epic 9, which adds its bootstrap key
    to `pkg/bootstrap` too.
  - The backup location's record (RFC 13 §2.5) and "§5.2 backup location credential" wait for
    RFC 26.
  - The scratch paths of RFC 13 §2.2 and "§2.2 scratch paths" wait for their first reader: RFC 26's
    backups (`backups.spill_path`), RFC 1's salvage export (`salvage.path`) and RFC 25's event spool
    (`events.path`).
  - A store endpoint, bucket, prefix or credential change and "§5.2 same content" wait for RFC 4 §4.11's capability
    check and RFC 27's claim (D9), with RFC 23's plan's credential rotation and proven endpoint.
  - The call that raises an active version waits for a format's second version (§4.3).
  - "§2.2 explicit initialisation"'s recovery-import clause waits for RFC 26's recovery import.
  - "§7 rotation"'s wrapping-key half waits for the reseal pass (§4.3).
  - The namespace key table, "§5.1 encryption bound", "§7 namespace keys", "§7 chunk-ID key" and "§7
    key table" wait for RFC 5's plan.
  - "§5.3 recorded" is the engine's validator row (RFC 8), and "§6 block target range" the remote
    tier's (RFC 4): their plans run them, through this plan's table.
  - The cluster rules (RFC 13 §5's two-step value, §5.4 and §5.5 across nodes, §2.2's and §7's node
    channel certificates and revocation, the two-node rows of §9) wait for RFC 15.
  - "§5 adapter port" waits for a serving adapter: RFC 20's plan's epic 7 builds the rebuild it
    asserts, and runs it. So does RFC 13 §6's port rule at start, a port equal to the API's or
    metrics port taking that adapter or the port mapper out.
- **O2. RFC 23's plan consumes this one.** Its D6 and D10 point here, and its epics 1 to 5 keep only
  their own pieces: the strip of `pkg/config`, the node, the API's routes and `dfs init`.
- **O3. The RFC 18 plan's epic 2 waits for this plan's S1 and S2.** Identity adds the frozen
  `pkg/secrets` surface to its `Deps` in that epic, not its first, and seals its NT hashes there;
  its keytab and machine password wait for epic 4 too. Its epic 6's NetBIOS cross-check is a
  tracked read through epic 3's write check. `identity.ntlm` has no validator refusal: a section's
  validator reads no operation, so #4050's settings route refuses turning NTLM on until an NT-hash
  deletion has completed since the last turn-off, and a write turning it off again starts a new
  deletion (the RFC 18 plan's A13).
- **O4. The components' sections.** Each component's settings package and its Appendix B rows are
  its own plan's. Epic 5 wires the sections declared by then; D3 reports every other Appendix B
  section until its plan declares it.
- **O5. `pkg/adapter/settings`** (D8) is merged on `feat/storage-v2` (#4000), not on `develop`,
  and is the sketch's `adaptersettings`.
- **O6. Estimates least certain.** Epic 3's write check, where the newer-schema refusal and the
  delete meet the existing settings view's transaction, and the transaction RFC 23's plan builds;
  epic 5's reconcile, whose size depends on how many sections are declared by then.
- **O7. Merge order.** This plan merges after #4050, whose RFC 13, RFC 16 and RFC 28 text it relies
  on: the `node-id` clauses, `DeleteSetting` with `expect`, `PruneSecret` and `Secret.Owner`. The
  RFC 18 plan (#4058) merges after this one, though this plan names its `Secret.KeyVersion` and
  `HandedOver` and its `identity.directory` fields ahead of it (header); A1's row is
  byte-identical in both.
- **O8. `docs/guide/configuration.md` has one owner,** this plan's epic 2, which rewrites it for
  the bootstrap. #4050's epic 7 and the RFC 18 plan's epic 7 each add their own section rather than
  rewriting it; #4050's plan still says its epic 7 rewrites it, pending that thread.
  `docs/guide/install.md` has one owner too, RFC 23's plan's epic 7, which rewrites it; this plan's
  epic 6 adds only the two steps, `init` then `start`, for the images and the packages, rather
  than rewriting it.
- **O9. A1's field set — decided: the whole record.** With no domain controller address set, the
  realm chooses the controllers through DNS service records, and the base and name attributes
  change which entry a name maps to, so the user chose to make all of `identity.directory`
  `admin`-only, as `identity.oidc` is (A1). No per-key write role exists; RFC 23 §5.2's list names
  the record, in #4050.

### 6.1 Deferral ledger

What this plan knowingly does not build. Each row indexes the section that defers it.

| Deferred | Why | Owner | Trigger |
| --- | --- | --- | --- |
| The backup location's record (RFC 13 §2.5); "§5.2 backup location credential" (header, O1, §1.4) | it needs backups | RFC 26 | RFC 26's plan |
| The scratch paths of RFC 13 §2.2; "§2.2 scratch paths" (header, O1, §1.4) | their readers are not built yet | RFC 26, RFC 1 and RFC 25 plans | the first reader: backups' spill, salvage export or the event spool |
| A remote store's endpoint, bucket, prefix or credential change, refused, the bucket and prefix even with no content, past RFC 13 §5.1's "no content, accepted"; "§5.2 same content" (D9, O1, §1.4) | needs the capability check (RFC 4 §4.11) and the claim (RFC 27 §2.1) | RFC 4 and RFC 27; RFC 23 plan (#4050) for its credential rotation and proven endpoint | both pieces built |
| "§2.2 explicit initialisation"'s clause recording a new identity by a recovery import (O1, §1.4) | needs RFC 26's recovery import | RFC 26 plan | RFC 26's plan builds the import |
| Where the rerun that re-initialises an acknowledged lost journal (RFC 13 §2.2) takes the node's identity when the lost device held its only copy and the host's file names none | RFC 13 §2.2 lets a start that finds no copy take the identity the host's file names, and states no rule for this rerun where nothing names one; the acknowledgement is bound to the node's recorded device, so a newly generated identity would match none | unowned | the rerun is built (#7349) |
| Deleting `internal/bytesize` and its lenient size grammar (epic 3's T3.3 removal step) | its `ByteSize` type is still the type of `internal/node/content/remote_settings.go`'s `BlockTarget`, `pkg/carver/section/section.go`'s `Target` and `pkg/settings/decode.go`'s `sizeType`, with seven test files; moving those fields is outside this plan | unowned | a change moves `pkg/settings/decode.go`'s `sizeType` off `bytesize.ByteSize`, which `BlockTarget` and `Target` then follow |
| The call that raises an active version, `raise-format` (RFC 13 §5.5), and with it D11's write of the settings format's newer schema version (header, §4.3's `ponytail:`, D11, O1) | each format has one version | unowned | a format gains a second version |
| Refusing a write that sets a field a newer binary added, while it is newer than the active version (D11's caveat; epic 3's D1, T3.4, T3.5 and T3.6) | the raise call only raises the version, it does not refuse this write | unowned | a release adds a field to a section |
| "§7 rotation"'s wrapping-key half and its reseal pass (§4.3's `ponytail:`, O1, §1.4) | a retired role key keeps every secret open | unowned | an operator must remove a role key, or a role key is compromised |
| The namespace key table; "§5.1 encryption bound", "§7 namespace keys", "§7 chunk-ID key", "§7 key table" (header, O1, §1.4) | RFC 13 §7's material bullets are RFC 5's | RFC 5 plan | RFC 5's plan |
| "§5.3 recorded" and "§6 block target range" (O1, §1.4) | the engine's and the remote tier's validator rows, through this plan's table | RFC 8 plan; RFC 4 plan | their epics declare the keys |
| The cluster rules: §5's two-step restart value, §5.4 and §5.5 across nodes, the two-node §9 rows, §2.2's and §7's node channel certificates and revocation; a lagging node refusing the raise (header, §4.3's `ponytail:`, O1, §1.4) | single node only | RFC 15 | a second node |
| Pruning an old secret version once every node's status reports the new one (§4.3's `ponytail:`) | a node that is down keeps its last report and holds the prune back | RFC 15 | a second node |
| An index by (kind, position) for reconcile's settings read, with a removal entry per delete and its pruning (§4.3's `ponytail:`) | epic 3's T3.10 decodes only the changed scopes and keeps the one walk of every row, with no new key | RFC 16 | the `walk`, `scan_above/none` or `scan_above/one_share_key` case passes 100 ms in epic 3's benchmark (RFC 23 §13 item 5): fired by the dense figures of the pass as first built (#7575, before #8306 narrowed its diff) on a laptop with an Intel i5-1235U, 107.7 ms and 119.9 ms for the two `scan_above` cases, so the index is due (#5563) |
| The cross-component rule, RFC 13 §6's example (§4.3's `ponytail:`) | its second setting, `migration.freeze_timeout`, does not exist | unowned | that setting is declared |
| A per-role passphrase variable for key files (§4.3's `ponytail:`) | `keyprovider` reads one variable | unowned | two roles need distinct passphrases |
| The replacement of `kmip_fake_test.go`'s canned KMIP server, a fake that passes a conformance suite; the canned server itself moves with `keyprovider` (D5, E1's D3) | the move changes no line of it, so the "no canned stub" rule does not fire on it | RFC 5 plan, epic 7 | the fake's first change, or its first new caller: RFC 5 epic 7 moves the helpers it tests to `internal/kmip` and changes it |
| Appendix B sections no component has declared (D3, O4) | each section is its component's plan's | each component's plan | that plan declares the section |
| "§5 adapter port" (O1, §1.4) | needs a serving adapter and its rebuild | RFC 20 plan, epic 7 | RFC 20's epic 7 lands |
| RFC 13 §6's port rule at start: a port equal to the API's or metrics port taking that adapter or the port mapper out (epic 5, O1) | needs a serving adapter | RFC 20 plan, epic 7 | RFC 20's epic 7 lands |
| the port mapper's port in RFC 13 §6's port rule at write: `sidecars.portmap.port` compared with the adapters' ports (epic 5, its D8) | the port mapper's section is not declared: RFC 20's plan defers the concrete sidecars | cutover, with RFC 20's concrete sidecars | the port mapper's section is declared |
| the OpenID Connect client secret's prune and revocation report, beside the bind credential's (epic 5, its §9) | `entity.SecretKind` does not declare the client secret and no section names it | the RFC 18 plan's OpenID Connect epic, which it has not yet added: its ledger and RFC 23's hold OpenID Connect sign-in unowned | `entity.SecretKind` declares the client secret |
| `Delete`'s body: RFC 16 §3's whole-secret delete, asked for on `ControlPlaneTx` only, run inside the caller's audited `Write` with D9's tracked read that no store record names the credential, and its kind and owner check, `Delete` then taking the caller's `ControlPlaneTx` in place of RFC 13 §7's frozen signature (epic 4, D9) | RFC 16 §3, as #4050 amends it, carries `Secret`, `PutSecret` and `PruneSecret` only; no caller deletes a secret but a user's, which kvstore's `DeleteUser` deletes itself | RFC 16 | a caller must delete a secret other than a user's, such as a remote store's or a directory's removal |
| `DITTOFS_ENCRYPTION_PASSPHRASE` in the process environment, readable in `/proc/<pid>/environ`, and no check of the bootstrap's and key files' mode or owner (§4.3's `ponytail:`) | `keyprovider`'s local provider reads it today; neither is new here | unowned | a deployment needs the passphrase out of the environment, or a key file is found readable by another user |
| The image's `HEALTHCHECK` on its first start after `init`, in a `dt` suite (epic 6's **Done when:**), on unverified `https`: the image's `/health/live`, `docker-compose.yml`'s `/health/ready` | no suite builds the image | unowned | a suite builds the image |
| The key that holds a namespace's block format version (epic 2's version gate, D12; epic 3's `Check` row; RFC 13 §5.4) | RFC 13 §5.4 makes it a namespace setting and no plan declares the key; epic 2's gate checks the active versions only and gains the namespace comparison when the key exists, and epic 3's unit test declares one of its own until then. The RFC 4 plan's epic 7 declares it, `remote.block_format_version`; with one block format version no namespace can write one a node cannot read, so the refusal moves with the RFC 4 plan's §6.1 row on RFC 13 §9's "§5.4 format version" row | RFC 15 | a second node, or a second block format version |
| "§5.1 bound"'s "no content, accepted" half at a namespace and a share scope (epic 5's D6; epic 6's R17) | a namespace holds content for its whole life and so does a share scope, each refused `409 bound_setting`, since no read in the transaction says what either holds | unowned | the drain is readable in the transaction (D6's own withdrawal), or the store records a share's content where the write's transaction reads it |
| "§5.5 dead node"'s single-node sentence as written, an older binary starting on a store a newer one opened (epic 6's D6) | each format has one version, so no older range exists to build | unowned | a format gains a second version, beside the `raise-format` row |
| The rest of `Bootstrap.Validate` in `dfs start` (epic 2's §1.2 and R34): `dfs init` and `dfs start` run its checks of the wrapping keys, `ValidateKeys`, and no other | no RFC 23 task carries the rest, RFC 23's T3.9 and T3.10 having merged without it; `Validate` is where R34's owner and mode check of a runtime directory a service manager gives (`RUNTIME_DIRECTORY`) lives, which `MakeRuntimeDir` returns without checking | unowned | an RFC 23 task places the call |
| the settings table's adapters' rows, which RFC 20's plan's deferral ledger gave this plan | the adapters' section type is RFC 20's T7.6's | RFC 20 plan, its T7.6 | that subtask |

## 7. RFC coverage

| RFC section | Epic(s) |
| --- | --- |
| RFC 13 Start here, In short | — (explanatory) |
| RFC 13 §1, §1.1 | — (scope) |
| RFC 13 §2.1 | E3 |
| RFC 13 §2.2 | E1 (surface), E2; wrapping keys E4; initialise-if-empty E6; scratch paths O1; the node channel's certificate and issuer certificate rows (cluster) O1 |
| RFC 13 §2.3 | E3 |
| RFC 13 §2.4 | RFC 23's plan, epic 9 (O1) |
| RFC 13 §2.5 | out, O1 |
| RFC 13 §3 | E3; D3 (E5) |
| RFC 13 §4, §4.1 | — (a rule for components, no code) |
| RFC 13 §4.2 | E3 (defaults through `Of`, required keys declared on the section) |
| RFC 13 §5 | E3 (classes, diff); E5 (reconcile); two-step value O1 |
| RFC 13 §5.1 | E3; E6 (rows) |
| RFC 13 §5.2 | E3 (D9's refusal); the proof O1 |
| RFC 13 §5.3 | the engine's (RFC 8); the node's table carries its keys (E5) |
| RFC 13 §5.4 | E3 (refusal to advance); the join refusal waits with the namespace key (§6.1); cluster O1 |
| RFC 13 §5.5 | E2 (single node); the raise call and cluster O1 |
| RFC 13 §6 | E3; E5 (the port rule, at write); E6 (rows); the port rule at start O1; cross-component rule §4.3 above |
| RFC 13 §7 | E4; E5 (the credential rotation, the reconcile's prune and revocation report); material bullets RFC 5's, O1; reseal and wrapping-key rotation §4.3 above, O1; the node credential's issuer certificate and revocation (cluster) O1 |
| RFC 13 §8 | E2, E3 (series); E5 (as a whole, `config_secrets_behind` among them); provisioning series RFC 23's plan's epic 9 (O1) |
| RFC 13 §9 | E2, E3, E4, E5, E6 (rows); out rows §1.4, O1 |
| RFC 13 §10 | — (edits already applied) |
| RFC 13 §11 | — (open in their own RFCs) |
| RFC 13 Appendix A | — (non-normative) |
| RFC 13 Appendix B | each component's plan; D3 (E5) |
| RFC 16 §2.3, §3, §4.6 (settings, secrets, versions) | E1 (signatures), E2, E3, E4 |
