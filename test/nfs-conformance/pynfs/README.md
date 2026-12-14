# pynfs — NFSv4 Protocol Conformance

## Overview

[pynfs](https://linux-nfs.org/wiki/index.php/Pynfs) is the reference NFSv4
conformance suite, maintained alongside the Linux NFS implementation. It is its
own NFSv4 client: it speaks the protocol directly over TCP rather than going
through a kernel mount.

That is the whole point of running it. `test/posix/` (pjdfstest) and `test/e2e/`
prove *filesystem semantics* through a kernel client, and a kernel client only
ever sends the subset of the protocol it happens to need. pynfs exercises the
protocol itself — state, sessions, owners, locking, and wire error codes — which
is where interop bugs live and where every POSIX test passes straight over.

Because it needs no mount, it also needs no root and no kernel NFS client, and
it runs on macOS as happily as on Linux.

| | |
|---|---|
| Suite | pynfs (`github:kofemann/pynfs`, pinned in `flake.lock`) |
| Versions | NFSv4.0 (689 tests), NFSv4.1 (266 tests) |
| Known failures and expected skips | [`known.yaml`](known.yaml) |
| Comparison | `dt run pynfs --knfsd`: the same suite against Linux knfsd |
| CI | [`.github/workflows/tests.yml`](../../../.github/workflows/tests.yml), through `dt` |

## Running

pynfs is a suite of `test/suites.yaml`, and `dt` runs it: it builds pynfs from
`flake.lock` with nix, starts a DittoFS server for the cell, runs pynfs against
it with `--xml`, and grades each test against `known.yaml`.

```bash
test/harness/bin/dt run pynfs/badger/0        # the nfs4.0 tree on badger
test/harness/bin/dt run pynfs/badger/1        # the nfs4.1 tree at minor version 1
test/harness/bin/dt run pynfs/badger          # both minor versions
test/harness/bin/dtc run pynfs/badger         # in the Linux dev container
test/harness/bin/dt run pynfs --minor-2       # the nfs4.1 tree at minor version 2
test/harness/bin/dt run pynfs --kerberos      # the nfs4.0 tree over krb5 (Linux, docker)
test/harness/bin/dt run pynfs --reboot        # the reboot tests, restarting the node
```

A cell selects `all` and the flags of the groups `all` leaves out. Some are
groups whose tests RFC 21 §13 expects to fail: `delegations` and
`writedelegations` at minor 0, less `REBT8`, which needs the server restarted,
and `courteous` and `exchange_id` (`EID50`, `SP4_SSV`) at minors 1 and 2. The
others are groups the node serves: `fairlocks` (the blocking locks, `LOCK18`,
`LOCK19`, `LOCK21`, `LOCK22`) at minor 0, and `destroy_session` (`DSESS900*`)
and `callback` (`CALLBACK1`) at minors 1 and 2. dt passes test names to pynfs
only when it retries a cell's failed tests; to run chosen tests, run pynfs
itself with their codes ([Test codes](#test-codes)).

The `minor-2` option runs the `nfs4.1` tree at minor version 2, where its
NFSv4.2 tests, `XATT*` and `ALLOC*`, run. The `kerberos` option runs the
`nfs4.0` tree with `--security krb5`, selecting `all` and `gss` and excluding
`GSS6` with `noGSS6`, so the RPCSEC_GSS tests (`GSS*` except GSS6) and `SEC7`
run. GSS6 is left out because its `MAXSEQ` call ends the client's GSS context,
and every later test in the same pynfs process would then run on a dead handle;
`internal/adapter/nfs/nfs_gss_test.go` pins that behaviour. Its fixture starts
a KDC in docker that holds the server's `nfs/{server}` principal and
`{user}`'s; the node gets the keytab through the API, and pynfs reads
`{user}`'s ticket from the cache `KRB5CCNAME` names, finding the KDC through
the `krb5.conf` `KRB5_CONFIG` names.

The `reboot` option runs the reboot tests (`REBT*`) against a restart of the
single node, at minors 0 and 1 on `badger`, selecting their flag, `reboot`,
which `all` leaves out; at minor 0 that includes `REBT8`, which is also flagged
`delegations`. pynfs runs its `--serverhelper` through the shell with the verb
`reboot` after it, and the cell gives it `{restart}`, a program that runs
`dt restart` at a socket dt listens on while pynfs runs. On `reboot` dt halts
the node, starts it again over its installation, and answers once NFS serves
again; any other verb, as the delegation tests' `unlink`, is answered at once
with nothing done. After each restart a test reclaims and waits out the grace,
one lease and 5 s: the fixture's 30 s lease is a setting the node reads again
as it starts.
Its cells grade against `known-reboot.yaml`, since pynfs lists every test
outside the flag as skipped. At minor 1 each reboot test stops where pynfs
wants `NFS4ERR_STALE_CLIENTID` for a `CREATE_SESSION` under the client ID from
before the restart, which the node accepts (RFC 21 §3.2), so none reaches its
reclaims there. At minor 0, `REBT8` gets no read delegation to reclaim, as the
node grants none to NFSv4.0 clients (RFC 21 §5.3), and pynfs passes it with a
warning.

CI runs the `badger` cells, and the `minor-2` and `kerberos` options, on pull
requests, and the `reboot` option nightly. The `badger-s3` cells keep a
share's blocks in a remote store, which no node composes yet, so CI skips them
by name, and they need Localstack (`dt services up localstack`). Each run writes
`test/harness/results/RUN/`: `summary.json`, the JUnit files, `report.md`, the
logs, and the cell's directory, with pynfs's `junit.xml` and the server's
`dfs.log`. `dt report` shows the latest run.

pynfs's `FAILURE` fails a test and `OMIT` skips it; `WARNING` and `UNSUPPORTED`,
where the server declined something optional, pass.

### Test codes

pynfs selects tests by **code** (`LOOK1`) or by **flag** (`lookup`, `open`,
`lock`, and so on). List them:

```bash
nix run .#pynfs -- --showcodes          # every test code
$(nix build .#pynfs --print-out-paths --no-link)/bin/pynfs-4.0 --showflags
$(nix build .#pynfs --print-out-paths --no-link)/bin/pynfs-4.0 --showcodesflags
```

A code is the stable identifier: it is what `known.yaml` is keyed on.

## Known failures and expected skips

A run is green when every failing test is a known failure and every skipping
test an expected skip, each with its reason, where its `where` applies. An entry
of category `proto` with `fix: wontfix` says the assertion is not one a
conformant server is expected to satisfy: it is only valid with knfsd evidence,
that the kernel's server fails it too. Without it, such an entry is how a known
list quietly becomes a place to park bugs. The comparison grades the kernel's
server against this same list: a test both servers fail is a known failure
there, and an entry the kernel's server passes is an unexpected pass, a failure
of DittoFS's alone. Run it with:

```bash
test/harness/bin/dt run pynfs --knfsd                       # Linux, passwordless sudo, the in-kernel nfsd
gh workflow run tests.yml -f tier=manual -f suite=pynfs     # or from CI, beside DittoFS's own cells
```

A run's failures and skips that no entry describes are listed from its
`summary.json`, which is how the planned entries are written:

```bash
jq -r '.results.tests[] | select(.extra.grade == "new" or .extra.grade == "unexpected_skip"
  or .extra.grade == "unexpected_pass") | "\(.suite[0:3] | join("/")) \(.name) \(.extra.grade) \(.message // "")"' \
  test/harness/results/RUN/summary.json
```
