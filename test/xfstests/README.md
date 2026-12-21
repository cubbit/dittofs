# xfstests over NFS

`xfstests` is a conformance suite for the filesystem operations that sit below
the protocol suites: `SEEK_HOLE`/`SEEK_DATA`, `copy_file_range`, `FICLONE`,
hole punching and extended attributes, plus `fsstress` and `fsx`. It
complements `pjdfstest` (POSIX syscall semantics) and `pynfs` (NFSv4 protocol
state) without overlapping either.

It is registered in [`test/suites.yaml`](../../test/suites.yaml) as the
`xfstests` suite and runs on demand (`tier: manual`) initially, so a new
selection or a slow upstream test cannot block pull requests while the set
settles. Run it through `dt`:

```bash
test/harness/bin/dt run xfstests                    # every selected test
test/harness/bin/dt run xfstests generic/285        # one test
test/harness/bin/dtc run xfstests                   # from a Mac, in the Linux container
```

## What runs

The suite's tests are listed in [`tests.txt`](tests.txt), one per line. The
selection comes from the xfstests groups evaluated over DittoFS's NFSv4.2
server:

- `seek`: `SEEK_HOLE` and `SEEK_DATA` (`generic/285`, `448`, `490`, `539`,
  `706`).
- `copy_range`: `copy_file_range` (`generic/430` to `434`, `554`, `564`, `565`).
- `punch`: hole punching and `FICLONE` (`generic/146`, `152`, `178`, `179`,
  `254`, `415`, `420`, `439`, `446`, `486`, `494`, `523`, `567`, `611`, `618`,
  `728`, `806`).
- `attr`: user extended attributes and `fsstress` over them (`generic/020`,
  `037`, `117`, `337`, `377`, `533`).
- `stress`: `fsstress` (`generic/013`) and `fsx`, including direct I/O and AIO
  (`generic/091`, `112`).
- `nfs/001`: NFSv4 ACL listing.

The fixture mounts the share at `{mount}`. `run.sh` creates the `test` and
`scratch` directories in the share and points `TEST_DEV` and `SCRATCH_DEV` at
those subdirectories as separate NFSv4.2 mounts, so xfstests can unmount and
remount its scratch export without touching the test tree.

Tests in those groups that are not selected need a block device, DAX, swap
files, filesystem shutdown, delayed allocation, idmapped mounts or `fiemap`,
and skip themselves on NFS; tests requiring `ALLOCATE` (`fallocate`) skip too,
since it is not served (RFC 21 §9.3); POSIX ACLs and the `trusted`/`security`
xattr namespaces are not served over NFS; and the groups' `stress`, `long_rw`
and `soak` tests, with `generic/127`'s six parallel `fsx` runs, are left out
for their runtime. SMB mount coverage is not included: the node serves no SMB
file operations yet.

## Known failures

[`known.yaml`](known.yaml) records the two expected failures:
`generic/152`, whose 2 GiB reflink exceeds `clone_max_len` (1 GiB), and
`nfs/001`, whose 203-entry ACL exceeds the 128-entry list bound.
