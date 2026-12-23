# RFC 17 filesystem service: implementation plan (stage 2 of #3119)

Stage 2 of wiring the RFC 16 store into the server (#3119, route B): the filesystem service of
[RFC 17](../docs/internals/rfcs/rfc-17-vfs.md), `*vfs.Filesystem`, the one component that orders every call across
the metadata store, open state ([RFC 14](../docs/internals/rfcs/rfc-14-open-state.md), stage 1) and the engine
([RFC 8](../docs/internals/rfcs/rfc-8-engine.md), stage 3). Adapters call it through `vfs.Service`; they move onto
it in stage 5.

**Status:** draft for review. Pieces 1 to 7 have merged into `feat/storage-v2`: pieces 1 and
2 (#3533, #3534), piece 3's store side (#3532) and piece 3 itself (#3535), and pieces 4 to 7
(#3558, #3577, #3597, #3606).

**Terms.** A bare §N is RFC 17's; this plan's own sections are "plan §N". Vnn is a row of RFC 17
§6. Route B: the new service is built beside today's server, and nothing switches over until
stage 5. E11 is the item of #3152 that puts the engine on the RFC 16 store.

## 1. What already exists

- **The store** (`pkg/metadata/kvstore`, merged): the filesystem calls `Namespace`, `Files` and
  `Capacity` (RFC 7), D4's resolver calls `Principals`, and admission reads the share views; plan §5 Q3 lists the calls among these that are missing.
- **Open state** (`pkg/openstate`): stage 1 landed on `feat/storage-v2` with #3489 (80d9a1972),
  pieces 1 to 8, `DropShare` included.
  `vfs.New` takes `*openstate.Table` in `Deps.Open` but keeps only its seven views (§2.3).
- **The engine:** not built. Journal v2 has its types, errors and data-path declarations
  (#3157, #3159, #3162, #3190); the engine itself is stage 3 (#3152, E11).
- **Today's server** on `develop`: `pkg/metadata.Service`, the protocol handlers that each order
  their own calls, and the lock package; stage 4 deleted the service and the lock package from
  `feat/storage-v2`. Route B ports none of it (D1), except the pseudo-filesystem (piece 3).

## 2. Decisions to settle

**D1. Route B: the filesystem is built over the new store, not over today's `metadata.Service`.**
- `Deps.Meta` is `*kvstore.Store` from the first piece; §2.3's `*metadata.Store` is edited to
  match (D7), since on `feat/storage-v2` that name is today's interface.
- §9's slices 1–3, which first delegate to today's `metadata.Service` and lock manager, are a
  migration of today's server; on `feat/storage-v2` they would build a second filesystem that route B
  then deletes. §9 says the same in a `decision:`: slice 1's delegation and slice 3's shim are
  skipped, and slice 0's types come from the new store.

**D2. Single node only.** The filesystem and nothing else of §2: no `Gateway`, `Serve`, `Router`,
`Transport` or `Peers`, which §9 puts in its own cluster slice. `Deps.Peers` is nil, and every
call that names a second primary on a cluster runs locally. Left out with it: the multi-node tier,
moving the adapters onto `vfs.Service` (stage 5) and RFC 20's shared pipeline, pNFS layouts
(§10.2) and compound batching (§10.1).

**D3. The engine through `Content`.** `internal/vfs` declares `Content`: exactly the RFC 8 methods
§3.5's table and §5.3 call, no more. Its conformance suite is written first, then the smallest
in-memory `Content` that passes it; the real `*engine.Engine` satisfies the interface unchanged
at stage 3. The in-memory `Content` stays: it stands in for the engine in the unit tiers and in
`memory.New`, and the engine passing the same suite is what keeps the two together
([RFC 29 §4.11](../docs/internals/rfcs/rfc-29-test-harness.md#4.11%20Test%20doubles)). The method list (plan §4)
is the contract to agree with the journal v2 team before either side builds against it.

**D4. Identity through a minimal real resolver in `internal/vfs/admit` (settled on #3526).**
- There is one resolver until RFC 18 lands, so `Deps` has no `Identity` field yet; §2.3 keeps
  `Deps.Identity` as the target RFC 18 brings. RFC 18's plan (#4058) adds the field in its epic 1
  and moves this resolver into identity in its epic 3.
- It lives in `internal/vfs/admit`, since resolving the caller is admission's step 4 (§4.9), over
  the share's policy built from one `ShareIndex.Share` read (the share, its `GrantVersion` and
  its export policy in one snapshot, RFC 16 §3's `SharePolicy`), `ByProtocolID` (a `Claimed`
  caller's uid), `Groups`, `Grant` and `User` (refusing a disabled or deleted principal, RFC 18 §6.1), filling
  `Caller.Mapped` before squash and `Principal` after it, so open state receives the unsquashed
  principal (RFC 14's `Caller.Principal`). It is the resolver, not a fake of it, so squash is
  written once.
- It caches nothing, so there is no cache key to get wrong in the meantime:

  ```go
  // ponytail: resolves from the store's ShareIndex.Share, Groups and Grant alone,
  // uncached; RFC 18's resolver replaces it, behind Deps.Identity, adding the
  // cache and directories.
  ```
- `Deps.Auth` and `Deps.Names` wait for RFC 18 with the `Principals` area (piece 3): RFC 18's
  plan (#4058) adds them in its epic 1 and fills them in its epics 3 and 4 (its S2).

**D5. Packages as §2.4 lays them out.** `pkg/vfs` is the contract (types, errors, ID codecs,
`Service`, `Callbacks`, `Events`) plus `vfstest` (`Memory`, `Faults`, `Callbacks`, `Null`) and its
`suite`. `internal/vfs` is the filesystem, one file per operation, with `admit`, `pseudofs`,
`lockorder`, `quota` and `authz` as subpackages, and `contenttest`, the `Content` suite and the
in-memory `Content` (D3).

**D6. Tests in §8's tiers, cheapest first.** Every piece lands with its unit-tier cases over the
in-memory store, the in-memory `Content` (D3) and the real open-state table on `sim.TestClock`
(`pkg/sim/clock.go`); no area stands in for an open-state view. The integration tier needs the
real engine, so it starts with stage 3; until then its cases, and so the V-rows, run against the
in-memory `Content`.
Every stage 2 case is plain `go test` under `pkg/vfs` and `internal/vfs`, so the harness's `unit`
suite runs it on every PR. RFC 17's integration tier is not the harness's `integration` suite
(`-tags=integration`, Docker). No registered suite runs `go test -fuzz`, so §8's nightly fuzz
targets run only their seeds, as unit cases, until one does.

**D7. The RFC moves with the code** (§9): a piece that needs a signature change edits the RFC in
the same PR. Known now, and more will come as pieces are built:
- §2.3's `Deps.Meta` becomes `*kvstore.Store` (D1, piece 2). `Deps.Metrics` is a
  `prometheus.Registerer` until RFC 25's `metrics.Registry` exists, which §2.3 keeps naming,
  under a `ponytail:` at the field: a `Registerer` takes any label, a `share` label included,
  which the `Registry` refuses; `Clock` and `Logger` (a `*slog.Logger`, `slog.Default()` when nil)
  are added when something first uses them (#3526);
- RFC 7 §11.1's `Capacity` gains `Quota`, the read view the filesystem already uses (piece 9);
- §3.5 gains `Watches.Changed` after each change committed in a directory (RFC 14 §2.5), and
  §2.3 gives `Names`, `Attributes` and `Data` the `Watches` view (piece 10);
- from piece 1's build: §3.4's `DecodeStateID` returns `(OpenRef, error)`, and every encoder
  returns an error for a value that doesn't fit;
- from piece 1's build: §3.0's `Protocol` aliases `entity.Protocol`, `GrantKind` and
  `RevokeReason` alias open state's, and RFC 18's `Service` is `SignInService` beside
  `vfs.Service`.

The questions piece 1's build left open, which may add more, are plan §5 Q4.

**D8. What #3526 settled** (written into RFC 7, 14, 16, 17, 21 and 22 by #3529):
- Every method but `Principals`' `SignIn`, `ServerNames` and `Spell`, `NoticeCallbacks` and `Lease` takes a `vfs.Call` (`Identity`, `Protocol`,
  `Client`, `Session` and `Channel{Seq, Replay}`), not an `Identity` with more fields: the
  resolver caches only `Identity`, so over NFSv4.1 and SMB two machines signed in as one user
  never share a client. A call that names no open leaves `Client` unused. NFSv4.0's client is the
  one on the state its stateid resolves to, or for an operation that names an open or lock owner,
  that owner's client, and only a client confirmed under NFSv4.0: the NFS adapter answers a
  stateid whose client was not `NotYours` before calling the filesystem (RFC 21 §5.2 rule 5).
  NLM's is the host's client record. An NFSv4.0 client is offered no delegation (RFC 21 §5.3), so
  beyond that the opener-only rule is the whole check, and the address recorded at
  `SETCLIENTID_CONFIRM` is for callbacks only. The rule is stated once, in RFC 14 §2.2.
- `Authorize` and `Granted` both take the parent directory (`via`); delete through it needs `via`
  to hold an entry naming the file, read in the same transaction, with the sticky rule (RFC 19
  §3.1 step 7).
- A share's or client rule's read-only narrowing is `ErrReadOnly`; a user's `read` grant is
  `ErrAccess` (§4.3, RFC 18 §6.1's `ReadOnlyCause`).
- The export policy stores `MinProof`, `MinProtection` and `ReadOnly`; `Flavors` stays for
  SECINFO and `MinKerberos` goes (RFC 16 §2.3).
- `*Filesystem`'s lifecycle close is `Stop`. The node, not `DeleteShare`, joins a removed share:
  `DeleteShare` marks and answers `202`, and the node calls `JoinShare` then `DropShare` for each
  shard it is primary of whose share's removal has reached step 3 and whose `rm` row is not yet
  offloaded, while serving and at start (§2.5, §4.9, RFC 16 §2.3.2 step 3). This store runs only
  the mark, so until its later steps land, that is each share it has marked.
- The filesystem keeps no event queue: it calls the sink, which never blocks and alone counts drops
  (§2.5, §3.3, §7).
- `Record`, `ClientByName` and `Spell` are on `Mutates`' read-only list; `Find`, which can mint a principal, is
  not (§3.1).
- `*vfs.Server` is `*vfs.Filesystem` (#3529's review).
- Shard numbers are installation-wide (#3551, RFC 16 §2.3.1): each share has its own shard,
  numbered from `IDS‖shard` when the share is created and never reused, and the filesystem
  serves each live share's shard at start and an added share's when it is added.

### 2.1 Code sketch

The sketch is illustrative: its signatures come from the RFC sections it cites or from the code
on `feat/storage-v2`, and the epic documents decide the final names.

The node builds the filesystem over what it already built, and hands adapters only `vfs.Service`
(§2.3, RFC 23 §2.2). There is no node yet, so this part is planned; stage 2's tests build the same
graph from their own constructor (§8).

```go
// planned: node.New's single-node rows (D2: no Serve, no Gateway).
meta, _ := kvstore.Open(ctx, db)                       // D1: the new store, not metadata.Service
open, _ := openstate.New(openstate.Deps{Records: meta, Clock: clk, Rand: rand.Reader})
eng, _ := engine.New(engine.Deps{ /* … */ })           // stage 3; the in-memory Content until then (D3)
fsys, _ := vfs.New(vfs.Deps{                           // internal/vfs; piece 2
	Meta:    meta,
	Open:    open,  // keeps only its seven views
	Engine:  eng,   // as Content: only the methods plan §4 lists
	Events:  sink,  // nil: the null sink
	Metrics: reg,   // a prometheus.Registerer until RFC 25's Registry (D7)
})
var svc vfs.Service = fsys // the adapters' whole view of it (D2)
```

Start runs in build order and stops in reverse (§2.5). Open state starts first, with the
filesystem as its `Sink` and its admission lock as the `Order`:

```go
open.Start(ctx, fsys, fsys.Admission) // Table.Start refuses a nil Sink or Order (piece 2)
eng.Start(ctx, shares)
fsys.Start(ctx)                       // serves each live share's shard, then drops removed shares (piece 7)
// … adapters serve on svc …
fsys.Drain(ctx)                       // after the adapters have drained
fsys.Stop()                           // closes nothing it was handed (D8)
eng.Close(ctx)
open.Stop()
```

A write, in the order piece 8 builds it (§5.1). Every step but the engine call is the
filesystem's own:

```go
func (fs *Filesystem) Write(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, src []byte, st vfs.Stability) (vfs.WriteResult, error) {
	ctx, done, err := fs.enter(ctx) // ErrUnavailable unless serving; counted for Drain
	if err != nil {
		return vfs.WriteResult{}, err
	}
	defer done()
	// io: admission (piece 3, uncached), the file, ErrReadOnly for a narrowed caller,
	// authz for an anonymous or delegated ref, then open state's CheckIO (§5.0's order).
	a, f, unlock, release, err := fs.io(ctx, c, ref, vfs.OpWrite, off, int64(len(src)), true)
	if err != nil {
		return vfs.WriteResult{}, err
	}
	defer release()
	add, err := fs.charges(ctx, f, off, int64(len(src))) // what the write charges once committed
	res, err := fs.reserve(ctx, a, charged(f), entity.Usage{Bytes: add}) // piece 9
	// stage takes f's accept lock, reads Before, runs the engine call, reads After.
	wcc, err := fs.stage(ctx, c, a, ref.Handle, f, off, true, func() error {
		v, err = fs.engine.Write(ctx, f.Share, f.ID, off, src, WriteOpts{Done: res.Release})
		return err
	})
	unlock()
	fs.entryChanged(ctx, a, &ref, f, written(wcc)) // Watches.Changed, piece 10 (D7)
	if stable(a, ref, st) {
		cv, _, cerr := fs.engine.Commit(ctx, f.Share, f.ID, off, int64(len(src)))
		if cerr != nil {
			return vfs.WriteResult{}, cerr
		}
		if cv != v {
			return vfs.WriteResult{}, &vfs.Delay{Cause: vfs.DelayCommit} // the client resends
		}
	}
	return vfs.WriteResult{N: len(src), Verifier: v, WCC: wcc}, nil
}
```

A change of name asks open state before the store changes anything (piece 5, §5.4):

```go
func (fs *Filesystem) Unlink(ctx context.Context, c vfs.Call, dir vfs.Target, name []byte) (vfs.UnlinkResult, error) {
	a, release, err := fs.admitHandle(ctx, c, dir.H) // admission, uncached (piece 3)
	defer release()
	h, f := /* the entry, read under the locks lockorder.Take sorted (§5.0) */
	// delete through the parent: dir.H is the via of D8, with the sticky rule
	err = fs.authz.Decide(ctx, a.caller, op, h, dir.H, name, entity.Delete)
	err = fs.checks.CheckChange(ctx, a.who(), keyOf(f), dir.Open, openstate.ChangeRemove)
	// the store's Namespace change, then the content's release, which an open
	// defers to its last close (§5.4).
}
```

One caller, an adapter handler in stage 5: one `vfs.Service` call per row, in RFC 20 §4.3's shape
and bound as §4.7 binds `WRITE`; the RFC 20 plan's §4.1 sketches one.

## 3. Pieces, in build order

| # | Piece | RFC 17 | Needs |
|---|---|---|---|
| 1 | Contract | §3.0-§3.4, §4.3 | `develop`'s RFCs on `feat/storage-v2`, #3526's edits included (D8) |
| 2 | Filesystem skeleton | §2.3, §2.5, §5.0 | piece 1; the `Content` contract (plan §4); stage 1 piece 2 (`Table.Start`) |
| 3 | Shares, admission and principals | §3.1 `Shares`, `Principals`, §4.6, §4.9 | piece 2; the store's read views and export-policy minimums (plan §5 Q3); stage 1 piece 8 (`DropShare`) |
| 4 | Clients and callbacks | §3.1 `Clients`, §3.2 | piece 2; stage 1 pieces 2, 4, 5, 6, 7; open state's read of a grant's openers (`Grants.Openers`) |
| 5 | Names | §5.4, §5.10 | piece 3; stage 1 pieces 3 (`CheckChange`), 6 (`Renamed`) |
| 6 | Attributes | §5.5, §5.7 | piece 3; the store's read views (`Streams`); stage 1 pieces 3 (`CheckChange`, `Update`) |
| 7 | Open, close and release recovery | §2.5, §5.3 | pieces 3, 4, 5; stage 1 pieces 3, 6 (`ServeShard`), 7 (`GraceEnded`); the store's read view of shares being removed (plan §5 Q3) |
| 8 | Data | §5.1, §5.2, §5.8 | piece 7 |
| 9 | Quota | §5.6 | piece 8; the store's read views (plan §5 Q3) |
| 10 | Locks, grants, watches | §5.11, §3.2 | pieces 4, 7, 8; stage 1 pieces 4, 5, 8 |
| 11 | Copy and clone | §5.9 | piece 8; the engine's S3 (#3546), not all of stage 3 |
| 12 | Test doubles (open) | §8 | pieces 1 and 2; before RFC 20's epic 2 import test |
| 13 | Held wait behind a clone (open) | §5.9 | piece 11; stage 5 puts an adapter on `vfs.Service` that passes a hold (RFC 20 §4.6) |
| 14 | Benchmarks and stress (open), epic 14 | §8's benchmarks, §4.5 | pieces 8 and 10; the node's wiring in `internal/node/content`; RFC 21's plan's S7 for its mounted run |

"Done when" means every listed row passes and each of its cases is revert-checked. A row may be
split: its first piece lands the cases it can reach, and the piece that completes it is named
beside it, e.g. V31 (→8). V4, V11 and V41 are the cluster's; V19, V20 and V25 complete in
stage 3, against the real engine. Of the rows outside the V-list: RFC 14's L1 and L63 are piece
10's and L20 piece 8's, and L29's restart case piece 7's; §6's §4.6 and §5.3 rows are piece 7's, its two §3.2 rows piece 10's;
its §5.9 row (an `Incomplete` source) waits for RFC 12's snapshot view.

1. **Contract:** `pkg/vfs`'s value types and the aliases §3.0 lists from the metadata store and
   open state (`StateRef`, `Revocation`, `RevokeReason`, `ClientStatus`, `LockRange`,
   `LockWaiter` among them, and `ClientRecord` for RFC 14's `Client`); the error set with
   `Delay`, `StateError`, `CrossError`, `AccessError` and `QuotaError`, `vfs.Errors()` and
   `vfs.Mutates`; `Call`, which every method but `Principals`' `SignIn`, `ServerNames` and `Spell`, `NoticeCallbacks` and `Lease` takes (D8); the codecs of
   every client-held ID, at RFC 14 §2.11's settled widths (a 24-bit
   shard, 5 grace-instance bits, a 40-bit `OpenID`, §10.3); `Service` as its seven areas;
   `vfstest`'s `Null` and `suite.Run` (its `Faults` and `Callbacks` are piece 12's); §8's fuzz targets for
   every ID decoder.
   Done when: every codec matches bytes written out by hand from §3.4's layout and RFC 14 §2.11's
   widths (no RFC carries vectors yet, plan §5 Q4), and `vfs.Errors()` holds every sentinel and
   typed kind of §4.3.
2. **Filesystem skeleton:** `Deps` and `New`; `Deps.Events`, the null sink by default, which the
   filesystem calls directly as it builds each event: no queue, and no drop counter of its own, since
   the sink never blocks and alone counts its drops (`events_dropped_total`, RFC 25);
   the four states (built, serving, draining, stopped) and
   the `Start`, `Drain` and `Stop` transitions; the filesystem's RFC 14
   [`Sink`](../docs/internals/rfcs/rfc-14-open-state.md#11.1%20Package%2C%20dependencies%20and%20wiring), every
   method stubbed, which the node hands to `Table.Start` with the filesystem's admission lock, since
   `Table.Start` refuses a nil one; the `lockorder` sorter that takes open-state steps, then
   [fold admission](../docs/internals/rfcs/rfc-7-namespace-metadata.md#9.2%20Timestamps), then accept locks
   ([§5.0](../docs/internals/rfcs/rfc-17-vfs.md#5.0%20One%20lock%20order)), in one order; `Content` (D3, its
   suite and in-memory `Content` piece 12's); the architecture test (imports and call sites).
   Done when: V29 (→11), V32, V33 (→7), V34 (→10) pass.
3. **Shares, admission and principals:** `Root`, `SecInfo`, `ListShares`, `StatFS` and `Quota`;
   admission on every call, uncached, with `MinProof` and `MinProtection` read from the export
   policy, and a share's or client rule's read-only narrowing carried to `Authorize` in the caller
   with its cause, so a write it refuses is `ErrReadOnly` (RFC 19 §3.1 step 2) while the read is
   admitted; D4's resolver in `internal/vfs/admit`; `authz` as the one caller of `Authorize` and
   `Granted`, passing both the parent as `via`, and emitting the `AccessEvent`s the audit policy
   selects; §8's fuzz target for handles.
   - Admission counts each call against its share, and `JoinShare` waits the count out (§4.9).
     The node's side of a removal, `JoinShare` then `DropShare` for a share seen to leave the
     share list while serving, its shard, lands here; its run at start is piece 7's.
     Until a node exists, both run from a stand-in for the removal driver in `internal/vfs`,
     which admission starts when the share list's version moves, in the background and counted
     as a call, so a drain waits for it and no call waits on its own share's count:

     ```go
     // ponytail: joins and drops a share the store marked for removal, and
     // nothing after; RFC 16 §2.3.2's full removal driver, on the node,
     // replaces it.
     ```
   - The pseudo-filesystem is ported from `internal/adapter/nfs/v4/pseudofs`, already rebuilt
     from the share list, to `internal/vfs/pseudofs`, with §3.4's digest, and file IDs and change
     attributes derived from the path and the share list's version, not counters; today's copy
     stays under today's server.
   - `Snapshots` and the `Principals` area (`SignIn`,
     [`Spell`](../docs/internals/rfcs/rfc-17-vfs.md#3.1%20Operations), `Find`) are stubs, since nothing calls
     them before stage 5 and nothing is under them yet: `Snapshots` answers an empty list
     until RFC 12's store view exists, and the three `Principals` calls answer `ErrAccess` until
     RFC 18 lands, with `Deps.Auth` and `Deps.Names` (RFC 18's plan, #4058, S2).
   - Only step 4's caller may be cached, keyed as RFC 18 §7.1 lists: steps 1 to 3 run on every
     call (RFC 17 §4.9 still reads steps 1–4 until #4567 lands). Stage 2 caches nothing, so it has
     no cache key to get wrong:

     ```go
     // ponytail: step 4's caller is resolved on every call, uncached; cache it
     // with the key RFC 18 §7.1 lists once a profile shows resolution in
     // admission's cost.
     ```

     §8's cache-key unit case, its cached-against-uncached benchmark, and V9's and V12's cached
     cases wait with the cache.
   Done when: V9 (→7), V12 (→10), V13, V14, V39, V40 (→5) pass, and unit cases that fail an
   admission still reading `Flavors` or answering every narrowing `ErrAccess`: share X, Kerberos
   only, refuses an NTLM `Root` while share Y, with the same `Flavors` and NTLM allowed, admits
   it; a write is `ErrReadOnly` for a caller narrowed by `ReadOnly` or by a client rule, and
   `ErrAccess` for one whose grant is `read`.
4. **Clients and callbacks:** the `Clients` area over open state's `Clients` view; `Connect`,
   from an authenticated session only for SMB, never a null or guest one (one
   re-authenticated as a user connects then), one of an all-zero
   `ClientGuid` naming a client of its own (RFC 22 §4.4), registering the client's callback
   path, the latest winning; and the `Sink`'s delivery of every callback by
   that path but an SMB lease or oplock break, which goes by the grant's opens: to a session
   holding one, else to a session of the client signed in as one of their openers, else nowhere
   (§3.2 and RFC 14 §2.1 at #3547). Open state gains the read of a grant's opens this needs,
   with its RFC 14 §11.3 line (D7), and `AckRecall` on a lease or oplock is `NotYours` from any
   principal but an opener's. `Notify` stays a stub until piece 10 builds `Watch`, and the
   `Sink`'s `Closed` and `GraceEnded` until piece 7 builds
   release.
   Done when: V36 (→8) passes.
5. **Names:** `Lookup`, `ReadDir`, `Create`, `Link`, `Unlink`, `Rmdir` and `Rename` over the
   store's `Namespace`, with open state's `CheckChange` before each change; §8's fuzz targets
   for cursors and names.
   Done when: V3 (→8), V28 (→7), V31 (→8), V40 pass.
6. **Attributes:** `GetAttr`, `SetAttr` with size changes, ACLs, xattrs, streams and `Access`,
   each returning the `WCC` its reply needs.
   Done when: V22 (→8), V31 (→8) pass.
7. **Open, close and release recovery:** `Start`'s step 1, `Recovery.ServeShard` for each live
   share's own shard, and for an added share's when it is added (RFC 14 §11.3, D8); the store
   drawing a share's shard number at its creation (RFC 16 §2.3.1); opens, with `DELETE` and `MAXIMUM_ALLOWED` granted through `via` (§4.6), and a
   `MAXIMUM_ALLOWED` open on a read-only share granted with every right outside RFC 19's read row
   stripped, a `DELETE` its parent grants through `via` included (RFC 22 §16.5); deny modes,
   delete on close and the five moments of release; the pending releases a shard holds run when
   its grace ends (`Sink.GraceEnded`) and on each rescan after; `vfs_deferred_unlink_refusals_total`.
   - The `Call.Client` check, with a case per rule: client B signed in as A's user closing A's
     open is `NotYours` over SMB and NFSv4.1 (V8). I/O through A's grant by B is V24's (→10),
     and over NFSv4.0, where the opener is the whole check (RFC 14 §2.2), A's open stateid quoted
     under another principal is V18's (→8), as RFC 21 §5.2's v4.0 row runs it. A `Delegated`
     reference on a call with no session is `NotYours` (§3.1), a case beside V24 (→10). A stateid
     of a client not confirmed under NFSv4.0 is the NFS adapter's to refuse, before any call
     reaches the filesystem (RFC 21 §5.2 rule 5).
   - The background waiter on a pending release's retry channel (RFC 17 §5.3; the engine
     plan's C11 and §6 point 15): it selects on the channel and on the filesystem's stop, and
     at `Stop` ends with no `done(...)`, the release left to the next start's recovery. V33
     gains a case: a release stalled across `Stop` leaves no goroutine of the service.
   - The stand-in's run at start (piece 3), after step 1 has served the share's shard, since a
     `ServeShard` after a `DropShare` installs the share's persistent opens again; done when a
     share marked before a restart has no opens, and its holders are told `RevokedShare`, once
     `Start` returns.
   Done when: V8 (→10), V9, V17, V21, V28, V33, V35 (→10), V38, and RFC 14's L29 pass: open then close, and delete
   on close, run in the unit tier, and each open meeting a deny mode held only in a handle cache
   gets `ErrDelay`, the lease is broken, and the retry succeeds (V21); `ErrShareViolation` comes
   only after handle caching is broken (§4.3); on a share narrowed to read-only, a
   `MAXIMUM_ALLOWED` open of an existing file whose parent grants delete-child is granted no right
   outside the read row, and one asking for `DELETE` by name is `ErrReadOnly`.
8. **Data:** `Write`, `Read`, `Commit`, `Deallocate` and `Seek` in §5.1's steps, and the write
   verifier. `WriteOpts.Done` is a no-op until piece 9:

   ```go
   // ponytail: Done releases nothing, as no quota is reserved yet; once writes
   // reserve quota, Done releases the reservation here.
   ```
   Done when: V3 (→9), V7 (→10), V16, V18, V19 (→stage 3), V20 (→9), V22 (→11), V25 (→stage 3),
   V31 (→11) pass; here V20 and V25 test only that `DelayCapacity` passes through, not mapped to
   `ErrNoSpace`.
9. **Quota:** reservations and their release through `WriteOpts.Done`, a create charged to the
   new file's owner; `QuotaEvent`s where the quota is enforced.
   Done when: V3, V10, V20 (→stage 3), V37 pass.
10. **Locks, grants, watches:** byte-range locks with waiters, `AckRecall`, `Watch`/`Unwatch`, and
    `Watches.Changed` after each change committed in a directory, from `Names`, `Attributes` and
    `Data` (D7).
    Done when: V6, V7, V8, V12, V23, V24, V34, V35 pass.
11. **Copy and clone:** synchronous, through the engine's `Copy` and `Clone`, after the engine's
    S3 (#3546), not all of stage 3: against the in-memory `Content`, `Copy` is a memcpy whose
    tests can only pass. Stage 2's clone path calls `Clone` and takes no open: the engine takes the clone-kind
    open through `Deps.Holds`, a `CloneHold` the root adapts from open state (#3546 §6 point 13).
    Done when: V22 and V26 pass, and V29 and V31 pass but for their clone and copy cases. V30 and
    V29's clone case (the held wait behind a running clone) are piece 13's; V31's copy and clone
    case (the WCC read in two holds) is a §6.1 ledger row.
12. **Test doubles (open, a stage-2 follow-up):** pieces 1 and 2 merged with `vfstest.Record`,
    `vfstest.RecordingCallbacks` and `internal/vfs/content_test.go`'s `fakeContent`, whose
    `truncErr` is a canned answer [RFC 29 §4.11](../docs/internals/rfcs/rfc-29-test-harness.md#4.11%20Test%20doubles)
    does not allow. This piece builds what §8 names instead: `internal/vfs/contenttest`, the
    `Content` suite written first and the in-memory `Content` that passes it (D3); `vfstest.Faults`,
    every `Service` method wrapped explicitly, with a fault that holds a call until the test
    releases it (an event, never a timed wait); `vfstest.Callbacks` in place of
    `RecordingCallbacks`; and `memory.New`, the filesystem over the in-memory store, open
    state and that `Content`, with its recording wrapper of mutating calls. It then moves the
    seven `internal/vfs` test files off the old helpers and deletes `Record`, `RecordingCallbacks`
    and `fakeContent`. Owner: this plan; it lands before RFC 20's T2.3, whose import test needs
    `Memory`. Estimate: 8 man-days (the `Content` suite and in-memory `Content` 2.5, `Faults` 1.5,
    `Memory` and its wrapper 1.5, `Callbacks` 0.5, the test migration and deletions 2).
    Done when: the `Content` suite passes over the in-memory `Content`, `suite.Run` passes over
    `Memory`, no Go file names `Record`, `RecordingCallbacks` or `fakeContent`, and a `Faults`
    test holds a call until it releases it, the call returning only after the release, with no
    timed wait.
13. **Held wait behind a clone (open, a follow-up):** §5.9's held wait behind a running clone,
    through `WithHold`: a call behind a clone waits up to its hold and completes when the clone
    ends, instead of answering `DelayClone` at once. Until it lands, every such call answers
    `DelayClone` at once, as `WithHold(0)` does. Owner: this plan; it starts when stage 5 puts an
    adapter on `vfs.Service` that passes a hold (RFC 20 §4.6).
    Done when: V29's clone case and V30 pass.
14. **Benchmarks and stress (open, epic 14):** §8's benchmarks in §8's tiers, and the stress
    scenarios #5483 asks for, written once against a driver an NFS mount runs later, over the
    service composed as the node composes it on a real device. Broken down as epic 14 in
    [`rfc-17-vfs-epic14.md`](rfc-17-vfs-epic14.md), the document #5483 is answered by; this
    plan's first unit numbered as an epic, after piece 13. Owner: this plan. Estimate: 29
    man-days over 11 subtasks, the epic document's figure. Done when: the epic document's goal
    holds.

## 4. The engine contract

`Content` is the one interface between stage 2 and stage 3, and the one thing both teams build
against before either is done. From §3.5 and RFC 8 §12.1:

| Method | The filesystem calls it for |
|---|---|
| `Draw` | a version for any change, under the file's accept lock |
| `Write`, `Overlay`, `Commit` | the write path (§5.1) and stable commits (§5.8) |
| `Read`, `Allocation` | reads, SEEK and READ_PLUS (§5.2) |
| `LossSeq` | the loss sequence an open records, which a flush through it compares (§5.3) |
| `Truncate`, `Deallocate` | size changes and hole punching (§5.5) |
| `Delete` | an orphaned file's content, at its last close or unlink (§5.3); kept apart from the journal's own `Release`, which evicts |
| `Copy`, `Clone` | server-side copy and clone (§5.9) |

The signatures are RFC 8 §12.1's: `Write(ctx, f, off, p []byte, o WriteOpts{Suspend, Done})
(Verifier, error)`, where `Done` releases the quota reservation, and `Commit(ctx, f, off, n)
(Verifier, lossSeq uint64, error)`, whose loss sequence `Opens.Flushed` reads.

Stage 2 writes the in-memory `Content`, since neither today's `engine.Store` nor
`journaltest/model` can stand in for it, and writes its conformance suite first: verified bytes
back, a version above the last drawn, nothing returned before its stage. Until stage 3 the suite
holds only the in-memory `Content`; the engine runs it as it lands. The in-memory `Content` then
stands in for the engine in the unit tiers and in `memory.New`, and the engine passing the
same suite is what keeps the two together.

Not the filesystem's to call: `Apply`, `Start`, `Close`, the storage-binding calls `Bind`, `Unbind`
and `Drop`, and the controls `PrepareCut`, `CommitCut`, `PreWarm`, `WaitOffloaded` and `Stats`,
which are the node's, a removal's or a cut's.

## 5. Open questions

1. **The engine contract (plan §4):** is `Content` frozen against E11 of #3152 before piece 2?
2. ~~**D4:** when does RFC 18's resolver land to replace the minimal one?~~ Settled on #3526:
   the minimal one stays in `internal/vfs/admit`, uncached, until RFC 18 lands; RFC 18's plan
   (#4058) replaces it in its epic 3.
3. **Gaps below the filesystem** (§10.4): the store calls the filesystem needs that `feat/storage-v2`
   lacks. All are store work, and so ours. Quota records already have a read view,
   `Capacity.Quota` (`pkg/metadata/kvstore/quota.go`), and #3532 landed `ShareIndex`,
   `Principals.User`, `via` on `Files.Granted` and `Files.Authorize`, the read-only cause and
   the export-policy minimums, with the `kvstoretest` cases this table asked for.

   | Needed by | Missing on `feat/storage-v2` |
   |---|---|
   | D4's resolver (admission's step 4) | `Grant` returns `(ShareAccess, error)`, not RFC 16's `(ShareAccess, bool, error)` |
   | piece 6 streams | `Files.Streams` (RFC 7) |
   | a migration of `develop`'s shares into this store, if one is ever built (§6's ledger) | the upgrade mapping, with a case per mapping: `require_kerberos` to `MinProof` Ticket, else `allow_auth_sys` to None, else Secret; `min_kerberos_level` krb5i and krb5p to Integrity and Privacy, and to none on a share whose mapped `MinProof` admits AUTH_SYS (None or Claimed), so a `require_kerberos` krb5p share stored with `allow_auth_sys`, as `develop` stores it by default, keeps Privacy; SMB's guest flag set where the adapter-wide guest setting is on and the share has `allow_auth_sys`; SMB's encrypt flag set by `encrypt_data` or a mapped Privacy; both minimums binding SMB on the share as today (RFC 16 §2.3) |
   | piece 3 `StatFS` | `Capacity.Info`; `Usage` has a different signature |
   | piece 7 `Start`, V17 and V35's restarts | a shard number per share, drawn from `IDS‖shard` at the share's creation (RFC 16 §2.3.1, #3551); the per-shard incarnation and grace instance are in (`Store.RaiseIncarnations` and `Shard`, #3463), and only the start's call to them is piece 7's (RFC 14 §4.4, §11.2) |
   | piece 7, a removal resumed at start | a read view listing the shares being removed: `Shares` lists by name, and the mark deletes the name row |

4. **Piece 1's open questions** (posted on #3264): RFC 21's stateid type tags; the byte order
   inside `other` and `FileId`'s bit layout; when a `FileId` is stale; `ErrLocked`'s holder; one
   hex vector per ID in RFC 21; whether `vfs.ErrLost` aliases `openstate.ErrLost`; and §4.3
   answers for `ErrStopped`, `ErrLost` and `DelayFrozen`. Until §4.3 answers `ErrStopped`, the
   filesystem's mapping of open state's errors is not total (#3414 maps `ErrCreateInUse` as
   `StateError` `CreateInUse`).

## 6. What sets the pace, and what is deferred

What blocks what is the Needs column of plan §3.

### 6.1 Deferral ledger

What this plan knowingly does not build. Each row indexes the section that defers it.

| Deferred | Why | Owner | Trigger |
| --- | --- | --- | --- |
| `Gateway`, `Serve`, `Router`, `Transport`, `Peers` and the multi-node tier; V4, V11 and V41; §8's cluster benchmarks, the gateway's overhead, local and over the network transport, and quota reservation under `k` primaries (D2, plan §3, epic 14) | single node only; §9 puts them in their own cluster slice | the cluster stage | the cluster stage |
| Moving the adapters onto `vfs.Service`, and RFC 20's shared pipeline (D2) | stage 5's | RFC 20, 21 and 22 plans | stage 5 |
| pNFS layouts (§10.2) and compound batching (§10.1) (D2) | left out with the cluster | unowned | layouts: a pNFS RFC lands; batching: §8's benchmark through the gateway shows compound round trips limiting a cluster (RFC 17 §10) |
| RFC 18's resolver behind `Deps.Identity`, with its cache and directories; `Deps.Auth`, `Deps.Names`; `SignIn`, `Spell` and `Find`, stubs answering `ErrAccess` (D4's `ponytail:`, piece 3) | one resolver until RFC 18 lands | RFC 18 plan (#4058) | RFC 18 lands |
| `Deps.Metrics` as RFC 25's `metrics.Registry`, not a `prometheus.Registerer` (D7's `ponytail:`) | the registry does not exist | RFC 25 | the registry is built |
| Caching step 4's caller, keyed as RFC 18 §7.1 lists; §8's cache-key case and cached-against-uncached comparison; V9's and V12's cached cases (piece 3's `ponytail:`) | uncached, so no cache key to get wrong | unowned | §8's uncached admission benchmark (`BenchmarkAdmissionCallers`, which epic 14 runs nightly) shows step 4 costing more than a cache lookup would |
| §8's comparison after every merge of the benchmarks with their stored baseline by `benchstat` (epic 14) | RFC 29 §4.10's after-merge step does not exist in the harness; epic 14 commits the baseline it would read | RFC 29 harness | RFC 29 §4.10's after-merge step is built |
| §8's long model runs: the model of lock, write, open and unlink for 10⁴ interleavings nightly, and the manual long runs (epic 14) | no such model exists yet (V7's, piece 10), and no registered suite runs a long model run of this service | unowned | the model exists |
| Exporting the composition's factory that §8's benchmarks run over, so a protocol benchmark drives the service through the same code and subtracts its figure (epic 14, its R1) | the factory is a test file of `internal/vfs/integration`, which no adapter package can import, and no protocol benchmark subtracts a service figure yet | RFC 21 plan, its epic 16 (the pipeline and end-to-end benchmarks) | a protocol benchmark subtracts the service's figure |
| RFC 16 §2.3.2's full removal driver, replacing piece 3's stand-in (piece 3's `ponytail:`) | no node exists | RFC 23's plan (#4050), its epic 3 | that epic drives a removal |
| `Snapshots` beyond an empty list; §6's §5.9 row for an `Incomplete` source (piece 3, plan §3) | RFC 12's store view does not exist | RFC 12 | its snapshot view exists |
| The integration tier against the real engine; V19, V20 and V25 completed (D6, plan §3) | needs the engine | RFC 8 plan | stage 3 |
| §8's nightly fuzz targets beyond their seeds (D6) | no registered suite runs `go test -fuzz` | RFC 29 harness | a suite runs `-fuzz` |
| The upgrade mapping of `develop`'s shares into this store (plan §5 Q3) | storage v2 serves new installations only, so no stage carries `develop`'s shares over; the mapping is part of the migration the RFC 1 plan's ledger holds as unowned (its §6.1, "A migration tool from v1") | unowned (its own RFC, none yet) | demand for one |
| V31's one hold for `Copy` and `Clone` (piece 11) | their `WCC.Before` is read under the destination's accept lock in the engine's admitted hook and their `After` once the engine answers, in two holds, as V31 now allows them (RFC 17 §5.9 step 4), since no adapter answers their pre-operation attributes | unowned | an adapter answers a copy's or clone's pre-operation attributes |
| `internal/vfs` reading a file's record to act on it against the share grant alone, asking read attributes only for the attributes it returns (piece 3's `authz`), and with it: a stored ACL deciding read attributes (RFC 19 §3.1, step 6), and the mode deciding it in place of read attributes granted to a caller with no mode bit on a file with no stored ACL (RFC 19 §4.1), where `pkg/metadata/kvstore`'s `allows` grants it ahead of the walk and the mode by a recorded `decision:`, beyond the ACL `entity.ACLFromMode` shows; an owner's `chmod` and `chgrp` asking write the ACL (RFC 19 §3.1), where `mayChange` asks write attributes; read attributes granted through the parent's list (step 7); and the owner's write attributes implicit only on a file with no stored ACL (step 5) | `internal/vfs` reads a file's record as the caller, asking read attributes, to act on it (an open, I/O through an open, a lock, a create), so a stored ACL deciding read attributes, or a mode granting it only through a bit, would refuse those; step 7 matters only once the walk decides read attributes, and the owner's write attributes can be withdrawn only once `mayChange` asks write the ACL for the owner's `chmod` and `chgrp` | RFC 19 | stage 5 |
| `vfs.Grace{Until}`, the typed `ErrGrace` carrying the shard's grace end, which an `ErrorRow.Hold` reads to bound a hold (§4.3), which RFC 20's plan's deferral ledger gives this plan, no piece of this plan building it | the type is named in this RFC and waits in `pkg/vfs`, returned by `*vfs.Filesystem` | this plan, no piece of it yet | RFC 22's first row that bounds a hold by a grace's end; RFC 20's E5's T5.5b hands the error to `ErrorRow.Hold` and reads no field of it |

RFC 20's plan's deferral ledger holds one more row that names this plan: the test of `vfs.WithHold` at its reader, piece 13's. The `memory.New` and `vfstest.Faults` row left that ledger when piece 12 merged (#4239), and the `vfs.Shares.MoveTarget` row when E4 built it (#4752).

The row for §8's benchmarks (per operation, service overhead, contention, uncached admission, recall latency) left this ledger when epic 14 took them, with #5483's stress scenarios: [`rfc-17-vfs-epic14.md`](rfc-17-vfs-epic14.md). The rows whose Deferred cell names epic 14 are what it leaves: §8's cluster benchmarks, the comparison after every merge, the long model runs, and exporting the composition's factory.
