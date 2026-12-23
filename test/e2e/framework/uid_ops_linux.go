//go:build e2e && linux

package framework

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// uid_ops_linux.go provides filesystem operations executed as a specific
// (non-root) uid/gid against a mounted share. The e2e harness itself runs as
// root (it needs root to mount NFS), but real-world clients act as ordinary
// users. To exercise the actual NFS permission path we drop privileges in a
// child process via SysProcAttr.Credential and perform the I/O there, so the
// kernel NFS client sends AUTH_UNIX credentials for that uid/gid.
//
// Operations are intentionally implemented with coreutils (tee/cat/mkdir/rm/
// chmod/stat/ls) so they mirror exactly what a user typing the same commands
// would experience — the colleague bug that motivated this was a plain `cp`.

// uidCredential builds a SysProcAttr that runs a child process as uid:gid
// with groups as its supplementary groups, none when groups is empty, so the
// child never carries the harness's own groups, which AUTH_SYS would send.
func uidCredential(uid, gid uint32, groups []uint32) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: groups},
	}
}

// execAsUID runs name+args as uid:gid with no supplementary group.
func execAsUID(uid, gid uint32, stdin []byte, stdoutW io.Writer, name string, args ...string) error {
	return execAs(uid, gid, nil, stdin, stdoutW, name, args...)
}

// execAs runs name+args as uid:gid with the supplementary groups groups.
// stdin (may be nil) is fed on the child's stdin; the child's stdout is
// written to stdoutW (may be nil to discard). On failure the returned error
// carries the captured stderr.
func execAs(uid, gid uint32, groups []uint32, stdin []byte, stdoutW io.Writer, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = uidCredential(uid, gid, groups)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if stdoutW != nil {
		cmd.Stdout = stdoutW
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run %q %v as uid=%d gid=%d groups=%v: %w: %s",
			name, args, uid, gid, groups, err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// ExecAsUID runs name+args as uid:gid and returns the child's stdout. Useful
// for tests that need the raw output or want to assert on the error directly
// (e.g. permission-denied checks).
func ExecAsUID(t *testing.T, uid, gid uint32, name string, args ...string) ([]byte, error) {
	t.Helper()
	var out bytes.Buffer
	err := execAsUID(uid, gid, nil, &out, name, args...)
	return out.Bytes(), err
}

// WriteFileAsUID writes data to path as uid:gid with the supplementary groups
// groups (truncating any existing file).
func WriteFileAsUID(t *testing.T, uid, gid uint32, path string, data []byte, groups ...uint32) error {
	t.Helper()
	// tee opens the file with O_CREAT|O_TRUNC; discard its stdout copy.
	return execAs(uid, gid, groups, data, io.Discard, "tee", path)
}

// ReadFileAsUID reads and returns the contents of path as uid:gid.
func ReadFileAsUID(t *testing.T, uid, gid uint32, path string) ([]byte, error) {
	t.Helper()
	var out bytes.Buffer
	err := execAsUID(uid, gid, nil, &out, "cat", path)
	return out.Bytes(), err
}

// RemoveAsUID removes a single file as uid:gid with the supplementary groups
// groups (errors if it does not exist).
func RemoveAsUID(t *testing.T, uid, gid uint32, path string, groups ...uint32) error {
	t.Helper()
	return execAs(uid, gid, groups, nil, nil, "rm", path)
}

// ChmodAsUID changes the permission bits of path as uid:gid.
func ChmodAsUID(t *testing.T, uid, gid uint32, mode os.FileMode, path string) error {
	t.Helper()
	return execAsUID(uid, gid, nil, nil, "chmod", strconv.FormatUint(uint64(mode.Perm()), 8), path)
}

// ListDirAsUID returns the entry names in path as seen by uid:gid with the
// supplementary groups groups (excluding "." and "..").
func ListDirAsUID(t *testing.T, uid, gid uint32, path string, groups ...uint32) ([]string, error) {
	t.Helper()
	var out bytes.Buffer
	if err := execAs(uid, gid, groups, nil, &out, "ls", "-1A", path); err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(out.String(), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			names = append(names, line)
		}
	}
	return names, nil
}
