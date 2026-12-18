//go:build unix

package run

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// TestMain runs the tests, unless ownGroupEnv names a test script: then this
// binary is that script's child, for TestTestsRunUnderTheirLimits.
func TestMain(m *testing.M) {
	if script := os.Getenv(ownGroupEnv); script != "" {
		os.Exit(ownGroup(script))
	}
	os.Exit(m.Run())
}

// ownGroup moves to a process group of its own, as a daemon a test starts
// does, and stays until killed. It writes its group and its script's to
// script.groups and its pid to script.pid, then creates script.ready, so
// both are whole once that exists. Without a group of its own it exits 1
// having written none of them, which fails the test.
func ownGroup(script string) int {
	if err := syscall.Setpgid(0, 0); err != nil {
		fmt.Fprintln(os.Stderr, "setpgid:", err)
		return 1
	}
	parent, err := syscall.Getpgid(os.Getppid())
	if err != nil {
		fmt.Fprintln(os.Stderr, "the script's process group:", err)
		return 1
	}
	for _, f := range []struct{ name, data string }{
		{".groups", fmt.Sprintf("%d %d\n", syscall.Getpgrp(), parent)},
		{".pid", strconv.Itoa(os.Getpid())},
		{".ready", ""},
	} {
		if err := os.WriteFile(script+f.name, []byte(f.data), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	time.Sleep(30 * time.Second)
	return 0
}
