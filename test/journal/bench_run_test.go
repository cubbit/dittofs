//go:build !windows

package journal

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// benchRun runs the script with env, from this package's directory, and returns
// exit status, stdout, stderr. It strips the BENCH_* variables from the
// inherited env unless the case sets them, so each guard is tested against a
// real inheritance.
func benchRun(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	// go test runs this package in test/journal, so "." is where the script lives.
	cmd := exec.Command("/bin/sh", append([]string{"bench-run.sh"}, args...)...)
	cmdEnv := make([]string, 0, len(os.Environ())+len(env))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "BENCH_") {
			continue
		}
		cmdEnv = append(cmdEnv, kv)
	}
	for k, v := range env {
		cmdEnv = append(cmdEnv, k+"="+v)
	}
	// git must never find the repository this test runs in: if the script's
	// cd into BENCH_CHECKOUT ever regresses, its git steps run here.
	wd, _ := os.Getwd()
	cmdEnv = append(cmdEnv, "GIT_CEILING_DIRECTORIES="+filepath.Dir(wd))
	cmd.Env = cmdEnv
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("bench-run.sh %s: %v", strings.Join(args, " "), err)
		}
		code = exitErr.ExitCode()
	}
	return code, out.String(), errBuf.String()
}

func TestBenchRunUsage(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"no argument", nil},
		{"unknown word", []string{"bogus"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := benchRun(t, nil, tc.args...)
			if code != 2 {
				t.Errorf("bench-run.sh %s: exit status got %d, want 2", strings.Join(tc.args, " "), code)
			}
			if !strings.Contains(stderr, "usage: bench-run.sh") {
				t.Errorf("bench-run.sh %s: stderr got %q, want it to contain \"usage: bench-run.sh\"", strings.Join(tc.args, " "), stderr)
			}
		})
	}
}

func TestBenchRunRequiresRunRoot(t *testing.T) {
	for _, kind := range []string{"small", "full"} {
		t.Run(kind, func(t *testing.T) {
			code, _, stderr := benchRun(t, nil, kind)
			if code != 2 {
				t.Errorf("bench-run.sh %s without BENCH_RUN_ROOT: exit status got %d, want 2", kind, code)
			}
			if !strings.Contains(stderr, "set BENCH_RUN_ROOT") {
				t.Errorf("bench-run.sh %s without BENCH_RUN_ROOT: stderr got %q, want it to contain \"set BENCH_RUN_ROOT\"", kind, stderr)
			}
		})
	}
}

// assertStillEmpty fails when dir holds any entry, naming what was expected
// to stay empty and how many entries appeared instead.
func assertStillEmpty(t *testing.T, dir, what string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", dir, err)
	}
	if len(entries) != 0 {
		t.Errorf("%s after the refused run: got %d entries, want it left empty", what, len(entries))
	}
}

// TestBenchRunSmallGuards walks the small kind's guard chain in order: each
// case is a fully configured run minus one guard, so the run's exit names
// the guard that was missing, and nothing is created anywhere while refusing.
func TestBenchRunSmallGuards(t *testing.T) {
	root := t.TempDir()
	checkout := t.TempDir()
	notAfterAhead := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	notAfterPast := strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "BENCH_NOT_AFTER unset",
			env:  map[string]string{"BENCH_RUN_ROOT": root},
			want: "set BENCH_NOT_AFTER",
		},
		{
			name: "BENCH_CHECKOUT unset",
			env:  map[string]string{"BENCH_RUN_ROOT": root, "BENCH_NOT_AFTER": notAfterAhead},
			want: "set BENCH_CHECKOUT",
		},
		{
			name: "BENCH_CHECKOUT directory missing",
			env: map[string]string{
				"BENCH_RUN_ROOT":  root,
				"BENCH_NOT_AFTER": notAfterAhead,
				"BENCH_CHECKOUT":  filepath.Join(t.TempDir(), "absent"),
			},
			want: "no such checkout directory",
		},
		{
			// The pre-wait check: a past deadline refuses at once, without
			// sitting in the quiet wait or touching either directory.
			name: "start deadline in the past",
			env: map[string]string{
				"BENCH_RUN_ROOT":  root,
				"BENCH_NOT_AFTER": notAfterPast,
				"BENCH_CHECKOUT":  checkout,
			},
			want: "too late to start before the nightly work",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := benchRun(t, tc.env, "small")
			if code != 2 {
				t.Errorf("bench-run.sh small with %s: exit status got %d, want 2", tc.name, code)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("bench-run.sh small with %s: stderr got %q, want it to contain %q", tc.name, stderr, tc.want)
			}
			assertStillEmpty(t, root, "run root")
			assertStillEmpty(t, checkout, "checkout")
		})
	}
}

// TestBenchRunSmallReachesGitInsideCheckout proves the guard chain lets a
// legitimate configured run proceed past every guard: it enters the named
// checkout and dies at its git fetch, creating nothing under the run root or
// the checkout. The quiet wait passes at once (the threshold sits far above
// any runnable count and the sample gap is zero) and the lock is unset.
func TestBenchRunSmallReachesGitInsideCheckout(t *testing.T) {
	root := t.TempDir()
	checkout := t.TempDir()
	env := map[string]string{
		"BENCH_RUN_ROOT":         root,
		"BENCH_NOT_AFTER":        strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
		"BENCH_CHECKOUT":         checkout,
		"BENCH_QUIET_LOAD":       "99999",
		"BENCH_QUIET_SAMPLE_GAP": "0",
		"BENCH_QUIET_POLL":       "0",
		// A safety net for the threshold above: if the wait is ever entered
		// anyway, its budget is ten seconds, not the default four hours.
		"BENCH_QUIET_LOAD_MAX_WAIT": "10",
	}
	code, _, stderr := benchRun(t, env, "small")
	if code != 2 {
		t.Errorf("bench-run.sh small with every guard satisfied: exit status got %d, want 2 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stderr, "git fetch failed") {
		t.Errorf("bench-run.sh small with every guard satisfied: stderr got %q, want it to contain \"git fetch failed\"", stderr)
	}
	assertStillEmpty(t, root, "run root")
	assertStillEmpty(t, checkout, "checkout")
}

// TestBenchRunQuietWaitJudgesRunnableTasks pins the quiet wait to the
// running numerator of the loadavg file's running/total field: a fixture
// whose load average is high while one task runs must not wait out the
// budget. A short budget makes a script that reads field 1 fail on its
// deadline check instead of sleeping out the default poll.
func TestBenchRunQuietWaitJudgesRunnableTasks(t *testing.T) {
	root := t.TempDir()
	checkout := t.TempDir()
	loadavg := filepath.Join(t.TempDir(), "loadavg")
	if err := os.WriteFile(loadavg, []byte("999.99 999.99 999.99 1/1000 4242\n"), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", loadavg, err)
	}
	env := map[string]string{
		"BENCH_RUN_ROOT":            root,
		"BENCH_CHECKOUT":            checkout,
		"BENCH_QUIET_LOADAVG":       loadavg,
		"BENCH_NOT_AFTER":           strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
		"BENCH_QUIET_LOAD":          "4",
		"BENCH_QUIET_LOAD_MAX_WAIT": "3",
		"BENCH_QUIET_POLL":          "1",
		"BENCH_QUIET_SAMPLE_GAP":    "0",
	}
	code, _, stderr := benchRun(t, env, "small")
	if code != 2 {
		t.Errorf("bench-run.sh small with a busy load average and one running task: exit status got %d, want 2 (stderr %q)", code, stderr)
	}
	if strings.Contains(stderr, "host not quiet") {
		t.Errorf("bench-run.sh small with a busy load average and one running task: stderr got %q, want the quiet wait to pass", stderr)
	}
	if !strings.Contains(stderr, "git fetch failed") {
		t.Errorf("bench-run.sh small with a busy load average and one running task: stderr got %q, want it to contain \"git fetch failed\"", stderr)
	}
	assertStillEmpty(t, root, "run root")
	assertStillEmpty(t, checkout, "checkout")
}

// TestBenchRunQuietWaitSkipsMissingLoadavgFile pins the missing-file skip:
// an absent loadavg path lets the run proceed to its git fetch even with a
// threshold that would keep the wait busy.
func TestBenchRunQuietWaitSkipsMissingLoadavgFile(t *testing.T) {
	root := t.TempDir()
	checkout := t.TempDir()
	env := map[string]string{
		"BENCH_RUN_ROOT":            root,
		"BENCH_CHECKOUT":            checkout,
		"BENCH_QUIET_LOADAVG":       filepath.Join(t.TempDir(), "absent"),
		"BENCH_NOT_AFTER":           strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
		"BENCH_QUIET_LOAD":          "0",
		"BENCH_QUIET_LOAD_MAX_WAIT": "1",
		"BENCH_QUIET_POLL":          "1",
		"BENCH_QUIET_SAMPLE_GAP":    "0",
	}
	code, _, stderr := benchRun(t, env, "small")
	if code != 2 {
		t.Errorf("bench-run.sh small with a missing loadavg file: exit status got %d, want 2 (stderr %q)", code, stderr)
	}
	if strings.Contains(stderr, "host not quiet") {
		t.Errorf("bench-run.sh small with a missing loadavg file: stderr got %q, want the quiet wait skipped", stderr)
	}
	if !strings.Contains(stderr, "git fetch failed") {
		t.Errorf("bench-run.sh small with a missing loadavg file: stderr got %q, want it to contain \"git fetch failed\"", stderr)
	}
	assertStillEmpty(t, root, "run root")
	assertStillEmpty(t, checkout, "checkout")
}

// TestBenchRunQuietWaitRequiresThreeQuietReadings feeds the quiet wait a
// fixture path rotated to a fresh named pipe for each reading, serving quiet,
// quiet, busy, then quiet again. The wait must consume all six readings
// before starting, proving a busy reading resets the streak and three quiet
// readings confirm the host.
func TestBenchRunQuietWaitRequiresThreeQuietReadings(t *testing.T) {
	root := t.TempDir()
	checkout := t.TempDir()
	dir := t.TempDir()
	loadavg := filepath.Join(dir, "loadavg")
	sample := func(i int) string { return filepath.Join(dir, "sample-"+strconv.Itoa(i)) }
	if err := syscall.Mkfifo(sample(0), 0o600); err != nil {
		t.Fatalf("Mkfifo %s: %v", sample(0), err)
	}
	if err := os.Symlink(sample(0), loadavg); err != nil {
		t.Fatalf("Symlink %s: %v", loadavg, err)
	}
	const (
		quiet = "0.00 0.00 0.00 1/1000 4242\n"
		busy  = "0.00 0.00 0.00 8/1000 4242\n"
	)
	samples := []string{quiet, quiet, busy, quiet, quiet, quiet}
	type feed struct {
		served int
		err    error
	}
	stop := make(chan struct{})
	servedCh := make(chan feed, 1)
	go func() {
		res := feed{}
		defer func() { servedCh <- res }()
		for i := 0; ; i++ {
			cur, next := sample(i), sample(i+1)
			if err := syscall.Mkfifo(next, 0o600); err != nil {
				res.err = err
				return
			}
			var f *os.File
			for {
				select {
				case <-stop:
					return
				default:
				}
				var err error
				f, err = os.OpenFile(cur, os.O_WRONLY|syscall.O_NONBLOCK, 0)
				if errors.Is(err, syscall.ENXIO) {
					time.Sleep(time.Millisecond)
					continue
				}
				if err != nil {
					res.err = err
					return
				}
				break
			}
			line := busy
			if i < len(samples) {
				line = samples[i]
			}
			if _, err := f.WriteString(line); err != nil {
				_ = f.Close()
				res.err = err
				return
			}
			tmp := loadavg + ".tmp"
			if err := os.Symlink(next, tmp); err != nil {
				_ = f.Close()
				res.err = err
				return
			}
			if err := os.Rename(tmp, loadavg); err != nil {
				_ = f.Close()
				res.err = err
				return
			}
			if err := f.Close(); err != nil {
				res.err = err
				return
			}
			res.served++
		}
	}()
	stopped := false
	stopWriter := func() feed {
		if !stopped {
			stopped = true
			close(stop)
		}
		return <-servedCh
	}
	defer func() {
		if !stopped {
			close(stop)
		}
	}()

	env := map[string]string{
		"BENCH_RUN_ROOT":            root,
		"BENCH_CHECKOUT":            checkout,
		"BENCH_QUIET_LOADAVG":       loadavg,
		"BENCH_NOT_AFTER":           strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
		"BENCH_QUIET_LOAD":          "4",
		"BENCH_QUIET_LOAD_MAX_WAIT": "10",
		"BENCH_QUIET_POLL":          "0",
		"BENCH_QUIET_SAMPLE_GAP":    "0",
	}
	code, _, stderr := benchRun(t, env, "small")
	got := stopWriter()
	if got.err != nil {
		t.Fatalf("feed quiet readings: %v", got.err)
	}
	if code != 2 {
		t.Errorf("bench-run.sh small with quiet readings split by a busy one: exit status got %d, want 2 (stderr %q)", code, stderr)
	}
	if strings.Contains(stderr, "host not quiet") {
		t.Errorf("bench-run.sh small with quiet readings split by a busy one: stderr got %q, want the quiet wait to pass", stderr)
	}
	if !strings.Contains(stderr, "git fetch failed") {
		t.Errorf("bench-run.sh small with quiet readings split by a busy one: stderr got %q, want it to contain \"git fetch failed\"", stderr)
	}
	if got.served != len(samples) {
		t.Errorf("quiet wait consumed %d readings, want %d (quiet, quiet, busy resets the streak, then three quiet)", got.served, len(samples))
	}
	assertStillEmpty(t, root, "run root")
	assertStillEmpty(t, checkout, "checkout")
}

// TestBenchRunQuietLoadMustBeWholeNumber proves the quiet wait cannot be
// silently turned off: a decimal threshold errors the wait's [ -ge ] test,
// whose failure would let a busy host pass as quiet. The guard is the first
// check to refuse a threshold that is not a whole number, with every other
// guard satisfied and nothing created anywhere.
func TestBenchRunQuietLoadMustBeWholeNumber(t *testing.T) {
	root := t.TempDir()
	checkout := t.TempDir()
	env := map[string]string{
		"BENCH_RUN_ROOT":   root,
		"BENCH_CHECKOUT":   checkout,
		"BENCH_NOT_AFTER":  strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
		"BENCH_QUIET_LOAD": "1.5",
	}
	code, _, stderr := benchRun(t, env, "small")
	if code != 2 {
		t.Errorf("bench-run.sh small with BENCH_QUIET_LOAD=1.5: exit status got %d, want 2", code)
	}
	if !strings.Contains(stderr, "BENCH_QUIET_LOAD must be a whole number") {
		t.Errorf("bench-run.sh small with BENCH_QUIET_LOAD=1.5: stderr got %q, want it to contain \"BENCH_QUIET_LOAD must be a whole number\"", stderr)
	}
	assertStillEmpty(t, root, "run root")
	assertStillEmpty(t, checkout, "checkout")
}

// TestBenchRunWaitBudgetsMustBeWholeSeconds proves a spelled-out duration
// cannot reach the waits' arithmetic: 4h errors the quiet wait's $(( ))
// and 2h reports a lock wait "within 2hs", both after the run has already
// changed state. Each budget and interval is refused by name at guard time,
// with every other guard satisfied and nothing created anywhere.
func TestBenchRunWaitBudgetsMustBeWholeSeconds(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		varName string
		want    string
	}{
		{
			name:    "a spelled-out quiet wait budget",
			env:     map[string]string{"BENCH_QUIET_LOAD_MAX_WAIT": "4h"},
			varName: "BENCH_QUIET_LOAD_MAX_WAIT",
			want:    "BENCH_QUIET_LOAD_MAX_WAIT must be a whole number of seconds without a leading zero",
		},
		{
			name:    "a spelled-out lock wait budget",
			env:     map[string]string{"BENCH_LOCK_WAIT": "2h"},
			varName: "BENCH_LOCK_WAIT",
			want:    "BENCH_LOCK_WAIT must be a whole number of seconds without a leading zero",
		},
		{
			name:    "an octal-looking quiet wait budget",
			env:     map[string]string{"BENCH_QUIET_LOAD_MAX_WAIT": "0900"},
			varName: "BENCH_QUIET_LOAD_MAX_WAIT",
			want:    "BENCH_QUIET_LOAD_MAX_WAIT must be a whole number of seconds without a leading zero",
		},
		{
			name:    "a spelled-out quiet sample gap",
			env:     map[string]string{"BENCH_QUIET_SAMPLE_GAP": "5s"},
			varName: "BENCH_QUIET_SAMPLE_GAP",
			want:    "BENCH_QUIET_SAMPLE_GAP must be a whole number of seconds without a leading zero",
		},
		{
			name:    "a leading-zero quiet sample gap",
			env:     map[string]string{"BENCH_QUIET_SAMPLE_GAP": "05"},
			varName: "BENCH_QUIET_SAMPLE_GAP",
			want:    "BENCH_QUIET_SAMPLE_GAP must be a whole number of seconds without a leading zero",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			checkout := t.TempDir()
			env := map[string]string{
				"BENCH_RUN_ROOT":  root,
				"BENCH_CHECKOUT":  checkout,
				"BENCH_NOT_AFTER": strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
			}
			maps.Copy(env, tc.env)
			code, _, stderr := benchRun(t, env, "small")
			if code != 2 {
				t.Errorf("bench-run.sh small with %s=…: exit status got %d, want 2", tc.varName, code)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("bench-run.sh small with a spelled-out wait budget: stderr got %q, want it to contain %q", stderr, tc.want)
			}
			assertStillEmpty(t, root, "run root")
			assertStillEmpty(t, checkout, "checkout")
		})
	}
}

func TestBenchRunPruneRemovesOnlyOldRunFolders(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-40 * 24 * time.Hour)
	plant := func(t *testing.T, dir string, mtime time.Time) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", dir, err)
		}
		if err := os.Chtimes(dir, mtime, mtime); err != nil {
			t.Fatalf("Chtimes %s: %v", dir, err)
		}
	}
	plant(t, filepath.Join(root, "small", "young-a"), time.Now())
	plant(t, filepath.Join(root, "full", "young-b"), time.Now())
	plant(t, filepath.Join(root, "small", "old-a"), old)
	plant(t, filepath.Join(root, "full", "old-b"), old)
	plant(t, filepath.Join(root, ".dt-results", "old-c"), old)
	plant(t, filepath.Join(root, ".dt-results", "young-c"), time.Now())
	// An arbitrary other root a hand run left under the run root: even 40
	// days old it must survive.
	plant(t, filepath.Join(root, "manual", "old-d"), old)

	code, _, stderr := benchRun(t, map[string]string{"BENCH_RUN_ROOT": root}, "prune")
	if code != 0 {
		t.Errorf("prune: exit status got %d, want 0 (stderr %q)", code, stderr)
	}
	gone := []string{
		filepath.Join(root, "small", "old-a"),
		filepath.Join(root, "full", "old-b"),
		filepath.Join(root, ".dt-results", "old-c"),
	}
	for _, dir := range gone {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("prune: %s still present, want it removed as older than 30 days", dir)
		}
	}
	present := []string{
		filepath.Join(root, "small", "young-a"),
		filepath.Join(root, "full", "young-b"),
		filepath.Join(root, ".dt-results", "young-c"),
		filepath.Join(root, "manual", "old-d"),
	}
	for _, dir := range present {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("prune: %s not present, want it kept (err %v)", dir, err)
		}
	}
}

func TestBenchRunPruneRequiresRunRoot(t *testing.T) {
	code, _, stderr := benchRun(t, nil, "prune")
	if code != 2 {
		t.Errorf("prune without BENCH_RUN_ROOT: exit status got %d, want 2", code)
	}
	if !strings.Contains(stderr, "set BENCH_RUN_ROOT") {
		t.Errorf("prune without BENCH_RUN_ROOT: stderr got %q, want it to contain \"set BENCH_RUN_ROOT\"", stderr)
	}
}

func TestBenchRunPruneMissingKindDirs(t *testing.T) {
	root := t.TempDir()
	// A root other things live under, but neither pruned kind ever having run.
	manualDir := filepath.Join(root, "manual", "old-c")
	if err := os.MkdirAll(manualDir, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", manualDir, err)
	}
	code, _, stderr := benchRun(t, map[string]string{"BENCH_RUN_ROOT": root}, "prune")
	if code != 0 {
		t.Errorf("prune with neither small/ nor full/ present: exit status got %d, want 0 (stderr %q)", code, stderr)
	}
	if _, err := os.Stat(manualDir); err != nil {
		t.Errorf("prune with neither small/ nor full/ present: manual/ was touched, want it untouched (err %v)", err)
	}
}

func TestBenchRunPruneEmptyRunRoot(t *testing.T) {
	root := t.TempDir()
	code, _, stderr := benchRun(t, map[string]string{"BENCH_RUN_ROOT": root}, "prune")
	if code != 0 {
		t.Errorf("prune on an empty root: exit status got %d, want 0 (stderr %q)", code, stderr)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", root, err)
	}
	if len(entries) != 0 {
		t.Errorf("prune on an empty root: got %d entries under root, want 0 created by prune", len(entries))
	}
}

// benchExport runs bench-export.sh with the env cut to PATH, a fresh gh config
// dir and no token, plus whatever the case sets, so nothing ambient (an
// authenticated gh, a stray BENCH_EXPORT_DEST or BENCH_FRESHNESS_DAYS) can reach
// the script, and returns exit status, stdout, stderr. The freshness decision
// tests rely on gh failing in this env the way it fails on a machine that never
// logged in.
func benchExport(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	cmd := exec.Command("/bin/sh", append([]string{"bench-export.sh"}, args...)...)
	// /usr/bin before /bin: the systems this runs on keep dirname and mktemp
	// in /usr/bin, and the script never resolves them without it.
	cmdEnv := []string{"PATH=/usr/bin:/bin"}
	for k, v := range env {
		if k == "GH_TOKEN" || k == "GH_CONFIG_DIR" {
			continue
		}
		cmdEnv = append(cmdEnv, k+"="+v)
	}
	// A fresh gh config dir and no token make the subprocess unauthenticated
	// even where a merged-usr PATH finds a real gh binary: the refusal the
	// freshness tests assert on must come from the script, not from ambient
	// login. The env is filtered, not faked — gh itself still runs, if present.
	cmdEnv = append(cmdEnv, "GH_CONFIG_DIR="+t.TempDir())
	cmd.Env = cmdEnv
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("bench-export.sh %s: %v", strings.Join(args, " "), err)
		}
		code = exitErr.ExitCode()
	}
	return code, out.String(), errBuf.String()
}

func TestBenchExportUsage(t *testing.T) {
	code, _, stderr := benchExport(t, nil)
	if code != 2 {
		t.Errorf("bench-export.sh with no arguments: exit status got %d, want 2", code)
	}
	if !strings.Contains(stderr, "usage: bench-export.sh") {
		t.Errorf("bench-export.sh with no arguments: stderr got %q, want it to contain \"usage: bench-export.sh\"", stderr)
	}
}

func TestBenchExportRequiresDest(t *testing.T) {
	dir := t.TempDir()
	code, _, stderr := benchExport(t, nil, dir)
	if code != 2 {
		t.Errorf("bench-export.sh %s without BENCH_EXPORT_DEST: exit status got %d, want 2", dir, code)
	}
	if !strings.Contains(stderr, "set BENCH_EXPORT_DEST") {
		t.Errorf("bench-export.sh %s without BENCH_EXPORT_DEST: stderr got %q, want it to contain \"set BENCH_EXPORT_DEST\"", dir, stderr)
	}
}

func TestBenchExportMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	code, _, stderr := benchExport(t, map[string]string{"BENCH_EXPORT_DEST": "s3://bench-bucket/runs"}, dir)
	if code != 2 {
		t.Errorf("bench-export.sh %s with BENCH_EXPORT_DEST set: exit status got %d, want 2", dir, code)
	}
	if !strings.Contains(stderr, "no such run directory") {
		t.Errorf("bench-export.sh %s with BENCH_EXPORT_DEST set: stderr got %q, want it to contain \"no such run directory\"", dir, stderr)
	}
}
