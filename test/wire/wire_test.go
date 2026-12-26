//go:build wirediff && linux

package wire

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	fixture "github.com/cubbit/dittofs/test/fsfuzz/fixture/smb"
)

const (
	smbPort = 445
	discard = 9 // a port nobody listens on
	// answerWithin is how long a server may take over a request.
	answerWithin = 10 * time.Second
	// theEnd is what the last packet of a capture holds.
	theEnd = "the end of the run"
)

// servers are the two Samba servers every script runs against.
var servers fixture.Servers

// TestMain brings the servers up. Without them nothing is compared, so that is a failure.
func TestMain(m *testing.M) { os.Exit(withServers(m)) }

func withServers(m *testing.M) int {
	ctx := context.Background()
	c := fixture.Config{State: "/var/tmp/dittofs-wire", Repo: filepath.Join("..", ".."), Dut: "ref", Auth: "ntlm", Log: os.Stderr}

	defer func() {
		if err := fixture.Down(ctx, c); err != nil {
			fmt.Fprintln(os.Stderr, "taking the servers down:", err)
		}
	}()

	var err error
	if servers, err = fixture.UpServers(ctx, c); err != nil {
		fmt.Fprintln(os.Stderr, "no reference server to compare with:", err)
		return 1
	}

	return m.Run()
}

// TestWire runs each script against the reference server and against others, and compares what
// they put on the wire. Its control is a second Samba, of another name: what differs between two
// correct servers is a value with no rule.
func TestWire(t *testing.T) {
	for _, s := range catalogue {
		t.Run(s.name, func(t *testing.T) {
			t.Run("samba", func(t *testing.T) {
				red, err := s.compare(t.Context(), t.ArtifactDir(), servers.Host, server(servers.Ref), server(servers.Ref2))
				if err != nil {
					t.Fatal(err)
				}

				for _, p := range s.steps {
					t.Run(p.name, func(t *testing.T) {
						for _, what := range red[p.name] {
							t.Error(what)
						}
					})
					delete(red, p.name)
				}

				for step, what := range red {
					t.Errorf("%s: %s", step, strings.Join(what, "; "))
				}
			})
		})
	}
}

// A step whose answer is not the script's is red, and so is one the two servers answer otherwise.
// Each run leaves what there is to look at. Catches a mismatch that is only logged, and a red run
// with nothing to look into.
func TestARedStep(t *testing.T) {
	s := negotiate()
	s.steps = s.steps[:3]
	s.steps[0].answer = closed

	// The second server is asked for another dialect than the first.
	other := s.steps[2].message
	first := s.steps[1].message
	s.steps[1].message = func(id uint64) []byte {
		defer func() { first = other }()
		return first(id)
	}

	dir := t.TempDir()

	red, err := s.compare(t.Context(), dir, servers.Host, server(servers.Ref), server(servers.Ref2))
	if err != nil {
		t.Fatal(err)
	}

	if len(red) != 2 || len(red[s.steps[0].name]) == 0 || len(red[s.steps[1].name]) == 0 {
		t.Errorf("red: %v, want %s and %s", red, s.steps[0].name, s.steps[1].name)
	}

	for f, holds := range map[string]string{
		"reference.pcap": theEnd, "other.pcap": theEnd, "differences.txt": s.steps[1].name + "/",
	} {
		if b, err := os.ReadFile(filepath.Join(dir, f)); err != nil || !strings.Contains(string(b), holds) {
			t.Errorf("%s does not hold %q: %v", f, holds, err)
		}
	}
}

// A reference that is not there is a failure. Catches an outage read as a pass.
func TestNoReference(t *testing.T) {
	red, err := negotiate().compare(t.Context(), t.TempDir(), servers.Host, netip.AddrPortFrom(servers.Ref, discard), server(servers.Ref2))
	if err == nil {
		t.Errorf("with no reference: red %v and no error", red)
	}
}

func server(a netip.Addr) netip.AddrPort { return netip.AddrPortFrom(a, smbPort) }

// compare runs s against two servers from this host, whose address on their network is host, and
// answers what is red, by step: an answer of the reference that is not the one s says, so that s
// no longer tests what it means to, and what differs. The two captures and the differences are
// left in dir.
func (s script) compare(ctx context.Context, dir string, host netip.Addr, reference, other netip.AddrPort) (map[string][]string, error) {
	a, err := s.record(ctx, filepath.Join(dir, "reference.pcap"), host, reference)
	if err != nil {
		return nil, fmt.Errorf("against the reference: %w", err)
	}

	b, err := s.record(ctx, filepath.Join(dir, "other.pcap"), host, other)
	if err != nil {
		return nil, fmt.Errorf("against the other server: %w", err)
	}

	red := map[string][]string{}

	for _, p := range s.steps {
		if got := a.answer(p.name); got != p.answer {
			red[p.name] = append(red[p.name], fmt.Sprintf("the reference answers %s, the script says %s", got, p.answer))
		}
	}

	var list strings.Builder

	for _, d := range compare(a, b) {
		what := fmt.Sprintf("%s: the reference's is %s, the other's %s", d.path, d.reference, d.dittofs)
		step, _, _ := strings.Cut(d.path, "/")
		red[step] = append(red[step], what)
		list.WriteString(what + "\n")
	}

	if list.Len() == 0 {
		list.WriteString("no differences\n")
	}

	return red, os.WriteFile(filepath.Join(dir, "differences.txt"), []byte(list.String()), 0o600)
}

// record is the transcript of a run of s against the server at addr, whose capture it leaves in
// file. A reply the client read that is not in the capture makes it a bad one.
func (s script) record(ctx context.Context, file string, host netip.Addr, addr netip.AddrPort) (transcript, error) {
	stop, err := tap(ctx, file, host, addr)
	if err != nil {
		return nil, err
	}

	steps, answered, err := s.run(ctx, addr)
	if err := errors.Join(err, stop()); err != nil {
		return nil, err
	}

	t, err := dissect(ctx, file, steps)
	if err != nil {
		return nil, err
	}

	if err := t.holds(answered); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}

	return t, nil
}

// run sends the requests of s to the server at addr, each once the one before is answered. It
// answers its steps as they were sent, and the names of those whose reply the client read.
func (s script) run(ctx context.Context, addr netip.AddrPort) (steps []step, answered []string, err error) {
	var conns []*smbclient.Client // nil once over

	defer func() {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
	}()

	for _, p := range s.steps {
		if p.conn == len(conns) {
			c, err := smbclient.Dial(ctx, addr)
			if err != nil {
				return nil, nil, err
			}

			conns = append(conns, c)
		}

		c := conns[p.conn]
		if c == nil {
			p.unsent = true
			steps = append(steps, p.step)

			continue
		}

		p.id = c.NextID
		c.NextID++
		steps = append(steps, p.step)

		if err := ask(ctx, c, p.id, p.message(p.id)); err != nil {
			// Closed by the server, silent for too long or not in SMB2: whichever it is, the
			// capture says, and the connection is of no more use.
			_ = c.Close()
			conns[p.conn] = nil

			continue
		}

		answered = append(answered, p.name)
	}

	return steps, answered, nil
}

// ask sends msg on c and reads up to the final reply to id.
func ask(ctx context.Context, c *smbclient.Client, id uint64, msg []byte) error {
	ctx, cancel := context.WithTimeout(ctx, answerWithin)
	defer cancel()

	if err := c.Send(msg); err != nil {
		return err
	}

	for {
		ms, err := c.Read(ctx)
		if err != nil {
			return err
		}

		if slices.ContainsFunc(ms, func(m smbclient.Message) bool { return m.ID == id && m.Status != statusPending }) {
			return nil
		}
	}
}

// tap has tcpdump write to file what this host, at address host, and the server at addr say
// to each other, until stop is called. All that was said by then is in the file.
func tap(ctx context.Context, file string, host netip.Addr, addr netip.AddrPort) (stop func() error, err error) {
	on, err := interfaceOf(host)
	if err != nil {
		return nil, err
	}

	f, err := os.Create(file)
	if err != nil {
		return nil, err
	}

	// Each packet is handed over and written at once. AppArmor limits the files tcpdump may write,
	// one it is given open too, so it writes to a pipe.
	cmd := exec.CommandContext(ctx, "tcpdump", "-i", on, "-w", "-", "-U", "--immediate-mode", "-s", "0",
		fmt.Sprintf("host %s and host %s and (tcp port %d or udp port %d)", host, addr.Addr(), addr.Port(), discard))
	cmd.Stdout = struct{ io.Writer }{f}

	says, err := cmd.StderrPipe()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}

	if err := cmd.Start(); err != nil {
		return nil, errors.Join(err, f.Close())
	}

	var said strings.Builder

	lines := bufio.NewScanner(says)
	for lines.Scan() {
		said.WriteString(lines.Text() + "\n")

		if strings.Contains(lines.Text(), "listening on") {
			return func() error {
				err := errors.Join(sendTheEnd(ctx, file, addr.Addr()), cmd.Process.Signal(os.Interrupt))
				_, _ = io.Copy(io.Discard, says) // how many packets it saw

				return errors.Join(err, cmd.Wait(), f.Close())
			}, nil
		}
	}

	return nil, errors.Join(fmt.Errorf("tcpdump on %s ended before it listened: %s", on, said.String()), cmd.Wait(), f.Close())
}

// sendTheEnd sends the packet that ends the capture in file to the server at addr, and waits until
// it is there. Packets are captured in their order, so all before it are there too.
func sendTheEnd(ctx context.Context, file string, addr netip.Addr) error {
	ctx, cancel := context.WithTimeout(ctx, answerWithin)
	defer cancel()

	conn, err := (&net.Dialer{}).DialContext(ctx, "udp", netip.AddrPortFrom(addr, discard).String())
	if err != nil {
		return err
	}

	defer func() { _ = conn.Close() }()

	if _, err := conn.Write([]byte(theEnd)); err != nil {
		return err
	}

	for {
		b, err := os.ReadFile(file)
		if err != nil || bytes.Contains(b, []byte(theEnd)) {
			return err
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: the capture did not reach its end: %w", file, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// interfaceOf is the name of the interface that holds address a.
func interfaceOf(a netip.Addr) (string, error) {
	all, err := net.Interfaces()
	if err != nil {
		return "", err
	}

	for _, i := range all {
		addrs, err := i.Addrs()
		if err != nil {
			return "", err
		}

		for _, on := range addrs {
			if p, err := netip.ParsePrefix(on.String()); err == nil && p.Addr() == a {
				return i.Name, nil
			}
		}
	}

	return "", fmt.Errorf("no interface holds %s", a)
}

// dissect is the transcript of the run by steps whose capture is in file, as tshark reads it.
func dissect(ctx context.Context, file string, steps []step) (transcript, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	var said strings.Builder

	cmd := exec.CommandContext(ctx, "tshark", "-r", "-", "-Y", "smb || smb2 || tcp.flags.fin == 1 || tcp.flags.reset == 1",
		"-T", "pdml", "-J", "tcp smb smb2")
	cmd.Env = append(os.Environ(), "TZ=UTC")
	cmd.Stdin, cmd.Stderr = struct{ io.Reader }{f}, &said // a pipe, as tcpdump's

	pdml, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	t, err := read(pdml, steps)
	_, _ = io.Copy(io.Discard, pdml)

	if failed := cmd.Wait(); failed != nil {
		return nil, fmt.Errorf("tshark on %s: %w: %s", file, failed, said.String())
	}

	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}

	return t, nil
}
