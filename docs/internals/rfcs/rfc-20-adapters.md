---
rfc: 20
title: "RFC 20 — the adapter model"
component: adapter
status: draft
depends_on:
  - "[[rfc-0-data-lifecycle]]"
  - "[[rfc-7-namespace-metadata]]"
  - "[[rfc-13-configuration]]"
  - "[[rfc-14-open-state]]"
  - "[[rfc-15-topology]]"
  - "[[rfc-17-vfs]]"
  - "[[rfc-18-identity]]"
  - "[[rfc-19-authorization]]"
  - "[[rfc-21-nfs]]"
  - "[[rfc-22-smb]]"
  - "[[rfc-23-control-plane]]"
  - "[[rfc-24-resources]]"
  - "[[rfc-25-observability]]"
  - "[[rfc-27-namespace-migration]]"
  - "[[rfc-29-test-harness]]"
aliases:
  - RFC 20
  - adapter model
tags:
  - rfc
---
# RFC 20 — the adapter model

**Status:** draft. [§11](#11.%20Open%20questions) lists what is known to be undecided.
**Audience:** anyone writing or changing a protocol adapter, and anyone deciding
whether a piece of logic belongs to a protocol or to the filesystem.

Conventions, RFC 2119 keywords and test tiers are set once in the
[index](rfc-index.md). This document specifies behaviour, not the current code;
[Appendix B](#Appendix%20B%20%E2%80%94%20where%20the%20current%20code%20differs) says where the code differs.

---

## Start here

*Explanatory. The rules are in §1 onward; where this section and a rule differ, the rule wins.*

### In plain words

An **adapter** is the code for one wire protocol. It accepts connections,
reads bytes, turns them into calls on the filesystem service of
[RFC 17](rfc-17-vfs.md), and turns the answers back into bytes. It decides
nothing about files: who may open one, whether a lock conflicts, how much quota
is left. Those are the service's, written once for every protocol.

[RFC 17](rfc-17-vfs.md) fixes what the service offers and what stays in
adapters. [RFC 21](rfc-21-nfs.md) and [RFC 22](rfc-22-smb.md) fix the choices
each protocol's standards leave open. This RFC is the part between: the shape
every adapter has — how it starts and stops, how a request travels through it,
how it encodes and decodes, how it handles many clients at once — and how we
prove an adapter only translates, and translates correctly.

**The problem, with one example.** alice-pc opens
`profiles/alice/ODFC_alice.vhdx` over SMB with deny-write. build01 writes to
the same file over NFSv3. RFC 17 decides, in one place, that build01's write is
a sharing violation. That decision is worth only what the adapters let through.
If the NFSv3 handler, written for a protocol with no opens, checked permissions
itself and called the content engine directly "because NFSv3 is simple", the
service's check would never run. The rule would exist and be bypassed, and
nothing would be red: the NFS suite passes, the SMB suite passes, and the
service suite tests a path the NFS adapter does not take.

With this RFC:

1. The NFS adapter's packages import the service and their own wire and session
   code, and nothing else. A handler that reached for the engine would still
   build, and the import test would fail, naming its file and the import
   (§2.3).
2. The NFSv3 `WRITE` handler is handed the arguments the protocol's one codec
   decoded, builds an anonymous open from the caller's identity, makes **one**
   call, `Write`, and returns what comes back (§4.3).
3. The service refuses the write with `ErrShareViolation`; the adapter's error
   table turns it into `NFS3ERR_ACCES`
   ([RFC 21 §11.5](rfc-21-nfs.md#11.5%20Errors)), and the table's own test proves every service error has a row (§4.5).
4. A nightly run sends the same NFSv3 and SMB sequence to a reference server and
   to DittoFS, captures both, and compares them field by field after removing
   what legitimately differs (§8). A reply that differs, and that no recorded
   decision explains, is red.

**The words you need.**

- **adapter** — the code for one wire protocol, from the listening socket to
  the service call ([RFC 17 §4.2](rfc-17-vfs.md#4.2%20Translation%20stays%20in%20adapters)).
- **codec** — the pure functions that turn bytes into a request's fields and a
  reply's fields into bytes; no I/O, no service. One per protocol, generated
  from the tags on each command's structs (§5).
- **handler** — the function for one wire operation: fields in, one service
  call, fields out (§4.3). It and its two structs are the operation's whole
  file; nothing in it touches bytes.
- **connection state** — what the protocol keeps per connection or session:
  slot tables, reply caches, credits, security contexts, ID tables. The adapter
  owns it, in memory only (§2.2).
- **client-held name** — anything a client can present again after its
  connection is gone: a file handle, a stateid, a durable handle, a create
  verifier. Never the adapter's (§2.1).
- **stage** — one step of the request pipeline (§4.1); a protocol supplies its
  own implementation of a few of them (§4.7).
- **auxiliary service** — a service that answers client requests beside an
  adapter's main protocol, on any transport, and reaches the service or holds
  client state that protocol depends on: today MOUNT, NLM and NSM beside NFS
  (§3.1).
- **sidecar** — something run beside one or more adapters that reaches no
  service and holds no client state: it helps clients find an adapter or tells
  them where an adapter is — discovery, the port mapper (§3.5).
- **reference server** — a widely deployed implementation of the protocol whose
  wire behaviour this one is compared against (§8).

![The two adapters, each holding only wire, session, security and ID state in memory, calling the filesystem service; the service alone reaches the metadata store, open state, the content engine and routing; an adapter's direct import of any of those fails the import test](img/rfc20-boundary.svg)

**What this RFC promises.**

- Every adapter has the same lifecycle, the same request pipeline and the same
  drain on stop, so a fix to one stage is a fix for both protocols.
- An adapter holds no filesystem logic, and the build proves it: its imports
  are checked, its handlers make at most one mutating service call but for
  the few §4.3 lists, and every service error has a row in its error table.
- A slow or silent client costs its own connection, never a worker another
  client needs.
- An adapter's tests test translation; the service's tests test semantics; and a
  wire comparison against a reference server catches what neither can.

### Scenarios

**A handler is tempted to compose.** An SMB `CREATE` with
`FILE_OPEN_IF` and deny-write arrives.

1. The handler could look the name up, create it if absent, then open it — three
   calls, and two clients could interleave between them.
2. It may not: a handler makes at most one mutating call (§4.3). It builds one
   `OpenRequest` carrying the disposition, the access, the deny mode and the
   lease wanted, and calls `Open` once
   ([RFC 17 §4.1](rfc-17-vfs.md#4.1%20The%20operation%20set%20is%20the%20union%2C%20not%20the%20intersection)).
3. If the service could not express the operation atomically, the fix is a
   service operation, never a sequence in the adapter.

Outcome: the atomicity SMB promises is the service's to keep, for both
protocols.

**The node is told to stop while build01 is unpacking a tarball.** build01
runs `tar -xf src.tar` onto its NFS mount: thousands of `CREATE`, `WRITE` and
`SETATTR` requests, dozens in flight at any moment, when an operator drains the
node for an upgrade.

1. The adapter stops accepting connections. It keeps reading the ones it has,
   but answers each new `CREATE` or `WRITE` with the protocol's move signal
   where it has one, and serves only what the service is waiting on — a lease
   acknowledgement, a flush, a `CLOSE` — and the context and attribute reads
   that carry it (§3.1).
2. Requests already handed to the service run to their answer, bounded by the
   drain deadline; their replies are sent. A `WRITE` acknowledged is a `WRITE`
   applied.
3. Each connection is then closed. NFS clients, on hard mounts, retry against
   whichever node next answers the address; SMB clients reconnect and reclaim
   their durable opens ([RFC 14 §8](rfc-14-open-state.md#8.%20What%20is%20durable)).
4. Nothing the adapter held is written anywhere: slot tables, reply caches and
   sessions are gone, as RFC 21 §3.2 and RFC 22 §4.3 already accept.

Outcome: `tar` pauses while the client retries, then carries on against the
next node, and no acknowledged write is lost. A request abandoned at the drain
deadline may be applied twice — over NFSv4.1 or SMB, and over NFSv3 on a
single node — as after a node loss (§3.1).

**A Windows client sends a reply-size edge the spec leaves vague.**

1. The nightly wire run sends the same `QUERY_DIRECTORY` with an output
   buffer larger than the entry's fixed part but too small for the first name,
   to the reference SMB server and to DittoFS.
2. The reference answers `STATUS_BUFFER_OVERFLOW` with one partial entry;
   DittoFS answers `STATUS_INVALID_PARAMETER`.
3. After normalisation (§8.3) the two replies differ in status, and no entry in
   the divergence list names a decision for it. The run is red, with both
   captures attached.

Outcome: a difference no unit test would have looked for is found before a
Windows user hits it.

## In short

- An adapter is wire, sessions and encoding. It holds only connection state, in
  memory, and calls only the service ([RFC 17](rfc-17-vfs.md)).
- Two questions place every piece of logic: could another protocol observe it,
  and can the client present it back after its connection is gone? Yes to
  either and it is not the adapter's.
- Every adapter has one lifecycle — configured, serving, draining, stopped — and
  one pipeline: frame, decode, admit, replay check, resolve, call, map, encode,
  send.
- The node builds each adapter with its protocol's `New`, from the one `Deps`
  `node.New` builds, each time reconcile starts one
  ([RFC 23 §2.3](rfc-23-control-plane.md#2.3%20The%20node%20reconciles%3B%20it%20does%20not%20take%20orders));
  handlers are methods on per-version handler sets that hold the service. A protocol version
  is an operation table, chosen from the request's header, never a branch in a
  handler.
- A handler makes at most one mutating service call, beside the few §4.3
  places outside that rule. A compound is a sequence
  of handlers, run by the adapter's compound runner, never one handler doing
  several things.
- One codec per protocol, XDR for the ONC RPC programs and MS-SMB2's for SMB2,
  generated from struct tags; a command is its request and reply structs, its
  handler and a table row. The codec is pure, bounded and fuzzed, and anchored
  by golden vectors taken from the specifications and from reference captures,
  not by round trips alone.
- One reader and one writer per connection; bounded work in flight per
  connection, set by the protocol's own flow control; no worker waits on a
  client.
- Speed comes from what the adapter does not do: no serialising of a
  connection's requests, no payload copies, no shared lock on the request path.
  Buffers are pooled by size class, replies are sent in gathered writes, and
  Nagle's algorithm is off.
- Tests run in layers: codecs, the shared `core` on a test-only protocol
  over the in-memory service, handlers against the in-memory service with faults
  injected, the boundary checks,
  third-party suites, kernel clients end to end, and wire tests that compare
  with a reference server field by field, every accepted difference recorded.
  Benchmarks and the allocation gate against the null service give the
  adapter's own cost.

---

## 1. Purpose

Two adapters written separately grow the same parts twice — a listener, a
connection loop, a drain, a request budget, an error table — and grow them
differently. The second copy is where a check goes missing: a deadline one
protocol enforces and the other does not, a drain that waits on one and drops
the other. This RFC fixes the shape both share, so it is written once, and
fixes how we show that an adapter does nothing else.

### 1.1 Non-goals

This RFC **MUST NOT** be read as specifying:

- the service's operations, their order or their errors — those are
  [RFC 17](rfc-17-vfs.md)'s;
- a protocol's own choices — versions, dialects, transfer sizes, slot and credit
  counts, attributes, names — those are [RFC 21](rfc-21-nfs.md)'s and
  [RFC 22](rfc-22-smb.md)'s;
- how a principal is authenticated against a directory, or how it is mapped to
  numeric IDs and SIDs — that is [RFC 18](rfc-18-identity.md)'s. This RFC fixes only that the
  adapter runs the protocol's handshake and hands the service what it proved
  (§4.4);
- memory budgets and buffer pool sizes — [RFC 24 §2](rfc-24-resources.md#2.%20The%20node%20memory%20budget)'s. This RFC fixes where
  the bounds apply, not their values (§6);
- the test runner, tiers and grading — [RFC 29](rfc-29-test-harness.md)'s. This
  RFC states the checks.

## 2. The boundary

### 2.1 Two questions place every piece of logic

A piece of behaviour belongs to the service, not the adapter, when either of
these is true:

1. **Another protocol could observe it.** A deny mode, a lease, a lock, a
   pending delete, a stream, a DOS attribute, a timestamp held suspended
   through an open: the other protocol must see it, so it is decided where both
   are visible. That is the purpose of the whole design — the protocols are
   interoperable wherever the semantics allow — and an adapter that decides one
   of these alone makes it invisible to the other.
2. **The client can present it back after its connection is gone.** A file
   handle, a stateid, a client ID, a durable or persistent handle, an exclusive
   create verifier, an NLM grant: the client keeps the name and sends it again
   after a reconnect — to this node after a restart, or to another after an
   address takeover. Whatever the name refers to **MUST** outlive the
   connection, so it is [RFC 7](rfc-7-namespace-metadata.md)'s or
   [RFC 14](rfc-14-open-state.md)'s, never the adapter's memory.

Everything else is the adapter's: what the protocol's specification alone
defines, kept per connection or session, and gone when they are.

The second question is not "must it survive a node failure". Much of what an
adapter holds is lost on a restart by decision — NFSv4.1 reply caches
([RFC 21 §3.2](rfc-21-nfs.md#3.2%20The%20reply%20cache%20is%20per%20session%2C%20in%20memory)), SMB sessions
([RFC 22 §4.3](rfc-22-smb.md#4.3%20Reconnect%20after%20a%20node%20is%20lost)) — and
that is right, because the protocol already tells the client to rebuild them:
`NFS4ERR_BADSESSION`, a new SMB session setup. The test is whether the client
holds a name for the thing. A client that holds a name it can never rebuild
must find the thing still there.

> decision: move a feature into an adapter only when both questions answer no,
> and say so in that protocol's RFC.

**Worked example.** Six details, placed by the two questions:

| Detail | Could the other protocol observe it? | Does the client present it back? | Lives in |
| --- | --- | --- | --- |
| alice-pc's deny-write on her container | yes — build01's NFSv3 write must be refused | — | the service ([RFC 14](rfc-14-open-state.md)) |
| a named stream `report.docx:summary` | yes — removing the file over NFS removes its streams | — | the service ([RFC 7](rfc-7-namespace-metadata.md)) |
| build01's exclusive create verifier | no | yes — the NFSv3 `CREATE` or NFSv4 `OPEN` is resent after a reconnect | the service ([RFC 7 §2.10](rfc-7-namespace-metadata.md#2.10%20Exclusive%20create)) |
| the cached reply in build01's slot 7, over NFSv4.1 | no | no — after node loss the client is told `NFS4ERR_BADSESSION` and opens a new session | the adapter, in memory |
| the 512 credits granted to alice-pc's connection | no | no — credits end with the connection | the adapter, in memory |
| the name `a:b` shown to SMB as `a` U+F022 `b` | no — NFS sees the stored name | no — the mapping is computed, nothing is held | the adapter's codec |

### 2.2 What an adapter may hold

An adapter **MAY** hold, in the memory of the node serving the connection, and
nothing else:

| Kind | Examples |
| --- | --- |
| Transport | listeners, connections, framing state, TLS or transport-encryption state |
| Security contexts | an RPCSEC_GSS context, an SMB session's keys, signing and encryption state, a handshake in progress |
| Flow control | NFSv4.1 slot tables, SMB credits, per-connection in-flight counts |
| Exactly-once state | the NFSv4.1 reply cache and slot sequence; SMB message IDs and the per-connection sequence window. SMB `ChannelSequence` and replay detection are the open's, checked at the primary ([RFC 22 §6.5](rfc-22-smb.md#6.5%20Replay)) |
| ID encodings | the wire form of a tree ID, a session ID, and the volatile half of an SMB `FileId`, held in the connection's or session's tables. A stateid, a `FileId`'s persistent half and a `READDIR` cookie are client-held names (§2.1): decoded statelessly, by `pkg/vfs`'s codecs ([RFC 17 §3.4](rfc-17-vfs.md#3.4%20IDs%20and%20their%20encodings)), into the service value they encode, with no table |
| Compound state | NFSv4 current and saved filehandles, SMB related-request chaining |
| Requests in progress | an SMB request answered `STATUS_PENDING` and re-driven ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)), a waiting lock's wire identity |

None of it is written to the metadata store, and none is replicated. Every ID
encoding held in a table **MUST** be reversible from that table, or refused
with the protocol's bad-ID error: an adapter never guesses which open a wire ID
meant. Whether a client-held name is stale or bad is the service's answer,
mapped by the error table (§4.5). A tree ID, session ID or `FileId` volatile
half is never reissued on its session while a held request (§4.6) names it, so
a re-drive that finds it gone answers the protocol's bad-ID error rather than
acting on another share or file.

An adapter **MUST NOT** hold a cache of anything the service returns — an
attribute, a permission decision, a lookup result, a directory listing — beyond
the request that read it. A cached attribute is the most common way one
protocol's client sees another's change late; the client's own caching rules
([RFC 21 §9.2](rfc-21-nfs.md#9.2%20Close-to-open%2C%20and%20what%20the%20server%20guarantees), RFC 22's leases) are the
only caching there is.

> ponytail: no adapter-side attribute cache. Every `GETATTR` and every reply's
> post-operation attributes reach the service. Add one, keyed by the file's
> `Version` and invalidated by the service's change stream, only when a profile
> on the reference box shows attribute reads at the primary limiting a
> metadata-heavy workload.

### 2.3 What an adapter may import

An adapter imports, of the core, `pkg/vfs`, its own public surface in
`pkg/adapter`, `pkg/resources`, `pkg/metrics` and `internal/tlsconfig`, and
nothing else. Its
packages **MUST** import only:

- the service's interface and value types ([RFC 17 §3](rfc-17-vfs.md#3.%20Interface)),
  and the neutral types it names — sign-in and principal spellings included,
  through the service's `Principals` area;
- the adapter's own codec, session and connection code;
- `core`, the shared adapter code of this RFC — listeners, connections, drain,
  pipeline, middleware (§2.5);
- `pkg/adapter` and `pkg/adapter/settings`, the contract, `Deps` and the
  settings (§2.5, §3.4);
- `pkg/resources`, RFC 24's budgets and pooled buffers, shared by every
  component (§6.8), and `pkg/metrics`, the registry `Deps` carries (§10);
- `internal/tlsconfig`, the shared certificate loading and reload (§5.5);
- the standard library, the tracing API `Deps.Tracer` names, and wire-format
  libraries that do no file I/O.

They **MUST NOT** import a metadata store, the open-state tables, the content
engine, the topology or routing code, the identity component — neither its
contract, `pkg/identity`, nor its server, `internal/identity`
([RFC 18 §2.6](rfc-18-identity.md#2.6%20Components%2C%20wiring%20and%20lifecycle));
the identity types an adapter names reach it as `pkg/vfs` aliases
([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)) — the configuration
store, the health package (liveness reaches an adapter as `Deps.Watch`, §3.7),
or another adapter. Two adapters that need the same helper — the ACL translation between a
security descriptor or an NFSv4 ACL and the neutral ACL
([RFC 19 §5.1](rfc-19-authorization.md#5.1%20One%20translation%2C%20two%20spellings)),
a time conversion — take it from the shared translation package,
`internal/adapter/translate` (§4.9), which any adapter package may import and
which itself imports only the standard library and `pkg/vfs`.

A test **MUST** enforce this list from the import graph, and fail naming the
package and the forbidden import (§7.1). A rule nobody checks drifts the first
week someone is in a hurry.

### 2.4 Protocol details that stay in the adapter

What both questions answer no to, listed so the line is not re-argued per
feature:

| Detail | Why it is the adapter's |
| --- | --- |
| Name presentation: names SMB cannot carry, invalid UTF-8 hidden ([RFC 22 §12.3](rfc-22-smb.md#12.3%20Names%20SMB%20cannot%20carry)) | a reversible mapping of a stored name; the stored name is the service's |
| NFSv4 owner strings `user@domain` | the encoding of an identity; the mapping is [RFC 18 §4.5](rfc-18-identity.md#4.5%20NFSv4%20owner%20strings)'s |
| Security descriptors and NFSv4 ACLs | spelled by the one shared translation ([RFC 19 §5.1](rfc-19-authorization.md#5.1%20One%20translation%2C%20two%20spellings)); what an ACL means, and what a set of one may hold, are RFC 19's |
| Attribute bitmaps, SMB information classes, `FSINFO` and volume replies | formatting what the service returned |
| `READDIR` and `QUERY_DIRECTORY` reply trimming to the client's buffer | the service resumes from a cursor ([RFC 17 §4.7](rfc-17-vfs.md#4.7%20Callable%20across%20the%20network)); fitting a reply is the protocol's |
| SMB control codes | each translated into one service call — copychunk to `Copy`, zero data to `Deallocate`, allocated ranges to `Seek` ([RFC 22 §10](rfc-22-smb.md#10.%20Control%20codes)) |
| IPC$ and its RPC services | an RPC endpoint calling `ListShares` and identity lookups; it reaches no file ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)) |
| Port mapper, MOUNT's empty `DUMP` | no file state: the port mapper is a sidecar (§3.5), `DUMP` an auxiliary service's answer ([RFC 21 §6.3](rfc-21-nfs.md#6.3%20MOUNT)) |

And what looks protocol-only but is not:

| Detail | Why it is the service's |
| --- | --- |
| `SETATTR` guarded by ctime | a compare-and-set: checked in the adapter it races the write it guards; the service takes the guard as an argument |
| Timestamp suspension (−1 / −2) | held with the open at the primary ([RFC 22](rfc-22-smb.md)) |
| Delete on close, DOS attributes | NFS observes them |
| A blocked lock's wait | the waiter is open state; only its wire answer is the adapter's ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)) |

**Adapters translate; open state decides.** Open state receives only neutral
requests and returns neutral results and errors. Every mapping from a protocol
to them and back — owner strings and verifiers, the stateid's wire layout and
`StateRef`, access and deny masks, grant levels, lock semantics into
`LockReq`, a neutral error into a status — is the adapter's, written down once
per protocol in [RFC 21 §11.4](rfc-21-nfs.md#11.4%20Open%20state) and [RFC 22 §16.4](rfc-22-smb.md#16.4%20Open%20state). Translation state
that must outlive a connection, a gateway or a primary — a setup call's
one-slot replay, a callback address, a restart-notice address — is in the
adapter's own format, stored durably in the record's opaque `Adapter` bytes
([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)): open state writes them in the step of the change they
belong to, only over the bytes the adapter last read, and never interprets
them. A write that lost the race is answered `ErrRecordChanged`, and the
adapter rereads and decides again.

**Across nodes.** The adapter translates on the gateway node holding the
connection; open state decides at the file's primary or the client's lease
owner ([RFC 14 §3.1](rfc-14-open-state.md#3.1%20Adapters%20translate%3B%20the%20table%20decides)).
Only neutral calls and `Adapter` bytes cross between them
([RFC 15 §4.3](rfc-15-topology.md#4.3%20The%20route%20envelope)):

- a read of `Adapter` bytes is forwarded, and a gateway's copy is never
  authoritative; a write passes the same fence as every other write;
- per-connection state — sessions, slots, keys — stays volatile on the
  gateway; only what a reconnect must find goes into `Adapter`;
- `Adapter` bytes are at most 4 KiB and begin with a version byte the adapter
  defines; a node that cannot read a version refuses the call with
  `ErrAdapterVersion` rather than misread it, and an adapter keeps reading
  every version it ever wrote, so a rolling upgrade mixes releases safely;
- a conflict between protocols is decided on neutral state, so each adapter
  translates only its own side.

### 2.5 Architecture and package layout

Implementing NFSv3, NFSv4.0–4.2, their auxiliary services and SMB 2.1–3.1.1 is large
enough without the layer around them adding to it. The design keeps that layer
thin with four rules:

1. **What is the same for every protocol is written once**, in one package,
   `core`: listeners, connections, the pipeline, the compound runner, held
   requests, the cross-cutting middleware, the error-table type. Pooled buffers
   are RFC 24's `pkg/resources`, shared beyond adapters (§6.8).
2. **What differs is small parts or data, never hooks into a base class.** A
   protocol supplies a framer, its implementations of a few pipeline stages
   (§4.7) and its operation tables; per-protocol policy — which operations exist in which
   version, which need a session, which may be held — is table columns.
3. **Protocol code is pure where it can be.** A protocol has one codec, pure
   and generated but for its header (§5.1); a handler is one function that makes one service call
   (§4.3) and never touches bytes. Neither holds a connection.
4. **An interface only where there are two implementations.** `vfs.Service`
   (the filesystem, the gateway, the fault wrapper, the null service), the authenticator (the
   local store, a domain), a protocol and its stages (NFS's RPC
   protocol, SMB), a sidecar (§3.5). One exception: `adapter.Adapter`, which
   `*core.Server` alone implements, since the node may not import the
   implementation under `internal/adapter/` and names the contract instead
   (§3.4). Everything else is a concrete type.

```mermaid
flowchart TB
  root["node.New — builds (RFC 23 §2.1)"]
  cp["node.Node — starts, reconciles, stops (RFC 23 §2.2)"]
  subgraph core["internal/adapter/core — written once"]
    direction LR
    srv["Server<br/>lifecycle · listeners · drain"]
    conn["Conn<br/>reader · writer · buffers"]
    pipe["pipeline<br/>stages · compound · hold"]
    mw["middleware<br/>the chain of §4.7"]
    srv --> conn --> pipe --> mw
  end
  subgraph proto["internal/adapter/nfs, smb — per protocol: stages, data, pure functions"]
    direction LR
    parts["stages<br/>Framer · Header · Router<br/>Security · Flow · Replay"]
    tables["tables: NFS one per program and version,<br/>NFSv4 one, SMB one<br/>rows · error table"]
    handlers["ops<br/>one file per operation:<br/>its structs and handler"]
    codecs["codec<br/>one per protocol, generated, pure"]
    cbs["Callbacks"]
    tables --> codecs & handlers
  end
  subgraph below["contracts the adapter calls"]
    direction LR
    svc["pkg/vfs — vfs.Service (RFC 17)"]
    translate["internal/adapter/translate"]
  end
  cp -- "nfs.New / smb.New (Deps)" --> core
  root --> cp
  cp -- "Start · Reconfigure · Stop" --> core
  side["internal/sidecar<br/>mDNS · WS-Discovery · port mapper<br/>rpcbind"]
  cp -- "Sync(serving adapters)" --> side
  core -- "calls stages · looks up rows" --> proto
  proto -- "service calls · handshakes" --> below
  svc -. "RecallGrant · Notify · LockWaitOver · Revoked" .-> cbs
```

**`internal/` and `pkg/`.** The rule is who may import it:

- **`pkg/`** holds contracts several components build against: `pkg/vfs`, the
  service interface and its value types (RFC 17), and `pkg/vfs/vfstest`, its
  in-memory service, fault wrapper and null service and the service's conformance
  suite (§7.2, §6.10, [RFC 17 §8](rfc-17-vfs.md#8.%20Conformance)). Nothing adapter-
  specific is in `pkg/` but `pkg/adapter` below.
- **`pkg/adapter/`** holds the adapter's public surface, as `pkg/vfs` holds
  the service's: the contract the node drives (`Adapter`, `State`, `Health`,
  `ConnInfo`, `Sidecar`, `Serving`, `Socket`), `Deps`, and the request span's
  trace ID (`StartRequestSpan`, `TraceIDFromContext`, §10.2), in `pkg/adapter`; the
  settings shapes, in the leaf `pkg/adapter/settings`; and one constructor per
  protocol, `pkg/adapter/nfs.New` and `pkg/adapter/smb.New`, each a call into
  its implementation. Both the node and `core` import the contract, and it
  imports nothing of the core but `pkg/vfs`, `pkg/metrics` and
  `pkg/resources`, so neither imports the other: declared in the node, the
  `Health` and `ConnInfo` that `core` returns would close a cycle from
  `node.New` through a protocol and `core` back to the node.
- **`internal/adapter/`** holds every line of implementation: `core`, each
  protocol, their codecs and stages. Only the two constructors in
  `pkg/adapter/nfs` and `pkg/adapter/smb` import a protocol's implementation.
  Beside them, a sidecar that speaks a protocol's encoding imports that
  protocol's `wire` (§3.5), and a test file outside `pkg/` and
  `internal/adapter/` may import any implementation, until a package of test
  helpers outside `internal/adapter/` imports one and non-test code imports
  that package (the import test's `decision:`). No other package under
  `pkg/`, its test files
  included, imports anything under `internal/adapter/`; the implementation
  imports `pkg/adapter` and `pkg/adapter/settings`, never a constructor
  package.

The import test of §7.1 checks both directions.

```text
pkg/vfs/                    the service interface (RFC 17)
pkg/vfs/vfstest/            the in-memory service, its fault wrapper, the null service
pkg/resources/              RFC 24's budgets and pooled buffers, shared by every component (§6.8)
pkg/adapter/                the public surface, as pkg/vfs is the service's:
  adapter.go                the contract the node drives: Adapter, State, Health, ConnInfo, ErrPortChanged, Sidecar, Serving, Socket (§3.4, §3.5)
  deps.go                   Deps, Loop (§3.4)
  traceid.go                StartRequestSpan, TraceIDFromContext: a request span's trace ID, for the root's ID generator and sampler (§10.2)
  settings/                 the settings shapes, their defaults and Settings (§3.6): a leaf
  nfs/  smb/                New: one public constructor each, a call into the implementation
internal/adapter/
  core/                     one package, a file per concern; imports no protocol:
    server.go               Server, Listener, NewServer: lifecycle, listeners, drain, health (§3); implements adapter.Adapter
    accept.go               the accept loop: the connection count and charge, the backoff, a lost listener, Deps.Watch (§3.2, §6.4)
    reconfigure.go          Reconfigure (§3.1, §3.6)
    conn.go                 Conn: Send, Established, Keep, Settings, Close, the teardown, the handshake and idle deadlines (§3.2, §4.7, §6.4)
    reader.go               the reader: the record cut and reserved, fragments, the frame deadline (§6.1, §6.4)
    writer.go               the writer: its bounded queue, gathered writes, the write deadline (§6.2)
    tcp.go                  the socket options, with tcp_linux.go and tcp_other.go (§6.7)
    protocol.go             Protocol, Framer, Stages: what a protocol plugs in (§4.7)
    pipeline.go             the stages, in §4.1's order
    dispatch.go             OpTable, Op, Invocation, Bind: operation code to handler (§4.2, §4.7)
    compound.go             the compound runner (§4.3)
    chain.go                the chain runner: chained messages in one record (§4.7)
    hold.go                 held and parked requests (§4.6, §4.7)
    middleware.go           the middleware chain (§4.7)
    metrics.go              the series core records (§10.1)
    errors.go               ErrorTable and its totality check (§4.5)
  translate/                ACL, access-mask, time and attribute translation: neutral types only
  gss/                      the wire side of authentication: Kerberos, NTLM and SPNEGO mechanisms, exchanges, per-request Identity (§4.4); test initiators. Secrets and directories are internal/identity's (RFC 18 §2.7)
  adaptertest/              import test; the leak check and a test server's Budgets; testproto/, the test-only protocol `core` is proven on (§7); per protocol, its scripted client (nfsclient/, smbclient/; §8.2) and its handler harness (nfsharness/, smbharness/)
  nfs/  smb/                one shape for both protocols:
    nfs.go | smb.go         New: builds the stages, handler sets and operation tables; returns *core.Server (NFS's adapter wraps it, §3.4)
    wire/                   the protocol's one codec, shared by every command (§5): record framing, the hand-written RPC or SMB2 header codec, the generated codecs' runtime, the generator (wire/gen/) and its output for shared body types; no file per command
    protocol/               the Protocol and its stages (§4.7): framer, header, router, security, flow, replay, session registry
    ops/                    the operation tables, one subpackage per table (§4.8): Handlers, table, errors; one file per operation, <cmd>.go, holding its request and reply structs and its handler; one generated codec_gen.go per package
                              nfs: v3/ v4/ mount/ nlm/ nsm/, and cb/: the callback program's structs, no Handlers and no table served   smb: one table for every dialect, ioctl/ one file per control code
    callbacks.go            Callbacks (§3.3)
    rpcclient/              nfs only: the calls the server makes on a connection it dials or by datagram, through Deps.DialClient (NLM's GRANTED, SM_NOTIFY, the port mapper's GETPORT)
  smb/dcerpc/               DCE/RPC over IPC$ pipes: NDR codecs, srvsvc, wkssvc, lsarpc; imports no SMB package (§3.1)
internal/sidecar/           the runner the node drives (§3.5); mdns/ wsd/ portmap/ rpcbind/: one package each
```

Golden vectors live with the codec that reads them, in each `wire/`'s
`testdata/golden/` as `.hex` files, cut from the reference captures with
`tshark` by `test/pcap-corpus/cut-golden.sh` when they are recorded, so
`adaptertest` holds no capture helper.

**Files are small.** One wire operation per file, `ops/<cmd>.go`: its request
and reply structs, tagged for the codec, and its handler, and nothing else;
nothing in it reads or writes a byte. Its row is one line of its table, its
error rows are in the one error table, and it has no codec file of its own.
Beside its operations, an `ops/` package may hold two shared files and no
others: `attrs.go`, the attribute structs its operations share (NFS's `fattr3`
and `fattr4`), and `types.go`, the body types two of its operations share. A
type two packages share is `wire`'s. A
non-test file **SHOULD** stay under 500 lines. The import test of §7.1 will
also list every adapter file over 800 lines, against a checked-in allowlist
that may only shrink, so the rule does not drift the first week someone is in
a hurry: the plan's deferral ledger holds the check, and its allowlist starts
with `core`'s `pipeline.go`, `hold.go` and `chain.go`.

**`wire` is pure, in both protocols.** `wire/` holds the shared codec pieces
and nothing else: record framing, the hand-written header codec, the generated
codecs' runtime, the generator and its output for shared body types (§5.1),
with no state, no I/O, no import
beyond the standard library and `pkg/resources`'s buffers, which the import
test checks (§7.1). The protocol's golden-vector suite and fuzz target are
there, one of each for every command (§5.4). What holds state — a GSS context,
a session, a credit window — is in `protocol/`, the protocol's stages.
The one exception to `wire`'s imports, beside its test files, which read their
vectors from files, is `<protocol>/wire/gen`, the generator, a main package in
no adapter's build: it reads its input files and writes its own, so it may
import `os`, and none of `io/ioutil`, `net` (but `net/netip`), `syscall` or
`plugin`, still from
the standard library alone.

> ponytail: a line count, not a complexity measure. A 500-line file of table
> rows is fine and a 300-line handler that composes is not; §4.3 and §7.2 catch
> the second. Replace the count with a per-function measure only if the
> allowlist stops shrinking.

**Patterns, and the ones deliberately not used.**

| Pattern | Where | Why here |
| --- | --- | --- |
| composition root, constructor injection | `New(Deps, Settings)` (§3.4) | every dependency visible in one struct; a test builds an adapter from in-memory implementations and fault wrappers ([RFC 29 §4.11](rfc-29-test-harness.md#4.11%20Test%20doubles)) |
| contract in its own package | `adapter.Adapter` in `pkg/adapter`; `vfs.Service` in `pkg/vfs` | the caller and the implementations import one package that imports neither; implementations return concrete types |
| table-driven dispatch, typed by generics | `Op`, `Bind`, `Row` (§4.7) | one row per operation; `Row` infers the request and reply types from the handler and takes the generated codec for them, so decoder, handler and encoder are type-checked together; versions are data (§4.8) |
| one generated codec per protocol | `wire/` (§5.1) | struct tags state the wire layout once, beside the handler; a generator, not reflection, writes the code, so the hot path pays for no lookup |
| small strategies, nil for the default | `Stages` (§4.7) | each stage is one job and one unit test; a protocol without replay or credits leaves that stage nil |
| middleware chain | `core` (§4.7) | cross-cutting work in one fixed order, written once |
| reference counting | `resources.Buf` (§6.8) | a buffer has several borrowers — the request, the service, the writer — and the last one frees it |
| plain settings struct | `Settings` (RFC 13) | validated once at `New`; no functional options for a value built in one place |

| Not used | Because |
| --- | --- |
| a service locator or registry handed to handlers | a handler reaching "the stores" through it is how the boundary leaked (Appendix B) |
| a base adapter type to embed and override | the shared part is a component the protocol is given, not a parent it inherits from |
| capabilities discovered by type assertion | a capability that silently does not exist passes every test; a stage is a field, present or nil |
| a worker pool | §6.6's ponytail |
| a package per concern inside `core` | the concerns call each other; one package with a file per concern has no import cycles to manage |


## 3. Common lifecycle

### 3.1 The adapter's states

Every adapter runs through the same four states, driven by the node
([RFC 23 §2.3](rfc-23-control-plane.md#2.3%20The%20node%20reconciles%3B%20it%20does%20not%20take%20orders)):

![The adapter's states — configured, serving, draining, stopped, with reconfigure looping on serving — and below them one connection's life: accept, negotiate, authenticate, serve with the pipeline per request, close](img/rfc20-lifecycle.svg)

- **configured** — settings validated ([RFC 13](rfc-13-configuration.md)), no
  socket open. A setting the adapter cannot apply **MUST** fail here, not at the
  first request.
- **serving** — listeners open, connections accepted. Start succeeds only once
  every configured listener is bound; a partial bind is a failed start, and
  closes what it opened. An empty `Addrs` is valid: `Start` binds nothing, and
  the adapter serves, ready, on no address until a `Reconfigure` adds one, as
  for a node that holds no floating address for now (§3.6). The node starts an
  adapter last, after its first reconcile has opened the shares and, in a
  cluster, it holds a node epoch
  ([RFC 23 §2.2](rfc-23-control-plane.md#2.2%20Start%20and%20stop)), so no
  request arrives before the service can answer it.
- **draining** — no new connection is accepted. Open connections are still
  read, and what a request does to state (§4.7's `Role`) decides whether it
  runs. A request that releases state the service is waiting on — a break or
  lease acknowledgement, `DELEGRETURN`, a callback reply, `CLOSE`, an unlock —
  or flushes it — the writes that flush a recalled cache — is served. So is one
  that sets a compound's context or only reads attributes (`SEQUENCE`, `PUTFH`,
  `GETATTR`, an NFSv4.0 `RENEW`), so the `CLOSE` or `DELEGRETURN` a client sends
  behind a `GETATTR` runs, and a client told the share moved can read
  `fs_locations`. Any other new request gets the drain's error: `ErrMoved` when
  the service names another gateway node the request's share can move to,
  `ErrDraining` when it names none (the only node stopping), answers an error,
  which counts as none, or the request names no filehandle. `core` asks the
  service's `MoveTarget`
  ([RFC 17](rfc-17-vfs.md)) for each request it refuses, about the handle the
  request names (§4.7's `Invocation.Handle`), so each share is judged on its
  own; until [RFC 15](rfc-15-topology.md)'s topology exists it answers none. A table maps `ErrMoved` to the protocol's move signal where
  the operation can carry one (`NFS4ERR_MOVED` with `fs_locations`,
  [RFC 21 §7.4](rfc-21-nfs.md#7.4%20Pseudo-filesystem%2C%20SECINFO%20and%20locations);
  Witness `CLIENT_MOVE` first, **(cluster)**, [RFC 22 §14](rfc-22-smb.md#14.%20Witness)), and
  both errors, everywhere else (NFSv3, MOUNT, NLM, SMB), to no reply: the
  client replays the request once it reconnects, elsewhere or to the node
  restarted, and on a continuously available share the application sees no
  failed handle. SMB, whose client spends a credit on every request, sends an
  interim `STATUS_PENDING` that grants the request's credits back and no final
  response, so the client can still send the releases and flushes the drain
  serves ([RFC 22 §16.5](rfc-22-smb.md#16.5%20Errors)). An NFSv4 `COMPOUND`
  with any operation the drain refuses with no reply runs none of them; one
  whose refusal has a reply (`NFS4ERR_MOVED`) runs to it and is answered there
  (§4.7).
  Requests already handed to the service run to their answer, and their
  replies are sent. A parked request (a waiting lock, a change notification)
  is cancelled as draining begins and answered as its table answers
  `ErrDraining`, asked of no `MoveTarget`, since the filehandles it named went
  with its record, or success if it took effect, so none waits for the
  deadline (§4.7's `Park`). Draining ends when none is left
  or at the drain deadline, whichever is first. The drain deadline is the
  earlier of `Stop`'s context deadline and `drain_timeout` from the drain's
  start; `drain_timeout` is at least the break deadline (35 s) plus the request
  deadline, so a request held on a break can finish.
- **stopped** — every connection closed, every connection's state dropped,
  `Disconnect` called for each SMB session that ended
  ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)). `Stop` returns once every
  connection's `OnClose` has returned, each under a context that ends at the
  request deadline (§4.7's `Stages.OnClose`), so at most 30 s past the drain
  deadline.

> decision: while draining, a request that sets a compound's context or only
> reads attributes is served though it ends no state. Linux sends `SEQUENCE`,
> `PUTFH` and a `GETATTR` before its `CLOSE` and `DELEGRETURN`, and an NFSv4.0
> client sends `RENEW` behind the `GETATTR` of `fs_locations`; refusing any of
> them would stop the release behind it or leave a moved client unable to find
> the share. None creates or changes open state; `SEQUENCE` and `RENEW` renew
> the client's lease, which keeps its state until it moves. Withdraw it if a client is found that sends
> such a compound to do new work.

> decision: a drain's refusal with no move signal, or no target, is no reply
> (over SMB, an interim with no final response), not an error. An error is final to the application; an unanswered request is
> replayed after the reconnect, which a continuously available handle
> survives. A parked request ended by the drain is answered the same way, so
> one parked just before the drain and one that reaches `Park` after it end
> alike. The ceiling: when the only node stops, an SMB open that is not
> persistent, as on a share that is not continuously available, does not
> survive the restart
> ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)),
> so a write refused through it and replayed after finds no open, and its data
> is lost, not delayed, unless the client opens the file again by name, as the
> Linux client does (§7.5's drain row). Withdraw it if a client is found that gives up on an unanswered
> request rather than reconnecting.

A request still running at the drain deadline is abandoned: its context is
cancelled, its reply is not sent, and the client retries as after a lost reply.
The adapter **MUST NOT** answer it with an error the client would treat as
final, since the service may still apply it. An NFSv3 or NFSv4.0 retry
carries the same request ID, but meets the service's dedup
([RFC 17 §4.7](rfc-17-vfs.md#4.7%20Callable%20across%20the%20network)) only
where the gateway forwarded the call, in a cluster; on one node exactly-once is lost
for it, as for an NFSv4.1 or SMB retry, which carries a new ID. Exactly-once
is lost for abandoned requests as on a node loss
([RFC 21 §3.2](rfc-21-nfs.md#3.2%20The%20reply%20cache%20is%20per%20session%2C%20in%20memory)),
except where [RFC 22 §6.5](rfc-22-smb.md#6.5%20Replay)'s open-state replay
rules apply.

**Reconfigure** adds or removes listeners without a restart. Removing an
address closes its listener and every connection accepted on it — exactly what
a namespace move's release asks of an adapter
([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks), [RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step)) — and
leaves the others serving. It returns once the removed listeners are closed
and their connections torn down, so the node's `Sync` after it (§3.5)
advertises nothing stale. While configured it binds nothing and
replaces the settings `Start` will bind; while draining or stopped, or once
a `Stop` has begun, it is refused.

**Other transitions.** `Stop` on a configured adapter moves it to stopped,
with nothing to drain. `Start` from any state but configured is refused with an
error naming the state.

**Auxiliary services are part of their adapter.** An auxiliary service
answers client requests beside the adapter's main protocol. Today they are
NFS's: MOUNT, NLM and NSM, each an ONC RPC program
([RFC 21 §2.1](rfc-21-nfs.md#2.1%20Versions%20served)). Nothing in `core`
assumes RPC: a service on another transport — HTTP, say — is another
`Protocol` (§4.7) on a listener of the same adapter.

- **It belongs to one adapter**, because it shares that adapter's state: an NLM
  lock names an NFS file handle, and NSM is how NLM learns a host restarted.
  Something that serves several adapters, or none of their requests, is a
  sidecar (§3.5).
- **It runs through the same pipeline**, with its own `Protocol` or its own
  operation tables on the main one — NFS's auxiliary services are tables on
  the same RPC protocol, routed by program number — and under the same handler
  rules and tests.
- **It starts with the adapter, all or none**: one that cannot bind its listener
  fails the adapter's start, and it stops with it.
- A datagram listener — NLM and NSM over UDP while §11's question 3 stands —
  reads into a bounded queue and drops a datagram that arrives at a full one:
  the client retries. Each datagram queued is a `Conn` of one record, replied
  to from its destination address (§4.7's `Listener`).

**`IPC$` is SMB's, and its RPC is kept separable.** Share enumeration and
name lookups from Windows — srvsvc's `NetShareEnum`, lsarpc's SID and name
lookups — are DCE/RPC (MS-RPCE) carried over SMB named pipes: a tree connect to
`IPC$`, a `CREATE` of the pipe, then `WRITE`, `READ` or a pipe-transceive
`IOCTL`. It shares only a name with NFS's ONC RPC, and no NFS client uses it,
so it stays under the SMB adapter, behind two seams:

- **SMB sees a pipe as a byte stream.** The SMB handlers move bytes in and
  out of an open pipe and know nothing of DCE/RPC; `smb/dcerpc/` imports no
  SMB package.
- **Its services are handlers like any other.** Each interface is an
  `OpTable` keyed by opnum (§4.7), each operation one service call —
  `NetShareEnum` to `ListShares`, a lookup to the identity interface — under
  the same rules and tests as every other handler (§4.3, §7.2).

> decision: DCE/RPC is served over `IPC$` only, never on its own TCP port
> through an endpoint mapper. The Windows clients this serves enumerate shares
> and look up names over the pipe. Were a client found that needs the TCP
> transport, it is a new `Protocol` over the same `dcerpc` package, which does
> not change.

What runs beside an adapter but reaches no service and holds no client
state — discovery, the port mapper — is a sidecar (§3.5). NSM's restart notice
is not: it reads client state, the hosts that held locks, and is sent per
shard grace ([RFC 21 §6.2](rfc-21-nfs.md#6.2%20NSM)), so it stays with the NFS
adapter.

**Health** is §3.7's. **Which settings are live** is §3.6's.

### 3.2 A connection's lifecycle

The lower half of the drawing above:

1. **accept** — the connection is charged its fixed cost to the node's
   connection-state pool and counted against the node's connection limit and
   its address's quarter of it (§6.4,
   [RFC 24 §4.4](rfc-24-resources.md#4.4%20Connections)); past any of them, the
   connection is closed at once, before any byte is read.
2. **negotiate** — the protocol's version or dialect exchange. Requests other
   than the negotiation are refused as the protocol says until it completes.
3. **authenticate** — the protocol's security handshake (§4.4). NFS's
   per-request credentials make this a per-request step for AUTH_SYS and a
   context setup for RPCSEC_GSS; SMB's is per session.
4. **serve** — the request pipeline of §4.
5. **close** — by the client, by an idle timeout, by a protocol violation, by a
   drain, or by a reconfigure that removes its listen address, as a namespace
   move's release does (§3.1, §3.3). Closing cancels the context of
   every request still in progress on the connection, drops the connection's
   state, and, for the last channel of an SMB session, calls `Disconnect`, with
   `Last` and the node entry's latest `Gen` when it was the node's last session
   of the client, repeating it within `OnClose`'s 30 s (§4.7); a newer `Gen` it
   returns is stored and the decision taken again, and `ErrStaleClient` counts
   as success. A `Connect` still in flight when its connection closes takes the
   same decision when it returns, and sends that `Disconnect` itself
   ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)).

   **A `Disconnect` that keeps failing goes to the node.** Every `Disconnect`
   still failing 30 s from the close, the one after a `Connect` in flight
   included, is handed to the node's retrier, `Deps.Retry` (§3.4), outside
   `Stop`, which repeats it after a backoff from 1 s doubling to 30 s until it
   succeeds or the client record is released (`ErrStaleClient`). A newer `Gen`
   it returns is decided again as above while its adapter serves; once its
   adapter has stopped, a newer `Gen` ends the repeats, since a `Connect` since
   then lists a session another adapter holds, whose registry the stopped one
   cannot read. So `Stop` stays bounded, and a primary that does not answer
   still closes its share of the session, its durable opens' `Timeout` started
   while the node's lease is live, as RFC 14 §2.1 requires. The node stops
   `Retry` after its adapters
   ([RFC 23 §2.2](rfc-23-control-plane.md#2.2%20Start%20and%20stop)), dropping
   any `Disconnect` it still holds: **(cluster)** the primaries then time that
   node's sessions' opens as disconnected from its node lease's lapse
   ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)),
   and its entry, listed under an older node epoch than its next start's, counts
   as absent (RFC 14 §2.1). **(single node)** the restart releases them the
   same way: a process that restarted acquires a new node epoch
   (RFC 11 §3.1), and an entry listed under the older one counts as absent
   (RFC 14 §2.1). The retrier holds one such call per client record per
   adapter. An NFSv4 client's newer `Disconnect` replaces the one it holds. An
   SMB client's joins those it holds, sent in the order their sessions ended:
   each closes the opens of a session of its own, and is charged to the
   connection-state pool until the service has taken it
   ([RFC 24 §4.5](rfc-24-resources.md#4.5%20Sessions%20and%20reply%20caches)).

The service learns of a client at the protocol's own moment
([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations) `Connect`) — not at accept, since
an NFS client's identity spans connections and an SMB client's spans sessions.
A connection is the adapter's; a client is the service's.

**Cleanup comes before reconnect, and blocks only the session it is for.** A
closing connection's cleanup — `Disconnect` for each session whose last channel
it was, its ID tables dropped — completes before a reconnect of the same session
is served on another connection, so the reconnect never meets half-ended state.
The wait is keyed by the session: one client's slow cleanup never delays another
client's setup.
A reconnect does not wait for a `Disconnect` handed to `Retry`: its `Connect`
raises the entry's `Gen`, and the retrier's next attempt returns it and stops
(RFC 14 §2.1).

### 3.3 Callbacks are the adapter's to deliver

Almost everything an adapter does is a client asking and the service answering.
A **callback** is the other direction: the service needs a client to do
something the client did not ask about, and only the adapter knows how to reach
it. The service never imports an adapter, so at `Connect` the adapter hands it
a `Callbacks` value for that client
([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)), and the service calls up
through it.

| Callback | Why the service calls it | SMB on the wire | NFS on the wire |
| --- | --- | --- | --- |
| `RecallGrant` | alice-pc holds a read-write-handle lease on `report.docx`; build01 writes the file over NFSv3. The lease must be broken before the write | lease break notification on the session holding alice's open, which the service names; with every open disconnected, on one of this node's sessions of alice-pc signed in as an opener, which the adapter picks | `CB_RECALL` on the NFSv4.1 back channel |
| `Notify` | Explorer watches `projects/`; build01 creates a file in it | `CHANGE_NOTIFY` response to the request alice-pc left pending | `CB_NOTIFY` (NFSv4.1, optional) |
| `LockWaitOver` | build01 waits for a lock alice-pc holds; alice-pc unlocks | the pending `LOCK` request finally answered | `NLMPROC4_GRANTED` RPC to build01's lock manager |
| `RecallAny` | build01 reaches 4096 delegations at one primary | nothing: SMB has no such request | `CB_RECALL_ANY` keeping 2048, on NFSv4.1 only |
| `Revoked` | build01's lease expired, an administrator revoked its client, the share was removed or moved | pending requests answered with the protocol's error; a removed or moved share's trees ended | same, by the protocol's own errors |

Each protocol implements the interface once, on a small per-client value that
knows the client's connection or host and nothing about files. An SMB break
goes to the session the service names; only when every open of the grant is
disconnected does the service name none, and the adapter then picks one of its
own sessions of the client signed in now as one of the openers, or sends
nothing ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)):

```go
// smbCallbacks is what the SMB adapter registers at Connect for one client.
type smbCallbacks struct {
	client   atomic.Uint64   // the vfs.ClientID Connect answers, zero until then
	sessions *protocol.Table // this node's sessions: each one's principal, its channels' writers, its pending requests
}

func (c *smbCallbacks) RecallGrant(ctx context.Context, s vfs.SessionRef, openers []vfs.Principal, g vfs.CachingGrant, h vfs.Handle, to vfs.GrantKind) (bool, error) {
	if s == (vfs.SessionRef{}) {
		sess, ok := c.sessions.SignedInAs(vfs.ClientID(c.client.Load()), openers) // every open is disconnected: a session of the client signed in now as an opener
		if !ok {
			return false, nil // none on this node: nothing sent, not an error
		}
		return c.send(ctx, sess, g, to)
	}
	sess, ok := c.sessions.Get(s)
	if !ok {
		return false, protocol.ErrGone // ended since the service picked it: an error, as no live channel is
	}
	return c.send(ctx, sess, g, to)
}

func (c *smbCallbacks) send(ctx context.Context, sess *protocol.Session, g vfs.CachingGrant, to vfs.GrantKind) (bool, error) {
	msg := wire.LeaseBreak{Key: leaseKey(g), NewState: leaseState(to)}
	if err := sess.Notify(ctx, &msg); err != nil { // encoded and queued on a live channel's writer (§6.2); none live is an error
		return false, err
	}
	return true, nil
}
```

The callback returns once the message is queued — never after the client's
acknowledgement, which arrives later as an ordinary request (`AckRecall`,
`DELEGRETURN`). `core` does the sending; each protocol
reaches the client its own way:

- **SMB and NFSv4.1** send on a connection the client opened: a lease break or
  change notification on a channel of the SMB session, `CB_RECALL` on the
  NFSv4.1 back channel
  ([RFC 21 §3.4](rfc-21-nfs.md#3.4%20The%20back%20channel%20and%20where%20callbacks%20go)).
  The callback is encoded and sent on that connection's writer (§6.2); a client
  with no such connection live is a callback that failed.
- **NLM** callbacks — `NLMPROC4_GRANTED`, `NLMPROC4_GRANTED_MSG`, the `NLMPROC4_*_RES` replies —
  are RPCs the server makes to the host's own NLM service, not replies on the
  connection that carried the request, which may have closed since. The adapter
  connects out to the host, from the floating address the host used
  ([RFC 21 §6.1](rfc-21-nfs.md#6.1%20NLM)), its port looked up through the
  host's port mapper (`GETPORT` for NLM version 4 over TCP), and keeps one
  connection per host while that host has a grant or reply to send, closing it
  after. NSM's `SM_NOTIFY` goes out from the floating address too, but by UDP,
  as statd listens for it ([RFC 21 §6.2](rfc-21-nfs.md#6.2%20NSM)):
  `DialClient` over `"udp"` (§3.4), to the port the host's port mapper names
  for NSM version 1 over UDP, and no connection is kept. A host it cannot
  reach is a callback that failed.
- **NFSv4.0** has no callback path: none is ever opened
  ([RFC 21 §4.1](rfc-21-nfs.md#4.1%20SETCLIENTID%20and%20the%20callback%20path)).

A callback **MUST** return within its context's deadline whether or not the
client answers; the service handles a failed callback as the client not
answering.

`Revoked` is the adapter's prompt to answer what it holds pending on the
revoked state — a waiting lock, an outstanding notification, a held request —
with the protocol's error.

**A share removed or moved** arrives as `RevokedShare`, its `Moved` set when the
share moved, and its `Addr` when the move also names an address
([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)). The adapter answers every
request it holds on the share's state; over SMB, a removed share's trees, and a
moved share's reached through any other address, are ended
`STATUS_NETWORK_NAME_DELETED`; for a moved continuously available share, every
connection carrying a tree of it is closed instead, so the client's reconnect
runs ([RFC 22 §6.3](rfc-22-smb.md#6.3%20Breaks)). The
address itself is not the callback's: the node's reconfigure
removes it, which closes its listener and every connection on it (§3.1,
[RFC 23 §3.4](rfc-23-control-plane.md#3.4%20Adapters)), so no NFS call there is
answered stale and a hard mount retries until the client reaches the new owner
([RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step)).

### 3.4 Interface

Signatures are indicative; the obligations are normative. Two surfaces: what
the node drives, here, and what a protocol plugs into `core` (§4.7).

The interface the node drives is in `pkg/adapter`, which both the node and
`core` import (§2.5):

```go
package adapter // pkg/adapter

// Adapter is what the node moves through RFC 20 §3.1's states. *core.Server
// implements it for every protocol; NFS's adapter embeds it and wraps
// Reconfigure to load its TLS certificates first (§3.6).
type Adapter interface {
	// Start moves configured to serving: every listener bound, or none, and
	// the error names what failed. Start from any other state is refused with
	// an error naming it: a stopped adapter is never started again, and the
	// node builds a new one with New.
	Start(ctx context.Context) error

	// Reconfigure adds and removes listeners and applies live settings to
	// connections set up after it returns (§3.1). s is the adapter's own
	// protocol's shape, settings.NFS or settings.SMB; the other protocol's is
	// refused with an error (§3.6). Every adapter setting is live but `port`,
	// which never reaches Reconfigure: the node builds a new adapter (§3.6),
	// and a changed port is refused with ErrPortChanged. It returns once the
	// removed addresses' listeners are closed and their connections torn
	// down. While configured it binds nothing and replaces what Start will
	// bind; while draining or stopped, or once a Stop has begun, it is
	// refused.
	Reconfigure(ctx context.Context, s settings.Settings) error

	// Stop moves serving to draining to stopped, and configured to stopped.
	// The drain deadline is the earlier of ctx's deadline and drain_timeout;
	// requests still running at it are abandoned (§3.1). A request
	// refused while draining gets ErrMoved when the service names another
	// gateway node for its share (RFC 15 §5.3), as RFC 21 §7.4's
	// fs_locations does, and ErrDraining otherwise; core asks the service's
	// MoveTarget per request (§3.1). Stop returns once every connection's
	// OnClose has returned, at most 30 s past the drain deadline (§4.7); a
	// Disconnect still failing then is Deps.Retry's, which Stop does not wait
	// for (§3.2). It is idempotent: a second call returns once the adapter is
	// stopped.
	Stop(ctx context.Context) error

	// Addrs is every address each listener is bound on now, by service and
	// network, in a fresh map the caller owns, slices included: each address
	// as the settings name it, its port the one bound, so a port of 0 is
	// resolved and a wildcard such as 0.0.0.0 is reported as itself, never as
	// the [::] its socket reports; an address Reconfigure added included and
	// one it removed gone. It is empty before Start, after Stop, and while
	// serving on an empty Addrs (§3.1). The node builds each Serving from it
	// (§3.5).
	Addrs() map[Socket][]netip.AddrPort

	// Health is ready when serving with no condition raised; configured and
	// draining report not ready (RFC 25 §3.6).
	Health() Health

	// Connections lists the connections open now, for the API's client
	// list. It is read from core's connection registry, which protocol
	// code writes only to set a connection's Session text (§4.7). A
	// connection is listed from its accept, before its first byte is read,
	// until its teardown ends, before its socket is closed.
	Connections() iter.Seq[ConnInfo]
}

// State is one of §3.1's states. Its String is "configured", "serving",
// "draining" or "stopped".
type State uint8

func (s State) String() string

const (
	StateConfigured State = iota
	StateServing
	StateDraining
	StateStopped
)

// Health is what the node reads for readiness and its conditions (§3.7).
type Health struct {
	State      State
	Conditions []string // §3.7's conditions this adapter raises now, by name: adapter_listener_lost
	Lost       []netip.AddrPort // the lost listeners' addresses, once adapter_listener_lost is raised (§3.7); empty otherwise
}

// Ready is serving with no condition raised.
func (h Health) Ready() bool

// ConnInfo is one open connection.
type ConnInfo struct {
	Protocol string         // the first service its listener names (§4.7's Listener): "nfs", "smb"
	Remote   netip.AddrPort // the client's address
	// Session names the protocol's sessions the connection carries, as text,
	// set through Conn.SetSession (§4.7); empty where none.
	Session string
	Since   time.Time // accepted at
}

// ErrPortChanged is what Reconfigure refuses a changed port with (§3.6).
var ErrPortChanged = errors.New("adapter: port changed")
```

What an adapter is built from:

```go
package adapter // pkg/adapter

// Deps is what an adapter is handed by node.New. It builds no other component (RFC 23 §2.1).
// A field is an interface where it has two implementations, a concrete type
// where it has one. Only VFS and Budgets, its Conns included, are required,
// and New refuses a missing one by name; every other field has a working
// zero value.
type Deps struct {
	VFS     vfs.Service         // RFC 17: the only dependency on the core (§2.3): files, clients, sign-in and principal spellings; the filesystem or the gateway, and the adapter cannot tell which (RFC 17 §2)
	Budgets *resources.Budgets  // RFC 24 §2.5 (pkg/resources): the four budgets on the request path, receive, reply, connection state and hold, and the node's connection count (§3.6)
	Metrics *metrics.Registry   // RFC 25 §8.2; nil registers nothing
	Tracer  trace.Tracer        // RFC 25 §8.1: spans; nil is the no-op tracer
	Logger  *slog.Logger        // nil discards
	// SampleRatio is RFC 25 §6.3's tracing.sample_ratio, which the root passes
	// beside Tracer, and 0 while tracing.endpoint is unset (RFC 25 §8.1); both
	// settings take a restart (RFC 13). The adapter samples a request on the
	// trace ID it draws and opens spans only for one it sampled (§10.2). 0
	// samples none.
	SampleRatio float64
	// TraceIDs draws each request's trace ID (§10.2). nil draws from
	// math/rand/v2's global source; a test passes its own (RFC 29 §4.11).
	// No caller passes a source fed by a request's bytes. Every request
	// calls it, concurrently, so it is safe for concurrent use: a test's
	// source over a *rand.Rand, which takes no lock, holds a mutex.
	TraceIDs func() trace.TraceID
	// Watch registers a loop with the node's liveness watchdog (RFC 25 §3.5)
	// and returns it: Turn reports a pass, Idle a wait with nothing to do (an
	// accept loop at its accept deadline), Close unregisters it at unbind.
	// RFC 25's health loop satisfies Loop as it is. nil watches nothing. An
	// accept loop names itself "accept <services> on <address>", the services
	// its listener serves and the address it is bound to.
	Watch func(loop string) Loop
	// DialClient opens a connection back to a client, for a callback (NLM's
	// GRANTED over "tcp", NSM's SM_NOTIFY over "udp"), from the local address
	// the client reached, so a floating address keeps working after a
	// takeover (§3.3). network is "tcp" or "udp". nil is a net.Dialer bound to
	// that address, dialing network; a test supplies one returning a pipe.
	DialClient func(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error)
	// Listen opens the socket each bind names, network "tcp4" or "tcp6" at
	// addr. nil opens it with §6.7's keepalive; one a caller supplies
	// replaces that opener whole. No caller in production supplies one; a
	// test hands back a listener it already holds, so no other socket takes
	// the port between its pick and the bind.
	Listen func(ctx context.Context, network, addr string) (net.Listener, error)
	// Retry is the node's retrier, which outlives the adapter: it repeats
	// call after a backoff from 1 s doubling to 30 s until call returns nil.
	// An adapter hands it a Disconnect still failing 30 s from its
	// connection's close, whose call returns nil once it succeeds, once the
	// client record is released, or, after the adapter has stopped, once it
	// returns a newer Gen (§3.2, RFC 14 §2.1). The node stops it after its
	// adapters (RFC 23 §2.2). nil drops the call.
	Retry func(call func(ctx context.Context) error)
	// Server is the node's identity for a protocol that names its server:
	// Installation is the installation's ID, the same on every node
	// (RFC 16 §2.3's Installation.ID), and Node is this node's ID, the bytes
	// of its NodeID (RFC 23 §2.1; a UUID, RFC 13 §2.2, from the bootstrap).
	// Both are constant for the adapter's life, and node.New fills them at
	// build from the store and the bootstrap, so no service call carries them.
	// NFS builds its server owner and scope from them (RFC 21 §3.3), and SMB
	// answers the installation's ID as its ServerGuid (RFC 22 §3.1); an
	// adapter that names no server ignores it.
	Server struct {
		Installation [16]byte
		Node         [16]byte
	}
	// NodeEpoch returns the node's current epoch (RFC 11 §3.1). SMB names a
	// session by node, node epoch and session ID (RFC 22 §4.3), and NFSv4.1
	// puts the same epoch in a forwarded request's ID (RFC 21 §11.2): each
	// reads it as it creates a session and keeps that value for the session's
	// life, and reads it again to list a node at a new epoch (RFC 14 §2.1).
	// It is a function, not a field, since a cluster node's epoch can rise
	// without a restart. node.New always fills it. nil reads as zero, which
	// only a test leaves: sessions of two processes would then share names.
	// An adapter whose sessions name no node epoch ignores it.
	NodeEpoch func() uint64
	// Clock is the node's time, which a credential's end is judged on: an
	// RPCSEC_GSS context's ticket and each request's expired credential
	// (§4.4 step 2). nil is the host's. An adapter's timers and deadlines run
	// on the host's whatever Clock is.
	Clock Clock
}

// Clock is a source of the current time: the node's.
type Clock interface{ Now() time.Time }

// Loop is one watched loop (RFC 25 §3.5).
type Loop interface {
	Turn()
	Idle()
	Close()
}

// StartRequestSpan opens the span of a request the adapter sampled, with t,
// under ctx carrying id, the trace ID the adapter drew, which the root's ID
// generator gives that span (§10.2, RFC 25 §8.1). It passes
// trace.WithNewRoot(), since the tracing SDK asks the generator only for a
// span with no parent: a span already in ctx would give its own trace ID and
// drop id and the adapter's decision. It returns the span's context built on
// ctx, which does not carry id, so a root opened under it later draws an ID
// of its own. The setter of id is unexported: no other call can hand a
// context the ID.
func StartRequestSpan(ctx context.Context, t trace.Tracer, id trace.TraceID, name string) (context.Context, trace.Span)
func TraceIDFromContext(ctx context.Context) (trace.TraceID, bool) // the ID StartRequestSpan opens its span under; false in any other context, the one it returns included
```

Each protocol has one public constructor. It validates the settings, builds its
stages and operation tables, and opens nothing; it returns the contract, and
the `*core.Server` behind it stays internal. SMB's constructor returns core's
server as it is. NFS's adapter embeds it and wraps its `Reconfigure`, so the
certificate files load before a settings change applies (§3.6, RFC 21 §2.2):

```go
func nfs.New(d adapter.Deps, s settings.NFS) (adapter.Adapter, error) // pkg/adapter/nfs; configured
func smb.New(d adapter.Deps, s settings.SMB) (adapter.Adapter, error) // pkg/adapter/smb
```

`New` fails on a setting the adapter cannot apply, so the failure is at
configured, not at the first request (§3.1). Settings arrive in exactly two
places: `New`, which takes its protocol's shape, and `Reconfigure`, which takes
`settings.Settings`, which `settings.NFS` and `settings.SMB` implement (§3.6).


### 3.5 Sidecars

A **sidecar** runs beside one or more adapters, reaches no service and holds
no client state: it tells clients where an adapter is, or that something
happened. It may answer queries — mDNS and the port mapper do — but never about
a file. Each is tied to the adapters it serves:

| Sidecar | Runs while | Does |
| --- | --- | --- |
| mDNS advertiser | `nfs` or `smb` is serving | one responder per node, advertising `_nfs._tcp` and `_smb._tcp` for whichever of them is serving |
| WS-Discovery responder | `smb` is serving | answers Windows network-browse probes |
| port mapper | `nfs` is serving, on a host without its own rpcbind | answers `GETPORT` over UDP and TCP, on `sidecars.portmap.port` ([RFC 13 Appendix B](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings)), with the ports of NFS and its auxiliary services |
| system rpcbind registration | `nfs` is serving, on a host that runs its own rpcbind | registers the NFS auxiliary services' ports, and unregisters them before the adapter drains |

The node runs sidecars, not an adapter: it already knows which adapters are
serving, and a sidecar that serves both protocols belongs to neither. What it
drives is in the same contract package:

```go
package adapter // pkg/adapter

// Sidecar runs beside adapters, reaches no service and holds no client state.
type Sidecar interface {
	Name() string       // "mdns", "wsd", "portmap", "rpcbind": for logs and health
	Adapters() []string // the adapters it serves: {"nfs"}, {"smb"}, {"nfs", "smb"}
	// Sync is called with those of Adapters now serving, whenever that set or
	// their listeners change, and with none to stop. It returns once the
	// sidecar matches, and is idempotent.
	Sync(ctx context.Context, serving []Serving) error
}

// Serving is one adapter as a sidecar sees it: what to advertise or answer.
type Serving struct {
	Adapter   string                      // "nfs"
	Listeners map[Socket][]netip.AddrPort
}

// Socket is one service on one network: the key its bound addresses share. A
// service served over TCP and UDP, as NLM and NSM are, is two Sockets.
type Socket struct {
	Service string // "nfs", "mount", "nlm", "nsm", "smb"
	Network string // "tcp" or "udp"
}
```

> decision: `Listeners` holds every bound address of each service and network,
> because one key per service loses two things a sidecar must answer: a service
> bound on several of `Addrs` (a taken-over address included), and NLM and NSM,
> served over both TCP and UDP, which the port mapper answers per protocol.
> rpcbind registers per program and netid, and DNS-SD advertises every address
> of a host; withdraw the slice if a sidecar is found that can advertise only
> one address per service. A listener that carries several services on one
> port, as NFS's carries NFS, MOUNT, NLM and NSM, is one key per service (§4.7).

- **Order.** The node builds each `Serving` from the adapter's `Addrs` (§3.4).
  It calls `Sync` after the adapter is serving, before a `Reconfigure` that
  removes an address (that address left out), again after every `Reconfigure`
  returns, whatever it returned, and before the adapter starts draining. So
  nothing is advertised that cannot be reached, and an advertisement is
  withdrawn while the adapter still answers.
- **A failing sidecar fails only itself.** It raises `sidecar_failed` naming it
  (§3.7); the adapters keep serving. A client that cannot find the server by
  discovery can still be given its address. The node calls a failed sidecar's
  `Sync` again with the last set it was to be synced with, after a backoff from
  1 s doubling to 30 s, until one succeeds, and `sidecar_failed` names it until
  then.
- **Enabled is a live setting** of each sidecar
  ([RFC 13](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings)):
  a disabled one is synced with the empty set.
- Sidecars are built by `node.New`, one package each under
  `internal/sidecar/`, and import no adapter; one that speaks a protocol's
  encoding, as the port mapper speaks XDR, imports that protocol's `wire`
  package, which is pure (§2.5). One is tested by calling `Sync` with each set
  and asserting what it advertises, answers or sends.

**Auxiliary service or sidecar.** One question decides:

| | Auxiliary service (§3.1) | Sidecar |
| --- | --- | --- |
| Reaches the service, or holds client state the adapter's protocol depends on? | yes | no |
| Belongs to | one adapter, built by its `New` | the node, built by `node.New` |
| Runs through | the adapter's pipeline, stages and operation tables | its own code |
| Serves | its one adapter | one adapter or several |
| If it fails | the adapter fails to start | it alone, `sidecar_failed` (§3.7) |
| Today | MOUNT, NLM, NSM | mDNS, WS-Discovery, port mapper, rpcbind registration |

> decision: two kinds, not one. Folded into one "companion", every rule above
> becomes a flag whose two values behave oppositely — who builds it, whether its
> failure stops the adapter, whether it may reach the service — and every
> reader of the code has to find the flag. In the code only `Sidecar` is a type;
> an auxiliary service is no type at all, only more operation tables on its
> adapter's `core.Server`. Revisit if a third kind appears that fits neither.

### 3.6 Changing settings while serving

An operator changes an adapter through the management API, and the API never
calls the adapter: it writes a record, and each node it concerns applies the
difference
([RFC 23 §2.3](rfc-23-control-plane.md#2.3%20The%20node%20reconciles%3B%20it%20does%20not%20take%20orders)):

```mermaid
sequenceDiagram
  participant O as dfsctl → API
  participant M as records (metadata store)
  participant R as node (reconcile)
  participant A as adapter (*core.Server)
  participant S as sidecars
  O->>M: PATCH /adapters/smb — new settings, generation G
  R->>M: reads the settings generation once a second
  R->>R: running vs desired: what changed, and is it live?
  alt live setting
    opt it removes an address
      R->>S: Sync(serving, without the removed addresses)
    end
    R->>A: Reconfigure(ctx, settings at G)
  else restart-class setting
    R->>A: New, then Stop (drain) the old and Start the new, this adapter only
  end
  R->>S: Sync(serving adapters)
  R->>M: node status: G applied, or refused with the error
```

Four kinds of change, and only two reach the adapter:

| Kind | Examples | Takes effect | By |
| --- | --- | --- | --- |
| share policy | its grants, read-only, netgroups | the next request | the service, which reads the share list by version per request ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)); no adapter is touched |
| share encryption requirement | encryption required | the next tree connect; a tree holds the flag it connected with for its life | the service, at `TreeConnect` |
| live adapter setting | NFS version range, SMB dialect range, idle timeout | connections and sessions set up afterwards | `Reconfigure` |
| restart-class adapter setting | `port` alone; every other adapter row of [RFC 13](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings)'s table is live (below) | after that adapter alone drains and starts | `New`, then the old one's `Stop` and the new one's `Start` ([RFC 23 §2.3](rfc-23-control-plane.md#2.3%20The%20node%20reconciles%3B%20it%20does%20not%20take%20orders)) |

`connection_limit` is a node's, not an adapter's, so it is no field of the
shapes below. The node keeps one count of every adapter's connections,
`Deps.Budgets.Conns`
([RFC 24 §2.5](rfc-24-resources.md#2.5%20Memory%20is%20reserved%20before%20it%20is%20used)),
and sets its limit when the setting changes, live for connections accepted
afterwards; each adapter's accept takes from it and the connection's teardown
gives back, so the limit and an address's quarter of it span NFS and SMB
(§6.4, [RFC 24 §4.4](rfc-24-resources.md#4.4%20Connections)). A sidecar's
enabled flag is not an adapter setting either: the node applies it by `Sync`,
with the serving adapters or with none (§3.5,
[RFC 23 §2.3](rfc-23-control-plane.md#2.3%20The%20node%20reconciles%3B%20it%20does%20not%20take%20orders)).
An adapter's `enabled` is not a shape field either: the node's section for
the protocol carries it beside the shape, `adapters.<protocol>.enabled`
([RFC 13 Appendix B](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings)),
and the shapes stay the protocols' own.

> decision: a share's encryption requirement is read at tree connect and held
> for the tree's life. Unwrap enforces it per tree, and route for a tree
> connected earlier in the same chain (§5.5); reading the share policy on every
> message would put a service read on the request path. A tree connected before
> the change keeps its flag until it disconnects.

**Listen addresses are not adapter settings; the port is.** A host's listen
addresses are bootstrap facts ([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap)).
An adapter's port is its `port` setting, at installation scope with a node
override, restart-class ([RFC 13 Appendix B](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings)):
the protocol's `New` configures each listener it would put on its well-known port
(2049, 445) on `port` instead, unprivileged 12049 and 12445 by default, `Start`
binds it (§3.1), and a change builds a new adapter
([RFC 23 §2.3](rfc-23-control-plane.md#2.3%20The%20node%20reconciles%3B%20it%20does%20not%20take%20orders)).
`Reconfigure` still adds and removes listeners, for two callers only: a
namespace move's release of an address
([RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step)),
and a floating-address takeover, which adds the address the node took over.
The node hands them to the adapter in `settings.Adapter.Addrs`, from the host's
bootstrap and the addresses it took over, never from the settings record, and
the adapter binds each of its listeners on each of them (§4.7's `Listener`).
Each address is bound on its family's network, `tcp4` or `tcp6`, never as one
dual-stack socket, so `::` serves IPv6 alone; an IPv4-mapped IPv6 address is
bound as its IPv4 address, on `tcp4`, as `Validate` already counts it, and
`Addrs` reports it as the settings name it.

> decision: `Addrs` is supplied by the node and is live, though RFC 13 marks a
> host's listen addresses restart-only: a takeover must add an address to a
> serving adapter, and a restart would drop every connection on the others.
> The restart-only mark stays for the bootstrap file; the node, not the
> operator, changes `Addrs` while serving. Withdraw it if a bind on a live
> adapter is found to disturb the connections already accepted.

**The settings shapes.** One shape per protocol, each embedding what every
adapter reads:

```go
package settings // pkg/adapter/settings: a leaf

// Adapter is what every adapter reads; core reads only this. Each adapter
// record carries its own copy, under adapters.<protocol>.
type Adapter struct {
	Addrs              []netip.Addr  `json:"-"`                                // supplied by the node, live (below); a record naming it is refused as an unknown field
	Port               uint16        `json:"port" class:"restart"`             // restart-class (above); 12049 for NFS and 12445 for SMB (RFC 13 Appendix B), and 0 lets the system pick, for tests
	DrainTimeout       time.Duration `json:"drain_timeout" class:"live"`       // 90 s; at least the break deadline plus the request deadline, 65 s
	IdleTimeout        time.Duration `json:"idle_timeout" class:"live"`        // 15 min
	WriteTimeout       time.Duration `json:"write_timeout" class:"live"`       // 60 s
	HandshakeTimeout   time.Duration `json:"handshake_timeout" class:"live"`   // 30 s
	ReadTimeout        time.Duration `json:"read_timeout" class:"live"`        // 30 s: the rest of a request once its first byte arrived
	DisabledOperations []string      `json:"disabled_operations" class:"live"` // none
}

// Common returns the Adapter, promoted into NFS and SMB.
func (a Adapter) Common() Adapter { return a }

// TLS is NFS over TLS (§5.5). Mode is "off" (the default), "opportunistic"
// or "require"; any mode but off requires CertFile and KeyFile, and a file
// set while off is refused. The version is fixed at TLS 1.3.
type TLS struct {
	Mode     string `json:"mode"`
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
	ClientCA string `json:"client_ca"`
}

// VersionRange is the versions an adapter serves, inclusive, as the protocol
// names them. Validate refuses an unknown value or Min above Max, naming the
// field (Versions.Min, Dialects.Max, ...).
type VersionRange struct {
	Min string `json:"min"`
	Max string `json:"max"`
}

// ImplID is the nfs_impl_id4 every EXCHANGE_ID reply carries (RFC 21 §3.3).
// Domain and Name hold at most 1024 bytes of UTF-8 and no control character;
// an empty one is sent empty.
type ImplID struct {
	Domain string   `json:"domain"`
	Name   string   `json:"name"`
	Date   ImplDate `json:"date"`
}

// ImplDate is an nfstime4: seconds since 1970, below zero for a date before
// it, and at most 999,999,999 nanoseconds.
type ImplDate struct {
	Seconds  int64  `json:"seconds"`
	NSeconds uint32 `json:"nseconds"`
}

type NFS struct {
	Adapter
	TLS      TLS          `json:"tls" class:"live"`
	Versions VersionRange `json:"versions" class:"live"` // "3", "4.0", "4.1", "4.2"; 3 to 4.2. "3" is NFSv3 with MOUNT v3, NLM v4 and NSM v1
	ImplID   ImplID       `json:"impl_id" class:"live"`  // "dittofs.io", "DittoFS" and a zero date
}

type SMB struct {
	Adapter
	Dialects       VersionRange  `json:"dialects" class:"live"`        // "2.1", "3.0", "3.0.2", "3.1.1"; 2.1 to 3.1.1
	PendingTimeout time.Duration `json:"pending_timeout" class:"live"` // 10 min: longest a request refused for a transient cause is held
	RecallTimeout  time.Duration `json:"recall_timeout" class:"live"`  // 60 s: longest a request held on a recall; must exceed the 35 s break deadline
}

// DefaultNFS and DefaultSMB hold every default in one reviewed function; the
// loader decodes a record over them, so an omitted field keeps its default.
func DefaultNFS() NFS
func DefaultSMB() SMB

// Validate checks every field against its rule, shapes and ranges only,
// touching no file, and returns an error naming the field and the rule; it
// never clamps or fills a default, and refuses a zero value where one is
// required. New, Reconfigure and the control plane call it.
func (NFS) Validate() error
func (SMB) Validate() error

// Settings is what Reconfigure takes, so that a protocol's own live settings
// reach it. Reconfigure refuses another protocol's shape, or any other type,
// with an error.
type Settings interface {
	Validate() error
	Common() Adapter
}
```

- **Every field names its key** with a `json:"…"` tag, and each field of a
  shape its binding class with a `class:"…"` tag, `restart` on `Port` and
  `live` on the rest, as RFC 13 Appendix B records them, `Addrs`, which no
  record names, carrying neither; `pkg/settings`' `Of` reads both and panics
  on a field without its class. Every adapter key is
  `adapters.<protocol>.<field>`: `adapters.smb.idle_timeout`,
  `adapters.nfs.tls.mode`, `adapters.smb.pending_timeout`, and the least
  configuration is `adapters: {nfs: {enabled: true}, smb: {enabled: true}}`.
- **Defaults are code**, in `DefaultNFS` and `DefaultSMB`: the loader runs
  `s := settings.DefaultNFS(); decode(&s)`.
- **`Validate` is the component's own**, run by `New`, by `Reconfigure` and by
  the control plane, which has none of its own
  ([RFC 13 §6](rfc-13-configuration.md#6.%20Validation)). It reads no file,
  since the control plane runs it when a record is written, on a host that
  may not hold the serving node's certificates. The files are loaded by the
  adapter, not by `Validate`: `New` loads them before it returns. Core's
  `Reconfigure` reads only `Common`, so the NFS adapter's `Reconfigure` loads
  the next settings' files before core's applies them (§3.4). So an
  unloadable certificate fails at configured or is refused by `Reconfigure`,
  never at the first handshake (§3.1); RFC 21 §2.2 states the wrapper. It does
  not see migration settings, so the rule that `pending_timeout` exceed
  `migration.freeze_timeout` plus the break deadline is the control plane's
  cross-component check (RFC 13 §6). The package stays a leaf, importing
  nothing under `internal/`.
- **Every adapter setting is live but `port`**; RFC 13 Appendix B records
  each one's class. `Reconfigure` refuses a changed `port` with
  `adapter.ErrPortChanged` (§3.4), a one-field comparison, since the node
  applies it by building a new adapter and never calls `Reconfigure` for it.

**Inside the adapter, settings are one immutable snapshot.**

```go
type Server struct {
	settings atomic.Pointer[settings.Settings] // the protocol's whole shape, as New or the last Reconfigure gave it
	// …
}

func (s *Server) Reconfigure(ctx context.Context, next settings.Settings) error {
	if !sameProtocol(*s.settings.Load(), next) {
		return errOtherProtocol // settings.SMB handed to the NFS adapter, or the reverse
	}
	if err := next.Validate(); err != nil {
		return err // refused; what is running is unchanged
	}
	if next.Common().Port != (*s.settings.Load()).Common().Port {
		return adapter.ErrPortChanged // the node builds a new adapter instead
	}
	s.mu.Lock() // Stop marks its start under it before it closes a listener
	st := s.state()
	if st != adapter.StateStopped && s.stopping {
		st = adapter.StateDraining // nothing binds once a Stop began
	}
	switch st {
	case adapter.StateDraining, adapter.StateStopped:
		s.mu.Unlock()
		return fmt.Errorf("reconfigure while %s", st) // refused (§3.4)
	case adapter.StateConfigured:
		s.settings.Store(&next) // what Start will bind; nothing is bound now
		s.mu.Unlock()
		return nil
	}
	addrs := next.Common().Addrs
	if err := s.listeners.open(added(addrs)); err != nil {
		s.mu.Unlock()
		return err // all or none
	}
	s.settings.Store(&next)                  // read by the next accept
	off := s.listeners.close(removed(addrs)) // their sockets, under s.mu
	s.mu.Unlock()
	off.wait() // their accept loops and connections (§3.1), outside s.mu: a hand-over registers and a teardown unregisters under it; not bounded by ctx: a loop ends at its socket's close, a teardown once its OnClose has returned, at most 30 s from the close (§4.7)
	return nil
}
```

- A connection loads the snapshot once, at accept, and a session at setup;
  neither reads it again. A request therefore never sees two settings, and no
  lock is on the request path. `core` reads the common part through
  `Common`; a protocol reads its own shape from the connection's
  snapshot, `Conn.Settings` (§4.7), when `NewConn` builds the connection's
  stages.
- New listeners open before the snapshot changes and removed ones close after,
  so a moved address is never unserved between the two.
- A refusal leaves the running adapter as it was; the node reports it on its
  status record
  ([RFC 23 §2.4](rfc-23-control-plane.md#2.4%20What%20a%20node%20reports)).
- `core`'s tests cover it on the test-only protocol over the in-memory service (§7): an open connection keeps its
  settings, a new one gets the new ones, a removed address's connections close,
  and a bind that fails changes nothing.

### 3.7 Health and probes

What health means is [RFC 25 §3](rfc-25-observability.md#3.%20Health)'s, and
the endpoints are
[RFC 23 §2.5](rfc-23-control-plane.md#2.5%20Health%20and%20readiness%20endpoints)'s.
An adapter contributes three things, all from `core`, none from protocol code:

| Answer | What the adapter supplies |
| --- | --- |
| **liveness** ([RFC 25 §3.5](rfc-25-observability.md#3.5%20Liveness)) | each accept loop reports a turn through `Deps.Watch`, or reports idle; a loop that does neither for 60 s fails liveness. A connection's reader legitimately blocks on its socket and is not watched. Nothing else the adapter does can fail it |
| **readiness** ([RFC 25 §3.6](rfc-25-observability.md#3.6%20Readiness)) | `Health()`: ready when serving with every listener bound; not ready while configured or draining. The node turns ready for clients once its start has started every enabled adapter, each serving or refused at configured, and has written its status ([RFC 23 §2.2](rfc-23-control-plane.md#2.2%20Start%20and%20stop), step 10); from then on only an adapter's lost listener turns it not ready, so an adapter refused, rebuilt for a `port` change or enabled after the start leaves it ready. A refused adapter has no `Health`: the node raises `adapter_refused` from the error `New` or `Start` returned, and the others keep serving |
| **conditions** ([RFC 25 §3.1](rfc-25-observability.md#3.1%20Conditions)) | `adapter_listener_lost`, a listener whose `Accept` has kept failing for 60 s while serving (§6.4), `unhealthy`; `adapter_refused`, raised by the node for an adapter whose `New` or `Start` failed, `unhealthy` with the error; `sidecar_failed` (§3.5), `degraded`; `adapter_record_unreadable`, naming the protocol, `degraded` while `Adapter` bytes fail to decode (the usual cause a rolling upgrade across record versions), raising a ticket at once. Each derived from current evidence and cleared when it no longer holds |

A refused setting is not readiness either: it is refused on every node that reads it, so steering clients elsewhere helps none of them, and an unready node would take the management API that can fix the setting out of service with it. A sidecar's failure and a single client's trouble are not readiness: a node
that serves files is ready whether or not mDNS is advertising it.

> decision: no self-probe. Orchestrators probe the HTTP endpoints, never the
> protocol ports: a TCP probe on 445 or 2049 opens a connection the adapter
> charges and logs.

## 4. Dispatch

### 4.1 One pipeline

Every request, in either protocol, passes the same stages in this order,
in three groups:

![The pipeline: frame, decode header, admit, replay check, decode args and resolve IDs, each with its protocol-only refusal; then the one stage that calls the service; then map error, encode and send; an NFSv4 compound's next operation re-enters at its row checks, before resolve IDs, an SMB chain's next member at its own decode header, and a held SMB request at resolve IDs](img/rfc20-pipeline.svg)

1. **Protocol only**: touch no file, call no service operation but
   `MoveTarget`, which the drain asks (§3.1). A request
   refused here is refused for protocol reasons and leaves no trace at the
   primary.
   - **frame** — read one record (RPC record mark, NetBIOS header). Its length
     is checked against the protocol's cap
     ([RFC 21 §2.3](rfc-21-nfs.md#2.3%20Transfer%20sizes),
     [RFC 22 §3.3](rfc-22-smb.md#3.3%20Sizes%20and%20credits)) and its bytes
     reserved from the receive pool before the body is read
     ([RFC 24 §3.2](rfc-24-resources.md#3.2%20Receive%3A%20charged%20at%20frame%2C%20and%20the%20reader%20waits)).
   - **decode header** — the RPC header and credential, or the SMB2 header
     (the transform header, for an encrypted SMB message). An RPC credential
     and verifier are bounded here and judged at route
     ([RFC 21 §11.1](rfc-21-nfs.md#11.1%20Identity)), in a call of RPC
     version 2 only: a call of another version is read no further, so no
     stage judges its credential, and route answers it `RPC_MISMATCH`
     ([RFC 21 §11.5](rfc-21-nfs.md#11.5%20Errors)). An NFSv4 `COMPOUND`'s tag
     and minor version are read with its header (§4.8).
   - **unwrap** — decrypt, verify a signature or checksum, SMB's message-ID
     window before its signature (§5.5).
   - **admit** — charge the connection's flow control (§6.3).
   - **replay check** — NFSv4.1 slot and sequence. SMB has none: its
     `ChannelSequence` is the open's, checked at the primary
     ([RFC 22 §6.5](rfc-22-smb.md#6.5%20Replay)).
   - **route**: the header to its version's table and its operation's row,
     then the row's checks (§4.2): an operation the table lacks or the
     operator switched off, its versions, its `needs` and its current
     filehandle. Before the row's checks, a related SMB2 chain member's session
     and tree are checked again (§5.5).
   - **decode args** — the operation's arguments, into its request struct,
     through the protocol's one generated codec (§5.1). No handler decodes.
     The request's reply is then reserved, the row's reply bound and the
     header's `ReplyLen` taken from the reply pool before any ID resolves,
     waiting at most until the attempt's deadline (§4.3, §6.4), which §10.1
     times as `reply_wait`.
   - **resolve IDs** — wire IDs to service values: a tree ID to its root
     handle, a `FileId`'s volatile half from the session's table. A client-held
     name — a stateid, a `FileId`'s persistent half, a cookie — is decoded into
     the `OpenRef` or cursor it encodes, by `pkg/vfs`'s codecs
     ([RFC 17 §3.4](rfc-17-vfs.md#3.4%20IDs%20and%20their%20encodings)), and
     passed to the service, not judged here.
2. **The call** — **call service**: the handler (§4.3), the only stage that
   reaches a file.
3. **The answer** — **map error** (§4.5), **encode** into the reply buffer
   (§5.3), **wrap** — sign or encrypt (§5.5) — and **send** through the
   connection's writer (§6.2).

How each stage refuses:

| Stage | Refused as |
| --- | --- |
| frame | length past the cap: connection closed. No room in the receive pool: not refused — the record is not read until room frees |
| decode header, decode args | the protocol's garbage-args or invalid-parameter answer, from the table's row for `ErrDecode` (§4.7), or from the row that sets `CloseAfter` and names a typed refusal of the header (§4.7's `Decode`), closing after its reply. A chain member's header error is always wrapped. A header that did not decode far enough to address a reply: connection closed. Which malformed headers each protocol closes on: [RFC 21 §11.5](rfc-21-nfs.md#11.5%20Errors), [RFC 22 §16.5](rfc-22-smb.md#16.5%20Errors) |
| unwrap | SMB: `STATUS_ACCESS_DENIED` on the request's message ID, or, for a malformed header, `STATUS_INVALID_PARAMETER` from the row for `ErrDecode`, each wrapped as §5.5 says, connection kept; a message ID outside the window, or already used, closes it, and so does a malformed `CANCEL`; a message that fails decryption, or an inner header too short to be one, misaligned, naming a command code no request carries (MS-SMB2 2.2.1.2), or, for an unrelated member, naming another session than the transform header, closes it (`Conn.Close`, MS-SMB2 3.3.5.2.1.1, 3.3.5.2.6); a `CANCEL` whose refusal would be signed closes it too, unanswered ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)). `RPCSEC_GSS`: a failed verifier `RPCSEC_GSS_CREDPROBLEM`; a sequence number below the window, or already seen, dropped unanswered and counted under `unwrap` (§10.1); one above it advances the window only once its verifier checks, so a call with a forged verifier leaves the window as it was ([RFC 21 §10](rfc-21-nfs.md#10.%20RPCSEC_GSS)) |
| admit | the default cap never refuses, since the connection is not read until a request completes; a protocol's `Flow` may refuse, and a `Stages.Errors` row maps that refusal |
| replay check | the cached reply, or the protocol's sequence error; past the deadline, the reply reservation's `ErrDelay` with `DelayResources` (§4.7's `ReplayCache`) |
| route | NFS: an RPC version other than 2 `RPC_MISMATCH`; a credential [RFC 21 §11.1](rfc-21-nfs.md#11.1%20Identity) refuses `AUTH_BADCRED`, and a verifier it does not allow `AUTH_BADVERF`; a program, version or minor version not served, as §4.8 says; a message that is not a call, and answers no callback sent on the connection (§3.3), dropped unanswered through a `NoReply` row. SMB: §4.8; and `STATUS_ACCESS_DENIED` for a related chain member whose session, or whose tree other than one its chain connected, is not by ID the one unwrap checked it against, or that needs a tree and came plain to one its chain connected and that requires encryption (§5.5) |
| resolve IDs | a table ID not in its table: the protocol's bad-ID answer. A client-held name is never refused here |
| send | connection closed |

A refusal before **route** has chosen a table (at decode header, unwrap, admit
or the replay check, or by a router that chose none) is mapped by the
stages' own table, §4.7's `Stages.Errors`. §5.5 says how a refusal at unwrap
is wrapped, and that one at decode header is not passed to `Wrap`.

The pipeline is one implementation, parameterised per protocol by its framer,
header codec, flow control, replay check and error table. Two adapters **MUST
NOT** each write their own: a stage missing in one is the drift §1 describes.

### 4.2 The operation table

Each protocol registers one table from operation code to handler. An operation
the table lacks is answered the protocol's not-supported status, by the
pipeline, before argument decoding. An operator may also switch operations off
by name, case aside, a live setting of the adapter read by each connection at
accept (§3.6); the pipeline answers a switched-off
operation as one the table lacks, so no handler checks the setting. Version and dialect gating — an NFSv4.2
operation in a 4.1 compound, an SMB 3.x command on a 2.1 connection — is a
column of the table, not a check in the handler.

A row is one line, `core.Row(code, name, needs, handler)` (§4.7): the
operation's request and reply types come from its handler, and their decoder
and encoder from the protocol's generated codec (§5.1). A request whose
structure does not decode is answered by the pipeline, the same way for every
row — the RPC programs' `GARBAGE_ARGS` (NFSv4's `NFS4ERR_BADXDR` for a
`COMPOUND` member), SMB2's `STATUS_INVALID_PARAMETER` — and never reaches the
handler. A selector the codec has no struct for — an NFSv4 `fattr4` bit, an
SMB2 information class or control code — is not a structural failure: it
decodes as unknown, and its row's rule refuses it as the protocol RFC says
(`NFS4ERR_ATTRNOTSUPP`, `STATUS_NOT_SUPPORTED`;
[RFC 21 §8.2](rfc-21-nfs.md#8.2%20Not%20supported),
[RFC 22 Appendices E and F](rfc-22-smb.md#Appendix%20E%20%E2%80%94%20information%20classes)).

Each row also carries the preconditions the pipeline checks before the handler
runs, so that no handler repeats them:

| Column | Meaning | Example |
| --- | --- | --- |
| needs | one ordered precondition — nothing, negotiated, authenticated session, tree — plus whether a current filehandle is needed; refused with the protocol's status when not met. SMB2's session and tree levels, generalised: over RPC, a session is a credential the pipeline resolved into `r.Call` (§4.4), and it is checked for each member of a `COMPOUND` as for each member of an SMB2 chain | `NEGOTIATE` needs nothing; `SESSION_SETUP` negotiated; SMB `READ` a tree; an NFS procedure a resolved credential; NFSv4 `PUTROOTFH` no filehandle |
| versions | the first and last version or dialect that serve it | NFSv4.2 `SEEK` from minor version 2 |
| cacheable | whether its reply goes in the replay cache | NFSv4.1 `CREATE`, `REMOVE`, `RENAME` |
| reply bound | the largest reply it can produce for its arguments, before running it, after clamping a count the protocol lets the server shorten | `READ`: the count asked, clamped to the transfer size, and for NFS to the room `core` hands its row's `Bound` hook (§4.3, §4.7), never lowered below one byte, plus its header |

Cross-cutting work — tracing, metrics, deadlines, panic recovery — wraps every
handler the same way, in the pipeline, as the middleware chain of §4.7. A
handler never opens its own span or
records its own latency ([RFC 17 §7](rfc-17-vfs.md#7.%20Observability) owns
operation latency).

A handler that panics **MUST** be answered with the protocol's server-fault
status and counted in `adapter_handler_panics_total` (§10.1), and **MUST NOT**
take down the connection's other requests. Its line, at error with the
operation and the stack, is a noisy subject's: written at most once a minute
per protocol and operation, as `adapter_handler_panics_total` counts it, and
per frame that panicked, so one FSCTL's panic does not hide another's, the
next one carrying the count held back
([RFC 25 §5.2](rfc-25-observability.md#5.2%20Volume%20is%20bounded%20per%20incident%2C%20not%20per%20request)).
The frame is the first outside the Go runtime and the standard library (an
import path whose first element has no dot), so a decode helper several
operations share is that helper's frame. With no such frame among those read,
the frame is the zero frame, so those panics share one line per operation.
It is read with a bounded
`runtime.Callers`, a few frames past the panic, and the full stack is captured
only for a line that is written, so a client that can trigger a panic gets no
stack line per request.

### 4.3 A handler makes at most one mutating call

A handler is the function for one wire operation. It takes the decoded
request struct and returns the reply struct; it never sees a byte:

```go
// Indicative; the obligations around it are normative. Handlers are methods
// on their version's handler set, which holds the service (§4.7); r carries
// what is per request: the Call (§4.4), the version, the session's ID tables
// and the compound state. As an ops file writes one:
func (h *Handlers) Op(ctx context.Context, r *core.Request, req OpRequest) (OpReply, error)

// Handler is the form Bind takes (§4.7); Row adapts the one above to it.
type Handler[Req, Rep any] func(ctx context.Context, r *core.Request, req *Req) (*Rep, error)
```

- It **MAY** make zero service calls, for operations that are the protocol's
  own: `NULL`, `ECHO`, `NEGOTIATE`, `SEQUENCE`, `CANCEL`, session setup.
- It **MUST** make at most one service call that changes state. A wire
  operation the service cannot express in one call is a missing service
  operation ([RFC 17 §4.1](rfc-17-vfs.md#4.1%20The%20operation%20set%20is%20the%20union%2C%20not%20the%20intersection)), never a sequence in the handler,
  but for SMB's `Close` calls below.
  An SMB `LOCK` of several elements is the case in point: it is one `Lock`
  call whose `LockReq` carries every element's range and mode, or one `Unlock`, and the
  service — not the handler — releases the ranges it took when a later one fails
  ([RFC 22 §7](rfc-22-smb.md#7.%20Byte-range%20locks)). A handler whose
  `Park` is refused withdraws the waiter its call registered (`CancelLock`,
  `Unwatch`, §4.7): that undoes its own call and changes no file, so it is not
  a second call. Nor is the `CancelLock` an SMB request sends for its open's
  waiting lock before a `Lock`, or before closing the open, nor the `Unwatch` of
  the open's watch before closing it, once for each open the request closes
  ([RFC 22 §7](rfc-22-smb.md#7.%20Byte-range%20locks),
  [§8](rfc-22-smb.md#8.%20Change%20notification)): each ends an earlier
  request's wait or watch and changes no file. In a protocol with no operation that
  frees a reference (NFSv4.0), a handler whose call returns `ErrState` (`Revoked`) then
  calls `FreeState` once for that reference
  ([RFC 14 §5.3](rfc-14-open-state.md#5.3%20A%20recall%20MUST%20end%20within%20a%20bounded%20time)):
  that frees state the service already ended and changes no file, so it is not
  a second call either. An SMB handler never does: its client has no revoked
  set, so no call answers it `Revoked`
  ([RFC 22 §16.5](rfc-22-smb.md#16.5%20Errors)). Calls in the
  `Principals` area are outside the one-call rule only where a request needs
  them: `SignIn` in a request that sets up a session (SMB's `SESSION_SETUP`),
  and `Find` in a request that carries a SID, a principal's name, a
  credential's claimed uid, or a security descriptor or ACL that names one.
  So are the client-record calls
  of a request that sets up a session, SMB's `SESSION_SETUP` and NFSv4.1's
  `CREATE_SESSION` (`Connect`, `AddSession`, SMB's
  `Disconnect` a `PreviousSessionId` runs as the session registry's cleanup,
  and the `Disconnect` with `Last` a `Connect`'s decision sends, §3.2), and a
  `Disconnect` with `Last` repeated at the newer `Gen` the previous one
  returned, in any handler. §7.2's test exempts every call this section places
  outside the rule by the request's context, not by its operation.
- Except for the two SMB cases below, it **MAY** make further read-only
  calls only to fill fields the reply
  carries, and only where the service's mutating call does not already return
  them. Every mutating call returns the `WCC` of each object it changed —
  `WriteResult`, `CreateResult`, `UnlinkResult`, `RenameResult`, the `WCC` of
  an attribute change, a deallocate or a clone, an `OpenResult` with
  `MaximalAccess` — so pre- and post-operation attributes and an NFSv4
  `change_info4` come from it ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)).
  The one read-only call after a mutation is for an attribute no result
  carries: the `acl` attribute of a later NFSv4 `GETATTR` in the compound,
  answered by `GetACL`. The two exceptions are SMB's, and neither fills a reply
  field. `TREE_CONNECT`, which changes nothing, makes a second read, `StatFS`,
  for the share's ID, file id digest, fold rule and name rule its tree keeps
  (§4.10). A `SET_INFO` of the position or an `IOCTL` the adapter answers itself
  makes one `DeletePending`, its only service call, so that the primary checks
  the request's channel sequence
  ([RFC 22 §6.5](rfc-22-smb.md#6.5%20Replay)).
- SMB's `Close` calls in two cases are outside the single changing call.
  `TREE_DISCONNECT` calls `Close` once for each open of the tree, since closing
  a tree's opens is the protocol's own rule and no service operation names a
  tree. A `CREATE` whose tree was disconnected while it ran calls `Close` on the
  open it made. Each such `Close` is a call of its own, with its own request ID
  where one is set (§6.4), kept by its retries. These calls run on a context that
  the connection's close does not cancel and that ends 30 s after it starts,
  or 30 s after the connection's close if that is sooner, or at a drain's
  deadline. A `TREE_DISCONNECT` has one such context for all its
  calls, so 30 s bounds its answer however many opens the tree has. The
  `CancelLock` and `Unwatch` before each `Close` run on that same context. The
  handler first marks the tree gone under the lock that records new opens, then attempts each
  `Close` once, one after another. Until the context ends, the handler itself,
  not §4.6's hold, then retries, on the backoff of
  [RFC 22 §6.3](rfc-22-smb.md#6.3%20Breaks), those whose error
  [RFC 22 §16.5](rfc-22-smb.md#16.5%20Errors) says to hold, and it succeeds
  whatever they answered. A `CREATE` retries its one `Close` the same way. An
  open whose `Close` failed or was not reached stays with its session, and ends
  as the session's other opens do.
- It **MUST NOT** branch on a file's attributes, mode, ACL or type to decide
  whether the operation is allowed. It may branch on them to format the reply.

**Example.** The NFSv3 `WRITE` handler, whole:

```go
func (h *Handlers) Write(ctx context.Context, r *core.Request, a WRITE3args) (WRITE3res, error) {
	o := vfs.Anonymous(a.File) // NFSv3 has no opens (RFC 17 §4.1)
	w, err := h.svc.Write(ctx, r.Call, o, int64(a.Offset), a.Data, stability(a.Stable))
	if err != nil {
		return WRITE3res{}, err // mapped once, by the table (§4.5)
	}
	// w.WCC's before and after come from the write's own hold (RFC 17 §5.7),
	// never from a GetAttr after it, which could include another client's write
	return WRITE3res{Count: uint32(w.N), Committed: a.Stable, Verf: w.Verifier, Wcc: w.WCC}, nil
}
```

The service is a field of the handler set, given once by `node.New`
(§4.7), not reached through the connection or the context: a connection holds
connection state only (§2.2), and a handler test builds `Handlers{svc: mem}`
over the in-memory service with no connection at all (§7.2).

It decodes nothing, builds no `Identity`, looks up no share, checks no
permission, tests no lock and calls no engine. A protocol rule that relates
fields — SMB2's `GENERIC_*` access bits mapped to entry rights, a `LOCK`'s
elements all locks or all unlocks — is the handler's, checked before its call;
the codec checks only structure (§5.2).
A version that did any of them fails the import and call-site test (§7.1), or
a handler test that finds the service's state, not the adapter's, deciding, or
more than one mutating call in the in-memory service's record (§7.2).

**A compound is a sequence of handlers.** NFSv4 `COMPOUND` and SMB compounded
requests are run by the adapter's compound runner, one handler per operation,
carrying the compound state of §2.2 between them. The runner stops at the first
failure as NFSv4 requires. In an SMB chain it answers the related members after
a failed one that failure, without running them, only where the failed one was to
make what they inherit: their file, tree or session (`Op.FailsRelated`, §4.7), or
was refused at `Unwrap` or `Admit` or by `Router.Route`, which leaves them none.
After any other failure they run, one that no row serves and one its row's checks
refuse included. A failure is the protocol's
to say: an NFSv4 `COMPOUND` stops at the first operation whose status is not
`NFS4_OK` (RFC 8881 §16.2.3), with no exception; for SMB,
[MS-SMB2 3.3.4.4](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-smb2/41295064-be3f-41dc-9aa5-f68545f945f0)
counts every status as a failure but the status-and-command pairs it lists,
`STATUS_BUFFER_OVERFLOW` in a `QUERY_INFO` response and
`STATUS_MORE_PROCESSING_REQUIRED` in a `SESSION_SETUP` response among them,
which the protocol's error table marks (§4.7's `ErrorRow.NotFailure`).

> decision: 3.3.4.4's list is read as what 3.3.5.2.7.2 means by "fails with an
> error"; MS-SMB2 does not tie the two. Withdraw it, and fail the related
> members after a listed pair too, if Windows is seen to.

> decision: a failed `QUERY_INFO`, `WRITE` or other request on a file the chain
> already has does not fail the related members after it, where MS-SMB2
> 3.3.5.2.7.2 says a server SHOULD fail them. Failing them would drop the `CLOSE`
> that ends most chains and leave the file open until its session ends. It has a
> cost: a `WRITE` runs after a refused `LOCK`, so a lock that guards bytes outside
> that `WRITE`'s own range no longer stops it.
> smbtorture's `smb2.compound.interim2` and `smb2.compound.related6` expect those
> members to run, and Samba's server runs them. Against it, the section's product
> note has Windows answer `STATUS_INVALID_PARAMETER` to every related member after
> a failed `QUERY_DIRECTORY`, `QUERY_INFO`, `SET_INFO`, `READ`, `WRITE`, `LOCK` or
> `CHANGE_NOTIFY`, which the two tests contradict. Withdraw it if a Windows server
> is seen to do so, or a client to count on it.

The runner holds no state between operations beyond that compound state: no lock is held across
two operations of one compound, and two operations of one compound are two
service calls, admitted separately
([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)).

- A compound longer than the protocol's operation cap is refused before any of
  its operations runs; the cap is the protocol RFC's, set on the compound row as
  `Op.MaxMembers` (§4.7).
- **The reply budget is checked before each operation, not after.** In an
  NFSv4.1 compound each operation's reply bound (§4.2) is compared with what
  is left of the session's `ca_maxresponsesize`, which the compound's own
  `SEQUENCE` resolved ([RFC 21 §3.1](rfc-21-nfs.md#3.1%20Slot%20tables)), and
  an operation that would not fit is refused before it runs
  (`NFS4ERR_REP_TOO_BIG`); a `READ` or `READ_PLUS` is clamped to it instead
  (below). When the
  `SEQUENCE` set `sa_cachethis`, it checks the same bound against
  `ca_maxresponsesize_cached` too, and refuses with
  `NFS4ERR_REP_TOO_BIG_TO_CACHE`
  ([RFC 21 §3.1](rfc-21-nfs.md#3.1%20Slot%20tables)). A mutation applied whose
  reply then cannot be sent, or cannot be cached when the client asked, is a
  mutation the client will send again.
- **No compound holds more than a quarter of the reply pool across its
  members.** The runner reserves a single-reply compound's reply as one charge
  of its members' summed bounds, each with its result head, and
  `HeaderCodec.ReplyLen` of its header before the first runs, and refuses one whose reservation would pass a quarter of the reply
  pool's ceiling with `ErrReplyTooBig` before any member runs, as a count past
  the cap is (§4.7). Its reply also stays within the protocol's record cap,
  `Framer.MaxRecord`'s bytes, in every minor version. The reply bound counts
  each member's result head, which `Members.EncodeResult` writes ahead of its
  reply, beside its bound; the one result head `ReplyLen` holds is the head of
  a member that does not decode, counted only where one does not (§4.7's
  `ReplyLen`). That member's result also carries its row's failure body, so the
  runner counts the row's `FailBound` with its head, and the reservation and
  the cap check hold both; a result refused for its version is `ILLEGAL`'s,
  void, and counts no body. Each member's bound is first taken for `Framer.MaxRecord`'s
  bytes less `ReplyLen` of the compound's header and its own result head, as
  every request's is (§4.7's `Invocation.Bound`). Before a `READ` or
  `READ_PLUS` runs, its row's `Bound` hook is handed its room, what is left of
  that cap after `ReplyLen`, the replies before it with their heads, its own
  result head and the bounds of the members that follow it with theirs, and
  lowers its count to fit; every other hook
  in a compound ignores the room. A room below one byte refuses the compound with
  `ErrReplyTooBig`, so no `READ` gets a byte it has no room for, and a member
  whose own bound leaves a `READ` no byte, such as a `GETATTR` after it whose
  bound nears the cap, refuses the compound too. The runner makes that check
  before any member runs, against `Framer.MaxRecord` alone, the replies before
  each `READ` counted at their bounds, so such a compound is refused whole, and
  reserves what the clamps leave; one with no `READ` whose bounds pass the cap
  is refused then too. Once the members have encoded, the runner measures the
  record the wrap sends: every part, a `READ`'s lent data among them, with the
  room `Security.Wrap` adds, which `ReplyLen` holds. A record past the cap,
  which only a member whose `Encode` writes more than its bound leaves, is
  refused with `ErrReplyTooBig`: its results are not sent, the compound is
  answered its status alone, and the fault is logged at error. That refusal is
  answered through the compound row, which is not `Cacheable`, so it is
  neither kept for a retransmission nor committed to an NFSv4.1 slot, and a
  resend runs the members again. Just before a member runs, the runner MUST ask its
  row's `Bound` hook once more, with the room it was handed, its result head
  counted in it; the hook may then
  lower its count by a budget a member before it put in `r.State`, or refuse
  with `ErrReplyTooBig` or an error its protocol's table maps (an NFSv4.1
  member over the cached size, `NFS4ERR_REP_TOO_BIG_TO_CACHE`), which refuses
  that member there, after the members before it ran. A
  count is only ever lowered, and the compound's reservation is not grown. In
  an NFSv4.1 session that last ask of each `READ`'s hook comes after the
  compound's `SEQUENCE`, so the NFS row's hook also lowers its room by what the
  session's `ca_maxresponsesize`, which that `SEQUENCE` resolved, falls short of
  the record cap, and caps its count at what that room holds
  ([RFC 21 §2.3](rfc-21-nfs.md#2.3%20Transfer%20sizes)), and an operation
  after a `READ` is not refused `NFS4ERR_REP_TOO_BIG`; a `READ` that budget
  leaves no byte is refused there, after the members before it ran, as RFC
  8881 §2.10.6.4 allows. `core` reads neither that budget nor a count: the
  handler reads the clamped count from its own decoded request and answers a
  short read, `eof` false where the file goes on, which the client continues
  (RFC 8881 §18.22; RFC 7530 §16.23.5 for NFSv4.0; RFC 7862 §15.10.3 for
  `READ_PLUS`). A `READDIR` is not clamped
  ([RFC 21 §2.3](rfc-21-nfs.md#2.3%20Transfer%20sizes)). On a large node a
  compound past the transfer class draws the 8 MiB class, and two 1 MiB
  NFSv4.0 `READ`s, which no `ca_maxresponsesize` bounds, would make a reply of
  about 2 MiB, past an RPC reply record's 1 MiB and 4 KiB
  ([RFC 21 §2.3](rfc-21-nfs.md#2.3%20Transfer%20sizes)): its first `READ` is
  answered short, and its second whole.

  > decision: a compound past its cap has each `READ` and `READ_PLUS`
  > shortened, never lowered below one byte, rather than the compound refused.
  > Refusing on the summed bounds refused an ordinary `PUTFH, READ(1 MiB),
  > GETATTR` once the `GETATTR`'s bound passed the 4 KiB of header room, so
  > every full-size read beside such a `GETATTR` would have failed; this
  > replaces the earlier rule that refused every compound past the cap. A
  > `READ` is never left no data, since Linux turns a `READ` of no data with
  > `eof` false into `EIO`. The clamp is the row's `Bound` hook's, so `core`
  > never reads a count, and each `READ` is judged on its own room, one local
  > check. The ceiling: a compound that would leave a `READ` less than one
  > byte is refused, `PUTFH` and three 1 MiB `READ`s over NFSv4.0 among them,
  > though clients send one `READ` per compound. Withdraw it if a client is
  > seen to treat a short read inside a compound as an error.

  A chain sends the replies it holds before a member whose
  reservation would take them past that quarter (§4.7). The two quarter checks measure a
  reservation as the pool charges it, `BufPool.Charge` of its bytes, and a
  chain's held replies by their `Buf.Charge`, against `Ceiling()/4` (§6.8).
  One operation's own bound is its protocol's to cap, as RFC 22's read size
  is. The pool grants in arrival order with nothing
  passing its head
  ([RFC 24 §2.5](rfc-24-resources.md#2.5%20Memory%20is%20reserved%20before%20it%20is%20used)), so one
  reservation the whole ceiling could hold would stall every reply on the node
  while it runs. Each protocol's table maps the error, and `NewOpTable` refuses
  a table with a compound row that has no row for it naming neither `Ops` nor
  `Versions` (§4.7): for NFS, RFC 21 §11.5.
- **SMB has no compound-wide reply budget.** Each command's own output
  length bounds its reply, as RFC 22 states; the message is bounded by the
  negotiated sizes ([RFC 22 §3.3](rfc-22-smb.md#3.3%20Sizes%20and%20credits)).

**Example: an SMB compound.** Explorer reading a file's properties sends
`CREATE`, `QUERY_INFO` and `CLOSE`, related. The runner calls `Open`, keeps the
returned open as the compound's current file, answers `QUERY_INFO` from
`GetAttr` through it, then calls `Close`: three handlers, three service calls,
each admitted. If `Open` fails, the related `QUERY_INFO` and `CLOSE` are answered
with the same status, as MS-SMB2 3.3.5.2.7.2 recommends and Windows does, and
reach no service call. If the `QUERY_INFO` fails, the `CLOSE` after it still runs
and the open is not left behind.

### 4.4 Identity

The adapter runs the protocol's security handshake — AUTH_SYS credential
decoding, the RPCSEC_GSS context exchange, SMB's NTLM or Kerberos session setup
— and builds an `Identity` holding what the handshake proved, and nothing
more, which reaches the service inside the request's `Call` (below), in neutral terms
([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)): `Proof`, how it was proved (`None` < `Claimed` < `Secret` < `Ticket`);
`Protection`, how its messages are protected (`None` < `Integrity` <
`Privacy`); the numeric IDs a client asserted, as `Claims`; the client's
address; and the handshake's `Evidence`, which holds the proven principal or none. No protocol, flavour or level is in
it: which flavour gives which proof and protection is each adapter's
translation ([RFC 21 §11.1](rfc-21-nfs.md#11.1%20Identity),
[RFC 22 §16.1](rfc-22-smb.md#16.1%20Identity)), and a share's policy is
checked against the two neutral parts.

The adapter **MUST NOT** map a principal to numeric IDs or SIDs, apply
squashing, or decide that a principal is privileged. Those are the service's,
per share, by [RFC 18 §6](rfc-18-identity.md#6.%20Resolution%20per%20share)'s
resolution. Where the handshake itself needs a directory — verifying an NTLM
response, a Kerberos ticket against a keytab — the adapter calls the service's
`SignIn`, which the filesystem delegates to the authentication interface RFC 18
defines ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations),
[RFC 18 §3.1](rfc-18-identity.md#3.1%20The%20authentication%20interface)), and
holds only the result in its security context. A handshake that fails is
answered as the protocol's logon failure, and never becomes an anonymous or
guest session.

An `Identity` **MUST** be built afresh for each request from the security
context the request runs under: a GSS context, through `gss.Identity`, or, for
`AUTH_SYS` and `AUTH_NONE`, the credential the request carries, through NFS's
own translation (the NFS row of the pieces table below). Any cache keyed on
identity carries every field the `Identity` has, so two principals that share
numeric IDs never share an entry.

**Kerberos, Active Directory and LDAP, split between the two.** The adapter
speaks the protocol's security messages; RFC 18's authenticator holds every
secret and talks to every directory. Nothing in an adapter opens a connection
to a KDC, a domain controller or an LDAP server, or reads a keytab. Where each
piece lives is the table after the `gss` package below.

**One authentication layer for both adapters.** NFS and SMB authenticate the
same way three times over — a multi-leg token exchange, a security context it
leaves behind, an `Identity` built from that context on every request — and
today each adapter has its own copy of all three: NFS in `rpc/gss`, SMB in
`smb/auth` and its `SESSION_SETUP` handler, both decoding Kerberos messages
themselves. They become one package, `internal/adapter/gss`, that both
protocols drive. It holds no secret: the keytab, the PAC and NETLOGON stay
with the authenticator behind `SignIn`, `internal/identity`
([RFC 18 §2.7](rfc-18-identity.md#2.7%20Package%20layout)), which no adapter
package imports.

```go
package gss

// Mechanism is one GSS mechanism: Kerberos, NTLM, or SPNEGO, which negotiates
// one of the others and delegates to it. Each Step consumes the peer's token
// and returns the next, until done.
type Mechanism interface {
	Step(ctx context.Context, in []byte) (out []byte, done bool, err error)
	Context() *Context // once done
	Size() int64       // the bytes it keeps while it waits for its next token, which Exchanges charges
}

// Context is what a finished exchange leaves: what it proved, the keys,
// and the per-message operations the mechanism defines.
type Context struct {
	Evidence vfs.Evidence // RFC 18 §3.1 through RFC 17 §3.0's alias: principal, SIDs, expiry
	Proof   vfs.ProofKind   // how the exchange proved it: Ticket by Kerberos, Secret by NTLM, None for a null or guest session; Identity answers it, so an NTLM context is never reported as a ticket
	Guest   string          // a guest session's user name as presented, empty in every other context, a null one's too, both proof None; SMB keeps it on the session, for TREE_CONNECT to tell them apart (RFC 22 §4.1), and reports it (RFC 18 §3.6); never in an Identity
	Keys    vfs.Keys        // RFC 18 §3.1's Session, Subkey and APRep; Session is NTLM's exported session key, or RFC 4121 §2's context key (the authenticator's subkey when present, since the acceptor sends none); never in an Identity
	MIC     func(msg []byte) ([]byte, error)            // RFC 4121 under Kerberos: krb5i, the RPCSEC_GSS verifier, the mechanism list's MIC; MS-NLMP 3.4.4.2's signature under NTLM: that list's MIC alone
	VerifyMIC func(msg, tok []byte) error               // a peer's own such token, for the same uses
	Wrap    func(msg []byte) ([]byte, error)            // RFC 4121 §4.2.6.2's sealed Wrap token, krb5p's: built in msg's array, the message after WrapHeadroom reserved bytes and WrapTailroom more within msg's capacity
	Unwrap  func(tok []byte) ([]byte, error)            // RFC 4121: krb5p, a peer's Wrap token unsealed in place; the message is a slice of tok
}

// WrapHeadroom and WrapTailroom are the room Wrap seals a message in: the
// token header and the confounder before it, the header's copy and the
// checksum after it, so a krb5p reply is sealed where it was encoded.
const (
	WrapHeadroom = 16 + 16 // header, AES confounder
	WrapTailroom = 16 + 12 // header's copy, HMAC-SHA1-96
)

// Exchanges holds exchanges in progress, keyed by the protocol's handle for
// one: an SMB session ID, an RPCSEC_GSS context handle. The protocol sets how
// many it holds and how long one waits for its next leg (SMB: RFC 22 §4.1;
// NFS holds none, RFC 21 §10), and what they hold is charged to the
// connection-state pool as RFC 24 §4.4 says. Over
// SMB each connection has its own Exchanges, so a leg on another connection
// finds none, and closes it with the connection. The handshake deadline (§6.4)
// bounds the connection apart from them.
type Exchanges struct{ /* … */ }

func (x *Exchanges) Step(ctx context.Context, key Key, newMech func() Mechanism, in []byte) (out []byte, done *Context, err error)

// StepEstablished is Step outside the count, for a session already set up that
// re-authenticates or binds to this connection (RFC 22 §4.1). Drop removes one
// exchange and Close every one, a leg running included. An exchange there is
// no room for is ErrTooManyExchanges, which is no logon failure.
func (x *Exchanges) StepEstablished(ctx context.Context, key Key, newMech func() Mechanism, in []byte) (out []byte, done *Context, err error)
func (x *Exchanges) Drop(key Key)
func (x *Exchanges) Close()

// Identity builds a request's Identity from a context. It is the one place
// either protocol builds one from a security context (§4.4). An AUTH_SYS or
// AUTH_NONE credential, which proves nothing (RFC 18 §3.2), is no context:
// only NFS has one, and NFS translates it itself (RFC 21 §11.1).
func Identity(c *Context, addr netip.Addr) (vfs.Identity, error)
```

| Piece | Where | NFS | SMB | Why there |
| --- | --- | --- | --- | --- |
| Kerberos mechanism: AP-REQ through `Service.SignIn`, AP-REP, subkey | `gss` | `RPCSEC_GSS` `INIT` / `CONTINUE_INIT` | inside SPNEGO in `SESSION_SETUP` | wire format, no secret |
| NTLM mechanism: challenge, then `Service.SignIn` | `gss` | — | inside SPNEGO, or bare | wire format, no secret |
| SPNEGO, which composes the two, and the list of them a server names first | `gss` | — | `SESSION_SETUP`; the list in `NEGOTIATE` | wire format, no secret |
| `Exchanges`: multi-leg state, deadline, cleanup | `gss` | keyed by GSS context handle | one per connection, keyed by session ID | one exchange machine for both |
| per-message tokens: RFC 4121's MIC and wrap, and NTLM's signature | `gss.Context`, called from NFS's `Security` stage (§5.5) | `krb5i`, `krb5p` and the verifier | `MIC` and `VerifyMIC`, inside SPNEGO for the mechanism-list MIC over either; its own keys from `Keys.Session` | RFC 4121 and MS-NLMP 3.4.4, each its mechanism's |
| `Identity`, expiry | `gss` | the RPC `Router` stage | the SMB `Router` stage | the one place either protocol builds one from a context |
| `Identity` from an `AUTH_SYS` or `AUTH_NONE` credential | NFS adapter, `nfs/protocol`: a pure function the RPC `Router` stage calls | yes | — | only NFS has the flavour, and it proves nothing for `gss` to hold |
| failure handling: every error a logon failure, never guest | `gss` | a failed `INIT` or `CONTINUE_INIT` whose token reached `gss.Exchanges`, or an `INIT` token past 64 KiB: an accepted `rpc_gss_init_res` carrying a GSS major status, never `CREDPROBLEM`; an `INIT` the connection-state pool refuses: `MSG_DENIED` `AUTH_ERROR` `AUTH_REJECTEDCRED` ([RFC 21 §10](rfc-21-nfs.md#10.%20RPCSEC_GSS)) | `STATUS_LOGON_FAILURE`; a sign-in the connection-state pool refuses, or one past the count a connection holds in setup ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)): `STATUS_INSUFFICIENT_RESOURCES` | decided once for both: every error fails the logon, and `Step` keeps its cause, which NFS reads for the major status and SMB does not |
| NTLMv2 verification — local NT hash, or pass-through to a domain controller over NETLOGON | the server's authenticator behind `SignIn` ([RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2)) | — | through the NTLM mechanism | needs the NT hash or the machine account's secure channel |
| Kerberos AP-REQ acceptance, keytab, PAC verification | the server's authenticator behind `SignIn` ([RFC 18 §3.3](rfc-18-identity.md#3.3%20Kerberos), [§3.4](rfc-18-identity.md#3.4%20The%20PAC)) | through the Kerberos mechanism | through the Kerberos mechanism | needs the keytab; its rotation is RFC 18's |
| SMB signing and encryption keys from the session key | SMB adapter, `smb/protocol` | — | yes | MS-SMB2's key derivation; the key arrives beside the `Evidence`, in `Keys` |
| `RPCSEC_GSS` control procedures (`INIT`, `CONTINUE_INIT`, `DESTROY`) | NFS adapter: routed by the RPC router to `gss.Exchanges` | yes | — | the framing is RPC's; the exchange is `gss`'s |
| GSS context table and sequence window | NFS adapter, `nfs/protocol`, owned by the RPC `Protocol` like sessions (§4.7); in memory only ([RFC 21 §10](rfc-21-nfs.md#10.%20RPCSEC_GSS)) | yes | — | RPCSEC_GSS's own state |
| User and group lookups, ID mapping, SIDs — the LDAP directory | the service, through RFC 18's resolution per share ([§6](rfc-18-identity.md#6.%20Resolution%20per%20share)) | — | — | per share, cached with every key field ([RFC 18 §7](rfc-18-identity.md#7.%20Caches)) |
| Windows name and SID lookups over `IPC$` (lsarpc) | SMB adapter's `dcerpc` handlers (§3.1), each one call to the identity interface | — | yes | DCE/RPC is the adapter's; the answer is the directory's |

What stays in each protocol is only what its wire makes it: NFS routes the
`RPCSEC_GSS` control procedures to `Exchanges.Step` and keeps the context table
and sequence window; SMB carries SPNEGO in `SESSION_SETUP`, derives signing and
encryption keys from `Context.Keys.Session`, and binds a session to a channel.

**Where it runs is the pipeline, as for any other cross-cutting work.** The
exchange is not a middleware, since it spans several requests; what runs on
every request is:

1. the **Router** stage builds the request's `Identity` and `r.Call`. For an
   SMB session or an RPCSEC_GSS context it asks `gss.Identity` for the
   `Identity` from the session's or GSS context's `gss.Context`, one function for
   both. For an NFS call under `AUTH_SYS` or `AUTH_NONE` it is NFS's own
   translation of the credential, a pure function the Router calls
   ([RFC 21 §11.1](rfc-21-nfs.md#11.1%20Identity)); `gss.Identity` is not called.
   It then builds `r.Call` from the `Identity`. For an SMB2 chain this and the `needs` check run
   once per member, each a request of its own; for an NFSv4 `COMPOUND` the
   Router runs once, its members passing its `r.Call`, and the `needs` check
   once per member, through the compound row's `Op.Members` (§4.7), so a
   member is checked against its own row;
2. the pipeline's check (§4.7) refuses with `ErrExpired` a request whose
   `Evidence` has expired, except the calls RFC 18 §3.8 lets through. It runs
   after `Resolve`, so it can let through a request that releases state
   (`RoleRelease`: a `CLOSE`, a break acknowledgement, and per request an SMB
   `LOCK` that unlocks, never one that locks), and an operation marked
   `Op.Expired` (re-authentication, logoff). An SMB `CANCEL` ends at
   `Hold.Cancels`, before this check, so it needs no mark. A write that flushes state under
   a break is refused, though a drain serves it. With its
   not-authenticated answer, a request with no context to an operation whose
   `needs` column asks for one (§4.2);
3. the `Security` stage verifies and wraps through the context's
   per-message operations (§5.5).

None is in a handler: a handler reads `r.Call` and nothing else, and no
handler builds an `Identity` or a `Call` of its own, NFSv4's included. The one
exception is an SMB quota query, whose `Find` calls carry `r.Call` without its
`Identity` ([RFC 22 Appendix E.1](rfc-22-smb.md#E.1%20Supported)).

> decision: an expired credential runs only what releases state,
> re-authenticates or logs off (RFC 18 §3.8), not the wider set a drain
> serves. A `WRITE` under a break changes data, and a second client opening in
> conflict could keep a break, and so the expired session's writes, going at
> will. Withdraw it only if RFC 18 §3.8 widens.

**The `Call` is built beside the `Identity`, never inside it.** Every service
method but `SignIn`, `Keyless`, `ServerNames`, `Spell`, `NoticeCallbacks` and
`Lease` takes a `vfs.Call`
([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)), and the same `Router`
stage builds it, as `r.Call`, once per request: the `Identity` above, and what
the request's session gives: `Session` and
`Client`, the SMB session's or the NFSv4.1 session a `SEQUENCE` names, and
`Channel`, an SMB 3.x request's `ChannelSequence`, its replay flag and whether
its command is refused when stale, to which the row's `Resolve` adds the open
the request's FileId names; its `Open` stays zero, which asks for no check,
for a request that names no FileId, and a `CREATE` still carries its sequence,
the new open's first
([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).
Where no session
names the client, the row's `Resolve` (§4.7), which the pipeline runs before
the handler, sets `Client` on the member's `r.Call` from its decoded arguments:
over NFSv4.0 the client on the state its
stateid resolves to, or for an operation that names an open or lock owner, that
owner's client, and only one confirmed under NFSv4.0 ([RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open),
[RFC 21 §5.2](rfc-21-nfs.md#5.2%20Stateids)), and for NLM the `ClientID`
of the host's client record, keyed by `caller_name` and source address
([RFC 21 §6.1](rfc-21-nfs.md#6.1%20NLM)). An NFSv3 call names no client and
leaves it zero. The protocol is not in the `Call`: the Router sets
`Request.Protocol` beside it (§4.7), and core labels the call's context with it,
since RFC 17 §3.0 keeps the protocol a label on the context, which no rule of
the service reads.

**Tested without a domain.** The package carries the initiator side of each
mechanism, used only by tests, so every exchange runs in-process:

- **Kerberos** with no KDC: the test mints a service ticket for a test
  principal, encrypted with the test keytab's own key, and the initiator turns
  it into an AP-REQ. Acceptance, AP-REP, subkeys, PAC parsing, expiry and
  replay detection run against real Kerberos messages, deterministically.
- **NTLM** from a test user's password, against the in-memory service, whose
  local store holds its NT hash. Pass-through runs in `unit` against RFC 18's
  in-memory domain controller, a kind 2 its suite holds to the real one, and
  against a real one in `integration`'s `ad-dc` option
  ([RFC 18 §10](rfc-18-identity.md#10.%20Conformance)), as
  [RFC 29 §4.11](rfc-29-test-harness.md#4.11%20Test%20doubles) has external
  systems tested.
- **SPNEGO** over both, including the mechanism-list MIC and a client that
  offers Kerberos first and falls back to NTLM.
- **RFC 4121 tokens** against the RFC's and MIT's published test vectors.
- **Each protocol's handshake** end to end over loopback: the NFS and SMB
  handlers driven by the same initiators, asserting the session's `Identity`,
  the derived keys on the SMB signing test vectors, and that every
  authenticator error becomes the logon failure and never a guest session.

All of these run per change with no network and no container. Interoperability
with real directories — MIT Kerberos, Samba as an Active Directory domain
controller, Windows clients — runs in the harness's containers after merge
([RFC 29](rfc-29-test-harness.md#4.3%20Tiers)) and in §7.5.

**What else could authenticate a client, and where it would go.** The adapter
layer offers what NFS and SMB clients can present, and no more:

| Candidate | Decision |
| --- | --- |
| OIDC, OAuth bearer tokens | no NFS or SMB client sends one. A future auxiliary service over HTTP that does (§3.1) adds a `VerifyToken` to RFC 18's authenticator returning `Evidence`; `gss.Identity`, the pipeline and every handler stay as they are. Operators' sign-in to the management API is RFC 23's, not an adapter's |
| client certificates over TLS | prove the host, not the user (§5.5's decision) |
| guest and anonymous sessions | allowed only where RFC 18 allows them ([§3.6](rfc-18-identity.md#3.6%20Anonymous%20and%20guest%20sessions)), only when the client asks for one, and decided once, in `gss`; never the result of a failure |
| channel binding of Kerberos to TLS | not offered; SMB 3.1.1's pre-authentication integrity already binds its exchange to the connection, and is SMB's |
| throttling repeated logon failures | not the adapter's: the authenticator sees every attempt with the client's address and is where a limit would be kept, and a domain account's lockout is the domain's |
| logon audit events | emitted by the authenticator, not the adapter, so a logon over either protocol appears once ([RFC 25 §4](rfc-25-observability.md#4.%20Event%20streams)) |

### 4.5 One error table per protocol

Each adapter maps the service's neutral errors
([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)) through one
table, keyed by error and, where the protocol needs it, by operation and
version:

- every error the service can return **MUST** have a row in every adapter's
  table, checked by a test that enumerates the service's errors (§7.3);
- an error with no row — a bug in the service or the table — is answered the
  protocol's server-fault status and logged at error;
- an `ErrDelay` is mapped by the cause it carries
  ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)), never by the operation;
- a row names an error's kind by a typed value — `&vfs.Delay{Cause:
  vfs.DelayRecall}`, `&vfs.StateError{Kind: vfs.StateStaleClient}` — which
  `errors.Is` matches against a value of the same type and kind only, and the
  whole class by its sentinel ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values));
- a row sees the error, the operation and the version, nothing else. An answer
  that turns on more is two kinds the service tells apart: a refused reclaim is
  `NFS4ERR_RECLAIM_BAD` while its client still owes reclaims and
  `NFS4ERR_NO_GRACE` once it has nothing left to reclaim
  ([RFC 21 §11.5](rfc-21-nfs.md#11.5%20Errors)), and the service, which knows
  every shard's grace and the client's progress through it
  ([RFC 14 §4.2](rfc-14-open-state.md#4.2%20Grace%20makes%20volatile%20state%20safe)),
  answers the second as its own kind,
  `&vfs.StateError{Kind: vfs.StateNoGrace}`, mapped by its own row;
- an error a row maps, `ErrNotFound`, `ErrExist`, `ErrAccess` or any other, is
  logged at debug, since the service logs its own faults, and a refusal at
  unwrap only once per connection, at warning (§10.3); one no row maps, and a
  handler's panic (§4.2), at error.

Who writes which rows: a protocol RFC states the rows whose answer is a
protocol choice — which status makes a client retry, reclaim or give up
([RFC 21 §11.5](rfc-21-nfs.md#11.5%20Errors),
[RFC 22 §16.5](rfc-22-smb.md#16.5%20Errors)). The rest follow
from the protocol's own specification, are not restated in any RFC, and live
only in the adapter's table. This RFC fixes that there is exactly one table per
protocol and that it is total over its declared domain (§7.3). In code the protocol's table is built
once per operation table, from the column its RFC gives that program and
version — NFSv3, NFSv4, MOUNT, NLM, NSM, SMB — so one table's operation codes
never collide with another's (NFSv3's procedure 3 is `LOOKUP`, NFSv4's
operation 3 `ACCESS`).

### 4.6 Held requests

Where the protocol has no retry signal, as for SMB, the adapter holds a request
whose answer [RFC 22 §16.5](rfc-22-smb.md#16.5%20Errors) says to hold, by its
error and cause, and answers every other at once; a held one gets the interim
response, and the call is re-driven
([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)). The re-drive is a pipeline
mechanism in `core/hold.go`, not handler code, but for the `Close` calls §4.3
puts outside its one-call rule, which their handler retries. The
adapter alone counts what it holds, and the service counts nothing about holds:

- a held request holds no worker between attempts; it is a timer and the
  decoded request. A request held between attempts keeps its record's `Buf`
  until its final answer, write data or not, since `core` cannot tell which
  decoded arguments point into the record (§4.7 adds no release hook); a
  parked request releases it as its handler returns `ErrParked`, having copied
  out what it needs, so a waiting lock or change notification holds no receive
  bytes;
- **every call carries `vfs.WithHold`**, the most it may wait inside the service
  behind a running clone ([RFC 17 §5.9](rfc-17-vfs.md#5.9%20Copy%20and%20clone)):
  the request's remaining deadline for NFSv3, NFSv4.0 and NLM; for NFSv4.1, the
  remaining deadline, with the session's wait gate admitting a wait while fewer
  than the larger of 1 and a quarter of the session's slots are so waiting, so
  the session keeps slots moving
  ([RFC 21 §9.3](rfc-21-nfs.md#9.3%20NFSv4.2%20operations)); for
  SMB, what is left of the request's hold;
- **SMB counts per connection, with a floor.** Requests held — waiting in the
  service under `WithHold`, or between re-drives, but not a parked waiting lock
  or change notification (§4.7's `Park`), which holds no record, no worker
  and at most a small reply —
  are counted per connection
  against a floor of 256 requests and 32 MiB of receive charge, each counted at
  its record's whole charge, class and overhead, and past it against
  the node's hold pool
  ([RFC 24 §4.3](rfc-24-resources.md#4.3%20Held%20requests%3A%20where%20their%20bytes%20go));
  a request neither can take, when its hold starts on an error the service
  returned, is answered `ErrDelay` of `DelayResources` at once (SMB's
  `STATUS_INSUFFICIENT_RESOURCES`, §6.3), holds nothing and is counted
  (§10.1). A call still in the service when its interim goes out is counted
  and not refused while it runs, as below. The count lives and dies
  with the connection, so it needs no key across processes;
- **the interim response is the adapter's.** An SMB request still in the
  service 1 s after it reached it, a call waiting behind a clone, gets its
  interim `STATUS_PENDING` from the adapter's own timer, and one answered an
  error whose row has a `Hold` gets it at once, as its hold starts, so nothing
  crosses into the service to announce a hold. A call still in the service
  gets its interim only in a buffer the reply pool has at once (`BufPool.TryGet`), tried
  once; with none, it goes on unannounced and is answered as any other call.
  A row that is `Unannounced` (§4.7) gets none either way: its request runs, is
  held and is re-driven as any other, and its final reply, in the form of one
  answered at once, is the only one its client sees. The replies before it in
  its chain go out as its hold starts, since a held call keeps no reply
  reservation ([RFC 24 §4.3](rfc-24-resources.md#4.3%20Held%20requests%3A%20where%20their%20bytes%20go)).
  Such a row's handler never parks (`Park` refuses it). A drain's refusal is an
  interim whatever its row;
- each attempt re-runs the held `Invocation`'s `Resolve` and `Call` (§4.7), with
  a fresh 30 s attempt deadline inside the hold's bound (§6.4) —
  the same decoded arguments, the wire IDs resolved again, so an open closed
  meanwhile is seen;
- how long a request is held is its row's `Hold` (§4.7's `ErrorRow`),
  evaluated on each attempt's error from the hold's start, which is its
  first attempt's (§6.4); a row without
  `Hold` is answered at once with its status. But for §4.3's
  `Close` calls, a handler never chooses. The
  bounds are the protocol's ([RFC 22 §16.5](rfc-22-smb.md#16.5%20Errors)). It
  is a function because the settings behind it are live and a freeze's bound
  comes from the error itself (`Delay.Until`, a grace's end); it is on the row
  so that policy and final status stay together, and the totality test (§7.3)
  covers both: it checks every error maps, and the table holds a `Hold` on
  every row its protocol RFC holds. SMB's `New` builds each `Hold` as a closure
  over the adapter's live settings, so a held request follows the latest
  `pending_timeout` and `recall_timeout`, not its connection's snapshot:
  the one exception to a connection reading its settings once (§3.6);
- at arrival, in a table that Holds, `core` evaluates the row that maps the
  clone wait (`ErrDelay` of `DelayClone`) with the hold's start at now, and
  passes that deadline as `vfs.WithHold`; a table with no such row passes no
  `WithHold`;
- a client `CANCEL` or a closed connection ends the hold, and for a waiting lock
  calls `CancelLock` before answering ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks));
  a hold or a park its client's cancel ends is answered `ErrCancelled` (§4.7),
  which the table maps to the protocol's cancel status, unless the call took
  effect (§6.5);
- every request pending on a connection, held past its interim or parked,
  counts toward one ceiling, `Stages.MaxPending` (SMB: 511, RFC 22 §3.3). It
  is checked when a hold starts on an error the service returned, and in
  `Park` for a request not yet pending; past it the request is answered at
  once with `ErrTooManyPending`. A call whose interim the timer sends while it
  is still in the service goes pending past it, and past the hold floor with
  the hold pool full; its interim then withholds its own credits but for what
  keeps the client's balance at one, and its final reply grants the rest. A
  chain member answered before it is granted its credits in full by its own
  reply, which goes out with that interim. Where its call then returns an error whose row holds, it is
  held, checked as any hold that starts on an error the service returned, with
  no second interim. A drain's refusal, answered by an interim that no final
  follows (§4.7), holds nothing and counts toward neither the ceiling nor the
  floor. A `Park` the drain refuses once its request's interim went out, the
  timer's or its hold's, is sent nothing more, as a park the drain ends is (§4.7).

> decision: a held request's bound follows the adapter's live settings, not
> its connection's snapshot. A hold outlives the settings change it straddles,
> and the operator's new bound is the one that should apply. Overturn it if a
> client is found that breaks when a held request's bound moves.

> decision: a call announced while in the service goes pending past the
> ceiling, and past the floor with the hold pool full, because answering it at
> once could report a failure for a call that applies a moment later (§4.7's
> `Pends` decision). Its interim withholds its credits but for what keeps the
> client's balance at one, and its final reply grants the rest
> (`HoldCodec.Interim`, `HoldCodec.Final`): the client's balance falls to one,
> since the credit target counts what a withheld interim's final reply still
> owes, so no other response refills the balance past it (RFC 22 §3.3), and it
> then sends one call at a time on that last credit. That bounds the rate, not
> the count: a call sent on the last credit that the timer also finds in the
> service goes pending the same way, so while such calls stay in the service
> the pending calls grow by one per round trip, each keeping its receive
> reservation, and bytes bound them — the floor, the hold pool and those
> reservations — not a number. The balance stays at one because MS-SMB2 3.3.1.2
> requires that it never reach zero, and a client at zero could not send the lease-break
> acknowledgement such a call may be waiting on. This departs from MS-SMB2
> 3.3.4.1.2, which grants an asynchronous request's credits in its interim
> only, and from 3.3.4.3 and 3.3.4.4, which set an asynchronous final
> response's `CreditResponse` to 0. Windows grants the interim's credits to
> keep the client from stalling, but granting them all would let the pending
> count grow at the client's full rate. Past the floor with the pool full the call is not refused
> and keeps its receive reservation, where its write data already is (RFC 24
> §3.2, §4.3), which bounds the bytes. Withdraw it if the service gains a way
> to withdraw a call it has not applied.

> decision: a parked request is off the hold floor, which counts held requests
> and their records, because it holds neither: a waiting lock or a change
> notification can wait for hours and would starve the floor of the writes it
> exists for. It stays bounded in count by the pending ceiling, but for the
> calls that went pending past it in the service before they parked, and by
> the small class in reply bytes (§4.7's `Park`), of which one address's parks
> hold at most a quarter of the reply pool (RFC 24 §3.3). Withdraw it if a client
> is found that keeps the ceiling full of parks and starves its own held writes.

### 4.7 Wiring: what a protocol plugs into `core`

**Who builds what.** `node.New` builds the service, the
authenticator and the pools, and the one `Deps` that holds them; the node
builds each adapter from it with `New(Deps, Settings)`, each time reconcile
starts one
(§3.4). `New` builds the protocol's stages, its handler sets — one per program
and version for NFS, one for SMB — each holding `Deps.VFS`, and their
tables, and returns a `*core.Server` that runs them (NFS's adapter wraps it,
§3.4). Nothing is looked up
later: no registry, no global, no service in a context value. §2.5's drawing
shows the whole.

**A protocol is a framer and its stages, one job each.** `core` runs §4.1's
pipeline and calls a protocol's implementation of each stage in order. A stage
a protocol does not need is left nil and takes its default, so the auxiliary
services supply only the two stages that are required, with the stages' error
table and label:

```go
package core

// Buf in core's signatures is RFC 24's resources.Buf (§6.8), written
// *resources.Buf in code; core declares no alias of its own.

// Protocol is what one listener speaks: ONC RPC for NFS and its auxiliary
// services, SMB2 for SMB. A datagram listener runs the same stages, one record
// per datagram.
type Protocol interface {
	Framer() Framer
	// NewConn builds a connection's stages at accept; c is what they send on
	// (callbacks). NewServer also calls it once per listener with a nil c and
	// keeps only Stages.Protocol, the label of a connection closed before its
	// stages are built (§10.1), checking the stages as accept does, so a
	// missing required field fails at configured. With a nil c it reads no
	// setting, and returns stages of the same shape as for a real c, the
	// protocol's contract; a connection whose stages accept still refuses is
	// closed as a wiring fault (§10.1).
	NewConn(c *Conn) Stages
	// Tables is every operation table the protocol's Router can return.
	// NewServer checks them and resolves their series once, each compound
	// row's Members with it (§10.1), so a table without an OpTable.Protocol,
	// one whose OpTable.Versions has First past Last, or a row name two
	// tables of one OpTable.Protocol both hold, unless both set
	// OpTable.Versions and the two do not overlap, fails at configured, not
	// on a request. A compound row's Members take its table's Protocol and
	// Versions, and may share a row name with that table alone. A table
	// several listeners list is one table, known by its pointer, and checked
	// once. A table Route returns with no series resolved, one no listener
	// listed, or for a header whose Version its OpTable.Versions does not
	// hold, is a wiring fault, and closes the connection.
	Tables() []*OpTable
}

// Event is something only a protocol's own code sees happen, such as a back
// channel slot retired. core holds the closed list of them and the series
// each counts under (§10.1).
type Event uint8

const (
	CallbackSlotExpired     Event = iota // nfs_cb_slots_retired_total{reason="deadline"}
	CallbackSlotRefused                  // nfs_cb_slots_retired_total{reason="refused"}
	CallbackStatusUnhandled              // nfs_cb_unhandled_status_total
)

type Framer interface {
	HeaderLen() int
	// BodyLen reads a record's header: the length of the body that follows
	// it, and whether that body ends the record. An RPC record mark may say it
	// does not, and the reader then reads the next fragment's header and body
	// into the same record, as RFC 24 §3.2 bounds it; SMB's Direct TCP header
	// always ends it. Past the protocol's cap: an error, and the connection
	// closes.
	BodyLen(hdr []byte) (n int, last bool, err error)
	// MaxRecord is the protocol's record cap and the most fragments a record
	// may come in, 1 where every header ends its record: the reader reserves
	// the class that holds the cap before a fragment that does not end its
	// record, counts the fragments it reads, and closes the connection past
	// either (RFC 24 §3.2). A chain's joined reply is held under the same
	// bytes: the chain sends what it holds before passing them (below).
	MaxRecord() (bytes, fragments int)
	// Frame appends to dst the header of a record whose body is body bytes, in
	// one piece, and returns it. The writer calls it for every record it sends,
	// a reply, an interim or a Conn.Send message, after Wrap, and writes the
	// header and the body together; a reply buffer holds the body alone.
	Frame(dst []byte, body int) []byte
}

// Stages are a protocol's implementations of §4.1's stages for one
// connection. core fills each nil stage with its default at accept, and
// refuses stages without a required field before the connection reads, so the
// pipeline never checks for nil.
type Stages struct {
	Header   HeaderCodec // required: decode the request header, encode the reply's
	Router   Router      // required: the version's table and the Request (§4.4, §4.8)
	Errors   *ErrorTable // required: maps, with no operation, a refusal before Route returns a table: Unwrap's, Admit's, Lookup's, a header's (§4.1)
	Security Security    // §5.5; nil: messages pass unchanged
	Flow     FlowControl // §6.3; nil: the fixed cap of 64
	Replay   ReplayCache // nil: no replay check
	Hold     HoldCodec   // §4.6; nil: none, and a table that Holds, routed on stages without one, closes the connection as a wiring fault (§10.1)
	MaxPending int       // requests pending per connection, held and parked together (§4.6); 0: none pend
	// OnClose drops the connection's state. ctx is not cancelled by the
	// connection's close, and ends 30 s from the close, the request deadline
	// (§6.4); a Disconnect still failing then goes to Deps.Retry (§3.2). nil:
	// nothing.
	OnClose  func(ctx context.Context)
	Protocol string      // required: the label of what a request records before Route returns its table (§10.1)
}

type HeaderCodec interface {
	// Decode reads the header at off in the record: 0, then each member's Next.
	// A header that does not decode comes back with its error when enough
	// decoded to address a reply, which Stages.Errors maps; with a nil Header
	// nothing can be answered, and the connection closes. Either error is the
	// codec's own, never ErrDecode: the pipeline wraps it (ErrDecode), unless
	// the Header is not nil, is not a chain member's (a header at off 0 whose
	// Next is 0 is not one), and Stages.Errors has a row that sets CloseAfter,
	// answers a status other than the fault or success, and that Map matches
	// for the error with no operation, at the header's version, by errors.Is:
	// a typed refusal the protocol declares for one header shape. Such an
	// error reaches that row unwrapped, and the row answers it, closing after
	// the reply (ErrorRow). Any other error is wrapped, a row without
	// CloseAfter, a NoReply row or a Hold row included, so a client's garbage
	// keeps the decode answer. Where a header must be checked before it is
	// answered, one that does not decode but can address a reply comes back
	// with no error, and the codec leaves its refusal to Unwrap: SMB's does,
	// whose message ID Unwrap takes first (§5.5). A header refused for its own
	// next step reports, as Next, a step the walk refuses, so the chain ends
	// there.
	Decode(rec *Buf, off int) (Header, error)
	// Encode writes the reply's header for s and, where s is a failure
	// answered with a status alone (RFC 22 §16.5 names SMB's exceptions),
	// what a reply carrying s alone needs, which is the whole reply of every
	// request answered with a status alone, a compound refused whole after its
	// own Decode included, since its EncodeHead serves only a compound whose
	// members run: SMB's error response (RFC 22 §16.5), an NFSv4 COMPOUND's
	// status, tag and empty results, RPC_MISMATCH's and PROG_MISMATCH's lowest
	// and highest versions (RFC 21 §11.5).
	Encode(h Header, s Status, out *Buf) error
	Chain(out *Buf, prev int) error            // points the reply at prev to the one appended after it (SMB2's NextCommand, padded to 8); nil-op where nothing chains
	// Args is the argument bytes of message h in rec, located as Decode and
	// Unwrap left them: past an RPC call's credential and verifier, or in an
	// encrypted SMB message's decrypted payload.
	Args(rec *Buf, h Header) []byte
	// ReplyLen is the most Encode writes for h, a status-alone body included,
	// with Chain's padding to 8 and the transform Wrap adds in place: the
	// pipeline reserves Bound(room) + ReplyLen(h), and ReplyLen(h) alone for a
	// reply carrying a status alone (RFC 24 §3.3). For a compound row's message it
	// also covers the compound's head and one result's head, the head of a member
	// that does not decode, which no member's own head stands for: the runner
	// counts each decoded member's head beside its bound (§4.3). An NFSv4
	// COMPOUND's head counts its tag at the real length Decode read with the
	// RPC header, not at a 1 MiB worst case, so the tag does not by itself lift
	// a COMPOUND out of RFC 24's small class (RFC 21 §11.5).
	ReplyLen(h Header) int
	// HasResult reports whether a reply of status s carries the row's result
	// after what Encode writes; where it does not, the pipeline encodes no
	// result, the row's fail arm included. An RPC reply carries one only when
	// accepted with SUCCESS: every other accept state, PROG_MISMATCH's
	// versions written by Encode, and every rejected reply, RPC_MISMATCH and
	// AUTH_ERROR, ends at its header (RFC 5531 §9). An SMB2 reply always does.
	HasResult(s Status) bool
}
type Router interface {
	// Route returns the version's table and the Request; prev is the member
	// before a related one, else nil. A refusal comes back with its table
	// whenever Route has chosen one, and is mapped by that table with no
	// operation; with no table, by Stages.Errors. Route is never called after
	// an earlier stage refused, so no unverified header reaches it.
	Route(h Header, prev *Request) (*OpTable, *Request, error)
}
type Security interface {
	// Unwrap decrypts or verifies; an encrypted SMB message yields its inner
	// header. prev is the member before a related one, else nil: the IDs a
	// related member inherits (SMB's all-ones SessionId) are taken from it
	// before the check, so the check never runs against an unresolved ID.
	// A refusal that can be answered comes back with the header (a bad
	// signature, an unsigned request where signing is required, a failed GSS
	// verifier, integrity or privacy check, and, with ErrDecode, a malformed
	// SMB header), which carries §5.5's verdict:
	// the key its answer is signed under, or none, and whether it may be
	// sealed. It is answered, wrapped under that header, and the connection
	// kept. Unwrap names its own refusals, ErrDecode included, and core passes
	// them unchanged (ErrDecode). A nil Header with its error says close:
	// nothing is answered, and
	// the pipeline closes the connection through Conn.Close with that error (a
	// message that fails decryption, or an inner header too short to be one,
	// misaligned, naming a command code no request carries (MS-SMB2 2.2.1.2),
	// or, for an unrelated member, naming another session than the transform
	// header). Unwrap returns a header or an error, never neither: core
	// closes a connection whose Unwrap returns neither as it closes one with a
	// nil Header, under the close reason unwrap, with an unexported error of
	// its own, so the close is counted and logged with a cause.
	Unwrap(h Header, rec *Buf, prev Header) (Header, error)
	// Wrap signs or encrypts in place, a chain once per record (§4.7). The
	// refusal of a header that failed Decode is not passed to it, alone or
	// in a chain's record, which it splits (§4.7); a refusal at Unwrap is,
	// under the header Unwrap returned with it, whose verdict §5.5 states.
	Wrap(h Header, reply *Buf) error
}
type FlowControl interface {
	// Admit waits within ctx for a slot, a credit or the cap's place; under a
	// ctx already ended it tries once, as RFC 24 §2.5's Reserve does, and where
	// it would wait returns an error wrapping ctx's error, so a chain member
	// learns it would wait before it waits (below). Any other error is a
	// refusal, which Stages.Errors maps.
	Admit(ctx context.Context, h Header) (release func(), err error) // slot, credit or cap; the reader waits here
	// InFlight is the requests admitted and not yet released, and the most
	// it admits at once: its cap, its slots or the credits it has granted, 0
	// for a flow with no cap. core reads it as each request is admitted, for
	// §10.1's per-connection series.
	InFlight() (n, limit int)
}
type ReplayCache interface {
	// Lookup returns a fresh copy of a cached reply, charged to a reply
	// reservation of its size (RFC 24 §3.3) that waits under ctx, as the
	// pipeline's own reservation does; the pipeline wraps the copy in place
	// and sends it. Or a sequence error, or the reservation's ErrDelay of
	// DelayResources past ctx's deadline, either mapped by Stages.Errors; or
	// nil, nil to run. Every request asks it first under an ended ctx, a
	// chain's member as one alone (§4.7).
	//
	// ponytail: the copy is reserved under no client's key, since a stage is
	// handed none, so a chain copies a hit into a buffer of its own (§4.7).
	// Only the test protocol both chains and returns copies: SMB's replay is
	// the open's (RFC 22 §6.5) and returns none, and NFS's reply caches serve
	// no chain. Hand Lookup the client's key, and drop the copy, when a
	// protocol that chains returns copies.
	Lookup(ctx context.Context, h Header) (*Buf, error)
	// Store keeps its own clear copy of a cacheable row's encoded reply, taken
	// before Wrap; the caller's reply is then wrapped in place. It is called
	// only where a Cacheable row ran (§4.7): NFSv3's and NFSv4.0's
	// duplicate-request cache so never replays a delay or a fault to a
	// retransmission of a call that did not run, and NFSv4.1's slot, reached
	// through SEQUENCE's Cacheable row, commits its sequence here and keeps
	// the reply as RFC 21 §3.1 says.
	//
	// ponytail: the copies Store keeps for NFSv3's and NFSv4.0's duplicate
	// request cache and for SMB's replay are charged to no pool; RFC 24 §4.5
	// charges only NFSv4.1's slot cache. Charge them to the connection-state
	// pool when a replay cache's size shows in a profile.
	Store(h Header, reply *Buf)
	// Drop tells the cache that a request whose Lookup returned nil, nil
	// ended with nothing stored: refused at Route or before its handler,
	// ended with no reply, answered with a reply Store is not handed, or the
	// connection's close or the drain's deadline ended the call itself. A
	// cache that marks a looked-up call in progress, so a retransmission
	// arriving while the first send runs is answered with no reply through
	// Stages.Errors, clears the mark here; one that keeps no such mark does
	// nothing.
	Drop(h Header)
}
```

| Stage | NFSv3, MOUNT, NLM, NSM | NFSv4.x | SMB |
| --- | --- | --- | --- |
| Header | RPC call and reply header | RPC header | SMB2 header (and transform header) |
| Router | (program, version) to table; AUTH_SYS or GSS to `Identity` | version 4 to its one table; the minor version selects each row's `Versions`, and one not served is refused with `ErrVersion` (§4.8) | its one table, the dialect selecting each row's `Versions` (§4.8); session to `Identity` |
| Security | GSS on every connection, passing a call of another flavour unchanged | GSS on every connection, as for NFSv3 | signing and encryption |
| Flow | nil: the cap of 64 | 4.0: nil; 4.1: the session's slots | credits |
| Replay | NFSv3: a duplicate-request cache (§11 question 2); the others nil | 4.0: the same cache; 4.1: the slot's reply cache | nil: `Security` holds the message-ID window (§5.5), and the primary checks the channel sequence and replay ([RFC 22 §6.5](rfc-22-smb.md#6.5%20Replay)) |

Each stage is tested alone, without a socket: header codecs and security on
golden and specification vectors, flow and replay as state machines, the
router on a table of versions (§7).

**Sessions span connections; the protocol owns them.** An SMB session with
several channels, an NFSv4.1 session bound to several connections: a
`Protocol` owns one session registry and hands it to every connection's stages
at `NewConn`. A connection's `OnClose` drops its reference to each session it
carried; for an SMB session the last drop calls `Disconnect`, and the
per-session cleanup wait of §3.2 lives in the registry. An NFSv4.1 session
outlives its connections and ends only by `DESTROY_SESSION` or its client's
expiry. A lost node's sessions are treated as disconnected at its node
lease's lapse ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)), so no one calls
`Disconnect` for them. ID tables that belong to a session — `FileId`s,
stateids — live with the session, not the connection.

**A row is typed, and keeps its stages apart.** An operation table maps an
operation code to a row; the row's `Decode` returns an `Invocation` that `Bind`
filled, so the
pipeline can reserve the reply bound before the call, a held request can re-run
from resolve, and the compound runner can loop over operations:

```go
type OpTable struct {
	Ops    map[uint32]*Op
	Errors *ErrorTable // §4.5; per operation table, so NFSv3 and NFSv4 map differently
	Holds  bool        // §4.6: SMB holds and re-drives what RFC 22 §16.5 holds, by error and cause; NFS answers every error at once
	// Protocol is the label of every series this table's requests record from
	// Route on (§10.1), set after NewOpTable as ReadOp is; NewServer refuses a
	// table without one (Protocol.Tables). A compound row's Members take their
	// parent's.
	Protocol string
	// Versions narrows the versions the Router returns this table for, set
	// as Protocol is; nil is every version, as ErrorRow.Versions is. Only a
	// protocol serving the same operations from one table per version sets
	// it: testproto's two tables take {1, 1} and {2, 2}, and NFS and SMB set
	// none. A compound row's Members take their parent's. NewServer refuses
	// one whose First is past its Last, and compares
	// the row names of two tables of one OpTable.Protocol unless both set
	// Versions and the two do not overlap (§10.1's op). A table Route returns
	// for a header whose Version it does not hold closes the connection as a
	// wiring fault (Protocol.Tables).
	Versions *Range
	// ReadOp reads the operation code at the head of a compound member's bytes,
	// and how many bytes it took: NFSv4's argop. Set on a table that is a
	// compound row's Members; nil elsewhere. Its error is the codec's own,
	// which the pipeline wraps (ErrDecode).
	ReadOp func(b []byte) (op uint32, n int, err error)
	// EncodeResult writes, before a member's own Encode appends its body, what
	// the protocol puts ahead of each result: NFSv4's resop and status. Its
	// length is the same whatever the code, status and version, so the runner
	// measures it once and counts it beside each member's bound. Set with
	// ReadOp; nil elsewhere.
	EncodeResult func(out *Buf, op uint32, s Status, v Version) error
}

type Op struct {
	Code      uint32
	Name      string
	Versions  Range // first and last version or dialect served
	Needs     Needs // nothing < negotiated < session < tree; plus a current filehandle
	Cacheable bool
	Role      Role  // what the operation always does to state (§3.1, §4.4); per request: Invocation.Role
	Expired   bool  // runs on an expired credential: re-authentication, logoff (§4.4; RFC 18 §3.8)
	Decode    func(body []byte, v Version) (inv Invocation, n int, err error) // n: the bytes of body it consumed; err is the codec's own, which the pipeline wraps (ErrDecode)
	// Fail writes the body a member's result carries when its arguments did
	// not decode, nil where the result's failure arm is void. Row derives it
	// for every row from the reply's zero value, the fail arm the Encoder
	// contract writes for a nil reply: NFSv4's SETATTR4res is a struct, status
	// then attrsset, so its refusal carries the empty bitmap (RFC 21 §11.5),
	// and a void arm writes nothing.
	Fail      func(out *Buf, v Version) error
	// FailBound is the bytes Fail writes at v, which Row measures from the
	// zero reply; MaxWire would count the success arm too. A compound counts it
	// with the member's result head, so a failure body is part of the reply's
	// reservation and record-cap check wherever one is written (§4.3). nil
	// where there is no Fail.
	FailBound func(v Version) int
	Members   *OpTable // non-nil on a compound row (NFSv4's COMPOUND): its members' table, which the runner decodes from after n (below)
	// MaxMembers is a compound row's cap (§4.3): the runner refuses an
	// Invocation.Count past it with ErrTooLong before it decodes any member.
	// NewOpTable refuses a row with Members and no MaxMembers.
	MaxMembers int
	Unannounced bool // gets no interim (§4.6): SMB's NEGOTIATE, SESSION_SETUP and TREE_CONNECT (RFC 22 §16.5)
	FailsRelated bool // its failure is the answer of a chain's related members after it (§4.3): SMB's SESSION_SETUP, TREE_CONNECT and CREATE
}

// Invocation is one decoded operation: closures over the decoded request and
// its reply. A struct, not an interface. Bind produces it for every row but a
// compound row, whose Decode the protocol writes and which builds its
// Invocation directly, setting Count from the arguments it decoded.
type Invocation struct {
	// Bound is the reply bound (§4.2) for room: the operation's own reply,
	// without ReplyLen(h). An NFS READ's or READ_PLUS's row clamps its count
	// in its hook so the bound fits room, never lowered below one byte, and
	// refuses with ErrReplyTooBig where room cannot hold one byte, which refuses
	// the compound (§4.3); in an NFSv4.1 session the hook also caps the count at
	// what is left of the session's ca_maxresponsesize, read from r.State
	// (RFC 21 §2.3). It answers nil to run, ErrReplyTooBig to refuse, or, at the
	// third ask only, an error its protocol's table maps: an NFSv4.1 member over
	// the cached size answers the error its table maps to
	// NFS4ERR_REP_TOO_BIG_TO_CACHE (§4.3). Its handler reads the clamped count from its decoded
	// request: core never reads it. MOUNT's EXPORT row, whose list reply no
	// count in its request sizes, returns the directory class's 64 KiB, or
	// room where that is less (RFC 21 §6.3). Every other row ignores room and
	// answers nil. core first calls it with Framer.MaxRecord's bytes less ReplyLen(h),
	// for a call outside a compound the smaller of that cap and the reply
	// pool's largest reply less it, and a compound's runner again with each
	// member's room, before any
	// member runs, and a third time with that room just before the member
	// runs, when an error refuses that member alone, after the members before
	// it ran (§4.3); so a count is only ever lowered.
	Bound   func(r *Request, room int) (n int, err error)
	Resolve func(r *Request) error                     // wire IDs to service values
	Call    func(ctx context.Context, r *Request) error // the handler
	// Encode runs on every request that gets a final reply, so its reply may
	// be nil: the request refused before Call, or a handler that returned
	// (nil, err). An encoder accepts a nil reply, for which HeaderCodec.Encode
	// has written the status and what it needs alone: the encoder writes only
	// what its operation's reply carries beside them (RFC 21 §11.5, RFC 22
	// §16.5).
	// A handler may return a reply with its error, as an NFSv3 failure carries
	// its WCC data: Call keeps whatever reply the handler returned.
	Encode  func(out *Buf, v Version) error
	// Handle is the filehandle the request's own arguments name (a PUTFH's),
	// read before Resolve, which core hands the service to learn a draining
	// request's move target (§3.1); the service resolves it, core never parses
	// it. nil: the request names none.
	Handle func() (vfs.Handle, bool)
	// Count is a compound row's: the members its arguments say follow, set by
	// that row's own Decode. 0 on every other row.
	Count int
	// EncodeHead is a compound row's, set by that row's own Decode over what it
	// decoded: it writes the compound reply's head, ahead of its results,
	// NFSv4's status, the request's tag and the count of results. Its size
	// MUST NOT depend on s or n, so the runner writes it once before the
	// members run and again, over its own bytes, once their status and count
	// are known. nil on every other row. A compound row whose Decode returns
	// no EncodeHead is the protocol's wiring at fault: core closes the
	// connection with an error naming the row, as nothing could write the
	// reply's head; an EncodeHead that fails, or writes the head again at
	// another size, closes it as a wiring fault too.
	EncodeHead func(out *Buf, s Status, n int, v Version) error
	// Role says what this request does to state: an SMB LOCK whose elements
	// unlock releases it, a WRITE to an open under a break flushes it, an
	// NFSv4 OPEN that claims a delegated open flushes it. It is called in
	// two cases only. Judging a single-reply compound whole while draining
	// (below), the runner calls it before Resolve, and it reads only the
	// decoded arguments and the state an explicit stateid among them names.
	// Everywhere else it is called after Resolve, and only while draining or
	// on an expired credential, so a request served normally pays for no
	// second lookup. nil: Op.Role decides alone.
	Role func(r *Request) Role
}

// Role is what a request does to state the service waits on. It decides what
// still runs while draining (§3.1) and on an expired credential (§4.4).
type Role uint8

const (
	RoleNone    Role = iota // refused while draining and on an expired credential
	RoleContext             // sets a compound's context or only reads attributes (SEQUENCE, PUTFH, GETATTR, RENEW): served while draining
	RoleFlush               // flushes state the service waits on: served while draining
	RoleRelease             // releases it (CLOSE, an unlock, a break acknowledgement, DELEGRETURN): served while draining and on an expired credential
)

// Bind joins a row's codec pair and handler, type-checked against each other,
// and returns the row's Decode.
func Bind[Req, Rep any](
	dec func(b []byte, v Version, req *Req) (n int, err error), // n: the bytes of b it consumed, which Decode returns
	bound func(r *Request, req *Req, room int) (n int, ok bool), // Invocation.Bound: an NFS READ's or READ_PLUS's clamps its count in req to room, never lowered below one byte, ok false where room cannot hold one, which Bind makes Invocation.Bound's ErrReplyTooBig; MOUNT EXPORT's returns 64 KiB, or room where less (RFC 21 §6.3); any other ignores room
	resolve func(r *Request, req *Req) error, // nil: the operation names no wire ID
	role func(r *Request, req *Req) Role,     // nil: Op.Role decides alone
	handle func(req *Req) (vfs.Handle, bool), // nil: the arguments name no filehandle
	h Handler[Req, Rep],
	enc func(rep *Rep, v Version, out *Buf) error,
) func([]byte, Version) (Invocation, int, error)

// Row is the row of one ops file's handler, and how every row but a compound
// row is built. It infers Req and Rep from h, takes their decoder and encoder
// from the protocol's generated codec (§5.1), and returns the Op whose Decode
// is Bind's over them, with Code, Name and Needs set. A structural decode
// error is answered the table's garbage-arguments or invalid-parameter
// status, the same for every row (§4.2). A failure reply carries its
// protocol's fail arm, never the status alone: an XDR fail arm has a body even
// when the handler filled none (WRITE3resfail's wcc_data, two FALSEs when
// empty), so the encoder writes the arm whole from the reply the handler
// returned beside its error, or an empty one; Row derives Fail and FailBound
// from that same zero value, measuring the arm it writes, so a compound member
// whose arguments did not decode carries the same arm, a void one writing
// nothing; SMB2 answers a failure with its
// ERROR body, which the header codec writes, not Rep, but for RFC 22 §16.5's
// exceptions, whose handler marks the request's State. Rep is the
// operation's result past the status, its zero value its fail arm: an arm its
// status selects is an arm field, a pointer the encoder writes whole when set
// and skips when nil, with no discriminant, since the status before it is
// one; a handler sets exactly the arm its status selects, at most one. For
// SMB2 the fail arm past the status is the header codec's ERROR body, so its
// encoder writes nothing from nil. A CREATE
// returns its reply beside STATUS_STOPPED_ON_SYMLINK, as an NFSv3 failure
// returns its WCC data (Invocation.Encode), and its encoder writes the whole
// ERROR body with the symlink data. A
// security QUERY_INFO does the same beside STATUS_BUFFER_TOO_SMALL, with the
// size needed (RFC 22 §16.5). A handler returns its reply by value (§4.3). The
// columns Row does not take — Versions, Cacheable, Role, Expired, Unannounced,
// FailsRelated —
// are set on the Op it returns where a row needs other than their zero value.
func Row[Req, Rep any, PReq Decoder[Req], PRep Encoder[Rep]](
	code uint32, name string, needs Needs,
	h func(ctx context.Context, r *Request, req Req) (Rep, error),
	hooks ...Hooks[Req],
) *Op

// Decoder and Encoder are what the generator writes for every tagged request
// and reply struct; Row's constraints, so a struct the generator never saw
// does not build. The generator emits MaxWire on every reply; a reply whose
// tags do not bound it fails generation unless its row passes its own Bound.
type Decoder[T any] interface {
	*T
	DecodeWire(b []byte, v Version) (n int, err error)
}
type Encoder[T any] interface {
	*T
	EncodeWire(v Version, out *Buf) error
	MaxWire(v Version) int // the reply's largest encoding at v under its tags' maxima
	IsZero() bool          // needed since Rep is returned by value (§4.3)
}

// Hooks are Bind's optional arguments, typed against the row's request; at
// most one. Every nil field is nil to Bind, but Bound, whose nil is Rep's
// MaxWire at the request's version.
type Hooks[Req any] struct {
	Bound   func(r *Request, req *Req, room int) (n int, ok bool) // a reply sized by the request: READ's count, QUERY_INFO's OutputBufferLength; or a fixed size for a list the request does not size: MOUNT EXPORT's
	Resolve func(r *Request, req *Req) error
	Role    func(r *Request, req *Req) Role
	Handle  func(req *Req) (vfs.Handle, bool)
}

// NewOpTable builds a table and checks it: codes unique; names, lower-cased,
// unique (READ and Read are one name), not empty and of lower-case letters,
// digits and underscores only, each refused naming the row (§10.1's op);
// ranges well formed, no ErrorRow.Hold unless
// holds, and, where it holds, a row answering
// ErrCancelled for every operation and version (one naming neither Ops nor
// Versions that replies at once with a status other than the fault or
// success) and no row for it, whatever its Ops or Versions, that holds, sends
// no reply or answers the fault or success, since a cancel ends a hold or a
// park of any operation and is answered (§6.5). As in NewErrorTable, a
// protocol's typed row for a cancel value of its own, which the bare
// ErrCancelled does not match, is not checked.
// Where a row has Members, it also demands a MaxMembers on it, a ReadOp and an
// EncodeResult on its Members, and rows of
// errs for ErrTooLong and ErrReplyTooBig naming neither Ops nor Versions,
// since the runner refuses a compound with either (§4.3). Where it holds, it
// also demands a typed row for &vfs.Delay{Cause: vfs.DelayResources} naming
// neither Ops nor Versions that replies at once with a status other than the
// fault or success, and no typed row for that value, whatever its Ops or
// Versions, that holds, sends no reply or answers the fault or success, so no
// refusal of a node pool starts a hold (§6.3).
func NewOpTable(errs *ErrorTable, holds bool, ops ...*Op) *OpTable

// Version is a protocol's version, minor version or dialect; Range a closed
// span of them. For NFSv4 a Version is the minor version, so Range{0, 0} is
// NFSv4.0 alone: NFS's header codec reads a COMPOUND's tag and minor version
// with the RPC header, and a procedure of version 4 other than COMPOUND (NULL)
// carries none and has Version 0. Version is an alias, so a generated codec,
// which does not import core (§7.1), meets Row's Decoder and Encoder with a
// uint32.
type Version = uint32
type Range struct{ First, Last Version }

// Needs is §4.2's ordered precondition, plus a flag for a current filehandle.
type Needs uint8

const (
	NeedsNothing Needs = iota
	NeedsNegotiated
	NeedsSession
	NeedsTree
	NeedsFH Needs = 1 << 7 // or-ed with one of the above
)

// Status is a protocol's wire status: an NFS stat, an RPC accept or reject
// state, an NTSTATUS.
type Status uint32

// ErrorTable maps a service error to a Status (§4.5). Map takes the most
// specific row that matches, in a total order: a row whose Err has an Is
// method, as the service's typed values do, before one whose Err is a plain
// value, a sentinel; then, among those, a row naming
// Ops and Versions, Ops alone, Versions alone, neither. A NotFailure row is
// taken only where no other row matches (Map). NewErrorTable refuses
// two rows equal in that order that can match the same error, operation and
// version, and a table with no row answering ErrDecode for every operation
// and version (one naming neither Ops nor Versions that replies at once with
// a status other than the fault or success), or with a row for it, whatever
// its Ops or Versions, that holds, sends no reply or answers the fault or
// success: a header's decode error has no operation, and a client's garbage
// must reach neither the fault status (§10.1) nor success. A protocol's typed
// row for a decode value of its own, which the bare ErrDecode does not match,
// is not checked: it wins for that value alone (§4.5). A zero Status is
// success in every protocol here, and a row marked NotFailure answers a
// status its protocol counts as no failure for the operations it names.
// Every other status is a failure, which ends a compound there and, of a row
// marked FailsRelated, fails the related members of a chain after it (§4.3).
// NewErrorTable also refuses a
// CloseAfter row that sets NoReply, Hold or NotFailure, and a
// NotFailure row that names no Ops, whose Status is zero or the fault, that
// sets NoReply, Hold or CloseAfter, or whose Err a value of vfs.Errors() or
// Errors(), which every operation shares, matches (errors.Is(value, Err)):
// such a row would let the members after any failure run.
type ErrorTable struct{ /* unexported */ }
type ErrorRow struct {
	Err      error    // matched with errors.Is: a sentinel matches its whole class, a typed value its own kind only (RFC 17 §4.3)
	Ops      []uint32 // nil: every operation
	Versions *Range   // nil: every version
	NoReply  bool     // no final reply (ErrDraining, and ErrMoved where no move signal fits, §3.1); a table that Holds sends an interim granting the request's credits, unless the request already had one; Status unused
	// CloseAfter closes the connection once Status is sent, after the records
	// already handed to the writer have gone out; Conn.Close, which drops
	// them, is not used for it. Once such a refusal is mapped the connection
	// reads no further record: its status waits for a buffer on the reader of a stream connection,
	// within §6.4's bound, so no later record's close, nor a failed read, comes
	// before the status. It is read for the refusal of the Decode
	// error of the header of a request that is not a chain member (§4.7), on the
	// row that names that typed refusal: on the ErrDecode row, or on any other
	// error, a chain member's header included, it is not read. A row
	// that sets it beside NoReply, Hold or NotFailure is refused by
	// NewErrorTable: a close with no reply is a nil Header's (Decode), a held
	// request is answered at its deadline, and a NotFailure status lets the
	// members after it run. If no buffer for Status comes in time, the
	// connection still closes, counted as §6.4 says (status_wait or
	// reply_wait), not as refusal.
	CloseAfter bool
	// NotFailure marks Status, for the operations the row names, as one its
	// protocol counts as no failure: for SMB the pairs RFC 22 §16.5 lists,
	// MS-SMB2 3.3.4.4's but the named-pipe READ and FSCTL_DFS_GET_REFERRALS,
	// which never arise, and FSCTL_GET_REPARSE_POINT's (its Appendix A, note
	// 244); none for NFS. The
	// related members after it run (§4.3, MS-SMB2 3.3.5.2.7.2). Its Err is a
	// value specific to its pair (for IOCTL, one per FSCTL), returned only by
	// that pair's handler, never a sentinel that other operations or FSCTLs
	// share, which would make that status no failure for every one of them.
	// NewErrorTable refuses a row keyed on a shared service or core error
	// (above); it cannot see which handler returns the rest, so review holds
	// those, and each protocol's test pins its table's NotFailure rows (§7.3).
	NotFailure bool
	// Hold, only in a table that Holds (NewOpTable refuses it elsewhere) and
	// never beside NoReply or CloseAfter (NewErrorTable refuses it with
	// CloseAfter): a request whose latest attempt maps
	// here is held and re-driven until the deadline Hold returns, counted from
	// the hold's start, and is then answered Status. A deadline at or before the
	// attempt's time answers Status now, with no further attempt. nil:
	// answered Status at once.
	Hold     func(err error, start time.Time) time.Time
	Status   Status
}
func NewErrorTable(fault Status, rows ...ErrorRow) *ErrorTable
// Map is err's status for op at v. reply false is a NoReply row; closeAfter
// true is a CloseAfter row's, which closes the connection once the status is
// sent where the pipeline reads it (a header's Decode error, §4.7); notFailure
// true is a NotFailure row's status, after which the compound runner runs the
// next member and a chain's related ones (§4.3); an err that
// also matches a row not marked NotFailure maps to that row instead, as an
// errors.Join(pairErr, err) or a pair's error wrapping a service one does, so
// a failure is never answered as none.
func (t *ErrorTable) Map(err error, op *Op, v Version) (s Status, reply, closeAfter, notFailure bool)
// Gap is an error a table answers by no row, for Op (nil: with no operation)
// at Version: Map answers it the fault status, as unmapped (§4.5).
type Gap struct {
	Err     error
	Op      *Op
	Version Version
}
// Gaps is the check a protocol's totality test runs (§7.3): each error of
// errs that no row matches, with no operation at each version of none, and
// for each operation of ops at each version it serves. A row answering the
// fault status is a row.
func (t *ErrorTable) Gaps(errs []error, ops map[uint32]*Op, none Range) []Gap
// NotFailures is the table's NotFailure rows, which each protocol's totality
// test pins to the pairs its protocol RFC lists (§7.3).
func (t *ErrorTable) NotFailures() []ErrorRow
```

A command is one file holding its structs and its handler, and one line in
its table. The structs' tags are all the codec needs (§5.1):

```go
// internal/adapter/smb/ops/open.go
type CreateRequest struct {
	OplockLevel   uint8
	DesiredAccess AccessMask
	Name          string          `smb2:"offset=NameOffset,len=NameLength,utf16"`
	Contexts      []CreateContext `smb2:"chain"`
}
type CreateResponse struct{ /* … */ }

func (h *Handlers) Open(ctx context.Context, r *core.Request, req CreateRequest) (CreateResponse, error)

// internal/adapter/smb/ops/table.go
core.Row(smb2.CREATE, "CREATE", core.NeedsTree, h.Open)
```

**The pipeline is short because the stages are.** One request, error handling
elided — each `err` is answered as §4.1's table says:

```go
h, err := stages.Header.Decode(rec, off)  // off: 0, then each chain member's h.Next(); err is the codec's own, which the pipeline wraps in ErrDecode, but for the typed refusal §4.7's Decode passes on
h, err = stages.Security.Unwrap(h, rec, prevH) // prevH: the member before a related one
if key, ok := stages.Hold.Cancels(h); ok { endHold(key); return } // only once verified; no reply
release, err := stages.Flow.Admit(ctx, h); defer release()
if cached, err := stages.Replay.Lookup(ctx, h); cached != nil { conn.write(wrap(h, cached)); return } // a fresh copy, under a reply reservation
tbl, r, err := stages.Router.Route(h, prev) // prev: the member before a related one; tbl comes with err once chosen
op := tbl.Ops[h.Op()]               // absent: not supported
err = check(op, h, r)               // Versions, Needs (§4.2)
inv, _, err := op.Decode(stages.Header.Args(rec, h), h.Version()) // err is the codec's own, which the pipeline wraps in ErrDecode; the bytes consumed matter to the compound runner only (below)
n, _ := inv.Bound(r, min(maxRecord, replyRoom)-stages.Header.ReplyLen(h)) // replyRoom: the reply pool's largest reply; a compound's members are handed their own room (§4.3)
err = reserveReply(ctx, n+stages.Header.ReplyLen(h)) // RFC 24 §3.3
err = inv.Resolve(r)
role := op.Role
if draining || expired(r) { role = roleOf(op, inv, r) } // inv.Role(r), or op.Role where nil; not asked otherwise
if err == nil && expired(r) && !op.Expired && role != RoleRelease { err = ErrExpired } // §4.4
if err == nil && draining && role == RoleNone { err = drainErr(ctx, r, inv) } // §3.1: ErrMoved if MoveTarget names a gateway for inv.Handle's share, else ErrDraining; never per operation in a single-reply compound (below)
if err == nil { err = chain(inv.Call)(ctx, r) } // middleware; held and re-driven from Resolve until the Hold of the row err maps to passes (§4.6)
st, send, _, notFailure := tbl.Errors.Map(err, op, h.Version())
if !send { if tbl.Holds && !interimSent { conn.write(interim(h, true, after)) }; freeReply(); return } // a NoReply row: no final reply; where the table holds (SMB) and the request had no interim yet, one grants the request's credits back, and those of the chain members after it, whose headers it is handed (none outside a chain) (HoldCodec.Interim)
failed := st != 0 && !notFailure
runner.after(h, failed) // the compound runner stops a compound after a failed member, and fails a chain's related members after one whose row is FailsRelated or that Route built no Request for (§4.3)
reply := encode(stages.Header, h, st, inv)
if stored(op, inv, err, st) { stages.Replay.Store(h, reply) } else { stages.Replay.Drop(h) } // a clear copy, before Wrap; stored: op Cacheable and it ran, or for a compound row a member that ran is Cacheable (below). Every earlier return after Lookup's miss drops too
err = stages.Security.Wrap(h, reply) // a chain's replies: once, joined (below)
conn.write(reply) // the writer's queue (§6.2)
```

Until `Route` returns a table, an `err` is mapped by `Stages.Errors`, and by
the table after. The refusal of a header that failed `Decode` is not passed to
`Wrap`, one at `Unwrap` is wrapped under the header it returned (§5.5), and a
nil header closes the connection, with `Unwrap`'s error, or with `core`'s own
where `Unwrap` returned none.

For NFSv4 the RPC procedure is `COMPOUND`, a compound row: its `Members` is
the table of NFSv4's operations, each row's `Versions` naming its minor
versions (§4.8). Its `Decode` decodes the compound's own
arguments and builds its `Invocation` itself rather than through `Row` and
`Bind`, so it
can set `Invocation.Count` to the array's count; it returns the bytes
they took. The runner refuses a count past the row's `MaxMembers` with
`ErrTooLong` before it decodes any member (§4.3); otherwise it decodes exactly
`Count` members, each's operation code read with `Members.ReadOp` and its arguments
with that row's `Decode`, moving on by the bytes each returned, and refuses
bytes left after the last as the compound's decode error (§5.2), before any
member runs. It checks each member's row's `Versions` against the compound's
version before it calls that row's `Decode`: a member outside them is never
decoded, takes every byte left in the compound, as RFC 21's `ILLEGAL` row
takes the bytes after a code no version defines, and is refused with
`ErrVersion`, so a code of a later version whose arguments the earlier one
cannot parse gets the version refusal, never a decode error. Outside a drain, a member k that does not decode — its arguments
malformed, or a code its table has no row for, which RFC 21 answers from its
`ILLEGAL` row — or that is refused for its version is answered with that error once the members before it have
run; nothing past it runs, and the reply ends there. A member whose result
carries a body beside its status even on failure writes that body through the
row's `Fail`, which `Row` derives from every reply's zero value, so NFSv4's
SETATTR refusal still carries its empty attrsset and a void arm writes nothing. An SMB chain
reaches the same runner from one record, each member with its own header at
its own offset (`Decode(rec, off)`, `Header.Next`). For a single-reply
compound, its members' `Decode` and `reserveReply` run once, covering every
member, before the first runs (above, §4.3); the runner then repeats the steps from
`check` to `encode` per operation but those two, carrying the compound state
in the `Request`. An SMB chain repeats every step from the header's `Decode`
to `encode` per member, `Unwrap`, `Admit` and `Lookup` among them, since each
is signed over its own bytes and charged credits on its own. It hands
`Unwrap` and `Route` the member before a related
one, so the IDs it inherits are resolved before its signature is checked and
its handles carry over. A replay hit and a cancel build no request: a related
member after a related hit is handed the request from before the hit, which
the cached reply's call started from, and one after an unrelated hit or after
a cancel is handed none; a cancel also ends the failure of the member before
it, so the related members after the cancel are not answered that failure.
A member's failure, as §4.3 defines it, ends a compound
there. It fails the related members of a chain after it where the member's row is
`FailsRelated`, or `Router.Route` refused it; a status its row marks `NotFailure` does
neither. A compound row's reply is one buffer: the runner
writes the compound's `Invocation.EncodeHead` first, then each member's result as
`Members.EncodeResult` followed by that member's `Encode`, and last writes the
head again over its own bytes with the compound's status and the count of
results, so no result is copied.

A call **ran** when its handler was called and returned no error, or one its
table maps to a status other than the fault; `ErrDelay` does not count, and
neither does a refusal before the handler, `core`'s `ErrDecode` among them. A
single call's reply is handed to `Store` when its row is `Cacheable` and it
ran. A compound row's own `Cacheable` column is not read: the runner hands
`Store` the compound's reply when a member that ran has a `Cacheable` row.
The rule is the duplicate-request cache's, NFSv3's and NFSv4.0's: a compound
whose `CREATE` ran before a later member's delay is stored, and one of reads
alone never is, and cannot turn the cache over and evict the replies it is
kept for. NFSv4.1's slot cache keeps what [RFC 21
§3.1](rfc-21-nfs.md#3.1%20Slot%20tables) says, the whole reply of a
slot asked to cache (`sa_cachethis`), and reaches it through the same rule:
NFS marks `SEQUENCE`'s row `Cacheable`, so every compound whose `SEQUENCE`
ran is handed to `Store` whatever its later members answered, a
`GETATTR`-only one and one whose later member answered a delay included, and
`Store` commits the slot's sequence whether or not it keeps the reply (RFC
8881 §2.10.6.1.3). A compound whose `SEQUENCE` did not run changed no slot,
and `Drop` is its end. A chain encodes each member's reply, joins them with
`HeaderCodec.Chain`, which `core` calls between members only, and calls `Wrap`
once on the joined record: SMB's `Wrap` pads the chain's last reply to 8, but for
one that is alone in its record (MS-SMB2 3.3.4.1.3, a SHOULD), signs each member over its own bytes,
`NextCommand` and padding included, and encrypts the record once. The joined record is one buffer, RFC 24 §2.5's
`Join` of the members' reply buffers, which takes over their reservations: the
runner appends each reply to it, `Chain` pointing the one before at it, and the
members' bounds summed hold it, since `ReplyLen` counts `Chain`'s padding. A
chain member whose row is a compound row is refused with `ErrNotSupported`:
its one reply cannot join the chain's record, and no protocol nests one, since
NFS does not chain and SMB's compound is the chain itself.

`core` reads a record's chain from the header `Unwrap` returns for its first
message, or `Decode`'s where that refuses, and from there each member's `Next`,
an offset in the record. An encrypted SMB record's transform header names no
next, and its members' offsets count it.

A chain member is admitted only once the reply of the one before it is
encoded. The chain keeps the place the one before it was admitted to until the
member is admitted. The member is first tried under an ended context, which
tries once and does not wait. Where that try would wait, the chain gives the
kept place back and tries once more, since at a full bound the place it gave
back may be the only one free; only where that try too would wait do the
replies the chain holds go out as a record of their own, wrapped once, before
the member waits in `Admit`. So a chain splits only where it would wait
anyway, and never waits at flow control holding a place or a reply
reservation, where the place its predecessor freed may have gone to a request
queued on the reply pool behind the chain's bytes. It holds one place at a
time, however long it is, two only between a try's grant and the kept place's
return. A member `Admit` refuses on its first try holds no
admission of its own and waits for its status in the kept place; a member
refused while its chain holds no place, because it gave the place back or
admitted no member before it, holds none (below). Each member's reply
reservation is held until the joined record goes out
([RFC 24 §3.3](rfc-24-resources.md#3.3%20Reply%3A%20charged%20before%20the%20call%2C%20and%20the%20call%20waits)). It is first
tried without waiting (`BufPool.TryGet`,
[RFC 24 §2.5](rfc-24-resources.md#2.5%20Memory%20is%20reserved%20before%20it%20is%20used)). When it does not
fit at once while the chain holds reply reservations, when its reservation
would take the chain's held reservations past a quarter of the reply pool's
ceiling (§4.3), or when the record its reservation would join, as `Frame`
states it (below), would pass the protocol's record cap, `Framer.MaxRecord`'s bytes, the
replies before it go out as a record of their own, wrapped
once, and only then does the member reserve under its deadline: a chain never
waits on the reply pool while holding it, a park's interim aside
([RFC 24 §2.6](rfc-24-resources.md#2.6%20Reservations%20are%20taken%20in%20one%20order)).
A member answered with a status alone takes its status's buffer the same way:
`TryGet` first, and when it is refused the replies before it go out first,
counted as `reply_pool`; the status then waits for its buffer
([RFC 24 §3.3](rfc-24-resources.md#3.3%20Reply%3A%20charged%20before%20the%20call%2C%20and%20the%20call%20waits)),
holding no reply reservation and holding the connection's one status wait, as a
refusal alone does. It takes that wait only once those replies have gone out,
so it never waits at
[RFC 24 §2.6](rfc-24-resources.md#2.6%20Reservations%20are%20taken%20in%20one%20order)'s
step 4 holding a reply reservation (step 5). The reader takes it for a first
member it refuses, whether or not a buffer is free, so the
next such record waits on the reader, and the chain's goroutine takes it for a
later member, waiting for it in the place the chain holds, its member's own or
the kept one. A member refused while its chain holds no place, because it gave
the place back or admitted no member before it, holds none, and waits for the
one status wait on the chain's goroutine, its record's
receive charge bounding it as it bounds a refusal alone
([RFC 24 §3.3](rfc-24-resources.md#3.3%20Reply%3A%20charged%20before%20the%20call%2C%20and%20the%20call%20waits));
every other chain waiting for it holds one place, so those stay within the
connection's flow-control bound. A status waits for the one status wait and
then for its buffer within one 30 s, counted from when it starts waiting;
past it the connection closes, as for a status that finds no buffer (§6.4,
`status_wait` or `reply_wait`), so no queue behind the one status wait
outlasts 30 s.
A member's replay hit keeps the same rule. `Lookup` is first asked under an
ended context, which tries its copy's reservation once; on its `ErrDelay` of
`DelayResources` the replies before it go out first, and it is asked again
under the member's deadline. Its copy is reserved under no client's key, which
`Join` refuses beside the chain's buffers, so the runner copies the hit into a
buffer of the chain's own, taken with `BufPool.TryGet`, and releases the
cache's copy. When that try fails, the replies before it go out first and the
hit goes out in a record of its own, so nothing waits while holding the
cache's copy. These splits count as `reply_pool`.
The record cap keeps a joined record within what one `Frame` header can state:
SMB's Direct TCP length is 3 bytes, and a quarter of a large node's reply pool
can pass it ([RFC 22 §3.3](rfc-22-smb.md#3.3%20Sizes%20and%20credits)). It is
measured as `Frame` states the joined record, after `Wrap`: the replies held,
as encoded, `Chain`'s padding between them, and `ReplyLen` of the first
member's header, which bounds what `Wrap` adds to the record, with the next
member's reservation on top.

> decision: `core` counts the record as `Frame` will state it, padding and
> `Wrap`'s growth included, so no protocol needs a margin under its frame
> limit. The ceiling: `ReplyLen` of the first header is a bound, not the
> transform's exact size, so a chain can split a little short of the cap.
> Count the transform exactly if such splits are seen to cost a record.

A single operation's reply stays under the cap through its protocol's
per-operation bound (§4.2), not through its class: SMB's cap, 8 MiB and 4 KiB,
is the large class's capacity, but an RPC record's, 1 MiB and 4 KiB
([RFC 21 §2.3](rfc-21-nfs.md#2.3%20Transfer%20sizes)), is below it, so an NFS
reply is kept under the cap by its operation's bound alone. A single-reply
compound can draw a larger class, and one whose reply bytes would pass the cap
has each `READ` and `READ_PLUS` clamped by its row's `Bound` hook, or is
refused where one would be left less than one byte (§4.3), so only a joined
record can pass it. A member `Unwrap`
refuses splits the chain: the replies before it go out first, joined and
wrapped once; its refusal goes out next in a record of its own, wrapped once
under its own header as §5.5 says, with the replies of the related members
after it, each answered the refused member's status with no call; and the next
unrelated member starts a new record, and the chain runs on. A member whose
header fails `Decode` splits the chain the same way, but its refusal's record
is not passed to `Wrap` (§5.5), so no `Wrap` of a joined record reaches it.
The chain runs on past a refused member only when that header's `Next` is a
valid step, forward and inside the record; a bad step ends the chain: nothing
past it is read, and once the records before it are sent, within the close's
grace, the connection closes (`Conn.Close`), since the members past it can be
neither read nor answered and their message IDs and credits would wait out the
client's timeout. With a nil header from `Decode` or `Unwrap` the
connection closes and nothing more is sent. Each such split is counted in
`adapter_chain_splits_total` (§10.1).

A member before the last that the service answered an error whose row holds
(an `ErrDelay`, a grace, an unavailable share), so applied nothing, is
answered in one of two ways, as `HoldCodec.Pends` says for that error: at once, the runner replacing the
error with `ErrNotLast` before its table maps it, since a hold row's
status speaks for a hold that will not happen, while its span records the
error the service returned (§10.2), and the chain goes on; or pending, as the last member is, the
replies before it and its interim going out as one chain and the members after
it running once it has answered, their replies chained after its final one.
The runner does both; which one each cause takes is RFC 22's (before the
last, Windows goes pending only for a `CREATE` that triggers an oplock break,
and answers any other `STATUS_INTERNAL_ERROR`, MS-SMB2 3.3.5.2.7). A member before the last whose
interim the timer sends while it still waits in the service (§4.6) always goes
pending, and where its call then returns an error whose row holds, it is held as the
last member is, with no `Pends` asked. A
member before the last never parks: `Park` refuses it with `ErrNotLast` before
anything is sent, and its table maps that error. A member whose row is
`NoReply` (a drain's refusal) stops the chain: the members after it do not
run, and the client replays them once it reconnects. In an SMB chain, where
each member has its own reply, the members before it stay applied and are
answered: their replies go out chained with the refused member's interim,
which grants its credits and those of the members after it, and no final
reply follows. The members after it are not otherwise decoded, so the runner
decodes only their headers, with `HeaderCodec.Decode`, and hands them to
`HoldCodec.Interim` as `after`. That costs one header decode per later member,
into a slice taken from a `sync.Pool` and put back once the interim is encoded
(a connection runs up to its cap of requests at once, so no per-connection
slice is safe), and only on a drain's refusal.
A later member whose header `Decode` refuses ends the chain there: the interim
grants the credits of those before it that decoded, and nothing past it is
read. One before it that went pending gets its final reply as usual.

> decision: the credits of the members after a refused one are granted from
> headers no `Security` stage verified, since those members are never
> unwrapped. The grant is bounded by `Interim`'s sum, which saturates at the
> connection's credit target, so a forged value grants a client at most the
> target it could already hold. Verify each header before granting if a client
> is found that turns such a grant into more than the target.

An NFSv4 `COMPOUND` has one reply, and a results array cut short under
`NFS4_OK` is malformed (RFC 8881 §16.2.3), so a `NoReply` refusal in it leaves
the whole RPC unanswered. **While draining, the runner judges a single-reply
compound whole, before any operation runs**: it decodes every operation and
takes each one's role from the operation and its own arguments alone, never
from state an earlier operation in the compound would set — `Op.Role`, or
`Invocation.Role` over its decoded arguments and the state an explicit
stateid among them names as the compound arrives. An operation naming the
current stateid takes `Op.Role`, as does any whose role would turn on the
current filehandle: a `CLOSE`, an unlock or a `DELEGRETURN` is a release
whatever it names, and a `WRITE` or `LOCK` that flushes only under a
delegation or a recall is refused, and sent again once the client has moved.
If any would be refused with a `NoReply` row, it answers nothing and runs
nothing. No operation is applied,
and the NFSv4.1 slot keeps its previous sequence ID and reply, so a
retransmission on the same slot and sequence ID runs again, is never answered
`NFS4ERR_RETRY_UNCACHED_REP`, and never repeats a `CLOSE` an earlier attempt
applied. Any other compound runs as usual and is answered, an error included:
one whose refusal has a reply (`NFS4ERR_MOVED`) runs to it and is answered
there. The runner reads whether it is draining once per single-reply
compound, once its reply is reserved and before its first operation, and its
operations are not judged again as they run: a compound that began while
serving runs whole, and one still waiting for its reply when the drain starts
has not begun. Judged per operation, a drain starting between its `CLOSE` and
its `READ` would apply the `CLOSE` and leave the reply unsent, with the slot
unchanged, so the
retransmission would meet `NFS4ERR_BAD_STATEID`. An operation that does not
decode counts as refused with a `NoReply` row; this is the only place a
member that does not decode is judged rather than answered. A member refused
for its version is not one that does not decode: it takes no role, leaves the
compound to be judged by the members before it, and where none of those is
refused with a `NoReply` row, the compound runs to it and it is answered with
the version refusal.

Which drain error the compound's refused members get is decided once, with
the rest. The runner hands the service each filehandle a member's decoded
arguments name (`Invocation.Handle`, a `PUTFH`'s), and the service's
`MoveTarget` ([RFC 17](rfc-17-vfs.md)) resolves it; the adapter never parses
it. The refusal is `ErrMoved` only when the compound names at least one
handle and every one names a share with a target, and `ErrDraining`, so no
reply, otherwise: a compound that reaches its share another way, as a
`LOOKUP` across a junction from `PUTROOTFH` does, is left unanswered, and the
client retries.

> decision: `Pends` is asked only for an error the service returned. A
> call still in the service can apply after any answer, so answering it at
> once could report a failed `WRITE` whose data lands a moment later; such a
> member always goes pending. Withdraw it only if the service gains a way to
> withdraw a call it has not yet applied.

**Cross-cutting work is a middleware chain**, built once by `core` in one
fixed order — recovery, trace span, metrics, deadline — that a test pins:

```go
type Call func(ctx context.Context, r *Request) error
type Middleware func(next Call) Call
```

**What a stateful protocol tells `core`.** A connection's state, held
replies and chains are `core` mechanisms that a protocol drives; nothing in
`core` knows a dialect:

```go
// Header is a protocol's decoded header. core reads it only through these
// methods; the protocol's codec owns every field.
type Header interface {
	Op() uint32       // the code the operation table is keyed by
	Version() Version // the version or dialect: the header's own, or for SMB its connection's negotiated dialect
	Next() int        // offset of the next message chained in the record; 0 for the last, and for an encrypted record's first header, whose chain the one Unwrap returns tells
	Related() bool    // takes its handles from the member before it (SMB's related flag)
}

// Request is one message as the router built it. A handler reads Call and
// its protocol's State; core reads Level and the rest.
type Request struct {
	Call    vfs.Call // built by the Router (§4.4); the handler passes it to every service call
	Version Version  // the version or dialect the router chose
	Level   Needs    // what this message's session and tree reached; Op.Needs is checked against it
	Conn    *Conn    // what a handler keeps state on (Keep) and the stages send callbacks on
	// Protocol is the label the request's context carries. The Router sets it
	// (§4.4) and core puts it on the call's context with vfs.WithProtocol once
	// it routes, so every call the request makes, each member of a compound's
	// included, carries it. It is not a field of vfs.Call (RFC 17 §3.0): no
	// rule of the service reads it. Zero: no label, nothing set.
	Protocol vfs.Protocol
	// State is the protocol's own: SMB's session, tree, Caps and FileId table
	// and the chain's current open; NFS's session and current filehandle. The
	// Router sets it, from prev for a related member; core carries it and
	// never reads it.
	State any
	// unexported: the compound state core checks, the hold, the deadline
}

// Conn is one accepted connection. Its reader, writer and pipeline are
// core's; a protocol reaches it through these methods only.
type Conn struct{ /* unexported */ }

// Send queues a message on the writer: a callback, or an interim reply. core
// passes it through Security.Wrap under h first, so a lease break on an
// encrypting session is sealed. before is the HoldCodec.Key of the request
// whose reply it must precede (§6.2), 0 for none; core keys every request of
// a table that Holds that way. Send owns msg on every path: an error releases
// it, and a Send after Close, or inside NewConn before the connection's
// pipeline exists, is dropped, returning net.ErrClosed. Wrap's
// refusal is returned and leaves the connection open, the caller deciding; a
// reply's closes it, since its request has no other answer.
func (c *Conn) Send(h Header, msg *Buf, before uint64) error

// Established ends the handshake deadline (§6.4): SMB at its first session
// set up, null and guest included (RFC 22 §4.1), NFS at its first routed call,
// and core itself where a TLS upgrade's handshake succeeds.
func (c *Conn) Established()

// Keep marks state the client relies on — an SMB session's durable open, an
// NFSv4.1 back channel — so the idle timeout passes the connection over until
// every release is called (§6.4).
func (c *Conn) Keep() (release func())

// Remote is the client's address as it reached this node, unmapped and
// without its port: what NFS's router puts in the Identity and its
// duplicate-request cache keys on.
func (c *Conn) Remote() netip.Addr

// Local is the address the client reached, unmapped and without its port:
// the address the socket was accepted on, on a listener bound to the
// unspecified address too. A callback leaves from it (§3.3).
func (c *Conn) Local() netip.Addr

// Settings is the settings snapshot this connection loaded at accept, the
// protocol's whole shape (§3.6); NewConn reads its own from it.
func (c *Conn) Settings() settings.Settings

// StartTLS asks that the connection switch to TLS, from a header stage's
// Decode of a call's first header; a nil return means requested, not upgraded.
// The switch happens after the call's reply is written in plaintext, and only
// if Route admits the call and its row answers with success (§5.5).
func (c *Conn) StartTLS(cfg *tls.Config) error

// TLS reports whether the connection reads over its handshake: true once a
// call's upgrade ended in a handshake, false while the reader reads plaintext
// (§5.5).
func (c *Conn) TLS() bool

// Close ends the connection for a protocol violation the protocol finds: an
// SMB message that fails decryption, a second NEGOTIATE (MS-SMB2 3.3.5.2.1.1,
// 3.3.5.4), a moved continuously available share's trees (§3.3). The
// connection's context is cancelled, then the reader stops (a read deadline
// in the past), so a reader re-arming its deadline, which checks the context
// once it has armed, sees the ended context or has its deadline overwritten
// by the stop; every hold and park ends as on a closed connection (§6.5:
// cancel called, replies dropped), and OnClose runs. err is logged and
// counted.
func (c *Conn) Close(err error)

// SetSession has ConnInfo.Session report what sessions answers (§3.4), which
// core asks for each time Connections is read, whatever the protocol does
// meanwhile, so a sign-in costs the same however many sessions its connection
// carries. The protocol calls it once, from NewConn. The answer is every
// session the connection carries at that moment: each session's wire ID in
// hex, 16 digits for SMB and 32 for NFSv4.1, comma-separated, in the order
// bound, and empty for none. The text holds no key, token, user name or
// principal, and core neither parses nor logs it.
func (c *Conn) SetSession(sessions func() string)

// HoldCodec is the stage a table that Holds needs (§4.6). The key doubles as
// the async ID the interim and final replies carry; no two of a connection's
// pending requests share one, since the window at unwrap refuses a message ID
// already used (§4.1; MS-SMB2 3.3.5.2.3). The interim, like every
// reply, passes Security.Wrap, so an encrypting session sends nothing in clear.
// Cancels is asked after Unwrap, so an unverified cancel ends no hold. core
// finds a cancel's target by its key alone, within the connection, and
// compares no session: a protocol that must refuse one session's cancel of
// another's request puts the verified session into its key. A
// cancel that ends no hold or park with its key, which includes one that
// finds its target's attempt running, is remembered for at most 5 s, and at most
// MaxPending per connection, the oldest dropped first; the first request with
// that key that holds or parks meanwhile ends as cancelled, its interim sent
// first and its final under Final's header, and uses the cancel up. A cancel
// whose target was already answered leaves nothing after 5 s. A request of an
// Unannounced row is the exception: only a drain's refusal gives it an interim,
// and its final reply keeps its own header.
//
// ponytail: a cancel that arrives more than 5 s before its target holds or
// parks is lost, and the target runs to its answer. Keep the record until the
// connection's message-ID window passes the key if a client is found that
// cancels that early.
type HoldCodec interface {
	Key(h Header) uint64 // never 0, which Conn.Send's before uses for none: SMB maps MessageId 0 (NEGOTIATE) to a non-zero key
	// Interim encodes STATUS_PENDING. It grants the request's credits if grant;
	// if not (a call in the service past MaxPending, or past the hold floor
	// with the hold pool full, §4.6), only what keeps the client's balance at
	// one. The chain members answered before it are granted theirs by their own
	// replies, sent with it. For a NoReply row (a drain's
	// refusal), of a request that had no interim yet, it grants the request's credits and those of the chain
	// members after it, which do not run: the runner hands it their headers,
	// the only part of them it decodes, and the codec reads their credits and
	// sums them, saturating at the connection's credit target (RFC 22 §3.3)
	// rather than wrapping. core knows nothing of credits. No Final follows,
	// nothing is held, and it counts against no floor or MaxPending. Every
	// other interim is handed no headers.
	Interim(h Header, grant bool, after []Header, out *Buf) error
	// Final is the final reply's header, with the async ID. If grant (true
	// only when its interim withheld), it grants the request's credits less
	// what the interim granted of them; otherwise none. It must not point
	// into the request's record, which a parked request releases (Park).
	Final(h Header, grant bool) Header
	Cancels(h Header) (key uint64, ok bool) // a CANCEL ends the hold it names and gets no reply
	// Pends says whether a chain member before the last, answered err whose
	// row holds, goes pending (true) or is answered at once as ErrNotLast.
	// It is asked only for an error the service returned;
	// a member whose interim the timer sent while it was still in the service
	// always pends.
	Pends(h Header, err error) bool
}

// ErrParked is what a handler returns, with its reply value, after Park:
// it waits for a callback — a waiting lock, a change notification — and
// fills the reply value before calling done.
var ErrParked = errors.New("core: parked")

// Park holds the request until done. A handler calls it once its call
// reports a wait (a waiting lock's ErrBlocked, a watch set): the service has
// registered the waiter by then. Park refuses a member before the last of a
// chain with ErrNotLast, a request not yet pending on a connection at
// Stages.MaxPending with ErrTooManyPending, a draining connection with
// ErrDraining, the drain's error decided with no filehandle, as for a park the
// drain cancels (below), and, with ErrDelay of DelayResources, answered at once
// in the reservation the request still holds (§6.3), a park past its client
// address's quarter of the reply pool (RFC 24 §3.3) and, when the request's own
// reply reservation is larger than the small class, a reply pool that cannot
// take a small-class one at once; Park sends no interim, a
// request already pending having had its own, and the
// handler withdraws its waiter (CancelLock, or Unwatch of a watch it
// registered; §4.3) and returns the
// error for its table to map, or success if CancelLock reports the lock
// granted (§6.5). A request of a table that does not Hold cannot park, since
// no HoldCodec could send its interim or key its cancel: Park refuses it with
// an error no row maps, answered the fault status and logged at error. So it
// does one of an Unannounced row, whose client is never told that it waits. A
// callback that fires before Park returns is kept by the
// handler and passed to done once it has it. On a connection already closed,
// Park calls cancel at once and done's reply is dropped, as a close would.
//
// Otherwise core sends the interim reply at once; where the reply keeps the
// request's own reservation, the interim goes in a status's buffer, taken at
// once or waiting as any status of that request waits (RFC 24 §2.6, §3.3).
// Then core takes Final's header, which reads what the interim granted and
// must not point into the record. Once the handler
// returns ErrParked, having copied out of the decoded arguments what done
// needs, core releases the record's Buf with its receive reservation (§4.6).
// The reply keeps a small-class reply reservation: the request's own when it
// is of that class, else one taken before the request's own is released
// (RFC 24 §3.3); a reply that would not fit with its header's ReplyLen beside
// it, which counts what Wrap adds, is answered as its protocol answers an
// overflow (RFC 22 §3.3): its encoder returns the protocol's error, which the
// table maps, and the status goes out alone; an encoder that writes past that
// room with no error is answered the fault status and logged at error. A
// request already pending past its
// interim (a LOCK re-driven after a hold, then blocked) gets no second
// interim: its slot moves from held to parked. A parked request holds no
// worker and no record and is not counted against the hold floor (§4.6):
// MaxPending bounds it, but for the calls that went pending past it in the
// service (§4.6), and with its address's other parks a quarter of the reply
// pool does (RFC 24 §3.3). On done core encodes the reply, wraps it and sends it
// under Final's header, and never stores it in the replay cache. A client
// cancel calls cancel first, and done's error is replaced by ErrCancelled,
// which the table maps to the protocol's cancel status (§6.5). The start of a
// drain calls cancel, and done's error is replaced by ErrDraining, the drain's
// error decided with no filehandle, the record that named one gone, answered as
// its table maps it (§3.1); under a NoReply row nothing follows the interim,
// credits it withheld included, since §4.6 kept the client's balance at one
// for what the drain waits on. Either way a done(nil), a call that took effect
// (a waiting lock CancelLock reports granted), is answered success (§6.5,
// RFC 22 §7). A closed connection calls cancel, and done's reply is dropped.
// core calls cancel at most once, whichever of these comes first.
func (r *Request) Park(cancel func()) (done func(err error), err error)

// Outlast is the context of §4.3's Close calls: ctx's values, without its end.
// It ends 30 s from now, or 30 s after the connection's close where it closed
// already, and at the drain's deadline. cancel frees it.
func (r *Request) Outlast(ctx context.Context) (out context.Context, cancel func())

// The backoff of a held request's re-drives and of §4.3's repeated Close calls:
// RedriveFirst, doubling to RedriveMax (RFC 22 §6.3).
const (
	RedriveFirst = 10 * time.Millisecond
	RedriveMax   = time.Second
)

// core's own refusals. Each table maps every one its domain holds, and §7.3's totality test
// takes them from Errors() beside vfs.Errors().
var (
	ErrNotSupported   = errors.New("core: operation not supported")       // absent from the table, or switched off
	ErrVersion        = errors.New("core: version not served")            // outside Op.Versions
	ErrNotNegotiated  = errors.New("core: not negotiated")                // Needs: negotiated
	ErrNoSession      = errors.New("core: no session")                    // Needs: session
	ErrNoTree         = errors.New("core: no tree")                       // Needs: tree
	ErrNoFH           = errors.New("core: no current filehandle")         // Needs: NeedsFH
	ErrTooLong        = errors.New("core: compound past its cap")         // the compound cap (§4.3)
	ErrReplyTooBig    = errors.New("core: reply past a quarter of the reply pool") // §4.3: or a single-reply compound past its cap that would leave a READ or READ_PLUS less than one byte, or a member whose hook's last ask reports no byte
	ErrExpired        = errors.New("core: credential expired")            // §4.4
	ErrNotLast        = errors.New("core: not the last member of a chain") // Park
	ErrTooManyPending = errors.New("core: too many pending requests")     // Stages.MaxPending
	// ErrDecode refuses a header, an operation's or a member's arguments, or a
	// step of the record's walk that does not decode (§4.1). The pipeline
	// wraps every error a row's Decode, or a members' table's ReadOp, returns,
	// and the Decode error of a header, a chain member's and a nil one
	// included, except one that §4.7's Decode passes unwrapped to a row, once, as
	// fmt.Errorf("%w: %v", ErrDecode, err): the cause's text survives, the
	// cause itself is not matched. A codec returns its own error and never
	// ErrDecode. Unwrap's refusals are the stage's to name, since they answer
	// differently (access denied, ErrDecode for a malformed SMB header, or
	// close); core passes them unchanged.
	ErrDecode         = errors.New("core: cannot decode")
	ErrCancelled      = errors.New("core: cancelled by its client")       // a held or parked request its client cancelled (§6.5); wraps nothing
	// ErrMoved and ErrDraining are what a request §3.1 does not serve gets
	// while the adapter drains: ErrMoved where the service names a gateway
	// node for the request's share (the move signal), ErrDraining where it
	// names none (no final reply, ErrorRow.NoReply).
	ErrMoved    = errors.New("core: moved")
	ErrDraining = errors.New("core: draining")
)

func Errors() []error

// A connection hands each framed record to the pipeline, a concrete type
// with one implementation, so no interface stands between them (§2.5's rule 4).
// From the pipeline's drain on, only requests §3.1 serves run; the rest get
// ErrMoved or ErrDraining, decided per request (§3.1). A connection's own
// tests run the real pipeline on the test-only protocol (§7).

// NewServer returns the adapter New hands back: each listener bound on each
// of the settings' Addrs, all or none at Start (§3.1); Reconfigure binds them
// on an added address the same way (§3.6). s is the protocol's whole shape,
// which New was given; core reads its Adapter. It refuses no settings, a
// typed nil among them; Deps with no Budgets, or Budgets with no Conns; an
// empty listener set, which only a programming error gives, since every
// protocol names at least one; a listener naming no Protocol, a typed nil
// among them, or no service, an empty one or one twice; two
// listeners naming the same Socket or the same network and nonzero port;
// a listener whose Protocol's NewConn(nil) returns stages accept would
// refuse; and tables its protocols' Tables list that §10.1's op rule
// refuses: one without an OpTable.Protocol, one whose OpTable.Versions has
// First past Last, or two of one OpTable.Protocol that both hold a row name,
// unless both set OpTable.Versions and the two do not overlap, a compound
// row's Members taking its table's Protocol and Versions and sharing names
// with that table alone, and a table listed twice counting once.
func NewServer(d adapter.Deps, s settings.Settings, ls ...Listener) (*Server, error)

// Listener is one protocol on one port, bound on each of the settings' Addrs.
// Addrs reports it under one Socket per service it names, on its network,
// each address at the port bound there. A port the system picked that a later
// address's family holds is picked again for the whole group, at most twice;
// a configured port that is taken is a refusal. An address Reconfigure adds
// binds the port the listener already holds, or, where it holds none, one
// picked for the addresses added together; a taken one is a refusal, since
// picking again would drop the connections a takeover keeps. A listener on
// "udp" reads datagrams into a bounded queue, dropping one that arrives at a
// full queue, past the small receive class, or that the receive pool refuses
// without waiting (§3.1); each datagram queued is a Conn of one record, its
// source as Remote and the address it reached as Local, answered by one
// datagram from that address, with no connection count, no connection-state
// charge, no deadline and no place in the client list.
//
// decision: a listener names its services rather than holding a Socket,
// because one port carries several: NFS's carries NFS, MOUNT, NLM and NSM,
// told apart by RPC program. So Network repeats Socket's field, and a field
// added to Socket must be added here too, or Addrs builds incomplete keys.
// Withdraw it, and give Listener a Socket, if each port comes to carry one
// service, as it would were NFS's auxiliary programs given ports of their own.
type Listener struct {
	Services []string // the names Addrs and a sidecar know it by: "nfs", "mount", "nlm", "nsm", "smb"
	Network  string   // "tcp" or "udp"
	Port     uint16   // 0: one the system picks, which Addrs reports
	Protocol Protocol
	// Report hands the protocol what counts an Event of its own; nil: it has
	// none. NewServer calls it once, before any listener accepts, and resolves
	// every event's series then, so each is exported at 0 before its first
	// event. count is one atomic add, safe from any goroutine and under any
	// lock.
	Report func(count func(Event))
}
```

These, with the types above, are `core`'s exported surface; a protocol
reaches nothing else in it. `adaptertest`'s test-only protocol drives every
one of them (§7), so the surface is proven before either protocol is built on
it.

> decision: a compound row is named by one field and split by one hook.
> `Op.Decode` returns the bytes it consumed, `Op.Members` names the members'
> table and `Invocation.Count` the members to expect, so the runner checks the
> cap, decodes every member and refuses trailing bytes before any runs, as
> judging a compound whole while draining needs. Reading a member's operation
> code is the members' table's `ReadOp`, because its encoding is the
> protocol's (an XDR `argop` for NFSv4) and no `core` stage reads inside a body.
> Revisit if a protocol's compound cannot state its count before its members.

> decision: NFS's header codec reads a `COMPOUND`'s tag and minor version with
> the RPC header, though both open the call's arguments. Route can then refuse
> a minor version not served before any member decodes, the header codec
> writes the reply of a compound refused whole, and `ReplyLen` counts the
> tag's real length, so the tag does not by itself lift a `COMPOUND` out of
> RFC 24's small class, as a worst-case tag of 1 MiB would lift every one.

> decision: three additions proposed from prior servers add no surface, since
> each need is met inside a body. A release hook on `Invocation`: a held
> request keeps its receive `Buf` retained until it ends, so decoded arguments
> that point into it stay valid across every re-drive (§6.8). A carrier for
> RPC `PROG_MISMATCH`'s low and high versions: NFS's `HeaderCodec.Encode`
> writes them from its own tables, which hold the versions each program
> serves. A guard against a `Reservation` released twice through a copy:
> `Release` zeroes the `Reservation` it is called on, and a `Reservation` is
> moved, never copied
> ([RFC 24 §2.5](rfc-24-resources.md#2.5%20Memory%20is%20reserved%20before%20it%20is%20used)).
> Add the surface when a body is found that cannot meet its need this way. A
> fourth, a non-waiting take for `Park`, is surface: `BufPool.TryGet` (RFC 24
> §2.5), which a chain's member and a status's buffer also try. Each needs a
> `Buf`, which a `Reservation` cannot become, and a `Get` under a context
> already past its deadline builds an error on every refusal.

**One request, end to end.** An NFSv3 `WRITE`:

```mermaid
sequenceDiagram
  participant R as reader
  participant P as core pipeline
  participant N as NFS stages
  participant H as v3.Handlers.Write
  participant S as vfs.Service
  participant W as writer
  R->>P: record (frame: length checked, receive bytes reserved)
  P->>N: Header.Decode → prog 100003, vers 3, proc 7, AUTH_SYS
  P->>P: Admit: fixed cap of 64 (no Flow stage)
  P->>N: Router.Route → v3 table, Identity
  P->>P: row WRITE checked, decoded, reply bound reserved
  P->>H: Call through the middleware chain
  H->>S: Write(ctx, anonymous open, off, data, stable)
  S-->>H: n, verifier, WCC — or a neutral error
  H-->>P: WRITE3res — or the error, mapped by the v3 table
  P->>W: encoded reply queued
  W->>W: gathered write with any others queued (§6.6)
```

### 4.8 Several versions of one protocol

A version is a table, not a branch in a handler. The table is chosen by the
protocol's `Router` (§4.7) from the decoded header, before any argument is
decoded:

| Protocol | Table chosen by | Not served is answered |
| --- | --- | --- |
| NFS and its auxiliary services (MOUNT, NLM, NSM) | the RPC header's (program, version): one table per pair | unknown program, or one with no version served (MOUNT under a range of only 4.x), `PROG_UNAVAIL`, but on a UDP listener, which answers a program it does not serve with nothing; known program, version not served `PROG_MISMATCH` naming the lowest and highest served; unknown procedure `PROC_UNAVAIL` |
| NFSv4 minor versions | one table for program 100003 version 4; `COMPOUND`'s minor version, read with its RPC header, selects each row's `Versions` column | minor version not served: `NFS4ERR_MINOR_VERS_MISMATCH`, nothing run ([RFC 21 §2.1](rfc-21-nfs.md#2.1%20Versions%20served)); an operation outside its minor versions: the status RFC 21 names |
| SMB dialects | one table; the dialect `NEGOTIATE` fixed for the connection selects each row's `Versions` column | a command outside the dialect: `STATUS_NOT_SUPPORTED`; dialects not served are never negotiated ([RFC 22 §3.1](rfc-22-smb.md#3.1%20Dialects)) |

**`New` builds every table; only the Router filters.** `New` builds every
table its protocol has, always, whatever the settings say. The Router alone
selects what is served, reading the range — NFS's `Versions`, SMB's
`Dialects` (§3.6) — from the connection's settings snapshot
(`Conn.Settings`), never from `New`'s copy; so a `Reconfigure` that widens or
narrows the range rebuilds nothing, and a connection keeps what it
negotiated.

- **NFS.** The Router maps (program, version) to a table, and answers a
  version outside the connection's range `PROG_MISMATCH`, naming the range's
  lowest and highest served; an NFSv4 `COMPOUND` whose minor version is outside
  it gets `NFS4ERR_MINOR_VERS_MISMATCH`, nothing run: the Router refuses it with
  `ErrVersion` and the version 4 table, and the reply carries its tag. Version 3
  is one unit: a range holding `"3"` serves NFS v3, MOUNT v3, NLM v4 and NSM v1
  together, and a range of only 4.x serves none of the four. `New` builds all
  four tables, so no connection serves a part of the unit, and `New` refuses to
  build an NFS server missing one of them.
- **SMB.** One table; `NEGOTIATE` picks the highest dialect the client offers
  inside `Conn.Settings()`'s `Dialects`, and a dialect outside it is never
  negotiated.
- **No operation registers itself.** No `init()` appends to a global table:
  each table's row list is its table of contents, one `core.Row` line per
  operation naming its handler, whose own file holds that handler and its
  structs (§2.5's layout).

```go
// nfs.go: New composes; it names no operation
func New(d adapter.Deps, s settings.NFS) (adapter.Adapter, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	t := protocol.Tables{
		V3:    v3.Table(&v3.Handlers{VFS: d.VFS}),
		V4:    v4.Table(&v4.Handlers{VFS: d.VFS, Server: d.Server}), // minor versions are its rows' Versions column
		Mount: mount.Table(&mount.Handlers{VFS: d.VFS}),
		NLM:   nlm.Table(&nlm.Handlers{VFS: d.VFS}),
		NSM:   nsm.Table(&nsm.Handlers{VFS: d.VFS}),
	}
	// Addrs reports nfs, mount, nlm and nsm over TCP, and nlm and nsm over UDP (§3.1), all on s.Port: 12049 unless set (RFC 13 Appendix B).
	return core.NewServer(d, s,
		core.Listener{Services: []string{"nfs", "mount", "nlm", "nsm"}, Network: "tcp", Port: s.Port, Protocol: protocol.New(t)},
		core.Listener{Services: []string{"nlm", "nsm"}, Network: "udp", Port: s.Port,
			Protocol: protocol.New(protocol.Tables{NLM: t.NLM, NSM: t.NSM})})
}

// ops/v3/table.go: the row list, one line per operation; ops/v3/write.go holds WRITE3args, WRITE3res and Write
func Table(h *Handlers) *core.OpTable {
	t := core.NewOpTable(errorTable, false,
		core.Row(proc3Null, "NULL", core.NeedsNothing, h.Null),
		core.Row(proc3Getattr, "GETATTR", core.NeedsSession, h.Getattr),
		core.Row(proc3Read, "READ", core.NeedsSession, h.Read, core.Hooks[READ3args]{Bound: readBound}),
		core.Row(proc3Write, "WRITE", core.NeedsSession, h.Write),
		// … one row per procedure
	)
	t.Protocol = "nfs3"
	return t
}
```

Where versions share a handler and where they do not:

- **Same request to the service, different wire.** NFSv4.0 and 4.1 `READ`,
  SMB 2.1 and 3.1.1 `READ`: one handler, one row spanning the versions. The
  codec takes the version, and a tag says which versions a field is on the
  wire in (§5.1); the handler never branches on it.
- **Different request to the service.** NFSv4.0's `OPEN_CONFIRM` and
  `SETCLIENTID`, NFSv4.1's `SEQUENCE` and `EXCHANGE_ID`: separate handlers and
  rows, each with its own range. A handler that branches on the version to
  decide what to ask the service is two handlers.
- **NFSv3 and NFSv4** are different programs with different arguments and
  share no handler; what they share is the service call each makes and the
  shared translation package (§2.3).

Adding a version is adding rows, or a table, and their golden vectors to the
codec's suite (§5.4); no handler for another version changes.

### 4.9 Sharing code across versions and protocols

Code is shared by extracting **pure functions over neutral types**, never by a
shared handler that branches on the protocol or version. A shared handler is
where one protocol's fix becomes another's regression; a shared pure function
is tested once, on its own.

| Shared | Between | Where | What it is |
| --- | --- | --- | --- |
| everything above the handler | all protocols | `core` | connections, pipeline, compound runner, held requests, middleware, metrics, spans (§2.5); buffers from `pkg/resources` (§6.8) |
| neutral ↔ wire values | all protocols | `translate` | ACLs and security descriptors ([RFC 19 §5.1](rfc-19-authorization.md#5.1%20One%20translation%2C%20two%20spellings)), access masks, times, file types and modes, `vfs.File` to the attributes each protocol reports |
| fitting a listing to the client's buffer | `READDIR`, `READDIRPLUS`, NFSv4 `READDIR`, SMB `QUERY_DIRECTORY` | `translate` | `Fit(entries []vfs.DirEntry, budget int, size func(vfs.DirEntry) int) int`: how many entries of the service's page fit, ending only where the cursor changes, never inside a run of entries sharing one, and 0 when the first run does not fit, which a protocol answers as a count too small (NFSv3's `NFS3ERR_TOOSMALL`, NFSv4's `NFS4ERR_TOOSMALL`); each protocol supplies its encoded size and resumes from the cursor of the last entry sent |
| a read's window and its short read | NFSv3 `READ`, NFSv4 `READ` | `translate` | `ReadWindow(offset uint64, count uint32) (int64, int)`: where a read reads among the service's signed offsets, its count cut below the largest file, and no byte at 2^63 - 1 for an offset at or past it; `ShortRead(n int, eof bool, err error) (int, bool, error)`: verified bytes then a failed chunk answered as a short read of those bytes ([RFC 17 §5.2](rfc-17-vfs.md#5.2%20Read)) |
| the RPC layer | NFSv3, NFSv4, the auxiliary services | `nfs/protocol`, `nfs/wire` | record marking, the hand-written RPC header (§5.1), AUTH_SYS, `RPCSEC_GSS`, routing by program and version |
| the XDR codec | every ONC RPC program: NFSv3, NFSv4.x, MOUNT, NLM, NSM | `nfs/wire` | one generated codec (§5.1): its runtime — integers, opaques, strings, bitmaps, discriminated unions, optional data — and the generator that writes each procedure's decoder and encoder from its structs' tags |
| the SMB2 codec | every command, every dialect | `smb/wire` | one generated codec (§5.1), MS-SMB2 §2.2's layouts: offset and length pairs, padding, chained create and negotiate contexts |
| file handles, cookies, verifiers | NFSv3, NFSv4 | `nfs/wire` | opaque bytes from the service ([RFC 17 §4.4](rfc-17-vfs.md#4.4%20Handles%20are%20opaque)); one encoding |
| handlers | SMB 2.1 to 3.1.1 | `smb/ops` | one handler per command for every dialect (§4.8) |
| handlers | NFSv4.0 to 4.2 | `nfs/ops/v4` | one handler per operation for every minor version it spans (§4.8) |
| error tables' type and totality test | all protocols | `core` | the rows are each protocol's; the check is one (§4.5) |
| test helpers | all protocols | `adaptertest` | the test-only protocol, the in-memory service's setup (§7) |

**Not shared: NFSv3 and NFSv4 handlers.** A v3 procedure and the v4
operation it resembles make the same service call with different arguments
and replies — v3 `READ` returns attributes and an EOF flag, v4 `READ` takes a
stateid and returns neither — so each is ten lines over the same
`translate` functions, and nothing between them is worth a common function.

**Branch on a capability, never on a version number.** What differs between
SMB dialects or NFSv4 minor versions is resolved once, at negotiation, into a
capabilities value the connection carries:

```go
// smb/protocol: computed at NEGOTIATE, read by handlers and stages
type Caps struct {
	Signing      SigningAlg // HMAC-SHA256, AES-CMAC, AES-GMAC
	Encryption   Cipher     // none, AES-128/256-CCM/GCM
	Leases       LeaseKind  // none, file
	Durable      DurableKind
	Multichannel bool
	LargeMTU     bool
}
```

A handler asks its connection's `Caps.Leases`, reached through `r.State` (§4.7), not `dialect >= 0x0300`. Adding a dialect is
then one function from dialect and negotiate contexts to `Caps`, tested on its
own, and no handler changes. NFSv4 does the same for what a minor version adds:
sessions (4.1) are a `Flow` and `Replay` stage, not a check in each handler.

### 4.10 Reaching a share

How a client reaches a share — mounting, the NFSv4 pseudo-filesystem, tree
connects, share lists — is the service's, written once for every protocol
([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)). In the
adapter each entry point is one handler, making the calls its row lists:

| Client does | Handler, in its file | Service call | Adapter keeps |
| --- | --- | --- | --- |
| NFSv3 `mount` | MOUNT `MNT`, an auxiliary service (§3.1): `nfs/ops/mount/mnt.go` | `Root` of the share whose path prefixes the dirpath → root handle, share info with flavours; `Lookup` of each component past it → the mounted directory's handle | the walk down the share's path prefixes and the wait for a share not yet served ([RFC 21 §6.3](rfc-21-nfs.md#6.3%20MOUNT)) |
| NFSv3 `showmount -e` | MOUNT `EXPORT`: `nfs/ops/mount/export.go` | `ListShares` | the sort by export path and the cut of the list to its bound ([RFC 21 §6.3](rfc-21-nfs.md#6.3%20MOUNT)) |
| NFSv3 `umount` | MOUNT `UMNT`, `UMNTALL`, `DUMP`: `nfs/ops/mount/umnt.go`, `dump.go` | none: answered success, or an empty list | nothing — no mount table ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)) |
| NFSv4 mount | `PUTROOTFH`: `nfs/ops/v4/putrootfh.go`; then `LOOKUP`s | `Root` with the zero `ShareRef` (the pseudo-root), then `Lookup` | the compound's current filehandle (§2.2) |
| NFSv4 public filehandle | `PUTPUBFH`: `nfs/ops/v4/putpubfh.go` | `Root` with the zero `ShareRef`, as `PUTROOTFH` | the compound's current filehandle |
| NFSv4 crossing into a share | `LOOKUP` from a pseudo directory: `nfs/ops/v4/lookup.go` | `Lookup`, as any other | the handle it returns |
| NFSv4 `SECINFO`, `SECINFO_NO_NAME` | `nfs/ops/v4/secinfo.go` | `SecInfo` | nothing |
| SMB `net use` | `TREE_CONNECT`: `smb/ops/tree_connect.go` | `Root(name)` → root handle, share info; then `StatFS` → the share's ID, file id digest, fold rule and name rule | tree ID → root handle, share ID, digest, fold rule and name rule, in the session (§4.7) |
| SMB tree connect to `IPC$` | `TREE_CONNECT`: the same file | none: `IPC$` is the adapter's RPC endpoint, not a share, and reaches no file | tree ID marked as the pipe endpoint |
| SMB share list | srvsvc `NetShareEnumAll` over `IPC$` (§3.1): `smb/dcerpc/srvsvc/netshareenum.go`; `NetShareGetInfo`: `netsharegetinfo.go` | `ListShares`, once for the `NetShareEnumAll` calls one write completes; for `NetShareGetInfo`, filtered by name | nothing past that write |

**Finding it in the code.** Each entry is a file named after its wire
operation, and the entry methods — `Root`, `SecInfo`, `ListShares` — are called
from those files and nowhere else in an adapter. So "what runs when a client mounts" is one search for the method,
which lands on one handler, whose calls lead into the service's filesystem ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)),
where resolution, admission and the pseudo-filesystem are. Once the plan's
ledger row for it lands, the import test (§7.1) will keep it so: it will list
every call of an entry method from adapter code and fail on one outside the
files above, so a second path to a share (how admission came to be written
four times, Appendix B) cannot reappear unnoticed.

What follows from the service owning it:

- **The adapter cannot tell a pseudo handle from a share's.** Both are opaque
  handles ([RFC 17 §4.4](rfc-17-vfs.md#4.4%20Handles%20are%20opaque)), and every
  name and attribute call answers for either. No handler branches on
  "is this the pseudo-filesystem", and there is no pseudo-filesystem code in
  the adapter.
- **No gate at the point of entry.** `PUTFH`, a `LOOKUP` across a junction and a
  `TREE_CONNECT` are not where a share is admitted: every service call naming
  a handle or an open is admitted ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)).
  So a handle presented through any entry path meets the same checks — share
  state, the proof and protection minimums, client rules, squashing — including the operations that
  build no other context (`LOCK`, `LOCKT`, `LOCKU`). The client rules' refusal
  is the exception: a call that only releases state, such as `LOCKU` or `CLOSE`,
  does not meet it ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)
  step 5). The adapter's job at entry
  is to make the call and map its error.
- **`PUTFH` makes no call.** It sets the current filehandle; the next
  operation's call admits it. A stale or refused handle is reported on that
  operation, with the status the error table gives, and a handle of no valid
  form is `NFS4ERR_STALE` there. This departs from RFC 8881 §15.1.2.1, where
  `NFS4ERR_BADHANDLE` is the check `PUTFH` makes.
- **Mount-crossing attributes are formatted, not computed.** `fsid` and the
  pseudo directory's change attribute come back in the `vfs.File` the service
  returns, and a share root's `mounted_on_fileid` in the `vfs.FilesystemInfo`
  its `StatFS` returns (`MountedOn`,
  [RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)); the attribute encoder
  writes them.
- **No share list in the adapter.** A share added, removed or re-pathed reaches
  every protocol through the service's next call, with nothing to refresh,
  subscribe to or invalidate here. srvsvc keeps one answer for the write that
  asked for it, and drops it when that write returns
  ([RFC 22 §5.2](rfc-22-smb.md#5.2%20IPC%24%20and%20the%20RPC%20services)).

Tests: each entry handler is tested against the in-memory service (§7.2),
which proves it answers from the service and maps each error, injected by the
fault wrapper; that a share is
refused on every path — `PUTFH` of a held handle, a walk from `PUTROOTFH`, a
lock naming only an open, a `TREE_CONNECT` — is a cross-protocol row (§7.4),
since it is the service's rule and the adapters' only duty is not to go round
it.

## 5. Encoding and decoding

### 5.1 Codecs are pure

A codec is a pair of functions per message: decode bytes into fields, encode
fields into bytes. A codec **MUST NOT** do I/O, call the service, read a clock
or consult a setting; what it needs — the negotiated dialect, the minor version,
the connection's maximum sizes — is passed in. Pure codecs are what make §5.4's
golden vectors and fuzzing possible.

**One codec per protocol, generated.** Each protocol has one codec, shared by
every command: XDR (RFC 4506) for every ONC RPC program — NFSv3, NFSv4.x,
MOUNT, NLM, NSM — and MS-SMB2 §2.2's layouts for SMB2. A command declares its
request and reply as Go structs in its `ops` file, tagged where a field's wire
form is not its Go type's, and a generator run over the tagged structs
(`go:generate`) writes their decoders and encoders. The codec **MUST NOT** be
reflective: this is the request path, it pays for no type lookup, and a tag
the generator cannot honour fails the build rather than a request. No command
has a codec file of its own, and nothing in an `ops` file reads or writes a
byte.

**Tags carry structure; handlers carry rules.** A tag states what the decoder
enforces as it parses (§5.2), and nothing else:

| A tag states | Example |
| --- | --- |
| a maximum length or count | an XDR opaque, string or array's bound; an SMB2 buffer's |
| a fixed size | an XDR `opaque[8]` verifier; an SMB2 `StructureSize` |
| where a variable field lies | an SMB2 offset and length pair: `smb2:"offset=NameOffset,len=NameLength,utf16"` |
| padding | XDR's 4-byte padding; SMB2's 8-byte alignment between chained structures |
| a choice of arms | an XDR discriminated union; XDR optional data (`*T`) |
| a chain | SMB2 create contexts, each linked to the next by its `Next`: `smb2:"chain=Next"`; negotiate contexts, counted, each after the one before it: `smb2:"chain"` |
| the versions a field is on the wire in | an NFSv4 minor version, an SMB2 dialect, or the dialects a NEGOTIATE request offers: `smb2:"if=Dialects:0x311"`, which decides which bytes are on the wire, not what they mean |

A protocol rule — one that relates two fields or gives a value its meaning —
is the handler's, checked before its service call (§4.3), never the decoder's:
SMB2's `GENERIC_*` access bits mapped to entry rights, a `LOCK`'s elements all
locks or all unlocks, a flag combination the specification does not list. The
decoder refuses only bytes that cannot be the struct, and, in SMB2, a field
located by an offset that lies before the bytes already read, those of the
fields its struct declares ahead of it: any order but the struct's, not only
an overlap, so a decoded value encodes back within its maxima.

**Where the generated code lives.** The generator, the runtime its output
calls, and its output for shared body types, are in the protocol's `wire/`
(§2.5), beside the codecs written by hand: the RPC call and reply envelope
with each credential's and verifier's `opaque_auth` and the `AUTH_SYS`
credential's body, and the SMB2 and transform headers. The methods it writes
for a command's structs go in one generated file per `ops` package,
`codec_gen.go`, since Go puts a method beside its type; that file calls only
the runtime in `wire/`, and the import test holds it to `wire/`'s imports
(§7.1). Generated code is checked in, and a check fails a change whose
generated code differs from a fresh run of the generator.

> decision: every command and shared body type is generated, and the RPC and
> SMB2 header codecs are written by hand in `wire/`. A header is read before
> any table is chosen, an NFSv4 `COMPOUND`'s tag and minor version with it
> (§4.8), and its codec writes the replies no command's struct carries: a
> status alone, `RPC_MISMATCH`'s and `PROG_MISMATCH`'s versions, a refused
> `COMPOUND`'s status, tag and empty results (§4.7). Each header codec has its own fuzz target (§5.4).

The constants — operation codes, status codes, flag bits, structure sizes —
are taken from the specification once, in one place per protocol, `wire/`,
and every use names them.

### 5.2 Decoding is bounded

A decoder **MUST** check every length, count and offset against both the bytes
remaining and the protocol's cap before it allocates or reads: an array count
of four billion in a 200-byte request is refused, not allocated. The generated
decoder does so for every field, and the generator refuses a variable-length
field that carries no maximum, so no command can leave one unbounded. Both
generators, the XDR codec's and the SMB2 codec's, also refuse a struct whose
largest encoding, its maxima multiplied, passes 2^31-1 bytes, and the XDR
codec's a maximum past an XDR length's 2^32-1, so no `MaxWire` overflows an
`int`, and no sum `core` makes of them with a header's length or a compound's
members overflows a 64-bit one. Caps are the protocol RFCs' sizes
([RFC 21 §2.3](rfc-21-nfs.md#2.3%20Transfer%20sizes),
[RFC 22 §3.3](rfc-22-smb.md#3.3%20Sizes%20and%20credits)). A decoder refuses
trailing bytes the protocol forbids and accepts the ones it allows, as the
specification says for each message — SMB's 8-byte alignment padding, XDR's
4-byte padding.

A malformed request is refused with the protocol's garbage-arguments or
invalid-parameter status. A framing error the protocol cannot recover from —
a record length past the cap, a broken NetBIOS header — closes the connection.

**Example.** An NFSv4 `GETATTR` arrives in a 200-byte request claiming a
bitmap of 300 words. The decoder needs 1,200 bytes for it, finds 160 left, and
refuses the request `NFS4ERR_BADXDR` before allocating anything. A `READDIR`
asking for a 4 GiB reply is not refused: the size asked is clamped to the
session's reply size, since a client may ask for more than it gets.

### 5.3 No copies on the data path

`READ` and `WRITE` payloads are not copied by the adapter
([RFC 17 §4.5](rfc-17-vfs.md#4.5%20No%20copies%20on%20the%20data%20path)):

- a `WRITE`'s data is a slice of the receive buffer, lent to the service for
  each call: the generated decoder decodes a byte field as a sub-slice of the
  record, never a copy. A decoded byte field is valid for its request's life
  only; whatever keeps one past it — `gss`'s exchange state, as NTLM keeps
  `NEGOTIATE`'s and `CHALLENGE`'s bytes across `SESSION_SETUP` round trips for
  the MIC ([RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2)), an open's
  create-context values — copies it; The request, not the call, owns the buffer: it is released only
  when the request has its final answer — a held request (§4.6) keeps it
  across every re-drive — and the service's last borrower has released it.
  Released after the first attempt, the pool could refill it before a re-drive,
  which would then write another request's bytes;
- a `READ`'s reply is encoded as a header followed by the buffer the service
  filled, sent as one gathered write, with the protocol's padding appended, not
  copied in: the generated encoder hands a reply field holding a
  `resources.Buf` to `(*Buf).Attach` on its `out`, which ends the current
  segment and lends that buffer as the next one; what is appended after it,
  the padding and any later result, starts a new segment, and the writer
  sends the segments as one `net.Buffers` write (§6.8).

> decision: a `READ`'s data joins its reply through `Attach` on the one
> `out *Buf`, not through a second output: `Encode`, `EncodeHead` and
> `HeaderCodec.Encode` stay as they are, and several `READ`s in one compound
> each lend their own segment.

Receive and reply buffers come from pools whose sizes are
[RFC 24 §2.3](rfc-24-resources.md#2.3%20The%20pools)'s. A buffer
lent to the service is never reused before its request is answered and every
borrower has released it, and a buffer
holding a reply is never reused before the writer has sent it.

Encryption and signing are the exception, §5.5's, and so is a reply that does
not go out from its own buffer: `core` copies what it lent once, into a chain's
joined record, a chain's copy of a replay hit or a parked reply's small buffer
(§4.7), each of which the reply pool already counts.

### 5.4 How codecs are tested

Each protocol's codec has one golden-vector suite and a fuzz target covering
every command, in its `wire/`; no command has a codec test of its own. Every
other decoder of a peer's bytes — the record framers, the RPC and SMB2
headers, the `AUTH_SYS` and `RPCSEC_GSS` credentials, `gss`'s NTLM, SPNEGO and
Kerberos tokens, `dcerpc`'s NDR — has its own fuzz target with the same
properties.

- **Golden vectors.** Each message kind has fixed bytes for fixed fields:
  decoding them gives the fields, encoding the fields gives the bytes. Vectors
  come from the specifications' own examples where they have them, and from
  captures of the reference server (§8) for the rest — never only from the
  codec under test, which would certify its own mistakes. A command added to a
  table without a vector in its protocol's suite fails the suite.
- **Round trips.** `decode(encode(x)) = x` for generated values. A round trip
  shows only that the two halves agree with each other; it is a check on the
  codec's consistency, never on its correctness, and never stands in for a
  golden vector.
- **Fuzzing.** The codec's fuzz target picks a command from the input and
  decodes the rest as its request, seeded with every golden vector and the
  reference captures. It fails on a panic, on a read or an allocation past the
  buffer or the cap, and on a decoded value that does not re-encode to bytes
  decoding to the same value. The codec's runtime — primitives, unions,
  optional data, offset and length pairs, chains — is also checked against a
  second decoder written by hand from the specification, sharing no code with
  the generator, since a runtime bug is shared by every command and by both
  halves of a round trip. Each command's own layout is anchored by its golden
  vectors, from the specifications and the reference captures, not by a
  second decoder per command, which would be the hand-written codec this
  section removes.

### 5.5 Message transforms

Some protocol features change a message's bytes without changing what it means:
SMB 3.x encryption and signing, `RPCSEC_GSS` integrity (`krb5i`) and privacy
(`krb5p`). They are kept out of codecs and handlers, in one pair of pipeline
stages — **unwrap** after decode header, **wrap** after encode — so a codec
always sees plain bytes and a handler never knows whether the message was
encrypted.

| Transform | Unwrap (receive) | Wrap (send) | Keyed by |
| --- | --- | --- | --- |
| SMB encryption ([RFC 22 §3.2](rfc-22-smb.md#3.2%20Algorithms%2C%20and%20what%20is%20not%20offered)) | the transform header names the session; decrypt in place; the inner SMB2 header becomes the request's header | encrypt in place into the reply buffer, transform header in front | the session's keys |
| SMB signing ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)) | verify the header's signature over the message; no bytes change | write the signature field | the session's or channel's signing key |
| `RPCSEC_GSS` header verifier ([RFC 21 §10](rfc-21-nfs.md#10.%20RPCSEC_GSS)) | check the verifier and the sequence window | write the reply verifier | the GSS context |
| `krb5i` | check the body's checksum, strip it | append the checksum to the results | the GSS context |
| `krb5p` | decrypt the body in place | encrypt the results in place | the GSS context |

Each protocol supplies them as its `Security` stage (§4.7), one per
connection; `Unwrap` returns the header the rest of the pipeline uses — for an
encrypted SMB message, the inner one. A connection with no transform has no
`Security` stage, and messages pass unchanged.

- **What the client chose, the adapter checks.** Whether a message must be
  encrypted or signed — the session's or share's requirement — is decided by
  the protocol RFCs and checked in unwrap, against the requirement the tree
  connected with (§3.6); a plain message where one is required is refused there, with the protocol's status, before the replay
  check. A related SMB2 chain member may run under a tree unwrap could not look
  at: a `TREE_CONNECT` earlier in its chain names the tree it connects in its
  reply alone, and unwrap sees only the header of the member before. So route
  checks a related member again, against the session and tree it runs under, and
  refuses it with `STATUS_ACCESS_DENIED` in two cases: the session, or a tree
  its chain did not connect, is not by ID the one unwrap checked it against; or
  its chain connected the tree, which requires encryption, the record came plain
  and its row needs a tree (MS-SMB2 3.3.5.2.11), even where its header names that
  tree's ID, unknown at unwrap. That is after unwrap, so the member has
  used its message ID. Two states are no mismatch. One with no
  session, as after a `CANCEL` in the chain (§4.7), is filled before route
  compares, with the session, its `FileId` table and the tree unwrap checked. One
  with a session and no tree, or whose tree is gone, keeps none, and the row's
  need for a tree answers it. A `CANCEL` never reaches route, and a tree's
  requirement is not applied to one
  ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)).
- **The refusal of a header that failed decode is not passed to `Wrap`; one at
  unwrap is signed under the key the server holds, unless its answer carries
  no signature.** A header that failed decode never
  reached `Unwrap`, so nothing proved the session or context it names: its
  refusal goes out as encoded, and a client whose session requires signing
  discards it, which only a client that sent a malformed header meets. In a
  chain it goes out in a record of its own (§4.7). No SMB header fails decode
  with an answer: its codec decodes a malformed one that can address a reply
  with no error (§4.7), and `Unwrap` refuses it with `ErrDecode`, answered
  `STATUS_INVALID_PARAMETER` (§4.1; MS-SMB2 3.3.5.2.6), once its message ID is
  taken from the window as any request's is (below). It refuses a plain one
  before it looks up the session it names, so that answer has no key and is not
  signed. An encrypted record's transform proves every header in it: `Unwrap`
  decrypts and authenticates the whole record under the transform header's
  session before any member after the first is decoded, and every unrelated
  member must name that session (MS-SMB2 3.3.5.2.1.1). The answer to a malformed
  one in it is encrypted under the transform's session, as 3.3.4.1.4 encrypts
  every response to an encrypted request; one MS-SMB2 disconnects for, or lets
  the server disconnect for (too short to be a header, misaligned, naming a
  command code no request carries, or naming another session, or, unrelated, its
  own once a `LOGOFF` before it in the record has ended it), closes the
  connection (3.3.5.2.1.1, 3.3.5.2.6; RFC 22 §16.5). A
  message `Unwrap` refused is answered under the header `Unwrap` returns with
  its refusal, which carries two facts for `Wrap`: the key to sign the answer
  under, or none, and whether the answer may be sealed. Both are the
  protocol's, in its own header, which its own `Wrap` reads. The key is that of
  the session or context the header names whenever the server holds it, and for
  SMB only a session or channel bound to the receiving connection: a session ID
  travels in the clear, and MS-SMB2 3.3.5.2.9 looks the session up in that
  connection's `SessionTable` before any signature is checked. There
  is none when the server holds no such key, or when the protocol's form of
  that answer carries no signature or verifier: an RPC denied reply has none
  (RFC 5531 §9), and `RPCSEC_GSS_CREDPROBLEM`, the answer to a failed header
  verifier, is one (RFC 2203 §5.3.3.3); SMB's response to a request the client
  did not sign carries a zero signature (MS-SMB2 3.3.4.1.1). The answer is
  sealed as any reply under that key is, but never under a context whose
  privacy check failed. So:
  - SMB's bad signature is answered `STATUS_ACCESS_DENIED` (MS-SMB2 3.3.5.2.4)
    signed under the session the header names, as MS-SMB2 3.3.4.1.1 signs the
    response to a signed request: a client whose session requires signing
    discards a response that fails its check, an interim aside (MS-SMB2
    3.2.5.1.3), so an unsigned refusal would leave it waiting out its timeout,
    which [RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in) forbids. SMB's
    `Unwrap` signs it only for a message ID inside the connection's window and
    unused, which the refusal consumes, checking the window first as MS-SMB2
    3.3.5.2.3 does before 3.3.5.2.4; a message ID outside the window, or one
    already used, closes the connection with nothing signed. Two messages
    signed under one message ID would reuse AES-GMAC's nonce (MS-SMB2 3.1.4.1).
    A chain member refused at unwrap is held to the same rule. A synchronous
    `CANCEL` carries its target's message ID and an asynchronous one is matched
    by its async ID, so the window neither checks nor records either, and one
    whose refusal would be signed, or whose header is malformed, closes the
    connection instead (RFC 22 §4.1).
  - A request neither signed nor encrypted, on a session that requires
    signing, is answered `STATUS_ACCESS_DENIED` with a zero signature: MS-SMB2
    3.3.5.2.4 fails it, and 3.3.4.1.1 zeroes the signature of the response to
    a request the client did not sign. An interim is not signed either
    (3.3.4.1.1): the final reply is, under the same message ID.
  - `RPCSEC_GSS`'s failed integrity or privacy check is `GARBAGE_ARGS`, an
    accepted reply whose verifier is the checksum of the request's sequence
    number under the context its header verifier proved (RFC 2203 §5.3.3.2),
    with no results to checksum or seal: signed under that context, and not
    sealed.

  A refusal after unwrap succeeded is wrapped under the header `Unwrap`
  returned, as any reply is. When `Unwrap` returns no header with its error,
  nothing can be answered: the pipeline closes the connection through
  `Conn.Close` with that error, as for an SMB message that fails decryption
  (MS-SMB2 3.3.5.2.1.1), whose inner header has no message ID to answer on.
  `Unwrap` always returns a header or an error; one that returns neither breaks
  its contract, and `core` closes the connection with an unexported error of
  its own, under the close reason `unwrap` (§4.7).
- **Unwrap runs on the reader**, because SMB's credit charge (admit) is in the
  inner header. **Wrap runs on the worker**, before the reply is queued: both
  protocols need only a unique nonce or sequence number per message, not an
  order, so replies are sealed in parallel and the writer only sends (§6.2).
- **In place.** Encryption and signing, where a protocol wraps the whole
  message, read every byte: they and §5.3's are the only copies the data path
  makes, and both directions write into the buffer they read from, never a
  further one.
  A reply with lent segments (§5.3) is signed in its first part, where its
  header lies, moving only the reply's own bytes after it (`GrowHead`); a
  checksum reads each part where it lies, but SMB's; a seal first joins the
  segments into the reply's own buffer (`Join`), in the room its reservation
  already counts for them, and seals there: the one copy, since sealing a
  segment where it lies would encrypt a buffer the reply only borrows. SMB
  signs a joined reply too: Go's AES-GCM, which computes AES-GMAC, takes what
  it authenticates in one piece.
- Each transform is tested on its own with published test vectors (RFC 3961's,
  and Microsoft's for SMB, or a Samba capture's where none is published; the
  tests with a Windows client cover Windows itself), and the pipeline's tests
  run every message kind through each transform and back.

> ponytail: unwrap on the reader. One connection's receive rate is capped by
> what one core decrypts or checks the signatures of, about 2 GB/s for AES-GCM
> and less for AES-CMAC; multichannel and NFS `nconnect` spread a client over
> several readers. Move both to the worker, with admission re-checked after
> them, when a single-connection write benchmark (§6.10), encrypted or signed,
> shows the reader CPU-bound.

**What is not here.** Compression and encryption of stored content are
[RFC 5](rfc-5-transforms.md)'s transforms, below the service: an adapter
neither sees nor configures them, and a `READ` reply carries plaintext whatever
the share stores. SMB compression is not offered
([RFC 22 §3.2](rfc-22-smb.md#3.2%20Algorithms%2C%20and%20what%20is%20not%20offered));
were it added, it is another unwrap/wrap pair.

**TLS is below the pipeline, not in it.** NFS over TLS (RFC 9289) is served
today and stays: a client sends a `NULL` call with the `AUTH_TLS` flavour, the
server answers, and the same TCP connection is upgraded to TLS before any
other request. `core.Conn` offers that upgrade once, to the stage that asked —
`StartTLS(cfg)`, asked by NFS's `Header` stage when it decodes the probe, and
performed by `core` once the probe's reply is sent, if the router admitted it
and its row answered with success — and from then on the reader and writer
read and write through TLS; frame and every stage above it are unchanged. In
that handshake NFS negotiates the ALPN protocol `sunrpc` and no other (RFC 9289
§5). It
is asked at decode, on the reader, because by the time the reply is sent the
reader may already be reading the client's `ClientHello` as a record: once it
is asked, the reader reads no further record until the probe's call has ended,
and bytes it already holds past the probe are the first the handshake reads,
never cut as records. A probe the router refuses, one answered from an error
table and one that ends with no reply withdraw the request, and the reader
reads on in plaintext. `StartTLS` and `TLS` are in §4.7's list: methods on the
concrete `Conn` that change no existing signature. `Remote`, which the RPC
router reads for the `Identity`'s address, is in it too. A handshake that
succeeds also ends the handshake deadline: `core` calls `Established` (§4.7),
since the handshake proves the connection is live, so the deadline armed at
accept does not close it.

It is configured on the NFS adapter, as today:

```yaml
adapters:
  nfs:
    tls:
      cert_file: /etc/dittofs/tls/tls.crt
      key_file:  /etc/dittofs/tls/tls.key
      client_ca: /etc/dittofs/tls/ca.crt  # optional: mutual TLS
      mode: opportunistic                  # off (the default), opportunistic or require; TLS 1.3, RFC 9289's floor, fixed
```

| Setting | Means | Class |
| --- | --- | --- |
| `cert_file`, `key_file` | the server's certificate; DittoFS loads files and issues nothing | live: the files are re-read when they change, and handshakes begun afterwards use the new pair; a connection already upgraded keeps its session |
| `client_ca` | require and verify a client certificate in every handshake; under `mode: opportunistic` a client that does not probe makes none, so it is served in plaintext and unauthenticated | live, for handshakes begun afterwards |
| `mode: opportunistic` | a client that sends the `AUTH_TLS` probe is upgraded; one that does not is served in plaintext | live, for connections accepted afterwards |
| `mode: off` | no TLS, the default; `cert_file`, `key_file` or `client_ca` set with it is refused | live, as above |
| `mode: require` | any call before the upgrade but the `AUTH_TLS` probe is refused and the connection closed with no reply, except an `AUTH_TLS` call on another procedure, which is answered `MSG_DENIED` with `AUTH_ERROR` and `AUTH_BADCRED` first (RFC 9289 §4.1), then closed, by an error row that sets `CloseAfter` (§4.7) | as above |

The certificate loading and reload are the shared `tlsconfig` code the control
plane's own listener uses ([RFC 23](rfc-23-control-plane.md)); the adapter adds
none.

> decision: a client certificate authenticates the connection, not the caller.
> Mutual TLS proves which host connected; the RPC credential still names the
> principal, and AUTH_SYS over TLS proves nothing more about the user than it
> did in plaintext ([RFC 18 §3.2](rfc-18-identity.md#3.2%20AUTH_SYS%20and%20AUTH_NONE%20prove%20nothing)).
> Map a certificate to a principal, and let shares require TLS as Linux exports
> do with `xprtsec=`, when an installation asks for host authentication without
> Kerberos; both are RFC 21's to add, and neither changes this layer.

**SMB has no TLS** and needs none: SMB 3 encryption (above) protects the
message, and SMB over QUIC, its TLS transport, is not offered
([RFC 22 §3.2](rfc-22-smb.md#3.2%20Algorithms%2C%20and%20what%20is%20not%20offered)).

## 6. Concurrency and the network

### 6.1 One reader, workers, one writer

![One connection: a reader framing requests, up to the flow-control bound of requests running at once, a bounded writer queue sending replies in any order; when the client stops reading, the queue fills, the reader stops reading that connection, and past the write deadline the connection closes](img/rfc20-connection.svg)

Each connection has one reader, which frames and decodes headers, and one
writer, which serialises replies onto the socket. Requests decoded by the
reader run concurrently, up to the connection's flow-control bound (§6.3).
Both protocols allow replies out of order, and the adapter **MAY** send them so;
NFSv4.1 slots and SMB message IDs say which request each reply answers.

The pipeline's work for one request runs on a worker. A worker **MUST NOT**
wait on a client — not for a callback's answer, not for a socket a slow client
does not drain:

- callbacks are sent on the client's connection writer with a deadline, and a
  missed deadline is the client not answering ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks));
- a reply that cannot be written because the client stopped reading waits in
  that connection's writer, not in the worker; once the writer's queue is full,
  the reader stops reading that connection (§6.3), and past the write deadline
  the connection is closed.

A slow client therefore costs its own connection and nothing else.

### 6.2 The writer

The writer owns the socket's write side. It sends whole messages, never
interleaves two, and transforms none: a reply reaches it already signed or
encrypted (§5.5). It frames each message as it sends it: the protocol's
`Framer.Frame` writes the record's header, and the header and the message go
out in one write (§4.7). It has a bounded queue and a write
deadline (§6.4). A failed write closes the connection.

**Order where the protocol needs it.** When answering a request makes the
service send a callback on the same connection — an SMB lease break to the very
client whose request caused it — the callback is queued ahead of that request's
reply, so the client never sees an answer before the break it depends on. The
callback goes ahead of its request's reply when it is queued while that reply
still waits; one queued once the reply is being written lands behind it. A
chain's joined record is queued under the least and the greatest of its
members' keys, so a callback queued while the record waits goes ahead of it
when its request is any member, or when its key falls between those two
without naming one. A
break that needs an acknowledgement holds its request until the break ends
([RFC 22 §6.3](rfc-22-smb.md#6.3%20Breaks)), so it is always queued first. That
is the only order the writer keeps between messages; every other reply goes out
as it completes.

**The queue's bound stops the reader, never a worker.** At 64 queued messages
([RFC 24 §5.1](rfc-24-resources.md#5.1%20No%20queue%20is%20unbounded)) the
reader stops reading the connection until the queue drains below it (§6.1).
Queuing a message never blocks its caller: past the bound a reply, an interim
or a callback is still queued, its bytes already reserved from the reply pool,
so a worker hands its reply over and returns, and only the write deadline ends
the wait (§6.4).

### 6.3 Flow control is the protocol's own

The bound on requests in flight per connection is the protocol's own mechanism
wherever it has one — NFSv4.1 slots ([RFC 21 §3.1](rfc-21-nfs.md#3.1%20Slot%20tables)),
SMB credits ([RFC 22 §3.3](rfc-22-smb.md#3.3%20Sizes%20and%20credits)). Where it has
none, and on every NFS connection, since an NFSv4.1 slot, in `SEQUENCE`'s
arguments, is known only after **decode args**, the adapter imposes a fixed
per-connection cap of **64** requests in flight at **admit**; NFSv4.1 slots bound a session in
addition
([RFC 24 §3.4](rfc-24-resources.md#3.4%20The%20per-connection%20cap%20for%20protocols%20without%20flow%20control)),
and a connection at its cap is simply not read until a request completes, so
TCP's own window pushes back on the client.

Node-wide bounds — bytes held in request and reply buffers, held requests
(§4.6), open state — are
[RFC 24](rfc-24-resources.md)'s, and none is an unbounded queue. Receive bytes are charged
at **frame** (§4.1), before a request's body is read: a reader that cannot
reserve them waits, its connection is not read, and no answer is owed
([RFC 24 §3.2](rfc-24-resources.md#3.2%20Receive%3A%20charged%20at%20frame%2C%20and%20the%20reader%20waits)).
Reply bytes are reserved before the service is called
([RFC 24 §3.3](rfc-24-resources.md#3.3%20Reply%3A%20charged%20before%20the%20call%2C%20and%20the%20call%20waits)).
A call refused for a node memory pool — the share cap or the open-state pool,
inside the service, or a reply reservation's deadline, before it — is one class:
`ErrDelay` with `DelayResources`
([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)), which the
adapter builds itself for its own reply-reservation refusal. A request whose
hold starts on an error the service returned, past its connection's hold
floor with the hold pool full, is the adapter's own refusal, the same `ErrDelay`
with `DelayResources`; a call still in the service is not refused while it runs
(§4.6). The error table answers both at once and holds neither: in a table
that Holds, a typed row for that cause with no `Hold` wins over a holding
`ErrDelay` row (§4.7's `ErrorTable`), and `NewOpTable` refuses a table that
Holds without that row naming neither `Ops` nor `Versions`, or with a row for
`&vfs.Delay{Cause: vfs.DelayResources}`, whatever its `Ops` or `Versions`, with
a `Hold` (§4.7), so neither refusal, nor `Park`'s, starts a hold;
the statuses are the protocol RFCs' ([RFC 21 §11.5](rfc-21-nfs.md#11.5%20Errors),
[RFC 22 §16.5](rfc-22-smb.md#16.5%20Errors)).

> ponytail: a fixed cap of 64 per connection for protocols without flow control.
> One NFSv3 client on one connection is limited to the cap however idle the node
> is. Raise it, or size it from the receive pool, when a single-client NFSv3
> benchmark on the reference box is limited by it.

### 6.4 Deadlines and limits

| Limit | Applies to | On expiry |
| --- | --- | --- |
| request deadline | each attempt of every service call: a fixed 30 s from the attempt's start, set by the pipeline and carried in the context ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)). The first attempt starts at the request's arrival; a later chain member's starts at its own admission (§4.7). A held request (§4.6) is bounded in total by its cause's hold bound (SMB's `recall_timeout` on a recall, `pending_timeout` for a transient refusal), and each re-drive is a fresh 30 s attempt inside it; a waiting lock and an SMB `CHANGE_NOTIFY` have none; a `TREE_DISCONNECT`'s `Close` calls share one 30 s (§4.3) | the service's answer at the deadline is mapped as any other; a drain or closed connection cancels, except §4.3's `Close` calls, which a closed connection does not cancel |
| read timeout, `read_timeout` | the rest of a request once its first byte has arrived, and only while the reader cuts a record: armed at the record's first byte, one already read included when the reader comes back to it, and a full `read_timeout` again once its receive reservation is granted ([RFC 24 §3.2](rfc-24-resources.md#3.2%20Receive%3A%20charged%20at%20frame%2C%20and%20the%20reader%20waits)), nothing reading the connection while it waits; disarmed between records, so a reader paused outside a record, at the writer's bound or by the protocol's flow control, is never closed for it | connection closed: a client that trickles a request holds a receive reservation (§4.1) |
| idle timeout, `idle_timeout` | a connection with no request and no held state | closed |
| write timeout, `write_timeout` | each gathered write of the writer (§6.6), from its start | connection closed |
| handshake timeout, `handshake_timeout` | negotiate and authenticate | connection closed |
| connection limit | per node, `connection_limit`, and a quarter of it per address ([RFC 24 §4.4](rfc-24-resources.md#4.4%20Connections)) | new connections closed at accept, never left in the listen backlog |
| accept failure | every `Accept` error but the listener's own close (`net.ErrClosed`), which ends its accept loop, and the accept deadline's own wake (`os.ErrDeadlineExceeded`, §3.4's `Deps.Watch`), which reports idle, re-arms the deadline counted from now, never from the one that passed, so a deadline already past cannot spin the loop, and is no failure, so it neither backs off nor counts toward `adapter_listener_lost` | retried after a backoff from 10 ms doubling to 1 s; `adapter_listener_lost` (§3.7) holds while `Accept` keeps failing, its last failure within 2 s, twice the backoff's cap, and the run's first failure 60 s back, and clears at the next accepted connection or once the failures stop |
| drain timeout, `drain_timeout` | draining (§3.1) | remaining requests abandoned |
| status buffer wait | a reply carrying a status alone that holds no reply reservation, or a park's interim ([RFC 24 §2.6](rfc-24-resources.md#2.6%20Reservations%20are%20taken%20in%20one%20order)), keeping its record's receive charge meanwhile ([RFC 24 §6.1](rfc-24-resources.md#6.1%20Goroutines)): 30 s from when it starts waiting, for the connection's one status wait (§4.7), which a request admitted outside a chain does not take, and then for its buffer ([RFC 24 §3.3](rfc-24-resources.md#3.3%20Reply%3A%20charged%20before%20the%20call%2C%20and%20the%20call%20waits)) | connection closed, counted under `status_wait` while still waiting for the one status wait, else `reply_wait` (§10.1) |

The reader checks the connection's context after every write of its read
deadline: the arming at a record's first byte, the restart once a receive
reservation is granted, and the disarm between records, whose zero deadline
would also overwrite a past one. `Conn.Close` stops the reader with a deadline
in the past after cancelling the context (§4.7), so a write that lands after
the stop is caught by the check that follows it.

The timeouts are settings in [RFC 13](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings),
each adapter's own under `adapters.<protocol>`; the request deadline is fixed
([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)); the connection limit is
[RFC 24 §4.4](rfc-24-resources.md#4.4%20Connections)'s, and the accept backoff
is fixed. A connection holding state the client relies on — an NFSv4.1
back channel, an SMB session with durable opens — is not idle while that
state lives: the protocol says so with `Conn.Keep` (§4.7).

Beside the deadline, the pipeline puts each call's request ID in the context
with `vfs.WithRequestID`, built from the protocol's retry identity as
[RFC 15 §4.3](rfc-15-topology.md#4.3%20The%20route%20envelope) says; the
gateway copies it into the route envelope
([RFC 17 §4.7](rfc-17-vfs.md#4.7%20Callable%20across%20the%20network)).
The gateway is its one reader, so until the gateway exists (RFC 17's cluster
stage) a single node sets no request ID.

### 6.5 Cancellation

A closed connection or a drain deadline cancels the request's context, except
that §4.3's `Close` calls outlive a closed connection; the
service decides what a cancelled context means for a call already in progress.
A client `CANCEL` does not cancel a running call: it ends a hold between
attempts — answered `STATUS_CANCELLED`, since the last attempt returned
`ErrDelay` and applied nothing — calls `CancelLock` for a waiting lock, and
lets a running attempt finish and answer with its own result, or, where that
attempt holds while the cancel is still remembered, at most 5 s (§4.7's
`HoldCodec`), ends its hold as cancelled. What the adapter
does with the reply depends on which it was:

- **A client cancel is answered.** The connection is live and the client still
  waits for the request's final response, so the adapter **MUST** send one:
  the call's own result if it took effect — a waiting lock granted before
  `CancelLock` returned is success
  ([RFC 22 §7](rfc-22-smb.md#7.%20Byte-range%20locks)) — and
  `STATUS_CANCELLED` only for a hold ended between attempts or a waiting lock
  `CancelLock` reports not granted. `CANCEL` itself has no response.
- **A closed connection or an expired drain abandons.** There is no one to
  answer, or no answer that is safe (§3.1): the adapter stops waiting. A call
  the close or the deadline cut short is dropped. A cacheable call whose
  service had already returned its own result keeps its reply in the replay
  cache, so a retransmission gets that result and the call does not run
  twice. A chain whose held member the close ends goes on to its next member, which is
  dropped at admission; `OnClose` runs once nothing runs, or
  30 s from the close with a request still running, logged at error (§4.7),
  so until then that member's `Unwrap` never reads state `OnClose` has
  dropped.

Either way, a mutation that the service applied after the cancel is applied:
the adapter **MUST NOT** report to the client that it was not.

### 6.6 Throughput and latency

What makes an adapter fast is mostly what it does not do. In the order of what
each buys:

1. **Many requests per connection.** Both protocols multiplex: requests in
   flight on one connection are matched to their replies by XID, slot or
   message ID. The adapter runs them concurrently up to the flow-control bound
   (§6.3) and replies as each completes. It **MUST NOT** serialise a connection's
   requests beyond one NFSv4.1 slot's sequence and the members of one SMB2
   chain, related or not, each admitted once the reply of the one before it is
   encoded, since §4.7's chain runner takes one member at a time. Order
   between requests on one file
   is the service's ([RFC 17 §4.8](rfc-17-vfs.md#4.8%20One%20primary%20per%20file)).
2. **Many connections per client.** Clients open several connections for
   bandwidth — NFS clients with several connections per mount, NFSv4.1 trunking
   ([RFC 21 §3.3](rfc-21-nfs.md#3.3%20Trunking%2C%20server%20owner%20and%20scope)), SMB multichannel
   ([RFC 22 §4.2](rfc-22-smb.md#4.2%20Multichannel%20only%20within%20one%20node)). Each connection has its own reader and
   writer, and a session's state shared across its channels is never locked
   across a service call, so a client's connections run on different cores.
3. **Buffers pooled by size class**, drawn for `READ` and `WRITE` only in the
   large classes; classes and sizes are
   [RFC 24 §3.1](rfc-24-resources.md#3.1%20Buffer%20classes)'s, and how they
   are built is §6.8.
4. **Coalesced sends.** When several replies are queued, the writer sends them
   in one gathered write, so a burst of small replies costs one system call. This
   is why Nagle's algorithm is off (§6.7): batching is the writer's, where it
   adds no delay. A gathered write takes the first reply queued and those behind
   it while their bodies stay within the protocol's record cap, so
   `write_timeout` (§6.4) bounds no more bytes than the largest single record's,
   and a client that reads slowly but steadily is not closed as stalled.
5. **No shared lock on the request path.** ID tables are per connection or per
   session, so two connections never contend on one. Node-wide tables — the
   session table, the connection registry — are read without a lock held across
   the service call.

> ponytail: one goroutine per request, bounded by the connection's flow control
> and [RFC 24](rfc-24-resources.md#6.1%20Goroutines)'s node-wide budget; no worker pool. A pool adds a queue and a
> handoff to every request and bounds nothing the budgets do not already bound.
> Add one only when a profile on the reference box shows per-request scheduling
> or allocation limiting the small-operation rate.

These are measured by §6.10's benchmarks on the reference box
([index](rfc-index.md#Test%20tiers)).

### 6.7 TCP

| Option | Setting | Why |
| --- | --- | --- |
| Nagle's algorithm | **off** (`TCP_NODELAY`) on every connection, **MUST** | a request-reply protocol: Nagle holding a small reply until the client's delayed acknowledgement arrives adds up to that timer, tens to hundreds of milliseconds, to a `GETATTR`; batching is the writer's instead (§6.6) |
| send and receive buffers | left to the kernel's autotuning; **MUST NOT** be fixed | fixing them caps the window and switches autotuning off on common kernels; a 1 MiB transfer over a long round trip needs more window than any fixed default |
| listener and keepalive | Go's defaults for the backlog (the kernel's `somaxconn`) and address reuse; keepalive on, with 15 s idle and 3 probes 5 s apart; `TCP_USER_TIMEOUT` equal to the write deadline where the platform has it | keepalive finds a peer that vanished without closing within the lease — Go's default, 15 s idle and 9 probes 15 s apart, takes about 150 s, past NFSv4's 90 s — so its connection and any back channel it held are closed; the user timeout does the same when unacknowledged data, a lease break left on the socket, stops keepalive from probing, which otherwise falls to the kernel's retransmission limit, about 15 minutes on Linux; the protocol's own lease still decides what happens to state |

None is a setting. A unit test asserts `TCP_NODELAY`, the keepalive values and,
on Linux, `TCP_USER_TIMEOUT` on an accepted connection. NFS is served over TCP only
([RFC 21 §2.2](rfc-21-nfs.md#2.2%20TCP%20only)); RDMA, QUIC and SMB Direct are not offered
([RFC 22 §3.1](rfc-22-smb.md#3.1%20Dialects)).

**What decides throughput, in order.** Most of a file server's TCP throughput
is decided outside the socket options above:

1. **Several connections per client.** One TCP flow is held to one receive
   queue, one core and one congestion window; the NIC hashes a flow to one
   queue. NFS `nconnect` and SMB multichannel are the biggest lever there is,
   and §6.6 is what lets the adapter use them.
2. **Large transfers.** 1 MiB for NFS, up to 8 MiB for SMB
   ([RFC 21 §2.3](rfc-21-nfs.md#2.3%20Transfer%20sizes),
   [RFC 22 §3.3](rfc-22-smb.md#3.3%20Sizes%20and%20credits)): fewer requests,
   fewer headers, fuller windows.
3. **A window that can grow.** Autotuning, left on (above), up to the host's
   maximum, which is the host's to raise (below).
4. **Few system calls per byte.** Gathered writes (§6.6) and batched small
   reads (§6.8).

**On the host** *(non-normative; the deployment guide's)*. DittoFS sets none of
these: they are the machine's, and the same for every process on it.

| Setting | Value | Why |
| --- | --- | --- |
| `net.core.rmem_max`, `wmem_max`; `net.ipv4.tcp_rmem`, `tcp_wmem` (third field) | 64 MiB or more on 25 GbE and above | the window autotuning may grow to; the defaults cap a long round trip well below line rate |
| `net.ipv4.tcp_slow_start_after_idle` | 0 | file traffic is bursty: a client idle for a moment otherwise restarts from a small window at every burst |
| `net.ipv4.tcp_congestion_control` | `bbr` across a WAN or lossy link; the default `cubic` on a LAN | BBR keeps a long, lossy path full where loss-based control backs off |
| `net.ipv4.tcp_mtu_probing` | 1 | recovers from paths that drop ICMP and black-hole large segments |
| `net.core.somaxconn` | 4096 or more | the listen backlog (above) is capped by it |
| MTU | 9000 where every hop carries it | fewer segments and interrupts per byte |
| NIC offloads and queues | TSO, GSO, GRO on (the defaults); RSS across as many queues as cores, IRQs spread | the kernel's work per byte, and several connections on several cores |

**On the client** *(non-normative)*. Linux NFS: `nconnect=8` to `16`,
`rsize=wsize=1048576`. Windows and macOS SMB: multichannel, on NICs that report
RSS. Both listed in the user guides.

> ponytail: not used: `MSG_ZEROCOPY`, `TCP_NOTSENT_LOWAT`, `SO_BUSY_POLL` — add one when a §6.10 benchmark on the reference box improves with it.

### 6.8 Buffer pools, in code

Two things are kept apart: the **budget**, RFC 24's pool, a counter of bytes
reserved that waits or refuses at its ceiling
([RFC 24 §2.5](rfc-24-resources.md#2.5%20Memory%20is%20reserved%20before%20it%20is%20used)); and
the **allocator**, which hands out the bytes. The budget bounds memory; the
allocator only avoids allocating it again.

```go
package resources // pkg/resources (RFC 24 §2.8): shared by every component

// Buf is one pooled buffer, shared by reference count. Its reservation is
// released with its bytes, so no byte a holder has is uncharged but a chain
// member's between Join and its release (RFC 24 §2.5).
type Buf struct {
	B []byte // len is the record's or reply's; cap is the class's capacity (RFC 24 §3.1), or a joined record's n
	// unexported: its class, its reference count and its Reservation, for a joined record its members' charges summed into one; the segments Attach lent it
}

var ErrTooLarge error // RFC 24 §2.5: what a WaitBudget's Reserve, and so Get, wraps when it refuses a charge past the ceiling at once

func NewBufPool(b *WaitBudget) *BufPool                         // RFC 24 §2.5: every buffer it hands out is reserved from b, the receive or reply budget
func (p *BufPool) Get(ctx context.Context, key netip.Addr, n int) (*Buf, error) // one reservation for key of n's class's capacity plus RFC 24 §3.1's per-request overhead (8 KiB), released with the buffer; then a buffer: refs = 1
func (p *BufPool) TryGet(key netip.Addr, n int) (*Buf, bool)    // RFC 24 §2.5: Get's charge taken only when it fits with no waiter ahead; otherwise false at once
func (p *BufPool) Ceiling() int64                               // its budget's ceiling, what one charge is bounded by (§4.3)
func (p *BufPool) Charge(n int) int64                           // RFC 24 §2.5: the charge Get would take for n bytes, n's class plus the per-request overhead; §4.3's quarter compares it with Ceiling()/4
func Join(n int, bufs ...*Buf) *Buf                             // RFC 24 §2.5: a chain's record (§4.7), an empty buffer with room for n that takes over bufs' reservations: no new charge, no wait
func (b *Buf) Retain() *Buf                                  // a new borrower: the service, the writer, a held request
func (b *Buf) Release()                                      // the last release returns the bytes and the reservation
func (b *Buf) Recharge(to *Budget) error                     // RFC 24 §4.3: the whole charge moved to a reservation from to, one already from to kept; refused, nothing changes
func (b *Buf) Charge() int64                                 // RFC 24 §4.3: the whole charge, class capacity and per-request overhead, which the hold floor counts
func (b *Buf) Attach(seg *Buf)                               // §5.3: ends b's current segment and lends seg as the next one, a READ's data, never copied; what b appends after it starts a new segment
func (b *Buf) AppendBuffers(dst net.Buffers) net.Buffers     // §6.2: b's bytes in order, its own and every segment Attach lent, appended to dst with no copy: what the writer gathers into its one net.Buffers write, the framing aside
func (b *Buf) Head() []byte                                  // §5.5: b's first part, the bytes before its first Attach, or B when it never attached: where a reply's header lies
func (b *Buf) GrowHead(n int) bool                           // §5.5: the first part n bytes longer, b's own bytes after it moved n along its array, no segment moved; false, nothing changed, without the room
func (b *Buf) Join(front int) bool                           // §5.5: b one part, B, its segments copied into its own array in send order behind front bytes for the caller, a transform header's, still retained to its release; false, nothing changed, without the room
```

- **Each `Server` builds its own.** `core` builds a `BufPool` over each budget
  of `Deps.Budgets` it takes buffers from, receive for requests and reply for
  replies; `Deps` carries the budgets and no allocator, so nothing outside
  `core` shares its free lists.
- **One free list per class.** Each class of
  [RFC 24 §3.1](rfc-24-resources.md#3.1%20Buffer%20classes) has a
  `sync.Pool` of `*Buf`, so a buffer idle across collections is returned to the
  heap rather than held forever. The reservation, not the free list, is the
  bound: `Get` reserves first and waits there, never in the allocator.
- **Who holds a reference.** The request holds one from frame until its final
  answer, across every re-drive of a held request (§4.6). The service holds one
  for each call it was lent the payload in (§5.3). The writer holds one from
  queueing until the bytes are on the socket. Whoever is last returns it.
- **Reading.** Each connection reads through one small-class buffer (§3.1),
  so a burst of small requests — a `GETATTR` storm — costs one system call for
  many records. A record that fits in what was read is copied from it into a
  receive buffer of its class, since a `Buf` holds its own reservation and is
  never a slice of another; for a larger one the reader copies the part
  already read into a buffer of the record's class and reads the rest straight
  into it with `io.ReadFull`, so a `WRITE`'s payload is never copied past its
  first few kilobytes. A `WRITE`'s data is a sub-slice of `B`, decoded in
  place.
- **Writing.** A reply is a small header buffer plus, for a `READ`, the buffer
  the service filled, which `Attach` lends the reply as a segment (§5.3). The
  writer takes each message's parts as `AppendBuffers` appends them — the
  reply's own bytes and its lent segments alike — and sends them, with the
  padding, as one `net.Buffers` write — `writev` — with no copy into a combined
  buffer.
- **Encryption** seals in place (§5.5).
- **Leaks and use-after-release.** Every test that runs the pipeline ends by
  asserting the pools' reserved bytes are zero
  ([RFC 24 §2.5](rfc-24-resources.md#2.5%20Memory%20is%20reserved%20before%20it%20is%20used)).
  Under the race detector, `Release` fills the buffer with a poison byte, so a
  borrower reading after release sees garbage in the test and not in
  production. A second `Release` past zero panics.

> ponytail: `sync.Pool` per class behind the reservation counter, so
> collection frees idle pooled buffers, and until it does a free list keeps
> bytes no budget counts: resident memory can pass the ceiling by each class's
> recent peak. A `[]byte` holds no pointers, so collection does not scan it; a
> dropped buffer costs the next `Get` a fresh allocation and its zeroing.
> Replace it with a fixed-size slab per class, allocated once at start, only
> when a profile on the reference box shows allocation from transfer-class
> buffers limiting throughput.

### 6.9 Concurrency, in code

The rules of §6.1–§6.6 come to a small set of mechanisms:

| Concern | Mechanism | Ceiling, and what replaces it |
| --- | --- | --- |
| requests in flight per connection | a goroutine per admitted request, and per refused header waiting for its status's buffer, which keeps its record (except a refusal whose row closes after it, which waits on the reader); the reader blocks in `Admit` (§4.7) on a slot, a credit or a counting semaphore of 64 | node-wide count bounded by the receive pool ([RFC 24 §6.1](rfc-24-resources.md#6.1%20Goroutines)) |
| replies | one writer goroutine per connection draining its queue, which never blocks the worker that queues (§6.2); on each wake it writes what is queued in gathered `net.Buffers` writes, each the first message queued and those behind it within the protocol's record cap (§6.6) | one system call per record cap's worth of a burst; a deeper queue only if a profile shows writers blocked with the socket idle |
| per-connection ID tables (`FileId`, stateid, tree ID) | a map under the connection's mutex, held for the lookup only, never across the service call | one connection's requests contend with each other only |
| node-wide tables (sessions, connection registry) | a map under a read-write mutex, read without holding it across the service call | shard by session ID when a mutex profile shows it |
| NFSv4.1 slots, SMB message IDs | owned by the session; each slot's entry is touched only by the request in that slot | none needed: the protocol serialises a slot |
| deadlines and cancellation | one context per request, derived from the connection's; closing the connection cancels it (§6.5), except for §4.3's `Close` calls | none |
| metrics on the request path | counters resolved once per server, every listed table's at `NewServer` (§10.1), and incremented atomically; no label lookup per request | none |
| held requests and lock waits | a record and a timer, no goroutine ([RFC 24 §6.1](rfc-24-resources.md#6.1%20Goroutines)) | none |

**What a change must show.** A change to the connection, pipeline or pool code
runs §6.10's micro-benchmarks and reports ns and allocations per request and the mutex
and block profiles from the small-operation benchmark. Lock contention is found
by `go test -mutexprofile`, not by reading code: the rule "no lock across the
service call" is checked by the profile showing no adapter mutex in the
service's wait.

### 6.10 Benchmarks

Three, each per protocol:

| Benchmark | Measures | Runs | Gate |
| --- | --- | --- | --- |
| **codec micro**: `BenchmarkDecode*`, `BenchmarkEncode*` per message | ns and allocations per message | per change, in a non-race cell of its own: allocation gates skip under `-race` ([RFC 29 §4.10](rfc-29-test-harness.md#4.10%20Benchmarks%20and%20long%20runs)) | `READ`, `WRITE`, `GETATTR`, SMB `READ`/`WRITE`/`QUERY_INFO` decode and encode at **0 allocations**, asserted with `testing.AllocsPerRun` |
| **pipeline micro**: the whole pipeline over loopback against a *null service*, a `vfs.Service` answering every call at once from memory | the adapter's own cost per request, ns and allocations, with no storage underneath | per change, as above | allocations per request, a chain's per record it sends, asserted equal to a checked-in number that may only fall, a count below it failing until the number is lowered, with tracing off; at ratio 0.01, with `Deps.TraceIDs` returning only IDs the ratio rule rejects (bit 63 of the low eight bytes set), warm-up included, `testing.AllocsPerRun(N, …)` asserted equal to tracing off's (§10.2). Over every run, with tracing off and at ratio 0.01, each record starts one goroutine, its request's (§6.9) or its chain's (§4.7), by the runtime's count of goroutines created, and leaves none running once its requests end ([RFC 24 §6.1](rfc-24-resources.md#6.1%20Goroutines)). In `core`'s run, `testproto`'s `Create`, whose handler returns a zero-size reply on either answer, run at a level that drops every line once with the call answered success and once through a wrapper around the null service, declared in the test, that answers every call one `ErrDelay` of `DelayResources`, which both of `testproto`'s tables map to `StatusDelay` at once, an expected refusal logged at debug (§4.5), arming nothing per call: the two counts asserted equal (§10.3). ns per request reported, with no gate until a baseline is checked in |
| **end to end**: the composed node with its real stores | small operations (`GETATTR`, `LOOKUP`, SMB `QUERY_INFO`) per second on one connection and on the node; 1 MiB sequential read and write on one and four connections; 4 KiB writes per second at half the request budget and the p99 of one beside them, in order and at random offsets | nightly, dedicated host | tracked, not gated: a point, an area or the night's figure that falls below its 7-day median by more than its noise band is flagged, which fails nothing ([RFC 29 §4.10](rfc-29-test-harness.md#4.10%20Benchmarks%20and%20long%20runs)) |

The gates cover the served path and the mapped refusal above; a request
refused at decode, which they do not cover, allocates one error, the
pipeline's wrap of its codec's error in `ErrDecode` (§4.7).

How the load is made:

- **Small operations** are driven by the scripted client of §8.2, with a fixed
  number of requests in flight per connection — not by a kernel mount, whose
  attribute cache would answer most of them without sending anything.
- **Throughput** uses kernel clients: `fio` sequential 1 MiB on an NFSv3, an
  NFSv4.1 and an SMB 3.1.1 mount, with `nconnect` or multichannel for the
  four-connection run.
- **Latency under load** runs the 4 KiB write probe while a second client holds
  the node at half its request budget.

## 7. Tests

An adapter is tested in layers, cheapest first. Each layer catches something
the ones above it cannot, and none stands in for another:

| Layer | Proves | How | Runs |
| --- | --- | --- | --- |
| codec | bytes ↔ fields, as the specification and the reference server have them | one golden-vector suite and one fuzz target per protocol, covering every command; round trips (§5.4) | per change |
| stages | each protocol stage alone (§4.7): header codecs and security on golden and specification vectors; flow control and replay caches as state machines; routers on a table of versions | unit tests, no socket | per change |
| `core` | lifecycle, drain, reconfigure, connection limit, flow control, writer order, slow-client isolation, panic recovery, cancellation, no buffer leaked | `adaptertest`'s test-only protocol against the **in-memory service** (§7.2), its delays given by the fault wrapper: each part of the pipeline at its seam with the connection, handed the records a reader would and its replies read from a recorder in the writer's place, and what only a socket decides on a connection over loopback; it has a handshake, session levels, kept state, held and parked requests, a cancel and chained messages, so every type of §4.7 is exercised | per change |
| handler | translation: the request reaches the service with the right arguments, and the right reply for each answer; one mutating call (§4.3) | the in-memory service, with faults injected (§7.2) | per change |
| boundary | imports, error-table totality | §7.1, §7.3 | per change |
| in-process | an adapter on the real service and in-memory stores, driven by §8.2's scripted client over loopback; no root, no kernel client | Go tests | per change |
| conformance | the protocol as third-party clients see it: pynfs, cthon04, nfstest, smbtorture, WPTS, pjdfstest | [RFC 21 §13](rfc-21-nfs.md#13.%20Conformance), [RFC 22 §18](rfc-22-smb.md#18.%20Conformance), run by [RFC 29](rfc-29-test-harness.md#4.3%20Tiers) | per change, on the production profile alone; `nfstest` nightly and smbtorture's Kerberos option after merge |
| end to end | the scenarios of this RFC with kernel clients on a composed node (§7.5) | `test/e2e` | after merge and nightly |
| wire diff | field-by-field agreement with reference servers | §8 | nightly |

The `core` layer runs a test-only protocol, over the in-memory service, so what
it finds is `core`'s and neither a store's nor a protocol's: a drain bug found
there is a `core` bug, and both adapters share its fix. The test protocol —
length-prefixed frames, an echo, a delay, an operation that panics,
one that holds — lives in `adaptertest/testproto`; `core` and its tests import
no protocol, so `core` is built and proven before either adapter exists. It
also proves `NewOpTable`'s name check, a row whose name, lower-cased, has a
character past lower-case letters, digits and underscores, or two rows whose
names are one once lower-cased, each refused naming the row; and `NewServer`'s
table checks (§4.7): a listed table with no `OpTable.Protocol`, refused at
configured, and two listed tables of one `OpTable.Protocol` that both hold a
row name, refused at configured whether neither sets `OpTable.Versions`, one
does, both do with ranges that overlap, or one sets an inverted range, as
{2, 1}; its own `Tables`, two tables holding the same names at
`OpTable.Versions` {1, 1} and {2, 2}, the first with a compound row whose
`Members`, taking its {1, 1}, hold its names, accepted; one table listed by
two listeners accepted and checked once; and a table `Route` returns that no
listener listed, or for a version outside its `OpTable.Versions`, each of
which closes its connection as `wiring`. It proves the runner's last ask of a
member's `Bound` hook (§4.3): a hook that reads a budget an earlier member
put in `r.State` has its count lowered, never raised, and one that refuses
has its member refused with the error it answers, `ErrReplyTooBig` or its
protocol's own, after the members before it
ran, with the compound's reservation unchanged. The
null service of §6.10 serves the allocation gate (`unit/adapter-allocs`), the
benchmarks, and the tests whose requests never reach the service, as their
required `Deps.VFS`; nothing asserts on its answers.

**Translations are tested as pure functions.** Each protocol's translations
([RFC 21 §11](rfc-21-nfs.md#11.%20Translation), [RFC 22 §16](rfc-22-smb.md#16.%20Translation)), open state's
included, are table-driven, with golden
vectors protocol → neutral → protocol, and property tests: every protocol input
maps to a neutral value or a named refusal (the mapping is total), every neutral
error maps to a status in each adapter, and the mapping round-trips where it is
invertible. Every wire-to-neutral decoder, and each adapter's decoder of its
`Adapter` bytes — truncated, corrupt, of an older or newer version — has a
native fuzz target (`testing.F`): it never panics, and yields a valid neutral
request or a refusal, never a misread. The protocol rows are RFC 21's and
RFC 22's; pjdfstest, pynfs, smbtorture, WPTS, cthon04 and nfstest through `dt`
([RFC 29](rfc-29-test-harness.md#4.3%20Tiers)) are the end-to-end layer.

These boundary checks run per change:

### 7.1 Imports and call sites

A test walks the import graph of every adapter package and fails, naming the
package and the import, on anything §2.3 forbids: any core package but
`pkg/vfs`, `pkg/adapter`, `pkg/adapter/settings`, `pkg/resources`,
`pkg/metrics` and `internal/tlsconfig`, both identity packages included — `pkg/identity` and
`internal/identity` — since an adapter takes identity types only as `pkg/vfs`
aliases. It is seeded in its own test data with deliberate violations, at
least one per rule, each of which it must report exactly once, and with
imports the rules allow, which it must not report, so a check that silently
matches nothing, or one written too wide, is caught. The same test fails a
`wire` package that
imports anything but the standard library and `pkg/resources`, or a standard
package that does file or network I/O (but `os` in `<protocol>/wire/gen`,
§2.5, and any in a `wire` package's test files, which read their vectors
from files), a
generated `codec_gen.go` that imports more than those and its protocol's
`wire`, and an `ops` file other than `codec_gen.go` that names its protocol's
`wire.Decoder`, `wire.Encoder` or any function of that `wire`, imports that
`wire` with a dot, or imports `encoding/binary`, since a command file touches
no bytes (§5.1; an `ops` package's test files are held by neither rule); it
may name `wire`'s other types, its constants and its variables. It fails
`internal/adapter/translate` importing anything but the standard library and
`pkg/vfs`, and lets every adapter package import it (§2.3, §4.9); a constructor
under `pkg/` reaches it only through its protocol's packages. Once the
plan's ledger rows for them land, it will also fail an `ops` file that calls
a method of a `wire` type that reads or writes bytes, and a call of an entry
method (`Root`, `SecInfo`, `ListShares`) outside the
entry handlers of §4.10. It also fails, in both directions, a package
under `pkg/` other than the two constructors `pkg/adapter/nfs` and
`pkg/adapter/smb` that imports anything under `internal/adapter/`, and an
implementation package that imports a constructor. Beside these, it fails a
constructor that imports anything under `internal/adapter/` but its own
protocol's, or the other constructor; a non-test file outside `pkg/` and
`internal/adapter/` that imports an implementation, but a sidecar importing a
protocol's `wire` (§3.5); `pkg/adapter`'s non-test files importing past the
standard library, `pkg/vfs`, `pkg/metrics`, `pkg/resources`,
`pkg/adapter/settings` and the tracing API, and `pkg/adapter/settings`'s past
the standard library; a non-test
file outside `adaptertest` that imports `adaptertest` or `testproto`; and any
package at a path the first adapters used (`pkg/controlplane/runtime/adapters`,
`internal/adapter/common`, `pool`, `testruntime`, `auth`, `nfs/rpc`,
`smb/session`, `smb/handlers`). Its import rules start with no allowlist:
the first adapters were deleted rather than moved, so nothing is
grandfathered in. It will also list adapter files over 800 lines and fail on
one not in its allowlist (§2.5), once the plan's ledger row for it lands; that
allowlist starts with `core`'s `pipeline.go`, `hold.go` and `chain.go`. It
counts hand-written non-test files only: a generated file, recognised by Go's
standard `// Code generated ... DO NOT EDIT.` header and not by its name, is
held by its generator's check, which fails a change whose code differs from a
fresh run, so it needs no allowlist entry. The
walk reads each package's own imports; its `_test.go`
files may also import `pkg/vfs/vfstest` and `adaptertest`, whose in-memory
service builds the real filesystem, and `internal/prof`, a profiler importing
only the standard library; `adaptertest`'s own files may import
`pkg/vfs/vfstest` and `internal/prof`. From outside the module an adapter
imports only what the test's list names, each entry added with its reason:
the tracing API `Deps.Tracer` names and its span attributes, and in its test
files also the tracing SDK, its span recorder, the no-op tracer and a diff
library.
Nothing else the list forbids is allowed, so no forbidden package reaches an
adapter's build. The other direction, that the service imports no adapter,
stays with the service's own architecture check
([RFC 17 §8](rfc-17-vfs.md#8.%20Conformance)).

### 7.2 Handlers against a verified service

Each handler is tested against the **in-memory service**, `memory.New`: the
real `*vfs.Filesystem` over memory stores, passing the service's conformance
suite ([RFC 17 §8](rfc-17-vfs.md#8.%20Conformance)). Error answers and reply edges
come through `vfstest`'s fault wrapper around it, which fails a named method
on cue ([RFC 29 §4.11](rfc-29-test-harness.md#4.11%20Test%20doubles)). A
handler test asserts two things:

1. the encoded reply is the expected bytes or golden fields, for a success and
   for each injected error;
2. the state the service holds afterwards is what the request asked for — the
   bytes at the offset written, the open's deny mode refusing a conflicting
   open, nothing changed where the request should have changed nothing.

Argument translation shows in that state. An SMB `CREATE` whose deny mode is
dropped on the way to `OpenRequest` still opens the file, and every
single-client test passes; a second, conflicting open that succeeds shows the
field missing. An offset truncated to 32 bits shows in the file's content, a
disposition swapped in what the open created. A request field with no
observable effect is checked by the codec round trips and golden vectors
(§5.4), not by the handler test. Reply edges the store cannot easily produce —
a size past 2^32, a time before 1970, every service error on every operation —
are one line of the fault wrapper.

The one-call rule of §4.3 is read from `memory.New`'s record of the
mutating calls it served. The record lives in a recording wrapper in `vfstest`
around the `*vfs.Filesystem`, never in `*vfs.Filesystem` itself; it records each
call and passes it through, never answering in its place, the kind
[RFC 29 §4.11](rfc-29-test-harness.md#4.11%20Test%20doubles) allows when the call
reaching a dependency is itself the requirement. A handler test
fails when a request leaves more than one, so the operation table needs no
column for it. The record keeps the calls §4.3 places outside the rule too,
each with its reference and its answer, and the test exempts each by the
request it came in, never by its operation alone, since `FreeState`,
`Connect`, `AddSession` and `Disconnect` are each some handler's one call: a
`CancelLock` or `Unwatch` after that request's `Park` was refused, a
`CancelLock` of an SMB open's waiting lock before that request's `Lock` or close,
an `Unwatch` of an SMB open's watch before that request's close, either once for
each open that request closes, a
`FreeState` of the reference that request's call was answered `ErrState`
(`Revoked`) for, a `Disconnect` with `Last` at the `Gen` that request's
previous `Disconnect` returned, session setup's client-record calls in the
leg that completes the setup with a verified identity, a `Principals` call
in a request §4.3 names for it, each `Close` of an open of the tree a
`TREE_DISCONNECT` ends, and the `Close` of the open a `CREATE`'s own `Open` made
when its tree was disconnected while it ran. So a `FreeState` with no revoked answer before it, a `Connect` on
every leg, or a `Find` in a `READ`, still fails the test. A handler that answers from adapter
state where it should have
called the service is caught by the same record: the missing call shows as a
missing entry (§4.3). Read-only calls are not asserted, so a handler free to
fetch attributes once rather than twice does not break its test. The service
decides; a handler that works only because it did the checking
itself, rather than the service, shows as a reply the service's state does not
explain. Semantics are tested once, in the service's suite
([RFC 17 §8](rfc-17-vfs.md#8.%20Conformance)).

**Example.**

```go
func TestWrite3(t *testing.T) {
	mem := memory.New(t)                               // the in-memory service, held to RFC 17 §8's suite
	svc := vfstest.Faults(mem)                         // passes through until told to fail
	h := &v3.Handlers{svc: svc}                        // what nfs.New would build (§4.7)
	fh := mkfile(t, mem, "f")
	rep := runGolden(t, h.OpTable(), "write3-4k.call") // golden request bytes through the row: 4 KiB at 8192, FILE_SYNC
	assertGolden(t, rep, "write3-4k.reply")
	assertContent(t, mem, fh, 8192, data4k)            // the offset reached the service whole
	assertOneMutation(t, mem)                          // mem's own record: one mutating call

	svc.Fail(vfs.OpWrite, vfs.ErrShareViolation)       // the next Write fails
	rep = runGolden(t, h.OpTable(), "write3-4k.call")
	assertStatus(t, rep, NFS3ERR_ACCES)                // the table's row, not a guess
}
```

### 7.3 The error tables are total

Each error table declares its domain: the errors its callers can hand it,
drawn from `vfs.Errors()` and `core.Errors()` (§4.7's own refusals)
([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)) and the
protocol's own, every such sentinel and one value of every typed kind. The
domain is data in code, declared beside the table it belongs to, and reviewed
against the protocol RFC as the rows are. A table whose operations reach the
whole service declares all of `vfs.Errors()`; one whose callers are narrow,
such as a stage's table, a compound's outer table or a program whose
procedures make one service call, declares what those callers return, and the
declaration says why each error it leaves out cannot reach the table. A test
asserts each adapter's table has a row for every error of its domain, for
every operation and version the table distinguishes, and fails a table that
declares no domain. A new service error fails this test until each protocol
says what it means on its wire, in every table that declares the whole
service. An error a domain leaves out needs no row, so a table carries no
fault rows for errors that cannot reach it; one that does reach it is
answered the fault and counted as unmapped (§10.1), and the domain is then
wrong, not the table. A leaving-out the test can check from the table itself,
such as no row needing a precondition whose refusal the domain omits, is
asserted by the same test. The same test pins each table's `NotFailure` rows, as their `Ops` and
`Status`, to the pairs its protocol RFC lists, none for NFS (§4.7's
`ErrorRow`). A row names the command, not the FSCTL, so review checks that each
`IOCTL` row's `Err` is its FSCTL's own. Go gives a sentinel no name at run time, so the `error` label's names
(§10.1) are a list kept by hand; the same test asserts it names every sentinel
`vfs.Errors()` returns, once each, under names unique, of lower-case letters,
digits and underscores. It reads `Errors()`'s own source in `pkg/vfs` with
`go/parser`: one `[]error` composite literal of the sentinels, each element a
bare identifier, which `Errors()` returns first and in that order, before its
typed values. A second such literal, or an element of any other shape, fails
the test. It asserts each name is the identifier at its place spelled as
RFC 25 §2.4 says, and that each value `Errors()` returns past them matches
exactly one of them under `errors.Is` without being it, so a sentinel added outside the
literal fails too.

### 7.4 Cross-protocol, through both adapters

The cross-protocol rows of RFC 17 §8 are driven once more through both adapters
on the composed node ([index](rfc-index.md#Test%20harness)): an NFS write against
an SMB deny mode, an NFS lock against an SMB lease, a rename over NFS of a
directory marked delete on close over SMB; a quiesced share and a
netgroup-restricted one refused on every entry path — `PUTFH` of a held
handle, a walk from `PUTROOTFH`, `LOCK` naming only an open, `MNT`,
`TREE_CONNECT` (§4.10). The service suite proves the rule;
these prove neither adapter routes around it.

### 7.5 End to end

Kernel clients against one composed node, in `test/e2e`, registered with the
harness as one suite ([RFC 29 §4.1](rfc-29-test-harness.md#4.1%20The%20registry%3A%20%60test%2Fsuites.yaml%60)).
Each check is a behaviour of this RFC that no lower layer can show, because it
needs a real client's retries, caching or socket:

| Requirement | Check | Fails without the rule |
| --- | --- | --- |
| §3.1 drain | Extract a source tarball onto an NFSv3 hard mount and onto an SMB 3.1.1 mount; stop the node mid-extraction with a 30 s drain deadline; start it again. Assert both extractions finish and the trees match a local extraction byte for byte. | a drain that drops in-flight requests, or answers them with a final error |
| §6.1 slow client | Client A reads a 1 GiB file over SMB and stops reading its socket. Client B runs `GETATTR` in a loop on another connection. Assert B's p99 within 2× its unloaded p99, and A's connection closed after the write deadline. | a worker blocked on a client's socket |
| §3.2 reconnect | Restart the node under an SMB client holding a durable open, a second holding a persistent open on a continuously available share, and an NFSv4.1 client holding a session and a lock. Assert the persistent open is reclaimed and the durable reconnect is `STATUS_OBJECT_NAME_NOT_FOUND` ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)), and that the NFS client gets `NFS4ERR_BADSESSION`, opens a new session and reclaims its lock in grace ([RFC 14 §4.2](rfc-14-open-state.md#4.2%20Grace%20makes%20volatile%20state%20safe)). | adapter state assumed durable |
| §6.5 cancel | Over SMB, a blocking lock on a range another client holds, then `CANCEL`. Assert `STATUS_CANCELLED`, and the range lockable by a third client. | a cancelled request left unanswered or its waiter left behind |
| §6.2 order | An SMB client holding a lease opens the same file through a second handle in a conflicting way. Assert the lease break arrives before the `CREATE` reply. | a reply sent ahead of the break it depends on |
| §4.4 Kerberos and AD | Against the test domain controller: mount NFSv4.1 with `sec=krb5`, `krb5i` and `krb5p`, and connect SMB with Kerberos and with NTLM pass-through for a domain user with no local account. Assert each session's principal and SIDs, `krb5p` traffic unreadable in a capture, and a wrong password a logon failure, never a guest session. Rotate the keytab and assert a new mount succeeds while the first stays mounted. | a directory call left in an adapter, or a failed handshake that falls back to guest |
| §5.5 TLS | Mount NFSv4.1 with `xprtsec=tls`; capture the connection and assert no RPC is readable after the `AUTH_TLS` probe. With `mode: require`, assert a plaintext mount fails. Replace the certificate files and assert a new mount presents the new certificate while the first stays mounted. | TLS dropped in the move, or a certificate change that needs a restart |

The drain check runs after every merge; the rest nightly.

## 8. Wire tests

### 8.1 What they are for

Unit tests, golden vectors and the standard conformance suites check what their
authors thought to check. Clients depend on more: the exact status of an edge
case, the order of fields a dissector never looks at, a flag the specification
calls optional and every client sends. The way to find those is to put this
implementation beside a reference server and compare what each says to the same
client.

### 8.2 Differential runs

A wire test is a **script** — a sequence of requests, written against a scripted
client that can send exactly what it is told — run twice: once against a
reference server (Appendix C), once against DittoFS, each on a fresh share with
the same starting tree. Both runs are captured on the wire, decoded by a
protocol dissector into fields, normalised (§8.3), and compared field by field,
request by request.

![A wire test: one script sent to a reference server and to DittoFS, both captured, dissected into fields, normalised, and compared; equal is green, a difference with a recorded entry citing an RFC rule is green, any other difference is red with both captures kept](img/rfc20-wire-diff.svg)

- Scripts drive the protocol, not a kernel client. A kernel client's caching,
  retries and timing differ between runs and hide the reply under test. The
  kernel clients are exercised by the protocol suites
  ([RFC 21 §13](rfc-21-nfs.md#13.%20Conformance), [RFC 22 §18](rfc-22-smb.md#18.%20Conformance)).
- Scripts are written, not replayed from captures.
- Encryption and signing are switched off where the protocol allows, so the
  dissector sees the messages; one script per protocol runs them on, to compare
  the security exchange itself.

### 8.3 Normalisation

Two correct servers differ in values that mean nothing to a client. Before
comparison each is replaced by a stable token, consistently within a run, so
that "the handle this `LOOKUP` returned is the one that `READ` sent" still
compares:

- times a server set, nonces, verifiers, GUIDs, session, tree and async IDs,
  client IDs;
- file handles, `FileId`s, `READDIR` cookies;
- the `other` field of an ordinary stateid. Its `seqid` is compared, since a
  client acts on its increments
  ([RFC 21 §5.2](rfc-21-nfs.md#5.2%20Stateids)): a server that steps it 1→3
  where the reference steps 1→2 differs. The special stateids — all zeros, all
  ones, the current stateid — are compared as they are;
- numeric file IDs and `fsid`s;
- signatures, encrypted payloads, and the lengths of fields that carry only
  these;
- server names, domain names and scopes;
- a domain's SIDs. A well-known SID is compared as it is;
- a volume's serial number, and its total and free space;
- the offset of a buffer whose length is zero.

A server's time is one token whatever its value, since whether two of them are
equal depends on the step of the server's clock. A zero time, and a time the
script set, are compared as they are.

Everything else is compared, in the forms below: statuses, flags, which
optional fields are present, attribute sets and values, sizes, counts and
offsets, credit grants, and the order of entries a reply lists, other than a
directory listing's. A normalisation rule **MUST** name a field, never a
message: masking a whole reply to make it match is masking the test. A script's
opening, the same in every script, is compared once, in the scripts that test
it. In the others it has to succeed.

Three things are compared in a form of their own, since correct servers differ
in them and no client depends on it:

- **the entries of a directory listing are matched by name**, over all its
  pages, not by place: the order is the server's own
  ([RFC 7 §3.5](rfc-7-namespace-metadata.md#3.5%20A%20cookie%20survives%20concurrent%20mutation)). An
  entry only one server lists still differs;
- **an interim response is compared only at a step the script expects to
  wait.** At any other step a server sends one only when it is slow, so it is
  left out, and so is the async form it gives the final response;
- **credits are compared as their sum** over the responses of a compounded
  chain, and over the two responses of a request whose interim is left out. At
  a step that waits, each response's are compared.

**Example.** The same SMB `CREATE` reply, from each server:

```text
                        reference                    DittoFS                       normalised
Status                  SUCCESS                      SUCCESS                       compared: equal
FileId                  0x00000a3c:0x00007f11        0x00000001:0x0000001d         FILE#1 = FILE#1
CreationTime            2026-10-15T10:03:11.402Z     2026-10-15T10:03:11.981Z      TIME = TIME
MaximalAccess           0x001f01ff                   0x001f01ff                    compared: equal
Lease state             RWH                          RW                            compared: DIFFERS
```

The IDs and times become tokens and compare equal. The lease state is
compared and differs: the run is red, unless the divergence list has an entry
for this script and field citing the rule that grants `RW` here.

### 8.4 Divergences are recorded decisions

A difference that survives normalisation is one of two things:

1. **a bug**, and the run is red; or
2. **a recorded divergence** — an entry naming the script, the field, the two
   values, and the protocol RFC rule that makes this implementation differ: no
   short names generated, no UDP, no courtesy clients, no referrals. An entry
   with no rule to cite is not accepted.

The divergence list follows the known-failure rules of the
[index](rfc-index.md#Test%20tiers): an entry excuses one named field in one named
script, a difference it does not name still fails, and an entry that no longer
differs fails until it is removed.

Where the reference server itself departs from the specification, the
specification wins and the entry says so.

### 8.5 What wire tests cover, and when they run

Each protocol keeps a script per area its RFC owns — negotiation and security
setup, opens and caching grants, locks, directory listing at buffer edges,
attribute and information queries, errors for every status its error table
produces, and the operations it answers not supported. A new status in an error
table needs a script that provokes it or, where no client's request makes a
healthy reference server answer it, a row in the protocol's list of unprovoked
statuses, which gives the reason and names the test that covers the status.

Wire tests run nightly, against the reference servers of Appendix C, and on
demand against a single script. A red run keeps both captures and the
normalised diff as artifacts; a run that could not reach a reference server is
a failure, never a skip.

The reference captures are also the source of §5.4's golden vectors: a field
the reference sends that a codec decodes wrongly is found by the codec's own
tests, per change, without waiting for the nightly run.

**Suites.** §7's codec, stage, core, handler, boundary and in-process layers,
the translation tables and their fuzz seeds run in `unit`, and §6.10's codec and
pipeline allocation gates per change in a non-race cell of their own. A test of
those layers that waits on a stub runs red in a suite of its own,
`adapter-conformance`, under its own build tag, as a known failure
([RFC 29 §4.7](rfc-29-test-harness.md#4.7%20Grading%3A%20known%20failures%2C%20expected%20skips%2C%20quarantine%2C%20retries)),
until the change that fills the stub removes its entry; it fails on an
assertion or an error, never a crash ([RFC 29 §4.6](rfc-29-test-harness.md#4.6%20Results)). The conformance layer is
`pynfs`, `cthon04`, `nfstest`, `smbtorture`, `wpts` and `pjdfstest` on the
production profile. §7.4 runs in-process in `unit`, on the composed node, as
RFC 8's and RFC 18's rows on it do; §7.5 runs in `e2e`, its Kerberos mounts in
`e2e/kerberos`, and the NTLM pass-through row's end-to-end half runs in
`integration/ad-dc`. §8's wire tests of SMB run in `smb-wire`. No suite runs yet
those of NFS, the pass-through's asserted SIDs, a wrong password's refusal to
fall back to guest, or §6.10's end-to-end benchmark over SMB; over NFS it runs
nightly in `nfs-night`, on the dedicated host against the kernel's NFS server.

## 9. Invariants

| # | Invariant |
| --- | --- |
| A1 | An adapter imports, of the core, only what §2.3 lists (`pkg/vfs`, its own `pkg/adapter` surface, `pkg/resources`, `pkg/metrics` and `internal/tlsconfig`) and holds no metadata view, open state, engine, routing or identity component. |
| A2 | Nothing an adapter holds is written to the metadata store or replicated; everything a client can present back after its connection ends is held below the service. |
| A3 | An adapter caches nothing the service returned beyond the request that read it. |
| A4 | Every request passes the pipeline's stages in §4.1's order, through one implementation shared by every adapter. |
| A5 | A handler makes at most one service call that changes state, beside the calls §4.3 places outside that rule, and decides nothing on a file's attributes, mode or ACL. |
| A6 | A compound runs as a sequence of handlers, each admitted separately, with no lock held across them. |
| A7 | Every service error has a row in every adapter's error table; an error with no row is answered server fault and logged at error. |
| A8 | Decoders allocate nothing a length field claims before checking it against the bytes remaining and the protocol's cap. |
| A9 | The adapter does not copy `READ` or `WRITE` payloads, apart from encryption and signing. |
| A10 | No worker waits on a client; a slow client blocks only its own connection, and a connection at its flow-control bound is not read. |
| A11 | A drained or cancelled request is never answered with a final error the service may contradict, and a request cancelled by its client on a live connection is always answered. The one exception is an NFSv4.1 compound whose `SEQUENCE` marked its slot: the slot must hold a reply and no answer is safe, so the cancelled member's status is stored as [RFC 21 §3.1](rfc-21-nfs.md#3.1.%20Sessions%20and%20slot%20tables) has it, `NFS4ERR_SERVERFAULT` where nothing was. |
| A12 | The adapter maps no identity, applies no squash and grants no privilege; it hands the service what the handshake proved. |
| A13 | Every wire divergence from the reference server that survives normalisation is a red run or a recorded entry citing a protocol RFC rule. |
| A14 | Nagle's algorithm is off on every connection, and the socket buffers are left to the kernel. |
| A15 | No handler checks a precondition its operation-table row carries. |
| A16 | An adapter reaches the service only through the `Deps.VFS` it was built with; nothing looks the service up while serving. |
| A17 | A version or dialect selects a table; no handler branches on the version to decide which service call to make. |
| A18 | A pooled buffer returns to its pool, with its reservation, only at its last borrower's release; an idle node's pools hold zero reserved bytes. |
| A19 | A sidecar reaches no service and holds no client state, runs only while one of its adapters serves, and its failure fails neither an adapter nor readiness. |
| A20 | A connection reads the adapter's settings once, at accept, and a session at setup; a settings change never alters one already set up. |
| A21 | Each protocol has one codec, generated from its commands' struct tags; no handler or `ops` file reads or writes a byte, and a request whose structure does not decode is answered by the pipeline, the same way for every row; a selector the codec has no struct for decodes as unknown and is refused by its row's rule. |

## 10. Observability

What is measured, and how it is exported, is
[RFC 25](rfc-25-observability.md)'s. This section is the adapter's part, and
all of it lives in `core`: no protocol code records a metric, opens a span or
builds a log key. A protocol supplies names — its operations, through its
tables — and `core` does the rest. What only a protocol's code sees happen it
reports to `core` as an `Event` (§4.7's `Listener.Report`), and `core` counts it
under the series that event has, such as
[RFC 21 §14](rfc-21-nfs.md#14.%20Observability)'s back channel counters.

### 10.1 Metrics

Metric names follow [RFC 25 §2](rfc-25-observability.md#2.%20Metrics) and are
shown without the `dittofs_` prefix the exporter adds
([RFC 25 §2.1](rfc-25-observability.md#2.1%20Names)). Operation latency is
the service's ([RFC 17 §7](rfc-17-vfs.md#7.%20Observability)); the adapter
measures only what happens before and after the service call.

| Answers | Metric | Type |
| --- | --- | --- |
| How many connections, per protocol and state? | `adapter_connections{protocol, state}` | gauge |
| How close are the node's connections to `connection_limit` ([RFC 24 §4.4](rfc-24-resources.md#4.4%20Connections))? One limit spans every adapter, so it carries no `protocol` and is read against `adapter_connections` summed over every label; the node exports it, its current value read at each scrape | `adapter_connections_limit` | gauge |
| How often are connections refused or closed, and why? | `adapter_connection_closes_total{protocol, reason}` | counter |
| How much is in flight per protocol? | `adapter_requests_in_flight{protocol}` | gauge |
| How close does a connection come to its flow control's bound (§6.3)? Each request admitted observes its connection's count from `FlowControl.InFlight`, itself counted, and sets the limit to that flow's bound, the cap of 64 where the protocol has no flow control of its own, 0 for a flow with no bound; both are under the connection's `Stages.Protocol`. No series carries a connection label, which would be no closed set ([RFC 25 §2.4](rfc-25-observability.md#2.4%20Labels)): the limit is the last admitted connection's, one number while every connection of a label shares one cap | `adapter_connection_requests_in_flight{protocol}`, `adapter_connection_requests_in_flight_limit{protocol}` | histogram, gauge |
| How often does `core` refuse a request, and where? | `adapter_refusals_total{protocol, stage}`, `stage` where it was refused (below) | counter |
| How often is a compound's `READ` or `READ_PLUS` shortened to its cap or to the session's reply size (§4.3)? | `adapter_reads_shortened_total{protocol}` | counter |
| How often are replays answered from the cache? | `adapter_replay_hits_total{protocol}` | counter |
| How often does a chain's reply go out in more than one record, and why (§4.7)? | `adapter_chain_splits_total{protocol, reason}`, `reason` = `unwrap`, `decode`, `flow`, `reply_pool`, `quarter`, `record` | counter |
| How long are requests on the wire around the service call? | `adapter_wire_seconds{protocol, stage}` | histogram |
| How often does a handler fault? | `adapter_handler_panics_total{protocol, op}` | counter |
| How often does an error have no row? | `adapter_unmapped_errors_total{protocol}` | counter |
| What is held pending, and how often is a request refused past its floor with the hold pool full (§4.6)? | `adapter_held_requests{protocol}`, `adapter_held_bytes{protocol}`, `adapter_hold_pool_bytes`, `adapter_hold_refusals_total{protocol}` | gauge, gauge, gauge, counter |
| How close does a connection come to `Stages.MaxPending` (§4.6)? Each request going pending, held or parked, observes its connection's pending count, itself counted; both are under the connection's `Stages.Protocol`, the limit that label's `MaxPending`. **For SMB:** exported with the first SMB command that is held or parks ([RFC 22 §3.3](rfc-22-smb.md#3.3%20Sizes%20and%20credits)); NFS pends none, so until then the pair would read an empty histogram and a limit of 0, and is not exported | `adapter_pending_requests{protocol}`, `adapter_pending_requests_limit{protocol}` | histogram, gauge |
| Bytes in and out, `direction` `in` for bytes read from the client and `out` for bytes written to it | `adapter_bytes_total{protocol, direction}` | counter |
| How often is a protocol input refused as unmappable? | `adapter_translation_refused_total{protocol, reason}` | counter |
| Which neutral errors reach the wire? | `adapter_status_mapped_total{protocol, error}`, `error` from the service's closed error set | counter |
| How often do `Adapter` bytes fail to decode? | `adapter_record_decode_failures_total{protocol, reason}`, `reason` = `truncated`, `corrupt`, `unknown_version` | counter |
| How often is a replay answered from the record? | `adapter_record_replays_total{protocol}` | counter |

**Label values.** Each label is a closed set
([RFC 25 §2.4](rfc-25-observability.md#2.4%20Labels)):

| Label | Values |
| --- | --- |
| `stage` | the pipeline's stages in their order, each §4.1 name with its spaces as underscores, `route` from its refusal table among them, and two this table defines, `reply_wait` and `reply_too_big`: `frame`, `decode_header`, `unwrap`, `admit`, `replay_check`, `route` (where `Route` chooses the table and the pipeline checks the operation's row, §4.2), `decode_args`, `reply_wait` (the request's own reply reservation, between decoding and resolving), `resolve_ids`, `call_service`, `map_error`, `encode`, `wrap`, `send`; and `reply_too_big`, which only a refusal takes. `frame` and `call_service` name §4.1's steps but are no series' value (the two rows below) |
| `stage`, of a refusal | the stage that refused it: §4.1's table names most, and this row the rest. `route`: an operation the table lacks or an operator switched off, a version outside the row's, a need not met, and a `Route` that finds no table; a compound member whose code its table lacks, and one whose row's `Versions` does not hold the compound's version, among them, which the runner finds while decoding (§4.7) and counts where a request alone's would be. `decode_args`: a compound past its cap, refused before any member decodes, and a single-reply compound the drain refuses, judged whole once every member decodes and before any resolves its IDs (§4.7). `resolve_ids`: an expired credential and every other request the drain refuses before its call, both checked once its IDs are resolved. `replay_check`: the replay cache's copy, whose reply reservation answered `ErrDelay` with `DelayResources`. `reply_wait`: a request's own reply reservation that answered `ErrDelay` with `DelayResources` at its deadline. `adapter_connection_closes_total`'s `reply_wait` is another event of the same name: a connection closed because a reply carrying a status alone found no reply buffer within 30 s. `reply_too_big`: a request refused before it runs, its reply past a bound: the reply pool's ceiling; for §4.3's compound, a quarter of it or the protocol's record cap, a member left less than one byte of room within that cap among them; or, for an NFSv4.1 operation, what is left of its session's reply size or cached reply size (§4.3). `map_error`: a refusal `core` makes once the call has returned, as the answer is mapped: `Park`'s `ErrNotLast`, `ErrTooManyPending`, drain error and small-class `ErrDelay` with `DelayResources` (§4.7), a parked request the drain ends, a hold refused at `Stages.MaxPending` (§4.6), and the `ErrNotLast` that answers a held error before a chain's last member; the hold pool's refusal is `adapter_hold_refusals_total`'s alone, its one owner ([RFC 25 §2.7](rfc-25-observability.md#2.7%20One%20event%2C%20one%20owner)). `ErrCancelled` (§6.5) counts under no stage: the client ended its own request, and `core` refused nothing. `frame` and `send` refuse by closing the connection, which `adapter_connection_closes_total` counts, so neither is a refusal's stage; so does `decode_header` for a header that did not decode far enough to address a reply, which counts no refusal. `encode` and `wrap`, which §4.1's table does not list, are no refusal's stage: they run once the answer is chosen |
| `stage`, of `adapter_wire_seconds` | the stages from `decode_header` to `send`, `call_service` excepted: `decode_header`, `unwrap`, `admit`, `replay_check`, `route`, `decode_args`, `reply_wait`, `resolve_ids`, `map_error`, `encode`, `wrap` and `send`. `frame` mostly waits on the client, and the call's latency is the service's ([RFC 17 §7](rfc-17-vfs.md#7.%20Observability)). One observation is one request's time in a stage, so a stage's count is the requests that ran it, each member of an SMB chain being a request (§10.2). A stage its connection's `Stages` leave nil (§4.7), `unwrap`, `admit` or `replay_check`, runs `core`'s default and is neither timed nor observed, so the default's time, such as the cap's wait for a place (§6.3), counts under no stage, and its count is the requests a protocol's own stage ran. A stage a request runs more than once is observed once, its runs summed (the decision below). An NFSv4 compound runs the stages before its first member once, `decode_args` decoding every member before any runs (§4.7) and `reply_wait` taking its one reservation (§4.3); then `route` (each member's row checks), `resolve_ids`, `map_error` and `encode` once per member, as its runner repeats them, each run adding to its sum; then `wrap` and `send` once. A chain's members share `wrap` and `send`, observed once per record it sends, joined or split (§4.7), so their counts are records, but a record holding only an interim observes neither, as an interim alone does not. Each run is timed from the end of the step before it. The pipeline times and observes every stage; the metrics middleware (§4.7) only marks the call's start, which ends `resolve_ids`, and the call's end, from which `map_error` is timed. A parked request's `map_error` is timed from `done` (§4.7's `Park`): the wait between `Park` and `done` is the park's, never a stage's. A request refused before its call times the stage that refused it, where that stage is timed, and `map_error` from there. A status's wait, for the connection's one status wait and then for its buffer, counts under `encode`, whether a refusal's, a chain member's or a request's answered with a status alone (§4.7). Each attempt of a held request (§4.6) times its own stages from the attempt's start, adding to its sums; the wait between attempts is the hold's, which `adapter_held_requests` shows, never a stage's |
| `error` | one value per sentinel of the service's closed error set ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)), spelled as [RFC 25 §2.4](rfc-25-observability.md#2.4%20Labels) spells an error label, such as `not_found`, `exist`, `name_too_long` or `io`: a list kept by hand, which §7.3's test keeps whole. A typed error counts under its sentinel, the only one it matches (RFC 17 §4.3). Core's own refusals are not among them: `adapter_refusals_total` counts each by its stage. An `ErrDelay` with `DelayResources` that `core` builds itself, at a reply reservation's deadline, in `Park` or at a full hold pool, is the service's sentinel and counts under `delay`. That is a second event, not the refusal counted twice ([RFC 25 §2.7](rfc-25-observability.md#2.7%20One%20event%2C%20one%20owner)): this label counts the status that reaches the wire, and the refusal is counted where `core` decided it, under its stage, or, for the hold pool's, which comes after the call, by `adapter_hold_refusals_total`. An error no row maps (§4.5) takes no value: `adapter_unmapped_errors_total` counts it. A `NoReply` row counts nothing here, since nothing reaches the wire; a refusal it answers still counts under its stage |
| `op` | the operation's name in its table, lower-cased, such as `read` or `create_session`. Lower-cased, it is lower-case letters, digits and underscores only, and unique within its table; `NewOpTable` refuses a row that breaks either, naming it. One `protocol` and `op` pair is one series, so rows that share it count as one operation. `NewServer` refuses two tables its protocols list, of one `OpTable.Protocol`, that both hold a row name, so `New` fails at configured, not on a request (§4.7's `Protocol.Tables`), but for two cases of one operation reached two ways: two tables that both set `OpTable.Versions`, to ranges that do not overlap, as `testproto`'s two version tables do, and a compound row's `Members`, which take the compound's table's `OpTable.Protocol` and `OpTable.Versions` and whose rows may share a name with that table alone, as `testproto`'s do (the decision on comparing tables, below). NFS sets no `Versions`, so all its tables of one label compare, and its auxiliary programs name their rows apart with their program's name first, as `mount_null` and `nlm_lock`. A table two listeners list is one table, known by its pointer, so NFS's NLM and NSM tables, listed over TCP and UDP (§4.8), are checked once |
| `direction` | `in`, bytes read from the client, and `out`, bytes written to it (`adapter_bytes_total`) |

`adapter_wire_seconds` takes the `request` bucket set, and
`adapter_pending_requests` the `count` set
([RFC 25 §2.6](rfc-25-observability.md#2.6%20Histogram%20buckets)).

> decision: a stage a request runs more than once is observed once, its runs
> summed, not once per run. A compound member's row checks, ID resolution,
> mapping and encoding take a few µs each, below the `request` set's first
> boundary of 100 µs, so observations per run would land in the first bucket
> and add only count and sum, at four observes a member: 32 for an eight-member
> compound, against four summed. The clock is read at each run's boundaries
> either way, since a sum needs every run's time; summing saves the observes
> only. A finer bucket set would change RFC 25 §2.6's
> four sets and still pay the 32. Observe per run if a member's own spread is
> needed, with a bucket set that resolves it.

> decision: two tables of one `OpTable.Protocol` are told apart only by an
> `OpTable.Versions` a protocol opts into, nil meaning every version as
> `ErrorRow.Versions` does, not by a range every table must carry. NFS numbers
> its versions per program, so a required range would compare MOUNT v3 with
> NFSv3 and leave an NLM or NSM `NULL` row without its prefix unchecked; with
> none set, every pair of NFS's `nfs3` tables is compared. Only `testproto`,
> whose rows serve both its versions in each version's table, sets it. A
> compound row's `Members` take its table's `Versions` and may share a name
> with that table alone: a member and the row of its name there are one
> operation, run inside a compound or alone. Revisit if a second protocol sets
> `Versions`.

> decision: a connection's pending count is a histogram observed as each
> request goes pending, not the most any connection holds now. A label per
> connection is forbidden
> ([RFC 25 §2.4](rfc-25-observability.md#2.4%20Labels)), and the most over
> every connection needs either a walk of them at each scrape or a running
> maximum that every pend and every end updates under one lock per protocol;
> one observe on the pending path needs neither, and aggregates across nodes.
> It shows a connection that stays at `MaxPending` only in the window it got
> there, and reads a level between two of the `count` set's bounds as the
> upper one, SMB's 511 as 512. Export the most pending on one connection,
> read at each scrape, when a dashboard must show the level a connection
> holds now.

The `reason` of `adapter_connection_closes_total` is a closed set, one value per
close:

- at accept, before any byte is read:
  [RFC 24 §10](rfc-24-resources.md#10.%20Observability)'s `pool`, `limit` and
  `per_address`;
- by the client: `client`, the peer closed or reset the connection, or a read
  failed, as when keepalive or `TCP_USER_TIMEOUT` ends a peer that vanished
  (§6.7);
- at a deadline (§6.4): `handshake`, `read_timeout`, `idle`, `write_timeout`,
  `status_wait`, a reply carrying a status alone, a park's interim among them,
  that had not taken the connection's one status wait within 30 s of starting
  to wait, and `reply_wait`, one that had no reply buffer by then, holding that
  wait or, as a request admitted outside a chain does, waiting without it
  ([RFC 24 §3.3](rfc-24-resources.md#3.3%20Reply%3A%20charged%20before%20the%20call%2C%20and%20the%20call%20waits));
- by `core`: `write`, a failed write; `frame`, a framing error; `decode`, a
  header that did not decode far enough to address a reply; `unwrap`, an
  `Unwrap` that returned no header; `walk`, a chain member's `Next` that is not
  a valid step; `refusal`, a refusal whose row sets `CloseAfter` (§4.7), once its status is sent; `wiring`, a protocol wiring fault `core` finds, at accept or
  while serving: stages refused at accept, a stage a request needs that its
  stages lack, as `Hold` where a table Holds, a row whose `Decode` leaves out
  what its reply needs, as a compound row's head, or a table `Route` returns
  with no series resolved, one no listener's `Tables` listed, or for a
  version outside its `OpTable.Versions` (§4.7);
- by protocol code: `violation`, a `Conn.Close` (§4.7);
- by the adapter: `removed`, its address removed by `Reconfigure` (§3.1);
  `drain`, closed at the drain's end with a request still running, which is
  abandoned; `stop`, closed as the adapter stops with nothing left running.

The `state` of `adapter_connections` is `handshake` until `Conn.Established`,
then `established`. A connection's series take its `Stages.Protocol`; one
closed before its stages are built takes its listener's, which `NewServer`
reads (§4.7). No metric carries a client, principal, share or path label.

`adapter_record_decode_failures_total` is zero on a node of one release; any
increase is an alert, and raises `adapter_record_unreadable` (§3.7).
`adapter_unmapped_errors_total` and `adapter_handler_panics_total` are zero in
a healthy node; any increase is a bug, and alerts as one.

**How they are recorded.** The reader and writer count connections and bytes;
the pipeline counts refusals by stage and replay hits, and times the stages; the
compound runner counts, as a shortened read, each member whose `Bound` its room, or
a budget an earlier member put in `r.State`, lowered (§4.3), which only a `READ`'s or `READ_PLUS`'s hook does, and a
compound the drain refuses whole, which runs no member, counts none; the metrics
middleware (§4.7) marks the call's start and end, between which nothing is timed.
A compound the drain refuses whole is counted under `decode_args`; it is
judged once its reply is reserved (§3.1), so `decode_args` and `reply_wait`
are observed first and the judgment's time falls into `map_error`; a member
the drain refuses with a reply is timed under `resolve_ids`, the stage that
refused it. Every series a request can touch is
resolved once per server: a table's per-protocol, per-operation and per-error
series at `NewServer`, for every table its protocols' `Tables` list and each
compound row's `Members`, under its `OpTable.Protocol`, and
what a request records before `Route` (its admission, its replay check, and a
refusal of its header, of `Unwrap`, of `Admit`, or of a `Route` that finds no
table, and an error the stages' table leaves unmapped) under its connection's
`Stages.Protocol`. Recording
on the request path is then an atomic add or a histogram observe, with no label
lookup and no allocation (§6.9). A request's in-flight count moves from its
connection's label to its table's at `Route`. An NFS connection's
`Stages.Protocol` is `nfs3`, as NFS's auxiliary services are, since a header
that fails to decode names no version; an NFSv4 request's replay hit or
`Unwrap` refusal counts under `nfs3` with it. `protocol` is one of `nfs3`,
`nfs4`, `smb`, with NFS's auxiliary services under `nfs3`
([RFC 25 §2.4](rfc-25-observability.md#2.4%20Labels)).

> ponytail: one label per connection before `Route`. Read it from the decoded
> header's version when an NFSv4 replay hit or `Unwrap` refusal must be told
> from an NFSv3 one.

### 10.2 Spans

Tracing is [RFC 25 §6](rfc-25-observability.md#6.%20Tracing)'s; a trace starts
at the adapter, since neither protocol carries a client's trace context.

```text
adapter.nfs4.COMPOUND              request span: frame → send, opened by the pipeline
├─ adapter.nfs4.SEQUENCE           one child per operation, opened by the trace middleware
├─ adapter.nfs4.PUTFH
├─ adapter.nfs4.WRITE
│  └─ vfs.Write                    the service's span (RFC 17 §7), and below it the store's and engine's
└─ adapter.nfs4.GETATTR
   └─ vfs.GetAttr
```

- **The request span** opens as `adapter.<protocol>`, under its connection's
  label (`Stages.Protocol`, §10.1), and is renamed at `Route` to
  `adapter.<protocol>.<operation>`, the name its table gives the code its
  header names, such as `adapter.nfs4.COMPOUND`, `adapter.nfs3.WRITE` or
  `adapter.smb.CREATE`. One refused before `Route`, or whose code its table
  lacks, keeps its first name, so no wire value names a span; an NFSv4
  request refused before `Route` is named `adapter.nfs3`, after its
  connection's label (§10.1). It is
  opened when a record is framed, or, for each member
  of a chain (§4.7), when its header is read: a chain's members are requests of
  their own, each with its own request span and its own message's bytes, not
  children of one span as a compound's operations are. It ends when its reply
  is handed to the writer, or when it is dropped. The sampling decision is made
  as it opens, once, and travels with the context
  ([RFC 25 §6.3](rfc-25-observability.md#6.3%20Sampling%20and%20cost)): a
  sampled request's context carries its span and an unsampled one's none, and
  no component below opens a span without a sampled parent
  ([RFC 25 §6.1](rfc-25-observability.md#6.1%20Spans)).
- **One child per operation** in an NFSv4 compound, opened by the trace middleware
  (§4.7) and named `adapter.<protocol>.<operation>`, the operation's name as its
  table gives it ([RFC 25 §6.1](rfc-25-observability.md#6.1%20Spans)); a
  single-operation request has none. A handler opens no span.
- **A held request** (§4.6) keeps its request span across its re-drives, with
  one child per attempt once its hold begins, the first dated from its call's
  start, so the wait shows as the gaps between them; a call that never holds
  has none.
- **Attributes** are the closed-set fields, under these keys:
  `protocol`; `version`, the version or dialect `Route` accepted, set only
  then; `op`; `status`; `result`, what the service's call returned: `ok`, the
  closed error's name as the `error` label writes it, or `unmapped` for an
  error no row maps (§4.5); a request `core` refused, before its call or after
  it (§10.1's `map_error`, `Park`'s refusals among them), has none, but for a
  chain member before the last answered `ErrNotLast` in place of an error
  whose row holds, whose `result` is that error (§4.7);
  `request_bytes` and `reply_bytes`, a reply the writer never takes, its
  connection closed or its wrap refused, leaving `status` and `reply_bytes`
  off, and a replay hit, whose copy's status the pipeline never reads,
  leaving `status` off; `stage`, the stage that refused. `result` never takes an error's text, which
  can carry a path. Never a
  path, a name, a principal or a client address
  ([RFC 25 §5.4](rfc-25-observability.md#5.4%20What%20is%20never%20logged)).
- **Unsampled costs nothing.** With tracing off or a request unsampled,
  tracing allocates nothing and reads no clock: drawing the trace ID, which
  reads none, is its whole cost, and §6.10's pipeline benchmark asserts that
  it allocates nothing. So
  the pipeline decides sampling from the trace ID it draws for every request,
  which **MUST** come from a uniformly random source (`Deps.TraceIDs`, or
  `math/rand/v2`'s global source by default, which the tracing SDK's own
  generator draws from; a test's source excepted, RFC 29 §4.11), never
  from wire data or a counter: an ID a client could steer, from an XID or a
  message ID, would let it force sampling or evade it. It decides
  before it opens a span, by the tracing API's ratio rule (the ID's low eight
  bytes, read big-endian and shifted right by one, below `Deps.SampleRatio`
  × 2⁶³), and calls the tracer only for a sampled request: a tracer that
  samples nothing still allocates in `Start`. It opens the span with
  `adapter.StartRequestSpan` (§3.4), whose context carries the ID to the root's
  ID generator for that span alone and is not handed on, and the provider's
  sampler records every span so opened
  ([RFC 25 §8.1](rfc-25-observability.md#8.1%20What%20the%20root%20builds)):
  the adapter's decision is the only one, and a span's trace ID is the one the
  request's log lines carry.

### 10.3 Logs

The adapter's request-scoped log lines carry the request's trace ID, sampled or not,
so a line joins its trace when one was kept: the pipeline keeps the ID it drew
with the request and writes it on the request's lines, and no context the
request hands on carries it (§10.2;
[RFC 25 §5.3](rfc-25-observability.md#5.3%20Structure%20and%20correlation)).
So a line below the adapter carries it only for a sampled request, from the
span in its context, as RFC 25 §5.3's decision has it.
The ID is added to a line as the line is written, never through a
per-request `Logger.With`, which allocates on every request whether a line
is written or not. A request's debug line is built only once
`Logger.Enabled` reports debug on: an argument boxed into an `any`, as a trace ID passed
to `Debug` or to `slog.Any` is, allocates at the call whether the line is
written or not, so a refusal logged at debug would allocate on every refused
request with debug off. §6.10's gate counts `testproto`'s `Create` refused
with `ErrDelay` of `DelayResources`, which its tables map to `StatusDelay`, an
expected refusal, at a level that drops every line, against its
own successful run, so a debug line on that path that allocates fails it.
An error a row maps logs at debug, one no row maps at error (§4.5); a
misbehaving client is logged once per
connection, not once per request
([RFC 25 §5.2](rfc-25-observability.md#5.2%20Volume%20is%20bounded%20per%20incident%2C%20not%20per%20request)).

A connection's close is logged once, at its reason's level (§10.1): debug for
`client`, `idle`, `drain`, `removed` and `stop`; error for `wiring`; warning
for every other. A close at accept names a noisy subject, so its line is
rate-limited as RFC 25 §5.2 says: once a minute per reason, and for
`per_address` per address, up to 1,024 addresses, past which an address
shares the reason's minute
([RFC 24 §10](rfc-24-resources.md#10.%20Observability)).

## 11. Open questions

1. **Generated SMB codecs.** *Settled:* SMB2's codec is generated from struct
   tags on each command's structs, as the RPC programs' is (§5.1); MS-SMB2 §2.2
   is read once, into the tags, and no machine-readable definition is written.
2. **Duplicate-request caches for NFSv3 and NFSv4.0.** The first adapters kept
   one in adapter memory, keyed by client address, XID and a checksum of the
   call, so a retransmitted `REMOVE` or `CREATE` on a hard mount is not
   answered `NOENT` or `EXIST`; the adapters keep none yet (the plan's
   deferral ledger holds it). The service's dedup table covers forwarded calls
   ([RFC 17 §4.7](rfc-17-vfs.md#4.7%20Callable%20across%20the%20network)),
   not a single node's. For parity §4.7's `Replay` stage carries such a cache
   for both; whether the service's dedup should cover it instead is RFC 21's
   to settle.
3. **NLM and NSM over UDP.** Served by the first adapters, not yet by these
   (the plan's deferral ledger holds the datagram listener), and needed by
   clients that send lock
   requests only over UDP; [RFC 21 §2.2](rfc-21-nfs.md#2.2%20TCP%20only) forbids
   it. Parity keeps it until RFC 21 decides which clients lose locking.
   MOUNT over UDP is not kept: RFC 21 §2.2 serves MOUNT over TCP only. A
   client that defaults to UDP falls back to TCP when the port mapper offers
   only TCP; one told `mountproto=udp` fails to mount.
4. **SMB2's answer to a request that does not decode.** §4.2 answers every
   command `STATUS_INVALID_PARAMETER`. To be confirmed per command against
   captures of Windows and Samba (§8) before the row is fixed.
5. **The tag syntax.** *Settled:* each protocol's generator fixes its tag's
   spelling and refuses a key it does not know: SMB2's `smb2` tag takes
   `empty`, `size`, `name`, `offset`, `len`, `count`, `max`, `align`, `utf16`,
   `chain`, `union`, `case`, `default`, `exact` and `since`; XDR's `xdr` tag
   takes `max`, `since`, `union`, `default`, `arm` and `case` (§5.1).
6. **`Row`'s hooks.** `Row(code, name, needs, handler)` takes `Bound`,
   `Resolve`, `Role` and `Handle` through an optional `Hooks[Req]`, and the
   other columns are set on the `*Op` it returns (§4.7). Whether those
   belong in `Row`'s arguments instead is open.
7. **Which stage builds the caller.** §4.4 has the `Router` resolve the
   credential into `r.Call` and the pipeline check `needs`, not the `Security`
   stage: `Security` passes an `AUTH_SYS` call unchanged and runs before a
   table is chosen, so it cannot see a row's `Needs`. Revisit if `Security` is moved after
   routing.

## Appendix A — prior art

*Non-normative.*

- **Samba** — the SMB protocol layer (`smbd`'s request processing) calls a VFS
  layer for every file operation, and keeps sessions, tree connects and
  `FileId` tables in its own memory; its `smbtorture` suite is a long-lived
  example of protocol-level tests separate from file-system tests.
- **NFS-Ganesha** — one dispatcher for every NFS program and version, request
  queues per transport with a fixed worker pool, the protocol layer calling the
  FSAL and nothing else.
- **The Linux NFS server** — the `svc` layer handles transport, record marking
  and the duplicate request cache, and dispatches to per-version procedure
  tables. Its NFSv4 compound processing reads a per-operation table of flags —
  allowed without a filehandle, modifies state, cacheable, handles wrong
  security — and a per-operation reply-size estimate, checked before each
  operation runs against the session's reply limit: the model for §4.2's columns
  and §4.3's reply budget. A transport is served by one thread at a time, so
  requests on one connection are read in order and run in parallel. Its newer
  XDR codecs are generated from the specifications' XDR.
- **Samba's SMB2 server** — one dispatch table whose rows say whether a command
  needs a session, a tree connect or a file ID, and whether it changes state;
  checked before the command's handler runs. Interim responses and re-driven
  requests are a mechanism of the request layer, not of each command.
- **Wireshark and its dissectors** — the de facto field-level description of
  both protocols, and what makes the differential runs of §8 cheap to build.

## Appendix B — where the current code differs

*Non-normative.* The code on the branch this RFC was written against, by section.
The order in which the service lands is [RFC 17 §9](rfc-17-vfs.md#9.%20Migration)'s;
the current adapters are deleted, not moved, at stage 5 of RFC 20's plan.

**The goal is feature parity, not a port.** Every feature a client sees today
— each protocol version, operation, side behaviour and setting — is served
after the move to this shape, and the conformance suites that pass today still
pass. The code is not carried over for its own sake: a mechanism of today's
adapters survives only where a feature needs it, and then in the place this
RFC gives it. A mechanism no feature needs is deleted, and the table below says
which.

| § | This RFC | The code today |
| --- | --- | --- |
| §2.3, §7.1 | adapters import only the service | handlers reach the metadata service directly at about 70 call sites, the lock manager in 15 files, the block store in about 30, through runtime interfaces that return the concrete metadata service; no import check exists for adapters (the block packages have one, the pattern to copy) |
| §2.5 | one operation per file, under 500 lines | 66 of 453 non-test adapter files are over 500 lines; the largest, SMB session setup, about 2,400 |
| §2.5 | adapter code under `internal/` only; `pkg/` imports none of it | each protocol is split across `pkg/adapter/{nfs,smb}` — connection loops, dispatch, the reply cache, NLM, in files of 40–52 KB — and `internal/adapter` — handlers and codecs — with no rule between them |
| §3.4, §4.7 | built once from `Deps`; handler sets hold the service; small per-protocol stages | each protocol has one handler struct holding a runtime registry that hands out the stores; SMB's also holds the session tables; framing, signing, credits and replay are inline in each connection loop |
| §2.4, RFC 17 §5.1 | the service orders a write | the prepare-write, block-store write, commit-write, flush sequence is repeated in the NFSv3, NFSv4 and SMB write handlers and in SMB copychunk and sparse handlers, through shared write helpers |
| §2.4 | conflicts are the service's | SMB handlers check locks for I/O in six places and lock directly; NFSv3 handlers break caching grants themselves before write, read, remove and rename; NFSv4 locks through its own state manager |
| §2.4, RFC 17 §4.9 | admission is the service's | share admission runs in four places — NFSv3 dispatch, the NFSv4 auth-context builder, MOUNT, SMB tree connect — and share-permission policy is written twice |
| §2.3 | one shared translation | ACL translation, access-mask conversion and attribute conversion are each written per protocol, access masks twice within NFS |
| §3.1 | one lifecycle | one accept-and-drain shell is shared; each protocol's stop sequence and auxiliary listeners are hand-ordered per adapter |
| §3.5 | sidecars run by the node, each declaring its adapters | each adapter runs its own sidecar group: NFS the port mapper, system rpcbind registration and NSM notify (which stays with the NFS adapter as an auxiliary service), SMB mDNS and WS-Discovery; mDNS is wired separately in each adapter; the port mapper is already a sidecar that fails soft, as §3.5 has it |
| §2.5 | `wire/` pure codecs in both protocols | NFS codecs under `xdr/` and the RPC layer mixed with dispatch; SMB codecs split between `smbenc`, `header` and handlers |
| §4.2 | a crashed handler is answered server fault | recovered and logged per connection; the slot is freed, no reply is sent, nothing is counted — **replace** with the recovery middleware |
| §3.1 | draining lets requests finish | stop cancels every request's context at once and sets a 100 ms read deadline on every connection — **replace** |
| §6.4 | connections past the limit closed at accept | at the limit the accept loop stops calling `Accept`, so clients wait in the backlog; no per-address limit; NFS checks a second, live limit per accept and logs each refusal — **replace** with one limit in the settings snapshot |
| §3.6 | settings read once per connection | NFS re-applies its live settings to shared state on every accept — **replace** with `Reconfigure` |
| §6.4 | frame deadline, accept backoff | both exist (a read deadline per request; backoff from 10 ms to 1 s) — **keep**; the backoff never reports a lost listener |
| §6.4 | the request deadline on every call, held requests exempt | a fixed 30 s deadline set at the block-store calls only, so SMB's async requests are not cut off — **replace** |
| §3.2 | cleanup waited on per session | one handler-wide counter every `SESSION_SETUP` waits on, for at most 3 s — **replace** with the session registry's wait (§4.7); the behaviour stays, since without it a reconnect meets `STATUS_DELETE_PENDING` |
| §2.2, A3 | no cached permission decisions | the NFSv3 handlers cache share-permission results per credential with a TTL — **delete**: admission is the service's, per request |
| §3.6 | share policy read per request by the service | the SMB adapter re-checks every session and tree on a goroutine when grants change — **delete** |
| §3.2 | the client registry fed by `core` | each adapter writes the control plane's client table from its connection loop — **replace** with `Connections()` (§3.4) |
| §4.2 | operations switched off by a setting, answered as absent | an NFS per-adapter block list, checked in the dispatchers — **replace** |
| §5.5 | TLS below the pipeline | NFS over TLS with opportunistic and required modes, mutual TLS and certificate reload — **keep**, through `Conn.StartTLS` |
| §7 | the in-memory service, its fault wrapper and the null service | shared fixtures in `internal/adapter/testruntime` build real stores — **replace**; the fixture is where the in-memory service starts |
| §4.10 | no pseudo-filesystem and no entry gate in the adapter | the NFSv4 adapter builds the pseudo-filesystem itself (`v4/pseudofs`, about 900 lines, used from 33 files) and gates share entry at `PUTFH` and a junction-crossing `LOOKUP` (`shareEntryStatus`), which checks share state and netgroups but not the flavour policy, so `LOCK`, `LOCKT`, `LOCKU` reach a Kerberos-only share over AUTH_SYS — **delete** both; the service's per-call admission covers every path |
| §4.1 | one pipeline | two dispatch stacks with nothing shared above the socket; the connection loops are near-identical copies |
| §4.2 | precondition columns | SMB's table carries needs-session and needs-tree; NFSv4 looks operations up in three per-version maps with a per-share block list; NFSv3 gates in its dispatcher |
| §4.3 | reply budget before each operation | the NFSv4.1 compound enforces the reply size; the per-compound cap is 128 operations |
| §4.4 | one `gss` package for both adapters | NFS (`rpc/gss`) and SMB (`smb/auth`, `kerberos_auth.go`) each decode Kerberos with their own code over a shared `internal/auth/kerberos` service; SPNEGO and NTLM are SMB's alone — **replace** with `gss`, keeping the mechanism code |
| §4.4 | the authenticator holds every secret and directory connection | the SMB `SESSION_SETUP` handler runs NETLOGON pass-through to the domain controller itself (`tryNetlogonFallback`, `tryNetlogonBind`); NFS's GSS layer holds and hot-swaps the keytab verifier — **replace** with the authenticator behind `SignIn` ([RFC 18 §3.1](rfc-18-identity.md#3.1%20The%20authentication%20interface)); SPNEGO, NTLM message handling and the GSS per-message code (`smb/auth`, `nfs/rpc/gss`) **keep**, moved to `gss` (§4.4) |
| §4.4 | no identity mapping in adapters | squashing and identity mapping run in the NFS adapter; SMB resolves SIDs through its own paths |
| §4.5 | one total table per protocol | three status tables (NFSv3, NFSv4, SMB), no totality test |
| §5.1 | one generated codec per protocol | NFS codecs are hand-written, with a reflection-based XDR library still used for the RPC envelope and MOUNT; SMB uses one encoder in most handlers and raw byte order in a few |
| §5.3, §6.6 | no payload copy, gathered writes | replies are copied into a fresh buffer (NFS) or a pooled frame (SMB); no gathered writes; a three-class buffer pool exists |
| §5.4 | golden vectors and fuzzing | one fuzz target (RPC auth); no golden vectors for handler messages |
| §6.8 | reference-counted buffers behind a reservation | a three-class `sync.Pool` of raw byte slices behind package-level `Get` and `Put`; no reservation and no reference count |
| §6.10 | codec and pipeline allocation gates against a null service | no allocation assertion in adapter tests; no null service |
| §6.1, §6.3 | flow control is the protocol's | one goroutine per connection and one per request, bounded by a per-connection cap of 100 for both protocols; slots (64) and credits exist; no node-wide in-flight bound |
| §6.7 | TCP options | Nagle off and keepalive at Go's 15 s default already; no probe count or `TCP_USER_TIMEOUT` set; socket buffers untouched |
| §7.2 | handlers against a verified in-memory service, faults injected | handler tests run on real in-memory stores and engines; four fakes in total |
| §8 | differential wire tests | a capture corpus with a normaliser exists for Kerberos, LDAP, NFSv4 ACLs and SMB security descriptors only; standard suites run nightly; the interop playbook is manual |
| RFC 21 §2.2 | every NFS-family program over TCP only | NFS itself is TCP only, but MOUNT, NLM and NSM are also served over UDP |

## Appendix C — the reference profile for wire tests

*Non-normative; a profile.*

| Protocol | Reference | Why |
| --- | --- | --- |
| SMB | Samba, current release | what a nightly run can host freely; where it departs from Windows, the divergence list names it |
| NFS | the Linux kernel NFS server | what Linux and macOS clients are tested against |

One reference per protocol. A comparison against Windows Server is a manual
run, made when a Windows client depends on behaviour Samba differs on.

Capture with `tcpdump`, decode with `tshark`'s dissectors into fields (its JSON
output), normalise and compare with a small matcher; on a non-standard port
`tshark` needs the port hinted to its dissector. The interop playbook in the
debugging guide is the manual form of the same run.
