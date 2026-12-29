# Configuration

DittoFS is configured in two places:

- **The config file** holds what the node must know about its host before it can
  open any store: the node's ID, where its metadata and journals live, its key
  files, its listen addresses and its logging. You edit it on the host.
- **The management API** holds everything else: shares, users, groups, grants,
  adapters, remote stores, namespaces and settings. You change these with `dfsctl`
  while the node runs. They are kept in the metadata store, never in the file.

Read this page when you write or change the config file, or when `dfs` refuses it.
For the first setup, follow [Getting started](getting-started.md) instead.

> Unfamiliar with a term? See the [Glossary](glossary.md).

## Table of Contents

- [A first config file](#a-first-config-file)
- [Where the file is](#the-file)
- [Not working as documented yet](#not-working-as-documented-yet)
- [Every key](#the-keys)
- [Adding the protocol key](#adding-the-protocol-key)
- [The state and runtime directories](#the-state-and-runtime-directories)
- [FoundationDB metadata](#foundationdb-metadata)
- [Environment variables](#the-environment)
- [Reading a refusal](#refusals)
- [Checking a config file](#the-commands)
- [The management API and settings](#the-management-api)
- [Remote stores](#remote-stores)
- [Declaring records in a provisioning file](#the-provisioning-file)

## A first config file

This is the smallest file `dfs init` and `dfs start` accept:

```yaml
node:
  id: 6f1c2a4e-8d3b-4f7a-9c5e-2b8d4a6f0e13   # generate once with uuidgen
metadata:
  badger:
    path: /var/lib/dittofs/metadata
journals:
  - path: /var/lib/dittofs/journal           # must exist before dfs init
keys:
  storage:
    kind: local
    local:
      file: /var/lib/dittofs/storage.key     # dfs init creates it
  protocol:
    kind: local
    local:
      file: /var/lib/dittofs/protocol.key    # dfs init creates it
```

Both keys are required, and they must be two different keys. The directory of each
key file must exist before `dfs init`, which creates the file but not the directory.
A fuller file adds logging, and the API and metrics addresses:

```yaml
node:
  id: 6f1c2a4e-8d3b-4f7a-9c5e-2b8d4a6f0e13
metadata:
  badger:
    path: /var/lib/dittofs/metadata
journals:
  - path: /data/j1
  - path: /data/j2
keys:
  storage:
    kind: local
    local:
      file: /etc/dittofs/keys/storage.key
  protocol:
    kind: local
    local:
      file: /etc/dittofs/keys/protocol.key
api:
  listen:
    - 127.0.0.1:8080
metrics:
  listen: 127.0.0.1:9090
logging:
  level: info
  format: json
  rotation:
    max_size: "100MiB"
    max_age: "720h"
```

Both key files are unlocked with the passphrase in the `DITTOFS_ENCRYPTION_PASSPHRASE`
environment variable. `dfs start` and every `dfs` command that opens the installation
need it; `dfs config validate` does not.

## The file

`dfs` reads one YAML file. It uses the first of these that applies:

| Order | Path |
|-------|------|
| 1 | the path `--config` names |
| 2 | the path the `DITTOFS_CONFIG` variable names |
| 3 | `$XDG_CONFIG_HOME/dittofs/config.yaml`, when `XDG_CONFIG_HOME` is set |
| 4 | `$HOME/.config/dittofs/config.yaml` |

If `--config` or `DITTOFS_CONFIG` names a file that does not exist, `dfs` refuses to
start. If the default file does not exist, that is not an error: `dfs` runs on the
defaults and the environment.

An environment variable overrides the same key in the file, and only that key. For
example, `DITTOFS_LOGGING_LEVEL=debug` changes `logging.level` and leaves the rest of
`logging` as the file has it.

Rules that catch people out:

- **Keys are exact.** `Logging.Level` is not `logging.level`. A misspelled or
  unknown key stops the start, and the message names the closest real key.
- **Settings are not keys.** A key such as `adapters.nfs.port` is a setting. The
  file refuses it and tells you to use the management API.
- **Paths are absolute and clean.** A relative path, a `~` or a trailing slash is
  refused, not rewritten. This matters most for journals: a journal's path is its
  identity, so `/data/j1/` and `/data/j1` would be two different journals.
- **One document.** The file holds one YAML document.

## Not working as documented yet

> **Not working as documented yet.** `api.listen` behaves differently from
> [the table below](#the-keys) on this version: it takes one address, and the node
> refuses to start with a second.
>
> `dfs config validate` passes a second address, and also passes overlapping
> `adapters.listen` entries: only `dfs start` refuses them. So a clean `validate`
> does not yet promise a clean start.

## The keys

Every key the file accepts. `<role>` is `protocol` or `storage`, so
`keys.<role>.local.file` means both `keys.protocol.local.file` and
`keys.storage.local.file`.

| Key | Type | Default | What it sets |
| --- | --- | --- | --- |
| `node.id` | UUID | none; the journals' `node-id` files remember it | The node's identity. Generate it once and never change it. Left unset, `dfs init` generates it and writes it to every journal's `node-id` file; `dfs start --initialise-if-empty` still refuses an unset one on empty storage. |
| `node.roles` | list of `protocol`, `storage` | `[protocol, storage]` | The node's roles. Both is the only accepted value today; a repeated role is refused. |
| `metadata.backend` | `badger` or `foundationdb` | `badger` | Which metadata store to use. Only the block it names is read; a key of the other block is refused. |
| `metadata.badger.path` | path | `metadata` in the state directory | Badger's directory. Put it on a filesystem apart from every journal: `dfs start` refuses a Badger directory on the filesystem of a journal with no maximum, and warns when they share a filesystem, since a journal that fills it would crash the store. A journal with no named maximum defaults to 80% of its device, raised to its first spare stock when that is larger. |
| `metadata.foundationdb.cluster_file` | path | required with `foundationdb` | FoundationDB's cluster file. |
| `metadata.foundationdb.tls.cert_file` | path | none | The client certificate for FoundationDB's TLS. Name it with the key and CA files, or none of them. |
| `metadata.foundationdb.tls.key_file` | path | none | The client certificate's key. Name it with the certificate and CA files, or none of them. |
| `metadata.foundationdb.tls.ca_file` | path | none | The CA file for FoundationDB's TLS. Name it with the certificate and key files, or none of them. |
| `journals` | list of entries, each with a `path` and optional `streams` and `spare_target` | required | The journal devices, one directory each. A path listed twice, or two paths for one directory, is refused. `streams` and `spare_target` size that journal's append streams and ready spare segments; omitted, they leave the journal's defaults (16 streams and one spare per stream). `spare_target` must be at least `streams`, and an open refuses a first stock larger than its device. `DITTOFS_JOURNALS` replaces the list with a comma-separated list of paths, and sets no stock; an empty entry, such as a trailing comma, is refused. |
| `adapters.listen` | list of IP addresses | every interface | The addresses the NFS and SMB adapters bind. Unset, they bind `0.0.0.0`, plus `::` when the host has IPv6. A written list binds as written. Overlapping entries, such as `0.0.0.0` beside `192.0.2.10`, or one address twice, stop the start. Each adapter's port is a setting, not a key. |
| `api.listen` | list of `ip:port` | `127.0.0.1:8080` | The management API's address. Write a full address: `:8080` is refused; use `0.0.0.0:8080` or `[::]:8080` for every interface. One address only today. |
| `api.tls.cert_file` | path | required off loopback | The API's TLS certificate. Required when `api.listen` or `metrics.listen` names an address that is not a loopback IP (`127.0.0.0/8` or `::1`). A host name, `localhost` included, and `0.0.0.0` or `::` are not loopback. `metrics.listen: off` names no address. |
| `api.tls.key_file` | path | required off loopback | The key of the API's certificate. Required in the same cases as `api.tls.cert_file`. |
| `api.socket` | path | `dfs.sock` in the runtime directory | The API's local socket, created with mode `0600`. `dfsctl login --server` takes this path. A path longer than the system's socket limit (about 104 to 108 bytes) is refused. |
| `metrics.listen` | `ip:port`, or `off` | `127.0.0.1:9090` | The Prometheus metrics address. Off loopback it is served over the API's TLS. `off` is the only way to turn it off, in the file and in the environment, since a YAML null and an empty variable both mean not set. |
| `sidecars.rpcbind.socket` | path | `/run/rpcbind.sock` | The host rpcbind's local socket. While NFS serves, the node registers MOUNT 3, NLM 4 and NSM 1 there, so an NFSv3 client finds them, and unregisters them when NFS stops. No socket at the path means the host runs no rpcbind, and nothing is registered. A mapping another process holds is left alone and named in the `sidecar_failed` condition: a host that serves NFSv3 locks must not run its own `rpc.statd`, which holds NSM. |
| `provisioning.file` | path | none | A provisioning file the node applies at every start, before it reads its records, and on a reload; see [The provisioning file](#the-provisioning-file). Unset, no file is applied. |
| `logging.level` | `debug`, `info`, `warn`, `error` | `info` | The log level, in lower case. |
| `logging.format` | `text` or `json` | `text` | The log format. |
| `logging.output` | `stdout`, `stderr` or a path | `dittofs.log` in the state directory | Where logs go. |
| `logging.rotation.max_size` | size in whole `MiB`, at least `1MiB` | `"100MiB"` | A log file's size before it rotates. A fraction is refused, since it would turn rotation off. |
| `logging.rotation.max_backups` | integer | `5` | Rotated files kept; `0` keeps all. |
| `logging.rotation.max_age` | duration in whole days, or `0s` | `"720h"` | How long rotated files are kept; `0s` keeps all. Less than a day is refused, since it would mean never. |
| `logging.rotation.compress` | boolean | `false` | Whether rotated files are compressed. |
| `keys.<role>.kind` | `local` or `kmip` | required | Where the role's key is held. Only the block `kind` names is read. The two roles must use two different keys. |
| `keys.<role>.local.file` | path | required with `local` | The key file that seals new secrets. |
| `keys.<role>.local.retired_files` | list of paths | none | Older key files that still open what they sealed, during a rotation. |
| `keys.<role>.kmip.endpoint` | string | none | The KMIP server that holds the role's key. |
| `keys.<role>.kmip.server_ca` | path | required with `kmip` | The CA file that checks the KMIP server. A KMIP key with none is refused at start. To trust the system's public CAs, name the system's CA bundle. |
| `keys.<role>.kmip.client_cert` | path | none | The client certificate the node shows the KMIP server. |
| `keys.<role>.kmip.client_key` | path | none | That certificate's key. |
| `keys.<role>.kmip.key_uid` | string | none | The KMIP key that seals, spelled exactly as the server reports it: the server's answer must name the same UID byte for byte. |
| `keys.<role>.kmip.timeout` | duration | `5s` | How long one call to the KMIP server may take, dial, TLS handshake, request and response together. Unset or zero is the default. |
| `keys.<role>.kmip.retired_key_uids` | list of strings | none | Older KMIP keys that still open what they sealed. |

What the two keys protect:

| Key | Protects | Needed by |
|-----|----------|-----------|
| `keys.storage` | the administrator's password hash and the API's signing key | `dfs init` and `dfs start` |
| `keys.protocol` | users' NT hashes for SMB passwords, and directory bind credentials | `dfs init` and `dfs start` |

On a new installation `dfs init` creates both key files. For an installation made
without a protocol key, the next section shows how to add one.

A journal's stock is a host fact, since it depends on the device, so it is set
in the file rather than through the management API:

```yaml
journals:
  - path: /data/j1
    streams: 2
    spare_target: 2
```

`spare_target` must be at least `streams`; omitted, they default to 16 streams
and one spare per stream.

## Adding the protocol key

A new installation needs none of this: `dfs init` creates the key file. An
installation made by an earlier build may name only `keys.storage`. `dfs start` now
refuses it, and changes nothing:

```text
Error: /home/alice/.config/dittofs/config.yaml: keys.protocol.kind: required
```

If `keys.protocol` is there but its file was lost, put your copy of the file back
instead: a new key does not open what the lost one sealed.

> **Not available yet on this version:** a `dfs` command that writes a key file.
> Use the short Go program below, run from your DittoFS clone (see
> [Getting started](getting-started.md#1-build-from-source)).

1. Write the key file, with the same passphrase as the storage key, under a name that
   is not in use. The program refuses a path where a file or a link already is:

   ```bash
   cd ~/dittofs                                   # your clone
   mkdir -p ~/dittofs-data/keygen
   cat > ~/dittofs-data/keygen/main.go <<'EOF'
   package main

   import (
   	"os"

   	"github.com/cubbit/dittofs/pkg/keyprovider"
   )

   func main() {
   	created, err := keyprovider.CreateKeyFile(os.Args[1], os.Getenv("DITTOFS_ENCRYPTION_PASSPHRASE"))
   	if err != nil {
   		panic(err)
   	}
   	if !created {
   		panic(os.Args[1] + ": file exists")
   	}
   }
   EOF
   go run ~/dittofs-data/keygen/main.go ~/dittofs-data/protocol.key
   ```

2. Name it in the config file, under `keys`, beside `storage`:

   ```yaml
   keys:
     storage:
       kind: local
       local:
         file: /home/alice/dittofs-data/storage.key
     protocol:
       kind: local
       local:
         file: /home/alice/dittofs-data/protocol.key
   ```

3. Check the file, then start the node with `dfs start`:

   ```console
   $ dfs config validate
   Configuration file: /home/alice/.config/dittofs/config.yaml
   Validation: OK
   ```

Copy the key file off the host, as you did the storage key. More on key files,
KMIP and rotation is in [Encryption](encryption.md#local-key-files).

### When both roles named one key

An earlier build also started with one key file in both roles, or a copy of it.
`dfs start` now refuses that:

```text
Error: /home/alice/.config/dittofs/config.yaml: keys.storage.kind: names the same key as keys.protocol
```

Write a new key file with the program of step 1 above, under a name that is not in
use: `protocol.key` may be the shared key itself, or a link to it.

```bash
go run ~/dittofs-data/keygen/main.go ~/dittofs-data/protocol-new.key
```

Make it the protocol key, and list the old file, the one `keys.storage` still names,
as a retired protocol key:

```yaml
keys:
  storage:
    kind: local
    local:
      file: /home/alice/dittofs-data/storage.key
  protocol:
    kind: local
    local:
      file: /home/alice/dittofs-data/protocol-new.key
      retired_files:
        - /home/alice/dittofs-data/storage.key
```

Then check the file and start the node, as in step 3, and copy the new key file off the
host. Keep the old one: the storage role still uses it.

> **Do not leave out `retired_files`.** The users' SMB password hashes and the
> directory's credentials are still sealed under the old key. Without the entry,
> `dfs config validate` answers OK and the node starts, but it can no longer open
> any of them. Nothing is lost: add the entry and restart the node.

### In the Docker Compose stack

The stack runs `dfs init` once, so a stack created before its config file named a
protocol key has no such file, and the `dittofs` service stops with
`the protocol key: keyprovider: read key file: open /data/state/protocol.key`.
These steps write a new key. If the stack had a protocol key and lost it, put your
copy of the file back instead: a new key does not open what the lost one sealed.

The passphrase is not kept in the volumes: compose takes it from your shell or `.env`
each time. If you created the stack with your own `COMPOSE_ENCRYPTION_PASSPHRASE`,
export it or put it in `.env` first, or the new key is written under the default one.
Then, from your clone, with the program of step 1, write the key under that
passphrase, which the first command reads as compose gives it to the stack (the last
line, after any image build log), put it in the state volume for the container's user,
and start again:

```bash
export DITTOFS_ENCRYPTION_PASSPHRASE="$(docker compose run --rm --no-deps -T \
  --entrypoint sh init -c 'printf "\n%s" "$DITTOFS_ENCRYPTION_PASSPHRASE"' </dev/null |
  tail -n 1)"
go run ~/dittofs-data/keygen/main.go /tmp/protocol.key &&
docker compose run --rm --no-deps -T --user 0 -v /tmp/protocol.key:/new.key:ro \
  --entrypoint sh init -c \
  'set -e; umask 077; cd /data/state; trap "rm -f protocol.key.new" EXIT
   cp /new.key protocol.key.new; chown 65532:65532 protocol.key.new
   ln protocol.key.new protocol.key' </dev/null &&
docker compose up -d
```

If the block stops at a file that exists, it has not changed that file:

- `panic: /tmp/protocol.key: file exists`: an earlier try left it. Delete it and run the
  block again. If that key reached the stack, the state volume has it.
- `ln: protocol.key: File exists`: the stack already has a protocol key. Run
  `docker compose up -d`.

If the node stops at `unwrap failed`, compose may not have had your passphrase. Export
`COMPOSE_ENCRYPTION_PASSPHRASE`, or put it in `.env`, and run `docker compose up -d`
before you touch any key:

- The node starts: the key in the stack is the right one. Keep it.
- It stops at `the protocol key: keyprovider: unwrap failed`: the storage key opens and
  this one does not, so the block wrote it without your passphrase. Move it aside,
  delete `/tmp/protocol.key`, and run the whole block again. Do not delete the moved
  file until the node is up and its users can sign in.

```bash
docker compose run --rm --no-deps -T --user 0 --entrypoint mv \
  init -n /data/state/protocol.key /data/state/protocol.key.unused </dev/null
```

Once the node is up, take the copy to keep from the state volume, because the file in
`/tmp` may be from a try that did not reach it:

```bash
docker compose cp dittofs:/data/state/protocol.key /tmp/protocol.key
```

Copy `/tmp/protocol.key` off the host, then delete it from `/tmp`.

## The state and runtime directories

The node keeps its log, and by default its metadata store, in a **state
directory**. It keeps its local socket in a **runtime directory**. The environment
chooses both; they are not keys.

| Directory | First of |
|-----------|----------|
| State | `$STATE_DIRECTORY` (set by systemd's `StateDirectory=`), `$XDG_STATE_HOME/dittofs`, `$HOME/.local/state/dittofs` |
| Runtime | `$RUNTIME_DIRECTORY` (set by systemd's `RuntimeDirectory=`), `$XDG_RUNTIME_DIR/dittofs`, a `run` directory inside the state directory, mode `0700` |

A systemd unit may set these variables as a colon-separated list; the first entry
is used. Two nodes on one host each get their own directories from their own units.

So a node you run as yourself, with nothing set, writes its metadata, its log and
`dfs.sock` under `~/.local/state/dittofs`.

An existing directory is checked before it is used, because whoever can write the
runtime directory could replace `dfs.sock` with their own socket:

| Directory | Refused when it is |
|-----------|--------------------|
| State | a symlink, owned by neither the node's user nor root, or writable by others |
| Runtime | a symlink, not owned by the node's user, or writable by its group or others |

Today only `dfs config validate` runs all of these checks. `dfs start` checks only
a runtime directory it creates itself.

## FoundationDB metadata

`metadata.backend: foundationdb` keeps the metadata, users, shares and settings in a
FoundationDB 7.3 cluster instead of a Badger directory. Only a `dfs` built with the
`foundationdb` tag can open it: the `-foundationdb` image and tarballs (see
[Installation](install.md#foundationdb-metadata)). Any other build refuses it and
names the tag.

```yaml
metadata:
  backend: foundationdb
  foundationdb:
    cluster_file: /etc/foundationdb/fdb.cluster
```

- `cluster_file` is required. An empty one is refused rather than falling back to
  the client's default cluster.
- The installation owns the whole cluster. Keys are written with no prefix, so the
  cluster must hold nothing else. Opening the store writes the node's clock-ceiling key
  before the start check reads the cluster, so a `cluster_file` that points at someone
  else's cluster by mistake is refused, but leaves that one key behind in it.
- A `metadata.badger` key beside `foundationdb` is refused, and the other way round.
- `tls.cert_file`, `tls.key_file` and `tls.ca_file` are named together or not at
  all. With them, every command that opens the store (`dfs init`, `dfs start` and
  `dfs reset-admin`) connects over TLS, and refuse a missing
  file by name before connecting. Without them, the client connects without TLS.
- Every command that opens the store waits up to 30 seconds to connect.

## The environment

Every key has an environment variable: `DITTOFS_`, then the key in upper case with
dots as underscores.

| Key | Variable |
|-----|----------|
| `logging.level` | `DITTOFS_LOGGING_LEVEL` |
| `logging.rotation.max_size` | `DITTOFS_LOGGING_ROTATION_MAX_SIZE` |
| `keys.protocol.local.file` | `DITTOFS_KEYS_PROTOCOL_LOCAL_FILE` |
| `journals` | `DITTOFS_JOURNALS` (comma-separated paths) |

```bash
DITTOFS_LOGGING_LEVEL=debug dfs start
```

Names are exact: a lower-case name is ignored. A `DITTOFS_` variable that is not a
key stops the start, unless it is one of these:

| Variable | Read by |
| --- | --- |
| `DITTOFS_CONFIG` | `dfs`, the config file's path when `--config` is not given |
| `DITTOFS_ENCRYPTION_PASSPHRASE` | `dfs`, the passphrase of every local key file |
| `DITTOFS_PASSWORD` | `dfsctl`, which a shell running both may export |
| `DITTOFS_OTLP_ENDPOINT` | `dfs start`, where to send traces; temporary, until tracing has a key of its own |
| `DITTOFS_<service>_PORT*`, `DITTOFS_<service>_SERVICE_*` | Kubernetes, which sets them for every Service in the pod's namespace whose name starts with `dittofs`. Ignored while the value looks like what Kubernetes sets (a `tcp://`, `udp://` or `sctp://` address, an IP, a port or a protocol name); refused otherwise |
| `DITTOFS_TEST_*`, `DITTOFS_E2E_*`, `DITTOFS_PREPUSH_*` and the other names the repository's development tools export | those tools; a key's own name wins over them |

A variable that was a key in an older version is refused, and the message names its
replacement. A refusal never prints a variable's value.

## Refusals

When `dfs` refuses the file or the environment, it prints every problem at once, so
you can fix them in one pass. Each line reads:

```text
<where>: <key>: <rule>[; <what to do>]
```

*Where* is the file's path or `environment`. For example, this file has four
mistakes:

```yaml
loging:
  level: info
adapters:
  smb:
    port: 1445
journals:
  - path: data/j1
api:
  listen:
    - localhost:8080
```

```console
$ dfs config validate --config /etc/dittofs/config.yaml
Error: /etc/dittofs/config.yaml: adapters.smb.port: a setting, not a host fact; set it through the management API
/etc/dittofs/config.yaml: api.listen: localhost:8080: the host is not an IP literal
/etc/dittofs/config.yaml: journals: data/j1 is not an absolute path
/etc/dittofs/config.yaml: loging.level: unknown key; did you mean logging.level?
```

A file from an older version gets one line per old key, naming what replaced it:

```text
/etc/dittofs/config.yaml: controlplane.port: no longer read; write api.listen
/etc/dittofs/config.yaml: database.type: no longer read; the metadata store is metadata.backend
/etc/dittofs/config.yaml: shutdown_timeout: no longer read; set adapters.<protocol>.drain_timeout through the management API
```

A refusal never prints the value of a variable, of a key that holds a credential, or
of an unknown key.

## The commands

Four `dfs config` commands read the same file `dfs start` would.

### `dfs config validate`

Checks the file and the host without starting anything, and creates no directory.
As a start does, it checks that both wrapping keys are named and are two different
keys, by the ID each key file records, without the passphrase. Beyond what a start
checks, it checks the roles, the journals, the API certificate off loopback, the
socket path and the two directories. So it can refuse a host that `dfs start` would
still run on. It unwraps no key and calls no key server, so a wrong passphrase is
refused only by `dfs start`. It also misses a few things a start refuses; see
[Not working as documented yet](#not-working-as-documented-yet).

```console
$ dfs config validate
Configuration file: /home/alice/.config/dittofs/config.yaml
Validation: OK
```

### `dfs config show`

Prints the file it read, the two directories and what chose them, the socket
path, and every key with its value and where the value came from: `file`, the
variable that set it, or `default`. It never prints a variable's value or a key
file's content. `--output json` prints the same as JSON. The output is a report,
not a config file you can load.

```console
$ dfs config show
file: /home/alice/.config/dittofs/config.yaml
directories:
  state:
    path: /home/alice/.local/state/dittofs
    source: HOME
  runtime:
    path: /home/alice/.local/state/dittofs/run
    source: HOME
socket:
  path: /home/alice/.local/state/dittofs/run/dfs.sock
  source: default
...
sources:
  journals: file
  logging.level: default
  metadata.badger.path: file
  node.id: file
...
```

### `dfs config schema`

Prints [the table above](#the-keys) as a JSON Schema, for editors that check YAML.
`--output <file>` writes it to a file, for example
`dfs config schema --output dittofs.schema.json`. The schema checks the file's
shape only: a file whose journals or keys come from variables fails its required
keys. `dfs config validate` is what decides whether a file is valid.

### `dfs config edit`

Opens the file in `$EDITOR`, else `$VISUAL`, else `vi`. It checks nothing; run
`dfs config validate` afterwards.

## The management API

Everything except the config file lives in the metadata store and is changed
through the management API: shares and their export policies, users, groups,
grants, netgroups, quotas, adapters, remote stores, namespaces and settings.
`dfs init` and `dfs reset-admin` are the only commands that write it on the host.
Most changes apply without a restart.

The API listens on `api.listen` and on the socket `api.socket` names. Off loopback
it serves TLS only, with `api.tls.cert_file` and `api.tls.key_file`. Two health
checks need no sign-in:

```console
$ curl http://127.0.0.1:8080/health/live
live
$ curl http://127.0.0.1:8080/health/ready
ready
```

Every other route under `/api/v1/`, apart from sign-in and token refresh, needs a
signed-in caller. The caller's role, `viewer`, `operator` or `admin`, decides what
it may do. `dfsctl` is the API's client; see the [CLI reference](cli.md).

### Settings

A setting is read and written by its scope and key:

```console
$ dfsctl setting set installation api.session_lifetime 8h
KEY                   VALUE  APPLIED
api.session_lifetime  "8h"

$ dfsctl setting get installation api.session_lifetime
KEY                   VALUE  APPLIED
api.session_lifetime  "8h"   0/1

$ dfsctl setting unset installation api.session_lifetime   # back to the default
```

`APPLIED` counts the nodes that have applied the value so far. A scope is
`installation`, `node:<id>`, `namespace:<id>`, `store:<id>` or `share:<name>`, but
most settings today exist at `installation` only, and a write at another scope is
refused. The exceptions are a remote store's and a namespace's keys
([Remote stores](#remote-stores)), an adapter's `port` and `enabled`, which a node
may override, a node's `connection_limit`, and a share's `journal_limit` and `atime`. A `get` of a key that has no value at that scope answers `404 not_found`; it does not
print the default.

A share's `journal_limit` caps the bytes the share holds in the node's journal, so
one busy share cannot fill it for the others. It takes a size; with no value the
share has no limit of its own, and only the journal's maximum bounds it. A change
reaches a share that is being served at once. A limit set below what the share
already holds refuses the share's new writes until reclaim brings it back under
the limit; reads and deletes go on.

```console
$ dfsctl setting set share:projects journal_limit 10GiB
$ dfsctl setting unset share:projects journal_limit   # no limit of its own again
```

A share's `atime` says when reading a file moves its access time. With `relative`,
the default and what Linux does, a read moves it only when it is not newer than the
file's modify or change time, or is a day old or more, so a file costs at most one
metadata write per change read back and one a day. The read does not wait for that
write: the new time is visible at once and stored within about 5 seconds, so a
crash can lose the last few seconds of access times, and no data. With `off` no read moves it. A
change takes effect at the next read. Setting the access time explicitly, as
`touch -a` does, works under both. Listing a directory or reading a symlink never
moves theirs.

```console
$ dfsctl setting set share:projects atime off
```

These settings exist today at the `installation` scope:

| Section | Keys | Who may write |
| --- | --- | --- |
| `api` | `session_lifetime` (default `12h`), `token_max_lifetime` (default a year) | `admin` |
| `audit` | `retention` (default 400 days, at least 90) | `admin` |
| `identity` | `id_range` (default `{"lo": 2000200000, "hi": 2147483647}`, the range a new uid or gid is allocated from, above SSSD's default ID-mapping span; principals created under an earlier range keep their numbers), `id_source` (default `{"source": "attributes"}`), `ntlm`, `netbios_name`, `keytab`, `directory_stale_grace`, `nfs4_domain` | `operator`; `ntlm` and `keytab` `admin` only |
| `identity.directory` | the directory record; see [Identity](identity.md) | `admin` |
| `open_state` | `lease`: the NFSv4 client lease, and the grace after a restart (default `90s`, whole seconds from `10s` to `1h`); a change takes effect when the node restarts, as clients read the lease only when they mount; `proposals_per_source`: the most NFSv4 clients one address may leave unconfirmed before another `EXCHANGE_ID` or `SETCLIENTID` from it is answered `NFS4ERR_DELAY` (default `16`, from `1` to `4096`), taken when the node restarts | `operator` |

The NFS and SMB adapters' settings (`adapters.nfs.*`, `adapters.smb.*`) are taken
too, through `dfsctl adapter set`. The SMB adapter answers no file operation on this
version yet. A set of a key the node does not declare is refused with `unknown_key`, which names
the closest key of its section, when that section exists:

```console
$ dfsctl adapter set nfs --setting prot=12049
Error: dfsctl adapter set: writing adapter nfs: 400 unknown_key: Bad Request: refused by the settings table: unknown key; did you mean adapters.nfs.port? (field adapters.nfs.prot)
```

### Remote stores

A remote store is an S3 bucket, on Amazon S3 or a service compatible with it, that
DittoFS keeps file data in. A store's settings say where the bucket is and how to
reach it; each namespace on the store adds the prefix its objects live under.

> **Not available yet on this version:** the node takes these keys and judges
> them, but it does not read or write the bucket yet. A store's credential is set
> at its create only: `dfsctl store set-credential` is refused with `unproven`
> until the node can check the new credential against the bucket.

#### Remote store keys

| Key | Scope | Class | Default | What it is |
| --- | --- | --- | --- | --- |
| `remote.endpoint` | remote store | live | required | the service's URL: `https://` and a host, with an optional port and path |
| `remote.credential` | remote store | live | required | the access key and secret, set as a secret, never as a setting ([below](#the-credential)) |
| `remote.region` | remote store | live | `us-east-1` | the region requests are signed for |
| `remote.trust_roots` | remote store | live | `""`, the system's roots | CA certificates the endpoint's certificate is verified against ([below](#trust-roots)) |
| `remote.bucket` | remote store | bound | required | the bucket every object of the store lives in |
| `remote.storage_class` | remote store | next write | `STANDARD` | the class every object is written in |
| `remote.block_target` | remote store | next write | `4MiB` | the data carried per block, from `1MiB` to `64MiB` |
| `remote.transforms` | remote store | next write, the encrypt stage bound | `[]` | the transform chain, one transform per stage, in stage order ([below](#transforms-and-the-material-provider)) |
| `remote.require` | remote store | next write | `[]` | configured transforms every body must carry |
| `remote.materials` | remote store | live | required | the material provider: a key file, or a KMIP key service |
| `remote.kmip_client_key` | remote store | live | none | the KMIP client key, set as a secret, never as a setting |
| `remote.escrowed` | remote store | live | none | the passed escrow checks of key-file master keys, written by `verify-escrow` only |
| `remote.prefix` | namespace | bound | required | the key prefix of the namespace's objects; ends in `/` |
| `remote.block_format_version` | namespace | next write | `1` | the block format version written |
| `encrypts` | namespace | bound | required | whether the namespace encrypts: must match whether its store's `remote.transforms` hold an encrypt-stage transform when it is created |

The class says when a change takes effect:

- **live** applies to the running store. A new `remote.endpoint` or a new credential
  must reach the same content, which the store's capability check proves; until
  the API runs that check, only the first value is accepted.
- **bound** cannot change once the store or namespace holds content. On this
  version only the value written at creation is accepted.
- **next write** applies to blocks written after the change; blocks already in the
  bucket keep theirs.

Every value is checked when it is written and again when the node starts, and a
value that breaks a rule is refused, naming the key and the rule. Nothing is
clamped or replaced by its default:

- `remote.endpoint` must be `https://` with a host, written in ASCII (a host with
  an international name is written in its `xn--` form). An `@` anywhere in it, written
  as is or as `%40` (user info such as `https://key:secret@host` has one), a `%` in the
  host such as an IPv6 zone (`[fe80::1%25eth0]`), an empty port (`https://host:/path`),
  a port not written as 1-65535, a query and a fragment are refused, so no credential rides in
  the URL. Plain `http://` is refused: the client speaks only HTTPS. A store saved
  earlier with an endpoint these rules now refuse fails at node start, naming the
  rule it breaks: recreate the store with an endpoint that passes.
- `remote.region` and `remote.storage_class` may be left unset for their default,
  but an explicit empty value is refused.
- `remote.storage_class` takes only a class whose objects can be read back without
  a restore: `STANDARD`, `REDUCED_REDUNDANCY`, `STANDARD_IA`, `ONEZONE_IA`,
  `INTELLIGENT_TIERING`, `GLACIER_IR` or `EXPRESS_ONEZONE`, spelt as S3 spells them.
  `GLACIER`, `DEEP_ARCHIVE` and any class not on the list are refused. When a store
  opens, the node logs `remote store opened` with the class and its
  `failure_domain`: `one zone` for `ONEZONE_IA` and `EXPRESS_ONEZONE`, whose objects
  live in a single availability zone and are lost with it, and
  `as the service documents` for the others.
- `remote.block_target` outside `1MiB` to `64MiB` is refused.
- `remote.prefix` must end in `/`, so one namespace's keys never run into
  another's (`ns/` beside `ns2/`), and must be valid UTF-8 with no control
  characters.
- `remote.block_format_version` takes only a version this binary's codec writes,
  which is `1` today.
- `encrypts` is stated when the namespace is created and never changes. It must
  be `true` on a store whose `remote.transforms` hold `aes-gcm` (or another
  encryption transform), and `false` otherwise. A namespace created without it
  is refused as `required`, naming `encrypts`; one created with the other value
  is refused as `invalid`, naming `spec.settings.encrypts`. Once the
  node reads blocks from the remote store, which it does not yet, a namespace
  that encrypts will refuse any block written without encryption.
  Namespaces made before the key existed are given it when the node starts,
  from their store's chain.

No key sets how many connections the client opens to the service, and no key turns
off certificate verification.

For example, a store on a service at `s3.example.com`, then a namespace on it:

```console
$ dfsctl store create \
    --setting remote.endpoint=https://s3.example.com \
    --setting remote.bucket=dittofs-data \
    --setting 'remote.materials={"key_file":"/etc/dittofs/master.key"}' \
    --setting remote.region=eu-west-1 \
    --credential-file s3-credential.json
$ dfsctl namespace create --store <store-id> --setting remote.prefix=builds/ --encrypts=false
```

On a store whose chain encrypts, the namespace says so:

```console
$ dfsctl store create \
    --setting remote.endpoint=https://s3.example.com \
    --setting remote.bucket=dittofs-vault \
    --setting 'remote.materials={"key_file":"/etc/dittofs/master.key"}' \
    --setting 'remote.transforms=[{"name":"aes-gcm"}]' \
    --credential-file s3-credential.json
$ dfsctl namespace create --store <store-id> --setting remote.prefix=vault/ --encrypts
```

#### Transforms and the material provider

`remote.transforms` lists the transforms each block's chunks pass through, each a
registered name and its own settings: `zstd` or `lz4` to compress, `aes-gcm` to
encrypt. The list is checked by building the chain, so a name nothing registers, a
misspelt setting (`levle`), two transforms of one stage or a list out of stage order
(compression before encryption) is refused when it is written, naming
`remote.transforms`. The default compresses and encrypts nothing. A compressor beside
`aes-gcm` must say `"with_encryption": "accept"`, since compressed sizes can leak
content to a writer who places data beside it:

```console
$ dfsctl store update <store-id> --setting 'remote.transforms=[{"name":"aes-gcm"}]'
$ dfsctl store update <store-id> \
    --setting 'remote.transforms=[{"name":"zstd","settings":{"level":3,"with_encryption":"accept"}},{"name":"aes-gcm"}]'
```

A change to the chain governs blocks written from then on, except the encrypt stage:
adding `aes-gcm` to a store, or removing it, is refused `409 bound_setting` while any
namespace names the store. Replacing it by another transform of the encrypt stage is
accepted.

`remote.require` names configured transforms every body read back must carry, so a
body planted without them is refused as malformed. A name not registered, or not in
`remote.transforms`, is refused naming `remote.require`; so is a compressor, which
leaves out the chunks it cannot shrink:

```console
$ dfsctl store update <store-id> --setting 'remote.require=["aes-gcm"]'
```

`remote.materials` is required on every store, whether or not it encrypts: it names
the master key every namespace key is wrapped under, by reference only. Either a key
file, whose passphrase is `DITTOFS_ENCRYPTION_PASSPHRASE`, with the retired files
whose keys still unwrap what they wrapped:

```json
{"key_file": "/etc/dittofs/master.key", "retired_files": ["/etc/dittofs/master-2025.key"]}
```

or a KMIP key service, its client key set apart as `remote.kmip_client_key`:

```json
{"kmip": {"endpoint": "kms.example:5696", "server_name": "kms.example", "key": "dittofs-master",
          "client_cert": "/etc/dittofs/kmip-client.pem", "server_ca": "/etc/dittofs/kmip-ca.pem",
          "timeout": "5s"}}
```

```console
$ dfsctl store update <store-id> --setting 'remote.materials={"kmip":{"endpoint":"kms.example:5696","key":"dittofs-master","client_cert":"/etc/dittofs/kmip-client.pem","server_ca":"/etc/dittofs/kmip-ca.pem"}}'
$ dfsctl setting set store:<store-id> remote.kmip_client_key "$(cat kmip-client.key)"
```

Both a key file and a key service, or neither, is refused, and so is a key service
missing its key name or either certificate path. The node reads no file when it judges
the setting. Once set, the master key, the key file or the KMIP key's name, changes
only through the store's `rotate-master-key`; a write that changes it is refused,
naming that route. The client certificate and timeout can change; the endpoint,
server name and server CA say where the key service is, and only an admin may change
them (an operator gets `403 forbidden`). A
retired file can be added at any time, and removed only once no key record of the
store names its master key; a path that names no file can always be removed. The
setting is written through `PATCH /api/v1/stores/{id}` (`dfsctl store update`), never
the generic setting route. A store created before this key existed holds none and is
refused until you state it there, which is taken as its first value.

`remote.escrowed` records each key file whose off-host copy has passed its escrow
check. Only `verify-escrow` writes it; a store's create, `PATCH` or the setting route
carrying it is refused.

#### The credential

The credential is one JSON object holding the access key ID and the secret access
key, under exactly these two names:

```json
{"access_key_id": "EXAMPLEACCESSKEYID", "secret_access_key": "example-secret-access-key"}
```

Put it in a file only you can read and pass the file with `--credential-file`, to
`dfsctl store create` or to `dfsctl store set-credential <id>`. The server seals it
as a secret; the store's `remote.credential` setting holds only a reference to it,
and no answer, audit record or log line holds the key or the secret. On this
version `set-credential` is refused `409 unproven`, since a credential set there
must first pass the store's capability check, which the API does not run yet.

A value that is not this object is refused when it is written, with `400 invalid`
on the credential. The node will check it again when it builds the store's client,
which this version does not do yet. The names are matched exactly, in lower case; each must
appear once with a non-empty string of valid UTF-8 and no control character, such
as a trailing newline; and nothing but whitespace may follow the object. So `KEY:SECRET`, a third field such
as a session token, `"Access_Key_Id"` or an empty secret are all refused. The
refusal names the field that is missing, empty or repeated, and never prints the
value.

#### Trust roots

The client connects to the endpoint over HTTPS only and always verifies the
service's certificate; no key skips that check. `remote.trust_roots` is how you
reach an endpoint whose certificate comes from a CA your system does not trust.
Set it for:

- a private or company CA;
- an on-premises S3 service, such as MinIO or Ceph, behind such a CA;
- a test endpoint with a self-signed certificate, such as LocalStack when it
  serves its own.

Leave it unset, or set it to `""`, to use the system's roots, which is what
Amazon S3 and most hosted services need.

The value is a PEM bundle of `CERTIFICATE` blocks, and it **replaces** the
system's roots for that store; it does not add to them. So it must hold every CA
the endpoint's certificate chain needs: a store on a private CA, set this way,
cannot reach a service whose certificate a public CA signed.

For example, for a service whose certificate your company's CA signed, with the CA
in `company-ca.pem`:

```console
$ cat company-ca.pem
-----BEGIN CERTIFICATE-----
MIIBszCCAVmgAwIBAgIUJ3m0o6c1i0f9V0aJ2pbq9dF8Q0kwCgYIKoZIzj0EAwIw
...
-----END CERTIFICATE-----
$ dfsctl store create \
    --setting remote.endpoint=https://minio.internal.example:9000 \
    --setting remote.bucket=dittofs-data \
    --setting 'remote.materials={"key_file":"/etc/dittofs/master.key"}' \
    --setting "remote.trust_roots=$(cat company-ca.pem)" \
    --credential-file s3-credential.json
```

In a request body the bundle is a JSON string, its line breaks written `\n`:

```json
{"spec": {"settings": {
  "remote.endpoint": "https://minio.internal.example:9000",
  "remote.bucket": "dittofs-data",
  "remote.materials": {"key_file": "/etc/dittofs/master.key"},
  "remote.trust_roots": "-----BEGIN CERTIFICATE-----\nMIIBszCCAVmgAwIBAgIU...\n-----END CERTIFICATE-----\n"
}}}
```

LocalStack on your own machine serves a public certificate for
`localhost.localstack.cloud` when it can download one, and a self-signed one when it
cannot. In the second case, save the certificate it serves and trust that one
certificate:

```console
$ openssl s_client -connect localhost.localstack.cloud:4566 \
    -servername localhost.localstack.cloud </dev/null 2>/dev/null \
    | openssl x509 > localstack.pem
$ dfsctl store create \
    --setting remote.endpoint=https://localhost.localstack.cloud:4566 \
    --setting remote.bucket=test-bucket \
    --setting 'remote.materials={"key_file":"/etc/dittofs/master.key"}' \
    --setting "remote.trust_roots=$(cat localstack.pem)" \
    --credential-file localstack-credential.json
```

LocalStack accepts any credential, so `localstack-credential.json` can hold
`{"access_key_id": "test", "secret_access_key": "test"}`. Its certificate can change
when the container is recreated; save it again then.

Each block of the bundle must be a `CERTIFICATE` that parses, and only whitespace
may sit between and around the blocks. A value with no certificate, a block of
another type (a private key, say), a corrupted block or stray text is refused when
it is written and again when the node starts, naming the block's position, for
example `trust_roots: block 2 is not a well-formed PEM block`. A malformed CA is
caught there, not later as connections that fail.

## The provisioning file

A provisioning file declares records the management API would otherwise create:
settings, remote stores, namespaces, users, groups, shares, grants and quotas. A
server or a test then starts in a known state without a script of API calls, and
the file can be kept under version control. Name it with `provisioning.file` in the
config file:

```yaml
provisioning:
  file: /etc/dittofs/provisioning.yaml
```

This file declares a remote store, a namespace on it, a user, a share in the
namespace, the user's grant on the share, and an installation setting:

<!-- provisioning-example -->
```yaml
source: site
revision: 1
settings:
  open_state.lease: 20s
stores:
  main:
    credential: {env: STORE_CREDENTIAL}
    settings:
      remote.endpoint: https://s3.example.com
      remote.bucket: dittofs-data
      remote.materials: {key_file: /etc/dittofs/master.key}
namespaces:
  data:
    store: main
    settings:
      remote.prefix: data/
      encrypts: false
users:
  alice: {}
shares:
  photos:
    namespace: data
    path: /photos
    export_policy:
      flavors: [sys]
      clients: [{cidr: 10.0.0.0/8, access: read-write}]
grants:
  photos:
    - user: alice
      access: read-write
```

Each kind is a map keyed by the record's name in the file: a user's, group's or
share's own name, and for a store or a namespace a name the file gives it. Grants
and quotas are a list under their share's name, each item naming its principal with
`user` or `group`, since a user and a group may share a name; a share's own quota is
its item's `quota`. An item takes the fields the API's create takes, and refers to
another item by that name, never by an ID: the namespace names its store `main`,
the share its namespace `data`, the grant its share `photos` and its user `alice`.
Settings sit under the scope they are written at, by their whole key.

Declaring a store writes its record; see [Remote stores](#remote-stores) for what
the node does with it on this version.

**Declare every record the file refers to.** The node resolves each name when it
applies the file. A name that resolves to no record the store holds or the file
declares refuses the whole file, naming the missing record. So a file that refers
to a record it does not declare, such as a user created through the API, is
refused once an API call deletes or renames that record.

**Secrets are named, never written.** A store's credential is named with `env`, an
environment variable of the `dfs start` process, or `file`, a file on the host,
holding the JSON `{"access_key_id": ..., "secret_access_key": ...}`. Applying the
file seals the value into the store as `dfsctl store create` does; the file itself
holds no value. A value written into the file is refused.

### Applying and reloading

The node applies the file at every start, before it reads its records. Reload it
with:

```console
$ dfsctl node reload-provisioning <node-id>
```

Only an `admin` can start a reload, which runs as an operation; `kill -HUP` to the
`dfs start` process reloads too. The node does not watch the file, so an edit
applies only at the next reload or start.

Applying is a merge: a declared record that is absent is created, one that differs
is replaced, and records the file never declared are left alone. The whole file
is checked first, and a file with one bad item is refused whole:

- at start, the node refuses to start, the error naming the item and the reason;
- on a reload, every record stays as it was, `/api/v1/health` shows
  `provisioning_refused` naming the item until a file applies, and a reload
  through `dfsctl` fails its operation with the same.

A change the API would refuse refuses the file the same way: a bound setting
changed once its store or namespace holds content, for instance.

### Source and revision

`source` names the file, and stays the same across edits. `revision` is a positive
number: **raise it with every edit.** The node refuses:

- a revision below the one it last applied (`stale`), so a node restarted with an
  older copy never reverts a newer edit;
- the revision it last applied with other content (`same_revision`).

Every record the file writes is marked managed by its source, and `GET` on it shows
`"managed": {"source": "site", "revision": 1}`. The API refuses to change or delete
a managed record, answering `409 managed` and naming the source: change the file
and reload. Operations the API allows still run on a managed record, since they
write what the system records rather than what the file declares: `dfsctl share
quiesce` and `resume`, for example. A file that declares such a field, a `status`,
is refused.

A field that is set only when a record is created, such as a share's `namespace`
or `case_sensitivity`, is not changed by a later file. A file that states it
otherwise applies the rest and shows `provisioning_refused` naming the field and
both values, until the file is brought back in line. A share's `export_policy` and
`root` are read only when the share is created too, but are not reported: change
them afterwards through the API, whose export-policy resource a managed share keeps
open.

### Removing a record

A record taken out of the file stays, and is no longer managed, so the API can
change it again. With `prune: true` in the file it is deleted instead, as its API
delete would: a share's removal runs as an operation, and `prune_snapshots`,
`refuse` (the default), `delete` or `detach`, says what happens to its snapshots.
A delete the API refuses leaves the record managed; it does not refuse the file.
A namespace pruned in the same reload as its last share stays until that share's
removal ends, and goes on a later reload, its store on the one after. A file that
drops a record and declares another under the same name in one revision is
refused: drop it in one revision, declare the new one in the next.
