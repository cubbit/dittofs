package run

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/report"
)

// fuzzes finds go test's -fuzz flag in a line or a script, and not the
// flags that only tune a fuzz run.
func TestFuzzes(t *testing.T) {
	for _, c := range []struct {
		text string
		want bool
	}{
		{"go test -run=^$ -fuzz=^FuzzLZ4Decode$ -fuzztime=5m ./pkg/transform/compress/lz4/", true},
		{`t=FuzzGet; p=./pkg/remote/codec/; go test -run=^$ -fuzz="^$t$" -fuzztime=5m $p`, true},
		{"go test -fuzz FuzzX ./p/", true},
		{"./p.test -test.fuzz=FuzzX", true},
		{"go test\n\t-fuzz=FuzzX ./p/", true},
		{"go test -race ./...", false},
		{"go test -fuzztime=5m -fuzzminimizetime=0 ./p/", false},
		{"go test -tags=journal_plant_fuzz -run=^TestJournalFuzzFindsPlantedBug$ ./pkg/journal/", false},
		{"echo nofuzz=1", false},
	} {
		if got := fuzzes(c.text); got != c.want {
			t.Errorf("fuzzes(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}

// idleFuzz keeps why a fuzzing command fuzzed nothing from go test's own
// lines, plain or quoted in -json's output, however they are split into
// writes, and finds nothing in a run that fuzzed.
func TestIdleFuzz(t *testing.T) {
	const (
		gone    = "no fuzz test matches its -fuzz pattern"
		noTests = "its package has no test files"
	)
	for _, c := range []struct {
		name, out, want string
	}{
		{"target gone", "testing: warning: no fuzz tests to fuzz\nPASS\nok  \texample.com/a\t0.003s\n", gone},
		{"target gone, -json", `{"Action":"output","Package":"example.com/a","Output":"testing: warning: no fuzz tests to fuzz\n"}` + "\n", gone},
		{"no test files", "?   \texample.com/b\t[no test files]\n", noTests},
		{"no test files, -json", `{"Action":"output","Package":"example.com/b","Output":"?   \texample.com/b\t[no test files]\n"}` + "\n", noTests},
		{"after a long run's output", strings.Repeat("fuzz: elapsed: 3s, execs: 1 (0/sec)\n", 512) + "testing: warning: no fuzz tests to fuzz\n", gone},
		{"fuzzed", "fuzz: elapsed: 0s, gathering baseline coverage: 0/1 completed\nfuzz: elapsed: 3s, execs: 9000 (3000/sec), new interesting: 0 (total: 1)\nPASS\nok  \texample.com/a\t3.1s\n", ""},
	} {
		whole := idleFuzz{}
		_, _ = whole.Write([]byte(c.out))
		bytewise := idleFuzz{}
		for i := range len(c.out) {
			_, _ = bytewise.Write([]byte{c.out[i]})
		}
		for how, got := range map[string]string{"whole": whole.why, "a byte at a time": bytewise.why} {
			if got != c.want {
				t.Errorf("%s, written %s: why %q, want %q", c.name, how, got, c.want)
			}
		}
		if len(bytewise.tail) >= idleMarkMax {
			t.Errorf("%s, written a byte at a time: the writer holds %d bytes, want fewer than %d", c.name, len(bytewise.tail), idleMarkMax)
		}
	}
}

// A fuzz line whose target is gone, or whose package has no test files left,
// fails its cell, though go test exits 0 for both; a line that fuzzes its
// target passes, and so does a command that names no -fuzz, whatever go test
// prints for it. Each runs the real go test over a module of its own.
func TestFuzzLineThatFuzzesNothingFails(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and fuzzes a module with the real go test")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH")
	}
	root, r := repo(t, `suites:
  gone: { cmd: "go test -run=^$ -fuzz=^FuzzGone$ -fuzztime=1x ./a/" }
  gone-sh: { cmd: { sh: 't=FuzzGone; go test -run=^$ -fuzz="^$t$" -fuzztime=1x ./a/' } }
  empty: { cmd: "go test -run=^$ -fuzz=^FuzzHere$ -fuzztime=1x ./b/" }
  here: { cmd: "go test -run=^$ -fuzz=^FuzzHere$ -fuzztime=1x -parallel=1 ./a/" }
  plain: { cmd: "go test ./b/" }
`, map[string]string{
		"go.mod":      "module example.com/fz\n\ngo 1.21\n",
		"a/a.go":      "package a\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc FuzzHere(f *testing.F) {\n\tf.Add(byte(0))\n\tf.Fuzz(func(t *testing.T, b byte) {})\n}\n",
		"b/b.go":      "package b\n",
	})
	// The module is its own, not the repository's.
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOTOOLCHAIN", "local")
	for _, c := range []struct {
		suite, result, note string
	}{
		{"gone", report.Failed, "fuzzed nothing: no fuzz test matches its -fuzz pattern"},
		{"gone-sh", report.Failed, "fuzzed nothing: no fuzz test matches its -fuzz pattern"},
		{"empty", report.Failed, "fuzzed nothing: its package has no test files"},
		{"here", report.Passed, ""},
		{"plain", report.Passed, ""},
	} {
		rep, out := runTarget(t, root, r, c.suite, false)
		o := rep.Outcomes[0]
		if o.Result != c.result || (c.note != "" && !strings.Contains(o.Note, c.note)) || (c.note == "" && o.Note != "") {
			t.Errorf("%s: result %s, note %q; want %s, note holding %q\n%s", c.suite, o.Result, o.Note, c.result, c.note, out)
		}
	}
}
