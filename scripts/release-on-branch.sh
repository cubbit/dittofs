#!/bin/sh
# release-on-branch.sh TAG COMMIT exits 0 when COMMIT, the commit TAG names,
# is on the branch TAG is released from: origin/main for a final vX.Y.Z,
# origin/develop for an rc vX.Y.Z-rcN. It refuses every other tag, a commit
# off that branch, and a branch the repository does not hold, so the caller
# fetches both branches first.
#
# release.yml runs it before any job that builds or publishes, so a final
# tag on a commit main does not hold is never published, and never as
# "latest". release.sh and hotfix.sh push the branches before the tag.
set -eu

tag="$1"
commit="$2"

if printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
	branch=main
elif printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+-rc[0-9]+$'; then
	branch=develop
else
	echo "::error::$tag is neither a final vX.Y.Z nor an rc vX.Y.Z-rcN: not released"
	exit 1
fi

git rev-parse --verify --quiet "refs/remotes/origin/$branch" >/dev/null || {
	echo "::error::origin/$branch is not fetched: cannot check $tag"
	exit 1
}

git merge-base --is-ancestor "$commit" "refs/remotes/origin/$branch" || {
	echo "::error::$tag names $commit, which origin/$branch does not hold: not released"
	exit 1
}

echo "$tag: $commit is on origin/$branch"
