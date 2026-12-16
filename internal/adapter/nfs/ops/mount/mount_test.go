package mount

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// golden reads one of the wire package's golden files, hex with # comments.
func golden(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("../../wire/testdata/golden/" + name + ".hex")
	if err != nil {
		t.Fatal(err)
	}
	var digits strings.Builder
	for line := range strings.SplitSeq(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatalf("golden %s: %v", name, err)
	}
	return b
}

// replyHead is an accepted reply's header with an AUTH_NONE verifier: xid,
// REPLY, MSG_ACCEPTED, the verifier's flavour and length, SUCCESS (RFC 5531
// section 9); a reply file's result follows it.
const replyHead = 24

// callArgs is a golden call's arguments: past its record mark, if it carries
// a last fragment's mark whose length is the rest of the file, and its header.
func callArgs(t testing.TB, name string) []byte {
	t.Helper()
	b := golden(t, name)
	if binary.BigEndian.Uint32(b) == 1<<31|uint32(len(b)-4) {
		b = b[4:]
	}
	c, err := wire.ParseCall(b)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return c.Args()
}

// words is each word big-endian.
func words(ws ...uint32) []byte {
	var b []byte
	for _, w := range ws {
		b = binary.BigEndian.AppendUint32(b, w)
	}
	return b
}

// opaque is XDR's variable-length opaque: its length, its bytes and their
// padding to four (RFC 4506 section 4.10).
func opaque(body []byte) []byte {
	return append(append(words(uint32(len(body))), body...), make([]byte, (4-len(body)%4)%4)...)
}

// mountRequest is a MOUNT request as the route builds MNT's and EXPORT's: the
// administrator's call stating MountCaps, HostCall among them.
func mountRequest(rn *adaptertest.Runner) *core.Request {
	c := rn.Mem.Admin()
	c.Caps = vfs.MountCaps
	return &core.Request{Call: c, Version: wire.VersMount3}
}

// path is a MNT or UMNT argument naming p.
func path(t testing.TB, p string) []byte {
	t.Helper()
	var out resources.Buf
	if err := (&mntArgs{Path: p}).EncodeWire(wire.VersMount3, &out); err != nil {
		t.Fatal(err)
	}
	return out.B
}

// mountsAt moves the fixture share to the path p.
func mountsAt(t *testing.T, rn *adaptertest.Runner, p string) {
	t.Helper()
	sh := rn.Mem.Store.Share
	sh.Path = p
	if _, err := rn.Mem.Store.Store.ControlPlane().PutShare(t.Context(), sh, 1); err != nil {
		t.Fatal(err)
	}
}

// addShare stores share n, a copy of the fixture share under its own ID and
// root, named name and mounted at p, granted to the administrator as the fixture
// share is. The adapters' tests may not import the store's entity types, so
// the share and the grant are copied, as adaptertest.OtherUser copies a user.
func addShare(t *testing.T, rn *adaptertest.Runner, n uint32, name, p string) {
	t.Helper()
	ctx, cp := t.Context(), rn.Mem.Store.Store.ControlPlane()
	fixture, _, err := cp.Share(ctx, rn.Mem.Store.Share.ID)
	if err != nil {
		t.Fatal(err)
	}
	g, found, err := cp.ShareGrant(ctx, fixture.ID, rn.Mem.Store.Admin.Principal)
	if err != nil || !found {
		t.Fatalf("the administrator's grant on the fixture share: %v, found %v", err, found)
	}
	sh := fixture
	binary.BigEndian.PutUint32(sh.ID[12:], binary.BigEndian.Uint32(sh.ID[12:])^(n+1))
	binary.BigEndian.PutUint32(sh.Root[12:], binary.BigEndian.Uint32(sh.Root[12:])^(n+1))
	sh.Name, sh.Path, sh.Generation, sh.Tag, sh.Namespaces = name, p, 0, 0, sh.Namespaces[len(sh.Namespaces)-1:]
	if _, err := cp.PutShare(ctx, sh, 0); err != nil {
		t.Fatal(err)
	}
	g.Share = sh.ID
	if _, err := cp.SetGrant(ctx, g, 0); err != nil {
		t.Fatal(err)
	}
}

// Each procedure answers its golden reply's result, its handle the share's
// root where knfsd's was its own, at the RPC layer what a client reads past
// the reply header: MNT knfsd's captured status, handle and AUTH_SYS alone on
// every flavour a share admits by its number; UMNT and UMNTALL nothing; DUMP the empty list;
// EXPORT knfsd's captured list of the share's path but for its groups, which
// admission's client rules replace. None makes a mutating call.
func TestEachProcedureAgainstItsReply(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	tab := Table(&Handlers{VFS: rn.Rec})
	knfsd := "/tmp/nfs-record.eBoWaz/export" // the path knfsd's capture exported
	mountsAt(t, rn, knfsd)

	mntReply := golden(t, "knfsd-nfs3-nfs3-mount-mnt-reply")[replyHead:]
	// knfsd's: MNT3_OK, its 8-byte handle, then its one flavour, AUTH_SYS;
	// the share here admits every flavour by default: AUTH_SYS, the
	// Kerberos pseudo-flavours by service, strongest first, 390005, 390004
	// and 390003 (RFC 2623 section 2.2), and AUTH_NONE.
	if !bytes.Equal(mntReply[:8], words(wire.MNT3OK, 8)) || !bytes.Equal(mntReply[16:], words(1, wire.AuthSys)) {
		t.Fatalf("knfsd's MNT reply is not MNT3_OK, an 8-byte handle and AUTH_SYS: %x", mntReply)
	}
	exportReply := golden(t, "knfsd-nfs3-nfs3-mount-export-reply")[replyHead:]
	// knfsd's: TRUE, its path, then a group list of "127.0.0.1" the server
	// sends none of: TRUE and the name, 16 bytes cut out.
	group := slices.Concat(words(1), opaque([]byte("127.0.0.1")))
	at := 4 + len(opaque([]byte(knfsd)))
	if !bytes.Equal(exportReply[at:at+len(group)], group) {
		t.Fatalf("knfsd's EXPORT reply holds no group 127.0.0.1 at %d: %x", at, exportReply)
	}

	for _, c := range []struct {
		name string
		code uint32
		args []byte
		want []byte
	}{
		{"MNT", procMnt, callArgs(t, "knfsd-nfs3-nfs3-mount-mnt-call"),
			slices.Concat(mntReply[:4], opaque(rn.Mem.Store.Root), words(5, wire.AuthSys, 390005, 390004, 390003, wire.AuthNone))},
		{"UMNT", procUmnt, callArgs(t, "knfsd-nfs3-nfs3-mount-umnt-call"), golden(t, "knfsd-nfs3-nfs3-mount-umnt-reply")[replyHead:]},
		{"UMNTALL", procUmntAll, callArgs(t, "rfc-mount-umntall-call"), golden(t, "rfc-mount-umntall-reply")[replyHead:]},
		{"DUMP", procDump, callArgs(t, "rfc-mount-dump-call"), golden(t, "rfc-mount-dump-reply")[replyHead:]},
		{"EXPORT", procExport, callArgs(t, "knfsd-nfs3-nfs3-mount-export-call"),
			slices.Concat(exportReply[:at], exportReply[at+len(group):])},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := nfsharness.Row(t, rn, tab, wire.ProgMount, c.code, mountRequest(rn), c.args, adaptertest.Expect{})
			if !bytes.Equal(got, c.want) {
				t.Errorf("%s answered %x, want %x", c.name, got, c.want)
			}
		})
	}
}

// Every flavour a share may name has its RPC number, written from RFC 5531
// Appendix A and RFC 2623 section 2.2, but NTLM, which has none and is left
// out, so no flavour is answered by a default.
func TestFlavorNumbers(t *testing.T) {
	for _, c := range []struct {
		f    vfs.AuthFlavor
		want []uint32
	}{
		{vfs.FlavorNone, []uint32{0}},
		{vfs.FlavorSys, []uint32{1}},
		{vfs.FlavorKrb5, []uint32{390003}},
		{vfs.FlavorKrb5i, []uint32{390004}},
		{vfs.FlavorKrb5p, []uint32{390005}},
		{vfs.FlavorNTLM, []uint32{}},
	} {
		if got := flavorNumbers([]vfs.AuthFlavor{c.f}); !slices.Equal(got, c.want) {
			t.Errorf("flavour %d is answered %v, want %v", c.f, got, c.want)
		}
	}
}

// MNT matches a share's path as sent, as RFC 17 section 3.0 matches it, so
// until the service cleans a path, every other spelling of it finds nothing,
// an empty or "." component past it refused; an unknown path, the empty
// path, which names no share and never the pseudo-root, and the path of a
// share being removed find nothing too, the last answered ErrStale; each is
// MNT3ERR_ACCES, as knfsd answers a path it does not export (RFC 21 sections
// 6.3 and 11.5).
func TestMntPathSpellings(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	tab := Table(&Handlers{VFS: rn.Rec})
	ok := slices.Concat(words(wire.MNT3OK), opaque(rn.Mem.Store.Root))
	for _, c := range []struct {
		path string
		want uint32
	}{
		{"/data", wire.MNT3OK},
		{"/data/", wire.MNT3ErrAcces},
		{"//data", wire.MNT3ErrAcces},
		{"/data/.", wire.MNT3ErrAcces},
		{"/nope", wire.MNT3ErrAcces},
		{"", wire.MNT3ErrAcces},
	} {
		got := nfsharness.Row(t, rn, tab, wire.ProgMount, procMnt, mountRequest(rn), path(t, c.path), adaptertest.Expect{})
		if s := binary.BigEndian.Uint32(got); s != c.want || s == wire.MNT3OK && !bytes.HasPrefix(got, ok) || s != wire.MNT3OK && len(got) != 4 {
			t.Errorf("MNT of %q answered %x, want status %d", c.path, got, c.want)
		}
	}

	// Snapshot disposition 0 refuses a share holding snapshots, which this
	// one does not.
	// A share being removed or retired is ErrStale to Root.
	rn.Faults.Fail(vfs.OpRoot, vfs.ErrStale)
	if got := nfsharness.Row(t, rn, tab, wire.ProgMount, procMnt, mountRequest(rn), path(t, "/data"), adaptertest.Expect{}); !bytes.Equal(got, words(wire.MNT3ErrAcces)) {
		t.Errorf("MNT of a share Root answers ErrStale answered %x, want MNT3ERR_ACCES alone", got)
	}
	if err := rn.Mem.Store.Store.ControlPlane().DeleteShare(t.Context(), rn.Mem.Store.Share.ID, 0, 1); err != nil {
		t.Fatal(err)
	}
	if got := nfsharness.Row(t, rn, tab, wire.ProgMount, procMnt, mountRequest(rn), path(t, "/data"), adaptertest.Expect{}); !bytes.Equal(got, words(wire.MNT3ErrAcces)) {
		t.Errorf("MNT of a removed share answered %x, want MNT3ERR_ACCES alone", got)
	}
}

// A dirpath of MNTPATHLEN, 1024 bytes, decodes and reaches Root; one of 1025
// is GARBAGE_ARGS, never decoded (RFC 1813 Appendix I).
func TestMntPathCap(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	tab := Table(&Handlers{VFS: rn.Rec})
	long := "/" + strings.Repeat("a", 1023)
	if got := nfsharness.Row(t, rn, tab, wire.ProgMount, procMnt, mountRequest(rn), path(t, long), adaptertest.Expect{}); !bytes.Equal(got, words(wire.MNT3ErrAcces)) {
		t.Errorf("MNT of a 1024-byte path answered %x, want MNT3ERR_ACCES from Root", got)
	}
	over := opaque([]byte(long + "a"))
	if rep := rn.Run(t, tab, procMnt, mountRequest(rn), over, adaptertest.Expect{}); rep.Status != core.Status(wire.StatusAccept|wire.AcceptGarbageArgs) {
		t.Errorf("MNT of a 1025-byte path answered %#x, want GARBAGE_ARGS", uint32(rep.Status))
	}
}

// cutLog is a log handler keeping each record's message and attributes.
type cutLog struct{ lines *[]string }

func (cutLog) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (l cutLog) Handle(_ context.Context, r slog.Record) error {
	line := r.Message
	r.Attrs(func(a slog.Attr) bool { line += " " + a.String(); return true })
	*l.lines = append(*l.lines, line)
	return nil
}
func (l cutLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l cutLog) WithGroup(string) slog.Handler      { return l }

// RFC 21 section 13's row, "EXPORT past the bound": with 10,000 shares the
// caller may see, EXPORT answers the byte-order prefix of whole entries that
// fits 64 KiB, with no error; the cut is logged once a minute with the number
// left out; and a share left out still mounts by path.
func TestExportPastTheBound(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	var lines []string
	now := time.Unix(0, 0)
	tab := Table(&Handlers{VFS: rn.Rec, Log: slog.New(cutLog{&lines}), Now: func() time.Time { return now }})
	const shares = 10000
	// The fixture share sorts last, so it is left out, and holds a root a
	// MNT of it reaches.
	mountsAt(t, rn, "/zzzzz")
	paths := []string{"/zzzzz"}
	for i := range uint32(shares - 1) {
		// Created out of byte order, and named in the reverse of it, so a
		// list in the order of creation or of names is not sorted by path.
		k := (i * 7919) % (shares - 1)
		p := fmt.Sprintf("/s%05d", k)
		addShare(t, rn, i, fmt.Sprintf("n%05d", shares-k), p)
		paths = append(paths, p)
	}
	slices.Sort(paths)

	export := func() []string {
		got := nfsharness.Row(t, rn, tab, wire.ProgMount, procExport, mountRequest(rn), nil, adaptertest.Expect{})
		if len(got) > 64<<10 {
			t.Errorf("EXPORT answered %d bytes, past 64 KiB", len(got))
		}
		var e exports
		if n, err := e.DecodeWire(got, wire.VersMount3); err != nil || n != len(got) {
			t.Fatalf("EXPORT's reply does not decode whole: %d of %d bytes, %v", n, len(got), err)
		}
		var dirs []string
		for _, node := range e.Nodes {
			if len(node.Groups) != 0 {
				t.Errorf("%s lists groups %v, want none", node.Dir, node.Groups)
			}
			dirs = append(dirs, node.Dir)
		}
		// One more entry, 20 bytes for a 7-byte path, would not have fit.
		if size := 4 + 20*len(dirs); size+20 <= 64<<10 {
			t.Errorf("EXPORT listed %d entries in %d bytes, where another fits 64 KiB", len(dirs), size)
		}
		return dirs
	}
	dirs := export()
	if !slices.Equal(dirs, paths[:len(dirs)]) {
		t.Errorf("EXPORT listed %d paths, not the byte-order prefix of the %d shares", len(dirs), shares)
	}
	if want := []string{fmt.Sprintf(`EXPORT's list cut to fit its 64 KiB reply left_out=%d`, shares-len(dirs))}; !slices.Equal(lines, want) {
		t.Errorf("logged %q, want %q", lines, want)
	}

	export()
	now = now.Add(time.Minute - 1)
	export()
	if len(lines) != 1 {
		t.Errorf("logged %d lines within the minute, want the one", len(lines))
	}
	now = now.Add(1)
	export()
	if len(lines) != 2 {
		t.Errorf("logged %d lines a minute after the first, want a second", len(lines))
	}

	last := paths[len(paths)-1]
	got := nfsharness.Row(t, rn, tab, wire.ProgMount, procMnt, mountRequest(rn), path(t, last), adaptertest.Expect{})
	if binary.BigEndian.Uint32(got) != wire.MNT3OK {
		t.Errorf("MNT of %s, left out of EXPORT, answered %x, want MNT3_OK", last, got)
	}
}

// RFC 21 section 6.3's EXPORT lists each share's client rules as its groups:
// a subnet as its network, a single host as its address, and no rule as no
// group, which a client reads as everyone. Catches a share whose rules refuse
// a client listed as though everyone may mount it.
func TestExportListsTheSharesClientRules(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	tab := Table(&Handlers{VFS: rn.Rec})
	mountsAt(t, rn, "/clients")
	rn.Mem.Admit(t, rn.Mem.Store.Share.ID, memory.Policy{Clients: []netip.Prefix{
		// Stored unmasked, as an operator may write it: the group names the
		// network it matches, never 10.51.0.7/24.
		netip.MustParsePrefix("10.51.0.7/24"),
		netip.MustParsePrefix("127.0.0.1/32"),
	}})

	got := nfsharness.Row(t, rn, tab, wire.ProgMount, procExport, mountRequest(rn), nil, adaptertest.Expect{})
	var e exports
	if n, err := e.DecodeWire(got, wire.VersMount3); err != nil || n != len(got) {
		t.Fatalf("EXPORT's reply does not decode whole: %d of %d bytes, %v", n, len(got), err)
	}
	if len(e.Nodes) != 1 {
		t.Fatalf("EXPORT listed %d entries, want 1", len(e.Nodes))
	}
	var names []string
	for _, g := range e.Nodes[0].Groups {
		names = append(names, g.Name)
	}
	want := []string{"10.51.0.0/24", "127.0.0.1"}
	if !slices.Equal(names, want) {
		t.Errorf("EXPORT's groups are %v, want %v", names, want)
	}
}
