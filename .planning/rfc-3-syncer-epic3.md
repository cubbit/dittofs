# Epic 3: syncer v2 registration, flows and the fair scheduler

**Sources:** [RFC 3](../docs/internals/rfcs/rfc-3-syncer.md) §1.2; §1.3's registration, flows,
`Flow.Close`, `Close` and `Unregister`, and its rule that `want` is read only to sum its lengths;
§1.4's virtual time, for the idle wait; §2.1; §2.3; §2.9; §2.10's quantum, caps, queue length,
waiter bound and class order; §2.12's pool series; §6's S1, S3, S13, S17, S18, S20 and S22;
§7.2's rows "§2.1 one limiter", "§2.3 backpressure", "§2.9 no starvation", "§2.9 fair by
worker-time", "§2.9 waiter share", "§2.9 bounded queue", "§2.9 store level", "§2.9 lone flow",
"§2.9 classes", "§2.9 eviction", "§2.9 waiter bound", "§1.3 lifecycle" and "§1.3 unregister"
(its flows and counters); §7.3's first rule; §8.1's "Scheduler model" and "Real backend" kinds
(the lifecycle checks); §8.2's "Scale of the scheduler" and two "Timing of a call" cases; §8.4's
five scheduler counts. Cited for what they hand over: §2.2 (the largest encoded block), §2.4 (the
throttle limit, the `Meter`), §2.8 (refusal at admission), §4.3 and §4.4 (joined callers,
re-homing, eviction). Cited, not owned: epic 1's D1 (what a refused call returns), epic 2's D1 to
D5 (the fault wrapper's `Hold` and `Link`, `syncertest`'s `Run`, `Env` and `Wait`). Every
citation is `develop`'s text. The code lands on `develop`, and the paths below are paths
there.
**Track:** A.
**Epic 3 estimate: 10 subtasks, 33.25 man-days.**
**Depends on:** **S1**, epic 1's `Syncer`, `Flow`, `pool.New`, `Config`, `Clock`, `Stats` and the
import test, for T3.1 and T3.2. **S2**, epic 2's test foundations: the fault wrapper's `Inject`,
`Hold` and `Link` over RFC 4's in-memory store and its record of calls in flight, and
`syncertest`'s frame, for T3.5 onward. **RFC 4 plan epic 6**, `codec.Store` with working bodies,
for T3.6 and T3.7 only: registering a store through `Register` and fetching need one, and
`codec.New` builds one from epic 6's T6.3, where `Get` and `Health` are real, and refuses every
configuration before it. **RFC 2 plan epic 2**, which registers the nightly
`fuzz` suite, for T3.8's fuzz command. `internal/prof` and Go 1.26's `testing/synctest` are
already on `feat/storage-v2`.
**Blocks:** E4, which runs its attempt loop on T3.5's single-attempt path and adds the throttle
limit to T3.3's per-store bound; E5, which adds the health refusal to T3.5's admission; E6, which
completes T3.6's `Fetch` and `Prefetch`, re-homes T3.1's queue entries, adds joins to `sched` and
its model, and counts joined callers in T3.4's waiter bound; E4 and E6 also add their Group A rows
to T3.7's opener. Outside RFC 3's epics, RFC 8 offload plan epics 15 to 17 call `Upload`, `Fetch`
and `Prefetch`, and epic 16 opens and closes flows; RFC 8 offload plan epic 21's opener calls
`syncertest.Run`, whose signature D12 changes.

**Decided by the user, 2026-11-26:** D12, the idle wait; D7's RFC 3 §2.9 text; D8, which keeps RFC 3
§4.4's eviction as written for v1.1; and D13's RFC 3 edits (S17, S18, S22, the cap and fair-share
text of §2.9 and §2.10, §7.2's cap rows, §7.4's B3 and §8.1's model row), raised in review and
landing with T3.8's pull request. **Decided by the user, 2026-12-15:** RFC 3's edits for the
round's held quantum (#8202): §2.9, §2.10's quantum row, S18, the B2 rows and §8.4. **Decided by
the user, 2026-12-21:** RFC 3's cap exception to the one-quantum bound (#8275): §2.9, S22 and
§7.2's fair-by-worker-time row. **Decided by the user, 2026-12-21:** the same exception covers
the stores of one class (§2.9, S22 and R23), since a store's cap or throttle limit cuts a turn
the same way; the flow case is measured, the store case is read from the code and not measured.
The plan's D2 and D3 and epic 2's D5 and T2.3 already match D12.

---

## 1. Goal

Epic 3 makes the syncer accept work. Stores are registered, flows opened and closed, and each
half runs a pool of workers that a fair scheduler hands out: classes first, then deficit round
robin in worker-time over stores and flows, under caps, a fair-share rule, bounded queues and one
waiter bound per half. Every transfer is a single attempt here; epics 4 and 6 complete them.

**At the end of the epic:**

- `Register`, `Unregister`, `OpenFlow`, `Flow.Close` and `Close` work, and every call they make
  invalid fails with epic 1's D1 error.
- `Upload` waits in its flow's background queue, runs `attempt` once on a worker and returns its
  error as it is. `Fetch` and `Prefetch` wait in the demand, background or speculation queue and
  stream one `Store.Get`.
- A transfer is dispatched by `pkg/syncer/pool/internal/sched`, a pure package whose dispatch
  costs a fixed number of queue operations whatever the number of flows, checked after every
  step against a reference model, and fuzzed nightly.
- `Stats` reports the pool series of RFC 3 §2.12 that this epic counts.
- `syncertest.Run` runs over RFC 4's in-memory store through `codec.Store`, time moving only when
  every goroutine of the row is blocked, with the lifecycle rows green.

### 1.1 In scope

The scheduler and its model (T3.1, T3.3, T3.4, T3.8); the registry and lifecycle (T3.2); the two
pools, admission, the single-attempt `Upload`, the fixed values this epic uses and the pool
counters (T3.5); the single-attempt `Fetch` and `Prefetch` (T3.6); the in-memory opener and the
lifecycle rows (T3.7); the §7.2 pool rows (T3.9, T3.10).

### 1.2 Out of scope

- Retries, termination bounds, the throttle limit, the floor, the first-byte bound, the slow tail,
  unknown outcomes, `Upload`'s overlapping tries: E4. E3's per-store bound is the cap; E4 adds the
  throttle limit to it.
- Probes, health state, the refusal of an unhealthy direction, `Flow.Healthy` and `Flow.Health`:
  E5. "§1.3 unregister"'s probe half, and the health state it drops, are E5's.
- Fetch resume, the verification re-get, single flight, joining (in the pool, in `sched` and in
  the model), re-homing, detaching, the stream rules: E6. Joined callers enter T3.4's waiter count
  there.
- `syncer_inflight_bytes`, the lock-free `Stats` and the memory bound: E7.
  `syncer_detached_buffers` and the joined callers in `syncer_waiters`: E6. `syncer_workers` is
  E1's.
- RFC 3 §2.10's values other than the quantum, the caps, the queue length, the waiter bound and the
  class order: each lands with the epic that consumes it (D9). The small-call bound and the
  small-body cap land with `Small`, the second row of the RFC 3 plan's §6.1 deferral ledger.
- Weighted flows, and a fixed value becoming a setting: rows of that ledger, unowned.
- The opener over the S3 store, behind a fault proxy, and its nightly run: RFC 8 offload plan
  epic 21, the ledger's sixth row.

### 1.3 Names used here

- **E1**, epic 1, interfaces: `pkg/syncer`'s contract, `pool.New` and its `Config` and `Clock`
  with stub bodies, `Stats`, the import test and the frozen-exports test.
- **E2**, epic 2, test foundations: the per-call faults on RFC 4's fault wrapper and the frame of
  the Group A suite, `syncertest`.
- **E3**, this epic.
- **E4**, epic 4, termination, retries and the uploader.
- **E5**, epic 5, store health.
- **E6**, epic 6, the fetcher.
- **E7**, epic 7, memory bound, `Stats` and the fault sweep.
- **E8**, epic 8, the syncer's own integration: its settings section and its collector.
- **E9**, epic 9, E2E green: the benchmarks B1 to B5.
- **S1**, the syncer interface agreed, at the end of E1 (the RFC 8 offload plan's S1b).
- **S2**, the test foundations in CI, at the end of E2.
- **S3**, the syncer complete over the in-memory store, after E5, E6 and E7.
- **R4-S2**, the RFC 4 plan's S2: its in-memory store, `remotetest` and fault wrapper landed.
- **RFC 3 S1, S3, S13, S17, S18, S20, S22**, invariants of RFC 3 §6, always written with
  "RFC 3" before them; they are not the synchronisation points S1 and S3 above.
- **The integration epic**, E8 here; outside RFC 3's epics, RFC 8 offload plan epic 21, which
  composes the syncer in the node.

## 2. How the general rules apply

The rules are those of
[the RFC 3 plan's §1.5](rfc-3-syncer-plan.md#15-general-rules-for-each-epic). They are cited by
number and title, not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | `internal/sched` is pure and is tested on its own values, with no clock and no store (T3.1, T3.3, T3.4, T3.8). The pool's unexported core is tested through `export_test.go` over RFC 4's in-memory store (kind 2) under E2's fault wrapper (kind 3), each test inside a `testing/synctest` bubble whose clock is the injected one (kind 1, D12): an upload's `attempt` and a half-level call are closures over the in-memory store's `Put` and `Get`, so T3.5, T3.9 and T3.10 need no codec. T3.6 and T3.7 reach the in-memory store through `codec.Store`. No test double is written |
| rule 2, fuzz tests where relevant ([`CLAUDE.md`, "Writing tests", "By kind"](../CLAUDE.md#writing-tests)) | T3.8 | `FuzzSched`: a byte string decoded into a sequence of arrivals, classes, charges, cancellations, ends and closes, run against the reference model, asserting the same dispatch and every invariant after each step. It joins the nightly `fuzz` suite RFC 2 plan epic 2 registers; its seeds run in `unit`. The scheduler reads no bytes off a wire or a disk, so it is the only target |
| rule 3, observability follows RFC 25, with RFC 3's own exception | T3.5 | `Stats` gains the counts of D11. No log line and no span: RFC 3 §2.8's two lines are E5's |
| rule 4, profiling | T3.1, T3.5, T3.10 | Every test runs under `internal/prof`'s leak check, which catches a caller left parked in a queue after its `ctx` ended or after `Close`. One dispatch asserts a flat count of queue operations at 1, 10, 100 and 1,000 waiting flows, fresh and in debt, from the operation counter `sched` keeps as its own output, read by its package's tests (T3.1, D3) |
| rule 5, public interface and internals ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | T3.5, T3.6, T3.7, T3.9, T3.10 | Under `-race`. The pool limit, caps and shares are asserted at RFC 4's in-memory store's record of calls in flight and its peak, per store, where a call that outlives its worker still counts; per-flow worker-time and charges, which `Stats` does not report, at the half's `sched` through `export_test.go`; queue depth, waiters and refusals at `Stats`, where E8's collector reads them, and refusals also at the error the caller gets. The lifecycle rows run through `Syncer` and `Flow` (T3.7) |
| rule 6, known failures shrink | none | No suite this epic's tests run in keeps a `known.yaml`: every test lands green |
| rule 7, v2 ignores v1 | T3.1 | `internal/sched` joins E1's import test with an empty allowlist, the standard library only, and `pool`'s allowlist gains it (E1's D8). Nothing here reads v1 |
| rule 8, real dependencies for properties of those dependencies ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | T3.7 | The in-memory store, the codec and E2's wrapper are real. What they cannot fail like is RFC 8 offload plan epic 21's run of the lifecycle rows over the S3 store. Nothing needs a disk: the syncer persists nothing |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T3.1, T3.2, T3.3, T3.4, T3.5 | RFC 3 §2.10's `decision:` note on its fixed values at the table T3.5 writes (D9). The `decision:` and `ponytail:` markers each decision in §4 names |
| rule 10, a test must be able to fail ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | Each §7.2 row names the wrong design it catches. Each is checked by building that design: a global arrival queue, a byte-charging scheduler, caps that bind for a lone flow or for a merely configured store, a shared waiter bound with no share, eviction off, no store level. The model is checked by planting one rule broken in `sched`, uncommitted, and watching the property test and the fuzz seeds fail |
| rule 11, a symbol is exported only if the RFC's interface uses it | all | No symbol is added to `pkg/syncer` or `pool`. `syncertest`'s frozen list in E1's surface test changes only by D12's `Run` parameter, in T3.7. `internal/sched` exports only what `pool` calls; its operation counter is unexported |
| rule 12, each subtask creates only what it declares | all | Each fixed value lands with the subtask that reads it (D9). The per-store bound has no setter here: in E3 it is the cap, and E4 adds the throttle limit and its caller. Joins land in `sched`, its model and the pool with E6, their first caller. The admission step E5 extends and the waiter count E6 adds to are shapes E3's own rules already read (D10) |

## 3. Requirements and invariants

Every obligation that RFC 3 places on this epic, numbered so that subtasks and tests can cite
them.

**Pools and backpressure**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Each half is a pool of its configured size, and the transfers in flight in a half never exceed it | MUST | §2.1; §6, RFC 3 S1; §8.4, "peak in flight" | T3.5, T3.8, T3.10 |
| R2 | Nothing but the pool size limits how many transfers are in flight. The caps are fixed fractions of the pool, and the queue lengths and the waiter bound limit how many wait, not how many run | MUST NOT | §2.1 | T3.3, T3.5, T3.10 |
| R3 | The two halves share no pool, no queue and no counter. Their sizes are configured apart, which E1's `Config` holds (its R17) | invariant | §1.2 | T3.5 |
| R4 | When a pool is full the caller waits or is refused; no queue is unbounded, and no buffer has a size that is neither configured nor one of RFC 3 §2.10's fixed values | MUST NOT | §2.3; §2.10, "per-flow queue length", "waiter bound"; §6, RFC 3 S3 | T3.4, T3.5, T3.8, T3.10 |
| R5 | A transfer waits in its flow's queue until a worker is free or its `ctx` ends, and leaves the queue when its `ctx` ends | invariant | §1.3; §2.9 | T3.1, T3.5, T3.10 |
| R6 | Both pool sizes are fixed for the life of the process: nothing in `pool` resizes a half after `New`, and E1's frozen exports hold that no method to do so exists | invariant | §2.10 | T3.5 |

**Registration, flows and lifecycle**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R7 | A flow is bound to one store and one queue per class in the scheduler: a transfer on a flow goes to that flow's store and waits in that flow's queue | invariant | §1.3; §2.9 | T3.2, T3.5 |
| R8 | A call on a closed flow fails, and so does a call after the syncer's `Close`, a second `Flow.Close` included | MUST | §1.3; §7.2, "§1.3 lifecycle" | T3.2, T3.5, T3.7 |
| R9 | `Flow.Close` takes the flow out of the scheduler, refuses its queued transfers with an error and lets its running ones finish | invariant | §1.3 | T3.5, T3.7 |
| R10 | The syncer's `Close` stops accepting work and returns once every transfer in flight has ended, a fetch whose stream its caller is still ranging over included | invariant | §1.3; §7.2, "§1.3 lifecycle" | T3.5, T3.6, T3.7 |
| R11 | `Unregister` on a store with an open flow fails. Once its flows are closed it drops the store, whose counters leave `Stats` (its probes and health state are E5's) | MUST | §1.3; §7.2, "§1.3 unregister" | T3.2, T3.7 |
| R12 | A refused call wraps an error of RFC 4's set: a full queue, the waiter bound, a displaced or an evicted entry `remote.ErrThrottled`; a call after `Flow.Close` or `Close`, a `StoreID` not registered and `Unregister` with a flow open `remote.ErrInvalid` | invariant | §1.3; E1's D1 | T3.2, T3.4, T3.5 |
| R13 | `Upload` returns `nil` only once a call of `attempt` returned `nil`, returns only once every call of `attempt` it made has returned, and never calls `attempt` after it returns. E3 makes one call; E4 owns the rest | MUST | §1.3; §7.2, "§1.3 lifecycle" | T3.5, T3.7 |
| R14 | The syncer passes `name` and `want` through and, in this epic, reads `want` only to sum its lengths for scheduling; E6 also reads it to resume and join a fetch, under the RFC 3 §1.3 text the user accepted on 2026-11-26, which lands with E6's T6.2 | MUST NOT | §1.3 | T3.6 |

**Classes and turns**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R15 | Every transfer has one class: demand (`Fetch` on a flow that is not background), background (every `Upload`, and `Fetch` on a background flow), speculation (`Prefetch`). A freed worker serves the highest class with work waiting, and the rounds, the caps, the per-store bound's peers and the fair share are reckoned only among that class's flows and stores: "work waiting" in R22, R26 and R28 means work waiting in the class being served (D3, D13) | invariant | §1.3; §2.9; §6, RFC 3 S13; §2.10, "class order" | T3.1, T3.5, T3.6, T3.8, T3.9 |
| R16 | One queue per flow and class, never a global one | invariant | §2.9 | T3.1 |
| R17 | Turns are in worker-time. A visited flow's deficit gains a quantum, and the head of its queue is dispatched while its charge fits the deficit, each charge subtracted. A transfer is charged at dispatch, never at enqueue, an estimate, its encoded size divided by its store's recent per-worker throughput in that direction, and at its end the difference between the worker-time it held and the estimate is subtracted from or returned to its flow's deficit. A flow whose queue empties drops any credit at once and has its debt reset to zero after its running transfers' corrections (the RFC 3 §2.9 text T3.8 amends, pending the user's decision, since credit kept while a transfer ran breaks S22), and the first flow a `Next`'s second jump releases short, when nothing of the class then dispatches, is forgiven the rest of its debt (D3); what a release's cap drops is banked, up to one own quantum at the release, never shrunk by a later lower one, and pays the flow's next debt at a correction, never a turn's credit (D3). The deficit, its debt and its parking are kept per flow and class, so a flow's speculation never delays its own demand (§4.4) | invariant | §2.9; §4.4; §6, RFC 3 S22 | T3.1, T3.5, T3.8 |
| R18 | The size charged is an upload's `size`, the sum of a fetch's `want` lengths, and for a whole-block fetch the largest encoded block; no charge exceeds the largest encoded block's, so a `want` naming one range twice charges no more than the whole block | invariant | §2.9; §2.2 | T3.5, T3.6 |
| R19 | The quantum is at least the estimate of the largest encoded block on the slowest store with work waiting, so every flow with work waiting dispatches at least once per round, but for R22's head over its round's held quantum; it is derived, never a setting | invariant | §2.9; §2.10, "DRR quantum" | T3.1, T3.5, T3.8 |
| R20 | Each dispatch costs O(1): the queue operations of one dispatch are the same at 1, 10, 100 and 1,000 waiting flows, but for D3's three exceptions: stores a round or a jump splices back, each in debt past the wheel's 63-round cap, where one `Next` re-parks each it reaches before a store on the ring dispatches or, the ring empty after a second jump, the first flow that jump released short is forgiven (so a `Next` jumps at most twice, walking each jump's slot plus at most one round after it before the first dispatch or forgive, one round more for each drop of the quantum in the walk, at most one per bucket of the 64); and, pending the user's decision on crediting a sitting-out store its own quantum, stores sitting out beside only faster stores, where one `Next` re-parks each such store due at one slot; and a `SetRate` raising a store's estimate past the quantum its round holds, where one `Next` can give each of its flows still to take a turn in that round a turn that dispatches nothing (R22) | bound | §2.9; §8.4, "scheduler work per dispatch" | T3.1 |
| R21 | Two levels: the scheduler picks a store by round robin over stores with work waiting, then a flow on that store | invariant | §2.9 | T3.1, T3.9 |
| R22 | A transfer at the head of its flow's queue is dispatched within one round of its class, once no higher class has work waiting, unless its flow or store is at its cap or bound, or its flow is in debt from a correction (R17), or a `SetRate` since its store's round held its quantum raised its head's charge past that quantum, when it is dispatched in the first round whose held quantum covers it, one more round for each round in which the estimate outgrows the held quantum (D3). A round is counted per level (D3): one turn per store with work waiting in the class, and on its store one turn per flow with work waiting there. So between its turns a flow waits one turn of each other flow on its own store, and before each of those turns and its own, one turn of each other store: 15 turns for a flow among eight on store A beside one flow on B (D13) | invariant | §2.9; §6, RFC 3 S18 | T3.1, T3.8, T3.9 |
| R23 | Over a round, counted per level as R22 does, stores of one class with work waiting hold workers for times within one quantum of each other, and so do the flows on one store, but for flows and stores whose turns end at a cap, or at a store's throttle limit, before they spend their quantum, which only the caps and debt bound, and, for a store, also its throttle limit and fair share (RFC 3 S22's exception, added 2026-12-21 and widened to stores the same day); bytes dispatched per flow of one store stay within one quantum; a flow in debt is held to it once its debt is paid, its bank (D3) paying part of it, but for D3's forgiveness after a `Next`'s second jump, where the first flow that jump releases short loses its debt when nothing else dispatches. The quantum is the one used, at most twice §2.10's figure (D4, D13, §9) | invariant | §6, RFC 3 S22; §8.4, "fairness" | T3.1, T3.8, T3.9 |
| R24 | All flows have equal weight: `sched` takes no weight, and two flows with equal charges get equal turns | invariant | §2.9 | T3.1 |

**Caps and shares**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R25 | The per-store and per-flow cap is three quarters of the pool, rounded down, at least one worker, and with a pool of more than one at most the pool less one | invariant | §2.10, "per-store and per-flow cap" | T3.5 |
| R26 | No dispatch gives a store more workers than its cap while another store has work waiting in the class being served, nor a flow more than its cap while another flow on its store has; a store or flow that only holds workers, with nothing queued, only has work in a lower class, or is only registered, binds nothing. A store already above its cap when another arrives is not preempted: it gets no further worker until it is below. A store held at its throttle limit, below its cap, does not count as waiting, so another store may pass its cap beside it. A lone busy flow on a lone busy store uses the whole pool, and no worker idles while work of the class being served waits | invariant | §2.9; §6, RFC 3 S17 | T3.3, T3.8, T3.9 |
| R27 | A store's dispatch is also gated by its per-store bound, which is inert while it equals the cap and, once lowered below the cap, binds whatever else waits. In E3 it always equals the cap; E4 lowers it to the throttle limit, never above the cap | invariant | §2.1; §2.9; §6, RFC 3 S17 | T3.3 |
| R28 | No store gets a worker beyond its fair share, the pool divided by the stores holding or waiting for workers in the class being served, while another store with work waiting in that class holds none, but for D3's lag of up to one round while stores rejoining from the store wheel wait for their turns; a store holding no worker may always take its first, so a pool smaller than the waiting stores is served by the round robin (D13) | invariant | §2.9; §6, RFC 3 S17 | T3.3, T3.8, T3.9 |

**Queues and the waiter bound**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R29 | A flow's queue for a class holds at most four times the pool; a call finding it full is refused, except a demand that evicts speculation (R32, D8) | MUST | §2.9; §2.10, "per-flow queue length"; §7.2, "§2.9 bounded queue" | T3.4, T3.8, T3.10 |
| R30 | Waiters per half, queued transfers and joined callers together, never exceed the waiter bound, eight times the pool, whatever the number of flows | invariant | §2.9; §2.10, "waiter bound"; §6, RFC 3 S20; §8.4, "waiters" | T3.4, T3.8, T3.10 |
| R31 | A call that finds the half at its waiter bound is refused only if its own flow holds at least its fair share of the bound, the bound divided by the flows holding waiters, its own included. Otherwise a queued transfer of the same class or a lower one is refused in its place as displaced, from the flow holding the most waiters that holds one, the lowest class first and the youngest within it, and the call takes the slot. A victim is never the caller's flow and never a flow below its share (D7) | MUST | §2.9; §6, RFC 3 S20; §8.4, "waiters displaced" | T3.4, T3.8, T3.10 |
| R32 | Above both rules, a demand that would be refused evicts the youngest queued speculative entry of any flow, which is refused as evicted, and takes its place; a demand is refused only when no speculation is queued | invariant | §2.9; §4.4 | T3.4, T3.8, T3.10 |

**The model and the checks**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R33 | A scheduler model runs random flows, classes, sizes and arrival times on the virtual clock, checked after every dispatch against a reference: highest class first, deficit round robin within it, who runs next, no dispatch takes a flow or store past its cap or fair share (D13), waiters within the bound. A failing run is shrunk and kept. Joins are E6's, which adds them to `sched` and the model | test row | §8.1, "Scheduler model" | T3.8 |
| R34 | Time in a check is virtual: every deadline and wait of the pool runs on the injected clock, which moves only when every goroutine of the check is blocked | invariant | §1.4 | T3.5, T3.7 |
| R35 | A backend that returns instantly is not used for §2's checks: the pool rows run over E2's `Link` | MUST NOT | §7.3; E2's D1, D3 | T3.9, T3.10 |
| R36 | The checks reach the cases of §8.2's "Scale of the scheduler" (a pool of one; a thousand flows, one with work; a flow opened and closed without transferring; a demand at a full waiter bound with exactly one speculative entry queued, on another store) and two of its "Timing of a call" (`ctx` cancelled while queued; `Flow.Close` with transfers queued and running) | test row | §8.2 | T3.7, T3.10 |
| R37 | The lifecycle checks run in the Group A suite, over any remote store its caller opens | test row | §8.1, "Real backend"; E2's D2 and D7 | T3.7 |

**Observability**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R38 | `Stats` makes observable, by half and store, `syncer_workers_busy`; `syncer_queue_depth` and `syncer_waiters` by class, per flow and summed; `syncer_queue_wait_seconds` by class; and `syncer_refused_total` with `reason` `queue_full`, `waiters_full`, `displaced`, `evicted` and `closed`, and no class label (the user's decision, 2026-11-26). `syncer_workers` is E1's, `unhealthy` E5's, the joined callers in `syncer_waiters` E6's, `syncer_inflight_bytes` E7's | MUST | §2.12 | T3.5 |
| R39 | Reading the counters takes no lock a dispatch needs, and costs nothing per transfer in flight. E3's counters are kept so, each read atomically; the lock-free `Stats` over them is E7's | MUST NOT | §2.12 | T3.5 |

RFC 3 §1.3's other obligations belong to E4 (`Upload`'s tries, the error table), E5
(`Healthy`, `Health`, probe groups) and E6 (`Fetch`'s stream rules); §2.9's "a transfer to an
unhealthy direction never enters a queue" is E5's, at T3.5's admission. §2.9's "no other flow's
work is refused because of it" describes the refusal of the call itself, which R31 and R32
already state with their two exceptions.

## 4. Decisions this epic takes

- **D1, a worker is a slot, and a transfer runs on its caller's goroutine.** Dispatch grants the
  waiting caller a slot; the caller runs `attempt`, or pulls `Store.Get`'s stream, itself, and
  returns the slot when it ends. No worker goroutine is started, so `Upload` returns only once
  its one `attempt` call has (R13), and a transfer whose caller leaves releases its slot then.
  E4's slow-tail try outlives its slot, not its caller, since `Upload` waits for it; E6 changes this
  for fetches: a fetch runs on a flight goroutine of its own from the slot it holds, which its
  callers join, and D6 counts the flight. No marker: nothing is skipped.
  Prior art: Kubernetes API priority and fairness, where a request waits in its flow's queue for a
  seat and runs on its own goroutine (from memory). Not chosen: a pool of worker goroutines fed by
  a channel, which adds a hand-off per transfer.
- **D2, `internal/sched` is a value-only state machine.** It holds stores, flows, queues and
  deficits, and knows no clock, goroutine or store: `pool` calls it under one mutex per half and
  turns its answers into wake-ups. That keeps it pure (rule 1) and lets the reference model drive
  it step by step. No marker. Prior art: DRR as Shreedhar and Varghese state it, a set of queues
  and an active list.
- **D3, O(1) dispatch through active rings.**
  - Per class, a ring of stores with work waiting, and per store and class a ring of its flows
    with work waiting. A store or flow at its cap leaves its class's ring, and rejoins when one of
    its transfers ends or when the count it is capped against falls to zero, each an O(1) check
    at the event. That count is per class: other stores with work waiting in the same class,
    other flows on the store with work waiting in it. A lower class's queue never caps a higher
    class, and class order never stops a capped store's worker from going to the higher class's
    other work, so no worker idles while the class being served waits (R26). A store also leaves
    its rings while it holds its per-store bound, if E4 has lowered that below the cap (R27), and
    caps no other store while it is off them, so another store may pass its cap beside it; a store
    at its bound whose flows are all parked stays off its rings rather than sitting out in the store
    wheel, and sits out at the `Done` that takes it below, so a jump never lands on a slot whose
    stores cannot run.
  - Deficits are per flow and class, so are debt and parking (R17). A flow whose deficit plus one
    quantum of its own store's bucket (D4's bucket of that store's estimate, not the class
    quantum) still does not cover its head's charge, after an overrun returned by `Done`, does not
    stay in the ring to be skipped: it is parked for the number of rounds of that own quantum that
    would cover it (the user's decision, 2026-12-11),
    computed at parking and again at each `Done` that shrinks its debt, in a wheel per store and
    class of 64 slots, one round each, with one bit per slot in a 64-bit occupancy mask. A flow is
    parked at most 63 rounds ahead; one needing more is parked at the cap and, still short when it
    rejoins, parks again, so a debt of *r* rounds costs ⌈*r* / 63⌉ O(1) steps over its life,
    whatever the number of flows. A correction that large comes from a slot held far past its
    charge, as under `Hold` or E4's floor of minutes against a quantum of about 200 ms. Each slot
    holds its flows in an intrusive list, each with the round it parked at. At a slot's round the
    list is spliced onto the store's ring in one step, and each flow is credited the rounds it
    skipped, as the credit below says, only at its own turn, so *k* flows parked to one round cost
    one step at that round and one at each of their turns, never *k* in one `Next`.
  - A flow of a class is in its store's ring, in one wheel slot, or in neither: a flow with nothing
    queued, and a flow E4 holds (its T4.5) until its head is a released entry. A parked flow whose
    queue `Remove` or `CloseFlow` empties is unlinked from its slot in O(1), and its deficit is
    reset as R17 says, which forgives its debt. A `Done` that shrinks a parked flow's debt, a
    `Done(e, 0)` from a cancelled caller among them, moves it in O(1) to the slot its remaining
    debt needs, net of the quanta given since it parked, those of the class rounds its store
    sat out included, counted from its store's caught-up round (its round number moved on by the
    class rounds that passed): the move first advances the flow wheel's cursor to the caught-up
    round and parks at most 63 rounds ahead of it, as parking does, or puts the flow onto the ring
    if none remains; so a flow is in debt exactly while it is parked,
    and the model reads it so.
  - **A parked flow is not work waiting:** it binds no cap and is not "waiting" in the fair share.
    A store whose flows of a class are all parked, held by E4 or empty leaves that class's store
    ring and its quantum bucket; a store still holding workers counts in the fair share's *n*
    (R28's "holding or waiting"). So a store holding its cap beside a store whose only flow is in
    debt is not capped, and no worker idles for a flow that may not run (R26).
  - A store of a class is in the class's store ring, in one slot of the class's store wheel, or in
    neither. Only a store that leaves the ring because its flows are all parked, held or empty,
    with at least one parked, sits out in the store wheel. A store out of the ring for its cap or its per-store bound while it has queued work does not: it gets no store turn, so its own ring and flow wheel do not turn
    and its flows are credited nothing for those rounds.
  - Rounds are counted by a round number per class at the store level and per store and class at the
    flow level, each read lazily, and beside each a running sum of the quanta those rounds gave, a
    `uint64` that may wrap: sums are only ever subtracted modulo 2⁶⁴, and the difference, the
    quanta given, is compared against what a flow or store owes (the release credit's cap and a
    move's paid check). That difference is exact only while the true sum of up to 63 rounds stays
    below 2⁶⁴, which holds while the largest estimate is under about 2⁵⁸ ns (a 64 MiB block at
    1 B/s is under 2⁵⁶); past that a wrap under-credits, delaying a flow, and never over-credits it. A store's flow
    wheel advances one slot per round of its own ring. A store that sits out records the class's
    round number and quantum sum and is parked, for the distance to its flow wheel's next occupied
    slot found in O(1) through the mask, in the store wheel, built as the flow wheel is (64 slots, a
    mask, intrusive lists, the same cap). The class's store-level rounds advance the store wheel, so
    no store is visited while it sits out. At a store slot's round its list is spliced onto the
    store ring in one step; each store re-enters its quantum bucket and the fair share's *n*, moves its round number and its quantum sum on by the class rounds that passed and the quanta they
    gave, stopping at its due slot, since rounds it spends capped after that credit nothing (as
    above), and splices its due flow slot at its first visit after the splice, its turn or the one that
    finds it capped, which falls within its due round, so the class sum it reads is that round's, each step counted by the operation
    counter, so stores sitting out to one round cost one step at that round and one at each of their
    turns. Until their turns, *n* and the quantum can lag by up to one round: with pool 8, store A
    holding 4 and four stores spliced behind it, A can take a fifth worker. The `decision:` marker
    names that lag (R28).
  - Whenever a flow of a sitting-out store becomes runnable, the store is unlinked from its slot and
    rejoins the store ring as at a due rejoin: new work on a flow not in debt, E4 releasing a held
    flow's head, or a `Done` that clears a parked flow's debt. When a `Done` moves a parked flow,
    or `Remove` or `CloseFlow` empties one while another stays parked, the store moves to the slot
    of its flow wheel's next occupied slot, counted in class rounds since it sat out, earlier or
    later than its own, so a store's slot always holds a flow of it due there and a jump to it
    always releases one (the review of 2026-12-12 found that a store left at an emptied flow's slot
    made a jump that released nothing count as the first); if that round has passed, the store rejoins the ring at once and the moved flow goes onto its
    ring. Counted from the caught-up round, a round that has passed means the flow's debt is paid,
    so the flow is never on the ring in debt. When its flow
    wheel empties, as when `Remove` or `CloseFlow` empties its last parked flow, the store is
    unlinked and leaves the store wheel. A store out of the ring for its cap or bound whose last
    queued flow `Remove` or `CloseFlow` empties, with a flow still parked, moves to the store wheel
    at once, as if it had left the ring for that reason; if its slot comes due while it still holds its cap or bound, it rejoins as a capped store does
    (D3). Each of these is O(1). E3 has no held flow; E4's T4.5,
    which adds `Release`, adds the case of a store sitting out behind one flow's debt whose held
    flow is released: it is served within one round. `RemoveStore` therefore finds the store, whose
    flows are all closed, off both wheels, and asserts it.
  - Each flow round of a store holds the quantum of its first use, at least the store's own, until
    it ends, or until the store goes off with no flow parked, and no later flow inherits it: a flow on its ring is credited it at its turn and a parked flow from the sums at the
    round's end, so a `SetRate` mid-round, which a learned rate makes while every flow is backlogged,
    credits both the same (#8202); a flow not in debt whose head the held quantum no longer covers
    ends its turn on its ring, since the next round's quantum covers it. A flow or store released
    from a wheel is credited, at its own turn, the quantum sum now less
    the sum it recorded, capped at its debt plus one quantum plus its head's charge: the quanta its rounds actually gave,
    so a slow store whose leaving its bucket lowered the quantum pays its debt in those smaller
    quanta, not at the quantum current when it returns. Still short, it parks again for the rounds
    still needed, one more O(1) step. A flow parked before its turn in a round is owed that
    round: its release also credits its release round, at the quantum then, and it parks for the
    rounds net of that one. Between refills each round a flow waits with work credits it once: a
    flow already credited in a round, put back on its ring in it, takes no second quantum; a flow
    that joins its ring, or parks at its refill, past the round's last turn is owed nothing for
    it; a release at its cap keeps none past its debt and a quantum, and the flow takes no turn's
    quantum again that round. A flow credited in its park round is given, while its store stays on
    the ring, the rounds after it and its release round at that round's held quantum; once its store
    sat out, its park round's sum stands in for its release round, as before. What a release's cap
    drops is banked, up to one quantum of its own store at the release (a bank filled before a
    rate change lowered that quantum keeps what it holds, and takes no more), and pays the flow's
    next debt at a correction, never a turn's credit; the bank is dropped with its credit when its queue empties
    (#8202). A flow whose queue emptied is credited afresh at its refill, since
    R17 drops its credit when the queue empties (the fix of #8141). Likewise a flow whose turn a cap cuts short keeps at most one
    quantum of its own store, the quantum it parks in, so repeated cuts cannot build credit past it
    (added by T3.8, which found S22 broken without it).
  - For class order, a class whose store wheel is not empty has work waiting. When its store ring is
    empty, its store wheel jumps to its next occupied slot through the mask before a lower class is
    served. Each store-wheel slot keeps the OR of its stores' bucket bits, set at park and cleared at unlink once no other store of the slot shares the bit, by a count per bit
    as D4 keeps; a slot's bits and counts are zeroed when its list is spliced, which drops each spliced store's
    recorded bit; until its turn a spliced store is in no bucket, since a one-step splice clears no store's recorded
    bit: a store records its due round beside that bit and each slot the round of its last splice,
    and a `CloseFlow` or `RemoveStore` reaching a store whose due round is at or before its slot's
    last splice knows the splice dropped its bit, in O(1), and decrements nothing; a store records
    the bit it parked with, which unlink clears and an earlier move carries to its new slot, so a
    `SetRate` meanwhile leaves them true; the jump
    takes its quantum from the class mask OR that slot's bits, in O(1), and the class's round number
    and quantum sum move on by the jump at that quantum, so a lone flow in debt is credited the
    rounds the jump skipped rather than nothing. Each released store still enters its bucket once,
    at its own turn. Each store and flow it releases is credited as above, at its own turn, so two stores
    both in debt keep their difference, and a lone flow in debt is served at once rather than
    waiting for rounds nobody makes. A flow a jump releases still short parks again, one step; if the
    ring empties again with nothing dispatched, the `Next` jumps a second time; its short flows park
    too, the first of them kept aside, and the walk goes on through the slot. If anything dispatches,
    the kept flow keeps its debt like the rest. Only if the ring empties a third time with nothing
    dispatched is the kept flow forgiven the rest of its debt and served, instead of a third jump,
    even at that flow's own first release (the review of 2026-12-12 found that forgiving at once let
    a deep flow released first by the second jump go ahead of a paid flow behind it in its slot,
    when another short flow had taken the first jump). Parking it again would jump back to it
    inside the same `Next`, once per 63 of its quanta, unbounded (that review measured 299,723
    operations for an hour's overrun), and every flow of the class with work waiting is then
    parked. A flow is short at a jump when its debt was past 63 of its own quanta, when a rate
    change made it so, or when its store sat out beside faster stores and was credited less than
    its own quanta (the open exception below). Its cost, exactly: the forgiven flow loses its debt
    against every other parked flow; every other short flow keeps its debt and may be forgiven at
    a later `Next`'s second jump. The count of jumps and the kept flow are the `Next`'s own,
    cleared on entry. A `Next` therefore jumps at most twice, and walks the slots it reaches before
    the first dispatch or forgive: each jump's slot plus at most one round after it while the
    quantum holds, and one round more for each drop of the quantum in the walk, at most one per
    bucket of the 64. A profile or B3 run showing a flow that overruns past the cap
    taking more than its share against others that come and go overturns it.
  - One `Next` costs a fixed number of steps except in three cases. First, stores a round or a jump
    splices back, each in debt past the 63-round cap, re-park, one step each, in the `Next` that
    reaches them, before a store on the ring dispatches or, the ring empty after a second jump, the first
    flow that jump released short is forgiven, as above; a flow parks ⌈*r* / 63⌉ times for a debt of *r* rounds over its
    life, and a `Next` jumps at most twice. Second, pending the user's decision, stores sitting out
    beside only faster stores are released short and re-park, one step each, as the parking bullet
    below says. Third, a `SetRate` raising a store's estimate past the quantum its round holds
    gives each of its flows still to take a turn in that round a turn that dispatches nothing,
    one step each, once per round in which the estimate outgrows the held quantum (#8202). R20 names all three.
    `ponytail:` upgrade to a hierarchical
    wheel when a profile of `Next` shows those re-parks, with debts over 63 rounds; the plan's
    §6.1 ledger holds the row.
  - One dispatch therefore never walks past a flow or store in debt. A `decision:` marker names the
    wheels, their cap, the jump and when it runs, the credit at a flow's turn, that parked flows are
    not work waiting, and that a queue emptying forgives its flow's debt. That forgiveness is RFC 3
    §2.9's rule (R17), and its ceiling is that R23 holds only for flows that keep work queued: a
    reader with one transfer outstanding at a time has every overrun forgiven and never parks. The
    marker also names the lag of *n* and the quantum while stores rejoining from the store wheel wait
    for their turns: its ceiling is one round, in which a store can reach its cap, not only one
    worker past its fair share, and the evidence that overturns it is a B3 run or a profile showing a
    store taking more than its fair share across rounds, not only within one. It names that a
    flow parks for rounds of its own store's bucket quantum, the least any round gives while its
    store is on the ring, so a slower store leaving the ring never releases it short and R20 holds
    for that case. Its cost: a slower store on the ring makes each round give more, so the flow can
    stay parked past the round its debt was paid, by up to its parked rounds less those over the
    ratio of the two quanta, at most 63, until its slot; the evidence
    that overturns it is a profile or B3 run showing fast flows waiting out rounds they had paid
    beside a slow store. It names the second, open exception to R20, beside the 63-round cap: a store
    sitting out is credited the ring's quantum, so a store whose own bucket is above every bucket
    on the ring has its flows released short and parked again, and one `Next` re-parks each of *n*
    such stores due at one slot, O(*n*), repeated at each slot until the debt is paid: for a store
    eight times slower, about 6 times for a debt of one own quantum, about 12 for three, up to about
    37 at the 63-round cap. Crediting a sitting-out store at least its own quantum per
    round passed would close it, and is the user's open decision; a profile of `Next` showing those
    re-parks would force it. It names
    the evidence that overturns the forgiveness: a profile or B3 run showing flows whose queues
    empty between overruns, by one-at-a-time issue or by cancelling queued transfers, taking more
    than their share of worker-time. An overflow level was not chosen: the cap costs one
    re-park per 63 rounds of debt and no overflow structure.
  - The fair-share rule tests only the store about to be served: if it holds *k* ≥ 1 workers and
    (*k* + 1) × *n* > the pool, *n* the stores holding or waiting in the class being served, and
    a store with work waiting in that class holds none, that store is served instead, from a list
    of such stores per class. A store holding no worker is never redirected (R28). Shares are
    compared exactly, never rounded.
  - A round is counted per level: the store ring gives one turn per store, and each store's turn
    gives one flow on it its turn (R22, R23, D13).
  - Each operation on a queue, ring or wheel adds one to an unexported counter `sched` keeps as its
    own output, which its package's tests read (rule 4, RFC 3 §8.4).

  Prior art: DRR's active list; Linux `fq_codel`'s new and old flow lists; hierarchical timing
  wheels, Varghese and Lauck (from memory).
- **D4, the quantum is rounded up to a power of two of the estimate.** RFC 3 §2.10 makes it the
  estimate of the largest encoded block on the slowest store with work waiting, which changes as
  stores start and stop waiting. Keeping an exact maximum costs O(log s) per change. Instead each
  waiting store's estimate is bucketed by its highest set bit, a 64-bit mask holds the buckets in
  use beside a count of waiting stores per bucket, so a store leaving a shared bucket clears its bit
  only when the count falls to zero, and the quantum is the top bucket's upper bound: O(1), at least
  the RFC's figure, at most twice it. `SetRate` moves a waiting store to its new estimate's bucket,
  as a leave and a join, in O(1); a store sitting out is in no bucket and is not re-bucketed: its
  slot's bits keep the estimate it parked with, and it enters the bucket of its rate then at its
  own turn. A store's flow round holds the quantum of its first use until it ends, or its store goes off with no flow parked (D3), so a
  bucket move reaches its flows at their next round. A `decision:` marker at the site names the rounding and that
  it keeps R19; R23 is judged against the quantum used (§9). Prior art: Linux's timer wheel buckets
  by magnitude (from memory). "Work waiting" in R19 means on the ring: a store off it at its cap
  is in no bucket and not counted, and the quantum rises when it rejoins.
- **D5, the estimate is a running mean per store and direction.** Each ended transfer that spent
  a positive time in the store and moved at least one byte, whatever its outcome, folds its bytes,
  from the `Meter` T3.5 passes in (E1's surface, RFC 3 §2.4), and its time in the store, from the
  injected clock, into two means with weight one eighth, one of bytes and one of that time,
  divided to give the rate; a mean of per-transfer rates would let small ranged fetches inflate
  the quantum. An upload's time in the store is its worker-time; a fetch's is the time spent
  inside `Store.Get`'s iterator, each pull to the chunk it gives: D5 reads §2.9's "per-worker
  throughput" in the light of §2.4's rule that "time a caller spends not reading a fetched stream
  is the caller's". The flow's correction still takes the whole time the transfer held its slot; a transfer that ended in no time, as under
  `Hold` in a bubble, or moved no byte, as one failing before its first, is not folded. The rate
  is integer bytes per second, at least one; `sched` computes a transfer's charge at dispatch as
  its size, capped at the largest encoded block, over its store's rate, at least one nanosecond,
  so no estimate, quantum or round count divides by zero or overflows. `pool` gives each store
  the default rate when it is registered, before its first `Add`. Before a store's first folded
  transfer the rate is 20 MiB/s per worker, RFC 3 §2.10's figure for a 4 MiB block in about 200
  ms, behind a `decision:` marker: corrections at each end fix any error in it. The two means
  are seeded with what that rate moves in one second, whatever the block size, so a store's
  first folded transfer moves them by one eighth like any other rather than replacing them: one
  failed first transfer, a byte then a 30 s hang, leaves about a fifth of the default, not 1 B/s.
  `ponytail:` a mean with a fixed weight lags a store whose speed changes
  faster than about eight transfers; upgrade to a time window when B3's wait exceeds one round
  after a store slows. E4's floor reads its own aggregate, not this. Prior art: TCP's smoothed
  round-trip time, a mean with weight one eighth (RFC 6298, from memory).
- **D6, `Flow.Close` and `Close` refuse queued work as closed, and `Close` waits for every caller
  inside the syncer.** A queued transfer refused by either wraps `remote.ErrInvalid`, as E1's D1
  says of a call after either, and counts under `closed`; so does a second `Flow.Close` (R8).
  `Close` then waits until no caller is inside the syncer, on a channel closed when that count
  reaches zero, never by polling and never while holding a lock. The count is an atomic beside a
  closed flag, not state under the registry's lock: a caller adds one, then checks the flag and, if
  set, takes its one back and is refused; `Close` sets the flag, then waits; whoever brings the
  count to zero with the flag set closes the channel, once. So no transfer call takes the registry's
  lock (R39, D11). `Upload` is counted from entry to return. A `Fetch` or `Prefetch` returns its
  iterator at once and runs `Store.Get` later in its caller's range loop, so it is counted from the
  iterator's first pull to a deferred end when the loop stops; an iterator first ranged after
  `Close` yields one `remote.ErrInvalid` and ends. Counting callers rather than slots is what makes
  it wait for E4's slow-tail try, which outlives its slot, and for a stream its caller is still
  reading. A call racing `Close` either enters before it and is waited for, or is refused. A flow's
  closed flag is set by `Flow.Close` and read by `admit` under the half's lock, so a call racing
  `Flow.Close` is either queued first and then refused by it, or refused in `admit`; `sched`'s `Add`
  on an unknown or closed `FlowKey` refuses as `closed`. `Unregister` drops the store from the
  registry at once and does not wait for the transfers `Flow.Close` let finish: each one's `Done`
  returns its slot and folds nothing into the dropped store's rate. `Unregister` calls
  `RemoveStore`, which marks the store removed and drops it at once when none of its entries is
  granted; otherwise the `Done` that brings that count to zero, reading the mark, drops it, both
  under the half's lock. A late `Done` on a closed flow corrects nothing and never parks it. The
  store's owner, which closed the flows, waits for its own callers to return before it drops the
  `Store`. No marker. Prior art: `net/http.Server.Shutdown`, which refuses new work and waits for
  active connections (from memory).
- **D7, displacement scans, and takes the lowest class first.** RFC 3 §2.9 names the youngest
  queued transfer of the flow holding the most waiters, of the same class or a lower one than the
  call's, without saying which when several classes qualify, or what to do when the fullest flow
  holds nothing displaceable.
  - A flow holding *w* waiters is at its share when *w* × *m* ≥ the bound, *m* the flows holding
    waiters with the caller's counted, compared exactly.
  - Victims come only from flows other than the caller's that are at or above their share, so no
    flow below its share is ever refused for the bound (RFC 3 S20). The RFC's fullest flow is
    always one of them, since the caller is below its share and the bound is full. Among them the
    fullest one holding a displaceable entry is chosen, ties to the first `FlowKey` after the last
    victim's, wrapping, so no one flow is always displaced first; within it
    the lowest class first (speculation, then background, then demand), the youngest within that.
  - A call under its share for which no such flow holds a displaceable entry (each holds only
    waiters of a higher class or, from E6, joined callers) is refused as `waiters_full`. RFC 3
    S20 does not allow for that case; the model's S20 check exempts it by name. The user accepted
    the RFC 3 text for it (2026-11-26): §2.9 gains "If no other flow at or above its share holds
    a queued transfer of the call's class or a lower one, the call is refused.", and S20's second
    clause "unless no waiter can be displaced". It lands with T3.4's pull request.

  `ponytail:` the scan is O(flows holding waiters), at most eight times the pool, and runs only at
  a full bound, never on dispatch; upgrade to buckets by waiter count per class when a profile of
  an overloaded half shows it. `decision:` markers name the class order and the refusal. Prior
  art: none found for this case.
- **D8, eviction also overrides a full demand queue.** RFC 3 §2.9 applies eviction "above both
  rules", and §4.4 says a demand that finds its queue full evicts rather than being refused. So a
  demand whose own queue is full evicts the youngest queued speculation of any flow and takes its
  slot, letting its demand queue exceed four times the pool by the entries it evicted; the waiter
  bound still holds, since each eviction frees the slot it takes. A `decision:` marker says so.
  Only a demand evicts; a background call finding its queue full is refused. Eviction applies
  only to a demand that would otherwise be refused: a demand under its share at a full bound
  displaces as D7 says, and evicts only when D7 finds no victim, when its flow is at its share,
  or when its own queue is full. `Add` reports why: a refused call gets its reason (`queue_full`
  or `waiters_full`), and `sched` sets the reason on each entry it refuses in the call's place
  (`displaced` or `evicted`) or at `CloseFlow` (`closed`), so `pool` counts each under R38's
  `reason` and names it in the victim's error. One flow can reach D7's refused case on its own:
  in the fetch half, a flow at or above its share whose demand queue is full evicts speculation,
  its own included, until its demand fills the bound; every other flow's background call is then
  refused as `waiters_full`, since no flow at its share holds anything of background's class or
  lower. A demand under its share still finds a same-class victim, and uploads run in the other
  half, so what is refused is background fetches, relocation reads among them. The `decision:`
  marker names this. Limiting eviction past a full own queue to flows under their waiter share
  would close it, but narrows RFC 3 §4.4, and the user decided on 2026-11-26 to keep §4.4 as
  written for v1.1: one flow may fill the fetch half's waiter bound. The marker names the case and
  the trigger to revisit it, benchmarks showing other flows' background fetches starved, and the
  plan's §6.1 ledger holds the row, its trigger read from `syncer_waiters` per flow beside the
  `waiters_full` count. Prior art: none found.
- **D9, the fixed values live in one table, each landing with its consumer.** `pool/fixed.go`
  holds RFC 3 §2.10's table with the RFC's `decision:` note above it. E3 writes the values it
  reads: the cap, the queue multiple, the waiter multiple and the class order, and the quantum's
  derivation. E4, E5 and E6 add theirs to the same table under the same note. This narrows the RFC
  3 plan's epic 3 outline, which has E3 write the whole table, by rule 12. Prior art: none found.
- **D10, the admission step is one function E5 extends.** Every call passes `admit` before it
  queues: a closed flow or syncer, a full queue, the waiter bound with its displacement and
  eviction. E5 adds the unhealthy direction to it, after the closed check and before the rest, so
  a call refused for health never takes a waiter slot (RFC 3 §2.8, §2.9). E6's join counts a
  joined caller in the waiter bound through the same count `admit` reads. No marker. Prior art:
  none found.
- **D11, `Stats` is read without the half's lock.** Each of R38's counts is an atomic the half
  updates at the event, read by `Stats` walking the registry under the registry's lock (R39). No
  transfer call and no dispatch takes that lock: D6's count is an atomic, and only `Register`,
  `Unregister`, `OpenFlow` and `Flow.Close` take it, so a walk over a thousand flows delays only
  those. E7's D2 then replaces the walk with a list of stores and flows published through an
  `atomic.Pointer`, which `Stats` loads with no lock at all. A refusal of a call naming no
  registered store is not counted (E1's D3). No marker. Prior art:
  the journal's `Stats`, read by the node (`journalSeries`, `internal/node/stats.go`).
- **D12, the opener runs each row in a `testing/synctest` bubble. The user's decision,
  2026-11-26.**
  RFC 3 §1.4 lets virtual time advance only when every task is blocked, and E2's D5 leaves the
  in-memory opener to do it.
  - Each check of `pool`, and each row over the in-memory opener, runs inside
    `synctest.Test`. The `Clock` passed to `pool.New` and to E2's `Link` reads the standard
    library's time, which inside a bubble is fake and moves only once every goroutine in the
    bubble is durably blocked: on a channel or a `select` over channels made in the bubble, a
    timer, or the bubble's `sync.WaitGroup` or `sync.Cond`. A goroutine running, a store call
    running and a goroutine started but not yet inside the syncer all keep time still. A `Hold`
    inside an `attempt` closure is a channel wait the bubble sees.
  - What the bubble does not see, and the rules that follow. A goroutine waiting on a
    `sync.Mutex` is not durably blocked, so a deadlock through a mutex hangs until the test's
    `-timeout` rather than panicking: the pool never waits on a slot, a wake-up or `Close`'s
    channel while holding a lock (D6), and its mutexes guard only short critical sections. A
    channel made outside the bubble hangs the same way, so the opener, `pool.New`, the clock
    adapter, every channel and every cleanup are created inside it. A deadlock of channel waits
    panics only while no timer is pending; once E5's 5 s probe loop runs, a `done` that never
    closes lets fake time run on forever. And that panic ends the whole test binary unless
    caught, so the deadlock criterion is checked in a child process.
  - `Env.Wait(done)` over the in-memory opener waits on `done`, and fails the row once the
    bubble's clock passes one hour after the row started, a bound in fake time that costs no real
    time and catches the probe-loop case.
  - A row bounds a wait that needs no time to pass by a count of polls, since `syncertest` reads
    no clock: an opener outside a bubble, epic 21's over a real store, must give the rows spare
    CPU or the bound runs short. A flake under such an opener overturns it, and the opener then
    supplies the bound through `Env`.
  - `syncertest.Run` gains one parameter, how to run a row: the in-memory caller passes
    `synctest.Test`, RFC 8 offload plan epic 21 a plain call over the S3 store, which a bubble
    cannot hold. That changes E2's frame, which merged with `Run(t, Opener)` (#5881): epic 2's D5
    and T2.3 and the plan's D2 and D3 already say so, and T3.7 changes `Run` and `syncertest`'s
    frozen list.

  The test clock adapter lives in `export_test.go`; production keeps E1's real-clock ban. The plan's
  D3 chose `pkg/sim`'s `TestClock` and rejected `synctest` because "its bubble cannot share
  `pkg/sim`'s clock with the other components"; that holds for the composed node, not for a
  syncer row over the in-memory store, which composes nothing else. Prior art:
  `pkg/engine/close_bubble_test.go` on `feat/storage-v2`, which runs the engine's `Close` checks
  in a `synctest` bubble beside `pkg/sim`'s clock, and `internal/adapter/core`, whose tests use
  `synctest` too. Not chosen: the
  `TestClock` with an idle wait counting the pool's parked goroutines and a parked count on the
  wrapper, which had three holes to close (a wait woken by its context, a goroutine not yet
  inside the syncer, a goroutine blocked outside both counts) at about 2 man-days more. No
  marker.
- **D13, RFC 3's S17, S18, S22 and the "§2.9 no starvation" row read as this epic checks them.
  Accepted by the user, 2026-11-26; the text lands with T3.8's pull request.** Each current text
  is false in a reachable state of the design §2.9 itself states (R15, R22, R23, R26, R28). Each
  bullet quotes the accepted text and argues against the current one:
  - S17, accepted text: "No dispatch gives a store more workers of a half than its cap while another
    store has work waiting in the class being served, nor more than its throttle limit; …; and no
    store holding a worker gets another beyond its fair share while another store with work waiting
    in that class holds none. A store held at its throttle limit, below its cap, does not count as
    waiting, so another store may pass its cap beside it." (The last sentence was added after the
    acceptance, in review: R26's exception.) This epic checks S17 with D3's
    one-round lag of *n* while stores rejoining from the store wheel wait for their turns, as the
    user accepted on 2026-11-27 (R28); RFC 3's text does not change for it. Without the class, a
    store with only speculation waiting caps a store whose demand it cannot overtake, and workers
    idle (pool 8, cap 6: 2 idle). Without "holding a
    worker", a pool of 1 with two stores waiting breaks it on every dispatch. Checked at dispatch,
    since a lone store above its cap when another arrives is not preempted (§2.9: "the cap binds
    from then on"). The same edit makes §2.9's cap paragraph ("the per-store cap applies only while
    another store has work waiting in this half") and §2.10's cap row ("…while another store has
    work waiting in the half") say "in the class being served", §2.9's fair-share bullet ("No store
    gets a worker beyond its fair share while another store with work waiting holds none") gains
    "holding a worker" and "in that class", and §8.1's "Scheduler model" row ("no flow or store
    exceeds its cap or fair share") says "no dispatch takes a flow or store past its cap or fair
    share". §2.9's cap bullet opens "No store, and no flow, holds more than a fixed cap of the
    pool's workers at once", which becomes "No dispatch gives a store, or a flow, more than a fixed
    cap of the pool's workers while another has work waiting in the class being served"; its "the
    cap binds from then on" stays, read as binding each later dispatch. §8.4's fairness bullet ("no
    flow or store above its cap (B3)") becomes "no dispatch takes a flow or store past its cap while
    another has work waiting (B3)"; that §8.4 edit was added after the acceptance and follows from
    the accepted cap text. R26's exception, a store held at its throttle limit not counting as
    waiting, is stated in S17, §2.9's cap bullet, §2.10's cap row and §8.4's fairness bullet.
    Otherwise RFC 3 contradicts itself.
  - O(1) dispatch, the user's decision of 2026-11-26: §2.9's "Each dispatch costs O(1)" gains
    "except when every flow of a class is in debt past the 63-round cap of the scheduler's debt
    wheel, when one `Next` takes ⌈*r* / 63⌉ steps for a debt of *r* rounds", and §8.4's B2 bullet
    ("queue operations counted at 1, 10, 100 and 1,000 waiting flows **MUST** be the same") gains
    "except in §2.9's one case, every flow of the class in debt past the wheel's cap" (D3, R20).
    D3's forgiveness at a second jump needs no RFC 3 edit for S22 or §2.9's fairness text: it
    fires only when every flow of the class with work waiting is parked and nothing has been served
    since the ring emptied, so no flow is waiting on the ring to be held against it, and §2.9's
    "a lone flow in debt is served at once" already intends it; R17 and R23 name it.
    D3 now names a second exception, stores sitting out beside only faster stores; its wording in
    §2.9 and B2 waits on the user's choice of crediting a sitting-out store at least its own quantum
    per round passed, which would remove it, and lands with that choice.
  - S18 and §2.9's round, accepted text: "A round gives one turn to each store with work waiting in
    the class, and each store's turn to one of its flows in turn." With eight flows on store A and
    one on B, a flow on A waits 15 turns, where a flat round allows 8. And "unless its flow is in
    debt", since a correction larger than a quantum (§2.9) keeps a flow from dispatching for more
    than one round.
  - S22, accepted text: "over a round, stores of one class with work waiting, and the flows on one
    store, hold workers for times within one quantum of each other." Over a flat round, store B's
    lone flow holds about eight quanta against one for each of A's eight flows.
  - §7.2's "§2.9 no starvation" row crosses halves: it saturates flow A with uploads and issues a
    fetch on flow B, which runs in the fetch half and starts at once whatever the upload scheduler
    does, while A, alone in its half, holds the whole pool by §2.9's lone-flow rule rather than its
    cap. The row gains its one-half form, which T3.9 also runs, the accepted text with its last
    clause narrowed in review: "Saturate flow A with uploads to a store whose puts take seconds;
    issue one upload on flow B; assert it starts within one round and that, while flow B has work
    waiting, no dispatch takes flow A past its cap." The bound is "while B has work waiting", not
    "from then on": A holds the whole pool when B arrives and is not preempted, and once B's one
    upload runs, B has nothing queued and A's cap binds nothing (R26). §7.2's "§2.9 store level" and
    "§2.9 lone flow" rows carry the same false clause ("the slow store never holds more than its
    cap", "from then on neither flow holds more than its cap") and are narrowed the same way: "while
    the other store (flow) has work waiting, no dispatch takes it past its cap". §7.4's B3 stops
    crossing halves (the user's decision, 2026-11-26): its second flow issues uploads, so the cap
    clause tests the upload scheduler, narrowed the same way ("while the second flow has work
    waiting, no dispatch takes the first past its cap"); the fetch wait beside upload load stays as
    a separate reported figure.

## 5. Target tree

```text
pkg/syncer/
  imports_test.go          T3.1  internal/sched's allowlist (standard library only); pool's gains it
  surface_test.go          T3.7  syncertest's frozen Run gains its row runner (D12)
  pool/
    internal/sched/              the scheduler, a pure package
      sched.go             T3.1  Sched, Config, StoreKey, FlowKey, Class, Reason, Entry; the active
                                 rings, the debt wheels, the quantum buckets, the operation counter
      caps.go              T3.3  caps, the per-store bound, the fair-share list
      waiters.go           T3.4  queue lengths, the waiter bound, displacement, eviction
      sched_test.go        T3.1  each rule; one dispatch's operations at 1 to 1,000 flows
      caps_test.go         T3.3
      waiters_test.go      T3.4
      model_test.go        T3.8  the reference model and its property test, package sched_test
      fuzz_test.go         T3.8  FuzzSched
      testdata/fuzz/FuzzSched/  T3.8  seeds
    fixed.go               T3.5  RFC 3 §2.10's table, the values E3 reads (D9)
    pool.go                T3.2  New, the registry, Register, Unregister, OpenFlow, Flow.Close
    half.go                T3.5  a half: its sched, slots, admit, wait, dispatch, Close; the estimate
    upload.go              T3.5  Upload, one attempt
    fetch.go               T3.6  Fetch and Prefetch, one Get
    stats.go               T3.5  the counters of D11 and Stats' walk
    export_test.go         T3.2  the registry and the halves for tests; the bubble's clock (T3.5)
    pool_test.go           T3.2
    half_test.go           T3.5  admission, dispatch, Close over the in-memory store
    fetch_test.go          T3.6
    opener_test.go         T3.7  the in-memory opener; syncertest.Run over it; unregister
    fair_test.go           T3.9  the §7.2 fairness rows
    bounds_test.go         T3.10 the §7.2 bound rows, §8.4's counts, §8.2's cases
  syncertest/
    suite.go               T3.7  Run's row runner parameter (D12)
    lifecycle.go           T3.7  the "§1.3 lifecycle" rows
test/suites.yaml           T3.8  FuzzSched in the fuzz suite's commands
```

## 6. Subtasks

### T3.1 The scheduler: classes, queues and two-level deficit round robin

**Subtask T3.1 estimate: 4.75 man-days.**

- **Track:** A. **Depends on:** S1, for the import test.
- **Covers:** R5, R15, R16, R17, R19, R20, R21, R22, R23, R24.
- **Deliverables:** `internal/sched` (D2, D3, D4):

  ```go
  type Class uint8  // Demand, Background, Speculation, in that order
  type Reason uint8 // None, QueueFull, WaitersFull, Displaced, Evicted, Closed
  type StoreKey, FlowKey uint64
  type Entry struct {
      Flow    FlowKey
      Class   Class
      Size    int64  // bytes; charged at dispatch, capped at Config.MaxBlock (R17, R18)
      Refused Reason // set by sched on an entry it refuses in another call's place or at CloseFlow
  }
  type Config struct {
      Pool, Cap, QueueLen, Waiters int // from pool's fixed table
      MaxBlock                     int64 // the largest encoded block, RFC 3 §2.2
  }
  type Sched struct{ /* unexported */ }
  func New(c Config) *Sched
  func (s *Sched) AddStore(st StoreKey, rate int64)      // bytes per second per worker, the default at first (D5)
  func (s *Sched) RemoveStore(st StoreKey)               // at Unregister; dropped once no entry is granted (D6)
  func (s *Sched) SetRate(st StoreKey, rate int64)       // D5's mean, at least 1; re-buckets (D4)
  func (s *Sched) Has(st StoreKey) bool                  // held, removed or not; pool's tests only (T3.5)
  func (s *Sched) AddFlow(st StoreKey, f FlowKey)
  func (s *Sched) CloseFlow(f FlowKey) []*Entry          // its queued entries, Refused = Closed; parked or not
  func (s *Sched) Add(e *Entry) (victims []*Entry, err error) // T3.4 adds refusals and victims
  func (s *Sched) Remove(e *Entry) (queued bool)         // false if e was dispatched, refused or closed already
  func (s *Sched) Next() *Entry                          // nil when no slot may be given
  func (s *Sched) Done(e *Entry, held time.Duration)     // the correction of R17
  ```

  The quantum is D4's bucket over the largest encoded block's charge on each store with work
  waiting. `time.Duration` is the standard library's; `sched` reads no clock. `Remove` is defined
  for every entry `pool` holds: it unlinks a queued entry, from a parked flow too, and reports
  `true`; for an entry already returned by `Next` it changes nothing and reports `false`, and the
  caller, which lost the race between its `ctx` and the dispatch, calls `Done(e, 0)` to give the
  slot back; for one already refused it changes nothing and reports `false`. The charge `Next`
  computes is kept by `sched` with the dispatched entry, unexported, and `Done` corrects against
  that charge and that class, so a `SetRate` between dispatch and `Done` changes nothing, and E6's
  `Promote` moves it with the entry. Consumed by T3.3 and T3.4, which add caps and
  waiters; T3.5, whose halves call it; T3.8, whose model drives it; E4, which adds the throttle
  limit to the per-store bound; E6, which adds joins, re-homes and promotes entries.
- **Acceptance criteria:**
  - `Next` returns the head of the highest class with work waiting, by store round robin, then
    flow round robin, then deficit; the store level gives one flow turn per store visit (§9).
  - A visited flow gains one quantum; its head is dispatched while its charge fits; a flow whose
    queue empties drops its credit at once, and its debt once its running entries are `Done`.
  - `Done` returns or subtracts the difference between `held` and the charge; a flow left in debt is
    parked in its store's wheel of that class and rejoins on the round that covers it, or at once,
    through the wheel's jump, when no other flow of its class waits on any store.
  - A flow's debt in one class never delays its entries of another: its demand waits no round
    for its own speculation's overrun.
  - A head's charge is computed at `Next` from the store's rate then, never at `Add`.
  - `Remove` takes a queued entry out in O(1), from a parked flow too, and reports `true`; after
    `Next` returned the entry, or after it was refused, it reports `false` and changes nothing. A
    flow or store left with nothing waiting leaves its ring; `RemoveStore` drops a store with no
    flow at once when no entry is granted, else at the last `Done`, and finds it off both wheels.
  - Operations per `Next` are the same with 1, 10, 100 and 1,000 flows waiting, with every flow
    fresh and with every flow in debt, and with 1, 10, 100 and 1,000 stores of one flow each, fresh
    and with every flow in debt (debts under the 63-round cap).
  - Flows parked to one round rejoin in one step at that round, each credited at its own turn; a
    flow needing *r* > 63 rounds is parked at the cap and parks ⌈*r* / 63⌉ times in all.
  - A store whose flows of a class are all parked, held or empty leaves the store ring, sits out
    in the class's store wheel and rejoins at the round its next slot is due, credited the quanta
    those rounds gave; it leaves the store wheel early when a flow of it gets work and is not in
    debt, or when its last parked flow is removed or closed. A store out of the ring for its cap while it has queued work
    never sits out.
    - A `Done` that shrinks a parked flow's debt moves it to the slot its remaining debt needs, net
    of the quanta given since it parked, those of the class rounds its store sat out included; its
    sitting-out store moves to its next flow slot, or rejoins at once, with the moved flow on its
    ring, if that round has passed.
  - The jump takes its quantum from the class mask and the slot's bucket bits in O(1); each store it
    releases enters its bucket once, at its own turn.
  - `sched` imports only the standard library; E1's import test holds it.
- **Tests:** at `Next`, which T3.5's dispatch consumes, as table tests of `Add`, `Next` and `Done`
  sequences (no double). A demand queued behind a thousand background entries comes first
  (catches a global arrival order, R15, R16). Two flows on one store, one of 4 MiB charges and one
  of 1 MiB: over many rounds their dispatched charge stays within one quantum (catches charging
  per request, R17, R23). Two flows with equal charges get equal turns (R24). One flow whose `Done`
  reports four times its charge: its share of turns falls to a quarter (catches charging the
  estimate alone, R17). One lone flow whose `Done` reports a large overrun: the next `Next`
  dispatches its head (catches a wheel that waits for rounds nobody makes). A flow's
  `Prefetch` overrunning, then its `Fetch`: the demand is dispatched on the next `Next` (catches
  one deficit per flow, R17). Entries queued while a store's rate is low, then `SetRate` raising
  it: each head's charge reads the new rate (catches charging at enqueue, R17). `Remove` after
  `Next` returns `false`, and a second `Remove` of a refused entry changes no count (catches a
  double unlink). Eight flows on store A and one on B: B is served every other turn (catches
  no store level, R21). The counter's operations for one `Next` at 1, 10, 100 and 1,000 waiting
  flows, fresh and in debt, and at 1, 10, 100 and 1,000 stores, equal (catches a scan or a skip
  past indebted flows, R20). Five hundred flows parked to one round: the operations of the `Next`
  at that round equal those with one parked flow (catches a rejoin that walks the slot, R20). One
  flow whose overrun needs 200 rounds beside a second flow with work: it parks four times, at the
  cap three times, and is next dispatched at the round its debt is paid (catches a wheel indexed
  past its 64 slots, R17). Two stores of one flow each, one flow's `Done` reporting four times its
  charge: at each round where its debt is paid, the two stores' worker-time is within one quantum
  (catches a jump that forgives a store's debt while another store waits, R23). Pool 8, cap 6:
  store A holding 6 with more queued, store B's only flow parked; the next `Next` dispatches A's
  head (catches a parked flow counted as work waiting, which idles 2 workers, R26). Two stores
  whose only flows are both parked, one 3 rounds and one 5 rounds in debt: after the jump the first
  is served first and the second two rounds later (catches a jump that forgives every debt). The
  counter's operations for one `Next` at 1, 10, 100 and 1,000 stores of one flow each, every flow
  in debt, equal (catches an O(*E*) walk over stores sitting out, R20). Pool 8, cap 6: store A
  holding 6 with flow F1 queued and flow F2 parked 3 rounds, then a transfer ends: A rejoins the
  store ring and is in no store-wheel slot, and F2 is credited only the rounds A's ring turned
  (catches a capped store that also sits out, R23). Store A sitting out behind one flow's debt,
  parked about 10 rounds out, while store B keeps the ring busy, then a second flow of A queuing
  work: A is served within one round (catches fresh work waiting behind a sibling's debt, R22). A sitting-out store whose only parked flow is closed, then
  `RemoveStore`: no slot of the store wheel holds it (catches a store left linked after its flows,
  R20). Store S estimating 1 s and store F 100 ms, S overrunning by 8 s: at the round its debt is
  paid, the two stores' worker-time is within one quantum (catches crediting at the quantum current
  when S returns, R23). A parked flow whose second running entry ends with `Done(e, 0)`: it is
  dispatched at the round its smaller debt covers, not at its first slot (catches a park computed
  once). A demand flow in debt with saturated background waiting: the demand is dispatched first
  (catches a jump run after a lower class, R15). One store, one flow 3 rounds in debt, every
  bucket empty at the jump: the flow is dispatched at the jump, not re-parked (catches a jump
  credited at an empty bucket set). Store A's only flow parked about 10 rounds
  out, while store B keeps the ring busy, then a `Done` clearing its debt: the flow and A are served
  within one round (catches a flow put on a ring nobody visits). Flows A parked to round 5 and B to
  round 20 on one sitting-out store, then a `Done` moving B to round 10: A is still dispatched at
  round 5 (catches a store moved to a later slot, R22). 1, 10, 100 and 1,000 stores, each with one
  flow parked to the same round, store ring empty: the operations of the `Next` that jumps are equal
  (catches a jump that walks the slot, R20). A capped store whose last queued flow is removed, with a flow still parked: it sits out in the
  store wheel at once, and at its slot's round, still capped, it rejoins only as a capped store does
  (catches a capped store spliced past its cap, R26). A capped store whose slot comes due, then the
  other stores empty: it is dispatched with no `Done` (catches a capped store that waits for its own
  transfer to end while workers idle, R26). Store A's flow parked about 10 rounds out while store B
  keeps the ring busy; after 6 rounds a `Done` cuts its debt to 3, which the 6 rounds given have paid:
  it is dispatched within one round (catches a moved flow left behind its wheel's cursor, and a move not net of the quanta
  given, R22). Store A's flow parked 20 rounds out while store B keeps the ring busy; after 6
  rounds a `Done` cuts its debt to 9: it is dispatched at round 9, not 6 or 20 (catches a slot
  counted from the frozen cursor, which puts a flow in debt on the ring, R17, R22). D4's
  buckets: the quantum is at least the largest estimate and at most twice it, for estimates across
  every bucket and at exact powers of two, and after a store leaves a bucket another still holds
  (catches a bit cleared too early, R19).

### T3.2 The registry and the lifecycle

**Subtask T3.2 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** S1.
- **Covers:** R7, R8, R11, R12.
- **Deliverables:** `pool.go`: `Register`, `Unregister`, `OpenFlow` and `Flow.Close` on E1's
  stubs, minting `StoreID` and `FlowID` from one, each flow bound to its store and holding a
  `sched.FlowKey` in each half (E1's D2); D6's count of callers inside the syncer. `New` builds
  the registry and calls T3.5's halves once they exist; until then a flow's transfer calls keep
  E1's not-built error. The registry makes no `Store` call. Consumed by T3.5 (flows' queues,
  `Close`), T3.7 and E5 (probe groups by `ProbeKey`). As built, a flow holds no `sched.FlowKey`
  yet, since no half exists to key it in: T3.5 adds the key per half and derives it from the
  flow's `FlowID`. A flow's closed flag is an
  atomic read with no lock until T3.5's `admit` reads it under the half's lock.
- **Acceptance criteria:**
  - `OpenFlow` on an unknown `StoreID`, after `Close`, and `Unregister` with a flow open each wrap
    `remote.ErrInvalid` (R12); `Unregister` after the store's flows are closed succeeds, and the
    store's entry and counters are gone.
  - A call on a closed flow, a second `Flow.Close` among them, wraps `remote.ErrInvalid` (R8).
  - `StoreID` and `FlowID` are never zero and never reused within a process.
- **Tests:** at `Syncer`'s and `Flow`'s methods, through the unexported registry from
  `export_test.go`, since `Register` refuses a nil `Store`, and building a real one is the opener's
  work (T3.7 repeats them through `Register`). A table of each invalid call and its error
  (catches a refusal that returns `nil`, R8, R11). A thousand flows opened and closed on one store
  under `-race`, then `Unregister` succeeding (catches an open count that drifts). No test double.

### T3.3 Caps, the per-store bound and the fair share

**Subtask T3.3 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T3.1.
- **Covers:** R2, R26, R27, R28.
- **Deliverables:** `caps.go` (D3): the per-store cap binds only while another store has work
  waiting in the class being served, the per-flow cap only while another flow on the store has,
  each store or flow leaving its ring at its cap and rejoining at the event that lifts it; the
  per-store bound, held per store, inert while it equals the cap and binding whatever else waits
  once lowered below it (RFC 3 §2.1), always equal to the cap here; the fair-share list per class.
  Consumed by T3.5, T3.8 and E4, which lowers the bound.
- **Acceptance criteria:**
  - One flow on one store with a pool of 8 and a cap of 6 is given all 8.
  - With a second store holding one entry and nothing queued, the first store still gets every
    other slot; once the second store queues, the first gets none past 6; once the second's queue
    empties again, the first is given the next free slot at once.
  - With a store holding 6 of 8 and a second store waiting with none, the next free slot goes to
    the second.
  - Store A holds 5 of 8, above its share of 4 and below its cap of 6, store B waits with none, and
    A is next in the ring: the next free slot goes to B.
  - A pool of 1: the cap is 1, and a second flow waits for the one slot.
  - Pool 8, cap 6: store A holds 8 demand fetches with more demand queued, and store B queues
    only a `Prefetch`. Each slot A frees goes to A's demand; none idles, and B's speculation waits
    for the demand to drain (R15, R26).
  - A bound set below the cap by the package's own test, until E4 adds `Throttle`, binds a lone
    store with nothing else waiting; at the cap it binds nothing, and the lone store holds 8 of 8.
- **Tests:** at `Next`, as tables (no double). Each criterion above as a case, each with the wrong
  design it catches: a cap keyed on registered stores, or on stores holding a worker, which idles a
  quarter of the pool (R26); a capped store that rejoins only when its own transfer ends, which
  idles a slot after the other store drains (R26); a cap alone, which gives A its sixth slot in
  the 5-of-8 case (R28); caps and shares counted across classes, which idles
  2 of 8 workers in the case of a lower class waiting (R26). The bound read both ways: as a gate
  only while another store waits, which lets a throttled lone store run the whole pool, and as a
  gate always equal to the cap, which stops a lone store at 6 of 8 (R27). D3's lag example, pool 8,
  store A holding 4 and four stores spliced behind it: once every one of them has had its turn, A
  gets no worker beyond its fair share while one of those stores holds none (catches a lag of *n*
  that outlasts one round, R28).

### T3.4 Queue lengths, the waiter bound, displacement and eviction

**Subtask T3.4 estimate: 2.75 man-days.**

- **Track:** A. **Depends on:** T3.1.
- **Covers:** R4, R12, R29, R30, R31, R32.
- **Deliverables:** `waiters.go` (D7, D8): `Add` refuses a full queue, refuses or displaces at the
  waiter bound, and evicts the youngest queued speculation for a demand; one list of queued
  speculation by age; a waiter count per flow and per half that E6's join adds to. `Add`'s
  `err` names the call's own refusal reason, and each victim carries its own in `Refused` (D8);
  `pool` wraps `remote.ErrThrottled` with the reason in the message (R12). At most one victim per
  call, since a call takes one slot. Consumed by T3.5's `admit` and E6.
- **Acceptance criteria:**
  - A flow's queue of a class holds four times the pool, and the next call is refused, unless it
    is a demand and speculation is queued.
  - Waiters never pass eight times the pool, whatever the number of flows.
  - At the bound, a call from a flow under its share is accepted and an entry chosen as D7 says
    is returned displaced; that entry is never the caller's flow's nor a below-share flow's; a
    call from a flow at its share is refused; D7's refused case is refused as `waiters_full`.
  - A demand under its share at the bound displaces as D7 says, the same as any call. A demand
    that would be refused, at its share at the bound, with no D7 victim, or at its own full queue,
    evicts the youngest queued speculation of any flow; with none queued it is refused.
- **Tests:** at `Add`, as tables (no double). Two flows filling the bound, then a third flow's call:
  accepted, the fuller flow's youngest displaced (catches a shared bound with no share, R31). The
  fullest flow holding only demand, a second flow holding background, and a background call under
  its share: the second flow's entry is displaced (catches displacing only from the fullest flow).
  A thousand flows each adding until refused: waiters equal the bound (catches a bound per flow,
  R30). Speculation filling a flow's queue and the bound, then a demand on another store: accepted,
  the youngest speculation evicted; again with none queued: refused (R32, and §8.2's case of one
  speculative entry on another store). Pool 1, bound 8: F1 holding 4 demand, F2 2 demand, F3 1
  background and the caller 1 background, then the caller's background call: F1 and F2, the
  flows at their share, hold only demand, so the call is refused as `waiters_full` and F3 keeps
  its entry (catches a below-share victim, R31). An under-share demand displacing and an at-share
  demand evicting the same speculative entry: the victim's `Refused` is `Displaced` in one and
  `Evicted` in the other (catches one reason for both, R12, R38).

### T3.5 The two pools and the single-attempt `Upload`

**Subtask T3.5 estimate: 5 man-days.**

- **Track:** A. **Depends on:** T3.2, T3.3, T3.4, and S2.
- **Covers:** R1, R2, R3, R4, R5, R6, R7, R8, R9, R10, R12, R13, R15, R17, R18, R19, R25, R34,
  R38, R39.
- **Deliverables:**
  - `fixed.go`: the cap of R25, the queue and waiter multiples, the class order, with RFC 3
    §2.10's `decision:` note (D9).
  - `half.go`: a half per direction, each with its own `sched`, slot count and lock (R3); `admit`
    (D10); a queued caller waiting on its entry's wake-up or its `ctx`, removed when `ctx` ends, and
    giving its slot back through `Done(e, 0)` when `Remove` returns `false` and `e.Refused` is
    `None`, so the entry was dispatched; dispatch on every arrival and every slot returned;
    `Flow.Close` and `Close` as D6 says; D5's estimate, and the largest encoded block as RFC 3 §2.2
    defines it from `Config`'s `HeaderCap` (from `codec.WriteHeaderLen(1)`), `BlockTarget`, `Max`,
    `MaxDecodeLen` and `MaxChunks`,
    which the quantum and a whole-block fetch's charge read; E7's per-worker figure reuses
    `MaxDecodeLen` from `Config` and takes the header read cap, `codec.MaxHeaderLen(1)`, per
    its D7, not this figure.
  - `upload.go`: `Upload` in the background class, charged at `size`, running `attempt` once with
    a `remote.Meter` that counts moved bytes for D5, returning its error as it is (D1).
  - `stats.go`: D11's counters and `Stats`' walk.
  - `LargestBlock`, exported and frozen: the figure for the syncer's memory and charges, at the
    largest current block target served. `PutLimit` beside it, the same arithmetic at the
    format's largest block target (64 MiB), is what the node passes to the store's
    `MaxBlockSize`: a namespace may lower its target with no migration, so blocks cut under the
    higher one stay in the store and must still be put (RFC 3 §2.2).
  - `pkg/remote/codec/codec.go`: `WriteHeaderLen`, the write cap `Config.HeaderCap` takes, with
    its format test pinning 42,025 bytes and its line in the codec's surface pin.
  - `export_test.go`: the half for tests, and the bubble's clock over the standard library's time
    (D12).

  Consumed by T3.6, T3.7, T3.9, T3.10; E4, which wraps `attempt` in its loop; E5, which extends
  `admit`; E7, which reads the counters into its snapshot.
- **Acceptance criteria:**
  - With pool 8 and puts held, the in-memory store's in-flight peak is 8, and every further
    `Upload` waits or is refused.
  - An `Upload` whose `ctx` ends while queued returns `ctx.Err()`, leaves its queue and holds no
    waiter slot; `Stats` shows the queue empty.
  - A `ctx` ending just as its entry is dispatched loses no slot: when `Remove` returns `false` with
    `e.Refused` still `None`, the entry was dispatched, and the caller gives the slot back through
    `Done(e, 0)`, and with a pool of 1 the next caller is served.
  - `Flow.Close` with three queued and two running uploads: the three fail with `remote.ErrInvalid`
    and count under `closed`, the two finish; `Close` returns only after the last caller leaves.
  - `Flow.Close` with two uploads running, then `Unregister`: it succeeds, the two finish and
    return their slots, and the store leaves the half's `sched` after the last.
  - `Upload` returns `attempt`'s error unwrapped and calls it exactly once.
  - Every wait the half makes is on `Config.Clock`; E1's real-clock scan still passes.
  - `Stats` reports R38's counts, read without the half's lock: a `Stats` call returns while a
    test holds that lock, and an `Upload` is admitted and dispatched while a test holds the
    registry's lock as a walk does.
  - A transfer ending in no fake time, or moving no byte, leaves its store's rate unchanged; a
    store registered and not yet used has the default rate before its first `Add`.
- **Tests:** at the in-memory store's record of calls in flight and at `Stats`, through
  `export_test.go`, with `attempt` a closure over the in-memory store's `Put` under E2's `Hold`
  (kind 2 under kind 3), in a bubble (kind 1). Sixteen uploads on pool 8: peak 8 (catches a second
  limiter or none, R1, R2). Each criterion above. The two halves each saturated with the other
  idle: neither's busy count moves the other's (catches shared state, R3). The cap as a
  function, at 1 for pools of 1 and 2 (R25's floor and its pool-less-one ceiling), and as
  behaviour on pools of 8 and 1: on 8, a store holding all the workers gets none back while at or
  past its cap of 6 beside a waiting store; on pool 1 the cap's floor of one lets the
  first store run, and the second runs once its transfer ends. Pool 2 is not used for the behaviour, since there the fair share, one worker
  each, equals the cap and catches a broken cap first. In the bubble, a caller's `ctx` cancelled at the
  fake instant its entry is dispatched, over many seeds of which wake-up the `select` takes: the
  pool's busy count returns to zero every time (catches a `Remove` that drops a granted slot). An
  upload under `Hold` ending at the instant it started: the rate is unchanged and no charge is
  zero (catches D5's divide by zero). `Flow.Close` racing a thousand `Upload`s under `-race`: each
  is refused as `closed` or runs, and none is left queued (catches a closed flag read outside the
  half's lock). `Unregister` after `Flow.Close` with uploads running, then their `Done`: no slot
  is lost and the store leaves `sched` after the last (catches a store removed with entries
  running). `Unregister` racing the last `Done` under `-race`, over many seeds: the store is
  dropped exactly once, after the last entry ends (catches a removal both sides skip or both make).
  Under `internal/prof`'s leak check, no queued caller outlives `Close`.
  `TestPutLimitBoundsABlockCutAtTheLargestTarget`: at block targets of 1, 4, 16 and 64 MiB,
  `PutLimit` is the worst block at the 64 MiB maximum target, never below `LargestBlock`, equal
  to it at 64 MiB, and above it at every lower target; it saturates at the largest int64 for a
  field too large to sum, and refuses each invalid field as `LargestBlock` does (catches a put
  limit taken at the current target, so a block cut before the target was lowered is refused).
  `TestUploadAdmitsABlockLargerThanTheLargestBlock`: an `Upload` one byte over `LargestBlock` is
  admitted and put whole (catches the charge figure used as an admission limit).

### T3.6 The single-attempt `Fetch` and `Prefetch`

**Subtask T3.6 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** T3.5, and RFC 4 plan epic 6's `codec.Store`.
- **Covers:** R10, R14, R15, R18.
- **Deliverables:** `fetch.go`: `Fetch` in the demand class, or background on a background flow;
  `Prefetch` in speculation; each charged at the sum of `want`'s lengths, or the largest encoded
  block when `want` is empty; once dispatched, one `Store.Get` with the slot's `Meter`, its chunks
  yielded as they come, the slot returned when the stream ends or the caller leaves the loop; the
  call counted in D6's count from the iterator's first pull to the loop's end.
  Consumed by T3.7, T3.9's class row, and E6, which adds resume, re-get, joining and detaching.
- **Acceptance criteria:**
  - `want` reaches `Store.Get` as given, and nothing reads it but the sum of its lengths.
  - A `Fetch` on a background flow queues as background, a `Prefetch` as speculation.
  - Leaving the loop after one chunk returns the slot.
  - `Close` with a fetch whose `Get` is held mid-stream returns only after the caller's loop
    ends; an iterator first ranged after `Close` yields one `remote.ErrInvalid` (R10).
- **Limit:** a fetch holds its worker until its caller's loop ends, so a fetch nested in another's
  loop body waits for a second worker; RFC 3 forbids nesting only on the same block, so it is a
  caller rule, recorded in the plan's §6 deferral ledger ("Nested fetches hold the outer worker").
- **Tests:** through `Flow`, over `codec.Store` on the in-memory store (kind 2), in a bubble: a
  block put through the codec and fetched by two non-adjacent ranges and by an empty `want`, the
  in-memory store's record showing the ranges asked (catches `want` rewritten, R14). That
  record keeps each call's op and name but no ranges, so the test checks the chunks yielded
  instead, in `want`'s order and count, a reversed and a repeated `want` included; its count of
  gets measures the codec, which reads ranges adjacent in `want` with one request. With the fetch
  pool held full, a background flow's `Fetch` and another flow's `Prefetch` queued, then a demand:
  the demand is dispatched first (R15). The `Entry.Size` handed to the half's `sched`, read
  through `export_test.go`, is the largest encoded block for an empty `want` and the ranges' sum
  otherwise, never more than the largest encoded block (R18). A `Fetch` ranged under `Hold`, then `Close` from another goroutine:
  `Close` has not returned while the `Get` is held, and returns once it is released and the loop
  ends (catches counting a fetch only while its method runs, R10).

### T3.7 The in-memory opener and the lifecycle rows

**Subtask T3.7 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T3.6.
- **Covers:** R8, R9, R10, R11, R13, R34, R36, R37.
- **Deliverables:**
  - `opener_test.go`: a `syncertest.Opener` building `pool.New` over RFC 4's in-memory store under
    E2's wrapper, with `codec.Store` over it, filling every `Faults` field the wrapper can give,
    `Drop` left nil (E2's §9); `Wait` as D12 says; `syncertest.Run(t, opener, synctest.Test)` in
    `unit` (D12). "§1.3 unregister"'s flows and counters half through `Register`.
  - `syncertest/suite.go`: `Run`'s row-runner parameter (D12), a change to E2's frame, and its
    entry in `syncertest`'s frozen list in `surface_test.go`. Both landed earlier, with the
    frame (#6828), so T3.7 changes neither.
  - `syncertest/lifecycle.go`: the "§1.3 lifecycle" rows (a call on a closed flow and after `Close`
    fails; `Close` returns only once transfers have ended; `src` is never called after `Upload`
    returns), with `Flow.Close` while transfers are queued and running, so RFC 8 offload plan epic
    21's opener runs them too.

  The in-memory construction behind the opener is shared with T3.6's fetch tests and T9.1's
  benchmarks. Its census keeps one entry per block put for the construction's life, so a
  benchmark putting many blocks holds them all; it drops a block's entry when it deletes the
  block, once deletes exist.

  Consumed by E4's and E6's rows, E5's and E7's checks that wait on the syncer's time, S3 and
  epic 21.
- **Acceptance criteria:**
  - `Run`'s read-back check passes over the opener (E2's R15).
  - A row whose call waits 10 s on the pool's clock completes in no real time; under `Link` on
    every call, an upload completes after exactly its link time on the clock, not before.
  - A row whose `done` can never close fails instead of hanging: as the bubble's deadlock when no
    timer is pending, and at `Wait`'s one-hour fake bound when one is. Both are checked by running
    the row in a child process of the test binary and reading its exit and output, since the
    deadlock panic ends the process.
  - The lifecycle rows pass over the opener, each needing only `Hold`, which the S3 store's proxy
    also gives; "`Close` returns only once transfers have ended" holds an upload and a fetch
    mid-stream.
  - `Unregister` with a flow open is refused; after closing it, the store leaves `Stats`.
- **Tests:** at `Syncer` and `Flow`, the consumer's surface, over `codec.Store` on the in-memory
  store. An upload under `Link` of 1 s per call: `Wait` returns with the clock at 1 s plus its
  per-byte time (catches time that never moves under a linked store, E2's D5, R34). `src` wrapped
  to record each call and pass it through (the recording wrapper `CLAUDE.md` allows): no call
  after `Upload` returns (R13). Each lifecycle row verified by breaking `Close` to return before
  its transfers end, and by letting a closed flow's call through. Under `-race` and the leak check.

### T3.8 The reference model, its property test and `FuzzSched`

**Subtask T3.8 estimate: 4 man-days.**

- **Track:** A. **Depends on:** T3.3, T3.4, and RFC 2 plan epic 2's `fuzz` suite for its command.
- **Covers:** R1, R4, R15, R17, R19, R22, R23, R26, R28, R29, R30, R31, R32, R33.
- **Deliverables:** `model_test.go`, package `sched_test`, in two layers, importing only the
  standard library and `sched`. The model, plain loops over slices, O(n) per step, with its own
  round numbers, quantum sums and debts as plain fields: it copies `sched`'s decisions, so it
  checks that a refactor of `sched` still makes them, and cannot judge a rule the two share. What
  it copies: D4's quantum, rounded up to a power of two; D3's parking in rounds of a flow's own
  quantum, its 63-round cap, the credit at a released flow's turn capped at its debt plus one
  quantum, the lag of up to one round in *n* and the quantum while stores rejoining from the store
  wheel wait for their turns, the jumps and the forgiveness at a `Next`'s second jump, a sitting-out
  store's slot estimate (`wheelEst`), and the cap on the credit a turn cut short by a cap keeps,
  one quantum of its own store; D7's and D8's victims; `SetRate`'s moves between buckets. The
  invariant layer, the RFC check, reads the model's plain counts and queues for the class order,
  the bounds, admission, the ledger's reset rule and the no-idle check after a nil `Next`; the cap
  and fair-share checks read work waiting through the model's flow wheel, due and caught-up round,
  and so inherit its parking, the wait bound counts turns over its rings, and the bounds on the
  model's and the scheduler's quanta over the stores on the model's ring with work waiting (at
  least each one's estimate, R19, and at most twice the largest, R23) read its ring; and a few
  fields the model records for it at its turn ends, releases and placings (the
  quantum a flow may carry credit of, `lastQ` and `endQ`, and `stale`, set when a flow's head is
  removed, or when its store's estimate changes so that neither its own quantum nor `lastQ`
  covers its head, until its turn, a correction or its leaving the ring judges it again): RFC 3
  S1, S3, S13, S17, S18, S20 and S22 as this epic reads them (`checkDispatch`,
  `checkAdmission`, `checkPlace`, `turnStarted`'s bound on a head's wait and on carried credit, and
  the ledger's reset rule). S17 but its throttle clause, checked at each dispatch rather than after
  an arrival, per class, with a store's first worker exempt from the fair share and a store not
  yet visited since its splice left out of it (R26, R28); S18 and S22 with a round counted per
  level, and a flow in debt exempt until its debt is paid (R22, R23); S20 with D7's refused case
  named; and no `Next` returning nil with a worker free and work queued. Every exemption the checks
  make names a `decision:` marker in `sched`. A property test over seeded sequences (kind 1), one
  subtest per seed, of arrivals, classes, sizes, cancellations, ends with their held time, flows
  opened and closed, and `AddStore`, `RemoveStore` and `SetRate`, compares the two after every step
  on the entry dispatched, queued or refused. This pull request lands every RFC 3 edit D13 lists,
  and S20's (D7) lands with T3.4's. `fuzz_test.go`'s `FuzzSched` over the same steps, its seeds
  committed. Its command in the `fuzz` suite in `test/suites.yaml` and a line in RFC 3's suites
  paragraph. Consumed by every later change to `sched`, E4's bound and E6's joins among them.
- **Acceptance criteria:**
  - Ten thousand seeded sequences of up to a thousand steps agree with the model and hold every
    invariant.
  - A failing sequence is shrunk by `go test -fuzz`, and its input committed under
    `testdata/fuzz/FuzzSched/`.
  - The fuzz target runs in the nightly `fuzz` suite and its seeds in `unit`.
- **Tests:** at `sched`'s API, which `pool` consumes. Each of eleven faults planted in `sched` for
  the check, one per rule (class order, store level, deficit reset, per-store cap, per-flow cap,
  fair share, displacement, the waiter bound, the pool limit, a jump that forgives the debt it
  skips, a parked flow counted as work waiting), fails the property test within the seeded runs,
  and is reverted (rule 10). The model keeps its own round numbers and debts as plain fields, so a
  wheel fault in `sched` is not copied into it. No double: the model is a second implementation the test compares
  against, never answering for `sched`.
  Two replay rows, `TestCarryAcrossOwnQuantumFall` and its small-pool twin, replay recorded steps,
  each an `op{kind, a, b, c}` literal, so a case does not depend on how runs are drawn; a failing
  run's trace prints its steps in that form, ready to paste as a row.
- **Changed merged code:** T3.8 changed two rules of the merged `sched`, both found by the model's
  S22 checks and both breaking S22 as merged: a flow whose queue empties drops its credit at once,
  rather than when its last transfer ends, and a flow whose turn a cap cuts short keeps at most one
  quantum of its own store. Each is a `decision:` at its site (`drop`, `cutTurn`), with a row in
  `sched_test.go`; the RFC 3 §2.9 reset text changes with it, pending the user's decision.

### T3.9 The fairness rows

**Subtask T3.9 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T3.5.
- **Covers:** R15, R21, R22, R23, R26, R28, R35.
- **Deliverables:** `fair_test.go`: RFC 3 §7.2's "§2.9 no starvation", "§2.9 fair by
  worker-time", "§2.9 store level", "§2.9 lone flow" and "§2.9 classes", through `export_test.go`'s
  half, each transfer a closure over the in-memory store's `Put` or `Get` under E2's `Link`, in a
  bubble; §8.4's "fairness" count. Consumed by S3.
- **Acceptance criteria:** each row's assertion on the clock:
  - "No starvation", in both forms. As RFC 3 states it, B's fetch starts at once, since it runs in
    the fetch half, which A's uploads do not touch (R3). Within one half, where the row has its
    force: A saturating the upload half alone holds the whole pool (R26); B's one upload then
    starts within one round, and while B has work waiting no dispatch takes A past its cap (D13).
  - Worker-time per flow within one quantum when one flow's transfers take four times as long per
    byte, and bytes per flow within one quantum when they do not. The worker-time half holds only
    while a turn spends its quantum before a cap binds (S22's exception).
    The measure: worker-time credited per flow (held time plus deficit minus the running
    transfers' overrun) stays within one quantum; held time is logged.
  - "Store level": the healthy store's flow within one round, and while the healthy store has work
    waiting no dispatch takes the slow store past its cap (D13); with the slow store
    at its cap and the healthy one holding none, the next free worker to the healthy store.
  - "Lone flow", step by step as the row states it: one store, one flow saturating, the flow holds
    the whole pool; a second, idle flow opened, the first still holds it; the second given work,
    it starts on the next free worker and, while the other flow has work waiting, no dispatch takes
    either flow past its cap (D13); a
    second store configured and idle, the busy store holds the whole pool until the second has
    work; the second store holding one long transfer with nothing queued, the busy store holds
    every other worker, and when the second store queues it gets the next free worker.
  - Demand first, background before speculation.
- **Tests:** at the in-memory store's record per store, and at the half's `sched` per flow through
  `export_test.go`. Each row is verified by building the design it names: a byte-charging
  scheduler (four times the workers to the slow flow), no store level, caps on configured stores, a
  global queue within the upload half, which delays B's upload past one round (rule 10). `Link`, never an instant store (R35).

- **Worker-time over the pool:** `TestFairBytesPerFlow` (`fair_test.go`) holds the bytes half,
  reading the credited figure through `export_test.go` (`pool.Credit`, `Held.Charge`/`Took`). The
  worker-time half, `TestFairWorkerTimePerFlow` (`fair_red_test.go`, tag `syncer_fairness`), is
  red as a known failure of the `syncer-fairness` suite under #8275: with transfers an eighth of
  the largest block the slow flow is credited about forty quanta more. Its turns end at the cap
  before they spend their quantum, which S22's exception (added 2026-12-21) covers, at least for
  part of the gap; it stays red as the target of a fix. The scheduler rows
  `TestWorkerTimeEvenWhenOneFlowOverruns` (#8141) and `TestWorkerTimeEvenWhileTheRateMoves`
  (#8202) hold the rule with transfers near the quantum.

### T3.10 The bound rows and the scheduler counts

**Subtask T3.10 estimate: 2.75 man-days.**

- **Track:** A. **Depends on:** T3.5.
- **Covers:** R1, R2, R4, R5, R29, R30, R31, R32, R35, R36.
- **Deliverables:** `bounds_test.go`: RFC 3 §7.2's "§2.1 one limiter", "§2.3 backpressure", "§2.9
  waiter share", "§2.9 bounded queue" (with no speculation queued, D8), "§2.9 eviction" and "§2.9
  waiter bound"; §8.4's "peak in flight", "waiters" and "waiters displaced"; §8.2's pool of one, a
  thousand flows one with work, a flow opened and closed without transferring, the demand at a
  full bound with one speculative entry on another store, and `ctx` cancelled while queued.
  Consumed by S3.
- **Acceptance criteria:** each row and count as RFC 3 states it, at the in-memory store's record
  of calls in flight (peak at the pool, never above), and at `Stats` (waiters at or below the bound,
  displaced counted, refusals by reason).
- **Tests:** through `export_test.go`'s half over the in-memory store under `Link` and `Hold`, in a
  bubble. Each row's wrong design built once to watch it fail: a second limiter at half the pool,
  an unbounded queue, a bound with no share, eviction off. Under `internal/prof`'s leak check.
- **Note:** §8.2's "`ctx` cancelled while queued" is `TestUploadCancelledWhileQueuedLeavesItsQueue`
  in `pkg/syncer/pool/half_test.go`, landed with T3.5, and not repeated in `bounds_test.go`.

## 7. Order of work

```mermaid
flowchart TD
  S1(["S1 syncer interface agreed"]):::sync --> T3_1 & T3_2
  S2(["S2 test foundations in CI"]):::sync --> T3_5
  C6(["RFC 4 plan epic 6 codec.Store"]):::sync -. "Register, Get" .-> T3_6
  F2(["RFC 2 plan epic 2 fuzz suite"]):::sync -. "fuzz command" .-> T3_8
  T3_1["T3.1 The scheduler"]:::blocker --> T3_3["T3.3 Caps, bound, fair share"]
  T3_1 --> T3_4["T3.4 Queues, waiter bound, displacement, eviction"]
  T3_2["T3.2 The registry and the lifecycle"]:::blocker --> T3_5["T3.5 The two pools and Upload"]:::blocker
  T3_3 --> T3_5
  T3_4 --> T3_5
  T3_5 --> T3_6["T3.6 Fetch and Prefetch"]:::blocker
  T3_6 --> T3_7["T3.7 The in-memory opener and the lifecycle rows"]:::blocker
  T3_3 --> T3_8["T3.8 The model and FuzzSched"]
  T3_4 --> T3_8
  T3_5 --> T3_9["T3.9 The fairness rows"]
  T3_5 --> T3_10["T3.10 The bound rows"]
  T3_5 --> K1(["after T3.5: E4 and E5 can start wiring"]):::sync
  T3_7 --> K2(["after T3.7: E4 and E6 can add Group A rows"]):::sync
  T3_7 & T3_8 & T3_9 & T3_10 --> K3(["E3 done: its share of S3"]):::sync
  classDef blocker stroke:#c0392b,stroke-width:3px
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T3.1 to T3.4 and T3.8 need only S1: `sched` is pure. T3.5, T3.9 and T3.10 need S2. T3.6 and T3.7
also need RFC 4 plan epic 6; T3.8, T3.9 and T3.10 proceed while it is pending. Checkpoint after
T3.5: E4's attempt loop and E5's admission have their sites. Checkpoint after T3.7: the Group A
suite runs, and E4 and E6 add their rows to it.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T3.1, T3.3, T3.4 | 10.5 | S1 | the pure scheduler, whole, with its table tests |
| 2 | T3.8 | 4 | PR 1, RFC 2 plan epic 2 | the model, the property test and the fuzz target; open beside PR 3 |
| 3 | T3.2, T3.5 | 7.5 | PR 1, S2 | the registry and the pools: the syncer accepts uploads |
| 4 | T3.9, T3.10 | 5.75 | PR 3 | the §7.2 pool rows and §8.4's counts; open beside PR 5 |
| 5 | T3.6, T3.7 | 5.5 | PR 3, RFC 4 plan epic 6 | everything that needs `codec.Store`: fetches, the opener, the lifecycle rows |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **One flow can fill a fetch half's waiter bound with demand** (D8). Limiting eviction past a
  full own queue to flows under their waiter share would keep background fetches admitted, but
  narrows RFC 3 §4.4's "a demand that finds its queue full evicts". The user decided on
  2026-11-26 to keep §4.4 as written for v1.1, so D8 follows it and its marker names the case.
  Revisit when benchmarks show other flows' background fetches starved: `waiters_full` refusals
  under R38's `reason` while one flow's `syncer_waiters` holds most of the bound (R38 reports it
  per flow; the refusal counter has no flow label).
- **One `Next` can cost more than O(1); three exceptions, two decided** (D3, R20). When stores a
  round or a jump splices back are each in debt past the wheel's 63-round cap, one `Next` re-parks
  each it reaches before a store on the ring dispatches; when the ring empties after a second jump with
  nothing dispatched, the first flow that jump released short is forgiven, so a `Next` jumps at most twice and a lone deep
  debt costs it a fixed number of steps. This stands against RFC 3 §2.9's "Each dispatch costs O(1)" and §8.4's equal counts (B2). The
  user decided on 2026-11-26 to amend RFC 3 to name the exception in both places; D13 lists the two
  edits, which land with T3.8's pull request. T3.1 keeps the capped wheel and its `ponytail:`
  marker. The second exception, stores sitting out beside only faster stores re-parking at their
  slot, is open: crediting a sitting-out store at least its own quantum per round passed would
  remove it, and is the user's decision; until then D3, R20 and the code's `ponytail:` name it.
  The third, a mid-round `SetRate` past a round's held quantum (#8202), the user decided on
  2026-12-15 to name in RFC 3 beside the first, with the head's delay it causes: §2.9 (its
  dispatch-once-a-round and O(1) text), §2.10's quantum row, §6's S18, §7.4's and §8.5's B2 rows
  and §8.4, each marked as added after the user's acceptance; D3, R20 and a `ponytail:` at
  `turn` name it in the plan and the code.
- **B3 crossed halves; decided** (D13). RFC 3 §7.4's B3 saturated uploads on one flow and
  measured a second flow's fetches, which run in the other half, so its cap clause measured
  nothing. The user decided on 2026-11-26 that B3's second flow issues uploads, so the cap clause
  tests the upload scheduler, and the fetch wait beside upload load stays as a separate reported
  figure. The RFC 3 text lands with T3.8's pull request; E9 owns the benchmark.
- **The quantum may be up to twice RFC 3 §2.10's figure** (D4), and R23's "within one quantum" is
  judged against the quantum used. §2.10 says nothing is gained above the figure, not that more is
  wrong; an exact maximum costs O(log s) per change of the waiting set.
- **E3's pool checks wait on RFC 4 plan epic 6 for `Register`.** The RFC 3 plan's §3.3 lets the
  scheduler's checks run on uploads before `codec.Store` lands, but `Register` takes a `Store`, and
  `codec.New` builds one only from RFC 4 plan epic 6's T6.3, the working codec whose `Get` and
  `Health` are real; before it, `New` refuses every configuration. So T3.2, T3.5, T3.9 and T3.10
  test the unexported registry and halves through `export_test.go`, and only T3.6 and T3.7 go
  through `Register`.
- **The plan's epic 3 outline moved in four places**, which is why this epic has 10 subtasks and
  33.25 man-days against the plan's 11 and 35. E3 writes only the fixed values it reads (D9); the
  hook for E4's throttle limit is the per-store bound's gate, whose setter E4 adds; joins in the
  model are E6's (R33); and "§1.3 unregister"'s health state is E5's with its probes (R11), where
  the plan's epic 3 "Done when" lists it here.
- **The least certain estimates** are T3.5 (the lock between dispatch, `ctx` ends and `Close`
  under `-race`) and T3.8 (a model whose agreement on "who runs next" needs `sched`'s tie-breaks
  written down, which T3.1 does as it goes).
- **The store level's round robin is one flow turn per store visit.** RFC 3 §2.9 says the store
  level uses "the same round robin" without a deficit of its own. Each visit gives one flow on the
  store its turn, so a store's share is one turn per round whatever its number of flows, which is
  what the "§2.9 store level" row asserts, and why a round is counted per level (R22, D13).
  T3.1 writes this at the site.
