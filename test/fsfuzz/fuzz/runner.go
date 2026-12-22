//go:build linux

package fuzz

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/test/fsfuzz/sd"
)

// Sides, in the order every step runs on them.
const (
	SideRef = "ref"
	SideDut = "dut"
)

var sides = []string{SideRef, SideDut}

// UserCred is one user's credentials and local uid.
type UserCred struct {
	Account  string `json:"account"`
	Password string `json:"password"`
	UID      int    `json:"uid"`
	GID      int    `json:"gid"`
	Keytab   string `json:"keytab,omitempty"`
	Groups   []int  `json:"groups,omitempty"`
}

// validate refuses a uid, gid or supplementary group outside 1..0xFFFFFFFE.
// Such a value cannot name a fixture user: a negative id or 0xFFFFFFFF would
// not set the worker's credential as intended, and 0 would leave it running as
// root, where a domain user is expected (DESIGN.md §4.1). The NFS fixture's
// admin is the exception: its workers run as the export's local uids and the
// admin is root on purpose (no_root_squash). The uint32 conversion happens
// after this.
func (c UserCred) validate(name string, allowRoot bool) error {
	const maxID = int64(math.MaxUint32)
	bad := func(id int) bool {
		return int64(id) < 0 || int64(id) >= maxID || (id == 0 && !allowRoot)
	}
	if bad(c.UID) {
		return fmt.Errorf("user %q: uid %d outside the accepted range", name, c.UID)
	}
	if bad(c.GID) {
		return fmt.Errorf("user %q: gid %d outside the accepted range", name, c.GID)
	}
	for _, g := range c.Groups {
		if bad(g) {
			return fmt.Errorf("user %q: group %d outside the accepted range", name, g)
		}
	}
	return nil
}

// Env is everything a run needs from the fixture.
type Env struct {
	Proto     string              `json:"proto"`                // smb | nfs
	Dut       string              `json:"dut"`                  // dfs | ref
	Vers      string              `json:"vers,omitempty"`       // nfs: 3, 4.0, 4.1 or 4.2
	Server    string              `json:"server,omitempty"`     // nfs --dut dfs: export's server
	Port      string              `json:"port,omitempty"`       // nfs --dut dfs: its port
	Export    string              `json:"export,omitempty"`     // nfs --dut dfs: its export path
	SquashCmd string              `json:"squash_cmd,omitempty"` // nfs --dut dfs: changes the share's squash mode
	NotRun    string              `json:"not_run,omitempty"`
	RefRoot   string              `json:"ref_root"` // mountpoint of the reference share
	DutRoot   string              `json:"dut_root"`
	Domain    string              `json:"domain"`
	Realm     string              `json:"realm"`
	Auth      string              `json:"auth"`    // ntlm | krb5
	Profile   string              `json:"profile"` // sd | posix
	Users     map[string]UserCred `json:"users"`   // by plan name: alice, bob, carol, admin
	DomainSID string              `json:"domain_sid"`
	Accounts  map[string]string   `json:"accounts"` // trustee name -> SID
	Timeout   time.Duration       `json:"timeout"`
}

// Backend is one file protocol's fixture as the command drives it: bringing
// it up, taking it down and reading back what a run needs. A new protocol
// adds a package implementing this, without changing the command's flow.
type Backend interface {
	Up(ctx context.Context) (*Env, error)
	Down(ctx context.Context) error
	Load() (*Env, error)
	Hooks() Hooks
}

// MountError is a fixture's failed mount, naming the side that refused.
type MountError struct {
	Side string
	Err  error
}

func (e *MountError) Error() string {
	return e.Side + " refused the mount: " + e.Err.Error()
}
func (e *MountError) Unwrap() error { return e.Err }

// mountRefusalSide returns the side a mount error names, if it names one.
func mountRefusalSide(err error) (string, bool) {
	var me *MountError
	if errors.As(err, &me) {
		return me.Side, true
	}
	return "", false
}

// classifyMountFailure decides what a failed mount means. A DUT refusal is a
// divergence only when the DUT's liveness is actually known (SMB) and it is
// alive: on NFS an unreachable server is indistinguishable from a refused
// option, so it stays a round that could not run. isKnown reports a scoped
// known entry that excuses the refusal.
func classifyMountFailure(err error, livenessKnown, alive bool, known *Known, eff map[string]string) (d *Divergence, isKnown bool) {
	side, ok := mountRefusalSide(err)
	if !ok || side != SideDut || !livenessKnown || !alive {
		return nil, false
	}
	var me *MountError
	_ = errors.As(err, &me)
	d = &Divergence{Sig: "mount:refused", Step: "S", Field: "mount",
		Ref: "accepted", Dut: me.Err.Error()}
	if known != nil && known.Match(d.Sig, eff) {
		return d, true
	}
	return d, false
}

// Hooks are the fixture's out-of-band actions (DESIGN.md §10).
type Hooks interface {
	// CleanRef removes a round directory on the reference server's disk.
	CleanRef(dir string) error
	// CleanDut removes a round directory on the Dut server's disk, out of
	// band, when that server exposes one.
	CleanDut(dir string) error
	// ResetDut removes and recreates the DittoFS share under opts.
	ResetDut(opts map[string]string) error
	// DutAlive reports whether the DittoFS process is running, and a log
	// tail when it is not.
	DutAlive() (bool, string)
	// Ticket writes a Kerberos credential cache for account at path.
	Ticket(account, path string) error
	// Remount mounts both shares again with opts over the fixture's fixed
	// set. nil means the fixed set alone.
	Remount(opts map[string]string) error
}

// Runner executes plans.
type Runner struct {
	env      Env
	hooks    Hooks
	resolver *sd.Resolver
	self     string
	log      io.Writer

	mu          sync.Mutex
	workers     map[string]*workerProc
	attempt     int
	rounds      int // rounds since the last DittoFS share reset
	known       *Known
	mount       mountState // the option set both shares are mounted with
	remounted   bool       // EnsureMount remounted for the last round
	remountTime time.Duration
}

// mountState is what the runner believes both shares are mounted with. The
// runner holds it under mu; the methods are the whole decision, so they can
// be tested without a fixture.
type mountState struct {
	set  bool
	opts map[string]string
}

// needs reports whether opts differs from what is mounted. The first call in
// a process always needs a mount: the fixture's own mount may carry a set a
// previous run left.
func (m *mountState) needs(opts map[string]string) bool {
	return !m.set || !maps.Equal(m.opts, opts)
}

// done records that opts is mounted.
func (m *mountState) done(opts map[string]string) {
	m.opts, m.set = maps.Clone(opts), true
}

// unknown records that the mounts may not hold the requested set, so the
// next caller mounts again.
func (m *mountState) unknown() {
	m.opts, m.set = nil, false
}

// current returns the set believed mounted.
func (m *mountState) current() map[string]string { return maps.Clone(m.opts) }

// SetKnown makes the runner record a known divergence instead of failing the
// round on it (DESIGN.md §9.1, §12.2); ends says when the round goes on.
func (r *Runner) SetKnown(k *Known) { r.known = k }

// EnsureMount mounts both shares with opts if they are not already mounted
// with that set. It closes the workers first: their handles and session
// keyrings name the old mount, so they cannot survive a remount.
func (r *Runner) EnsureMount(opts map[string]string) error {
	if r.hooks == nil {
		return nil
	}
	r.mu.Lock()
	same := !r.mount.needs(opts)
	r.remounted, r.remountTime = false, 0
	r.mu.Unlock()
	if same {
		return nil
	}
	r.Close()
	dur, err := timedRemount(r.hooks.Remount, opts, time.Now)
	if err != nil {
		// Try to put the fixed set back. If even that fails, the mounts are
		// unknown: record no set, so the next round mounts again instead of
		// trusting a mount that may not be there.
		r.mu.Lock()
		r.mount.unknown()
		r.mu.Unlock()
		if rerr := r.hooks.Remount(nil); rerr != nil {
			// Fold the restore failure in with %v: the mounts are unknown, so
			// this is a round that cannot run, not a DUT refusal.
			return fmt.Errorf("%v; restoring the fixed set failed: %v", err, rerr)
		}
		r.mu.Lock()
		r.mount.done(nil)
		r.mu.Unlock()
		return err
	}
	r.mu.Lock()
	r.mount.done(opts)
	r.remounted, r.remountTime = true, dur
	r.mu.Unlock()
	return nil
}

func (r *Runner) ensureMount(opts map[string]string) error { return r.EnsureMount(opts) }

// remountCurrent mounts both shares again with the set they should already
// have (after serverino loss or a probe retry). A failure leaves the mount
// unknown, so the next EnsureMount mounts instead of trusting stale state.
func (r *Runner) remountCurrent() error {
	r.mu.Lock()
	opts := r.mount.current()
	r.mu.Unlock()
	if r.hooks == nil {
		return nil
	}
	if err := r.hooks.Remount(opts); err != nil {
		r.mu.Lock()
		r.mount.unknown()
		r.mu.Unlock()
		return err
	}
	return nil
}

// mountedOpts returns the option set the shares are mounted with.
func (r *Runner) mountedOpts() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mount.current()
}

// MountedOptions is mountedOpts for the command, so it can restore the fixed
// set on exit only when a round changed it.
func (r *Runner) MountedOptions() map[string]string { return r.mountedOpts() }

// NewRunner builds a runner; workers start on first use.
func NewRunner(env Env, hooks Hooks, log io.Writer) (*Runner, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if env.Timeout == 0 {
		env.Timeout = 30 * time.Second
	}
	if env.Proto == "" {
		env.Proto = "smb"
	}
	if env.Dut == "" {
		env.Dut = "dfs"
	}
	res := &sd.Resolver{Accounts: map[string]sd.SID{}}
	if env.DomainSID != "" {
		res.Domain, err = sd.ParseSID(env.DomainSID)
		if err != nil {
			return nil, err
		}
	}
	for n, s := range env.Accounts {
		sid, err := sd.ParseSID(s)
		if err != nil {
			return nil, err
		}
		res.Accounts[n] = sid
	}
	for name, cred := range env.Users {
		allowRoot := env.Proto == "nfs" && name == "admin"
		if err := cred.validate(name, allowRoot); err != nil {
			return nil, err
		}
	}
	return &Runner{env: env, hooks: hooks, resolver: res, self: self, log: log, workers: map[string]*workerProc{}}, nil
}

// Resolver returns the trustee resolver.
func (r *Runner) Resolver() *sd.Resolver { return r.resolver }

// Close stops every worker.
func (r *Runner) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.workers {
		w.kill()
	}
	r.workers = map[string]*workerProc{}
}

type workerProc struct {
	cmd   *exec.Cmd
	in    io.WriteCloser
	out   *bufio.Scanner
	reply chan Reply
	dead  chan struct{}
}

func (w *workerProc) kill() {
	_ = w.in.Close()
	if w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
	_ = w.cmd.Wait()
}

func uint32s(in []int) []uint32 {
	out := make([]uint32, len(in))
	for i, v := range in {
		out[i] = uint32(v) //nolint:gosec // UserCred.validate bounds it
	}
	return out
}

// WorkerEnv is the environment variable carrying a worker's configuration.
const WorkerEnv = "FSFUZZ_WORKER"

func (r *Runner) worker(user string) (*workerProc, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if w, ok := r.workers[user]; ok {
		select {
		case <-w.dead:
			w.kill()
			delete(r.workers, user)
		default:
			return w, nil
		}
	}
	cred, ok := r.env.Users[user]
	if !ok {
		return nil, fmt.Errorf("no credentials for user %q", user)
	}
	if r.env.Auth == "krb5" {
		if err := r.kinit(cred); err != nil {
			return nil, err
		}
	}
	cfg := WorkerConfig{User: user, Account: cred.Account, Domain: r.env.Domain, Password: cred.Password,
		Auth: r.env.Auth, Keytab: cred.Keytab, Realm: r.env.Realm}
	b, _ := json.Marshal(cfg)
	cmd := exec.Command(r.self, "worker")
	cmd.Env = append(os.Environ(), WorkerEnv+"="+string(b),
		fmt.Sprintf("KRB5CCNAME=FILE:/tmp/krb5cc_%d", cred.UID))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid:    uint32(cred.UID), //nolint:gosec // UserCred.validate bounds it
			Gid:    uint32(cred.GID), //nolint:gosec // UserCred.validate bounds it
			Groups: uint32s(cred.Groups),
		},
		Setsid: true,
	}
	if user == "admin" {
		// The passthrough ioctl that sends an explicit SET_SPARSE needs
		// CAP_SYS_ADMIN (DESIGN.md §7.2); only the admin draws it.
		cmd.SysProcAttr.AmbientCaps = []uintptr{unix.CAP_SYS_ADMIN}
	}
	cmd.Stderr = r.log
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	outPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start worker %s: %w", user, err)
	}
	sc := bufio.NewScanner(outPipe)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	// One reply per request: the buffer lets a reply arrive after call gave
	// up on it and dropWorker closed the worker, instead of leaking the
	// reader goroutine on an unbuffered send.
	w := &workerProc{cmd: cmd, in: in, out: sc, reply: make(chan Reply, 1), dead: make(chan struct{})}
	go func() {
		defer close(w.dead)
		for sc.Scan() {
			var rep Reply
			if err := json.Unmarshal(sc.Bytes(), &rep); err != nil {
				rep = Reply{Fatal: "bad reply: " + err.Error()}
			}
			w.reply <- rep
		}
	}()
	r.workers[user] = w
	return w, nil
}

// kinit fills the user's credential cache, where cifs.upcall looks for the
// calling uid's tickets (DESIGN.md §4.2).
func (r *Runner) kinit(c UserCred) error {
	if r.hooks == nil {
		return fmt.Errorf("krb5 needs the fixture's hooks")
	}
	cc := fmt.Sprintf("/tmp/krb5cc_%d", c.UID)
	if err := r.hooks.Ticket(c.Account, cc); err != nil {
		return err
	}
	return os.Chown(cc, c.UID, c.GID)
}

// Errno values the runner uses for outcomes that are not system call errors.
const (
	errTimeout = -1
	errCrashed = -2
)

func prepareRawPaths(req *Request) {
	req.PathRaw = nil
	req.Path2Raw = nil
	req.TargetRaw = nil
	if req.Path != "" && !utf8.ValidString(req.Path) {
		req.PathRaw = []byte(req.Path)
	}
	if req.Path2 != "" && !utf8.ValidString(req.Path2) {
		req.Path2Raw = []byte(req.Path2)
	}
	if req.Target != "" && !utf8.ValidString(req.Target) {
		req.TargetRaw = []byte(req.Target)
	}
}

func (r *Runner) call(user string, req *Request) Reply {
	w, err := r.worker(user)
	if err != nil {
		return Reply{Fatal: err.Error()}
	}
	prepareRawPaths(req)
	b, _ := json.Marshal(req)
	if _, err := w.in.Write(append(b, '\n')); err != nil {
		r.dropWorker(user, w)
		return Reply{Errno: errCrashed}
	}
	select {
	case rep := <-w.reply:
		return rep
	case <-w.dead:
		r.dropWorker(user, w)
		return Reply{Errno: errCrashed}
	case <-time.After(r.env.Timeout):
		r.dropWorker(user, w)
		return Reply{Errno: errTimeout}
	}
}

// callUntil runs a request as user, retrying a refusal of access while a
// reference mount's sessions settle, until timeout. A real Dut's refusal is
// returned at once: there it is the difference the run exists to find.
func (r *Runner) callUntil(user string, req *Request, timeout time.Duration) Reply {
	// A reference side may still be settling; a real DittoFS side's refusal
	// is the difference the run exists to find.
	if r.env.Dut != "ref" && req.Side != SideRef {
		return r.call(user, req)
	}
	deadline := time.Now().Add(timeout)
	for {
		rep := r.call(user, req)
		if rep.Fatal != "" || rep.Errno != int(unix.EACCES) || time.Now().After(deadline) {
			return rep
		}
		r.dropUser(user)
		time.Sleep(250 * time.Millisecond)
	}
}

// dropUser ends user's worker, if one runs, so the next call signs in again
// on a fresh session keyring.
func (r *Runner) dropUser(user string) {
	r.mu.Lock()
	w := r.workers[user]
	delete(r.workers, user)
	r.mu.Unlock()
	if w != nil {
		w.kill()
	}
}

func (r *Runner) dropWorker(user string, w *workerProc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w.kill()
	if r.workers[user] == w {
		delete(r.workers, user)
	}
}

func (r *Runner) root(side string) string {
	if side == SideRef {
		return r.env.RefRoot
	}
	return r.env.DutRoot
}

// resolve turns a plan step into a request for one side.
func (r *Runner) resolve(round uint64, dir, side string, n int, s Step) (*Request, error) {
	return r.resolveStep(round, dir, side, n, s, false)
}

// resolveTree turns one of the tree's setup steps into a request. The tree
// uses operations its protocol need not draw, so those steps are exempt from
// the plan's protocol check.
func (r *Runner) resolveTree(round uint64, dir, side string, n int, s Step) (*Request, error) {
	return r.resolveStep(round, dir, side, n, s, true)
}

func (r *Runner) resolveStep(round uint64, dir, side string, n int, s Step, tree bool) (*Request, error) {
	proto := r.env.Proto
	if proto == "" {
		proto = "smb"
	}
	pr, err := ProtocolFor(proto)
	if err != nil {
		return nil, err
	}
	if !tree && !pr.Can(s.Op) {
		return nil, fmt.Errorf("protocol %s expresses no %s", proto, s.Op)
	}
	if g := pr.Gated(s.Op); !tree && g != nil && g.Needs != nil && !g.Needs(r.effectiveOptions(r.mountedOpts())) {
		return nil, fmt.Errorf("%s needs the mount option that carries it", s.Op)
	}
	req := &Request{Step: n, Side: side, Op: s.Op, Seed: round}
	a := s.Args
	abs := func(p string) string {
		if e := planPath(p); e != nil && err == nil {
			err = e
		}
		return filepath.Join(r.root(side), dir, ExpandPath(p))
	}
	if p, ok := a["path"]; ok {
		req.Path = abs(p)
	}
	if p, ok := a["path2"]; ok {
		req.Path2 = abs(p)
	}
	if t, ok := a["target"]; ok {
		expanded := ExpandPath(t)
		if t == "" || len(expanded) > maxSymlinkTarget {
			err = fmt.Errorf("symlink target %q", t)
		} else if e := planPath(t); e != nil {
			err = e
		} else {
			req.Target = expanded
		}
	}
	if v, ok := a["slot"]; ok {
		req.Slot = side + ":" + v
	}
	if v, ok := a["slot2"]; ok {
		req.Slot2 = side + ":" + v
	}
	if s.Out != "" {
		req.Slot2 = side + ":" + s.Out
	}
	size := func(k string) int64 {
		if err != nil {
			return 0
		}
		v, ok := a[k]
		if !ok {
			return 0
		}
		var x int64
		x, err = EvalSize(v)
		return x
	}
	req.Off, req.Off2, req.Len = size("off"), size("off2"), size("len")
	if err == nil && s.Op == "getdents" && req.Len <= 0 {
		err = fmt.Errorf("getdents len must be positive")
	}
	if err != nil {
		return nil, err
	}
	req.Data = a["data"]
	if v, ok := a["mode"]; ok && s.Op != "fallocate" && s.Op != "access" {
		m, e := strconv.ParseUint(v, 8, 32)
		if e != nil {
			return nil, fmt.Errorf("mode %q", v)
		}
		req.Mode = uint32(m)
		if s.Op == "mknod" {
			typ := a["type"]
			// decision: resolve checks the newest node-type domain; ParsePlan
			// already held the step to its plan's generator, and resolve has
			// no generator in hand. Overturn once resolve carries the plan's
			// generator.
			if !slices.Contains(pr.NodeTypesFor(LatestGen), typ) {
				return nil, fmt.Errorf("mknod type %q", typ)
			}
			if nodeAdminOnly(typ) && s.User != "admin" {
				return nil, fmt.Errorf("mknod type %q is admin-only", typ)
			}
			req.Mode |= nodeMode[typ]
		}
	}
	flagsOf := func(v string, t []flagName) (int, error) {
		x, e := parseFlags(v, t)
		return int(x), e
	}
	switch s.Op {
	case "open":
		req.Flags, err = flagsOf(a["flags"], openFlagNames)
	case "fallocate":
		var m uint64
		m, err = parseFlags(a["mode"], fallocNames)
		if err == nil {
			if m > math.MaxUint32 {
				err = fmt.Errorf("fallocate mode %q", a["mode"])
			} else {
				req.Mode = uint32(m)
			}
		}
	case "lseek":
		req.Whence, err = flagsOf(a["whence"], whenceNames)
	case "rename":
		req.Flags, err = flagsOf(a["flags"], renameNames)
	case "setxattr":
		req.Flags, err = flagsOf(a["flags"], xattrFlagNames)
	case "flock":
		req.Flags, err = flagsOf(a["how"], flockNames)
	case "access":
		var m int
		m, err = flagsOf(a["mode"], accessNames)
		if err != nil {
			err = fmt.Errorf("access mode %q: %w", a["mode"], err)
		} else if m < 0 || uint64(m) > math.MaxUint32 {
			err = fmt.Errorf("access mode %q: out of range", a["mode"])
		} else {
			req.Mode = uint32(m)
		}
	case "setsparse":
		req.On = a["on"] == "true"
	case "mkfiles":
		var from, count int
		from, err = strconv.Atoi(a["from"])
		if err == nil {
			count, err = strconv.Atoi(a["count"])
		}
		req.Off, req.Len = int64(from), int64(count)
	case "utimensat":
		req.ATime, err = parseTime(a["atime"])
		if err == nil {
			req.MTime, err = parseTime(a["mtime"])
		}
	case "setbtime":
		var t TimeArg
		t, err = parseTime(a["t"])
		req.BTime = fileTime(t)
	case "setdosattr":
		var v uint64
		v, err = parseFlags(a["attrs"], dosAttrNames)
		req.Attrs = uint32(v)
	case "lock", "testlock":
		if a["kind"] == "shared" {
			req.LockType = unix.F_RDLCK
		} else {
			req.LockType = unix.F_WRLCK
		}
	case "getacl":
		req.Part = a["part"]
	case "setacl":
		req.Part = a["part"]
		var d *sd.SD
		d, err = r.resolver.Parse(a["sd"])
		if err == nil {
			req.SD, err = d.Marshal()
		}
	case "aceadd":
		req.Part, req.Index = a["part"], a["index"]
		// One entry travels as a one-entry descriptor, in the list its type
		// belongs to.
		list := "D:"
		if strings.HasPrefix(a["ace"], "(AU;") || strings.HasPrefix(a["ace"], "(ML;") {
			list = "S:"
		}
		var d *sd.SD
		d, err = r.resolver.Parse(list + a["ace"])
		if err == nil {
			req.SD, err = d.Marshal()
		}
	case "acedel":
		req.Part, req.Index = a["part"], a["index"]
	case "aceedit":
		req.Part, req.Index = a["part"], a["index"]
		flags := a["aceflags"]
		if flags == "-" {
			flags = ""
		}
		var d *sd.SD
		d, err = r.resolver.Parse("D:(A;" + flags + ";" + a["mask"] + ";;;WD)")
		if err == nil {
			req.AceMask, req.AceFlags = d.DACL.ACEs[0].Mask, d.DACL.ACEs[0].Flags
		}
	case "setowner":
		req.Part = "owner"
		var d *sd.SD
		d, err = r.resolver.Parse("O:" + a["owner"] + "G:" + a["group"])
		if err == nil {
			req.SD, err = d.Marshal()
		}
	case "chown":
		req.UID, req.GID = r.localID(a["owner"]), r.localID(a["group"])
	}
	if v, ok := a["name"]; ok {
		req.XName = ExpandXattrName(v)
	}
	if v, ok := a["value"]; ok {
		pat, l, _ := strings.Cut(v, ":")
		n, e := strconv.Atoi(l)
		if e != nil {
			return nil, fmt.Errorf("xattr value %q", v)
		}
		req.XValue = make([]byte, n)
		Pattern(pat, round, n, req.XValue)
	}
	// Under sfu an SFU FIFO is a SYSTEM file, and on an NFS plan any round
	// may make a real FIFO, so a plain open of one waits for a peer that no
	// step will supply. Bounded opens are the guard.
	if s.Op == "open" && (r.mountedOpts()["sfu"] == "yes" || proto == "nfs") {
		req.NoBlock = true
	}
	return req, err
}

// maxSymlinkTarget is CIFS_MF_SYMLINK_LINK_MAXLEN, the longest target an
// mfsymlinks file can carry. It is the shared plan limit for every protocol;
// NFS generated targets are short, and a hand-written longer one is refused.
const maxSymlinkTarget = 1024

// planPath checks a path a plan names. A plan file can come from outside the
// run, so a path must be relative and have no ".." component: joined to the
// round directory, it then stays inside it. The filler name shape is reserved
// for the sweep, so a plan must not name an entry with it.
func planPath(p string) error {
	if path.IsAbs(p) {
		return fmt.Errorf("path %q is absolute", p)
	}
	for _, comp := range strings.Split(p, "/") {
		if comp == ".." {
			return fmt.Errorf("path %q has a .. component", p)
		}
		if IsFiller(strings.ToLower(comp)) {
			return fmt.Errorf("path %q names a reserved filler entry", p)
		}
	}
	return nil
}

// localID maps a trustee to the local id chown sends. In the sd profile the
// client only passes it on as a number, so any fixed mapping works as long as
// both sides get the same number.
func (r *Runner) localID(t string) int {
	if t == "-1" {
		return -1
	}
	for name, c := range r.env.Users {
		if c.Account == t || name == t {
			return c.UID
		}
	}
	if r.env.Proto == "nfs" {
		switch t {
		case "devs":
			return 21001
		case "engineering":
			return 21002
		case "fuzzers":
			return 21003
		}
	}
	for i, tr := range Trustees {
		if tr.V == t {
			return 30000 + i
		}
	}
	return 39999
}

func parseTime(v string) (TimeArg, error) {
	switch v {
	case "OMIT":
		return TimeArg{Omit: true}, nil
	case "NOW":
		return TimeArg{Now: true}, nil
	}
	sec, nsec, _ := strings.Cut(v, ".")
	s, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		return TimeArg{}, fmt.Errorf("time %q", v)
	}
	n, err := strconv.ParseInt(nsec, 10, 64)
	if err != nil {
		return TimeArg{}, fmt.Errorf("time %q", v)
	}
	return TimeArg{Sec: s, Nsec: n}, nil
}

// fileTime converts to a Windows FILETIME; times before 1601 clamp to 0.
func fileTime(t TimeArg) uint64 {
	v := (t.Sec+11644473600)*10_000_000 + t.Nsec/100
	if v < 0 {
		return 0
	}
	return uint64(v)
}

// StepResult is one step on both sides.
type StepResult struct {
	N       string // "01", or "S" for the sweep
	Line    string
	Ref     Reply
	Dut     Reply
	Diverge *Divergence
	Notes   []string
}

// Result is one run of one plan.
type Result struct {
	Plan      *Plan
	Dir       string
	Steps     []StepResult
	Diverge   *Divergence
	Known     []string // known divergences met and passed over
	Err       error    // the run itself failed: fixture, setup, plan error
	DutLog    string
	Duration  time.Duration // wall time of the whole round
	Remount   time.Duration // time inside the remount hook (including its stop-lock wait)
	Remounted bool          // the round remounted on a set change or retry after the mount was unknown
}

// timedRemount measures one remount hook call against now, so the measurement
// logic is testable with an injected clock.
func timedRemount(remount func(map[string]string) error, opts map[string]string, now func() time.Time) (time.Duration, error) {
	start := now()
	err := remount(opts)
	return now().Sub(start), err
}

// applyRemountTiming copies the last EnsureMount's result onto res.
func (r *Runner) applyRemountTiming(res *Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.remounted {
		res.Remount, res.Remounted = r.remountTime, true
	}
}

// Signature returns the divergence signature, or "".
func (res *Result) Signature() string {
	if res.Diverge == nil {
		return ""
	}
	return res.Diverge.Sig
}

// Run executes a plan once, in a fresh round directory.
func (r *Runner) Run(p *Plan) *Result {
	r.mu.Lock()
	r.attempt++
	dir := fmt.Sprintf("r%d-a%d", p.Round, r.attempt)
	r.mu.Unlock()
	res := &Result{Plan: p, Dir: dir}
	start := time.Now()
	defer func() { res.Duration = time.Since(start) }()
	var pr *Protocol
	if envPr, perr := ProtocolFor(r.env.Proto); perr == nil {
		pr = envPr
	}
	squash := false
	baseOpts := p.MountOptions
	if pr != nil && r.env.Proto == "nfs" && pr.Effective(p.MountOptions)["squash"] != "none" {
		squash = true
		baseOpts = maps.Clone(p.MountOptions)
		delete(baseOpts, "squash")
	}
	if err := r.ensureMount(baseOpts); err != nil {
		eff := r.effectiveOptions(p.MountOptions)
		// livenessKnown is false on NFS: its fixture cannot tell an
		// unreachable server from a refused option, so both stay not run.
		d, isKnown := classifyMountFailure(err, r.env.Proto != "nfs", r.dutAlive(), r.known, eff)
		switch {
		case d == nil:
			res.Err = err
		case isKnown:
			// No step ran, so the round is not covered; the known entry
			// explains why it could not run rather than counting a pass.
			res.Err = fmt.Errorf("mount refused under known options: %s", d.Sig)
		default:
			res.Diverge = d
			r.checkDut(res)
		}
		return res
	}
	r.applyRemountTiming(res)
	defer func() {
		if r.env.Proto != "nfs" {
			if b, err := os.ReadFile("/proc/mounts"); err == nil {
				r.checkServerino(res, string(b))
			}
		}
	}()
	defer func() {
		if squash {
			// Cleanup runs unsquashed as admin, as setup did.
			if err := r.ensureMount(baseOpts); err != nil {
				_, _ = fmt.Fprintf(r.log, "restore fixed mount before cleanup: %v\n", err)
			}
		}
		r.cleanup(dir)
	}()
	if err := r.setupRound(dir, p.Root); err != nil {
		res.Err = err
		return res
	}
	cmp := newComparer(r.env.Proto, r.env.Profile, r.resolver, r.effectiveOptions(p.MountOptions))
	// The tree is built as admin steps, compared like plan steps: a server
	// that cannot build it the same way diverges at a step numbered T.
	for _, ts := range p.Tree.SetupSteps(r.env.Proto) {
		sr := r.runStepFrom(p.Round, dir, ts.N, "T", ts.Step, cmp, true)
		sr.Line = "T" + strings.TrimLeft(sr.Line, "0123456789")
		res.Steps = append(res.Steps, sr)
		if sr.Ref.Fatal != "" || sr.Dut.Fatal != "" {
			res.Err = fmt.Errorf("tree setup: %s%s", sr.Ref.Fatal, sr.Dut.Fatal)
			return res
		}
		if sr.Diverge != nil && r.ends(res, ts.Step, sr.Diverge) {
			return res
		}
	}
	if squash {
		// Like the first NFS mount, a failed squash remount is unknown
		// liveness and stays not run rather than a Diverge.
		if err := r.ensureMount(p.MountOptions); err != nil {
			res.Err = err
			return res
		}
	}
	for i, s := range p.Steps {
		sr := r.runStep(p.Round, dir, i+1, fmt.Sprintf("%02d", i+1), s, cmp)
		res.Steps = append(res.Steps, sr)
		if sr.Ref.Fatal != "" || sr.Dut.Fatal != "" {
			res.Err = fmt.Errorf("step %d: %s%s", i+1, sr.Ref.Fatal, sr.Dut.Fatal)
			return res
		}
		if sr.Diverge != nil && r.ends(res, s, sr.Diverge) {
			return res
		}
		// What a descriptor write left is read back at once, as admin, and
		// compared entry by entry in order (DESIGN.md §9.1), so a server that
		// reorders, merges or drops entries diverges at the write that did it.
		if IsSDWrite(s.Op) && sr.Ref.Errno == 0 && sr.Dut.Errno == 0 && sr.Diverge == nil {
			rb := r.readBack(p.Round, dir, i+1, s, cmp)
			res.Steps = append(res.Steps, rb)
			if rb.Ref.Fatal != "" || rb.Dut.Fatal != "" {
				res.Err = fmt.Errorf("step %dR: %s%s", i+1, rb.Ref.Fatal, rb.Dut.Fatal)
				return res
			}
			// Judged as the write it reads back: a known difference in
			// what the write left is a difference in the trees.
			if rb.Diverge != nil && r.ends(res, s, rb.Diverge) {
				return res
			}
		}
	}
	if squash {
		if err := r.ensureMount(baseOpts); err != nil {
			res.Err = err
			return res
		}
	}
	r.sweep(p.Round, dir, cmp, res)
	return res
}

// readBack reads the descriptor a write step left, as admin: owner, group and
// DACL, and the SACL too when the write was of the full descriptor. Its
// divergence is signed "<op>:readback:<part>", apart from a plan's getacl.
func (r *Runner) readBack(round uint64, dir string, n int, w Step, cmp *comparer) StepResult {
	part := "ntsd"
	if w.Args["part"] == "ntsd_full" {
		part = "ntsd_full"
	}
	s := Step{User: "admin", Op: "getacl", Args: map[string]string{"path": w.Args["path"], "part": part}}
	sr := r.runStep(round, dir, n, fmt.Sprintf("%02dR", n), s, cmp)
	sr.Line = fmt.Sprintf("%02dR", n) + strings.TrimLeft(sr.Line, "0123456789")
	if sr.Diverge != nil {
		sr.Diverge.Sig = w.Op + ":readback:" + strings.TrimPrefix(sr.Diverge.Sig, "getacl:")
	}
	return sr
}

// checkServerino runs after a round, given /proc/mounts. The cifs client
// turns server inode numbers off for a whole mount when it meets a second
// name of a directory, and only a remount turns them back on, so a mount that
// lost them gives inode numbers of its own and §9.4's relation compares
// nothing on it. Its round cannot fail on the relation, which is reported as
// not run instead, and both shares are mounted again, so the next round
// starts with both alike rather than with only the share a reset remounted.
func (r *Runner) checkServerino(res *Result, mounts string) {
	off := serverinoOff(mounts, r.env.RefRoot, r.env.DutRoot)
	if len(off) == 0 {
		return
	}
	if res.Diverge != nil && res.Diverge.Field == "inode" {
		res.Err = fmt.Errorf("%s lost server inode numbers, so the inode relation compared nothing: %s",
			strings.Join(off, " and "), res.Diverge.Sig)
		res.Diverge = nil
	}
	if r.hooks != nil {
		if err := r.remountCurrent(); err != nil {
			_, _ = fmt.Fprintf(r.log, "remount after %s lost server inode numbers: %v\n", strings.Join(off, " and "), err)
		}
	}
}

// serverinoOff returns the mountpoints among roots that mounts, in
// /proc/mounts' format, lists without the serverino option.
func serverinoOff(mounts string, roots ...string) []string {
	var off []string
	for _, line := range strings.Split(mounts, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || !slices.Contains(roots, f[1]) {
			continue
		}
		if !slices.Contains(strings.Split(f[3], ","), "serverino") {
			off = append(off, f[1])
		}
	}
	return off
}

func (r *Runner) dutAlive() bool {
	if r.hooks == nil {
		return true
	}
	ok, _ := r.hooks.DutAlive()
	return ok
}

func (r *Runner) checkDut(res *Result) {
	if r.hooks == nil {
		return
	}
	if alive, tail := r.hooks.DutAlive(); !alive {
		res.DutLog = tail
	}
}

func (r *Runner) runStep(round uint64, dir string, n int, label string, s Step, cmp *comparer) StepResult {
	return r.runStepFrom(round, dir, n, label, s, cmp, false)
}

// runStepFrom is runStep with the step's origin: tree setup steps resolve
// outside the protocol's plan check.
func (r *Runner) runStepFrom(round uint64, dir string, n int, label string, s Step, cmp *comparer, tree bool) StepResult {
	sr := StepResult{N: label, Line: FormatStep(n, s)}
	var reqs [2]*Request
	for i, side := range sides {
		var req *Request
		var err error
		if tree {
			req, err = r.resolveTree(round, dir, side, n, s)
		} else {
			req, err = r.resolve(round, dir, side, n, s)
		}
		if err != nil {
			sr.Ref.Fatal = "plan: " + err.Error()
			return sr
		}
		reqs[i] = req
	}
	sr.Ref = r.call(s.User, reqs[0])
	sr.Dut = r.call(s.User, reqs[1])
	if sr.Ref.Fatal != "" || sr.Dut.Fatal != "" {
		return sr
	}
	sr.Diverge, sr.Notes = cmp.compare(s, sr.Ref, sr.Dut)
	if sr.Diverge != nil {
		sr.Diverge.Step = label
	}
	return sr
}

// setupRound creates the round directory as admin on both sides and sets the
// round root's DACL.
func (r *Runner) setupRound(dir, root string) error {
	var sdBytes []byte
	var spec RootSpec
	if r.env.Proto == "nfs" {
		s, ok := NFSRoots[root]
		if !ok {
			return fmt.Errorf("unknown NFS round root %q", root)
		}
		spec = s
	} else {
		text, ok := RoundRoots[root]
		if !ok {
			return fmt.Errorf("unknown round root %q", root)
		}
		d, err := r.resolver.Parse(text)
		if err != nil {
			return err
		}
		b, err := d.Marshal()
		if err != nil {
			return err
		}
		sdBytes = b
	}
	// A member server may still be settling just after a mount, so a setup
	// call retries a refusal for a short time every round. Five seconds is
	// bounded far below the cell's budget even when a reference stays broken,
	// while a one-shot window let a late transient fail round 200.
	setupCall := func(req *Request) Reply {
		return r.callUntil("admin", req, 5*time.Second)
	}
	for _, side := range sides {
		path := filepath.Join(r.root(side), dir)
		if rep := setupCall(&Request{Side: side, Op: "mkdir", Path: path, Mode: 0o777}); rep.Errno != 0 || rep.Fatal != "" {
			return fmt.Errorf("%s: mkdir %s: %s%s", side, dir, errName(rep.Errno), rep.Fatal)
		}
		if r.env.Proto == "nfs" {
			// chown clears setuid/setgid, so the mode goes on after it.
			if rep := setupCall(&Request{Side: side, Op: "chown", Path: path, UID: spec.UID, GID: spec.GID}); rep.Errno != 0 || rep.Fatal != "" {
				return fmt.Errorf("%s: chown round root: %s%s", side, errName(rep.Errno), rep.Fatal)
			}
			if rep := setupCall(&Request{Side: side, Op: "chmod", Path: path, Mode: spec.Mode}); rep.Errno != 0 || rep.Fatal != "" {
				return fmt.Errorf("%s: chmod round root: %s%s", side, errName(rep.Errno), rep.Fatal)
			}
			continue
		}
		if rep := setupCall(&Request{Side: side, Op: "setacl", Path: path, Part: "dacl", SD: sdBytes}); rep.Errno != 0 || rep.Fatal != "" {
			return fmt.Errorf("%s: set round root: %s%s", side, errName(rep.Errno), rep.Fatal)
		}
	}
	return nil
}

// cleanup removes a round directory (DESIGN.md §10): out of band on the
// reference; as admin over SMB on DittoFS, taking ownership where refused,
// and resetting the share when anything is left or every 100 rounds.
func (r *Runner) cleanup(dir string) {
	// Close every slot first: an open handle keeps a file from going.
	r.Close()
	if r.hooks != nil {
		if err := r.hooks.CleanRef(dir); err != nil {
			_, _ = fmt.Fprintf(r.log, "cleanup ref %s: %v\n", dir, err)
		}
		if err := r.hooks.CleanDut(dir); err != nil {
			_, _ = fmt.Fprintf(r.log, "cleanup dut %s: %v\n", dir, err)
		}
	}
	left := r.removeTree(SideDut, filepath.Join(r.env.DutRoot, dir))
	r.mu.Lock()
	r.rounds++
	// A reference Dut is cleaned out of band, so it needs no periodic reset;
	// a real server gets one every 100 rounds, as it always has.
	reset := left || r.rounds >= 100 && r.env.Dut != "ref"
	if reset {
		r.rounds = 0
	}
	r.mu.Unlock()
	if reset && r.hooks != nil {
		if err := r.hooks.ResetDut(r.mountedOpts()); err != nil {
			_, _ = fmt.Fprintf(r.log, "reset DittoFS share: %v\n", err)
			// The reset unmounts before it remounts, so a failure leaves the
			// DUT unmounted or half-mounted: mount again next round.
			r.mu.Lock()
			r.mount.unknown()
			r.mu.Unlock()
		}
		// The reset remounted the share. A worker's session keyring names the
		// old mount, so the next round signs in again instead of reusing it,
		// and gets the settling retry once more.
		r.Close()
	}
}

func (r *Runner) adminTakeOver(side, path string) {
	if r.env.Proto == "nfs" {
		r.call("admin", &Request{Side: side, Op: "chmod", Path: path, Mode: 0o777})
		r.call("admin", &Request{Side: side, Op: "chown", Path: path, UID: 0, GID: 0})
		return
	}
	own, _ := r.resolver.Parse("O:AdministratorG:DU")
	full, _ := r.resolver.Parse("D:(A;OICI;FA;;;Administrator)(A;OICI;FA;;;WD)")
	ownBin, _ := own.Marshal()
	fullBin, _ := full.Marshal()
	r.call("admin", &Request{Side: side, Op: "setowner", Path: path, Part: "owner", SD: ownBin})
	r.call("admin", &Request{Side: side, Op: "setacl", Path: path, Part: "dacl", SD: fullBin})
	r.call("admin", &Request{Side: side, Op: "setdosattr", Path: path, Attrs: 0x80})
}

// removeTree removes path recursively as admin; it reports whether anything
// is left.
func (r *Runner) removeTree(side, path string) bool {
	rep := r.call("admin", &Request{Side: side, Op: "lstat", Path: path})
	if rep.Errno == int(unix.ENOENT) {
		return false
	}
	if rep.Errno != 0 || rep.Out == nil || rep.Out.Stat == nil {
		r.adminTakeOver(side, path)
		rep = r.call("admin", &Request{Side: side, Op: "lstat", Path: path})
		if rep.Errno != 0 || rep.Out == nil || rep.Out.Stat == nil {
			return rep.Errno != int(unix.ENOENT)
		}
	}
	if rep.Out.Stat.Type == "dir" {
		ls := r.call("admin", &Request{Side: side, Op: "readdir", Path: path})
		if ls.Errno != 0 {
			r.adminTakeOver(side, path)
			ls = r.call("admin", &Request{Side: side, Op: "readdir", Path: path})
		}
		if ls.Out != nil {
			for _, e := range ls.Out.Dir {
				r.removeTree(side, filepath.Join(path, entName(e)))
			}
		}
		if r.call("admin", &Request{Side: side, Op: "rmdir", Path: path}).Errno == 0 {
			return false
		}
		r.adminTakeOver(side, path)
		return r.call("admin", &Request{Side: side, Op: "rmdir", Path: path}).Errno != 0
	}
	if r.call("admin", &Request{Side: side, Op: "unlink", Path: path}).Errno == 0 {
		return false
	}
	r.adminTakeOver(side, path)
	return r.call("admin", &Request{Side: side, Op: "unlink", Path: path}).Errno != 0
}

// sweepEntrySkipped reports a directory entry the sweep does not visit: the
// wide directory's fillers, already compared by the listing wherever a rename
// moved the directory, and client silly names whose counters differ between
// the two mounts.
func sweepEntrySkipped(p, typ string) bool {
	return (typ == "file" && IsFiller(p)) || isSillyName(path.Base(p))
}

// sweep walks the round directory as admin on both sides and compares what
// it finds (DESIGN.md §9.1). It stops at the first divergence.
func (r *Runner) sweep(round uint64, dir string, cmp *comparer, res *Result) {
	proto := r.env.Proto
	if proto == "" {
		proto = "smb"
	}
	pr, _ := ProtocolFor(proto)
	queue := []string{"."}
	for len(queue) > 0 && res.Diverge == nil {
		rel := queue[0]
		queue = queue[1:]
		ls := Step{User: "admin", Op: "readdir", Args: map[string]string{"path": rel}}
		sr := r.runStep(round, dir, 0, "S", ls, cmp)
		res.Steps = append(res.Steps, sr)
		if sweepFatal(res, sr) || sr.Diverge != nil && r.ends(res, ls, sr.Diverge) {
			return
		}
		if sr.Ref.Out == nil {
			continue
		}
		for _, e := range sr.Ref.Out.Dir {
			name := entName(e)
			p := name
			if rel != "." {
				p = rel + "/" + name
			}
			tokPath := CollapseName(name)
			if rel != "." {
				tokPath = rel + "/" + CollapseName(name)
			}
			// The wide directory's fillers are empty files the listing
			// above already compares by name and type, even if a rename
			// moved the directory; looking at each would cost thousands of
			// requests per round.
			if sweepEntrySkipped(p, e.Type) {
				continue
			}
			steps := []Step{
				{User: "admin", Op: "lstat", Args: map[string]string{"path": tokPath}},
			}
			if r.env.Proto != "nfs" {
				steps = append(steps,
					Step{User: "admin", Op: "getdosattr", Args: map[string]string{"path": tokPath}},
					Step{User: "admin", Op: "getacl", Args: map[string]string{"path": tokPath, "part": "ntsd"}},
				)
			}
			if e.Type == "file" {
				fileSteps := []Step{
					{User: "admin", Op: "open", Args: map[string]string{"path": tokPath, "flags": "O_RDONLY", "mode": "0000"}, Out: "admin.sweep"},
					{User: "admin", Op: "pread", Args: map[string]string{"slot": "admin.sweep", "off": "0", "len": "16777216+16777216"}},
				}
				if res.Plan != nil && res.Plan.Proto == "nfs" && res.Plan.Gen >= 10 {
					fileSteps = append(fileSteps, Step{User: "admin", Op: "pread", Args: map[string]string{
						"slot": "admin.sweep", "off": "16777216+16777216", "len": "16777216",
					}})
				}
				fileSteps = append(fileSteps, Step{User: "admin", Op: "close", Args: map[string]string{"slot": "admin.sweep"}})
				steps = append(steps, fileSteps...)
			}
			for _, s := range steps {
				if !pr.Can(s.Op) {
					continue // the sweep's own checks follow the protocol too
				}
				sr := r.runStep(round, dir, 0, "S", s, cmp)
				sr.Line = strings.Replace(sr.Line, "00", " S", 1)
				res.Steps = append(res.Steps, sr)
				if sweepFatal(res, sr) || sr.Diverge != nil && r.ends(res, s, sr.Diverge) {
					return
				}
			}
			if e.Type == "dir" {
				queue = append(queue, tokPath)
			}
		}
	}
}

// sweepFatal ends the sweep when a step of it could not run, as a plan step
// ends the round.
func sweepFatal(res *Result, sr StepResult) bool {
	if sr.Ref.Fatal == "" && sr.Dut.Fatal == "" {
		return false
	}
	res.Err = fmt.Errorf("sweep: %s%s", sr.Ref.Fatal, sr.Dut.Fatal)
	return true
}

// effectiveOptions is the effective option set with the fixture's base version
// filled in when the plan did not draw one, so a gen <=5 NFS run on a --vers 4.x
// fixture matches known entries by the version it actually mounted.
func (r *Runner) effectiveOptions(opts map[string]string) map[string]string {
	pr, err := ProtocolFor(r.env.Proto)
	if err != nil {
		return map[string]string{}
	}
	var base map[string]string
	if r.env.Proto == "nfs" && r.env.Vers != "" {
		base = map[string]string{"vers": r.env.Vers}
	}
	return pr.EffectiveOn(base, opts)
}

// unchanging are the operations that change nothing a later step sees. lseek
// is not one: it moves the slot's offset, which a later write uses. getdents
// moves a directory slot's offset, but only a later getdents reads it and the
// comparer keeps that slot's state, so a known divergence at getdents does not
// split the trees.
var unchanging = map[string]bool{
	"pread": true, "readdir": true, "readdirplus": true, "getdents": true, "readlink": true,
	"statfs": true, "pathconf": true, "access": true, "stat": true, "lstat": true, "fstat": true,
	"getdosattr": true, "getbtime": true, "getxattr": true, "listxattr": true, "getacl": true,
	"testlock": true,
}

// ends records step s's divergence d in res and reports whether the round
// ends there (DESIGN.md §9.1). A new divergence ends it. A known one ends it
// too, graded known, unless both sides succeeded at a step that changes
// nothing: after differing errnos, or a step that changes the tree, the two
// trees may differ, and every later step would report that again under
// another signature.
func (r *Runner) ends(res *Result, s Step, d *Divergence) bool {
	eff := map[string]string{}
	if res.Plan != nil {
		eff = r.effectiveOptions(res.Plan.MountOptions)
	}
	if r.known == nil || !r.known.Match(d.Sig, eff) {
		res.Diverge = d
		r.checkDut(res)
		return true
	}
	res.Known = append(res.Known, d.Sig)
	return d.Field == "errno" || !unchanging[s.Op]
}

func errName(e int) string {
	switch e {
	case 0:
		return "OK"
	case errTimeout:
		return "TIMEOUT"
	case errCrashed:
		return "CRASHED"
	}
	if n := unix.ErrnoName(unix.Errno(e)); n != "" {
		return n
	}
	return "E" + strconv.Itoa(e)
}
