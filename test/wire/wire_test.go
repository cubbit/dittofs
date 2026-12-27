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

// A target is a server to run scripts against, and this host's address on the network it is on.
type target struct {
	host netip.Addr
	addr netip.AddrPort
}

// samba is the fixture's server at a.
func samba(a netip.Addr) target { return target{servers.Host, netip.AddrPortFrom(a, smbPort)} }

// TestWire runs each script against the reference server and against others, and compares what
// they put on the wire. DittoFS may differ as the list of divergences says, and no other way. The
// second Samba, of another name, is the control: what differs between two correct servers is a value
// with no rule.
func TestWire(t *testing.T) {
	es := recorded(t)
	node := dittofs(t)

	for _, s := range catalogue {
		t.Run(s.name, func(t *testing.T) {
			t.Run("samba", func(t *testing.T) { s.against(t, samba(servers.Ref2), nil) })
			t.Run("dittofs", func(t *testing.T) { s.against(t, node, es) })
		})
	}
}

// against runs s against the reference server and against other, and fails the test of each step
// that is red: one the reference does not answer as s says, and one that differs in a way that es
// does not hold, or no longer differs as es says.
func (s script) against(t *testing.T, other target, es []entry) {
	t.Helper()

	red, ds, err := s.compare(t.Context(), t.ArtifactDir(), samba(servers.Ref), other)
	if err != nil {
		t.Fatal(err)
	}

	left, stale := check(s.name, ds, es)
	for _, d := range left {
		red.add(d.path, d.String())
	}

	for _, d := range stale {
		red.add(d.path, "no longer so, though an entry of the list says it: "+d.String())
	}

	steps := make([]string, 0, len(s.steps))
	for _, p := range s.steps {
		steps = append(steps, p.name)
	}

	// What is no step's is a test of its own too: a failure of t itself is taken for its steps'.
	for name := range red {
		if !slices.Contains(steps, name) {
			steps = append(steps, name)
		}
	}

	for _, name := range steps {
		t.Run(name, func(t *testing.T) {
			for _, what := range red[name] {
				t.Error(what)
			}
		})
	}
}

// reds is what is red in a run, by step.
type reds map[string][]string

// add says what is red at path, which starts with the name of its step.
func (r reds) add(path, what string) {
	step, _, _ := strings.Cut(path, "/")
	r[step] = append(r[step], what)
}

func (d difference) String() string {
	return fmt.Sprintf("%s: the reference's is %s, the other's %s", d.path, d.reference, d.dittofs)
}

// A step whose answer is not the script's is red, and so are one that has no interim response where
// the script says so and one the two servers answer otherwise. Each run leaves what there is to look
// at. Catches a mismatch that is only logged, and a red run with nothing to look into.
func TestARedStep(t *testing.T) {
	s := negotiate()
	s.steps = s.steps[:3]
	s.steps[0].answer = closed
	s.steps[2].waits = true

	// The second server is asked for another dialect than the first.
	first, then := s.steps[1].do, s.steps[2].do
	s.steps[1].do = func(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
		defer func() { first = then }()
		return first(ctx, r, c)
	}

	dir := t.TempDir()

	red, ds, err := s.compare(t.Context(), dir, samba(servers.Ref), samba(servers.Ref2))
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range ds {
		red.add(d.path, d.String())
	}

	if len(red) != 3 || slices.ContainsFunc(s.steps, func(p send) bool { return len(red[p.name]) == 0 }) {
		t.Errorf("red: %v, want something of each of the three steps", red)
	}

	for f, holds := range map[string]string{
		"reference.pcap": theEnd, "other.pcap": theEnd, "differences.txt": s.steps[1].name + "/",
	} {
		if b, err := os.ReadFile(filepath.Join(dir, f)); err != nil || !strings.Contains(string(b), holds) {
			t.Errorf("%s does not hold %q: %v", f, holds, err)
		}
	}
}

// An encrypted run read with another password than its users' is an error. Catches one whose
// messages are passed over, so that it compares nothing.
func TestAWrongPassword(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sealed.pcap")

	p, err := sealed().play(t.Context(), file, samba(servers.Ref))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := p.dissect(t.Context(), file, "not "+servers.Password); err == nil || !strings.Contains(err.Error(), "left encrypted") {
		t.Errorf("with a wrong password: %v, want an error for a message left encrypted", err)
	}
}

// A reference that is not there is a failure. Catches an outage read as a pass.
func TestNoReference(t *testing.T) {
	nobody := target{servers.Host, netip.AddrPortFrom(servers.Ref, discard)}
	if red, _, err := negotiate().compare(t.Context(), t.TempDir(), nobody, samba(servers.Ref2)); err == nil {
		t.Errorf("with no reference: red %v and no error", red)
	}
}

// compare runs s against two servers and answers what is red, by step: an answer, an interim
// response or a break of the reference that is not as s says, so that s no longer tests what it
// means to. It answers too what differs. The two captures and the differences are left in dir.
func (s script) compare(ctx context.Context, dir string, reference, other target) (reds, []difference, error) {
	a, err := s.record(ctx, filepath.Join(dir, "reference.pcap"), reference)
	if err != nil {
		return nil, nil, fmt.Errorf("against the reference: %w", err)
	}

	b, err := s.record(ctx, filepath.Join(dir, "other.pcap"), other)
	if err != nil {
		return nil, nil, fmt.Errorf("against the other server: %w", err)
	}

	red := reds(a.astray())

	for _, p := range s.steps {
		if got := a.answer(p.name); got != p.answer {
			red.add(p.name, fmt.Sprintf("the reference answers %s, the script says %s", got, p.answer))
		}
	}

	ds := compare(a, b)

	var list strings.Builder

	for _, d := range ds {
		list.WriteString(d.String() + "\n")
	}

	if len(ds) == 0 {
		list.WriteString("no differences\n")
	}

	return red, ds, os.WriteFile(filepath.Join(dir, "differences.txt"), []byte(list.String()), 0o600)
}

// record is the transcript of a run of s against at, whose capture it leaves in file. A reply the
// client read that is not in the capture makes it a bad one.
func (s script) record(ctx context.Context, file string, at target) (transcript, error) {
	p, err := s.play(ctx, file, at)
	if err != nil {
		return nil, err
	}

	t, err := p.dissect(ctx, file, servers.Password)
	if err != nil {
		return nil, err
	}

	if err := t.holds(p.answered); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}

	return t, nil
}

// played is what the client of one run knows.
type played struct {
	steps    []step            // as they were sent
	answered []string          // those whose final response it read
	status   map[string]uint32 // that response's, by the step
}

// play runs s against at, with the capture of it in file.
func (s script) play(ctx context.Context, file string, at target) (played, error) {
	if err := s.clear(ctx, at.addr); err != nil {
		return played{}, err
	}

	stop, err := tap(ctx, file, at)
	if err != nil {
		return played{}, err
	}

	p, err := s.run(ctx, at.addr)

	return p, errors.Join(err, stop())
}

// clear takes away what an earlier run of s left on the server at addr. A run that failed may have
// left a file read-only, which no server deletes until that is undone.
func (s script) clear(ctx context.Context, addr netip.AddrPort) error {
	const (
		toSetAttributes = 0x100 // FILE_WRITE_ATTRIBUTES

		normal = 0x80
	)

	steps := enter(0, "alice")
	writable := setInfo("alice", previous, aboutFile, basicInfo, 0, encode([4]uint64{}, [2]uint32{normal, 0}))

	for _, name := range s.made {
		f := file{name: strings.TrimSuffix(name, `\`), how: openIt, access: toDelete, options: deleteOnClose | notADirectory}
		if f.name != name {
			f.options = deleteOnClose | aDirectory
		}

		change := file{name: f.name, how: openIt, access: toSetAttributes}.by("alice")
		change.keep = nil

		steps = append(steps, on(0, together(
			link{name + ", to change", success, change},
			link{name + ", writable", success, writable},
			link{name + ", changed", success, shut("alice", previous)})...)...)
		steps = append(steps, on(0, once(name, success, f.by("alice"))...)...)
	}

	if len(s.made) == 0 {
		return nil
	}

	p, err := script{steps: steps}.run(ctx, addr)
	if err != nil {
		return err
	}

	const noName, noPath = 0xc0000034, 0xc000003a

	for _, name := range s.made {
		is, ok := p.status[name]
		if !ok {
			return fmt.Errorf("%s could not be taken away before %s: no share, or no answer", name, s.name)
		}

		if is != 0 && is != noName && is != noPath {
			return fmt.Errorf("%s could not be taken away before %s: status %#x", name, s.name, is)
		}
	}

	return nil
}

func newClient(domain, password string) *client {
	return &client{
		domain: domain, password: password,
		got:      map[request]smbclient.Message{},
		signing:  map[string]signing{},
		sessions: map[string]*smbclient.Session{},
		trees:    map[string]uint32{},
		takes:    map[request]func(*client, smbclient.Message){},
		files:    map[string][]byte{previous: bytes.Repeat([]byte{0xff}, fileIDLen)},
	}
}

// run does the steps of s against the server at addr, one after the other.
func (s script) run(ctx context.Context, addr netip.AddrPort) (played, error) {
	var conns []*smbclient.Client

	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()

	done := played{status: map[string]uint32{}}

	r, over := newClient(servers.Domain, servers.Password), map[int]bool{}

	for _, p := range s.steps {
		if p.conn == len(conns) {
			c, err := smbclient.Dial(ctx, addr)
			if err != nil {
				return played{}, err
			}

			conns = append(conns, c)
		}

		switch {
		case p.do == nil:
			before := done.steps[len(done.steps)-1]
			p.id, p.unsent = before.id+1, before.unsent
		case over[p.conn]:
			p.unsent = true
		default:
			within, cancel := context.WithTimeout(ctx, answerWithin)
			id, err := p.do(within, r, conns[p.conn])

			cancel()

			p.id, p.unsent = id, errors.Is(err, errUnmet)
			// Closed by the server, silent for too long or not in SMB2: whichever it is, the
			// capture says, and the connection is of no more use.
			over[p.conn] = err != nil && !p.unsent
		}

		done.steps = append(done.steps, p.step)
	}

	for i, p := range done.steps {
		m, ok := r.got[request{conns[p.conn], p.id}]
		if ok && m.Status != statusPending && !p.unsent && s.steps[i].answer != absent {
			done.answered = append(done.answered, p.name)
			done.status[p.name] = m.Status
		}
	}

	return done, nil
}

// tap has tcpdump write to file what this host and at say to each other, until stop is called. All
// that was said by then is in the file.
func tap(ctx context.Context, file string, at target) (stop func() error, err error) {
	on, err := interfaceOf(at.host)
	if err != nil {
		return nil, err
	}

	f, err := os.Create(file)
	if err != nil {
		return nil, err
	}

	// Each packet is handed over and written at once. AppArmor limits the files tcpdump may write,
	// one it is given open too, so it writes to a pipe. A packet takes a slot of the longest one's
	// size in its buffer, whose usual 2 MiB hold too few for a burst.
	const bufferKiB = "65536"

	cmd := exec.CommandContext(ctx, "tcpdump", "-i", on, "-w", "-", "-U", "--immediate-mode", "-s", "0", "-B", bufferKiB,
		fmt.Sprintf("host %s and host %s and (tcp port %d or udp port %d)", at.host, at.addr.Addr(), at.addr.Port(), discard))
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
				err := errors.Join(sendTheEnd(ctx, file, at.addr.Addr()), cmd.Process.Signal(os.Interrupt))
				for lines.Scan() {
					said.WriteString(lines.Text() + "\n") // how many packets it saw, and how many it lost
				}

				if err = errors.Join(err, cmd.Wait(), f.Close()); err != nil {
					return fmt.Errorf("%w: tcpdump: %s", err, said.String())
				}

				return nil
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

// dissect is the transcript of the run whose capture is in file, as tshark reads it. What is
// encrypted it reads with the key it works out from the sign-in and password, its user's.
func (p played) dissect(ctx context.Context, file, password string) (transcript, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	var said strings.Builder

	cmd := exec.CommandContext(ctx, "tshark", "-r", "-", "-Y", "smb || smb2 || tcp.flags.fin == 1 || tcp.flags.reset == 1",
		"-T", "pdml", "-J", "tcp smb smb2", "-o", "ntlmssp.nt_password:"+password)
	cmd.Env = append(os.Environ(), "TZ=UTC")
	cmd.Stdin, cmd.Stderr = struct{ io.Reader }{f}, &said // a pipe, as tcpdump's

	pdml, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	t, err := read(pdml, p.steps)
	_, _ = io.Copy(io.Discard, pdml)

	if failed := cmd.Wait(); failed != nil {
		return nil, fmt.Errorf("tshark on %s: %w: %s", file, failed, said.String())
	}

	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}

	return t, nil
}
