# Flaky tests: the shapes they take and how to find them

A flaky test passes and fails on the same code. Every scenario on this page broke a real DittoFS
test: S1 to S18 grew out of the small-machine flakes of #4244, S19 to S27 out of other closed
flaky-test issues. Each one says how the failure looks, a real case, the fix the repo
accepts and, where one was tried, the fix it refuses.

The rule behind every fix is the one in [`CLAUDE.md`](../../CLAUDE.md#writing-tests): fix the race,
in the test or in the code. Never add a retry, raise a timeout or skip the test to get green. A
flake you cannot fix yet goes in `test/harness/quarantine.yaml` with an issue and an expiry date
([Known failures, expected skips and quarantine](testing.md#known-failures-expected-skips-and-quarantine)).
The harness's own policy on retries and quarantine is
[RFC 29 §4.7](rfcs/rfc-29-test-harness.md).

What the closed flaky-test issues teach first:

- **Many were a bug in the product** (S13). Each time a rerun went green, it hid a real defect
  (#568, #996, #1866). Read the product path before calling a failure a test flake.
- **A first fix that only raised a number did not hold.** #1777 raised a busy timeout from 1 ms
  to 50 ms and failed again. A recurrence after any fix (#1322, #1701) means the cause was not
  all found: read again rather than raise a bound.

## Contents

- [Before you call it flaky](#before-you-call-it-flaky)
- [Runs that bring flakes out](#runs-that-bring-flakes-out)
- [Searching for the shapes](#searching-for-the-shapes)
- [The scenarios](#the-scenarios)
- [What finding them taught us](#what-finding-them-taught-us)

## Before you call it flaky

Some red runs are not a flaky test (S18). Check these first:

- **Read the failure message**, not only the test name. An EOF from a stalled server, an OOM kill
  (`signal: killed`) or a full disk is the run, not the test.
- **Many tests in one job, in the same minute**: a shared outage (every S3-backed e2e test failed
  at once on `create store: EOF`).
- **Fails every run from one commit**: merge skew, two PRs green on their own base that break
  together (#7432). Bisect it; it is a regression, not a flake.
- **Tooling**: a dropped Go proxy stream or a broken tool download (#7447, #7450).
- **A known failure that stopped at another line**: see S25.
- **History**: `dt history --ci SUITE/TEST` gives the pass, fail and flaky counts of the last CI
  runs on develop (it reads the GitHub API, with the token in `GITHUB_TOKEN`; without `--ci` it
  reads only this checkout's runs). The test's open `flaky` issue has the earlier sightings.

## Runs that bring flakes out

An idle machine hides most flakes: #7156 failed under disk load and passed 4 runs of 4 under the
same load once fixed (#7803). Use more than plain repeats:

| Run | How | Brings out |
|---|---|---|
| R1 repeat | `-count=100` (or `ditto-run ... -- -run TestX -count=100`) | most shapes, given enough runs |
| R2 order | `-shuffle=on`; reproduce with `-shuffle=<seed>` | S9 shared state |
| R3 few CPUs | `-cpu 1,4`, then CPU load (`taskset -c 0,1`, one busy loop per CPU) | S5, S6, S7, S20, S23 |
| R4 slow disk | `fio --name=load --rw=write --bs=1M --size=1G --numjobs=2 --time_based --runtime=120 --unlink=1 --fsync=256 --directory=DIR` beside the run (set `--runtime` to cover it), with DIR on the disk the test's `t.TempDir()` uses (not a tmpfs) | S3, S10, S24 |
| R5 base | the same run on the base branch | tells a new flake from an old one |

- Run `-race` too, and without `-race` for a test that skips under it (allocation counts): a
  `-race` stress never runs those.
- `-cpu 1` cuts both ways: it hid one flake and broke another on every run.
- A whole-package run and an isolated run differ: some base flakes fail only beside their
  neighbours. Prove an old flake on the base (R5) before you leave it out of a PR.
- Run a test with the build tags of its suite (`test/suites.yaml`), or through
  `test/harness/bin/dt run SUITE`: without them a tagged file does not compile into the run, and
  `go test` says `ok` with `no tests to run`.
- Load runs (R3 with load, R4) go on your own machine or VM, never on the shared `ditto-run`
  queue, where the load slows other people's jobs. A VM the size of a GitHub runner (4 CPUs,
  16 GB) is the reference.
- When repeats find nothing, pin the bad order instead: a hook in the test,
  or a short delay injected in the product between the two lines that race. The test then fails
  every run, and stays as the regression test once the delay is gone.

## Searching for the shapes

`dt flaky scan` reads Go test files and lists the lines that look like a scenario, as
`FILE:LINE: SCENARIO: why`. Its hits are suspects to read against their scenario, not verdicts.

```bash
test/harness/bin/dt flaky scan                # the test files the branch commits (commit first)
test/harness/bin/dt flaky scan pkg/journal    # every test file under a folder
```

It finds S1, S2, S3, S7, S8, S9, S11, S19 and S20. It parses the code, so an aliased import does not
hide a call, and it leaves out the safe forms: a sleep or a wall-clock deadline inside a poll loop
(a loop around a subtest does not count), a short timer that shows nothing arrives, `t.Setenv` (and
an `os.Unsetenv` of a name the same test or its parent gave to `t.Setenv`, or state put back inside a function literal given to `t.Cleanup`; `t.Cleanup(restore)` and `defer os.Setenv(k, old)` are still reported),
port 0 and `runtime.Stack`. It takes any loop for a poll loop, so a sleep then a check, or a
wall-time bound, in a loop over cases is found by reading. So are a port helper that returns a
number to bind later (S8), a port on every address (`":12049"`, `"0.0.0.0:2049"`), a bare
`<-time.After(d)` used as a sleep, an `Advance` in a loop that waits on a ticker made before it
(S20; it takes any method called `Advance` for the clock's), and a call through a dot-import (`import . "time"`). It sees only a window it can read as
under a second: a 5 s window around real work (S3), one held in a variable, or one set by
`context.WithDeadline`, is found by reading. It reads every string for S8, so a port written in an
error message or a command argument is a suspect to dismiss. With no PATH it reads the committed
changes only, and warns when a test file has changes that are not committed. A clean scan is not a
clean test.

Everything else is found by reading: every test that starts a component with workers, an injected
clock or a fault hook (S5, S6, S12, S14, S15, S16, S20 to S24, S27), and every changed product file
with a goroutine, a `select` or a deferred release (S13). S4, S10, S17, S18, S25 and S26 show in the
failure more than in the code.

## The scenarios

The code under a scenario is an illustration, not code from the repo: it shows the shape to look
for and the shape of the fix. Its names stand for what a real test builds: `clk` is an injected
fake clock, with `Advance` and `Pending` (the timers waiting on it); `waitUntil(t, what, cond)`
polls `cond` with a short pause and fails at a generous deadline; a method such as `HoldRefill`
is a per-instance hook set from `export_test.go`.

| Id | Scenario |
|---|---|
| [S1](#s1-sleep-then-check) | Sleep, then check |
| [S2](#s2-wall-time-as-the-assertion) | Wall time as the assertion |
| [S3](#s3-a-short-window-for-real-work) | A short window for real work |
| [S4](#s4-retry-until-it-passes) | Retry until it passes |
| [S5](#s5-a-background-worker-races-the-test) | A background worker races the test |
| [S6](#s6-the-clock-moves-before-the-timer-exists) | The clock moves before the timer exists |
| [S7](#s7-goroutine-order-taken-for-granted) | Goroutine order taken for granted |
| [S8](#s8-a-port-reused) | A port reused |
| [S9](#s9-state-shared-between-tests) | State shared between tests |
| [S10](#s10-the-hosts-disk-is-on-the-path) | The host's disk is on the path |
| [S11](#s11-wall-clock-for-expiry) | Wall clock for expiry |
| [S12](#s12-the-test-asserts-what-the-code-does-not-owe) | The test asserts what the code does not owe |
| [S13](#s13-the-product-races-the-test-is-right) | The product races, the test is right |
| [S14](#s14-a-bound-below-the-noise) | A bound below the noise |
| [S15](#s15-a-fault-hook-that-catches-too-much) | A fault hook that catches too much |
| [S16](#s16-a-goroutine-leaks-past-the-test) | A goroutine leaks past the test |
| [S17](#s17-a-cache-outside-the-process) | A cache outside the process |
| [S18](#s18-not-the-test-the-run-itself) | Not the test: the run itself |
| [S19](#s19-a-counter-of-the-whole-process) | A counter of the whole process |
| [S20](#s20-a-fake-clock-mixed-with-real-time) | A fake clock mixed with real time |
| [S21](#s21-the-wait-ends-before-the-state-it-checks) | The wait ends before the state it checks |
| [S22](#s22-a-fixture-sized-for-the-happy-path) | A fixture sized for the happy path |
| [S23](#s23-a-race-hoped-for-not-made) | A race hoped for, not made |
| [S24](#s24-reopened-right-after-close) | Reopened right after close |
| [S25](#s25-a-known-failure-pinned-to-one-message) | A known failure pinned to one message |
| [S26](#s26-a-random-value-meets-a-gap-in-the-oracle-or-the-tool) | A random value meets a gap in the oracle or the tool |
| [S27](#s27-closed-before-its-users-stop) | Closed before its users stop |

### S1. Sleep, then check

- **Looks like**: an assertion right after a `time.Sleep` fails on a slow runner, passes locally.
- **Example**: grace timers checked after a fixed sleep (#3829).
- **Fix**: wait on the event (a callback channel, a hook, the condition polled) with one generous
  backstop. A duration the code waits on is advanced on the injected clock, not slept.
- **Refused**: a longer sleep.
- **Not a suspect**: a short sleep between polls of the real condition, with a deadline.

```go
// flaky: 80 ms is a guess at how long the check takes on this machine
m.Start()
time.Sleep(80 * time.Millisecond)
if m.State() != Unhealthy {
	t.Fatalf("state = %v, want Unhealthy", m.State())
}

// fixed: the monitor reads clk; move it once its timer waits, then wait on the effect
m.Start()
waitUntil(t, "check timer armed", func() bool { return clk.Pending() > 0 })
clk.Advance(interval)
waitUntil(t, "unhealthy", func() bool { return m.State() == Unhealthy })
```

### S2. Wall time as the assertion

- **Looks like**: "took 202 ms, want under 100 ms"; "9.61 s, want under 5 s".
- **Example**: a refused write asserted to return within 5 s took 9.61 s on a Windows runner
  (#2047).
- **Fix**: inject the clock the code reads and move it. Where none can be injected, the bound is a
  generous deadline and a comment says the deadline is the assertion. A row about contention
  asserts lock waits, not latency (#4216).
- **Refused**: a bigger number of milliseconds.

```go
// flaky: the assertion is how fast this machine is today
start := time.Now()
c.Lock(ctx, 0, 0)
if d := time.Since(start); d > 100*time.Millisecond {
	t.Fatalf("Lock took %v, want under 100ms", d)
}

// fixed: assert that Lock returns; the generous bound is the assertion, and says so
done := make(chan struct{})
go func() { c.Lock(ctx, 0, 0); close(done) }()
select {
case <-done:
case <-time.After(30 * time.Second): // the bound is the assertion: Lock must not wait on a holder
	t.Fatal("Lock blocked")
}
```

### S3. A short window for real work

- **Looks like**: `context deadline exceeded`, a readiness wait that runs out, only on a busy
  machine.
- **Example**: the first write raced the spare pool's first fill inside a fixed 5 s window
  (#4200, fixed by #4202).
- **Fix**: wait for the precondition first (the pool idle, a ready hook), then act once; or take
  the slow work off the path (S10).
- **Refused**: 5 s raised to 30 s.

```go
// flaky: 5 s for a write that first waits on a pool still filling
ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
defer cancel()
err := j.Write(ctx, data)

// fixed: wait for the precondition, then act once, with no window on the action
waitUntil(t, "spares ready", j.SparesReady)
err := j.Write(ctx, data)
```

### S4. Retry until it passes

- **Looks like**: a loop of N attempts with a sleep, and the test still fails one run in fifty.
- **Example**: a mount retried 3 times 1 s apart (#4244); a refused take retried
  in a tight loop that used up a version budget on a slow disk (#5613).
- **Fix**: wait on the real precondition, then do the action once; or start from a state that
  cannot refuse (the package's test fixture with its pools ready). A retry the fixture owns, for
  a refusal the code documents, with a comment saying why, is not this shape.
- **Refused**: more attempts.

### S5. A background worker races the test

- **Looks like**: a count or state read once is off by one, or one step stale: "1 entries
  missing", "read 0 removal records".
- **Example**: the refill worker took the roll's segment (`roll_test.go`, #3786); a ledger read
  before the worker took the failed seal's window (#3837).
- **Fix**: a per-instance hook from `export_test.go` that parks the worker, a wait for the worker to
  go idle, or a poll on the real condition. After a call that hands work to a worker, wait on the
  condition; never assert the moment the call returns.
- **Refused**: a sleep "for the worker to finish".

```go
// flaky: the refill worker may or may not have run between Roll and the read
j.Roll()
if n := j.Segments(); n != 2 {
	t.Fatalf("segments = %d, want 2", n)
}

// fixed: the worker parks at its first step until the test releases it
release := j.HoldRefill(t)
j.Roll()
if n := j.Segments(); n != 2 {
	t.Fatalf("segments = %d, want 2", n)
}
release()
```

### S6. The clock moves before the timer exists

- **Looks like**: an injected clock is advanced and the timeout or backoff never fires.
- **Example**: one advance landed before the loop armed its backoff timer (`groupcommit_test.go`,
  #3893).
- **Fix**: wait until the clock has a pending timer, or advance until the effect shows.

```go
// flaky: Advance can run before the loop arms its timer, and then nothing fires
go loop.Run(ctx)
clk.Advance(backoff)

// fixed: advance once the loop waits on the clock
go loop.Run(ctx)
waitUntil(t, "backoff timer armed", func() bool { return clk.Pending() > 0 })
clk.Advance(backoff)
```

### S7. Goroutine order taken for granted

- **Looks like**: passes on 8 CPUs, fails with GOMAXPROCS 1 or 2, or the other way round.
- **Example**: a racing commit goroutine put two files in one batch (`groupcommit_test.go`, #3852).
- **Fix**: a hook parks one side at the exact point, so the test sets the order.

```go
// flaky: hopes a reaches the batch before b starts
go commit(a)
runtime.Gosched()
go commit(b)

// fixed: a hook parks a inside the batch window, then b goes
parked := g.HoldBeforeFlush(t) // closed once a commit waits in the window
go commit(a)
<-parked
go commit(b)
```

### S8. A port reused

- **Looks like**: `bind: address already in use`, or the test talks to another test's server.
- **Example**: a port free on one loopback family only (#6602, 2 failures in 5,872 runs; #7210).
- **Fix**: listen on `127.0.0.1:0` and pass the listener or read the bound address, never pick a
  number, close it and bind later. A test that needs one number on two addresses picks one free on
  both (#6647). For a real restart, poll until the port binds again.

```go
// flaky: the port is free when picked, not when bound
port := freePort(t)
go srv.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", port))

// fixed: bind port 0 and hand the listener over
ln, err := net.Listen("tcp", "127.0.0.1:0")
if err != nil {
	t.Fatal(err)
}
go srv.Serve(ln)
addr := ln.Addr().String()
```

### S9. State shared between tests

- **Looks like**: passes alone, fails in the package, with `-shuffle=on` or on the second `-count`.
- **Example**: Kerberos system files left changed by another e2e test (#3054).
- **Fix**: `t.Setenv`, `t.TempDir`, `t.Cleanup` that restores, and state passed in instead of
  global. The scan also reports `os.Stdout` or `os.Stderr` reassigned here: inject an `io.Writer`.

```go
// flaky: the value stays for every later test in the binary
os.Setenv("DITTOFS_PASSPHRASE", "secret")
os.Chdir(dir)

// fixed: restored when the test ends, and refused under t.Parallel
t.Setenv("DITTOFS_PASSPHRASE", "secret")
t.Chdir(dir)
```

### S10. The host's disk is on the path

- **Looks like**: an EOF from the API, a readiness wait or a deadline that runs out only when the
  disk is busy. Goroutine dumps parked in a sync (`Sync`, `SyncDir`, `ftruncate`).
- **Example**: synced Badger commits held a sign-in past the API's write bound under disk load
  (#7156, fixed by #7803).
- **Fix**: when the test does not measure durability, open the store without syncs (the store's
  unsynced option, with a `decision:` comment). When it does, keep the syncs and make the bound
  generous.

### S11. Wall clock for expiry

- **Looks like**: a TTL, lease or cache expiry checked against `time.Now()`.
- **Example**: two wall-clock budgets (#2119); a 1 ms lease raced the reaper (#3385).
- **Fix**: an injected clock, aged by the test.

```go
// flaky: whether the lease has expired depends on how long the run took
l := m.Grant(time.Millisecond)
if !time.Now().After(l.Expiry) {
	t.Fatal("lease still live")
}

// fixed: the manager reads clk, and the test ages it
m := newManager(clk)
l := m.Grant(ttl)
clk.Advance(ttl + time.Nanosecond)
if !m.Expired(l) {
	t.Fatal("lease outlived its ttl")
}
```

### S12. The test asserts what the code does not owe

- **Looks like**: an assertion on a behaviour that happens on some runs only, which the spec does
  not promise.
- **Example**: a directory delegation recall required for a mode change, which the server does not
  owe (#4244).
- **Fix**: assert only what the spec owes.

### S13. The product races, the test is right

- **Looks like**: a rare failure with a plausible product error; a different test fails on
  unrelated PRs; the same binary passes and fails.
- **Example**: a backoff picked the fired timer over a cancelled context half the time (#2571); a
  reservation released after the response was sent (#2086, fixed by #2097); a deferred cleanup
  deleted a snapshot's result before a late waiter read its error (#1866, fixed by #2036).
- **Find**: in changed product code, a `select` on a timer and `ctx.Done()` where both may be ready
  (Go picks one at random), a `defer` release in a goroutine whose last step sends the answer, a
  `delete(m, id)` in a deferred cleanup.
- **Fix**: the product. Check `ctx.Err()` first, release before the visible send, keep a result until
  its last waiter has read it. The test stays.

```go
// flaky product code: when both are ready, select picks one at random
select {
case <-timer.C:
	return retry()
case <-ctx.Done():
	return ctx.Err()
}

// fixed: a cancelled context wins every time
select {
case <-timer.C:
	if err := ctx.Err(); err != nil {
		return err
	}
	return retry()
case <-ctx.Done():
	return ctx.Err()
}
```

### S14. A bound below the noise

- **Looks like**: "19 is not less than 16"; "ratio 0.58 below 0.6".
- **Example**: a contention bound under stripe noise (#3286; #1790 failed again after a first fix
  that took the median of three).
- **Fix**: hold the source of the noise, then derive the bound from the mechanism.
- **Refused**: a wider bound.

### S15. A fault hook that catches too much

- **Looks like**: an injected hold or failure also stops a call the test did not mean; or the test
  hangs until the package timeout, which no quarantine catches.
- **Example**: a hold on every sync also caught the pool's spare sync (#4217, fixed by #4227); a
  probe write queued behind the hold the test itself had to release (#7593, #7602).
- **Fix**: narrow the hook to the file or the caller it targets and check that it fired; make the
  probe non-blocking, or stop the competing worker for the row.

### S16. A goroutine leaks past the test

- **Looks like**: a goroutine leak check names a tick or watcher goroutine.
- **Example**: a notice tick goroutine (#7787, open); workers left running when a `Fatalf` ran
  before their stop was registered (#5765; the failure itself was a product race, S13, fixed by #5797).
- **Fix**: `Close` joins every goroutine it started; register `t.Cleanup(stop)` before any code
  that can fail.

### S17. A cache outside the process

- **Looks like**: the kernel NFS client, the page cache or a DNS cache serves old data.
- **Example**: the NFS client's page cache served the original bytes, so a read was not cold
  (#4244).
- **Fix**: drop the cache in the test (`/proc/sys/vm/drop_caches`, a remount) before the read. It
  changes the whole host: such a test never runs with `t.Parallel`.

### S18. Not the test: the run itself

Outages, OOM kills, a full disk, merge skew and tooling: see
[Before you call it flaky](#before-you-call-it-flaky). A Windows-only failure with no timing shape
in the test cannot be reproduced on Linux: say so in the issue rather than guess a fix.

### S19. A counter of the whole process

- **Looks like**: "1 allocations over 256 Reads, want 0"; a goroutine count one off.
- **Example**: `MemStats.Mallocs` counted a runtime allocation (#7150, fixed by #7151); a goroutine
  count read before the host's connection was served (#7201); Badger's compactors, on a 50 ms
  ticker, counted in every 1 MiB round because it ran longer than the 4 KiB one, and a store read
  allocated more once the store clock's commit, each second, had landed since its key was
  written (#7867).
- **Fix**: `testing.AllocsPerRun`, or one P with the collector off and the lowest of several
  batches (noise only adds), restored in `t.Cleanup` and never with `t.Parallel`. When the fixture
  runs work on timers, the lowest batch still holds it in proportion to its length: count only the
  call's allocations, the heap profile's records at `runtime.MemProfileRate` 1 whose stack holds
  the measured loop's frame, less those of the one dependency function whose cost follows the clock
  (`internal/vfs/allocs_test.go`). Count goroutines by identity, after an event proves they exist.
- **Refused**: a wider bound.

```go
// flaky: Mallocs counts every goroutine in the process, the runtime's own included
var before, after runtime.MemStats
runtime.ReadMemStats(&before)
r.Read(buf)
runtime.ReadMemStats(&after)
if n := after.Mallocs - before.Mallocs; n != 0 {
	t.Fatalf("allocations = %d, want 0", n)
}

// fixed: AllocsPerRun runs on one P and averages over the runs
if n := testing.AllocsPerRun(256, func() { r.Read(buf) }); n != 0 {
	t.Fatalf("allocations per Read = %v, want 0", n)
}
```

### S20. A fake clock mixed with real time

- **Looks like**: "timed out waiting for liveness 70 s into the drain"; an 8 s bound runs out in
  3.6 s of real time.
- **Example**: the test moved the node clock as soon as liveness read live, before every loop had
  set its next wait, so a poll then waited with the clock still (#6847, fixed by #6928). More: #5577, #6444, #6920, #7394, #7486.
- **Find**: an `Advance` inside a loop with a `Sleep`, a poll or a real deadline, or while real work
  (an fsync, a store call) is in flight.
- **Fix**: move the clock only when every loop is parked (a "next wait set" hook, no call in
  flight), in steps under the product's own timers, and bound the wait in clock turns.
- **Refused**: bigger steps or a longer real budget.

```go
// flaky: the clock jumps while real store work is still in flight
for !drained() {
	clk.Advance(10 * time.Second)
	time.Sleep(50 * time.Millisecond)
}

// fixed: advance only when every loop waits on the clock, in small steps, bounded in turns
for turn := 0; !drained(); turn++ {
	if turn == maxTurns {
		t.Fatalf("not drained after %d turns", maxTurns)
	}
	waitUntil(t, "loops parked", func() bool { return clk.Pending() == loops })
	clk.Advance(step) // under the product's shortest timer
}
```

### S21. The wait ends before the state it checks

- **Looks like**: "freed_bytes is 0 after the retry": the test waited for one signal and read
  another that comes later.
- **Example**: waited for used bytes to reach 0, then read the freed bytes, which rise after
  (#3856, fixed by #3858). More: #2968, #4215, #4852, #5004.
- **Find**: a wait on value A followed by an assertion on value B; "file not empty" as "file
  ready"; a hold on any actor as proof that one given actor ran; a signal left from an earlier
  phase.
- **Fix**: wait on the last step of the operation, or on the exact value asserted.

```go
// flaky: used reaches 0 before freed is counted
waitUntil(t, "used is 0", func() bool { return l.Used() == 0 })
if got := l.Freed(); got != want {
	t.Fatalf("freed = %d, want %d", got, want)
}

// fixed: wait on the value the test asserts
waitUntil(t, "freed bytes counted", func() bool { return l.Freed() == want })
```

### S22. A fixture sized for the happy path

- **Looks like**: "vfs: retry shortly: capacity", "refused by the spare limit", a version or space
  budget used up.
- **Example**: 2 spares for 5 writers (#4169). More: #4160, #4756, #7147, #7148.
- **Find**: exact sizes in fixtures; compare demand with supply, counting the product's own
  background use in the demand.
- **Fix**: size per concurrent actor plus a margin, or wait for the pool to settle before the first
  write; treat a refusal the code documents as an answer.
- **Refused**: retrying the refusal in the test.

### S23. A race hoped for, not made

- **Looks like**: "want at least 2 overlapping"; "no status turn within ten turns".
- **Example**: a lower bound on goroutine overlap (#2091); a busy spin as a rendezvous (#1264,
  fixed by #1265). More: #5212, #5727, #6443.
- **Fix**: make the interleaving by construction (each side parks until the other is in the
  window), or loop until the event arrives with a long backstop.

```go
// flaky: hopes the two calls overlap
go w.Do(a)
go w.Do(b)
waitBoth()
if peak.Load() < 2 {
	t.Fatal("calls did not overlap")
}

// fixed: a hook parks each call in the window until the other one is there too
var inside sync.WaitGroup
inside.Add(2)
w.SetInWindowHook(t, func() { inside.Done(); inside.Wait() })
go w.Do(a)
go w.Do(b)
```

### S24. Reopened right after close

- **Looks like**: Badger "Cannot acquire directory lock" on the test's own temp store; on Windows,
  error 32 or 33 removing a file just closed.
- **Example**: Linux drops a flock only when the last reference to the file goes, and another
  thread's `/proc` fd read can hold one (#5654, fixed by #7764); a forked `go list` held one until
  its exec (#6848). More: #714, #1585.
- **Fix**: wait for the lock's release before reopening; keep tests that spawn processes in their
  own test binary; one idempotent close.

```go
// flaky: another reference to the lock file can outlive Close for a moment
db.Close()
db, err = badger.Open(opts) // "Cannot acquire directory lock"

// fixed: reopen once the lock is free (lockFree tries a non-blocking flock)
db.Close()
waitUntil(t, "directory lock released", func() bool { return lockFree(dir) })
db, err = badger.Open(opts)
```

### S25. A known failure pinned to one message

- **Looks like**: a row in the known-failures list graded as new, because this time it stopped at
  its other failing line.
- **Example**: #4230, #4764, #7474; six known failures in one slow run read as a flake (#7703).
- **Fix**: make the stop deterministic, or report every stop under the one graded message. Read
  the run's known count before calling it flaky.

### S26. A random value meets a gap in the oracle or the tool

- **Looks like**: about half the runs fail with the stack inside the tool; a seeded model fails for
  some seeds only, the same way each time.
- **Example**: a random 32-bit value the pynfs tool packs as signed (#7613); an expected table that
  cannot hold for some random draws (#1923, fixed by #1960); a model gap only some seeds reach
  (#7555).
- **Fix**: fix the tool or the model and pin the seed as a corpus row. Quarantine only meanwhile.

### S27. Closed before its users stop

- **Looks like**: "sql: database is closed", "panic: DB Closed" at the end of a test, on slow or
  `-race` runs.
- **Example**: a rollup ticker ran on closed metadata stores (#1543, fixed by #1549); a sync worker
  called Badger after the store closed (#1722, fixed by #1724).
- **Find**: `defer store.Close()` or `t.Cleanup(store.Close)` registered after the component that
  starts workers (cleanups run last in, first out); shutdown that closes stores before joining
  workers.
- **Fix**: stop and join the workers, then close the store; in a test register the store's close
  first, so it runs last.

```go
// flaky: cleanups run last in, first out, so the store closes before the service stops
svc := startService(t, store) // registers t.Cleanup(svc.Stop)
t.Cleanup(func() { store.Close() })

// fixed: register the store's close first, so it runs after the service has stopped
store := openStore(t)
t.Cleanup(func() { store.Close() })
svc := startService(t, store)
```

## What finding them taught us

- A new shape gets a scenario here: an id, how it looks, how to find it, a real case, the fix,
  and code when the shape has one.
- The same test can hide behind load for months: run R3 and R4 before calling a test stable.
- A pinned order (a hook or an injected delay) beats any number of repeats, and becomes the
  regression test.
- The first answer to a flaky issue is the cause, not a quarantine or a rerun.
