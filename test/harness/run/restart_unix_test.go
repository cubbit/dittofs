//go:build unix

package run

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/test/harness/fixture"
	"github.com/cubbit/dittofs/test/harness/registry"
	"github.com/cubbit/dittofs/test/harness/report"
)

// repoRoot is the checkout this package is in, whose dfs and dt the tests
// build.
const repoRoot = "../../.."

// build builds the program of the checkout at pkg into a directory of the
// test's and returns its path.
func build(t *testing.T, pkg string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), filepath.Base(pkg))
	if out, err := exec.Command("go", "build", "-o", bin, pkg).CombinedOutput(); err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, out)
	}
	return bin
}

// journalMount skips the test on a host whose temporary directory's mount the
// journal's platform check refuses: dfs init opens its journal under that
// check, on the same mount.
func journalMount(t *testing.T) {
	t.Helper()
	if _, err := journal.Init(t.Context(), t.TempDir(), [16]byte{1}); errors.Is(err, journal.ErrUnsuitableStorage) {
		t.Skipf("the journal's platform check refuses the temporary directory's mount (%v); set TMPDIR to a directory on a suitable mount", err)
	} else if err != nil {
		t.Fatalf("journal init on a scratch directory: %v", err)
	}
}

// startServer builds dfs and starts fixture f from it, and returns the server
// and its output directory, where dfs.log is.
func startServer(t *testing.T, ctx context.Context, f registry.Fixture) (*fixture.Server, string) {
	t.Helper()
	journalMount(t)
	dfs := build(t, "github.com/cubbit/dittofs/cmd/dfs")
	out := t.TempDir()
	var w strings.Builder
	s, err := fixture.Start(ctx, f, filepath.Dir(dfs), out, &w)
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(out, "dfs.log"))
		t.Fatalf("Start: %v\n%s\ndfs.log:\n%s", err, w.String(), log)
	}
	t.Cleanup(func() { _ = s.Stop() })
	return s, out
}

// serveHook makes s's restart hook and serves it until the test ends, and
// returns it with the stop that serve returned.
func serveHook(t *testing.T, ctx context.Context, s restarter) (restartHook, func()) {
	t.Helper()
	h, err := newRestartHook(s, "dt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(h.sock)) })
	stop, err := h.serve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return h, stop
}

// starts counts the starts of dfs in its log under out: each logs the API's
// address once.
func starts(t *testing.T, out string) int {
	t.Helper()
	log, err := os.ReadFile(filepath.Join(out, "dfs.log"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(log), "node: listening api=")
}

// A reboot through the hook's socket halts dfs and starts it again over its
// installation, and is answered only once the new start serves: dfs.log
// holds one more start when the answer comes. The new start serves NFS at
// the fixture's 30 s lease, the pynfs cells' own, since the node reads the
// lease setting again as it starts: the grace a reboot test waits out stays
// one lease of the suite's fixture.
func TestRestartReboots(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	s, out := startServer(t, ctx, registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Lease: "30s"})
	h, stop := serveHook(t, ctx, s)
	before := starts(t, out)
	if err := AskRestart(h.sock, []string{"reboot"}); err != nil {
		t.Fatalf("reboot: %v, want it answered ok", err)
	}
	if got := starts(t, out); got != before+1 {
		t.Errorf("dfs.log holds %d starts when the reboot is answered, want %d, one more than before it", got, before+1)
	}
	stop() // the server is the test's alone again
	if got := leaseTime(t, ctx, s); got != 30 {
		t.Errorf("after the reboot the node grants a lease_time of %d s, want the fixture's 30", got)
	}
}

// The squash verb sets the fixture share's squash mode and answers ok, without
// restarting dfs.
func TestRestartAnswersSquash(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s, out := startServer(t, ctx, registry.Fixture{Profile: "memory"})
	h, _ := serveHook(t, ctx, s)
	before := starts(t, out)
	for _, mode := range []string{"root", "all", "none"} {
		if err := AskRestart(h.sock, []string{"squash", mode}); err != nil {
			t.Errorf("squash %s: %v, want it answered ok", mode, err)
		}
	}
	if err := AskRestart(h.sock, []string{"squash", "bogus"}); err == nil {
		t.Error("squash bogus was answered ok, want the mode refused")
	}
	if got := starts(t, out); got != before {
		t.Errorf("dfs.log holds %d starts after squash changes, want %d: none restarts it", got, before)
	}
}

// Any verb but reboot and squash, as pynfs's delegation tests send unlink, rename, link
// and chmod, is answered ok at once, with nothing done: dfs isn't restarted.
func TestRestartAnswersOtherVerbs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s, out := startServer(t, ctx, registry.Fixture{Profile: "memory"})
	h, _ := serveHook(t, ctx, s)
	before := starts(t, out)
	for _, args := range [][]string{{"unlink", "/export/a"}, {"rename", "/export/a", "/export/b"}, {"link", "/export/a", "/export/b"}, {"chmod", "0777", "/export/a"}} {
		if err := AskRestart(h.sock, args); err != nil {
			t.Errorf("%q: %v, want it answered ok", args, err)
		}
	}
	if got := starts(t, out); got != before {
		t.Errorf("dfs.log holds %d starts after the other verbs, want %d: none restarts it", got, before)
	}
}

// A reboot whose restart fails is answered with why, which the helper
// returns, as when dfs had already ended before it.
func TestRestartAnswersAFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s, _ := startServer(t, ctx, registry.Fixture{Profile: "memory"})
	h, _ := serveHook(t, ctx, s)
	if err := s.Kill(); err != nil {
		t.Fatal(err)
	}
	err := AskRestart(h.sock, []string{"reboot"})
	if err == nil || !strings.Contains(err.Error(), "the restart failed: ") || !strings.Contains(err.Error(), "exited on its own before Halt") {
		t.Errorf("reboot of a dfs already ended: %v, want the restart failed because dfs exited on its own before Halt", err)
	}
}

// A cell's command that holds {restart} runs it as a program, which has dt
// restart the cell's server while the command runs; once the cell ends, the
// program and its socket are gone.
func TestRestartCell(t *testing.T) {
	journalMount(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	dt := build(t, "github.com/cubbit/dittofs/cmd/dt")
	y := `suites:
  r:
    cmd: ["{restart} reboot", { sh: 'echo {restart} > {out}/restart' }]
    fixture: { profile: memory }
`
	// The registry is the test's alone; the run builds dfs from the checkout.
	r, err := registry.Parse(t.TempDir(), []byte(head+y))
	if err != nil {
		t.Fatal(err)
	}
	cells, err := Select(t.TempDir(), r, "r", "", "pr", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var w strings.Builder
	rep, err := Run(ctx, cells, Options{Root: repoRoot, Results: t.TempDir(), Out: &w, self: dt})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Outcomes) != 1 || rep.Outcomes[0].Result != report.Passed {
		t.Fatalf("outcomes %+v, want the cell passed\n%s", rep.Outcomes, w.String())
	}
	out := filepath.Join(rep.Dir, "r")
	if got := starts(t, out); got != 2 {
		t.Errorf("dfs.log holds %d starts, want 2: the fixture's and the reboot's\n%s", got, w.String())
	}
	program := strings.TrimSpace(readFile(t, filepath.Join(out, "restart")))
	if _, err := os.Stat(filepath.Dir(program)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after the cell, %s: %v, want the hook's directory removed", filepath.Dir(program), err)
	}
}

// NFSv4's program, version and procedure, the operations leaseTime sends, and
// lease_time's attribute number (RFC 7530 sections 16.2, 16.24, 16.7, 5.8.1.11).
const (
	nfsProg         = 100003
	nfs4Vers        = 4
	nfs4Compound    = 1
	op4GetAttr      = 9
	op4PutRootFH    = 24
	leaseOps        = 2 // PUTROOTFH, GETATTR
	fattr4LeaseTime = 10
)

// leaseTime asks s's NFS adapter, over a connection of its own, for the
// lease_time it grants: PUTROOTFH and GETATTR in one NFSv4.0 COMPOUND.
func leaseTime(t *testing.T, ctx context.Context, s *fixture.Server) uint32 {
	t.Helper()
	vals := s.Placeholders()
	addr, err := netip.ParseAddrPort(net.JoinHostPort(vals["server"], vals["nfs-port"]))
	if err != nil {
		t.Fatalf("the NFS address: %v", err)
	}
	c, err := nfsclient.Dial(ctx, addr)
	if err != nil {
		t.Fatalf("dialling the NFS adapter: %v", err)
	}
	defer func() { _ = c.Close() }()
	var w nfswire.Writer
	w.Opaque(nil) // the tag
	w.Uint32(0)   // the minor version
	w.Uint32(leaseOps)
	w.Uint32(op4PutRootFH)
	w.Uint32(op4GetAttr)
	w.Uint32(1) // the bitmap's one word
	w.Uint32(1 << fattr4LeaseTime)
	reply, err := c.Do(ctx, nfsclient.Call{Prog: nfsProg, Vers: nfs4Vers, Proc: nfs4Compound, Cred: nfsclient.AuthSys(0, 0), Args: w.Bytes()})
	if err != nil || reply.Denied || reply.Stat != 0 {
		t.Fatalf("COMPOUND: %v, denied=%v accept stat=%d", err, reply.Denied, reply.Stat)
	}
	// COMPOUND4res: its status, tag and results' count; PUTROOTFH's
	// operation and status; GETATTR's operation and status, then its fattr4,
	// the bitmap's words and the values, lease_time alone.
	r := nfswire.NewReader(reply.Body)
	status, err := r.Uint32()
	if err == nil && status == 0 {
		_, err = r.Opaque()
	}
	for range 1 + 2*leaseOps {
		if err == nil {
			_, err = r.Uint32()
		}
	}
	var words uint32
	if err == nil {
		words, err = r.Uint32()
	}
	for range words {
		if err == nil {
			_, err = r.Uint32()
		}
	}
	var attrs []byte
	if err == nil {
		attrs, err = r.Opaque()
	}
	var lease uint32
	if err == nil {
		lease, err = nfswire.NewReader(attrs).Uint32()
	}
	if err != nil || status != 0 {
		t.Fatalf("the COMPOUND's reply: status %d, %v", status, err)
	}
	return lease
}
