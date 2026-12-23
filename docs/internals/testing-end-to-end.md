# End-to-end tests: one suite, the scenarios and the Go tests

DittoFS has one end-to-end suite, `e2e` in [`test/suites.yaml`](../../test/suites.yaml), with two
kinds of cell: the Go tests in [`test/e2e`](../../test/e2e), which mount through the kernel's NFS
client as root, and the system scenarios in [`test/scenarios`](../../test/scenarios/README.md), its
`e2e/system` cells, bash scripts that drive a server in a rootless podman container through
userspace clients. This page records which checks are the scenarios', why each Go test stays, when
one goes, and how to measure each kind's code coverage.

**Counted at:** develop `830c75863`, 23 December 2026. The counts move as scenarios land: recount
them before deleting a Go test.

## Contents

- [The decision](#the-decision)
- [The two kinds of cell](#the-two-kinds-of-cell)
- [How the rows are counted](#how-the-rows-are-counted)
- [Coverage](#coverage)
- [What only the Go tests check](#what-only-the-go-tests-check)
- [Each Go test](#each-go-test)
- [What a scenario could still take over](#what-a-scenario-could-still-take-over)
- [When a Go test goes](#when-a-go-test-goes)
- [Measuring each kind's code coverage](#measuring-each-kinds-code-coverage)
- [The rows](#the-rows)

## The decision

From 23 December 2026, replacing the plan of 10 December to delete `test/e2e` once the scenarios
check everything it checks:

- The scenarios and the Go tests are one suite, `e2e`, in one registry entry. `dt run e2e` and
  its Go options run the Go tests, `dt run e2e/system` the scenarios. A merge or nightly run has
  both; a pull request runs the Go tests alone, since the scenarios start at `merge`.
- Bash is the default (#8151): a check that a scenario can make is a scenario. A Go test is for
  what bash cannot give: concurrency, or timing the shell's own overhead hides; an operation no
  command-line tool exposes; scale; or a real client's API and state. Today that is mostly a
  kernel client (NFSv4.1 and v4.2, Kerberos, RPC-over-TLS, close-to-open, recovery across a
  restart) or the `test/stress` driver over one ([Each Go test](#each-go-test)).
- A Go test is deleted once the scenarios check all of it, as
  [When a Go test goes](#when-a-go-test-goes) says. Kernel NFS is not ported into the scenarios:
  the 42 to 62 hours that took buy no check the Go tests do not already make.
- A new check that only a kernel mount shows still goes in `test/e2e`
  ([`CLAUDE.md`](../../CLAUDE.md#writing-tests), "E2E").

## The two kinds of cell

| | Go tests (`e2e` and its Go options) | Scenarios (`e2e/system`) |
|---|---|---|
| Written in | Go, `-tags=e2e`; 18 tests | bash, one command per line; 53 scenarios, 16 of them NFS only (`NN-nfs-*.sh`) |
| Clients | the kernel's: NFSv3, v4.0, v4.1, v4.2, Kerberos, RPC-over-TLS | userspace: libnfs 5.0.2 (NFSv3 and v4.0), smbclient, libsmb2. Nothing mounts |
| Runs | as root, on hosted runners | in a throwaway rootless podman container, on the dedicated host |
| In CI | the plain cell after every merge and nightly; `kerberos`, `tls` and `second-user` on pull requests that touch their files; `restart-drain` after every merge; `restart`, `stress` and `stress-scenarios` nightly | the 16 NFS scenarios after every merge and nightly (`select` in `test/suites.yaml`). The SMB scenarios wait for RFC 22 (roadmap v1.1) |
| Known failures | none: a failing Go e2e test is fixed | [`known.yaml`](../../test/scenarios/known.yaml) |
| On develop | every cell green (22 December nightly, `69d7ce77b`) | 16 passed, 0 known (`system (dedicated)` on `faa5ce757`) |

## How the rows are counted

- **Rows.** 82 capabilities in 14 areas, one per behaviour a user or operator relies on. Each kind
  of cell gets Full, Partial or nothing per row; "weighted" counts Partial as half. The scenarios
  count as one.
- **Go tests:** what they assert. All of them pass.
- **Scenarios, by design:** what each of the 53 scenarios asserts if it runs to its end.
- **Scenarios, today:** what the nightly's selection, `[0-9][0-9]-nfs-*.sh`, checks on develop.
  The merge tier's `[0-8][0-9]-nfs-*.sh` picks the same 16 files. All 16 pass, so every line
  counts. The SMB scenarios are not selected, so they count for nothing today.
- Levels are read from the tests' and scenarios' assertions, not from coverage runs.
- **Since 15 December** (`4869dba0a`): 28 and 75, then known failures at their last check, pass
  since the MOUNT of a directory inside a share was fixed (#8252). That check, an NFSv3 read through
  such a mount, falls under NFS-01, already Full, so no row moves. No test or scenario was added
  or removed in either kind: the counts below are the 15 December ones.

## Coverage

| | Rows covered | Share | Weighted |
|---|---|---|---|
| Go tests | 43 of 82 (32 Full, 11 Partial) | 52% | 46% |
| Scenarios, by design | 66 of 82 (57 Full, 9 Partial) | 80% | 75% |
| Scenarios, today | 40 of 82 (19 Full, 21 Partial) | 49% | 36% |
| Either, by design | 82 of 82 | 100% | 97% |
| Either, today | 57 of 82 | 70% | 59% |

| Overlap | By design | Today |
|---|---|---|
| Both | 27 | 26 |
| Go tests only | 16 | 17 |
| Scenarios only | 39 | 14 |
| Neither | 0 | 25 |

Without the 7 SMB and cross-protocol rows (75 rows): the Go tests 43 (57%, weighted 50%), the
scenarios by design 59 (79%, weighted 73%) and today 40 (53%, weighted 39%).

| Area | Rows | Go tests | Scenarios today | Scenarios by design | Go tests only, by design | Go tests only, today |
|---|---|---|---|---|---|---|
| Install, start, keys | 3 | 3 | 3 | 3 | 0 | 0 |
| Control plane | 12 | 8 | 11 | 11 | 1 | 1 |
| Identity and permissions | 13 | 12 | 8 | 9 | 4 | 5 |
| NFS protocol | 6 | 6 | 2 | 2 | 4 | 4 |
| NFS state and recovery | 5 | 4 | 2 | 2 | 3 | 3 |
| File operations | 6 | 6 | 5 | 5 | 1 | 1 |
| Journal and restart | 4 | 2 | 2 | 3 | 1 | 1 |
| Remote store (S3) | 7 | 0 | 2 | 7 | 0 | 0 |
| GC and dedup | 7 | 0 | 1 | 7 | 0 | 0 |
| Shares and stores | 4 | 0 | 2 | 4 | 0 | 0 |
| Transforms | 2 | 0 | 2 | 2 | 0 | 0 |
| Snapshots and recycle bin | 4 | 0 | 0 | 4 | 0 | 0 |
| SMB and cross-protocol | 7 | 0 | 0 | 7 | 0 | 0 |
| Soak and stress | 2 | 2 | 0 | 0 | 2 | 2 |
| **Total** | **82** | **43** | **40** | **66** | **16** | **17** |

Most of what the scenarios check today is Partial for one reason: the default build has no
offload, so no block reaches the bucket, and the remote store, GC, dedup and transform rows can
check only what a client sees. The rows past that wait for a build with offload and for SMB.

## What only the Go tests check

**By design, 16 rows.** They stay the Go tests' alone even when every scenario runs to its end.
14 need a kernel NFS client, or a long Go driver over one: rootless podman cannot mount, and
libnfs 5.0.2 speaks only NFSv3 and v4.0. The other two, NFS-05 and ID-02, only lack a scenario.

| Row | What | Go test | What the scenarios lack |
|---|---|---|---|
| NFS-03 | NFSv4.1 sessions | `TestAdmissionNFS`, `TestNFSRestartV41Session`, `TestNFSCloseToOpen`, the Kerberos, TLS and stress tests | a v4.1 client |
| NFS-04 | NFSv4.2 | `TestNFSCloseToOpen`, `TestNFSCopyAcrossNamespaces` | a v4.2 client |
| FO-05 | COPY across namespaces gets NFS4ERR_XDEV, the client falls back, the bytes are intact | `TestNFSCopyAcrossNamespaces` | v4.2 and `copy_file_range` |
| LK-04 | Close-to-open between two clients; a delegation recall ends within 30 s | `TestNFSCloseToOpen` | two kernel clients |
| LK-01 | NFSv4 byte-range locks conflict across clients | `TestNFSRestartV41Session`, `TestNFSRestartV40Writer` | a lock tool |
| LK-03 | After a restart, v4.1 sees BADSESSION then exactly one EXCHANGE_ID; v4.0 sends exactly one SETCLIENTID, counted in a capture | the same | a kernel client and tshark |
| JR-01 | A clean restart under four tar extractions on an NFSv3 hard mount, then `diff -r` | `TestNFSRestartDrain` | a hard kernel mount, which resends |
| NFS-05 | NFS and MOUNT served over TCP only, never UDP | `TestNFSOverUDP` | nothing but the check: a UDP probe would do |
| NFS-06 | RPC-over-TLS: required and opportunistic, a certificate replaced live, ciphertext on the wire | `TestTLSNFSv41Capture`, `TestTLSNFSv41CertificateReplaced`, `TestTLSNFSv41Require` | tlshd and kernel TLS |
| ID-09 | Kerberos krb5, krb5i, krb5p over NFSv3 and v4.1: the identity from the ticket, groups from the record, krb5p private on the wire | `TestKerberosNFSv3`, `TestKerberosNFSv41Flavors` | a KDC and rpc.gssd |
| ID-10 | A share requiring a ticket: AUTH_SYS refused, SECINFO offers Kerberos only | `TestKerberosNFSv41Negotiation` | the same |
| ID-11 | Keytab rotation keeps GSS contexts and serves new principals | `TestKerberosNFSv41KeytabRotation` | the same |
| CP-10 | The keytab through the API: a mount refused before it is set, then set and replaced | `TestKerberosNFSv3`, `TestKerberosNFSv41*` | the same |
| ID-02 | A user's own grant of `none` overrides its group's; deleting it falls back to the group | `TestAdmissionNFS` | nothing but the scenario: libnfs could do it |
| RO-01 | A 20 min soak (fio and untar, NFSv3 and v4.1): no unmapped errors or panics, pools and goroutines back to their baseline | `TestStressNFSSoak` | kernel mounts and the metrics endpoint |
| RO-02 | Seeded, model-checked workloads over four clients and a restart, NFSv4.1 and v3 | `TestStressScenarios` | the `test/stress` driver over kernel mounts |

**Today, 1 more row.** ID-13, several users writing and deleting on one share: scenario 32
checks it past its first SMB call, and 35 runs only 32's sign-in.

**Where the Go tests check more, 5 rows.** Both kinds cover them, the Go tests fully and the
scenarios today in part:

- CP-01, users: no scenario lists or deletes one.
- CP-03, grants: no scenario grants to a group or to everyone, or grants `none`.
- ID-03, roles grant no data access: 33 refuses uid 0, but no scenario tries a role holder over NFS.
- ID-08, the gids sent decide group access: 35 checks that the gid sent becomes a new file's
  group, but no scenario is admitted or refused by a group grant alone.
- LK-02, lock reclaim in the grace: 75 waits out the grace after a crash, but reclaims no lock
  and sees no conflicting lock refused.

So 22 rows are checked whole only by the Go tests: the 16, ID-13 and these 5.

## Each Go test

None of the 18 is checked whole by the scenarios today, so none is deleted. A row both kinds cover
is not enough: a Go test goes only when a scenario makes each of its checks, with the same input
and the same outcome. 16 need a kernel client or the `test/stress` driver over one. Two need
neither, and go once a scenario checks them
([What a scenario could still take over](#what-a-scenario-could-still-take-over)).

| Test | Cell (when) | Rows | What the scenarios check of it | Why it stays |
|---|---|---|---|---|
| `TestAdmissionNFS` | `e2e` (after a merge) | CP-03, ID-01 to ID-06, ID-08, NFS-01, NFS-03, FO-06 | 28, 33, 34 and 35, over libnfs NFSv3 and v4.0: ID-01, ID-04 to ID-06, uid 0 refused (ID-03, in part), chmod (FO-06) | its NFSv4.1 run (NFS-03); and over NFSv3, a user's own `none` over its group's grant (ID-02), a role holder refused data (ID-03), a group grant alone (ID-08) |
| `TestAdmissionArranges` (`test/e2e/helpers`) | `e2e` | CP-01, CP-03, CP-04 | 16: a share created, applied and deleted (CP-04) | no scenario lists or deletes a user, or grants to a group or to everyone; needs no kernel client |
| `TestStartRefusesAMissingProtocolKeyFile` | `e2e` | IN-01, IN-02 | 15: a start with the wrong passphrase refused on the storage key | no scenario starts with a missing protocol key file, or checks that a refused start prints no panic; needs no kernel client |
| `TestNFSCloseToOpen` | `e2e` | LK-04, NFS-03, NFS-04 | nothing | two kernel clients, NFSv4.1 and v4.2 |
| `TestNFSOverUDP` | `e2e` | NFS-05 | nothing | a kernel mount asking `proto=udp`; its probe of the NFS and MOUNT ports over UDP needs no kernel client |
| `TestNFSCopyAcrossNamespaces` | `e2e` | FO-05, NFS-04, CP-05 | 14, 15 and 53: stores and namespaces (CP-05) | NFSv4.2 COPY and the client's `copy_file_range` fallback |
| `TestKerberosNFSv3` | `e2e`, `kerberos` (pull requests) | CP-10, ID-08, ID-09, ID-12, ID-13 | 35: a new file's owner and group over AUTH_SYS (ID-12) | Kerberos: a KDC and rpc.gssd |
| `TestKerberosNFSv41Flavors` | `e2e`, `kerberos` | ID-09 | nothing | the same |
| `TestKerberosNFSv41Negotiation` | `e2e`, `kerberos` | ID-10 | nothing | the same |
| `TestKerberosNFSv41KeytabRotation` | `e2e`, `kerberos` | ID-11, CP-10 | nothing | the same |
| `TestNFSRestartDrain` | `restart-drain` (after a merge) | JR-01, IN-03, NFS-01, FO-01 | 02, 15, 47 and 75: files written, read back after a restart (IN-03, FO-01) | a hard kernel mount resending through a drained restart |
| `TestNFSRestartV41Session` | `restart` (nightly) | LK-01 to LK-03, NFS-03, IN-03 | 75: a crash restart that waits out the grace, reclaiming no lock | kernel clients' lock recovery, counted in a capture |
| `TestNFSRestartV40Writer` | `restart` (nightly) | LK-01 to LK-03, NFS-02 | the same | the same |
| `TestTLSNFSv41Capture` | `tls` (pull requests) | NFS-06 | nothing | tlshd and kernel TLS |
| `TestTLSNFSv41CertificateReplaced` | `tls` | NFS-06 | nothing | the same |
| `TestTLSNFSv41Require` | `tls` | NFS-06, CP-06 | 14: store and namespace settings (CP-06, in part) | the same |
| `TestStressNFSSoak` | `stress` (nightly, non-blocking) | RO-01, FO-02 | 29: a 2 GiB file with checksums (FO-02) | kernel mounts under fio, and the metrics endpoint |
| `TestStressScenarios` | `stress-scenarios` (nightly) | RO-02, FO-01 to FO-04, JR-03, IN-03 | 02, 15, 28, 29, 47, 49 and 75 (FO-01 to FO-04, JR-03, IN-03) | the model-checked `test/stress` driver over kernel clients |

`TestSecondUser` (`cmd/dfsctl/e2e_test.go`, cell `e2e/second-user`) carries the `e2e` tag but
tests the CLI, not a row here; it stays.

## What a scenario could still take over

Each runs in the rootless harness as it is, with the NFS calls through libnfs, NFSv3 and v4.0, and
`uid=` and `gid=` in the URL. About 4 to 5 h in all:

- **A grants scenario** beside 34 and 35 (2 to 3 h): a user's own `none` over its group's grant
  (ID-02), a role holder refused data access (ID-03), access through a group grant alone (ID-08),
  two users writing and deleting on one share (ID-13), and users listed and deleted and grants to
  a group and to everyone (CP-01, CP-03). Then `TestAdmissionArranges` goes, and
  `TestAdmissionNFS` keeps only its NFSv4.1 run.
- **A UDP probe** of the NFS and MOUNT ports (1 h, NFS-05). `TestNFSOverUDP` then keeps only its
  kernel mount over UDP.
- **A start with a missing protocol key file**, in 15 (1 h): the refusal names the protocol key
  and prints no panic. Then `TestStartRefusesAMissingProtocolKeyFile` goes.

## When a Go test goes

A Go test is deleted, in the pull request that adds or extends the scenarios that check it, once:

1. a scenario in the nightly's selection makes each of its checks, with the same input and the
   same outcome, not only a check on the same row;
2. those scenarios pass on develop, with no known failure stopping one before the check;
3. that pull request updates this page's rows and the test's line in
   [Each Go test](#each-go-test).

## Measuring each kind's code coverage

The base Go cell, `e2e`, is measured by the weekly run; the scenarios have only the manual
procedure below, and no figures have been recorded yet. The behaviour figures above count
behaviours, not statements.

**The Go tests** (on Linux with root and a kernel NFS client: a GitHub runner through the weekly
workflow or a manual dispatch of a branch, or the dedicated host through its queue):

- `dt run e2e --tier nightly --coverage` runs the base e2e cell with its `dfs` built under
  `{bin}/cover` with `-cover -covermode=set -coverpkg=./pkg/...,./internal/...,./cmd/dfs/...`.
  The cmd/dfs package must be in `-coverpkg`: otherwise `go build -cover` silently writes no
  covmeta or covcounters. `GOCOVERDIR` and `DT_COVERAGE=1` are passed to the base cell only;
  its fixture raises the stop grace to `haltGrace`, writes a `dfs-start.<pid>` marker for each
  server start and checks its own server pid's `covcounters.*` on `Stop`/`Halt`, while dt
  checks every recorded start marker before running `go tool covdata textfmt` after the
  cell's `go test` commands, writing `{out}/coverage.txt` in set mode. Server processes a test
  starts directly
  from `helpers.Binary`, outside the fixture, have their counters included in
  the profile, but their starts are not recorded or checked. A base-cell test
  must not `Kill` a covered fixture server: SIGKILL loses its counters, so
  the cell writes no profile.
- The weekly [`coverage.yml`](../../.github/workflows/coverage.yml) includes that cell alongside
  unit, integration, journal-conformance, engine-conformance and adapter-conformance.
- `dt coverage merge` and `dt coverage summary` union and summarise profiles once they exist.

**The scenarios** (about 1 h of setup and 15 min of run, on the dedicated host, through its
queue):

1. In a local copy of `setup.sh`, for this run only, since the file is frozen: add the same cover
   flags to its `go build` of `dfs`, and set `GOCOVERDIR` to a directory per scenario under
   `/cache` for `dfs init` and for the `dfs start` in `lib/tools/dfs-server`. Not under `/logs`:
   each scenario's run directory is removed before the next.
2. Run `dfs-server stop` after each scenario. `dfs-server kill` in 47 and 75 loses only the
   killed process's counters.
3. `go tool covdata merge` the scenarios' directories, then `textfmt` and `dt coverage summary`
   as above.

Today this measures the 16 NFS scenarios. The by-design figure waits for SMB and a build with
offload.

**Both.** `test/harness/bin/dt coverage merge -o union.txt <e2e-out>/coverage.txt system.txt`
gives the union, where `<e2e-out>` is the base cell's `{out}`. The blocks only one of the two
set-mode profiles marks take a short awk over them.

**Reach by area.** Read from the code each kind drives beyond its start-up, not
from a run: only the Go tests drive RPCSEC_GSS and the TLS certificates; only the scenarios drive
the settings today, and by design SMB, the remote store and syncer, and the transforms too. Neither
drives the KMIP key provider, netlogon, or NLM and NSM (the Go tests mount NFSv3 with `nolock`).

## The rows

Levels: F Full, P Partial, - none. "Scenarios" lists the nightly's NFS scenarios first, then,
after "SMB:", the others that check the row by design.

| ID | Capability | Go | Today | By design | Scenarios |
|---|---|---|---|---|---|
| | **Install, start, keys** | | | | |
| IN-01 | `dfs init` and start with local key files, API ready, first sign-in | P | P | P | `setup.sh` |
| IN-02 | A start with a broken key setup refuses, naming the key, with no panic | F | F | F | 15; SMB: 12 |
| IN-03 | A clean stop and start keep users, stores and shares, and serve again | F | F | F | 15, 47, 75; SMB: 10, 12, 41, 57 |
| | **Control plane** | | | | |
| CP-01 | Users: create with a uid, set a password, list, delete | F | P | P | `setup.sh`, 35; SMB: 31, 32 |
| CP-02 | Groups with a gid, and membership | P | P | P | `setup.sh`, 35; SMB: 31, 32 |
| CP-03 | Grants: put, read, delete; user, group and everyone; none, read, read-write | F | P | P | `setup.sh`, 34; SMB: 30 |
| CP-04 | Shares: create with a namespace and an export policy, wait until applied, delete | F | F | F | 16; SMB: 45 |
| CP-05 | Remote stores and namespaces: create, list, get, update; prefix and encrypts | P | F | F | 14, 15, 53; SMB: 10, 11 |
| CP-06 | Settings: unknown keys and bad values refused, values kept at their scope | P | P | F | 14 (store and namespace scopes); SMB: 10, 13, 90 |
| CP-07 | A used namespace's bucket and prefix cannot change | - | F | F | 14; SMB: 10 |
| CP-08 | Two namespaces on one bucket and prefix are refused | - | F | F | 14; SMB: 11 |
| CP-09 | Adapters: enable NFS and SMB, set their ports | P | P | P | `setup.sh` |
| CP-10 | The Kerberos keytab through the API: set, applied, deleted, replaced | F | - | - | |
| CP-11 | Roles: a viewer signs in but is refused admin-only operations | - | F | F | 35; SMB: 32 |
| CP-12 | Share quiesce and resume | - | P | P | 16; SMB: 45, 72 |
| | **Identity and permissions** | | | | |
| ID-01 | A caller with no grant is refused; a granted caller is admitted | F | F | F | 33 |
| ID-02 | A user's own grant of `none` overrides its group's; deleting it falls back to the group | F | - | - | |
| ID-03 | Roles and the bootstrap administrator grant no data access | F | P | P | 33 (uid 0 refused, no role tried) |
| ID-04 | A grant change reaches clients already connected | F | F | F | 34; SMB: 30 |
| ID-05 | Read access: reads succeed, writes are refused | F | F | F | 34; SMB: 30 |
| ID-06 | Root has no implicit access | F | F | F | 33 |
| ID-07 | A caller with no grant is refused at MOUNT, not only later | - | F | F | 33 |
| ID-08 | AUTH_SYS: the uid and gids sent decide group access | F | P | F | 35 (the gid sent becomes the file's group); SMB: 31 |
| ID-09 | Kerberos krb5, krb5i, krb5p over NFSv3 and v4.1 | F | - | - | |
| ID-10 | A share requiring a ticket: AUTH_SYS refused, SECINFO offers Kerberos only | F | - | - | |
| ID-11 | Keytab rotation keeps GSS contexts and serves new principals | F | - | - | |
| ID-12 | The owner and group of a new file, also across SMB and NFS | P | P | F | 35 (NFS only); SMB: 31 |
| ID-13 | Several users writing and deleting on one share | P | - | F | SMB: 32 |
| | **NFS protocol** | | | | |
| NFS-01 | NFSv3: mount and file operations | F | F | F | 02, 29, 33, 47, 49 and most others |
| NFS-02 | NFSv4.0 | F | F | F | 02, 27, 28, 34, 35, 48, 75; SMB: 00, 20, 21, 23, 24, 25, 30, 31, 43, 62, 70, 71, 73 |
| NFS-03 | NFSv4.1 sessions | F | - | - | |
| NFS-04 | NFSv4.2, COPY | F | - | - | |
| NFS-05 | NFS and MOUNT served over TCP only, never UDP | F | - | - | |
| NFS-06 | RPC-over-TLS | F | - | - | |
| | **NFS state and recovery** | | | | |
| LK-01 | NFSv4 byte-range locks conflict across clients | F | - | - | |
| LK-02 | Lock reclaim in the grace after a restart; conflicting locks refused through it | F | P | P | 75 (waits out the grace, no reclaim); SMB: 73 |
| LK-03 | Client recovery after a restart: v4.1 BADSESSION then one EXCHANGE_ID; v4.0 one SETCLIENTID | F | - | - | |
| LK-04 | Close-to-open between two clients; a delegation recall ends in bounded time | F | - | - | |
| LK-05 | A file deleted while open stays readable through it; its blocks go after the close | - | P | F | 48 (blocks not checked); SMB: 43 |
| | **File operations** | | | | |
| FO-01 | Create, write, read back, list, rename, remove files and directories | F | F | F | 02; SMB: 00, 73 |
| FO-02 | Large files, with checksums | P | F | F | 02, 29 (2 GiB); SMB: 00, 91, 92 |
| FO-03 | Truncate, shrink and grow: zeros past the cut, over NFS and SMB | P | P | F | 49 (NFS only); SMB: 24, 25, 26, 46 |
| FO-04 | Many clients creating in one directory; listings past one page | P | F | F | 28; SMB: 21 |
| FO-05 | Copy between namespaces: COPY refused NFS4ERR_XDEV, the client falls back | F | - | - | |
| FO-06 | chmod and attributes through the client | P | P | P | 28; SMB: 21 |
| | **Journal and restart** | | | | |
| JR-01 | A clean restart under live kernel mounts: requests drained and resent, nothing lost | F | - | - | |
| JR-02 | A crash restart: journal replay before serving; names, sizes and bytes intact | - | F | F | 47, 75; SMB: 44, 73 |
| JR-03 | A clean restart: data and names survive, read through a new mount | F | F | F | 15, 47, 75; SMB: 10, 12, 41 |
| JR-04 | The journal size limit: writes wait for space, never fail | - | - | F | SMB: 90 |
| | **Remote store (S3)** | | | | |
| RS-01 | Upload to S3 in the `blocks/` layout; uploads drain | - | - | F | SMB: 00, 40 to 46, 50, 51, 52, 55, 56, 57, 62 |
| RS-02 | A cold read from S3 after eviction | - | - | F | SMB: 00, 12, 13, 41, 42, 51, 52, 62, 73 |
| RS-03 | A missing or altered remote block fails the read, never wrong bytes | - | - | F | SMB: 62 |
| RS-04 | S3 down: reads fail without wrong bytes, writes accepted, recovery with no operator step | - | P | F | 74 (writes accepted); SMB: 70 |
| RS-05 | S3 hung: every call ends at a deadline | - | P | F | 74 (NFS and status answer in bounded time; no call waits on S3); SMB: 71 |
| RS-06 | A truncate during an in-flight upload never brings the cut bytes back | - | - | F | SMB: 24 |
| RS-07 | A very large sync (125 GB) and an in-place VHDX container | - | - | F | SMB: 91, 92 |
| | **GC and dedup** | | | | |
| GC-01 | Delete and GC free the remote objects | - | - | F | SMB: 00, 42, 44 |
| GC-02 | GC's numbers match the bucket | - | - | F | SMB: 42, 50, 52, 55 |
| GC-03 | Dedup: content already uploaded is not uploaded again | - | - | F | SMB: 40 |
| GC-04 | Files sharing chunks: deleting or truncating one keeps the others, across a restart | - | P | F | 47, 49, 53 (the bucket is not read); SMB: 25, 26, 41, 50 |
| GC-05 | A truncate returns the cut tail after GC; compaction keeps live data | - | - | F | SMB: 46, 57 |
| GC-06 | A crash right after deletes leaks nothing | - | - | F | SMB: 44 |
| GC-07 | Repeated content is freed once the dedup hold expires | - | - | F | SMB: 90 |
| | **Shares and stores** | | | | |
| MS-01 | Two shares in one namespace: GC on one keeps what the other references | - | P | F | 53 (no GC); SMB: 50 |
| MS-02 | Shares on separate stores: the same content stored and read cold in each bucket | - | P | F | 53 (not cold); SMB: 51 |
| MS-03 | GC on one share deletes through its own remote only | - | - | F | SMB: 52, 55, 56 |
| MS-04 | Compaction with several remotes on one metadata store keeps live data | - | - | F | SMB: 57 |
| | **Transforms** | | | | |
| TF-01 | Encryption: no plaintext in the bucket; cold reads before and after a restart | - | P | F | 15 (not cold, the bucket not read); SMB: 12 |
| TF-02 | Compression, with a chunk that starts like a compression frame | - | P | F | 15 (never evicted); SMB: 13 |
| | **Snapshots and recycle bin** | | | | |
| SR-01 | A snapshot keeps its blocks through GC and restores them | - | - | F | SMB: 45 |
| SR-02 | A snapshot taken with S3 down restores the version it saw | - | - | F | SMB: 72 |
| SR-03 | A recycle bin shared by two users; emptying it is for admins | - | - | F | SMB: 32 |
| SR-04 | Recycle bin retention, size cap and exclude patterns | - | - | F | SMB: 90 |
| | **SMB and cross-protocol** | | | | |
| XS-01 | SMB3 session, tree connect and file operations | - | - | F | SMB: every SMB scenario |
| XS-02 | Create over one protocol; read, list or delete over the other | - | - | F | SMB: 00, 21, 24, 73 |
| XS-03 | One case rule per share across protocols | - | - | F | SMB: 20 |
| XS-04 | SMB share modes; the share root behaves like any directory | - | - | F | SMB: 22 |
| XS-05 | A rename in the share root while a client holds it open | - | - | F | SMB: 01 |
| XS-06 | Durable handles | - | - | F | SMB: 23 |
| XS-07 | Change notify, changes made over NFS included | - | - | F | SMB: 23 |
| | **Soak and stress** | | | | |
| RO-01 | A soak under kernel NFS traffic: no unmapped errors or panics; pools and goroutines back to their baseline | F | - | - | |
| RO-02 | Seeded, model-checked workloads over several kernel clients, with a restart | F | - | - | |
