#!/bin/sh
# release-latest.sh TAG reads the repository's tags on stdin, as names or as
# git ls-remote lines, and prints for GITHUB_ENV whether TAG is the highest
# final version (vX.Y.Z, nothing else) of all, of its major and of its minor.
#
# It exits 1, printing nothing for GITHUB_ENV, when stdin holds no final tag.
#
# Each release job runs it right before it publishes, so a re-run of a failed
# job decides again against the tags as they are then.
set -eu

tag="$1"
finals="$(sed 's|.*refs/tags/||' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' || true)"
# An empty list means the tag listing failed: refuse rather than answer false.
[ -n "$finals" ] || { echo "release-latest: no final vX.Y.Z tag on stdin" >&2; exit 1; }

# top PREFIX prints the highest final tag that starts with PREFIX.
top() {
  printf '%s\n' "$finals" | grep -E "^$(printf '%s' "$1" | sed 's/\./\\./g')" | sort -V | tail -n 1
}

ver="${tag#v}"
major="${ver%%.*}"
minor="${ver#*.}"; minor="${minor%%.*}"

latest=false latest_major=false latest_minor=false
[ "$tag" = "$(top v)" ] && latest=true
[ "$tag" = "$(top "v$major.")" ] && latest_major=true
[ "$tag" = "$(top "v$major.$minor.")" ] && latest_minor=true

echo "$tag: latest $latest, of v$major $latest_major, of v$major.$minor $latest_minor" >&2
echo "IS_LATEST=$latest"
echo "IS_LATEST_MAJOR=$latest_major"
echo "IS_LATEST_MINOR=$latest_minor"
