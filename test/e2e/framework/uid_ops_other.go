//go:build e2e && unix && !linux

package framework

import (
	"errors"
	"os"
	"testing"
)

// uid_ops_other.go provides compile-only stubs for the uid-scoped operations.
// Dropping privileges via SysProcAttr.Credential and the coreutils semantics
// these helpers rely on are Linux-specific, and the e2e permission suites that
// use them are gated to Linux. These stubs exist so `go build -tags e2e`
// succeeds on a developer's macOS machine; no e2e test builds on Windows.

var errUIDOpsUnsupported = errors.New("uid-scoped filesystem ops are only supported on linux")

// ExecAsUID is unsupported off Linux.
func ExecAsUID(t *testing.T, uid, gid uint32, name string, args ...string) ([]byte, error) {
	t.Helper()
	return nil, errUIDOpsUnsupported
}

// WriteFileAsUID is unsupported off Linux.
func WriteFileAsUID(t *testing.T, uid, gid uint32, path string, data []byte, groups ...uint32) error {
	t.Helper()
	return errUIDOpsUnsupported
}

// ReadFileAsUID is unsupported off Linux.
func ReadFileAsUID(t *testing.T, uid, gid uint32, path string) ([]byte, error) {
	t.Helper()
	return nil, errUIDOpsUnsupported
}

// RemoveAsUID is unsupported off Linux.
func RemoveAsUID(t *testing.T, uid, gid uint32, path string, groups ...uint32) error {
	t.Helper()
	return errUIDOpsUnsupported
}

// ChmodAsUID is unsupported off Linux.
func ChmodAsUID(t *testing.T, uid, gid uint32, mode os.FileMode, path string) error {
	t.Helper()
	return errUIDOpsUnsupported
}

// ListDirAsUID is unsupported off Linux.
func ListDirAsUID(t *testing.T, uid, gid uint32, path string, groups ...uint32) ([]string, error) {
	t.Helper()
	return nil, errUIDOpsUnsupported
}
