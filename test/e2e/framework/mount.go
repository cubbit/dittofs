//go:build e2e

package framework

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// makeTraversableMountPoint creates a mount-point directory that unprivileged
// UIDs can traverse. Several e2e tests mount a share and then run filesystem
// operations as non-root users (e.g. uid 2000 via SysProcAttr.Credential) to
// exercise real permission enforcement. Go's os.MkdirTemp("")/t.TempDir() place
// directories under $TMPDIR with mode 0700, and `nix develop` points $TMPDIR at
// its own 0700 private dir — so an unprivileged child cannot even reach the
// mount and every op fails with EACCES *before* an NFS RPC is sent. Anchoring
// under /tmp (mode 1777) with a 0755 leaf keeps the whole path traversable; once
// mounted, the leaf's bits are masked by the exported root's permissions.
func makeTraversableMountPoint(prefix string) (string, error) {
	p, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(p, 0o755); err != nil {
		_ = os.RemoveAll(p)
		return "", err
	}
	return p, nil
}

// Mount represents a mounted filesystem (NFS or SMB).
type Mount struct {
	T        *testing.T
	Path     string
	Protocol string // "nfs" or "smb"
	Port     int
	Version  string // NFS version: "3", "4.0", "4.1", or "" (unset for SMB)
	mounted  bool
}

// Unmount unmounts the filesystem.
func (m *Mount) Unmount() {
	m.T.Helper()

	if !m.mounted || m.Path == "" {
		return
	}

	switch runtime.GOOS {
	case "darwin":
		// On macOS, use diskutil for cleaner unmount.
		if out, err := exec.Command("diskutil", "unmount", m.Path).CombinedOutput(); err != nil {
			m.T.Logf("Failed to unmount %s share: %v\nOutput: %s", m.Protocol, err, string(out))
			_ = exec.Command("diskutil", "unmount", "force", m.Path).Run()
		}
	case "linux":
		robustUnmountLinux(m.Path, m.T.Logf)
	default:
		m.T.Logf("Unsupported platform for unmount: %s", runtime.GOOS)
		return
	}

	// Wait for the mount to be fully removed from the kernel.
	// On macOS, diskutil returns before the kernel fully releases the mount.
	// We poll until the mount disappears or timeout after 5 seconds.
	waitForUnmount(m.Path, 5*time.Second)

	m.mounted = false
}

// robustUnmountLinux unmounts a Linux path without ever blocking the caller.
//
// When the NFS server behind a hard mount is gone — e.g. a server-restart test
// whose v4.1 client never recovers — a umount blocks forever in uninterruptible
// (D) state. This is true even of `umount -f -l`: the lazy flag (MNT_DETACH)
// removes the mount from the namespace immediately, but the umount *process*
// can still wedge in the kernel trying to reach the dead server. A D-state
// process can't be killed, so the only safe move is to never *wait* on a
// umount: time-box it and, on expiry, abandon the process (it is reaped in the
// background once the kernel finally finalizes it). The lazy detach having
// taken effect, the mount is already gone from the namespace, so callers and
// subsequent runs make progress regardless.
func robustUnmountLinux(path string, logf func(format string, args ...any)) {
	// A normal umount first (flushes cleanly when the server is alive).
	if umountTimeboxed(15*time.Second, path) {
		return
	}
	if logf != nil {
		logf("Unmount of %s timed out (dead server?); forcing lazy detach", path)
	}
	// Forced lazy detach. MNT_DETACH unhooks the mount immediately even if the
	// process then blocks; time-box this one too so a wedged umount never wedges
	// us.
	umountTimeboxed(10*time.Second, path, "-f", "-l")
}

// umountTimeboxed runs `umount <flags> <path>`, giving it at most timeout to
// start and finish. It returns true if the umount completed in time. On timeout
// it returns false and leaves the (D-state) process running; a background
// goroutine reaps it when the kernel eventually releases it, so it neither
// zombies nor blocks the caller. flags precede the path (e.g. "-f", "-l").
func umountTimeboxed(timeout time.Duration, path string, flags ...string) bool {
	cmd := exec.Command("umount", append(append([]string{}, flags...), path)...)
	done := make(chan bool, 1)
	go func() {
		if err := cmd.Start(); err != nil {
			done <- false
			return
		}
		_ = cmd.Wait() // single Wait; reaps the child whenever it finally exits
		done <- true
	}()
	select {
	case ok := <-done:
		return ok
	case <-time.After(timeout):
		return false
	}
}

// waitForUnmount polls until the path is no longer mounted or timeout expires.
func waitForUnmount(path string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !IsMounted(path) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Cleanup unmounts and removes the mount directory.
func (m *Mount) Cleanup() {
	m.T.Helper()
	m.Unmount()
	if m.Path != "" {
		_ = os.RemoveAll(m.Path)
	}
}

// FilePath returns the absolute path for a relative path within the mount.
func (m *Mount) FilePath(relativePath string) string {
	return filepath.Join(m.Path, relativePath)
}

// IsMounted reports whether the mount command lists path among the mounts.
func IsMounted(path string) bool {
	// Use mount command to check if path is mounted
	cmd := exec.Command("mount")
	output, err := cmd.Output()
	if err != nil {
		return false
	}

	// Check if the path appears in mount output
	return strings.Contains(string(output), path)
}

// MountAt mounts source as fstype with options at a new mount point, in one
// attempt of at most two minutes, and returns the mount, or the client's
// error with its output without failing t: a refused mount is an answer some
// tests assert on. mount runs as the harness's uid with gid as its primary
// and only group, so a client that sends the mounting process's credential,
// as NFS over AUTH_SYS does, sends that gid and none of the harness's own
// groups. The caller unmounts it. The error leaves options out, which may
// hold a password.
func MountAt(t *testing.T, fstype, source, options string, gid uint32) (*Mount, error) {
	t.Helper()
	mountPath, err := makeTraversableMountPoint("dittofs-e2e-" + fstype + "-")
	if err != nil {
		return nil, fmt.Errorf("creating the mount point: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "mount", "-t", fstype, "-o", options, source, mountPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(os.Getuid()), Gid: gid, Groups: []uint32{gid}}}
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(mountPath)
		return nil, fmt.Errorf("mount -t %s %s: %w: %s", fstype, source, err, strings.TrimSpace(string(out)))
	}
	return &Mount{T: t, Path: mountPath, Protocol: fstype, mounted: true}, nil
}
