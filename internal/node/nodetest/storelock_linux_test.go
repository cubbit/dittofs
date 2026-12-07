package nodetest

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// waiterPoll is how long the test pauses between two reads of /proc/locks
// while it waits for Restart to block on the store directory's lock.
const waiterPoll = time.Millisecond

// A reference to Badger's open directory that outlives its KV's close, as a
// readlink of /proc/<pid>/fd/<n> or a fork before its exec holds one, keeps
// Badger's flock lock on the directory after the close returns. Restart waits
// for that lock's release instead of failing the reopen as "Another process
// is using this Badger database": the reference here, a duplicate of every
// descriptor of the directory, is dropped only once Restart is seen in
// /proc/locks blocked on the lock, and the installation reopens whole.
func TestRestartWaitsForTheStoreLockToBeReleased(t *testing.T) {
	h := New(t)
	jBefore := recordedJournal(t, h)
	dups := dupDescriptorsOf(t, h.dir)
	if len(dups) == 0 {
		t.Fatalf("descriptors of the store directory %s: got none, want Badger's locked one", h.dir)
	}
	ctx := t.Context()
	released := make(chan struct{})
	go func() {
		defer close(released)
		defer func() {
			for _, fd := range dups {
				_ = unix.Close(fd)
			}
		}()
		for !lockWaitedOn(h.dir) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(waiterPoll):
			}
		}
	}()
	t.Cleanup(func() { <-released })

	// Without the wait, the reopen fails here, in the harness, on the lock
	// the duplicates hold.
	h.Restart(t)

	if got := recordedJournal(t, h); got != jBefore {
		t.Fatalf("the journal recorded after the restart: got %x, want %x, the one recorded before", got, jBefore)
	}
}

// recordedJournal is the journal h's store records for its device.
func recordedJournal(t *testing.T, h *Harness) [16]byte {
	t.Helper()
	id, err := h.Store().Lifecycle().JournalID(t.Context(), nodeID, entity.JournalDir(h.cfg.Bootstrap.Journals[0].Path))
	if err != nil {
		t.Fatalf("JournalID of the node's device: %v", err)
	}
	return id
}

// dupDescriptorsOf duplicates every descriptor of the process open on dir,
// Badger's locked one among them, and returns the duplicates. A descriptor is
// matched by device and inode, so a symlink in dir's path matches too.
func dupDescriptorsOf(t *testing.T, dir string) []int {
	t.Helper()
	var want unix.Stat_t
	if err := unix.Stat(dir, &want); err != nil {
		t.Fatalf("stat the store directory: %v", err)
	}
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("list the process's descriptors: %v", err)
	}
	var dups []int
	for _, e := range ents {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || st.Dev != want.Dev || st.Ino != want.Ino {
			continue // closed since the listing, or another file
		}
		dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			continue // closed since the listing
		}
		dups = append(dups, dup)
	}
	return dups
}

// lockWaitedOn reports whether /proc/locks lists a request of this process
// blocked on a lock of dir's inode: its line carries "->" before the lock's
// kind, then the requester's PID. Only this process's requests count, so
// another process's waiter on a file of the same inode number elsewhere does
// not.
func lockWaitedOn(dir string) bool {
	pid := strconv.Itoa(os.Getpid())
	for _, line := range strings.Split(lockHolders(dir), "; ") {
		fields := strings.Fields(line)
		for i, f := range fields {
			// "N: -> FLOCK ADVISORY WRITE PID MAJ:MIN:INODE START END"
			if f == "->" && i+4 < len(fields) && fields[i+4] == pid {
				return true
			}
		}
	}
	return false
}
