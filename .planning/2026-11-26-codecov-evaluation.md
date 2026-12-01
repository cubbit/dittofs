# Decision record: Codecov for a tests-first, rewrite-heavy workflow

**Issue:** cubbit/dittofs#5184 — *test: evaluate whether Codecov is useful for a
tests-first, rewrite-heavy workflow*

**Status:** recommendation, not yet trialled. The verdict is **reshape**, on one
condition the evidence makes unavoidable: the uploads must first reach a Codecov
repo that indexes them (§2). The reshape config is in §8; the trial that can
overturn or confirm it is in §9.

**Provenance:** measurements taken on 2026-11-26 against the CI run of
`develop@d219266ac` (`tests.yml` run 45796112142; its unit artifact supplies the
coverage profile, and every tree scan in this document runs at that same commit,
per the appendix — not at the current develop tip), the Codecov API, and
the merged v2 package layout of the #6654 cutover (measured at the storage-v2
tip `b6affb589`, now develop).

---

## 1. The question, and the answer in one paragraph

Codecov is wired into CI but silent: `codecov.yml` turns off the project and
patch statuses, the PR comment and the annotations, because they fired on every
PR and nobody read them. The unit cell still uploads its profile. The question is
whether any of it earns its place in a workflow where tests land before their
code, components are rewritten next to their predecessors, and PRs measure only
the packages they changed.

**Reshape, don't drop and don't replace yet.** Codecov keeps two jobs, neither
a gate:

1. **A per-component team metric.** A weekly scheduled run with coverage —
   unit, integration, the tagged suites, e2e (once the data-path skip allows
   it) and conformance via a `-cover` `dfs` — is the **one** data source
   behind the component cards, so
   the trend compares components with each other and cannot jump between full
   and partial runs. The v1-vs-v2 cutover comparison of §3(a) is **closed**: #6654 merged
   `feat/storage-v2` into develop and deleted the branch, so there is nothing
   to compare today — the card-pair reading (old paths against new) stays in
   the document as the pattern for the next rewrite, not as a live use.
2. **An informational patch status on every non-docs PR**: which changed lines
   no test executes. It gets its data from PR-side uploads of the changed
   packages **plus the tagged suites** — without the tagged suites a family
   whose coverage comes from `engine-conformance` would read as uncovered when
   its code lands, which is exactly the noise #3483 silenced.

Everything else the issue lists either does not survive the workflow (project
status as a gate, PR comments), is already answered better in-repo (packages
with no tests), or is not a Codecov feature at all (duplicate-test detection).
One finding decides the sequence: **the dashboard is not merely silent, it is
empty** — today's uploads are accepted and never indexed.

## 2. Finding 1: the upload succeeds, the coverage never arrives

This is the finding the issue did not anticipate, and it changes what "keep the
history" means.

The step logs `Upload queued for processing complete`, but the URL it prints is

```
https://app.codecov.io/github/marmos91/dittofs/commit/d219266ac9aa614d
```

not `cubbit/dittofs`. The Codecov API confirms the split:

| Query | Result on 2026-11-26 |
| --- | --- |
| `cubbit/dittofs` | `activated: false`, `active: false`, 0 commits, 0 flags, 0 pulls |
| `marmos91/dittofs` | active, 65 commits on `develop`, **one** flag (`unittests`), last commit **2026-11-04** |
| today's commit (`d219266ac`) on `marmos91/dittofs` | `No Commit matches the given query` |
| branches on `marmos91/dittofs` | includes `chore/move-to-cubbit-org`, last updated 2026-11-04 |

The repository moved to the `cubbit` organisation on 2026-11-04. Since then the
action still authenticates against the old repo slug, the upload is accepted
asynchronously, and no commit is indexed. The only data that exists is a
pre-migration snapshot frozen at **2026-11-04**, covering nine days of history
(2026-10-27 onwards): 1,127 files, 110,976 lines, **54.34%**, one flag, no
components. Every develop run since has uploaded a 4.6 MB profile (2.4 MB
compressed) into a void.

Consequences for the issue:

- "The history keeps growing" is false. There is no post-migration history to
  keep.
- Any trial must first make the data land (§8.2), then starts from zero; the stale
  snapshot is only useful as a sanity check on aggregation.
- The upload itself is healthy: 4.3 s for a 4.6 MB profile (2.4 MB compressed
  on the wire), `continue-on-error: true`, on a 20.9-minute unit cell — 0.3% of
  that cell.
- The `decision:` header in `codecov.yml` ("the coverage history is there") is
  false today and stays false under any verdict; the config change that fixes
  ingestion, or the drop, corrects it in the same PR.

**Ruling:** the recommendation cannot be "keep as-is", because as-is delivers
nothing. The choice is fix-and-reshape, drop, or replace with `dt`.

## 3. Finding 2: which decisions the data would inform

The issue names three. Measured against the repository:

**(a) Is v2's coverage as good as v1's before v1 is deleted? — closed by the
cutover itself.** #6654 merged `feat/storage-v2` into develop on 2026-11-30 and
deleted the branch; `pkg/block` and `pkg/controlplane` no longer exist, so the
comparison has nothing left to compare. The question the issue imagined stays
in the document as the pattern for the **next** rewrite (RFC 17 §9 moves the
adapters onto the VFS service on develop): while a rewrite runs, its old and
new paths name different cards even on one branch, and the cutover reads the
pair — old card against new, one input among several — beside the cards'
primary use, comparing components with each other.

**(b) Which packages have no tests? — measurable, but not by subtracting.** At the
profile's commit, **32 directories under `pkg/`, `internal/` and `cmd/` hold Go
files and no `_test.go`**: cmd wiring (17: 15 `cmd/dfsctl` directories
including the root command, plus `cmd/dfs` and `cmd/bench`; several `dfsctl`
directories do carry tests), the
adapters' wire-format and type helpers (`nlm`'s dispatch, `nlm/types`,
`nsm/types`, `nsm/xdr`, `portmap/sysreg`, `portmap/types`, `xdr/core`,
`v3/handlers/testing`), `internal/cli/prompt`, `internal/cli/timeutil`,
`internal/dfsbench/config`, `pkg/block/blockstoretest`, `pkg/block/remote`,
`pkg/controlplane/api/dto` and `pkg/metadata/store/internal/sharecache`. The
subtraction `go list` minus profile is the wrong tool: since Go 1.22 the profile
lists test-less packages at 0% (`nlm` shows up that way), so the difference only
ever finds packages with no coverable statements. `test/new-package-tests.sh`
guards only directories **new against the base**, so these predate the guard and
nothing catches them. A one-line `git ls-tree` scan answers the question
(appendix), so Codecov still adds nothing here — but the guard's gap is recorded
in §12.

**(c) Did a deletion take its tests with it? — partially covered.**
`test/new-package-tests.sh` catches a new package with no test and
`test/required-tests.sh` catches the deletion of a named gate test, but neither
catches "this rewrite removed a test file along with the code it guarded". A
per-component line that steps down is a hint, not a proof, and it only exists if
the component is mapped and the data lands. Keep this as a secondary use, not a
reason on its own.

## 4. Finding 3: unit coverage undercounts exactly what the adapters need

From the same run's profile (unit cell, `-race`, without `-short`: this is the
**merge** run with the full package set; the PR tier adds `-short`):

| Measurement group (package prefix) | Unit coverage | Statements |
| --- | --- | --- |
| `pkg/block` (v1, being replaced) | 79.68% | 5,921 / 7,431 |
| `pkg/metadata` (v1) | 51.49% | 8,361 / 16,237 |
| `pkg/controlplane` | 53.29% | 3,794 / 7,120 |
| `internal/adapter/nfs` | 64.05% | 9,815 / 15,325 |
| `internal/adapter/smb` | 69.65% | 10,169 / 14,601 |
| `pkg/adapter` | 54.87% | 1,385 / 2,524 |
| `cmd` | 36.73% | 2,286 / 6,223 |
| **whole unit profile** | **59.71%** | **52,172 / 87,374** |

The adapter averages hide the shape that matters. In unit, `nlm` is **0%**
(that package is `dispatch.go` alone, with no test file), and the top-level
`nfs/v3` dispatch is **1.3%** (2/151) — but its handler package is 51.1%. Beside
it: `nlm/handlers` 54.3%, `mount/handlers` 33.9%, `v41/handlers` 13.7%, against
SMB handlers at 71.3% and NFSv4 state at 88.1%. The **handler** packages are the
protocol paths a kernel client drives, and unit leaves the weaker ones half
covered or worse; the e2e suite, which exercises them, uploads nothing. A
unit-only number therefore says little about the code a rewrite of the adapters
risks, which is the issue's own point, now measured. (These groups are the
package prefixes measured at `d219266ac`, before the #6654 cutover; `pkg/block`
and `pkg/controlplane` no longer exist on develop — the *shape* of the argument
carries to today, not the exact rows. §8's components split
`pkg/adapter/nfs|smb` to follow the same boundary, so the two lists are not
one-to-one.)

## 5. Finding 4: Test Analytics is redundant here

Codecov Test Analytics ingests JUnit XML and reports per-test duration, failure
rate, failed tests with stack traces, and flaky-test detection. `dt` already
provides all of it from its own results: `dt report` (text/md/json) gives the
run's tests and grades, `dt history` gives pass/fail/skip/flaky counts with p50
and p90 durations per suite and per test, and `quarantine.yaml` + `dt doctor`
make a flake an owned, expiring entry rather than a statistic. The upload itself
is nearly free — `dt report` already writes a JUnit XML per cell, and the same
`CODECOV_TOKEN` carries it — so the cost is not plumbing but a second place where
"flaky" means something different from RFC 29 §4.7, with no question a developer
asks that `dt history` and the quarantine do not already answer. **Verdict: not
adopted.**

## 6. Finding 5: duplicate tests are not detectable from what we upload

Go's `-coverprofile` is aggregate: every test's hits are unioned into one
profile per run, with no test-level attribution. Codecov receives that union, so
no Codecov feature can say which test covered which line, and "Test B adds
nothing" cannot be computed there. A `dt`-side experiment could: run a suite, run
it again with one test skipped, diff the profiles — but that is O(tests) suite
runs, far outside a tier budget, and it detects *coverage* redundancy, not
*assertion* redundancy. **Verdict: not a Codecov question; not in this issue's
scope.** Recorded as deferred work in §12.

## 7. Cost

| Item | Measured / estimated | Gate |
| --- | --- | --- |
| Unit upload (the retired per-push step) | 4.3 s, 2.4 MB sent (4.6 MB profile), on a 20.9 min cell — kept as history; the per-push upload is replaced | retired |
| PR-side upload (`flags: pull`) | the ~4.6 MB changed-packages profile plus the tagged suites' profiles, per PR | keep |
| Tagged suites on PRs | `engine-conformance` runs on every non-docs PR, `-race`, so its instrumented recompile is PR-path cost | measure in the trial |
| Weekly job total | the named suite list at nightly-tier budgets — journal-model 110 min, journal-soak, perf-night 3 h are excluded by the list; today that leaves unit+integration+conformance, and e2e joins only when the data-path skip comes off (`tests.yml` plan-select drops the e2e cells until the adapters run on vfs.Service; `e2e/second-user` already runs) — the e2e rows below go live then | budget question, §11's third bullet |
| Plan limits | public repo, free Codecov tier; no seat or private-repo cost | passes |
| Integration `-coverprofile` | integration cell 3.4 min baseline; profiling re-instruments and recompiles the packages under test (separate build-cache keys); the profile is weekly-job-only (§8.2), so PRs pay nothing — measure the weekly run | weekly budget |
| `-coverpkg` | the measured figures — profile ~6× per binary (611 KB → 4 MB, three packages), `internal/vfs -short -race` 87.6 s → 104.4 s, extrapolated 150–250 MB — are the **whole-tree** scope, which runs only in the weekly job; the changed-packages scope the PR unit cell uses is **unmeasured** | whole-tree: weekly budget; changed-packages: measure in the trial |
| e2e `go build -cover` | binary 78.3 MB vs 76.3 MB; the build is **in addition to** the plain `dfs`+`dfsctl` one, not instead of it; measured like for like on this host: warm **+0.06 s** (0.34 vs 0.28), cold **+2.9 s** (70.5 vs 67.6), separate GOCACHEs. CI runs `setup-go` with `cache: false`, so the **cold** figure is the CI number | weekly budget: ~3 s per covered build |
| e2e runtime instrumentation | e2e cell **13.1 min**; rule-of-thumb coverage overhead is 5–15% CPU (no benchmark source), and e2e is dominated by mount/setup/IO, so **≈0.7–2.0 min estimated** | borderline: measure in the trial; if unaffordable, drop the e2e portion of the weekly run |
| `GOCOVERDIR` collection | mechanism verified: built `dfs -cover`, ran a command, `go tool covdata percent` read the data; 581 KB meta per run | passes |

The e2e number is an estimate by design: the issue's cost question is answered
for unit alone; integration and e2e are estimates the trial measures on the same
runner tier before any of it is made permanent.

## 8. The reshape, concretely

Two changes: make the data land, and make the data mean something per component.

### 8.1 `codecov.yml` (proposed)

```yaml
# decision: a per-component trend dashboard, not a gate. Tests land before the
# code they guard and components are replaced whole, so a percentage judged
# against a commit is frequently a known failure becoming a test, not a
# regression. Enforce a component floor only once a stabilised release needs
# one, and only on a component whose known failures are gone.
coverage:
  precision: 2
  round: down
  range: "50...80"

  status:
    project: off                # a repo-wide % hides per-component moves, and a
                                # test landing before its code reads as a drop
    patch:
      default:
        informational: true     # changed lines no test executes, per PR;
                                # shown, never blocking

flags:
  full:                         # the weekly scheduled run of the whole suite
    carryforward: true          # set — the cards' one data source, so
                                # per-push partial runs cannot make the trend
                                # jump between full and partial
  pull:                         # a PR's changed packages + tagged suites, for
    carryforward: true          # patch coverage alone

component_management:
  individual_components:
    # one branch, one set of cards: develop since the #6654 cutover. While a
    # rewrite runs, the paths it replaces also name a card, so the cutover
    # reads old against new — the pattern §3(a) records.
    - component_id: engine
      name: engine + journal
      flag_regexes: ['^full$']
      paths: [pkg/engine/**, pkg/journal/**]
    - component_id: remote
      name: remote tier + syncer
      flag_regexes: ['^full$']
      paths: [pkg/remote/**, pkg/syncer/**]
    - component_id: carver
      name: carver
      flag_regexes: ['^full$']
      paths: [pkg/carver/**]
    - component_id: transform
      name: transform + workqueue
      flag_regexes: ['^full$']
      paths: [pkg/transform/**, pkg/workqueue/**]
    - component_id: vfs
      name: vfs
      flag_regexes: ['^full$']
      paths: [pkg/vfs/**, internal/vfs/**]
    - component_id: openstate
      name: open state
      flag_regexes: ['^full$']
      paths: [pkg/openstate/**]
    - component_id: metadata
      name: metadata
      flag_regexes: ['^full$']
      paths: [pkg/metadata/**]
    - component_id: controlplane
      name: control plane
      flag_regexes: ['^full$']
      paths: [pkg/node/**, pkg/settings/**, internal/node/**]
    - component_id: bootstrap
      name: bootstrap + keys
      flag_regexes: ['^full$']
      paths: [pkg/bootstrap/**, pkg/secrets/**, pkg/keyprovider/**]
    - component_id: identity
      name: identity
      flag_regexes: ['^full$']
      paths: [pkg/identity/**, internal/identity/**]
    - component_id: adapter-core
      name: adapter core
      flag_regexes: ['^full$']
      paths: [internal/adapter/core/**]
    - component_id: adapters-nfs
      name: adapters/nfs
      flag_regexes: ['^full$']
      paths: [internal/adapter/nfs/**, pkg/adapter/nfs/**]
    - component_id: adapters-smb
      name: adapters/smb
      flag_regexes: ['^full$']
      paths: [internal/adapter/smb/**, pkg/adapter/smb/**]
    # deliberate overlap with the two protocol cards: this card carries the
    # adapter tree neither of them names (pkg/adapter's root, settings, gss,
    # adaptertest, internal/sidecar)
    - component_id: adapters-plumbing
      name: adapters + plumbing
      flag_regexes: ['^full$']
      paths: [internal/adapter/**, pkg/adapter/**, internal/sidecar/**]

comment: false                  # PR uploads exist for the patch status; a
                                # comment thread is the surface this keeps off

github_checks:
  annotations: false

ignore:
  - "cmd/**"                    # CLI wiring; the commands' tests are the gates
  - "test/**"
  - "docs/**"
  - "bench/**"
  - "scripts/**"
  - "k8s/**"
  - "**/*.pb.go"
  - "**/zz_generated*"
```

Deliberate omissions:

- **No per-component status now.** A component's floor applies only once it is
  *done* — known failures gone — which is not a Codecov concept. The card is
  informational until then; a done component gets an enforced rule in a follow-up
  change, recorded in the issue, not silently in this file.
- **A deleted package's card empties, it does not drop to zero.** The #6654
  cutover removed `pkg/block` while this document was under review: once no
  files match, a component shows empty or no-data rather than 0%, and
  `carryforward` can keep stale figures alive. A deletion is read from the card
  emptying plus the commit that removed the package; the trial verifies the
  rendering before relying on it.
- **Every card reads the same `full` flag.** One branch, one weekly run: no card
  ever merges a partial or one-sided flag set.

### 8.2 CI changes

1. **Fix ingestion (prerequisite).** Activate `cubbit/dittofs` on Codecov and
   update `CODECOV_TOKEN`; confirm the upload log prints the `cubbit` slug and
   the commit appears in the API — the new upload pins it: `slug:
   cubbit/dittofs` on the action, the action itself pinned by SHA,
   `disable_search: true` (the repo runs `codecov/codecov-action@v7` today;
   the pin lands with this config), so a future slug regression cannot quietly drift
   back to `marmos91/dittofs` as §2's failure did for 22 days behind
   `continue-on-error: true`. One branch, one copy of everything: the
   `feat/storage-v2` port this document once required is gone — #6654 merged
   it into develop and deleted the branch.

2. **The weekly full-coverage run is the cards' one upload, and dt must be
   able to tell it apart from the runs it already makes.** A scheduled-workflow
   cron is not identity enough: the nightly tier runs **every night** on its
   own, and any tier-scoped setting lands there too. So the weekly job carries
   a **run-level switch** — `dt run --coverage-of-everything`, say, or a tier
   of its own — and everything below keys on that switch, never on a tier.
   With the switch on, dt adds the coverage flags itself (it already owns the
   unit `-coverprofile`); with it off, every suite's command stays exactly what
   it is today. The cron fires on the default branch — a scheduled workflow
   runs `develop` — and the switched-on run names its **suite list** (unit,
   integration, e2e when the data-path skip allows it, journal-conformance,
   engine-conformance, adapter-conformance) rather than taking the nightly
   tier wholesale, so journal-model (110 min), journal-soak and perf-night
   (3 h) are not bought for cards they cannot feed. The merged upload also unifies `-covermode`: unit and the
   tagged suites run `-race` (atomic) while e2e's `-cover` build writes set —
   either the non-race cells take `-covermode=atomic` or the profiles merge per
   mode, because a mixed-mode file the tool half-ignores is the silent-partial
   class §2 diagnosed.
   - unit and integration write `-coverprofile={out}/coverage.txt` with dt
     adding the flag, because an `args` item goes to `go test` verbatim with
     no placeholder substitution and integration's `cmd` carries no `{args}`.
     Only the switched-on run writes the integration profile — PRs, nightly
     and merge runs allocate none at all. The upload reads
     `test/harness/results/*/integration/coverage.txt`, unit's pattern.
   - `-coverpkg` scopes to what reads it; the reviewer-measured whole-tree
     figures (profile ~6× per binary, `internal/vfs -short -race` 87.6 →
     104.4 s, extrapolated 150–250 MB — §7 carries them as whole-tree
     numbers) price what a careless scope costs. So:
     - **weekly job (the cards' feed):** `-coverpkg=./pkg/...,./internal/...`
       on all of its profiles — this is where the cross-package credit
       belongs; without it `pkg/engine` exercised by
       `engine-conformance`'s tests reads uncovered, the #3483 noise.
     - **PR unit cell:** `-coverpkg` = the **changed packages** — guarded to
       the runs where that list is really narrow: tests.yml passes
       `--changed` only on `pull_request` (the merge queue's `pr`-tier run
       of the same cell gets none), and `changedPackages` falls back to the
       **full** pattern set when go.mod, go.sum or go.work changes or a
       changed file sits under no Go package — a plan, a workflow,
       `suites.yaml` itself. The flag applies only when `--changed` ran and
       did not fall back; any other cell skips it and those lines read
       uncovered until the weekly run. It still credits a changed line
       reached through another changed package's tests. What the narrowing
       loses — a changed line covered only by an *unchanged* package's
       tests, since `changedPackages` runs no reverse dependents — is what
       the weekly whole-tree run restores. And it needs dt work:
       `{packages}` expands one argument per item (spaces) and `-coverpkg`
       takes commas, so dt gains a comma-joined form (§10).
     - **PR tagged suites:** the packages they exercise, e.g.
       `-coverpkg=./pkg/engine/...,./pkg/journal/...` for
       `engine-conformance`.
   The retry guard travels with the uploads: a retried cell rewrites its profile
   with the retried tests' hits alone, and the weekly run retries
   (`RETRY: 1` on schedule) over cells with hours-long timeouts — so the weekly
   upload keeps the `hashFiles('go-test-*-retry-*.json') == ''` check per cell,
   a retried cell contributes no profile that week, and the partial week is
   recorded rather than merged and pinned by `carryforward`.
   Per-push unit uploads stop feeding the cards: a changed-packages report
   between two full ones is exactly the jump the single data source exists to
   prevent. The saving is the per-push upload alone; the weekly job is new
   scheduled cost, budgeted for what it buys.
3. **e2e coverage runs in that weekly job, off the merge path.** The plumbing
   goes through `dt`, not the workflow:
   - `buildBin` skips the build whenever `{bin}/dfs` already exists ("an
     earlier cell of this run built them"), so the `-cover` build is **keyed by
     name**: the base e2e cell's binaries live in `{bin}/cover/` — `dfs` built
     with `-cover` and `dfsctl` beside it, because `Prebuilt` looks up
     `$DITTOFS_E2E_BIN/<name>`, so the cell's `DITTOFS_E2E_BIN` must point
     there, not at `{bin}`. A directory key means cell order cannot decide
     which build every later cell runs.
   - The suite's env cannot carry `GOCOVERDIR`: `Registry.Units` merges each
     option over the suite (`merge(base, o)`), so `e2e/kerberos` and
     `e2e/stress` inherit `Env.ByTier` too, and tiers are cumulative
     (`plan.RunsIn`) — a merge or nightly run would instrument the kerberos and
     stress cells for data no gate uploads. Instead the cover build, the
     `GOCOVERDIR` variable and the covdata step are **keyed to the base e2e
     cell alone** (the unit without an option); dt passes nothing
     coverage-related to the options. `GOCOVERDIR` points at a directory dt creates
     under `{out}` — the suite runs as root through the `sudo -n env …`
     wrapper, so a workflow-level variable never reaches the server, and a
     missing directory means the runtime writes nothing.
   - `go tool covdata textfmt` runs **as `dt` work after the base cell's
     `go test` commands** — the registry rejects a go-json suite command that
     does not begin with `go test` — writing `{out}/coverage.txt` into the
     weekly run's merged upload.
   - The teardown's shape decides whether counters ever flush. e2e servers
     start through the harness's `fixture.Start` and stop through
     `Server.Stop`: SIGTERM, then a grace (the fixture's `stopGrace`, 10 s
     default, unless the fixture raises it), then SIGKILL to the process
     group — the old `ForceKill`/`StopGracefully` helpers no longer exist.
     The retired `shutdown_timeout` key must not appear either; `dfs start`
     refuses it (`pkg/bootstrap/renamed_keys.go`). The wait that matters now
     is the adapters' drain, `drain_timeout`, default **90 s**
     (`pkg/adapter/settings`). A server that outdrains the grace loses its
     counters — a `-cover` binary flushes them only on a clean exit — and the
     config has no room to shrink the wait instead: `dfs start` refuses a
     `drain_timeout` below the break deadline plus the request deadline
     (65 s with the defaults — `pkg/adapter/settings`), so shortening it
     under the fixture's 10 s grace is not a valid config. Whenever
     `GOCOVERDIR` is set, the fixture's grace is raised past drainage —
     per instance, through the `grace` the fixture already takes.
     The check is on **`covcounters.*`** — a `-cover` binary writes
     `covmeta.*` at startup, so a directory whose every server was killed
     still looks populated — at least one per server start, read before the
     trial judges anything else.
   Off the merge path, the weekly job's cost ceiling is its own runner budget;
   the trial still measures e2e with and without `-cover`, because a runaway
   cost makes even a weekly job unaffordable.
4. **PR-side uploads feed the patch status only.** On `pull_request`, upload
   the changed-packages profiles the unit cell already writes **plus the
   tagged suites that ran on that PR** — `engine-conformance` has no paths
   filter and runs on every non-docs PR, so its instrumented `-race` recompile
   lands on the PR path and needs a §7 row of its own — without it, code whose
   coverage comes from a tagged suite reads as uncovered when it lands, the
   noise #3483 silenced. `flags: pull`. Two gates on the step: GitHub
   withholds `secrets.CODECOV_TOKEN` from forks, so the step checks
   `github.event.pull_request.head.repo.fork == false` (a tokenless fork
   upload is not accepted; the patch check just shows "no report"), and a
   docs-only PR — `dt plan` names no cells — skips the step outright rather
   than letting an empty file list vanish. Patch coverage reads only the
   changed lines, so a changed-packages report is sufficient data there;
   `carryforward` keeps the rest from reading as a drop. Nothing else comes to
   the PR: no comment (`comment: false`), no project status, one informational
   check.
   The push-side unit upload step is **replaced by the weekly run**, which
   retires the tier/ref-gate argument for the card feed entirely.
5. **Hardening, before the `ci:` PR lands:** a check that no package matching
   `./pkg/...` or `./internal/...` falls outside every card; the
   `go-test-*-retry-*.json` retry-glob is dt's naming and follows it if it
   changes; and the scheduled Codecov-API check — fail when the weekly commit
   is absent, and when the uploaded report carries fewer cells than the run —
   owned by §12's deferral row, not here: `continue-on-error` hid §2's failure
   for 22 days, and `carryforward` would now freeze a silent partial week
   instead of emptying the cards.

## 9. Trial (what makes this a recommendation rather than a guess)

Run for **two weeks after ingestion is fixed**: a weekly cron gives one
full-coverage run per week, so two runs is the smallest window that shows a
trend, plus every PR that merges in that fortnight.

- Data lands for `cubbit/dittofs`: the weekly run appears in the API and the
  component cards populate — one stable trend line, not a per-push zig-zag.
- Use the component dashboard at least once for a real decision — a
  component against its peers, or, while a rewrite runs, its old paths'
  card against the new ones. Record whether the view changed the decision.
- Tally the PR **patch** statuses, which now do fire (informational, from
  `flags: pull`): actionable (an uncovered changed line its author then covered,
  or that blocked review) versus noise (a known failure becoming a test
  whose profile the upload missed, a family the tagged suites should have
  carried). Comments and annotations still cannot fire.
- Measure the e2e portion of the weekly run with and without `-cover`, and
  count **`covcounters.*`** after a normal e2e teardown — at least one per
  server start, since `covmeta.*` is written even when every server was
  killed (§8.2, item 3).
- Two sanity checks before any number is trusted: the card totals will not
  reproduce the 59.71%/54.34% figures, because the `ignore` list drops
  `cmd/**` and `test/**`; and the metadata card's `pkg/metadata/**` must match
  the whole merged tree the #6654 cutover left — the old v1/v2 are no longer
  separate subtrees.

**Pass:** the weekly run lands; the component view is used
in at least one real decision; the patch statuses produce at least one
actionable signal and no more than two judged noise. **Fail any of those →
drop**, with the `dt` floors in §10 as the alternative if a coverage number is
still wanted. The weekly job's own cost is a budget question, not a
pass/fail: it replaces per-push uploads, so the CI-time gate applies to the
job's runner budget (§11's third bullet names the cut).

The PR-side upload is partial on purpose — patch coverage reads only the
changed lines, and `carryforward` fills the rest — but it feeds the patch
status alone. The `comment: false` in §8.1 keeps the heavier PR surface off:
one informational check, no comment thread, no annotations.

## 10. The alternatives, compared

| | Drop | Reshape (chosen) | Replace with `dt` |
| --- | --- | --- | --- |
| Work | delete step + `codecov.yml`, document the `dt` recipe | fix token/slug, the config, a weekly full-coverage workflow, PR-side uploads, the dt e2e plumbing | per-package floors in `test/suites.yaml`, a `dt` coverage check over its own profile, trend in `dt history`; profile-diff for duplicates |
| Cost | ~zero | ~1 day config + 1–2 days e2e collection **in `dt`** (the name-keyed `-cover` build, the base-cell-only `GOCOVERDIR`, the fixture grace raised past drainage, the post-cell `covdata textfmt` step, a **comma-joined `{packages}`** list for `-coverpkg`, and a **run-level coverage switch** telling the weekly job apart from the nightly tier) — estimates | new Go in the harness (Go 1.26): floors that must not fire while a component is half-built, and a trend view that does not exist in `dt history` today; an estimate of 1–2 weeks |
| Keeps | nothing | per-component trend, third party, no repo code | everything in-repo, one tool, one registry (RFC 29's shape) |
| Loses | nothing the trial can show it bought | a dependency and a second place coverage is defined | the cheapest route to the next rewrite's old-vs-new card comparison; duplicates still need the O(tests) scan |
| When it wins | the trial fails | a future rewrite (the adapters onto the VFS service) makes the card-pair comparison live again | the team wants coverage defined beside the suites and is willing to build it |

`dt` is the right long-term home if coverage becomes a *gate*: RFC 29 already
owns suites, tiers and results, and a floor declared next to a suite is easier to
review than YAML in a third-party dashboard. It is the wrong first move here
because building a trend view and a failure-aware floor is weeks of harness work
for a question a config change can answer this month — and the trial is what
tells us whether the question is still being asked.

## 11. What would overturn this verdict

- **Ingestion cannot be fixed** (token/org constraints): drop, because a
  dashboard that receives nothing is not a dashboard.
- **The view is not used, or the patch statuses are noise**: no real
  decision consults the component view in a week, or the patch statuses produce
  no actionable signal, or more than two noise ones. Either way Codecov has
  become again what #3483 silenced; drop and revisit `dt`.
- **The weekly run does not fit its budget**: keep the reshape for the
  components the cheaper profiles cover, and drop the e2e portion, noting that
  adapter numbers stay a lower bound; if even that is unaffordable, the trial's
  fail rule applies.
- **A release needs an enforced floor**: move the floor to `dt` (§10), leaving
  Codecov as trend only — the "replace" option becomes the gate and Codecov the
  history.

## 12. Deferred

| Deferred | Why | Owner | Trigger |
| --- | --- | --- | --- |
| Per-package coverage floors in `test/suites.yaml`, checked by `dt` | the reshape keeps Codecov as a trend; a floor is a gate, and a gate during a rewrite fires on known failures | unowned | the trial fails, or a release needs an enforced floor |
| Duplicate-test detection via a `dt` profile-diff scan | O(tests) suite runs; detects coverage redundancy, not assertion redundancy; Codecov cannot do it | unowned | someone asks "which tests are redundant" with a budget for the runs |
| Per-component enforced status once a component is done | a Codecov component has no "done" state; flipping it early recreates the noise the issue is about | unowned | the component's known failures are gone and the trial passed |
| PR comments and annotations | one informational patch check is the whole PR surface; a comment or annotation is the noise #3483 silenced | unowned | reviewers ask for a per-PR summary the check cannot give |
| A scheduled check that the weekly commit appears in the Codecov API | §2's failure was invisible for 22 days behind continue-on-error, and carryforward now masks a broken upload by freezing the cards | unowned | the first weekly uploads, or before the ci PR merges |
| A `new-package-tests.sh` guard for pre-existing packages | the script checks only directories new against the base; 32 untested directories predate it (§3b) | unowned | a rewrite touches one of the 32, or a cleanup pass adds their tests |

Test Analytics is declined, not deferred: §5 records why it adds nothing over
`dt history` and quarantine.

## Appendix: reproducing the measurements

```bash
# Unit profile from the merge run cited in §4 (artifact dt-run-unit-1).
gh run download 45796112142 -R cubbit/dittofs -n dt-run-unit-1
# -> <timestamp>-<sha>/unit/coverage.txt
```

Per-package aggregation, with the prefix rollup and percentages that build the
§4 table (run the tree scan at the profile's own commit, `d219266ac`, not at the
current tip — the provenance line above names both):

```python
import collections, glob, os, re, sys
profile = (sys.argv[1:] or glob.glob("*-*/unit/coverage.txt"))[0]
LINE = re.compile(r"^(.*):(\d+\.\d+),(\d+\.\d+) (\d+) (\d+)$")
cov = collections.defaultdict(lambda: [0, 0])   # statements, hit
for line in open(profile):
    m = LINE.match(line.rstrip("\n"))
    if not m:
        continue
    path = m.group(1).removeprefix("github.com/cubbit/dittofs/")
    stmts, count = m.group(4), m.group(5)
    cov[os.path.dirname(path)][0] += int(stmts)
    if int(count) > 0:
        cov[os.path.dirname(path)][1] += int(stmts)

GROUPS = ["pkg/block", "pkg/metadata", "pkg/controlplane",
          "pkg/adapter", "internal/adapter/nfs", "internal/adapter/smb",
          "cmd"]
for g in GROUPS:
    total = hit = 0
    for d, (stmts, got) in cov.items():
        if d.startswith(g):
            total, hit = total + stmts, hit + got
    if total == 0:                       # the group does not exist on this commit
        continue
    print(f"{100*hit/total:6.2f}%  {hit:6}/{total:<6} {g}")
total = sum(v[0] for v in cov.values()); hit = sum(v[1] for v in cov.values())
print(f"TOTAL {100*hit/total:.2f}% ({hit}/{total}) over {len(cov)} packages")
```

The §3(b) count (directories with Go files and no `_test.go`, excluding
`k8s/`, `scripts/` and `bench/`; run at the same commit):

```bash
git ls-tree -r --name-only d219266ac | grep '\.go$' | grep -v '_test\.go$' \
  | sed 's![^/]*\.go$!!' | sort -u > /tmp/dirs
git ls-tree -r --name-only d219266ac | grep '_test\.go$' \
  | sed 's![^/]*_test\.go$!!' | sort -u > /tmp/testdirs
comm -23 /tmp/dirs /tmp/testdirs | grep '^\(pkg\|internal\|cmd\)/'
```


The dashboard state in §2:

```bash
curl -s https://api.codecov.io/api/v2/github/cubbit/repos/dittofs/
curl -s 'https://api.codecov.io/api/v2/github/marmos91/repos/dittofs/commits?branch=develop&page_size=100'
curl -s https://api.codecov.io/api/v2/github/marmos91/repos/dittofs/flags
```

The e2e cost in §7:

```bash
go build -cover -o /tmp/dfs-cover ./cmd/dfs
mkdir -p /tmp/cov && GOCOVERDIR=/tmp/cov /tmp/dfs-cover version
go tool covdata percent -i=/tmp/cov | head
```

The unit upload's own cost is in the unit job log: the Codecov step reports the
profile size and the time between its start and its `end-action` line.

