//go:build linux || darwin

package nodetest

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// storeLockBackstop is how long awaitStoreUnlocked waits for the store
// directory's lock to be released before it fails the test. A release the
// kernel defers waits on a reference held for microseconds, or for as long as
// the thread holding it is descheduled; only a Badger left open holds it
// longer.
const storeLockBackstop = 30 * time.Second

// awaitStoreUnlocked returns once nothing holds Badger's lock on the store
// directory, so the open that follows takes it. A directory not made yet holds
// no lock.
//
// Badger locks its directory with flock(2) on a descriptor of the directory,
// and a flock lock is released only when the last reference to its open file
// is dropped, not when Badger closes its descriptor. A thread or process that
// holds a reference for a moment then holds the lock too, past Badger's close:
// a readlink of /proc/<pid>/fd/<n> takes one, a fork until its exec takes one
// on every descriptor. So the previous node's Stop returning is not enough for
// the next open: Badger's non-blocking flock can find the lock still held and
// refuse the open as "Another process is using this Badger database".
//
// The wait is the kernel's own: a blocking flock on another descriptor of the
// directory, which returns when the lock is released. That lock is then
// dropped with LOCK_UN, which releases it at once whatever else references
// the descriptor, for Badger to take.
//
// decision: a lock still held after storeLockBackstop fails the test and names
// its holders from /proc/locks: a Badger left open, which this wait must not
// hide, holds it to the end of the test. The waiting goroutine is then left
// blocked until the lock is released, at the latest when the test's cleanup
// closes that Badger.
func (h *Harness) awaitStoreUnlocked(t testing.TB) {
	t.Helper()
	fd, err := unix.Open(h.dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return
	}
	if err != nil {
		t.Fatalf("nodetest: open the store directory to await its lock: %v", err)
	}
	err = flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		got := make(chan error, 1)
		go func() { got <- flock(fd, unix.LOCK_EX) }()
		select {
		case err = <-got:
		case <-time.After(storeLockBackstop):
			// The goroutine still blocked on fd owns it: once the lock is
			// released and taken, it drops the lock and closes fd.
			go func() {
				if err := <-got; err == nil {
					_ = flock(fd, unix.LOCK_UN)
				}
				_ = unix.Close(fd)
			}()
			t.Fatalf("nodetest: the store directory %s is still locked %v after the previous KV closed; its holders in /proc/locks: %s",
				h.dir, storeLockBackstop, lockHolders(h.dir))
		}
	}
	if err != nil {
		_ = unix.Close(fd)
		t.Fatalf("nodetest: await the store directory's lock: %v", err)
	}
	if err := flock(fd, unix.LOCK_UN); err != nil {
		_ = unix.Close(fd)
		t.Fatalf("nodetest: release the store directory's lock: %v", err)
	}
	if err := unix.Close(fd); err != nil {
		t.Fatalf("nodetest: close the store directory: %v", err)
	}
}

// flock is flock(2) on fd, made again when a signal interrupts a blocking
// wait.
func flock(fd, how int) error {
	for {
		err := unix.Flock(fd, how)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// lockHolders returns the lines of /proc/locks that lock the inode of dir, each
// naming the holder's PID, or why they could not be read.
func lockHolders(dir string) string {
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return fmt.Sprintf("unknown (stat: %v)", err)
	}
	f, err := os.Open("/proc/locks")
	if err != nil {
		return fmt.Sprintf("unknown (%v)", err)
	}
	defer func() { _ = f.Close() }()
	// Each line names the locked file as MAJOR:MINOR:INODE, the inode in
	// decimal.
	suffix := ":" + strconv.FormatUint(uint64(st.Ino), 10)
	var held []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		for _, field := range strings.Fields(sc.Text()) {
			if strings.HasSuffix(field, suffix) && strings.Count(field, ":") == 2 {
				held = append(held, strings.TrimSpace(sc.Text()))
				break
			}
		}
	}
	if len(held) == 0 {
		return "none listed"
	}
	return strings.Join(held, "; ")
}
