# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

> **This file does not cover every release.** It lapsed after 0.13.0 and was
> picked up again at 0.34.0, so the versions in between are documented only by
> their GitHub release pages, which are generated from commit history. The
> entries that were written during the gap are filed below under the version
> that actually shipped them. Nothing here has been reconstructed after the
> fact.

## [Unreleased]

### Changed

- **zstd compression writes format version 2** (klauspost/compress 1.21). It
  still reads version 1 bodies, and new blocks get new chain IDs. The upgrade
  is one-way on a store with offload and zstd on: 1.0.0-rc1 reads version 2
  bodies as corrupt, so do not roll back to rc1 once version 2 blocks exist.

## [1.0.0-rc1] — 2026-12-28

1.0.0 is a rebuild of DittoFS: a new storage engine, metadata store, NFS server
and management API. This release candidate serves **NFSv3, v4.0, v4.1 and
v4.2** from a single node that keeps file content on its own disks.

Before you install it, check three things:

- **Upgrading from v0.37.0 is not supported.** This release reads no data or
  configuration of a v0.x release, and there is no conversion tool. See
  [Upgrading from v1](docs/guide/upgrading-from-v1.md).
- **SMB is not available yet.** The adapter exists but serves no files.
- **S3 is not available yet.** File content stays on the node's disks.

If you need SMB, S3 or snapshots, stay on 0.37.0. This release is still
experimental.

### Added

- **A new storage engine.** File content goes to a crash-safe journal on the
  node's own devices. Data is durable once the client commits it (`fsync`, NFS
  `COMMIT`), and after a crash the node checks and repairs the journal before it
  serves it.

- **One metadata store for the whole node.** It holds file metadata, users,
  shares and settings. It is Badger on local disk or, in the `-foundationdb`
  builds, a FoundationDB cluster. Either way an installation is one node today.

- **A new NFS server.** It covers file locking, file delegations (NFSv4.1 and
  v4.2), ACLs, extended attributes, sparse files, `CLONE` and `COPY`, and NFS
  over TLS. Turn it on with `dfsctl adapter set nfs --enabled`.

- **Partial support for Kerberos over NFS.** `krb5`, `krb5i` and `krb5p` mounts
  work for users. Root does not: over a Kerberos mount it acts as the anonymous
  user (#7308).

- **Local and directory users.** Accounts can be local or come from Active
  Directory or LDAP, with the same uid and gid on every share.

- **New access rules for shares.** Grants say who gets in, and an export policy
  says from which addresses, with which sign-in and with which squash. A new
  share admits nobody until you grant access.

- **A management API with roles, API tokens and an audit log.** `dfsctl` is its
  client. A provisioning file can declare most of the same records: settings,
  users, groups, shares, grants and quotas among them.

- **New metrics, and Grafana dashboards** in `scripts/monitoring/`. The metrics
  of 0.37.0 are gone, except `dittofs_build_info`, so dashboards and alerts built
  on them need rewriting.

### Changed

- **Installation and configuration are new.** `dfs init` creates an installation
  and `dfs start` runs it. The config file holds only what the node needs to
  start; shares, users and settings are managed with `dfsctl`, most of whose
  commands have changed. See [Getting started](docs/guide/getting-started.md).

- **`dfs start` runs in the foreground, and Docker needs a new setup.**
  `--foreground`, `dfs stop`, `dfs status` and `dfs logs` are gone: run the
  server under systemd or Docker. In Docker, run `dfs init` before the first
  start, and give the API a TLS certificate if it is reached from outside the
  container. See [Installation](docs/guide/install.md).

### Removed

These worked in 0.37.0 and are not in this release, among others:

- SMB file access. Planned for 1.1.
- S3 block stores, with their deduplication, compression and client-side
  encryption. S3 is planned for 1.1.
- Share snapshots. Planned for 1.2.
- The recycle bin (`dfsctl trash`): a deleted file is gone.
- Listing and disconnecting clients (`dfsctl client`).
- The default quota for every user. Set one per user, per group or for the whole
  share.
- The Kubernetes operator, which does not run this release.
- The SQLite and PostgreSQL control-plane database: those records now live in
  the metadata store.
- A metadata store and a block store per share, and the in-memory stores.
- The RID of an Active Directory user as its uid (`idmap: rid`, and any user
  without both `uidNumber` and `gidNumber`). A user with no `uidNumber` now gets
  an allocated uid. With `identity.id_source` set to `sssd`, every directory user
  gets the uid SSSD computes instead.
- Mutual TLS between `dfsctl` and the API (`--client-cert`, `--client-key`).
- Seeing or ending the NFSv4 grace period by hand (`dfsctl grace`).
- In NFS, the embedded portmapper, delegations on NFSv4.0, directory delegations
  and `ALLOCATE`. The node registers its mount and lock services with the host's
  `rpcbind`, but not NFS itself, so name the port when you mount.
- Network discovery over mDNS and WS-Discovery.

### Known limitations

- **File content and metadata are not encrypted at rest.** Put the journal and
  metadata directories on an encrypted filesystem.
- **Some journal damage takes shares offline.** If damage may have hidden a write
  or a removal and the node cannot settle it at start, it stops serving that
  journal's shares and reports `journal_unreconciled`. There is no repair tool
  yet.
- **Host names in a netgroup are not resolved.** Use addresses or CIDR ranges.

## [0.37.0] — 2026-11-27

0.37.0 is a fix release, mostly for SMB access control and share removal.
Before upgrading, check three things. **SMB now applies the share's squash mode
and access policy**, so the built-in `admin` user no longer acts as root over
SMB on a default share. **The Homebrew tap moved to `cubbit/tap`**. **A share
whose NFS options cannot be read now stops the server at boot.** See Changed
below. No on-disk format changes in this release.

### Changed

- **SMB applies the share's squash mode, as NFS does.** Before, the squash mode
  ran only on the NFS path. A session whose user maps to uid 0, such as the
  built-in `admin`, skipped every permission and ACL check on every share, and
  `all_to_guest` never turned SMB users into guests. Now the default mode,
  `root_to_guest`, maps uid 0 to 65534 over SMB too, and a live squash change
  takes effect on the next request. If you rely on admin acting as root over
  SMB, set `dfsctl share nfs-config set <share> --squash root_to_admin`. SMB
  guests stay at 65534 under every mode.

- **SMB applies the share's access policy at TREE_CONNECT and on every
  request.** `require_kerberos`, `allow_auth_sys`, `min_kerberos_level` and the
  netgroup allowlist, set with `dfsctl share nfs-config set`, used to apply to
  NFS only. A Kerberos-only share restricted to a netgroup accepted an NTLM
  session from outside the netgroup, and that session could write. Now
  `require_kerberos` refuses NTLM, guest and anonymous sessions, a client
  outside the netgroup is refused, and `krb5p` refuses a session that cannot
  encrypt. A refusal is `STATUS_ACCESS_DENIED`. The check runs again on each
  request, so a policy change or a re-authentication with a weaker proof takes
  effect on the next request. The defaults admit every session.

- **The Homebrew casks and the Scoop bucket moved to the `cubbit`
  organization.** Install with `brew install --cask cubbit/tap/dfs` and
  `cubbit/tap/dfsctl`, and on Windows with
  `scoop bucket add cubbit https://github.com/cubbit/scoop-bucket`. The old
  `marmos91/tap` and `marmos91` bucket get no new releases, so re-tap to
  upgrade. Release downloads and the install script are now under
  `github.com/cubbit/dittofs`. The Go module path is now
  `github.com/cubbit/dittofs`. The Docker images keep their `marmos91c/` names.

- **A share whose NFS options cannot be read stops the server at boot.** Before,
  a failed lookup or parse of the options fell back to the defaults. A transient
  store error then served the share without its squash and auth-flavor policy.
  Now `dfs start` fails with `look up the NFS options of share "<name>"` or
  `parse the NFS options of share "<name>"`. A failed lookup of the share's
  metadata store stops the boot the same way. A share with no NFS options still
  gets the defaults, and a share that names a metadata store that does not exist
  is still skipped.

### Security

- **Releases and images are built with Go 1.26.10.** 0.36.0 was built with Go
  1.26.0, so its binaries and the operator image missed every standard-library
  security fix since then. One of them is in `crypto/x509`, which the NFS
  RPC-with-TLS handshake uses.

- **SMB no longer grants every right on a file that has no stored ACL.** Any
  user with a read-write share grant could delete another user's `0644` file,
  through delete-on-close or a disposition SET_INFO, and could open it for
  write. The same REMOVE over NFS was refused. Now the file's mode, owner and
  parent decide the rights. DELETE is granted only when the caller could unlink
  the file over NFS, sticky bit included. Other opens answer
  `STATUS_ACCESS_DENIED`. The MxAc reply on CREATE now offers DELETE by the same
  rule. Durable handles opened before the upgrade keep their old rights until
  they close.

- **srvsvc lists only the shares the session may connect to.** `NetrShareEnum`
  listed every share to any session that could open `\pipe\srvsvc`, and
  `NetrShareGetInfo` at level 502 returned a share's security descriptor to a
  session that TREE_CONNECT refuses. Now a refused share is left out of the list,
  and `NetrShareGetInfo` answers `NERR_NetNameNotFound` for it, as for a share
  that does not exist.

- **A SESSION_SETUP that names a `PreviousSessionId` logs that session off only
  after a successful sign-in by the same user.** Before, the previous session
  was logged off before the new credential was checked, and whoever owned it. A
  wrong password or another user's sign-in could end someone else's session.
  Now every other case leaves the previous session alone. A guest or anonymous
  sign-in never replaces a session.

- **NFS refuses an unusable RPC credential with `AUTH_BADCRED`.** An AUTH_SYS
  body that fails to decode, AUTH_SHORT, AUTH_DH, an unknown flavor and
  AUTH_TLS on a data call were served as an anonymous caller. Now they get
  MSG_DENIED with `AUTH_BADCRED`, over TCP and UDP. AUTH_SYS bodies with bytes
  left over after the groups are refused too. The UDP listener refuses
  RPCSEC_GSS with `AUTH_TOOWEAK`, since it cannot verify it. AUTH_NONE is
  unchanged.

### Fixed

- **Removing a share deletes its metadata, its journal and its local blocks.**
  Before, removal deleted only the control-plane row. A share created again under
  the same name got the old root back, files and all, so a second user could
  read the first user's files. Now the new share starts empty and old handles
  fail. A failed purge fails the removal with a 500 and keeps the share, so
  repeating the removal repeats the purge. Blocks already synced to a remote
  store stay there for garbage collection.

- **A share removal purges only the share it names, and only once.** A second
  removal running at the same time, a cancelled metadata-store lookup and a
  `DELETE` by share ID could each purge the wrong data. Now a second removal
  gets 409 while the first runs, and a removal whose share is already gone gets
  404 and leaves alone a new share with the same name. The name stays taken
  until the removal ends, so creating it again meanwhile answers "already
  exists".

- **A share created with `--commit-ack block-store` waits for the block store on
  COMMIT at once.** The value was stored, but the running share kept
  acknowledging COMMIT and SMB Flush from the journal until the share was edited
  or the server restarted. `relaxed_metadata_commit` had the same gap.

- **`dfs start` in background mode reports a server that fails to start.** It
  used to print `DittoFS server started` and exit 0 as soon as it launched the
  process, even when the server then died on `bind: address already in use`.
  Now it waits up to 30 s for `/health`. If the server exits first, `dfs start`
  prints `DittoFS server failed to start`, the last lines of the log and the log
  path, and exits 1. It no longer mistakes a server already on the port for the
  new one, even one started in the same second. `/health` `started_at` now
  carries fractional seconds. With mTLS, where `/health` is not probed, it prints
  `DittoFS server is running (PID: N); /health was not checked`. The probe
  ignores `HTTP_PROXY`. A `--log-file` that cannot be seeked, such as
  `/dev/stdout` or a FIFO, no longer stops the start.

- **`brew install --cask cubbit/tap/dfs` gives binaries that run on macOS.**
  Casks quarantine what they download, and the binaries are not notarized, so
  Gatekeeper killed `dfs` and `dfsctl` on launch with exit 137. The casks now
  remove the quarantine attribute after install.

- **`seekdir()` works on Linux NFS clients.** Directory cookies used the full
  64-bit hash. The Linux client does not seek to a cookie with bit 63 set, so in
  about half of all directories the next `readdir()` after `seekdir()` returned
  nothing. Cookies now stay below 2^63.

- **A GETATTR during a COMMIT or CLOSE sees the write it follows.** The flush
  of a write's deferred metadata removed the pending size and times before the
  store held them. A GETATTR in that window, common under an NFSv4 write
  delegation, returned the times from before the write. Now the pending state
  stays until its commit.

- **A non-owner can delete a file another handle still holds open over SMB.** On
  a Linux cifs client, such an `unlink()` failed with `EIO` and left a
  `.__smbXXXX` file behind. An open with `FILE_WRITE_ATTRIBUTES` now covers the
  DOS attributes as well as the timestamps, as MS-FSA states, so the client's
  hidden-attribute write succeeds. A non-owner with that right can therefore set
  `READONLY`, which refuses writes over both protocols until it is cleared. A
  rename now also updates every other open of that name, so the last close
  deletes the file where it now is.

- **An SMB authorization re-check keeps IPC$ trees.** Every re-check, which runs
  after a control-plane change, disconnected every session's IPC$ tree. The
  client's next named-pipe call then failed.

- **SMB answers DFS referral requests with `STATUS_FS_DRIVER_REQUIRED`.**
  `FSCTL_DFS_GET_REFERRALS` and `FSCTL_DFS_GET_REFERRALS_EX` got
  `STATUS_FILE_CLOSED`. Now the client learns the server has no DFS and opens
  the path as an ordinary share.

- **SMB IOCTL checks its Flags and the VALIDATE_NEGOTIATE_INFO output size, as
  MS-SMB2 states.** An IOCTL whose Flags are not exactly
  `SMB2_0_IOCTL_IS_FSCTL` gets `STATUS_NOT_SUPPORTED`. A VALIDATE_NEGOTIATE_INFO
  whose `MaxOutputResponse` is below 24 bytes drops the connection.

- **A remote store that stops answering no longer holds share creation, startup
  or garbage collection for minutes.** The health probe sent one request with up
  to 10 retries and no time limit. Now each probe is one request bounded to
  10 s. GC deletes and listing pages are bounded to 30 s, compaction calls to
  2 min, and the first call that times out ends the GC pass, so the next run
  continues. A compaction timeout now counts in the run's errors.

- **`dfsctl store block stats` shows a remote that refuses every upload.** A
  remote that answered the health probe but failed each upload showed nothing
  wrong. A new `Uploads Failing` row turns true after 3 failed uploads in a row,
  throttling included, and false after the next success.

- **Writing the same bytes again after an uncertain GC delete no longer loses
  them.** When a remote applied a GC delete but the answer never arrived, a write
  of the same content could skip the upload and point at the deleted block. Its
  reads then failed with `chunk not found`. Now the write uploads the content
  again. The old block is left for `dfsctl store block reclaim`.

## [0.36.0] — 2026-10-19

0.36.0 is a fix release, mostly for SMB. Before upgrading, check any SMB
adapter config you have set by hand: **the SMB adapter now refuses an
`encryption` object it cannot apply**, both when the config is stored and at
boot. A stored row that 0.35.0 accepted can keep the SMB adapter down after the
upgrade. See Changed below. No on-disk format changes in this release.

### Changed

- **The SMB adapter refuses an `encryption` setting that it would otherwise
  ignore.** `encryption` must be an object holding only `encryption_mode` and
  `allowed_ciphers`, and `encryption_mode` must be a string. Before, a
  non-object `encryption`, a non-string mode or a misspelt key such as `mode`
  was read as no mode at all. The adapter stayed on `preferred` and `dfsctl`
  reported success, so an operator who asked for `required` still served
  unencrypted SMB 2.x.

- **`allowed_ciphers` can no longer be set; the SMB cipher set is fixed.** The
  key was accepted with any value and never applied: NEGOTIATE kept offering
  every cipher while `dfsctl adapter edit smb --config` reported success. A
  non-empty value is now refused with `allowed_ciphers cannot be configured: the
  SMB cipher set is fixed`. An absent key, `null` and `[]` are still accepted.
  Negotiation itself is unchanged.

  Both checks run when the config is stored and when the server boots. A stored
  row that fails them leaves the SMB adapter down with `Adapter failed to start;
  continuing without it`, while the server, the API and NFS keep running. To
  recover, store the config again without the offending key, for example
  `dfsctl adapter edit smb --config '{"encryption":{"encryption_mode":"required"}}'`.
  The adapter then starts without a server restart. Adapters seeded by default
  carry no config and are not affected.

### Security

- **`encryption.encryption_mode` in the SMB adapter config now takes effect.**
  `dfs start` read `bind_address` and `signing` out of the adapter config but
  skipped `encryption_mode`, so the process stayed on the `preferred` default and
  `required` could not be selected from the adapter config at all.

- **SMB refuses a security descriptor holding an ACE type it cannot store,
  instead of dropping that ACE.** Object ACEs, callback ACEs, mandatory labels and
  other types the server does not model were skipped, the rest of the DACL was
  stored, and the request succeeded. A skipped deny granted what the client had
  denied; a skipped allow silently withdrew a grant. SET_INFO now answers
  `STATUS_INVALID_PARAMETER` and leaves the stored ACL as it was. A CREATE whose
  security descriptor fails to parse or validate is answered the same way and
  creates nothing, where it used to create the file without the descriptor. A
  SACL is parsed whenever one is present, so a SACL carrying anything other than
  audit or alarm ACEs, a mandatory label for instance, now fails the request too,
  even when the client did not ask for the SACL to be set.

- **SMB TREE_CONNECT is refused when the user's share permission cannot be
  resolved.** A store error used to fall back to the share's default permission,
  which can be above a user's explicit grant, or above an explicit `none`. Since
  a tree keeps the permission it was connected with until a control-plane change
  re-checks it, the fallback outlived the failure. TREE_CONNECT now answers
  `STATUS_ACCESS_DENIED`, as NFS already refuses, and the client can retry once
  the store answers. A failed lookup of a principal's SID grants refuses as well.

### Fixed

- **Truncating two files down to the same content no longer fails forever on
  the second one.** The second truncate was refused on every retry, as
  `NFS4ERR_DELAY` over NFS and `STATUS_INSUFFICIENT_RESOURCES` over SMB. Truncate
  gave each file an identifier derived from its remaining content, which the
  Badger store kept unique, although nothing read it any more. That identifier
  and its index are now removed. The on-disk format stays compatible: stores and
  backups written by older versions still open, a file record drops the old field
  the next time it is written, and the leftover index keys are deleted when a
  store is first opened or right after a restore, with a log line
  (`badger: dropped the retired ObjectID index`). On a store with a million such
  keys this takes about 12 seconds. Rolling back to an older version can hit the
  bug again.

- **Opening an existing file for append over NFSv3 no longer empties it.** A
  CREATE in UNCHECKED mode that named an existing file truncated it to zero and
  applied the request's mode and ownership to it. Linux clients send that CREATE
  for `open(O_CREAT)`, so on some kernels `echo x >> file` lost the file's
  contents and wrote at offset 0. Now, as on the Linux kernel server, only a size
  the request carries is applied; without one the file is left alone. On a
  read-only share such a CREATE fails with `NFS3ERR_ROFS`, so a client opening the
  file for writing learns at open rather than at its first write. An existing
  directory or symlink named without a size is answered with its own handle and
  attributes. NFSv4 was not affected.

- **A Windows client can open an encrypted share when the session does not
  require encryption.** In `preferred` mode the server encrypted the
  TREE_CONNECT response for a share that requires encryption, but the client
  learns that from the flag inside that response and was not decrypting yet.
  Windows retried and dropped the connection. TREE_CONNECT is now sent in the
  clear in that case; later commands on the tree are still encrypted, and a
  session that already requires encryption still encrypts TREE_CONNECT.

- **SMB Kerberos accepts a ticket whose addresses are NetBIOS names only.**
  Windows often lists the workstation's NetBIOS name and no IP in a ticket's
  addresses, and comparing those to the connection's IP failed session setup with
  `KRB_AP_ERR_BADADDR`. Non-IP addresses no longer constrain the peer. A ticket
  that lists any IP still has to match the connection's IP. Verify failures now
  log `client_address` and `ticket_addresses`. NFS is unchanged.

- **A whole-share warm no longer holds memory in proportion to the share while
  its progress reporting is stalled.** Each finished block queued one progress
  event until the reporter caught up; pending progress is now two counters.
  Progress calls may therefore jump by more than one block, and a successful warm
  still ends with done equal to total.

- **The operator now shows when the DittoFS API refuses its own account.**
  Applying `spec.snapshotPolicies` and turning on the NFS portmapper both need
  the admin role, so the operator's account (role `operator`) got 403 on each,
  and that showed only in a verbose log line. A new `Authorized` condition on
  the DittoServer is False and names each refused call. It turns True once
  every call gets its answer, and a transient API error leaves it as it was. The
  NFS adapter's Service now publishes port 111 only once the operator has seen
  the portmapper on, so it no longer points at a port nothing listens on. The
  operator still cannot apply these settings without the admin role.

## [0.35.0] — 2026-10-12

The main change in 0.35.0 is that **BadgerDB is now the only metadata
store**: the PostgreSQL, SQLite and legacy `memory` metadata store backends have
been removed. Read the migration guide below before upgrading a server that uses
any of them.

### Removed

- **Breaking: the PostgreSQL, SQLite and legacy `memory` metadata stores are
  gone; BadgerDB is the only metadata store.** The `postgres`, `sqlite` and
  `memory` metadata store types no longer exist. A server whose configuration
  still names one refuses to start, with `unsupported metadata store type`, and
  changes nothing. There is no conversion tool: a share on a SQL store moves by
  copying its files to a share on a new instance. A `memory` store is removed
  before the upgrade and recreated as a Badger store kept in RAM, with
  `dfsctl store metadata add --name <store> --in-memory`. See the
  [metadata store migration guide](https://github.com/cubbit/dittofs/blob/v0.35.0/docs/guide/metadata-store-migration.md) before
  upgrading. The control-plane database (`database:`, SQLite or PostgreSQL) is not
  affected.

### Fixed

- **A write refused because the local store is full now reaches the client as
  "no space", not as an I/O error.** SMB returns `STATUS_DISK_FULL`, NFSv3
  `NFS3ERR_NOSPC` and NFSv4 `NFS4ERR_NOSPC`, where all three used to return
  their generic I/O error.

- **A request that arrives with no deadline gets 30 seconds at the block
  store.** A cold read from a remote that stopped answering, or a write held
  while the local store was at capacity, used to wait out their own 60-second
  budgets, and the backpressure budget restarted whenever the remote drained a
  little.

- **Deleting a file no longer waits for a flush pass to finish uploading.** The
  delete itself was already durable; only the best-effort reclaim at its end
  waited, and with the remote down it waited for upload slots that never freed.
  An SMB delete-on-close was measured held for 68 seconds, past the point where
  clients give up on the connection.

- **A write that lands while a CLONE replaces its destination is no longer read
  back as zeros.** A write outside the cloned range could commit between the
  clone's metadata transaction and its journal discard and be lost, and a
  background carve or warm could republish the old content over the clone.
  CLONE now holds the source and destination exclusively for the whole
  replacement, and ordinary writes, carves and warms take shared ownership.

- **That ownership is no longer held across a clone's upload or a whole-share
  warm.** A CLONE drains its source before taking the exclusive hold, and a warm
  holds one payload at a time, so reads and writes on other files no longer
  queue behind either.

- **Directory removal and rename are ordered against creates inside the
  directory.** A directory could be removed after another operation had
  created or moved a child into it, a create could commit after its parent was
  gone, and a delayed removal could delete a name that a rename had already
  replaced. Creates of distinct names in one directory still run concurrently.

- **New files created over SMB get the user's own primary GID, as they do over
  NFS.** A user with a GID and no group memberships used to write files owned by
  group 1000, and a user with groups got their first group's GID instead of
  their own.

- **`dfsctl store block add --config` no longer drops the flags given beside
  it.** `--compression`, every `--encryption-*` flag, `--parallel-uploads` and
  the S3 field flags were silently discarded, so a store asked for compression
  or encryption was created without it. Flags are now merged into the JSON, and
  a flag that contradicts a key the JSON already sets is refused. `--type
  memory` now sends the compression, encryption and upload settings as well.

- **An S3 endpoint refused by the private-address guard fails at once.** The SDK
  retried the refused dial up to ten times with backoff, turning a definite
  refusal into a 30-second timeout.

- **The startup warning for a missing config file names `dfs init`**, not
  `dittofs init`.

### Performance

- **Sequential reads of a file that is already local no longer re-download it.**
  Prefetch ignored what the journal already held, so each warm 32 MiB pass
  fetched 24 MiB from the remote again; it now fetches only the ranges that are
  not resident. Demand fetches and integrity checks are unchanged.

## [0.34.0] — 2026-09-24

### Changed

- **The metadata store's on-disk format is now version 2, and the move is
  one-way.** Once a 0.34.0 server opens a Badger metadata store, 0.33.0 and
  earlier refuse to open it and report a future-format error. Nothing is lost
  and nothing is corrupted, but the only way back is a backup taken before the
  upgrade. Existing stores migrate themselves with no migration step to run: a
  file's chunk list is now held in segments rather than one value, reads accept
  both shapes, and the old whole-list key is retired the first time the file is
  written. The reason for the change is that a chunk list past a few thousand
  refs crossed Badger's large-value threshold, after which every commit
  appended a whole fresh copy to a log whose reclamation pass the workload
  never triggered; one field store reached 245 GiB of log against 0.15 GiB of
  live data.

### Fixed

- **Local-tier eviction and backpressure counters report real values.**
  `evictions_total`, `evicted_bytes_total`, `backpressure_total` and
  `backpressure_wait_seconds` had read zero for the life of every process, which
  is worse than their being absent: an operator reads `evictions_total = 0` and
  concludes the local tier never evicts while it evicts constantly. The recorder
  was declared in a package the only production local tier could not name
  without an import cycle, so the capability probe that installed it could never
  match, and the seam's own documentation named a type that does not exist. The
  recorder now lives beside the tier that emits to it.

- **A file's extended attributes are now bounded in total, at 256 KiB.** Each
  value was already capped at 64 KiB but nothing capped their sum, so enough
  legal attributes pushed the file's whole attribute record past the metadata
  backend's large-value threshold. Past that every attribute-only write —
  `chmod`, `utimes`, `rename`, `close` — rewrote the record in full into a log
  the workload never triggered reclamation of: measured at 592 MiB of growth
  over 300 `chmod`s. A write whose result would exceed the total is refused
  with `NFS4ERR_XATTR2BIG`, or `STATUS_EA_TOO_LARGE` over SMB, and stores
  nothing at all rather than part of the set. The bound counts the encoded
  size, so attribute names and framing count toward it, and a replace is
  charged only for its net change. Records already over the threshold are not
  repaired by this; only deleting attributes brings one back.

- **A read over a sparse region no longer rescans the chunk index once per
  preceding chunk.** Finding the chunk that covers a byte offset restarted the
  whole keys-only index scan for every candidate whose row turned out not to
  cover it, so a hole behind *n* chunks cost *n* scans of *n* keys. On a file
  with 5,000 chunks a single such lookup allocated 25 million times and took
  seconds of wall clock. The scan now runs once and a second pass collects the
  remaining candidates, which is 140,000 allocations for the same lookup.
  Covered reads are unchanged, and no key format or schema changed with it.

- **A serialization conflict no longer reaches the caller as an I/O error.**
  Concurrent writers to one file could exhaust a fixed twenty-attempt retry
  budget, after which the conflict surfaced as a failed operation even though
  nothing was wrong with the write, the store or the data. The backoff made it
  worse: it was computed from the attempt number alone, so every loser of one
  conflict waited the same interval and collided again on the next attempt.
  Retries now use randomised exponential backoff bounded by the caller's
  deadline rather than by a constant, which is what the SQL backends already
  did. Measured before the change at one error per two hundred commits with
  eight writers appending to a single file.

- **Renaming a directory into its own subtree is refused with `EINVAL`.** It
  used to be accepted, and it built a cycle of directories that no path
  reached, that the link count reported as alive, and that nothing ever
  collected, so the rows and the content they referenced leaked permanently.
  Any client with write permission on two directories could create one. The
  check runs inside the rename transaction and reads each parent edge through
  it, so a concurrent rename that re-parents anything on the walked chain
  aborts this one. Cycles created by an earlier build are still present and
  still uncollected.

## [0.30.0] — 2026-08-22

### Fixed

- **Journal record CRC now covers the framed FileID.** A record's trailing CRC
  summed only the payload, leaving the FileID bytes outside every checksum: bit
  rot or a torn write there verified clean and recovery replayed the payload
  under whatever file the damaged bytes spelled. The trailing CRC now covers
  `FileID || payload`, and the record magic byte carries the framing version so
  readers pick the matching CRC domain per record. Journals written by earlier
  builds are read unchanged; GC repack re-frames surviving records as it copies
  them forward. Downgrading after this change is one-way — an older build reads
  a new record as a torn tail and truncates the segment there.

## [0.15.0] — 2026-05-27

### Added

- **Block-level compression on remote stores (opt-in).** A new
  `pkg/block/compression` decorator transparently compresses block
  payloads before upload and decompresses on download. Configured per
  remote via the `compression` key in the block-store config JSON
  (`{ "compression": { "algo": "zstd" } }` or `{ "compression": { "algo": "lz4" } }`).
  The plaintext BLAKE3 hash stays the CAS key — dedup, GC, and
  `ReadBlockVerified` semantics are unchanged. Per-block adaptive:
  incompressible bodies are stored raw with no header. See
  `docs/CONFIGURATION.md` for the operator guide.

## [0.13.0] — 2026-04-18

### Breaking Changes

- **Backup/restore/repo CLI surface.** New verbs under
  `dfsctl store metadata <store> backup` — `run`, `list`, `show`, `pin`,
  `unpin`, `restore`, `repo` (add/list/show/edit/remove), and
  `job` (list/show/cancel). Restore and repo management live under
  `backup` so every backup-related operation is in one subtree.

- **New share verbs `disable` / `enable`.** Drain clients + refuse new
  connections. `disable` is synchronous — the command returns only after
  connected clients have been disconnected (or the server's lifecycle
  shutdown timeout fires). `disable` on every share backing a metadata
  store is the required precondition for `backup restore`.

### Added

- **CLI: first-class metadata-store backup/restore.** `dfsctl store metadata <store> backup`
  exposes `run`, `list`, `show`, `pin`, `unpin`, `restore`, `repo`
  (add/edit/list/show/remove), and `job` (list/show/cancel). Repos can be
  local filesystem or S3 with optional AES-256-GCM encryption and cron
  schedules.
- **CLI: `share list` and `share show` surface an `ENABLED` field / column.**
  `share list` adds an `ENABLED` column rendering `yes`/`-`. `share show`
  adds an `Enabled: yes/no` row. Both are surfaced in `-o json` / `-o yaml`
  output via the `enabled` field on the Share record.
- **REST: `POST /api/v1/shares/{name}/disable` + `POST /api/v1/shares/{name}/enable`.**
  Admin-only. Return the updated Share record on success. The disable route
  blocks until the drain completes.
- **REST: backup/restore/job/repo endpoints under
  `/api/v1/store/metadata/{name}/`.** Admin-only. Backup triggers return
  202 Accepted with `{Record, Job}`; restore returns 202 with `BackupJob`.
  Restore refuses with 409 + RFC7807 `RestorePreconditionError` if any
  share backing the store is still enabled.
