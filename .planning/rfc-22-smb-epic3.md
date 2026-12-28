# Epic 3: Negotiation and the connection's stages

**Sources:** RFC 22 [§3.1](../docs/internals/rfcs/rfc-22-smb.md) (dialects), §3.2 (algorithms), §3.3 (credits, sizes and the pending ceiling), §4.1 (the signing and encryption rules), §10 (the `IOCTL` header rules), §16.5 (errors), Appendix F (`VALIDATE_NEGOTIATE_INFO`) and Appendix G (`NEGOTIATE`, `ECHO`, `CANCEL`); RFC 20 §4.5, §4.6, §4.7 (the `Security`, `Flow` and `HoldCodec` stages), §5.5 and §7.3.
**Track:** A.

**Epic 3 estimate: 9 subtasks, 24 man-days.**

**Depends on:** sync point **S2, SMB test foundations in CI** (E2's handler harness); E1's request state, operation table and error table. The loopback rows of T3.9 also wait for **S3, SMB scaffold on core** (RFC 20's S3 with its T6.3).
**Blocks:** E5, which signs in over these stages, and through it sync point **S4**.

## 1. Goal

A connection negotiates its dialect and algorithms, signs and encrypts, accounts credits and message IDs, holds and cancels requests, and answers every service error from one table. The stages are tested without a socket; `NEGOTIATE` and `ECHO` also run over loopback.

### 1.1 In scope

- The `NEGOTIATE` codec and its handling for SMB 2.1, 3.0, 3.0.2 and 3.1.1, and the refusal of SMB1 and SMB 2.0.2.
- Signing, encryption and preauthentication integrity as the connection's `Security` stage.
- `VALIDATE_NEGOTIATE_INFO`, with the `IOCTL` codec and the table that dispatches by control code.
- Credits as the `Flow` stage, and the message-ID window in the `Security` stage, whose `Unwrap` takes each request's ID.
- The `HoldCodec`: interim and final responses, `CANCEL` keys, the pending ceiling.
- The SMB error table, total over the service's errors and `core`'s refusals.
- `ECHO` and `CANCEL`.

### 1.2 Out of scope

- The hold floor, the node hold pool, the interim timer and the re-drive: `core`'s (RFC 20 §4.6), delivered by RFC 20's plan.
- `SESSION_SETUP`, the session registry, channels, binding, re-authentication, expiry, the session-in-setup cap and the rule that a request names a session it holds: E5 (ledger of the SMB plan, row "registry/binding").
- Kerberos ticket address checks and the NTLM messages: E4.
- Keyless confinement at `TREE_CONNECT` and the share's encryption flag as stored state: E6.
- The `Hold` values of the held rows and the recall and freeze bounds: E9, subtask T9.5.
- Compression, the RDMA transform and QUIC: not offered (§3.2), not built.

### 1.3 Names used here

- **E1**: epic 1, SMB surface. **E2**: epic 2, test foundations. **E4**: authentication mechanisms. **E5**: sessions. **E6**: trees, `IPC$` and RPC services. **E7**: opens and files. **E9**: leases, breaks and held requests.
- **S1**: SMB surface frozen. **S2**: SMB test foundations in CI. **S3**: SMB scaffold on `core`. **S4**: a guest session over loopback.
- **Key source**: the lookup the `Security` stage uses to find a session's keys and requirement; E5 implements it over its registry; this epic ships its conformance suite and the smallest in-memory implementation that passes it.
- **RFC 22 §17 S1**, **S2**, **S11**, **S27**: that RFC's invariants, always cited with their section; a bare S<n> is a sync point.
- **Window**: the set of message IDs a connection will accept (MS-SMB2 3.3.5.2.3).

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests, under `-race` | all | Each stage is tested alone over the in-memory key source and E2's handler harness, with no fake written for one test ([Writing tests](../CLAUDE.md#writing-tests)). |
| rule 2, Fuzz tests where relevant | T3.1, T3.4, T3.5 | `NEGOTIATE` and `IOCTL` join the codec's one fuzz target, `FuzzCodec`; the transform header has its own. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | T3.6, T3.8 | No span, metric or log key is added by a stage; `core` records them. Credits reach `InFlight`, and the error table names its protocol `smb`. |
| rule 4, Leaks, allocations and profiles | T3.3, T3.4, T3.9 | Sign, verify, seal and open have allocation benchmarks; loopback tests end in `adaptertest.CheckLeaks`. |
| rule 5, Known failures shrink | T3.9 | A negotiate or credit test of `smbtorture` or `wpts` that turns green leaves the known-failure list; none is added. |
| rule 6, v2 ignores v1 | all | Nothing is copied from v1. |
| rule 7, Real dependencies for properties of those dependencies | T3.3, T3.4, T3.5, T3.9 | Signing, encryption and the preauthentication hash are checked against Microsoft's published vectors, and against a Windows client's captures where none is published; the dialect rows against a real client. |
| rule 8, Translate, never decide | T3.8, T3.9 | The table maps errors; no handler here calls a mutating service method. |
| rule 9, Code comment conventions | all | As `CLAUDE.md`, "Code comments". |
| rule 10, A test must be able to fail | all | Each test below names the defect it catches. |
| rule 11, A symbol is exported only if an interface uses it | all | Only the key source and what `core`'s interfaces need is exported. |
| rule 12, Each subtask creates only what it declares | all | The `ops/ioctl/` package arrives with its first code, T3.5. |
| rule 13, Nothing deferred is lost | all | §1.2 names the owner of each part left out. |

## 3. Requirements and invariants

### 3.1 Negotiation

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | The server negotiates the highest of 3.1.1, 3.0.2, 3.0 and 2.1 offered inside `adapters.smb.dialects`. | MUST | RFC 22 §3.1 | T3.2 |
| R2 | An SMB1 `NEGOTIATE` naming `SMB 2.???` gets the SMB2 multi-protocol response; one that does not, `SMB 2.002` alone included, is closed. | MUST | RFC 22 §3.1 | T3.1, T3.2 |
| R3 | A client offering only SMB 2.0.2 is answered `STATUS_NOT_SUPPORTED`. | MUST | RFC 22 §3.1, §17 S1 | T3.2 |
| R4 | `Capabilities` holds exactly §3.1's table for the dialect; an "if asked" bit only when the request sets it. | MUST | RFC 22 §3.1 | T3.2 |
| R5 | On 3.1.1 the server takes the first of its own order the client offers: SHA-512; AES-256-GCM, AES-128-GCM, AES-256-CCM, AES-128-CCM; AES-GMAC, AES-CMAC. 3.0, 3.0.2 and a 3.1.1 client that sends no signing context sign with AES-CMAC; 3.0 and 3.0.2 encrypt with AES-128-CCM. 2.1 signs with HMAC-SHA256. | MUST | RFC 22 §3.2; MS-SMB2 3.1.4.1, 3.1.4.3 | T3.1, T3.2, T3.3, T3.4 |
| R6 | The netname context is read and not checked; compression, RDMA transform and transport capabilities are not offered. | MUST NOT | RFC 22 §3.2 | T3.1, T3.2 |
| R7 | Every `NEGOTIATE` response sets `SMB2_NEGOTIATE_SIGNING_REQUIRED`. | MUST | RFC 22 §4.1 | T3.2 |
| R8 | `MaxReadSize`, `MaxWriteSize` and `MaxTransactSize` are 8 MiB. | bound | RFC 22 §3.3 | T3.2 |
| R9 | A second `NEGOTIATE` on a connection is not answered and closes it. | MUST | RFC 22 §4.1 | T3.2 |
| R10 | A 3.0 or 3.0.2 client's `FSCTL_VALIDATE_NEGOTIATE_INFO` is answered. | MUST | RFC 22 §3.1, Appendix F | T3.5 |
| R35 | An `IOCTL` whose `Flags` is not `SMB2_0_IOCTL_IS_FSCTL` is `STATUS_NOT_SUPPORTED`, before its `FileId` is looked up and before R36 is checked. | MUST | RFC 22 §10; MS-SMB2 3.3.5.15 | T3.5 |
| R36 | A `VALIDATE_NEGOTIATE_INFO` whose `MaxOutputResponse` is below its 24-byte response, 0 included, closes the connection with no reply. | MUST | RFC 22 §10; MS-SMB2 3.3.5.15.12 | T3.5 |
| R37 | Every gateway node answers the installation's ID as `ServerGuid`, across restarts. | MUST | RFC 22 §3.1 | T3.2, T3.9 |

### 3.2 Signing and encryption

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R11 | After setup every request is signed or encrypted, else `STATUS_ACCESS_DENIED` with a zero signature. | MUST | RFC 22 §4.1, §17 S11; RFC 20 §5.5 | T3.3 |
| R12 | A bad signature, on any request but a `CANCEL` (R13), is answered `STATUS_ACCESS_DENIED`, signed, on its message ID, and the connection stays open. | MUST | RFC 22 §4.1 | T3.3 |
| R13 | The window is checked before the signature; a message ID outside it or already used closes the connection with nothing signed. A `CANCEL` skips the window and consumes no message ID, and its AES-GMAC nonce sets the cancel bit. One whose signature fails closes the connection with nothing sent (D7). | MUST | RFC 22 §4.1; RFC 20 §5.5; MS-SMB2 3.3.5.2.3, 3.3.5.2.4, 3.3.5.16, 3.1.4.1 | T3.3, T3.6 |
| R14 | A keyless session is exempt from signing. | MUST | RFC 22 §4.1 | T3.3 |
| R15 | Session, signing and encryption keys and the preauthentication hash stay in the node's memory and are never stored or sent. | MUST NOT | RFC 22 §4.1, §17 S2 | T3.3, T3.5 |
| R16 | A message that fails decryption is not answered and closes the connection. | MUST | RFC 22 §4.1 | T3.4 |
| R17 | An encrypted message's inner headers are checked at unwrap: malformed is `STATUS_INVALID_PARAMETER`, encrypted; too short, misaligned, a command code no request carries, or an unrelated member naming another session, closes. | MUST | RFC 22 §4.1; RFC 20 §5.5 | T3.4 |
| R18 | A tree that requires encryption refuses a plain request in `Unwrap`, before the replay check, when the header names a tree `Unwrap` can resolve. For R39's tree made earlier in the chain, `Route` makes the check, equal IDs included. The requirement is not applied to a `CANCEL`. | MUST | RFC 22 §4.1; RFC 20 §5.5; MS-SMB2 3.3.5.16 | T3.4 |
| R19 | A chain is signed per member and encrypted once; the last reply is padded to 8 before it is signed. | MUST | RFC 20 §4.7 | T3.3, T3.4 |
| R38 | A session's channels share one nonce sequence, a counter from a random start with random fill, that never restarts under its key. | MUST | RFC 22 §3.2 | T3.4 |
| R39 | A related member whose session or tree, by ID, is not the one its signature and encryption were checked against is refused. A tree a `TREE_CONNECT` earlier in the chain made is accepted if the record met its encryption requirement, and otherwise refused on a row that needs a tree. `Route` fills a state with no session with the session, its `FileId` table and the tree `Unwrap` checked, before it compares. A state with a session and no tree keeps none and is not a mismatch. A tree another request has disconnected is not a mismatch either: `Route` finds it gone by the lookup `Unwrap` resolves a tree with, and clears it from the state. Each refusal is `STATUS_ACCESS_DENIED`. | MUST | RFC 20 §5.5; RFC 22 §5.1 for the tree's encryption requirement; the rest is [the epic 1 document's T1.1](rfc-22-smb-epic1.md) | T3.4 |

### 3.3 Credits, sizes and held requests

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R20 | A connection targets 512 credits, counting those held and those a withheld interim's final response owes; a synchronous or interim response grants what is asked, at least 1, up to the target, and no message ID 1024 or more past the lowest unused one. | MUST | RFC 22 §3.3 | T3.6 |
| R21 | The server never grants past the target but for the one credit that keeps the balance at one, never revokes, and never lets the balance reach zero. | invariant | RFC 22 §3.3 | T3.6 |
| R22 | A request costs one credit per 64 KiB; windows, credits and outstanding requests are per connection. | MUST | RFC 22 §3.3, §17 S2 | T3.6 |
| R23 | A held request's credits are granted in its interim response and its final response grants none, unless the interim withheld them. | invariant | RFC 22 §3.3, §17 S27 | T3.7 |
| R24 | An interim past the pending ceiling, or past the floor with the pool spent, grants only what keeps the balance at one. | MUST | RFC 22 §3.3 | T3.7 |
| R25 | A connection has at most 511 pending requests; a drain's refusals do not count. | bound | RFC 22 §3.3 | T3.7 |
| R26 | `Pends` is true only for a `CREATE` held on a lease or oplock break before the last member of a chain; any other held error there is `STATUS_INTERNAL_ERROR`. | MUST | RFC 22 §16.5 | T3.7 |
| R27 | A synchronous `CANCEL`'s message ID and an asynchronous one's async ID name the same held request; a `CANCEL` that passes is never answered. | MUST | RFC 22 §4.1; RFC 20 §4.7 | T3.7, T3.9 |
| R40 | A `NEGOTIATE`, a `SESSION_SETUP` and a `TREE_CONNECT` get no interim, except as a drain's refusal, however long the service takes: each is held as any other request and answered once, in the sync form. | MUST NOT | RFC 22 §16.5; RFC 20 §4.6 | T3.7 |

### 3.4 Errors

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R28 | Every error the service can return has a row, checked by a test that enumerates them. | MUST | RFC 20 §4.5, §7.3 | T3.8 |
| R29 | Every row of §16.5 maps to its status, `core`'s refusals included; an error with no row is `STATUS_INTERNAL_ERROR`. | MUST | RFC 22 §16.5; RFC 20 §4.5 | T3.8 |
| R30 | `ErrDelay` is mapped by its cause, never by the operation. | MUST | RFC 22 §16.5; RFC 20 §4.5 | T3.8 |
| R31 | `ErrDraining` and `ErrMoved` get an interim that grants the request's credits and no final response. | MUST | RFC 22 §16.5 | T3.7, T3.8 |
| R32 | While draining only releases and flushes run, by each command's `Role`. | MUST | RFC 22 §16.5 | T3.8 |
| R33 | The table's `NotFailure` rows are exactly the pairs §16.5 lists. | MUST | RFC 22 §16.5; RFC 20 §7.3 | T3.8 |
| R34 | A reply header keeps only the four request flags §16.5 names and takes the async form only for a put-off request. | MUST | RFC 22 §16.5 | T3.7, T3.9 |

## 4. Decisions this epic takes

- **D1, the server GUID.** It is the installation's ID, `Deps.Server.Installation`, the same on every node and across restarts. RFC 22 §3.1 requires it. An SMB 3.x client disconnects when a server name it knows answers with another GUID (MS-SMB2 3.2.5.2), and after a node is lost it reaches a surviving one through a floating address (RFC 22 §4.3). MS-SMB2 3.3.3 asks for a newly generated GUID, so this departs from its letter, and a `decision:` marker in T3.2 says so, to be withdrawn if a capture shows Windows clients reconnect cleanly after the GUID changes. A namespace move to another installation changes the GUID under one name; §18's §6.3 move row, not this epic, shows whether a Windows client then reconnects. Prior art: Samba builds its GUID from the NetBIOS name, so it is stable across restarts (`source3/smbd/smb2_negprot.c`); Windows draws a new one at each start (MS-SMB2 Appendix A).
- **D2, the encryption nonce.** RFC 22 §3.2 requires it. Each session's encryption key has one nonce sequence, shared by the session's channels: an atomic 64-bit counter that starts at a random value, and random bytes, fixed for the session, that fill the rest of the 11-byte (CCM) or 12-byte (GCM) nonce. It never restarts while the key lives, re-authentication included. MS-SMB2 3.1.4.3 forbids reusing a nonce within a session; the key is the session's, so a counter per connection would repeat across channels, and a message ID would repeat between an interim and its final response. The random start covers SMB 3.0 and 3.0.2, whose key derivation has a fixed context: two sessions handed the same session key get the same encryption key, and counters from zero would repeat. A `decision:` marker in T3.4 says so. Prior art: Samba counts per session in the low part of the nonce, under a random high part (`source3/smbd/smb2_sesssetup.c`, `smb2_server.c`).
- **D3, a command before `NEGOTIATE`.** MS-SMB2 3.3.5.2.2 disconnects with no reply. No row of the error table can say that: `NoReply` does not close, and `CloseAfter` is read only for a header's decode error. `Unwrap` therefore returns no header, which closes the connection (T3.3). `core` checks a request's version before its needs, so `ErrNotNegotiated` is never the answer; its row is `STATUS_INTERNAL_ERROR`, for totality. A `decision:` marker on the row says so. Prior art: none looked up.
- **D4, `ErrNoFH` and `ErrTooLong`.** `ErrNoFH` is `STATUS_INVALID_HANDLE`, the answer of MS-SMB2 3.3.5.2.7.2 to a related member with no file ID. `ErrTooLong` is raised only for a compound row's member cap, which SMB has none of, so its row is `STATUS_INTERNAL_ERROR`, as §16.5 treats `ErrReplyTooBig`. A `decision:` marker on each row says when it would become reachable. Prior art: none looked up.
- **D5, where keys come from.** The `Security` stage reads keys through a small interface it declares; E5's registry implements it. The contract is pinned here because signing cannot be tested without it, and its conformance suite holds both implementations. Prior art: none looked up.
- **D6, a `CANCEL` inside a chain.** `core` settles it: once `Cancels` (T3.7) answers for a `CANCEL`, it ends the hold after `Unwrap`, sends no reply and never reaches `Route`. The members after it run, a related one starting from no request (RFC 20 §4.7). T3.7 therefore removes the scaffold's `ErrCancel` refusal and its `NoReply` row.
- **D7, a `CANCEL` that `Unwrap` would refuse with a signed reply.** It is not answered: `Unwrap` returns no header, which closes the connection. That covers a bad signature (T3.3) and a malformed header (T3.6), whose answer, though never signed, would go out under the target's message ID. A tree's encryption requirement is not applied to a `CANCEL` (T3.4): an asynchronous one names no tree, and MS-SMB2 3.3.5.16 verifies only the session. A refusal would be signed under its target's message ID. MS-SMB2 3.1.4.1 sets the cancel bit on a `CANCEL` request only, so under AES-GMAC the refusal, a response, would take the nonce of the target's own reply, and a second one would repeat it again, since the window never records a `CANCEL`. For a bad signature, MS-SMB2 3.3.5.2.4 asks for `STATUS_ACCESS_DENIED` and allows a disconnect: this takes the disconnect and drops the status, under every signing algorithm. It is also what RFC 22 §4.1 and RFC 20 §5.5 do on a message ID already used, which is what a `CANCEL` carries. A `decision:` marker in T3.3 and T3.4 says so. Prior art: none looked up.

## 5. Target tree

```text
internal/adapter/smb/
  wire/transform.go        T3.4  transform header
  protocol/negotiate.go    T3.2  dialect, capabilities, algorithms
  protocol/preauth.go      T3.5  SHA-512 hash per connection and session
  protocol/security.go     T3.3, T3.4  Unwrap and Wrap
  protocol/credits.go      T3.6  Flow, and the message-ID window Unwrap takes from
  protocol/hold.go         T3.7  HoldCodec
  ops/errors.go            T3.8  the error table
  ops/negotiate.go         T3.1, T3.2  NEGOTIATE structs, contexts and handler
  ops/ioctl.go             T3.5  IOCTL structs and handler
  ops/codec_gen.go         T3.1, T3.5, T3.9  the generated codecs
  ops/ioctl/table.go       T3.5  dispatch by control code
  ops/ioctl/validate.go    T3.5  VALIDATE_NEGOTIATE_INFO
  ops/echo.go              T3.9  ECHO
```

## 6. Subtasks

In the order of their dependencies; the ids are the SMB plan's and are kept.

### T3.1 `NEGOTIATE` codec

**Subtask T3.1 estimate: 2 man-days.**

- **Track:** A. **Depends on:** S2.
- **Covers:** R2, R5, R6.
- **Deliverables:** tagged structs for the request, the response and the negotiate contexts (preauthentication, encryption, signing, netname), generated by the codec generator, used by T3.2; the check in `internal/adapter/smb` that a command in the operation table has a vector in the codec suite, run by every later command; recognition of an SMB1 `NEGOTIATE` and its dialect strings, used by T3.2.
- **Acceptance criteria:**
  - Each struct round-trips its golden `NEGOTIATE` vector, taken from a capture or from MS-SMB2 2.2's layout, exactly.
  - A context list with an unknown type is decoded and the unknown one skipped.
  - A truncated context or a count past the message ends is refused, without reading past the buffer.
- **Tests:**
  - Golden vectors in the codec's suite (unit, real bytes): catches a wrong offset or padding between contexts.
  - `NEGOTIATE` added to the codec's one fuzz target, `FuzzCodec`, seeded with its golden vectors: catches a panic or an over-read on peer bytes.
- **Rules:** 1, 2, 9, 12.

### T3.2 `NEGOTIATE`

**Subtask T3.2 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T3.1.
- **Covers:** R1 to R9, R37.
- **Deliverables:** the dialect, capability and algorithm choice, read by T3.3, T3.4 and T3.5 from the connection's state; the `NEGOTIATE` handler with `Caps` and the `ClientGuid` kept on the connection, consumed by E5; the SMB1 multi-protocol response or close; the server GUID (D1); the negotiated dialect as the version `Route` reports, in place of the scaffold's 0.
- **Acceptance criteria:**
  - Each dialect offered alone and in any order yields the highest inside the operator's range.
  - SMB1 with no SMB2 string and SMB 2.0.2 alone are refused as R2 and R3 say.
  - `Capabilities` matches §3.1's table with every bit asked and with none.
  - A second `NEGOTIATE` closes the connection with no reply.
  - Two adapters built with one installation ID answer one `ServerGuid`, and so does one built again.
  - Every `NEGOTIATE` response, for each dialect, sets `SMB2_NEGOTIATE_SIGNING_REQUIRED` and answers 8 MiB for the three sizes.
  - A netname naming another server is accepted, and no compression, RDMA or transport context is answered.
- **Tests:**
  - Table test over dialect sets and capability bits (unit): catches a bit set for a dialect that does not serve it.
  - 3.1.1 context choice with client orders reversed (unit): catches taking the client's order.
  - Second `NEGOTIATE` on the handler harness (unit): catches an answer signed on it.
- **Rules:** 1, 8, 9, 10.

### T3.5 Preauthentication integrity, `IOCTL` and `VALIDATE_NEGOTIATE_INFO`

**Subtask T3.5 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T3.2.
- **Covers:** R10, R15, R35, R36.
- **Deliverables:** the SHA-512 hash chain per connection over `NEGOTIATE` and per session over `SESSION_SETUP`, read by T3.3 and updated by E5; the `IOCTL` request and response codec; the `ops/ioctl/` table dispatching by control code, used by later epics for their control codes; `VALIDATE_NEGOTIATE_INFO` for 3.0 and 3.0.2, its first row.
- **Acceptance criteria:**
  - Microsoft's published preauthentication hash vector passes.
  - The hash of a session is independent of another session's legs on the same connection.
  - `VALIDATE_NEGOTIATE_INFO` matching the negotiation is answered; one that does not match, or one on 3.1.1, closes the connection (MS-SMB2 3.3.5.15.12).
  - A `VALIDATE_NEGOTIATE_INFO` whose `MaxOutputResponse` is below its 24-byte response, 0 included, closes the connection with no reply (MS-SMB2 3.3.5.15.12).
  - An `IOCTL` whose `Flags` is not `SMB2_0_IOCTL_IS_FSCTL` is `STATUS_NOT_SUPPORTED`, before its `FileId` is looked up (MS-SMB2 3.3.5.15) and before its `MaxOutputResponse` is checked.
  - An unknown control code is refused and the connection kept.
  - The preauthentication hash prints and logs as redacted.
- **Tests:**
  - Hash vector (unit): catches hashing the wrong bytes or order.
  - Mismatched validate on the handler harness (unit): catches a downgrade accepted.
  - Validate with a short `MaxOutputResponse`, 0 included (unit): catches a reply longer than the client asked for.
  - Validate without the flag and with `MaxOutputResponse` 0 (unit): catches the connection closed where `STATUS_NOT_SUPPORTED` is owed.
  - `IOCTL` without the flag, naming a `FileId` that is not open (unit): catches the `FileId` looked up first.
  - `IOCTL` added to `FuzzCodec`, seeded with its golden vectors: catches an over-read on input offsets.
- **Rules:** 1, 2, 7, 9, 12.

### T3.6 `Flow` and the message-ID window

**Subtask T3.6 estimate: 3 man-days.**

- **Track:** A. **Depends on:** S2.
- **Covers:** R13, R20 to R22.
- **Deliverables:** credits as a state machine behind `core`'s `FlowControl`, its grant written into reply headers, replacing the one-credit grant of the scaffold; the message-ID window, whose IDs `Unwrap` takes, so a chain's member answered with no call spends its own; SMB's `Flow` run through `adaptertest.FlowConformance`.
- **Acceptance criteria:**
  - The balance never reaches zero, and passes the target only by the one credit that keeps it at one, under any sequence of requests, interims and finals.
  - `InFlight` reports the requests admitted and not released, with the credit target, 512, as its fixed limit, as `adaptertest.FlowConformance` asks; the credits a client really holds are enforced by the message-ID window. Under a context already ended, `Flow` tries once and returns.
  - A message ID reused or outside the window is reported as such; a `CreditCharge` consumes that many IDs. A `CANCEL` is not checked against the window (T3.3). A malformed header takes its ID before it is answered, and a malformed `CANCEL` closes the connection (D7).
- **Tests:**
  - Property test over random request, grant and cancel sequences (unit): catches a balance of zero, one past the target by more than that credit, or a window wider than 1024 IDs.
  - Window edges with multi-credit charges (unit): catches an off-by-charge window.
  - A malformed header sent twice, and one under an ID never granted (loopback): each closes the connection; catches a refusal that skips the window.
  - `adaptertest` flow conformance: catches a `release` that returns nothing.
- **Rules:** 1, 3, 10.

### T3.3 Keys and signing

**Subtask T3.3 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T3.2, T3.5, T3.6.
- **Covers:** R5, R11 to R15, R19.
- **Deliverables:** key derivation per dialect (3.1.1 from the preauthentication hash), used by E5 at setup; HMAC-SHA256, AES-CMAC and AES-GMAC signing and checking; the key source interface, its conformance suite and in-memory implementation, the interface implemented by E5; the `Security` stage's signing half, which closes on a command sent before `NEGOTIATE` (D3).
- **Acceptance criteria:**
  - Every dialect and signing algorithm passes Microsoft's published vectors, or a Windows client's capture where none is published.
  - Signing uses the session key's first 16 bytes, the whole key only for AES-256 encryption (MS-SMB2 3.3.5.5.3); a 32-byte Kerberos key's vector passes under AES-128 and AES-256.
  - An unsigned request is refused with a zero signature; a bad signature, on any request but a `CANCEL`, is refused signed, its message ID consumed; a `CANCEL` with a bad signature closes the connection with nothing sent (D7); an ID outside the window, on any request but a `CANCEL`, closes the connection with nothing sent.
  - A command sent before `NEGOTIATE`, `CANCEL` included, closes the connection with nothing sent.
  - A signed `CANCEL` carrying its target's message ID passes `Unwrap` under each signing algorithm and leaves the window as it was, and so does a signed asynchronous one carrying any other, 0 included.
  - An unsigned request on a keyless session is accepted, and on a keyed one refused.
  - A chain's members are each signed over their padded bytes.
  - The key type prints and logs as redacted.
- **Tests:**
  - Vectors (unit): catches a wrong label or context in derivation.
  - 32-byte key under both AES sizes (unit): catches the whole key used under 128 and a cut key under 256.
  - Refusals over the in-memory key source (unit): catches a second message signed under one message ID.
  - A signed `CANCEL` carrying its target's message ID, under each signing algorithm (unit): catches a `CANCEL` that closes the connection, consumes an ID, or fails AES-GMAC for a missing cancel bit.
  - A signed asynchronous `CANCEL` whose message ID is 0, under AES-GMAC (unit): catches a window skipped only for the ID of an outstanding request.
  - A 3.1.1 connection with no signing context verifies an AES-CMAC signature (unit): catches AES-GMAC, the head of the server's order, taken when nothing is offered.
  - A `CANCEL` with a bad signature, carrying its target's message ID, under AES-GMAC (unit): catches a signed refusal, which a second such `CANCEL` would repeat under one nonce.
  - Allocation benchmark of sign and check.
- **Rules:** 1, 4, 7, 10, 11.

### T3.4 Encryption

**Subtask T3.4 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T3.3.
- **Covers:** R5, R16 to R19, R38, R39.
- **Deliverables:** the transform header codec; AES-128 and AES-256, CCM and GCM, sealing and opening in place, with room for the header in reply buffers; the nonce counter (D2); the encryption half of the `Security` stage; the check of R39, in `Route`.
- **Acceptance criteria:**
  - Each of the four ciphers passes Microsoft's published vectors, or a Windows client's capture where none is published.
  - A message that fails to decrypt closes the connection with nothing sent.
  - Inner headers are answered or closed as R17 says.
  - A tree that requires encryption refuses a plain request before replay is consulted, when the header names a tree `Unwrap` can resolve, and a signed, plain `CANCEL` there passes; for R39's tree made earlier in the chain, `Route` makes the check, equal IDs included.
  - Interims are sealed; a chain is encrypted once, offsets counted from the record's start.
  - A related member after a `TREE_CONNECT` in its chain runs or is refused as R39 says.
  - Every nonce of one session carries the same fill, and its counter values are distinct and form one unbroken run, across channels and a re-authentication.
  - Two 3.0 sessions given the same session key start their counters at different values.
- **Tests:**
  - Vectors (unit): catches a wrong additional-data range.
  - A related member after a `TREE_CONNECT`, to a plain share (accepted), to an encrypting share in an encrypted record (accepted) and to one in a plain record (refused, also where its header names the new tree's ID, and its message ID, sent again, closes the connection as used (R13)) (unit): catches a rule that refuses every such chain, one that refuses every encrypting share, one that accepts every such chain, or a refusal that gives the ID back.
  - Two `TREE_CONNECT`s in one plain chain, the first to an encrypting share (unit): each connects. Catches a tree's requirement applied to a request that needs no tree.
  - A related member whose state holds another session, and one whose state holds another tree, than the one checked (unit): each is refused, and its message ID, which the window consumed before `Route` ran, closes the connection as used when sent again (R13). Catches a `Route` that does not compare them, or a refusal that gives the ID back.
  - A tree the state marks as made in the chain, used by the second related member after the one that made it (accepted) (unit): catches a `Route` that knows the new tree only from `prev`.
  - A related member whose state holds no tree passes `Route`'s comparison (unit): catches a missing tree refused as a mismatch.
  - A related member whose state holds no session, as after a `CANCEL` in its chain, leaves `Route` with the session, its `FileId` table and the tree `Unwrap` checked (unit): catches a missing session refused as a mismatch, or a tree left empty, which refuses a related `CREATE`.
  - A related member whose tree another request has disconnected, on a row that needs a tree (unit): catches `STATUS_ACCESS_DENIED` in place of `STATUS_NETWORK_NAME_DELETED`.
  - A signed, plain, asynchronous `CANCEL` on a tree that requires encryption (unit): catches a tree requirement read from a header that names no tree.
  - A 3.0 and a 3.0.2 connection seal with AES-128-CCM (unit): catches AES-256-GCM, the head of the server's order, taken when nothing is offered.
  - Native fuzz of the transform header: catches an over-read of a forged length.
  - Concurrent sealing from two connections of one session, before and after a re-authentication, under `-race` (unit): catches a counter kept per connection, which random fill would hide from a test that only looks for a repeat.
  - Two 3.0 sessions over one session key, with a seeded random source per session (unit): catches a sequence that starts at zero.
  - Allocation benchmark of seal and open: catches a copy of the payload.
- **Rules:** 1, 2, 4, 7, 10.

### T3.7 `HoldCodec`

**Subtask T3.7 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** T3.6.
- **Covers:** R23 to R27, R31, R34, R40.
- **Deliverables:** `Key` (never 0: message ID 0 maps to a non-zero key), `Interim` with and without grant and with `after`, `Final`, `Cancels`, `Pends`, and `MaxPending` 511 in `Stages`, consumed by `core`'s hold machinery; the table holds, with the rows `core` asks of one that does; the removal of the scaffold's `ErrCancel` refusal and row, which `Cancels` replaces; `core`'s `Op.Unannounced`, set on the rows of R40, `SESSION_SETUP`'s in E5.
- **Acceptance criteria:**
  - An interim grants the request's credits, or only keeps the balance at one; the final grants the remainder or none. Earlier chain members are granted theirs by their own replies.
  - A `CANCEL` by message ID or async ID names the same key.
  - `Cancels` answers true for every `CANCEL`, one that names no held request included, so none reaches `Route`.
  - `Pends` is true only as R26 says.
  - A request of an `Unannounced` row that lasts, or is held, gets its final reply and nothing before it.
  - A request past 511 pending is `STATUS_INSUFFICIENT_RESOURCES` at once.
  - A drain's refusals do not count towards the 511.
  - `ErrDraining` and `ErrMoved` give an interim with the request's credits and those of the members after it (`after`), and no final response.
- **Tests:**
  - A `CANCEL` by async ID whose message ID is 0 or another request's names the held request's key (unit): catches a lookup by message ID alone.
  - Interim and final header vectors (unit): catches credits granted twice, or a held request's final response in the sync form (R34). R34's four flags are `wire`'s `TestAReplyEchoesOnlyTheBitsItCarries`, already at develop.
  - `Pends` over each held row and command (unit): catches a non-`CREATE` pending mid-chain.
  - Ceiling over the service that E2's harness builds, with a fault wrapper that delays (unit): catches no ceiling.
- **Rules:** 1, 10, 11.

### T3.8 The error table

**Subtask T3.8 estimate: 3 man-days.**

- **Track:** A. **Depends on:** S2.
- **Covers:** R28 to R33.
- **Deliverables:** every row of §16.5 and `core`'s refusals in `ops/errors.go`, by typed kinds, with `NoReply` and `NotFailure` as §16.5 says and no `Hold` (T9.5's); each command's drain role; the totality test, which calls `core`'s `ErrorTable.Gaps` over `vfs.Errors()` and `core.Errors()`, and `NotFailures` for the marked pairs; rows for `ErrNotNegotiated`, `ErrNoFH` and `ErrTooLong` as D3 and D4 say.
- **Acceptance criteria:**
  - The totality test passes over `vfs.Errors()` and `core.Errors()` and fails when a new sentinel has no row.
  - A golden vector per row.
  - `CLOSE`, `LOGOFF`, a break acknowledgement and an unlocking `LOCK` are releases; `FLUSH` and a `WRITE` through an open under a break are flushes; every other command is refused while draining.
  - `&vfs.Delay{}`, a delay with no cause (RFC 17 §4.3 rules it out), is never held as a break.
- **Tests:**
  - Totality and `NotFailure` set (unit): catches a missing or extra row.
  - Golden vectors (unit): catches a status changed by mistake.
  - Role per command (unit): catches a break acknowledgement refused in a drain.
- **Rules:** 1, 3, 8, 10, 11.

### T3.9 `ECHO` and `CANCEL`, over loopback

**Subtask T3.9 estimate: 1.5 man-days.**

- **Track:** A. **Depends on:** T3.2, T3.3, T3.7, T3.8, S3.
- **Covers:** R27, R34, R37, and §18's §3.1 dialect, server GUID and capability rows (the second node's half of the GUID row is **(cluster)**).
- **Deliverables:** the `ECHO` structs, their golden vectors in the codec's suite and in `FuzzCodec`, and the handler; loopback tests of `NEGOTIATE` for each dialect, of `ECHO` and of chains of `ECHO`.
- **Acceptance criteria:**
  - A real client negotiates each dialect and an `ECHO` chain round-trips over loopback.
  - A `CANCEL` that passes `Unwrap` gets no reply, alone or inside a chain; the members after it run, and a related one starts from no request (D6).
  - Negotiate, restart the server, negotiate again: one `ServerGuid`, the installation's ID.
  - §18's §3.1 rows pass on one node, and the dialect test fails with an SMB1 fallback left in.
- **Tests:**
  - Loopback through `core` (integration, real client bytes): catches a stage wired in the wrong order.
  - `adaptertest.CheckLeaks` on each: catches a buffer or goroutine left behind.
- **Rules:** 1, 4, 5, 7.

## 7. Order of work

```mermaid
flowchart LR
  S2(["S2 SMB test foundations"]) --> T1["T3.1 codec"]
  S2 --> T6["T3.6 flow and window"]
  S2 --> T8["T3.8 error table"]
  T1 --> T2["T3.2 NEGOTIATE"]
  T2 --> T5["T3.5 preauth and IOCTL"]
  T5 --> T3["T3.3 signing"]
  T6 --> T3
  T2 --> T3
  T3 --> T4["T3.4 encryption"]
  T6 --> T7["T3.7 HoldCodec"]
  T7 --> T9["T3.9 ECHO, CANCEL, loopback"]
  T3 --> T9
  T8 --> T9
  T2 --> T9
  S3(["S3 SMB scaffold on core"]) --> T9
  classDef sync fill:none,stroke:#888,stroke-width:2px
  class S2,S3 sync
```

T3.3 and T3.4 carry the highest risk (a key or nonce mistake is silent), so T3.6, T3.2 and T3.5 go first.

## 8. Suggested pull requests

A suggestion only: one pull request per subtask works as well.

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T3.1, T3.2 | 5 | S2 | The codec has no consumer without the handler. |
| 2 | T3.6 | 3 | S2 | One state machine with its property tests. |
| 3 | T3.8 | 3 | S2 | One table, one test. |
| 4 | T3.5 | 3 | 1 | Hash chain and the first control code. |
| 5 | T3.3 | 3 | 2, 4 | Signing alone, for a focused crypto review. |
| 6 | T3.4 | 3 | 5 | Encryption alone, same reason. |
| 7 | T3.7 | 2.5 | 2 | Holds. |
| 8 | T3.9 | 1.5 | 1, 3, 5, 7, S3 | The loopback proof. |

## 9. Open points

- **O3, three refusals without a status** (D3, D4). RFC 22 §16.5 leaves them to the table's construction. D3 and D4 are this document's answer, for T3.8 to check against MS-SMB2.
- **O4, §16.6's four chain checks.** RFC 22 names them and no epic's test rows claim them (#5106). T3.7 covers only what `Pends` decides; the rest needs an owner.
- **O5, the `ops/ioctl/` table.** This document creates it in T3.5, with its first control code. The plan's epic 1 still delivers it empty; the change for #8655 moves it here.
- **O6, errors with no stated status.** No RFC gives SMB's answer to `ErrCorrupt` and `ErrLost` outside `FLUSH`, or to `ErrUnknownPrincipal` outside a security descriptor (#5106). Nor does one say what the table answers for an `ErrState` (`NoRecall`), or for an `ErrUnknownPrincipal` in a descriptor, which §16.5 leaves to the handler. T3.8's totality test needs a row for each, so their statuses are settled before it starts.
- **O7, the Windows captures** (T3.3, T3.4). Where Microsoft publishes no vector, their checks need a Windows client's capture, and the plan records Samba captures only (its subtask T2.2). Who records the Windows ones is settled before T3.3 starts.
