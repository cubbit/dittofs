//go:build e2e && unix

package framework

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// captureWait bounds how long tcpdump has to report it is listening, to
// write the capture's end mark, and to exit once stopped.
const captureWait = 30 * time.Second

// markPoll is the pause between two reads of the pcap for its end mark.
const markPoll = 20 * time.Millisecond

// capturePackets bounds a capture, so a client that loops neither fills the
// disk nor keeps tshark reading for minutes; a row's capture holds a few
// thousand packets.
const capturePackets = 100_000

// dropped matches tcpdump's count, at its exit, of the packets the kernel
// dropped before tcpdump read them.
var dropped = regexp.MustCompile(`(\d+) packets? dropped by kernel`)

// Capture starts tcpdump on loopback, which carries a kernel client's
// traffic to a server on this host, writing every packet to or from port,
// over TCP and UDP, to a pcap under t's temporary directory, and returns
// once tcpdump reports it is listening. stop ends the capture and returns
// the pcap's path, once tcpdump wrote every packet sent before the stop; it
// fails t when the kernel dropped a packet before tcpdump read it, or when
// the capture reached capturePackets before the stop, since a count read
// from the capture would then be short. Capture logs the kernel's
// and tshark's versions beside the pcap's path, as how many frames a client
// sends, its recoveries' among them, is the kernel's, and how a field
// decodes is tshark's. A missing tcpdump or tshark fails t: a capture that
// cannot be taken or read is never passed.
//
// decision: tcpdump writes to its standard output, which this process opens,
// so neither its privilege drop nor a profile limiting the files it writes
// can refuse the pcap.
//
// decision: the capture ends at a mark, a datagram stop sends from a socket
// of its own to itself, which tcpdump also captures: the kernel queues the
// packets for tcpdump in the order they pass, and tcpdump's exit drops those
// it has not read yet, so it is stopped only once the pcap holds the mark,
// and every packet before it with the mark.
func Capture(t *testing.T, port int) (stop func() string) {
	t.Helper()
	kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		t.Fatalf("reading the kernel's version: %v", err)
	}
	tshark, err := exec.Command("tshark", "--version").Output()
	if err != nil {
		t.Fatalf("tshark, which reads the capture: %v", err)
	}
	version, _, _ := strings.Cut(string(tshark), "\n")
	mark, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("opening the capture's mark socket: %v", err)
	}
	t.Cleanup(func() { _ = mark.Close() })
	pcap := filepath.Join(t.TempDir(), "capture.pcap")
	out, err := os.Create(pcap)
	if err != nil {
		t.Fatalf("creating the capture's file: %v", err)
	}
	filter := fmt.Sprintf("port %d or udp port %d", port, mark.LocalAddr().(*net.UDPAddr).Port)
	// A buffer of 64 MiB, so a burst of large writes over loopback is not
	// dropped before tcpdump reads it.
	cmd := exec.Command("tcpdump", "-i", "lo", "-B", "65536", "-c", strconv.Itoa(capturePackets), "-U", "-w", "-", filter)
	cmd.Stdout = out
	errs, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		_ = out.Close()
		t.Fatalf("starting tcpdump: %v", err)
	}
	// tcpdump's standard error is read to its end, kept for the count of
	// drops it writes at exit; read closes once it has ended.
	listening, read := make(chan struct{}), make(chan struct{})
	var tail bytes.Buffer
	go func() {
		defer close(read)
		heard := false
		lines := bufio.NewScanner(errs)
		for lines.Scan() {
			if !heard && strings.Contains(lines.Text(), "listening on") {
				heard = true
				close(listening)
			}
			tail.WriteString(lines.Text() + "\n")
		}
		_, _ = io.Copy(io.Discard, errs)
	}()
	ended := func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-read:
		case <-time.After(captureWait):
			_ = cmd.Process.Kill()
			<-read
		}
		_ = cmd.Wait()
		_ = out.Close()
	}
	select {
	case <-listening:
	case <-read:
		ended()
		t.Fatalf("tcpdump exited before it listened: %s", tail.String())
	case <-time.After(captureWait):
		ended()
		t.Fatalf("tcpdump did not report it listened within %s: %s", captureWait, tail.String())
	}
	t.Logf("capturing port %d to %s; kernel %s, %s", port, pcap, strings.TrimSpace(string(kernel)), version)
	var once sync.Once
	stop = func() string {
		t.Helper()
		once.Do(func() {
			select {
			case <-read:
				t.Errorf("tcpdump on port %d stopped at its bound of %d packets, before the capture's end", port, capturePackets)
			default:
				if err := marked(mark, pcap); err != nil {
					t.Errorf("ending the capture of port %d: %v, so it may lack the packets sent last", port, err)
				}
			}
			ended()
			if m := dropped.FindStringSubmatch(tail.String()); m == nil || m[1] != "0" {
				t.Errorf("tcpdump on port %d: %q, want it to report no packet dropped by the kernel", port, strings.TrimSpace(tail.String()))
			}
		})
		return pcap
	}
	t.Cleanup(func() { stop() })
	return stop
}

// marked sends a mark of its own from mark to itself and returns once the
// pcap holds it, or an error once captureWait has passed without it.
func marked(mark *net.UDPConn, pcap string) error {
	end := []byte("capture end " + rand.Text())
	if _, err := mark.WriteTo(end, mark.LocalAddr()); err != nil {
		return fmt.Errorf("sending the end mark: %w", err)
	}
	deadline := time.Now().Add(captureWait)
	for {
		b, err := os.ReadFile(pcap)
		if err != nil {
			return err
		}
		if bytes.Contains(b, end) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("tcpdump had not written the end mark %s after it was sent", captureWait)
		}
		time.Sleep(markPoll)
	}
}

// TsharkFields decodes pcap with tshark, port's traffic over TCP and UDP as
// ONC RPC since the server's port is not NFS's well-known one, and returns,
// for each frame the display filter keeps, the fields asked, in order, each
// field's occurrences in the frame joined by commas. tshark runs with an
// empty configuration directory, so no preference of the user's changes a
// field, and reads pcap on its standard input, as a profile limiting the
// files it reads allows. A tshark that fails, or is missing, fails t.
func TsharkFields(t *testing.T, pcap string, port int, filter string, fields ...string) [][]string {
	t.Helper()
	in, err := os.Open(pcap)
	if err != nil {
		t.Fatalf("opening the capture: %v", err)
	}
	defer func() { _ = in.Close() }()
	args := []string{"-r", "-", "-n",
		"-d", fmt.Sprintf("tcp.port==%d,rpc", port), "-d", fmt.Sprintf("udp.port==%d,rpc", port),
		"-Y", filter, "-T", "fields", "-E", "separator=/t"}
	for _, f := range fields {
		args = append(args, "-e", f)
	}
	cmd := exec.Command("tshark", args...)
	cmd.Stdin = in
	cmd.Env = append(os.Environ(), "WIRESHARK_CONFIG_DIR="+t.TempDir())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("tshark -Y %q over %s: %v\n%s", filter, pcap, err, stderr.String())
	}
	var rows [][]string
	for line := range strings.Lines(string(out)) {
		rows = append(rows, strings.Split(strings.TrimSuffix(line, "\n"), "\t"))
	}
	return rows
}
