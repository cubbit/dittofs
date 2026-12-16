# Module audit: the practices checklist

The `practices` lens of the `module-audit` skill ([`SKILL.md`](SKILL.md), beside this file)
applies every row below to the module, hit by hit. Each row is one check a reader can make on
the code, and points at the place in the repository where its rule lives. The rule's text stays
there: read it before flagging, since its exemptions are part of it.

The rows come from the team's December 2026 survey "Building trust in AI coding agents" (33
actions rated on impact and difficulty), keeping only the actions that are checks on code, and
from the rules the repository already writes down. The survey's process actions (the weekly
quality report and its metrics, auto-approving pull requests, the PR template's evidence fields,
fuzzing campaigns, burn-down pull requests, mutation testing on each PR, the feature map, a
verification skill) are not checks on a module and are left to their own pull requests.

How the lens reports a row:

- A search in the last column lists suspects, never verdicts: read each hit against the rule.
- A finding names its row (`practices C3`) and the rule's place, quoted from the base branch.
- A row whose rule is in the repository (`CLAUDE.md`, `REVIEW.md`, `docs/internals/`) is a
  contradiction when broken. A row marked **survey only** has no rule in the repository yet:
  its findings are suggestions, severity `low`, never contradictions.
- "Enforced by" names the check that already catches the row, if any. A row a check enforces
  across the module is not reported; one it enforces elsewhere only (as the sleep check under
  `pkg/journal`) is.
- `CLAUDE.md` brings existing code in line with "Writing tests" and "Numbers in code" when
  someone touches it, "not in a sweep". So a finding under those rules that is only about
  conformance (a correct number left unnamed, a banned kind of double that still tests real
  behaviour) is severity `low` and never a contradiction. Those findings form one epic of their
  own, and the report asks in its questions whether the team wants that sweep or leaves it to
  whoever touches the code. A finding with an impact of its own (a test that cannot fail guards
  nothing, a sleep that flakes, a bound that is wrong) is rated on that impact.

## Comments and markers

| Id | Flag | Rule | Enforced by / how to find |
| --- | --- | --- | --- |
| C1 | A comment naming an issue or PR number, a CI runner or OS, or a plan, epic, subtask, requirement or decision id (`#1234`, `E3`, `T4.2`, `R13`, `S2`, `D1`); `ponytail:` markers are the one exception | [`CLAUDE.md`](../../../CLAUDE.md), "Code comments" (survey #5) | no check; `rg -n -e '//.*#[0-9]{3,}' -e '//.*\b[ERSTD][0-9]+(\.[0-9]+)?[a-z]?\b' -g '*.go'` (`S3` the service hits too) |
| C2 | A `//nolint` with no reason after it (`//nolint:errcheck // why`) | **survey only** (#2): `.golangci.yml` enables no `nolintlint` | no check; `rg -n '//nolint' -g '*.go'` |
| C3 | A `t.Skip`, `t.Skipf` or `t.SkipNow` with no reason, or a skip for a missing backend that does not name the variable to set | `CLAUDE.md`, "Writing tests", the Integration paragraph, for a missing backend; any other skip: **survey only** (#8) | no check; `rg -n '\.Skip' -g '*_test.go'` |
| C4 | A check deliberately skipped, narrower than its name, or failing open, with no `decision:` marker at the site; a marker with no stated ceiling | `CLAUDE.md`, "`decision:` markers" | reading; `rg -n 'decision:'` lists the ones present |
| C5 | A knowingly simple implementation with no `ponytail:` marker, a marker with no ceiling or upgrade path, one written `shortcut:`, or one left after its shortcut was replaced | `CLAUDE.md`, "`ponytail:` markers" | reading; `rg -n -e 'ponytail:' -e 'shortcut:'` |

## Numbers

| Id | Flag | Rule | Enforced by / how to find |
| --- | --- | --- | --- |
| N1 | A bare number in size, offset, limit or mask arithmetic, in wire, codec and on-disk code above all, outside the rule's exemptions (0, 1, -1, unit multipliers, test inputs the test names) | `CLAUDE.md`, "Numbers in code" (survey #32) | no check; reading, since a linter is noisy on wire widths |
| N2 | A whole message's bound summed by hand from its fields instead of the generated codec's `MaxWire`; a field width declared outside the protocol's wire package | `CLAUDE.md`, "Numbers in code" | reading |
| N3 | A struct tag's `max=` with no test comparing it to its named constant | `CLAUDE.md`, "Numbers in code" | `rg -n 'max=[0-9]' -g '*.go'` |

## Architecture

| Id | Flag | Rule | Enforced by / how to find |
| --- | --- | --- | --- |
| A1 | A protocol handler doing permission checks, file operations or directory traversal | `CLAUDE.md`, "Architecture invariants", rule 1 | reading the handlers |
| A2 | An adapter reaching the engine, the journal or the store other than through `vfs.Service` | `CLAUDE.md`, "Architecture invariants", rules 2 and 4 | `rg -n -e 'dittofs/pkg/engine' -e 'dittofs/pkg/journal' -e 'dittofs/pkg/metadata' -g '*.go'` |
| A3 | A handler that parses or interprets a file handle | `CLAUDE.md`, "Architecture invariants", rule 3 | reading |
| A4 | A store error reaching an adapter other than as a `pkg/vfs/vfserr` sentinel; an expected error logged above `Debug`, an unexpected one below `Error` | `CLAUDE.md`, "Architecture invariants", rule 6 | reading |
| A5 | A component changed outside the node's reconcile, or a management API path that changes a component instead of writing records | `CLAUDE.md`, "Architecture invariants", the node and the management API | reading |
| A6 | An engine or journal method reachable only from tests with no `decision:` marker; an interface added only to pin such a signature | `CLAUDE.md`, "Architecture invariants", rule 7 | reading, with `graphify query` for callers |
| A7 | An invariant above that the module could break and that no `arch_test.go` or `imports_test.go` over `internal/archtest` pins, as `pkg/engine/arch_test.go` does | **survey only** (#18) | `find <module> -name arch_test.go -o -name imports_test.go` |

## Tests

| Id | Flag | Rule | Enforced by / how to find |
| --- | --- | --- | --- |
| T1 | A double outside the three allowed kinds: a canned stub for one test, a recording or counting fake checking which calls were made, a double no conformance suite holds to the real one, a package-level `var` swapped to replace behaviour | `CLAUDE.md`, "Writing tests", "No mocks, no stubs"; RFC 29 §4.11 | reading |
| T2 | A test that cannot fail: a type-shape assertion, a constant compared with its own literal, a check the compiler makes, a copy of the implementation's table, a test that exercises only a fake | [`docs/internals/testing.md`](../../../docs/internals/testing.md), "Writing tests" | reading |
| T3 | A `time.Sleep` or bare `<-time.After` waiting for an event, outside a poll loop's pause, a `select`'s backstop or a line marked `// bounded wait is the assertion` | `CLAUDE.md`, "Synchronise on events, never on time"; [`testing-flaky.md`](../../../docs/internals/testing-flaky.md) S1 to S3 (survey #22) | `test/journal-test-sleeps`, in `lint-repo`, under `pkg/journal` only; elsewhere `test/harness/bin/dt flaky scan <module>` |
| T4 | A fixed port or path, or global state: no `127.0.0.1:0`, no `t.TempDir()`, `os.Setenv` instead of `t.Setenv`, no `t.Cleanup` | `CLAUDE.md`, "No fixed ports, paths or global state"; `testing-flaky.md` S8, S9 | `dt flaky scan <module>` |
| T5 | A retry, a raised timeout, a widened bound or a skip standing in for a flake's fix | `CLAUDE.md`, "Fix a flake, never retry it"; `testing-flaky.md` S4, S14 | reading, with `git log -p` on the bound |
| T6 | A failure message that does not say which value was wrong and what was expected | `CLAUDE.md`, "Assertions name what they check" | reading |
| T7 | A file behind a build tag missing from lint-go's `go vet -tags=` line in `test/suites.yaml`, or tagged only to keep it out of `go test ./...` where `testing.Short()` would do | `CLAUDE.md`, "Writing tests", "By kind" | `rg -n '^//go:build' -g '*_test.go'` against `test/suites.yaml` |
| T8 | A package with no test file | `testing.md`, "Writing tests" | `test/new-package-tests.sh`, for new packages only |
| T9 | A known-failure entry of the module's tests whose `message:` is not specific to one failure, or a quarantine entry close to its expiry | `testing.md`, "Known failures, expected skips and quarantine" | `dt doctor` fails only once expired; read `test/harness/quarantine.yaml` |
| T10 | Durability or ordering logic tested only over a memory backend, with no real filesystem and simulated crash beneath it | `CLAUDE.md`, "Writing tests", the Integration paragraph | reading |
| T11 | A benchmark whose timed region holds setup, or a hot-path benchmark with no `b.ReportAllocs()` | `CLAUDE.md`, "Writing tests", Benchmarks | `rg -n 'func Benchmark' -g '*_test.go'` |

## Fuzzing

| Id | Flag | Rule | Enforced by / how to find |
| --- | --- | --- | --- |
| F1 | A decoder of bytes read off the wire or the disk with no fuzz target | `CLAUDE.md`, "Writing tests", Fuzz | `rg -n 'func Fuzz' -g '*_test.go'` against the decoders |
| F2 | A fuzz target that only checks that encode and decode agree, with no invariant (no panic, reads inside the buffer, an independent decoder or a re-encode) | `CLAUDE.md`, "Writing tests", Fuzz | reading the target |
| F3 | A fuzz target that runs only its seeds: listed in no fuzz suite of `test/suites.yaml` (`fuzz`, `fuzz-engine`) | `test/suites.yaml`, the `fuzz` suite's comment (survey #6, #13) | `rg -n 'Fuzz<Name>' test/suites.yaml` per target |

## State machines

| Id | Flag | Rule | Enforced by / how to find |
| --- | --- | --- | --- |
| D1 | A protocol state machine (open and lock state, sessions and slots, leases and durable handles, or the like) whose states and transitions are spread over handlers, with neither a transition table in the code nor a diagram under `docs/internals/` | **survey only** (#30, #31, #33; the team preferred the code written as a state machine over a diagram kept by hand) | reading |

## Rules with no check

| Id | Flag | Rule | Enforced by / how to find |
| --- | --- | --- | --- |
| K1 | A row above broken several times in the module that a tool could check and nothing does: the epic that fixes them may propose the check (a linter setting, an analyzer or a `test/` script whose message says how to fix the cause), after looking for an existing tool | **survey only** (#16) | the counts of this lens's other rows |
