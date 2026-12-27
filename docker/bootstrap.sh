#!/bin/sh
# Provisions a DittoFS server over the REST API. With the s3-backend profile
# it creates the remote store on localstack, the namespace bound to it and the
# share /export; with the default profile it signs in and provisions nothing.
#
# Every step finds a thing by its facts before creating it, so a re-run
# finishes what a partial run left undone instead of minting a second
# resource, and the two creates carry fixed Idempotency-Keys so a create
# interrupted before its answer replays on the rerun instead of duplicating.
# Sign-in carries none: that route keeps no record (RFC 23 §4.5) and refuses a
# key, so a re-run opens its own session.
#
# Every call goes over HTTPS and is verified against the certificate in the
# state volume: nothing sends a credential unverified.
set -eu

API=https://dittofs:8080
CERT=/data/state/api-cert.pem
PASSWORD_FILE=/data/state/admin-password
TRUST_ROOTS_FILE=/data/state/localstack-cert.pem
ENDPOINT=https://localstack:4566
PROFILE="${PROFILE:-default}"
SHARE_NAME="export"
# The fixed keys a rerun replays. A resource deleted and recreated with a
# different body inside the record's life (24 h plus the sweep's lag) is
# answered 422 idempotency_mismatch, which stops this script loudly rather
# than provisioning a silently different thing. Their life is a detail of
# pkg/metadata/write.go's idempotency records.
KEY_NAMESPACE=compose-namespace
KEY_SHARE=compose-share

# log writes to stderr: the failing writes run inside a command substitution
# (store=$(call ...) and friends), whose stdout is captured into the variable,
# so a stdout message would never reach the operator; stderr passes through.
log() { echo "[bootstrap] $*" >&2; }

# json_escape VALUE: escape a value for use inside a JSON string literal.
# Backslash first, then quote, or the quote's own backslash gets doubled. A
# control character has no single-character escape here, so it is refused
# rather than sent as a body the server would reject with an opaque parse
# error.
json_escape() {
    if [ "$(printf %s "$1" | tr -d '[:cntrl:]')" != "$1" ]; then
        log "the admin password contains a control character and cannot be sent as JSON"
        exit 1
    fi
    printf %s "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

# pem_json PATH: a PEM file as one JSON string, its newlines escaped. The
# store's trust roots hold the endpoint's certificate, written by the certs
# one-shot of this same stack.
pem_json() {
    awk 'BEGIN { ORS = "" } { gsub(/\\/, "\\\\"); gsub(/"/, "\\\""); print $0 "\\n" }' "$1"
}

# items PAGE: a listing's item objects, one per line. Every resource answers
# as one flat object led by its "id", so splitting on that prefix isolates an
# item without reading JSON in sh; the line before the first item holds the
# page's own syntax.
items() {
    printf '%s\n' "$1" | awk '{ gsub(/\{"id":"/, "\n{\"id\":\""); print }'
}

# first_id PAGE PATTERN: the id of the first item matching PATTERN, or
# empty. Matching is by facts (an endpoint, a store), never by a create's
# answer: a rerun that lost a create's answer still finds what it created.
first_id() {
    items "$1" | while IFS= read -r item; do
        case "$item" in
        *"$2"*)
            printf '%s\n' "$item" | sed -n 's/^{"id":"\([^"]*\)".*/\1/p'
            ;;
        esac
    done | head -n 1
}

[ -f "$PASSWORD_FILE" ] || { log "no admin password file at $PASSWORD_FILE"; exit 1; }
ADMIN_PASSWORD=$(cat "$PASSWORD_FILE")

case "$PROFILE" in
default | s3-backend) ;;
*)
    log "unknown profile \"$PROFILE\": expected default or s3-backend"
    exit 1
    ;;
esac

# sh has no pipefail, so a failed sign-in reaches the token check as empty
# output rather than as a non-zero status. The body reaches the server only
# over the verified TLS connection.
login=$(curl -sS --cacert "$CERT" -X POST "$API/api/v1/auth/sign-in" \
    -H 'Content-Type: application/json' \
    -d "{\"name\":\"admin\",\"password\":\"$(json_escape "$ADMIN_PASSWORD")\"}") || true
TOKEN=$(printf '%s' "$login" | sed -n 's/.*"access_token":"\([^"]*\)".*/\1/p')
if [ -z "$TOKEN" ]; then
    log "admin sign-in failed: $login"
    exit 1
fi

# get PATH: the answer body of a GET, with the bearer token, verified. With
# -f a refused or failed GET (a sign-in the server rejected, a 5xx) exits
# non-zero, so the callers below take it into a variable first and stop when
# it does: a failed read read as an empty page would duplicate what it
# failed to see.
get() {
    curl -fsS --cacert "$CERT" -H "Authorization: Bearer $TOKEN" "$API$1"
}

# call METHOD PATH BODY KEY: one write over the verified API, printing the
# created resource's id from its Location header. The key "-" names a
# keyless route, which refuses an Idempotency-Key. Nothing but a 2xx passes;
# a conflict or a replayed-key mismatch stops the script loudly.
call() {
    method=$1
    path=$2
    body=$3
    key=$4
    request_headers=$(mktemp)
    answer_headers=$(mktemp)
    {
        printf 'Authorization: Bearer %s\n' "$TOKEN"
        echo "Content-Type: application/json"
        if [ "$key" != "-" ]; then
            printf 'Idempotency-Key: %s\n' "$key"
        fi
    } > "$request_headers"
    out=$(curl -sS --cacert "$CERT" -H @"$request_headers" -D "$answer_headers" \
        -w '\n%{http_code}' -X "$method" "$API$path" -d "$body") || true
    code=$(printf '%s' "$out" | tail -n 1)
    if [ "$code" != 201 ]; then
        log "$method $path -> $code: $(printf '%s' "$out" | sed '$d')"
        rm -f "$request_headers" "$answer_headers"
        exit 1
    fi
    # The answer may come back as HTTP/2, whose headers are lowercase.
    id=$(awk 'tolower($1) == "location:" { sub(/\r$/, "", $2); print $2 }' "$answer_headers")
    id=${id##*/}
    rm -f "$request_headers" "$answer_headers"
    printf '%s\n' "$id"
}

# The share is the gate: it is created last, so a share present means the
# whole provisioning ran. name= answers the page of zero or one, and the
# listing itself stops the script when it fails.
shares=$(get "/api/v1/shares?name=$SHARE_NAME") || { log "listing shares failed"; exit 1; }
if printf '%s' "$shares" | grep -q "\"name\":\"$SHARE_NAME\""; then
    log "$SHARE_NAME is already exported"
    exit 0
fi

# decision: the default profile signs in and provisions nothing. v2 has no
# metadata store a plain stack could create, so an unshared default stack is
# the stack the s3-backend profile builds the share on; a plain stack serving
# a share over a block store nobody configured would be a stack pretending.
if [ "$PROFILE" = default ]; then
    log "default profile: signed in, provisioning nothing; a share needs COMPOSE_PROFILES=s3-backend"
    exit 0
fi

# Localstack serves plain HTTP beside HTTPS on the same port, and the bucket
# PUT carries no credential, so it needs neither the trust root nor TLS. An
# existing bucket answers 409.
bucket=$(curl -sS -o /dev/null -w '%{http_code}' -X PUT "http://localstack:4566/dittofs")
case "$bucket" in
2?? | 409) ;;
*)
    log "creating the bucket returned $bucket"
    exit 1
    ;;
esac

# The store, found by the endpoint the profile names, or created with it: the
# remote store owns no other fact to find it by. The credential is localstack's
# static pair, by value, sealed at its reference by the create; the trust roots
# are the endpoint's own certificate, written by the certs one-shot.
stores=$(get /api/v1/stores) || { log "listing stores failed"; exit 1; }
store=$(first_id "$stores" "\"remote.endpoint\":\"$ENDPOINT\"")
if [ -z "$store" ]; then
    # Localstack's static pair, by value: the access key id, then the secret
    # access key, one line each; nothing that consumes it has landed, so the
    # two-line shape follows the client's own key and secret fields.
    credential=$(printf 'test\ntest' | base64)
    settings=$(printf '"remote.endpoint":"%s","remote.region":"us-east-1","remote.bucket":"dittofs","remote.storage_class":"STANDARD","remote.trust_roots":"%s"' \
        "$ENDPOINT" "$(pem_json "$TRUST_ROOTS_FILE")")
    store=$(call POST /api/v1/stores \
        "{\"spec\":{\"settings\":{$settings},\"credential\":{\"value\":\"$credential\"}}}" \
        -)
fi

# The namespace, found by the store it names, or created bound to it. Its
# prefix names the tree everything of this stack writes inside the bucket.
namespaces=$(get /api/v1/namespaces) || { log "listing namespaces failed"; exit 1; }
namespace=$(first_id "$namespaces" "\"store\":\"$store\"")
if [ -z "$namespace" ]; then
    namespace=$(call POST /api/v1/namespaces \
        "{\"spec\":{\"store\":\"$store\",\"settings\":{\"remote.prefix\":\"compose/\",\"encrypts\":false}}}" \
        "$KEY_NAMESPACE")
fi

# The share, with the evaluation policy: both flavors, the least proof and
# protection, every client admitted, nobody squashed.
# decision: the export squashes nobody, root included, which the share root
# needs in this stack: the root owns the share root, and under any squash a
# freshly mounted client cannot write what it was given root to, so the
# stack looks broken on the first mount. The exemption is worth only what
# this stack reaches: one host, ports bound to the loopback, fixed
# development credentials. Withdraw it the moment any of that stops holding.
share=$(printf '{"spec":{"name":"%s","path":"/%s","namespace":"%s"},'\
'"export_policy":{"flavors":["kerberos","sys"],"min_proof":"none",'\
'"min_protection":"none","read_only":false,"clients":[],"squash":"none",'\
'"smb":{"encrypt":false,"hidden":false,"continuously_available":false,"guest":false,"access_based_enumeration":false},'\
'"manage_gids":false}}' "$SHARE_NAME" "$SHARE_NAME" "$namespace")
call POST /api/v1/shares "$share" "$KEY_SHARE"

log "$SHARE_NAME is exported over NFS and SMB"
