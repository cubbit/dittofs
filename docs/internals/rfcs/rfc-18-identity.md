---
rfc: 18
title: "RFC 18 — identity and authentication"
component: identity
status: draft
depends_on:
  - "[[rfc-0-data-lifecycle]]"
  - "[[rfc-7-namespace-metadata]]"
  - "[[rfc-13-configuration]]"
  - "[[rfc-14-open-state]]"
  - "[[rfc-15-topology]]"
  - "[[rfc-16-metadata-store]]"
  - "[[rfc-17-vfs]]"
  - "[[rfc-19-authorization]]"
  - "[[rfc-20-adapters]]"
  - "[[rfc-21-nfs]]"
  - "[[rfc-22-smb]]"
  - "[[rfc-23-control-plane]]"
  - "[[rfc-24-resources]]"
  - "[[rfc-25-observability]]"
  - "[[rfc-26-catalog-backups]]"
aliases:
  - RFC 18
  - identity and authentication
tags:
  - rfc
---
# RFC 18 — identity and authentication

**Status:** draft. [§12](#12.%20Open%20questions) lists what is known to be undecided.
**Audience:** anyone changing how a client signs in, how a user, group or
Windows SID becomes a principal, how squashing works, or any cache keyed on who
the caller is.

| This RFC | Not this RFC |
| --- | --- |
| **Who** the caller is: principals and their kinds, the well-known principals (name, ID, who matches), spellings, sign-in and what it proves, and the caller a call acts as on one share — its principal, groups, deny-only principals, share access and its `authenticated`, `admin` and privileged flags, after squashing | **What that caller may do to a file** — entries, rights, the order a decision runs in, the share ceiling, what privilege lets a caller do: [RFC 19](rfc-19-authorization.md). The records and their key encodings: [RFC 16](rfc-16-metadata-store.md#2.2%20Identity%20types). How each protocol spells a principal, a credential or a refusal on the wire: [RFC 21 §11](rfc-21-nfs.md#11.%20Translation), [RFC 22 §16](rfc-22-smb.md#16.%20Translation) |

Conventions, RFC 2119 keywords and test tiers are set once in the
[index](rfc-index.md). This document specifies behaviour, not the current code;
[Appendix B](#Appendix%20B%20%E2%80%94%20where%20the%20current%20code%20differs) says where the code differs.

---

## Start here

*Explanatory. The rules are in §1 onward; where this section and a rule differ, the rule wins.*

### In plain words

Every call a client makes is made by someone. This RFC says who, and how we
know, in three steps.

1. **Sign-in.** Where a protocol proves something — a Kerberos ticket, an NTLM
   exchange — the adapter passes the handshake to `vfs.Service`'s `SignIn`, and
   identity checks it (§3). The adapter keeps the result for the connection. A
   claimed or empty credential — NFS `AUTH_SYS`, `AUTH_NONE` — signs in to
   nothing: the adapter goes straight to step 2 with what the client stated.
2. **Mapping.** What was proved or claimed — a Kerberos name, a SID, a uid —
   names a **principal**: the never-reused ID that files, ACLs, grants and
   quotas name (§2). Mapping also runs the other way, so a stored principal can
   be shown as a uid, a SID or an `owner@domain` string (§4).
3. **Resolution per share.** On every call, the share's policy turns that into
   the **caller**: squashing may replace the principal with the share's
   anonymous one, the groups are collected, the share's grants give its access,
   and three flags say how far it is trusted (§6).

What the caller may then do to a file is [RFC 19](rfc-19-authorization.md)'s.

**The problem, with one example.** alice and bob are users in the company's
directory. Neither has a Unix uid recorded there. A server that fills a missing
uid with a default — 1000, say — gives both of them uid 1000.

alice signs in on alice-pc over SMB. Her Kerberos ticket carries her Windows
groups, among them `Finance`. bob mounts `builds` from build01 with `sec=krb5`.
The NFS adapter, seeing uid 1000 for both, caches "uid 1000 on `builds`" with
the identity it built first: alice's, with `Finance`. bob's next call hits that
entry, and he now matches every ACL entry that grants `Finance`. Nothing errors
and no test goes red: every test used one user.

With this RFC:

1. alice and bob are two principals. A missing uid is never defaulted; each
   gets one allocated, recorded once and never reissued (§2.3).
2. The one cache of who a caller is keys on what was proved — the proof kind,
   the Kerberos name, the SIDs — never on a uid alone (§7.1). bob's call misses
   alice's entry.
3. The conformance suite signs alice in over Kerberos, sends her uid from
   another host over `AUTH_SYS`, and asserts that the second caller gets none
   of her groups (§10).

**The words you need.**

- **principal** — anything a file, ACL entry, grant or quota can name: a user, a
  group, a machine, or one of a few fixed identities such as anonymous (§2.1).
- **spelling** — one protocol's name for a principal: a uid, a SID, a Kerberos
  name, an `owner@domain` string. Nothing inside the service compares
  spellings; it compares principal IDs (§2.2).
- **proof kind and protection** — two separate, ordered measures of a request.
  The *proof kind* says how well the sender was checked: `None` (nothing was
  presented), `Claimed` (the client stated numbers nobody checked), `Secret` (it
  answered a challenge only a password holder could) or `Ticket` (a trusted
  third party vouched for it). *Protection* says what guards the messages:
  `None`, `Integrity` (signed) or `Privacy` (encrypted). An `AUTH_SYS` call is
  `Claimed`/`None`; the same user on `sec=krb5i` is `Ticket`/`Integrity`. A
  share sets a floor on each (§6.1).
- **evidence** — what one sign-in established: the verified name, the principal
  it was bound to, and the group SIDs a trusted party signed (§3.1).
- **caller** — what one call acts as on one share: a principal, its groups,
  its share access and three flags (§6.1).
- **squash** — replacing the caller's principal with the share's anonymous one
  (§6.2).

**What this RFC promises.**

- Two different proofs never collapse into one caller, whatever numeric IDs
  they share, and no cache can make them.
- An ID, once given to a principal, is never given to another.
- An outage of the store or the directory refuses what it cannot decide; it
  never grants a default, a guest's access or an anonymous one in its place.
- A failed sign-in is a failed sign-in, never a guest session.

The rest are invariants, [§9.1](#9.1%20Invariants).

![Sign-in on the node holding the connection: the adapter passes one handshake round through vfs.Service's SignIn to identity's Authenticator, which throttles first, then verifies the ticket or NTLMv2 response against the keytab, an NT hash or a domain controller and binds it to one principal. The adapter keeps the returned Identity, with the keys beside it, and answers any error as a logon failure, never a guest session](img/rfc18-signin.svg)

![One request: the gateway forwards the adapter's Identity unread to the file's primary, which fences it, admits it, resolves it to a Caller unless the one caller cache already holds it, and then asks Files.Authorize. Any store or directory error, disabled principal or over-cap group list is refused, never served as guest or anonymous](img/rfc18-resolution.svg)

### Scenarios

**alice signs in on alice-pc and opens her profile container.** alice-pc sends
`SESSION_SETUP` with a Kerberos ticket. The SMB adapter hands it to `SignIn`;
identity decrypts it with the keytab key, checks its times, verifies the PAC —
the group list the domain controller signed — checks that the PAC's user SID is
the SID on alice's record, and binds the evidence to alice's principal (§3.1,
§3.4). Her first `CREATE` on `profiles` carries an `Identity` built from that
evidence. Resolution re-reads alice's record — not disabled — maps her group
SIDs to group principals, finds nothing to squash and reads her grant,
read-write. The caller is alice, `authenticated`, not `admin`. One ticket, one
principal, on every call of the session.

**The domain controller stops answering during a sign-in storm.** At 08:55 the
directory stops answering. Users whose entries the node resolved within the last
20 minutes — the 5-minute TTL plus the 15-minute grace — are served from the
cache, counted as stale (§5.3). A user the node has never resolved, or resolved
too long ago, is refused with the protocol's logon failure, counted. Nobody is
let in as a guest. Known users keep working for a bounded time; nobody new gets
in until the directory answers.

| Scenario | Outcome | § |
| --- | --- | --- |
| build01's root runs `tar xpf` on a share with `Squash = root` | uid 0 maps to root, which is squashed to the share's anonymous principal; its `chown` is refused `EPERM`, as on a Linux server with `root_squash` | §6.2 |
| an operator disables bob while bob-pc holds open handles | the principals generation rises; within a second every node refuses bob's next call, on every protocol, though his handles stay open | §7.2 |
| bob lists `builds` over NFSv4 on Kerberos | owners show as `name@domain`; a deleted owner as `nobody@domain`; a name in another domain is refused | §4.5 |

---

## 1. Purpose

Identity decided in many places is identity with many gaps: each adapter maps
names its own way, each cache keys on the fields its author thought of, and
each outage path picks its own fallback. This RFC owns identity once.

### 1.1 Non-goals

This RFC **MUST NOT** be read as specifying any of these, which their owners
state:

| Topic | Owner |
| --- | --- |
| what a caller may do to a file: entries, rights, evaluation, the share ceiling, privilege's effect | [RFC 19](rfc-19-authorization.md) |
| the chokepoint, and the ACL as a record | [RFC 7 §7.1](rfc-7-namespace-metadata.md#7.1%20One%20chokepoint), [§2.6](rfc-7-namespace-metadata.md#2.6%20ACL%2C%20and%20how%20it%20agrees%20with%20the%20mode) |
| the records — `User`, `Group`, `Membership`, `ShareGrant`, `ExportPolicy`, `Secret`, the protocol-ID index — their store views and key encodings | [RFC 16](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities) |
| the order of admission: share state, minimums, client rules, then this RFC's resolution | [RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees) |
| handshake wire forms, and which credential gives which proof kind and protection | [RFC 21 §11.1](rfc-21-nfs.md#11.1%20Identity), [RFC 22 §16.1](rfc-22-smb.md#16.1%20Identity) |
| the management API's tokens, sessions, roles and sign-in throttle | [RFC 23 §5](rfc-23-control-plane.md#5.%20Authentication%20and%20authorization) |
| where secrets are stored and how they rotate | [RFC 13 §7](rfc-13-configuration.md#7.%20Secrets) |

OpenID Connect reaches the management API only: neither NFS nor SMB can carry
a bearer token, so an identity provider reaches file access only as a directory
or a Kerberos realm it backs (§5).

## 2. Principals

### 2.1 Kinds and well-known principals

A **principal** is a `Principal` value
([RFC 16 §2.2](rfc-16-metadata-store.md#2.2%20Identity%20types)): a kind and a
`PrincipalID`, a random number drawn once and never reused. Principals differ in
who creates their record. An operator creates **local users and groups** through
the management API. Identity creates the others itself, the first time it meets
them; this RFC calls that **minting a record**. A **directory user or group** is
minted at its first lookup in the directory, and a **machine** at its first
Kerberos sign-in under a host or service name. **Well-known** principals are
never created: they have the same fixed ID in every installation. Minting a
record never grants file access.

*Example.* The operator creates alice, a local user. bob exists only in the
directory; at his first sign-in identity mints his record, with a fresh
`PrincipalID` and his directory SID. build01's NFS client signs in as
`host/build01.corp.example@CORP.EXAMPLE`, and identity mints a machine record
for it.

| Kind | Its record comes from | Spellings it carries | Can it sign in? |
| --- | --- | --- | --- |
| **local user** | the management API: a `User` record | name, uid, its primary group's gid, SID; optionally a Kerberos name | NTLMv2 against its NT hash; Kerberos if a KDC issues it tickets; `AUTH_SYS` by uid |
| **directory user** | minted at first lookup (§5.1), then a `User` record like any other | the directory's name and entry ID; SID and uid from the directory or allocated | Kerberos; NTLM pass-through; `AUTH_SYS` by uid |
| **group** | a `Group` record, local or minted from the directory | name, gid, SID | never |
| **machine** | minted at the first Kerberos sign-in of a host or service name | its Kerberos name only: no file spelling (§2.4) | Kerberos only |
| **well-known** | fixed IDs, below | as RFC 21 and RFC 22 spell them | anonymous and root only, as below |

**Well-known principals.** Each has a fixed ID, so a stored ACL entry can name
it; the byte is its ID's last byte
([RFC 16 §2.2](rfc-16-metadata-store.md#2.2%20Identity%20types)). Each is
matched by a field of the caller (§6.1), never by privilege: a privileged caller
skips the walk ([RFC 19 §3.5](rfc-19-authorization.md#3.5%20Privilege%20and%20the%20system-security%20right)),
so a principal matched by privilege would grant nothing anyone walks.

| Byte | Principal | Who matches |
| --- | --- | --- |
| `0x01` | owner (`OWNER@`) | the file's current owner |
| `0x02` | group (`GROUP@`) | a member of the file's current group |
| `0x03` | everyone | every caller |
| `0x04` | owner rights | the file's owner; an entry naming it withdraws the owner's implicit rights ([RFC 19 §3.1](rfc-19-authorization.md#3.1%20One%20request%2C%20in%20order)) |
| `0x05`, `0x06` | creator owner, creator group | no caller: placeholders inheritance replaces ([RFC 19 §4.4](rfc-19-authorization.md#4.4%20Inheritance)) |
| `0x07` | authenticated users | a caller with `Authenticated` set (§6.5) |
| `0x08` | administrators | a caller with `Admin` set (§6.5) |
| `0x09` | system | no caller: nothing a client presents is the server's own system |
| `0x0A` | network | every caller: every caller arrives over the network |
| `0x0B` | built-in users | as authenticated users |
| `0x0C` | **anonymous** | a caller whose `Principal` is it: a `None` caller, an anonymous or guest session, a caller squashed under a policy whose `Anonymous` is it (§6.2) |
| `0x0D` | **root** | a caller whose `Principal` is it: a claimed uid 0, or a name an operator linked to it (§4.2) |
| `0x0E` | **root's group** | a caller with it among its groups: a claimed gid 0 no share root-squashes (§6.2), or root whose groups are its closure (§6.3) |
| `0x0F` | **anonymous's group** | a caller with it among its groups: a claimed gid 65534, a claimed gid 0 on a root-squashed share (§6.2), or anonymous whose groups are its closure, as a squashed caller's are (§6.3) |

- **Anonymous** holds uid 65534, reserved to it, and its group gid 65534. It is
  never `authenticated`, never `admin` and never privileged.
- **Root** holds uid 0, reserved to it, and its group gid 0. It is privileged
  where a share leaves it unsquashed (§6.5), and owns what it creates there, as
  the superuser does on a POSIX server.
- **Neither group has a record**, so no user is made a member of one and no grant
  names one. The closure of root and of anonymous (§6.3) is its own group, so a
  squashed caller is in anonymous's; a claimed uid 0 or 65534 no share squashes is
  in the groups it claims, as any caller is. A file one of them creates holding no
  group is given its group.
- A caller whose `Authenticated` is unset matches neither authenticated users
  nor built-in users, though an entry naming its own principal does; what that
  means for a tree's ACL is
  [RFC 19 §2.3](rfc-19-authorization.md#2.3%20Principals)'s.
- A well-known principal with no row here matches no caller. What a set naming
  one does is [RFC 19 §2.8](rfc-19-authorization.md#2.8%20What%20a%20stored%20ACL%20may%20hold)'s.

> decision: uid 0 is a well-known principal, root, not a user an operator
> creates. Without it a claimed uid 0 maps to no principal, acts as anonymous,
> and a share with `Squash = none` behaves like `all` for root: `chown`,
> `tar xpf` and restores fail, and root's files are owned by 65534. The cost is
> that root is one principal across every client host, as it is to a POSIX
> server with `no_root_squash`. Overturned if a deployment needs root on one
> host told apart from root on another; that is a per-host link, not a second
> rule.

> decision: gid 0 and 65534 are principals of their own, not root and anonymous
> under another number, as every other gid is a principal apart from the uid
> equal to it. As one principal, an ACL entry for the user and one for the group
> are stored as the same entry, which then matches either only the user or
> everyone holding the gid, and one of the two is not what was set. Samba keeps
> them apart, as `S-1-22-1-0` and `S-1-22-2-0`, and so does the Linux kernel's NFS
> server. Overturned if a protocol spells the two with one name.

**Administrator is not a kind.** A principal is an administrator of a share
when that share's grant names it `admin`, and that counts only for a proof of
`Secret` or above (§6.5). No record, uid, group name or management-API role
makes a principal an administrator of files.

**Guest is not a kind either.** An SMB client that asks for a guest session
gets an anonymous one (§3.6).

![Creating a user: the management API validates the request and writes the record, its unique index rows, any IDs it names allocated and the raised principals generation in one create-only transaction. Every node then reads the new generation within a second and applies it, so the next sign-in or call binds to the new principal](img/rfc18-create-principal.svg)

### 2.2 Spellings

Each protocol names people its own way: NFSv3 by a number, SMB by a SID,
Kerberos by `name@REALM`, NFSv4 by `name@domain`. Each of these forms is a
**scheme**, and a principal's name in one scheme is one **spelling**. A
principal has at most one spelling per scheme. Some spellings are **stored**:
written on the `User` or `Group` record and as one row of the protocol-ID index
([RFC 16 §4.2](rfc-16-metadata-store.md#4.2%20Keys%3A%20per-file%2C%20per-share%2C%20content-addressed)),
which answers "who holds this spelling?". Others are **derived** when needed,
from the name and a configured domain. Reading a spelling off the wire goes
through the index; writing one onto the wire reads the record.

| Scheme | Spelling | Unique among | Who has one | Stored |
| --- | --- | --- | --- | --- |
| `uid` | a 32-bit number | users | every user with a file spelling (§2.4), always (§2.3) | yes |
| `gid` | a 32-bit number | groups | every group, always (§2.3) | yes |
| `sid` | a Windows SID, binary form | users and groups together | every user with a file spelling, and every group (§4.4) | yes |
| `krb` | `name@REALM`, as the KDC spells it | users and machines | a user whose Kerberos name §4.2 does not derive; every machine | yes |
| `dir` | the directory's immutable entry ID | users and groups | every directory principal (§5.1) | yes |
| name | the record's `Name` | users; groups | every user and group but a machine | yes |
| `oidc` | (issuer, subject): an ID token's `iss` and `sub` | users | accounts linked to an issuer (§8.2); no file protocol carries it | yes |
| `owner` | `name@domain` | — | derived from the name and `identity.nfs4_domain` (§4.5) | no |
| `qualified` | `DOMAIN\name` | — | derived from the name and the NetBIOS name of the installation or the directory (§4.6) | no |

- Every stored spelling **MUST** be unique in its scheme. A write that would
  give a second principal a spelling another holds **MUST** fail, as RFC 16's
  index makes it.
- The kind decides the scheme a number is in: uid 1500 and gid 1500 are two
  spellings of two principals, or of none.
- Nothing inside the service compares spellings. Every comparison of identity —
  a cache key, an open's principal
  ([RFC 14 §2.2](rfc-14-open-state.md#2.2%20Open)), a client record's creator
  ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)), a quota charge — compares
  `PrincipalID`s.
- `Scheme.Stored()` says which schemes have index rows; `Find` reads only
  those, and `Spell` derives the others.

*Example.* alice is `P-7f3a…`. Stored: uid 1500, SID `S-1-5-21-…-1107`, name
`alice`. Derived: `alice@corp.example` and `CORP\alice`. An `AUTH_SYS` call
with uid 1500 looks up the `uid` index and finds `P-7f3a…`; a `GETATTR` reads
alice's record and writes `1500`.

**An e-mail address is not a spelling.** A user's record **MAY** hold one,
`User.Email`
([RFC 16 §2.3](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities)).
It is optional, never defaulted, and names no principal to any check: no
mapping, squash, grant, ACL, cache key or index reads it. It is set through the
management API
([RFC 23 §3.5](rfc-23-control-plane.md#3.5%20Users%2C%20groups%2C%20grants%20and%20netgroups)),
or, for a directory principal, read from the directory entry (§5.1), which
makes it read-only to the API. It is stored as given, and the API refuses a
value that is not a syntactically valid address. It is personal data: it
**MUST NOT** appear in a log, a metric label, a span attribute or a logon event
([RFC 25 §5.4](rfc-25-observability.md#5.4%20What%20is%20never%20logged)), and
the API returns it as [RFC 23 §5.2](rfc-23-control-plane.md#5.2%20Roles) says.

> ponytail: no index and no lookup by e-mail address. Add a domain-folded index
> when a feature must find a principal from an address, such as an API sign-in
> by e-mail; uniqueness then needs deciding, since a directory may give two
> entries one address.

### 2.3 IDs are never defaulted and never reused

**The stable-ID rule.** An ID given to a principal is never given to another:

1. `PrincipalID` is drawn at random and never reissued
   ([RFC 16 §2.2](rfc-16-metadata-store.md#2.2%20Identity%20types)).
2. A uid, gid or RID (the last part of a SID, §4.4) that the installation
   allocates is drawn from a counter per scheme that only rises, inside the
   transaction that writes the record. An allocated ID **MUST NOT** be
   allocated again, even after its principal is deleted.
3. A uid or gid the operator assigns, or the directory supplies, **MAY** be any
   value no current principal holds. 0 is root's and 65534 anonymous's, or as a
   gid its group's (§2.1): neither is ever allocated, and either is refused for
   any other principal. 4294967295, `(uid_t)-1`, which `chown(2)` reads as "leave
   unchanged", is no principal's: it is refused for every principal, and an
   `identity.id_range` that reaches it is refused. A directory entry whose
   `uidNumber` or `gidNumber` is one of these three,
   or one another principal already holds, gets an allocated one instead, and
   the mint is counted (`identity_mints_remapped_total`, §9.2): failing the
   mint would refuse more than that entry, since a user mints in one batch with
   its groups, so one group whose `gidNumber` clashes would refuse every
   member's sign-in, every time. Assigning a deleted
   principal's uid to a new one gives the new principal no file of the old
   one's, because files name principals, never uids.
4. A missing uid or gid **MUST NOT** be filled with a default. A user created
   without one gets one allocated from `identity.id_range` (default
   2 000 200 000 to 2 147 483 647, chosen in §4.7). A directory principal gets
   the uid or gid its ID source gives (§4.7), else one allocated from
   `identity.id_range`. The write names the IDs the store allocates; a zero ID
   is never read as "allocate one"
   ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)).
   A principal with no file spelling holds none at all (§2.4). A change of a
   default moves no ID already written.

   **How the IDs meet a client's own.** Over NFSv4 with Kerberos, owners
   travel as names, and over SMB as SIDs, so on a share served only that way
   no ID clashes. Over NFSv3 under every flavor, and over NFSv4 with
   `AUTH_SYS` or for a principal with no name, owners travel as numbers, and a
   principal first seen over SMB still holds a uid, so on a share also
   exported that way the installation and its clients agree only when the ID
   source matches how the clients learn uids (§4.7). Even then, a number
   stored before, or set by an operator, can equal one a client gives another
   user: an ID allocated from the default range lies outside SSSD's default
   span, but a number already inside it is the case §4.7 bounds. An operator
   keeps the uids and gids they assign outside `id_range` and, under `sssd`,
   outside the formula's span, which the API enforces for a local principal;
   a directory principal's it holds to its formula ID or a number inside
   `id_range` (§4.7).

> decision: a missing uid is allocated, never defaulted. A default makes every
> principal without one the same principal to every check that reads a uid —
> `AUTH_SYS` admission, an NFSv3 attribute, a cache key — and that is the bug
> the opening example walks through. The cost is that an operator who creates
> a user without a uid sees a number they did not choose; they may change it
> before the user owns anything. Overturned only by a client protocol that
> must derive a uid from another spelling and cannot be given an allocated one.
> SSSD's algorithmic mapping is one, so §4.7's `sssd` source derives a
> directory principal's uid from its SID; that is a derivation from a spelling the principal alone
> holds, never a default shared by two.

**Changing a spelling.** An operator **MAY** change a user's uid or a group's
gid. The change writes the record and its index rows in one transaction and
touches no file. Over NFS the principal's files then show the new number;
`AUTH_SYS` clients that still send the old one act as whoever now holds it, or
as anonymous (§4.3). A SID **MUST NOT** change once the principal has one: it is
what SMB clients cache and store in their own ACLs.

### 2.4 Principals with no file spelling

**A principal with no uid is not a file principal.** On files it acts as the
share's `Anonymous` principal (§6.2), with anonymous's groups and every flag
false, and no share grant may name it: the management API refuses one. Two
kinds of principal follow from this rule.

- **A machine principal** is a host or service signing in for itself: the
  `host/build01.corp.example@CORP.EXAMPLE` or `nfs/build01…` name an NFS client
  uses for its lease and state operations, or a machine account such as
  `BUILD01$@CORP.EXAMPLE`. A Kerberos name whose first component is a service
  name (`host`, `nfs`, `cifs`, or any name with a `/`), or whose user part ends
  in `$`, is a machine name. Its first successful Kerberos sign-in with no
  record **MUST** mint it, held as a `User` record of kind `Machine` with its
  `krb` spelling, linked for its PAC's user SID if it had one (§4.2), and
  nothing else
  ([RFC 16 §2.3](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities)).
  It is still a principal of its own where state is compared: it is the caller's
  `Mapped` (§6.1), which NFSv4.1 state protection records
  ([RFC 21 §3.3](rfc-21-nfs.md#3.3%20Trunking%2C%20server%20owner%20and%20scope)),
  so two machines are two principals.
- **An API-only account** is a user record that exists only to sign in to the
  management API: a role, no uid, gid or SID, and no NT hash — the bootstrap
  administrator, a service account
  ([RFC 23 §5.1](rfc-23-control-plane.md#5.1%20API%20accounts%20are%20principals%20with%20a%20role)).
  No file protocol can present it, no ACL entry or owner can name it, and
  `Find` never returns it.

Giving an API-only account a file spelling — any scheme but `oidc` — makes it a
file user, and allocates the file spellings it still lacks in the same
transaction. A machine principal is never given one: a machine that needs file
access is linked to a user instead, by moving its `krb` spelling to that user
(§4.2), and its next sign-in binds to the user (§3.1). The move deletes the
machine record: the write that moves the spelling marks the machine deleted and
starts its deletion
([RFC 23 §3.5](rfc-23-control-plane.md#3.5%20Users%2C%20groups%2C%20grants%20and%20netgroups)).

*Example.* The bootstrap administrator `admin` and a CI account `deployer` can
create shares and grants, but cannot mount one.

> decision: machine principals are minted on sight, user principals are not
> (§3.3). A machine needs a principal of its own for state protection to mean
> anything, and minting one grants no file access, since it acts as anonymous
> and no grant can name it. Revisit if a KDC is shown to issue machine tickets
> to names the operator does not control; `identity_mints_total{kind="machine"}`
> is the signal.

### 2.5 Groups and membership

A principal's **groups** are every group it belongs to, directly or through
other groups: if alice is in `Accounts` and `Accounts` is in `Finance`, alice is
in both. This full set is the **closure**: the `Membership` records of the store
([RFC 16 §2.3](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities)),
nested groups included, and the groups a directory or a verified PAC reports
(§5, §3.4). Root and anonymous, which have no `Membership` record, are each in the
group of their own number (§2.1).

- The closure **MUST** be computed whole, or not at all. A partial list is not
  merely incomplete; it can grant access. A file whose ACL says "deny `Finance`
  write, allow everyone write" denies alice only if `Finance` is in her list.
  Leave it out because one lookup timed out, and alice can write. A resolution
  that cannot read every membership — a store error, a directory timeout —
  **MUST** fail. A cycle is not an error: each group is visited once, and only a
  failed read or the cap fails the closure.
- A principal in more than 1 024 groups **MUST** be refused at resolution, with
  the count logged. A group's membership never makes a principal `admin`; only
  a grant does (§6.5).

> decision: a principal over the group cap is refused, not truncated. A
> truncated group list is a wrong answer that looks right, and it can drop the
> group a deny entry names. 1 024 sits at the SID limit of a directory-issued
> access token (Appendix A), so a real account rarely meets it.

> ponytail: the cap is a constant. Make it a setting, or per share, when a
> deployment shows accounts above it.

### 2.6 Components, wiring and lifecycle

One component, the **identity server**, holds the authenticator (§3),
`Identities` (§4), the directory client and its cache (§5), resolution (§6),
and the management API's account checks (§8.1). The caller cache is
admission's, in `*vfs.Filesystem`, not identity's (§7.1).
`node.New` ([RFC 23 §2.1](rfc-23-control-plane.md#2.1%20The%20node%20builds%20its%20components))
builds it once on every node from one `Deps`. It builds no other component and
closes nothing it was handed. Its consumers get only the interfaces they call:

| Interface | Consumer | Handed as |
| --- | --- | --- |
| `Resolver` (§6.1) | `*vfs.Filesystem`, for admission | `vfs.Deps.Identity` ([RFC 17 §2.3](rfc-17-vfs.md#2.3%20Dependencies%20and%20wiring)) |
| `Authenticator` (§3.1) | `*vfs.Filesystem`, behind `vfs.Service`'s `SignIn` and `ServerNames` | `vfs.Deps.Auth` |
| `Identities` (§4.1) | `*vfs.Filesystem`, behind `vfs.Service`'s `Spell` and `Find` | `vfs.Deps.Names` |
| `APISignIn`, `TokenVerifier` (§8.1) | the management API | its `Deps` ([RFC 23 §2.1](rfc-23-control-plane.md#2.1%20The%20node%20builds%20its%20components)) |
| none | the adapters, which reach sign-in and naming only through `vfs.Service` ([RFC 20 §4.4](rfc-20-adapters.md#4.4%20Identity)) | — |

**A forwarded `Identity` is trusted because of the channel, not the value.** The
gateway forwards the adapter's `Identity` as a value to the file's primary,
which re-verifies nothing the gateway node's sign-in proved; it accepts the
`Identity` only because node channels are mutually authenticated
([RFC 15 §4.4](rfc-15-topology.md#4.4%20Node%20channels)), so only a node of the
installation can send one. A node's channel credential therefore asserts any
principal, and is as sensitive as the keytab. The primary **MUST** refuse, as
`ErrInvalid`, a forwarded `Identity` that is inconsistent with itself — evidence
with a principal at a proof kind below `Secret`, or none at `Secret` or above —
so a gateway bug becomes a refusal, not an impersonation. It resolves with its
own caches and re-reads the bound principal's record (§6.1), so a disable
reaches calls forwarded from every node.

> decision: identity is one component shared by `*vfs.Filesystem` and the
> management API, not part of `vfs`. The API signs in over no file protocol, so
> a sign-in path inside `vfs` would have the API depend on the filesystem
> service; a handshake round is per connection and acts on no share; and
> identity has its own suite (§10), run without a filesystem. Overturned if the
> API stops calling identity, leaving `*vfs.Filesystem` the only consumer; identity
> then folds into `internal/vfs`.

```go
package identity // internal/identity

type Deps struct {
	Store      Store               // the node passes its *metadata.Store unchanged, as vfs.Deps.Meta (RFC 17 §2.3)
	Secrets    SecretProvider      // RFC 13 §7: keytab, NT hashes, API password hashes, the bind credential, the machine-account password
	Logons     LogonSink           // RFC 25 §4.1's logon stream
	Issuers    IssuerKeys          // fetches each OpenID Connect issuer's keys over verified TLS (§8.2)
	Clock      Clock // the package's own subset of RFC 8 §2.1's Clock
	Metrics    *metrics.Registry
	Tracer     trace.Tracer        // §9.2's identity.authenticate span
	Logger     *slog.Logger
}

// Store is the store's calls identity makes, declared here. It has no Close,
// so the server cannot close what it was handed.
type Store interface {
	Principals() metadata.Principals     // RFC 16 §3's lookups and a user's record
	ControlPlane() metadata.ControlPlane // its Write: the control-plane records identity writes, each with its audit record
}

// New takes no settings and starts nothing. *Server implements Authenticator,
// Identities, Resolver, APISignIn and TokenVerifier; only the composition root
// holds it.
func New(d Deps) (*Server, error)
func (s *Server) Apply(st State) error         // from the node, first before Start; refuses an invalid setting and keeps the last applied
func (s *Server) Start(ctx context.Context) error // after the first Apply; the directory client dials lazily, so a down directory does not fail start
func (s *Server) Stop(ctx context.Context) error  // drops every in-memory table

// State is everything Apply delivers, swapped in as one snapshot
// (atomic.Pointer[state]): a call reads one State for its whole life, never a
// generation from one Apply and a setting from another.
type State struct {
	Generation uint64          // the principals generation (§7.2)
	Settings   config.Identity // the identity.* settings and the directory record
	Keytab     []secrets.Version // the keytab's versions in force, opened, current first (§3.3)
	Machine    []secrets.Version // the machine password's versions in force, opened, current first, each with its KeyVersion and HandedOver mark (RFC 16 §2.3); empty when not joined (§3.3, §3.5)
	NTLM       uint64          // the identity.ntlm setting's generation (§3.5)
	Serial     uint64          // set by Apply, not the node, under Apply's one lock: raised only when the State differs from the current one (§7.2)
}
```

`Deps` and `State` are the composed shape: an implementation adds each field
with the first code that reads it, so an early build holds fewer.
`Principals`, `ControlPlane`, `Records` and `Minter` are RFC 16 §3's views,
defined there once. `Store` gains a view with the first code that calls it, as
`Deps` gains a field, so `Records` and `Minter` join it with their first
callers; the node's `*metadata.Store` implements every view, so it satisfies
`Store` whatever it holds. identity writes through two of them. A `Minter`
write is one batch of new principal records (§4.1's mint): it never overwrites
a record, allocates the IDs it is told to inside its one transaction, raises
the principals generation once, and fails whole with `ErrExist` when another
principal holds a row it would write (§2.2). Every other write identity makes
goes through `ControlPlane.Write`, which commits it with its audit record in
one transaction: the installation's join and rotation records (§3.3, §3.5),
and a scheduled operation's record with its audit record.

**Start and stop.** No settings reach `New`. The node reads the records at
start and hands identity its first `State` through `Apply`, before `Start`. It
stops identity after `*vfs.Filesystem` and the management API, since a drain still
delivers calls that resolve and the API checks an account on every call; the
order is [RFC 23 §2.2](rfc-23-control-plane.md#2.2%20Start%20and%20stop)'s.

**Reconfiguration** arrives only through `Apply`, from the node's reconcile
([RFC 23 §2.3](rfc-23-control-plane.md#2.3%20The%20node%20reconciles%3B%20it%20does%20not%20take%20orders)).
The node that wrote a change applies it at once rather than at its next read,
so an operator's own next call sees it.

| Change | Effect |
| --- | --- |
| a principal, membership or protocol-ID row | a new generation; cached callers built under an older one are not served (§7.2) |
| a keytab `Secret` version | the new key is added, and an older one is kept for one maximum ticket lifetime (§3.3); no restart |
| a machine password `Secret` version | its derived keys are added, unless it is marked `HandedOver`, which derives none, and the secure channel signs in with it once the domain controller takes it; the previous version is kept as a keytab's is (§3.3, §3.5); no restart |
| the directory record | a new client and an empty directory cache; lookups in flight finish on the old client |
| `identity.ntlm` turned off | as §3.5 says |
| the `Installation` record's `Join` written not joined (a leave, §3.5) | the secure channel closed, pass-through refused and every pass-through session's next call refused, the machine password's derived keys dropped with no retention, rotations no longer scheduled; a Kerberos context under a derived key served until its `Expires` |
| `identity.id_range` | applies to the next allocation, the higher of the range's low end and one past the counter, and `ErrNoSpace` past its high end; no existing ID moves. Since the counters never rewind (§2.3), a write whose `Hi` is at or below the uid or gid counter's high-water mark could never allocate again, so it is refused `ErrInvalid` before it commits, the counters read tracked in its transaction ([RFC 13 §6](rfc-13-configuration.md#6.%20Validation)); only a write of `identity.id_range` is checked against the marks, so a range used up refuses no other `identity.*` write. A write, a put or a delete, that would leave a directory principal's uid or gid inside the current range and outside the new one is refused `ErrInvalid` too, naming the principal, the `uid` and `gid` index rows over the part of the range it gives up read tracked in its transaction, since under `sssd` such a number outside the span names its principal only inside the range (§4.7) |
| `identity.id_source` | a new `State`, so no caller built under the old source is served (§7.1, §7.2); under `sssd`, the apply reads the directory's domain SID at once and judges the pins and collisions that involve it (§4.7); applies to the next directory mint and the next uid or gid claimed, set or shown (§4.7); no existing ID moves, and the `remap-ids` operation rewrites them on an operator's command. A collision the new value causes, or clears, raises or clears `id_source_collision` (§9.2) at the apply |

**Restart.** Every table is in memory and is lost: evidence (clients sign in
again), the replay cache (§3.3), the logon throttle (§3.1) and the caches, which
start cold.

### 2.7 Package layout

The contract is `pkg/identity`, a leaf: outside the standard library it imports
only the store's value types (`entity`), the SID codec, `vfserr`, and
`golang.org/x/crypto`'s `argon2` and `md4`, which `NewHashes` derives with. It
holds the value
types (`Identity`, `ProofKind`, `Protection`, `Claims`, `Evidence`, `Keys`,
`SignInStep`, `Transport`, `SignInResult`, `KeylessSetup`, `KeylessOutcome`,
`ServerNames`, `Caller`,
`Spelling`, `Scheme`, `SID`,
`NTLMAuthenticate`, `KeytabName`), the interfaces of §3.1, §4.1, §6.1 and §8.1,
`NewHashes`, and the keytab import's checks the management API runs before it
seals a keytab (§3.3): `CheckKeytab`, and `KeytabNames`, the name and realm of
each key, which refuses what `CheckKeytab` refuses.
Its errors, `ErrLogonFailure` and `ErrUnknownPrincipal`, are
`vfserr`'s ([RFC 17 §4.3](rfc-17-vfs.md#4.3%20Errors%20are%20neutral%20values)). Its test helpers are `identitytest`: an in-memory directory and
domain controller, each held by its conformance suite to the real one
([RFC 29 §4.11](rfc-29-test-harness.md#4.11%20Test%20doubles)). The server is `internal/identity`,
with the LDAP client alone in `internal/identity/directory` so only it imports
LDAP; only `internal/node` imports the server. `pkg/vfs` aliases the value types
an adapter needs ([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)), so an
adapter imports `pkg/vfs` alone
([RFC 20 §2.3](rfc-20-adapters.md#2.3%20What%20an%20adapter%20may%20import)) and
neither identity package. The NTLM and SPNEGO wire code is
[RFC 20 §4.4](rfc-20-adapters.md#4.4%20Identity)'s.

## 3. Authentication

### 3.1 The authentication interface

Adapters run handshakes; this interface does the parts that need a secret or a
directory. Its one caller is `*vfs.Filesystem`, which passes `vfs.Service`'s
`SignIn` and `ServerNames` straight through, on the node holding the connection
([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)). Signatures are indicative:

```go
package identity // pkg/identity

// Authenticator verifies one handshake round. It has the same shape as
// vfs.Principals' SignIn, Keyless and ServerNames, so the filesystem passes them through.
type Authenticator interface {
	SignIn(ctx context.Context, step SignInStep) (SignInResult, error)
	Keyless(ctx context.Context, k KeylessSetup) // records a setup that reached no SignIn, or was refused after it (§3.6); decides nothing
	ServerNames(ctx context.Context) (ServerNames, error) // the names an NTLM CHALLENGE carries, and whether a NEGOTIATE names Kerberos (RFC 22 §4.1)
}

// ServerNames are the installation's own names, the settings' and the directory's
// from one applied identity state. ErrUnavailable before the first one.
type ServerNames struct {
	Computer, Domain       string // NetBIOS
	DNSComputer            string // the gateway host's
	DNSDomain              string // the realm when joined, else the host's own, or empty
	Joined                 bool
	Kerberos               bool   // a key is held for a cifs service name, imported or derived (§3.3)
}

// KeylessSetup is an SMB session setup that left no session with a key: one the
// adapter answered or refused without SignIn, or refused after it.
type KeylessSetup struct {
	Outcome KeylessOutcome
	Name    string // a guest's user name as presented, or the name SignIn gave the user of a KeylessRefused one; empty otherwise
	Client  netip.Addr

	Proof     ProofKind        // of the mechanism agreed on; ProofNone before one is, and for a null or a guest session, which NTLM alone makes
	Principal entity.Principal // whom SignIn accepted, of a KeylessRefused one alone
}

// KeylessOutcome is what such a setup was answered.
type KeylessOutcome uint8

const (
	KeylessInvalid KeylessOutcome = iota // refused without SignIn, for what the client sent, or a re-authentication that would change the session's kind
	KeylessAnonymous
	KeylessGuest
	KeylessRefused     // refused after SignIn accepted its user
	KeylessUnavailable // refused without SignIn, for what the server lacks
)

// SignInStep is one verification round: an AP-REQ for Service, or a decoded
// NTLM AUTHENTICATE with the challenge the adapter sent. NTLM's NEGOTIATE and
// CHALLENGE never reach identity: the adapter answers them and passes the
// challenge here.
type SignInStep struct {
	Kerberos  []byte            // an AP-REQ
	Service   Service           // NFS, CIFS, Host: the keytab service name a ticket is for
	Transport Transport         // NFS or SMB: the protocol the step arrived over, which the adapter sets
	NTLM      *NTLMAuthenticate // or an NTLM response to Challenge
	Challenge [8]byte
	Client    netip.Addr
	Context   *Evidence         // the context's current evidence, on a re-authentication (§3.8); nil otherwise
}

// SignInResult is an Identity with proof kind Secret (NTLM) or Ticket
// (Kerberos) and protection None, which the adapter raises per request as its
// protocol's signing or sealing allows, and the Keys beside it, never in it.
type SignInResult struct {
	Identity Identity
	Keys     Keys
}

// Evidence is what one sign-in established, and nothing more. It holds no key,
// so it is safe to copy into every request's Identity. It keeps no digest of
// itself: an unexported field set at sign-in is lost when the value crosses a
// node channel, so Key() digests it on each call (§6.1).
type Evidence struct {
	Name      string             // canonical: "alice@CORP.EXAMPLE", "CORP\\alice", a local user name
	Principal metadata.Principal // what sign-in bound Name to; every call acts as it
	SIDs      []SID              // from a verified PAC or a pass-through reply: user SID first; else empty
	DenyOnly  []SID              // marked deny-only by the signer (§3.4)
	Expires   time.Time          // the ticket's end time; zero for NTLM
}

// Keys is what the adapter's mechanism needs for the AP-REP and for signing
// and encryption. It is never copied into an Identity. Session is the context
// key: for NTLM the exported session key (§3.5); for Kerberos the one RFC 4121
// §2 names, the acceptor's subkey (Subkey) when the AP-REP sends one, else the
// authenticator's subkey, else the ticket's session key, kept whole, since SMB
// takes its first 16 bytes or all 32 by the cipher. APRep is empty when the
// AP-REQ asked for no mutual authentication.
type Keys struct{ Session, Subkey, APRep []byte }

type Service uint8

// Transport is the protocol a sign-in step arrived over.
type Transport uint8

const (
	TransportNFS Transport = iota + 1
	TransportSMB
)

// NTLMAuthenticate is the decoded AUTHENTICATE message the adapter's NTLM
// mechanism hands over, with the three messages' bytes kept exactly as sent so
// the MIC can be checked (§3.5). It carries no decoded MIC or MsvAvFlags:
// identity reads the flags from NTResponse, which the proof authenticates, and
// the MIC from Raw, so the adapter holds no unauthenticated copy to act on.
type NTLMAuthenticate struct {
	User, Domain, Workstation       string
	NTResponse, EncryptedSessionKey []byte
	Flags                           uint32 // NegotiateFlags
	Negotiate, Challenge, Raw       []byte // the wire bytes of NEGOTIATE, CHALLENGE and this AUTHENTICATE
}
```

**Evidence is bound to one principal for its life.** Before it returns, `SignIn`
**MUST** map what it verified to a principal and set `Evidence.Principal`: a
local NTLM user by the record it verified against, a Kerberos name by §4.2, an
NTLM pass-through answer by its verified user SID (§4.4), never by its
`DOMAIN\user` name. Evidence that maps to no principal fails as §3.3 and §3.5
say. Every call on that security context then acts as that `PrincipalID`:
resolution checks the principal's record on every call (§6.1) and refuses it if
disabled or deleted (§3.7), and **MUST NOT** map the name again. A name later
linked to, or reused by, another principal reaches the new one only through a
fresh sign-in.

- Every error `SignIn` returns **MUST** be one of `ErrLogonFailure`, for a wrong
  credential or an account that cannot sign in (the logon event's outcome says
  which, §9.2); `ErrInvalid`, for a malformed message; or `ErrUnavailable`, for
  an answer that could not be decided (a store, keytab or directory fault). The
  adapter answers each as the protocol's logon failure
  ([RFC 20 §4.4](rfc-20-adapters.md#4.4%20Identity)), and **MUST NOT** turn any
  of them into a guest or anonymous session (§3.6).
- `SignIn` reads only the store views, the directory cache (§5.2) and the
  secret provider, writes only the records a first sign-in mints (§2.4, §5.1),
  and **(cluster)** runs on the node that holds the connection.
- Evidence is valid until the security context ends, or until `Expires`. A
  request on a context past `Expires` **MUST** be refused with the protocol's
  expired-credential answer, but for the calls §3.8 lets through, so the client
  renews.
- **Repeated logon failures are throttled here**, not in an adapter: the
  authenticator sees every attempt from both protocols with the client's
  address. Past 10 `ErrLogonFailure` results in 10 minutes for one (name,
  client address), the name being the user part as presented, without its
  domain or realm, folded as §4.6 folds a name, so `alice`, `ALICE`,
  `CORP\alice` and `alice@CORP.EXAMPLE` count as one whichever source each
  routes to (§3.5), every further attempt from that pair **MUST** fail
  `ErrLogonFailure` before its credential is checked, until the window has
  passed with fewer, unless §7.3 evicts the pair from a full table. A UPN whose prefix is not the account's `sAMAccountName`
  (`alice.smith@` for `asmith`) counts apart, so such an account has two
  counts, each still under the domain's own lockout. The answer is the ordinary logon failure, so it tells a
  guesser nothing, and no account is locked: a local account is never locked by
  failures, and a domain account's lockout is the domain's.
- **Each attempt emits one logon event** to
  [RFC 25](rfc-25-observability.md#4.1%20Four%20streams)'s `logon` stream:
  success or failure with its outcome, the mechanism, the name as presented,
  the principal on success, and the client address. It **MUST NOT** carry the
  credential: no response, ticket, hash or session key. A session setup that
  reaches no `SignIn`, and one refused after `SignIn` accepted its user, which
  has the principal and the name `SignIn` answered, are recorded as §3.6 says.

> ponytail: throttling is in memory, per node. A restart forgets it, each node
> counts alone, and a guesser who spreads one name across many addresses, or
> many names across one, stays under it. Keep the counts in the metadata store,
> or add a per-address limit across names, when the logon stream shows a spray
> that this rule did not slow.

### 3.2 AUTH_SYS and AUTH_NONE prove nothing

`AUTH_SYS` carries a uid, a primary gid and up to 16 supplementary gids, as the
client asserts them. It is decoded by the NFS adapter and never signs in.

- The uid and gids are taken as sent, and mapped through the `uid` and `gid`
  indexes on every call (§4.3); nothing about them is verified. The
  credential's machine name and stamp **MUST** be ignored.
- An `AUTH_SYS` request reaches the service with proof kind `Claimed` and its
  ids as `Claims` (§6.1); `AUTH_NONE` with `None` and no claims. A credential
  that does not decode, exceeds the wire's limits, or uses any other flavour is
  refused before it is a request ([RFC 21 §11.1](rfc-21-nfs.md#11.1%20Identity)).
- A `Claimed` caller is never `authenticated`, and an `admin` grant confers
  nothing on it (§6.5). The only thing that makes an asserted uid worth anything
  is the network it came from, which the share's `MinProof` and client rules
  decide ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)).
- A `None` caller acts as the share's anonymous principal (§6.2).

**Supplementary groups past 16.** A share whose policy sets `ManageGIDs`
replaces the credential's gids with the closure of the mapped principal's
memberships (§2.5). Without it, the gids sent are the caller's groups.
`ManageGIDs` is deferred with `AUTH_SYS` to RFC 21's plan: RFC 16's
`ExportPolicy` has no such field until that plan adds it, so until then every
share behaves as with it off.

> decision: `ManageGIDs` is off by default. With it on, a principal's groups are
> what the store says, which is right where the store is the source of truth
> for groups and wrong where clients get groups from a local `/etc/group` the
> store has never seen. Turn the default on if most deployments are shown to
> hold groups in the store or a directory.

### 3.3 Kerberos

Kerberos is accepted over RPCSEC_GSS ([RFC 21 §10](rfc-21-nfs.md#10.%20RPCSEC_GSS))
and inside SMB's SPNEGO ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)).

- **Service names.** The installation accepts tickets for the service names its
  keytab holds — `nfs/<host>`, `cifs/<host>` and `host/<host>` — for every host
  name a node answers on: when joined, the computer account's `dNSHostName`
  and NetBIOS name, with each service `sPNMappings` maps to `host` on every
  host name its `servicePrincipalName` holds a `host/` name for (below), and every name an
  operator imports a key for. A ticket for any other name **MUST** be refused.
- **Encryption types are AES only.** The keytab holds AES128 and AES256 keys
  (`aes128-cts-hmac-sha1-96`, `aes256-cts-hmac-sha1-96`), an online join sets
  the computer account's `msDS-SupportedEncryptionTypes` to `0x18`, an offline
  join refuses an account whose value lacks either bit or is absent (§3.5), a
  keytab import holding a DES or RC4 key is refused whole, and a ticket under
  DES or RC4, or one whose session key or authenticator subkey is not AES,
  **MUST** be refused `ErrLogonFailure`.

> decision: AES only. DES is broken and RC4's key is the NT hash, so a domain
> still issuing RC4 tickets lets an NT hash forge them; current Active Directory
> releases are removing RC4 from their defaults. Revisit if a deployment's
> clients are shown unable to request AES tickets.

- **The keytab is a secret**: each key a `Secret` of kind keytab
  ([RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)), loaded only through
  `Apply`. A key rotates in this order: the new version is added to the keytab
  `Secret`; once every node reports it applied
  ([RFC 23 §2.4](rfc-23-control-plane.md#2.4%20What%20a%20node%20reports)), the
  key is changed at the KDC; the old version is kept for one maximum ticket
  lifetime after that, 10 hours plus the clock skew, then removed, a restart
  included: longer than RFC 13 §7 keeps another secret's previous version. So
  tickets under either key are accepted during the rollover, and a retired key
  is not accepted forever. "Every node" is every registered node, as RFC 23
  §2.4 counts them: one that stopped reporting still counts, as not applied,
  because it may still be serving on the old key, so it holds the rotation
  until it reports again or is decommissioned.
- **Checks.** `SignIn` **MUST** verify the ticket's encryption, its start and end
  times within a clock skew of 5 minutes, as Kerberos implementations use, the
  authenticator's freshness against a replay cache held in the node's memory,
  and, over SMB, the client-address rule RFC 22 §4.1 states.
- **The name.** The evidence's `Name` is the ticket's client name and realm,
  exactly as the ticket spells them. Mapping it is §4.2's, done once, at
  sign-in.
- **An authenticated user name that maps to no principal** — no `krb` row, no
  local user by §4.2's rule, and no directory entry — **MUST** be refused with
  `ErrLogonFailure`. A machine name is minted instead (§2.4).

> ponytail: the replay cache is in memory, per process. A restart forgets it, so
> an AP-REQ captured within the clock skew before a restart can be accepted once
> after it, and **(cluster)** each node keeps its own. A replay yields no session
> key, so it can sign no SMB request, every session signing
> ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)), and compute no RPCSEC_GSS
> verifier. Refuse
> authenticators stamped before the process start, or share the cache between
> nodes, when a replay across a restart or a fail-over is shown to reach
> anything.

> ponytail: the clock skew, the old key's retention and the hour a pinned
> domain controller may go unanswered (§3.5) are constants. Make one a setting
> when a deployment's KDC or domain is shown to need another value.

> decision: an unknown user principal is refused, not made anonymous. A
> Kerberos user the installation has no record of is either a directory
> misconfiguration or someone outside the organisation the KDC trusts; acting as
> anonymous would hide the first and admit the second to every share with an
> everyone grant. Revisit if a deployment is shown to need cross-realm users
> with no directory, and then as a share-scoped option.

**On a joined installation, the computer account's own service names are
keyed from the machine password.** A join registers `cifs/` and `host/`
service names, for the short name and the fully qualified one, on the computer
account, so a ticket for them is encrypted under that account's key. For
exactly the service names the computer account holds, identity derives the
keys from the machine password (§3.5) — the AES keys under the computer
account's salt, the realm in upper case, then `host`, the account's name
without its `$` in lower case, `.` and the realm in lower case — each tagged
with the account's key version number (`msDS-KeyVersionNumber`), because a
ticket names its key by that number, not by the `Secret`'s version. The number
is 32 bits, as the ticket carries it, never truncated to a keytab file's 8-bit
field. The account's service names are read at each join and rotation from its
`servicePrincipalName`, each `host/` name standing also for every service the
forest's `sPNMappings` maps to `host` (the `CN=Directory Service,CN=Windows
NT,CN=Services` entry of the configuration partition), `cifs` among them,
since Active Directory issues a ticket for those under the key of the account
that holds the `host/` name; an offline join reports which names it serves
through them, and a ticket's service name is compared with them
with ASCII letters folded (§4.6), as Active Directory compares them case-insensitively. A derived key follows its password's version: it is
applied with it, and kept after it stops being current for the retention
above. Only the version just below the current one is kept so: an older one is
removed at once, so a ticket under it is refused inside its 10 hours, the rare
ticket two rotations old, and a run of rotations never keeps an older password
usable past one retention. The one exception is a version marked `HandedOver` (RFC 16 §2.3), an
offline join's (§3.5): no key is derived from it, whichever node applies it and
after any restart, since the mark is stored with the version. A ticket for one of these names whose key version number no held key
carries is tried against each held derived key of its encryption type, the
current one first, so a ticket issued before the rotation has confirmed its
number, or by a domain controller whose number lags, still verifies. Every other service name a node answers on — `nfs/<host>`, another host
name, or a name registered on a separate service account — keeps an imported
keytab `Secret`, rotated in the order above. An imported key for a name the
computer account holds is refused, so no name has two keys.

> decision: the computer account's names are derived rather than imported,
> because their key and the machine password are one key; rotating them apart
> breaks every Kerberos sign-in for them at the first rotation. Samba keeps its
> keytab in step with the machine password the same way. Names on another
> account keep an imported keytab, since the machine password says nothing of
> their key. Overturned if no deployment registers a service name on the
> computer account, which leaves derivation without a user.

### 3.4 The PAC

A Kerberos ticket from a directory that issues PACs (MS-PAC) carries one: the
user's SID, its group SIDs and their attributes, signed by the domain
controller.

- The PAC's server signature **MUST** verify under the service key before any
  SID in it is used, computed over the PAC's bytes as received with both
  signature fields zeroed (MS-PAC 2.8.4), never over a re-encoding, so no byte
  the decoder skips goes unsigned. The signature's type **MUST** be the keyed
  checksum of the service key's encryption type, `HMAC-SHA1-96-AES256` (16) or
  `HMAC-SHA1-96-AES128` (15), with a 12-byte value; any other type, an unkeyed
  one such as CRC32 or RSA-MD5 among them, fails. Of a buffer type that appears more than once,
  only the first is used (MS-PAC 2.4). A PAC that does not verify **MUST** fail the sign-in. A
  PAC whose server signature verifies but which holds no logon-information
  buffer is treated as no PAC. In the directory's realm, whatever the record's
  schema, a ticket without a PAC **MUST** fail `ErrLogonFailure`, counted with
  outcome `no_pac`, unless the directory record sets `require_pac` to false:
  Active Directory issues one to every account but one marked
  `NO_AUTH_DATA_REQUIRED`, a PAC-less ticket there is how a domain account
  named like a local one would reach it (§4.2), and an Active Directory read
  through the `rfc2307` schema is still one. `require_pac` is for a KDC that
  issues no PAC at all, and defaults to true. In any other keytab realm, and in
  the directory's when `require_pac` is false, a ticket without a PAC is
  accepted, its groups then read from the store and the directory (§2.5).
- **The PAC is bound to the record.** Its user SID **MUST** equal the SID on the
  record §4.2 selected, or, when step 1's `krb` row selected it, the SID that
  row is linked for (§4.2), since a local user's or root's own SID is in the
  installation's domain, which no PAC carries; a row linked for no SID binds no
  ticket that carries a PAC. Its client name and authentication time **MUST**
  equal the ticket's. A mismatch fails `ErrLogonFailure`, logs the selected
  record's principal ID and, when one holds the PAC's SID, that principal's ID
  (never a name,
  [RFC 25 §5.4](rfc-25-observability.md#5.4%20What%20is%20never%20logged)),
  and binds nothing. A client name or authentication-time mismatch is checked
  before §4.2's mapping, so no record is selected yet: it logs the client's
  address and no principal ID. A name reused in the directory after its first
  holder was deleted is then refused rather than bound to the wrong person,
  whether the name selects a directory record or a `krb` row.
- The evidence's `SIDs` are the user SID and the group SIDs the PAC lists — its
  memberships, extra SIDs and resource groups — excluding any whose attributes
  mark them disabled. A SID in the installation's own domain (§4.4), in the
  built-in domain (`S-1-5-32-…`), or naming a user rather than a group, is
  dropped and counted: the directory's domain controller can vouch only for its
  own domain's groups. So is a SID of another domain of the forest, a
  universal group's or a `SIDHistory` one: no record holds it (§4.4), so no
  grant or ACL entry can name it and dropping it loses no deny, and it never
  fails the sign-in. Well-known SIDs are kept only where RFC 22 §16.3 lists
  them.
- **A deny-only SID is kept, apart.** A SID the PAC marks deny-only (Windows'
  `SE_GROUP_USE_FOR_DENY_ONLY`) is one the directory says may only take access
  away — as in a restricted administrator token. It **MUST** be carried in the
  evidence's `DenyOnly`, and from there in the caller's (§6.3). It matches only
  deny entries ([RFC 19 §2.3](rfc-19-authorization.md#2.3%20Principals)), never
  a share grant, and adds none of the groups it is a member of. Dropping it would
  lose its denies; folding it into `SIDs` would let it grant.
- PAC groups are the caller's groups as of the ticket's issue, so a group
  removed in the directory leaves a PAC-bearing session at the ticket's
  `Expires`, the bound for that case. Resolution unions them with the store's
  memberships; a PAC never removes a group the store records.
- **The PAC supplies groups only.** A directory principal's enabled state is
  read through the directory cache on every proof, PAC or not (§5.3).

> decision: only the PAC's server signature is verified; the KDC signature is
> not sent to a domain controller. A forged PAC needs the service key, which the
> keytab's seal protects. The password an administrator hands an offline join is
> known to whoever created the account, so no key is ever derived from it (§3.5):
> no ticket under a key its creator knows verifies, during the retention or
> before it. Its ceiling is the offline join itself: the first closing rotation
> sets its password over a secure channel authenticated by the handed-over one,
> so a creator on the network path during the join can observe the channel's
> set-up, whose session key the handed-over password derives, or answer it as a
> domain controller, and learn that password, and through it the second's,
> set over a channel the first authenticates. The creator must therefore be
> kept off the path while the join runs, which the operator guides say, since no
> check of the code can. Overturned if the keytab is ever readable
> without its wrapping key, or a deployment requires KDC-signature checks; the
> join's ceiling is lifted by setting the closing rotations' passwords over the
> directory's verified TLS when a deployment cannot keep the creator off the path.
> A second ceiling needs no forgery: the account's creator usually stays the
> computer object's owner, and an owner can write
> `msDS-AllowedToActOnBehalfOfOtherIdentity` and, through resource-based
> constrained delegation, have the domain controller sign a ticket for any user
> to the computer account's names; whoever may write an online join's
> organisational unit can do the same. The join reports the owner and that
> attribute (§3.5) and the operator guides say to transfer ownership, since no
> check of the code can take the owner's right away.

### 3.5 NTLMv2

NTLMv2 is accepted, inside SPNEGO or as a bare NTLMSSP message, when
`identity.ntlm` is on (the default).
NTLMv1 and LM are refused ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)), and
identity refuses an `NtChallengeResponse` of 24 bytes itself, so pass-through
never forwards one to a domain controller that would accept it.
`SignIn` decides one message from one of two sources:

| The message's domain, compared with ASCII letters folded, since realms and NetBIOS names are ASCII (a simple case fold would match the Kelvin sign U+212A to `k`) | Source | How |
| --- | --- | --- |
| empty with a user name that holds neither `@` nor `\`, or the installation's own NetBIOS name, which the CHALLENGE advertises when no pass-through is configured; with no directory configured, any domain with a user name that holds neither | **local** | the user is found by name; its NT hash, a `Secret` of kind nt-hash, verifies the NTLMv2 response computed with the user and domain as the message names them (MS-NLMP 3.3.2). A directory principal is refused: it has no local NT hash |
| the directory's NetBIOS domain or its realm, or empty with a user name ending `@` and the directory's realm (a UPN sign-in), with pass-through configured | **pass-through** | the response is sent once to a domain controller over the secure channel of the installation's machine account (MS-NRPC `NetrLogonSamLogonEx`), sealed and signed with AES; the reply carries the user's SID and group SIDs with their attributes, used as a PAC's are (§3.4), and the evidence maps by that user SID. The reply's `UserSessionKey` (MS-NRPC 2.2.1.4.11) is the session base key the domain controller computed (MS-APDS 3.1.5.2.1), used as a local sign-in's computed one is (below); a reply whose key is missing, short or all zero fails `ErrLogonFailure`, and so does a guest logon, a reply whose `UserFlags` holds `LOGON_GUEST` or whose user RID is 501, the domain's Guest (§3.6). The reply's `LogonDomainID` **MUST** be the directory's domain SID (§5.1); with none read, pass-through fails `ErrUnavailable` |
| anything else | — | `ErrLogonFailure`, counted with outcome `unknown_domain` so it is told apart from a wrong password |

Before any logon is sent over the secure channel, its set-up **MUST** verify
the domain controller's server credential (MS-NRPC 3.1.4.1); one that fails
refuses the channel, so no NTLM response reaches a peer that does not hold the
machine password.

Its set-up **MUST** also refuse a `NetrServerReqChallenge` server challenge
that is missing, not 8 bytes, or one byte repeated, all zero among them, before
computing the session key from it, and an all-zero server credential, a defence
in depth: no challenge the check above admits computes an all-zero credential,
since under AES-CFB8 with a zero IV only a repeated-byte challenge has one
(MS-NRPC 3.1.4.4.1). The flags `NetrServerAuthenticate3` negotiated are checked
for AES before the server credential, so a controller without AES is reported as
such.

The CHALLENGE's `MsvAvNbComputerName` **MUST** be `identity.netbios_name`, the
joined account's NetBIOS name, which identity hands the adapter's `gss`: a
domain controller may refuse a pass-through whose NTLMv2 response names a
computer other than the secure channel's account, and Samba does. The adapter
builds the CHALLENGE and its other AV pairs ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)).

A local user or group name never holds `@` or `\` (§4.6), so a name with
either is never local. `identity.netbios_name` **MUST NOT** equal the directory record's NetBIOS
domain, or a domain would route to both sources: a settings change naming the
record's domain, and a directory record naming the installation's own name as
its domain, later records included, are each refused at validation, naming the
other ([RFC 13 Appendix B](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings)).

> decision: with no directory applied, any domain is local; a first directory
> record that is refused leaves none applied. A client that is
> given no domain may send its own workgroup, as Samba's does, and refusing it
> would refuse a right password. No other source could decide the sign-in, and
> the response is still verified with the domain as sent. Samba's standalone
> server and a Windows server in no domain do the same. With a directory
> configured, joined or not, an unknown domain stays refused, so a directory
> user's sign-in is never tried against a local user of that name. Overturned
> if an installation with no directory ever routes a domain elsewhere.

> decision: with a directory configured, a UPN under one of the forest's
> alternate suffixes (`uPNSuffixes`), or a domain written with a trailing dot,
> is `unknown_domain`: only the directory record's realm routes to
> pass-through, and nothing reads the forest's suffixes. Overturned when a deployment's users sign in with an
> alternate suffix; the directory then reads `uPNSuffixes` from the partitions
> container at each record change.

- **The MIC.** Identity reads `MsvAvFlags` from `NTResponse`, which the proof
  authenticates, and the MIC from `Raw`; the adapter hands over no decoded copy
  of either (§3.1). When `MsvAvFlags` marks a MIC present, the MIC
  **MUST** verify over the exact NEGOTIATE, CHALLENGE and AUTHENTICATE bytes on
  the wire (MS-NLMP 3.2.5.1.2), and a flagged MIC that is missing or zero fails,
  local or pass-through. The MIC is keyed by the exported session key: the
  session base key, or, when `NTLMSSP_NEGOTIATE_KEY_EXCH` is set, the RC4 unwrap
  of `EncryptedRandomSessionKey` under it (MS-NLMP 3.1.5.1.2). The session base
  key is computed locally as `HMAC_MD5(NTOWFv2, NTProofStr)` (MS-NLMP 3.3.2),
  and through pass-through is the reply's `UserSessionKey`.
  Either failure is `ErrLogonFailure`. A message that asks for signing without
  key exchange is refused the same way.
- **Equal work.** The NTLMv2 proof is compared in constant time, and an unknown
  name costs the same work as a wrong password.
- **NT hashes exist only while NTLM is on**, and only for a user that holds file
  spellings and is not a directory principal: an API-only account keeps none,
  whatever its password. An NT hash is equivalent to the password for NTLM.
  `NewHashes` (§8.1) is the one place this rule is applied.
- **NTLM is weaker than Kerberos**, and the proof kind says so: an NTLM session
  is `Secret`, a Kerberos one `Ticket`. A share whose `MinProof` is `Ticket`
  refuses NTLM.
- **`ProofSecret` comes only from NTLMv2**, local or pass-through. While
  `identity.ntlm` is off, resolution refuses every `Secret` identity, and the
  setting arrives in a new `State`, which no cached caller built under the old
  one survives (§7.1), so no cached caller serves an established NTLM session.

**Turning NTLM off** refuses NTLM sign-ins and every call on an established NTLM
session from the `Apply` that delivers the setting — within a second of its
commit (§7.2) — and deletes every stored NT hash, as an operation in bounded
batches ([RFC 23 §4.6](rfc-23-control-plane.md#4.6%20Long-running%20operations)).
A password set derives its NT hash under the `identity.ntlm` generation it read,
and the API's write of it is conditional on that generation still being current,
so no NT hash is written after the deletion has passed its user. Sealing
wraps the hash and commits nothing; the sealed version is put in that same
conditional write ([RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)), so a
write the condition refuses stores no NT hash. Turning NTLM on again **MUST** be refused while
a turn-off's deletion has not completed: a deletion that stopped part way
leaves hashes it never reached, which turning NTLM on would make valid again.
[RFC 23 §4.1](rfc-23-control-plane.md#4.1%20Shape) is the
one owner of that rule: the state that records a completed deletion, every
write path it guards, how the refusal answers and how an administrator
finishes a deletion that stopped are its, and this RFC restates none of them.
Once on, it stores a hash only at a user's next password set.

> decision: turning NTLM off refuses established NTLM sessions as well, rather
> than letting them run to their end, because an operator turning it off is
> removing a weaker credential. Overturned if operators are shown to need a
> drain window.

> decision: NTLM is on by default. Workgroup deployments with local users have
> no KDC, and SMB clients outside a domain fall back to NTLM. A deployment with
> Kerberos everywhere turns it off. Revisit the default once local users are
> shown to be rare.

**The machine account.** Pass-through needs the installation joined to the
directory's domain as a computer account. Joining is an operation
([RFC 23 §4.6](rfc-23-control-plane.md#4.6%20Long-running%20operations)) that
seals a new password as a `Secret` first, as a rotation does, then creates the
computer object with that password, its service names and its
`msDS-SupportedEncryptionTypes` (§3.3). It takes two optional parameters: the
organisational unit to create the object in, a distinguished name strictly
under the directory record's base, never the base itself, by default the
domain's `Computers` container, which the domain names and which is not
checked against the base; and the object's DNS host name, by default the account's name in lower case, `.`
and the realm in lower case, which it writes as `dNSHostName` and from which
the fully qualified service names are made. An organisational unit not
strictly under the base, one given while the record names no base, or a host
name that is not a DNS name of two labels or more, is refused before the
join's first step. A join of either kind is refused while the directory
record's schema is `rfc2307`, which has no domain controller (§5.1), and while
the record names no realm or no NetBIOS domain, since pass-through compares a
sign-in's domain with the two; while the installation is joined, a write that
empties either is refused. The join's first step records the one
domain controller it uses, and every later step and a resumed join use that one,
so a controller that has not replicated the account never reads as "no such
account". A resumed join creates nothing if that controller already accepts the
sealed password, so a crash between the two leaves no password only the
controller knows. The probe has three answers: it accepts, it rejects, or it
could not be asked, which retries and never reads as a rejection. A join whose
pinned controller could not be asked for an hour fails, naming the controller;
a join run again then pins another, and is run with a takeover, since the
failed one may have created the account. A join of a joined installation,
online or offline, is refused `409` `joined` unless the request takes it over;
the check runs at the request and at the join's first step, never at a resumed
one. A join that fails before its seal leaves the installation as it was; one that fails after it leaves the installation not
joined, and `identity.netbios_name` unchanged, since the join writes it only at
its last step. It prunes the versions it
sealed but those it sent to a controller: the account's creation's, or each
closing rotation's set, so at most two, since the controller may hold the
second as its current password and the first as its previous one. Those stay
in force, unconfirmed, as a failed rotation's does (below), until a later join
completes: that join seals its own versions beside them and prunes them once it
is joined, so the rule of at most one unconfirmed version (below) holds only
on a joined installation. It is recovered by running a join again: an offline one once the
account's password has been reset, with a takeover while the installation is
still joined, or an online one with a takeover. The administrator credential an online join takes is used for that
one operation, held only in the memory of the node that took it, and never
stored, logged or put in the operation's record. The node holds it under the
operation's ID before the record that creates the operation is written, so the
join's first step never runs ahead of it; a hold whose operation is never
created ends when its request does. A join resumed without it,
after a restart or on another node, continues only if the account already
accepts the sealed password; one that must still create the account fails,
naming the missing credential, and is run again with a takeover. An online join **MUST**
refuse a computer account that already exists, naming it, unless the request
explicitly takes it over: `identity.netbios_name` defaults to `DITTOFS`, so a
second installation joining the same domain would otherwise reset the first's
password and break it. A takeover sets the password in the same order, and
clears `ADS_UF_ACCOUNTDISABLE` in the account's `userAccountControl`, so a
join after a leave (below) re-enables the account the leave disabled.
The online join creates the object over LDAP on its pinned controller with TLS
verified as §5.1's connection is, against the record's trust roots; v1's join
kept an opt-in `InsecureSkipVerify`, which is dropped here too.
An **offline join** takes instead a computer account an administrator created,
with its password, which the API stores before the operation starts as a
version marked `HandedOver` (RFC 16 §2.3,
[RFC 23 §3.5](rfc-23-control-plane.md#3.5%20Users%2C%20groups%2C%20grants%20and%20netgroups)).
The join refuses that version if it is not so marked, naming it, so a seal that
lost the mark fails closed. It verifies the password against a domain controller,
refuses an account whose `msDS-SupportedEncryptionTypes` lacks either AES bit,
naming the attribute and the value `0x18` to set, since an account created in
Active Directory Users and Computers has none, and reports which service names the account holds, so an operator knows which
names still need an imported key (§3.3), before the secure channel signs in
with the password; it then rotates the password twice
(below), because whoever created the account knows it and could derive the
computer account's service key and forge a PAC with it, and after one
rotation the creator could still set up a secure channel as the account: a
Windows domain controller accepts the previous password at
`NetrServerAuthenticate3` as well as the current one, Samba does not, and
either way a controller the first set has not reached still holds the
handed-over password.
**The second rotation's confirm proves no third set.** The join reads the
account's key version number from its pinned controller when it verifies the
handed-over password, and records it with that step. The second rotation's
confirm **MUST** find the controller accepting that rotation's version and
read exactly the recorded number plus two; anything else fails the join,
naming the number read. The number is the pinned controller's, and so is the
guarantee: a controller the two sets have not yet replicated to still accepts
the handed-over password until they do. A creator who sets a password of its own between the
two rotations, over a channel the handed-over password still authenticates as
the previous one, raises the number a third time, and would otherwise leave
that password the controller's previous one, a mismatch the ordinary confirm
below only reports. After the second set the handed-over password is neither
of the two the pinned controller accepts, nor any other once the sets replicate, so no later set by the creator can follow it.
Those rotations are the join's own last steps, not other operations: the join
is done only once the second has confirmed its password, so a crash between
storing and rotating resumes the rotations. A version marked `HandedOver` derives no
Kerberos key, so the computer account's names accept no ticket until the
rotation completes, and no ticket issued under it is ever accepted, which
costs only the tickets a client fetched in the minutes the join takes. The
secure channel signs in with it only to set the first closing rotation's
password: pass-through is refused until the second is confirmed, and the previous-version
fallback below never uses it (§3.4's decision names the join's ceiling). Either
join writes the account's name, without its `$` and in upper case, as
`identity.netbios_name` at its last step, once the account accepts the
password in force (an offline join's once its second rotation is confirmed), refusing
a name outside `[A-Z0-9-]` or longer than 15 bytes, which a joined
installation refuses to change; a local principal's `qualified` spelling
(§4.6), derived from that name and stored nowhere, changes with it. Domain controllers are found from the domain's
DNS service records, with fail-over between them, unless the directory record
names a domain controller address (and optionally a DNS server), which is then
used alone (§5.1). **The join's state is stored**, on the `Installation`
record's `Join` (RFC 16 §2.3), written by the join's, the rotation's and the leave's steps,
so it outlives the operation's record and a restart: whether the installation
is joined, the account's name, the computer object's owner and any value of
its `msDS-AllowedToActOnBehalfOfOtherIdentity` (§3.4's decision), and the last
rotation's time, outcome, tag and number read. A last rotation that failed
raises §9.2's installation condition `machine_password_rotation_failed`,
derived from that record, so only a rotation completed clears it. Each node
reports its own secure channel's health as the node condition
`machine_account_unhealthy`
([RFC 23 §2.4](rfc-23-control-plane.md#2.4%20What%20a%20node%20reports)).

**The machine password rotates** on a schedule shorter than the domain's
maximum machine-password age, in [RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)'s
order, as an imported keytab does (§3.3): the new password is sealed as a new
`Secret` version first, tagged with the key version number it will take, the
account's current one plus one, read from the domain controller the rotation
will set it at; once every node reports it applied, it is set at that domain
controller; then that controller's number is read again to confirm the tag. A
tag is written with its version and never changed: one the controller does not
confirm is reported, and its tickets still verify through the fallback to each
held derived key (§3.3). `msDS-KeyVersionNumber` is computed by each domain controller
from its own copy of the account, so one that has not yet replicated the
change answers the old number, and the rotation reads only the one it wrote
to. Until the domain controller takes the
new password, the secure channel signs in with the previous one, and it falls
back to the previous one on any controller that refuses the new one until the
retention passes, since another controller may not have replicated the change;
a previous version marked `HandedOver` is never used this way. "The previous
one" is the newest version before the current one that a controller confirmed;
the fallback tries the current version, then each earlier version in force,
newest first.
Each step is
recorded as RFC 23 §4.6 requires. Before every set, not only a resumed one, the
rotation asks the pinned controller whether it already accepts the sealed
version, and sets it only if not. The controller accepts a version when a
secure channel set up with it verifies the controller's server credential
(MS-NRPC 3.1.4.1); "rejects" and "could not be asked" are as for the join. A crash between sealing and setting leaves
no password only the controller knows, and a version a later rotation sets
again is never set twice, which would raise the account's key version number
past its tag. A rotation **MUST NOT** start until every node reports the previous one
applied, because a domain controller accepts only the current and the previous
password, and a second rotation would leave a lagging node with neither. Both
waits count every registered node, as the keytab's does (§3.3), so a node that
stopped reporting holds them until it reports again or is decommissioned. A
rotation that cannot start by its schedule is reported failed, so a lagging
node shows as `machine_password_rotation_failed` before the password ages out. A
rotation whose pinned controller could not be asked for an hour, to set or to
confirm, is reported failed the same way, naming the controller; the version
it sealed stays in force beside the previous one until a later rotation
completes, since the controller may have taken it before it went away. The
next rotation sets that sealed version rather than sealing another, so on a
joined installation at most one unconfirmed version is ever in force, however
many rotations fail. For the
same reason a resumed seal step that finds the current version already tagged,
unconfirmed, with the number it would write takes that version rather than
sealing another, so a crash after the seal commits and before the runner
records the step appends no second version. A rotation's confirm first asks
the controller whether it accepts the sealed version: one it does not accept
fails the rotation, naming it, since another set has replaced it. A rotation
whose version is accepted is complete at its confirm, whether the number read
matches the tag or not: a mismatch is reported and counted
(`identity_machine_key_version_mismatches_total`, §9.2), the tag is not
changed, and its tickets verify through the fallback above. An offline join's
second rotation is the one exception: its confirm completes only on the number
the join requires (above), and otherwise fails the join. At that confirm the
offline join is joined and writes `identity.netbios_name`, and at any
rotation's completion `machine_password_rotation_failed` clears. Pruning the
previous version once the retention passes follows, and changes none of them.

**Leaving the domain** is an operation
([RFC 23 §4.6](rfc-23-control-plane.md#4.6%20Long-running%20operations)),
`leave-domain`, that undoes a join: the installation stops acting as the
computer account first, then, online, disables the account at a domain
controller, or deletes it when the request asks to. It takes a mode. An
**online** leave takes an administrator credential, held as an online join's
is: in the memory of the node that took it, under the operation's ID before the
record that creates the operation is written, never stored, logged or put in
the operation's record. An **offline** leave takes none and never asks a domain
controller; it reports the account left behind, for an administrator to
disable or delete. A leave of an installation that is not joined is refused
`409` `not_joined` at the request, in the write that creates the operation; a
resumed leave never checks it, since its own first step made the installation
not joined. A leave is refused `409` `operation_running` while a `join-domain`
or a `rotate-machine-password` runs, and each of those while a leave runs, the
scheduled rotation included, each reading the other's running operations in
the write that creates its own, as a join and a rotation already do; so is an
offline join's hand-over write
([RFC 23 §3.5](rfc-23-control-plane.md#3.5%20Users%2C%20groups%2C%20grants%20and%20netgroups)).

Its first step is one transaction, and needs no domain controller: it writes
the `Installation` record's `Join` not joined, with its account, owner,
delegation, names and last rotation cleared, and records the account's name
with the step in the operation, since `Join` no longer holds it. Not joined
alone stops every use of the machine password: no node derives a key from it,
sets up a secure channel with it or rotates it while `Join` reads not joined
(below). Its versions stay sealed under `Installation.MachinePassword`, which
still names them, so none is orphaned: a later join seals its own beside them
and prunes them once it is joined, as it prunes those a failed join kept
(above). A leave would delete them in a step after the first, outside its
transaction, but [RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)
has no delete of a whole secret, its current version included, and
[RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)'s `Delete` waits on one.
From the `Apply` that delivers the first step, within a second of its commit
(§7.2), each node:

- closes its secure channel and sets up no other, so
  `machine_account_unhealthy` clears, and the installation's
  `machine_password_rotation_failed` clears with the record it is derived from;
- routes no message to pass-through: the directory's NetBIOS domain and realm
  fall to §3.5's "anything else" row, `ErrLogonFailure` counted `unknown_domain`,
  and the CHALLENGE advertises `identity.netbios_name` as when no pass-through
  is configured;
- **MUST** refuse every call on an established pass-through session. Resolution
  refuses a `Secret` identity whose evidence carries SIDs on an installation
  not joined: only a pass-through reply gives a `Secret` identity SIDs (§3.1's
  `Evidence`), while local NTLM and a delete-on-close mark resolved at the last
  close ([RFC 14 §9.4](rfc-14-open-state.md#9.4%20Delete%20on%20close)) give
  none, so no field is added to the evidence to tell them apart. A mark a
  pass-through session made still runs its unlink, as one an NTLM session made
  does once NTLM is off. The `State` that carries the leave is a new one, so no
  cached caller built under the joined one is served (§7.1);
- drops every key derived from the machine password, with no retention: a new
  ticket for one of the computer account's names is refused, as a ticket for a
  name no key covers is (§3.3), and so is an SMB re-authentication on one,
  which ends its context (§3.8);
- stops scheduling rotations.

A Kerberos context set up before the leave under a derived key keeps its
identity until its evidence's `Expires`, the ticket's end time, which the
domain's ticket policy sets: 10 hours by default in Active Directory, the
lifetime §3.3's retention assumes (decision below). A local NTLM
session, a Kerberos context under an imported keytab key, and every share
grant, ACL entry and principal record, directory or minted machine, are left as
they were: the directory record is not the join, so the directory, its cache
and the principals it resolved are untouched. `identity.netbios_name` keeps the
account's name and is changeable again, and an imported key for a name the
account held is no longer refused (§3.3). A share whose `MinProof` is `Ticket`
admits only callers whose ticket names a service an imported key still
covers: a client that fetched a ticket for one of the account's names fails
sign-in, one that falls back to NTLM is refused by `MinProof` `Ticket`
(above), and an NFS `sec=krb5` mount of such a name fails.

An online leave's second step pins one domain controller, found as a join
finds one, and over LDAP with TLS verified as §5.1's connection is, finds the
computer object by the account's name and sets `ADS_UF_ACCOUNTDISABLE` (`0x2`)
in its `userAccountControl` (MS-ADTS 2.2.16), or deletes the object when the
request asks to. It is done when the pinned controller reads the account
disabled, or reads no such account after a delete or for an account already
gone; an account already disabled is left as it is. A controller that could
not be asked retries, and one unanswered for an hour fails the step, naming
it, as a join's does. A step resumed without the credential, after a restart
or on another node, fails, naming the missing credential and the account.
Either failure leaves the installation left, since the first step has
committed: the operation fails naming the account and what was not done to
it, and an administrator disables or deletes it by hand.

A leave's result names the account, the controller, whether the account was
disabled, deleted, or left as it was, the service names that stopped accepting
tickets and the shares whose `MinProof` is `Ticket`; a leave that fails names
the same account, service names and shares in its problem
([RFC 23 §4.7](rfc-23-control-plane.md#4.7%20Errors)).
The route's audit record names the `leave-domain` call, the installation as
its target and the operation's ID as its outcome
([RFC 23 §6](rfc-23-control-plane.md#6.%20The%20audit)); the mode and whether
it deletes are the operation's parameters, as a join's are, and the credential
is in neither. Like a join, a leave keeps no idempotency record
([RFC 23 §4.5](rfc-23-control-plane.md#4.5%20Idempotency)), so no digest of
its body is kept. A join after a leave is a join of an installation that is
not joined: an online one finds the disabled account and is refused unless it
takes it over, which sets a new password and re-enables the account (above).

> decision: an online leave disables the computer account by default and
> deletes it only when the request asks to. A disable can be undone, keeps the
> object's SID for any ACL outside the installation that names it, and lets a
> later join take the account over and re-enable it. Its ceiling is §3.4's
> second one, which a delete would remove: the disabled object's owner can
> still re-enable it and set its password. Overturned if deployments are shown
> to leave disabled computer objects behind that nobody removes; the default
> then becomes delete.

> decision: a leave stops the installation acting as the account before it asks
> the domain controller, never after. The other order, a crash between the two,
> leaves an installation recorded joined whose account the controller has
> disabled or deleted, with nothing in the record saying why the secure channel
> and pass-through then fail. This order leaves at worst an account the
> controller still accepts, whose password versions nothing on the installation
> uses, so nothing on it signs in as the account; its ceiling is §3.4's second
> one: the object's owner can still set its password or its delegation and
> receive tickets clients ask for its names. The leave's result names the
> account for that reason. Overturned if an operation can hold both writes in
> one step, which a domain controller outside the store's transaction rules
> out.

> decision: a Kerberos context set up under a derived key runs to its ticket's
> end rather than being refused at the leave, because the evidence does not
> record which key verified its ticket, and refusing every directory
> principal's Kerberos context would also end those under an imported key,
> which the leave does not touch. The exposure is bounded by the ticket's
> lifetime, as a removed group's is (§3.4), and the context can renew nothing:
> its re-authentication fails. Overturned if an operator is shown to need the
> leave to cut those contexts at once; the evidence then records the key's
> source, an edit to `Key()` (§7.1).

> ponytail: pass-through reaches only the one directory's domain; §5.1's
> ponytail says when to follow trusts.

### 3.6 Anonymous and guest sessions

An SMB client may set up a session that proves nothing: an anonymous one, with
no user, or a guest one, naming the guest account.

- Both **MUST** be set up as **anonymous** sessions: the identity is `None`, the
  caller is the share's `Anonymous` principal (§6.2), and the session holds no
  secret key.
- Which shares each may reach is
  [RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)'s: a null session `IPC$`
  only, a guest also a share whose policy enables guest access and does not
  encrypt. This RFC widens nothing.
- A session setup whose credential fails **MUST** fail. It **MUST NOT** become
  an anonymous or guest session — not for an unknown user, not for a wrong
  password, not for a directory error.
- **A setup that reaches no `SignIn` is recorded all the same.** The adapter
  decides which case it has, and **MUST** report each through `Keyless` (§3.1);
  identity emits the logon event, so every event comes from one place:

  | Setup | Answer | Outcome |
  | --- | --- | --- |
  | anonymous | a session | `anonymous` |
  | guest | a session | `guest`, with the name as presented |
  | an empty user name sent with a response | `STATUS_LOGON_FAILURE` | `invalid` |
  | a token that cannot be read, or no mechanism in common | `STATUS_LOGON_FAILURE` | `invalid` |
  | Kerberos alone offered with no key held for a `cifs` name, or this server's names not known yet | `STATUS_LOGON_FAILURE` | `unavailable` |

  A re-authentication (§3.8) as one of them is recorded the same way when the
  session already is of that kind; one that would change the session's kind is
  refused as §3.8 says and recorded `invalid`. Each is counted in
  `identity_authentications_total` (§9.2). The mechanism, there and in the
  event, is the one agreed on, `kerberos` where it alone was offered and there
  is no key for it, and `none` where none was agreed on: a null and a guest
  session are always `ntlm`'s.
- **A setup refused after `SignIn` accepted its user is recorded too**, since
  `SignIn`'s own event says `ok`: one whose mechanism list was not proved
  ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)), one the filesystem holds no
  client record for, and a re-authentication (§3.8) that proves another user.
  The adapter **MUST** report it through `Keyless` as well, and its event, with
  outcome `refused`, names the principal and the mechanism as `SignIn`'s does.
  A setup that there is no room to hold until its next leg, and one whose client
  leaves before it is set up, are not reported: neither refuses the user, who
  signs in again to have a session.
- **None counts toward the throttle** (§3.1): no credential was checked and none
  names an account to guess at, or `SignIn` has counted the one it accepted.
- **The events of the setups in the table are folded.** Per outcome, mechanism
  and client address (an IPv4 address, an IPv6 /64), the first is emitted at
  once and opens a 60 s window. Each one the window sees is counted into one
  summary event at its end, which names an IPv6 client by its /64, and the next
  window starts there; a window that saw none ends the run, and the setup after
  it is a first again, as
  [RFC 25 §4.4](rfc-25-observability.md#4.4%20Bounds%2C%20drops%20and%20gap%20records)
  folds quota refusals. At most 1,024 windows are open on a node; a setup that
  needs one more is folded per outcome and mechanism alone, its events naming no
  client. The metric counts every setup, folded or not.

> decision: these events are folded, and a sign-in's and a refused setup's are
> not. A refused setup's follows a sign-in's, so it at most doubles what one
> client writes, and it alone says whose session was refused. A null session
> costs its client nothing and is never refused, so a loop of them would fill
> the `logon` ring (RFC 25 §4.3's 4,096 entries) and push real sign-ins out.
> A client repeats a refusal that made no `SignIn` as cheaply. Folded, one
> address costs two events a minute for each outcome and mechanism, and 1,024
> windows at two events each, with those that name no client, stay under
> the ring's size even if one minute's events arrive at once. The price is the
> time of each repeat, and a guest's name but the first's. Overturned if an
> audit must hold every guest session: then emit those one by one, and bound
> them another way.

> decision: a server with no key for a `cifs` name raises no condition. Every
> server that is not joined and was given no keytab is one, and serves its NTLM
> clients as it should. One that lost its key says so where the key is read
> (§3.3), and here at the first client it turns away: `unavailable` by
> `kerberos`, on the record and in the metric an alert can watch. Overturned if
> a joined server is seen to lose its keys with neither noticed.

> decision: no "map to guest", and guest is proof `None`. A server that answers
> a wrong password with a guest session turns every typo into a session the
> client did not ask for, and a directory outage into access. A guest proves
> nothing a null session does not, so one anonymous principal covers both, and
> the only difference between them, which shares admit a guest, is a share
> setting RFC 22 applies. Revisit if a deployment needs a guest told apart from
> anonymous in a file's owner or an ACL entry.

### 3.7 Disabled and deleted principals

- A principal whose record is `Disabled` **MUST** fail sign-in with
  `ErrLogonFailure` (logon outcome `disabled`). One marked deleted
  ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer))
  has lost its name indexes in the mark's own transaction, so it is found by no
  name: its sign-in **MUST** fail as an unknown name's does, `ErrLogonFailure`
  with logon outcome `logon_failure`. Both are **release-only** at resolution
  on every call, whatever evidence their connection holds: every call that
  grants state or reads or writes data **MUST** be refused. The second rule is
  what stops a session or GSS context set up before the change, within §7.2's
  bound.
- A call that only gives state back **MUST** succeed for a release-only
  principal: a close, an unlock, a lock cancel, the acknowledgement of a break,
  the return of a grant, and NFSv4.1's `FREE_STATEID`, `TEST_STATEID` and
  `RECLAIM_COMPLETE`, as
  [RFC 19 §3.1](rfc-19-authorization.md#3.1%20One%20request%2C%20in%20order)
  classes the calls that only release. Resolution answers the principal
  `ErrAccess` naming the principal it mapped to; only those calls take that
  answer, and act as that principal with no group, grant or flag, so open state
  still refuses state its principal and client do not hold. Without it, the
  client of a deleted or disabled account could never close its opens, release
  its locks or end its reclaim, and they would block every other client until
  its lease ends.
- Some calls run with the principal unresolved: the lease renewal an NFSv4.1
  `SEQUENCE` makes, and the return of a grant that covers no open, an NFSv4
  delegation, made on its holder's own session. Each grants nothing; the
  session proves the client, and another client's return is still refused.
  Without them, the client of a deleted or disabled account could never give
  the delegation back, and its client ID could never be destroyed.
- An `AUTH_SYS` caller is release-only only while its uid still names the
  account: a disabled user's does, but a deleted user's names no one from the
  mark on, so its calls act as the share's `Anonymous` (§4.3), whom open state
  refuses the user's state. That state is released at the lease's end.
- A directory account is disabled when the directory says so, or when it
  answers "no such entry" for a principal it once minted (§5.1).
- A disabled user's open handles stay open; every call through them is refused.

### 3.8 Re-authentication

Some protocols re-run sign-in on a security context that already exists — SMB
re-authenticates a session in place, keeping its trees and opens, to renew a
ticket ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)). The adapter passes the
context's current evidence in `SignInStep.Context`.

- A re-authentication happens in place and renews a proof of the context's own
  principal: a successful one replaces the context's groups and evidence, in one
  step, and keeps everything else the context holds, its open handles included.
  One that establishes another principal, or changes between a user, guest and
  anonymous, is a failed one: the adapter
  compares the principal `SignIn` answers with the context's and refuses it. Why, and its cost, is
  [RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)'s decision.
- Any failed re-authentication ends the context it targeted. The old evidence
  never outlives a failed proof, such as one after a password change.
- A context past `Expires` still admits its re-authentication and the calls that
  only release state (close, unlock, the cancel of a held request, a break
  acknowledgement, logoff), so a client can release what it holds while it renews
  ([RFC 19 §3.1](rfc-19-authorization.md#3.1%20One%20request%2C%20in%20order)).
  Every other request on it is refused with the expired-credential answer. The
  adapter refuses it, where it builds the request's `Identity`
  ([RFC 20 §4.4](rfc-20-adapters.md#4.4%20Identity)), since only the adapter
  knows which requests release state; `Resolve` does not check `Expires` (§6.1).

## 4. Identity mapping

### 4.1 Two directions, one mapping

Mapping runs in two directions, and both use the same records:

- **Wire to principal**, on every call and every name a client sends: a
  Kerberos name, a uid, a SID, an `owner@domain` string, a name in an `lsarpc`
  lookup. It reads the protocol-ID index.
- **Principal to wire**, whenever an adapter shows a stored principal: a file's
  owner and group, an ACL entry's principal, a quota entry. It reads the
  principal's record.

`*vfs.Filesystem` holds both as `Identities`, and `vfs.Service` exposes them to
adapters as `Spell` and `Find`
([RFC 17 §3.1](rfc-17-vfs.md#3.1%20Operations)), so an adapter asks and never
decides:

```go
package identity // pkg/identity

// Identities maps principals to spellings and back (§4). It acts on no share
// and is not admitted; vfs.Deps.Names holds it (§2.6).
type Identities interface {
	// Spell returns p's spelling in scheme, or ErrUnknownPrincipal.
	Spell(ctx context.Context, p metadata.Principal, scheme Scheme) (Spelling, error)
	// Find returns the principal holding s, or ErrUnknownPrincipal.
	Find(ctx context.Context, s Spelling, o FindOpts) (metadata.Principal, error)
}

// FindOpts: Mint lets a lookup the directory answers mint the directory
// principal. The filesystem sets it only for a call whose Identity is Secret
// or above (§4.4).
type FindOpts struct{ Mint bool }

type Scheme uint8 // UID, GID, SID, Krb, Dir, UserName, GroupName, OIDC, Owner, Qualified (§2.2)
func (s Scheme) Stored() bool // true for the schemes with index rows
// Spelling is one protocol's name for a principal: Num, SID or Text is set, by Scheme.
type Spelling struct{ Scheme Scheme; Num uint32; SID SID; Text string }
```

Sign-in, `Find` and resolution (§4.3) share one internal mint, so every principal
record identity writes goes through one path, under one rule: it never overwrites, and
**one sign-in, lookup or resolution mints every principal it needs in one
batch**: one transaction, which allocates what each record lacks, with one
principals-generation raise (§7.2), however many groups the batch holds. On
`ErrExist` the whole batch writes nothing and the lookups that led to it are
re-run: a principal they now find is bound, and the rest are minted in a new
batch, for as long as each re-run binds a principal the one before did not or
newly marks a record `Unnamed` (below); a record this call already marked
`Unnamed` in an earlier run is not newly marked again. Each `ErrExist` means
another call minted something this one needs, or took a name it was about to
write, so the batch shrinks or loses a name every round and the re-runs end,
inside §5.1's bound. A re-run that does neither fails the call
`ErrUnavailable`; it writes nothing and logs both `PrincipalID`s. Two nodes
minting alice find alice by name or SID on the re-run; bob claiming alice's
`uidNumber` finds no bob, and is minted with an allocated uid (rule 3), the
mint counted.

**A name never fails a mint.** A directory principal whose name another
principal of its kind holds under §4.6's comparison — a local group `finance`
beside the directory's `Finance`, or two directory groups the directory tells
apart but the simple fold does not — is minted without a name: the batch
writes no name-index row for it, so it is found by its SID and entry ID, never
by name, and the mint is counted (§9.2) and logged naming both. A directory
name §4.6 refuses is left off the same way, counted and logged naming the
principal. A later answer names it once the name is free, as §5.1's rename
does. So one clash of names
locks no group's members out. Until then it has no name spelling: the
`qualified` scheme and `lsarpc` answer its SID as unmapped, an NFSv4 owner
string is its decimal uid or gid whatever the proof (§4.5), and its SID
spells it to SMB as any principal's does.

- An adapter **MUST** encode and decode every principal through these calls,
  and **MUST NOT** derive one spelling from another — a SID from a uid, a uid
  from a RID, a name from a SID.
- A lookup error other than "not found" **MUST** reach the client as a server
  failure, never as "unknown principal": a store outage that made every owner
  `nobody` would be read by a client as data.
- An adapter's ACL translation takes its principal names from these two calls
  ([RFC 19 §5.1](rfc-19-authorization.md#5.1%20One%20translation%2C%20two%20spellings)),
  passing `ErrUnknownPrincipal` and every other error through unchanged.

### 4.2 Kerberos names

A Kerberos name maps to a principal in this order, stopping at the first that
answers:

1. the `krb` index row for the name exactly as the ticket spells it — an
   operator's explicit link, to a user or to root, or a minted machine;
2. if the realm is one of the keytab's realms and not the directory's realm
   where a PAC is required (§3.4), the local user whose name equals the name's
   user part, compared as user names are (§4.6), unless it is a directory
   principal or has no file spelling; in that realm a local user is reached
   only through step 1's `krb` row;
3. the directory, if the realm is the directory's: the entry the directory
   holds under the name's user part, by the record's name attribute and
   compared as user names are (§4.6, §5.1), and then the principal holding that
   entry's `dir` spelling — never a principal found by name alone. A ticket
   whose user part is not equal to the entry's name so compared, as `jose`
   where the directory has `josé`, maps to none, and a `krb` link for that name
   is refused, since writing it asks the directory the same question (below). A
   KDC may issue such a ticket to a client that asks for no canonical name
   (RFC 6806);
4. otherwise none: a user name is refused (§3.3), a machine name minted (§2.4).

A realm in the name **MUST** be compared as the KDC spells it, case and all,
the one exception to §4.6's ASCII folding of realms: Kerberos realms are
case-sensitive, so an `ad` directory record's realm, which Active Directory
always spells in upper case, is refused when it holds a lower-case ASCII
letter (§5.1). A
name with a service part (`nfs/build01`) never matches step 2 or 3. A ticket
with a PAC is then checked against the record §3.4 says.

**A `krb` row is linked for a SID.** Beside its principal, a `krb` row stores
the directory user SID the link was made for, so §3.4 can bind a PAC to a
record whose own SID no PAC carries. A machine's mint stores its ticket's PAC
user SID, or none when the ticket carried no PAC. An operator's link to a user
or to root stores, for a name in the directory's realm, the SID the directory
holds under the name's user part, asked of the directory (§5.1) when the link
is written and taken from a fresh answer only, never one served stale (§5.3),
as a rename's is: a directory that cannot answer refuses the write `ErrUnavailable`,
and one that holds no such entry refuses it naming the name. A link in any
other realm stores none. Moving a machine's `krb` spelling to a user (§2.4)
keeps its SID. So the link follows the directory account, not its name: the
account deleted and its name given to another, the new holder's PAC carries
another SID and is refused, never bound to the linked user; linking the new
account is a new write.

A machine's name is moved to a user only by a caller with the installation
right, an `admin`; any other is refused `409` on the name. The move marks the machine deleted in the same write and starts its user deletion,
so that write answers `202` with the operation's `Location` and its audit
outcome names the operation
([RFC 23 §4.6](rfc-23-control-plane.md#4.6%20Long-running%20operations)). A
write restating the name a user already holds keeps its link and asks the
directory nothing; linking the name to another directory account takes
removing it, then writing it again.

A written name has one `@`, a non-empty user part and realm, and no
whitespace or control character. Its realm is stored with its ASCII letters
upper-cased, and its user part as given, matched byte for byte. The
upper-casing assumes an Active Directory realm, which is always upper case. A
directory of the `rfc2307` schema may name a realm with lower-case letters,
and realms are compared case and all, so a name in such a realm does not
match its directory's realm.

### 4.3 uid and gid

- A uid maps to the user holding it in the `uid` index, a gid to the group in
  the `gid` index; uid 0 maps to root and 65534 to anonymous, and those gids to
  their groups (§2.1). With
  a directory configured, a claimed uid or gid with no row is asked of the
  directory by `uidNumber` or `gidNumber`, and an entry that answers is minted
  as a directory principal under §5.5's guards. That lookup is the
  `attributes` ID source's. Under `sssd`, §4.7's one rule maps a number
  claimed, set or shown in place of these bullets: 0 and 65534 are mapped as
  here, a number outside the span goes through the index as here, and
  the directory is never asked by number. Such lookups are
  capped per client address, and such mints per node (§7.3).
- **An `AUTH_SYS` uid with no principal behind it**, after that lookup, maps
  to anonymous at mapping time, before any squash applies (§6.1): `Mapped` is
  the anonymous principal, the caller then acts as the share's `Anonymous` as
  a `None` caller does (§6.2), and the call is counted
  (`identity_unmapped_total{scheme="uid"}`).
- **A call that names no share** — a client registration such as NFSv4's
  `EXCHANGE_ID` or `SETCLIENTID` — is mapped under the installation's
  defaults, never a share's mapping, since no share's policy applies to it
  ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)).
- **A credential gid with no principal** is no group at all: it is dropped from
  the caller's groups, and a create falls back to the principal's primary group
  ([RFC 7 §2.4](rfc-7-namespace-metadata.md#2.4%20Attributes%2C%20and%20who%20writes%20them)).
- **A uid or gid a client sets** — a `chown`'s `sattr3` or a decimal owner
  string — that no record holds, with no directory configured, names the bare
  number: a principal of the number alone, which writes no record and is
  shown as that number, and which no caller acts as and no ACL entry a client
  sets may name. A record that later takes the number is another principal,
  as one taking a deleted principal's uid is. With a directory it is
  `ErrUnknownPrincipal`, since the directory may hold the number for a user
  not yet minted. 4294967295, `(uid_t)-1`, which `chown(2)` reads as "leave
  unchanged", is never an owner or a group: it is `ErrInvalid`.
- **A principal shown over NFS** is its uid or gid. A principal with no spelling
  in that scheme — a well-known principal other than root and anonymous as a
  file's owner, a deleted principal — is shown as the anonymous uid or gid,
  65534.
- **A directory principal's uid and gid** are the ones its ID source gives,
  else allocated (§4.7); written once, with the principal, and never
  recomputed, so a later change of the directory's attribute or of the ID
  source changes no existing principal until the operator's `remap-ids`.

> decision: an unmapped `AUTH_SYS` uid acts as anonymous rather than as a
> principal minted for that number. Any client may send any of 2^32 uids, so
> minting on sight would let one host fill the store with principals, and each
> would own files no operator can name. The cost: a client user with no record
> creates files owned by anonymous. Add a share option that mints numeric
> principals, with a cap, when a deployment shows NFS users the store cannot
> hold records for.

> ponytail: two ID sources, one per installation. Add a per-domain source when a
> deployment serves clients of one domain that read `uidNumber` and of another
> that map by algorithm.

### 4.4 SIDs

- **Every user with a file spelling, and every group, has a SID**, written with
  its record. A local principal's SID is the installation's domain SID followed
  by a RID drawn from the RID counter (§2.3). A directory principal's SID is the
  directory's when its entry has one; an entry with none — an RFC 2307
  directory with no Windows attributes — is given a local SID when it is minted,
  and keeps it whatever the directory later says (ID4).
- **The installation's domain SID** is `S-1-5-21-a-b-c`, where `a`, `b` and `c`
  are the first twelve bytes of the installation ID
  ([RFC 16 §2.3](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities))
  read as three little-endian 32-bit numbers. It is derived, never stored, and
  never changes. A principal carried into another installation by an export
  keeps the SID it has
  ([RFC 26 §3.2](rfc-26-catalog-backups.md#3.2%20Import%20is%20staged%20and%20published%20atomically)).
- **A RID is never derived from a uid.** A uid can change (§2.3); a SID cannot.
- **Well-known SIDs** map to the well-known principals of §2.1, as
  [RFC 22 §16.3](rfc-22-smb.md#16.3%20Namespace) spells them.
- **A SID with no principal behind it** — a user of a domain the installation
  does not know — is `ErrUnknownPrincipal` from `Find`; what a set naming one
  does is [RFC 19 §2.8](rfc-19-authorization.md#2.8%20What%20a%20stored%20ACL%20may%20hold)'s.
  A SID of the directory's domain (§5.1) is asked of the directory, and minted,
  only when `FindOpts.Mint` is set; otherwise `Find` asks nothing, answers
  `ErrUnknownPrincipal` and writes nothing.
- **A principal shown over SMB with no SID** — a deleted one, or a bare number
  (§4.3) — is shown as the null SID `S-1-0-0`.

> decision: a lookup by an unauthenticated caller never mints. `lsarpc` runs on
> `IPC$`, which an anonymous session reaches, so minting there would let a
> caller that proved nothing write one record per directory account. Overturned
> if an anonymous client is shown to need a stable principal for a SID it only
> reads.

> decision: a proven caller's lookup mints before the call that needs it is
> authorised. An adapter turns a security descriptor's SIDs into principals
> first, so a set the caller has no right to make can leave their records behind.
> An ACL may name a user who never signed in, so the lookup has to mint, and
> asking for the right first would protect nothing: `lsarpc` mints for any
> proven caller, with no file involved. A record grants nothing by itself, and
> the directory's accounts bound how many there can be. Overturned if a record
> comes to grant something, or if `lsarpc` stops minting.

> decision: a deleted principal is shown as the null SID, not as the SID it had,
> because deleting a user drops its index rows
> ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)) and
> its SID with them. The cost is that two deleted owners look alike in the
> security tab. Keep deleted principals' SIDs as tombstone rows when an operator
> needs to tell them apart.

### 4.5 NFSv4 owner strings

NFSv4 names owners and groups as strings; this section is the `owner` scheme,
and RFC 21 carries it on the wire.

- **Spelling.** On a call with proof kind `Secret` or above, a principal with a
  name is `name@domain`, where `domain` is `identity.nfs4_domain` (default: the
  keytab's first realm in lower case, or `localdomain` with none). With
  `Claimed` or `None` it is the decimal uid or gid, as RFC 8881 §5.9 allows. A
  principal minted without a name (§4.1) is its decimal uid or gid on any
  proof. A principal with no spelling is `nobody@domain`, or `65534`.
- **Finding.** A string `name@domain` whose domain equals `identity.nfs4_domain`,
  compared case-insensitively, maps by name (§4.6). A decimal string maps by uid
  or gid, whatever the proof. Any other string, including a name in another
  domain, is `ErrUnknownPrincipal`, which RFC 21 answers `NFS4ERR_BADOWNER`.

> decision: numeric owner strings on `AUTH_SYS`. A client using `AUTH_SYS`
> already names users by number, and its idmapper may know none of the server's
> names; numbers keep `ls -l` showing what the client sent. Names on Kerberos,
> where the client and server share a realm and its names. Revisit if a client
> is shown to need names on `AUTH_SYS`.

### 4.6 Names

- User and group names are compared case-insensitively, under simple Unicode
  case folding, and **MUST** be unique under that comparison within their kind.
- Realms, NetBIOS names and service names are ASCII, and are compared with
  ASCII letters folded only, wherever they are compared but in a Kerberos
  name's mapping (§4.2): NTLM domain routing and
  a UPN's realm suffix (§3.5), a ticket's service name (§3.3), and
  `identity.netbios_name` against the directory's NetBIOS domain. A simple case
  fold would match the Kelvin sign U+212A to `k`.
- A local user or group name **MUST NOT** hold `@` or `\`; a creation or rename
  naming one is refused `ErrInvalid`, so an NTLM user name with `@` always names
  a directory user (§3.5), and no local name is ambiguous with the
  `<NetBIOS name>\<name>` spelling below, whose domain `APISignIn.Lookup` strips
  (§8.1): a local `CORP\alice` would be one string naming two principals.
- A local user or group name **MUST** be valid UTF-8 of at most 255 bytes,
  hold no control character, and neither begin nor end with white space; the
  store refuses a creation or rename naming another `ErrInvalid`, so every path
  that creates a principal holds it.
- A user and a group may share a name
  ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)); a
  name lookup always says which kind it wants.
- The `qualified` scheme spells a local principal as `<NetBIOS name>\<name>` and
  a directory one as `<directory domain>\<name>`, as `lsarpc` lookups answer
  ([RFC 22 §5.2](rfc-22-smb.md#5.2%20IPC%24%20and%20the%20RPC%20services)).

> ponytail: a name is stored as given, folded for comparison by case only. No
> Unicode normalisation is applied, so two names identical after normalisation
> are two names. Compare after NFC normalisation at a creation or rename once two
> names that look alike are reported.

### 4.7 ID sources and algorithmic ID mapping

An `AUTH_SYS` client learns a directory user's uid in one of two ways: it
reads the entry's `uidNumber`, or it derives the uid from the user's SID by a
formula and ignores `uidNumber`. The installation agrees with one kind of
client or the other, never both, so where a directory principal's uid and gid
come from is one **ID source** per installation, `identity.id_source`'s
`source`, and the two **MUST NOT** be mixed:

| ID source | A directory principal's uid and gid | The clients it matches |
| --- | --- | --- |
| `attributes` (default) | the entry's `uidNumber` and `gidNumber`; one with none, or one §2.3 rule 3 refuses, is allocated from `identity.id_range` | clients reading the entry's attributes (SSSD with `ldap_id_mapping = False`, `nslcd`, most NAS appliances) |
| `sssd` | the numbers SSSD's algorithmic mapping derives from the SID, by the formula below; the entry's `uidNumber` and `gidNumber` are never read; one the formula does not give, or rule 3 refuses, is allocated from `identity.id_range` | SSSD with `ldap_id_mapping = True`, its default for an Active Directory domain |

Over NFSv4 with Kerberos and over SMB, owners travel as names and SIDs (§2.3
rule 4), so a share served only that way works under either source. Whatever
the source, a directory principal's number is written once, with the
principal, and never recomputed (§4.3), until `remap-ids` (below).

> decision: one ID source, exclusive, rather than the entry's numbers first and
> the formula for an entry with none. SSSD with `ldap_id_mapping = True`
> ignores `uidNumber`, so a mixed rule shows every entry that holds one under
> a uid those clients never use, and a client reading `uidNumber` never sees
> the derived numbers either: a mix agrees fully with no client. `attributes`
> is the default because it is today's behaviour and the one a site already
> running such clients or appliances expects. Overturned by a deployment whose
> clients differ per domain (§4.3's ponytail).

**The default `identity.id_range`**, 2 000 200 000 to 2 147 483 647, lies above
SSSD's default span (200 000 to 2 000 199 999), so an ID the installation
allocates from it is never in a slice a default SSSD client maps, and below
2^31, so a tool reading a uid as a signed 32-bit number reads it right. A
number already stored inside the span — an ID allocated under an earlier
default or an operator's range, a uid an operator set, a `uidNumber` minted
under `attributes`, a key that later falls in collision — can equal the uid a
client maps to another user. Under `sssd`, such a number is never resolved
from a claim (below), and the `remap-ids` dry run lists it.

**Settings.** `identity.id_source` is one record. Under `sssd`, each range
field and `helpers` takes the SSSD option it is named for and **MUST** be given the clients'
value, since a client whose range differs maps every user elsewhere. Under
`attributes` the other fields are kept but read by nothing:

| Field | SSSD option | Default | Meaning |
| --- | --- | --- | --- |
| `source` | `ldap_id_mapping`: `False` is `attributes`, `True` is `sssd` | `attributes` | the ID source |
| `range_min` | `ldap_idmap_range_min` | 200 000 | the first ID the formula may give, included |
| `range_max` | `ldap_idmap_range_max` | 2 000 200 000 | the first ID past the span, excluded |
| `range_size` | `ldap_idmap_range_size` | 200 000 | the IDs in one slice |
| `helpers` | `ldap_idmap_helper_table_size` | 10 | the secondary slices of each domain the formula maps, k = 1 to `helpers` |
| `domains` | the domains the clients register: the one they join and its trusts | empty: the directory's domain alone | the set of every domain the clients map, by domain SID, at most 64; its order means nothing |
| `default_domain` | `ldap_idmap_default_domain_sid` | none | the domain SID whose primary slice every client puts on slice 0 |
| `slices` | none: where clients moved a key | none | pins, at most 64: a slice key mapped to the slice number the clients moved it to |

A client maps every RID of a domain it registered, not only those of its
first `helpers` + 1 slices. SSSD places the secondary slices k = 1 to
`helpers` when it registers the domain, and gives a RID past them a slice of
its own the first time it meets that RID, its key D-k·`range_size` hashed and
probed like any other (`sss_idmap.c`, `get_range`); with `helpers` 0 it maps
no RID past the primary slice. The installation gives such a RID no formula
ID (the decision below) and cannot see which of them a client met, so a slice
a client gave one may be a slice the installation maps to a known key. This
is a limitation, beside a domain not listed: the formula is exact only for
domains whose RIDs all lie below (`helpers` + 1) · `range_size`, 2 200 000 at
the defaults, the listed domains' as much as the directory's. The installation
sees only the RIDs of the directory's domain that it stores: it flags one past
the table as soon as it mints it, and fails closed on the slice it hits
(Collisions, below). A listed domain's RIDs, and a claimed number, never show
it a RID, so the operator raises `helpers` ahead of time, here and on every
client, to cover the highest RID of every listed domain.

A write is refused `ErrInvalid`, naming the field, when:

- `source` is neither `attributes` nor `sssd`;
- `range_size` is 0, `range_max` is at or below `range_min`,
  `range_max - range_min` is below `range_size`, or `range_max` is above
  2 147 483 647, the largest value SSSD reads its range options into, a
  signed 32-bit integer, so no slice reaches 2^31 or `(uid_t)-1`;
- `helpers` is above 21 474, ⌊(2^32 − 1) / 200 000⌋, enough secondary
  slices at SSSD's default `range_size` to cover every 32-bit RID, or `helpers` · `range_size` is
  above 4 294 967 295, so every key's first RID is a RID and a known domain
  counts at most 21 475 keys. The cap is fixed whatever `range_size` is: a
  client with a smaller `range_size` and more than 21 474 helper slices is a
  configuration the installation cannot match, a limitation;
- a domain is not a domain SID (below), is listed twice, or `domains` lists
  more than 64;
- `default_domain` is not a domain SID, or is not listed in a `domains` that
  is not empty;
- `slices` holds more than 64 pins; a pin's key is not the canonical slice key (below) of a listed domain, or,
  with `domains` empty, of any domain; a secondary key's first RID is not k ·
  `range_size` for k from 1 to `helpers`; its number is not below the slice count N;
  two pins name one slice, `default_domain`'s slice 0 included; it pins
  `default_domain`'s primary key; or its slice lies inside a cluster (below) of the
  other known keys, a slice one of them holds included. A pin outside every
  cluster is a slice no other known key hashes to and no client's probe over
  the known keys reaches; a domain the operator did not list is not covered.
  `default_domain` is never refused for a cluster covering slice 0: every
  client registers it first, so its primary holds slice 0 and a key that
  hashes there moves on, which the collisions (below) judge.
  A write judges only the conflicts it can from the keys it knows: with
  `domains` empty and the directory's domain SID unread, it knows no key of
  that domain, and a conflict with one is judged at the apply (below);
- with `source` `sssd`, `identity.id_range` overlaps `[range_min, range_max)`, so
  an allocated ID never lands in a slice, or the installation has no directory
  record, or its schema is `rfc2307`, whose directory has no domain SID to map.
  Each is checked on a
  write of either key, the other read tracked in the write's transaction
  ([RFC 13 §6](rfc-13-configuration.md#6.%20Validation)), so a write of
  `sssd` over an `identity.id_range` already overlapping is refused too. A
  delete of the directory record under `sssd` is refused as well, but
  `ErrRequired` naming `identity.directory.address`, by the record's own rule
  that its address is required, which refuses that delete under any source;
- with `source` `sssd`, an operator's create or edit moves a local
  principal's uid or gid into `[range_min, range_max)`, or a directory
  principal's to a number that is neither its formula ID under the current
  settings nor inside `identity.id_range`: refused at that write, since a
  client may map the number to another user, and no client maps it to this
  one. An edit that keeps a number the principal already holds is accepted,
  and the `remap-ids` dry run lists that principal (below).

`identity.id_source` and `identity.id_range` are each written whole, never a
field at a time, and every write of either runs every check above.

A change, of the source included, applies to the next mint and the next
number claimed, set or shown, moves no ID already written, and makes a new identity
`State` (§2.6, §7.2).

**The formula.** N = ⌊(`range_max` − `range_min`) / `range_size`⌋ is the slice
count; IDs past the last whole slice are never given. A SID's domain part D is
its string form without its last sub-authority, and R, that last
sub-authority, is its RID. Both are in canonical form: `S-`, then each
number in decimal with no leading zero, joined by `-`. A **domain SID** is
one SSSD maps: `S-1-5-21-` followed by exactly three sub-authorities, each at
most 4 294 967 295. A principal whose SID is not a domain SID of that form
followed by one RID — a builtin `S-1-5-32-…` SID, a well-known one, one of
any authority but 5 — gets no formula ID, as SSSD maps none, and under `sssd`
is allocated. A directory whose own domain SID is not of that form gives no
formula ID to any principal, and `id_source_collision` says so; its read
clears the `IDMap` record, as any change of the domain SID does, and once
cleared is not tried again. For the SID
D-R:

1. k = ⌊R / `range_size`⌋, and first = k · `range_size`.
2. The slice key K is D when k is 0, the domain's primary slice, and D, `-`
   and first in decimal when k is 1 to `helpers`, a secondary slice. A RID
   with k above `helpers` has no key and gets no formula ID.
3. The slice s is 0 when K is `default_domain`, K's pin when `slices` names
   K; otherwise it is the 32-bit
   MurmurHash3 (x86 variant) of K's ASCII bytes, with no terminator and the
   seed `0xdeadbeef`, modulo N.
4. The ID is `range_min` + s · `range_size` + (R − first).

A user's uid and a group's gid are each the formula's ID of the principal's
own SID. A domain gives each RID to one object, so no user and group of one
domain share an ID. A user's primary group, in Active Directory the group its
`primaryGroupID` names (Domain Users, RID 513, for most), is a group principal
like any other, so the user's gid is that group's formula ID, as SSSD shows it
with `auto_private_groups = false`, its default for the domain a client joins.
Only SIDs of the directory's domain (§5.1) are mapped; a local or well-known
principal gets nothing from either source.

**Collisions.** SSSD resolves two keys that hash to one slice by the order it
meets them (`sssd-ldap(5)`, ID MAPPING), which the installation cannot see, so
it never resolves one. The known keys are every key, primary and k = 1 to
`helpers`, of the directory's domain, of every listed domain and of every pinned
domain, whatever order the domains are listed in; with `domains` empty, the
directory's domain and the pinned domains. A pinned domain is `default_domain`
or the domain of any pin key, and counts with all `helpers` + 1 of its keys, its domain SID at k = 0 and
D-k·`range_size` for k = 1 to `helpers`, both when the clusters are built for this
check and when a pin is judged (above). This fails closed: a client that maps
a pinned domain maps every key of it, not only the pinned one. The known keys
also hold each past-table key of the directory's domain a stored principal's
RID falls in (below): a client that met that RID gave its key a slice the
first time, hashed and probed like any other, and may have taken a helper
slice another domain had placed but not yet used, so the slice it hits fails
closed. Each key sits at slice 0 when it is `default_domain`, at its pin, or
else at its hashed slice. SSSD moves a displaced key
to the next slice, wrapping from N − 1 to 0, until it finds one free
(`sss_idmap_calculate_range`), so the keys spread as linear probing spreads
them, over **clusters**:

- when the known keys number N or more, every slice is covered: the whole
  ring is one cluster, with no first slice;
- otherwise some slice holds no key and no probe passes it. The scan starts
  just after such a slice and goes up one slice at a time, wrapping from
  N − 1 to 0, once round the ring. A cluster starts at the first slice holding
  a known key that no cluster yet covers, its first slice, and extends one
  slice at a time while the known keys sitting in the slices it covers so far
  outnumber those slices; it ends at the first slice where they no longer do.
  So each slice belongs to at most one cluster, wherever the scan started,
  and a cluster can run past N − 1 to slice 0 and beyond.

That defines the clusters; they are computed over the occupied slices alone,
sorted, never by walking the N slices, so a write's check and an apply cost
the known keys, at most `helpers` + 1 per known domain, of which there are at
most 66 (the 64 listed and the directory's, or with `domains` empty the
directory's, `default_domain` and one per pin), plus the stored past-table
keys, whatever N is. The model over-approximates SSSD: SSSD
probes only past slices already in use, and reserves a helper slice only the
first time a RID uses it (`sss_idmap.c`), while the clusters count every
known key as placed. A cluster is never smaller than the slices SSSD's probe
can reach from it, so the rule refuses more than SSSD moves, never less, and
is sound.

Any order of registering the keys of a cluster that holds a shared slice can
leave any of its keys on any of its slices, so a key of the directory's domain
that is not pinned is in collision when its slice lies in a cluster holding a
slice two or more known keys share, s + 2 and beyond included when three keys
hash to s. The one exception is a primary key that shares its slice only with
its own secondary keys, when no pinned key, nor `default_domain`'s primary,
sits on that slice, exactly one
cluster covers it, that cluster is not the whole ring, and the slice is that
cluster's first: every
client registers a domain's primary slice first, and no key reaches that
slice from before it. Otherwise the primary is in collision like any other
key, a primary on slice 0 that a cluster from slice N − 1 has run onto
included.

A pin clears the collision of its own key only. Every pin in `slices`, one
to slice 0 included, records where clients moved the key, which holds only
for clients that met the keys in that order. So each key of the directory's
domain that is not pinned, and is not `default_domain`'s primary, is judged
twice, once with every pin at its slice and once with those pins set aside,
their keys at their hashed slices, and is in collision when either judgement
puts it there. `default_domain`'s primary is SSSD's
`ldap_idmap_default_domain_sid`, which every client applies before it
registers any other domain: it sits at slice 0 in both judgements, is never
set aside and is never in collision. SSSD applies it only to a client whose
idmap cache is empty, so a client that cached its mappings before
`default_domain` was set keeps that domain on its hashed slice, and the rule
fails open for it: an operator who sets or changes `default_domain` clears
every client's SSSD cache.

When `domains` is not empty and does not list the directory's domain, every
key of it is in collision. A key in collision gives no ID: its principals get
allocated IDs, counted remapped, and each node raises `id_source_collision`
(§9.2), giving the count of keys in collision and naming the first 16 by key
order, each with its formula slice, the first 4 shared slices of its cluster
and the first 4 domains whose keys hash to each, counting the rest, until a
pin or a change of the settings
clears it. Each node also raises it while a stored principal of the
directory's domain has a RID past the table, k above `helpers`, naming the
highest such RID: a client that met it holds a slice the installation can
judge only as a known key. The past-table keys and that RID are not found by
a scan: each mint of such a RID records its k, and the highest RID minted,
in the installation's `IDMap` record
([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)),
in the mint's transaction, and the apply reads that record. A delete of the
principal lowers neither, since a client that met the RID keeps its slice; a
raised `helpers` that covers a k stops counting it past the table, and a
change of the directory's domain SID clears the record.

The formula **MUST** give, for every SID of the directory's domain whose key
is in no collision, the ID SSSD gives on a client with the same range settings
whose other registered domains hold no slice a key of the directory's domain
hashes to, and which met no RID past the table of any domain it maps. A client whose
other domains are not all listed may have moved the directory's domain
elsewhere; the operator checks one known user's uid on every client against
the installation's uid for that user, and pins (below) when they differ.

> decision: a collision, or a key past `helpers` secondary slices, is refused
> and allocated, not resolved by SSSD's next-free-slice probe or computed on
> demand. Both answers depend on the order a client met domains and SIDs,
> which the installation cannot see, so following them agrees with some
> clients and maps the others' users onto uids those clients give to someone
> else, which over `AUTH_SYS` grants one user another's files with nothing to
> show it. An allocated ID lies outside every default slice; the cost is a
> principal whose uid differs from the clients' until a pin. A RID past the
> table that the installation stored is counted as a known key, so the slice
> it hits fails closed; one it never stored, a listed domain's or one only a
> client met, it cannot judge at all, since it never learns which RIDs the
> client met: that is flagged where it can be and otherwise left to the
> operator, and raising `helpers` on both sides brings those RIDs into the
> known keys. Overturned if collisions prove common where all clients meet
> one domain alone.

**Pins.** `default_domain` is SSSD's `ldap_idmap_default_domain_sid`, its
primary on slice 0. `slices` maps a slice key to the slice number the clients
gave it: a key a client moved is pinned to the slice it moved to. A pin
reserves its slice, and so does `default_domain`.
The operator reads that slice from a number whose RID is below `range_size`,
the gid of Domain Users (RID 513) for one, as
⌊(gid − `range_min`) / `range_size`⌋, never from a user with a larger RID,
whose number lies in a secondary slice. A pin of a moved key is right only
where every client moved it there, so the operator reads the slice on every
client: one that met the keys in another order holds them elsewhere. It
stays right only while those clients keep it there: a client enrolled later,
or whose SSSD cache was cleared, meets the keys afresh and may place the key
elsewhere.

**Under `sssd`, a principal's number at its mint** is the formula's ID when
the SID is of the directory's domain, its key is in no collision and §2.3
rule 3 takes it: not 0, 65534 or 4294967295, nor one another principal holds.
Otherwise it is allocated from `identity.id_range`, and a formula ID rule 3
refused, a key in collision and a key past k = `helpers` are each counted
remapped (`identity_mints_remapped_total`).

**Under `sssd`, a uid or gid names a principal by one rule**, whether a
client claims it (§4.3's credential), sets it (a `chown`'s `sattr3`, a
decimal owner string, an ACL entry naming a number) or the installation shows
it. It is never asked of the directory by `uidNumber` or `gidNumber`, and 0
and 65534 map as §4.3 says whatever the span:

- a number inside `[range_min, range_max)` names only the principal, a user
  for a uid and a group for a gid, whose own SID's formula ID it is under the
  current settings and who holds it. Its slice must be one of the directory's
  keys, primary or k = 1 to `helpers`, in no collision; R is that key's first
  RID plus the number's offset in the slice, and the SID D-R is looked up by
  the `sid` index. A claimed number with no record is then asked of the
  directory under §4.3's caps and minted only when the formula gives it that
  number; a set one never mints, as under `attributes`. Any other number
  inside the span names no one: a number past the last whole slice, a number
  in a slice no key of the directory's holds, a record that holds the number
  but whose SID does not map to it, and one whose SID maps to it but which
  holds another number until `remap-ids` rewrites it;
- a number outside it maps through the `uid` or `gid` index as under
  `attributes`, a local principal's included, but names a directory principal
  only when it lies inside the current `identity.id_range`, whoever set it:
  the stored number names the principal, and a write of `identity.id_range`
  that would leave a directory principal's number outside the new range is
  refused (§2.6), so a range change orphans no one. A directory principal
  holding any other number outside the
  span, a `uidNumber` kept from `attributes` for one, names no one by it
  until `remap-ids` moves it, since a client that maps its SID sends the
  formula ID instead, and a client's own local user may hold that number.

A number that names no one is unmapped when claimed, so the caller acts as
anonymous (§4.3); `ErrUnknownPrincipal` when set; and a principal whose
stored number names no one is shown as 65534, as §4.3 shows a principal with
no spelling, never as the number, which a client may map to another user.

**Under `sssd`, the apply reads the directory's domain SID at once** (§5.1),
not at the first lookup, and judges then each pin conflict and each collision
that involves the directory's domain, raising `id_source_collision` for it.
The read runs off the lock `Apply` holds, under §5.1's 5-second timeout, so a
dead domain controller holds no other apply; the apply serves meanwhile from
the SID last read. That SID is kept in the installation's `IDMap` record
([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)),
written by the first read that returns it and replaced only by a read that
returns another, which a re-join to another domain brings; a read that fails
leaves it, and is tried again after 2 seconds, the wait doubling after each
later failure up to 5 minutes, until a read stores the SID, the directory
client is replaced, or the source is no longer `sssd`; an apply made during a wait ends it, so the read runs at
once. So a restart, or a directory-record edit, while the directory is
down keeps mapping with the stored SID until a read succeeds. Until the
installation has read the SID once, it knows no key of the directory's
domain: every number inside the span names no one, never guessed, and the
condition is raised, saying the domain SID is not known yet. A number
outside the span needs no SID and is unaffected.

**Changing the source, or its settings,** moves no ID already written. The
`remap-ids` operation
([RFC 23 §3.5](rfc-23-control-plane.md#3.5%20Users%2C%20groups%2C%20grants%20and%20netgroups))
rewrites each directory principal's uid or gid, the unnamed ones included, to
the number the current source gives it, the entry's `uidNumber` or `gidNumber`
under `attributes` and the formula's ID under `sssd`, where it gives one, §2.3
rule 3 takes it, and it differs from the stored number. Its dry run returns
the `identity.id_source` ETag it read, and a run takes that ETag in
`If-Match`, is refused `428` without it, and is refused `412` when the
setting has changed since, so the run applies the settings the dry run
showed. It allocates nothing. A
number another principal holds is left and reported, and two principals each
needing the other's number are reported as a swap the operator makes by hand,
through a third number. Its dry run also lists, under `sssd`, every principal
whose stored number names no one by the rule above: a local or directory
principal's inside `[range_min, range_max)` that is not its formula ID, or is
its formula ID under a key now in collision, and a directory principal's
outside it and outside `identity.id_range`. Each
rewrite raises the principals generation, so every node's caller cache
empties once per rewrite while it runs (§7.2). A rewritten
principal keeps its files, which name principals; an `AUTH_SYS` client that
still sends the old uid acts as whoever holds it, or as anonymous, as after
any change of a spelling (§2.3).

After a change back to `attributes`, every number is mapped through the
`uid` and `gid` index again, so a formula ID a principal still holds names it
until `remap-ids` rewrites it to its entry's `uidNumber`. In that window a
client that reads `uidNumber` may give the same number to another user, and
the operator runs `remap-ids` once the clients have switched.

> decision: the stored ID is kept and rewritten on the operator's command, not
> at the setting's write or at the next sign-in. A uid change shows at once to
> every `AUTH_SYS` client: files show another owner, and a client still sending
> the old uid loses its access. The operator chooses the moment, after the
> clients' settings match, and can see the dry run first. Recomputing at each
> mint or sign-in would break the written-once rule of §4.3 and move a uid
> under an open session. Overturned if operators ask for the rewrite to follow
> every change of the settings.

> ponytail: a remap raises the principals generation once per rewrite, so for
> its whole run every node misses its caller cache on each new generation, the
> runner's node too, which applies a new `State` on every rewrite. Under
> `attributes` its fresh read of each entry is not stored in the shared
> directory cache, so the walk does not evict the entries sign-ins use. Raise
> the generation once per batch of rewrites when a remap of 10^5 principals
> shows that miss rate in admission's cost.

> ponytail: one formula. Winbind's `idmap_rid` (a range base plus the RID) and
> `idmap_autorid` (slices handed out in the order domains are met, as SSSD's
> `ldap_idmap_autorid_compat` also does) are other sources; add one when a
> deployment's clients use it. An order-dependent source can be matched today
> only through pins.

**Vectors.** "Formula" is the ID the formula gives with no collision, which
SSSD gives on a client that met no other domain; the three marked SSSD are
values SSSD's own tests assert. "Installation" is what a mint under `sssd`
writes. Settings are SSSD's defaults unless the row names others; `domains`
is empty unless the row names it. The hash is MurmurHash3 x86 32-bit of the
slice key with seed `0xdeadbeef`.

| Domain SID D, settings | RID R | Slice key K | Hash | Slice | Formula | Installation |
| --- | --- | --- | --- | --- | --- | --- |
| `S-1-5-21-123-456-789` | 0 | D | `0x56d96abc` | 9212 (SSSD) | 1842600000 | 1842600000 |
| `S-1-5-21-123-456-789` | 513 | D | `0x56d96abc` | 9212 | 1842600513 | 1842600513 |
| `S-1-5-21-123-456-789` | 1107 | D | `0x56d96abc` | 9212 | 1842601107 | 1842601107 |
| `S-1-5-21-123-456-789` | 2000005 | `D-2000000`, k = 10 | `0x76b7f57b` | 7419 | 1484000005 | 1484000005, mapped back |
| `S-1-5-21-123-456-789` | 2200000 | k = 11 | `0xd8df2f97` | 5367 | 1073600000 | allocated |
| `S-1-5-21-2153326666-2176343378-3404031434` | 1107 | D | `0x058ca6ed` | 3853 | 770801107 | 770801107 |
| `S-1-5-21-2153326666-2176343378-3404031434` | 199999 | D | `0x058ca6ed` | 3853 | 770999999 | 770999999 |
| `S-1-5-21-2153326666-2176343378-3404031434` | 200000 | `D-200000` | `0x60b80489` | 2521 | 504400000 | 504400000 |
| `S-1-5-21-2153326666-2176343378-3404031434` | 450123 | `D-400000` | `0x4f724fe4` | 1620 | 324250123 | 324250123 |
| `S-1-5-21-1-2-3` | 210000 | `D-200000` | `0x1dbbe912` | 4162 | 832610000 (SSSD) | 832610000 |
| `S-1-5-21-1-2-3` | 4000000 | k = 20 | `0x9c948f7e` | 1758 | 351800000 (SSSD) | allocated |
| `S-1-5-21-123-456-789`; `range_min` 100000, `range_max` 1000100000, `range_size` 500000 | 1107 | D | `0x56d96abc` | 1212 | 606101107 | 606101107 |
| `S-1-5-21-2153326666-2176343378-3404031434`; same settings | 700000 | `D-500000` | `0x1bbb33b8` | 1304 | 652300000 | 652300000 |
| `S-1-5-21-123-456-789`; `range_min` 0, `range_max` 1000000, `range_size` 300000: N = 3, 900000 to 999999 unused | 1107 | D | `0x56d96abc` | 0 | 1107 | allocated: its 11 keys outnumber the 3 slices, so the one cluster is every slice; a claimed 950000 is unmapped |
| `S-1-5-21-1000-2000-19434`; `range_max` 2147483647, `identity.id_range` [100000, 199999]: N = 10736, the last slice 2147200000 to 2147399999, 2147400000 to 2147483646 unused | 1107 | D | `0x50748dff` | 10735, the last | 2147201107 | 2147201107 |
| `S-1-5-21-123-456-789`; `default_domain` | 1107 | D | — | 0 | 201107 | 201107 |
| `S-1-5-21-1000-2000-23651`; `domains` {`S-1-5-21-1000-2000-9501`, `S-1-5-21-1000-2000-23651`}, `default_domain` `S-1-5-21-1000-2000-9501`, whose primary also hashes to 9999 (`0x79c1bd1f`) | 1107 | D | `0x10f2fd3f` | 9999 | 2000001107 | 2000001107 |
| `S-1-5-21-1000-2000-23651`; the same `domains`, `slices` {`S-1-5-21-1000-2000-9501`: 0} | 1107 | D | `0x10f2fd3f` | 9999, shared with `S-1-5-21-1000-2000-9501` with the pin set aside | 2000001107 | allocated |
| `S-1-5-21-1000-2000-74` | 1107 | D | `0xc1512b85` | 2245 | 449201107 | 449201107 |
| `S-1-5-21-1000-2000-81`; `domains` {`S-1-5-21-1000-2000-74`, `S-1-5-21-1000-2000-81`}, no pin | 1107 | D | `0x05cb0935` | 2245, taken by `S-1-5-21-1000-2000-74` | 449201107 | allocated |
| `S-1-5-21-1000-2000-81`; the same `domains`, pinned to 2246 | 1107 | D | — | 2246 | 449401107 | 449401107 |
| `S-1-5-21-1000-2000-540` | 801000 | `D-800000` | `0x0ecf7fff` | 9743, its own primary slice | 1948801000 | allocated |
| `S-1-5-21-3000-4000-3912`; `domains` {`S-1-5-21-1000-2000-74`, `S-1-5-21-3000-4000-3912`} | 1107 | D | `0x7110e396` | 2246 | 449401107 | 449401107 |
| `S-1-5-21-3000-4000-3912`; `domains` {`S-1-5-21-1000-2000-74`, `S-1-5-21-1000-2000-81`, `S-1-5-21-3000-4000-3912`} | 1107 | D | `0x7110e396` | 2246, in the cluster 2245 to 2247, since `S-1-5-21-1000-2000-74` and `S-1-5-21-1000-2000-81` share 2245 | 449401107 | allocated |
| `S-1-5-21-5000-6000-7784`; `domains` {`S-1-5-21-1000-2000-74`, `S-1-5-21-1000-2000-81`, `S-1-5-21-5000-6000-7784`} | 1107 | D | `0xbb00a767` | 2247, outside the cluster 2245 to 2246 | 449601107 | 449601107 |
| `S-1-5-21-5000-6000-7784`; `domains` those three and `S-1-5-21-5000-6000-6325`, whose primary also hashes to 2245 (`0x3f083425`) | 1107 | D | `0xbb00a767` | 2247 = s + 2, in the cluster 2245 to 2248 | 449601107 | allocated |
| `S-1-5-21-5000-6000-11710`; `domains` {`S-1-5-21-1000-2000-74`, `S-1-5-21-1000-2000-81`, `S-1-5-21-5000-6000-11710`} | 1107 | D | `0x29bf9868` | 2248, outside the cluster 2245 to 2246 | 449801107 | 449801107 |
| `S-1-5-21-5000-6000-11710`; `domains` those three, `S-1-5-21-5000-6000-7251` and `S-1-5-21-5000-6000-13659`, whose primaries both hash to 2246 (`0x19d53186`, `0xd1bb49b6`) | 1107 | D | `0x29bf9868` | 2248 = s + 3, in the cluster 2245 to 2249 | 449801107 | allocated |

## 5. Directory integration

### 5.1 What a directory provides

A directory is one external source of users and groups — an LDAP directory with
Windows attributes (MS-ADTS), or one with RFC 2307 attributes — named by the
installation's directory record (`identity.directory`): its schema, `ad` or
`rfc2307`, `ad` when the record names none, its address, base, bind name
(`bind_name`, the distinguished name or UPN its simple bind sends), bind
credential reference, trust roots, realm, NetBIOS domain, the attributes
that hold a user's and a group's name (default `sAMAccountName`; `uid` and `cn`
for an `rfc2307` one), `require_pac`, true unless the record sets it false
(§3.4), and optionally a domain controller address and a
DNS server, used instead of the domain's DNS service records (§3.5). There is
at most one. An `ad` record's realm is refused at validation when it is not a
DNS name, or holds a lower-case ASCII letter, since a ticket's realm is compared
exactly (§4.2), and its NetBIOS domain when it is longer than 15 bytes.

**The directory's domain SID** is the `objectSid` of its domain object, the
entry the root DSE's `defaultNamingContext` names, read by each new client
before its first answer, so a record change reads it again. Pass-through's
`LogonDomainID` check (§3.5) and §4.4's routing of a SID compare with it. A
client of an `ad` directory that cannot read it answers `ErrUnavailable`. An
`rfc2307` directory reads none: it has no domain SID and routes no SID (§4.4),
and a join is refused against it (§3.5), so it configures no pass-through.

A directory answers three questions, each by a bounded number of queries under a
5-second timeout. One sign-in's or resolution's identity work together stops
at 20 seconds, past which it fails `ErrUnavailable`: its directory queries, its
mints, and for a pass-through sign-in its wait for the secure channel and its
call to the domain controller, each counted against the same 20 seconds. So a
slow directory or domain controller holds a sign-in no longer than that. The
bound sits below the 30-second request deadline and the handshake timeout's
default ([RFC 20 §6.4](rfc-20-adapters.md#6.4%20Deadlines%20and%20limits)),
which bound the whole sign-in, so a sign-in identity alone delays fails with
this `ErrUnavailable`, not with the deadline; a handshake timeout set below 20
seconds cuts such a sign-in off at the connection instead:

| Question | Asked when |
| --- | --- |
| who holds this name, SID, entry ID, `uidNumber` or `gidNumber`? | §4.2 step 3, §4.3 and §4.4 find no record |
| what are this principal's groups, nested? | resolving a directory principal's groups (§2.5) |
| what is this group's SID and gid? | minting a group a member's lookup names |

Each user answer carries the account's enabled state and, when the entry has
one, its e-mail address (its `mail` attribute, for example). A nested-group
closure the directory cannot answer in one query is walked level by level, and
one that cannot be finished fails whole (§2.5). In Active Directory the walk
follows security groups only, from the user and its primary group, so it answers
what the user's `tokenGroups` holds.

- **A record is minted once**, from the first answer, and holds its
  `PrincipalID`, `dir` entry ID, name, SID, uid and gid from then on. Later
  answers update its name through the store's rename and its e-mail address,
  each when it changed. A record whose entry no longer answers its name gives
  the name up at once: when the new name is free the record takes it, and
  otherwise the record is left without a name, found by its SID and entry ID,
  counted and logged, as a mint is (§4.1). A new name §4.6 refuses is left off
  the same way, counted and logged naming the principal. When a directory
  principal holds the new name, the directory is asked about that holder's entry, and only a
  definite answer that it no longer answers that name — a fresh answer naming
  it otherwise, or "no such entry" — makes the holder give the name up first,
  the rename then following; so two entries that swapped names (alice and bob)
  each end under the right one, and no record keeps answering to a name its
  entry gave up. An error, a timeout or an answer served stale (§5.3) is not
  that answer: the holder keeps its name, and the renaming record is left
  without one, counted, until a later answer settles it. The renames one
  answer causes, a swap's both, are one `Minter.Rename` call, which commits
  them in one transaction with one principals-generation raise, as a mint
  batch does (§4.1), and fails whole when a name it takes is held by a
  principal it does not rename ([RFC 16 §3](rfc-16-metadata-store.md#3.%20Interfaces%2C%20by%20consumer)).
  The list holds only the records whose name changes. On `ErrExist`, when
  another call took a name between the refresh's read and its call, the
  refresh re-reads the holders and plans the list again, under §4.1's progress
  rule: a take still held is listed as `""` and counted, so the list loses a
  take every round. Of two takes whose names fold equal (§4.6), the second is
  listed as `""` and counted, so an answer naming two groups `Finance` and
  `finance` still commits. A refresh that cannot be written is logged and
  counted (§9.2), and the resolution carries on with the record as stored.
  Later answers never change its `PrincipalID`, entry
  ID, SID, uid or gid. An entry with no SID or no uid gets one allocated (§4.3,
  §4.4), so a directory without Windows or Unix attributes still yields
  principals that satisfy ID3.
- **An entry that is gone is a disabled account.** "No such entry" for a
  principal the directory once minted is read as disabled, never as "no
  change": that is how offboarding usually ends.
- **A directory principal's groups and enabled state** are not written to the
  store. They are cached (§5.2), so a change in the directory takes effect at
  the next lookup.
- **Queries are exact.** Every value placed in a query — a Kerberos user part,
  an NTLM or `lsarpc` name, an owner string's name, a SID — **MUST** be escaped
  as RFC 4515 requires, binary values as `\xx` escapes. A "who holds this"
  query answered by more than one entry fails `ErrUnavailable`, logged, and is
  never bound: the name attribute may not be unique in every directory. An
  entry answers a name only when a value of the attribute searched equals the
  name as §4.6 compares names: a directory's own matching rule may hold more
  names equal, two that differ in an accent for example, and an entry it
  matched that way alone is "no such entry", cached as one (§5.2). An entry
  answered without that attribute, as when the record names it by its OID, is
  taken as the directory matched it.
- **The connection is verified.** It **MUST** use TLS, with the server's
  certificate chain verified against the record's trust roots, or the
  system's, and its host name matched; a record that asks for plain LDAP or for
  skipping verification is refused at validation. A referral to any other host
  is not followed, so the bind credential goes nowhere else. The bind
  credential is a `Secret` ([RFC 13 §7](rfc-13-configuration.md#7.%20Secrets)).
  An empty bind credential is refused, and no unauthenticated bind is sent
  (RFC 4513 §5.1.2).

> ponytail: one directory, read directly over LDAP: no forest trusts, no global
> catalogue, no second directory; NTLM pass-through and SID lookups reach only
> its domain (§3.5). Follow trusts, and route pass-through to the trusted
> domain's controller, when a deployment has users in a second domain or forest.

### 5.2 The directory cache

![The life of a directory answer: fresh for five minutes, usable while the directory is failing until twenty minutes after it was given, then refused; a cached caller built from it expires at five minutes. A local Disabled flag takes effect within a second through the principals generation, whatever the directory cache holds](img/rfc18-directory.svg)

The identity server keeps one cache of directory answers, in memory;
**(cluster)** one per node.

- A positive answer is fresh for 5 minutes. A "no such entry" answer is fresh
  for 30 seconds, so a user created in the directory a moment ago can sign in
  soon after.
- An error or timeout **MUST NOT** be cached as "no such entry", and **MUST
  NOT** replace a positive entry.
- Concurrent lookups of one key **MUST** share one query, so a sign-in storm
  sends the directory one query per user, not one per connection.
- The key is the question: (scheme, spelling) for "who holds this", a name
  folded as §4.6 compares names, so `alice` and `ALICE` share one entry; the
  principal for "what are its groups".

> ponytail: the TTLs and the timeout are constants. Make them settings when an
> operator shows a directory that needs others.

> ponytail: **(cluster)** one directory cache per node, so N nodes ask N times.
> Share answers through the metadata store when the directory's query rate shows
> it.

### 5.3 What a stale entry may grant

Every directory answer has an age. For its first 5 minutes it is **fresh**: it
is used, and the directory is not asked again. After that the next lookup asks
the directory. If the directory answers, the entry is fresh again. If it fails
or times out:

- an entry whose last successful answer is no older than the TTL plus
  `identity.directory_stale_grace` (default 15 minutes) **MAY** be used, each use
  counted (`identity_directory_lookups_total{result="stale"}`);
- anything else **MUST** be refused: a lookup with no entry, or one older than
  that, fails with `ErrUnavailable`, and a sign-in that needed it fails.

While a node's `directory_unreachable` is raised (§9.2), which its own failed
queries raise and **(cluster)** no other node's, an entry within the grace is
used without asking the directory, a lookup with no entry within the grace
fails `ErrUnavailable` at once rather than waiting out a timeout, and one
lookup in 10 seconds asks it as a probe; the first answer clears the condition
and lookups ask again. So an outage costs one query's timeout every 10 seconds,
not one per expired entry or per cold sign-in, and no error is cached as an
answer (§5.2).

> ponytail: an outage longer than the TTL leaves every entry past it when the
> condition clears, and each one's next lookup queries the directory, one per
> user, in the sign-in that needs it. Serve in-grace entries while refreshing
> them in the background at a capped rate when a recovery's query burst is
> shown to load the directory or delay sign-ins.

**The bound, stated once.** A directory account is let in at most the TTL plus
the grace after the last answer that showed it enabled, on any proof: Kerberos
with or without a PAC, NTLM pass-through, or `AUTH_SYS`. A local `Disabled` flag,
which is the store's, takes effect within §7.2's bound regardless. A grace of
zero means "never use an answer the directory has not confirmed in the last
5 minutes".

*Example.* carol's groups were fetched at 08:40. The directory goes down at
08:50. At 08:55 her entry is due, the query fails, and the entry is 15 minutes
old, so it is used. At 09:05 it is 25 minutes old and her sign-in is refused.
dave, never looked up, is refused at 08:51.

> decision: serve stale for a bounded grace, then fail closed. Failing closed at
> once turns every directory blip into a sign-in storm of refusals for users the
> server knew a minute ago; serving stale without bound lets a fired user in for
> as long as the directory is down. The grace is the window an operator accepts.
> Set it to zero where a disabled account must stop within the TTL, and lengthen
> it where the directory is known to be remote and flaky.

### 5.4 Errors never become answers

- A store or directory error **MUST NOT** be read as "no such principal". "No
  such principal" leads to anonymous for an `AUTH_SYS` uid (§4.3) and to the
  everyone grant at a share; an outage read that way grants access.
- An error **MUST NOT** fall back to the share's everyone grant, to a guest, or
  to a cached negative answer.
- Every such refusal is counted with its cause (§9.2).

| Failure | Behaviour |
| --- | --- |
| store unreachable during sign-in | `ErrUnavailable`; the sign-in fails |
| store or directory error during resolution | the call fails `ErrUnavailable`, answered as the protocol's retryable error |
| directory down, entry within grace | served stale, counted (§5.3) |
| directory down, no fresh-enough entry | refused, counted (§5.3) |
| keytab missing or unreadable | Kerberos sign-ins fail `ErrUnavailable`; NTLM and `AUTH_SYS` unaffected, and an SMB client that offers both gets NTLM ([RFC 22 §4.1](rfc-22-smb.md#4.1%20Signing%20in)) |
| PAC that does not verify, or names another SID than the record | `ErrLogonFailure` (§3.4) |
| context past `Expires` | the expired-credential answer, release calls aside (§3.8) |
| group closure incomplete or over the cap | the resolution fails; never truncated (§2.5) |
| `Anonymous` principal deleted | calls the policy would squash are refused (§6.2) |
| issuer's key set unfetchable past its grace | `ErrUnavailable`; the API sign-in fails (§8.2) |

### 5.5 A directory without Active Directory or Kerberos

A directory is a source of names, never a proof: it says who holds a name, a uid
or a SID, and which groups they are in, and it verifies no credential. With a
plain RFC 2307 directory, no domain controller and no KDC:

| Path | Works? | Why |
| --- | --- | --- |
| NFS `AUTH_SYS` | yes, as a claim | a claimed uid maps by `uidNumber` to the directory principal (§4.3); its groups are the claimed gids, or, with `ManageGIDs` (deferred, §3.2), its closure, which includes the directory's groups (§6.3); the caller is `Claimed`, never `authenticated` |
| NFS or SMB Kerberos | only with a KDC | any KDC serving the same users will do; a ticket's name resolves through the directory by §4.2 step 3 |
| SMB NTLMv2 | no, for a user only in the directory | NTLMv2 is challenge and response, so no password reaches the server to check against the directory; a local check needs an NT hash, which no directory user has (§3.5); pass-through needs a domain controller |
| management-API sign-in | local users only | the API checks a stored password hash (§8.1); a directory user has none, and the API refuses to set one |

**So an SMB user who exists only in a directory without a domain controller
cannot sign in.** The supported path without one is the directory for
`AUTH_SYS`, and a KDC wherever a proof is needed. Giving such a user a local
password is refused: two passwords for one principal drift apart.

**A claimed uid the directory confirms mints its principal**, under three
guards:

1. **Only on the directory's word.** A record is minted only when the
   directory answers with an entry holding that `uidNumber`, under the
   `attributes` ID source; under `sssd`, only when the formula gives the
   entry's SID that number (§4.7). A uid it does not know acts as anonymous
   (§4.3) and writes nothing.
2. **At a bounded rate.** Mints a `Claimed` caller triggers are capped per node
   (§7.3), on top of the per-address cap on the lookups, so a scan of claimed
   uids mints at most what the directory holds, at the cap's pace, whichever
   hosts send it.
3. **As a copy of the directory's entry.** The record is bound to the entry's
   permanent ID, never its name, refreshed on the directory cache's TTL, and
   disabled when the directory says the entry is disabled or answers that it
   is gone, exactly as for any directory principal
   ([§5.1](#5.1%20What%20a%20directory%20provides),
   [§3.7](#3.7%20Disabled%20and%20deleted%20principals)).

> decision: a claimed uid mints the directory principal that holds it,
> although §4.4 never mints for an unauthenticated `Find`. Owners, ACL
> entries, quotas and audit all key on one internal principal ID, so an
> `AUTH_SYS` user who also signs in over Kerberos or SMB must be one record,
> not a number beside it; without the mint no directory user is ever minted
> where nothing signs in with a proof. The guards keep the claim from buying
> more than the directory already says: no record for a number it does not
> know, a mint rate no client can raise, and a record that follows the entry.
> Windows Server's NFS service and NetApp ONTAP map a claimed uid to the
> directory account the same way. Overturned if
> `identity_mints_total{kind="user"}` is shown rising at the node cap while
> no user signs in; mints then need a proof, and `AUTH_SYS` users a record
> the operator creates.

> ponytail: NT hashes are never read from the directory (an attribute such as a
> Samba-style schema's NT password). Reading one needs a privileged bind, an NT
> hash is equivalent to the password, and §3.5 lets NT hashes exist only while
> `identity.ntlm` is on. Add it when a deployment needs NTLM for directory users
> without a domain controller, with a sealed bind credential that may read only
> that attribute and the hash held only in memory.

## 6. Resolution per share

### 6.1 From Identity to caller

Resolution is admission's step 4
([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)). It runs
in `*vfs.Filesystem`, at the primary, on every call the caller cache (§7.1) does not
answer, after the share's state, `MinProof`, `MinProtection` and client rules
have admitted the call, and before
[RFC 19](rfc-19-authorization.md#3.1%20One%20request%2C%20in%20order) decides
the file. It runs five steps, and each fills part of the `Caller`:

1. **Map** — who proved this? With proof kind `Secret` or above, the principal
   sign-in bound the evidence to (§3.1), never by its name again; with
   `Claimed`, by the claimed uid (§4.3), an unmapped uid being anonymous here,
   before step 2; with `None`, anonymous. A disabled or deleted principal is
   refused, release-only (§3.7). Fills `Mapped`, which state protection compares and which
   never changes for the life of a connection. A call that names no share,
   such as `EXCHANGE_ID` or `SETCLIENTID`, runs this step alone, under the
   installation's defaults and never a share's
   ([RFC 14 §2.1](rfc-14-open-state.md#2.1%20Client)).
2. **Squash** — does this share want the caller treated as somebody else
   (§6.2)? Fills `Principal`: the mapped one, or the share's `Anonymous`. An
   unsquashed claimed caller also fills `Group`, the principal holding its
   claimed gid (§4.3); every other caller leaves it zero.
3. **Collect** — which groups is it in (§6.3)? Fills `Groups` and `DenyOnly`.
4. **Grant** — what does this share allow it (§6.4)? Fills `Access` and
   `ReadOnly`, read for the squashed principal of a claimed identity and for
   the mapped principal of a proven one (§6.2).
5. **Flags** — how far is it trusted (§6.5)? Fills `Authenticated`, `Admin`
   and `Privileged`.

![Resolution in five steps, Map, Squash, Collect, Grant and Flags, each filling its own Caller fields from Mapped through to the authenticated, admin and privileged flags. A squash replaces the principal with the share's Anonymous and empties its groups and flags, and every failure is a refusal, never a fall-back to anonymous](img/rfc18-pipeline.svg)

*Example.* bob signs in with Kerberos and opens a file on `builds`, a share with
`Squash = root`. Map: `Mapped = bob`. Squash: bob is not root, so nothing
changes. Collect: `Groups = [devs, Finance]`. Grant: the share grants `devs`
read-write, so `Access = read-write`. Flags: authenticated, not admin, not
privileged. If build01's root sends the same request over `AUTH_SYS`, Map gives
root; Squash gives anonymous; Collect gives anonymous's groups only; Grant gives
the everyone grant, if any; Flags are all false.

```go
package identity // pkg/identity

// Identity is what the adapter proved for one request, in no protocol's terms;
// pkg/vfs aliases it (RFC 17 §3.0). It names no flavour, mechanism or protocol:
// each adapter maps its own to a ProofKind and a Protection (RFC 21 §11.1,
// RFC 22 §16.1).
type Identity struct {
	Proof      ProofKind
	Protection Protection
	Claims     Claims     // what the client asserted; read only at Claimed, never as proof
	Evidence   Evidence   // what sign-in established (§3.1); zero below Secret
	Client     netip.Addr // client rules read it; the proof key leaves it out (§7.1)
}

// ProofKind is how the sender was proved, in increasing order. Secret and
// Ticket prove a principal. Prose drops the Proof and Protection prefixes.
type ProofKind uint8

const (
	ProofNone    ProofKind = iota // nothing: an anonymous or guest caller
	ProofClaimed                  // POSIX ids asserted, nothing verified
	ProofSecret                   // NTLMv2's challenge and response, and nothing else (§3.5)
	ProofTicket                   // a third party's mutual proof, such as Kerberos
)

// Protection is how the request's messages are protected, in increasing order.
type Protection uint8

const (
	ProtectionNone      Protection = iota
	ProtectionIntegrity            // every message signed
	ProtectionPrivacy              // every message sealed
)

// Claims are POSIX ids a client asserted. They name no principal until
// resolution maps them (§4.3), and they never make a caller authenticated.
type Claims struct {
	UID, GID uint32
	GIDs     []uint32
}

// Key is the proof key (§7.1): a collision-resistant digest of every field but
// Client, the evidence's included, computed on each call over an encoding that
// writes every field, the zero principal of a None identity among them.
func (id Identity) Key() ProofKey

// Resolver is admission's step 4 (RFC 17 §4.9); *vfs.Filesystem is its only caller.
// p is the share's policy, built from one ShareIndex.ShareAt or
// ShareIndex.Share read, the share with its GrantVersion and its export
// policy (RFC 16 §3's SharePolicy);
// narrowed is why admission held the call to read-only before resolution:
// ReadOnlyNotNarrowed, ReadOnlyShare or ReadOnlyClient, never ReadOnlyGrant,
// which step 4 sets itself.
type Resolver interface {
	Resolve(ctx context.Context, id Identity, p metadata.SharePolicy, narrowed ReadOnlyCause) (*Caller, error)
	// Current is the Serial of the State a Resolve starting now reads (§7.2),
	// one atomic load of that State: admission stores and serves a cached
	// Caller only while its Built equals it.
	Current() uint64
}

// Caller is what one call acts as on one share. Every field any check reads
// is here (RFC 7 §7.4).
type Caller struct {
	Principal     metadata.Principal   // after squashing: what the permission check and grants read
	Mapped        metadata.Principal   // before squashing: what state protection and a client record's creator compare (RFC 14); the permission check never reads it
	Group         metadata.Principal   // the credential's primary group, an unsquashed claimed caller's gid: what a create stamps; zero for any other caller
	Groups        []metadata.Principal // the closure, sorted
	DenyOnly      []metadata.Principal // principals the proof marked deny-only (§3.4); empty when squashed
	Access        metadata.ShareAccess // the grant's level, narrowed to read where admission narrowed it (§6.4)
	ReadOnly      ReadOnlyCause        // why Access is read
	Authenticated bool                 // §6.5
	Admin         bool                 // §6.5
	Privileged    bool                 // §6.5; a protocol may confine it to an open (RFC 19 §3.5)
	Built         uint64               // the serial of the State it was resolved under (§7.2); no check reads it
	Fresh         time.Time            // no cache serves it after this, and none stores it while zero (§7.1); no check reads it
}

// ReadOnlyCause is why a Caller's Access is read.
type ReadOnlyCause uint8

const (
	ReadOnlyNotNarrowed ReadOnlyCause = iota // Access is not read, or nothing narrowed it
	ReadOnlyGrant                            // the grant's own level is read
	ReadOnlyShare                            // the policy's ReadOnly flag
	ReadOnlyClient                           // a client rule admits the caller's address read-only
)
```

- **The read-only cause** lets a refusal say why, and which narrowed it: a
  mutation refused because the share or a client rule is read-only is
  `ErrReadOnly`, which the adapters answer as a read-only filesystem; one refused by a `read` grant is `ErrAccess`
  ([RFC 19 §3.1](rfc-19-authorization.md#3.1%20One%20request%2C%20in%20order)).
- **Proof kind and protection.** A share's policy sets a floor on each part,
  `MinProof` and `MinProtection`
  ([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)):
  Kerberos only is `MinProof` `Ticket`, and a minimum Kerberos level is
  `MinProtection`. Admission compares both; resolution reads the proof kind,
  the evidence and the claims, never the protection. Which credential carries
  which pair is [RFC 21 §11.1](rfc-21-nfs.md#11.1%20Identity)'s and
  [RFC 22 §16.1](rfc-22-smb.md#16.1%20Identity)'s.
- **Errors.** Resolution answers with RFC 17 §4.3's errors: `ErrAccess` for a
  disabled or deleted principal, release-only (§3.7), a deleted `Anonymous`, or a principal over the
  group cap; `ErrUnavailable` for an undecidable lookup or an incomplete
  closure. An expired context never reaches it, because the adapter refuses a
  request on a context past `Expires` (§3.8): resolution never reads the clock
  against `Expires`, which only bounds a cached caller (§7.1).
- A compound or path that crosses into another share is resolved again there,
  since squashing and grants are per share.

### 6.2 Squashing

A share's `Squash` is `none`, `root` or `all`
([RFC 16 §2.3](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities)).
Squashing replaces the mapped principal with the policy's `Anonymous`:

| Squash | Replaced |
| --- | --- |
| `none` | nothing |
| `root` | a caller mapped to root (§2.1): a claimed uid 0, or a name linked to root. Of any other claimed caller, only a claimed gid 0, below |
| `all` | every caller |

- `None` callers, and principals with no file spelling (§2.4), are the share's
  `Anonymous` whatever the setting.
- **Squashing replaces the whole principal.** A squashed caller **MUST** carry
  no group, SID or name of the principal it replaced: its groups are the
  `Anonymous` principal's own (§6.3), its flags all false. A squash that
  replaced the uid and kept the SIDs would leave every SID-keyed ACL entry
  matching.
- **Only a squash replaces the whole principal; a claimed uid 65534 alone does
  not.** It maps to anonymous (§2.1) and, unsquashed, keeps its claimed gids as
  any claimed uid does, as the Linux kernel NFS server passes it through.
- **A root squash reads a claimed gid 0 as gid 65534**, the primary gid and each
  supplementary one, as the Linux kernel NFS server does with its default
  `anongid`. The caller stays the
  principal its uid maps to, with its other groups, and is in anonymous's group
  in place of root's. It is that group whatever the share's `Anonymous` is.
- **Anonymous is a principal, not a number.** It defaults to the well-known
  anonymous principal (§2.1). An operator who wants the effect of
  `anonuid=1000,anongid=1000` on the callers it squashes names the user whose uid
  is 1000. A deleted
  `Anonymous` fails admission closed: calls the policy would squash are refused.
- Squashing applies to every protocol alike; `all` over SMB makes every session
  act as anonymous on that share. The default for a new share is `root`.

**The squash order follows the proof.** Whether the share grant is read for
the principal before or after the squash depends on what the proof proved:

- **A claimed identity** — proof `None` or `Claimed`, such as `AUTH_SYS` or
  `AUTH_NONE` — is squashed first, and its grant is read for the squashed
  principal: on an `all` share its access is the `Anonymous` principal's own
  grant, if any, else the everyone grant, and per-user grants decide nothing.
- **A proven identity** — proof `Secret` or `Ticket`, such as NTLMv2 or
  Kerberos — has its grant read for `Mapped`, the principal sign-in
  authenticated, with that principal's own groups (§6.3's `Secret` or `Ticket`
  row), before any squash. The squash then applies to file operations only:
  `Principal`, `Groups` and the flags are the `Anonymous` principal's, as for
  any squashed caller, while `Access` is the authenticated principal's grant,
  `none` included. On an `all` share, a per-user grant decides who may use it.

> decision: a claimed identity is squashed before its grant is read, a proven
> one after. A grant on a claimed uid has no security value: all-squash means
> "do not trust the claim", and reading grants first would let any client
> claim an administrator's uid and receive that principal's `admin` or
> `read-write` grant. A proven principal's grant names who the proof
> established, so reading it first lets an operator say which users may reach
> an anonymous drop box. This is the order the Linux kernel NFS server applies
> to `all_squash` and the order Samba applies to `valid users` before
> `force user`. The cost: a proven caller's grant and its file identity
> differ on a squashed share. Overturned if a proof kind between `Claimed`
> and `Secret` is added; it then needs its own row here.

> decision: squashing applies to SMB too, so a share's policy means one thing
> whatever the protocol. Over SMB `root` rarely matters, since only a principal
> linked to root meets it, and a share whose files must be anonymous to
> everyone — a public drop box — is `all` for both protocols. Revisit if an
> operator needs NFS squashed and SMB not on one share; that is two shares today.

### 6.3 Groups

| Proof kind | Groups |
| --- | --- |
| `Claimed` | the claimed gid and supplementary gids, each mapped (§4.3), a gid 0 read as 65534 under a root squash (§6.2); with `ManageGIDs` (deferred, §3.2), the mapped principal's closure instead, which for a directory principal includes the directory's groups |
| `Secret` or `Ticket` | the closure of the principal's store memberships (§2.5), unioned with the groups of the evidence's verified SIDs and, for a directory principal, the directory's groups |
| squashed, `None`, a principal with no file spelling | the `Anonymous` principal's closure; for the well-known anonymous, its own group (§2.1) |

- The closure is computed whole or the call fails (§2.5).
- **A squashed caller holds gid 65534**, as the Linux kernel NFS server gives it
  `anongid`: an entry naming that group, a deny above all, reaches the callers a
  share squashed to the well-known anonymous.
- **The groups of the evidence's verified SIDs** are, for each SID, the
  principal it maps to and that principal's store closure, so a deny entry
  naming a parent group of a PAC's group still matches. Each group is listed
  once.
- **Deny-only.** Each of the evidence's `DenyOnly` SIDs maps to a principal in
  `DenyOnly`, never in `Groups`, and adds none of its own groups to `Groups`.
  A group the store reaches only through a deny-only principal is itself held
  deny-only: it matches deny entries and grants nothing, so a PAC never removes
  a group the store records. A group the PAC lists enabled, or another
  membership reaches, stays in `Groups`. A lookup error
  while mapping one fails the resolution, as for a group: dropping a deny fails
  open. A deny-only SID no principal holds stays in the evidence, so the
  resolution after its principal is minted — which raises the generation
  (§7.2) — maps it; until then no stored entry can name it
  ([RFC 19 §2.8](rfc-19-authorization.md#2.8%20What%20a%20stored%20ACL%20may%20hold)).
- Claimed groups are the client's assertion, like its uid. A share that must not
  trust them sets `ManageGIDs` once RFC 21's plan adds it (§3.2), or requires Kerberos.

### 6.4 Share access from the grants

A caller's access to a share is read from the share's grants
([RFC 16 §2.3](rfc-16-metadata-store.md#2.3%20Server-wide%20and%20control-plane%20entities)),
in this order, stopping at the first that matches:

1. a grant naming the caller's own principal — whatever it says, `none`
   included, it is authoritative. A grant of `none` **MUST** be stored as a
   grant, distinct from no grant: setting `none` blocks, and only removing the
   grant, a separate operation, lets the caller fall through to its groups;
2. the widest grant naming any of the caller's groups;
3. a grant naming **authenticated users**, for an `authenticated` caller;
4. a grant naming **everyone**;
5. otherwise `none`.

- A share's "default access" for callers no other grant names is a grant to
  everyone, or to authenticated users. There is no other default.
- `Access` is the level found, narrowed to read where admission narrowed the
  call; `ReadOnly` records which narrowed it (§6.1). What each level then allows
  on a file is the share ceiling
  ([RFC 19 §3.2](rfc-19-authorization.md#3.2%20The%20share%20ceiling)).
- The grant-list version is read on every call, and is in the caller cache's
  key (RFC 16 `S‖id‖gv`, §7.1), so a changed or deleted grant reaches a client
  that still holds handles at its next call.

> decision: a principal's own grant overrides its groups', including a `none`.
> That is how an operator blocks one user of a group without leaving the group,
> and it is the only way to express it with four access levels. The cost is
> that a user granted `read` alone misses a group's `read-write`. Revisit if
> operators are shown to expect group grants to widen a user's.

> ponytail: step 2 reads one grant per group, up to 1 024 point reads on a
> cache miss. Read the share's grant list once, under its grant-list version,
> when a profile shows misses dominated by grant reads.

### 6.5 What the proof proved: authenticated, admin, privileged

This RFC decides which callers get the three flags; what each lets a caller do
is [RFC 19 §3.5](rfc-19-authorization.md#3.5%20Privilege%20and%20the%20system-security%20right)'s,
and the entries they match are §2.1's.

| Caller | `Authenticated` | `Admin`, when its grant says `admin` | `Privileged` |
| --- | --- | --- | --- |
| `None` | no | no | never |
| `Claimed` | no | no | root, unsquashed |
| `Secret` or `Ticket`, any protection | yes | yes | root, unsquashed; or an `admin` |
| a principal with no file spelling | no | no | never: it acts as `Anonymous` (§2.4) |
| any squashed caller | no | no | never |

- `Admin` **MUST** be set only from the grant, and only for a proof of `Secret`
  or above. A uid, a group name, a SID such as `S-1-5-32-544` in a PAC, or a
  management-API role **MUST NOT** set it: any client's root can assert the
  admin's uid, so a claimed identity gains nothing from an `admin` grant.
- Where a caller confines privilege to a handle opened with backup or restore
  intent, as every SMB call does by leaving `PrivilegeOnEveryCall` unset
  ([RFC 17 §3.0](rfc-17-vfs.md#3.0%20Value%20types)), that confinement is the open's
  ([RFC 19 §3.5](rfc-19-authorization.md#3.5%20Privilege%20and%20the%20system-security%20right)),
  not the identity's: the caller's flag is the same for every protocol.
- An NTLM pass-through session is authenticated exactly as a Kerberos one: the
  domain controller verified it.

## 7. Caches

### 7.1 Every key carries the whole proof

There is **one cache of resolved callers**: admission's
([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)), which
holds the whole `Caller`, the result of all five steps of §6.1, grants and
flags included. Identity keeps no cache of
callers of its own, only the directory's (§5.2). This section says what that
cache's key must hold and how it behaves.

Its key starts with the **proof key**, `Identity.Key()`: a digest of
everything the request proved and claimed — the proof kind, the protection, the
bound principal, the verified name, each SID with whether it is deny-only, the
evidence's expiry, and every claimed uid and gid, the primary gid kept apart
from the supplementary ones. The protection is in it, though resolution ignores
it, because admission compares it. Only the client's address is left out, and
the key carries it separately wherever a client rule decided (RFC 17 §4.9). The
rule this buys: two requests share an entry only if they proved exactly the same
thing.

| The key **MUST** include | Because |
| --- | --- |
| the proof key | the caller is derived from what was proved |
| the share, `ExportPolicy.Version` and the share's grant-list version | squash, `Anonymous`, the grants and, once RFC 21's plan adds it, `ManageGIDs` (§3.2) are per share |
| the identity `State` it was built under (§7.2) | a principal, membership or mapping change, a changed directory record, `identity.ntlm` and `identity.id_source` all arrive as a new `State` |
| the client address, where a client rule or netgroup decided | two hosts of one principal can be ruled differently |
| the read-only cause admission handed `Resolve` (§6.1) | it is what admission's client rules decided; admission caches resolution alone and runs its client rules on every call (RFC 17 §4.9), so the key needs neither the netgroups' nor the share list's version |

*Example.* alice over Kerberos and an `AUTH_SYS` call sending alice's uid 1500
have different keys: the proof kind differs, and only one has a name. They never
share an entry, so the second call cannot inherit alice's `Finance` group.

- Adding a field to `Identity` or `Evidence` is an edit to `Key()`, and adding
  one to `Caller` an edit to the key. A field that is not identity — an e-mail
  address — is in no key. A key that cannot be shown to include the whole value
  **MUST** be replaced by one that does
  ([RFC 7 §7.5](rfc-7-namespace-metadata.md#7.5%20A%20cached%20decision%20is%20keyed%20by%20everything%20it%20read)).
  A digest **MAY** stand in for a key only if it is a collision-resistant hash
  of the whole key.
- **Concurrent misses of one key share one resolution**, so a storm of calls
  from one client resolves once.
- **No entry outlives its freshness.** A caller of a directory principal, or one
  that used a directory answer, is served at most 5 minutes — the directory
  TTL — after it was built (`Caller.Fresh`); a caller from evidence with an
  `Expires` no later than that. Past it, the entry is rebuilt through the
  directory cache, which answers fresh, stale within the grace, or refuses
  (§5.3).
- **A caller with a zero `Fresh` is not stored.** A local principal's evidence
  has no `Expires` (§3.1) and used no directory answer, so its only clock would
  be the `State`; it resolves on every call instead, and a disable reaches its
  next call whether or not a new `State` has been applied.

> ponytail: a local caller resolves on every call, the cost admission pays
> without a cache. Store it, bounded by the `State` alone, once every node
> applies each principals generation (§7.2) and a benchmark of local callers
> shows per-call resolution in admission's cost.

### 7.2 Local changes take effect within a second

The installation keeps one counter, the **principals generation**. Every write
to a user, group, membership or spelling raises it, in the same transaction as
the write: the `PGEN` key
([RFC 16 §4.2](rfc-16-metadata-store.md#4.2%20Keys%3A%20per-file%2C%20per-share%2C%20content-addressed)).
Each node reads it once a second
([RFC 23 §2.3](rfc-23-control-plane.md#2.3%20The%20node%20reconciles%3B%20it%20does%20not%20take%20orders))
and hands each new value to identity in a new `State` (`Apply`, §2.6); the node
that wrote the change applies it at once. A changed `identity.id_source`, its
source or any of its fields, is applied as a new `State` the same way, so a
caller resolved under the old source is neither stored nor served under the
new one.

- **A resolution reads the `State` once**, before its first store or directory
  read, and stamps the caller with that `State`'s `Serial` (`Caller.Built`),
  never with a second load, which an `Apply` between the two would make newer
  than what the resolution read. `Apply` raises
  the serial when the `State` it applies differs from the current one, and
  keeps it for an equal one, so a once-a-second read that changed nothing
  empties no cache; `Resolver.Current()` answers it (§6.1). `Apply` holds one
  lock across its load of the current `State`, the compare, the serial and the
  store, so two `Apply`s, the reconcile's and a writer's, never read one serial
  and store two different `State`s under it: serials strictly increase, and
  each differing `State` carries its own. The serial outlives a `Stop`, so a
  server started again in the same process never reissues one, and a
  resolution before the first `Apply` stamps `Built` 0, which no applied
  `State` carries. A caller whose stamp is
  older than the current `State` is neither stored nor served. So a resolution
  that read bob's record before a disable, and finished after the `Apply` that
  delivered it, is not cached under the new `State`, and bob's next call misses
  and is refused. A call whose own resolution went stale while it ran resolves
  once more, under the current `State`; that second caller is served to the
  call whatever was applied meanwhile, and stored only if still current. It
  read every record after the `State` it is stamped with, so it is as fresh as
  any resolution in flight, and a steady rate of raises, such as first
  sign-ins minting, delays a call by one resolution and never starves it. The
  same rule holds for the API's account check (§8.1).
- Grant and export-policy changes carry their own versions, read on every call
  and already in the key.
- The generation covers only what the store holds. Directory answers expire by
  their own clock (§5.2), and a disabled directory account is noticed when its
  answer is refreshed (§5.3).

*Example.* At 10:00:00.2 the operator disables bob; the generation goes from 41
to 42. At 10:00:01 node B reads 42. bob's next call on node B misses the cache,
re-reads his record, finds `Disabled`, and is refused, though his SMB session
from 09:00 is still open.

> ponytail: one generation for all principals, polled once a second. A change
> to one user invalidates every node's whole cache, and an installation with
> constant churn rebuilds constantly. Key entries on per-principal versions,
> pushed rather than polled, when a profile shows resolution misses after
> generation changes at the reference box's call rate.

### 7.3 Bounds

Every table here is keyed on input a client controls, so each is charged to
[RFC 24](rfc-24-resources.md#5.1%20No%20queue%20is%20unbounded)'s
connection-state pool, and past its share:

| Table | Past its share |
| --- | --- |
| caller cache | the least recently used entry is evicted, counted |
| directory cache | the least recently used entry is evicted, counted; an evicted entry is a miss, never "not found" |
| replay cache | holds each entry until its authenticator's time plus the clock skew, on the injected clock, so an authenticator stamped ahead cannot be replayed once its entry is gone; a sign-in that would need one more fails `ErrUnavailable`. One ticket client, by its client name and realm, holds at most a sixty-fourth of the entries, so a holder of one valid ticket cannot fill the cache for everyone: past its share it alone fails `ErrUnavailable` |
| logon throttle | one client address, the unit a pair is keyed by (an IPv4 address, an IPv6 /64), holds at most a sixty-fourth of the pairs, those with an attempt in flight included. A new pair from an address at its share evicts that address's least recently settled pair below its limit, counted, or else its first to reach the limit once that pair's window has passed; when neither can go, the new pair fails `ErrLogonFailure`, outcome `throttled`, for that address alone. A new pair from an address under its share, when the table is full, evicts the table's least recently settled pair below its limit, from any address, counted; only when no settled pair is below its limit does it evict the table's least recently admitted pair, whatever its count and even with an attempt in flight, counted |
| directory lookups a `Claimed` caller triggers | at most 100 a minute per client address; past it the call is refused with a retryable error, never mapped to anonymous |
| records a `Claimed` caller's lookup mints (§5.5) | at most 100 a minute per node, whatever the client; past it the call is refused with a retryable error, never mapped to anonymous, and nothing is written |

GSS contexts are the NFS adapter's table, bounded where RFC 21 keeps them
([RFC 21 §10](rfc-21-nfs.md#10.%20RPCSEC_GSS)).

> ponytail: the per-address share keeps one address from freeing a pair it
> throttled, or from filling the table, and a full table evicts pairs below
> their limit first, so names sent one attempt each evict one another. A
> throttled pair is freed only once every pair in the table is throttled or
> has an attempt in flight: 65 536 pairs at 10 failures each, 655 360 failures
> within one window, spread over at least 64 address units, or as many
> attempts held in flight at once. That frees one pair, the oldest; an evicted
> pair with an attempt in flight may have 10 more in flight. An address whose whole share
> is throttled refuses new pairs for everyone behind it, a NAT gateway's users
> among them. Charge the table to RFC 24's pool, or key the share on more than
> the address, when the logon stream shows a spray across that many addresses,
> or a gateway's users refused that way.

> ponytail: the per-address lookup cap and the per-node mint cap are constants.
> Make them settings when a legitimate client, or a first-day migration of
> `AUTH_SYS` users, is shown to trip them. A switch to the `sssd` ID source is
> such a migration: each claimed gid of a group not yet minted costs one
> lookup and one mint against the caps.

## 8. Management-API users

The management API has users of its own: operators who create shares, users and
grants. Their tokens, roles, sessions and sign-in throttle are
[RFC 23 §5](rfc-23-control-plane.md#5.%20Authentication%20and%20authorization)'s,
and so is the bootstrap administrator
([RFC 23 §5.4](rfc-23-control-plane.md#5.4%20The%20bootstrap%20administrator%20and%20the%20first%20password)).
This RFC fixes only where the two meet:

- **A role grants nothing on files.** An API role **MUST NOT** make a principal
  `admin`, privileged or granted on any share, and resolution never reads one.
  File access comes only from share grants (§6.4) and the proof (§6.5).
- **An API-only account is no file principal** (§2.4).
- An API user and a file principal **MAY** be one `User` record, sharing a name
  and password; the API reads its role, and file access reads its grants. A
  password change updates the NT hash with it while NTLM is on (§3.5).

> decision: API users and file principals are one `User` record kept apart by
> rule: a role is never read by resolution, and an account with no file spelling
> cannot sign in over a file protocol. Overturned if an API account is needed
> that is not a `User` record.

### 8.1 The API's sign-in interface

The management API calls identity directly, never through `vfs`: it signs in
over no file protocol and acts on no share. `node.New` hands it these and
nothing else of identity
([RFC 23 §2.1](rfc-23-control-plane.md#2.1%20The%20node%20builds%20its%20components)):

```go
package identity // pkg/identity

// APISignIn is the API's account check (RFC 23 §5.3).
type APISignIn interface {
	// Lookup resolves a name as presented to its account's principal by the
	// name's user part, without its domain or realm, folded as §4.6 folds names,
	// as §3.1's throttle keys a name (as the RFC 18 plan amends it), so every
	// spelling of one account, whichever domain qualifies it, gives one
	// principal; the zero principal for a user part with no account. It reads
	// the store only: it never queries a directory and never mints a principal,
	// so the step before the API counts the attempt costs no outside call. The
	// API counts an attempt against what it returns before VerifyPassword runs,
	// and VerifyPassword checks that principal (RFC 23 §5.3).
	Lookup(ctx context.Context, name string) (metadata.Principal, error)
	// VerifyPassword checks p's password against its stored hash. A wrong
	// password, the zero principal, a disabled or deleted account, and an
	// account with no password all fail ErrLogonFailure, alike; ErrUnavailable
	// when the store cannot answer.
	VerifyPassword(ctx context.Context, p metadata.Principal, password []byte) error
	// Account returns p's current record for the API's per-call check, under
	// the principals generation (§7.2); ErrLogonFailure if disabled or deleted.
	Account(ctx context.Context, p metadata.Principal) (metadata.User, error)
}

// TokenVerifier verifies an OpenID Connect ID token (§8.2) and returns the
// principal its (issuer, subject) is linked to. ErrLogonFailure for a token
// that fails any check or an unlinked subject; ErrUnavailable when the
// issuer's keys cannot be had.
type TokenVerifier interface {
	VerifyToken(ctx context.Context, raw []byte) (metadata.Principal, TokenClaims, error)
}

// TokenClaims are the claims of a verified ID token the API reads. None of
// them identifies the account.
type TokenClaims struct {
	Issuer string
	Groups []string // the values of the issuer's configured role claim, for RFC 23's role map
}

// NewHashes derives what a new password is stored as: the password hash and,
// only while ntlm is on and u holds file spellings and is not a directory
// principal, the NT hash (§3.5). It is pure: it reads and writes nothing. The
// API writes the result with the record, conditional on ntlm.Generation still
// being current; for a directory principal it fails ErrInvalid.
func NewHashes(u metadata.User, password []byte, ntlm NTLMSetting) (PasswordHashes, error)

// PasswordHashes is what NewHashes derives: the argon2id hash, and the NT hash
// or nil (§3.5).
type PasswordHashes struct{ Password, NTHash []byte }

// NTLMSetting is identity.ntlm as a password set read it: whether it is on,
// and the setting's generation the write is conditional on (§3.5).
type NTLMSetting struct {
	On         bool
	Generation uint64
}
```

- `VerifyPassword` compares in constant time, and the zero principal, an
  unknown name's, does the same work as a wrong password — a hash
  verification against a fixed dummy — so timing does not tell the two apart.
- Tokens, sessions, roles, the not-before time and the API's sign-in throttle
  stay RFC 23's: `Account` returns the record and the API reads its role and
  `NotBefore` itself.
- An API sign-in emits no event to the `logon` stream; the API audits its own
  ([RFC 23 §6](rfc-23-control-plane.md#6.%20The%20audit)).

### 8.2 OpenID Connect sign-in

OpenID Connect lets an operator sign in to the management API with an account at
an outside identity provider. It never reaches file access. The provider's token
names the person by two fields: `iss`, the provider, and `sub`, the provider's
permanent ID for that person. To **link** a provider account to an installation
user, the operator stores that (`iss`, `sub`) pair on the user's record as its
`oidc` spelling
([RFC 23 §3.5](rfc-23-control-plane.md#3.5%20Users%2C%20groups%2C%20grants%20and%20netgroups)).
From then on, a valid token carrying that pair signs in as that user.

An installation **MAY** configure issuers (`identity.oidc`), each with its URL,
client ID, audience and allowed signing algorithms. `VerifyToken` **MUST** refuse
the token unless every check holds (OpenID Connect Core 1.0 §3.1.3.7):

- its signature verifies under a key of the issuer's key set (RFC 7517), named
  by the token's `kid`; a token without `kid` is refused when the set holds more
  than one key;
- its `alg` is one the installation's configuration allows, never one the
  issuer's discovery document offers on its own, and is asymmetric — `RS*`,
  `PS*`, `ES*` or `EdDSA`, never `none` or an HMAC algorithm — and it matches the
  selected key's type, and its `alg` where the key names one;
- `iss` is a configured issuer, exactly as configured;
- `aud` holds the issuer's configured audience, the installation's client ID
  unless set otherwise; when `aud` holds more than one value, `azp` is present
  and equals the client ID;
- `exp` is in the future and `nbf` and `iat`, when present, are not, each within
  a clock skew of 5 minutes;
- `nonce` matches, where the flow that got the token sent one; the device grant
  sends none.

**The issuer's keys.** Identity fetches the discovery document, refuses it unless
its `issuer` equals the configured issuer, and fetches the key set from the
`jwks_uri` it names. Every fetch — discovery, key set, token endpoint — uses TLS
with the chain verified and the host name matched, as §5.1 requires of the
directory. The key set is cached for 1 hour. A token naming a `kid` the cache
lacks refetches once, at most once a minute per issuer. When a fetch fails, the
cached set is used for at most 15 minutes past its hour, each use counted; past
that the sign-in fails `ErrUnavailable`. An unfetchable key set never yields a
session.

**From token to principal.** The subject is the `oidc` spelling (§2.2), looked
up in the protocol-ID index. Nothing else in the token identifies the account:
`email` and `preferred_username` can be passed to another person at the
provider, and **MUST NOT** be used to find, link or update a principal. An
unlinked subject is refused `ErrLogonFailure`. Group or role claims are handed
back as `Groups`, which the API maps to roles
([RFC 23 §5.5](rfc-23-control-plane.md#5.5%20OpenID%20Connect%20sign-in)); a
role still grants nothing on files.

*Example.* alice's provider account is (`https://login.example`, `00u1abc`). The
operator links it to user alice. Later the provider gives alice's old address to
bob. bob's token carries his own `sub`, so it matches no link and is refused;
alice's still signs in as alice.

> decision: the `oidc` spelling keys on (issuer, subject) only. OpenID Connect
> Core guarantees that pair stable and never reassigned; an address or a user
> name can pass to another person at the issuer, who would then inherit the
> account. Overturned if an issuer is shown to reissue subjects, which no
> conforming issuer does.

> ponytail: an unlinked subject is refused; nothing mints an API account at
> first sign-in. Add minting — an API-only user holding the `oidc` spelling and
> nothing else, with no role and a generated name — when operators are shown
> linking subjects one by one at scale.

> ponytail: the key set's hour and its 15-minute grace are constants. Make them
> settings when an issuer is shown to rotate keys faster.

> ponytail: SAML is not supported. Its bindings are browser redirects and posts,
> and the installation has no web interface. Revisit when a web console is added.

## 9. Invariants and observability

### 9.1 Invariants

| # | Invariant | Checked by |
| --- | --- | --- |
| ID1 | Every comparison of identity compares `PrincipalID`s, never a spelling, and every cache of a caller is keyed by everything it was derived from. | §10 one uid, two proofs; client in the key |
| ID2 | No ID given to a principal is given to another: `PrincipalID`, allocated uid, gid and RID alike. | §10 no reuse (RFC 16's suite) |
| ID3 | No uid or gid is ever a default; every user with a file spelling has a uid and a SID, every group a gid and a SID; a principal with no uid acts on files as `Anonymous` and no grant names it. 0 is root's and 65534 anonymous's alone, or as a gid its group's. | §10 one uid, two proofs; SID-less directory; no file spelling |
| ID4 | A SID never changes once given. | §10 SID-less directory |
| ID5 | A store or directory error is never read as "no such principal", and never yields a session, a guest, anonymous or a default grant; a failed sign-in yields no session. | §10 error is not "unknown"; no map to guest |
| ID6 | `Admin` is set only from a share grant, for a proof of `Secret` or above; `Claimed` and `None` callers are never `authenticated`. | §10 admin needs proof |
| ID7 | A squashed caller carries nothing of the principal it replaced. | §10 squash drops SIDs |
| ID8 | A group closure is used whole or not at all, deny-only principals included. | §10 group cap; deny-only lookup error |
| ID9 | A directory answer is used no longer than the TTL plus the grace after it was given, read directly or through a cached caller. | §10 stale grace; directory deadline |
| ID10 | A disabled or deleted local principal is refused on every call admitted after the first `State` that follows the change, at most 1 s after it (§7.2), and no caller resolved under an older `State` is cached. | §10 disable takes effect; in-flight disable; one serial per `State` |
| ID11 | Adapters map, squash and grant nothing; every spelling goes through `vfs.Service`'s `Spell` and `Find`. | [RFC 20 §7.1](rfc-20-adapters.md#7.1%20Imports%20and%20call%20sites)'s import test |
| ID12 | A security context acts as the principal its last successful sign-in bound it to; its name is never mapped again. | §10 binding; re-authentication |
| ID13 | A deny-only SID matches deny entries only; it never grants, through an ACL or a share grant. | §10 deny-only SIDs |
| ID14 | A grant of `none` is stored, and is distinct from no grant. | §10 `none` is stored |

### 9.2 Metrics

| Answers | Metric | Type |
| --- | --- | --- |
| Sign-ins by mechanism and outcome | `identity_authentications_total{protocol, mechanism, outcome}`: `mechanism` = `kerberos`, `ntlm`, `none` (§3.6); `outcome` = `ok`, `logon_failure`, `disabled`, `invalid`, `unavailable`, `throttled`, `replay`, `unknown_domain`, `no_pac`, `anonymous`, `guest`, `refused`: a setup refused after its sign-in, which is counted `ok` too | counter |
| Sign-in latency | `identity_authentication_seconds{mechanism}` | histogram (`request`) |
| Records identity minted | `identity_mints_total{kind}`: `machine`, `user`, `group` | counter |
| Mints whose name another principal held or §4.6 refuses (§4.1) | `identity_mints_unnamed_total{kind}`: `user`, `group` | counter |
| Directory mints whose `uidNumber` or `gidNumber`, or whose `sssd` formula ID (§4.7), was 0, 65534 or an ID another principal holds, or whose slice key is in collision or past `helpers` secondary slices, and got an allocated ID (§2.3) | `identity_mints_remapped_total{kind}`: `user`, `group` | counter |
| Directory principals left without a name by a rename (§5.1) | `identity_renames_unnamed_total{kind}`: `user`, `group` | counter |
| Refreshes of a directory principal's name or e-mail that resolution could not write and served the caller anyway (§5.1) | `identity_directory_refresh_failures_total{kind}`: `user`, `group` | counter |
| Rotation confirms whose key version number differs from the tag (§3.5) | `identity_machine_key_version_mismatches_total` | counter |
| Unmapped spellings | `identity_unmapped_total{scheme}`: `uid`, `gid`, `sid`, `owner` | counter |
| SIDs dropped from a PAC or pass-through reply (§3.4) | `identity_pac_sids_dropped_total{reason}`: `own_domain`, `builtin`, `user`, `other_domain`, `well_known` | counter |
| Calls refused at resolution | `identity_resolution_refusals_total{reason}`: `disabled` (a disabled or deleted principal, §3.7), `group_cap`, `store_unavailable`, `directory_unavailable`, `anonymous_missing`, `ntlm_off`, `lookup_cap` | counter |
| Directory lookups by result | `identity_directory_lookups_total{question, result}`: `question` = `name`, `sid`, `uid`, `gid`, `groups`, `group`; `result` = `fresh`, `queried`, `not_found`, `stale`, `refused`, `ambiguous` | counter |
| Directory query latency | `identity_directory_seconds` | histogram (`request`) |
| Directory cache entries evicted at its bound (§7.3) | `identity_directory_evictions_total` | counter |
| ID-token verifications by result | `identity_oidc_verifications_total{result}`: `ok`, `invalid`, `unlinked`, `stale`, `unavailable` | counter |
| Age of the principals generation served | `config_generation_lag_seconds{kind="principals"}`, RFC 13's gauge | gauge |

| Condition | Scope | Raised |
| --- | --- | --- |
| `directory_unreachable` | node | raised by this node's own failed queries; degraded while lookups are served stale within the grace; unhealthy once one is refused past it; cleared by the first query the directory answers this node |
| `machine_account_unhealthy` | node | unhealthy while this node's secure channel to every domain controller fails; cleared by the next channel set up |
| `id_source_collision` | node | degraded while one of the directory domain's slice keys is in collision under the `sssd` ID source (§4.7), computed at each apply of the settings or of a new directory domain SID and at each mint of a RID past the table, giving the count of keys in collision and naming the first 16, each with its formula slice, the first 4 shared slices of its cluster and the first 4 domains whose keys hash to each, counting the rest; also raised, saying so, while the directory's domain SID has not been read since the node started and the `IDMap` record holds none, does not decode, is read but not yet stored in the `IDMap` record, or is not a domain SID, and while a stored principal of the directory's domain has a RID past `helpers` secondary slices, naming the highest, read from the `IDMap` record the mint writes, which a delete does not lower; cleared at the apply that leaves none |
| `machine_password_rotation_failed` | installation | unhealthy while the `Installation` record's last rotation is recorded failed (§3.5); cleared only by a rotation completed, never by a channel set up with the previous password or by a restart |

No metric label or span attribute carries an issuer's subject, an address or a
user name. The caller cache's metrics are admission's
([RFC 17 §4.9](rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees)):
`vfs_caller_cache_lookups_total{result}`, `result` = `hit`, `miss`, a counter,
a call whose caller is not stored (§7.1) counted a miss; and
`vfs_caller_cache_evictions_total`, the counter §7.3's row names. How full the
cache is against its bound is RFC 17's
([§7](rfc-17-vfs.md#7.%20Observability)): `vfs_caller_cache_entries` and
`vfs_caller_cache_entries_limit`.

**Spans.** Under a sampled parent
([RFC 25 §6.1](rfc-25-observability.md#6.1%20Spans)), `identity.authenticate`
is a child of the adapter's request span, and `identity.resolve` a child of the
service-call span, opened only on a cache miss; an unsampled request's sign-in
and resolution open none. Each directory query is a child of whichever opened
it. Attributes are the
proof kind, the outcome and the principal's ID: never a name, SID, ticket or hash
([RFC 25 §5.4](rfc-25-observability.md#5.4%20What%20is%20never%20logged)).

`identity_directory_lookups_total{result="refused"}` rising with
`identity_resolution_refusals_total{reason="directory_unavailable"}` is a
directory outage; `identity_unmapped_total{scheme="uid"}` rising alone is a
client sending uids the store does not know.

## 10. Conformance

Each check below fails silently when broken. There are two tiers. **Tier 1**
drives identity alone, through its own interfaces, against the real metadata
store and with `identitytest`'s in-memory directory and domain controller, tickets
made with the test realm's keys as a KDC makes them, no filesystem and no
adapter. **Tier 2** runs on the composed single-node harness
([index](rfc-index.md)), through both adapters. A row marked **(cluster)** names
the RFC 15 row that covers it on two nodes. The `Minter` and allocation rules —
no ID reused, `ErrExist` on a held row, allocation inside the transaction — are
RFC 16's conformance suite's, not repeated here.

| Rule | Tier | Check | Catches |
| --- | --- | --- | --- |
| one uid, two proofs | 2 | Create two directory users with no uid, alice in group `Finance`, bob not. Assert their allocated uids differ, and that an operator write giving bob alice's uid fails. On a share admitting `sec=krb5` and `AUTH_SYS`, alice reads over Kerberos a file whose ACL grants `Finance` only: granted. From another host, over `AUTH_SYS`, send alice's uid with no gids: refused, the caller not `authenticated`, and the caller cache missed. | a defaulted uid; a cache keyed on numbers |
| client in the key | 2 | A share admits host A read-write and host B read-only and refuses host C. Send identical `AUTH_SYS` claims from A, then B, then C: A writes, B is refused writes with `ErrReadOnly`, C is refused admission, and no call hit an entry another host built. | the read-only narrowing shared across hosts |
| root | 2 | `Squash = none`, `AUTH_SYS` uid 0 with no user record: `chown` succeeds, and a file root creates is owned by root. `Squash = root`: refused; and alice claiming gid 0 is held by a deny naming gid 65534, and not by one naming gid 0. A directory entry with `uidNumber` 0: minted with an allocated uid. | root acting as anonymous; a directory supplying uid 0 |
| stale grace | 1 | Resolve alice and bob; stop the directory. Within the grace both sign in, counted stale; carol, never resolved, is refused; past the grace alice is refused. With the grace zero, alice is refused as soon as her entry passes the TTL. Warm 100 users, stop the directory and step past the TTL with `directory_unreachable` raised: each signs in within the grace while the delaying fault wrapper counts at most one query per 10 seconds on the injected clock; while it is raised, dave, never resolved, is refused `ErrUnavailable` at once, with no query and no timeout waited out; restart the directory: the next probe clears the condition. | fail-open on outage, or no grace; an outage that queries per expired entry and times every sign-in out; a cold sign-in holding a slot for a timeout during an outage |
| disabled directory account | 1 | A directory user signs in over Kerberos with a PAC. Disable them in the directory and step past the TTL: refused. Repeat with the directory down past the TTL plus the grace: refused. Repeat with the entry deleted: refused, outcome `disabled`. | a PAC keeping a disabled account in |
| disabled and deleted local sign-in | 1 | Over NTLM, a local user whose record is `Disabled` signs in with its right password: `ErrLogonFailure`, outcome `disabled`. Mark another deleted with `DeleteUser`'s first transaction and sign it in with its right password: `ErrLogonFailure`, outcome `logon_failure`, as an unknown name's (§3.7). | the two outcomes swapped; a marked user still found by name |
| error is not "unknown" | 2 | Inject a store error on the `uid` index during an `AUTH_SYS` call to a share with an everyone grant of `read-write`: a retryable error and nothing created. | an error read as "not found" |
| no map to guest | 2 | Over SMB a wrong password, an unknown user and, with the store failing, a known user: `STATUS_LOGON_FAILURE` each time and no session. An anonymous session reaches `IPC$`, and `TREE_CONNECT` to `profiles` is refused. | a failed login answered as guest |
| squash drops SIDs | 2 | `Squash = all`: a Kerberos caller whose PAC carries `Finance` reads a file whose ACL grants `Finance` only: refused. `Squash = none`: granted. | a squash that kept the SIDs |
| squash order follows the proof | 2 | `Squash = all`, a grant of `read-write` to alice, `none` to bob, and `read` to everyone. Over `AUTH_SYS` claiming alice's uid: assert a write refused (the everyone grant). Over Kerberos as alice: assert the write succeeds and the file is owned by `Anonymous`; as bob: assert refused at the share. | a claimed uid receiving its principal's grant, or a proven principal's grant ignored on a squashed share |
| admin needs proof | 2 | A grant names uid 1500 `admin`. Over `AUTH_SYS` as uid 1500, read a mode-0600 file of another user: refused. Give the principal a Kerberos name; over `sec=krb5`: granted. `S-1-5-32-544` in a test PAC for a non-admin: not `admin`. | `admin` from a uid or a SID |
| roles grant nothing | 2 | [RFC 23 §12](rfc-23-control-plane.md#12.%20Conformance)'s §5.1 check, which also asserts that the account holds no spelling. | — |
| disable takes effect | 2 | bob holds an SMB open and an NFS GSS context, both over Kerberos; make one call on each, a cache hit. Disable bob; before the `State` is applied, the next call is still served; apply it (fake clock): every call from both is refused. Over a local NTLM session, never cached (§7.1), bob's first call after the disable is refused with no `State` applied. | a cached caller outliving a disable |
| in-flight disable | 1 | bob signs in over Kerberos, a cacheable caller (§7.1). Block his record read with a fault wrapper around the store. Disable bob and apply the new `State`. Release the read: nothing cached under the new `State`, and bob's next call misses and is refused. Again with `Resolve` paused by a hook just after its `State` load, before its first store read: the same outcome. | a stale resolution stamped with the new generation |
| one serial per `State` | 1 | Apply two differing `State`s concurrently, many times over: the two stored `State`s carry distinct serials, the later the greater; apply an equal `State`: the serial is kept. With `identity.ntlm` off in the second, a pass-through NTLM caller resolved under the first, with `Resolve` paused by a hook after its `State` load while the second is applied: neither stored nor served once the second is current. | two differing `State`s sharing one serial, so a caller resolved under the superseded one is served |
| group cap | 1 | A principal in 1 025 groups: refused, never resolved with fewer. A nested group whose read fails mid-closure: the call fails. A membership cycle: resolved. | truncated group lists; a cycle read as a failure |
| owner strings | 2 | Over `sec=krb5`, `chown` to `alice@corp.example` and to `alice@other.example`: success, then `NFS4ERR_BADOWNER`. Over `AUTH_SYS`, `GETATTR`: numeric owners. A file owned by a deleted user: `nobody@…`, and over SMB `S-1-0-0`. | names mapped by guesswork |
| PAC | 1 | A ticket whose PAC server signature is corrupted: refused. A PAC changed only in padding between buffers, which the decoder skips: refused. A server signature of an unkeyed type over the same bytes, and one of the AES128 type under an AES256 key: refused. In a keytab realm other than the directory's, a ticket with no PAC, and one with a PAC holding no logon-information buffer, for a user in a store group: accepted, the group applies. In the directory's realm, the same two tickets for a directory user, and for `backup`, a name only a local user holds: each `ErrLogonFailure`, counted `no_pac`, with the record's schema `ad` and again with it `rfc2307`; with `require_pac` false: accepted. There `backup` is reached only through a `krb` row linked to the local `backup`, which stores the directory `backup`'s SID: its ticket with a PAC binds the local `backup`; delete the directory `backup` and create another under the name: its ticket is refused, never bound to the local one. Linking a name the directory does not hold: refused, naming it. A machine minted from a ticket with a PAC signs in again: bound. A PAC carrying a SID of the installation's own domain for a local group with a share grant: that SID dropped, the grant not given. A PAC carrying a universal group's SID from a second domain of the forest: that SID dropped and counted with reason `other_domain`, and the sign-in succeeds. | an unverified or unfiltered PAC trusted; every modern KDC refused; a PAC-less ticket landing on a same-named local user; an operator's link no ticket can reach, or one a reused name inherits |
| PAC bound to the record | 1 | Mint directory user bob; delete bob in the directory, create a new bob with a new SID, and sign the new bob in with a PAC: refused or minted anew, never the old principal. A local alice and a directory alice in the directory's realm: the directory alice is bound, never the local one. A PAC whose client name differs from the ticket's: refused. | a reused name bound to the old person |
| deny-only SIDs | 2 | A test PAC marks `Finance` deny-only. A file's ACL allows `Finance` read: refused. Another allows alice and denies `Finance` read: refused. A share whose only grant names `Finance`: the share refuses alice. | a deny-only SID dropped, or treated as a group |
| deny-only lookup error | 1 | Inject a store error on the `sid` index while mapping a PAC's deny-only SID: the call fails, never resolved without the deny. | a deny dropped by an error |
| binding | 2 | Over SMB, alice holds a Kerberos session. Delete alice and create a user named alice: every call on the old session refused; a fresh sign-in acts as the new principal. Repeat with an NTLM pass-through session, its user SID re-linked. | a live context re-mapped by name |
| re-authentication | 2 | alice re-authenticates her SMB session with a wrong password: the session gone. As alice with a new ticket: trees and opens kept, the new `Expires` in force. As bob: refused, the session gone. Past `Expires`, `CLOSE` and an unlock succeed and a read is refused. | a failed proof leaving the old identity in place; a client unable to release what it holds |
| pass-through | 1 | A directory user with no `krb` row signs in by NTLM pass-through: the caller is the principal holding its verified user SID; a wrong password raises the domain controller's bad-password count by one. An AUTHENTICATE whose `NtChallengeResponse` is 24 bytes: `ErrLogonFailure`, and nothing sent to the domain controller. A reply whose `UserFlags` holds `LOGON_GUEST`, and one whose user RID is 501: `ErrLogonFailure`, no session. | no mapping path; amplified lockouts; an NTLMv1 response forwarded; a guest logon taken as the user |
| no file spelling | 2 | On a share whose only grant is authenticated users read, a machine principal reads a file: refused, not `authenticated`. A second machine's state operation on the first's `SP4_MACH_CRED` client record: refused. A grant naming a machine or an API-only account: refused. | a machine treated as an authenticated file caller |
| `none` is stored | 2 | Grant `Finance` read-write and alice `none`: alice refused. Remove alice's grant: alice granted through `Finance`. | `none` stored as no grant |
| mint burst | 1 | On the injected clock, 50 concurrent first sign-ins of distinct directory users, each in the same 300 directory groups, none minted before: every sign-in succeeds, none `ErrUnavailable`; each group is minted once; and the principals generation rises once per sign-in that minted, never once per group. Then a second wave whose group sets overlap pairwise without being equal (X in A and B, Y in B and C, Z in C and A, none minted): every sign-in succeeds. | a burst of first sign-ins failing on each other's generation raises; a re-run bounded at one |
| name held at mint | 1 | A local group `finance`, and a directory group `Finance` alice is in, never minted: alice signs in, the directory group minted without a name, found by its SID and counted in `identity_mints_unnamed_total`; its `qualified` spelling none and its owner string over Kerberos its decimal gid; rename the local group: the next answer names the directory one. | one name clash locking a group's members out |
| name swap | 1 | Mint directory users alice and bob, then swap their names in the in-memory directory and step past the TTL: each record follows its entry, `Find` of `alice` answers the principal minted for the entry first called bob and of `bob` the other, nothing waits on the other's rename, and a name either record gave up while the other still held it is counted in `identity_renames_unnamed_total`; the swap raises the principals generation once. Rename alice to a name bob holds while the delaying fault wrapper fails, then times out, the query about bob, and again with bob's entry served stale: bob keeps his name each time, and alice is left without one and counted. | a swap that never resolves; a name pointing at the wrong person; a live user's name taken on a failed query |
| steady raises | 1 | On the injected clock, raise the principals generation while every resolution runs: each call is served after at most two resolutions, and the second is stored only when no raise came during it. | a resolution starved by first sign-ins minting |
| directory deadline | 1 | Resolve bob over NTLM; remove bob from a directory group. Keep the session open past the TTL: his next call drops the group, with no generation change. On the injected clock, with every directory query answering after 4 seconds, a cold sign-in of a user in 300 groups fails `ErrUnavailable` at 20 seconds. | a cached caller outliving the directory answer |
| SID-less directory | 1 | An RFC 2307 entry with no SID: the minted principal holds a local SID from the RID counter, unchanged when the directory later adds one. | a directory principal with no SID |
| logon throttle | 1 | 10 wrong passwords for alice from one address, then the right one: refused, outcome `throttled`, and the domain controller's bad-password count is 10, not 11, a count the domain controller's suite holds to the real one, its reset on a success included. Then 10 wrong passwords spread over `alice`, `ALICE`, `CORP\alice` and `alice@CORP.EXAMPLE` from one address: the eleventh refused, outcome `throttled`. | a throttle that still checks the credential; a throttle a spelling variant resets |
| keyless setups recorded | 1 | On the test clock, from one address: one anonymous setup, one guest setup and one empty user name with a response: three events at once, outcomes `anonymous`, `guest` and `invalid`, the guest's with its name. Then 10,000 anonymous setups within the window: one more event at its end, counting 10,000, and the metric up by 10,000. After them alice's right password from the same address: accepted. Two setups of alice's refused after `SignIn`: two events at once, `refused`, each with her name, principal and mechanism. Three refusals with no `SignIn`, two of them by `kerberos`, `invalid` and `unavailable`, and one before a mechanism was agreed on: three events at once, each with its outcome and mechanism, and each one's repeats in a summary of its own. On a node with no keytab, a client that offers Kerberos alone: `STATUS_LOGON_FAILURE`, and one event, `unavailable` by `kerberos`, with its address. One anonymous setup from each of 5,000 addresses in one window: at most 1,026 events, their counts summing to 5,000. | an unrecorded anonymous session; a refused session on record as a sign-in alone; a node with no key that turns clients away unrecorded, or on record as their fault; a loop that pushes real sign-ins out of the ring; a keyless setup that throttles an account |
| expiry | 2 | Over `sec=krb5`, keep a context open past its ticket's `Expires`: the next request is refused with the expired-credential answer. | a context served past its ticket |
| clock skew | 1 | On an injected clock, a ticket whose start time is 6 minutes ahead, one whose end time passed 6 minutes ago, and an authenticator stamped 6 minutes off: each `ErrLogonFailure`; each at 4 minutes: accepted. | a ticket used outside its lifetime |
| service name | 1 | A ticket for `cifs/<host>` whose service name is rewritten to a name no node answers on, still under the same key, and one for a name no key is held for: both `ErrLogonFailure`. With derived keys, every name on the computer account shares one key and the service name is outside the ticket's encrypted part, so only this check refuses a ticket retargeted to another name. | a ticket accepted for a name the installation does not serve |
| ticket addresses | 1 | A ticket listing IPv4 address A, signed in with `SignInStep.Client` A and then B: accepted, then `ErrLogonFailure`. A ticket listing only a NetBIOS address, from any address: accepted. A ticket with no addresses: accepted. | a ticket used from a host it does not name |
| replay | 1 | The same AP-REQ twice: the second refused, outcome `replay`. On the injected clock, an AP-REQ whose authenticator is stamped 4 minutes ahead, replayed 6 minutes after it was first seen: refused. | no replay cache; an entry expired while its authenticator is still inside the skew |
| AES only | 1 | Tickets for a keytab name under RC4 and under DES, and an AES ticket whose session key is RC4: each `ErrLogonFailure`; a keytab import holding an RC4 key: refused whole; under AES128 and AES256: accepted. | an RC4 ticket forged from an NT hash |
| derived keytab | 1 | Joined to the in-memory domain controller, rotate the machine password, then restart identity over the same store: tickets under the previous and the new key version number are both accepted until the retention passes, then the previous one is refused. Stop a rotation between sealing and setting, and resume it: the password is set once and the channel signs in. A ticket under the new number that arrives before the rotation confirms it, and one under the old number from a second controller that has not replicated the change: both accepted. Import a key for a `cifs/` name the computer account holds: refused. | a rotation breaking Kerberos; a password only the controller knows; a ticket refused while its number is unconfirmed |
| online join | 1 | Stop an online join between sealing the password and creating the account, and resume it in the same process: the account is created once, with the sealed password, and the channel signs in. Stop it there again and restart identity before resuming: the join fails, naming the missing administrator credential, and run again with a takeover it joins. Stop it after creating the account, restart and resume: joined with no credential. Join again under the same name: refused, naming the account, its password unchanged; with a takeover asked: joined, the password sealed before it is set. Make the pinned domain controller unreachable for an hour on the injected clock: the join fails, naming it, and a join run again pins another. | a password only the controller knows; a second installation breaking the first; a join wedged on a controller that is gone |
| offline join | 1 | Offline-join an account whose `msDS-SupportedEncryptionTypes` lacks AES, and one without the attribute: both refused. One that advertises it: joined, with the service names it holds reported, and the password the administrator handed over rotated: a ticket under a key derived from it is refused, before the rotations and after them. Stop the join after storing the handed-over password, restart identity over the same store and resume: the version is still marked `HandedOver` and derives no key, the join resumes its rotations, and it is done only once the second is confirmed. Before then, a pass-through sign-in is refused; after it, a controller that refuses the new password is not signed in to with the handed-over one. After the join, the handed-over password sets up no secure channel at the controller, being neither its current nor its previous password. Fail the second closing rotation after its set reached the controller, so the join fails: the installation is not joined, the `Installation` record says so after a restart, both versions it set kept, unconfirmed, and the rest it sealed pruned; an offline join run again after a reset completes, and only then are the kept versions pruned. Between the two closing rotations, set a password at the in-memory controller over a channel the handed-over password authenticates, once before the second rotation reads its tag and once after: the join fails both times, naming the number read, and is not joined. |  a join whose tickets are all refused; a service key its creator still knows; a join left without Kerberos by a crash before its rotation; the handed-over password signing the secure channel; the creator's password still the controller's previous one; a creator's set between the closing rotations passed as a mismatch; a failed join pruning a password the controller holds |
| machine account health | 1 | Fail the secure channel to every domain controller: `machine_account_unhealthy` raised; restore one: cleared. Fail a rotation, then restore the channel and restart identity: `machine_password_rotation_failed` raised until a rotation completes. Hold a node from reporting the previous version past the rotation's schedule: raised. Make a rotation's pinned controller unreachable for an hour on the injected clock after it set the password: the rotation fails, naming it, raised, and tickets under both the sealed and the previous version still verify. Fail two rotations in a row, then complete one: the second sets the first's sealed version rather than sealing another, at most one unconfirmed version is in force, and the secure channel signs in throughout. Fail a rotation after the controller took its set, then run the next: it probes, finds the version accepted and does not set it again, and the account's key version number rises once. A confirm whose number differs from the tag: the rotation completes, the mismatch reported and counted, the tag unchanged, and a ticket under the controller's number verifies. A confirm at a controller that no longer accepts the sealed version: the rotation fails, naming it. | a failed rotation hidden by a reconnect; a rotation stuck behind a lagging node or a controller that is gone; versions piling up across failed rotations; a re-set that moves the number past its tag; a rotation that never completes on a mismatch |
| offline leave | 1 | Joined to the in-memory domain controller, set up a pass-through NTLM session, a Kerberos context under a derived key, one under an imported key for another name, and a local NTLM session; leave offline and apply. The pass-through session's next call: refused; a new pass-through sign-in: `ErrLogonFailure` counted `unknown_domain`; a new ticket for the computer account's names: refused; the derived-key context served until its `Expires` on the injected clock, then refused, and its SMB re-authentication refused at once; the imported-key and local sessions, and a delete-on-close a Kerberos session under the imported key marked, resolved at its last close: served. No machine password version derives a key or signs in a secure channel, `Join` reads not joined after a restart, `identity.netbios_name` accepts a change, a keytab import for one of the account's names is accepted, both conditions are clear, and the in-memory controller still holds the account, enabled, named in the result. | a pass-through session outliving the leave; a derived key kept for a retention; a machine password still used once not joined; a leave that touched sessions it does not own |
| online leave | 1 | Leave online: the in-memory controller reads the account disabled, and with delete asked, gone; the result says which. Stop the leave after its first step and restart identity before resuming: the installation reads left, and the operation fails naming the missing credential and the account, still enabled. Make the pinned controller unreachable for an hour on the injected clock: the step fails naming it, the installation left. Leave a joined installation while a rotation runs, and start a join and a rotation while a leave runs: each refused `409` `operation_running`. Leave an installation not joined: refused `409` `not_joined`. Join online again after a leave: refused, naming the account, until the join takes it over, which leaves the account enabled. Leave while a failed rotation's sealed version is in force: after the leave no version, that one included, signs in a secure channel, and a later join prunes them all once joined. | a leave whose controller step runs first; a credential outliving its operation; a leave racing a rotation's set; a second leave that touches a domain the installation never joined |
| leave against a real domain controller | 1 | In `integration/ad-dc`, join online, leave online: the Samba AD controller reads `userAccountControl` with `ADS_UF_ACCOUNTDISABLE` set; join again with a takeover: the account is enabled and the join completes; leave with delete: the object is gone. | a disable or a re-enable the in-memory controller accepts and a real controller does not |
| rogue domain controller | 1 | In `integration/ad-dc`, a fault wrapper around the client's connection to the real domain controller changes one byte of the server credential in `NetrServerAuthenticate3`'s reply, which the controller computed after accepting the client's: it fails to verify (MS-NRPC 3.1.4.1), the channel is refused, and no NTLM response is sent. A controller that does not hold the machine password, a second domain's among them, refuses the client's credential first and never reaches this check. | pass-through to whoever answers on the address |
| zeroed secure channel reply | 1 | In `integration/ad-dc`, through the same fault wrapper: zero the server challenge in `NetrServerReqChallenge`'s reply, and the channel is refused before `NetrServerAuthenticate3` is sent; zero the server credential in `NetrServerAuthenticate3`'s reply, and it is refused. A unit row refuses a challenge of one byte repeated, and a reply whose all-zero server credential equals the one the client computed from such a challenge. | a server challenge or credential the set-up accepts though §3.5 refuses it |
| NETLOGON wire | 1 | In `integration/ad-dc`, through the same fault wrapper. Drop the connection after a pass-through's `NetrLogonSamLogonEx` with a wrong password was written: `ErrUnavailable`, the request not sent again, and the account's `badPwdCount` up by one; drop it before the request was written: sent once on a new connection. The client's `NetrServerAuthenticate3` offers no RC4, and with the AES flag cleared in the flags the reply negotiates, the channel is refused. Every `NetrLogonSamLogonEx` the wrapper passes carries a Netlogon verifier at the privacy level. | a bad password counted twice toward lockout; a channel negotiated down from AES; a logon sent unsealed |
| NetBIOS name while joined | 1 | On a joined installation, a settings change to `identity.netbios_name`: refused by the settings route (409 joined), the name unchanged. | a CHALLENGE naming an account the installation does not hold |
| domain names and the join | 1 | Join with a directory record that names no realm, and one that names no NetBIOS domain: each refused naming the setting, nothing sealed. On a joined installation, a write that empties either: refused at validation. | an installation joined to a domain whose users' sign-ins all read as an unknown domain |
| NetBIOS name and domain | 1 | A settings change giving `identity.netbios_name` the directory record's NetBIOS domain, and a directory record whose NetBIOS domain is `identity.netbios_name`, in another case: each refused at validation, naming the other. | one domain routing to both sources |
| keytab rollover | 1 | During a rollover, tickets under the old and the new key version are both accepted; past the retention, an old-version ticket is refused. | a rotation failing tickets, or a retired key accepted forever |
| `ManageGIDs` (deferred, §3.2) | 2 | A user in 20 store groups calls over `AUTH_SYS`: a file whose ACL grants only the 20th group is granted. Written with RFC 21's plan, which adds the field. | groups capped at the credential's 16 |
| NTLM off | 2 | Make a call on a local NTLM session and a cache hit on a pass-through one, then turn `identity.ntlm` off with no principal change and apply it: both refused on their next call, a fresh NTLM sign-in refused, and once the deletion ends, no NT hash in the store. Hold a password set between `NewHashes` and its write across the change: its write refused, and no `Secret` of kind nt-hash stored. While the deletion runs, after it fails part way through a fault wrapper around the store, and after it is cancelled, turning `identity.ntlm` on is refused as RFC 23 §4.1 rules; once a deletion has completed, it is accepted. | an NTLM context outliving the setting; a stray hash; hashes a failed deletion never reached made valid again |
| NTLM MIC | 1 | An AUTHENTICATE with a corrupted MIC, and one with the MIC zeroed in `Raw` while the `MsvAvFlags` in `NTResponse` marks it present: both `ErrLogonFailure`, locally and through pass-through. A pass-through reply whose `UserSessionKey` is all zero, or whose `LogonDomainID` is another domain's: `ErrLogonFailure`; with the directory's domain SID unread: `ErrUnavailable`. | the drop-the-MIC relay |
| NTLM domain | 1 | A standalone installation's CHALLENGE advertises its own NetBIOS name; an AUTHENTICATE naming it in another case: verified locally. With pass-through configured, `alice@corp.example.com` with an empty domain, and `corp.example.com\alice`: both passed through. With a directory configured, a domain matching nothing, and an installation name holding `K` sent with the Kelvin sign U+212A in its place: `ErrLogonFailure`, outcome `unknown_domain`. With none, both verified locally, and one with a user name that holds `@` or `\`: `unknown_domain`. | every standalone login refused, or the login of a client that sends its own workgroup; UPN and DNS-domain sign-ins refused as a wrong password |
| no local password for a directory user | 1 | `NewHashes` for a directory principal: `ErrInvalid`, nothing stored; a local NTLM sign-in naming one: refused. | two passwords for one principal |
| directory TLS | 1 | A record asking for plain LDAP, or for skipping verification, and one whose realm is `corp.example` rather than `CORP.EXAMPLE`: refused at validation. A directory behind a self-signed certificate, then one whose host name does not match: no bind sent, lookups `ErrUnavailable`, nothing cached. A referral to another host: not followed. | a bind credential handed to whoever answers |
| one query per key | 1 | 100 concurrent lookups of one key: `identity_directory_lookups_total` rises by 1. | a sign-in storm multiplied per connection |
| exact queries | 1 | Look up names holding `*`, `(`, `)` and `\` in a directory that also holds the entries they would match as a filter: each resolves to its own entry only. Two entries answering one name: `ErrUnavailable`, outcome `ambiguous`, nothing bound. | a name matching another entry |
| lookup cap | 1 | One client address sends 101 distinct unknown uids in a minute: at most 100 directory queries, the rest refused retryably, none mapped to anonymous. | a uid spray loading the directory |
| anonymous lookup | 2 | Over an anonymous session on `IPC$`, `LookupSids` of an unminted directory SID: no record written. | an unauthenticated caller minting principals |
| name case | 1 | Two users whose names differ only in case: the second refused as a duplicate. A local user named `bob@example.com`: refused. | names unique byte for byte |
| `AUTH_SYS` from the directory | 2 | An `AUTH_SYS` call sends the `uidNumber` of a directory entry with no record: the caller is that entry's minted principal, not `authenticated`. | a directory that never maps a claimed uid |
| mint from a claim, guarded | 2 | Send `AUTH_SYS` calls for 10^4 uids the directory does not hold: assert each acts as anonymous and no record is written. Send calls for 500 `uidNumber`s it holds, from 50 addresses at once: assert no more than the node cap minted per minute, the rest refused retryably, never anonymous. Rename a minted entry in the directory: assert the same `PrincipalID` with the new name after the TTL. Disable one entry and delete another: assert both refused after the TTL. | a mint on the client's word, a scan bounded only per address, or a record that follows the entry's name |
| mint conflict | 1 | Mint directory user alice, then sign in bob, whose entry has another SID and alice's `uidNumber`: bob signs in with an allocated uid, the mint counted in `identity_mints_remapped_total`, bound to no principal of alice's, and alice's record unchanged. Two concurrent mints of one entry: both bind to one principal. | a lost mint bound to whoever holds the row |
| `sssd` formula | 1 | Under the `sssd` ID source, for each row of §4.7's vectors, compute the formula for the row's SID and settings: assert the row's hash, slice and formula ID. Then mint an entry of the directory's domain with that SID (a group for RID 513) under the row's settings, `domains` and pins: assert the minted uid, or gid, is the row's installation column, an allocated one where it says allocated. | a wrong seed, byte order, slice key or modulus; a range bound read inclusive for exclusive; a partial top slice used; a formula ID given past k = `helpers` |
| secondary slices | 1 | Under `sssd` and its defaults, mint RIDs 199999, 200000 and 450123 of `S-1-5-21-2153326666-2176343378-3404031434`: uids 770999999, 504400000 and 324250123. In `S-1-5-21-123-456-789`, RID 2000005 (k = 10): 1484000005; RID 2200000 (k = 11): a uid from `identity.id_range`, counted remapped. | a secondary slice hashed under the domain key; a key past `helpers` secondary slices computed on demand |
| exclusive ID sources | 1 | In domain `S-1-5-21-123-456-789`, under `attributes`: mint RID 1107 holding `uidNumber` 10001: uid 10001; RID 1108 with none: a uid from `identity.id_range`; group Domain Users, RID 513, holding `gidNumber` 10000: gid 10000. Under `sssd`: RID 1111 holding `uidNumber` 10011: uid 1842601111, the number ignored; RID 1108: 1842601108; Domain Users as a user's primary group: gid 1842600513; with a local user holding 1842601109, created under `attributes`, mint RID 1109: a uid from `identity.id_range`, counted in `identity_mints_remapped_total`. | the two sources mixed, an entry's number read under `sssd` or the formula under `attributes`; a held formula ID given twice; a group's gid from another formula |
| ID source settings | 1 | Each refused `ErrInvalid` naming its field: a `source` of `none`; `range_size` 0; `range_max` equal to `range_min`; `range_max - range_min` one below `range_size`; `range_max` 2147483648; a domain `S-1-5-21-0123-456-789` and one listed twice; a pin key `S-1-5-21-1-2-3-150000`, a pin key `s-1-5-21-123-456-789` and one `S-1-5-21-123-456-789-2200000` (k = 11); a pin to slice 10000 under the defaults; two pins on one slice; a pin of a domain `domains` does not list; with `domains` {`S-1-5-21-1000-2000-74`, `S-1-5-21-1000-2000-81`}, a pin of `S-1-5-21-1000-2000-81` to 2245, which `S-1-5-21-1000-2000-74`'s unpinned primary hashes to; with `domains` empty, a pin of `S-1-5-21-123-456-789` to 7717, which its own key `S-1-5-21-123-456-789-200000` holds; with `domains` {`S-1-5-21-1000-2000-74`, `S-1-5-21-1000-2000-81`, `S-1-5-21-3000-4000-3912`}, a pin of `S-1-5-21-3000-4000-3912` to 2246, which no other key hashes to but which lies in the cluster 2245 to 2246; with `source` `sssd`, a write of `identity.id_range` `[1000000, 1999999999]`; with that range stored, a write of `source` `sssd`; with `sssd` and the default range, `range_max` 2100000000; `sssd` with a directory record of schema `rfc2307`, from either write; `sssd` with no directory record; 65 domains; 65 pins; a `default_domain` of `S-1-5-21-1-2`, and one `domains` does not list; with `default_domain` `S-1-5-21-123-456-789`, a pin of `S-1-5-21-123-456-789` and a pin of any key to 0; with uid 2000200005 allocated to a directory principal, a write, and a delete, of `identity.id_range` whose low end is 2000200010; under `sssd`, a local user created or edited with uid 1842609999; `helpers` 21475; `helpers` 4295 with `range_size` 1000000, whose last key's first RID passes 4294967295; under `sssd`, the directory principal of RID 1107 of the directory's domain `S-1-5-21-123-456-789` edited to uid 1842601108, not its formula ID, or to 10030, outside the span and outside `identity.id_range`. Refused `ErrRequired` naming `identity.directory.address`: under `sssd`, a delete of the directory record. Accepted: the defaults; `range_max - range_min` equal to `range_size`; `range_max` 2147483647 with `identity.id_range` `[100000, 199999]`, a high end of `range_min` − 1; a pin of `S-1-5-21-1000-2000-81` to 2246 with the `domains` above; `default_domain` `S-1-5-21-1000-2000-9501` with `domains` {`S-1-5-21-1000-2000-9501`, `S-1-5-21-1000-2000-23651`}, though `S-1-5-21-1000-2000-23651` hashes to 9999 and runs a cluster onto 0; with uid 2000200005 allocated to a local user, that `identity.id_range` write; `[1000000, 1999999999]` under `attributes`; a local user with uid 2000300000 under `sssd`; under `sssd`, an edit of the name of a local user that already holds 1842609999, keeping that uid; `helpers` 0, and `helpers` 4294 with `range_size` 1000000; under `sssd`, that RID 1107 principal edited to 1842601107, its formula ID, or to 2000300000, inside `identity.id_range`. Refused as a domain or a pin key, not hashed: `S-1-5-32-544`, `S-1-5-21-1-2` (two sub-authorities), `S-1-5-21-1-2-3-4` (four), `S-1-3-21-1-2-3` (authority 3), and `S-1-5-21-1-2-4294967296`; under `sssd`, a principal with SID `S-1-5-32-544` is allocated. | an allocated or operator-set ID inside a slice; a range SSSD cannot read; a SID SSSD never maps given a formula ID; a cross-setting rule checked on one key's write only; a pin that no client could hold; a helper count whose keys pass a 32-bit RID; a directory principal given a number no client maps to it |
| default range | 1 | On an empty installation, create a local user with no uid: uid 2000200000; mint a directory user whose entry holds no `uidNumber`, under `attributes`: the next, 2000200001. With the uid counter at 1000050, as under the earlier default, and no range setting: the next user gets 2000200000, and the user holding 1000050 keeps it. | an allocation inside SSSD's default span; an existing ID moved by the new default |
| slice collisions and pins | 1 | Under `sssd`, with `domains` {`S-1-5-21-1000-2000-74`, `S-1-5-21-1000-2000-81`} and the directory's domain `S-1-5-21-1000-2000-81`: `id_source_collision` raised naming that key, 2245 and `S-1-5-21-1000-2000-74`, and RID 1107 minted with an allocated uid, counted remapped; the same with the two listed the other way round. Pin it to 2246: cleared, and RID 1108 minted 449401108. With the same `domains` and pin but the directory's domain `S-1-5-21-1000-2000-74`: its primary key stays in collision on 2245, judged with the pin of `S-1-5-21-1000-2000-81` set aside, and RID 1107 gets an allocated uid. With the defaults, mint RID 2200000 (k = 11) of `S-1-5-21-123-456-789`: an allocated uid, and the condition names RID 2200000 as past the table; restart the node: still named, judged from the store; set `helpers` 11: no longer named. With `domains` {`S-1-5-21-1000-2000-74`} alone: every key of the directory's domain in collision, the condition naming it unlisted. With domain `S-1-5-21-1000-2000-540` and `domains` empty, RID 801000: an allocated uid, and the condition names `S-1-5-21-1000-2000-540-800000` and 9743; RID 1107: 1948801107. With `default_domain` `S-1-5-21-123-456-789`, RID 1107: 201107. With `domains` {`S-1-5-21-1000-2000-9501`, `S-1-5-21-1000-2000-23651`} and the directory's domain `S-1-5-21-1000-2000-23651`, both primaries hashing to 9999: with `default_domain` `S-1-5-21-1000-2000-9501`, RID 1107: 2000001107; with `slices` {`S-1-5-21-1000-2000-9501`: 0} instead, an allocated uid and the condition naming its key and 9999. Under the defaults in `S-1-5-21-1000-2000-515`, mint RID 2200042 (k = 11, `0xffcd0077`, slice 5079): an allocated uid; then RID 1000042 (k = 5, `0x187b03c7`, also slice 5079): an allocated uid, its key in collision with the stored past-table key; delete the first principal and restart: the condition still names RID 2200042 and RID 1000043 still gets an allocated uid. With the domain SID stored and the directory down at a restart, RID 1108's formula ID claimed names its principal. With `domains` {`S-1-5-21-1000-2000-74`, `S-1-5-21-1000-2000-81`, `S-1-5-21-3000-4000-3912`} and the directory's domain `S-1-5-21-3000-4000-3912`, RID 1107: an allocated uid, and the condition names its key and slice 2246, in the cluster 2245 to 2247; with `S-1-5-21-1000-2000-81` left out of `domains`: 449401107. With `range_min` 0, `range_max` 1000000, `range_size` 300000 and `S-1-5-21-123-456-789`: every key in collision. With `range_min` 0, `range_max` 10000000, `range_size` 200000 (N = 50), `domains` {`S-1-5-21-7-8-72`, `S-1-5-21-9-9-25`, `S-1-5-21-9-9-129`} and the directory's domain `S-1-5-21-7-8-72`, whose primary (`0x0deff1c0`) and key `S-1-5-21-7-8-72-600000` (`0x0f1e7486`) hash to slice 0, while `S-1-5-21-9-9-25` (`0xfabb860d`) and `S-1-5-21-9-9-129` (`0x72e4cf19`) hash to 49: the cluster runs 49, 0, 1, 2, so RID 1107 gets an allocated uid and the condition names the primary key and slice 0. For each `S-1-5-21-5000-6000-7784` and `S-1-5-21-5000-6000-11710` row of §4.7's vectors, mint RID 1107 under the row's `domains`: the row's installation column, and the condition naming the key wherever it says allocated. | a guessed next-free slice; a primary exempted on slice 0 though a cluster wrapped onto it from 49; a cluster cut at its first free slice, missing s + 2 behind three keys or s + 3 behind two pairs; a key a client's probe can move given its formula ID; a listed domain's slice handed to the directory's; a collision with nothing to show it; a pin ignored; a pin of a moved key clearing another key whose slice still depends on client order; a moved-key pin to 0 taken for the default domain; a RID past the table with nothing to show it; a stored past-table key's slice given formula IDs; a past-table mark lowered by a delete; a stored domain SID dropped while the directory is down |
| `remap-ids` | 1 | Under `attributes`, mint RIDs of `S-1-5-21-123-456-789`: 1107 and 1108 with no `uidNumber`, 1112 holding 10012, 1113 holding 1842601114 and 1114 holding 1842601113; create a local user L1 with uid 1842601108. Change the source to `sssd`: all keep their numbers. A `viewer` and an `operator` starting it: refused `403`. Its dry run answers `202` with an `installation.remap-ids` operation that writes nothing, and whose result reports 1107 from its old uid to 1842601107, 1112 from 10012 to 1842601112, 1108 held by L1, 1113 and 1114 as a swap to make by hand, and L1 inside the span with no formula ID. Run it with the dry run's ETag in `If-Match`: `202`; with that ETag after a change of `identity.id_source`: `412`. While it runs, a put and a delete of `identity.id_source` and of the directory record are each refused `409` `operation_running`, naming it. Its result lists each rewrite with old and new uid; RID 1107's principal holds 1842601107 under the same `PrincipalID` and owns the same files; the audit holds one record for the operation and one per rewrite, naming the principal and both numbers. Change back to `attributes` and run it, creating a local user holding 10012 between its read and its write of RID 1112: 1112 reported held, unchanged; and 1107's keeps 1842601107, since its entry holds none and nothing is allocated. A directory group minted with no name is rewritten like a named one. | a non-admin rewriting uids; a rewrite giving a held uid twice; a swap half done; a dry run that writes; a rewrite that allocates; a source or directory changed or deleted under a running remap; a run applying settings its dry run did not show; a rewrite left out of the audit; an unnamed group left stale |
| claimed number round trip | 1 | Under `sssd`, domain `S-1-5-21-123-456-789`, with a pass-through recording wrapper around `identitytest`'s in-memory directory. For each vector row whose installation column is a number, claim that number as a uid (a gid for RID 513) with no record: the caller is the minted principal of the row's SID, and claiming it again needs no directory query. Claimed uid 1842600513, Domain Users' gid: anonymous. RIDs 0 and 199999 of `S-1-5-21-2153326666-2176343378-3404031434`, uids 770800000 and 770999999: their principals. uid 504400000: RID 200000's principal. uid 1484000005, k = 10: its principal; uid 1073600000, k = 11's slice: anonymous, and no directory query. uid 199999, below `range_min`, and uid 2000200000, at `range_min` + N · `range_size`: mapped through the `uid` index as under `attributes`, never asked of the directory by `uidNumber`. uid 10011, held by an entry's `uidNumber` only: anonymous, and no directory query by `uidNumber`. A local user created under `attributes` with uid 1842609999, then the source changed to `sssd`: a claim of 1842609999 is anonymous. A principal minted under `attributes` with uid 2000200005 whose SID maps to 1842601120: a claim of 1842601120 is anonymous until `remap-ids` rewrites it, then its principal. A uid in a slice in collision: anonymous. Under `attributes`, mint RID 1130 holding `uidNumber` 10030, then change to `sssd`: a claim of 10030 is anonymous, and after `remap-ids` a claim of 1842601130 reaches it. Under `sssd`, mint RID 2200000 (k = 11): a claim of its allocated uid reaches it. Before the directory client has read the domain SID, a claim of 1842601107: anonymous, and no directory query. Under `attributes`, uid 1842601107 with no record: anonymous, and no query by SID. Before the domain SID is read, a claim of a local user's uid 2000300000: that user. Set and shown under `sssd`: a `chown` to 1842601120, the formula ID of the principal above that holds 2000200005, is `ErrUnknownPrincipal` until `remap-ids`, and so is a decimal owner string `10030` while RID 1130's principal still holds it; files RID 1130's principal owns show as owner 65534 until `remap-ids`, then 1842601130; files the local user holding 1842609999 owns show as 65534; files the principal holding 2000200005 owns show as 2000200005; a `chown` to 1842601107 with RID 1107's principal minted names it, and a `chown` to 1842601109 with no record mints nothing and is `ErrUnknownPrincipal`. | a client-mapped uid left anonymous; a stored number inside the span resolved to a principal whose SID does not map to it; a kept `uidNumber` outside the span still reaching a principal the clients now map elsewhere; a number guessed before the domain SID is known; a `uidNumber` lookup under `sssd`, or a slice lookup under `attributes`; a query the wrapper shows where none is due; a number set or shown through the plain index under `sssd` |
| claimed uid end to end | 2 | Under `sssd`, domain `S-1-5-21-123-456-789`, the directory holding RID 1107 with no record: an NFSv3 `AUTH_SYS` call with uid 1842601107 creates a file, and `GETATTR` shows owner 1842601107 and, over SMB, the owner SID `S-1-5-21-123-456-789-1107`. | a mapped number that the adapters show differently |
| NTLM without a domain controller | 2 | With a directory and no pass-through, an NTLM sign-in for a user only in the directory: `ErrLogonFailure`, and no session. | a directory-only user let in |
| token checks | 1 | Against a test issuer, a real signer with test keys rather than a stand-in, ID tokens with the wrong issuer, the wrong audience, several audiences and another `azp`, an expired `exp`, an `nbf` ahead past the skew, a corrupted signature, `alg` `none`, `alg` `HS256` keyed with the issuer's public key bytes, `RS256` naming an EC key, and no `kid` against a two-key set: each refused `ErrLogonFailure`. A discovery document whose `issuer` differs: refused. | a check skipped; algorithm confusion |
| key-set outage | 1 | Sign in once, then make the key set unreachable under a fake clock: within the hour plus 15 minutes sign-in succeeds, counted stale; past it `ErrUnavailable` and no session. An issuer behind a certificate that does not verify: refused. | fail-open on an outage |
| unlinked subject | 1 | A subject linked to no user: refused. Link alice's subject; give alice's old e-mail address to bob's subject at the issuer: alice's next sign-in is the same principal, bob's is refused. | a subject let in unlinked; linking by e-mail |
| forwarded identity **(cluster)** | — | [RFC 15 §5.3](rfc-15-topology.md#5.3%20Client%20addressing)'s rows cover forwarding; this suite adds a unit row: `Resolve` of an `Identity` with evidence at `Claimed` is `ErrInvalid`. | a gateway bug becoming an impersonation |

**Fuzz.** `FuzzPAC`, `FuzzAPReq`, `FuzzSID` and `FuzzOwnerString` never panic,
never allocate past the input's size times a constant, and decode∘encode is the
identity on what decodes; `FuzzPAC` includes PACs with no logon-information
buffer, and PACs repeating a logon-information, client-information or signature
buffer, of which only the first is decoded. The NTLM message decoder is RFC 20's. **Unit.** Resolution's five steps
run as one table-driven test over (proof kind × squash × grant × no file
spelling) against the in-memory metadata store; `NewHashes` is a pure function with a table of
its own.

**Who stands in for what.** `*vfs.Filesystem`'s unit tests use the real identity
server over the in-memory metadata store. Adapter tests replace only `vfs.Service`,
sign-in included, with a verified in-memory one
([RFC 20 §7](rfc-20-adapters.md#7.%20Tests)), never identity. The management
API's sign-in is tested against the real identity server, called directly
([RFC 23 §12](rfc-23-control-plane.md#12.%20Conformance)).

**Where the in-memory ones stand in.** The in-memory directory parses and
evaluates RFC 4515 filters, and its suite holds it to the real one on exact
queries, the escaping of an LDAP filter's special characters, an ambiguous name,
`LDAP_MATCHING_RULE_BIT_AND` on `groupType`'s security bit, `tokenGroups`,
paging, range retrieval, and an account disabled by `userAccountControl` or
`accountExpires`. The in-memory domain controller stands in above the NETLOGON
client, answering its calls with their results, so the rows that check the
client's own wire behaviour — "rogue domain controller", "zeroed secure channel
reply" and "NETLOGON wire": the server-credential check, the challenge and
credential refusals, a retry only before the request was sent, the AES-only
negotiation and the sealed channel — run only against a real domain controller,
through a fault wrapper around the client's connection to it. Its suite holds it
to the real one on pass-through, the bad-password count rising by one per wrong
password and reset by a success, a computer account's creation and the refusal
of an existing one, `msDS-KeyVersionNumber` rising by one on a password set,
`msDS-SupportedEncryptionTypes` as written, and the three answers of the probe
whether a password is accepted. A controller that has not yet replicated a
change is the in-memory one's alone, since one real controller cannot show it.

**Suites.** Tier 1, identity alone with the in-memory directory and domain
controller, and Tier 2, through both adapters on the composed single-node
harness, run in `unit`, with the fuzz seeds and table tests. The in-memory
directory and domain controller stand in only because a suite holds each to the
real one ([RFC 29 §4.11](rfc-29-test-harness.md#4.11%20Test%20doubles)). Both
suites run against the in-memory ones in `unit` and against a real LDAP
directory and domain controller in `integration/ad-dc`, where the NETLOGON wire
rows also run. Tier 2 is the
in-process layer, as RFC 20 §7.4 is, not RFC 17's and RFC 19's kernel-client
rows, which run in `e2e/cross-protocol`. The allocation rules are RFC 16's and
the roles row RFC 23's; the forwarded-identity row's cluster half has no suite
yet.

## 11. Migration

> decision: the programme builds identity for new installations only (route B of
> the storage rewrite), so no installation carries v1's uid-derived SIDs or its
> resolver into v2, and the slices below, written for an in-place migration, are
> superseded: v2 starts with the stored RIDs of §4.4 and the resolution of §6,
> and v1's code is deleted rather than shadowed. Revisit only if an installation
> must be upgraded in place, and then by an export and import, not by these
> slices.

Each slice ships alone, behind the one before it, and deletes what it replaces.

| Slice | What moves | What is deleted | Needs |
| --- | --- | --- | --- |
| 0, now | fixed in today's code: no default uid, the bootstrap admin without uid 0, no guest on a failed or unparsable setup, plain LDAP refused; the PAC failing its signature refused | the 1000 default; `root_to_admin`, `all_to_admin` | — |
| 1 | the pure packages: the `pkg/identity` value types and `Key()`, the SID codec, owner strings, the closure walk, `NewHashes`, the throttle, each with its unit and fuzz tests | — | — |
| 2 | the store: `Minter` with allocation inside its transaction, the uid, gid and RID counters, `PGEN`, the well-known IDs including root, `ShareIndex.Share` with the share's `GrantVersion` (RFC 16) | — | slice 1 |
| 3 | SIDs: today's uid-derived SIDs written once as stored values, read beside the derived ones in a shadow pass that logs every disagreement, then switched, so no SID changes (ID4) | RID derivation from a uid | slice 2 |
| 4 | resolution in `*vfs.Filesystem` ([RFC 17 §9](rfc-17-vfs.md#9.%20Migration) slice 2), run in shadow beside today's resolver until their callers agree, then switched: squash `none`/`root`/`all`, stored `none` grants, one caller cache | the NFS share-permission resolver, the NFSv3 auth-context cache, SID share permissions, `default_permission` | slices 2, 3 |
| 5 | the authenticator behind `SignIn`: Kerberos with the PAC binding, NTLM with the MIC, re-authentication, logon events | the five-domain NTLM retry; the RPCSEC_GSS "unmapped → nobody" path | slice 4 |
| 6 | the directory client and its cache with stale grace and verified TLS; `TokenVerifier` and OpenID Connect | the resolver cache's error TTL; `allow_plaintext` | slice 4 |

## 12. Open questions

The deferrals of §2.5, §3.3, §4.3, §4.7, §5.1, §5.2, §7.2 and §7.3 are recorded at
their markers, with what would overturn each.

1. **Name case.** Whether case-insensitive uniqueness of names (§4.6) holds for
   every directory a deployment uses, or a directory with case-distinct names
   needs an exception.
2. **One machine account, several nodes.** Whether two nodes holding secure
   channels to domain controllers under one machine account invalidate each
   other's channels (§3.5) is unmeasured; if they do, pass-through needs one
   machine account per node, or one node holding the channel for all.

## Appendix A — prior art

*Non-normative.*

- **Samba's winbind** maps Windows SIDs to Unix IDs through idmap backends:
  `rid` (a range base plus the RID), `ad` (RFC 2307 attributes) and `tdb`
  (allocation, stored). §4.3 keeps the `ad` rule with allocation as its
  fallback, and writes a number once, never recomputing it. Its
  `map to guest = bad user` is the behaviour §3.6 refuses.
- **The Linux NFS server** trusts `AUTH_SYS` IDs as sent, applies `root_squash`,
  `all_squash`, `anonuid` and `anongid` per export, and with
  `rpc.mountd --manage-gids` replaces the credential's groups with the server's.
  `rpc.idmapd` and `nfsidmap` map `owner@domain` strings, refusing other
  domains, and numeric strings are used on `AUTH_SYS` by default.
- **SSSD** caches directory answers with an entry timeout and serves cached
  entries while the directory is unreachable (`offline_credentials_expiration`),
  the model for §5.3's grace. Its algorithmic ID mapping
  (`ldap_id_mapping = True`) hashes a domain SID to a slice of a range and adds
  the RID; §4.7's `sssd` source reproduces it, but refuses where SSSD
  resolves a collision in the order it meets domains, and stores the IDs it
  gives.
- **Windows** builds an access token from the PAC at sign-in, so group changes
  apply at the next sign-in, and caps a token at 1 024 SIDs, so an account in
  more groups than about 1 015 cannot sign in, where §2.5's cap sits. It maps a
  failed sign-in to no session unless the Guest account is enabled, which
  current releases disable by default.
- **MS-PAC** defines the server and KDC signatures; a file server verifies the
  server signature with its own key and may ask a domain controller to verify
  the KDC signature.

## Appendix B — where the current code differs

*Non-normative.* The code on the branch this RFC was written against.

| § | This RFC | The code today |
| --- | --- | --- |
| §2.3 | no default uid | the identity resolver defaults a user's missing uid and gid to 1000 (`pkg/adapter/identity.go`); the NFSv3 auth-context cache key had to add the SIDs because of it (`internal/adapter/nfs/v3/handlers/doc.go`) |
| §2.3, §4.4 | a RID from a counter, never from a uid | local SIDs are derived from the uid by the Samba formula, RID = 2·uid + 1000 (groups 2·gid + 1001), under a random machine SID stored as a setting (`pkg/auth/sid/mapper.go`); uid 0 maps to `S-1-5-32-544`; changing a uid changes the SID |
| §2.1 | root is a well-known principal | a claimed uid 0 is root without a user record when unsquashed (`internal/adapter/nfs/auth/share_permission.go`) |
| §4.3 | directory uids written once | foreign SIDs get a durable, never-remapped Unix ID (`models.SIDMapping`); LDAP `rid` mode sets uid = gid = RID with no range base (`pkg/identity/ldap/provider.go`) |
| §2.4, §8 | API roles grant nothing on files | the bootstrap administrator is created with uid 0 so it bypasses file permission checks (`pkg/controlplane/models/admin.go`); roles themselves are read only by API middleware |
| §6.2 | squash none, root, all; anonymous is a principal; a claimed identity squashed before its grant is read, a proven one after | five modes — `none`, `root_to_admin`, `root_to_guest`, `all_to_admin`, `all_to_guest` — with anonymous uid and gid numbers per export, default 65534 (`pkg/controlplane/models/permission.go`); squashing runs in the NFS adapter and clears SIDs; grants are resolved for the pre-squash identity |
| §4.3 | an unmapped uid is anonymous | an unknown uid is a guest granted the share's `default_permission`, or a direct SID grant matched on its uid (`internal/adapter/nfs/auth/share_permission.go`) |
| §6.4 | default access is an everyone grant | a per-share `default_permission` field; per-user grants, per-group grants and SID grants (`models.SIDSharePermission`) combined with the explicit user grant authoritative |
| §3.3 | unknown Kerberos user refused | over RPCSEC_GSS an unmapped principal acts as `nobody` (`internal/adapter/nfs/rpc/gss/framework.go`); over SMB it is refused |
| §3.4 | a PAC that fails its signature fails the sign-in | the sign-in proceeds with no SIDs (`internal/auth/kerberos/service.go`), which also drops any deny-only SIDs |
| §2.4 | machine principals minted | no machine principals; service names have their prefix stripped when `StripRealm` is set (`pkg/auth/kerberos/identity.go`) |
| §3.5 | NTLMv2 against the domain as sent; the MIC enforced | five domain spellings are tried in turn (`internal/adapter/smb/handlers/session_setup.go`); the AUTHENTICATE MIC is checked but not enforced; pass-through via NETLOGON is tried only for users not in the store (`internal/auth/netlogon`) |
| §3.5 | no NT hash with NTLM off | NT hashes are stored hex-encoded on the user record, separate from the bcrypt password hash, whatever the NTLM setting (`pkg/controlplane/models/user.go`) |
| §3.6 | anonymous only, never on failure | a session is guest when no mechanism is recognised, an NTLM message does not parse, or no user store is configured; guest sessions are on by default (`session_setup.go`); an unknown user with a store is refused |
| §4.5 | names on Kerberos, numbers on `AUTH_SYS` | owner strings are always numeric in production, since the name mapper is set only in tests (`internal/adapter/nfs/v4/attrs/encode.go`); decoding accepts any domain for a numeric string, and `nobody`, `root`, `wheel` and `nogroup` by name |
| §4.6 | `lsarpc` name lookups | `LookupSids` answers; there is no `LookupNames`; unknown SIDs give `STATUS_SOME_NOT_MAPPED`, never `NONE_MAPPED` (`internal/adapter/smb/rpc/lsarpc.go`) |
| §5.1 | an ambiguous answer refuses | an LDAP lookup matching more than one entry warns and uses the first (`pkg/identity/ldap/provider.go`) |
| §5.2 | directory cache, stale grace | one resolver cache with 5 min positive, 30 s negative and 10 s error TTLs, merged concurrent lookups, no stale-serving (`pkg/identity/cache.go`); an LDAP error fails the lookup closed |
| §5.1 | verified TLS required | `allow_plaintext` permits plain LDAP, and certificate verification may be skipped (`pkg/identity/ldap/config.go`); the bind password is stored in plain text (RFC 13 Appendix A, C5) |
| §5.4 | errors never become answers | an NLM store error authorizes the lock as anonymous (`pkg/adapter/nfs/nlm.go`) |
| §7.2 | local changes within a second | the NFSv3 auth-context cache lives 5 min and nothing invalidates it on a user change, so a disabled user keeps NFSv3 access until expiry (`share_permission.go` says so) |
| §3.2 | `ManageGIDs` | not implemented; supplementary gids are taken from the credential |
| §2.2 | names unique case-insensitively | user and group names are unique byte for byte |
