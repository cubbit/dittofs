# RFC 22 - SMB adapter v2: implementation plan

**Scope:** [RFC 22, SMB](../docs/internals/rfcs/rfc-22-smb.md), the whole RFC (`status: draft`, not deferred) but
Witness, which amendment A1 marks (cluster) and which waits for the cluster stage (§6.2, point 13):
what the SMB adapter serves on RFC 20's `core`, from `NEGOTIATE` to Previous Versions, with its
translations, its tests and its benchmarks. It builds on [RFC 20's plan](rfc-20-adapters-plan.md):
that plan's epic 1 deletes v1 and fixes `core`'s surface, and its epic 6 builds the SMB scaffold
(`smb/wire`'s framer and header codec, `smb/protocol`'s router, `New`), which this plan extends and
does not plan again. This plan deletes nothing. Related RFCs, with how far each is in scope:

- [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md), the adapter core: **constraints**, except every row of
  RFC 20's plan's deferral ledger (its §6.2) owned by the RFC 21/22 plans or naming RFC 22, for SMB:
  SMB's `Security` stage and `HoldCodec`; `gss` as SMB drives it; `translate`; the error-table rows
  and the totality test; handler tests on `memory.New` and `vfstest.Faults`; operation codecs
  with golden vectors and 0-allocation gates; the import test's call sites and file sizes; the
  scripted client; the cross-protocol and end-to-end rows; the wire tests against Samba; the
  benchmarks; the `required-tests.json` pins. §6.4 maps each row to its epic.
- [RFC 18](../docs/internals/rfcs/rfc-18-identity.md), identity, and [RFC 19](../docs/internals/rfcs/rfc-19-authorization.md),
  authorization: **SMB's parts only**: NTLM and Kerberos session setup, SMB's SID and identity
  translation, and the share and ACL checks SMB calls. The shared pieces, the authenticator behind
  `SignIn` and the resolution behind `Spell` and `Find`, are **constraints**, owned by RFC 18's
  plan (#4058) (§6.2, point 1). `gss`, which NFS shares, is built here only as far as SMB's
  session setup drives it beyond what RFC 21's plan's epic 13 builds for a Kerberos context (§6.2,
  point 2); its owner is an open point too (§6.2).
- [RFC 14](../docs/internals/rfcs/rfc-14-open-state.md), open state: **SMB's wire side only**: lease and oplock
  breaks, durable and persistent reconnect, and replay, against the RFC 14 state the service holds.
  RFC 14 itself is constraints.
- [RFC 17](../docs/internals/rfcs/rfc-17-vfs.md), [RFC 24](../docs/internals/rfcs/rfc-24-resources.md),
  [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md), [RFC 25](../docs/internals/rfcs/rfc-25-observability.md) and
  [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md): as RFC 20's plan treats them: constraints, or the rules
  every epic follows (§1.5 rules 3 to 5). `pkg/vfs`, `vfstest.Null`, `vfstest.Faults` and
  `memory.New` (RFC 17 §8) exist on `feat/storage-v2`.
- [RFC 21](../docs/internals/rfcs/rfc-21-nfs.md), NFS: **out**. [RFC 15](../docs/internals/rfcs/rfc-15-topology.md) and
  [RFC 27](../docs/internals/rfcs/rfc-27-namespace-migration.md): **out** beyond what RFC 20's plan covers.
- RFC 0, 1, 5, 6, 7, 8, 12 and 16: **constraints only**, reached through the service.

**Tracks:** A, B and C (§3.4).
**Programme:** stage 5, "adapters", of [#3119](https://github.com/cubbit/dittofs/issues/3119).
Stage 2 built the service the adapters call; stage 7 is the cutover, which wires the adapters into
`dfs` and turns the protocol suites back on. Roadmap epic:
[#3615](https://github.com/cubbit/dittofs/issues/3615). RFC 20's epics 1 and 2 run first. Who works
each track is the programme's, not this plan's.
**Naming:** v1 is today's SMB adapter, `internal/adapter/smb` and `pkg/adapter/smb` on
`feat/storage-v2`; v2 is RFC 22's, on RFC 20's `core`. v1 and v2 name adapter implementations, not
SMB protocol versions. RFC 20's plan deletes v1 in its epic 1, not migrated, and v2 reuses the paths,
so no name carries a version.
**Transition:** as RFC 20's plan says: v1 is deleted on `feat/storage-v2` with no migration of SMB
state (an adapter holds none durably, RFC 20 A2), and the cutover, programme stage 7, wires the
adapters into `dfs` and turns the protocol suites back on.
**Estimates** are human man-days on the shared scale of `task-estimate`, kept as they are
although the code is written by an agent; a scale for agent-written work was proposed in #3524's
review and declined there.
**Format:** written before `rfc-to-epic-plan` moved to unnumbered outlines and epic-level figures
(#3816), and kept so, a divergence from the skill: RFC 20's plan and #4058 cite its subtask ids, and
§7's row map needs them.
**Defaults used from Step 0:** dashboards none (#9); output path the default (#10). Where v2 lives
is RFC 20's plan §4's layout, its differences flagged in §6.2. The target branch is
`develop`; the plan document lands there too, as the other
planning documents do. External dependencies: RFC 20's plan's S1, S2 and S3, its epic 6's SMB half,
and its S4 (`internal/node`, #4050's S2) for anything node-level; RFC 18's plan (#4058), its S2
and E5 to E8, for sign-in (§3.2).

**RFC amendments in this pull request.** The user agreed to each:
- **A1. RFC 22: Witness and a watch across shards are (cluster).** Witness is marked **(cluster)**
  where RFC 22 states it: §5.1's continuously available flag, §14's serving sentence (linking RFC 0
  §1.4's single-node profile) and §19's gauge; it joins §18's "Where each check runs" list of
  (cluster) steps, and so does the half of §18's §8 row on a recursive watch whose subtree is
  another shard's, marked (cluster) in the row; §5.2's and §6.3's mentions, §16.4's topology
  sentence, §16.5's sentence on `ErrMoved` and §18's §14 row are marked too, and so is RFC 20
  §3.1's Witness move. §16.5 drops its
  sentence on an `ErrDelay` with no cause, a case RFC 17 §4.3 rules out. Plan gaps 3 and 8; §6.2,
  point 13.
- **A2. RFC 20 §4.3: `FreeState` after a revoked answer is not a second call.** In a protocol with
  no operation that frees a reference, a handler whose call returns `ErrState` (`Revoked`) calls
  `FreeState` once for that reference (RFC 14 §5.3), which RFC 20 §7.2's test exempts by the
  request's context (A5). That protocol is NFSv4.0: an SMB client has no revoked set, so no SMB
  handler meets the error (RFC 22 §16.5). Plan gap 14.
- **A3. RFC 22, RFC 19 §3.4 and Z4, RFC 17 §3.0 and §5.3: maximal access is the service's.** An
  open passes `MAXIMUM_ALLOWED` as `vfs.MaximumAllowed` in `OpenRequest.Access`, with or without
  backup intent, and the service grants `G` or refuses it, as `pkg/vfs`'s `Open` does on
  `feat/storage-v2`; `OpenRequest.Maximal` goes. The adapter computes no maximal access: `MxAc` is
  `OpenResult.MaximalAccess`, a tree's is `Root`'s `ShareInfo.MaximalAccess`, and an app
  instance's read check is the service's (RFC 14 §8.1). RFC 22 §5.1, §6.1, §6.4, §11, §16.4's
  `Open.Mode.Access` row, Appendix D's `MxAc` row and Appendix G's `CREATE` row; RFC 17 §3.0's
  `Access` row declares `MaximumAllowed`, which only `OpenRequest.Access` carries, and its
  `ShareInfo` row computes `Root`'s `MaximalAccess` as an open's, so SMB's leaves out what only
  privilege grants. T2.4, T7.4, T10.4 and this plan's T6.1.
- **A4. RFC 20 §4.4: `gss.Context` carries `Keys vfs.Keys`** in place of `Key []byte`, which holds
  no AP-REP: RFC 18 §3.1's `Session`, `Subkey` and `APRep`, from `SignIn`; SMB derives its keys
  from `Keys.Session`, RFC 4121 §2's context key, and §4.4's pieces table gives SMB RFC 4121's MIC
  token, inside SPNEGO; RFC 17 §3.1 aliases `Keys` with RFC 18's other types. T4.3, T4.4; §6.2,
  point 14.
- **A5. RFC 20 §4.3, §7.2 and §9's A5, RFC 17 §3.1: sign-in, principal lookups and session
  setup's client record are outside the one-call rule.** RFC 20 §4.3 leaves out the `Principals`
  calls where a request needs them (`SignIn` in `SESSION_SETUP`, `Find` in a request carrying a
  SID, a principal's name or a security descriptor) and the client-record calls of
  `SESSION_SETUP` and NFSv4.1's `CREATE_SESSION` (`Connect`, `AddSession`, SMB's
  `Disconnect` a `PreviousSessionId` runs as the session registry's cleanup, and the `Disconnect`
  with `Last` a `Connect`'s decision sends), and a `Disconnect` with `Last` repeated at a newer
  `Gen`, in any handler. SMB's `Close` calls of §4.3, a `TREE_DISCONNECT`'s and a `CREATE`'s on a
  disconnected tree, are outside it too. §7.2's record keeps them, with the calls §4.3 already exempts, and its
  test exempts each by the request's context, never by its operation; §9's invariant A5 names
  those exceptions, and RFC 17 §3.1's and RFC 14 §2.1's sentences on `SESSION_SETUP`'s calls point
  at §4.3. `vfs.Mutates` is unchanged, and RFC 17 §3.1 says the check exempts those calls by
  context; RFC 21's plan's T2.4 changes `vfstest.Mutations` to keep each call's
  reference and answer. T2.1, T5.3, T5.4, T5.7, T6.5, T12.2 and T12.4.
- **A6. RFC 22 §12.1, §16.5 and §18, RFC 14 §9.4 and L36, RFC 17 §5.4: the service refuses a
  stream's rename and disposition.** The adapter refuses an open without `DELETE` first, for
  either: a rename or a disposition through a named stream's open is one call through that open,
  `Rename` or `SetAttr`,
  which the service refuses `ErrAccess` when the open holds no `DELETE` and `ErrInvalid` when it
  does, answered `STATUS_NOT_SUPPORTED` by a new §16.5 row, which an RFC 20 §4.5 table can hold
  only once plan gap 6 settles. A rename whose target names a stream is refused from the request
  alone, whatever the open holds, and §18's §12.1 row and RFC 14's L36 follow. RFC 17 §5.4's
  `renameAt` refuses a stream's open before it looks up either name; RFC 22 §12.1 parses a rename
  target as a `CREATE` path, `$DATA` without case, and §18's §12.1 row adds an existing target, an
  unlinked base name and the target's parse. T2.4 (open state's half; the service's waits for
  the store's streams, plan gap 25), T8.4, T8.5; plan gaps 6 and 25.
- **A7. RFC 7 §3.2 and §3.8, RFC 22 §12.3: on a `windows` share a reserved character from NFS is
  stored in its private-use spelling.** Simone's answer to plan gap 27, with the user's choices: in
  a name given by a call that states `SpellsReservedNames`, as both NFS profiles do, RFC 7's reserved characters and a trailing space or dot are stored
  as RFC 22 Appendix B's code points, at a create, a link, a rename's target and every lookup after
  `.` and `..` are resolved, so an NFS client lists that spelling, finds the entry by either and
  gets `ErrExist` creating one beside the other; a device name stays refused, and from a call that does
  not state it a reserved character stays refused. No migration: v2 starts from a fresh store, and
  v1's rule refused these names; a name a Mac stored with the code points is reachable from NFS
  by that spelling, by design. RFC 21 §7.3 says what an NFS client lists. A `posix` share is
  unchanged and makes no promise
  across protocols. T2.4 (the service's half), T8.1; plan gaps 27 and 28.

## 1. Introduction

### 1.1 What we are building

| | v1 (deleted by RFC 20's epic 1) | v2 |
| --- | --- | --- |
| Reaches files through | `pkg/controlplane/runtime`, which hands out the stores; locks taken and checked in handlers (RFC 20 Appendix B) | `vfs.Service` only, one mutating call per handler (RFC 20 §4.3) |
| Connection, signing, credits, replay | inline in one connection loop in `pkg/adapter/smb` | `core`'s pipeline; SMB's `Security`, `Flow` and `HoldCodec` stages in `smb/protocol` |
| Sign-in | `SESSION_SETUP` decodes Kerberos itself and runs NETLOGON pass-through to the domain controller | `gss`'s mechanisms (RFC 20 §4.4); every secret behind `SignIn` (RFC 18) |
| Held requests | per-handler pending code | `core`'s hold and park, with SMB's bounds by cause (RFC 22 §16.5) |
| Codecs | split between `smbenc`, `header` and handlers | one codec, pure, generated from each command's tagged structs in `smb/ops/<cmd>.go` over `smb/wire`'s runtime; golden vectors and fuzz targets |
| Durable and lease state | in the adapter's session tables | RFC 14's records at the file's primary; the adapter keeps only a connection's state |
| Dialects | 2.0.2 among them | 2.1, 3.0, 3.0.2, 3.1.1; SMB1 and 2.0.2 refused (RFC 22 §3.1) |
| Witness | not served | (cluster) by amendment A1, deferred to the cluster stage (§6.2, point 13) |
| Tests | handlers on real stores | handlers on `memory.New`, errors injected through `vfstest.Faults`; stages on specification vectors; loopback through `core`; the composed node; smbtorture, WPTS, Windows; wire diffs against Samba |

**Dependency limits.** What SMB's packages may import is RFC 20 §2.3's list, which its §7.1 import
test enforces: `pkg/vfs`, `pkg/adapter`, `pkg/adapter/settings`, `pkg/resources`,
`pkg/metrics`, `internal/tlsconfig`, `core`, and SMB's own packages. No SMB package imports
`pkg/identity` or `internal/identity`: sign-in and principal spellings reach it as `vfs.Service`'s
`SignIn`, `ServerNames`, `Spell` and `Find`. `smb/dcerpc` imports no SMB package (RFC 20 §3.1).

**What v2 serves at the end of the plan.** Everything RFC 22 specifies on one node, the first
release's profile (RFC 22 §18, "Where each check runs"). The rows RFC 22 marks **(cluster)** are
built where they are adapter code, and tested only once a second node exists. Witness (RFC 22 §14),
(cluster) by amendment A1, is the exception: it is not built here (§6.2, point 13).

### 1.2 How the plan is organised

Epic 1 fixes what several epics of SMB share before any is built: the request state handlers read,
the handler set and its table, and the callbacks value.
Epic 2 builds what the tests stand on: the SMB handler harness on `memory.New` and
`vfstest.Faults` and golden files cut from Samba captures, over the runner, the `tshark` cut script and
the import test's last two rules that RFC 21's plan's epic 2 builds. Twelve
middle epics follow on three tracks: track A the connection, sessions and RFC 14's wire side;
track B authentication, trees, the RPC services, security descriptors and the wire tests; track C
the data path, metadata and names, locks and notification, and control codes. The integration with
the node waits for S7. The last epic burns every SMB suite down to green at RFC 22 §18's expected
failures and runs the end-to-end, Windows and benchmark rows.

### 1.3 What epic 1 must deliver

- **`smb/protocol`'s request state** (RFC 20 §4.7's `Request.State`, §4.9's `Caps`): the session,
  the tree, `Caps`, the session's `FileId` table and the chain's current open, as handlers read
  them, with stub bodies. Every handler epic, on three tracks, reads it.
- **`smb/ops`' handler set and table** (RFC 20 §4.7, §4.8, §2.5): `Handlers`, holding
  `Deps.VFS`; the one operation table for every dialect, one `core.Row` line per operation;
  empty. RFC 20's epic 6 keeps its empty table in `smb.go`; this subtask moves it here, with the
  error table `smb.go` builds, to `ops/errors.go`. Epic 3 adds
  `ioctl/`, the table the `IOCTL` row dispatches to by control code, with the first control code;
  five epics fill it.
- **`smb/callbacks.go`'s per-client value** (RFC 20 §3.3, RFC 17 §3.2), implementing
  `vfs.Callbacks`, which epic 5 registers at `Connect` and epics 9 and 11 fill.
- **A test with every new package.** `lint-repo`'s `test/new-package-tests.sh` fails a new
  directory with no `_test.go`; each package epic 1 creates lands with a test that can fail
  (rule 10).

`smb/protocol` and `smb/wire` are created by RFC 20's epic 6 (T6.1, T6.3); epic 1 adds to them.

### 1.4 What epic 2 must deliver

RFC 22's suites paragraph (its §18) puts the translation tests, fuzz seeds and the rows that inject
a fault below the server in `unit`; the named smbtorture tests in `smbtorture`, the Kerberos
re-authentication ones in `smbtorture/kerberos`, the MS-FSA cases in `wpts`, the rows reaching one
file over SMB and NFS in `e2e/cross-protocol`, the Linux kernel client rows in `e2e`, the rows that
need Windows in `clients/windows`, the platform clients' workloads in `clients`, `clients/smb21` and
`clients/macos`, fsfuzz's rounds in `fs-fuzz`, and the hour-long profile-container run in `system`.
Every one of those suites is registered already. **Epic 2 registers no red suite**: `unit` keeps no
`known.yaml`, so its tests land green with the epic that makes them pass. Every other suite named
there stays off under `tests.yml`'s data-path skip until the cutover, including the `fs-fuzz`
base cell; its samba control runs nightly on a random block of rounds. `e2e` keeps no
`known.yaml` either, so its SMB rows land green in epic 16, once epic 15 has turned it on.
`smbtorture`, `smbtorture/kerberos`, `wpts` and `system` keep one each, and epic 15 rewrites them for
v2 once `dfs` serves SMB, each v2 failure an entry `status: fail`, `fix: planned`,
`category: feature`, with a reason and `issue: "#…"` naming this plan's epic issue, which exist
before then (`epic-breakdown` Step 6.3, under #3615).

**The catalogue, by source.** Every row lands in the epic that creates what it imports, on
`memory.New` where the adapter's half can fail alone, and again on the composed node or a real
client in epic 16 where the node or the client can change the answer:

- RFC 22 §18's rows and §16.6's table, each mapped in §7 to its subtasks; §18's acceptance rows for
  RFC 20 (§4.4: signing, re-authentication, expired session, ticket addresses; §4.6: credits under a
  hold, the pending ceiling, the multi-session host through a freeze, the share cap, delay causes,
  freeze, grace, full journal; §4.7: chains, the parked pipe `READ`, waiting locks, notify), as
  RFC 20's plan T8.2 asks.
- RFC 20 §7.4's and §7.5's SMB rows: drain under `tar` on SMB 3.1.1, slow client, reconnect after
  a restart, cancel, order, Kerberos and AD.
- RFC 18 §10's Tier 2 SMB rows: not here; RFC 18's plan (#4058), its E9, runs them over this
  plan's E5, E6 and E7 once its S3 holds, an SMB adapter serving through the node.
- RFC 19 §9's SMB rows (maximal access, generic rights, the owner fold, round trips, the SACL,
  access-based enumeration).
- RFC 14's plan's L52 cases that are SMB session steps, which that plan hands to stage 5.
- The protocol suites' own lists: smbtorture's `smb2.*` and `rpc.*` tests and WPTS's MS-SMB2 and
  MS-FSA cases, with `develop`'s `known.yaml` as v1's baseline for parity.
- v1's history and the isolated scenarios: the FSLogix profile-container scenario (#2959's
  checklist: sign-in storm, durable reconnect, sign-out compaction, files past 30 GB, a real Windows
  client).

**What the catalogue leaves out.** RFC 22's **(cluster)** steps, outside the first release's
conformance (RFC 22 §18), Witness's row and a watch across shards among them (amendment A1; §6.2,
point 13); the namespace-move rows of §6.3, which need RFC 27's move (out of scope); and the
profile-container run, needing a Windows host joined to the test domain, until one is
provisioned (§6.2, point 8).

**Test components.** The SMB handler harness and golden files from captures (epic 2), over RFC 21's
plan's epic 2's runner, cut script and import test's call-site and file-size rules. `gsstest`'s NTLM
and SPNEGO initiators come with `gss`'s mechanisms (epic 4), its Kerberos initiator with RFC 21's
plan's epic 13, and the
scripted client with sessions (epic 5), the epics that create the packages they import.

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
>   with subtask ids `<epic>.<n>` (`subtask 4.3`, or `T4.3` for short). No other word names
>   them: not task, ticket, story, step or phase, in headings, tables, ids or prose.
> - **The epic stands alone.** Copy the numbered rules below into the epic document word
>   for word, under their own heading (the rules only, not this instruction, which speaks
>   of "this plan"). The epic document must not refer to this plan, link to it,
>   or say "see the plan". Everything a reader needs to do the epic is in the epic
>   document itself: the RFC sections it implements, the interfaces it builds on, the
>   rules, the subtasks, and a short legend of the names the rules borrow from this plan
>   (E1, E2, S1, the integration epic, …).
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

1. **Independent unit tests, under `-race`.** Each epic carries its own unit tests. It may use
   another epic's implementation once that has landed, `memory.New`, `vfstest.Faults` and
   `vfstest.Null`, the SMB handler harness and its golden files, `gsstest`'s initiators, and
   RFC 20's `testproto` and leak checks. A handler is tested as RFC 20 §7.2 says: on
   `memory.New`, each error an injected one through `vfstest.Faults`, the one-call rule read
   from `memory.New`'s record of mutating calls. A stage is tested without a socket, on
   specification vectors. A loopback row runs over real TCP through `core`. Test at the layer that
   consumes a value (`CLAUDE.md`, "Verifying a change"): a credit grant on the reply the client
   reads, a share flag on the `TREE_CONNECT` reply, a name on the listing that shows it.
2. **Fuzz tests where relevant.** Go native fuzzing on every decoder of bytes a peer sent: each
   command's request, the transform header, negotiate and create contexts (`DHnQ`, `DH2Q`, `DH2C`,
   `RqLs`, `AppInstanceId`), access and share masks, `LOCK` elements, security descriptors, the
   information classes and control-code inputs a client sends, NTLM, SPNEGO and Kerberos tokens, NDR,
   and the `Adapter`-bytes decoder fed truncated, corrupt, older and newer bytes (RFC 22 §16.6).
   The SMB2 header, `NextCommand` included, is RFC 20's plan's T6.1's codec and fuzz target.
   Seeded with golden vectors and reference captures. The property: accepted as a valid neutral
   request or refused, never a panic, never an allocation past the protocol's cap (RFC 20 §5.2, A8),
   never a misread value.
3. **Observability follows RFC 25 and RFC 20 §10.** Every metric, span and log key lives in `core`;
   SMB code records none and supplies names through its tables, so a request's span is
   `adapter.smb.<COMMAND>` (RFC 22 §16.7). RFC 22 §16.7's rows are RFC 20 §10.1's `adapter_` series
   with `protocol="smb"`, recorded by `core` as their producers land. RFC 22 §19's `smb_` series are
   recorded only as RFC 20 §10 or RFC 22 §19 comes to say; until one does, no subtask adds a recorder
   to SMB code. No label, span attribute or log line carries a path, a name, a SID, a principal or a
   client address (RFC 25 §5.4).
4. **Leaks, allocations and profiles.** Every test that runs the pipeline ends with RFC 20's leak
   check, `adaptertest.CheckLeaks` over `internal/prof` (RFC 20's plan, T2.4). RFC 20 §6.10's codec
   gates hold at 0 allocations for `READ`, `WRITE` and `QUERY_INFO` decode and encode, each
   registered in the per-change `unit/adapter-allocs` cell by the subtask that writes it; signing
   and encryption work in place. A change to the session registry or the `FileId` tables reports
   its mutex and block profiles (RFC 20 §6.9).
5. **Known failures shrink.** A test of `smbtorture`, `smbtorture/kerberos` or `wpts` that turns
   green leaves its suite's `known.yaml` in the same change: `dt` fails a run in which a listed test
   passes. Those suites stay off on `feat/storage-v2` until the cutover turns them on; `unit` and
   `e2e` keep no `known.yaml`, so a test there lands green with the subtask that makes it pass.
6. **v2 ignores v1.** v1 is today's `internal/adapter/smb` and `pkg/adapter/smb`, which RFC 20's
   first epic deletes. Nothing is copied from it but what RFC 20 Appendix B keeps: the Kerberos,
   SPNEGO and NTLM mechanism code, lifted from `develop`'s history into `gss`. Behaviour comes from
   RFC 22 and MS-SMB2, never from what v1 did, and RFC 20's import test fails any import of a path
   v1 used.
7. **Real dependencies for properties of those dependencies.** No fake stands in for what the real
   thing does: MS-SMB2's, MS-FSCC's and MS-DTYP's published examples and Samba captures for bytes,
   never vectors made by the codec under test (RFC 20 §5.4); real TCP over loopback for sockets; the
   composed node for a fault below the server; smbtorture, WPTS, fsfuzz, the Linux and macOS clients
   and Windows for what a client does. `memory.New` stands in only for the service behind a handler or
   `gss`, sign-in included, and `vfstest.Faults` only for an error it answers (RFC 20 §4.4, §7.2;
   RFC 18 §10's "Who stands in for what"). RFC 22 §18's "What must not stand in" holds: a single
   node fails no cross-node row, a client that never lets a break time out fails no break row, and a
   failover test that flushes first fails no durability row.
8. **Translate, never decide.** A handler makes at most one mutating service call, beside those
   RFC 20 §4.3 leaves outside that rule (amendments A2 and A5), and branches on no file attribute,
   mode or ACL to decide whether an operation is allowed (RFC 20 §4.3 and its invariant A5); a
   precondition its row carries is the pipeline's (A15). Every mapping of RFC 22 §16 is a pure
   function of the request and the record's `Adapter` bytes, total over its inputs, with a named
   refusal and never a default. SMB keeps nothing durable but those bytes (RFC 22 S9), and what only
   the service can decide is a missing service operation, raised against RFC 17, never a sequence in
   a handler.
9. **Code comment conventions** (`CLAUDE.md`, "Code comments"). A source comment describes the
   code's behaviour and references nothing outside it: no issue or pull request numbers, no CI,
   runner or OS names, no ids from planning documents (epics, subtasks, synchronisation points,
   decisions). A `ponytail:` marker records a knowingly simple implementation, naming its ceiling
   and the upgrade path. A `decision:` marker records deliberate behaviour, naming the rule, why it
   holds and the evidence that would overturn it. RFC 22's notes go at their code sites: its
   `decision:` notes, from old dialects refused (§3.1) to a drain's refusal answered by an interim
   (§16.5), and its `ponytail:` notes on one credit target and hold floor (§3.3), three RPC services
   (§5.2) and the break backoff (§6.3), each where the code that implements it is.
10. **A test must be able to fail.** Keep a test only if a plausible change would make it fail and
    nothing else would catch that change: not the compiler, not the diff, not a later epic's tests.
    A golden vector from a specification or a capture can fail where a round trip cannot (RFC 20
    §5.4); the import test's call-site and file-size rules prove they can by reporting their seeded
    violations. A review rule no test can check stays a review rule.
11. **A symbol is exported only if an interface uses it.** The public surface is RFC 20's:
    `pkg/adapter/smb.New` and `settings.SMB`. Inside, a symbol is exported only for the package that
    calls it: `smb/protocol`'s request state for `smb/ops`, `smb/wire`'s codecs for `smb/ops` and the
    scripted client, RFC 20 §4.4's `gss` surface, RFC 19 §5.1's and RFC 20 §4.9's `translate`
    functions. After S1 nothing E1 exports is renamed, removed or given another type, its fields and
    methods included; the epic that owns a type may only add fields and methods, and so may an
    epic that epic 1's document names for one. A symbol `core` lacks is added to RFC 20 §4.7
    first, by a pull request to the RFC.
12. **Each subtask creates only what it declares.** No empty package and no stub without a caller:
    no `ops/` row, `ioctl/` code, `dcerpc` interface, `translate` function or callbacks method
    before the subtask that fills it and calls it. A package, a stage or a test helper lands with
    its first consumer.
13. **Nothing deferred is lost.** A subtask that leaves out part of an RFC 22 obligation, or of a
    row of RFC 20's deferral ledger it took over, names it in its epic document with the owner that
    brings it back.

The skill's profiling rule is folded into rule 4; rules 8 and 13 are added, the first because
RFC 20 §2.1 makes translation the adapter's whole job, the second because RFC 22's epics take over
rows of RFC 20's deferral ledger.

## 2. Epics at a glance

| # | Epic | Content | Subtasks | Man-days | Track | Blocks |
| --- | --- | --- | --- | --- | --- | --- |
| E1 ⛔ | SMB surface | `smb/protocol`'s request state; `smb/ops`' handler set and table; the callbacks value | 3 | 3 | team | all |
| E2 ⛔ | Test foundations | the SMB handler harness on `memory.New` and `vfstest.Faults`; golden files cut from Samba captures (the import test's call-site and file-size rules are RFC 21's plan's E2); the service's halves of A3 and A7, plan gap 23 and the stream's name of plan gap 25 (the service's other stream work is deferred, §6.5), and open state's half of A6 | 4 | 7.75 | team; T2.4 and T2.5 in B | E3 to E14, but T2.4, beside E3, only T6.1, T8.1 and T8.5, and T2.5, after S2b, only the rows of plan gaps 23 and 25 |
| E3 | Negotiation and the connection's stages | `NEGOTIATE`, `Caps`, signing, encryption, preauthentication, credits, the message-ID window, `HoldCodec`, the error table and its totality test, the `ioctl/` table, `ECHO`, `CANCEL` | 9 | 24 | A | E5; E6, E8 and E13 (partly); S4 |
| E4 | Authentication mechanisms | `gss`: `Exchanges`, NTLM, Kerberos, SPNEGO, `Identity`, `gsstest` (the Kerberos side is RFC 21's plan's E13) | 6 | 17.5 | B | E5; S4 |
| E5 🔀 | Sessions | `SESSION_SETUP`, `LOGOFF`, the session registry, the client record, re-authentication, expiry, multichannel, `PreviousSessionId`, the scripted client | 8 | 15 | A | E9; E14 (partly); S4 |
| E6 | Trees, IPC$ and the RPC services | `TREE_CONNECT`, share flags, keyless confinement, DCE/RPC, named pipes, srvsvc, wkssvc, lsarpc | 5 | 18.5 | B | E5, E9, E11 and S4 (partly); E16 |
| E7 | Opens and the data path | `CREATE`, `CLOSE`, `READ`, `WRITE`, `FLUSH`, `FileId`s, path resolution, access translation, `Adapter` bytes | 8 | 21 | C | E8; E6, E9, E11 to E13 (partly) |
| E8 | File information, directories and names | information classes, `QUERY_INFO`, `SET_INFO`, `QUERY_DIRECTORY`, rename and link, the name mapping, streams, reparse points | 8 | 22 | C | E11 to E13 (partly), E16 |
| E9 | Leases, breaks and held requests | caching requests, break callbacks and acknowledgements, `Revoked`, holds by cause | 6 | 18 | A | E10; E11 (partly) |
| E10 | Durable and persistent handles, and replay | durability on `CREATE`, reconnect, replay, app instance takeover | 5 | 13 | A | E16 |
| E11 | Byte-range locks and change notification | `LOCK`, waiting locks, `CHANGE_NOTIFY` | 5 | 14 | C | E16 |
| E12 | Security descriptors and quotas | the descriptor codec, `translate`'s descriptor functions, principals by SID, security and quota classes | 7 | 20.5 | B | E16 |
| E13 | Control codes and Previous Versions | the `ioctl/` codes of Appendix F, server-side copy; snapshots parked (§6.5) | 4 | 9 | C | E16 |
| E14 🔀 | Wire tests against Samba | the ordered comparison and its runner, SMB scripts per area, the divergence list, the nightly suite | 7 | 18 | B | E16 |
| E15 🔀 | Integration with the node | settings, the SMB suites turned on | none | planned after S7 | team | E16 (partly) |
| E16 🔀 | E2E green | in-process rows, every SMB suite burned down to green, e2e, Windows and system rows, cross-protocol rows, benchmarks, pins | 7 | 22.5 | team | none |
| | **Total** | | **92** | **243.75** | | |

**Plan estimate: 92 subtasks, 243.75 man-days, not counting epic 15.**

Nor T16.3, the SMB suites' burn-down, which is planned after E15 as E15 is (§6.2, point 12), nor
the two rows parked in §6.5's deferral ledger: T13.4's Previous Versions and T16.1's remote outage
on the composed node.

The estimate `N = round(3017 / 400) = 8` against twelve middle epics. RFC 22 maps some twenty
commands, about thirty information classes, twenty control codes and four RPC services, in areas
that share little state, one per group of chapters; `gss`, RFC 20 §4.4's, is an epic of its own so
that it can move to another owner whole (§6.2); and the wire tests, which RFC 20's plan's ledger
hands to this plan, are a seam of their own.

Legend: ⛔ blocks every epic after it; 🔀 waits for or opens a synchronisation point.

## 3. Synchronisation points, blockers and the split

### 3.1 Dependency graph

```mermaid
flowchart TD
  R1(["RFC 20 S1 core surface frozen"]):::sync --> E1["E1 SMB surface ⛔"]:::blocker --> S1(["S1 SMB surface frozen"]):::sync
  S1 --> E2["E2 Test foundations ⛔"]:::blocker
  R2(["RFC 20 S2 and T6.1"]):::sync --> E2
  E2 -- "but T2.4 and T2.5" --> S2(["S2 SMB test foundations in CI"]):::sync
  subgraph A["Track A"]
    E3["E3 Negotiation and stages"] --> E5["E5 Sessions 🔀"]:::sync
    E5 --> E9["E9 Leases, breaks, holds"] --> E10["E10 Durable handles, replay"]
  end
  subgraph B["Track B"]
    E4["E4 Authentication mechanisms"]
    E6["E6 Trees, IPC$, RPC services"]
    E12["E12 Security descriptors"]
    E14["E14 Wire tests 🔀"]:::sync
  end
  subgraph C["Track C"]
    E7["E7 Opens and data path"] --> E8["E8 Information and names"]
    E11["E11 Locks and notification"]
    E13["E13 Control codes, snapshots"]
  end
  S2 --> E3 & E4 & E6 & E7 & E12 & E13 & E14
  E2 -. "T2.4, beside E3" .-> E6 & E8
  S2b(["S2b stream and directory RFC changes"]):::sync -. "T2.5" .-> E7 & E8 & E9 & E10
  E3 -. "ioctl table" .-> E6 & E8 & E13
  E4 --> E5
  E7 -. "CREATE, READ, WRITE rows" .-> E6
  E6 -. "TREE_CONNECT" .-> E5
  E6 -. "TREE_CONNECT" .-> E9
  E6 -. "TREE_CONNECT" .-> E11
  E7 -. "CREATE" .-> E9
  E7 -. "FileIds" .-> E11
  E7 -. "SecD on CREATE" .-> E12
  E8 -. "QUERY_INFO, SET_INFO rows" .-> E12
  E7 -. "opens" .-> E13
  E8 -. "volume serial" .-> E13
  E8 -. "name mapping" .-> E11
  E9 -. "callbacks, park" .-> E11
  E5 -. "scripted client" .-> E14
  S3(["S3 SMB scaffold on core: RFC 20 S3 and T6.3"]):::sync -. "loopback" .-> E3
  S3 --> S4(["S4 a guest session over loopback"]):::sync
  E3 & E4 & E5 --> S4
  E6 -. "T6.1's guest flag, plan gap 19" .-> S4
  S4 -. "loopback rows after T6.1" .-> E6
  S4 -. "loopback rows" .-> E11
  S4 --> S4b(["S4b a signed session over loopback"]):::sync
  S4b -. "T6.1's signing and encryption rows" .-> E6
  S4b -. "lease and durable loopback rows" .-> E9 & E10
  S5(["S5 composed in-process node: #4050 E3's nodetest, RFC 20 E7"]):::sync -. "DittoFS side" .-> E14
  S5 -. "in-process rows" .-> E16["E16 E2E green 🔀"]:::sync
  S6a(["S6a local sign-in: RFC 18 plan S2"]):::sync -. "authenticated rows, with RFC 18 plan E8" .-> E16
  S6a -. "NTLM sign-in" .-> S4b
  S6a -. "rows where SignIn, Spell or Find succeeds" .-> E4 & E5 & E6 & E12
  S6b(["S6b directory sign-in: RFC 18 plan E5 to E7"]):::sync -. "AD rows" .-> E16
  S6b -. "Kerberos rows" .-> E4
  S7(["S7 the node serves SMB: #4050 S3, RFC 20 E7 on #4050 S2"]):::sync --> E15["E15 Integration with the node 🔀"]:::sync
  E15 -. "suites on" .-> E16
  E6 & E8 & E10 & E11 & E12 & E13 & E14 --> E16
  classDef blocker stroke:#c0392b,stroke-width:3px
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

### 3.2 Synchronisation points

How they join RFC 20's plan: S1 follows its S1, S2 its S2 and T6.1, S3 is its S3 with T6.3, and S7
holds its S4 and its epic 7.

- **S1 SMB surface frozen** (after E1, which starts at RFC 20's S1, when `core`'s §4.7 surface and
  `Bind`'s body exist). The request state, the handler set and its table and the callbacks value
  compile with stub bodies. Unblocks E2.
- **S2 SMB test foundations in CI** (after E2 but T2.4 and T2.5, which run beside E3 and after S2b
  (§3.4); E2 needs RFC
  20's S2, the import test in CI, and its T6.1, `smb/wire`'s framer and header codec). The handler
  harness runs a row on `memory.New`, golden files load from the capture corpus, and the import
  test, RFC 21's T2.6, reports its two new seeded violations. Unblocks every middle epic but those
  that wait on another epic.
- **🔀 S2b the stream and directory RFC changes** (outside: the RFC pull requests of plan gaps 23
  and 25, which settle them). RFC 17 §3.0's `OpenRequest` names a stream, and RFC 14 §2.4
  grants no caching grant and no durability (§8.1) on a directory. Unblocks T2.5, and
  through it T9.2's directory row and T10.1's directory case.
  T7.5's stream `CREATE` and the stream rows of T8.4, T8.5 and T8.8 also wait for the store to
  list and create named streams (plan gap 25).
- **🔀 S3 SMB scaffold on core** (outside: RFC 20's S3 with its T6.3). An SMB connection runs
  through `core`'s pipeline over loopback, every command answered not supported. Unblocks E3's
  loopback rows and, with E3, E4 and E5, S4.
- **🔀 S4 a session over loopback** (after E3, E4 and E5, S3, and this plan's T6.1's guest flag, plan
  gap 19). The scripted client negotiates each dialect and sets up a guest session, anonymous with
  no `SignIn` (RFC 22 §4.1, RFC 18 §3.6), to a share with its guest flag set (plan gap 19). Unblocks
  the loopback rows of E6 and E11.
- **🔀 S4b a signed session over loopback** (after S4 and S6a). NTLM through `gsstest`'s initiators
  against `memory.New`'s `SignIn`, signed and sealed. Unblocks the signing and encryption rows of
  this plan's T6.1, and the loopback rows of E9 and E10, since a guest gets no lease and so no
  durable handle (RFC 22 §4.4).
- **🔀 S5 composed in-process node** (outside: #4050's epic 3 builds `internal/node/nodetest`, which
  serves SMB with RFC 20's epic 7; §6.2, point 3). It needs `internal/node`, so it lands with RFC
  20's epic 7, not before. Unblocks E14's DittoFS side and E16's in-process rows.
- **🔀 S6a local sign-in** (outside: RFC 18's plan (#4058), its S2; §6.2 point 1). NTLMv2 against a
  local NT hash, and `Spell` and `Find`, behind `vfs.Deps.Auth` and `vfs.Deps.Names`. Until it
  lands, `SignIn`, `Spell` and `Find` answer `ErrAccess`, `memory.New`'s included. Unblocks S4b,
  the rows where they succeed (T4.2, T4.5, T5.3, T5.8, T6.5, T12.2, T12.3) and,
  once its E8 composes identity into the node, T16.1's and T16.2's authenticated rows. Codec and
  vector rows, and every `SignIn` error injected through `vfstest.Faults`, do not wait.
- **🔀 S6b directory sign-in** (outside: RFC 18's plan (#4058), its E5 to E7: Kerberos and the PAC,
  the directory, pass-through). Unblocks T4.3's Kerberos rows at its E5, T16.1's ticket addresses,
  T16.4's Kerberos and AD row and T16.5.
- **🔀 S7 the node serves SMB** (outside: #4050's S3 for SMB, RFC 20's epic 7 on #4050's S2).
  Reconcile builds the SMB adapter through `smb.New` while its record enables it, `node.New`
  building none (#4050's D11), and `dfs` serves it. Unblocks E15.

### 3.3 Blockers

| Epic | Blocks | Why |
| --- | --- | --- |
| 🔀 RFC 20 S1 | E1 | `core`'s surface and `Bind` are what E1's types plug into |
| ⛔ E1 | E2, and through it every epic | the request state and handler set every handler epic writes against |
| 🔀 RFC 20 S2 and T6.1 | E2 | the import test every SMB package runs under, and `smb/wire`'s header the harness decodes |
| ⛔ E2 | E3, E4, E6, E7, E12, E13 and E14, through S2, but T2.4 and T2.5 | the harness every handler test runs on, and RFC 21's T2.6 import test from the first SMB package |
| T2.4 | T6.1, T8.1 and T8.5 | the service's halves of A3 and A7 and open state's half of A6, that T6.1's `MaximalAccess`, T8.1's names made over NFS and T8.5's stream rename rely on (T8.5's stream row also waits for plan gap 25) |
| T2.5 | the rows of plan gaps 23 and 25 in E7, E8, E9 and E10 | the service's change of plan gap 23 and the stream's name of gap 25, after S2b: no caching grant and no durability on a directory, a stream's name in `OpenRequest` |
| E3 | E5; E6, E8 and E13, partly; S4 | a session needs a negotiated connection, its signing keys and credits; the pipe, reparse and file control codes are rows of T3.5's `ioctl/` table |
| E4 | E5; S4 | T5.3 drives every mechanism and `Identity`, and T5.8 signs in through `gsstest`; E4 but T4.3 starts after T2.4, at S2 + 2.75, and ends inside E3, at S2 + 16.25; T4.3 follows T6.4 (§3.4) |
| 🔀 E5 | E9; E14, partly; S4 | breaks go to sessions; the wire scripts drive the scripted client |
| E6 | E5, E9, E11 and S4, partly | T5.5's tests of a related `TREE_CONNECT` and E9's and E11's loopback rows need a tree (T6.1), and S4's guest session a share with T6.1's guest flag (plan gap 19) |
| E7 | E8; E6, E9, E11, E12 and E13, partly | queries, locks, descriptors and control codes resolve E7's `FileId`s; leases and `SecD` ride on `CREATE`; pipes on `IPC$` are reached through E7's `CREATE`, `READ` and `WRITE` rows (T7.5); `TREE_DISCONNECT` closes the opens of T7.2's table |
| E8 | E11, E12 and E13, partly | a notification spells names as a listing does (RFC 22 §8); the security and quota classes go through `QUERY_INFO` and `SET_INFO`'s rows; a snapshot's volume serial is T8.3's |
| E9 | E10; E11, partly | a durable handle needs a lease with handle caching or a batch oplock; locks and notify use the callbacks value and park as E9 leaves them |
| 🔀 S3 | E3, partly; S4 | E3's loopback rows and the first session need SMB on `core` |
| 🔀 S4 | E6 and E11, partly; S4b | their loopback rows need a session |
| 🔀 S4b | E6, E9 and E10, partly | T6.1's signing and encryption rows need a signed session, and a lease or durable handle an authenticated one (RFC 22 §4.4) |
| 🔀 S5 | E14 and E16, partly | the DittoFS side of a wire test and every in-process row need the composed node |
| 🔀 S6a | S4b; E4, E5, E6, E12 and E16, partly | a `SignIn` that succeeds, and `Spell` and `Find` that answer: NTLM and names on `memory.New` at RFC 18's plan's S2, on the composed node at its E8 |
| 🔀 S6b | E4 and E16, partly | Kerberos at RFC 18's plan's E5; a domain user's session needs pass-through, the PAC and the directory |
| 🔀 S7 | E15 | no node to wire into, no `dfs` serving SMB |
| 🔀 E15 | E16, partly | the SMB suites run only once `dfs` serves SMB and the data-path skip lets them |
| E6, E8, E10, E11, E12, E13, 🔀 E14 | E16 | the suites, end-to-end rows and benchmarks run every area |

### 3.4 Splitting the work

- **Track A: E3, E5, E9, E10.** The connection and its security, then sessions, then RFC 14's wire
  side: leases, breaks, holds, durable handles and replay. It starts at S2 with `NEGOTIATE` and the
  stages on specification vectors, runs its first loopback rows at S3, and its session setup waits
  for E4 but T4.3, which track B starts after T2.4 and finishes inside E3; its first session
  (S4), a guest's,
  waits for no sign-in but for T6.1's guest flag (plan gap 19), and its signed one (S4b) for RFC
  18's plan's S2 (S6a). E9 needs E7's `CREATE` and E6's `TREE_CONNECT`, which tracks C and B finish
  well before. At 70 man-days this is the workload's critical path. Track B is longer, but the
  workload waits for neither its E12 nor its E14.
- **Track B: E2's T2.4, E4 but T4.3, E6's T6.1 to T6.4, T4.3, T6.5, E12, E14, and T2.5 as soon
  as S2b lands.** The amendments below the adapter, then authentication, then trees and the RPC
  services, then security descriptors, then the wire tests.
  T2.4 comes first, beside E3: it gates only T6.1, T8.1, T8.5 and the rows of plan gaps 23 and 25,
  and ends at S2 + 2.75, before track C reaches E8 at S2 + 21; T2.5, the service's change for plan
  gap 23 and gap 25's stream name, waits for S2b and for no subtask of the first mount. E4 follows
  because E5 needs it, and its Kerberos subtask T4.3 waits until after T6.4: the first mount needs no
  Kerberos, and T4.3's rows wait for S6b anyway. T2.4 and E4 but T4.3, 16.25 man-days, end inside
  E3's 24, so E5 starts no later. In E6, `TREE_CONNECT` comes first because every file
  request needs a tree. E14's runner and scripts are built against Samba alone and its DittoFS side
  waits for S5. At 78.25 man-days the track ends after track A; it then takes E16's in-process rows
  (T16.1, T16.2) as S5 and their epics allow.
- **Track C: E7, E8, E13, E11.** The data path, then file information and names, then control codes,
  then locks and notification, all on the open E7 resolves. E13 goes before E11 because E11 waits
  partly on E9 (track A, about man-day 57 of the tracks, which start at S2) and E13, with
  Previous Versions parked (§6.5), on nothing outside the track but T3.5's `ioctl/` table, which
  track A lands inside E3, well before: E11 then starts about man-day
  52 of the tracks instead of 43. Within E8,
  `QUERY_INFO` and `SET_INFO`, the end of file included, come before directories, reparse points
  and streams. At 66 man-days.
- **The team.** E1 and E2 but T2.4 and T2.5 before the tracks, which start at S2 without them; E15
  at S7; E16 after the tracks. E1, E2 but T2.4 and T2.5, and E16, 29.5 man-days, are the
  difference between the tracks' 214.25 and the plan's 243.75.
- **The FSLogix workload.** One VHDX of 10 to 30 GB per user, held open through one handle all
  session, overwritten at random in 64 KiB pieces, and truncated at sign-out. It can first run at
  three points, each as early as the dependencies allow:
  1. **Its I/O shape, in process**, once E5's guest session, E6's T6.1, E7, and E8's T8.3 and T8.4
     have landed and S5 holds: the scripted client drives one handle, random 64 KiB overwrites
     across a 30 GB file, `FLUSH` and the sign-out truncate, over a guest session to a share with
     its guest flag set (plan gap 19). A guest gets no lease and so no durable handle (RFC 22
     §4.4); this proves the data path, not the handle.
  2. **With its lease and a durable or persistent handle**, once E9 and E10 have landed and S6a
     holds, so the session is authenticated and joins a client: the same run with an RWH lease, a
     persistent handle on a continuously available share, and a 10 s blip reconnected (T16.2).
  3. **With Windows, FSLogix and AD sign-in**, once S6b and S7 hold and E15 has turned the suites
     on: RFC 22 §18's profile-container row in `system`, at 30 GB per file (T16.5).

### 3.5 What #4053's path needs

#4053's path is a Linux client, `mount.cifs` and `smbclient`, signed in with NTLM and with
Kerberos as an AD user. A Linux client asks for leases and durable handles but works without
them, and reads a security descriptor only with `cifsacl`. The first mount, NTLM with a local
user, comes before AD:

- **First mount, NTLM with a local user:** E1 to E3, E4 but T4.3, E5, E7, T6.1 to T6.4, T8.1 to
  T8.6, and E15, T8.4's and T8.5's answers for a stream excepted: they wait for plan gaps 6 and
  25, so the first mount ships open state's refusal of a stream's rename, tested in
  `pkg/openstate` (T2.4), and `renameAt`'s earlier refusal comes with the store's streams (plan
  gap 25); T16.4's `mount.cifs` and `smbclient` rows signed in with NTLM, but RFC 20 §7.5's
  reconnect, cancel and order rows, which need E10, E11 and E9; sign-in at #4058's S2 and E8
  (S6a), and S7. About 114.25 man-days: the figures of E1 to E8 named, less about 14.5 for T2.5
  (1), T4.3 (4), T6.5 (3.5), T8.7 (3) and T8.8 (3), and not counting T16.4's rows or E15, planned
  after S7. The critical path is E1 → E2 but T2.4 and T2.5 → E3 → E5, 46 man-days in series,
  then S7. The other tracks reach the first mount sooner, S2 being at 7: track B's T2.4, E4
  but T4.3 and T6.1 to T6.4 at 38.25 (7 + 2.75 + 13.5 + 15), and track C's E7 and T8.1 to T8.6
  at 44 (7 + 21 + 16).
- **Then Kerberos and AD:** T4.3, and T16.4's Kerberos and AD row once S6b holds (#4058's E5 to
  E7).
- **Off it:** E9 to E14, T6.5, T8.7, T8.8, and the rest of E16. #4053's stress run is not this
  plan's: #4053 lists its harness as unowned.

E6 and E8, which the path splits, ship whole with the earlier release, and E4 with the later one,
since T4.3's rows wait for S6b and an epic issue sits under one roadmap epic (§1.5).

## 4. Directory layout proposed for epic 1

```text
pkg/adapter/
  settings/                   RFC 20's E1, renamed by #4000; this plan adds no field
  smb/                        RFC 20's E1 and E6: New
internal/adapter/
  gss/                        RFC 21's plan's E13: Context, the Kerberos mechanism, Exchanges over one leg, Identity, MIC; E4: the NTLM and SPNEGO mechanisms, Exchanges' second leg, Identity's Secret arm (RFC 20 §4.4)
    gsstest/                  RFC 21's plan's E13: the Kerberos initiator; E4: the NTLM and SPNEGO initiators; tests accept through gss on memory.New
  translate/                  E7 (access masks), E8 (attributes, times, Fit), E12 (descriptors)
  adaptertest/
    smbclient/                E5: the scripted client (RFC 20 §8.2)
    imports_test.go           RFC 20's E2; RFC 21's plan's E2 (its T2.6): entry call sites, the 800-line allowlist
  smb/
    smb.go                    RFC 20's E6: New; builds the stages, serves E1's table
    callbacks.go              E1 type; E9 (RecallGrant, Revoked), E11 (LockWaitOver, Notify)
    wire/                     RFC 20's E6: NetBIOS framer, header, codec generator and runtime
      fileid.go               E1: FileID
      transform.go            E3
      names.go                E8: RFC 22 Appendix B's mapping
    protocol/                 RFC 20's E6: Router; E1: State, Conn, Negotiated, Session, Tree, Open, FileIDs, Caps
      security.go             E3: signing, encryption, preauthentication
      credits.go              E3: Flow, the message-ID window
      hold.go                 E3: HoldCodec
      sessions.go             E5: the session registry
    ops/                      E1: Handlers and the table; <cmd>.go per command, in its epic
      codec_gen.go            generated from the commands' tagged structs; each command's epic regenerates it
      errors.go               E1: the error table, moved from smb.go; E3: RFC 22 §16.5's rows
      ioctl/                  E3 table; one file per control code: E3, E5, E6, E8, E13
    dcerpc/                   E6: NDR, PDUs, interfaces by opnum; imports no SMB package
      srvsvc/  wkssvc/  lsarpc/                E6
test/
  pcap-corpus/smb/            E2: Samba captures per command area
  wire/                       E14: differential runner, SMB scripts, divergence list
```

`adaptertest/smbclient/` and `test/wire/` are not in RFC 20 §2.5 or RFC 20's plan §4; §6.2 lists
them.

### 4.1 Code sketch

The sketch is illustrative: `core.Row` is RFC 20 §4.7's, `core.Request` and `vfs.OpenRequest`
are as `feat/storage-v2` has them, and the SMB names are planned, for the epic documents to
decide. A command is one file, `ops/<cmd>.go`: its request and reply structs, tagged for SMB2's
generated codec, and its handler, which never sees a byte (RFC 20 §4.3, §5.1). Its row is one
`core.Row` line of the table (E1's table, E7's row):

```go
// smb/ops/create.go (planned: E7's structs and body; E9 and E10 add their contexts)
type CreateRequest struct { // MS-SMB2 2.2.13, abridged
	DesiredAccess     uint32
	ShareAccess       uint32
	CreateDisposition uint32
	CreateOptions     uint32
	Name              string          `smb2:"offset=NameOffset,len=NameLength,utf16"`
	Contexts          []CreateContext `smb2:"chain"`
}
type CreateResponse struct{ /* ... */ }

func (h *Handlers) Create(
	ctx context.Context, r *core.Request, req CreateRequest,
) (CreateResponse, error) {
	st := r.State.(*protocol.State)            // the session, the tree and the FileId table (T1.1)
	dir, name, err := h.walk(ctx, r, req.Name) // read-only Lookups from the tree's root (T7.3)
	if err != nil {
		return CreateResponse{}, err
	}
	res, err := h.VFS.Open(ctx, r.Call, vfs.OpenRequest{ // the one mutating call
		Dir: dir, Name: name,
		Disposition: translate.Disposition(req.CreateDisposition),
		Access:      translate.Access(req.DesiredAccess), // MAXIMUM_ALLOWED passes through (A3)
		Deny:        translate.Deny(req.ShareAccess),
	})
	if err != nil {
		return CreateResponse{}, err // the error table answers it (RFC 22 §16.5), never the handler
	}
	id, err := st.Files.Add(protocol.Open{ // the volatile half in the session's table (T7.2)
		Tree:         st.Tree.ID,
		Ref:          res.Ref,
		WriteThrough: req.CreateOptions&wire.FileWriteThrough != 0,
	})
	if err != nil {
		// Add refuses a tree disconnected while Open ran: T7.2 adds the Close of res.Ref here (RFC 20 §4.3).
		// Any other failure makes no second call: the open ends with its session, or at its Timeout if kept.
		return CreateResponse{}, err
	}
	return CreateResponse{
		Persistent: id.Persistent, Volatile: id.Volatile, File: res.File,
		Grant: res.Grant, MaximalAccess: res.MaximalAccess, // as the service answered them; MxAc by A3
	}, nil
}

// smb/ops/table.go (planned: E1's table, E7's row)
core.Row(wire.Create, "CREATE", core.NeedsTree, h.Create)
```

The one-call record leaves out `SignIn`, `Find`, session setup's client-record calls (amendment
A5) and the `Close` calls RFC 20 §4.3 names.

## 5. The epics in detail

### Epic 1 - SMB surface ⛔

**Epic 1 estimate: 3 subtasks, 3 man-days.**

What several epics on different tracks read or fill before any of them is built, with stub bodies.
At the end the branch builds, every new package has a test that can fail, and S1 holds.

RFC sections: RFC 20 §4.7's `Request.State`, §4.8 (one table for every dialect), §4.9's `Caps`,
§3.3's callbacks value, §2.5's `ops/`.

- T1.1 `smb/protocol`'s request state: `State`, `Conn`, `Negotiated`, the session, the tree, `Open`, `Caps`, the
  session's `FileId` table and the chain's current open, as handlers read them through `r.State`,
  with `wire/fileid.go`'s `FileID`.
- T1.2 `smb/ops`: `Handlers` holding the service, the table for every dialect, one `core.Row` line
  per operation; RFC 20's empty table moved here, and the error table of
  `smb.go` to `ops/errors.go`.
- T1.3 `smb/callbacks.go`: the per-client value implementing `vfs.Callbacks`, `RecallAny` nil as
  RFC 17 §3.2 has it for SMB.

### Epic 2 - Test foundations ⛔

**Epic 2 estimate: 4 subtasks, 7.75 man-days.**

**Built by RFC 21's plan.** [RFC 21's plan](rfc-21-nfs-plan.md)'s epic 2 builds, and prices, the
pieces both adapters share (its T2.4, T2.5, T2.6) and the protocol-neutral handler runner (its
T2.2). So T2.1 below keeps only SMB's harness, over that runner and `vfstest.Mutations`' record;
T2.2 keeps only the Samba captures, cut with RFC 21's T2.5, a `tshark` script beside
`normalize.py`. The import test is RFC 21's T2.6, so this epic has no T2.3, and the other
subtasks keep their numbers. The figure above counts only what is left here.

What every SMB test stands on (§1.4), and, beside E3, what the service owes this pull request's
amendments, plan gap 23 and gap 25's stream name before T6.1, T8.1, T8.5 and those gaps' rows rely
on it (T2.4, 2.75 man-days, and T2.5, 1 man-day after S2b).
No red suite is registered: `unit` holds no known failures, and the SMB protocol suites are off on
the branch until the cutover.

RFC sections: RFC 20 §5.4 (golden vectors from specifications and captures), §7.1 (entry call
sites, file sizes), §7.2 (handlers on `memory.New` and `vfstest.Faults`).

- T2.1 The SMB handler harness: golden request bytes through a row (`Decode`, `Resolve`, `Role`,
  `Call`, `Encode`) with a built request state, against `memory.New`, errors injected through
  `vfstest.Faults`; the one-call rule read from `memory.New`'s record, the calls RFC 20 §4.3
  leaves outside it not counted (amendments A2 and A5), the reply bytes compared, an error mapped
  through a given table; `vfstest.Mutations` changed to keep each call's reference and answer, so
  the harness exempts a call by the request's context, never by its operation (RFC 20 §7.2), and
  `pkg/vfs/service.go`'s comment on `Mutates` says so, as RFC 17 §3.1 now does: the calls RFC 20
  §4.3 leaves outside the rule are true for it, and the check exempts them by context; its
  own test proving a second mutating call and a wrong byte each fail it, so do a `FreeState` with
  no revoked answer before it, a `Connect` on a leg that does not complete its setup and a `Find`
  in a `READ`, and that
  a session setup's `SignIn` and `Connect`, a `Find` per SID before one `SetAttr`, and the `Close`
  calls of a `TREE_DISCONNECT` and of a `CREATE` whose tree was disconnected while it ran, do not.
- T2.2 Reference captures: a script recording Samba per command area into `test/pcap-corpus/smb`,
  against the AD domain controller and Samba member of `test/fsfuzz`'s fixture rather than a
  second fixture, cut into golden files with `tshark` at recording time.
- T2.4 The service's halves of amendments A3 and A7 and open state's half of A6, on
  `develop`, beside E3 and before T6.1, T8.1 and T8.5 rely on them: RFC 7 §3.8's
  private-use spelling of a reserved character, or a trailing space or dot, in a name an NFS call
  gives on a `windows` share, at every name it looks up or stores (A7), tested on `memory.New` as
  RFC 7's §3.8 names row says: the listing shows the spelling, both spellings find the one entry, a
  create of one beside the other is `ErrExist`, the same name created by an SMB call is
  `ErrInvalid`, and a `..` lookup from NFS finds the parent, since `..` is resolved before the
  spelling. The spelling is done in `internal/vfs`, before the store's `entity.ValidateName`
  (`pkg/metadata/entity/names.go`, called from `kvstore/namespace.go`), which takes no protocol and never rewrites a name; the
  device check runs on the NFS name before the spelling, since `reservedDevice` cuts at the first
  `.` and `CON` U+F029 would pass it, and gains RFC 7 §3.8's added names; the `NamesWindows`
  comment and `names_test.go` change with it. `Root`'s `MaximalAccess`
  computed for `ForOpen(false)` (RFC 17 §3.0); open state's `CheckChange` refusing a rename
  through a named stream's open (RFC 14 §9.4). Tests: a privileged admin's
  `Root` over SMB; on `memory.New`, the refusals A3 leaves to the service, a maximal open refused
  for each of RFC 19 §3.4's two reasons, and a backup-intent maximal open (RFC 19 §3.5): an
  unprivileged caller's granted no right only privilege gives, an admin's answering a
  `MaximalAccess` with none, and an admin's maximal open with no backup intent, the DACL granting
  `READ`, granted `READ` alone (what `forOpen` before the grant guards); RFC 14's L36 rename case
  in `pkg/openstate`.
- T2.5 The service's change of plan gap 23 and the stream's name of plan gap 25, after S2b,
  before T9.2's directory row, T10.1's directory case and T7.5's stream `CREATE`: the service
  asking open state for no caching grant and no durability (RFC 14 §8.1) on a directory,
  `pkg/vfs`'s `OpenRequest` carrying a stream's name, and the service refusing an open that names
  one with `ErrInvalid`, a reconnect included, before it creates or truncates anything, until the
  store has streams.
  Tests: a caching grant asked on a directory granted none, with no key recorded; a persistent open
  asked on a directory closed by its session's disconnect, and its reconnect refused; an open naming
  a stream refused `ErrInvalid`, never answered with the base file, nothing created or truncated.
  Passing the stream to open state and the rows that need a stream to exist wait for the store to
  list and create named streams (RFC 17's plan, §5 point 3's `Files.Streams`; plan gap 25), and
  come with `renameAt`'s branch refusing a rename through a named stream's open before either name
  is looked up (RFC 17 §5.4): a `SetAttr` setting `DeleteOnClose` through that open refused
  `ErrInvalid`, the base file kept, and a `Rename` through it refused `ErrInvalid` on
  `memory.New`, before T8.8's wire row. That part is deferred (§6.5).

### Epic 3 - Negotiation and the connection's stages

**Epic 3 estimate: 9 subtasks, 24 man-days.**

**Built by RFC 21's plan.** [RFC 21's plan](rfc-21-nfs-plan.md) built two pieces this epic only
calls: `core`'s `ErrorTable.Gaps` and `NotFailures` (its T16.11), which T3.8 calls, and
`adaptertest.FlowConformance` (its T8.5), which T3.6 calls. The figure above was set when T3.8 was
to build the first, and is kept, since no plan prices that piece alone; it never counted the second.

Everything a connection does before and around a session: the dialect and its capabilities, the
algorithms, signing, encryption and the message-ID window in `Security`, credits in
`Flow`, held and cancelled requests in `HoldCodec`, and the error table every handler's answer
goes through. Stages are tested without a socket from S2; their loopback rows run at S3.

RFC sections: §3.1, §3.2, §3.3's credits and pending ceiling, §4.1's signing and encryption rules,
§16.5's table, chain paragraph, `core`'s refusals and the roles a drain serves; Appendix F's
`VALIDATE_NEGOTIATE_INFO`; §10's `IOCTL` header rules; Appendix G's `NEGOTIATE`, `ECHO` and
`CANCEL`; RFC 20 §4.5, §4.7's `Security`, `Flow` and `HoldCodec`, §5.5, §7.3, and
§2.5's `ioctl/`.

- T3.1 `NEGOTIATE`'s tagged structs: request, response and negotiate contexts (preauthentication,
  encryption, signing, netname read and not checked; compression, RDMA and transport capabilities
  not offered); an SMB1 negotiate recognised; its golden vectors in the codec's suite.
- T3.2 `NEGOTIATE`: the highest of 3.1.1, 3.0.2, 3.0 and 2.1; SMB1 answered with the multi-protocol
  response or closed; 2.0.2 alone `STATUS_NOT_SUPPORTED`; capabilities exactly as §3.1's table, "if
  asked" bits only when asked; `SIGNING_REQUIRED` always; 8 MiB sizes; `Caps`; the `ClientGuid` kept
  on the connection; a second `NEGOTIATE` closes it; the server GUID is the installation's ID
  (RFC 22 §3.1).
- T3.3 Key derivation and signing: each dialect's keys (3.1.1's from the preauthentication hash),
  HMAC-SHA256, AES-CMAC and AES-GMAC; an unsigned request after setup and a bad signature each
  `STATUS_ACCESS_DENIED` on its message ID with the connection kept, but a `CANCEL` with a bad
  signature closing it unanswered; the AES-GMAC cancel bit; keyless sessions exempt; Microsoft's
  published test vectors, or a Samba capture where none is published; the session
  key's first 16 bytes for signing, the whole key only for AES-256 encryption (MS-SMB2
  3.3.5.5.3), with a 32-byte Kerberos key's vector run under both AES-128 and AES-256 (catching
  the whole key used under 128 and a cut key under 256), and on 2.x its first 16 bytes signing
  directly.
- T3.4 Encryption: the transform header; AES-128 and AES-256, CCM and GCM, in place, with room for
  the transform header in reply buffers, nonces from the session's one sequence (RFC 22 §3.2);
  a message that fails decryption closes the connection; a tree's encryption requirement checked in
  `Unwrap`, for every request but a `CANCEL`, when the header names a tree it can resolve, and in
  `Route` for a tree made earlier in the chain, equal IDs included; interims sealed; a chain
  signed per member and encrypted once, its members' offsets counted from the record's start. A
  related member whose
  session or tree, by ID, is not the one its signature and encryption were checked against is
  refused, in `Route`, with a test; a tree a `TREE_CONNECT` earlier in the chain made is accepted
  if the record met its encryption requirement, and a state with no tree is no mismatch, nor is a
  tree another request has disconnected, which `Route` clears; `Route` fills a state with no
  session with the session, its `FileId` table and the tree checked.
- T3.5 Preauthentication integrity: SHA-512 per connection and per session over `NEGOTIATE` and
  `SESSION_SETUP`; the `IOCTL` command's request and response codec, and `VALIDATE_NEGOTIATE_INFO`
  for 3.0 and 3.0.2, the first `ioctl/` row, with the `ioctl/` table the `IOCTL` row dispatches to
  by control code; an `IOCTL` without `SMB2_0_IOCTL_IS_FSCTL` refused `STATUS_NOT_SUPPORTED`, and
  a `MaxOutputResponse` below 24 bytes closing the connection, the flag checked first (RFC 22 §10).
- T3.6 `Flow` and the message-ID window: credits as RFC 22 §3.3 states them (a target of 512 counting what
  withheld interims still owe, grants for synchronous, interim and final responses, at least one,
  never zero, never revoked, one credit per 64 KiB), as a state machine with property tests; SMB's
  `Flow` run through `adaptertest.FlowConformance`; the message-ID window, which a `CANCEL` neither
  is checked against nor consumes.
- T3.7 `HoldCodec`: the key, a synchronous `CANCEL`'s message ID and an asynchronous one's async ID
  both mapped to it; `Interim` granting or withholding to a balance of one, with `after`; `Final`;
  `Cancels`; `Pends` true only for a `CREATE` before the last member held on a lease or oplock
  break (RFC 22 §16.5's chain paragraph);
  `MaxPending` 511.
- T3.8 The error table: every row of RFC 22 §16.5 and `core`'s refusals, by typed kinds; `NoReply`
  rows for `ErrDraining` and `ErrMoved`; each command's drain role (`RoleRelease`, `RoleFlush`); a
  golden vector per row; the totality test over the table's declared domain, all of
  `vfs.Errors()` with `core.Errors()`'s and SMB's own errors that can reach it (plan gap 6),
  through `core`'s `ErrorTable.Gaps`, with the `NotFailure` rows pinned through its `NotFailures`
  (RFC 20 §4.5, §7.3), both built by RFC 21's plan's T16.11 and called by its tables too,
  and `&vfs.Delay{}`, a `Delay` with no cause, which RFC 17 §4.3 rules out, asserted never held
  as a break, the fallback amendment A1 removed;
  the held rows' `Hold` is T9.5's.
- T3.9 `ECHO` and `CANCEL`; at S3, `NEGOTIATE` for each dialect, `ECHO` and chains of `ECHO`
  members over loopback through `core`; §18's §3.1 dialect, server GUID and
  capability rows.

### Epic 4 - Authentication mechanisms

**Epic 4 estimate: 6 subtasks, 17.5 man-days.**

**Built by RFC 21's plan.** [RFC 21's plan](rfc-21-nfs-plan.md)'s epic 13 builds, and prices, the
pieces NFS needs (its S6c): `gss`'s first commit with `Context`, the Kerberos mechanism and
`gsstest`'s Kerberos initiator, `memory.New`'s `SignIn` taking a test keytab and the import test's
`gss` clause (its T13.9), `Exchanges` over one leg (T13.10), `Identity` from a Kerberos context
(T13.11) and RFC 4121's `MIC` and `VerifyMIC` (T13.12). So T4.1 below keeps only `Exchanges`
holding an exchange across legs; T4.3 keeps SMB's side of Kerberos, the captured `smbclient
--use-kerberos` exchange and the keys inside SPNEGO; T4.4 checks the mechanism-list MIC over
Kerberos through T13.12's `VerifyMIC`; T4.5 keeps the `Secret` arm and the anonymous and guest
path; T4.6 keeps the NTLM and SPNEGO initiators and their tests. NTLM and SPNEGO stay here. The
figure above still counts the moved work, until standup moves it; RFC 21's plan's T13.9 to T13.12
price that part too, so until then the programme counts it twice.

`gss` as SMB drives it (RFC 20 §4.4): the message side of NTLM, Kerberos and SPNEGO, the exchange
machine, and the `Identity` a context yields, with every secret behind `SignIn`. The Kerberos,
SPNEGO and NTLM mechanism code is lifted from `develop`'s history (RFC 20 Appendix B: replace with
`gss`, keeping the mechanism code). SPNEGO's mechanism-list MIC is here, over Kerberos through RFC 4121's
MIC token, which RFC 21's plan builds (above), and over NTLM as NTLMSSP's signature (T4.4); RFC 4121's
`Wrap` and `Unwrap` are not: RFC 20's plan's ledger gives
them to RFC 21's plan (§6.2, point 2). Nothing in E4 imports an SMB package, so
the epic can move whole. Tested in process, with no KDC, no domain controller and no network,
against `memory.New`'s `SignIn` (RFC 20 §4.4): codec and vector rows run from S2, the rows where
`SignIn` succeeds wait for S6a, and Kerberos's for S6b (§3.2).

RFC sections: RFC 20 §4.4 (the package, its pieces table for SMB, its tests); RFC 18 §3.3's,
§3.5's and §3.6's wire halves (an AP-REQ passed to `SignIn` with the client's address, the NTLM
messages' bytes kept for the MIC, anonymous and guest set up as anonymous); RFC 22 §4.1's
null and guest classification,
CHALLENGE, mechanism list and bare NTLMSSP.

- T4.1 `Exchanges`: multi-leg state keyed by the protocol's handle, one per SMB connection, with
  the count and the wait for a next leg the protocol gives, cleaned up on close or timeout, what
  each keeps charged to the connection-state pool (RFC 24 §4.4).
- T4.2 NTLM: `NEGOTIATE` and `CHALLENGE` answered in the adapter, the CHALLENGE's AV pairs
  `MsvAvNbComputerName` (`identity.netbios_name`, #4058's A2), `MsvAvNbDomainName`,
  `MsvAvDnsComputerName` and `MsvAvDnsDomainName` read through the service's `ServerNames`
  (RFC 17 §3.1), which this subtask adds in place of
  `Server.ComputerName`, and
  `MsvAvTimestamp`, without which a client sends no MIC (MS-NLMP 3.1.5.1.2); `AUTHENTICATE`
  decoded into `NTLMAuthenticate` with the three messages' bytes as sent; NTLMv1 and LM refused;
  the session key from `SignIn`'s `Keys`.
- T4.3 Kerberos: the AP-REQ handed to `SignIn` with the connection's address; the AP-REP from
  `Keys.APRep`, carrying no subkey, and `Keys.Session` kept whole, all 32 bytes for AES-256
  (#4058's O3 and §4.4; MS-SMB2 3.3.5.5.3), through `gss.Context`'s `Keys` (amendment A4); a
  captured `smbclient --use-kerberos` exchange as the vector, since `gsstest` cannot disagree with
  `gss`; `gsstest`'s initiator minting tickets from a test keytab, accepted through `memory.New`'s
  `SignIn`, once with an authenticator subkey and once without: the keys and the mechanism-list
  MIC under `Keys.Session`, RFC 4121 §2's context key (amendment A4).
- T4.4 SPNEGO: the negotiation tokens, Kerberos offered first and NTLM as fallback, the
  mechanism-list MIC verified and produced: over Kerberos RFC 4121 §4.2.6.1's MIC token, over NTLM
  the NTLMSSP signature (MS-NLMP 3.4.4) keyed from `Keys.Session`, the client's checked under the
  client-to-server keys and the server's made under the server-to-client ones, lifted from
  `develop`'s NTLM mechanism code (rule 6) with MS-NLMP's vectors; refused, over each mechanism
  where it applies: a tampered mechanism list, an `AUTHENTICATE` whose `MsvAvFlags` marks a MIC
  that is zeroed or removed (RFC 18 §3.5's MIC row), and an NTLM fallback from a client that
  offered Kerberos first with no mechanism-list MIC (RFC 4178 §5); and the mechanism-list MIC
  required whenever the NTLM `AUTHENTICATE` carries a MIC, whatever the list's order (MS-SPNG's
  product behaviour for 3.1.5.1 requires it when NTLM is first, RFC 4178 §5 when it is not), with
  a test that rewrites a Kerberos-first list to NTLM alone and is refused.
- T4.5 `Identity`: from a context, `Secret` or `Ticket` with the protection the protocol sets per
  request, expiry from the evidence; every `SignIn` error the logon failure, never a guest session;
  the null and guest classification (RFC 22 §4.1) with proof
  `None` and no key (plan gap 17), and an empty user name that is not null refused without `SignIn`.
- T4.6 `gsstest`: initiators for each mechanism, and RFC 20 §4.4's mechanism tests (Kerberos
  without a KDC, NTLM against `memory.New`'s `SignIn`, SPNEGO with fallback and the MIC), in
  process; the SMB handshake over loopback is T5.8's.

### Epic 5 - Sessions 🔀

**Epic 5 estimate: 8 subtasks, 15 man-days.**

A session on a connection and across channels, from sign-in to logoff, and the client record behind
it. Opens S4, the first session over loopback, a guest's, and with S6a S4b, a signed one (§3.2).

RFC sections: §4.1 (session setup, keyless sessions, re-authentication, expiry, the NTLM bytes),
§4.2, §4.3's `PreviousSessionId` and per-session disconnect, §4.4's client record, §16.1; §16.4's
client rows; Appendix G's `SESSION_SETUP` and `LOGOFF`; RFC 20 §3.2's cleanup per session, §4.7's
`Established`; RFC 14 §2.1's `Reach.Sessions` and its plan's L52 cases; RFC 18 §3.8.

- T5.1 `SESSION_SETUP`'s and `LOGOFF`'s tagged structs; their golden vectors in the codec's suite.
- T5.2 The session registry: sessions over channels, named by node, node epoch and session ID, IDs
  counted from 1 per process; each session's cleanup completed before a reconnect of it is served;
  `Disconnect` at a session's last channel.
- T5.3 `SESSION_SETUP`: SPNEGO through its connection's `Exchanges` keyed by session ID, `SignIn` (outside the
  one-call rule, amendment A5), the session's keys derived, the final response signed, the
  identity of §16.1, `Established`; the `Call` every request of the session carries sets
  `OpenFilesKeepNames` and leaves `PrivilegeOnEveryCall` unset (RFC 17 §3.0, RFC 22 §16.1), with a
  test that an SMB request's `Call` has the first and not the second; null and guest sessions (RFC 22 §4.1) anonymous, keyless and exempt from
  signing (plan gap 17); a failed credential fails.
- T5.4 The client record: `Connect` at a client's first authenticated setup on the node, its
  `ClientInfo` with `ClientIsMachine` set and `Recovery` reconnect (RFC 22 §4.4, §16.4),
  outside the one-call rule (A5), its `Gen`, and Appendix G's counted and skipped setups; `LOGOFF`
  as `Disconnect` with `Logoff`, and `Last` at the node's last session, repeated at a newer `Gen`
  outside the rule (A5); a null session joins no client; a guest session joins a record of its own,
  named by the session, with `Recovery` never; an authenticated session of an
  all-zero `ClientGuid` joins a record of its own; records no live node lists and that hold
  nothing released, with the store call that lists client records (RFC 14 §2.1, §11.1); RFC 14's
  L52 cases.
- T5.5 Re-authentication in place, its failure torn down as a `LOGOFF`, one that changes the
  principal or the kind refused `STATUS_ACCESS_DENIED` as a failed one (RFC 22 §4.1); an expired
  session refused `STATUS_NETWORK_SESSION_EXPIRED` but for re-authentication, `LOGOFF`, the
  releases and `CANCEL`; the request's own state pointed at the new session, so the `Call` of
  a related member after it carries the new groups and evidence, with a test, which needs T6.1's `TREE_CONNECT`.
- T5.6 Multichannel: binding, channel signing keys, on 3.1.1 from the session's preauthentication
  hash on the binding connection, never the first channel's (T3.5), each refusal of
  RFC 22 §4.2's table with its status; `QUERY_NETWORK_INTERFACE_INFO` with this node's addresses, an
  `ioctl/` row.
- T5.7 `PreviousSessionId`: the previous session torn down only after `SignIn` bound the same
  `PrincipalID` (§4.3), its volatile opens closed and its durable ones disconnected by a
  `Disconnect` outside the one-call rule (A5); ignored otherwise, a failed, anonymous or
  other-principal setup leaving the previous session untouched (§4.3), with §18's §4.3 row run
  with a null session too.
- T5.8 The scripted client (RFC 20 §8.2): sends what a test gives it, signs and seals through the
  stages' functions, signs in through `gsstest`, holds a fixed number of requests in flight; RFC 20
  §4.4's SMB handshake end to end over loopback; §18's §4.2 multichannel row's binding on one node.
  §18's other §4.1, §4.3 and §4.4 rows need a tree, an open, a lock, a lease acknowledgement or a
  durable reconnect, and run with the last epic each needs (§7).

### Epic 6 - Trees, IPC$ and the RPC services

**Epic 6 estimate: 5 subtasks, 18.5 man-days.**

How a session reaches a share, and the RPC services that are not shares: `IPC$`'s named pipes and
DCE/RPC. `TREE_CONNECT` comes first: every file request needs a tree. Witness (RFC 22 §14),
(cluster) by amendment A1, is deferred to the cluster stage (§6.2, point 13).

RFC sections: §4.1's keyless confinement at `TREE_CONNECT`, §5.1, §5.2, Appendix C; §3.3's
parked pipe `READ`; Appendix F's pipe codes; Appendix G's `TREE_CONNECT`, `TREE_DISCONNECT` and RPC
rows; RFC 20 §3.1's `IPC$` seams, §4.10's SMB entries; RFC 18 §4.4's and §4.6's spellings for
lsarpc.

- T6.1 `TREE_CONNECT` and `TREE_DISCONNECT`: `Root` with the share's name, from this file alone, then
  `StatFS` on its handle for the share's ID, which the tree keeps; the share's flags (the guest and
  access-based enumeration flags, added here to `ExportPolicy.SMB`, `ShareInfo` and `memory.New`,
  before S4, plan gap 19) and Appendix C's;
  `MaximalAccess` from `Root`'s `ShareInfo` (amendment A3); null and guest confinement; a client
  that cannot encrypt refused at an encrypting share; `IPC$` marked as the pipe endpoint with no
  call; an unknown share `STATUS_BAD_NETWORK_NAME`, with a test; tree IDs never reissued within
  their session; `TREE_CONNECT`, after its last refusal and
  before `Revoked` can find the tree, enters the tree in the `FileId` table (T7.2), and marks the
  request's state as holding a tree the chain made (T3.4);
  the epic 6 breakdown says what `TREE_CONNECT` answers when the tree IDs run out, whether 0
  and all-ones are left out, and the cap on a session's connected trees with the status answered
  at that cap (RFC 24 §5.1);
  `TREE_DISCONNECT` clears the state's tree, a related member after it that needs a tree answered
  `STATUS_NETWORK_NAME_DELETED`, with a test, and closes the tree's opens, once T7.2 fills the
  table, one `Close` per open (RFC 20 §4.3); §18's §4.1 signing
  and §4.1, §5.1 encryption rows over loopback, which wait for S4b, so T6.1 closes only after
  RFC 18's plan's S2 (S6a). Those two rows' `CANCEL` steps are T11.5's.
- T6.2 DCE/RPC: NDR codecs, bind and alter-context, request, response and fault PDUs, fragments;
  each interface a table keyed by opnum; an unknown opnum `DCERPC_FAULT_OP_RNG_ERROR`.
- T6.3 Named pipes on `IPC$`: the pipe endpoints E7's `CREATE`, `WRITE` and `READ` rows dispatch to
  (T7.5), and `PIPE_TRANSCEIVE`, `PIPE_WAIT` and `PIPE_PEEK`; a `READ` of an empty pipe parked with
  a small-class reply and answered short with `STATUS_SUCCESS`; §18's parked pipe and pending
  ceiling rows over loopback.
- T6.4 srvsvc and wkssvc: `NetShareEnumAll`, `NetShareGetInfo` at its five levels, `NetSrvGetInfo`,
  `NetWkstaGetInfo`; `ListShares` from these files alone; hidden shares omitted.
- T6.5 lsarpc: `OpenPolicy`, `OpenPolicy2`, `OpenPolicy3`, `LookupSids`, `LookupSids2`,
  `LookupNames3` and `Close` through `Spell` and `Find`, one `Find` per name outside the
  one-call rule (A5), names in RFC 18 §4.6's qualified spelling (plan gap 16).

### Epic 7 - Opens and the data path

**Epic 7 estimate: 8 subtasks, 21 man-days.**

An open from `CREATE` to `CLOSE` and the bytes through it: the one `Open` call with every create
option and context of Appendix D that is not a lease's or a durable handle's, the `FileId`'s two
halves, rights translation, and `READ`, `WRITE` and `FLUSH` with no payload copy.

RFC sections: §6.1, §9.4, §12.1's stream paths at `CREATE`, §16.3's rights and open by ID, §16.4's
open rows and `Adapter` bytes, §16.5's read-only narrowing paragraph; Appendix D's decoding;
Appendix G's `CREATE`, `CLOSE`, `READ`, `WRITE` and `FLUSH`; RFC 19 §2.4, §3.4; RFC 17 §3.4's
`FileId` codec; RFC 20 §5.3, §6.10's `READ` and `WRITE` gates.

- T7.1 `CREATE`'s and `CLOSE`'s tagged structs, with every create context of Appendix D decoded and
  the response contexts encoded; the create options as constants of `smb/wire`,
  `FileWriteThrough` included.
- T7.2 `FileId`s: the persistent half from the open's `OpenID` and shard, which every `CREATE` gets
  from `SMBCaps`' `WantOpenID` (RFC 22 §6.1), through `pkg/vfs`'s codec;
  the volatile half in the session's table, never reissued in its session (RFC 22 §6.1); a request
  acts only on an open of its own tree, another tree's `FileId` answered `STATUS_FILE_CLOSED`, with
  a test, but for the source of a copy or clone (T13.2); the table holding the set of connected
  trees, and an open of any other, so of a disconnected one, refused under its lock, with a
  test, an open whose `CREATE` ran meanwhile then closed with `Close`, with a test (RFC 20 §4.3); a related
  member's current open, refused `STATUS_FILE_CLOSED` where its tree is not the member's, with a
  test.
- T7.3 Path resolution: a `CREATE`'s or rename target's components looked up from the tree's root,
  the last one opened (plan gap 6); a stream in either parsed by one function, §12.1's rules (plan
  gap 28).
- T7.4 Access translation in `translate`: generic rights to `FILE_GENERIC_*`, `ShareAccess` to the
  deny mode, `MAXIMUM_ALLOWED` as `vfs.MaximumAllowed` in `OpenRequest.Access`, granted or refused
  by the service, backup intent included: `FILE_OPEN_FOR_BACKUP_INTENT` sets `OpenRequest.Backup`,
  the only open where privilege counts, since T5.3's `Call` leaves `PrivilegeOnEveryCall` unset (amendment A3; the refusals are T2.4's tests); masks total
  and round-tripping.
- T7.5 `CREATE`: one `Open` with disposition, access, deny mode, directory, name and the options of
  Appendix D; `ExtA` as `CreateArgs.Xattrs`, with the field and its apply in `Namespace.Create` and, on an overwrite, in `Open`; open by file ID and shared virtual disks refused; tests of
  a `CREATE` carrying `AAPL` and an unknown 16-byte tag, of each refused context pair, and of `ExtA`
  applied and refused, a list past the total bound and `FILE_NO_EA_KNOWLEDGE` beside it included; a named stream opened through
  T2.5's field as plan gap 25 settles (deferred, §6.5); a stream's delete refused before the call,
  from the request alone (§12.1); the reply's `MaximalAccess` and `QFid`; §16.5's read-only narrowing
  (`ErrReadOnly`, T3.8's row); §18's generic-rights and delete-through-the-parent rows on
  `memory.New`; while T13.4 is parked, the `TWrp` context decoded into `OpenRequest.Snapshot`, so
  such an open fails closed (`internal/vfs/opens.go` refuses a snapshot open) rather than reaching
  the live file. E7 owns the dispatch from the `CREATE`, `READ` and `WRITE` rows to a pipe on `IPC$`
  or a file; E6 supplies the pipe endpoints (T6.3).
- T7.6 `READ` and `WRITE`: payloads as slices of pooled buffers, replies gathered; stable from
  `SMB2_WRITEFLAG_WRITE_THROUGH` or the open's current `FILE_WRITE_THROUGH` mode; persistent and
  continuously available stability is the service's (RFC 17 V19); a read below its `MinimumCount` held
  on `ErrUnavailable`; a write's buffer kept across re-drives; the 0-allocation gates.
- T7.7 `FLUSH` as `Commit`, `ErrLost` answered once per open; `CLOSE` with post-query attributes.
- T7.8 `Adapter` bytes: the versioned, empty SMB codec and its decoder.

### Epic 8 - File information, directories and names

**Epic 8 estimate: 8 subtasks, 22 man-days.**

What Windows reads and sets about a file and a volume, how a directory lists, and how a stored name
looks on Windows. `QUERY_INFO` and `SET_INFO` come first, the end of file included, since the
workload's sign-out truncates through its handle.

RFC sections: §9.1, §9.2, §9.3, §9.5, §12.1's listing and folding, §12.2, §12.3, §12.4, §13,
Appendix B, Appendix E (but the security and quota classes); §16.3's attributes, times, short names,
names and delete pending; Appendix G's `QUERY_INFO`, `SET_INFO` and `QUERY_DIRECTORY` rows;
Appendix F's reparse codes; RFC 20 §4.9's `Fit`, §6.10's `QUERY_INFO` gate.

- T8.1 The name mapping of §12.3 and Appendix B (plan gap 27): its three cases on `posix` and
  `windows` shares, hidden names, unpaired surrogates, forbidden characters and device names
  refused on create and rename; on `memory.New`, a name with a reserved character that a call over
  NFS made on a `windows` share shown over SMB in its private-use spelling (A7); a component
  split into base, stream and type before §12.3's checks, which apply to the base and the stream
  (`a:s:$DATA`, `a:s:$data` and a stream named `CON` pass; `CON:s` and `a:s*t` refused, a stream
  name of 300 characters refused); a trailing space or period sent over SMB stored on a `posix`
  share and refused on a `windows` one; `CONIN$` and `CON .txt` refused; on a `posix` share,
  U+F029 U+F029, which converts back to `..`, refused.
- T8.2 The information classes' tagged structs (Appendix E), with the `QUERY_INFO` 0-allocation
  gate.
- T8.3 `QUERY_INFO`, file and file-system classes: §16.3's attribute bits and times, allocation from
  `Charged`, derived file IDs never the `FileID`, the volume serial, `NTFS` and Appendix E.2's
  flags, Appendix E.3's answers. With it, the code of RFC 14 §9.4's directory rule:
  `Deps.Entries`, `ErrNotEmpty`, no mark at a close, and `DeletePending` on open state and the
  service.
- T8.4 `SET_INFO`: times with -1 and -2 held at the open and `ChangeTime` never suspended, DOS
  attributes, end of file, allocation, disposition as one `SetAttr` through the open, a stream's
  refused by the service and answered `STATUS_NOT_SUPPORTED` (amendment A6, plan gap 6; the
  stream case is deferred, §6.5), extended attributes compared without case (plan gap 20); `Mode`
  and `Position`, with write-through kept in the adapter's open until T10.2 adds
  `AttrChange.WriteThrough` and changed through it from then on (plan gap 21); the refusals of
  Appendix E.3.
- T8.5 Rename and link (§13): the target from the share root, `ReplaceIfExists`, one `Rename` with
  the open as `from.Open`; the refusals of an open target and of a directory with an open inside
  it come from T5.3's `OpenFilesKeepNames`, tested here over loopback against an NFS rename of the
  directory that succeeds; a stream's open's refused by the service (A6; T2.4 and plan gap 25;
  the service's part is deferred, §6.5) and answered `STATUS_NOT_SUPPORTED` (plan gap 6); a target
  naming a stream, as T7.3 parses it, refused from the request alone.
- T8.6 `QUERY_DIRECTORY`: `ReadDir` by cursor, `Fit` to the client's buffer, every directory class,
  MS-FSA's wildcards, a pattern with none by `LookupEntry` (plan gap 26), the restart and single-entry
  flags, hidden names skipped.
- T8.7 Reparse points (§12.4): the symlink tag, stored targets translated, set and delete refused (plan gap 11),
  `STATUS_STOPPED_ON_SYMLINK` with its error response, the reparse codes (plan gap 11), other tags
  refused.
- T8.8 Streams: `FileStreamInformation`, stream names folded by the share's upcase table; on
  `memory.New`, the §18 rows §7 gives E8 (§9's classes and times, §12, §13, §16.3's read-only
  attribute and delete of a directory); §9.1's file ids are T13.5's. The §18 stream rows are deferred (§6.5).

### Epic 9 - Leases, breaks and held requests

**Epic 9 estimate: 6 subtasks, 18 man-days.**

Caching grants as SMB asks for them, the breaks the service starts and the adapter delivers, and the
holds that keep a request pending without a worker until its cause ends: the wire side of RFC 14's
grants.

RFC sections: §4.4's break routing and lease join, §6.2, §6.3, §16.4's grant rows, §16.5's hold
bounds by cause; Appendix D's `RqLs`; Appendix G's `OPLOCK_BREAK`; RFC 20 §3.3's lease break and
`Revoked`, §4.6's SMB bounds, §6.2's order; RFC 17 §3.2, §5.9's `WithHold`; RFC 14 §2.4, §5.3,
§11.3's `Grants.Openers`.

- T9.1 The lease's and oplock's tagged structs: break notifications and acknowledgements in both
  forms.
- T9.2 Caching requests on `CREATE`: lease key, parent, epoch and version, oplock levels as grant
  kinds, with `SMBCaps`' `GrantBelongsToOpen` on every `CREATE` so an oplock is its open's own
  (RFC 22 §6.2); none for a guest or null session, or one with a record of its own
  (RFC 22 §4.4); the join test through `OpenRequest.Conn`, the field added to `pkg/vfs`
  and passed to open state (plan gap
  18); the service grants none on a directory (RFC 22 §6.2; plan gap 23, T2.5) and refuses the
  other-file key with
  `ErrInvalid` (RFC 14 §2.4); the adapter encodes `OpenResult.Grant` in the response's lease
  context.
- T9.3 Callbacks: `RecallGrant` on the session the service names, or one signed in as an opener;
  breaks sealed under their session; when an acknowledgement is required; the order of a break
  before its cause's reply (plan gap 4); `Revoked` by reason, a moved or removed share's trees
  ended, each dropped from the `FileId` table with its opens (T7.2), and a moved continuously
  available share's connections closed.
- T9.4 `OPLOCK_BREAK` acknowledgements as `AckRecall`, with the `Call` of the session the break went
  to when one arrives on its connection (RFC 22 §4.4); the service checks the principal, its
  `NotYours` (RFC 17 V36) mapped to a status; `NoRecall` and `ErrInvalid` answered for a lease and
  for an oplock (plan gap 6).
- T9.5 Holds by cause, SMB's rows and their tests: every held row of RFC 22 §16.5's table, each
  cause it names, with its `Hold` and status as that table bounds them, each `Hold` a closure over
  the live settings (`settings.SMB`'s `PendingTimeout` and `RecallTimeout`; RFC 20 §3.6); the
  clone-wait row `core` passes as `WithHold`; a `WRITE` under a break as a flush; §18's
  delay-cause, freeze, grace and full-journal rows on `memory.New` with an injected clock.
  `core`'s side is RFC 20's plan's T1.7, T5.5 and T5.7.
- T9.6 §18's lease and break rows over loopback: handle caching broken before a sharing violation,
  a timed-out break downgrading, credits under a hold, the multi-session host through a freeze, and
  a related `CREATE`, `QUERY_INFO` and `CLOSE` under a break.

### Epic 10 - Durable and persistent handles, and replay

**Epic 10 estimate: 5 subtasks, 13 man-days.**

An open that outlives its connection, how a client finds it again, and how a resent request is
answered without being applied twice.

RFC sections: §4.3's reconnect after a node is lost, §6.4, §6.5's create and channel-sequence
rules, §16.2, §16.4's durable rows; Appendix D's durable and app-instance contexts; RFC 14 §8.1;
RFC 20 §4.7's `Keep`, §6.4.

- T10.1 Durability on `CREATE`: v1 and v2 requests, as `Durability` with its `Timeout` on an open
  by a call stating `WantOpenID` (T7.2; RFC 14 §8.1 refuses one without), granted only with a batch oplock or a lease with
  handle caching (plan gap 22); v2's timeout, 60 s if zero and at most 300 s; persistent only on a
  continuously available share, and durable for a stream; none for a directory, whose response
  carries no durable context (RFC 22 §6.4; T2.5), and none of them for a session with a record
  of its own (RFC 22 §4.4); the response contexts.
- T10.2 Reconnect: routed by the `FileId`'s persistent half, never the path; the client, create
  GUID, lease key, principal and share passed for RFC 14's match, which needs the client only
  under a lease and otherwise moves the open to it (RFC 22 §6.4); a lease's name compared by the
  service unless the open is delete on close or its name was cleared
  (`STATUS_INVALID_PARAMETER`); the open attached to the reconnecting session and tree;
  another principal alone `STATUS_ACCESS_DENIED` (RFC 14 §8.1 `ErrAccess`), otherwise
  `STATUS_OBJECT_NAME_NOT_FOUND`; the open's current write-through mode kept in
  `Open.WriteThrough`, set by the create (true on a continuously available share, on a
  connection given persistent handles, RFC 22 §9.4) and by `SET_INFO` `Mode`, and answered in `OpenResult`
  (RFC 14 §8.1; RFC 22 §9.4; plan gap 21); each channel kept by `Keep` while its session holds a
  durable open (plan gap 10).
- T10.3 Replay: a replayed `CREATE` by its create GUID, `ErrCreateInUse` as
  `STATUS_DUPLICATE_OBJECTID`, another principal's, or one whose lease key RFC 22 §6.5
  refuses, as `STATUS_ACCESS_DENIED` first, and one asking a lower oplock answered as RFC 22 §6.4 states;
  the request's `Channel` on 3.x: the open its FileId names, its channel sequence and replay
  flag, and `Refuse` for a `WRITE`, `SET_INFO` or `IOCTL`, on every service call it makes, or on
  one `DeletePending` where it makes none; `StaleChannel` as `STATUS_FILE_NOT_AVAILABLE`, never
  held; `OpenResult.Replayed` counted in `adapter_record_replays_total`; no replay matched by message ID.
- T10.4 App instance takeover: `AppInstanceId` and its version as `OpenRequest.Instance`, the
  client from the `Call`; the different-client and read checks are the service's (RFC 14 §8.1);
  no app instance passed for a session with a record of its own (RFC 22 §4.4); `ErrInstanceVersion`
  added to `pkg/vfs`, open state's mapped onto it by `internal/vfs` where it is a plain
  `ErrShareViolation` today (RFC 14 §11), and answered `STATUS_FILE_FORCED_CLOSED` (RFC 17 §4.3).
- T10.5 §18's §4.3, §4.4, §6.4 and §6.5 rows over loopback (§7): the client record's durable
  reconnect, the matching rules, a reconnect after a rename (the old name of a leased file is
  refused, unless the open is delete on close), app instance takeover,
  `PreviousSessionId` and the per-session disconnect, a durable and a persistent open across a
  restart, a session after a restart, replays by create GUID and by channel sequence on a second
  channel; the lock-sequence replay is T11.5's.

### Epic 11 - Byte-range locks and change notification

**Epic 11 estimate: 5 subtasks, 14 man-days.**

Requests that wait for something the client does not control: a lock someone else holds, a change
in a directory. Both park in `core` and end by a callback, a cancel or a close.

RFC sections: §6.5's lock sequences, §7, §8, §16.4's lock and watch rows; Appendix G's `LOCK`,
`CHANGE_NOTIFY` and `CANCEL` rows; RFC 20 §4.7's `Park`, §6.5; RFC 14 §2.10; RFC 17 §3.2's
`LockWaitOver` and `Notify`.

- T11.1 `LOCK`'s and `CHANGE_NOTIFY`'s tagged structs, the elements' layout only; the notification
  entries.
- T11.2 `LOCK`: one `Lock` or `Unlock` with every range; every element's flags checked by the handler
  and a mixed list refused; `FAIL_IMMEDIATELY`, and a list of several without it refused; the open
  as a stacking lock owner; the lock sequence of a durable v2 or persistent open on 3.x; an unlock
  as a release.
- T11.3 Waiting locks: `Lock` first, then `Park` on `ErrBlocked`, with no deadline; `LockWaitOver`
  answers; a cancel, a close or a connection's end calls `CancelLock` before any other answer, and a
  lock granted first is success; an open's next lock request, not an unlock, ends its waiting one
  the same way; a removed share, and a client whose state is released, answered with no
  `CancelLock`; `adaptertest`'s one-call check
  exempts the calls RFC 20 §4.3 names, T11.4's `Unwatch` before a close among them.
- T11.4 `CHANGE_NOTIFY`: one watch per open, its filter and recursion; changes buffered per open up
  to the request's buffer, or the first request's if smaller, then `STATUS_NOTIFY_ENUM_DIR`; parked with a small-class reply (plan
  gap 29); names through §12.3's mapping; cleanup on close and on a removed share; a cancel
  leaves the watch; `Change.Dir`, set by the service, and `ChangeDeletePending`, by which open state
  ends a marked or removed directory's watches (RFC 14 §2.5).
- T11.5 §18's §7 and §8 rows on `memory.New` and over loopback, the 10^3 cancel race included,
  and the rows whose last epic is E11 (§7): §4.1's re-authentication and expired session, the
  `CANCEL` steps of its signing and encryption rows, §16.5's
  chains and share removal, a moved share's lock and notify on `Revoked`, and §6.5's lock-sequence
  replay on `memory.New`, its persistent open made through the service.

### Epic 12 - Security descriptors and quotas

**Epic 12 estimate: 7 subtasks, 20.5 man-days.**

A Windows security descriptor as the spelling of RFC 19's one ACL, through the translation both
adapters share, and the quota class by SID.

RFC sections: §11, §16.3's principals by SID; Appendix D's `SecD`; Appendix E's security and quota
classes; RFC 19 §2, §3.4, §3.5, §4.4, §5.1, §5.2; RFC 18 §4.4.

- T12.1 The security descriptor codec: self-relative form, SIDs, ACLs and every entry kind, the
  refused ones included.
- T12.2 `translate`'s `DescriptorFromACL` and `ACLFromDescriptor`: the owner and group spelling, control
  bits, flags by name, order kept, §11's refusals, the null DACL, `Normalised` (RFC 19 §5.1); names
  through `Spell` and `Find` bound to the call, one `Find` per SID beside the one `SetAttr` or `Open`,
  outside the one-call rule (A5); round-trip property tests of the form before the fold, which
  T12.4's, through the store, cover with it.
- T12.3 Principals by SID: §16.3's well-known SIDs, a deleted principal or a bare number
  as `S-1-0-0`.
- T12.4 Security `QUERY_INFO` and `SET_INFO`: the parts the security-information bits name, through
  the open; the owner and group refusals; the auto-inherit request's flag rule; the SACL behind
  `ACCESS_SYSTEM_SECURITY`; `SecD` on `CREATE`, its SIDs found as T12.2's are (A5). In the service
  and the store: the built `vfs.GetACL` and `Files.ACL`
  take the target's open and return `ACLView`, the NFS adapter's call and `vfstest`'s wrappers
  changed with them, and the SMB harness's row of a `Find` per SID before one `SetACL`, which
  becomes one `SetAttr` (T2.1); a security set through an open is decided by its grant, and
  `Files.SetAttrs` takes RFC 7 §2.6's `ACLFoldOwner`, the owner and group fold, and
  `GetACL` through an open is decided by the grant `Opens.OpenGrant` answers (RFC 17 §4.6).
- T12.5 The quota class by SID through `Quota`, and `FsControl`; §18's §11 rows on
  `memory.New`.

### Epic 13 - Control codes and Previous Versions

**Epic 13 estimate: 4 subtasks, 9 man-days.**

T13.4 is parked until RFC 12's store view and counted in neither figure (§6.5).

The control codes that act on a file's data, each one service call, and the snapshot views
Explorer's Previous Versions tab lists.

RFC sections: §10, §15, Appendix F (but the codes other epics own); Appendix G's `IOCTL` rows;
RFC 17 §5.2, §5.9; RFC 12 §2.5, §2.10.

- T13.1 The control codes' payloads as tagged structs (the `IOCTL` command's own is T3.5's), and
  Appendix F's refusals (ODX, resiliency, compression, trim, integrity, shared virtual disks).
- T13.2 Server-side copy: the resume key in this node's table, copychunk as one `Copy` within
  Appendix F's limits and possibly short, duplicate-extents as one `Clone`; the service's
  `ErrInvalid` and `ErrCross`, mapped; a source on another tree of the session resolved here
  (RFC 22 §10), through the table's lookup across trees; I/O held behind a running clone.
- T13.3 `SET_ZERO_DATA` as `Deallocate`, `QUERY_ALLOCATED_RANGES` as `Seek` clamped to the size,
  `SET_SPARSE` as `SetAttr`, object IDs as the derived 128-bit ID.
- T13.4, parked (§6.5): Previous Versions: snapshots visible at the handle's path through
  `Snapshots`, newest first; `@GMT` tokens in paths and the timewarp context; the service refuses
  an `Open` with `Snapshot` set for write, and the adapter maps it; each snapshot's own volume
  serial and IDs; §18's §15 rows.
- T13.5 §18's §10 and §9.1 file-id rows on `memory.New`.

### Epic 14 - Wire tests against Samba 🔀

**Epic 14 estimate: 7 subtasks, 18 man-days.**

The differential runs of RFC 20 §8 for SMB: one script sent to Samba and to DittoFS, both
captured, normalised field by field and compared, every difference that survives a bug or a
recorded divergence citing an RFC 22 rule. The runner and the scripts are built against Samba alone,
the AD domain controller and Samba member of `test/fsfuzz`'s fixture, reused rather than a second
fixture; the DittoFS side waits for S5.

RFC sections: RFC 20 §8, Appendix C; RFC 22 §18's wire-test paragraph (the SMB divergence list).

- T14.1 The comparison: both captures decoded field by field, normalised by named field, and
  compared request by request, in order.
- T14.2 The runner: scripts through the scripted client, the captures, the script `negotiate`, and
  the control, which compares the fixture's two Samba servers.
- T14.3 The scripts for sessions, one of them sealed, and trees.
- T14.4 The scripts for opens, leases, durable handles, locks and notifications.
- T14.5 The scripts for listings at buffer edges and information queries.
- T14.6 The scripts for the error table's statuses and the commands answered not supported, with a
  check that every status has a step or a reason it can't be provoked.
- T14.7 The DittoFS side: the divergence list from RFC 22's rules (SMB1 refused, no 8.3 names, no
  compression, ...), the known failures, and the nightly suite `smb-wire`, which blocks nothing.

### Epic 15 - Integration with the node 🔀

**Epic 15 estimate: planned after S7.**

Waits for S7 (§3.2). Then: RFC 13's SMB settings reaching `settings.SMB` at `New` and, through
`Reconfigure`, while serving (RFC 20 §3.6; plan gap 7), as the `adapters.smb` section of the node's
table (#4059's D2), which reconcile reads with `Get` and `Diff` (#4059's epic 5); this plan adds no
key, and one a later gap adds comes with its json tag under `adapters.smb`, its default in
`DefaultSMB` and its check in `Validate` (#4059's D2), and its RFC 13 Appendix B row (#4059's D3);
`smbtorture`, `smbtorture/kerberos`, `wpts`, `clients`, `clients/smb21`, `clients/macos`,
`clients/windows` and `fs-fuzz` out of the V2 filter, their `known.yaml` rewritten for v2 with
each entry naming this plan's epic issue, RFC 22 §18's "Tests expected to fail" listed by name,
and each (cluster) row, `rpc.witness` among them, and each of plan gap 17's tests an entry with
its reason. The SMB rows of `e2e` and `e2e/cross-protocol` leave the filter with their first tests,
which E16 writes. The user guide's SMB pages are the
cutover's, as RFC 20's plan's ledger has them. E15 provides the Windows runner CI runs
`clients/windows` on, and owns that cell.

Fixture fixes in `test/suites.yaml`, `test/smb-conformance/shares.yaml` and WPTS's `ptfconfig`
templates come with the suites, since each leaves a test RFC 22 serves unrun, skipped as `env`
in `develop`'s lists:

- smbtorture and its Kerberos option pass `--option=torture:user2name={user2}` and
  `torture:user2password`, so `smb2.session.bind_different_user` runs; the fixture already creates
  `{user2}`, and the Kerberos option needs its principal mapped too.
- `shares.yaml` gains `noperm`, which `smb2.ioctl.bug14788.*` connects to by default
  (`torture:noperm_share`, Samba's `source4/torture/smb2/ioctl.c`). It is a plain share: the test
  asserts that the connection succeeds, which a share `{user}` holds no grant on refuses.
- WPTS's config says what v2 serves: `IsDirectoryLeasingSupported` false (RFC 22 §6.2);
  `IsPersistentHandlesSupported` true on the continuously available share, so
  `BVT_PersistentHandle*` runs (§6.4); `UnsupportedCreateContexts` without
  `SMB2_CREATE_APP_INSTANCE_ID` and `_VERSION`, so `BVT_AppInstance*` runs (Appendix D);
  with T5.6, `IsMultiChannelCapable` true and a second client address in `ClientNic2IPAddress`, so
  `BVT_Replay_*`, `BVT_MultipleChannel_NicRedundantOnBoth` and
  `BVT_NetworkInterfaceInfo_QuerySuccessful` run (§4.2; the second address on WPTS's container is
  inferred, not tried); the group holding `SharePath`, `IsSetZeroDataImplemented` and
  `VolumnClusterSize`, so `BVT_SMBDialect`, `BVT_SetZeroData` and `BVT_DuplicateExtentsToFile` run
  (§10, Appendix F). `NumberOfPreviousVersions` stays unset: `BVT_EnumerateSnapShots` skips, which
  counts as the failure §18 expects (§15).
- WPTS gains an option, `wpts/domain`, on a server joined to a domain, whose controller is the one
  `integration/ad-dc` starts; the base cell keeps its workgroup. In it
  `BVT_FilePermission_AccessAllow_UserSid`, `BVT_FolderPermission_AccessAllow_UserSid`,
  `BVT_SMB2Basic_Query_Quota_Info` and `BVT_KerbAuth_Success` run (§4.1, Appendix E.1), and
  `BVT_CBAC_CountryCodeEquals156Policy` with them, an expected failure since RFC 22 §11 declines
  claim-based access control (§6.5).

The fixture's users need no change: `{user}` and `{user2}` hold uids 65535 and 65536, which the
v2 store does not reserve (it reserves 0 for root and 65534 for anonymous), and each SID
smbtorture's ACL tests name is a well-known principal the store holds.

RFC sections: RFC 20 §3.4's node build, §3.6's live settings, §3.7; RFC 13 Appendix B's SMB
settings; RFC 22 §18's suites paragraph.

### Epic 16 - E2E green 🔀

**Epic 16 estimate: 7 subtasks, 22.5 man-days.**

T16.3 is planned after E15 and counted in neither figure (§6.2, point 12), nor is T16.1's remote
outage on reads, parked (§6.5).

`smbtorture`, `smbtorture/kerberos`, `wpts`, `clients` with its options and `fs-fuzz` burned down
to RFC 22 §18's "Tests expected to fail" (RFC 22 §18's release goal, at the end of RFC 22 in the
release its roadmap epic sets; the epic is not done until every one is green at them), and every row
no lower layer can show: on the composed node at S5, through Windows and Linux clients once E15 has
turned the suites on, and the benchmarks and soak. T16.1 and T16.2 need S5 and their epics, and S6a
for their authenticated rows; T16.7's pipeline micro-benchmark needs only S4b; the rest needs E15,
and T16.1's ticket addresses, T16.4's Kerberos and AD row and T16.5 need S6b.

RFC sections: §2 (the profile-container row), §16.6's cross-protocol and end-to-end rows, §18's
suites; RFC 20 §6.10's pipeline micro-benchmark and end-to-end benchmark, §7.4, §7.5; RFC 19 §9's
SMB rows.

- T16.1 In-process rows on the composed node: holds and capacity (full journal and a share's
  journal limit, freeze, grace, delay causes, share removal, credits under a hold, the
  multi-session host through a freeze, the share cap on a profile share, a 4 GiB copychunk under
  writes), and, once S6a holds, the rows whose answer is the service's (the fence and budget, a
  refused deferred unlink, what an open holds), ticket addresses once S6b holds. A remote outage
  on reads needs a remote tier, which RFC 8's journal-only part does not build: parked (§6.5), its
  `memory.New` half standing in T7.6 and T9.5.
- T16.2 In-process rows, durability: stability, a loss reaching `FLUSH`, a durable and a persistent
  open across a restart, a session after a restart, §16.6's persistent state and a lock-sequence
  replay across a restart, the lock and `Mode` steps of §18's "§6.4 client and name" row, which
  need E8, E10 and E11, and the workload's I/O at 30 GB with its
  sign-out truncate read back cold, guest first and with a lease and a persistent handle once S6a
  holds. The workload row runs at 1 GB in the PR tier's in-process cell, and at 30 GB in a
  nightly cell on ditto (`host:dedicated`, its `/cache` volume), since 30 GB fits no standard
  runner's `t.TempDir()`.
- T16.3, planned after E15: `smbtorture`, `smbtorture/kerberos`, `wpts` and `fs-fuzz` burned
  down to RFC 22 §18's "Tests expected to fail", the (cluster) rows, `rpc.witness` among them, and
  plan gap 17's tests, each a `known.yaml` entry naming the gap until it settles, which it does
  before the epic is done. Done only when all four are green at that list.
- T16.4 `e2e`: RFC 20 §7.5's SMB halves (drain under `tar`, slow client, reconnect after a restart,
  cancel, order, and its §4.4 row's Kerberos and NTLM pass-through for a domain user) and §18's
  Linux kernel client rows.
- T16.5 `clients`, `clients/smb21`, `clients/macos`, `clients/windows` and `system`: the platform
  clients' workloads green, §18's rows that need Windows, and §2's profile-container run at 30 GB
  per file with AD sign-in.
- T16.6 `e2e/cross-protocol`: SMB's halves of RFC 20 §7.4, §16.6's lock and deny-mode rows and §18's
  rows reaching one file over SMB and NFS, once RFC 21's adapter serves (§6.2).
- T16.7 Benchmarks and soak: RFC 20 §6.10's pipeline micro-benchmark for SMB (a signed 3.1.1
  session over loopback against `vfstest.Null`, its allocation ceiling checked in) and its
  end-to-end SMB runs (small operations by the scripted client, 1 MiB sequential on one and four
  channels, the p99 of a 4 KiB write under load), nightly tracking; and three more end-to-end SMB
  runs by the scripted client, since every open computes `MaximalAccess`: `CREATE` and `CLOSE`
  pairs per second, a chain of `CREATE`, `QUERY_INFO` and `CLOSE` per second, and
  `QUERY_DIRECTORY` over a directory of 10^4 entries, each at 1, 16 and 64 requests in flight, so
  one night compares with the next; the FSLogix shape on a sealed session, §3.4's critical
  workload, which also measures what RFC 20 §5.5's `ponytail:` on decryption on the reader waits
  for: one leased, persistent handle on a 3.1.1 session with AES-128-GCM, random 64 KiB
  overwrites at 16 in flight, and the sign-out truncate timed; a lease-break fan-out, one
  conflicting `CREATE` timed against 1, 16 and 64 holders of an RH lease. These runs are a
  nightly cell of their own, `smb-night`, run as `nfs-night` is, so that a run which overruns or
  fails takes no other figure with it. `bench/ditto/night.sh` mounts with the kernel client and
  turns encryption off on the adapter, so the cell drives the scripted client against each
  target's port directly, with the target's encryption allowed, and score.py compares the two
  targets apart from `perf-night`'s figure; a run at a credit
  target of 512 with 8 MiB `READ` and `WRITE`, and one of many connections at full credits
  against the hold pool, reading `adapter_hold_refusals_total`, the figures and the ceiling RFC
  22 §3.3's `ponytail:` rests on. A
  profile-container soak, the `core` soak under real traffic of RFC 20's plan's ledger, is a cell
  of its own too.
- T16.8 Pins: SMB's authorization gates in `test/required-tests.json`; `unit/adapter-allocs` runs
  every SMB gate; RFC 20's acceptance rows (§1.4) named.

## 6. Risks and open points

### 6.1 RFC gaps

Each is a finding for an RFC, raised on [#3615](https://github.com/cubbit/dittofs/issues/3615)
for a pull request to the RFC named. The exceptions are the amendments in this pull request: A1
settles gap 3's first-release half and gap 8's wording, A2 settles gap 14, A6 settles who
refuses a stream's rename, which gap 25 asked, and A7 settles gap 27 and gap 28's half on a
`windows` share. A gap the RFCs have since
settled keeps its number, with what settled it.

1. **How `core` learns what SMB holds, and for how long** (RFC 20 §4.6, §4.7; RFC 22 §16.5).
   Settled by #3906 (its decision D26), which #3961 brought to `develop`: RFC 20 §4.7's `ErrorRow`
   carries a `Hold` that gives the row's bound from the error and the hold's start, a row without
   one is answered at once with its status, and `HoldCodec.Pends` takes the error. The core side is
   RFC 20's plan's T1.7, T5.5 and T5.7; SMB's rows are T9.5's. Epics 3 and 9.
2. **Who records RFC 22 §19's `smb_` series** (RFC 20 §10, RFC 22 §19, RFC 25 §2.1). RFC 20 §10 has
   `core` record every metric and protocol code none; `smb_sessions`, `smb_channels`,
   `smb_async_pending{reason}`, `smb_reconnects_total`, `smb_bind_refused_total` and
   `smb_names_hidden_total` count what only SMB's packages see, as `smb_witness_registrations` will
   once Witness is built. Options: a recorder `core` hands a protocol, or the series recast as rows
   `core` derives. The counters are settled: SMB's code reports an `Event` and `core` counts it
   (RFC 20 §4.7's `Listener.Report`). The gauges, `smb_sessions`, `smb_channels` and
   `smb_async_pending{reason}`, are still open. Epics 5, 8, 9 and 10.
3. **Witness's transport** (RFC 22 §5.2, §14, §18; RFC 20 §3.1's decision, §2.3, §2.5). Amendment
   A1 marks Witness (cluster) in RFC 22, so the first release serves none (§6.2, point 13). What
   waits for the cluster stage: RFC 20 serves DCE/RPC over `IPC$` only, and its §3.1 decision names
   the path for a TCP transport, a new `Protocol` over the same `dcerpc` package; RFC 22 serves
   Witness over RPC on TCP through the endpoint mapper. Also unnamed: the listener (the mapper's
   port and the port it hands out), its place in the layout, and where the adapter learns every
   gateway node's floating addresses and a drain's target without importing topology. The cluster
   stage.
4. **A break before its cause's reply** (RFC 17 §3.2; RFC 14 §5.4, §11.1; RFC 20 §3.3, §4.7's
   `Send`, §6.2). `Send` takes `before`, the key of the request whose reply the break must precede,
   but `RecallGrant` names no causing request, on one node or from a primary. The gap is a request
   that breaks a grant and is answered at once. `sent` already means queued (RFC 20 §3.3), but the
   callback does not run inside the causing call: RFC 14 §11.1's `Sink` is an outbox whose methods
   only queue and return, and §5.4's decision answers the conflicting request whether or not its
   recalls were sent, so on one channel the reply can reach the writer first. Options for the RFC
   pull request (RFC 17 §3.2 with RFC 14 §11.1): (a) `RecallGrant`, or the outbox entry, carries the
   causing request's key, which the adapter passes as `Send`'s `before` (RFC 20 §4.7); (b) a
   same-node break raised by a call is delivered before that call returns, an exception to RFC 14
   §11.1 and §5.4's decision. Epic 9.
5. **The server GUID** (RFC 22 §3.1): settled. It is the installation's ID, from `Deps.Server`, the
   same on every node and across restarts. T3.2 carries it. Epic 3.
6. **Answers that turn on more than the error, operation and version** (RFC 20 §4.5's table key;
   RFC 22 §6.2, §13, §16.5). `ErrNotFound` as `STATUS_OBJECT_PATH_NOT_FOUND` for an earlier
   component when `CREATE` resolves its path by `Lookup`, and as `STATUS_NO_SUCH_FILE` or
   `STATUS_NO_MORE_FILES` by whether a directory query is the open's first (§12.2); `NoRecall` and `ErrInvalid` answered
   differently for a lease's and an oplock's acknowledgement, which share one command code;
   `ErrInvalid` as `STATUS_OBJECT_NAME_INVALID` for a name, `STATUS_NOT_SUPPORTED` for a rename or
   disposition through a named stream's open (amendment A6) and `STATUS_INVALID_PARAMETER`
   otherwise; `ErrShareViolation` as `STATUS_ACCESS_DENIED` only for a directory with an open
   child. The adapter can tell each case from the request it decoded, the stream's from the
   path the open's `CREATE` named, and the query's from the pattern the open keeps, but an RFC 20 §4.5 row sees only the error, the operation and
   the version, and §4.5 sends an answer that turns on more to two kinds the service tells apart,
   while the service refuses a stream's rename or disposition with a bare `ErrInvalid`. The
   finding is §4.5's key. It is a precondition of T8.4's and T8.5's answer for a stream. Epics 3,
   7, 8 and 9.
7. **Live SMB settings** (RFC 13 Appendix B; RFC 20 §3.4, §3.6). Settled by #3961 and #4000's D20:
   `Reconfigure` takes `settings.Settings`, which `settings.SMB` implements, and every SMB setting
   is live but `port`, which the node applies by building a new adapter (RFC 20 §3.6, as #4050's
   A1 amends it on `develop`); `Reconfigure` refuses a changed `port`. Epics 9 and 15.
8. **A causeless `ErrDelay` before a chain's last member** (RFC 22 §16.5; RFC 17 §4.3). Settled:
   RFC 22 §16.5's chain paragraph pends only a `CREATE` held on a lease or oplock break
   (`HoldCodec.Pends(h, err)`), and RFC 17 §4.3 has every `Delay` name a cause, so none without
   one reaches the table. Amendment A1 deletes §16.5's sentence on an `ErrDelay` with no cause, a
   case RFC 17 rules out. Epic 3.
9. **The end of grace** (RFC 22 §6.3, §16.5; RFC 17 §4.3). Settled by #3906 (D26): RFC 17 §4.3's
   `ErrGrace` is typed `*Grace{Until}`, so a grace row's `Hold` reads the end from the error. The
   type reaches `pkg/vfs` through RFC 20's plan's ledger row, RFC 17's plan's. Epic 9.
10. **Re-deciding a reconnect** (RFC 19 §10 question 7; RFC 22 §6.4). Whether a durable or
    persistent reconnect keeps the open's stored grant or is decided again against an ACL that has
    since narrowed is RFC 19's open question; RFC 22 §6.4's checks do not include it. Epic 10.
11. **`SET_REPARSE_POINT` on an existing file** (RFC 22 Appendix G; RFC 7; RFC 17 §3.1). Settled by
    RFC 22 Appendix G: no call turns an existing empty file into a symlink, so
    `SET_REPARSE_POINT` and `DELETE_REPARSE_POINT` are `STATUS_NOT_SUPPORTED` until one does.
    Epic 8.
12. **The wire tests' suite** (RFC 22 §18's suites paragraph). Settled: they run nightly, in the
    suite `smb-wire`, and block nothing. T14.7 registers it and names it in the paragraph, which
    until then says that no suite runs them. Epic 14.
13. **The durable-handles listing** (RFC 20's plan's ledger; RFC 23). Settled by the deferral
    ledger (§6.5): RFC 23 defines no endpoint for it, so the row is unowned there and this plan
    builds none.
14. **`FreeState` after a revoked answer** (RFC 20 §4.3, §7.2; RFC 22 §16.5's `ErrState` (`Revoked`)
    row; RFC 14 §5.3; RFC 21 §5.1). RFC 14 §5.3 has the adapter of a protocol that frees no
    reference call `FreeState` once it has answered one revoked, but RFC 20 §4.3 allows one mutating
    call per handler and §7.2's record fails a second. Settled by amendment A2 for RFC 21 §5.1's
    NFSv4.0 stateid. SMB does not have the case: its client has no `Owner`, so no revoked set
    (RFC 14 §5.3), and an administrator's revoke leaves its `FileId`s `ErrState` (`BadState`). No
    epic builds anything for it.
15. **The CHALLENGE's names** (RFC 22 §4.1; RFC 17 §3.1; RFC 13 Appendix B after #4058's A2).
    T4.2's CHALLENGE advertises `identity.netbios_name`, the NetBIOS domain, and the DNS computer
    and domain names, which #4058's A2 takes from the host and the directory record's realm;
    neither `vfs.Principals` nor `settings.SMB` carries any of them (#4058's O3). Proposed for the
    RFC pull request: RFC 22 §4.1 names the AV pairs, and a read-only `vfs.Principals` call returns
    the names, rather than an `adapters.smb` key that duplicates identity's setting. Settled by
    RFC 22 §4.1 and `ServerNames` (RFC 17 §3.1). Epic 4.
16. **lsarpc's legacy and newest opnums** (RFC 22 §5.2, Appendix G): `OpenPolicy` (6),
    `LookupSids` (15) and `OpenPolicy3` (130), which `smbcacls`, `rpcclient` and the Security
    tab of Windows 10 and 11 Explorer call. Settled: RFC 22 §5.2 lists them and T6.5 serves
    them. Epic 6.
17. **An anonymous session's keys** (RFC 22 §4.1; RFC 18 §3.6). Both give an anonymous session no
    key. `develop` derives one from NTLM's all-zero session base key (MS-NLMP 3.3.2), signs with
    it, and encrypts with it only once the connection holds an authenticated session, as Samba
    gates it. smbtorture's `smb2.session.anon-encryption2` passes only with that key, while
    `anon-encryption1` and `anon-encryption3` expect the connection dropped and pass without it;
    `develop`'s comments tie `anon-signing1` and `anon-signing2` to the signing key, unmeasured
    without it. Options for the RFC pull request: (a) RFC 22 §4.1 keys an anonymous NTLM session
    from that base key, encrypting only beside an authenticated session on its connection, its
    confinement unchanged, and RFC 18 §3.6 stands, since a key any observer derives is not secret;
    that key then never meets a share's signing requirement beyond `IPC$`, with a test refusing
    such a session at an encrypting share and at every share but `IPC$`, and §4.1's `decision:`
    on keyless sessions is reworded for a session holding one;
    (b) both keep it keyless and RFC 22 §18 names the tests given up. Until it settles, each of
    those tests that fails is a `known.yaml` entry naming this gap (T16.3). Epics 3, 4, 5 and 16.
18. **`OpenRequest.Conn`** (RFC 14 §2.4, §11.3; RFC 17 §3.0; RFC 22 §4.4, §16.4). RFC 14's
    `OpenRequest.Conn`, the principals of the other sessions on the `CREATE`'s connection, lets a
    second user of one machine join its lease, and `pkg/openstate` has it. RFC 17 §3.0's
    `OpenRequest` now carries it; `pkg/vfs`'s has no field for it yet, which T9.2 adds and the
    service passes to open state. Epic 9.
19. **Guest and access-based enumeration share flags** (RFC 22 §4.1, §5.1; RFC 17 §3.0's
    `ShareInfo`; RFC 16's `ExportPolicy.SMB`). Settled: RFC 16's `ExportPolicy.SMB` and RFC 17
    §3.0's `ShareInfo` carry both. `SMBShareFlags` in the code holds all five flags since T6.1a, in
    `pkg/vfs` and `memory.New` too. Epic 6.
20. **Case-insensitive EA names** (RFC 22 §9.5; RFC 7 §2.7; RFC 17 §3.0, §3.1). Settled by RFC 7
    §2.7: `ChangeXattrs` matches names without case and applies one `SET_INFO`'s list in one call.
    The service's half is Epic 8's.
21. **Lease-reconnect name matching** (RFC 22 §6.4; RFC 14 §8.1): settled. The service compares
    the name with the rest of a reconnect's match, under the share's case rule, since a comparison
    after the call would come after the open was reattached. `pkg/vfs`'s `OpenRequest` and
    `pkg/openstate`'s `ReconnectMatch` change in epic 10: the client is matched only under a
    lease, and `Adopt` is added. Epic 10 also adds `OpenRequest.WriteThrough` and
    `Open.WriteThrough`, which `SET_INFO` `Mode` changes by `AttrChange.WriteThrough` and
    `OpenUpdate.WriteThrough`, and which `vfs.OpenResult` answers. `Reconnect` answers
    `ErrAccess`, not `ErrNoReclaim`, where only the principal differs; a replayed create by
    another principal, naming another lease key for an open under one, or naming a key for an
    open that holds an oplock, answers `ErrAccess` before the session is judged, where
    `sameCreate` in `pkg/openstate/opens.go` judges the session first, answers `ErrNotYours`,
    and accepts a replay that names a key for an open that holds an oplock; the
    `decision:` comment in
    `pkg/openstate/durable.go` that matches the client on every reconnect goes, and so do the
    comments on `Opens.Reconnect` in `pkg/openstate/opens.go` and on `OpenRequest` in
    `pkg/vfs/open.go` that match the client on every reconnect and leave the name to the adapter.
    Epic 10 also makes `CheckIO` answer whether the open is write-through, which the service
    reads at each write (RFC 14 §8.1, §11.3), passes the share's fold rule to `Opens.Renamed`,
    so a rename spelled in another case leaves no stale name, and has `Renamed` run the rename's
    transaction, which writes the persistent opens' records under the new name, so a crash leaves
    none under the old one (RFC 14 §9.4), and has the service
    judge `Call.Channel` through `Opens.Channel` (RFC 17 §3.0): today `CheckIO` answers only an
    error, `Renamed` compares names byte for byte and writes the records after the rename commits,
    and nothing calls `Opens.Channel`. Epic 10 also
    adds `kv.ErrInDoubt` (RFC 16 §4.1), its cases in the store's conformance suite among them: on
    `develop` `fdbkv` returns a retry's error, and a deadline that ends a commit, with no such mark,
    and `badgerkv` returns a commit's write or sync error the same way.
22. **The durable grant** (RFC 14 §8.1; RFC 22 §6.4; RFC 17 §3.0's `OpenResult`): settled. An
    SMB-durable open is granted only under handle caching, judged when it is made, and
    `OpenResult` reports the durability and timeout the open holds, from which the adapter builds
    the response context, on a replay too, but for the two cases RFC 22 §6.4 names.
    `pkg/openstate` judges it only at the disconnect today, and `pkg/vfs`'s `OpenResult` reports
    neither: epic 10 changes both.
23. **A lease on a directory** (RFC 22 §6.2; RFC 14 §2.4). RFC 22 §6.2 grants a lease request on a
    directory none, and the adapter learns the file's type only from `OpenResult`. RFC 14 §2.4 now
    has the service ask open state for no grant on a directory, and §8.1 for no durability, so a
    directory's open is never reconnected (RFC 22 §6.4). T2.5 makes the service's change.
    Epics 2, 9 and 10.
24. **Encryption nonces** (RFC 22 §3.2): settled. A session's channels share one nonce sequence, a
    counter that starts at a random value. T3.4 carries it, with a test that two 3.0 sessions given
    one session key start at different values. That two channels draw from one unbroken run of
    values, and that re-authentication does not restart it, is tested in T5.6 and T5.5. Epics 3
    and 5.
25. **Opening a named stream** (RFC 17 §3.0's `OpenRequest`; RFC 22 §12.1; RFC 14 §11.3). RFC 17
    §3.0's `OpenRequest` now carries the stream's name; `pkg/vfs`'s has no field for it yet, which
    T2.5 adds. The store neither lists nor creates a named stream (RFC 17's plan, §5 point 3's
    `Files.Streams` row, which covers the listing; no RFC yet names the call that creates one). So
    T7.5's stream `CREATE` and the §12.1 rows of T8.4, T8.5 and T8.8 cannot run on `memory.New`
    until both land, so they are deferred (§6.5). Who refuses a stream's rename is settled by A6:
    `renameAt` refuses it first, `ErrAccess` from the open's grant, else open state's `ErrInvalid`
    (RFC 17 §5.4, RFC 14 §9.4). RFC 17 §5.4's sketch holds that branch as a comment; it becomes
    code with the service's. Epics 2, 7 and 8.
26. **An exact-name `QUERY_DIRECTORY` pattern** (RFC 22 Appendix G's `QUERY_DIRECTORY` row; §5.1,
    §12.2, §12.3). Settled by RFC 22 §12.2: a pattern without wildcards is answered by
    `LookupEntry`, a listing of one name, which returns the stored spelling and applies the
    listing's rights and access-based filter. A property test holds that it and the scan return the
    same entry, over names known to trouble SMB clients; a pattern holding `<`, `>` or `"` scans as
    any wildcard does. The service's call and its use are Epic 8's (T8.6).
27. **A mid-name private-use space or dot** (RFC 22 §12.3, Appendix B). Settled by RFC 22 §12.3: on
    a `posix` share U+F028 and U+F029 map back only in the run of spaces and periods that ends the
    name, and are ordinary characters anywhere else, so `a` U+F028 `b` never opens the file `a b`. On
    a `windows` share the name exists once, in its private-use spelling (RFC 7 §3.8). T2.4 builds the
    service's half, T8.1 tests what SMB shows. Epics 2 and 8.
28. **The stream split and the unmapping** (RFC 22 §12.1, §12.3). Settled by RFC 22 §12.1: a path is
    split at the wire's `:` before any private-use character is mapped back, on either kind of share,
    and `name:`, `name:stream:` and a stream on an inner component are refused. Epics 7 and 8.
29. **A change notification's buffer** (RFC 22 §8, §3.3). §8 buffers changes per open up to the
    request's `OutputBufferLength`, while §3.3 keeps a parked notification to a small-class reply,
    and neither caps the adapter's memory per client. Settled in review (Simone, 13 Nov): one
    global cap on buffered notifications, about 5% of the process memory limit, rather than one per
    client; past it the next request completes `STATUS_NOTIFY_ENUM_DIR`, as §8 already answers an
    overflow, with no share per client under it. RFC 22 §8 and RFC 24 §2.2 say so, the cap read
    against RFC 24's node budget. Epic 11 (T11.4).
30. **An unknown create context** (RFC 22 Appendix D, §16). Settled by RFC 22 Appendix D: an unknown
    one is ignored, and a listed one carried twice, or a conflicting pair of durable contexts
    (`DH2Q` beside any other, `DH2C` beside `DHnQ` or `DHnC`), is refused. T7.5 answers so, with a
    test of a `CREATE` carrying `AAPL` and an unknown 16-byte tag. Epic 7.
31. **A reply larger than the client's buffer** (RFC 22 §9, §10, §11). RFC 22 names no
    `STATUS_BUFFER_TOO_SMALL` or `STATUS_BUFFER_OVERFLOW` for `QUERY_INFO`, a security descriptor
    or `QUERY_ALLOCATED_RANGES`, and Explorer's security tab sizes a descriptor by asking first
    with a small buffer. Settled for `QUERY_ALLOCATED_RANGES` by RFC 22 §16.5. Proposed for the RFC pull request: each of those commands' answer, as
    MS-SMB2 gives it. Epics 8, 12 and 13. Settled for a security descriptor: RFC 22 §11 answers
    `STATUS_BUFFER_TOO_SMALL` with the size needed. Epic 12 (T12.4).
32. **Binding a channel** (RFC 22 §4.2). Settled by RFC 22 §4.2, which lists each refusal of a
    bind and its status.
    §3.1's one `ServerGuid` relies on these refusals: session IDs count from 1 in each process
    (§4.3), so another node can hold a different session under the ID a bind names. Epic 5
    (T5.6).
33. **`Exchanges`' key** (RFC 20 §4.4's `Exchanges`). SMB keys an exchange in
    progress by session ID alone, which is predictable. Proposed for the RFC pull request: key it
    by the connection too. Settled by RFC 20 §4.4: one `Exchanges` per connection. Epic 4.
34. **An all-zero `ClientGuid`** (RFC 22 §4.4). Settled by RFC 22 §4.4: it is served, and each of
    its authenticated sessions joins a record of its own, so its opens get no lease, oplock,
    durable or persistent handle. Epic 5 (T5.4), with T9.2, T10.1 and T10.4.
35. **Reused resume keys and volatile `FileId`s** (RFC 22 §6.1, Appendix F's
    `SRV_REQUEST_RESUME_KEY`). For a `FileId`, settled by RFC 22 §6.1: the volatile half is never
    reissued in its session, and the persistent half must match. A resume key can still name a later
    open. Proposed for the RFC pull request: generation bits in it. Epic 13.
36. **Closing one tree's opens** (RFC 17, RFC 20 §4.3, RFC 22 Appendix G). Settled: RFC 20
    §4.3 exempts `TREE_DISCONNECT`, and a `CREATE` whose tree was disconnected while it ran,
    from the one-call rule: one `Close` per open.

### 6.2 Programme and ownership

Pending a decision on [#3119](https://github.com/cubbit/dittofs/issues/3119) unless another
thread is named.

1. **The authenticator behind `SignIn`** (S6a, S6b; RFC 17 §2.3; RFC 18 §2.6, §3; RFC 20's plan,
   risk 10). The seams are RFC 17 §2.3's `vfs.Deps.Auth`, behind `SignIn`, and `vfs.Deps.Names`,
   behind `Spell` and `Find`. RFC 18's plan (#4058) declares them at its S1 and wires identity
   behind them at its S2 (S6a); its E5 to E7 add Kerberos, the PAC, the directory and pass-through
   (S6b), and its E8 composes identity into the node. Until its S2, `internal/vfs/shares.go`'s stubs
   answer `ErrAccess`, on `feat/storage-v2` and in `memory.New` alike. They gate S4b, the rows of
   E4, E5, E6 and E12 where sign-in or a name succeeds, and every authenticated session on the
   real service: the workload with its lease and handle, AD sign-in,
   lsarpc and descriptors over the composed node. This plan does not build the authenticator, nor
   its SMB half: its code is `internal/identity`, which no adapter package may import (RFC 20
   §2.3). The one exception is `ServerNames`, which T4.2 adds to `pkg/identity` and
   `internal/identity` in place of the `ComputerName` read RFC 18's plan's T7.11 built.
   #4058 has not merged; the S and E numbers cited here are checked again when it does.
2. **`gss`'s owner** (RFC 20 §4.4; RFC 20's plan's ledger and risk 5). The ledger gives `gss`'s
   NTLM and SPNEGO mechanisms, `Exchanges`' second leg, `Identity`'s `Secret` arm and their
   `gsstest` initiators to this plan (E4) until it has an RFC of its own; the Kerberos side, its
   `Context`, mechanism, initiator, `Exchanges` over one leg, `Identity` from a Kerberos context and
   RFC 4121's MIC token, which SPNEGO's mechanism-list MIC over Kerberos also needs, to RFC 21's
   plan's epic 13, which builds them first, agreed with Marco on 25 Nov; and RFC 4121's `Wrap` and
   `Unwrap`, which no SMB code calls, to RFC 21's plan too; the
   RPCSEC_GSS context table has its own row, RFC 21's plan's. E4 is an epic of its own, tested
   against `memory.New`'s `SignIn` and importing no SMB package. Options for what stays here: keep
   it here, or its own RFC.
3. **The composed in-process node** (S5; RFC 20 §7's in-process layer; RFC 22 §18's suites
   paragraph). #4050's epic 3 builds `internal/node/nodetest`; with RFC 20's epic 7 it serves SMB,
   and S5 is that. It lands after #4050's S2, later than a harness without `internal/node` would
   land; E14 and E16 need it, and RFC 22 §18's suites paragraph runs its fault rows in `unit`
   through it.
4. **The node and the cutover** (S7; RFC 20's plan, risk 3). RFC 20's S4 is #4050's S2, and S7 is
   #4050's S3 for SMB, RFC 20's epic 7 on that S2; until then no real client reaches SMB through
   `dfs`.
5. **`translate` shared with RFC 21** (RFC 19 §5.1, RFC 20 §4.9). This plan creates `translate`
   with what SMB calls; RFC 19 §5.1's NFSv4 functions are RFC 21's, which has no plan. Whichever
   plan lands first fixes the package's shape.
6. **Cross-protocol rows** (RFC 20 §7.4; RFC 22 §16.6, §18). They need RFC 21's adapter; RFC 20's
   plan's ledger gives them to the two plans jointly. T16.6 runs SMB's halves when both serve.
7. **RFC 20's track C order** (RFC 20's plan, §3.4). This plan needs only its epic 6's SMB half;
   T6.1 and T6.3 before T6.2 and T6.4 bring S2 and S3 forward here, at no cost to NFS, which no plan
   builds on yet.
8. **A Windows runner** (RFC 22 §18's suites paragraph). E15 provides the Windows runner CI runs
   `clients/windows` on, a hosted one, and owns that cell. The profile-container run also needs a
   Windows client with FSLogix joined to the test domain, which `integration/ad-dc`'s domain
   controller serves. A hosted runner is gone after its job, so the run stays parked until a host
   is provisioned.
9. **Copy, clone and snapshots below the service.** `Copy` and `Clone` answer unbuilt until RFC 17's
   plan's piece 11, which waits for the engine's journal-only part
   (`rfc-8-journal-only-engine-plan.md`), which builds both; `Snapshots` answers an empty list
   until RFC 12's store view, which #3119 leaves for later. E13's copy and clone rows wait for
   piece 11; T13.4 is parked (§6.5).
10. **Namespace moves** (RFC 27, out of scope). RFC 22 §18's move rows need a move between
    installations, parked until RFC 27 is built.
11. **Layout beyond RFC 20's** (RFC 20 §2.5; RFC 20's plan, §4). `adaptertest/smbclient/` for the
    scripted client and `test/wire/` for the wire tests are proposed here; neither RFC 20 §2.5 nor
    RFC 20's plan places them.
12. **The burn-down's size.** v2's failures in `smbtorture`, `smbtorture/kerberos`, `wpts`
    and `fs-fuzz` are known only once E15 turns them on, so T16.3 is planned after E15
    and counted in no total; a first guess of 8 man-days is likely low for four suites burned down
    from zero. Estimated after E15.
13. **Witness** (RFC 22 §14; amendment A1; plan gap 3). Witness pays off only with a second node:
    `CLIENT_MOVE` needs a target node, `RESOURCE_CHANGE` a floating address, and RFC 22 Appendix A
    has Windows Server run it on clusters. Amendment A1 marks it (cluster) in RFC 22, so it and its
    listener wait with RFC 22 §18's other (cluster) steps, owner the cluster stage, plan gap 3
    settled then; until then `rpc.witness` is a `known.yaml` entry with its reason, as the other
    (cluster) rows are.
14. **What RFC 18's plan asks of this one** (#4058's O3), and where each belongs. The test double:
    sign-in runs on `memory.New` (rule 7). SPNEGO's mechanism-list MIC is `gss`'s (RFC 20 §4.4),
    over Kerberos RFC 4121's MIC token and over NTLM the NTLMSSP signature, in E4 (T4.4); an
    anonymous or guest session holds no key (RFC 18 §3.6; RFC 22 §4.1) until plan gap 17 settles.
    The AP-REP carries no subkey and `Keys.Session` is kept whole, as #4058's O3 and §4.4 have them
    (T4.3), and `gss.Context` carries `Keys` by amendment A4. The CHALLENGE's names are plan gap
    15, and lsarpc's opnums 6, 15 and 130 are plan gap 16.

### 6.3 Risks

1. **Track A is the workload's critical path.** E3, E5, E9 and E10 run in sequence, and the
   workload's handle needs all four plus S5 and S6a outside this plan; its run with Windows needs S6b
   and S7 too. Track B is longer, but the workload waits for neither its E12 nor its E14.
2. **S1 freezes RFC 20 §4.7 before SMB exercises it.** `testproto` proves the surface's mechanisms,
   not SMB's holds by cause or a break's order. Gap 1 is settled; plan gap 4's resolution is an
   RFC 17 and RFC 14 change that leaves RFC 20 §4.7 as it is, and plan gap 6 is an RFC 20 §4.5
   change, cheapest before RFC 20's S1.
3. **Points outside the plan.** S5 waits for RFC 20's epic 7 on #4050's S2 (§6.2, point 3); S6a
   and S6b are RFC 18's plan's (#4058), which has not merged. If its S2 comes after E5, S4b and
   the loopback rows that need it wait for it; if S5, S6a or S6b come late, E14's DittoFS side
   and E16's in-process rows wait, and track B has nothing to fill with but E16's rows.
4. **Lifted code.** The Kerberos, SPNEGO and NTLM mechanism code comes from `develop`'s history
   (RFC 20 Appendix B); it is re-tested against published vectors and captures, since v1's tests ran
   on real stores.
5. **The release goal against what this plan parks.** RFC 22 §18 wants every SMB suite green at
   its expected failures when RFC 22 is done. `clients/windows` meets it through E15, which
   provides its Windows runner and owns the cell. T13.4's Previous Versions stays parked until
   RFC 12's store view, and RFC 22 §15 now declines it until then, so smbtorture's `smb2.twrp`
   tests and WPTS's `BVT_EnumerateSnapShots` are in RFC 22 §18's list. Claim-based access control
   is declined in RFC 22 §11, so WPTS's `BVT_CBAC_*` are in that list too (§6.5).

### 6.4 RFC 20's ledger rows for SMB

Each row is one of [RFC 20's plan](rfc-20-adapters-plan.md)'s deferral ledger (its §6.2), or, where
the row names it, of the open points (§9) of RFC 20's [epic 2](rfc-20-adapters-epic2.md) or
[epic 6](rfc-20-adapters-epic6.md) document.

| Row of RFC 20's plan's deferral ledger | Here |
| --- | --- |
| SMB 2.1 to 3.1.1 commands and `ioctl/` | E3, E5 to E13, one row per command of Appendix G |
| transform header, signing, encryption, credits, message-ID window, multichannel session registry, `Caps` | E3; the registry and binding in E5 |
| SMB callbacks: lease break, change notify, lock wait, revoked | E9 (lease break, revoked), E11 (notify, lock wait) |
| `IPC$`, `dcerpc`, srvsvc share listing, lsarpc lookups | E6 |
| `gss`: Kerberos, NTLM, SPNEGO, `Exchanges`, `Identity`, `gsstest` | E4: NTLM, SPNEGO, `Exchanges`' second leg, `Identity`'s `Secret` arm and their initiators; the Kerberos side RFC 21's plan's E13 (its T13.9 to T13.11) |
| `gss`: RFC 4121 MIC token (`Context.MIC`) | not here: RFC 21's plan's E13 (its T13.12); E4's T4.4 calls it for the mechanism-list MIC |
| `gss`: RFC 4121 `Wrap`, `Unwrap` | not here: the row stays in RFC 20's plan's ledger, its owner RFC 21's plan and its trigger RFC 21's first RPCSEC_GSS `INIT` handler (§6.2, point 2) |
| `translate` | E7 (access masks), E8 (attributes, times, `Fit`), E12 (descriptors) |
| the error-table rows and the totality test | E3 (T3.8); the helper it calls, built by RFC 21's plan's E16 (its T16.11) |
| handler tests on `memory.New` and `vfstest.Faults`, the one-call rule read per handler from `memory.New`'s record | E2 (harness), every handler epic |
| operation codecs, golden vectors, 0-allocation gates | each command's epic; the gates in E7 and E8 |
| the import test's entry call sites and 800-line allowlist | RFC 21's plan's E2 (its T2.6) |
| the scripted client and a shared golden helper | E5 (client); the helper RFC 21's plan's E2 (its T2.5) |
| cross-protocol rows (RFC 20 §7.4) | E16, jointly with RFC 21's plan |
| end-to-end rows (RFC 20 §7.5) | E16 |
| wire tests against Samba (RFC 20 §8) | E14 |
| the end-to-end benchmark, nightly tracking, a soak | E16 |
| the authenticator | not here: RFC 18's plan (#4058), its S2 and E5 to E7 (§6.2, point 1) |
| the `/durable-handles` listing | not here: unowned, §6.5's deferral ledger (plan gap 13) |
| `test/required-tests.json` pins for SMB's authorization gates | E16 |
| SMB's suites skipped by the data-path skip (`smbtorture`, `smbtorture/kerberos`, `wpts`, `clients`, `fs-fuzz`'s base cell) | E15 (turned on), E16 (green) |
| `ConnInfo.Session`: the `Conn` call that names the session a connection carries (RFC 20 §3.4) | E5, with the session registry (T5.2) |
| a `FlowControl` conformance check in `adaptertest` that each protocol's `Flow` passes: under an ended context `Admit` takes a free place or returns at once (RFC 20's epic 5, its D8) | built by RFC 21's plan's E8 (its T8.5), `adaptertest.FlowConformance`; E3's T3.6 runs SMB's `Flow` through it |
| RFC 20 §10.1's `adapter_translation_refused_total`, `adapter_record_decode_failures_total` and `adapter_record_replays_total` | with `translate` (E7, E8, E12) and the client record (T5.4) |
| `internal/mfsymlink`, deleted by RFC 20's T1.1 for having no importer | not here: unowned, §6.5's deferral ledger |
| the import test's cases for the packages two protocols share: a protocol may import `translate` and `gss`, `translate` imports only neutral types, `gss`'s own clause, `smb/dcerpc` imports no SMB package (epic 2's §9) | each with its package's first commit: `gss` in RFC 21's plan's E13 (its T13.9), `dcerpc` in E6, `translate` in E7 |
| a command added to a table without a vector in its protocol's suite fails the suite, a check in `internal/adapter/smb` (epic 6's §9) | E3, with the first command |
| each request's `vfs.Call` and its `Identity`, built from SMB's session with SMB's capabilities (RFC 20 §4.4, RFC 22 §16.1, RFC 17 §3.0; epic 6's §9) | E5 (§7's §16.1 row; T5.3) |
| an `IOCTL` buffer decoded by its control code (RFC 22 §16; epic 6's §9) | T3.5 |
| a buffer decoded by its information class (RFC 22 §16; epic 6's §9) | T8.2 |
| a security descriptor's self-relative offsets (RFC 22 §16, §11; epic 6's §9) | T12.1 |
| the encoder's `resources.Buf` segment (RFC 20 §5.3), once RFC 20 names the call (epic 6's §9) | T7.6 |

### 6.5 Deferral ledger

What this plan knowingly does not build. Each row cites the section that defers it.

| Deferred | Why | Owner | Trigger |
| --- | --- | --- | --- |
| Named streams in the service: passing the stream an open names to open state, `renameAt` refusing a rename through a stream's open, the `SetAttr` and `Rename` tests of A6, the stream rows of T7.5, T8.4, T8.5 and T8.8, and T10.1's stream case (plan gap 25) | the store neither lists nor creates a named stream: listing is in RFC 17's plan, §5 point 3 (`Files.Streams`), and no RFC names the call that creates one | unowned | the store lists and creates named streams |
| Listing a volume's quotas: `SMB2_0_INFO_QUOTA` with no SID list | RFC 22 Appendix E.1: `Quota` answers one principal's, and nothing lists them | unowned | an operator is seen to need the list over SMB, the management API's not being enough |
| The profile-container run (§6.2, point 8) | it needs a Windows client with FSLogix joined to the test domain | unowned: the test infrastructure's | a Windows host with FSLogix, provisioned and joined to the test domain: E15's runner is a hosted one, gone after its job |
| Claim-based access control (Dynamic Access Control): conditional entries on directory claims, WPTS's `BVT_CBAC_*` ([#5732](https://github.com/cubbit/dittofs/issues/5732)) | RFC 22 §11 declines it: no identity carries directory claims, and conditional entries are refused | unowned | a customer needs claim-based access control, or RFC 18 adds AD claims |
| §6.3's namespace-move rows, RFC 22 §18's move rows (§6.2, point 10) | a move between installations needs RFC 27's move | RFC 27's plan, not written yet | RFC 27's move is built |
| Witness, RFC 22 §14 (amendment A1; §6.2, point 13) | **(cluster)**: one node has no other node to move a client to | the cluster stage | a share served by more than one node |
| The trigger of the re-list at a new node epoch (RFC 14 §2.1): what tells the adapter that the epoch rose under live sessions, so that it calls `Connect` again for each client it holds a session of | **(cluster)**: on a single node the epoch rises only at `Start` (RFC 14 §11.2), when the node holds no session; a rise under live sessions comes with a new node lease, which only a cluster has (RFC 0's glossary, node epoch) | the cluster stage | a node takes a new lease at a higher node epoch while it holds sessions |
| `/durable-handles`, v1's listing of durable opens, which RFC 20's plan's ledger gives this plan (plan gap 13, §6.4) | RFC 23 defines no endpoint or record for it, and RFC 23's plan (#4050) builds none | unowned | RFC 23 adds an endpoint over RFC 14 §8.1's durable opens |
| T13.4, Previous Versions, with §18's §15 rows (E13; §6.2, point 9) | `Snapshots` answers an empty list until RFC 12's store view, which #3119 leaves for later; kept in E13, it would stall track C on RFC 12 | the stage that builds RFC 12's store view, running T13.4 as written here | RFC 12's store view answers `Snapshots` |
| T16.1's remote outage on reads on the composed node, §18's §16.5 row, and the steps of its "§16.5 full journal", "§16.5 delay causes" and "§16.5 end of file" that need a store out of reach, one that refuses a put, or evicted blocks (E16; §7) | a journal-only node has no remote tier to fail; the rows' `memory.New` half, through `vfstest.Faults`, stands in T7.6 and T9.5 | RFC 8's second part, the remote tier (stage 3 of #3119, planned separately) | a composed node with a remote tier |
| Wire scripts for the RPC services on `IPC$`, quotas, the control codes RFC 22 serves and a Kerberos sign-in (E14, §1.2 of its document) | RFC 20 §8.5 names no script for the first three, which E6, E12 and E13 test; Kerberos needs Samba and the node in one domain (S6b) | unowned | a client depends on one of these replies where Samba's differs, or a test's node can join the fixture's domain |
| `internal/mfsymlink`, Minshall+French symlinks, which RFC 20's plan's ledger gives this plan (§6.4) | RFC 22 names no Minshall+French symlink, so no epic builds it | unowned | RFC 22 states them, or a recorded decision drops them |
| The SMB suites on the S3 profile (E15's §1.2 and D2): the `badger-s3` cells of `smbtorture`, `smbtorture/kerberos`, `wpts`, `wpts/domain`, `clients`, `clients/smb21` and `clients/s3`, and `fio-verify/smb` | v1.0 is judged on the local Badger profile: offload is behind a flag, off by default, and dt refuses a remote store (`fixture.Unserved`), so `tests.yml` skips these cells | RFC 8's second part, the remote tier (stage 3 of #3119) | the remote tier is wired: a composed node whose shares' blocks reach a remote store |
| the v1 SMB switches and settings RFC 13's rows do not carry: the signing, encryption and guest switches, and the sizes and credits knobs (RFC 20's epic 1, its §9) | v1 behaviour a first customer's SMB setup may rely on; nothing on this branch reads them | this plan | claimed or dropped before the cutover (stage 7) |

## 7. RFC coverage

| RFC 22 section | Epic(s) |
| --- | --- |
| Start here, In short, §1, §1.1 (non-goals) | rule 8 in every epic |
| §2 (a profile container, end to end) | E16 (its §18 row) |
| §3.1 (dialects, capabilities), §3.2 (algorithms) | E3 |
| §3.3 (sizes, credits, held and parked requests, the pending ceiling) | E3 (credits, `HoldCodec`, ceiling); the floor and the pool are RFC 20's `core` |
| §4.1 (signing in) | E3 (signing and encryption rules), E4 (null and guest classification, the mechanism list, bare NTLMSSP and the CHALLENGE, plan gap 15), E5 (setup, keyless sessions, re-authentication, expiry), E6 (keyless confinement at `TREE_CONNECT`) |
| §4.2 (multichannel within one node) | E5 |
| §4.3 (reconnect after a node is lost) | E5 (`PreviousSessionId`, disconnect per session), E10 (reconnect) |
| §4.4 (the client record) | E5 (the record), E9 (break routing, lease join) |
| §5.1 (share flags), Appendix C | E6 |
| §5.2 (`IPC$` and the RPC services) | E6 |
| §6.1 (opening a file) | E7 |
| §6.2 (oplocks are leases), §6.3 (breaks) | E9 |
| §6.4 (durable and persistent handles) | E10 |
| §6.5 (replay) | E10 (create, channel sequence), E11 (lock sequences) |
| §6.6, §6.7 | pointers to §16.4 and §16.5 |
| §7 (byte-range locks), §8 (change notification) | E11 |
| §9.1, §9.2, §9.3, §9.5, Appendix E | E8 (security and quota classes: E12) |
| §9.4 (writes, flushes, stability) | E7 |
| §10 (control codes), Appendix F | E13 (`VALIDATE_NEGOTIATE_INFO`: E3; `QUERY_NETWORK_INTERFACE_INFO`: E5; pipe codes: E6; reparse codes: E8) |
| §11 (security descriptors) | E12 |
| §12.1 to §12.4 (names), Appendix B | E8 (stream paths at `CREATE`: E7) |
| §13 (rename and delete with open handles) | E8 |
| §14 (Witness) | (cluster) by amendment A1, the cluster stage (§6.2, point 13; plan gap 3) |
| §15 (Previous Versions) | E13's T13.4, parked (§6.5) |
| §16.1 (identity) | E5 |
| §16.2 (request identity) | E10 (replays matched against the open); the request ID minted for a forwarded call: RFC 20's plan's ledger row for `vfs.WithRequestID`, owner the RFC 17 cluster stage |
| §16.3 (namespace) | E8 (attributes, times, short names, names, delete pending), E7 (rights, open by ID), E12 (principals by SID) |
| §16.4 (open state) | E5 (client rows), E7 (open rows, `Adapter` bytes), E9 (grant rows), E10 (durable rows), E11 (lock and watch rows) |
| §16.5 (errors) | E3 (the table, chains, `core`'s refusals, drain roles), E7 (the read-only narrowing), E9 (holds by cause) |
| §16.6 (testing) | each epic's vectors, properties and fuzz targets; its table row by row below |
| §16.7, §19 (monitoring, observability) | rule 3; §19's recorder: plan gap 2 |
| §17 (invariants) | S1, S11, S27's credits: E3; S2, S20: E5; S19: E6; S3, S10's stability, S22, S28's open: E7; S7, S8, S15's IDs and change time, S17, S30: E8; S5, S6, S12, S13, S23, S26, S27's holds: E9; S4, S14, S25's replay, S29: E10 (a moved open's timeout: §6.2, point 10); S21, S25's names: E11; S16, (cluster): the cluster stage; S15's SACL, S28's handle: E12; S18: T13.4, parked (§6.5); S24: E13; S9: rule 8 and E7 |
| §18 (conformance) | row by row below; E14 (wire tests) |
| §20 (open questions) | not planned |
| Appendix A (prior art) | non-normative |
| Appendix D (create options and contexts) | E7 (decoding and options), E9 (`RqLs`), E10 (durable and app instance), E12 (`SecD`), E13 (`TWrp`, T13.4's, parked) |
| Appendix G (commands and service calls) | each command's epic |

Each row of RFC 22 §18 and of §16.6's table, by its requirement, with the subtasks that run it. A
row runs in the last epic it needs; a (cluster) step waits for a second node (RFC 22 §18, "Where
each check runs").

| RFC 22 row | Subtasks |
| --- | --- |
| §3.1 dialects | T3.9 |
| §3.1 server GUID | T3.2, T3.9; the second node (cluster) |
| §4.1 signing | T3.3 (on vectors), T6.1, T11.5 (the `CANCEL` steps) |
| §4.1 mechanism list, bare NTLMSSP | T4.4, T5.3 |
| §4.1 `CHALLENGE` names | T4.2, T5.3 |
| §4.1 keyless sessions | T4.5, T5.3, T6.1 |
| §4.1 sessions in setup | T4.1, T5.3, T5.5, T5.6 |
| §10 `IOCTL` header | T3.5 |
| §4.4 client record | T5.4, T10.5 |
| §4.1, §5.1 encryption | T3.4, T6.1, T11.5 (the `CANCEL` step) |
| §3.2 nonces | T3.4 (on the counter), T5.5, T5.6 |
| §4.1 ticket addresses | T4.3 (the address passed to `SignIn`), T16.1 |
| §4.2 multichannel | T5.6, T5.8, T16.3; the bind at another node (cluster) |
| §4.2 bind refusals | T5.6, T5.8 |
| §4.4 zero `ClientGuid` | T5.4, T9.2, T10.1, T10.4; the lease and durable handle half T10.5 |
| §4.4 guest session | T5.4, T5.5, T9.2, T10.1; the `CREATE` half T10.5 |
| §4.3, §6.4 reconnect | T10.5, T16.3, T16.5 (the primary's loss as a restart); the gateway node killed (cluster) |
| §6.4 matching | T10.5 |
| §6.4 client and name | T10.5, T16.2 (the byte-range lock step, and the `SET_INFO` and `QUERY_INFO` `Mode` steps) |
| §6.4 durable context | T10.5 |
| §6.4 directory | T10.5 |
| §6.4 durable across primary loss | T16.2 |
| §6.4, §9.4 stable on persistent | T16.2 |
| §6.4 routing | T10.5 |
| §6.4 app instance | T10.5 |
| §6.2, §6.3 leases | T9.6, T16.3, T16.6 (the NFS open) |
| §6.3 handle before sharing | T9.6 |
| §16.5 full journal | T9.5, T16.1; the composed node's steps with a store out of reach parked (§6.5) |
| §6.3, §16.5 freeze | T9.5, T11.5 (a moved share's lock and notify), T16.1; the move itself parked (§6.2, point 10) |
| §6.3 move without grace, on the named address | parked (§6.2, point 10) |
| §6.3 move with a Windows client | parked (§6.2, points 8 and 10) |
| §6.3, §16.5 grace | T9.5, T16.1 |
| §6.3 fence and budget | T9.2 (no lease context without a grant), T16.1 |
| §3.3 credits under a hold | T9.6, T16.1 |
| §3.3 pending ceiling | T6.3, T16.3 |
| §3.3 multi-session host through a freeze | T9.6, T16.1 |
| §16.5 share cap on a profile share | T16.1 |
| §6.5 replay | T10.3, T10.5, T11.5 (the lock sequence), T16.2 (the lock sequence across a restart), T16.3; through another node (cluster) |
| §4.3 session after a restart | T10.5, T16.2 |
| §7 locks | T11.5, T16.3, T16.6 (the NFSv3 write) |
| §7 waiting locks | T11.5 |
| §6.3 handle before sharing, NFS | T16.6 |
| §8 notify | T11.5, T16.3, T16.6 (changes and names over NFS); the subtree in another shard (cluster) |
| §9 info classes | T8.8, T16.3 (`smbtorture` and MS-FSA's cases in `wpts`) |
| §12.1 stream delete and rename | T8.8 (deferred, §6.5) |
| §9.3 timestamps | T8.8, T16.3, T16.6 (the NFSv3 `ctime`); the second node (cluster) |
| §9.3 allocation | T8.8, T16.6 |
| §9.1 file ids | T13.5, T16.6 (the NFSv3 handle) |
| §9.4 stability | T7.6, T16.2 |
| §9.4 loss reaches `FLUSH` | T7.7, T16.2; the move to another installation parked (§6.2, point 10) |
| §10 FSCTLs | T13.5, T16.1 (the clone hold, the 4 GiB copy), T16.3, T16.5 (Explorer across namespaces) |
| §11 SACL | T12.5, T16.6 |
| §12.3 names | T8.8, T16.6 |
| §12.4 symlink targets | T8.8, T16.6 |
| §13 rename | T8.8, T16.3, T16.6 |
| §14 Witness | (cluster) by amendment A1 (§6.2, point 13) |
| §15 snapshots | T13.4, parked (§6.5) |
| §3.1 capabilities | T3.9, T16.5 (a Windows client's persistent handle) |
| §4.3 per-session disconnect | T10.5 |
| §6.1 generic rights | T7.5, T16.4 (`mount.cifs`) |
| §16.3 delete of a directory | T8.8 |
| §16.3 read-only attribute | T8.8; the same steps against a Windows server are a manual run (RFC 20 Appendix C) |
| §6.1 times through an open | T8.8, T16.5 (Explorer, `robocopy`), T16.6 (NFS) |
| §13, §9.5 through the handle | T8.8, T16.1 (the refused deferred unlink) |
| §6.1 delete through the parent | T7.5, T16.5 (Explorer), T16.6 (NFS) |
| §16.5 delay causes | T9.5, T13.5 (copychunk from an incomplete source), T16.1; the composed node's steps with a store out of reach parked (§6.5) |
| §16.5 remote outage on reads | T7.6, T9.5; the composed node's half parked (§6.5) |
| §16.5 share removal | T11.5, T16.1 |
| §16.5 setting up without an interim | T5.8 |
| §11 backup intent | T12.5, T16.5 (`robocopy /B /SECFIX`) |
| §5.2 IPC$ | T6.4, T16.3 |
| §2 profile containers | T16.5; the gateway node failure (cluster) |
| §4.1 re-authentication | T11.5, T16.3 (`smbtorture/kerberos`) |
| §16.5 chains | T3.7 (`Pends` on vectors), T11.5, T16.3 |
| §4.1 expired session | T11.5, T16.3 |
| §4.3 `PreviousSessionId` | T5.7, T10.5 |
| §5.1 access-based enumeration | T6.1 (the flag), T8.6 (the listing the service filters), T16.6 (both mounts) |
| §11 owner entries | T12.5, T16.6 (the NFSv4 half) |
| §11 inheritance at set | T12.5 |
| §11 owner SID | T12.5 |
| §11 null DACL | T12.5 |
| §11 absent list | T12.5 |
| §11 malformed descriptor | T12.5 |
| §11 descriptor size | T12.5 |
| §11 query through the handle | T12.5 |
| Appendix E quota by SID | T12.5 |
| §16.6: §16.1 to §16.5 translation vectors | each table's subtask: T5.3 (§16.1), the cluster stage (§16.2), T7.4 and T8.3 (§16.3), T7.5, T9.2, T10.1 to T10.4 and T11.2 (§16.4), T3.8 (§16.5) |
| §16.6: §16.4 decoders fuzzed | rule 2, in each decoder's subtask (T7.1, T7.4, T7.8, T11.1, T12.1) |
| §16.6: §16.4 NLM against an SMB byte-range lock | T16.6 |
| §16.6: §16.4 SMB deny-write against an NFS write open | T16.6 |
| §16.6: §16.4 persistent state | T16.2 |
| §16.6: §3.3 parked pipe `READ` | T6.3 |
| §16.6: §16.5 a non-failure in a chain | T8.8 |
| §16.6: §16.5 a failure an `IOCTL` shares, a copychunk failure in a chain | T13.5 |
| §16.6: §16.5 a session in setup | T5.3, T5.5 (the re-authentication), T5.6 (the binding), T6.1 (the `TREE_CONNECT`) |
| §16.6: §16.4 end to end | T16.3 |

| Related RFC section | Epic(s) |
| --- | --- |
| RFC 20 §3.1's `IPC$` seams, §4.10's SMB entries | E6 |
| RFC 20 §3.3 (SMB callbacks) | E9, E11 |
| RFC 20 §4.4 (`gss`) | E4; the Kerberos side and the MIC token RFC 21's plan's E13 |
| RFC 20 §4.5, §7.3 (the error table, totality) | E3 |
| RFC 20 §4.6, §4.7 (SMB's `Security`, `Flow`, `HoldCodec`; `Park`; `Keep`) | E3, E9, E10, E11 |
| RFC 20 §4.9 (`translate`, `Caps`) | E1, E3, E7, E8, E12 |
| RFC 20 §5 (codecs), §6.10 (SMB codec gates) | each command's epic; gates in E7, E8 |
| RFC 20 §6.10's pipeline micro-benchmark and end-to-end benchmark, §7.4, §7.5 | E16 |
| RFC 20 §7.1 (call sites, file sizes), §7.2 (the runner on `memory.New` and `vfstest.Faults`) | RFC 21's plan's E2 (its T2.6; T2.2 and T2.4) |
| RFC 20 §7.2 (SMB's harness over that runner) | E2 |
| RFC 20 §8, Appendix C (wire tests) | E14 |
| RFC 20 §10 | rule 3 |
| RFC 18 §3.3, §3.5, §3.6 (wire halves) | E4 |
| RFC 18 §3.8 (re-authentication) | E5 |
| RFC 18 §4.4, §4.6 (SIDs, names) | E6, E12 |
| RFC 18 §10's Tier 2 SMB rows | not here: RFC 18's plan (#4058), its E9 |
| RFC 19 §2.4, §3.4 (rights, maximal access) | E7 |
| RFC 19 §3.5, §4.4, §5.1, §5.2 (privilege, inheritance, the translation) | E12 |
| RFC 19 §9's SMB rows | E16 |
| RFC 14 §2.1 (`Reach.Sessions`), its plan's L52 | E5 |
| RFC 14 §2.4, §5.3, §11.3's `Grants.Openers` | E9 |
| RFC 14 §2.10 (lock waiters) | E11 |
| RFC 14 §8.1 (SMB durable and persistent opens) | E10 |
| RFC 17 §3.2 (callbacks), §5.9's `WithHold` | E9, E11, E13 |
| RFC 17 §3.4 (`FileId` codec) | E7 |
| RFC 13 Appendix B's SMB settings | E9, E15 |
| RFC 24 §4.3 (the hold pool) | E9, through `core` |
| RFC 25 §2.1 (`smb_` prefix), §5.4, §6.1 | rule 3 |
| RFC 29's suites paragraph (R11), §4.10 | E2, E15, E16 |
