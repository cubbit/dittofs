# Epic 15: SMB adapter v2 integration with the node

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §18: its release goal, "Tests expected to fail", "Where each check runs" and suites paragraphs. [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md) §2 (R10, R11), §3 (port 445), §4.2 (the `smb`, `shares`, `kerberos` and `reset` fields, and the fixture's own checks), §4.3 (tiers and blocking), §4.5 (where a suite runs), §4.7 (known failures and expected skips) and §4.10 (the nightly comparison). [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §3.6's live settings and [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) Appendix B's rows for `adapters.smb`. `test/fsfuzz/DESIGN.md` §3 for the fuzz's DittoFS side. From the RFC 23 implementation plan's deferral ledger, the rows it gives this epic: dt's fixture serving SMB, the `clients` suite and the shares file.
Cited, not owned: RFC 22 §4.1 (guest and null sessions), §5.1 (what a share refuses), §5.2, §6.2, §8, §11, §15; RFC 19 Appendix B.

**Track:** the team.

**Epic 15 estimate: 12 subtasks, 26.25 man-days.**

**Depends on:**

- **S7**, `dfs` serves SMB. The node's half is on `develop`: it builds the adapter while its record enables it. A client gets past `NEGOTIATE` only with T5.3 (#8877), the first `SESSION_SETUP` that succeeds, and opens a file only with T5.4 (#8878), the client record. No suite here starts before those two merge.
- **E6**, trees and `IPC$`: every suite's first call after sign-in is a `TREE_CONNECT`. What the suites need of it is on `develop`.
- **E8**'s `SET_INFO`, rename and `QUERY_DIRECTORY` (T8.4b, T8.5, T8.6b), for the suites that mount: T15.7 to T15.11.
- **S6b**, sign-in against a domain, for T15.6 and T15.7, and its Kerberos half for T15.4.
- **E9** to **E13** only for the entries they take out: their open subtasks leave tests failing, each listed with its epic's issue (D4).

**Blocks:** E16, in part: T16.3, the burn-down, is sized from the known failures this epic writes, and T16.4a, T16.5a, T16.5b and T16.7b run in what it turns on.

## 1. Goal

Epic 15 turns every SMB suite on against the node `dfs` runs. Each is graded against a known-failure list written for v2, so that a failure outside the list is seen at once and E16's burn-down starts from a known set.

**What `develop` already has, and this epic does not build:**

- **The settings** and the node's use of them, start to live change (D1).
- **The three clients' mount code in dt**, `test/harness/fixture/smb.go`: `mount.cifs`, `mount_smbfs` and `New-SmbMapping`, each on the server's own port, with its tests. Nothing calls it.
- **dt's KDC**, with the `cifs/{server}` principal and `{user}`'s, and the node's keytab set through the API.
- **The readers** of WPTS's and smbtorture's results.
- **In `develop`'s history**, before commit d793ae609a deleted them with v1's control plane: dt's reader of shares files, its start of `dfs` on port 445 under `setpriv`, and the tests of both.

**At the end of the epic:**

- `smbtorture`, `smbtorture/kerberos`, `wpts`, `clients` with its options for SMB 2.1, macOS and Windows, and `fs-fuzz/smb`, a new option, run against DittoFS in CI. What needs a remote store still waits for one;
- a new option, `wpts/domain`, runs the WPTS tests that need an Active Directory domain;
- every known-failure file lists RFC 22 §18's "Tests expected to fail" by name, and every other failure of the first runs with the issue that will fix it;
- the SMB scenarios run on the dedicated host, and its nightly performance run measures DittoFS over SMB beside Samba.

### 1.1 In scope

dt's fixture serving SMB: a free port, port 445, a share mounted by each platform's own client, a file of shares, a domain. The suites above, their configuration, their lists and their place in CI. One test of the dialect range changed while SMB serves.

### 1.2 Out of scope

| Item | Owner |
| --- | --- |
| The burn-down of the lists to RFC 22 §18's | E16's T16.3 |
| `e2e/cross-protocol` and the SMB rows of `e2e` | E16's T16.4a and T16.6c, which write their first tests. A cell with no test is "not run", so it leaves CI's filter with its first passing test |
| The scenarios' failures, and room for the three longest | E16's T16.5b |
| The rows that need Windows itself, through `robocopy` and Explorer | E16's T16.5a, on the cell T15.9 turns on |
| SMB's own nightly benchmark, `smb-night` | E16's T16.7b |
| The tests that need more than one channel, and the WPTS settings that let them run: `IsMultiChannelCapable`, a second client address, and `FSCTL_QUERY_NETWORK_INTERFACE_INFO` among the control codes said to be unsupported | T5.6 (#8881). If it merges before T15.5, T15.5 changes the settings; if after, T5.6 does, and takes the entries out |
| The cells on `badger-s3`, `clients/s3` among them | RFC 8's second part, the remote tier: [the SMB plan's deferral ledger](rfc-22-smb-plan.md#65-deferral-ledger) has the row, "The SMB suites on the S3 profile". Until then CI's filter names them (D2) |
| What `adapters.smb.pending_timeout` and `recall_timeout` do | E9's T9.5, their first reader |
| The user guide's SMB pages | the cutover (RFC 20's implementation plan's ledger). The suites' own READMEs under `test/` are in scope |
| Every step that needs a second node, and Witness | the cluster stage; the tests are entries (R10) |

### 1.3 Names used here

- **E5**: sessions and sign-in, epic 5.
- **E6**: trees, `IPC$` and its RPC services, epic 6.
- **E8**: file information, names and listings, epic 8.
- **E9**: leases, breaks and held requests, epic 9.
- **E10**: durable handles, epic 10.
- **E13**: control codes, epic 13. Between E10 and E13 are locks and notification, and security descriptors and quotas.
- **E15**: this epic.
- **E16**: the end-to-end rows and the burn-down, epic 16.
- **S6b**: sign-in against a domain, by Kerberos and by NTLM passed on to a domain controller.
- **S7**: `dfs` serves SMB through the node.
- **S3**: the object storage protocol, not a synchronisation point.
- **The cutover**: the programme's last stage, which owns the user guide.
- **CI's filter**: the `jq` expression in the "Plan the cells" step of `.github/workflows/tests.yml`, which drops the cells nothing could serve.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests, under `-race` | T15.1, T15.2, T15.4, T15.6, T15.12 | dt's changes are tested in its own `unit` tests, against a real `dfs` the fixture starts ([Writing tests](../CLAUDE.md#writing-tests)). The suites are cells, not unit tests |
| rule 2, Fuzz tests where relevant | none | dt reads files of this repository, not a peer's bytes. `fs-fuzz` is itself a fuzz of the server |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | none | No series, span or condition is added |
| rule 4, Leaks, allocations and profiles | none | No request path is touched |
| rule 5, Known failures shrink | T15.3 to T15.10 | This epic writes the lists. From then on a test that passes takes its entry out in the change that makes it pass, which the grading enforces |
| rule 6, v2 ignores v1 | all | No entry of today's lists is kept unless v2 fails the test for a reason of its own. What comes back from history is the harness's code, not the v1 server's |
| rule 7, Real dependencies for properties of those dependencies | all | smbtorture, WPTS, the Linux, macOS and Windows clients, a KDC, a Samba domain controller and a Samba reference. Nothing stands in |
| rule 8, Translate, never decide | none | No handler is touched |
| rule 9, Code comment conventions | T15.1, T15.2, T15.3, T15.5, T15.6, T15.10 | §4 names each marker ([Code comments](../CLAUDE.md#code-comments)). The `decision:` comments of CI's filter, of `Unserved` and of `Reset` shrink with what they refuse |
| rule 10, A test must be able to fail | all | §6 says what each test catches. A cell fails on a failure in no entry and on an entry whose test passes |
| rule 11, A symbol is exported only if an interface uses it | T15.1, T15.6 | `registry.SMB` loses a field (D10) and `registry.Fixture` gains `Domain`. Nothing else is exported |
| rule 12, Each subtask creates only what it declares | all | A refusal of the fixture goes in the change that serves what it refused, and the mount code is called with the first suite that mounts |
| rule 13, Nothing deferred is lost | all | §1.2 names each owner, and every failure left is an entry with an issue |

## 3. Requirements and invariants

A section cited with no RFC named is RFC 22's.

**The suites run**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | smbtorture runs its `smb2.*` list against the node | MUST | §18 (release goal) | T15.3 |
| R2 | Every smbtorture test §18 names is run. `rpc.srvsvc`, `rpc.wkssvc` and `rpc.witness` have no line today. `smb2.persistent-open` is not in the smbtorture the image pins, 4.22.6, which answers an unknown name with no result, so it gets its line when the pin moves, as `smb2.notify.security` does. `smb2.notify.mask-change`, which §18 expects to fail, never ends instead, so it is left out with that reason (D5) | MUST | §18 (its rows, "Tests expected to fail" and suites) | T15.3 |
| R3 | smbtorture's Kerberos option runs, the re-authentication tests with it | MUST | §18 (release goal, suites) | T15.4 |
| R4 | WPTS runs the file server's MS-SMB2 and MS-FSA cases, those that need a domain in one | MUST | §18 (release goal, and its words on "the domain join") | T15.5, T15.6 |
| R5 | The platform clients, Linux's at 3.1.1 and at 2.1, macOS's and Windows's own, each run their workloads over a mount | MUST | §18 (release goal) | T15.8, T15.9 |
| R6 | fsfuzz's rounds run against DittoFS and are compared with a reference server joined to the same domain | MUST | §18 (release goal, suites) | T15.7 |
| R7 | The SMB scenarios run after each merge, on the dedicated host | MUST | RFC 29 §4.5 | T15.10 |
| R8 | The nightly comparison on the dedicated host measures DittoFS and Samba over SMB | MUST | RFC 29 §4.10 | T15.11 |

**Grading**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R9 | A run that lacks what it needs, or a test that skips with no entry, is not run, and never passed | MUST NOT | RFC 29 §2 (R10), §4.7 | T15.1 to T15.10 |
| R10 | Each list holds the tests of "Tests expected to fail" that apply to its suite, by name, `fix: wontfix`, citing the section whose decision fails them. A test its suite skips because the server lacks what it needs counts as one. On a single node, so do Witness's: WPTS's `BVT_SWN*` and `BVT_Witnessr*`, and smbtorture's `rpc.witness` | MUST | §18 ("Tests expected to fail"); RFC 29 §4.7 | T15.3 to T15.6 |
| R11 | A test that checks the reference server rather than the protocol stays in the list as `proto`, `permanent` or `env`, `wontfix`, with that reason. One that never ends can't be an entry, so it leaves the list of tests, with its reason there (D5) | MUST | §18 (release goal); RFC 29 §4.7 | T15.3, T15.5, T15.6, T15.7 |
| R12 | Any other failure is a defect or a missing decision: it is an entry, with a reason, that names its issue until one or the other is settled. In a `known.yaml` it is `fix: planned` with its category; in fsfuzz's list of divergences, which has neither field, the reason and the issue | MUST | §18 (release goal); RFC 29 §4.7 | T15.3 to T15.10 |

**The fixture**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R13 | `smb: true` enables the adapter on a free port, and `{smb-port}` is the port it listens on, so cells run side by side | MUST | RFC 29 §4.2 | T15.1 |
| R14 | `smb: { port: 445 }` serves on 445. The server is started as the user with one capability, `CAP_NET_BIND_SERVICE`, held as an ambient capability: nothing on the host changes, and the binary gets no file capability | MUST | RFC 29 §3, §4.2 | T15.1 |
| R15 | `smb: { mount: true }` mounts the first share as `{user}` with the machine's own client, on the fixture's port, and the client must report it mounted at 3.1.1 or at the dialect the fixture sets | MUST | RFC 29 §4.2 | T15.8, T15.9 |
| R16 | On a hosted Windows runner, whose own system holds port 445, the fixture maps the share on the server's own port | MUST | RFC 29 §4.5 | T15.9 |
| R17 | A `shares` file gives each share its name and settings, the first being the default. `{user}` owns each share's root and holds the `admin` grant on it. `{user2}` holds none | MUST | RFC 29 §4.2 | T15.2 |
| R18 | `reset: each` removes a test's share and creates it again, with its settings and grants, before the test. A test whose share fails to reset doesn't run | MUST | RFC 29 §4.2 | T15.2 |
| R19 | With `kerberos`, `{user}@{realm}` is `{user}`, and `{server}` is the machine's name: Samba's client never uses Kerberos with an address | MUST | RFC 29 §4.2 | T15.4 |
| R20 | Before the first test the fixture checks itself, and a failed check ends the cell with exit 2: the server answers on its SMB port; with `kerberos`, the KDC answers and `{server}` reaches that port; the mount is there at the version asked for | MUST | RFC 29 §4.2 | T15.1, T15.2, T15.4, T15.6, T15.8, T15.9 |
| R21 | A password is never on a command line another user can read, where the client allows it | MUST | RFC 29 §3, §4.2 | T15.1, T15.6, T15.8, T15.9 |

**CI, the settings and the text**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R22 | Each suite blocks in the tier it runs in, since a non-blocking cell's failure after a merge or at night posts nowhere | MUST | RFC 29 §4.3 | T15.3 to T15.9 |
| R23 | RFC 22's suites paragraph names the suites that cover it and says what none runs yet; `dt docs --check` fails on a name the registry lacks | MUST | RFC 29 §2 (R11), §4.9; §18 (suites) | T15.6, T15.7 |
| R24 | A changed `adapters.smb.dialects` reaches the connections accepted after it, and none accepted before | MUST | RFC 20 §3.6 | T15.12 |

Not obligations of this epic: §18's rows (each belongs to the epic that turns it green) and its wire tests (the epic of the wire comparison); "No other failure ships" (E16's burn-down); RFC 13 Appendix B's `connection_limit` (the node's).

## 4. Decisions this epic takes

**D1. No settings work but one test.** `pkg/adapter/settings.SMB` holds every RFC 13 key with its default, its class and its check, the node's table declares the section, and the node's slot builds the adapter, applies a live change with `Reconfigure` and replaces it when the port changes. `TestAdaptersOffByDefault`, `TestPortRowMovesAdapter` and `TestAppendixBMatchesTheTable` (`internal/node`), `TestReconfigureRefusesAndLeavesTheServerAsItWas` and `TestALiveSettingReachesConnectionsAcceptedAfterTheChange` (`internal/adapter/core`) and `TestDefaultsAreRFC13s` (`pkg/adapter/settings`) hold that. The dialect range alone has no row (T15.12). *Prior art:* NFS's epic 15 found the same.

**D2. A `badger` cell beside each `badger-s3` one.** The SMB suites name `badger-s3`, which dt cannot set up until a share has a remote store. Each gains `badger`, and CI's filter names the `badger-s3` cells. `clients`' `s3.sh` reads a bucket, which only `badger-s3` has, so it becomes an option of its own, `clients/s3`, and is filtered with them. RFC 29 §4.3 has conformance run the production profile only, and T15.3 amends that sentence for as long as v1.0 is judged on local Badger. *Marker:* `decision:` at each matrix, saying when to drop `badger`. *Prior art:* `pynfs`, `cthon04` and `nfstest` on `develop`.

**D3. The suites are turned on as soon as a client can sign in and open a file, and they block at once.** `smbtorture` and `wpts` are in the pull requests' tier in the registry already, and `smbtorture/kerberos` runs after each merge. Each blocks from the change that turns it on, which merges once three runs in a row of its own branch, rebased on `develop`, grade green: its pull request's runs, or dispatched ones for a suite of a later tier. So a pull request that makes a test pass takes its entry out before it merges, and one that breaks a listed-green test cannot merge. Waiting until every handler is in would keep the lists shorter at first, but would leave the remaining handlers with no outside check, and the first run would then find everything at once. A trial week without blocking would let a change that forgets its entry turn `develop` red after the merge. Nor are the suites tied to the paths a pull request touches: RFC 29 §4.3 allows that for a narrow suite, and these run on the whole stack. *Prior art:* `pynfs` was turned on blocking while NFS's epic 10 was open.

**D4. What an entry says, and who writes the first ones.** A planned entry names the open epic issue of the SMB epic that owns the command, and #8749, E16's, when that epic is closed or none owns it. The burn-down replaces it with the defect's own issue when it files one. A pattern is used only while every test it matches fails for one reason, as before the handler they need exists; once one of them passes, the rest are listed by name. The first lists are written by hand from the runs: dt has no command that writes entries from a run, and seven files don't earn one. *Marker:* a comment at the top of each file. *Prior art:* the four NFS lists.

**D5. A test that never ends leaves the list of tests.** dt grades a test its limit stopped as new, whatever the entries say, so no entry can hold one. `smb2.notify.mask-change` waits for a change that RFC 22 §8's filter leaves out, and `tests.txt` already says why it isn't there. `smb2.change_notify_disabled` joins it: it wants a share that answers no notification, which only Samba can be set to, and on any other its watch waits for a change nobody makes. RFC 22 §18's row on `mask-change` gains the words "never ends, so it is not run". A test that never ends because its handler isn't there yet leaves too, with its issue beside its reason. *Prior art:* the header of `tests.txt`.

**D6. Two more tests check a setting only Samba has, and stay.** `smb2.create_no_streams` wants a share with no named streams, and `smb2.acls_non_canonical` one that keeps the auto-inherited flag as sent, a difference RFC 19's Appendix B records. They run on plain shares of the same names and are entries, `proto`, `wontfix`, which is what §18 says of a test that checks the reference server. *Prior art:* that rule.

**D7. The shares file names v2's flags, and gains `noperm` as a plain share.** A key is a flag of `dfsctl share create`, as RFC 29 §4.2 says: `smb-encrypt`, `smb-access-based-enumeration`, `smb-continuously-available`. An unknown key is an error. `smb2.ioctl.bug14788.*` connects to a share named `noperm`, asserts that the connection succeeds, and sends its control code there. A share on which `{user}` holds no grant is refused at `TREE_CONNECT`, so it would fail the test it was made for. The control code reads the connection and nothing of the share, so a plain share is enough. *Marker:* `decision:` at the share. *Prior art:* dt's own reader, in `develop`'s history.

**D8. A reset waits for the old share to be gone.** `Reset`'s `decision:` on `develop` says a share's deletion never ends, so a fixture must keep no files in a share it resets. It ends now (`TestAShareDeletedThroughTheAPIEndsSucceeded`, `internal/node`), so `Reset` waits for the deletion's operation and then creates the share. If the wait makes smbtorture's resets, one a test, too slow, each takes a namespace of its own instead, as that comment has it. *Prior art:* none needed: it is the order an administrator follows.

**D9. WPTS's domain tests are an option, on a domain dt starts.** `wpts/domain` runs the few tests a workgroup leaves out, after each merge. The base cell keeps the workgroup, so that every pull request's WPTS run doesn't wait for a domain controller, nor fail with it; there, those tests are expected skips that name the option. The fixture gains `domain: true`: dt starts the controller of `test/integration/ad-dc`, has the server join through the API as an administrator would, and gives `{realm}` and `{dc}` to the cell. `fs-fuzz` gets an option for DittoFS over SMB, `fs-fuzz/smb`, which takes that controller instead of its own and joins its reference to it. It can't be the base cell, whose fixture every option would inherit with no way to drop it: the base stays without one and becomes today's control, one reference against another, which starts its own controller, and the option `samba` goes. *Marker:* `decision:` at the field: the join is online, with the image's own administrator. *Prior art:* `smbtorture/kerberos`, an option for the tests that need a KDC, and `fs-fuzz/nfs`, where dt starts DittoFS and hands over its address.

**D10. `encryption: preferred` goes.** RFC 29 §4.2 has the field set one setting of the adapter, which v2 does not have: a session encrypts when its client offers it, and a share says when it must (RFC 22 §5.1). `wpts` is the only fixture that names the field. *Prior art:* none needed: it removes a field nothing reads.

**D11. The Windows client is the hosted runner's own.** `windows-latest` is Windows Server 2025, whose client can connect to another port than 445, as the run RFC 29 §4.5 records proved. No Windows host is kept for this. The profile-container run with FSLogix needs one, joined to a domain, and a hosted runner is gone after its job. The SMB plan's ledger has that run wait for this epic's runner; its trigger becomes a provisioned host, in this document's pull request. *Prior art:* `journal-platforms.yml`, which runs on the hosted runner.

## 5. Target tree

```text
.github/workflows/tests.yml                    T15.3 to T15.9   the suites leave the filter, their badger-s3 cells named in
                                                                it; the SMB cells on Linux get the disk set aside up front
test/suites.yaml                               T15.3 to T15.11  badger; wpts/domain, clients/s3, fs-fuzz/smb; the
                                                                scenarios' select
test/harness/registry/{registry,yaml,check}.go T15.1, T15.6     SMB.Encryption gone; Fixture.Domain, and the needs it
                                                                implies
                                               T15.4            {hosts} among the placeholders
test/harness/run/fixture.go                    T15.1, T15.6     the fields a cell's axes fill in
test/harness/fixture/spec.go                   T15.1, T15.2,    Unserved gives up a refusal in each; badger-s3's stays
                                               T15.8
test/harness/fixture/server.go                 T15.1            the SMB adapter enabled, its port, the capability for 445
                                               T15.2            grants, a reset that waits
                                               T15.4            the machine's name for {server}
                                               T15.8            the share mounted
test/harness/fixture/shares.go                 T15.2            the shares file read
test/harness/fixture/domain.go                 T15.6            the controller, the join
test/harness/fixture/kerberos.go               T15.4            {user2}'s principal, {hosts}
test/harness/fixture/proc_windows.go           T15.9            dfs asked to stop on Windows
test/harness/run/subunit.go                    T15.3            rpc.* names kept as they are
test/smb-conformance/shares.yaml               T15.2            v2's names, noperm (D5 to D7)
test/smb-conformance/smbtorture/tests.txt      T15.3            three lines in, one out (R2, D5)
test/smb-conformance/smbtorture/known.yaml     T15.3            written for v2
test/smb-conformance/smbtorture/baseline-results.md  T15.3      written again with `dt known baseline`
test/smb-conformance/smbtorture/known-kerberos.yaml  T15.4      written for v2
test/smb-conformance/ptfconfig/*.template      T15.5, T15.6     what v2 serves; the domain's values
test/smb-conformance/known.yaml                T15.5            written for v2
test/smb-conformance/known-domain.yaml         T15.6            wpts/domain's own
test/smb-conformance/README.md                 T15.5            how to run the cells, v1's text gone
test/fsfuzz/fixture/smb/fixture.go             T15.7            the DittoFS side, on dt's controller
test/fsfuzz/cmd/fsfuzz/main.go                 T15.7            its flags; "not run" for SMB gone
test/fsfuzz/known-smb.yaml, DESIGN.md          T15.7            the first divergences; §3.1 and §3.3
test/clients/known.yaml                        T15.8, T15.9     the clients' entries, xattr.sh's among them
test/scenarios/known.yaml                      T15.10           the SMB scenarios' entries, from a run
bench/ditto/night.sh, README.md, known.yaml    T15.11           SMB measured again, its excused exit status gone
internal/adapter/smb/negotiate_test.go         T15.12           the dialect range changed while it serves
docs/internals/rfcs/rfc-13-configuration.md    T15.12           Appendix B's dialects row: accepted, not negotiated
docs/internals/rfcs/rfc-22-smb.md              T15.3, T15.6,    §18: mask-change's row, the suites paragraph
                                               T15.7
docs/internals/rfcs/rfc-29-test-harness.md     T15.1, T15.2,    §4.2: `encryption` gone, the shares keys, `domain`
                                               T15.6
                                               T15.3            §4.3: the profile conformance runs on
                                               T15.4            §4.2: what `{server}` is, and `{hosts}`
```

## 6. Subtasks

### T15.1 The fixture serves SMB

**Subtask T15.1 estimate: 2 man-days.**

- **Track:** the team. **Depends on:** T5.3, T5.4.
- **Covers:** R9, R13, R14, R20, R21.
- **Deliverables:** `configure` enables the SMB adapter when the fixture asks for it, on a free port or on the one it names. `discover` waits until each enabled adapter serves, and `{smb-port}` is the port SMB's status reports. For a port below 1024, `dfs` starts under `sudo -n setpriv` with the one capability and its secrets kept off the command line, as dt did before d793ae609a. The field `encryption` goes from the registry, from `wpts` and from RFC 29 §4.2 (D10). Of `Unserved`'s SMB refusals only the mount's stays, until T15.8. Consumed by T15.2, T15.8 and every suite.
- **Acceptance criteria:**
  - A fixture with SMB alone, with NFS alone and with both gives each cell its ports.
  - On 445, `dfs` runs as the user with that capability and no other.
  - A server that never serves SMB ends the cell with exit 2, with the adapter's last status in the message.
  - `Kill`, `Halt` and `Restart` act on `dfs`, not on the `sudo` above it.
- **Tests:** in dt's `unit` tests, against a real `dfs`: a `NEGOTIATE` answered on `{smb-port}`, before and after a `Restart` (catches a port that moves under a client); the refusals table; the argument list for 445 with no secret in it. On Linux with `sudo`: a listener on 445 whose process has one capability in its effective set (catches a server left running as root). `TestStartOnSetPort` and `TestRealSMB` in the history are the start.

### T15.2 Shares files

**Subtask T15.2 estimate: 2 man-days.**

- **Track:** the team. **Depends on:** T15.1.
- **Covers:** R9, R17, R18, R20.
- **Deliverables:** `shares.go`, dt's old reader over the API's types: each share's export policy, with D7's keys. `Reset` waits until the old share is gone and creates it again as the file has it (D8), and its `decision:` goes. Today dt grants `everyone` read on every share, for NFS clients; a shares file's shares lose that grant unless the fixture serves NFS, since it would admit `{user2}`. `shares.yaml` in v2's names, with `noperm` and the two plain shares of D6, and without `change_notify_disabled`. RFC 29 §4.2's text on shares follows, with its example. Consumed by T15.3 to T15.6.
- **Acceptance criteria:**
  - Each share of the file, read back through the API, has the flags the file gives it, and a reset gives them again.
  - `{user2}` is refused on every share of the file.
  - An unknown key, a value of the wrong kind, a share with no name and an empty file are errors that name the file and the share.
- **Tests:** a table over the reader (catches a key passed over in silence, which would run a test on the wrong share); against a real `dfs`: files written to a share, a reset, and the new share empty and writable at once (catches a share created while the old one still goes away); each share's policy read back after a reset (catches a reset that loses the flags); `{user2}`'s `TREE_CONNECT` refused (catches the grant to everyone).

### T15.3 smbtorture

**Subtask T15.3 estimate: 4 man-days.**

- **Track:** the team. **Depends on:** T15.2.
- **Covers:** R1, R2, R9, R10, R11, R12, R22.
- **Deliverables:**
  - The suite on `badger`, out of CI's filter and blocking (D2, D3), and RFC 29 §4.3's sentence on the profile conformance runs on. The step of `tests.yml` that gives a fixture's server a disk set aside up front, for the SMB cells on Linux too.
  - `--option=torture:user2name={user2}` and its password, for the tests that need a second user: `smb2.session.bind_different_user`, an entry naming #8738 until T5.6 lands, and `smb2.durable-open.reopen6`, which E10's document leaves to this suite and 4.22.6 doesn't have: it runs, in `smb2.durable-open`, once the pin moves.
  - Three lines in `tests.txt` and one out (R2, D5), and `subunit.go` keeping an `rpc.` name as it is. Today it puts `smb2.` before every name that lacks it, and cuts a name at its first space, which would give every test of the group `srvsvc (admin access)` one name.
  - `known.yaml` written from the first runs: §18's list by name; Witness; D6's two; the tests of a null or guest session that asks for a key, which RFC 22 §4.1 gives none, naming #8738; the `smb2.ioctl` tests E13 listed on #8748 and the calls of `rpc.srvsvc` that RFC 22 §5.2 declines (§9, point 1); every other failure by D4. Consumed by T16.3.
  - The time each line and shard takes, and `shards:` set from it.
- **Acceptance criteria:**
  - Three runs in a row of the branch, rebased on `develop`, grade green (D3), inside the time a pull request's cell may take. A test that fails in some of them for a known reason is an `intermittent` entry, with its issue. Any other flake is quarantined, with an issue and an expiry date.
  - No entry keeps a v1 reason, and the issue of every planned entry is open.
  - Every test §18 names is run, or is out of the list with its reason there: it never ends (D5), or the pinned smbtorture doesn't have it (R2).
- **Tests:** the cell itself. In dt's `unit` tests: an `rpc.srvsvc` result read under its own name, beside an `smb2.` one (catches the prefix that would hide it from the list).
- **Estimate:** 120 lines hold several hundred tests, and how many fail is not known. A crash of the server is a defect fixed first, outside this figure, and reported by the project's private route when a client can cause it.

### T15.4 smbtorture over Kerberos

**Subtask T15.4 estimate: 1.5 man-days.**

- **Track:** the team. **Depends on:** T15.3, T5.5, S6b.
- **Covers:** R3, R9, R10, R12, R19, R20, R22.
- **Deliverables:** `smbtorture/kerberos` on `badger`, out of CI's filter. `{server}` becomes the machine's name where the fixture serves SMB, for the server's principal and for the ticket: today the fixture gives an address. A new placeholder, `{hosts}`, is an `/etc/hosts` that gives that name the address the server listens on. The tool's container mounts it, since a machine's own file often gives its name a loopback address. The registry's check knows it, and RFC 29 §4.2 says both in the same pull request. `{user2}`'s principal in dt's KDC, and `{user2}` with its password in the option's command, which is its own and doesn't get T15.3's. `known-kerberos.yaml` written for v2. Needs S6b's Kerberos half. Consumed by T16.3.
- **Acceptance criteria:**
  - Every session of the cell signs in with a ticket: `--use-kerberos=required` stays.
  - In the tool's container `{server}` resolves to the address whose SMB port the fixture has checked, whatever the machine's own files say.
- **Tests:** the cell. In `integration/kdc`, under real Docker: the name, the keytab's principal for it and what it resolves to in a container that mounts `{hosts}`, with SMB and with NFS alone, which keeps the address (catches a client sent to a loopback address, or given an address it asks no ticket for).

### T15.5 WPTS in a workgroup

**Subtask T15.5 estimate: 3 man-days.**

- **Track:** the team. **Depends on:** T15.2.
- **Covers:** R4, R9, R10, R11, R12, R22.
- **Deliverables:**
  - The suite on `badger`, out of CI's filter and blocking (D2, D3).
  - The templates say what v2 serves: directory leases unsupported (RFC 22 §6.2); persistent handles supported, with `CAShareName` naming `smbpersistent`; the two application-instance contexts out of `UnsupportedCreateContexts`; the group that holds `SharePath`, `IsSetZeroDataImplemented` and `VolumnClusterSize`, so `BVT_SMBDialect`, `BVT_SetZeroData` and `BVT_DuplicateExtentsToFile` run. Every other property is compared once with what RFC 22 says.
  - `known.yaml` written for v2: §18's list by name, the shared-disk tests one by one; the domain's tests as skips that name `wpts/domain` (D9); `BVT_EnumerateSnapShots` as a skip that cites RFC 22 §15; the tests of more than one channel as entries naming #8738, epic 5's issue, until T5.6 lands.
  - `test/smb-conformance/README.md` rewritten. Consumed by T15.6 and T16.3.
- **Acceptance criteria:**
  - No test is skipped because of a property that contradicts RFC 22: every skip's entry names a section or an owner.
  - Three runs in a row of the branch, rebased on `develop`, grade green (D3).
- **Tests:** the cell. A property turned back to its old value leaves a test skipped with no entry, and the cell is "not run".

### T15.6 A domain, and WPTS in it

**Subtask T15.6 estimate: 3.5 man-days.**

- **Track:** the team. **Depends on:** T15.5, S6b.
- **Covers:** R4, R9, R10, R11, R12, R20, R21, R22, R23.
- **Deliverables:** `domain: true` in the registry and `domain.go` in the fixture (D9): the controller started and ready, `{user}` and `{user2}` accounts of it, the server joined through the API, and left when the cell ends. Placeholders `{realm}` and `{dc}`. `wpts/domain` with the domain's values in the templates: `BVT_FilePermission_AccessAllow_UserSid`, `BVT_FolderPermission_AccessAllow_UserSid`, `BVT_SMB2Basic_Query_Quota_Info`, `BVT_KerbAuth_Success`, and the entries `BVT_CBAC_*` (RFC 22 §11) and `BVT_SharePermission_AccessAllow_UserSid` (`env`). They are in a file of the option's own, `known-domain.yaml`: the base's skips run here, and an entry can't be held to the base cell alone. RFC 29 §4.2 gains the field, and RFC 22's suites paragraph the option. Needs S6b. Consumed by T15.7 and T16.3.
- **Acceptance criteria:**
  - The four tests run and pass, or are planned entries.
  - A join that fails ends the cell with exit 2 and the operation's error.
  - No container, network or account is left after the cell, nor after one that was interrupted.
- **Tests:** the cell, whose Kerberos test fails on a join that is only recorded. In dt's tests that need Docker: a controller that never becomes ready fails the fixture (catches a cell that starts without its domain).
- **Estimate:** WPTS in a domain has not been tried with this controller. If its tests need the test machine joined too, they stay `env` skips and the option holds what is left.

### T15.7 The fuzz against DittoFS

**Subtask T15.7 estimate: 3 man-days.**

- **Track:** the team. **Depends on:** T15.6, T8.4b, T8.5, T8.6b.
- **Covers:** R6, R9, R11, R12, R22, R23.
- **Deliverables:** the option `fs-fuzz/smb` (D9), with a DittoFS fixture on `badger` in a domain, one share, `profiles`, where Domain Users hold read-write. The base cell becomes the control, in the place of the option `samba`. `fixture up --proto smb --dut dfs` takes the server's address and port, and the controller's, joins the reference there, adds its own accounts and mounts both shares; `fixture down` leaves dt's controller alone. `WriteNotRun`'s SMB case goes. `known-smb.yaml` from the first blocks: a divergence by design cites its section, one where the reference departs from the protocol says so, any other names its issue. The option blocks, since nobody hears a cell that doesn't fail at night; the control stays as it is, not blocking. `DESIGN.md` §3 follows, and the suites paragraph stops saying the cell reports not run. Consumed by T16.3.
- **Acceptance criteria:**
  - Three blocks of rounds, each from a random start, end with no divergence outside the list, over NTLM. The rounds a night runs are set from the time measured.
  - The control and `fs-fuzz`'s NFS cells run as before, with no DittoFS started for the first.
- **Tests:** the cell; the fixture's own tests with a DittoFS side whose address is missing or whose share is not there (each refused, never "no divergence").

### T15.8 The Linux client at 3.1.1 and at 2.1

**Subtask T15.8 estimate: 1.5 man-days.**

- **Track:** the team. **Depends on:** T15.1, T8.4b, T8.5, T8.6b.
- **Covers:** R5, R9, R12, R15, R20, R21, R22.
- **Deliverables:** `Start` calls the mount code, after the adapter serves and before the first test. `Unserved` gives up its last SMB refusal. `clients` and `clients/smb21` on `badger` with `files.sh` and `rename.sh`, out of CI's filter; `clients/s3` with `s3.sh`, in it (D2). `clients` gains `known:`. Consumed by T15.9, T16.4a and T16.5a.
- **Acceptance criteria:**
  - Both cells pass, at the dialect they ask for, or their failures are planned entries.
  - No mount is left after a cell, nor after one that was interrupted.
- **Tests:** the cells. `TestMountSMB` already holds the dialect, the mount that isn't there and the password kept from view; it gains the credentials file's mode (catches a file others can read).

### T15.9 The macOS and Windows clients

**Subtask T15.9 estimate: 3 man-days.**

- **Track:** the team. **Depends on:** T15.8.
- **Covers:** R5, R9, R12, R15, R16, R20, R21, R22.
- **Deliverables:** `clients/macos` and `clients/windows` in the nightly run, on the hosted runners of each (D11), with the steps of `tests.yml` that build `dfs` and give it room on them. On Windows, `dfs` is asked to stop and given time: today dt kills it there, and would then report the server as one that did not stop cleanly. Their entries: `xattr.sh` on macOS, a planned one, while the store creates no named stream. Consumed by T16.5a, whose Windows rows run in the same cell.
- **Acceptance criteria:**
  - A dispatched run on `develop` runs both, and each passes or lists what fails.
  - A Windows runner that can't map the share fails the cell: it never skips.
- **Tests:** the two cells, with the platforms' own clients. On Windows, in dt's `unit` tests: a fixture started and stopped reports a clean stop (catches the kill).
- **Estimate:** neither cell has run since dt drives the node: starting `dfs` on both runners is part of the figure, the room its journal asks for on their disks above all.

### T15.10 The SMB scenarios

**Subtask T15.10 estimate: 1.5 man-days.**

- **Track:** the team. **Depends on:** T5.3, T5.4, T8.4b, T8.5, T8.6b.
- **Covers:** R7, R9, R12.
- **Deliverables:** the `select` of `e2e/system` widened in both tiers from the NFS scenarios to all but the three longest, `90`, `91` and `92`, to which T16.5b gives room, and its `decision:` comment without "(roadmap v1.1)". The 36 SMB entries of `test/scenarios/known.yaml` written again from a run: 32 say today that sign-in is refused, and `13`, `20`, `21` and `91` stop before it for causes of their own, which stay until those are fixed. Consumed by T16.5b.
- **Acceptance criteria:**
  - A merge run on the dedicated host grades green inside the suite's 90 minutes.
  - Each entry left names where its scenario stops now, and an open issue.
- **Tests:** the scenarios. An entry whose scenario passes fails the run.

### T15.11 SMB in the nightly performance run

**Subtask T15.11 estimate: 1 man-days.**

- **Track:** the team. **Depends on:** T5.3, T5.4, T8.4b, T8.5, T8.6b.
- **Covers:** R8.
- **Deliverables:** `perf-night` runs `nfs smb`, after a smoke run on the host. The exit status 3 that excuses a refused SMB mount goes from `night.sh`, with the text on it and on why SMB is off in `test/suites.yaml`, `bench/ditto/README.md` and `bench/ditto/known.yaml`. The calibration week SMB's points need before they can flag, three repeats of each, doesn't fit the cell's six hours: it runs with `BIG_LIST` trimmed, as the README describes, or with the limit and `STOP_AFTER` raised for that week, whichever the smoke run's time allows beside the host's other nightly cells. Consumed by T16.7b, which compares its own figures beside these.
- **Acceptance criteria:**
  - A night of one repeat ends inside its six hours, with every core figure of both comparisons, and NFS's figures stay inside their band.
  - After the calibration week, a point of SMB below its band is flagged.
- **Tests:** `score_test.py` has the SMB comparison already. A refused SMB mount fails the night as any other failure (catches a night excused for a reason that is over).

### T15.12 The dialect range, changed while SMB serves

**Subtask T15.12 estimate: 0.25 man-days.**

- **Track:** the team. **Depends on:** nothing here: what it tests is on `develop`.
- **Covers:** R24.
- **Deliverables:** one more step in the test of `internal/adapter/smb/negotiate_test.go` that starts a server ending at 3.0. No code is expected. RFC 13 Appendix B's row says "accepted afterwards" in place of "negotiated afterwards", as its neighbour for NFS does.
- **Acceptance criteria:**
  - With `max` lowered to 3.0 by `Reconfigure`, a client of 3.1.1 accepted after it gets 3.0, and one accepted before it, which has not negotiated yet, still gets 3.1.1.
- **Tests:** that step, over loopback on a real adapter (catches a `NEGOTIATE` that reads the server's current settings instead of its connection's).

## 7. Order of work

```mermaid
flowchart TD
  T53(["T5.3, T5.4: a client signs in and opens"]):::sync --> A["T15.1 The fixture serves SMB"]
  A --> B["T15.2 Shares files"]
  B --> C["T15.3 smbtorture"]
  C --> D["T15.4 smbtorture over Kerberos"]
  T55(["T5.5: re-authentication"]):::sync --> D
  S6b(["S6b: domain sign-in"]):::sync --> D
  B --> E["T15.5 WPTS in a workgroup"]
  E --> F["T15.6 A domain, and WPTS in it"]
  S6b --> F
  F --> G["T15.7 The fuzz against DittoFS"]
  E8(["T8.4b, T8.5, T8.6b: SET_INFO, rename, listings"]):::sync --> G
  A --> H["T15.8 The Linux client"]
  E8 --> H
  H --> I["T15.9 macOS and Windows"]
  T53 --> J["T15.10 The SMB scenarios"]
  E8 --> J
  T53 --> K["T15.11 The nightly performance run"]
  E8 --> K
  L["T15.12 The dialect range"]
  C --> C1(["after T15.3: E16's burn-down can start"]):::sync
  D --> C2(["every suite this epic turns on runs"]):::sync
  G --> C2
  I --> C2
  J --> C2
  K --> C2
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T15.1 and T15.2 come first: the other suites run on them. smbtorture follows, as the longest list and the one most likely to find a defect. T15.8 to T15.11 can go beside T15.3 to T15.7 once E8's three subtasks are in, and T15.12 at any time.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T15.12 | 0.25 | nothing | one step in a test, and one word of an RFC |
| 2 | T15.1, T15.2 | 4 | T5.3, T5.4 | the fixture, whole, with a real server behind each test |
| 3 | T15.3, T15.4 | 5.5 | PR 2; T5.5 and S6b for T15.4 | one tool, two lists |
| 4 | T15.5 | 3 | PR 2 | WPTS's configuration and its list |
| 5 | T15.6, T15.7 | 6.5 | PR 4; S6b; E8's three | the domain and its two users |
| 6 | T15.8, T15.9 | 4.5 | PR 2; E8's three | the platform clients |
| 7 | T15.10, T15.11 | 2.5 | T5.3, T5.4; E8's three | what runs on the dedicated host |

A suggestion only: one pull request per subtask works as well. PR 3 and PR 4 can be open at once, and PR 6 and PR 7 beside them once E8's three subtasks have merged.

## 9. Open points

1. **Tests RFC 22 answers otherwise, not yet in §18's list.** E13's O2 has the `smb2.ioctl` ones (the list is on #8748) and E6's O4 the calls of `rpc.srvsvc` that §5.2 declines. They are planned entries until §10, §16.5 and §18 are ruled on, so the suite doesn't wait for the ruling. Each then joins §18's list, or is a defect. Owner: E13's and E6's authors, before T16.3.
2. **The least certain figures.** T15.3 and T15.5 depend on how many tests fail, T15.6 on whether WPTS accepts this controller, and T15.9 on `dfs` starting, and finding room for its journal, on two runners it has not run on lately. Fixing what the suites find is E16's, or the epic's that owns the command.
