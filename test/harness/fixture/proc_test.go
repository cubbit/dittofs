package fixture

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/registry"
)

// dfs starts through sudo only for a port the user dt runs as may not bind,
// and then with the storage key's passphrase named on the command line, for
// sudo to keep, and never shown there, where any user can read it.
func TestStartCommand(t *testing.T) {
	realEuid := geteuid
	t.Cleanup(func() { geteuid = realEuid })
	dfs := []string{filepath.Join("bin", "dfs"), "start", "--config", "config.yaml"}
	for _, tc := range []struct {
		port, euid int
		sudo       bool
	}{
		{0, 1000, false}, // a free port
		{1024, 1000, false},
		{1023, 1000, true},
		{445, 1000, true},
		{445, 0, false},
	} {
		geteuid = func() int { return tc.euid }
		s := &Server{f: registry.Fixture{SMB: registry.SMB{Enabled: true, Port: tc.port}}, bin: "bin", home: "home", config: "config.yaml", passphrase: "the-passphrase"}
		argv := s.startCommand()
		if sudo := argv[0] == "sudo"; sudo != tc.sudo || !slices.Equal(argv[len(argv)-len(dfs):], dfs) {
			t.Errorf("port %d as uid %d: %q, want %q, through sudo: %v", tc.port, tc.euid, argv, dfs, tc.sudo)
		}
		line := strings.Join(argv, " ")
		if strings.Contains(line, s.passphrase) || tc.sudo && !strings.Contains(line, "DITTOFS_ENCRYPTION_PASSPHRASE") {
			t.Errorf("port %d as uid %d: %q, want the passphrase's variable named where sudo starts dfs, and its value nowhere", tc.port, tc.euid, argv)
		}
	}
}
