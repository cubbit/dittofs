#!/usr/bin/env bash
# The mended tests of names over both protocols and the owed rows, three times each, and with -race.
set -uo pipefail
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}"
trap 'rm -rf "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
NEW="TestAnNFSChangeReachesAnSMBWatch|TestAnOpenOverNFSKeepsItsDirectorysNameOverSMB|TestAnAttributeIsTheSameFileOverBoth|TestAMemberActsOnAnothersFile|TestADirectoryMarkedForDeletionKeepsItsNameOverNFS|TestAReadOnlyMarkerSetOverSMBHoldsOverNFS|TestAHandleDoesWhatItWasOpenedForAlone|TestABackupHandleDoesWhatItWasOpenedForAlone|TestADeleteOnCloseTheDirectoryRefusesIsCounted"
T="$NEW|TestANameIsReadAsEachProtocolSpellsIt|TestALinkMadeOverNFSIsReadOverSMB|TestACreateWaitsOutTheNodesGrace|TestAShareRemovedEndsWhatWaitsOnIt"
go vet ./internal/node/; echo "== vet exit $?"
for x in ${NEW//|/ }; do go test -count=3 -run "^$x\$" -v ./internal/node/ 2>&1 | grep -vE "level=|^=== (RUN|PAUSE|CONT)" | head -60 | cut -c1-700; echo "== $x exit ${PIPESTATUS[0]}"; done
go test -race -count=2 -run "^($T)\$" ./internal/node/ 2>&1 | grep -v level= | tail -80 | cut -c1-600; echo "== race exit ${PIPESTATUS[0]}"
