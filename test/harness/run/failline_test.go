package run

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// stopWriter keeps where the last of setup.sh's FAIL lines for its scenario
// says the scenario stopped, without the line's time and logs, however the
// output is split into writes, and nothing from any other line: another
// scenario's FAIL line, one of another shape, one cut short, one inside or
// before other text, or one longer than a FAIL line can be, even when it
// starts with a whole one, though the lines after a long one still count.
// The FAIL lines are setup.sh's own, from real runs.
func TestStopWriter(t *testing.T) {
	const (
		scenario = "10-smb-store-options-xs.sh"
		logs     = " (logs: /var/tmp/dittofs-scenarios/failed/10-smb-store-options-xs.sh/)"
		where    = "line 41: smbclient //127.0.0.1/used -c 'lcd /tmp; put u.bin'"
		atLine   = "FAIL 10-smb-store-options-xs.sh (2026-12-03 06:01:06), " + where + logs + "\n"
		inSetup  = "FAIL 10-smb-store-options-xs.sh (2026-11-30 18:00:33), S=" + logs + "\n"
		other    = "FAIL 11-smb-2stores-same-bucket-xs.sh (2026-12-03 06:01:28), line 27: smbclient //127.0.0.1/x -c 'lcd /tmp/x; put x.bin' (logs: /var/tmp/dittofs-scenarios/failed/11-smb-2stores-same-bucket-xs.sh/)\n"
		podman   = `time="2026-12-03T06:00:03+01:00" level=warning msg="Failed to add pause process to systemd sandbox cgroup: dbus: couldn't determine address of session bus"` + "\n"
	)
	// full is a FAIL line for the scenario exactly failLineMax bytes long,
	// its command padded.
	head := "FAIL " + scenario + " (2026-12-03 06:01:06), "
	long := "line 41: " + strings.Repeat("x", failLineMax-len(head)-len("line 41: ")-len(logs))
	full := head + long + logs
	for _, c := range []struct {
		name, out, want string
	}{
		{"its line, after another", podman + atLine, where},
		{"stopped in setup", inSetup, "S="},
		{"the last of two", inSetup + atLine, where},
		{"another scenario's", other, ""},
		{"its own before another's", atLine + other, where},
		{"without the time", "FAIL " + scenario + ", " + where + logs + "\n", ""},
		{"without the logs", strings.TrimSuffix(atLine, logs+"\n") + "\n", ""},
		{"no end of line", strings.TrimSuffix(atLine, "\n"), ""},
		{"inside another line", "+ echo " + atLine, ""},
		{"before more text", strings.TrimSuffix(atLine, "\n") + " again\n", ""},
		{"as long as one can be", full + "\n", long},
		{"longer, starting with one", full + "z\n", ""},
		{"its line, after a longer one", strings.Repeat("x", failLineMax+1) + "\n" + atLine, where},
	} {
		whole := stopWriter{scenario: scenario}
		_, _ = whole.Write([]byte(c.out))
		bytewise := stopWriter{scenario: scenario}
		for i := range len(c.out) {
			_, _ = bytewise.Write([]byte{c.out[i]})
		}
		for how, got := range map[string]string{"whole": whole.where, "a byte at a time": bytewise.where} {
			if got != c.want {
				t.Errorf("%s, written %s: where %q, want %q", c.name, how, got, c.want)
			}
		}
	}
}

// A line that never ends, as a progress bar redrawn over carriage returns
// is, holds at most failLineMax bytes in the writer, however long it grows.
func TestStopWriterBound(t *testing.T) {
	s := stopWriter{scenario: "10-smb-store-options-xs.sh"}
	redraw := []byte(strings.Repeat("=", failLineMax/2) + "\r")
	for range 8 {
		_, _ = s.Write(redraw)
	}
	if len(s.line) > failLineMax {
		t.Errorf("an unended line of %d bytes holds %d, want at most %d", 8*len(redraw), len(s.line), failLineMax)
	}
}

// A failed test's message keeps where setup.sh's FAIL line for it says it
// stopped, after its exit status and ": ", so a known entry can name that
// stop from the ": " on: the scenario that stops there is known; one that
// stops at another line is new, line 16 under an entry for line 6 among them,
// and so is one whose command holds the entry's text after a word ending in
// "line"; and one whose output holds no FAIL line of its own keeps the exit
// status alone, as every other command's message does.
func TestScenarioMessageNamesItsStop(t *testing.T) {
	failAt := func(scenario, where string) string {
		return "cat <<'EOF'\nFAIL " + scenario + " (2026-12-03 06:01:06), " + where +
			" (logs: /var/tmp/dittofs-scenarios/failed/" + scenario + "/)\nEOF\nexit 1\n"
	}
	entry := func(test, message string) string {
		return "- { test: " + test + ", status: fail, fix: planned, category: feature, reason: r, issue: '#1', message: '" + message + "' }\n"
	}
	const (
		put      = "line 41: smbclient //127.0.0.1/used -c 'lcd /tmp; put u.bin'"
		get      = "line 44: smbclient //127.0.0.1/used -c 'lcd /tmp; get u.bin'"
		at16     = "line 16: smbclient //127.0.0.1/test -c 'mkdir d'"
		baseline = "line 9: echo baseline 6: smbclient //127.0.0.1/test"
		atPut    = ": line 41: smbclient //127.0.0.1/used"
		at6      = ": line 6: smbclient //127.0.0.1/test"
	)
	root, r := repo(t, `suites:
  system: { cmd: "sh {test}", tests: "s/*.sh", known: k.yaml }
`, map[string]string{
		"s/10-a-xs.sh": failAt("10-a-xs.sh", put),
		"s/11-b-xs.sh": failAt("11-b-xs.sh", get),
		"s/12-c-xs.sh": failAt("10-a-xs.sh", put),
		"s/13-d-xs.sh": failAt("13-d-xs.sh", at16),
		"s/14-e-xs.sh": failAt("14-e-xs.sh", baseline),
		"k.yaml": entry("s/10-a-xs.sh", atPut) + entry("s/11-b-xs.sh", atPut) + entry("s/12-c-xs.sh", atPut) +
			entry("s/13-d-xs.sh", at6) + entry("s/14-e-xs.sh", at6),
	})
	rep, _ := runTarget(t, root, r, "system", false)
	want := []string{
		"system > s/10-a-xs.sh: skipped [known] | `sh s/10-a-xs.sh` exited 1: " + put,
		"system > s/11-b-xs.sh: failed [new] | `sh s/11-b-xs.sh` exited 1: " + get,
		"system > s/12-c-xs.sh: failed [new] | `sh s/12-c-xs.sh` exited 1",
		"system > s/13-d-xs.sh: failed [new] | `sh s/13-d-xs.sh` exited 1: " + at16,
		"system > s/14-e-xs.sh: failed [new] | `sh s/14-e-xs.sh` exited 1: " + baseline,
	}
	if got := readSummary(t, filepath.Join(rep.Dir, "summary.json")).cases(); !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// A stop that names the fixture's password, as a command with the password on
// its line would, keeps {password} in its place, as the command shown does.
func TestScenarioStopHidesThePassword(t *testing.T) {
	start, _ := fakeFixture(t, func(context.Context) (fixtureServer, error) { return &fakeServer{}, nil })
	root, r := repo(t, `suites:
  f: { cmd: "sh {test} {password}", tests: "s/*.sh", fixture: { profile: memory, nfs: export } }
`, withBins(map[string]string{
		"go.mod":       goModule["go.mod"],
		"s/10-a-xs.sh": `echo "FAIL 10-a-xs.sh (2026-12-03 06:01:06), line 3: smbclient //127.0.0.1/test -U tester%$1 (logs: /var/tmp/dittofs-scenarios/failed/10-a-xs.sh/)"; exit 1` + "\n",
	}))
	rep, out := runTarget(t, root, r, "f", false, start)
	want := []string{"f > s/10-a-xs.sh: failed [new] | `sh s/10-a-xs.sh {password}` exited 1: line 3: smbclient //127.0.0.1/test -U tester%{password}"}
	if got := readSummary(t, filepath.Join(rep.Dir, "summary.json")).cases(); !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q\n%s", got, want, out)
	}
}
