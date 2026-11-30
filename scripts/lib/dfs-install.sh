# shellcheck shell=sh
# dfs-install.sh: the launcher helpers the docker-compose.yml one-shots and
# the demo script source. POSIX sh, no set -e: every function answers its
# caller through its own return value, so the one-shot that completes with a
# failure is compose's to report. Each body runs in a subshell, so the umask
# and the locals a function sets never leak into the script sourcing it.
#
# dfs_install_pair <cert> <key> <host>
#   Generates a self-signed pair the API serves, nothing else. The trust is
#   handed to clients once, as the certificate itself (a client that copied
#   it never asks again); a regenerated pair would strand every client that
#   already trusts the old certificate, so an existing pair is never touched
#   and a half pair is refused rather than silently replaced.
# dfs_install_init <marker> <password-file> <config>
#   Runs dfs init once, behind the launcher's own marker: the marker is
#   written only after dfs init exits 0, and its presence means dfs is never
#   run again.

# dfs_install_pair: both files present means the pair already served the API
# and nothing may rotate it. One file present means the volume lost half the
# pair, which the operator must see rather than have covered with a fresh
# key no client trusts and no identity matches.
dfs_install_pair() (
    cert=$1
    key=$2
    host=$3
    if [ -f "$cert" ] && [ -f "$key" ]; then
        return 0
    fi
    if [ -f "$cert" ] || [ -f "$key" ]; then
        echo "dfs-install: half pair: only one of $cert and $key exists" >&2
        return 1
    fi
    mkdir -p "$(dirname "$cert")" "$(dirname "$key")" || return 1
    umask 077
    # decision: trust in the stack is pinned by handing a client the
    # certificate itself (--cacert), never by a flag that turns verification
    # off, so the pair needs no CA and the name to answer is the one the
    # client resolves: the service name inside the network and localhost
    # outside it.
    openssl req -x509 -newkey rsa:2048 -sha256 -days 3650 -nodes \
        -keyout "$key" -out "$cert" -subj "/CN=$host" \
        -addext "subjectAltName=DNS:$host,DNS:localhost" || return 1
    chmod 600 "$key"
    chmod 644 "$cert"
)

# dfs_install_init: the marker is the launcher's own record, the file dfs
# itself never reads. dfs init is resumable, so a run that fails writes no
# marker and the next one picks up; a marker that survived while the
# installation vanished means the marker volume lives on another mount than
# the store, and the helper says so instead of re-initialising behind the
# operator's back.
dfs_install_init() (
    marker=$1
    password_file=$2
    config=$3
    out=$(mktemp) || return 1
    # decision: the marker present skips dfs entirely, never merely calls it
    # again: the installation it names is the one the operator was told
    # exists, and a store that was rebuilt while the marker survived would
    # otherwise be re-initialised behind its own back.
    if [ -f "$marker" ]; then
        rm -f "$out"
        return 0
    fi
    if "${DFS:-dfs}" init --config "$config" \
        --admin-password-file "$password_file" >"$out" 2>&1; then
        rm -f "$out"
        : > "$marker" || return 1
        return 0
    fi
    # The finished sentinel is the refusal's whole phrase, not the word
    # pair of its tail: a resuming init logs "install: journal already
    # initialised" at info for every journal it already wrote, and a log to
    # stdout would otherwise turn any failing resume into a false
    # marker-lost report that hides the real error.
    if grep -q "the installation is already initialised" "$out"; then
        rm -f "$out"
        echo "dfs-install: installation exists, marker missing" >&2
        return 1
    fi
    cat "$out" >&2
    rm -f "$out"
    return 1
)
