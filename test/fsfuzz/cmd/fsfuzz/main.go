//go:build linux

// Command fsfuzz is the differential file-system fuzzer DESIGN.md describes.
//
//	fsfuzz fixture up|down          bring the protocol's reference and mounts up or down
//	fsfuzz plan --round N           print round N's plan
//	fsfuzz run --from N --count M   run rounds N..N+M-1
//	fsfuzz run --plan FILE          run one plan file
package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	nfsfixture "github.com/cubbit/dittofs/test/fsfuzz/fixture/nfs"
	smbfixture "github.com/cubbit/dittofs/test/fsfuzz/fixture/smb"
	"github.com/cubbit/dittofs/test/fsfuzz/fuzz"
	harnessfixture "github.com/cubbit/dittofs/test/harness/fixture"
	"github.com/cubbit/dittofs/test/harness/registry"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "worker":
		err = worker()
	case "plan":
		err = planCmd(os.Args[2:], os.Stdout)
	case "run":
		var code int
		code, err = runCmd(os.Args[2:])
		if err == nil {
			os.Exit(code)
		}
	case "fixture":
		err = fixtureCmd(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fsfuzz:", err)
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: fsfuzz fixture up|down [--proto smb|nfs] [--dut dfs|ref] | plan --round N [--proto smb|nfs] | run (--from N --count M | --plan FILE)")
	os.Exit(2)
}

func worker() error {
	var cfg fuzz.WorkerConfig
	if err := json.Unmarshal([]byte(os.Getenv(fuzz.WorkerEnv)), &cfg); err != nil {
		return fmt.Errorf("worker config: %w", err)
	}
	return fuzz.RunWorker(cfg, os.Stdin, os.Stdout)
}

func planCmd(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	round := fs.Uint64("round", 1, "round number")
	gen := fs.Int("gen", fuzz.LatestGen, "generator version")
	proto := fs.String("proto", "smb", "file protocol: smb or nfs")
	_ = fs.Parse(args)
	p, err := fuzz.Generate(*proto, *gen, *round)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprint(out, p.Format()); err != nil {
		return err
	}
	return nil
}

func repoRoot() string {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	return strings.TrimSpace(string(out))
}

// fixtureFlags are the flags every fixture command shares.
type fixtureFlags struct {
	state, auth, profile            string
	proto, dut, vers                string
	server, port, export, squashCmd string
}

func fixtureConfig(fs *flag.FlagSet, args []string) (smbfixture.Config, fixtureFlags) {
	var f fixtureFlags
	fs.StringVar(&f.state, "state", "", "fixture state directory")
	fs.StringVar(&f.auth, "auth", "ntlm", "ntlm or krb5")
	fs.StringVar(&f.profile, "profile", "sd", "sd or posix")
	fs.StringVar(&f.proto, "proto", "smb", "file protocol: smb or nfs")
	fs.StringVar(&f.dut, "dut", "dfs", "dfs, or ref for the reference against itself")
	fs.StringVar(&f.vers, "vers", "", "the NFS base version, for an NFS fixture (3 for generator 6 and later)")
	fs.StringVar(&f.server, "dut-server", "", "NFS: the DittoFS server dt started")
	fs.StringVar(&f.port, "dut-port", "", "NFS: its port")
	fs.StringVar(&f.export, "dut-export", "", "NFS: its export path")
	fs.StringVar(&f.squashCmd, "dut-squash-cmd", "", "NFS: helper that sets the DittoFS share's squash mode")
	_ = fs.Parse(args)
	if f.state == "" {
		f.state = "/var/tmp/fsfuzz"
		if f.proto == "nfs" {
			// The NFS mount root is group-only for its own workers; a shared
			// state would lock the SMB fixture out of its mounts.
			f.state += "-nfs"
		}
	}
	return smbfixture.Config{State: f.state, Repo: repoRoot(), Auth: f.auth, Profile: f.profile, Dut: f.dut, Log: os.Stderr}, f
}

func nfsConfig(f fixtureFlags) nfsfixture.Config {
	return nfsfixture.Config{State: f.state, Dut: f.dut, Vers: f.vers,
		Server: f.server, Port: f.port, Export: f.export, SquashCmd: f.squashCmd, Log: os.Stderr}
}

// openBackend returns the fixture for proto.
func openBackend(proto string, c *smbfixture.Config, n *nfsfixture.Config) (fuzz.Backend, error) {
	switch proto {
	case "smb":
		return smbfixture.New(c), nil
	case "nfs":
		return nfsfixture.New(n), nil
	}
	return nil, fmt.Errorf("no fixture for protocol %q", proto)
}

func fixtureCmd(args []string) error {
	if len(args) < 1 {
		usage()
	}
	fs := flag.NewFlagSet("fixture", flag.ExitOnError)
	c, f := fixtureConfig(fs, args[1:])
	if f.dut != "dfs" && f.dut != "ref" {
		return fmt.Errorf("--dut %q: want dfs or ref", f.dut)
	}
	n := nfsConfig(f)
	switch args[0] {
	case "up":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		// decision: the SMB fixture refuses --dut dfs until it gains a DittoFS
		// backend. dt's Unserved keeps the cell not run while the node serves
		// no SMB; once it does, the cell goes red until that backend lands,
		// which is the trigger to bring it up.
		if f.dut != "ref" {
			fx := &registry.Fixture{Profile: f.profile}
			if f.proto == "smb" {
				fx.SMB.Enabled = true
			} else {
				fx.NFS.Version = f.vers
			}
			why := harnessfixture.Unserved(fx)
			if why != "" {
				write := smbfixture.WriteNotRun
				if f.proto == "nfs" {
					write = nfsfixture.WriteNotRun
				}
				if err := write(f.state, f.proto, f.dut, why); err != nil {
					return err
				}
				fmt.Printf("NOT RUN: %s\n", why)
				return nil
			}
		}
		b, err := openBackend(f.proto, &c, &n)
		if err != nil {
			return err
		}
		env, err := b.Up(ctx)
		if err != nil {
			return err
		}
		if f.proto == "nfs" && ctx.Err() != nil {
			if t, ok := b.(interface{ Teardown() error }); ok {
				if derr := t.Teardown(); derr != nil {
					return errors.Join(ctx.Err(), derr)
				}
			}
			return ctx.Err()
		}
		fmt.Printf("fixture up: ref %s, dut %s\n", env.RefRoot, env.DutRoot)
		return nil
	case "down":
		b, err := openBackend(f.proto, &c, &n)
		if err != nil {
			return err
		}
		if f.proto == "nfs" {
			ctx, cancel := context.WithTimeout(context.Background(), nfsfixture.TeardownTimeout)
			defer cancel()
			// decision: once an NFS down starts, swallowing an interrupt lets
			// the bounded teardown finish instead of leaving nfsd behind.
			// The timeout is the stop, and a later up or down reclaims if it
			// expires; SMB keeps its cancellable context and no new deadline.
			sigs := make(chan os.Signal, 1)
			signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
			defer signal.Stop(sigs)
			if err := b.Down(ctx); err != nil {
				return err
			}
		} else {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if err := b.Down(ctx); err != nil {
				return err
			}
		}
		// A bare `fixture down` defaults to smb; say so when the other
		// protocol's fixture is still up, rather than exiting 0 silently.
		if f.state == "/var/tmp/fsfuzz" || f.state == "/var/tmp/fsfuzz-nfs" {
			other, otherProto := "/var/tmp/fsfuzz-nfs", "nfs"
			if f.proto == "nfs" {
				other, otherProto = "/var/tmp/fsfuzz", "smb"
			}
			if _, err := os.Stat(filepath.Join(other, "env.json")); err == nil {
				fmt.Fprintf(os.Stderr, "fsfuzz: an %s fixture is still up in %s; run `fsfuzz fixture down --proto %s`\n", otherProto, other, otherProto)
			}
		}
		return nil
	}
	usage()
	return nil
}

// preTeardownWait bounds the waits for worker close and an in-flight remount
// before the bounded teardown itself starts.
const preTeardownWait = 5 * time.Second

func signalExit(s os.Signal) int {
	switch s {
	case os.Interrupt:
		return 130
	case syscall.SIGTERM:
		return 143
	default:
		return 2
	}
}

func teardownAfterSignal(sig os.Signal, teardown func() error, log io.Writer) int {
	if err := teardown(); err != nil && log != nil {
		_, _ = fmt.Fprintf(log, "fsfuzz: teardown after %v: %v\n", sig, err)
	}
	return signalExit(sig)
}

func stopped(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// stopHooks serializes fixture changes with teardown and rejects them once a
// run has been interrupted, so an in-flight remount cannot outlive Down.
type stopHooks struct {
	fuzz.Hooks
	stopping <-chan struct{}
	mu       *sync.Mutex
}

func (h stopHooks) lock() func() {
	if h.mu == nil {
		return func() {}
	}
	h.mu.Lock()
	return h.mu.Unlock
}

func (h stopHooks) stopped() error {
	if stopped(h.stopping) {
		return errors.New("run interrupted")
	}
	return nil
}

func (h stopHooks) CleanRef(dir string) error {
	defer h.lock()()
	if err := h.stopped(); err != nil {
		return err
	}
	return h.Hooks.CleanRef(dir)
}

func (h stopHooks) CleanDut(dir string) error {
	defer h.lock()()
	if err := h.stopped(); err != nil {
		return err
	}
	return h.Hooks.CleanDut(dir)
}

func (h stopHooks) ResetDut(opts map[string]string) error {
	defer h.lock()()
	if err := h.stopped(); err != nil {
		return err
	}
	return h.Hooks.ResetDut(opts)
}

func (h stopHooks) Remount(opts map[string]string) error {
	defer h.lock()()
	if err := h.stopped(); err != nil {
		return err
	}
	return h.Hooks.Remount(opts)
}

func runCmd(args []string) (int, error) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	from := fs.Uint64("from", 1, "first round")
	count := fs.Uint64("count", 1, "number of rounds")
	gen := fs.Int("gen", fuzz.LatestGen, "generator version")
	planFile := fs.String("plan", "", "run this plan file instead of generated rounds")
	minimize := fs.Bool("minimise", true, "minimise stable failures")
	reports := fs.String("reports", "fsfuzz-reports", "where failure reports go")
	knownFile := fs.String("known", "", "known divergences (default test/fsfuzz/known-<proto>.yaml, except for a ref control)")
	stopFirst := fs.Bool("stop", false, "stop at the first new divergence")
	noProbe := fs.Bool("no-probe", false, "skip the fixture probes")
	junitFile := fs.String("junit", "", "also write one JUnit test case per round to this file, as dt reads it")
	c, f := fixtureConfig(fs, args)
	n := nfsConfig(f)
	remountCtx, cancelRemount := context.WithCancel(context.Background())
	defer cancelRemount()
	if f.proto == "nfs" {
		n.Ctx = remountCtx
	}
	b, err := openBackend(f.proto, &c, &n)
	if err != nil {
		return 2, err
	}
	// decision: only the NFS fixture holds the host's port 2049, so only a
	// cancelled NFS run has kernel nfsd to stop; SMB containers stay as they
	// are. Install this before loading the fixture so a signal during startup
	// still tears it down. The handler closes workers, blocks and serializes
	// fixture changes against teardown, unmounts and stops nfsd before
	// exiting; a normal return waits for the handler to finish or exit.
	var stopping chan struct{}
	var runner atomic.Pointer[fuzz.Runner]
	var mountMu sync.Mutex
	if f.proto == "nfs" {
		teardownCfg := nfsfixture.Config{State: n.State, Log: os.Stderr}
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
		stopping = make(chan struct{})
		done := make(chan struct{})
		finished := make(chan struct{})
		defer func() {
			signal.Stop(sigs)
			close(done)
			<-finished
		}()
		go func() {
			defer close(finished)
			handle := func(sig os.Signal) {
				close(stopping)
				cancelRemount()
				if r := runner.Load(); r != nil {
					closed := make(chan struct{})
					go func() {
						r.Close()
						close(closed)
					}()
					select {
					case <-closed:
					case <-time.After(preTeardownWait):
					}
				}
				locked := make(chan struct{})
				go func() {
					mountMu.Lock()
					close(locked)
				}()
				select {
				case <-locked:
				case <-time.After(preTeardownWait):
				}
				code := teardownAfterSignal(sig, func() error {
					return nfsfixture.Teardown(teardownCfg)
				}, os.Stderr)
				os.Exit(code)
			}
			select {
			case sig := <-sigs:
				handle(sig)
			case <-done:
				select {
				case sig := <-sigs:
					handle(sig)
				default:
				}
			}
		}()
	}
	env, err := b.Load()
	if err != nil {
		return 2, err
	}
	// Only a --dut the caller asked for is checked: its default is dfs, and
	// a documented `run` against a ref fixture leaves it out.
	dutSet := dutWasSet(fs)
	if env.Proto != f.proto || dutMismatch(dutSet, env.Dut, f.dut) {
		return 2, fmt.Errorf("fixture is %s/%s, run asks for %s/%s", env.Proto, env.Dut, f.proto, f.dut)
	}
	c.Auth, c.Profile = env.Auth, env.Profile
	c.Dut = env.Dut
	n.Dut = env.Dut
	// Only fill what the fixture recorded: an env.json written before
	// generator 2 has none of these, and the run flags still name them.
	if env.Vers != "" {
		n.Vers = env.Vers
	}
	if env.Server != "" {
		n.Server = env.Server
	}
	if env.Port != "" {
		n.Port = env.Port
	}
	if env.Export != "" {
		n.Export = env.Export
	}
	if env.SquashCmd != "" && n.SquashCmd == "" {
		n.SquashCmd = env.SquashCmd
	}
	if env.NotRun != "" {
		fmt.Printf("NOT RUN: %s\n", env.NotRun)
		return exitNotRun, nil
	}
	var plans []*fuzz.Plan
	if *planFile != "" {
		f, err := os.Open(*planFile)
		if err != nil {
			return 2, err
		}
		p, err := fuzz.ParsePlan(f)
		_ = f.Close() // opened read-only: a failed close loses nothing
		if err != nil {
			return 2, err
		}
		if p.Proto != env.Proto {
			return 2, fmt.Errorf("plan is for protocol %s, fixture is %s", p.Proto, env.Proto)
		}
		if err := checkBaseVersion(env.Proto, env.Vers, p.Gen); err != nil {
			return 2, err
		}
		plans = append(plans, p)
	} else {
		if err := checkBaseVersion(env.Proto, env.Vers, *gen); err != nil {
			return 2, err
		}
		for n := *from; n < *from+*count; n++ {
			p, err := fuzz.Generate(env.Proto, *gen, n)
			if err != nil {
				return 2, err
			}
			plans = append(plans, p)
		}
	}
	// A reference-vs-reference control compares Samba with itself, so DittoFS's
	// accepted divergences must not mask a control failure. Load the protocol's
	// known list only for a DittoFS side, or when the caller names one.
	known, err := loadKnown(env.Dut, env.Proto, *knownFile, c.Repo)
	if err != nil {
		return 2, err
	}
	hooks := b.Hooks()
	if stopping != nil {
		hooks = stopHooks{Hooks: hooks, stopping: stopping, mu: &mountMu}
	}
	r, err := fuzz.NewRunner(*env, hooks, os.Stderr)
	if err != nil {
		return 2, err
	}
	runner.Store(r)
	defer r.Close()
	r.SetKnown(known)
	// The fixture may still carry the option set a previous run left mounted;
	// the probes and the first round assume the fixed one.
	if err := r.EnsureMount(nil); err != nil {
		if stopped(stopping) {
			return 0, nil
		}
		fmt.Printf("NOT RUN: %v\n", err)
		return exitNotRun, nil
	}
	defer func() {
		if r.MountedOptions() != nil && !stopped(stopping) {
			_ = r.EnsureMount(nil)
		}
	}()
	if !*noProbe {
		if err := r.Probe(); err != nil {
			fmt.Printf("NOT RUN: %v\n", err)
			return exitNotRun, nil
		}
	}
	kernel, _ := exec.Command("uname", "-r").Output()
	// The commit names what ran only when the tree is clean; "-dirty" says it
	// was built from uncommitted changes, which no commit reproduces.
	commit, _ := exec.Command("git", "-C", c.Repo, "describe", "--always", "--abbrev=9", "--dirty", "--exclude=*").Output()
	var passed, knownN, failed, notRun int
	var cases []junitCase
	cov := newCoverage(env.Proto, coverageGen(*gen, *planFile, plans))
	for _, p := range plans {
		if stopped(stopping) {
			return 0, nil
		}
		res := r.Run(p)
		if stopped(stopping) {
			return 0, nil
		}
		tc := junitCase{
			Code:      fmt.Sprintf("round-%d", p.Round),
			Name:      fmt.Sprintf("round-%d", p.Round),
			Classname: "fs-fuzz",
			Time:      fmt.Sprintf("%.3f", res.Duration.Seconds()),
		}
		switch {
		case res.Err != nil:
			notRun++
			fmt.Printf("round %d: NOT RUN: %v\n", p.Round, res.Err)
			tc.Skipped = &junitMessage{Message: "not run: " + res.Err.Error()}
		case res.Diverge == nil && len(res.Known) > 0:
			knownN++
			fmt.Printf("round %d: ok but for known divergences %s\n", p.Round, strings.Join(res.Known, ", "))
			tc.Out = "known divergences: " + strings.Join(res.Known, ", ")
		case res.Diverge == nil:
			passed++
			fmt.Printf("round %d: ok\n", p.Round)
		default:
			failed++
			fmt.Printf("round %d: DIVERGES at step %s: %s\n", p.Round, res.Diverge.Step, res.Signature())
			tc.Failure = &junitMessage{Message: fmt.Sprintf("%s at step %s", res.Signature(), res.Diverge.Step)}
			var err error
			tc, err = handleDivergence(r, res, p, tc, cases, *junitFile, *reports, *minimize, failureMeta{
				Profile: env.Profile, Auth: env.Auth,
				Kernel: strings.TrimSpace(string(kernel)), Commit: strings.TrimSpace(string(commit)),
				MountOptions: p.MountOptions,
			})
			if err != nil {
				return 2, err
			}
		}
		cov.record(p.MountOptions, res)
		// Rewritten after every round, so a run stopped part way still
		// reports the rounds it finished.
		cases = append(cases, tc)
		if *junitFile != "" {
			if err := writeJUnit(*junitFile, cases); err != nil {
				return 2, err
			}
		}
		if tc.Failure != nil && *stopFirst {
			break
		}
	}
	fmt.Printf("\n%d passed, %d known, %d diverged, %d not run\n", passed, knownN, failed, notRun)
	if err := cov.write(*reports); err != nil {
		// The table is diagnostic: not writing it must not change the run's
		// exit status, which reports the rounds themselves.
		fmt.Fprintf(os.Stderr, "mount-option coverage and round timing: %v\n", err)
	}
	return exitCode(failed, notRun), nil
}

// checkBaseVersion refuses a generator 6+ NFS run whose fixture base is not
// the protocol's vers default. The fixture base is the single version the
// suite matrix names; a generator 6+ plan must not depend on it for the rounds
// whose effective set leaves vers at the default.
func checkBaseVersion(proto, envVers string, gen int) error {
	if proto != "nfs" {
		return nil
	}
	pr, err := fuzz.ProtocolFor(proto)
	if err != nil {
		return err
	}
	o := pr.MountOption("vers")
	if o == nil || gen < o.Since || envVers == o.Default {
		return nil
	}
	fallback := fmt.Sprintf("--gen %d for generated rounds", o.Since-1)
	if envVers == "" {
		return fmt.Errorf("NFS fixture has no recorded --vers; generator %d needs a --vers %s fixture (bring it up with --vers %s, or use %s)", gen, o.Default, o.Default, fallback)
	}
	return fmt.Errorf("NFS fixture is --vers %q; generator %d needs a --vers %s base fixture (bring it up with --vers %s, or use %s)", envVers, gen, o.Default, o.Default, fallback)
}

// failureMeta is the report header a divergence needs beyond the result itself.
type failureMeta struct {
	Profile, Auth, Kernel, Commit string
	MountOptions                  map[string]string
}

// handleDivergence persists a failing round and rewrites its report around the
// stability replays and minimisation. The JUnit case and the original plan are
// on disk before the first replay, so a timeout cannot hide the round or lose
// what replays it.
func handleDivergence(x fuzz.Executor, res *fuzz.Result, p *fuzz.Plan, tc junitCase, cases []junitCase, junitFile, reports string, minimize bool, meta failureMeta) (junitCase, error) {
	if junitFile != "" {
		early := append(append([]junitCase(nil), cases...), tc)
		if err := writeJUnit(junitFile, early); err != nil {
			return tc, err
		}
	}
	rp := &fuzz.Report{Round: p.Round, Gen: p.Gen, Profile: meta.Profile, Auth: meta.Auth,
		Kernel: meta.Kernel, Commit: meta.Commit, MountOptions: meta.MountOptions, Original: res}
	dir, err := rp.Write(reports)
	if err != nil {
		return tc, err
	}
	fmt.Printf("  report: %s\n", dir)
	tc.Failure.Message += "; report " + dir
	if junitFile != "" {
		early := append(append([]junitCase(nil), cases...), tc)
		if err := writeJUnit(junitFile, early); err != nil {
			return tc, err
		}
	}
	// A refused mount diverges before any step runs: replaying and shrinking
	// it would repeat the same expensive mount for nothing.
	stable, sigs := true, []string{res.Signature()}
	if res.Signature() != "mount:refused" {
		stable, sigs = fuzz.Stability(x, res)
	}
	rp.Stable, rp.Sigs = stable, sigs
	if _, err := rp.Write(reports); err != nil {
		return tc, err
	}
	if stable && minimize {
		rp.Minimized = fuzz.Minimize(x, res, os.Stderr)
		if _, err := rp.Write(reports); err != nil {
			return tc, err
		}
	}
	return tc, nil
}

// loadKnown reads the accepted divergences for a run. A reference control
// compares a server with itself, so it starts with no known list: DittoFS's
// accepted differences must not hide a control failure. An explicit --known
// still applies to either side.
func loadKnown(dut, proto, explicit, repo string) (*fuzz.Known, error) {
	if dut == "ref" && explicit == "" {
		return nil, nil
	}
	path := explicit
	if path == "" {
		path = filepath.Join(repo, "test/fsfuzz/known-"+proto+".yaml")
	} else if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("known divergences %s: %w", path, err)
	}
	return fuzz.LoadKnown(path, proto)
}

// covCell is one mount value's round counts.
type covCell struct{ rounds, passed, known, diverged, notRun int }

// coverage counts, per domain value the run's generator can draw, the rounds
// that mounted with it, so a run says what it explored and what it never
// drew. A round counts for every option's effective value, defaults included.
type coverage struct {
	proto    string
	opts     []fuzz.MountOption
	cells    map[string]map[string]*covCell
	rounds   int
	sameSet  []time.Duration
	changed  []time.Duration
	remounts []time.Duration
}

// coverageGen is the generator whose domain the coverage table reports: a
// plan file was drawn by its own generator, not by the --gen flag.
func coverageGen(flagGen int, planFile string, plans []*fuzz.Plan) int {
	if planFile != "" && len(plans) > 0 {
		return plans[0].Gen
	}
	return flagGen
}

func newCoverage(proto string, gen int) *coverage {
	c := &coverage{proto: proto, cells: map[string]map[string]*covCell{}}
	pr, err := fuzz.ProtocolFor(proto)
	if err != nil {
		return c
	}
	for _, o := range pr.MountOptions {
		// An option introduced after the run's generator cannot be drawn, so
		// listing it as never drawn would report a gap that does not exist.
		if o.Since > gen {
			continue
		}
		c.opts = append(c.opts, o)
		c.cells[o.Name] = map[string]*covCell{}
		for _, v := range o.Values {
			if v.Since > gen {
				continue
			}
			c.cells[o.Name][v.V] = &covCell{}
		}
	}
	return c
}

func (c *coverage) record(drawn map[string]string, res *fuzz.Result) {
	pr, err := fuzz.ProtocolFor(c.proto)
	if err != nil {
		return
	}
	c.rounds++
	// A zero Duration is a hand-built result; real runs always have one.
	if res.Err == nil && res.Diverge == nil && len(res.Known) == 0 && res.Duration > 0 {
		if res.Remounted {
			c.changed = append(c.changed, res.Duration)
			c.remounts = append(c.remounts, res.Remount)
		} else {
			c.sameSet = append(c.sameSet, res.Duration)
		}
	}
	if c.opts == nil {
		return
	}
	eff := pr.Effective(drawn)
	for _, o := range c.opts {
		cell := c.cells[o.Name][eff[o.Name]]
		if cell == nil {
			cell = &covCell{}
			c.cells[o.Name][eff[o.Name]] = cell
		}
		cell.rounds++
		switch {
		case res.Err != nil:
			cell.notRun++
		case res.Diverge != nil:
			cell.diverged++
		case len(res.Known) > 0:
			cell.known++
		default:
			cell.passed++
		}
	}
}

// write saves the coverage table and prints its path.
func (c *coverage) write(dir string) error {
	if c.rounds == 0 {
		return nil
	}
	var b strings.Builder
	if c.opts != nil {
		fmt.Fprintf(&b, "# mount-option coverage, %s, %d rounds\n", c.proto, c.rounds)
		fmt.Fprintf(&b, "%-14s %-10s %7s %7s %6s %8s %7s\n", "option", "value", "rounds", "passed", "known", "diverged", "notrun")
	}
	for _, o := range c.opts {
		for _, v := range o.Values {
			cell := c.cells[o.Name][v.V]
			if cell == nil {
				continue
			}
			mark := ""
			switch {
			case cell.rounds == 0:
				mark = " (never drawn)"
			case cell.notRun == cell.rounds:
				mark = " (all not run)"
			}
			fmt.Fprintf(&b, "%-14s %-10s %7d %7d %6d %8d %7d%s\n",
				o.Name, v.V, cell.rounds, cell.passed, cell.known, cell.diverged, cell.notRun, mark)
		}
	}
	roundNoun, remountNoun := "rounds", "remounts"
	if len(c.sameSet)+len(c.changed) == 1 {
		roundNoun = "round"
	}
	if len(c.remounts) == 1 {
		remountNoun = "remount"
	}
	if b.Len() > 0 {
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "# round timing, %s: %d timed %s, %d %s\n",
		c.proto, len(c.sameSet)+len(c.changed), roundNoun, len(c.remounts), remountNoun)
	writeTiming(&b, "same-set round", c.sameSet)
	writeTiming(&b, "first-after-change round", c.changed)
	writeTiming(&b, "remount hook", c.remounts)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, "mount-options.txt")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return err
	}
	fmt.Printf("mount-option coverage and round timing: %s\n", path)
	return nil
}

// writeTiming writes the median and p90 of one class of durations in seconds.
func writeTiming(b *strings.Builder, label string, ds []time.Duration) {
	if len(ds) == 0 {
		fmt.Fprintf(b, "%-24s n=0\n", label)
		return
	}
	s := append([]time.Duration(nil), ds...)
	slices.Sort(s)
	median := s[len(s)/2]
	if len(s)%2 == 0 {
		lo, hi := s[len(s)/2-1], s[len(s)/2]
		median = lo + (hi-lo)/2
	}
	// Nearest-rank p90: ceil(0.9*n)-1.
	p90 := s[(len(s)*9+9)/10-1]
	fmt.Fprintf(b, "%-24s n=%d median=%.3fs p90=%.3fs\n",
		label, len(s), median.Seconds(), p90.Seconds())
}

// dutMismatch reports a DUT the caller asked for that the fixture is not.
// A --dut left at its default asserts nothing: the fixture's own DUT rules.
func dutMismatch(dutSet bool, envDut, flagDut string) bool {
	return dutSet && envDut != flagDut
}

// dutWasSet reports whether the caller passed --dut at all, not its default.
func dutWasSet(fs *flag.FlagSet) bool {
	set := false
	fs.Visit(func(fl *flag.Flag) { set = set || fl.Name == "dut" })
	return set
}

// junitCase is one round as a JUnit test case. Code is the name dt gives
// the test, the round within the fs-fuzz suite (DESIGN.md §12.3).
type junitCase struct {
	XMLName   xml.Name      `xml:"testcase"`
	Code      string        `xml:"code,attr"`
	Name      string        `xml:"name,attr"`
	Classname string        `xml:"classname,attr"`
	Time      string        `xml:"time,attr,omitempty"`
	Failure   *junitMessage `xml:"failure"`
	Skipped   *junitMessage `xml:"skipped"`
	Out       string        `xml:"system-out,omitempty"`
}

type junitMessage struct {
	Message string `xml:"message,attr"`
}

// writeJUnit writes the rounds run so far as one JUnit test suite.
func writeJUnit(path string, cases []junitCase) error {
	b, err := xml.MarshalIndent(struct {
		XMLName xml.Name    `xml:"testsuite"`
		Name    string      `xml:"name,attr"`
		Tests   int         `xml:"tests,attr"`
		Cases   []junitCase `xml:"testcase"`
	}{Name: "fs-fuzz", Tests: len(cases), Cases: cases}, "", "  ")
	if err != nil {
		return err
	}
	// Write beside and rename: a kill mid-write must not leave invalid XML
	// that loses every finished round.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".fsfuzz-junit-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(append([]byte(xml.Header), b...)); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}

// exitNotRun is the status dt grades as not run rather than failed (RFC 29
// §4.6): a fixture that failed its own probe, or rounds the run was asked for
// and did not run.
const exitNotRun = 75

// exitCode is run's exit status. A new divergence wins over rounds not run:
// it is a finding, and grading the run not run would hide it.
func exitCode(failed, notRun int) int {
	switch {
	case failed > 0:
		return 1
	case notRun > 0:
		return exitNotRun
	}
	return 0
}
