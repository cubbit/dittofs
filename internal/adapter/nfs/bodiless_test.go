package nfs

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// An RPC reply whose status is not an accepted SUCCESS ends at its header, so
// the scripted client, which fails on any byte after such a reply, decodes
// each below (RFC 5531 section 9).

// EXPORT whose ListShares fails with an error MOUNT's table does not map is
// answered a bare SYSTEM_ERR, and one refused for its flavour a bare
// AUTH_TOOWEAK, neither followed by EXPORT's empty list; a mapped error is
// answered SUCCESS and the empty list, EXPORT's result having no status to
// carry it (RFC 21 section 6.3).
func TestExportsRefusalsAtTheRPCLayerHaveNoBody(t *testing.T) {
	d := leakChecked(t)
	faults := vfstest.Faults(d.VFS)
	d.VFS = faults
	c := client(t, serve(t, d, nfsSettings(allVersions)).Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0])
	export := nfsclient.Call{Prog: progMount, Vers: 3, Proc: 5}

	for i, tc := range []struct {
		err  error
		want nfsclient.Reply
	}{
		{errors.New("an error no row names"), nfsclient.Reply{Stat: systemErr}},
		{vfs.ErrWrongSecurity, nfsclient.Reply{Denied: true, Stat: authTooWeak}},
		{vfs.ErrAccess, nfsclient.Reply{Body: words(0)}},
		{vfs.ErrNotFound, nfsclient.Reply{Body: words(0)}},
		{vfs.ErrIO, nfsclient.Reply{Body: words(0)}},
	} {
		faults.Fail(vfs.OpListShares, tc.err)
		expectReply(t, "EXPORT over "+tc.err.Error(), c, uint32(100+i), export, tc.want)
	}
}

// An NFSv3 SETATTR, whose result's fail arm is its wcc_data, sent over
// AUTH_SYS with the root handle of a share that requires a Kerberos ticket is
// rejected a bare AUTH_TOOWEAK, with no wcc_data after it (RFC 21 section 13,
// RFC 1813 section 3.3.2).
func TestSETATTRRefusedTooWeakHasNoBody(t *testing.T) {
	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	ctx, cp := t.Context(), mem.Store.Store.ControlPlane()
	sh := mem.Store.Share
	sh.Path = "/export"
	if _, err := cp.PutShare(ctx, sh, 1); err != nil {
		t.Fatal(err)
	}
	pol, err := cp.ExportPolicy(ctx, sh.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := pol.MinProof.UnmarshalText([]byte("ticket")); err != nil {
		t.Fatal(err)
	}
	if _, err := cp.PutExportPolicy(ctx, pol, pol.Version); err != nil {
		t.Fatal(err)
	}
	c := client(t, serve(t, d, nfsSettings(allVersions)).Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0])
	cred := nfsclient.AuthSys(100, 100)

	mnt, err := c.Do(within(t), nfsclient.Call{Prog: progMount, Vers: 3, Proc: 1, Cred: cred, Args: opaque([]byte(sh.Path))})
	if err != nil {
		t.Fatal(err)
	}
	b := mnt.Body
	if mnt.Denied || mnt.Stat != 0 || len(b) < 8 || binary.BigEndian.Uint32(b) != 0 || len(b) < 8+int(binary.BigEndian.Uint32(b[4:])) {
		t.Fatalf("MNT answered %+v, want an accepted MNT3_OK with the root's handle", mnt)
	}
	fh := b[8 : 8+binary.BigEndian.Uint32(b[4:])]

	// SETATTR3args: the handle, a sattr3 changing nothing, no guard.
	args := append(opaque(fh), words(0, 0, 0, 0, 0, 0, 0)...)
	expectReply(t, "SETATTR over AUTH_SYS", c, 200, nfsclient.Call{Prog: progNFS, Vers: 3, Proc: 2, Cred: cred, Args: args},
		nfsclient.Reply{Denied: true, Stat: authTooWeak})
}

// An NLM and an NSM row whose result has a fail arm of four bytes, failing
// with an error neither table maps, are answered a bare SYSTEM_ERR, the
// fault of both programs, with no fail arm after it (RFC 21 section 11.5).
func TestNLMAndNSMsFaultHasNoBody(t *testing.T) {
	const code = 22 // a code neither table holds a row at: NLM's NM_LOCK, which is never served
	d := leakChecked(t)
	h := handlers(d)
	ts := tables(d, h)
	probe := func(name string, table *core.OpTable, vers uint32) {
		if _, taken := table.Ops[code]; taken {
			t.Fatalf("%s's table holds a row at %d: pick a code no row holds", name, code)
		}
		row := core.Row[void, word](code, name+"_PROBE", core.NeedsNothing,
			func(context.Context, *core.Request, void) (word, error) {
				return word{}, errors.New("an error no row names")
			})
		row.Versions = core.Range{First: core.Version(vers), Last: core.Version(vers)}
		table.Ops[code] = row
	}
	probe("NLM", ts.NLM, 4)
	probe("NSM", ts.NSM, 1)

	srv, err := core.NewServer(d, nfsSettings(allVersions), core.Listener{
		Services: []string{"nfs", "mount", "nlm", "nsm"},
		Network:  "tcp",
		Protocol: protocol.New(ts, d.Budgets, h.Sessions, hostClock{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	start(t, srv)
	c := client(t, srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0])

	expectReply(t, "NLM's probe", c, 300, nfsclient.Call{Prog: progNLM, Vers: 4, Proc: code}, nfsclient.Reply{Stat: systemErr})
	expectReply(t, "NSM's probe", c, 301, nfsclient.Call{Prog: progNSM, Vers: 1, Proc: code}, nfsclient.Reply{Stat: systemErr})
}
