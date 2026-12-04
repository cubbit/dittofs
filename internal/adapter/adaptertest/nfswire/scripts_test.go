package nfswire

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// recordingDir is where knfsd's recordings of the scripts are committed,
// from this package's directory: nfs-wire.sh record's output.
const recordingDir = "../../../../test/pcap-corpus/nfs-wire"

// The lines no reference recording may hold, each of which would diff on
// the node with no divergence to name it: grace's status, which knfsd
// answers until its grace period ends after a restart, as tshark spells it;
// a delegation granted, whose recall flag tshark nests under OPEN's
// delegation type; and a callback's operation.
var tainted = []string{
	"=ERR_GRACE (10013)",
	"nfs.open.delegation_type/nfs.recall",
	"nfs.cb.operation",
}

// TestEachScriptHasItsRecording reads every registered script's knfsd
// recording: it must exist, hold every label the script declares, and hold
// no line of tainted. A step added to a script without recording it again,
// a recording from another script, or one made in grace or with a
// delegation, fails here, naming the script.
func TestEachScriptHasItsRecording(t *testing.T) {
	for _, name := range slices.Sorted(maps.Keys(scripts)) {
		path := filepath.Join(recordingDir, name+".reference.skel")
		skel, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s has no recording: %v", name, err)
			continue
		}
		if missing := missingLabels(skel, scripts[name].labels); len(missing) > 0 {
			t.Errorf("%s's recording %s lacks the labels %q", name, path, missing)
		}
		for _, line := range strings.Split(string(skel), "\n") {
			for _, bad := range tainted {
				if strings.Contains(line, bad) {
					t.Errorf("%s's recording holds %q, in %q", name, bad, line)
				}
			}
		}
	}
}
