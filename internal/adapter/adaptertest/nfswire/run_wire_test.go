//go:build wirediff

package nfswire

import (
	"net/netip"
	"os"
	"testing"
)

// TestRunScript runs the script the environment names against the target the
// environment names, the recipe of record (RFC 20 section 8.1): NFSWIRE_SCRIPT
// the script, NFSWIRE_TARGET the host:port its NFS and, when set,
// NFSWIRE_MOUNT_TARGET the host:port its MOUNT, else the NFS one.
func TestRunScript(t *testing.T) {
	name := os.Getenv("NFSWIRE_SCRIPT")
	if name == "" {
		t.Fatal("NFSWIRE_SCRIPT is unset: the script to run must be named")
	}
	target := os.Getenv("NFSWIRE_TARGET")
	if target == "" {
		t.Fatal("NFSWIRE_TARGET is unset: the host:port to run against must be named")
	}
	addr, err := netip.ParseAddrPort(target)
	if err != nil {
		t.Fatalf("NFSWIRE_TARGET %q: %v", target, err)
	}
	mount := addr
	if m := os.Getenv("NFSWIRE_MOUNT_TARGET"); m != "" {
		if mount, err = netip.ParseAddrPort(m); err != nil {
			t.Fatalf("NFSWIRE_MOUNT_TARGET %q: %v", m, err)
		}
	}

	if _, err := run(t.Context(), addr, mount, name); err != nil {
		t.Fatalf("the script failed: %v", err)
	}
}
