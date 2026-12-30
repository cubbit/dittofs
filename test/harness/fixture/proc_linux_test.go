package fixture

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/test/harness/needs"
	"github.com/cubbit/dittofs/test/harness/registry"
)

// On 445, which the user dt runs as may not bind, dfs serves SMB as that user
// with the one capability that binds it, its home the fixture's, and Kill,
// Halt, Restart and Stop act on it through the sudo above it. Catches a server
// left running as root, or with more than that capability.
func TestServerServesSMBOn445(t *testing.T) {
	if geteuid() == 0 {
		t.Skip("dt runs as root here, which binds 445 itself")
	}
	for _, n := range []string{"root", "port:445"} {
		if err := needs.Check("", n); err != nil {
			t.Skipf("%s: %v", n, err)
		}
	}
	if _, err := exec.LookPath("setpriv"); err != nil {
		t.Skip("no setpriv here")
	}
	bin := buildDfs(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s := startFixture(t, ctx, bin, registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true, Port: 445}})
	serves := func(when string) {
		t.Helper()
		if port := s.Placeholders()["smb-port"]; port != "445" {
			t.Errorf("%s: {smb-port} is %q, want 445", when, port)
		}
		negotiated(t, s, when)
		proc := fmt.Sprintf("/proc/%d/", s.pid)
		status, err := os.ReadFile(proc + "status")
		if err != nil {
			t.Fatalf("%s: %v, want dfs running", when, err)
		}
		got := map[string]string{}
		for line := range strings.Lines(string(status)) {
			name, v, _ := strings.Cut(line, ":")
			got[name] = strings.TrimSpace(v)
		}
		uid := fmt.Sprintf("%d\t%[1]d\t%[1]d\t%[1]d", os.Getuid()) // real, effective, saved, file system
		const bind = "0000000000000400"                            // CAP_NET_BIND_SERVICE, bit 10, alone
		if got["Name"] != "dfs" || got["Uid"] != uid || got["CapPrm"] != bind || got["CapEff"] != bind {
			t.Errorf("%s: pid %d is %s, uids %q, permitted %s, effective %s; want dfs, %q, and %s for both", when, s.pid, got["Name"], got["Uid"], got["CapPrm"], got["CapEff"], uid, bind)
		}
		// Through sudo: a process that holds a capability its user lacks shows
		// that user no environment.
		environ, err := exec.Command("sudo", "-n", "cat", proc+"environ").Output()
		if err != nil || !strings.Contains("\x00"+string(environ), "\x00HOME="+s.home+"\x00") {
			t.Errorf("%s: dfs's HOME is not the fixture's, %s (%v)", when, s.home, err)
		}
	}
	serves("after the start")
	for _, stop := range []struct {
		name string
		do   func() error
	}{{"Kill", s.Kill}, {"Halt", s.Halt}} {
		if err := stop.do(); err != nil {
			t.Fatalf("%s: %v", stop.name, err)
		}
		if err := s.Restart(ctx); err != nil {
			t.Fatalf("Restart after %s: %v", stop.name, err)
		}
		serves("after " + stop.name + " and Restart")
	}
	if err := s.Stop(); err != nil {
		t.Errorf("Stop: %v, want dfs stopped on SIGTERM with exit 0", err)
	}
}
