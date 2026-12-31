//go:build e2e && unix

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	mrand "math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/test/e2e/framework"
	"github.com/cubbit/dittofs/test/e2e/helpers"
)

// lease is RFC 21 §5.1's fixed NFSv4 lease. A restart opens a grace of at
// most one lease, so a row that watches a client through a restart watches
// it until one lease has passed.
const lease = 90 * time.Second

// restartWait bounds a restart: the stop, the start and the API answering.
const restartWait = 5 * time.Minute

// probePause is the pause between two of a second client's lock attempts.
const probePause = time.Second

// What a capture is read for: ONC RPC's message types, its accepted reply's
// SUCCESS and the NFS and MOUNT program numbers (RFC 5531), NFSv4's
// operation numbers (RFC 7530 section 16, RFC 8881 section 18, RFC 7862
// section 11.2) and statuses (RFC 8881 section 15.1).
const (
	rpcCall        = 0
	rpcReply       = 1
	rpcSuccess     = 0
	nfsProgram     = 100003
	mountProgram   = 100005
	opLock         = 12
	opSetClientID  = 35
	opExchangeID   = 42
	opCopy         = 60
	nfs4OK         = 0
	nfs4ErrXDev    = 18
	nfs4ErrBadSess = 10052
)

// stopAfter is the share of the tarball's members, one in stopAfter, out
// when the node stops, so the stop lands mid-extraction.
const stopAfter = 4

// extractions is how many extractions of the tarball run at once, so the
// client has requests in flight when the drain begins and sends more while
// it lasts, which the drain must leave unanswered for the client to send
// again.
const extractions = 4

// A source tarball extracted onto an NFSv3 hard mount finishes, and its tree
// matches a local extraction byte for byte, though the node stops
// mid-extraction, draining what the client sent, and starts again over what
// it kept: the client resends what the drain did not answer, and nothing the
// drain answered is lost or answered with a final error.
//
// decision: the extraction onto an SMB mount beside it is not here, since
// the node's SMB adapter does not serve all that a mount needs yet. Add it to
// this test once it does.
func TestNFSRestartDrain(t *testing.T) {
	src, members := sourceTarball(t)
	want := t.TempDir()
	if out, err := exec.Command("tar", "-xf", src, "-C", want).CombinedOutput(); err != nil {
		t.Fatalf("extracting the tarball locally: %v\n%s", err, out)
	}
	m := mount(t, writableShare(t, "drain"), "3")
	// Each tar names each member as it extracts it; the node stops once one
	// has named a quarter of them.
	out, ended := make(chan struct{}), make(chan error, extractions)
	var stop sync.Once
	trees := make([]string, extractions)
	for i := range trees {
		trees[i] = filepath.Join(m.Path, strconv.Itoa(i))
		if err := os.Mkdir(trees[i], 0o755); err != nil {
			t.Fatalf("making an extraction's directory through the NFSv3 mount: %v", err)
		}
		tar := exec.Command("tar", "-xvf", src, "-C", trees[i])
		var stderr bytes.Buffer
		tar.Stderr = &stderr
		listed, err := tar.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := tar.Start(); err != nil {
			t.Fatalf("starting tar: %v", err)
		}
		go func() {
			lines, n := bufio.NewScanner(listed), 0
			for lines.Scan() {
				if n++; n == members/stopAfter {
					stop.Do(func() { close(out) })
				}
			}
			if err := tar.Wait(); err != nil {
				ended <- fmt.Errorf("tar into %s: %w\n%s", trees[i], err, stderr.String())
				return
			}
			ended <- nil
		}()
	}
	select {
	case <-out:
	case err := <-ended:
		t.Fatalf("an extraction ended before a quarter of the %d members were out (%v), so no stop came mid-extraction", members, err)
	}
	restart(t)
	deadline := time.After(restartWait)
	for range extractions {
		select {
		case err := <-ended:
			if err != nil {
				t.Errorf("an extraction onto the NFSv3 mount across the restart: %v", err)
			}
		case <-deadline:
			t.Fatalf("the extractions onto the NFSv3 mount had not finished %s after the restart", restartWait)
		}
	}
	for _, got := range trees {
		if diff, err := exec.Command("diff", "-r", "--no-dereference", want, got).CombinedOutput(); err != nil {
			t.Errorf("the tree extracted into %s across the restart differs from the local extraction (%v):\n%.4000s", got, err, diff)
		}
	}
}

// sourceTarball is a tarball of the repository's pkg tree, under t's
// temporary directory, and the number of its members.
func sourceTarball(t *testing.T) (string, int) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "src.tar")
	out, err := exec.Command("tar", "-cf", src, "--owner=0", "--group=0", "-C", root, "pkg").CombinedOutput()
	if err != nil {
		t.Fatalf("making the source tarball: %v\n%s", err, out)
	}
	list, err := exec.Command("tar", "-tf", src).Output()
	if err != nil {
		t.Fatalf("listing the source tarball: %v", err)
	}
	return src, bytes.Count(list, []byte("\n"))
}

// A kernel NFSv4.1 client holding a lock and a session through a restart
// meets NFS4ERR_BADSESSION, recovers once, opening a new session, and
// reclaims its lock in the grace, while a second client's conflicting lock
// is refused throughout, and its I/O under the lock goes on with no error.
func TestNFSRestartV41Session(t *testing.T) {
	pcap, port := restartUnderLock(t, 1)
	if !slices.Contains(statuses(t, pcap, port, "nfs.minorversion == 1"), strconv.Itoa(nfs4ErrBadSess)) {
		t.Errorf("no reply to the NFSv4.1 client in the capture is NFS4ERR_BADSESSION, want the session it held before the restart refused so")
	}
	recoveredOnce(t, pcap, port, 1, opExchangeID, "EXCHANGE_ID")
}

// A kernel NFSv4.0 writer holding a lock through a restart recovers once: the
// capture holds exactly one SETCLIENTID, so the client neither loops nor
// skips its recovery, and its writes go on with no error, while a second
// client's conflicting lock is refused throughout.
func TestNFSRestartV40Writer(t *testing.T) {
	pcap, port := restartUnderLock(t, 0)
	recoveredOnce(t, pcap, port, 0, opSetClientID, "SETCLIENTID")
}

// restartUnderLock runs a restart row over a client at NFSv4 minor version
// minor: the first client writes under a write lock over the whole of a
// file, a second client, at another minor version and so another client ID,
// holds the file open, and the server restarts under both. The first
// client's writes, each synced, go on through the restart with no error,
// the second client's lock is refused from before the restart until one
// lease after it, the first client's lock is reclaimed in the grace, and the
// file holds every write. It returns the capture of the restart and the
// port it was taken on.
func restartUnderLock(t *testing.T, minor int) (string, int) {
	sh := writableShare(t, "restart")
	vers, other := fmt.Sprintf("4.%d", minor), "4.2"
	a, b := mount(t, sh, vers), mount(t, sh, other)
	path := filepath.Join(a.Path, "locked")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("creating the file through the NFSv%s mount: %v", vers, err)
	}
	w := startLockedWriter(t, path)
	fb := open(t, b, filepath.Base(path))
	if err := lockAll(fb); !refused(err) {
		t.Fatalf("the second client's lock over NFSv%s before the restart: %v, want it refused", other, err)
	}

	port := helpers.Start(t).NFSPort
	stop := framework.Capture(t, port)
	since := restart(t)
	refusedThroughGrace(t, fb, since)
	// The capture ends with the grace, as the wire's checks read the restart
	// and the recovery, and a client that loops would fill it from there on.
	pcap := stop()
	blocks, last, err := w.stop()
	if err != nil {
		t.Errorf("the writer over NFSv%s under its lock: %v, want every write and sync to succeed across the restart", vers, err)
	}
	if !last.After(since) {
		t.Errorf("the writer's last write over NFSv%s ended at %s, before the restart ended at %s: its I/O did not resume", vers, last.Format(time.TimeOnly), since.Format(time.TimeOnly))
	}
	// Read only once the writer ended with no error, as a read would block
	// behind its write.
	if err == nil {
		want := make([]byte, blocks*writeBlock)
		_, _ = writerStream().Read(want)
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Errorf("the file over NFSv%s after the restart holds %d bytes (%v), want the %d the writer wrote", vers, len(got), err, len(want))
		}
	}
	reclaim := fmt.Sprintf("nfs.minorversion == %d && nfs.opcode == %d && nfs.lock.reclaim == 1", minor, opLock)
	if got := statuses(t, pcap, port, reclaim); !slices.Contains(got, strconv.Itoa(nfs4OK)) {
		t.Errorf("the NFSv%s client's LOCK reclaims in the capture are answered %v, want one answered NFS4_OK: the lock reclaimed in the grace", vers, got)
	}
	return pcap, port
}

// statuses is the status of each reply in pcap to a call filter keeps,
// matched to the call by its xid: the reply's first nfsstat4, its
// COMPOUND's own.
func statuses(t *testing.T, pcap string, port int, filter string) []string {
	t.Helper()
	calls := map[string]bool{}
	for _, c := range framework.TsharkFields(t, pcap, port, fmt.Sprintf("rpc.msgtyp == %d && (%s)", rpcCall, filter), "rpc.xid") {
		calls[c[0]] = true
	}
	var got []string
	for _, r := range framework.TsharkFields(t, pcap, port, fmt.Sprintf("rpc.msgtyp == %d && nfs.nfsstat4", rpcReply), "rpc.xid", "nfs.nfsstat4") {
		if status, _, _ := strings.Cut(r[1], ","); calls[r[0]] {
			got = append(got, status)
		}
	}
	return got
}

// recoveredOnce fails t unless pcap holds exactly one call of op, named
// name, from the client at NFSv4 minor version minor: the one recovery a
// restart asks of it.
func recoveredOnce(t *testing.T, pcap string, port, minor, op int, name string) {
	t.Helper()
	xids := map[string]bool{}
	for _, c := range framework.TsharkFields(t, pcap, port, fmt.Sprintf("rpc.msgtyp == %d && nfs.minorversion == %d && nfs.opcode == %d", rpcCall, minor, op), "rpc.xid") {
		xids[c[0]] = true
	}
	if len(xids) != 1 {
		first := slices.Sorted(maps.Keys(xids))
		t.Errorf("the capture holds %d %s calls from the NFSv4.%d client (the first xids %v), want exactly one: its one recovery", len(xids), name, minor, first[:min(len(first), 4)])
	}
}

// writeBlock is the size of each of the writer's writes.
const writeBlock = 4 * 1024

// writePause is the pause between two of the writer's writes, which keeps
// the capture small.
const writePause = 200 * time.Millisecond

// killWait bounds the wait for a killed writer to exit, as a sync the
// kernel holds for a server that never answers outlives the kill.
const killWait = 10 * time.Second

// lockedWriterEnv names, for a process of this test binary, the file it
// runs the locked writer over; see TestMain.
const lockedWriterEnv = "DITTOFS_E2E_LOCKED_WRITER"

// writerStream is what the writer writes, block after block: a stream the
// row derives again to check the file.
func writerStream() io.Reader {
	return mrand.NewChaCha8([32]byte{})
}

// runLockedWriter is the locked writer: it opens path, takes a write lock
// over the whole of it, writes "locked" to its standard output, then writes
// and syncs one block of writerStream after another, writing after each
// the count of blocks synced and the time, until its standard input ends.
// It returns its exit code, writing its error to its standard error.
func runLockedWriter(path string) int {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := lockAll(f); err != nil {
		fmt.Fprintf(os.Stderr, "locking %s: %v\n", path, err)
		return 1
	}
	fmt.Println("locked")
	halt := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(halt)
	}()
	stream, b := writerStream(), make([]byte, writeBlock)
	for n := 1; ; n++ {
		_, _ = stream.Read(b)
		if _, err := f.WriteAt(b, int64(n-1)*writeBlock); err != nil {
			fmt.Fprintf(os.Stderr, "writing block %d: %v\n", n, err)
			return 1
		}
		if err := f.Sync(); err != nil {
			fmt.Fprintf(os.Stderr, "syncing block %d: %v\n", n, err)
			return 1
		}
		fmt.Println(n, time.Now().UnixNano())
		select {
		case <-halt:
			return 0
		case <-time.After(writePause):
		}
	}
}

// lockedWriter is a restart row's first client, the locked writer run by a
// process of this test binary.
//
// decision: the writer runs in a process of its own, since the test's
// process starts the server: an exec closes the new process's copy of each
// file the test's process holds open, and the kernel client writes a file's
// pending writes to its server at every close, so a write pending in the
// test's process when the restart starts the server waits on the server
// whose start waits on it.
type lockedWriter struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr bytes.Buffer
	done   chan struct{} // closed once the writer's output has ended
	blocks int           // the blocks written and synced
	last   time.Time     // when the last of them was synced
	odd    string        // a line of the writer's output that is no count
}

// startLockedWriter starts the locked writer over path and returns once it
// holds its lock, failing t when it cannot take it. The writer is killed
// when the test ends.
func startLockedWriter(t *testing.T, path string) *lockedWriter {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	w := &lockedWriter{cmd: exec.Command(bin), done: make(chan struct{})}
	w.cmd.Env = append(os.Environ(), lockedWriterEnv+"="+path)
	w.cmd.Stderr = &w.stderr
	if w.stdin, err = w.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	out, err := w.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.cmd.Start(); err != nil {
		t.Fatalf("starting the writer: %v", err)
	}
	t.Cleanup(func() {
		_ = w.cmd.Process.Kill()
		waited := make(chan struct{})
		go func() {
			_ = w.cmd.Wait()
			close(waited)
		}()
		select {
		case <-waited:
		case <-time.After(killWait):
			t.Logf("the writer had not exited %s after it was killed: a write is still pending on a server that does not answer", killWait)
		}
	})
	lines := bufio.NewScanner(out)
	if !lines.Scan() || lines.Text() != "locked" {
		_ = w.cmd.Process.Kill()
		_ = w.cmd.Wait()
		t.Fatalf("the writer's lock on %s: %s", path, strings.TrimSpace(w.stderr.String()))
	}
	go func() {
		defer close(w.done)
		for lines.Scan() {
			var nanos int64
			if _, err := fmt.Sscan(lines.Text(), &w.blocks, &nanos); err != nil {
				w.odd = lines.Text()
				continue
			}
			w.last = time.Unix(0, nanos)
		}
	}()
	return w
}

// stop ends the writer and returns how many blocks it wrote and synced,
// when the last of them was synced and its error, or an error once a lease
// has passed with a write or a sync still blocked, which a hard mount never
// answers while its server does not.
func (w *lockedWriter) stop() (int, time.Time, error) {
	_ = w.stdin.Close()
	select {
	case <-w.done:
	case <-time.After(lease):
		return 0, time.Time{}, fmt.Errorf("a write or a sync still blocked %s after the writer was stopped", lease)
	}
	if err := w.cmd.Wait(); err != nil {
		return w.blocks, w.last, fmt.Errorf("%w: %s", err, strings.TrimSpace(w.stderr.String()))
	}
	if w.odd != "" {
		return w.blocks, w.last, fmt.Errorf("the writer wrote %q, want a count of blocks and a time", w.odd)
	}
	return w.blocks, w.last, nil
}

// refusedThroughGrace tries other's write lock over its whole file, a second
// client's, until an attempt that began one lease after since, when the
// restart ended, is answered, and fails t at any attempt the server grants:
// the first client's lock must hold through the restart and its grace. While
// the grace lasts the kernel retries an attempt the server answers
// NFS4ERR_GRACE, so one attempt can last until the grace ends.
//
// decision: a bounded wait is the assertion, since a grant that must never
// come has no event to wait on; the grace lasts at most one lease from the
// restart, so the last attempt meets the server after it.
func refusedThroughGrace(t *testing.T, other *os.File, since time.Time) {
	t.Helper()
	end := since.Add(lease)
	for {
		began := time.Now()
		err := lockAll(other)
		if err == nil {
			t.Errorf("the second client's lock on %s granted %s after the restart, want it refused while the first client holds its own", other.Name(), time.Since(since).Round(time.Second))
			return
		}
		if !refused(err) {
			t.Fatalf("the second client's lock on %s %s after the restart: %v, want it refused", other.Name(), time.Since(since).Round(time.Second), err)
		}
		if began.After(end) {
			return
		}
		time.Sleep(probePause)
	}
}

// lockAll takes a write lock over the whole of f without waiting for it.
func lockAll(f *os.File) error {
	return syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart})
}

// refused reports whether err is a lock refused for a conflict.
func refused(err error) bool {
	return errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES)
}

// recallBound bounds an open of a file the other client holds a delegation
// of. The open waits for the delegation's return, which follows its recall
// within a second; a recall the holder cannot take leaves the open waiting
// until the holder returns the delegation on its own, about a minute on. No
// event marks the return, so the bounded wait is the assertion, set well
// below the lease.
const recallBound = 30 * time.Second

// Two clients of the one node see close-to-open consistency: once one has
// written a file and closed it, the other, which read the file's earlier
// content, opens it and reads the new. The writer mounts NFSv4.2 and the
// reader NFSv4.1, and each open after the first ends within recallBound, so
// a recall either client cannot take fails the row rather than slowing it.
func TestNFSCloseToOpen(t *testing.T) {
	sh := writableShare(t, "cto")
	w, r := mount(t, sh, "4.2"), mount(t, sh, "4.1")
	name := "file"
	before, after := random(t, writeBlock), random(t, writeBlock)
	if err := os.WriteFile(filepath.Join(w.Path, name), before, 0o644); err != nil {
		t.Fatalf("the first write through the writer's mount: %v", err)
	}
	began := time.Now()
	if got, err := os.ReadFile(filepath.Join(r.Path, name)); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("the reader's first read: %d bytes (%v), want the %d the writer wrote", len(got), err, len(before))
	}
	inTime(t, "the reader's first read", began)
	began = time.Now()
	if err := os.WriteFile(filepath.Join(w.Path, name), after, 0o644); err != nil {
		t.Fatalf("the second write through the writer's mount: %v", err)
	}
	inTime(t, "the writer's second write", began)
	began = time.Now()
	got, err := os.ReadFile(filepath.Join(r.Path, name))
	if err != nil {
		t.Fatalf("the reader's read after the writer's close: %v", err)
	}
	inTime(t, "the reader's read after the writer's close", began)
	if !bytes.Equal(got, after) {
		t.Errorf("the reader's read after the writer's close holds the old content: %t, want the new", bytes.Equal(got, before))
	}
}

// inTime fails t when the step called what, begun at began, has taken longer
// than recallBound.
func inTime(t *testing.T, what string, began time.Time) {
	t.Helper()
	if d := time.Since(began); d > recallBound {
		t.Errorf("%s took %v, want under %v: a recall of the other client's delegation that it answers ends the wait within a second", what, d.Round(time.Second), recallBound)
	}
}

// A mount over UDP fails, or falls back to TCP, as the node serves NFS and
// MOUNT over TCP alone: no NFS or MOUNT call over UDP is served, a refusal
// of the program being no service.
//
// decision: the row also sends NFS's and MOUNT's NULL procedures over UDP
// itself, since a kernel built without NFS over UDP refuses the mount
// before any datagram leaves, and a UDP listener left serving NFS would
// then pass unseen.
func TestNFSOverUDP(t *testing.T) {
	sh := writableShare(t, "udp")
	s := helpers.Start(t)
	m, err := helpers.MountNFSWith(t, sh, fmt.Sprintf("vers=3,proto=udp,port=%d,mountport=%d,nolock,retry=0", s.NFSPort, s.NFSPort))
	switch {
	case err != nil:
		t.Logf("the mount over UDP failed: %v", err)
	case !slices.Contains(mountOptions(t, m.Path), "proto=tcp"):
		t.Errorf("a mount asking proto=udp mounted with %q, want it failed or fallen back to proto=tcp", mountOptions(t, m.Path))
	}
	for _, p := range []struct {
		name    string
		program uint32
	}{{"NFS", nfsProgram}, {"MOUNT", mountProgram}} {
		if servedOverUDP(t, s.Addr, s.NFSPort, p.program) {
			t.Errorf("the node served %s version 3's NULL procedure over UDP, want it served over TCP alone", p.name)
		}
	}
}

// udpWait bounds the wait for a reply to a call over UDP.
const udpWait = 5 * time.Second

// servedOverUDP sends the NULL procedure of program, version 3, under
// AUTH_NONE, to port at addr over UDP, and reports whether a reply accepted
// it: false when the reply refuses it, or when none comes within udpWait,
// as when nothing listens there.
func servedOverUDP(t *testing.T, addr string, port int, program uint32) bool {
	t.Helper()
	c, err := net.Dial("udp", net.JoinHostPort(addr, strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("dialling port %d over UDP: %v", port, err)
	}
	defer func() { _ = c.Close() }()
	xid := uint32(time.Now().UnixNano())
	// xid, CALL, RPC version 2, the program, its version and the NULL
	// procedure, then an AUTH_NONE credential and verifier, each empty.
	call := binary.BigEndian.AppendUint32(nil, xid)
	for _, w := range []uint32{rpcCall, 2, program, 3, 0, 0, 0, 0, 0} {
		call = binary.BigEndian.AppendUint32(call, w)
	}
	if _, err := c.Write(call); err != nil {
		t.Fatalf("sending a call over UDP: %v", err)
	}
	if err := c.SetReadDeadline(time.Now().Add(udpWait)); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 1<<10)
	for {
		n, err := c.Read(b)
		if err != nil {
			t.Logf("no reply over UDP to program %d: %v", program, err)
			return false
		}
		r := b[:n]
		// xid, REPLY, MSG_ACCEPTED, the verifier's flavour and body, then
		// the accept state.
		if len(r) < 20 || binary.BigEndian.Uint32(r) != xid || binary.BigEndian.Uint32(r[4:]) != rpcReply {
			continue
		}
		if binary.BigEndian.Uint32(r[8:]) != 0 {
			return false // MSG_DENIED
		}
		at := 20 + (int(binary.BigEndian.Uint32(r[16:]))+3)&^3
		return len(r) >= at+4 && binary.BigEndian.Uint32(r[at:]) == rpcSuccess
	}
}

// mountOptions are the options /proc/mounts lists for the mount at path.
func mountOptions(t *testing.T, path string) []string {
	t.Helper()
	table, err := os.ReadFile("/proc/mounts")
	if err != nil {
		t.Fatalf("reading the mount table: %v", err)
	}
	for line := range strings.Lines(string(table)) {
		if f := strings.Fields(line); len(f) > 3 && f[1] == path {
			return strings.Split(f[3], ",")
		}
	}
	t.Fatalf("no mount at %s in the mount table", path)
	return nil
}

// A copy between mounts of two shares in different namespaces copies the
// bytes: the server refuses the client's COPY NFS4ERR_XDEV, as a namespace's
// content is counted apart, and the client falls back to reading and
// writing.
//
// decision: the test copies with ReadFrom, which asks the kernel to copy
// (copy_file_range), rather than with cp: whether cp asks depends on its
// version and on the source's blocks, and newer ones read and write when
// told --sparse=never, so the COPY the test looks for would rest on the
// host's cp.
func TestNFSCopyAcrossNamespaces(t *testing.T) {
	from := writableShare(t, "copy-from")
	to := helpers.NewShareIn(t, "copy-to", helpers.NewNamespace(t))
	helpers.Grant(t, to, entity.Everyone.ID.String(), helpers.ReadWrite)
	src, dst := mount(t, from, "4.2"), mount(t, to, "4.2")
	data := random(t, 1<<20)
	if err := os.WriteFile(filepath.Join(src.Path, "file"), data, 0o644); err != nil {
		t.Fatalf("writing the source file: %v", err)
	}
	port := helpers.Start(t).NFSPort
	stop := framework.Capture(t, port)
	if err := os.WriteFile(filepath.Join(dst.Path, "file"), nil, 0o644); err != nil {
		t.Fatalf("creating the copy: %v", err)
	}
	out := open(t, dst, "file")
	if _, err := out.ReadFrom(open(t, src, "file")); err != nil {
		t.Fatalf("copying between the two shares: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("closing the copy: %v", err)
	}
	pcap := stop()
	if got, err := os.ReadFile(filepath.Join(dst.Path, "file")); err != nil || !bytes.Equal(got, data) {
		t.Errorf("the copy holds %d bytes (%v), want the source's %d", len(got), err, len(data))
	}
	if got := statuses(t, pcap, port, fmt.Sprintf("nfs.opcode == %d", opCopy)); !slices.Contains(got, strconv.Itoa(nfs4ErrXDev)) {
		t.Errorf("the COPY calls in the capture are answered %v, want one answered NFS4ERR_XDEV: the copy between namespaces refused so", got)
	}
}

// writableShare is a new share every caller reads and writes, so root, as
// which the tests write, writes in its root.
func writableShare(t *testing.T, prefix string) helpers.Share {
	t.Helper()
	sh := helpers.NewShare(t, prefix)
	helpers.Grant(t, sh, entity.Everyone.ID.String(), helpers.ReadWrite)
	return sh
}

// mount mounts sh at version vers over AUTH_SYS, failing t when it cannot.
func mount(t *testing.T, sh helpers.Share, vers string) *framework.Mount {
	t.Helper()
	m, err := helpers.MountNFS(t, sh, vers, "sys")
	if err != nil {
		t.Fatalf("mounting %s over NFSv%s: %v", sh.Name, vers, err)
	}
	return m
}

// open opens name in the mount m for reading and writing, closed when the
// test ends.
func open(t *testing.T, m *framework.Mount, name string) *os.File {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(m.Path, name), os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("opening %s: %v", name, err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// restart restarts the server and returns when the restart ended.
func restart(t *testing.T) time.Time {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), restartWait)
	defer cancel()
	if err := helpers.Restart(ctx); err != nil {
		t.Fatalf("restarting the server: %v", err)
	}
	return time.Now()
}

// random is n random bytes.
func random(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}
