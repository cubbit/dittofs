//go:build linux

package main

import (
	"bytes"
	"encoding/xml"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	nfsfixture "github.com/cubbit/dittofs/test/fsfuzz/fixture/nfs"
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
		{Code: "round-1", Name: "round-1", Classname: "fs-fuzz", Time: "1.250"},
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
			Time    string  `xml:"time,attr"`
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
	if c[0].Code != "round-1" || c[0].Time != "1.250" || c[0].Failure != nil || c[0].Skipped != nil ||
		c[1].Code != "round-2" || c[1].Failure == nil || c[1].Failure.Message != "stat:size:dir at step 03" ||
		c[2].Code != "round-3" || c[2].Skipped == nil || c[2].Skipped.Message != "not run: tree setup" {
		t.Fatalf("read back as %+v from:\n%s", c, b)
	}
}

// A reference control starts with no known list, so a DittoFS divergence cannot
// hide a control failure; an explicit file still applies, is checked against
// the protocol's mount domain, and a DittoFS side reads its protocol's list.
func TestLoadKnown(t *testing.T) {
	repo := t.TempDir()
	known := filepath.Join(repo, "test", "fsfuzz", "known-smb.yaml")
	if err := os.MkdirAll(filepath.Dir(known), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(known, []byte("divergences:\n  - signature: x\n    reason: accepted\n    issue: \"#1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := loadKnown("ref", "smb", "", repo)
	if err != nil || got != nil {
		t.Errorf("ref with no explicit file = %v, %v; want nil, nil", got, err)
	}
	if got, err := loadKnown("dfs", "nfs", "", repo); err != nil || got == nil {
		t.Errorf("dfs nfs known: %v, %v", got, err)
	}
	if got, err := loadKnown("dfs", "smb", "", repo); err != nil || !got.Match("x", nil) {
		t.Errorf("dfs default path = %v, %v; want the entry", got, err)
	}
	if got, err := loadKnown("ref", "smb", known, repo); err != nil || !got.Match("x", nil) {
		t.Errorf("ref with an explicit file = %v, %v; want the entry", got, err)
	}
	if _, err := loadKnown("dfs", "nfs", filepath.Join(repo, "missing.yaml"), repo); err == nil {
		t.Error("a missing explicit known file was accepted")
	}
	bad := filepath.Join(repo, "bad-nfs.yaml")
	if err := os.WriteFile(bad, []byte("divergences:\n  - signature: stat:size:dir\n    reason: accepted\n    issue: \"#1\"\n    where: {cache: strict}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadKnown("dfs", "nfs", bad, repo); err == nil || !strings.Contains(err.Error(), "not a nfs mount value") {
		t.Errorf("a where outside the NFS mount domain: %v", err)
	}
}

// artifactExec checks, on every replay, that the failing round is already on disk.
type artifactExec struct {
	t       *testing.T
	reports string
	junit   string
	round   uint64
	res     *fuzz.Result
	calls   int
}

func (e *artifactExec) Run(p *fuzz.Plan) *fuzz.Result {
	e.calls++
	dir := filepath.Join(e.reports, fmt.Sprintf("round-%d", e.round))
	if _, err := os.Stat(filepath.Join(dir, "original.plan")); err != nil {
		e.t.Errorf("replay %d: the report was not on disk: %v", e.calls, err)
	}
	if _, err := os.Stat(e.junit); err != nil {
		e.t.Errorf("replay %d: the JUnit case was not on disk: %v", e.calls, err)
	}
	return e.res
}

// A failing round's JUnit case and original report exist before the first
// stability replay, and the returned case names the report.
func TestHandleDivergenceWritesBeforeReplay(t *testing.T) {
	p, err := fuzz.Generate("smb", fuzz.LatestGen, 42)
	if err != nil {
		t.Fatal(err)
	}
	res := &fuzz.Result{Plan: p, Diverge: &fuzz.Divergence{Step: "03", Sig: "open:errno:EACCES/OK"}}
	reports, junit := t.TempDir(), filepath.Join(t.TempDir(), "junit.xml")
	x := &artifactExec{t: t, reports: reports, junit: junit, round: p.Round, res: res}
	tc := junitCase{Code: "round-42", Name: "round-42", Failure: &junitMessage{Message: "diverges"}}
	got, err := handleDivergence(x, res, p, tc, nil, junit, reports, false, failureMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if x.calls < 2 {
		t.Errorf("stability replayed %d times, want at least 2", x.calls)
	}
	if !strings.Contains(got.Failure.Message, "report ") {
		t.Errorf("junit message %q does not name the report", got.Failure.Message)
	}
	b, err := os.ReadFile(junit)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); !strings.Contains(s, "round-42") || !strings.Contains(s, "<failure") {
		t.Errorf("junit before the replay = %q, want the failing case", s)
	}
}

func TestFixtureDefaultsPerProtocol(t *testing.T) {
	for _, tc := range []struct{ proto, want string }{
		{"", "/var/tmp/fsfuzz"},
		{"smb", "/var/tmp/fsfuzz"},
		{"nfs", "/var/tmp/fsfuzz-nfs"},
	} {
		args := []string{}
		if tc.proto != "" {
			args = append(args, "--proto", tc.proto)
		}
		c, f := fixtureConfig(flag.NewFlagSet("fixture", flag.ContinueOnError), args)
		if c.State != tc.want {
			t.Fatalf("proto %q: smb state %q, want %q", tc.proto, c.State, tc.want)
		}
		if got := nfsConfig(f).State; got != tc.want {
			t.Fatalf("proto %q: nfs state %q, want %q", tc.proto, got, tc.want)
		}
	}
}

// The coverage table lists every domain value the run's generator can draw,
// including the ones a run never drew.
func TestCoverageNamesDrawnAndUndrawn(t *testing.T) {
	c := newCoverage("smb", 2)
	c.record(nil, &fuzz.Result{})
	c.record(map[string]string{"cache": "strict"}, &fuzz.Result{})
	dir := t.TempDir()
	if err := c.write(dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "mount-options.txt"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !bytes.Contains(b, []byte("cache")) || !bytes.Contains(b, []byte("strict")) {
		t.Fatalf("drawn value missing:\n%s", s)
	}
	if !bytes.Contains(b, []byte("(never drawn)")) {
		t.Fatalf("no never-drawn marker:\n%s", s)
	}
	if !bytes.Contains(b, []byte("2 rounds")) {
		t.Fatalf("round count missing:\n%s", s)
	}
	// Generator 2 cannot draw the dialect, so its row is not reported as a gap.
	if bytes.Contains(b, []byte("vers")) {
		t.Fatalf("a gen 2 run listed the dialect it cannot draw:\n%s", s)
	}
}

// A run records round and remount timings, splitting same-set rounds from
// the first round after an option-set change.
func TestCoverageWritesRoundTiming(t *testing.T) {
	c := newCoverage("smb", 4)
	c.record(nil, &fuzz.Result{Duration: 4 * time.Second})
	c.record(nil, &fuzz.Result{Duration: 6 * time.Second})
	c.record(map[string]string{"cache": "none"}, &fuzz.Result{Duration: 7 * time.Second, Remount: 2 * time.Second, Remounted: true})
	dir := t.TempDir()
	if err := c.write(dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "mount-options.txt"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{
		"# round timing, smb: 3 timed rounds, 1 remount",
		"same-set round           n=2 median=5.000s p90=6.000s",
		"first-after-change round n=1 median=7.000s p90=7.000s",
		"remount hook             n=1 median=2.000s p90=2.000s",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("timing report missing %q:\n%s", want, s)
		}
	}
}

// A generator with no drawable options still reports round timings, and a
// round that failed or diverged is left out of the timing classes.
func TestCoverageWritesTimingWithoutOptions(t *testing.T) {
	c := newCoverage("smb", 1)
	c.opts = nil
	c.record(nil, &fuzz.Result{Duration: 3 * time.Second})
	c.record(nil, &fuzz.Result{Duration: time.Second, Err: fmt.Errorf("not run")})
	c.record(nil, &fuzz.Result{Duration: time.Second, Diverge: &fuzz.Divergence{Sig: "x"}})
	c.record(nil, &fuzz.Result{Duration: time.Second, Known: []string{"known"}})
	dir := t.TempDir()
	if err := c.write(dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "mount-options.txt"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, "# round timing, smb: 1 timed round, 0 remounts") ||
		!strings.Contains(s, "same-set round           n=1 median=3.000s p90=3.000s") {
		t.Fatalf("timing report without options:\n%s", s)
	}
	if strings.Contains(s, "# mount-option coverage") {
		t.Fatalf("gen 1 reported a mount-option table:\n%s", s)
	}
}

// writeTiming reports n=0 and uses nearest-rank p90 and the mean of the two
// middle values for an even median.
func TestWriteTimingStatistics(t *testing.T) {
	var b strings.Builder
	writeTiming(&b, "empty", nil)
	var one strings.Builder
	writeTiming(&one, "one", []time.Duration{time.Second})
	ds := []time.Duration{4 * time.Second, 1 * time.Second, 3 * time.Second, 2 * time.Second}
	var even strings.Builder
	writeTiming(&even, "even", ds)
	// Ten values: the nearest-rank p90 is the ninth, not the largest.
	var tenDs []time.Duration
	for i := 10; i >= 1; i-- {
		tenDs = append(tenDs, time.Duration(i)*time.Second)
	}
	var ten strings.Builder
	writeTiming(&ten, "ten", tenDs)
	if !strings.Contains(b.String(), "empty                    n=0") ||
		!strings.Contains(one.String(), "n=1 median=1.000s p90=1.000s") ||
		!strings.Contains(even.String(), "n=4 median=2.500s p90=4.000s") ||
		!strings.Contains(ten.String(), "n=10 median=5.500s p90=9.000s") {
		t.Errorf("timings:\n%s\n%s\n%s\n%s", b.String(), one.String(), even.String(), ten.String())
	}
}

// The coverage table reports the options the run's generator introduced, and
// not those a later one did.
func TestCoverageNamesGeneratorFourOptions(t *testing.T) {
	read := func(gen int) string {
		c := newCoverage("smb", gen)
		c.record(nil, &fuzz.Result{})
		dir := t.TempDir()
		if err := c.write(dir); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "mount-options.txt"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	four := read(4)
	for _, want := range []string{"mfsymlinks", "sfu"} {
		if !strings.Contains(four, want) {
			t.Errorf("generator 4 coverage omits %s:\n%s", want, four)
		}
	}
	three := read(3)
	if strings.Contains(three, "mfsymlinks") || strings.Contains(three, "sfu") {
		t.Errorf("generator 3 coverage lists an option it cannot draw:\n%s", three)
	}
}

// NFS coverage reports the options and squash modes its generators introduce.
func TestCoverageNamesNFSV3Options(t *testing.T) {
	read := func(gen int) string {
		c := newCoverage("nfs", gen)
		c.record(nil, &fuzz.Result{})
		dir := t.TempDir()
		if err := c.write(dir); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "mount-options.txt"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	eight := read(8)
	for _, want := range []string{"retrans", "actimeo", "acreg", "acdir", "squash"} {
		if !strings.Contains(eight, want) {
			t.Errorf("generator 8 NFS coverage omits %s:\n%s", want, eight)
		}
	}
	five := read(5)
	for _, not := range []string{"retrans", "actimeo", "squash"} {
		if strings.Contains(five, not) {
			t.Errorf("generator 5 NFS coverage lists %s it cannot draw:\n%s", not, five)
		}
	}
}

func TestSignalExit(t *testing.T) {
	if got := signalExit(os.Interrupt); got != 130 {
		t.Errorf("SIGINT exit = %d, want 130", got)
	}
	if got := signalExit(syscall.SIGTERM); got != 143 {
		t.Errorf("SIGTERM exit = %d, want 143", got)
	}
}

func TestTeardownAfterSignal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "teardown")
	code := teardownAfterSignal(syscall.SIGTERM, func() error {
		return os.WriteFile(path, []byte("x"), 0o600)
	}, io.Discard)
	if code != 143 {
		t.Errorf("exit = %d, want 143", code)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("teardown did not run: %v", err)
	}
}

func TestStopHooksBlocksRemountAfterSignal(t *testing.T) {
	stopping := make(chan struct{})
	close(stopping)
	h := stopHooks{Hooks: nfsfixture.Hooks{}, stopping: stopping}
	if err := h.Remount(nil); err == nil || !strings.Contains(err.Error(), "run interrupted") {
		t.Errorf("Remount after signal = %v, want run interrupted", err)
	}
	if err := h.ResetDut(nil); err == nil || !strings.Contains(err.Error(), "run interrupted") {
		t.Errorf("ResetDut after signal = %v, want run interrupted", err)
	}
	if stopped(stopping) != true {
		t.Error("closed stopping channel not reported stopped")
	}
	if stopped(make(chan struct{})) {
		t.Error("open stopping channel reported stopped")
	}
}

// A plan file was drawn by its own generator, so its coverage must not use
// the --gen flag (which defaults to the newest).
func TestCoverageUsesThePlanGenerator(t *testing.T) {
	plan := &fuzz.Plan{Proto: "smb", Gen: 2}
	for _, c := range []struct {
		flagGen  int
		planFile string
		plans    []*fuzz.Plan
		want     int
	}{
		{3, "plan", []*fuzz.Plan{plan}, 2},
		{3, "", []*fuzz.Plan{plan}, 3},
		{3, "plan", nil, 3},
	} {
		if got := coverageGen(c.flagGen, c.planFile, c.plans); got != c.want {
			t.Errorf("coverageGen(%d, %q, %d plans) = %d, want %d", c.flagGen, c.planFile, len(c.plans), got, c.want)
		}
	}
}

// The NFS coverage table reports the drawn versions at generator 6 and omits
// them before.
func TestCoverageNamesNFSVers(t *testing.T) {
	read := func(gen int) string {
		c := newCoverage("nfs", gen)
		c.record(nil, &fuzz.Result{})
		dir := t.TempDir()
		if err := c.write(dir); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "mount-options.txt"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	six := read(6)
	for _, want := range []string{"vers", "4.0", "4.1"} {
		if !strings.Contains(six, want) {
			t.Errorf("generator 6 NFS coverage omits %s:\n%s", want, six)
		}
	}
	if strings.Contains(six, "4.2") {
		t.Errorf("generator 6 NFS coverage lists 4.2 it cannot draw:\n%s", six)
	}
	nine := read(9)
	for _, want := range []string{"vers", "4.0", "4.1", "4.2"} {
		if !strings.Contains(nine, want) {
			t.Errorf("generator 9 NFS coverage omits %s:\n%s", want, nine)
		}
	}
	five := read(5)
	if strings.Contains(five, "vers") {
		t.Errorf("generator 5 NFS coverage lists vers it cannot draw:\n%s", five)
	}
}

// A gen-6 NFS run needs the v3 base fixture so the plan's effective version
// never depends on the fixture. Old generators still run on any base.
func TestNFSBaseVersionGuard(t *testing.T) {
	if err := checkBaseVersion("nfs", "4.1", 6); err == nil || !strings.Contains(err.Error(), "--gen 5") {
		t.Errorf("nfs gen 6 on --vers 4.1: %v, want a refusal naming --gen 5", err)
	}
	if err := checkBaseVersion("nfs", "", 6); err == nil {
		t.Error("nfs gen 6 with no fixture version was accepted")
	}
	if err := checkBaseVersion("nfs", "3", 6); err != nil {
		t.Errorf("nfs gen 6 on the v3 base: %v", err)
	}
	if err := checkBaseVersion("nfs", "4.1", 5); err != nil {
		t.Errorf("nfs gen 5 on --vers 4.1: %v", err)
	}
	if err := checkBaseVersion("smb", "", 6); err != nil {
		t.Errorf("smb has no --vers base: %v", err)
	}
}
