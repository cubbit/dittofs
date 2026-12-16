//go:build e2e && unix

package framework

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// umountTimeboxed's timeout covers starting umount, not only waiting for it.
func TestUmountTimeboxedBoundsStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-mounted")
	// Must never be t.Parallel: holding ForkLock blocks every exec in the package until cleanup.
	syscall.ForkLock.Lock()
	t.Cleanup(syscall.ForkLock.Unlock)

	result := make(chan bool, 1)
	go func() { result <- umountTimeboxed(100*time.Millisecond, path) }()

	select {
	case ok := <-result:
		if ok {
			t.Error("umountTimeboxed returned true on timeout")
		}
	case <-time.After(5 * time.Second): // bounded wait is the assertion
		t.Fatal("umountTimeboxed blocked past its timeout while Start waited on ForkLock")
	}
}
