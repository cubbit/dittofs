# Umbrella #4072 (roadmap v1.0-rc: Architecture): design decisions

Date: 2026-12-16. Scope: the 13 open sub-issues of #4072. The other 20 are closed.

## Intent

Close every open v1.0-rc architecture question. Each decision goes into the RFC text that owns it,
and code follows where the code differs from the RFC. Cluster-only questions leave v1.0.

## How the decisions were reached

The 13 issues went into 4 groups (identity, journal storage, data safety, cluster). Each group had 2
independent reviewers: a code-architect agent (Opus) and a Fable agent. They checked each issue
against `origin/develop` and the prior art, and the main claims were then checked again by hand.
Where the 2 reviewers disagreed, the project owner, marmos91, decided (marked **owner**); *my
call* marks a choice the design's author made and the owner approved with the design.

## Approaches

- **A. Docs PRs plus code PRs (chosen, owner).** 2 docs PRs carry the RFC edits. Small code PRs
  follow, one per code change. Stale issues close now, each with its evidence.
- B. A decision comment on each issue, with the edits left to the issue owners. Rejected: the
  RFCs would stay inconsistent, and that is what produced these issues.

## Decisions per issue

### Close now (already resolved on develop)

| # | Evidence |
|---|---|
| #3647 | Closed by #8347 (2026-12-16). |
| #3785 | RFC 16 §4.1 carries `GetMany` and the shared `\x00time` rule for `Now`; `pkg/metadata/kv/kv.go`, `fdbkv.go` follow it. |
| #2985 | RFC 18 §2.3 rules 3 and 4: allocation from `identity.id_range` (default 1 000 000 to 1 999 999 999), no default uid, an unmapped uid resolves to 65534. `internal/node/api/res_users.go` and `res_groups.go` allocate; `pkg/metadata/alloc.go` draws. Closed after docs PR 1 adds the range note below. |

### Docs PR 1: journal storage, start rules and identity

- **#3784.** RFC 8 §2.5 step 1: with nothing recorded and a directory that holds no journal, `Start`
  fails as uninitialised and creates nothing. With nothing recorded, the metadata store present, and a segment but no
  `format` file, the device's shares are refused by name (`ErrUnidentified`) and `Start` goes on. Narrow the
  §2.5 list of refusals to "a journal found but not recorded". RFC 28 §3.4 gets the third outcome.
  RFC 0 §10: "a store that records a journal and finds none". Epic 6 R16 and R18 match. The code
  already does this (`pkg/engine/recover.go`); the `ponytail:` there becomes a `decision:`, and the
  `journal.Open` doc lists `ErrUnidentified` for zero `expect`.
  A node with several devices still fails `Start` when one was never initialised (my call: it is a
  configuration error, as PostgreSQL treats an uninitialised data directory).
- **#3513.** RFC 28 §2.2, after "A recycle that fails is an unlink": an unlink that fails retires
  nothing. The segment stays accounted at its size. The journal retries until the unlink succeeds or
  the journal closes, and a name already absent counts as unlinked. Each failure is counted
  (`unlink_failures`, RFC 1 §3.9) and does not by itself make the journal read-only; an `EROFS` still does. A crash with the unlink
  pending is §3.4's orphan case. RFC 1 §9.4 Group B gets a test row.
- **#3601.** RFC 28 Appendix A, beside the copy-on-write paragraph: the journal's directory and the
  files in it must not have NTFS compression. `Init` and open refuse a compressed directory, and open
  refuses a directory holding a compressed file, segment or other, with `ErrUnsuitableStorage`. The journal never clears the attribute
  (owner decision on the issue). **ZFS with compression is a named exception (owner):** allocation
  reserves no blocks there, so an append can fail with `ENOSPC`. The failed write returns its error, so
  nothing acknowledged is lost, and compression is commonly enabled on ZFS. RFC 1 §9.4 Group A gets the row.
- **#2985 follow-up (owner: the client setup is not known yet).** RFC 18 §2.3 rule 4 and
  `docs/guide/identity.md` say how the default range meets AD clients' own ranges, in 3 cases:
  Kerberos (owners travel as names, no clash); `AUTH_SYS` with `uidNumber` in AD (only minted IDs can
  clash); `AUTH_SYS` with SSSD's algorithmic mapping (200 000 to 2 000 200 000; the same user gets
  2 uids). No code change for the range.

### Docs PR 2: data safety

- **#3646.** RFC 0 §10.4: the 2 distinctions (stable and unstable; recoverable is RFC 28's
  *unread*, unrecoverable is *corrupt* or proven gone) and the 5 promises, as normative text, with
  2 `decision:` markers. The fault table is informative, with a pointer per row to the owning RFC.
  The SMB resend signal is marked as v1.1. RFC 1 §3.8, RFC 28 §3.3 and RFC 25 §3.9 cite §10.4.
- **#3806.** RFC 8 §11.1: while a journal serves, the engine raises `journal_range_unreadable` for
  each unread range the journal reports (RFC 1 §3.7, §4.4), naming the segment and the range. It
  clears the condition when the journal no longer reports the range. **While a range is reported,
  it is re-read every 60 s (owner)**, so a healed device clears on its own. The journal runs this
  re-read, because RFC 28 §3.3 already gives retries of an unread record to the journal; a re-read
  that returns bytes re-applies the record as any read does. The engine only raises and clears the
  condition, so its API does not grow (my call). RFC 28 §3.3's "no timer retries an unread record"
  is narrowed to exclude this re-read. A read that
  succeeds within the bounded retry raises nothing. RFC 8 §11.2 row, a §15 row, and RFC 25 §3.9
  names RFC 8 §11.1 as a source.
- **#3807.** RFC 1 §3.9: `corrupt_extents` counts only extents that failed verification. **An extent
  dropped by an acknowledgement counts in a new `acknowledged_extents`, with the same `outcome`
  label, and raises no alert of its own (owner).** Epic 6 R48 and T6.2 add the acknowledged reason
  that RFC 1 §3.8 already raises the generation for.

### Code PRs (after the docs PRs, each one small)

1. **#3626.** `pkg/journal/internal/storage/storage.go`: bytes a write reached inside the range are
   unspecified afterwards (kept or zeros); an empty range does nothing. The seam
   (`journaltest/kit/file.go`) stops growing the file on `n == 0`. The contract test gets an
   empty-range case. No RFC change.
2. **#3513.** `unlink_failures` counter in the retire path. The retry rate stays the retire
   worker's once per second (`retryEvery`); a backoff is out of scope.
3. **#3601.** Windows check in `pkg/journal/internal/platform`: refuse `FILE_ATTRIBUTE_COMPRESSED`
   on the directory, and on each regular file in it, at `Init` and open. The attributes are read
   through the `calls` table: the directory's handle and the directory listing.
4. **#3807.** `acknowledged_extents` in `pkg/journal/internal/durability/loss.go`; update
   `loss_test.go`'s acknowledged row; export the series.
5. **#3806.** The engine derives `journal_range_unreadable` from the journal's reported unread
   ranges while it serves; the journal's 60 s re-read of each reported range (journal
   conformance suite). Export `SuspectSegments`: the `decision:` at
   `internal/node/stats.go:535` says nothing sets it, but `datapath/stats.go:208` does.
6. **New bug.** `validIDs` (`pkg/metadata/users.go`) accepts uid and gid 4294967295
   (`(uid_t)-1`), and an `id_range` can reach it. Refuse it on every write (create, edit, the
   provisioning file), and refuse an `identity.id_range` that reaches it
   (`internal/identity/settings.go`). Stored records need no migration: v2 serves new
   installations only (RFC 18 §11). My call.

### Out of v1.0-rc (owner): cluster only

These do not touch a single node. They leave #4072 and move to milestone `vBacklog`. No roadmap
epic for RFC 10 or 11 exists (my call). Each issue gets a comment with the proposed fix:

- **#3503.** The issue's fix ("replay raises the generation again") carries nothing across a crash,
  because the generation is in memory only. Fix: at every open, each loss record found at open of a
  kind that raises the generation sets the replica's loss point again, and the engine serves no
  shard of the journal until those points are durable (the reconcile pattern of RFC 8 §2.5).
- **#3517.** The 2 questions are resolved (RFC 27 §2.1: only the first partition's holder writes
  at start; RFC 9: the start rewrite is that holder's first `Recheck`). The residual: a holder
  paused past its lease can put a stale nonce after its successor, and fence the installation
  (fails closed). A lease-epoch guard on `RecordNonce` does not stop it, because the claim put to
  the store has no condition. Fix: a small set of intended nonces, or a `decision:` that accepts it.
- **#3574.** A primary whose journal turns read-only relinquishes each of its shards on that journal
  at once (RFC 10 §7.2). The journal then reopens in place. A read-only replica is removed at once.
  Open question for the RFC 10 owner: may the shard be claimed back when every replica is gone?

## Non-goals

- No change to the default `id_range` and no SSSD-compatible mapping until the customer's NFS client
  setup is known.
- No retry backoff for a failed unlink.
- No RFC 10 or 11 text in v1.0.

## Left to the builder

The exact wording of each RFC edit, the test row names, and the order of the code PRs.
Every PR follows the repo's pull request rules.
