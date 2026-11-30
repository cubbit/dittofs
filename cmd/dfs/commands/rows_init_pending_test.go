//go:build unix && init_rows_pending

package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The tests in this file assert a start's refusals of the node-id copies as
// they should be, and are known failures until the start reads the copies
// before it opens anything: today the start reads them only after opening
// the store, so it names one journal directory where both should be named,
// and the store's own files change before it refuses. Each failure is listed
// in test/dfs/known.yaml. The change that turns a test's refusal green
// removes its entry there and returns the test to rows_init_test.go. The
// three cases of TestInitRowBadCopyLeavesEveryFile are rows of
// TestInitRowBadCopyRefuses already: when they go green, take the snapshot of
// the whole installation there in place of in.journals(t), so one table holds
// the error text and the untouched files, and delete the duplicate.

// namesBoth fails t unless the start over in refused, its first error naming
// both journal directories and holding want, and every file under the
// installation, the store's included, byte-equal to before.
func (in twoDevices) namesBoth(t *testing.T, config, want string, before map[string]string) {
	t.Helper()

	code, _, log := refusedWith(t, config)

	if line := firstError(log); code == 0 || !strings.Contains(line, want) ||
		!strings.Contains(line, in.first) || !strings.Contains(line, in.second) {
		t.Errorf(
			"dfs start: exit %d, error %q\nwant non-zero, %q, naming %s and %s",
			code,
			line,
			want,
			in.first,
			in.second,
		)
	}

	if after := snapshot(t, in.dir); !maps(before, after) {
		t.Errorf(
			"files under the installation changed by the refusal: %d before, %d after",
			len(before),
			len(after),
		)
	}
}

// Two journal directories whose node-id copies differ, both well formed:
// the start refuses, naming both directories, and leaves every file as it
// was.
func TestInitRowTwoCopiesDifferRefuses(t *testing.T) {
	in := installTwo(t, nodeUUID)

	other := encodedNodeID(uuid.MustParse(otherNode))
	if err := os.WriteFile(filepath.Join(in.second, "node-id"), other, 0o600); err != nil {
		t.Fatal(err)
	}

	in.namesBoth(t, in.config, "node-id copies differ", snapshot(t, in.dir))
}

// The node's identity changed in the bootstrap, both copies naming the old
// one: the start refuses, naming the directories, and leaves every copy, and
// every other file, as it was.
func TestInitRowIdentityChangedRefuses(t *testing.T) {
	in := installTwo(t, nodeUUID)
	b := in.b
	b.node = otherNode
	config := withJournals(t, in.dir, b, in.first, in.second)

	in.namesBoth(t, config, "node-id", snapshot(t, in.dir))
}

// A truncated copy and a flipped one, the flipped one in either directory,
// refuse the start before anything is opened: every file under the
// installation, the store's included, is byte-equal before and after.
func TestInitRowBadCopyLeavesEveryFile(t *testing.T) {
	good := encodedNodeID(uuid.MustParse(nodeUUID))
	for _, tc := range []struct {
		name   string
		copy   []byte
		second bool
	}{
		{"truncated", good[:23], false},
		{"one byte flipped", flipped(good, 9), false},
		{"one byte flipped in the second", flipped(good, 9), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := installTwo(t, nodeUUID)

			bad := in.first
			if tc.second {
				bad = in.second
			}

			if err := os.WriteFile(filepath.Join(bad, "node-id"), tc.copy, 0o600); err != nil {
				t.Fatal(err)
			}

			before := snapshot(t, in.dir)

			if code, _, log := refusedWith(t, in.config); code == 0 {
				t.Fatalf("dfs start with a %s copy: exit 0, want refused:\n%s", tc.name, log)
			}

			if after := snapshot(t, in.dir); !maps(before, after) {
				t.Errorf(
					"files under the installation changed by the refusal: %d before, %d after",
					len(before),
					len(after),
				)
			}
		})
	}
}
