//go:build linux

package fixture

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMountOptions(t *testing.T) {
	for _, vers := range []string{"3", "4.0", "4.1"} {
		o := MountOptions(vers, "", nil)
		for _, want := range []string{"vers=" + vers, "sec=sys", "noac", "lookupcache=none", "sync", "nosymfollow", "local_lock=none", "port=2049"} {
			if !strings.Contains(o, want) {
				t.Errorf("%s: missing %s in %s", vers, want, o)
			}
		}
	}
	if !strings.Contains(MountOptions("3", "", nil), "mountproto=tcp") {
		t.Error("v3 should name the mount protocol")
	}
	if !strings.Contains(MountOptions("4.1", "12049", nil), "port=12049") {
		t.Error("the DittoFS port should override the default")
	}
}

func TestNFSDVersions(t *testing.T) {
	list := "+3 +4 -4.0 +4.1\n"
	flags, missing := nfsdVersions(list, []string{"3", "4.1"})
	if len(missing) != 0 || strings.Join(flags, " ") != "-V 3 -V 4.1" {
		t.Errorf("flags %v, missing %v, want -V 3 -V 4.1", flags, missing)
	}
	flags, missing = nfsdVersions(list, []string{"4.2"})
	if len(flags) != 0 || len(missing) != 1 || missing[0] != "4.2" {
		t.Errorf("flags %v, missing %v, want 4.2 missing", flags, missing)
	}
}

func TestExportOptions(t *testing.T) {
	o := exportOpts("8701") + " " + exportSpec("/srv/ref")
	for _, want := range []string{"rw", "sync", "no_root_squash", "sec=sys", "fsid=8701", "127.0.0.1:/srv/ref"} {
		if !strings.Contains(o, want) {
			t.Errorf("missing %s in %s", want, o)
		}
	}
}

func TestCleanDirRefusesEscapes(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "r1")
	if err := os.Mkdir(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cleanDir("r1", root); err != nil {
		t.Errorf("inside: %v", err)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Errorf("r1 still exists: %v", err)
	}
	for _, d := range []string{"", "../x", "a/b", ".", ".."} {
		if err := cleanDir(d, root); err == nil || !strings.HasPrefix(err.Error(), "refusing to remove") {
			t.Errorf("cleanDir(%q) = %v, want a refusal", d, err)
		}
	}
}

func TestStateDirIsPrivate(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "state")
	if err := stateDir(dir, true); err != nil {
		t.Fatal(err)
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

func TestParseNFSDStat(t *testing.T) {
	// Field 9 is flags, field 22 starttime; the fields after comm start at 3.
	stat := func(comm, flags, start string) string {
		return "123 (" + comm + ") S 2 0 0 0 -1 " + flags + " 0 0 0 0 0 0 0 0 20 0 1 0 " + start + " 0"
	}
	if got, ok := parseNFSDStat(stat("nfsd", "2097216", "999")); !ok || got != "999" {
		t.Errorf("kernel thread: %q %v", got, ok)
	}
	if _, ok := parseNFSDStat(stat("nfsd", "4194560", "999")); ok {
		t.Error("a user process named nfsd counted as a thread")
	}
	if _, ok := parseNFSDStat(stat("nfsd) x", "2097216", "42")); ok {
		t.Error("comm nfsd) x parsed as an nfsd thread: split was not at the last ')'")
	}
	for _, bad := range []string{"", "123 nfsd S 2", "123 (nfsd) S 2 0 0 0 -1 x 0 0 0 0 0 0 0 0 20 0 1 0 9 0"} {
		if _, ok := parseNFSDStat(bad); ok {
			t.Errorf("parsed malformed stat line %q", bad)
		}
	}
}

func TestMarkerOwned(t *testing.T) {
	c := Config{State: t.TempDir()}
	id := bootID()
	if id == "" {
		t.Skip("no boot id")
	}
	if err := os.WriteFile(c.marker(), []byte(id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !c.markerOwned() {
		t.Error("this boot's marker not owned")
	}
	if err := os.WriteFile(c.marker(), []byte("another-boot\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c.markerOwned() {
		t.Error("another boot's marker owned")
	}
}

// A drawn option replaces the fixed one on the NFS mount string.
func TestMountOptionsDrawOverFixedSet(t *testing.T) {
	o := MountOptions("3", "", map[string]string{"ac": "yes", "rsize": "4096"})
	for _, want := range []string{",ac,", ",rsize=4096,"} {
		if !strings.Contains(","+o+",", want) {
			t.Errorf("missing %s in %s", want, o)
		}
	}
	for _, gone := range []string{",noac,", ",rsize=1048576,"} {
		if strings.Contains(","+o+",", gone) {
			t.Errorf("%s survived in %s", gone, o)
		}
	}
}
