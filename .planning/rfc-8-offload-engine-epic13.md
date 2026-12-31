# Epic 13: engine offload shared work scheduler

**Sources:** [RFC 8](../docs/internals/rfcs/rfc-8-engine.md) §6.1.1 (the scheduler, whole, as
#5877 amended it with `Key.ID`, `TenantID`, `Clock` and `Loop`, and as this pull request amends
its `Stats` and its idle sentence), the rules of §6.1 it carries out (posting never blocks, a key in at most one run),
§6.3's paused tenant and O2, §2.3's `CancelTenant` and `WaitTenant` at `Drop` and `Unbind`, §2.5's
stop step 2 (`Stop`), §13's E41 and the scheduler's half of E23, §14's `engine_queue_*` and
`engine_work_*` series, §15.2's "§6.1.1 a stuck run" over one instance, and §15.3's `ponytail:` on
table checks; [RFC 25](../docs/internals/rfcs/rfc-25-observability.md) §3.5, the watchdog loop
it turns; [RFC 24](../docs/internals/rfcs/rfc-24-resources.md) §5.1's row for background work
items; [RFC 0](../docs/internals/rfcs/rfc-0-data-lifecycle.md) §9.2, retries bounded by time;
[epic 11's document](rfc-8-offload-engine-epic11.md) D3, `Register`'s refusals.
**Track:** A.
**Epic 13 estimate: 5 subtasks, 20.5 man-days.**
**Depends on:** **S1**, interfaces frozen: epic 11's T11.1 lands `pkg/workqueue`'s surface with
stub bodies and its import walk; #5877, merged, amended RFC 8 §6.1.1 with `Loop`, `Clock`,
`TenantID` and `Key.ID [16]byte`. **S2**, where track A starts. No component, journal or store:
the package is a library over the standard library.
**Blocks:** epic 14, which registers the engine's offload and removal sources on one instance per
journal, hands it a watchdog loop, fills `JournalStats.Work` from `Stats` and turns §15.2's "§6.1.1
a stuck run" and "§8.1 removal wedge" rows green over the engine's instances; epics 16 and 18
through epic 14 (`Paused`, `CancelTenant`, `WaitTenant`, a lowered `BackoffMax`); epic 20, whose
`work_queue_stalled` condition reads `Stats.Stalled`; GC (RFC 9), which instantiates the package
unchanged.

---

## 1. Goal

Epic 13 fills the bodies epic 11 stubbed: `pkg/workqueue` dispatches background work as RFC 8
§6.1.1 specifies (§3 numbers every rule), for any component that instantiates it, holding no
durable state. At the end of the epic, §15.2's "§6.1.1 a stuck run" passes over one instance, and
epic 14 can put the engine's sources on it.

### 1.1 In scope

Every behaviour behind `pkg/workqueue`'s exported surface; the `Stats` fields this pull request
adds to §6.1.1 (D8); the package's tests, its test workload and its
fault-injecting clock; the markers of §6.1.1 and §15.3 at their code sites.

### 1.2 Out of scope

- The engine's two sources, their `Rebuild`s from `DirtyFiles` and the unfinished-removal index,
  the events that post (`Dirty`, the age tick, `Pressure`, `RemovalPending`), the rescan that
  re-derives dropped work, the limits and tenant weights the engine registers (`Deadline` 0 for
  O2, equal share budgets, a `Total` per source that holds the journal's shards and sums to RFC 13's
  fixed 262,144 entries per instance), one instance per journal, `Deps.Watchdog` and closing the
  loop after `Stop`: epic 14.
- Turning `Stats` into `JournalStats.Work` and the §14 series' labels: epic 14 fills the field, and
  the integration epic adapts it into the node's series, including keeping a cancelled tenant's
  counters (§9).
- Raising `work_queue_stalled` as an engine condition from `Stats.Stalled`: epic 20, with the
  engine's other conditions; epic 14's "§6.1.1 a stuck run" row asserts it.
- The engine's use of `Paused` for a put-unhealthy store, and of `CancelTenant` and `WaitTenant` at
  `Unbind` and `Drop`: epic 16.
- Positive-rate pacing and the pace a `Throttled` result lowers: deferred to RFC 9 with GC's sources,
  the offload plan's §6.1 ledger row "Positive-rate pacing in `pkg/workqueue`".
- Fuzz or model targets for the state table: unowned, the ledger row "Fuzz or model targets for the
  queue's keys and the pacing law"; the state table is checked by its table (rule 2).
- GC's instance, its sources and their limits: RFC 9.

### 1.3 Names used here

- **S1**, interfaces frozen: the end of epic 11, whose T11.1 lands the surface this epic fills.
- **S2**, red rows in CI: the end of epic 12; track A starts here. No red row is this epic's.
- **RFC 8 E23** and **RFC 8 E41**: invariants of RFC 8 §13 (the rebuild, and one run per key), not
  epics.
- **The integration epic**, epic 21: the node composes offload and adapts each component's
  `Stats` into its series.
- **The first part**: the journal-only engine, epics 1 to 10 of RFC 8's first plan; its profiling
  harness (`internal/prof`) and test clock (`pkg/sim`) are used here.

## 2. How the general rules apply

The rules are those of [the offload plan's §1.5](rfc-8-offload-engine-plan.md#15-general-rules-for-each-epic),
cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | `unit` tests of `pkg/workqueue` under `-race`, over `sim.TestClock` (kind 1), RFC 25's real `*monitor.Watchdog`, the package's test workload (D9) and a fault-injecting clock around `sim.TestClock` (kind 3). No engine, journal or store, and no internal interface for a test to stand in for |
| rule 2, fuzz the key and ref decoders the queue's rebuild reads | T13.1 | no decoder here: keys arrive as typed values. The state table is checked by its table, and RFC 8 §15.3's `ponytail:` goes at its code site |
| rule 3, observability follows RFC 25 | T13.1, T13.3, T13.4, T13.5 | the library owns the `engine_queue_*` and `engine_work_*` series as `Stats` fields per source and tenant (epic 11's D6); it registers no series and opens no span; epic 14 fills `JournalStats.Work` from them |
| rule 4, profiling | all | each test's parent runs under `prof.Watch` (never its subtests), which fails on a dispatcher goroutine or a run `Stop` left behind |
| rule 5, public interface and internals ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | each rule is asserted where a source meets it: the batches its `Run` receives, the `Stats` its owner reads, the liveness the watchdog answers. Concurrency under `-race` in T13.1, T13.2 and T13.5 |
| rule 6, known failures shrink | none | no row of `known.yaml` is this epic's: §15.2's "§6.1.1 a stuck run" over the engine's instances is epic 14's, and the instance half here lands green in `unit`, which keeps no known list |
| rule 7, v2 ignores v1, and the engine imports only what RFC 0 §1.2 allows | T13.1 | production files import the standard library only, as T11.1's walk holds; T13.1 also refuses `os`, `io/fs`, `net` and `database/sql` there (R2). Tests import `pkg/health` with its `monitor`, `pkg/sim` and `internal/prof` |
| rule 8, real dependencies for properties of those dependencies | none | the package has no dependency: its clock and loop are inputs, and the watchdog in its tests is RFC 25's real one |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T13.1 to T13.5 | §6.1.1's no-borrowing `decision:` at the reservation (T13.5); §15.3's `ponytail:` at the state table (T13.1); epic 11's D3 `decision:` at `Register` kept (T13.1); this document's markers as §4 names them |
| rule 10, a test must be able to fail | all | each test names the break it catches; none asserts a stub's answer |
| rule 11, a symbol is exported only if the RFC's interface uses it | T13.1, T13.4 | nothing is exported but §6.1.1's surface and D8's three `Stats` fields; the run context, the heaps and the stride passes are unexported |
| rule 12, each subtask creates only what it declares | all | each `Stats` field lands with the subtask that fills it; the test workload and the fault-injecting clock land with their first tests |

## 3. Requirements and invariants

Every obligation RFC 8, RFC 25, RFC 24 and RFC 0 place on the scheduler, numbered so subtasks and
tests can cite them. "§6.1.1" is RFC 8's unless another RFC is named; "(as amended)" means as
#5877, this pull request (D2, D3, D4, D8, D13, D14, D15) and the later change to the watchdog loop's
rules (R21, R22, R23, R24, R36, R37) amend it.

**The library**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Each component runs its own instance and the package keeps no state outside one, so one instance's stalled runs never hold up another's dispatch | invariant | §6.1.1 | T13.1 |
| R2 | The scheduler holds no state a restart needs: every item is a hint about durable state its source holds, and it writes nothing durable | MUST NOT | §6.1.1 | T13.1 |

**Keys and their states**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R3 | Posts for one key merge: the scheduler holds at most one entry per key, and a post for a pending key keeps the earlier not-before | MUST | §6.1.1, §6.1 | T13.1 |
| R4 | A post for a running key sets its redo mark and nothing else; its `Done` then moves it to pending at once if the mark is set, and to absent otherwise; while its tenant is above a shrunk reservation the key leaves instead, its mark counted in `Dropped` (D13) | MUST | §6.1.1, §13 E41 | T13.1, T13.5 |
| R5 | A key is in at most one run at once | invariant | §13 E41, §6.1 | T13.1 |
| R6 | A post for a key in backoff sets its redo mark and never moves its time earlier, so a re-derived post never resets the backoff of a key still held to `BackoffMin` | MUST NOT | §6.1.1, §13 E41 | T13.3 |
| R7 | `Post` never blocks and never grows with the bytes behind a key; it answers false when refused (D10 names the causes) or when dropped and counted | MUST | §6.1.1, §6.1; RFC 24 §5.1 | T13.1, T13.5 |
| R8 | An item whose `NotBefore` is zero is due now; none is dispatched before its not-before | MUST | §6.1.1 | T13.1 |

**Batches and completion**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R9 | A `Run` receives up to `Batch` pending items of one source, never two of one key and never one whose key is running | MUST | §6.1.1 | T13.1 |
| R10 | `done` moves its item's key at once, so one slow item holds back no other in its batch | MUST | §6.1.1 | T13.1 |
| R11 | An item its `Run` returns without `done` is a `Retry` | MUST | §6.1.1 | T13.3 |
| R12 | The outcome alone decides what follows an item; its `Err` changes nothing | MUST | §6.1.1 | T13.1 |
| R13 | A batch's successes are never retried with its failures | MUST NOT | §6.1.1 | T13.3 |

**Retries**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R14 | `Retry` and `Throttled` back the key off with jitter, doubling from its tenant's `BackoffMin` to `BackoffMax`, and `Done` resets it; this is the only backoff a source's work has; a key whose tenant is above its shrunk reservation leaves instead (D13) | MUST | §6.1.1, §6.3 O2 | T13.3 |
| R15 | Lowering a tenant's `BackoffMax` pulls each of its keys in backoff in to at most now plus the new cap; nothing else shortens the backoff of a key still held; an entry evicted in backoff loses it (D13) | MUST | §6.1.1 | T13.3 |
| R16 | `Deadline` bounds an item's retries by time, never by an attempt count; 0 retries it for as long as its source asks | MUST | §6.1.1, §6.3 O2; RFC 0 §9.2 | T13.3 |
| R17 | At its `Deadline`, or at its first dispatch after it when a pause, or no free slot for its tenant or its source, held it, an item is dispatched once more with `Expired` set and counted in `Expired` at that dispatch, never dropped silently | MUST | §6.1.1 | T13.3 |
| R18 | Every source registers `Rate` 0 while positive-rate pacing is deferred, and until then `Throttled` backs its key off as `Retry` does; `Register` refuses a `Rate` other than 0 with a panic naming the field | MUST | §6.1.1 (as amended); epic 11's D3 | T13.1, T13.3 |

**Runs that do not return**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R19 | Every `Run`'s ctx carries `RunTimeout` | MUST | §6.1.1 | T13.4 |
| R20 | A `Run` still running at twice `RunTimeout` is overdue: counted once in `OverdueRuns` (`engine_work_runs_overdue_total`), held in `Overdue` while it runs, its tenant `Stalled`, naming the source and the tenant; it keeps its slot; a run whose tenant was cancelled is overdue the same way, from its start (D15) | MUST | §6.1.1 (as amended), §14 | T13.4, T13.5 |
| R21 | A source whose entries have been due with none of them dispatched for 5 minutes is stalled too: `Stalled` is set on the tenant holding its oldest due entry; an entry's wait starts at the latest of its due time, its tenant's last resume (D7) and the end of its tenant's `Rebuild` (D10), the oldest is the one whose wait started first, the lower tenant id on a tie, and the 5 minutes count from the later of the source's last dispatch and that start; none is raised before `Start` (R23) or once `Stop` is called (R36) | MUST | §6.1.1 (as amended) | T13.4 |

**The watchdog loop**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R22 | The scheduler turns its loop (`Turn`) after each dispatch and each run's return, from the dispatcher, except while R23 withholds every report, so a dispatcher that stops turns no loop however many runs return; the dispatcher outlives `Stop` until the last run has returned | MUST | §6.1.1 (as amended); RFC 25 §3.5 | T13.4 |
| R23 | While an entry is due whose key is in no run, it withholds `Idle` if the entry's tenant and source are under their bounds, and both `Turn` and `Idle` if every slot of its source is held by an overdue run (D14: the slots of the entry's source), whatever the instance's other sources dispatch; otherwise it reports `Idle` while it waits, repeated at least every 30 s; so a lost wakeup with entries due and a slot free that no other wake repairs, or a source whose slots all hold overdue runs with such an entry waiting, fails liveness within the watchdog's 60 s; before `Start` and once `Stop` is called it withholds nothing by this rule: before `Start` it reports `Idle`, repeated at least every 30 s, whatever is due, and after `Stop` R36 and R37 say what it reports | MUST | §6.1.1 (as amended); RFC 25 §3.5 | T13.4 |
| R24 | §15.2's "§6.1.1 a stuck run", over one instance: with two tenants holding work, a `Run` of one that ignores its ctx in every slot that tenant may hold makes `work_queue_stalled` (`Stalled`) name its source and tenant within twice `RunTimeout`, `engine_work_runs_overdue_total` (`OverdueRuns`) rise, and the other tenant's work still run; every slot of a source held by overdue runs, with an entry of it due whose key is in no run, while a second source of the instance keeps dispatching, and separately one dispatch wakeup lost with entries due, a slot free and no other wakeup that dispatches, each fail liveness within 60 s | test row | §15.2; §6.1.1 (as amended) | T13.4 |

**Concurrency and fairness**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R25 | At most `Concurrency` runs per source, and per tenant at most max(1, ⌈`Concurrency` × its weight ÷ the weights of the source's tenants with work⌉), checked when a run starts, so a slow or throttled tenant holds only its own slots; a run from before a cancel counts for the tenant added back (D15) | MUST | §6.1.1 | T13.2, T13.5 |
| R26 | Under contention, sources receive dispatch in proportion to their `Weight`, and a source's tenants in proportion to theirs; a source's weight orders launches among sources with a free slot, it does not cap throughput, and no source with a free slot waits for another; a tenant that fell behind while held at its bound is owed no more than D2's limit | MUST | §6.1.1 | T13.2 |

**Reservations**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R27 | An instance holds a fixed total of entries, all of it reserved: each source its `Total`, and within it each tenant max(1, ⌊`Total` × its weight ÷ the source's weights⌋); after a cancel or a failed `Rebuild` whose recomputed reservations do not fit, D13 keeps the old ones | MUST | §6.1.1; RFC 24 §5.1 | T13.5 |
| R28 | A post for an absent key whose tenant holds its reservation is dropped and counted in `Dropped`; it never takes another tenant's entry, and no tenant borrows another's reservation | MUST NOT | §6.1.1 | T13.5 |
| R29 | The total also bounds the tenants a source serves: an addition or a reweighting that would take its source's reservations past `Total` is refused with a named cause, and a change that keeps a tenant's weight is never refused for it; a `SetTenant` that shrinks a tenant's reservation below the entries it holds drops the excess not in a run (D13), so the source's entries stay within `Total` plus its entries in runs | MUST | RFC 24 §5.1; §6.1.1 | T13.5 |
| R30 | A `Paused` tenant has none of its entries dispatched, loses none of them to the pause, and grows no backoff: a failure reported while it is paused backs the key off without doubling, and a pause moves no retry time; its entries past a shrunk reservation are evicted as any tenant's (D13) | MUST | §6.1.1, §6.3 | T13.3, T13.5 |

**Sources and tenants**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R31 | A source is registered before `Start`, its `Limits` fixed for its life, and dispatch begins at `Start` | MUST | §6.1.1 | T13.1 |
| R32 | `SetTenant` adds a tenant, running its source's `Rebuild` for it, so a tenant the node gains has its work rebuilt; or changes a tenant live, its weight, backoff and pause applying without a restart; it refuses a `Weight` below 1, a `BackoffMin` not positive and a `BackoffMax` below `BackoffMin` with an error naming the field (D10) | MUST | §6.1.1, §13 E23 | T13.1, T13.3 |
| R33 | `CancelTenant` drops the tenant's entries and cancels its runs, so no entry of the tenant is dispatched once it returns, and refuses the tenant's posts until `SetTenant`; a cancel during the tenant's `Rebuild` wins | MUST | §6.1.1, §2.3 | T13.5 |
| R34 | A `StopTenant` result acts as `CancelTenant` for its item's tenant | MUST | §6.1.1 | T13.5 |
| R35 | `WaitTenant` returns once every run of the tenant in flight at the call has returned | MUST | §6.1.1, §2.3 | T13.5 |
| R36 | `Stop` refuses dispatch, cancels every run and joins them; the dispatcher raises no new 5-minute stall and turns the loop at each run's return until the last one | MUST | §6.1.1 (as amended), §2.5 | T13.1, T13.4 |
| R37 | `Stop` is bounded by its ctx: a run that ignores its cancel leaves `Stop` returning the ctx's error at its end, with nothing dispatched after the call; the scheduler repeats `Idle` at least every 30 s until its last run has returned or a `Stop` returns that error, and from then only a late run's return turns the loop | MUST | §6.1.1 (as amended), §2.5 | T13.1, T13.4 |
| R38 | `Stats` reports, per source and tenant, the entries pending, in backoff and running, the runs in flight, the overdue runs, the age of the oldest entry due and not dispatched, the items dropped and expired, and the time the last run returned, a cancelled tenant's row kept while a run of it is in flight (D15): the `engine_queue_*` and `engine_work_*` series the library owns | MUST | §6.1.1 (as amended), §14 | T13.1, T13.3, T13.4, T13.5 |

## 4. Decisions this epic takes

- **D1, a batch holds one tenant's items, oldest due first.** §6.1.1 says "one source" and leaves
  the tenant open. One tenant per batch is what lets per-tenant concurrency count runs (R25), lets
  `CancelTenant` cancel a tenant's runs without touching another's, and matches the engine's pass,
  which serves one shard. Changing it after epic 14 would rewrite the engine's `Run`, which assumes
  one shard. No marker: the doc comment of `Run` says it. Prior art: client-go's workqueue hands
  out one key at a time, oldest first (from memory); none found for batches.
- **D2, fairness is two-level stride scheduling, counted in items.** Each source holds a pass
  advanced by the items it was given ÷ its `Weight`, and each of its tenants a pass advanced the
  same way by the tenant's weight; the dispatcher serves the lowest pass at each level, among those
  with an entry dispatchable now (R23). Each level keeps a floor, the highest pass it has picked,
  taken before the pick advances it; a source or tenant that becomes active joins at the higher of
  its own pass and the floor, so idle time earns no credit and emptying a queue lowers no pass.
  Active means having an entry due, its key in no run, held back by a bound or not: a run in flight
  with no entry due does not count, though it does for the tenant's bound (D13). One long held at a
  bound with entries due was never idle: once freed it catches up, within its bounds, a source in
  full and a tenant up to a limit. A tenant's pass is never further below its source's floor than
  `Concurrency` full batches of the source's lightest tenant with work, `Concurrency` × `Batch` ÷
  that tenant's weight: up to that it is owed all it is behind by, and the rest is dropped, its
  entries still queued. Without the limit, tenants freed together, whose bounds can add up to every
  slot of the source, keep a third with work due waiting for longer the longer they were held. The
  cost is that a tenant held for long, even through no fault of its own, does not get every turn
  back; and with uneven weights, a tenant whose share fills its bound can get a little less than
  that share when run lengths vary. The limit counts the lightest tenant's batches because a heavy
  tenant's own are a smaller distance in pass, which would bend the split by weight (R26). A source
  needs no limit: each has its own slots, so one catching up keeps no other waiting. `decision:` at
  the limit, withdrawn if a tenant's work is shown passing its age bound for want of the turns not
  given back. `ponytail:` at the pick: it scans a source's tenants, O(tenants) per dispatch, and
  counts items, not `Cost`, so a source whose items are heavier gets more work per share; upgrade to
  a heap of passes when a profile at the engine's 10⁴ shares shows the scan, and to `Cost` with
  positive-rate pacing (RFC 9), which gives `Cost` its first reader. Prior art: Waldspurger and
  Weihl's stride scheduling (1995) and Linux CFS's placement of a waking thread at the minimum
  virtual runtime (from memory).
- **D3, jitter is a hash, not a random source.** `New` takes no random source and §6.1.1 freezes
  it, so the delay of a key's n-th consecutive failure is drawn between d/2 and d, and never below
  `BackoffMin`, where d is `BackoffMin` doubled n times and stopped at `BackoffMax` (doubling stops
  at the cap, so no failure count overflows it). The draw is lo + h mod (hi − lo + 1), where lo and
  hi are the two ends of that range and h is the 64-bit FNV-1a hash of the key and then n; the
  remainder is used, not the high bits, which n barely moves. So the first retry waits between
  `BackoffMin` and twice `BackoffMin`, and a retry at the cap between half of `BackoffMax` and
  `BackoffMax`. Two keys failing together spread apart, a
  test knows every delay exactly, and no global state is read. RFC 3's epic 4 breakdown (#5998, its
  D3) takes the same kind of rule for the syncer's retries, as the user decided: an FNV-1a hash of
  the store, the block name, the retry's kind and its attempt. `decision:` at the delay
  function, withdrawn if a measurement shows keys of one tenant retrying in lockstep. Prior art:
  "equal jitter" in AWS's "Exponential Backoff And Jitter" (from memory).
- **D4, a `Deadline` counts from the key's first failure since it last left.** The clock starts at
  the first `Retry` or `Throttled` after the key entered or after its last `Done`, also when that
  failure is reported during a pause, and a pause neither stops nor extends it; a failure whose
  next delay would end past the deadline is due at the deadline instead. `Expired` is decided at the
  dispatch: an item whose deadline has passed when it is dispatched carries `Expired` and is counted
  then, so a retry held past its deadline by a pause, or by no free slot for its tenant or its
  source, is the `Expired` dispatch once it runs, and nothing is counted while it is held.
  Whatever that run reports, the key leaves,
  unless its redo mark is set and its tenant is not above a shrunk reservation (D13), in which
  case it is pending at once as new work, with no failure
  counted and no deadline running. `decision:` at the expiry,
  withdrawn if GC, its first source with a deadline, needs an expired item kept. Prior art: none
  found. The engine registers 0, so only GC's sources meet it.
- **D5, one wait on the clock per instance, and a run's deadline on it.** `Clock.After` has no
  stop, and `context.WithTimeout` runs on real time, which a test clock cannot advance. So the
  dispatcher holds one wait, set for the earliest of: the next not-before, the next backoff end, the
  earliest run deadline or overdue point, the 5-minute stall point and the 30-second heartbeat. A
  pass keeps the wait already set if its time is still to come and no later than that, and sets a
  new one otherwise. So a wait can end with nothing left to do: that pass reports like a heartbeat
  and dispatches nothing. Each run gets an unexported context whose `Deadline` is the clock's start
  of the run plus `RunTimeout`, built from two standard ones: a `context.WithCancelCause` of its
  tenant's (T13.5; the scheduler's until then), which keeps the cause and answers `Value`, and a
  `context.WithCancel` child of that one, which gives `Done`, and `AfterFunc` through
  `context.AfterFunc`. When the run returns the first is cancelled, and its child with it, so
  neither stays attached to the tenant's. The dispatcher cancels the first with the cause
  `context.DeadlineExceeded` when its wait passes the deadline. The run's `Err`, and that of every
  context derived from it, is then `context.DeadlineExceeded`, as under `WithTimeout`, so a store
  call under a derived context does not take a timeout for a shutdown; it is `context.Canceled` when
  the tenant's cancel or `Stop` came first. It takes two because Go copies an inner context's own
  error, `context.Canceled`, into a derived one when the context `Value` finds is the one whose
  `Done` the run's returns; here they differ, so Go asks the run's context for its `Err`, and
  through `AfterFunc` starts no goroutine for a context derived directly from it. Rejected: a `Done`
  channel of its own, which costs a goroutine per derived context, or panics in the `context`
  package with `AfterFunc` on the inner one, whose callback can run before `Err` is set. Due times
  are kept on the clock's `Elapsed`, a `NotBefore` converted once at `Post`, so a step of the wall
  clock moves no entry. `ponytail:` at the wait: an `After` replaced by an earlier one stays
  armed until its time passes, a heartbeat at most, one for each pass that needed an earlier time
  than the wait then kept; upgrade to a clock with a stoppable timer if a profile shows them.
  Prior art: benbjohnson/clock's mock `WithTimeout` (from memory).
- **D6, the idle heartbeat never dispatches.** The scheduler wakes at least every 30 s to repeat
  `Idle`, and that wakeup only reports: it dispatches nothing. Neither do the wakeups at a run's
  deadline, at twice it and at the 5-minute stall: a timer dispatches only once the next due time the
  last pass saw is reached, even if the wait was armed for the heartbeat and handled late. An entry
  that was already due when a pass first saw it, as one posted due whose `Post` wake was lost, sets no
  such time. An event such as a post, a return or a resume always wakes a pass that dispatches. A
  heartbeat that dispatched would turn a lost wakeup into a hidden 30-second delay,
  which RFC 25 §3.5's decision says the work scheduler must not do: it is the one loop whose lost
  wakeup fails liveness. `decision:` at the heartbeat, overturned with RFC 25's decision. Prior art:
  none found.
- **D7, a paused tenant's entries are not due.** The pause drops none of them (R30), but they are
  excluded from `OldestPending`, from the idle rule (R23) and from the 5-minute stall (R21): pausing
  is the consumer's answer to an outage that its own condition reports, and a deliberate pause must
  not fail liveness or raise `work_queue_stalled`. Once the tenant resumes, an entry that came due
  before counts for the stall from the resume, so a pause raises none as it ends. `decision:` at the
  due test, withdrawn if a pause ever outlives the outage that caused it unnoticed. Prior art: none
  found.
- **D8, `Stats` gains `Runs`, `OverdueRuns` and `Stalled` (the user's decision, 2026-11-26).** The
  frozen `Stats` cannot feed three of the things §14 and §6.1.1 ask of it. `Running` is one count,
  but §14 reports both the entries in the running state (`engine_queue_entries{state}`) and the runs
  in flight (`engine_work_runs_inflight`), which differ once a run holds a batch. `Overdue` is a
  gauge of runs overdue now, but `engine_work_runs_overdue_total` is a counter, and a gauge misses a
  run that returns between two reads. And no `Stats` field tells when a source last dispatched, so
  a reader cannot raise `work_queue_stalled`'s 5-minute half at all: `OldestPending` reaching 5
  minutes does not mean nothing was dispatched for 5 minutes. This pull request amends §6.1.1:
  ```go
  type Stats struct { // per source and tenant
      Pending, Backoff, Running, Runs, Overdue int // entries by state; Runs: runs in flight; Overdue: runs overdue now
      OldestPending                            time.Duration
      Dropped, Expired, OverdueRuns            uint64 // OverdueRuns: runs that passed twice RunTimeout, each counted once
      Stalled                                  bool   // work_queue_stalled: a run of the tenant overdue, or the source's due entries undispatched for 5 minutes, the longest wait the tenant's
      LastDone                                 time.Time
  }
  ```
  The scheduler decides the stall, the engine's epic 20 and GC turning `Stalled` into their
  `work_queue_stalled`, and the rule stays in one place. Rejected: a per-source `LastDispatch` that
  each consumer turns into the condition, which copies the 5 minutes and the rule into the engine
  and GC; and turning `Overdue` into the counter with `Running` counting runs, one field smaller but
  losing §14's running entries and a reader's way to tell one stuck run from five. Changing it after
  epic 14 fills `JournalStats.Work` would touch each reader. No marker.
- **D9, the tests drive the scheduler with a workload, not a double.** The scheduler calls a
  `Source`; it relies on it for nothing but the work. The package's one test workload,
  `source_test.go`, delivers each batch it is handed on a channel (the scheduler's output) and
  answers each item with the outcome, the block or the late `done` the test hands it (the test's
  input, as RFC 8 §15.2's row asks of a run that ignores its ctx). It stands in for no dependency, so
  it has no conformance suite. Tests synchronise on those channels and on a per-instance hook, set
  from `export_test.go`, that delivers the end of each dispatcher pass, since D5's single wait has
  no duration a test could name to `sim.TestClock.Armed`, and on a second hook there that delivers
  each launch in order; a test that shows nothing was dispatched advances the clock past the
  deadline and waits for that pass rather than for time. That hook wakes the dispatcher, which would
  hide a lost wakeup, so T13.4's tests wait with `synctest.Wait` instead. A lost wakeup is a kind-3
  wrapper around `sim.TestClock` that forwards one `After` to the inner clock, so the test's view of
  armed waits stays true, and returns a channel that never closes. A lost `Post` wake is a third
  hook in `export_test.go`, which holds the dispatcher while the test takes that wake away. Liveness
  is RFC 25's real `*monitor.Watchdog`, which fails strictly past 60 s, so the liveness legs advance
  past it. Prior art: none found.
- **D10, what `SetTenant` and `Post` refuse, and when a `Rebuild` runs.** `Post` answers false for
  an unknown source or tenant, a cancelled tenant and a stopped scheduler, and for a drop; nothing
  else refuses. `SetTenant` adding a tenant runs `Rebuild` without the scheduler's lock, so posts to
  other tenants never wait on it; the tenant's own posts during it, its `Rebuild`'s and any other,
  are staged as entries are held: a post for a staged key merges into it, and a post for a new key
  past the tenant's reservation is dropped and counted, so staging holds at most the reservation; the
  staged entries take effect when `Rebuild` returns nil, and count for the 5-minute stall (R21) from
  that instant at the earliest, as a resumed tenant's do from its resume (D7): until then the
  scheduler holds nothing it could dispatch for the tenant. A `Rebuild` error leaves the tenant
  absent, its staged entries dropped, so the caller sees one state for one answer and retries the
  whole call; a `SetTenant` for a tenant whose `Rebuild` still runs returns an error and changes
  nothing, so the caller retries; a `CancelTenant` during the
  `Rebuild` marks it cancelled, and `SetTenant` then returns `context.Canceled` and adds nothing.
  `SetTenant` refuses, before any change, a `Weight` below 1 (a reservation and a stride pass divide
  by it), a `BackoffMin` not positive (a delay doubling from 0 stays 0 and retries a failing key in a
  hot loop) and a `BackoffMax` below `BackoffMin`, with an error naming the field rather than a
  panic, since the backoff comes from settings (`offload.retry_*`). No marker. Prior art: none found.
- **D11, `Result.Err` is the source's to report.** `New` takes a clock and a loop, no logger or
  sink, so the scheduler reads only the outcome (R12) and drops `Err`; the source that set it holds
  its own logs and conditions, as the engine's do. `decision:` at `done`, withdrawn if a consumer
  needs the scheduler to keep the last error per tenant. Prior art: none found.
- **D12, misuse panics, as epic 11's D3 decides for `Register`.** `Register` after `Start`, a `done`
  for an index outside its batch, a second `done` for one item, or one after its `Run` returned is
  a programming error of the source and panics naming it (a `done` from a run of a cancelled
  tenant is not: T13.5 ignores it, and it frees nothing: a key held by such a run is not
  dispatched for the tenant added back until that `Run` returns); nothing a setting or a peer
  controls reaches one. Kept under D3's `decision:` at `Register`. Prior art: `sync.WaitGroup`'s
  negative counter panic (from memory).
- **D13, the reservations never exceed the total.** A tenant "with work" (R25) has an entry due or a
  run in flight, one from before a cancel included (D15); a reservation (R27) divides by the
  weights of all the source's tenants, since it
  must not move with load. R27's floor of one entry per tenant can take the sum of a source's
  reservations past its `Total` when weights are uneven, which RFC 24 §5.1's "all of it reserved"
  forbids, so `SetTenant` refuses an addition or a reweighting that would, naming the source and its
  total (R29): the strict total holds, and with equal weights any number of tenants up to `Total`
  fits. An addition or a reweighting that shrinks a tenant's reservation below the entries it holds
  drops the excess at once, counted in `Dropped` as a post past the reservation is: pending entries
  first, then entries in backoff, latest due first, never an entry in a run; an entry in a run whose
  tenant is still above its reservation leaves when its item reports, whatever it reports, counted
  in `Dropped` if its redo mark was set, or if it failed (`Retry` or `Throttled`) and was not
  `Expired`. Pausing itself drops no
  entry; a paused tenant's entries past a shrunk reservation are evicted as any tenant's. A cancel,
  or an addition undone by a failed `Rebuild`, is never refused: where the reservations recomputed
  for the tenants left would pass `Total`, which uneven weights allow, those tenants keep the
  reservations they had until a later recompute fits. Evicting nothing would let the entries grow
  past `Total`: with equal weights, each tenant added after the others filled their reservations
  keeps them full, so `Total` × (1 + ½ + … + 1/N) entries for N tenants, about 25 for a `Total` of
  12 and four tenants, against RFC 24 §5.1's fixed total. The sources re-derive what is dropped
  (§6.1.1); a key evicted in backoff, or one that fails while its tenant is above its reservation,
  loses its backoff, its failure count and its deadline clock, so its re-derived post is new work,
  due at once. Ceiling: the source holds at most `Total` plus its entries in runs, at most
  `Concurrency` × `Batch`, the excess only until those items report. `decision:` at the reservation,
  beside §6.1.1's no-borrowing one, withdrawn if a consumer needs more tenants than the formula
  fits. Prior art: none found.
- **D14, an entry waits for its source's slots (the user's decision, 2026-11-26).** R23 lets the
  scheduler report idle "while every slot it waits for holds a run that is not overdue". Read as
  the entry's tenant's slots, one tenant whose runs all hang withholds `Idle` for the whole
  instance, and once the other tenants drain, liveness fails and the node restarts for one stuck
  shard, against §6.1.1's "a slow or throttled tenant holds only its own slots" and RFC 25 §3.5's
  "no dependency fails liveness". Read as the source's slots, the idle rule withholds `Idle` only
  for a lost wakeup or a source whose every slot is overdue, which is exactly §15.2's row; one
  tenant's stuck runs raise `Stalled` (R20) and stay visible. Ceiling, named in the `decision:`:
  R25's bound divides by the tenants with work, so once the others drain the hung tenant's bound
  grows to the whole `Concurrency`, its next due keys take the free slots and hang too, and the
  source reaches every slot overdue, which fails liveness under either reading. One hung tenant is
  spared only while another tenant holds work. The ceiling is recorded and R25's bound is not
  changed to lift it. Rejected: the tenant's slots, under which a single shard whose store hangs
  every run restarts the node once the other shards drain. RFC 8 §6.1.1's idle sentence, and RFC 25
  §3.5's restatement of it, say R23's rule: idle unless an entry is due whose key is in no run, and
  either its tenant's and its source's bounds let it dispatch or every slot of its source is
  overdue; the earlier wording, "every slot of the entry's source", withheld `Idle` for a tenant at
  its own bound while its source had a slot free. In the second case it withholds `Turn` too: the
  instance has one loop, and a turn for another source would hide a source that dispatches nothing
  until one of its runs returns, which nothing else reports on its own before epic 20. Its cost,
  named in the `decision:` too: a dependency that hangs calls which ignore their ctx restarts the
  node again and again, even while another source works. `decision:` at the idle rule, withdrawn
  if, once epic 20 raises `work_queue_stalled`, such restarts are seen to cost clients more than the
  stalled source does. Prior art: none found.
- **D15, a run counts for its tenant until it returns.** A cancel cannot end a run that ignores its
  ctx, and the tenant can be added back while the run is in flight, as RFC 8 §2.5's abandoned drain
  does. Until it returns, the run counts for its `TenantID`, the tenant cancelled or added back
  meanwhile. Once the tenant is added back the run takes one of its slots (R25). While the tenant is
  absent the run takes a slot of its source only, and the tenant's weight is not among the weights
  R25 divides by. The run is overdue as any other, at twice `RunTimeout` from its start (R20), and
  `Stats` keeps the tenant's row, its counters included, so an operator sees a stuck run whose
  tenant is gone. The row leaves with the last such run, or stays with the tenant if it was added
  back, its counters going on. A key the run holds needs no field of its own: the entry posted for
  it since is in `Pending` and `OldestPending` and counts for the 5-minute stall (R21), but
  withholds no report under either half of R23: it waits for its key, not for a slot. The run holds
  no part of the reservation, since the cancel dropped its entries. Rejected: counting the run for
  its source alone, under which repeated cancels and additions over runs that hang let one tenant
  take every slot of the source. Accepted cost: at a bound of 1, a run that never returns keeps its
  tenant from dispatching after the addition, visible as `Stalled`, as the same run does with no
  cancel. No marker.

## 5. Target tree

On `develop`.

```text
pkg/workqueue/
  workqueue.go        T11.1  the surface; T13.1 New, Register, Start, Post, Stop, Stats filled, Stats gains Runs; T13.4 OverdueRuns, Stalled
  entry.go            T13.1  a key's states and the merge of posts (§15.3's ponytail: here); T13.3 backoff and expiry
  dispatch.go         T13.1  the dispatcher, its one wait, batches and done; T13.2 concurrency and stride passes; T13.4 Turn, Idle, the heartbeat
  backoff.go          T13.3  the jittered delay (D3)
  run.go              T13.1  a run's goroutine and context; T13.4 the deadline on the clock (D5), overdue, stall and the stop mode
  tenant.go           T13.1  SetTenant's add and change; T13.4 the instants of the last resume and of the Rebuild's end; T13.5 reservations, CancelTenant, StopTenant, WaitTenant
  imports_test.go     T11.1  the walk; T13.1 refuses os, io/fs, net and database/sql in production files
  export_test.go      T13.1  the per-instance dispatch-pass hook (D9); T13.2 its launch hook; T13.4 the hook that loses a wake
  source_test.go      T13.1  the test workload (D9)
  clock_test.go       T13.4  the clock that loses one After (kind 3)
  state_test.go       T13.1  the state table, merges, batches, done, Stop; T13.4 TestStopBoundedByCtx
  fair_test.go        T13.2  concurrency bounds and shares
  backoff_test.go     T13.3  backoff, deadlines, pausing
  liveness_test.go    T13.4  run deadlines, overdue, stall, the watchdog rules and §15.2's stuck run
  tenant_test.go      T13.5  totals, drops, the tenant bound, cancel, StopTenant, wait
docs/internals/rfcs/rfc-8-engine.md   this pull request: §6.1.1's Stats gains Runs, OverdueRuns and Stalled (D8);
                                      its idle sentence states R23's rule (D14); a run
                                      counts for its tenant until it returns (D15); its
                                      shares, backoff, deadline and reservation rules say
                                      what D2, D3, D4 and D13 decide
```

## 6. Subtasks

### T13.1 Keys, posts, batches and `Stop`

**Subtask T13.1 estimate: 5 man-days.**

- **Track:** A. **Depends on:** S1, S2.
- **Covers:** R1, R2, R3, R4, R5, R7, R8, R9, R10, R12, R18, R31, R32, R36, R37, R38.
- **Deliverables:** the bodies of `New`, `Register` (epic 11's D3 refusals, `Register` after
  `Start` added, D12), `Start`, `Post`, `SetTenant` for a new tenant (its `Rebuild` outside the
  lock, D10) and for a changed one (stored, read by T13.2 and T13.3), `Stop` and `Stats`; one
  dispatcher goroutine per instance, woken by a one-slot channel and by D5's one wait; entries per
  tenant in a map with a heap by due time (D1); the state table of §6.1.1 for absent, pending and
  running, `Done` moving a key to absent or, with its redo mark, to pending; one goroutine per run,
  whose context `Stop` cancels; `done` applied at once under the scheduler's lock, `Err` dropped
  (D11). `Retry`, `Throttled` and an item returned without `done` move to backoff with T13.3, so
  T13.1's tests answer `Done`. `Stats` fills `Pending`, `Running` (entries in a run),
  `OldestPending` and `LastDone`, and `Runs`, which `workqueue.go`'s `Stats` gains here (D8), with
  epic 11's export pin updated to match. The test workload, the dispatch-pass hook and the import
  walk's refusals (D9). Consumed by every later subtask and by epic 14, which registers its sources.
- **Acceptance criteria:**
  - Each row of §6.1.1's state table for absent, pending and running moves a key as the table says,
    and a post never makes two entries of one key.
  - A batch has at most `Batch` items, of one tenant, oldest due first, none of a running key, none
    before its not-before.
  - A slow item in a batch holds back no other: the others' keys move when their `done` arrives.
  - `Post` called from many goroutines while runs complete returns without waiting on a run or on
    another tenant's `Rebuild`.
  - `Stop` returns once every run has returned, its context cancelled; with a run that ignores its
    cancel, it returns its ctx's error at the ctx's end and dispatches nothing more.
  - Two instances are independent: one whose runs block dispatches nothing of the other's.
- **Tests:** at the batches the test workload receives and at `Stats`, over `sim.TestClock`
  (kind 1), each test's parent under `prof.Watch`: a table of the state table's rows, each a post or
  an outcome and the state the key reaches, read back from `Stats` and the next batch (catches a
  merge that makes a second entry, R3, or a redo lost, R4); `TestOneRunPerKey`, a `-race` test where many
  goroutines post the same keys while the workload records each key's concurrent runs, failing on
  two at once (catches R5's violation, RFC 8 E41; epic 14 relies on it and does not repeat it); a batch with one item blocked and the rest done, whose keys
  are posted again and dispatched while it blocks (catches done applied at the run's return, R10);
  a tenant's `Rebuild` held while its source posts the same key twice: once released, one entry
  for it (catches staging that does not merge, D10); a second `SetTenant` for that tenant while
  its `Rebuild` is held, refused and running no second `Rebuild` (D10);
  a batch of 3 items counted in `Runs` as 1 and in `Running` as 3 (catches the two counts merged,
  R38); a post with a future `NotBefore`, dispatched only once the clock passes it (R8); `Post` from
  64 goroutines while every run is blocked and another tenant's `Rebuild` is held, each call
  returning (catches a post that waits on the dispatcher or a `Rebuild`, R7); two instances, one
  with a run blocked, the other dispatching (R1); `Stop` with runs in flight, `prof.Watch` failing if
  one is left (R36), and `Stop` with a run ignoring its cancel, returning `context.DeadlineExceeded`
  from a ctx the test ends (catches a `Stop` that hangs, R37); an `Err` with `Done`, the key leaving
  as for a `Done` without one (R12); `Register` with each refused limit, and after `Start`,
  panicking with the field named (R18, R31); the import walk with a planted `os` import (R2). No
  test double.
- **Rules:** rule 2 and rule 9: §15.3's `ponytail:` at the state table, naming "one entry per key"
  as the property a model target would check; D5's `ponytail:` at the wait.

### T13.2 Concurrency and fair shares

**Subtask T13.2 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T13.1.
- **Covers:** R25, R26.
- **Deliverables:** in `dispatch.go`, the per-source and per-tenant run bounds of R25, the tenants
  with work counted as D13 says, and D2's two-level stride passes with its `ponytail:` and its limit
  on what a tenant catches up, with its `decision:`; in `export_test.go`, D9's launch hook. Consumed by
  T13.4, whose stuck-run row needs a tenant's slots bounded, and by epic 14's tenant weights.
- **Acceptance criteria:**
  - A source never has more than `Concurrency` runs, and no run starts that takes a tenant past
    R25's bound, while tenants gain and lose work; runs already in flight when a bound falls finish.
  - With two sources of weights 1 and 3 and work queued for both, and a free slot for every batch,
    the first 400 items launched split within one batch of 1 : 3; tenants of one source, all with
    work queued and competing for its slots, split by their weights within one batch when their runs
    return in order (D2).
  - A tenant that was idle does not take more than its share when it gains work.
  - The items that two tenants held at their bounds, then freed together, take ahead of a third with
    work due stay under a bound that does not depend on how long the two were held (D2's limit).
  - If T13.5 merged first, this subtask adds what T13.5's criteria leave to the second to merge: a
    run from before a cancel counted in R25's bound, with its test.
- **Tests:** at the batches the workload receives, the order between sources read at D9's launch
  hook, since batches reach the workload from their own goroutines: a table of weights and tenant
  counts, each asserting the in-flight maximum per source and per tenant (catches a missing or
  rounded-down bound, R25); the first 400 items launched of two sources, each with a free slot, and
  a contended run of three tenants of one source, their runs returning in order, counting the items
  of each against its weight within one batch (catches a dispatcher that serves in arrival order,
  R26); a tenant idle for 100 dispatches, then posting, whose next 20 dispatches stay within its
  share (catches credit for idle time); the same for a tenant, and for a source, that has only a run
  in flight and no entry due through the 100 (catches active read as D13's "with work"); two tenants
  with full batches queued, held while others are served, then freed together as a third gains work,
  the third served within one fixed number of batches after two holds that both pass D2's limit, one
  many times longer than the other (catches a catch-up with no limit, D2). No test double.
- **Rules:** rule 9: D2's `ponytail:` and `decision:`.

### T13.3 Backoff, deadlines and pausing

**Subtask T13.3 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T13.1.
- **Covers:** R6, R11, R13, R14, R15, R16, R17, R18, R30, R32, R38.
- **Deliverables:** the backoff state of §6.1.1's table, a post there setting redo and never moving
  its time; `Retry`, `Throttled` and an item returned without `done` backing off by D3's delay, with
  its `decision:`; `Done` resetting the key's attempt count; a lowered `BackoffMax` in `SetTenant`
  pulling the tenant's backed-off keys in; `Deadline` and `Expired` as D4 says, with its
  `decision:`; `Paused` holding entries undispatched and, by D7, not due, with its `decision:`.
  `Stats` fills `Backoff` and `Expired`. Consumed by T13.4 (the stall skips paused tenants), epic 14
  (`offload.retry_*`, the pressure cap) and epic 16 (the pause).
- **Acceptance criteria:**
  - A key failing n times waits D3's delay before each retry, never above `BackoffMax`, and its
    first wait after a `Done` is the first again.
  - A post to a key in backoff, from the key's source or a rebuild, never brings its retry earlier;
    lowering `BackoffMax` brings every backed-off key of the tenant to at most now plus the new cap,
    and raising it moves none.
  - A batch with one `Retry` and two `Done`s retries only the first.
  - With a `Deadline`, the item's last dispatch carries `Expired`, `Expired` counts it once, and the
    key leaves whatever that run reports; with `Deadline` 0 a key failing 10⁵ times is still
    retried, each wait, once at the cap, between half of `BackoffMax` and `BackoffMax`.
  - A paused tenant's entries stay through any number of ticks while its reservation
    holds them (D13), none dispatched; a pause moves no
    retry time and grows no failure count, a key whose retry time passed during the pause is due
    when the pause lifts, a failure reported during the pause waits the delay of the last failure
    counted, or of the first if none was, and dispatch resumes with every entry when the pause lifts.
  - If T13.5 merged first, this subtask adds what T13.5's criteria leave to the second to
    merge: the backoff leg of D13's eviction and the count of a `Retry` or a `Throttled` above the
    reservation, each with its test.
- **Tests:** at the batches and `Stats`, on `sim.TestClock`, advancing it to each expected retry
  and to one tick before it: `TestBackoffDoublesToItsCap`, the delays of ten consecutive failures
  against D3's formula (catches a delay that does not double, is not capped, or ignores the key,
  R14); the delay at the 10⁵-th
  failure, at most `BackoffMax` and positive (catches an overflowing doubling, R16); `TestPostNeverShortensBackoff`, a post
  during backoff, the key not dispatched before its time (catches a post that resets the backoff,
  R6; with the test above, the backoff epic 14 relies on); a
  lowered and a raised cap (R15); a batch of mixed outcomes and one item left without `done` (R11,
  R13); a `Deadline` of 10 min with every run failing, the `Expired` item seen once and counted
  (R17); a retry paused across its deadline, not dispatched and not counted while paused, then
  dispatched once with `Expired` set and counted when the pause lifts (catches a count without its
  dispatch, or an ordinary retry after the deadline, R17, R30); a `Throttled` key backing off
  exactly as a `Retry` one (R18); a paused tenant with 100
  entries across ten heartbeat periods, then unpaused (catches an entry dropped or dispatched while
  paused, R30), and a key in backoff after its n-th failure, paused across its retry time,
  dispatched when the pause lifts and failing again, whose next delay is the delay of failure
  n + 1 however long the pause lasted (catches backoff grown while paused, R30); a run in flight
  when its tenant is paused that reports `Retry`, whose key waits the delay of its current failure
  count, or of the first failure if it has none (catches a failure counted during a pause, R30);
  `SetTenant` changing `BackoffMin`
  live, the next failure using it (R32); a table of `SetTenant` calls with `Weight` 0 and −1,
  `BackoffMin` 0 and a `BackoffMax` below `BackoffMin`, each refused naming its field and the
  tenant unchanged (catches a division by zero or a hot-loop retry, R32, D10). No test double.
- **Rules:** rule 9: D3's, D4's and D7's `decision:` markers.

### T13.4 Overdue runs, stalls and the watchdog loop

**Subtask T13.4 estimate: 5 man-days.**

- **Track:** A. **Depends on:** T13.2, T13.3.
- **Covers:** R19, R20, R21, R22, R23, R24, R36, R37, R38.
- **Deliverables:** in `run.go`, D5's run context on the clock; the overdue check at twice
  `RunTimeout`, the run keeping its slot; the 5-minute stall per source over due entries, paused
  ones excluded, from the later of the source's last dispatch and the start of its oldest entry's
  wait, which is the latest of the entry's due time, its tenant's last resume and the end of its
  tenant's `Rebuild` (R21, D7, D10), set on the tenant with that entry; the stop mode, in which the
  dispatcher dispatches nothing, turns the loop at each return until the last run's, and repeats
  `Idle` only until the last run has returned or a `Stop` returns its ctx's error (R36, R37), with
  `TestStopBoundedByCtx` changed to expect it.
  In `dispatch.go`, `Turn` from the dispatcher after each dispatch and each run's return it handles,
  `Turn` and `Idle` withheld by R23's rule as D14 reads it, with its `decision:`, `Idle` alone
  repeated before `Start` (R23), and the 30-second heartbeat that reports only (D6), with its
  `decision:`; `workqueue.go`'s `Loop.Idle` comment, now
  "waiting, with no entry due", says R23's rule, and `Loop`'s says when it is closed (§6.1.1).
  `workqueue.go`'s `Stats` gains `OverdueRuns` and `Stalled` with their comments (D8); `Stats` fills
  `Overdue`, `OverdueRuns` and `Stalled`. The fault-injecting clock of D9 in `clock_test.go`, and
  D9's hook that loses a `Post` wake in `export_test.go`. Consumed by epic 14, which hands each
  journal's instance its loop and runs the row over the engine's instances, and epic 20.
- **Acceptance criteria:**
  - Every run's `ctx.Deadline()` is the clock's start of the run plus `RunTimeout`, and `ctx.Err()`,
    a derived context's too, is `context.DeadlineExceeded` once the clock passes it, unless a cancel
    came first (D5).
  - A run that ignores its ctx is overdue at twice `RunTimeout`, not before: `OverdueRuns` rises by
    one, `Overdue` is 1 until it returns, `Stalled` holds for its tenant only, and its slot is not
    reused.
  - A source whose due entries wait 5 minutes with none dispatched is `Stalled` on the tenant whose
    entry's wait started first (R21); a paused tenant's entries raise nothing, and count from the
    resume, as entries staged during a `Rebuild` do from its end; this stall clears at the
    next dispatch or at `Stop`.
  - An idle instance, a busy one whose slots hold runs that are not overdue, and one whose only
  waiting entries are a paused tenant's (D7), its slots free or all overdue, keep the watchdog live;
  §15.2's "§6.1.1 a stuck run" passes over one instance, each assertion of R24.
  - Before `Start`, with entries due, `Live` holds, nothing is dispatched and nothing is `Stalled`
    (R21, R23).
  - `Live` holds while `Stop` waits, fails within 60 s of the last report once a `Stop` has given
    up, and holds for 60 s more after each late return (R36, R37).
  - If T13.5 merged first, this subtask adds what T13.5's criteria leave to the second to merge: the
    overdue run of an absent tenant and the key a cancelled run holds, each with its test, and the
    tenant's cancel in the test of a run's `ctx.Err()`.
- **Tests:** at `Stats`, the workload's runs and RFC 25's real `*monitor.Watchdog` on the same
  `sim.TestClock`, each advance waited out with `synctest.Wait`, not with the dispatch-pass hook,
  which wakes the dispatcher (D9), and no test duration equal to the 30-second heartbeat:
  - a run blocked on a channel, the clock advanced to twice `RunTimeout` less a nanosecond and then
    past it (catches an overdue reported early or not at all, or counted twice, R20); its slot
    still held, the tenant's next entry waiting (catches a reclaimed slot);
  - a run that reads `ctx.Err()`, and that of a context derived from it, at the deadline (catches a
    real-time deadline, or a timeout read as a cancel, R19), and both still `context.Canceled` past
    it when the tenant's cancel or `Stop` came first (catches a cancel read as a timeout; the one of
    T13.4 and T13.5 that merges second adds the tenant's cancel); a thousand contexts derived
    directly from it add no goroutine (catches a lost `AfterFunc`, D5);
  - with `RunTimeout` 10 min, so no run is overdue, a source held at its concurrency by long runs:
    `Stalled` false at 5 minutes less a nanosecond, true past 5 minutes on the tenant whose entry
    came due first, and false with that tenant paused (catches the 5-minute half missing, measured
    per tenant, or counted while paused, R21, D7); a thousand tenants dispatched in turn faster than
    every 5 minutes, none `Stalled` (catches a stall raised under fair contention); the source's
    last dispatch 6 minutes before the entry comes due, `Stalled` false then and true only 5 minutes
    after the due time (catches a stall counted from the last dispatch alone, R21); due entries of a
    tenant paused for 6 minutes, then resumed with the slots full, `Stalled` false at the resume and
    true only 5 minutes after it (catches a pause that alarms as it ends, D7); the same resume
    beside a tenant never paused, whose entry came due after the resumed one's and less than 5
    minutes before the resume: `Stalled` on that tenant only, 5 minutes after its own due time
    (catches a resume that delays another tenant's stall, R21); an entry posted while its tenant's
    `Rebuild` is held, the `Rebuild` released 6 minutes after the entry's due time with the slots
    full, `Stalled` false at the release and true only 5 minutes after it (catches a staged entry
    counted from its due time, D10);
  - an entry due posted before `Start`, the clock advanced 6 minutes: `Live` true throughout, nothing
    dispatched and no 5-minute stall (catches `Idle` withheld, or a stall raised, on a node still
    starting, R21, R23);
  - an idle instance, `Live` true after 10 minutes (catches a heartbeat that never repeats, R23);
    continuous short runs with a backlog always due for 10 minutes, `Live` true (catches a busy
    dispatcher that reports nothing, R22); every slot held by runs that are not overdue with entries
    due, `Live` true past 60 s (catches an `Idle` rule that is too strict, R23);
  - a paused tenant's entry, the only one waiting, `Concurrency` 2 and `RunTimeout` 10 s, in two
    cases. A slot free: the tenant paused and the entry posted due at 0 s, `Live` true at 100 s and
    nothing dispatched (catches `Idle` withheld for a paused entry, R23's first half, D7). Every
    slot overdue: two runs of the tenant that ignore their ctx start at 0 s, a third key is posted
    due at 0 s, the tenant is paused at 5 s and the runs are overdue past 20 s: `Live` true at
    100 s (catches both reports withheld for a paused entry, R23's second half, D7); the tenant
    resumed at 105 s, `Live` false at 170 s (catches an exemption that outlives the pause);
  - §15.2's "§6.1.1 a stuck run" over one instance, one named test per leg, which epic 14 cites
    rather than repeats over the engine's instances (R24):

    | Leg | Test | Asserts | Catches |
    | --- | --- | --- | --- |
    | a stuck tenant | `TestStuckRunStallsItsTenant` | two tenants with work, every slot of one held by runs ignoring their ctx: `Stalled` for that source and tenant only within twice `RunTimeout`, `OverdueRuns` risen, the other tenant's items still dispatched | a stall reported late, for the wrong tenant, or a stuck tenant holding the other's slots |
    | every slot overdue | `TestEverySlotOverdueFailsLiveness` | every slot of one source held by overdue runs, a second source dispatching short runs throughout: `Live` true past 60 s with no other entry of the first due; once one is due whose key is in no run, false past 60 s while the second's `LastDone` still advances; true again once an overdue run returns | an `Idle` reported while every slot is overdue, a `Turn` for another source that hides it, the rule applied with no entry due, or a failure that never clears |
    | a lost wakeup | `TestLostWakeupFailsLiveness` | the clock wrapper loses the `After` of the dispatcher's wait for a due entry with a slot free and no other source active: nothing dispatched, `Live` false past 60 s | a second path that dispatches the entry and hides the loss; the heartbeat shares that wait (D5), so it is lost too |

  - a `Post` of a due entry whose wake is lost, a slot free, no other source active and the
    heartbeat left to run: nothing dispatched, `Live` false past 60 s (catches a heartbeat that
    reports idle with work due, or that dispatches it, D6, R23);
  - an entry posted due at 45 s, the clock advanced from 0 s to 60 s in one step, so the wait armed
    for the heartbeat is handled after the due time: the entry runs (catches a late heartbeat that
    leaves an entry a pass had seen, D6);
  - `Stop` with two runs that ignore their cancel and entries due, `RunTimeout` 10 min: `Live` true
    at 200 s while `Stop` waits (catches a dispatcher that leaves at the call); its ctx ended then,
    false past 60 s after it (catches a heartbeat that outlives a `Stop` that gave up); one run
    released, `Live` true just under 60 s after its return and false past it with the other still
    out (catches a missing `Turn`, which `Idle` hides elsewhere, or a heartbeat that starts again,
    R22); the other overdue at twice `RunTimeout`, then released: true just under 60 s after its
    return, false past it, the dispatcher gone and a second `Stop` returning nil. Throughout,
    nothing dispatched and no 5-minute stall on the waiting tenant (catches a stop that still
    dispatches or raises a stall, R36, R37). The same with every slot overdue before the call,
    `Live` true past 60 s while `Stop` waits (catches R23's rule applied after `Stop`);
  - two tenants holding work, `Concurrency` 4 and `RunTimeout` 10 min so no run is overdue: one
    whose two runs ignore their ctx, holding due entries at its R25 bound of 2; the other with one
    run in flight blocked on a channel and no entry due, so it still counts as a tenant with work
    (D13) and the first's bound stays 2; one slot free and no entry dispatchable: `Live` true past
    60 s (catches D14's reading
    reversed, which withholds `Idle` for the stuck tenant's due entries);
  - `RunTimeout` 10 min and `Concurrency` 2, the source's one tenant cancelled while its run ignores
    its ctx, then added back and the run's key posted again: its bound is 2 and the run takes one
    slot (D15), so only the key holds the entry back: `Live` true past 60 s (catches `Idle` withheld
    for a key still in a run, R23, D12). The same at `Concurrency` 1 past twice `RunTimeout`, so the
    only slot is overdue: `Live` true, and false past 60 s once another key is posted (catches a
    held key that fails liveness under R23's second half, or a source that then never does, D15).
    The one of T13.4 and T13.5 that merges second adds both.
  - a tenant cancelled while its run ignores its ctx and not added back, the clock advanced to twice
    `RunTimeout` from the run's start less a nanosecond and then past it: its row in `Stats` with
    `Runs` 1 throughout, then `Overdue` 1, `OverdueRuns` 1 and `Stalled`, and the row gone once the
    run returns (catches a stuck run nobody sees, or one timed from the cancel, R20, R38, D15). The
    one of T13.4 and T13.5 that merges second adds it.

  The wrapper is kind 3, around the real test clock.
- **Rules:** rule 9: D6's and D14's `decision:` markers; rule 11: `OverdueRuns` and `Stalled` are
  D8's; rule 3: `OverdueRuns` is
  `engine_work_runs_overdue_total`.

### T13.5 Reservations and the tenant lifecycle

**Subtask T13.5 estimate: 4.5 man-days.**

- **Track:** A. **Depends on:** T13.1.
- **Covers:** R4's eviction, R7, R20's and R25's cancelled run, R27, R28, R29, R30's eviction,
  R33, R34, R35, R38.
- **Deliverables:** in `tenant.go`, each tenant's reservation by R27, recomputed when a tenant is
  added, reweighted or cancelled; a post for an absent key past it dropped and counted in `Dropped`;
  `SetTenant` refusing what D13 refuses and evicting what it shrinks; `workqueue.go`'s comments on
  `Paused` and `Done`, which say §6.1.1's rules; the posts a tenant's `Rebuild` stages held to the
  reservation, the excess dropped and counted (D10); §6.1.1's no-borrowing `decision:` and D13's
  beside it.
  A context per tenant, a child of the scheduler's, over which its runs' contexts are built (D5);
  `CancelTenant` dropping the tenant's entries, cancelling its runs' contexts and refusing its posts
  until `SetTenant`, winning over a `Rebuild` in progress (D10); the `StopTenant` outcome taking the
  same path; `WaitTenant` joining the runs in flight at the call; a tenant generation, so a `done`
  from a run of a cancelled tenant changes nothing of the tenant added back; the runs in flight
  counted per `TenantID`, a cancelled tenant's row kept in `Stats` until its last run returns (D15).
  `Stats` fills `Dropped`. Consumed by epic 14, whose age tick and rescan stop posting at a refused
  post, and epic 16's `Unbind` and `Drop`.
- **Acceptance criteria:**
  - A tenant at its reservation drops a post for a new key, answers false and counts it, and still
    merges posts for keys it holds; a full tenant never takes an entry of another, even while the
    other's reservation is empty.
  - The sum of a source's reservations never exceeds its `Total`; an addition or a reweighting
    that would is refused naming the source, and a change that keeps a tenant's weight is never
    refused for it; a tenant whose reservation shrinks below its entries drops the excess not in a
    run, latest due first, and with no run in flight the source never holds more than `Total`; an
    entry in a run whose tenant is still above its reservation leaves when its item reports, a
    `Retry` or a `Throttled` included, and is counted if it was posted again meanwhile, or if it
    failed and was not `Expired`.
  - A paused tenant's excess is evicted as any other's, and the pause itself drops nothing.
  - A cancelled tenant with a run in flight keeps its row in `Stats`, `Runs` counting the run and
    `Pending`, `Backoff`, `Running` and `OldestPending` 0; the row leaves when its last run returns,
    unless the tenant was added back (D15).
  - The one of T13.2 and T13.5 that merges second counts a run from before a cancel in R25's bound,
    and adds its test: `Concurrency` 2 and two tenants of equal weight with work, one cancelled
    while its run ignores its ctx. While it is absent the other never has a second run, the source's
    slots being full; once it is added back and posted a new key, nothing of it starts before that
    run returns, and the other's work still runs (catches a run that frees its slot at the cancel,
    or that counts for its source only, D15).
  - The one of T13.4 and T13.5 that merges second adds T13.4's tests of a key a cancelled run holds,
    of the overdue run of an absent tenant and of a run's `ctx.Err()` after the tenant's cancel.
  - The one of T13.3 and T13.5 that merges second adds the backoff leg of D13's eviction and its
    test: pending entries first, then those in backoff, latest due first. It also counts a `Retry`
    or a `Throttled` reported while its tenant is above its reservation, and tests each: the key gone
    and counted once (catches a failure dropped silently, D13).
  - After `CancelTenant` returns, no item of the tenant is dispatched, its posts answer false, and
    each of its runs sees its ctx cancelled; `SetTenant` adds it back, rebuilt, with a fresh
    reservation; a cancel during its `Rebuild` leaves it absent. A key held by a cancelled run is not
    dispatched for the tenant added back until that `Run` returns. A cancel whose recomputed
    reservations would pass `Total` succeeds, and the tenants left keep theirs.
  - A `StopTenant` from one item cancels the tenant's other runs and entries as `CancelTenant` does.
  - `WaitTenant` returns only after every run in flight at the call has returned, ignores runs
    dispatched after it, and returns `ctx.Err()` if its ctx ends first.
- **Tests:** at `Post`'s answer, `SetTenant`'s error, `Stats` and the workload's runs, under
  `-race`: a table of totals and weights, each asserting every tenant's reservation and the
  entries it can hold (catches a formula off by its rounding, R27); one tenant posting 10× its
  reservation while another is empty, `Dropped` counting the excess and the other's room unchanged
  (catches borrowing, R28); a post for a held key at a full tenant, merged and answered true (R7);
  a tenant's `Rebuild` held while its source posts the same key twice and then twice its
  reservation in new keys: once released, one entry for the repeated key and the tenant at its
  reservation, the rest counted in `Dropped` (catches staging that holds more than the
  reservation, R28, D10); `Total` + 1 tenants of equal weight, and a reweighting whose floors would pass `Total`, each
  refused (catches reservations past the total, R29); `Total` 12 and four tenants of equal weight
  added one at a time, each filled before the next is added, no run in flight: the source's entries
  never above 12 and the dropped excess counted (catches an eviction left out, R29, D13);
  a tenant shrunk while it holds entries of different times, and one with a run in flight (catches
  an eviction that takes the earliest due or an entry in a run, D13); the same for a paused tenant
  (catches a pause that shields its excess, R30); a tenant with entries and runs in flight,
  cancelled, then posted to and advanced past every not-before (catches an entry dispatched after
  the cancel, R33); a `CancelTenant` while the tenant's `Rebuild` blocks, then the `Rebuild`
  released, the tenant absent (catches a cancel lost to a rebuild, R33); a late `done` from a
  cancelled run after `SetTenant` added the tenant back, its new entry unchanged (catches a
  generation mix-up); a key held by a cancelled run posted for the tenant added back, its bound at
  least 2 (catches one key in two runs, which a bound of 1 would hide, D15); a tenant cancelled with
  a run in flight, its row read before and after the run returns (catches a row dropped at the
  cancel, or never, R38, D15); a cancel among uneven weights, the recomputed sum past `Total`
  (catches reservations past the total after a cancel, D13); a `StopTenant` in a batch (R34);
  `WaitTenant` with two runs blocked, released one at a time, returning only after the second
  (catches a join that returns early, R35). No test
  double.
- **Rules:** rule 9: the two `decision:` markers; rule 4: `prof.Watch` catches a cancelled run
  whose goroutine `Stop` does not join.

## 7. Order of work

```mermaid
flowchart TD
  S1(["S1 interfaces frozen"]):::sync --> T13_1
  S2(["S2 red rows in CI"]):::sync --> T13_1["T13.1 Keys, posts, batches, Stop"]
  T13_1 --> C1(["after T13.1: epic 14 can register its sources"]):::sync
  T13_1 --> T13_2["T13.2 Concurrency and fair shares"]
  T13_1 --> T13_3["T13.3 Backoff, deadlines, pausing"]
  T13_2 & T13_3 --> T13_4["T13.4 Overdue, stalls, watchdog loop"]
  T13_4 --> C2(["after T13.4: §15.2's stuck run passes over one instance"]):::sync
  T13_1 --> T13_5["T13.5 Reservations and tenant lifecycle"]
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T13.2, T13.3 and T13.5 each need only T13.1; the order above finishes the liveness path first,
since epic 14's stuck-run row needs all of it.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T13.1, T13.2 | 8 | — | a scheduler that dispatches, bounded and fair, which epic 14 can build on |
| 2 | T13.3, T13.4 | 8 | PR 1 | failures: backoff, deadlines, overdue runs and liveness, ending at §15.2's row |
| 3 | T13.5 | 4.5 | PR 1 | reservations and the tenant lifecycle; can be open beside PR 2 |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **A cancelled tenant's counters leave `Stats` with its row**, once no run of it is in flight
  (D15), so a reader summing a source's tenants sees `Dropped`, `Expired` and `OverdueRuns` fall
  when a share is dropped. The integration epic, which adapts `Stats` into
  `engine_work_items_dropped_total` and its siblings labelled by source, keeps each source's
  departed tenants' last counts so the series stay monotonic.
- **For epic 14:** each source's `Total` must hold a reservation for every shard the journal
  serves, or `SetTenant` refuses a shard (D13), and the two sources' `Total`s sum to RFC 13's fixed
  262,144 entries per instance. `engine_lock_wait_seconds{area="work_queue"}` has no scheduler
  figure: epic 14 times its `Post` calls, or asks for a `Stats` field in its own pull request. A lost
  wakeup over the engine's instances needs no scheduler hook:
  the engine fixture's clock wrapped as T13.4's is loses the dispatcher's wait. Epic 14 (#5992)
  takes the lost-wakeup leg as T13.4's `TestLostWakeupFailsLiveness` over one instance, and one run
  per key and the backoff as T13.1's and T13.3's named tests.
- **Estimate.** 20.5 man-days in 5 subtasks against the plan's 20 in 7: the plan's bullets merge
  where they share state (the overdue run feeds both the stall and the idle rule; the reservation
  is recomputed by cancelling), and the liveness tests grew by the busy-but-healthy cases. T13.2's
  fairness and T13.4's single wait are the least certain figures: a stride scheduler under
  per-tenant slot bounds may need a second pass at its tie-breaking.
