//go:build linux

package fixture

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Both mounts get the options DESIGN.md §3.4 requires; the profile and the
// authentication change only their own options.
func TestMountOptions(t *testing.T) {
	c := Config{Auth: "ntlm", Profile: "sd"}
	o := c.mountOpts(445, nil)
	for _, want := range []string{"vers=3.1.1", "multiuser", "sec=ntlmssp", "noperm", "cache=none", "actimeo=0",
		"nolease", "nohandlecache", "rsize=1048576", "wsize=1048576", "serverino", "soft"} {
		if !strings.Contains(","+o+",", ","+want+",") {
			t.Errorf("missing %s in %s", want, o)
		}
	}
	if strings.Contains(o, "cifsacl") || strings.Contains(o, "nobrl") || strings.Contains(o, "port=") {
		t.Errorf("unexpected option in %s", o)
	}
	c = Config{Auth: "krb5", Profile: "posix"}
	o = c.mountOpts(12445, nil)
	for _, want := range []string{"sec=krb5", "cifsacl", "port=12445"} {
		if !strings.Contains(o, want) {
			t.Errorf("missing %s in %s", want, o)
		}
	}
}

// A drawn dialect replaces the fixed vers token on either authentication
// path, so the mount carries exactly one dialect and it is the one drawn.
func TestMountOptionsDrawVers(t *testing.T) {
	for _, auth := range []string{"ntlm", "krb5"} {
		for _, vers := range []string{"2.1", "3.0", "3.02", "3.1.1"} {
			c := Config{Auth: auth, Profile: "sd"}
			o := c.mountOpts(445, map[string]string{"vers": vers})
			if !strings.Contains(","+o+",", ",vers="+vers+",") {
				t.Errorf("%s: missing vers=%s in %s", auth, vers, o)
			}
			if n := strings.Count(o, "vers="); n != 1 {
				t.Errorf("%s: %d vers tokens in %s, want 1", auth, n, o)
			}
		}
	}
}

// The client-side symlink and special-file encodings are drawn as bare
// mount tokens, and the fixed set carries neither.
func TestMountOptionsDrawSymlinkAndSFU(t *testing.T) {
	c := Config{Auth: "ntlm", Profile: "sd"}
	o := c.mountOpts(445, map[string]string{"mfsymlinks": "yes", "sfu": "yes"})
	for _, want := range []string{"mfsymlinks", "sfu"} {
		if !strings.Contains(","+o+",", ","+want+",") {
			t.Errorf("missing %s in %s", want, o)
		}
	}
	fixed := c.mountOpts(445, nil)
	for _, gone := range []string{"mfsymlinks", "sfu"} {
		if strings.Contains(","+fixed+",", ","+gone+",") {
			t.Errorf("%s in the fixed set %s", gone, fixed)
		}
	}
}

func TestKrb5ConfBackupRestore(t *testing.T) {
	state := t.TempDir()
	conf := filepath.Join(t.TempDir(), "krb5.conf")
	orig := []byte("[libdefaults]\n    default_realm = HOST.EXAMPLE\n")
	if err := os.WriteFile(conf, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backupKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(conf, krb5FixtureConf(), 0o644); err != nil {
		t.Fatal(err)
	}
	// A second Up must not overwrite the host's original backup.
	if err := backupKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if err := restoreKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(orig) {
		t.Fatalf("restored krb5.conf = %q, want %q", got, orig)
	}
	info, err := os.Stat(conf)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("restored mode = %04o, want 0600", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(state, "krb5.conf.orig")); !os.IsNotExist(err) {
		t.Fatalf("backup remains after restore: %v", err)
	}
}

func TestKrb5ConfAbsentAndRestoreFailure(t *testing.T) {
	state := t.TempDir()
	conf := filepath.Join(t.TempDir(), "krb5.conf")
	if err := backupKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(conf, krb5FixtureConf(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := restoreKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(conf); !os.IsNotExist(err) {
		t.Fatalf("fixture krb5.conf remains when host had none: %v", err)
	}

	state2 := t.TempDir()
	dir2 := t.TempDir()
	conf2 := filepath.Join(dir2, "krb5.conf")
	if err := os.WriteFile(conf2, []byte("host-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backupKrb5Conf(conf2, state2); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir2); err != nil {
		t.Fatal(err)
	}
	if err := restoreKrb5Conf(conf2, state2); err == nil {
		t.Fatal("restore into a missing directory succeeded")
	}
	if _, err := os.Stat(filepath.Join(state2, "krb5.conf.orig")); err != nil {
		t.Fatalf("backup was removed after failed restore: %v", err)
	}
}

// A state directory that lost its backup finds the fixture's own file in
// place: backing it up as the host's would put the fixture's realm back on
// down, so it is recorded as a file the fixture created.
func TestKrb5ConfBackupSkipsTheFixtureFile(t *testing.T) {
	state := t.TempDir()
	conf := filepath.Join(t.TempDir(), "krb5.conf")
	if err := writeFileAtomic(conf, krb5FixtureConf(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := backupKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(state, "krb5.conf.orig")); !os.IsNotExist(err) {
		t.Fatalf("the fixture's own krb5.conf was backed up as the host's: %v", err)
	}
	if err := restoreKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(conf); !os.IsNotExist(err) {
		t.Fatalf("the fixture's krb5.conf remains after restore: %v", err)
	}
}

// A host that had no krb5.conf when an earlier run was left up, and has its
// own now, gets that file backed up and put back on down, not removed.
func TestKrb5ConfBackupAfterTheHostAddsItsOwn(t *testing.T) {
	state := t.TempDir()
	conf := filepath.Join(t.TempDir(), "krb5.conf")
	if err := backupKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	host := []byte("host-config\n")
	if err := os.WriteFile(conf, host, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backupKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(conf, krb5FixtureConf(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := restoreKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(conf); err != nil || string(got) != string(host) {
		t.Fatalf("restored krb5.conf = %q, %v; want the host's %q", got, err, host)
	}
}

// A backup an earlier run left that no longer matches the host's file is not
// trusted: the host changed its krb5.conf since.
func TestKrb5ConfBackupRefusesAStaleBackup(t *testing.T) {
	state := t.TempDir()
	conf := filepath.Join(t.TempDir(), "krb5.conf")
	if err := os.WriteFile(conf, []byte("host-original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backupKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conf, []byte("host-changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backupKrb5Conf(conf, state); err == nil {
		t.Fatal("backup trusted a backup of a different krb5.conf")
	}
}

func TestKrb5ConfRestoreRefusesOverForeignFile(t *testing.T) {
	state := t.TempDir()
	conf := filepath.Join(t.TempDir(), "krb5.conf")
	if err := os.WriteFile(conf, []byte("host-original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backupKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conf, []byte("host-changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restoreKrb5Conf(conf, state); err == nil {
		t.Fatal("restore overwrote a file the fixture did not write")
	}
	if _, err := os.Stat(filepath.Join(state, "krb5.conf.orig")); err != nil {
		t.Fatalf("backup was removed after refusal: %v", err)
	}
}

func TestKrb5ConfBackupRefusesSymlink(t *testing.T) {
	state := t.TempDir()
	dir := t.TempDir()
	target := filepath.Join(dir, "target.conf")
	if err := os.WriteFile(target, []byte("host-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "krb5.conf")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := backupKrb5Conf(link, state); err == nil {
		t.Fatal("backup accepted a symlinked krb5.conf")
	}
}

func TestKrb5ConfRestoreKeepsForeignFile(t *testing.T) {
	state := t.TempDir()
	conf := filepath.Join(t.TempDir(), "krb5.conf")
	if err := backupKrb5Conf(conf, state); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(conf, []byte("host-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restoreKrb5Conf(conf, state); err == nil {
		t.Fatal("restore removed a non-fixture krb5.conf")
	}
	if _, err := os.Stat(conf); err != nil {
		t.Fatalf("foreign krb5.conf was removed: %v", err)
	}
}

// The reference serves the lowest dialect RFC 22 has the node serve, so the
// three older dialects the generator draws are not refused by the fixture.
func TestRefMinProtocolIsSMB2_10(t *testing.T) {
	b, err := os.ReadFile("ref.sh")
	if err != nil {
		t.Fatal(err)
	}
	// The last active setting wins, so a later override cannot hide behind an
	// earlier line that happens to match.
	const key = "server min protocol ="
	got := ""
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), key); ok {
			got = strings.TrimSpace(v)
		}
	}
	if got != "SMB2_10" {
		t.Errorf("ref.sh server min protocol = %q, want SMB2_10", got)
	}
}

func TestRedactPasswords(t *testing.T) {
	for _, s := range []string{
		"mount -o password=" + adminPass,
		"samba-tool user create carol " + userPass,
		"net ads join -U Administrator%" + adminPass,
		"password=not-one-of-the-constants",
		"-U Administrator%not-one-of-the-constants",
	} {
		got := redact(s)
		if strings.Contains(got, adminPass) || strings.Contains(got, userPass) || strings.Contains(got, "not-one-of-the-constants") {
			t.Errorf("redact(%q) = %q, still carries a password", s, got)
		}
	}
}

// CleanRef refuses, by itself, a name that is not one round directory: any
// other error, such as docker finding no reference container, is not the
// refusal under test.
func TestCleanRefRefusesEscapes(t *testing.T) {
	h := Hooks{}
	for _, d := range []string{"", "../x", "a/b", ".", ".."} {
		if err := h.CleanRef(d); err == nil || !strings.HasPrefix(err.Error(), "refusing to remove") {
			t.Errorf("CleanRef(%q) = %v, want a refusal", d, err)
		}
		if err := h.CleanDut(d); err == nil || !strings.HasPrefix(err.Error(), "refusing to remove") {
			t.Errorf("CleanDut(%q) = %v, want a refusal", d, err)
		}
	}
}

// A not-run env.json written before a run reaches it carries the reason and
// the protocol and DUT it belongs to.
func TestWriteNotRunRoundTrips(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(parent, "state")
	if err := WriteNotRun(state, "smb", "dfs", "the node serves no SMB"); err != nil {
		t.Fatal(err)
	}
	env, err := Load(Config{State: state})
	if err != nil {
		t.Fatal(err)
	}
	if env.Proto != "smb" || env.Dut != "dfs" || env.NotRun != "the node serves no SMB" {
		t.Fatalf("loaded %+v", env)
	}
}

// The state directory is made private, and one already there is used only
// when it is a real directory nobody else can write to, in a parent where
// nobody else can replace it.
func TestStateDirIsPrivate(t *testing.T) {
	parent := t.TempDir()
	// t.TempDir makes its per-test directory 0777 before umask, which is
	// world-writable under an umask of 0; the check under test must see a
	// parent only this user can write to.
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "state")
	if err := stateDir(dir, true); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(dir); err != nil || fi.Mode().Perm()&0o022 != 0 {
		t.Fatalf("made %v, %v", fi.Mode(), err)
	}
	if err := stateDir(dir, false); err != nil {
		t.Fatalf("its own directory: %v", err)
	}

	link := filepath.Join(parent, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := stateDir(link, true); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("a symbolic link: %v, want it refused as not a directory", err)
	}

	open := filepath.Join(parent, "open")
	if err := os.Mkdir(open, 0o700); err != nil || os.Chmod(open, 0o777) != nil {
		t.Fatal(err)
	}
	if err := stateDir(open, true); err == nil {
		t.Error("used a directory others can write to")
	}

	// Inside a directory others can write to and that is not sticky, anyone
	// could replace the state directory.
	if err := stateDir(filepath.Join(open, "state"), true); err == nil {
		t.Error("used a directory in a parent others can write to")
	}
	if err := os.Chmod(open, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if err := stateDir(filepath.Join(open, "sticky"), true); err != nil {
		t.Errorf("in a sticky parent: %v", err)
	}
}

func TestStateDirRefusesForeignParent(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to chown the parent")
	}
	parent := t.TempDir()
	if err := os.Chown(parent, 65534, 65534); err != nil {
		t.Skipf("chown: %v", err)
	}
	defer func() { _ = os.Chown(parent, 0, 0) }()
	err := stateDir(filepath.Join(parent, "state"), true)
	if err == nil || !strings.Contains(err.Error(), "parent") {
		t.Errorf("foreign parent: %v, want it refused for its parent", err)
	}
}

// A drawn option replaces the fixed one on both shares' common string.
func TestMountOptionsDrawOverFixedSet(t *testing.T) {
	c := Config{Auth: "ntlm", Profile: "sd"}
	o := c.mountOpts(445, map[string]string{"cache": "strict", "nolease": "no", "rsize": "4096"})
	for _, want := range []string{"cache=strict", "rsize=4096"} {
		if !strings.Contains(","+o+",", ","+want+",") {
			t.Errorf("missing %s in %s", want, o)
		}
	}
	for _, gone := range []string{"cache=none", "rsize=1048576", "nolease"} {
		if strings.Contains(","+o+",", ","+gone+",") {
			t.Errorf("%s survived in %s", gone, o)
		}
	}
}
