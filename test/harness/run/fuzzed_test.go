package run

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/report"
)

// fuzzes finds go test's -fuzz flag in a line or a script, quoted or not,
// and not the flags that only tune a fuzz run.
func TestFuzzes(t *testing.T) {
	for _, c := range []struct {
		text string
		want bool
	}{
		{"go test -run=^$ -fuzz=^FuzzLZ4Decode$ -fuzztime=5m ./pkg/transform/compress/lz4/", true},
		{`t=FuzzGet; p=./pkg/remote/codec/; go test -run=^$ -fuzz="^$t$" -fuzztime=5m $p`, true},
		{`go test -run=^$ "-fuzz=^$t$" $p`, true},
		{"go test '-fuzz=^FuzzX$' ./p/", true},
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

// fuzzWatch finds the fuzzer's progress line, plain or quoted in -json's
// output, however the output is split into writes, and nothing in what go
// test prints for a -fuzz that fuzzed nothing.
func TestFuzzWatch(t *testing.T) {
	for _, c := range []struct {
		name, out string
		want      bool
	}{
		{"fuzzed", "fuzz: elapsed: 0s, gathering baseline coverage: 0/1 completed\nfuzz: elapsed: 3s, execs: 9000 (3000/sec), new interesting: 0 (total: 1)\nPASS\nok  \texample.com/a\t3.1s\n", true},
		{"fuzzed, -json", `{"Action":"output","Package":"example.com/a","Output":"fuzz: elapsed: 0s, gathering baseline coverage: 0/1 completed\n"}` + "\n", true},
		{"fuzzed, after a long output", strings.Repeat("=== RUN   TestX\n", 512) + "fuzz: elapsed: 0s, execs: 1\n", true},
		{"target gone", "testing: warning: no fuzz tests to fuzz\nPASS\nok  \texample.com/a\t0.003s\n", false},
		{"no fuzz test left", "PASS\nok  \texample.com/c\t0.002s\n", false},
		{"no test files", "?   \texample.com/b\t[no test files]\n", false},
	} {
		whole := fuzzWatch{}
		_, _ = whole.Write([]byte(c.out))
		bytewise := fuzzWatch{}
		for i := range len(c.out) {
			_, _ = bytewise.Write([]byte{c.out[i]})
		}
		for how, got := range map[string]bool{"whole": whole.fuzzed, "a byte at a time": bytewise.fuzzed} {
			if got != c.want {
				t.Errorf("%s, written %s: fuzzed %v, want %v", c.name, how, got, c.want)
			}
		}
		if len(bytewise.tail) >= len(fuzzProgress) {
			t.Errorf("%s, written a byte at a time: the writer holds %d bytes, want fewer than %d", c.name, len(bytewise.tail), len(fuzzProgress))
		}
	}
}

// A fuzz line that fuzzes nothing fails its cell, though go test exits 0 for
// it: its target gone beside another fuzz test, its package left with tests
// but no fuzz test, or with no test files, or its target skipping before it
// fuzzes. A line that fuzzes its target passes, and so does a command that
// names no -fuzz. Each runs the real go test over a module of its own.
func TestFuzzLineThatFuzzesNothingFails(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and fuzzes a module with the real go test")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH")
	}
	const fuzzTest = "package %s\n\nimport \"testing\"\n\nfunc Fuzz%s(f *testing.F) {\n\tf.Add(byte(0))\n\t%sf.Fuzz(func(t *testing.T, b byte) {})\n}\n"
	root, r := repo(t, `suites:
  gone: { cmd: "go test -run=^$ -fuzz=^FuzzGone$ -fuzztime=1x ./a/" }
  gone-sh: { cmd: { sh: 't=FuzzGone; go test -run=^$ -fuzz="^$t$" -fuzztime=1x ./a/' } }
  no-fuzz-test: { cmd: "go test -run=^$ -fuzz=^FuzzHere$ -fuzztime=1x ./c/" }
  no-test-files: { cmd: "go test -run=^$ -fuzz=^FuzzHere$ -fuzztime=1x ./b/" }
  skips: { cmd: "go test -run=^$ -fuzz=^FuzzSkip$ -fuzztime=1x ./d/" }
  here: { cmd: "go test -run=^$ -fuzz=^FuzzHere$ -fuzztime=1x -parallel=1 ./a/" }
  plain: { cmd: "go test ./b/ ./c/" }
`, map[string]string{
		"go.mod":      "module example.com/fz\n\ngo 1.21\n",
		"a/a.go":      "package a\n",
		"a/a_test.go": fmt.Sprintf(fuzzTest, "a", "Here", ""),
		"b/b.go":      "package b\n",
		"c/c.go":      "package c\n",
		"c/c_test.go": "package c\n\nimport \"testing\"\n\nfunc TestC(t *testing.T) {}\n",
		"d/d.go":      "package d\n",
		"d/d_test.go": fmt.Sprintf(fuzzTest, "d", "Skip", "f.Skip(\"not here\")\n\t"),
	})
	// The module is its own, not the repository's.
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOTOOLCHAIN", "local")
	const idle = `fuzzed nothing: go test printed no "fuzz: elapsed:" line`
	for _, c := range []struct {
		suite, result, note string
	}{
		{"gone", report.Failed, idle},
		{"gone-sh", report.Failed, idle},
		{"no-fuzz-test", report.Failed, idle},
		{"no-test-files", report.Failed, idle},
		{"skips", report.Failed, idle},
		{"here", report.Passed, ""},
		{"plain", report.Passed, ""},
	} {
		rep, out := runTarget(t, root, r, c.suite, false)
		o := rep.Outcomes[0]
		if o.Result != c.result || !strings.Contains(o.Note, c.note) || (c.note == "" && o.Note != "") {
			t.Errorf("%s: result %s, note %q; want %s, note holding %q\n%s", c.suite, o.Result, o.Note, c.result, c.note, out)
		}
	}
}
