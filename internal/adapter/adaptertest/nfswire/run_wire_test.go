//go:build wirediff

package nfswire

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"testing"
	"time"
)

// TestRunScript runs the script the environment names against the target the
// environment names, the recipe of record (RFC 20 section 8.1): NFSWIRE_SCRIPT
// the script, NFSWIRE_TARGET the host:port its NFS and, when set,
// NFSWIRE_MOUNT_TARGET the host:port its MOUNT, else the NFS one, and
// NFSWIRE_LEASE the server's lease, a Go duration, for a script that waits
// one out.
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

	if _, err := runWaiting(t.Context(), addr, mount, name, sleepLease); err != nil {
		t.Fatalf("the script failed: %v", err)
	}
}

// TestDeclaredLabels holds both skeletons of one diff to the labels the
// script declares, as nfs-wire.sh diff runs it: NFSWIRE_SCRIPT the script,
// NFSWIRE_REFERENCE_SKEL and NFSWIRE_CANDIDATE_SKEL the two skeletons
// pcap-diff.sh just built. A label either lacks means tshark renamed a
// field or stopped labelling a status, which would leave both sides alike
// and the diff blind, so the run fails, naming the skeleton and the labels.
func TestDeclaredLabels(t *testing.T) {
	name := os.Getenv("NFSWIRE_SCRIPT")
	if name == "" {
		t.Fatal("NFSWIRE_SCRIPT is unset: the script whose labels to check must be named")
	}
	s, ok := scripts[name]
	if !ok {
		t.Fatalf("NFSWIRE_SCRIPT %q names no registered script", name)
	}
	for _, v := range []string{"NFSWIRE_REFERENCE_SKEL", "NFSWIRE_CANDIDATE_SKEL"} {
		path := os.Getenv(v)
		if path == "" {
			t.Fatalf("%s is unset: the skeleton to check must be named", v)
		}
		skel, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		if missing := missingLabels(skel, s.labels); len(missing) > 0 {
			t.Errorf("%s %s lacks %s's labels %q", v, path, name, missing)
		}
	}
}

// leaseRounds is how many leases a wait on a remote server sleeps: one for
// the lease to run out, and one for knfsd's laundromat, which runs at most
// a lease apart, to find it out and keep the client as a courtesy one.
const leaseRounds = 2

// sleepLease is the lease wait against a remote server, NFSWIRE_LEASE
// slept leaseRounds times.
//
// ponytail: a real sleep, so a run that waits a lease takes leaseRounds
// leases, and the wait is the assertion that the lease ran out, since no
// clock reaches a remote server. Replace it if the reference ever offers a
// way to end a client's lease on cue.
func sleepLease(ctx context.Context) error {
	v := os.Getenv("NFSWIRE_LEASE")
	if v == "" {
		return errors.New("NFSWIRE_LEASE is unset: the server's lease the script waits out must be named")
	}
	lease, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("NFSWIRE_LEASE %q: %w", v, err)
	}
	select {
	case <-time.After(leaseRounds * lease):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
