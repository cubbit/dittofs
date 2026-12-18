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

// TestMain runs the tests, unless ownGroupEnv names a test script and the
// binary has no arguments, as t/e.sh starts it: then this binary is that
// script's child, for TestTestsRunUnderTheirLimits. go test always passes
// flags, so a stray ownGroupEnv can't turn a test run into a child.
func TestMain(m *testing.M) {
	if script := os.Getenv(ownGroupEnv); script != "" && len(os.Args) == 1 {
		os.Exit(ownGroup(script))
	}
	os.Exit(m.Run())
}

// ownGroupStay is how long ownGroup stays unless killed. It must outlast
// the test's limit and outlived's watch after it: a child that left by
// itself would pass a kill that missed its group.
const ownGroupStay = 3 * outlivedWatch

// ownGroup moves to a process group of its own, as a daemon a test starts
// does, and stays ownGroupStay. It writes its group and its script's to
// script.groups and its pid to script.pid, then creates script.ready, so
// both are whole once that exists. Without a group of its own it writes the
// error to script.groups instead and creates script.ready at once, so the
// test fails naming it.
func ownGroup(script string) int {
	if err := syscall.Setpgid(0, 0); err != nil {
		return noGroup(script, fmt.Errorf("setpgid: %w", err))
	}
	parent, err := syscall.Getpgid(os.Getppid())
	if err != nil {
		return noGroup(script, fmt.Errorf("the script's process group: %w", err))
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
	time.Sleep(ownGroupStay)
	return 0
}

// noGroup records err where the test reads the groups, then says it is
// ready, and exits 1.
func noGroup(script string, err error) int {
	fmt.Fprintln(os.Stderr, err)
	_ = os.WriteFile(script+".groups", []byte("error: "+err.Error()+"\n"), 0o644)
	_ = os.WriteFile(script+".ready", nil, 0o644)
	return 1
}
