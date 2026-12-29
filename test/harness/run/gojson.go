package run

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/cubbit/dittofs/test/harness/coverage"
	"github.com/cubbit/dittofs/test/harness/fixture"
	"github.com/cubbit/dittofs/test/harness/needs"
	"github.com/cubbit/dittofs/test/harness/registry"
	"github.com/cubbit/dittofs/test/harness/report"
)

// coverPkg is the whole-tree scope a weekly coverage run instruments on
// every profile, so a package exercised by another package's tests is
// credited.
//
// serverCoverPkg adds cmd/dfs: go build -cover instruments nothing, and
// silently writes no covmeta or covcounters, when the main package is not
// matched by -coverpkg.
//
// decision: set mode, because a profile under -race is atomic and slows the
// tests it instruments. The covered dfs build writes set too, so both kinds
// of profile merge without splitting per mode.
const (
	coverPkg       = "./pkg/...,./internal/..."
	serverCoverPkg = coverPkg + ",./cmd/dfs/..."
	coverMode      = "set"
)

// sudoGrace is how long a command of a suite that runs as root, go test
// among them, has to stop after SIGINT before dt kills it. A variable so the
// tests can shorten it.
var sudoGrace = 2 * time.Minute

// goJSON runs a go-json cell's commands and grades the cell from their
// events and the suite's known file: a new failure, an unexpected pass or a
// failed command fails it, as does the cell's limit; a cell where no test ran,
// that was interrupted, or with an unexpected skip didn't run. names, when
// given, are the tests to run; one that didn't run is named, and the cell
// didn't run unless it failed. It also returns each result of each test and
// subtest, and each package that failed outside any test, graded. A test
// whose output stopped before its result failed, whatever the known file
// says: the cell's limit or go test's own timeout stopped it, or its test
// binary crashed. One that waited in t.Parallel and never continued didn't
// run, and has none. A test left open when its package ended is timed to that
// end. Up to retries times, the top-level tests with a new failure run
// again, by -run, each under the commands it failed in.
func (t tester) goJSON(names []string, retries int) (string, string, []report.Test) {
	t.env = append(t.env, needs.ServiceEnv(t.root, t.cell.Needs)...)
	root := asRoot(t.cell)
	covered := t.serverCovered()
	if covered {
		if err := buildCoverBin(t.ctx, t.root, t.vals["bin"], t.cell.Unit.Bins(), t.env, t.out); err != nil {
			return report.NotRun, fmt.Sprintf("{bin} didn't build: %v", err), nil
		}
	} else if root {
		if err := buildBin(t.ctx, t.root, t.vals["bin"], t.cell.Unit.Bins(), t.env, t.out); err != nil {
			return report.NotRun, fmt.Sprintf("{bin} didn't build: %v", err), nil
		}
	}
	limit, _ := t.ctx.Deadline()
	res := results{limit: limit}
	var only [][]string
	if len(names) > 0 {
		only = slices.Repeat([][]string{names}, len(t.cell.Unit.Cmd))
	}
	problems, stop := t.goTests(only, root, &res, "")
	if t.coverage {
		limited := slices.Contains(problems, atCellLimit)
		if stop != "" || limited || errors.Is(t.ctx.Err(), context.DeadlineExceeded) {
			problems = append(problems, "coverage: the cell did not finish, so it has no profile")
		} else {
			var err error
			if covered {
				err = t.serverCoverage()
			} else {
				err = t.mergeCoverage(len(t.cell.Unit.Cmd))
			}
			if err != nil {
				problems = append(problems, "coverage: "+err.Error())
			}
		}
	}
	// decision: a package that failed outside any test isn't retried: -run
	// can't name it, and what fails a build fails it again.
	for n := 1; n <= retries && stop == "" && t.ctx.Err() == nil; n++ {
		graded := slices.Clone(res.cases)
		t.cell.Grade(graded)
		var again []string
		only := make([][]string, len(t.cell.Unit.Cmd))
		for i, tc := range graded {
			top, _, _ := strings.Cut(tc.Name, "/")
			if tc.Grade != report.New || len(tc.Suite) == 0 {
				continue
			}
			cmd := slices.IndexFunc(res.ends, func(end int) bool { return i < end })
			if !slices.Contains(only[cmd], top) {
				only[cmd] = append(only[cmd], top)
			}
			if !slices.Contains(again, top) {
				again = append(again, top)
			}
		}
		if len(again) == 0 {
			break
		}
		_, _ = fmt.Fprintf(t.out, "[dt] retry %d: %s\n", n, strings.Join(again, ", "))
		retry := results{limit: limit}
		if _, stop = t.goTests(only, root, &retry, fmt.Sprintf("-retry-%d", n)); stop == "" {
			retried(res.cases, graded, retry.cases, n)
		}
	}
	if stop != "" {
		// The cell didn't finish, and what its tests reported once
		// interrupted can come from the interrupt itself.
		return report.NotRun, res.note(append(problems, stop)), nil
	}
	// decision: a go-json suite with a known file is graded as a whole, so
	// every skip in every package it runs must be listed, and an unlisted one
	// leaves the cell not run. Grade package by package once a suite needs
	// only some of its packages listed.
	t.cell.Grade(res.cases)
	unexpected, notRun := gradeNotes(res.cases)
	problems = append(problems, unexpected...)
	if missing := slices.DeleteFunc(slices.Clone(names), res.ran); len(missing) > 0 {
		notRun = append(notRun, strings.Join(missing, ", ")+" didn't run")
	}
	switch {
	case slices.ContainsFunc(res.cases, func(tc report.Test) bool { return tc.Grade == report.New }) || len(problems) > 0:
		return report.Failed, res.note(append(problems, notRun...)), res.cases
	case len(notRun) > 0:
		return report.NotRun, res.note(notRun), res.cases
	case len(res.tests) == 0:
		return report.NotRun, "no tests ran", res.cases
	}
	return report.Passed, res.note(nil), res.cases
}

// withoutRace drops -race from a go test command for a coverage run, so a
// profile under it (atomic estimates) never mixes with set profiles; a
// covered root cell also runs without it for consistency.
func withoutRace(argv []string) []string {
	return slices.DeleteFunc(slices.Clone(argv), func(s string) bool {
		return s == "-race" || s == "--race" || strings.HasPrefix(s, "-race=") || strings.HasPrefix(s, "--race=")
	})
}

// withCoverage adds the profile flags after `go test` and drops -race:
// coverage under -race writes atomic counts, which a covered dfs build's set
// profile cannot merge with. A retry gets the same flags and a throwaway
// profile, so it runs the same build as the first pass.
func withCoverage(argv []string, profile string) ([]string, error) {
	if len(argv) < 2 || argv[0] != "go" || argv[1] != "test" {
		return nil, fmt.Errorf("--coverage needs a command that starts `go test`: %q", strings.Join(argv, " "))
	}
	out := withoutRace(argv)
	flags := []string{"-covermode=" + coverMode, "-coverpkg=" + coverPkg, "-coverprofile=" + profile}
	return slices.Concat(out[:2], flags, out[2:]), nil
}

// mergeCoverage unions the cell's per-command profiles into {out}/coverage.txt.
// A command that wrote none leaves the cell without a profile, named here so
// a weekly run goes red rather than uploading a partial week as complete.
func (t tester) mergeCoverage(commands int) error {
	merged := coverage.Profile{}
	for i := 1; i <= commands; i++ {
		name := filepath.Join(t.vals["out"], fmt.Sprintf("coverage-%d.txt", i))
		f, err := os.Open(name)
		if err != nil {
			return fmt.Errorf("command %d wrote no profile: %w", i, err)
		}
		p, err := coverage.Read(f)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if merged, err = merged.Add(p); err != nil {
			return err
		}
	}
	out, err := os.Create(filepath.Join(t.vals["out"], "coverage.txt"))
	if err != nil {
		return err
	}
	if err := merged.Write(out); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// serverCovered reports whether this coverage run profiles a covered server
// build instead of the go test binary.
func (t tester) serverCovered() bool { return t.coverage && coversServer(t.cell) }

// serverCoverage turns the covered root server's GOCOVERDIR counters into the
// cell's {out}/coverage.txt, requiring a recorded fixture server start and a
// covcounters file for every started pid, so a missing or partial fixture
// server profile is never uploaded as complete.
func (t tester) serverCoverage() error {
	dir := filepath.Join(t.vals["out"], "covdata")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("reading GOCOVERDIR: %w", err)
	}
	started, counters := map[string]bool{}, map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasPrefix(name, fixture.StartMarkerPrefix):
			started[strings.TrimPrefix(name, fixture.StartMarkerPrefix)] = true
		default:
			if pid, ok := fixture.CounterPID(name); ok {
				counters[pid] = true
			}
		}
	}
	if len(started) == 0 {
		return fmt.Errorf("%s has no %s* marker: no covered server start recorded", dir, fixture.StartMarkerPrefix)
	}
	for _, pid := range slices.Sorted(maps.Keys(started)) {
		if !counters[pid] {
			return fmt.Errorf("covered server pid %s started but wrote no covcounters file in %s", pid, dir)
		}
	}
	module, err := output(t.root, "go", "list", "-m")
	if err != nil {
		return fmt.Errorf("module path: %w", err)
	}
	module = strings.TrimSpace(module)
	// coverPkg entries are "./<dir>/..." patterns; derive the textfmt -pkg
	// filter from the same list so a new tree is not silently dropped.
	var pkgs []string
	for _, p := range strings.Split(coverPkg, ",") {
		rel := strings.TrimSuffix(strings.TrimPrefix(p, "./"), "/...")
		pkgs = append(pkgs, module+"/"+rel+"/...")
	}
	out := filepath.Join(t.vals["out"], "coverage.txt")
	argv := []string{"go", "tool", "covdata", "textfmt", "-i=" + dir, "-pkg=" + strings.Join(pkgs, ","), "-o", out}
	_, _ = fmt.Fprintf(t.out, "[dt] $ %s\n", strings.Join(argv, " "))
	code, err := execute(t.ctx, argv, t.root, t.env, t.out, false)
	if err != nil {
		_ = os.Remove(out)
		return fmt.Errorf("go tool covdata textfmt: %w", err)
	}
	if code != 0 {
		_ = os.Remove(out)
		return fmt.Errorf("go tool covdata textfmt exited %d", code)
	}
	f, err := os.Open(out)
	if err != nil {
		_ = os.Remove(out)
		return fmt.Errorf("reading profile: %w", err)
	}
	_, err = coverage.Read(f)
	_ = f.Close()
	if err != nil {
		_ = os.Remove(out)
		return fmt.Errorf("%s: %w", out, err)
	}
	return nil
}

// goTests runs each of the cell's commands into res, each command's events in
// a file named after it and suffix. only, when not nil, holds the tests each
// command runs, by -run, and a command with none is left out: -run replaces
// the command's own, so it would run what the command was written to leave to
// another. It returns what went wrong outside the tests' own results,
// and why the cell can't go on, an interrupt or a command it can't fill, or
// "". The cell's limit stops the commands, and fails the tests it stopped.
func (t tester) goTests(only [][]string, root bool, res *results, suffix string) ([]string, string) {
	var problems []string
	for i, cmd := range t.cell.Unit.Cmd {
		if only != nil && len(only[i]) == 0 {
			continue
		}
		argv, err := fill(cmd, t.vals, t.lists)
		if err != nil {
			return problems, err.Error()
		}
		if only != nil {
			argv = append(argv, "-run", runPattern(only[i]))
		}
		shown := strings.Join(argv, " ")
		failed := res.failures()
		profile := ""
		if t.serverCovered() {
			covdir := filepath.Join(t.vals["out"], "covdata"+suffix)
			if err := os.MkdirAll(covdir, 0o755); err != nil {
				return problems, err.Error()
			}
			t.own = withEnv(t.own, "GOCOVERDIR="+covdir)
			t.own = withEnv(t.own, fixture.CoverageEnv+"=1")
			t.env = withEnv(t.env, "GOCOVERDIR="+covdir)
			t.env = withEnv(t.env, fixture.CoverageEnv+"=1")
			if !root {
				t.env = withEnv(t.env, "DITTOFS_E2E_BIN="+t.vals["bin"])
			}
			argv = withoutRace(argv)
			shown = strings.Join(argv, " ")
		} else if t.coverage {
			profile = filepath.Join(t.vals["out"], fmt.Sprintf("coverage-%d%s.txt", i+1, suffix))
			// go test writes a relative -coverprofile under -outputdir, and
			// some cells carry one; keep it absolute so the merged file is
			// where mergeCoverage looks.
			if abs, err := filepath.Abs(profile); err == nil {
				profile = abs
			}
			covered, err := withCoverage(argv, profile)
			if err != nil {
				return problems, err.Error()
			}
			shown = strings.Join(covered, " ")
		}
		code, err := t.goTest(argv, root, filepath.Join(t.vals["out"], fmt.Sprintf("go-test-%d%s.json", i+1, suffix)), profile, res)
		if errors.Is(t.ctx.Err(), context.DeadlineExceeded) {
			res.end("", time.Now(), atCellLimit)
			return append(problems, atCellLimit), ""
		}
		switch {
		case t.ctx.Err() != nil:
			return problems, "interrupted"
		case err != nil:
			problems = append(problems, fmt.Sprintf("`%s`: %v", shown, err))
		case code != 0 && res.failures() == failed:
			problems = append(problems, fmt.Sprintf("`%s` exited %d", shown, code))
		}
		res.end("", time.Now(), "")
		res.ends = append(res.ends, len(res.cases))
	}
	return problems, ""
}

// goTest runs a go test command with -json -count=1 added after its go test,
// so nothing replays from the test cache. For a suite that needs root, go
// test builds as the user and runs each test binary through -exec under
// sudo, with its own flags, in its package's directory; cancelling it then
// sends SIGINT, so the tests' own cleanup runs.
func (t tester) goTest(argv []string, asRoot bool, events, profile string, res *results) (int, error) {
	if profile != "" {
		var err error
		argv, err = withCoverage(argv, profile)
		if err != nil {
			return -1, err
		}
	}
	added, shown := []string{"-json", "-count=1"}, []string{"-json", "-count=1"}
	if asRoot {
		run, hidden, err := t.sudo()
		if err != nil {
			return -1, err
		}
		added, shown = append(added, "-exec", run), append(shown, "-exec", hidden)
	}
	_, _ = fmt.Fprintf(t.out, "[dt] $ %s\n", strings.Join(slices.Concat(argv[:2], shown, argv[2:]), " "))
	argv = slices.Concat(argv[:2], added, argv[2:])
	cmd := exec.CommandContext(t.ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = t.dir, t.env
	if asRoot {
		interruptTree(cmd, sudoGrace)
	} else {
		killTree(cmd)
	}
	return followed(cmd, events, res, t.out)
}

// buildBin builds dfs and dfsctl from the checkout at root, as the user, into
// {bin}, the run's bin directory, once per run: for a cell with a fixture, and
// for a suite whose tests run as root, which take the binaries from
// DITTOFS_E2E_BIN, so root never runs go build. A cell without {bin}, as a
// knfsd fixture's, builds nothing.
func buildBin(ctx context.Context, root, bin string, progs []string, env []string, w io.Writer) error {
	if bin == "" {
		return nil
	}
	progs = slices.Compact(slices.Sorted(slices.Values(append([]string{"dfs", "dfsctl"}, progs...))))
	if !slices.ContainsFunc(progs, func(n string) bool { _, err := os.Stat(filepath.Join(bin, n)); return err != nil }) {
		return nil // an earlier cell of this run built them
	}
	build := []string{"go", "build", "-o", bin + string(filepath.Separator)}
	for _, n := range progs {
		build = append(build, registry.BinPackages[n])
	}
	_, _ = fmt.Fprintf(w, "[dt] $ %s\n", strings.Join(build, " "))
	code, err := execute(ctx, build, root, env, w, false)
	if err == nil && code != 0 {
		err = fmt.Errorf("go build exited %d", code)
	}
	return err
}

// withEnv returns env with kv's variable replacing any earlier value.
func withEnv(env []string, kv string) []string {
	name, _, _ := strings.Cut(kv, "=")
	out := slices.DeleteFunc(slices.Clone(env), func(e string) bool {
		n, _, _ := strings.Cut(e, "=")
		return n == name
	})
	return append(out, kv)
}

// buildCoverBin builds dfs with coverage into bin, and the other root-suite
// binaries plain beside it. The directory is keyed by name ({bin}/cover), so
// cell order never decides which build a later cell runs.
func buildCoverBin(ctx context.Context, root, bin string, progs []string, env []string, w io.Writer) error {
	if bin == "" {
		return nil
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	progs = slices.Compact(slices.Sorted(slices.Values(append([]string{"dfs", "dfsctl"}, progs...))))
	if !slices.ContainsFunc(progs, func(n string) bool { _, err := os.Stat(filepath.Join(bin, n)); return err != nil }) {
		return nil
	}
	build := []string{"go", "build", "-o", bin + string(filepath.Separator), "-cover", "-covermode=" + coverMode, "-coverpkg=" + serverCoverPkg, registry.BinPackages["dfs"]}
	_, _ = fmt.Fprintf(w, "[dt] $ %s\n", strings.Join(build, " "))
	code, err := execute(ctx, build, root, env, w, false)
	if err == nil && code != 0 {
		err = fmt.Errorf("go build exited %d", code)
	}
	if err != nil {
		return err
	}
	rest := slices.DeleteFunc(slices.Clone(progs), func(n string) bool { return n == "dfs" })
	if len(rest) == 0 {
		return nil
	}
	plain := []string{"go", "build", "-o", bin + string(filepath.Separator)}
	for _, n := range rest {
		plain = append(plain, registry.BinPackages[n])
	}
	_, _ = fmt.Fprintf(w, "[dt] $ %s\n", strings.Join(plain, " "))
	code, err = execute(ctx, plain, root, env, w, false)
	if err == nil && code != 0 {
		err = fmt.Errorf("go build exited %d", code)
	}
	return err
}

// sudo is the -exec program that runs a test binary as root, and the same
// program to print, with each variable but DITTOFS_E2E_BIN as NAME=$NAME, so
// no value, a credential among them, reaches the terminal or the log. sudo
// resets the environment, so it passes the suite's variables, its services',
// DITTOFS_E2E_BIN and PATH explicitly, as go test words them.
func (t tester) sudo() (run, shown string, err error) {
	// decision: the caller's own environment stays behind. A variable set by
	// hand to narrow the tests, such as DITTOFS_E2E_SKIP_KERBEROS, doesn't
	// reach them, which fails closed: the tests it would skip run. What a
	// suite needs goes in its env, which is passed. Forward the caller's
	// variables if narrowing a root suite by hand turns out to be needed.
	words := slices.Concat(
		[]string{"sudo", "-n", "env", "PATH=" + os.Getenv("PATH"), "DITTOFS_E2E_BIN=" + t.vals["bin"]},
		t.own, needs.ServiceEnv(t.root, t.cell.Needs))
	runs, shows := make([]string, len(words)), make([]string, len(words))
	for i, w := range words {
		if runs[i], err = execQuote(w); err != nil {
			return "", "", err
		}
		shows[i] = runs[i]
		if name, _, isVar := strings.Cut(w, "="); isVar && name != "DITTOFS_E2E_BIN" {
			shows[i] = name + "=$" + name
		}
	}
	return strings.Join(runs, " "), strings.Join(shows, " "), nil
}

// execQuote quotes a word of go test's -exec, which splits at spaces and
// takes a field in single or double quotes whole, with no escapes inside.
func execQuote(w string) (string, error) {
	switch {
	case w != "" && !strings.ContainsAny(w, " \t\n\r'\""):
		return w, nil
	case !strings.Contains(w, "'"):
		return "'" + w + "'", nil
	case !strings.Contains(w, `"`):
		return `"` + w + `"`, nil
	}
	return "", fmt.Errorf("%q holds both quote characters, which go test's -exec can't pass", w)
}

// followed runs cmd with its output going to the file events, and passes the
// events through res as they're written. A file, unlike a pipe, can't be held
// open by a process the tests leave behind: dt reads to its end and stops.
// What the command leaves running in its process group is killed when it
// exits.
func followed(cmd *exec.Cmd, events string, res *results, w io.Writer) (int, error) {
	f, err := os.Create(events)
	if err != nil {
		return -1, err
	}
	defer func() { _ = f.Close() }()
	cmd.Stdout, cmd.Stderr = f, f
	done := make(chan struct{})
	read := make(chan error, 1)
	go func() { read <- follow(events, done, func(line []byte) { res.add(line, w) }) }()
	err = cmd.Run()
	killLeftovers(cmd)
	code, err := exitCode(err)
	close(done)
	if rerr := <-read; err == nil {
		err = rerr
	}
	return code, err
}

// follow calls line for each line of the file as it grows, until done closes
// and it has read what's left.
func follow(name string, done <-chan struct{}, line func([]byte)) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReader(f)
	var partial []byte
	final := false
	for {
		chunk, err := r.ReadBytes('\n')
		partial = append(partial, chunk...)
		switch {
		case err == nil:
			line(partial)
			partial = nil
		case !errors.Is(err, io.EOF):
			return err
		case final:
			if len(partial) > 0 {
				line(partial)
			}
			return nil
		default:
			select {
			case <-done:
				final = true
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}

// event is one test2json event.
type event struct {
	Action, Package, Test, Output, FailedBuild string
	Time                                       time.Time
	Elapsed                                    float64 // seconds
}

// atCellLimit says why a test the cell's limit stopped failed.
const atCellLimit = "stopped at the cell's limit"

// results are a go-json cell's tests, from their events.
type results struct {
	limit    time.Time           // the cell's limit; a package that ends after it, dt stopped
	tests    map[string]string   // "package test" to fail once a command failed it, else its last pass or skip
	failedIn map[string]bool     // packages with a failed test
	broken   []string            // packages that failed outside any test
	cases    []report.Test       // each result of each test, and each package that failed outside any test
	ends     []int               // for each command run to its end, how many cases there were then
	running  map[string]*started // "package test" for the tests started and not finished
}

// started is a test that started, and its output so far.
type started struct {
	at     time.Time
	output []string
	paused bool // waiting in t.Parallel, not yet continued
}

// statuses are the test2json actions that end a test, as results.
var statuses = map[string]string{"pass": report.Passed, "fail": report.Failed, "skip": report.Skipped}

// add records one line of go test -json output, and passes the tests' own
// output through as go test -v prints it. A line that isn't an event, such as
// an error from the go command, passes through as it is. A package that
// fails with no failed test of its own, such as one that didn't build or
// exited in TestMain, is recorded as broken. When a package ends, the tests
// it left open never got a result: they're recorded then, and stand for the
// package's failure rather than a failure outside any test.
func (r *results) add(line []byte, w io.Writer) {
	var e event
	if json.Unmarshal(line, &e) != nil || e.Action == "" {
		_, _ = w.Write(line)
		return
	}
	if r.tests == nil {
		r.tests, r.failedIn, r.running = map[string]string{}, map[string]bool{}, map[string]*started{}
	}
	k := e.Package + " " + e.Test
	switch {
	case e.Action == "output" || e.Action == "build-output":
		_, _ = io.WriteString(w, e.Output)
		if s := r.running[k]; s != nil {
			s.output = append(s.output, e.Output)
		}
	case e.Test != "" && e.Action == "run":
		r.running[k] = &started{at: e.Time}
	case e.Test != "" && (e.Action == "pause" || e.Action == "cont"):
		if s := r.running[k]; s != nil {
			s.paused = e.Action == "pause"
		}
	case e.Test != "" && statuses[e.Action] != "":
		if r.tests[k] != "fail" {
			r.tests[k] = e.Action
		}
		if e.Action == "fail" {
			r.failedIn[e.Package] = true
		}
		tc := report.Test{Name: e.Test, Suite: []string{e.Package}, Status: statuses[e.Action], Duration: seconds(e.Elapsed)}
		if s := r.running[k]; s != nil && e.Action != "pass" {
			tc.Message = message(s.output)
		}
		delete(r.running, k)
		r.cases = append(r.cases, tc)
	case e.Test == "" && (e.Action == "pass" || e.Action == "fail"):
		// A package that ends after the cell's limit ends because dt stopped
		// it, as the limit's interrupt does a suite run as root: the tests it
		// left open timed out.
		stopped := ""
		if !r.limit.IsZero() && !e.Time.Before(r.limit) {
			stopped = atCellLimit
		}
		recorded := r.end(e.Package, e.Time, stopped)
		if e.Action == "fail" && !r.failedIn[e.Package] {
			why := "failed outside any test"
			if e.FailedBuild != "" {
				why = "build failed"
			}
			r.broken = append(r.broken, e.Package+": "+why)
			if !recorded {
				// decision: a package's failure outside its tests, as a
				// build that failed, is new whatever the known file says:
				// an entry names tests, and none can stand for a package.
				r.cases = append(r.cases, report.Test{Name: e.Package, Status: report.Failed, Grade: report.New, Duration: seconds(e.Elapsed), Message: why})
			}
		}
	}
}

// end records the tests still open in pkg, or in every package when pkg is
// "", as ended when given, and forgets them. One still waiting in t.Parallel
// never ran, so it has no result. The rest failed, and are new whatever the
// known file says: a crash or a hang is a regression until shown otherwise.
// stopped says why when dt stopped them, at the cell's limit; otherwise their
// test binary crashed or go test's own timeout stopped it, which leaves a
// parent waiting on its subtests open too, and each keeps its output as its
// message. end reports whether it recorded any.
func (r *results) end(pkg string, when time.Time, stopped string) bool {
	recorded := false
	for _, k := range slices.Sorted(maps.Keys(r.running)) {
		p, test, _ := strings.Cut(k, " ")
		if pkg != "" && p != pkg {
			continue
		}
		s := r.running[k]
		delete(r.running, k)
		if s.paused {
			continue
		}
		r.cases = append(r.cases, report.Test{Name: test, Suite: []string{p}, Status: report.Failed, Grade: report.New,
			Duration: when.Sub(s.at), Message: cmp.Or(stopped, message(s.output))})
		recorded = true
		r.failedIn[p] = true
		r.tests[k] = "fail"
	}
	return recorded
}

// framing matches the lines go test frames a test's own output with.
var framing = regexp.MustCompile(`^(=== (RUN|PAUSE|CONT|NAME)|--- (PASS|FAIL|SKIP):) `)

// message is a test's own output without go test's framing or blank lines.
// Each line keeps its indentation, as a stack's frames do, and loses the
// space after it.
func message(output []string) string {
	var kept []string
	for _, line := range strings.Split(strings.Join(output, ""), "\n") {
		if text := strings.TrimSpace(line); text != "" && !framing.MatchString(text) {
			kept = append(kept, strings.TrimRightFunc(line, unicode.IsSpace))
		}
	}
	return strings.Join(kept, "\n")
}

// seconds is test2json's elapsed seconds as a duration.
func seconds(s float64) time.Duration {
	return time.Duration(s * float64(time.Second))
}

// ran reports whether a test with exactly that name, subtest path included,
// ran in any package.
func (r *results) ran(name string) bool {
	for k := range r.tests {
		if _, test, _ := strings.Cut(k, " "); test == name {
			return true
		}
	}
	return false
}

// failures counts the failed tests and the broken packages.
func (r *results) failures() int {
	n := len(r.broken)
	for _, a := range r.tests {
		if a == "fail" {
			n++
		}
	}
	return n
}

// note gives the counts of the tests that passed, failed and skipped, a
// failed test whose every failure is known counted apart, and one a retry
// passed counted as flaky; then the new
// failures, without a parent whose subtest failed; then the broken packages
// and the problems.
//
// decision: a test whose failures are all known or quarantined is counted as
// known, not as failed, so "N failed" counts only what fails the cell. A test
// with several results, one of them new, is still counted as failed.
func (r *results) note(problems []string) string {
	grades := map[string]map[string]bool{} // "package test" to its results' grades
	for _, tc := range r.cases {
		if len(tc.Suite) > 0 {
			k := tc.Suite[0] + " " + tc.Name
			if grades[k] == nil {
				grades[k] = map[string]bool{}
			}
			grades[k][tc.Grade] = true
			grades[k]["flaky"] = grades[k]["flaky"] || tc.Flaky
		}
	}
	count := map[string]int{}
	var failed []string
	for k, a := range r.tests {
		switch {
		case a != "fail" || grades[k][report.New]:
		case grades[k][report.Known], grades[k][report.Quarantined]:
			a = "known"
		case grades[k]["flaky"]:
			a = "flaky"
		}
		count[a]++
		if a == "fail" {
			failed = append(failed, k)
		}
	}
	slices.Sort(failed)
	var leaves []string
	for _, k := range failed {
		if !slices.ContainsFunc(failed, func(o string) bool { return strings.HasPrefix(o, k+"/") }) {
			_, name, _ := strings.Cut(k, " ")
			leaves = append(leaves, name)
		}
	}
	note := fmt.Sprintf("%d passed, %d failed, %d skipped", count["pass"], count["fail"], count["skip"])
	for _, a := range []string{"known", "flaky"} {
		if count[a] > 0 {
			note += fmt.Sprintf(", %d %s", count[a], a)
		}
	}
	if len(leaves) > 0 {
		note += ": " + some(leaves)
	}
	for _, p := range slices.Concat(r.broken, problems) {
		note += "; " + p
	}
	return note
}

// runPattern is a -run pattern for the named tests, TestParent/name for a
// subtest: each element is anchored, and the names are joined with |.
func runPattern(names []string) string {
	patterns := make([]string, len(names))
	for i, n := range names {
		elems := strings.Split(n, "/")
		for j, e := range elems {
			elems[j] = "^" + regexp.QuoteMeta(e) + "$"
		}
		patterns[i] = strings.Join(elems, "/")
	}
	return strings.Join(patterns, "|")
}

// goPackages lists the packages whose tests the build tag changes: those
// whose test files differ with the tag. Finding none is an error, never an
// empty run.
func goPackages(root, tag string) ([]string, error) {
	plain, err := testFiles(root)
	if err != nil {
		return nil, err
	}
	tagged, err := testFiles(root, "-tags="+tag)
	if err != nil {
		return nil, err
	}
	var pkgs []string
	for pkg, files := range tagged {
		if plain[pkg] != files {
			pkgs = append(pkgs, pkg)
		}
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no package's tests change with the %s tag", tag)
	}
	slices.Sort(pkgs)
	return pkgs, nil
}

// testFiles maps each package of the module at root to its test files. go list
// still resolves the imports, downloading what the module cache lacks, but
// -find leaves them out of the listing, so a download that fails can't fail it.
func testFiles(root string, flags ...string) (map[string]string, error) {
	out, err := output(root, "go", slices.Concat([]string{"list", "-find"}, flags, []string{"-f", "{{.ImportPath}}\t{{.TestGoFiles}} {{.XTestGoFiles}}", "./..."})...)
	if err != nil {
		return nil, fmt.Errorf("go list %s: %w", strings.Join(flags, " "), err)
	}
	files := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		pkg, list, _ := strings.Cut(line, "\t")
		files[pkg] = list
	}
	return files, nil
}

// unbuilt matches a path through a directory go never builds as a package of
// a pattern: testdata, or one whose name begins with . or _.
var unbuilt = regexp.MustCompile(`(^|/)(testdata|[._][^/]+)(/|$)`)

// changedPackages lists the packages the patterns match that hold a file
// committed between base and HEAD: a Go file counts for the package of its
// own directory, and any other file, or one under a directory go doesn't
// build, for the nearest package above it, as an embedded or testdata file
// does. A package whose files all need a build tag, or that the change
// deletes, isn't one. Without a base, with go.mod, go.sum or go.work changed,
// or with a changed file that no package is above, which any test may read,
// as a script or a doc, it's the patterns themselves: every package. A plan
// under .planning counts for no package, since no test reads one.
//
// decision: a package is tested for a change to its own files only, not to a
// package it imports, so a change that breaks the tests of a package that
// imports it passes here and fails the full run after the merge. Add the
// importers, from go list's Deps, if that lets breaks through.
func changedPackages(root, base string, patterns []string) ([]string, error) {
	if base == "" {
		return patterns, nil
	}
	diff, err := output(root, "git", "diff", "--name-only", "--no-renames", "-z", base+"...HEAD", "--")
	if err != nil {
		return nil, fmt.Errorf("git diff %s...HEAD: %w", base, err)
	}
	files := strings.FieldsFunc(diff, func(r rune) bool { return r == 0 })
	if slices.ContainsFunc(files, func(f string) bool { return f == "go.mod" || f == "go.sum" || f == "go.work" }) {
		return patterns, nil
	}
	list, err := output(root, "go", slices.Concat([]string{"list", "-e", "-f", "{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles .InvalidGoFiles}}{{.Root}}\t{{.Dir}}\t{{.ImportPath}}{{end}}"}, patterns)...)
	if err != nil {
		return nil, fmt.Errorf("go list %s: %w", strings.Join(patterns, " "), err)
	}
	pkgs := map[string]string{} // each package's import path, by its directory relative to the module's
	for _, line := range strings.Split(list, "\n") {
		if f := strings.Split(line, "\t"); len(f) == 3 {
			if rel, err := filepath.Rel(f[0], f[1]); err == nil {
				pkgs[filepath.ToSlash(rel)] = f[2]
			}
		}
	}
	var changed []string
	for _, f := range files {
		if strings.HasPrefix(f, ".planning/") {
			continue
		}
		goFile := strings.HasSuffix(f, ".go") && !unbuilt.MatchString(path.Dir(f))
		for dir := path.Dir(f); ; dir = path.Dir(dir) {
			if pkg, ok := pkgs[dir]; ok {
				changed = append(changed, pkg)
				break
			}
			if goFile {
				break
			}
			if dir == "." {
				return patterns, nil
			}
		}
	}
	slices.Sort(changed)
	return slices.Compact(changed), nil
}

// shardPackages lists shard s of the packages with tests the patterns match,
// dealt by a hash of the import path, so each is in one shard and stays there
// when others come and go: a test's failures are counted per cell, and a test
// that moved would start its count again. One with no tests is left out: a
// shard of those alone would run nothing, which is a cell not run. The list is
// under -race, as the tests run, so one whose tests are all in files of the
// race build is in it.
//
// ponytail: how long a package takes is not weighed. Name the shard of the
// longest ones by hand if one shard is seen to run much longer than the others.
func shardPackages(root string, patterns []string, s Shard) ([]string, error) {
	list, err := output(root, "go", slices.Concat([]string{"list", "-race", "-e", "-f", "{{if or .TestGoFiles .XTestGoFiles .Error}}{{.ImportPath}}{{end}}"}, patterns)...)
	if err != nil {
		return nil, fmt.Errorf("go list %s: %w", strings.Join(patterns, " "), err)
	}
	var pkgs []string
	for pkg := range strings.FieldsSeq(list) {
		if int64(crc32.ChecksumIEEE([]byte(pkg)))%int64(s.N) == int64(s.I-1) {
			pkgs = append(pkgs, pkg)
		}
	}
	return pkgs, nil
}

// output runs name with args in dir and returns its standard output, or an
// error that carries its standard error.
func output(dir, name string, args ...string) (string, error) {
	cmd := needs.Command(context.Background(), append([]string{name}, args...)...)
	cmd.Dir, cmd.Env = dir, append(cmd.Env, "PWD="+dir) // os/exec sets PWD from Dir only when Env is nil
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return string(out), err
}
