package journal

import (
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/registry"
)

// The counted-allocation tests of RFC 1 §9.7 cannot pass with -race, so the
// raced journal-conformance cell excludes them with -skip while the norace
// cell of the unit suite runs them with -run. The raced cell's own later
// commands take more tests out of its first the same way. The check here holds
// the lists together in both directions: a name reaching only -run runs twice, or
// under -race, where it cannot pass, and one reaching only -skip is never run.

// cmdFlag returns the names in the list the command pins after flag, written
// FLAG=^(A|B) among the command's words.
func cmdFlag(t *testing.T, cell *registry.Suite, i int, flag string) string {
	t.Helper()
	for w := range strings.FieldsSeq(cell.Cmd[i].Line) {
		v, ok := strings.CutPrefix(w, flag+"=^(")
		if names, closed := strings.CutSuffix(v, ")"); ok && closed {
			return names
		}
	}
	t.Fatalf("cell %s: its command %d names no %s=^(...) list", cell.Name, i+1, flag)
	return "" // unreachable: the Fatalf above returns never
}

// TestRacedCellRunsEachTestOnce holds the -skip list of the raced cell's first
// command to the norace cell's -run list and then its own later commands'.
func TestRacedCellRunsEachTestOnce(t *testing.T) {
	reg, err := registry.Load(suitesRoot)
	if err != nil {
		t.Fatalf("test/suites.yaml: %v", err)
	}

	raced := reg.Suite("journal-conformance")
	var norace *registry.Suite
	for _, u := range reg.Units(reg.Suite("unit")) {
		if u.Name == "unit/journal-conformance-norace" {
			norace = u
			break
		}
	}
	if raced == nil || len(raced.Cmd) == 0 || norace == nil || len(norace.Cmd) == 0 {
		t.Fatalf("test/suites.yaml: journal-conformance or unit/journal-conformance-norace is gone or runs nothing")
	}

	run := []string{cmdFlag(t, norace, 0, "-run")}
	for i := 1; i < len(raced.Cmd); i++ {
		run = append(run, cmdFlag(t, raced, i, "-run"))
	}
	want := strings.Join(run, "|")
	if got := cmdFlag(t, raced, 0, "-skip"); got != want {
		t.Errorf("journal-conformance's first command skips %s, want what the norace cell and its own later commands run, in order: %s", got, want)
	}
}
