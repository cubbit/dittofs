package known

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/report"
)

// Each of the system scenarios' known entries names where its scenario
// stops, ": line N: <command>", from the ": " dt writes before a stop, and
// the command starts line N of the scenario as the script writes it, which is
// how setup.sh's trace shows it up to its first quote or variable. So a
// scenario's message with that line grades known, and the same message one
// line further on, a stop in setup, which names no line, and the exit status
// alone grade new.
func TestScenarioEntriesNameTheirStopLine(t *testing.T) {
	const root = "../../.."
	data, err := os.ReadFile(filepath.Join(root, "test", "scenarios", "known.yaml"))
	if err != nil {
		t.Fatalf("read the scenarios' known file: %v", err)
	}
	entries, err := Parse("known.yaml", data)
	if err != nil {
		t.Fatalf("parse the scenarios' known file: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("the scenarios' known file has no entries")
	}
	stop := regexp.MustCompile(`^: line ([0-9]+): (.+)$`)
	// message is dt's message for a scenario that exited 1, with where it
	// stopped when where isn't empty.
	message := func(test, where string) string {
		m := fmt.Sprintf("`test/scenarios/setup.sh \"$(basename '%s')\"` exited 1", test)
		if where != "" {
			m += ": " + where
		}
		return m
	}
	for _, e := range entries {
		m := stop.FindStringSubmatch(e.Message)
		if m == nil {
			t.Errorf("%s: message %q names no stop, as \": line N: <command>\"", e.Test, e.Message)
			continue
		}
		n, _ := strconv.Atoi(m[1])
		script, err := os.ReadFile(filepath.Join(root, e.Test))
		if err != nil {
			t.Errorf("%s: %v", e.Test, err)
			continue
		}
		lines := strings.Split(string(script), "\n")
		if n < 1 || n > len(lines) {
			t.Errorf("%s: message %q, but the script has %d lines", e.Test, e.Message, len(lines))
			continue
		}
		line := strings.TrimLeft(lines[n-1], " \t")
		if !strings.HasPrefix(line, m[2]) {
			t.Errorf("%s: message %q, but line %d is %q", e.Test, e.Message, n, line)
			continue
		}
		for _, c := range []struct{ where, grade string }{
			{fmt.Sprintf("line %d: %s", n, line), report.Known},
			{fmt.Sprintf("line %d: %s", n+1, line), report.New},
			{"S=", report.New},
			{"", report.New},
		} {
			tests := []report.Test{{Name: e.Test, Status: report.Failed, Message: message(e.Test, c.where)}}
			Grade(tests, true, entries, map[string]string{})
			if tests[0].Grade != c.grade {
				t.Errorf("%s: %q graded %q, want %q", e.Test, tests[0].Message, tests[0].Grade, c.grade)
			}
		}
	}
}
