---
rfc: 22
title: "RFC 22 — SMB"
component: smb
status: draft
depends_on:
  - "[[rfc-0-data-lifecycle]]"
  - "[[rfc-1-journal]]"
  - "[[rfc-5-transforms]]"
  - "[[rfc-6-block-metadata]]"
  - "[[rfc-7-namespace-metadata]]"
  - "[[rfc-8-engine]]"
  - "[[rfc-12-snapshots]]"
  - "[[rfc-13-configuration]]"
  - "[[rfc-27-namespace-migration]]"
  - "[[rfc-14-open-state]]"
  - "[[rfc-15-topology]]"
  - "[[rfc-16-metadata-store]]"
  - "[[rfc-17-vfs]]"
  - "[[rfc-18-identity]]"
  - "[[rfc-19-authorization]]"
  - "[[rfc-20-adapters]]"
  - "[[rfc-21-nfs]]"
  - "[[rfc-24-resources]]"
  - "[[rfc-25-observability]]"
  - "[[rfc-28-journal-format]]"
aliases:
  - RFC 22
  - SMB
tags:
  - rfc
---
# RFC 22 — SMB

**Status:** draft. [§20](#20.%20Open%20questions) lists what is known to be undecided.
**Audience:** anyone changing the SMB adapter — dialects, sessions, opens and
leases, information classes, FSCTLs, the IPC$ services — and anyone deciding
what a Windows client sees when a node goes away.

Conventions, RFC 2119 keywords and test tiers are set once in the
[index](rfc-index.md). This document specifies behaviour, not the current code.

---

## Start here

*Explanatory. The rules are in §1 onward; where this section and a rule differ, the rule wins.*

### In plain words

SMB (Server Message Block) is the protocol Windows uses for file shares: the
`\\server\share` paths in Explorer. A client signs in, connects to a share,
opens files, and reads, writes and locks through those opens. The server can
call the client back, for instance to take back a caching promise.

This RFC is the SMB adapter: the part of DittoFS that speaks SMB and turns each
request into a call on the filesystem service ([RFC 17](rfc-17-vfs.md)). It
makes every choice the SMB specifications leave to the server — dialects,
credits, how a durable handle is matched on reconnect, how a name made over NFS
looks on Windows — and says which record elsewhere each SMB object stands for.

It owns no durable record of its own — only the opaque `Adapter` bytes it
keeps in RFC 14's records, through the service (§16.4). Names, file IDs and attributes are
[RFC 7](rfc-7-namespace-metadata.md)'s. Opens, leases, locks and durable-handle
identity are [RFC 14](rfc-14-open-state.md)'s. Which shares exist and who may
connect to them are [RFC 17](rfc-17-vfs.md)'s. Behind the service, writes land
in a local journal and move to an object store in the background
([RFC 0](rfc-0-data-lifecycle.md)); SMB sees none of that.

**The problem, with one example.** Take the cluster: gateway nodes **P1**
and **P2** hold client connections, and node **S1** is the primary for
`profiles/alice/` — the one node that orders every change to those files. alice
signs in to **alice-pc**, and Windows attaches her profile container,
`profiles/alice/ODFC_alice.vhdx`: a 30 GB virtual disk with about 10.5 GB used,
held open all day and written in 64 KiB pieces. A connection is fragile; the
disk must not be.

1. **Negotiate and sign in.** alice-pc connects to the cluster's floating
   address, held by P1. The two agree a **dialect** (SMB 3.1.1) and the signing
   and encryption algorithms. alice-pc sets up a **session** with alice's
   Kerberos ticket; the session's keys live in P1's memory only.
2. **Tree connect.** alice-pc connects to `\\dittofs\profiles`. Every request
   is already signed, which the server required at negotiate. The reply carries
   the share's flags: whether every request must also be encrypted, and whether
   the share is continuously available. Assume here that it is not; the end
   of this example says what changes when it is.
3. **Open.** alice-pc sends `CREATE` for the VHDX asking for three things: read
   and write access, letting others read but not write; a **lease** with read,
   write and handle caching (RWH), so it may cache reads, buffer writes and keep
   the file open locally; and a **durable handle**, so the open outlives a lost
   connection. S1 records the open and grants all three. alice-pc gets a
   **FileId** in two halves: one derived from S1's record of the open, valid on
   any node, and one naming an entry in P1's local table.
4. **Network blip.** alice-pc's link drops for 10 s, and its TCP connection with
   it. The open does not go away: it lives at S1, which is still up, and it is
   durable, kept for its timeout — 60 s unless the client asked for more, at
   most 300 s. Every write S1 acknowledged is still in S1's journal.
5. **Reconnect.** alice-pc reconnects its durable open on a new session, and
   the rest of her day — a second sign-in, a node lost, sign-out — is walked in
   [§2](#2.%20A%20profile%20container%2C%20end%20to%20end).

If S1, not the network, had failed, the durable open would have gone with S1's
memory, and with it any write S1 had acknowledged but not yet synced. SMB has no
way to tell the client to resend those. So the reconnect is refused
(`STATUS_OBJECT_NAME_NOT_FOUND`), as on a Windows server that restarted, and the
client sees the disk fail rather than silently lose writes. Only a
**persistent** handle, offered on a continuously available share, survives the
primary: it is stored, every write through it is synced before it is
acknowledged, and it reconnects with its lease. That is why `profiles` is made
continuously available in practice, and why [§2](#2.%20A%20profile%20container%2C%20end%20to%20end)
walks the same day with alice-pc asking for a persistent handle instead.

![Where SMB state lives: alice-pc's connection, session keys and credits, its tree connect to profiles and the volatile half of its FileId are in P1's memory only and rebuilt on reconnect; the second desktop's conflicting CREATE reaches P2, which answers STATUS_PENDING, frees its worker and re-runs the CREATE once the break ends; the open, its deny mode, RWH lease and durable identity, and the names, file IDs, attributes and streams are at S1, the primary of profiles/alice/, which sends alice-pc the lease break](img/rfc22-state-placement.svg)

**The words you need.**

- **gateway node / primary** — the node a client's connection is held by / the
  one node that orders a shard's writes; every node can be both
  ([RFC 0 glossary](rfc-0-data-lifecycle.md#Glossary)).
- **Dialect** — the protocol version a connection agrees at negotiate
  ([§3.1](#3.1%20Dialects)).
- **Session, tree connect** — a signed-in user on one connection / that
  session's attachment to one share; both live in one node's memory and are
  never stored ([§4](#4.%20Sessions), [§5.1](#5.1%20Share%20flags)).
- **Open and FileId** — one open of one file, and the number naming it on the
  wire ([§6.1](#6.1%20Opening%20a%20file),
  [RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)).
- **Lease (or oplock)** — a promise that lets a client cache reads (R), buffer
  writes (W) and keep a closed file open (H); taken back by a **break**
  ([§6.2](#6.2%20Oplocks%20are%20leases), [§6.3](#6.3%20Breaks),
  [RFC 14 §5.1](rfc-14-open-state.md#5.1%20What%20a%20grant%20is)).
- **Deny mode** — which other opens a granted open forbids, checked once, at
  open ([RFC 14 §6](rfc-14-open-state.md#6.%20A%20deny%20mode%20is%20checked%20at%20open)).
- **Durable / persistent handle** — an open that outlives a lost connection for
  a timeout / one that also outlives the loss of the primary
  ([§6.4](#6.4%20Durable%20and%20persistent%20handles)).
- **Held pending** — a request answered with an interim `STATUS_PENDING` and
  finished later by the adapter, because SMB clients do not retry
  ([§16.5](#16.5%20Errors)).
- **Grace period** — a window after a primary loses state in which only
  reclaims of held state are accepted
  ([RFC 14 §4.2](rfc-14-open-state.md#4.2%20Grace%20makes%20volatile%20state%20safe)).

**What this RFC promises.**

- Losing a gateway node loses no open state and starts no grace period; the
  client builds a new session and reconnects its durable and persistent opens.
  Opens that were neither are lost, as after any server failure.
- Losing a primary loses its durable opens, which are then refused on
  reconnect; only persistent opens survive it, and no write acknowledged
  through one is lost.
- A durable reconnect succeeds only for the same user, share, create id and
  lease key, within the open's timeout, and from the same client when the open
  is under a lease. Such an open, unless it is delete on close, is also matched
  by its file name, while it has one (§6.4).
- A request waiting on a lease break never holds a worker, and every break ends,
  by acknowledgement or at its deadline, before the waiting request's own
  deadline.
- Every oplock and lease is the same caching grant an NFS delegation is, so SMB
  and NFS clients of one file conflict with each other correctly.
- A name that is not valid UTF-8 is never shown over SMB under a substitute
  spelling; it is hidden.

### Scenarios

**build01 opens a file over NFS that alice-pc keeps handle-cached.**

1. alice-pc holds an SMB open of a file in `profiles` under a lease with handle
   caching, and a deny mode that refuses writers.
2. build01 sends an NFS `OPEN` for writing. Only that deny mode would refuse it,
   so it is not refused yet: build01 is told to retry while alice-pc's handle
   caching is broken ([§6.3](#6.3%20Breaks)).
3. If alice-pc's application had already closed the file and the client was only
   keeping it, the break makes alice-pc close it, and build01's open succeeds.
4. If the open is still in use after the break, its deny mode refuses build01's
   open ([RFC 14 §6](rfc-14-open-state.md#6.%20A%20deny%20mode%20is%20checked%20at%20open)).

Outcome: a sharing violation is decided only after the handle caching behind it
is broken, for either protocol.

**alice and bob sign in on one multi-session host.**

1. Both sessions come from one machine with one `ClientGuid`, so they share one
   client record, which holds no principal
   ([§4.4](#4.4%20The%20client%20record%20is%20the%20machine)).
2. After a 10 s blip, bob's session sends a reconnect naming alice's FileId. It
   is refused `STATUS_ACCESS_DENIED`: the principal differs
   ([§6.4](#6.4%20Durable%20and%20persistent%20handles)).
3. bob signs out before alice has reconnected. His logoff closes only his own
   session's opens; alice's disconnected open keeps running its timeout
   ([§4.4](#4.4%20The%20client%20record%20is%20the%20machine)).

Outcome: one machine, one record, and each user's opens answer only to that
user.

**A name made over NFS reaches Windows.**

1. On a `posix` share, build01 creates `a:b` over NFS.
2. alice-pc lists the directory and sees the name with the colon shown as
   U+F022, a private-use code point, and can open it
   ([§12.3](#12.3%20Names%20SMB%20cannot%20carry)).
3. build01 creates another name in a legacy 8-bit encoding, not valid UTF-8.
   alice-pc does not see it at all, and cannot open it by name
   ([§12.3](#12.3%20Names%20SMB%20cannot%20carry)).

Outcome: every name is shown under its own spelling, through a reversible
mapping, or not at all.

**How the rest is organised.** §2 walks a profile container through one day —
sign-in, steady state, a network blip, node failures, sign-out — and names the
section holding each rule; read it first. §4 (sessions) and §6 (opens, leases,
breaks, durable handles, replay) carry the story above. §3 sets dialects,
algorithms and sizes; §5 share flags and the `IPC$` services. §7 (byte-range
locks), §8 (change notification), §9 (file information), §10 (control codes),
§11 (security descriptors), §12 (names), §13 (rename and delete) and §15
(Previous Versions) can be skimmed on a first read. §14 covers Witness, the
service that tells a client where to reconnect; §16 gathers every translation
between SMB and the core, with its tests and metrics; §17–§19 the invariants,
conformance checks and other metrics. The appendices hold the reference tables:
create options, information classes, control codes and the character mapping.

---

## In short

- SMB 2.1, 3.0, 3.0.2 and 3.1.1 are served. SMB1 and SMB 2.0.2 are refused.
  Compression, SMB Direct and QUIC are not offered.
- The adapter only translates. Opens, durable and persistent handle identity,
  leases, locks, pending deletes, watches and copy state are
  [RFC 14](rfc-14-open-state.md)'s; names, streams, file ids and attributes
  [RFC 7](rfc-7-namespace-metadata.md)'s; share flags [RFC 16](rfc-16-metadata-store.md)'s
  `ExportPolicy.SMB`; tree connect and enumeration [RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees).
  The adapter is built as [RFC 20](rfc-20-adapters.md) describes — its
  lifecycle, request pipeline, codecs and connection handling.
- Sessions, channels, credits and keys live in one gateway node's memory.
  Multichannel binds channels on that node only. After the node is lost the
  client builds a new session and reconnects its durable or persistent opens.
- Writes on a persistent open, and on any open on a continuously available
  share, are synced before they are acknowledged. A durable open does not
  survive the loss of its primary.
- Signing is required for every session at negotiate; encryption is a share
  flag.
- A conflicting request waits on a lease break as an async `STATUS_PENDING`,
  completed by the adapter, never holding a worker.
- Names that are not valid UTF-8 are hidden from SMB; characters Windows cannot
  carry are shown through a fixed private-use mapping. 8.3 names are not
  generated. Timestamp suspension (−1 / −2) is held with the open at the
  primary.

---

## 1. Purpose

MS-SMB2 (the wire protocol) and MS-FSA (how a Windows file system behaves) fix
what a Windows client expects, and leave the server a long list of choices:
which versions and algorithms, how much a client may have in flight, which
metadata queries and control requests exist, how a durable handle is matched on
reconnect, what happens to a name the other protocol made. This document makes
each choice once, says why, and maps each SMB object onto the record that owns
it elsewhere in the set.

It answers:

> **For every choice the SMB specifications leave open, what does this server do,
> and which record in the rest of the set does each wire object stand for?**

### 1.1 Non-goals

This document **MUST NOT**:

- define a record. Opens, durable and persistent identity (CreateGuid,
  AppInstanceId, durable timeout, LockSequence), lease keys, parent lease keys
  and epochs, locks, pending deletes and copy state are
  [RFC 14](rfc-14-open-state.md)'s; numeric file ids
  ([RFC 7 §6.5](rfc-7-namespace-metadata.md#6.5%20A%20protocol%27s%20numeric%20file%20id%20is%20a%20stored%20number%2C%20never%20reused)) and the absence of 8.3 short names
  ([RFC 7 §3.7](rfc-7-namespace-metadata.md#3.7%20No%20short%20names)) RFC 7's; share policy [RFC 16](rfc-16-metadata-store.md)'s;
- decide admission, tree connect or share enumeration — [RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees);
- decide authentication, principals or the mapping of users to Windows
  security identifiers (SIDs) — [RFC 18](rfc-18-identity.md#4.4%20SIDs); or
  what a stored access control list (ACL) means and how it is evaluated —
  [RFC 19](rfc-19-authorization.md#2.%20The%20model). How a Windows security
  descriptor spells that ACL is this RFC's (§11);
- restate MS-SMB2 framing, or the rows of the status table that follow from
  MS-SMB2, which the adapter holds and
  [RFC 20 §4.5](rfc-20-adapters.md#4.5%20One%20error%20table%20per%20protocol) keeps total over
  [RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)'s errors;
- answer DFS (Distributed File System) referrals ([RFC 17 §1.1](rfc-17-vfs.md#1.1%20Non-goals)).

## 2. A profile container, end to end

*Non-normative.* The reference workload
([index](rfc-index.md#Reference%20workloads)) keeps each user's Windows profile
in one virtual disk, attached at sign-in and held open, through one handle,
until sign-out. This section walks alice's day on the Start here cluster (P1,
P2, S1 the primary of `profiles/alice/`) and names the section holding each
rule. Assume `profiles` requires encryption and is continuously available.

1. **Sign-in.** alice-pc reaches P1 through the floating address, agrees SMB
   3.1.1 and the first cipher in the server's order that it also offers
   ([§3](#3.%20Dialects%20and%20negotiation)), and signs in with alice's
   Kerberos ticket. The session's keys stay in P1's memory
   ([§4.1](#4.1%20Signing%20in)). Connecting to `\\dittofs\profiles`, it learns
   the share requires encryption and is continuously available
   ([§5.1](#5.1%20Share%20flags)). Because the share is continuously available,
   it also registers with the Witness service on P2, **(cluster)** ([§14](#14.%20Witness)).
2. **Attach the disk.** alice-pc opens `ODFC_alice.vhdx` for read and write,
   letting others read but not write, and asks for a read-write-handle (RWH)
   lease and a persistent handle ([§6.1](#6.1%20Opening%20a%20file),
   [§6.2](#6.2%20Oplocks%20are%20leases),
   [§6.4](#6.4%20Durable%20and%20persistent%20handles)). S1 records the open
   and grants both. The FileId it returns works on any node
   ([§6.1](#6.1%20Opening%20a%20file)). In the morning hundreds of users do
   the same at once — the sign-in storm — each also reading a small metadata
   file and releasing it.
3. **Steady state.** For hours, Windows overwrites 64 KiB pieces of the disk in
   random places. Because the open is persistent on a continuously available
   share, every one of those writes is stable: synced to the primary's journal
   before it is acknowledged, whether or not it asked for write-through
   ([§9.4](#9.4%20Writes%2C%20flushes%20and%20stability)). The lease lets
   alice-pc cache reads; nothing breaks it, because nobody else opens the file.
   512 credits keep its pipeline full ([§3.3](#3.3%20Sizes%20and%20credits)).
4. **Network blip.** alice-pc's link drops for 10 s; S1 stays up. The open
   stays at S1 with its lease and deny mode. alice-pc signs in again on P1,
   naming its old session so P1 tears it down first
   ([§4.3](#4.3%20Reconnect%20after%20a%20node%20is%20lost)), connects to the
   share and reconnects its handle; the reconnect is routed by the FileId to S1,
   which matches it against the open
   ([§6.4](#6.4%20Durable%20and%20persistent%20handles)). This works for a
   durable open as well as a persistent one: S1 lost nothing. A lock request
   it re-sends because the reply was lost succeeds without being applied twice
   ([§6.5](#6.5%20Replay)).
5. **P1 fails.** The floating address moves to P2, and Witness tells alice-pc
   so, **(cluster)** ([§14](#14.%20Witness)). Its session is gone with P1, but no open state
   was on P1, so there is no grace period
   ([§4.3](#4.3%20Reconnect%20after%20a%20node%20is%20lost)). alice-pc
   reconnects as in step 4, through P2.
6. **S1 fails.** Another node becomes primary of `profiles/alice/`. The
   persistent open was stored, and every write acknowledged through it was
   synced, so alice-pc reconnects to it with its lease and the disk holds every
   byte it was told was written
   ([§6.4](#6.4%20Durable%20and%20persistent%20handles)). On a share that is
   not continuously available, the handle would have been only durable, held in
   S1's memory with writes S1 had not yet synced: the reconnect is refused
   `STATUS_OBJECT_NAME_NOT_FOUND`, and the profile software sees the disk fail
   instead of reattaching one with a silent gap in it.
7. **A second sign-in.** alice signs in on a second desktop. Its open of the
   disk conflicts with alice-pc's lease: the request waits, without holding a
   worker, while alice-pc is asked to give up handle caching; then alice-pc's
   deny mode refuses it ([§6.3](#6.3%20Breaks)). If instead the profile software
   re-attaches the disk from the new machine with the same app instance id, the
   new open — from another client, by a user who may read the disk — closes
   alice-pc's first
   ([§6.4](#6.4%20Durable%20and%20persistent%20handles)).
8. **Sign-out.** Before letting go, the profile software compacts the disk:
   through the same handle it shrinks the container's end of file, by
   gigabytes at a time (30 GB to 24 GB in one test), with the lease and the
   persistent handle still held ([§9.3](#9.3%20Timestamps%2C%20allocation%20and%20sparse%20files)).
   Then alice-pc closes the handle: the open, its lease and its deny mode end
   at the primary ([RFC 14 §3](rfc-14-open-state.md#3.%20One%20table%20per%20file%2C%20at%20one%20primary)), and the session ends on
   its gateway node.

The conformance check for this walk is the profile-container row of
[§18](#18.%20Conformance).

## 3. Dialects and negotiation

A client's first request (`NEGOTIATE`) lists the protocol versions (dialects)
it speaks and, from 3.1.1, the signing and encryption algorithms it supports;
the server picks one of each, and which to offer is its choice. We serve the
SMB 2 and 3 dialects supported Windows releases use, refuse older ones, and
prefer the strongest algorithms that clients in use handle correctly (§3.2).

### 3.1 Dialects

- The server negotiates the highest of **3.1.1, 3.0.2, 3.0, 2.1** the client
  offers inside `adapters.smb.dialects`, the operator's range, all four by
  default ([RFC 20 §4.8](rfc-20-adapters.md#4.8%20Several%20versions%20of%20one%20protocol)).
- **SMB1 is refused.** An SMB1 `NEGOTIATE` naming `SMB 2.???`, the string of
  2.1 and later, is answered with the SMB2 multi-protocol response (MS-SMB2
  3.3.5.3.1); one that does not, `SMB 2.002` alone included, is answered by
  closing the connection (3.3.5.3.2).
- **SMB 2.0.2 is refused**: a client offering only it is answered
  `STATUS_NOT_SUPPORTED`.
- A 3.0 or 3.0.2 client's check, after signing in, that nobody tampered with
  the negotiation (`FSCTL_VALIDATE_NEGOTIATE_INFO`) is answered.
- **The `NEGOTIATE` response advertises exactly what is served.** A client uses
  a feature only when the response's `Capabilities` names it, so each dialect
  **MUST** set these and no others. "If asked" means set only when the
  client's `NEGOTIATE` request sets the same bit, as MS-SMB2 3.3.5.4 sets
  them:

  | Capability | 2.1 | 3.0, 3.0.2 | 3.1.1 |
  | --- | --- | --- | --- |
  | `SMB2_GLOBAL_CAP_LEASING` (§6.2) | set | set | set |
  | `SMB2_GLOBAL_CAP_LARGE_MTU` (§3.3) | set | set | set |
  | `SMB2_GLOBAL_CAP_MULTI_CHANNEL` (§4.2) | — | if asked | if asked |
  | `SMB2_GLOBAL_CAP_PERSISTENT_HANDLES` (§6.4) | — | if asked | if asked |
  | `SMB2_GLOBAL_CAP_ENCRYPTION` (§5.1) | — | if asked | clear: 3.1.1 negotiates ciphers by context (§3.2) |
  | `SMB2_GLOBAL_CAP_DIRECTORY_LEASING` (§6.2) | clear | clear | clear |
  | `SMB2_GLOBAL_CAP_DFS` | clear | clear | clear |
  | `SMB2_GLOBAL_CAP_NOTIFICATIONS` | — | — | clear |

  Without `PERSISTENT_HANDLES`, a client on a continuously available share
  asks only for durable handles, which a failover refuses (§6.4); without
  `LEASING` or `LARGE_MTU`, it falls back to oplocks or 64 KiB requests.

> decision: old dialects are refused. SMB1 has no unbroken signing, no durable
> handles and no leases; SMB 2.0.2 has no leases and no client identifier
> (`ClientGuid`), which is how [RFC 14](rfc-14-open-state.md#2.1%20Client) knows a client.
> Only clients older than any supported Windows release lose out: Windows Vista
> and Windows Server 2008 (not R2), whose highest dialect is 2.0.2, cannot
> connect; Windows 7 and Server 2008 R2 negotiate 2.1. Revisit 2.0.2 only for a
> client population that cannot negotiate 2.1.

- **`ServerGuid` is the installation's ID**, from `Deps.Server`
  ([RFC 20 §3.4](rfc-20-adapters.md#3.4%20Interface)), so every gateway node
  **MUST** answer the same value, across restarts too.

> decision: one `ServerGuid` for the installation, not the newly generated one
> MS-SMB2 3.3.3 asks for at each start. MS-SMB2 has an SMB 3.x client
> disconnect when a server name it knows answers with another GUID (3.2.5.2),
> and after a node is lost it reaches a surviving node under the same name
> (§4.3). A client that takes two nodes for one machine and binds a channel to
> the second is refused: as §4.2 says when that node holds no session of that
> ID, and by the bind's own checks, its signature at the latest, when it holds
> another's.
> A namespace move to another installation changes the GUID under one name, so
> whether a Windows client then reconnects is for §18's §6.3 move row to show.
> Draw one per start if a capture shows Windows clients reconnect cleanly after
> the GUID changes, and one value for two nodes harms them.

### 3.2 Algorithms, and what is not offered

On 3.1.1 the client offers algorithms in negotiate contexts, and the server
takes the first of its own order that the client also offers:

- protecting the negotiation (preauthentication integrity): SHA-512, the only
  one defined;
- encryption: AES-128-GCM, AES-256-GCM, AES-128-CCM, AES-256-CCM;
- signing: AES-GMAC, AES-CMAC; HMAC-SHA256 on 2.1;
- the server name the client meant (netname context): read, not checked;
- **not offered**: compression, the RDMA transform, and the transport
  capabilities context that signals QUIC.

> decision: an AES-128 cipher comes before the AES-256 one of its mode. The
> cipher is chosen for every 3.1.1 connection, encrypted or not, and Linux's
> client, which offers both, derives its signing key with a length of 256 bits
> once it is an AES-256 one, where a signing key is of 128: its signatures are
> then wrong and its mount is refused. A client that offers AES-256 alone gets
> it, though a Linux one set to do so is still refused. MS-SMB2 3.1.4.2 read
> literally gives the signing key 256 bits too; it stays at 128, as other
> implementations have it. AES-128 first is also the default of Windows and of
> Samba. The cost: clients that offer both encrypt with 128-bit keys. Overturned
> by a setting that names the ciphers, or by a client that must have AES-256 and
> offers both.

A 3.1.1 client that offers no cipher the server shares gets no encryption, and
cannot reach a share that requires it ([§5.1](#5.1%20Share%20flags)).

**No nonce repeats under one encryption key** (MS-SMB2 3.1.4.3). A session's
channels share its key, so they **MUST** share one nonce sequence: a 64-bit
counter that starts at a random value, with random bytes, fixed for the
session, filling the rest of the nonce. The nonce is 11 bytes for CCM and 12
for GCM (MS-SMB2 2.2.41), and what is left of the transform header's 16-byte
`Nonce` field is zero. The counter takes a new value for every message the
server encrypts, interim responses and break notifications included, and
re-authentication, which keeps the key, does not restart it. The random start
is for 3.0 and 3.0.2, where two sessions given one session key derive the same
encryption key.

> decision: compression is not offered. Content is already compressed below
> the protocol where that pays ([RFC 5](rfc-5-transforms.md)); per-message
> compression would cost the gateway node CPU on every read. Offer it when a
> wide-area deployment shows reads limited by link bandwidth, not by the node.

> decision: SMB Direct (over RDMA, remote direct memory access) and SMB over
> QUIC (a UDP transport for use across the internet) are not offered: the
> adapter has neither transport and TCP clients need neither. Offer SMB Direct
> with NFS over RDMA when a deployment has RDMA networks; QUIC when clients must
> reach shares across the internet without a VPN.

### 3.3 Sizes and credits

Credits are SMB's flow control: each request spends credits and each response
grants some back, so the credits a client holds bound how much it can have in
flight.

- The largest read, write and control request (`MaxReadSize`, `MaxWriteSize`,
  `MaxTransactSize`) is **8 MiB**, a request costing one credit per 64 KiB.
- A message, as its Direct TCP header counts it, is at most the large class's
  capacity, 8 MiB and 4 KiB
  ([RFC 24 §3.1](rfc-24-resources.md#3.1%20Buffer%20classes)): a longer one
  closes the connection ([RFC 20 §5.2](rfc-20-adapters.md#5.2%20Decoding%20is%20bounded)),
  and so does a Direct TCP header whose first byte is not zero, a NetBIOS
  session keepalive (0x85) among them.
- A response record is held to the same cap, and so stays within Direct TCP's
  3-byte `StreamProtocolLength` (MS-SMB2 2.1), which no record of 2^24 bytes or
  more fits. A single response is bounded by its class; a chain sends the
  responses it holds as a record of their own before its joined record would
  pass the cap
  ([RFC 20 §4.7](rfc-20-adapters.md#4.7%20Wiring%3A%20what%20a%20protocol%20plugs%20into%20%60core%60)),
  as it does before passing a quarter of the reply pool, which is past 16 MiB
  on a node whose memory limit is past 1 GiB.
- Each connection targets **512** credits outstanding, counting those the client holds and
  those a withheld interim's final response still owes. A synchronous response,
  and the interim response of a request held pending, grants what the client
  asks, at least 1, up to the target, but for two exceptions. An interim that
  withholds its request's credits (below) grants only what keeps the client's
  balance at one, which is 0 while it holds more. And no response grants a
  message ID 1024 or more, twice the target, past the lowest one the client has
  not used: a client that leaves an ID unused and goes on with later ones is
  granted less, down to 0, until it uses that one, whose credit it still holds
  (MS-SMB2 3.3.1.1). The final response of a request answered asynchronously
  grants 0, since its interim response already granted them; where the interim
  withheld them, the final response grants the rest. The server never grants
  past the target but for the one credit that keeps the client's balance at one,
  and never revokes credits already granted.
- Sequence windows, credits and outstanding requests are per connection, in the
  memory of the gateway node.
- **A held request's credits are granted in its interim response.** A request
  answered `STATUS_PENDING` (§6.3, §16.5) is granted its credits in the interim
  response (MS-SMB2 3.3.4.2), not held back until the final one, so the
  client keeps sending on its other trees while it waits. The one exception is
  a call still in the service past the pending ceiling, or past the floor with
  the hold pool full, whose interim withholds them but for what keeps the
  client's balance at one, and whose final response grants the rest (below). A
  `NEGOTIATE`, a `SESSION_SETUP` and a `TREE_CONNECT` put off get no interim, and
  their one response grants their credits (§16.5).
- **Held requests draw from the node, with a floor per connection.** Credits
  bound what is in flight, not what is held: a request held pending has
  already been granted its credits back, but for that exception, and holds
  last up to `pending_timeout`. Each connection is guaranteed **256** held
  requests and **32 MiB** of receive charge, each held request counted at its
  record's whole charge, buffer class and per-request overhead, and past
  either it draws on the node's one hold pool, a sixteenth of the process's
  memory limit, in which a held request past the floor is charged that same
  whole charge
  ([RFC 24 §4.3](rfc-24-resources.md#4.3%20Held%20requests%3A%20where%20their%20bytes%20go)
  owns the pool and which pool holds a held request's bytes). The count is the
  adapter's ([RFC 20 §4.6](rfc-20-adapters.md#4.6%20Held%20requests)): it counts
  every request of the connection it holds, whether between re-drives or
  waiting inside the service behind a clone under `vfs.WithHold`
  ([RFC 17 §5.9](rfc-17-vfs.md#5.9%20Copy%20and%20clone)), from its first hold
  until it is answered. A request whose hold starts on an error the
  service returned, with its connection past a floor while the pool cannot
  take it, is not held, and is answered
  `STATUS_INSUFFICIENT_RESOURCES` at once (§16.5), which MS-SMB2
  3.3.4.2 allows when asynchronous processing would exceed the server's
  resources, and nothing is held for it. Waiting locks (§7), change
  notifications and `READ`s of an empty named pipe are not counted against the
  floor: they keep no request record and no worker, and end only as RFC 14's waiter,
  the watch or the pipe does. They are parked instead
  ([RFC 20 §4.7](rfc-20-adapters.md#4.7%20Wiring%3A%20what%20a%20protocol%20plugs%20into%20%60core%60)'s
  `Park`), and keep at most a small-class reply: a notification whose changes
  do not fit is answered `STATUS_NOTIFY_ENUM_DIR`, and a pipe `READ` returns
  what fits as a short read with `STATUS_SUCCESS`, leaving the rest in the
  pipe for the next `READ`, as a `READ` that does not park does. A parked
  pipe `READ` of more than 4 KiB is a test row (§16.6).
- **A connection puts at most 511 requests pending**, held and parked together,
  a drain's refusals aside,
  one fewer than the credit target, as SMB's `Stages.MaxPending` bounds
  them ([RFC 20 §4.6](rfc-20-adapters.md#4.6%20Held%20requests)); past it a
  new one is answered `STATUS_INSUFFICIENT_RESOURCES` at once. So is one that
  would park past its client address's quarter of the reply pool, which the
  parked requests of all the address's connections share
  ([RFC 24 §3.3](rfc-24-resources.md#3.3%20Reply%3A%20charged%20before%20the%20call%2C%20and%20the%20call%20waits)).
  A call still in the service when its interim goes out is not refused while
  it runs, by the ceiling or the floor, since it may still apply. Past the
  ceiling, or past
  the floor with the hold pool full, its interim withholds its credits but for
  what keeps the client's balance at one, and its final response grants the
  rest, so the client's balance falls to one and it sends one request at a
  time until a final response returns more, since the target counts what
  those final responses still owe and a synchronous response grants no more
  than it; past the floor it keeps its
  receive reservation
  ([RFC 20 §4.6](rfc-20-adapters.md#4.6%20Held%20requests)). That bounds the
  rate, not the count: a request sent on the last credit that the interim
  timer also finds in the service goes pending the same way, so while such
  calls stay in the service the pending requests grow by one per round trip,
  and what bounds them is bytes — the floor, the hold pool and their receive
  reservations. The balance never reaches zero (MS-SMB2 3.3.1.2), a drain's
  refusals included (§16.5), so the client can still acknowledge a lease
  break the call may be waiting on. A chain member answered before it is
  granted its credits in full by its own reply, which goes out with that
  interim.

> ponytail: one credit target and one hold floor per connection, neither a
> setting, over RFC 24's one hold pool per node. 512 credits keep a client's
> pipeline full on a LAN. A multi-session desktop host carries every user's
> sessions on one connection, so 40 users' profile disks at queue depth 8 pass
> 256 held requests within a second of a freeze or a store stall; the pool,
> 4 GiB on a 64 GiB node, holds those 320 requests, and the floor keeps one
> busy host from starving the others when the pool is spent. The ceilings:
> many idle connections each allowed 512 credits, and a node whose pool is
> spent refuses past-floor holds with `STATUS_INSUFFICIENT_RESOURCES`, which
> guests see as failed I/O. Adapt the credit target to node memory when idle
> connections exhaust a node; the pool's own ceiling and trigger are RFC 24
> §4.3's, read from `adapter_hold_refusals_total{protocol="smb"}` (§19).

> decision: a compounded response is held to the message cap, 8 MiB and 4
> KiB, not to MS-SMB2 3.3.4.1.3's `Connection.MaxTransactSize` + 256, here 8
> MiB and 256 bytes, which is tighter by 3,840 bytes. That line is a SHOULD NOT
> that Windows servers do not compute ("Windows-based servers do not calculate
> the size of the response message", Appendix A, note 239), and `core` holds a
> chain to the one cap its framer states for every record. Hold a chain to
> `MaxTransactSize` + 256 if a client is seen refusing a compounded response
> between the two.

## 4. Sessions

A session is a user signed in on a connection; it holds the keys that sign and
encrypt every later message. The standard lets one session span several
connections (multichannel). We keep each session, with all its connections, in
one gateway node's memory; a client that loses the node signs in again.

### 4.1 Signing in

- `SESSION_SETUP` carries SPNEGO (the negotiation wrapper that picks an
  authentication method) with Kerberos or NTLMv2 (NT LAN Manager version 2),
  or a bare NTLMSSP message, which is taken as NTLM and answered bare: the
  Linux client sends it so (`fs/smb/client/smb2pdu.c`). NTLMv1 and LM (LAN
  Manager) are refused. Which identity results, guest and anonymous
  access, and whether NTLM is allowed at all are
  [RFC 18 §3](rfc-18-identity.md#3.%20Authentication)'s.
- A Kerberos ticket may list the client addresses it is valid from. Only its
  IPv4 and IPv6 entries restrict which client may use it: a ticket with none
  is accepted from any address, and a ticket with any **MUST** be refused
  unless the connection's address is one of them. Entries of other types,
  such as NetBIOS names, are ignored.
- The session key, signing key, encryption and decryption keys and the
  preauthentication hash are held in the memory of the gateway node, and
  **MUST NOT** be stored or sent to another node.
- **Signing is required server-wide, at negotiate.** Every `NEGOTIATE`
  response **MUST** set `SMB2_NEGOTIATE_SIGNING_REQUIRED`, so every client
  signs from session setup on. After a session is set up, every request on it
  **MUST** be signed or encrypted, and one that is neither is
  `STATUS_ACCESS_DENIED`; an unsigned bind has its own status (§4.2). A request whose signature fails verification is
  answered `STATUS_ACCESS_DENIED` on its message ID too, and the connection
  stays open (MS-SMB2 3.3.5.2.4): it is never dropped unanswered, which would
  leave the client waiting out its timeout. That refusal is signed only for a
  message ID inside the window and unused, which it consumes: the window is
  checked first (MS-SMB2 3.3.5.2.3), and a message ID outside it, or already
  used, closes the connection with nothing signed, since a second message
  signed under one message ID reuses AES-GMAC's nonce (MS-SMB2 3.1.4.1). A
  synchronous `CANCEL` carries the message ID of the request it ends, and an
  asynchronous one is matched by its async ID. Neither is checked against the
  window or consumes an ID (MS-SMB2 3.3.5.2.3), and its AES-GMAC nonce sets the
  cancel bit (3.1.4.1). It is never refused with a signed response, which would
  take the nonce of the target's own reply: one whose signature fails closes the
  connection with no response. One neither signed nor encrypted, naming a
  session that requires signing, is refused as any unsigned request is, under a
  zero signature. A malformed header takes its message ID first, as any other
  request's does, and is then `STATUS_INVALID_PARAMETER` (§16.5); a malformed
  `CANCEL`, which takes none, closes the connection with no response. A message
  that fails decryption, and a second `NEGOTIATE` on a connection, are not
  answered: the connection is closed (MS-SMB2 3.3.5.2.1.1, 3.3.5.4;
  RFC 20 §4.7's `Conn.Close`). An
  encrypted message's inner headers are checked at unwrap: a malformed one is
  `STATUS_INVALID_PARAMETER`, encrypted, and the connection stays open; one too
  short to be a header, misaligned, or, for an unrelated member, naming another
  session than the transform header closes it (MS-SMB2 3.3.5.2.1.1, 3.3.5.2.6;
  [RFC 20 §5.5](rfc-20-adapters.md#5.5%20Message%20transforms)). There is no
  per-share signing setting: SMB2 cannot
  tell a client that one share needs signing and another does not, so a
  per-share requirement could only refuse an unsigned client's every request on
  that share.
- A share's encryption flag ([§5.1](#5.1%20Share%20flags)) is enforced per
  share connection, not per session: a session that does not encrypt may
  connect to an encrypting share, and every request on that tree is then
  encrypted. A `CANCEL` is the exception: no encryption requirement applies to
  it, since an asynchronous one names no tree (MS-SMB2 2.2.1.1, 3.2.4.24) and
  3.3.5.16 verifies only the session. Only a client that cannot encrypt at all
  is refused at tree connect.

- **What asks for an anonymous or a guest session.** The adapter classifies an
  NTLM `AUTHENTICATE` before any `SignIn`:
  - **null**: the user name and `NtChallengeResponse` are empty, and
    `LmChallengeResponse` is empty or one zero byte (MS-NLMP 3.2.5.1.2);
  - **guest**: the user name is `guest`, ASCII case ignored, under any domain,
    and `NtChallengeResponse` is empty or is the NTLMv2 response of the empty
    password, computed with the user and domain as sent;
  - **anything else** goes to `SignIn`, `guest` with a password and another
    name with an empty response included: identity refuses the latter as LM or
    NTLMv1, so the attempt is logged and throttled there
    ([RFC 18 §3.1](rfc-18-identity.md#3.1%20The%20authentication%20interface)).
    The adapter refuses one case itself: an empty user name with any other
    response **MUST** fail `STATUS_LOGON_FAILURE`. `identity.ntlm` off refuses
    NTLM at `SignIn`; a null or guest session makes none, and is still set up.

> decision: no standard says what asks for a guest session: MS-NLMP knows only
> the anonymous one, and a server's guest there is a fallback for a failed
> logon, which RFC 18 §3.6 refuses. The name and an empty password are what a
> client sends when a user asks for guest access. The empty password's hash is
> public, so checking it gives the adapter no secret. Ceilings: an account
> called `guest` with an empty password is only ever a guest session, and Linux
> `mount -o guest` sends no user name, so it is a null session and reaches no
> guest share; `username=guest,password=` does. Revisit if a client that users
> rely on cannot ask for guest access this way.

- **A session without a key reaches only what admits it.** An anonymous (null)
  session and a guest one are both set up as anonymous
  ([RFC 18 §3.6](rfc-18-identity.md#3.6%20Anonymous%20and%20guest%20sessions)),
  hold no session key and cannot sign or encrypt, so they are exempt from the
  signing requirement (MS-SMB2 3.3.5.5.3). That exemption reaches only as far
  as this rule lets them:
  - a **null** session's `TREE_CONNECT` to any share but `IPC$` **MUST** be
    `STATUS_ACCESS_DENIED`, always;
  - a **guest** session's `TREE_CONNECT` **MUST** be `STATUS_ACCESS_DENIED`
    unless the share's policy enables guest access (§5.1), which is off by
    default, and the share does not encrypt: a share that requires encryption
    never admits a guest, whatever its guest flag;
  - on `IPC$` either reaches only §5.2's services.

  Either's setup, and one refused for an empty user name sent with a response,
  makes no `SignIn` call; the adapter reports it through `Keyless`, as it does
  one it refuses after `SignIn` accepted the user, and
  [RFC 18 §3.6](rfc-18-identity.md#3.6%20Anonymous%20and%20guest%20sessions)
  says what is recorded.

  A session setup whose credential fails is never made anonymous or guest; it
  fails. These rules gate `TREE_CONNECT`.
- **Re-authentication in place.** A `SESSION_SETUP` naming an existing
  `SessionId` without `SMB2_SESSION_FLAG_BINDING` re-authenticates that session
  ([RFC 18 §3.8](rfc-18-identity.md#3.8%20Re-authentication)): the adapter
  passes the session's current evidence in `SignInStep`. It **MUST** establish
  the session's own principal and kind (user, guest or null): a success keeps the
  session's trees, opens and keys and replaces the rest of its identity, groups
  and evidence, in one step, so every open's caller stays its opener. The adapter
  compares the principal the proof establishes with the session's: one that
  proves another principal, or changes between user, guest and null, **MUST** be
  answered `STATUS_ACCESS_DENIED` and is a failed one. Any failed
  re-authentication tears the session down as
  MS-SMB2 3.3.5.5.3 requires: its opens close, pending change notifications
  complete `STATUS_NOTIFY_CLEANUP`, its trees are removed, and the session
  ends through one `Disconnect`, as at `LOGOFF`.

> decision: a re-authentication renews a proof and never changes the principal.
> Every call through an open is refused to any principal but its opener
> ([RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)), so a session that became
> another principal could neither use nor close the handles it holds. MS-SMB2
> 3.3.5.5.3 keeps a valid session's security context on a re-authentication, and
> Samba refuses a changed primary SID (CVE-2026-120972). The rule is stricter than
> MS-SMB2 3.3.5.5.2 for an expired session, whose security context that section
> discards: the session's opens keep their opener either way. The cost: a client that
> switches user sets up a new session, and `smbtorture`'s older
> `smb2.session.reauth2` to `reauth5`, which expect the change to succeed, become
> known failures once the adapter applies this rule. Revisit for a client shown
> to need a user switch in place.
- **An expired session keeps its release commands.** On a session past its
  evidence's expiry, every command but `SESSION_SETUP` (re-authentication),
  `LOGOFF`, `CLOSE`, `CANCEL`, an unlocking `LOCK` and an oplock or lease break
  acknowledgement is refused `STATUS_NETWORK_SESSION_EXPIRED`, so a client can
  release what it holds while it renews its ticket.

> decision: a `CANCEL` whose refusal would be signed closes the connection
> instead of being answered. MS-SMB2 3.3.5.2.4 fails a bad signature with
> `STATUS_ACCESS_DENIED` and allows disconnecting. The response would be signed
> under the target's message ID, taking the nonce of the target's own reply,
> and since the window records no `CANCEL`, a second one would take it again.
> An expired session's `CANCEL` runs for the same reason and because it only
> releases, where MS-SMB2 3.3.5.2.9 lists `LOGOFF`, `CLOSE` and `LOCK`.
> The refusal of a `CANCEL` neither signed nor encrypted is not signed, so it
> takes no nonce and is
> answered as any unsigned request's is (3.3.5.2.4). It can carry the message ID
> of a request still pending, which is accepted because only a client that
> broke the signing rule receives it.
> A tree's encryption requirement, which 3.3.5.2.11 applies to other requests,
> is not applied to a `CANCEL`: an asynchronous one names no tree, and an
> unencrypted one discloses only identifiers, and the reply to the request
> it ends is still encrypted.
> Overturned by a client shown to need a response to a `CANCEL` it signed
> wrongly. The expired session's exemption is withdrawn if a `CANCEL` is shown
> to do more than release, and the encryption one if an unencrypted `CANCEL` is shown
> to disclose more than identifiers.

- **A request names a session it holds.** Every request but `NEGOTIATE`,
  `SESSION_SETUP`, `ECHO` and `CANCEL` names a session this connection set up
  (MS-SMB2 3.3.5.2.9): `SessionId` 0, or any other the connection does not
  hold, is `STATUS_USER_SESSION_DELETED`, so no command reaches a share before
  a sign-in. An `ECHO` is held to this rule when it is signed, or unencrypted
  with a `SessionId` other than 0 (3.3.5.17), and a `CANCEL` when it is signed
  (3.3.5.16), so a client with no signing key yet can still cancel, a pending
  `SESSION_SETUP` included (3.3.4.2). A `CANCEL` that passes is never answered
  itself: the request it ends is answered `STATUS_CANCELLED`, and one naming no
  outstanding request is dropped (3.3.5.16). Of the requests this rule holds
  to a session, a new session still in setup serves only `LOGOFF`, `CLOSE` and
  `LOCK` (3.3.5.2.9), and refuses any other `STATUS_USER_SESSION_DELETED`, the
  code §16.5's decision picks.
- **A session in setup is bounded.** A new session whose `SESSION_SETUP` was
  answered `STATUS_MORE_PROCESSING_REQUIRED` keeps its sign-in's state, an NTLM
  challenge or a Kerberos exchange, on the connection that set it up and
  nowhere else. A connection holds at most **64** sessions in setup: a first
  `SESSION_SETUP` that would start one more is answered
  `STATUS_INSUFFICIENT_RESOURCES`. So is one that would take what its client
  address's sessions hold, set up or not, past a quarter of the connection-state
  pool ([RFC 24 §4.5](rfc-24-resources.md#4.5%20Sessions%20and%20reply%20caches)),
  and a last leg whose user's groups would, which leaves no session.
  A session in setup whose next leg does not
  arrive within **60 s** of the last is removed, and so is every one on a
  connection that closes; a later leg naming it is
  `STATUS_USER_SESSION_DELETED`. A re-authentication's and a binding's
  unfinished sign-in are held and timed out the same way, and count for the
  address of the connection that carries them. They are outside the count of 64,
  at most one a session on each connection, and one abandoned and timed out
  leaves the established session as it was. A later leg of one that timed out has no exchange it can finish, so it is a
  failed re-authentication or binding, as any leg the mechanism refuses. Until the
  connection's first session is set up, a null or guest one included, the
  handshake deadline also bounds it
  ([RFC 20 §6.4](rfc-20-adapters.md#6.4%20Deadlines%20and%20limits)).

> decision: sessions in setup are capped per connection and timed out, since
> each holds sign-in state that a client can start and never finish. 64,
> because one connection carries the sessions of every user of a multi-user
> host (§2), whose sign-ins arrive together when its users log on; 60 s,
> because a leg waits on at most one round trip to the directory
> ([RFC 18 §3](rfc-18-identity.md#3.%20Authentication)). Raise the cap if a
> host is shown to sign in more users at once on one connection.
- **The NTLM MIC is identity's to check**
  ([RFC 18 §3.5](rfc-18-identity.md#3.5%20NTLMv2)), so the adapter keeps the
  `NEGOTIATE`, `CHALLENGE` and `AUTHENTICATE` bytes exactly as they crossed
  the wire and passes them in `SignInStep`.
- **SPNEGO's mechanism list is protected** by `mechListMIC`, computed over the
  list's DER encoding as the client sent it (RFC 4178 §5). When the mechanism
  chosen is not the first one offered, the first answer **MUST** ask for it
  (`request-mic`), and the sign-in **MUST** fail without one that verifies. It
  is required too, whatever the list's order, when a verified `AUTHENTICATE`
  marks a MIC in `MsvAvFlags` (MS-SPNG's product behaviour for 3.1.5.1). One
  that is present **MUST** verify, required or not, and the server answers with
  its own. When Kerberos needs one more leg for this, the session stays in
  setup until it verifies. An anonymous or guest sign-in has no key, so
  it needs none even when the first answer asked for one: the server sends none
  and ignores one it receives. Kerberos's two OIDs count as one mechanism. A refusal is
  `STATUS_LOGON_FAILURE`.
- **The server names its mechanisms first.** The security buffer of every
  `NEGOTIATE` response, the one to an SMB1 client included, holds SPNEGO's
  `NegTokenInit2` (MS-SPNG 2.2.1), which **MUST** name Kerberos, under both its
  OIDs and first, while the installation holds a key for a `cifs` service name,
  and only then; and NTLM always, since a null or guest session is set up
  through it even with `identity.ntlm` off. The adapter reads which through
  `ServerNames` for each `NEGOTIATE`, as it does the names below, since a keytab
  import, a join and a leave change it while the server runs; while that call
  fails it names NTLM alone.
- **The mechanism chosen** is the first of the client's list that the server
  has, Kerberos or NTLM. It has Kerberos while it holds a key for a `cifs`
  service name, as the list it names does, and reads that through `ServerNames`
  before its first answer, the only one that names a mechanism (RFC 4178
  §4.2.2). A client that offers Kerberos first to a server with no key gets NTLM
  if it offered it, wherever it sends its ticket; NTLM is then not the first
  offered and **MUST** prove the list as above. While `ServerNames` fails, the
  sign-in fails. Once Kerberos is chosen, no answer of `SignIn` is followed by
  another mechanism, `ErrUnavailable` included.
- **The `CHALLENGE` names the server.** Its AV pairs (MS-NLMP 2.2.2.1) are the
  names below, `MsvAvTimestamp`, without which a client sends no MIC
  (3.1.5.1.2), and `MsvAvEOL`:

  | AV pair | joined to an Active Directory domain | not joined |
  |---|---|---|
  | `MsvAvNbComputerName` | `identity.netbios_name` | `identity.netbios_name` |
  | `MsvAvNbDomainName` | the directory record's NetBIOS domain | `identity.netbios_name` |
  | `MsvAvDnsComputerName` | the host's DNS name | the host's DNS name |
  | `MsvAvDnsDomainName` | the directory record's realm, in lower case | the host's own domain, left out when it has none |

  The host's DNS name is the host name the operating system reports, without a
  trailing dot, joined or not: the computer account's `dNSHostName` is not read.
  The host's own domain is what follows that name's first dot, none when it has
  no dot. When the operating system reports no name, which Linux writes
  `(none)`, or one with an empty label, `MsvAvDnsComputerName` holds
  `identity.netbios_name` in lower case.

  `TargetName` is `MsvAvNbDomainName`'s value, flagged as a domain when joined
  and as a server when not (3.2.5.1.1). The adapter reads the names through
  `vfs.Service`'s `ServerNames`
  ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)) for each `CHALLENGE` and
  keeps none, since a settings change, a join and a leave change them while the
  server runs.

> decision: the server names its mechanisms rather than leave the buffer empty,
> which MS-SMB2 2.2.4 allows and which leaves the choice to the client. macOS's
> client then takes the server for one that has NTLM alone: it sends bare NTLMSSP
> messages, whose choice nothing protects, and never offers Kerberos (`lib/smb/ctx.c` in
> Apple's published SMB client). Kerberos is not named without a key, so no
> client asks a KDC for a ticket nothing here can check. The list is a hint: an attacker on
> the path can shorten it, which 3.1.1's preauthentication hash defeats and 2.1,
> 3.0 and 3.0.2 do not, as with the client's own list. Overturned if a client is
> found that signs in only when nothing is named.

> decision: a server with no key for Kerberos answers with NTLM rather than fail
> the sign-in. A domain's clients offer Kerberos first with its token, so without
> this a missing keytab would shut out every client whose NTLM the server can
> check, which RFC 18 leaves unaffected. A server with a key never turns to NTLM
> over a ticket, whatever `SignIn` says of it: which mechanism a client gets
> depends on the server's keys alone. The ceiling: while the directory cannot be
> asked, a client whose ticket needs it cannot sign in, though it has a password.
> Another: Samba's client refuses a null or guest sign-in whose first answer asked
> for a `mechListMIC`, since the last one brings none. Only a client that offers
> another mechanism before NTLM for such a sign-in meets it, and none is known to.
> Overturned if a server that lost its keytab must refuse NTLM to a client that
> offered Kerberos.

> decision: a bare NTLMSSP message is accepted, and a list of NTLM alone with no
> MIC flagged needs no `mechListMIC`, though RFC 4178 §5 read strictly asks for
> one of a server that prefers Kerberos. Both serve clients that send no more,
> the Linux client among them. The ceiling: an attacker on the path can strip
> SPNEGO and turn a client that offered Kerberos into an NTLM one, which 3.1.1's
> preauthentication hash defeats and 2.x, 3.0 and 3.0.2 do not. Withdraw it once no
> client the server supports, Linux and Windows both checked, sends NTLM so, or
> if NTLM is turned off by default.

> decision: a keyless session is exempt from signing rather than refused
> outright, and the exemption's ceiling is the shares that admit it: `IPC$` for
> both kinds, and for a guest only a share whose guest flag is set and that does
> not encrypt. A null session reaches `IPC$` alone because it is worth only a
> share list and name lookups, which carry no file data, and pre-sign-in tools
> that browse shares keep working. A guest reaches data only where an operator
> chose to publish it unsigned, as with `guest ok` on a Samba share; Windows
> Server and the common NAS products ship with guest access off, as this default
> is. An encrypting share is excluded because its promise is that no file data
> travels in clear ([§5.1](#5.1%20Share%20flags)), and a keyless session cannot
> keep it. The confinement is this RFC's, not RFC 18's, so no admission rule
> elsewhere can widen it. Refuse keyless sessions outright if §5.2's services
> are shown to leak what an unauthenticated caller must not see; withdraw the
> guest flag if guest shares are shown to be reached by sessions that meant to
> sign.

### 4.2 Multichannel only within one node

Multichannel lets one session use several TCP connections, say one per network
card. A client asks for the server's addresses
(`FSCTL_QUERY_NETWORK_INTERFACE_INFO`) and binds new connections to its session.

- A session's channels **MUST** all be on one gateway node.
- The address query lists only the addresses the answering node holds now, so
  a client never discovers another node's.
- A bind (`SESSION_SETUP` with `SMB2_SESSION_FLAG_BINDING`) **MUST** be
  refused when one of these holds, checked in this order (MS-SMB2 3.3.5.5). A
  refused bind leaves the session as it was, and the client keeps the channels
  it has:

  | The bind | Status |
  | --- | --- |
  | is on a connection of dialect 2.1, or to a server that offers no multichannel | `STATUS_REQUEST_NOT_ACCEPTED` |
  | names a session this node does not hold | `STATUS_USER_SESSION_DELETED` |
  | is on a dialect other than the session's | `STATUS_INVALID_PARAMETER` |
  | is not signed | `STATUS_INVALID_PARAMETER` |
  | is on a connection whose `ClientGuid` differs from the session's | `STATUS_USER_SESSION_DELETED` |
  | names a session in setup, or an expired one being re-authenticated | `STATUS_REQUEST_NOT_ACCEPTED` |
  | names an expired session | `STATUS_NETWORK_SESSION_EXPIRED` |
  | names a null or guest session | `STATUS_NOT_SUPPORTED` |
  | names a session this connection already carries | `STATUS_REQUEST_NOT_ACCEPTED` |
  | has a signature the session's signing key does not verify | `STATUS_ACCESS_DENIED` |
  | authenticates a principal other than the session's | `STATUS_NOT_SUPPORTED` |

> decision: refuse a `ClientGuid` other than the session's, which MS-SMB2
> 3.3.5.5 leaves optional. The client record is keyed by `ClientGuid` (§4.4), so
> one session bound under two of them would sit in two records, and a lease
> reconnect and an app instance are matched on the connection's. Revisit if a client is
> captured binding with a second `ClientGuid`.

> decision: no multichannel across nodes. A session's keys, credits, open table
> and replay state live on the node that set it up
> ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees));
> sharing them would make every request a lookup on another node. Channels to
> one node still give the bandwidth; what is lost is riding out that node's loss
> without a reconnect. Revisit if one node's network cards cap a single client
> below what a benchmark shows clients need.

### 4.3 Reconnect after a node is lost

- When a gateway node is lost, its sessions, tree connects and the volatile
  halves of FileIds go with it
  ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)).
- The client reaches a surviving node through a floating address or Witness,
  **(cluster)** ([RFC 15 §5.3](rfc-15-topology.md#5.3%20Client%20addressing)), sets up a new
  session, tree connects, and reconnects its durable and persistent opens
  ([§6.4](#6.4%20Durable%20and%20persistent%20handles)).
- **`PreviousSessionId` is honoured on the node that holds it.** A
  `SESSION_SETUP` naming a previous session that this node still holds **MUST**
  tear that session down before it completes, as MS-SMB2 3.3.5.5.3 requires,
  but only once this setup's `SignIn` has succeeded and bound to the same
  `PrincipalID` as the previous session's. A failed, anonymous or other-principal
  setup leaves the previous session untouched, and the field is then ignored,
  never answered differently, since session IDs are predictable. On teardown
  that session's volatile opens close, and so do its durable opens that no
  grant with handle caching covers; its other durable opens and its persistent
  opens are marked disconnected at their primaries, so the reconnects that
  follow find them free. Opens of other sessions under the
  same `ClientGuid` (§4.4) are untouched.
  This is the common case after a
  network blip, where the client comes back to the same node through the same
  floating address before the node has noticed the old connection is dead. A
  previous session this node does not hold — its node was lost — names nothing
  and is ignored.
- **A disconnect is per session, at its last channel.** Each open records the
  session that made it or last reconnected it, named by the gateway node,
  the node epoch the session was created under and the session ID together,
  since a session ID is unique only on its node and only within one process:
  a node that restarts takes a new node epoch, so a session it sets up after
  the restart never names a persistent open whose session died with the old
  process, though both carry the same session ID. Session IDs count from 1 in
  each process
  ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens),
  [RFC 15 §4.3](rfc-15-topology.md#4.3%20The%20route%20envelope)),
  and the adapter calls the service's `Disconnect` for a session
  ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)) only when the last of its
  channels ends (MS-SMB2 3.3.7.1): that session's volatile opens close, and so
  do its durable opens that no grant with handle caching covers, since MS-SMB2
  3.3.5.9.7 and 3.3.5.9.12 refuse their reconnect; its other durable opens and its
  persistent opens start their timeouts. Losing one channel of a
  multichannel session ends nothing while another channel lives, and one
  user's disconnect on a multi-session host starts no timeout on another
  user's opens. **(cluster)** When the gateway node holding a session is
  lost, no adapter is left to call `Disconnect`: the primary treats every open
  whose session belongs to a node whose node lease lapsed as disconnected at
  the lapse, and its `Timeout` starts then
  ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).
- Volatile opens are lost, as after any server failure.
- A lost gateway node loses no open state, so no grace period runs.
- A lost primary is a failover. Its persistent opens are stored and reconnect;
  its durable opens are gone, and their reconnects are refused
  ([§6.4](#6.4%20Durable%20and%20persistent%20handles)). The primary signals
  the loss by having the connections of every client whose record names the
  shard broken, so each client reconnects and reclaims its persistent opens
  ([RFC 14 §4.4](rfc-14-open-state.md#4.4%20Grace%20is%20per%20shard)); its
  durable opens in other shards survive that as a disconnect. New opens wait out
  the shard's grace
  ([RFC 14 §4.4](rfc-14-open-state.md#4.4%20Grace%20is%20per%20shard)), held
  pending until it ends ([§16.5](#16.5%20Errors)).

### 4.4 The client record is the machine

SMB names a client by its `ClientGuid`, and one Windows machine sends one
`ClientGuid` on every connection, including a multi-session desktop host that
carries many users' sessions at once.

- The client record of a machine **MUST** be keyed by `ClientGuid` alone
  and hold no principal: the adapter's `Connect` sets `ClientIsMachine`
  and `Recovery` reconnect
  ([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types))
  ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)): the first
  authenticated `SESSION_SETUP` naming a known `ClientGuid` finds that record
  whoever authenticates, and is never refused for its principal.
  A null session joins no client: it reaches only `IPC$` (§4.1), whose pipes are
  the adapter's, and opens no file. A re-authentication keeps a session's kind
  (§4.1), so a null session never joins one, and a guest session never leaves
  its own record.
- A guest session **MUST** join a record of its own, which no other session
  shares, at its setup: the adapter's `Connect` sets `Recovery` never and a
  `Name` made of the session's gateway node, node epoch and session ID, as for
  an all-zero `ClientGuid` (below), whatever `ClientGuid` the client sent
  ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)). A guest's `CREATE` works
  only on a share whose policy enables guest access, as `TREE_CONNECT` decides
  (§4.1, §5.1). The guest's `LOGOFF`, or the loss of its last connection, closes
  every open it holds and releases the record, through the `Disconnect` with
  `Last` that a machine's last session sends.
- A guest session is granted no lease, oplock, durable or persistent handle, and
  the adapter passes no app instance for it. The `CREATE` succeeds with
  `SMB2_OPLOCK_LEVEL_NONE`, no lease context and no durable context in the
  response.
- A connection whose `NEGOTIATE` carried an all-zero `ClientGuid` **MUST** be
  served, and none of its sessions joins a machine's record: they keep their
  identity, signing and share access. Each of its sessions that authenticates,
  as neither null nor guest, **MUST** join a record of its own, which no other
  session shares, so its opens have a client and its end closes them ([RFC 14
  §2.1](rfc-14-open-state.md#2.1%20Client)). Its `Name` is the session's gateway
  node, the node epoch it was created under and its session ID (§4.3), longer than a
  `ClientGuid`, so neither
  is taken for the other; `Connect` and the `Disconnect` with `Last` run for it
  as for a machine's record. Its opens are granted no lease, oplock, durable or
  persistent handle, since no later session names its record. The adapter passes
  no app instance for them: takeover spares only the matching open's own client
  (§6.4), so two sessions, or two machines sending zero, would otherwise close
  each other's opens.

  > decision: zero names no machine. One record for every zero would give
  > unrelated machines one grant budget and one caching fence, and refusing
  > `NEGOTIATE` would lock out a client that otherwise works, on a rule MS-SMB2
  > does not give. Revisit if a client that needs caching or durable handles is
  > captured sending zero.

  > decision: a record for each authenticated session, not opens with no client.
  > Open state keeps a new open under a client it knows, and closes a session's
  > opens only for a client that recovers by reconnecting or never
  > ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)). The cost is several writes
  > per such session: creating the record, listing the node, marking each shard it
  > opens a file in, unlisting the node and deleting the record. Revisit if those
  > writes show in a profile of session setup.
- Principals bind where SMB binds them: each session to the user who set it
  up, and each open to its opener
  ([RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)). A reconnect, a replay and
  every call through a FileId are checked against the open's principal, never
  the record's.
- **A break goes by its lease's opens, never by the record**
  ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)): to a session holding
  one of the lease's opens (MS-SMB2 3.3.4.7); if every one is disconnected and
  none is persistent, nowhere, and those opens close, since a reconnect after
  an undelivered break is refused (MS-SMB2 3.3.5.9.7, 3.3.5.9.12); if every one is
  disconnected and one is persistent, only to a session of that client signed
  in as one of the openers; and if there is none, nowhere, so the break times
  out (§6.3). The service names the
  session, found from the lease's opens through `Grants.Openers`
  ([RFC 14 §11.3](rfc-14-open-state.md#11.3%20Methods)), and the adapter sends on that session's connection and nowhere
  else. When every open is disconnected and one is persistent, the service
  names none: it asks the
  adapter on each node in `Reach.Sessions` in parallel, giving it the openers,
  and each picks a session of the client signed in now as an opener, or none,
  and answers whether it sent ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)). An acknowledgement is checked against the open's principal, not only
  the `ClientGuid`; one arriving on the connection the break was sent on is
  made as the session the break was sent to, since the sessions of one
  machine's users share that connection and MS-SMB2 does not say which of them
  carries the acknowledgement.
- **A lease is joined only by an opener**
  ([RFC 14 §2.4](rfc-14-open-state.md#2.4%20CachingGrant)): a `CREATE`
  presenting the key of an existing lease of the file joins it only for a
  principal already one of the lease's openers, or one on a connection that
  carries an opener's session, which the adapter passes as
  `OpenRequest.Conn`. Any other caller's `CREATE` succeeds with
  `SMB2_OPLOCK_LEVEL_NONE` and no lease: a server may grant less caching than
  asked, so the open works and only its caching is withheld. A user who sends
  alice-pc's `ClientGuid` and alice's lease key and signs in as herself opens
  the file uncached and never sees a break of alice's, nor answers one, and a
  change of hers to the file that conflicts with the lease
  ([RFC 14 §5.2](rfc-14-open-state.md#5.2%20A%20recall%2C%20and%20why%20nothing%20is%20merged)) breaks alice's lease.

  > decision: a join refused by the connection test withholds the lease, not
  > the open. The test rests on a machine's users sharing one connection, which
  > no capture has checked yet; multichannel, or a redirector that opens a
  > connection per user, would fail it for a legitimate user, and withholding
  > only caching makes that case slower rather than broken. Revisit once a
  > capture of a multi-session host settles the connection model.
- What RFC 14 keeps per client is therefore per machine: the grant budget, and
  the caching fence after a missed break (§6.3).

  > decision: a stranger who sends a machine's `ClientGuid` joins its record, so
  > shares its grant budget and its 90 s caching fence: by holding grants, or by
  > missing a break of its own, it can deny that machine caching. It cannot read
  > the machine's breaks, which go by open, nor answer them, nor join a lease
  > to become an opener, since a join needs an opener's principal or an
  > opener's connection. It becomes an opener only of a key no grant names,
  > by opening under it first, which keeps the machine uncached under that key
  > ([RFC 14 §2.4](rfc-14-open-state.md#2.4%20CachingGrant)). Nor can it change a file without breaking the machine's
  > lease on it, since a lease is a caller's own only when the caller's
  > principal is one of its openers', and a refused join records no key. Keying the record by principal would refuse every
  > user but the first on a shared host (below). The connection test trusts
  > every user signed in on one machine's connection as that machine's users
  > already trust each other's cache. Revisit if a `ClientGuid` shared this way
  > is seen in the wild, or if a capture of a multi-session host shows an
  > acknowledgement on a connection other than the break's.
- **A logoff closes only its own session's opens** (MS-SMB2 3.3.5.6), and
  releases nothing else of the record: another user's disconnected durable or
  persistent opens on the same machine keep running their timeouts. The record
  itself goes only when it holds no open and no durable open's timeout is still
  running ([RFC 14 §4.1](rfc-14-open-state.md#4.1%20A%20client%20lease)).
  Otherwise, on a multi-session host after a network drop, one user signing out
  before another reconnects would close the second user's profile container.

> decision: one record per machine, with principals per session and open,
> because that is the identity SMB carries. A record per (`ClientGuid`,
> principal) would let a second user's negotiate split one machine's
> connections across two records, and a principal on the record would refuse
> every user but the first on a shared host. The cost: a missed break fences
> caching for every user of that machine for 90 s, and the grant budget is
> shared by them. Revisit if multi-session hosts are seen held at the budget.

## 5. Shares and IPC$

A tree connect attaches a session to one share, such as `\\dittofs\profiles`;
its reply tells the client whether requests must be encrypted and whether the
share is continuously available (CA: handles survive a server's
loss). `IPC$` is not a share but the adapter's RPC endpoint, reaching no file,
through which Windows calls management services — listing shares, turning a security identifier into a name — as
remote procedure calls (DCE/RPC) over named pipes. Admission is
[RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)'s.

### 5.1 Share flags

`TREE_CONNECT` is `Root` with the share's name ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)),
then `StatFS` on its handle for the share's ID, the digest its 128-bit file ids
begin with (§9.1), its fold rule (§12.2) and its name rule (§12.3), which
`ShareInfo` does not carry;
a tree connect to `IPC$` makes no service call. A name no share has, `Root`'s
`ErrNotFound`, is answered `STATUS_BAD_NETWORK_NAME` (MS-SMB2 3.3.5.7).
Its response carries the share's `ExportPolicy.SMB`:

- **Encrypt.** The share is marked as encrypting data
  (`SMB2_SHAREFLAG_ENCRYPT_DATA`). A session that does not itself encrypt
  **MAY** connect to it. The tree connect reply that carries the flag **MUST**
  go unencrypted unless the session encrypts, since the client learns from that
  reply that it must encrypt; every later request on the tree but a `CANCEL`
  ([§4.1](#4.1%20Signing%20in)) **MUST** be encrypted, and an unencrypted one is
  `STATUS_ACCESS_DENIED`. Only a client that cannot encrypt at all (a 2.1
  client, a 3.0 or 3.0.2 client that does not advertise encryption
  (`SMB2_GLOBAL_CAP_ENCRYPTION`), or a 3.1.1 client that shares no cipher with
  the server, [§3.2](#3.2%20Algorithms%2C%20and%20what%20is%20not%20offered))
  is refused at tree connect, with `STATUS_ACCESS_DENIED`.

  > decision: encryption is enforced per tree, not per session, as Windows
  > servers do (MS-SMB2 3.3.5.7). Refusing an unencrypted session at tree
  > connect would refuse every client that signs in without session encryption
  > and expects the share flag to switch it on, which is how Windows clients
  > reach an encrypting share. The server sends nothing in clear but the tree
  > connect reply and refusals that carry no file data, such as of a request that
  > is malformed, unsigned or whose signature is wrong
  > ([§4.1](#4.1%20Signing%20in)), of a plain request in one chain with the tree
  > connect, and of one whose session has ended. A client's plain `CANCEL` is
  > taken. Revisit if a deployment must refuse any session that does not encrypt
  > from its first message; that is a session-level setting, not this share flag.
- **Guest.** A guest session may connect to the share (§4.1); off by
  default, and of no effect on a share that encrypts. Nothing on the wire.
- **Continuously available.** The share is marked continuously available and
  clustered (`SMB2_SHARE_CAP_CONTINUOUS_AVAILABILITY`,
  `SMB2_SHARE_CAP_CLUSTER`, 3.0 and later); persistent handles are granted
  ([§6.4](#6.4%20Durable%20and%20persistent%20handles)); Witness is served
  **(cluster)** ([RFC 15 §5.3](rfc-15-topology.md#5.3%20Client%20addressing)).
- **Hidden.** Nothing on the wire; the share is omitted from enumeration
  ([§5.2](#5.2%20IPC%24%20and%20the%20RPC%20services)).
- **Access-based enumeration.** The share answers `TREE_CONNECT` with
  `SMB2_SHAREFLAG_ACCESS_BASED_DIRECTORY_ENUM`, and every `QUERY_DIRECTORY` on
  it returns only the entries
  [RFC 19 §3.7](rfc-19-authorization.md#3.7%20Listings%20hide%20what%20the%20caller%20cannot%20read)
  lets through. The filter is the service's listing, never the adapter's.
- The caller's maximal access (`MaximalAccess`) is the `ShareInfo.MaximalAccess`
  that `Root` answers ([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)).

A session holds at most 1,024 trees, `IPC$` included; the next `TREE_CONNECT`
is `STATUS_INSUFFICIENT_RESOURCES`
([RFC 24 §5.1](rfc-24-resources.md#5.1%20No%20queue%20is%20unbounded)), and so is
one that the node's connection-state pool cannot charge, or that would take the
address the session was set up from past its quarter of the pool
([RFC 24 §4.5](rfc-24-resources.md#4.5%20Sessions%20and%20reply%20caches)).

The flags every share reports whatever its policy are listed in
[Appendix C](#Appendix%20C%20%E2%80%94%20flags%20every%20share%20reports).

### 5.2 IPC$ and the RPC services

`IPC$` is the adapter's own, reaches no file, and serves named pipes for exactly
three services:

| Service | Calls | Answered from |
| --- | --- | --- |
| server service (srvsvc) | `NetShareEnumAll`, `NetShareGetInfo` (levels 0, 1, 2, 501, 1005), `NetSrvGetInfo` | `ListShares`, filtered as [RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees) says, and for `NetShareGetInfo` by the name asked; `NetSrvGetInfo` the installation's name |
| workstation service (wkssvc) | `NetWkstaGetInfo` (100, 101) | the installation's name |
| local security authority (lsarpc) | `OpenPolicy`, `OpenPolicy2`, `OpenPolicy3`, `LookupSids`, `LookupSids2`, `LookupNames3`, `Close` | RFC 18's principals, spelled as [RFC 18 §4.6](rfc-18-identity.md#4.6%20Names) says: the security tab cannot show names without it |

Every other call is answered `DCERPC_FAULT_OP_RNG_ERROR`. Witness, **(cluster)**,
is served over RPC on TCP, not on `IPC$` ([§14](#14.%20Witness)).

> decision: `LookupSids3` and `LookupNames4` are not served. MS-LSAT requires a
> server that is not a domain controller to refuse both, and its clients send
> them over TCP. Serve them if this server ever answers as a domain controller.

**A pipe answers a null or guest session in parts.** The reply to its transceive,
its `READ` or its peek is at most a small-class buffer
([RFC 24 §3.1](rfc-24-resources.md#3.1%20Buffer%20classes)), as any parked `READ`'s
is (§3.3), however much its client takes. A transceive or a peek answers what fits
with `STATUS_BUFFER_OVERFLOW`, and the rest stays in the pipe for the next `READ`.

**What a client holds on `IPC$` is bounded.** A connection holds at most 1,024
open pipes. A request is assembled up to 256 KiB, a pipe holds at most 1 MiB of
a reply not yet read, and all the pipes of a connection at most 2 MiB of
requests and replies together, of which the pipes of all its null and guest
sessions hold at most 128 KiB. A pipe counts on the connection that opened it.
Every byte a pipe holds is
charged to the connection-state pool, and counts in its client address's quarter
of it ([RFC 24 §4.5](rfc-24-resources.md#4.5%20Sessions%20and%20reply%20caches)). A
reply is measured and charged before it is encoded, so one with no room is never
built. An open pipe is itself charged a fixed 1 KiB in the same way, from its
`CREATE` until it closes, apart from the bounds on bytes above. Past a
bound the answer is `STATUS_INSUFFICIENT_RESOURCES`, except that
`NetShareEnumAll` returns the shares that fit with `ERROR_MORE_DATA`.

**Null and guest sessions run one write at a time.** On one connection, a `WRITE`
or transceive on a pipe of a null or guest session waits, until its own deadline,
for the one that runs on another of their pipes. So what their calls run at once
does not grow with the pipes they open. One that waits, for its own pipe too, is a
request still running: after 1 s it goes pending, and its interim grants its
credits (§3.3). At its deadline it is answered `STATUS_INSUFFICIENT_RESOURCES`,
with none of its bytes taken. A signed-in session's waits for its own pipe alone.

**One write lists the shares once.** The `NetShareEnumAll` calls that one `WRITE`
or transceive completes are answered from one `ListShares`, a refusal of it
included. The next one asks again, so a share or a policy that changed shows
then, and nothing keeps the list in between. The list is charged to no pool: it is
as long as the installation's shares, and a pipe has one at most, while its write
runs.

> decision: the figures cover what clients send. smbtorture's ceiling test
> opens 514 pipes, and 2 MiB holds one full request and reply with room over.
> Null and guest sessions have a share of their own because they hold no
> credentials. New connections are charged to the same pool, 512 MiB on an 8 GiB
> node, and one address holds at most 1,024 connections: at 2 MiB each their
> pipes could fill it, and at 128 KiB they take a quarter of it. A signed-in
> client's stop at its address's quarter too, and so do the pipes themselves,
> whoever opened them. Raise a figure when a supported client is refused by it.

**What one session's lookups ask is bounded.** A lookup of a SID or a name that
finds no principal counts against its session, whether `lsarpc` or a security
descriptor (§11) asks it: 1,024 at once, and a hundred a minute after. One that
finds a principal counts only while it runs. A lookup past that is refused,
never answered as one no principal is behind, which a client would keep: an
`lsarpc` call answers `STATUS_INTERNAL_ERROR` for the whole call, as it does
when the store or the directory cannot answer, and a request that carries a
descriptor `STATUS_INSUFFICIENT_RESOURCES`. Other sessions, and signing in, are not affected.

> decision: a lookup that finds nobody may be a question to the installation's
> directory each time. 1,024 hold the most names one call takes, 1,000, and eight
> of the longest access lists. A hundred a minute is what
> [RFC 18 §7.3](rfc-18-identity.md#7.3%20Bounds) gives one client address's claims.
> The adapter is not told which lookups asked the directory, so all that find
> nobody count, one that failed among them. Raise it when a supported client is
> refused in ordinary use, and count only those the directory was asked once the
> service says which they are.

> ponytail: three services, the subset Explorer, `net view` and the security tab
> call. Any other management tool that needs a fourth fails. Add a service when
> a supported client workflow fails without it, never for completeness.

## 6. Opens and leases

`CREATE` opens (or creates) a file. It names the access wanted, what other
opens may do meanwhile (share access, [RFC 14](rfc-14-open-state.md#6.%20A%20deny%20mode%20is%20checked%20at%20open)'s deny
mode), and optionally a lease to cache under and a durable handle that outlives
a lost connection. All of it lives at the file's primary as RFC 14 records. The
server chooses which caching to grant, how a client waits while another gives
up its cache, and how a reconnect finds its open.

### 6.1 Opening a file

- `CREATE` is one `Open` ([RFC 17 §4.1](rfc-17-vfs.md#4.1%20The%20operation%20set%20is%20the%20union%2C%20not%20the%20intersection)):
  disposition, desired access, share access as the deny mode, a wanted lease and
  a durability, in one atomic step.
- Each create option and create context (a tagged extra in the request: a lease
  request, a durability request, a snapshot time) maps to one service concept, is
  accepted as a hint, is ignored or is refused, as [Appendix D](#Appendix%20D%20%E2%80%94%20create%20options%20and%20contexts)
  lists. Three are worth knowing: opening by numeric id is refused, because
  nothing indexes files by id ([RFC 7 §6.5](rfc-7-namespace-metadata.md#6.5%20A%20protocol%27s%20numeric%20file%20id%20is%20a%20stored%20number%2C%20never%20reused)); a create carrying an app instance id closes an
  earlier open with the same id, from another client and only for a caller
  that may read the file ([§6.4](#6.4%20Durable%20and%20persistent%20handles));
  virtual-disk sharing is refused.
- **The type options are judged by the service.** `FILE_DIRECTORY_FILE` and
  `FILE_NON_DIRECTORY_FILE` set `OpenRequest.DirectoryOnly` and
  `NonDirectory` ([RFC 17 §5.3](rfc-17-vfs.md#5.3%20Open%20and%20close)), and
  the first makes a create's kind a directory. So a file of the wrong type is
  `STATUS_NOT_A_DIRECTORY` or `STATUS_FILE_IS_A_DIRECTORY` before its access
  and share modes are judged (MS-FSA 2.1.5.1), and `FILE_CREATE` over any
  existing name but a symlink's (below) is `STATUS_OBJECT_NAME_COLLISION`. A
  named stream of a directory opens with `FILE_NON_DIRECTORY_FILE`, as MS-FSA
  has it. From the request alone, `STATUS_INVALID_PARAMETER` is the answer to:
  - both options together;
  - `FILE_DIRECTORY_FILE` with a disposition other than `FILE_CREATE`,
    `FILE_OPEN` or `FILE_OPEN_IF`;
  - `FILE_DIRECTORY_FILE` with an option outside MS-FSA 2.1.5.1's
    `ValidDirectoryCreateOptions`: `FILE_WRITE_THROUGH`,
    `FILE_SYNCHRONOUS_IO_ALERT`, `FILE_SYNCHRONOUS_IO_NONALERT`,
    `FILE_COMPLETE_IF_OPLOCKED`, `FILE_OPEN_REMOTE_INSTANCE`,
    `FILE_DELETE_ON_CLOSE`, `FILE_OPEN_BY_FILE_ID`,
    `FILE_OPEN_FOR_BACKUP_INTENT`, `FILE_NO_COMPRESSION`,
    `FILE_OPEN_REQUIRING_OPLOCK`, `FILE_OPEN_REPARSE_POINT` and
    `FILE_OPEN_FOR_FREE_SPACE_QUERY`. An option Appendix D answers
    `STATUS_NOT_SUPPORTED` keeps that status.

  > decision: the list is MS-FSA's, not the four options MS-SMB2 2.2.13 calls
  > valid beside `FILE_DIRECTORY_FILE`. MS-SMB2 3.3.5.9 has the server clear some
  > of the others rather than refuse them, and 2.2.13 itself says
  > `FILE_NO_COMPRESSION` is ignored there, so its four are not what a server
  > refuses by. The cost: `FILE_OPEN_REMOTE_INSTANCE` and
  > `FILE_OPEN_REQUIRING_OPLOCK`, which neither page clears, are accepted.
  > Refuse them if a Windows server is shown to.

  An overwrite or a supersede of a directory with neither option is
  `STATUS_FILE_IS_A_DIRECTORY`, the service's `ErrIsDir`.

  > decision: MS-FSA 2.1.5.1.2 answers it `STATUS_OBJECT_NAME_COLLISION`, and
  > `STATUS_ACCESS_DENIED` on the share's root. The status that names the cause
  > is kept, as the adapter would otherwise answer one `ErrIsDir` two ways.
  > Overturned by a client shown to depend on the collision.

  MS-SMB2 3.3.5.9 clears `FILE_COMPLETE_IF_OPLOCKED`, both
  `FILE_SYNCHRONOUS_IO` options and `FILE_OPEN_FOR_FREE_SPACE_QUERY` before the
  open, so MS-FSA 2.1.5.1's refusals of those, such as one without
  `SYNCHRONIZE`, never arise. `FILE_DELETE_ON_CLOSE` without `DELETE` is the
  service's `ErrInvalid`, `STATUS_INVALID_PARAMETER`.
- **A symlink stops a `CREATE` that does not ask for it.** Without
  `FILE_OPEN_REPARSE_POINT` the adapter sets `OpenRequest.RefuseSymlink`, and a
  path whose last component is a symlink is `STATUS_STOPPED_ON_SYMLINK`
  (§12.4), whatever the type options, the stream named and the disposition,
  `FILE_CREATE` included: MS-SMB2 3.3.5.9 judges the path before it carries out
  the open.
- **An access is asked, and append is not asked unbuffered.** With
  `FILE_NO_INTERMEDIATE_BUFFERING`, `FILE_APPEND_DATA` is cleared from
  `DesiredAccess` (MS-SMB2 3.3.5.9). A `DesiredAccess` that is 0, as sent or once
  that bit is cleared, is `STATUS_ACCESS_DENIED` with no service call
  (MS-SMB2 3.3.5.9, MS-FSA 2.1.5.1). The bit cleared is the request's own,
  before generic rights are mapped (below): a `GENERIC_WRITE` or
  `MAXIMUM_ALLOWED` beside the option still grants append.

  > decision: MS-FSA 2.1.5.1 refuses the option beside `FILE_APPEND_DATA`, which
  > MS-SMB2 clears so that the refusal is never met. This server does not refuse
  > a mapped append either: a client asking `GENERIC_WRITE` unbuffered is an
  > ordinary one, and the bytes it appends are written as any others. Overturned
  > by a Windows server shown to refuse it or to withhold append.
- The FileId's persistent half **MUST** be derived from the RFC 14 open's
  `OpenID`, which every open by a call stating `SMBCaps` gets, as it holds `WantOpenID`, unique across the installation
  ([RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)), and name the open's shard, so any node finds the open from it and routes a
  reconnect to its primary without the path (§6.4).
- Its volatile half names the entry in the gateway node's table, is never all
  ones, is never reissued in its session and is invalid on any other node.
  Outside a reconnect, which §6.4 answers, a request whose persistent half is
  not the one that entry's open was given is `STATUS_FILE_CLOSED`, as is one
  whose volatile half names no entry.
- **Generic rights are mapped before the open.** `GENERIC_READ`,
  `GENERIC_WRITE`, `GENERIC_EXECUTE` and `GENERIC_ALL` in `DesiredAccess`
  (MS-SMB2 2.2.13.1) **MUST** be mapped through the file generic mapping to
  `FILE_GENERIC_READ`, `FILE_GENERIC_WRITE`, `FILE_GENERIC_EXECUTE` and
  `FILE_ALL_ACCESS` (MS-FSA 2.1.5.1.2) by the `CREATE` handler before `Open`,
  never by the codec, and so are the same
  bits in every access mask of a descriptor a client sets (§11), before the
  call. Directories use the same bits. This RFC is the one owner of the mapping:
  the core receives entry rights only, and refuses a generic bit that reaches it
  ([RFC 19 §2.4](rfc-19-authorization.md#2.4%20Rights)). Unmapped, no stored entry and no mode bit grants them, and a Linux
  client, which sends `GENERIC_READ` and `GENERIC_WRITE` on its opens, is
  refused every open.
- **The mapped sets' minor rights follow the mode's bits.** The mapped sets
  also ask for `SYNCHRONIZE`, `READ_CONTROL`, `FILE_READ_EA`,
  `FILE_WRITE_EA`, `FILE_READ_ATTRIBUTES` and `FILE_WRITE_ATTRIBUTES`. On a
  mode-governed file they are granted by the ACL the mode implies
  ([RFC 19 §4.1](rfc-19-authorization.md#4.1%20The%20ACL%20a%20mode%20implies)),
  which owns the rule; on the wire it means `SYNCHRONIZE`, `READ_CONTROL`,
  `FILE_READ_EA` and `FILE_READ_ATTRIBUTES` go with any mode bit the caller
  holds, read, write or execute, and `FILE_WRITE_EA` and
  `FILE_WRITE_ATTRIBUTES` with write. A request is granted or refused for every
  right it asks, as MS-DTYP's access check decides, so a `GENERIC_WRITE` open
  by a group member holding write only is granted `READ_CONTROL` and
  `FILE_WRITE_ATTRIBUTES` rather than refused for them. Without this, a group
  member's `mount.cifs` open of a 0664 file is refused, and so is a
  write-only open of a 0620 file.
- **Times and DOS attributes set through an open follow its grant.** A
  `SET_INFO` of `FileBasicInformation` times through an open whose grant holds
  `FILE_WRITE_ATTRIBUTES` — granted by a mode bit included — stores the times
  the client gives, as a Windows server does: `FILE_BASIC_INFORMATION` has no
  "server time" value, so a rule that let a non-owner set only the current
  time could not be expressed over SMB, and every Explorer or `robocopy` copy
  onto a team share would fail to set its times. The DOS attributes of the same
  set follow the same grant (MS-SMB2 3.3.5.21.1), so a non-owner sets them too:
  the Linux client deletes a file that is still open by setting
  `FILE_ATTRIBUTE_HIDDEN`, renaming it to `.__smb<n>` and setting delete on
  close, and a refused attribute would fail a group member's `unlink`. The
  mode, the owner and the group keep their own rules, and the owner rule binds
  NFS `SETATTR` of times unchanged
  ([RFC 7 §7.7](rfc-7-namespace-metadata.md#7.7%20What%20a%20caller%20may%20be%20asked%20for%2C%20and%20what%20removing%20a%20name%20needs)).
- **`DELETE` at open consults the parent.** SMB deletes and renames by
  opening with `DELETE`, and a file's own mode grants no delete. An open
  asking for `DELETE` **MUST** be granted it when the file's own ACL or mode
  grants it or when the directory the open resolved through grants the caller
  "delete a child" (`FILE_DELETE_CHILD`, or on a mode-governed directory
  write and execute, with the sticky rule), and `FILE_READ_ATTRIBUTES` when
  the file grants it or that directory grants listing (MS-FSA 2.1.5.1.2.1). The
  adapter passes the directory the path resolved through, and the name, in
  the `OpenRequest`
  ([RFC 17 §4.6](rfc-17-vfs.md#4.6%20One%20chokepoint)), and the chokepoint
  decides
  ([RFC 7 §7.7](rfc-7-namespace-metadata.md#7.7%20What%20a%20caller%20may%20be%20asked%20for%2C%20and%20what%20removing%20a%20name%20needs)).
  A `MAXIMUM_ALLOWED` open and the `MxAc` answer are resolved by the service
  with every right as `Files.Granted`'s `want`, not the client's
  `DesiredAccess`, so they keep the `DELETE` the parent grants (§11).
  Without it, in a 0775 directory a group member can delete over NFS a file
  she cannot delete or rename from Explorer.
- **Execute reads.** A `READ` goes through an open whose grant holds
  `FILE_READ_DATA` or `FILE_EXECUTE`, and so does the source of a server-side
  copy. Through one that holds neither it is `STATUS_ACCESS_DENIED`.

  > decision: MS-SMB2 3.3.5.12 names `FILE_READ_DATA` alone, but a Windows
  > server takes execute for it, and smbtorture's `smb2.read.access` and
  > `smb2.ioctl.copy_chunk_bad_access` hold a server to that. A client that runs
  > a program from a share may open it with execute alone. Overturned if a
  > Windows server is found to refuse it.

### 6.2 Oplocks are leases

An oplock (opportunistic lock) is SMB's older caching promise, held by one open;
a lease is the newer one, held under a key the client chooses so several of its
opens share it. Both let a client cache reads, buffer writes or keep a closed
file open locally, until the server takes the promise back.

- Every oplock is an RFC 14 caching grant, as a lease is, and so is the same
  kind of grant as an NFS delegation: Level II is read, exclusive is read and
  write, batch is read, write and handle.
- An oplock's grant is keyed by its open, so two opens by one client break each
  other as oplocks always have: `SMBCaps`, which every `CREATE` states, holds `GrantBelongsToOpen`,
  which makes a grant asked with no lease key the open's own
  ([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)); a lease's grant is keyed by its lease key, so
  they do not.
- The lease key, parent lease key and lease epoch are carried on the grant
  (`Key`, `Parent` and `Epoch`,
  [RFC 14 §2.4](rfc-14-open-state.md#2.4%20CachingGrant)). One grant covers
  every open of a file by one client under one key; for one of the key's
  openers, a key already naming a grant on another file is refused with
  `STATUS_INVALID_PARAMETER`, and anyone else's open under it is granted
  uncached ([RFC 14 §2.4](rfc-14-open-state.md#2.4%20CachingGrant)). The
  v2 create context's epoch travels as `OpenRequest.Epoch`, which a new lease
  starts from; the grant's `V2` fixes the version at creation, and a v2
  lease's `Epoch` rises with every change of its caching sent to the client,
  the new value sent with the change.
- A lease or oplock acknowledgement with no break in flight — a duplicate, or
  one after the break timed out — is `ErrState` (`NoRecall`) from the service,
  answered `STATUS_UNSUCCESSFUL` for a lease (MS-SMB2 3.3.5.22.2) and
  `STATUS_INVALID_DEVICE_STATE` for an oplock (3.3.5.22.1); one acknowledging
  a level the break did not ask is `ErrInvalid`,
  `STATUS_REQUEST_NOT_ACCEPTED` for a lease and
  `STATUS_INVALID_OPLOCK_PROTOCOL` for an oplock.
- Directory leases are not offered: `SMB2_GLOBAL_CAP_DIRECTORY_LEASING` is
  clear, and a lease request on a directory is granted none.

> decision: no directory leases, for the same reason NFS has no directory
> delegations ([RFC 21 §5.3](rfc-21-nfs.md#5.3%20Delegations)): every create in
> the directory would break one. The cost is a round trip each time Explorer
> re-lists a folder. Revisit when a measured browse of a large share shows
> listing round trips (`QUERY_DIRECTORY`) dominating, together with RFC 14's
> open question 4.

### 6.3 Breaks

When another client's request conflicts with a lease, the server takes the
lease back (a break): the holder flushes what it buffered and acknowledges,
while the request waits. The service reports the conflict as `ErrDelay`
([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)); NFS clients retry on that, SMB
clients do not, so the adapter finishes the request itself:

1. answers an interim `STATUS_PENDING` with an async ID, and frees the worker;
2. lets the primary send the holder a break (`LEASE_BREAK_NOTIFICATION`, or
   `OPLOCK_BREAK`) through its callbacks, on a session §4.4 picks, requiring an acknowledgement
   (`ACK_REQUIRED`) when write or handle caching is broken;
3. re-runs the request when the holder acknowledges or its break reaches the
   deadline ([RFC 14 §5.3](rfc-14-open-state.md#5.3%20A%20recall%20MUST%20end%20within%20a%20bounded%20time)),
   and completes the async response with the result. A `CANCEL` ends the hold
   instead, answered `STATUS_CANCELLED`; one that arrives while a re-run is in
   the service lets that re-run finish, and ends the hold only if the re-run
   is held again.

The hold and the re-run are the pipeline mechanism of
[RFC 20 §4.6](rfc-20-adapters.md#4.6%20Held%20requests), not handler code.

![A lease break on a timeline: at 0 s the second desktop's CREATE reaches P2, which answers an interim STATUS_PENDING with an async ID and frees its worker; S1 sends alice-pc a break with ACK_REQUIRED; P2 re-runs the CREATE on a backoff of 10 ms doubling to 1 s; when alice-pc acknowledges, the re-run meets alice-pc's deny mode and the async response is STATUS_SHARING_VIOLATION; without an acknowledgement, at the 35 s break deadline the lease is set to none, the opens stay, the machine is fenced from caching for 90 s, and the request is re-run; the held CREATE's own deadline is recall_timeout, 60 s by default](img/rfc22-lease-break.svg)

- A break from read to none needs no acknowledgement.
- **Handle caching is broken before a sharing violation.** A `CREATE` that
  would fail on the deny mode of another client's open, where that open is
  covered by a grant with handle caching, **MUST NOT** fail at once: the
  holder's handle caching is broken first, and the deny modes are checked
  again once the break ends (MS-FSA 2.1.5.1.2). A handle-cached open may be
  one its application has already closed and the client is only keeping; the
  break makes the client close it, and the create then succeeds. Only an open
  still in use after the break refuses the create.
- **The same holds for a request from another protocol.** An NFS `OPEN`, or an
  anonymous or delegation-stateid read or write, that would be refused only by
  the deny mode of a handle-cached SMB open waits for the handle-caching break
  in the same way, as NFS's retry
  ([RFC 21 §5.3](rfc-21-nfs.md#5.3%20Delegations)); a share-mode refusal of
  any request is decided only after the handle caching covering the
  conflicting open is broken
  ([RFC 14 §6](rfc-14-open-state.md#6.%20A%20deny%20mode%20is%20checked%20at%20open)).
- A lock request from another client recalls, to none, a grant with read or
  write caching on the file before the lock is decided (MS-FSA 2.1.5.7;
  [RFC 14 §7](rfc-14-open-state.md#7.%20Conflicts%20across%20protocols)), as
  an NFS lock does ([RFC 21 §5.3](rfc-21-nfs.md#5.3%20Delegations)). An SMB
  lock request that may wait is left waiting meanwhile (`ErrBlocked`, §7); one
  asked to fail at once is held pending until the recall ends (`ErrDelay`),
  never refused for it
  ([RFC 14 §2.10](rfc-14-open-state.md#2.10%20Lock%20waiters)).
- **The break deadline is 35 s**, the value Windows servers use (MS-SMB2
  leaves it to the implementation), and is RFC 14's recall
  deadline for SMB grants
  ([RFC 14 §5.3](rfc-14-open-state.md#5.3%20A%20recall%20MUST%20end%20within%20a%20bounded%20time)).
- **A request held pending outlives the break.** Every request the adapter
  holds pending for `ErrDelay` on a break, recall or clone, such as a
  `CREATE` waiting on a break, is held until `recall_timeout` from its
  arrival ([RFC 13](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings);
  60 s by default), its hold's bound; each re-run runs under its own 30 s
  attempt deadline inside that bound
  ([RFC 20 §4.6](rfc-20-adapters.md#4.6%20Held%20requests)). The setting must
  exceed the break deadline, so a
  waiting `CREATE` always sees the break end and is re-run, rather than failing
  while the holder still has time to answer.
- **A request refused for grace outlives grace.** A `CREATE` or lock refused
  `ErrGrace` is held pending until the shard's grace ends plus the 35 s break
  deadline, measured from its arrival
  ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks),
  [RFC 14 §4.2](rfc-14-open-state.md#4.2%20Grace%20makes%20volatile%20state%20safe)),
  and re-run when grace ends. A failover's or restart's grace lasts one lease
  period, 90 s, and ends earlier only when every client has finished
  reclaiming, so
  `recall_timeout` would fail a sign-in made just after a failover while grace still
  refused it, and the re-run, which may meet a break, needs the 35 s after.
  **SMB sees no grace on a namespace move.** The grace the new owner holds
  moved shares in is NFS-only: it refuses NLM and NFSv4 requests, and no SMB
  `CREATE`, lease, deny mode or lock on those shares meets it, since a carried
  persistent open keeps its own per-client timer
  ([RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step),
  [RFC 14 §4.2](rfc-14-open-state.md#4.2%20Grace%20makes%20volatile%20state%20safe)).
- **A request refused for a frozen share outlives the freeze.** A request
  answered `ErrDelay` because its share is frozen for a move is
  held pending until the freeze ends plus 35 s, and never longer than
  `migration.freeze_timeout` plus 35 s
  ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks),
  [RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step)),
  then re-run. A freeze lasts up to `migration.freeze_timeout`, 5 minutes by
  default, so `recall_timeout` would answer a write held by a two-minute
  freeze as a failure. If the share's namespace
  has moved when the freeze ends (`DelayFrozen` with `Moved` set, then
  `Revoked` with `RevokedShare`), what the client sees depends on the address its
  connection arrived on. **On an address the move names**, which the moved
  revocation carries ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)), A stops
  serving entirely from its release: it closes every connection on that
  address, with no status for held requests, and accepts no new connection
  there, so the client reconnects through the address once it reaches the
  new owner
  ([RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step)).
  **On any other address**, the adapter ends only the moved shares' trees, as
  a share's removal does (§16.5): requests on them, the held one and a waiting
  lock included, are answered `STATUS_NETWORK_NAME_DELETED`, an outstanding
  `CHANGE_NOTIFY` `STATUS_NOTIFY_CLEANUP`, and the client's other trees on the
  connection go on. **A continuously available share's trees end by their
  connection instead**, on any address: the adapter closes every connection that carries a
  tree of a moved continuously available share, without answering its held
  requests, because a client enters its persistent-handle reconnect loop on a
  lost transport, not on `STATUS_NETWORK_NAME_DELETED`, which reaches the
  application as a failed handle. The connection's trees on other shares
  reconnect with it
  ([RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step),
  to be confirmed by its `S-snap-move-ca-windows` row and §18's).
  Durable handles are refused at the new owner and
  reopened, as after a failover; only persistent opens, whose records the move
  carries, reconnect there
  ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks),
  [RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).
  **A moved persistent open's timeout starts at its own client's first tree
  connect to its share at the new owner** — a tree connect from the open's
  `ClientGuid`, not any client's — not when the new owner begins
  serving, so one client's repoint starts no other client's timers, and the
  open is kept for at most `migration.reconnect_wait`
  ([RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step))
  from that serving if no tree connect comes. The client arrives only after
  the operator repoints the name and its DNS cache expires, which easily
  passes the open's 60 s.
  The client reaches the new owner only through the name it used: the
  operator moves that name's address to the new installation, or points the
  name there, once the new owner serves (its claim `owned`,
  [RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step)),
  and **(cluster)** Witness clients are sent
  `RESOURCE_CHANGE` for it (§14). This server sends no referral (§1.1).
- **A write refused for capacity is held, not failed, while the cause is
  transient.** A write answered `ErrDelay` because the journal's capacity or
  the share's journal limit refuses it while offload or repack can drain it —
  a remote outage included — is held pending up to `pending_timeout`
  ([RFC 13](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings);
  10 minutes by default, longer than a freeze plus 35 s) and re-run; only at
  that cap is it answered `STATUS_DISK_FULL`
  ([RFC 8 §10.2](rfc-8-engine.md#10.2%20A%20capacity%20refusal%20comes%20back%20here)).
  The service's deadline ends each re-run, never the cause's class: a
  transient refusal is never turned into `ErrNoSpace` because a deadline ran
  out. A permanent cause is `STATUS_DISK_FULL` at once (§16.5).
- **A waiting lock has no deadline** (§7): it holds no worker and ends only as
  RFC 14's waiter does.
- **A break not acknowledged by its deadline downgrades; it closes only disconnected durable opens that are not persistent.**
  At the deadline the lease or oplock is set to none (MS-SMB2 3.3.6.1,
  3.3.6.5), and the waiting request is re-run. The holder's opens stay open,
  but for its disconnected durable opens that are not persistent, which
  close, as a durable open that is not persistent is kept only under handle
  caching (MS-SMB2 3.3.5.9.7, 3.3.5.9.12,
  [RFC 14 §5.3](rfc-14-open-state.md#5.3%20A%20recall%20MUST%20end%20within%20a%20bounded%20time)). Those that stay keep their deny modes and locks, and the
  holder's later reads and writes through them are served as ordinary
  I/O on an open that holds no caching. The client — the machine (§4.4) — is
  fenced from caching: it is offered no new lease or oplock for 90 s after the
  timed-out break at that primary, each further timed-out break restarting the
  period; its other leases and oplocks end by their own breaks
  ([RFC 14 §5.3](rfc-14-open-state.md#5.3%20A%20recall%20MUST%20end%20within%20a%20bounded%20time)).
  An SMB client has no lease, so a fence tied to one would never lift while its
  record exists.
- **The grant budget stops new grants.** A client at RFC 14's grant budget is
  offered no new lease or oplock, and keeps those it holds, since SMB has no
  request to return some
  ([RFC 14 §5.5](rfc-14-open-state.md#5.5%20A%20client%27s%20grants%20are%20bounded));
  the profile container a session has used since sign-in keeps its lease.

> decision: closing a moved continuously available share's connections, and
> the ceiling that a persistent handle survives a move only if the repoint
> lands within the client's own retries, are
> [RFC 27 §2.2](rfc-27-namespace-migration.md#2.2%20The%20move%2C%20step%20by%20step)'s
> decision; this adapter carries them out. The cost here is that the
> connection's trees on unmoved shares reconnect too. Revisit with RFC 27's
> trigger, the Windows-client row of §18.

> decision: a timed-out break downgrades the grant and keeps the opens, its
> disconnected durable opens that are not persistent aside, as
> Windows servers do. Closing the holder's opens would end a stalled virtual
> machine's profile disk mid-session — the worst outcome for the reference
> workload — to protect against writes the holder buffered under write
> caching arriving after the waiting client's. Those writes still arrive
> through a valid open, and are ordered with the other client's by arrival,
> like any two uncoordinated writers
> ([RFC 14 §7.1](rfc-14-open-state.md#7.1%20Writers%20that%20do%20not%20coordinate)).
> This is RFC 14 §5.3's own rule for SMB, where the open, not the lease,
> carries the I/O; an NFS delegation's revocation still refuses its later
> writes. Revisit if a workload shows stale buffered writes overwriting another
> client's data after a break timeout.

> ponytail: the waiting node learns a break has ended by re-running the request
> on a backoff (10 ms doubling to 1 s), because the acknowledgement may arrive
> at another node; the cost is up to a second of extra wait. Have the primary
> notify the waiter when those retries show up in `CREATE` latency.

### 6.4 Durable and persistent handles

A durable handle survives a lost connection for a timeout: a user on flaky
Wi-Fi keeps their open documents, and a mounted virtual disk does not vanish
under the desktop. It is held in the primary's memory: a handover of its shard
carries it, a restart or failover of the primary does not. A persistent handle is also stored, so it survives the primary
failing; it is offered only on continuously available shares.

| Request | Granted when | Durability |
| --- | --- | --- |
| durable v1 (`DHnQ`) | a batch oplock or a lease with handle caching is granted | durable, 60 s |
| durable v2 (`DH2Q`), not persistent | as v1 | durable; the client's timeout, 60 s if zero, at most 300 s |
| durable v2 with `PERSISTENT` | the share is continuously available | persistent, same timeout bound |

The response's durable context states the durability and the timeout the service
answers (`OpenResult`), on a replayed `CREATE` too, and is left out when it
answers none. The adapter does not work them out from the lease state: another
open under the lease key may have changed the lease since
([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).
Two responses leave the context out though the open is durable:

- a reconnect's (MS-SMB2 3.3.5.9.7, 3.3.5.9.12);
- a replayed `CREATE`'s that asks less than a batch oplock, for an open under no
  lease key that is not persistent. For any open under no lease key, the response
  to a replay states the lower of the oplock level asked and the level held, and
  the open keeps the level and the durability it has.

> decision: a replay that asks a lower oplock level is answered that level. MS-SMB2
> 3.3.5.9 answers the level held, and 3.3.5.9.10 says the server should state the
> durability, but smbtorture's `smb2.replay.replay-dhv2-oplock2`, which this
> document requires to pass (§18), expects the level asked and no durable context.
> Only a client that changes the request it replays meets the difference.
> Overturned if a client is seen doing so and relying on the level held.

A session of a connection whose `NEGOTIATE` carried an all-zero `ClientGuid` is
granted none of the three, whatever the share (§4.4).

A persistent request on a named stream is granted durable, as MS-SMB2
3.3.5.9.10 lets a server grant durable without the persistent flag: open
state refuses a persistent open of a stream
([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).

A directory is granted no durability, on any share: a `CREATE` that asks a
durable or persistent handle on one **MUST** be granted a volatile open, with
no durable context in its response, as MS-SMB2 3.3.5.9.10 has a server skip
durability for a directory. A disconnect closes that open, and a reconnect
naming it is `STATUS_OBJECT_NAME_NOT_FOUND`, whatever lease key it presents.

> decision: no persistent handle on a directory, though Samba grants one. The
> specification skips it, and no file data is written through a directory's
> open. The cost is that an application holding a directory across a lost
> connection opens it again, and its deny mode ends with the connection.
> Revisit if a Windows server is seen granting a persistent handle on a
> directory.

**Reconnect** (`DHnC`, `DH2C`) is a `CREATE` that **MUST** be routed by the
FileId's persistent half, which names the open and its shard (§6.1), to that
shard's primary, and find the open there. The path in the request is not used
to route: a rename since the disconnect, or a shard move of the path, would
send it to a primary that holds no such open. It succeeds only if every one of
these holds, and is otherwise `STATUS_OBJECT_NAME_NOT_FOUND`, but for the name
and the principal:

- the open is durable or persistent and its timeout has not run out;
- the session's principal is the open's. Another principal is
  `STATUS_ACCESS_DENIED` when nothing else in this section refuses the
  reconnect, and leaves the open as it was (MS-SMB2 3.3.5.9.7, 3.3.5.9.12);
- the tree's share is the open's ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees));
- for an open under a lease, the connection's `ClientGuid` is the open's, v1 or
  v2; every dialect served sends one, since 2.0.2 is refused (§3);
- for an open under a lease and without delete on close, the create names the
  open's file, its last component compared under the share's case rule. Another
  name is `STATUS_INVALID_PARAMETER` when every other condition here but the
  principal's holds, and leaves the open as it was (MS-SMB2 3.3.5.9.7). An open
  whose name an unlink or a rename over it cleared is not compared
  ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens));
- for v2, the `CreateGuid` is the open's;
- the lease key it presents is the open's, and it presents none for an open
  with none;
- the open is not attached to a live session. One still attached to a session
  on this node was released by `PreviousSessionId`
  ([§4.3](#4.3%20Reconnect%20after%20a%20node%20is%20lost)) before the
  reconnect arrives.

An open under no lease reconnects from any `ClientGuid`, and one that comes
from another client **moves** to it, in the step that reconnects it
([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).
A connection whose `ClientGuid` is all zero is given no other client's open, and
neither is a session with a record of its own (§4.4), nor a client that already
holds an open of the same non-zero `CreateGuid`.

> decision: a v2 reconnect naming another file is `STATUS_INVALID_PARAMETER`,
> as v1 is. MS-SMB2 3.3.5.9.12 says `STATUS_OBJECT_NAME_NOT_FOUND`, but
> smbtorture's v2 test, which this document requires to pass (§18), expects the
> v1 status. For v1 too, the name is judged after the other conditions, where
> 3.3.5.9.7 judges it before most of them: smbtorture's v1 test expects
> `STATUS_OBJECT_NAME_NOT_FOUND` for another name with no lease context.

> decision: compare the name's last component alone, not its path, where
> MS-SMB2 3.3.5.9.7 compares the file name the lease holds. The open keeps its
> entry's name and no path ([RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)),
> and a rename of a directory above the file must not refuse the reconnect. The
> cost is that a reconnect naming the same file name under another directory
> succeeds. Revisit if a client is shown to depend on the path being compared.

> decision: match the `ClientGuid` under a lease alone, as MS-SMB2 3.3.5.9.7 and
> 3.3.5.9.12 do. A lease is named by (`ClientGuid`, lease key), so it cannot
> follow another client; an oplock belongs to its open. The `ClientGuid` travels
> in clear, so matching it on an oplock reconnect guards nothing the principal
> does not. Revisit if a client is shown to reconnect an open under no lease with
> a `ClientGuid` it should be refused for.

A successful reconnect **MUST** attach the open to the reconnecting session,
in the step that reconnects it
([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).
Otherwise the open still names the session that was lost, a second network
blip's disconnect of the new session finds no open of its own, and the open's
timeout never starts again.

**After a primary is lost**, the durable (not persistent) open was held in
memory and is gone, and the reconnect **MUST** be answered
`STATUS_OBJECT_NAME_NOT_FOUND`, as MS-SMB2 answers a reconnect to a server that
restarted. It **MUST NOT** be accepted as a reclaim. A persistent open is a
stored record and reconnects with its lease
([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).

**Writes on a persistent open, or on any open on a continuously available
share, are stable.** Each **MUST** be synced to the primary's journal before
it is acknowledged, whatever its write-through flag
([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens), [§9.4](#9.4%20Writes%2C%20flushes%20and%20stability)). SMB has no write
verifier: when a primary is lost, a client is never told that unsynced writes
it was answered for went with it, and never resends them. (A loss while the
process keeps running is told, at the open's next `FLUSH`, §9.4.) An open that
survives the primary and reconnects with
its lease after the primary lost unsynced writes would let the client go on as
if those writes were on disk — a silent hole in a virtual disk that shows up as
corruption days later. Making writes on surviving opens stable, and refusing
durable opens that do not survive, removes both halves of that.

![What a reconnect finds after each kind of loss: a volatile open is lost after a network blip, a lost gateway node or a lost primary; a durable handle reconnects after a blip or a lost gateway node, but after the primary is lost it was only in that primary's memory and the reconnect is STATUS_OBJECT_NAME_NOT_FOUND; a persistent handle, offered only on a continuously available share, is stored and reconnects with its lease in all three cases, with every acknowledged write synced](img/rfc22-node-loss.svg)

> decision: a durable v1 or v2 open is not reclaimable across the loss of its
> primary; only a persistent open survives it. Reclaiming a durable open whose
> unstable writes the primary lost would hand the client an open over a gap it
> cannot see. Refusing it makes the client report a failed handle, which an
> application can recover from. The cost: clients on shares that are not
> continuously available lose their open files on a primary failover, as they
> do on a Windows server restart. Revisit only with a per-open record of the
> last synced write, which would let a reclaim be refused only when writes were
> actually lost.

> decision: writes on a continuously available share are stable even through
> an open that is not persistent. The share promises that handles outlive a
> server failure; a client that asked only for a durable handle there is still
> told the share is continuously available, and data acknowledged on such a
> share must outlive what the share says it survives. The cost is one journal
> sync per write on those shares, and for an overwrite of committed bytes a
> share of the next group commit, never a transaction of its own (§9.4).
> Revisit if a measured continuously available workload is limited by sync or
> group-commit latency; the answer then is a faster journal device or a shorter
> group-commit age, not unstable writes.

Example: after a 10 s blip alice-pc reconnects within its 60 s timeout; a
reconnect by bob's session naming alice's FileId is refused
`STATUS_ACCESS_DENIED`, because the principal differs.

**App instance takeover.** A `CREATE` carrying an app instance id
(`AppInstanceId`) that an open of the same file already holds closes that open
first, unless that open carries an app instance version and the create's is
not higher, a create carrying none included, when the create is refused
`STATUS_FILE_FORCED_CLOSED`, as MS-SMB2 3.3.5.9.13 has it
([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)). The
version is judged against a matching open of a different client whatever the
caller's access, as MS-SMB2 3.3.5.9.13 orders it. The primary closes the
earlier open, in the open's own step, only when both hold, from the call's
`ClientGuid` and the caller's maximal access, which the service computes:

- the matching open belongs to a different client (its `ClientGuid` differs
  from the connection's); and
- the caller's maximal access to the target includes read
  (`FILE_READ_DATA`).

Otherwise the create **MUST** proceed as if no open matched, but for the
version: it does not close the earlier open, and meets that open's deny mode
and lease like any other create.

> decision: takeover is gated on a different client and on read access, as
> Windows servers gate it. A same-client match is that client's own open,
> which it can close itself; a caller that cannot read the file gains, by
> closing another's open, a denial of service it could not otherwise cause.
> RFC 14 §8.1 holds the same two conditions at the primary; the adapter passes
> only the app instance, and the call its `ClientGuid`. Revisit if a
> failover cluster is shown re-attaching from the same `ClientGuid`.

For a session with a record of its own, an all-zero `ClientGuid` connection's,
the adapter passes no app instance, so its `CREATE` takes over no open and no
other takes over its open (§4.4).

### 6.5 Replay

A client that sent a request and lost the reply re-sends it marked as a replay.
The server must answer it without doing it twice.

- A `CREATE` marked as a replay (`SMB2_FLAGS_REPLAY_OPERATION`) whose durable v2
  request names, by `CreateGuid`, an existing open of the same client returns
  that open (MS-SMB2 3.3.5.9.10), on any node, because the `CreateGuid` is kept
  with the open ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).
  A replay by another principal, one naming another lease key for an open under a
  lease key, or one naming a lease key for an open that holds an oplock, is
  `STATUS_ACCESS_DENIED`; one that passes these but comes on another session or
  share is `STATUS_DUPLICATE_OBJECTID`. A replay naming no lease key, for an open
  under one, is answered with the open and the lease it holds, not the oplock
  asked. A replay naming a lease key is not refused for it when the open has
  neither a lease nor an oplock, as when the create's key was refused or its file
  is a directory.

  > decision: a replay that names a lease key, for an open that holds an oplock, is
  > refused. MS-SMB2 3.3.5.9 compares the key only where the open has a lease, but
  > smbtorture's `smb2.replay.replay-dhv2-oplock-lease`, which this document
  > requires to pass (§18), expects `STATUS_ACCESS_DENIED`. Only a client that
  > changes the request it replays meets it.

  > decision: a replay that names no lease key, for an open under one, is answered
  > with the open. MS-SMB2 3.3.5.9 refuses when the open's key is not equal to the
  > one the request specifies, and does not say what a request that specifies none
  > is answered. Samba compares the keys only when the request carries a lease
  > context, and a refusal would report as failed a create that was made. The
  > response states the lease because MS-SMB2 3.3.5.9 answers the level the open
  > holds, where Samba answers the oplock asked. Only a client that changes the
  > request it replays meets it. Overturned if a Windows server is shown to refuse
  > such a replay, or to answer it without the lease.
- Every other request naming a FileId, on 3.x, is checked at the primary
  against the open's `Channel.Seq` and its two `Channel.Outstanding` counts — requests
  in flight under `Channel.Seq`, and under the sequences before it — fields of
  RFC 14's Open ([RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)), as
  MS-SMB2 3.3.5.2.10 does, but for a request held between two attempts
  (below). "Newer" means a 16-bit difference from
  `Channel.Seq` of at most 0x7FFF, and "older" any other unequal value:
  - **not flagged as a replay**: equal to `Channel.Seq`, it is counted under
    it; newer, the current count is added to the earlier one, the request
    becomes the current one's only request and its sequence becomes
    `Channel.Seq`; older, a `WRITE`, `SET_INFO` or `IOCTL` is refused
    `STATUS_FILE_NOT_AVAILABLE` and any other request runs;
  - **flagged as a replay** (`SMB2_FLAGS_REPLAY_OPERATION`): equal, it runs,
    counted under `Channel.Seq`, only while no request under an earlier
    sequence is still in flight, and otherwise a `WRITE`, `SET_INFO` or
    `IOCTL` is refused `STATUS_FILE_NOT_AVAILABLE`; newer, the current count is
    added to the earlier one and `Channel.Seq` raised as above, and if any
    request under an earlier sequence is still in flight the current count is
    0 and a `WRITE`, `SET_INFO` or `IOCTL` is refused the same way, else the
    request is the current one's only request; older, a
    `WRITE`, `SET_INFO` or `IOCTL` is refused the same way.

  The adapter states the check on each service call the request makes
  (`Call.Channel`, [RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)): the open,
  the sequence, the replay flag, and `Refuse` for a `WRITE`, `SET_INFO` or
  `IOCTL`. A request that would make no service call, a `SET_INFO` of the
  position or an `IOCTL` the adapter answers itself, makes one `DeletePending`
  carrying it, whose error is the request's and whose answer is not used,
  before it is answered. A pipe on `IPC$` is no RFC 14 open and is not
  checked. A call leaving the primary lowers the count of the sequence it was
  counted under. So a `WRITE`, `SET_INFO` or `IOCTL` replayed under a
  newer sequence never runs beside a call of the original it repeats: while one
  is in flight, the replay is refused, and the client sends it again. An
  original held between two attempts (§6.3) has left the primary: its replay
  under a newer sequence runs, and the original's next attempt, older by then,
  is refused if it is one of those three. `STATUS_FILE_NOT_AVAILABLE` is also the
  status a request held past a freeze's or grace's bound ends with (§16.5).
  `Channel.Seq` is durable with a persistent open, written in the transaction of
  the request that raised it, so a stale replayed `WRITE` is refused after a
  failover too; the counts are never written, and a new primary starts them
  at zero
  ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).
  Any request naming a FileId may raise `Channel.Seq` — a `READ` or
  `QUERY_INFO` as much as a `WRITE` — and most have no transaction of their own
  to carry the raise, so **any** request that raises a persistent open's
  `Channel.Seq` writes the new value in a transaction before it runs. A raise
  happens only when the client moves the open to a new channel after a
  failure, so this costs one transaction per channel move, not per request.
  The gateway node keeps no replay state of its own.
- **No replay is recognised by message ID.** Message IDs are per connection:
  two channels of one session can send two different requests under one
  (`ClientGuid`, session ID, message ID), and a table keyed by that triple would
  answer the second with the first's result, so it would be acknowledged and
  never applied. The request ID a forwarded call carries names no message ID
  (§16.2), and a replay arriving on another channel is matched at the primary only by
  the `CreateGuid`, `LockSeq` and `ChannelSequence` rules above.
- A `LOCK` replay uses the open's lock sequences (`LockSeq`,
  [RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)): a request
  whose index already holds its sequence number succeeds without being applied
  again. It is honoured on 3.x for durable v2 and persistent opens; a
  persistent open's sequences are written with the lock, so the answer
  survives a failover. Resilient handles (`FSCTL_LMR_REQUEST_RESILIENCY`) are
  not offered ([Appendix F](#Appendix%20F%20%E2%80%94%20control%20codes)), so
  2.1 has no lock replay.

### 6.6 Service errors on the wire

Which status each service error is answered with, and whether a request is
held pending first, is §16.5's one table.

### 6.7 Translation to open state

The client, open, lease, lock and watch forms of this chapter map onto
RFC 14's records as §16.4 states, and the identity a session carries as §16.1
states.

## 7. Byte-range locks

A Windows lock covers a byte range of a file and is mandatory: while it is held,
reads and writes of the range by other opens fail, not only other lock requests.
[RFC 14 §7](rfc-14-open-state.md#7.%20Conflicts%20across%20protocols) enforces
that against every protocol; this section maps the SMB request.

- `LOCK` elements map onto RFC 14 locks under the open: shared or exclusive, a
  64-bit range.
- **A `LOCK` asks read data or write data.** Through an open granted neither the
  service refuses it, an unlock included
  ([RFC 17 §5.11](rfc-17-vfs.md#5.11%20Locks)), and it is `STATUS_ACCESS_DENIED`.
  MS-SMB2 3.3.5.14 and MS-FSA 2.1.5.8 name no right, but Samba asks for one of the
  two.
- **A `LOCK` is one service call, however many elements it carries.** Its
  elements are all locks or all unlocks, as the first element's flags say
  (MS-SMB2 3.3.5.14); the handler checks every element's flags before its
  call, not the codec, which decodes only the elements' layout. A list with no
  element is `STATUS_INVALID_PARAMETER`. An element is **bad** when its flags are
  a combination MS-SMB2 2.2.26.1 does not list or not of the list's kind,
  `STATUS_INVALID_PARAMETER`, or when it has a length and passes offset 2^64 − 1,
  `STATUS_INVALID_LOCK_RANGE` (MS-FSA 2.1.5.8, 2.1.5.9). A lock list with a bad
  element is answered its status before any range is touched. The handler then
  makes one `Lock` or one `Unlock` call with every element's range in order
  ([RFC 20 §4.3](rfc-20-adapters.md#4.3%20A%20handler%20makes%20at%20most%20one%20mutating%20call)):
  - a lock list is all or nothing: if any range cannot be granted, the service
    releases the ranges it took for this request before answering, and the
    request is answered as that range's conflict (MS-SMB2 3.3.5.14.2);
  - an unlock list is applied in order and stops at the first range not held,
    answered `STATUS_RANGE_NOT_LOCKED`; the ranges unlocked before it stay
    unlocked (MS-SMB2 3.3.5.14.1). One with a bad element carries
    the ranges before it alone, in a call that names no lock sequence, since the
    request does not succeed, and is answered the bad element's status if they
    are all unlocked; with none before it, there is no call;
  - a lock list of more than one element in which any element lacks
    `FAIL_IMMEDIATELY` is `STATUS_INVALID_PARAMETER`, as MS-SMB2 3.3.5.14.2
    recommends, so only a single-element `LOCK` ever waits.

- A conflicting lock asked to fail at once (`FAIL_IMMEDIATELY`) is
  `STATUS_LOCK_NOT_GRANTED`. Without that flag the request goes async, as a
  break does ([§6.3](#6.3%20Breaks)), and its waiter has RFC 14's one
  lifetime ([RFC 14 §2.10](rfc-14-open-state.md#2.10%20Lock%20waiters)): it
  completes on grant, on `CANCEL` (`STATUS_CANCELLED`), when its open
  closes or its connection ends, when the open's next `LOCK` or a
  `LockWaitOver` with `granted` false ends it (below), and when `Revoked`
  reports its share removed or moved (`STATUS_NETWORK_NAME_DELETED`, §6.3,
  §16.5) or its client's state released (below).
- **A waiting lock has no deadline.** The adapter **MUST NOT** answer it on a
  timer; it holds no worker and is exempt from the per-call deadline
  ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)).
- **No answer but the grant before `CancelLock`.** Before the adapter answers a
  waiting lock with anything but the grant `LockWaitOver` reports — on
  `CANCEL`, on close, when the connection ends — it **MUST** call `CancelLock`
  and answer only once that returns. If `CancelLock` reports the lock granted
  first, the request is answered success, even on `CANCEL`. Without the order,
  a lock is granted after its request was answered failed: an orphan lock no
  client knows it holds, refusing every other client of the range until the
  open closes. The exception is a wait that `Revoked` ends: the service has
  already dropped the waiter, so no `CancelLock` precedes the answer.
- **An open has one waiting lock.** RFC 14 keeps one waiter per owner of locks
  in a file, and here the owner is the open. A `LOCK` that takes a lock, its
  flags checked, on an open whose earlier `LOCK` still waits, the same range and
  type and `FAIL_IMMEDIATELY` included, ends that wait first: the adapter
  **MUST** call `CancelLock` for the earlier request, answer it success if that
  reports the lock granted and `STATUS_LOCK_NOT_GRANTED` if not, and only then
  call `Lock` for the new one. An unlock ends no wait. A replay of a `LOCK` that
  still waits matches no stored lock sequence (§6.5), so it is a new request
  under this rule: the first is answered and the replay waits at the back of the
  queue.
- **One at a time per open.** The adapter runs these steps, from each call of
  `Lock`, a re-run's included, to its answer, its hold or its `Park`, and those
  of a `CANCEL`, a close, a connection's end, a `Revoked` and a `LockWaitOver`,
  one at a time per open, and answers a `LOCK` that comes after the close began
  as one on a closed open.
- **A `LockWaitOver` may be an earlier request's**, since it names an owner and a
  range, not a request, and reports come in no order. One that finds no request
  waiting, or one waiting on another range, answers nothing. Otherwise, whatever
  `granted` says, the adapter **MUST** call `CancelLock` for the waiting
  request's range, and answer it success if that reports the lock granted and
  `STATUS_LOCK_NOT_GRANTED` if not. It returns `refused` false and no error each
  time. The cost: a late report can end a newer wait early, never answer it
  success with no lock.
- **`granted` false** says the wait ended with no lock: a grant refused, at the
  client's limit of ranges or by a failed write, a committed release, or a
  durable open that lost its session. A replaced waiter, RFC 14's other cause,
  does not arise here, since `CancelLock` comes first.
- **A waiting lock whose open closes is `STATUS_RANGE_NOT_LOCKED`**, once
  `CancelLock` returns, whether a `CLOSE`, a `TREE_DISCONNECT`, a `LOGOFF` or a
  failed re-authentication closed it; success if the lock was granted first. One
  whose connection ended is not answered.
- **A waiting lock whose client's state is released is `STATUS_RANGE_NOT_LOCKED`
  too**, when `Revoked` reports `RevokedLeaseExpired` or `RevokedByAdmin`: its
  open ended with it
  ([RFC 14 §4.3](rfc-14-open-state.md#4.3%20An%20expired%20lease%20releases%20everything%20it%20held%2C%20everywhere)).
  It is never success, since a lock granted first was released as well.
- A read or write across a range another open has locked is
  `STATUS_FILE_LOCK_CONFLICT`.
- A lock request from another client on a file under a grant with read or
  write caching — an SMB lease or oplock, or an NFS delegation — recalls the
  grant to none first
  (MS-FSA 2.1.5.7; [§6.3](#6.3%20Breaks)), and waits pending while it does.
- Unlocking a range not held is `STATUS_RANGE_NOT_LOCKED`.
- A zero-length lock is held. Its last byte is offset − 1 (MS-FSA 2.1.4.10), so
  one at X conflicts only with a lock holding both X − 1 and X, held or asked,
  and one at 0 conflicts with nothing
  ([RFC 14 §2.3](rfc-14-open-state.md#2.3%20Lock)).

> decision: a lock list with an unlock element is refused before any range is
> taken, where MS-SMB2 lets a lock array take its earlier ranges and keep them when an
> unlock element fails it. Checking every element before the call keeps it all
> or nothing, which the one-call rule needs; the client sees the same
> `STATUS_INVALID_PARAMETER` either way and only the earlier ranges' state
> differs. Revisit if a client is shown to send such arrays and depend on the
> ranges taken before the bad element.

> decision: an open's second `LOCK` ends its first one's wait, where Windows
> keeps both waiting (MS-FSA 2.1.5.8). `LockWaitOver` and `CancelLock` name an
> owner and a range, not a request, so with two requests on one waiter a cancel
> of one could drop the wait of the other. The cost reaches a `LOCK` that does
> not wait: a try-lock of another range on the open ends its waiting lock too.
> Revisit, with a waiter per request in RFC 14, if a client is shown to keep two
> lock calls waiting on one handle, or to try-lock a range while another waits.

> decision: MS-SMB2 3.3.4.17 cancels a closed open's requests, which 3.3.5.16
> answers `STATUS_CANCELLED`. Samba's server answers a waiting lock
> `STATUS_RANGE_NOT_LOCKED`, and smbtorture's `smb2.lock.cancel`, which §18 runs,
> expects it, so this server does too. Revisit if a capture of a Windows server
> shows another status.

## 8. Change notification

Explorer asks to be told when a directory changes (`CHANGE_NOTIFY`) so its
window refreshes by itself. The request waits until something changes. Each
request is backed by an RFC 14 watch, fed by the service's `Notify` callback.

- **Checked before any call.** A `CHANGE_NOTIFY` on an open that is not of a
  directory is `STATUS_INVALID_PARAMETER`, and one whose open was not granted
  `FILE_LIST_DIRECTORY` is `STATUS_ACCESS_DENIED`. One whose
  `OutputBufferLength` is over the connection's `MaxTransactSize` is
  `STATUS_INVALID_PARAMETER`, before both (MS-SMB2 3.3.5.19).
- The first request on an open registers an RFC 14 watch; later requests reuse
  it. The first request's completion filter is the watch's mask, by the table
  below, and its `WATCH_TREE` the recursion; both are ignored in later requests
  on the open (MS-SMB2 3.3.1.3).
- **One at a time per open.** The adapter runs a request's `Watch`, until the
  request is recorded as outstanding, a close's `Unwatch` and a `Revoked` one at
  a time per open. A `Notify` for a `WatchID` it does not know, while a `Watch` is in flight, is
  kept until that `Watch` returns, never dropped: a lost `ChangeDeletePending`
  would leave the request pending for ever.
- A request goes async and completes with the changes `Notify` delivered
  ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)).
- Changes arriving with no request outstanding are buffered per open. They are
  measured against the smallest of the `OutputBufferLength` of the oldest request
  outstanding, the one that completes with them; that of the first
  request, the one that registered the watch, for as long as the watch lasts; and, for a
  parked request, the small-class reply it keeps
  ([§3.3](#3.3%20Sizes%20and%20credits)): if they do not all fit, it completes `STATUS_NOTIFY_ENUM_DIR`
  (MS-FSA 2.1.5.11.1), the adapter empties the buffer, and the client re-lists
  the directory.
- **The buffered changes of a node share one cap**, 5% of the process memory
  limit ([RFC 24 §2.2](rfc-24-resources.md#2.2%20What%20is%20outside%20the%20budget)),
  with no share per client under it. A change that would pass it empties its
  open's buffer, and that open's next request completes
  `STATUS_NOTIFY_ENUM_DIR`.
- A `ChangeEnumerate` from the service, which has dropped changes
  ([RFC 14 §2.5](rfc-14-open-state.md#2.5%20Watch)), completes the oldest
  request outstanding, or else the open's next one, `STATUS_NOTIFY_ENUM_DIR`,
  whatever the filter.
- **A directory marked for deletion, or removed, ends the watch.** A `ChangeDeletePending`
  ([RFC 14 §2.5](rfc-14-open-state.md#2.5%20Watch)) empties the open's buffer
  and completes every request outstanding on the open, or else its next one,
  `STATUS_DELETE_PENDING`, whatever the filter. The request after that is a
  first request again: it registers a new watch, by its own filter,
  `WATCH_TREE` and `OutputBufferLength`, which is refused `STATUS_DELETE_PENDING` while the mark stands,
  and always once the directory is removed.
  The adapter calls no `Unwatch` for a watch that ended so, and one that raced
  the mark or the removal and finds no watch counts as done.
- **A `CANCEL` ends its request, not the watch.** The request completes
  `STATUS_CANCELLED`, and changes go on being buffered for the open's next one.
  A request whose `Park` is refused calls `Unwatch` only if it registered the
  watch; one that reused it leaves the watch and what it buffered.
- The adapter calls `Unwatch` when the open closes or its session ends, since
  the service would keep the watch until the client's lease ends.
- Closing the open, or the share's removal or move reported through `Revoked`
  ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)), ends the watch; a request
  outstanding then completes
  `STATUS_NOTIFY_CLEANUP`. So does one whose client's state is released
  (`RevokedLeaseExpired`, `RevokedByAdmin`), with no `Unwatch`: the service has
  already dropped the watch
  ([RFC 14 §4.3](rfc-14-open-state.md#4.3%20An%20expired%20lease%20releases%20everything%20it%20held%2C%20everywhere)).
- **A name in a notification is spelled as a listing spells it.** Every name
  in a `FILE_NOTIFY_INFORMATION` entry **MUST** pass through §12.3: a name with
  a character Windows reserves is reported in its private-use spelling, and a
  name §12.3 hides is not reported at all. A rename between a hidden and a
  shown name is reported as the shown name's removal or addition only.
  Otherwise a notification would name a file the listing does not, or show
  bytes the client cannot open.
- **A recursive watch spans shards** (cluster). A watch lives at its
  directory's primary, and a subtree below the directory may be its own shard
  with another primary. The adapter registers one watch; RFC 14 leaves a marker
  at the primary of each shard below it, including one created or moved there
  later, and a change there that the filter matches completes the request
  `STATUS_NOTIFY_ENUM_DIR` rather than with the change, whose names are another
  primary's
  ([RFC 14 §2.5](rfc-14-open-state.md#2.5%20Watch)). The client re-lists, as
  it does after an overflow. A change is never silently missed for being in
  another shard; on one node every change arrives with its detail.
- **A change made over another protocol is reported too**, with one gap: a
  change to a regular file's attributes or data made through no open made by
  name — an NFSv3 `WRITE` or `SETATTR`, I/O under an anonymous stateid — is
  reported to no watch, as
  [RFC 17 §3.5](rfc-17-vfs.md#3.5%20What%20each%20method%20calls)'s decision
  says, until the store keeps a file's names.

> decision: the first request bounds every later one, so an open whose first
> request had no room for a change re-lists every time. MS-FSA 2.1.5.11.1
> measures each request alone, but Windows sizes the buffer once, at the first
> call on a directory handle, and keeps that size until it is closed
> (`ReadDirectoryChangesW`), Samba does the same, and smbtorture's
> `smb2.notify.valid-req` expects it. Revisit if a client is shown to start with
> a small buffer and need the changes of a larger one.

The completion filter's bits (MS-SMB2 2.2.35) select these changes:

| `FILE_NOTIFY_CHANGE_*` | RFC 14 `ChangeMask` |
| --- | --- |
| `FILE_NAME`, `DIR_NAME` | `AddEntry`, `Remove`, `Rename`; with only one of the two bits, one of these whose `Dir` says the other kind is dropped and the request stays pending |
| `ATTRIBUTES`, `EA` | `Attrs`, which a mode change that sets setuid or setgid carries beside `SetID` |
| `SIZE` | `Size` |
| `LAST_WRITE`, `LAST_ACCESS`, `CREATION` | `Times` |
| `SECURITY` | `Security` |
| `STREAM_NAME`, `STREAM_SIZE`, `STREAM_WRITE` | `Streams` |

And each change is reported as (MS-FSCC 2.7.1):

| Change | Action |
| --- | --- |
| `AddEntry` | `FILE_ACTION_ADDED` |
| `Remove` | `FILE_ACTION_REMOVED` |
| `Rename` | `FILE_ACTION_RENAMED_OLD_NAME`, then `FILE_ACTION_RENAMED_NEW_NAME` |
| any other | `FILE_ACTION_MODIFIED` |

> decision: bits that share a `ChangeMask` over-report: a filter of `EA` alone
> also hears an attribute change. The client re-reads what it is told of, so the
> cost is one extra read, where a finer mask would cost every protocol a bit for
> what one asks. Revisit if a client is shown to act on the change without
> reading. A stream's change is `FILE_ACTION_MODIFIED` and not a stream action,
> since a `Change` names the file and not the stream.

## 9. File information

Windows reads and sets file and volume metadata — times, sizes, attributes,
streams, free space — through numbered information classes, each a fixed
layout. The supported ones are listed in
[Appendix E](#Appendix%20E%20%E2%80%94%20information%20classes); this section
holds the rules a table cannot.

### 9.1 What is reported

- File, directory, volume, security and quota classes map onto RFC 7's records
  as [Appendix E.1](#E.1%20Supported) lists.
- The volume reports itself as NTFS, with flags that say what is supported
  ([Appendix E.2](#E.2%20Volume%20attributes)).
- **The `FileID` never reaches the wire.** RFC 7's `FileID` is what a file
  handle carries, and for NFSv3 a handle is a bearer token, so knowing a
  file's `FileID` is most of the way to reaching it without a lookup
  ([RFC 7 §6.1](rfc-7-namespace-metadata.md#6.1%20A%20handle%20names%20a%20file%2C%20never%20a%20path)).
  Every SMB field that reports a file id — `FileInternalInformation`,
  `FileIdInformation`, the directory classes' ids, the `QFid` create context
  and the object-id control codes — **MUST** carry RFC 7's ids
  ([RFC 7 §6.5](rfc-7-namespace-metadata.md#6.5%20A%20protocol%27s%20numeric%20file%20id%20is%20a%20stored%20number%2C%20never%20reused)): the 64-bit
  `Number`, or the 128-bit id formed from a 64-bit keyed digest of the
  `ShareID` followed by `Number`. The service answers the digest in `StatFS`
  (`FileIDHigh`, [RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)), which the
  tree keeps; its key never reaches the adapter. Neither id contains
  a bit of the `FileID` or can be turned back into one. A file seen through a
  snapshot reports the snapshot's ids instead (§15).

> decision: the file system name is `NTFS`, because applications and installers
> refuse other names; the flags say what is supported. The risk is a client
> inferring from the name a feature this server lacks. Report another name only
> if a client is shown to do that.

### 9.2 Not supported

Short 8.3 names, valid-data length, setting the volume label, setting object
ids and mandatory labels are refused or answered empty;
[Appendix E.3](#E.3%20Not%20supported) gives each answer and why.

### 9.3 Timestamps, allocation and sparse files

**Timestamps.** A client may freeze one of a file's times for as long as it
holds an open, so that its own writes do not move it.

- In `FileBasicInformation`, −1 in a time suspends that time's automatic update
  for the rest of the open's life; −2 resumes it (MS-FSA 2.1.5.15.2); an
  explicit time suspends it as −1 does. Zero means "leave unchanged", and any
  time below −2 is `STATUS_INVALID_PARAMETER` with nothing changed.
- The suspension **MUST** be held with the open at the file's primary
  (`Open.Suspended`, set through the service's `SetAttr`, which runs RFC 14's `Opens.Update`,
  [RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)), not in the adapter, because
  the primary decides each write's times when it admits the write: the journal
  record carries the modification time the write sets, or none when its open
  suspended it, and the existence commit and a replay take `mtime` from the
  records ([RFC 28 §2.3](rfc-28-journal-format.md#2.3%20Records)).
- A write through a suspending open **MUST NOT** move `LastWriteTime` or
  `LastAccessTime` while a write through another open of the same file still
  does.
- **The change time is the server's alone.** A −1, a −2 or a time in `ChangeTime`
  is accepted and changes nothing: the stored change time, which NFS reports as
  ctime, **MUST** move on every write whatever any SMB open suspended
  ([RFC 7 §9.4](rfc-7-namespace-metadata.md#9.4%20The%20change%20attribute%20and%20ctime%20never%20move%20backward)). NFSv3
  clients revalidate their caches by ctime, so a frozen ctime would leave every
  NFS reader of a profile disk serving stale data after SMB writes.
- The suspension lasts as long as the open's record at the primary
  ([RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)): it survives a reconnect
  after a network drop, and a persistent open's survives the primary.

> decision: suspension is open state, not adapter state. In the adapter it
> could only rewrite times after the commit set them, and a client reading
> through another node would see them change twice. The cost is one field per
> open at the primary, stored only with a persistent open.

> decision: `ChangeTime` suspension is accepted and ignored. MS-FSA lets a
> client freeze it, but the same field is the ctime NFS clients use to detect
> change, and one stored time cannot be both frozen for one protocol and moving
> for the other. A Windows client that reads `ChangeTime` back after
> suspending it sees it move; no supported application is known to depend on
> that. Revisit, with a per-protocol change time, if one is shown to.

**Allocation size.**

- The allocation size reported is `Charged`
  ([RFC 7 §2.8](rfc-7-namespace-metadata.md#2.8%20A%20share%20is%20one%20filesystem))
  rounded up to 4096.
- Setting it below the end of file truncates (MS-FSA): the value is rounded up
  to 4096, and the end of file becomes the smaller of that and its own. The
  adapter asks it in one `SetAttr` with `AttrChange.ShrinkOnly`, so the service
  compares the two under the file's lock and a write that extends the file
  meanwhile is not undone. A size below 0 is `STATUS_INVALID_PARAMETER`. Setting it above the
  end of file, by `FileAllocationInformation` or the `AlSi` create context, is
  accepted as a hint: it succeeds, reserves nothing, and leaves the end of file
  and the reported allocation where they were. An `AlSi` never truncates and is
  no `OpenRequest` field. So an `AlSi` on an empty file is answered with an
  `AllocationSize` of 0.

> decision: allocation size above the end of file is a hint, not a
> reservation, because nothing below the adapter reserves space: the service
> offers no `Allocate` ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)), and
> [RFC 21 §9.3](rfc-21-nfs.md#9.3%20NFSv4.2%20operations) refuses NFS's
> `ALLOCATE` for the same reason. Refusing it would fail every Windows copy,
> which sets the allocation size before writing; accepting it costs only the
> promise that the later writes cannot fail for space, which an application
> meets as `STATUS_DISK_FULL` on the write instead. Make it a reservation when
> a lower RFC defines one charged against the share's limit.

> decision: the hint is not reported either. The reply's field is the space
> reserved for the file (MS-SMB2 2.2.14), and none is. Reporting the hint would
> keep it with the open, at its primary, for a durable reconnect to answer it
> again. The cost: smbtorture `smb2.create.blob` and
> `smb2.durable-open.alloc-size`, which the SMB adapter passes at v1, fail (§18).
> The first stops at that check, so its later ones, on the other create contexts,
> need tests of our own. Report it if a client is seen to act on the size a
> `CREATE` answers.

**Sparse files.** `FSCTL_SET_SPARSE` sets the sparse DOS attribute in `Flags`
and nothing else: every file may have holes, sparse or not, and holes are
[RFC 6](rfc-6-block-metadata.md)'s.

### 9.4 Writes, flushes and stability

- `WRITE` is an unstable `Write`, except as below.
- It is a stable `Write` with `SMB2_WRITEFLAG_WRITE_THROUGH`, on an open whose
  mode has `FILE_WRITE_THROUGH`, set at `CREATE` or by `FileModeInformation`
  (MS-FSA 2.1.5.15.8), on a persistent open, and on any open on a continuously
  available share (§6.4).
- A `FileModeInformation` set that changes write-through is one `SetAttr` through
  the open with `AttrChange.WriteThrough`, once the adapter has checked the mode as
  MS-FSA 2.1.5.15.8 does. The open's primary holds the current value, so a
  reconnect keeps it, and `OpenResult` answers it for the mode a query returns
  ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).
- On a continuously available share the adapter passes `OpenRequest.WriteThrough`
  true for every open of a file or directory on a connection given
  `SMB2_GLOBAL_CAP_PERSISTENT_HANDLES`, whatever the client asked
  (MS-SMB2 3.3.5.9). On a persistent open the mode a query returns always has
  write-through, whatever a set asked.

  > decision: a `WRITE` with `SMB2_WRITEFLAG_WRITE_THROUGH` through an open made
  > without `FILE_NO_INTERMEDIATE_BUFFERING` is served, stable. MS-SMB2 3.3.5.13
  > fails it with `STATUS_INVALID_PARAMETER` on 2.1 and 3.0, and on 3.0.2 and
  > 3.1.1 when `SMB2_WRITEFLAG_WRITE_UNBUFFERED` is clear. The write asks for more
  > safety than its open did, and is given it; refusing it would keep the option
  > with the open, at its primary, for that check alone. The cost: a client or a
  > suite that expects the error gets a success. Refuse it if one is shown to
  > depend on it.
- `FLUSH` is `Commit`. Through an open granted neither write data nor append data the
  service refuses it, and it is `STATUS_ACCESS_DENIED`.
- **A stability reply waits for overwrites' existence and the marks.** A stable
  write, and a `FLUSH`, **MUST** be answered once the journal has synced every
  record in its range, once the existence commit of every pending write in its
  range that overwrites committed content — the writes that need an overwrite
  record — has committed, and, where its range covers committed content, once a
  recorded sync mark covers the sync, so a whole-file `FLUSH` after appends to a
  file with committed content waits for one marks transaction too; an append or hole fill does not wait for its existence commit,
  and a waiting reply joins the next group commit rather than issuing one of
  its own
  ([RFC 8 §5.1](rfc-8-engine.md#5.1%20Commit%20is%20answered%20by%20the%20journal)).
  The journal record carries the data and the modification time the write sets
  ([RFC 28 §2.3](rfc-28-journal-format.md#2.3%20Records)). A profile disk on a
  continuously available share, whose steady state is overwrites of committed
  64 KiB pieces, therefore pays one journal sync per write and a share of one
  group commit, which batches across files, never a transaction of its own.
  While the metadata store does not commit
  ([RFC 8 §11.2](rfc-8-engine.md#11.2%20Every%20condition%20in%20RFC%200%20%C2%A710%20has%20its%20engine%20behaviour%20here)),
  a reply that waits on either is held pending and re-driven up to `pending_timeout`, and only
  there answered `STATUS_IO_DEVICE_ERROR`
  ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks), [§16.5](#16.5%20Errors)).
- **A loss without a restart fails the next `FLUSH` of every open across it.**
  The journal can lose acknowledged, unoffloaded writes while the process runs —
  a record dropped as corrupt or a failed sync window, the loss events
  [RFC 1 §3.8](rfc-1-journal.md#3.8%20Loss%20events) names — and SMB has no write
  verifier to tell the client. A `FLUSH` through an open whose `LossSeen` is
  below the file's loss sequence is `ErrLost`, answered
  `STATUS_IO_DEVICE_ERROR`, and brings `LossSeen` up to date, so each open
  that was open across the loss learns of it once, at its next flush that commits, and later
  flushes succeed, except as [RFC 8 §5.1](rfc-8-engine.md#5.1%20Commit%20is%20answered%20by%20the%20journal) says for a device re-initialisation
  ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)).
  A durable open that reconnects after such a loss carries the same mark, so
  its next flush that commits fails too. The loss sequence lives for one process, so a
  persistent open reinstated after its primary's restart or failover, or
  imported at another installation by a namespace move, has `LossSeen` reset
  to 0
  ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)):
  a value carried over would sit above the new process's sequence and let a
  flush succeed over its loss.
- A write refused for capacity is held pending up to `pending_timeout` while
  the cause is transient, and answered as §16.5 says.
- A short read follows [RFC 17 §5.2](rfc-17-vfs.md#5.2%20Read), except that
  a read meeting a remote outage below its `MinimumCount` is held pending, not
  answered short (§16.5).

### 9.5 Extended attributes

SMB extended attributes (EAs) are RFC 7 xattrs, the same records NFS's xattr
operations reach ([RFC 21 §9.3](rfc-21-nfs.md#9.3%20NFSv4.2%20operations)). SMB
compares EA names without case, so one `SET_INFO` is one `ChangeXattrs` carrying
the request's whole list, which the service matches and applies as
[RFC 7 §2.7](rfc-7-namespace-metadata.md#2.7%20Extended%20attributes%20and%20named%20streams)
states: a set whose name matches a stored one replaces its value and keeps its
spelling, and an empty value removes. A value past the share's value bound, or
a list whose values together pass it, is `STATUS_EA_TOO_LARGE` and changes
nothing, in a `SET_INFO` as in a `CREATE`. A `CREATE`'s `ExtA` list matches names the
same way: it is set on a file the `CREATE` makes, applied over the attributes of
one it overwrites or supersedes, which needs `FILE_WRITE_EA`, and ignored when
the file is only opened, once its names are found to be ones a file may have
([RFC 17 §5.3](rfc-17-vfs.md#5.3%20Open%20and%20close)). A query by name lists with `XattrSizes` and, among the names that match,
takes the first in byte order; a full query shows every stored name. A name the
file does not have is answered with an empty value. A query names at most 1,024,
the count a file may hold and a `CREATE` may list; a longer list is
`STATUS_INVALID_PARAMETER`. A list of a `SET_INFO` that does not decode, holds
more than those or is longer than 1 MiB is `STATUS_EA_LIST_INCONSISTENT` with
no call (MS-SMB2 3.3.5.21.1). A name that is empty, is longer than 254 bytes or
holds a byte below 0x20 or one of `\ / : * ? " < > | , + = [ ] ;`, and `Flags`
other than 0 and `FILE_NEED_EA`, make their list `STATUS_INVALID_EA_NAME` with
no call, in a `SET_INFO` as in a `CREATE` (MS-FSA 2.1.5.15.6, MS-FSCC 2.4.16).
A full query lists as many
whole entries as the buffer takes and the next one of the open goes on after
them (MS-SMB2 3.3.5.20.1): `STATUS_BUFFER_OVERFLOW` where some are left,
`STATUS_BUFFER_TOO_SMALL` where not one fits, `STATUS_NO_MORE_EAS` past the last
and `STATUS_NO_EAS_ON_FILE` where the file has none. An entry counts at most
65,535 bytes of value, so a longer one, which NFS may set, is left out of the
list, and a query that names it is `STATUS_EA_TOO_LARGE`. `EaSize` is the length
of the full query's answer, from the lengths alone; a directory's listing, which
would need a call for each entry to tell it, has 0 there, or a reparse point's
tag in a class with no other field for it (MS-FSCC 2.4). A query reads the values
it answers and no other, with `XattrValues`, once the memory they take is charged
([RFC 24 §3.3](rfc-24-resources.md#3.3%20Reply%3A%20charged%20before%20the%20call%2C%20and%20the%20call%20waits)).
The open keeps the last name it was answered, so an attribute set or removed
between two queries moves no other. Two names
match when `vfs.FoldUpcase` folds them alike
([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)). An EA set or removal through a FileId passes the
open to the service as its `Target`'s `Open`
([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)), as a rename does (§11), so it
is decided by the open's grant, an intent handle's privilege included. A
`SET_INFO` `FullEa` through an open of a reparse point (§12.4) is
`STATUS_EAS_NOT_SUPPORTED` with no call (MS-FSA 2.1.5.15.6).

## 10. Control codes

A file-system control code (FSCTL) is SMB's catch-all for operations beyond
read and write: server-side copy, zeroing a range, symlinks, snapshot lists.
An `IOCTL` whose `Flags` is not `SMB2_0_IOCTL_IS_FSCTL` **MUST** be
`STATUS_NOT_SUPPORTED`, whatever its `FileId` names (MS-SMB2 3.3.5.15), which is
looked up all the same for the requests related to it (§16.5). A
`VALIDATE_NEGOTIATE_INFO` whose `MaxOutputResponse` is below the 24 bytes of
its response, 0 included, **MUST** close the connection with no response
(3.3.5.15.12). `Flags` is checked first, so a request that breaks both rules
is answered `STATUS_NOT_SUPPORTED`.

- Server-side copy (`FSCTL_SRV_COPYCHUNK`, and cloning by
  `FSCTL_DUPLICATE_EXTENTS_TO_FILE`) is the service's `Copy` and `Clone`, the
  engine's clone ([RFC 17 §5.9](rfc-17-vfs.md#5.9%20Copy%20and%20clone)), so a copy made
  in Explorer between files of one namespace never crosses the network:
  - **copychunk is not atomic.** Each request runs as bounded chunks, each one
    small atomic clone, so only the current chunk's source range is frozen;
    the response reports the chunks and bytes written, which may be short of
    the request, and the client continues from there;
  - **duplicate-extents is atomic.** The whole range is one clone, answered
    only when done; one longer than `clone_max_len`
    ([RFC 13](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings),
    1 GiB by default) is `STATUS_INVALID_PARAMETER` (`ErrInvalid`), and the
    client copies the range itself;
  - a copy or clone whose source and destination are one file and whose
    ranges overlap **MUST** be `STATUS_INVALID_PARAMETER` (`ErrInvalid`) and
    change nothing;
  - a copy or clone between shares in different namespaces **MUST** be
    `STATUS_NOT_SUPPORTED` (`ErrCross` (`CrossNamespace`)) and change nothing, so the
    client falls back to reading and writing: no chunk can be adopted across
    namespaces, and shares get their own namespace by default, so an Explorer
    copy between two such shares goes through the client;
  - a write into the source or destination range of a running clone or chunk
    is held at the service until that clone or chunk ends and then runs
    ([RFC 17 §5.9](rfc-17-vfs.md#5.9%20Copy%20and%20clone)); the adapter sends
    an interim `STATUS_PENDING` from its own timer while the call waits
    ([RFC 20 §4.6](rfc-20-adapters.md#4.6%20Held%20requests)), and only if the write's own deadline passes
    first is it answered from `ErrDelay` as §16.5's clone row says. The same
    holds for a `SET_INFO` of the end of file, `FSCTL_SET_ZERO_DATA`, a copy
    or clone whose destination is such a range, and a delete or last `CLOSE`
    that would release a running clone's destination. The adapter counts each
    such wait against its connection's floors and the node's hold pool (§3.3),
    so the connection holds at most those floors plus what the pool lends it,
    whether the service or the adapter is holding each request; a Lost
    source run reads Lost at the
    destination, never zeros; a clone refused at admission leaves the
    destination's prior content, and one begun is resumed after a crash,
    never undone.
- Zeroing a range is `Deallocate`; asking which ranges hold data is `Seek`,
  answered from the engine's allocation, where a zero ref under a newer
  overwrite record counts as data
  ([RFC 17 §5.2](rfc-17-vfs.md#5.2%20Read)).
- Reparse-point codes are symlinks; set and delete are refused
  ([§12.4](#12.4%20Reparse%20points)); object-id codes return the derived
  128-bit file id of §9.1, never the `FileID`; the snapshot listing is
  [§15](#15.%20Previous%20Versions).
- Offloaded data transfer (ODX), resilient handles, compression, trim, integrity
  streams and shared virtual disks are refused `STATUS_NOT_SUPPORTED`.

[Appendix F](#Appendix%20F%20%E2%80%94%20control%20codes) lists every code
with its mapping and limits.

> decision: no ODX. An ODX copy is done with a token that stands for a range of
> a file: whoever holds it can read the range, and it outlives the open that
> made it, so it would need its own record, expiry and revocation at the
> primary. Copychunk and duplicate-extents give the same server-side copy
> within a namespace without one. Offer ODX when a workload shows copychunk limiting a copy that
> ODX would not.

## 11. Security descriptors

A Windows security descriptor holds a file's owner and group, its access
control list (DACL, the discretionary ACL: who may do what), and its system ACL
(SACL: which accesses are audited). Here it is RFC 7's one ACL, whose model and
evaluation are [RFC 19](rfc-19-authorization.md#2.%20The%20model)'s, spelled
through the one translation both adapters use
([RFC 19 §5.1](rfc-19-authorization.md#5.1%20One%20translation%2C%20two%20spellings)).
This section is that spelling.

**The parts.**

| Part | Model | To read | To write |
| --- | --- | --- | --- |
| owner SID | the File's `Owner` | read the ACL | change the owner, under [RFC 7 §7.4](rfc-7-namespace-metadata.md#7.4%20The%20identity%20arrives%20resolved)'s rules for the value |
| group SID | the File's `Group` | read the ACL | change the owner, under RFC 7 §7.4 |
| DACL | the access list and its flags | read the ACL | write the ACL |
| SACL | the audit list and its flags | `ACCESS_SYSTEM_SECURITY` | `ACCESS_SYSTEM_SECURITY`, and write the ACL in the call's ceiling |

- The rights are asked of the chokepoint through the open the request came on
  ([RFC 17 §4.6](rfc-17-vfs.md#4.6%20One%20chokepoint)), so the open's grant
  decides, on a query as on a set, as Windows' set-security does. A query for the
  owner or the group names `ACLAccess` in its `GetACL`, whether or not it asks for
  the DACL, so it asks read the ACL as one for the DACL does. It takes them from
  that read's `ACLView` ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)), and the
  list is left out of the answer when the DACL was not asked for. A query naming
  only a label, attribute or scope part names `ACLAccess` the same way and is
  answered a descriptor holding no part. A query whose security information names
  no part asks no right and makes no `GetACL`, and is answered the same
  descriptor. A query returns only the parts its
  security-information bits ask for, and never a label, attribute or scope
  part. A set changes only the parts its security-information bits name,
  whatever else the descriptor holds: its bytes must be a whole descriptor,
  which is checked first and refused even in a set naming no part, but what a set
  may carry (below) is asked of the named parts alone. A set naming no
  part asks no right, changes nothing and succeeds. A bit that names no part of
  any descriptor, `BACKUP_SECURITY_INFORMATION` among them, is ignored, so a set
  of such bits alone succeeds and stores nothing; the label, attribute and scope
  bits name parts, and a set of one is refused (below). The parts a set names
  change together, in one transaction, with `Mode`
  ([RFC 19 §4.3](rfc-19-authorization.md#4.3%20Setting%20mode%20and%20ACL)): one
  `SetAttr` through the open carries the owner and group in its attributes and
  the lists in its ACL set.

  > decision: the backup bit is ignored, where MS-SMB2 3.3.5.21.3 says a server
  > SHOULD refuse a set naming it through an open without `WRITE_DAC`,
  > `WRITE_OWNER` and `ACCESS_SYSTEM_SECURITY`. Each part a set names asks its own
  > right all the same, so nothing is changed without it. The cost: a backup tool
  > whose open lacks one of the three learns it part by part, not at once, and a
  > set naming that bit alone succeeds and stores nothing.
  > Overturned if one is seen to rely on the refusal.

- **A descriptor larger than the query's `OutputBufferLength`**, zero included,
  is `STATUS_BUFFER_TOO_SMALL` with the size needed, 4 bytes, as its error data
  (MS-SMB2 3.3.5.20.3; on 3.1.1 inside one error context whose `ErrorId` is 0),
  and no part of the descriptor is returned: Explorer's security tab asks with a
  small buffer to learn the size, and half a DACL would read as another DACL.
- **Owner and group SIDs** are RFC 18's principals
  ([RFC 18 §4.4](rfc-18-identity.md#4.4%20SIDs)), spelled as §16.3 says; a
  deleted one or a bare number is shown as the null SID `S-1-0-0`. On a set naming
  the owner or the group, one no principal holds, or one the descriptor does not
  carry, is `STATUS_INVALID_OWNER` or `STATUS_INVALID_PRIMARY_GROUP`; neither is
  ever ignored with the rest of the set applied. One the set does not name is not
  looked up.

  > decision: a set naming the group with no group in the descriptor is refused
  > as one naming the owner is. MS-FSA 2.1.5.17 refuses the absent owner and
  > says nothing of the group. The cost: a client that sets the group bit and
  > sends no group is refused. Overturned if a client is seen to send one.
- **The SACL is the ACL's audit list.** Reading or writing it needs
  `ACCESS_SYSTEM_SECURITY` on the open, which an open is granted only for a caller
  whose identity has `admin` set as it is made, never by the file's ACL, by ownership or by
  privilege alone
  ([RFC 19 §3.5](rfc-19-authorization.md#3.5%20Privilege%20and%20the%20system-security%20right)).
  A `CREATE` by anyone else that asks for it, or that creates a file from a
  `SecD` holding a SACL, is `STATUS_PRIVILEGE_NOT_HELD`. A query or a set of the
  SACL through an open not granted it is `STATUS_ACCESS_DENIED` (MS-SMB2
  3.3.5.21.3, MS-FSA 2.1.5.14 and 2.1.5.17). NFS gates the same entries by the
  same right ([RFC 21 §11.3](rfc-21-nfs.md#11.3%20Namespace)), so neither
  protocol is a way round the other. Audit entries never grant or deny; they
  select the access events the service emits
  ([RFC 19 §3.6](rfc-19-authorization.md#3.6%20Audit%20entries%20select%20events)).

  > decision: a refused `CREATE` is `STATUS_PRIVILEGE_NOT_HELD` whether it asks
  > for the right or sends a SACL, so one refusal has one status. MS-FSA
  > 2.1.5.1.1 says `STATUS_ACCESS_DENIED` for the first and nothing of the
  > second. Samba answers the first as here and the second
  > `STATUS_ACCESS_DENIED`. Overturned if a Windows server is seen to answer
  > otherwise.
- **A descriptor sent with a `CREATE`** (the `SecD` context) is the new file's
  ACL, owner and group, set under the same rules in the create's transaction,
  in place of the inherited ACL. It carries no security-information bits, so
  its parts are those it holds, a list being held when its present bit is set;
  a part it does not hold is the one the create
  would give, so a `SecD` without a SACL keeps the inherited audit list
  ([RFC 19 §4.4](rfc-19-authorization.md#4.4%20Inheritance)). A list it holds
  keeps the auto-inherited flag by the same rule as a set's, only when the
  descriptor carries that list's request bit too. An open of a file that is there
  ignores the context (MS-SMB2 3.3.5.9.2), and a `FILE_OPEN` or `FILE_OVERWRITE`,
  which makes no file, never reads it. Under a disposition that may make one, a
  refused descriptor has the one `Open` ask only for a file that is there: one
  found is opened as its disposition says, and keeps its own descriptor, and
  where there is none the refusal is the answer and no file is made. A
  `FILE_CREATE` is refused at once, since a file that is there refuses it too.

**Control bits.** The descriptor's control bits map to RFC 19's list flags
([§2.6](rfc-19-authorization.md#2.6%20ACL%20flags%2C%20null%20and%20empty)):

| List flag | DACL | SACL |
| --- | --- | --- |
| protected | `SE_DACL_PROTECTED` | `SE_SACL_PROTECTED` |
| auto-inherited | `SE_DACL_AUTO_INHERITED` | `SE_SACL_AUTO_INHERITED` |
| defaulted | `SE_DACL_DEFAULTED` | `SE_SACL_DEFAULTED` |

`SE_DACL_PRESENT` with no DACL is the null list, stored as allow `EVERYONE@`
every right and read back so, and `SE_SACL_PRESENT` with no SACL is the empty
audit list. A query answers every list it was asked for with its present bit
set, a file with no audit entries included, as Samba does to match Windows. An
empty access list is answered as a DACL holding no entry, never as no DACL. A
set whose security information names a list and whose descriptor clears that
list's present bit is `STATUS_INVALID_SECURITY_DESCR`, and is never read as the
null list. The protected
flag of a list is its descriptor's
control bit, set or clear, for a list the set names. The protected and
unprotected security-information bits (`PROTECTED_DACL_SECURITY_INFORMATION`
and its siblings) are an API's, which the client turns into that control bit;
they are not among the bits a set request carries (MS-SMB2 2.2.39).

> decision: a set naming a list whose present bit is clear is refused.
> MS-FSA 2.1.5.17 names no such refusal, and Samba's stored-ACL module
> (`vfs_acl_common`) accepts the set and marks the list present, so an absent
> DACL becomes the null one, which grants everyone everything. The cost: a tool
> that sends such a set to clear a list is refused. Overturned if a client is
> seen to send one.

**No inheritance is computed at a set.** A set stores the entries it was sent,
under the rules below, inherited flags included, and adds none from a parent,
whatever its control bits ask. It may carry `SE_DACL_AUTO_INHERIT_REQ` or `SE_SACL_AUTO_INHERIT_REQ`,
which decides one thing: a list keeps its auto-inherited flag when the
descriptor carries both that flag and the list's request bit, and has it cleared
otherwise. The request bit itself is never stored, so no query returns it.

> decision: the server computes no inheritance at a set. MS-FSA 2.1.5.17 sets
> the file's descriptor to the one sent, smbtorture's `smb2.acls.INHERITFLAGS`
> sets a file's DACL with the request under a directory holding an inheritable
> entry and reads back only what it sent, and propagating a change down a tree is
> already the client's
> ([RFC 19 §4.4](rfc-19-authorization.md#4.4%20Inheritance)). The cost: a
> client counting on the server to compute inheritance gets its entries as sent,
> though MS-DTYP 2.4.6 describes the request bit as a DACL "to be computed
> through inheritance". Overturned if a Windows server is shown to add the
> parent's entries at such a set.

**Entries.**

- Allow, deny, audit and alarm entries of the basic forms are RFC 19's kinds
  ([§2.2](rfc-19-authorization.md#2.2%20Entry%20kinds)). The DACL holds allow
  and deny; the SACL holds audit and alarm.
- Masks are entry rights after the generic mapping (§6.1). Each right is the SMB
  right of the same bit
  ([RFC 19 §2.4](rfc-19-authorization.md#2.4%20Rights)):

  | Right | SMB name (on a directory) |
  | --- | --- |
  | read data | `FILE_READ_DATA` (`FILE_LIST_DIRECTORY`) |
  | write data | `FILE_WRITE_DATA` (`FILE_ADD_FILE`) |
  | append | `FILE_APPEND_DATA` (`FILE_ADD_SUBDIRECTORY`) |
  | read / write extended attributes | `FILE_READ_EA`, `FILE_WRITE_EA` |
  | execute | `FILE_EXECUTE` (`FILE_TRAVERSE`) |
  | delete a child | `FILE_DELETE_CHILD` |
  | read / write attributes | `FILE_READ_ATTRIBUTES`, `FILE_WRITE_ATTRIBUTES` |
  | delete, read the ACL, write the ACL, change the owner, synchronize | `DELETE`, `READ_CONTROL`, `WRITE_DAC`, `WRITE_OWNER`, `SYNCHRONIZE` |
  | system security; the maximal flag | `ACCESS_SYSTEM_SECURITY`; `MAXIMUM_ALLOWED` |

- Flags map by name
  ([RFC 19 §2.5](rfc-19-authorization.md#2.5%20Entry%20flags)), never by bit:

  | Entry flag | SMB bit |
  | --- | --- |
  | file inherit | `0x01` (`OI`) |
  | directory inherit | `0x02` (`CI`) |
  | no propagate | `0x04` (`NP`) |
  | inherit only | `0x08` (`IO`) |
  | inherited | `0x10` |
  | successful access | `0x40` |
  | failed access | `0x80` |

- Order is kept ([RFC 19 §2.7](rfc-19-authorization.md#2.7%20Order)). An
  explicit entry after an inherited one is stored where it was sent.

**Owner and group entries.** Windows has no word for "whoever owns this file".
It names the current owner's account directly, and uses CREATOR OWNER,
inherit-only, for future children. The translation keeps `OWNER@` and a named
owner entry apart this way:

- **Read.** An effective `OWNER@` entry with no inherit flags is spelled with the
  owner's SID. An inherit-only `OWNER@` entry is spelled CREATOR OWNER. An
  `OWNER@` entry both effective and inheritable is spelled as two: the owner's
  SID with no inherit flags, then CREATOR OWNER inherit-only with the inherit
  flags. `GROUP@` likewise, with the group's SID and CREATOR GROUP.
- **Write.** Entries naming the null SID are left out first
  ([RFC 19 §5.2](rfc-19-authorization.md#5.2%20Principals%20on%20the%20wire)).
  Every fold of a SID into `OWNER@` or `GROUP@`, here and in the two items below,
  is the store's, in the set's transaction, against the owner and group the file has after the set
  (`ACLFoldOwner`,
  [RFC 7 §2.6](rfc-7-namespace-metadata.md#2.6%20ACL%2C%20and%20how%20it%20agrees%20with%20the%20mode)):
  the adapter reads neither before a set.
  Next, a **pair** is folded into one entry: two adjacent entries of the same
  kind and mask, and the same flags but the inherit flags, the first naming the
  SID that will be the file's owner after the set with no inherit flags, the
  second naming CREATOR OWNER, inherit-only, are stored as one `OWNER@` entry
  carrying the second's inherit flags without inherit-only. The group's SID
  followed by CREATOR GROUP folds to `GROUP@` alike. The inherit flags here are
  file inherit, directory inherit, no propagate and inherit-only, and at least
  one of the first two is set on the second entry. Then an **allow** with no
  inherit flags naming the owner's SID is stored as `OWNER@`, and one naming the
  group's SID as `GROUP@`. A deny naming the owner's or group's SID stays a
  named deny. Every other entry is stored with the principal it names.
- **One principal as owner and group**, as a user with no group has
  ([RFC 7 §2.4](rfc-7-namespace-metadata.md#2.4%20Attributes%2C%20and%20who%20writes%20them)).
  Both entries are spelled with one SID, so after the fold each allow with no
  inherit flags naming it is taken in order: as `OWNER@` if the list holds no
  effective `OWNER@` allow yet, else as `GROUP@` if it holds no effective
  `GROUP@` allow yet, else as `OWNER@`. So 0750 comes back as 0750.
- **An owner or a group no caller matches.** No caller is an owner that is a
  group, root's and anonymous's included, any other well-known principal but root
  and anonymous, a deleted principal or a bare number, and none is in a group
  that is one of the last three, root's and anonymous's groups aside. On a read,
  the effective `OWNER@` or `GROUP@` entry of such a file is spelled with the
  null SID, since the SID of Administrators there would show a grant its members
  do not have. On a write, that owner's or group's SID is
  never taken for `OWNER@` or `GROUP@`, in a pair or alone: the entry stays
  named. Stored as `OWNER@`, an allow for Administrators on a file
  Administrators owns would match nobody, and the grant would be lost with a
  success.

The fold changes no decision. On the file both forms grant the owner the same
rights, and below it CREATOR OWNER's copy names `OWNER@`
([RFC 19 §4.4](rfc-19-authorization.md#4.4%20Inheritance)), as the folded
entry's does. The NFS spelling folds the same pair
([RFC 21 §11.3](rfc-21-nfs.md#11.3%20Namespace)).

**What a read and a write back keep.** Writing back unchanged a descriptor just
read, both lists, **MUST** leave every caller granted the same rights on the
file, the same accesses audited, and every file later created below it deciding
the same, until the file's owner, group, mode or ACL next changes. The stored
entries and `Mode` may differ: a named allow for the owner comes back as
`OWNER@`, a `deny GROUP@` comes back named, which can turn a `Mode` of 0604 into
0644, and an inherit-only `OWNER@` comes back as CREATOR OWNER. A write back
without a list's request bit also clears its auto-inherited flag. Four limits:

- a file with no stored ACL gains one, so its owner keeps only the implicit
  rights
  [RFC 19 §3.1](rfc-19-authorization.md#3.1%20One%20request%2C%20in%20order)
  gives beside a stored ACL;
- an inheritable entry spelled with the null SID is left out, so a file later
  created below the directory that would inherit no other effective access entry
  takes the access its create's mode implies
  ([RFC 19 §4.4](rfc-19-authorization.md#4.4%20Inheritance)), which can be wider
  than what that entry left it;
- a privileged caller's execute, which RFC 19 §3.1 gives only where some entry
  grants it, is lost when every entry granting it matched no caller and was
  left out;
- a deleted or bare-number owner or group is read as the null SID, which a set
  of the owner or group refuses (`STATUS_INVALID_OWNER`, `STATUS_INVALID_PRIMARY_GROUP`), so a
  write back naming that part changes nothing.

> decision: an effective allow naming the owner's SID is stored as `OWNER@`.
> Without it, every Explorer edit of a file with a mode-derived ACL turns the
> owner's entry into a named entry for alice, which a later `chmod 750` limits to
> the group bits and a `chown` leaves granting alice. The cost: an allow a
> Windows user meant for alice personally follows the file to its next owner.
> Denies outside a pair are left named, so a deny written for alice keeps denying
> alice after a `chown`; the cost there is that the mode-implied `deny OWNER@` of
> a rare mode such as 0044 comes back as a named deny, which no longer denies a
> new owner. Where one principal is both owner and group, a second allow naming
> it is stored as `GROUP@`, so after a `chgrp` every member of the new group holds
> what was meant for that principal.
> Overturned if a workload is shown to `chown` or `chgrp` files whose Windows ACLs
> name the old owner and expect that owner alone to keep access.

**What a set may carry.** A set the model cannot hold is refused whole and
nothing is stored ([RFC 19 §2.8](rfc-19-authorization.md#2.8%20What%20a%20stored%20ACL%20may%20hold)).
But for the first row, each asks about the parts the set names alone:

| Descriptor content | Answer |
| --- | --- |
| bytes that are no self-relative descriptor: an offset or a size past the buffer, a descriptor's or a SID's revision other than 1, a list's other than 2, 3 or 4, a SID cut short | `STATUS_INVALID_SECURITY_DESCR` |
| object entries (`ACCESS_ALLOWED_OBJECT_ACE` and its siblings) | `STATUS_INVALID_SECURITY_DESCR` |
| callback (conditional) entries, allow, deny or audit | `STATUS_INVALID_SECURITY_DESCR` |
| mandatory-label, resource-attribute and scoped-policy entries, and the label, attribute and scope security-information parts | a query returns none; a set carrying any is `STATUS_INVALID_SECURITY_DESCR` |
| an entry kind or revision the model does not hold; an audit entry in the DACL or an allow in the SACL | `STATUS_INVALID_SECURITY_DESCR` |
| a list the security information names, its present bit clear in the descriptor (above) | `STATUS_INVALID_SECURITY_DESCR` |
| everything else RFC 19 §2.8 refuses: a list over its limit, a generic bit left in a mask, an entry naming a SID no principal holds, an entry, of any kind, naming a well-known principal with no row in [RFC 18 §2.1](rfc-18-identity.md#2.1%20Kinds%20and%20well-known%20principals)'s table | `STATUS_INVALID_SECURITY_DESCR` |
| in a set naming the owner or the group, a SID no principal holds or one the descriptor does not carry (above) | `STATUS_INVALID_OWNER`, `STATUS_INVALID_PRIMARY_GROUP` |

> decision: a list of revision 3 is taken as one of 2 or 4 is. MS-DTYP 2.4.5 has
> those two alone on the wire, but `smbcacls` writes 3 in a list it builds anew,
> as `--set` does, and Windows' own headers name it. The cost: none, since the entries say what a list
> holds, whatever its revision. Overturned if a client means something else by it.

> decision: an unsupported entry fails the whole set rather than being skipped.
> Skipping a callback deny grants what it denied; skipping an allow quietly
> withdraws a grant. Both look like success to the client. Overturned only by
> supporting the kind; a tool that sets one is told so, and can fall back.

> decision: claim-based access control is not supported. A conditional entry
> that tests a user's or device's directory claims is refused with the other
> callback entries above, and no identity carries claims
> ([RFC 18](rfc-18-identity.md)). The cost: WPTS's `BVT_CBAC_*` tests fail
> (§18). Support it when a deployment needs claim-based access, or once RFC 18
> carries directory claims.

**Who may read and change a descriptor** is the chokepoint's decision, not the
adapter's: the file's owner holds `READ_CONTROL` and `WRITE_DAC` whatever the
DACL denies, unless an entry for owner rights applies, so an owner can always
repair a DACL that locks it out
([RFC 19 §3.1](rfc-19-authorization.md#3.1%20One%20request%2C%20in%20order),
step 5). An open asking `MAXIMUM_ALLOWED`
([RFC 19 §3.4](rfc-19-authorization.md#3.4%20Maximal%20access%20and%20an%20open%27s%20grant))
passes it as `vfs.MaximumAllowed` in `OpenRequest.Access`, beside the rights
the client named, with the directory the open resolved through, as for
`DELETE` at open (§6.1). The service resolves it: the open is granted `G`,
computed with the open's privilege when it asks backup intent
([RFC 19 §3.5](rfc-19-authorization.md#3.5%20Privilege%20and%20the%20system-security%20right)),
and is refused `ErrAccess` when `G` is empty or a right named beside it lies
outside `G`; the adapter resolves nothing before the call. The `MxAc` create
context is `OpenResult.MaximalAccess`, which the service answers from
`Files.Granted` with every right as `want` and without the open's privilege,
so the `DELETE` granted through the parent is in the answer
([RFC 17 §5.3](rfc-17-vfs.md#5.3%20Open%20and%20close)); a tree's
`MaximalAccess` is `Root`'s (§5.1).

**Setting the owner or group** follows
[RFC 7 §7.4](rfc-7-namespace-metadata.md#7.4%20The%20identity%20arrives%20resolved):
only a privileged caller may set the owner to another principal, and over SMB
only through a handle opened with backup or restore intent; an unprivileged
caller may set it only to itself, and only with `WRITE_OWNER`, which an ACL
grants and which is not a privilege; the owner, or a caller with that right,
may set the group only to one it is a member of; anything else is `ErrPerm`,
`STATUS_ACCESS_DENIED`.

**The backup and restore privileges are the one privileged flag.** Which
callers hold it is
[RFC 18 §6.5](rfc-18-identity.md#6.5%20What%20the%20proof%20proved%3A%20authenticated%2C%20admin%2C%20privileged)'s,
and what it lets a decision grant is
[RFC 19 §3.5](rfc-19-authorization.md#3.5%20Privilege%20and%20the%20system-security%20right)'s.
On the wire: take-ownership is not among them — it is the `WRITE_OWNER` right,
decided by the DACL; `SMBCaps`, which every SMB request states, leaves `PrivilegeOnEveryCall` unset
([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)), a `CREATE` with `FILE_OPEN_FOR_BACKUP_INTENT` sets
`OpenRequest.Backup` (§16.4), and the service marks the open privileged when its
caller is, so every later request through the handle that `CREATE` made carries
that privilege; every request of the session through any other handle is
decided as anyone's is; and `MaximalAccess` and the `MxAc` context are computed
without the flag, even on an intent handle. So a backup tool in backup mode
reads and restores files their DACLs would refuse it, and `robocopy /B /SECFIX`
restores owner, group and DACL alike.

**A request through a handle uses the handle's grant.** A security descriptor
query or set, a rename, an EA set or removal (§9.5) and a delete, a delete on close's
included (§13), through a FileId pass the open to the service as the `Target`'s
`Open` (an `OpenRef`, [RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)), so the
access the open was granted — the privileged flag of an intent handle, and the
`DELETE` granted at open through the parent (§6.1) — applies, and is not
re-checked against the file. A rename still checks, at the rename, that the
caller may add an entry to the target directory (MS-FSA 2.1.5.14.11).

> decision: privilege needs backup or restore intent over SMB, as Windows
> servers apply their backup and restore privileges, and then covers every
> request through the intent handle. Granting it to every open of an `admin`
> session would let a helpdesk group made `admin` for a backup tool's backup
> mode bypass every DACL in Explorer, and a deny-write protecting a template
> would stop no overwrite. The cost: an `admin` who wants the bypass must ask
> for it, as on Windows. Revisit only if a supported backup tool is shown to
> omit the intent flag.

> decision: setting the owner to another principal is narrower over SMB than
> on Windows, and fails closed. Windows reads `SeRestorePrivilege` from the
> caller's token when the owner is set, whatever the open's intent, and its
> take-ownership privilege grants `WRITE_OWNER` in the access check; here an
> `admin` sets another owner only through an intent handle, and the
> take-ownership privilege does not exist. So an administrator's
> `icacls /setowner` without backup intent, or taking ownership of a file
> whose DACL excludes the administrator, is `STATUS_ACCESS_DENIED`. The
> reasoning above is about bypassing the DACL at open; for the owner it is
> only that one rule is simpler to audit than two. Overturn when an
> administrator's `icacls /setowner` or take-ownership case is reported
> failing.

## 12. Names

A stored name is bytes, shared by NFS and SMB; SMB carries UTF-16 and reserves
some characters. This section says how a stored name looks on Windows.

### 12.1 Streams

A Windows file can carry named alternate data streams beside its main content.

- A path component `name:stream` or `name:stream:$DATA` opens the named stream
  (RFC 7's `Stream` file); `name::$DATA` and `name` open the file.
- Any other type after the second colon is `STATUS_OBJECT_NAME_INVALID`; the
  type `$DATA` is matched without case.
- A path is split at `\` into components, and a component at the wire's `:`,
  before any private-use character is mapped back (§12.3), so U+F022 never
  separates a stream. A component ending in `:`, and a stream or type on any
  component but the last, are `STATUS_OBJECT_NAME_INVALID`.
- Stream names compare without case on every share, folded unit for unit by
  the share's upcase table, or on a case-sensitive share by the first table
  [RFC 7 §3.3](rfc-7-namespace-metadata.md#3.3%20Case) names.
- `FileStreamInformation` lists `::$DATA` (files only) and `:name:$DATA` for
  each stream.
- A named stream is not deleted on its own. `FILE_DELETE_ON_CLOSE` on a
  stream's `CREATE` asking `DELETE` is `STATUS_NOT_SUPPORTED`, answered from
  the request before open state is called; without `DELETE` it is answered as
  on any file. `FileDispositionInformation` or `FileDispositionInformationEx`
  through a stream's open that holds no `DELETE` is refused by the adapter, as
  on any file. Through one that does it is one `SetAttr` through that open, which
  the service refuses as
  [RFC 17 §5.4](rfc-17-vfs.md#5.4%20Remove%20and%20rename) says. That
  `ErrInvalid` is answered `STATUS_NOT_SUPPORTED` (§16.5), not as a malformed
  request, since the request is valid and declined, as an open by file ID is
  (§16.3).
- A named stream is not renamed. `FileRenameInformation` through a stream's
  open that holds no `DELETE` is refused by the adapter, as on any file. Through
  one that does it is one `Rename` with that open as `from.Open`, which the
  service refuses `ErrInvalid`, answered `STATUS_NOT_SUPPORTED` (§16.5;
  [RFC 17 §5.4](rfc-17-vfs.md#5.4%20Remove%20and%20rename)). A rename
  target is parsed by the rules above, by the code that parses a `CREATE`'s
  path, so `b::$DATA` is `b`. One whose target
  starts with `:` or names a stream never reaches `Rename`: it is
  `STATUS_NOT_SUPPORTED` from the request alone, whatever the open holds, so
  the caller does not learn whether the target exists. No service call renames a
  stream: `Rename` moves an entry
  ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations),
  [RFC 7 §5.3](rfc-7-namespace-metadata.md#5.3%20Rename%20moves%20an%20entry%20and%20nothing%20else)),
  and a stream has no entry
  ([RFC 7 §2.7](rfc-7-namespace-metadata.md#2.7%20Extended%20attributes%20and%20named%20streams)).
  A rename of a file one of whose streams is open sharing delete is granted,
  where Windows answers `STATUS_ACCESS_DENIED`; a stream open that does not
  share delete refuses the base file's open asking `DELETE`, so the rename is
  never reached ([RFC 14 §6](rfc-14-open-state.md#6.%20A%20deny%20mode%20is%20checked%20at%20open)).

  > decision: a named stream is not renamed. MS-FSA renames one within its
  > file, and the default stream to a named one, leaving an empty default
  > (MS-FSA 2.1.5.15.12.1), and Windows does both. The cost: smbtorture
  > `smb2.streams.names`, `smb2.streams.rename` and `smb2.streams.rename2`,
  > which the SMB adapter passes today, fail (§18). Allow it once the service
  > can rename a stream.

### 12.2 Case

Case rules are the share's ([RFC 7 §3.3](rfc-7-namespace-metadata.md#3.3%20Case)).
SMB adds no folding of its own. The SMB 3.1.1 POSIX extensions are not offered,
so an SMB client cannot ask for case-sensitive lookup on a case-insensitive
share.

**A pattern with no wildcard.** A `QUERY_DIRECTORY` whose non-empty pattern
holds none of `*`, `?`, `<`, `>` and `"` asks for one name, as Windows does to
probe for a file. It is answered by one
[`LookupEntry`](rfc-17-vfs.md#3.5%20What%20each%20method%20calls) of that name,
unmapped as any name is (§12.3), rather than by a scan of the directory: the
entry the scan would have matched, under its stored spelling, with the listing's
access check and
[RFC 19 §3.7](rfc-19-authorization.md#3.7%20Listings%20hide%20what%20the%20caller%20cannot%20read)'s
filter. A first query that finds nothing, by `LookupEntry` or by a scan, answers
`STATUS_NO_SUCH_FILE`, not the `STATUS_OBJECT_NAME_NOT_FOUND` of §16.5's
`ErrNotFound` (MS-FSA 2.1.5.6.3). A later query that finds nothing more, a restarted one
included, answers `STATUS_NO_MORE_FILES`.
On the first query of an enumeration an empty pattern is `*`. A later query
keeps the pattern the enumeration has, and takes a new one only when it
restarts the scan (MS-FSA 2.1.5.6.3). `.` and `..`, which no directory stores, are answered
as a scan answers them. On either path, a FileId whose granted access lacks
`FILE_LIST_DIRECTORY` is `STATUS_ACCESS_DENIED`. A scan reads the directory a
page at a time, and charges what a page's entries take before it reads them
([RFC 24 §3.3](rfc-24-resources.md#3.3%20Reply%3A%20charged%20before%20the%20call%2C%20and%20the%20call%20waits)).

**A pattern with a wildcard** is matched by the adapter against each name as
SMB shows it (§12.3), both folded by the share's rule, `Capabilities.Fold`
([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)); the adapter has no upcase
table of its own.

**`.` and `..`** are read apart from the listing: `.` is the `GetAttr` of the
directory and `..` the `Lookup` of `..` in it, which at the share's root is the
root itself. Both change nothing and fill entries of the reply, so
[RFC 20 §4.3](rfc-20-adapters.md#4.3%20A%20handler%20makes%20at%20most%20one%20mutating%20call)
allows them. `..` is left out for a caller its `Lookup` refuses `ErrAccess`,
one who may list the directory and not traverse it, as over NFSv3
([RFC 21 Appendix D](rfc-21-nfs.md#Appendix%20D%20%E2%80%94%20requests%20and%20the%20service%20calls%20they%20make)).

A pattern with a wildcard matches either as `.` (MS-FSA 2.1.5.6.3).

> decision: `ReadDir` does not return `.` and `..`. Returning them would give
> every protocol two entries that have no cursor, and NFSv4 lists neither.
> Overturned if the two reads show in a profile of small listings.

**What a reply holds.** An enumeration belongs to its open, and queries of one
open take turns, so each entry is answered once. `SMB2_RESTART_SCANS` and
`SMB2_REOPEN` both start it over; `SMB2_INDEX_SPECIFIED` and `FileIndex` are
ignored, as Windows ignores them. A reply holds as many whole entries as the
client's buffer takes, and ends sooner once the entries it keeps are charged 8 MiB
([RFC 24 §3.3](rfc-24-resources.md#3.3%20Reply%3A%20charged%20before%20the%20call%2C%20and%20the%20call%20waits)):
the next query goes on from there. A query whose time runs out answers what it has
found, and is refused `STATUS_INSUFFICIENT_RESOURCES` with nothing found. A query
that is refused leaves the enumeration where it was.
In a directory removed under its open there is no file to list, though the open
still stands. An entry of a file whose attributes the caller may not read, one who
may list the directory and not traverse it, has its name, its number and its type,
a directory's or a symlink's `FileAttributes` bit and the symlink's tag, with no
size, no time and no marker: not `NORMAL` either, which tells of a file that has
none (§16.3). A page of the directory that cannot be read ends a reply that holds
entries already, and the next query starts at it.

> decision: a buffer that takes an entry's fixed part and not the whole of the
> first entry is `STATUS_INFO_LENGTH_MISMATCH`, as Samba answers it. MS-FSA
> 2.1.5.6.3 cuts the name and answers `STATUS_BUFFER_OVERFLOW`, which MS-SMB2
> 3.3.4.4 sends as an error with no entry, so its client could not go on past
> that entry. Overturned if a capture of Windows shows the cut name sent.

### 12.3 Names SMB cannot carry

A stored name is bytes ([RFC 7 §3.2](rfc-7-namespace-metadata.md#3.2%20A%20name%20is%20bytes%2C%20and%20it%20is%20validated%20at%20the%20boundary));
SMB carries UTF-16. The share's name rule is `Capabilities.Names`
([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)). Three cases:

1. **Valid UTF-8 with no character Windows reserves**: converted both ways.
2. **Valid UTF-8 containing a reserved character** — a control character, one of
   `" * : < > ? \ |`, or a trailing space or period — is shown with each such
   character replaced by its private-use code point
   ([Appendix B](#Appendix%20B%20%E2%80%94%20private-use%20mapping)); an SMB
   name containing those code points is converted back, U+F028 and U+F029 only
   in the run of spaces and periods, spelled or not, that ends the name:
   anywhere else they are ordinary characters, so two names never reach one
   file through them. A stored name that already contains a code point this
   would convert is treated as case 3.
3. **Not valid UTF-8**, or a name case 2 cannot round-trip: **hidden** from SMB.
   It is not listed, cannot be opened by name, and a directory holding only such
   names is not empty to `Unlink` (`STATUS_DIRECTORY_NOT_EMPTY`).

A UTF-16 name with an unpaired surrogate is `STATUS_OBJECT_NAME_INVALID`.

**Names SMB refuses to create.** A path component is split into its base
name, stream name and stream type (§12.1) before these checks, which apply to
the base name and the stream name; the device-name check applies to the base
name alone, since NTFS allows a stream named `CON` and Windows reaches it
through its file's path. A name an SMB client sends to create or rename
to **MUST** be refused with `STATUS_OBJECT_NAME_INVALID` when it contains a
character MS-FSCC 2.1.5.2 forbids in a component — a control character or one
of `" * / : < > ? \ |` — or when it is a reserved device name, from the one
list [RFC 7 §3.8](rfc-7-namespace-metadata.md#3.8%20Names%20every%20protocol%20of%20a%20share%20can%20use)
keeps: `CON`, `PRN`, `AUX`, `NUL`, `COM0`–`COM9` or `LPT0`–`LPT9`, compared
without case, alone or followed by a period and anything (`con.txt`); the list also holds
`CONIN$`, `CONOUT$`, `COM¹` to `COM³` and `LPT¹` to `LPT³`, and spaces before the period
(`CON .txt`) change nothing. Windows clients cannot
open such a name through their own path parsing, so one made over SMB would
be a file its own creator cannot reach. A name holding the private-use code
points of Appendix B is not refused. **On a `posix` share** it is case 2's
spelling of a reserved character, and is stored with that character. **On a
`windows` share**, whose rule stores a reserved character given by a call that
states `SpellsReservedNames` in this spelling and refuses it from one that does not
([RFC 7 §3.8](rfc-7-namespace-metadata.md#3.8%20Names%20every%20protocol%20of%20a%20share%20can%20use)),
cases 2 and 3's mapping is not applied: such a name, like any holding the
private-use code points U+F001–U+F07F, is stored and shown with the code points
themselves, as a Windows server stores them, so a Mac saving
`Q3: draft.docx` creates `Q3` U+F022 ` draft.docx` and sees it again; no stored
name there can hold a reserved character to map. On a `posix` share a device
name made over NFS is listed and openable over SMB, since refusing it there
would hide a file another protocol made under a valid name. There only
Appendix B's code points, up to U+F029, spell a reserved character; U+F02A to
U+F07F are ordinary characters. A trailing space or period an SMB client sends
is stored on a `posix` share, which makes no promise across protocols, though a
Windows client then cannot open the name; on a `windows` share RFC 7 §3.8
refuses it.

Example, on a `posix` share: build01 creates `a:b` over NFS; alice-pc sees it with the colon shown
as U+F022 and can open it. A name in a legacy 8-bit encoding is not shown on
alice-pc at all. On a `windows` share the same create stores `a` U+F022 `b`,
which build01 then lists too.

> decision: hide rather than escape. Any escape of arbitrary bytes into UTF-16
> loses bytes or collides with a name someone could type, and RFC 7 forbids
> rewriting a name; a hidden name aliases nothing. The cost is files a Windows
> user cannot see. The private-use mapping is the exception: it is reversible,
> and SMB clients on other platforms already use it. Revisit when a
> mixed-protocol share is shown to hold names in a legacy encoding; the answer
> then is a per-share character set, not an escape.

### 12.4 Reparse points

A reparse point is how Windows marks a symlink or a junction (a directory
link).

- Every RFC 7 `Symlink` is shown as `IO_REPARSE_TAG_SYMLINK`. A junction would
  be `IO_REPARSE_TAG_MOUNT_POINT`, but a `Symlink` stores only its target and
  no call creates a junction, so none is reported until a call does.
- **A target is translated, both ways.** A stored target is a POSIX path. In a
  symlink reparse buffer and in the symlink error response, every `/` **MUST**
  be shown as `\`, each component spelled as §12.3 spells names, and
  `SYMLINK_FLAG_RELATIVE` **MUST** be set exactly when the stored target does
  not begin with `/`. `SET_REPARSE_POINT` and `DELETE_REPARSE_POINT` are
  `STATUS_NOT_SUPPORTED` until a call turns a file into a symlink and back
  (Appendix G); once one does, a target set over SMB is stored with `\` turned
  to `/`; one that is absolute in Windows terms (a drive letter, or `\??\`) is
  stored as given and resolves nowhere over NFS. A target with a component
  case 3 would hide is refused, on query and to a `CREATE` the link stops, with
  `STATUS_IO_REPARSE_DATA_INVALID`, never shown altered. So is a target longer
  than a reparse buffer's 16-bit length holds twice, 16,380 UTF-16 code units
  (MS-FSCC 2.1.2.4).
- The server does not follow symlinks for the client: a link is always
  returned to the client to resolve.

> decision: symlinks are translated, not followed server-side. A Windows
> client resolves a symlink found on a share only if its local policy allows
> remote-to-remote links, which is off by default, so a mixed-protocol share's
> NFS-made links do not resolve for Windows clients left at their defaults.
> Following links on the server instead would let a link point outside the
> share, or across shares, past the share's admission, and would show Windows
> a file where NFS sees a link. The ceiling is Windows clients' own setting.
> Revisit, with resolution confined to the share, when a mixed-protocol
> workload needs NFS-made links followed by default Windows clients.
- Opening one without `FILE_OPEN_REPARSE_POINT` returns
  `STATUS_STOPPED_ON_SYMLINK` with the symlink error response (MS-SMB2
  2.2.2.2.1), and the client resolves it. The service refuses the open
  (`OpenRequest.RefuseSymlink`, §6.1) and answers the link's `File` beside the
  refusal, so the handler reads the target from the call that met the link.
- **So does one in the middle of a `CREATE`'s path**, with that option or
  without it (MS-SMB2 3.3.5.9). The adapter resolves a path one `Lookup` a
  component, and judges each but the last by the `File` its `Lookup` answered: a
  directory is walked, a symlink stops the walk with its own target, and any
  other type is `STATUS_OBJECT_PATH_NOT_FOUND`, as a missing one is (MS-FSA
  2.1.5.1). A rename target's path is walked the same, but a symlink in it is
  `STATUS_OBJECT_PATH_NOT_FOUND` too.

  > decision: MS-FSA 2.1.5.15.12 answers a rename with the status of opening the
  > target's directory, `STATUS_STOPPED_ON_SYMLINK` there. Only a `CREATE`'s
  > reply carries the link's target, so that status would tell a client to follow
  > a link it is not shown. Overturned by a client shown to handle it.
- Other tags are refused ([RFC 7 §2.1](rfc-7-namespace-metadata.md#2.1%20File)).
- `GET_REPARSE_POINT` on a file that is no reparse point is
  `STATUS_NOT_A_REPARSE_POINT`, and with an output buffer smaller than the
  reparse header `STATUS_BUFFER_TOO_SMALL` (MS-FSA 2.1.5.10.14), with the
  header's 8 bytes as the size needed in its error data (MS-SMB2 2.2.2.2). A buffer that
  holds the header and not the whole reply gets what fits,
  `STATUS_BUFFER_OVERFLOW` (MS-FSCC 2.3.28; MS-SMB2 3.3.5.15).

## 13. Rename and delete with open handles

Windows refuses to rename or delete a file in use in ways NFS does not. RFC 14
checks MS-FSA's rules at the primary, so they hold whichever protocol has the
file open. `SMBCaps`, which every SMB request states, sets `OpenFilesKeepNames`
([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)), which asks the two refusals below that NFS does not
make: a replace of an open target, and a rename or delete of a directory with an
open inside it.

- `FileRenameInformation` carries a path from the share root, resolved like a
  `CREATE`'s. `FileLinkInformation` carries one too, with or without a backslash
  before it: MS-FSA refuses the backslash in a rename alone, and Samba's client
  sends one in a link.
- The renaming open needs `DELETE` access, which every other open of the file
  must have shared.
- With `ReplaceIfExists`, a target that is open by anyone is
  `STATUS_ACCESS_DENIED`; without it, an existing target is
  `STATUS_OBJECT_NAME_COLLISION`. A rename over a directory, and one of a
  directory over anything, is `STATUS_ACCESS_DENIED` with it.

  > decision: MS-FSA 2.1.5.15.12 lets a directory replace a file, and refuses a
  > directory as the target; the service, as POSIX has it, does the reverse for an
  > empty directory. The adapter asks it to replace nothing for a directory, so
  > both are refused. Overturned by a client that puts a directory in a file's
  > place in one rename.

  > decision: a rename onto another name of the same file succeeds and changes
  > nothing with `ReplaceIfExists`, the name the open answers included, and is
  > `STATUS_OBJECT_NAME_COLLISION` without it, as the service's `Rename` has it.
  > MS-FSA removes the old name in both. The cost: a client that merges two links
  > of a file by a rename keeps both names. Overturned by a client seen to rely on
  > it.
- A link asks no right of its open. An open of a directory is refused
  `STATUS_FILE_IS_A_DIRECTORY` before the call, and a file with no name left
  `STATUS_ACCESS_DENIED` (MS-FSA 2.1.5.15.7).

  > decision: a link to a name that is taken is `STATUS_OBJECT_NAME_COLLISION`
  > with `ReplaceIfExists` too, where MS-FSA replaces it. The service's `Link`
  > replaces nothing, and an unlink before it would be a second change in one
  > request ([RFC 20 §4.3](rfc-20-adapters.md#4.3%20A%20handler%20makes%20at%20most%20one%20mutating%20call)),
  > which could take the name and give nothing back. Overturned by a client that
  > sets it.

  > decision: a link of a file marked for deletion succeeds, and so does one
  > through a named stream's open, where MS-FSA 2.1.5.15.7 refuses both: the
  > service's `Link` is told of no open. The cost: a file marked for deletion
  > lives on under the new name after its last close, and a link asked of a
  > stream names the whole file. Overturned by a client seen to need either
  > refusal, once `Link` takes the open as `Rename` does.
- A directory with an open file or directory directly inside it cannot be
  renamed or deleted. RFC 14 refuses it with `ErrShareViolation`
  ([RFC 14 §9.5](rfc-14-open-state.md#9.5%20Open%20children%20refuse%20an%20SMB%20rename%20or%20delete%20of%20their%20directory)),
  which the adapter answers on this request as Windows does,
  `STATUS_ACCESS_DENIED`, not `STATUS_SHARING_VIOLATION`. A delete disposition
  on a directory that still holds an entry is `STATUS_DIRECTORY_NOT_EMPTY`
  first (§16.3).
  Opens deeper in the tree are not checked; RFC 14 names that ceiling and its
  upgrade.
- A delete is a pending delete set by disposition or `FILE_DELETE_ON_CLOSE`,
  and is RFC 14's ([RFC 14 §9.4](rfc-14-open-state.md#9.4%20Delete%20on%20close));
  a later `CREATE` of the name is `STATUS_DELETE_PENDING`. A disposition with
  POSIX semantics sets none: it unlinks at once (§16.3). The unlink a pending delete runs
  at the last close, run by the service's `Close`, carries the open that set
  it (§11), so it is
  authorised by that open's grant — the `DELETE` granted through the parent,
  or an intent handle's privilege — never re-checked without them, the sticky
  rule aside ([RFC 7 §7.7](rfc-7-namespace-metadata.md#7.7%20What%20a%20caller%20may%20be%20asked%20for%2C%20and%20what%20removing%20a%20name%20needs)), by which a
  `CREATE` with `FILE_DELETE_ON_CLOSE` is refused itself. A deferred
  unlink still refused at the close is logged and counted
  ([RFC 17 §7](rfc-17-vfs.md#7.%20Observability)'s
  `vfs_deferred_unlink_refusals_total`) and the file stays: the client
  has already been answered for its `CLOSE`, so nothing reaches it
  ([RFC 14 §9.4](rfc-14-open-state.md#9.4%20Delete%20on%20close)).

Example: while alice-pc holds `profiles/alice/ODFC_alice.vhdx` open, renaming
`profiles/alice/` over SMB is refused; an NFS `RENAME` of it succeeds
([RFC 21 §7.3](rfc-21-nfs.md#7.3%20Names)).

## 14. Witness

Witness (MS-SWN) tells a client of a continuously available share which server
addresses are up, and to move before a node is drained, so it reconnects at
once instead of after a timeout. **(cluster)** Every gateway node serves it
over RPC on TCP, through the endpoint mapper, for continuously available shares
([RFC 15 §5.3](rfc-15-topology.md#5.3%20Client%20addressing)); the single node
serves none
([RFC 0 §1.4](rfc-0-data-lifecycle.md#1.4%20The%20single-node%20profile)):

- `WitnessrGetInterfaceList` lists every gateway node's floating addresses,
  each marked available or not;
- `WitnessrRegister` / `WitnessrRegisterEx` record the client, net name, share
  and address in the memory of the node registered with, which the client picks
  to be a different node from its SMB one;
- `WitnessrAsyncNotify` sends `RESOURCE_CHANGE` when an address moves,
  `CLIENT_MOVE` naming the target node when the client's node drains, and
  `IP_CHANGE` when a node's address list changes. `SHARE_MOVE` is not sent.
- Registrations are not stored. A client whose Witness node is lost sees its
  `AsyncNotify` fail and registers again elsewhere.

## 15. Previous Versions

Explorer's Previous Versions tab lists older copies of a file to open or
restore; here they are the share's read-only snapshots
([RFC 12](rfc-12-snapshots.md)).

- `FSCTL_SRV_ENUMERATE_SNAPSHOTS` returns, newest first, the
  `@GMT-YYYY.MM.DD-HH.MM.SS` token of every complete snapshot **visible at the
  path of the handle it is sent on**: every share snapshot, and every subtree
  snapshot whose root lies on that path's chain of ancestors
  ([RFC 12 §2.5](rfc-12-snapshots.md#2.5%20Browsing%20a%20snapshot),
  [§2.10](rfc-12-snapshots.md#2.10%20Subtree%20snapshots)). Tokens and ordinals
  are unique only per path, so a listing per share could show one token twice.
- A `CREATE` with a timewarp context (`TWrp`), or a path whose first component
  is a token, opens the file as of the snapshot that token names among those
  visible at the opened path, resolved by the same rule.
- An open asking for write access there is `STATUS_ACCESS_DENIED`; a token
  naming no snapshot is `STATUS_OBJECT_NAME_NOT_FOUND`.
- Previous Versions is the only way to reach a snapshot over SMB. The share's
  NFS browse directory (`snapshots.directory`,
  [RFC 12 §2.5](rfc-12-snapshots.md#2.5%20Browsing%20a%20snapshot)) is not
  served: it is never listed, and opening it or a path through it is
  `STATUS_OBJECT_NAME_NOT_FOUND`. A snapshot's label is never shown. Until
  Previous Versions is served (see the decision below), an SMB client reaches
  no snapshot at all.
- Each snapshot reports its own volume serial, derived from the share and the
  snapshot's ordinal, never the share's, and its files report the snapshot's
  ids: the 64-bit id is the top bit set, the ordinal and `Number`, and the
  128-bit id's high half is a keyed digest of the `ShareID` and the cut
  ([RFC 7 §6.5](rfc-7-namespace-metadata.md#6.5%20A%20protocol%27s%20numeric%20file%20id%20is%20a%20stored%20number%2C%20never%20reused),
  [RFC 12 §2.5](rfc-12-snapshots.md#2.5%20Browsing%20a%20snapshot)). A
  client keying its caches or hard-link detection on volume and file id then
  never takes a file in one snapshot for the same file in another, or in the
  live share.

> decision: Previous Versions is not served until RFC 12's store view answers
> `Snapshots`; until then the listing is empty and a token names no snapshot.
> The cost: smbtorture's `smb2.twrp` tests and WPTS's `BVT_EnumerateSnapShots`
> fail (§18). Serve it once the store view lands.

## 16. Translation

The adapter translates and the core decides
([RFC 20 §2.1](rfc-20-adapters.md#2.1%20Two%20questions%20place%20every%20piece%20of%20logic)).
This chapter is every translation the SMB adapter makes, in one order: who is
calling (§16.1), which retry a request is (§16.2), the namespace (§16.3), open
state (§16.4) and the errors that come back (§16.5); then how the translations
are tested (§16.6) and watched (§16.7).

The adapter reaches the core only through `vfs.Service`
([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)): `SignIn`, `Keyless`, `ServerNames`,
`Spell` and `Find` for identities, SIDs and names, and the file and state calls for everything
else. It imports no identity, metadata or open-state package. What it must keep
beyond a connection it keeps in the opaque `Adapter` bytes of a record, which
the core stores and never reads (§16.4).

Every table here has one shape: the core's field, call or error first, the SMB
field or status after it, and, where it matters, a column for what is kept in
`Adapter` bytes rather than in a core field. A request reads a row right to
left, a result left to right. Each mapping is a pure function of the request
and, where named, the record's `Adapter` bytes, and each is total: a wire value
maps to one core value or to a named refusal, never to a default.

**Decoding is not translation.** Every SMB2 command, in every dialect, is
decoded and encoded by one codec, MS-SMB2 §2.2's layouts generated from tags on
each command's request and response structs
([RFC 20 §5.1](rfc-20-adapters.md#5.1%20Codecs%20are%20pure)); none is written
by hand. A command is one file, `ops/<cmd>.go`, holding its structs and its
handler, and one `core.Row` line in the table; a control code is one file in
`ops/ioctl/`. It has no codec of its own, and the translations of this chapter
read decoded fields, never bytes:

```go
// internal/adapter/smb/ops/open.go
type CreateRequest struct {
	OplockLevel   uint8
	DesiredAccess AccessMask
	_             uint16          `smb2:"name=NameOffset"`
	_             uint16          `smb2:"name=NameLength"`
	_             uint32          `smb2:"name=CreateContextsOffset"`
	_             uint32          `smb2:"name=CreateContextsLength"`
	Name          string          `smb2:"offset=NameOffset,len=NameLength,max=…,utf16"`
	Contexts      []CreateContext `smb2:"offset=CreateContextsOffset,len=CreateContextsLength,max=…,align=8,chain=Next"`
}
type CreateResponse struct{ /* … */ }

func (h *Handlers) Open(ctx context.Context, r *core.Request, req CreateRequest) (CreateResponse, error)

// table row
core.Row(smb2.CREATE, "CREATE", core.NeedsTree, h.Open)
```

What the tags must carry beyond fixed fields:

- each body's `StructureSize`, refused unless it is its layout's. An odd one
  counts the variable part's first byte, which a request must carry, but for
  an `IOCTL`, `QUERY_INFO` or `WRITE` request, and which a reply whose
  variable part is empty is sent without;
- every offset and length pair, checked to lie inside the message and past
  every field before it in the struct's order, at the alignment its layout
  asks, 8 bytes between chained structures;
- a variable field of no bytes, encoded at offset 0 with no padding before
  it, and decoded with its offset unread (MS-SMB2 2.2.13.2's `DataOffset`);
- UTF-16 strings: one of an odd byte length does not decode; a surrogate that
  is half of no pair decodes as WTF-8, the three bytes UTF-8 would give that
  code unit, which no valid UTF-8 holds, so §12.3's refusal tells it from a
  U+FFFD the client sent, and encodes back as the code unit it was; a string
  that is not WTF-8 does not encode;
- the create contexts of `CREATE`, each found from the one before by its
  `Next`, and the negotiate contexts of `NEGOTIATE`, counted, each at the next
  8-byte boundary after the one before, and in a request on the wire only
  when its `Dialects` hold 0x0311 (the same eight bytes are otherwise its
  `ClientStartTime`, ignored); each context's body decoded by its name or
  type into its own struct (`DHnQ`, `DH2Q`, `DH2C`, `RqLs`, `AppInstanceId`,
  Appendix D; the preauthentication, encryption and signing contexts of
  §3.2), a create context's data refused unless its struct takes every byte
  of it (MS-SMB2 3.3.5.9), and a negotiate context's free to run past its
  struct (MS-SMB2 2.2.3.1); an unknown one kept as bytes and ignored, and
  past its bytes' maximum ignored and kept as no bytes, the request not
  refused (MS-SMB2 3.3.5.4's "ignore"), and a netname context the same, since
  nothing reads its name, as one for a capability not offered (§3.2); any
  other known one with no struct of its own kept as bytes, and past their
  maximum the request refused, so nothing the server acts on is dropped;
- `IOCTL`'s input and output buffers, the input decoded by the control code
  into that code's request struct (§10, Appendix F), the output bounded by
  `MaxOutputResponse`;
- `QUERY_INFO`, `SET_INFO` and `QUERY_DIRECTORY` buffers, chosen by the
  information class (Appendix E), the output bounded by the request's
  `OutputBufferLength`, and security descriptors in their self-relative form
  (§11);
- a `WRITE`'s data as a slice of the receive buffer and a `READ`'s as its own
  segment of the reply
  ([RFC 20 §5.3](rfc-20-adapters.md#5.3%20No%20copies%20on%20the%20data%20path)).

A request whose structure does not decode is `STATUS_INVALID_PARAMETER`, for
every command alike. An information class or control code the codec has no
struct for decodes as unknown and is refused by its row's rule, as Appendices
E and F say — most `STATUS_NOT_SUPPORTED`. A rule between fields — the generic mapping of §6.1, a `LOCK`'s
elements of §7 — is the handler's, checked before its call. The session's
`Identity` and `r.Call` of §16.1 are built by the pipeline, once per member of
a chain, never by a handler, but for the SID lookups of a quota query
([Appendix E.1](#E.1%20Supported)).

### 16.1 Identity

Each session becomes RFC 17's neutral `Identity`
([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)), which names no mechanism
and no signing or sealing setting:

| `Proof` | `Protection` | `Evidence.Principal` | ← SMB session |
| --- | --- | --- | --- |
| `None` | `None` | zero: RFC 18 sets a guest session up as anonymous | anonymous (null session) or guest |
| `Secret` | `None` | the principal `Service.SignIn` returned | NTLMv2, unsigned |
| `Secret` | `Integrity` | as above | NTLMv2, signing required |
| `Secret` | `Privacy` | as above | NTLMv2, encrypted |
| `Ticket` | `None` | as above | Kerberos, unsigned |
| `Ticket` | `Integrity` | as above | Kerberos, signing required |
| `Ticket` | `Privacy` | as above | Kerberos, encrypted |

The identity also carries the connection's source address, which client rules
are checked against; an SMB session carries no claims.

- **Share policy.** A share whose `MinProof` is `Ticket` refuses an NTLM
  session and admits a Kerberos one
  ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)); a
  refusal is `ErrWrongSecurity` (§16.5). A share's encryption flag is not a
  protection minimum: it is enforced per tree connect, on the wire (§4.1).
- **Keys.** The session key comes back from `SignIn` beside the `Identity`,
  never in it, and stays on the gateway node (§4.1).
- **Names.** SIDs and names are spelled and parsed through `Service.Spell` and
  `Service.Find`; the adapter keeps no map of its own.
- **What a session proved.** A session established by authentication, not as
  guest or anonymous, is `authenticated`
  ([RFC 18 §6.5](rfc-18-identity.md#6.5%20What%20the%20proof%20proved%3A%20authenticated%2C%20admin%2C%20privileged));
  SIDs a ticket's PAC marks `SE_GROUP_USE_FOR_DENY_ONLY` are carried in its
  `Evidence`'s `DenyOnly`, apart from its `SIDs`, and resolution maps each that
  a principal holds to one of the caller's deny-only principals
  ([RFC 18 §3.4](rfc-18-identity.md#3.4%20The%20PAC)).
- **The credential's group.** An SMB session carries no group, so a new file
  takes the principal's primary group
  ([RFC 7 §2.4](rfc-7-namespace-metadata.md#2.4%20Attributes%2C%20and%20who%20writes%20them)). An owner or group in a create's security descriptor
  (`SecD`) is applied after that rule, as a change of owner or group in the
  create's transaction.
- **Privilege.** `FILE_OPEN_FOR_BACKUP_INTENT` sets `OpenRequest.Backup`
  (§16.4); whether the caller is privileged is the core's (§11).
- **Capabilities.** The `Call` the router builds for every SMB request carries
  `SMBCaps`, which sets `OpenFilesKeepNames` (§13), `WantOpenID`,
  `GrantBelongsToOpen` and `ClientIsMachine`, and leaves `PrivilegeOnEveryCall`
  (§11), `SpellsReservedNames` and `ListsEveryEntry` unset, so on a `windows`
  share a reserved character in a name is refused, and a share asking
  access-based enumeration filters every listing ([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)). An adapter that left `OpenFilesKeepNames` unset would get NFS's rule
  without an error, so §18's row for §13 is what catches it.

### 16.2 Request identity

SMB names its retries by open state, not by a request identity, so the request
ID a forwarded call carries
([RFC 15 §4.3](rfc-15-topology.md#4.3%20The%20route%20envelope)) is minted
rather than derived:

| Request ID | ← SMB |
| --- | --- |
| tagged SMB: the gateway node's ID and node epoch, the connection, and a number never reused on it | nothing on the wire; never the message ID |

Message IDs are per connection, so two channels of one session can send two
different requests under one (`ClientGuid`, session ID, message ID), and an ID
derived from them would answer the second with the first's result. A request
the client flags as a replay carries a new request ID, and the primary matches
it against the open as §6.5 says: a create by its `CreateGuid`
(`Durable.Create`), a lock by the open's lock sequence (`Durable.LockSeq`),
and every other operation on an open by `Channel.Seq`, refusing with
`STATUS_FILE_NOT_AVAILABLE` a `WRITE`, `SET_INFO` or `IOCTL` whose channel
sequence is stale, or that replays one still in flight under an earlier
sequence — never holding it — and no other request (§6.5).

### 16.3 Namespace

[RFC 7](rfc-7-namespace-metadata.md) is protocol-neutral: its records, rules and errors name no SMB
field. This section is where SMB's attribute bits, times, ids and security
identifiers meet them; the information classes that carry them
are [Appendix E](#Appendix%20E%20%E2%80%94%20information%20classes), the descriptors §11. Its errors are
§16.5's.

**Attributes.** RFC 7's stored markers are an attribute set it stores and never
interprets ([RFC 7 §2.1](rfc-7-namespace-metadata.md#2.1%20File)); the `FILE_ATTRIBUTE_*` bits (MS-FSCC 2.6) map
onto them and onto the file's type:

| RFC 7 field | SMB |
| --- | --- |
| `Type` `Directory` | `FILE_ATTRIBUTE_DIRECTORY`, reported from the type, never stored |
| `Type` `Symlink` | `FILE_ATTRIBUTE_REPARSE_POINT`, reported from the type (§12.4) |
| marker read-only | `FILE_ATTRIBUTE_READONLY` |
| marker hidden | `FILE_ATTRIBUTE_HIDDEN` |
| marker system | `FILE_ATTRIBUTE_SYSTEM` |
| marker archive | `FILE_ATTRIBUTE_ARCHIVE` |
| marker sparse | `FILE_ATTRIBUTE_SPARSE_FILE`, set by `FSCTL_SET_SPARSE` (§9.3) |
| no marker and not a directory | `FILE_ATTRIBUTE_NORMAL` |
| none | every other bit — `TEMPORARY` on a file, `OFFLINE`, `NOT_CONTENT_INDEXED`, `ENCRYPTED`, `COMPRESSED`, `RECALL_ON_OPEN`, `RECALL_ON_DATA_ACCESS` — is ignored on a set and never reported; `TEMPORARY` on a directory is refused (below) |
| `Birth`, `Access`, `Modify`, `Change` | `CreationTime`, `LastAccessTime`, `LastWriteTime`, `ChangeTime` |
| `Size`, `Charged` | `EndOfFile`; `AllocationSize`, rounded up to 4096 (§9.3) |
| `Number`, and the wider id | the 64-bit file ids, and the 128-bit `FileIdInformation` id (§9.1) |
| the share's filesystem identity | the volume serial number, derived from the `ShareID` (Appendix E.1) |
| a `Stream` `File` | an alternate data stream, `name:stream:$DATA` (§12.1); its file id is its base file's |

> decision: the bits that report residency (`OFFLINE`, `RECALL_*`) are never
> reported, because residency is not an attribute
> ([RFC 7 §9.3](rfc-7-namespace-metadata.md#9.3%20Residency%20is%20not%20an%20attribute));
> the others are not stored. Store a further marker when a client is shown to
> read back one it set.

- **Read-only.** `FILE_ATTRIBUTE_READONLY` is the read-only marker, which
  refuses writes and deletes for every protocol as
  [RFC 7 §7.9](rfc-7-namespace-metadata.md#7.9%20The%20read-only%20marker%20refuses%20writes%20and%20deletes)
  states. On a file, a `CREATE` asking `FILE_WRITE_DATA` or `FILE_APPEND_DATA`,
  or with an overwrite or supersede disposition, is `STATUS_ACCESS_DENIED`,
  and `MaximalAccess` omits both rights. On a file or a directory, a `CREATE`
  with `FILE_DELETE_ON_CLOSE` and a `SET_INFO` of `FileDispositionInformation`
  or `FileDispositionInformationEx` setting delete are `STATUS_CANNOT_DELETE`;
  `FileDispositionInformationEx` with
  `FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE` sets the neutral
  ignore-read-only option, `AttrChange.IgnoreReadOnly`, which the service
  honours through an open holding `FILE_WRITE_ATTRIBUTES`. A rename
  replacing it is `STATUS_ACCESS_DENIED`. Reads, renames of it, EA and
  attribute sets, clearing the flag included, succeed.
- **`FileAttributes` of a set.** Zero leaves the attributes as they are. Any other
  value replaces the read-only, hidden, system and archive markers with those it
  names, so `FILE_ATTRIBUTE_NORMAL` alone clears the four; the sparse marker and
  the flags SMB does not show stay. `TEMPORARY` on a directory and
  `FILE_ATTRIBUTE_DIRECTORY` on a file that is not one are
  `STATUS_INVALID_PARAMETER` with nothing changed (MS-FSA 2.1.5.15.2).
- **`FileAttributes` of a `CREATE`.** A bit of `0xFFFF8048` is
  `STATUS_INVALID_PARAMETER` whatever the disposition (MS-FSA 2.1.5.1 refuses a
  value that is not valid and names none; this mask is what smbtorture's
  `smb2.create.gentest` expects, and it holds six bits MS-FSCC 2.6 defines,
  `RECALL_ON_OPEN` among them). So is `TEMPORARY` on a directory: with
  `FILE_DIRECTORY_FILE` and a disposition that may create, and on a set. MS-FSA has that check only where a directory is
  made, so a `FILE_OPEN_IF` that would have found one is refused too: the
  adapter judges the request alone. Otherwise:
  - a file the `CREATE` makes takes the read-only, hidden, system and archive
    markers from the bits, and a new data file is marked archive always. The
    table's other bits are ignored, as on a set. Its own open may write a file
    made read-only, with `MAXIMUM_ALLOWED` too; made so with
    `FILE_DELETE_ON_CLOSE`, it is `STATUS_CANNOT_DELETE` and nothing is made;
  - a file it overwrites or supersedes takes the four markers the same way,
    archive always among them, and is `STATUS_ACCESS_DENIED`, unchanged, when it
    is hidden or system and the bits do not say so (MS-FSA 2.1.5.1.2);
  - a file it only opens, and the file of a named stream, keep theirs.

  The adapter passes them in `Create.Attrs`, archive added unless
  `FILE_DIRECTORY_FILE` is set, with `OverwriteMarkers`; the service does the rest
  ([RFC 17 §5.3](rfc-17-vfs.md#5.3%20Open%20and%20close)). `MaximalAccess` answers
  for the file as the `CREATE` leaves it, so a file it made or left read-only,
  not a directory, omits the two write rights, which the open itself may hold.

  > decision: `TEMPORARY` on a file, and `OFFLINE`, stay ignored at a create, as
  > the table above has them on a set. The cost is smbtorture `smb2.create.gentest`, which
  > reads both back and fails at v1 too (§18). Store them when a client is shown to
  > read one back.
  >
  > The sparse marker stays at an overwrite and a new named stream leaves its
  > file's archive marker, where MS-FSA 2.1.5.1.2 drops the first and sets the
  > second. Follow it when a client is shown to read either.
- **The mode of a new file.** SMB carries none, so the adapter creates with mode
  0777 and a umask apart from it, 0133 for a file and 0022 for a directory. One
  that inherits an effective access entry ignores the umask and keeps the
  inherited list whole ([RFC 19 §4.4](rfc-19-authorization.md#4.4%20Inheritance)),
  as on Windows. A file that inherits none is 0644 and a directory 0755: its
  owner's to write and everyone's to read.

  > decision: a mode of 0644 alone would cut an inherited "Finance: modify" to
  > read, and 0777 alone would let everyone write a file that inherits nothing.
  > The cost: nobody, its owner included, may run a program made where nothing
  > is inherited until its mode or an ACL grants execute. 0022 for files would
  > show every document as executable over NFS. Overturned by a share setting that states the mode of its new files.
- **Times.** In `FileBasicInformation`, 0 leaves a time unchanged and −1 and −2
  suspend and resume it (§9.3); a value below −2 is `STATUS_INVALID_PARAMETER`
  and changes nothing (MS-FSA 2.1.5.15.2); any other value is a client-given
  time, stored as given ([RFC 7 §9.4](rfc-7-namespace-metadata.md#9.4%20The%20change%20attribute%20and%20ctime%20never%20move%20backward)). A time set travels on an open, so a client-given
  time needs write attributes in the open's grant, a mode bit's included
  ([RFC 7 §7.7](rfc-7-namespace-metadata.md#7.7%20What%20a%20caller%20may%20be%20asked%20for%2C%20and%20what%20removing%20a%20name%20needs), [§6.1](#6.1%20Opening%20a%20file)). `ChangeTime` is never suspended (§9.3).
- **Short names.** RFC 7 stores none
  ([RFC 7 §3.7](rfc-7-namespace-metadata.md#3.7%20No%20short%20names)): directory classes report the short name empty,
  `FileAlternateNameInformation` is `STATUS_OBJECT_NAME_NOT_FOUND` and a set of
  one is refused ([Appendix E.3](#E.3%20Not%20supported)).
- **Open by id.** `FILE_OPEN_BY_FILE_ID` is `STATUS_NOT_SUPPORTED`: nothing
  resolves a number to a file
  ([RFC 7 §6.5](rfc-7-namespace-metadata.md#6.5%20A%20protocol%27s%20numeric%20file%20id%20is%20a%20stored%20number%2C%20never%20reused), Appendix D).
- **Rights.** `GENERIC_*` bits are mapped to entry rights by the file generic
  mapping this RFC owns (§6.1), and an entry's rights are spelled as §11 says.
- **Principals are spelled by SID.** Each well-known principal of
  [RFC 18 §2.1](rfc-18-identity.md#2.1%20Kinds%20and%20well-known%20principals)
  has a fixed SID, and every other principal its own:

  | Principal | SID |
  | --- | --- |
  | everyone | `S-1-1-0` |
  | owner rights | `S-1-3-4` |
  | creator owner, creator group | `S-1-3-0`, `S-1-3-1` |
  | authenticated users | `S-1-5-11` |
  | built-in users | `S-1-5-32-545` |
  | administrators | `S-1-5-32-544` |
  | network | `S-1-5-2` |
  | system | `S-1-5-18` |
  | anonymous | `S-1-5-7` (ANONYMOUS LOGON) |
  | root | `S-1-22-1-0`, the Unix-user SID of uid 0 |
  | root's group, anonymous's group | `S-1-22-2-0`, `S-1-22-2-65534`, the Unix-group SIDs of their gids |
  | `OWNER@`, `GROUP@` | the file's owner's or group's SID, or the null SID where no caller matches that owner or group, or CREATOR OWNER and CREATOR GROUP (§11) |
  | a user or group | its SID ([RFC 18 §4.4](rfc-18-identity.md#4.4%20SIDs)) |
  | a deleted principal, or a bare number | the null SID `S-1-0-0` |

  A SID in this table maps back to its principal through `Service.Find`. Of the
  well-known SIDs, a PAC or a pass-through reply may carry only everyone,
  authenticated users and network and have them kept; every other well-known SID
  it carries is dropped and counted
  ([RFC 18 §3.4](rfc-18-identity.md#3.4%20The%20PAC)).
- **Names.** The `windows` name rule's reserved characters are those MS-FSCC
  2.1.5.2 forbids in a component
  ([RFC 7 §3.8](rfc-7-namespace-metadata.md#3.8%20Names%20every%20protocol%20of%20a%20share%20can%20use)). The first upcase table RFC 16 §4.6 names is the
  mapping set of an NTFS volume's `$UpCase` table, which is how Windows servers
  and Samba compare names, so a tree copied from an NTFS volume keeps every
  file, `Straße.docx` beside `STRASSE.docx` included.
- **Delete pending as SMB sees it.** A disposition set marks the file at once,
  unless it asks POSIX semantics, which unlinks it (below);
  `FILE_DELETE_ON_CLOSE` marks it when that open closes (RFC 14 §9.4). While
  the mark stands, a `CREATE` of the file, and a create, link or rename into
  the directory it marks, is `ErrDeletePending`, `STATUS_DELETE_PENDING`.
  `FileStandardInformation` and `FileAllInformation` report `DeletePending`
  from the service's `DeletePending`
  ([RFC 17 §3.5](rfc-17-vfs.md#3.5%20What%20each%20method%20calls)), whichever
  open set the mark. A disposition set on a directory that holds an entry, a
  hidden name's included, is `STATUS_DIRECTORY_NOT_EMPTY`; a `CREATE` of it
  with `FILE_DELETE_ON_CLOSE` succeeds and its close leaves the directory.
  The unlink at the last close is RFC 7's ordinary
  unlink, run as the marking open's principal under its grant
  ([RFC 7 §8.2](rfc-7-namespace-metadata.md#8.2%20A%20delete%20on%20close%20is%20an%20ordinary%20unlink%2C%20later)). The same mark refuses NFS requests too, as an access
  error ([RFC 21 §11.3](rfc-21-nfs.md#11.3%20Namespace)).

- **Disposition flags.** `FileDispositionInformationEx` (MS-FSCC 2.4.12) is one
  `SetAttr` through the open, as `FileDispositionInformation` is:

  | Flag | Maps to |
  | --- | --- |
  | `FILE_DISPOSITION_DELETE` | `DeleteOnClose` true; clear, `DeleteOnClose` false and the next two flags are ignored |
  | `FILE_DISPOSITION_POSIX_SEMANTICS` | `DeleteNow`: the name goes at once and the file is not delete pending ([RFC 14 §9.4](rfc-14-open-state.md#9.4%20Delete%20on%20close)) |
  | `FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE` | `IgnoreReadOnly` |
  | `FILE_DISPOSITION_FORCE_IMAGE_SECTION_CHECK` | nothing: the server maps no image sections |
  | `FILE_DISPOSITION_ON_CLOSE`, and any flag MS-FSCC does not define | `STATUS_NOT_SUPPORTED`, with no call |

  What each asks of the service is
  [RFC 17 §5.3](rfc-17-vfs.md#5.3%20Open%20and%20close)'s.

> decision: `FILE_DISPOSITION_ON_CLOSE` is refused always, where MS-FSA
> 2.1.5.15.4 refuses it only on a link not already marked for deletion. It
> switches an accepted mark between the two kinds of delete, and only one kind
> is a mark here. Overturned by a client seen to send it.

> decision: `DeletePending` is the file's, where MS-FSA 2.1.5.12.27 reports the
> mark of the link, or of the named stream, the open came through. RFC 14 §9.4
> holds one mark for the file and refuses every new open of it, through any of
> its names, so the query reports what a `CREATE` of that name would meet. The
> cost: an open made through a second hard link reports 1 though its own name
> stays after the last close, and an open of a stream reports the file's mark.
> Report it per link once the mark itself is held per link.

### 16.4 Open state

Open state takes only neutral requests and returns neutral results and errors
([RFC 14 §1.1](rfc-14-open-state.md#1.1%20Non-goals)). Every SMB → neutral
mapping it needs is here.

| RFC 14 field or call | ← SMB | Kept in `Adapter` bytes | Notes |
| --- | --- | --- | --- |
| `Client.Name` | `ClientGuid`, or the session's own name for a guest or an all-zero one | — | indexed with the protocol; one record per machine, per guest session, or per authenticated session of an all-zero `ClientGuid` (§4.4) |
| `Client.Boot` | unused, zero | — | a `ClientGuid` carries no boot instance; a restarted machine reconnects its handles under the same record |
| `Client.Owner`, `Client.Protect` | zero, false: `ClientIsMachine` in `SMBCaps` | — | principals bind per session and per open (§4.4) |
| `Client.Recovery` | reconnect; never for a guest session | — | no client lease; listed per node with a session, released with the last; a null session never connects one (§4.4) |
| `Client.Reach.Sessions` | the nodes holding an authenticated or guest session of the record, each added by `Connect` at its first one and again at each new node epoch or when the `Connect` a session skipped behind failed; removed by the `Disconnect` that ends the node's last one, or with the node's loss or restart ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)) | none | the nodes asked to pick a session for a break whose opens are all disconnected and one persistent (§4.4); the record is not released while any remains (RFC 14 §2.1) |
| `Client.Pending` | never set | — | an SMB client is confirmed in one step, at its first authenticated `SESSION_SETUP` |
| `Client.Adapter` | — | empty | nothing SMB-only must outlive a connection at the client level |
| `Open.Mode.Access` | `DesiredAccess`, as granted, generic rights expanded (§6.1) | — | `MAXIMUM_ALLOWED` passed as `vfs.MaximumAllowed`, which the service resolves to the granted mask (§11); answered as `OpenResult.Granted`, on a reconnect and a replay too, and kept with the FileId |
| `Open.Mode.Deny` | the complement of `ShareAccess` over read, write and delete | — | a share bit set allows that access; RFC 14 holds what is refused |
| `OpenRequest.Backup` | `FILE_OPEN_FOR_BACKUP_INTENT` | — | the service sets `Open.Mode.Privileged` when its caller is privileged (§11, S28); the only open where privilege counts, as `SMBCaps` leaves `PrivilegeOnEveryCall` unset |
| `Caps` | `SMBCaps` on every call, `CREATE` included: `OpenFilesKeepNames`, `WantOpenID`, `GrantBelongsToOpen`, `ClientIsMachine` | — | `WantOpenID`: the `OpenID` the FileId's persistent half carries (§6.1), which a durable or persistent open needs; `GrantBelongsToOpen`: a grant asked with no lease key, an oplock, is the open's own (§6.2) |
| `Open.Durability` | `DHnQ`, `DH2Q`; durable only under a batch oplock or a lease with handle caching; persistent when `DH2Q` asks it on a continuously available share; none on a directory | none | the response's durable context comes from `OpenResult`; §6.4 |
| `OpenRequest.WriteThrough` | `FILE_WRITE_THROUGH`; true whatever the client asked on a continuously available share, on a connection given persistent handles, as §9.4 says | none | kept as `Open.WriteThrough`, changed by `AttrChange.WriteThrough` on a `FileModeInformation` set; a reconnect keeps the current value (RFC 14 §8.1); a `FileModeInformation` query answers it from `OpenResult` |
| `ReconnectMatch.Name`, `Fold`, `Adopt` | the create's last component; the share's case rule; false for an all-zero `ClientGuid` or a session with a record of its own | none | §6.4 |
| `Durable.Timeout` | the durable timeout the create negotiated | none | MS-SMB2 3.3.5.9.10 bounds; the response's durable context takes it from `OpenResult` |
| `Durable.Create` | `CreateGuid` (`DH2Q`, `DH2C`) | — | zero for a v1 durable open |
| `Durable.Instance` | `AppInstanceId`, `AppInstanceVersion` | — | §6.4 |
| `Durable.LockSeq` | `LockSequenceNumber` and `LockSequenceIndex` | — | §6.5; durable v2 and persistent opens on 3.x |
| `Call.Channel`, judged against `Open.Channel` | the FileId, `ChannelSequence`, `SMB2_FLAGS_REPLAY_OPERATION`, and the command for `Refuse` | — | checked at the primary on 3.x, as §6.5 says |
| `Open.Session` | the session ID with its gateway node and that node's epoch | none | session IDs are unique only per node and process; set on every SMB open, so the mark a lock state and a caching grant take from it never refuses an SMB call ([RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)) |
| `Open.Via` | the directory the create named | — | zero for a create by file ID, which then grants no delete through a parent |
| `Open.Delete.OnClose` | `FILE_DELETE_ON_CLOSE` | — | `Delete.By` is the creating principal |
| `Opens.Update` (`Delete`) | `FileDispositionInformation`, and `FileDispositionInformationEx` without POSIX semantics | — | through the open; with them the service unlinks at once and sets no mark (§16.3) |
| `Open.Suspended` | the -1 and -2 timestamp sentinels of a set-info (§9.3) | — | `ChangeTime` is never suspended (S15) |
| `Open.LossSeen` | nothing on the wire | — | `ErrLost` on `FLUSH` is `STATUS_IO_DEVICE_ERROR`, once per open, except as §9.4 says for a device re-initialisation |
| `CachingGrant.Key` | the lease key | — | an oplock has none and covers its one open |
| `OpenRequest.Conn` | the principals of the other sessions on the `CREATE`'s connection | — | lets a second user of one machine join its lease; a stranger on another connection cannot (§4.4) |
| `CachingGrant.Epoch`, `V2` | the v2 lease epoch, starting from the create context's | — | unsent for a v1 lease and an oplock |
| `CachingGrant.Parent` | the v2 lease's parent lease key, as its first request named it | — | written with a persistent open's lease; never read by RFC 14 |
| `CachingGrant` kind: read; read + write; read + write + handle; any of R, RW, RH, RWH | Level II; exclusive; batch; a lease | — | a break to a level is `RecallGrant` to that kind, acknowledged through `AckRecall` |
| `LockOwner.Name`; `LockOwner.Stack` true | the `OpenID` | — | SMB locks stack and two opens of one client conflict (§7) |
| `Lock` (`LockReq.Ranges`) | every `LOCK` element, in order, in one call | — | all or none; an unlock list stops at the first range not held (MS-SMB2 3.3.5.14.1) |
| `LockReq.Wait` | callback when `SMB2_LOCKFLAG_FAIL_IMMEDIATELY` is clear; none when set | — | only a single-element `LOCK` waits (§7) |
| `LockReq.Replay` | the lock sequence of a durable v2 or persistent open | — | §6.5 |
| `Watch` | `CHANGE_NOTIFY`: completion filter, `WATCH_TREE` | — | §8 |
| every neutral error | its SMB status | — | §16.5 |

**Grants and locks are decided by RFC 14.** How long a break may run before
the grant is downgraded to none, leaving its opens open, is
[RFC 14 §5.3](rfc-14-open-state.md#5.3%20A%20recall%20MUST%20end%20within%20a%20bounded%20time)'s
(§6.3, S12); that a stacking owner's locks never merge and an exclusive one
conflicts with its own open's is
[RFC 14 §2.3](rfc-14-open-state.md#2.3%20Lock)'s. The adapter only names the
owner and sets `Stack`.

**The `Adapter` bytes** start with an adapter-defined version, so a node of
another version refuses what it cannot read rather than misreading it, and
RFC 14 never reads them. Today no SMB record's carry anything.

**Topology on the wire.** Clients of a continuously available share learn where
to move through Witness, **(cluster)** (§14); a by-reference copy across shards is §16.5's
`OtherShard` row.

**What crosses between nodes** is
[RFC 17 §2.1](rfc-17-vfs.md#2.1%20What%20runs%20where)'s: neutral calls and the
opaque `Adapter` bytes. Sessions, channels, credits and keys stay volatile on
the gateway (S2). What a reconnect must find — a persistent open's fields, its
locks and lease — is in RFC 14's records at the file's primary, reached through
the service; the gateway never answers from a copy.

### 16.5 Errors

[RFC 20 §4.5](rfc-20-adapters.md#4.5%20One%20error%20table%20per%20protocol)
requires one total table per protocol; this is SMB's, for every neutral error
the service returns — RFC 7's
([RFC 7 §11.3](rfc-7-namespace-metadata.md#11.3%20Neutral%20errors)), RFC 14's
and RFC 17's ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)).
Whether a request is held pending or answered at once is the adapter's choice,
so the rows say it. "Held pending" means: an interim `STATUS_PENDING`, the request re-run on the
backoff of §6.3, and the final answer by the request's deadline:
`recall_timeout` (60 s) for `ErrDelay` on a break, recall or clone; the freeze's
end plus 35 s, at most `migration.freeze_timeout` plus 35 s, for a share frozen
for a move; `pending_timeout` for a `DelayFrozen` with no bound (`Until` zero),
an administrator's quiesce included;
`pending_timeout` for a transient capacity refusal, a stalled
metadata store, a read-only journal (`DelayJournal`) or a store conflict (`DelayConflict`); grace's end plus 35 s for `ErrGrace`; none for `ErrBlocked`
(§6.3). These bounds are this section's, held to the two inequalities
[RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks) states, and the two settings
[RFC 13](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings)'s.

A `NEGOTIATE`, a `SESSION_SETUP` and a `TREE_CONNECT` **MUST NOT** get an
interim, except as a drain's refusal (below), however long the service takes:
one held pending is re-run on the same backoff, to the same bound, and answered
once, in the sync form.

> decision: a request that sets up a connection, a session or a tree is put off
> without a word. A `TREE_CONNECT`'s response names its tree in the header's
> `TreeId`, which the async form has no room for (MS-SMB2 2.2.1.1), and Samba
> sends neither it nor a `SESSION_SETUP` an interim, on the grounds that clients
> do not expect one there. Overturned if a client is found that gives up on such
> a request sooner without an interim than with one.

**The hold follows the delay's cause.** `ErrDelay` arrives as a `Delay`
carrying its `DelayCause` and, for a freeze, its bound in `Until` —
`DelayRecall`, `DelayClone`, `DelayConflict`, `DelayFrozen` (with `Moved` once
the namespace has gone), `DelayCapacity`, `DelayCommit`, `DelayResources`, `DelayJournal`
([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)); the
paragraph above gives each cause's hold bound and the rows below the final
status. `errors.Is` still matches the `Delay` as `ErrDelay`; grace is its own error,
`ErrGrace`. A moved `DelayFrozen` is not held: the moved share's trees end (§6.3). The adapter chooses the row below
from that cause, never from the operation it was answering: a write delayed by
a freeze is held for the freeze's bound, not as capacity, and so never ends
`STATUS_DISK_FULL`.

| Service error | SMB answer |
| --- | --- |
| `ErrNotFound` | `STATUS_OBJECT_NAME_NOT_FOUND` for the last component of a path, `STATUS_OBJECT_PATH_NOT_FOUND` for an earlier one; `STATUS_BAD_NETWORK_NAME` for a `TREE_CONNECT`'s share name; for a directory query that finds nothing, `STATUS_NO_SUCH_FILE` on the open's first query and `STATUS_NO_MORE_FILES` on a later one (§12.2) |
| `ErrExist` | `STATUS_OBJECT_NAME_COLLISION` |
| `ErrNotEmpty` | `STATUS_DIRECTORY_NOT_EMPTY` |
| an `ErrInvalid` that is a `TypeError` with `Symlink`, of an `Open` with `RefuseSymlink` set (§6.1), which no other `ErrInvalid` of that call is | `STATUS_STOPPED_ON_SYMLINK`, with the symlink error response (§12.4) |
| no service error — a component of a path but the last that is no directory | a symlink in a `CREATE`'s path: `STATUS_STOPPED_ON_SYMLINK`, with the symlink error response; any other: `STATUS_OBJECT_PATH_NOT_FOUND` (§12.4) |
| `ErrNotDir`, `ErrIsDir` | `STATUS_NOT_A_DIRECTORY`, `STATUS_FILE_IS_A_DIRECTORY`, but for the two rows above; on a `CHANGE_NOTIFY`, `ErrNotDir` is `STATUS_INVALID_PARAMETER` (§8); on an `IOCTL`, and on a `SET_INFO` of a size, `ErrIsDir` is `STATUS_INVALID_PARAMETER`, as MS-FSA has it for zeroing, allocated ranges, sparse and both sizes; a copy or clone answers it too, where MS-FSA has `STATUS_NOT_SUPPORTED` for a clone onto a directory, since `ErrIsDir` does not say which of the two files is one; on a `LOCK`, `ErrIsDir` is `STATUS_INVALID_PARAMETER` too (MS-FSA 2.1.5.8, 2.1.5.9) |
| `ErrAccess` | `STATUS_ACCESS_DENIED` |
| `ErrAccess` with cause `ReadOnly` — the read-only marker refused a delete ([RFC 7 §7.9](rfc-7-namespace-metadata.md#7.9%20The%20read-only%20marker%20refuses%20writes%20and%20deletes)) | `STATUS_CANNOT_DELETE` |
| `ErrAccess` with cause `SystemSecurity`: a `CREATE` was refused the system-security right (§11) | `STATUS_PRIVILEGE_NOT_HELD` |
| a handle of another share than the one asked, [RFC 7 §6.3](rfc-7-namespace-metadata.md#6.3%20Staleness%20is%20reported%2C%20never%20guessed)'s `ErrWrongShare`, which the service returns as `ErrStale` | as `ErrStale` (the rows below), which it cannot be told from |
| `ErrStale` — a released file | `STATUS_OBJECT_NAME_NOT_FOUND`: an open holds its file, so only a durable reconnect meets it (§6.4); a listing of a directory removed under its open finds no file (§12.2) |
| `ErrCross` (`CrossShare`) | `STATUS_NOT_SAME_DEVICE`; it does not arise from a rename, whose target is resolved within the tree |
| `ErrDelay` — a break or recall in progress, or a clone holding the range | held pending; re-run when it ends. A break that reaches its deadline is forced (§6.3) and the request proceeds with the re-run's own result; one still delayed by a further break or recall at `recall_timeout` is `STATUS_FILE_NOT_AVAILABLE`, the status a held freeze or grace ends with. I/O held by a running clone past its own deadline is `STATUS_FILE_LOCK_CONFLICT`, unless the `Delay` carries `DelayCommit` or `DelayCapacity`, or the call meets `ErrUnavailable` — the clone itself held up by a stalled store, by space it waits for (a clone resumed at start included) or by a remote outage — and the request is then held and answered as that cause's row says, so a clone slowed by a stalled store ends `STATUS_IO_DEVICE_ERROR` at `pending_timeout`, and one waiting for space `STATUS_DISK_FULL` there, never a lock conflict at `recall_timeout`. A `CREATE` of a clone's destination not yet served while its clone waits for space is answered the same way, as capacity ([RFC 17 §5.9](rfc-17-vfs.md#5.9%20Copy%20and%20clone)) |
| `ErrDelay` — a store conflict still unresolved at the service's deadline (`DelayConflict`) | held pending and re-run up to `pending_timeout`; still conflicting there, `STATUS_FILE_NOT_AVAILABLE` |
| `ErrDelay` — the share frozen for a move, `DelayFrozen` with `Until` set ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)) | held pending until the freeze ends, then re-run; at `migration.freeze_timeout` plus 35 s, `STATUS_FILE_NOT_AVAILABLE`; if the namespace has moved, `STATUS_NETWORK_NAME_DELETED` and the moved shares' trees end (§6.3) |
| `ErrDelay` — `DelayFrozen` with `Until` zero: a share an administrator quiesced, a share not attached here, an open-state shard not yet served here, or a file the metadata reconcile has not visited ([RFC 8 §2.5](rfc-8-engine.md#2.5%20Start%20in%20order%2C%20stop%20in%20reverse%2C%20and%20join%20before%20closing)), none of which has a freeze's bound | held pending and re-run up to `pending_timeout`; still delayed there, `STATUS_FILE_NOT_AVAILABLE` |
| `ErrDelay` — the journal's capacity or the share's journal limit refusing a write while offload or repack can drain it, a remote outage included ([RFC 8 §10.2](rfc-8-engine.md#10.2%20A%20capacity%20refusal%20comes%20back%20here)) | held pending and re-run for as long as the cause lasts, up to `pending_timeout` (10 min by default); `STATUS_DISK_FULL` only at that cap, or at once if the cause turns permanent |
| `ErrDelay` with `DelayCommit` — the metadata store stalled: its own transaction, the existence commit a stable write or `FLUSH` waits on (§9.4; [RFC 8 §11.2](rfc-8-engine.md#11.2%20Every%20condition%20in%20RFC%200%20%C2%A710%20has%20its%20engine%20behaviour%20here)), a raise of the share's version limit, a write waiting on quota slack, or a stable write whose sync may have lost it ([RFC 17 §5.8](rfc-17-vfs.md#5.8%20The%20write%20verifier)) | held pending and re-run up to `pending_timeout`; only there `STATUS_IO_DEVICE_ERROR`, as a failed read is ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)) |
| `ErrDelay` with `DelayJournal` — the node's journal is read-only for now: a device error that may clear, or a removal past its journal step waiting for the reopen ([RFC 8 §11.2](rfc-8-engine.md#11.2%20Every%20condition%20in%20RFC%200%20%C2%A710%20has%20its%20engine%20behaviour%20here)) | held pending and re-run up to `pending_timeout`; only there `STATUS_IO_DEVICE_ERROR`, as a failed read is ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)) |
| `ErrIO` — a journal read the device could not complete, after its bounded retry ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)), on a `READ`, a `FLUSH`, a write-through `WRITE`, or a copychunk or duplicate-extents reading its source | `STATUS_IO_DEVICE_ERROR` at once, never held; a `READ` with at least one verified byte, and as many as its `MinimumCount`, is answered with them. It is what Samba answers for `EIO` |
| `ErrUnavailable` — a read, query or control request meeting a remote outage on a block not held locally ([RFC 8 §7.5](rfc-8-engine.md#7.5%20An%20unreachable%20remote%20fails%20the%20read%2C%20distinguishably)) | held pending and re-run up to `pending_timeout`, as a store stall is; only there `STATUS_IO_DEVICE_ERROR`. A `READ` with at least one verified byte, and as many as its `MinimumCount`, is answered with them at once, short; one with none, or with fewer than its `MinimumCount`, is held the same way, never answered short, since MS-SMB2 3.3.5.12 fails a read below `MinimumCount` and the client would see an error for a transient outage. `ErrLost` and `ErrCorrupt` are answered at once ([RFC 17 §5.2](rfc-17-vfs.md#5.2%20Read)) |
| `ErrUnavailable` — any other request: the metadata store failed, or it is not known yet whether a rename of the file was committed ([RFC 14 §9.4](rfc-14-open-state.md#9.4%20Delete%20on%20close)) | `STATUS_IO_DEVICE_ERROR` at once, never held: the request may have taken effect, so it is not one to run again |
| `ErrIncomplete` — a read, through a snapshot or a copy made from one, of a file its cut lists as incomplete ([RFC 12 §2.3](rfc-12-snapshots.md#2.3%20The%20cut%20is%20one%20transaction%20behind%20a%20brief%20gate)), or a copychunk or duplicate-extents from such a file, refused before anything changes ([RFC 17 §5.9](rfc-17-vfs.md#5.9%20Copy%20and%20clone)) | `STATUS_IO_DEVICE_ERROR` at once |
| no service error — a `READ` of a file that met no error and has fewer bytes than its `MinimumCount`, or, asking at least one byte, has none because its offset is at or past the end of file | `STATUS_END_OF_FILE` (MS-SMB2 3.3.5.12, MS-FSA 2.1.5.3). A `Length` below `MinimumCount` is one; a `Length` and a `MinimumCount` of 0 succeed at any offset. Bytes an error cut short are answered by that error's row, never by this one, and so is a count the reply pool's room lowered below `MinimumCount`, by the `DelayResources` row, when the request's `Length` and the file's size could have met `MinimumCount`; where they could not, this row answers |
| no service error — a `READ` or `WRITE` of a file whose `Offset`, or `Offset` plus `Length`, is past 2^63 − 1 | `STATUS_INVALID_PARAMETER`, decided from the request alone, before the call and before the row above; a length of 0 at 2^63 − 1 succeeds |
| no service error — a `LOCK` element, lock or unlock, that has a length and passes offset 2^64 − 1 (§7) | `STATUS_INVALID_LOCK_RANGE`, before the call for a lock; for an unlock, once the elements before it are unlocked |
| no service error — a `LOCK` with no element, and a `CHANGE_NOTIFY` whose `OutputBufferLength` is over `MaxTransactSize` (§7, §8) | `STATUS_INVALID_PARAMETER`, before the call |
| no service error — a `QUERY_INFO` whose class is not served or whose output buffer is short | a class MS-FSCC documents and [Appendix E.1](#E.1%20Supported) does not list: `STATUS_NOT_SUPPORTED`; any other: `STATUS_INVALID_INFO_CLASS`. A buffer below the class's fixed part: `STATUS_INFO_LENGTH_MISMATCH`; one that holds it but not all that follows: `STATUS_BUFFER_OVERFLOW`, which is no failure, with a name cut to what fits, and of a list of streams or extended attributes the entries that fit whole (MS-SMB2 3.3.5.20.1, 3.3.5.20.2); a list of streams with no entry that fits is that status in an ERROR response, a failure. A scan of extended attributes: §9.5's |
| no service error — the adapter's own refusal of a request whose hold starts on an error the service returned, past its connection's floor while the node's hold pool cannot take it; a call still in the service when its interim goes out is not refused while it runs (§3.3) | `STATUS_INSUFFICIENT_RESOURCES` at once; nothing is held, never `STATUS_DISK_FULL` or `STATUS_FILE_LOCK_CONFLICT` |
| `ErrDelay` — a node memory pool spent: the share's cap on the request buffers, open state, or a reply reservation's deadline (`DelayResources`, [RFC 24 §4.2](rfc-24-resources.md#4.2%20Across%20shares%3A%20the%20share%20cap%20at%20admission)) | `STATUS_INSUFFICIENT_RESOURCES` at once; never held, since holding it would spend the hold pool on the share short of memory |
| `ErrBlocked` — a lock left waiting (§7) | pending, with no deadline; completed on grant, after `CancelLock`, or when `Revoked` ends the wait (§7); the table's own row, which a waiting lock never reaches, is the fault, `STATUS_INTERNAL_ERROR` |
| `ErrStale` — the share is being removed or retired ([RFC 16 §2.3.2](rfc-16-metadata-store.md#2.3.2%20Removing%20a%20share)) | `STATUS_NETWORK_NAME_DELETED` for every request on a tree connected to it, so the client drops the tree; a new `TREE_CONNECT` to its name, now free, is `STATUS_BAD_NETWORK_NAME`; a durable handle's reconnect is `STATUS_OBJECT_NAME_NOT_FOUND`. A request held pending on the share's state is answered when `Revoked` reports it as `RevokedShare` with `Moved` unset ([RFC 14 §11](rfc-14-open-state.md#11.%20Interface), [RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)): an outstanding `CHANGE_NOTIFY` with `STATUS_NOTIFY_CLEANUP`, a waiting lock or any other with `STATUS_NETWORK_NAME_DELETED`; the waiter is already gone, so no `CancelLock` precedes it |
| `ErrNoSpace` — a permanent capacity refusal, as [RFC 8 §10.2](rfc-8-engine.md#10.2%20A%20capacity%20refusal%20comes%20back%20here)'s one table classes it | `STATUS_DISK_FULL` at once |
| `ErrQuota` — a logical quota, its scope named ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)) | `STATUS_DISK_FULL` at once, whichever the scope, as Samba answers any full quota: Windows programs handle a full disk and not a quota's own status. The free space a query answers counts the share's quota and the caller's own ([Appendix E.1](#E.1%20Supported)), not a group's nor a limit on the number of files, so a client can be refused with space still shown |
| `ErrGrace` — a new open or lock in a shard in grace | held pending until grace ends, then re-run; at grace's end plus 35 s, `STATUS_FILE_NOT_AVAILABLE` |
| `ErrInvalid`: a name RFC 7 refuses; a copy or clone of overlapping ranges of one file, or a duplicate-extents request longer than `clone_max_len` (§10); a descriptor §11 refuses, in a security set or a `CREATE` | `STATUS_OBJECT_NAME_INVALID` for the name; `STATUS_INVALID_SECURITY_DESCR` for the descriptor, or `STATUS_INVALID_OWNER` or `STATUS_INVALID_PRIMARY_GROUP` for an owner or group a set names and the descriptor does not carry, decided by the handler (§11); `STATUS_REQUEST_NOT_ACCEPTED` or `STATUS_INVALID_OPLOCK_PROTOCOL` for a break acknowledgement, decided by the `OPLOCK_BREAK` handler as for `NoRecall` (§6.2); `STATUS_INVALID_PARAMETER` at once otherwise, but for the `RefuseSymlink` row above |
| `ErrInvalid` carrying `TooBig` (§9.5): an EA value, or a list's values together, past the share's value bound | `STATUS_EA_TOO_LARGE` at once (MS-FSA 2.1.5.15.6) |
| `ErrInvalid` on a `SET_INFO` rename or disposition through a named stream's open holding `DELETE` (§12.1; [RFC 14 §9.4](rfc-14-open-state.md#9.4%20Delete%20on%20close)) | `STATUS_NOT_SUPPORTED` at once: the request is valid and declined |
| `ErrReadOnly` — a mutation where only reading is admitted ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)) | `STATUS_MEDIA_WRITE_PROTECTED` at once |
| `ErrNameTooLong` — a name past the share's length limit | `STATUS_OBJECT_NAME_INVALID` at once |
| `ErrCross` (`OtherShard`) — **(cluster)** a by-reference copy or clone whose source and destination are in different shards, whatever their primaries, refused at admission ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)) | copychunk: never reaches the adapter; the service copies the bytes server-side and the adapter reports them written ([RFC 17 §5.9](rfc-17-vfs.md#5.9%20Copy%20and%20clone)). Duplicate-extents: `STATUS_NOT_SAME_DEVICE` at once, and the client copies |
| `ErrInconsistent` — a store invariant the filesystem's own state breaks ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)); the service raises a health condition | `STATUS_IO_DEVICE_ERROR` at once |
| `ErrCross` (`CrossProject`) — a rename or link across tree quotas ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)) | `STATUS_NOT_SAME_DEVICE` at once; Explorer copies and deletes instead |
| `ErrCross` (`CrossNamespace`) — a copy or clone between shares in different namespaces (§10) | `STATUS_NOT_SUPPORTED` at once; the client copies the bytes itself |
| `ErrLost` on `FLUSH` — a loss of the file's acknowledged writes since this open last flushed (§9.4) | `STATUS_IO_DEVICE_ERROR`, once per open, except as §9.4 says for a device re-initialisation |
| `ErrCorrupt`, and `ErrLost` but on `FLUSH` — content that fails its check, or acknowledged writes that are gone ([RFC 17 §5.2](rfc-17-vfs.md#5.2%20Read)) | on a `READ`, and on an `IOCTL` reading a copy's or a clone's source, `STATUS_FILE_CORRUPT_ERROR` at once for `ErrCorrupt`, which tells an administrator that the stored data is wrong and not the device, or, rarely, that the journal holds the file under another share, and `STATUS_IO_DEVICE_ERROR` at once for `ErrLost`, as `ErrIO` is; on another command the fault, `STATUS_INTERNAL_ERROR`: a `WRITE`, or another change to a file, meets `ErrCorrupt` where the journal holds that file under another share |
| `ErrState` (`NoReclaim`) — a reconnect whose open is gone, an administrator's revoke included ([RFC 14 §5.3](rfc-14-open-state.md#5.3%20A%20recall%20MUST%20end%20within%20a%20bounded%20time)) | `STATUS_OBJECT_NAME_NOT_FOUND` (§6.4) |
| `ErrState` (`NoGrace`) — a reclaim from a client with nothing left to reclaim ([RFC 14 §4.2](rfc-14-open-state.md#4.2%20Grace%20makes%20volatile%20state%20safe)) | not met: SMB reclaims only by `Reconnect`, which is never refused `NoGrace`; were it met, `STATUS_OBJECT_NAME_NOT_FOUND` as for `NoReclaim` |
| `ErrState` (`ReclaimConflict`) — a reclaim that conflicts with one already reclaimed in the same grace ([RFC 14 §4.2](rfc-14-open-state.md#4.2%20Grace%20makes%20volatile%20state%20safe)) | not met: a reconnect reclaims a persistent open its durable record holds, which no other reclaim can hold; were it met, `STATUS_OBJECT_NAME_NOT_FOUND` as for `NoReclaim` |
| `ErrState` (`StaleState`) — a FileId whose open was lost with its shard's open state ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)) | `STATUS_FILE_CLOSED` |
| `ErrState` (`Revoked`) | never met: an SMB client's record has no `Owner` (§16.4), so it has no revoked set, and an administrator's revoke deletes the record and closes its opens as an expiry does: a FileId of one is `ErrState` (`BadState`), below; every SMB grant covers opens, and at a recall's deadline is cut to none, never revoked ([RFC 14 §5.3](rfc-14-open-state.md#5.3%20A%20recall%20MUST%20end%20within%20a%20bounded%20time)); the fault, as for `ClientInUse` |
| `ErrState` (`BadState`) — a FileId whose open is gone: closed, a removed share's, a client's an administrator revoked, or never issued ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)) | `STATUS_FILE_CLOSED`; a durable reconnect naming it is `ErrState` (`NoReclaim`), below |
| `ErrState` (`StaleClient`) — the client's record expired, or was marked by a loss of a shard's open state ([RFC 14 §4.4](rfc-14-open-state.md#4.4%20Grace%20is%20per%20shard)) | `STATUS_FILE_CLOSED` for an open of that client |
| `ErrState` (`StaleChannel`): a `WRITE`, `SET_INFO` or `IOCTL` whose channel sequence is stale, or that replays a request still in flight under an earlier one (§6.5) | `STATUS_FILE_NOT_AVAILABLE` at once, never held pending |
| `ErrState` (`CreateInUse`) — a create naming a create ID another open of the client holds, not marked as a replay, a replay of a disconnected open, or a replay on another session or share than the open's ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)) | `STATUS_DUPLICATE_OBJECTID` |
| `ErrPerm` — an immutable or append-only file, or a change of owner, group or mode only a privileged caller or the owner may make ([RFC 7 §7.4](rfc-7-namespace-metadata.md#7.4%20The%20identity%20arrives%20resolved)) | `STATUS_ACCESS_DENIED` |
| `ErrWrongSecurity` — the share's policy does not admit the session's authentication ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)) | `STATUS_ACCESS_DENIED`, at tree connect and on any later request |
| `ErrState` (`NotYours`) | `STATUS_FILE_CLOSED`: the FileId names no open of this session |
| `ErrState` (`OpenMode`) — a read, a write or a size change through an open not granted it ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)) | `STATUS_ACCESS_DENIED` (MS-SMB2 3.3.5.12, 3.3.5.13, 3.3.5.21.1) |
| `ErrInstanceVersion`: an app instance version not above its open's (§6.4) | `STATUS_FILE_FORCED_CLOSED`, matched before `ErrShareViolation`, which it also is |
| `ErrInvalid` of a lease reconnect naming another file (§6.4) | `STATUS_INVALID_PARAMETER` |
| `ErrShareViolation` | `STATUS_SHARING_VIOLATION`; `STATUS_ACCESS_DENIED` for the rename or delete of a directory with an open child (§13), where a delete disposition on a directory that holds an entry is `STATUS_DIRECTORY_NOT_EMPTY` first |
| `ErrLocked` | `STATUS_FILE_LOCK_CONFLICT` for I/O; `STATUS_LOCK_NOT_GRANTED` for a lock asked to fail at once |
| `ErrRangeNotLocked` | `STATUS_RANGE_NOT_LOCKED`: an unlock element names a range the open does not hold; the elements before it stay unlocked (§7) |
| `ErrDeletePending` | `STATUS_DELETE_PENDING` |
| `ErrPastEnd` — a `QUERY_ALLOCATED_RANGES` from the file's end or past it, or one whose file is truncated while it runs | `STATUS_SUCCESS` with the ranges found before it, by that code's handler, since a success needs its reply; the table's own row is the fault, `STATUS_INTERNAL_ERROR` |
| `ErrLogonFailure`: a credential or account `SignIn` refuses at `SESSION_SETUP` (§4.1) | `STATUS_LOGON_FAILURE`, the protocol's logon failure ([RFC 18 §3.1](rfc-18-identity.md#3.1%20The%20authentication%20interface), [RFC 20 §4.4](rfc-20-adapters.md#4.4%20Identity)) |
| `ErrUnknownPrincipal` in a security descriptor (§11), a deleted principal or a bare number `Spell` cannot spell or a SID `Find` finds no principal for, or in a quota query's SID list ([Appendix E.1](#E.1%20Supported)) | decided by the handler in its own translation, outside this table, since the answer turns on where the principal stands ([RFC 20 §4.5](rfc-20-adapters.md#4.5%20One%20error%20table%20per%20protocol)): none on a query, which shows either as the null SID `S-1-0-0` (§16.3); on a set, `STATUS_INVALID_OWNER` or `STATUS_INVALID_PRIMARY_GROUP` for the owner or group, and `STATUS_INVALID_SECURITY_DESCR` for an entry (§11); on a quota query, none: the SID's entry is answered with its times and sizes zero; the table's own row, which the handlers answer before, is the fault, `STATUS_INTERNAL_ERROR` |
| `ErrState` (`NoRecall`): a lease or oplock acknowledgement with no break in flight (§6.2) | decided by the `OPLOCK_BREAK` handler in its own translation, outside this table, since both acknowledgements are that one command ([RFC 20 §4.5](rfc-20-adapters.md#4.5%20One%20error%20table%20per%20protocol)): `STATUS_UNSUCCESSFUL` for a lease, `STATUS_INVALID_DEVICE_STATE` for an oplock (§6.2); the table's own row, which the handler answers before, is the fault, `STATUS_INTERNAL_ERROR` |
| `ErrState` (`ClientInUse`) | never met: it refuses a client name whose record names another owner, and an SMB record names none (§16.4); the fault, `STATUS_INTERNAL_ERROR`, should one arrive |
| `ErrState` (`ClientBusy`) | never met: only `Destroy` answers it, and no SMB command calls `Destroy` (Appendix G); the fault, as for `ClientInUse` |
| `ErrState` (`RecordChanged`) | never met: only `AddSession` answers it, and SMB never calls it, its node being listed by `Connect` ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client), §16.4); the fault, as for `ClientInUse` |
| `ErrState` (`AdapterVersion`) | never met: an SMB record's `Adapter` bytes are empty (§16.4), and a node writes only a version every node of the installation reads ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)); the fault, as for `ClientInUse` |
| `ErrState` (`OldState`) | never met: it refuses a reference sequence older than the state's, and an SMB `OpenRef` names only the shard and the open ([RFC 14 §11.3](rfc-14-open-state.md#11.3%20Methods)), so its sequence is zero, the current one ([RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)); the fault, as for `ClientInUse` |
| `ErrState` (`LocksHeld`) | never met: it answers `ReleaseLockOwner`, which no SMB command calls (Appendix G), and a `FreeState` of live state, which no SMB handler calls; the fault, as for `ClientInUse` |
| `ErrState` (`BadSeqID`) | never met: it refuses an owner's number out of sequence, and an SMB request carries none: §16.4 maps no `Seqs`, which stay zero ([RFC 14 §2.8](rfc-14-open-state.md#2.8%20Owner%20sequences)); the fault, as for `ClientInUse` |

> decision: the largest file is 2^63 − 1 bytes over SMB, as over NFS
> ([RFC 21 §2.3](rfc-21-nfs.md#2.3%20Transfer%20sizes)). MS-FSA leaves the limit to the volume, and
> NTFS's is no limit of this store's; naming it would refuse over SMB a write
> that NFS stores in the same file. The cost: smbtorture `smb2.rw.invalid`,
> which the SMB adapter passes at v1, fails (§18). State a lower limit if a
> client is shown to depend on NTFS's.

SMB clients do not retry a request on their own, so every condition that may
clear by itself is held pending, never answered as a failure the client would
show the user. A share's journal limit is a bound on local space that offload
drains, so it is held pending like a full journal; only a logical quota and a
permanent capacity cause do not clear by themselves and are answered at once. Which capacity refusals are
`ErrDelay`, and which become `ErrNoSpace`, is RFC 8 §10.2's one table
([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)).

**A read-only share narrows an open; it refuses only a write.** A share, or a
client rule, that narrows the caller to read-only
([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)) leaves
every open that asks only for rights in
[RFC 19 §3.2](rfc-19-authorization.md#3.2%20The%20share%20ceiling)'s read row
as it was: a `CREATE` asking `MAXIMUM_ALLOWED`, or only rights in that row, with
a disposition that opens an existing file, is
granted, with every right outside RFC 19's read row stripped from its granted
access and from `MaximalAccess`. A `CREATE` that asks such a right explicitly,
`DELETE` for a delete on close and `WRITE_DAC` among them, or whose
disposition creates, overwrites or supersedes (`FILE_CREATE`, `FILE_OPEN_IF`
where the file is missing, `FILE_OVERWRITE`, `FILE_OVERWRITE_IF`,
`FILE_SUPERSEDE`), and every write through the tree and every set-information that
makes a call to the service, is `ErrReadOnly`, as [RFC 19 §3.1](rfc-19-authorization.md#3.1%20One%20request%2C%20in%20order)'s
step 2 refuses it. A write a user's own `read` grant refuses is `ErrAccess`,
`STATUS_ACCESS_DENIED`.

> decision: a read-only narrowing grants a `MAXIMUM_ALLOWED` open, as Explorer
> often sends, the read row rather than refusing it, so browsing the share
> works, and answers a write `STATUS_MEDIA_WRITE_PROTECTED`, where
> Samba answers `STATUS_ACCESS_DENIED`, because the Linux SMB client maps it to
> `EROFS`, so a user sees "read-only file system" and an administrator looks at
> the share, not at file modes, as NFS's `NFS4ERR_ROFS` tells them. Withdraw the status,
> answering `STATUS_ACCESS_DENIED`, if a Windows application is found that
> mishandles the write-protected status.

**Chains and `core`'s own refusals.** Of the held errors the service returns
before the last member of a chain, only a `CREATE` held on a lease or oplock
break pends (`HoldCodec.Pends(h, err)` true, MS-SMB2 3.3.5.2.7); any other is answered
`STATUS_INTERNAL_ERROR`, as Windows answers it, never with a hold row's cap
status. A member still in the service when the interim timer fires always
pends ([RFC 20 §4.7](rfc-20-adapters.md#4.7%20Wiring%3A%20what%20a%20protocol%20plugs%20into%20%60core%60)).
`core`'s refusals
([RFC 20 §4.7](rfc-20-adapters.md#4.7%20Wiring%3A%20what%20a%20protocol%20plugs%20into%20%60core%60)'s
`Errors()`) map as: `ErrNotSupported` and `ErrVersion` to `STATUS_NOT_SUPPORTED`;
`ErrNoSession` to `STATUS_USER_SESSION_DELETED`; `ErrNoTree` to
`STATUS_NETWORK_NAME_DELETED`; `ErrExpired` to `STATUS_NETWORK_SESSION_EXPIRED`;
`ErrNotLast`, and `ErrReplyTooBig`, which never reaches SMB since a chain
sends early rather than refuse, to `STATUS_INTERNAL_ERROR`; `ErrTooManyPending`
to `STATUS_INSUFFICIENT_RESOURCES`; `ErrDecode` to `STATUS_INVALID_PARAMETER`,
in a row naming no command or dialect, which RFC 20 §4.7's `NewErrorTable`
demands of every table; `ErrCancelled` to `STATUS_CANCELLED` (MS-SMB2
3.3.5.16), which also ends a parked pipe `READ` whose pipe closes, in a row
naming no command or dialect, which its `NewOpTable`
demands of a table that holds; `ErrDraining` and `ErrMoved`, unless the
request already had its interim, to an interim `STATUS_PENDING` that grants the request's credits, and the credits of the
chain members after it, which do not run and of which `core` reads only the
headers (`HoldCodec.Interim`'s `after`), and that no final response ever
follows (§14's Witness move, **(cluster)**, comes first). A parked request ended by a drain
gets no final response either, its interim having gone out when it parked: a waiting lock has `CancelLock` called first, and one it reports
granted is answered success. On a continuously available share the client
replays the lock or the notification once it reconnects, so the application
sees no `ERROR_OPERATION_ABORTED`. `ErrNotNegotiated` and `ErrTooLong` map to
`STATUS_INTERNAL_ERROR`, and neither is met: a command before `NEGOTIATE` closes
the connection unanswered, and only a compound's row raises `ErrTooLong`.
`ErrNoFH` maps to `STATUS_INVALID_HANDLE`, the answer to a related member with
no `FileId` to inherit (MS-SMB2 3.3.5.2.7.2).

**A reply's header** is its request's, with `SMB2_FLAGS_SERVER_TO_REDIR` set;
of the request's flags it keeps only `SMB2_FLAGS_RELATED_OPERATIONS`,
`SMB2_FLAGS_PRIORITY_MASK`, `SMB2_FLAGS_DFS_OPERATIONS` and
`SMB2_FLAGS_REPLAY_OPERATION`. The reply to a request the server puts off
takes the async form, with the async ID the server chose. Any other reply takes
the sync form (MS-SMB2 3.3.4.4, 3.3.5.2), with `Reserved` and `TreeId` zero for a
request that arrived in the async form, whose async ID's bytes name no tree
connect.

**A status's body.** A reply whose status is not success is MS-SMB2 2.2.2's
error response, which the header codec writes after the header, and a command's
encoder handed no reply writes nothing
([RFC 20 §4.7](rfc-20-adapters.md#4.7%20Wiring%3A%20what%20a%20protocol%20plugs%20into%20%60core%60)'s
`HeaderCodec.Encode`). The exceptions are the command's encoder's, and the
header codec leaves them to it. They are the statuses
[MS-SMB2 3.3.4.4](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-smb2/41295064-be3f-41dc-9aa5-f68545f945f0) does not
count as failures: `STATUS_MORE_PROCESSING_REQUIRED` in a `SESSION_SETUP`
response; `STATUS_BUFFER_OVERFLOW` in a `QUERY_INFO` response that carries
information (one whose buffer takes no entry of a list carries none, and is a
failure), in an
`FSCTL_PIPE_TRANSCEIVE`, `FSCTL_PIPE_PEEK` or `FSCTL_DFS_GET_REFERRALS`
response, and in a `READ` response on a named pipe; `STATUS_INVALID_PARAMETER`
in an `FSCTL_SRV_COPYCHUNK` or `FSCTL_SRV_COPYCHUNK_WRITE` response returning an
`SRV_COPYCHUNK_RESPONSE`; `STATUS_NOTIFY_ENUM_DIR` in a `CHANGE_NOTIFY` response.
They are also `STATUS_BUFFER_OVERFLOW` in an `FSCTL_GET_REPARSE_POINT` response,
which this server serves (Appendix F) and Windows answers so (MS-SMB2
Appendix A, note 244), and in an `FSCTL_QUERY_ALLOCATED_RANGES` response that
holds the ranges that fit (below), and an error response carrying the command's
error data,
as `STATUS_STOPPED_ON_SYMLINK`'s does ([§12.4](#12.4%20Reparse%20points)) and
`STATUS_BUFFER_TOO_SMALL`'s to a security `QUERY_INFO`, the size needed
([§11](#11.%20Security%20descriptors)), and to an `IOCTL`, the least size its
control code answers in ([§12.4](#12.4%20Reparse%20points)): the `CREATE`, `QUERY_INFO` or `IOCTL` handler
returns its reply beside that status, as RFC 20 §4.7 lets an NFSv3 failure
return its WCC data, and that command's encoder writes the whole error response,
with the symlink error data (MS-SMB2 2.2.2.2.1) or the size needed; the header codec writes the
generic one, when the handler marks none. The
named-pipe `READ` case never arises here: a pipe `READ` that does not fit is
answered a short read with `STATUS_SUCCESS` ([§3.3](#3.3%20Sizes%20and%20credits)).
Nor does the `FSCTL_DFS_GET_REFERRALS` case: Appendix F answers that control
code `STATUS_FS_DRIVER_REQUIRED`.
The error table marks MS-SMB2 3.3.4.4's pairs above, and `STATUS_BUFFER_OVERFLOW`
in an `FSCTL_GET_REPARSE_POINT` response, `NotFailure`; an
error response that carries error data, as those do, stays a failure
([RFC 20 §4.3](rfc-20-adapters.md#4.3%20A%20handler%20makes%20at%20most%20one%20mutating%20call)).
A failure of a `SESSION_SETUP`, a `TREE_CONNECT` or a `CREATE`, which make what the
related members after them inherit, is those members' answer too, and they don't
run. So is the refusal of any request for its session, its credits or its tree, by
`Unwrap`, `Admit` or `Router.Route`, which leaves them none to run on. A member
that is signed, or an `ECHO` whose session is not 0, is refused first for a
session the connection does not hold ([§4.1](#4.1%20Signing%20in)): after a
sign-in that failed, `STATUS_USER_SESSION_DELETED`. After any
other failure they run on the session, tree and file the chain has, so the `CLOSE`
that ends a chain closes its file after a command that failed or that the server
does not serve. The chain's file is the
one its last `CREATE` made or, before any, the one its first request's FileId named,
also where its handler refused that request for something else. Where that FileId named no
open, a related member that needs a file is `STATUS_FILE_CLOSED`, and where no
request before it named or made one, `STATUS_INVALID_HANDLE` (MS-SMB2 3.3.5.2.7.2). A
request refused before its handler, as one not served or that does not decode, named none.

> ponytail: the related members after a request that got no session or no tree are
> answered that request's status, where MS-SMB2 3.3.5.2.7.2 has
> `STATUS_INVALID_PARAMETER`, so smbtorture's `smb2.compound.invalid2` fails (§18).
> The client is told of the failure either way. The upgrade is a status of the
> protocol's own for them, beside `Op.FailsRelated`.

Each pair reaches the runner as an error its handler returns beside the reply
its encoder writes the body from
([RFC 20 §4.7](rfc-20-adapters.md#4.7%20Wiring%3A%20what%20a%20protocol%20plugs%20into%20%60core%60)'s
`Invocation.Encode`): a file or file system `QUERY_INFO` whose output buffer
holds the class's fixed part but not all of it returns the information cut to
the buffer, an entry of a list whole or not at all, with an error of its own,
never a success its encoder truncates, so the runner reads the verdict from the
row alone. Each pair's error is its own,
a typed value only that pair's handler returns, never
`ErrInvalid` or another class sentinel, since an `IOCTL` row names the command
and not the FSCTL (RFC 20 §4.7's `ErrorRow`): copychunk's
`STATUS_INVALID_PARAMETER` with an `SRV_COPYCHUNK_RESPONSE` maps from a value
of its own, while a plain copychunk failure with the same status, as a
`MaxOutputResponse` below the response's 12 bytes (MS-SMB2 3.3.5.15.6), stays
one, and `STATUS_BUFFER_OVERFLOW` in an
`FSCTL_QUERY_ALLOCATED_RANGES` response whose buffer holds at least one range
but not every one the queried range has ([MS-FSA's `FSCTL_QUERY_ALLOCATED_RANGES`](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-fsa/385dec98-90fe-477f-9789-20a47a7b8467); below one range it is
`STATUS_BUFFER_TOO_SMALL`) is not in 3.3.4.4's list and stays a failure.
It is still answered with an `IOCTL` response, not the error body:
its output buffer holds the ranges that fit (MS-SMB2 3.3.5.15), which the
handler returns beside the status and the `IOCTL` encoder writes. The Linux client's `SEEK_DATA` asks with room for one range and takes
that status as success, so with the error body it would read "no data left" and
a sparse-aware copy would lose data. The
totality test pins the table's `NotFailure` rows to exactly the pairs marked
above, less two that never arise here, the named-pipe `READ`'s and
`FSCTL_DFS_GET_REFERRALS`'s
([RFC 20 §7.3](rfc-20-adapters.md#7.3%20The%20error%20tables%20are%20total)).
A `SESSION_SETUP` answered `STATUS_MORE_PROCESSING_REQUIRED` is no failure, so
a related member after it reaches `Unwrap`, which looks its inherited session
up before it checks any signature (RFC 20 §5.5). A new session still in setup
is `InProgress` (MS-SMB2 3.3.5.5.1), and on such a session MS-SMB2 3.3.5.2.9
has the server "continue to process the SMB2 LOGOFF, SMB2 CLOSE, and SMB2 LOCK
commands" and fail any other: `Unwrap` lets those three through, and refuses
any other with `ErrNoSession`, `STATUS_USER_SESSION_DELETED`, which splits the
chain
([RFC 20 §4.7](rfc-20-adapters.md#4.7%20Wiring%3A%20what%20a%20protocol%20plugs%20into%20%60core%60)).
A related `CLOSE` or `LOCK` inherits neither a tree nor a `FileId` from the
`SESSION_SETUP` before it (MS-SMB2 3.3.5.2.7.2), so it is refused at RFC 20's
`check`, which runs before `Resolve`
([RFC 20 §4.7](rfc-20-adapters.md#4.7%20Wiring%3A%20what%20a%20protocol%20plugs%20into%20%60core%60)'s
pipeline), before any open is looked up; a `LOGOFF` ends the setup. A session
being re-authenticated keeps its state until a leg succeeds
(re-authentication in place, §4.1): a valid one stays valid, as MS-SMB2
3.3.5.5.2 leaves it, its keys and identity unchanged, so a related member
after its leg runs as the identity the session already holds, which gains it
nothing; an expired one keeps §4.1's rule for an expired session, though
3.3.5.5.2 sets it `InProgress`, so a client can go on releasing what it holds
while it renews. A bind naming it then is refused as §4.2's table says for a
session being re-authenticated, not as for an expired one. A binding
leg (`SMB2_SESSION_FLAG_BINDING`, §4.2) is no re-authentication: a bind adds
the session to its connection's session table, and the connection to the
session's channels, only once it succeeds (MS-SMB2 3.3.5.5.3). Until then
`Unwrap` refuses every related member after it, `LOGOFF`, `CLOSE` and `LOCK`
included, with `ErrNoSession`, `STATUS_USER_SESSION_DELETED`, the status
3.3.5.2.9 gives a session the connection does not hold.

> decision: a member on a session in setup is answered
> `STATUS_USER_SESSION_DELETED`, the status 3.3.5.2.9 gives a session it does
> not find. MS-SMB2 leaves the code to the implementation, and Windows answers
> `0x80090302` under GSS-API (Appendix A, note 273). Withdraw it if a client
> is seen to act on Windows' code.

> decision: the symlink error data reaches the wire through the `CREATE`
> reply, and the size a security query or a control code needs through the
> `QUERY_INFO` or `IOCTL` reply, as an NFSv3 failure returns its WCC data
> beside its error. The handler marks the request's state when its command's
> encoder writes the body, and the header codec, which would otherwise append
> the error response, takes the mark: the command and the status cannot say it,
> since a copy past the server's limits and one that does not decode share both.
> `HeaderCodec.Encode` is unchanged.

**Malformed headers.** A message shorter than the 64-byte SMB2 header, a header
whose command code no request carries (MS-SMB2 2.2.1.2), and a
protocol ID the server does not read (it reads SMB2's, the transform header's,
[§4.1](#4.1%20Signing%20in), and an SMB1 `NEGOTIATE`'s,
[§3.1](#3.1%20Dialects)) close the connection with no error response; an
encrypted message's inner headers close it as RFC 20 §4.1's unwrap row says.
A request carries one of the codes of 2.2.1.2's table, `NEGOTIATE` to
`OPLOCK_BREAK`: MS-SMB2 3.3.5.2.6 disconnects for a code outside 2.2.1, and
the asynchronous header's table (2.2.1.1) adds only
`SERVER_TO_CLIENT_NOTIFICATION` (0x0013), which "is sent by the server"
(2.2.44.1). A request carrying it matches no request structure of MS-SMB2
section 2, which 3.3.5.2.6 fails with `STATUS_INVALID_PARAMETER` and lets the
server disconnect for, so the server closes on it as on any other code no
request carries.
Any other, a `StructureSize`
other than 64, or a `NextCommand` that is not a multiple of 8, is non-zero and
below 64, the header's size, or leaves no room for a header before the
message's end, is answered `STATUS_INVALID_PARAMETER` from the
row for `ErrDecode` (MS-SMB2 3.3.5.2.6), once its message ID is taken
([§4.1](#4.1%20Signing%20in)): `NextCommand` is the offset "to the
start of the subsequent 8-byte aligned SMB2 header" (2.2.1.2), and one below
64 points inside the header it ends. A `NextCommand` so refused ends the chain
there, and the connection closes once the replies before it are sent
([RFC 20 §4.7](rfc-20-adapters.md#4.7%20Wiring%3A%20what%20a%20protocol%20plugs%20into%20%60core%60)).

**The fault status**
([RFC 20 §4.5](rfc-20-adapters.md#4.5%20One%20error%20table%20per%20protocol)) is
`STATUS_INTERNAL_ERROR`.

**What runs while draining** is each command's `Role`
([RFC 20 §4.7](rfc-20-adapters.md#4.7%20Wiring%3A%20what%20a%20protocol%20plugs%20into%20%60core%60)):
releases are `CLOSE`, `LOGOFF`, an `OPLOCK_BREAK` acknowledgement of an oplock or a
lease, and per request a `LOCK` whose elements unlock; flushes are `FLUSH`, as
NFS's `COMMIT` is, and per request a `WRITE` through an open under a break,
which the break waits on. Every other command is refused with the drain's
error.

> decision: a drain's refusal is an interim `STATUS_PENDING` that grants the
> request's credits and is never followed by a final response, not silence.
> A request left with no response at all spends its `CreditCharge` and gets
> none back, so a client that kept sending through a drain would reach zero
> and could not send the break acknowledgement or the flushing `WRITE` the
> drain lets through; MS-SMB2 3.3.4.1.2 grants an asynchronous request's
> credits in its interim, so the floor of §3.3 holds in a drain too. The
> interim holds no bytes and no worker, is counted against no floor and not
> against the pending ceiling, and ends when the connection closes as the
> adapter stops. It costs an async ID per refused request, and a `CANCEL` of
> it gets no response. The client replays the request after it reconnects, as
> after no response. The ceiling: when the only node stops on a share that is
> not continuously available, a durable open does not survive the restart
> ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)),
> so a write refused through it finds no open on its replay, and its data is
> lost, not delayed, unless the client opens the file again by name, as the
> Linux client does. Withdraw it if a client is found that does not replay a
> request left pending across its reconnect.

### 16.6 Testing

The translations are tested as RFC 20 §7 says, as pure functions with no
service, before any wire suite runs:

- **Golden vectors per table.** One golden file per table of this chapter —
  sessions (§16.1), request IDs (§16.2), attribute bits, times and ids
  (§16.3), every row of §16.4's table, and every row of §16.5's — asserts
  SMB request → neutral call → SMB reply, byte for byte.
- **Every mapping is total.** Property tests: every SMB input in each decoded
  field maps to a neutral value or a named refusal; every neutral error in
  `vfs.Errors()` has an SMB status (RFC 20 §7.3); access and share masks,
  grant levels and lock elements round-trip.
- **The SMB2 codec is tested once, for every command.** One golden-vector
  suite and one fuzz target cover every command, create and negotiate context,
  control code and information class, the target checking the generated
  decoder against a second, written by hand
  ([RFC 20 §5.4](rfc-20-adapters.md#5.4%20How%20codecs%20are%20tested)); no
  command has a codec test of its own. The targets below are the
  translations'.
- **Every decoder is fuzzed.** Native Go fuzz targets (`testing.F`) over the
  translation of create contexts (`DHnQ`, `DH2Q`, `DH2C`, `RqLs`,
  `AppInstanceId`), access and share masks, `LOCK` elements, security descriptors, and the
  `Adapter`-bytes decoder fed truncated, corrupt, older- and newer-version
  bytes: no panic, and each input either yields a valid neutral request or a
  refusal, never a misread value.

| Requirement | Check | Fails without the rule |
| --- | --- | --- |
| §16.1–§16.5 translation vectors | The golden files and property tests above. | a create context, mask or status left unmapped, or a mapping that differs between two handlers |
| §16.4 decoders fuzzed | The fuzz targets above, each with its seed corpus. | a decoder that panics, or reads another version's bytes as its own |
| §16.4 NLM against an SMB byte-range lock | Hold an NLM lock, take an overlapping SMB byte-range lock: refused; and the reverse. An SMB write into the NLM range is admitted (NFS locks are advisory) while an NFSv3 write into the SMB range is refused. | a lock conflict decided within one protocol only |
| §16.4 SMB deny-write against an NFS write open | Hold an SMB open with `FILE_SHARE_READ` only and no lease; open the file for write over NFSv4 and write it over NFSv3: refused, `NFS4ERR_SHARE_DENIED` and `NFS3ERR_ACCES`; close the SMB open and both succeed. | a deny mode enforced within one protocol only |
| §16.4 persistent state | Fail the primary over under a persistent open with a lease and locks, reconnect: open, lease and locks as left. Open delete-on-close, revoke the client: the open is released and the pending delete runs as its marker. | a reconnect that loses the lease |
| §3.3 parked pipe `READ` | Bind to `\pipe\srvsvc`, send a 64 KiB `READ` on the empty pipe so it parks, then write a `NetShareEnumAll` request whose reply is larger than 4 KiB, with a client that reports each `READ`'s status: the parked `READ` returns a short read with `STATUS_SUCCESS`, and the `READ`s after it return the rest. | a parked pipe `READ` that answers `STATUS_BUFFER_OVERFLOW` where an unparked one answers a short read |
| §16.5 a non-failure in a chain | On a file whose name is longer than 2 characters, send `CREATE`, then a related `QUERY_INFO` for `FileAllInformation` with a 104-byte output buffer, MS-FSA's minimum for that class, which holds the fixed part but not the whole name, then a related `CLOSE`: the `QUERY_INFO` answers `STATUS_BUFFER_OVERFLOW` with the name cut to the buffer, the `CLOSE` answers `STATUS_SUCCESS`, and the open is gone (a `READ` on its `FileId` answers `STATUS_FILE_CLOSED`). A fixed-size class, or a buffer below the minimum, would answer `STATUS_INFO_LENGTH_MISMATCH`, a failure, so the row names this class and size. | a related member refused after a `QUERY_INFO` whose status is not success, which leaves the open behind |
| §16.5 a failure an `IOCTL` shares | Mark a file sparse (`FSCTL_SET_SPARSE`) and write two data ranges with a hole between of at least 64 KiB, aligned to 64 KiB, as a Windows reference needs to report a hole. Send `CREATE`, then a related `IOCTL` `FSCTL_QUERY_ALLOCATED_RANGES` over the file with a 16-byte output buffer, then a related `CLOSE`: the `IOCTL` answers `STATUS_BUFFER_OVERFLOW` with the first range in its output buffer, the `CLOSE` answers `STATUS_SUCCESS`, and the open is gone (a `READ` on its `FileId` answers `STATUS_FILE_CLOSED`). The file is marked sparse so the row holds against a server that reports a file not marked so as one range, which would fit. | a failure that cancels the `CLOSE` after it, which leaves the open behind; an error body in place of the ranges that fit |
| §16.5 a copychunk failure in a chain | Open a file and take its resume key (`FSCTL_SRV_REQUEST_RESUME_KEY`). Send `FSCTL_SRV_COPYCHUNK` on that open with a `MaxOutputResponse` of 8 bytes, below the 12-byte `SRV_COPYCHUNK_RESPONSE`, then a related `CLOSE`: the `IOCTL` is a plain `STATUS_INVALID_PARAMETER` failure (MS-SMB2 3.3.5.15.6), the status of copychunk's `NotFailure` pair, with the ERROR response, and the `CLOSE` answers `STATUS_SUCCESS`. | copychunk's limits sent as the body of a plain failure with their status; a failure that cancels the `CLOSE` after it |
| §16.5 a session in setup | Send a `SESSION_SETUP` for a new session that the server answers `STATUS_MORE_PROCESSING_REQUIRED`, then a related `TREE_CONNECT`: it is refused at `Unwrap` with `STATUS_USER_SESSION_DELETED`, in a record of its own, its response's `SessionId` the new session's, and no tree is connected; a related `CLOSE` in its place is refused, and no open is closed. Then re-authenticate a valid session with a leg answered `STATUS_MORE_PROCESSING_REQUIRED`, followed by a related `TREE_CONNECT`: it runs as the identity the session already holds. Repeat on an expired session: the `TREE_CONNECT` is refused `STATUS_NETWORK_SESSION_EXPIRED`, §4.1's rule. Bind a second connection to a valid session with a leg answered `STATUS_MORE_PROCESSING_REQUIRED`, followed by a related `LOGOFF`: it is refused with `STATUS_USER_SESSION_DELETED`, and the session still serves its first connection. | a related member run on a new session that has not finished its setup, or on a connection not yet bound to its session, or one refused on a valid session mid re-authentication |
| §4.1 a request with no session | On a connection that has negotiated and set up no session, send a `TREE_CONNECT` to a share with `SessionId` 0, then one with a `SessionId` the server never issued: both are `STATUS_USER_SESSION_DELETED`, and no tree is connected. Send an unsigned `CANCEL` with `SessionId` 0 naming no outstanding request, then a `TREE_CONNECT` with `SessionId` 0: the only response is the `TREE_CONNECT`'s `STATUS_USER_SESSION_DELETED`. Once a session is set up, an unsigned `ECHO` with `SessionId` 0 is answered `STATUS_SUCCESS`, and one with a `SessionId` the server never issued is `STATUS_USER_SESSION_DELETED`. | a command that reaches a share without a sign-in; a `CANCEL` answered; an `ECHO` let through on a session the connection does not hold |
| §4.1 sessions in setup | On one connection holding one authenticated session, send 65 first `SESSION_SETUP`s, each an NTLM `NEGOTIATE` leg, and no `AUTHENTICATE`: the first 64 answer `STATUS_MORE_PROCESSING_REQUIRED` and the 65th `STATUS_INSUFFICIENT_RESOURCES`. Past 60 s, in a `testing/synctest` bubble, the `AUTHENTICATE` for the first is `STATUS_USER_SESSION_DELETED` and a new first leg is answered `STATUS_MORE_PROCESSING_REQUIRED`. After the connection closes, the adapter holds no session in setup. On another connection holding one authenticated session and 64 in setup, re-authenticate the authenticated one and stop after the first leg: the leg is answered `STATUS_MORE_PROCESSING_REQUIRED`, and past 60 s the session still serves a request. A later leg of that re-authentication then tears the session down. Abandon a binding the same way: past 60 s the session still serves its first connection. | sign-in state that piles up when clients never finish, or an abandoned re-authentication that ends a working session |
| §4.1 mechanisms named | Read the `NEGOTIATE` response's list, to an SMB1 client and on each dialect, on a server with no key, with an `nfs` key alone, with an imported `cifs` key, and joined with a `cifs` name on the machine account, the joined one in what `ServerNames` says: NTLM alone for the first two, Kerberos first for the others. | a macOS client that never offers Kerberos, or one sent to a KDC for a ticket the server cannot check |
| §4.1 mechanism list | Sign in with NTLM inside SPNEGO with a MIC flagged, with `mechListMIC` intact, altered and removed: only the first succeeds. Offer Kerberos first and fall back to NTLM without `mechListMIC`, and rewrite a Kerberos-first list to NTLM alone with a MIC flagged: both are `STATUS_LOGON_FAILURE`. Sign in with a bare NTLMSSP exchange: it succeeds. | a downgraded mechanism list accepted, or the Linux client refused |
| §4.1 CHALLENGE names | Read the `CHALLENGE`'s AV pairs and `TargetName` on a server not joined and on a joined one; on the one not joined, change `identity.netbios_name` and read them again: each value is the table's, the new name included. | a name the client echoes that routes nowhere, or a stale one |
| §4.1 keyless sessions | Send an empty `AUTHENTICATE`; `GUEST` with an empty response and with the empty password's; `guest` with a wrong password; another name with an empty response; an empty user name with a response. Assert a null session that reaches only `IPC$`, two guest sessions, and `STATUS_LOGON_FAILURE` for the last three; and `identity_authentications_total` up by one for `anonymous`, two for `guest` and one for `invalid` ([RFC 18 §3.6](rfc-18-identity.md#3.6%20Anonymous%20and%20guest%20sessions)). | a failed password that becomes a guest session, a user's sign-in taken for a guest, or a setup the adapter never reports |
| §16.4 end to end | smbtorture, the Windows Protocol Test Suites, the platform clients and fsfuzz run through `dt` ([RFC 29](rfc-29-test-harness.md)) as the end-to-end layer above the vectors and fuzz targets, green at §18's release goal. | a translation correct in vectors but wrong against a real client |

### 16.7 Monitoring

The adapter's metrics and request span are
[RFC 20 §10](rfc-20-adapters.md#10.%20Observability)'s, recorded in `core`
under [RFC 25](rfc-25-observability.md)'s conventions; these are their SMB
rows, all with `protocol="smb"`
([RFC 25 §2.4](rfc-25-observability.md#2.4%20Labels)). No share, client,
session, file or principal label.

| Answers, for SMB | Metric | Type |
| --- | --- | --- |
| SMB inputs refused as unmappable, by `reason`: the table that refused it — `identity`, `attribute`, `open`, `create_context`, `lock`, `security_descriptor` | `adapter_translation_refused_total{protocol, reason}` | counter |
| neutral errors spelled as SMB statuses, by the neutral error, from the service's closed error set (§16.5) | `adapter_status_mapped_total{protocol, error}` | counter |
| errors no row of §16.5 maps, answered `STATUS_INTERNAL_ERROR`; any nonzero is a bug | `adapter_unmapped_errors_total{protocol}` | counter |
| `Adapter` bytes that failed to decode, by `reason` (`truncated`, `corrupt`, `unknown_version`); any nonzero is an alert | `adapter_record_decode_failures_total{protocol, reason}` | counter |
| `CREATE` and `LOCK` replays answered from the record (§6.5), a `CREATE`'s read from `OpenResult.Replayed` | `adapter_record_replays_total{protocol}` | counter |

**The request span.** One per SMB2 message, named `adapter.smb.<COMMAND>`, or
`adapter.smb` for one refused before `Route` or whose command its table lacks
(RFC 20 §10.2), with
the service's span below it
([RFC 25 §6.1](rfc-25-observability.md#6.1%20Spans)). Each member of a
compound chain is a request of its own, with its own request span and no
child per command ([RFC 20 §10.2](rfc-20-adapters.md#10.2%20Spans)). A request held pending
keeps its span across its re-runs, one child per attempt. Its attributes are
closed sets: protocol, dialect, command, NT status, the neutral error or
result, request and reply bytes, and the stage that refused. Never a path, a
name, a SID, a principal or a client address
([RFC 25 §5.4](rfc-25-observability.md#5.4%20What%20is%20never%20logged)).

## 17. Invariants

| # | Invariant |
| --- | --- |
| S1 | SMB1 and SMB 2.0.2 are never negotiated. |
| S2 | Session keys, channels, credits and tree connects live on one gateway node and are never stored; a session's channels are all on that node. |
| S3 | A FileId's persistent half names an RFC 14 open resolvable on any node. |
| S4 | A durable or persistent reconnect succeeds only for the open's principal, share, `CreateGuid` and lease key, and, for an open under a lease, its `ClientGuid` and, unless it is delete on close or its name was cleared, its file name (§6.4). |
| S5 | No worker waits on a break: a conflicting request goes async and the adapter completes it. |
| S6 | Every oplock and lease is an RFC 14 caching grant, visible to NFS. |
| S7 | Timestamp suspension is held with the open at the primary. |
| S8 | A name not valid UTF-8 is never shown through SMB under a substitute spelling. |
| S9 | Every SMB object the adapter maps names a record another RFC owns; the adapter keeps no durable state but the opaque `Adapter` bytes of those records, reached through the service. |
| S10 | A write on a persistent open, on an open while it is write-through, or on any open on a continuously available share, is stable before it is acknowledged (S22); a durable open is never reconnected after its primary is lost. |
| S11 | Every session signs or encrypts every request after setup; no share carries its own signing setting. |
| S12 | A break ends before the request waiting on it: the pending deadline exceeds the break deadline. A timed-out break downgrades the grant and leaves its opens open, but for disconnected durable opens that are not persistent, which close. |
| S13 | A sharing violation against a handle-cached open is decided only after handle caching is broken. |
| S14 | A durable reconnect is routed by the FileId's persistent half; a previous session held on the node is torn down before the new one completes. |
| S15 | No SMB field carries a `FileID`; the SACL is read or changed only by an administrator, or through an open that was granted the right while its caller was one; `ChangeTime` is never suspended. |
| S16 | A recursive watch reports a change in every shard below its directory, with its detail in the watched shard and as `STATUS_NOTIFY_ENUM_DIR` from another (cluster). |
| S17 | No name with a character MS-FSCC forbids, and no device name, is created from SMB. |
| S18 | Each snapshot reports its own volume serial and file ids, never the live share's or another snapshot's. |
| S19 | A null session reaches no share but `IPC$`; a guest session reaches `IPC$` and only shares whose policy enables guest access and that do not encrypt, decided at `TREE_CONNECT`. |
| S20 | An SMB client record is one `ClientGuid`, or one authenticated session of an all-zero one, and holds no principal; every check of who may use an open is against the open's principal. |
| S21 | A waiting lock has no deadline, and is answered other than as granted only after `CancelLock` returns or once `Revoked` ended the wait; a request refused `ErrGrace` is held until grace ends plus 35 s. |
| S22 | A stability reply waits for the journal sync of its range, the existence commit of every pending overwrite of committed content in it, and, where its range covers committed content, a recorded sync mark covering the sync; a loss of acknowledged writes fails the next `FLUSH` of every open across it, once. |
| S23 | A share's journal limit is held pending like a full journal; a transient capacity refusal is held up to `pending_timeout` and answered `STATUS_DISK_FULL` only there; only a logical quota or a permanent cause is answered at once. A request refused for a frozen share is held until the freeze ends plus 35 s. |
| S24 | A copy or clone of overlapping ranges of one file, or a duplicate-extents over `clone_max_len`, is `STATUS_INVALID_PARAMETER` and changes nothing; one across namespaces is `STATUS_NOT_SUPPORTED`; duplicate-extents is atomic, copychunk runs in bounded chunks. |
| S25 | No replay is matched by message ID; a replayed `WRITE`, `SET_INFO` or `IOCTL` never runs beside a call still in flight under an earlier channel sequence, and once it has run under a newer sequence the original never runs after it; a change notification names a file only as a listing would. |
| S26 | A missed break fences the machine's caching for 90 s, not for the life of its record; at the grant budget no new grant is offered and none held is broken. |
| S27 | A held request's credits are granted in its interim response and its final response grants none, except a call still in the service past the pending ceiling, or past its floor with the pool spent, whose interim grants only what keeps the client's balance at one and whose final response grants the rest, and a `NEGOTIATE`, a `SESSION_SETUP` or a `TREE_CONNECT`, which gets no interim and whose one response grants them (§16.5); a connection may always hold 256 requests and 32 MiB of receive charge, each counted at its record's whole charge, more only from the node's hold pool, and a request whose hold starts on an error the service returned, past its floor with the pool spent, is `STATUS_INSUFFICIENT_RESOURCES`, while a call the interim timer finds still in the service there is not refused and keeps its receive reservation. |
| S28 | Privilege applies to a backup- or restore-intent `CREATE` and every request through its handle, never to another handle or to `MaximalAccess`; take-ownership is a right, not a privilege. |
| S29 | A successful durable or persistent reconnect attaches the open to the reconnecting session; an open names its session by node, node epoch and session ID; a moved persistent open's timeout starts at its own client's first tree connect to its share at the new owner. |
| S30 | Times and DOS attributes set through an open whose grant holds `FILE_WRITE_ATTRIBUTES` store the client's values, whoever owns the file; an EA set and a delete-on-close's unlink are decided by the open's grant. |

## 18. Conformance

| Requirement | Check | Fails without the rule |
| --- | --- | --- |
| §3.1 dialects | An SMB1-only and a 2.0.2-only negotiate are refused; a 3.1.1 client gets SHA-512 and the first cipher of the server's order that it offers. Mount from Linux at 3.1.1, whose client offers AES-128-GCM and AES-256-GCM: assert success. | an SMB1 fallback left in, or AES-256 chosen for a Linux client |
| §3.1 server GUID | Negotiate, restart the node, negotiate again: assert one `ServerGuid`, the installation's ID. **(cluster)** Negotiate with a second gateway node: assert the same one. | a GUID drawn at each start, or the node's own ID |
| §4.1 signing | Negotiate from 2.1, 3.0 and 3.1.1 clients; assert `SMB2_NEGOTIATE_SIGNING_REQUIRED` in every response. After session setup, send an unsigned, unencrypted request; assert `STATUS_ACCESS_DENIED`. Replay a message ID already answered, with a bad signature: assert the connection closed and no second signed response for that ID. Set up a null session and a guest one: assert each `TREE_CONNECT` to `IPC$` succeeds and to a data share without the guest flag is `STATUS_ACCESS_DENIED`. Set the share's guest flag: assert the guest's `TREE_CONNECT` succeeds unsigned and the null session's is still `STATUS_ACCESS_DENIED`; set the share to encrypt as well: assert the guest refused. Re-authenticate a signed session as guest: assert `STATUS_ACCESS_DENIED`, and the session and its trees gone. Send a signed request with one signature byte flipped; assert `STATUS_ACCESS_DENIED` on its message ID and the next request on the connection served. Under each signing algorithm, hold a blocking `LOCK` and send a signed `CANCEL` for it: assert `STATUS_CANCELLED` and the connection open. Hold one again and send an unsigned `CANCEL` for it naming the session: assert `STATUS_ACCESS_DENIED` under a zero signature and the `LOCK` still held pending. Send a `CANCEL` with one signature byte flipped: assert the connection closed with no response. | a per-share signing flag, unsigned requests accepted, a null session or a guest without the share's flag reaching data, a guest on an encrypting share, or a bad signature on any request but a `CANCEL` dropped unanswered, or one on a `CANCEL` answered, or an unsigned `CANCEL` ending the hold |
| §10 `IOCTL` header | Send an `IOCTL` with `Flags` 0 and a `FileId` naming no open: `STATUS_NOT_SUPPORTED`. From a 3.0 client, send `VALIDATE_NEGOTIATE_INFO` with `MaxOutputResponse` 0, 1 and 23, each on its own connection: each closes it with no response. Send `VALIDATE_NEGOTIATE_INFO` with `Flags` 0 and `MaxOutputResponse` 0: `STATUS_NOT_SUPPORTED`, the connection open. | an `IOCTL` run as an FSCTL, a validation answered into a buffer the client did not offer, or a connection closed for one without the flag |
| §4.4 client record | From one machine, sign in as alice and then bob on two connections with one `ClientGuid`: assert both sessions succeed under one client record, and that bob's durable reconnect naming alice's FileId is refused `STATUS_ACCESS_DENIED`. | a principal kept on the SMB client record, or opens checked against it |
| §4.1, §5.1 encryption | A 3.1.1 session that does not encrypt connects to an encrypting share: assert the tree connect reply is unencrypted and carries `SMB2_SHAREFLAG_ENCRYPT_DATA`, the next request is accepted only encrypted, and an unencrypted one is `STATUS_ACCESS_DENIED`; a signed, unencrypted `CANCEL`, synchronous or asynchronous, of a request held on that tree ends it. In one unencrypted chain, connect to that share and send a related `TREE_DISCONNECT`: assert the `TREE_CONNECT` succeeds with `SMB2_SHAREFLAG_ENCRYPT_DATA` and the `TREE_DISCONNECT` is `STATUS_ACCESS_DENIED`; the same chain encrypted, and unencrypted to a share that does not encrypt, succeeds whole. A 3.1.1 client sharing no cipher, and a 2.1 client, are refused at tree connect. | a session refused at tree connect for not encrypting, or an unencrypted request accepted on an encrypting share, alone or in the chain that connected it |
| §3.2 nonces | Encrypt from two channels of one session at once and across a re-authentication: assert every nonce carries the same fill, and the counter values are distinct and form one unbroken run. Set up two 3.0 sessions given one session key: assert their counters start at different values. | a counter kept per connection, or one that starts at zero |
| §4.1 ticket addresses | Sign in with Kerberos tickets carrying no addresses, a NetBIOS address only, the connection's IPv4 address, and another IPv4 address only: assert the first three accepted and the last refused. | addresses ignored, or a NetBIOS entry treated as a restriction |
| §4.2 multichannel | smbtorture `smb2.multichannel`; then bind a channel to a session on another node and assert `STATUS_USER_SESSION_DELETED`. | channels accepted across nodes |
| §4.2 bind refusals | On one node, send a bind for each row of §4.2's table: assert its status, that a `TREE_CONNECT` naming the session on that connection is then `STATUS_USER_SESSION_DELETED`, except where the connection already carried the session, and, where the session is established and valid, that it still serves its first channel. | a channel added that the table refuses, or a session damaged by a refused bind |
| §4.4 zero `ClientGuid` | Negotiate with an all-zero `ClientGuid` from two machines and sign in as users: assert each session sends `Connect` under a name of its own, an open asking for a lease and a durable handle succeeds and gets neither, one asking for a persistent handle on a continuously available share gets none, a `CREATE` with the same app instance id from the second leaves the first's open, and a `LOGOFF` of one closes its opens alone. Set up a null session: assert no `Connect` is sent, and that re-authenticating it as a user is refused and still sends none. | unrelated machines merged into one client record, or closing each other's opens; an authenticated open refused or left behind for lack of a client |
| §4.4 guest session | Set up two guest sessions sending one non-zero `ClientGuid`, on a share whose policy enables guest access: assert each sends `Connect` with `Recovery` never under a name of its own, which is not the `ClientGuid`; a `CREATE` asking for a lease and a durable handle succeeds and gets neither; and a `LOGOFF` of one, then a dropped connection of the other, closes that session's opens alone and releases its record. Re-authenticate a guest as a user: assert it is refused, sends no `Connect`, and releases the guest's record. | a guest's `CREATE` refused for lack of a client; a guest in a machine's record, or in another guest's; a guest's open left behind |
| §4.3, §6.4 reconnect | smbtorture `smb2.durable-open`, `smb2.durable-v2-open`; a Windows client copying a large file while its gateway node is killed finishes the copy; repeat killing the primary. | sessions assumed durable; reconnect matched on FileId alone |
| §6.4 matching | Reconnect with another share, then another `CreateGuid`: assert each `STATUS_OBJECT_NAME_NOT_FOUND`. Reconnect as another user: assert `STATUS_ACCESS_DENIED`, then that the owner still reconnects. | |
| §6.4 client and name | Drop a durable open under a batch oplock holding a byte-range lock and reconnect as the same user with a new `ClientGuid`: assert success, and that the unlock and close work. The same under a lease: assert `STATUS_OBJECT_NAME_NOT_FOUND`. Under a lease, name another file: assert `STATUS_INVALID_PARAMETER`, then that the right name succeeds. Reconnect an open made write-through at its `CREATE`, and one made so by `SET_INFO` `Mode`, and write without the flag: assert each write is stable and `QUERY_INFO` `Mode` reports it. Clear it by `SET_INFO` on an open created with it and reconnect: assert `Mode` reports it clear. | a `ClientGuid` matched without a lease, a move that leaves the open refused to its new session, or a name never compared |
| §6.4 durable context | Ask a durable v2 handle under a lease without handle caching: assert no durable context. Add handle caching through a second open under the same lease key and replay the first `CREATE`: assert no durable context still. Drop the network and reconnect the first: assert `STATUS_OBJECT_NAME_NOT_FOUND`. | a durable context worked out from the lease as it is now |
| §6.4 directory | On a continuously available share, open a directory asking a persistent handle and a lease: assert the open succeeds with no durable context and no lease. Drop the network and reconnect it, once with the lease key and once without: assert `STATUS_OBJECT_NAME_NOT_FOUND` each time. | a persistent handle granted on a directory |
| §6.4 durable across primary loss | On a share that is not continuously available, open with a durable v2 handle and write unstable; kill the primary before any flush; reconnect. Assert `STATUS_OBJECT_NAME_NOT_FOUND`. Repeat with only the network dropped and the primary up; assert the reconnect succeeds and every write reads back. | a durable open reclaimed over writes the primary lost |
| §6.4, §9.4 stable on persistent | On a continuously available share, open persistent and write 10^4 random 64 KiB pieces without write-through, killing the primary at a random moment; reconnect and assert every acknowledged write reads back. Query the mode, clear write-through by `SET_INFO` and query again: assert write-through both times. | writes on a persistent open answered before the journal sync |
| §6.4 routing | Open durable, rename the file's directory from another client, drop the network, reconnect naming the old path. Assert the reconnect finds the open. Then reconnect to the same node with `PreviousSessionId` before the node notices the old connection is dead; assert it succeeds. | a reconnect routed by path, or a previous session left holding the open |
| §6.4 app instance | Open a file with an app instance id from client A. Then, with the same id: from client B with read access, assert A's open is closed and B's granted; from client A again (same `ClientGuid`), and from client B as a user without read access, assert A's open survives and the create meets its deny mode as an ordinary create. | takeover from any client, or by a caller who cannot read the file |
| §6.2, §6.3 leases | smbtorture `smb2.lease`, `smb2.oplock`; an NFS open against an SMB RWH lease breaks it and completes. A holder that never acknowledges: assert the waiting `CREATE` completes after the 35 s break deadline and before `recall_timeout`, the holder's lease is none, and its next write through the same open succeeds. | breaks waited on by a worker, a pending request timing out before the break, or opens closed at the break deadline |
| §6.3 handle before sharing | Client A opens with deny-write under an RWH lease and closes its handle locally, so only handle caching keeps it; client B opens for write. Assert A receives a break of handle caching, closes, and B's open succeeds; repeat with A's handle still in use and assert `STATUS_SHARING_VIOLATION` only after the break. | a sharing violation answered before handle caching is broken |
| §16.5 full journal | Fill the journal with offload stalled; send a `WRITE`. Assert `STATUS_PENDING`, then success once offload resumes. Fill one share's journal limit the same way: assert `STATUS_PENDING` and success once offload drains it. Fill the journal with the store unreachable for 2 minutes: assert the `WRITE` stays `STATUS_PENDING` past `recall_timeout` and succeeds once the store returns. Keep it unreachable past `pending_timeout`: assert `STATUS_DISK_FULL` only then. Make the store deny puts; assert `STATUS_DISK_FULL` at once. Exceed a user quota, then a project one, then a share-wide one; assert `STATUS_DISK_FULL` at once for each. | a full journal or a share's journal limit answered as a failure at once or at `recall_timeout`, or a quota held pending |
| §6.3, §16.5 freeze | Freeze a share for a move for 2 minutes while a client writes: assert the `WRITE` stays `STATUS_PENDING` past `recall_timeout` and succeeds when the freeze ends. Let the move complete instead, with a waiting lock and an outstanding `CHANGE_NOTIFY` on the share: assert the moved share's tree ends with `STATUS_NETWORK_NAME_DELETED`, the lock `STATUS_NETWORK_NAME_DELETED` and the notify `STATUS_NOTIFY_CLEANUP`, while a tree on another share of the same connection keeps working; a durable handle's reconnect at the new owner is refused and reopened, and a persistent handle reconnects there when the client's first tree connect comes 5 minutes after the new owner began serving. | a write held by a freeze answered `STATUS_DISK_FULL` or failed at `recall_timeout` |
| §6.3 move without grace, on the named address | A namespace moves from A to B naming an address that also carries an SMB client's connection to a moved share; hold the address at A for 5 minutes after B publishes. Assert A closes that connection at its release and accepts no new connection on the address, with no `STATUS_NETWORK_NAME_DELETED`; a second client on another address of A gets `STATUS_NETWORK_NAME_DELETED` for the moved tree. Meanwhile, at B, an SMB `CREATE` of a file nobody held on a moved share succeeds at once, with no `STATUS_PENDING`, and an NFSv4 `OPEN` there is `NFS4ERR_GRACE`. | an SMB request refused by the NFS-only move grace and held for up to an hour, or an SMB client on the named address answered rather than cut off |
| §6.3 move with a Windows client | A Windows client holds a profile disk on a continuously available share through a persistent handle with an RWH lease, deny-write, writing throughout, and a tree on an unmoved share of the same connection. Move the namespace and repoint the name within the client's handle timeout: assert the connection is closed, not answered `STATUS_NETWORK_NAME_DELETED`, the client's reconnect at the new owner reclaims the handle with no application error, and the other tree reconnects. Repeat with the repoint after the client's timeout: assert the handle lost, the application told, and its fresh `CREATE` at the new owner granted once `migration.reconnect_wait` ends the orphaned open. The client is Windows, never a harness that reconnects on cue. | a moved share's tree ended by a status the client does not retry, so a persistent handle dies at A |
| §6.3, §16.5 grace | Fail a primary over; during its grace, a second desktop sends `CREATE` for a file nobody held. Assert `STATUS_PENDING` past `recall_timeout` and success once grace ends; with grace held for its whole period, assert no `STATUS_FILE_NOT_AVAILABLE` before grace's end plus 35 s. | a pending open failed at `recall_timeout` while grace still refuses it |
| §6.3 fence and budget | Let one break time out; assert the client offered no lease for 90 s and offered one after. Drive one client to the grant budget; assert no lease is offered past it, every lease held is kept, and one is offered again once the count falls. | a fence tied to a lease SMB does not have, or the budget breaking a lease in use |
| §3.3 credits under a hold | Hold a connection's writes behind a 9-minute store outage while it keeps sending: assert every interim `STATUS_PENDING` grants credits and every final response grants none, the connection's other tree keeps working, and, with the node's hold pool already filled by a second connection's held writes (its size set through the process memory limit, [RFC 24 §2.3](rfc-24-resources.md#2.3%20The%20pools)), once 256 requests or 32 MiB of receive charge are held a further write is `STATUS_INSUFFICIENT_RESOURCES` at once and `adapter_hold_refusals_total{protocol="smb"}` rises; after the outage every held write succeeds. Then hold the connection's writes behind a clone instead, with 511 requests pending: assert each write's interim grants none of its credits while the client holds more than one and one when it would hold none, its final response grants the rest, the client's balance never reaches zero, and a request sent on that last credit is answered. | held requests escaping the credit bound, a final response granting credits a second time, a final response granting none after an interim that withheld them, or a connection starved of credits while it waits |
| §3.3 pending ceiling | smbtorture `smb2.credits.1conn_ipc_max_async_credits`: on one connection, `READ`s of empty named pipes on `IPC$` park until 511 are pending, and each one after is `STATUS_INSUFFICIENT_RESOURCES` at once. | no pending ceiling, or one that counts held requests and not parked ones |
| §3.3 multi-session host through a freeze *(1 node)* | One connection carries 40 sessions, each writing its own 4 GiB profile disk at queue depth 8 with 64 KiB writes. Freeze the share for 20 s, then stall the metadata store for 30 s: assert every write held is answered success after each, none `STATUS_INSUFFICIENT_RESOURCES`, `adapter_held_requests` past 256 during the hold, and `adapter_hold_refusals_total{protocol="smb"}` unchanged. | a per-connection cap that fails a multi-session host's writes during a planned freeze or a short stall |
| §16.5 share cap on a profile share *(1 node)* | The same 40-session host, its share the only one with calls in flight, the process memory limit set so its writes take the receive pool past three quarters. Assert no `WRITE` is answered `STATUS_INSUFFICIENT_RESOURCES` and `memory_pool_refusals_total{reason="share_cap"}` is unchanged. | a share cap ([RFC 24 §4.2](rfc-24-resources.md#4.2%20Across%20shares%3A%20the%20share%20cap%20at%20admission)) that fails a lone share's guests with I/O errors while no other share waits for the memory |
| §6.5 replay | smbtorture `smb2.replay`; replay a `CREATE` with the same `CreateGuid` through another node. Replay one made under a lease key under another key, on its session and on another: assert `STATUS_ACCESS_DENIED` each time. Replay it with no lease context, then as it was sent: assert the open and its lease both times. Replay the `CREATE` of a directory naming its lease key again: assert the open, with no lease. Replay a `CREATE` made with a batch oplock, naming a lease key: assert `STATUS_ACCESS_DENIED`. On a persistent open, send a `LOCK` with a lock sequence, fail the primary over before the reply, and replay it; assert success and one lock held. On two channels of one session, send two different `WRITE`s with the same message ID; assert both applied. Hold a `WRITE` under channel sequence 1 at a clone; on a second channel replay it under sequence 2: assert the replay `STATUS_FILE_NOT_AVAILABLE` while the original is held, a `READ` under 2 served meanwhile, and the replay applied once when sent again after the original ends. Send a `WRITE` and a `READ` under sequence 0 after `Channel.Seq` is 2: assert the `WRITE` refused and the `READ` served; a `SET_INFO` of the position under 0: refused. Hold a `WRITE` under 2 for a full journal, replay it under 3 once there is room, then let the first run again: assert it `STATUS_FILE_NOT_AVAILABLE` and the bytes of a later `WRITE` under 3 kept. | a lock sequence held only in memory, replays matched by message ID, a replay run beside its original, or a stale `READ` refused |
| §4.3 session after a restart *(1 node)* | Hold a persistent open made on the node's first session after a start; restart the node and, before the client reconnects, set up a session, which takes the same session ID; drop that session's connection: assert the persistent open's timeout does not start, and the client's reconnect then succeeds. | an open named by a session ID a new process reuses |
| §7 locks | smbtorture `smb2.lock`; an SMB lock refuses an NFSv3 write across it. Client A holds an RW lease and a local lock; client B sends `LOCK` over the range: assert A's lease is broken and its lock reaches the server before B is answered. Repeat with A holding an R lease; assert it is broken to none before B is granted. A `LOCK` of three `FAIL_IMMEDIATELY` elements whose third conflicts: assert `STATUS_LOCK_NOT_GRANTED` and none of the three held. An unlock of three ranges whose second is not held: assert `STATUS_RANGE_NOT_LOCKED`, the first unlocked and the third still held. A `LOCK` of two elements without `FAIL_IMMEDIATELY`: assert `STATUS_INVALID_PARAMETER`. An unlock of a held range and then an element past the last byte: assert `STATUS_INVALID_LOCK_RANGE` and the first unlocked; the same with a lock as the second: `STATUS_INVALID_PARAMETER`, the first unlocked. A lock and an unlock through an open granted read attributes alone: assert `STATUS_ACCESS_DENIED`. | locks held in the adapter, a lock taken by who may neither read nor write the file, a lock request that does not break read or write caching, or a failed multi-element `LOCK` leaving earlier ranges held |
| §7 waiting locks | Client B waits on client A's lock; A holds it 5 minutes, then releases: assert B's lock granted and its request completed. B waits again; send `CANCEL` racing A's unlock, 10^3 times: assert each request is either `STATUS_CANCELLED` with no lock held by B afterwards, or success with the lock held. B sends the same waiting `LOCK` twice: assert the first is `STATUS_LOCK_NOT_GRANTED` and the second waits; B then sends an unlock: assert `STATUS_RANGE_NOT_LOCKED` and the second still waits; repeat racing A's unlock, 10^3 times, B unlocking once per success: assert no lock of B's is left. A late `LockWaitOver` of an earlier request, `granted` true, comes while a later `LOCK` waits on the range another client now holds: assert it is not answered success. B closes its open with a `LOCK` waiting: assert `STATUS_RANGE_NOT_LOCKED`. An administrator revokes B's client with a `LOCK` waiting: assert the same. | a waiting lock answered on a timer, or a cancel answered before `CancelLock` |
| §6.3 handle before sharing, NFS | Client A opens with deny-write under an RWH lease and closes its handle locally; an NFSv4 client opens for write and an NFSv3 client writes. Assert each is told to retry while A's handle caching is broken, then succeeds. | an NFS request refused by a deny mode only a handle cache held |
| §8 notify | smbtorture `smb2.notify`, `smb2.notify.rmdir1` to `rmdir4` included; a directory marked for deletion completes a pending request `STATUS_DELETE_PENDING` while the watcher's open stays, its user allowed to list the directory and not to traverse it included, and with none pending, the open's next one; the directory removed by a delete with POSIX semantics, by an NFS `RMDIR` or by an NFS rename over it does the same; overflow returns `STATUS_NOTIFY_ENUM_DIR`; after a first request of 1 byte, so does every later one on the open, whatever its size; with a small memory limit and changes buffered for one open up to the node's cap, a change for a second open empties the second's buffer alone: its next request is `STATUS_NOTIFY_ENUM_DIR`, the first's returns its changes; with a filter of `ATTRIBUTES`, a mode change that sets setuid completes the request; a request after a `CANCEL` is answered the change made between them; with a filter of `DIR_NAME` alone, a file's create leaves the request pending and a directory's completes it; a change made over NFS is reported, except a regular file's through no open made by name ([RFC 17 §3.5](rfc-17-vfs.md#3.5%20What%20each%20method%20calls)'s decision). **(cluster)** With a subtree below the watched directory placed in its own shard, a create in that subtree completes a recursive watch `STATUS_NOTIFY_ENUM_DIR`; create a new shard below the directory after registration and assert a create in it does the same. On a `posix` share, over NFS, create `a:b` and a non-UTF-8 name in the watched directory: assert the first reported as `a` U+F022 `b` and the second not reported. An administrator revokes the watcher's client with a request outstanding: assert `STATUS_NOTIFY_CLEANUP`. | a recursive watch that sees only its own primary's changes, a request left pending on a removed directory, or a notification naming a file as no listing does |
| §9 info classes | smbtorture `smb2.getinfo`, `smb2.setinfo`, `smb2.dir`, `smb2.streams`, with `smb2.streams.io` a known failure because a named stream is not deleted on its own ([RFC 14 §9.4](rfc-14-open-state.md#9.4%20Delete%20on%20close)), and `smb2.streams.names`, `smb2.streams.rename`, `smb2.streams.rename2` and `smb2.streams.basefile-rename-with-open-stream` known failures until a named stream can be renamed and a rename of a base file with an open stream is refused as Windows does; MS-FSA test cases for the classes of Appendix E.1. | |
| §12.1 stream delete and rename | `CREATE` a named stream asking `DELETE` with `FILE_DELETE_ON_CLOSE`: assert `STATUS_NOT_SUPPORTED`. Through an open of an existing stream holding `DELETE`, set the disposition with `FileDispositionInformation`, then with `FileDispositionInformationEx`, then clear it: assert each `STATUS_NOT_SUPPORTED`; close the open and assert the stream and its base file are still there. Through a stream's open holding `DELETE`, rename it to a name with no stream, and to `:other:$DATA`, and through the base file's open holding `DELETE`, rename it to `:other`: assert each `STATUS_NOT_SUPPORTED` and nothing renamed; through a stream's open without `DELETE`, rename it to a name with no stream: assert `STATUS_ACCESS_DENIED`; through the base file's open without `DELETE`, rename it to an existing stream's name: assert `STATUS_NOT_SUPPORTED` and nothing renamed. Through a stream's open, rename it onto an existing file's name with `ReplaceIfExists` clear: assert `STATUS_ACCESS_DENIED` without `DELETE` and `STATUS_NOT_SUPPORTED` with it, never `STATUS_OBJECT_NAME_COLLISION`. Hold a stream's open with `DELETE` that shares delete, unlink its base file's name over NFS and create another file under it, then rename through the open: assert `STATUS_NOT_SUPPORTED` and the other file still named so. Rename a file to `b::$DATA`, to `b:s:$data` and to `b:s:$X`: assert it named `b`, then `STATUS_NOT_SUPPORTED`, then `STATUS_OBJECT_NAME_INVALID`, and no entry named `b::$DATA` or `b:s:$data`. | a stream delete answered `STATUS_INVALID_PARAMETER`, or taken as the base file's delete; a rename through a stream's open applied to its base file, or answered `STATUS_INVALID_PARAMETER`; a stream target sent to `Rename` as a `base:stream` entry, or answered `STATUS_OBJECT_NAME_COLLISION`; a stream's rename refused only after the target or the base name is looked up; a rename target parsed apart from `CREATE`'s path |
| §9.3 timestamps | smbtorture `smb2.timestamps`; −1 on one open, write through it and through a second open on another node: only the second moves `LastWriteTime`. −1 on `ChangeTime` too, write through the first open, and assert an NFSv3 `GETATTR` shows `ctime` moved. | suspension in adapter memory, or a frozen NFS ctime |
| §9.3 allocation | Set `FileAllocationInformation` 1 GiB past the end of file; assert success, end of file unchanged and `space_used` over NFS unchanged. Set it to 5000 on a file of 10,000 bytes: 8192 are left. | a reservation promised that nothing keeps, or a cut inside an allocation unit |
| §9.1 file ids | Query `FileIdInformation`, `FileInternalInformation`, `QFid` and `FSCTL_GET_OBJECT_ID` for a file, and its NFSv3 handle; assert no 8-byte window of the handle's `FileID` appears in any of them. Query the 128-bit id again after a restart, and one of a file on another share: assert the first unchanged, and the high half of the second different. | the `FileID` on the wire, or a digest keyed anew by each process |
| §16.4 granted access | Open one file asking `MAXIMUM_ALLOWED` and again asking read alone, then narrow its DACL: assert `FileAccessInformation` through each open, and in `FileAllInformation`, is what the `CREATE` was granted, before and after the change and after a durable reconnect. | the caller's rights of now, or `MaximalAccess`, reported as the open's |
| Appendix E.1 free space | As a user whose quota leaves less room than the share, query `FsSize` and `FsFullSize`: assert the total and the caller's free space are the quota's, and `ActualAvailableAllocationUnits` the share's. Repeat with a share of 1000 GiB that has 10 GiB free and a user who has used 20 GiB of a 100 GiB limit: assert a total of 100 GiB and 10 GiB free to the caller. Repeat on a share that squashes all: assert the anonymous principal's quota. | the share's numbers reported alone, the total and the free space both taken from whichever leaves less room, or the quota of a principal no write is charged to |
| §9.4 stability | Append 10^4 write-through writes to a new file with the metadata store stalled: assert every reply arrives. Overwrite committed bytes write-through with the store stalled: assert `STATUS_PENDING` and no success until that write's existence commits. Same with unstable overwrites and `FLUSH`. | an append waiting on a metadata transaction, or an overwrite answered stable before its existence commit |
| §9.4 loss reaches `FLUSH` | Two opens of one file on a share that is not continuously available; write unstable through the first, fail the sync window holding it. Assert the next `FLUSH` on each open is `STATUS_IO_DEVICE_ERROR` and the one after succeeds; drop the network, reconnect the first open durable before flushing, and assert its next `FLUSH` still fails once. Fail several sync windows on installation A so its loss sequence is high, then move a continuously available share holding a persistent open to B and lose one window there: assert the reconnected open's next `FLUSH` at B fails. | a loss reported to no SMB client, or reported on every later flush |
| §10 FSCTLs | smbtorture `smb2.ioctl` (copychunk, sparse, zero data, allocated ranges, duplicate extents). Duplicate extents and copychunk from a file onto an overlapping range of itself: assert `STATUS_INVALID_PARAMETER` and the file unchanged. Write into the source range of a running 512 MiB duplicate-extents: assert an interim `STATUS_PENDING`, the write answered success only after the clone, and the clone equal to the source before the write. Duplicate-extents one byte over `clone_max_len`: assert `STATUS_INVALID_PARAMETER`. Copy a 4 GiB file with copychunk while writing its source: assert no source write waits longer than one chunk. Copy in Explorer between two shares in different namespaces: assert copychunk is `STATUS_NOT_SUPPORTED` and the copy completes by reading and writing. | an overlapping or over-length clone run, a cross-namespace copy attempted, a copy freezing its whole source, or a clone reading a source that changed under it |
| §11 SACL | As an administrator, set a SACL with an audit entry, access the file; assert an access event and that `GETATTR` of `sacl` over NFS, as an administrator, shows it. As the file's owner who is not one, ask for `ACCESS_SYSTEM_SECURITY` over SMB and for `sacl` over NFS; assert `STATUS_PRIVILEGE_NOT_HELD` and `NFS4ERR_ACCESS`. As the same owner, create a file with a SACL in its `SecD`; assert `STATUS_PRIVILEGE_NOT_HELD` and no file. Query and set the SACL through an open made without the right; assert `STATUS_ACCESS_DENIED`. | the SACL open to the file's owner in either protocol |
| §12.3 names | On a `posix` share, create over NFS a non-UTF-8 name and `a:b`; list over SMB. Assert the first absent, the second shown with U+F022 and openable. On a `windows` share, assert the non-UTF-8 NFS create refused as an invalid name, and `a:b` created, listed over SMB as `a` U+F022 `b` and openable. Create `x?` over SMB: assert `STATUS_OBJECT_NAME_INVALID`. On a `posix` share, create `x` followed by U+F025 over SMB and see `x?` over NFS; on a `windows` share, the same create succeeds and NFS sees the U+F025 code point itself. Create `CON`, `con.txt`, `CON .txt`, `CONIN$`, `LPT1` and `a:s*t` over SMB: assert each `STATUS_OBJECT_NAME_INVALID`; create `a:s:$DATA`, `a:s:$data` and `a:CON`: assert each created. On a `posix` share, create U+F029 U+F029 over SMB, which converts back to `..`: assert it refused, as `..` is; on a `posix` share, create `CON` over NFS and open it over SMB. | an escape that collides, a forbidden character accepted from SMB, a device name created from SMB, or NFS's `a:b` refused on a `windows` share |
| §9.5 EA names | Set `Foo`, then `foo` with another value, over SMB: one attribute named `Foo` with the new value. Make `bar` and `BAR` over NFS; set `Bar` empty over SMB: both gone. A list with one name `a*b` changes nothing, answered `STATUS_INVALID_EA_NAME`, and so does a list whose values pass the share's value bound only together, answered `STATUS_EA_TOO_LARGE`. Set an EA through an open of a symlink: `STATUS_EAS_NOT_SUPPORTED`. | a second record per spelling, half a list applied, a bound checked value by value, or an EA stored on a symlink |
| §12.2 name probe | Query a directory for `readme` where `README` is stored, and for a name access-based enumeration hides. Assert the stored spelling, and the hidden name answered `STATUS_NO_SUCH_FILE` as a missing one; assert both equal what a `*` listing shows. | the asked spelling echoed, or a hidden name disclosed |
| §12.4 symlink targets | Over NFS, create links to `../a/b` and `/srv/x`; query each over SMB. Assert `..\a\b` with `SYMLINK_FLAG_RELATIVE` set and `\srv\x` with it clear. `CREATE` of a name below each link: `STATUS_STOPPED_ON_SYMLINK` with that link's target; below a file, and below a missing name: `STATUS_OBJECT_PATH_NOT_FOUND`. `SET_REPARSE_POINT` and `DELETE_REPARSE_POINT` on a file: each `STATUS_NOT_SUPPORTED`, and the file unchanged. | targets shown with `/`, or every target marked absolute, or a refused set that changes the file |
| §13 rename | smbtorture `smb2.rename`, `smb2.sharemode`; rename a directory with a file below it open over NFS. With `ReplaceIfExists`, rename a file over a directory, and a directory over an empty one and over a file: assert `STATUS_ACCESS_DENIED` and every name kept. | an empty directory replaced, as POSIX has it |
| §13 link | Link a file to a path with a backslash before it and to one without: assert one file with three names, a size set through one seen through another. Link it to a name that is taken, with `ReplaceIfExists` and without: assert `STATUS_OBJECT_NAME_COLLISION` and the name still the other file's. Link a directory: assert `STATUS_FILE_IS_A_DIRECTORY`. | a link sent as a rename, or a name taken from another file |
| §14 Witness | **(cluster)** smbtorture `rpc.witness`; drain a node and assert a registered client receives `CLIENT_MOVE` and moves. | |
| §15 snapshots | smbtorture `smb2.twrp`; Explorer's Previous Versions tab lists and restores a file. With subtree snapshots of two disjoint home directories sharing an ordinal, enumerate at each home and at the share root: assert each lists only the snapshots visible at its path, with no token twice, and a `TWrp` open at each home reaches its own subtree's snapshot. Query `FsVolume` and `FileIdInformation` for one file live and through two snapshots; assert three distinct volume serials and three distinct file ids. | a snapshot reporting the share's volume serial, so a client takes its file for the live one |
| §3.1 capabilities | Negotiate 2.1, 3.0, 3.0.2 and 3.1.1, each once with every capability bit set in the request and once with none; assert `Capabilities` equals the §3.1 table's column for each dialect, the "if asked" bits clear when the request left them clear. On a continuously available share, a Windows client asks for a persistent handle. | a continuously available share whose clients ask only for durable handles |
| §4.3 per-session disconnect | Bind two channels of one session; drop one: assert no volatile open closes and no durable timeout starts. On one `ClientGuid`, alice and bob each hold a durable open; alice reconnects with `PreviousSessionId`: assert bob's open stays connected. | a disconnect or previous-session teardown scoped to the machine |
| §6.1 generic rights | Linux `mount.cifs` opens, reads and writes a file mode 0644 owned by its user; assert success. A `CREATE` with `GENERIC_READ` on a file the user may read: granted. As a member of the file's group, not its owner, `mount.cifs` opens, reads and writes a file mode 0664: assert success; set `FILE_ATTRIBUTE_HIDDEN` through the open: assert it stored. With a file mode 0664 in a directory mode 0775 held open by that member, `unlink` it from the same mount: assert success, the open still reads, and once it closes the directory holds neither the name nor a `.__smb` one. As a group member, open a file mode 0620 with `GENERIC_WRITE`: assert granted, with `READ_CONTROL` and `SYNCHRONIZE`. With `FILE_NO_INTERMEDIATE_BUFFERING`: `FILE_READ_DATA` and `FILE_APPEND_DATA` are granted read alone, and `FILE_APPEND_DATA` alone, as a `DesiredAccess` of 0 is without the option, is `STATUS_ACCESS_DENIED`. | `GENERIC_*` passed through unmapped, a mapped set's minor rights granted to the owner only, `READ_CONTROL` and `SYNCHRONIZE` granted from the read bit only, or a DOS attribute kept for the owner, which leaves a deleted file behind under its temporary name |
| §16.3 delete of a directory | Set the delete disposition on a directory with one child, then on one holding only a name SMB hides: assert `STATUS_DIRECTORY_NOT_EMPTY`, `DeletePending` 0 and that a create inside succeeds. Open it with `FILE_DELETE_ON_CLOSE` and close: assert both succeed and the directory stays. Set the disposition on an empty directory: assert `DeletePending` 1 through a second open. | |
| §16.3 read-only attribute | Set `FILE_ATTRIBUTE_READONLY` on a file. `CREATE` asking `FILE_WRITE_DATA`, asking `FILE_APPEND_DATA`, and with `FILE_OVERWRITE_IF` and `FILE_SUPERSEDE`: assert each `STATUS_ACCESS_DENIED`; with `MAXIMUM_ALLOWED`: assert granted and `MaximalAccess` without either right. `CREATE` with `FILE_DELETE_ON_CLOSE`, and `SET_INFO` `FileDispositionInformation` with delete: assert `STATUS_CANNOT_DELETE`; `FileDispositionInformationEx` with `FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE` through an open holding `FILE_WRITE_ATTRIBUTES`: assert the file goes at close. Rename another file over it with `ReplaceIfExists`: `STATUS_ACCESS_DENIED`. Read it, rename it, set an EA, clear the flag: assert success. On a read-only directory, create a file in it: success; delete it: `STATUS_CANNOT_DELETE`. The same steps against a Windows server give the same statuses. | a read-only file written, truncated or deleted, a delete answered `STATUS_ACCESS_DENIED`, or the flag enforced on a directory's contents |
| §6.1 type options | smbtorture `smb2.create.leading-slash`. Open a file, a directory, a symlink with `FILE_OPEN_REPARSE_POINT` and `dir:stream` with each option: assert `STATUS_NOT_A_DIRECTORY` for all but the directory with `FILE_DIRECTORY_FILE`, and `STATUS_FILE_IS_A_DIRECTORY` for the directory alone with `FILE_NON_DIRECTORY_FILE`; the symlink without the reparse option, with each type option and none, and with `FILE_CREATE`: `STATUS_STOPPED_ON_SYMLINK`. Repeat the refused ones with `FILE_DELETE_ON_CLOSE` and `DELETE`: the same status, and the object still there. Both options, and `FILE_DIRECTORY_FILE` with `FILE_OVERWRITE_IF` or with `FILE_RANDOM_ACCESS`: `STATUS_INVALID_PARAMETER`, nothing created; with `FILE_SYNCHRONOUS_IO_NONALERT`: granted. | an open, and so a delete, of an object of the other type |
| §16.3 attributes at a create | smbtorture `smb2.openattr`, `smb2.winattr2`, `smb2.create.dosattr_tmp_dir`. `CREATE` a file with `HIDDEN` and `READONLY` asking `FILE_WRITE_DATA`: assert granted, a write through it stored, and `HIDDEN`, `READONLY` and `ARCHIVE` in its attributes. The same with `MAXIMUM_ALLOWED`: granted write, and `MaximalAccess` without it. One with `NORMAL`: `ARCHIVE` alone; a directory: `DIRECTORY` alone. One with `READONLY` and `FILE_DELETE_ON_CLOSE`: `STATUS_CANNOT_DELETE` and no file. `FILE_OVERWRITE_IF` of a hidden file with `NORMAL`: `STATUS_ACCESS_DENIED`, its bytes unchanged; with `HIDDEN`: empty and still hidden. `FILE_OVERWRITE_IF` with `READONLY`, by its unprivileged owner, of a file mode 04755: granted, empty, read-only, mode 0755. An NFSv4 `OPEN` that truncates a hidden file: it stays hidden. Each bit of `0xFFFF8048`, and `TEMPORARY` with `FILE_DIRECTORY_FILE`: `STATUS_INVALID_PARAMETER`, nothing created. | an attribute asked at create lost, or a hidden file overwritten by a client that does not know it is hidden |
| §16.5 end of file | smbtorture `smb2.read.eof`. On a 10-byte file, `READ` 1 byte at 10: `STATUS_END_OF_FILE`; 0 bytes at 10: success; 0 bytes with `MinimumCount` 1: `STATUS_END_OF_FILE`; 4 bytes at 8 with `MinimumCount` 0: 2 bytes. With the reply pool holding room for 2 bytes: 4 bytes at 0 with `MinimumCount` 4 is `STATUS_INSUFFICIENT_RESOURCES`, and with `MinimumCount` 10 `STATUS_END_OF_FILE`. On a file whose blocks are evicted and the store unreachable, `READ` with `MinimumCount` 0: `STATUS_PENDING`, not an empty success nor an end of file. `READ` and `WRITE` 1 byte at 2^63 − 1: `STATUS_INVALID_PARAMETER`. | an empty success, which a client copying to the end reads for ever, or an outage taken for the end of the file |
| §16.3 disposition flags | Through one of two opens of a file, set `FILE_DISPOSITION_DELETE` with `FILE_DISPOSITION_POSIX_SEMANTICS`: assert a `CREATE` of the name `STATUS_OBJECT_NAME_NOT_FOUND` before either closes, the other open reading, and its `DeletePending` 0. The same on a read-only file: `STATUS_CANNOT_DELETE`; with the ignore flag too: gone. On a directory holding a file: `STATUS_DIRECTORY_NOT_EMPTY`. With `FILE_DISPOSITION_ON_CLOSE`, and with an undefined flag: `STATUS_NOT_SUPPORTED`, the name there. | the POSIX flag dropped, or a second delete path without the checks of the first |
| §6.1 times through an open | On a 2775 directory, bob creates `report.docx` mode 0664 over NFS. As alice, a member of the group and not the owner, overwrite it with Explorer and with `robocopy /COPY:DT /IS`, then `SET_INFO` a past `LastWriteTime` through alice's open: assert each time she set is stored. Over NFS as alice, `touch -d` a past date on bob's file: assert `NFS4ERR_PERM`; as bob: assert success. | a non-owner writer refused a time set SMB cannot express any other way, or NFS's owner rule relaxed with it |
| §13, §9.5 through the handle | As an `admin`, open with `FILE_OPEN_FOR_BACKUP_INTENT` and `FILE_DELETE_ON_CLOSE` a file whose DACL excludes the `admin`, set an EA through the handle, and close: assert the EA stored and the file gone. Make the deferred unlink fail at the close (the directory made immutable meanwhile): assert the `CLOSE` succeeded, the file stays, and `vfs_deferred_unlink_refusals_total` rose by one. | a delete-on-close or an EA set re-checked without the open's grant, or a refused deferred unlink lost silently |
| §6.1 delete through the parent | In a 0775 directory, a group member deletes and renames another member's file from Explorer, and over NFS; assert both succeed, and both fail in a 0755 directory. | `DELETE` at open decided on the file alone |
| §16.5 delay causes | Hold one write by a freeze, one by a clone, one by a full journal, one by a store stall, each past its hold: assert `STATUS_FILE_NOT_AVAILABLE`, `STATUS_FILE_LOCK_CONFLICT`, `STATUS_DISK_FULL` and `STATUS_IO_DEVICE_ERROR`, never `STATUS_DISK_FULL` for the freeze. Hold a write behind a clone whose own batches meet a store stall: assert it held past `recall_timeout` and ended `STATUS_IO_DEVICE_ERROR` at `pending_timeout`, never `STATUS_FILE_LOCK_CONFLICT`. Crash during a clone on a share at its journal limit with the remote down, restart, and write into the source extent: assert it held as capacity, never `STATUS_FILE_LOCK_CONFLICT`. Copychunk from a file a restored snapshot lists as incomplete into an existing file: assert `STATUS_IO_DEVICE_ERROR` at once and the destination readable and unchanged. | a hold chosen by operation rather than cause, or a clone of an incomplete source that poisons its destination |
| §16.5 remote outage on reads | Evict a file's blocks, make the store unreachable for 90 s, read through SMB: assert `STATUS_PENDING` and success once the store returns; past `pending_timeout`, `STATUS_IO_DEVICE_ERROR`. Evict only the second half of a file and read all of it with `MinimumCount` equal to its length: assert `STATUS_PENDING`, not a short read or an error; with `MinimumCount` 0, assert the first half answered at once. | a transient outage answered as data loss |
| §16.5 share removal | Remove a share while an SMB client has a tree, a pending `CHANGE_NOTIFY`, a waiting lock and a held write on it: assert `STATUS_NOTIFY_CLEANUP`, `STATUS_NETWORK_NAME_DELETED` for the others, and a tree on another share of the connection unaffected. | `DropShare` never reaching the SMB answer |
| §11 backup intent | A session whose principal a grant names `admin`: open a file its DACL denies without `FILE_OPEN_FOR_BACKUP_INTENT`, assert `STATUS_ACCESS_DENIED` and `MaximalAccess` without the denied right; with it, assert granted. A guest session with the intent: assert denied. As that `admin`, open with the intent and `MAXIMUM_ALLOWED` a file whose DACL grants it nothing: assert granted, and a read and a write through the handle served. As that `admin`, run `robocopy /B /SECFIX` of a tree whose files' DACLs exclude the `admin`, with other owners and groups: assert every file's owner, group and DACL restored. Set another owner through a handle opened without the intent: assert `STATUS_ACCESS_DENIED`. | privilege applied to every open of an `admin` session, or stopping at the intent `CREATE` so a restore cannot set a DACL |
| §5.2 IPC$ | smbtorture `rpc.srvsvc`, `rpc.wkssvc`; a hidden share is absent from `NetShareEnumAll`. | |
| §2 profile containers | The reference workload's sign-in storm and an hour of random 64 KiB overwrites, with a gateway node and then a primary failed mid-run: every container mounts again without a repair prompt, and every write acknowledged before the failure reads back. Then truncate a container by 20% through the session's own handle, as sign-out compaction does, and read it back cold (no cache on the reading node): byte-for-byte equal to the expected prefix. | a truncate through a held handle that leaves stale data past the new end, or loses data before it |
| §4.1 re-authentication | alice holds a Kerberos session with a tree and an open. Re-authenticate with alice's wrong password: the session, its tree and open gone, pending notifies completed `STATUS_NOTIFY_CLEANUP`. Re-authenticate as alice with a new ticket: the tree and open still work and the new expiry is in force. Re-authenticate as bob, and in a second run as anonymous: `STATUS_ACCESS_DENIED`, and the session, its tree and open gone, the anonymous one counted once as `invalid` in `identity_authentications_total`. Re-authenticate an anonymous session as alice: `STATUS_ACCESS_DENIED`, and the session gone. smbtorture `smb2.session.reauth1` and `reauth6` pass, and `reauth2` to `reauth5` as an smbtorture carrying Samba's fix for CVE-2026-120972 expects the refusal. |
| §16.5 setting up without an interim | Connect to a share whose root the service takes 2 s to return: assert one response, in the sync form, whose `TreeId` serves the next request, and no `STATUS_PENDING`. The same for a `SESSION_SETUP` whose sign-in takes 2 s. | an interim where a client expects none, or a tree whose ID its client never learns |
| §16.5 chains | smbtorture `smb2.compound.interim1`: a `CHANGE_NOTIFY` that is a chain's last member goes pending after the `CREATE` before it succeeds, and a `CANCEL` ends it `STATUS_CANCELLED`. smbtorture `smb2.compound.interim2`: a `CHANGE_NOTIFY` before the last member is answered `STATUS_INTERNAL_ERROR` and the `GETINFO` after it succeeds. `smb2.compound.related4`: after a refused `CREATE` every related member is answered its status. `smb2.compound.related6`: a `READ` and a `CLOSE` after a refused `WRITE` succeed. | a member before the last held pending, or a pending last member answered at once; a chain that runs on with no file, or that a refused request ends |
| §4.1 expired session | smbtorture `smb2.session.expire2s`. Let a session's ticket expire: assert a `READ` is `STATUS_NETWORK_SESSION_EXPIRED`, a signed `CANCEL` of a held request ends it, and `CLOSE`, an unlocking `LOCK`, a lease break acknowledgement and `LOGOFF` succeed. |
| §4.3 `PreviousSessionId` | alice holds a session; a new `SESSION_SETUP` names it with a wrong password, then with a null session, then as bob: assert alice's session and opens untouched each time. Then as alice: assert it torn down. |
| §5.1 access-based enumeration | On a share with the flag, a directory holding alice's folder and bob's: as bob, `QUERY_DIRECTORY` lists only bob's, and `TREE_CONNECT` reports `SMB2_SHAREFLAG_ACCESS_BASED_DIRECTORY_ENUM`. |
| §11 owner entries | On a mode-0755 file owned by alice, read the descriptor, write it back unchanged, `chown` the file to bob: assert bob, not alice, holds the owner's rights. Write a descriptor naming alice's SID with `OI CI` on a directory: assert it stays a named entry. Over NFSv4 set `deny alice write` and `allow EVERYONE@ write` on alice's file, write the descriptor back unchanged, `chown` to bob: assert alice still refused write. Over NFSv4 store, each on an object of its own, `deny OWNER@ write` on a file, an inherit-only `OWNER@` passing to files on a directory, and `deny alice write` directly followed by the same deny for CREATOR OWNER, inherit-only, on a directory; write each DACL back unchanged: assert every caller granted the same, on each directory on a file created after the write too. Through a handle opened with `WRITE_DAC` alone, set a DACL allowing the owner's SID: assert the set succeeds and the entry read back over NFSv4 is `OWNER@`. On a mode-0750 file whose owner and group are both alice, write the DACL back: assert mode 0750. On a file whose owner and group are both root, store over NFSv4 an allow for `GROUP@` to read, then one for `OWNER@` to write, and write the DACL back: assert, over NFSv4, the first read back as `GROUP@` and the second as `OWNER@`. On a root-group file with `deny GROUP@ write`, write the DACL back: assert, over NFSv4, the deny read back naming `0`, not `GROUP@`. On a file Administrators owns, set a DACL allowing Administrators and bob, then open it as an administrator without backup intent: assert the access granted, and the entry read back. Delete a file's owner and write its DACL back: assert the `OWNER@` entry left out and counted; write it back with the owner too: assert `STATUS_INVALID_OWNER` and nothing changed. |
| §11 inheritance at set | On a file whose directory holds an inheritable entry, set a DACL naming neither the owner nor the group, its entries with and without the inherited flag, with the auto-inherit request alone, with the auto-inherited flag alone, and with both: assert each time the entries read back as sent, none added from the directory, the auto-inherited flag kept only with both, the request bit never returned, and the directory's and a sibling's descriptors unchanged. | a server adding the parent's entries at a set, or keeping the flag without the request |
| §11 owner SID | Set an owner SID no principal holds together with a DACL: assert `STATUS_INVALID_OWNER` and the DACL unchanged. Name the owner in the security information of a descriptor carrying none: assert the same. Do so for the group: assert `STATUS_INVALID_PRIMARY_GROUP` and the DACL unchanged. |
| §11 null DACL | Set a null DACL: assert everyone granted, and one allow-everyone entry read back. |
| §11 absent list | As an `admin`, send a set whose security information names the DACL, then one naming the SACL, each descriptor clearing that list's present bit: assert each `STATUS_INVALID_SECURITY_DESCR` and the list unchanged. Query the SACL of a file with no audit entries and write it back: assert `SE_SACL_PRESENT` in the answer and success. Send a set naming no part: assert success and the descriptor unchanged. | an absent list read as the null list, granting everyone everything, or a read that cannot be written back |
| §11 malformed descriptor | Set a DACL from a descriptor whose DACL offset is past the buffer, then from one whose owner SID is cut short: assert each `STATUS_INVALID_SECURITY_DESCR` and the descriptor unchanged. | a read past the end of the request, or a part of it applied |
| §11 descriptor size | Query a file's owner, group and DACL with an output buffer of 0 bytes, then of one byte less than the descriptor: assert each `STATUS_BUFFER_TOO_SMALL` with the needed size as its error data, on 3.0.2 and on 3.1.1, and no descriptor bytes; with that size, assert the descriptor whole. | a truncated DACL answered as a warning, or no size for Explorer to retry with |
| §11 query through the handle | As an `admin` a file's DACL excludes, query its descriptor through a handle opened with the intent: assert it returned. Through a handle opened without `READ_CONTROL`, as the file's owner, query the owner alone: assert `STATUS_ACCESS_DENIED`. Deny alice every right in the DACL of a file she does not own, after she opened it with `READ_CONTROL`: assert her handle still reads the descriptor. Through a handle opened with `FILE_READ_ATTRIBUTES` alone, query with no security-information bit: assert a descriptor holding no part. | a query decided on the caller's rights now, not the open's grant |
| Appendix E quota by SID | As an `admin`, on a share with a quota for alice, its soft and hard limits apart, and no default user quota, query quotas for a list of alice's SID, a user's with no quota and a SID no principal holds: assert alice's usage, the soft limit as `QuotaThreshold` and the hard one as `QuotaLimit`, -1 as the other user's limit, and an entry of zeros for the last, with `STATUS_SUCCESS`. Query the list again with an output buffer holding one entry, then with `ReturnSingle`: assert each time alice's alone, with `STATUS_SUCCESS`. Query with no SID list, then with a start SID: assert each `STATUS_NO_MORE_ENTRIES`. Set a quota: assert `STATUS_ACCESS_DENIED` and nothing changed. | one unknown SID failing the whole list, "no limit" sent as a limit of 0 bytes, or the two limits swapped |

**Release goal.** These suites are the end-to-end layer over §16.6's rows and
this section's: smbtorture, its `smb2.*` list and its Kerberos option; the
Windows Protocol Test Suites (WPTS), the file server's MS-SMB2 and MS-FSA
cases; the platform clients, Linux's at 3.1.1 and at 2.1, macOS's and
Windows's own, each running its workloads over a mount; and fsfuzz, its rounds
compared with a reference server joined to the same domain. Each, and any
other SMB conformance or interop suite the harness registers, is green when
this RFC's implementation is done: every test passes except those listed in
"Tests expected to fail". A failure outside that list is a defect, or a
decision of this RFC the list misses; either the defect is fixed, or the
decision is written into its section and the tests it fails join the list,
citing it. No other failure ships. A test that checks the reference server
rather than the protocol is not this RFC's to pass: one the tool runs only
against Windows or only against Samba (WPTS
`BVT_SharePermission_AccessAllow_UserSid`, which needs Netlogon on the computer
WPTS runs on, stays skipped after the domain join), one that needs a hook only Samba's
server has (a test-only control code, a file-system module, a clustered
database), or an fsfuzz divergence where the reference server departs from
MS-SMB2 or MS-FSA. It stays in its suite's known-failure file as `proto`,
`permanent`, or `env` when only the computer the tool runs on lacks what it
needs, `wontfix`, with that reason
([RFC 29 §4.7](rfc-29-test-harness.md#4.7%20Grading%3A%20known%20failures%2C%20expected%20skips%2C%20quarantine%2C%20retries)).

**Tests expected to fail.** The suites' tests that the decisions of this RFC
fail by design; a test its suite skips because the server lacks what the row
names counts as one. A single-node run passes when exactly these fail; one
that starts passing means the decision changed and this list is stale.

| Test | Fails because |
| --- | --- |
| smbtorture `smb2.streams.io` | a named stream is not deleted on its own (§12.1) |
| smbtorture `smb2.streams.names`, `smb2.streams.rename`, `smb2.streams.rename2` | a named stream is not renamed (§12.1) |
| smbtorture `smb2.streams.basefile-rename-with-open-stream` | a rename of a file whose stream is open sharing delete is granted (§12.1) |
| smbtorture `smb2.name-mangling.mangle`, `smb2.name-mangling.mangled-mask` | no 8.3 short names (§9.2, Appendix E.3) |
| smbtorture `smb2.create.blob`, `smb2.durable-open.alloc-size` | an allocation size asked at a create is not reported (§9.3) |
| smbtorture `smb2.create.gentest` | `TEMPORARY` and `OFFLINE` are not stored (§16.3) |
| smbtorture `smb2.rw.invalid` | no largest file but 2^63 − 1: it expects NTFS's, `0xFFFFFFF0000` bytes, refused past it (§16.5) |
| smbtorture `smb2.compound.invalid2` | a related request after one refused for its session is answered that one's status (§16.5) |
| smbtorture `smb2.dirlease` tests | no directory leases (§6.2) |
| smbtorture `smb2.session.reauth2` to `reauth5`, and `smb2.reauth2` to `reauth5` in the Kerberos run | a re-authentication never changes the principal (§4.1); only while the harness pins an smbtorture without Samba's fix for CVE-2026-120972, as 4.22.6 is |
| smbtorture `smb2.notify.mask-change` | a rename is not reported to a filter of `ATTRIBUTES` alone (§8) |
| smbtorture `smb2.persistent-open.directory-disconnect` | no persistent handle on a directory (§6.4) |
| WPTS `BVT_Negotiate_SMB2002`, `BVT_Negotiate_Compatible_2002` | SMB 2.0.2 refused (§3.1) |
| WPTS `Negotiate_SMB311_IsServerToClientNotificationsSupported` | `SMB2_GLOBAL_CAP_NOTIFICATIONS` clear (§3.1) |
| WPTS compression tests (`BVT_SMB2Compression_*`, `BVT_Negotiate_SMB311_Compression*`) | compression not offered (§3.2) |
| WPTS `BVT_Negotiate_SMB311_RdmaTransformCapabilities_IsSupported`, `BVT_SMB2Basic_QuicTransport_OpenNamedPipe` | no SMB Direct, no QUIC (§3.2) |
| WPTS `BVT_CopyOffload`, `BVT_OffloadReadWrite` | no ODX (§10) |
| WPTS `BVT_ResilientHandle_*`, `BVT_Resiliency` | resilient handles refused (§10, Appendix F) |
| WPTS `BVT_FileLevelTrim`, smbtorture `smb2.ioctl.trim_simple` | trim refused (§10, Appendix F) |
| WPTS `BVT_SetGetIntegrityInfo` | integrity streams refused (§10, Appendix F) |
| WPTS shared virtual disk tests (MS-RSVD), listed by name in the harness's known-failure list | shared virtual disks refused (§10, Appendix D) |
| WPTS DFS referral tests (`BVT_RootAndLinkReferral*`, `BVT_*ToDC*`) | DFS referrals are a non-goal (§1.1) |
| smbtorture `smb2.twrp` tests, WPTS `BVT_EnumerateSnapShots` | Previous Versions not served until RFC 12's store view (§15) |
| WPTS claim-based access tests (`BVT_CBAC_*`) | no claim-based access control (§11) |
| WPTS shadow copy tests over MS-FSRVP (`BVT_VSS*`) | `IPC$` serves three RPC services, FSRVP not among them (§5.2) |

A single-node run also expects Witness's tests to fail, WPTS `BVT_SWN*` and
`BVT_Witnessr*` and smbtorture `rpc.witness`: Witness is **(cluster)** (§14),
and one node serves none. A cluster run expects them to pass. No decision above
fails a platform client's workload, and fsfuzz names rounds, not tests; their
entries, if any, and any other suite's v2 failure the table misses, are filled
from their first run, each citing the section whose decision fails it.

**Wire tests.** The wire tests of [RFC 20 §8](rfc-20-adapters.md#8.%20Wire%20tests)
run this adapter and a reference SMB server through the same scripts and
compare their replies field by field. This RFC owns the SMB divergence list:
each entry cites the rule here that makes DittoFS differ — SMB1 refused
([§3.1](#3.1%20Dialects)), no 8.3 names ([§9.2](#9.2%20Not%20supported)), no
compression ([§3.2](#3.2%20Algorithms%2C%20and%20what%20is%20not%20offered)).

**Where each check runs.** The protocol suites run against one single node
([index](rfc-index.md#Test%20harness)), the first release's profile
([RFC 0 §1.4](rfc-0-data-lifecycle.md#1.4%20The%20single-node%20profile)).
Every step that needs a second node — a channel bound at another `protocol`
node (§4.2), a `NEGOTIATE` at another node (§3.1), a lost gateway node
(§4.3), a reconnect or replay through another node (§6.4, §6.5), a write
through a second node (§9.3), a recursive watch whose subtree is another shard's (§8), Witness (§14), and the
profile-container run's gateway node failure (§2) — is **(cluster)** and
outside the first release's conformance; on the single node a restart of
the node stands for the primary's loss.

**What must not stand in.** A single-node run cannot fail §4.2, §4.3, or the
cross-node halves of §3.1, §6.4 and §6.5. A test client that never lets a break time out cannot fail §6.3. A
failover test that flushes before killing the primary cannot fail §6.4's
durability rules: the writes that matter are the ones not yet flushed. A harness client that reconnects when told
to cannot fail §6.3's move row: the row exists to see what a Windows client does
with the status it is sent.

**Suites.** §16.6's translation tests and fuzz seeds run in `unit`, as do §18's
rows that inject a fault below the server through the composed single-node
harness. §18's rows that name smbtorture tests run in `smbtorture`, the Kerberos
re-authentication ones in `smbtorture/kerberos`, the MS-FSA cases in `wpts`, the
rows reaching one file over SMB and NFS in `e2e/cross-protocol`, those with a
Linux kernel client in `e2e`, those that need Windows itself in
`clients/windows`, the platform clients' workloads over a mount in `clients`,
`clients/smb21` and `clients/macos`, and the hour-long profile-container run
in `e2e/system`. fsfuzz's SMB rounds are registered as `fs-fuzz` (the tool restored
from the deleted test/smbfuzz as test/fsfuzz): the DittoFS base cell reports not
run until the node serves SMB, and the `fs-fuzz/samba` option runs the
reference control. Once the DittoFS SMB backend is written, the base cell compares
DittoFS against the Samba reference. No suite
runs yet the wire tests against a reference or Windows server, or the steps §18
marks cluster.

## 19. Observability

Metric names follow [RFC 25 §2](rfc-25-observability.md#2.%20Metrics) and are
shown without the `dittofs_` prefix the exporter adds.

| Answers | Metric | Type |
| --- | --- | --- |
| sessions and channels per node | `smb_sessions`, `smb_channels` | gauge |
| requests waiting async on a break or lock | `smb_async_pending{reason}` | gauge |
| durable reconnects, by result | `smb_reconnects_total{kind, result}` | counter |
| channel binds refused for another node | `smb_bind_refused_total` | counter |
| names hidden from SMB in listings | `smb_names_hidden_total` | counter |
| Witness registrations per node **(cluster)** | `smb_witness_registrations` | gauge |
| requests and bytes held pending, the hold pool in use, requests refused past their floor (§3.3) | RFC 20 §10.1's `adapter_held_requests`, `adapter_held_bytes`, `adapter_hold_pool_bytes`, `adapter_hold_refusals_total{protocol="smb"}` | gauges, counter |
| deferred unlinks refused at the last close (§13) | RFC 17 §7's `vfs_deferred_unlink_refusals_total` | counter |

Operation latency is RFC 17's; leases, breaks and grace are RFC 14's; the
adapter's own rows for SMB, and its request span, are §16.7's. No share or
client label.

## 20. Open questions

1. **Durable opens across a primary failover** are refused
   ([§6.4](#6.4%20Durable%20and%20persistent%20handles)). Whether a per-open
   record of the last synced write is worth its cost, to accept the reconnects
   that lost nothing, is unmeasured.
2. **Opens deeper than direct children**
   ([§13](#13.%20Rename%20and%20delete%20with%20open%20handles)): Windows
   refuses a directory rename when any descendant is open; this server checks
   direct children only
   ([RFC 14 §9.5](rfc-14-open-state.md#9.5%20Open%20children%20refuse%20an%20SMB%20rename%20or%20delete%20of%20their%20directory)).
   Whether an application in the target workload depends on the deeper check is
   unmeasured.
3. **SMB 3.1.1 POSIX extensions** for Linux clients over SMB.
4. **Directory leases**, with NFS directory delegations and RFC 14's open
   question 4.

## Appendix A — prior art

*Non-normative.*

| Server | Choice | Taken or not |
| --- | --- | --- |
| Windows Server | SMB1 off by default; directory leases and ODX on; persistent handles on continuously available shares; Witness on clusters; break timeout 35 s | persistent and Witness taken; ODX and directory leases not |
| Samba | oplocks and leases over one lease table; private-use mapping for reserved characters; durable handles kept in a clustered database; multichannel per node | oplock-as-lease and the character mapping taken; durable records are RFC 14's |
| Clustered NAS with public-address takeover | sessions per node, channels per node, durable reclaim after takeover | taken ([§4.2](#4.2%20Multichannel%20only%20within%20one%20node), [§4.3](#4.3%20Reconnect%20after%20a%20node%20is%20lost)) |

## Appendix B — private-use mapping

*Normative; used by [§12.3](#12.3%20Names%20SMB%20cannot%20carry).*

| Character | Code point |
| --- | --- |
| 0x01–0x1F | U+F001–U+F01F |
| `"` | U+F020 |
| `*` | U+F021 |
| `:` | U+F022 |
| `<` | U+F023 |
| `>` | U+F024 |
| `?` | U+F025 |
| `\` | U+F026 |
| `\|` | U+F027 |
| trailing space | U+F028 |
| trailing `.` | U+F029 |

## Appendix C — flags every share reports

*Normative; used by [§5.1](#5.1%20Share%20flags).*

Every share, whatever its policy:

- reports `SMB2_SHAREFLAG_MANUAL_CACHING` (offline files only when the user
  asks);
- reports `SMB2_SHAREFLAG_ENABLE_HASH_V2` off;
- reports `SMB2_SHARE_CAP_DFS`, `SCALEOUT` and `ASYMMETRIC` clear.

## Appendix D — create options and contexts

*Normative; used by [§6.1](#6.1%20Opening%20a%20file).*

| Option or context | Maps to |
| --- | --- |
| `FILE_DIRECTORY_FILE` | `OpenRequest.DirectoryOnly`, and a directory as `CreateArgs.Kind` ([§6.1](#6.1%20Opening%20a%20file)) |
| `FILE_NON_DIRECTORY_FILE` | `OpenRequest.NonDirectory` ([§6.1](#6.1%20Opening%20a%20file)) |
| `FILE_DELETE_ON_CLOSE` | pending delete ([RFC 14 §9.4](rfc-14-open-state.md#9.4%20Delete%20on%20close)) |
| `FILE_WRITE_THROUGH` | sets write-through in the open's mode, which `SET_INFO` `Mode` may change ([§9.4](#9.4%20Writes%2C%20flushes%20and%20stability)); the open keeps the mark at its primary, so it holds after a reconnect, through another gateway node too; a persistent open does not store it and always answers it set |
| `FILE_OPEN_REPARSE_POINT` | the symlink itself, not its target; without it, `OpenRequest.RefuseSymlink` ([§6.1](#6.1%20Opening%20a%20file)) |
| `FILE_NO_INTERMEDIATE_BUFFERING` | clears `FILE_APPEND_DATA` from `DesiredAccess` ([§6.1](#6.1%20Opening%20a%20file)); otherwise nothing |
| `FILE_SEQUENTIAL_ONLY` | kept in the open's mode, as `SET_INFO` `Mode` sets it, and answered to the open's own queries ([§9.4](#9.4%20Writes%2C%20flushes%20and%20stability)); otherwise nothing |
| `FILE_OPEN_FOR_BACKUP_INTENT` | the open, and every request through it, is privileged when the session's principal is ([§11](#11.%20Security%20descriptors)); otherwise ignored |
| `GENERIC_*` in `DesiredAccess` | mapped to `FILE_GENERIC_*` / `FILE_ALL_ACCESS` before `Open` ([§6.1](#6.1%20Opening%20a%20file)) |
| `FILE_OPEN_BY_FILE_ID` | `STATUS_NOT_SUPPORTED`: no index from a numeric id to a file ([RFC 7 §6.5](rfc-7-namespace-metadata.md#6.5%20A%20protocol%27s%20numeric%20file%20id%20is%20a%20stored%20number%2C%20never%20reused)) |
| `FILE_NO_EA_KNOWLEDGE` | `STATUS_ACCESS_DENIED` beside `ExtA` (MS-SMB2 2.2.13); otherwise nothing, as no extended attribute keeps a `FILE_NEED_EA` flag |
| `FILE_RESERVE_OPFILTER`, and the undefined bit `0x80` | `STATUS_NOT_SUPPORTED` (MS-SMB2 2.2.13 for the first; smbtorture's `smb2.create.gentest` expects it of the second) |
| an option bit of `0xFF000000` | `STATUS_INVALID_PARAMETER` |
| every other option | nothing: a hint the open accepts, but for one refused beside `FILE_DIRECTORY_FILE` ([§6.1](#6.1%20Opening%20a%20file)) |
| `MxAc` (maximal access) | `OpenResult.MaximalAccess` ([§11](#11.%20Security%20descriptors)) |
| `QFid` (on-disk id) | the 64-bit `Number` as its `DiskFileId`, not the 128-bit id, and the volume serial `FsVolume` reports as its `VolumeId` (MS-SMB2 2.2.14.2.9; [§9.1](#9.1%20What%20is%20reported)) |
| `RqLs` v1 and v2 (lease request) | a lease request ([§6.2](#6.2%20Oplocks%20are%20leases)) |
| `DHnQ`, `DH2Q`, `DHnC`, `DH2C` (durable request, reconnect) | durability and reconnect ([§6.4](#6.4%20Durable%20and%20persistent%20handles)) |
| `AlSi` (allocation size) | nothing: a hint the open accepts ([§9.3](#9.3%20Timestamps%2C%20allocation%20and%20sparse%20files)) |
| `SecD` (security descriptor) | the new file's ACL, owner and group, in place of the inherited ACL ([§11](#11.%20Security%20descriptors)) |
| `ExtA` (extended attributes) | `CreateArgs.Xattrs`, the extended attributes of a file the open creates or overwrites ([§9.5](#9.5%20Extended%20attributes)) |
| `TWrp` (timewarp) | the snapshot at that time ([§15](#15.%20Previous%20Versions)) |
| `AppInstanceId`, `AppInstanceVersion` | RFC 14's `Durable.Instance`; a second open with the same id, from another client that may read the file, closes the first (§6.4) |
| `SVHDX_OPEN_DEVICE_CONTEXT` (shared virtual disk) | `STATUS_NOT_SUPPORTED` |

A context the table does not list is ignored
([§16](#16.%20Translation)). `DHnQ` beside `DHnC` is ignored. `DH2Q` beside
`DHnQ`, `DHnC` or `DH2C`, and `DH2C` beside `DHnQ` or `DHnC`, are
`STATUS_INVALID_PARAMETER`, as is a listed context carried twice.

> decision: MS-SMB2 names no answer for a repeated context. Refusing it keeps the
> server from choosing which of two requests a client meant. A client seen to
> repeat one would overturn it.

## Appendix E — information classes

*Normative; used by [§9](#9.%20File%20information).*

### E.1 Supported

| Query | Classes |
| --- | --- |
| file | `Basic`, `Standard`, `Internal` (RFC 7's numeric id), `Ea`, `Access`, `Position`, `Mode`, `Alignment`, `All` (its name is the path the `CREATE` named, or a rename through the open since, from the share's root, which old clients read, where MS-SMB2 3.3.5.20.1 leaves it empty), `Stream`, `Compression` (always none), `NetworkOpen`, `AttributeTag`, `FullEa`, `Id` (volume serial and the derived 128-bit file id, never the `FileID`: [§9.1](#9.1%20What%20is%20reported); the 128 bits go out little-endian, so the first eight bytes are `Internal`'s id), `NormalizedName` (the path the `CREATE` named, or a rename through the open since, on a case-sensitive share from SMB 3.1.1; `STATUS_NOT_SUPPORTED` elsewhere, since a client may have spelled the path otherwise than it is stored) |
| directory | `Directory`, `FullDirectory`, `BothDirectory` and `IdBothDirectory` (short name empty), `IdFullDirectory`, `Names`, `IdExtdDirectory` |
| file system | `FsVolume` (serial and object id from `ShareID`, or for a snapshot from the share and its ordinal (§15); label the share name), `FsSize`, `FsFullSize` (the caller's quota where one applies), `FsDevice`, `FsAttribute` (E.2), `FsControl` (quota), `FsObjectId`, `FsSectorSize` (logical 512, physical 4096: a disk that writes 4096 bytes at a time and takes a smaller write) |
| security | owner, group, DACL, SACL ([§11](#11.%20Security%20descriptors)) |
| quota | `SMB2_0_INFO_QUOTA`: per-user quotas, by SID through [RFC 18 §4.4](rfc-18-identity.md#4.4%20SIDs); `QuotaThreshold` is the soft limit and `QuotaLimit` the hard one; a limit that is not set is sent as -1, never as 0; a SID no principal holds gets an entry whose times and sizes are zero, and the query succeeds; a buffer too small for one entry is `STATUS_BUFFER_TOO_SMALL` with no error data (MS-SMB2 3.3.5.20.4); a SID list is answered in its order until the next entry does not fit the output buffer, or with `ReturnSingle` for its first SID only (MS-SMB2 2.2.37.1), and no SID past the answered ones is looked up; a query with no SID list is E.3's |

> decision: a quota query's SID list has no fixed count, and its lookups ask the
> store alone. MS-SMB2 3.3.5.20.4 has the server enumerate every SID in the list
> and names no maximum. What bounds it is the request's size, 8 MiB
> ([§3.3](#3.3%20Sizes%20and%20credits)), and the lookups stop at the first entry
> the output buffer cannot take, since MS-SMB2 2.2.37.1 has the server return as
> many entries as fit. The adapter makes each lookup with the request's call
> without its identity, for which `Find` neither asks the directory nor mints
> ([RFC 18 §4.4](rfc-18-identity.md#4.4%20SIDs)), so a list can neither send the
> directory a query per SID nor evict the entries sign-ins use. `Quota` keeps the
> caller's call, on which it decides who may ask. The cost: one
> largest request, 128 credits, can still make about 175,000 lookups with the
> shortest SIDs, about 116,000 with domain SIDs; a client whose answer does not fit
> gets the entries that do, with no status saying so; and a directory user with no
> record yet is answered as a SID no principal holds, with zeros, where the share's
> default user quota would limit them. Overturned if a client is seen to need the
> rest, or an administrator to need that user's limit.

> decision: a quota query with no SID list is `STATUS_NO_MORE_ENTRIES`
> ([E.3](#E.3%20Not%20supported)), where MS-SMB2 has the server
> enumerate the volume's quotas, by the rule of 3.3.5.20.4. `Quota` answers one
> principal's, and nothing lists them. The cost: Explorer's quota entries window
> is empty. Overturned if an operator is seen to need the list there, the management
> API's not being enough.

> decision: `QuotaThreshold`, which MS-FSCC 2.4.41 calls a warning, is the soft
> limit, since it is the first one whose crossing can end in a refused write;
> Samba fills it so too. The cost: the advisory limit, which never refuses, is not
> shown over SMB. Overturned if a client is seen to need it.

| Set | Classes |
| --- | --- |
| file | `Basic` ([§9.3](#9.3%20Timestamps%2C%20allocation%20and%20sparse%20files)), `Rename` ([§13](#13.%20Rename%20and%20delete%20with%20open%20handles)), `Link`, `Disposition` and `DispositionEx` (pending delete, [RFC 14 §9.4](rfc-14-open-state.md#9.4%20Delete%20on%20close)), `EndOfFile`, `Allocation` ([§9.3](#9.3%20Timestamps%2C%20allocation%20and%20sparse%20files)), `Position`, `Mode`, `FullEa` |

### E.2 Volume attributes

`FsAttribute` reports `CASE_PRESERVED_NAMES`, `UNICODE_ON_DISK`,
`PERSISTENT_ACLS`, `NAMED_STREAMS`, `SPARSE_FILES`, `SUPPORTS_HARD_LINKS`,
`SUPPORTS_REPARSE_POINTS`, `SUPPORTS_OBJECT_IDS`, `SUPPORTS_EXTENDED_ATTRIBUTES`
and `SUPPORTS_BLOCK_REFCOUNTING`; `CASE_SENSITIVE_SEARCH` only on a
case-sensitive share ([RFC 7 §3.3](rfc-7-namespace-metadata.md#3.3%20Case));
maximum component length 255; and the file system name `NTFS`
([§9.1](#9.1%20What%20is%20reported)).

### E.3 Not supported

| Class | Answer | Why |
| --- | --- | --- |
| `FileAlternateNameInformation` | `STATUS_OBJECT_NAME_NOT_FOUND`, what a volume with 8.3 names off returns | 8.3 names are not generated ([RFC 7 §3.7](rfc-7-namespace-metadata.md#3.7%20No%20short%20names)) |
| `FileShortNameInformation` (set) | `STATUS_NOT_SUPPORTED` | as above |
| `FileValidDataLengthInformation` (set) | `STATUS_NOT_SUPPORTED` | no valid-data length is kept; unwritten ranges read zeros |
| `FileFsLabelInformation` (set) | `STATUS_ACCESS_DENIED` | the label is the share name, set by the management API |
| `FileObjectIdInformation` (set) | `STATUS_NOT_SUPPORTED` | object ids are derived ([Appendix F](#Appendix%20F%20%E2%80%94%20control%20codes)) |
| mandatory label, resource attribute and scoped policy (`LABEL_SECURITY_INFORMATION`, `ATTRIBUTE_SECURITY_INFORMATION`, `SCOPE_SECURITY_INFORMATION`) | left out of a query's answer; a set is `STATUS_INVALID_SECURITY_DESCR` ([§11](#11.%20Security%20descriptors)) | no record holds them |
| `SMB2_0_INFO_QUOTA` (query) with no SID list, a start SID given or not | `STATUS_NO_MORE_ENTRIES` | it enumerates the volume's quotas (MS-SMB2 3.3.5.20.4), and `Quota` answers one principal's ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)) |
| `SMB2_0_INFO_QUOTA` and `FileFsControlInformation` (set) | `STATUS_ACCESS_DENIED` | quotas are set by the management API |

## Appendix F — control codes

*Normative; used by [§10](#10.%20Control%20codes).*

| FSCTL | Maps to | Notes |
| --- | --- | --- |
| `SET_ZERO_DATA` | `Deallocate` | sparse or not |
| `QUERY_ALLOCATED_RANGES` | `Seek` | data ranges, by `SEEK_DATA` / `SEEK_HOLE`; a zero ref under a newer overwrite record is data ([RFC 17 §5.2](rfc-17-vfs.md#5.2%20Read)); at most 4096 ranges per query, then `STATUS_BUFFER_OVERFLOW` with them, as also at a delay or the deadline once a range is found |
| `SRV_REQUEST_RESUME_KEY` | the open | the key names the open in this node's table |
| `SRV_COPYCHUNK`, `SRV_COPYCHUNK_WRITE` | one `Copy`, the request's chunks as its `Extents`, not atomic | 256 chunks, 1 MiB each, 16 MiB per request; may report fewer bytes written than asked; a key from another node is `STATUS_OBJECT_NAME_NOT_FOUND`; across namespaces `STATUS_NOT_SUPPORTED` ([§10](#10.%20Control%20codes)) |
| `DUPLICATE_EXTENTS_TO_FILE` (and `_EX`) | `Clone`, one atomic clone | any alignment; over `clone_max_len` or overlapping ranges of one file `STATUS_INVALID_PARAMETER`; across namespaces `STATUS_NOT_SUPPORTED` ([§10](#10.%20Control%20codes)) |
| `GET_REPARSE_POINT`, `SET_REPARSE_POINT`, `DELETE_REPARSE_POINT` | symlinks ([§12.4](#12.4%20Reparse%20points)); set and delete `STATUS_NOT_SUPPORTED` until a call turns a file into a symlink and back (Appendix G) | other tags refused ([RFC 7 §2.1](rfc-7-namespace-metadata.md#2.1%20File)) |
| `CREATE_OR_GET_OBJECT_ID`, `GET_OBJECT_ID` | the derived 128-bit file id ([§9.1](#9.1%20What%20is%20reported)), never the `FileID` | read-only; set and delete refused |
| `SET_SPARSE` | the sparse attribute | [§9.3](#9.3%20Timestamps%2C%20allocation%20and%20sparse%20files) |
| `SRV_ENUMERATE_SNAPSHOTS` | snapshots | [§15](#15.%20Previous%20Versions) |
| `QUERY_NETWORK_INTERFACE_INFO` | this node's addresses | [§4.2](#4.2%20Multichannel%20only%20within%20one%20node) |
| `VALIDATE_NEGOTIATE_INFO` | the connection | [§3.1](#3.1%20Dialects), [§10](#10.%20Control%20codes) |
| `PIPE_TRANSCEIVE`, `PIPE_WAIT`, `PIPE_PEEK` | IPC$ | [§5.2](#5.2%20IPC%24%20and%20the%20RPC%20services) |
| `DFS_GET_REFERRALS`, `DFS_GET_REFERRALS_EX` | `STATUS_FS_DRIVER_REQUIRED`, with no open looked up | the server is not DFS capable (MS-SMB2 3.3.5.15.2); referrals are a non-goal ([§1.1](#1.1%20Non-goals)) |
| `OFFLOAD_READ`, `OFFLOAD_WRITE` (ODX) | `STATUS_NOT_SUPPORTED` | [§10](#10.%20Control%20codes) |
| `LMR_REQUEST_RESILIENCY`, `SET_COMPRESSION`, `FILE_LEVEL_TRIM`, `GET/SET_INTEGRITY_INFORMATION`, `SVHDX_*` | `STATUS_NOT_SUPPORTED` | |

## Appendix G — commands and the service calls they make

Every command and RPC the SMB adapter serves, the [RFC 17](rfc-17-vfs.md)
service method it becomes, and what the adapter answers without the service.
What each method then calls below is
[RFC 17 §3.5](rfc-17-vfs.md#3.5%20What%20each%20method%20calls)'s. On 3.x, a
request that names an open and whose row makes no service call makes one
`DeletePending`, for its channel sequence alone
([§6.5](#6.5%20Replay)).

**SMB 2 and 3.**

| Command | Method | Notes |
| --- | --- | --- |
| `NEGOTIATE` | none (adapter only) | the `ClientGuid` is kept with the connection; the client is registered at an authenticated `SESSION_SETUP`, each session's own for an all-zero `ClientGuid` (§4.4) ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)) |
| `SESSION_SETUP` | RFC 18's authenticator, then `Connect` at the first authenticated or guest one that completes for the session's client on this node (§4.4), again after the node's entry was removed or at each new node epoch or when the `Connect` it skipped behind failed, storing the `Gen` each returns and, if the node then holds no session of the client, a session counted from the step that decides its `Connect` or skips it (the setup's connection dropped, or a re-list landed after the last `LOGOFF`), sending `Disconnect` with `Last` and that `Gen`; a counted setup that ends before it reaches the session table is uncounted under the per-client step; a setup that skipped its `Connect` answers only once a `Connect` has listed the node ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)) | a break with every open disconnected and one persistent is sent from the adapter's session table ([RFC 17 §3.2](rfc-17-vfs.md#3.2%20Callbacks)); a failed re-authentication's teardown ends the session as `LOGOFF` does |
| `LOGOFF` | `Disconnect` with `Logoff`, which closes every open of the session, durable and persistent ones included, running delete on close and orphan releases through `Sink.Closed` as a `CLOSE` runs them, and `Last` with the node entry's latest `Gen` when it was the node's last session of the client, repeated at the newer `Gen` it returns while the node still holds none; `ErrStaleClient` counts as success | MS-SMB2 3.3.5.6 closes every open of the session; a lost connection's `Disconnect`, without `Logoff`, keeps its persistent opens and the durable ones a grant with handle caching covers ([RFC 14 §8.1](rfc-14-open-state.md#8.1%20SMB%20durable%20and%20persistent%20opens)); before it, `CancelLock` and `Unwatch` for each open as `CLOSE` |
| `TREE_CONNECT` | `Root` with the name, then `StatFS` for the share's ID, file id digest, fold rule and name rule (§5.1); `\IPC$`: none | `IPC$` is the adapter's RPC endpoint, not a share, and reaches no file |
| `TREE_DISCONNECT` | closes every open of the tree; `\IPC$`: no service call | MS-SMB2 3.3.5.8; one `Close` per open, which [RFC 20 §4.3](rfc-20-adapters.md#4.3%20A%20handler%20makes%20at%20most%20one%20mutating%20call) allows here; before each, `CancelLock` and `Unwatch` as `CLOSE`, on the same context |
| `CREATE` | `Open` | durable and reconnect contexts (`DHnQ`, `DH2Q`, `DHnC`, `DH2C`), `RqLs`, `QFid`, `SecD`, `ExtA`, `TWrp` and `AppInstanceId` are `OpenRequest` fields ([Appendix D](#Appendix%20D%20%E2%80%94%20create%20options%20and%20contexts)), and `MxAc`'s answer is `OpenResult.MaximalAccess` ([§11](#11.%20Security%20descriptors)); `FILE_OPEN_BY_FILE_ID` and shared virtual disks not supported |
| `CLOSE` | `Close` | before it, `CancelLock` for the open's waiting lock and `Unwatch` for its watch (§7, §8) |
| `FLUSH` | `Commit` | |
| `READ`, `WRITE` | `Read`, `Write` | |
| `LOCK` | `Lock` or `Unlock`, every element in one call | ([RFC 17 §2.2](rfc-17-vfs.md#2.2%20Who%20owns%20open%20state%20and%20locks)) |
| `IOCTL` `SRV_COPYCHUNK`, `_WRITE` | `Copy` | `SRV_REQUEST_RESUME_KEY`: none (adapter only) |
| `IOCTL` `DUPLICATE_EXTENTS_TO_FILE` | `Clone` | |
| `IOCTL` `SET_ZERO_DATA` | `Deallocate` | |
| `IOCTL` `QUERY_ALLOCATED_RANGES` | `Seek` | |
| `IOCTL` `SET_SPARSE` | `SetAttr` | |
| `IOCTL` `GET_REPARSE_POINT` | `GetAttr` | |
| `IOCTL` `SET_REPARSE_POINT`, `DELETE_REPARSE_POINT` | none: `STATUS_NOT_SUPPORTED` | gap: RFC 7 has no call that turns an empty file into a symlink, or a symlink into an empty file; never an `Unlink` with a `Create` |
| `IOCTL` `GET_OBJECT_ID`, `CREATE_OR_GET_OBJECT_ID` | `GetAttr` | derived ids |
| `IOCTL` `SRV_ENUMERATE_SNAPSHOTS` | `Snapshots` | |
| `IOCTL` `QUERY_NETWORK_INTERFACE_INFO`, `VALIDATE_NEGOTIATE_INFO`, `PIPE_*` | none (adapter only) | |
| `IOCTL` ODX, integrity, compression, `SVHDX_*`, resiliency | not supported ([Appendix F](#Appendix%20F%20%E2%80%94%20control%20codes)) | |
| `QUERY_DIRECTORY` | `ReadDir`; `LookupEntry` for a pattern with no wildcard; `GetAttr` for `.` and `Lookup` for `..` | [§12.2](#12.2%20Case) |
| `CHANGE_NOTIFY` | `Watch` | |
| `QUERY_INFO` file classes | `GetAttr`; `DeletePending` for `Standard`, `All`; `Streams` for `Stream` once files carry named streams, `GetAttr` alone until then; `XattrSizes` for `Ea`, `FullEa`, `All`, and `XattrValues` for `FullEa`; none for `Access`, `Position`, `Mode`, `Alignment`, `NormalizedName` | `Access`, alone and in `All`, is the access the open was granted (`OpenResult.Granted`), held with the open (MS-FSA 2.1.5.12.1, MS-FSCC 2.4.1), never what the caller could open now |
| `QUERY_INFO` file system classes | `StatFS` and `Quota` for `FsSize`, `FsFullSize`, the latter with a zero principal, the caller's own; none for the others, which the tree holds | the total is the lower of `StatFS`'s and the quota's limit, and the caller's free space the lower of `StatFS`'s and what the quota leaves, each decided on its own; `FsFullSize`'s actual free space is `StatFS`'s |
| `QUERY_INFO` security | `GetACL` through the open | the owner and group come with it ([§11](#11.%20Security%20descriptors)) |
| `QUERY_INFO` quota | `Quota` | |
| `SET_INFO` `Basic`, `EndOfFile`, `Allocation` | `SetAttr` | timestamp suspension is `AttrChange.Suspend`; an allocation is a size that only shrinks, `AttrChange.ShrinkOnly` (§9.3); a `Basic` that names no time and no attribute makes no call |
| `SET_INFO` `Mode` | `SetAttr` with `WriteThrough` through the open, when write-through changes; otherwise none | write-through applies to the open's later writes (§9.4); the other I/O flags are held with the adapter's open and answered to its own queries |
| `SET_INFO` `Position` | none | the byte position, held with the adapter's open and answered to its own queries |
| `SET_INFO` `Disposition`, `DispositionEx` | `SetAttr` with `DeleteOnClose` through the open; for `DispositionEx`, `DeleteNow` and `IgnoreReadOnly` beside it by its flags | §16.3 |
| `SET_INFO` `Rename` | `Rename` with the open as `from.Open` | a directory's replaces nothing (§13) |
| `SET_INFO` `Link` | `Link` | none for a directory's open (§13) |
| `SET_INFO` `FullEa` | `ChangeXattrs` | [§9.5](#9.5%20Extended%20attributes) |
| `SET_INFO` security | `SetAttr` with its ACL set, through the open | the owner, the group and the lists in one call ([§11](#11.%20Security%20descriptors)) |
| `SET_INFO` quota, `FsControl` | none | refused ([Appendix E.3](#E.3%20Not%20supported)) |
| `OPLOCK_BREAK` (lease or oplock acknowledgement) | `AckRecall` | `NoRecall` and `ErrInvalid` as §6.2 maps them |
| `CANCEL` | `CancelLock` for a waiting lock; otherwise none, a notification's watch staying (§8) | |
| `ECHO` | none (adapter only) | |
| srvsvc `NetShareEnumAll` | `ListShares` | |
| srvsvc `NetShareGetInfo` | `ListShares`, filtered by name | |
| srvsvc `NetSrvGetInfo`, wkssvc `NetWkstaGetInfo` | none: `vfs.Service`'s `ServerNames` | |
| lsarpc `LookupSids`, `LookupSids2`, `LookupNames3` | none: `vfs.Service`'s `Spell`, `Find`, and `ServerNames` for a name with no domain ([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)) | |
