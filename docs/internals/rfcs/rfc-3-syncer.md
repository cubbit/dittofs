---
rfc: 3
title: "RFC 3 — the syncer"
component: syncer
status: draft
depends_on:
  - "[[rfc-0-data-lifecycle]]"
  - "[[rfc-1-journal]]"
  - "[[rfc-2-carver]]"
  - "[[rfc-4-remote-tier]]"
  - "[[rfc-5-transforms]]"
aliases:
  - RFC 3
tags:
  - rfc
---
# RFC 3 — the syncer

**Status:** draft.
**Audience:** anyone changing the component that moves chunks between the journal
and the remote tier. Conventions and test tiers are in [the RFC index](rfc-index.md).

---

## Start here

*Explanatory. The rules are in [§1](#1.%20Purpose) onward; where this section and a rule differ, the rule wins.*

### In plain words

The syncer is the delivery crew between N1's journal and the bucket. It
carries whole blocks out and chunks back in. It never chooses what to carry or
when: the engine hands it jobs, and it reports how each one ended. It has two
fixed crews, 128 workers for uploads and 128 for fetches by default. Those
headcounts are the only limit on work in flight, so they also cap memory. A
waiting reader always goes first, ahead of offload and far ahead of a guess
such as pre-warm. Think of a courier with a fixed fleet: more parcels make a
longer queue, never more vans. Unlike a courier, it keeps no ledger of what it
delivered; block metadata does.

```text
 N1 journal ──offered block──► uploader, 128 workers ──put──► dfs-data
 engine ◄──verified chunks──── fetcher, 128 workers  ◄──get── dfs-data
```

Clients write to DittoFS over NFS (Network File System) or SMB (Server Message
Block). Writes land first in a local **journal** ([RFC 1](rfc-1-journal.md)); in the background
the bytes are cut into **chunks** and packed into **blocks** ([RFC 2](rfc-2-carver.md)) and
uploaded to a remote object store (an S3 bucket). Evicted data is fetched back
when read. [RFC 0](rfc-0-data-lifecycle.md) tells the whole story.

The syncer does the moving. Blocks go out whole, one upload (a *put*) each;
chunks come back as reads need them, each checked against its hash. It decides
nothing about what to move or when: it runs the transfers it is handed, under a
fixed bound on memory and concurrency, serves waiting readers first, and reports
how each transfer ended.

### The problem, in one example

The installation runs on one node, N1; both shares, `profiles` and `builds`,
store their blocks in the S3 bucket `dfs-data`. The fetch side has 128 workers,
and a 4 MiB block takes about 200 ms to fetch.

1. **08:55.** An operator pre-warms `builds/` so the morning compile reads
   locally: 50 GB, about 12,800 blocks. The engine, which decides what to
   transfer, turns that into 12,800 whole-block prefetches. Nobody is waiting
   for them.
2. **09:00.** alice signs in on alice-pc. Windows reads the header of
   `profiles/alice/ODFC_alice.vhdx`, which was evicted overnight. The engine
   asks the syncer to fetch the one 256 KiB chunk it needs.

With one first-come queue, alice's fetch waits behind every prefetch:
12,800 ÷ 128 = 100 rounds of 200 ms, about 20 seconds of a frozen sign-in.

The syncer serves work by class instead: a waiting reader (**demand**) first,
then offload and relocation (**background**), then guesses such as pre-warm
(**speculation**), whichever share asked. alice's fetch takes the next worker
that frees, about 200 ms away. It asks only for her chunk, as one ranged get,
not the whole block; checks it against its hash; and hands it to the engine,
which answers Windows and may store it back in the journal (a *fill*). Were the
queues full of prefetches, her fetch would push out the youngest one rather than
be refused.

Uploads have their own 128 workers, so offloading `profiles` and `builds` goes on
meanwhile. Had `dfs-data` started refusing writes — a quota reached — the store
would turn unhealthy for puts only: uploads refused at once, reads untouched, and
new writes still landing in the journal until it fills.

```text
   engine, profiles share           engine, builds share
   alice's cold read: fetch         pre-warm: 12,800 prefetches
   (demand, one chunk)              (speculation, whole blocks)
            │                                │
            ▼                                ▼
 ┌─────────────────── syncer, one per process ───────────────────┐
 │ fetcher   a queue per share and class; demand first, then     │
 │           background (relocation), then speculation;          │
 │           128 workers, each holding one chunk, not a block    │
 │ uploader  128 workers; one put per block (offload, relocation)│
 │ health    probed per store, for puts and gets separately      │
 └───────────────────────────────────────────────────────────────┘
            │ ranged get, verified chunk by chunk   │ put, whole block
            ▼                                       ▼
                    remote tier: S3 bucket dfs-data
```

### The words you need

- **uploader**, **fetcher** — the two halves: one puts whole blocks, the other
  gets chunks, or whole blocks, back ([§1.2](#1.2%20Two%20halves%2C%20one%20component)).
- **flow** — a handle bound to one store and one queue in the scheduler; the
  engine opens one per share, and GC (garbage collection) one to relocate blocks
  ([§1.3](#1.3%20Interface)).
- **worker pool** — per half, the only limit on transfers in flight, and so the
  memory bound; 128 by default ([§2.1](#2.1%20A%20worker%20pool%20is%20the%20only%20concurrency%20control), [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)).
- **demand**, **background**, **speculation** — the three classes, served in that
  order, fairly by worker-time among flows within a class ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)).
- **put attempt** — one upload of one block under a name minted for it; every
  retry reuses that name and those bytes ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)).
- **health** — kept per store and per direction, put or get, from probes and
  recent failures, with the cause that turned it; an unhealthy direction refuses
  calls at once. A store whose put probe would write what it must not is judged
  by its transfers alone ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)).
- **fill** — the engine placing fetched chunks into the journal
  ([RFC 0 §6.2](rfc-0-data-lifecycle.md#6.2%20Fill)); the syncer only hands them over.

### What this RFC promises

- An upload reports success only on the store's acknowledgement that it stored the block. A lost
  response is a failure, and a retry within the same attempt puts the same name
  with the same bytes.
- No byte of a fetched chunk reaches a caller before the chunk is checked
  against its hash.
- Every transfer ends, in success or a reported failure, in bounded time:
  a store moving less than 64 KiB/s over 30 s, a transfer far slower than its
  peers on the same store, or no first byte in 10 s, fails it.
- Memory is bounded by the two pool sizes. When a pool is full, callers wait or
  are refused; nothing queues without bound.
- A waiting reader goes before offload and relocation, which go before
  speculation; many readers of one cold chunk share one fetch; a store that
  refuses writes still serves reads, and says whether it refuses for a quota,
  for access or because it cannot be reached.
- A copying backup carries a block byte for byte, at its exact size, without
  the keys to open it, and learns the version the backup location stored.

### Scenarios

**A block of alice's disk goes out while she keeps writing to it.**

1. The engine assembles block `K7` from alice's chunks and calls `Upload` on
   the `profiles` flow ([§3.1](#3.1%20It%20is%20triggered%2C%20not%20scheduled)).
2. While `K7` waits for a worker, it holds a plan of hashes and offsets, not a
   copy of its bytes ([§3.2](#3.2%20It%20holds%20a%20reference%2C%20not%20a%20copy)).
3. alice overwrites one of those extents meanwhile. The plan still reads the
   bytes as offered, which the journal keeps until the upload returns
   ([§3.3](#3.3%20The%20journal%20keeps%20referenced%20bytes%20stable)).
4. A worker streams `K7` as one put of the whole block, re-hashing each chunk
   as it reads ([§3.4](#3.4%20One%20put%20per%20block), [§3.5](#3.5%20The%20bytes%20are%20stable%20for%20the%20duration)).
5. The bucket acknowledges the put, and only then is `K7` reported stored
   ([§2.6](#2.6%20A%20stored%20block%20is%20observed%2C%20never%20inferred)). Block metadata records it, not the syncer
   ([§2.7](#2.7%20It%20reports%3B%20it%20does%20not%20persist)).

Outcome: `K7` holds the bytes that were offered; alice's newer write goes out in
a later block.

**The bucket asks N1 to slow down during the evening offload.**

1. Say 96 puts are in flight to `dfs-data`. Several come back throttled,
   meaning "send me less" ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)).
2. Each throttled flow waits out its backoff, a random pause of at most 5 s, and
   the store's throttle limit halves, to 48 workers, and halves again on further
   throttling ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)).
3. A throttled attempt spends no retry token and does not count toward the
   four-attempt bound; a transfer gets up to eight of them
   ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)).
4. Each put that then finishes without throttling raises the limit by one, back
   up to the cap ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)).
5. The store stays healthy throughout: throttling is backpressure, not a
   fault ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)).

Outcome: N1 sends fewer puts at once instead of the same number later. An
upload fails for throttling only on its eighth throttled attempt.

**The connection drops after a put was sent.**

1. A put of block `K9` reaches the bucket, then the reply is lost. The block
   may or may not be stored ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)).
2. The syncer counts that as not stored, a failure
   ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)).
3. Its retry puts the same name with the same bytes, so either way the bucket
   ends with one object ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)).
4. If every attempt fails, `Upload` reports failure. The engine offers the
   content again later under a new name
   ([RFC 8 §6.6](rfc-8-engine.md#6.6%20A%20block's%20name%20is%20minted%2C%20and%20its%20intent%20recorded%2C%20before%20the%20put)).
5. Any object the lost put left behind is an orphan, which GC finds through the
   put intent recorded before the put ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)).

Outcome: nothing is reported stored without an acknowledgement, and an unknown
outcome costs at most one orphan.

**Twenty users read the same cold chunk of an installer in `builds/` at once.**

1. The first read starts a fetch of the chunk; the other nineteen join it
   ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)).
2. A joiner takes no worker of its own; the fetch keeps its starter's
   ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)).
3. One user giving up does not cancel the fetch for the others
   ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)).
4. A user whose client takes no chunk for 5 s is detached. It fetches again, or
   reads what a fill left ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch), [§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)).

Outcome: one get and one worker serve twenty readers.

**`dfs-data` goes dark for two minutes.**

1. The get probe, sent every 5 s, fails twice in a row, the second at once. The
   get direction turns unhealthy ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work), [§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)).
2. A read that needs the bucket now fails at once, without taking a worker
   ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)).
3. With puts also unhealthy, new writes still land in the journal until it
   fills ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)).
4. The log shows one error line per direction; refused calls are counted, not
   logged ([What an unhealthy store logs](#What%20an%20unhealthy%20store%20logs)).
5. Probes never stop. Two passing in a row make the direction healthy again
   ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)).

Outcome: the outage is seen within [§8.5](#8.5%20Performance%20targets)'s
bounds, about one probe interval, its end likewise, and writers lose nothing
while the journal has room.

### How the rest is organised

- [§1](#1.%20Purpose): purpose, the two halves and the interface; [§1.4](#1.4%20It%20is%20testable%20on%20its%20own): how it is tested alone.
- [§2](#2.%20What%20both%20halves%20obey): rules both halves obey. [§2.1](#2.1%20A%20worker%20pool%20is%20the%20only%20concurrency%20control)–[§2.3](#2.3%20Backpressure%20propagates%3B%20it%20does%20not%20buffer) the pool and memory bound;
  [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)–[§2.6](#2.6%20A%20stored%20block%20is%20observed%2C%20never%20inferred) termination, retries and unknown outcomes; [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) health; [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) fair
  scheduling; [§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed) the two settings. [§2.11](#2.11%20Pool%20sizes%20are%20measured%20once%2C%20by%20a%20tool)–[§2.12](#2.12%20What%20the%20syncer%20makes%20observable) (the sizing tool, metrics)
  can wait.
- [§3](#3.%20The%20uploader): the uploader; [§4](#4.%20The%20fetcher): the fetcher.
- [§5](#5.%20What%20belongs%20elsewhere): what belongs to other components; [§6](#6.%20Invariants): invariants S1–S28.
- [§7](#7.%20Conformance)–[§8](#8.%20Test%20plan%20and%20performance%20targets): checks, benchmarks and targets; [§9](#9.%20Open%20questions): settled questions; [§10](#10.%20Deviations): where the
  current code differs.

## In short

- The syncer moves chunks between the journal and the remote tier: out as whole
  blocks, back as the chunks a read needs. It does nothing else.
- It has two halves. The **uploader** puts assembled blocks out, one put each
  (the offload pipeline assembles a block from packed chunks,
  [RFC 2 §5](rfc-2-carver.md#5.%20The%20block%20assembler), [RFC 8 §6.3](rfc-8-engine.md#6.3%20The%20offload%20pipeline)). The
  **fetcher** gets remote-only chunks back, as ranges of their block or as the
  whole block.
- Each half is a worker pool of configurable size. That pool is the only
  concurrency control, and its size is the memory bound.
- Work is served by class — a waiting reader first, then offload and
  relocation, then speculation — and fairly across stores and flows within a
  class. A store's health is kept per direction, so failing writes never refuse
  reads.
- The uploader holds a *reference* into the journal, not a copy. The journal keeps
  those bytes stable until the upload reports.
- The fetcher hands verified chunks to its caller, the engine, which answers the
  waiting read and may store them in the journal (a *fill*).
- Its callers are the engine, one flow per share, and GC, which relocates
  through a flow of its own.
- It names nothing, decides nothing, stores nothing, and deletes nothing of its
  own accord: a delete passes through it only inside a caller's `Small` call.

---

## 1. Purpose

> **Move chunks between the journal and the remote tier, in both directions,
> under a bound: out as whole blocks, back as the chunks that are needed.**

The two directions are deliberately asymmetric. A block is
the unit of **storage**: one name, written by one put, so it goes out
whole. A chunk is the unit of **verification**: each carries its own hash, so any
chunk can be read and checked on its own. A fetch therefore asks for the chunks it
needs — a range of the block — or for the whole block when most of it is wanted
([RFC 8 §7.8](rfc-8-engine.md#7.8%20A%20cold%20read%20asks%20for%20chunks%2C%20or%20for%20the%20block)).

Every transition to **Resident** in this system originates in an outcome this
component reports ([RFC 0 §4.3](rfc-0-data-lifecycle.md#4.3%20Reporting)). Every transition back from **Remote** to holding
local bytes originates in a fetch it performed.

### 1.1 Non-goals

The syncer **MUST NOT**:

- decide *what* to transfer, or *when*, or *why* — that is offload, eviction and
  read-ahead policy ([RFC 0 §5.2](rfc-0-data-lifecycle.md#5.2%20Offload), [§8.1](rfc-0-data-lifecycle.md#8.1%20Evict), [RFC 8](rfc-8-engine.md));
- decide what to delete, or delete of its own accord — that is sweep. GC's
  sweep of a namespace's store calls the remote tier directly
  ([RFC 0 §8.3](rfc-0-data-lifecycle.md#8.3%20Sweep), [RFC 9](rfc-9-gc.md)); a backup folder's sweep sends each batch
  request of its deletes as one `Small` call ([§1.3](#1.3%20Interface)), which the syncer
  schedules and retries without knowing it deletes;
- derive a block's name ([RFC 2 §4.2](rfc-2-carver.md#4.2%20A%20block));
- know how a block is encoded, transformed or verified ([RFC 4 §3](rfc-4-remote-tier.md#3.%20The%20block%20format), [§3.3](rfc-4-remote-tier.md#3.3%20Transforms), [§3.4](rfc-4-remote-tier.md#3.4%20Every%20read%20is%20verified%20by%20the%20codec));
- persist anything;
- know what a file, an [extent](rfc-0-data-lifecycle.md#2.1%20Entities) or a [segment](rfc-0-data-lifecycle.md#2.1%20Entities) is, or which files a block's
  [chunks](rfc-0-data-lifecycle.md#2.1%20Entities) came from. To the syncer a chunk is a hash and its bytes, the unit it
  verifies and streams; where chunk boundaries fall, what refers to a chunk, and
  how chunks were grouped into a block are not its concern.

### 1.2 Two halves, one component

| | uploader | fetcher |
| --- | --- | --- |
| Triggered by | a block assembled for offload or relocation | a read of bytes held only remotely |
| Moves | one whole block per transfer | the chunks asked for, as a range of one block, or the whole block |
| Reads from | the journal, by reference | the remote tier |
| Writes to | the remote tier | its caller, which answers the read and may fill the journal |
| Limited by | its own worker pool | its own worker pool |
| Work is | known in advance, and unique | demanded, and may be duplicated |

The halves share a component and share nothing else: no pool, no queue, no
counter. Their sizes **MUST** be configurable independently, because they saturate
on different things — uploads on the uplink and on how fast blocks are assembled,
fetches on latency and on how many readers are blocked.

### 1.3 Interface

Signatures are indicative; the obligations are normative.

```go
// The syncer uses RFC 4's contract, package remote, as it is (RFC 0 §1.2):
// remote.Name, Range, Chunk, ChunkRange, Direction (DirPut, DirGet), Version,
// Checksum, StoredSum, Meter, Census, and the error set of RFC 4 §4.8 with its Cause.
// It declares none of them again.

// Store is what the syncer needs from a backend, declared here and named for
// that need: a verified get and a probe. RFC 4's codec.Store, the block codec
// over a remote store, implements it.
type Store interface {
    // Get reads the chunks named in want, or the whole block when want is empty.
    // Ranges adjacent in the block are read with one request. Each chunk comes
    // back decoded under census, the block record's, and verified against its
    // own hash (RFC 4 §3.4). m receives the encoded bytes as they arrive (§2.4).
    Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error]
    // Health is RFC 4 §4.7's probe call of direction d, passed straight through.
    Health(ctx context.Context, d remote.Direction) error
}

// ErrDrift is the cause of a put direction whose store's drift condition
// stands (§2.8). It is the syncer's only error value.
var ErrDrift error

// Probes says which probes the syncer sends for a store. A store whose put
// probe would write what it must not, such as an immutable backup location
// (RFC 4 §4.14), is registered with PutProbe false.
type Probes struct{ PutProbe, GetProbe bool }

// Syncer and Flow are the contract; package pool implements them (RFC 0 §1.2).
type Syncer interface {
    // probe names the probe this store shares with every store registered under the
    // same value (§2.8); the engine derives it from endpoint, credential and bucket.
    // probes says which directions are probed at all.
    Register(name string, store Store, probe ProbeKey, probes Probes) (StoreID, error)
    // Unregister drops a store once no flow on it is open: its health state, its
    // probes and its counters end with it. It cancels the store's probe in flight
    // and returns once that probe has returned.
    Unregister(store StoreID) error
    // SetDrift raises the store's drift condition, err naming the drifted
    // setting, or clears it when err is nil (§2.8). The process's GC is its one
    // caller, from the namespace's Recheck record (RFC 9 §7.5): raised while the
    // record holds drift, cleared once it holds a passed Recheck, on every node,
    // whichever node ran the Recheck. Nothing else calls it.
    SetDrift(store StoreID, err error)
    // A background flow's fetches run in the background class (§2.9); GC, copying
    // backups and re-homes open one.
    OpenFlow(store StoreID, background bool) (Flow, error)
    // Close returns once every transfer in flight has ended, every probe loop has
    // stopped and every Unregister under way has returned.
    Close() error // the syncer's own
    Stats() Stats // the counters of §2.12, each read atomically
}

type Flow interface {
    // Upload runs the put attempt of block name: it calls attempt once per try, up
    // to §2.4's bounds, and returns nil only once a call of attempt returned nil.
    // attempt makes one put of the whole block and reports its wire bytes to m,
    // or, on a store that takes no checksum, puts it again after an
    // overlapping try's failed put; RFC 4's
    // codec.Store.NewPut(name, nonce, pin, src) builds it (RFC 4 §4.3).
    Upload(ctx context.Context, name remote.Name, size int64, attempt func(ctx context.Context, m remote.Meter) error) error
    // Fetch and Prefetch pass census, the block's, to Store.Get unread.
    Fetch(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census) iter.Seq2[remote.Chunk, error]
    Prefetch(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census) iter.Seq2[remote.Chunk, error]
    // A raw transfer carries a block, or an export part or head, byte for byte
    // between two stores, never decoding it; a copying backup uses it (RFC 26
    // §2.4.2). FetchRaw writes the whole stored object into the caller's writer at
    // its offsets. get opens the stored bytes from byte off to the end and reports
    // the stored checksum; the caller's closure calls RFC 4's Get, GetVersion or
    // GetObject. A retry calls get again at the first byte not yet written (at byte
    // 0 after a response-checksum mismatch). FetchRaw checks the staged bytes
    // against the source's stored checksum of whatever kind, and returns a checksum
    // of kind, the destination's put kind: the source's stored one when it is of
    // that kind, else the checksum of the staged bytes it just checked.
    FetchRaw(ctx context.Context, size int64, kind remote.Checksum, dst io.WriterAt, get func(ctx context.Context, off int64) (io.ReadCloser, remote.StoredSum, error)) (sum []byte, err error)
    // UploadRaw is Upload of an object that has no block name. Its attempt puts
    // exactly size bytes under FetchRaw's checksum through RFC 4's PutVersion or
    // PutObject, and keeps the version the store returns.
    UploadRaw(ctx context.Context, size int64, attempt func(ctx context.Context, m remote.Meter) error) error
    // Small runs one small-object call as a transfer of direction d: scheduled,
    // retried, throttled and health-checked like a block's. call makes one
    // request, or one read and then one write of the same object (a retention
    // extension), under a ctx that ends at the small-call bound, with a body of
    // at most the small-body cap (§2.10). Every call at a backup location that
    // is not a raw transfer runs through it (RFC 4 §4.15), as do a Recheck
    // pass's setting reads and version-walk pages (RFC 4 §4.11) and each batch
    // request of a backup folder sweep's deletes. d is DirGet for a read or a
    // listing page, DirPut for anything that changes the store: a put, a retention
    // extension or a delete batch.
    Small(ctx context.Context, d remote.Direction, call func(ctx context.Context) error) error
    // FetchVersion is Fetch of one recorded version, verified like Fetch. get is
    // the caller's closure over codec.Store's get of that version (RFC 4 §4.14);
    // the syncer passes it the chunks still wanted, as on a Fetch retry.
    FetchVersion(ctx context.Context, name remote.Name, want []remote.ChunkRange, get func(ctx context.Context, want []remote.ChunkRange, m remote.Meter) iter.Seq2[remote.Chunk, error]) iter.Seq2[remote.Chunk, error]
    Healthy(d remote.Direction) bool
    // Health is nil while direction d is healthy, and otherwise the error that made
    // it unhealthy, naming the store and wrapping its cause (§2.8).
    Health(d remote.Direction) error
    Close() error
}
```

Streams are `iter.Seq2`: a caller consumes one with `for c, err := range`, and
leaving the loop early stops the producer.

**The syncer imports RFC 4's contract, and no implementation.** Names,
ranges, chunks, directions, versions, checksums and the error set are RFC 4's
([RFC 4 §4.1](rfc-4-remote-tier.md#4.1%20Interface)), imported as [RFC 0 §1.2](rfc-0-data-lifecycle.md#1.2%20Component%20autonomy) allows, never copied. `Store` is the syncer's
own interface, named for what it needs: a verified get and a probe. RFC 4's
`codec.Store`, the block codec over a remote store, implements it; the syncer
imports neither the codec, a store, the carver, the journal nor the transforms,
and is tested as [§1.4](#1.4%20It%20is%20testable%20on%20its%20own) says. `remote.Chunk` is not the carver's chunk
([RFC 2 §1.2](rfc-2-carver.md#1.2%20Two%20layers%3A%20the%20chunker%20and%20the%20carver)) under another name. The carver's describes where a chunk sits in a
file; this one is what a transfer carries, a hash and its bytes, and has no file
offset. The engine converts one into the other. `Store` has no put and no
delete. A put is the caller's `attempt`, which the syncer runs and retries
without seeing its bytes. The syncer neither decides a delete nor issues one of
its own, and a delete reaches a store through it only inside a caller's `Small`
call ([§1.1](#1.1%20Non-goals)).

**The error set is RFC 4's, used as it is** ([RFC 4 §4.8](rfc-4-remote-tier.md#4.8%20Errors%20are%20a%20closed%20set)). The syncer
recognises each error with `errors.Is` and `errors.As` on RFC 4's values, and
reads a denial's cause from `remote.DeniedError`. `remote.ErrMalformed`, which
wraps `ErrCorrupt`, is the codec's report of a recorded range the store refused
as past the end ([RFC 4 §3.4](rfc-4-remote-tier.md#3.4%20Every%20read%20is%20verified%20by%20the%20codec)). Neither the syncer nor its callers interpret a
service's or a transform's own errors:

| Error | The syncer | Counts toward health ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) |
| --- | --- | --- |
| `ErrNotFound` | fails the call; the engine re-resolves ([RFC 8 §7.7](rfc-8-engine.md#7.7%20An%20absent%20object%20is%20re-resolved%20while%20its%20location%20moves)) | no |
| `ErrInvalid` | fails the call, not retried | no |
| `ErrDenied` | fails the call, not retried; its `Cause`, quota, size or access, is kept as the direction's cause ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) | yes, in the call's direction |
| `ErrThrottled` | holds the flow, then retries after backoff within its bound ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) | no: it is backpressure, not failure |
| `ErrTransient` | retries within its bound ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) | yes, in the call's direction |
| `ErrCorrupt` | on a put, retries within its bound; on a fetch, re-gets the failing chunk once, then fails the call, and fails it at once on `ErrMalformed` ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) | on a put, yes, toward put health; on a fetch, no |
| any other error: a local one, or a material error of the transforms ([RFC 5 §2.7](rfc-5-transforms.md#2.7%20Failures)) | fails the call, not retried, and returns the error as it is | no |

**Material errors need no row of their own.** The codec passes the transforms'
`ErrMaterialUnavailable` and `ErrMaterialDestroyed` through unwrapped by RFC 4's
set, and the syncer treats them as it treats a local error: it fails the call,
retries nothing and counts nothing. It returns the error as it is, so the
engine, which imports the transforms' contract, tells the two apart with
`errors.Is`: an unavailable material fails the read as the remote being
unavailable, a destroyed one makes the chunk Lost, never corrupt. Naming them
in the syncer would add an import and change no outcome.

A put that keeps failing its in-transit check says something about the path to
the store, not about one block: the same bytes are sent again and fail again. So
`ErrCorrupt` on a put counts toward put health, and a store that corrupts every
put for the failure window turns put-unhealthy like one that refuses them.
`ErrThrottled` is the store asking to be sent less; counting it as failure would
turn a busy store into a refused one.

**There is one syncer per process.** An installation may configure several
block stores, and each is registered once. Work reaches the syncer through a
**flow**: a handle bound to one store and to one queue in the fairness scheduler
([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)). A transfer on a flow goes to that flow's store and waits in that flow's
queue, so a transfer cannot be sent to the wrong store, and a call carries
neither a store nor a key. `Flow.Close` takes the flow out of the scheduler; a
call on a closed flow **MUST** fail.

**The syncer does not know what a flow stands for.** It knows stores, flows and
blocks, and nothing about shares, files or tenants. The engine opens one flow
per share, on that share's store, and closes it when the share is removed
([RFC 8](rfc-8-engine.md)). GC opens one background flow per store it relocates on, so relocation's reads
and puts get the same memory bound, retries and health refusal as any transfer,
and run in the background class, behind every reader's demand and ahead of
speculation ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows), [RFC 9 §4.2](rfc-9-gc.md#4.2%20Read%20verified%2C%20mint%2C%20put%2C%20then%20move)). GC's deletes do not go through
the syncer ([§1.1](#1.1%20Non-goals)). A copying backup and a re-home open background flows
the same way ([RFC 26 §2.4.3](rfc-26-catalog-backups.md#2.4.3%20Writing%20one%2C%20step%20by%20step), [RFC 27 §2.7](rfc-27-namespace-migration.md#2.7%20Moving%20one%20share%20out%20of%20a%20shared%20namespace)): a copy on the namespace's
store and on the backup's block folder, a re-home on the old and new
namespaces' stores. Fairness per tenant, or a separate flow for pre-warm,
would change which flows are opened and nothing here.

One syncer is what the bounds need: the memory bound is a property of the process
([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)), and a store's health is a property of all the traffic it carries,
from every flow on it ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)). A syncer per share would state neither.

![Three flows, each bound to one store: two queue their transfers per flow, a deficit-round-robin scheduler with a per-flow cap feeds the uploader and fetcher pools, and the pools reach two stores; the third flow's store is unhealthy, its probe keeps running, and its calls are refused before they queue](img/rfc3-overview.svg)

`name` is the block's name ([RFC 2 §4.2](rfc-2-carver.md#4.2%20A%20block)). With `want` it is everything
[RFC 4 §3.4](rfc-4-remote-tier.md#3.4%20Every%20read%20is%20verified%20by%20the%20codec)'s verified read needs. The syncer passes both through and **MUST NOT**
interpret them, except to sum the lengths of `want` for scheduling ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)), to resume a fetch ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) and to join one ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)).

**Both directions stream, one chunk at a time.** The header indexes every
chunk's body with its plaintext hash, each body decodes on its own
([RFC 4 §3.2](rfc-4-remote-tier.md#3.2%20Layout)), and every transform applies per chunk ([RFC 5](rfc-5-transforms.md)). On a put,
`codec.Store`'s attempt sends the header, then encodes each chunk as it sends it
([§3.4](#3.4%20One%20put%20per%20block)); on a get, it decodes and verifies each body as it arrives. A worker
therefore holds one chunk and one header, never the whole block, which is what
sets the bound of [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound).

**`Upload`** runs the put of a block as a closure, `attempt`, which the caller
builds with `codec.Store.NewPut(name, nonce, pin, src)`, under the attempt's
nonce and pinned chain, over the `src` that yields the
block's chunks from the journal ([§3.2](#3.2%20It%20holds%20a%20reference%2C%20not%20a%20copy), [RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)). Each call of `attempt` is
one try: it encodes and transforms each chunk beneath the syncer and puts the
whole block. The syncer never sees a byte of it, transformed or not
([RFC 4 §3.3](rfc-4-remote-tier.md#3.3%20Transforms)); it sees only the wire bytes `attempt` reports to its `Meter`
([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)). The put's measured lengths and checksum, and the block's ranges and
census, live in the closure, not in the syncer: the codec keeps them across
tries and hands the ranges and census to the caller once a try succeeds
([RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)). `size` is the block's largest encoded length, the chain's
`MaxEncodedLen` ([RFC 5 §3.1](rfc-5-transforms.md#3.1%20Interfaces)) summed over its chunks plus the header, which the
engine knows from its plan and the scheduler charges ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)). GC's relocation calls
`Upload` the same way ([RFC 9 §4.2](rfc-9-gc.md#4.2%20Read%20verified%2C%20mint%2C%20put%2C%20then%20move)).

It waits in its flow's queue until a worker is free or `ctx` ends, which is the
backpressure of [§2.3](#2.3%20Backpressure%20propagates%3B%20it%20does%20not%20buffer), and fails at once if its store is put-unhealthy ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) or its
flow's queue, or the half's waiter bound, is full ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)). It returns `nil` only once a call of
`attempt` it had not cancelled returned `nil` ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)), which is the store's acknowledgement and means stored
on every store ([§2.6](#2.6%20A%20stored%20block%20is%20observed%2C%20never%20inferred)); every other ending, an unknown one included ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)), is an
error. The ranges and the census the codec hands back go into the block's
commit, where later reads and retirement find them ([RFC 6 §2.2](rfc-6-block-metadata.md#2.2%20Chunk), [RFC 6 §2.3](rfc-6-block-metadata.md#2.3%20Block)).

Each try, and each measuring pass inside it, calls `src` again for a fresh
stream from the first chunk, so the bytes behind it **MUST** stay stable until
`Upload` returns ([§3.3](#3.3%20The%20journal%20keeps%20referenced%20bytes%20stable)). A try cancelled by the slow-tail rule can outlive its
worker, so two tries of one `Upload` can overlap. A call of `attempt` **MUST**
drop its chunk buffers once its `ctx` ends, so a try that outlives its worker
holds none of the uploader's memory ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)). `Upload` **MUST** return only
once every call of `attempt` it made has returned, and **MUST NOT** call
`attempt` after it returns, which is what lets the caller hand the journal
reference back.

One `Upload` is one **put attempt** of [RFC 2 §4.2](rfc-2-carver.md#4.2%20A%20block): the caller minted `name` for it
and recorded its put intent before calling ([RFC 8 §6.6](rfc-8-engine.md#6.6%20A%20block's%20name%20is%20minted%2C%20and%20its%20intent%20recorded%2C%20before%20the%20put)). Every retry inside
`Upload` calls the same `attempt`, which puts that same name with the same
bytes; the syncer makes no put of its own, and never calls `attempt` again
after `Upload` returns.

**A raw transfer copies a block without opening it.** A copying backup carries
each block byte for byte from the namespace's store to the backup's block folder
([RFC 26 §2.4.2](rfc-26-catalog-backups.md#2.4.2%20What%20is%20copied)): a copy that decoded and re-encoded would need the
namespace's material and hold plaintext, which the copier must not. So
`FetchRaw` and `UploadRaw` move **opaque bytes of an exact size**:

- `FetchRaw` writes the whole stored object, read through the caller's `get`
  closure over RFC 4's `Get`, `GetVersion` or `GetObject`, into the caller's
  writer, and fails unless exactly `size` bytes arrive — the size block metadata
  or the backup's manifest recorded. The syncer reads the body itself, so it
  meters the wire bytes without a `Meter`. Each byte is written at
  its own offset, and a retry resumes by calling `get` at the first byte not yet
  written, so a reset after 3 MiB never writes bytes 0 to 3 MiB twice into one
  stream. A get whose response checksum mismatches voids that whole response
  ([RFC 4 §4.4](rfc-4-remote-tier.md#4.4%20Get%3A%20a%20whole%20block%20or%20one%20range%2C%20exactly)): the mismatch arrives after the last byte, so the bytes it wrote
  are suspect and the retry restarts at byte 0, not at the first byte not yet
  written. **Once every byte is staged, it checks the staging against the
  source's stored checksum**, of whatever kind the source's get reported: it
  computes that kind over the staged bytes, and a mismatch voids the staging like
  a response-checksum mismatch, the retry restarting at byte 0 within the
  attempt bound. Only then does it return a checksum of `kind`, the kind the
  destination store's put needs, which the caller passes because the flow is
  bound to the source store and cannot know the destination's
  ([RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)): the source's **stored** checksum when it is of that kind, and
  otherwise the checksum of the staged bytes just checked. So a byte wrong in
  transit on a resumed range, which carries no response checksum, fails at the
  source's check even between two stores of different kinds (CRC32C at one, MD5
  at the other), and the destination's put then checks the copy against a sum
  the source vouched for. A source that reports no stored checksum (an object
  written in parts whose ETag is no MD5 of the bytes) gets no end-to-end check
  here, which the store's own transfer checks and a later `Verify` cover. Nothing is decoded or
  verified beyond the store's own transfer checks; the copier checks the
  block's name from its header without material ([RFC 4 §3.4](rfc-4-remote-tier.md#3.4%20Every%20read%20is%20verified%20by%20the%20codec)), and `Verify`
  checks content later;
- `UploadRaw` runs the caller's `attempt`, which puts exactly `size` bytes,
  under the retain-until the caller names at an immutable location, and keeps
  the **version** the store recorded, which the caller writes into its progress
  object and manifest. The attempt reports its wire bytes to its `Meter`, and
  reads local staging the caller filled with `FetchRaw`, never a remote
  stream ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)), and the put carries `FetchRaw`'s checksum, so staging
  damaged between the two fails the put rather than landing as a complete copy.
  A destination that takes no up-front checksum and acknowledges with an MD5
  `ETag` is checked after the put: the store compares the `ETag` with the passed
  sum and fails the put as `ErrCorrupt` on a mismatch
  ([RFC 4 C.3](rfc-4-remote-tier.md#C.3%20How%20the%20contract%20maps%20to%20S3)). The staging itself is counted against the process's
  staging budget ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound));
- **`FetchVersion`** reads chunks of one recorded version through the caller's
  `get` closure over the codec, decoded and verified exactly as `Fetch` does,
  with the same resume and re-get; `Verify` and a restore from an immutable
  location use it ([RFC 26 §2.4.5](rfc-26-catalog-backups.md#2.4.5%20Restore%20into%20a%20new%20namespace)).

Each is a transfer like any other: background class, scheduled, retried within
the bound, refused by an unhealthy direction, and charged at its size.

**A small-object transfer carries every other call at a backup location.**
Every call at a backup location goes through a background flow on that
location's stores: blocks, export parts and export heads as raw transfers,
everything else through `Small` — state, key and progress objects, version
listings, retention reads and extensions, a `Recheck` pass, and a folder
sweep's block listing, one `List` page per call, and its deletes ([RFC 4 §4.15](rfc-4-remote-tier.md#4.15%20Versioned%20objects%20at%20a%20backup%20location)). That holds for every caller, not only a copier: a
plain catalog backup, the sweep and expiry, `Verify`, a restore and a key
rotation's re-seal ([RFC 26 §2.4.3](rfc-26-catalog-backups.md#2.4.3%20Writing%20one%2C%20step%20by%20step), [RFC 5 Appendix B.3](rfc-5-transforms.md#B.3%20Rotation)). Each store call
makes one attempt ([RFC 4 §4.9](rfc-4-remote-tier.md#4.9%20No%20state%20across%20calls)), so each is run through `Small`: a
background transfer on the flow's workers, retried within the retry budget, held
on throttling, refused by an unhealthy direction and charged at a fixed small
size. One `503 SlowDown` during a burst of retention extensions then backs off
instead of failing the backup, and the calls sit inside the client's connection
sum ([RFC 4 §4.10](rfc-4-remote-tier.md#4.10%20The%20connection%20pool%20is%20derived%20from%20its%20callers)), since they run on the same workers. A call that changes the
store — a put, a retention extension, a delete batch — runs in the put
direction and counts toward put health; a read or a listing page runs in the
get direction. The one exception to the flow is the store's own open: the
capability check and a location record's provocations run before the store is
registered here, so they have no flow to run on
([RFC 4 §4.15](rfc-4-remote-tier.md#4.15%20Versioned%20objects%20at%20a%20backup%20location)).

**A small call is one bounded request.** `Small` runs an opaque closure, so the
throughput floor, trickle rule and first-byte bound, which measure wire bytes,
cannot see it. Each `call` therefore **MUST** make exactly one request, or one
read followed by one write of the same object — an extension's read and raise of
a retain-until ([RFC 4 §4.14](rfc-4-remote-tier.md#4.14%20A%20backup%20location%20opens%20in%20one%20of%20two%20modes)) — and its `ctx` ends at the **small-call bound**
([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)); an attempt that outlives it fails as `ErrTransient`. Work that takes
more requests is never one `Small` call: its caller runs it as a sequence of
calls through the store's bounded calls ([RFC 4 §4.1](rfc-4-remote-tier.md#4.1%20Interface)) — a listing one page
per call, the next resuming after the last key and version the previous page
returned; a `Recheck` pass one setting read, or one page of its version walk,
per call ([RFC 4 §4.11](rfc-4-remote-tier.md#4.11%20A%20store%20checks%20its%20service%20before%20it%20opens)); a batch delete one service request's batch per call. A
long listing is then many bounded calls, never one call bounded only by the
caller's context, and a retention call that never answers holds a worker for
the bound, not for `max_copy_time`. A body carried through `Small`, in either
direction, **MUST** be at most the **small-body cap**, 256 KiB
([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)): a retry calls `call` again, which re-delivers a get's bytes from its
start, and only a small body can be re-buffered whole and still meet the bound
at a working link's floor. Its callers size what they write to fit: a progress
object's batch, and a listing page's entry count ([RFC 4 §4.15](rfc-4-remote-tier.md#4.15%20Versioned%20objects%20at%20a%20backup%20location)).

**An export part is not a small object, nor is its head.** A part is cut at the largest encoded block
([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound), [RFC 26 §3.1](rfc-26-catalog-backups.md#3.1%20Layout)), it rides a raw transfer like a block — staged in
copy staging ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)), put with `UploadRaw` under its checksum, read back with
`FetchRaw`, which resumes by range — and is charged at its size, which is never
more than a block's, so the quantum, S18 and the time ceilings of [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) hold
for it unchanged. A head grows with its export and can pass the small-body cap,
so it rides a raw transfer too ([RFC 26 §2.1](rfc-26-catalog-backups.md#2.1%20A%20backup%20is%20an%20export%20of%20one%20snapshot%27s%20metadata)), and one that would pass the
largest encoded block is cut into head parts like the export's
([RFC 4 §4.15](rfc-4-remote-tier.md#4.15%20Versioned%20objects%20at%20a%20backup%20location)), so every raw transfer of an export stays within the largest encoded block,
the size its writer cuts at. The store refuses only above the put limit
([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)), the object bound, which a raw copy of a block cut under a target since
lowered also stays within. `FetchRaw` takes an
exact size, so a head's size is recorded where its version is: the backup
record keeps the export head's size beside its head version
([RFC 26 §2.2](rfc-26-catalog-backups.md#2.2%20A%20backup%20holds%20its%20snapshot)), and a read of a head never guesses it from a listing. A raw transfer
names no object to the syncer: the caller's closures call the remote store's
block or versioned-object calls.

**`Fetch`** is a demand: a reader is waiting. **`Prefetch`** is speculation
([§4.4](#4.4%20Speculation%20does%20not%20delay%20demand)): nobody is waiting yet. They are separate methods, not one method with
a priority parameter, so each call site shows which it means. Both take `want`
the same way: `Prefetch` with an empty `want` fetches the whole block, and with
ranges fetches only those chunks, so speculation can skip the chunks the journal
already holds ([RFC 8 §7.8](rfc-8-engine.md#7.8%20A%20cold%20read%20asks%20for%20chunks%2C%20or%20for%20the%20block)) rather than fetch a whole block to refill a part.

**A fetch is a set of whole-chunk ranges of one block.** `want` names the chunks
the caller needs, each by its hash and the `Range` block metadata recorded for it
([RFC 6 §2.2](rfc-6-block-metadata.md#2.2%20Chunk)). An empty `want` asks for the whole block; it is still verified and delivered
chunk by chunk, each body checked against its own hash and yielded as soon as it
passes, never buffered whole first, and the block's name recomputed from the header
([RFC 4 §3.4](rfc-4-remote-tier.md#3.4%20Every%20read%20is%20verified%20by%20the%20codec),
[RFC 8 §7.2](rfc-8-engine.md#7.2%20The%20reply%20holds%20only%20verified%20chunks%2C%20in%20file%20order)). The store merges ranges adjacent in the block into one ranged get
([RFC 4 §4.4](rfc-4-remote-tier.md#4.4%20Get%3A%20a%20whole%20block%20or%20one%20range%2C%20exactly)), so a packed small file, or a run of one file's chunks, costs one
request ([RFC 2 §5.3](rfc-2-carver.md#5.3%20A%20block%20packs%20chunks%2C%20whichever%20files%20they%20came%20from)); ranges that are not adjacent cost one request each, or
the engine asks for the whole block instead. A range is always a whole chunk: a
range that splits one has no hash to check it against ([§4.1](#4.1%20One%20fetch%2C%20two%20consumers)).

A cold random read asks for only the chunks it covers: fetching a whole 4 MiB block
to serve one 4 KiB read is read amplification with no correctness benefit. When to
widen a request to the whole block is the engine's policy ([RFC 8 §7.8](rfc-8-engine.md#7.8%20A%20cold%20read%20asks%20for%20chunks%2C%20or%20for%20the%20block)).

Both return a stream of chunks, and:

- **every chunk is verified before it is yielded** ([§4.1](#4.1%20One%20fetch%2C%20two%20consumers)); no byte of an
  unverified chunk reaches the caller;
- **`Bytes` is borrowed until the next iteration**, the same rule as
  the carver's `emit` ([RFC 2 §2.2](rfc-2-carver.md#2.2%20The%20bytes%20handed%20to%20%60emit%60%20are%20borrowed)). A caller that keeps bytes copies them;
- **an error is yielded once and ends the stream; chunks already yielded stay
  verified**, because each was verified on its own, their `Bytes` borrowed as above;
- **leaving the loop, or cancelling `ctx`, detaches the caller** — from its own
  fetch, or only from a joined one ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)). There is no `Close` to forget.
- **a loop body MUST NOT fetch from the block it is iterating.** Such a fetch
  can join the caller's own fetch ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)), which cannot pass the chunk the body
  holds. A caller that breaks this rule is detached at the detach bound
  ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) and its stream ends with an error; the inner call gets its chunks.

The syncer's **`Close`** stops accepting work and returns once every transfer in
flight has ended, which [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) bounds, every probe loop has stopped and every
`Unregister` under way has returned. `Unregister` returns once the store's
cancelled probe has returned, so its caller holds no lock the store's `Health`
may take. `Flow.Close` refuses the flow's queued
transfers with an error and lets its running ones finish; callers from other
flows joined to one of its fetches are detached, not failed ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)), save a guess, whose
refetch is admitted as a new guess and may be refused, which fails no reader, a whole-block caller
handed chunks before the block's index was reported, which cannot name its rest, and a caller not yet
served cut from a fetch still queued in a direction turned unhealthy, which is refused as that fetch
would have been at its dispatch ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) *(amended 2026-12-30)*. A call
after either **MUST** fail. A store removed from the configuration — a backup
location deleted, a namespace re-homed away — is unregistered once its flows are
closed; `Unregister` on a store with an open flow **MUST** fail. A registration
that outlived its store would go on probing, and reporting, a store nothing uses.

`Store` keeps no health state; `Health` is RFC 4's probe call, which
`codec.Store` passes straight through to its remote store ([RFC 4 §4.7](rfc-4-remote-tier.md#4.7%20Health%20is%20one%20probe%20call)). The syncer
probes each store itself, per direction, and refuses work in a direction that is unhealthy, and `Flow.Healthy` reports the result
([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)). `Register`'s `probe` is how the syncer learns which stores share a probe: it
cannot see an endpoint, a credential or a bucket, so the engine, which can, names
the group, and stores registered under one `ProbeKey` share their outage probe.
A zero key shares with nothing.

**What lands with its first caller.** Some of this interface has no caller in the first
release that ships the syncer, and lands with the caller that first needs it, never before:

| Lands later | With its first caller |
| --- | --- |
| `FetchRaw`, `UploadRaw`, `FetchVersion`; the staging budget ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)) | a copying backup, a restore or `Verify` ([RFC 26](rfc-26-catalog-backups.md)); GC's relocation ([RFC 9 §4.2](rfc-9-gc.md#4.2%20Read%20verified%2C%20mint%2C%20put%2C%20then%20move)); a re-home ([RFC 27](rfc-27-namespace-migration.md)) |
| `Small` | a backup location's calls ([RFC 26](rfc-26-catalog-backups.md)); a `Recheck` pass ([RFC 9 §7.5](rfc-9-gc.md#7.5%20Service%20settings%20are%20rechecked%20on%20their%20own%20period)) |
| `SetDrift` and `ErrDrift` | GC's `Recheck` ([RFC 9 §7.5](rfc-9-gc.md#7.5%20Service%20settings%20are%20rechecked%20on%20their%20own%20period)); until then a bucket setting changed after the store opened is seen only at its next open ([RFC 4 §4.11](rfc-4-remote-tier.md#4.11%20A%20store%20checks%20its%20service%20before%20it%20opens)), and a put into the drifted store may be expired or kept as a version nothing deletes ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) |
| a registration with `PutProbe` or `GetProbe` false, refused until then | an immutable backup location ([RFC 4 §4.14](rfc-4-remote-tier.md#4.14%20A%20backup%20location%20opens%20in%20one%20of%20two%20modes)) |
| the sizing tool ([§2.11](#2.11%20Pool%20sizes%20are%20measured%20once%2C%20by%20a%20tool)) | an operator's need to size the pools beyond the defaults. Until the node passes the syncer its transfers pool's size, the defaults are not reduced to fit it, and counts set explicitly that do not fit are not refused ([RFC 24 §7.2](rfc-24-resources.md#7.2%20The%20syncer%20and%20staging)) |

Each obligation in this RFC on what lands later binds from the release that brings its caller. `Register`
takes `Probes` from the first release, so a later caller changes no signature.

### 1.4 It is testable on its own

The syncer's dependencies are exactly four, and each is supplied, never reached
for:

| Dependency | Supplied as | In a test |
| --- | --- | --- |
| a backend | the `Store` interface of [§1.3](#1.3%20Interface) | RFC 4's `codec.Store` over RFC 4's in-memory store, under RFC 4's fault wrapper |
| the bytes to upload | the `attempt` closure passed to `Upload` | `codec.Store.NewPut` over a `src` that reads a byte slice |
| time | the one clock interface every component takes ([index, Test harness](rfc-index.md#Test%20harness)), never a clock of its own | that interface's virtual clock |
| logging | a structured logger | a handler that records the lines |

No journal, no carver, no metadata store, no engine, no disk and no network.
A conformance check **MUST** be writable as: build a syncer over the in-memory store,
call it, assert on what the store holds, the load it recorded and what came back. An implementation that
picks up another dependency loses that, and **MUST NOT**.

**Time is virtual in tests.** The probe interval, the re-admission backoff,
retry backoff and every `ctx` deadline run on a virtual clock that advances only
when every task is blocked. A check of the 15-minute backoff cap
([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) runs in microseconds and gives the same answer every time. The syncer
therefore **MUST NOT** read time from anywhere the virtual clock cannot replace.
A check that sleeps on the real clock is slow, and on a loaded machine it fails
for reasons that have nothing to do with the syncer.

**RFC 4's in-memory store is the fixture every check shares.** It is the
verified in-memory implementation of RFC 4's contract, held to RFC 4's
conformance suite ([RFC 4 §7.1](rfc-4-remote-tier.md#7.1%20Conformance%20suite), [RFC 29 §4.11](rfc-29-test-harness.md#4.11%20Test%20doubles)), and it ships with RFC 4, so the
syncer's tests import it as [RFC 0 §1.2](rfc-0-data-lifecycle.md#1.2%20Component%20autonomy) allows. The checks reach it through
`codec.Store`, as production reaches a real store. The syncer keeps no store of
its own, and no suite of its own for one. The Group A checks run over any
remote store the caller opens: over the in-memory one here, and over the real
one against a local emulator ([§8.1](#8.1%20Kinds%20of%20test)). RFC 4's fault wrapper around it can, per call:

- take a set latency and a set time per byte, so the pool binds ([§7.3](#7.3%20What%20must%20not%20stand%20in));
- fail with any error of RFC 4's set, throttling included, once or every time, in one direction or both;
- **commit and then lose the response** — the unknown outcome of [§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success);
- cut a put short part-way through its body, or corrupt one chunk's bytes of a get;
- hold every call until the test releases it;
- fail or pass the probe of either direction, its own or a shared one.

And the in-memory store keeps its own record of its load, an output of the verified
implementation, with the syncer's own per-flow counters beside it: calls in
flight and their peak (S1, S17); the order calls reached it (S13, S18); puts
per name; bytes it holds.

**Memory is checked by holding, then measuring.** With every call held and every
pool full, the heap in use above the idle baseline **MUST** stay within the bound
of [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound) plus a stated slack. The test chooses the chunk `Max` and pool size large
enough that the Go runtime's own noise stays under that slack.

The in-memory store covers the syncer's logic. It does not cover a real
backend's failure modes; the Group A checks run again over `codec.Store` on the
real store against a local emulator of the remote service ([§7.3](#7.3%20What%20must%20not%20stand%20in)).

## 2. What both halves obey

### 2.1 A worker pool is the only concurrency control

Each half **MUST** be a pool of a configured size, and that size **MUST** be the
only thing limiting how many transfers are in flight. An implementation **MUST
NOT** add a second limiter — a queue depth, a rate limit, a token bucket — whose
interaction with the pool size is unstated.

Two limits that can each be the binding one produce a system whose throughput has
no single explanation, and the one an operator tunes is whichever is not binding.

The per-flow and per-store caps of [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) are not second limiters in this sense:
each is a fixed fraction of the pool ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)), so the pool size still determines
it. Nor is a queue's length, or the half's waiter bound, which bound how many
transfers wait, not how many run.

Two further limits are permitted, each with its interaction stated:

- the **retry budget** of [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports), one per store and direction. It limits only error retries — attempts
  beyond the first after a failure, not a throttled retry, a slow-tail retry or a
  verification re-get — never first attempts, so it can never be the reason a transfer does not
  start; it decides only whether a failed attempt is tried again or reported;
- the **throttle limit** of [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports), one per store and direction. It is never above
  the store's cap, is lowered only by a throttling response and raised only by
  successes, and binds only on a store that has throttled; on a store that has
  not, it equals the cap and the pool and caps decide as before;
- the **background CPU token** of RFC 24 §6.2, taken per chunk's encode and
  returned before the next network wait; it bounds CPU, not transfers, so the
  pool still decides how many run.

### 2.2 The pool size is a memory bound

Each worker runs one transfer at a time, and a streaming transfer holds only
one chunk in plaintext, the same chunk encoded, and the block's header ([§1.3](#1.3%20Interface)).
A chunk is at most `Max` before encoding, and `Max` here is the largest `Max` of
any namespace the process serves when it starts, and never less than the default
`Max`, 1 MiB ([RFC 2 §3.2](rfc-2-carver.md#3.2%20One%20setting%2C%20and%20the%20bounds%20derived%20from%20it)): no namespace admits a chunk longer than its
own ([RFC 2 §3.6](rfc-2-carver.md#3.6%20Changing%20any%20of%20this%20is%20a%20migration)), wherever it was cut. Every namespace opened after start
with a larger `Max` (one created, a share enabled, a restore, a move's import, or
[RFC 27 §2.7](rfc-27-namespace-migration.md#2.7%20Moving%20one%20share%20out%20of%20a%20shared%20namespace)'s re-home target) is not opened until the next start, which sizes
for it; until then the node raises a health condition naming the namespace and
both figures ([RFC 8 §11.1](rfc-8-engine.md#11.1%20Health%20is%20derived%20from%20recent%20outcomes%2C%20offload%20included)). Sizing every worker at
the ceiling `Max` ([RFC 2 §3.7](rfc-2-carver.md#3.7%20Bad%20settings%20must%20be%20refused%2C%20not%20replaced)), 16 MiB, would make each one about 32 MiB
where the default needs about 2 MiB. A chunk is at most
`MaxEncodedLen(Max)` after ([RFC 5 §3.1](rfc-5-transforms.md#3.1%20Interfaces)) for the attempt that writes it, and at most
`MaxDecodeLen(Max)` for any chain a stored block may have been written under, so:

`per worker = Max + MaxDecodeLen(Max) + header cap`, in both directions, fixed
when the process starts

`peak memory of a half = pool size × per worker + detached buffers`, with at most
`pool size` detached buffers (beside the chunks callers that left keep, below), so at most twice `pool size × per worker`

- **The encoded bound is sized once, at start.** An upload encodes under the
  chain its attempt pinned ([RFC 5 §3.1](rfc-5-transforms.md#3.1%20Interfaces), `Chain.Pin`), which may be older than the
  current chain while the pin is held, and a store's chain changes on its next
  write without a restart, so no figure taken from one chain bounds the uploader.
  A fetch decodes whatever chain a block was written under, which may be any transform
  still registered or named by a census ([RFC 5 §5.3](rfc-5-transforms.md#5.3%20Retiring%20material%20or%20a%20transform%20needs%20a%20census)). Both halves therefore use
  `MaxDecodeLen`, the maximum over every registered transform
  ([RFC 5 §3.1](rfc-5-transforms.md#3.1%20Interfaces)), which bounds every attempt's
  `Attempt.MaxEncodedLen` too. Neither a chain changed to a cheaper one nor one
  changed to a costlier one moves the bound.
- **The header cap is derived, not measured.** A block holds at most `N` chunks,
  the format's chunk-count cap ([RFC 2 §5](rfc-2-carver.md#5.%20The%20block%20assembler), P4), and a census of at most one entry per
  transform stage ([RFC 5 §2.3](rfc-5-transforms.md#2.3%20The%20chain%20order%20is%20fixed)), so its header cap is the fixed fields plus
  `N` fixed-size index entries plus one census entry per stage at its longest:
  the largest header the codec writes, a constant of the format version
  (42,025 B for version one). The codec
  **MUST** refuse a header that declares a longer length, or more entries, before
  allocating for it ([RFC 4 §3.2](rfc-4-remote-tier.md#3.2%20Layout)); a corrupt or hostile length field cannot
  make a worker allocate past its share.
- **Detached buffers** are the chunks a detached caller still holds
  ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)): at most one per detached caller, each at most the fetcher's per-worker
  figure, released at that caller's next iteration or when its `ctx` ends. Their
  count **MUST NOT** exceed the fetch pool's size. The cap on joined callers,
  a queue length per flow and class, would allow far more, and memory with it,
  so the count has its own cap *(amended 2026-12-26)*: a fetch
  that would detach a caller while the half holds that many detached buffers
  takes no fresh buffer; it waits for the oldest detached buffer to be released,
  which its caller's next iteration or the end of its `ctx` does, and every `ctx`
  ends at a deadline ([RFC 0 §10.3](rfc-0-data-lifecycle.md#10.3%20Every%20wait%20on%20a%20request%20ends%20at%20a%20deadline)). One case is outside the count *(amended 2026-12-30)*: a caller
  that leaves its loop holding a chunk while the fetch goes on keeps that chunk's
  buffer as its own memory, since it never iterates again to release a slot and its
  `ctx` may never end: one chunk it was already yielded, which the syncer no longer
  holds and which is freed once the caller drops it. The term is zero for the uploader, which has
  no joined callers, and whose cancelled tries drop their buffers when their
  `ctx` ends ([§1.3](#1.3%20Interface)).

Nothing on the path holds the whole block: not the store, whose put takes a
stream ([RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)), and not a file on disk. A measuring pass encodes each
chunk and discards it, so it adds CPU, not memory. Every size the syncer bounds,
charges or budgets is an encoded size; the **largest encoded block** is the
header cap plus the encoded bound of every chunk a block can carry. A block
carries at most `N` chunks, the format's count cap ([RFC 2 §5](rfc-2-carver.md#5.%20The%20block%20assembler), P4), whose bytes
sum to less than the block target plus one chunk (P2), and each chunk encodes
to its length plus at most the overhead at `Max`, `MaxDecodeLen(Max)` − `Max`,
so the figure is the header cap plus the block target plus `Max` plus `N` times
that overhead. It holds for every block the format allows, whatever its chunks'
lengths, as long as no registered transform adds more to a short chunk than to
one of `Max`. The whole process's bound is
the uploader's number plus the fetcher's.

**The store's put limit is a second figure, at the format's largest block target.**
A namespace may lower its block target with no migration ([RFC 2 §5.2](rfc-2-carver.md#5.2%20Packing%20rules), [§5.6](rfc-2-carver.md#5.6%20Assembly%20is%20sequential%2C%20and%20may%20change%20without%20migration)), and at
the scale a store reaches, petabytes, moving every block to re-cut it is not
practical, so blocks cut under the higher target stay in the store, and a raw
copy of one, a copying backup's or a restore's through `UploadRaw`, **MUST** still be
put. Relocation and a re-home never put such a block whole: each reads live
chunks and puts new blocks its assembler cuts at the current target
([RFC 9 §4.2](rfc-9-gc.md#4.2%20Read%20verified%2C%20mint%2C%20put%2C%20then%20move), [RFC 27 §2.7](rfc-27-namespace-migration.md#2.7%20Moving%20one%20share%20out%20of%20a%20shared%20namespace)), so their blocks are within the largest encoded block. The block target
the largest encoded block reads is therefore the largest current target of the
namespaces served, and it sizes memory and charges only. The **put limit** is
the same arithmetic at the format's largest block target, 64 MiB: the header cap
plus 64 MiB plus `Max` plus `N` times the per-chunk overhead, about 65.33 MiB at
the defaults (68,499,497 B), never below the largest encoded block. The node sets
the store's hard put limit, RFC 4's `MaxBlockSize` ([RFC 4 §4.1](rfc-4-remote-tier.md#4.1%20Interface)), from the put
limit, never from the largest encoded block, so a store never refuses a block the
format allowed when it was cut. Such a block is admitted by either half and
charged at dispatch as one largest encoded block, which keeps every dispatch
within one quantum; its flow still pays for the worker-time it really held, the
correction when it ends ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)). A charge is worker-time, not
memory: a streaming transfer holds no whole block, and a raw transfer's staging
is reserved at its real size. Sizing memory and charges at the
put limit instead would hold about twelve times the memory at the defaults for
blocks only a raw path moves.

Relocation reads its sources and then uploads a target, and what it holds
between the two is not a transfer's: it is GC's **relocation staging**
([RFC 9 §4.2](rfc-9-gc.md#4.2%20Read%20verified%2C%20mint%2C%20put%2C%20then%20move)). A copying backup's **copy staging**, filled by `FetchRaw` and
read by `UploadRaw` ([§1.3](#1.3%20Interface)), is the same. The syncer's bound covers the
fetch and the put; the staging between them is not a transfer's, so it **MUST**
be counted, or this bound says nothing about the process.

**Staging has one budget per process.** Every copy, to whatever folder or
location, and GC's relocation draw on one **staging budget**, stated here once
and cited by [RFC 9 §4.2](rfc-9-gc.md#4.2%20Read%20verified%2C%20mint%2C%20put%2C%20then%20move), [RFC 26 §2.4.6](rfc-26-catalog-backups.md#2.4.6%20Cost%20and%20pacing) and [RFC 13](rfc-13-configuration.md#Appendix%20B%20%E2%80%94%20the%20settings). It is in
bytes: in memory, the per-flow cap in the fetcher's pool ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) times the
largest encoded block, plus two export parts, each at most that block
([§1.3](#1.3%20Interface)) — at the defaults, a largest encoded block of about 5.33 MiB
(5,584,937 B: a 4 MiB target, a 1 MiB `Max`, 293 B of encryption overhead per
chunk over 1,024 chunks and a 42,025 B header cap), 98 × that (a per-flow cap of 96
blocks plus the two export parts), about 0.51 GiB (547,323,826 B) for the whole
process, however many copies and relocations run. That figure is the accepted
staging budget at the defaults: the multiplier is the fetcher's per-flow cap, and
lowering it below that would stall a copy that the fetch pool could otherwise
feed. A reservation is the transfer's real `size`, so a block cut under a target
since lowered, larger than the largest encoded block and within the put limit,
reserves its own size from the same budget. The budget always exceeds the put
limit, so one reservation always fits: the put limit is the largest encoded
block plus the 64 MiB maximum target less the current one, at most 63 MiB more,
and the budget holds 97 largest encoded blocks beyond the first, each above the
1 MiB smallest target, so at least 97 MiB more (at the defaults 547,323,826 B
against 68,499,497 B). It stays true while the multiplier times the smallest
block target is at least the largest block target, 98 × 1 MiB against 64 MiB
today: a change that lowers the multiplier below 64, raises the largest target
or lowers the smallest **MUST** recheck it, or a reservation of the largest
block could wait forever. Above it staging spills to
local disk under `backups.spill_path`, a bootstrap fact beside the journal
devices that start checks against them ([RFC 13 §2.2](rfc-13-configuration.md#2.2%20A%20host%20holds%20only%20its%20bootstrap)), so a slow destination
never fills the device writers need; the spill is cleared at every start.
Memory plus spill are capped by `backups.spill_max`, one total for the process
([RFC 26 §2.4.6](rfc-26-catalog-backups.md#2.4.6%20Cost%20and%20pacing)). A `FetchRaw`, and a relocation's read of a source, is
admitted only once its caller has reserved its `size` from the budget, and
otherwise waits before it queues, holding no worker, until an `UploadRaw` or a
relocation's put frees staging; reservations are granted in arrival order, so
a copy cannot starve relocation or the reverse. With no spill path nothing
spills, and every reservation waits at the memory budget. A per-copy or
per-owner budget would add up across copies to different folders and
relocation, and bound nothing the process holds.

The limit belongs to the syncer, not to each store: memory runs out for the whole
process, and only a limit set where all the transfers happen adds up to a number
the process can hold.

### 2.3 Backpressure propagates; it does not buffer

When a pool is full, the caller **MUST** wait or be refused. An implementation
**MUST NOT** accept work into an unbounded queue, and **MUST NOT** introduce a
buffer whose size is not configured.

The chain this preserves runs the whole depth of the system:

remote slows → the pool saturates → offload stalls → dirty [extents](rfc-0-data-lifecycle.md#2.1%20Entities) are not released
→ the journal approaches capacity → writes are refused ([RFC 0 §10.1](rfc-0-data-lifecycle.md#10.1%20Capacity%20is%20a%20bound%2C%20not%20a%20target))

Refusing a write is the specified outcome. An unbounded queue at any link replaces
it with unbounded memory growth, and the process dies instead of declining work.

![The backpressure chain from a slowing remote through to a refused write, and the same chain with one unbounded queue inserted, which ends in the process dying instead](img/rfc3-backpressure-chain.svg)

### 2.4 Every transfer terminates, and reports

Every transfer **MUST** complete in bounded time with either success or a failure
reported to its caller. No transfer retries indefinitely.

The syncer retries only `ErrTransient` ([§1.3](#1.3%20Interface)), `ErrThrottled`, which wraps
it, a put's `ErrCorrupt`, and a fetch's `ErrCorrupt` once (below), within a bound
per transfer: **at most four attempts**, the first and three
retries, not counting attempts ended by throttling, which have their own bound
of eight (below; [§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)). Misclassification either way is recoverable, because both
paths end in a report. Each attempt of a put is one call of `attempt`. Inside
it the codec calls `src` once per pass, and the passes per attempt depend on
what the store needs before the first byte ([§3.4](#3.4%20One%20put%20per%20block), [RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)):

| The store needs | Passes per attempt | Per `Upload`, four attempts |
| --- | --- | --- |
| no up-front checksum, and every length declared | one: send | 4 |
| one measuring pass: lengths measured with no checksum or a checksum that combines from parts (CRC32C); or a CRC32C with every length declared | two: measure, send | 8 |
| a non-combinable checksum (MD5), lengths declared or measured | three: plan, checksum the header and bodies, send | 12 |

Each pass reads the offered bytes again, usually from page cache.

**A measured attempt's lengths and checksum outlive a retry, in the codec.**
The measuring passes depend only on the offered bytes, which stay stable until
`Upload` returns ([§3.3](#3.3%20The%20journal%20keeps%20referenced%20bytes%20stable)). So the closure `codec.Store.NewPut` returns keeps what
its first complete measurement found, and each later call of it runs only the
sending pass; a call that ends in `ErrCorrupt` drops it, unless it has already
stored the block, and the next call measures again ([RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)). The syncer holds none of it: it calls `attempt`
again and nothing else. So the table's last column bounds every `Upload`,
throttled attempts included: each of the up to eight throttled attempts adds one
read of `src`, and an `Upload` reads `src` at most twelve times plus one per
throttled attempt, at most 20. On a store that takes no checksum, where the
store compares a digest only after the service stored the body, a call of
`attempt` that stored the block waits for the tries overlapping it and puts the
block again after one of their puts failed with `ErrCorrupt`, or with another
error once its whole body went out, after or
while its own put ran, so a corrupt put seen to land last is never under a
`nil`; one the service applies after the client gave up on it is RFC 4's
delayed duplicate ([RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)). Each such put follows a put that failed and
ended its try, so, the syncer cancelling a try before it starts the next, an
`Upload` adds at most one read of `src` per try cancelled while the next ran:
at most three, within four attempts of at most two passes each in this mode,
so the bound of 20 above still holds. The `Meter` sees that put too:
`Moved` counts it after `Sent`. It is the codec's, not a retry, and takes no
budget token itself; it runs after the try called `Sent`, so the wait and the
put fall under the acknowledgement bound below, and a try that bound fails is
an ordinary retry. A try cancelled before its last check returns the `ctx`'s
error, but one cancelled after it still returns `nil`, so `Upload` **MUST NOT**
take a `nil` from a try it has cancelled ([§1.3](#1.3%20Interface)).

**Retries draw on a budget per store and direction.** Every error retry — an
attempt beyond the first after an `ErrTransient` other than `ErrThrottled`, or
after a put's `ErrCorrupt` — takes a token from its store's bucket for that
direction; every transfer in that direction that succeeds without an error retry
returns a fraction of one ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)). An empty bucket means the failed attempt is
reported, not retried. **A quarter of each bucket is a reserve that only
demand retries may spend** ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)): a background or speculation transfer
whose bucket holds no more than the reserve is reported, not retried. In the get
direction demand is a `Fetch` on a flow that is not background. Every upload is
background work to the scheduler, so in the put direction the reserve is held
for uploads on a flow that is not background — offload, which writers wait on —
against uploads on background flows (relocation, copies, re-homes), which may
not spend it. So a
copying backup's reads on a path that fails one first attempt in ten, or
offload's put retries, cannot spend the tokens a blocked reader's cold fetch
needs, and a fetch failure never drains the put bucket or the reverse — health
is per direction ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)), and so is the budget.

**A throttled retry takes no token, and has its own bound.** `ErrThrottled` is
backpressure, not failure ([§1.3](#1.3%20Interface)): the attempt it ends counts toward neither
the four-attempt bound nor the budget. A transfer instead makes at most
**eight throttled attempts** — attempts ended by throttling: each of the first
seven is retried after its backoff and under the store's lowered throttle limit
(below), and the eighth throttling reply is reported, as `ErrThrottled`. A burst of throttling replies across the 96
puts in flight therefore costs no token and fails no transfer; it lowers the
concurrency, which is what the store asked for. Seven backoffs at the backoff's
5 s ceiling keep a throttled transfer bounded at well under a minute of waiting.

A slow-tail retry and a verification re-get (below) take
no token either: neither follows a failure of the store. With a refill of 0.1 and a fraction `e` of first attempts
failing, the bucket gains about `0.1 × (1 − e)` and loses about `e` per transfer,
so it stays near full while `e` is below about 9% and caps retries near a tenth of the
store's traffic above it. Were slow-tail retries charged, they would add up to
0.05 per transfer at their 5% cap (below), and the bucket would drain once `e`
passed about 4.5% rather than 9%: at `e` = 6% it gains about 0.094 and loses
about 0.11 per transfer, so a bucket of 128 is empty after about 8,000
transfers, leaving the next ordinary `500` on a store the budget was meant to
keep retrying unretried.

Without the budget, a store that fails every request turns each
transfer into its full per-transfer retry bound, and the retries arrive exactly
when the store can least take them. The budget is per store and direction, not
per process, because a failing store would otherwise drain the one bucket and
leave every healthy store's occasional transient failure reported instead of
retried. Each
retry waits a backoff with **full jitter** — a uniform draw between zero and an
exponentially growing ceiling — so transfers that failed together do not retry
together. *(Amended 2026-12-26, the user's choice.)* A verification re-get (below) waits none: a
byte flipped in transit says nothing about the store's load, and the re-get is
bounded at one per fetch transfer.

> decision: slow-tail retries and verification re-gets are outside the retry
> budget. The budget exists to stop retries piling onto a failing store;
> neither kind is a response to failure, and charging them drains a healthy
> store's budget. A verification re-get is bounded at one per fetch transfer.
> A slow-tail retry is bounded at one per transfer **and** at a fixed share of
> the store's transfers in that direction over the last 60 s (below), so a store
> that slows past its usual tail — when most transfers pass a percentile the
> window has not yet caught up with — is sent at most that share more requests,
> not one more per transfer. Charge them, against a refill sized to the measured
> slow-tail rate, if a store is seen answering slow-tail retries more slowly
> than first attempts even within that share.

**A throttled store gets fewer workers, not only a pause.** On `ErrThrottled` the
flow's queue is dispatched nothing new until that transfer's backoff has run,
and the transfer then retries. The store asked to be sent less, so the syncer
also lowers the store's **throttle limit** in that direction — the most workers
it may hold — to half of what it holds, never below one; each transfer that then
completes without throttling raises the limit by one, up to the store's cap.
Holding a flow alone pauses it and then resumes at the same concurrency that
was throttled, so a store that throttles at 40 concurrent requests is sent 40
again after every backoff. Throttling says nothing about the store's health
([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)). Other flows on the store carry on within the limit.

**Bounded time is enforced by throughput, not by a fixed deadline.** A fixed
per-transfer timeout is too short for a maximum-size block on a slow link and far
too long for a connection that has stopped moving. The floor is fixed
([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) at 64 KiB/s over 30 s: below any working link. Alone on its store at the floor, a block
of the largest encoded block, 5,584,937 B at the defaults, takes
5,584,937 ÷ 65,536 ≈ 85 s; the largest block a store accepts, the put limit
([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)), 68,499,497 B, which only a raw copy of a block cut under a target
since lowered reaches, takes 68,499,497 ÷ 65,536 ≈ 1,045 s, about 17.4 minutes.
The floor bounds the store's aggregate, not one transfer (below), so a transfer
that shares its store is not held to it: with *n* transfers in flight and the
aggregate at the floor, one may move at a quarter of the mean, floor ÷ 4*n*, and
fail no test. Its time is then bounded only by **size × 4 × *n* ÷ floor**, with
*n* at most the pool, or the store's cap while another store has work waiting.
At the defaults a lone store may have the whole pool in flight, *n* = 128: about
12.1 hours for the largest encoded block (5,584,937 × 4 × 128 ÷ 65,536 ≈ 43,632 s)
and about 149 hours for the put limit (68,499,497 × 4 × 128 ÷ 65,536 ≈ 535,152 s),
the ceiling. While another store has work waiting its cap, *n* = 96, gives about
9.1 hours (5,584,937 × 4 × 96 ÷ 65,536 ≈ 32,724 s) and about 111 hours
(68,499,497 × 4 × 96 ÷ 65,536 ≈ 401,364 s). Beyond
the time its caller allows, the `ctx` the caller passes ends it
([§1.3](#1.3%20Interface); the engine's, [RFC 8 §6.3](rfc-8-engine.md#6.3%20The%20offload%20pipeline)); the syncer adds no
per-transfer floor, which would fail transfers sharing a link that works.

**The floor is judged on the store's aggregate, per direction.** Thirty-two
workers sharing a 1 MiB/s uplink get 32 KiB/s each; judging each transfer alone
would fail all of them on a link that works. So a transfer below the floor
**MUST** fail on it only when the store's aggregate throughput in that direction,
summed over every transfer to it, is also below the floor over the interval; and
only such a failure counts toward the store's health. Two exceptions, neither
counting toward health unless the aggregate is below the floor too:

- a transfer that moves no byte at all for the interval has stalled, whatever
  the aggregate, and fails;
- **a transfer that trickles fails too.** One moving less than a quarter of its
  store's mean per-transfer rate in that direction — the aggregate divided by the
  transfers in flight — over the interval, while the aggregate is above the
  floor, is a connection gone bad among healthy ones, and fails. Without it, a
  transfer moving a few bytes a second never stalls and never meets the aggregate
  test, and holds its worker for as long as its block takes at that rate.

Transfers that share a link evenly are all near the mean, so the rule punishes
no sharing; a floor of a few bytes per second catches a stalled connection but
not a crawling one, and the aggregate test catches the crawl.

**Time to the first byte is bounded per direction**, since a request can stall
before any byte moves. For a get it is from dispatch to the first encoded byte
received. For a put it is from dispatch to the first byte accepted, and
again from the last byte sent to the acknowledgement: a service that takes
the whole body and then does not answer is stalled as surely as one that never
starts.

**Every bound measures wire bytes, which the transfer reports to a `Meter`.**
The syncer does not see a put's body or a get's encoded bytes: the codec does.
So the syncer passes a `remote.Meter` into every call of `attempt` and every
`Store.Get`. The codec calls its `Moved` with each count of the encoded block's
bytes, header and index included when the transfer carries them, sent to the
store or read from it, and a put's `Sent` once its last byte has been sent; a
codec put again counts in `Moved` after `Sent` (above, [RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)). The
floor, the stall and trickle rules, the first-byte bound, the worker-time
estimate ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)) and `syncer_bytes_total`
([§2.12](#2.12%20What%20the%20syncer%20makes%20observable)) all read these counts. Decoded chunks are not wire bytes: a compressed body yields more
than it moved, and judging the floor on them would let a stalled get pass it.

Only the store's side counts. Time a caller spends not reading a fetched stream is
the caller's, and never trips the floor: a consumer that stops reading is
[§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)'s to handle, by detaching it, not a reason to fail the transfer for every
caller joined to it. A put's `src` is different: the codec calls it inside
`attempt`, where the syncer cannot tell its time from the network's, so the time
a put spends inside `src`, its measuring passes included, counts toward the
floor and the first-byte bound. A `src` therefore **MUST** read only local
bytes: the journal's offered reader, or relocation staging that GC filled before
calling `Upload` ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)). A local read of a block takes milliseconds, far inside
the 10 s bound; a `src` that waited on a remote fetch would instead stall the
put and fail it.

**A fetch retry resumes.** Chunks already yielded were verified and stay
delivered, so a retried fetch asks only for the chunks after the last one it
delivered, as ranges; a whole-block fetch whose header was read resumes the same
way. A reader never sees a chunk twice, and a long fetch that fails near its end
does not transfer its start again.

**A chunk that fails verification is re-got once.** A get's bytes can be flipped
in transit, and a ranged get carries no service checksum that would catch it
([RFC 4 §4.4](rfc-4-remote-tier.md#4.4%20Get%3A%20a%20whole%20block%20or%20one%20range%2C%20exactly)). So when the codec reports a chunk `ErrCorrupt` — its hash did not
match, or a transform's own integrity check refused its body — the fetch **MUST**
get that chunk's range again, once, resuming as above, before it reports
`ErrCorrupt`. The re-get counts toward the four-attempt bound and takes no budget
token. A second failure is the stored bytes, and is reported. A recorded range
the store rejected as past the end, which the codec reports as
`remote.ErrMalformed`, is reported at once: a byte flipped in transit cannot
shorten the stored object.

**A slow tail is retried, not waited out.** A transfer whose first byte is
later than the 90th percentile of the store's first-byte times in that
direction over the last 60 s **SHOULD** be cancelled and retried on a new
connection, within the retry bound, at most once per transfer and without a
budget token (above). Slow-tail retries on a store and direction **MUST NOT**
exceed the larger of one and 5% of the transfers it dispatched over the same
60 s window, so a lone cold read on an idle store, where 5% rounds to zero, still
gets its one retry; past that share a slow transfer is waited out, under the throughput floor and the
first-byte bound like any other.
Sending a second request alongside the first and taking whichever answers
(hedging; Dean and Barroso, *The Tail at Scale*, 2013) cuts tail latency further
at a few percent more requests; it is deferred until a measurement of cold-read
latency asks for it.

**The syncer is the only layer that retries a transfer** ([RFC 4 §4.9](rfc-4-remote-tier.md#4.9%20No%20state%20across%20calls)); the
codec's put once more after an overlapping try's failed put (above) is no
retry: it replaces bytes a failed put may have stored over the block. A streamed
body cannot be rewound by a client that has already sent part of it; only the
syncer, which can call `attempt` again ([§1.3](#1.3%20Interface)), can retry one. That is transport:
the same attempt, the same name, the same bytes. What happens after an
`Upload` reports failure is the engine's, and it is not a retry of the put: the
engine re-offers the content later as a new put attempt under a new name
([RFC 8 §6.6](rfc-8-engine.md#6.6%20A%20block's%20name%20is%20minted%2C%20and%20its%20intent%20recorded%2C%20before%20the%20put)), a decision about content, made with what it knows about the
journal and metadata ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)).

### 2.5 An unknown outcome is not a success

A transfer can end with its outcome genuinely unknown: the request was sent, the
response was lost. The syncer **MUST** resolve that as *not stored* and report it
as a failure.

It happens on every network backend. A put is sent and the service stores the
block, then the connection resets, or the client's timeout fires, before the
response arrives. The block exists and the syncer cannot know it. Equally, the request
may have died on the way out and nothing exists. Both look the same from the
client.

What makes resolving it as a failure safe depends on who retries:

- **A retry within one attempt reuses the name.** `Upload` is one put attempt
  ([§1.3](#1.3%20Interface)): its name was minted for it, and every retry inside it puts that name
  with the same plan and the same bytes. Encoding is deterministic within the
  attempt ([RFC 5 §2.1](rfc-5-transforms.md#2.1%20A%20transform%20acts%20on%20one%20chunk)), so the retry writes the very bytes the lost put may
  have stored, and all three states converge to one object.
- **Anything after the attempt mints a new name.** When `Upload` reports failure,
  the engine re-offers the content later under a freshly minted name
  ([RFC 8 §6.6](rfc-8-engine.md#6.6%20A%20block's%20name%20is%20minted%2C%20and%20its%20intent%20recorded%2C%20before%20the%20put)); a restart does the same. An object the lost put may have
  stored is then an orphan, but not an unfindable one: the attempt recorded a put
  intent for its name before the syncer was called, and GC collects the object
  through that intent once the intent is superseded — the shard record no longer
  names the (node, node epoch) it was written under as primary, never on an
  epoch raise alone ([RFC 10 §2.1](rfc-10-journal-replication.md#2.1%20Terms), [RFC 9 §5](rfc-9-gc.md#5.%20Unrecorded%20objects)).

No name is ever put by two attempts, so no retry can land on top of a block
that GC is deleting, and the syncer needs no idempotence beyond the retries it
makes itself. What an unknown outcome costs is at most one orphan per attempt,
found by its intent, never a listing's guess.

![A put whose response was lost leaves three indistinguishable remote states; a retry within the same attempt, under the same name and bytes, converges all three to one object](img/rfc3-unknown-outcome.svg)

### 2.6 A stored block is observed, never inferred

The syncer **MUST** report a block stored only on the acknowledgement [RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)
defines for the backend in use. None of the following is evidence, and an
implementation **MUST NOT** report a block stored on any of them:

| Not evidence | Why it looks like evidence |
| --- | --- |
| the call returned | it returned from a buffer, not from storage |
| no error was observed | an error that is never delivered is not an absence of error |
| the bytes were all sent | sent is not stored |
| enough time has passed | time is not an acknowledgement |
| a later read succeeded | the read may be served from a cache the write populated |

On every store an acknowledgement means stored, and what counts as one is fixed
per backend by [RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success); there is no setting that declares a store to keep blocks
less safely.

### 2.7 It reports; it does not persist

The syncer **MUST NOT** persist what was stored, residency or health. It returns what
it observed; [RFC 6](rfc-6-block-metadata.md) records it and [RFC 1](rfc-1-journal.md) is told ([RFC 0 §4.3](rfc-0-data-lifecycle.md#4.3%20Reporting)).
A persisted record of its own would be a third record beside block metadata and
the journal, and nothing resolves a three-way disagreement after a crash.

### 2.8 An unhealthy store refuses work

A store's health belongs to the store, and it is kept **per direction**: a store
has a put health and a get health, each **healthy** or **unhealthy**, derived
separately. A store can refuse writes and still serve reads — a quota reached, a
write permission revoked, a bucket made read-only — and a single state would
turn every such write failure into refused reads. A put failure **MUST NOT**
make the store get-unhealthy, and a get failure **MUST NOT** make it
put-unhealthy. Every backend exposes a probe per direction — one bounded round
trip against the store's own namespace, no state ([RFC 4 §4.7](rfc-4-remote-tier.md#4.7%20Health%20is%20one%20probe%20call)) — and the
syncer calls it to decide each direction's state. Every rule below applies to
each direction on its own:

- the syncer **MUST** probe every registered store, in each direction its
  registration probes ([§1.3](#1.3%20Interface)), at a fixed interval, healthy or not and
  whatever its traffic, and **SHOULD** probe that direction at once when a
  transfer in it fails with an error that counts toward health;

  > ponytail: probes run whatever the traffic, so a busy store is probed as
  > often as an idle one: about one probe every 5 s per `ProbeKey` per
  > direction, some half a million requests a month for each, and a put probe
  > writes an object each time. Skip a direction's probe while its transfers
  > succeed, as a successful transfer proves what the probe proves, if a
  > service's request bill or rate limit shows the probes.
- **a direction registered without a probe is judged by its transfers alone.**
  An immutable backup location has no put probe: each probe would add a
  compliance-locked version ([RFC 4 §4.14](rfc-4-remote-tier.md#4.14%20A%20backup%20location%20opens%20in%20one%20of%20two%20modes)). Its put direction turns
  unhealthy by the failure window below, and since no probe can observe its
  recovery, **an unhealthy unprobed direction turns healthy once its
  re-admission backoff has run** (below), so the next transfer tests it. The
  syncer **MUST NOT** call `Health` in a direction its registration does not
  probe;
- stores registered under one `ProbeKey` ([§1.3](#1.3%20Interface)) — the engine gives one key to
  stores that share an endpoint, credential and bucket — **MUST** share one probe
  per direction for detecting an outage. A permission that differs by prefix is
  not seen by the shared probe, and is caught by the failure window below. The
  syncer runs at most one probe per `ProbeKey` and direction at a time, a
  store's own re-admission probe included, and the engine registers every store
  opened from one store configuration under one non-zero key, so the client the
  stores share carries at most two, which its limit counts ([RFC 4 §4.10](rfc-4-remote-tier.md#4.10%20The%20connection%20pool%20is%20derived%20from%20its%20callers));
- two consecutive failed probes make the direction unhealthy, and two
  consecutive successful ones make it healthy again, once its re-admission
  backoff has run and except as the failure window below restricts. After a
  failed probe, and after a first success while unhealthy, the syncer probes
  again at once rather than waiting an interval, so one spurious result costs a
  round trip, not an interval, and a dead or recovered store is still seen
  within [§8.5](#8.5%20Performance%20targets)'s bounds. At most two shared
  probes in a row start this way: after them the next waits an interval, so a
  store alternating pass and fail is not probed back to back, and such a flap
  can put a pair's second probe an interval later;
- a direction also turns unhealthy when every transfer in it over a stated
  window ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) failed with an error that counts toward health ([§1.3](#1.3%20Interface)),
  although its probe passed — a store that answers the probe but refuses puts
  after a permission change on its prefix. This window is also the only thing
  that turns an unprobed direction unhealthy. `ErrNotFound` and a material error
  say something about one block or its material, `ErrThrottled` asks for less
  traffic ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)), a floor trip counts only when the store's aggregate is
  below the floor ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)), and a local error is about this host; none of
  them counts;
- **a direction made unhealthy by the failure window recovers only on evidence
  about that store in that direction:** a probe of that direction against the
  store's own namespace. The shared probe passed the whole
  time the window was failing, so its passing again proves nothing; letting it
  clear the state would flap the store between unhealthy and healthy once per
  interval. Such a store is retried once per re-admission backoff, by its own
  probe, rather than continuously, and never latched;
- **one backoff gates every re-admission.** Each direction keeps a count *n*,
  which starts at one. A direction that turns unhealthy is re-admitted — by two
  passing probes, or for an unprobed direction by the backoff running out — no
  sooner than its **re-admission backoff** after it turned: the probe interval
  × 2^(*n*−1), at most 15 minutes ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)). *n* rises by one each time the
  direction turns unhealthy within 60 s of its last re-admission, or turns
  unhealthy with `ErrDenied` of any cause. While *n* is above one, a re-admitted
  direction's first transfer that fails with `ErrDenied` turns it unhealthy at
  once, without waiting for the failure window. *n* returns to one once a
  try in that direction, started since its last re-admission,
  succeeds *(narrowed 2026-12-23, after the user's acceptance)*; a probe does not reset it, since a probe
  may pass throughout. One rule covers a probe that flaps and a failure the
  probe cannot see — a policy denying the block prefix, a proxy refusing the
  body size, a path that resets every maximum-size body while the small probe
  passes, a backup folder whose prefix is denied while the location-level
  health object its probe reads is not ([RFC 4 §4.7](rfc-4-remote-tier.md#4.7%20Health%20is%20one%20probe%20call)): each re-admission fails
  again soon, so each waits twice as long as the last. The cap keeps it a
  backoff, not a latch: an operator's fix is seen within 15 minutes, at the cost
  of the transfers dispatched before the first failure returns, once per
  backoff;

  > decision: a direction that keeps failing is re-tried at most every 15
  > minutes, never given up on. Giving up would latch, which [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) forbids,
  > and a quota freed or a policy fixed would go unseen. The cost at the cap is
  > one round of refused transfers per store and direction every 15 minutes.
  > Lower the cap if operators report waiting on it after a fix; raise it if a
  > failing store's re-admissions show up in a service's request bill or audit
  > log.
- an unhealthy direction **MUST** keep being probed, where its registration
  probes it, and otherwise turns healthy once its backoff has run (above). Once
  transfers stop, the probe or the backoff is the only thing that can observe
  recovery, so without them unhealthy would be a latch (below). One exception:
  a store the failure window made unhealthy gets no own probe while its key's
  shared probe fails and a check of another store under the key confirms it,
  since its own probe would fail too; the shared probe and its check keep
  running, so the pause ends at the next pass, at a failure no check confirms,
  or once throttled answers that hand the probe on span the failure window,
  since a throttled answer says nothing of the key. While the called store is
  unhealthy the check rotates across the other stores, so one whose own probes
  keep failing cannot confirm every failure. The pause can still last for as
  long as stores keep turning healthy and failing again in step, each
  confirming the other's failure, or as stores keep leaving and registering
  again, so no store is re-admitted *(amended 2027-01-01)*;
- a probe **MUST** be bounded in time like any call, and one that does not
  return within its bound is a failed probe. A hung probe that left the store
  healthy would keep sending traffic to a dead store;
- **a store's drift condition makes its put direction unhealthy.** Each
  process's GC raises the condition from the namespace's `Recheck` record when
  a `Recheck` found a service setting drifted — versioning, object lock, a
  lifecycle rule — and clears it once the record holds a later pass
  ([RFC 9 §7.5](rfc-9-gc.md#7.5%20Service%20settings%20are%20rechecked%20on%20their%20own%20period), [RFC 4 §4.11](rfc-4-remote-tier.md#4.11%20A%20store%20checks%20its%20service%20before%20it%20opens)), through `SetDrift` ([§1.3](#1.3%20Interface)). While it stands the syncer **MUST** treat the
  put direction as unhealthy whatever its probes say, since a put into a drifted
  store may be expired or kept as a version nothing deletes; the get direction
  is untouched, and no probe clears it. Its cause is `ErrDrift`.

**Each unhealthy direction has a cause, and the syncer reports it.** A direction
turned unhealthy keeps the error class that turned it: `ErrDenied` with its
cause — `quota` when the service says it is full, `size` when a body limit
refused a block put, `access` otherwise
([RFC 4 §4.8](rfc-4-remote-tier.md#4.8%20Errors%20are%20a%20closed%20set)) — `ErrTransient` for an unreachable or stalled store,
`ErrCorrupt` for puts that keep failing in transit, or `ErrDrift`. Where the
outcomes that turned it differ, the latest one counted decides. A direction the
shared probe turned during an outage, and that a probe of the store's own
namespace then finds failing, takes that probe's error as its cause, keeping *n*
and its backoff, so a quota refusal found after an outage reports quota.
`Flow.Health(d)`
returns nil while `d` is healthy and otherwise an error naming the store and
wrapping that cause, a cause of no class a direction can be unhealthy with (a get probe's
`ErrNotFound`, an `ErrInvalid`), or one that also matches `ErrNotFound` or `ErrInvalid`, as
`ErrTransient` with its text kept;
`Flow.Healthy(d)` is `Flow.Health(d) == nil`. The engine
needs the cause, not only the state: a put direction refused for quota is a
store that is full, and writes waiting on it answer as out of space, while one
that is unreachable is an outage writes wait out ([RFC 8 §10.2](rfc-8-engine.md#10.2%20A%20capacity%20refusal%20comes%20back%20here)). A bare
healthy flag forces one answer for both.

**An unhealthy direction refuses work.** `Upload` to a put-unhealthy store, and
`Fetch` or `Prefetch` from a get-unhealthy one, **MUST** fail at once, before
taking a worker and without calling the backend. A put-unhealthy store still
serves fetches. A demand or background call that another flow's close cut is not a new call
once it is served: the fetch it was cut from had its get in the store, or an earlier close
already served the call. It replaces a get the store was already serving, which a turn does not
cancel, and goes on as that get would have ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)). The pass holds for the whole rest of
that call, every run however split and through later failures. Past the chunks the cut run
wanted, that rest can be gets the closed fetch would not have made, one at a time for each caller
the close cut. A call cut from a fetch still queued and not served is judged as any call and
refused at once, as that fetch would have been at its dispatch, even when a served caller joined
to that fetch would have taken it past health. A guess's refetch is a new guess,
refused as any guess is *(amended 2026-12-30)*.
Retrying a request the syncer already knows will fail spends a worker, a round
trip and a timeout to learn nothing, and a pool full of such retries stalls every
flow on every other store. The refusal is cheap and certain; the probe, not the
traffic, is what finds out when the store is back.

**Health is probed, never stored as a flag.** Neither a store's health nor a
share's ([RFC 8 §11.1](rfc-8-engine.md#11.1%20Health%20is%20derived%20from%20recent%20outcomes%2C%20offload%20included)) **MUST** be a "remote is down" flag that stops attempts until
something clears it. Once attempts stop, none can succeed, so nothing ever sees
the remote come back, and a five-minute outage becomes permanent.

![A latched flag suppresses the attempts that would observe the recovery, so it is never cleared; a probe that runs whether or not transfers do observes the recovery, and one success makes the store healthy again](img/rfc3-health-latch.svg)

A transfer already running when the store turns unhealthy is not cancelled for
that reason. It succeeds or fails on its own, within [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)'s bound. What can
cancel a running put is its `ctx`, the throughput floor or the slow-tail rule
([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)); a put cancelled mid-flight is an unknown outcome ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)).

`Flow.Healthy(d)` reports the current state of the flow's store in direction
`d`. It reads memory and never calls the backend, so a caller can check it
before doing work that would end in a refused upload — the engine skips carving
and packing an offload for a store that is put-unhealthy
([RFC 8 §11.1](rfc-8-engine.md#11.1%20Health%20is%20derived%20from%20recent%20outcomes%2C%20offload%20included)). The state is re-derived from the next probe, so it is not
persisted ([§2.7](#2.7%20It%20reports%3B%20it%20does%20not%20persist)).

Only the flows on that store are affected — with one flow per share, only that
store's shares. For them:

- while get-unhealthy, a read that needs the store fails at once;
- while put-unhealthy, reads carry on, and a write still lands in the journal
  and is refused once the journal fills ([RFC 0 §10.1](rfc-0-data-lifecycle.md#10.1%20Capacity%20is%20a%20bound%2C%20not%20a%20target)), so an outage shorter
  than the journal's headroom costs writers nothing.

Every other flow carries on.

#### What an unhealthy store logs

It **MUST** be obvious from the logs, and logging it **MUST NOT** cost in
proportion to the traffic it refuses. So the syncer logs the store, not the calls:

| When | Level | One line carrying |
| --- | --- | --- |
| the store turns unhealthy | error | the store's name, the probe's error, the last transfer error, the re-admission backoff |
| the store turns healthy | info | the store's name, how long it was unhealthy, how many calls were refused in total |

Nothing else about it is logged at info or above: not each failed probe, not each
refused call. Counts are counters, incremented without formatting anything, and
read only when a line is written; while the outage lasts, `syncer_refused_total`
and the health series of [§2.12](#2.12%20What%20the%20syncer%20makes%20observable) show it. The volume is two lines per outage,
whatever the load and however long it lasts.

Each line also names the direction; a store unhealthy in both logs two outages.

A refused call returns an error that names the store and wraps the direction's
cause, so the caller can tell an unhealthy store from a failed transfer without
logging its own diagnosis. A caller **SHOULD** log such an error at debug at
most: the syncer's lines are the record of the outage.

### 2.9 Workers are shared fairly across flows

One pool serves every flow ([§1.3](#1.3%20Interface)), so the order in which waiting transfers
get a worker decides whether one flow can starve another. Arrival order cannot
be used: a flow with a backlog of a million uploads would put every other
flow's read behind all of them. Neither can a pool per flow, whose total grows
with the number of flows and breaks [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound).

The design is taken rather than invented: **Deficit Round Robin** (DRR;
Shreedhar and Varghese, SIGCOMM 1995) for turns, with per-flow queues, a
borrowing cap and refusal of a full queue as in API-server priority-and-fairness
admission control, which solves the same problem: one shared concurrency pool,
many flows, none allowed to starve another. A flow is whatever the caller wants
kept apart.

Each half runs its own scheduler over its own pool:

- **Classes first, then fairness within a class.** Every transfer has one of
  three classes: **demand** (`Fetch` on a flow that is not background: a reader is
  blocked), **background** (every `Upload`, which is offload or relocation, and
  `Fetch` on a background flow, which is relocation's reads), and
  **speculation** (`Prefetch`). When a worker frees, the scheduler serves the
  highest class with work waiting — demand, then background, then speculation —
  and applies the rounds below only among that class's flows. The uploader holds
  only background work, so for it the classes change nothing. A reader never
  waits behind offload or a guess, whichever flow issued them; fairness decides
  only among equals.
- **One queue per flow and class.** A transfer waits in its flow's queue for its
  class, never in a global one.
- **Turns are in worker-time, not requests or bytes.** What a flow takes from
  the others is the time it holds workers, and on one store a slow transfer holds
  a worker as long as several fast ones. When a worker frees, the scheduler
  visits the next flow with work waiting, adds a **quantum** to that flow's
  **deficit**, and dispatches from the head of its queue while the head's charge
  fits within the deficit, subtracting each one's charge. A transfer is charged
  at dispatch an **estimate** — its encoded size divided by its store's recent
  per-worker throughput in that direction — and when it ends, the difference
  between the worker-time it actually held and the estimate is subtracted from
  or returned to its flow's deficit. The size is the `size` an upload declares,
  the sum of a fetch's `want` ranges' lengths, and for a whole-block fetch the
  largest encoded block ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)). A flow whose queue empties drops any credit at
  once, and has its debt reset to zero after its running transfers' corrections:
  credit kept while a transfer ran would let a flow that refills before each one
  ends gain a quantum a turn, and spend it as several transfers in one turn. A flow sending large blocks
  therefore gets no more worker-time than one sending small ones, and a flow
  whose transfers run slow pays for the workers they hold.
- **The quantum is at least the estimate of the largest encoded block** on the
  slowest store with work waiting, so every flow with work waiting dispatches at
  least once per round, but for a head whose charge an estimate rising during the
  round lifts past the quantum that round holds ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) *(added 2026-12-15, after
  the user's acceptance)*. Each dispatch costs O(1), except when every flow of a
  class is in debt past the 63-round cap of the scheduler's debt wheel, when one
  `Next` takes ⌈*r* / 63⌉ steps for a debt of *r* rounds; and except when a
  store's estimate rises during a round past the quantum that round holds
  ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)), when one `Next` can give each of the store's flows still to take
  a turn in that round a turn that dispatches nothing, once for each round in which the estimate
  outgrows the quantum it holds. *(Second exception added 2026-12-15, after the user's
  acceptance.)*
- **Two levels: stores, then flows.** The scheduler first picks a store, by the
  same round robin over stores with work waiting, then a flow on that store.
  Without the store level, eight shares on one slow store hold eight flows' caps
  between them — the whole pool — and the flows on a healthy store starve.
- **No dispatch gives a store, or a flow, more than a fixed cap of the pool's workers
  while another has work waiting in the class being served**, stated as a fraction of
  the pool. Fair turns only
  decide who gets the *next* free worker: without the cap, a flow or a store that is
  slow but healthy can hold every worker for as long as its puts take, and no
  turn comes round. The cap is not a reservation, and it binds only where there
  is someone to leave room for: the per-store cap applies only while another
  store has work waiting in the class being served, and the per-flow cap only while another
  flow on the same store does. A store held at its throttle limit, below its
  cap, does not count as waiting, so another store may pass its cap beside it.
  Nor does a flow parked in debt, waiting out the rounds its overrun owes, nor
  one whose head waits out a throttled try's backoff, a flow dispatched
  nothing new until that backoff has run ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)): neither could
  take a freed worker before then, so the per-flow cap does not hold another
  flow back for it, and the worker goes to the flow that can use it. *(added 2026-12-17, after the user's acceptance)*
  A store or flow that merely holds a worker, with
  nothing queued, needs no room left for it: a cap that bound for it would idle
  a quarter of the pool beside one long transfer. A store merely configured,
  such as an idle backup's block folder, leaves no room it would not use. So an
  install with one busy store and one busy share uses the whole pool, as
  [§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed) needs to fill the link; a flow or store that arrives while another
  holds every worker gets the next free one by the round robin, and the cap
  binds from then on. No worker sits idle waiting for a flow that has no work.
- **A throttled store holds no more than its throttle limit** ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)), which
  is never above its cap.
- **No store holding a worker gets another beyond its fair share while another store with work
  waiting in that class holds none.** A store's fair share is the pool divided by the number of
  stores holding or waiting for workers. The cap alone lets one slow store keep
  three quarters of the pool while a second store's reads wait for the last
  quarter to drain; this rule gives the starved store the next free worker.
- **Each queue has a fixed length, and the half has one waiter bound shared by
  every flow.** The waiter bound counts queued transfers
  ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)), so a thousand flows cannot hold a thousand queues' worth of
  waiters. A call that finds its flow's queue full **MUST** be refused. A
  transfer moved between queues by a join, or a background read moved back once no demand that joined it waits, or a demand or
  background read fetched again after another flow's close ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)), is not a call: it may pass a queue's
  length, and only the next call there is refused, save after the last, which no queue length counts though its flow's cap of joined callers does; the last also passes the waiter bound below, as S20 allows, and is never
  displaced or evicted once queued *(amended 2026-12-30)*; a guess moved back is admitted again, and its queue may refuse it ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)). **A
  call that finds the half at its waiter bound is refused only if its own flow
  holds at least its fair share of the bound** — the bound divided by the number
  of flows holding waiters, this one included. Otherwise a queued transfer of
  the same class or a lower one is refused in its place (`displaced`), from
  the flow holding the most waiters that holds one, the lowest class first and
  the youngest within it, and the call takes its slot.
  If no other flow at or above its share holds a queued transfer of the call's
  class or a lower one, the call is refused. A
  shared bound with no share in it lets two busy flows fill it and refuse a
  third flow's first call. Above both rules, a demand that would be refused
  evicts the **youngest queued speculative** entry, of any flow, and takes its
  place; that entry's caller gets a refusal, as a speculative caller can
  ([§4.4](#4.4%20Speculation%20does%20not%20delay%20demand)). Only when no speculation that may be evicted is queued is a demand refused.
  *(Amended 2026-12-17, after the user's acceptance.)* Both rules pass over
  two kinds of transfer: one queued again after a throttling reply ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)),
  which was admitted once; and one that another caller has joined ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)),
  whose joined callers would be refused with it. A call that joins displaces
  and evicts nothing, as the amendment below says.
  *(Amended 2026-12-26, the user's choice.)* A joined caller is not a waiter
  under the bound: each flow holds at most a queue length of joined callers
  per class, save the refetches below, and a join past that is refused as `queue_full`. So one flow's
  joins never cause another flow's call to be refused as `waiters_full`, save once a
  close turns them into refetches ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)): each is then a waiter past the bound, counted,
  while queued, as one of its flow's joined callers, past the queue length of them if need be, and outside its flow's share, so at a full bound it can leave a later call nothing to displace *(amended 2026-12-30)*. A
  transfer whose first join found it queued holds no waiter from then on, unless
  it is a guess that goes back to its own class ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)), where it is a waiter again and its starter is
  counted by it. Otherwise its starter waits as its caller, counted by neither. So the half's joined
  callers are bounded by its flows times the queue length per class, outside
  the waiter bound; like a queue, they bound bookkeeping, not memory. Waiting
  outside the queue would be an unbounded queue under another name
  ([§2.3](#2.3%20Backpressure%20propagates%3B%20it%20does%20not%20buffer)). The refusal travels back to whoever opened the flow — for a share's
  flow, that share's journal — and no other flow's work is refused because of
  it, speculation evicted for demand aside.
- **A waiting transfer leaves its queue when its `ctx` ends**, and a transfer to
  an unhealthy direction of a store never enters one, save the rest of a call a close cut,
  once served ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) *(amended 2027-01-01)*.

A *round* gives one turn to each store with work waiting in the class, and each
store's turn to one of its flows in turn. A transfer at the head of its flow's queue is therefore dispatched within
one round of its class — at most one turn for each other flow with work waiting
in it — unless its own flow is at its cap, its store at its cap or throttle limit,
or a higher class has work waiting.

**How long an offload upload can wait.** The uploader serves only background
work, so nothing outranks an upload. An upload with *k* transfers ahead of it in
its flow's queue waits for at most about ⌈*k* ÷ the flow's cap⌉ + 1 of its
flow's turns, and a worker frees no later than the longest transfer the
throughput floor allows ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)), plus its retries within the budget. Alone on its
store at the floor that is about 85 s for an offload block, at most the largest
encoded block (5,584,937 B ÷ 64 KiB/s), and about 17.4 minutes for a raw copy,
at most the put limit (68,499,497 B ÷ 64 KiB/s), alone on its store while offload
runs on another: the ceiling whenever raw copies of blocks cut under a higher
target run beside offload.
Sharing its store, a transfer is bounded only by size × 4 × the transfers in
flight on the store ÷ the floor, hours at the defaults ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) gives the
figures), and past the wait
its caller allows its `ctx` ends it. That ceiling is
far above what a working link produces, and the engine bounds the wait further
with the `ctx` it passes ([RFC 8 §6.3](rfc-8-engine.md#6.3%20The%20offload%20pipeline)); `queue_wait_seconds` shows where in
between a deployment sits ([§2.12](#2.12%20What%20the%20syncer%20makes%20observable)). Background fetches, in the fetcher, can
wait as long as demand keeps the pool busy: relocation is deferrable, and a
reader is not.

![One DRR round with a 5 MiB quantum: a flow of 4 MiB blocks sends one and carries 1 MiB over, a flow of 1 MiB blocks sends five, a flow with one 5 MiB block sends it; below, the cap skipping a flow that already holds six of eight workers on a slow store](img/rfc3-drr-round.svg)

*The figure counts in bytes, which is what worker-time reduces to among flows of
one store whose transfers run at the store's usual rate, and rounds the largest
block to 5 MiB; at the defaults it is about 5.33 MiB.*

All flows have equal weight. Weighting one flow over another is DRR's
per-flow quantum and needs no other change; it is left out until an operator
needs it.

### 2.10 Two settings, and everything else fixed

The syncer exposes exactly two settings, both process-wide:

| Setting | Sizes | Default |
| --- | --- | --- |
| `upload_workers` | the uploader's pool | proposal: 128 |
| `fetch_workers` | the fetcher's pool | proposal: 128 |

Once the node passes the syncer its transfers pool's size, unset counts are
reduced in equal proportion to fit that pool, at least eight each, and counts set
explicitly that do not fit are refused at start (RFC 24 §7.2). Until then neither
is reduced nor refused ([§1.3](#1.3%20Interface), "What lands with its first caller").

Neither default follows the CPU count. A transfer spends its time waiting on the
network, so the count that keeps a link busy follows latency and bandwidth: by
Little's law, workers ≈ throughput × time per transfer ÷ block size. A request
for a block of the 4 MiB default block target ([RFC 2 §5.2](rfc-2-carver.md#5.2%20Packing%20rules)) is bound by latency,
not bandwidth, so it still takes about 200 ms: each worker moves about 20 MiB/s,
and about 2.5 GiB/s, beyond most links, needs 128 workers. Smaller blocks
need more workers for the same throughput, and more pool memory with them, but
no more per worker: a worker holds a chunk, not a block ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)).
Deriving it from cores would also scale memory with cores, and give a small VM
on a fast link too few.

Each is a memory budget as much as a concurrency limit ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)), and the
documentation of each **MUST** state the memory it implies per worker,
`Max + MaxDecodeLen(Max) + header cap` in both directions ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)), at the
default `Max` and at the ceiling `Max`. Both are fixed for the life of the process ([§2.11](#2.11%20Pool%20sizes%20are%20measured%20once%2C%20by%20a%20tool)).

Everything else the syncer needs is derived or fixed, and **MUST NOT** be a
setting:

| Value | Is | Because |
| --- | --- | --- |
| DRR quantum | the worker-time estimate of the largest encoded block on the slowest store with work waiting ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound), [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)); each store's round holds the quantum it first used, so every flow in a round is credited the same, and a head whose charge an estimate rising during the round lifts past that quantum waits one more round for each round in which the estimate outgrows the quantum it holds *(added 2026-12-15, after the user's acceptance)* | [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) needs it to be at least that, and nothing is gained above it |
| per-store and per-flow cap | three quarters of the pool, rounded down, at least one worker; with a pool of more than one, at most the pool less one. The per-store cap applies only while another store has work waiting in the class being served, the per-flow cap only while another flow on the store has; a store held at its throttle limit, below its cap, does not count as waiting, nor does a flow parked in debt or whose head waits out a throttled try's backoff *(added 2026-12-17, after the user's acceptance)* ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)) | leaves a quarter for every other busy flow and store, and lets a lone busy flow on a lone busy store use the whole pool the link needs |
| throttle limit | per store and direction; starts at the cap, halves (not below one) on each throttling response, rises by one per transfer completed without one, up to the cap | a throttled store is sent fewer requests at once, not the same number later ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |
| detached-buffer cap | the fetch pool's size | bounds [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)'s detached term at one per worker, a leaver's chunk aside |
| per-flow queue length | four times the pool, per class; also each flow's joined callers per class *(amended 2026-12-26)*, save a close's refetches *(amended 2026-12-30)* | a waiting transfer holds a reference, not bytes ([§3.2](#3.2%20It%20holds%20a%20reference%2C%20not%20a%20copy)), and a joined caller holds none, so the length bounds bookkeeping, not memory |
| waiter bound | eight times the pool per half, queued transfers, shared by every flow, each flow entitled to an equal share of it ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)); a close's refetches pass it (S20) *(amended 2026-12-30)* | bounds bookkeeping whatever the number of flows; memory for detached callers has the detached-buffer cap |
| class order | demand, then background, then speculation | [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) |
| header cap | fixed header fields, one index entry per chunk at the format's chunk-count cap, and one census entry per transform stage at its longest: the largest header the codec writes | [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound); a constant of the block format version ([RFC 2 §5](rfc-2-carver.md#5.%20The%20block%20assembler), P4) |
| probe interval | 5 s per direction, healthy or not, whatever the traffic | about one interval: two consecutive failed probes, the second at once, are unhealthy; two consecutive successes, the second at once, are healthy ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) |
| re-admission backoff | the probe interval × 2^(*n*−1), at most 15 min, per store and direction; *n* starts at one, rises when the direction turns unhealthy within 60 s of its re-admission or with `ErrDenied`, and returns to one when a try in that direction, started since its last re-admission, succeeds *(narrowed 2026-12-23, after the user's acceptance)* | a direction that keeps failing is re-admitted ever more rarely, never latched; an unprobed direction turns healthy when it runs out ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) |
| failure window | 30 s | a direction whose every transfer failed for this long, with its probe passing or with no probe, turns unhealthy, and recovers only on its own evidence ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) |
| throughput floor | 64 KiB/s over 30 s, judged on the store's aggregate per direction; a transfer moving no byte for 30 s, or under a quarter of its store's mean per-transfer rate over 30 s, fails regardless | [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) |
| first-byte bound | 10 s: to the first encoded byte of a get; to the first byte accepted of a put, and from its last byte sent to the acknowledgement | [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) |
| small-call bound | 30 s per `Small` attempt, for its one request or its one read-then-write pair | a small-object call, whose wire bytes no floor can see, holds a worker for at most this long per attempt ([§1.3](#1.3%20Interface)) |
| small-body cap | 256 KiB per `Small` body, in either direction; progress batches and listing pages are sized to fit | at 32 KiB/s, a working link's share for one of 32 transfers on 1 MiB/s ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)), a capped body takes 8 s, so with the first-byte bound one attempt fits the small-call bound ([§1.3](#1.3%20Interface)) |
| detach bound | 5 s holding a chunk, another caller of the fetch waiting on it *(amended 2027-01-01)* | a joined caller that falls behind is detached ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)) |
| preemption grace | two ticks of the one-second floor watchdog holding a chunk a demand waits behind, a second or two, or the first tick once the chunk is held past the detach bound *(amended 2026-12-30)* | a speculative caller that holds a demand back is detached, one that merely runs second is not ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)) |
| retry bound | four attempts per transfer: the first and three retries; attempts ended by `ErrThrottled` count apart, up to eight per transfer, and take no token | [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) |
| retry budget | a bucket per store and direction holding that half's pool size in tokens, a quarter of it a reserve only demand retries may spend (offload's puts, in the put direction); an error retry in that direction takes one, a transfer in it that succeeds without an error retry returns 0.1; throttled retries, slow-tail retries and verification re-gets take none | stays full below about 9% failed first attempts, keeps retries near a tenth of a store's traffic when it fails everything, one failing store or direction cannot spend another's, and background retries cannot spend a reader's ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |
| slow-tail retry | at most one per transfer, on a first byte later than the 90th percentile of the store's first-byte times in that direction over the last 60 s, and at most the larger of one and 5% of the store's transfers in that direction over the same window | a store slowing past its usual tail is sent at most 5% more requests, not one more per transfer ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |
| verification re-get | one per fetch transfer, of the chunk that failed verification | [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) |
| retry backoff | full jitter: uniform in [0, min(5 s, 100 ms × 2^attempt)] | transfers that failed together do not retry together ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |

> decision: the time and rate values above — probe interval, failure
> window, throughput floor, first-byte and detach bounds, the re-admission and
> retry backoffs, the small-call bound and the small-body cap — and the counts and ratios — the three-quarter cap, the queue and
> waiter multiples, four attempts, eight throttled attempts, the 0.1 refund,
> the quarter reserve, the 90th percentile, the 5% slow-tail share and its 60 s
> window — were
> chosen from round-trip arithmetic for a 4 MiB block on a working link, not
> measured on a service. Each is fixed because a store or link it is wrong for
> is a bug to fix here, not a knob to hand an operator. What would move them: a
> healthy store's p99.9 first byte or stall under B5 nearing the first-byte
> bound or the floor (raise the bound); a measured outage seen later than one
> probe interval plus the bounds of [§8.5](#8.5%20Performance%20targets), or a flap the re-admission backoff lets
> through, in the fault runs of [§8.3](#8.3%20Faults%20and%20outside%20interference) (shorten or lengthen the interval, or
> the 60 s that counts a re-trip as a flap); B3's
> queue wait above one round (revisit the cap and multiples); the scripted
> all-failing and partly failing runs of S21 spending the budget below a 9% failure rate (revisit
> the refund and the bound). The small-call bound and the small-body cap move
> together: a working link whose per-transfer share falls below 32 KiB/s, or a
> body that must exceed 256 KiB, fails every attempt of a capped `Small` call, and
> means lowering the cap or raising the bound, never one alone.

Each fixed value becomes a setting only when a measurement shows the fixed value
is wrong for a workload an operator can name. A setting nobody can reason about
is tuned by trial, and a wrong value shows up as a stall with no stated cause.

Read-ahead depth, pre-warm pacing and when to offload are policy and belong to
[RFC 8](rfc-8-engine.md), not here. Chunk and block sizes belong to [RFC 2](rfc-2-carver.md).

### 2.11 Pool sizes are measured once, by a tool

The pools do not adapt at runtime. Until an operator needs pool sizes past the
defaults, the tool is not built ([§1.3](#1.3%20Interface), "What lands with its first caller"),
and the pools run at [§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)'s defaults. Once built, it measures a store and prints the two settings; the operator writes them
into the configuration, and they hold for the life of the process ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)).
A number printed once can be checked against a real bucket. A controller that
resizes the pool while serving can only be judged by watching it, and its worst
failure — a pool that shrinks during a slowdown — looks like a slow network from
outside.

The tool measures pure transfer: puts and gets of blocks the size of the largest
encoded block, at rising concurrency, against its own instance of the store under
a scratch prefix no share uses ([RFC 4 §4.2](rfc-4-remote-tier.md#4.2%20Names%20in%2C%20locations%20kept%20inside)), deleting what it wrote. It prints
the pool sizes and the memory each implies ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)). Its result describes this
host, this link and this time of day, and nothing re-runs it automatically. How
it runs is the tool's own documentation, not this document's. It does not see
the transforms' CPU cost; where the chain cannot keep up with the printed pool,
the pool is larger than the process can use, and only memory is wasted.

### 2.12 What the syncer makes observable

The syncer keeps counters, as [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)'s log lines already require, and returns
them from a `Stats` call on the syncer. Each counter **MUST** be read atomically; the counters are
not read together, so across fields they can disagree while calls move: a call being dispatched
may show in neither a store's busy count nor its queue depth. A reader that needs two counters to
agree reads them where the syncer moves them together, not from one `Stats` call, with one
exception: a store's queue depth and waiters, per class, are summed from its flows' in the same
`Stats` call, so they always equal the sum over the flows reported beside them. It depends on no
metrics library ([§1.4](#1.4%20It%20is%20testable%20on%20its%20own)); the engine exports the snapshot. Taking a snapshot **MUST NOT** take a lock a dispatch
needs, and its cost **MUST NOT** grow with the number of transfers in flight.

Metric names are shown without the deployment's prefix. Every metric is labelled with `half` (`upload` or `fetch`) and `store`; the half
is also the direction the health metrics describe. Queue metrics also carry
`class` (`demand`, `background` or `speculation`, [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)). The queue
metrics are `syncer_queue_depth`, `syncer_waiters` and `syncer_queue_wait_seconds`; no counter
is one, so `syncer_refused_total` is labelled by `reason` alone, with no `class`. Queue
gauges (`syncer_queue_depth`, `syncer_waiters`) are also reported per flow, which
the engine exports by share under RFC 25's worst-n rule; the syncer knows a flow
by its id, and the engine replaces it with the share when it exports
([§1.3](#1.3%20Interface)). The queue histogram is reported summed
only. The syncer reports each queue gauge summed over all flows too, so the
total needs no query across series and survives the engine capping how many
shares it exports one by one. Each bound a gauge below is read against is exported under
that gauge's name with `_limit`, labelled `half` alone ([RFC 25 §2.2](rfc-25-observability.md#2.2%20Units)): the waiter bound, eight times
`syncer_workers`; the detached-buffer cap, equal to it; the throttle limit's cap, §2.10's
per-store cap, three quarters of it rounded down, at least one and, with a pool of more than
one, at most the pool less one; and the bound on bytes in flight, `syncer_workers` times the
per-worker figure of [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound), which depends on `Max` and so cannot be derived from
`syncer_workers`. `syncer_workers` and `syncer_detached_buffers` are also labelled `half` alone, since no
store owns the pool or the detached-buffer cap. The throttle limit is exported as `syncer_throttle_window`, so its cap is
`syncer_throttle_window_limit`. The syncer
**MUST** make every metric below observable:

**Pools** — is the syncer the limit?

| Metric | Type | Answers |
| --- | --- | --- |
| `syncer_workers` | gauge | the pool size ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) |
| `syncer_workers_busy` | gauge | workers transferring. A full pool while throughput is low means the store is slow; a pool that is not full while writes back up means the limit is upstream ([§7.4](#7.4%20Benchmarks)) |
| `syncer_inflight_bytes` | gauge | bytes held by transfers in flight, against the bound of [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound) |
| `syncer_inflight_bytes_limit` | gauge | that bound: `syncer_workers` times the per-worker figure ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)) |
| `syncer_queue_depth` | gauge | transfers waiting, per flow and in total ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)) |
| `syncer_queue_wait_seconds` | histogram | time from call to dispatch; a flow whose wait exceeds one round is being starved (S18) |
| `syncer_refused_total` | counter | calls refused, labelled `reason` = `unhealthy`, `queue_full`, `waiters_full`, `displaced` (a queued transfer refused for a flow below its share of the waiter bound), `evicted` (speculation evicted for a demand) or `closed` |
| `syncer_detached_buffers` | gauge | chunk buffers held by detached callers, against the detached-buffer cap ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)) |
| `syncer_detached_buffers_limit` | gauge | the detached-buffer cap ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) |
| `syncer_waiters` | gauge | queued transfers no join converted, joined callers, and the starter of each transfer a join converted, queued or running, counted outside both; only the first count against the half's waiter bound, and joined callers against their flow's cap ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)) |
| `syncer_waiters_limit` | gauge | the half's waiter bound ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) |

**Transfers** — what moved, and how it ended?

| Metric | Type | Answers |
| --- | --- | --- |
| `syncer_transfers_total` | counter | transfers ended, labelled `outcome` = `ok`, `failed` or `unknown` ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)) |
| `syncer_bytes_total` | counter | encoded bytes transferred, as the transfer's `Meter` reports them ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |
| `syncer_transfer_duration_seconds` | histogram | time from dispatch to end |
| `syncer_first_byte_seconds` | histogram | time to the first byte; the tail that slow-tail retries and hedging aim at ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |
| `syncer_retries_total` | counter | attempts beyond the first, labelled `reason` = `transient`, `throttled`, `slow_tail`, `verify`, `floor`, `stalled` or `trickle` ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |
| `syncer_retry_budget_exhausted_total` | counter | failed attempts reported rather than retried because the store's budget was empty ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |
| `syncer_throttle_window` | gauge | the store's throttle limit per direction, against its cap ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |
| `syncer_throttle_window_limit` | gauge | the throttle limit's cap ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) |
| `syncer_throttled_seconds_total` | counter | time flows spent held after a throttling response, summed over flows; a store asking to be sent less ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |
| `syncer_store_throughput_bytes_per_second` | gauge | the store's aggregate throughput per direction, the figure the floor is judged on ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) |

**Fetches** — are reads being shared?

| Metric | Type | Answers |
| --- | --- | --- |
| `syncer_fetch_joined_total` | counter | callers that joined a fetch already in flight ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)) |
| `syncer_fetch_detached_total` | counter | joined callers detached, labelled `reason` = `behind` or `flow_closed` |
| `syncer_fetch_rehomed_total` | counter | undispatched fetches moved to a demanding flow ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)) |
| `syncer_speculation_preempted_total` | counter | speculative fetches that yielded to demand ([§4.4](#4.4%20Speculation%20does%20not%20delay%20demand)) |

**Health** — is each store usable?

| Metric | Type | Answers |
| --- | --- | --- |
| `syncer_store_healthy` | gauge (0/1) | the direction's current state ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) |
| `syncer_store_unhealthy_seconds_total` | counter | time spent unhealthy |
| `syncer_store_transitions_total` | counter | changes of state; a high rate is flapping, which the re-admission backoff damps ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) |
| `syncer_probe_duration_seconds` | histogram | time per probe |

`workers_busy` against throughput tells a slow store from a starved syncer,
which the logs cannot ([§7.4](#7.4%20Benchmarks)).

Verification is not counted here. Each event is counted in one place: the block codec
counts chunks verified and chunks that failed ([RFC 4 §4.12](rfc-4-remote-tier.md#4.12%20What%20a%20store%20makes%20observable)); the remote store
counts requests, so gets against chunks fetched shows how well adjacent ranges
merge; transforms count their own decode failures ([RFC 5 §6](rfc-5-transforms.md#6.%20Observability)).

## 3. The uploader


### 3.1 It is triggered, not scheduled

A block becomes the uploader's work when the engine has assembled it, for
offload or, on GC's flow, for relocation. The uploader **MUST NOT** decide which
blocks to assemble, when, or in what order to take them.

### 3.2 It holds a reference, not a copy

The uploader **MUST** take a reference to the block's bytes in the journal and
read them, chunk by chunk, while a worker transfers the block. It **MUST NOT**
copy the block into memory when the block is queued.

The reference is to the bytes **as offered for offload**, not to the file as it is
now. A client may overwrite an extent while its block waits for a worker
([RFC 1 §3.3](rfc-1-journal.md#3.3%20Offload)); a reference by file offset would then read the newer bytes, whose
hash is not the block's. So the engine describes a block as a plan — its name and,
per chunk, a hash and where its bytes sit in the offered version — and `src` reads
the plan through the journal's `offered` readers, which keeps returning the offered
bytes until the offload callback returns ([RFC 8 §6.3](rfc-8-engine.md#6.3%20The%20offload%20pipeline)). A block may hold chunks of
several files ([RFC 2 §5.3](rfc-2-carver.md#5.3%20A%20block%20packs%20chunks%2C%20whichever%20files%20they%20came%20from)), so one plan may read through several files'
readers. The syncer sees none of this: to it, `src` is a stream of chunks, and a
block is the same thing whether its chunks came from one file or from a hundred.

The difference is the bound of [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound). A copy taken at queue time is held for the
whole time the block waits for a worker, so peak memory follows the queue depth;
a reference is materialised only while a worker is transferring, so it follows the
pool size.

![A block waiting for a worker holds only a plan of chunk hashes and offsets into the offered records; the worker walks the plan through the offered reader, re-hashing each chunk, and streams it to the store's put; a newer record written meanwhile is never read](img/rfc3-upload-plan.svg)

### 3.3 The journal keeps referenced bytes stable

The journal keeps offered bytes stable until the offload callback that offered them
returns ([RFC 1 §3.3](rfc-1-journal.md#3.3%20Offload)): it **MUST NOT** release, overwrite, relocate or compact them
before then. The engine runs the upload inside that callback
([RFC 8 §6.3](rfc-8-engine.md#6.3%20The%20offload%20pipeline)), so no reference outlives it and `src` is never called after
`Upload` returns.
This is the other half of [§3.2](#3.2%20It%20holds%20a%20reference%2C%20not%20a%20copy), and a requirement on [RFC 1](rfc-1-journal.md), not on this component.

### 3.4 One put per block

A block is transferred by a single put of the whole block ([RFC 4 §4.1](rfc-4-remote-tier.md#4.1%20Interface)). A put that
does not complete **MUST NOT** leave the block retrievable and **MUST NOT** be
reported stored.

Where a backend's client splits a put into parts beneath the syncer, being stored
is the completion of the whole and **MUST NOT** be inferred from the parts.

The uploader **MUST NOT** use multipart uploads. A block the uploader assembles is at most the largest encoded block,
about 5.33 MiB by default ([RFC 2 §5](rfc-2-carver.md#5.%20The%20block%20assembler)), and one cut under a target since lowered at most
the put limit, about 65.33 MiB ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)), both far below any service's single-put limit, and the pool already fills the link across blocks, so multipart would
only add a capability every backend must advertise and abandoned parts that are
billed and invisible to a listing. Revisit if a measurement shows one put of a
maximum-size block cannot saturate the uplink even with the pool full.

**The put streams.** The store needs the block's length, and on some services a
checksum, before the first byte ([RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)). `codec.Store`'s attempt takes them
from each transform's declared length when the chain allows it, and otherwise
from a measuring pass that encodes each chunk, keeps its length and checksum, and
discards it; then it sends the header and encodes each chunk again as it sends
it. A checksum that cannot be combined from parts (MD5) covers the header, which
is known only once every length is, so it needs a pass of its own after the
planning pass, declared lengths included: three reads of `src` per attempt
([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports), [RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success)). Encoding is deterministic, so both passes produce the same bytes
([RFC 5 §2.1](rfc-5-transforms.md#2.1%20A%20transform%20acts%20on%20one%20chunk)). Each measuring pass costs an encode and a read of
the offered bytes, usually from page cache; it costs no disk and no memory beyond
[§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound). Determinism is needed only within the attempt — the measuring pass,
the sending pass and any retry of the same `Upload` — since no other put of the
name is ever made ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)).

### 3.5 The bytes are stable for the duration

The bytes a put transfers **MUST NOT** change while it runs. [§3.3](#3.3%20The%20journal%20keeps%20referenced%20bytes%20stable) supplies that
for a journal reference; an implementation that transfers from anywhere else
**MUST** supply it some other way. As a second line, `src` recomputes each
chunk's hash as it reads and fails the transfer on a mismatch
([RFC 8 §6.3](rfc-8-engine.md#6.3%20The%20offload%20pipeline)): a violation becomes a refused put, not a misnamed block.

Relocation transfers from GC's staging, not from a journal reference, and GC
supplies the stability: the staged chunks were verified when fetched and are not
modified until its `Upload` returns ([RFC 9 §4.2](rfc-9-gc.md#4.2%20Read%20verified%2C%20mint%2C%20put%2C%20then%20move)). Staging is filled before
`Upload` is called, so its `src` reads local bytes ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)).

## 4. The fetcher

### 4.1 One fetch, two consumers

A fetch of chunks held only remotely — some ranges of one block, or all of it —
produces verified chunks, one at a time, and yields them to its caller. The caller
is the engine, which uses them twice: to answer the read that caused the fetch,
and, where its fill policy says so, to fill the journal so the next read is local
([RFC 8 §7.2](rfc-8-engine.md#7.2%20The%20reply%20holds%20only%20verified%20chunks%2C%20in%20file%20order), [RFC 0 §2.3](rfc-0-data-lifecycle.md#2.3%20Operations)). The syncer imports no journal and fills nothing ([§1.4](#1.4%20It%20is%20testable%20on%20its%20own)).

Both uses **MUST** read the same bytes and **MUST NOT** modify them. Each chunk is
verified before it is yielded, which is what makes one buffer safe for both. A
reader waiting on one chunk is answered when that chunk arrives, not when the
whole range has.

![A fetch is verifiable exactly when the caller can name a hash for what it returns: a chunk-aligned range is checked against the chunk's hash, an arbitrary byte range has no hash anywhere and would be returned on trust](img/rfc3-partial-retrieval.svg)

### 4.2 The reply neither waits on the fill nor fails with it

That the reply neither waits on the fill nor fails with it is the engine's rule
([RFC 8 §7.2](rfc-8-engine.md#7.2%20The%20reply%20holds%20only%20verified%20chunks%2C%20in%20file%20order)). The syncer's part is to yield each chunk as soon as it is verified,
valid until the caller's next iteration ([§1.3](#1.3%20Interface)).

### 4.3 Concurrent demand for one chunk is one fetch

When a fetch that will bring a chunk is already in flight, a second demand for
that chunk **MUST** join it rather than start another.

Without this, N readers arriving together on one cold chunk cost N transfers, N
times the per-transfer memory of [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound), and N fills of identical bytes. The uploader needs
no equivalent rule, because an assembled block is work that exists once.

Joining requires each of the following:

- **The fetch is keyed by store, block and chunk.** Two readers of one chunk join,
  wherever in the chunk each read starts. A whole-block fetch joins only another
  whole-block fetch of the same block; a chunk fetch may join a whole-block fetch
  that has not yet passed that chunk. The chunk, not the byte offset, is the unit
  of joining, and the store is in the key because one name can exist on two
  stores, a namespace copied to another being one way.
- **A dispatched fetch belongs to the flow that started it.** A caller that joins
  takes no worker and no turn of its own; the fetch keeps its starter's worker
  and counts against its starter's caps.
- **A demand joining an undispatched fetch re-homes it.** A fetch still queued —
  a speculative one, or relocation's background read — moves to the demanding
  caller's flow, in the demand class, keeping its callers. Left in its starter's
  queue it would wait behind that flow's cap and class, and the reader with it.
  *(Amended 2026-12-26, the user's choice.)* A fetch queued again after a
  throttling reply ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) moves the same way and keeps its backoff, which then
  holds the demanding flow's demand queue; its retries spend the demand reserve while a demand
  waits on it.
- **One caller leaving does not cancel it.** A joined fetch runs while any caller
  still waits on it. The first reader's timeout **MUST NOT** fail the others.
- **Closing a flow detaches its joiners; it does not fail them.** When the
  flow that owns a fetch closes, callers from other flows that joined it are
  detached ([§1.3](#1.3%20Interface)), each at the chunk it has reached, and fetch again on their
  own flows. A demand or background caller is admitted past its flow's queue length and the
  half's waiter bound ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows), S20), and, when the fetch it was cut from had its get
  in the store, through a direction turned unhealthy meanwhile ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)), since it replaces a get the store
  was already serving, and so when an earlier close already served the call; one cut from a fetch still queued and not served is refused there at once, as that fetch
  would have been at its dispatch. Once queued it is never displaced or evicted. A guess's refetch is admitted as a new guess, which
  may be refused, since refusing a guess fails no reader. The pass holds for the whole rest of the
  call, every run however split and through later failures; past the chunks the cut run wanted,
  that rest can be gets the closed fetch would not have made, one at a time. A share being removed
  is not a failure of another share's read, save a whole-block caller handed chunks before the
  block's index was reported, which cannot name its rest and is ended with an error telling it to
  fetch again, and a caller not yet served cut from a fetch still queued in a turned direction,
  which the turn refuses as it would have refused that fetch *(amended 2026-12-30)*.
- **A failure reaches every caller and is not kept.** Each joined caller gets the
  error, unless it is a failure the caller's own get may not read: a
  verification failure or invalid range of another chunk, of the caller's own
  chunk at a range that is not the caller's, or that names no chunk, such as a whole-block get's header or layout,
  another range, or a body cut short. That caller fetches the rest of
  its want again, and its own get tells; the next demand after it starts a fresh fetch. A remembered failure is a
  latch ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)).
- **A demand joining a speculative fetch promotes it.** From then on it is a
  demand and [§4.4](#4.4%20Speculation%20does%20not%20delay%20demand) applies to it as one; a reader **MUST NOT** wait at
  speculative priority because a guess got there first. A guess still queued,
  and not dispatched yet, when its own caller is the only one left, every demand
  that joined it gone, goes back to its own class, which may refuse it as it
  refuses a new guess. One that another caller still waits on, or that was
  dispatched and queued again, stays a demand. A background read goes back to its
  own queue whenever it is queued, fresh or again after a throttling reply, with
  no demand waiting on it, whoever else does, but past that queue's length and
  never refused, since a refusal would fail a reader that still wants it; its
  flow's next background call is refused as `queue_full` until the queue
  drains. One whose flow has closed stays where it is. A caller a close detaches
  and is not a guess fetches again past its own flow's queue length in the same way, and past
  the waiter bound too *(amended 2026-12-30)*.
- **No caller holds the others back for long.** A chunk is released once every
  attached caller has moved past it, and nothing is buffered for a caller that is
  behind ([§2.3](#2.3%20Backpressure%20propagates%3B%20it%20does%20not%20buffer)). A caller that has held its chunk for the detach
  bound ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)), another caller waiting on it, is detached *(amended 2027-01-01)*: its stream ends with an error saying so, and it
  fetches again or reads what a fill left; one already handed every chunk it
  asked for ends with no error, save a whole-block caller cut at the block's last chunk, which
  cannot tell it was the last *(amended 2026-12-30)*. A speculative caller is
  detached as soon as it is the only one holding a demanded caller back, which
  it is once it has held its chunk past a grace of a second or two while the
  demand waits, so a guess whose loop merely runs second goes on *(amended
  2026-12-30)*. A stalled reader
  therefore costs a worker and a chunk buffer for seconds, not for as long as its
  client takes.
- **A detached caller keeps its chunk; the fetch takes a fresh buffer.** A caller
  may still be using the chunk it was last yielded, which is borrowed until its
  next iteration ([§1.3](#1.3%20Interface)). Detaching it hands ownership of that buffer to it, so
  its bytes stay valid until it iterates, and the fetch goes on in a new buffer.
  Reusing the buffer under a caller still reading it would hand it the next
  chunk's bytes under the old hash. The buffers so held are the detached term of
  [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound), bounded by the detached-buffer cap, a leaver's chunk aside.
- **A late caller gets what is still to come.** It receives the chunks not yet
  delivered when it joined. If the chunk it needs has already gone past, it
  starts a new fetch rather than waiting for one that will never bring it.

![One block of six chunks fetched once: the first reader leaves after four chunks and the fetch goes on, a second reader joins after two and receives the remaining four, a third needs the first chunk after it has gone past and starts a new fetch](img/rfc3-joined-fetch.svg)

### 4.4 Speculation does not delay demand

A fetch is **demanded** when a reader is blocked on it and **speculative**
otherwise: read-ahead or pre-warm ([§4.5](#4.5%20Speculation%20is%20executed%20here%20and%20decided%20elsewhere), [RFC 0 §2.3](rfc-0-data-lifecycle.md#2.3%20Operations)). A speculative fetch **MUST NOT** delay a demanded one, and **MUST** be
abandonable without failing any read. A guess that one fetch serves beside a demand may hold
it back for the grace of [§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch) only, two ticks of the floor watchdog, or one once
it has held its chunk past the detach bound *(amended 2026-12-30)*.

A single queue serving both, first come first served, makes a client wait behind a
guess. Sharing one pool is permitted; sharing one arrival order is not. The rule
holds across flows, not only within one: speculation is the lowest class of
[§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows), so no flow's guess is dispatched while any flow's reader waits, and a
demand that finds its queue full evicts the youngest queued guess rather than
being refused, passing over a guess queued again after a throttle or joined by
another caller, as §2.9 states *(amended 2026-12-17, after the user's
acceptance)*.

### 4.5 Speculation is executed here and decided elsewhere

The fetcher executes fetches. Which blocks are worth fetching before they are
asked for is policy, and belongs with the component that sees the access pattern
and the free capacity ([RFC 8](rfc-8-engine.md)). Two kinds exist and they differ in more than scale:

| | read-ahead | pre-warm |
| --- | --- | --- |
| Triggered by | an observed access pattern | an explicit request |
| Size | the next few blocks | up to a whole subtree |
| A reader is waiting | soon, probably | no |
| Abandoning it costs | a later demand fetch | the request, which can be reissued |

So the syncer's speculation surface is mechanism only: `Prefetch`, and
cancellation through its context ([§1.3](#1.3%20Interface)). It takes no hint about what to
fetch next and keeps no access history.

Both are speculative under [§4.4](#4.4%20Speculation%20does%20not%20delay%20demand). Pre-warm carries one further obligation — it
must not fill the journal until writes are refused ([RFC 0 §10.1](rfc-0-data-lifecycle.md#10.1%20Capacity%20is%20a%20bound%2C%20not%20a%20target)) — and that
obligation is the engine's ([RFC 8 §7.4](rfc-8-engine.md#7.4%20The%20speculator)), because only the engine sees journal capacity.
The syncer's part is that a `Prefetch` can be abandoned at any point without
failing anything. An engine that runs pre-warm on a flow of its own ([§1.3](#1.3%20Interface)) also
keeps it from holding its share's flow at its cap while that share's reads wait.

## 5. What belongs elsewhere

| Concern | Specified in |
| --- | --- |
| A block's name | [RFC 2 §4.2](rfc-2-carver.md#4.2%20A%20block) |
| Encoding, transforms, verification, the remote store's errors | [RFC 4 §3](rfc-4-remote-tier.md#3.%20The%20block%20format), [§3.4](rfc-4-remote-tier.md#3.4%20Every%20read%20is%20verified%20by%20the%20codec), [§4.8](rfc-4-remote-tier.md#4.8%20Errors%20are%20a%20closed%20set), [RFC 5](rfc-5-transforms.md) |
| What a storing acknowledgement is, per backend | [RFC 4 §4.3](rfc-4-remote-tier.md#4.3%20Put%3A%20a%20whole%20block%2C%20checksummed%2C%20stored%20on%20success) |
| Recording what was stored, and residency | [RFC 6](rfc-6-block-metadata.md) |
| Keeping referenced bytes stable; filling fetched ones | [RFC 1](rfc-1-journal.md) |
| Deleting a remote block; what to relocate | [RFC 9](rfc-9-gc.md), deleting through [RFC 4](rfc-4-remote-tier.md) directly |
| What to assemble, when to offload, what to evict, what to read ahead or pre-warm | [RFC 8](rfc-8-engine.md) |
| Whether the system keeps accepting writes when the remote is unavailable | RFC 8 |
| A share's health, from its store's state and its own offload outcomes | [RFC 8 §11.1](rfc-8-engine.md#11.1%20Health%20is%20derived%20from%20recent%20outcomes%2C%20offload%20included) |

## 6. Invariants

| # | Invariant |
| --- | --- |
| S1 | In-flight transfers per half never exceed that half's configured pool size. |
| S2 | Peak memory per half is at most the pool size times the per-worker figure [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound) states, plus at most pool-size detached buffers, a leaver's chunk aside ([§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound)), a try cancelled by the slow-tail rule holding no chunk buffer once its `ctx` ends; both halves' encoded term is `MaxDecodeLen(Max)` over every registered transform, at the `Max` [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound) sizes with when the process starts. |
| S3 | Backpressure reaches the caller; no unbounded queue exists. |
| S4 | Every transfer ends in a success or a reported failure, in bounded time. |
| S5 | An unknown outcome is reported as not stored, and every retry within one `Upload` puts the same name with the same bytes. |
| S6 | A block is reported stored only on an acknowledgement that means stored. |
| S7 | The syncer persists nothing. |
| S8 | Bytes referenced by an in-flight upload do not change or move. |
| S9 | A partially transferred block is never retrievable and never reported stored. |
| S10 | Every fetched chunk is verified before any consumer sees it; a chunk that fails verification is re-got once before it is reported corrupt, unless the store rejected its recorded range. |
| S11 | A chunk is yielded as soon as it is verified, and stays valid until its caller's next iteration. |
| S12 | Concurrent demand for one chunk produces one fetch of it. |
| S13 | No transfer is dispatched while a higher class has work waiting: demand before background, background before speculation. |
| S14 | A call in a direction in which its store is unhealthy fails without taking a worker or calling the backend, save the rest of a call a close cut once it is served: cut from a fetch whose get was in the store, or served by an earlier close ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) *(amended 2026-12-30)*; a put failure never refuses a get. |
| S15 | An unhealthy direction is probed until it is healthy, where its registration probes it, except that one made unhealthy by the failure window gets no own probe while a check confirms its key's shared probe failing, a pause that ends at the next pass or unconfirmed failure, or once throttled answers that hand the probe on span the failure window *(added 2026-12-23, after the user's acceptance)*; it turns healthy only on two consecutive successes and never within its re-admission backoff; one made unhealthy by the failure window is cleared only by its own evidence. |
| S16 | Log volume while a store is unhealthy does not grow with traffic. |
| S17 | No dispatch gives a store more workers of a half than its cap while another store has work waiting in the class being served, nor more than its throttle limit; no dispatch gives a flow more than its cap while another flow on its store has work waiting in that class and is neither parked in debt nor waiting, at its head, on a throttled try's backoff *(added 2026-12-17, after the user's acceptance)*; and no store holding a worker gets another beyond its fair share while another store with work waiting in that class holds none. A store held at its throttle limit, below its cap, does not count as waiting, so another store may pass its cap beside it. |
| S18 | A transfer at the head of its flow's queue is dispatched within one round of the other waiting flows of its class, once no higher class has work waiting, unless its flow is in debt, or an estimate rising during the round lifted its charge past the quantum that round holds, when it waits one more round for each round in which the estimate outgrows the quantum it holds *(added 2026-12-15, after the user's acceptance)*. |
| S19 | Every store error the syncer classifies is one of RFC 4's closed set, and any other error is returned as it is, unretried and uncounted; only `ErrTransient`, `ErrDenied` and a put's `ErrCorrupt` count toward health, `ErrThrottled` never does, and a floor trip only when the store's aggregate is below the floor. |
| S20 | Waiters per half — queued transfers, less those a join converted — never exceed the waiter bound, beside at most one requeued throttled transfer per worker and beside the refetches of the callers that a flow's close cuts or refuses on the fetches it started or holds queued, one at a time for each such caller and each counted while queued as one of its own flow's joined callers; one close can pass, and closes in turn stack them past, the caller's own flow's cap of joined callers *(amended 2026-12-30)*, whatever the number of flows, and a flow below its share of the bound is never refused for the bound being full, unless no waiter can be displaced. |
| S21 | Error retries on a store and direction never exceed what that bucket holds, and never spend its reserve unless they are demand retries: in the get direction a `Fetch` on a flow that is not background, in the put direction an upload on a flow that is not background (offload's); throttled retries, slow-tail retries and verification re-gets take no token; slow-tail retries are at most one per transfer and the larger of one and 5% of the store's transfers in that direction over 60 s, verification re-gets at most one per transfer; no transfer makes more than four error attempts or eight throttled ones. |
| S22 | Turns are charged in worker-time: over a round, stores of one class with work waiting, and the flows on one store, hold workers for times within one quantum of each other. |
| S23 | No transfer holds a worker while moving under a quarter of its store's mean per-transfer rate for the floor's interval. |
| S24 | A raw transfer moves exactly the recorded size of opaque bytes, never decodes them, and an upload returns the version the store recorded. |
| S25 | A direction registered without a probe is never probed; while unhealthy it turns healthy once its re-admission backoff has run, so it never latches. |
| S26 | Every unhealthy direction reports the cause that turned it, or the error of the own probe that found a shared turn to be the store's own; a quota refusal is distinguishable from an access refusal and from an outage. |
| S27 | Destroyed material is reported as itself, never as `ErrCorrupt`, and never counts toward health. |
| S28 | A direction is re-admitted no sooner than its re-admission backoff, the probe interval × 2^(*n*−1) up to 15 minutes, where *n* rises each time it turns unhealthy within 60 s of re-admission or with `ErrDenied`, and returns to one on a successful try in that direction started since its last re-admission *(narrowed 2026-12-23, after the user's acceptance)*; it is never latched. |

## 7. Conformance

The set-wide rules are in [the RFC index](rfc-index.md#Test%20tiers). The checks below are for the
requirements that fail *silently*. Every check in [§7.1](#7.1%20Group%20A%20%E2%80%94%20silent%20data%20loss) requires a backend that can lose, corrupt, delay and
half-complete. A backend that always succeeds asserts nothing about any of them.

### 7.1 Group A — silent data loss

| Requirement | Check |
| --- | --- |
| [§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success) unknown is failure | Drop the response of a put the backend committed; assert failure is reported, then that the retry inside the same `Upload` puts the same name with byte-identical content, and that the store holds one object under it. Assert the syncer never calls `attempt` after its `Upload` returned. |
| [§2.6](#2.6%20A%20stored%20block%20is%20observed%2C%20never%20inferred) no inference | Drive the real backend against a service that closes the connection after receiving the whole body and before responding; assert `Upload` returns an error. |
| [§3.4](#3.4%20One%20put%20per%20block) partial put | Interrupt a transfer; assert the name is not retrievable and was not reported stored. |
| [§3.3](#3.3%20The%20journal%20keeps%20referenced%20bytes%20stable), [§3.5](#3.5%20The%20bytes%20are%20stable%20for%20the%20duration) stability | Give `Upload` a `src` whose bytes change mid-stream; assert the put is refused and nothing is stored under the name. That the journal keeps offered bytes stable is [RFC 1](rfc-1-journal.md)'s check. |
| [§4.1](#4.1%20One%20fetch%2C%20two%20consumers) verification | Corrupt the fetched bytes; assert no byte of the chunk is yielded and the error is `ErrCorrupt`. |
| [§3.4](#3.4%20One%20put%20per%20block) measuring pass | Upload through `codec.Store` in the MD5 checksum mode of [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)'s table, answering with `ErrThrottled` seven times and then success: assert `src` is read at most 20 times. Slow-tail-cancel an attempt and hold it until its retry has started, under `-race`: assert no race is reported and `Upload` returns only once both calls of `attempt` have. The passes inside one attempt, what a measurement keeps across attempts, and a cancelled call dropping its buffers are the codec's checks ([RFC 4 §7.3](rfc-4-remote-tier.md#7.3%20Codec%20tests)). |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) verification re-get | Flip one byte of a chunk on its first get only; assert the chunk is re-got once and yielded verified, no error is reported, and no budget token is taken. Flip it on every get; assert `ErrCorrupt` after exactly two gets of the range. Do the same to an encrypted body, so the transform's integrity check refuses it: the same two outcomes. Answer a recorded range with a past-the-end refusal; assert `remote.ErrMalformed`, with no re-get. |
| [§4.2](#4.2%20The%20reply%20neither%20waits%20on%20the%20fill%20nor%20fails%20with%20it) yield at once | Hold one caller mid-iteration; assert the chunk it holds is unchanged until its next iteration, and that each chunk is yielded before the next is read from the store. |

### 7.2 Group B — wedging and unbounded resource use

| Requirement | Check |
| --- | --- |
| [§2.1](#2.1%20A%20worker%20pool%20is%20the%20only%20concurrency%20control) one limiter | Saturate each half; assert in-flight never exceeds its pool size and that no other limit binds first. |
| [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound) memory bound | Stall the backend at full pools; assert peak bytes stay within pool size times the stated per-worker figure, per half and summed. Register a transform costlier than the current chain and fetch a block written under it; assert both halves' per-worker figure is the costlier one's. Feed the codec a header declaring more entries than the chunk-count cap; assert it is refused before any allocation for it. |
| [§2.3](#2.3%20Backpressure%20propagates%3B%20it%20does%20not%20buffer) backpressure | Stall the backend and keep submitting; assert callers block or are refused rather than queue. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) termination | Present a permanently unavailable backend; assert every transfer returns within its bound. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) refusal contained | Fail one store's probe under load; assert calls to it fail at once without a backend call, and transfers to a second store still start. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) recovery | Fail a store's probe, then restore the backend; assert it turns healthy after two consecutive successful probes and accepts calls without any other action. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) one spurious failure | Fail one probe and pass the next. Assert the store never turns unhealthy and no call is refused; fail two in a row and assert it turns unhealthy before the next interval. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) shared probe | Register 100 stores under one `ProbeKey`; assert one probe per interval, and that denying one store's prefix turns only that store unhealthy, through the failure window. Register two stores with the zero key; assert each is probed on its own. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) logging | Keep a store unhealthy under heavy load for several intervals; assert exactly one unhealthy line and one healthy line at info or above, and that a refused call's error names the store. |
| [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) no starvation | Saturate flow A with uploads to a store whose puts take seconds; issue one upload on flow B; assert it starts within one round and that, while flow B has work waiting and is neither parked in debt nor waiting, at its head, on a throttled try's backoff, no dispatch takes flow A past its cap *(added 2026-12-17, after the user's acceptance)*. |
| [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) fair by worker-time | Run two flows on one store, one uploading maximum-size blocks and one small blocks; assert bytes per flow stay within one quantum of each other. Then make one flow's transfers take four times as long per byte; assert worker-time per flow, not bytes, stays within one quantum. A scheduler charging bytes gives the slow flow four times the workers. |
| [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) waiter share | Fill the half's waiter bound from two flows; issue one call on a third flow with an empty queue; assert it is accepted and the youngest waiter of the flow holding the most is refused as `displaced`. A shared bound with no share refuses the third flow. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) throttling lowers concurrency | Answer puts with `ErrThrottled` whenever more than 8 are in flight on a store with a cap of 96; assert the store's in-flight count falls to 8 or below within a few responses, stays near it, and climbs back toward the cap once throttling stops; that no transfer is reported failed and the store's put budget is still full. A design that only holds the flow returns to 96 after each backoff; one that charges throttled retries spends 96 of 128 tokens on the first burst. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) budget per store and direction | Fail every call on store A until its budget is empty; assert a transient failure on store B is still retried. Fail every put on store C until its put bucket is empty; assert a transient fetch failure on C is still retried. Fail one first fetch in ten on C from a background flow until its get bucket reaches the reserve; assert background fetches are then reported, not retried, while a demand fetch meeting one reset is retried and succeeds. Fail one first put in ten on C from a copy's background flow until its put bucket reaches the reserve; assert the copy's uploads are then reported, not retried, while an offload put meeting one reset is retried and succeeds. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) slow tail is not charged | Run 100,000 transfers on a store whose slowest tenth trips the slow-tail bound and which fails nothing; assert its budget is full at the end and the next `500` is retried. Fail 6% of first attempts as well, each an ordinary `500`; assert the budget stays near full and every one is retried. A design charging slow-tail retries, at their 5% cap, empties the budget after about 8,000 transfers and leaves later `500`s unretried. Assert slow-tail retries stay at or below the larger of one and 5% of transfers in every 60 s window. Then slow every transfer to four times its previous first-byte time; assert slow-tail retries in the next 60 s stay at or below the larger of one and 5% of transfers, where a per-transfer cap alone would re-send nearly all of them. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) re-admission backoff | Deny every put under the block prefix while the put probe passes; assert the direction turns unhealthy and is re-admitted after two intervals, then four, eight and so on up to 15 minutes, turning unhealthy on the first denied transfer each time, and that each re-admission sends the store only the transfers dispatched before its first denial returned. Lift the denial; assert the next re-admitted transfer succeeds and *n* returns to one, so a later denial starts at two intervals again. Alternate a store's probe between pass and fail; assert it turns healthy only after two consecutive passes, that each turn within 60 s of re-admission doubles the backoff, and that its transitions per minute fall. Reset every maximum-size put mid-body (`ErrTransient`) while the small put probe passes, and deny a backup folder's prefix while the location's health object reads: each backs off the same way, through the failure window. Trip the failure window, then re-admit the direction with 96 puts in flight failing 3% transiently: it stays healthy, and its puts complete. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) trickle fails | Run 32 uploads sharing a healthy link, one of them trickling at 1 KiB/s; assert it fails within the interval as `trickle`, does not count toward health, and the other 31 complete. |
| [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound) detached-buffer cap | With a fetch pool of 4, join 40 callers to fetches and stall all but one caller of each fetch past the detach bound, since callers that all stall hold nobody back and are never detached; assert detached buffers never exceed 4 and the fetches wait rather than take a fifth *(amended 2026-12-31, after the user's acceptance)*. |
| [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) bounded queue | Fill flow A's queue; assert A's next call is refused while flow B's calls are still accepted. |
| [§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch) single flight | Demand one cold chunk from N readers at once, at different offsets within it; assert one `Get`. |
| [§4.4](#4.4%20Speculation%20does%20not%20delay%20demand) priority | Saturate the fetch pool with speculation, then demand a block; assert the demand is not queued behind it. |
| [§4.4](#4.4%20Speculation%20does%20not%20delay%20demand) abandonable | Cancel a `Prefetch` mid-stream while a demand has joined it; assert the demand completes and nothing fails. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) failure window | Pass the probe while failing every put with `ErrTransient` for the window, then again with `ErrDenied`; assert the store turns put-unhealthy and stays get-healthy, that the shared probe passing does not clear it, that its own-namespace put probe passing does, and that puts are retried once per re-admission backoff for a denial, not continuously, while a transient failure turns it again a window later. Fail every put with `ErrCorrupt` for the window; assert put-unhealthy. Fail every call for the window with `ErrNotFound`, `ErrThrottled`, a fetch's `ErrCorrupt`, a material error or a local error instead; assert the store stays healthy. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) throughput floor | Trickle every put to a store below the floor; assert they fail within the interval and count toward health. Share a link just above the floor among the whole pool, so each transfer is below it and the aggregate is not; assert none fails. Stop one transfer's bytes entirely while the aggregate is healthy; assert it fails as stalled and does not count toward health. Stall a reader of a fetch instead; assert the transfer does not fail. Hold a put inside `src` past the first-byte bound; assert it fails at the bound, as a stalled network would. |
| [§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch) joining | Leave the loop as the first of three joined callers; assert the others complete. Fail the fetch; assert all callers see the error and the next demand starts a fresh fetch. Fail verification of a chunk one joined caller was not owed, or with a failure that names no chunk; assert that caller fetches its want again and is served. Join a speculative fetch with a demand; assert it is promoted. Join after the needed chunk has passed; assert a new fetch. Stop reading as one caller; assert it is detached no later than one tick of the floor watchdog past the bound and the others continue *(amended 2027-01-01)*. |
| [§1.3](#1.3%20Interface) lifecycle | Call on a closed flow and after `Close`; assert both fail. Assert `Close` returns only when transfers have ended, and that `src` is never called after `Upload` returns. |
| [§1.3](#1.3%20Interface) stream rules | Assert an error is yielded once and ends the stream, and that leaving the loop stops the store's read. |
| [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) store level | Run eight flows on a slow store and one on a healthy one; assert the healthy store's flow starts within one round and that, while the healthy store has work waiting, no dispatch takes the slow store past its cap. Let the slow store hold its cap while the healthy store has work and holds no worker; assert the next free worker goes to the healthy store. |
| [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) lone flow | With one store configured and one flow open, saturate uploads; assert the flow holds the whole pool. Open a second, idle flow; assert the first still holds the whole pool. Give the second flow work; assert it starts on the next free worker and that, while the other flow has work waiting, no dispatch takes either flow past its cap. Repeat with a second store configured and idle; assert the busy store still holds the whole pool until the second store has work. Repeat with the second store holding one long transfer and nothing queued: the busy store holds every other worker, and when the second store queues work it gets the next free worker. A cap keyed on configured stores, or on stores merely holding a worker, leaves a quarter of the pool idle. |
| [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) classes | Queue uploads, relocation fetches on a background flow and prefetches on many flows, then one demand on another flow; assert the demand is dispatched first, background before any speculation. |
| [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) eviction | Fill a flow's queue, and then the waiter bound, with speculation; issue a demand; assert it is accepted, the youngest speculative entry is refused with `evicted`, and with no speculation queued a demand is refused. |
| [§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows) waiter bound | Open a thousand flows and queue on all of them, with no throttling; assert waiters never exceed the bound. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) throttling | Answer puts with `ErrThrottled`; assert the flow is held for the backoff, the transfer retries, other flows are dispatched meanwhile, and the store's health is unchanged. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) retry budget | Fail every call on one store; assert retries on it stay within its budget, no transfer makes more than four attempts, exhausted attempts are reported with the last error, and the backoffs of transfers that failed together are spread. |
| [§1.3](#1.3%20Interface) partial prefetch | `Prefetch` two non-adjacent chunks of a block; assert the store is asked for those ranges only, and that an empty `want` asks for the whole block. |
| [§1.3](#1.3%20Interface) RFC 4's errors, as they are | Build the syncer with an import test that follows imports transitively; assert it reaches RFC 4's contract and no implementation: no codec, no store, no transforms. Answer through RFC 4's fault wrapper with each error of RFC 4's set, and with an error that wraps none of them; assert each gets the row of [§1.3](#1.3%20Interface)'s table it names, and that the last is returned as it is. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) first byte, per direction | Hold a get before its first encoded byte, and a put after its last byte sent; assert both fail at the first-byte bound. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) wire bytes | Fetch a block of highly compressible chunks: assert `syncer_bytes_total` counts the encoded bytes the store sent, not the decoded ones. Trickle a get's encoded body below the floor while its chunks decode to more than the floor: assert it fails on the floor. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) fetch resume | Fail a whole-block fetch transiently after three chunks; assert the retry requests only the rest and no chunk is yielded twice. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) per direction | Fail every put probe and put; assert fetches from the store still run. Fail every get; assert uploads still run. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) drift condition | Raise a store's drift condition through `SetDrift` with both probes passing; assert uploads to it are refused at once and fetches still run. Clear it; assert uploads resume without waiting for a probe transition. A syncer that reads only its probes keeps putting into the drifted store. |
| [§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports) lone slow tail | On an idle store, give one fetch a first byte past the 90th percentile: it gets its one slow-tail retry, where a bare 5% share would round to none. |
| [§1.3](#1.3%20Interface) raw transfer | `FetchRaw` a block whose store returns one byte fewer, or one more, than the recorded size: the call fails and nothing is written past the size. `UploadRaw` a staged block to the in-memory store set immutable: the bytes it holds equal the staged bytes, nothing decoded them, and the attempt keeps the store's version. `FetchVersion` of that version returns verified chunks; of another version, that version's. A design that copies through `Fetch` and `Upload` asks for material here and fails without it. Reset a `FetchRaw` after 3 MiB: the retry asks for the range from 3 MiB, and the staged bytes equal the stored ones. Flip one staged byte before `UploadRaw`: the put fails on its checksum. Flip one byte of a whole-block get on a source returning a response checksum: `FetchRaw`'s retry asks for byte 0 onward, not for nothing, and the staged bytes equal the stored ones. Copy from a source whose stored checksum is the destination's kind, flipping one byte of a resumed range: `FetchRaw` returns the source's stored checksum and `UploadRaw` fails on it. Repeat from a CRC32C source to an MD5 destination: `FetchRaw` finds the staging against the source's CRC32C, re-fetches from byte 0, and returns the MD5 of correct bytes. To a destination with no up-front checksum, damage the staging after `FetchRaw`: the `ETag` the put returns mismatches the passed sum and `UploadRaw` fails `ErrCorrupt`. Hold a `Small` call's one request unanswered: the attempt fails at the small-call bound and is retried, never held for the copier's context. List 10⁴ versions through `Small`: one page per call, a retried page resuming after the last key returned. Answer a copier's retention extension with `503 SlowDown` through `Small`: it backs off and succeeds, counted as throttling, not failure. |
| [§1.3](#1.3%20Interface) small-body cap | `Small` a get whose body is 256 KiB at 32 KiB/s: it completes inside the small-call bound. Over a 40 TiB copy, no progress object put and no listing page read through `Small` exceeds 256 KiB. Run a `Recheck` pass over a suspended store holding 10⁷ versions: every `Small` call reads one setting or one page and ends within the bound, and the pass resumes from its last page after a transient failure instead of restarting. |
| [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound) copy staging | Copy from a source at 200 MiB/s to a destination at 50 MiB/s: staging memory never exceeds the per-flow cap times the largest encoded block plus two parts, spill never exceeds its cap and never lands on a journal's device, and `FetchRaw` waits, holding no worker, once memory plus spill reach the cap. Run two such copies to different folders and a GC relocation at once: their staging together stays within the same one budget, and each still progresses. Restart mid-copy: the spill is empty before the copy resumes. A design with a budget per copy holds twice it here. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) no put probe | Register a store with `PutProbe` false: over an hour no put probe reaches it. Fail every upload for the failure window: put-unhealthy, uploads refused; with no probe and no transfer, it turns healthy once its re-admission backoff has run and the next upload is sent; fail uploads again for the window: unhealthy again with the backoff doubled. A design that waits for a put probe here latches it unhealthy for good. |
| [§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work) cause per direction | Turn a store put-unhealthy with `ErrDenied` of cause quota, then another with cause access, a third with cause size, a fourth with `ErrTransient`, and raise a fifth's drift condition: `Flow.Health(Put)` wraps the quota cause, the access cause, the size cause, `ErrTransient` and `ErrDrift` in turn, and `Flow.Healthy(Put)` is false for all five. |
| [§1.3](#1.3%20Interface) destroyed material | Fetch through `codec.Store` whose chain's material the transforms' in-memory provider reports destroyed, for the failure window: each call fails unretried with the transforms' `ErrMaterialDestroyed`, never `ErrCorrupt`, and the store stays get-healthy. |
| [§1.3](#1.3%20Interface) unregister | `Unregister` a store with an open flow: refused. Close its flows and unregister it: its probes stop, a probe of it in flight has returned before `Unregister` does, and its counters leave `Stats`. |
| [§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch) re-home and close | Join a queued speculative fetch with a demand from another flow; assert it moves to the demanding flow in the demand class. Close the flow that owns a running joined fetch; assert the other flows' callers are detached, not failed. Detach a caller holding its chunk; assert its bytes are unchanged until its next iteration while the fetch continues. |

### 7.3 What must not stand in

- **A backend that returns instantly MUST NOT be used for [§2](#2.%20What%20both%20halves%20obey) or [§4.4](#4.4%20Speculation%20does%20not%20delay%20demand).** With no
  latency the pool is never the binding constraint, so every check in those
  sections passes without exercising what it names.
- **A lifetime count MUST NOT be the source for a store's health.** Health is the
  latest probe, or a window of failures since it ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)); a since-start rate
  never lets a recovered store count as healthy.

### 7.4 Benchmarks

Conformance says the syncer is correct; these say what it costs. They use the
real clock — a virtual clock makes time free, the opposite of what a benchmark
wants. B1, B3 and B4 use the in-memory store with a simulated link, B2 the
scheduler alone and B5 a real store; the link's per-call latency and per-byte
time are never zero ([§7.3](#7.3%20What%20must%20not%20stand%20in)). Each reports throughput, allocations and
peak memory, and a result is recorded with the revision it measured.

| # | Measures | Setup | Expect |
| --- | --- | --- | --- |
| B1 | the syncer's own overhead | the same pool size, once through the syncer and once as raw calls on the in-memory store | throughput within a few percent of raw; no allocation per chunk once warm, buffers being reused |
| B2 | scheduler cost | one transfer dispatched with 1, 10, 100 and 1,000 flows waiting | flat: DRR is O(1) per dispatch, outside §2.9's two exceptions *(the second added 2026-12-15, after the user's acceptance)* ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)) |
| B3 | fairness under load | one flow saturating uploads on a slow store; a second issuing uploads | the second flow's p99 wait within one round; while the second flow has work waiting and is neither parked in debt nor waiting, at its head, on a throttled try's backoff *(added 2026-12-17, after the user's acceptance)*, no dispatch takes the first past its cap; a fetch's wait beside the upload load reported apart |
| B4 | joined fetches | N readers on one cold chunk | one transfer, whatever N ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)) |
| B5 | the real link | the syncer over a local emulator of the remote service and over a real service, and raw calls on the same store at the same pool size: `codec.Store`'s put attempt and `Get`, encoding and checksum included, called directly at the configured `upload_workers` and `fetch_workers` | within a few percent of the raw calls; the gap is what the syncer costs on a real link |

Benchmarks never gate a change; they run by hand in the syncer's manual suite
([§8.6](#8.6%20Recording%20results)), and what gates a change instead is in [§8.4](#8.4%20What%20CI%20checks%20instead%20of%20timing).
`syncer-bench-smoke` runs B1 to B4 once each on every pull request without gating,
so none rots unseen. B5 needs a real store and credentials, and runs where those are.

B5 reports a fraction of the raw calls' throughput, with the pools' occupancy
beside it: a low fraction with a pool that is not full means the limit is
upstream of the syncer ([RFC 8 §15.4](rfc-8-engine.md#15.4%20Benchmarks)).

## 8. Test plan and performance targets

[§7](#7.%20Conformance) says what must be checked, and [§1.4](#1.4%20It%20is%20testable%20on%20its%20own) what a check is built from. This
section is the plan around it.

### 8.1 Kinds of test

| Kind | What it covers | How |
| --- | --- | --- |
| Conformance | every check in [§7](#7.%20Conformance), Groups A and B | the in-memory store and fault wrapper of [§1.4](#1.4%20It%20is%20testable%20on%20its%20own), virtual time, race detector |
| Real backend | what the in-memory store cannot fail like ([§7.3](#7.3%20What%20must%20not%20stand%20in)) | nightly: the Group A checks and the lifecycle checks against a local emulator of the remote service, with a fault proxy between them |
| Scheduler model | S13, S17, S18 and S20 over arrivals no hand-written case thinks of | random flows, classes, block sizes, joins and arrival times on the virtual clock, checked after every dispatch against a reference: the highest class first, deficit round robin within it, who runs next, that no dispatch takes a flow or store past its cap or fair share, and that waiters stay within the bound. A failing run is shrunk and kept |
| Memory | S2 | held-pool heap checks ([§1.4](#1.4%20It%20is%20testable%20on%20its%20own)) |
| Structure | the dependency set of [§1.4](#1.4%20It%20is%20testable%20on%20its%20own) | an import test |
| Benchmark | [§7.4](#7.4%20Benchmarks), B1–B5 | real time; B1, B3 and B4 on the in-memory store with a simulated link, B2 on the scheduler alone, B5 on a real store; by hand in the syncer's manual suite, and B1 to B4 once per pull request in its smoke cell; never gating a change ([§8.4](#8.4%20What%20CI%20checks%20instead%20of%20timing)), though the smoke cell blocks after a merge; B3 fails its own run unless `a-over-cap`, a count that reads no clock, is 0 and its p99 queue wait, an order, not a speed, is within one round |
| Soak | leaks and drift | hours, nightly, in the engine's soak on the composed node ([RFC 8 §15](rfc-8-engine.md#15.%20Conformance)), against a local emulator of the remote service with outages injected on a cycle, asserting tasks, open connections, `inflight_bytes` and queue depth return to idle after each |

There is no crash test here. The syncer persists nothing (S7), so a crash leaves
nothing of its own to recover; what a crash does to transfers in flight is the
engine's to test ([RFC 8 §2.5](rfc-8-engine.md#2.5%20Start%20in%20order%2C%20stop%20in%20reverse%2C%20and%20join%20before%20closing)).

### 8.2 Edge cases

The conformance, model and fault tests **MUST** reach these.

**Shape of a transfer**

- a block of one chunk, and one at the largest block size;
- a `src` that yields an error before its first chunk, and after its last;
- `want` empty, one range, every range, adjacent ranges, ranges that are not
  adjacent, the same range twice, and a range ending at the block's last byte;
- a chain that declares every length, and one that needs a measuring pass.

**Timing of a call**

- `ctx` cancelled while queued, while transferring, and after the store answered
  but before the call returned;
- `Flow.Close` with transfers queued and running, and `Close` while a `Prefetch`
  is joined by a demand;
- a store that turns unhealthy while transfers to it are running;
- a demand that joins a queued fetch at the moment it is dispatched;
- a flow closed while another flow's caller is joined to its fetch.

**Scale of the scheduler**

- a pool of one, where the cap rules meet ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed));
- a thousand flows, one of which has work;
- a flow opened and closed without ever transferring;
- a demand at a full waiter bound with exactly one speculative entry queued, on another store.

**Probes**

- a probe that never returns, which counts as a failure ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work));
- a store healthy in one direction and unhealthy in the other, and one that flips direction mid-transfer.

**Retries**

- the retry budget of one store empty at the first failure after start, and refilled by a single success on it;
- a throttle limit at one, throttled again;
- the detached-buffer cap reached with a demand waiting on a fresh buffer.

### 8.3 Faults and outside interference

Faults are injected systematically: the fault wrapper fails the *n*th call of a
scripted run, for every *n*, with each failure kind of [§1.4](#1.4%20It%20is%20testable%20on%20its%20own) — transient,
terminal, committed with the response lost, stopped part-way, corrupted, held.
After each, every transfer has ended with a report (S4), nothing unconfirmed was
reported stored (S5, S6), and no chunk that failed verification was yielded
(S10).

Against the real backend, a fault proxy adds what the in-memory store cannot: a connection
reset mid-body, a bandwidth cap below the throughput floor, throttling, and
a response dropped after the store committed.

The store can also change behind the syncer, and the tests cover what it then
sees:

| Change | What the syncer does |
| --- | --- |
| a block deleted | `ErrNotFound`; the engine re-resolves ([RFC 8 §7.7](rfc-8-engine.md#7.7%20An%20absent%20object%20is%20re-resolved%20while%20its%20location%20moves)) |
| a block overwritten with other bytes | `ErrCorrupt` |
| the bucket removed, or credentials revoked | terminal failures; the probes fail and the store turns unhealthy in both directions |
| write permission revoked, or a quota reached | put failures; the store turns put-unhealthy and fetches carry on |
| the store throttles | `ErrThrottled`; the flow is held and retries, health unchanged |
| the store slowed below the floor | transfers fail on the floor and are retried within the bound |

### 8.4 What CI checks instead of timing

What gates a change is only the counts below, on the virtual clock and against
the in-memory store, with the same answer on any machine. Each is the count behind one
benchmark:

- **allocations**: none per chunk once warm (B1);
- **scheduler work per dispatch**: queue operations counted at 1, 10, 100 and
  1,000 waiting flows **MUST** be the same, except in §2.9's two cases, every flow
  of the class in debt past the wheel's cap, and a store's estimate rising during
  a round past the quantum that round holds *(the second added 2026-12-15, after
  the user's acceptance)* (B2);
- **fairness**: bytes dispatched per flow within one quantum, and no dispatch
  takes a flow or store past its cap while another has work waiting, a store
  held at its throttle limit not counting as waiting, nor a flow parked in debt or whose head waits out a throttled try's backoff *(added 2026-12-17, after the user's acceptance)*
  (§2.9) (B3);
- **single flight**: one `Get` for N readers of one cold chunk (B4);
- **peak in flight** never above the pool size (S1);
- **retries** on a store in a scripted all-failing run never above its budget, and never more than four attempts per transfer (S21);
- **waiters displaced** rather than refused for a flow below its share (S20);
- **waiters** never above the waiter bound beside one requeued throttled transfer per worker and a close's refetches (S20).

### 8.5 Performance targets

B1 is stated against raw calls on the same in-memory store, and B5 against raw calls
on the same store at the same pool size, so both hold on any link. Results are
recorded in absolute numbers.

| # | Metric | Proposed target |
| --- | --- | --- |
| B1 | throughput through the syncer, same pool size | ≥ 97% of raw calls on the in-memory store |
| B2 | one dispatch with 1,000 flows waiting | ≤ 1 µs, and flat from 1 flow, outside §2.9's two exceptions *(the second added 2026-12-15, after the user's acceptance)* |
| B3 | a fetch's queue wait while another flow saturates uploads | p99 within one round |
| B5 | throughput through the syncer on a real store | ≥ 95% of raw calls on the same store at the same pool size; below 90% is a regression |
| — | peak memory per half | ≤ pool × the per-transfer figure of [§2.2](#2.2%20The%20pool%20size%20is%20a%20memory%20bound), plus 10% |
| — | a failed store refused | within one probe interval plus the probe's bound when probes fail at once, and plus at most seven bounds when they hang or answer slowly: one for each probe that can run in turn, an own probe, two shared probes and two checks behind each. When the backend ignores cancellation, plus at most eleven: the own probe, each shared probe and a hung check before the second shared probe can also hold the next one up to a bound. With no probe answered `ErrThrottled`, no store of the key unregistered meanwhile, and no flap just before; while the store the key's probe calls is unhealthy, one interval more, plus that round's probes, up to three bounds when they hang and more when the backend ignores cancellation, for each round whose check lands on a store refused on its own prefix, two at most while a healthy store is left ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) |
| — | a recovered store accepting work | within one probe interval |

B4 is a count, not a speed, and is fully checked in CI.

### 8.6 Recording results

Beside what [the RFC index](rfc-index.md#Test%20tiers) asks every result to record: the backend and its
region, round-trip time, bandwidth, block size, the pool sizes and the raw
calls' throughput (B5); for B1, B3 and B4, the in-memory store's simulated latency and per-byte time; B2 has no link.

**Suites.** §7's Group A and B checks against the in-memory store and its fault wrapper and §8's model, memory,
import, fault-sweep and counted checks run in `unit`, and an allocation count the race detector skews
in an option of `unit` of its own, the syncer's allocation gate, on pull requests; §8.1's real-backend
checks (the Group A checks and the lifecycle checks, over RFC 4's codec store on the real store against the local
emulator behind a fault proxy) run in `integration`. The scheduler model's fuzz
target, FuzzSched, joins the nightly `fuzz` suite every storage component shares, and its seeds
run in `unit`. §7.4's benchmarks run in `syncer-bench`, a manual
suite of the syncer's own, B5 against a real service only where credentials are, and B1 to B4 once
each on every pull request in `syncer-bench-smoke`, both in the group `syncer`; §8.1's soak runs in
the engine's soak suite ([RFC 8 §15](rfc-8-engine.md#15.%20Conformance)). The syncer's allocation gate and B5's real-link option are not registered yet, and §8.1's soak has no rows in the engine's soak suite yet.

## 9. Open questions

1. **The fixed values** ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) are proposals until the benchmarks of [§8.5](#8.5%20Performance%20targets)
   measure them; the throttle limit's halving and the trickle rule's quarter are
   the least measured. None is a setting, so changing one is a release, not a
   migration.

Settled:

1. **No joint cap for the two pools.** Uploads and fetches already share the
   store's connection pool ([RFC 4 §4.10](rfc-4-remote-tier.md#4.10%20The%20connection%20pool%20is%20derived%20from%20its%20callers)), which bounds what they put on the link
   together, and fair queuing ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)) keeps one from starving the other. A
   third bound would be a third setting with nothing measured to size it.
   Overturned by a cold-read benchmark ([§8.5](#8.5%20Performance%20targets)) whose latency under full upload
   load misses its target while the store's pool is not full.
2. **Probe flapping:** two consecutive failures turn a direction unhealthy and
   two consecutive successes turn it healthy, each second probe sent at once;
   a direction that turns unhealthy again within a minute of re-admission, or
   with a denial, waits twice as long before its next re-admission, up to 15
   minutes, under the one re-admission backoff ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)). Probes run whatever
   the traffic. A direction made unhealthy by the failure window is cleared only
   by its own evidence, so a passing shared probe cannot flip it back once per
   interval.

**Deferred**, each until a measurement asks for it: hedged cold reads
([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)); a bandwidth cap per direction, which [§2.1](#2.1%20A%20worker%20pool%20is%20the%20only%20concurrency%20control) permits only with its
interaction with the pool stated; spreading connections across the service's
addresses.

## 10. Deviations

Where the current implementation departs from this document, one line per
requirement. Each is a change to make, not a question to answer. Deviations of
the remote store itself (retries in the client, a fixed connection limit, put
integrity) are listed once, in [RFC 4 Appendix A](rfc-4-remote-tier.md#Appendix%20A%20%E2%80%94%20where%20the%20current%20code%20differs).

| # | Requirement | Implementation today |
| --- | --- | --- |
| D1 | one syncer per process ([§1.3](#1.3%20Interface)) | one syncer per share |
| D2 | two process-wide pool settings ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) | an upload window per store, adaptive by default |
| D3 | `fetch_workers` is a setting ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) | derived from the CPU count and not settable |
| D4 | health per direction; two consecutive failures, the second at once, turn a direction unhealthy; one re-admission backoff ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) | one health state for both directions; two intervals, three failures, and a separate demand timeout; no backoff |
| D5 | the uploader streams a journal reference ([§3.2](#3.2%20It%20holds%20a%20reference%2C%20not%20a%20copy)) | the block is copied into memory before a slot is free, and again for the put |
| D6 | a failed fill does not fail the read ([§4.2](#4.2%20The%20reply%20neither%20waits%20on%20the%20fill%20nor%20fails%20with%20it)) | a fill error fails the fetching caller and every joined one |
| D7 | a retry within one `Upload` writes the same name; a later attempt's orphan is found by its put intent ([§2.5](#2.5%20An%20unknown%20outcome%20is%20not%20a%20success)) | block names are random per put and no intent is recorded, so a retry leaves an orphan only a listing finds |
| D8 | one pool bounds fetches in flight ([§2.1](#2.1%20A%20worker%20pool%20is%20the%20only%20concurrency%20control)) | each read and warm run builds its own fetch group |
| D9 | one caller leaving does not cancel a joined fetch ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)) | the shared fetch runs on the first caller's context |
| D10 | fetches are joined per chunk ([§4.3](#4.3%20Concurrent%20demand%20for%20one%20chunk%20is%20one%20fetch)) | joined per chunk and starting offset |
| D11 | pre-warm never drives the journal to refusing writes ([§4.5](#4.5%20Speculation%20is%20executed%20here%20and%20decided%20elsewhere)) | a warm run fills until the journal is full |
| D12 | a transient failure triggers a probe; logs and refusals name the store ([§2.8](#2.8%20An%20unhealthy%20store%20refuses%20work)) | ticker-only probing; unhealthy logs and refusals carry no store name |
| D13 | everything but the pool sizes is fixed and derived ([§2.10](#2.10%20Two%20settings%2C%20and%20everything%20else%20fixed)) | further hard-coded queue lengths and timeouts in place of a throughput floor |
| D14 | `Close` returns once every transfer has ended ([§1.3](#1.3%20Interface)) | waits give up after a timeout; reader-side fetches are untracked |
| D15 | the syncer decides and persists nothing ([§1.1](#1.1%20Non-goals)) | the upload side decides when to carve and commits block records itself |
| D16 | no store is declared to keep blocks less safely ([§2.6](#2.6%20A%20stored%20block%20is%20observed%2C%20never%20inferred)) | a per-store durability setting, and a commit rule that branches on it |
| D17 | classes, then fair scheduling across stores and flows ([§2.9](#2.9%20Workers%20are%20shared%20fairly%20across%20flows)) | no class order across flows, per-flow queue, round robin, cap or waiter bound |
| D18 | RFC 4's closed error set, a streamed put, and the census the codec returns with a put ([§1.3](#1.3%20Interface)) | none of these exists; callers interpret service errors |
| D19 | GC relocates through a background syncer flow ([§1.3](#1.3%20Interface)) | relocation calls the remote store directly |
| D20 | a retry budget per store with full jitter; throttling holds the flow, lowers the store's throttle limit and is not failure ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) | retries live in the remote client, with no shared budget; throttling is an ordinary error |
| D21 | a throughput floor judged on the store's aggregate ([§2.4](#2.4%20Every%20transfer%20terminates%2C%20and%20reports)) | per-request timeouts; no throughput floor |
