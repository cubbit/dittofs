#!/bin/sh
# Runs one xfstests test or more against the fixture's NFSv4.2 export, with
# the test export and scratch export on subdirectories of the share, and
# rewrites the JUnit XML with the test name as its code for dt's reader.
set -u

tools=$1
shift

work=$(mktemp -d /tmp/xfstests.XXXXXX)
export SCRATCH_MNT="$work/scratch"
export HOST_OPTIONS="$work/local.config"
: > "$HOST_OPTIONS"

cleanup() {
	umount "$TEST_DIR" 2>/dev/null || true
	umount "$SCRATCH_MNT" 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT

mkdir -p "$TEST_DIR" "$SCRATCH_MNT" "$MOUNT_DIR/scratch"
chmod 0777 "$TEST_DIR" "$MOUNT_DIR/scratch"
rm -f "$RESULT_BASE/result.xml"

"$tools/bin/xfstests-check" --fs nfs -R xunit "$@"
status=$?

if [ -f "$RESULT_BASE/result.xml" ]; then
	sed -i 's/<testcase classname="xfstests\.\([^"]*\)" name="\([^"]*\)"/<testcase code="\2" classname="xfstests.\1" name="\2"/' \
		"$RESULT_BASE/result.xml"
fi
exit "$status"
