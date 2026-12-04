#!/bin/sh
# credgrep.sh FILE NAME: the check a run against a production S3 service passes before its output
# is printed or kept. It exits 0 when FILE holds neither credential of the DITTOFS_TEST_S3_*
# variables, raw or URL-encoded, no signature and no DITTOFS_TEST_S3_PLANT; 1 when it holds one,
# saying so under NAME alone; and 2 when the grep itself fails. The caller deletes FILE on any
# exit but 0. The patterns reach grep on its standard input, never its arguments, which other
# users of the host can read; an empty variable gives no pattern, since an empty one matches
# every line. remote-service and remote-bench run it.
set -u

file=$1
name=$2

patterns() {
	printf '%s\n' Signature= SignatureProvided
	for v in "${DITTOFS_TEST_S3_ACCESS_KEY_ID:-}" "${DITTOFS_TEST_S3_SECRET_ACCESS_KEY:-}" "${DITTOFS_TEST_S3_PLANT:-}"; do
		test -n "$v" || continue
		printf '%s\n' "$v"
		printf '%s\n' "$v" | sed 's/%/%25/g; s/+/%2B/g; s|/|%2F|g; s/=/%3D/g'
		printf '%s\n' "$v" | sed 's/%/%25/g; s/+/%2b/g; s|/|%2f|g; s/=/%3d/g'
	done
}

patterns | grep -qF -f - "$file"
case $? in
0) echo "credgrep.sh: a credential, a signature or the planted string is in $name, deleted unprinted" >&2; exit 1 ;;
1) exit 0 ;;
*) echo "credgrep.sh: the grep of $name for credentials failed, so it is deleted unprinted" >&2; exit 2 ;;
esac
