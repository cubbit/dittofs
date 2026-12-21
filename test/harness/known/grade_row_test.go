package known

import (
	"os"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/test/harness/report"
)

// TestGradeCoversAKnownRowWithNoisyOutput pins the grading of one real
// known.yaml row end to end: the file parses, the row matches its test by
// exact name, and a failure whose message is the row's — bare, framed with
// the file line, or carrying noise after it, as a raced cell run's output
// does — grades Known, never New. A regression here would mute nothing and
// fail every later grade: the known rows would read as new failures in the
// cells while their tests keep failing for the listed reason.
func TestGradeCoversAKnownRowWithNoisyOutput(t *testing.T) {
	// The row pinned is a live one: landed Release turned the row this pin
	// first named (TestRFC1A_Refusal, "stub: Release") green, so it moved out
	// of the known file and the pin moved to a failure the journal still
	// serves. Landed Verify has since turned the row it named next
	// (TestRFC28C_TrailerTorn, "stub: Inspect.Verify") green too, so the pin
	// moved again the same way. The net-of-overhead candidacy floor turned the
	// row it named next (TestRFC1B_IndexBoundRefuses) green too, so the pin
	// moved again. The seal at the limit's headroom draws landed, so the pin
	// moved to the zero-slot row. That row landed too, so the pin moved to the
	// superseded-v6 row. Re-pin it whenever the row it names lands.
	const row = "TestRFC28Reconcile_V6NeverServed"
	const why = "the superseded v6 is served as current"

	data, err := os.ReadFile("../../../test/journal/known.yaml")
	if err != nil {
		t.Fatalf("read the journal's known file: %v", err)
	}
	entries, perr := Parse("known.yaml", data)
	if perr != nil {
		t.Fatalf("parse the journal's known file: %v", perr)
	}
	if !slices.ContainsFunc(entries, func(e Entry) bool { return e.Test == row && e.Message == why }) {
		t.Fatalf("the known file holds no %s row with the message %q", row, why)
	}

	for _, tc := range []struct{ name, message string }{
		{"bare", why},
		{"framed", "    rfc1_a_test.go:700: " + why},
		{"noise follows", why + "\nWARNING: DATA RACE at 0x00"},
		{"noise after framing", "\n    another line\n" + why + "\n=== RUN Extra"},
	} {
		tests := []report.Test{{Name: row, Status: report.Failed, Message: tc.message}}
		Grade(tests, true, entries, map[string]string{})
		if tests[0].Grade != report.Known {
			t.Errorf("%s: %q graded %q, want %q: a known row's own message must grade Known", tc.name, tc.message, tests[0].Grade, report.Known)
		}
	}
}
