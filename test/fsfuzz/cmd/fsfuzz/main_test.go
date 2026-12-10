//go:build linux

package main

import (
	"bytes"
	"encoding/xml"
	"flag"
	"os"
	"path/filepath"
	"testing"

	smbfixture "github.com/cubbit/dittofs/test/fsfuzz/fixture/smb"
	"github.com/cubbit/dittofs/test/fsfuzz/fuzz"
)

// `fsfuzz plan --round N` prints round N of the newest generator.
func TestPlanCommand(t *testing.T) {
	var got bytes.Buffer
	if err := planCmd([]string{"--round", "42"}, &got); err != nil {
		t.Fatal(err)
	}
	p, _ := fuzz.Generate("smb", fuzz.LatestGen, 42)
	if got.String() != p.Format() {
		t.Fatalf("got:\n%s\nwant:\n%s", got.String(), p.Format())
	}
}

// A run that leaves --dut out takes the fixture's DUT, so the documented
// replay against a ref fixture still runs.
func TestRunWithoutDUTAcceptsRefFixture(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil { // t.TempDir is 0777 before umask
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "state")
	if err := smbfixture.WriteNotRun(dir, "smb", "ref", "probe"); err != nil {
		t.Fatal(err)
	}
	// The DUT check must stay before the NotRun return: the fixture is not
	// run, so only the check itself can fail this call.
	if code, err := runCmd([]string{"--state", dir, "--proto", "smb", "--from", "1", "--count", "1"}); code != exitNotRun || err != nil {
		t.Errorf("run against a ref fixture without --dut: %d, %v, want %d", code, err, exitNotRun)
	}
}

func TestDUTWasSet(t *testing.T) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.String("dut", "dfs", "")
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if dutWasSet(fs) {
		t.Error("an omitted --dut counts as set")
	}
	if err := fs.Parse([]string{"--dut=ref"}); err != nil {
		t.Fatal(err)
	}
	if !dutWasSet(fs) {
		t.Error("--dut=ref counts as unset")
	}
}

func TestDUTMismatch(t *testing.T) {
	for _, c := range []struct {
		dutSet       bool
		envDut, flag string
		want         bool
	}{
		{false, "ref", "dfs", false}, // the default asserts nothing
		{true, "ref", "ref", false},
		{true, "ref", "dfs", true},
		{true, "dfs", "ref", true},
	} {
		if got := dutMismatch(c.dutSet, c.envDut, c.flag); got != c.want {
			t.Errorf("dutMismatch(%v, %s, %s) = %v, want %v", c.dutSet, c.envDut, c.flag, got, c.want)
		}
	}
}

// dt grades only 75 as not run; a divergence must still fail the run when
// other rounds did not run.
func TestExitCode(t *testing.T) {
	for _, c := range []struct{ failed, notRun, want int }{
		{0, 0, 0}, {1, 0, 1}, {0, 1, 75}, {1, 1, 1},
	} {
		if got := exitCode(c.failed, c.notRun); got != c.want {
			t.Errorf("exitCode(%d failed, %d not run) = %d, want %d", c.failed, c.notRun, got, c.want)
		}
	}
}

// Each round is a JUnit test case read the way dt's junit reader reads one
// (test/harness/run/readers.go): named by its code attribute, failed by a
// failure element, skipped by a skipped one, each with its message.
func TestJUnitRounds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fs-fuzz.xml")
	cases := []junitCase{
		{Code: "round-1", Name: "round-1", Classname: "fs-fuzz"},
		{Code: "round-2", Name: "round-2", Classname: "fs-fuzz", Failure: &junitMessage{Message: "stat:size:dir at step 03"}},
		{Code: "round-3", Name: "round-3", Classname: "fs-fuzz", Skipped: &junitMessage{Message: "not run: tree setup"}},
	}
	if err := writeJUnit(path, cases); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		Message string `xml:"message,attr"`
	}
	var suite struct {
		Cases []struct {
			Code    string  `xml:"code,attr"`
			Failure *result `xml:"failure"`
			Skipped *result `xml:"skipped"`
		} `xml:"testcase"`
	}
	if err := xml.Unmarshal(b, &suite); err != nil {
		t.Fatal(err)
	}
	if len(suite.Cases) != 3 {
		t.Fatalf("%d test cases:\n%s", len(suite.Cases), b)
	}
	c := suite.Cases
	if c[0].Code != "round-1" || c[0].Failure != nil || c[0].Skipped != nil ||
		c[1].Code != "round-2" || c[1].Failure == nil || c[1].Failure.Message != "stat:size:dir at step 03" ||
		c[2].Code != "round-3" || c[2].Skipped == nil || c[2].Skipped.Message != "not run: tree setup" {
		t.Fatalf("read back as %+v from:\n%s", c, b)
	}
}
