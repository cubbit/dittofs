# CLAUDE.md

Guidance for Claude Code working in this repository. Project details live in `README.md` and
`docs/` — read those for depth. This file captures what *won't* be found there: invariants,
conventions, and playbooks.

## Project

DittoFS is an experimental modular virtual filesystem in Go. NFSv3/v4.0/v4.1 + SMB2/3 servers
in userspace (no FUSE), with pluggable metadata stores. `develop` is the v2 line, and on it `dfs` serves
NFS through RFC 20's v2 adapter, while SMB has no file operations yet (rules 2 and 4 below); the
released v1 line lives at the release tags on `main` (v0.37.0 is the last v1 release). **Not production ready.**

Two binaries: `dfs` (server, `cmd/dfs/`) and `dfsctl` (REST client, `cmd/dfsctl/`). Both use Cobra.

## Where to look

- `README.md` — install, quick start, feature matrix
- `docs/internals/architecture.md` — full design, diagrams, directory map
- `docs/guide/configuration.md` — config file + env vars (`DITTOFS_*`)
- `docs/guide/cli.md` — full `dfs` / `dfsctl` reference (**generated** — see below)
- `docs/guide/nfs.md`, `docs/guide/smb.md` — user mounting guides (protocol internals in `docs/internals/`)
- `docs/guide/smb-acl-fidelity.md` — SMB Windows-ACL/SD interop matrix (Works/Partial/Unsupported)
- `docs/internals/implementing-stores.md` — the metadata store contract; where the block tier stands
- `docs/internals/debugging.md` — SMB/NFS pcap-diff interop playbook
- `docs/guide/faq.md` — known limitations (ETXTBSY, POSIX gaps, single-node)
- `docs/internals/contributing.md` — dev workflow
- `.planning/` — implementation plans and epic breakdowns (RFC → plan → epics). New planning documents go here, never under `docs/`. These files hold active plans and an archive of finished ones: a plan or epic is the reference while its feature is being implemented, and once finished (its issues are all closed, or the change it records has merged if it spawned none; see `REVIEW.md` §1) the file is a **historic archive** and is not kept in sync with the code. Don't edit a finished `.planning/` file to match later code changes or later rulings; design authority lives in the RFCs and the code. The exception is a deferral ledger (below): its rows stay authority while their `deferred` issues are open, and a row moves only as that section describes. Plans written before 2026-11-30 name `feat/storage-v2`: it was merged into `develop` and deleted, so read it as `develop`

## Finding your way around the code

There is a graphify code graph at `graphify-out/`. It is one tool among several,
not a gate you must pass through — route by the *shape* of the question, because
the wrong tool costs either tokens or a round trip, and there is no prize for
using the graph on a question it cannot answer.

| The question | Use |
| --- | --- |
| Who calls `X`? What breaks if I change it? How do `A` and `B` connect? | `graphify query` / `path` / `explain` |
| Where is the identifier `X` — a symbol, error string, flag, `DITTOFS_*` key? | `rg` directly |
| Something spanning many files whose names you don't know yet | an `Explore` / `Agent` subagent |
| Exact line numbers, or verbatim source | `rg` / `Read` — the graph stores no text |

The graph indexes Go source, shell scripts, and `.md` files (the latter as
*document* nodes, so `README.md`, `CLAUDE.md`, `docs/**` and `.planning/**` are
reachable through it). What is **not** in it: `.pi/` and `.claude/`, excluded via
`.graphifyignore` because they are agent tooling rather than project content;
`.tokensave/` and `graphify-out/`, which are already in `.gitignore` (graphify
merges that file, so they need no `.graphifyignore` entry).

**The graph is AST-only.** `graphify update .` extracts symbols and edges; it
runs no model and infers no intent. So a question phrased the way you'd ask a
colleague — "why do cold reads return zeros after a restart" — is matched as the
bare keywords *cold*, *read*, *restart* and comes back as noise. Name a symbol,
a type, or a package, or don't use it. If a query returns junk, that is the
answer: switch to `rg`, don't re-word it three times.

Greps that stay cheap: scope to the package directory rather than the repo root,
`rg -l` first when you only need the file set, `-g '!*_test.go'` when tests are
drowning the signal, and `-B2 -A2` instead of reading the whole file afterwards.
`rg` skips dot-directories, so a repo-wide search misses the plans: name `.planning/`
explicitly or pass `--hidden`.

Rebuilding is opt-in per machine: run `graphify update .` after changing code.
`graphify hook install` can automate it with `post-commit`, `post-checkout`,
`post-merge` and `post-rewrite` hooks (0.9.92 and later; 0.9.70 writes only the
first two). They are untracked local state (see the graphify block in `.gitignore`),
so a fresh clone has none of them.

`.pi/` and `.claude/` are excluded in `.graphifyignore`; `.tokensave/` is already
in `.gitignore`, which graphify merges.

## Frequent commands

```bash
# Build
go build -o dfs    cmd/dfs/main.go
go build -o dfsctl cmd/dfsctl/main.go

# Unit/integration, as CI runs them (tags, known failures)
test/harness/bin/dt run unit
test/harness/bin/dt run integration
go test -race ./...          # a quick local pass

# E2E (Linux, a kernel NFS client and passwordless sudo; dt runs the Go tests as root)
test/harness/bin/dt services up localstack           # the S3 the store matrix needs
test/harness/bin/dt run e2e                          # every test
test/harness/bin/dt run e2e TestNFSv4BasicOperations
test/harness/bin/dt run e2e/system                   # the system scenarios, on the dedicated host

# Lint
go fmt ./...
go vet ./...

# Regenerate docs/guide/cli.md after changing any command/flag
go run ./cmd/gendocs

# Regenerate pkg/node/apiv1/openapi.json after changing an API route or wire type
go run ./cmd/genopenapi

# Run server with debug logging
DITTOFS_LOGGING_LEVEL=debug ./dfs start
```

Default NFS port is `12049` (not 2049). Server config lives at `~/.config/dittofs/config.yaml`
(`dfsctl` credentials at `~/.config/dfsctl/config.json`).

`docs/guide/cli.md` is generated from the Cobra command trees by `cmd/gendocs`. Never hand-edit it —
change the command definitions and rerun `go run ./cmd/gendocs`.

## Architecture invariants

The node (`internal/node`, built by `node.New`) is the one object each process builds. It
replaces v1's Runtime, whose jobs now have three owners:

- **The node** builds every component once from the bootstrap (`pkg/bootstrap`), starts and
  stops them in order, reconciles them with the records each second, and runs long work as
  operations on its runner. Reconcile's calls are unexported: nothing else changes a
  component.
- **The management API** (`internal/node/api`, wire types in `pkg/node/apiv1`) is the one door
  for every change. It writes records, with their audit record, in one transaction through the
  store's control-plane view, and never changes a component: it reads their progress and
  health and, for sign-in and a domain join, calls the identity server. One exception: a
  namespace's create makes its keys through the material provider before its record commits
  (the escrow refusal must leave no namespace), until the node's reconcile makes them. `dfsctl` is only its client.
- **The filesystem service** (`vfs.Service`, `pkg/vfs`, implemented in `internal/vfs`) is the
  one entrypoint for file operations. Adapters reach files and the engine only through it.

v1's share gates map onto v2 owners; each gate's adapter half waits on RFC 20's plan (RFC 21's
for NFS):

- `CheckShareAccess` (flavor, Kerberos level, netgroup allowlist): `admit.Check`
  (`internal/vfs/admit`), the share's security minimums and client rules, run by the service's
  admission on every call.
- `shareEntryStatus` (NFSv4's PUTFH and junction-LOOKUP gate): none at entry. The service admits
  the share each handle names on every call that takes one (`admitHandle`,
  `internal/vfs/admission.go`) and owns the pseudo-filesystem (`internal/vfs/pseudofs`).
- The per-operation flavor and share checks (`CheckExportAccess`, `refuseCurrentFHAccess`,
  SMB's `prepareDispatch`) and the `*metadata.AuthContext` each operation carried: the same
  admission on every call, over the caller a `vfs.Call` carries.
- `ApplyIdentityMapping` (squash): the identity server's `Resolve` (`internal/identity/resolve.go`),
  which maps and squashes the caller on the share after admission.
- `SquashMode.RootKeepsAdmin`: dropped. Admin on a share comes only from a share grant (RFC 18
  §6.5).

**Key rules you must preserve when editing:**

1. **Protocol handlers handle only protocol concerns.** XDR/SMB wire encoding, framing,
   dispatch, type conversion. Permission checks, file ops, and directory traversal belong in
   the filesystem service (`internal/vfs`) and the store (`pkg/metadata`). Don't inline
   business logic into handlers.

2. **The v1 adapters and their share gates are gone.** The NFS and SMB
   adapters and their `AuthContext` builders were deleted.
   Admission is `internal/vfs/admit` (RFC 18 and RFC 19), with the gates mapped above, and
   RFC 20's v2 adapters reach the filesystem only through `vfs.Service`. The v1 description
   of this rule lives at the v1 release tags (v0.37.0 and earlier).

3. **File handles are opaque.** Generated by the metadata store; they encode share identity so
   the filesystem service can route. Handlers never parse or interpret them. They must stay stable across
   restarts for persistent backends.

4. **The data path is live below the adapters; NFSv3 is the first to serve it.** `node.New`
   builds the engine, `pkg/engine` over `pkg/journal`, and `vfs.Service` over
   it (`internal/node/node.go`); `vfs.Service`'s Read, Write and Commit read and write
   content through the engine (`internal/vfs/data.go`). NFSv3's READ, WRITE and COMMIT
   (`internal/adapter/nfs/ops/v3`) are the first protocol handlers to reach it; SMB has no
   file operations yet (see [Data path](docs/internals/architecture.md#data-path)). The adapters reach the engine
   only through `vfs.Service`, never directly. One engine per node runs over the node's
   journal devices (`bootstrap.journals`); shares bind to it at `engine.Start`. No remote
   store is wired yet.

5. **WRITE judges before it stages:** `vfs.Service.Write` admits the caller and judges
   the file's type, a read-only share, the caller's rights and open state, and reserves the
   quota, before the engine stages a byte — and refuses an immutable file, or an append-only one below its end,
   at staging (`internal/vfs/data.go`); a zero-count write returns once judged. NFSv3's
   WRITE (`internal/adapter/nfs/ops/v3/write.go`) reaches it only through `vfs.Service.Write`
   ([Data path](docs/internals/architecture.md#data-path)); the v1 rule lives at the v1
   release tags.

6. **Error codes:** the store returns `*StoreError` values from `pkg/metadata/errors` (codes
   `ErrNotFound`, `ErrNotDirectory`, `ErrAccessDenied`, …). The filesystem service maps them to the
   `pkg/vfs/vfserr` sentinels (`ErrNotFound`, `ErrNotDir`, `ErrAccess`, `ErrExist`, `ErrNotEmpty`,
   …) in `storeErr` (`internal/vfs/errors.go`), and each adapter maps those to its own. Log
   expected errors at `Debug`, unexpected at `Error`.

7. **Store contracts:** a new key-value backend passes `pkg/metadata/kv/kvtest`'s suite, and the
   store over it `pkg/metadata/metadatatest`'s. The block tier has no pluggable store and
   no store suite; the remote tier returns with its own contract. The journal and the engine carry their own
   conformance suites (`journal_conformance`, `engine_conformance` tags).

   **The block tier is `pkg/engine` and `pkg/journal`; no shared root package remains.** No interface
   declares the engine's or the journal's surface: each is its own package API. So a method
   reachable only from tests has nothing holding its signature up: say so with a `decision:`
   marker at the method rather than reintroducing an interface to pin it.

## Writing tests

These rules apply to every new or changed test. Older tests that break them are brought in line
when you touch them, not in a sweep.

**No mocks, no stubs.** Needing one is a design smell: the code under test is coupled to
something it should take as an argument. Restructure the code so the test runs against real
collaborators:

- Put the logic in a function of its inputs, and test that function. Keep the I/O at the edge,
  in a thin layer.
- Take a dependency as a small interface the consumer declares, and test against a **real**
  implementation of it: a journal under `t.TempDir()` (`journaltest`), `t.TempDir()`, a listener
  on `127.0.0.1:0`, a Badger key-value store, in memory or under `t.TempDir()`.

Only three kinds of test double are allowed:

1. **An injected clock or seeded random source.** These are inputs to the code, not
   collaborators.
2. **A verified in-memory implementation.** It lives with the package that owns the interface,
   and it passes the **same conformance suite** as the production implementation. It may record
   its own outputs, and tests assert on those outputs or on resulting state. A dependency that
   isn't built yet gets its conformance suite first, then the smallest in-memory implementation
   that passes it. The real implementation must pass the same suite when it lands.
3. **Fault injection:** a wrapper around a real implementation, or around kind 2, that fails,
   delays, tears or crashes on cue. A scripted error answer is a fault, so it comes from such a
   wrapper. It may count calls to decide when to fire.

Deterministic simulation is built only from these three, so it is allowed.

**Outputs are not interactions.** A sink that only keeps what the code under test delivered
needs no conformance suite: a `Sink` that stores the events it was given is fine, and asserting
that `Close` was called twice is not. A count that *is* the requirement, such as one batched
read per batch, comes from a metric or from a counter the in-memory implementation exports and
its conformance suite covers, never from a counting fake that answers in the dependency's place;
the recording fake banned below is one that no suite holds to the real implementation. A per-OS
table is data, so test its contents. A tunable such as a sampling rate is an input, passed in
through the constructor.

When the call reaching a dependency is itself the requirement (a sync reaching storage, one
mutating call per request), a wrapper that records each call and passes it through, never
answering in its place, keeps a record a test may assert on. A hook in the code under test
that pauses it, or delivers what it reached, is set per instance from `export_test.go`. A null
implementation that answers every call at once, to measure the caller's own cost, is a load,
not a double: nothing asserts on its answers. RFC 29 §4.11 has the whole rule.

Banned:

- a canned stub written for one test;
- a recording or counting fake used to check which calls were made;
- a double that no conformance suite holds to the real implementation;
- swapping a package-level `var` that replaces behaviour (`serveRuntime = func…`); to capture
  output, inject an `io.Writer` or use `cmd.SetOut` rather than reassigning `os.Stdout`.

These test a program that production never runs. When the double drifts from the real
implementation, the test stays green while guarding nothing.

External systems (a KDC, a domain controller, an LDAP directory, S3) are tested for real at the
integration tier. Their parsing and logic are pure functions with unit tests.

**A test must be able to fail.** Break the code it guards and watch it fail **on its
assertion**. See "Verifying a change" below. A test that has never failed is unverified.

**Synchronise on events, never on time.** Don't use `time.Sleep` to wait for a goroutine,
callback or state change. Wait on a channel, a `sync.WaitGroup` or the condition itself, with
one generous timeout as a backstop. Polling the real condition with a short pause between polls
counts as waiting on it; sleeping a fixed time and then checking does not. A duration the code
under test waits on is advanced on the injected clock, not slept; to show something does not
happen, advance the clock past its deadline and assert. Where no clock can be injected, a bounded
wait is the assertion, and a comment says so. On a loaded CI box, a sleep is long enough until
the day it isn't. Under `pkg/journal` the rule is enforced: a `time.Sleep` or `<-time.After`
in a `_test.go` fails `test/journal-test-sleeps` in `lint-repo` unless it is a polling loop's
pause, a `select`'s backstop, or its own line carries `// bounded wait is the assertion` — the
wait *is* the assertion and no clock reaches it, never "the event was not found".

**No fixed ports, paths or global state.** Bind to `127.0.0.1:0`, write under `t.TempDir()`, and clean
up with `t.Cleanup`, so tests run in parallel and on any host.

**Fix a flake, never retry it.** A flaky test is either a race in the code or a race in the
test, and both are bugs. Don't add retries, raise timeouts or skip it to get green. The
harness's own policy (RFC 29 §4.7): no retries on pull requests; on develop and nightly a failure
that passes on retry lets the cell through as flaky: it gets a `flaky` issue and `dt history`
counts it, but develop stays green.
A flake you can't fix now is quarantined in
`test/harness/quarantine.yaml` with an issue and an expiry date, and the issue fixes it.
`docs/internals/testing-flaky.md` catalogues the shapes flakes take here and their fixes; the
`flaky-hunt` skill checks a branch against it before its pull request.

**Assertions name what they check.** A failure message says which value was wrong and what was
expected (`got %v, want %v`, naming the field or the operation). Prefer table-driven cases when
several inputs exercise one rule.

### By kind

`test/suites.yaml` defines how CI runs each suite (tags, tiers, flags), and RFC 29 §4.3 says
why; `test/harness/bin/dt` runs one locally. What follows is only what those don't say.
Don't start two suites by hand at once: they collide on ports and mounts. `dt` runs cells in
parallel only where the registry says each one is isolated (`parallel: true`).
Run a suite as CI does, `test/harness/bin/dt run <suite>`, rather than a bare `go test` that
misses its tags and its known failures.

**A test written before its code lands red, as a known failure.** It runs in a suite whose
registry entry names a `known:` file, with one entry per test carrying every field RFC 29 §4.7
requires, `fix: planned` and the `issue:` that turns it green among them, never `intermittent`.
Its `message:` is the text of the check that fails, specific enough that no other failure
contains it, since it is matched as a substring. The entry is written with the test, and CI on
that pull request confirms it. A Go suite with a `known` file is registered for the purpose:
its own build tag, `format: go-json`, `tier: pr` and `known:`, the tag added to lint-go's
`go vet -tags=` list, and its name added to the plan job's select in
`.github/workflows/tests.yml`, without which CI never runs it (RFC 29 §4.8), as
`engine-conformance` is. The change that makes the test pass removes its
entry (§4.7 fails a run whose known failure passes).

**Integration** (`-tags=integration`, `-p 1`) is for a backend the host must provide: a KMIP
server for the key provider, and a real S3-compatible endpoint. Postgres is gone: the stores are
Badger, and FoundationDB for a cluster, so don't add a Postgres test. CI starts LocalStack for
`integration`, over HTTPS at `LOCALSTACK_HTTPS_ENDPOINT` beside the plain `LOCALSTACK_ENDPOINT`;
`s3fault.LocalStack` reads it, and fails rather than skips when `CI` is set. Badger under
`t.TempDir()` is a real implementation, and its tests run untagged. Durability and ordering changes need a test on a real filesystem with
the crash simulated beneath the code under test (RFC 1 §1.3), because a memory backend proves
nothing about fsync or a crash. A backend the host lacks is a skip that names the environment
variable to set; it is reported, never counted as a pass. Each test builds its own state and
leaves nothing behind.

**E2E** is one suite, `e2e`: the system scenarios (`test/scenarios`, the `e2e/system` cells)
and the Go tests (`test/e2e`, `-tags=e2e`, sudo, a kernel client). A check a scenario can make
goes in a scenario. A Go test is for what bash cannot give: concurrency or timing the shell's own
overhead hides, an operation no command-line tool exposes, scale, or a real client's API and
state, such as a kernel mount's caching, NFSv4.1 and v4.2, Kerberos, RPC-over-TLS and recovery
across a restart (`docs/internals/testing-end-to-end.md`). A rule that a unit or integration test can check
belongs there instead. The Go cells have no `known` file yet (RFC 29 §4.7), so until they have
one a failing Go e2e test is fixed, not listed; once they do, a known failure goes there only
after CI shows it, with the fields §4.7 requires. The scenarios' known failures are in
`test/scenarios/known.yaml`.

**Build tags hide a whole file from `go build`, `go vet` and the linter.** A tagged test must
compile under `go vet -tags=…`: a new tag goes into lint-go's list in `test/suites.yaml` in the
same change. Never tag a file only to keep a test out of `go test ./...` when `testing.Short()`
would do.

**Fuzz** every decoder that reads bytes off the wire or the disk: XDR, SMB2 PDUs, on-disk
records. The target asserts an **invariant**: no panic; any length the decoder reads stays inside
the buffer; and what it decodes either matches an independent decoder or re-encodes to bytes
that decode to the same value (padding and reserved fields may differ). A target that only checks that
encode and decode agree passes when both share a bug. Commit every crasher to
`testdata/fuzz/<FuzzName>/`, where it becomes a regression seed that plain `go test` runs.

**Benchmarks**: the `manual` tier's `engine-bench`, `reconcile-bench` and
`version-limit-probe-bench` are run by hand, with Go's `-bench` and `dfsbench`'s full runs. A
benchmark measures only the operation. Do setup before `b.ResetTimer()`, or between
`b.StopTimer()` and `b.StartTimer()`, but remember that Go sizes `b.N` from the timed region
alone, so an expensive untimed setup inside the loop multiplies the run's wall time. Call
`b.ReportAllocs()` on hot paths. Compare with `benchstat` over `-count=10` runs, or the count the
suite's plan sets, on the same machine, never against a number from another host or from Docker
Desktop, which inflates database round trips.

## Verifying a change

Two failure modes this codebase has actually hit. Both are invisible to a passing test suite,
so they are checks to run deliberately rather than rules a test will catch for you.

**Test the layer that consumes the data, not the layer that produces it.** A regression test
placed next to the function you changed can pass green while the bug is untouched, because the
data may be dropped again downstream. When a fix carries a field from A to B, the test belongs
at B — the consumer. A fix that set `Identity.SID` where the identity was *built* proved nothing:
the RPC layer copied only UID/GID/GIDs into the handler contexts, and both auth-context builders
then built a fresh identity from those three fields, so the SID was read by nobody. Verify a
regression test by reverting the fix and watching it fail **on the assertion** — a build error
from an unused import is not proof.

**When a change starts populating a field that was always empty, audit the cache keys.** Keys,
dedup keys and equality checks written against the old field set are invisible to `rg` for the
field name, because the bug is in the key rather than the field. Carrying SID/GroupSIDs into
`AuthContext.Identity` silently made the NFSv3 handlers' `authCacheKey` incomplete (in the v1
NFS adapter, at the v1 release tags): it keyed on share + flavor + uid + gid + gids, and two Kerberos
principals can share that triple because a user record with no UID defaulted to 1000. The second principal would have been served the
first's cached identity and inherited its SID-keyed ACE grants — failing **open**, unlike the
missing-SID bug the change set out to fix.

When a gate or check is deliberately narrower than its name suggests, say so at the code site
with a `decision:` marker (below) rather than leaving the next reader to infer the ceiling.

## Numbers in code

A bare number in size, offset, limit or mask arithmetic is a named constant, so a reader can
check each term against the spec it comes from. It applies to new and changed code; older
code is brought in line when you touch it, not in a sweep. `4 + 8 + 4 + pad(name) + 8` hides
which field each width is; a change to one field then breaks the bound with nothing to show it.

```go
// Not this: an NFSv3 READDIR entry3's bytes.
n := 4 + 8 + 4 + (len(name)+3)&^3 + 8
// This: one constant per XDR width, named for the fields it serves.
const (
	xdrUnit   = 4 // XDR pads every field to four bytes
	xdrBool   = 4 // value_follows
	xdrHyper  = 8 // fileid3, cookie3
	xdrLen    = 4 // a variable-length field's length word
	entry3Min = xdrBool + xdrHyper + xdrLen + xdrHyper // an entry3 with an empty name
)
n := entry3Min + (len(name)+xdrUnit-1)&^(xdrUnit-1)
```

- A whole message's bound comes from the generated codec (`MaxWire`), not from a second sum
  of its fields. A single field's width is a named constant, declared once in the wire
  package the protocol's codec lives in and shared by every operation.
- A derived limit, such as how many entries fit in one record, is a constant whose definition
  shows the derivation (`rtmax / entry3Min`, the entries a 1 MiB reply holds), or carries a
  one-line comment giving it.
- A value a struct tag must spell out (`xdr:"list,max=43690"`) cannot name a constant; a test
  reads the tag's `max=` option and compares it to the constant:

  ```go
  f, ok := reflect.TypeFor[readdir3ResOk]().FieldByName("Entries")
  want := fmt.Sprintf("max=%d", maxEntries)
  if !ok || !slices.Contains(strings.Split(f.Tag.Get("xdr"), ","), want) {
  	t.Errorf("readdir3ResOk.Entries tag = %q, want %s", f.Tag.Get("xdr"), want)
  }
  ```
- Generated files (a `// Code generated ... DO NOT EDIT.` header) are exempt: the rule applies
  to the generator that writes them.
- Exempt: 0, 1 and -1 as counts, indexes or an alignment mask built from a named unit
  (`&^(xdrUnit-1)`), a unit multiplier (`1024`, `1 << 20`) and a small
  count of that unit (`4 * 1024`), and a test's input values that the test names in its
  message. A field width is not a unit, so `4` for an XDR length word is named even though it
  is a power of two. A size or limit a spec fixes is never exempt, however it is written:
  NFSv3's file handle length of `64` is a named constant.

## Code comments

- Comments describe the code's **behaviour** — what it does and why, in terms of
  the code itself. Never reference things external to the code: no issue/PR
  numbers, no CI/runner/OS names, no phase/plan/epic/subtask/requirement/decision
  IDs (E3, T4.2, R13, S2, D1). Those belong in commit messages, PR descriptions,
  or `.planning/`, not in source. `test/no-comment-references.sh` in `lint-repo`
  fails an issue or pull request number, a subtask ID, an epic by number or a
  `.planning/` path in a Go comment; the one-letter IDs it leaves to review.

### `ponytail:` markers

A `ponytail:` comment marks a **knowingly-simple implementation**, naming its ceiling and
the upgrade path that would justify replacing it:

```go
// ponytail: decides each right of want on its own, up to 32 decisions over
// one snapshot, each reading the ACL again. Compute the granted mask in one
// walk of the grant, flags and ACL when MAXIMAL_ACCESS shows in a profile.
func (f Files) Granted(ctx context.Context, id entity.Identity, h, via entity.Handle, want entity.AccessMask) (entity.AccessMask, error) {
```

They are a **debt ledger, not TODOs**: each one records a decision that was correct at the
time along with the evidence that would overturn it. They appear throughout the codebase,
mostly in `pkg/engine`, `pkg/journal` and `pkg/metadata`.

This is the one sanctioned exception to the "no external references" rule above — the
prefix is what makes the set harvestable as a group. Keep the marker when editing nearby
code; drop it only when the shortcut is actually replaced, not when the comment is merely
reworded.

The word is `ponytail:`, even where a tool or plugin asks for another (the ponytail plugin's
5.x releases write `shortcut:`): one word keeps the ledger harvestable with one search.

### `decision:` markers

The same ledger, one axis over. A `ponytail:` marker says the *implementation* is simpler
than it could be; a `decision:` marker says the *behaviour* is deliberate — most often that
a gate is knowingly not applied:

```go
// decision: a null or guest session is exempt from encryption enforcement
// because it holds no session key and cannot encrypt at all (MS-SMB2 3.3.5.2.9).
// The exemption is worth only what such a session can reach — withdraw it if one
// can ever reach a share holding data.
if sess.IsNull || sess.IsGuest {
```

Write one whenever a check is deliberately skipped, narrower than its name suggests, or
fails open. Name the rule, why it holds, and what evidence would overturn it — an exemption
with no stated ceiling is indistinguishable from a bug, both to a reviewer and to whoever
audits the gate later.

The decision is recorded **at the code site**, not in the issue that asked for it. #2518
asked for exactly the exemption above; #2523 shipped it without stating the reasoning
anywhere, and nobody noticed, because an issue thread is not a thing anyone reads while
changing the line.

### Deferral ledgers

The same ledger, kept by a plan. Every RFC implementation plan, `.planning/rfc-*-plan.md`, ends
§6 with a table, `| Deferred | Why | Owner | Trigger |`: what the plan knowingly does
not build, why, who owns it later, and the event that brings it back. The owner is an RFC,
another plan (or one of its epics) or a programme stage, or `unowned` when none is yet; never
the plan itself or one of its epics, since what the plan builds is not a row. A row leaves only
by moving to another owner or by a recorded decision to drop it. When the plan's issues are
made (`epic-breakdown` Step 6.6), each row becomes an issue labelled `deferred` and with
the RFC's label, under the deferring RFC's roadmap epic and so due in its release; a later
release only when the row's Trigger says `post-v1` or the user decides, never on an agent's
judgement. The issue links its row, never the other way round, and closes through `Closes #<n>`
in the pull request that finishes the work, never by an agent unasked. A deferral that is not a row is lost.

## Commits & PRs

- Opening a PR (base, title and description, assignee, auto-merge, stacking) follows
  `.github/instructions/pr-opening.instructions.md`; review comments and replies follow
  `.github/instructions/pr-commenting.instructions.md`.
- Opening an issue for a defect, a flaky test or a regression (labels, body fields, board
  Priority from `docs/internals/priorities.md`) follows
  `.github/instructions/issue-opening.instructions.md`. A fix PR closes its `bug` issue.
- Reviewing a PR — what may block, delta-only rounds, follow-ups — follows `REVIEW.md` at
  the repo root. It binds every reviewer, human or agent.
- Never mention Claude Code, AI tools, or add `Co-Authored-By` lines for AI.
- Don't touch `CHANGELOG.md` in a feature or fix PR, not even under `[Unreleased]`. It is
  written as a whole at release time, in its own `docs(changelog)` PR (see Releases); only
  a hotfix branch carries its own section.
- Keep commit messages concise.
- Sign commits (`git commit -S`) when possible.

## Releases

**Branches.** `develop` is the one development branch and the default: every PR targets it
and merges through the queue with squash. `main` holds final releases only, and **final tags live on `main`** (an rc is tagged on
`develop` alone). A release fast-forwards `main` to `develop`, so `main` stays an ancestor of
`develop`; a hotfix moves `main` off `develop` until `hotfix.sh`'s back-merge lands, and
`release.sh` refuses until it has.
v0.18.0 / v0.19.0 broke this by tagging develop-only and never advancing `main` (it stuck at
v0.17.0 for 152 commits) — don't repeat that. A hotfix of the newest release goes through
`scripts/hotfix.sh` (below); an older line is not supported, and would need a maintenance
branch (`release/X.Y`). As a safety net, Docker `:latest`, the Homebrew and Scoop manifests,
the APT and YUM index, the S3 `latest` file and GitHub's "latest" release go only to the
highest final version, decided by each publishing job (`scripts/release-latest.sh`). The full
strategy, with a command per step, is in `docs/internals/contributing.md`
("Branches and releases").

**Versions.** v1.0 ships SMB and offload, for parity on the workflows 0.x users run, so a
v1.0 without them is not released. It is not full parity: deduplication (RFC 8 §6.5) and
share snapshots (milestone `v1.1`) come later. Any number of release
candidates (`vX.Y.Z-rcN`, N = 1, 2, …) may come before a release, and until the final
`vX.Y.Z` only they are released. Each release's scope is its milestone (`v1.0`, `v1.1`, …);
`v1.0-rc` holds what the first release candidates shipped.

Steps (X.Y.Z):

1. **Changelog first, as its own PR:** `docs(changelog): describe X.Y.Z` adds a
   `## [X.Y.Z] — YYYY-MM-DD` section to `CHANGELOG.md`, covering user-visible changes
   since the last tag (`git log vPREV..origin/develop`) in the file's existing style.
   Leave out test harness, CI, docs and dependency bumps. `release.yml` puts this section
   at the top of the GitHub release notes (`scripts/release-notes.py`). Without it, the
   notes quietly fall back to the commit list, which is how the file lapsed after 0.13.0.
2. On an up-to-date `develop`, run `scripts/release.sh X.Y.Z`. It refuses unless the tree
   is clean and synced, `main` is an ancestor, the tag is new and the changelog section
   exists (rc versions are exempt from that last check), and it lists any CI run on the
   commit that isn't green. Then it bumps `flake.nix` `version =` (the single source of
   truth; the commit touches flake only), makes the signed `chore(release): vX.Y.Z`
   commit and signed tag, and asks before pushing develop, **fast-forwarding `main`**
   (the step that used to be forgotten) and pushing the tag. The tag push triggers
   `release.yml`, which moves `:latest` and the other "latest" pointers only when the
   tag is the highest final version (`vX.Y.Z`). For an rc, release.sh pushes `develop` and the tag
   only: `main` never holds rc code.

Hotfix (X.Y.Z, the next patch of the newest final release, which `main` must sit on, on a
branch `hotfix/X.Y.Z` cut from that tag, with its changelog section, pushed, and a pull
request of it into `main` that someone else approved and whose checks are green, at its
head: the script refuses otherwise, since a push to `hotfix/**` runs no workflow):
`scripts/hotfix.sh [--ours] X.Y.Z` bumps `flake.nix`, makes the signed
release commit and tag, asks, fast-forwards `main` and pushes the tag, then merges `main` back
into `develop` so release.sh's ancestor check keeps holding. `--ours` records that merge with
`-s ours` when the fix does not apply to develop's code, and still adds the hotfix's
CHANGELOG.md section to develop; without it the merge stops on a
conflict and the script prints the commands that finish it.

Notes:
- SSH signing failing with `Couldn't get agent socket` → use the key explicitly, through
  git's env config so the script picks it up:
  `GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=user.signingkey GIT_CONFIG_VALUE_0=$HOME/.ssh/id_rsa.pub scripts/release.sh X.Y.Z`.
- `develop` and `main` are protected; the admin ruleset bypass lets release and hotfix pushes
  through (old unsigned
  commits in the catch-up range show as harmless "violations").
- A flaky SMB-conformance run does not block cutting a tag.
