//go:build linux

package fixture

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/test/fsfuzz/fuzz"
)

func TestMountOptions(t *testing.T) {
	for _, vers := range []string{"3", "4.0", "4.1", "4.2"} {
		o := MountOptions(vers, "", nil)
		for _, want := range []string{"vers=" + vers, "sec=sys", "noac", "lookupcache=none", "sync", "nosuid", "nodev", "nosymfollow", "local_lock=none", "port=2049"} {
			if !strings.Contains(o, want) {
				t.Errorf("%s: missing %s in %s", vers, want, o)
			}
		}
	}
	for round := uint64(1); round <= 2000; round++ {
		p, err := fuzz.Generate("nfs", fuzz.LatestGen, round)
		if err != nil {
			t.Fatal(err)
		}
		for _, vers := range []string{"3", "4.0", "4.1"} {
			for _, port := range []string{"", "12049"} {
				o := MountOptions(vers, port, p.MountOptions)
				for _, want := range []string{"nodev", "nosymfollow", "nosuid"} {
					if !strings.Contains(","+o+",", ","+want+",") {
						t.Fatalf("round %d vers %s port %q: missing %s in %s", round, vers, port, want, o)
					}
				}
				for _, bad := range []string{"dev", "symfollow", "suid"} {
					if strings.Contains(","+o+",", ","+bad+",") {
						t.Fatalf("round %d vers %s port %q: %s present in %s", round, vers, port, bad, o)
					}
				}
			}
		}
	}
	if !strings.Contains(MountOptions("3", "", nil), "mountproto=tcp") {
		t.Error("v3 should name the mount protocol")
	}
	for _, vers := range []string{"4.0", "4.1", "4.2"} {
		if strings.Contains(MountOptions(vers, "", nil), "mountproto=tcp") {
			t.Errorf("%s: mountproto=tcp is v3-only, present in %s", vers, MountOptions(vers, "", nil))
		}
	}
	if o := MountOptions("4.1", "12049", nil); !strings.Contains(o, "port=12049") || strings.Contains(o, "mountport=") {
		t.Errorf("the DittoFS port should override the default, and v4 names no mount port: %s", o)
	}
	if o := MountOptions("3", "12049", nil); !strings.Contains(o, "mountport=12049") {
		t.Errorf("NFSv3 DittoFS mount should name the mount port: %s", o)
	}
	if o := MountOptions("3", "", nil); strings.Contains(o, "mountport=") {
		t.Errorf("the reference mount finds mountd through rpcbind: %s", o)
	}
}

func TestValidVers(t *testing.T) {
	for _, vers := range []string{"3", "4.0", "4.1", "4.2"} {
		if err := validVers(vers); err != nil {
			t.Errorf("validVers(%q) = %v, want nil", vers, err)
		}
	}
	for _, vers := range []string{"", "2", "4", "4.3", "5"} {
		if err := validVers(vers); err == nil {
			t.Errorf("validVers(%q) = nil, want an error", vers)
		}
	}
}

func TestRPCVersion(t *testing.T) {
	for vers, want := range map[string]string{"3": "3", "4.0": "4", "4.1": "4", "4.2": "4"} {
		if got := rpcVersion(vers); got != want {
			t.Errorf("rpcVersion(%q) = %q, want %q", vers, got, want)
		}
	}
}

// A round's drawn vers decides the mount string's version and its v3-only
// mountport/mountproto tokens, even when the fixture's base is v3.
func TestMountOptionsUsesDrawnVers(t *testing.T) {
	o := MountOptions("3", "12049", map[string]string{"vers": "4.1"})
	if strings.Count(","+o+",", ",vers=4.1,") != 1 {
		t.Errorf("drawn vers=4.1: want exactly one vers token in %s", o)
	}
	for _, bad := range []string{",vers=3,", ",mountport=", ",mountproto="} {
		if strings.Contains(","+o+",", bad) {
			t.Errorf("drawn vers=4.1: %s present in %s", bad, o)
		}
	}
	o = MountOptions("3", "", map[string]string{"vers": "4.0"})
	if !strings.Contains(","+o+",", ",vers=4.0,") || strings.Contains(","+o+",", ",mountproto=") {
		t.Errorf("drawn vers=4.0: %s", o)
	}
	o = MountOptions("3", "12049", nil)
	if !strings.Contains(","+o+",", ",vers=3,") || !strings.Contains(","+o+",", ",mountport=12049,") || !strings.Contains(","+o+",", ",mountproto=tcp,") {
		t.Errorf("base v3 without a draw: %s", o)
	}
	o = MountOptions("4.1", "12049", map[string]string{"vers": "3"})
	if !strings.Contains(","+o+",", ",vers=3,") || !strings.Contains(","+o+",", ",mountport=12049,") || !strings.Contains(","+o+",", ",mountproto=tcp,") {
		t.Errorf("drawn vers=3 over a 4.1 base: %s", o)
	}
}

func TestNFSDEnabled(t *testing.T) {
	for _, tc := range []struct {
		list string
		vers string
		want bool
	}{
		{"+3 +4 +4.1 +4.2\n", "3", true},
		{"+3 +4 +4.1 +4.2\n", "4.0", true},
		{"+3 +4 +4.1 +4.2\n", "4.1", true},
		{"-3 +4 +4.1 +4.2\n", "3", false},
		{"+3 +4 -4.0 +4.1\n", "4.0", false},
		{"-3 -4 -4.1 +4.2\n", "4.1", false},
	} {
		if got := nfsdEnabled(tc.list, tc.vers); got != tc.want {
			t.Errorf("nfsdEnabled(%q, %q) = %v, want %v", tc.list, tc.vers, got, tc.want)
		}
	}
}

func TestGraceEnded(t *testing.T) {
	for content, want := range map[string]bool{
		"Y\n": true,
		"Y":   true,
		"N\n": false,
		"N":   false,
		"":    false,
		"y\n": false,
	} {
		if got := graceEnded(content); got != want {
			t.Errorf("graceEnded(%q) = %v, want %v", content, got, want)
		}
	}
}

func TestWaitGraceFile(t *testing.T) {
	dir := t.TempDir()
	ended := filepath.Join(dir, "ended")
	if err := os.WriteFile(ended, []byte("Y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := waitGraceFile(t.Context(), ended, time.Millisecond, 3); err != nil {
		t.Errorf("waitGraceFile(Y) = %v, want nil", err)
	}
	if err := waitGraceFile(t.Context(), filepath.Join(dir, "missing"), time.Millisecond, 3); err == nil {
		t.Error("waitGraceFile(missing) = nil, want a read error")
	}
	pending := filepath.Join(dir, "pending")
	if err := os.WriteFile(pending, []byte("N\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := waitGraceFile(t.Context(), pending, time.Millisecond, 2); err == nil || !strings.Contains(err.Error(), "did not end") {
		t.Errorf("waitGraceFile(N) = %v, want a timeout error", err)
	}
}

func TestNFSDVersions(t *testing.T) {
	for _, list := range []string{"+3 +4 +4.1 +4.2\n", "-3 +4 +4.1 +4.2\n"} {
		flags, missing := nfsdVersions(list, nfsdWant())
		if len(missing) != 0 || strings.Join(flags, " ") != "-V 3 -V 4.0 -V 4.1 -V 4.2" {
			t.Errorf("%q: flags %v, missing %v, want -V 3 -V 4.0 -V 4.1 -V 4.2", list, flags, missing)
		}
	}
	list := "+3 +4 +4.1\n"
	flags, missing := nfsdVersions(list, []string{"4.2"})
	if len(flags) != 0 || len(missing) != 1 || missing[0] != "4.2" {
		t.Errorf("flags %v, missing %v, want 4.2 missing", flags, missing)
	}
}

func TestExportOptions(t *testing.T) {
	cases := []struct {
		squash string
		want   []string
		not    []string
	}{
		{"none", []string{"rw", "sync", "no_root_squash", "sec=sys", "fsid=8701", "127.0.0.1:/srv/ref"}, []string{"all_squash"}},
		{"root", []string{"root_squash", "anonuid=65534", "anongid=65534", "fsid=8701"}, []string{"no_root_squash", "all_squash"}},
		{"all", []string{"all_squash", "anonuid=65534", "anongid=65534", "fsid=8701"}, []string{"no_root_squash", "root_squash"}},
	}
	for _, c := range cases {
		o := exportOpts("8701", c.squash) + " " + exportSpec("/srv/ref")
		for _, want := range c.want {
			if !strings.Contains(o, want) {
				t.Errorf("%s: missing %s in %s", c.squash, want, o)
			}
		}
		for _, not := range c.not {
			if strings.Contains(o, not) {
				t.Errorf("%s: unexpected %s in %s", c.squash, not, o)
			}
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

func TestListening(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if !listening(addr) {
		t.Fatal("listening = false while listener is open")
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if listening(addr) {
		t.Fatal("listening = true after listener closed")
	}
}

func TestStopUntilQuiet(t *testing.T) {
	openListener := func(t *testing.T) (string, net.Listener) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		return ln.Addr().String(), ln
	}

	t.Run("becomes quiet on a later try", func(t *testing.T) {
		addr, ln := openListener(t)
		calls := 0
		quiet, err := stopUntilQuiet(context.Background(), 3, 0, func(context.Context) error {
			calls++
			if calls == 2 {
				return ln.Close()
			}
			return nil
		}, func() bool { return listening(addr) })
		if err != nil {
			t.Fatal(err)
		}
		if !quiet {
			t.Fatal("quiet = false, want true once the listener closed")
		}
		if listening(addr) {
			t.Error("listener still answers after quiet was reported")
		}
	})

	t.Run("stays busy after all tries", func(t *testing.T) {
		addr, _ := openListener(t)
		quiet, err := stopUntilQuiet(context.Background(), 3, 0, func(context.Context) error {
			return nil
		}, func() bool { return listening(addr) })
		if err != nil {
			t.Fatal(err)
		}
		if quiet {
			t.Fatal("quiet = true while listener is still open")
		}
		if !listening(addr) {
			t.Error("listener stopped when stop did nothing")
		}
	})

	t.Run("cancelled context returns promptly", func(t *testing.T) {
		addr, _ := openListener(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		done := make(chan error, 1)
		go func() {
			_, err := stopUntilQuiet(ctx, 3, time.Hour, func(context.Context) error {
				return nil
			}, func() bool { return listening(addr) })
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("stopUntilQuiet did not return after context cancellation")
		}
	})
}

func TestUpDecision(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		markerOwned, ownsNFSD bool
		claimHeld             bool
		claimThreads          []string
		liveThreads           []string
		threads               int
		want                  upAction
	}{
		{"no threads", false, false, false, nil, nil, 0, upProceed},
		{"marker owned and alive", true, true, false, nil, nil, 8, upReclaimMarker},
		{"marker owned but not alive", true, false, false, nil, nil, 8, upRefuse},
		{"claim with live thread", false, false, true, []string{"1:10"}, []string{"1:10"}, 8, upReclaimClaim},
		{"claim held, no recorded thread alive", false, false, true, []string{"1:10"}, []string{"9:90"}, 8, upRefuse},
		{"claim held, no recorded threads", false, false, true, nil, []string{"1:10"}, 8, upRefuse},
		{"claim held, no live threads", false, false, true, []string{"1:10"}, nil, 8, upRefuse},
		{"no marker or claim", false, false, false, nil, nil, 8, upRefuse},
		{"owns without marker", false, true, false, nil, nil, 8, upRefuse},
	} {
		got := upDecision(tc.markerOwned, tc.ownsNFSD, tc.claimHeld, tc.claimThreads, tc.liveThreads, tc.threads)
		if got != tc.want {
			t.Errorf("%s: upDecision(...) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestClaimOwns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded []string
		live     []string
		want     bool
	}{
		{"recorded thread alive", []string{"1:10", "2:20"}, []string{"2:20"}, true},
		{"no recorded thread alive", []string{"1:10"}, []string{"9:90"}, false},
		{"empty recorded set", nil, []string{"1:10"}, false},
		{"empty live set", []string{"1:10"}, nil, false},
	} {
		if got := claimOwns(tc.recorded, tc.live); got != tc.want {
			t.Errorf("%s: claimOwns(%v, %v) = %v, want %v", tc.name, tc.recorded, tc.live, got, tc.want)
		}
	}
}

func TestClaimRoundTrip(t *testing.T) {
	if bootID() == "" {
		t.Skip("no boot id")
	}
	parent := t.TempDir()
	c := Config{State: filepath.Join(parent, "state-one")}
	if err := c.writeClaim(); err != nil {
		t.Fatal(err)
	}
	got, ok := c.readClaim()
	if !ok || got.state != c.State || got.refExport != c.refExport() || got.dutExport != c.dutExport() {
		t.Fatalf("readClaim = %+v, %v; want state %q with both exports", got, ok, c.State)
	}
	other := Config{State: filepath.Join(parent, "state-two")}
	if got, ok := other.readClaim(); !ok || got.state != c.State {
		t.Fatalf("claim from another state = %+v, %v; want state %q", got, ok, c.State)
	}
	slash := Config{State: c.State + string(filepath.Separator)}
	if got, ok := slash.readClaim(); !ok || got.state != c.State {
		t.Fatalf("claim with trailing slash = %+v, %v; want state %q", got, ok, c.State)
	}
	if err := c.recordClaimNFSD([]string{"10:100", "11:101"}); err != nil {
		t.Fatal(err)
	}
	mid, ok := c.readClaim()
	if !ok || strings.Join(mid.threads, ",") != "10:100,11:101" || mid.mountdPID != 0 {
		t.Fatalf("intermediate claim = %+v, %v; want threads with no mountd", mid, ok)
	}
	if err := os.MkdirAll(c.State, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.State, "mountd.pid"), []byte("12345 67890"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.recordClaimMountd(); err != nil {
		t.Fatal(err)
	}
	got, ok = c.readClaim()
	if !ok || got.mountdPID != 12345 || got.mountdStart != "67890" {
		t.Fatalf("claim mountd = %d/%q, %v; want 12345/67890", got.mountdPID, got.mountdStart, ok)
	}
	if strings.Join(got.threads, ",") != "10:100,11:101" {
		t.Fatalf("claim threads = %v, want 10:100,11:101", got.threads)
	}
	c.removeClaim()
	if _, ok := c.readClaim(); ok {
		t.Error("claim still present after removeClaim")
	}
}

func TestDownForeignBootClearsMarkerWithoutNFSD(t *testing.T) {
	id := bootID()
	if id == "" {
		t.Skip("no boot id")
	}
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	c := Config{State: dir}
	if err := os.WriteFile(c.marker(), []byte("not-"+id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.envFile(), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Down(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.marker()); !os.IsNotExist(err) {
		t.Errorf("foreign marker still present: %v", err)
	}
	if _, err := os.Stat(c.envFile()); !os.IsNotExist(err) {
		t.Errorf("foreign env still present: %v", err)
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

// A drawn rdirplus=no renders nordirplus on an NFSv3 mount.
func TestMountOptionsRdirplusNo(t *testing.T) {
	o := MountOptions("3", "", map[string]string{"rdirplus": "no"})
	if !strings.Contains(","+o+",", ",nordirplus,") {
		t.Errorf("missing nordirplus in %s", o)
	}
}

// Only a missing base version refuses an NFS fixture start; a missing v4
// minor leaves its flags out and lets v4 epochs be not run.
func TestNFSDStartFlags(t *testing.T) {
	list := "+3 +4\n"
	flags, missing, err := nfsdStartFlags(list, nfsdWant(), "3")
	if err != nil {
		t.Fatalf("v3 base with no 4.1: %v", err)
	}
	if strings.Join(flags, " ") != "-V 3 -V 4.0" || strings.Join(missing, " ") != "4.1 4.2" {
		t.Errorf("flags %v, missing %v; want -V 3 -V 4.0 and missing 4.1 4.2", flags, missing)
	}
	if _, _, err := nfsdStartFlags(list, nfsdWant(), "4.1"); err == nil {
		t.Error("missing base 4.1 did not refuse the start")
	}
}

func TestNFSDWaitMajors(t *testing.T) {
	for _, tc := range []struct {
		after string
		want  string
	}{
		{"+3 +4 +4.1 +4.2\n", "3 4"},
		{"-3 +4 +4.1\n", "4"},
		{"+3 -4 -4.1\n", "3"},
		{"+3 +4.0\n", "3 4"},
	} {
		if got := strings.Join(nfsdWaitMajors(tc.after, nfsdWant()), " "); got != tc.want {
			t.Errorf("nfsdWaitMajors(%q) = %q, want %q", tc.after, got, tc.want)
		}
	}
	flags, missing := nfsdVersions("+3 +4\n", nfsdWant())
	if strings.Join(flags, " ") != "-V 3 -V 4.0" || strings.Join(missing, " ") != "4.1 4.2" {
		t.Errorf("bare +4 listed 4.1 or 4.2: flags %v, missing %v", flags, missing)
	}
}
