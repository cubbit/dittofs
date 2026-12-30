//go:build unix

package fixture

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
	"github.com/cubbit/dittofs/test/harness/registry"
)

// buildDfs builds dfs into a directory of the test's and returns it. A host
// whose mount the journal's platform check refuses skips the test: dfs init
// opens its journal under that check, which a test cannot hand a probe, so
// it runs here first, on the same mount.
func buildDfs(t *testing.T) string {
	t.Helper()
	if _, err := journal.Init(t.Context(), t.TempDir(), [16]byte{1}); errors.Is(err, journal.ErrUnsuitableStorage) {
		t.Skipf("the journal's platform check refuses the temporary directory's mount (%v); set TMPDIR to a directory on a suitable mount", err)
	} else if err != nil {
		t.Fatalf("journal init on a scratch directory: %v", err)
	}
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "dfs"), "github.com/cubbit/dittofs/cmd/dfs").CombinedOutput(); err != nil {
		t.Fatalf("go build dfs: %v\n%s", err, out)
	}
	return bin
}

// remoteStore fails the test unless the server holds exactly one remote
// store, the fixture's namespace's, read through the API with its endpoint,
// its bucket and its credential's reference but never its value, and the
// namespace its prefix; when names the step that preceded the read.
func remoteStore(t *testing.T, s *Server, when string) {
	t.Helper()
	ctx := t.Context()
	ns, err := s.client.Namespaces().Get(ctx, s.Namespace())
	if err != nil {
		t.Fatalf("%s: reading the namespace %s through the API: %v", when, s.Namespace(), err)
	}
	if got := jsonString(t, ns.Spec.Settings["remote.prefix"]); got != "dt/" {
		t.Errorf("%s: namespace %s: prefix %q, want %q", when, s.Namespace(), got, "dt/")
	}
	st, err := s.client.Stores().Get(ctx, ns.Spec.Store)
	if err != nil {
		t.Fatalf("%s: reading the remote store %s through the API: %v", when, ns.Spec.Store, err)
	}
	for key, want := range map[string]string{"remote.endpoint": "https://store.invalid", "remote.bucket": "dt-fixture"} {
		if got := jsonString(t, st.Spec.Settings[key]); got != want {
			t.Errorf("%s: remote store %s: %s %q, want %q", when, ns.Spec.Store, key, got, want)
		}
	}
	if c := st.Spec.Credential; c == nil || c.Ref == "" || len(c.Value) != 0 {
		ref, valued := "", false
		if c != nil {
			ref, valued = c.Ref, len(c.Value) != 0
		}
		t.Errorf("%s: remote store %s: credential reference %q, value returned %v, want a reference and no value", when, ns.Spec.Store, ref, valued)
	}
	n := 0
	for _, err := range s.client.Stores().List(ctx, nil) {
		if err != nil {
			t.Fatalf("%s: listing the remote stores: %v", when, err)
		}
		n++
	}
	if n != 1 {
		t.Errorf("%s: %d remote stores listed, want 1", when, n)
	}
}

// jsonString decodes raw, a JSON string, failing the test when it is not one.
func jsonString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Errorf("decoding %s as a JSON string: %v", raw, err)
	}
	return v
}

// start starts a memory fixture from bin, failing the test with dt's lines
// and dfs.log when it doesn't start.
func start(t *testing.T, ctx context.Context, bin string) *Server {
	t.Helper()
	return startFixture(t, ctx, bin, registry.Fixture{Profile: "memory"})
}

// startFixture is start for the fixture f.
func startFixture(t *testing.T, ctx context.Context, bin string, f registry.Fixture) *Server {
	t.Helper()
	out := t.TempDir()
	var w strings.Builder
	s, err := Start(ctx, f, bin, out, &w)
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(out, "dfs.log"))
		t.Fatalf("Start: %v\n%s\ndfs.log:\n%s", err, w.String(), log)
	}
	t.Cleanup(func() { _ = s.Stop() })
	if strings.Contains(w.String(), s.password) {
		t.Errorf("dt's lines on the setup hold the administrator's password:\n%s", w.String())
	}
	return s
}

// A fixture's lease and per-source proposal cap reach the node dt starts:
// open_state.lease and open_state.proposals_per_source hold them, applied on
// the one node, which reads them only as it starts, so the fixture started
// dfs again after writing them.
func TestServerSetsOpenStateSettings(t *testing.T) {
	bin := buildDfs(t)
	t.Setenv("DITTOFS_LOGGING_LEVEL", "error") // would hide the API's address from dt
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	out := t.TempDir()
	var w strings.Builder
	s, err := Start(ctx, registry.Fixture{Profile: "memory", Lease: "30s", ProposalsPerSource: 256}, bin, out, &w)
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(out, "dfs.log"))
		t.Fatalf("Start: %v\n%s\ndfs.log:\n%s", err, w.String(), log)
	}
	t.Cleanup(func() { _ = s.Stop() })
	for key, want := range map[string]string{leaseSetting: `"30s"`, proposalsSetting: `256`} {
		st, err := s.client.Settings(client.ScopeInstallation, "").Get(ctx, key)
		if err != nil {
			t.Fatalf("reading %s: %v", key, err)
		}
		if got := string(st.Spec.Value); got != want {
			t.Errorf("%s = %s, want the fixture's %s", key, got, want)
		}
		if a := st.Status.Applied; a == nil || a.Of != 1 || a.Nodes != 1 {
			t.Errorf("%s applied %+v, want on the one node: it is read only as dfs starts", key, a)
		}
	}
}

// The fixture's journal keeps the small stock its bootstrap names, not the
// defaults' 34 segments of the format's 256 MiB: two append streams, and the
// one spare per stream the journal defaults to, with the headroom, reserve
// and reconcile spares, leave a handful of segment files once the node is
// ready.
func TestJournalStockIsSmall(t *testing.T) {
	bin := buildDfs(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s := start(t, ctx, bin)

	entries, err := os.ReadDir(filepath.Join(s.data, "journal"))
	if err != nil {
		t.Fatalf("reading the journal's directory: %v", err)
	}
	segments := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".seg") {
			segments++
		}
	}
	t.Logf("the fixture's journal holds %d segment files", segments)
	if segments > 8 {
		t.Fatalf("the fixture's journal holds %d segment files, want at most 8: the bootstrap's small stock did not reach the journal", segments)
	}
}

// The one real start: dfs built, initialised with dfs init and started with
// dfs start under t.TempDir() on 127.0.0.1:0, holds its users, its share,
// applied on the node, and exactly the grants RFC 29 gives, read back
// through the client; a user's password is set; a session the server ends
// is signed in again; Reset recreates the share; a second dfs init over the
// same installation is refused and changes nothing; after Kill and Restart
// the share is still there, and after Halt, which ends dfs with exit 0, and
// Restart too; Stop ends it with exit 0, and Restart then refuses.
func TestServer(t *testing.T) {
	bin := buildDfs(t)
	t.Setenv("DITTOFS_LOGGING_LEVEL", "error") // would hide the API's address from dt
	targets := t.TempDir()
	t.Setenv(targetsEnv, targets)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s := start(t, ctx, bin)
	namedTarget(t, targets, s, "after Start")
	if got, want := s.Placeholders()["share"], strings.TrimPrefix(Share, "/"); got != want {
		t.Errorf("{share} is %q, want %q", got, want)
	}
	if err := s.Restart(ctx); err == nil {
		t.Errorf("Restart of a running dfs: accepted, want it refused")
	}
	remoteStore(t, s, "after the start")

	// RFC 29 §4.2: no user's grant on the default share; everyone reads it,
	// since it squashes root.
	squashed := map[string]string{everyone: "read"}
	first := configured(t, s, "after the start", squashed)
	// A password is sealed with an NT hash under the protocol key, which
	// the fixture's bootstrap must name for the write to be accepted.
	if err := s.client.Users().SetPassword(ctx, s.users[User], []byte(secret())); err != nil {
		t.Errorf("setting the password of %s: %v, want it set", User, err)
	}
	if err := s.client.SignOut(ctx); err != nil {
		t.Fatalf("SignOut: %v", err)
	}
	if n := len(state(t, s, "after the session ended")); n == 0 || s.session.signIns != 2 {
		t.Errorf("after the session ended: %d records read after %d sign-ins, want them read after signing in again, 2 sign-ins", n, s.session.signIns)
	}
	if err := s.Reset(ctx, strings.TrimPrefix(Share, "/")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	reset := configured(t, s, "after Reset", squashed)
	if reset == first {
		t.Errorf("after Reset the share is still %s, want it recreated under a new ID", first)
	}
	// A share already removing, as after a Reset whose recreate failed, is
	// recreated by the next Reset, not deleted again.
	gone, err := s.client.Shares().Get(ctx, reset)
	if err != nil {
		t.Fatalf("reading the share %s: %v", reset, err)
	}
	if _, err := s.client.Shares().Delete(ctx, reset, gone.ETag); err != nil {
		t.Fatalf("deleting the share %s ahead of Reset: %v", reset, err)
	}
	if err := s.Reset(ctx, strings.TrimPrefix(Share, "/")); err != nil {
		t.Fatalf("Reset of a share already removing: %v", err)
	}
	again := configured(t, s, "after Reset of a share already removing", squashed)
	if again == reset {
		t.Errorf("after Reset of a share already removing the share is still %s, want it recreated", reset)
	}
	reset = again

	before := state(t, s, "before the second dfs init")
	if err := s.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if err := s.initialise(ctx); err == nil {
		t.Errorf("a second dfs init over the installation: accepted, want it refused")
	}
	if log, _ := os.ReadFile(s.log.Name()); !strings.Contains(string(log), installedText) {
		t.Errorf("a second dfs init over the installation: dfs.log doesn't say %q:\n%s", installedText, log)
	}
	if err := s.Restart(ctx); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	namedTarget(t, targets, s, "after Kill and Restart")
	if got := configured(t, s, "after Kill and Restart", squashed); got != reset {
		t.Errorf("after Kill and Restart the share is %s, want %s, the one before", got, reset)
	}
	remoteStore(t, s, "after Kill and Restart")
	if after := state(t, s, "after the second dfs init"); !slices.Equal(after, before) {
		t.Errorf("the second dfs init changed what the server holds:\nbefore %v\nafter  %v", before, after)
	}
	if err := s.Halt(); err != nil {
		t.Fatalf("Halt: %v, want dfs stopped with exit 0", err)
	}
	if err := s.Restart(ctx); err != nil {
		t.Fatalf("Restart after Halt: %v", err)
	}
	if got := configured(t, s, "after Halt and Restart", squashed); got != reset {
		t.Errorf("after Halt and Restart the share is %s, want %s, the one before", got, reset)
	}
	if err := s.Stop(); err != nil {
		t.Errorf("Stop: %v, want dfs stopped with exit 0", err)
	}
	if entries, _ := os.ReadDir(targets); len(entries) != 0 {
		t.Errorf("after Stop the targets directory holds %d files, want none", len(entries))
	}
	if err := s.Restart(ctx); err == nil {
		t.Errorf("Restart after Stop: accepted, want it refused")
	}
}

// A fixture serving NFS with users starts: {nfs-port} is the port the node
// reports its NFS adapter bound, read back through the client, and dials;
// {user}, {user2} and each fixture user hold their UIDs and sign in with
// {password}. After Kill and Restart, {nfs-port} is the port the new start
// bound, the one bound before, so a client mounted before the restart
// reaches the server after it, and dials.
func TestServerServesNFS(t *testing.T) {
	bin := buildDfs(t)
	t.Setenv("DITTOFS_LOGGING_LEVEL", "error") // would hide the API's address from dt
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	out := t.TempDir()
	var w strings.Builder
	s, err := Start(ctx, registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Users: []string{"1"}}, bin, out, &w)
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(out, "dfs.log"))
		t.Fatalf("Start: %v\n%s\ndfs.log:\n%s", err, w.String(), log)
	}
	t.Cleanup(func() { _ = s.Stop() })
	vals := s.Placeholders()
	// The messages never print the password itself.
	if pw := vals["password"]; pw == "" {
		t.Errorf("{password} is empty, want a password")
	} else if strings.Contains(w.String(), pw) {
		t.Errorf("dt's lines hold {password}, want them never to:\n%s", strings.ReplaceAll(w.String(), pw, "{password}"))
	}
	// The store stays outside the data directory, where the journal is, so
	// a host can give the journal a device of its own.
	if rel, err := filepath.Rel(s.data, s.store()); err != nil || !strings.HasPrefix(rel, "..") {
		t.Errorf("the metadata store %s is %q from the data directory %s (%v), want it outside", s.store(), rel, s.data, err)
	}
	served(t, s, "after the start")
	if port, ok := vals["smb-port"]; ok {
		t.Errorf("a fixture serving NFS alone gives {smb-port} %s, want none", port)
	}
	want := map[string]string{"dt-uid-1": "read-write", everyone: "read"}
	configured(t, s, "after the start", want)

	uids := map[string]uint32{}
	for u, err := range s.client.Users().List(ctx, nil) {
		if err != nil {
			t.Fatalf("listing the users: %v", err)
		}
		if u.Spec.UID != nil {
			uids[u.Spec.Name] = *u.Spec.UID
		}
	}
	bare, err := client.New(s.api)
	if err != nil {
		t.Fatal(err)
	}
	for name, uid := range map[string]uint32{vals["user"]: UserUID, vals["user2"]: User2UID, "dt-uid-1": 1} {
		if got, ok := uids[name]; !ok || got != uid {
			t.Errorf("the user %s has UID %d (held: %v), want %d", name, got, ok, uid)
		}
		if _, err := bare.SignIn(ctx, name, []byte(vals["password"])); err != nil {
			t.Errorf("signing in as %s with {password}: %v, want it signed in", name, err)
		}
	}

	if err := s.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if err := s.Restart(ctx); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	served(t, s, "after Kill and Restart")
	if got := s.Placeholders()["nfs-port"]; got != vals["nfs-port"] {
		t.Errorf("after Kill and Restart {nfs-port} is %q, want %q, the port bound before", got, vals["nfs-port"])
	}
	configured(t, s, "after Kill and Restart", want)
}

// served checks that {nfs-port} is the port the node reports its NFS
// adapter serving on, read through the client, and that {server}:{nfs-port}
// accepts a connection.
func served(t *testing.T, s *Server, when string) {
	t.Helper()
	vals := s.Placeholders()
	a, err := s.client.Adapters().Get(t.Context(), "nfs")
	if err != nil {
		t.Fatalf("%s: reading the NFS adapter: %v", when, err)
	}
	if len(a.Status.Nodes) != 1 || a.Status.Nodes[0].State != apiv1.AdapterServing || fmt.Sprint(a.Status.Nodes[0].Port) != vals["nfs-port"] {
		t.Errorf("%s: {nfs-port} is %q, want the port of the one node serving NFS in %+v", when, vals["nfs-port"], a.Status.Nodes)
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(vals["server"], vals["nfs-port"]), 10*time.Second)
	if err != nil {
		t.Errorf("%s: dialling {server}:{nfs-port}: %v, want a connection", when, err)
		return
	}
	_ = c.Close()
}

// A fixture serving SMB, alone or beside NFS, answers a client's NEGOTIATE on
// {smb-port}, and gives {nfs-port} only where it serves NFS too. After Kill and
// Restart each is the port bound before. Catches a port that moves under a
// client, and one adapter's port given for the other's.
func TestServerServesSMB(t *testing.T) {
	bin := buildDfs(t)
	for name, nfs := range map[string]registry.NFS{"alone": {}, "beside NFS": {Version: "export"}} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			s := startFixture(t, ctx, bin, registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true}, NFS: nfs})
			serves := func(when string) {
				t.Helper()
				negotiated(t, s, when)
				if nfs.Serves() {
					served(t, s, when)
				} else if port, ok := s.Placeholders()["nfs-port"]; ok {
					t.Errorf("%s: a fixture serving SMB alone gives {nfs-port} %s, want none", when, port)
				}
			}
			serves("after the start")
			before := s.Placeholders()
			if err := s.Kill(); err != nil {
				t.Fatalf("Kill: %v", err)
			}
			if err := s.Restart(ctx); err != nil {
				t.Fatalf("Restart: %v", err)
			}
			serves("after Kill and Restart")
			if after := s.Placeholders(); !maps.Equal(after, before) {
				t.Errorf("after Kill and Restart the ports are %s and %s, want %s and %s, the ones bound before", after["smb-port"], after["nfs-port"], before["smb-port"], before["nfs-port"])
			}
		})
	}
}

// negotiated checks that {server}:{smb-port} answers the NEGOTIATE of a client
// of the reference server's, taken from its golden files, with SMB 3.1.1.
func negotiated(t *testing.T, s *Server, when string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "internal", "adapter", "smb", "wire", "testdata", "golden", "samba-session-negotiate311-request.hex"))
	if err != nil {
		t.Fatal(err)
	}
	var digits strings.Builder
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	msg, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatal(err)
	}
	vals := s.Placeholders()
	c, err := net.DialTimeout("tcp", net.JoinHostPort(vals["server"], vals["smb-port"]), 10*time.Second)
	if err != nil {
		t.Errorf("%s: dialling {server}:{smb-port}: %v, want a connection", when, err)
		return
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	const frame, header = 4, 64 // the length before a message, and its SMB2 header
	reply := make([]byte, frame+header+6)
	if _, err := c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(msg))), msg...)); err != nil {
		t.Errorf("%s: sending a NEGOTIATE: %v", when, err)
	} else if _, err := io.ReadFull(c, reply); err != nil {
		t.Errorf("%s: reading the answer to a NEGOTIATE: %v", when, err)
	}
	status, dialect := binary.LittleEndian.Uint32(reply[frame+8:]), binary.LittleEndian.Uint16(reply[frame+header+4:])
	if string(reply[frame:frame+4]) != "\xfeSMB" || status != 0 || dialect != 0x0311 {
		t.Errorf("%s: a NEGOTIATE was answered % x, want SMB 3.1.1 with status 0", when, reply)
	}
}

// An adapter that never serves, here for another socket on its port, ends the
// start with the last status the node reported of it.
func TestEnableReportsAnAdapterThatNeverServes(t *testing.T) {
	bin := buildDfs(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s := start(t, ctx, bin)
	l, err := net.Listen("tcp", net.JoinHostPort(s.server, "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err = s.enable(short, "smb", l.Addr().(*net.TCPAddr).Port)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "the SMB adapter never served") || !strings.Contains(err.Error(), "State:"+string(apiv1.AdapterConfigured)) {
		t.Errorf("enabling SMB on a held port: %v, want its context's end and the adapter's last status, configured", err)
	}
}

// A dfs under sudo is ended by its own pid. Catches a signal to the group dt
// started, sudo's: at a terminal dfs has another, and Kill would wait for it
// without end.
func TestEndSignalsTheDfsUnderSudo(t *testing.T) {
	for _, kill := range []bool{false, true} {
		above, dfs := exec.Command("sleep", "1000"), exec.Command("sleep", "1000")
		for _, cmd := range []*exec.Cmd{above, dfs} {
			ownGroup(cmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cmd.Process.Kill() }()
		}
		done := make(chan error, 1)
		go func() { done <- dfs.Wait() }()
		(&Server{cmd: above, pid: dfs.Process.Pid}).end(kill)
		want := map[bool]string{false: "signal: terminated", true: "signal: killed"}[kill]
		select {
		case err := <-done:
			if err == nil || err.Error() != want {
				t.Errorf("end(%v): dfs ended with %v, want %s", kill, err, want)
			}
		case <-time.After(10 * time.Second): // the bounded wait is the assertion
			t.Errorf("end(%v) left dfs running", kill)
		}
		_ = above.Process.Kill()
		_ = above.Wait()
	}
}

// A dfs that crashes under the fixture, here killed from outside it, is
// reported: Kill says it had exited on its own, Restart refuses it, and Stop
// says it ended before its cell did.
func TestServerCrash(t *testing.T) {
	bin := buildDfs(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s := start(t, ctx, bin)
	if err := syscall.Kill(s.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill dfs: %v", err)
	}
	<-s.exited
	if err := s.Kill(); err == nil || !strings.Contains(err.Error(), "exited on its own") {
		t.Errorf("Kill after dfs crashed: %v, want it reporting dfs exited on its own", err)
	}
	if err := s.Restart(ctx); err == nil {
		t.Errorf("Restart after dfs crashed: accepted, want it refused")
	}
	if err := s.Stop(); err == nil || !strings.Contains(err.Error(), "exited before its cell ended") {
		t.Errorf("Stop after dfs crashed: %v, want it reporting dfs exited before its cell ended", err)
	}
}

// configured checks, through the client, that the server holds User and
// User2 with their UIDs, the share Share alone, applied on the node, and
// exactly the grants want on it, access by user name or everyone, and returns the
// share's ID.
func configured(t *testing.T, s *Server, when string, want map[string]string) string {
	t.Helper()
	ctx := t.Context()
	uids := map[string]uint32{}
	for u, err := range s.client.Users().List(ctx, nil) {
		if err != nil {
			t.Fatalf("%s: listing the users: %v", when, err)
		}
		if u.Spec.UID != nil {
			uids[u.Spec.Name] = *u.Spec.UID
		}
	}
	for name, uid := range map[string]uint32{User: UserUID, User2: User2UID} {
		if got, ok := uids[name]; !ok || got != uid {
			t.Errorf("%s: the user %s has UID %d (held: %v), want %d", when, name, got, ok, uid)
		}
	}
	var ours []string
	for sh, err := range s.client.Shares().List(ctx, nil) {
		if err != nil {
			t.Fatalf("%s: listing the shares: %v", when, err)
		}
		if sh.Status.State != "removing" {
			ours = append(ours, sh.ID)
		}
		if sh.Spec.Path != Share || sh.ID != s.shareIDs[strings.TrimPrefix(Share, "/")] {
			continue
		}
		if !applied(sh.Status) {
			t.Errorf("%s: the share %s is applied on %+v and refused by %d, want it applied on its one node and refused by none", when, Share, sh.Status.Applied, sh.Status.Refused)
		}
	}
	id := s.shareIDs[strings.TrimPrefix(Share, "/")]
	if len(ours) != 1 || ours[0] != id {
		t.Fatalf("%s: the shares not being removed are %v, want %s (%s) alone", when, ours, Share, id)
	}
	if got := grantsOn(t, s, id); !maps.Equal(got, want) {
		t.Errorf("%s: the grants on %s are %v, by user, want %v", when, Share, got, want)
	}
	return id
}

// grantsOn reads the grants on the share whose ID is id through the client:
// each one's access, by its user's name, or everyone's, or else by its ID.
func grantsOn(t *testing.T, s *Server, id string) map[string]string {
	t.Helper()
	names := map[string]string{entity.Everyone.ID.String(): everyone}
	for u, err := range s.client.Users().List(t.Context(), nil) {
		if err != nil {
			t.Fatalf("listing the users: %v", err)
		}
		names[u.ID] = u.Spec.Name
	}
	got := map[string]string{}
	for g, err := range s.client.Grants(id).List(t.Context(), nil) {
		if err != nil {
			t.Fatalf("listing the grants on the share %s: %v", id, err)
		}
		got[cmp.Or(names[g.ID], g.ID)] = g.Spec.Access
	}
	return got
}

// Each share of a shares file has, on a real node, the flags the file gives
// it, and {user}'s admin grant alone, so {user2} holds none and is refused;
// over NFS too, everyone reads it. {user} owns its root and writes there. A
// reset waits until the share it deletes is gone, files and all, and gives
// back an empty one under the same name, with the same flags and grants, that
// takes a file at once. Without the wait the new share shares its namespace
// with files still being deleted; without the flags a test after the first
// reset runs on a plain share.
func TestServerSharesFile(t *testing.T) {
	bin := buildDfs(t)
	t.Setenv("DITTOFS_LOGGING_LEVEL", "error") // would hide the API's address from dt
	path := sharesFile(t, `- name: first
- { name: sealed, smb-encrypt: true }
- { name: listed, smb-access-based-enumeration: true, smb-continuously-available: true }
`)
	flags := map[string]apiv1.SMBShare{"first": {}, "sealed": {Encrypt: true}, "listed": {AccessBasedEnumeration: true, ContinuouslyAvailable: true}}
	for _, tc := range []struct {
		name   string
		nfs    registry.NFS
		grants map[string]string
	}{
		{"SMB alone", registry.NFS{}, map[string]string{User: "admin"}},
		{"SMB and NFS", registry.NFS{Version: "export"}, map[string]string{User: "admin", everyone: "read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			s := startFixture(t, ctx, bin, registry.Fixture{Profile: "badger", SMB: registry.SMB{Enabled: true}, NFS: tc.nfs, Shares: path, Reset: "each"})
			if got := s.Placeholders()["share"]; got != "first" {
				t.Errorf("{share} is %q, want first, the file's first share", got)
			}
			asTheFileHas := func(when string) {
				t.Helper()
				for name, want := range flags {
					policy, err := s.client.ExportPolicies().Get(ctx, s.shareIDs[name])
					if err != nil {
						t.Fatalf("%s: reading the export policy of %s: %v", when, name, err)
					}
					if policy.Spec.SMB != want {
						t.Errorf("%s: the share %s has the SMB flags %+v, want %+v", when, name, policy.Spec.SMB, want)
					}
					if got := grantsOn(t, s, s.shareIDs[name]); !maps.Equal(got, tc.grants) {
						t.Errorf("%s: the grants on %s are %v, by user, want %v", when, name, got, tc.grants)
					}
				}
			}
			asTheFileHas("after the start")
			var c *nfsclient.Client
			cred := nfsclient.AuthSys(UserUID, UserUID) // {user}
			if tc.nfs.Serves() {
				c = dialNFS(t, s)
			}
			for name := range flags {
				var left []string
				if c != nil {
					root := mountRoot(t, c, cred, "/"+name)
					for i := range 5 {
						left = append(left, fmt.Sprintf("left-%d", i))
						fh, _ := createOverNFS(t, c, cred, root, left[i])
						if status := writeOverNFS(t, c, cred, fh); status != nfs3OK {
							t.Fatalf("a WRITE to %s as {user} answered %d, want OK (0)", name, status)
						}
					}
				}
				old := s.shareIDs[name]
				if err := s.Reset(ctx, name); err != nil {
					t.Fatalf("Reset of %s: %v", name, err)
				}
				if s.shareIDs[name] == old {
					t.Errorf("after Reset the share %s is still %s, want it created again", name, old)
				}
				if sh, err := s.client.Shares().Get(ctx, old); err == nil {
					t.Errorf("after Reset the old share %s is still there, %s, want it gone", old, sh.Status.State)
				}
				if c == nil {
					continue
				}
				root := mountRoot(t, c, cred, "/"+name)
				for _, file := range left {
					if status := lookupOverNFS(t, c, cred, root, file); status != nfs3NoEnt {
						t.Errorf("after Reset, LOOKUP of %s in %s answered %d, want no such file (%d)", file, name, status, nfs3NoEnt)
					}
				}
				fh, _ := createOverNFS(t, c, cred, root, "left-0")
				if status := writeOverNFS(t, c, cred, fh); status != nfs3OK {
					t.Errorf("after Reset, a WRITE to %s answered %d, want OK (0)", name, status)
				}
			}
			asTheFileHas("after a reset of each share")
			// A test that deleted its share itself leaves nothing to delete.
			if err := s.removeShare(ctx, s.shareIDs["sealed"]); err != nil {
				t.Fatalf("removing the share sealed: %v", err)
			}
			if err := s.Reset(ctx, "sealed"); err != nil {
				t.Fatalf("Reset of a share already gone: %v", err)
			}
			asTheFileHas("after a reset of a share already gone")
			if err := s.Reset(ctx, "missing"); err == nil {
				t.Error("Reset of a share the file doesn't have: accepted, want it refused")
			}
		})
	}
}

// state is every user, share and grant the server holds, one sorted line
// each, through the client.
func state(t *testing.T, s *Server, when string) []string {
	t.Helper()
	ctx := t.Context()
	var lines []string
	for u, err := range s.client.Users().List(ctx, nil) {
		if err != nil {
			t.Fatalf("%s: listing the users: %v", when, err)
		}
		uid := "none"
		if u.Spec.UID != nil {
			uid = fmt.Sprint(*u.Spec.UID)
		}
		lines = append(lines, fmt.Sprintf("user %s %s uid=%s disabled=%v kerberos=%q", u.ID, u.Spec.Name, uid, u.Spec.Disabled, u.Spec.Kerberos))
	}
	for sh, err := range s.client.Shares().List(ctx, nil) {
		if err != nil {
			t.Fatalf("%s: listing the shares: %v", when, err)
		}
		lines = append(lines, fmt.Sprintf("share %s %s %s %s", sh.ID, sh.Spec.Name, sh.Spec.Path, sh.Status.State))
		for g, err := range s.client.Grants(sh.ID).List(ctx, nil) {
			if err != nil {
				t.Fatalf("%s: listing the grants on %s: %v", when, sh.ID, err)
			}
			lines = append(lines, fmt.Sprintf("grant %s %s %s", sh.ID, g.ID, g.Spec.Access))
		}
	}
	slices.Sort(lines)
	return lines
}

// fakeDfs is a server whose dfs is script, a shell script standing in for
// dfs start, under the test's directories.
func fakeDfs(t *testing.T, script string) *Server {
	t.Helper()
	bin, data := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "dfs"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(data, "dfs.log"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{bin: bin, config: "c", home: filepath.Join(data, "h"), data: filepath.Join(data, "d"), out: io.Discard, log: log}
	t.Cleanup(func() { _ = s.Stop() })
	return s
}

// readyAPI answers every request "ready", and so refuses the sign-in.
func readyAPI(t *testing.T) string {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ready")) }))
	t.Cleanup(api.Close)
	return strings.TrimPrefix(api.URL, "http://")
}

// A dfs that logs metrics=off opened no metrics listener, so the fixture names
// no metrics address.
func TestRunReadsMetricsOffAsNoAddress(t *testing.T) {
	addr := readyAPI(t)
	s := fakeDfs(t, `trap 'exit 0' TERM
echo "node: listening api=`+addr+` metrics=off"
while :; do sleep 0.1; done
`)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_ = s.run(ctx) // the sign-in is refused; dfs runs on
	if s.api != "http://"+addr || s.Metrics() != "" {
		t.Errorf("run with metrics off: API %q, metrics %q; want %s and no metrics address", s.api, s.Metrics(), addr)
	}
}

// A log line longer than any scanner's buffer before the API's address still
// leaves the address read.
func TestRunReadsAddressPastLongLine(t *testing.T) {
	addr := readyAPI(t)
	s := fakeDfs(t, `trap 'exit 0' TERM
head -c 300000 /dev/zero | tr '\0' x; echo
echo "node: listening api=`+addr+`"
while :; do sleep 0.1; done
`)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	err := s.run(ctx)
	if s.api != "http://"+addr || err == nil || !strings.Contains(err.Error(), "signing in as admin") {
		t.Errorf("run past a long line: API %q, %v; want %s read and the sign-in refused", s.api, err, addr)
	}
}

// Output after the API's address, long lines among it, is drained into
// dfs.log, so dfs never blocks writing it and stops on SIGTERM.
func TestRunDrainsOutput(t *testing.T) {
	addr := readyAPI(t)
	marker := filepath.Join(t.TempDir(), "marker")
	s := fakeDfs(t, `trap 'exit 0' TERM
echo "node: listening api=`+addr+`"
head -c 70000 /dev/zero | tr '\0' x; echo
head -c 300000 /dev/zero | tr '\0' y; echo
touch `+marker+`
while :; do sleep 0.1; done
`)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_ = s.run(ctx) // the sign-in is refused; dfs runs on
	// The bounded wait is the assertion: a dfs blocked on its log never
	// writes the marker.
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("dfs never got past its long lines: nothing drains its output")
	}
	if err := s.Stop(); err != nil {
		t.Errorf("Stop: %v, want dfs stopped on SIGTERM with exit 0", err)
	}
	if log, _ := os.ReadFile(s.log.Name()); !strings.Contains(string(log), strings.Repeat("y", 300000)) {
		t.Errorf("dfs.log lacks the long line after the address")
	}
}

// Restart refuses a dfs that is running, or one Stop ended, naming why, and
// starts none: a second dfs would be left with nothing to stop it.
func TestRestartRefuses(t *testing.T) {
	s := fakeDfs(t, `trap 'exit 0' TERM
echo "node: listening api=`+readyAPI(t)+`"
while :; do sleep 0.1; done
`)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_ = s.run(ctx) // the sign-in is refused; dfs runs on
	running := s.cmd
	if err := s.Restart(ctx); err == nil || !strings.Contains(err.Error(), "follows a Kill") || s.cmd != running {
		t.Errorf("Restart of a running dfs: %v, want it refused, starting nothing", err)
	}
	if err := s.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop after Kill: %v, want nil", err)
	}
	if err := s.Restart(ctx); err == nil || !strings.Contains(err.Error(), "follows a Kill") || s.cmd != running {
		t.Errorf("Restart after Stop: %v, want it refused, starting nothing", err)
	}
}

// A dfs that ignores SIGTERM, with a child of its own holding its output, is
// killed with its whole group after the grace, and Stop says so: a kill of
// dfs alone would leave the child holding the pipe, and Stop waiting on it.
func TestStopKillsTheGroupAfterTheGrace(t *testing.T) {
	s := fakeDfs(t, `trap '' TERM
sleep 1000 &
echo "node: listening api=`+readyAPI(t)+`"
wait
`)
	s.grace = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_ = s.run(ctx) // the sign-in is refused; dfs runs on
	done := make(chan error, 1)
	go func() { done <- s.Stop() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "did not stop cleanly") {
			t.Errorf("Stop of a dfs ignoring SIGTERM: %v, want it killed and reported", err)
		}
	case <-time.After(30 * time.Second): // the bounded wait is the assertion
		_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL) // frees the cleanup's Stop
		t.Fatal("Stop never returned: dfs's group was not killed")
	}
}

// A covered server's Stop waits past drainage (haltGrace), not the 10 s
// stopGrace, and an explicit grace still wins.
func TestStopGraceCoversDrainage(t *testing.T) {
	s := &Server{}
	if got := s.stopGrace(); got != stopGrace {
		t.Errorf("stopGrace without GOCOVERDIR = %s, want %s", got, stopGrace)
	}
	s.coverDir = t.TempDir()
	if got := s.stopGrace(); got != haltGrace {
		t.Errorf("stopGrace with GOCOVERDIR = %s, want %s", got, haltGrace)
	}
	s.coverGrace = time.Second
	if got := s.stopGrace(); got != time.Second {
		t.Errorf("stopGrace with covered grace = %s, want %s", got, time.Second)
	}
	s.grace = 2 * time.Second
	if got := s.stopGrace(); got != 2*time.Second {
		t.Errorf("stopGrace with explicit grace = %s, want %s", got, 2*time.Second)
	}
}

// Stop consumes the covered grace: a covered server that ignores SIGTERM is
// killed after the shortened haltGrace, not after the 10 s stopGrace.
func TestStopUsesCoveredGrace(t *testing.T) {
	cover := t.TempDir()
	t.Setenv("GOCOVERDIR", cover)
	t.Setenv(CoverageEnv, "1")
	addr := readyAPI(t)
	s := fakeDfs(t, `trap '' TERM
sleep 1000 &
echo "node: listening api=`+addr+`"
wait
`)
	s.coverGrace = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_ = s.run(ctx)
	start := time.Now()
	err := s.Stop()
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "did not stop cleanly") {
		t.Fatalf("Stop of a covered dfs ignoring SIGTERM: %v, want it killed and reported", err)
	}
	// The bounded wait is the assertion: stopGrace is 10 s, so passing 5 s
	// means Stop used the shortened covered grace.
	if elapsed > 5*time.Second {
		t.Fatalf("Stop took %s; covered server did not use haltGrace instead of stopGrace", elapsed)
	}
}

// verifyCoverage requires a counter file for this server's pid in dt's
// covered GOCOVERDIR, so a killed or init-only process cannot stand in for a
// server's counters.
func TestVerifyCoverageCounters(t *testing.T) {
	dir := t.TempDir()
	log, err := os.Create(filepath.Join(dir, "dfs.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	s := &Server{coverDir: dir, log: log}
	if err := s.verifyCoverage(123); err == nil || !strings.Contains(err.Error(), "pid 123") {
		t.Fatalf("empty GOCOVERDIR: %v, want pid named", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "covmeta.abc"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.verifyCoverage(123); err == nil || !strings.Contains(err.Error(), "pid 123") {
		t.Fatalf("meta without counters: %v, want pid named", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "covcounters.abc.456.1"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.verifyCoverage(123); err == nil {
		t.Fatal("counter for another pid satisfied pid 123")
	}
	if err := os.WriteFile(filepath.Join(dir, "covcounters.abc.123.2"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.verifyCoverage(123); err != nil {
		t.Fatalf("matching counter: %v, want nil", err)
	}
}

// run records GOCOVERDIR from the server's environment, and Stop validates
// the server's pid counters after a clean exit.
func TestRunRecordsCoverDirAndStopChecksCounters(t *testing.T) {
	cover := t.TempDir()
	t.Setenv("GOCOVERDIR", cover)
	t.Setenv(CoverageEnv, "1")
	addr := readyAPI(t)
	s := fakeDfs(t, `trap 'echo covmeta > "$GOCOVERDIR/covmeta.x"; echo counters > "$GOCOVERDIR/covcounters.x.$$.1"; exit 0' TERM
echo "node: listening api=`+addr+`"
while :; do sleep 0.1; done
`)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_ = s.run(ctx)
	if s.coverDir != cover {
		t.Fatalf("coverDir = %q, want %q", s.coverDir, cover)
	}
	if _, err := os.Stat(filepath.Join(cover, StartMarkerPrefix+fmt.Sprintf("%d", s.cmd.Process.Pid))); err != nil {
		t.Fatalf("run wrote no marker for pid %d: %v", s.cmd.Process.Pid, err)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop with matching counters: %v", err)
	}
}

// A fixture started under go test -cover inherits GOCOVERDIR but not dt's
// signal; it must ignore the directory and use the plain stop grace.
func TestRunIgnoresInheritedCoverDirWithoutSignal(t *testing.T) {
	cover := t.TempDir()
	t.Setenv("GOCOVERDIR", cover)
	t.Setenv(CoverageEnv, "")
	addr := readyAPI(t)
	s := fakeDfs(t, `trap 'exit 0' TERM
echo "node: listening api=`+addr+`"
while :; do sleep 0.1; done
`)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_ = s.run(ctx)
	if s.coverDir != "" {
		t.Fatalf("coverDir = %q, want empty without %s", s.coverDir, CoverageEnv)
	}
	if entries, err := os.ReadDir(cover); err != nil {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Fatalf("marker written without %s: %v", CoverageEnv, entries)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// Stop and Halt fail when the covered server's pid wrote covmeta but no
// covcounters, so a killed or timed-out server cannot pass for a flushed one.
func TestStopAndHaltRequireCounters(t *testing.T) {
	for name, stop := range map[string]func(*Server) error{"Stop": (*Server).Stop, "Halt": (*Server).Halt} {
		t.Run(name, func(t *testing.T) {
			cover := t.TempDir()
			t.Setenv("GOCOVERDIR", cover)
			t.Setenv(CoverageEnv, "1")
			addr := readyAPI(t)
			s := fakeDfs(t, `trap 'echo covmeta > "$GOCOVERDIR/covmeta.x"; exit 0' TERM
echo "node: listening api=`+addr+`"
while :; do sleep 0.1; done
`)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			_ = s.run(ctx)
			if err := stop(s); err == nil || !strings.Contains(err.Error(), "no covcounters") {
				t.Fatalf("%s with meta but no counters: %v, want an error naming the missing counters", name, err)
			}
		})
	}
}

// env keeps a child off the user's own directories and away from a
// DITTOFS_ variable set for the developer's server: every home and profile
// directory points under the fixture's home, and the passphrase is the only
// DITTOFS_ variable left; a credential only dt's services read is withheld.
func TestEnvIsolates(t *testing.T) {
	for k, v := range map[string]string{
		"HOME": "/home/dev", "XDG_STATE_HOME": "/home/dev/.local/state", "XDG_CONFIG_HOME": "/home/dev/.config",
		"LOCALAPPDATA": `C:\\Users\\dev\\AppData\\Local`, "APPDATA": `C:\\Users\\dev\\AppData\\Roaming`,
		"USERPROFILE": `C:\\Users\\dev`, "DITTOFS_API_LISTEN": "0.0.0.0:80",
		"LOCALSTACK_AUTH_TOKEN": "withheld", "LOCALSTACK_API_KEY": "withheld",
	} {
		t.Setenv(k, v)
	}
	s := &Server{home: t.TempDir(), passphrase: "p"}
	got := map[string]string{}
	for _, kv := range s.env() {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := got[k]; dup {
			t.Errorf("env sets %s twice", k)
		}
		got[k] = v
	}
	for _, k := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		if v, ok := got[k]; !ok || !strings.HasPrefix(v, s.home) {
			t.Errorf("env's %s = %q, want it under the fixture's home %s", k, v, s.home)
		}
	}
	for k, v := range got {
		if strings.HasPrefix(k, "DITTOFS_") && k != "DITTOFS_ENCRYPTION_PASSPHRASE" {
			t.Errorf("env keeps %s=%s, want no DITTOFS_ variable but the passphrase", k, v)
		}
	}
	for _, k := range []string{"LOCALSTACK_AUTH_TOKEN", "LOCALSTACK_API_KEY"} {
		if v, ok := got[k]; ok {
			t.Errorf("env keeps %s=%s, want a service credential withheld from the server", k, v)
		}
	}
	if got["DITTOFS_ENCRYPTION_PASSPHRASE"] != "p" {
		t.Errorf("env's passphrase = %q, want p", got["DITTOFS_ENCRYPTION_PASSPHRASE"])
	}
}

// A fixture whose share squashes nobody grants everyone read-write on it,
// so root and anonymous, whom no record names, are admitted; one whose share
// squashes root, by default or by name, grants everyone read, so a squashed
// root can mount it. Catches a suite run as root refused at its mount.
func TestServerGrantsEveryone(t *testing.T) {
	bin := buildDfs(t)
	t.Setenv("DITTOFS_LOGGING_LEVEL", "error") // would hide the API's address from dt
	for squash, want := range map[string]string{"none": "read-write", "": "read", "root": "read"} {
		t.Run("squash "+cmp.Or(squash, "unset"), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			out := t.TempDir()
			var w strings.Builder
			s, err := Start(ctx, registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Squash: squash}, bin, out, &w)
			if err != nil {
				log, _ := os.ReadFile(filepath.Join(out, "dfs.log"))
				t.Fatalf("Start: %v\n%s\ndfs.log:\n%s", err, w.String(), log)
			}
			t.Cleanup(func() { _ = s.Stop() })
			got := ""
			for g, err := range s.client.Grants(s.shareIDs[strings.TrimPrefix(Share, "/")]).List(ctx, nil) {
				if err != nil {
					t.Fatalf("listing the grants on %s: %v", Share, err)
				}
				if g.ID == entity.Everyone.ID.String() {
					got = g.Spec.Access
				}
			}
			if got != want {
				t.Errorf("everyone's grant on %s: %q, want %q", Share, got, want)
			}
		})
	}
}

// dfs whose log can't be written, as on a full device, still runs past its
// long lines and stops on SIGTERM, and dt says its log is cut short. Catches
// a copyLog that stops reading at the first failed write, which leaves dfs
// blocked on its output.
func TestRunDrainsOutputPastAFailedLogWrite(t *testing.T) {
	addr := readyAPI(t)
	marker := filepath.Join(t.TempDir(), "marker")
	s := fakeDfs(t, `trap 'exit 0' TERM
echo "node: listening api=`+addr+`"
head -c 300000 /dev/zero | tr '\0' y; echo
touch '`+marker+`'
while :; do sleep 0.1; done
`)
	var out bytes.Buffer
	s.out = &out
	if err := s.log.Close(); err != nil { // every later write to it fails
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := s.run(ctx); s.api != "http://"+addr || err == nil || !strings.Contains(err.Error(), "signing in as admin") {
		t.Fatalf("run with the log closed: API %q, %v; want %s read and the sign-in refused, dfs running on", s.api, err, addr)
	}
	// The bounded wait is the assertion: a dfs blocked on its log never
	// writes the marker.
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("dfs never got past its long line with its log closed: nothing drains its output")
	}
	if err := s.Stop(); err != nil {
		t.Errorf("Stop: %v, want dfs stopped on SIGTERM with exit 0", err)
	}
	if !strings.Contains(out.String(), "dfs.log is cut short") {
		t.Errorf("dt's lines after a failed log write: %q, want one saying dfs.log is cut short", out.String())
	}
}

// Two directories under one parent are on one device, and a path that does
// not exist is on none.
func TestSameDevice(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, d := range []string{a, b} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if !sameDevice(a, b) {
		t.Errorf("sameDevice(%s, %s) = false, want true: both are under one directory", a, b)
	}
	if missing := filepath.Join(dir, "missing"); sameDevice(a, missing) {
		t.Errorf("sameDevice(%s, %s) = true, want false: the second does not exist", a, missing)
	}
}

// A failed write to dfs.log in one run is still reported after a later run
// writes its log cleanly, as after a Restart.
func TestLogFailureOutlivesACleanRun(t *testing.T) {
	dir := t.TempDir()
	closed, err := os.Create(filepath.Join(dir, "closed"))
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil { // every later write to it fails
		t.Fatal(err)
	}
	open, err := os.Create(filepath.Join(dir, "open"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = open.Close() })
	s := &Server{}
	for i, log := range []*os.File{closed, open} {
		s.log, s.cmd = log, exec.Command("true")
		if err := s.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if err := s.copyLog(strings.NewReader("a line\n"), nil); err != nil {
			t.Fatalf("run %d: copyLog: %v", i+1, err)
		}
	}
	if !errors.Is(s.logErr, os.ErrClosed) {
		t.Errorf("after a run whose log write failed and a clean run: logErr %v, want the first run's os.ErrClosed", s.logErr)
	}
}

// The NFSv3 procedures and statuses the tests drive.
const (
	nfs3Prog      = 100003
	nfs3Vers      = 3
	nfs3Lookup    = 3
	nfs3Create    = 8
	nfs3Write     = 7
	nfs3OK        = 0
	nfs3NoEnt     = 2
	mount3Prog    = 100005
	mount3Vers    = 3
	mount3MNT     = 1
	writeUnstable = 0
)

// A fixture's Start returns only once the node answers ready, and a node
// answers ready only once its journal can take a write: a write through the
// node's NFS adapter is then not refused for want of a spare.
func TestServerReadyJournalTakesWrite(t *testing.T) {
	bin := buildDfs(t)
	t.Setenv("DITTOFS_LOGGING_LEVEL", "error") // would hide the API's address from dt
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	out := t.TempDir()
	var w strings.Builder
	s, err := Start(ctx, registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Squash: "none"}, bin, out, &w)
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(out, "dfs.log"))
		t.Fatalf("Start: %v\n%s\ndfs.log:\n%s", err, w.String(), log)
	}
	t.Cleanup(func() { _ = s.Stop() })
	if status := writeThroughServer(t, s); status != nfs3OK {
		t.Errorf("a WRITE through the started server answered NFS3 status %d, want OK (0): the journal refused it for want of a spare", status)
	}
}

// writeThroughServer creates a file in the fixture's share and writes one
// byte to it over NFSv3, and returns the WRITE's status.
func writeThroughServer(t *testing.T, s *Server) uint32 {
	t.Helper()
	c := dialNFS(t, s)
	// The share squashes nobody, so root keeps root and may create at its
	// root, which a new share leaves owned by root and not world-writable.
	cred := nfsclient.AuthSys(0, 0)
	fh, _ := createOverNFS(t, c, cred, mountRoot(t, c, cred, Share), "spares-write")
	return writeOverNFS(t, c, cred, fh)
}

// dialNFS connects to the fixture's NFS adapter, until the test ends.
func dialNFS(t *testing.T, s *Server) *nfsclient.Client {
	t.Helper()
	vals := s.Placeholders()
	addr, err := netip.ParseAddrPort(net.JoinHostPort(vals["server"], vals["nfs-port"]))
	if err != nil {
		t.Fatalf("the NFS address: %v", err)
	}
	c, err := nfsclient.Dial(t.Context(), addr)
	if err != nil {
		t.Fatalf("dialling the NFS adapter: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// writeOverNFS writes one byte to the file fh over NFSv3, as cred, and
// returns the WRITE's status.
func writeOverNFS(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, fh []byte) uint32 {
	t.Helper()
	var w nfswire.Writer
	w.Opaque(fh)
	w.Uint64(0)
	w.Uint32(1)
	w.Uint32(writeUnstable)
	w.Opaque([]byte("x"))
	reply, err := c.Do(t.Context(), nfsclient.Call{Prog: nfs3Prog, Vers: nfs3Vers, Proc: nfs3Write, Cred: cred, Args: w.Bytes()})
	if err != nil {
		t.Fatalf("WRITE: %v", err)
	}
	if reply.Denied || reply.Stat != 0 {
		t.Fatalf("WRITE: denied=%v accept stat=%d", reply.Denied, reply.Stat)
	}
	r := nfswire.NewReader(reply.Body)
	status, err := r.Uint32()
	if err != nil {
		t.Fatalf("reading the WRITE's status: %v", err)
	}
	return status
}

// lookupOverNFS looks name up in the directory dir over NFSv3, as cred, and
// returns the LOOKUP's status.
func lookupOverNFS(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, dir []byte, name string) uint32 {
	t.Helper()
	var w nfswire.Writer
	w.Opaque(dir)
	w.String(name)
	reply, err := c.Do(t.Context(), nfsclient.Call{Prog: nfs3Prog, Vers: nfs3Vers, Proc: nfs3Lookup, Cred: cred, Args: w.Bytes()})
	if err != nil {
		t.Fatalf("LOOKUP %s: %v", name, err)
	}
	if reply.Denied || reply.Stat != 0 {
		t.Fatalf("LOOKUP %s: denied=%v accept stat=%d", name, reply.Denied, reply.Stat)
	}
	status, err := nfswire.NewReader(reply.Body).Uint32()
	if err != nil {
		t.Fatalf("reading LOOKUP %s's status: %v", name, err)
	}
	return status
}

// mountRoot returns the file handle MOUNT gives path.
func mountRoot(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, path string) []byte {
	t.Helper()
	var w nfswire.Writer
	w.String(path)
	reply, err := c.Do(t.Context(), nfsclient.Call{Prog: mount3Prog, Vers: mount3Vers, Proc: mount3MNT, Cred: cred, Args: w.Bytes()})
	if err != nil {
		t.Fatalf("MOUNT %s: %v", path, err)
	}
	if reply.Denied || reply.Stat != 0 {
		t.Fatalf("MOUNT %s: denied=%v accept stat=%d", path, reply.Denied, reply.Stat)
	}
	r := nfswire.NewReader(reply.Body)
	status, err := r.Uint32()
	if err != nil {
		t.Fatalf("reading MOUNT %s's status: %v", path, err)
	}
	if status != 0 {
		t.Fatalf("MOUNT %s: status %d, want 0", path, status)
	}
	fh, err := r.Opaque()
	if err != nil {
		t.Fatalf("reading MOUNT %s's handle: %v", path, err)
	}
	return fh
}

// createOverNFS creates name in dir over NFSv3 and returns the new file's
// handle and the gid its attributes carry.
func createOverNFS(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, dir []byte, name string) ([]byte, uint32) {
	t.Helper()
	var w nfswire.Writer
	w.Opaque(dir)
	w.String(name)
	w.Uint32(0) // UNCHECKED
	w.Uint32(1) // set the mode
	w.Uint32(0o644)
	w.Uint32(0) // no owner
	w.Uint32(0) // no group
	w.Uint32(0) // no size
	w.Uint32(0) // no access time
	w.Uint32(0) // no modification time
	reply, err := c.Do(t.Context(), nfsclient.Call{Prog: nfs3Prog, Vers: nfs3Vers, Proc: nfs3Create, Cred: cred, Args: w.Bytes()})
	if err != nil {
		t.Fatalf("CREATE %s: %v", name, err)
	}
	if reply.Denied || reply.Stat != 0 {
		t.Fatalf("CREATE %s: denied=%v accept stat=%d", name, reply.Denied, reply.Stat)
	}
	r := nfswire.NewReader(reply.Body)
	status, err := r.Uint32()
	if err != nil {
		t.Fatalf("reading CREATE %s's status: %v", name, err)
	}
	if status != nfs3OK {
		t.Fatalf("CREATE %s: status %d, want 0", name, status)
	}
	follows, err := r.Uint32()
	if err != nil {
		t.Fatalf("reading CREATE %s's handle flag: %v", name, err)
	}
	if follows == 0 {
		t.Fatalf("CREATE %s: the reply carries no handle", name)
	}
	fh, err := r.Opaque()
	if err != nil {
		t.Fatalf("reading CREATE %s's handle: %v", name, err)
	}
	// post_op_attr: attributes_follow, then fattr3's type, mode, nlink, uid
	// and gid.
	const attrFollows, attrGID = 0, 5
	var attr [attrGID + 1]uint32
	for i := range attr {
		if attr[i], err = r.Uint32(); err != nil {
			t.Fatalf("reading CREATE %s's attributes: %v", name, err)
		}
	}
	if attr[attrFollows] == 0 {
		t.Fatalf("CREATE %s: the reply carries no attributes", name)
	}
	return fh, attr[attrGID]
}

// A fixture with the user self holds a group for dt's own gid, so a file
// self creates over AUTH_SYS carries that gid, as a suite run as self
// expects, rather than the anonymous one a gid no group holds falls back to.
func TestServerSelfCreatesWithItsGID(t *testing.T) {
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	if uid == 0 || gid == 0 {
		t.Skip("the fixture user self needs an ordinary user's uid and gid; run the test as one")
	}
	bin := buildDfs(t)
	t.Setenv("DITTOFS_LOGGING_LEVEL", "error") // would hide the API's address from dt
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	out := t.TempDir()
	var w strings.Builder
	s, err := Start(ctx, registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Users: []string{"self"}}, bin, out, &w)
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(out, "dfs.log"))
		t.Fatalf("Start: %v\n%s\ndfs.log:\n%s", err, w.String(), log)
	}
	t.Cleanup(func() { _ = s.Stop() })
	c := dialNFS(t, s)
	cred := nfsclient.AuthSys(uid, gid)
	if _, got := createOverNFS(t, c, cred, mountRoot(t, c, cred, Share), "self-gid"); got != gid {
		t.Errorf("a file self created over AUTH_SYS with gid %d carries gid %d, want %d", gid, got, gid)
	}
}

// A fixture's groups each hold a record, so a file created over AUTH_SYS
// claiming one of them as its primary gid carries that gid, as pjdfstest's
// callers expect, rather than the owner's a gid no group holds falls back to.
// Root creates it, as pjdfstest's setup does, since a share's root admits no
// other caller of a fixture without self.
func TestServerGroupsHoldTheirGIDs(t *testing.T) {
	const gid = 65533 // a gid pjdfstest's callers claim
	bin := buildDfs(t)
	t.Setenv("DITTOFS_LOGGING_LEVEL", "error") // would hide the API's address from dt
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	out := t.TempDir()
	var w strings.Builder
	f := registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Squash: "none", Groups: []string{fmt.Sprint(gid)}}
	s, err := Start(ctx, f, bin, out, &w)
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(out, "dfs.log"))
		t.Fatalf("Start: %v\n%s\ndfs.log:\n%s", err, w.String(), log)
	}
	t.Cleanup(func() { _ = s.Stop() })
	c := dialNFS(t, s)
	cred := nfsclient.AuthSys(0, gid)
	if _, got := createOverNFS(t, c, cred, mountRoot(t, c, cred, Share), "group-gid"); got != gid {
		t.Errorf("a file root created over AUTH_SYS with gid %d carries gid %d, want %d", gid, got, gid)
	}
}

// SetSquash changes the fixture share's export-policy squash mode and the
// change is readable back through the API.
func TestServerSetSquash(t *testing.T) {
	bin := buildDfs(t)
	t.Setenv("DITTOFS_LOGGING_LEVEL", "error")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	out := t.TempDir()
	var w strings.Builder
	s, err := Start(ctx, registry.Fixture{Profile: "memory", NFS: registry.NFS{Version: "export"}, Squash: "none"}, bin, out, &w)
	if err != nil {
		t.Fatalf("Start: %v\n%s", err, w.String())
	}
	t.Cleanup(func() { _ = s.Stop() })
	id := s.shareIDs[strings.TrimPrefix(Share, "/")]
	for _, mode := range []string{"root", "all", "none"} {
		if err := s.SetSquash(ctx, mode); err != nil {
			t.Fatalf("SetSquash(%s): %v", mode, err)
		}
		cur, err := s.client.ExportPolicies().Get(ctx, id)
		if err != nil {
			t.Fatalf("reading policy after %s: %v", mode, err)
		}
		if cur.Spec.Squash != mode {
			t.Errorf("squash = %q, want %q", cur.Spec.Squash, mode)
		}
	}
}
