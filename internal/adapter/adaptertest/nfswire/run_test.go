package nfswire

import (
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/nfs"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

var (
	allVersions = settings.VersionRange{Min: "3", Max: "4.2"}
	only4       = settings.VersionRange{Min: "4.0", Max: "4.2"}
)

// nfsSettings is the settings serving versions, on 127.0.0.1 at a port the
// system picks: the loopback server every runner test starts.
func nfsSettings(versions settings.VersionRange) settings.NFS {
	s := settings.DefaultNFS()
	s.Versions = versions
	s.Port = 0
	s.Addrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	return s
}

// serve starts the adapter over the filesystem over memory, real budgets and
// a registry of its own, its leak check armed before anything starts, with
// the share every call names at exportPath and the script's uid granted on
// it, and answers its NFS addresses.
func serve(t *testing.T, versions settings.VersionRange) netip.AddrPort {
	t.Helper()

	return serveWith(t, nfsSettings(versions))
}

// serveWith is serve under the settings s.
func serveWith(t *testing.T, s settings.NFS) netip.AddrPort {
	t.Helper()
	addr, _, _ := serveOver(t, s)

	return addr
}

// serveOver is serveWith answering the filesystem and the budgets too, for
// a test that adds to the share's tree, advances its clock or waits on a
// charge.
func serveOver(t *testing.T, s settings.NFS) (netip.AddrPort, *memory.Service, *resources.Budgets) {
	t.Helper()

	b := &resources.Budgets{
		Receive:    resources.NewWaitBudget("receive", 8<<20),
		Reply:      resources.NewWaitBudget("reply", 8<<20),
		Connection: resources.NewBudget("connection", 1<<20),
		Hold:       resources.NewBudget("hold", 1<<20),
		Conns:      resources.NewConnLimit(1024),
	}
	adaptertest.CheckLeaks(t, b)
	d := adapter.Deps{VFS: memory.New(t), Budgets: b, Metrics: metrics.New("test", "test")}

	mem := d.VFS.(*memory.Service)
	sh := mem.Store.Share
	sh.Path = exportPath
	cp := mem.Store.Store.ControlPlane()
	if _, err := cp.PutShare(t.Context(), sh, 1); err != nil {
		t.Fatal(err)
	}

	// The script's fixed uid needs a user whose AUTH_SYS claim resolves to
	// it, and a grant on the share: the fixture share's grant is copied to
	// it, never imported as a store entity, as the adapter's own tests copy
	// theirs.
	user := mem.AddUser(t, "nfswire", scriptUID)
	mem.AddGroup(t, "nfswire", scriptGID)
	g, found, err := cp.ShareGrant(t.Context(), sh.ID, mem.Store.Admin.Principal)
	if err != nil || !found {
		t.Fatalf("the administrator's grant on the fixture share: %v, found %v", err, found)
	}
	g.Principal = user
	if _, err := cp.SetGrant(t.Context(), g, 0); err != nil {
		t.Fatal(err)
	}

	// The recipe exports a tmpfs of mode 0777, root's: the share's root is
	// the same, so the script's uid makes its tree in it on both servers.
	root := vfs.Target{H: mem.Store.Root}
	chmod := vfs.AttrChange{Attrs: vfs.Attrs{}.WithMode(0o777)}
	if _, err := mem.SetAttr(t.Context(), mem.Admin(), root, chmod); err != nil {
		t.Fatal(err)
	}

	srv, err := nfs.New(d, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Stop(t.Context()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})

	return srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0], mem, b
}

// TestRunMountNullAgainstTheLoopbackServer runs the whole mount-null script
// against the server an adapter test starts, with the share the script names
// exported, and reads each MNT's status: the export answers MNT3_OK, 0, and
// the path nothing exports answers MNT3ERR_ACCES, 13 (RFC 1813 Appendix I). A
// reply refused at the RPC layer, or a share answered as it is not, fails the
// run instead of entering it as bytes.
func TestRunMountNullAgainstTheLoopbackServer(t *testing.T) {
	addr := serve(t, allVersions)

	steps, err := run(t.Context(), addr, addr, "mount-null")
	if err != nil {
		t.Fatal(err)
	}

	byName := map[string]step{}
	for _, s := range steps {
		byName[s.name] = s
	}
	for _, want := range []struct {
		name   string
		status uint32
	}{
		{"mount-mnt", 0},             // MNT3_OK: the share at /nfswire is exported
		{"mount-mnt-unexported", 13}, // MNT3ERR_ACCES: /nfswire-absent is not
	} {
		s, ok := byName[want.name]
		if !ok {
			t.Fatalf("no step named %q among %v", want.name, stepNames(steps))
		}
		status, err := NewReader(s.body).Uint32()
		if err != nil {
			t.Fatalf("%s: %v", want.name, err)
		}
		if status != want.status {
			t.Fatalf("%s answered status %d, want %d", want.name, status, want.status)
		}
	}
}

// TestMountNullSendsEachStepToItsProgram holds the script to the programs,
// versions and procedures it exists to send: a MOUNT NULL sent to the NFS
// program passes on an all-version server (and the kernel server too), since
// both answer procedure 0, so only the steps a run returns tell it apart.
// MOUNT and NFSv3 numbers from RFC 1813 Appendix I and section 2.1, NFSv4's
// from RFC 7531 Appendix A (NFS4_PROGRAM 100003, version 4) and NULL as
// procedure 0 (RFC 5531 section 9).
func TestMountNullSendsEachStepToItsProgram(t *testing.T) {
	addr := serve(t, allVersions)

	steps, err := run(t.Context(), addr, addr, "mount-null")
	if err != nil {
		t.Fatal(err)
	}

	want := []struct {
		name             string
		prog, vers, proc uint32
	}{
		{"nfs4-null", progNFS, 4, procNull},
		{"nfs3-null", progNFS, 3, procNull},
		{"mount-null", progMount, 3, procNull},
		{"mount-mnt", progMount, 3, procMnt},
		{"mount-mnt-unexported", progMount, 3, procMnt},
		{"mount-export", progMount, 3, procExport},
		{"mount-umnt", progMount, 3, procUmnt},
	}
	if len(steps) != len(want) {
		t.Fatalf("the run sent %d steps, want %d", len(steps), len(want))
	}
	for i, w := range want {
		s := steps[i]
		if s.name != w.name || s.prog != w.prog || s.vers != w.vers || s.proc != w.proc {
			t.Fatalf(
				"step %d is %q prog %d vers %d proc %d, want %q prog %d vers %d proc %d",
				i, s.name, s.prog, s.vers, s.proc, w.name, w.prog, w.vers, w.proc,
			)
		}
	}
}

// TestRunNamesTheNFSv3NullOnAnNFSv4OnlyServer runs the script against a
// server that serves NFSv4 alone: the NFSv3 NULL is answered PROG_MISMATCH
// with the versions the program serves, 4..4, and the run fails naming the
// step, so a reject read as success, or a step sent to the wrong version,
// both fail named.
func TestRunNamesTheNFSv3NullOnAnNFSv4OnlyServer(t *testing.T) {
	addr := serve(t, only4)

	_, err := run(t.Context(), addr, addr, "mount-null")
	if err == nil {
		t.Fatal("the run passed on a server that serves no NFSv3, want the nfs3-null step failing")
	}
	for _, want := range []string{"nfs3-null", "PROG_MISMATCH", "4..4"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the run's error %q leaves %q out", err, want)
		}
	}
}

// TestRunFailsOnAClosedPort dials an address nothing listens on: a run that
// cannot reach its target is a failure, never a skip.
func TestRunFailsOnAClosedPort(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().(*net.TCPAddr).AddrPort()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := run(t.Context(), addr, addr, "mount-null"); err == nil {
		t.Fatalf("the run passed against the closed %s, want an error naming it", addr)
	} else if !strings.Contains(err.Error(), addr.String()) {
		t.Fatalf("the run's error %q does not name %s", err, addr)
	}
}

// TestRunRefusesAnUnknownScript fails on a name no registered script has,
// before anything is dialed, so a misspelled name cannot run nothing and
// pass.
func TestRunRefusesAnUnknownScript(t *testing.T) {
	addr := netip.MustParseAddrPort("127.0.0.1:9")

	if _, err := run(t.Context(), addr, addr, "no-such"); err == nil {
		t.Fatal("the run passed on an unknown script, want an error naming it")
	} else if !strings.Contains(err.Error(), "no-such") {
		t.Fatalf("the run's error %q does not name the script", err)
	}
}

// stepNames is the names of steps, for a failure message.
func stepNames(steps []step) []string {
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = s.name
	}

	return names
}
