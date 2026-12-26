//go:build linux

// Package fixture brings up DESIGN.md §3's topology on this host: the AD-DC
// fixture's domain controller, two Samba member servers — the reference and
// the control that stands in for DittoFS while the node serves no SMB — and
// the two kernel cifs mounts the fuzzer drives.
package fixture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cubbit/dittofs/test/fsfuzz/fuzz"
)

// Config chooses what the fixture builds.
type Config struct {
	State   string // state directory
	Repo    string // repository root, to build the DC and reference images
	Dut     string // ref: a second Samba server stands in for the DittoFS share
	Auth    string // ntlm | krb5
	Profile string // sd | posix
	Log     io.Writer
}

const (
	network   = "fsfuzz"
	subnet    = "10.89.77.0/24"
	gatewayIP = "10.89.77.1"
	dcIP      = "10.89.77.10"
	refIP     = "10.89.77.11"
	ref2IP    = "10.89.77.12"
	dcName    = "fsfuzz-dc"
	refName   = "fsfuzz-ref"
	ref2Name  = "fsfuzz-ref2"
	refImage  = "fsfuzz-ref"
	dcImage   = "dittofs-ad-dc-test"
	realm     = "DITTOFS.AD"
	domain    = "DITTOFS"
	adminPass = "Passw0rd!2024"
	userPass  = "TestPassword01!"
	shareName = "profiles"
)

// Paths of the fixture's state.
func (c Config) envFile() string  { return filepath.Join(c.State, "env.json") }
func (c Config) refMount() string { return filepath.Join(c.State, "mnt", "ref") }
func (c Config) dutMount() string { return filepath.Join(c.State, "mnt", "dut") }
func (c Config) keytabs() string  { return filepath.Join(c.State, "keytabs") }

// stateDir makes the state directory dir, or checks the one already there,
// when create is false. Root reads and writes every file of the fixture below
// it, so dir must be a directory, not a symbolic link, that this user owns and
// nobody else can write to, in a parent where nobody else can rename it: one
// that only this user can write to, or a sticky one like /var/tmp. Its mode
// is 0711, not 0700: the workers run under the domain users' uids, and reach
// the mounts below it.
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

func (c Config) logf(format string, a ...any) {
	_, _ = fmt.Fprintf(c.Log, "[fixture] "+format+"\n", a...)
}

func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", name, redact(strings.Join(args, " ")), err, redact(strings.TrimSpace(string(out))))
	}
	return string(out), nil
}

// redact hides the passwords run() may carry in its arguments and output.
var secretRE = regexp.MustCompile(`(password=|%)([^, ]+)`)

func redact(s string) string {
	s = secretRE.ReplaceAllString(s, "$1***")
	// tool("user", "create", name, userPass) passes a password bare.
	for _, p := range []string{userPass, adminPass} {
		s = strings.ReplaceAll(s, p, "***")
	}
	return s
}

func dexec(ctx context.Context, container string, args ...string) (string, error) {
	return run(ctx, "docker", append([]string{"exec", container}, args...)...)
}

// Users the fixture creates, by plan name, with their local uids
// (DESIGN.md §4.2).
var users = []struct {
	plan, account string
	uid           int
}{
	{"admin", "Administrator", 20000},
	{"alice", "alice", 20001},
	{"bob", "bob", 20002},
	{"carol", "carol", 20003},
}

// Servers are the two Samba servers and this host, by their addresses on one network, and the
// domain of the accounts alice, bob and carol with the password each has.
type Servers struct {
	Ref, Ref2, Host  netip.Addr
	Domain, Password string
}

// UpServers brings up the domain controller and the two Samba servers alone, for the wire tests:
// it mounts nothing and writes no env.json, and ref.sh sets the servers as RFC 22 has DittoFS.
// Down removes them.
func UpServers(ctx context.Context, c Config) (Servers, error) {
	if _, _, err := c.servers(ctx, "-e", "WIRE=1"); err != nil {
		return Servers{}, err
	}
	return Servers{
		Ref: netip.MustParseAddr(refIP), Ref2: netip.MustParseAddr(ref2IP), Host: netip.MustParseAddr(gatewayIP),
		Domain: domain, Password: userPass,
	}, nil
}

// Up builds everything and writes env.json.
func Up(ctx context.Context, c Config) (*fuzz.Env, error) {
	// A file from an earlier run would let `run` read a reason or mounts
	// this run never made, even when this refusal returns.
	_ = os.Remove(c.envFile())
	if c.Dut != "ref" {
		return nil, errors.New("the SMB fixture runs only a reference against a reference until dt serves SMB")
	}
	accounts, domSID, err := c.servers(ctx)
	if err != nil {
		return nil, err
	}

	return c.mounted(ctx, accounts, domSID)
}

// servers makes the state directory and brings up the domain controller and the two Samba
// servers, whose containers docker runs with args too. It returns every account's SID and the
// domain's.
func (c Config) servers(ctx context.Context, args ...string) (map[string]string, string, error) {
	if err := stateDir(c.State, true); err != nil {
		return nil, "", err
	}
	// A keytab or ready marker left by an earlier domain would be taken for
	// this one's: the DC entrypoint exports a keytab only when none exists.
	_ = os.RemoveAll(c.keytabs())
	if err := os.MkdirAll(c.keytabs(), 0o755); err != nil {
		return nil, "", err
	}
	c.logf("building the AD-DC image")
	if _, err := run(ctx, "docker", "build", "-q", "-t", dcImage, filepath.Join(c.Repo, "test/integration/ad-dc")); err != nil {
		return nil, "", err
	}
	_, _ = run(ctx, "docker", "network", "create", "--subnet", subnet, "--gateway", gatewayIP, network)

	c.logf("starting the domain controller")
	_, _ = run(ctx, "docker", "rm", "-f", dcName)
	if _, err := run(ctx, "docker", "run", "-d", "--privileged", "--name", dcName, "--hostname", "dc",
		"--network", network, "--ip", dcIP, "-v", c.keytabs()+":/keytabs", dcImage); err != nil {
		return nil, "", err
	}
	if err := waitFor(ctx, 5*time.Minute, func() bool {
		_, err := os.Stat(filepath.Join(c.keytabs(), ".ready"))
		return err == nil
	}); err != nil {
		return nil, "", fmt.Errorf("domain controller never became ready: %w", err)
	}
	accounts, domSID, err := c.populate(ctx)
	if err != nil {
		return nil, "", err
	}

	c.logf("building and starting the Samba reference")
	if _, err := run(ctx, "docker", "build", "-q", "-t", refImage, "-f",
		filepath.Join(c.Repo, "test/fsfuzz/fixture/smb/Dockerfile.ref"), filepath.Join(c.Repo, "test/fsfuzz/fixture/smb")); err != nil {
		return nil, "", err
	}
	_, _ = run(ctx, "docker", "rm", "-f", refName)
	if _, err := run(ctx, "docker", slices.Concat([]string{"run", "-d", "--privileged", "--name", refName, "--hostname", "ref",
		"--network", network, "--ip", refIP, "-e", "DC_IP=" + dcIP}, args, []string{refImage})...); err != nil {
		return nil, "", err
	}
	if err := waitFor(ctx, 3*time.Minute, func() bool {
		_, err := dexec(ctx, refName, "test", "-f", "/srv/.ready")
		return err == nil
	}); err != nil {
		logs, _ := run(ctx, "docker", "logs", "--tail", "40", refName)
		return nil, "", fmt.Errorf("the Samba reference never became ready: %w\n%s", err, logs)
	}

	c.logf("starting the second Samba reference")
	_, _ = run(ctx, "docker", "rm", "-f", ref2Name)
	if _, err := run(ctx, "docker", slices.Concat([]string{"run", "-d", "--privileged", "--name", ref2Name, "--hostname", "ref2",
		"--network", network, "--ip", ref2IP, "-e", "DC_IP=" + dcIP, "-e", "NETBIOS_NAME=REF2"}, args, []string{refImage})...); err != nil {
		return nil, "", err
	}
	if err := waitFor(ctx, 3*time.Minute, func() bool {
		_, err := dexec(ctx, ref2Name, "test", "-f", "/srv/.ready")
		return err == nil
	}); err != nil {
		logs, _ := run(ctx, "docker", "logs", "--tail", "40", ref2Name)
		return nil, "", fmt.Errorf("the second Samba reference never became ready: %w\n%s", err, logs)
	}

	return accounts, domSID, nil
}

// mounted mounts both shares and writes env.json.
func (c Config) mounted(ctx context.Context, accounts map[string]string, domSID string) (*fuzz.Env, error) {
	c.logf("mounting both shares")
	if err := c.mount(ctx, nil); err != nil {
		return nil, err
	}

	env := &fuzz.Env{
		Proto: "smb", Dut: c.Dut,
		RefRoot: c.refMount(), DutRoot: c.dutMount(),
		Domain: domain, Realm: realm, Auth: c.Auth, Profile: c.Profile,
		Users:     map[string]fuzz.UserCred{},
		DomainSID: domSID, Accounts: accounts,
	}
	for _, u := range users {
		pass := userPass
		if u.account == "Administrator" {
			pass = adminPass
		}
		env.Users[u.plan] = fuzz.UserCred{Account: u.account, Password: pass, UID: u.uid, GID: u.uid,
			Keytab: filepath.Join(c.keytabs(), u.account+".keytab")}
	}
	b, _ := json.MarshalIndent(env, "", "  ")
	if err := os.WriteFile(c.envFile(), b, 0o600); err != nil {
		return nil, err
	}
	return env, nil
}

// populate creates what the suite adds to the AD-DC fixture (DESIGN.md §3.1)
// and returns every account's SID.
func (c Config) populate(ctx context.Context) (map[string]string, string, error) {
	tool := func(args ...string) (string, error) {
		return dexec(ctx, dcName, append([]string{"samba-tool"}, args...)...)
	}
	if _, err := tool("user", "show", "carol"); err != nil {
		if _, err := tool("user", "create", "carol", userPass); err != nil {
			return nil, "", err
		}
	}
	if _, err := tool("group", "show", "fuzzers"); err != nil {
		if _, err := tool("group", "add", "fuzzers"); err != nil {
			return nil, "", err
		}
	}
	// A rerun over an existing domain finds these already made. Any other
	// failure is real: a member that cannot resolve ref or ref2 joins and
	// mounts only to fail later with an unexplained name error.
	idempotent := func(out string, err error) error {
		if err == nil || strings.Contains(strings.ToLower(out+err.Error()), "already") {
			return nil
		}
		return err
	}
	if out, err := tool("group", "addmembers", "fuzzers", "alice,carol"); idempotent(out, err) != nil {
		return nil, "", err
	}
	for _, r := range []struct{ name, ip string }{{"ref", refIP}, {"ref2", ref2IP}} {
		out, err := tool("dns", "add", "127.0.0.1", "dittofs.ad", r.name, "A", r.ip, "-U", "Administrator%"+adminPass)
		// Only a Kerberos mount names the servers, so only it needs the
		// records; an NTLM mount by address does not fail over them.
		if e := idempotent(out, err); e != nil {
			if c.Auth == "krb5" {
				return nil, "", err
			}
			c.logf("dns %s ignored without Kerberos: %s", r.name, e.Error())
		}
	}
	accounts := map[string]string{}
	var domSID string
	for _, name := range []string{"alice", "bob", "carol", "Administrator", "devs", "engineering", "fuzzers"} {
		kind := "user"
		if name == "devs" || name == "engineering" || name == "fuzzers" {
			kind = "group"
		}
		out, err := tool(kind, "show", name, "--attributes=objectSid")
		if err != nil {
			return nil, "", err
		}
		for _, line := range strings.Split(out, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "objectSid: "); ok {
				accounts[name] = v
				if domSID == "" {
					domSID = v[:strings.LastIndex(v, "-")]
				}
			}
		}
		if accounts[name] == "" {
			return nil, "", fmt.Errorf("no objectSid for %s", name)
		}
	}
	for _, u := range users {
		kt := "/keytabs/" + u.account + ".keytab"
		_, _ = dexec(ctx, dcName, "rm", "-f", kt)
		if _, err := tool("domain", "exportkeytab", kt, "--principal="+u.account+"@"+realm); err != nil {
			return nil, "", err
		}
		_, _ = dexec(ctx, dcName, "chmod", "0600", kt)
	}
	return accounts, domSID, nil
}

func (c Config) mountOpts(port int, opts map[string]string) string {
	o := []string{"vers=3.1.1", "multiuser", "sec=ntlmssp", "username=Administrator", "password=" + adminPass,
		"domain=" + domain, "noperm", "cache=none", "actimeo=0", "nolease", "nohandlecache",
		"rsize=1048576", "wsize=1048576", "serverino", "soft", "echo_interval=10", "nosharesock"}
	if c.Auth == "krb5" {
		o = append([]string{"vers=3.1.1", "multiuser", "sec=krb5", "cruid=0", "domain=" + domain}, o[6:]...)
	}
	if c.Profile == "posix" {
		o = append(o, "cifsacl")
	}
	if port != 445 {
		o = append(o, "port="+strconv.Itoa(port))
	}
	o = fuzz.MountOptionsFor("smb", o, opts)
	return strings.Join(o, ",")
}

// uncs returns both shares' UNC paths: by address under NTLM, by the name
// each server's principal carries under Kerberos.
func (c Config) uncs() (ref, dut string) {
	if c.Auth == "krb5" {
		return "//ref.dittofs.ad/" + shareName, "//ref2.dittofs.ad/" + shareName
	}
	return "//" + refIP + "/" + shareName, "//" + ref2IP + "/" + shareName
}

// umount unmounts dir at once, so no old mount stays under the new one, and
// falls back to a lazy unmount when a handle keeps it busy.
func umount(ctx context.Context, dir string) {
	if _, err := run(ctx, "umount", dir); err == nil {
		return
	}
	_, _ = run(ctx, "umount", "-l", dir)
}

func (c Config) mount(ctx context.Context, opts map[string]string) error {
	if c.Auth == "krb5" {
		if err := c.hostKerberos(); err != nil {
			return err
		}
		if err := c.localUsers(ctx); err != nil {
			return err
		}
		// The mount's own session is Administrator's, from root's cache.
		if err := (Hooks{C: c}).Ticket("Administrator", "/tmp/krb5cc_0"); err != nil {
			return err
		}
	}
	refUNC, dutUNC := c.uncs()
	for _, m := range []struct {
		dir, unc string
		port     int
	}{
		{c.refMount(), refUNC, 445},
		{c.dutMount(), dutUNC, 445},
	} {
		umount(ctx, m.dir)
		if err := os.MkdirAll(m.dir, 0o755); err != nil {
			return err
		}
		var err error
		for i := 0; i < 10; i++ {
			if _, err = run(ctx, "mount", "-t", "cifs", m.unc, m.dir, "-o", c.mountOpts(m.port, opts)); err == nil {
				break
			}
			time.Sleep(2 * time.Second)
		}
		if err != nil {
			side := fuzz.SideRef
			if m.dir == c.dutMount() {
				side = fuzz.SideDut
			}
			return &fuzz.MountError{Side: side, Err: err}
		}
	}
	return nil
}

const (
	hostsBegin = "# fsfuzz begin"
	hostsEnd   = "# fsfuzz end"
	krb5Conf   = "/etc/krb5.conf"
)

// krb5FixtureMarker identifies the file the fixture writes over the host's
// krb5.conf so a lost state directory cannot back it up as the original.
const krb5FixtureMarker = "# fsfuzz fixture krb5.conf"

func krb5FixtureConf() []byte {
	return []byte(fmt.Sprintf(`%s
[libdefaults]
    default_realm = %[2]s
    dns_lookup_realm = false
    dns_lookup_kdc = false
    rdns = false
[realms]
    %[2]s = {
        kdc = %[3]s
    }
[domain_realm]
    .dittofs.ad = %[2]s
    dittofs.ad = %[2]s
`, krb5FixtureMarker, realm, dcIP))
}

// writeFileAtomic writes data to a temporary file beside path and renames it
// into place, so an interrupted write never leaves a truncated file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// backupKrb5Conf records the host's krb5.conf (or its absence) once per
// state directory before the fixture replaces it.
func backupKrb5Conf(path, state string) error {
	orig := filepath.Join(state, "krb5.conf.orig")
	created := filepath.Join(state, "created-krb5.conf")
	if finfo, err := os.Lstat(path); err == nil && finfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symlinked %s: replace it with a regular file or remove it first", path)
	}
	if _, err := os.Stat(orig); err == nil {
		cur, cerr := os.ReadFile(path)
		old, oerr := os.ReadFile(orig)
		if cerr == nil && oerr == nil && !bytes.Equal(cur, old) && !bytes.HasPrefix(cur, []byte(krb5FixtureMarker)) {
			return fmt.Errorf("existing backup %s belongs to a different %s; refusing to overwrite it", orig, path)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := os.Stat(created); err == nil {
		b, rerr := os.ReadFile(path)
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
		if rerr == nil && !bytes.HasPrefix(b, []byte(krb5FixtureMarker)) {
			_ = os.Remove(created)
		} else {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return os.WriteFile(created, nil, 0o644)
	}
	if err != nil {
		return err
	}
	if bytes.HasPrefix(b, []byte(krb5FixtureMarker)) {
		return os.WriteFile(created, nil, 0o644)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(orig+".mode", []byte(strconv.FormatUint(uint64(info.Mode().Perm()), 8)), 0o600); err != nil {
		return err
	}
	return writeFileAtomic(orig, b, 0o600)
}

// restoreKrb5Conf puts the host's krb5.conf back, or removes the fixture's
// file when the host had none. It keeps the backup until the restore succeeds.
func restoreKrb5Conf(path, state string) error {
	orig := filepath.Join(state, "krb5.conf.orig")
	created := filepath.Join(state, "created-krb5.conf")
	if b, err := os.ReadFile(orig); err == nil {
		if cur, cerr := os.ReadFile(path); cerr == nil && !bytes.HasPrefix(cur, []byte(krb5FixtureMarker)) {
			return fmt.Errorf("refusing to restore %s over a file the fixture did not write; backup kept in %s", path, orig)
		} else if cerr != nil && !errors.Is(cerr, os.ErrNotExist) {
			return cerr
		}
		mode := os.FileMode(0o600)
		if m, merr := os.ReadFile(orig + ".mode"); merr == nil {
			if v, perr := strconv.ParseUint(strings.TrimSpace(string(m)), 8, 32); perr == nil {
				mode = os.FileMode(v)
			}
		}
		if err := writeFileAtomic(path, b, mode); err != nil {
			return fmt.Errorf("restore %s from %s: %w", path, orig, err)
		}
		if err := os.Remove(orig); err != nil {
			return err
		}
		return os.Remove(orig + ".mode")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := os.Stat(created); err == nil {
		b, rerr := os.ReadFile(path)
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
		if rerr == nil && !bytes.HasPrefix(b, []byte(krb5FixtureMarker)) {
			return fmt.Errorf("refusing to remove %s: not the fixture krb5.conf", path)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", path, err)
		}
		return os.Remove(created)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// hostKerberos makes the host's own Kerberos client able to reach the
// fixture's realm, which cifs.upcall needs: it reads only /etc/krb5.conf and
// resolves the servers' names, which must match their principals. It backs up
// and replaces /etc/krb5.conf for the fixture, and puts the names in a marked
// block of /etc/hosts; Down restores both.
func (c Config) hostKerberos() error {
	if err := backupKrb5Conf(krb5Conf, c.State); err != nil {
		return err
	}
	c.logf("krb5.conf backup: %s", filepath.Join(c.State, "krb5.conf.orig"))
	if err := writeFileAtomic(krb5Conf, krb5FixtureConf(), 0o644); err != nil {
		return err
	}
	removeHostsBlock()
	f, err := os.OpenFile("/etc/hosts", os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%s\n%s ref.dittofs.ad\n%s ref2.dittofs.ad\n%s dc.dittofs.ad\n%s\n",
		hostsBegin, refIP, ref2IP, dcIP, hostsEnd)
	// The close can be where a failed append shows.
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// localUsers creates a system user per worker uid: cifs.upcall looks the
// calling uid up before it reads its credential cache. Down removes them.
func (c Config) localUsers(ctx context.Context) error {
	for _, u := range users {
		name := "fsfuzz-" + u.plan
		if _, err := run(ctx, "getent", "passwd", name); err == nil {
			continue
		}
		if _, err := run(ctx, "groupadd", "-g", strconv.Itoa(u.uid), name); err != nil {
			return err
		}
		if _, err := run(ctx, "useradd", "-r", "-M", "-u", strconv.Itoa(u.uid), "-g", strconv.Itoa(u.uid),
			"-s", "/usr/sbin/nologin", name); err != nil {
			return err
		}
	}
	return nil
}

func removeLocalUsers(ctx context.Context) {
	for _, u := range users {
		name := "fsfuzz-" + u.plan
		_, _ = run(ctx, "userdel", name)
		_, _ = run(ctx, "groupdel", name)
	}
}

func removeHostsBlock() {
	b, err := os.ReadFile("/etc/hosts")
	if err != nil {
		return
	}
	var out []string
	skip := false
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case line == hostsBegin:
			skip = true
		case line == hostsEnd:
			skip = false
		case !skip:
			out = append(out, line)
		}
	}
	s := strings.Join(out, "\n")
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	_ = os.WriteFile("/etc/hosts", []byte(s), 0o644)
}

// Ticket gets a ticket for account with its keytab, using the domain
// controller's own kinit, and copies the credential cache to path.
func (h Hooks) Ticket(account, path string) error {
	ctx := context.Background()
	cc := "/keytabs/cc-" + account
	conf := fmt.Sprintf("[libdefaults]\n    default_realm = %[1]s\n    dns_lookup_kdc = false\n[realms]\n    %[1]s = {\n        kdc = %[2]s\n    }\n", realm, dcIP)
	if err := os.WriteFile(filepath.Join(h.C.keytabs(), "client-krb5.conf"), []byte(conf), 0o644); err != nil {
		return err
	}
	if _, err := run(ctx, "docker", "exec", "-e", "KRB5_CONFIG=/keytabs/client-krb5.conf", dcName, "kinit", "-k", "-t", "/keytabs/"+account+".keytab", "-c", "FILE:"+cc, account+"@"+realm); err != nil {
		return err
	}
	_, _ = dexec(ctx, dcName, "chmod", "0600", cc)
	b, err := os.ReadFile(filepath.Join(h.C.keytabs(), "cc-"+account))
	if err != nil {
		return err
	}
	// Removed first: in a sticky /tmp, protected_regular refuses even root an
	// O_CREAT open of a file another user owns.
	_ = os.Remove(path)
	return os.WriteFile(path, b, 0o600)
}

// Down removes everything Up made. What it reads from the state directory, it
// reads only from one stateDir accepts; the containers, the network, /etc/hosts
// and the local users go regardless.
func Down(ctx context.Context, c Config) error {
	removeHostsBlock()
	removeLocalUsers(ctx)
	_, _ = run(ctx, "docker", "rm", "-f", refName, ref2Name, dcName)
	_, _ = run(ctx, "docker", "network", "rm", network)
	if err := stateDir(c.State, false); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	restoreErr := restoreKrb5Conf(krb5Conf, c.State)
	_ = os.Remove("/tmp/krb5cc_0")
	for _, u := range users {
		_ = os.Remove(fmt.Sprintf("/tmp/krb5cc_%d", u.uid))
	}
	for _, d := range []string{c.refMount(), c.dutMount()} {
		_, _ = run(ctx, "umount", "-l", d)
	}
	_ = os.Remove(c.envFile())
	return restoreErr
}

// WriteNotRun writes the env.json a run reads when dt cannot serve the cell's
// side, through the same state-directory checks Up uses.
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

// Load reads env.json written by Up.
func Load(c Config) (*fuzz.Env, error) {
	if err := stateDir(c.State, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	b, err := os.ReadFile(c.envFile())
	if err != nil {
		return nil, fmt.Errorf("no fixture (run `fsfuzz fixture up` first): %w", err)
	}
	var env fuzz.Env
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, err
	}
	// A state file written before the protocol split names neither.
	if env.Proto == "" {
		env.Proto = "smb"
	}
	if env.Dut == "" {
		env.Dut = "dfs"
	}
	return &env, nil
}

// Backend is the SMB reference's fixture as the command drives it.
type Backend struct{ C *Config }

// New returns the SMB backend over c, which Load fills from env.json.
func New(c *Config) *Backend { return &Backend{C: c} }

func (b *Backend) Up(ctx context.Context) (*fuzz.Env, error) { return Up(ctx, *b.C) }
func (b *Backend) Down(ctx context.Context) error            { return Down(ctx, *b.C) }
func (b *Backend) Load() (*fuzz.Env, error)                  { return Load(*b.C) }
func (b *Backend) Hooks() fuzz.Hooks                         { return Hooks{C: *b.C} }

// Hooks implements fuzz.Hooks for this fixture.
type Hooks struct{ C Config }

// CleanRef removes a round directory on the reference's own disk.
func (h Hooks) CleanRef(dir string) error {
	if strings.Contains(dir, "/") || strings.HasPrefix(dir, ".") || dir == "" {
		return errors.New("refusing to remove " + dir)
	}
	_, err := dexec(context.Background(), refName, "rm", "-rf", "/srv/fuzz/"+dir)
	return err
}

// CleanDut removes a round directory on the second reference's own disk.
func (h Hooks) CleanDut(dir string) error {
	if strings.Contains(dir, "/") || strings.HasPrefix(dir, ".") || dir == "" {
		return errors.New("refusing to remove " + dir)
	}
	_, err := dexec(context.Background(), ref2Name, "rm", "-rf", "/srv/fuzz/"+dir)
	return err
}

// ResetDut empties the second reference's share and mounts it again. That
// server stands in for the DittoFS share while dt serves no SMB.
func (h Hooks) ResetDut(opts map[string]string) error {
	ctx := context.Background()
	umount(ctx, h.C.dutMount())
	if _, err := dexec(ctx, ref2Name, "sh", "-c", "rm -rf /srv/fuzz/* /srv/fuzz/.[!.]*"); err != nil {
		return err
	}
	if _, err := dexec(ctx, ref2Name, "samba-tool", "ntacl", "set", "O:BAG:DUD:PAI(A;OICI;0x1f01ff;;;WD)", "/srv/fuzz", "--service="+shareName); err != nil {
		return err
	}
	_, dutUNC := h.C.uncs()
	if _, err := run(ctx, "mount", "-t", "cifs", dutUNC, h.C.dutMount(), "-o", h.C.mountOpts(445, opts)); err != nil {
		return &fuzz.MountError{Side: fuzz.SideDut, Err: err}
	}
	return nil
}

// Remount mounts both shares again with opts over the fixed set.
func (h Hooks) Remount(opts map[string]string) error {
	return h.C.mount(context.Background(), opts)
}

// DutAlive reports whether the Dut share's server is reachable. The second
// reference lives in its own container.
func (h Hooks) DutAlive() (bool, string) {
	out, err := run(context.Background(), "docker", "inspect", "-f", "{{.State.Running}}", ref2Name)
	if err != nil || strings.TrimSpace(out) != "true" {
		return false, out
	}
	return true, ""
}

func waitFor(ctx context.Context, d time.Duration, ok func() bool) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return errors.New("timed out")
}
