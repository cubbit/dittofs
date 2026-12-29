# Getting Started

This guide takes you from nothing to a running DittoFS node that you manage with
`dfsctl`, with a share mounted over NFS. It works on macOS or Linux and keeps the node's
data under your home directory. Only the mount needs root. Follow it top to bottom.

> **What this version serves.** It serves NFS once its adapter is enabled, which
> [step 8](#once-shares-can-be-created) does. SMB serves no file operation yet, and
> nothing is copied to the remote store: file content stays in the node's journal.

> ⚠️ **Experimental, pre-1.0.** Not production ready, no security audit. Don't use it
> for data you can't afford to lose. See the [FAQ](faq.md) for known limitations.

DittoFS has two programs:

| Program | What it does |
|---------|--------------|
| `dfs` | The server. `dfs init` creates an installation once; `dfs start` runs it. |
| `dfsctl` | The client. It talks to a running node's management API to manage users, shares and settings. |

## 1. Build from source

This guide describes the new node (v2), first released as the release candidate
`v1.0.0-rc1`. Homebrew, the install script, the package repositories and the Docker
image's `latest` tag still install v0.37.0, which works differently. So build both
programs from the `develop` branch, or install the release candidate from the
[releases page](https://github.com/cubbit/dittofs/releases) and go to
[step 2](#2-write-the-config-file).
You need [Go](https://go.dev/dl/) 1.26 or later and `git`.

```bash
cd ~
git clone --depth 1 --branch develop https://github.com/cubbit/dittofs.git
cd dittofs
go build -o dfs ./cmd/dfs
go build -o dfsctl ./cmd/dfsctl
export PATH="$PWD:$PATH"     # so the steps below can run dfs and dfsctl
```

Check that both run. Each prints its version, `dev` for a build from source:

```bash
dfs version
dfsctl version
```

## 2. Write the config file

`dfs` reads its config from `~/.config/dittofs/config.yaml`. This one keeps the
node's data under `~/dittofs-data`, apart from the clone in `~/dittofs`. Copy the
whole block: the shell fills in your home directory and a new node ID.

```bash
mkdir -p ~/.config/dittofs ~/dittofs-data/journal
cat > ~/.config/dittofs/config.yaml <<EOF
node:
  id: $(uuidgen | tr 'A-Z' 'a-z')
metadata:
  badger:
    path: $HOME/dittofs-data/metadata
journals:
  - path: $HOME/dittofs-data/journal
    streams: 2      # a small journal for a first try; leave it out for real use
keys:
  storage:
    kind: local
    local:
      file: $HOME/dittofs-data/storage.key
  protocol:
    kind: local
    local:
      file: $HOME/dittofs-data/protocol.key
EOF
```

What each part is for:

| Key | Meaning |
|-----|---------|
| `node.id` | A UUID that names this node. Generate it once and never change it. |
| `metadata.badger.path` | Where the node keeps file metadata, users, shares and settings. |
| `journals` | Where the node keeps file content. The directory must exist before `dfs init`. `streams: 2` makes the first start prepare fewer spare segments; without it the journal uses its default of 16 streams. |
| `keys.storage` | A key file that protects the `admin` password's hash and the API's signing key. `dfs init` creates it. |
| `keys.protocol` | A second key file, which protects the users' SMB password hashes and the directory's credentials. `dfs init` creates it. The two must be different keys. |

Paths must be absolute: `~` is not expanded inside the file, which is why the
block above lets the shell write `$HOME` out. If your shell sets `XDG_CONFIG_HOME`,
`dfs` looks in `$XDG_CONFIG_HOME/dittofs/config.yaml` instead, so write the file
there. Likewise, with `XDG_STATE_HOME` set, the log below is under
`$XDG_STATE_HOME/dittofs`, and `dfsctl` keeps its session under
`$XDG_CONFIG_HOME/dfsctl`. No `uuidgen`? On Linux use
`cat /proc/sys/kernel/random/uuid`. Every key is in
[Configuration](configuration.md).

## 3. Create the installation

`dfs init` creates the metadata store, prepares the journal, writes the two
key files and creates the `admin` account. It needs a passphrase, which protects both
key files. `dfs start` needs the same passphrase every time it runs.

```bash
export DITTOFS_ENCRYPTION_PASSPHRASE='correct horse battery staple'   # pick your own
dfs init
```

```console
created the storage key file /home/alice/dittofs-data/storage.key
Copy it off this host now and keep its passphrase: losing either loses the data, and nothing recovers it.
created the protocol key file /home/alice/dittofs-data/protocol.key
Copy it off this host now and keep its passphrase: losing either loses every secret sealed under it, and nothing recovers it.
The administrator "admin"'s generated password, shown once; it must be changed at the first sign-in:
ueDzOVgh8ObDp0kAxMJc-UsgMX3K_cfL
```

Copy the password now: it is printed only here, never to the log. Take the
warnings seriously too. The key files and the passphrase together unlock the
node's secrets. Lose the passphrase or a key file and the node does not start again.

You can choose the first password yourself instead, with
`--admin-password-file` or `--admin-password-env`. See
[`dfs init`](cli.md#dfs-init).

## 4. Start the node

Run `dfs start` in the same terminal, so it sees the passphrase:

```bash
dfs start
```

It runs in the foreground and prints nothing to the terminal. It writes its log to
`~/.local/state/dittofs/dittofs.log`. Leave it running and open a second terminal.
The node answers `starting`, then `ready`. The first start prepares the journal's spare
segments, about 1.9 GB of disk with this config and 9.4 GB without `streams: 2`, and
client writes wait until enough of them are ready. A later start reads the journal back,
and `dfsctl` is refused until then. Each can take minutes on a slow disk. How many
segments it prepares is set by the journal's
[`streams` and `spare_target`](configuration.md#the-keys). Wait for `ready`:

```console
$ curl http://127.0.0.1:8080/health/ready
ready
```

The node listens on these addresses:

| Address | What it serves | Config key |
|---------|----------------|------------|
| `127.0.0.1:8080` | Management API and health checks | `api.listen` |
| `dfs.sock` in the runtime directory (`dfs config show` prints the path) | Management API, local socket | `api.socket` |
| `127.0.0.1:9090` | Prometheus metrics | `metrics.listen` |

## 5. Sign in and change the password

In the second terminal, make `dfsctl` available again and sign in as `admin` with
the password `dfs init` printed:

```bash
cd ~/dittofs && export PATH="$PWD:$PATH"     # the clone from step 1
dfsctl login --server http://127.0.0.1:8080 --username admin
```

```console
password:
Logged in to http://127.0.0.1:8080 as admin (context default)
The password must be changed before any other call: run 'dfsctl password change'
```

Write `127.0.0.1`, not `localhost`: `dfsctl` sends a password over plain `http`
only to a loopback IP address.

A generated password must be changed before anything else works:

```console
$ dfsctl password change
current password:
new password:
new password again:
Password changed
```

`dfsctl` keeps the session in `~/.config/dfsctl/config.json`, so later commands
need no password.

## 6. Check the node and create a user

```console
$ dfsctl status
READY  CONDITION  SCOPE  SUBJECT  CAUSE  DETAIL
ready

$ dfsctl node list
ID                                    ADDRESS         BINARY  DOMAIN  LAPSED
0ab994b4-617e-40d4-a181-f46f66728314  127.0.0.1:8080                  no
```

Create a user for yourself. NFS identifies a client user by its numeric user ID,
so give the user the same ID you have on the machine you will mount from
(`id -u` prints it):

```console
$ dfsctl user create alice --uid "$(id -u)"
NAME   ID                                    UID   ROLE  EMAIL  DISABLED
alice  c763989b-76b9-4204-ac7e-a7e2a066d128  1000               no
```

<a id="5-stores-and-namespaces"></a>
<a id="7-where-you-stop-today"></a>

## 7. Create a store and a namespace

A share keeps its files in a **namespace**, and a namespace lives on a **remote
store**, an S3 bucket. Create the store, with the bucket's endpoint, its
name and its access key in a file
([the credential](configuration.md#the-credential)), then a namespace on it. The
node does not read or write the bucket yet, so the endpoint is never dialled:

```console
$ dfsctl store create \
    --setting remote.endpoint=https://s3.example.com \
    --setting remote.bucket=dittofs-data \
    --setting 'remote.materials={"key_file":"/etc/dittofs/master.key"}' \
    --credential-file s3-credential.json
ID                                    ENDPOINT                CREDENTIAL                               SETTINGS
a657a552-ee39-4455-9d20-1455ea309791  https://s3.example.com  cdb0c685-b97d-4f7b-92d7-ddadc408f65b v1  remote.bucket,remote.endpoint,remote.materials

$ dfsctl namespace create --store a657a552-ee39-4455-9d20-1455ea309791 --setting remote.prefix=archive/ --encrypts=false
ID                                    STORE                                 SETTINGS
66a58d28-15e8-43f1-95c2-a0403c34e293  a657a552-ee39-4455-9d20-1455ea309791  encrypts,remote.prefix
```

`remote.materials` is required on every store: it names the master key file that
namespace keys are wrapped under. The namespace above does not encrypt, so that file is
not read and need not exist. To read about stores and namespaces, see
[Choosing stores](choosing-stores.md).

<a id="once-shares-can-be-created"></a>

## 8. Create a share and mount it

Create a share named `archive` in that namespace, with the namespace ID the step above
printed. Open it to every client address, and make `alice` the owner of its top
directory, so she can create files in it:

```bash
dfsctl share create archive --path /archive \
  --namespace 66a58d28-15e8-43f1-95c2-a0403c34e293 \
  --flavor sys --client 0.0.0.0/0=read-write --client ::/0=read-write --owner alice
```

A new share admits nobody until a grant names them. Give `alice` read-write access, and
everyone read access, since the kernel mounts as root, which holds no account. The ID
below stands for everyone:

```bash
dfsctl grant set archive --user alice --access read-write
dfsctl grant set archive --principal-id 00000000-0000-0000-0000-000000000003 --access read
```

Turn on NFS:

```bash
dfsctl adapter set nfs --enabled
```

Mount the share. The NFS port is `12049` by default, so the mount names it:

```bash
# Linux (install nfs-common or nfs-utils first)
sudo mkdir -p /mnt/archive
sudo mount -t nfs -o vers=3,tcp,port=12049,mountport=12049,nolock 127.0.0.1:/archive /mnt/archive

# macOS
mkdir -p /tmp/archive
sudo mount -t nfs -o tcp,port=12049,mountport=12049,resvport,locallocks 127.0.0.1:/archive /tmp/archive
```

Instead of the `mount` line, you can let `dfsctl` build the command and run it for you:

```bash
dfsctl share mount archive /mnt/archive --protocol nfs
```

Write a file and read it back, as the user whose ID you gave `alice` (on macOS, under
`/tmp/archive`):

```console
$ echo hello > /mnt/archive/hello.txt
$ cat /mnt/archive/hello.txt
hello
```

The [NFS guide](nfs.md) covers the NFS versions, locks and the other mount options.

**SMB does not mount yet on this version.** These commands are for when it does. SMB always
needs a password, and the SMB port is `12445` by default. The node stores the password's
NT hash under the protocol key (see [Encryption](encryption.md#local-key-files)):

```bash
dfsctl user set-password alice              # prompts for the password
dfsctl share mount archive /mnt/archive --protocol smb --username alice
```

Connecting from Windows? See [Windows clients](windows.md).

## 9. Stop and clean up

In the second terminal, unmount the share and sign out while the node still runs (on
macOS the mount is `/tmp/archive`):

```bash
sudo umount /mnt/archive
dfsctl logout
```

Then press **Ctrl+C** in the first terminal. The node stops cleanly and logs
`dfs: stopped`. To start it again later, export the same passphrase and run
`dfs start`.

To remove everything this guide created:

```bash
rm -rf ~/dittofs-data ~/.config/dittofs ~/.local/state/dittofs ~/.config/dfsctl
rm -rf ~/dittofs     # the clone and the binaries, if you are done with them
```

## Next steps

- [Configuration](configuration.md): every config key, with defaults.
- [CLI reference](cli.md): every `dfs` and `dfsctl` command.
- [Installation](install.md): packages, Docker, systemd, uninstalling.
- [Troubleshooting](troubleshooting.md): when something refuses to work.
- [Security](security.md): before you expose the node beyond your own machine.
