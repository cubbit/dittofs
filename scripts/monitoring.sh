#!/usr/bin/env bash
# monitoring.sh - Start and stop a local monitoring stack (LGTM: Loki,
# Grafana, Tempo, Mimir/Prometheus) plus a node exporter, for dev and bench
# machines. One command, idempotent, no manual import step.
#
# Usage:
#   scripts/monitoring.sh start            bring the stack up (no-op if up)
#   scripts/monitoring.sh stop [--purge]   tear it down (--purge wipes data)
#   scripts/monitoring.sh status           show containers, Grafana URL, OTLP endpoint and metrics target
#
#   Ports: MONITORING_GRAFANA_PORT (default 3000),
#          MONITORING_NODE_EXPORTER_PORT (default 9100),
#          MONITORING_OTLP_HTTP_PORT (default 4318),
#          MONITORING_OTLP_GRPC_PORT (default 4317),
#          MONITORING_NODE_METRICS_PORT (default 9090), the node's loopback
#          metrics listener the host-side collector scrapes; it is an
#          outbound scrape target, not a published port.
#   Guard: MONITORING_LOOPBACK_GUARD (default on). On netavark and on Docker
#          before 28.3.3 the published loopback ports are reachable from
#          off-loopback, so start adds a raw-table rule that drops such
#          traffic and stop removes it. That needs root or passwordless sudo
#          for iptables; set off to keep the old warning and add the rule
#          yourself (docs/internals/contributing.md).
#   Data:  MONITORING_DATA_DIR (default: the dittofs-monitoring-data volume,
#          wherever the container runtime puts it — set it to keep the
#          stack's time series off the disk under benchmark).
#
#   Runtime: detected. A real, rootful Docker daemon if one answers; else
#   rootful podman — directly when run as root (sudo), or through
#   /run/podman/podman.sock when your user can write to it.
#   MONITORING_RUNTIME=docker|podman overrides the detection. Rootless
#   engines are refused: they would show a user namespace, not the host.
#
#   Grafana listens on 127.0.0.1 only; on a remote host reach it with
#   ssh -L 3000:localhost:3000 <host>. The OTLP receivers (HTTP 4318, gRPC
#   4317) listen on 127.0.0.1 too, and take no authentication: any local
#   process can push traces, metrics or logs. The node exports over OTLP/HTTP,
#   so DITTOFS_OTLP_ENDPOINT=http://127.0.0.1:4318 is the value to use. A
#   host-side OTel collector scrapes the node's own metrics listener on
#   127.0.0.1:9090 and sends them to the same stack's Prometheus; it listens
#   on no port. To serve several nodes from one stack, set
#   MONITORING_NODE_METRICS_TARGETS to a comma-separated list of
#   name=host:port entries (e.g. host1=10.0.0.1:9090,host2=10.0.0.2:9090;
#   the name is the Instance the dashboards select on and defaults to the
#   host part), and MONITORING_NODE_EXPORTER_TARGETS the same way. Name each
#   target after that node's host name: a node stamps its spans with
#   service.instance.id = its host name, and Journal Traces filters on it.
#   A random admin password is printed once on first start and
#   stored, mode 600, in the state directory.
#
# Docs: docs/internals/contributing.md, "Local monitoring stack".

set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MONITORING_DIR="$REPO/scripts/monitoring"
RUNTIME=""   # set by detect_runtime
PODMAN_SOCKET="/run/podman/podman.sock"
GRAFANA_PORT="${MONITORING_GRAFANA_PORT:-3000}"
NODE_EXPORTER_PORT="${MONITORING_NODE_EXPORTER_PORT:-9100}"
OTLP_HTTP_PORT="${MONITORING_OTLP_HTTP_PORT:-4318}"
OTLP_GRPC_PORT="${MONITORING_OTLP_GRPC_PORT:-4317}"
# The ports the container listens on; the host ports above map onto these.
GRAFANA_CONTAINER_PORT=3000
OTLP_HTTP_CONTAINER_PORT=4318
OTLP_GRPC_CONTAINER_PORT=4317
METRICS_PORT="${MONITORING_NODE_METRICS_PORT:-9090}"
# on: install the raw-table guard when the runtime needs one. off: keep the
# warning and leave the rule to the operator.
LOOPBACK_GUARD="${MONITORING_LOOPBACK_GUARD:-}"
# Set by check_loopback_guard: installed, off or not-needed. Recorded in the
# lgtm container label and a state file so a later stop or status need not
# guess; an already-running stack cannot have its label rewritten.
GUARD_STATE=""
# Comma-separated "name=host:port" lists. Empty means the one local target
# named after this host, which is what every dashboard's Instance selector
# shows. MONITORING_NODE_EXPORTER_TARGETS' default address is the bridge
# gateway, known only once the network exists.
METRICS_TARGETS_SPEC="${MONITORING_NODE_METRICS_TARGETS:-}"
EXPORTER_TARGETS_SPEC="${MONITORING_NODE_EXPORTER_TARGETS:-}"
# Set to keep the stack's time series off the disk under test: the default
# named volume lives wherever the Docker daemon puts it (often the bench disk).
DATA_DIR="${MONITORING_DATA_DIR:-}"
# Set by resolve_state, once the runtime is known. Under sudo the state is the
# invoking user's, in their home and written as them (STATE_USER), so the
# password file is theirs to read and a later run without sudo finds it.
STATE=""
STATE_R=""
STATE_USER=""
PASSWORD_FILE=""
PROBE_MARKER=""
DATA_DIR_RECORD=""
GUARD_RECORD=""
SELINUX_ENABLED=false   # set only by podman_prechecks' probe, never inherited
# How long a failed password probe is not repeated. Longer than the window
# Grafana counts failed logins in, so the probe alone can never lock admin out.
PROBE_BACKOFF_SECONDS=600

LABEL="io.dittofs.monitoring=1"
NETWORK="dittofs-monitoring"
BRIDGE_NAME="dfsmon0"
LGTM_CONTAINER="dittofs-monitoring-lgtm"
NODE_EXPORTER_CONTAINER="dittofs-monitoring-node-exporter"
METRICS_CONTAINER="dittofs-monitoring-metrics"
VOLUME="dittofs-monitoring-data"

# Pinned by digest too: node-exporter runs with the host's namespaces and a
# read-only /, so a retagged image must not slip in. Fully qualified: podman
# does not guess a registry for a short name.
LGTM_IMAGE="docker.io/grafana/otel-lgtm:0.41.1@sha256:1b852b77d7bcadb7699bfe7c78a51d059dff85168de674728cf7abf4474645e5"
NODE_EXPORTER_IMAGE="docker.io/prom/node-exporter:v1.13.1@sha256:7296504d4ada44b7d7ab4431e27e9f9900d8488f8d55842f4b12ae2704e16dfe"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------
info()  { echo -e "\033[1;34m[INFO]\033[0m  $*"; }
warn()  { echo -e "\033[1;33m[WARN]\033[0m  $*" >&2; }
error() { echo -e "\033[1;31m[ERROR]\033[0m $*" >&2; }
die()   { error "$@"; exit 1; }

usage() { awk 'NR>1 { if (!/^#/) exit; if (/^# /) {sub(/^# ?/,""); print} else print "" }' "$0"; }

# The lock descriptor is closed for every runtime child: bash does not open
# it close-on-exec, and what local podman forks (conmon, netavark,
# aardvark-dns) outlives the script and would hold the lock for good.
runt() {
    if [ -n "${lockfd:-}" ]; then
        "$RUNTIME" "$@" {lockfd}>&-
    else
        "$RUNTIME" "$@"
    fi
}

# Every curl from the host goes straight to the loopback address: no curlrc,
# no proxy (curl has no loopback exception, and a proxy would be handed the
# admin credential or answer the health check itself), and a short timeout.
hcurl() { curl -q --noproxy '*' -s --max-time 5 "$@"; }

# State files are read and written as the user who owns the state directory:
# under sudo, root never parses what a user-writable file contains.
as_state_user() {
    if [ -n "$STATE_USER" ]; then
        runuser -u "$STATE_USER" -- "$@"
    else
        "$@"
    fi
}

# The password file's contents, or nothing. Never root's own eyes: a root cat
# of a user-writable file would also hand a crafted file to anything that
# reads it back.
read_password() {
    as_state_user cat "$PASSWORD_FILE" 2>/dev/null || true
}

# The data location the stack was started with, or nothing: a single-line
# absolute path only, read as the user.
read_data_dir_record() {
    local rec
    rec="$(as_state_user cat "$DATA_DIR_RECORD" 2>/dev/null || true)"
    # A single-line absolute path only: a value holding a newline is refused
    # rather than truncated. (A grep for a newline reads '\n' as the letter n
    # in a basic regex, which refused every path containing one.)
    case "$rec" in
        *$'\n'*) return 0 ;;
    esac
    case "$rec" in
        /*) printf '%s' "$rec" ;;
    esac
}

# ---------------------------------------------------------------------------
# Runtime and state
# ---------------------------------------------------------------------------
is_real_docker() {
    command -v docker >/dev/null 2>&1 || return 1
    local banner
    banner="$(docker --version 2>/dev/null || true)"
    case "${banner,,}" in
        *podman*) return 1 ;;   # the podman-docker shim, a symlink or a wrapper script
    esac
    return 0
}

# MONITORING_RUNTIME wins. Otherwise: a real Docker daemon that answers; else
# podman as root, which is rootful by definition; else podman through the
# rootful socket, when this user can write to it.
detect_runtime() {
    if [ -n "${MONITORING_RUNTIME:-}" ]; then
        RUNTIME="$MONITORING_RUNTIME"
        case "$RUNTIME" in
            docker|podman) ;;
            *) die "MONITORING_RUNTIME='$RUNTIME' is not supported; use docker or podman, or leave it unset to detect." ;;
        esac
    elif is_real_docker && docker info >/dev/null 2>&1; then
        RUNTIME=docker
    elif command -v podman >/dev/null 2>&1 && [ "$(id -u)" -eq 0 ]; then
        RUNTIME=podman
    elif command -v podman >/dev/null 2>&1 && [ -w "$PODMAN_SOCKET" ]; then
        RUNTIME=podman
    else
        die "no usable container runtime found. Tried: a real Docker daemon (none answered — is it running, and is your user in the docker group?), then rootful podman (needs root, or write access to $PODMAN_SOCKET). For podman either run this script with sudo, or: sudo systemctl enable --now podman.socket, then give your group the socket (sudo systemctl edit podman.socket: [Socket] SocketGroup=<group>) and log in again."
    fi
    # Without root, the rootful socket is the only way to rootful podman.
    if [ "$RUNTIME" = "podman" ] && [ "$(id -u)" -ne 0 ] \
       && [ -z "${CONTAINER_HOST:-}" ] && [ -z "${CONTAINER_CONNECTION:-}" ] \
       && [ -w "$PODMAN_SOCKET" ]; then
        export CONTAINER_HOST="unix://$PODMAN_SOCKET"
    fi
}

resolve_state() {
    local state_home="${XDG_STATE_HOME:-$HOME/.local/state}"
    if [ "$(id -u)" -eq 0 ] && [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != "root" ]; then
        local sudo_home
        sudo_home="$(getent passwd "$SUDO_USER" | cut -d: -f6 || true)"
        # The user's own XDG setting, resolved as the user: whatever HOME the
        # next non-sudo run uses, this is the same state directory it uses.
        # shellcheck disable=SC2016  # $HOME and $XDG_STATE_HOME expand on the user's side, in the user's own shell
        state_home="$(runuser -u "$SUDO_USER" -- sh -c 'printf %s "${XDG_STATE_HOME:-$HOME/.local/state}"')"
        if [ -z "$sudo_home" ] || [ ! -d "$sudo_home" ]; then
            die "cannot find the home directory of SUDO_USER='$SUDO_USER' to keep the state in."
        fi
        STATE_USER="$SUDO_USER"
        state_home="$sudo_home/.local/state"
    fi
    STATE="$state_home/dittofs/monitoring"
    # Per runtime: a Docker stack and a podman stack on the same host must not
    # see or purge each other's password or rendered config; the lock is shared.
    STATE_R="$STATE/$RUNTIME"
    if [ "$RUNTIME" = "docker" ]; then STATE_R="$STATE"; fi   # docker keeps its long-standing location
    PASSWORD_FILE="$STATE_R/grafana-admin-password"
    PROBE_MARKER="$STATE_R/password-probe-failed"
    DATA_DIR_RECORD="$STATE_R/data-dir"
    GUARD_RECORD="$STATE_R/loopback-guard"
}

valid_port() {
    local name="$1" value="$2"
    case "$value" in
        ''|*[!0-9]*) die "$name='$value' is not a port number." ;;
    esac
    # Length first: a value too long for the shell's arithmetic must not pass.
    if [ "${#value}" -gt 5 ] || [ "$((10#$value))" -lt 1 ] || [ "$((10#$value))" -gt 65535 ]; then
        die "$name='$value' is out of range; a port is 1-65535."
    fi
}

# ---------------------------------------------------------------------------
# Preconditions
# ---------------------------------------------------------------------------
# Read-only checks of the runtime: what `status` runs too.
runtime_prechecks() {
    [ "$(uname -s)" = "Linux" ] || die "The monitoring stack supports Linux only."
    command -v "$RUNTIME" >/dev/null 2>&1 || die "$RUNTIME is not installed."
    if [ "$RUNTIME" = "docker" ]; then
        # The podman-docker shim answers to "docker" and only fails later, at
        # the bridge gateway, with a cryptic template error.
        is_real_docker \
            || die "\`docker\` here is the podman-docker shim, not Docker. Unset MONITORING_RUNTIME to let the script use podman, or install Docker."
        runt info >/dev/null 2>&1 \
            || die "the docker daemon is not reachable (is it running, and is your user in the docker group?)."
        # The daemon has to be the host's own, rootful one: each of these would
        # show node-exporter something other than this machine, or refuse it
        # the host's namespaces. The probe fails CLOSED, like podman's: a
        # docker we cannot ask is a docker we cannot vet.
        local dinfo
        dinfo="$(runt info --format '{{.SecurityOptions}}|{{.OperatingSystem}}|{{.Name}}|{{.KernelVersion}}' 2>/dev/null || true)"
        [ "$(tr -dc '|' <<<"$dinfo" | wc -c)" = 3 ] \
            || die "this docker did not report the fields the stack needs; a docker we cannot ask is a docker we cannot vet."
        case "$dinfo" in
            *name=rootless*) die "rootless Docker is not supported: node-exporter would see a user namespace, not the host. Use the rootful daemon." ;;
            *name=userns*) die "a Docker daemon with userns-remap is not supported: it refuses a container the host's network and PID namespaces, which node-exporter needs." ;;
            *"Docker Desktop"*) die "Docker Desktop is not supported: its containers run in a VM, so the dashboards would show the VM, not this host." ;;
        esac
        # A docker CLI can be pointed anywhere (DOCKER_HOST, a docker.sock
        # linked to podman's). The server's own words name both cases, and
        # like podman, the daemon must report this host.
        case "$(runt version --format '{{range .Server.Components}}{{.Name}} {{end}}' 2>/dev/null)" in
            *Podman*) die "this docker CLI talks to podman; unset DOCKER_HOST, or use MONITORING_RUNTIME=podman." ;;
        esac
        local dhost dkernel
        dhost="$(cut -d'|' -f3 <<<"$dinfo")"
        dkernel="$(cut -d'|' -f4 <<<"$dinfo")"
        if [ "$dhost" != "$(uname -n)" ] || [ "$dkernel" != "$(uname -r)" ]; then
            die "the Docker daemon reports host '$dhost'/'$dkernel', not this machine — a DOCKER_HOST or a context pointing elsewhere would monitor the wrong host. Unset them and use the local rootful daemon."
        fi
    else
        if [ "$(id -u)" -ne 0 ]; then
            # Without root, plain podman is rootless; only the rootful socket
            # on this machine gives node-exporter the host.
            if [ -n "${CONTAINER_CONNECTION:-}" ]; then
                die "podman's CONTAINER_CONNECTION='$CONTAINER_CONNECTION' remote mode cannot give node-exporter the host's view; unset it."
            fi
            case "${CONTAINER_HOST:-}" in
                unix://*) ;;
                "") die "rootful podman is not reachable as $(id -un): no write access to $PODMAN_SOCKET. Either run this script with sudo, or: sudo systemctl enable --now podman.socket, then give your group the socket (sudo systemctl edit podman.socket: [Socket] SocketGroup=<group>) and log in again." ;;
                *) die "CONTAINER_HOST='$CONTAINER_HOST' is not a local unix socket; only this machine's rootful podman gives node-exporter the host's view." ;;
            esac
        fi
        runt info >/dev/null 2>&1 \
            || die "podman is not reachable${CONTAINER_HOST:+ at $CONTAINER_HOST} (sudo systemctl enable --now podman.socket; the socket's group is set with sudo systemctl edit podman.socket: [Socket] SocketGroup=<group>)."
        podman_prechecks
    fi
}

prechecks() {
    runtime_prechecks
    # Checked up front, so a missing tool is a clear error, not a half-start.
    local tool
    for tool in openssl curl flock sha256sum hostname ip ${STATE_USER:+runuser}; do
        command -v "$tool" >/dev/null 2>&1 || die "$tool is required but not installed."
    done
    # Both with the mode: for Docker they are one directory, and install
    # sets the mode of a directory that is already there too.
    as_state_user install -d -m 700 "$STATE"
    as_state_user install -d -m 700 "$STATE_R"
    # Opened for reading: the lock needs no more, and a run as root then
    # never writes through whatever the path names.
    as_state_user touch "$STATE/lock"
    exec {lockfd}<"$STATE/lock"
    flock -n "$lockfd" || die "another monitoring.sh is already running; wait for it."
}

# Rootful-only podman: one `info` call answers whether this is rootless,
# whether it is really this machine (not a VM or an ssh:// remote), and which
# network backend is in use. Run BEFORE anything is created, so a refused
# start leaves nothing behind.
podman_prechecks() {
    local f
    f="$(runt info --format '{{.Host.Security.Rootless}}|{{.Host.Hostname}}|{{.Host.Kernel}}|{{.Host.NetworkBackend}}|{{.Host.Security.SELinuxEnabled}}' 2>/dev/null || true)"
    # exactly one line, exactly the five fields. podman info already answered
    # (the reachability check ran first), so anything else here is a podman too
    # old to know the fields — not a hole to skip the refusals through.
    if [ "$(grep -c '' <<<"$f")" != 1 ] || [ "$(tr -dc '|' <<<"$f" | wc -c)" != 4 ]; then
        die "this podman did not report the fields the stack needs; podman 4+ with the netavark backend is required."
    fi
    if [ "${f%%|*}" = "true" ]; then
        die "rootless podman is not supported: node-exporter needs the host's network and PID namespaces and a real host bridge, and rootless podman runs everything inside a user namespace. Use rootful podman: run this script with sudo, or enable the rootful socket (sudo systemctl enable --now podman.socket) and give your group access to $PODMAN_SOCKET (sudo systemctl edit podman.socket: [Socket] SocketGroup=<group>)."
    fi
    local info_host info_kernel backend
    info_host="$(cut -d'|' -f2 <<<"$f")"
    info_kernel="$(cut -d'|' -f3 <<<"$f")"
    backend="$(cut -d'|' -f4 <<<"$f")"
    SELINUX_ENABLED="$(cut -d'|' -f5 <<<"$f")"
    # Fallback when the field shape renders oddly: a mounted SELinux fs is the
    # ground truth, and mis-detecting it fails node-exporter at container start.
    [ "${SELINUX_ENABLED:-false}" != "true" ] && [ -d /sys/fs/selinux ] && SELINUX_ENABLED=true
    if [ "$info_host" != "$(uname -n)" ] || [ "$info_kernel" != "$(uname -r)" ]; then
        die "podman reports host '$info_host'/'$info_kernel', not this machine — a podman machine or a remote connection would monitor the VM, not the bench host."
    fi
    [ "$backend" = "netavark" ] || die "podman's '$backend' network backend is not supported; the bridge this stack builds on is netavark's."
}

# ---------------------------------------------------------------------------
# start
# ---------------------------------------------------------------------------
bridge_gateway() {
    # The IPv4 gateway of the monitoring bridge. node-exporter binds to it: a
    # host address on dfsmon0, not bound on any LAN interface. Note this is a
    # routing property, not a firewall: a LAN peer that routes to it, and any
    # local container, can reach it — firewall dfsmon0 if that matters.
    local tpl='{{range .IPAM.Config}}{{.Gateway}} {{end}}'
    [ "$RUNTIME" = "podman" ] && tpl='{{range .Subnets}}{{.Gateway}} {{end}}'
    runt network inspect "$NETWORK" \
        -f "$tpl" | tr ' ' '\n' \
        | grep -oE '^[0-9.]+$' | head -1
}

# The host name lands in a sed replacement and a YAML single-quoted scalar.
# Hostnames are letters, digits, dots, hyphens and underscores; refuse
# anything else rather than let it break out of either quoting.
config_hostname() {
    local host
    host="$(uname -n)"
    case "$host" in
        ''|*[!A-Za-z0-9._-]*)
            die "host name '$host' cannot be written to the monitoring config; use letters, digits, dots, hyphens or underscores"
            ;;
    esac
    printf '%s' "$host"
}

# A target list entry is "name=host:port" or "host:port". The name is the
# Instance label the dashboards select on, and defaults to the host part.
# Prints one "name<TAB>host:port" line per entry. Only IPv4, a host name or a
# dotted address: an IPv6 address would need brackets in YAML and in the
# scrape URL, which this does not render.
parse_targets() {
    local spec="${1:-}" default="$2" entry name hostport host port
    local -a entries=()
    spec="${spec:-$default}"
    IFS=',' read -r -a entries <<<"$spec"
    for entry in "${entries[@]}"; do
        entry="${entry//[[:space:]]/}"
        [ -n "$entry" ] || die "an empty entry in the target list '$spec'"
        case "$entry" in
            *=*) name="${entry%%=*}"; hostport="${entry#*=}" ;;
            *)   hostport="$entry"; name="${entry%%:*}" ;;
        esac
        case "$name" in
            ''|*[!A-Za-z0-9._-]*)
                die "target instance name '$name' must be letters, digits, dots, hyphens or underscores" ;;
        esac
        host="${hostport%:*}"
        port="${hostport##*:}"
        [ "$host" != "$hostport" ] || die "target entry '$entry' has no port; write name=host:port or host:port"
        [ -n "$host" ] || die "target entry '$entry' has no host"
        case "$host" in
            *[!A-Za-z0-9._-]*) die "target host '$host' must be letters, digits, dots, hyphens or underscores" ;;
        esac
        case "$port" in
            ''|*[!0-9]*) die "target port '$port' in '$entry' is not a number" ;;
        esac
        if [ "${#port}" -gt 5 ] || [ "$((10#$port))" -lt 1 ] || [ "$((10#$port))" -gt 65535 ]; then
            die "target port '$port' in '$entry' is out of range; a port is 1-65535"
        fi
        printf '%s\t%s:%s\n' "$name" "$host" "$((10#$port))"
    done
}

# render_targets INDENT TARGETS: one static_configs entry per target, each
# with its own instance label, indented for the template's insertion point.
render_targets() {
    local indent="$1" targets="$2" name addr out=""
    while IFS=$'\t' read -r name addr || [ -n "$name" ]; do
        [ -n "$name" ] || continue
        out+="${indent}- targets: ['$addr']"$'\n'
        out+="${indent}  labels:"$'\n'
        out+="${indent}    instance: '$name'"$'\n'
    done <<<"$targets"
    printf '%s' "$out"
}

# insert_block FILE MARKER BLOCK: print FILE with the line that holds MARKER
# (indentation and all) replaced by BLOCK, which carries its own indentation.
insert_block() {
    awk -v marker="$2" -v block="$3" \
        'index($0, marker) { printf "%s", block; next } { print }' "$1"
}

render_prometheus_config() {
    local target="$1" default targets
    default="$(config_hostname)=$target"
    targets="$(parse_targets "${EXPORTER_TARGETS_SPEC:-}" "$default")"
    printf '%s' "$targets" | as_state_user sh -c 'cat > "$1"' sh "$STATE_R/node-exporter-targets"
    # shellcheck disable=SC2016  # $1 is the inner shell's
    insert_block "$MONITORING_DIR/prometheus.yaml.tmpl" @NODE_EXPORTER_TARGETS_BLOCK@ \
        "$(render_targets '      ' "$targets")" \
        | as_state_user sh -c 'umask 022; cat > "$1"' sh "$STATE_R/prometheus.yaml"
}

render_metrics_config() {
    local default targets
    default="$(config_hostname)=127.0.0.1:$METRICS_PORT"
    targets="$(parse_targets "${METRICS_TARGETS_SPEC:-}" "$default")"
    printf '%s' "$targets" | as_state_user sh -c 'cat > "$1"' sh "$STATE_R/node-metrics-targets"
    # shellcheck disable=SC2016  # $1 is the inner shell's
    sed -e "s|@OTLP_HTTP_PORT@|$OTLP_HTTP_PORT|" \
        "$MONITORING_DIR/otelcol-metrics.yaml.tmpl" \
        | insert_block /dev/stdin @NODE_METRICS_TARGETS_BLOCK@ \
            "$(render_targets '            ' "$targets")" \
        | as_state_user sh -c 'umask 022; cat > "$1"' sh "$STATE_R/otelcol-metrics.yaml"
}

config_hash() {
    # Hash of everything a rebuild depends on — the repo files (never the
    # rendered state file, which can be missing while the stack runs), the
    # ports, where the data lives and which checkout is mounted. Stored as a
    # container label, so a second `start` can warn about a stale config
    # without restarting (a second start must be a no-op).
    sha256sum "$MONITORING_DIR/prometheus.yaml.tmpl" \
        "$MONITORING_DIR/prometheus-rules.yaml" \
        "$MONITORING_DIR/otelcol-metrics.yaml.tmpl" \
        "$MONITORING_DIR/grafana/provisioning/dashboards/dittofs.yaml" \
        "$MONITORING_DIR/../monitoring.sh" \
        | cut -d' ' -f1
    echo "$LGTM_IMAGE $NODE_EXPORTER_IMAGE"
    echo "ports $GRAFANA_PORT $NODE_EXPORTER_PORT $OTLP_HTTP_PORT $OTLP_GRPC_PORT"
    echo "metrics $METRICS_PORT"
    echo "node-metrics-targets ${METRICS_TARGETS_SPEC:-default}"
    echo "node-exporter-targets ${EXPORTER_TARGETS_SPEC:-default}"
    echo "host $(uname -n)"
    echo "data ${DATA_DIR:-volume:$VOLUME}"
    echo "dir $MONITORING_DIR"
}

lgtm_running()   { [ "$(runt container inspect -f '{{.State.Running}}' "$LGTM_CONTAINER" 2>/dev/null)" = "true" ]; }
exporter_running() { [ "$(runt container inspect -f '{{.State.Running}}' "$NODE_EXPORTER_CONTAINER" 2>/dev/null)" = "true" ]; }
metrics_running() { [ "$(runt container inspect -f '{{.State.Running}}' "$METRICS_CONTAINER" 2>/dev/null)" = "true" ]; }
all_running() { lgtm_running && exporter_running && metrics_running; }
# The target of a running collector, not the caller's environment: a status
# run without MONITORING_NODE_METRICS_PORT must report the port the
# sidecar was actually started with.
metrics_target() {
    local target
    target="$(runt container inspect -f '{{index .Config.Labels "io.dittofs.monitoring.metrics_port"}}' "$METRICS_CONTAINER" 2>/dev/null || true)"
    printf '%s\n' "${target:-$METRICS_PORT}"
}

grafana_admin_password_args() {
    # shellcheck disable=SC2016  # the literal $__file{} is Grafana's expander; it must not expand here
    # The password reaches Grafana through $__file{}: never argv, never env.
    # Grafana creates the admin user only when its user table is empty, so
    # re-passing the generated password never overwrites one the user changed.
    if [ -f "$PASSWORD_FILE" ]; then
        printf '%s\n' \
            --mount "type=bind,src=$PASSWORD_FILE,target=/run/secrets/grafana-admin-password,readonly=true" \
            -e 'GF_SECURITY_ADMIN_PASSWORD=$__file{/run/secrets/grafana-admin-password}'
    fi
}

# A published loopback port is guarded against off-loopback traffic by Docker
# 28.3.3+ only. Older Docker and podman's netavark use a plain DNAT rule, so
# the unauthenticated receivers can be reached by anything that routes to the
# host's 127.0.0.1. The script owns a raw-table chain for its published ports:
# start fills it and adds the jump, stop deletes both, and an operator's own
# rule is never touched.
guard_chain() {
    printf 'DITTOFS-MONITORING-%s' "${RUNTIME^^}"
}

# iptables as root, or through sudo without ever prompting. The lock fd is
# closed for the child, like runt: a runtime that outlives this script must
# not hold the start/stop lock.
guard_iptables() {
    if [ "$(id -u)" -eq 0 ]; then
        if [ -n "${lockfd:-}" ]; then
            iptables -w 5 "$@" {lockfd}>&-
        else
            iptables -w 5 "$@"
        fi
    else
        if [ -n "${lockfd:-}" ]; then
            sudo -n iptables -w 5 "$@" {lockfd}>&-
        else
            sudo -n iptables -w 5 "$@"
        fi
    fi
}

# Probe with the real invocation: a non-root PATH may lack /usr/sbin, and
# sudo's secure_path may still find iptables.
guard_can_run() {
    guard_iptables -t raw -S PREROUTING >/dev/null 2>&1
}

# Returns 0 when the runtime leaves a published loopback port unguarded and
# prints why; returns 1 when the runtime already guards it. An unreadable or
# oversized version is treated as needing the guard: a redundant DROP is
# harmless, a missing one is not.
loopback_guard_needed() {
    case "$RUNTIME" in
        podman)
            printf '%s' "netavark publishes loopback ports without a loopback guard"
            return 0
            ;;
        docker)
            local raw_dver dver major minor patch prerelease=0
            raw_dver="$(runt version --format '{{.Server.Version}}' 2>/dev/null || true)"
            raw_dver="${raw_dver#v}"
            dver="${raw_dver%%[!0-9.]*}"   # 20.10.24+dfsg1 and 28.0.0-rc.1 keep their numbers
            case "${raw_dver#"$dver"}" in
                ''|+*) prerelease=0 ;;
                *) prerelease=1 ;;
            esac
            if [ "${#dver}" -gt 16 ]; then
                printf '%s' "could not read the Docker version '$dver'"
                return 0
            fi
            IFS=. read -r major minor patch _ <<<"$dver"
            minor="${minor:-0}"; patch="${patch:-0}"
            case "$major" in
                ''|*[!0-9]*) printf '%s' "could not read the Docker version '$dver'"; return 0 ;;
            esac
            case "$minor$patch" in
                *[!0-9]*) printf '%s' "could not read the Docker version '$dver'"; return 0 ;;
            esac
            if [ "$major" -lt 28 ] \
               || { [ "$major" -eq 28 ] \
                    && { [ "$minor" -lt 3 ] \
                         || { [ "$minor" -eq 3 ] \
                              && { [ "$patch" -lt 3 ] \
                                   || { [ "$patch" -eq 3 ] && [ "$prerelease" -eq 1 ]; }; }; }; }; }; then
                printf 'Docker %s does not reliably guard loopback ports (28.3.3+ is the fixed release)' "$dver"
                return 0
            fi
            return 1
            ;;
    esac
    return 1
}

write_guard_record() {
    # shellcheck disable=SC2016  # $1 is the inner shell's
    printf '%s' "$1" | as_state_user sh -c 'umask 077; cat > "$1"' sh "$GUARD_RECORD"
}

guard_record() {
    as_state_user cat "$GUARD_RECORD" 2>/dev/null | head -1 || true
}

container_id() {
    runt container inspect -f '{{.Id}}' "$LGTM_CONTAINER" 2>/dev/null || true
}

# True only when the runtime answered and named no such container. A failed
# runtime call is not proof of absence.
container_absent() {
    local names
    names="$(runt ps -a --filter "name=^${LGTM_CONTAINER}$" --format '{{.Names}}' 2>/dev/null)" || return 1
    [ -z "$names" ]
}

# The guard outcome recorded on the lgtm container, or in the state file when
# the container cannot carry it (an already-running repair cannot rewrite a
# label). A non-root stop cannot inspect the raw table, so it uses this.
recorded_guard_state() {
    local record label id
    record="$(guard_record)"
    label="$(runt container inspect -f '{{index .Config.Labels "io.dittofs.monitoring.loopback_guard"}}' "$LGTM_CONTAINER" 2>/dev/null || true)"
    id="$(container_id)"
    if [ -n "$label" ]; then
        if [ -n "$id" ] && [ "$record" = "installed:$id" ]; then
            printf 'installed'
        else
            printf '%s' "$label"
        fi
        return 0
    fi
    case "$record" in
        installed:*) printf 'installed' ;;
        *) printf '%s' "$record" ;;
    esac
}

# Install or repair the guard. Never flushes a live chain: it adds what is
# missing, so a running stack is not exposed during the repair.
install_loopback_guard() {
    local chain p
    local -a ports=()
    chain="$(guard_chain)"
    for p in "$@"; do
        [ -n "$p" ] || return 1
        ports+=("$p")
    done
    [ "${#ports[@]}" -gt 0 ] || return 1

    guard_iptables -t raw -S "$chain" >/dev/null 2>&1 || guard_iptables -t raw -N "$chain" || return 1
    for p in "${ports[@]}"; do
        guard_iptables -t raw -C "$chain" -p tcp --dport "$p" -j DROP 2>/dev/null \
            || guard_iptables -t raw -A "$chain" -p tcp --dport "$p" -j DROP || return 1
    done

    if guard_iptables -t raw -C PREROUTING -d 127.0.0.1/32 ! -i lo -j "$chain" 2>/dev/null; then
        local first
        first="$(guard_iptables -t raw -S PREROUTING 2>/dev/null | sed -n '2p' || true)"
        case "$first" in
            "-A PREROUTING -d 127.0.0.1/32 ! -i lo -j $chain") return 0 ;;
        esac
    fi
    guard_iptables -t raw -I PREROUTING 1 -d 127.0.0.1/32 ! -i lo -j "$chain"
}

# The jump is the first PREROUTING rule, and every given port has its DROP in
# the owned chain. With no ports, at least one rule must be present.
loopback_guard_installed() {
    local chain first p
    chain="$(guard_chain)"
    first="$(guard_iptables -t raw -S PREROUTING 2>/dev/null | sed -n '2p' || true)"
    [ "$first" = "-A PREROUTING -d 127.0.0.1/32 ! -i lo -j $chain" ] || return 1
    [ "$#" -gt 0 ] || return 1
    for p in "$@"; do
        [ -n "$p" ] || return 1
        guard_iptables -t raw -C "$chain" -p tcp --dport "$p" -j DROP >/dev/null 2>&1 || return 1
    done
}

# Remove the owned chain and every jump to it. Best-effort: a missing chain,
# a duplicate jump or no privilege must never fail stop or teardown.
remove_loopback_guard() {
    local chain recorded="${1:-}"
    chain="$(guard_chain)"
    [ -n "$recorded" ] || recorded="$(recorded_guard_state)"
    # No probe, and no sudo log entry, when this stack never had a guard.
    if [ "$(id -u)" -ne 0 ] \
       && { [ "$recorded" = "not-needed" ] || [ "$recorded" = "off" ]; }; then
        return 0
    fi
    if ! guard_can_run; then
        if [ "$recorded" = "installed" ]; then
            warn "could not remove the loopback guard without root; it may remain. Remove it with: sudo scripts/monitoring.sh stop"
            return 1
        fi
        return 0
    fi
    while guard_iptables -t raw -D PREROUTING -d 127.0.0.1/32 ! -i lo -j "$chain" 2>/dev/null; do :; done
    guard_iptables -t raw -F "$chain" 2>/dev/null || true
    guard_iptables -t raw -X "$chain" 2>/dev/null || true
    if guard_iptables -t raw -S "$chain" >/dev/null 2>&1 \
       || guard_iptables -t raw -C PREROUTING -d 127.0.0.1/32 ! -i lo -j "$chain" >/dev/null 2>&1; then
        warn "could not remove the loopback guard; it may remain. Remove it with: sudo scripts/monitoring.sh stop"
        return 1
    fi
    return 0
}

# Decide once per start; sets GUARD_STATE and dies before anything is created
# when the guard is needed and cannot be installed.
check_loopback_guard() {
    local reason
    if reason="$(loopback_guard_needed)"; then
        if [ "$LOOPBACK_GUARD" = "off" ]; then
            GUARD_STATE=off
            warn "$reason: the loopback guard is off (MONITORING_LOOPBACK_GUARD=off); firewall the published ports yourself (see docs/internals/contributing.md)."
            return 0
        fi
        if ! guard_can_run; then
            die "$reason: start cannot install the loopback guard. Run with sudo (sudo scripts/monitoring.sh start), allow passwordless sudo for iptables, install iptables-nft if it is missing, or set MONITORING_LOOPBACK_GUARD=off to keep the old warn-only behaviour."
        fi
        GUARD_STATE=installed
    elif [ "$LOOPBACK_GUARD" = "on" ]; then
        # Forced, for a runtime whose own guard is disabled (for example
        # DOCKER_INSECURE_NO_IPTABLES_RAW=1).
        if ! guard_can_run; then
            die "MONITORING_LOOPBACK_GUARD=on cannot install the guard. Run with sudo, or allow passwordless sudo for iptables."
        fi
        GUARD_STATE=installed
    else
        GUARD_STATE=not-needed
    fi
}

loopback_guard_status() {
    local recorded cp p
    local -a ports=()
    recorded="$(recorded_guard_state)"
    case "$recorded" in
        off) printf 'off (MONITORING_LOOPBACK_GUARD=off)'; return 0 ;;
        not-needed) printf 'not needed (the runtime guards loopback ports)'; return 0 ;;
    esac
    if [ -z "$recorded" ] && [ "$LOOPBACK_GUARD" = "off" ]; then
        printf 'off (MONITORING_LOOPBACK_GUARD=off)'
        return 0
    fi
    if [ -z "$recorded" ] && [ "$LOOPBACK_GUARD" != "on" ] \
       && ! loopback_guard_needed >/dev/null 2>&1; then
        printf 'not needed (the runtime guards loopback ports)'
        return 0
    fi
    if guard_can_run; then
        for cp in "$GRAFANA_CONTAINER_PORT" "$OTLP_HTTP_CONTAINER_PORT" "$OTLP_GRPC_CONTAINER_PORT"; do
            p="$(published_port "$cp")"
            if [ -z "$p" ]; then
                printf 'missing - run start to repair'
                return 0
            fi
            ports+=("$p")
        done
        if loopback_guard_installed "${ports[@]}"; then
            printf 'installed'
        else
            printf 'missing - run start to repair'
        fi
        return 0
    fi
    case "$recorded" in
        installed) printf 'installed at start (cannot verify without root)' ;;
        *) printf 'unknown (needs root or passwordless sudo)' ;;
    esac
}

# Remove each container on its own: a multi-name rm aborts before removing a
# present container when a later name is missing, which is the shape of every
# half-started stack.
remove_stack_containers() {
    local name
    for name in "$LGTM_CONTAINER" "$NODE_EXPORTER_CONTAINER" "$METRICS_CONTAINER"; do
        runt stop -t 10 "$name" >/dev/null 2>&1 || true
    done
    for name in "$LGTM_CONTAINER" "$NODE_EXPORTER_CONTAINER" "$METRICS_CONTAINER"; do
        runt rm -f "$name" >/dev/null 2>&1 || true
    done
}

cmd_start() {
    [ "$#" -eq 0 ] || die "start takes no flags (got: $*)"
    # Real ports up front: a bad value must die before anything starts.
    valid_port MONITORING_GRAFANA_PORT "$GRAFANA_PORT"
    valid_port MONITORING_NODE_EXPORTER_PORT "$NODE_EXPORTER_PORT"
    valid_port MONITORING_OTLP_HTTP_PORT "$OTLP_HTTP_PORT"
    valid_port MONITORING_OTLP_GRPC_PORT "$OTLP_GRPC_PORT"
    valid_port MONITORING_NODE_METRICS_PORT "$METRICS_PORT"
    # Refuse an unquotable host name before the bridge network exists: the
    # render functions run after it, and a failure there would leave it behind.
    config_hostname >/dev/null
    # Both target lists are refused up front too, for the same reason: a bad
    # entry must name itself before anything is created.
    parse_targets "${METRICS_TARGETS_SPEC:-}" "$(config_hostname)=127.0.0.1:$METRICS_PORT" >/dev/null
    parse_targets "${EXPORTER_TARGETS_SPEC:-}" "$(config_hostname)=127.0.0.1:$NODE_EXPORTER_PORT" >/dev/null
    # Normalise the spellings (04318 is 4318) so the config hash compares the
    # port the stack actually publishes, not the way it was written.
    GRAFANA_PORT="$((10#$GRAFANA_PORT))"
    NODE_EXPORTER_PORT="$((10#$NODE_EXPORTER_PORT))"
    OTLP_HTTP_PORT="$((10#$OTLP_HTTP_PORT))"
    OTLP_GRPC_PORT="$((10#$OTLP_GRPC_PORT))"
    METRICS_PORT="$((10#$METRICS_PORT))"
    # Grafana, both OTLP receivers and the node's metrics listener bind
    # 127.0.0.1, so any two of them on one port would leave one unreachable.
    # The node exporter binds the bridge gateway, so its port may equal any
    # of theirs.
    if [ "$OTLP_HTTP_PORT" -eq "$GRAFANA_PORT" ] \
       || [ "$OTLP_GRPC_PORT" -eq "$GRAFANA_PORT" ] \
       || [ "$OTLP_HTTP_PORT" -eq "$OTLP_GRPC_PORT" ] \
       || [ "$METRICS_PORT" -eq "$GRAFANA_PORT" ] \
       || [ "$METRICS_PORT" -eq "$OTLP_HTTP_PORT" ] \
       || [ "$METRICS_PORT" -eq "$OTLP_GRPC_PORT" ]; then
        die "MONITORING_GRAFANA_PORT, MONITORING_OTLP_HTTP_PORT, MONITORING_OTLP_GRPC_PORT and MONITORING_NODE_METRICS_PORT must differ (got $GRAFANA_PORT, $OTLP_HTTP_PORT, $OTLP_GRPC_PORT, $METRICS_PORT); they all bind 127.0.0.1."
    fi
    case "$LOOPBACK_GUARD" in
        ''|on|off) ;;
        *) die "MONITORING_LOOPBACK_GUARD='$LOOPBACK_GUARD' is not supported; use on or off." ;;
    esac
    case "${DATA_DIR:-}" in
        /*|"") ;;
        *) die "MONITORING_DATA_DIR='$DATA_DIR' must be an absolute path; a relative one makes the runtime fail with 'port busy'." ;;
    esac
    # Read before check_loopback_guard writes the new state: this is the old
    # stack's guard, and it must be removed even if the new state differs.
    local old_guard_state
    old_guard_state="$(recorded_guard_state)"

    if all_running; then
        local running_port
        running_port="$(grafana_url_port)"
        running_port="${running_port:-$GRAFANA_PORT}"
        info "already running: Grafana at http://127.0.0.1:$running_port"
        info "grafana URL hint: on a remote host, ssh -L $running_port:localhost:$running_port <host>"
        print_otlp_hint
        local rendered label_running
        rendered="$(config_hash | sha256sum | cut -d' ' -f1)"
        label_running="$(runt container inspect -f '{{index .Config.Labels "io.dittofs.monitoring.config"}}' "$LGTM_CONTAINER" 2>/dev/null || true)"
        if [ "$rendered" != "$label_running" ]; then
            warn "running with an older config; run 'stop' then 'start' to apply changes"
        fi
        if [ "$LOOPBACK_GUARD" != "off" ]; then
            local guard_reason recorded_guard
            recorded_guard="$(recorded_guard_state)"
            if [ "$recorded_guard" = "off" ] && [ "$LOOPBACK_GUARD" != "on" ]; then
                info "the loopback guard is off for this stack; run 'stop' then 'start' with MONITORING_LOOPBACK_GUARD=on to enable it"
            elif { guard_reason="$(loopback_guard_needed)" || [ "$LOOPBACK_GUARD" = "on" ] || [ "$recorded_guard" = "installed" ]; }; then
                local guard_http guard_grpc
                guard_http="$(published_port "$OTLP_HTTP_CONTAINER_PORT")"
                guard_grpc="$(published_port "$OTLP_GRPC_CONTAINER_PORT")"
                if [ -z "$(published_port "$GRAFANA_CONTAINER_PORT")" ] || [ -z "$guard_http" ] || [ -z "$guard_grpc" ]; then
                    die "could not read the published ports; the loopback guard was not repaired. Run 'stop' then 'start' with sudo."
                fi
                if guard_can_run; then
                    install_loopback_guard \
                        "$(published_port "$GRAFANA_CONTAINER_PORT")" \
                        "$guard_http" "$guard_grpc" \
                        || die "could not repair the loopback guard; the stack is still running. Run 'stop' then 'start' with sudo."
                    loopback_guard_installed \
                        "$(published_port "$GRAFANA_CONTAINER_PORT")" \
                        "$guard_http" "$guard_grpc" \
                        || die "the repaired loopback guard does not cover every published port; run 'stop' then 'start' with sudo."
                    write_guard_record "installed:$(container_id)"
                else
                    guard_reason="${guard_reason:-the stack records an installed loopback guard}"
                    die "$guard_reason: cannot repair the loopback guard without root; run 'stop' then 'start' with sudo."
                fi
            fi
        fi
        password_status
        exit 0
    fi

    check_loopback_guard
    if [ "$old_guard_state" = "installed" ] && [ "$GUARD_STATE" != "installed" ]; then
        warn "the previous loopback guard will be removed; this start sets it to '$GUARD_STATE'"
    fi

    # The interrupt trap is armed only on the start path: on the already-running
    # no-op above, a Ctrl-C must not tear down a healthy stack.
    trap 'teardown; die "interrupted — the stack was cleaned up."' INT TERM

    # A stack started before the metrics sidecar existed has no collector; say
    # why this start is not the usual no-op.
    if lgtm_running && exporter_running && ! metrics_running; then
        warn "this stack has no node metrics collector; restarting to add it"
    fi

    # Half-started or half-torn-down leftovers are cleaned up, never adopted.
    # stop before rm -f: a leftover LGTM may hold a TSDB that SKIPS recovery
    # when SIGKILLed (teardown does the same for a full stop).
    remove_stack_containers
    if ! container_absent; then
        die "could not confirm $LGTM_CONTAINER is gone; leaving the loopback guard in place."
    fi
    # The old stack's ports are gone, so its guard can go before the new one
    # is built. This also clears a crashed or changed-port chain.
    remove_loopback_guard "$old_guard_state" \
        || die "could not remove the previous loopback guard; nothing new was started."
    write_guard_record "$GUARD_STATE"

    # Two runtimes would both call their bridge $BRIDGE_NAME, and netavark
    # keeps the network defined after a reboot while the bridge itself belongs
    # to whoever runs now. Refuse whenever the bridge exists and it is not
    # this network's own gateway address, and not only when the network is
    # undefined here.
    if ip link show "$BRIDGE_NAME" >/dev/null 2>&1; then
        local foreign_bridge_gw="" foreign_bridge_ip=""
        if runt network inspect "$NETWORK" >/dev/null 2>&1; then
            foreign_bridge_gw="$(bridge_gateway || true)"
        fi
        foreign_bridge_ip="$(ip -o -4 addr show dev "$BRIDGE_NAME" | awk '{print $4}' | cut -d/ -f1 | sed -n '1p')"
        if [ -z "$foreign_bridge_gw" ] || [ "$foreign_bridge_ip" != "$foreign_bridge_gw" ]; then
            die "$BRIDGE_NAME exists with address ${foreign_bridge_ip:-none} but this runtime's network wants ${foreign_bridge_gw:-none}: another runtime's monitoring stack owns the bridge. Stop it with MONITORING_RUNTIME=<docker|podman> scripts/monitoring.sh stop."
        fi
    fi
    runt network inspect "$NETWORK" >/dev/null 2>&1 \
        || runt network create --driver bridge \
               -o com.docker.network.bridge.name="$BRIDGE_NAME" "$NETWORK" >/dev/null
    local gateway
    gateway="$(bridge_gateway || true)"
    [ -n "$gateway" ] || { teardown; die "could not read the bridge gateway address for $NETWORK"; }
    render_prometheus_config "$gateway:$NODE_EXPORTER_PORT"
    render_metrics_config
    local cfg_hash
    cfg_hash="$(config_hash | sha256sum | cut -d' ' -f1)"

    local selinux_args=()
    [ "${SELINUX_ENABLED:-false}" = "true" ] \
        && selinux_args=(--security-opt label=disable)   # :z/:Z would relabel the host — forbidden; note lgtm loses its SELinux confinement with this, the price of reading the host mounts
    local net_caps=(--cap-drop NET_RAW --cap-drop NET_ADMIN)   # keeps netavark's route_localnet bridge out of reach even against a containers.conf that adds caps
    local data_mount=(-v "$VOLUME:/data")
    if [ -n "$DATA_DIR" ]; then
        install -d "$DATA_DIR"
        data_mount=(--mount "type=bind,src=$DATA_DIR,target=/data")
    fi
    # The components' logs are on (the image discards them otherwise, and a
    # failed start then has nothing to show), so the log is bounded. The
    # driver is named because the size option belongs to it.
    local log_args=(--log-driver json-file --log-opt max-size=10m --log-opt max-file=3)
    [ "$RUNTIME" = "podman" ] && log_args=(--log-driver k8s-file --log-opt max-size=10mb)

    info "starting the stack (first run pulls images, can take a few minutes)..."
    # The password is generated before the containers start, so a fresh
    # volume and its password are always created together — an aborted first
    # start can never leave a Grafana with the default 'admin' credentials.
    generate_password
    # Remembered for stop: --purge has to know where this Grafana's database
    # is, also when it is run without MONITORING_DATA_DIR in the environment.
    # shellcheck disable=SC2016  # $1 is the inner shell's
    printf '%s' "$DATA_DIR" | as_state_user sh -c 'cat > "$1"' sh "$DATA_DIR_RECORD"
    local password_args=()
    readarray -t password_args < <(grafana_admin_password_args)

    # Guard before the ports are published, and after every early exit that
    # does not run teardown.
    if [ "$GUARD_STATE" = "installed" ]; then
        install_loopback_guard "$GRAFANA_PORT" "$OTLP_HTTP_PORT" "$OTLP_GRPC_PORT" \
            || { teardown; die "could not install the loopback guard for the published ports; everything was cleaned up."; }
    fi

    # The OTLP receivers take no authentication, so they are published on
    # loopback only, exactly like Grafana, and never on 0.0.0.0.
    # decision: gRPC 4317 is published beside HTTP 4318 for other local
    # exporters and collectors; the node itself exports over OTLP/HTTP only.
    runt run -d --name "$LGTM_CONTAINER" \
        --network "$NETWORK" "${selinux_args[@]}" "${net_caps[@]}" "${log_args[@]}" \
        --label "$LABEL" \
        --label "io.dittofs.monitoring.config=$cfg_hash" \
        --label "io.dittofs.monitoring.loopback_guard=$GUARD_STATE" \
        -p "127.0.0.1:$GRAFANA_PORT:$GRAFANA_CONTAINER_PORT" \
        -p "127.0.0.1:$OTLP_HTTP_PORT:$OTLP_HTTP_CONTAINER_PORT" \
        -p "127.0.0.1:$OTLP_GRPC_PORT:$OTLP_GRPC_CONTAINER_PORT" \
        "${data_mount[@]}" \
        -v "$STATE_R/prometheus.yaml":/otel-lgtm/prometheus.yaml:ro \
        -v "$MONITORING_DIR/prometheus-rules.yaml":/otel-lgtm/dittofs-prometheus-rules.yaml:ro \
        -v "$MONITORING_DIR/grafana/provisioning/dashboards/dittofs.yaml":/otel-lgtm/grafana/conf/provisioning/dashboards/dittofs.yaml:ro \
        -v "$MONITORING_DIR/grafana/dashboards":/otel-lgtm/dittofs-dashboards:ro \
        "${password_args[@]}" \
        -e GF_AUTH_ANONYMOUS_ENABLED=false \
        -e GF_AUTH_BASIC_PASSWORD_POLICY=true \
        -e GF_USERS_ALLOW_SIGN_UP=false \
        -e GF_ANALYTICS_REPORTING_ENABLED=false \
        -e GF_ANALYTICS_CHECK_FOR_UPDATES=false \
        -e GF_METRICS_ENABLED=false \
        -e ENABLE_LOGS_ALL=true \
        -e GF_DASHBOARDS_DEFAULT_HOME_DASHBOARD_PATH='/otel-lgtm/dittofs-dashboards/05-server-overview.json' \
        "$LGTM_IMAGE" >/dev/null \
        || { teardown; die "failed to start $LGTM_IMAGE — port $GRAFANA_PORT, $OTLP_HTTP_PORT or $OTLP_GRPC_PORT busy (override with MONITORING_GRAFANA_PORT, MONITORING_OTLP_HTTP_PORT or MONITORING_OTLP_GRPC_PORT), or $RUNTIME failed; everything that was started has been cleaned up."; }

    # decision: host network + PID namespace and read-only host mounts give
    # node-exporter the host's per-NIC and per-disk view, not the container's.
    # rslave on / so mounts made after the exporter starts (bench volumes)
    # are visible.
    # decision: nfs and smb file systems are excluded from the filesystem
    # collector so a scrape never sends FSSTAT to a DittoFS mount under
    # benchmark and never hangs on a stuck mount.
    # Starts AFTER the lgtm container on purpose: podman's netavark realizes
    # the bridge (and its gateway address) only when the first container
    # attaches, so binding the exporter earlier would find no address.
    runt run -d --name "$NODE_EXPORTER_CONTAINER" \
        --network host --pid host "${selinux_args[@]}" \
        --user 65534:65534 --cap-drop ALL --security-opt no-new-privileges \
        --label "$LABEL" \
        -v /proc:/host/proc:ro -v /sys:/host/sys:ro -v /:/rootfs:ro,rslave \
        "$NODE_EXPORTER_IMAGE" \
        --path.procfs=/host/proc --path.sysfs=/host/sys --path.rootfs=/rootfs \
        --path.udev.data=/rootfs/run/udev/data \
        --web.listen-address="$gateway:$NODE_EXPORTER_PORT" \
        --collector.filesystem.fs-types-exclude='^(autofs|binfmt_misc|bpf|cgroup2?|configfs|debugfs|devpts|devtmpfs|fusectl|hugetlbfs|iso9660|mqueue|nsfs|overlay|proc|procfs|pstore|rpc_pipefs|securityfs|selinuxfs|squashfs|erofs|sysfs|tracefs|tmpfs|nfs4?|cifs|smb3|fuse\..*)$' \
        --collector.netdev.device-exclude='^(veth.*|lo)$' \
        >/dev/null \
        || { teardown; die "failed to start $NODE_EXPORTER_IMAGE; everything that was started has been cleaned up."; }

    wait_for_grafana || { lgtm_diagnostics; teardown; die "the stack did not come up; everything was cleaned up."; }
    wait_for_otlp || { lgtm_diagnostics; teardown; die "the OTLP receiver did not answer on 127.0.0.1:$OTLP_HTTP_PORT; everything was cleaned up."; }

    # The node's metrics listener is loopback-only, so a scrape from the
    # LGTM bridge cannot reach it. This headless collector runs in the host's
    # network namespace and exports to the OTLP receiver above. It publishes
    # no port and opens no telemetry listener of its own.
    runt run -d --name "$METRICS_CONTAINER" \
        --network host "${selinux_args[@]}" \
        --user 65534:65534 --cap-drop ALL --security-opt no-new-privileges \
        --read-only --memory 900m -e GOMEMLIMIT=700MiB \
        "${log_args[@]}" \
        --label "$LABEL" \
        --label "io.dittofs.monitoring.metrics_port=$METRICS_PORT" \
        -v "$STATE_R/otelcol-metrics.yaml":/etc/dittofs/otelcol.yaml:ro \
        --entrypoint /otel-lgtm/otelcol-contrib/otelcol-contrib \
        "$LGTM_IMAGE" --config /etc/dittofs/otelcol.yaml >/dev/null \
        || { teardown; die "failed to start the node metrics collector; everything that was started has been cleaned up."; }
    require_metrics_running

    require_exporter_running
    wait_for_node_target || warn "the node exporter target is not up: a host firewall may block $BRIDGE_NAME — on ufw default-deny hosts: sudo ufw allow in on $BRIDGE_NAME"
    wait_for_node_metrics || warn "the node metrics target is not up: start dfs with metrics.listen 127.0.0.1:$METRICS_PORT; the journal panels stay empty until then"
    # Again after the wait: a target that answers proves nothing by itself,
    # another exporter on the same port answers as well. The metrics
    # collector is checked again for the same reason.
    require_exporter_running
    require_metrics_running

    if [ "${DATA_WITHOUT_PASSWORD:-}" = 1 ]; then
        local code
        code="$(hcurl -o /dev/null -w '%{http_code}' -K - \
            "http://127.0.0.1:$GRAFANA_PORT/api/user" 2>/dev/null <<EOF2 || true
user = "admin:admin"
EOF2
)"
        if [ "$code" = "200" ]; then
            teardown
            die "Grafana accepted the DEFAULT admin:admin credentials (its data was initialised without a password). The containers were stopped and the data left alone: wipe it ($(data_location)) to start over."
        fi
    fi

    # A guard that vanished while the stack came up must not be reported as a
    # success: the ports are published either way.
    if [ "$GUARD_STATE" = "installed" ]; then
        if ! guard_can_run; then
            teardown
            die "could not verify the loopback guard at the end of start (sudo -n is no longer available); everything that was started has been cleaned up."
        fi
        loopback_guard_installed "$GRAFANA_PORT" "$OTLP_HTTP_PORT" "$OTLP_GRPC_PORT" \
            || { teardown; die "the loopback guard disappeared during start; everything that was started has been cleaned up."; }
    fi

    print_urls
    password_status
}

# Where Grafana's database lives, and whether one is already there. Grafana
# takes the admin password it is given only while its user table is empty, so
# a password file and a database are made, kept and removed together.
data_location() {
    if [ -n "$DATA_DIR" ]; then echo "the directory $DATA_DIR"; else echo "the $VOLUME volume"; fi
}

data_exists() {
    if [ -n "$DATA_DIR" ]; then
        [ -e "$DATA_DIR/grafana" ]
    else
        runt volume inspect "$VOLUME" >/dev/null 2>&1
    fi
}

reset_hint() {
    # GF_PATHS_DATA: the image sets it for the server only, and without it the
    # CLI changes the password in a database of its own and reports success.
    echo "$RUNTIME exec -i -e GF_PATHS_DATA=/data/grafana/data $LGTM_CONTAINER /otel-lgtm/grafana/bin/grafana cli --homepath /otel-lgtm/grafana admin reset-admin-password --password-from-stdin"
}

# Why the stack did not come up. Every component logs into the one container
# log, and the one that failed is hundreds of lines above the end by the time
# the others have shut down: so the errors, oldest first, not the tail.
lgtm_diagnostics() {
    local logs errors
    logs="$(runt logs "$LGTM_CONTAINER" 2>&1 || true)"
    errors="$(grep -iE 'level=(error|fatal)|^(error|panic)' <<<"$logs" | sed -n '1,30p' || true)"
    warn "diagnostics from $LGTM_CONTAINER:"
    if [ -n "$errors" ]; then
        echo "$errors"
    else
        tail -n 40 <<<"$logs"
    fi
}

require_exporter_running() {
    exporter_running && return 0
    warn "diagnostics from $NODE_EXPORTER_CONTAINER:"
    runt logs --tail 20 "$NODE_EXPORTER_CONTAINER" || true
    teardown
    die "the node exporter exited right after starting — most often because port $NODE_EXPORTER_PORT is already taken (a node exporter of the host's own on 0.0.0.0:$NODE_EXPORTER_PORT?). Set MONITORING_NODE_EXPORTER_PORT to a free port. Everything was cleaned up."
}

require_metrics_running() {
    metrics_running && return 0
    warn "diagnostics from $METRICS_CONTAINER:"
    runt logs --tail 20 "$METRICS_CONTAINER" || true
    teardown
    die "the node metrics collector exited right after starting. It scrapes 127.0.0.1:$METRICS_PORT; check MONITORING_NODE_METRICS_PORT and the node's metrics.listen. Everything was cleaned up."
}

generate_password() {
    if [ -f "$PASSWORD_FILE" ]; then
        info "Grafana admin password: kept (first run printed it); file: $PASSWORD_FILE"
        return
    fi
    if data_exists; then
        warn "$(data_location) already holds data, and there is no password file: the admin password is whatever that Grafana already has (admin:admin if it was never given one). To set a new one, once the stack is up: $(reset_hint)"
        DATA_WITHOUT_PASSWORD=1
        return
    fi
    local password
    # hex, not a tr|head pipeline: with pipefail, head closing the pipe
    # after 32 chars kills tr with SIGPIPE and fails the whole command.
    password="$(openssl rand -hex 16)"
    # shellcheck disable=SC2016  # $1 is the inner shell's
    printf '%s' "$password" | as_state_user sh -c 'umask 077; cat > "$1"' sh "$PASSWORD_FILE"
    as_state_user rm -f "$PROBE_MARKER"
    info "Grafana 'admin' password (printed once, kept at $PASSWORD_FILE): $password"
}

# Says whether the generated password still logs in, by trying it. A 401 is
# either a changed password or Grafana's lockout after failed logins, and
# Grafana answers both the same way; so a failure is neither repeated at once
# (each try counts towards that lockout: five in five minutes lock admin out,
# also for the right password) nor remembered for good (a lockout somebody
# else caused would then silence the warning). It is retried after
# PROBE_BACKOFF_SECONDS. The probe reads the port the container really
# publishes, so the credential is never handed to whatever else sits on the
# port the environment names.
password_status() {
    local pw
    pw="$(read_password)"
    [[ "$pw" =~ ^[0-9a-f]{32}$ ]] || return 0   # missing, or not something we generated
    if [ -e "$PROBE_MARKER" ]; then
        local failed_at now
        failed_at="$(stat -c %Y "$PROBE_MARKER" 2>/dev/null || echo 0)"
        now="$(date +%s)"
        [ "$((now - failed_at))" -lt "$PROBE_BACKOFF_SECONDS" ] && return 0
    fi
    local real_port
    real_port="$(grafana_url_port)"
    real_port="${real_port:-$GRAFANA_PORT}"
    local code
    code="$(hcurl -o /dev/null -w '%{http_code}' -K - \
        "http://127.0.0.1:$real_port/api/user" 2>/dev/null <<EOF || true
user = "admin:$pw"
EOF
)"
    if [ "$code" = "200" ]; then
        as_state_user rm -f "$PROBE_MARKER"
        warn "the generated admin password is still active — change it in Grafana (Profile → Change password). The password policy is enforced there."
    elif [ "$code" = "401" ]; then
        as_state_user touch "$PROBE_MARKER"
        info "the generated admin password does not log in (changed — or admin is locked out after failed logins). Not checked again for $((PROBE_BACKOFF_SECONDS / 60)) minutes."
    fi
    return 0   # an unexpected probe result must never fail the start
}

wait_for_grafana() {
    info "waiting for Grafana to come up..."
    local _i # loop counter
    local deadline=$((SECONDS + 180))
    while [ "$SECONDS" -lt "$deadline" ]; do
        [ "$(hcurl -o /dev/null -w '%{http_code}' "http://127.0.0.1:$GRAFANA_PORT/api/health" 2>/dev/null || true)" = "200" ] && return 0
        # The container exits when a component dies: waiting further would
        # only delay the logs that say why.
        lgtm_running || return 1
        sleep 2
    done
    return 1
}

wait_for_otlp() {
    info "waiting for the OTLP receiver..."
    local _i code # loop counter; the receiver's answer
    local deadline=$((SECONDS + 60))
    while [ "$SECONDS" -lt "$deadline" ]; do
        code="$(hcurl -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' --data '{}' "http://127.0.0.1:$OTLP_HTTP_PORT/v1/traces" 2>/dev/null || true)"
        case "$code" in
            2??) return 0 ;;
        esac
        lgtm_running || return 1
        sleep 2
    done
    return 1
}

wait_for_node_target() {
    info "waiting for the node exporter target..."
    local _i targets # loop counter; Prometheus's answer
    local deadline=$((SECONDS + 60))
    while [ "$SECONDS" -lt "$deadline" ]; do
        targets="$(runt exec "$LGTM_CONTAINER" curl -s --max-time 5 --data-urlencode 'query=up{job="node"}' 'localhost:9090/api/v1/query' 2>/dev/null || true)"
        # The node job's own answer, and nothing else's: with more jobs on
        # this Prometheus later, a substring of /targets could cross-match.
        case "$targets" in
            *'"job":"node"'*'"1"]'*) return 0 ;;
        esac
        sleep 2
    done
    return 1
}

wait_for_node_metrics() {
    info "waiting for the node metrics target..."
    local _i result # loop counter; Prometheus's answer
    local deadline=$((SECONDS + 15))
    while [ "$SECONDS" -lt "$deadline" ]; do
        result="$(runt exec "$LGTM_CONTAINER" curl -s --max-time 5 --data-urlencode 'query=up{job="dittofs"}' 'localhost:9090/api/v1/query' 2>/dev/null || true)"
        case "$result" in
            *'"job":"dittofs"'*'"1"]'*) return 0 ;;
        esac
        sleep 2
    done
    return 1
}

# Empty when the container is gone, which a caller has to expect: the stack
# can be stopped by someone else between two commands of this script.
published_port() {
    local published
    published="$(runt port "$LGTM_CONTAINER" "$1/tcp" 2>/dev/null || true)"
    published="${published%%$'\n'*}"
    published="${published##*:}"
    case "$published" in
        ''|*[!0-9]*) return 0 ;;
    esac
    echo "$published"
}

grafana_url_port() { published_port "$GRAFANA_CONTAINER_PORT"; }

# The node-metrics targets the running collector was started with, as
# "name (addr), ...", read from the state file the start wrote.
metrics_targets_summary() {
    local f="$STATE_R/node-metrics-targets" name addr out=""
    if [ -f "$f" ]; then
        while IFS=$'\t' read -r name addr || [ -n "$name" ]; do
            [ -n "$name" ] && out+="${out:+, }$name ($addr)"
        done <"$f"
    fi
    printf '%s' "${out:-127.0.0.1:$(metrics_target)}"
}

print_otlp_hint() {
    local http_port grpc_port
    http_port="$(published_port "$OTLP_HTTP_CONTAINER_PORT")"
    if [ -z "$http_port" ]; then
        warn "this stack does not publish OTLP, or its port could not be read; run 'stop' then 'start' to apply the new config"
        return 0
    fi
    grpc_port="$(published_port "$OTLP_GRPC_CONTAINER_PORT")"
    info "Traces:        DITTOFS_OTLP_ENDPOINT=http://127.0.0.1:$http_port dfs start   (OTLP/HTTP, localhost only; Tempo, service 'dittofs', in Grafana's Explore)"
    if [ -n "$grpc_port" ]; then
        info "OTLP/gRPC:     127.0.0.1:$grpc_port (localhost only, unauthenticated)"
    fi
}

print_urls() {
    local port
    port="$(grafana_url_port)"
    port="${port:-$GRAFANA_PORT}"
    info "Grafana:       http://127.0.0.1:$port  (localhost only; ssh -L $port:localhost:$port <host> on remote machines)"
    print_otlp_hint
    info "Metrics:       node $(metrics_targets_summary) via the host-side collector (job dittofs)"
    info "Dashboards:    'DittoFS' folder: 05. Server Overview, 10. Node State, 20. Performance, 30. System Limits, 40. Engine, 50. Journal, 60. Journal Traces, 70. Metadata Store, 80. VFS, NFS and SMB"
    info "Stop with:     scripts/monitoring.sh stop   (stop --purge also wipes the data)"
}

# ---------------------------------------------------------------------------
# stop / status
# ---------------------------------------------------------------------------
teardown() {
    # Read before the container goes: a non-root stop cannot inspect the raw
    # table, and this label is how it knows a guard may remain.
    local recorded_guard
    recorded_guard="$(recorded_guard_state)"
    # stop (SIGTERM + grace) before rm -f: the lgtm entrypoint has a graceful
    # shutdown handler, and a hard kill can leave Prometheus's TSDB dirty.
    remove_stack_containers
    if ! container_absent; then
        # The ports may still be published: removing the guard now would
        # expose them. A later privileged stop removes both.
        warn "could not confirm $LGTM_CONTAINER is gone; keeping the loopback guard so the published ports stay protected"
        return 1
    fi
    runt network rm "$NETWORK" >/dev/null 2>&1 || true
    remove_loopback_guard "$recorded_guard" || return 1
    as_state_user rm -f "$GUARD_RECORD"
    return 0
}

cmd_stop() {
    case "${1:-}" in
        ""|--purge) ;;
        *) die "unknown flag for stop: $1 (only --purge is supported)" ;;
    esac
    [ "$#" -le 1 ] || die "stop takes at most one flag (--purge)"
    # Where the stack that is being stopped kept its data, as its start
    # recorded it; the environment only speaks for a stack never started here.
    local recorded
    recorded="$(read_data_dir_record)"
    [ -n "$recorded" ] && DATA_DIR="$recorded"
    local had_any
    had_any="$(runt ps -a --filter "label=$LABEL" --format '{{.Names}}' 2>/dev/null | head -1 || true)"
    teardown || die "the stack or its loopback guard could not be stopped completely; see the warnings above."
    if [ -n "$had_any" ]; then
        info "stopped. Metric history is kept in $(data_location)."
    else
        info "not running."
        if [ "${MONITORING_RUNTIME:-}" = "" ]; then
            # Detection may have picked a different runtime than the stack
            # that is up: mention the override, once, quietly.
            info "(this stopped the $RUNTIME stack; try MONITORING_RUNTIME=<$([ "$RUNTIME" = docker ] && echo podman || echo docker)> scripts/monitoring.sh stop if the stack you meant is the other runtime.)"
        fi
    fi
    if [ "${1:-}" = "--purge" ]; then
        runt volume rm "$VOLUME" >/dev/null 2>&1 || true
        # The password goes only with the database it opens: while either
        # place still holds a Grafana, the file is the way into it.
        if runt volume inspect "$VOLUME" >/dev/null 2>&1; then
            warn "the $VOLUME volume could not be removed (in use?); the password file was kept, since that Grafana still uses it."
        elif [ -n "$DATA_DIR" ] && [ -e "$DATA_DIR/grafana" ]; then
            warn "the data in $DATA_DIR was NOT deleted: the stack wrote it as root, into a directory you chose. The password file was kept, since that Grafana still uses it. To wipe everything: sudo rm -rf '$DATA_DIR', then 'stop --purge' again."
        else
            as_state_user rm -f "$PASSWORD_FILE" "$PROBE_MARKER" "$DATA_DIR_RECORD" "$GUARD_RECORD" "$STATE_R/prometheus.yaml" "$STATE_R/otelcol-metrics.yaml"
            [ "$STATE_R" = "$STATE" ] || as_state_user rmdir "$STATE_R" 2>/dev/null || true   # leave no empty per-runtime dir behind
            info "purged: data and password removed; the next start generates a fresh password."
        fi
    fi
    exit 0
}

cmd_status() {
    local out
    if all_running; then
        local running_port
        running_port="$(grafana_url_port)"
        running_port="${running_port:-$GRAFANA_PORT}"
        out="running: Grafana at http://127.0.0.1:$running_port"
    elif lgtm_running; then
        local missing=""
        exporter_running || missing="$NODE_EXPORTER_CONTAINER"
        if ! metrics_running; then
            missing="${missing:+$missing and }$METRICS_CONTAINER"
        fi
        out="partially running: $missing not running; run 'stop' then 'start'"
    elif exporter_running || metrics_running; then
        out="partially running: Grafana is not running; run 'stop' then 'start'"
    else
        out="not running"
    fi
    runt ps -a --filter "label=$LABEL" --format 'table {{.Names}}\t{{.Status}}' || true
    info "$out"
    if lgtm_running; then
        print_otlp_hint
    fi
    if metrics_running; then
        info "Metrics:       node $(metrics_targets_summary) via the host-side collector (job dittofs)"
    fi
    if lgtm_running; then
        local guard
        guard="$(loopback_guard_status)"
        case "$guard" in
            missing*) warn "Loopback guard: $guard" ;;
            *) info "Loopback guard: $guard" ;;
        esac
    fi
}

# ---------------------------------------------------------------------------
main() {
    local cmd="${1:-}"; shift || true
    case "$cmd" in
        start|stop|status) ;;
        -h|--help|help|'') usage; exit 0 ;;
        *) error "unknown command: $cmd"; usage; exit 1 ;;
    esac
    detect_runtime
    resolve_state
    case "$cmd" in
        start)  prechecks; cmd_start "$@" ;;
        stop)   prechecks; cmd_stop "$@" ;;
        status) runtime_prechecks; cmd_status ;;
    esac
}
main "$@"
