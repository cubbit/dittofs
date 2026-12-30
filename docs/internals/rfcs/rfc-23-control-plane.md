---
rfc: 23
title: "RFC 23 — the control plane"
component: control-plane
status: draft
depends_on:
  - "[[rfc-0-data-lifecycle]]"
  - "[[rfc-8-engine]]"
  - "[[rfc-9-gc]]"
  - "[[rfc-11-ownership]]"
  - "[[rfc-12-snapshots]]"
  - "[[rfc-13-configuration]]"
  - "[[rfc-15-topology]]"
  - "[[rfc-16-metadata-store]]"
  - "[[rfc-17-vfs]]"
  - "[[rfc-18-identity]]"
  - "[[rfc-19-authorization]]"
  - "[[rfc-20-adapters]]"
  - "[[rfc-24-resources]]"
  - "[[rfc-25-observability]]"
  - "[[rfc-26-catalog-backups]]"
  - "[[rfc-27-namespace-migration]]"
  - "[[rfc-30-kubernetes]]"
aliases:
  - RFC 23
  - control plane
  - management API
tags:
  - rfc
---
# RFC 23 — the control plane

**Status:** draft. [§13](#13.%20Open%20questions) lists what is known to be undecided.
**Audience:** anyone adding a management-API resource or action, changing how a
node is composed or how it applies a record, or writing a client of the API —
the CLI, the Kubernetes operator, a script.

Conventions, RFC 2119 keywords and test tiers are set once in the
[index](rfc-index.md). This document specifies behaviour, not the current code;
[Appendix B](#Appendix%20B%20%E2%80%94%20where%20the%20current%20code%20differs) says where the code differs.

---

## Start here

*Explanatory. The rules are in §1 onward; where this section and a rule differ, the rule wins.*

### In plain words

The **control plane** is how an operator changes what a DittoFS installation
serves: which shares exist, who may reach them, where their content goes, which
protocols listen. It has two halves.

- The **management API** is the one door for every change. It authenticates the
  operator, checks the change, and writes it as records in the metadata store
  ([RFC 16](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities)).
  It never reaches into a running component.
- The **node** — the one object each process builds — reads those records and
  makes its components match them: it adds a share's storage binding to the engine,
  starts or drains an adapter, applies a live setting. It builds every
  component once at start and then follows the records.

Think of a restaurant: the API is the order desk, the metadata store is the
ticket rail, and each node is a cook who reads the rail. Where the
picture breaks: an order the desk would refuse — a setting bound to stored
content ([RFC 13 §5.1](rfc-13-configuration.md#5.1%20A%20bound%20setting%20refuses%20change)) — never reaches the rail at all.

[RFC 13](rfc-13-configuration.md) says what a setting is, how far it reaches and
what changing it does. [RFC 16](rfc-16-metadata-store.md) says what the records
are. This RFC says how they are written and how a node applies them: the
resources and their lifecycles, the API's shape and its rules for concurrent
operators, long work and retries, who may call it, what is audited, and how a
node composes and changes its components.

**The problem, with one example.** Two operators look after `builds`. At 10:00
Dana opens the share's export policy to add build02's subnet. At 10:01 Eli opens
the same policy to switch it to `sec=krb5`. Dana saves at 10:02, Eli at 10:03.
Eli's copy was read before Dana's save, so his write puts back the old client
list: build02 is refused, and nobody knows why, because both writes returned
success. Then Eli deletes the old `profiles-test` share. The call takes longer
than his client's 30 s timeout; the client retries; the retry finds the share
gone and reports an error, though the deletion is running. He cannot see how far
it has got, and when the node restarts an hour later he cannot tell whether it
will finish.

Under this RFC:

1. Every resource read returns an **entity tag**. Eli's write carries the tag
   he read, which Dana's save has moved on; the API
   refuses it with "changed since read" (`412`), and his client shows him
   Dana's version to merge into (§4.4).
2. Every create and every action carries an **idempotency key**. Eli's retry
   carries the same key and gets the first call's answer back, not a second
   deletion (§4.5).
3. A deletion is a **long-running operation**: the first call answers `202`
   with an operation ID. The operation's progress is read from the removal's own
   durable cursor ([RFC 16 §2.3.2](rfc-16-metadata-store.md#2.3.2%20Removing%20a%20share)), so it survives the restart and
   any node can report it (§4.6).
4. Both operators' writes, refusals included, are in the **audit log** with
   who, when, from where and the generation before and after (§6).

**The words you need.**

- **node** — `node.Node`, built by `node.New`: it builds every component of the
  process, starts and stops them, and reconciles them with the records (§2).
- **resource** — one thing the API names: a share, a user, a remote store, an
  operation. Each maps onto records RFC 16 defines (§3.1).
- **generation** — the counter every record carries, raised by every change
  ([RFC 13 §2.3](rfc-13-configuration.md#2.3%20A%20record%20is%20versioned)); the entity tag of most resources (§4.4).
- **position** — the value of its kind's counter that a record's last change
  raised, carried by a setting, a share and a principal; how "applied" is
  computed (§2.4).
- **node-status record** — the one record each node writes about itself: what
  it has reconciled, refused and holds restart-pending (§2.4).
- **operation** — a resource that stands for work longer than one request, with
  a state and progress, readable from any node until it ends (§4.6).
- **API account** — a `User` record that holds an API role. Its role grants
  nothing on files ([RFC 18 §8](rfc-18-identity.md#8.%20Management-API%20users)); file access comes only from share grants (§5).
- **role** — `admin`, `operator` or `viewer`: what an API account may do
  through the API (§5.2).
- **audit record** — the durable record of one management action or sign-in,
  written in the transaction of the change it records (§6).

**What this RFC promises.**

- Every change to what an installation serves goes through the management API
  and is written to the metadata store; no component is changed by any other
  path, and the CLI is only a client of the API.
- A concurrent edit is never lost: a write that did not read the current
  generation is refused.
- A retried request is never applied twice, and work longer than one request is
  an operation that any node reports and that survives a restart.
- A role grants nothing on files, and the bootstrap administrator is never
  uid 0.
- Every management action, refused or applied, leaves an audit record, and an
  applied one cannot exist without it.
- Every node applies a change within RFC 13's bounds and reports the generation
  it runs, so "applied everywhere" is something an operator can read.

**How the rest is organised.** §1 gives the purpose and non-goals. §2 is the
node: composition, start and stop, and how it applies records. §3 is the
resources and their lifecycles — shares above all. §4 is the API's shape:
resources, reads, writes, concurrency, idempotency, operations, errors. §5 is
authentication and authorization of API accounts; §6 the audit; §7 the CLI; §8
cluster-wide behaviour; §9 versioning. §10–§12 are invariants, metrics and the
test plan; §13 lists open questions. Appendix A is prior art, Appendix B where
the current code differs.

### Scenarios

Each runs on a single node, N1, unless marked **(cluster)**.

**The first start.**

1. The explicit initialisation step ([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap)) creates the installation
   and the bootstrap account `admin`, with role `admin`, a password generated
   at random and printed once to the step's own output (§5.4).
2. `admin` holds no uid, gid, SID or Kerberos name and no share grant, so it can
   mount nothing ([RFC 18 §8](rfc-18-identity.md#8.%20Management-API%20users)).
3. N1 starts. The first sign-in as `admin` succeeds but returns a token that can
   only change the account's password (§5.4).
4. After the change, `admin` creates `profiles`, grants alice and bob
   `read-write`, and enables the SMB adapter.

Outcome: an installation is never reachable with a password nobody chose, and
its administrator reads no file it was not granted.

**Eli deletes `profiles-test`, and the client times out.**

1. `DELETE /api/v1/shares/sh_7Q…` with an idempotency key. The API runs
   `DeleteShare`'s first transaction — the mark — and answers `202` with
   operation `op_3c…` (§4.6).
2. The client's 30 s timeout fires before the answer arrives; it retries with
   the same key. The API finds the key's record and returns the stored `202` and
   the same operation (§4.5).
3. `GET /api/v1/operations/op_3c…` shows `running`, phase "files", 41,200 of
   about 90,000 files dropped.
4. N1 restarts. The removal resumes from its own record; the operation reads
   `running` again, its counts continuing from where they stopped.

Outcome: one deletion, visible throughout, finished after the restart.

**Two operators edit the export policy of `builds`.**

1. Dana and Eli each `GET` the policy; both see the same `ETag`.
2. Dana's `PUT` with `If-Match` and that tag commits, and the policy has a new
   tag.
3. Eli's `PUT` with `If-Match` and the old tag is refused `412`, code
   `generation_mismatch`, naming the current tag. The CLI re-reads, shows the
   difference, and asks Eli to apply his change to Dana's version.

Outcome: no write overwrites one its author never saw.

**(cluster) An operator changes the `atime` policy of `profiles` on N1.**

1. The API on N1 validates the value with the share component's own validator
   and commits the setting, raising the settings generation, and the audit record,
   in one transaction (§4.3).
2. Every node reads the settings generation each second, re-reads the record,
   and applies it, live, within 5 s ([RFC 13 §5](rfc-13-configuration.md#5.%20Binding%20classes)).
3. Each node reports the position it has reconciled through. `GET` on the
   setting shows `applied: 3 of 3 nodes` — N1, N2 and N3; had N3 been frozen,
   it would show N3 behind and the `config_generation_behind` condition naming
   it.

Outcome: one write, and an answer to "is it applied everywhere?" that is read,
not guessed.

## In short

- `node.New` builds every component of a node, and the node then follows the
  records. Start brings up the store, the content side, the filesystem service,
  the API, then the adapters; stop is the reverse. Every node runs both roles.
- The API writes records; it never calls a component (one exception: CP2). Every node
  applies records by their binding class and reports the generation it runs.
- A resource is addressed by ID. Reads are consistent; lists page by an opaque
  cursor. Every update and delete carries `If-Match` with the `ETag` read;
  every create and action carries an idempotency key, except the credential
  calls (§4.5).
- Work longer than one request is an operation: `202`, an operation ID, progress
  read from the owning component's durable cursor, readable from any node, and
  resumed after a crash by the component that owns the work.
- Errors are the components' own error values, carried as problem details with
  the field and the rule; one table maps each to an HTTP status.
- API accounts are `User` records with a role: `admin`, `operator`, `viewer`.
  Roles grant nothing on files. Tokens are short-lived and checked against the
  account on every call, so disabling an account takes effect within a second.
- Every action is audited in the transaction that applies it. The CLI is a
  client of the API and nothing else.

---

## 1. Purpose

The storage and protocol RFCs each name records an operator changes — a share's
state, a grant, a remote store's credential, a snapshot policy — and calls an
operator makes: a rebuild of GC's index ([RFC 9 §7.4](rfc-9-gc.md#7.4%20The%20index%20can%20be%20dropped%20and%20rebuilt)), a statement that a
backup location is lost ([RFC 13 §2.5](rfc-13-configuration.md#2.5%20A%20backup%20location%20is%20its%20own%20record)), a re-home ([RFC 27 §2.7](rfc-27-namespace-migration.md#2.7%20Moving%20one%20share%20out%20of%20a%20shared%20namespace)).
Each defers the door to this RFC. Without one owner, each resource grows its own
answer to the same questions — what a retry does, what two concurrent edits do,
who may call it, what is recorded — and the answers differ. This RFC answers
them once:

- the node: how it is composed, started, stopped and kept matching its
  records (§2);
- the resources and their lifecycles (§3);
- the API's shape and its rules for concurrency, retries and long work (§4);
- authentication and authorization of API accounts (§5) and the audit (§6);
- the CLI's place (§7), cluster-wide behaviour (§8) and compatibility (§9).

### 1.1 Non-goals

This RFC **MUST NOT** be read as specifying:

- what a setting is, its scope, its binding class, validation or secrets: those
  are [RFC 13](rfc-13-configuration.md)'s, which this RFC applies and does not restate;
- the records and their keys: [RFC 16](rfc-16-metadata-store.md)'s; this RFC
  names which records a resource writes, through RFC 16's `ControlPlane` view;
- what a component does with a record — a share's removal steps, a snapshot's
  cut, a move — which stays in the component's RFC;
- the identity of file principals, mapping and squashing:
  [RFC 18](rfc-18-identity.md)'s. This RFC owns only how an API account signs
  in to the API — the password check itself it asks of identity directly
  ([RFC 18 §8.1](rfc-18-identity.md#8.1%20The%20API%27s%20sign-in%20interface)) — and what its role permits there;
- what a caller may do to a file: [RFC 19](rfc-19-authorization.md)'s;
- metric and label conventions, how health is derived, and the delivery of
  events: [RFC 25](rfc-25-observability.md)'s. This RFC owns the management
  API's surface, including that health and readiness endpoints exist and who may
  call them;
- a node that runs only the `protocol` or only the `storage` role: every node
  runs both, as [RFC 15](rfc-15-topology.md)'s `ponytail:` marker records.

## 2. The node

**A node is one server process on one host, and the `*node.Node` it builds.**
It has three jobs and no others: it builds every component once (§2.1); it
starts and stops them in a fixed order (§2.2); and while it runs it makes them
match the control-plane records (§2.3). It is never on a request's path, holds
no routing or cluster logic of its own, and is called by nothing but the start
command and the test harness. Every node of an installation is one of these,
running the same binary ([RFC 15 §2.1](rfc-15-topology.md#2.1%20One%20node%20type)):
a single-node installation is one node over an embedded metadata store; a
cluster is several over one replicated store.

**The start command does five things, and nothing else.**

1. It reads the host's bootstrap — the facts needed before the metadata store
   can be reached, and only those ([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap)) —
   from the host's file or environment.
2. It calls `node.Preflight` (§2.1), the start check: over the store and the
   journal devices the bootstrap names, it refuses, naming the reason. A store
   with a directory is checked before anything opens, and a refusal leaves
   nothing opened. A store with no directory, such as FoundationDB's, is opened
   by the check through the host's opener, only once the wiring and the v1
   layout have passed, and checked through that KV, which a refusal closes.
3. It builds the `Config` (§2.1) from the bootstrap: the bootstrap, the key-value
   store the metadata store opens on, the transport (none on one node), the
   clock, the fault seam, the metrics registry and the logger.
4. It calls `node.New(cfg)`, then `Start`. An error from either is printed,
   naming the step that failed, and the process exits non-zero.
5. On a termination signal it calls `Stop` and exits: zero when every stop step
   completed, non-zero naming the step that missed its bound (§2.2).

```go
func run(ctx context.Context) error {
	boot := config.LoadBootstrap()               // the host's file or environment
	var db kv.KV                                 // a store with a directory opens after the check
	var open func(context.Context) (kv.KV, error)
	if boot.Store.Dir == "" {
		open = func(ctx context.Context) (kv.KV, error) { // a store with no directory: the check opens it, after its local refusals, and reads its KV
			var err error
			db, err = kv.Open(ctx, boot.Store)
			return db, err
		}
	}
	if err := node.Preflight(ctx, boot.Store.Dir, open, boot.V1Root(), boot.Devices(), systemClock{}); err != nil {
		if db != nil {
			db.Close()                           // the one thing opened
		}
		return err                               // the start check refused
	}
	if db == nil {
		db = kv.Open(boot.Store)
	}
	n, err := node.New(node.Config{Bootstrap: boot, KV: db,
		Transport: transportFor(boot), Clock: systemClock{}, ...}) // the one production clock: time.Now, a monotonic origin, time.After
	if err != nil {
		return err                               // nothing was started
	}
	if err := n.Start(ctx); err != nil {
		return err                               // what started is closed again
	}
	<-terminated(ctx)
	return n.Stop(context.Background())          // non-nil names the step that missed
}
```

The command reads no record and builds no component: a setting it applied
itself, or a component it built beside the node, would be a second composition
the records cannot reach.

### 2.1 The node builds its components

`node.New(cfg)` is the one composition root: the server's start command calls
it, and it alone names concrete component types. It builds every component from
that component's own `Deps`, in the order below, and returns the **node**, a
`*node.Node` that holds them all. `New` opens only the metadata store and
starts nothing: every view it hands out is bound to that store, so `New` calls
`metadata.Open` ([RFC 16 §3.2](rfc-16-metadata-store.md#3.2%20How%20it%20is%20assembled)) before it builds anything that takes one. No
constructor takes settings: each component's first settings arrive through its
`Apply`, which the node calls once it has read the records (§2.2 step 4) and
before it calls that component's `Start`. From then on the node is the only
code that starts, changes or stops a component:

- it adds, replaces and removes a share's storage binding in the engine
  ([RFC 8 §2.3](rfc-8-engine.md#2.3%20One%20engine%20per%20node%3B%20a%20share%20is%20a%20storage%20binding)) — adding, removing and quiescing a share never restarts
  the engine;
- it moves each adapter between configured, serving, draining and stopped, and
  reconfigures its listeners ([RFC 20 §3.1](rfc-20-adapters.md#3.1%20The%20adapter%27s%20states));
- it runs the sidecars, calling each one's `Sync` with the adapters it serves
  that are serving ([RFC 20 §3.5](rfc-20-adapters.md#3.5%20Sidecars));
- it hands a live setting to the component that reads it;
- it runs the operations no other component owns (§4.6).

A component **MUST NOT** build another component or close anything it was
handed, and the API **MUST NOT** call a component to change it: both go through
records the node applies. A handler that called the engine to add a share
"because it is quicker" would make the share's existence depend on which node
took the request.

> decision: the API writes and the node applies, even on a single node where
> a direct call would be shorter. A direct call is a second path: it runs on one
> node, it can succeed while the record write fails or the reverse, and a
> restart replays only the record. Revisit only if a change must take effect
> faster than the one-second generation read, and then shorten the read, not the
> path.

> ponytail: the node both builds and drives its components. Split the builder
> out when it gains dependencies a multi-node test cannot replace cheaply.

**The node is never on the request path.** `New` hands each adapter a
`vfs.Service` once, and an adapter's call goes to that service, never to the
node. The management API calls the node for nothing (one exception: CP2): it writes the
control-plane store, and the node applies the change through reconcile (§2.3).
So every change takes effect by one path — API, store, reconcile, the
component's call — on every node alike. The API's direct calls, but CP2's, are to
identity, to check a password and an account
([RFC 18 §8.1](rfc-18-identity.md#8.1%20The%20API%27s%20sign-in%20interface)), and to the material provider for a store's escrow check
([RFC 5 Appendix B.2](rfc-5-transforms.md#B.2%20Keys)), whose pass the API then records; both change nothing. The node holds no routing or cluster
logic: in a cluster, the one thing `New` does differently is build `vfs.Serve`
and the gateway.

![The node and what it builds. On the left, the management API writes records to the control-plane store, and the node reads its generations and drives every component: New builds them, Start starts them in build order, Stop stops them in reverse but hands the node's shards over before Serve stops, and reconcile calls addShare, removeShare and apply; the node is never on the request path. On the right, the components in build order from the bottom: 1 the metadata store and 2 the remote stores; 3 the syncer, beside the journals the engine opens itself; 4 open state; 5 the engine and 6 GC, its sibling, which is never passed into it; 7 identity; 8 the vfs filesystem; 9, in a cluster only, vfs.Serve and the gateway; 10 the adapters. The arrows are calls: the management API calls identity for sign-in only; the adapters call the vfs service alone, sign-in included; the gateway calls this node's Serve locally, or another node's Serve over the transport, using the router, so a local call is fenced too; Serve fences and deduplicates, then calls the local filesystem; the filesystem calls identity, open state, the metadata views and the engine; the engine calls the journal, the syncer, the metadata views and, through the root's adapter, open state for a clone's hold; GC calls the metadata store's Blocks view, the syncer and the remote stores; the syncer calls the remote stores](img/rfc23-node.svg)

**What `New` builds, in order.** Each row is built from its own `Deps`; the
Calls column is the call graph once it is built. The node owns every row and
closes it at the stop step named (§2.2); the remote stores are ref-counted per
store configuration, and the last storage binding to close one releases it.

| # | Component | `Deps` | Calls | Start / stop step (§2.2) |
| --- | --- | --- | --- | --- |
| 1 | metadata store ([RFC 16 §3.2](rfc-16-metadata-store.md#3.2%20How%20it%20is%20assembled)) | the KV, the host's bootstrap | the KV | opened by `New` / 9 |
| 2 | remote stores ([RFC 4 §4.10](rfc-4-remote-tier.md#4.10%20The%20connection%20pool%20is%20derived%20from%20its%20callers)), one client per store configuration | the store configuration, its `Secret` | the remote service | 5 / 8 |
| 3 | syncer ([RFC 3](rfc-3-syncer.md)) | the remote stores | the remote stores | 5 / 8 |
| 4 | open state ([RFC 14](rfc-14-open-state.md)) | `Records`, the metadata store's `OpenRecords` view; at `Start`, its `Sink`, which the filesystem implements | the metadata store, the `Sink` | 5 / 8, after the engine |
| 5 | engine ([RFC 8 §2.6](rfc-8-engine.md#2.6%20Dependencies%20and%20wiring)) | `Devices` and `Open`, the journal opener; the carver; the syncer; the `Existence`, `Content` and `Lifecycle` views; `Holds`, an adapter over open state's table (RFC 8's `CloneHold`), so open state is built before it | the journals, the syncer, the block-metadata views, open state through `Holds` | 5 / 8 |
| 6 | GC ([RFC 9 §2.5](rfc-9-gc.md#2.5%20Composition%20and%20lifecycle)), a sibling of the engine, never passed into it | its scheduler, the syncer; at each namespace's `Claim` and `Add`, the `View` of its `Blocks`, `Remote`, `Store`, `Keys`, `Claimant` and `Scoped` | `Blocks`, `Remote`, the syncer, `Keys` | `Claim` before the engine at 5, then 5 / drains at 5, closes at 7 |
| 7 | identity ([RFC 18 §2.6](rfc-18-identity.md#2.6%20Components%2C%20wiring%20and%20lifecycle)), built once and shared by row 8 and the management API | RFC 18 §2.6's `Deps` | the metadata store, the directory | 5 / 7 |
| 8 | `*vfs.Filesystem`, by `vfs.New` ([RFC 17](rfc-17-vfs.md)) | `Meta` (the metadata store), `Open` (open state), `Engine` (the engine); from identity, `Identity` (its `Resolver`), `Auth` (its `Authenticator`) and `Names` (its `Identities`) | identity, open state, the metadata views, the engine | 6 / 6 |
| 9 | **(cluster)** `vfs.Serve`, then the gateway by `vfs.NewGateway` ([RFC 17](rfc-17-vfs.md)) | `Serve`: the filesystem, the `Transport`, the `Router`; the gateway: `Local` (the checked `Service` that `Serve` returns), `Router`, `Transport` | `Serve`: the fence, the dedup, then the filesystem; the gateway: `Service`, `Router`, `Transport` | 6 / 4 |
| 10 | adapters ([RFC 20 §3.4](rfc-20-adapters.md#3.4%20Interface)) | `VFS`, the `vfs.Service` (the gateway in a cluster, the filesystem on one node), and nothing of identity; `Server` carries the node's installation and node IDs ([RFC 20 §3.4](rfc-20-adapters.md#3.4%20Interface)) | `vfs.Service`, sign-in and principal spellings included | 9 / 2 |

**What `New` looks like.** The sketch is illustrative and elides errors and
the values beside the rows. Where a component's RFC declares a constructor or a
`Deps` field, the sketch uses that name; where none is declared yet (the remote
stores, the syncer and the API), it names one. The node builds rows 2 to 5
through its content wiring, `internal/node/content` ([RFC 8 §2.1](rfc-8-engine.md#2.1%20Content%20composition)), the one
composition path it shares with the engine's checks; the sketch unrolls what the wiring builds.

```go
func New(cfg Config) (*Node, error) {
	n := &Node{}
	n.wd     = health.NewWatchdog(cfg.Clock)                             // RFC 25 §8.1: the root builds it from the clock; every watched loop takes its Loop from it
	n.meta   = metadata.Open(context.Background(), cfg.KV, metadata.Options{...}) // RFC 16 §3.2; the one thing New opens; everyone takes a view of it; closed last
	n.remote = remote.NewPool(remote.Deps{...})                         // one client per store configuration, ref-counted
	n.syncer = syncer.New(syncer.Deps{Remote: n.remote, ...})
	n.open   = openstate.New(openstate.Deps{Records: n.meta.OpenRecords(), ...}) // built before the engine, which holds it through an adapter; its Sink, the filesystem, is handed to its Start (§2.2 step 5)
	n.engine = engine.New(engine.Deps{
		Node: cfg.Bootstrap.Node /* what bootstrap.NodeID read: the node-id copies, or the host's key when no copy exists; refused as RFC 13 §2.2 says */, Devices: cfg.Bootstrap.Devices, Open: journal.Open, Syncer: n.syncer, // the engine opens its journals at Start
		Existence: n.meta.Existence(), Content: n.meta.Content(), Lifecycle: n.meta.Lifecycle(),
		Holds: cloneHolds{n.open}, ...}) // the root's adapter: engine.CloneHold onto CloneOpen, CloneClose and Recovery.Served, their errors mapped as RFC 8 §2.6 says, so the engine imports no open state
	n.gc     = gc.New(gc.Deps{Sched: workqueue.New(cfg.Clock, n.wd.Loop("gc.sched")), Syncer: n.syncer, ...}) // a sibling of the engine, never passed into it
	n.ident  = identity.New(identity.Deps{Store: n.meta, ...}) // no settings: the first Apply brings them
	n.fs     = vfs.New(vfs.Deps{Meta: n.meta, Open: n.open, Engine: n.engine,
		Identity: n.ident, Auth: n.ident, Names: n.ident, ...})                // the one identity, behind three narrow fields

	var svc vfs.Service = n.fs                                          // one node: the adapters call the filesystem
	if cfg.Transport != nil {                                           // (cluster); n.router is RFC 15's
		checked := vfs.Serve(n.fs, cfg.Transport, n.router, ...)        // the fence and the dedup around the filesystem
		svc = vfs.NewGateway(vfs.GatewayDeps{Local: checked, Router: n.router, Transport: cfg.Transport})
	}
	n.adapters = adapter.Deps{VFS: svc, ...}                        // handed to each adapter's factory as reconcile enables it; no identity; `Server` set from the store's `Installation` and `cfg.Bootstrap.Node`, `NodeEpoch` reads the node's current epoch: the one open state's `Start` raised, or (cluster) its lease's
	n.api      = api.New(api.Deps{SignIn: n.ident, ...})                // the same identity, called directly, never through vfs (RFC 18 §8.1)
	return n, nil                                                       // only the metadata store opened; nothing started
}
```

`Start` registers the node (§2.2 step 3), applies the records' settings to
every component (step 4), and then starts the rest in build order; `Stop`
hands over the node's shards before `vfs.Serve` stops, and otherwise stops everything in reverse.

**A call routed locally is fenced too.** In a cluster the gateway's `Local` is
the checked service `vfs.Serve` returns, never the bare `*vfs.Filesystem`, so a
call the gateway keeps on this node passes the node epoch, shard epoch, hop
count and dedup checks a forwarded call passes. Without them a stale "this
node is the primary" could act unfenced, and a retry first sent locally could
apply twice after a takeover. On one node there is no gateway and no fence.

**The node builds no journal.** The engine opens each device's journal itself,
through the opener the node passes as `Open`, once it has read the version floor,
the journal identity and the sync marks the store records, raising the journal's
open generation with the marks ([RFC 8 §2.5](rfc-8-engine.md#2.5%20Start%20in%20order%2C%20stop%20in%20reverse%2C%20and%20join%20before%20closing)); it closes them at its
stop. A journal built before that read could open with the wrong floor.

Beside the rows: the clock, the fault seam ([RFC 8 §2.1](rfc-8-engine.md#2.1%20Content%20composition)), the
metrics registry, the logger and the pools ([RFC 24 §2.3](rfc-24-resources.md#2.3%20The%20pools)) are values built
first and live until exit; the event sink ([RFC 25 §4.3](rfc-25-observability.md#4.3%20From%20the%20emit%20point%20to%20the%20spool)) is built with
identity and closed after the server; the operation runner (§4.6) and the API
address (§2.5, §4) are built after row 9 and stop after the adapters; the
sidecars ([RFC 20 §3.5](rfc-20-adapters.md#3.5%20Sidecars)) come with the adapters; and, **(cluster)**, shard placement
([RFC 11](rfc-11-ownership.md)) comes before the engine, and the client-address agent and the pNFS data server
([RFC 15](rfc-15-topology.md)) with row 9. Two things are not built by `New`, because records decide
them: storage bindings, which the node attaches through the engine, and each
adapter the records enable, which the node builds through its factory
([RFC 20 §3.4](rfc-20-adapters.md#3.4%20Interface)).

**The carver is not a component.** It holds no state ([RFC 2](rfc-2-carver.md)). The engine's
offload pipeline calls its `Cut`, at the pass's Carve stage
([RFC 8 §6.3](rfc-8-engine.md#6.3%20The%20offload%20pipeline)); it reaches the engine as a value in its `Deps`, and the
node starts and stops nothing for it.

**The node's surface.**

```go
package node // internal/node

// New builds every component of §2.1's table, in its order, each from its own
// Deps. It opens only the metadata store, and starts nothing.
func New(cfg Config) (*Node, error)
func (n *Node) Start(ctx context.Context) error // §2.2's start, then reconcile until Stop
func (n *Node) Stop(ctx context.Context) error  // §2.2's stop: the components in reverse build order

// Preflight is the start check. Over the store, which is a directory or, on a
// store with no directory, the KV the host's opener returns, and the journal
// devices the bootstrap names, and a pre-journal (v1) layout on a device or at
// the configured pre-journal root, it refuses naming what it found. It calls
// openKV only once the wiring and the v1 layout have passed, so a v1 host never
// reaches the store's host. It creates nothing, except that opening a store
// with no directory writes the node's clock ceiling first, also into a foreign
// cluster it then refuses. A first start meets two of its refusals most often:
// a store never initialised, and a bootstrap with no journal device. Exactly
// one of storeDir and openKV is set, and Preflight never closes the KV openKV
// returns: the host keeps it and hands the same KV to New.
func Preflight(ctx context.Context, storeDir string, openKV func(context.Context) (kv.KV, error), v1Root string, devices []string, clock Clock, opts ...journal.Option) error

// Config is what the host supplies and the node cannot build.
type Config struct {
	Bootstrap config.Bootstrap // RFC 13 §2.2
	KV        kv.KV            // what the metadata store opens on; the in-memory one, held to RFC 16's KV suite, in a multi-node test
	Transport vfs.Transport    // (cluster): nil on one node; the network one on 127.0.0.1 in a multi-node test
	Clock     Clock            // RFC 8 §2.1: the node's one clock, which every component's subset accepts
	Fault     Fault            // RFC 8 §2.1
	Metrics   *metrics.Registry
	Logger    *slog.Logger
	Tracer    trace.Tracer     // RFC 25 §8.1: the host's tracer, nil when tracing is off; each journal the engine opens starts its spans below it
}

// Records is the node's view of the control-plane store; not RFC 16's
// ControlPlane, which is the API's write view.
type Records interface {
	RegisterNode(ctx context.Context, n NodeRecord) error                      // §2.2 step 3: roles and version ranges, refused in the same transaction if an active version lies outside them or (cluster) the node record is marked decommissioned (RFC 13 §5.5)
	List(ctx context.Context, kind Kind, after string) iter.Seq2[Record, error] // paged (RFC 16 §3.1)
	AllSettings(ctx context.Context, after metadata.SettingKey) iter.Seq2[metadata.Setting, error] // every scope's settings in `CFG`'s key order, resumed from a cursor like every listing (RFC 16 §3.1), in metadata's pages of 256, one read transaction each, for the reconcile (§2.3): on every moved settings generation and on a full run
	Counters(ctx context.Context) (Counters, error)                            // settings, share list, principals, claim generation
	PutNodeStatus(ctx context.Context, s NodeStatus) error                     // §2.4
}

// Reconcile's three calls (§2.3). Unexported, so nothing but reconcile makes them.
func (n *Node) addShare(ctx context.Context, s metadata.Share) error      // its namespace's Claim (§2.2 step 5), a storage binding in the engine, its namespace in GC once held, the share open in *vfs.Filesystem
func (n *Node) removeShare(ctx context.Context, id metadata.ShareID) error // the same three, in reverse
func (n *Node) apply(ctx context.Context, c Counters) error                // Apply on identity, *vfs.Filesystem, the engine and GC, each with the values it reads
```

The node exports no status call. Readiness and conditions come from
[RFC 25](rfc-25-observability.md#3.%20Health)'s health registry, which `New`
hands the API, so the API never calls the node and the node, which holds the
API, forms no cycle with it.

> decision: the node exports `New`, `Start`, `Stop` and `Preflight` only,
> and is not restartable: a second `Start` is an error. Reconcile's calls are
> unexported, so no caller, the API included, can change a component by a
> second path. `Preflight` is exported because its probes read the
> storage the node's own configuration names: a package of its own for one
> function would add a boundary and gain nothing. Overturned if the check
> ever needs a second caller, and then by moving it beside that caller, not by
> exporting more of the node.

> decision: `Config` carries the host's `Tracer`, and only the journals the
> engine opens take it. The host builds the tracing provider, from the
> environment while no tracing setting exists, and the node builds no provider
> of its own. Overturned once the node reads tracing settings
> ([RFC 25 §8.1](rfc-25-observability.md)): it then builds the provider from
> them, hands the tracer to every component, and the field goes.

### 2.2 Start and stop

**Start.** `Node.Start` runs these steps, each completing before the next
begins. Steps 5, 6, 7 and 9 start the components in build order (§2.1):

1. **Refuse** what [RFC 15 §2.2](rfc-15-topology.md#2.2%20Startup%20refuses%20what%20cannot%20work) lists, and a missing or foreign
   installation ([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap)). `New` has already refused both: the first
   before it opens the metadata store, the second as `metadata.Open` reads the
   format record ([RFC 16 §3.2](rfc-16-metadata-store.md#3.2%20How%20it%20is%20assembled)). A start creates no installation.
   Once the store is open, the node writes a missing `node-id` copy into each
   journal directory whose `format` names the journal the store records for
   this node and device, and into no other ([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap), [RFC 28 §2.1](rfc-28-journal-format.md#2.1%20Layout)).
2. **Open the listeners.** From here the node's health endpoints answer
   (§2.5): live, not ready. The node's API address and the metrics listener
   open here, the metrics listener unless `metrics.listen` is `off`
   ([RFC 13 Appendix C](rfc-13-configuration.md#Appendix%20C%3A%20the%20bootstrap%20file)). Until step 7, every `/api/v1` route but `/api/v1/health` answers
   `503` `starting`. Once the store is open, a start over a store holding a
   v1.0-rc namespace with no `NS‖ns‖claim` record refuses here, before step 3
   writes the node record, naming v1.0-rc→v1.0 upgrades unsupported (§3.3): the
   operator's store is left as it was.
3. **Register the node**: its version ranges and roles in its node record
   ([RFC 13 §5.5](rfc-13-configuration.md#5.5%20A%20node%20joins%20only%20where%20its%20versions%20overlap)), refused in the same transaction if an active version lies
   outside them, or **(cluster)** if the node record is marked decommissioned,
   naming the node: a decommissioned node ID never registers again, and since an absent
   record is written, a decommission marks the record and never deletes it
   ([RFC 15 §4.4](rfc-15-topology.md#4.4%20Node%20channels)). A refusal stops the node here, before the engine's start
   transactions run or any adapter serves.
4. **Read the records**: the settings, the share list and the principals
   generation, and apply the provisioning file if one is named
   ([RFC 13 §2.4](rfc-13-configuration.md#2.4%20Records%20can%20be%20declared%20in%20a%20provisioning%20file)).
   No component has started yet, so an item whose write needs one — a user
   whose Kerberos name the directory must confirm, for one — cannot be
   applied here. Such an item refuses the whole file, as any change the API
   would refuse does, and the start stops with a reason naming the item and
   the component it waits for. The operator reverts the item to its last
   applied value, or removes it if it is new, raising the file's revision,
   starts the node, and applies the change by a reload. A managed item the
   file leaves unchanged writes nothing and consults no component. A write
   whose follow-on is an operation the runner drives, such as a prune's
   removal of a share, a user or a group, waits on no component: the
   operation is recorded here and runs once the runner starts. Then `apply` (§2.3) hands identity,
   `*vfs.Filesystem`, the engine and GC their first settings through `Apply`, so
   every component holds the records' values before any of them starts.
5. **The content side and the state the filesystem reads**, in build order:
   **(cluster)** shard placement ([RFC 11](rfc-11-ownership.md)); the remote
   stores; then GC's `Claim` ([RFC 9 §2.5](rfc-9-gc.md#2.5%20Composition%20and%20lifecycle)) for every namespace a share this node
   serves names, and every one the node adds to GC without a share, which reads the namespace's claim ([RFC 27 §2.1](rfc-27-namespace-migration.md#2.1%20One%20installation%20per%20namespace%2C%20proven%20by%20a%20claim)) and decides that namespace's
   shares before the engine serves any of them or GC starts on it:
   - **held**: they serve;
   - **copy** — the claim names this installation with a nonce it did not
     record under its current instance part: they are bound `Fenced`, serving reads and refusing writes as
     [RFC 8 §11.2](rfc-8-engine.md#11.2%20Every%20condition%20in%20RFC%200%20%C2%A710%20has%20its%20engine%20behaviour%20here)'s copied-image row says, until an operator accepts the copy
     (`:accept-copy`, §3.3);
   - **foreign** — the claim names another installation, is `released`, or is
     missing on a namespace whose claim this installation wrote — and
     **pending** — a namespace still being created — and **unread**, a `Claim`
     that failed:
     they are not attached.

   Every answer but held raises the health condition `namespace_unclaimed`
   ([RFC 25 §3.9](rfc-25-observability.md#3.9%20The%20condition%20registry)), naming the namespace and the answer. The node runs
   `Claim` again for every namespace it serves, holds unattached or is draining
   when the installation's **claim generation** moves — an `:accept-copy`'s
   settle, a first claim (a create, re-home, restore or import) and a `Recheck`
   that found a mismatch each
   raise it ([RFC 16 §4.2](rfc-16-metadata-store.md#4.2%20Keys%3A%20per-file%2C%20per-share%2C%20content-addressed)) — reading it with the other counters once a
   second (§2.3); an unread namespace it retries at that read, backing off to
   once a minute. Once it answers held, the node attaches the namespace's
   unattached shares, rebinds its `Fenced` ones to the state their share record
   holds, `Serving` or quiesced, through the engine's `Bind`
   ([RFC 8 §12.1](rfc-8-engine.md#12.1%20One%20content%20interface%2C%20called%20by%20the%20filesystem%20service)), and adds the namespace to GC. A namespace that answered
   held and now answers anything else is removed from GC: on copy its shares
   rebind `Fenced`, on any other answer they detach.

   > ponytail: a moved claim generation reruns `Claim` for every namespace the
   > node has, one remote read each. It moves only on a create, an import, an
   > accept or a mismatch. Key the rerun on a per-namespace change stamp when a
   > fleet's creates make those reads show in its request costs.

   None of these fails the start. Then open state, handed the built filesystem
   as its `Sink`
   ([RFC 14 §11.2](rfc-14-open-state.md#11.2%20Lifecycle)); the engine, in
   [RFC 8 §2.5](rfc-8-engine.md#2.5%20Start%20in%20order%2C%20stop%20in%20reverse%2C%20and%20join%20before%20closing)'s order, handed the whole set of attached shares in
   one call, whose rebuilt clones wait to run until step 6 serves their
   source's shard; GC, with each namespace `Claim` answered held, and no other;
   identity and the event sink. Only a share
   created while the node serves is attached alone, decided by its namespace's
   answer the same way: the node runs `Claim` first unless the namespace has
   answered held since the claim generation last moved, so a share created into
   a `Fenced` namespace is bound `Fenced` too.
6. **`*vfs.Filesystem`** (`Start`, [RFC 17](rfc-17-vfs.md)); then, **(cluster)**, `vfs.Serve`, the
   gateway, the client-address agent and the pNFS data server. Then every
   removal a crash interrupted runs its step 3 here: for each shard this node is
   primary of whose share's removal has reached step 3 and whose `rm` row is
   not yet offloaded, `JoinShare`, then open state's `DropShare`
   ([RFC 16 §2.3.2](rfc-16-metadata-store.md#2.3.2%20Removing%20a%20share)), before any adapter serves.
7. The **operation runner** (§4.6), which resumes the operations this node
   holds; then the **management API**, which starts accepting calls.
8. **The first full reconcile** (§2.3) completes, and, **(cluster)**, the node
   holds a live node lease and its node epoch
   ([RFC 11 §3.1](rfc-11-ownership.md#3.1%20The%20primary%20is%20fenced%20by%20an%20epoch)).
9. The **adapters**, each from configured to serving as its records say, then
   the **sidecars**, synced with the adapters now serving. An adapter listens
   only from here, so no client reaches a node that has not reconciled or has
   no node epoch to stamp, and no call is answered retry-later while the node
   starts.
10. **The node's status** (§2.4) is written once, naming what step 9 started,
    the port each adapter bound included; a write that fails, or does not answer within its bound, fails the start.
    Then **reconcile** (§2.3) until `Stop`.

Readiness turns true once every adapter the records enable is serving or was refused at configured ([RFC 20 §3.7](rfc-20-adapters.md#3.7%20Health%20and%20probes)), step 10 has written the node's status, and every journal's spare pool has reached its targets at least once or stopped short for good — a full device, the journal's maximum, or a read-only journal — so a write is not refused for want of a spare the pool could still make; a refused one raises `adapter_refused` and the others serve. Only the probe waits on the spares: the API admits its calls from step 7 as before, so a pool that never settles leaves a node its operators can sign in to.
Until that write commits, the store holds the last start's status, whose ports
a restart may have released, so a reader that waits on `/health/ready` reads
this start's.

**Stop.** `Node.Stop` stops the components in reverse build order, each step
completing before the next, except that the node's shards are handed over
before `vfs.Serve` stops (step 4), while other nodes can still reach it:

1. Readiness turns false, so whatever steers clients stops sending them
   ([RFC 20 §3.1](rfc-20-adapters.md#3.1%20The%20adapter%27s%20states)), and reconcile stops.
2. The sidecars are synced with the empty set, so nothing is advertised that is
   about to stop; then every adapter is `Stop`ped, which drains it
   ([RFC 20 §3.1](rfc-20-adapters.md#3.1%20The%20adapter%27s%20states)), all of them concurrently, under one context, its
   deadline the step's start plus the longest `drain_timeout` of the adapters
   stopped. The step's bound is that deadline plus 30 s, the longest a `Stop`
   waits for its connections' `OnClose`. Then the retrier the adapters hand a failing
   `Disconnect` to, `Deps.Retry`, stops, dropping what it still holds
   ([RFC 20 §3.2](rfc-20-adapters.md#3.2%20A%20connection%27s%20lifecycle)).
3. The management API stops accepting calls, and calls in flight run to their
   answer within step 2's deadline; then the operation runner stops, leaving
   each operation it drives at its last durable step and releasing its claim
   (§4.6).
4. **(cluster)** The shards this node is primary of are handed over
   ([RFC 11 §4](rfc-11-ownership.md#4.%20Moving%20files%20and%20primaries)) while `vfs.Serve` still receives, so another node's
   call for one of them meets a refusal naming the new primary instead of
   waiting for a failover. Then the pNFS data server, the client-address agent
   and the gateway stop, then `vfs.Serve`.
5. GC drains ([RFC 9 §2.5](rfc-9-gc.md#2.5%20Composition%20and%20lifecycle)).
6. `*vfs.Filesystem`'s `Drain`, then its `Stop` ([RFC 17](rfc-17-vfs.md)).
7. The event sink and identity close, and then GC.
8. The engine stops in RFC 8 §2.5's reverse order, which joins its clone
   batches and closes every storage binding, its journals and its flows; then
   open state closes, after every `CloneClose` those batches sent; then the
   syncer and the remote stores close.
9. The metadata store closes last.

The API outlives the adapters on purpose: an operator watching a drain reads its
progress through the API. A failure at any start step stops the start, closes
what the earlier steps opened in reverse, the metadata store `New` opened last, and leaves `/health/ready`
answering `not ready` and `/api/v1/health` naming the step and its error until
the process exits.

**A stop step that misses its bound** leaves open every component that a later
step would close under it, and the stop goes on to the steps that do not depend
on it ([RFC 8 §2.5](rfc-8-engine.md#2.5%20Start%20in%20order%2C%20stop%20in%20reverse%2C%20and%20join%20before%20closing), step 5). The process then exits non-zero, naming
the step. The next start recovers as after a crash, so a stop never closes a
store under a live loop in order to exit cleanly.

### 2.3 The node reconciles; it does not take orders

The node holds two pictures: the **desired** one, read from records, and the
**running** one, the components it built. It acts only on the difference:

| Record changed | The node, on each node it concerns |
| --- | --- |
| a share created | `addShare`: its namespace's `Claim`, decided as §2.2 step 5 says; a storage binding in the engine, `Fenced` on a copy; the share's namespace in GC once it answers held; the share open in `*vfs.Filesystem`; admission reads the share list through `ShareList.Version` ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)) |
| a share removed | `removeShare`, at the step its removal names ([RFC 16 §2.3.2](rfc-16-metadata-store.md#2.3.2%20Removing%20a%20share)): at step 3, for each shard this node is primary of whose `rm` row is not yet offloaded, the storage binding to `removing`, `*vfs.Filesystem`'s `JoinShare`, then open state's `DropShare` ([RFC 17 §2.5](rfc-17-vfs.md#2.5%20Lifecycle)); then the same three as `addShare`, in reverse |
| a share's state changed | moves the share's storage binding to quiescing and back — back to `Fenced`, not serving, while its namespace answers copy (§2.2 step 5) — ([RFC 8 §2.3](rfc-8-engine.md#2.3%20One%20engine%20per%20node%3B%20a%20share%20is%20a%20storage%20binding)); admission reads the state itself on every call ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)), and a removal's steps run in their owner ([RFC 16 §2.3.2](rfc-16-metadata-store.md#2.3.2%20Removing%20a%20share)) |
| a share's live setting | hands the new value to the storage binding, within RFC 13's live bound |
| a remote store's live or next-write setting — endpoint, credential reference, storage class, block target, the transform chain but its encrypt stage, as [RFC 13 Appendix B](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings) classes them | is applied once per store, to the component that reads it: endpoint, credential reference and storage class to the one store client every context on that store shares ([RFC 4 §4.10](rfc-4-remote-tier.md#4.10%20The%20connection%20pool%20is%20derived%20from%20its%20callers)), after [RFC 13 §5.2](rfc-13-configuration.md#5.2%20Reaching%20the%20same%20content%20another%20way%20is%20not%20a%20change) has proven a new endpoint or credential; the block target to the block assembler ([RFC 2 §5](rfc-2-carver.md#5.%20The%20block%20assembler)) and the transform chain to the engine's codec ([RFC 5 §2.2](rfc-5-transforms.md#2.2%20Where%20it%20runs)), GC's relocation included, for the store's contexts. No storage binding is replaced |
| a `Secret`'s new version | the component holding the reference resolves it again within the live bound, and the node reports the version it holds (§2.4, [RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)) |
| a change [RFC 8 §2.1](rfc-8-engine.md#2.1%20Content%20composition) counts as a change of a share's backends | builds the new context beside the old, `Fenced` while its namespace answers copy, switches admission to it, then joins and closes the old one. A new context that fails to build leaves the old one serving and the record refused |
| an adapter enabled or disabled | builds it with `New` and starts it, or drains and stops it; one enabled again is built anew with `New`, since a stopped adapter is never started again ([RFC 20 §3.4](rfc-20-adapters.md#3.4%20Interface)) |
| an adapter's live setting | applies it to connections set up afterwards ([RFC 20 §3.1](rfc-20-adapters.md#3.1%20The%20adapter%27s%20states)) |
| an adapter's restart-class setting | builds a new adapter through its factory with the new settings. `New` opens nothing, so a setting it refuses leaves the old adapter serving and the record refused. Only then the node drains and stops the old adapter and starts the new one; the others keep serving. If the new one fails to start, the node builds and starts one with the last settings that served, and reports the record refused (§2.4) |
| a sidecar enabled or disabled | `Sync` with the serving adapters, or with none ([RFC 20 §3.5](rfc-20-adapters.md#3.5%20Sidecars)) |
| a node-scoped or installation-scoped restart-class setting other than an adapter's (row above) | nothing until the process next starts; the node reports the record as restart-pending (§2.4) |
| a principal | `apply`, handing identity the new principals generation, which is in the identity cache's key ([RFC 18 §7.2](rfc-18-identity.md#7.2%20Local%20changes%20take%20effect%20within%20a%20second)) |
| a grant or export policy | nothing: it raises no counter, and admission reads the share's grant-list version and `ExportPolicy.Version` on every call, which are in the admission cache's key ([RFC 18 §7.2](rfc-18-identity.md#7.2%20Local%20changes%20take%20effect%20within%20a%20second)) |
| a shard record | nothing: the gateway's `Router` reads shard records itself, and [RFC 11](rfc-11-ownership.md)'s epochs keep its routing correct |

Every row is one of reconcile's three calls (§2.1): a share created or removed
is `addShare` or `removeShare`, a change of its backends is both, the grant,
export-policy and shard rows call nothing, and every other row is `apply`, which hands each component — identity, `*vfs.Filesystem`, the
engine, GC, the adapters and the sidecars — the values it reads.

The node learns of changes the way RFC 13 and RFC 18 already require — by
reading the four counters (the settings generation, the share list version,
the principals generation and the claim generation) once a second — and never from the API request that
made them: a request hands the node no change. The node that wrote a setting
or a principal **MUST** still apply it at once, so that an operator's own next
call sees it ([RFC 18 §2.6](rfc-18-identity.md#2.6%20Components%2C%20wiring%20and%20lifecycle)): once the write commits, the node
reads the counters, wakes its reconcile, and answers once its reconciled-through
positions (§2.4) cover the values it read. Only a pass that read the counters
after the commit can raise them that far, so the write **MUST NOT** answer on a
pass already running when it woke reconcile. It waits no longer than the call
lasts and at most one second, the bound
[RFC 18 §7.2](rfc-18-identity.md#7.2%20Local%20changes%20take%20effect%20within%20a%20second)
sets for every node; a write whose wait ends first answers as every committed
write does (§4.3), and its resource's status (§2.4) says where it is applied. A record that does not
validate when the component is built stops only what it configures
([RFC 13 §6](rfc-13-configuration.md#6.%20Validation)), and the node reports it refused.

A reconcile step is idempotent: run twice on the same records it does nothing
the second time. So the node **MUST** also run a full reconcile at start and
after any read of the store that failed, not only on a moved generation: a
change missed during a store outage is then found at the next read that works.
A full reconcile lists records by kind in pages
([RFC 16 §3.1](rfc-16-metadata-store.md#3.1%20Lookups%20by%20ID%2C%20listings%2C%20and%20who%20may%20use%20them)),
and reads every scope's settings in pages of 256 through `AllSettings` (§2.1), as
each moved settings generation does too (every `Setting` or `Secret` change,
every write of `Installation.Join` and every decommission raise it); what bounds its rate is open (§13). Each page is its own read transaction, so
a write can land between two, and a walk could then mix two states of the
store. The reconcile therefore reads `CFGGEN` before the first page and again
after the last page: if it moved, it discards the walk and walks again in the
same pass. The pass reports as applied only the generation it read before
its first walk, and the next poll reports the newer one.

### 2.4 What a node reports

Each node writes, in its own node-status record, once at start step 10 (§2.2)
and then at most once a second and only when a value changed:

- the **settings generation**, **share list version** and **principals
  generation** it has reconciled through: the highest value of each counter
  such that it has acted on every change up to it — applied it, refused it, or
  marked it restart-pending; the node's own write waits on these positions as
  the node holds them, not on this record (§2.3);
- the records it refused, each with the generation and the error;
- the records whose restart-class field has changed since it started — its
  restart-pending set;
- its health conditions, as [RFC 25](rfc-25-observability.md) derives them;
- each adapter, by protocol: its state (configured, serving, draining or
  stopped), the settings generation it runs and, while it serves, the TCP port
  its protocol's listener bound, so §3.4's status shows it per node;
- the version of each secret it holds, so that an old version is deleted only
  once every node that resolves the secret holds the new one
  ([RFC 13 §7](rfc-13-configuration.md#7.%20Secrets));
- the source name, revision and content hash of the last provisioning file it
  applied, none when its bootstrap names no file
  ([RFC 13 §2.4](rfc-13-configuration.md#2.4%20Records%20can%20be%20declared%20in%20a%20provisioning%20file)).
  A file it refused leaves this as the last one applied; the refusal is its
  health condition.

A record's own generation (§4.4) counts its changes; it is not comparable with
these counters. So every record of a reconciled kind — a setting, a share, a
principal — **MUST** also carry its **position**: the value of its kind's
counter that its last change raised, written in that change's transaction.
A grant, an export policy, a netgroup and a quota carry none: each call reads
their versions, which are in the cache keys that hold them
([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)), so
one is applied on every node from its commit. A record at position *S* is **applied**
on a node once that node has reconciled its kind through at least *S* and the
record is in neither its refused set nor its restart-pending set. The API joins
these reports into each resource's status (§4.1), so "applied on 2 of 3 nodes;
N3 behind by 7 s" is a read, not an inference. The "of" counts the registered
nodes ([RFC 13 §5.5](rfc-13-configuration.md#5.5%20A%20node%20joins%20only%20where%20its%20versions%20overlap)), each node record's status read, so a node that stopped reporting still
counts and shows as not applied, rather than leaving the count as though it
were never there.

> ponytail: a node reports three reconciled positions and the exceptions, not
> one generation per record, so the report stays one small record at 10⁴
> shares. The cost is that "applied" is inferred from a high-water mark, which
> holds only because the node acts on changes in counter order and lists
> every change it did not apply. Report per-record positions if a component
> ever applies records out of order.

### 2.5 Health and readiness endpoints

Every node serves on its API address these three endpoints:

| Endpoint | Answers | Authentication |
| --- | --- | --- |
| `GET /health/live` | `200`, with the one word `live`, while [RFC 25 §3.5](rfc-25-observability.md#3.5%20Liveness)'s watchdog holds; `503` otherwise | none |
| `GET /health/ready` | `200` when the node is ready, `503` when not, with one word of body: `ready`, `starting`, `draining`, `not_ready` | none |
| `GET /api/v1/health` | the node's health conditions and those of the installation, each with its cause, as [RFC 25 §3.7](rfc-25-observability.md#3.7%20What%20the%20health%20answers%20report) sets out | `viewer` |

The unauthenticated endpoints **MUST NOT** carry anything but that one word: no
share name, client count, grace state or version. A probe needs to know whether
to send traffic, and an anonymous caller is owed nothing more. What "live",
"ready" and each condition mean is [RFC 25 §3](rfc-25-observability.md#3.%20Health)'s; that a draining
adapter is not ready is [RFC 20 §3.1](rfc-20-adapters.md#3.1%20The%20adapter%27s%20states)'s. The endpoints answer from step 2
of start (§2.2), so a node stuck recovering its journal says so instead of
refusing connections.

**The metrics listener** ([RFC 25 §2.8](rfc-25-observability.md#2.8%20Export)) has an address of its own, separate
from the API's, a bootstrap fact of the host
([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap)). It is served without authentication, over the API's TLS on
every address but loopback, and opens at start step 2, unless `metrics.listen` is `off`,
which opens none ([RFC 13 Appendix C](rfc-13-configuration.md#Appendix%20C%3A%20the%20bootstrap%20file)).

> decision: the metrics listener asks for no token, because a scraper must
> reach every node and holds no API account. What it
> exposes to anyone who reaches the address is RFC 25 §2.4's labels: share and
> remote store names and counts, never a file name, user content or a secret
> ([RFC 25 §2.8](rfc-25-observability.md#2.8%20Export)). Overturned if those names are themselves sensitive in
> a deployment, and then by binding the address to a management network or by
> requiring a token.

## 3. Resources and their lifecycles

### 3.1 The resources

Each resource maps onto records RFC 16 defines, and is written only through its
`ControlPlane` view ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)) or, for work a component owns, through
that component's surface:

| Resource | Records | Lifecycle | Written through |
| --- | --- | --- | --- |
| installation | `Installation`, the store format record | created by the initialisation step only; active versions raised by `:raise-format` | [RFC 13 §5.5](rfc-13-configuration.md#5.5%20A%20node%20joins%20only%20where%20its%20versions%20overlap) |
| node | `Node`, node status | registered at each start; drained, decommissioned by the operator, which marks the record decommissioned and keeps it | [RFC 30 §5.2](rfc-30-kubernetes.md#5.2%20Scale-down%20is%20a%20drain), [RFC 11 §4](rfc-11-ownership.md#4.%20Moving%20files%20and%20primaries) |
| remote store | store configuration settings, its credential `Secret` | created; edited under RFC 13's classes; deleted only when no namespace names it | RFC 13 |
| namespace | namespace settings and key records | created with its bound fields; deleted when no share names it and drained | [RFC 9 §7.6](rfc-9-gc.md#7.6%20A%20namespace%20no%20share%20names%20is%20drained) |
| share | `Share` (info, state, namespaces), `ExportPolicy`, share settings | §3.2 | `ControlPlane` |
| grant | `ShareGrant` | set, `none` included; removed by its own call | `SetGrant`, `DeleteGrant` |
| quota | `Quota` | set; one that limits nothing deletes | `SetQuota` |
| user, group, membership | `User`, `Group`, `Membership` | §3.5 | `ControlPlane` |
| netgroup | `Netgroup` | put, delete | `ControlPlane` |
| setting | `Setting` at a scope | put; a default is the absence of a record | RFC 13 |
| secret | `Secret` | write-only: set, rotate, delete, each authorized as its owning resource's write (§5.2); never read | [RFC 13 §7](rfc-13-configuration.md#7.%20Secrets) |
| adapter | adapter settings, installation scope per adapter, with a node override for the port alone | §3.4 | RFC 13, [RFC 20 §3.1](rfc-20-adapters.md#3.1%20The%20adapter%27s%20states) |
| snapshot, snapshot policy | `Snapshot`, policy settings | [RFC 12](rfc-12-snapshots.md#3.1%20Interfaces) | `Snapshots` |
| backup location, backup | its record, backup records | [RFC 13 §2.5](rfc-13-configuration.md#2.5%20A%20backup%20location%20is%20its%20own%20record), [RFC 26](rfc-26-catalog-backups.md#4.1%20Interfaces) | `Backups` |
| move, re-home | their records | [RFC 27](rfc-27-namespace-migration.md#3.1%20Interfaces) | `Migration`, `Rehome` |
| operation | operation record | §4.6 | the API |
| API token, session | token and session records | §5.3 | the API |
| audit record | audit record | §6 | the API, in the change's transaction |

Operation, token, session and audit records, and the node-status record of
§2.4, are records this RFC adds; [RFC 16](rfc-16-metadata-store.md#4.2%20Keys%3A%20per-file%2C%20per-share%2C%20content-addressed) defines their keys.

### 3.2 A share

A share's states are RFC 16's ([§2.3.1](rfc-16-metadata-store.md#2.3.1%20Share%20names%2C%20paths%20and%20state)); this section says which API call
moves it between them and what the API returns.

![A share's states: create leads to enabled; enabled and quiesced move to each other by quiesce and resume; either moves to being removed by delete; being removed ends with no record, or with retired when snapshots are detached, and retired ends with no record when its last detached snapshot is deleted; rename, re-path and re-home loop on enabled and quiesced; under each state, what admission answers](img/rfc23-share-states.svg)

| Call | From | To | Answer |
| --- | --- | --- | --- |
| `POST /shares` | — | `enabled` | `201`; serving once its binding is (below) |
| `POST /shares/{id}:quiesce` | `enabled` | `quiesced` | `200`; admission answers `ErrDelay` |
| `POST /shares/{id}:resume` | `quiesced` | `enabled` | `200` |
| `PATCH /shares/{id}` name or path | `enabled`, `quiesced` | same | `200`; one transaction raising `ShareList` |
| `POST /shares/{id}:rehome` | `enabled`, `quiesced` | same | `202`, an operation ([RFC 27 §2.7](rfc-27-namespace-migration.md#2.7%20Moving%20one%20share%20out%20of%20a%20shared%20namespace)) |
| `DELETE /shares/{id}?snapshots=…` | `enabled`, `quiesced` | `being removed`, then gone or `retired` | `202`, an operation ([RFC 16 §2.3.2](rfc-16-metadata-store.md#2.3.2%20Removing%20a%20share)) |
| `POST /shares` with a `from` snapshot or backup | — | a new share | `202`, an operation (clone [RFC 12](rfc-12-snapshots.md#2.6%20A%20writable%20clone%20is%20a%20new%20share%20in%20the%20same%20namespace), restore [RFC 26](rfc-26-catalog-backups.md#2.3%20Restore)) |

**Create is one transaction.** `POST /shares` names the share's name, path,
namespace — an existing one, or the specification of a new one, created in the
same transaction — and its settings. The API validates the name and path under
RFC 16's rules, the settings with each component's validator, and refuses a
share whose namespace names no remote store ([RFC 8 §2.1](rfc-8-engine.md#2.1%20Content%20composition)). The transaction
writes the share's records, its root directory, its state `enabled`, its export
policy as the request states it — the flavours are required, with no default —
and raises `ShareList`; it writes **no grant**. A new namespace's records
include its unclaimed `NS‖ns‖claim` record, written in the same transaction if
absent ([RFC 27 §2.1](rfc-27-namespace-migration.md#2.1%20One%20installation%20per%20namespace%2C%20proven%20by%20a%20claim)).
Its first claim follows the transaction as an operation (§4.6), and the share
serves once it has run.
A new share is reachable by nobody until an operator grants it.
The body may also name the root's `owner` (a user's ID), `group` (a group's ID) and
octal `mode`, setuid, setgid and sticky included, each optional, under `root`; the
transaction writes them into the root it creates, the owner and group read
tracked, and refuses `400` one naming no user or group, or a mode beyond
`7777`. Left out, the root is nobody's with mode 0755, so no grant lets a
caller create in it ([RFC 7 §2.8](rfc-7-namespace-metadata.md#2.8%20A%20share%20is%20one%20filesystem)).
They set the root only at create; after it, a chown or chmod through a
protocol changes it, like any file. `dfsctl share create` spells them
`--owner`, `--group` and `--mode`, resolving the names to IDs.

> decision: a new share admits nobody. An open default is one operator's
> forgotten step away from a share every client on the network can write.
> Revisit if a provisioning workflow shows the extra grant call to be the common
> error, and then make the default a named template, not an open one.

A share is **serving** on a node once that node has added its storage binding
and the binding reports serving ([RFC 8 §2.3](rfc-8-engine.md#2.3%20One%20engine%20per%20node%3B%20a%20share%20is%20a%20storage%20binding)). Create returns at commit,
before that; the share's status shows each node's state, and `?wait=serving`
on a `GET` returns when every node that serves it reports serving or a node
refuses it. A refusal counts only from a node that has reconciled the share
list through the share's position, since a node keeps a refusal until it acts
on a later change, and one from before a fix is stale. Until membership says
which nodes serve a share, every registered node counts, so a node that has
reported nothing holds the wait to its bound.

**Quiesce and resume name their expected state.** Each is one
`SetShareState(from, to)` ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)), and needs no `If-Match`: the
expected state is its precondition. A quiesce of a share that is already
`quiesced` answers `200` and changes nothing; one of a share `being removed`
answers `409` with `ErrStale`.

**Delete is one-way and asynchronous.** The API runs `DeleteShare`, which
returns once the mark has committed — the name and path free, every call into the
share `ErrStale` — and answers `202` with an operation whose progress is the
removal's own state record (§4.6). The snapshot disposition is a required query
parameter when the share has snapshots; RFC 16 §2.3.2's refusals — a cut
running, a GC pause, locked snapshots under `delete` — come back as `409` with
the component's error.

**Rename and re-path are edits, not moves.** Both change only index rows and
raise `ShareList`; handles, opens and tree connects keep working by `ShareID`
([RFC 16 §2.3.1](rfc-16-metadata-store.md#2.3.1%20Share%20names%2C%20paths%20and%20state)). Neither changes a binding: a share's namespace changes only
by `:rehome` ([RFC 13 §5.1](rfc-13-configuration.md#5.1%20A%20bound%20setting%20refuses%20change)).

**Every write that names a share reads its state.** A `PATCH`, grant, export
policy, quota or share-scoped setting of a share `being removed` or `retired`
is refused `409` `ErrStale`, as RFC 16 §2.3.2 step 1 requires; the API adds no
check of its own beside that one.

### 3.3 Stores and namespaces

A **remote store** is a store configuration ([RFC 13 §3](rfc-13-configuration.md#3.%20Scopes)): endpoint,
bucket, credential reference, transform chain and the rest. A **namespace** is
created on one, with its bound fields — prefix, chunking settings, whether it
encrypts — fixed at creation. The API applies RFC 13's classes and two rules of
its own, the first two below:

- a namespace's create is refused `400` `invalid`, naming
  `spec.settings.encrypts`, when its stated `encrypts` differs from whether its
  store's transform chain encrypts;
- a namespace's create is refused `400` `invalid`, naming
  `spec.settings.remote.prefix`, when its prefix is, holds or is held by another
  namespace's prefix on the same endpoint and bucket, the prefixes compared as
  bytes, as S3 compares keys, and the endpoints as the spelling of one URL (two
  names for one service are not judged): two stores never share a namespace
  ([RFC 4 §4.2](rfc-4-remote-tier.md#4.2%20Names%20in%2C%20locations%20kept%20inside)) and share a bucket only under different prefixes
  ([RFC 4 C.2](rfc-4-remote-tier.md#C.2%20Layout%20in%20the%20bucket)). Only the create is judged: namespaces created before the rule
  may overlap, and a deleted namespace keeps its record and prefix taken until RFC 9 §7.6's drain deletes them (`Forget` for pending, foreign or copy, step 3 for a held one, unread waiting on `Claim`; [RFC 9 §7.6](rfc-9-gc.md#7.6%20A%20namespace%20no%20share%20names%20is%20drained));

- a bound field is refused `409` `bound_setting` while content exists, naming the
  field ([RFC 13 §5.1](rfc-13-configuration.md#5.1%20A%20bound%20setting%20refuses%20change));
- a new endpoint or credential is proven before it is written
  ([RFC 13 §5.2](rfc-13-configuration.md#5.2%20Reaching%20the%20same%20content%20another%20way%20is%20not%20a%20change));
- **rotating a credential is an operation**: it writes the new version and waits
  until every node using it reports that version
  ([RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)). The operation reports the nodes still holding the
  old version, and succeeds once every node reports the new one; the old one is
  then deleted, or kept for the retention RFC 13 §7 names for a keytab, a
  machine password or the signing key, and deleted when it passes;
- a remote store is deleted only when no namespace names it; a namespace only
  when no share names it and RFC 9 §7.6's drain gate passes — `DeleteNamespace`
  runs the gate in its own transaction, refusing `409 namespace_in_use`, naming
  what still holds it, when the gate does not pass; an existing `NS‖ns‖drain`
  is left unchanged and the call succeeds — after which GC drains it — collecting
  a held namespace, forgetting pending, foreign or copy, unread waiting on `Claim` ([RFC 9 §7.6](rfc-9-gc.md#7.6%20A%20namespace%20no%20share%20names%20is%20drained)) — and the
  namespace's status shows the drain. Its namespace-scope settings stay while it
  drains and are removed in the drain's last transaction. A pre-claim v1.0-rc namespace — one
  with no `NS‖ns‖claim` record — is not upgraded: the node refuses start before
  step 3 writes the node record (§2.2), naming v1.0-rc→v1.0 upgrades unsupported,
  rather than attaching its shares or draining it. Every v1.0 namespace has its
  `NS‖ns‖claim` record from creation, written unclaimed with it if absent and
  kept until the namespace's records are deleted
  ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer), [RFC 27 §2.1](rfc-27-namespace-migration.md#2.1%20One%20installation%20per%20namespace%2C%20proven%20by%20a%20claim));
  a namespace whose first claim failed keeps it and is not refused, and a
  draining one resumes its drain or `Forget` ([RFC 9 §7.6](rfc-9-gc.md#7.6%20A%20namespace%20no%20share%20names%20is%20drained)). A moved-away
  namespace's `released` record ([RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step) step 9) is excluded from this test:
  it is not a v1.0-rc namespace and never refuses start. Deleting a namespace while a
  `namespace.first-claim` operation for it runs is refused `409 operation_running`;
  a first-claim operation whose namespace has been deleted or carries a drain mark
  fails without creating records.

**Accepting a copy is an action on a namespace**, `POST /namespaces/{id}:accept-copy`,
and the CLI's `namespace accept-copy`: the operator's statement that this
installation, a copy, holds the namespace from now on
([RFC 27 §2.1](rfc-27-namespace-migration.md#2.1%20One%20installation%20per%20namespace%2C%20proven%20by%20a%20claim)). It is an operation (§4.6) the operation runner drives
through GC's `AcceptCopy` ([RFC 9 §2.5](rfc-9-gc.md#2.5%20Composition%20and%20lifecycle)), refused `409` `not_a_copy` unless the
namespace's claim answers copy. Its settle writes the namespace's nonce record,
so every node runs the namespace's `Claim` again (§2.2 step 5).

GC's two index rebuilds are actions on a namespace,
`POST /namespaces/{id}:rebuild-index` and
`POST /shares/{id}:rebuild-reverse-index`, each taking `check=true` for the
mode that writes nothing; each is an operation whose result lists the
mismatches found ([RFC 9 §7.4](rfc-9-gc.md#7.4%20The%20index%20can%20be%20dropped%20and%20rebuilt)). The reverse-index rebuild sets GC's hold
before it starts, as RFC 9 requires; the API only starts it.

**Acknowledging an unreadable journal range**,
`POST /nodes/{id}:acknowledge-unreadable` naming the journal by its device and
a list of ranges on it, each a segment and a byte range, or `format`
([RFC 8 §2.5](rfc-8-engine.md#2.5%20Start%20in%20order%2C%20stop%20in%20reverse%2C%20and%20join%20before%20closing)), and the CLI's
`node acknowledge-unreadable`: the operator's statement that the ranges will
never read, so their unread records become losses and their segments are
retired ([RFC 28 §3.3](rfc-28-journal-format.md#An%20operator%20acknowledges%20a%20range%20that%20never%20reads)). It is an operation, answered
`202`, run by the engine of the node holding the device, and its target is
the journal: two journals' acknowledgements run at once. A request for a
journal whose acknowledgement is running is not refused `operation_running`:
it adds its ranges to that operation and answers `202` with its ID, so a range
found while one runs never waits on it, the operation running until the end
condition of [RFC 28 §3.3](rfc-28-journal-format.md#An%20operator%20acknowledges%20a%20range%20that%20never%20reads): its journal's shares attached with their loss
sequences raised, no drop pending, and every segment it names unlinked. `check=true` is not an
operation: it writes nothing, answers `200` with what the ranges affect — the
held extents and their files, the files made unread, and for a part nothing
names its segment and range, and the files whose held extents the drop of
RFC 28 §3.3 takes, with those extents, and any segment it touches that holds
another unread range — and never blocks one. A range that
reads again before the operation reaches it is dropped from the operation
with nothing of it dropped, and the result says so.

The CLI's `node acknowledge-unreadable` **previews before it drops**: it
first calls the route with `check=true` and prints what will lose data —
each file and its held extents, the files made unread, and each part nothing
names with its segment and range — then asks the operator to type a
confirmation before it sends the request that drops. `--yes` skips the
prompt, for scripts. Without `--yes` and with no terminal on its input it
refuses, prints why, and sends nothing that drops, so a script never drops on
an answer nobody gave.

> decision: the preview and the confirmation guard only the CLI. The
> route's request is the same with or without them, and a direct caller of
> the API is not guarded: it runs `check=true` itself or drops unseen, as
> an `admin` may. Overturned when a second client of the route is built,
> a UI or an automation: it previews too, or the route takes the
> confirmation itself.

The preview is a forecast, not the drop. For a part nothing names it can name
the segment and range but not every file step 2 of RFC 28 §3.3 drops there:
step 2 judges each held extent against metadata only when the drop runs. A
range added to the running operation, or a write between the two calls, also
changes what drops. So the drop can take more than the preview showed, and
the operation's result, not the preview, is the record.

**The operation's result and its audit record list every file that lost
data**: each file the acknowledgement dropped an extent of, by either step of
RFC 28 §3.3, with its extents, and each part nothing names with its segment
and range. The journal answers only that a part was unnamed; the engine
supplies its segment and range, from the ranges it acknowledged. The engine
builds the list: it persists each answer of the journal before it retries,
one returned with an error included, for the losses it lists stay; it merges
the answers by file, joining touching and overlapping ranges, step 2's drops included,
so bytes two answers list count once, as lost where one answer lists them
lost and the other repairable; and it records the list with
each range's done mark (RFC 28 §3.3), exact totals and the files with their
extents up to §6's 64 KiB cut, below the smallest metadata backend's value
limit ([RFC 16 §5](rfc-16-metadata-store.md#5.%20Decisions%20and%20evidence)), marking itself
cut when it stops short. The list it builds in memory is bounded at 10,000
files, each with at most 64 extents; past either bound a file keeps its count
of extents in place of them. Each file's extents come in two lists with
their own totals: lost, which no remote store holds, and repairable, which
were offloaded and the next read fetches again. An extent covers the dropped
content's bytes: a write over part of it after the drop is no loss and still
serves. The totals are exact over what the journal listed while each file
stays within 64 extents: past that bound a file keeps only its count, which a
later answer cannot merge by range, so bytes two answers list may count twice
there. An extent whose
loss record placed but answered an error is listed by no answer, so it is
missing from them, and its loss record names it. The operation's `Result`
(§4.6), kept in the operation record for the operation's 7 days, holds the
exact totals, files and extents, and lists the files with their extents only
up to §6's 64 KiB cut, marking itself cut when it stops short. The audit
record of the operation's ended transition (§6) carries the totals and the
list in two fields of its `change`, the list cut by §6's per-field
convention, so the totals outlive the operation record. The node log records
every file at Info as each answer of the journal arrives, one line per
file naming its file ID and at most 64 of its extents, then its count past
them, never a path: beside the loss records on disk, it is the only list of
every file. A crash between
a drop and the persist of its answer
loses those files from the list: the result then marks it incomplete for
each range not done when the run stopped, and the loss records of reason
*acknowledged*, which the journal reports per file ([RFC 1 §3.8](rfc-1-journal.md#3.8%20Loss%20events)), are the
trace while they stand, until repack drops them.

### 3.4 Adapters

An adapter is configured by its own record, at installation scope per adapter
([RFC 13 §3](rfc-13-configuration.md#3.%20Scopes)): every key is
`adapters.<protocol>.<field>`, the common timeouts included, so each adapter
carries its own copy, its port included: `adapters.<protocol>.port`, with a
node override where one host must bind elsewhere, a node-scoped `Setting`
written through the setting resource (§3.1)
([RFC 20 §3.6](rfc-20-adapters.md#3.6%20Changing%20settings%20while%20serving)). Its listen addresses are bootstrap
facts of each host ([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap)), not records. The resource is
`/adapters/{protocol}`, with `enabled` and the protocol's settings, and
`GET /adapters` lists every protocol's:

- **enable** moves the adapter from configured to serving on every node
  whose effective record enables it; a setting the adapter cannot apply fails
  at configured ([RFC 20 §3.1](rfc-20-adapters.md#3.1%20The%20adapter%27s%20states)) and is reported refused by that node;
- **disable** drains and stops it, within the drain deadline;
- a **live** setting reaches new connections; a **restart-class** one builds a
  new adapter through its factory on each node, and only once `New` has
  accepted the settings drains and stops the old one and starts the new; one
  adapter at a time on a node, so a change to SMB never drops an NFS client.
  If the new one fails to start, the last settings that served are built and
  started again and the record is reported refused (§2.3).

The status of an adapter shows, per node, its state and the generation it runs,
and, while it serves, the TCP port its protocol's listener bound, written once
it starts serving:
the port a client dials, which `adapters.<protocol>.port` does not tell when it
is 0 and the system picks one, or after a restart binds anew. An adapter that is
not serving names no port.
A namespace move's release of an address is not an adapter edit: it is RFC 27's
reconfigure, which the node applies as RFC 20 §3.1 describes.

### 3.5 Users, groups, grants and netgroups

These are RFC 16's records with RFC 18's meaning; the API validates and writes
them and decides nothing about identity:

- **create** a user or group with `POST /users` or `POST /groups` and an
  idempotency key (§4.5); **edit** one with `PUT`/`PATCH` and `If-Match`. A
  protocol spelling — uid, gid, SID, Kerberos name — is checked unique in its
  scheme and never defaulted ([RFC 18 §2.3](rfc-18-identity.md#2.3%20IDs%20are%20never%20defaulted%20and%20never%20reused)). Under the
  `sssd` ID source, a write moving a local principal's uid or gid into the
  formula's span, or a directory principal's to a number that is neither its
  formula ID nor inside `identity.id_range`, is refused `ErrInvalid`, and one
  keeping a number the principal already holds is accepted ([RFC 18 §4.7](rfc-18-identity.md#4.7%20ID%20sources%20and%20algorithmic%20ID%20mapping)). Writing a user's Kerberos
  name stores beside it the directory user SID the link is made for, asked of
  the directory in the write: one that cannot answer refuses the write
  `ErrUnavailable`, one that holds no such entry refuses it naming the name,
  and a name in another realm stores none ([RFC 18 §4.2](rfc-18-identity.md#4.2%20Kerberos%20names), as the RFC 18
  plan amends it). A name a machine holds moves to a user only for a caller
  with the installation right, an `admin`; any other caller is refused `409`
  on `spec.kerberos`. The move marks the machine deleted in the same write and
  starts its `user.delete`, so that write answers `202` with the operation's
  `Location` (§4.6) and its audit outcome names the operation. A file user
  created without a uid, gid or SID gets one allocated in the create's transaction; an account
  created with a role and no spelling at all is API-only and gets none, so it
  signs in over no file protocol ([RFC 18 §8](rfc-18-identity.md#8.%20Management-API%20users));
- **remap** the principals' uids and gids with `POST /installation:remap-ids`,
  taking the installation right, an `admin`'s. It is an operation,
  `installation.remap-ids`, whose runner reads `identity.id_source` once at its
  start and rewrites each directory principal, named or not, walking every
  user and group record (`ControlPlane.UserRecords` and `GroupRecords`,
  [RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)),
  whose stored uid or gid differs
  from the number that source gives it
  ([RFC 18 §4.7](rfc-18-identity.md#4.7%20ID%20sources%20and%20algorithmic%20ID%20mapping)),
  where it gives one, allocating none, one principal per transaction,
  re-reading the record and the number's holder in it. Under `attributes` it
  reads each principal's entry fresh from the directory: an unreachable
  directory fails the operation, and a rerun skips the principals already at
  their number, since it keeps no cursor across runs; an entry no longer there
  is reported skipped and keeps its number. A number another
  principal holds is left and reported held, and two principals each needing
  the other's are reported as a swap to make by hand. Its result lists each
  principal rewritten, with its old and new number, and each left: the
  counts of each, then the principals in order, cut where the result passes
  the 64 KiB a change holds (§6), each rewrite's own audit record keeping the
  whole list. While it
  runs, a put or a delete of `identity.id_source` or of the directory record is refused
  `409` `operation_running`, naming it, as a write of `identity.ntlm` is during
  a deletion (§4.1), so neither the source it applies nor the domain whose
  SIDs it maps can change under it. With `check=true` it is an operation of
  the same kind that writes nothing and refuses no write, since under
  `attributes` it reads every entry from the directory; its result is a
  report of the same form, judged against the numbers as they stand where
  the run judges each principal against the numbers its earlier rewrites
  left, so the run can move a principal the check showed held and hold one
  the check showed moved; plus, under `sssd`, every principal whose stored number names
  no one ([RFC 18 §4.7](rfc-18-identity.md#4.7%20ID%20sources%20and%20algorithmic%20ID%20mapping)),
  and the ETag of the `identity.id_source` it read. Its report is cut at the
  same 64 KiB and writes no audit record, so it takes `after`, a principal
  as `kind:id`, and lists from the principal after it: a cut report names
  its last principal, and a dry run from there reads on, which is how the
  whole list is read. The kind is in it because users and groups are two
  walks, and the ID of a record deleted since the cut cannot say which walk
  to resume. The run takes that ETag in `If-Match`, is refused `428`
  without it, and is refused `412` when `identity.id_source` has changed
  since, so it applies the settings its dry run showed. A check and a run
  share the installation as their target, so each is refused `409`
  `operation_running` while the other runs. The audit holds one record for
  the operation and one per rewrite, in the rewrite's own transaction, naming
  the principal and both numbers (§6);

  > decision: one audit record per rewrite rather than one summary. A summary
  > of 10^5 rewrites passes the 64 KiB a record's change holds and would be
  > cut to `{"": "cut"}` at about a thousand, losing which uid each principal
  > had; a record per rewrite keeps "who changed alice's uid" answerable by
  > target, as every other change of a principal is, and commits with the
  > change it records. The cost is 10^5 records once, inside the audit's
  > retention batches. Overturned if remaps of that size prove routine.
- **link** an OpenID Connect subject to a user by writing its `oidc` spelling,
  the (issuer, subject) pair, and **unlink** it by removing it, under the same
  account rules (§5.2): checked unique, allocating nothing, giving no file
  access ([RFC 18 §8.2](rfc-18-identity.md#8.2%20OpenID%20Connect%20sign-in)),
  and audited as a change of the user (§6);
- **a password is write-only**. It is set by `POST /users/{id}:set-password`,
  its hashes derived by identity's `NewHashes`
  ([RFC 18 §8.1](rfc-18-identity.md#8.1%20The%20API%27s%20sign-in%20interface)) and sealed as RFC 13 §7
  requires, and never returned. It is refused for a directory principal, which
  signs in only through the directory's own paths
  ([RFC 18 §5.5](rfc-18-identity.md#5.5%20A%20directory%20without%20Active%20Directory%20or%20Kerberos)):
  a second password for one principal drifts from the first;
- **an e-mail address** is an optional field, `email`, of a user: never
  required, never defaulted, and naming no principal to any file check
  ([RFC 18 §2.2](rfc-18-identity.md#2.2%20Spellings)). The API refuses a value
  that is not a syntactically valid address with `ErrInvalid`, stores it as
  given, and refuses to set it on a directory principal, whose address the
  directory supplies. It is returned only to `operator`, `admin` and the user
  itself; a `viewer` reading another user gets the record without it. There is
  no filter or lookup by it;
- **delete** a user or group is an operation: RFC 16's `DeleteUser` and
  `DeleteGroup` mark the record in their first transaction and drop grants,
  memberships and quotas in batches ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)); the `202` comes after
  the mark, from which the principal is admitted nowhere;
- **disable** is a field of the user; it takes effect on every protocol within a
  second ([RFC 18 §7.2](rfc-18-identity.md#7.2%20Local%20changes%20take%20effect%20within%20a%20second)) and on the API at the next call (§5.3);
- **grants** are `PUT /shares/{id}/grants/{principal}` with an access level —
  `If-None-Match: *` for a principal with no grant, `If-Match` to change one
  (§4.4) — `none` included: a `none` grant is stored and blocks the principal, distinct
  from no grant ([RFC 18 §6.4](rfc-18-identity.md#6.4%20Share%20access%20from%20the%20grants)).
  `DELETE /shares/{id}/grants/{principal}` removes the grant, through RFC 16's
  `DeleteGrant`, so the principal falls through to its groups' grants. A grant
  naming a machine principal is refused with `ErrInvalid` (§5.1). A grant
  takes the principal's ID only. To grant a directory principal by name or
  SID, the client first runs `resolve-principal`, an operation whose runner
  asks identity's `Find` and mints the principal in its own transaction
  ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)'s `Minter`); its result is the ID the grant's `PUT` names,
  so neither write depends on a running component (§4.3). Netgroups are put and deleted whole; a client rule naming a
  deleted one fails closed (RFC 16);
- **the domain join** is an operation the runner drives through identity:
  `join-domain` creates the computer account, or, offline, takes one an
  administrator created with its password, which the call writes as a new
  version of the machine password's `Secret`, marked `HandedOver` (RFC 16 §2.3,
  as the RFC 18 plan amends it), in a write of its own (§4.3),
  audited as a `set` of that reference, committed before the operation's, so
  no record holds more than the reference. A join of a joined installation
  that does not take it over is refused `409` `joined`, the offline one at its
  hand-over write, before it writes a version; one that also meets a running
  join or rotation is answered `joined`, which a retry cannot clear, rather
  than the retryable `operation_running`. That write is refused `409`
  `operation_running` while a `join-domain`, a `rotate-machine-password` or a
  `leave-domain` runs (§4.6), reading the running operations tracked, so no
  version a running join, rotation or leave did not take becomes current
  under it. A crash between the
  two writes, or a refusal of the second, leaves an audited version no join
  uses; it derives no key and the secure channel never signs in with it ([RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2),
  as the RFC 18 plan amends it), and the next join or rotation supersedes it. The
  operation's write is refused `409` `operation_running` unless the version
  its own hand-over wrote is still the current one, so a join never runs on a
  password another join's hand-over has replaced. Neither join keeps an
  idempotency record (§4.5), so no digest of its body, credential included, is kept. An online join's administrator credential is never put in the
  operation's record: the route picks the operation's ID and hands the
  credential to identity under it before the write that creates the operation,
  so the join's first step never runs ahead of it
  ([RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2), as the RFC 18 plan amends it);
  `rotate-machine-password` seals the machine password's next `Secret` version
  first, then, once every node reports that version applied, sets that password
  at the domain controller, and starts only once every node reports the
  previous one applied, in
  [RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2)'s order
  ([RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)). A rotation is refused
  `409` while a join runs, and a join while a rotation runs, each reading the
  other's running operations tracked in the write that creates its own. `leave-domain` undoes the join, online with an administrator credential held
  as the join's is, disabling the computer account or deleting it when asked,
  or offline with none: refused `409` `not_joined` on an installation not
  joined, and `409` `operation_running` while a join or a rotation runs, and
  each of those, the scheduled rotation included, while it runs
  ([RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2)). `test-directory` checks that every node reaches the
  directory the record names, and reports each node's answer. The join's
  state is the installation record's `Join` ([RFC 16 §2.3](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities), as the RFC 18 plan
  adds it): the computer account's name and the last rotation, which outlive
  the operations that wrote them; the machine password's version is its
  `Secret`'s. The installation reports `machine_password_rotation_failed`
  from it, and each node reports its secure channel's health as
  `machine_account_unhealthy` among its conditions (§2.4);
- **the keytab** is a secret of the installation, `identity.keytab`, set by
  `PUT /api/v1/installation/keytab` and removed by `DELETE` on that path, each
  taking the installation right, an `admin`'s. A keytab that holds no key, or
  any key that is not AES, is refused whole before it is sealed
  ([RFC 18 §3.3](rfc-18-identity.md#3.3%20Kerberos)). So is one holding a key
  for a name the joined computer account holds, in the realm
  `identity.directory.realm` records, or in every realm when none is recorded;
  that check runs again inside the write, so a join between the two is not
  missed. A `PUT` over a keytab already set is refused `409`: until its
  rotation operation (§3.3) is built, a keytab is replaced by a `DELETE`, then
  a `PUT`, and the `DELETE` drops every imported key at once.

[RFC 18 §2.1](rfc-18-identity.md#2.1%20Kinds%20and%20well-known%20principals)'s figure follows a user's create
from this API through the principals generation to its next sign-in, beside
the two paths that do not come through here: a principal identity mints, and an
OpenID Connect subject an operator links.

### 3.6 Provisioned records

A record a provisioning file declares is **managed** ([RFC 13 §2.4](rfc-13-configuration.md#2.4%20Records%20can%20be%20declared%20in%20a%20provisioning%20file)). The
API **MUST** refuse a write to a declared field of a managed record with `409`
`managed`, naming the source, and **MUST** accept the system fields and
create-only changes RFC 13 lists. Each resource's body carries `managed`: the
source name and revision, or absent. The mark is the record's `Managed` field
([RFC 16 §2.3](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities)), which only a provisioning apply writes. A reload is `POST /nodes/{id}:reload-provisioning`.

## 4. The management API

### 4.1 Shape

The API is HTTP with JSON bodies, under one versioned prefix, `/api/v1` (§9).
Every resource has one canonical path, and a resource body has the same four
parts in every resource:

```json
{
  "id": "sh_7Qk2...",
  "generation": 15,
  "spec":   { "name": "builds", "path": "/builds", "namespace": "ns_b4...", "...": "..." },
  "status": { "state": "enabled", "namespaces": ["ns_b4..."], "applied": { "nodes": 3, "of": 3 }, "...": "..." },
  "managed": null
}
```

- **`spec`** is what an operator declares, and the only part a write may
  change.
- **`status`** is what the system records — a share's state and namespaces, a
  location's check outcome, per-node application (§2.4). A write that sets a
  status field is refused, as RFC 13 §2.4 refuses a file that declares a system
  field. A listing page reads the node-status records once and computes
  every row's `applied` from them.
- **A share's namespace is declared once and moved by a re-home.**
  `spec.namespace` names the namespace the share writes to: the one it is
  created in, and after a re-home the one it moved to. It changes only
  through `:rehome`, never through a write of the share.
  `status.namespaces` lists every namespace the share holds content in,
  the old one included while a re-home drains it.
- **Paths take IDs, never names.** `/shares/sh_7Qk2…`, not `/shares/builds`. A
  name is found by `GET /shares?name=builds`, which answers a list of zero or
  one.

> decision: IDs only in paths. A path that accepts a name or an ID makes "does
> this exist?" ambiguous — a share named like another's ID — and a rename moves
> the path under a client holding it. The CLI accepts names and resolves them
> with the list filter. Overturned only if a resource ever lacks a stable ID,
> which no record in RFC 16 does.

**Actions** that are not a field change are `POST` on `{resource}:{verb}`, and
this table is all of them:

| Verb | Resource | Role (§5.2) | Operation (§4.6) | Owning RFC |
| --- | --- | --- | --- | --- |
| `quiesce`, `resume` | share | `operator` | no | [RFC 16 §2.3.1](rfc-16-metadata-store.md#2.3.1%20Share%20names%2C%20paths%20and%20state) |
| `rehome` | share | `admin` | yes | [RFC 27 §2.7](rfc-27-namespace-migration.md#2.7%20Moving%20one%20share%20out%20of%20a%20shared%20namespace) |
| `accept-copy` | namespace | `admin` | yes | [RFC 27 §2.1](rfc-27-namespace-migration.md#2.1%20One%20installation%20per%20namespace%2C%20proven%20by%20a%20claim) |
| `rebuild-index` | namespace | `operator` | yes | [RFC 9 §7.4](rfc-9-gc.md#7.4%20The%20index%20can%20be%20dropped%20and%20rebuilt) |
| `rebuild-reverse-index` | share | `operator` | yes | [RFC 9 §7.4](rfc-9-gc.md#7.4%20The%20index%20can%20be%20dropped%20and%20rebuilt) |
| `raise-format` | installation | `admin` | no | [RFC 13 §5.5](rfc-13-configuration.md#5.5%20A%20node%20joins%20only%20where%20its%20versions%20overlap) |
| `rotate-signing-key` | installation | `admin` | yes | §5.3 |
| `rotate-data-key` | namespace | `admin` | yes | [RFC 5 Appendix B.3](rfc-5-transforms.md#B.3%20Rotation) |
| `rotate-master-key` | remote store | `admin` | yes | [RFC 5 Appendix B.3](rfc-5-transforms.md#B.3%20Rotation) |
| `verify-escrow` | remote store | `admin` | no | [RFC 5 Appendix B.2](rfc-5-transforms.md#B.2%20Keys) |
| `reload-provisioning` | node | `admin` | yes | [RFC 13 §2.4](rfc-13-configuration.md#2.4%20Records%20can%20be%20declared%20in%20a%20provisioning%20file) |
| `set-password` | user | `operator`; `admin` for an account with a role | no | §3.5, [RFC 18 §8](rfc-18-identity.md#8.%20Management-API%20users) |
| `drain` | node | `operator` | yes | [RFC 30 §5.2](rfc-30-kubernetes.md#5.2%20Scale-down%20is%20a%20drain) |
| `decommission` | node | `admin` | no | [RFC 13 §5.5](rfc-13-configuration.md#5.5%20A%20node%20joins%20only%20where%20its%20versions%20overlap), [RFC 15 §4.4](rfc-15-topology.md#4.4%20Node%20channels) |
| `acknowledge-unreadable` | node | `admin` | yes | [RFC 28 §3.3](rfc-28-journal-format.md#An%20operator%20acknowledges%20a%20range%20that%20never%20reads) |
| `declare-lost` | backup location | `admin` | yes | [RFC 13 §2.5](rfc-13-configuration.md#2.5%20A%20backup%20location%20is%20its%20own%20record), [RFC 26 §4.1](rfc-26-catalog-backups.md#4.1%20Interfaces) |
| `resolve-principal` | installation | `operator` | yes | §3.5, [RFC 18 §4.6](rfc-18-identity.md#4.6%20Names) |
| `test-directory` | installation | `admin` | yes | §3.5, [RFC 18 §5.1](rfc-18-identity.md#5.1%20What%20a%20directory%20provides) |
| `join-domain` | installation | `admin` | yes | §3.5, [RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2) |
| `rotate-machine-password` | installation | `admin` | yes | §3.5, [RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2) |
| `leave-domain` | installation | `admin` | yes | §3.5, [RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2) |
| `remap-ids` | installation | `admin` | yes | §3.5, [RFC 18 §4.7](rfc-18-identity.md#4.7%20ID%20sources%20and%20algorithmic%20ID%20mapping) |
| `cancel` | operation | the role that may start its kind | no | §4.6 |

`decommission` marks the node record decommissioned, never deleting it, and
raises the settings generation in the same transaction, which is how a
revocation reaches the node's open channels
([RFC 15 §4.4](rfc-15-topology.md#4.4%20Node%20channels)).

An operation's `Kind` is an `OpKind`, a closed set read from this table and
§4.6's list: one value per action above that is an operation, one per
create or delete §4.6 makes one, and `identity.nt-hash-delete`, the deletion
of every stored NT hash that setting `identity.ntlm` off starts, in that
setting's write ([RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2)). The rule
for turning NTLM back on is this one, and RFC 18 §3.5 points here:

- **The state is kept on the installation record,** not read from the
  operations, which the sweep deletes 7 days after they end (§4.6):
  `Installation.NTLMOff` ([RFC 16 §2.3](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities)) holds `Off`, the settings
  generation of the last write turning `identity.ntlm` off, and `Deleted`,
  the `identity.nt-hash-delete` that has completed since that write, zero
  while none has. A write turning it off from on sets `Off` and clears
  `Deleted`, and one setting it off while it is already off changes neither;
  the deletion's last step sets `Deleted` in the transaction that ends it.
  Nothing else writes either.
- **Turning it on** — a put of on, or the delete of the installation's
  `identity.ntlm` record, which makes the default, on, effective — is refused
  `409` `operation_running` while `Off` is set and `Deleted` is zero, naming
  the deletion while one runs. After a failed one, with none running, it
  names no operation, and the failed deletion is found in the operation list.
  It is retried once one has completed. With `Deleted` set, it is accepted
  however long ago the deletion ended.
- **Turning it off** starts a deletion unless one runs. A write setting it
  off while it is already off starts one only when `Deleted` is zero and none
  runs, which is how an administrator finishes a failed one (RFC 18 §3.5, as
  the RFC 18 plan amends it); with one running it starts none, so §4.6's one
  per target and kind holds. A deletion has no cancel.
- The settings route enforces all three, reading `NTLMOff` and the running
  index tracked in the write's own transaction, since a section's validator
  reads no operation. A provisioning apply ([RFC 13 §2.4](rfc-13-configuration.md#2.4%20Records%20can%20be%20declared%20in%20a%20provisioning%20file))
  writes `identity.ntlm` through the same check, as the API would. Only an
  admin writes `identity.ntlm`: the write takes the installation right, as
  the keytab's writes do, not the operator's right over settings, since it
  decides whether NTLM sign-in is accepted at all and turning it off starts
  the irreversible deletion of every NT hash, so an operator's write is
  refused `403`. A write that starts a deletion answers as a call that starts
  an operation does (§4.6), `202` with the operation's `Location`, and the
  operation's target is the installation; one that starts none answers as a
  setting's write does.

Since `OpKind` is closed, `api_operations{kind}` is a closed set
([RFC 25 §2.4](rfc-25-observability.md#2.4%20Labels)), and `operation_running`
keys on the same value.

**The API publishes an OpenAPI 3.1 document**, generated from its route table
and its wire types, never the reverse, so it cannot drift from what the API
serves:

- **Operation IDs** are the path's fixed segments below the prefix, then the
  action, joined by `_`, each `-` made `_`. The action is the `:verb`; else
  `list` for a `GET` that serves a listing and `get` for any other `GET`, so a
  share's quota is `shares_quota_get` and its grants `shares_grants_list`;
  `create` for a `POST` on a collection; or the method. Version discovery is
  `version_get`. An ID changes only when its call's method, path or verb does.
- **`x-dittofs-role`** is the least §5.2 role holding the call's right, `none`
  for a public call.
- **`x-dittofs-starts`** is the operation kind (§4.6) a write starts, answered
  `202` with its `Location`.
- **`x-dittofs-waits-applied`** marks a write whose answer waits at most one
  second for the answering node to apply it (§2.3).
- **`x-dittofs-role-by-kind`** marks a call whose right is the one that starts
  the named operation's kind (§4.6), not `x-dittofs-role`'s.
- **A request body requires no field and refuses an unknown one** (§4.3): a
  missing field takes its default, and the call refuses with `400` when it
  needs one. A `PATCH` body is a merge patch that may set any value to `null`,
  and request and response bodies are described apart.
- **Every operation takes a bearer token** (§5.3), but version discovery
  (§9), which takes none. The health probes (§2.5) are served beside the API
  and left out of the document.

### 4.2 Reads and listings

- **A read is consistent.** A `GET` reads the metadata store, not a node's
  cache, so a write acknowledged by any node is visible to a read on any node,
  except the node-local reads, which name their node: a node's open connections
  (below) and the event streams (§6).
- **A listing pages by cursor.** `?limit=` (default 100, at most 1,000) and
  `?after=`, an opaque cursor the previous page returned; the page ends with
  `next` when more follow. A cursor resumes from a key, never an offset, so a
  listing of 10⁵ users that sees inserts behind it neither skips nor repeats
  what was there when it started ([RFC 16 §3.1](rfc-16-metadata-store.md#3.1%20Lookups%20by%20ID%2C%20listings%2C%20and%20who%20may%20use%20them)). A listing is not a
  snapshot: a record changed during it appears at its value when its page was
  read.
- **Filters are on indexed fields only** — name, a share's namespace, an
  operation's state, a time range of audit records. A filter that would scan is
  not offered.
- **Secrets are never read.** A secret-bearing field reads as its reference and
  version, never its value ([RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)).
- **A node's open connections are a node-local read.**
  `GET /nodes/{id}/connections` answers what each adapter's `Connections()`
  lists now — protocol, remote address, session, since
  ([RFC 20 §3.4](rfc-20-adapters.md#3.4%20Interface)) — from that node, not
  from the store, for `viewer`. It is read-only and writes no client or
  principal record. Its cursor is the last connection's `since`, then
  `remote`, then `protocol`, the order its pages are sorted in, so
  connections accepted in the same instant are each read once.
  **(single node)** An `{id}` other than the answering node's answers
  `404 not_found`, before any adapter is read.

### 4.3 Writes

| Method | Meaning | Precondition |
| --- | --- | --- |
| `POST /collection` | create | `Idempotency-Key`, except §4.5's credential calls |
| `PUT /resource` | replace the whole `spec` | `If-Match`; `If-None-Match: *` to create a resource whose path the client names |
| `PATCH /resource` | merge patch of `spec` (RFC 7396): a field present is set, `null` resets it to its default | `If-Match` |
| `DELETE /resource` | delete, or start the deletion | `If-Match` and `Idempotency-Key` |
| `POST /resource:verb` | an action | `Idempotency-Key`, except §4.5's credential calls; and `If-Match` when the action changes the resource's `spec` |

**One request is one transaction.** A write validates with the components'
validators ([RFC 13 §6](rfc-13-configuration.md#6.%20Validation)), then commits its records, the generation they
raise, its audit record (§6) and its idempotency record (§4.5) in one
transaction, or none of them. The one transaction is `ControlPlane.Write`'s
([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)): the handler's writes run in it, and
`Write` adds the audit and idempotency records before it commits. A write that starts long work commits its first
step that way and returns an operation (§4.6). A write **MUST NOT** answer
success before its transaction commits, and its transaction **MUST NOT** call a
running component.

**What a running component must answer comes before the transaction.** A write
that needs one — the directory's SID for a Kerberos name (§3.5), the proof of a
new endpoint or credential (§3.3), the sealing of a secret (§3.5, RFC 13 §7),
and later an OpenID Connect issuer's keys (§5.5) — runs that step first, outside
the store's transaction, and hands its result to the transaction as an input.
The transaction then checks and commits it with the rest, so a store conflict
retries only the transaction, never the call. A step that fails refuses the
write before anything is written, with the component's error (`ErrUnavailable`
for one that cannot answer).

> decision: the component's answer is an input, not a call from inside the
> transaction. Inside, a conflict retry would repeat a directory query or a
> credential probe for every attempt, and the transaction would hold its reads
> open across a network round trip. The cost is that the answer can be stale by
> the time the transaction commits; each such step names what it re-checks in
> the transaction (the record it read). Revisit if a step's answer must be
> fresher than one request.

**Validators are pure and handed in.** Each component exports, from its
settings package, one function per record kind it reads. The function takes the
value and the current values of the settings a cross-setting rule relates it
to, read tracked in the write's transaction
([RFC 13 §6](rfc-13-configuration.md#6.%20Validation)). The store state
beyond settings a validator reads, through the `ControlPlaneTx` as tracked
reads, is the uid and gid counters and the `uid` and `gid` index rows over
the part of the range a write gives up, for identity's refusal of an
`identity.id_range` no further ID could be drawn from or that would leave a
directory principal's number outside it
([RFC 18 §2.6](rfc-18-identity.md#2.6%20Components%2C%20wiring%20and%20lifecycle)),
and whether an `installation.remap-ids` that is not a check runs, for the
`409` on a put or a delete of `identity.id_source` or of the directory record
([RFC 13 §6](rfc-13-configuration.md#6.%20Validation)).
It imports nothing that runs. The root hands the API a table of them, keyed by setting prefix, so the
API imports no component. A prefix with no validator is refused `400`.

**Unknown fields are refused**, in requests as in records
([RFC 13 §6](rfc-13-configuration.md#6.%20Validation)): `400`, naming the field.

**API calls are bounded apart from client traffic.** They draw on none of the
data path's pools ([RFC 24](rfc-24-resources.md)). A node runs at most 64 API
calls at once, a fixed value, and answers the next `503` with `Retry-After`, so
a script in a loop cannot take memory or store transactions from file clients.
A long poll (`?wait=`) holds no call slot while it waits: it is parked, and a
node parks at most a fixed number of them (proposed: 256, settled by the
parked count the conformance harness reaches with every CLI of a deployment
running `--wait`), the next answered `503`. A call the node has not answered
within a fixed time (8 s), most often on a metadata store that does not answer,
is answered `503` with `Retry-After`, though a write it carried may still
commit; a parked poll's wait is outside that time. The three bounds are fixed
values
[RFC 13 Appendix B](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings)
lists.

> ponytail: one node-wide bound of 64, no per-account share. One script can
> hold every slot. Give each account a fair share of the 64 when an operator is
> refused `503` while another account's script runs.

### 4.4 Concurrency: the entity tag is what the write expects

Every resource read returns an `ETag` that is the value RFC 16's write of that
record takes as `expect`
([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)): its
generation ([RFC 13 §2.3](rfc-13-configuration.md#2.3%20A%20record%20is%20versioned)), its version (a grant, an export policy, a
netgroup, a quota). A client compares it only for
equality. A resource built from
several records — a share's info, its state and its namespaces are three
([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)) — takes its tag from the one its `spec` writes; the others
change through actions that name their expected value, as quiesce names the
state it expects.

- **Every `PUT`, `PATCH` and `DELETE` MUST carry `If-Match`.** One without is
  refused `428`. One whose tag is not the current one is refused `412`, code
  `generation_mismatch` (RFC 16's `ErrGenerationMismatch`), with the current
  tag in the body.
- **A resource with no record is created by `POST` on its collection**, or —
  where the client names its path, as a grant, a setting at a scope, a
  netgroup or a quota — by `PUT` with `If-None-Match: *` in place of
  `If-Match`. That `PUT` is refused `412` `generation_mismatch` if a record
  exists, with its tag in the body; so a retried create that had
  committed gets `412`, and the client reads what is there. An absent resource
  has no tag, so `If-Match` on it is `412`.
- **The check is in the transaction.** The write reads the record with conflict
  tracking and compares its tag there ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)), so two writes
  with the same tag on two nodes cannot both commit: one commits and the other
  conflicts, retries, reads the new tag and is refused `412`.
- **A background writer is not overwritten.** The parts of a resource that a
  component changes — a share's state during a cut or removal, its namespaces
  during a re-home — are never written through a `spec`: they are `status`,
  and the one `spec.namespace` changes only through `:rehome` (§4.1), so a
  stale `PUT` cannot revert them.

> decision: `If-Match` is required, not optional. Optional, every script omits
> it, and the lost update of the Start-here example is the default behaviour.
> The CLI reads before it writes, so the cost falls on nobody who uses it.
> Revisit if a client class appears that cannot read first, and give it a named
> unconditional action, not a missing header.

### 4.5 Idempotency

Every `POST` and every `DELETE` **MUST** carry an `Idempotency-Key`, a client
value unique per intended action and at most 255 bytes, except the credential
calls below; one without is refused `428`, and a longer one `400`. The server
keeps, per (account, key), the digest of the request — method, path with its
query, body — and the answer it gave, written in the request's own transaction.
The digest is keyed, never a plain hash: an HMAC-SHA256 under a key derived
from the installation's signing key, so a body that carries a secret before
the server seals it leaves nothing in the store a dump could test guesses
against, and every node computes the same digest:

- a request whose key is recorded with the **same** digest gets the recorded
  answer, status and body included, and changes nothing — `202` and the same
  operation ID for long work;
- the same key with a **different** digest is refused `422`
  `idempotency_mismatch`;
- a request refused — validation, a precondition — records nothing, so a
  corrected retry with the same key is a new request; the key is checked
  before validation and preconditions run in the same transaction
  ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)'s `Write`), so a recorded key with a different digest
  answers `422` even when the request would also fail them; a body that does
  not decode, an unknown field included, is refused before the key is read;
- records are kept 24 h, then deleted;
- an answer whose record would pass 64 KiB, below the smallest metadata
  backend's value limit, is kept without its body and marked cut; a replay of
  it answers the recorded status and headers, `ETag` and `Location`
  included, with no body, so the client reads the resource back rather than
  taking the retry as refused;
- the digest is keyed by the signing key's current version, so a retry first
  answered before a rotation computes another digest and is refused `422`,
  never applied twice; a client that must replay across a rotation is the
  evidence for keeping each version for a record's life.

**A call that carries or issues a credential keeps no idempotency record.**
Sign-in, refresh, `POST /auth/password`, `:set-password`, API-token creation,
`join-domain` and `leave-domain`, each online or offline, **MUST NOT** carry an `Idempotency-Key` — one is refused `400` — and the server
records neither their digest nor their answer, so no token, password or digest
of one is kept anywhere but §5.3's hashes. **Sign-out** carries no
`Idempotency-Key` either, refused `400` the same way, for another reason: an
idempotency record is keyed by the account, so a key one session's sign-out
used would answer another session's sign-out from the first one's record and
leave that session live; a retried sign-out that applied is refused `401`,
its session gone. A retry is a new call:

- a retried **sign-in** opens a second session; the first expires unused;
- a retried **refresh** presents the token the lost answer rotated, so §5.3's
  reuse rule revokes the session, and the client signs in again;
- a retried **password change** is refused, since the current password it
  presents is no longer current; the client signs in with the new one;
- a retried **`:set-password`** sets the same password again;
- a retried **API-token creation** creates a second token. The first, never
  shown, is listed under the account and revocable, and expires as §5.3 bounds;
- a retried offline **`join-domain`** is refused `409` `operation_running`
  while the first join runs, at its first write, so it writes no version (§3.5);
  once the first join has ended, a retry of one that joined the installation is
  refused `409` `joined` at the same write unless it takes the installation
  over, and otherwise the retry writes its password as a new version and
  starts a second join. The client finds the first in the operation list;
- a retried online **`join-domain`** hands the credential over again under a
  new operation ID; while the first join runs, its write is refused `409`
  `operation_running` and the hold ends with the request
  ([RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2), as the RFC 18 plan amends it); once it has ended, the
  retry starts a second join;
- a retried **`leave-domain`** is refused `409` `operation_running` while the
  first leave runs, and `409` `not_joined` once the first one's first step has
  committed; an online one's credential is handed over again under a new
  operation ID, and the hold ends with the request
  ([RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2)).

> decision: credential calls are not idempotent, because replaying their answer
> means storing a usable credential for the record's 24 h, which §5.3's
> hash-only rule forbids. A lost answer costs a sign-in or an unused token, not
> a credential at rest. Revisit only if a client class appears that cannot sign
> in again after a lost refresh, and then give refresh a short reuse grace, not a
> stored answer.

A key is scoped to its account, so two operators cannot collide, and the
record holds the answer, not a reference to a resource that may since have
changed. A client **MUST** reuse a key across its own retries of one action and
**MUST NOT** reuse it for a second action.

> ponytail: an idempotency record per mutating call, kept a day. At an
> operator's call rate that is nothing; a script making 10⁶ calls a day keeps
> 10⁶ small records. Shorten the window, or key it per client instance, when
> `api_idempotency_records_written_total` (§11) shows 10⁶ written per day.

### 4.6 Long-running operations

Work that does not finish in one transaction — a share's removal, a user's
deletion, a clone, a restore, a backup, a re-home, a move, a credential
rotation, a signing-key rotation, a data-key or master-key rotation, the NT hashes' deletion, a remap of uids and gids, an index rebuild, a copy's acceptance, a location's loss — is an **operation**. Its call commits the work's
first durable step and answers `202 Accepted` with `Location:
/api/v1/operations/{id}` and the operation's body.

![A long-running operation: the client's DELETE commits the removal's mark, the operation record and the audit record in one transaction and gets 202 with an operation ID; the owning component drives the steps and records each in its own cursor; the operation's progress is read from that cursor; when the driving node crashes, the work resumes from the cursor where its owner restarts, and a GET on any node keeps reporting it](img/rfc23-operation.svg)

```go
// Operation is the API's record of one piece of long work. It is a view onto
// the owning component's own durable state, plus what the API adds: who asked,
// when, and the answer.
type Operation struct {
	ID       OperationID
	Kind     OpKind     // closed set (§4.1): "share.delete", "user.delete", "share.rehome", "namespace.rebuild-index", "namespace.accept-copy", "installation.remap-ids", ...
	Target   ResourceRef
	Account  Principal  // who started it; zero for an operation no call started, read as the schedule
	State    OpState    // pending, running, succeeded, failed, cancelling, cancelled
	Progress Progress   // read from the owner's cursor, never estimated by the API
	Started  time.Time  // store time
	Updated  time.Time
	Error    *Problem   // set when failed: the owner's error, as §4.7 carries it
	Result   json.RawMessage // set when succeeded: the new share's ID, the mismatches found, ...; for acknowledge-unreadable also when failed: the files it dropped (§3.3)
}

type Progress struct {
	Phase string // the owner's step: "mark", "snapshots", "files", "namespace", ...
	Done  int64
	Total int64  // -1 when the owner cannot know it in advance
	Unit  string // "files", "bytes", "shards", "nodes"
}
```

- **The owner drives, not the API.** An operation is driven by the component
  its RFC names — a share's removal by the coordinator RFC 16 §2.3.2 names, a
  re-home by RFC 27's — and resumes as that RFC says after a crash or failover.
  The operation record **MUST NOT** choose a driver for such work. Its progress
  is read from the owner's durable cursor, so a restart loses none of it.
- **Work no component drives on its own** — a credential, signing-key, data-key or master-key rotation, GC's index
  rebuilds, a remap of uids and gids, a new namespace's first claim and a copy's acceptance, a provisioning reload — is driven by the operation runner (§2.2) of a
  node, under a claim in the operation record: (node, node epoch,
  expiry), the expiry 30 s ahead and renewed every 10 s, both fixed.
  **(cluster)** A claim that lapses is taken by any node, which resumes from the
  record's last step. Each such kind **MUST** record its steps durably and make
  each idempotent, or it is not an operation.
- **Scheduled work.** An operation no `202` call started, the scheduled
  `rotate-machine-password` that identity's own loop schedules
  ([RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2)), carries the zero `Account`,
  read as "the schedule". The `Write` that creates it carries its audit record,
  whose actor is the schedule (§6), so a rotation nobody asked for is still
  found in the audit.
- **Reading.** `GET /operations/{id}` on any node answers from the store.
  `?wait=30s` returns when the state or phase changes, or after the wait
  (at most 60 s), whichever is first, so a client polls without a loop of its own.
- **Cancel** is `POST /operations/{id}:cancel`, and exists only for a kind whose
  owning RFC defines one — a move's abort before publication
  ([RFC 27 §3.1](rfc-27-namespace-migration.md#3.1%20Interfaces)). Every other kind answers `409` `not_cancellable`: a
  share's removal is one-way, and a re-home has no cancel, only a rate of 0.
- **One per target and kind.** A second request for the same work on the same
  target while one runs is refused `409` `operation_running`, naming it, as
  is a write §4.1 refuses because of an operation of a named kind (`identity.ntlm`
  turned on before an `identity.nt-hash-delete` has completed since the last turn-off, as `Installation.NTLMOff` records it, names the deletion only while one runs; a put or a delete of `identity.id_source` or of the directory record names a running `installation.remap-ids` that is not a check), except an acknowledgement of unreadable ranges, which joins the running one
  ([§3.3](#3.3%20Stores%20and%20namespaces)).
- **Ends.** A finished operation is kept 7 days, then deleted; its audit records
  stay for the audit's own retention (§6).

### 4.7 Errors

An error is an `application/problem+json` body (RFC 9457) with these fields:

| Field | Holds |
| --- | --- |
| `status` | the HTTP status |
| `code` | the component's error value, by its name — `bound_setting`, `stale`, `locked`, `moving` — or one of the API's own (below) |
| `title`, `detail` | text for a person, never parsed |
| `field`, `rule` | for a refused value: the field, and the rule it broke, as RFC 13 §6 requires |
| `names` | the things the refusal names: lagging nodes, the backups holding a location, the source of a managed record |
| `retryable` | whether the same request may succeed later unchanged |
| `request_id` | the request's ID, as the audit record and the logs carry it |

**The code is the component's.** A component's closed error set
([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values), [RFC 12](rfc-12-snapshots.md#3.1%20Interfaces), [RFC 26](rfc-26-catalog-backups.md#4.1%20Interfaces), [RFC 27](rfc-27-namespace-migration.md#3.1%20Interfaces)) reaches the client by
name, and the API adds only its own: `unauthenticated`, `forbidden`,
`generation_mismatch`, `precondition_required`, `idempotency_mismatch`,
`managed`, `operation_running`, `not_cancellable`, `last_admin`, `not_a_copy`,
`joined`, `not_joined`, `namespace_in_use`, `password_change_required`, `throttled`, `starting`, `unavailable`. One component
error is answered by the API's own code instead of its name: a failed sign-in,
RFC 18's `ErrLogonFailure`, is `401` `unauthenticated`, so a refused credential
reads as any other missing or refused token and the body tells no failure
apart. One table maps every
error to a status, as [RFC 20 §4.5](rfc-20-adapters.md#4.5%20One%20error%20table%20per%20protocol) maps every service error to a wire
status, and a test proves it total (§12):

| Status | When |
| --- | --- |
| `400` | a refused value or unknown field (`ErrInvalid`); a spelling no principal holds (`ErrUnknownPrincipal`) |
| `401` | no valid token; a failed sign-in (`ErrLogonFailure`) |
| `403` | the role does not permit the call; a token that may only change its password |
| `404` | no such resource, or one the caller may not know exists |
| `409` | the resource's state refuses it: `ErrStale`, `ErrLocked`, `ErrMoving`, `ErrDelay`, a bound setting, a managed record, an operation running, the last admin, a namespace that is not a copy, a joined installation (`joined`), an installation not joined (`not_joined`), a namespace whose drain gate does not pass (`namespace_in_use`) |
| `412`, `428` | §4.4 and §4.5 |
| `422` | an idempotency key reused with another request |
| `429` | sign-in throttled (§5.3), code `throttled`, so `api_sign_ins_total` counts it as that result |
| `503` | the metadata store unreachable, a commit whose outcome it never answered (`in_doubt`), the node still starting, or its API calls at their bound; with `Retry-After` |

An error the table does not name is answered `500` and counted; any increase is
a bug, as RFC 20 treats an unmapped wire error.

## 5. Authentication and authorization

### 5.1 API accounts are principals with a role

An API account is a `User` record ([RFC 16 §2.3](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities)) with one field this RFC
adds: its **role**. RFC 18 §8's rules bind it:

- **A role grants nothing on files.** No role makes an account `admin`,
  privileged or granted on any share; file access comes only from share grants
  ([RFC 18 §6.4](rfc-18-identity.md#6.4%20Share%20access%20from%20the%20grants)).
- **An account and a file user MAY be one record**, sharing a name and
  password; the API reads its role, file access reads its grants.
- **A machine principal is neither.** It holds no role, and setting a share
  grant that names one is refused with `ErrInvalid`
  ([RFC 18 §2.4](rfc-18-identity.md#2.4%20Principals%20with%20no%20file%20spelling)): a machine that
  needs file access is linked to a user, and signs in as that user.
- **A service account** — the Kubernetes operator, a backup script — is a
  `User` record with a role, no password, and **no protocol spelling**: no uid,
  gid, SID or Kerberos name. It signs in only with an API token (§5.3), and can
  authenticate to no file protocol, because there is nothing it could present.

So RFC 18's question whether the API needs accounts that are not principals is
answered no: a token-only account is a principal with no spellings, and needs no
second store.

### 5.2 Roles

| Right | `viewer` | `operator` | `admin` |
| --- | --- | --- | --- |
| read every resource but accounts, tokens and the audit | ✓ | ✓ | ✓ |
| health detail, operations, node status, a node's open connections | ✓ | ✓ | ✓ |
| shares, grants, export policies, quotas, snapshots, policies, backups, restores | | ✓ | ✓ |
| remote stores, namespaces, adapters, settings, netgroups, and the secrets they name | | ✓ | ✓ |
| users and groups that hold no role | | ✓ | ✓ |
| accounts with a role, roles, service tokens of others | | | ✓ |
| drain a node | | ✓ | ✓ |
| raise a format version, decommission a node, state a location lost or a journal range unreadable, re-home, move, rotate the signing key, rotate a data or master key, verify escrow | | | ✓ |
| read the audit, and the `access`, `admin` and `logon` event streams | | | ✓ |
| read the `quota` event stream | | ✓ | ✓ |
| own password, own tokens, sign out | ✓ | ✓ | ✓ |

- Authorization is checked by the API, per action, against the account's
  current record — never against a role carried in a token (§5.3).
- **An operator cannot raise privilege.** Giving an account a role, or editing
  a user that holds one, is `admin`'s; so an operator cannot make itself admin by
  editing its own record, nor write a setting
  [RFC 13 Appendix B](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings) gives to `admin` alone:
  among them `identity.oidc` and `api.oidc_role_map`, which map an issuer's claim to a role (§5.5),
  `api.password_sign_in`, which could take password sign-in from every admin
  but one (§5.5), `identity.directory`, the whole record, which could point identity at a directory the
  operator runs, and `audit.retention`, `api.session_lifetime` and `api.token_max_lifetime`, so it
  cannot erase the audit it cannot read or outlast a revocation it cannot see. `audit.retention`
  also refuses a value under 90 days, from `admin` too (§6).
- **A secret is written as its owner is.** A write of a `Secret` is authorized
  as a write of the resource that names it — a remote store's credential as the
  store, a backup location's as the location — and no route writes a secret by
  reference alone. An account's password and every hash derived from it ([RFC 18](rfc-18-identity.md#8.%20Management-API%20users)) are written only through
  `:set-password` and `POST /auth/password`, under the account rules here. The
  signing key of §5.3 and the wrapping keys are written by no route; the
  signing key changes only by `POST /installation:rotate-signing-key`.
- **The last admin stays.** Disabling, deleting or demoting the last enabled
  account with role `admin` is refused `409` `last_admin`.
- A caller without the right to read a resource gets `404`, not `403`, for it,
  so an account's existence is not revealed to a `viewer`.

> ponytail: three installation-wide roles, no per-share or per-tenant scoping.
> At 10⁴ shares a tenant's operator can change every tenant's share. Add role
> bindings scoped to a set of shares when a deployment hosts tenants that do not
> trust each other's operators.

### 5.3 Sign-in, tokens and sessions

- **Sign-in** is `POST /api/v1/auth/sign-in` with a name and password. The API
  verifies them by calling identity directly, `APISignIn.Lookup` for the name's
  principal and then `VerifyPassword(p, password)`
  ([RFC 18 §8.1](rfc-18-identity.md#8.1%20The%20API%27s%20sign-in%20interface)), never through `vfs`: the account's password hash is a
  `Secret` sealed under the `storage` wrapping key, which every API node opens
  ([RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)). It returns an
  **access token** and a **refresh token**, and the account's ID, which names it
  in the routes under `/users/{id}` it may call on itself, such as its API
  tokens'. A disabled or deleted account
  ([RFC 18 §3.7](rfc-18-identity.md#3.7%20Disabled%20and%20deleted%20principals)) cannot sign in, and the refusal does not say which.
- **The access token** is a signed JWT (RFC 7519) naming the account's principal,
  the session and an expiry 15 min ahead, a fixed value. It carries no role. On every call the
  API verifies the signature and expiry and then reads the account — through
  `APISignIn.Account`, identity's cache keyed by the principals generation
  ([RFC 18 §7.2](rfc-18-identity.md#7.2%20Local%20changes%20take%20effect%20within%20a%20second)) — and refuses a disabled or deleted account, a
  revoked session, or a token issued before the account's **not-before** time:
  an access token by its issue time, and a refresh or an API token by its
  session's or its own creation time, so a refresh cannot mint a token past it.
  So disabling an account, changing its password or signing it out everywhere
  takes effect on every node within a second, not at token expiry. Changing its
  role raises no not-before: the per-call read of the account applies the new
  role within a second, and the account's sessions and API tokens
  survive it. An issue or creation time is the store time of the write that issued
  the token or created the session, never a node's clock, raised to the
  account's not-before when that is later, since that write read the account
  after any raise it follows; times compare in whole seconds, and a raise sets
  not-before to the whole second after its commit, so a token issued before the
  raise is before it and one issued after is not. A password change, a
  must-change first password included, answers a new session created in its
  own write, whose creation time is the not-before that write sets, so the new
  session is not refused by its own raise; the session that made the change
  refreshes no more.
- **The refresh token** is opaque and random, stored only as its hash in a
  session record with an expiry of `api.session_lifetime` (installation, live;
  proposed: 12 h, a working day of one sign-in). Each use returns a
  new refresh token and invalidates the old one; presenting an invalidated one
  revokes the whole session, which is how a stolen token is found.
- **An API token** for a service account is opaque, random, shown once at
  creation, stored as its hash, and **MUST** have an expiry no later than
  `api.token_max_lifetime` (installation, live; proposed: 365 days). It is presented as a bearer token and checked as an
  access token is, with the token record in place of the session.
- **The signing key is installation-wide**: a `Secret` record sealed under the
  `storage` wrapping key, so every node that serves the API verifies a token
  any other issued. It rotates by `POST /installation:rotate-signing-key`,
  `admin`'s, an operation (§4.6), as RFC 13 §7 rotates a secret: the next key
  signs once every node holds it, and the old one verifies until the last token
  it signed has expired. No secret route writes it (§5.2).
- **Throttling.** Three counts are kept: one per account and source address
  together, one per source address, and one per account across all sources.
  Once 5 attempts have been counted for an account from one source, or 5 from
  one source for any accounts, each further attempt there waits twice as long
  as the last, from 1 s up to 5 min, and one that comes sooner is answered
  `429` with `Retry-After`; the account's own count applies the same wait only
  from 100 failures, so guesses spread over many sources stay bounded
  ([NIST SP 800-63B-4 §3.2.2](https://pages.nist.gov/800-63-4/sp800-63b.html#throttle)).
  A burst against one account from many sources can therefore pass up to 100
  before the account's wait: that is NIST's ceiling, kept rather than lowered,
  because an account-wide wait is also one any source can impose on the
  account's owner, and the per-pair count already keeps the owner's own source
  apart from the attacker's, as smart lockout does.
  The counts are kept in the store, so each bound holds installation-wide, not
  per node. An attempt is counted before its password is checked, in one
  transaction that reads the counts and raises them, so concurrent guesses
  cannot all pass at the same count; the wait is decided on the counts as
  read, so the fifth attempt is checked and the sixth waits; a write that fails
  refuses the attempt. An attempt answered `429` raises no count and commits
  nothing: its transaction only reads, it tried no password, and its password
  is never checked, so a flood of them neither lengthens a wait nor costs a
  commit each. A
  success resets the account's count and its pair's, and takes back its own
  raise of the source's; a failure is audited (§6). An account is keyed by the
  principal its name resolves to (`APISignIn.Lookup`, [RFC 18 §8.1](rfc-18-identity.md#8.1%20The%20API%27s%20sign-in%20interface)), and the
  password checked is that principal's, so the name counted and the name
  checked are one. `Lookup` resolves the name's user part, without its domain
  or realm, folded as [RFC 18 §4.6](rfc-18-identity.md#4.6%20Names) folds names,
  as RFC 18 §3.1's logon throttle keys a name (as the RFC 18 plan amends it), so every spelling of one name —
  `alice`, `ALICE`, `CORP\alice`, `alice@CORP.EXAMPLE` — shares one count
  whichever domain qualifies it, and a name whose user part resolves to no
  account counts against its source only, never against a shared account
  or pair. A source
  is the connection's peer address, an IPv4-mapped IPv6 address read as its
  IPv4 address and any other IPv6 address by its /64; no forwarding header is
  read, so behind a proxy every client is the proxy's source, a loopback
  address included, since a proxy on the host delivers from one. A caller on
  the API's local socket (Transport, below) has no source: no source count
  and no pair, so only its account's count applies. A
  pair's count is forgotten 24 h after its last counted attempt, and a
  source's 15 min after its last settled failure. A source's count keeps two
  times: its last counted attempt, which every count moves and its wait counts
  from, so a burst from one source waits past the fifth; and its last settled
  failure, which only a failure's settle moves, or the attempt that creates
  the count, so a count whose attempt never settles still expires. Its expiry
  follows the second. A success's takeback lowers only the source's count and
  moves neither time back, so the source's wait may run a little longer after
  a success, and successes through a shared source, overlapping ones
  included, do not keep a guesser's count alive. A settle or a takeback
  applies only to the source's count its attempt was counted on: on one swept
  or recreated since, it does nothing, so a takeback never removes a raise
  that count does not hold, and a failure settled after its count expired
  joins no new one. An account's count is reset by a
  success, by `:set-password` and by the break-glass reset (§5.4), and deleted
  with the account, whose pairs the sweep forgets. The break-glass reset also
  clears every source's count, in bounded batches. `POST /auth/password`'s check of
  the current password is an attempt too, counted, waited on and settled as a
  sign-in's is, for its account and the caller's source, so a stolen access
  token cannot guess the password it would replace.

  > decision: the fast wait is keyed by account and source together, as
  > identity providers' smart lockout separates familiar and unfamiliar
  > locations, so a guesser on one address cannot hold an account's owner on
  > another. Behind one proxy they are one address, and the next decision
  > says what that costs. Only the 100-failure account count reaches across sources: a
  > guesser spread over enough addresses to reach it can still hold the
  > account, and the break-glass reset clears `admin`'s (§5.4). Revisit if
  > that is reported: the upgrade is a source the account has signed in from
  > before, exempt from the account-wide count.

  > decision: a source is the peer address, so every client behind one proxy,
  > NAT or Kubernetes SNAT shares one source count, and one guesser there can
  > hold that source's wait at its 5-minute cap by one checked attempt each
  > time it expires, for every account signing in through it, and the pair's
  > wait of every account it guesses, since every client there shares that
  > pair too. A proxy on the host makes loopback such a source, so loopback is
  > not exempt. The count is
  > forgotten 15 min after its last failure rather than 24 h, a `429` does not
  > raise it, a caller on the local socket (a `dfsctl` on the host) has none
  > and no pair, so a guesser through the proxy cannot hold the host's own
  > administrator, and the break-glass reset clears it, refunding the spray
  > that forced the reset as well; a success from the source does not reset it,
  > since a guesser holding one valid account could then reset its own spray
  > count. Revisit when a shared source's wait is reported: the upgrade is a
  > forwarding header read only from a configured list of trusted proxies.
- **Transport.** The API **MUST** be served over TLS on every address but
  loopback (`127.0.0.0/8` and `::1`, an IPv4-mapped address read as its IPv4
  address). Its certificate and key are bootstrap facts of the host. It is
  also served without TLS on a **local socket**, a Unix socket at the path the
  bootstrap names, `dfs.sock` in the runtime directory by default (`api.socket`,
  [RFC 13 Appendix C](rfc-13-configuration.md#Appendix%20C%3A%20the%20bootstrap%20file)),
  readable and writable by the server's user only, in a directory only that user
  owns, so a caller on it is a process of the host that holds that user's rights.
  A start refuses a directory the server's user does not own or that group or
  others can write. On a volume the user does not own but its group can write
  (a Kubernetes `fsGroup`), the node creates a `0700` subdirectory for the
  socket ([RFC 13 Appendix C](rfc-13-configuration.md#Appendix%20C%3A%20the%20bootstrap%20file)).
  A start probes a socket the path names that is already there: it refuses while
  one answers, so a second node never takes over a live one's socket, and
  replaces only one that does not.

### 5.4 The bootstrap administrator and the first password

- **Created once, by initialisation.** The explicit initialisation step
  ([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap)) creates one account, `admin`, with role `admin`, and the node's identity ([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap)). A start
  never creates one, so an installation whose accounts were all deleted is not
  repaired by restarting it (below).
- **It is not a file user.** `admin` **MUST NOT** be given uid 0, any other uid,
  a gid, a SID, a Kerberos name, a group membership or a share grant
  ([RFC 18 §8](rfc-18-identity.md#8.%20Management-API%20users)). It can be given them later by an operator, like any user.
- **The first password.** The step takes the password from a reference — an
  environment variable or a file on the host, as a provisioning file names a
  secret — or, if none is given, generates 24 random bytes, encodes them, and
  prints them once to the step's own standard output, never to a log. A file
  may hold at most 4 KiB, its trailing newline counted; a longer one is
  refused before the step writes anything. When the reference is
  `--admin-password-env <name>`, the step removes that variable from the
  environment its bootstrap scan reads, so a `DITTOFS_` name holding the
  password is never read as a setting.
- **It must be changed.** A generated password marks the account
  **must-change**. Until it changes, a sign-in returns a token that permits only
  `POST /auth/password` and sign-out; every other call is refused `403`
  `password_change_required`. The change **MUST** present the current password,
  must-change or not: a stolen first-sign-in token must not set a password on
  its own.
- **Recovery.** Lost admin credentials are reset by an offline command of the
  server binary on a node that is stopped, with the host's bootstrap. It sets a new generated password with must-change, which raises the account's not-before time as any password change does, clears
  the account's sign-in failure count and every source's (§5.3), writes an audit record naming the
  host and the command, and nothing else. It is the
  one change not made through the API.

> decision: the break-glass reset bypasses the API, because the API is what is
> locked. It needs the host's bootstrap and the store's credential, which an
> attacker who has those already holds everything. Withdraw it if a deployment
> must prove that no change bypasses the API, and replace it with a second
> admin account kept sealed.

### 5.5 OpenID Connect sign-in

An installation **MAY** let API accounts sign in through an OpenID Connect
issuer it configures (`identity.oidc`). It is for this API only: no file
protocol can carry the token
([RFC 18 §8.2](rfc-18-identity.md#8.2%20OpenID%20Connect%20sign-in)).

- **The API runs the device authorization grant** (RFC 8628) for the client,
  so a headless CLI can sign in. `POST /api/v1/auth/oidc/device` with an
  issuer's name calls that issuer's device authorization endpoint and returns
  the user code, the verification URI, the device code and the poll interval.
  `POST /api/v1/auth/oidc/token` with the device code polls the issuer's token
  endpoint once, answering `202` with `Retry-After` while the user has not
  approved, and honouring `slow_down`. The client holds the device code, as
  RFC 8628's client does; the API holds nothing between polls, so any node
  answers one. A confidential client's secret is a `Secret` sealed under the
  `storage` wrapping key ([RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)),
  sent only to the issuer's token endpoint, over TLS.
- **Verification is identity's.** The API passes the ID token the issuer
  returned to `TokenVerifier.VerifyToken` and gets back the linked principal and
  its claims ([RFC 18 §8.1](rfc-18-identity.md#8.1%20The%20API%27s%20sign-in%20interface)). It then
  checks the account as for a password sign-in and issues **its own** access
  and refresh tokens (§5.3). Revocation, hash-only storage and the per-call
  account check are unchanged. The ID token is not stored, and no client
  presents one: the API takes every ID token from the issuer's token endpoint
  itself.
- **Roles from a claim.** `api.oidc_role_map` maps values of the issuer's role
  claim to `viewer`, `operator` or `admin`. The session records only the
  highest role the claim maps to, never in a token; each call takes the higher
  of it and the account's current role, read per call (§5.3), so raising the
  account's role reaches an OpenID Connect session as it reaches any other,
  but lowering it leaves the session the role its claim mapped to, until the
  session ends or is revoked.
  A token with no mapped value adds no role beyond the account's own; a call
  left with no role is refused `403`.
  `identity.oidc` and `api.oidc_role_map` are `admin`'s to write, since either
  can grant `admin` (§5.2).
- **Password sign-in per role.** `api.password_sign_in`, written by `admin`
  only (§5.2), lists the roles that may sign in by password (default: every role). A password sign-in for any
  other role is refused `403` `password_sign_in_disabled`, audited. It is
  checked against the account's current role on every call of a
  password-signed-in session too, so a session whose role it no longer allows
  is refused `403` `password_sign_in_disabled` and signs in again. The last
  enabled `admin` account with no `oidc` link keeps password sign-in whatever
  the setting, so the break-glass reset (§5.4) always leaves a way in.
- **Audit.** Each OpenID Connect sign-in, failed or not, is audited as a
  sign-in (§6), naming the issuer and the principal, never the subject's
  address or user name; a link or unlink is a change of the user.

> ponytail: the claim's role is read at sign-in and fixed for the session's
> life (`api.session_lifetime`); a refresh does not ask the issuer again, so a
> role removed there lasts until the session ends. Re-read it at refresh, with
> the issuer's refresh token kept sealed, when a deployment needs role removal
> faster than a session.

## 6. The audit

Every management action leaves an **audit record**:

| Field | Holds |
| --- | --- |
| time | store time of the commit |
| actor | the account's principal and name, the session or token ID; for the break-glass reset, the host; for a provisioning apply no call started, at start or on a signal, the host, the record's request naming the file's path on the host and the source's name and revision ([RFC 13 §2.4](rfc-13-configuration.md#2.4%20Records%20can%20be%20declared%20in%20a%20provisioning%20file)); for an operation no call started, the schedule, written `{"kind": "schedule"}` (§4.6) |
| node, source | the node that took the request; the client's address |
| request | method, path, the request ID, the idempotency key |
| target | the resource's kind and ID, and the generation before and after |
| change | the `spec` fields changed, with old and new values; a secret field as "set", never a value; past 64 KiB, each field as "cut" in place of its values, and the whole change as `{"": "cut"}` when its field names alone pass it |
| outcome | applied, refused with its problem code, or the operation's ID |

- **An applied change and its audit record commit together.** The record is
  written in the change's own transaction (§4.3), so a change that committed
  without its audit record cannot exist, and a record of a change that did not
  commit cannot either. An operation's state changes — started, each phase,
  ended — are audited in the transactions that make them.
- **Refusals are audited too**, in a transaction of their own: every request
  refused after authentication, a read's included, and every sign-in whose
  password is checked, failed or not. A refusal before the request reaches
  its resource's handler, a role the route does not admit for one, names the
  route's resource kind and the path's ID when it parses. A path that names
  no route is the one exception: it names no resource to record, so it is
  counted, not recorded. A request refused before authentication is counted, not
  recorded, a sign-in answered `429` included (§5.3), so throttling bounds the
  rate of the records sign-in writes.
- **The audit is append-only.** No API call edits or deletes a record. Records
  older than `audit.retention` (installation, live, written by `admin` only,
  never under 90 days (§5.2); proposed: 400 days, a year and a quarter, so one
  annual review finds the whole year) are deleted in bounded batches.
- **A target reads in its kind's own form, and the filter takes that text.** The
  filter names a resource as `kind:id`, where `id` is the text the record's
  target reads as:

  | Kind | ID |
  | --- | --- |
  | adapter | `nfs` or `smb` |
  | netgroup | its name |
  | grant | `<share ID>/<principal ID>` |
  | quota | `<share ID>/<principal ID>` for a principal's, `<share ID>` for the share's own |
  | membership | `<group ID>/<member ID>` |
  | setting | `installation/<key>`, or `<scope>/<ID>/<key>` with the scope `node`, `namespace`, `store` or `share` |
  | any other kind whose ID is a UUID | the UUID, in lower case |

  In a name or a key, a percent sign, a character that does not print, invalid
  UTF-8 in a name, and a space that is first, last or after another space are
  written `%XX`, byte by byte in upper case. A recorded ID in none of these
  forms, a netgroup's excepted, reads as a UUID when it is 16 bytes and as `0x`
  and lower case hex otherwise. A refused listing of a share's grants or quotas
  records the share's ID alone, so it reads `grant:<share ID>` or
  `quota:<share ID>`. The latter names the share's own quota too, and the
  record's request tells which of the two was asked for. A refused listing or
  creation of a user's API tokens records the user's ID, so it reads
  `api-token:<user ID>`.

  An empty ID, as in `share:`, names the other refused requests that named no
  resource of that kind, a failed sign-in's `session:` included. The filter
  refuses any other spelling with `400`, naming the kind's form when it knows
  the kind; a well-formed target no record names answers an empty list. An
  operation's target (§4.6) spells its ID the same way.
- **Reading** is `GET /api/v1/audit`, for `admin`, filtered by time range,
  actor and target, and paged as §4.2 says. Delivery to an outside collector is
  [RFC 25 §4](rfc-25-observability.md#4.%20Event%20streams)'s `admin` event
  stream, fed from these records. The export's position is a cursor record per
  node that takes requests, kept in the metadata store; a lost node's cursor is
  taken over by a live node
  ([RFC 25 §4.3](rfc-25-observability.md#4.3%20From%20the%20emit%20point%20to%20the%20spool)).
- **The event streams** are read at `GET /api/v1/events/{stream}`, filtered by
  share, time and sequence range, from the spool of the node that answers
  ([RFC 25 §4.7](rfc-25-observability.md#4.7%20Export)), with the roles of §5.2. The spool is
  node-local ([RFC 25 §4.3](rfc-25-observability.md#4.3%20From%20the%20emit%20point%20to%20the%20spool)), so this is a node-local read (§4.2); a
  per-node path needs RFC 25 §4.7, which names this one.

This is the audit of the management plane. A file client's access events
([RFC 17 §3.3](rfc-17-vfs.md#3.3%20Event%20hooks)) are a separate stream, and what an ACL's audit entries select is
[RFC 19](rfc-19-authorization.md)'s.

## 7. The CLI

The CLI is a client of the management API and of nothing else:

- it **MUST NOT** open the metadata store, a journal or a remote store, or read
  the host's bootstrap ([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap)). Every command is one or more API calls; a command the
  API cannot serve does not exist;
- the API's wire types are a leaf package that imports nothing of the server,
  and the CLI links no package of the metadata store, the block stores or the
  control-plane server;
- it resolves names to IDs with the list filters (§4.1), reads before it writes
  and echoes the `ETag` it read, opaque, in `If-Match` (§4.4), generates one
  idempotency key per command and reuses it across that command's retries
  (§4.5), and on `412` shows the difference and stops rather than retrying;
- for an operation it prints the operation's ID and, with `--wait`, follows it
  to its end with `?wait=`; interrupted, it can be resumed with
  `operation wait <id>` from any machine;
- `user create` and `user update` take `--email` and `--kerberos`, and
  `user update` clears each with `--no-email` and `--no-kerberos`; an empty
  value is refused (§3.5). A write that moves a Kerberos name a machine holds
  starts the machine's `user.delete`, which `--wait` follows;
- `domain import-keytab` sets the installation's keytab (§3.5) from a file, and
  `domain delete-keytab` removes it, naming in `If-Match` the version it read;
  neither prints the keytab's bytes;
- `login --oidc <issuer>` signs in through §5.5's device grant: it prints the
  verification URI and user code, polls the API, and stores the API's refresh
  token as a password sign-in's; it needs no browser on the machine it runs on;
- it keeps named contexts — server URL or the local socket's path (§5.3), account, TLS trust — and stores a
  refresh token or an API token with access for its user only;
- **its reference is generated** from its own command definitions, never
  written by hand, and a change to a command regenerates it in the same change.

The server binary's own commands — initialise, start, stop, the break-glass
reset — are not the CLI. They act on the host, with its bootstrap, and are the
only things that do.

The Kubernetes operator ([RFC 30](rfc-30-kubernetes.md#3.2%20DittoCluster)) is a client like the CLI. It
reconciles its cluster resource against the API with a service account. Its
role is `admin`, because a scale-down decommissions node records
([RFC 30 §5.2](rfc-30-kubernetes.md#5.2%20Scale-down%20is%20a%20drain)) — the roles' ponytail (§5.2) is what keeps it from a narrower one — and reads readiness from the endpoints of §2.5
([RFC 30 §4.3](rfc-30-kubernetes.md#4.3%20Health)).

## 8. Cluster-wide behaviour

These rules bind from the single node on, where most of them cost nothing
([RFC 0 §1.4](rfc-0-data-lifecycle.md#1.4%20The%20single-node%20profile)); the ones marked **(cluster)** bind once there is a second node.

![One API write in a cluster: the CLI sends a PUT to the API on N1; N1 validates with the component's validator, checks If-Match, and commits the record, the settings generation and the audit record in one transaction in the metadata store; every node, N1, N2 and N3, reads the settings generation each second, re-reads the record, applies it by its binding class and writes the position it has reconciled through to its node-status record; a GET on any API node joins those reports into the resource's status](img/rfc23-write-path.svg)

- **Any node answers any call.** The management API is composed on every
  node (§2.1). A client may send any call to any node and gets
  the same answer, because every read and every precondition is evaluated
  against the store, except the node-local reads of §4.2, which name their
  node.
- **Writes go through the metadata store**, as control-plane records. No node forwards a write to a
  "leader": there is none, and the store's transactions order concurrent writes.
- **Application spreads by counter.** A node learns of a change only through
  the four counters of §2.3
  ([RFC 13 §5](rfc-13-configuration.md#5.%20Binding%20classes)), and reports what it applied (§2.4). A live change
  reaches every node within 5 s; a node behind is RFC 25's
  `config_generation_behind` condition, named in the resource's status.
- **(cluster)** **Operations are claimed, not pinned.** Work the operation runner drives is
  claimed by one node and taken over on lapse (§4.6); work a component
  owns follows that component's failover.
- **(cluster)** **A rolling upgrade keeps the API served.** Nodes are upgraded one at a time
  ([RFC 30 §5.1](rfc-30-kubernetes.md#5.1%20Rolling%20upgrade)); a call that needs a newer record schema is
  refused until the schema's active version is raised (§9).

### 8.1 Failure modes

| Failure | What the API answers | What the node does |
| --- | --- | --- |
| metadata store unreachable | `503` `unavailable`, `Retry-After`; health detail names it | keeps the running set; a full reconcile at the next read that works (§2.3) |
| a record fails to build its component | the write committed; status shows the node refused it | stops only what it configures; keeps the old component where one was serving (§2.3) |
| an adapter fails to start | — | reports the record refused and keeps the others serving; readiness as §2.2 sets it |
| a node frozen or partitioned | status names it behind; `config_generation_behind` | — |
| **(cluster)** the runner's node dies | `GET` on any node keeps reporting the last step | another node takes the claim after it expires (§4.6) |
| a stop step misses its bound | — | §2.2's rule: leaves its dependencies open and exits non-zero |
| an OpenID Connect issuer unreachable | a device-grant call or poll answers `503` `unavailable`; a sign-in whose keys are past their grace is refused, never let in ([RFC 18 §8.2](rfc-18-identity.md#8.2%20OpenID%20Connect%20sign-in)) | — |

## 9. Versioning and compatibility

- **One major version in the path.** `/api/v1`. Within a major version a change
  is additive: a new resource, a new optional field, a new action, a new error
  code. Removing or renaming a field, changing its meaning, or making an
  optional field required is a new major version.
- **Two majors overlap.** A new major version is served beside the old one for
  at least one release, and the old one's responses carry `Deprecation` and
  `Sunset` headers until it is removed.
- **A server refuses what it does not know; a client ignores what it does not
  know.** A request field unknown to the server is refused (§4.3), so an old
  server never silently drops a new client's field. A response field unknown to
  the client **MUST** be ignored by it, so a new server never breaks an old
  client.
- **A field is accepted only once every node reads it.** A field stored in a
  record is accepted only while the installation's active settings schema
  version includes it ([RFC 13 §5.5](rfc-13-configuration.md#5.5%20A%20node%20joins%20only%20where%20its%20versions%20overlap)); before the raise, the newer node refuses
  it `400`, naming the version it needs. So during a rolling upgrade no node
  writes a record an older node would refuse.
- **Discovery.** `GET /api/version` answers the major versions served, with no
  authentication and nothing else. `GET /api/v1/nodes` gives each node's binary
  version, for `viewer`. The CLI reads `/api/version` at first contact with a
  context and refuses to run against a server that serves no major version it
  speaks, naming both.

## 10. Invariants

| # | Invariant |
| --- | --- |
| CP1 | `node.New` builds every component; after start, only the node changes which components run, and only from records. |
| CP2 | The API changes nothing but records; it never calls a component to change it, and a write answers success only after its transaction commits. One exception: a namespace's create makes its keys through the material provider before its record commits (the escrow refusal must leave no namespace), until the node's reconcile makes them ([RFC 5 Appendix B.2](rfc-5-transforms.md#B.2%20Keys)). A store's escrow check calls the material provider too, a read that changes nothing, and the API records its pass. |
| CP3 | Every node applies records by their binding class, in counter order, and reports the position it has reconciled through per kind, the records it refused and those awaiting a restart; a record of a reconciled kind is applied on a node only when that position reaches the record's own and it is in neither set; a grant, an export policy, a netgroup or a quota is applied from its commit, and a secret version once the node reports holding it (§2.4). |
| CP4 | Stop is the reverse of start; the API outlives the adapters and the store outlives everything. |
| CP5 | Every `PUT`, `PATCH` and `DELETE` carries `If-Match` — or, for a `PUT` that creates, `If-None-Match: *` — checked inside the write's transaction; a write never commits over a tag, or over a record, its author did not read. |
| CP6 | A request with a recorded idempotency key is answered from the record and applied at most once. |
| CP7 | Long work is an operation whose progress is the owning component's durable cursor; it survives a crash, and is readable from every API node. |
| CP8 | Every error reaches the client as the component's own error by name, and every error has a status in the API's table. |
| CP9 | No API role grants any file access, and the bootstrap administrator has no uid, gid, SID, Kerberos name or grant unless an operator gives it one. |
| CP10 | Authorization reads the account's current record on every call; a disabled account, a changed role or a revoked session takes effect within a second on every node. |
| CP11 | No secret value appears in an API answer, an audit record, an idempotency record, a log or a metric. |
| CP12 | Every applied management change commits with its audit record; no audit record is edited or deleted by the API. |
| CP13 | The unauthenticated health endpoints answer one word and nothing else. |
| CP14 | The CLI reaches the installation only through the API. |
| CP15 | No request field is accepted before every node can read the record that holds it. |
| CP16 | No package under the control plane imports an adapter, a sidecar or a component's implementation; each is reached through an interface it declares or a table the node hands it. Only `node`, the composition root, imports them, and only the server's start command and the test harness import `node`. |

## 11. Observability

Metric names are shown without the `dittofs_` prefix the exporter adds; names,
labels and histogram buckets follow
[RFC 25 §2](rfc-25-observability.md#2.%20Metrics).

| Answers | Metric | Type |
| --- | --- | --- |
| How many API calls, by call and outcome? | `api_requests_total{op, outcome}` — `op` the route and method from §4.1's resources and Actions table, `outcome` the problem `code` or `ok` | counter |
| How long do they take? | `api_request_seconds{op}` | histogram (`request`) |
| How many calls run now, against the bound of §4.3? | `api_calls_in_flight`, `api_calls_in_flight_limit` | gauge |
| How often is authentication refused, and why? | `api_auth_failures_total{reason}` | counter |
| Sign-ins by method and result | `api_sign_ins_total{method, result}` — `method` `password`, `oidc`, `token`; `result` `ok` or the problem `code`; no issuer subject, address or name as a label | counter |
| How often are writes refused on a precondition? | `api_precondition_failures_total{kind}` — `generation`, `idempotency`, `missing` | counter |
| How often are retries answered from an idempotency record? | `api_idempotent_replays_total` | counter |
| How many idempotency records are written, and deleted at expiry? | `api_idempotency_records_written_total`, `api_idempotency_records_deleted_total` | counter |
| How many operations, by kind and state? | `api_operations{kind, state}` | gauge |
| How long has the oldest running operation of each kind been running? | `api_operation_oldest_seconds{kind}` | gauge |
| How often is an error answered with no row? | `api_unmapped_errors_total` | counter |
| What has each node reconciled through? | `node_reconciled_position{kind}` — `settings`, `shares`, `principals` | gauge |
| How often does a reconcile step fail, by what it applies? | `node_reconcile_errors_total{kind}` | counter |
| How many records await a restart on this node? | `node_restart_pending` | gauge |
| Audit records written, by outcome | `audit_records_total{outcome}` | counter |

`api_unmapped_errors_total` is zero on a healthy node. Records refused by
validation are RFC 13's `config_refused_total`, not counted again here. A node
behind is RFC 25's `config_generation_behind` condition
([RFC 25 §3.9](rfc-25-observability.md#3.9%20The%20condition%20registry)), fed by `node_reconciled_position`.

**Spans.** One span per API call, named by its `op`, its attributes the
resource kind and ID and the outcome, never a body field
([RFC 25 §6.1](rfc-25-observability.md#6.1%20Spans)). An operation's work opens a root span of its own that
*links* to the request span that started it.

## 12. Conformance

Conventions are the index's ([Test tiers](rfc-index.md#Test%20tiers)). The tiers for the node and what it builds:

| Tier | What runs |
| --- | --- |
| unit | `*vfs.Filesystem` through `vfs.New`, with an in-memory `Content` that passes [RFC 17 §8](rfc-17-vfs.md#8.%20Conformance)'s `Content` conformance suite and in-memory metadata, and no node |
| integration | `*vfs.Filesystem` with the real engine and in-memory stores, without the node |
| multi-node | two `node.New` over one control-plane store on the in-memory `KV`, held to RFC 16's KV conformance suite, and the network `Transport` on 127.0.0.1, driven by writes to the store, with fault injection: a lost reply, a duplicate send, a stale epoch |
| e2e | the adapters |

Each check below runs, through the API, against the node `node.New`
builds, unless marked **(cluster)**, which runs at the multi-node tier. No check
builds a node any other way, and an architecture test fails on a caller of
`node.New` other than the server's start command and the test harness.

| Requirement | Check | Catches |
| --- | --- | --- |
| §2.1 API writes only records | Fault the metadata store's commit of a share create; assert `503`, no storage binding exists, and none appears after the store recovers and a full reconcile runs. Then let the commit succeed and kill the node before it reads the share list; restart: assert the share serves. | a handler calling the engine directly |
| §2.2 order | Record each component's start and stop. Assert the order of §2.2, that the health endpoints answered `starting` before step 5 ended, that a refused registration started no component, that no adapter listened before the first reconcile completed, that readiness turned ready only once the node's status naming each adapter's port this start bound had committed, that **(cluster)** the shards were handed over before `vfs.Serve` stopped, and that an operation readable before stop is readable through the API until step 3. | an API that stops before the drain it reports |
| §2.3 reconcile | Change a live share setting while the store is unreachable to the node's reads but not its writes; restore reads: assert the change applies at the next read, not at the next generation move. | a missed generation lost for good |
| §2.4 applied | Freeze one node's reconcile after a share setting changes. Assert the resource's status names that node as behind and, after 5 s, a health condition names it. Change a setting whose own generation is 2 while the settings generation stands at 100, and freeze a node at 100: assert the setting reads not applied there. Change a node-scoped restart-class setting, then a live one: assert the first reads not applied and the second applied on that node until it restarts. | "applied" inferred from the writing node, from a record's own generation, or past a pending restart |
| §2.5 health | Call the unauthenticated endpoints during start, serving, drain and stop: assert `live` from the live endpoint and one of the four readiness words from the ready one, and nothing else, and that `GET /api/v1/health` without a token is `401`. Assert the metrics listener answers without a token. | grace state or names leaked to anonymous callers |
| §3.2 create admits nobody | Create a share; mount it as alice over SMB and NFS: refused. Grant alice; mount: admitted. | an open default |
| §3.2 root at create | Create a share with root owner alice, group `staff` and mode 2775; grant alice read-write; as alice create a file at the root: assert it succeeds and the file's group is `staff`. Create one without them: assert its root is nobody's, mode 0755, and alice's create refused. Name an owner that is no user, or mode `17777`: assert `400` and no share. | a create dropping the root's owner, group or mode |
| §3.2 delete | Delete a share with 10⁵ files; kill the node during phase "files" once `Done` > 0; restart: assert the same operation ID reports `running`, that `Done` is at least that value and rises, and that it ends `succeeded`. Delete again with a new key: `409` `stale`. | progress the API made up |
| §3.5 grants | Grant `Finance` read on a share and alice, a member, `none`: assert alice refused. `DELETE` alice's grant: assert her grant gone and alice granted read through `Finance`. `PUT` a grant naming a machine principal: assert `400` `ErrInvalid` and no grant written. | `none` stored as no grant, or a machine granted file access |
| §4.1 NTLM back on | Turn `identity.ntlm` off: assert `202` and one `identity.nt-hash-delete`. Turn it off again while that runs: assert no second operation. Turn it on, and delete the installation's `identity.ntlm` record, while it runs: each `409` `operation_running`, naming it. Fail the deletion, turn NTLM off again: assert a new deletion starts. Let it complete; advance the clock 8 days and run the sweep: assert its operation record is gone and turning NTLM on is accepted. | NTLM on again while NT hashes remain; a second deletion beside the first; the rule lost with the swept operation |
| §4.4 lost update | Two clients read a policy, both `PUT` with the same `If-Match`, sent to two API nodes at once **(cluster)** and on one node in a tight loop: assert exactly one commits and the other is `412`. Send a `PUT` without `If-Match`: `428`. Two clients `PUT` the first grant of one principal with `If-None-Match: *`: assert one commits and the other is `412`. | the Start-here lost update; a create overwriting a concurrent one |
| §4.4 background field | Start a re-home of a share; `PUT` its spec with a stale copy that includes its old namespace: assert the namespace is unchanged and the `PUT` refused. | a `PUT` reverting a component's write |
| §4.5 idempotency | Start an offline `join-domain` and, while it runs, retry it: assert `409` `operation_running` and no new version of the machine password's `Secret`. Send a `DELETE` with a key, drop the answer, resend: assert one operation, the same ID and body. Resend with the same key and another body: `422`. Send a create that fails validation, fix it and resend with the same key: accepted. Sign in, refresh and create an API token, each twice; read the store's raw keys: assert no idempotency record exists for them and no token value or password appears; assert the second refresh revoked the session. Start an offline `join-domain` and an online one: assert no idempotency record exists for either; the offline join's password is found only sealed, in the machine password's `Secret`, and the online join's administrator credential is found nowhere in the store, the operation's record, the audit, a log line or a metric (CP11). | double application on retry; a credential kept in a replay record |
| §4.6 runner claim | **(cluster)** Start a credential rotation; kill the node that claims it; assert another node claims it after the claim expires and it completes, deleting the old version once. | an operation lost with its node |
| §4.7 error table | For every error value in every closed set, provoke it through the API, or inject it at the seam where none can be provoked; assert each has a status and code, and `api_unmapped_errors_total` stays 0. | an error with no row |
| §5.1 roles grant nothing | With the bootstrap admin and every role, mount every share over every flavour: assert every mount refused. Read the admin's record: no uid, gid, SID, Kerberos name or grant. | an API role leaking into file access ([RFC 18 §10](rfc-18-identity.md#10.%20Conformance)) |
| §5.2 roles | Read the route list from the router and compare it with §4.1's resources and Actions table; a route in neither fails the check. For every route, call it as `viewer`, `operator` and `admin`; assert the table of §5.2, `404` where the caller may not read. As an operator, give yourself `admin`: refused. As an operator, write the password secret of an admin account, and the signing key, through every secret-bearing route: refused, and neither changed. Demote the last admin: `409` `last_admin`. As an operator, write `audit.retention`, `api.session_lifetime`, `api.token_max_lifetime`, `api.password_sign_in` and `identity.directory`: each refused, nothing committed. As an admin, write `audit.retention` of 89 days: refused. | a route missing its check; privileged credentials replaced through a secret write |
| §5.3 revocation | Sign in on two nodes; disable the account; assert every call on both is refused within 1 s, with the access token unexpired. Reuse an already-rotated refresh token: assert the session is revoked. Change an account's password, then refresh a session signed in before it and call with an API token created before it: assert both refused. Run the break-glass reset: assert a session signed in before it is refused. Demote an operator to viewer: assert an operator call on both nodes is refused within 1 s, while its session and API token still answer viewer calls. | a token outliving its account |
| §5.3 throttling | Fail 5 sign-ins for one account from one address: assert the sixth from it answers `429`, a sign-in for that account from a second address is checked, and 5 concurrent attempts past the bound pass no more than the counts allow. Fail 100 across 25 addresses: assert the next from a new address waits. Sign in correctly: assert the account's and the pair's counts reset. Fail 5 sign-ins for five different accounts from one address: assert the sixth from it, for any account, answers `429`. Fail sign-ins for a name with no account: assert only its source's count rises, and no account's or pair's. Fail from `::ffff:192.0.2.1` and `192.0.2.1`: assert one source count; from two addresses in one IPv6 /64: one source count. Within a pair's wait, send 50 attempts that answer `429`: assert no count rose, no password was checked, and no write committed. Fail 5 sign-ins for five accounts from `127.0.0.6`, from `::1`, and from `127.0.0.1` and `::ffff:127.0.0.1` together: assert the sixth from each answers `429`, as a loopback address is a source like any other. Then fail 5 for one account through the local socket: assert the sixth is checked, and no source or pair count exists for it. Advance the clock 15 min past a source's last failure: assert its count is forgotten. Fail 3 from one source, then sign in correctly from it once a minute for 20 min: assert the source's count is forgotten 15 min after the third failure, its `XP` row never moved by a success. Fail 3 from one source, then hold two correct sign-ins from it open together, each counted after the other's count and settled in either order: assert the source's last settled failure stays the third failure's time and its count falls back to 3. Fail 3 from one source, advance the clock 10 min, then send 50 attempts for 50 accounts from it together: assert two are checked and the rest answer `429`. Count an attempt that creates a source's count, kill the node before it settles, advance the clock 15 min: assert the count is forgotten. Let a source's count expire while one of its attempts is checked, and let a new attempt create the count again: assert the old attempt's failure settled, or its success taken back, leaves the new count as it found it. Raise an account's count, then run `:set-password`: assert it is reset; raise it again, then run the break-glass reset: assert the account's and every source's counts are reset; delete the account: assert its account count is gone and its pairs are forgotten by the sweep 24 h after their last attempt. Fail 4 as `alice` and 1 as `ALICE`: assert the next for `CORP\alice`, and for `alice@CORP.EXAMPLE`, from that address answers `429`. Advance the clock 24 h past a pair's last failure: assert its count is forgotten. Fail 3 current-password checks on `POST /auth/password`, then 2 sign-ins, from one address: assert the next of either answers `429`. Run 200 concurrent attempts against one account from 200 addresses: assert no more than 100 are checked before the account's wait. | one count per account, so a guesser on one address locks out the owner on another; a proxy on the host turning off the source count |
| §5.5 OpenID Connect | Against a test issuer, run `login --oidc` with no browser: assert a session whose tokens are the API's, and no ID token stored. Map a claim value to `operator` for an account whose own role is `viewer`: assert `operator` rights, and `viewer` only in a session whose token lacks the value. Set `api.password_sign_in` to `viewer`: assert an `operator`'s password sign-in refused `403`, and the last unlinked `admin` still signs in by password. As `operator`, write `api.oidc_role_map`: refused. | an ID token used as the session; a role carried in a token; an operator raising its own role |
| §5.4 first password | Initialise without a password; assert it is printed by the step and appears in no log. Sign in: every call but the password change is `403`. Change it without the current password: refused. | a first-login token setting a password alone |
| §6 audit | Run every mutating route once, applied and refused. Assert one audit record each, with generations before and after, and no secret value; fault the commit of one change and assert neither the change nor its record exists. For a target of every kind, filter by the text its record reads as and assert that record comes back; filter by another spelling: `400`. | a change with no record; a printed target the filter does not find |
| §7 CLI | Run the CLI's whole suite with the host's bootstrap and the store unreadable to the CLI's user: assert every command still works. Assert the generated reference matches the command tree. Assert `go list -deps` of the CLI names no package of the metadata store, the block stores or the control-plane server. | a command that bypasses the API |
| §9 schema gate | **(cluster)** With one node not upgraded, send a field the new schema adds: refused `400` naming the version. Raise the version after upgrading it: accepted. | a record an old node refuses |

**Suites.** §12's checks run through the API against the node node.New builds, in-process in `unit`,
the architecture test and the CLI checks among them; the rows that mount shares over NFS and SMB run
in `e2e`, their Kerberos flavours in `e2e/kerberos`. No suite runs yet the multi-node rows.

## 13. Open questions

1. **Which counter a position is of.** Settled in §2.4: only the reconciled
   kinds carry one, as [RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)
   has it; a grant, an export policy, a netgroup and a quota are versioned
   instead.
2. **Audit volume at scale.** An audit record per change is nothing for
   operators; a provisioning reload that rewrites 10⁴ shares writes 10⁴ records
   in its transactions. Whether a reload's records are summarised per record
   kind is unmeasured.
3. **Server-sent changes.** Clients poll operations and resources. A watch
   (a stream of changes from a generation) would serve the Kubernetes operator
   better; whether it is worth a second read path is open.
4. **Lifecycles the owning RFCs have yet to state.** §2.1 places, but does not
   specify, what this RFC cannot state for another: the construction and
   lifecycle of namespace metadata (RFC 14; open state's is
   [RFC 14 §11.2](rfc-14-open-state.md#11.2%20Lifecycle)'s), the identity
   resolver and authenticator, and whether they hold directory connections or
   keytabs to close (RFC 18), the event sink and the admin-stream writer
   (RFC 25), the pools (RFC 24), the router and the client-address agent
   (RFC 15), shard placement (RFC 11) and the metadata store's close (RFC 16).
5. **The cost of a full reconcile.** A full reconcile after every failed read
   re-lists every record of every kind; during a flapping store, at 10⁴ shares,
   that is once a second. The settings read through `AllSettings` is repeated on
   every moved settings generation too (a `Secret` change raises it as well),
   not only on a full run, so its cost is part of what is weighed here. Whether
   it needs a rate bound is unmeasured. Reconciling only the records above the
   reconciled position needs an index by (kind, position) in RFC 16 for the
   settings, which is due (issue #5563). Today's pass walks every row but decodes
   and diffs only the scopes that changed. A model of it, measured at 10⁴ shares
   before it was built, took 49 ms with few settings per share and 93 ms with
   many, where reading and diffing every row takes 298 ms and 595 ms, and put the
   index off. The pass as first built (PR #7575, before PR #8306 narrowed its
   diff; on a laptop with an Intel i5-1235U, same share count, no other test
   running, at the median) took 52 ms and 108 ms when nothing changed, and
   58 ms and 120 ms when one key of one share did; the walk alone took 45 ms and
   94 ms. The limit is a tenth of the one-second poll (100 ms), so with many
   settings per share the pass was over it on that machine. The measure is the
   settings reconcile benchmark of RFC 13's plan
   (its epic 3), `BenchmarkReconcileScan`, and the limit holds for three of its
   cases: `walk`, `scan_above/none` and `scan_above/one_share_key`. Its
   `scan_above/one_override_key` and `scan_above/every_field` cases rebuild an
   instance of every share the write reaches, a full pass by design, and have no
   limit. The walk's own progress is unmeasured too: while writes
   raise the settings generation faster than a walk of many pages ends, §2.3 discards every walk and
   the node's reconciled position stops until the writes pause; since the walk
   is taken again in the same pass, the share pass and the other positions wait
   with it. Whether the restarts are bounded, and what a bounded walk falls back
   to, is open: one read transaction over every page runs into the age past
   which a store aborts a
   transaction ([RFC 16 §4.1](rfc-16-metadata-store.md#4.1%20One%20small%20interface%20per%20backend), `Limits`).

## Appendix A — prior art

*Non-normative.*

- **The Kubernetes API** — the model for `spec` and `status`, for
  `metadata.generation` and `resourceVersion` as an optimistic-concurrency tag,
  for list pagination by continue token, and for controllers that reconcile
  desired against running state rather than taking orders. Its API priority and
  fairness, and its audit policy with request and response stages, are the
  reference for §6.
- **Google's API improvement proposals** — AIP-151 for long-running operations
  with metadata and a final result, AIP-155 for request IDs that make a create
  idempotent, AIP-136 for custom methods as `resource:verb`, AIP-158 for
  page-token pagination.
- **Stripe's idempotency keys** — a key per intended action, the stored
  response replayed, a mismatched body refused, kept 24 h.
- **HTTP conditional requests** (RFC 9110 §13) — `ETag`, `If-Match` and `412`;
  `428 Precondition Required` (RFC 6585) for a server that requires them.
  Problem details (RFC 9457) for errors; JSON merge patch (RFC 7396) for
  `PATCH`; `Deprecation` and `Sunset` headers for retiring a version.
- **HashiCorp Vault** — short-lived tokens, renewable leases, and root token
  generation as a break-glass act separate from the API's normal paths.
- **Ceph's manager and TrueNAS's middleware** — storage systems whose CLI and
  web UI are clients of one management API, with jobs for long work; TrueNAS's
  jobs keep progress and are listed after the request that made them.

## Appendix B — where the current code differs

*Non-normative.* The code on the branch this RFC was written against, by section.

| § | This RFC | The code today |
| --- | --- | --- |
| §2.1 | one composition root, `node.New` | the start command composes the node; a second, partial root in `pkg/controlplane/controlplane.go` builds store, runtime and API only and has no importer; the adapter and NFSv3 handler test fixtures build their own |
| §2.1, RFC 20 §3.4 | adapters hold the filesystem service only; the node drives them | adapters are handed the whole runtime by `SetRuntime(rt any)`, and 22 adapter files (16 internal, 6 public) import the runtime; the runtime knows protocols by name (`GetNFSSettings`, `GetSMBSettings`, `SetNFSExportPolicy`, an NFS mount tracker, an SMB oplock-breaker hook) |
| §2.1 | the node exports `New`, `Start`, `Stop` and `Preflight` | `*Runtime` exports 156 methods, in 23 of the package's 35 files, and hosts GC, the snapshot scheduler, trash and integrity scans, which are their components' own |
| §2.1, §2.3 | the API writes records, the node applies them | handlers write the database and then call the runtime directly — `AddShare`, `UpdateShare`, `RebindShareBlockStore`, adapter start and stop; a runtime failure after the write is logged as a warning and the request still succeeds (a share whose `AddShare` fails returns `201` and loads at the next restart); share create builds the runtime's share configuration field by field in the handler |
| §2.2 | start: store, content, the filesystem, API, adapters; stop the reverse with the API after adapters | start opens the control-plane database, seeds the admin, default groups and default adapters, opens metadata stores, loads shares, then serves; inside `Serve` the settings watcher and adapters start before the API; shutdown stops adapters, closes stores and then the API |
| §2.3, §8 | every node reconciles by generation, once a second | changes are applied in-process by direct calls and change callbacks; only adapter settings are polled, every 10 s; there are no node records, so a second node sharing the database sees shares, adapters and users only after a restart |
| §2.4 | nodes report what they applied | no per-node report; nothing records whether a change took effect |
| §2.5 | anonymous health answers one word | `/health` and `/health/ready` are unauthenticated and return control-plane database status, share and adapter counts and NFS grace state; the grace route under `/api/v1` with the same data is admin-only |
| §3.1, RFC 16 §2.3 | records in the metadata store | the control plane is a separate SQL database (SQLite by default, or PostgreSQL) through an ORM, beside Badger metadata stores whose configurations it holds; RFC 16 already moves it into the one store |
| §3.2 | create admits nobody; quiesce; rename; delete is an operation | create writes default NFS and SMB adapter configurations and no grant; enable and disable flip a flag and drop sessions, with no `quiesced` state; rename is not supported; delete is synchronous — it removes the snapshots directory, closes the block store and deletes the rows — and purges no metadata or block data |
| §3.3 | rotation and rebuilds are operations | store configurations are edited in place with no bound-field check (RFC 13 Appendix A, C2); GC runs as a job in an in-memory registry lost at restart |
| §3.4 | adapters change by record | adapter create, update and delete start, restart and stop the adapter from the handler; `EnableAdapter` and `DisableAdapter` exist on the runtime with no caller; there is no drain call |
| §4.1 | IDs in paths | shares and users are addressed by name |
| §4.2 | cursor pagination | no listing is paginated |
| §4.4 | `If-Match` required | no entity tags; `PUT` is a partial update through pointer fields; adapter settings carry a version counter used only by the watcher; the share NFS configuration `PATCH` serialises on a process mutex |
| §4.5 | idempotency keys | none |
| §4.6 | operations | GC and warm return `202` with an in-memory job ID; snapshot create returns `202` with `Location`; every other long call — restore, trash empty, share delete, upload drain — blocks the request |
| §4.7 | problem details everywhere | the handlers answer problem details with `code` and `hint`; the authentication middleware answers plain text |
| §5.1, §5.4 | the bootstrap admin is not a file user | the bootstrap admin is created with uid 0 "for permission bypass" and is added to an `admins` group |
| §5.2 | `viewer`, `operator`, `admin`, checked against the record | roles `admin`, `operator`, `user`, carried in the token; `operator` can only list adapters |
| §5.3 | tokens checked against the account each call; installation-wide signing key | the access token is checked for signature and expiry only, so disabling a user or changing a role takes up to 15 min; refresh tokens last 7 days and re-check `Enabled`; the signing secret is per process, from the environment or the host file, and must be copied between nodes by hand (RFC 13 Appendix A, C6); no throttling of sign-in |
| §5.3, CP11 | no secret is read | store configurations are redacted, identity-provider secrets are write-only, but the settings routes return raw values, and the NETLOGON machine secret is kept as a setting |
| §5.4 | first password printed once by initialisation; current password always required | the admin is seeded at start from an environment variable, a configured hash, or a random 24-character password printed only when standard output is a terminal; while must-change is set, the password change does not ask for the current password |
| §6 | an audit record per action, in its transaction | none; nine adapter-settings handlers write an informational log line naming the user |
| §7 | the CLI only calls the API | `dfsctl` is a REST client over `pkg/node/apiv1/client`, with contexts in `~/.config/dfsctl/config.json` (mode 0600, access and refresh tokens); `share mount` and `unmount` run the host's mount tools, which is client-side and allowed; `docs/guide/cli.md` is generated by `cmd/gendocs` from both command trees |
| §9 | version discovery and schema gate | only the `/api/v1` prefix; no version endpoint, header or client check; `dfsctl version` is local |
| RFC 13 §2.4 | provisioning file | none; the start seeds the admin, default groups and adapters, and seeds identity providers from the host file when no row exists |
