---
name: ditto-run
description: Run a DittoFS branch's or pull request's Go tests on the shared test queue with `ditto-run`. Use when asked to run tests on ditto or the queue, to repeat a test many times or hunt a flaky test, to time something with the machine to itself, to check on, read or cancel a queued job, or to understand why a job waits or exits 75 or 124.
---

# Running tests with `ditto-run`

`ditto-run` sends a branch's Go tests to a shared queue. The queue holds the job until there is room,
runs it under your own account and keeps its log. You never pick a machine: the queue does.

## Before you start

1. Have an account on the test host and a way to reach it over SSH, usually a host alias in your
   `~/.ssh/config`. The name of the alias is yours to choose: below it is written `<host>`. If you
   do not have access yet, ask the maintainers. Run the commands below on the host, for example
   `ssh <host> 'ditto-run status'`.
2. **Push your branch first.** The job fetches the code from `github.com/cubbit/dittofs`, never from
   your disk. Uncommitted or unpushed changes are not tested.
3. Know the packages you want: at least one is required.

## Commands

```bash
ditto-run --pr 7152 ./internal/node/                      # a pull request, merged or not
ditto-run --ref develop --lease 1h ./pkg/secrets/...      # a branch or a full commit id
ditto-run --ref my-branch ./pkg/secrets/ -- -run TestX -count=50 -shuffle=on
ditto-run status          # the queue and the reserved windows
ditto-run log 12          # output of job 12 so far
ditto-run cancel 12       # stop job 12, running or waiting
```

`ditto-run` prints the job number, follows the job and exits with the job's code. Run
`ditto-run --help` for the current options.

## Options

| Option | Default | Meaning |
|---|---|---|
| `--pr N` or `--ref REF` | one is required | What to test: a pull request's head, or a branch or full commit id. |
| `PACKAGE...` | required | Go package patterns, passed unchanged to `go test`. |
| `--lease 15m`, `1h`, `3h` | `15m` | The most time for build and tests together. |
| `--profile ci` or `full` | `ci` | `ci`: a small share (4 CPUs, 16 GB), may run beside another `ci` job. `full`: the whole machine, alone. Use `full` only for timing. |
| `--idle N` | `10` | Minutes without output before the run is ended. |
| `-- FLAGS` | none | Extra `go test` flags, after a lone `--`. |

The tests always run with `-race -v -p=1` (one package at a time), and with `-count=1` unless you
pass another count. A build step runs first and stops the job if it fails.

## Choosing packages

The patterns go straight to `go test`:

| Pattern | Runs |
|---|---|
| `./internal/node/` | that package only |
| `./internal/node/...` | that folder and everything below it |
| `./...` | the whole module (can take hours under `-race`) |
| `.` | the root package only: **not** "everything" |
| `./a/ ./b/...` | several, in one job |

Prefer a few jobs by area over one huge job.

## Flags after `--`

Your flags come after the ones `ditto-run` sets, so they win, except `-timeout`, which follows the lease.

| Goal | Flags |
|---|---|
| One test | `-- -run TestName` |
| Repeat N times | `-- -count=50` |
| Flaky hunt | `-- -run TestName -count=100 -shuffle=on` |
| Random test order | `-- -shuffle=on` (Go prints the seed; rerun with `-shuffle=<seed>` to reproduce) |
| Stop at the first failure | `-- -failfast` |

The lease covers the build and all N repetitions, so raise it for big counts.

## Lease

- It is a **ceiling**, not a booking: a job that ends early frees its place at once.
- It is **not renewed or extended.** When it ends the run is stopped, Go prints where it was, and
  the exit code is 124. Submit again with a longer lease.
- Waiting in the queue does not count in the lease.
- A run silent for `--idle` minutes is ended with 124 even before the lease. Raise `--idle` for a
  quiet, slow test.

## Waiting

- A job stays **PENDING** while there is no room for it, or while it would run into a reserved
  window (a time kept for scheduled runs). `ditto-run status` shows why.
- A job can wait for scheduled runs or other work to finish. If that takes more than 30 minutes it
  gives up with exit 75.
- Do not count on starting a job inside a reserved window. For a long run, check `status` first.

## Reading the result

| Exit code | Meaning | What to do |
|---|---|---|
| 0 | tests passed | |
| 124 | stopped: lease ended or no output | Look at where the log stops. Resubmit with a longer `--lease` or `--idle`, or fewer packages. Do not loop. |
| 75 | not run: it waited more than 30 minutes | **Not** a test failure. Resubmit later. |
| other | build or tests failed | Read the log, which ends with `ditto-run: exit N`. Report the failing test and its output. |

The log also names the exact commit tested (`ditto-run: commit <sha>`).

## Knowing a job ended

- In the terminal, `ditto-run` follows the job and exits with its code. For a job already
  submitted, use `ditto-run status` and `ditto-run log N`.
- The team's Slack channel gets a message when a job ends (passed, failed or did not run). It can
  be missing for a job that was refused or cancelled while waiting, so rely on `status` and `log`.

## For an agent

1. Confirm the branch is pushed.
2. Run `ditto-run status`.
3. Submit the smallest package set, with `ci` and the shortest lease that fits.
4. Say in the chat which job number you wait for, and poll `status` and `log N`.
5. Read the result by exit code, and quote the failing test and its log lines.
6. Cancel jobs you no longer need.

## Rules

- **Always use `ditto-run`** for a branch's tests on the test host. Do not run the scheduled-run
  scripts, `sudo flock` or a raw test binary for that: the queue cannot order what it does not see.
- Do not queue the same run twice.
- Never put secrets or credentials in a command line, a flag or a log you share.

## Troubleshooting

| Symptom | Likely cause | Try |
|---|---|---|
| Job stays PENDING | no room, or a reserved window ahead | `ditto-run status`; wait, or use a shorter lease |
| RUNNING but no output | waiting for other work to finish | `ditto-run log N`; it gives up after 30 minutes (75) |
| Exit 124 with a lease message | lease too short | resubmit with `--lease 1h` or `3h` |
| Exit 124 with "no output" | quiet test | raise `--idle` |
| Exit 75 | waited more than 30 minutes | resubmit later |
| fetch error for `--ref` or `--pr` | branch not pushed, or a typo | push, check the name |
| Fewer tests than expected | pattern too narrow (`.` or no `...`) | use `./path/...` |
