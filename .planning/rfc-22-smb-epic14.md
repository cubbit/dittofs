# Epic 14: SMB adapter v2 wire tests against Samba

**Sources:** [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §8.1 to §8.5 and Appendix C (wire tests); [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §18's wire-test and suites paragraphs, which own the SMB divergence list, with §3.1, §3.2 and §9.2 for the three rules it names. RFC 20 §8.3 and §8.5 are cited as this document's pull request amends them.
Cited, not owned: RFC 20 §5.4 (the reference captures are the source of golden vectors, which is E2's); [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md) §4.7 and §4.8 (how a known failure is graded, and what a suite's commands may be).

**Track:** B.

**Epic 14 estimate: 7 subtasks, 18 man-days.**

Five man-days above the SMB plan's 13: the comparison goes request by request rather than over one set of fields (about 3), and the epic now registers a nightly suite and checks that every status has a script (about 2).

**Depends on:** epic 2's Samba captures (T2.2); epic 3's signing and sealing functions, and its error table (T3.8); epic 4's NTLM client (T4.2); epic 5's scripted client (T5.8). For the DittoFS side alone: the composed node serving SMB (S5), sign-in from the local directory (S6a), and the handlers of epics 5 to 13 for each script to pass.
**Blocks:** epic 16, which brings this epic's suite to green with the others.

## 1. Goal

One script is sent to Samba and to DittoFS. Both runs are captured, decoded by `tshark`, and compared request by request and field by field. A difference is either a bug, and the run is red, or an entry of the divergence list that cites the RFC 22 rule behind it.

At the end of the epic:

- a script for each area RFC 20 §8.5 names, written once and sent unchanged to either server;
- a comparison that sees one wrong bit, such as a lease granted `RW` where Samba grants `RWH`, and that names the request and the field;
- a control that sends each script to two Samba servers and expects no difference, so that noise is never taken for a bug in DittoFS;
- the SMB divergence list, each entry with its rule, and red once its difference is gone;
- a test that every status of the error table has a script, or a written reason why none can provoke it;
- a nightly suite, `smb-wire`, that reports and blocks no merge.

### 1.1 In scope

The comparison; the runner over the scripted client; the scripts; the divergence list; the list of unprovoked statuses; the nightly suite, and the two RFC paragraphs that say no suite runs these tests.

### 1.2 Out of scope

| Item | Owner |
| --- | --- |
| The scripted client: connections, signing, sealing, sign-in | epic 5 (T5.8) |
| Samba's captures for golden vectors | epic 2 (T2.2) |
| Fixing a difference that is a bug | the epic that owns the command |
| The NFS wire tests, which keep their own comparison | the RFC 21 implementation plan's epic 14 |
| A comparison against Windows Server | by hand, when a Windows client depends on something Samba does differently (RFC 20 Appendix C) |
| Scripts for the RPC services on `IPC$`, quotas, the control codes RFC 22 serves and a Kerberos sign-in | unowned: a row of the plan's §6.5 deferral ledger, added with this document |
| Steps that need a second node | the cluster stage (RFC 22 §18) |

### 1.3 Names used here

- **E2:** test foundations: the handler harness, and Samba's captures in `test/pcap-corpus/smb/`.
- **E3:** negotiation, signing, encryption, credits, the error table.
- **E4:** authentication mechanisms, and `gsstest`, their clients for tests.
- **E5:** sessions and the scripted client, `adaptertest/smbclient`.
- **E6:** trees, `IPC$` and the RPC services. Its T6.1b is numbered in its own document, which is open in [#8939](https://github.com/cubbit/dittofs/pull/8939).
- **S5:** the composed node in a test, `internal/node/nodetest`, serving SMB.
- **S6a:** sign-in against the local directory.
- **Reference:** Samba, as `test/fsfuzz/fixture/smb` runs it: a domain controller and two member servers, `ref` and `ref2`.
- **Step:** one request of a script, by name. **Transcript:** a run's messages, decoded and set against its steps.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests, under `-race` | all | The comparison and the list checks run in `unit` on what `tshark` printed for E2's captures. The live runs need Samba, so they sit behind the `wirediff` tag ([Writing tests](../CLAUDE.md#writing-tests)). |
| rule 2, Fuzz tests where relevant | none | Nothing here decodes a peer's bytes: `tshark` does. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | none | Test code: no metric, span or log line. |
| rule 4, Leaks, allocations and profiles | T14.7 | The run on the node ends with the leak check. No hot path. |
| rule 5, Known failures shrink | T14.7 | `smb-wire` keeps a `known.yaml`. A step that fails because of another epic's command gets a row with that epic's issue, and the change that turns it green removes the row. |
| rule 6, v2 ignores v1 | all | The scripts come from MS-SMB2 and RFC 22, the reference is Samba. |
| rule 7, Real dependencies for properties of those dependencies | all | Real Samba, real TCP, `tcpdump` and `tshark`; the comparison's own tests read Samba's bytes, never bytes this repository encoded. |
| rule 8, Translate, never decide | none | No handler is touched. |
| rule 9, Code comment conventions | T14.1, T14.2, T14.7 | The `decision:` and `ponytail:` notes of §4 sit where §4 says ([Code comments](../CLAUDE.md#code-comments)). |
| rule 10, A test must be able to fail | all | Each test names the bug it catches ([Verifying a change](../CLAUDE.md#verifying-a-change)). |
| rule 11, A symbol is exported only if an interface uses it | all | `test/wire` holds test files only, so it exports nothing. |
| rule 12, Each subtask creates only what it declares | all | The divergence list arrives with its first entry, the list of unprovoked statuses with the test that reads it. |
| rule 13, Nothing deferred is lost | all | §1.2's deferral is a ledger row; the rest is §9. |

## 3. Requirements

R4 and R11 are review rules: no test can fail on them.

### 3.1 Runs and scripts

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | A wire test is a script, a sequence of requests written against a scripted client that sends exactly what it is told, never a kernel client. It runs once against the reference server and once against DittoFS. | invariant | RFC 20 §8.2 | T14.2, T14.7 |
| R2 | Each run is on a fresh share with the same starting tree. | invariant | RFC 20 §8.2 | T14.2, T14.7 |
| R3 | Both runs are captured on the wire, decoded by a protocol dissector into fields, normalised, and compared field by field, request by request. | invariant | RFC 20 §8.2 | T14.1, T14.2 |
| R4 | Scripts are written, never replayed from captures. | invariant | RFC 20 §8.2 | T14.2 to T14.6 |
| R5 | Encryption and signing are off where the protocol allows, so the dissector sees the messages. | invariant | RFC 20 §8.2 | T14.2 (D8) |
| R6 | One script runs with them on, to compare the security exchange itself. | invariant | RFC 20 §8.2 | T14.3 |
| R7 | The reference for SMB is Samba, and there is one reference per protocol. | invariant | RFC 20 §8.5, Appendix C | T14.2 |

### 3.2 Normalisation

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R8 | Each value that means nothing to an SMB client is replaced by a stable token, consistently within a run: nonces, GUIDs, session, tree and async IDs; `FileId`s and numeric file IDs; signatures, encrypted payloads and the lengths of fields that carry only these; server names and domain names; a domain's SIDs; a volume's serial number, and its total and free space. | invariant | RFC 20 §8.3 | T14.1, T14.5 |
| R9 | A time a server set is one token whatever its value. A zero time, a time the script set, and a well-known SID are compared as they are. | invariant | RFC 20 §8.3 | T14.1, T14.5 |
| R10 | Everything else is compared: statuses, flags, which optional fields are present, attribute sets and values, sizes, counts and offsets, credit grants, and the order of entries a reply lists, other than a directory listing's. R12 to R14 say in which form. | invariant | RFC 20 §8.3 | T14.1 |
| R11 | A normalisation rule names a field, never a message. A script's opening, the same in every script, is compared once, in the scripts that test it (D9). | MUST | RFC 20 §8.3 | T14.1 |
| R12 | The entries of a directory listing are matched by name, over all its pages, not by place. An entry only one server lists differs. | invariant | RFC 20 §8.3 | T14.1, T14.5 |
| R13 | An interim response is compared only at a step the script expects to wait. At any other step it is left out, and so is the async form it gives the final response. | invariant | RFC 20 §8.3 | T14.1, T14.4 |
| R14 | Credits are compared as their sum over the responses of a compounded chain, and over the two responses of a request whose interim is left out. At a step that waits, each response's are compared. | invariant | RFC 20 §8.3 | T14.1 |

### 3.3 Divergences

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R15 | A difference that survives normalisation is a bug, and the run is red, or a recorded divergence. | invariant | RFC 20 §8.4 | T14.1, T14.7 |
| R16 | An entry names the script, the field, the two values and the RFC 22 rule that makes DittoFS differ. One with no rule to cite is not accepted. | invariant | RFC 20 §8.4; RFC 22 §18 | T14.1, T14.7 |
| R17 | An entry excuses one named field in one named script. A difference it does not name still fails, and an entry that no longer differs fails until it is removed. | invariant | RFC 20 §8.4 | T14.1 |
| R18 | Where the reference departs from the specification, the specification wins and the entry says so. | invariant | RFC 20 §8.4 | T14.1, T14.7 |
| R19 | The SMB list records what RFC 22's rules make differ from the reference: SMB1 refused, no 8.3 names, the server's own order of ciphers, each entry with its rule. | invariant | RFC 22 §18, §3.1, §3.2, §9.2 | T14.7 |

### 3.4 Coverage and runs

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R20 | There is a script for each of these areas: negotiation and security setup; opens and caching grants; locks; directory listing at buffer edges; attribute and information queries; the operations answered not supported. | invariant | RFC 20 §8.5 | T14.2 to T14.6 |
| R21 | Every status the error table produces has a script that provokes it, or a row in the list of unprovoked statuses with the reason and the test that covers it. A new status with neither fails. | invariant | RFC 20 §8.5 | T14.6 |
| R22 | The wire tests run nightly against the reference, and on demand against a single script. | invariant | RFC 20 §8.5 | T14.7 |
| R23 | A red run keeps both captures and the normalised diff as artifacts. | invariant | RFC 20 §8.5 | T14.2, T14.7 |
| R24 | A run that could not reach the reference server is a failure, never a skip. | invariant | RFC 20 §8.5 | T14.2 |

RFC 20 §8.5 also makes the reference captures the source of golden vectors. E2 does that with `test/pcap-corpus/smb/`.

## 4. Decisions this epic takes

Prior art is given where one was looked for: D1 is the choice of approach, and the others follow from the tools or from what this repository does. A decision names the marker it leaves in the code; one that names none leaves none.

**D1. SMB gets its own ordered comparison, in `test/wire`.** The NFS comparison keeps one sorted set of field paths per capture, so it can't see a wrong size, flag or lease state, nor a status given to the wrong one of two like requests: RFC 20 §8.3's own example would pass. NFS keeps what it has and can move over later. Every file of the package is a test file, since nothing but `go test` uses it. Prior art, both from memory: differential testing (McKeeman, 1998) for one input sent to two implementations; BoringSSL's TLS runner for a scripted peer with a list of accepted failures.

**D2. `tshark`'s PDML is read, not its JSON**, which RFC 20 Appendix C, not normative, suggests. PDML keeps the order of fields and repeats a field as often as it occurs, where the JSON repeats a key in one object and Go's decoder keeps the last. It marks with `size="0"` what `tshark` worked out itself, such as the frame a tree was connected in; a named field so marked, with no children, is never compared. The reader also goes into the `<proto>` elements inside a field: SPNEGO and NTLM sit inside the security blob that way, and a message it decrypted inside the one that carried it. Prior art: `test/pcap-corpus/normalize.py` reads PDML. *Marker:* `decision:` at the reader.

**D3. A message is known by its step's name.** The runner numbers the requests, the same way for each server, and a script sets a `MessageId` only where that is what it tests. A reply is matched by connection, `MessageId` and command, so the path of a field is `<step>/<reply>/<field>`, for example `open-b/reply/RqLs/smb2.lease.lease_state.write_caching`. A step added in the middle of a script renames nothing. A `CANCEL` carries the `MessageId` of the request it cancels and gets no reply; the command tells one it did get from the other request's. A break has no `MessageId` of its own, so the script says at which step it expects one, and it counts for that step only between the step's request and its final response: a server that answers first and breaks afterwards is a difference. A break that asks for no acknowledgement holds nothing back and may come after the response, so the scripts that cause one (T14.4) say which they are. A connection the server closes is an outcome like a reply.

**D4. After a difference the script goes on.** Where the statuses differ, the status is the one difference reported for the body, since the bodies are two different structures; the header and the credits are still compared. On DittoFS's side a step with no outcome is a difference with the value `absent`. A step that needs a value an earlier one did not get, such as a `FileId`, is not sent, and is not red where an earlier step's final reply is: one with another status, or one that did not come. After any other difference, such as another credit count or a value missing from a reply that came, the first step not sent is red too. So it is after a difference that an entry of `known.yaml` excuses, and each step not sent then needs an entry of its own, of which the run names one at a time. *Markers:* `decision:` at the comparison of statuses, and at what stops a script.

**D5. A token names the first place that held the value, by the order of the steps, requests included.** So the `FileId` a `CREATE` returned is checked in the `READ` that sends it. Tokens numbered in that order would all shift after one missing reply, and one cause would be many differences (D4). A listing's file IDs get their tokens once its entries are matched. A tree's ID is unique in its session alone, and an async ID on its connection. Zero, all ones, and any value the script itself sent, such as a lease key, are compared as they are.

**D6. A server's times are one unnumbered token.** Samba stamps files with the kernel's clock, whose step is some milliseconds, so two operations may or may not get the same time. *Marker:* `ponytail:` at the token's rule: this comparison can't see a time that changed by mistake; RFC 22 §18's rows for §9.3 cover it. Number a time per file and field if a script ever needs the relation.

**D7. Requests are plain structs written with `encoding/binary`, with no codec of the adapter's.** A script must not share a codec with the server it checks. Prior art: the NFS scripts do the same. *Marker:* `decision:` at the request bodies.

**D8. Every script signs, and one also seals.** RFC 22 §4.1 requires signing of every authenticated session, so it can't be off. A signed message is still readable, and only its signature is a token. The `sealed` script is decrypted by `tshark`, which works the keys out from the sign-in and the test user's password.

**D9. The opening of a script is compared once**, as RFC 20 §8.3 allows. Every script negotiates and signs in the same way. Those replies are compared in the scripts `negotiate`, `session` and `sealed`; in the others they have to succeed. The node is not in the fixture's domain, so its NTLM challenge differs from Samba's (RFC 22 §4.1), and the list would otherwise need the same entries for every script. *Marker:* `decision:` where a script marks its opening.

**D10. The reference is the fixture `fs-fuzz` runs, with a mode for the wire tests.** In that mode it mounts nothing, and its members serve three more shares, each with a stored descriptor on its root: `wire`, one that is read-only, and one the second user can't enter. It also sets what puts Samba where RFC 22 puts DittoFS: signing mandatory and no DFS, which are settings of the whole server, and `kernel share modes` and `posix locking` off, without which this Samba grants no durable handle. `fs-fuzz` keeps its own configuration. A script names what it makes in `wire`, and the runner takes that away before each run, outside the capture. The alternative, a script of its own that starts Samba as `smb-record.sh` does, is a second way to do one thing.

**D11. The control compares the fixture's two Samba servers.** One server compared with itself has the same name and `ServerGuid` both times, so a missing rule for either would only show on DittoFS, as a false bug.

**D12. The nightly suite reports and blocks nothing.** `smb-wire` is `tier: nightly`, `blocking: false`. Prior art: `fs-fuzz/samba`. *Marker:* `decision:` beside the entry in `test/suites.yaml`: make it blocking once its `known.yaml` is empty and it has been green for two weeks.

**D13. Samba stays at the fixture's version**, the one Debian 12 ships, 4.17.12 today, and a run prints it. RFC 20 Appendix C, not normative, says the current release. Raising it moves `fs-fuzz` and `integration/ad-dc` too, so it is a change of its own. A newer Samba likely grants directory leases (from memory), which RFC 22 §6.2 does not, so its first run would bring new entries.

## 5. Target tree

```text
test/wire/                    test files only
  read_test.go                tshark's PDML into messages, and messages to steps     T14.1
  token_test.go               the rules by field: tokens, left out, matched by name  T14.1
  compare_test.go             two transcripts to a list of differences               T14.1
  diverge_test.go             an entry of the divergence list, and the check         T14.1
  script_test.go              a script and its steps; the request bodies             T14.2
  security_test.go            negotiate; session, sealed, tree                       T14.2; T14.3
  open_test.go                open, lease, durable, lock, notify                     T14.4
  info_test.go                listing, info                                          T14.5
  errors_test.go              errors, refused; every status has a step or a row      T14.6
  wire_test.go                tag wirediff: the fixture, the capture, TestWire       T14.2; T14.7
  node_test.go                tag wirediff: the node, its users and shares           T14.7
  known.yaml                  steps red over a command not served or not right       T14.7
  testdata/
    pdml/                     pieces of E2's captures, as tshark prints them, and
                              the script that cuts them                              T14.1
    divergences.yaml          the SMB divergence list                                T14.7
test/fsfuzz/fixture/smb/      the mode for the wire tests; its shares                T14.2; T14.3
test/suites.yaml              the suite smb-wire                                     T14.7
.github/workflows/tests.yml   smb-wire in the plan job's selection                   T14.7
docs/internals/testing.md     regenerated, and how to run one script                 T14.7
docs/internals/rfcs/          RFC 20 §8.5's and RFC 22 §18's suites paragraphs       T14.7
```

## 6. Subtasks

### T14.1 The comparison

**Subtask T14.1 estimate: 3.5 man-days.**

- **Track:** B. **Depends on:** E2's T2.2.
- **Covers:** R3, R8 to R18.

**Deliverables:**

- the reader, from `tshark`'s PDML and a script's steps to a transcript, used by T14.2;
- the table of rules by field: token kinds, fields left out, lists matched by name;
- the comparison, from two transcripts to the differences, each with its path and two values, used by T14.2 and T14.7;
- an entry of the divergence list, `script`, `steps`, `field`, `reference`, `dittofs`, `rule` and an optional `note`, which excuses its two values in each of its steps and is red once one of them no longer differs so, and the check, from differences and entries to what is red, used by T14.7. The `note` is where an entry says that Samba departs from the specification or from Windows.

**Acceptance criteria:**

- a transcript with a message `tshark` calls malformed or one left encrypted is an error, never an empty comparison;
- a field with named bits is compared bit by bit, and by its whole value where only a bit without a name differs;
- create contexts are matched by name, and their order is compared as one value;
- a page of a listing is compared by its status, count and size, and its entries over the whole listing;
- an entry whose `rule` is not a section or appendix of RFC 22 is refused, as is an unknown key or two entries for one field; an entry matches exact values, with no wildcard and no prefix.

**Tests:** in `unit`, on Samba's own bytes, as `tshark` printed them:

- a capture against itself is equal, and with one thing changed it differs at that path and nowhere else: a lease state, a status, a credit, an NTLM challenge flag, a capability bit without a name, a missing context, a missing listing entry, a break too many, a close in place of a reply, a reply to a `CANCEL` (a comparison that sees names and not values, or stops at the security blob);
- two like requests whose statuses are swapped differ twice (replies compared as a set);
- equal, in turn: a listing in another order and cut into other pages; a real interim and its async final reply against the same request answered at once; a chain's credits moved to its last reply (noise taken for a bug);
- the `FileId` of another open in a `READ` differs, and so does a zero time against a time (tokens that do not tell two values apart, or hide a missing one);
- the list: each refusal above, an entry whose difference is gone, and one whose value is not the entry's (an entry that excuses more than it names).

Rules: 7, 9, 10.

### T14.2 The runner, `negotiate` and the control

**Subtask T14.2 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T14.1, E5's T5.8, E4's T4.2.
- **Covers:** R1 to R5, R7, R20, R23, R24.

**Deliverables:**

- a script: its name, its connections and its steps, each with a name, its request, the status Samba answers, and whether it waits, expects a break or has no reply; used by T14.3 to T14.6;
- the fixture's mode of D10, brought up and down by `TestMain`. Its three shares come with T14.3, whose scripts are the first to open one;
- the capture, on the interface that holds the fixture network's gateway address, of the runner's own ports. `tshark` reads it from standard input, since Ubuntu's AppArmor profile limits the files it may open;
- `TestWire/<script>/samba`, the control: the script runs against `ref` and `ref2`, and the two transcripts are equal. Each step is a subtest of its own;
- the script `negotiate`: each dialect alone and all together; every capability asked for and none; each negotiate context, and one the server does not know; no cipher in common; only 2.0.2; SMB1 with and without an SMB2 dialect; a second `NEGOTIATE`.

**Acceptance criteria:**

- every reply the client read is in the capture, or the run fails as a bad capture;
- a step Samba answers with another status than the script's, or not at all, fails and names the step: the script no longer tests what it says;
- with no reference, or one that does not answer, the test fails;
- a red run leaves both captures and the list of differences in the test's artifact directory.

**Tests:** the control over `negotiate`, live (a value that differs between two correct servers and has no rule). A script with one step whose status is wrong on purpose fails at that step and leaves its three files (a mismatch that is only logged, or a red run with nothing to look at). A reference address nobody listens on fails (an outage read as a pass).

Rules: 1, 7, 9, 12.

### T14.3 Sessions, sealing and trees

**Subtask T14.3 estimate: 2 man-days.**

- **Track:** B. **Depends on:** T14.2.
- **Covers:** R4, R6, R20.

**Deliverables:** the three shares of D10, and three scripts, each run by the control:

| Script | Steps |
| --- | --- |
| `session` | NTLM; a wrong password; a null session; an unsigned and a tampered request; a `SessionId` never issued; re-authentication as the same user; `PreviousSessionId`; `LOGOFF` and a request after it. A second connection bound, then used, comes with epic 5's T5.6, which gives the client its binding |
| `sealed` | a sign-in, a chain, and a request that waits, all encrypted; an unencrypted request on the session |
| `tree` | a data share and `IPC$`; a share that does not exist; a user with no access; a read-only share; a request on a tree already disconnected |

**Acceptance criteria:** the control is green for each. In `sealed`, `tshark` reads every message of both directions.

**Tests:** the control, live. A run of `sealed` decoded with a wrong password fails (an encrypted run that compares nothing).

Rules: 7, 10.

### T14.4 Opens, caching, locks and notification

**Subtask T14.4 estimate: 2.5 man-days.**

- **Track:** B. **Depends on:** T14.2.
- **Covers:** R4, R13, R20.

**Deliverables:** five scripts, each run by the control:

| Script | Steps |
| --- | --- |
| `open` | each disposition on a missing and on an existing file; each create option; each create context of RFC 22 Appendix D; share modes across two opens; delete on close; a chain of `CREATE`, `WRITE`, `FLUSH`, `READ` and `CLOSE`; a read across the end of the file and one past it |
| `lease` | each lease state, versions 1 and 2, and each oplock level; a break by a second client, acknowledged, acknowledged a second time and with a wrong state; an upgrade; a lease asked for on a directory |
| `durable` | each durable request, a reconnect by both contexts, and one with the wrong lease key |
| `lock` | shared and exclusive; a conflict; a wait that is granted and one that is cancelled; a list of ranges; an unlock of a range not held; length zero |
| `notify` | a change of each filter; a reply too large for its buffer; a `CANCEL`; the directory closed under it |

**Acceptance criteria:** the control is green for each. Each step that waits has its interim compared. An interim or a break the script expects and the reference does not send is red, and so is one that no step expects: two servers of one kind would leave it out alike.

**Tests:** the control, live (a break or an interim matched to the wrong step).

Rules: 7, 10.

### T14.5 Listings and information

**Subtask T14.5 estimate: 2 man-days.**

- **Track:** B. **Depends on:** T14.2.
- **Covers:** R4, R8, R9, R12, R20.

**Deliverables:** two scripts, each run by the control:

| Script | Steps |
| --- | --- |
| `listing` | each directory class; a buffer that holds exactly the first entry, and one byte less; a listing resumed, restarted, and with a new pattern; a pattern with no wildcard; a pattern that matches nothing; `SMB2_RETURN_SINGLE_ENTRY` |
| `info` | each class of RFC 22 Appendix E, asked at its exact size and one byte short; each class that can be set, then asked again; owner, group, DACL and SACL, and an owner that does not exist |

**Acceptance criteria:** the control is green for both. The script makes the files of its starting tree, so every server holds the same ones. Each server lists in its own order, so the steps at a buffer's edge use a directory whose names all have the same length: a page then has one size whichever entries it holds. A page's length is compared as if its last entry were padded like the others, and a reply cut to its room is compared as far as it goes.

**Tests:** the control, live (a volume's serial number with no rule). The two Samba servers share a disk and a domain, and may list in one order and number their files alike, so free space, a SID, a file's number and the length of a page are tested on pieces of Samba's captures, in `unit`.

Rules: 7, 10.

### T14.6 Statuses and what is not supported

**Subtask T14.6 estimate: 2.5 man-days.**

- **Track:** B. **Depends on:** T14.2, T14.3, T14.4, T14.5, E3's T3.8.
- **Covers:** R4, R20, R21.

**Deliverables:**

- the script `errors`: a step for each status of the error table that a client can provoke and no other script does, such as `STATUS_DIRECTORY_NOT_EMPTY`, `STATUS_CANNOT_DELETE`, `STATUS_DISK_FULL` and `STATUS_DUPLICATE_OBJECTID`;
- the script `refused`: the control codes RFC 22 Appendix F refuses, the classes Appendix E.3 refuses, and a command, a class and a control code that do not exist. `FILE_OPEN_BY_FILE_ID` is a step of `open`, with the other create options;
- the list of unprovoked statuses, a table in the test: a status, why no client makes Samba answer it, and the test that covers it. Some need a disk fault, a full store or an outage below the server; to inject those on both sides would cost 2 to 3 man-days more, and some have no equivalent in Samba;
- `TestEveryStatus`, which reads the error table's golden file, the statuses the scripts declare, and that list.

**Acceptance criteria:** a status of the error table with neither a step nor a row fails. So does a row for a status some step declares, one with no reason, and one whose test does not exist in the package it names.

**Tests:** `TestEveryStatus`, in `unit` (a new error row whose status nobody ever compared with Samba, or a row whose covering test was removed); the control over both scripts, live.

Rules: 7, 10, 12.

### T14.7 DittoFS beside Samba, every night

**Subtask T14.7 estimate: 2.5 man-days.**

- **Track:** B. **Depends on:** T14.3, T14.4, T14.5, T14.6, S5, S6a, E5's T5.3, E6's T6.1b. A step whose command no epic serves yet is a row of `known.yaml`, so the rest need not wait for it.
- **Covers:** R1, R2, R15, R16, R18, R19, R22, R23.

**Deliverables:**

- `TestWire/<script>/dittofs`: the script against `ref` and against the composed node, compared, the differences checked against the list, each step a subtest. The node runs in the test, on loopback at port 445 (`tshark` takes what a higher port sends for a client's), with the fixture's three shares, with its users, who sign in by NTLM, and with a key for a `cifs` name, so that it names the sign-in mechanisms Samba does;
- `divergences.yaml`, from the first runs, each entry read against its rule. Expected: how SMB1 alone is refused (§3.1); capabilities (§3.1); the NTLM challenge's target and names (§4.1); short names, in `info` and `listing` (§9.2); volume attributes (Appendix E.2); a write on a read-only share (§16.5); the control codes Samba serves and RFC 22 does not (Appendix F). Samba offers no compression either, so the same pull request takes "no compression" out of RFC 22 §18's list, as an entry with no difference is red. RFC 22 §3.2 gets the two rules it lacks and the entries cite: a context sent twice, and no signing algorithm in common;
- `known.yaml`: a step red over a bug, or over a command not served, with the issue of the epic that owns it;
- the suite `smb-wire`, in the `go-json` format, whose one command is `go test -tags=wirediff ./test/wire/`; and `docs/internals/testing.md` on how to run one script;
- RFC 20 §8.5's and RFC 22 §18's suites paragraphs name `smb-wire`.

**Acceptance criteria:**

- the suite's nightly cell runs, and its verdict is the known list's;
- `dt run smb-wire TestWire/lock` runs one script;
- no difference is excused without a rule: a surviving one with none is a bug with an issue, or a proposal to change the RFC.

**Tests:** `TestWire`, live (any reply that differs from Samba's). Before the suite is registered, a capability planted in the node's `NEGOTIATE` reply turns `negotiate` red at that field, and removing one entry of the list turns its script red (a comparison that never runs). The node is watched for what it leaves behind (`nodetest.Watch`), its memory budgets included.

Rules: 4, 5, 7, 9, 12, 13.

## 7. Order of work

```mermaid
flowchart TD
  CAP(["Samba's captures, E2's T2.2"]):::sync --> T1["T14.1 The comparison"]
  T1 --> T2["T14.2 The runner, negotiate and the control ⛔"]:::blocker
  CL(["the scripted client, E5's T5.8, and the NTLM client, E4's T4.2"]):::sync --> T2
  T2 --> C1(["after T14.2: a script runs against two Samba servers and they agree"]):::sync
  T2 --> T3["T14.3 Sessions, sealing and trees"]
  T2 --> T4["T14.4 Opens, caching, locks and notification"]
  T2 --> T5["T14.5 Listings and information"]
  T2 & T3 & T4 & T5 --> T6["T14.6 Statuses and what is not supported"]
  ERR(["the error table, E3's T3.8"]):::sync --> T6
  T6 --> C2(["after T14.6: the two Samba servers agree on every script"]):::sync
  T3 & T4 & T5 & T6 --> T7["T14.7 DittoFS beside Samba, every night"]
  NODE(["S5, S6a, E5's T5.3, E6's T6.1b"]):::sync --> T7
  classDef blocker stroke:#c0392b,stroke-width:3px
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T14.1 needs nothing that is still to be written. T14.3, T14.4 and T14.5 can be done in any order, or at the same time.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T14.1 | 3.5 | none | the comparison, tested on captures already in the tree |
| 2 | T14.2, T14.3 | 5 | PR 1 | the runner, and the scripts up to a signed session and a tree |
| 3 | T14.4, T14.5, T14.6 | 7 | PR 2 | the scripts on files, and the check that every status is covered |
| 4 | T14.7 | 2.5 | PR 3 | the DittoFS side, the list and the suite |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

1. **What T5.8's client must offer.** Its text says it signs in through `gsstest`, but the import test refuses `gsstest` to a file that is not a test's, the client's own among them. The client has to be given the sign-in by its caller, as `nfsclient` is given each token. This epic also needs from it: a chosen `MessageId`, credit charge and credit request for each member of a chain; raw bytes, for SMB1; a bad signature; each message as it arrives, interims, breaks and the server's close included. T5.8 will probably take more than its 1.5 man-days. To settle in epic 5, before T5.8 is written.
2. **Padding and the order of create contexts.** RFC 20 §8.3 compares them, and RFC 22 has no rule to cite where they only place another field. If a run on the node shows such a difference, propose RFC 20 §8.3 to leave that field out, by name, as T14.7 does for the offset of an empty buffer.
3. **The estimates least certain:** T14.1, for how many fields need a rule before two Samba servers agree, and T14.7, for how many differences the first run shows.
