# fsfuzz — differential file-system fuzzing against a reference server

**Audience:** anyone changing a file-protocol adapter, the ACL or identity model, or the file
operations behind them, and anyone triaging a divergence the fuzzer reports.

How `fsfuzz` works and how to use it; [README.md](README.md) is the quick start. The
document is about the repository's test tooling, so it names the tools, files and Linux
interfaces it is built from. [§16](#16.%20Open%20questions) lists what is still undecided.

## Summary

**The problem.** The SMB suites DittoFS runs today (smbtorture, WPTS, the Go e2e tests) check
behaviour someone thought to write a test for. Windows ACLs, DOS attributes and byte-range
locks, and their interaction with ordinary file operations, are a space nobody enumerates by
hand: an ACE has 14 rights, 5 flags, 2 types and any trustee; a security descriptor has any
number of them in any order; and what it means depends on who asks, with which open flags,
after which earlier operation, while which lock is held by whom.

**The proposal.**

- **One Go tool, `fsfuzz`,** generates random *plans* of 12 file operations, runs each plan
  against two SMB shares joined to the same Active Directory domain — a stock **Samba** share
  on ext4 (the reference) and a **DittoFS** share — and compares every result.
- **Every step is a system call** (`open`, `pwrite`, `fallocate`, `fcntl` lock, `setxattr` of
  a security descriptor, …) on the Linux kernel's SMB client, so each flag of each call is
  under test.
- **Several users in one plan:** each domain user is a separate worker process with its own
  uid and its own SMB session on a `multiuser` mount, so "alice creates, bob reads" is two
  steps of one plan.
- **Both authentications:** a run uses NTLM or Kerberos from the AD-DC fixture, on both
  shares alike, so the users' groups reach each server through NETLOGON or through the
  ticket's PAC.
- **Same errno, same output:** a step whose errno or observed output differs between the two
  shares is a divergence, and the round fails.
- **Repeatable:** test number N is always the same plan. A plan is a pure function of its
  round number and the generator version, and every value comes from a finite list: offsets
  and lengths from powers of two, DittoFS's own size boundaries and their neighbours; names,
  users, modes and trustees from fixed sets.
- **Minimised:** a failing round is replayed, then shrunk one step at a time to the smallest
  plan that still diverges the same way, and that plan is what is reported.
- **Registered with `dt`** as suite `fs-fuzz`: nightly on a random block of rounds, with its
  SMB and NFS reference controls and the NFS DittoFS cell; the DittoFS SMB base cell stays
  off the schedule until the node serves SMB.

### Protocols and references

The tool is not SMB-specific. A plan is a list of syscalls on a mounted path, so a
**protocol** table says what one protocol can express: the operations its plans may draw,
the roots they start from, how its results compare, and the client mount options the
generator draws. A step outside a protocol's table is refused when a plan is parsed and
again when it is resolved, so an SMB-only operation (an ACE edit, a DOS attribute) can never
enter an NFS plan.

Each protocol has its own **fixture** behind one `fuzz.Backend` seam: SMB brings up an AD-DC,
a Samba member and two cifs mounts. An NFS backend exports a local filesystem
through knfsd, mounted over NFSv3 or NFSv4 (4.0, 4.1 and 4.2). The
reference and DittoFS sides always mount with the same options, and a reference run
(`--dut ref`) compares a server against a second reference server, which is the fixture's and
comparer's control.

## Start here

*Explanatory. The rules are in §1 onward; where this section and a rule differ, the rule wins.*

### In plain words

Two shops sell the same product; one is the original. To find where the copy differs you
don't read the manual: you walk into both with the same shopping list, ask for the same things
in the same order, and write down every time the two answers differ. `fsfuzz` does that with
two SMB servers. The original is Samba, the most widely deployed SMB server that is not
Windows, configured the way its documentation recommends for Windows ACLs. The copy is
DittoFS. The shopping list is a **plan**: 12 operations, each done by one of a few domain
users. The plans look random, but plan number 4242 is the same plan every time anyone asks
for it, on any machine.

Where the analogy stops: a difference is not automatically DittoFS's bug. Samba has its own
bugs and its own choices, and DittoFS deliberately differs in places
([RFC 22](../../docs/internals/rfcs/rfc-22-smb.md)). Every difference is either fixed, or written down as a known
divergence with its reason, and the list of those is part of the suite.

### The cast and the picture

The examples use the set's cast: users alice and bob, the `profiles` share over SMB. The
fixture adds carol and the domain Administrator.

```
                 ┌──────────────────────────────┐
                 │ Samba AD DC   DITTOFS.AD     │
                 │ alice bob carol Administrator│
                 └───────┬───────────────┬──────┘
             NTLM / LDAP │               │ NTLM / LDAP
       ┌─────────────────┴───┐     ┌─────┴────────────────┐
       │ Samba member        │     │ DittoFS               │
       │ [profiles] on ext4  │     │ [profiles]            │
       │ acl_xattr           │     │                       │
       └──────────┬──────────┘     └──────────┬────────────┘
                  │ SMB 2.1–3.1.1             │ SMB 2.1–3.1.1
       ┌──────────┴───────────────────────────┴────────────┐
       │ client host: two cifs mounts, multiuser,          │
       │ /mnt/ref (Samba)          /mnt/dut (DittoFS)       │
       │                                                    │
       │ fsfuzz ──► worker alice (uid 20001) ──┐           │
       │   plan    ► worker bob   (uid 20002) ──┤ syscalls  │
       │   compare ► worker carol (uid 20003) ──┤ on both   │
       │   minimise► worker admin (uid 20000) ──┘ mounts    │
       └────────────────────────────────────────────────────┘
```

### One round, end to end

Round 4242. The generator draws this plan (format in [§5.3](#5.3%20The%20plan%20file)):

```
# fsfuzz plan gen=1 round=4242 profile=sd root=open
01 alice  mkdir    d0 0755
02 alice  open     d0/f0 O_RDWR|O_CREAT|O_EXCL 0644 -> alice.h0
03 bob    stat     d0/f1
04 alice  pwrite   alice.h0 off=4096+1 len=8192 data=seq
05 alice  setacl   d0/f0 part=dacl D:P(A;;FA;;;alice)(D;;FR;;;bob)(A;;FR;;;WD)
06 carol  readdir  d0
07 alice  lock     alice.h0 kind=excl off=0 len=4096
08 bob    open     d0/f0 O_RDONLY -> bob.h0
09 bob    pread    bob.h0 off=0 len=16384
10 carol  unlink   d0/f1
11 alice  ftruncate alice.h0 len=2
12 bob    getacl   d0/f0 part=ntsd
```

1. `fsfuzz` creates `r4242-a0/` on both shares as Administrator, with the round root's
   security descriptor named in the header ([§10](#10.%20Rounds%2C%20isolation%20and%20cleanup))
   and the tree of files and directories the plan's `# tree` lines list
   ([§6.3](#6.3%20Names%3A%20the%20pool%20and%20the%20tree); this one has none), and every path
   in the plan is relative to it.
2. Step by step, the step's user's worker runs the call on `/mnt/ref/…`, then on
   `/mnt/dut/…`, and returns errno and output for each.
3. Steps 1–7 agree. Step 3 is `ENOENT` on both: a plan need not make sense, the two shares
   only have to agree on what it does.
4. Step 8: Samba answers `EACCES`, because bob's deny entry comes before Everyone's allow;
   DittoFS answers `0`. That is a divergence with signature `open:errno:EACCES/OK`, and the
   round stops ([§9.1](#9.1%20Lockstep%2C%20and%20the%20first%20divergence%20ends%20the%20round)).
5. The round is replayed twice more; it diverges the same way every time, so it is stable
   ([§11.1](#11.1%20Replay%20before%20shrinking)).
6. The minimiser removes one step at a time and keeps each removal after which the replay
   still ends in `open:errno:EACCES/OK`. What is left:

   ```
   01 alice  open     f0 O_RDWR|O_CREAT|O_EXCL 0644 -> alice.h0
   02 alice  setacl   f0 part=dacl D:P(D;;FR;;;bob)(A;;FR;;;WD)
   03 bob    open     f0 O_RDONLY -> bob.h0
   ```

   (step 2 shrank too: [§11.3](#11.3%20Shrinking%20parameters)).
7. The report carries the original plan, the minimised one, both sides' trace, and the
   one-line command that replays it. The minimised plan goes into the corpus once the bug is
   fixed, and is replayed by every run after that.

Had DittoFS let bob in, step 9 would have tested something else: alice holds an exclusive
lock on the first 4 KiB, and an SMB byte-range lock is mandatory, so bob's read of that range
must fail on both servers ([§7.5](#7.5%20Byte-range%20locks)).

### Terms

- **Reference** (`ref`): the Samba share. **Device under test** (`dut`): the DittoFS share.
- **Plan:** an ordered list of steps; **step:** one user, one operation, its parameters.
- **Round:** one plan, run once on both shares in a fresh directory, numbered from 1. Round N
  and test N are the same thing.
- **Divergence:** a step whose errno or compared output differs. **Signature:** the short
  string naming a divergence, used to tell "the same failure" from "another failure".
- **Domain:** the finite list a parameter is drawn from.
- **Worker:** the per-user process that makes the system calls.

### How this document is organised

§1–2 say what the tool is for and what it must do. §3 builds the four machines in the
picture, §4 the per-user workers. §5 and §6 are the plan and its domains, §7 every operation
with every parameter, §8 the ACL generator. §9 says what is compared and how it is
normalised, §10 how rounds are kept apart and cleaned up, §11 how a failure is minimised, §12
how it runs. §13–16 are alternatives, risks, plan and open questions.

## 1. Purpose

Find every place where an SMB client, doing ordinary file operations as ordinary domain users
under arbitrary Windows ACLs, DOS attributes and byte-range locks, sees DittoFS behave
differently from Samba — and reduce each one to a plan short enough to read.

### 1.1 Non-goals

- **Not a protocol fuzzer.** Malformed SMB2 messages, credit abuse and dialect negotiation
  belong to smbtorture, WPTS and a future wire-level fuzzer. Every request here is one the
  Linux client builds from a well-formed system call.
- **Not a crash finder first.** A server crash or hang is reported (it is a divergence, §9.5),
  but plans are shaped to reach interesting *semantics*, not to maximise code coverage.
- **Not a correctness oracle.** Samba is a reference, not the specification. Where Samba is
  wrong or DittoFS deliberately differs, the divergence is listed as known (§12.2), with its
  reason, and does not fail the suite.
- **Not Kerberos.** NFS runs against knfsd over v3, v4.0, v4.1 or v4.2 with `sec=sys`;
  NFS `sec` waits for Kerberos, and §7 stays protocol-neutral where it can be.
- **Not performance.** No timing is compared; the diagnostic round timings (§12.3) only
  size the nightly.

## 2. Requirements

| # | Requirement | Met when |
|---|---|---|
| R1 | Written in Go | `fsfuzz` and its worker are one Go binary under `test/fsfuzz/` |
| R2 | A temporary domain with a Samba reference share and DittoFS, both joined to it | §3's fixture brings all four up from nothing and tears them down; its probes (§3.6) pass before round 1 |
| R3 | Operations are low-level system calls, so each flag is tested | every operation in §7 is one system call (or one `ioctl`) with its flags as plan parameters |
| R4 | Operations run as different users within one plan | §4's workers; a plan names at least two distinct users (§5.2) |
| R5 | Same errno on both sides for every step | §9.2 |
| R6 | Same output on both sides: attributes, ACLs, DOS attributes, locks, bytes read, listings | §9.3–§9.4 |
| R7 | Repeatable: test N is always the same plan, and a run can start from any N | §5.1; `fsfuzz plan --round N` prints the same plan on any machine for a given generator version, and `fsfuzz run --from N` starts there |
| R8 | Plans of a fixed length, 12 operations | §5.2 |
| R9 | Every parameter comes from a finite domain | §6; the generator has no other source of values |
| R10 | Offsets and lengths from powers of two, DittoFS's size boundaries and their neighbours, or a sum of two | §6.4 |
| R11 | A failing round is minimised by removing one operation at a time until none can be removed | §11 |
| R12 | Random ACLs and ownership changes, compared with the reference | §7.6, §8 |
| R13 | Beyond ACLs: read, write, ranged write, truncate, punch hole, delete, mkdir, chown, setattr, DOS attributes, byte-range locks and more | §7's tables |
| R14 | Not run is never passed | §12.3, following [RFC 29](../../docs/internals/rfcs/rfc-29-test-harness.md) |

## 3. Topology

### 3.1 The domain controller

The DC is the existing AD-DC fixture image (`test/integration/ad-dc/`): Samba as an Active
Directory domain controller, realm `DITTOFS.AD`, domain `DITTOFS`. Its entrypoint already
creates alice (member of devs, nested in engineering, with RFC 2307 attributes) and bob
(engineering, without). For this suite it **MUST** also create:

- **carol**, a member of Domain Users only, without RFC 2307 attributes;
- the machine account of the Samba member (§3.2), or allow it to join with
  `net ads join` as Administrator;
- the group **fuzzers**, holding alice and carol, so a group ACE can match two of the users
  and miss the third;
- for Kerberos (§3.5): a keytab per user (alice, bob, carol, Administrator) exported to the
  shared keytab volume beside the service keytab it already exports, and a DNS record for
  each server's name, so the client asks for the service principal each server holds.

The domain's users, groups and their memberships are part of the generator's domains (§6.1,
§6.2). Changing them changes what plans mean, so they are listed in one place, the fixture,
and the generator version is bumped when they change (§5.1).

### 3.2 The Samba reference

A second container from the same image, run as a **member server** of the domain (not a DC:
the DC's own file server enforces different defaults). Its share is a directory on an ext4
filesystem, which **MUST** support `user_xattr` (the default on ext4); a loop-mounted ext4
image file is the default, so the reference never depends on the host's filesystem.

The configuration is the one Samba documents for shares whose permissions are Windows ACLs
only:

```ini
[global]
    security = ads
    realm = DITTOFS.AD
    workgroup = DITTOFS
    idmap config * : backend = tdb
    idmap config * : range = 3000-7999
    idmap config DITTOFS : backend = rid
    idmap config DITTOFS : range = 10000-999999
    server min protocol = SMB2_10
    kernel oplocks = no
    ea support = yes
    store dos attributes = yes
    map acl inherit = yes
    stat cache = no

[profiles]
    path = /srv/fuzz
    read only = no
    vfs objects = acl_xattr
    acl_xattr:ignore system acls = yes
    acl_xattr:default acl style = windows
```

Rules:

- The share's own share-level ACL **MUST** grant Everyone full control, so the only access
  decision is the file's security descriptor, as on DittoFS's side (§3.3).
- No `admin users`, `force user`, `inherit owner` or `inherit permissions`: each rewrites the
  answer the ACL would have given.
- `store dos attributes = yes` keeps every DOS attribute in an extended attribute instead of
  deriving some from the Unix mode, so all of §7.4's attributes can be set and read back.
- `stat cache = no` turns off Samba's case-insensitive real-name cache. Its entries are keyed
  by the parent directory's file id and the upper-cased name, so one cached for `F0` survives
  the round directory that held it: a later round's `d0` that reuses the inode gets `F0` back
  for a create of `f0`, and the control diverges on a listing no DittoFS run should see. With
  the cache off Samba still resolves a name case-insensitively, by scanning the directory.
- `server min protocol = SMB2_10` is the lowest dialect RFC 22 has the node serve, so a round
  can draw `vers=2.1`, `3.0` or `3.02` as well as the default `3.1.1`; a client offering 2.0.2
  or SMB1 is refused, as by RFC 22's dialect set.
- Any setting added later is a change to the reference and **MUST** say in a comment beside it
  which divergence it was added for.

### 3.3 The DittoFS side, and its control

The DittoFS side is built from the checkout under test, as the user, by `dt` into `{bin}`
([RFC 29 §3](../../docs/internals/rfcs/rfc-29-test-harness.md#Getting%20%60dt%60): root never runs `go build`).
While the node serves no SMB, the SMB side is reported not run; the nightly NFS DittoFS
cell runs on generator 6, whose v4 epochs draw NFS 4.0/4.1 on a v3 base; generator 10, not
yet in the nightly, also draws v4.2 and widens the NFS value domains and operations. A
DittoFS v4 mount failure is graded not run.

So that the fixture and the comparer can be tested before that, `--dut ref` runs the
reference server against a second, independent reference server: the same image, its own
NetBIOS name, address and container, with the same share name and ACLs. Both are joined to
the same domain. A divergence in that control is a bug in this fixture or the comparer, not
in DittoFS.

When the node serves SMB, the second server is replaced by the DittoFS share: one share,
`profiles`, granting Domain Users read-write so the share ceiling never decides, over the
fixture's profile. It resolves identities through the DC over LDAP, the same way the
reference's idmap does for users with RFC 2307 attributes and by RID otherwise.

### 3.4 The client host

The client host mounts both shares with the kernel's SMB client, and runs `fsfuzz` and its
workers. It **MUST** be a Linux machine (or VM) of its own, not a container: the kernel
client's credential keys and its idmap upcalls run in the host's initial namespaces, so a
container cannot give each worker its own session.

Both shares **MUST** be mounted with the same options, and the options are part of the suite
(a different option is a different test):

| Option | Why |
|---|---|
| `vers=3.1.1` | the default dialect; from generator 3 a round may draw `2.1`, `3.0` or `3.02` instead |
| `multiuser` | each worker's uid picks its own SMB session (§4.2) |
| `sec=ntlmssp` or `sec=krb5` | the run's authentication (§3.5) |
| `noperm` | the client does no permission check of its own: every `EACCES` comes from the server |
| `cache=none` | no page cache: every read and write reaches the server (a round that drew another `cache` says so in its header) |
| `actimeo=0` | no attribute cache: every `stat` reaches the server |
| `nolease`, `nohandlecache` | no leases or cached handles, so one user's open never changes what the next step sees through client-side caching (unless the round drew them off) |
| `rsize=1048576`, `wsize=1048576` | the client splits I/O into the same requests for both servers, whatever each advertises; 1 MiB is DittoFS's advertised maximum |
| `serverino` | inode numbers from the server, so hard links are visible (compared as relations, §9.4) |
| `nosharesock` | each mount its own connection, so one server's reconnect never stalls the other |
| `soft`, `echo_interval=10` | a hung server becomes an error instead of an unkillable process (§9.5) |
| `cifsacl` | the `posix` profile only (below) |

`nobrl` is **not** set: byte-range locks must reach the server (§7.5). Root mounts both shares
with Administrator's credentials, so the mount's own session — the one the passthrough ioctl
uses (§7.2) — is admin's.

**Generator version 2 draws deviations from this set; version 3 adds the SMB dialect,
version 4 the client-side symlink and special-file encodings, and version 6 the NFS
version (version 9 adds 4.2 to it).** A round may change up to three
of the options above whose effect is on the client's transport, caching, negotiated
dialect or version, or the encoding in which it stores a symlink or special file — `cache`,
`actimeo`, `nolease`, `nohandlecache`, `rsize`, `wsize`, `seal` for SMB, with `vers` from
version 3 and `mfsymlinks`/`sfu` from version 4; `ac`, `lookupcache`, `sync`, `rsize`,
`wsize`, `timeo`, `nconnect`, `cto` for NFS, with NFS `vers` from version 6, `retrans`,
`actimeo`, `acreg`, `acdir` from version 7 and `rdirplus` (`yes` default, `no` renders
`nordirplus`) from version 10 — and the plan's
header prints
them (`mount-options=...`). From version 8 the server-side `squash` setting (`none`, `root`,
`all`) is carried in the same table and counts toward that three. Both shares **MUST** still mount with the same set, so a
divergence is the server's and not the client's; a combination the reference refuses is not
run, and the DUT refusing what the reference accepted is a divergence signed `mount:refused`
(SMB only: its fixture can tell a live DUT from a dead one; the NFS fixture cannot, so an
NFS DUT mount failure stays not run). A `mount:refused` known entry must name the option set
with `where` (§12.2). A run remounts only
when the set changes, and consecutive rounds share a set for `MountEpoch` rounds (§5.1), so
the nightly pays a remount per epoch rather than per round; an NFS round with squash other
than `none` also remounts around its plan steps (twice per squashed round).

Options that would make the **client decide a step's result** — locks, permission checks —
are not drawable, with a `decision:` each in `fuzz/protocol.go`. A drawn **caching** option
(`cache`, `actimeo`, `ac`, `acreg`, `acdir`, `nolease`, `nohandlecache`, `lookupcache`, `cto`) does not decide a
result; it changes *when* the client asks the server. Both shares use the same client, so a
caching epoch still compares the servers, but a step whose answer can be served from the
cache exercises less of the server than the same step under `cache=none`/`noac`. The plan's
header names the options of every such round, and the coverage table of §12.3 counts them,
so it is visible which rounds were revalidation-heavy and which were not. The SMB dialect is
drawn from generator 3 among 2.1, 3.0 and 3.02; 3.1.1 stays the default. `seal` needs SMB3,
so it is not drawn with 2.1: when a set drew `seal` before `vers=2.1`, the re-check drops
`seal`, so the set can hold fewer than three deviations. 2.0.2 is not drawn because the
reference and RFC 22 both refuse it. Not drawable:

- SMB `unix`/`posix` and `nounix`: RFC 22 §12.2 has the node not offer the SMB 3.1.1 POSIX
  extensions, so a `unix` mount is refused at mount time (and RFC 29 R10 grades such an
  epoch not run); `nounix` is the SMB2+ default and changes nothing.
- SMB `nobrl`, NFS `nolock` and `local_lock`: a mount that locks locally compares two local
  lock managers, not the servers (§7.5).
- SMB `noperm` and `multiuser`: `multiuser` implies `noperm`, and the fixed set relies on
  every `EACCES` coming from the server.
- `sec`, `cifsacl`, `serverino`, `nosharesock`, `soft`: fixed by the fixture, the profile, or
  the inode and hung-server rules (§9.4, §9.5). NFS `sec` waits for Kerberos (v1.1). NFS
  `vers` is drawn from generator 6 with 3 as the default and 4.0/4.1 as deviations, from
  generator 9 also 4.2, and generator 10 widens the NFS value domains and adds operations; the matrix value is the
  base version, and a generator 6+ run requires
  `--vers 3` (an older generator still runs on `--vers 4.x`).
- NFS `proto=udp`: DittoFS serves NFS and MOUNT over TCP only (RFC 21 §2.2), the reference
  runs with `--no-udp`, and many kernel clients disable NFS-over-UDP, so every UDP epoch
  would be not run. NFS `hard`: a hard mount to a dead server hangs unmount and teardown,
  and the hung-server rule depends on `soft`; `timeo` is drawn regardless. NFS
  `noresvport` is refused by the `secure` exports and `noacl` only affects NFSACL, which
  DittoFS does not serve.
- NFS `actimeo`/`acreg`/`acdir` are drawn only with `ac=yes`; `actimeo` is never drawn with
  `acreg` or `acdir` (which may appear together). The squash mode's anonymous id is the
  default anonymous principal 65534 on both servers (RFC 18 §2.1); a non-default
  anonuid/anongid is not drawable because the export-policy wire carries no anonymous
  principal. knfsd's root_squash keeps root's supplementary groups while DittoFS replaces
  the principal and drops them (RFC 18 §6.2); no round root or chown target uses the
  fixture's extra group 21000 today, so that difference stays out of reach.

**Two profiles**, chosen per run:

- **`sd`** (default): no `cifsacl`. Ownership and permissions are read and written only as
  security descriptors (§7.6). `stat`'s uid, gid and permission bits are made up by the
  client from mount options, so they are not compared. Needs nothing on the client but
  `cifs-utils` and `keyutils`.
- **`posix`**: `cifsacl` on both mounts, and the client host joined to the domain with
  winbind (`idmap config DITTOFS : backend = rid`, the reference's mapping) so the client's
  `cifs.idmap` upcall maps SIDs to uids. Adds `chown`, `chmod` and the uid, gid and mode of
  `stat` to the compared surface, because the client then translates them into security
  descriptor changes and back.

### 3.5 Authentication: NTLM and Kerberos

A run uses one of two authentications, on both mounts alike; it is a dimension of the run, like
the profile, and every combination is valid (`ntlm`/`krb5` × `sd`/`posix`):

- **`ntlm`** (`sec=ntlmssp`): the reference checks the user's response against the DC as a
  member server does; DittoFS passes it through to the DC over NETLOGON. Group SIDs come from
  the NETLOGON answer on both.
- **`krb5`** (`sec=krb5`): each worker holds a ticket from the AD-DC fixture's KDC, and the
  client's `cifs.upcall` asks for a service ticket per server. The reference decrypts it with
  its machine account's keys, made by its domain join (`cifs/<reference name>`); the DittoFS
  backend, once written, with a service keytab for `cifs/dittofs.dittofs.ad`. Group SIDs come
  from the ticket's PAC on both. This fixture does not yet provision that keytab or that
  name; the reference control has no DittoFS side to decrypt with it.

The two reach the user's groups through different code in DittoFS, so a plan that passes under
one and diverges under the other points at identity, not at the file operation. Kerberos
needs the client to name each server by the name its principal carries, so the mounts use the
DNS names of §3.1, never an address.

`cifs.upcall`, which gets the service tickets, reads only the host's own `/etc/krb5.conf` and
looks the calling uid up in the password database before it reads that uid's credential
cache. Under `krb5` the fixture therefore changes the client host, and `fixture down` undoes
each change: it backs up and replaces `/etc/krb5.conf` for the fixture (the original is
`krb5.conf.orig` with its mode in `krb5.conf.orig.mode` in the fixture state directory until
`fixture down` restores it; a host with none gets `created-krb5.conf`), adds the
servers' names in a marked block of `/etc/hosts`, and creates a system user per worker uid. Each worker's
ticket comes from its keytab through the domain controller's own `kinit`, so the client needs
no Kerberos tools of its own; a credential cache is portable and is copied to the worker's.

### 3.6 Probes before round 1

The fixture **MUST** check, before any round, and stop with "not run" if any check fails:

1. each of alice, bob, carol and Administrator has a working session on both mounts (each
   worker creates and removes a file in a probe directory);
2. on the reference, alice cannot read a file whose DACL denies her read even though its mode
   would allow it, and bob can read one whose DACL allows him — that is what proves
   `ignore system acls` and `noperm` took effect. DittoFS is not probed for it: the mount
   options are the same for both, so a DittoFS that lets alice in is a divergence for the
   rounds to find, not a broken fixture;
3. a `getxattr("system.cifs_ntsd")` on the probe directory returns a parseable descriptor on
   both sides (not `ntsd_full`: reading a SACL is under test, and DittoFS refuses it today,
   §7.6);
4. an exclusive lock taken by alice makes bob's write over it fail on both shares — that is
   what proves the server enforces locks (§7.5). The probe writes rather than taking a
   conflicting lock, which the client refuses itself, and rather than reading, which Samba's
   default `strict locking = auto` does not check under a read oplock;
5. setting `HIDDEN` through `user.cifs.dosattrib` reads back on both shares — that is what
   proves the client can set DOS attributes (§7.4);
6. in the `posix` profile, `getpwnam("DITTOFS\\alice")` on the client resolves, and
   `stat` of alice's probe file reports her uid on both mounts;
7. under `krb5`, after check 1 every worker's credential cache holds a `cifs/` service ticket
   for each of the two servers — that is what proves no session fell back to NTLM;
8. on the reference, admin can read the probe directory's SACL — that is what proves the
   privilege grant of §7.6 took effect. DittoFS is not probed for it: there it is a finding.

A member server's users and ACLs settle just after it starts, so a probe check that fails on
a **reference** side is retried for a bounded time, with fresh sessions over remounted shares.
A **DittoFS** side's answer is never retried: there it is the difference the rounds exist to
find. A check that still fails is the fixture's answer, and the run is not run.

## 4. Running as different users: workers

### 4.1 One process per user

`fsfuzz` runs as root and starts one **worker** per user: the same binary re-executed with a
hidden `worker` subcommand, with `SysProcAttr.Credential` set to that user's uid, gid and
supplementary groups. All system calls of a step run in its user's worker. The orchestrator
makes none itself.

A process, not a thread, because:

- the kernel client picks the SMB session from the calling task's fsuid and finds its
  password in that uid's keyring; a credential that is not the whole process's is a
  credential some Go runtime thread will not have;
- the Go runtime applies `setuid` to every thread of the process, so one process cannot be
  two users at once;
- a worker stuck in a system call, or killed, takes only its own user with it.

### 4.2 Credentials

In the `sd` profile the workers' uids are local and fixed — admin 20000, alice 20001,
bob 20002, carol 20003 — because the kernel client uses the uid only to pick the session. In
the `posix` profile they are the uids winbind maps the domain users to, so the client's
translation of ownership agrees with the worker's identity. Every worker uid and gid is in
`1..0xFFFFFFFE`: 0 is root, and both ends of the range are refused before a worker starts.
The NFS fixture's admin runs as uid 0 on purpose under `no_root_squash`; in a squashed
round admin's plan steps act as the anonymous principal (under `root`) or every actor does
(under `all`), while setup and cleanup stay unsquashed.

At start, each worker joins an anonymous session keyring and adds its own NTLM credential
there (`add_key` of type `logon`, description `cifs:d:<domain>`, payload `<account>:<password>`),
and pins itself to that OS thread so every request sees the keyring. Its first call on each
mount then opens its session. Kerberos (`sec=krb5`) instead gives each worker a credential cache from the user's
keytab, exported by the DC fixture (§3.1): the worker runs `kinit -k` into its own cache,
`FILE:/tmp/krb5cc_<uid>`, which is where `cifs.upcall` looks for the calling uid's tickets.
Root does the same as Administrator before mounting. A worker renews its ticket when it starts
a round with less than an hour left, so a long run never sees an expiry mid-round.

### 4.3 The worker protocol

The orchestrator and a worker exchange one JSON object per line over the worker's standard
input and output:

```go
type Request struct {
    Step   int             // 1-based, for the trace
    Side   string          // "ref" or "dut"
    Op     string          // §7's name
    Args   json.RawMessage // the op's parameters, already resolved to paths and fds
}

type Reply struct {
    Errno  int             // 0 on success; the raw errno otherwise
    Out    json.RawMessage // the op's output (§9.3), absent on error
    Took   time.Duration   // recorded, never compared
}
```

A worker keeps its own open files in a table of **handle slots** keyed by (side, slot name);
§5.4 says how slots are named in plans. A step that names a slot nobody opened gets `EBADF`,
on both sides, from the worker itself — a consistent answer, not an error of the tool.

Each request has a deadline (default 30 s). A worker that misses it is killed and restarted,
the step is recorded as a timeout, and the round ends (§9.5).

## 5. The plan

### 5.1 The round number is the seed

A plan is a pure function of two values:

- the **round number** `N`, from 1 upwards;
- the **generator version** `gen`, an integer constant in the code.

The random source is PCG (`math/rand/v2`'s `PCG`) seeded with `(N, 0x534D4246555A5A31)`; the
second word is a fixed constant and never changes. There is no other seed for the plan: test 1
is test 1 for everyone, and `fsfuzz run --from N --count M` runs tests N to N+M−1. The mount
options of version 2 and later come from a second stream, below. The generator
**MUST** read only `Uint64` from the source and derive every draw with its own helpers
(uniform below `n` by rejection, weighted choice, subset), because the convenience methods of
`rand.Rand` are not promised to return the same values across Go releases, while PCG's output
for a seed is fixed by its algorithm.

**A generator version is frozen once released.** Anything that would make round N produce a
different plan — a new operation, a changed weight, a new domain value, a changed fixture
cast (§3.1) — is made in a new version, never in a released one. The old version stays in the
code and runnable with `--gen`; the default is the newest. So "test 4242 of version 1" names
one plan forever, and a report always states both numbers.

> frozen version 1 keeps its own drawing code. Version 2 does not copy it: `genV2` calls
> `genV1` and adds the mount option draw. A hash test pins the mounted sets and their names,
> values, weights and `Needs`; the fixed base each fixture renders over is pinned by the
> fixture's own mount-string tests. Version 3 extends the shared option table behind `Since`
> instead of copying it, so the tables stay shared as versions grow.

**Version 2** draws the steps and tree through version 1's code unchanged and adds the
client mount options (§3.4). The options come from their own PCG stream, seeded with
`(N / MountEpoch, mountSalt)`, so drawing them never moves a step and every round in one
epoch mounts with the same set. `MountEpoch` is part of version 2 and is frozen with it:
changing it moves every pinned hash from version 2 onward, so a different value needs a new
generator version whose draw path uses its own epoch. Generators 2 through 10 keep 10: a
clean 300-round generator-5 `--dut ref` measurement on ditto (job 1298, 2026-12-21) found
a remount hook of 31 ms (SMB ntlm), 120 ms (SMB krb5) and 56 ms (NFSv3), so an epoch of 10
adds only a small fraction of the round cost (§12.3).

**Version 3** draws the steps and tree through version 1's code unchanged and adds the SMB
dialect to the shared mount-option table (§3.4). The new option carries `Since: 3` in the shared
table, so version 2 filters it out and its pinned hash stays unchanged. A later option group
that must skip a released version extends that field rather than copying the table, which is
why there are no per-version copies to maintain. A new entry only moves the hash of the
generators at or above its `Since`; changing an existing entry's weight or value moves every
generator that draws it, and the pins catch that.

**Version 4** adds `symlink`, `readlink` and `mknod` to the shared operation table and draws
them only under the mount option that carries each to the server: the two link operations
need `mfsymlinks=yes`, the node needs `sfu=yes`. Both are `Since: 4` options in the shared
table, so versions 2 and 3 do not draw them and their pins stay unchanged. The gated
operations are appended to the drawable set only when the options serve them; where neither
gate is drawn, version 4's steps are version 1's, so a difference is attributable to the
mount. The header, the parser and the minimiser all hold a plan to the same rule: a step
whose gate is absent is not a plan this version could have drawn.

**Version 5** draws the same three operations for NFS without a mount gate: they reach the
server directly on v3 (on v4 SYMLINK and MKNOD are made by CREATE, READLINK its own operation). Version 5 plans draw no NFS version (the default fixture is v3); version 6 draws v4.0/4.1 and version 9 adds v4.2. NFS
has its own node-type domain, `fifo`, `sock`, `chr` and `blk`; `chr` and `blk` are drawn only as
`admin`, with device number 0:0 (§6.10). SMB steps are unchanged from version 4, and versions
1–4 keep their pinned plans; every NFS open is bounded from version 5's runner on, including
replays of older NFS plans (§7.1).

**Version 6** adds the NFS `vers` option (`Since: 6`, default 3, values 3/4.0/4.1; the
default is not drawn, so plans carry 4.0 or 4.1). The
fixture serves every version it can on each start, and a round remounts both sides at the
version its effective set names; v4 epochs are selected by the plan, not by `fixture up
--vers`. A generator 6+ run requires the `--vers 3` base so a plan without a drawn version
cannot replay differently; generator 5 and earlier keep their plans and pins. SMB steps and option
draws are unchanged from version 5; only the header's gen changes. A DittoFS v4 mount
failure is graded not run (the NFS fixture cannot tell a refusal from liveness), so the
coverage table's not-run count must be watched. The nightly NFS cells run `--gen 6`; see §12.3.

**Version 7** adds the remaining NFS client options (`retrans`, `actimeo`, `acreg`,
`acdir`), `Since: 7` in the shared table; SMB plans are unchanged. **Version 8** adds the
server-side `squash` option (`none`, `root`, `all`) and, when squash is `all`, limits NFS
rounds to the `open`/`sticky` roots because every actor acts as anonymous and an alice-owned
`shared`/`private` root cannot be exercised meaningfully; under `root` only admin is squashed
and all roots stay drawable. A squashed round mounts and builds its tree unsquashed,
remounts with the squash mode for the plan steps, then restores the fixed mode for the
sweep and cleanup; a cell running a generator that draws squash pays two extra remounts in
those rounds (the current nightly runs `--gen 6`, which does not draw squash). The knfsd export and
the DittoFS share are switched together; the DittoFS side uses the fixture's `{squash}`
helper.

**Version 9** adds NFSv4.2 to the `vers` domain (`{V: "4.2", Since: 9}`) and draws the
v4.2-only NFS operations `fallocate` 6, `setxattr` 3, `getxattr` 2, `listxattr` 2,
`removexattr` 2 and `ficlone_range` 2 as `GatedOp`s (`Since: 9`, `Needs: vers == "4.2"`).
`lseek` and `copy_file_range` stay fixed operations; on a v4.2 mount the client sends them as
SEEK and COPY, and `pread` may use READ_PLUS. Where an epoch's effective options do not name
vers=4.2, the drawn steps are version 8's and NFSv3 plans are unchanged; SMB steps and
options are unchanged apart from the header's gen. Adding the 4.2 value can move an epoch
among 4.0, 4.1 and 4.2, but only a 4.2 epoch draws the new operations. On the DittoFS cell a
v4.2 round that draws the ALLOCATE modes (0 or ZERO_RANGE), a successful
`ficlone_range`, or a `setxattr` too large for the ext4 reference can end early at the known
`fallocate:errno:allocate`, `ficlone_range:errno:noreflink` or `setxattr:errno:enospc`
divergence; that is §9.1's round-ending rule. Tree setup fsyncs each file's content before
setting its fixed time, adding one fsync per non-empty tree file to every round. Because the client may disable an operation on
the mount after a NOTSUPP, an epoch's later rounds can answer differently from a single
replayed round.

**Version 10** is version 9 plus the widened NFS value domains: its points add `2^31`, `2^32`
and `off.max` (2^63−1, in offset-like arguments including `truncate`'s length, paired with
`-1` when summed so no expression overflows); NFS tree files may start with a leading hole
(`off=`, probability 0.25, up to 4 MiB plus a second term); the pool adds a directory case
variant `D0`, non-UTF-8 names `X8` (0xE9) and `XFF`, the decomposed `ENFD`, and the 255-byte
multi-byte `L255M`; the wide directory may hold 5000 entries; the steps add `access`,
`pathconf`, `readdirplus`, `opendir` and `getdents`, and the NFS client mount option
`rdirplus` (`yes` default heuristic, `no` renders `nordirplus`). SMB plans are unchanged from
version 9, and the nightly does not run generator 10 until a timing run fits.

### 5.2 Shape

- A plan has **12 steps**.
- Each step draws its **user** from §6.1 by weight, and its **operation** from §7 by weight.
- A plan **MUST** name at least two distinct users. If the 12 draws picked one, the generator
  redraws the user of the last step from the others; from generator 5, if the last step is an
  admin-only `chr` or `blk` mknod, it becomes a `fifo` before the redraw so the plan stays
  valid. (A rule, not a retry loop: the draw stays a function of the round number.)
- The round root's descriptor (§10) is drawn first and written in the plan's header; the
  tree (§6.3) is drawn next and written as the header's `# tree` lines.
- Operations are drawn without regard to whether they make sense: reading before creating,
  closing twice, removing a directory that was never made, unlocking what was never locked.
  The only bias is §5.4's.

### 5.3 The plan file

A plan is a text file, one step per line, so a human can read, edit and replay it:

```
# fsfuzz plan gen=2 round=4242 root=open mount-options=cache=strict,rsize=4096
# tree dir d0
<nn> <user> <op> <positional args...> [key=value ...] [-> <slot>]
```

- Paths are relative to the round's directory and drawn from §6.3's pool.
- `# tree dir <path> [fill=<n>]` and `# tree file <path> len=<size> data=<pattern>` lines,
  after the header and parents before children, are what exists before step 1 (§6.3).
- Flags are written symbolically (`O_RDWR|O_CREAT`), modes in octal, offsets and lengths as
  the expression they were drawn as (`4096+1`, `chunk.max-1`), security descriptors as SDDL
  with trustees by their fixture names (§8.3), DOS attributes by name (`HIDDEN|SYSTEM`), data
  as a pattern name (§6.6).
- `-> alice.h0` names the slot an `open` fills; handle operations name a slot as their first
  argument.

`fsfuzz run --plan FILE` runs a plan file; `fsfuzz plan --round N` prints round N's plan
without running it. Both read and write the same format, so a minimised plan, a hand-written
regression and a generated plan are interchangeable.

### 5.4 The biases: reuse what the plan already named

Without a bias, most handle operations would hit an empty slot, most path operations a name
nothing created, and most locks a range no read or write touches. The generator therefore
keeps a **symbolic history** of the plan so far — which (user, slot) pairs an earlier step
opened, which paths an earlier step named, which ranges an earlier step locked, which paths a
namespace step changed — and never a model of results (it does not know whether the open or
the lock succeeded). It knows the tree (§6.3), because the tree is in the plan:

- a handle operation picks, with probability 0.85, a (user, slot) pair an earlier `open`
  named, and runs as that user; otherwise any user and any of that user's slots `h0`–`h3`;
- a path argument picks, with probability 0.5, a path an earlier step named; otherwise a pool
  name: one the tree created with probability 0.7, one it did not otherwise, so a creation, a
  rename or a link also meets names that are free. An operation meant for one kind of object
  (`mkdir`, `rmdir`, `readdir` a directory; `open`, `truncate`, `unlink`, `link` a file) draws
  a pool name of that kind with probability 0.8;
- an operation that reads attributes, a listing or a descriptor (`stat`, `lstat`,
  `getdosattr`, `getbtime`, `listxattr`, `getacl`, `readdir`) picks, with probability 0.5, a
  path an earlier namespace step changed: a rename's source and target, their parents and the
  pool names that moved with it; a link's names; what an `unlink`, a `mkdir`, an `rmdir` or a
  creating `open` touched, and its parent. So what a rename did to the objects around it is
  looked at, and §9.4 compares their attributes against what they were before;
- `rename` and `link` draw their two names together, §7.3;
- `unlink` picks, with probability 0.3, a file an earlier step opened;
- `getacl` picks, with probability 0.5, a path an earlier step wrote a descriptor on
  (`setacl`, `setowner`, an ACE edit), and is then made, with probability 0.7, by a user other
  than the writer if the draw named the writer: whether the descriptor just written lets
  someone else read it is the test. An ACE edit picks such a path with probability 0.5, so
  entries are added to and taken from lists the plan built as well as inherited ones;
- `readdir`, `readdirplus` and `opendir` pick, with probability 0.3, the wide directory when
  the tree filled it; `readdirplus` and `getdents` are NFS generator 10 operations, and
  `getdents` picks an open directory slot with probability 0.9; `close` and `fstat` may pick
  any open slot, including a directory handle, while other handle operations pick file slots;
- a data, truncate or lock operation on a file some earlier step locked picks, with
  probability 0.5, an offset and length that overlap that lock: the same range, a range
  starting inside it, or one ending inside it;
- a `pread` on a file an earlier `pwrite` or `fallocate` named, by any user, starts with
  probability 0.6 where one of those ranges starts, one byte into it, or at its last byte, and
  reads that range's length or a fresh one, so reads land on written data rather than mostly on
  holes and past the end of the file. NFS generator 10 also draws one byte before the range
  (one of five cases) to straddle a leading hole.

- a handle operation drawn before any step of the plan opened a slot becomes an `open`, with
  probability 0.8; `getdents` becomes `opendir` instead when no directory slot is open
  (always from generator 10).

Every probability here is a generator constant (part of `gen`), not a setting.

## 6. Domains

Every parameter of every operation is drawn from one of these lists. A list is part of the
generator version (§5.1).

### 6.1 Users

| Name | Account | Groups | Weight |
|---|---|---|---|
| `alice` | `DITTOFS\alice` | Domain Users, devs, engineering, fuzzers | 35 |
| `bob` | `DITTOFS\bob` | Domain Users, engineering | 30 |
| `carol` | `DITTOFS\carol` | Domain Users, fuzzers | 20 |
| `admin` | `DITTOFS\Administrator` | Domain Admins, Domain Users, Administrators | 15 |

### 6.2 Trustees

Who an ACE or an owner may name. Each is written in plans by its name — the SDDL alias where
SDDL has one — and translated to its SID when the descriptor is built:

| Name | SID | Why it is in the list |
|---|---|---|
| `alice`, `bob`, `carol`, `Administrator` | domain user SIDs | the users who act |
| `devs`, `engineering`, `fuzzers` | domain group SIDs | nested and flat group membership |
| `DU` (Domain Users), `DA` (Domain Admins) | `<domain>-513`, `-512` | every user / only admin |
| `WD` (Everyone) | `S-1-1-0` | |
| `AU` (Authenticated Users) | `S-1-5-11` | |
| `CO` (Creator Owner), `CG` (Creator Group) | `S-1-3-0`, `S-1-3-1` | replaced on inheritance |
| `OW` (Owner Rights) | `S-1-3-4` | restricts the owner's implicit rights |
| `BA` (Administrators), `BU` (Users) | `S-1-5-32-544`, `-545` | builtin groups, mapped differently by each server |
| `SY` (System) | `S-1-5-18` | |
| `ghost` | `<domain>-99999` | a well-formed SID nobody holds: setting it as owner or in an ACE must fail or succeed the same way on both |
| `unix-1000` | `S-1-22-1-1000` | Samba's unmapped-uid SID form, which DittoFS must at least store |

### 6.3 Names: the pool and the tree

A round names objects from a fixed **pool** of paths, so a plan revisits the same few objects,
and starts with a **tree**: the part of the pool admin creates before step 1. The rest of the
pool is free names, for a step to create, or to rename or link onto.

**The pool** has three directory levels with the same names at every level, so renaming a
directory to another name at its depth carries every name below it onto another pool name, and
later steps can still reach what moved:

- directories `d0`, `d1` at the top, in each of them, and in each of those: 14 directories,
  `d0/d1/d0` the deepest (plus the NFS generator-10 top-level `D0`);
- files `f0`, `f1` at the top and in every directory: 30 files, `d1/d0/d1/f1` the deepest;
- case: `F0`, `d0/F0`, `d1/F0` (each share's case rule decides whether these are new names,
  [RFC 22 §12.2](../../docs/internals/rfcs/rfc-22-smb.md#12.2%20Case)). Only files have case
  aliases on SMB; NFS generator 10 adds the directory case variant `D0`, and a rename changes
  the case of a file's name only: when a case-insensitive server
  gives a second name of a directory the first one's file id, the client turns server inode
  numbers off for the whole mount, and §9.4's inode relation then compares nothing;
- awkward but legal on both: `a b` (space), `é` (NFC), `É` (case of a non-ASCII letter),
  `.hidden`;
- long: a 255-byte name (`l` repeated);
- NFS generator 10 adds: raw-byte names `X8` (0xE9) and `XFF`
  (0xFF), the decomposed `ENFD` (`e` plus U+0301), and a 255-byte multi-byte name `L255M`
  (127 `é` and `a`); their plan tokens stay ASCII and `ExpandPath` builds the bytes, carried
  across the worker protocol as raw bytes;
- the wide directory `w`, with `w/e0`, `w/e1` and `w/new`; its filler entries
  `x0000`, `x0001`, … reserve the `x` plus four digits shape for §9.1's sweep,
  so a plan naming one, whatever its case, is refused.

Names the client rewrites or refuses before the server sees them — a trailing dot or space,
a component over 255 bytes, characters SMB reserves — are not drawn: they test the client.
The symbolic tokens `L255`, `L255M`, `ENFD`, `X8` and `XFF` are reserved and expanded by
`ExpandPath`; `ParsePlan` refuses `L255M`, `ENFD`, `X8` and `XFF` outside an NFS generator 10 plan.

**The tree** is drawn per round, parents before children: a top-level directory exists with
probability 0.85, a deeper one with 0.7, each if its parent does; a file with 0.55; `a b`, `é`,
`.hidden` and the long name with 0.3. The SMB case aliases and `w/new` are never created,
since the first would collide with what they alias and the second is the wide directory's
free name; NFS generator 10's `D0` is a distinct directory name and may be created. A
file's length is 0 with probability 0.2, a §6.4 size up to `2^21` otherwise, and with
probability 0.05 any write length; its content is a §6.6 pattern, written as step `100+k` for
the tree's `k`-th object, so no two objects and no plan step share bytes.

**The wide directory** holds `fill` entries `x0000`, `x0001`, … that no step names: 0 with
probability 0.6, 128 with 0.2, 600 with 0.15, 1500 with 0.05; NFS generator 10 adds 5000 with
probability about 0.005 (weight 0.5 against the others' 100). They exist so a listing spans
several `QUERY_DIRECTORY` responses, and a creation, removal or rename among them is followed by
a listing that has to resume correctly. With `fill=0` the directory exists with probability
0.3, empty.

The tree's setup, §10, gives every object fixed times, so a step's first look at a tree object
compares exact values (§9.4).

### 6.4 Offsets and lengths

Values are drawn from named **points**. The generic points:

| Point | Value | Note |
|---|---|---|
| `0`, `1`, `2` | 0, 1, 2 | |
| `4096` | 4 KiB | one page and the reference's ext4 block |
| `2^13`, `2^14`, `2^15` | 8 KiB, 16 KiB, 32 KiB | |
| `2^20`, `2^21` | 1 MiB, 2 MiB | `2^20` is the fixed mount's `rsize`/`wsize` (§3.4), so the largest single SMB request unless the round drew a smaller I/O size |

DittoFS's own size boundaries:

| Point | Value at generator version 1 | What changes at that size |
|---|---|---|
| `smb.io` | 1 MiB | the largest read or write DittoFS advertises; a write past it is split by the client, and each piece is one journal record |
| `chunk.min` | 1 MiB | the chunker's smallest chunk, except the last of a stretch |
| `chunk.avg` | 4 MiB | where the chunker's boundary mask changes |
| `chunk.max` | 16 MiB | the chunker's largest chunk; a cut is forced here |
| `carve.block` | 4 MiB | the journal's carve block: content is offered to the carver in pieces of this size |
| `block` | 8 MiB | the block size of the block store |
| `rfc2.min`, `rfc2.target`, `rfc2.max` | 64 KiB, 256 KiB, 1 MiB | the chunk bounds [RFC 2](../../docs/internals/rfcs/rfc-2-carver.md) specifies, which the code is moving to |

No point has its neighbours as points of its own. A value is one point (probability 0.5) or the
sum of two (0.5), and the second term of a sum is `1` or `-1` with probability 0.25 each, so
`4096-1`, `block+1` and `2^20+2^13` are all reachable and every point is met as often at its
neighbours as on itself. `-1` is only ever a second term, and `0` is never summed, so a value is
never negative. The boundaries are the defaults of the build when
the generator version was released; the fixture runs DittoFS with default sizes (§3.3), and a
change of a default is a new generator version (§5.1), so a plan never silently tests a
boundary that has moved.

NFS generator 10 adds points `2^31`, `2^32` and `off.max` (2^63−1); `off.max` is drawn for
offset-like arguments, including `truncate`'s length, and may pair only with `-1` so no sum
overflows; `EvalSize` rejects overflow. NFS generator 10 tree files may
also draw a leading hole with `# tree file ... off=<size>`, and `pread` may straddle the hole
boundary. **Offsets** use every point, so a file can reach 32 MiB or, on NFS gen 10, 63-bit
offsets, written sparsely. **Lengths** of
`pread`, `pwrite`, `write`, `copy_file_range` and `fallocate` use only points up to `block`
(and sums up to 16 MiB), and points above 4 MiB are drawn with weight 0.1 of the others, so a
round writes at most a few tens of MiB on each side. The journal's segment size (256 MiB) is
left out: crossing it needs files too large for a round.

### 6.5 Modes

`0000`, `0400`, `0444`, `0600`, `0640`, `0644`, `0700`, `0750`, `0755`, `0777`. In the `sd`
profile a mode reaches the server only through `open`'s create and `mkdir`, where the client
uses it at most for the read-only attribute; in the `posix` profile it becomes a DACL.

### 6.6 Data

A write's bytes are a **pattern**, so a plan never stores data and a read can be checked
without remembering what was written:

| Pattern | Byte `i` of the buffer written by step `s` |
|---|---|
| `zero` | `0x00` |
| `ones` | `0xFF` |
| `seq` | `(i + s) mod 251` |
| `rand` | PCG seeded with `(N, s)`, byte `i` of its stream |

A byte depends on its place in the write, not in the file, so `write` (whose file offset
the plan does not know) and `pwrite` are filled the same way. An extended attribute's value
is written `<pattern>:<length>` (`seq:4096`) and filled the same way.

`zero` is in the list on purpose: all-zero content is where a sparse-aware path differs from a
plain one (the index's fixtures rule).

### 6.7 Times

For `utimensat` and `setbtime`: seconds from `0`, `1`, `1000000000`, `2147483647` (2³¹−1),
`2147483648`, `4294967296` (2³²), `-11644473600` (FILETIME 0, 1601-01-01); nanoseconds from
`0`, `1`, `100` (one FILETIME tick), `999999999`; or, for `utimensat` only, `UTIME_OMIT` or
`UTIME_NOW`.

### 6.8 Extended attribute names and values

Names: `user.a`, `user.b`, `user.A` (EA names are case-insensitive over SMB), `user.` plus 200
bytes. Values: empty, 1 byte, 255 bytes, 4096 bytes, 65000 bytes — each a §6.6 pattern.

### 6.9 DOS attributes

| Attribute | Value | Drawn because |
|---|---|---|
| `READONLY` | `0x0001` | denies write and delete regardless of the ACL |
| `HIDDEN` | `0x0002` | |
| `SYSTEM` | `0x0004` | |
| `DIRECTORY` | `0x0010` | not settable: setting it on a file must be refused or ignored alike |
| `ARCHIVE` | `0x0020` | set by servers on write; whether each sets it, and when, is compared |
| `NORMAL` | `0x0080` | valid only alone |
| `TEMPORARY` | `0x0100` | |
| `SPARSE_FILE` | `0x0200` | not settable this way; set by `FSCTL_SET_SPARSE` |
| `OFFLINE` | `0x1000` | |
| `NOT_CONTENT_INDEXED` | `0x2000` | |
| `ENCRYPTED`, `COMPRESSED` | `0x4000`, `0x0800` | not settable this way |
| `INTEGRITY_STREAM`, `NO_SCRUB_DATA` | `0x8000`, `0x20000` | ReFS attributes, unsupported on both: equal errors are the test |
| `0x00400000` | undefined bit | a server either strips it, keeps it or refuses it |

A value is a subset: each settable attribute with p = 0.25, each other one with p = 0.05, and
the empty set with p = 0.1 (which the client sends as `NORMAL`).

### 6.10 Link targets and node types

A symlink's target is drawn from `f0` 25, `f1` 15, `d0` 15, `d0/f0` 15, `nx` 30, one of the
names the pool may hold; `nx` is in no pool entry, so the link dangles. A target is always
**relative to the link's own directory** and has no `..` component and no leading `/`, so
resolving it cannot leave the round directory. This matters beyond tidiness: the SMB mount
does not carry `nosymfollow`, so an absolute target would be followed on the client host.

For SMB a node type is `fifo`. A socket is left out because the client's SFU mknod path has
varied between kernels; a character or block device needs `CAP_MKNOD`, which the workers do not
have, and the SMB mount does not carry `nodev`, so opening one would touch a real local
device.

For NFS, from generator 5, a node type is `fifo`, `sock`, `chr` or `blk`. The NFS mount's fixed
option set carries `nodev` and `nosymfollow` (and `nosuid`), which hold for every drawable mount
option, so a device node cannot be opened locally and a symlink target cannot be followed out of
the round directory. A character or block device is drawn only as `admin` and created with
device number 0:0: making a device node needs `CAP_MKNOD` (only admin has it; the kernel
exempts `chr` 0:0 as a whiteout), any non-zero device number would name a real host device in
the knfsd export, and `chr` 0:0 is that whiteout node; keeping `chr` admin-only as well keeps
device steps uniform.

## 7. Operations

Every operation is one system call, made by the step's user's worker on the step's side. The
tables list every parameter and its domain. "Compared" names the output that §9 compares
besides the errno, which every operation compares.

### 7.1 Opening and closing

**`open(path, flags, mode) -> slot`** — `openat(AT_FDCWD, …)`. Under `sfu=yes`, and on every
NFS run (any round may make a real FIFO), the worker opens with `O_NONBLOCK`, then `fstat`s and
clears it on anything that is not a FIFO: an SFU FIFO is a SYSTEM file, and a blocking open of
one has no peer in a plan. `readdir` opens with
`O_RDONLY|O_NONBLOCK` for the same reason, so a FIFO named as a directory fails `ENOTDIR` at
`getdents` instead of waiting, while the server's permission check still runs.

`sfu` changes more than `mknod`. The client treats **any empty SYSTEM file as a FIFO**, so a
`setdosattr` that sets `SYSTEM` on an empty file, or a truncate to zero, changes its type; an
`O_WRONLY` open of it then fails `ENXIO` under the bounded open. A SYSTEM file of 8 bytes or
more makes the client open and read it on every lookup. Those effects are symmetric on the
two sides, but they change what an `sfu` epoch's other steps exercise, and the plan header
names the option so the coverage table shows which epochs they were.

| Flag | Drawn as | What the client sends |
|---|---|---|
| access mode | one of `O_RDONLY` 40, `O_WRONLY` 25, `O_RDWR` 35 | desired access `GENERIC_READ` / `GENERIC_WRITE` / both |
| `O_CREAT` | p = 0.5 | disposition `FILE_OPEN_IF` |
| `O_EXCL` | p = 0.3 with `O_CREAT`, p = 0.05 without (the meaningless combination) | `FILE_CREATE` |
| `O_TRUNC` | p = 0.2 | `FILE_OVERWRITE` / `FILE_OVERWRITE_IF` |
| `O_APPEND` | p = 0.15 | `FILE_APPEND_DATA` access instead of `FILE_WRITE_DATA` |
| `O_DIRECTORY` | p = 0.1 | `FILE_DIRECTORY_FILE` |
| `O_NOFOLLOW` | p = 0.05 | |
| `O_SYNC` / `O_DSYNC` | p = 0.05 each | `FILE_WRITE_THROUGH` |

`mode` from §6.5. Fills `slot`; if the slot is already open, the old descriptor is closed
first, silently, on both sides. Compared: nothing beyond errno.

`O_PATH`, `O_TMPFILE` and `O_NOATIME` are not drawn: the client answers them itself without a
request.

**`close(slot)`**. Compared: errno only (a deferred write error surfaces here). Closing
releases the slot's byte-range locks, which later steps observe.

### 7.2 Data

| Operation | Parameters | Compared |
|---|---|---|
| `pread(slot, off, len)` | §6.4, §6.4 | bytes returned: count, and the bytes (§9.3) |
| `pwrite(slot, off, len, data)` | §6.4, §6.4, §6.6 | bytes written |
| `write(slot, len, data)` | §6.4, §6.6 — at the descriptor's offset, so `O_APPEND` matters | bytes written |
| `lseek(slot, off, whence)` | §6.4; `SEEK_END` 40, `SEEK_DATA` 30, `SEEK_HOLE` 30 | resulting offset (§9.4 for DATA/HOLE) |
| `ftruncate(slot, len)` | §6.4 | — |
| `truncate(path, len)` | §6.3, §6.4 | — |
| `fallocate(slot, mode, off, len)` | mode one of: `0` 20, `KEEP_SIZE` 15, `PUNCH_HOLE\|KEEP_SIZE` 30, `ZERO_RANGE` 15, `ZERO_RANGE\|KEEP_SIZE` 10, `COLLAPSE_RANGE` 5, `INSERT_RANGE` 5; §6.4, §6.4 | — |
| `setsparse(path, on)` | **admin only**; `ioctl(CIFS_QUERY_INFO)` with `PASSTHRU_FSCTL`, `FSCTL_SET_SPARSE`; `true`, `false` | — |
| `fsync(slot)`, `fdatasync(slot)` | | — |
| `copy_file_range(slot_in, off_in, slot_out, off_out, len)` | both slots of the step's user; §6.4 ×3 | bytes copied (server-side copy, `FSCTL_SRV_COPYCHUNK_WRITE`) |
| `ficlone_range(slot_in, off_in, slot_out, off_out, len)` | as above; `ioctl(FICLONERANGE)` | — (`FSCTL_DUPLICATE_EXTENTS_TO_FILE`, unsupported on ext4: equal errors are the test; on NFSv4.2 the reference's EOPNOTSUPP or unaligned EINVAL against DittoFS's CLONE is the `ficlone_range:errno:noreflink` known class) |

`SEEK_SET` and `SEEK_CUR` are not drawn: the client answers them without a request.

**How `FSCTL_SET_SPARSE` reaches the server.** The Linux client has no ioctl of its own for
it. It sends it **implicitly**, and these are the paths that test it:

- `ftruncate`/`truncate` that extend a file by more than 8 KiB past its size send
  `SET_SPARSE(1)` before the new end of file;
- `fallocate(PUNCH_HOLE)` and `INSERT_RANGE` send `SET_SPARSE(1)`;
- `fallocate` mode `0` over a whole file can send `SET_SPARSE(0)`.

The client remembers the sparse state of each inode, sends the request only when it believes
the state changes, and, after a server answers `EOPNOTSUPP` once, never sends it again on that
tree connection. The result is visible as `SPARSE_FILE` in `getdosattr`, compared like any
other attribute (§9.3).

An **explicit** `SET_SPARSE` goes through the client's passthrough ioctl (`CIFS_QUERY_INFO`
with `PASSTHRU_FSCTL`, the one `smbinfo` uses). It needs `CAP_SYS_ADMIN` in the caller and
runs on the mount's own session, not the caller's, so it is drawn only for `admin`. The mount
is made with Administrator's credentials (§3.4), and only the admin worker gets
`CAP_SYS_ADMIN`, as an ambient capability. `setsparse` on a path the worker has not opened
opens it inside the same compound, so it takes a path.

### 7.3 Namespace

| Operation | Parameters | Compared |
|---|---|---|
| `mkdir(path, mode)` | §6.3, §6.5 | — |
| `rmdir(path)` | §6.3 | — |
| `unlink(path)` | §6.3 | — |
| `rename(old, new, flags)` | below; `0` 75, `RENAME_NOREPLACE` 25 (`renameat2`) | — |
| `link(old, new)` | below | — |
| `symlink(path, target)` | §6.3, §6.10; SMB only under `mfsymlinks=yes`, NFS from gen 5 | — |
| `readlink(path)` | §6.3; SMB only under `mfsymlinks=yes`, NFS from gen 5 | the target bytes, exact |
| `mknod(path, mode, type)` | §6.3, §6.5, §6.10; SMB only under `sfu=yes`, NFS from gen 5 | — |
| `readdir(path)` | §6.3 (`opendir` + `getdents64` to the end) | the sorted list of (name, type) without `.` and `..` (§9.4) |
| `readdirplus(path)` | NFS gen 10: listing plus `lstat` of each entry except fillers and silly names (READDIRPLUS when the client chooses it; a failed entry `lstat` fails the step) | names, types and §9.4 attributes |
| `opendir(path)` | NFS gen 10: opens a directory handle slot | — |
| `getdents(slot, len)` | NFS gen 10: one `getdents64` batch of a directory handle; len from 512, 1024, 4096, 65536, 262144 | accumulated per slot; at EOF an unchanged duplicate name diverges, stable names must match, changed names are notes; a listing not reaching EOF is not compared; `.`, `..` and silly names are dropped (unlike `readdir`, which normalizes silly names) |
| `statfs(path)` | §6.3 (`statfs`, `FileFsFullSizeInformation`) | — (sizes and free space are each server's own) |
| `pathconf(path)` | NFS gen 10: `statfs`'s `f_namelen` (PATHCONF; the client caches the mount-time value) | exact |
| `access(path, mode)` | NFS gen 10: `faccessat`; mode weights F_OK 15, R_OK 20, W_OK 15, X_OK 15, R_OK\|W_OK 10, R_OK\|X_OK 10, R_OK\|W_OK\|X_OK 15 | errno |

**What a rename's names are.** The source is, with probability 0.25, a directory above a file an
earlier step opened — a directory with an open handle below it, which Windows and Samba refuse
to rename; with 0.15 a file an earlier step opened; with 0.35 a directory, which the tree has
usually filled with subdirectories and files with content; otherwise any path. The target is,
with probability 0.3, the other name of the same kind in the same directory (`d0` to `d1`, `f0`
to `f1`), which the tree may have created: a file to replace, a directory empty or not; with 0.2
the same name in another directory at the same depth, a move across parents that keeps the
subtree in the pool; with 0.1 a name inside the source itself; with 0.05 the source with the
case of its last name changed; with 0.05 the source itself; otherwise any path. A hard link's
source is a file; its new name is, with probability 0.4, the same name in another directory,
with 0.2 the other name in the same directory, otherwise any file name.

Together with the tree, these reach a directory moved with its subtree, a move into its own
subtree, over a non-empty directory, a directory over a file and back, a case-only rename of a
full directory, and a rename or unlink of a file open through another handle (which the client
turns into a rename aside and a delete on close).

`symlink`, `readlink` and `mknod` are drawn for SMB from generator version 4, and only when
the round mounted the client encoding that carries them: `mfsymlinks` for the link operations
(an XSym file rather than a native reparse point) and `sfu` for the FIFO (a SYSTEM file with an
`LnxFIFO` header). Without those options the operation would either diverge by design or test
a client path the reference does not serve, so a plan that contains one without its option is
refused. For NFS they are drawn from generator version 5 with no mount gate, since SYMLINK,
READLINK and MKNOD reach the server directly; `nosymfollow` means only the link itself is
operated on (`lstat`, `readlink`, `link`, `rename`, `unlink`), never its target through the
client. `RENAME_EXCHANGE` is still not drawn: the client refuses it.

`fallocate`, `setxattr`, `getxattr`, `listxattr`, `removexattr` and `ficlone_range` are drawn
for NFS from generator version 9 only when the effective mount options name `vers=4.2`: the
client rejects them before reaching the server on older versions. READ_PLUS is not
plan-controllable, so it is not a drawn operation.

Gating the link operations on `mfsymlinks` means the server sees the XSym file, not a native
`IO_REPARSE_TAG_SYMLINK` request (RFC 22 §12.4). That reparse path has no coverage from this
generator; a round without `mfsymlinks` would send it, but the reference does not serve it.

### 7.4 Attributes

| Operation | Parameters | Compared |
|---|---|---|
| `stat(path)`, `lstat(path)` | §6.3; `statx` with `STATX_BASIC_STATS\|STATX_BTIME` | §9.4's attribute set |
| `fstat(slot)` | | as `stat` |
| `utimensat(path, atime, mtime)` | §6.3, §6.7, §6.7 | — |
| `getdosattr(path)` | `getxattr("user.cifs.dosattrib")` | the DOS attribute bits (§9.4) |
| `setdosattr(path, attrs)` | `setxattr("user.cifs.dosattrib")`; §6.3, §6.9 | — |
| `getbtime(path)` | `getxattr("user.cifs.creationtime")` | the creation time, relative (§9.4) |
| `setbtime(path, t)` | `setxattr("user.cifs.creationtime")`; §6.3, §6.7 | — |
| `getxattr(path, name)` | §6.3, §6.8 | value |
| `setxattr(path, name, value, flags)` | §6.3, §6.8, §6.8; `0`, `XATTR_CREATE`, `XATTR_REPLACE` | — |
| `removexattr(path, name)` | §6.3, §6.8 | — |
| `listxattr(path)` | §6.3 | the sorted `user.*` names, without the client's own `user.cifs.*` |
| `chmod(path, mode)` | **posix profile only**; §6.3, §6.5 | — |
| `chown(path, owner, group)` | **posix profile only**; §6.3; owner and group from §6.2's users and groups or `-1` (unchanged) | — |

DOS attributes interact with the rest of the plan, and that interaction is most of their
test: a `READONLY` file must refuse a write open, a truncate and a delete on both servers
whatever its ACL grants; `HIDDEN` and `SYSTEM` must survive a rename and a write; `ARCHIVE`
must appear, or not, after the same writes.

### 7.5 Byte-range locks

SMB byte-range locks are **mandatory**: while one open holds an exclusive lock on a range, a
read or write of that range through any other open fails, and while it holds a shared lock,
writes through any other open fail. Locks belong to an open, not to a process or a user, so two
handles of the same user conflict like two users. The Linux client sends `SMB2 LOCK` for each
`fcntl` lock it cannot settle itself, but it keeps every lock granted to any open of an inode on
its mount and refuses a conflicting one with `EACCES` before either server sees it, and it
answers an unlock that matches no lock it recorded. Every user and slot of a plan shares one
mount per side, so **a lock-against-lock conflict, and an unlock of a range nothing locked, are
settled by the same client logic on both sides** and test neither server. What reaches the
servers is I/O through another open over a locked range: with `cache=none`, reads and writes
go to the server without a lock check on the client. A round that drew a caching option may
instead serve them from the client on both sides: still a fair comparison, but it exercises
the cache path, not the server's mandatory lock. Lock against lock on the server needs a
second client per side (§13), as share modes and oplocks do.

The operations use open-file-description locks (`F_OFD_*`), whose owner is the descriptor,
because that is the SMB model; classic `F_SETLK` locks belong to a process, and would merge
the locks of a worker's slots before the client sends them.

| Operation | Parameters | SMB request | Compared |
|---|---|---|---|
| `lock(slot, kind, off, len)` | `fcntl(F_OFD_SETLK)`; kind `shared` (`F_RDLCK`) 45, `excl` (`F_WRLCK`) 55; §6.4, §6.4 | `SMB2_LOCKFLAG_SHARED_LOCK` or `EXCLUSIVE_LOCK`, always with `FAIL_IMMEDIATELY` | — (a refusal versus `0` is the test; the client answers a conflict with `EACCES`) |
| `unlock(slot, off, len)` | `fcntl(F_OFD_SETLK, F_UNLCK)`; §6.4, §6.4 | `SMB2_LOCKFLAG_UNLOCK` | — |
| `testlock(slot, kind, off, len)` | `fcntl(F_OFD_GETLK)` | a lock and unlock pair, or none, as the client implements it | the returned type and range |
| `flock(slot, how)` | `LOCK_SH\|LOCK_NB` 40, `LOCK_EX\|LOCK_NB` 40, `LOCK_UN` 20 | a whole-file lock | — |

Length `0` in `fcntl` means "to the end of the file, whatever it becomes"; the client sends
it as the largest SMB length, so lengths are drawn from §6.4 with `0` included on purpose.

What plans reach, through these operations and §5.4's overlap bias:

- **conflicts between users and between handles:** shared against shared (allowed), shared
  against exclusive and exclusive against either (refused), across users and across two slots
  of one user — settled by the client, as above, so both sides agree whatever the servers do;
- **stacking:** the same open locking the same range twice, shared over shared, exclusive
  over its own shared; SMB keeps each lock separately, and each needs its own unlock;
- **unlocking:** a range not exactly matching any lock (SMB requires an exact match and
  answers `STATUS_RANGE_NOT_LOCKED`, where POSIX would split the lock; what the client makes
  of the difference is the same for both servers, what the server answers is the test), an
  unlock with nothing locked, a double unlock — the last two answered by the client;
- **edges:** a lock past the end of the file, a zero-length lock, a lock to the largest
  length, overlapping locks that touch at one byte (`off+len` against `off`);
- **enforcement:** `pread`, `pwrite`, `ftruncate`, `fallocate` and `copy_file_range` through
  another open, over a locked range or across its edge;
- **release:** `close` releases a slot's locks; `unlink` and `rename` of a locked file.

The blocking forms (`F_OFD_SETLKW`, `flock` without `LOCK_NB`) are never drawn: in a
sequential plan they wait forever. Oplocks, leases and share modes cannot be reached this way
— the fixed mount turns leases off (§3.4), though a caching round may draw them back on, and
the client always asks for every share access — and
are left to a wire driver (§13).

### 7.6 Security descriptors

Read and written as the client's extended attributes, so the client passes the binary
self-relative descriptor straight to `QUERY_INFO`/`SET_INFO`:

| Operation | Parameters | Compared |
|---|---|---|
| `getacl(path, part)` | §6.3; part `dacl` (`system.cifs_acl`) 30, `ntsd` (`system.cifs_ntsd`, owner+group+DACL) 50, `ntsd_full` (`system.cifs_ntsd_full`, + SACL) 20 | the descriptor, normalised (§9.3) |
| `setacl(path, part, sd)` | §6.3; part as above; `sd` from §8 | — |
| `setowner(path, owner, group)` | §6.3; owner and group from §6.2 — a set of `system.smb3_ntsd_owner`, which the client sends as owner and group together | — |
| `aceadd(path, part, index, ace)` | §6.3; part `dacl` 50, `ntsd` 30, `ntsd_full` 20; index `0` 30, `1` 20, `last` 20, `end` 30; `ace` from §8.1, an audit entry going to the SACL | the descriptor as read before the edit |
| `acedel(path, part, index)` | as above; index `0` 40, `1` 25, `last` 35 | as above |
| `aceedit(path, part, index, mask, aceflags)` | as `acedel`; mask and flags from §8.1, written over the entry's, its type and trustee kept | as above |

**Editing one entry.** `setacl` writes a whole descriptor drawn from scratch; tools that grant
or revoke one entry (`icacls /grant`, Explorer) instead read the descriptor, insert, remove or
change one entry, and write the whole list back, including the entries the server returned as
inherited. The three edit operations do that, each on its own side from what its own server
returned: `index` is the position (`last` the last entry, `end` one past it), and a position
past the list, or a DACL that is null or absent for a removal or a change, is refused by the
worker with `ENOENT`; an edited list whose ACL would exceed its 16-bit size field is refused
with `E2BIG`. Both are alike on both sides when the two lists agree. Adding to a null DACL
creates a list with that one entry. What was read is compared even when the write then fails.

The client has no owner-only set, so owner and group always travel together.
`setowner` is how the `sd` profile changes ownership: setting the owner to oneself, to a group
one holds, to another user, to `ghost`, as admin and as not, must fail or succeed the same way
on both servers.

A **SACL** (system ACL) is the second list a descriptor may carry, beside the DACL. Its
entries grant nothing: they say which accesses, by whom, are to be **audited** — logged when
they succeed or fail — and Windows also keeps the file's mandatory integrity label there.
Reading or writing it needs the system-security right, which only a caller with the security
privilege gets. Both are tested: `getacl` and `setacl` of part `ntsd_full` are drawn for every
user, so admin must succeed and alice, bob and carol must be refused alike, and the SACL a set
carries comes from §8.4. The client writes owner, group, DACL and SACL together for an
`ntsd_full` set, so a set whose descriptor has no SACL clears it.

The privilege is granted the same way on both servers: on the reference with
`net sam rights grant "DITTOFS\Domain Admins" SeSecurityPrivilege`, on DittoFS through the
admin flag [RFC 19 §3.5](../../docs/internals/rfcs/rfc-19-authorization.md#3.5%20Privilege%20and%20the%20system-security%20right)
gives Domain Admins. DittoFS today grants the right to no caller, so the first rounds that
reach a SACL will diverge for admin; that is a finding against RFC 19, not a known divergence.

The SACL is only stored and read back: no audit event is compared, because Samba writes none
and DittoFS's audit stream is [RFC 25](../../docs/internals/rfcs/rfc-25-observability.md)'s.

### 7.7 Default weights

| Group | Weight | Operations within it |
|---|---|---|
| open/close | 18 | `open` 3, `close` 1 |
| data | 20 | `pread` 5, `pwrite` 6, `write` 2, `ftruncate` 2, `truncate` 1, `fallocate` 3, `lseek` 1, `fsync` 0.5, `fdatasync` 0.5, `copy_file_range` 0.7, `ficlone_range` 0.3, `setsparse` 0.5 (admin only; another user's draw is redrawn as admin) |
| namespace | 14 | `mkdir` 3, `rmdir` 1, `unlink` 2, `rename` 3, `link` 1, `readdir` 2 |
| attributes | 12 | `stat` 4, `lstat` 1, `fstat` 2, `utimensat` 1, `getdosattr` 1.5, `setdosattr` 2, `getbtime` 0.5, `setbtime` 0.5, xattr ops 0.5 each, `statfs` 0.5 |
| locks | 14 | `lock` 5, `unlock` 3, `testlock` 1, `flock` 1 |
| security descriptors | 22 | `getacl` 4, `setacl` 3, `setowner` 1.5, `aceadd` 2, `acedel` 1.5, `aceedit` 1.5 |

In the `posix` profile `chmod` and `chown` take 2 and 1 within the attribute group.

From generator 4 an SMB round whose mount carries `mfsymlinks=yes` also draws `symlink` 5 and
`readlink` 3; one whose mount carries `sfu=yes` also draws `mknod` 4. From generator 5 an NFS
round draws all three with the same weights, with no mount gate. From generator 9 an NFS
round whose effective version is 4.2 also draws `fallocate` 6, `setxattr` 3, `getxattr` 2,
`listxattr` 2, `removexattr` 2 and `ficlone_range` 2. They are appended to the table rather
than folded into a group, so the fixed operations keep their relative weights. From
generator 10 an NFS round also draws `access` 4, `pathconf` 2, `readdirplus` 5, `opendir` 8
and `getdents` 30, also appended. The `rdirplus` option's drawn `no` value has weight 1;
`yes` is the baseline default.

## 8. The ACL generator

### 8.1 What an ACE is drawn from

- **trustee:** §6.2, weights: the four users 10 each, the three domain groups 6 each, `WD`
  8, `AU` 4, `CO` 5, `CG` 3, `OW` 4, `DU` and `DA` 3 each, `BA` and `BU` 2 each, `SY` 1,
  `ghost` 2, `unix-1000` 1;
- **type:** `ACCESS_ALLOWED` 60, `ACCESS_DENIED` 40;
- **mask:** a non-empty subset of the 14 rights of §8.2, each bit with p = 0.35, plus, with
  p = 0.1, one of `GENERIC_ALL`, `GENERIC_READ`, `GENERIC_WRITE`, `GENERIC_EXECUTE` (servers map
  or keep generic bits differently on inheritable entries), plus, with p = 0.03, a bit outside
  the defined set (`0x00000200`), which a server either strips, keeps or refuses;
- **flags:** each of `OBJECT_INHERIT`, `CONTAINER_INHERIT` with p = 0.3, `NO_PROPAGATE_INHERIT`
  and `INHERIT_ONLY` with p = 0.15, `INHERITED` with p = 0.1. Meaningless combinations
  (`INHERIT_ONLY` without either inherit flag) are drawn anyway: what each server does with
  them is the test.

**Count of ACEs:** one descriptor in ten has 100–1000 entries, one in ten 6–100, the rest 1–6.
Within each band the count is drawn from a finite list: `1 2 3 4 5 6`, `8 12 16 32 64 100`,
`128 256 512 1000`. Plus two edge cases at p = 0.03 each: an **empty** DACL (no access for
anyone but the owner's implicit rights) and a **null** DACL (no DACL at all: full access for
everyone).

**Control flags:** `SE_DACL_PROTECTED` p = 0.3, `SE_DACL_AUTO_INHERITED` p = 0.3,
`SE_DACL_AUTO_INHERIT_REQ` p = 0.1.

**Owner and group** in an `ntsd`/`ntsd_full` set: absent (unchanged) p = 0.5, otherwise from
§6.2.

Entries are **not** put in canonical order (denies before allows, explicit before inherited).
Both servers receive the same bytes, and the comparison shows whether either reorders.

### 8.2 Rights

| Right | Mask | On a directory |
|---|---|---|
| `FILE_READ_DATA` | `0x00000001` | `FILE_LIST_DIRECTORY` |
| `FILE_WRITE_DATA` | `0x00000002` | `FILE_ADD_FILE` |
| `FILE_APPEND_DATA` | `0x00000004` | `FILE_ADD_SUBDIRECTORY` |
| `FILE_READ_EA` | `0x00000008` | |
| `FILE_WRITE_EA` | `0x00000010` | |
| `FILE_EXECUTE` | `0x00000020` | `FILE_TRAVERSE` |
| `FILE_DELETE_CHILD` | `0x00000040` | |
| `FILE_READ_ATTRIBUTES` | `0x00000080` | |
| `FILE_WRITE_ATTRIBUTES` | `0x00000100` | |
| `DELETE` | `0x00010000` | |
| `READ_CONTROL` | `0x00020000` | |
| `WRITE_DAC` | `0x00040000` | |
| `WRITE_OWNER` | `0x00080000` | |
| `SYNCHRONIZE` | `0x00100000` | |

| ACE flag | Value |
|---|---|
| `OBJECT_INHERIT_ACE` | `0x01` |
| `CONTAINER_INHERIT_ACE` | `0x02` |
| `NO_PROPAGATE_INHERIT_ACE` | `0x04` |
| `INHERIT_ONLY_ACE` | `0x08` |
| `INHERITED_ACE` | `0x10` |
| `SUCCESSFUL_ACCESS_ACE_FLAG`, `FAILED_ACCESS_ACE_FLAG` | `0x40`, `0x80` — SACL entries only (§8.4) |

### 8.3 How a descriptor is written in a plan

SDDL, with trustees by their §6.2 names instead of SIDs (`(A;OICI;FR;;;alice)`), and masks as
SDDL's right letters where one exists and hex otherwise. The plan stays readable and does not
depend on the domain SID, which changes every time the fixture provisions a new domain. A SACL
is SDDL's `S:` part (`S:AI(AU;SAFA;FW;;;bob)(ML;;NW;;;ME)`).

### 8.4 The SACL

Drawn for every `setacl` of part `ntsd_full`; absent (cleared) with p = 0.3.

- **entries:** a system-audit entry (`SYSTEM_AUDIT_ACE`, type `0x02`) with weight 85, a
  mandatory-label entry (`SYSTEM_MANDATORY_LABEL_ACE`, type `0x11`) with weight 15. A second
  label in one SACL is drawn anyway, like every meaningless combination.
- **an audit entry** takes its trustee, mask and inheritance flags as a DACL entry does
  (§8.1), and each of `SUCCESSFUL_ACCESS` and `FAILED_ACCESS` with p = 0.6, so an audit entry
  that audits nothing is reachable too.
- **a label entry** names one of Low `S-1-16-4096`, Medium `S-1-16-8192`, High `S-1-16-12288`
  or System `S-1-16-16384`, and a mask that is a subset of `NO_WRITE_UP` `0x1`, `NO_READ_UP`
  `0x2`, `NO_EXECUTE_UP` `0x4`. Neither server enforces integrity levels; whether each stores
  the label, refuses it or drops it is the test.
- **count:** from `0 1 2 3 4 8 16` (0 is an empty SACL, distinct from none).
- **control flags:** `SE_SACL_PROTECTED` p = 0.3, `SE_SACL_AUTO_INHERITED` p = 0.3.

## 9. Comparison

### 9.1 Lockstep, and the first divergence ends the round

Each step runs on `ref`, then on `dut`, and is compared before the next step starts. The
first new divergence ends the round: after it the two trees differ, and every later
comparison would report the difference again in another form.

**Every descriptor write is read back.** After a `setacl`, `setowner` or ACE edit that
succeeds on both sides, admin reads the descriptor at once — owner, group and DACL, plus the
SACL when the write was of the full descriptor — and it is compared entry by entry in order
(§9.3). A server that reorders, merges, canonicalises or drops entries diverges at the write
that did it, signed `<op>:readback:<part>` (`aceadd:readback:dacl:mask`, §12.2), and the step shows in a
trace as `NNR`.

A **known** divergence (§12.2) is recorded, and the round goes on only when it leaves the trees
alike: an output difference, with both sides successful, at a step that changes nothing — a
read, a `stat`, a listing, a `getacl` (a descriptor reported with another owner name) — which
would otherwise hide every step after it. Any other known divergence ends the round: after
differing errnos, or at a step that changes the tree (a read-back included, which is judged as
its write), the two trees may differ, and every later step would report that again under a new
signature. A round that met only known divergences is graded "known", not passed.

A round with no divergence ends with a **sweep**: the admin worker walks the round directory
on both sides — `readdir`, `stat`, DOS attributes, the content of every file (§9.3) and its
`ntsd` — and compares them as if they were steps. File content is read in a 32 MiB window
from offset 0, plus a second 16 MiB window from 32 MiB on NFS generator 10; data beyond 48 MiB
is checked only by size and by plan reads. The sweep catches state no step happened to
observe, including whatever a rename moved out of the pool. It looks at the wide directory's
fillers only through the directory's listing, wherever a rename moved the wide directory, and
skips any file named `x` plus four digits (§6.3) and the client's silly names (`.__smb*` for
CIFS and `.nfs*` for NFS): the listing already compares both, and the silly names' counters
differ between the two mounts. Fillers' per-entry attributes and content are therefore not
compared, as for the unmoved wide directory; `w/e0` and `w/e1`, when present, still check
children's attributes after a rename. It is not one of the 12 steps, and a
divergence in it is reported as a step numbered `S`.

### 9.2 Errors

The errno of every step **MUST** be equal. No two errnos are treated as equivalent: an
equivalence would hide exactly the difference between "denied" and "not found" a client
script relies on. A divergence that is acceptable is a known divergence (§12.2), with a
reason, and names its signature exactly.

What the client returns is its translation of an NT status; two different statuses can map
to one errno and be invisible here (§14).

### 9.3 Outputs

| Output | Compared as |
|---|---|
| bytes read | the count, and the SHA-256 of the bytes; on a mismatch the first differing offset and the two bytes there are reported |
| bytes written, copied, resulting offset | exact |
| listings | the set of (name, type), sorted bytewise; order is the server's and never compared |
| xattr values and lists | exact |
| a symlink's target | exact bytes |
| DOS attributes | exact, every bit of §6.9 |
| security descriptor | parsed, then compared field by field: owner, group, DACL present/null, each ACE in order (type, flags, mask, trustee), SACL likewise; control flags `SE_DACL_PROTECTED`, `SE_DACL_AUTO_INHERITED`, `SE_SACL_PROTECTED`, `SE_SACL_AUTO_INHERITED` only (`SE_SELF_RELATIVE` and the "defaulted" flags are not compared) |
| lock query | type, start, length |
| pathconf | `f_namelen`, exact |
| readdirplus | names, types, and each entry's §9.4 attributes (fillers and silly names listed but attributes not compared) |
| getdents | per slot at EOF: no duplicate names, stable names present and equal, names changed mid-listing are notes |

**Trustees in descriptors are normalised to §6.2's names**, through the domain SID the fixture
learnt. A SID that is neither a domain SID nor a well-known one — a server's own local SID,
a `S-1-22-*` uid SID that is not `unix-1000` — is normalised to `local:<class>-<rid>`, so a
server's local accounts compare by role, not by machine.

### 9.4 Attributes

| Field | Compared |
|---|---|
| file type | exact: `file`, `dir`, `symlink`, `fifo`, `socket`, `char`, `block` |
| size | exact, except on NFS a directory's size is **allocation-dependent**: any difference is a note, not a divergence (e.g., the reference's directory block against DittoFS's 0), with no admissibility check because POSIX leaves a directory's `st_size` unspecified; the remaining attributes are still compared |
| nlink | exact |
| inode | never as a number, which is each server's own; as a relation only: two paths of the round that have equal inode numbers on one side must have equal ones on the other. A removed name is forgotten with every name below it and every name that differs from it only in case (a file's case alias, §6.3, names the same object on both servers, which compare names without case), so a number one server reuses is never related to a name gone; a rename forgets the source's case aliases likewise. A rename carries the source's number to the target, and the next look there relates it before replacing it, so a rename that changes an object's id on one side diverges. A `stat` follows a symlink, so the link and the target it named are one inode; an `lstat` reports the link's own, and removing either name forgets the relation. After each round the runner checks that both mounts still have `serverino` in `/proc/mounts`; when either lost it (a step made a directory under a file's case alias), an inode divergence of that round is reported as not run, and both shares are mounted again |
| uid, gid, permission bits | `posix` profile only, exact |
| mtime, btime | the first look at a time compares the two values, which may be up to 1 s apart (each step runs on one server and then the other); every later look is **relative**: per path (and, at a symlink, separately for `stat` and `lstat`, which see the target and the link), each side remembers the last value it observed, and the comparison is "unchanged", "advanced" or "went back". A time the plan sets — `utimensat`, `setbtime`, the tree's setup — becomes the remembered value on both sides, so "unchanged" after it means both kept exactly what was set, truncated to 100 ns. A rename carries what is remembered of the source, and of every name below it, to the target: a later look at a moved object compares against what it was before the move. When the round mounts with attribute caching (SMB `actimeo` above 0, or `nolease=no`/`nohandlecache=no`; NFS `ac=yes` and `actimeo` not 0, including its default), a later look at a path **the round wrote** and did not write since the previous look may see "advanced" on one side and "unchanged" on the other, depending on when the client flushed: that relation is a note, not a divergence. A path never written, a write since the previous look, and a "went back" all stay strict. A FILETIME whose top bit is set is not a valid time (MS-DTYP 2.3.3, MS-FSCC 2.4.7): it is compared exactly as a raw value, never with either the first-look slack or the relative rule, and a difference is signed `<op>:ftbtime:invalid:<side>`, where the side is `ref`, `dut` or `both` when the two invalid values differ. The wide directory's fillers are never looked at one by one (§9.1), so their times are not compared |
| atime | not compared (the reference's mount options decide when it moves) |
| ctime | not compared: Samba reports a file's ChangeTime as its modification time, DittoFS as the time of its last change, metadata included, as Windows does, so every ACL, attribute or rename step would diverge on semantics alone |
| blocks, `SEEK_DATA`, `SEEK_HOLE` | **allocation-dependent**: compared exactly; when they differ, the comparator checks each side's answer against the logical content both sides agree on (a reported hole must read as zeros, a reported data offset must not be past the size). If both are admissible, the difference is recorded as a note, not a divergence. `SEEK_DATA` answered `ENXIO` on one side and an offset on the other is the same difference: the client turns a sparse file's empty allocated range into `ENXIO`, so a server that reports written zeros as a hole answers `ENXIO` where the other answers an offset. `SEEK_HOLE`'s `ENXIO` is not: it means an offset at or past the size, which both sides agree on |

The allocation rule exists because ext4 allocates in 4 KiB blocks and DittoFS in its own
units, so the same file may honestly report holes at different offsets. A note that is never a
divergence is still in the report, so a pattern in notes is visible.

On NFS the mount carries `nosymfollow`, so operations that follow a path through a symlink —
`stat`, `open`, `chmod`, `chown`, `truncate`, `utimensat` and `readdir` among others — return
`ELOOP`; the follow-target inode and mtime relations above never apply there, and only `lstat`,
`readlink`, `link`, `rename` and `unlink` reach the link itself. The comparer skips the inode
and written-through-link relations on NFS for the same reason.

### 9.5 Crashes and hangs

A step that times out on one side and not the other is a divergence signed
`<op>:timeout:<side>`, the side that hung (`pread:timeout:dut`), whatever the other side
answered. A worker killed by a signal on one side (`CRASHED`), or a mount that returns
`EIO`/`EHOSTDOWN` on one side, is a divergence signed `<op>:errno:…` like any other errno
difference. After any of them the fixture checks the DittoFS process: if it exited, its exit
status and the tail of its log are attached to the report, and the fixture restarts it before
the next round.

A worker that crashes is always a finding, on one side or on **both**
(`<op>:errno:CRASHED/CRASHED`): an application must not crash whatever the server answers. A
step that times out on both sides is agreement, like any equal errno, and the round goes on.

## 10. Rounds, isolation and cleanup

- Each round runs in a new directory named `r<N>-a<attempt>` at the share's root, created by
  admin on both sides, so a replay (§11) never sees a previous attempt's leftovers.
- The round directory's descriptor is set by admin before step 1, from a short list of round
  roots the generator draws first (§5.2): `open` (Everyone full control, inheritable),
  `owner-only` (CREATOR OWNER full, inheritable; Domain Users add-file and traverse),
  `protected` (alice full, protected), `empty` (no entry but the one below). Every root but
  `open` also grants Domain Admins full control, inheritable, so cleanup (below) does not
  have to take ownership of every round. Without it, each
  server's default descriptor for a new directory would decide every inheritance test, and the
  two defaults differ by design.
- Then admin builds the plan's tree (§6.3) on both sides, one object at a time, the reference
  first: each directory, each file with its content (fsynced before its fixed times are set,
  so a delayed writeback cannot move the mtime afterwards; this adds one fsync per non-empty
  tree file to every round, including generators 1-8 and SMB), the wide directory's fillers in steps of
  100. Then it sets each object's access and modification time to `1500000000.1234567 + 1000·k`
  seconds and its creation time to `1400000000 + 1000·k`, the `k`-th object first from the
  deepest, so no later creation moves a time already set. These are steps like the plan's,
  numbered `T` in a trace, and a divergence among them ends the round as any other does. The
  objects inherit the round root's descriptor.
- **After the round**, its directory is removed:
  - on the reference, out of band: `rm -rf` of the directory on the server's ext4, which no
    ACL under test can block;
  - on DittoFS, over SMB as admin: every entry is removed, deepest first; where a removal is
    refused, admin sets itself as owner and sets a DACL granting it full control, then removes
    it again; then the round directory goes, and the **share root's owner and descriptor are
    reset** to the fixture's.
  - If anything is left on DittoFS after that, the share is removed and created again at
    once.
  - On NFS the roots are `open` (0777), `sticky` (01777), `shared` (02770, alice and group
    fuzzers) and `private` (0700, alice), set by `chmod` and `chown` as admin; there is no
    security descriptor. Tree objects do not get a creation time (that is a cifs xattr). The
    reference, and a reference DUT, are removed out of band; a DittoFS DUT is removed over the
    NFS mount as admin.
- **Every 100 rounds** the DittoFS share is removed and created again regardless, so state that
  survives deletion (a leaked handle, a lock nobody can see, a stale entry) cannot accumulate
  across a long run.
- Rounds run one at a time per fixture. Parallelism is several fixtures, never two rounds on
  one share, because a lock or a share-mode conflict between rounds would make a round depend
  on its neighbour.

## 11. Minimisation

### 11.1 Replay before shrinking

A failing round is replayed twice more, each in a fresh directory. If all three runs diverge
with the same signature, the failure is **stable** and is minimised. Otherwise it is
**unstable**: it is reported with the signatures each run produced, and not minimised,
because a shrinking step cannot tell "the removed step mattered" from "it did not fail this
time".

### 11.2 Removing steps

The minimiser removes one step at a time:

```
plan := failing plan; sig := its signature
repeat
    changed := false
    for i := last step down to first:
        cand := plan without step i
        if replay(cand) diverges with signature sig:
            plan := cand; changed := true
until not changed
```

The result is **1-minimal**: no single step can be removed and still produce the signature.
At 12 steps that is at most 78 replays. Going from the last step down keeps the steps a
removal would orphan (an `open` whose slot later steps use) alive longest, so fewer replays
are wasted.

Minimisation stops starting new replays after five minutes (`fuzz.MinimiseBudget`), so a
divergence whose replays are slow cannot consume the whole cell; a replay already running
finishes. When the cap expires, the report keeps the best plan found and says `minimisation
incomplete`; `original.plan` is always there.

Each candidate must reproduce the **same signature**, not merely some divergence: removing the
`open` of step 2 typically turns the failure into `pread:errno:EBADF/…` or into a different
real bug, and a minimiser that accepted that would converge on the easiest divergence to hit,
not on the one it was given. A candidate that diverges differently is discarded, and its
signature is recorded in the report as a lead.

### 11.3 Shrinking parameters

After step removal, each remaining parameter is tried at its domain's simplest value — offset
and length the smallest point that keeps the signature, flags and DOS attributes with one
removed at a time, an ACE removed at a time from each descriptor, masks with one bit removed at
a time, paths replaced by `f0`/`d0`. Same acceptance rule. A shrink that would orphan a
reference (a path renamed in one step but not in the step that uses it) is rejected by the
replay, not by special cases.

The tree shrinks after step removal and before the parameters: each object is removed with
what is below it, deepest first,
then the wide directory's `fill` goes to 0, each file's `off=` is tried removed, and each
file's length is tried at simpler sizes (clearing `off=` when the length becomes zero),
under the same rule.

### 11.4 What a report carries

- the original plan file and the minimised one, both runnable with `fsfuzz run --plan`;
- for the minimised plan, both sides' trace: every step's request, errno and output;
- the summary line: the round number, the generator version, the commit, the profile, the
  authentication, the client's kernel version and, when the round drew any, its mount options
  (`round 4242, gen 2, commit 1a2b3c4, profile sd, auth ntlm, kernel 6.8.0,
  mount-options=cache=strict,rsize=4096`), then the signature;
- the leads of §11.2;
- for a crash or hang, the DittoFS log tail (§9.5).

## 12. Running it

### 12.1 The command

```
fsfuzz fixture up --proto smb --dut ref [--auth ntlm|krb5] [--profile sd|posix]   # §3, state in /var/tmp/fsfuzz
fsfuzz fixture up --proto nfs --vers 3|4.0|4.1|4.2 --dut ref                      # §3, state in /var/tmp/fsfuzz-nfs; gen 6+ needs --vers 3
fsfuzz run   --proto smb --from 1 --count 500 [--gen 10] [--minimise=false] [--stop] [--junit FILE]
fsfuzz run   --proto smb --plan FILE              # one plan, e.g. a minimised one or a corpus entry
fsfuzz plan  --round 4242 [--gen 1]   # print, don't run
fsfuzz fixture down --proto smb|nfs
```

`run` reads the authentication and profile back from the fixture, runs §3.6's probes, then
the rounds. It exits 0 when every round passed or diverged only as
known, 1 on a new divergence, 75 when it ran fewer rounds than asked and found nothing new
(a fixture probe failed, the fixture died and could not be restarted), and 2 when it could not
start (a bad flag, no fixture state). An NFS `run` interrupted by SIGINT or SIGTERM exits 130
or 143 after stopping the fixture. 75 is the status RFC 29's `dt` grades as not run (§12.3);
a new divergence wins over rounds not run, so a run that found one fails.

An NFS `run` or `fixture up` cancelled by SIGINT or SIGTERM stops the fixture before exiting:
its mounts are unmounted, both exports unexported, and `rpc.nfsd 0` retried up to five times
until port 2049 is quiet, keeping the ownership marker and host claim until both the port is
quiet and the exports are gone. A later `fixture up` on the same boot, with any state directory
under the same parent, reclaims a server a SIGKILL or live run left behind, when this boot's
host claim names it and a recorded nfsd thread is still alive or, without a claim, its own
marker is this boot's and a recorded nfsd thread is still alive. A claim whose recorded threads
are gone is not used to stop a running server.

### 12.2 Known divergences and the corpus

- `test/fsfuzz/known-smb.yaml` and `test/fsfuzz/known-nfs.yaml` list accepted divergences,
  one entry per signature and mount option scope for their protocol, each with a `reason`
  and either an `issue` (a number or a URL) or, when DittoFS differs by design, a `spec`
  citing the rule it follows (`spec: RFC 22 §12.2`).
  `run` refuses a file with an entry that has neither, an issue that is neither a number nor
  a URL, a field it does not know, a signature and `where` listed twice, or a `where` key or
  value outside the protocol's mount domain. An explicit `--known` path that does not exist
  is refused; a DittoFS side's default protocol file may be absent and loads as empty.
  An entry excuses that signature only under the mount options it names, and only for a
  signature it names exactly, per RFC 29's grading rule that a known-failure entry
  names one check, not a class of outcomes. `where` is a map of option to value, as RFC 29
  scopes a known entry to a cell: every listed key must equal the round's effective value
  (defaults included); an entry without `where` applies to every set. This keeps a
  difference that only a drawn option explains from muting the signature everywhere. A known
  `mount:refused` entry explains why an epoch could not run, but the round is still reported
  not run (RFC 29 R10), never as a pass.
- So that a signature names one situation, not every difference in a field, an output field
  that could otherwise differ in many unrelated ways carries a class after it:

  | Divergence | Signature | Example |
  |---|---|---|
  | owner, group of a descriptor | the two normalised trustees, `ref/dut` | `getacl:owner:alice/local:user-1000` |
  | DACL, SACL | what the first differing entry differs in (`type`, `flags`, `mask`, `trustee`, `body`), else `count` of entries, `null` (one side has none) or `control` | `getacl:dacl:flags`, `setacl:readback:dacl:count` |
  | size, nlink, and in the `posix` profile perm and owner | the object's type on the reference | `stat:size:dir` |
  | DOS attributes | the bits that differ | `getdosattr:attrs:ARCHIVE` |

  Errnos (`<op>:errno:<ref>/<dut>`) and times (`<op>:mtime:<ref>/<dut>` as §9.4 relates
  them) are already narrow; an invalid FILETIME is signed `<op>:ftbtime:invalid:<side>` (§9.4).
  Three NFSv4.2 errno classes name a specific by-design or reference limitation instead of
  the two errno names: `fallocate:errno:allocate` (DittoFS refuses ALLOCATE sent by modes 0
  or ZERO_RANGE with `NFS4ERR_NOTSUPP`, RFC 21 §9.3), `ficlone_range:errno:noreflink` (the
  reference export cannot reflink or rejects unaligned CLONE ranges while DittoFS serves
  CLONE) and `setxattr:errno:enospc` (the ext4 reference cannot hold
  the larger generated xattr values).
  The class costs the minimiser nothing it should keep: a shrink that changes it reproduces
  another situation, which §11.2 records as a lead.
- `test/fsfuzz/corpus/*.plan` holds minimised plans. A plan enters the corpus when the bug it
  found is fixed, in the same change as the fix, and is replayed by every run from then on. A
  corpus plan that diverges is a regression, never a known divergence.

### 12.3 Under `dt`

`fs-fuzz` is a suite of [RFC 29](../../docs/internals/rfcs/rfc-29-test-harness.md)'s registry.
Its SMB options need `[linux, root, docker, smb-client]` and a fixture that brings up §3's DC,
reference and DittoFS and mounts both shares; its NFS options need `[linux, root, knfsd,
nfs-client, rpcbind]` (the `knfsd` control also needs `port:2049`) and export the reference
beside the DittoFS share. It reports one JUnit
test case per round (`fs-fuzz/round-<N>`), graded by `dt`
like every other suite: `run --junit FILE` writes each round as a JUnit test case, which the
suite's `junit` format reads, with `time` the original round's wall seconds (excluding any
stability replay or minimisation). A round that passed, or met only known divergences, passes; one
with a new divergence fails, its message the signature, the step and §11.4's report directory;
one not run is skipped, with why. The file is rewritten after every round, so a run stopped
part way still reports the rounds it finished. One test per corpus plan
(`fs-fuzz/corpus/<file>`) comes with the corpus replay of §12.2, which `run` does not do yet. Rounds the run was meant to run and did not are reported as not run
(RFC 29's R10), so a fixture that dies at round 40 of 300 is not green: `run` exits 75, which
`dt` grades as not run (RFC 29 §4.6), and so does a failed probe (§3.6).

The suite runs nightly on a random block of rounds: the start is drawn from `/dev/urandom` and
logged with the range and commit, so a failure replays with
`fsfuzz run --proto <proto> --dut <ref|dfs> --gen <report's gen> --from <round> --count 1`
or from the round's minimised plan when the report has one (the NFS cells run
`--minimise=false`, so they have no minimised plan and replay from `--gen`/`--from` or
`original.plan`); `original.plan` is written before it, and the report records both its
generator version and its commit. The block's size is fitted into the cell's budget from the
round cost measured or estimated for that cell. With `--stop`, the rounds after the first divergence are not reported as not
run, because the run exits 1 on that divergence rather than finishing the block. The DittoFS
base cell stays not run, and off the workflow's schedule, until the node serves SMB. The NFS
cells `fs-fuzz/knfsd` and `fs-fuzz/nfs` run random blocks. The reference control compares
knfsd with itself on a block sized from hosted measurements; the DittoFS cell compares a
DittoFS share with the knfsd reference on a block sized from hosted-runner samples; it
starts non-blocking and stops at the first untriaged divergence; the observed directory-size
and flock divergences are handled by the comparer and `known-nfs.yaml`. Both NFS cells run
generator 6, whose v4 epochs draw NFS 4.0 and 4.1 on a v3 base (generator 10 includes v4.2
and the widened domains, so its timing run is the one that adds v4.2 and the new steps).
New divergences are triaged as they appear with the report's original plan (§12.4; both NFS
cells run `--minimise=false`).

At the end of a `run`, a mount-option coverage table is written to
`{reports}/mount-options.txt` and its path is printed: for every option and value the run's
generator can draw, the rounds whose effective set had it and how they ended, so a nightly
says what it explored and marks a value it never drew. Rounds are drawn in `MountEpoch`
groups, so a run aligned to an epoch boundary puts every round of a set under one value; a
run that starts mid-epoch counts only the rounds it ran.

The same file ends with a round timing section: the median and p90 seconds of a same-set
round, the first round after an option-set change (which includes the remount hook and the
first sign-in on the fresh mount), and the remount hook itself, including the SMB Kerberos
fixture work. Workers are closed and respawned every round, not only after a change, so
that close is part of every round's duration. The section is written for every
uninterrupted run with at least one round, even when no round qualified for a timing class.
It counts completed rounds that neither failed, diverged nor met a known divergence, and
filters the remount hook row the same way; because a value that tends to meet a known
divergence drops out, some option sets can be under-sampled in a DittoFS run. The command
mounts the fixed set before round 1, so the first round remounts only when its drawn set
differs from the fixed set, and the startup mount itself is not timed. Besides a failed
remount retry, a failed `ResetDut` or recovery remount leaves the mount unknown, and
minimisation can change the mounted option set; the next round then counts as
first-after-change though its drawn set did not change. A same-set round's p90 may include
a recovery remount (`serverino` loss or a `ResetDut` in cleanup), which is not separated
from the round time.

To measure the remount cost, run epoch-aligned rounds on `--dut ref` under SMB
`--auth ntlm`, SMB `--auth krb5` and NFS on a v3 base; generator 5 is the latest that
changes options without drawing NFS versions; generator 6 draws `vers` and no squash, and
generator 7 adds the NFS client options on top. Any of these yields both classes of round.
Aim for at least ten
option-set changes (a quarter of epochs keep
the fixed set, so that is roughly 120-150 rounds; 300 rounds is a cautious target for a
steadier p90). The difference between a first-after-change round and a same-set round
estimates the cost the nightly pays per epoch, but plan cost varies, so use the remount
hook median as a floor (the hook excludes the worker close, which every round includes).
Size the block from the measured block wall time when a full-cell sample exists. Otherwise
size from the p90 (not the median) so `rounds * same-set cost + remounts * extra` fits the
cell's test timeout with headroom, remembering that the remount count includes retries
triggered without a drawn-set change.

Measured on ditto on 2026-12-21 (ditto-run job 1298, commit `4b1728419`, 300 rounds from
1000, `--gen 5`, `--dut ref`, all cells 0 diverged and 0 not run; later commits only harden
the krb5 backup/restore, which adds negligible work to its remount hook):

| Cell | same-set median (p90) | first-after-change median (p90) | remount hook median (p90) |
| --- | --- | --- | --- |
| SMB ntlm | 0.517s (2.083s) | 0.651s (2.358s) | 0.031s (0.036s) |
| SMB krb5 | 0.856s (2.464s) | 1.152s (2.884s) | 0.120s (0.125s) |
| NFSv3 | 1.033s (12.124s) | 1.217s (12.138s) | 0.056s (0.066s) |

Each row has n=272-273 same-set rounds and n=27 first-after-change/remount samples.

The remount term is small enough that `MountEpoch = 10` remains the choice for generators
2 through 10; no new generator is needed. The ditto NFSv3 same-set p90 of 12.1 s is much
larger than its median; separately, a hosted generator 6 reference-cell sample (2026-12-22,
commit `0cce94736`, run 51094681934) showed the hosted block fits: 800 rounds passed in a
10m0s cell (~9m12s block; same-set median 0.416 s, p90 1.455 s a round) with 616/110/74
passed rounds at vers 3/4.0/4.1 and 0 not run; a second run (51097032436, commit `f70b44ecc`) passed 800 in a
7m43s cell with vers 640/50/110. Two hosted DittoFS trials (runs 51094681934 and
51097032436) stopped after 8 and 131 rounds at vers 3 on the unstable
`lstat:mtime:advanced/unchanged` divergence (#8718; both at `ac=yes`), so no DittoFS v4 round has
run yet; watch the vers rows for a version never drawn. Both 800-round reference samples and
both DittoFS trials predate #8646's per-file tree-setup fsync. A generator 10 NFS timing run is
still pending before its v4.2 and widened-domain epochs join the nightly.


### 12.4 Opening an issue for a divergence

An issue opened for a divergence the fuzzer found carries:

- the report's **summary line** (§11.4): round, generator version, commit, profile,
  authentication, kernel;
- the **minimised plan** (`minimized.plan`) whenever the report has one (minimisation ran,
  even if capped by its budget), otherwise the original plan (`original.plan`), pasted
  whole.

The plan is the reproducer. It is self-contained — the tree, the round root and every step
with its arguments are in it — and runs with `fsfuzz run --plan` on any fixture with the
issue's profile and authentication, without regenerating anything. The round number and the
generator version name the plan the run drew (`fsfuzz plan --round N --gen G` prints the
original again); the commit fixes the comparator, the fixture and the DittoFS that gave the
verdict. When the bug is fixed, the same plan enters the corpus (§12.2).

## 13. Alternatives considered

**Shell commands instead of system calls.** A `bash` step per operation and `su` for users is
quick to write. Rejected: a shell command bundles several system calls with its own flags
(`echo >` is `O_WRONLY|O_CREAT|O_TRUNC`, always), so the flags under test are not parameters;
and `su` per step opens a new SMB session per step, which tests session setup 12 times per
plan and nothing else more often.

**A user-space SMB client (go-smb2) instead of the kernel's.** It would compare NT statuses
instead of errnos, and reach share modes, create dispositions, alternate data streams,
oplocks, leases and delete-on-close that the kernel client never sends, with no root and no
second machine. Rejected for generator version 1 because the requirement is system calls, and
because the kernel client is what Linux users actually run; kept as the obvious **second
driver**: §7's operations are defined so that a wire driver can implement them with the same
plans, and add its own SMB-only operations.

**Windows Server as the reference.** The real specification of Windows ACL semantics; where
Samba differs from Windows, a Windows reference would be right. Wanted, but no Windows server
is available to the project. When one is, it is a second `ref` that passes §3.6's probes, and
nothing else in this design changes.

**RFC 19's model as the oracle instead of a second server.** Exact where the model is
complete, but it evaluates DittoFS against DittoFS's own reading of the specification, so it
cannot catch a shared misunderstanding. Samba is an independent reading. RFC 19's model tests
remain where they are.

**A seed per campaign, beside the round number.** It would let two runs explore different
plans from the same round numbers. Rejected: "test N" would then need a second number to mean
anything, and the round number alone already gives unlimited fresh plans by running further.

**Random values instead of finite domains.** Rejected by requirement R9, and for a reason
beyond file size: a divergence found with offset 1 048 579 is one nobody recognises as
"1 MiB plus three", and minimisation cannot shrink a value it has no order on.

## 14. Risks

- **The client hides differences.** errno is a lossy image of the NT status; the client also
  answers some calls itself, retries others (a sharing violation on `unlink` becomes a rename
  and a delete-on-close), and its behaviour changes with the kernel. Mitigation: every report
  carries the kernel version; a wire driver (§13) is the eventual cure.
- **Samba is wrong.** Every Samba bug becomes a known divergence to triage. Mitigation: the
  known list carries reasons, so a "Samba is wrong" entry has to say why; repeated Samba bugs
  in one area are reported upstream.
- **Allocation noise.** §9.4's admissibility rule exists for blocks and holes; if notes turn
  out to hide real bugs, the rule narrows.
- **Fixture cost.** Four parts, a second machine, a domain join: the suite is the most
  expensive in the registry to bring up. Mitigation: one fixture runs thousands of rounds, and
  rounds are cheap once it is up.
- **Boundaries move.** DittoFS's chunk and block sizes are still settling (the code and RFC 2
  disagree today, which is why both are points). Each change is a new generator version, so
  old reports stay reproducible, but plans of the old version stop testing the new
  boundaries.

## 15. Plan

Each step ships on its own and is useful alone.

1. **Fixture.** DC with carol, fuzzers, per-user keytabs and the servers' DNS names; Samba
   member reference with §3.2's configuration on a loop ext4 and the security privilege
   granted; DittoFS joined; the client host's mounts and credentials under NTLM and Kerberos;
   §3.6's probes.
2. **Workers and the core operations.** The worker protocol, handle slots, `open`, `close`,
   `pread`, `pwrite`, `stat`, `fstat`, `mkdir`, `rmdir`, `unlink`, `readdir`; lockstep
   execution and comparison; the plan file format and `fsfuzz run --plan`. Hand-written plans
   only: this step is useful as a differential test runner before any fuzzing.
3. **Generator version 1.** Round-number seeding (§5.1), domains (§6), shape and bias (§5.2,
   §5.4), `fsfuzz plan`.
4. **Security descriptors.** The descriptor codec and normaliser, `getacl`, `setacl`,
   `setowner`, the ACL and SACL generators (§8), round roots and cleanup (§10).
5. **Locks and DOS attributes.** §7.5 and §7.4's DOS and creation-time operations, with the
   overlap bias.
6. **The rest of §7.** Truncate, fallocate, lseek, copy, clone, rename, link, xattrs, times;
   the `posix` profile with `chmod` and `chown`.
7. **Minimisation.** Replay, step removal, parameter shrinking, reports.
8. **Harness.** The `fs-fuzz` suite, `known-smb.yaml`, `known-nfs.yaml`, the corpus, JUnit
   results. The SMB and NFS controls run nightly, the NFS DittoFS cell runs nightly
   non-blocking, and the SMB DittoFS base cell waits for the node.

Generator version 1 is released at the end of step 6, once every operation it draws exists;
until then the generator is unreleased and may change freely.

## 16. Open questions

1. ~~**The cost of a round**~~ Settled: two hosted SMB samples measured 1.13 s and 0.73 s a
   round, and the nightly SMB block is 900 rounds, sized from the slower one within the
   30-minute test limit (§12.3). The 2026-12-21 clean measurement (§12.3) puts the remount
   hook at 31-120 ms and the first-after-change extra at 134-296 ms per epoch, so the
   remount term does not require changing `MountEpoch = 10` or resizing the SMB block.
   The NFS reference control runs 800 generator 6 rounds: two hosted samples took 10m0s
   and 7m43s with 0 not run and vers 3/4.0/4.1 coverage (616/110/74 and 640/50/110); the
   earlier generator 5 samples of 0.52-1.05 s a round gave ~14 min at the slowest. The NFS
   DittoFS cell runs 200 rounds, sized from three generator 5 hosted-runner samples of
   3.12-3.29 s a round (~11.5-12 min cells); its generator 6 v4 cost is untimed.
2. **Which combinations of profile and authentication** a scheduled run covers. The nightly
   control runs the defaults, `--auth ntlm --profile sd`; every one of the four is runnable by
   hand, and a scheduled krb5 or posix combination is still open (§12.3).
