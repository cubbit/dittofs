//go:build linux

// Package fixture brings up the NFS reference: a local filesystem exported by
// the kernel NFS server, mounted beside either a second export of itself (the
// control) or the DittoFS share dt starts, over NFSv3 or NFSv4.
package fixture

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cubbit/dittofs/test/fsfuzz/fuzz"
)

// Config chooses what the fixture builds and mounts.
type Config struct {
	State  string // state directory
	Dut    string // ref: a second export; dfs: the share dt started
	Vers   string // 3, 4.0, 4.1 or 4.2
	Server string // dfs: the NFS server dt started
	Port   string // dfs: its NFS port
	Export string // dfs: its export path
	// SquashCmd, when set, is the dt helper that sets the DittoFS share's
	// squash mode; its argument is none, root or all.
	SquashCmd string
	Log       io.Writer
	Ctx       context.Context // cancels in-flight remounts; nil uses Background
}

const (
	refIP      = "127.0.0.1"
	nfsAddr    = "127.0.0.1:2049"
	fsidRef    = "8701"
	fsidDut    = "8702"
	exportBase = "rw,sync,no_subtree_check,secure,sec=sys"

	// TeardownTimeout bounds a stop that follows cancellation, leaving room
	// under the harness's two-minute grace before it sends SIGKILL.
	TeardownTimeout = 90 * time.Second

	// Timing bounds for probing the port and retrying rpc.nfsd 0.
	listenTimeout = 500 * time.Millisecond
	nfsdStopTries = 5
	nfsdStopPause = time.Second

	// rpcWaitTries bounds waitRPC's polling of rpcinfo.
	rpcWaitTries = 30

	// graceTimeSeconds is the NFSv4 grace period rpc.nfsd starts with.
	graceTimeSeconds = 10
	// graceWaitTries gives rpc.nfsd room to finish its start past the
	// configured grace period (plus a lease) before waitGrace gives up.
	graceWaitTries = 30

	noMountdClaim = "-"
)

func (c Config) exportRoot() string  { return filepath.Join(c.State, "export") }
func (c Config) refExport() string   { return filepath.Join(c.State, "export", "ref") }
func (c Config) dutExport() string   { return filepath.Join(c.State, "export", "dut") }
func (c Config) refMount() string    { return filepath.Join(c.State, "mnt", "ref") }
func (c Config) dutMount() string    { return filepath.Join(c.State, "mnt", "dut") }
func (c Config) envFile() string     { return filepath.Join(c.State, "env.json") }
func (c Config) squashState() string { return filepath.Join(c.State, "squash") }
func (c Config) marker() string      { return filepath.Join(c.State, "up") }
func (c Config) claimPath() string {
	return filepath.Join(filepath.Dir(filepath.Clean(c.State)), ".fsfuzz-nfs-claim")
}

func threads() int {
	b, err := os.ReadFile("/proc/fs/nfsd/threads")
	if err != nil {
		return -1
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// listening reports whether addr accepts a TCP connection.
func listening(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, listenTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// stopNFSDUntilQuiet stops this namespace's nfsd and confirms its threads and
// port are gone, retrying with the shared bounds.
func stopNFSDUntilQuiet(ctx context.Context) (bool, error) {
	return stopUntilQuiet(ctx, nfsdStopTries, nfsdStopPause, func(ctx context.Context) error {
		_, err := run(ctx, "rpc.nfsd", "0")
		return err
	}, func() bool { return threads() != 0 || listening(nfsAddr) })
}

// stopUntilQuiet runs stop until busy is false or tries are spent, pausing
// between tries. It returns false and the last stop error when the port stays
// busy, so the caller can keep its claim for a later reclaim.
func stopUntilQuiet(ctx context.Context, tries int, pause time.Duration, stop func(context.Context) error, busy func() bool) (bool, error) {
	var lastErr error
	for i := 0; i < tries; i++ {
		if err := stop(ctx); err != nil {
			lastErr = err
		} else {
			lastErr = nil
		}
		if !busy() {
			return true, nil
		}
		if i == tries-1 {
			break
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(pause):
		}
	}
	return false, lastErr
}

type upAction int

const (
	upProceed upAction = iota
	upReclaimMarker
	upReclaimClaim
	upRefuse
)

// upDecision decides what Up does when precondition finds threads running:
// reclaim the marker's server or a this-boot claim's server only when one of
// the recorded nfsd threads is still alive.
func upDecision(markerOwned, ownsNFSD, claimHeld bool, claimThreads, liveThreads []string, threads int) upAction {
	if threads == 0 {
		return upProceed
	}
	if markerOwned && ownsNFSD {
		return upReclaimMarker
	}
	if claimHeld && claimOwns(claimThreads, liveThreads) {
		return upReclaimClaim
	}
	return upRefuse
}

// saveNFSDTimings records the namespace's grace and lease times before
// rpc.nfsd overwrites them, so Down can put the host back as it was.
func saveNFSDTimings(state string) error {
	var errs []error
	for _, f := range []string{"nfsv4gracetime", "nfsv4leasetime"} {
		dst := filepath.Join(state, f)
		if _, err := os.Lstat(dst); err == nil {
			continue // keep the original across a run that did not restore
		}
		b, err := os.ReadFile("/proc/fs/nfsd/" + f)
		if errors.Is(err, fs.ErrNotExist) {
			continue // this kernel has no such setting
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f, err))
			continue
		}
		fh, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		_, werr := fh.Write(b)
		cerr := fh.Close()
		if werr != nil || cerr != nil {
			_ = os.Remove(dst) // a partial snapshot is not a way back
			errs = append(errs, werr, cerr)
		}
	}
	return errors.Join(errs...)
}

func restoreNFSDTimings(state string) error {
	var errs []error
	for _, f := range []string{"nfsv4gracetime", "nfsv4leasetime"} {
		dst := filepath.Join(state, f)
		b, err := os.ReadFile(dst)
		if err != nil {
			continue
		}
		if _, err := strconv.Atoi(strings.TrimSpace(string(b))); err != nil {
			_ = os.Remove(dst) // unusable: let the next Up save a fresh one
			errs = append(errs, fmt.Errorf("%s: %w", dst, err))
			continue
		}
		if err := os.WriteFile("/proc/fs/nfsd/"+f, b, 0); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f, err))
			continue
		}
		_ = os.Remove(dst)
	}
	return errors.Join(errs...)
}

// stopNFSD stops the namespace's nfsd and puts its timings back.
func stopNFSD(ctx context.Context, state string) error {
	_, err := run(ctx, "rpc.nfsd", "0")
	return errors.Join(err, restoreNFSDTimings(state))
}

func bootID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}

// writeMarker records that this fixture started nfsd on this boot. O_EXCL
// refuses a symlink or a leftover marker.
func (c Config) writeMarker() (created bool, err error) {
	id := bootID()
	if id == "" {
		return false, errors.New("cannot read the boot id; refusing to mark the host's nfsd")
	}
	p := c.marker()
	if fi, err := os.Lstat(p); err == nil {
		if fi.Mode().IsRegular() {
			if b, err := os.ReadFile(p); err == nil {
				lines := strings.Split(strings.TrimSpace(string(b)), "\n")
				if len(lines) > 0 && lines[0] == id {
					return false, nil // this fixture already owns it this boot
				}
			}
		}
		if !fi.Mode().IsRegular() {
			return false, fmt.Errorf("state marker %s is not a regular file", p)
		}
		_ = os.Remove(p)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	_, werr := f.WriteString(id)
	cerr := f.Close()
	if werr != nil {
		return true, werr
	}
	return true, cerr
}

// writeClaim records the boot, state and export paths before knfsd starts,
// so a later fixture with a different state directory can still find this
// server's claim on the host.
func (c Config) writeClaim() error {
	id := bootID()
	if id == "" {
		return errors.New("cannot read the boot id; refusing to write the knfsd claim")
	}
	p := c.claimPath()
	if fi, err := os.Lstat(p); err == nil {
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !fi.Mode().IsRegular() || !ok || int(st.Uid) != os.Geteuid() || fi.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("claim %s is not a private file of this user", p)
		}
		if err := os.Remove(p); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	lines := []string{id, c.State, c.refExport(), c.dutExport(), noMountdClaim}
	_, werr := f.WriteString(strings.Join(lines, "\n") + "\n")
	cerr := f.Close()
	return errors.Join(werr, cerr)
}

type claimInfo struct {
	state, refExport, dutExport string
	mountdPID                   int
	mountdStart                 string
	threads                     []string
}

// readClaim returns this boot's claim, if there is one.
func (c Config) readClaim() (claimInfo, bool) {
	p := c.claimPath()
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return claimInfo{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() || fi.Mode().Perm()&0o022 != 0 {
		return claimInfo{}, false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return claimInfo{}, false
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) < 2 || lines[0] == "" || lines[0] != bootID() || lines[1] == "" {
		return claimInfo{}, false
	}
	info := claimInfo{state: lines[1]}
	if len(lines) > 3 {
		info.refExport, info.dutExport = lines[2], lines[3]
	}
	if len(lines) > 4 && lines[4] != noMountdClaim {
		if pid, start, ok := parsePid(lines[4]); ok {
			info.mountdPID, info.mountdStart = pid, start
		}
	}
	if len(lines) > 5 {
		info.threads = append(info.threads, lines[5:]...)
	}
	return info, true
}

// writeClaimInfo rewrites the host claim through a temporary file in the same
// directory, preserving any identities it does not change.
func (c Config) writeClaimInfo(info claimInfo) error {
	p := c.claimPath()
	f, err := os.CreateTemp(filepath.Dir(p), ".fsfuzz-nfs-claim-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	mountd := noMountdClaim
	if info.mountdPID > 0 && info.mountdStart != "" {
		mountd = fmt.Sprintf("%d %s", info.mountdPID, info.mountdStart)
	}
	lines := []string{bootID(), info.state, info.refExport, info.dutExport, mountd}
	lines = append(lines, info.threads...)
	_, werr := f.WriteString(strings.Join(lines, "\n") + "\n")
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp)
		return errors.Join(werr, cerr)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// recordClaimNFSD adds this fixture's nfsd thread identities to the host
// claim so claim-only reclaim stops only a server this fixture started.
func (c Config) recordClaimNFSD(ids []string) error {
	info, ok := c.readClaim()
	if !ok || info.state != c.State {
		return errors.New("no claim to record nfsd threads")
	}
	info.threads = ids
	return c.writeClaimInfo(info)
}

// recordClaimMountd adds this fixture's mountd identity to the host claim so
// a reclaim whose state directory is gone can stop that daemon too.
func (c Config) recordClaimMountd() error {
	b, err := os.ReadFile(filepath.Join(c.State, "mountd.pid"))
	if err != nil {
		return err
	}
	pid, start, ok := parsePid(string(b))
	if !ok {
		return fmt.Errorf("mountd pid file %q is malformed", strings.TrimSpace(string(b)))
	}
	info, ok := c.readClaim()
	if !ok || info.state != c.State {
		return errors.New("no claim to record mountd")
	}
	info.mountdPID, info.mountdStart = pid, start
	return c.writeClaimInfo(info)
}

func (c Config) removeClaim() {
	if info, ok := c.readClaim(); ok && info.state == c.State {
		_ = os.Remove(c.claimPath())
	}
}

// safeDir creates dir and refuses anything another user could replace: a
// symlink, or a directory owned by someone else or writable by them. The
// mount root is reached by the fixture's root worker, so a hostile local user
// who could plant a symlink there would redirect that worker.
func safeDir(dir string, perm os.FileMode, gid int) error {
	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is not a directory this user owns", dir)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s: others can write to it", dir)
	}
	if gid >= 0 {
		if err := os.Chown(dir, os.Geteuid(), gid); err != nil {
			return err
		}
	}
	return os.Chmod(dir, perm)
}

func (c Config) markerOwned() bool {
	id := bootID()
	if id == "" {
		return false
	}
	b, err := os.ReadFile(c.marker())
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return len(lines) > 0 && lines[0] == id
}

// nfsdIDs returns the nfsd kernel threads' pid:starttime identities. Only
// threads carrying PF_KTHREAD count, which a user process cannot set, so a
// process cannot impersonate one by taking the name. The threads keep
// kthreadd's namespaces, so the network namespace says nothing about which
// server owns them; the before/after diff in recordNFSD keeps out threads that
// already ran, and Down's rpc.nfsd 0 acts only on this namespace's server.
func nfsdIDs() []string {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		if start, ok := parseNFSDStat(string(b)); ok {
			out = append(out, fmt.Sprintf("%d:%s", pid, start))
		}
	}
	slices.Sort(out)
	return out
}

// parseNFSDStat reads one /proc/<pid>/stat line and reports the start time if
// it is an nfsd kernel thread. comm may contain spaces and ')', so the split
// is at the last ')'.
func parseNFSDStat(line string) (start string, ok bool) {
	const pfKthread = 0x00200000 // field 9, PF_KTHREAD
	open, close := strings.IndexByte(line, '('), strings.LastIndexByte(line, ')')
	if open < 0 || close < open || line[open+1:close] != "nfsd" {
		return "", false
	}
	f := strings.Fields(line[close+1:])
	if len(f) < 20 {
		return "", false
	}
	flags, err := strconv.ParseUint(f[6], 10, 64)
	if err != nil || flags&pfKthread == 0 {
		return "", false
	}
	return f[19], true // field 22: starttime
}

// recordNFSD appends the nfsd identities that appeared since before to the
// marker, so Down stops only threads this Up started.
func (c Config) recordNFSD(before []string) error {
	seen := map[string]bool{}
	for _, id := range before {
		seen[id] = true
	}
	var ids []string
	for _, id := range nfsdIDs() {
		if !seen[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return errors.New("rpc.nfsd started no new thread to record")
	}
	f, err := os.OpenFile(c.marker(), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString("\n" + strings.Join(ids, "\n") + "\n")
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		return err
	}
	return c.recordClaimNFSD(ids)
}

// ownsNFSD reports whether a running nfsd thread still carries a start time
// this fixture recorded, so Down never stops a server it did not start.
func (c Config) ownsNFSD() bool {
	b, err := os.ReadFile(c.marker())
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) < 2 {
		return false
	}
	have := map[string]bool{}
	for _, id := range nfsdIDs() {
		have[id] = true
	}
	for _, id := range lines[1:] {
		if have[id] {
			return true
		}
	}
	return false
}

func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// stateDir is the same hardening as the SMB fixture: a directory this user
// owns, that nobody else can write to, in a parent nobody else can replace.
func stateDir(dir string, create bool) error {
	if create {
		if err := os.Mkdir(dir, 0o711); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	for _, d := range []string{filepath.Dir(dir), dir} {
		fi, err := os.Lstat(d)
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		switch {
		case !fi.IsDir():
			return fmt.Errorf("state directory %s: %s is not a directory", dir, d)
		case d == dir && (!ok || int(st.Uid) != os.Geteuid()):
			return fmt.Errorf("state directory %s belongs to another user", dir)
		case d != dir && ok && int(st.Uid) != os.Geteuid() && int(st.Uid) != 0:
			// The parent's owner can chmod or rename it, replacing the state
			// directory after it was checked.
			return fmt.Errorf("state directory %s: parent %s belongs to another user", dir, d)
		case fi.Mode().Perm()&0o022 != 0 && (d == dir || fi.Mode()&fs.ModeSticky == 0):
			return fmt.Errorf("state directory %s: others can write to %s", dir, d)
		}
	}
	return nil
}

// MountOptions is the client mount's options for one NFS base version and the
// round's drawn options; a drawn opts["vers"] overrides the base. Both sides
// use the same set; v3 sends flock and OFD locks to NLM, while v4 sends them
// to the server's NFSv4 lock operations. nolock is not used: the reference's
// own lockd is the v3 server here.
func MountOptions(vers string, port string, opts map[string]string) string {
	effective := vers
	if v, ok := opts["vers"]; ok && v != "" {
		effective = v
	}
	o := []string{"vers=" + effective, "proto=tcp", "sec=sys", "soft", "timeo=100", "retrans=2",
		"noac", "lookupcache=none", "sync", "nosharecache", "nosuid", "nodev", "nosymfollow",
		"rsize=1048576", "wsize=1048576"}
	if port != "" {
		o = append(o, "port="+port)
		if !isV4(effective) {
			o = append(o, "mountport="+port)
		}
	} else {
		o = append(o, "port=2049")
	}
	if !isV4(effective) {
		o = append(o, "mountproto=tcp")
	}
	o = append(o, "local_lock=none")
	o = fuzz.MountOptionsFor("nfs", o, opts)
	return strings.Join(o, ",")
}

// anonID is RFC 18 §2.1's anonymous principal, matching DittoFS's fixed id.
const anonID = "65534"

// exportOpts renders the reference's export options for a squash mode.
func exportOpts(fsid, squash string) string {
	o := exportBase
	switch squash {
	case "root":
		o += ",root_squash,anonuid=" + anonID + ",anongid=" + anonID
	case "all":
		o += ",all_squash,anonuid=" + anonID + ",anongid=" + anonID
	default:
		o += ",no_root_squash"
	}
	return o + ",fsid=" + fsid
}
func exportSpec(path string) string { return refIP + ":" + path }

func validVers(vers string) error {
	switch vers {
	case "3", "4.0", "4.1", "4.2":
		return nil
	}
	return fmt.Errorf("--vers %q: want 3, 4.0, 4.1 or 4.2", vers)
}

func isV4(vers string) bool { return vers == "4.0" || vers == "4.1" || vers == "4.2" }

func rpcVersion(vers string) string {
	if isV4(vers) {
		return "4"
	}
	return vers
}

// nfsdWant names the versions rpc.nfsd should enable for a run.
//
// decision: every start enables every version the fixture supports, because a
// generator 6+ epoch may draw any of them. The run's base version
// must be among them; a missing v4 minor only makes v4 epochs not run.
func nfsdWant() []string {
	return []string{"3", "4.0", "4.1", "4.2"}
}

// nfsdEnabled reports whether /proc/fs/nfsd/versions lists vers enabled.
// A bare +4 means the 4.0 minor version is enabled.
func nfsdEnabled(list, vers string) bool {
	enabled := false
	for _, f := range strings.Fields(list) {
		if len(f) < 2 {
			continue
		}
		v := f[1:]
		if v == vers || (vers == "4.0" && v == "4") {
			enabled = f[0] == '+'
		}
	}
	return enabled
}

// graceEnded reports whether /proc/fs/nfsd/v4_end_grace says the NFSv4 grace
// period is over.
func graceEnded(s string) bool { return strings.TrimSpace(s) == "Y" }

// nfsdVersions reads the versions the kernel lists and returns the -V flags
// for want, plus the versions that are missing from the kernel.
func nfsdVersions(list string, want []string) (flags []string, missing []string) {
	// The file lists every version the kernel carries, "+" enabled and "-"
	// disabled. A disabled one is still available: rpc.nfsd -V enables it.
	listed := map[string]bool{}
	for _, f := range strings.Fields(list) {
		v := strings.TrimLeft(f, "+-")
		if v == "" {
			continue
		}
		listed[v] = true
		// A bare 4 is the 4.0 minor version, matching nfsdEnabled.
		if v == "4" {
			listed["4.0"] = true
		}
	}
	for _, v := range want {
		if listed[v] {
			flags = append(flags, "-V", v)
		} else {
			missing = append(missing, v)
		}
	}
	return flags, missing
}

// nfsdStartFlags returns the -V flags for the wanted versions the kernel
// carries. Only a missing base version refuses the start; a missing v4 minor
// is left out of the start and makes a v4 epoch's mount not run.
func nfsdStartFlags(list string, want []string, base string) (flags, missing []string, err error) {
	flags, missing = nfsdVersions(list, want)
	if slices.Contains(missing, base) {
		return nil, missing, fmt.Errorf("the kernel does not serve NFS %s", base)
	}
	return flags, missing, nil
}

// nfsdWaitMajors names the RPC service majors to wait for after rpc.nfsd
// starts, from the versions it actually enabled, in stable order.
func nfsdWaitMajors(after string, want []string) []string {
	var majors []string
	for _, v := range want {
		if !nfsdEnabled(after, v) {
			continue
		}
		m := rpcVersion(v)
		if !slices.Contains(majors, m) {
			majors = append(majors, m)
		}
	}
	return majors
}

// Up exports and mounts the reference, and the Dut side.
func Up(ctx context.Context, c Config) (env *fuzz.Env, err error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("the NFS fixture must run as root")
	}
	if err := stateDir(c.State, true); err != nil {
		return nil, err
	}
	// A refused up must not leave the last run's env for `run` to load.
	_ = os.Remove(c.envFile())
	if c.Dut != "ref" && c.Dut != "dfs" {
		return nil, fmt.Errorf("--dut %q: want ref or dfs", c.Dut)
	}
	if err := validVers(c.Vers); err != nil {
		return nil, err
	}
	if c.Dut == "dfs" && (c.Server == "" || c.Port == "" || c.Export == "") {
		return nil, errors.New("the DittoFS side needs --dut-server, --dut-port and --dut-export")
	}
	if err := precondition(ctx); err != nil {
		claimed := c
		info, hasClaim := c.readClaim()
		if hasClaim {
			claimed.State = info.state
		}
		// decision: a this-boot claim whose recorded nfsd threads are alive is
		// reclaimed, as a prior boot's claim is ignored. The ceiling: it cannot
		// tell an interrupted run from a live one in any sibling state
		// directory, so a second up stops that server. Add an owner pid to the
		// claim if concurrent manual ups matter.
		if errors.Is(err, errNFSDRunning) {
			switch upDecision(claimed.markerOwned(), claimed.ownsNFSD(), hasClaim, info.threads, nfsdIDs(), threads()) {
			case upReclaimMarker:
				if c.Log != nil {
					_, _ = fmt.Fprintln(c.Log, "nfs fixture: reclaiming the server an interrupted run left")
				}
				if derr := Down(ctx, claimed); derr != nil {
					return nil, errors.Join(err, derr)
				}
				err = precondition(ctx)
			case upReclaimClaim:
				if c.Log != nil {
					_, _ = fmt.Fprintln(c.Log, "nfs fixture: reclaiming the server from its host claim")
				}
				if derr := reclaimClaim(ctx, claimed, info); derr != nil {
					return nil, errors.Join(err, derr)
				}
				err = precondition(ctx)
			case upRefuse:
				if hasClaim && !claimed.markerOwned() {
					// A stale claim from this boot whose threads are gone: clear
					// the exports and mountd it still names, but never stop the
					// running nfsd. Keep the claim while its state marker is
					// this boot's in case another fixture is still starting.
					_ = claimed.unmountAll(ctx)
					_ = unexport(ctx, info.refExport)
					_ = unexport(ctx, info.dutExport)
					if info.mountdPID > 0 && isMountd(info.mountdPID, info.mountdStart) {
						_ = syscall.Kill(info.mountdPID, syscall.SIGTERM)
					}
					_ = os.Remove(c.claimPath())
				}
			}
		}
		if err != nil {
			if c.markerOwned() || claimed.markerOwned() {
				// The marker stays: it is what lets `down` stop the nfsd an
				// earlier run of this fixture left.
				hint := "fsfuzz fixture down --proto nfs"
				if claimed.State != c.State {
					hint += " --state " + claimed.State
				}
				return nil, fmt.Errorf("%w; an earlier fixture run may still be up: run `%s`", err, hint)
			}
			return nil, err
		}
	}
	// No nfsd runs now, so any marker or claim is stale. Retry its cleanup
	// through Down, which unmounts, unexports and drops it only once clean.
	if info, ok := c.readClaim(); ok && info.state != c.State {
		old := c
		old.State = info.state
		if old.markerOwned() {
			if derr := Down(ctx, old); derr != nil {
				return nil, derr
			}
		} else {
			_ = os.Remove(c.claimPath())
		}
	}
	if c.markerOwned() {
		if derr := Down(ctx, c); derr != nil {
			return nil, derr
		}
	}
	_ = os.Remove(c.claimPath())
	defer func() {
		// decision: any failure after claiming the marker rolls back the
		// partial Up, so a failed or cancelled start never leaves nfsd or its
		// exports behind. The marker proves the server is this fixture's
		// before Down touches it.
		if err == nil || !c.markerOwned() {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), TeardownTimeout)
		defer cancel()
		if derr := Down(cleanupCtx, c); derr != nil {
			err = errors.Join(err, fmt.Errorf("rolling back fixture up: %w", derr))
		}
	}()
	if err := c.exportAndStart(ctx); err != nil {
		return nil, err
	}
	if err := c.mountAll(ctx, nil); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	env = &fuzz.Env{Proto: "nfs", Dut: c.Dut, Vers: c.Vers,
		Server: c.Server, Port: c.Port, Export: c.Export, SquashCmd: c.SquashCmd,
		RefRoot: c.refMount(), DutRoot: c.dutMount(),
		Auth: "local", Users: map[string]fuzz.UserCred{
			"admin": {Account: "Administrator", UID: 0, GID: 0, Groups: []int{21000}},
			"alice": {Account: "alice", UID: 20001, GID: 21003, Groups: []int{21000}},
			"bob":   {Account: "bob", UID: 20002, GID: 21002, Groups: []int{21000}},
			"carol": {Account: "carol", UID: 20003, GID: 21003, Groups: []int{21000}},
		}}
	b, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(c.envFile(), b, 0o600); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return env, nil
}

var errNFSDRunning = errors.New("another knfsd is running (threads != 0)")

// claimOwns reports whether any recorded nfsd thread is still alive.
func claimOwns(recorded, live []string) bool {
	have := map[string]bool{}
	for _, id := range live {
		have[id] = true
	}
	for _, id := range recorded {
		if have[id] {
			return true
		}
	}
	return false
}

// reclaimClaim clears a this-boot claim whose recorded nfsd threads are alive,
// even when its state directory or marker is gone, using the claim's exports
// and recorded identities.
func reclaimClaim(ctx context.Context, old Config, info claimInfo) error {
	_ = old.unmountAll(ctx)
	if info.mountdPID > 0 && isMountd(info.mountdPID, info.mountdStart) {
		_ = syscall.Kill(info.mountdPID, syscall.SIGTERM)
	}
	var errs []error
	if info.refExport != "" {
		errs = append(errs, unexport(ctx, info.refExport))
	}
	if info.dutExport != "" {
		errs = append(errs, unexport(ctx, info.dutExport))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	quiet, err := stopNFSDUntilQuiet(ctx)
	if !quiet {
		if err == nil {
			err = errors.New("port 2049 is still busy")
		}
		return err
	}
	_ = restoreNFSDTimings(old.State)
	old.removeClaim()
	_ = os.Remove(old.marker())
	return nil
}

// precondition refuses a host whose knfsd this fixture would have to
// reconfigure out from under someone else.
func precondition(ctx context.Context) error {
	if _, err := os.Stat("/proc/fs/nfsd"); err != nil {
		return fmt.Errorf("no kernel NFS server: %w", err)
	}
	b, err := os.ReadFile("/proc/fs/nfsd/threads")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(b)) != "0" {
		return errNFSDRunning
	}
	if _, err := exec.LookPath("exportfs"); err != nil {
		return errors.New("exportfs is not installed")
	}
	return nil
}

func (c Config) exportAndStart(ctx context.Context) error {
	if err := os.MkdirAll(c.exportRoot(), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(c.exportRoot(), 0o700); err != nil {
		return err
	}
	_ = os.Remove(c.squashState())
	for _, p := range []string{c.refExport(), c.dutExport()} {
		_ = os.RemoveAll(p) // a round directory an earlier run left
		if err := os.MkdirAll(p, 0o777); err != nil {
			return err
		}
		_ = os.Chmod(p, 0o777)
	}
	list, _ := os.ReadFile("/proc/fs/nfsd/versions")
	want := nfsdWant()
	flags, missing, err := nfsdStartFlags(string(list), want, c.Vers)
	if err != nil {
		return err
	}
	if len(missing) > 0 && c.Log != nil {
		if _, err := fmt.Fprintf(c.Log, "[fixture] the kernel does not list NFS %s; those epochs will be not run\n", strings.Join(missing, ", ")); err != nil {
			return err
		}
	}
	args := []string{"--host", refIP, "--port", "2049", "--no-udp", "--grace-time", strconv.Itoa(graceTimeSeconds), "--lease-time", "15"}
	args = append(args, flags...)
	args = append(args, "8")
	// The marker is written before nfsd starts: precondition showed no other
	// server, so whatever nfsd this starts is ours to stop, even on failure.
	created, err := c.writeMarker()
	if err != nil {
		return err
	}
	if err := c.writeClaim(); err != nil {
		return err
	}
	if err := saveNFSDTimings(c.State); err != nil {
		return err // do not change the host without a way back
	}
	before := nfsdIDs()
	if _, err := run(ctx, "rpc.nfsd", args...); err != nil {
		if threads() == 0 {
			if created {
				_ = os.Remove(c.marker()) // nothing of ours is running
			}
			c.removeClaim()
			_ = restoreNFSDTimings(c.State)
		} else {
			_ = c.recordNFSD(before) // threads started: down must still be able to stop them
		}
		return err
	}
	if err := c.recordNFSD(before); err != nil {
		if serr := stopNFSD(ctx, c.State); serr != nil {
			return errors.Join(err, serr) // the marker stays: down reports it and retries the restore
		}
		_ = os.Remove(c.marker())
		c.removeClaim()
		return err
	}
	after, _ := os.ReadFile("/proc/fs/nfsd/versions")
	if !nfsdEnabled(string(after), c.Vers) {
		return fmt.Errorf("nfsd did not enable NFS %s (versions: %s)", c.Vers, strings.TrimSpace(string(after)))
	}
	// v4 mounts resolve these paths through the pseudo-root rpc.mountd builds
	// from these non-fsid=0 exports.
	if _, err := run(ctx, "exportfs", "-i", "-o", exportOpts(fsidRef, "none"), exportSpec(c.refExport())); err != nil {
		return err
	}
	if c.Dut == "ref" {
		if _, err := run(ctx, "exportfs", "-i", "-o", exportOpts(fsidDut, "none"), exportSpec(c.dutExport())); err != nil {
			return err
		}
	}
	if err := os.WriteFile(c.squashState(), []byte("none"), 0o600); err != nil {
		return err
	}
	if err := c.startMountd(ctx); err != nil {
		return err
	}
	afterList := string(after)
	baseMajor := rpcVersion(c.Vers)
	for _, m := range nfsdWaitMajors(afterList, want) {
		if err := waitRPC(ctx, m); err != nil {
			if m != baseMajor && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				if c.Log != nil {
					if _, werr := fmt.Fprintf(c.Log, "[fixture] NFS %s did not answer; rounds using it will be not run: %v\n", m, err); werr != nil {
						return werr
					}
				}
				continue
			}
			return err
		}
	}
	if nfsdEnabled(afterList, "4.0") || nfsdEnabled(afterList, "4.1") || nfsdEnabled(afterList, "4.2") {
		if err := waitGrace(ctx); err != nil {
			if !isV4(c.Vers) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				if c.Log != nil {
					if _, werr := fmt.Fprintf(c.Log, "[fixture] NFSv4 grace did not end; v4 rounds will be not run: %v\n", err); werr != nil {
						return werr
					}
				}
				return nil
			}
			return err
		}
	}
	return nil
}

// waitRPC waits until the kernel NFS service answers on the version, so the
// first mount does not race nfsd's registration.
func waitRPC(ctx context.Context, vers string) error {
	major := rpcVersion(vers)
	for range rpcWaitTries {
		if _, err := run(ctx, "rpcinfo", "-t", "127.0.0.1", "100003", major); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("nfsd did not answer NFS %s", vers)
}

// waitGrace waits for the NFSv4 grace period to end, so the first OPEN is not
// answered with NFS4ERR_GRACE.
func waitGrace(ctx context.Context) error {
	return waitGraceFile(ctx, "/proc/fs/nfsd/v4_end_grace", time.Second, graceWaitTries)
}

func waitGraceFile(ctx context.Context, path string, pause time.Duration, tries int) error {
	var readErr error
	for i := range tries {
		b, err := os.ReadFile(path)
		if err == nil && graceEnded(string(b)) {
			return nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("read NFSv4 grace state: %w", err)
		}
		readErr = err
		if i == tries-1 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
	}
	if readErr != nil {
		return fmt.Errorf("read NFSv4 grace state after %d tries: %w", tries, readErr)
	}
	return fmt.Errorf("nfsd did not end its NFSv4 grace period after %d tries", tries)
}

func parsePid(s string) (int, string, bool) {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0, "", false
	}
	pid, err := strconv.Atoi(f[0])
	if err != nil || pid <= 0 {
		return 0, "", false
	}
	if len(f) < 2 || f[1] == "" {
		return 0, "", false
	}
	return pid, f[1], true
}

func procStart(pid int) string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	f := strings.Fields(string(b))
	if len(f) < 22 {
		return ""
	}
	return f[21]
}

func isMountd(pid int, start string) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	return start != "" && err == nil && strings.TrimSpace(string(b)) == "rpc.mountd" && procStart(pid) == start
}

// startMountd runs the MOUNT/export upcall daemon knfsd needs for every NFS
// version (v3's mount handshake and v4's export/auth upcalls). It records the
// pid and start time so Down stops only this fixture's daemon.
func (c Config) startMountd(ctx context.Context) error {
	pidFile := filepath.Join(c.State, "mountd.pid")
	if b, err := os.ReadFile(pidFile); err == nil {
		if pid, start, ok := parsePid(string(b)); ok && isMountd(pid, start) {
			return c.recordClaimMountd()
		}
	}
	// NLM's clients need statd; if the host already runs one, leave it alone.
	if _, err := run(ctx, "pgrep", "-x", "rpc.statd"); err != nil {
		_, _ = run(ctx, "rpc.statd", "--no-notify")
	}
	logPath := filepath.Join(c.State, "mountd.log")
	_ = os.Remove(logPath)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	// Not CommandContext: the command's context is cancelled when `fixture up`
	// returns, which would SIGKILL mountd with it.
	cmd := exec.Command("rpc.mountd", "--foreground", "--no-nfs-version", "2")
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return err
	}
	go func() { _ = cmd.Wait(); _ = logFile.Close() }()
	pid := cmd.Process.Pid
	start := procStart(pid)
	if start == "" {
		_ = cmd.Process.Kill()
		return errors.New("rpc.mountd exited before its pid could be recorded")
	}
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d %s", pid, start)), 0o644); err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	return c.recordClaimMountd()
}

func (c Config) mountAll(ctx context.Context, opts map[string]string) error {
	// The mounts are reached by the fixture's non-root workers, so mnt is
	// group-traversable by the dedicated gid 21000 and by no one else. The
	// per-round trees stay 0777 so the workers can create in them.
	if err := safeDir(filepath.Dir(c.refMount()), 0o710, 21000); err != nil {
		return err
	}
	squash := fuzz.ProtocolEffective("nfs", opts)["squash"]
	lastBytes, _ := os.ReadFile(c.squashState())
	last := strings.TrimSpace(string(lastBytes))
	if c.Dut != "ref" && last != squash && c.SquashCmd == "" {
		return fmt.Errorf("squash %s -> %s needs --dut-squash-cmd on a DittoFS NFS fixture", cmp.Or(last, "unset"), squash)
	}
	// Unmount both before changing either export, so no mount observes a
	// half-applied squash mode.
	for _, dir := range []string{c.refMount(), c.dutMount()} {
		_, _ = run(ctx, "umount", dir)
		_, _ = run(ctx, "umount", "-l", dir)
	}
	if last != squash {
		// Forget the old mode before changing either server: a failure part
		// way through leaves the file unset, so the next mount retries the
		// whole change instead of trusting a half-applied mode.
		if err := os.Remove(c.squashState()); err != nil && !os.IsNotExist(err) {
			return err
		}
		if _, err := run(ctx, "exportfs", "-i", "-o", exportOpts(fsidRef, squash), exportSpec(c.refExport())); err != nil {
			return err
		}
		if c.Dut == "ref" {
			if _, err := run(ctx, "exportfs", "-i", "-o", exportOpts(fsidDut, squash), exportSpec(c.dutExport())); err != nil {
				return err
			}
		} else if c.SquashCmd != "" {
			out, err := exec.CommandContext(ctx, c.SquashCmd, squash).CombinedOutput()
			if err != nil {
				return fmt.Errorf("setting DittoFS squash to %s: %w: %s", squash, err, strings.TrimSpace(string(out)))
			}
		}
		if _, err := run(ctx, "exportfs", "-f"); err != nil {
			return err
		}
		if err := os.WriteFile(c.squashState(), []byte(squash), 0o600); err != nil {
			return err
		}
	}
	refSrc, dutSrc := refIP+":"+c.refExport(), refIP+":"+c.dutExport()
	for _, m := range []struct{ dir, src string }{
		{c.refMount(), refSrc},
	} {
		if err := os.MkdirAll(m.dir, 0o755); err != nil {
			return err
		}
		if _, err := run(ctx, "mount", "-t", "nfs", m.src, m.dir, "-o", MountOptions(c.Vers, "", opts)); err != nil {
			return &fuzz.MountError{Side: fuzz.SideRef, Err: err}
		}
	}
	if err := os.MkdirAll(c.dutMount(), 0o755); err != nil {
		return err
	}
	var src string
	var port string
	if c.Dut == "ref" {
		src = dutSrc
	} else {
		if c.Server == "" || c.Port == "" || c.Export == "" {
			return errors.New("the DittoFS side needs --dut-server, --dut-port and --dut-export")
		}
		src, port = c.Server+":"+c.Export, c.Port
	}
	if _, err := run(ctx, "mount", "-t", "nfs", src, c.dutMount(), "-o", MountOptions(c.Vers, port, opts)); err != nil {
		return &fuzz.MountError{Side: fuzz.SideDut, Err: err}
	}
	return nil
}

// isMounted reads mountinfo, which, unlike mountpoint -q, never stats the
// mount and so never waits for a soft mount whose server is gone.
func isMounted(dir string) bool {
	want, err := filepath.Abs(dir)
	if err != nil {
		return true // unknown: try the umount and report its error
	}
	// Resolve the parent, never the mountpoint itself: an lstat on a dead
	// soft mount would wait for its timeout.
	if parent, err := filepath.EvalSymlinks(filepath.Dir(want)); err == nil {
		want = filepath.Join(parent, filepath.Base(want))
	}
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return true // unknown: try the umount and report its error
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, ln := range strings.Split(string(b), "\n") {
		f := strings.Fields(ln)
		if len(f) > 4 && unescape.Replace(f[4]) == want {
			return true
		}
	}
	return false
}

func (c Config) unmountAll(ctx context.Context) error {
	var errs []error
	for _, d := range []string{c.dutMount(), c.refMount()} {
		if !isMounted(d) {
			continue // a plain directory, not a mount: nothing to unmount
		}
		if _, err := run(ctx, "umount", d); err != nil {
			if _, lerr := run(ctx, "umount", "-l", d); lerr != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// unexport removes one export; an export that is already gone is not an error.
func unexport(ctx context.Context, path string) error {
	out, err := run(ctx, "exportfs", "-u", refIP+":"+path)
	if err != nil && strings.Contains(out, "Could not find") {
		return nil
	}
	return err
}

// Down removes the mounts and the exports this fixture made.
func Down(ctx context.Context, c Config) error {
	if err := stateDir(c.State, false); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if !c.markerOwned() {
		_ = os.Remove(c.marker())
		_ = os.Remove(c.envFile())
		return nil // another boot's marker, or Up never started nfsd
	}
	if env, err := Load(c); err == nil {
		c.Dut = env.Dut
	}
	_ = os.Remove(c.envFile())
	cleanErr := c.unmountAll(ctx)
	pidFile := filepath.Join(c.State, "mountd.pid")
	if b, err := os.ReadFile(pidFile); err == nil {
		if pid, start, ok := parsePid(string(b)); ok && isMountd(pid, start) {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
		_ = os.Remove(pidFile)
	}
	exportErr := unexport(ctx, c.refExport())
	// Both paths are unexported regardless of the flags `down` got: a run
	// interrupted before env.json was written may have exported either.
	exportErr = errors.Join(exportErr, unexport(ctx, c.dutExport()))
	if c.ownsNFSD() {
		quiet, err := stopNFSDUntilQuiet(ctx)
		if !quiet {
			if err == nil {
				err = errors.New("port 2049 is still busy")
			}
			return errors.Join(cleanErr, exportErr, err, fmt.Errorf("teardown did not confirm port 2049 quiet; the claim %s stays so the next up or down retries", c.claimPath()))
		}
		if err := restoreNFSDTimings(c.State); err != nil {
			cleanErr = errors.Join(cleanErr, err)
		}
	} else if threads() != 0 {
		// decision: keep the marker and the saved timings until an operator
		// acts. The cost is a down that keeps failing while a server this
		// fixture cannot prove it started runs; the benefit is never stopping
		// someone else's nfsd. The message names both ways out.
		return errors.Join(cleanErr, exportErr, fmt.Errorf("nfsd runs but no thread this fixture recorded does; stop it with `rpc.nfsd 0` if it is this fixture's, or remove %s if it is not", c.marker()))
	} else if err := restoreNFSDTimings(c.State); err != nil {
		// No nfsd runs, so writing the settings back is safe even though the
		// fixture's threads are gone.
		cleanErr = errors.Join(cleanErr, err)
	}
	if exportErr != nil {
		// The export table still names a path this fixture owns; keep the
		// claim and marker so a later down or up retries the unexport.
		return errors.Join(cleanErr, exportErr, fmt.Errorf("removing exports failed; the claim %s stays so the next up or down retries", c.claimPath()))
	}
	// The port is quiet and both exports are gone, so the host claim can go.
	// The marker means only "this fixture started nfsd".
	c.removeClaim()
	_ = os.Remove(c.marker())
	if cleanErr != nil {
		return cleanErr
	}
	for _, d := range []string{c.refExport(), c.dutExport()} {
		_ = os.RemoveAll(d)
	}

	return nil
}

// Load reads env.json written by Up.
func Load(c Config) (*fuzz.Env, error) {
	if err := stateDir(c.State, false); err != nil {
		return nil, fmt.Errorf("no fixture (run `fsfuzz fixture up` first): %w", err)
	}
	b, err := os.ReadFile(c.envFile())
	if err != nil {
		return nil, fmt.Errorf("no fixture (run `fsfuzz fixture up` first): %w", err)
	}
	var env fuzz.Env
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, err
	}
	return &env, nil
}

// WriteNotRun writes the env.json a run reads when dt cannot serve the cell.
func WriteNotRun(state, proto, dut, reason string) error {
	if err := stateDir(state, true); err != nil {
		return err
	}
	b, err := json.MarshalIndent(&fuzz.Env{Proto: proto, Dut: dut, NotRun: reason}, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(state, "env.json")
	_ = os.Remove(p)
	return os.WriteFile(p, b, 0o600)
}

// Backend is the NFS reference's fixture as the command drives it.
type Backend struct{ C *Config }

func New(c *Config) *Backend { return &Backend{C: c} }

func (b *Backend) Up(ctx context.Context) (*fuzz.Env, error) { return Up(ctx, *b.C) }
func (b *Backend) Down(ctx context.Context) error            { return Down(ctx, *b.C) }
func (b *Backend) Load() (*fuzz.Env, error)                  { return Load(*b.C) }
func (b *Backend) Hooks() fuzz.Hooks                         { return Hooks{C: *b.C} }

// Teardown stops what a cancelled run left, bounded so it finishes under the
// harness's grace period.
func Teardown(c Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), TeardownTimeout)
	defer cancel()
	return Down(ctx, c)
}

func (b *Backend) Teardown() error { return Teardown(*b.C) }

// Hooks implements fuzz.Hooks for the NFS fixture.
type Hooks struct{ C Config }

func cleanDir(dir string, root string) error {
	if strings.Contains(dir, "/") || strings.HasPrefix(dir, ".") || dir == "" {
		return errors.New("refusing to remove " + dir)
	}
	return os.RemoveAll(filepath.Join(root, dir))
}

func (h Hooks) CleanRef(dir string) error { return cleanDir(dir, h.C.refExport()) }
func (h Hooks) CleanDut(dir string) error {
	if h.C.Dut == "ref" {
		return cleanDir(dir, h.C.dutExport())
	}
	return nil // over NFS, the runner's own removal applies
}

// ResetDut is a no-op: the NFS fixture cleans the reference's export out of
// band (CleanRef) and the DUT side is a real share that the runner empties
// itself, so there is no server to reset, only a mount to keep.
func (h Hooks) ResetDut(map[string]string) error { return nil }
func (h Hooks) DutAlive() (bool, string) {
	return true, ""
}
func (h Hooks) Ticket(string, string) error {
	return errors.New("the NFS fixture does not support Kerberos yet")
}
func (h Hooks) Remount(opts map[string]string) error {
	ctx := h.C.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return h.C.mountAll(ctx, opts)
}
