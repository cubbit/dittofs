# Umbrella #4072 (roadmap v1.0-rc: Architecture) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close the 13 open sub-issues of #4072: write each decision into the RFC that owns it,
change the code where it differs, and move the cluster-only issues out of v1.0.

**Architecture:** 2 docs PRs carry the RFC edits; Task 8 adds one sentence to RFC 18. 5 code
PRs follow (Tasks 3, 4 with 5, 6, 7 and 8), each small, each with its test. Issue housekeeping (close, comment, move) happens first and needs no code.

**Tech Stack:** Go, the RFCs under `docs/internals/rfcs/`, the plans under `.planning/`, `gh`.

**Spec:** `.planning/2026-12-16-umbrella-4072-architecture-design.md` (approved 2026-12-17).

## Global Constraints

- Every PR targets `develop`, follows `.github/instructions/pr-opening.instructions.md`, and names
  `Closes #<issue>` and `Part of #4072`.
- Before each PR: 5 separate review agents (adversarial, correctness, simplification,
  architecture, test discipline), then `go fmt ./...`, `go vet ./...`, and the touched packages'
  tests through `test/harness/bin/dt run unit` scoped to them. Agents do not run the full unit
  suite locally.
- A `docs:` commit touches only docs paths or comment-only `.go` changes.
- RFC normative text stays generic: no product or package names.
- Tests: no mocks or stubs; fault injection comes from the journal seam (`journaltest/kit`).
  Synchronise on events, never on time; a 60 s timer is advanced on the injected clock.
- Each new test must fail on its assertion when its fix is reverted. Check this before the PR.
- Sign commits. No AI attribution in commits or PRs.
- Work in a worktree under `~/dittofs-worktrees/`, one branch per PR, off `origin/develop`.

## Review Focus

1. **The 60 s re-read on a device that still fails.** Every attempt fails; the condition stays,
   no event or log line repeats each minute, and other files keep serving. Pinned in Task 6.
2. **An unlink that fails for ever (`EACCES`).** The counter rises once per retry pass (once per
   second), the bytes stay counted, and nothing else changes. Pinned in Task 4.
3. **`Inspect().Segments()` called on every engine `Stats` call.** The unread ranges must come from
   the cheap maintained state, never a walk of every segment. Pinned in Task 6 by reading
   `SuspectSegments` first and listing ranges only when it is above 0.
4. **A provisioning file that already names uid 4294967295.** The reload refuses it with the
   field named; the node keeps its current records. Pinned in Task 8.
5. **An acknowledged range of clean (offloaded) extents.** It moves `acknowledged_extents` with
   `outcome=repairable` and does not raise the loss generation. Pinned in Task 5.

---

### Task 0: Issue housekeeping

No code. Use `gh`. Read each issue's comments first; post the comment, then change the state.

- [ ] **Step 1: #3785.** Comment: RFC 16 §4.1 on develop has `GetMany` and the shared `\x00time`
  rule for `Now`, and `pkg/metadata/kv` follows it. Close as completed.
- [ ] **Step 2: #3647.** Already closed by #8347. Nothing to do; confirm it is still closed.
- [ ] **Step 3: #3503, #3517, #3574.** For each one: post the proposed fix from the design's
  "Out of v1.0-rc" section as a comment; remove it from #4072's sub-issues
  (`gh api -X DELETE repos/cubbit/dittofs/issues/4072/sub_issue -f sub_issue_id=<id>`, where the
  id is the issue's REST `id`, not its number); set milestone `vBacklog`.
- [ ] **Step 4: new bug.** Open it with the `issue-opening` skill: "identity: uid and gid
  4294967295 are accepted on create and by id_range", label `bug`, under #4072, milestone v1.0.
  Body: `validIDs` (`pkg/metadata/users.go`) refuses only 0 and 65534; `Settings.Validate`
  (`internal/identity/settings.go`) checks only `Lo > Hi`. Note its number for Task 8.
- [ ] **Step 5: verify.** `gh api graphql` on #4072's `subIssuesSummary`: total 31 (the design's 33, less the 3 moved out in Step 3,
  plus the new bug), and the open
  ones are #2985, #3513, #3601, #3626, #3646, #3784, #3806, #3807 and the new bug.

### Task 1: Docs PR 1 — journal storage, start rules, identity note

Branch `docs/4072-journal-storage-rfc`. Closes #3784 and #2985; part of #3513 and #3601 (their
code PRs close them).

**Files:**
- Modify: `docs/internals/rfcs/rfc-8-engine.md` (§2.5 refusal list and step 1)
- Modify: `docs/internals/rfcs/rfc-28-journal-format.md` (§2.2, §3.4, Appendix A)
- Modify: `docs/internals/rfcs/rfc-1-journal.md` (§3.9 counter table, §9.4 Groups A and B)
- Modify: `docs/internals/rfcs/rfc-0-data-lifecycle.md` (§10, the "Metadata store lost" row)
- Modify: `docs/internals/rfcs/rfc-18-identity.md` (§2.3 rule 4)
- Modify: `docs/guide/identity.md` (the `id_range` section)
- Modify: `.planning/rfc-8-engine-epic6.md` (R16, R18)
- Modify (comments only): `pkg/engine/recover.go` (the `ponytail:` on the RFC conflict near the
  `expect`-zero path becomes a `decision:`), `pkg/journal/open.go` (`Open` doc lists
  `ErrUnidentified` for zero `expect`)

- [ ] **Step 1: #3784.** RFC 8 §2.5: narrow "not recorded for this node's device" in the list of
  refusals that do not fail `Start` to "a journal found but not recorded". Step 1 gets 2
  sentences: nothing recorded and no journal in the directory → `Start` fails as uninitialised and
  creates nothing; nothing recorded, the metadata store present, and a segment but no `format` file → the device's shares are
  refused by name and `Start` goes on, and the directory is never opened as a new journal.
  RFC 28 §3.4: add the `ErrUnidentified` outcome for zero `expect`, and leave "a start cannot
  proceed" to RFC 8. RFC 0 §10: "a store that records a journal and finds none is Journal device
  lost". Epic 6 R16 and R18: add the `ErrUnidentified` case with zero `expect`.
- [ ] **Step 2: #3513.** RFC 28 §2.2, after "A recycle that fails is an unlink": a paragraph
  "An unlink that fails retires nothing": the segment stays in the set and accounted at its size;
  the journal retries it until it succeeds or the journal closes; a name already absent is an
  unlink done; each failure is counted in `unlink_failures` and does not by itself make the
  journal read-only (an `EROFS` still does); a crash with the unlink pending is §3.4's orphan case. RFC 1 §3.9: add the
  `unlink_failures` row. RFC 1 §9.4 Group B: a row "unlink fails, then succeeds" (seam fails
  `remove` with EIO; used bytes unchanged, counter 1; after the fault clears, freed).
- [ ] **Step 3: #3601.** RFC 28 Appendix A, after the copy-on-write paragraph: the journal's
  directory and the files in it must not have filesystem compression where compression frees the
  zeros written at allocation (NTFS). `Init` and open refuse such a directory, and open refuses
  a directory holding such a file, with the unsuitable-storage error naming the path and the rule;
  the journal never clears the attribute. Then a named exception: on ZFS with compression on,
  allocation reserves no blocks, an append can fail with a no-space error, the failed write returns
  its error so nothing acknowledged is lost, and the journal accepts it.
  Scope the "refused at `Init` as well as at open" list to directory refusals, and make the
  refusal of a directory holding a compressed file open-only. RFC 1 §9.4 Group A:
  2 rows (compressed directory refused at start; a hand-compressed file refused at open).
- [ ] **Step 4: #2985.** RFC 18 §2.3 rule 4: 1 paragraph on how the default `id_range` meets
  client ranges, in 3 cases: Kerberos (owners travel as names, no clash); `AUTH_SYS` with
  `uidNumber` in the directory (only minted IDs can clash; keep explicit uids outside the range);
  `AUTH_SYS` with a client-side algorithmic mapping (SSSD maps into 200 000 to 2 000 200 000; the
  same user gets different uids on client and server, which this RFC does not solve). Same
  content, with the example ranges, in `docs/guide/identity.md`.
- [ ] **Step 5: comments in code.** `recover.go`: replace the `ponytail:` about the RFC conflict
  with a `decision:` stating both cases and pointing to RFC 8 §2.5. `open.go`: the zero-`expect`
  sentence lists `ErrUnidentified`.
- [ ] **Step 6: verify.** `test/harness/bin/dt run lint-repo` passes. `go build ./...` passes.
  `rg -n "not recorded for this node" docs/internals/rfcs/` finds only the narrowed sentence.
- [ ] **Step 7: commit, review, PR.** One `docs(rfc):` commit. 5-lens review. Open the PR with
  `Closes #3784`, `Closes #2985`, `Part of #3513`, `Part of #3601`, `Part of #4072`.

### Task 2: Docs PR 2 — data safety

Branch `docs/4072-data-safety-rfc`. Closes #3646; part of #3806 and #3807.

**Files:**
- Modify: `docs/internals/rfcs/rfc-0-data-lifecycle.md` (new §10.4 after §10.3)
- Modify: `docs/internals/rfcs/rfc-1-journal.md` (§3.8 cites §10.4; §3.9 rows)
- Modify: `docs/internals/rfcs/rfc-28-journal-format.md` (§3.3 cites §10.4; the "no timer" line)
- Modify: `docs/internals/rfcs/rfc-8-engine.md` (§11.1, §11.2 row, §15 row)
- Modify: `docs/internals/rfcs/rfc-25-observability.md` (§3.9 `journal_range_unreadable` source)
- Modify: `.planning/rfc-1-journal-epic6.md` (R48, T6.2)
- Read: `gh api repos/cubbit/dittofs/pulls/3511/comments` (the proposed §10.4 text, under
  "Proposed RFC 0 §10.4")

- [ ] **Step 1: #3646.** RFC 0 §10.4 "What a user is promised about damaged data", from the
  proposal, with these changes: *recoverable* is RFC 28's *unread*, *unrecoverable* is *corrupt*
  or proven gone (one vocabulary); "notifies the administrator" becomes "raises a health
  condition"; no error names in normative text ("a transient error"); the SMB resend signal is
  marked as applying from SMB's release. The fault table is informative, with one pointer per row
  to the owning RFC. Keep the 2 `decision:` markers (why a resend signal is required; why a bad
  checksum is final). RFC 1 §3.8, RFC 28 §3.3 and RFC 25 §3.9 cite §10.4 instead of restating.
- [ ] **Step 2: #3806.** RFC 8 §11.1: while a journal serves, the engine raises
  `journal_range_unreadable` for each unread range the journal reports for a suspect segment,
  naming the segment and the range, and clears it when the journal no longer reports the range.
  RFC 28 §3.3: while a range is reported, the journal re-reads it every 60 s; a re-read that
  returns bytes ends the unread state as any read does; a range read within the bounded attempts
  raises nothing. Narrow "no timer retries an unread record" to exclude this re-read. RFC 8 §11.2
  "Journal range unreadable" row: the serving case. RFC 8 §15: a row (a held record's read fails
  with EIO while serving → condition names segment and range, other files serve; the fault
  clears → condition clears after the next re-read; again with `Acknowledge`). RFC 25 §3.9: source
  "RFC 28 §3.3, RFC 8 §11.1".
- [ ] **Step 3: #3807.** RFC 1 §3.9: `corrupt_extents` counts only extents that failed
  verification; new row `acknowledged_extents`, labelled `outcome` = `data_loss` (offloaded bit
  unset) or `repairable` (set), extents dropped by an operator's acknowledgement of an unread
  range, and no alert of its own. Epic 6 R48 and T6.2: the generation rises for a corrupt or
  acknowledged extent whose offloaded bit was unset; T6.2 names `acknowledged_extents`.
- [ ] **Step 4: verify.** `test/harness/bin/dt run lint-repo` passes. `rg -n "10\.4"
  docs/internals/rfcs/rfc-1-journal.md docs/internals/rfcs/rfc-28-journal-format.md
  docs/internals/rfcs/rfc-25-observability.md` finds a citation in each.
- [ ] **Step 5: commit, review, PR.** One `docs(rfc):` commit. 5-lens review. PR with
  `Closes #3646`, `Part of #3806`, `Part of #3807`, `Part of #4072`.

### Task 3: `Allocate` contract (#3626)

Branch `fix/3626-allocate-contract`. Can start in parallel with Tasks 1 and 2.

**Files:**
- Modify: `pkg/journal/internal/storage/storage.go:53-55`
- Modify: `pkg/journal/journaltest/kit/file.go` (`seamFile.Allocate`)
- Modify: `pkg/journal/internal/platform/alloc_linux.go`, `alloc_darwin.go`, `alloc_windows.go`,
  `alloc_windows_test.go` (comments only, to match the contract)
- Test: `pkg/journal/internal/storage/contract_test.go`

**Interfaces:** Produces the contract text for `storage.File.Allocate`; no signature change.

- [ ] **Step 1: failing test.** Add a contract case "Allocate of an empty range past the end
  changes nothing": write 10 bytes at 0; `Allocate(4096, 0)` returns nil; the file's size is
  still 10 (`got size %d, want 10`).
- [ ] **Step 2: run it.** `go test ./pkg/journal/internal/storage/ -run 'Contract' -v`. Expected:
  FAIL on the seam env with `got size 4096, want 10`.
- [ ] **Step 3: fix.** Contract comment: "Allocate allocates the n bytes at offset off, so a later
  WriteAt into them needs no new space. Bytes no write has reached read as zeros. Bytes a write
  already reached inside the range may read as before or as zeros: a caller allocates a range
  before it writes to it. An empty range does nothing." Seam: return nil when `n == 0`, before any
  size change. Platform comments say the same.
- [ ] **Step 4: pass.** Same command, PASS on every env the contract runs.
- [ ] **Step 5: commit, review, PR.** `fix(journal): pin Allocate over written bytes and an
  empty range`. PR closes #3626.

### Task 4: `unlink_failures` counter (#3513)

Branch `feat/4072-journal-loss-counters` (shared with Task 5: one PR). After Task 1 merges.

**Files:**
- Modify: `pkg/journal/internal/segment/retire.go` (`RetireCounters`, the `Remove` error path, `Counters()`)
- Modify: `pkg/journal/internal/datapath/stats.go` (carry the field)
- Modify: `pkg/journal/stats.go` (`Counters.UnlinkFailures`)
- Modify: `internal/node/stats.go` (the counter row)
- Modify: `pkg/journal/internal/datapath/stats_test.go` (`TestStatsEveryFieldIsServedOrNamed`
  names the new field)
- Test: a new test in `pkg/journal/internal/segment/` beside the retire tests, the node stats test,
  and `TestRFC1B_UnlinkFailsThenSucceeds` in `pkg/journal/conformance`, which replaces the
  `owner: epic 9` entry of `test/journal/trace.yaml`'s "unlink fails, then succeeds" row

**Interfaces:**
- Produces: `RetireCounters.UnlinkFailures uint64`; `journal.Counters.UnlinkFailures uint64`;
  series `dittofs_journal_unlink_failures_total`.

- [ ] **Step 1: failing test** `TestRetireUnlinkFailureIsCountedAndRetried`: on the seam, inject a
  fault on `OpRemove` that fails once with EIO; retire a segment. Assert after the first pass:
  `Counters().UnlinkFailures == 1` and `FreedBytes` unchanged and the segment still in the set.
  Advance the retry (shorten `retryEvery` as the existing retire tests do, wait on the
  condition): `FreedBytes` rose by the cap, `UnlinkFailures` still 1.
- [ ] **Step 2: run it.** `go test ./pkg/journal/internal/segment/ -run TestRetireUnlinkFailure -v`.
  Expected: FAIL to compile (no field), then on `UnlinkFailures`.
- [ ] **Step 3: implement.** An `atomic.Uint64` beside `freedB`, added to in the `Remove` error
  branch that is not `fs.ErrNotExist`; carried through `Counters()`, `datapath` stats and
  `journal.Counters`. Node row: `{"UnlinkFailures", "unlink_failures_total", "Unlinks of retiring
  segments that failed; each is retried and its bytes stay counted.", ...}`.
- [ ] **Step 4: pass.** The segment test and `go test ./internal/node/ -run Stats`.
- [ ] **Step 5: commit.** `feat(journal): count failed unlinks of retiring segments`.

### Task 5: `acknowledged_extents` counter (#3807)

Same branch and PR as Task 4. After Task 2 merges.

**Files:**
- Modify: `pkg/journal/internal/durability/loss.go` (the counter switch)
- Modify: the durability counters struct and its read, `pkg/journal/internal/datapath/stats.go`,
  `pkg/journal/stats.go` (`AcknowledgedExtentsDataLoss`, `AcknowledgedExtentsRepairable`)
- Modify: `internal/node/stats.go` (a labelled series like `corruptExtents`)
- Test: `pkg/journal/internal/durability/loss_test.go`

**Interfaces:**
- Produces: `journal.Counters.AcknowledgedExtentsDataLoss`, `AcknowledgedExtentsRepairable uint64`;
  series `dittofs_journal_acknowledged_extents_total{outcome}`.

- [ ] **Step 1: failing test.** In the table at `loss_test.go` (row "acknowledged dirty"), add the
  2 new counter columns; "acknowledged dirty" expects raises 1, ackDataLoss 1, every other counter
  0. Add "acknowledged clean" (offloaded): raises 0, ackRepairable 1, others 0. Each mismatch
  message names the counter.
- [ ] **Step 2: run it.** `go test ./pkg/journal/internal/durability/ -run Loss -v`. Expected: FAIL.
- [ ] **Step 3: implement.** 2 switch cases after the corrupt ones: `l.Reason ==
  core.LossAcknowledged && !l.Offloaded` → ackDataLoss; `l.Reason == core.LossAcknowledged` →
  ackRepairable. Carry them to `journal.Counters`. Node: `journalDesc("acknowledged_extents_total",
  "Extents dropped by an operator's acknowledgement of an unread range.", "journal", "outcome")`,
  emitted as `corruptExtents` is.
- [ ] **Step 4: pass.** Durability test and `go test ./internal/node/ -run Stats`.
- [ ] **Step 5: commit, review, PR.** `feat(journal): count extents an acknowledgement drops`.
  PR closes #3513 and #3807.

### Task 6: `journal_range_unreadable` while serving (#3806)

Branch `feat/3806-range-unreadable-serving`. After Task 2 merges.

**Files:**
- Create: `pkg/journal/internal/datapath/unread_retry.go` (the 60 s re-read pass)
- Modify: the journal's background start and stop (where the retire worker is started), to run
  the pass on the journal's injected clock
- Modify: `pkg/engine/engine.go` (`Stats`, beside `readOnlyCondition`) and `pkg/engine/recover.go`
  or `health.go` (the condition builder)
- Modify: `internal/node/stats.go:535-538` (drop the wrong `decision:`; export
  `suspect_segments` as a gauge)
- Test: `pkg/journal/internal/datapath/` (re-read pass), `pkg/engine/` (condition), node stats

**Interfaces:**
- Produces (journal, internal): `func (c *Core) retryUnreadPass(ctx context.Context)` — for every
  ref the unread set reports as unread, retry it as a gated read does (`reapplyUnread` for a file
  ref under its append domain, `retryForgetUnread` for a forget-shaped one, the content retry for
  a content ref); a failure changes nothing and logs nothing new. Constant
  `unreadRetryEvery = 60 * time.Second`.
- Produces (engine): `func unreadRangeConditions(segs []journal.SegmentInfo, dir string, id
  journal.ID) []Condition` — one condition per `UnreadRanges` entry, `Detail` naming the segment
  and the range, same `Name` as the open path (`conditionJournalRangeUnreadable`).
- Consumes: `journal.Stats.SuspectSegments`, `journal.Inspector.Segments()`.

- [ ] **Step 1: failing journal test** `TestUnreadRangeReReadEvery60s`: on the seam, make a held
  record's segment read fail with EIO while serving (the record becomes unread). Advance the
  injected clock 60 s with the fault still on: the range is still reported. Clear the fault,
  advance 60 s: `Stats().SuspectSegments == 0` and the range is no longer in
  `Inspect().Segments()`.
- [ ] **Step 2: failing engine test** `TestRangeUnreadableWhileServing`: same fault through the
  engine fixture. `Stats()` shows `journal_range_unreadable` with the segment and range; a read
  of another file succeeds; after the fault clears and the clock passes 60 s, the condition is gone.
  Repeat with `Acknowledge` in place of clearing the fault.
- [ ] **Step 3: run both.** Expected: FAIL (the condition is never raised; the range stays).
- [ ] **Step 4: implement the pass.** A ticker on the journal's clock, stopped at close, calling
  `retryUnreadPass`. It takes the same locks a gated read takes.
- [ ] **Step 5: implement the engine side.** In `Stats`, for each journal: when
  `st.SuspectSegments > 0`, append `unreadRangeConditions(j.j.Inspect().Segments(), dir, id)`;
  otherwise list nothing (no walk). Node: replace the `decision:` and add
  `{"SuspectSegments", "suspect_segments", "Segments holding a range a read failed on and no read has answered since.", ...}`.
- [ ] **Step 6: pass.** Both tests, `go test ./pkg/journal/... ./pkg/engine/ ./internal/node/`
  scoped to the touched packages, then `test/harness/bin/dt run journal-conformance` and
  `engine-conformance`.
- [ ] **Step 7: commit, review, PR.** `feat(engine): raise journal_range_unreadable while the
  journal serves`. PR closes #3806.

### Task 7: refuse NTFS compression (#3601)

Branch `feat/3601-refuse-ntfs-compression`. After Task 1 merges. Windows only.

**Files:**
- Modify: `pkg/journal/internal/platform/cachepolicy_windows.go` (`checkDirVolume` runs the
  compression rule, then `checkVolumeCache`, the write-cache rule) and `calls_windows.go` (the
  listing's calls, `FindFirstFile`, `FindNextFile` and `FindClose`, in the `calls` table)
- Create: `compression.go` (the verdict, portable) and `compression_windows.go` (the probe)
- Test: `compression_test.go` (the verdict on every platform), and on Windows
  `compression_windows_test.go` in `platform` (real NTFS compression, and each call of the probe
  failed through the `calls` table) and in `pkg/journal`

**Interfaces:** the refusal is the existing unsuitable-storage refusal (`ErrUnsuitableStorage`),
naming the path and "NTFS compression".

The probe reads every attribute through the `calls` table. It opens the directory
(`CreateFile`, `GetFileInformationByHandle`), which follows a junction to its target, and reads
each regular file's attributes from the directory listing (`FindFirstFile`, `FindNextFile`), so
no file is opened and a file being unlinked cannot fail the check. Every regular file is checked,
not only segments, as the copy-on-write rule does, so the check fails closed. The check runs where `CheckDir` runs, at
`Init` and open, so a segment compressed by hand is refused at the next open.

- [ ] **Step 1: failing tests.** Verdict rows: compressed directory refused naming it; a
  directory without it holding a compressed segment, or another compressed file, refused naming
  the file. On Windows: real compression on a directory, a segment and a junction's
  target; `Init` and `Open` refuse naming the path.
- [ ] **Step 2: run them** on a Windows host or CI (`GOOS=windows go vet ./pkg/journal/...`
  locally). Expected: FAIL.
- [ ] **Step 3: implement.** Read the attributes through the `calls` table, refuse when `FILE_ATTRIBUTE_COMPRESSED` is
  set. The journal never calls `FSCTL_SET_COMPRESSION`.
- [ ] **Step 4: pass** on Windows CI.
- [ ] **Step 5: commit, review, PR.** `feat(journal): refuse an NTFS compressed directory or
  file`. PR closes #3601.

### Task 8: refuse uid and gid 4294967295 (new bug from Task 0)

Branch `fix/<bug>-uid-max`. Independent.

**Files:**
- Modify: `pkg/metadata/users.go` (`validIDs`)
- Modify: `internal/identity/settings.go` (`Settings.Validate`)
- Modify: `docs/internals/rfcs/rfc-18-identity.md` §2.3 rule 3 (one sentence)
- Test: `pkg/metadata/metadatatest` (beside `testReservedIDsRefused`), `internal/identity/settings_test.go`,
  the provisioning reload test

- [ ] **Step 1: failing tests.** Creating a user with uid 4294967295 is refused with an invalid
  argument naming the uid (same for a group's gid). `Settings{IDRange: {Lo: 1, Hi: 4294967295}}.Validate()`
  returns an error naming `id_range`. A provisioning file naming uid 4294967295 is refused at
  reload, the field named, and the existing records are unchanged.
- [ ] **Step 2: run them.** Expected: FAIL.
- [ ] **Step 3: implement.** A named constant `noID = math.MaxUint32` (`(uid_t)-1`, never an
  identity); `validIDs` refuses it beside 0 and 65534; `Validate` refuses `Hi >= noID`. RFC 18
  §2.3 rule 3: "4294967295 is no principal's uid or gid".
- [ ] **Step 4: pass.** Run the touched packages and `metadatatest` through its Badger store.
- [ ] **Step 5: commit, review, PR.** `fix(identity): refuse uid and gid 4294967295`. Closes the bug.

### Task 9: close out

- [ ] **Step 1:** after every PR merges, check #4072: all its sub-issues closed. Close #4072 if
  nothing else was added to it.
- [ ] **Step 2:** `graphify update .` after the code PRs merge.

## Order

Task 0 → Tasks 1, 2, 3, 8 in parallel → Tasks 4+5 (one PR, after 1 and 2), 6 (after 2),
7 (after 1).
