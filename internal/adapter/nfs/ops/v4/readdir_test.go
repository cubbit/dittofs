package v4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// READDIR's operation code and the status the other tests' files do not
// name, written from RFC 8881 sections 16.2 and 15.1.
const (
	codeReadDir     = 26
	statusBadCookie = 10003
)

// readdirCall is READDIR4args: cookie, cookieverf, a dircount and a maxcount
// both of maxcount, as the client in knfsd's capture sends them, and the
// attribute request naming attrs (RFC 8881 section 18.23.1).
func readdirCall(cookie, verf uint64, maxcount uint32, attrs ...int) []byte {
	return slices.Concat(hyper(cookie), hyper(verf), words(maxcount, maxcount), bitmap(attrs...))
}

// dirEntry is one entry of a READDIR reply as a client reads it: its cookie
// and name, its fattr4 as fattr's generated decoder, GETATTR's, reads it, the
// fattr4's bytes, and the bytes the whole entry took, its link among them.
type dirEntry struct {
	cookie uint64
	name   string
	attrs  fattr
	fattr4 []byte
	size   int
}

// dirReply is a READDIR result as a client reads it.
type dirReply struct {
	status  uint32
	verf    uint64
	entries []dirEntry
	eof     bool
}

// readDir reads a READDIR result at minor version v: its head, then
// READDIR4resok by hand from RFC 8881 section 18.23.2, each entry's fattr4
// through fattr's generated decoder, not the entry's own, so an entry whose
// attributes are not a fattr4 GETATTR's reader takes fails here.
func readDir(t testing.TB, b []byte, v core.Version) dirReply {
	t.Helper()
	if len(b) < 8 || binary.BigEndian.Uint32(b) != codeReadDir {
		t.Fatalf("the result %s is not READDIR's", short(b))
	}
	r := dirReply{status: binary.BigEndian.Uint32(b[4:])}
	b = b[8:]
	if r.status != statusOK {
		if len(b) != 0 {
			t.Fatalf("a failure carries %d bytes past its status", len(b))
		}
		return r
	}
	next := func(n int) []byte {
		t.Helper()
		if len(b) < n {
			t.Fatalf("the reply ends early")
		}
		p := b[:n]
		b = b[n:]
		return p
	}
	word := func() uint32 { return binary.BigEndian.Uint32(next(4)) }
	r.verf = binary.BigEndian.Uint64(next(8))
	for {
		before := len(b)
		if word() == 0 {
			break
		}
		e := dirEntry{cookie: binary.BigEndian.Uint64(next(8))}
		n := int(word())
		e.name = string(next((n + 3) &^ 3)[:n])
		k, err := e.attrs.DecodeWire(b, uint32(v))
		if err != nil || e.attrs.unserved {
			t.Fatalf("%s: its fattr4 %s does not decode as GETATTR's: %v, unserved %v", e.name, short(b), err, e.attrs.unserved)
		}
		e.fattr4 = bytes.Clone(next(k))
		e.size = before - len(b)
		r.entries = append(r.entries, e)
	}
	r.eof = word() == 1
	if len(b) != 0 {
		t.Fatalf("%d bytes past eof", len(b))
	}
	return r
}

// readdir runs READDIR of dir over args as c at minor version v and reads
// its result.
func readdir(t *testing.T, rn *adaptertest.Runner, c vfs.Call, v core.Version, dir vfs.Handle, args []byte) dirReply {
	t.Helper()
	in := newCompound(t, rn, c, v)
	in.state().Cur.FH = dir
	return readDir(t, in.do(codeReadDir, args), v)
}

// counted runs the member code over args as do does, outside the harness's
// judge, and answers beside its result how many calls of each of ops the
// request made: each call takes one of the holds armed on its method, each
// released before it is reached, and Disarm names the ones left (vfstest
// Faults).
func (c *compound) counted(code uint32, args []byte, ops ...vfs.Op) ([]byte, map[vfs.Op]int) {
	c.t.Helper()
	const most = 1 << 12
	for _, op := range ops {
		for range most {
			c.rn.Faults.Hold(op).Release()
		}
	}
	op := c.members.Ops[code]
	inv, _, err := op.Decode(args, c.r.Version)
	if err != nil {
		c.t.Fatalf("operation %d: its arguments: %v", code, err)
	}
	if err = inv.Resolve(c.r); err == nil {
		err = inv.Call(c.t.Context(), c.r)
	}
	var s core.Status
	if err != nil {
		s, _, _, _ = c.members.Errors.Map(err, op, c.r.Version)
	}
	var out resources.Buf
	if err := c.members.EncodeResult(&out, code, s, c.r.Version); err != nil {
		c.t.Fatal(err)
	}
	if err := inv.Encode(&out, c.r.Version); err != nil {
		c.t.Fatalf("operation %d: its reply: %v", code, err)
	}
	made := map[vfs.Op]int{}
	for _, op := range ops {
		made[op] = most
	}
	for _, op := range c.rn.Faults.Disarm() {
		made[op]--
	}
	return out.B, made
}

// numbered makes n files named f00000 on in dir as the administrator and
// answers each name's Number. It folds the directory's time deltas every 256
// creates, as the directory's primary does, so a create does not read every
// delta the ones before it left.
func numbered(t testing.TB, rn *adaptertest.Runner, dir vfs.Handle, n int) map[string]uint64 {
	t.Helper()
	ctx, admin := t.Context(), rn.Mem.Admin()
	d, err := rn.Mem.GetAttr(ctx, admin, dir)
	if err != nil {
		t.Fatal(err)
	}
	nums := map[string]uint64{}
	for i := range n {
		for more := i%256 == 255; more; {
			if more, _, err = rn.Mem.Store.Store.Namespace().FoldDirectory(ctx, d.Share, d.ID); err != nil {
				t.Fatalf("fold: %v", err)
			}
		}
		name := fmt.Sprintf("f%05d", i)
		made, err := rn.Mem.Create(ctx, admin, dir, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		nums[name] = made.File.Number
	}
	return nums
}

// cursors is each name of dir's listing and the cursor the service lists it
// at.
func cursors(t *testing.T, rn *adaptertest.Runner, dir vfs.Handle) map[string]uint64 {
	t.Helper()
	p := must[vfs.Page](t)(rn.Mem.ReadDir(t.Context(), rn.Mem.Admin(), dir, 0, 0, 0))
	at := map[string]uint64{}
	for _, e := range p.Entries {
		at[string(e.Name)] = uint64(e.Cursor)
	}
	return at
}

// A directory listed in pages, each resuming from the last cookie and the
// verifier the page before answered, a zero verifier on every other page,
// lists every entry once, each cookie the cursor the service lists it at,
// above 2 with its top bit clear, each fileid its Number, every page under
// the share's verifier, eof on the last page alone (RFC 21 section 7.2, RFC
// 8881 section 18.23).
func TestReaddirListsEveryEntryOnceAcrossPages(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	d := must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, rn.Mem.Store.Root, []byte("d"), vfs.CreateArgs{Kind: vfs.CreateDir}))
	nums := numbered(t, rn, d.Handle, 300)
	at := cursors(t, rn, d.Handle)
	verf := binary.BigEndian.Uint64(d.File.Share[:8]) ^ binary.BigEndian.Uint64(d.File.Share[8:])
	seen := map[string]bool{}
	var cookie, cverf uint64
	pages := 0
	for {
		r := readdir(t, rn, admin, 1, d.Handle, readdirCall(cookie, cverf, 1024, 20))
		pages++
		if r.status != statusOK || r.verf != verf {
			t.Fatalf("page %d: status %d, verifier %x; want NFS4_OK under the share's %x", pages, r.status, r.verf, verf)
		}
		for _, e := range r.entries {
			if seen[e.name] {
				t.Errorf("page %d lists %s again", pages, e.name)
			}
			seen[e.name] = true
			if e.cookie != at[e.name] || e.cookie <= 2 || e.cookie>>63 != 0 {
				t.Errorf("%s: cookie %#x, want its cursor %#x, above 2 with the top bit clear", e.name, e.cookie, at[e.name])
			}
			if e.attrs.Mask != maskOf(20) || e.attrs.Fileid != nums[e.name] {
				t.Errorf("%s: attributes %#x, fileid %d; want fileid alone, its Number %d", e.name, e.attrs.Mask, e.attrs.Fileid, nums[e.name])
			}
		}
		if r.eof {
			break
		}
		if len(r.entries) == 0 || pages > len(nums) {
			t.Fatalf("page %d lists %d entries and is not the end", pages, len(r.entries))
		}
		cookie, cverf = r.entries[len(r.entries)-1].cookie, r.verf
		if pages%2 == 0 {
			cverf = 0
		}
	}
	if len(seen) != len(nums) || pages < 3 {
		t.Errorf("%d pages listed %d entries, want every one of %d over several pages", pages, len(seen), len(nums))
	}
}

// A non-zero cookie beside another share's verifier is NFS4ERR_NOT_SAME,
// judged before any ReadDir; beside a zero verifier it resumes as beside the
// share's; cookie 0 beside another share's verifier lists from the start,
// under this share's (RFC 21 section 7.2).
func TestReaddirJudgesTheVerifier(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, root := rn.Mem.Admin(), rn.Mem.Store.Root
	numbered(t, rn, root, 5)
	other, _ := rn.Mem.AddShare(t, "other", "/other")
	otherVerf := binary.BigEndian.Uint64(other[:8]) ^ binary.BigEndian.Uint64(other[8:])
	all := readdir(t, rn, admin, 0, root, readdirCall(0, 0, 4096))
	if all.status != statusOK || len(all.entries) != 5 || all.verf == otherVerf {
		t.Fatalf("the listing is %d with %+v under %x, want the 5 files under this share's verifier", all.status, all.entries, all.verf)
	}
	from := all.entries[1].cookie
	c := newCompound(t, rn, admin, 0)
	c.state().Cur.FH = root
	got, made := c.counted(codeReadDir, readdirCall(from, otherVerf, 4096), vfs.OpReadDir)
	if !bytes.Equal(got, opHead(codeReadDir, statusNotSame)) || made[vfs.OpReadDir] != 0 {
		t.Errorf("another share's verifier answered %x after %d ReadDir, want NFS4ERR_NOT_SAME alone after none", got, made[vfs.OpReadDir])
	}
	want := readdir(t, rn, admin, 0, root, readdirCall(from, all.verf, 4096))
	if r := readdir(t, rn, admin, 0, root, readdirCall(from, 0, 4096)); r.status != statusOK || len(r.entries) != 3 || len(want.entries) != 3 || r.entries[0].name != want.entries[0].name {
		t.Errorf("a zero verifier answered %d with %+v, want the 3 entries the share's verifier answers, %+v", r.status, r.entries, want.entries)
	}
	if r := readdir(t, rn, admin, 0, root, readdirCall(0, otherVerf, 4096)); r.status != statusOK || len(r.entries) != 5 || r.verf != all.verf {
		t.Errorf("cookie 0 beside another share's verifier answered %d with %d entries under %x, want all 5 under %x", r.status, len(r.entries), r.verf, all.verf)
	}
}

// Cookies 1 and 2 and any with the top bit set are NFS4ERR_BAD_COOKIE before
// any call; a cookie never issued, between two cursors, lists the entries
// after its position (RFC 21 section 7.2, RFC 8881 section 18.23.3).
func TestReaddirRefusesReservedCookiesAndResumesForgedOnes(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, root := rn.Mem.Admin(), rn.Mem.Store.Root
	numbered(t, rn, root, 8)
	for _, cookie := range []uint64{1, 2, 1 << 63, 1<<63 | 0x1234} {
		c := newCompound(t, rn, admin, 1)
		c.state().Cur.FH = root
		got, made := c.counted(codeReadDir, readdirCall(cookie, 0, 4096), vfs.OpGetAttr, vfs.OpReadDir)
		if !bytes.Equal(got, opHead(codeReadDir, statusBadCookie)) || made[vfs.OpGetAttr]+made[vfs.OpReadDir] != 0 {
			t.Errorf("cookie %#x answered %x after %v, want NFS4ERR_BAD_COOKIE alone after no call", cookie, got, made)
		}
	}
	at := cursors(t, rn, root)
	sorted := slices.Sorted(maps.Values(at))
	gap := -1
	for i := range len(sorted) - 1 {
		if sorted[i+1]-sorted[i] > 1 {
			gap = i
			break
		}
	}
	if gap < 0 {
		t.Fatalf("the cursors %x leave no gap for a forged cookie", sorted)
	}
	forged := sorted[gap] + 1
	r := readdir(t, rn, admin, 1, root, readdirCall(forged, 0, 4096))
	if r.status != statusOK || !r.eof || len(r.entries) != len(sorted)-gap-1 {
		t.Fatalf("the forged cookie %#x answered %d with %d entries, eof %v; want the %d after it", forged, r.status, len(r.entries), r.eof, len(sorted)-gap-1)
	}
	for i, e := range r.entries {
		if e.cookie != sorted[gap+1+i] {
			t.Errorf("entry %d after the forged cookie is at %#x, want %#x", i, e.cookie, sorted[gap+1+i])
		}
	}
}

// A pseudo directory above two shares lists each share's root with its own
// fileid and, as mounted_on_fileid, the number of the node it is mounted on,
// one StatFS per share; a share's own directory asking mounted_on_fileid
// alone makes no StatFS, and asking a filesystem attribute one for all its
// entries (RFC 21 section 7.4 and Appendix D, RFC 8881 section 5.8.2.23).
func TestReaddirReportsEachMountOncePerShare(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx, admin := t.Context(), rn.Mem.Admin()
	_, b := rn.Mem.AddShare(t, "b", "/a/b")
	_, c := rn.Mem.AddShare(t, "c", "/a/c")
	walk := newCompound(t, rn, admin, 1)
	walk.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	walk.want(`LOOKUP "a"`, codeLookup, opaque([]byte("a")), statusOK)
	a := walk.state().Cur.FH
	nodes := map[string]uint64{}
	for _, e := range must[vfs.Page](t)(rn.Mem.ReadDir(ctx, admin, a, 0, 10, 0)).Entries {
		nodes[string(e.Name)] = e.Number
	}
	roots := map[string]uint64{
		"b": must[vfs.File](t)(rn.Mem.GetAttr(ctx, admin, b)).Number,
		"c": must[vfs.File](t)(rn.Mem.GetAttr(ctx, admin, c)).Number,
	}
	in := newCompound(t, rn, admin, 1)
	in.state().Cur.FH = a
	got, made := in.counted(codeReadDir, readdirCall(0, 0, 4096, 20, 55), vfs.OpStatFS)
	r := readDir(t, got, 1)
	if r.status != statusOK || len(r.entries) != 2 || made[vfs.OpStatFS] != 2 {
		t.Fatalf("/a answered %d with %+v after %d StatFS, want b and c after one each", r.status, r.entries, made[vfs.OpStatFS])
	}
	for _, e := range r.entries {
		if e.attrs.Fileid != roots[e.name] || e.attrs.MountedOnFileid != nodes[e.name] || nodes[e.name] == roots[e.name] {
			t.Errorf("/a/%s: fileid %d, mounted_on_fileid %d; want its root's %d and its mount node's %d", e.name, e.attrs.Fileid, e.attrs.MountedOnFileid, roots[e.name], nodes[e.name])
		}
	}
	if nodes["b"] == nodes["c"] {
		t.Errorf("b and c are mounted on one node, %d", nodes["b"])
	}
	numbered(t, rn, b, 3)
	for _, s := range []struct {
		name   string
		attrs  []int
		statfs int
	}{{"mounted_on_fileid", []int{55}, 0}, {"maxname and mounted_on_fileid", []int{29, 55}, 1}} {
		in := newCompound(t, rn, admin, 1)
		in.state().Cur.FH = b
		got, made := in.counted(codeReadDir, readdirCall(0, 0, 4096, s.attrs...), vfs.OpStatFS)
		if r := readDir(t, got, 1); r.status != statusOK || len(r.entries) != 3 || made[vfs.OpStatFS] != s.statfs {
			t.Errorf("a share's directory asking %s answered %d with %d entries after %d StatFS, want 3 after %d", s.name, r.status, len(r.entries), made[vfs.OpStatFS], s.statfs)
		}
	}
}

// A pseudo directory lists to a caller a share whose client rules leave it
// out only while they admit it, and a quiesced share's mount whatever its
// state: admitted, as the share's root, its handle the root's; quiesced, as
// the pseudo directory it is mounted on, its handle, fsid and fileid that
// directory's, the very attributes GETATTR answers for that handle, its
// filesystem's read from the pseudo directory's StatFS, never failing the
// listing NFS4ERR_DELAY. The caller and the control are LOOKUP's own (RFC 17
// section 4.9, RFC 20 section 4.10).
func TestReaddirLeavesOutARefusedShare(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx, admin, alice := t.Context(), rn.Mem.Admin(), adaptertest.OtherUser(t, rn.Mem)
	quiet, quietRoot := rn.Mem.AddShare(t, "quiet", "/p/quiet")
	lab, _ := rn.Mem.AddShare(t, "lab", "/p/lab")
	for _, share := range []vfs.ShareID{quiet, lab} {
		rn.Mem.Grant(t, share, alice.Identity.Evidence.Principal)
	}
	walk := newCompound(t, rn, alice, 1)
	walk.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	walk.want(`LOOKUP "p"`, codeLookup, opaque([]byte("p")), statusOK)
	p := walk.state().Cur.FH
	nodes := map[string]uint64{}
	for _, e := range must[vfs.Page](t)(rn.Mem.ReadDir(ctx, admin, p, 0, 10, 0)).Entries {
		nodes[string(e.Name)] = e.Number
	}
	quietFile := must[vfs.File](t)(rn.Mem.GetAttr(ctx, admin, quietRoot))
	// type, fsid, filehandle, fileid, maxname, mounted_on_fileid.
	asked := []int{1, 8, 19, 20, 29, 55}
	args := readdirCall(0, 0, 4096, asked...)
	names := func(r dirReply) []string {
		var ns []string
		for _, e := range r.entries {
			ns = append(ns, e.name)
		}
		return ns
	}
	admitted := readdir(t, rn, alice, 1, p, args)
	if admitted.status != statusOK || !slices.Equal(names(admitted), []string{"lab", "quiet"}) && !slices.Equal(names(admitted), []string{"quiet", "lab"}) {
		t.Fatalf("admitted: /p answered %d with %v, want lab and quiet", admitted.status, names(admitted))
	}
	for _, e := range admitted.entries {
		if e.name == "quiet" && (e.attrs.FSID != fsid{binary.BigEndian.Uint64(quiet[:8]), binary.BigEndian.Uint64(quiet[8:])} ||
			e.attrs.Fileid != quietFile.Number || !bytes.Equal(e.attrs.Filehandle, quietRoot)) {
			t.Errorf("admitted: quiet's root answered fsid %+v, fileid %d, filehandle %x; want its share's, %d and its root's %x",
				e.attrs.FSID, e.attrs.Fileid, e.attrs.Filehandle, quietFile.Number, quietRoot)
		}
	}
	rn.Mem.Quiesce(t, quiet)
	rn.Mem.Admit(t, lab, memory.Policy{Clients: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})
	refused := readdir(t, rn, alice, 1, p, args)
	if refused.status != statusOK || !slices.Equal(names(refused), []string{"quiet"}) {
		t.Fatalf("refused: /p answered %d with %v, want quiet alone", refused.status, names(refused))
	}
	q := refused.entries[0].attrs
	if q.Type != 2 || q.FSID != (fsid{}) || q.Fileid != nodes["quiet"] || q.MountedOnFileid != nodes["quiet"] || q.Maxname != 255 {
		t.Errorf("the quiesced share's mount answered type %d, fsid %+v, fileid %d, mounted_on_fileid %d, maxname %d; want a pseudo directory's: 2, {0 0}, %d twice, 255",
			q.Type, q.FSID, q.Fileid, q.MountedOnFileid, q.Maxname, nodes["quiet"])
	}
	// The handle the entry carries is its pseudo directory's: GETATTR of it
	// answers the attributes the entry carries, byte for byte, so one handle
	// answers one fileid.
	if bytes.Equal(q.Filehandle, quietRoot) {
		t.Errorf("the quiesced share's mount carries its root's handle %x beside a pseudo directory's attributes", quietRoot)
	}
	if got := getattr(t, rn, alice, 1, q.Filehandle, asked...); !bytes.Equal(got[:8], opHead(codeGetAttr, statusOK)) || !bytes.Equal(got[8:], refused.entries[0].fattr4) {
		t.Errorf("GETATTR of the quiesced mount's handle answered\n%x\nthe entry carries\n%x", got, refused.entries[0].fattr4)
	}
}

// A caller who may list a directory but not search it is given each entry's
// rdattr_error NFS4ERR_ACCESS, with its fileid, the Number the listing holds,
// where it asks for rdattr_error beside an attribute only the File holds;
// where it does not, the READDIR fails NFS4ERR_ACCESS; and where it asks
// only what the listing holds, each entry is answered whole, rdattr_error
// NFS4_OK. No entry is answered with its attributes left empty (RFC 8881
// sections 5.8.1.12 and 18.23.4).
func TestReaddirWithoutSearchAnswersRdattrError(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, alice := rn.Mem.Admin(), adaptertest.OtherUser(t, rn.Mem)
	rn.Mem.Grant(t, rn.Mem.Store.Share.ID, alice.Identity.Evidence.Principal)
	d := must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, rn.Mem.Store.Root, []byte("d"),
		vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o744)}))
	nums := numbered(t, rn, d.Handle, 3)
	for v := range core.Version(3) {
		// type, rdattr_error, fileid.
		r := readdir(t, rn, alice, v, d.Handle, readdirCall(0, 0, 4096, 1, 11, 20))
		if r.status != statusOK || len(r.entries) != 3 {
			t.Fatalf("minor %d: asking rdattr_error answered %d with %+v, want the three files", v, r.status, r.entries)
		}
		for _, e := range r.entries {
			if e.attrs.Mask != maskOf(11, 20) || e.attrs.RdattrError != statusAccess || e.attrs.Fileid != nums[e.name] {
				t.Errorf("minor %d: %s answered %#x, rdattr_error %d, fileid %d; want rdattr_error NFS4ERR_ACCESS and its Number %d alone",
					v, e.name, e.attrs.Mask, e.attrs.RdattrError, e.attrs.Fileid, nums[e.name])
			}
		}
		if r := readdir(t, rn, alice, v, d.Handle, readdirCall(0, 0, 4096, 1, 20)); r.status != statusAccess {
			t.Errorf("minor %d: not asking rdattr_error answered %d with %+v, want NFS4ERR_ACCESS", v, r.status, r.entries)
		}
		// rdattr_error, mounted_on_fileid.
		r = readdir(t, rn, alice, v, d.Handle, readdirCall(0, 0, 4096, 11, 55))
		for _, e := range r.entries {
			if e.attrs.Mask != maskOf(11, 55) || e.attrs.RdattrError != statusOK || e.attrs.MountedOnFileid != nums[e.name] {
				t.Errorf("minor %d: asking what the listing holds, %s answered %#x, rdattr_error %d, mounted_on_fileid %d; want both, NFS4_OK and %d",
					v, e.name, e.attrs.Mask, e.attrs.RdattrError, e.attrs.MountedOnFileid, nums[e.name])
			}
		}
		if r.status != statusOK || len(r.entries) != 3 {
			t.Errorf("minor %d: asking what the listing holds answered %d with %d entries, want the three files", v, r.status, len(r.entries))
		}
	}
}

// RFC 21 section 13's "section 7.2 cookies" row: on a share whose digest key
// makes CollideA and CollideB collide, a maxcount that ends a page between
// the two, or one byte short of both, ends it before the pair, not the end,
// and one that holds both holds them; the next page, from the last cookie
// sent, holds both first under one cookie; from there a maxcount that holds
// one of the pair and not both is NFS4ERR_TOOSMALL.
func TestReaddirNeverEndsInsideACollisionChain(t *testing.T) {
	rn := adaptertest.NewRunnerOver(t, memory.Colliding)
	admin, root := rn.Mem.Admin(), rn.Mem.Store.Root
	for _, name := range []string{"v", "w", memory.CollideA, "x", memory.CollideB, "y", "z"} {
		must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular}))
	}
	list := func(cookie uint64, maxcount int) dirReply {
		t.Helper()
		return readdir(t, rn, admin, 1, root, readdirCall(cookie, 0, uint32(maxcount), 20))
	}
	all := list(0, 4096)
	pair := -1
	for i := 1; i < len(all.entries); i++ {
		if all.entries[i].cookie == all.entries[i-1].cookie {
			pair = i - 1
		}
	}
	if pair < 1 || len(all.entries) != 7 {
		t.Fatalf("the listing is %+v, want 7 entries, the colliding pair under one cookie after another entry", all.entries)
	}
	before := readdirFixed
	for _, e := range all.entries[:pair] {
		before += e.size
	}
	a, b := all.entries[pair].size, all.entries[pair+1].size
	for _, c := range []struct {
		name     string
		maxcount int
		want     int
	}{
		{"between the pair", before + a, pair},
		{"one byte short of the pair", before + a + b - 1, pair},
		{"holding the pair", before + a + b, pair + 2},
	} {
		r := list(0, c.maxcount)
		if r.status != statusOK || r.eof || len(r.entries) != c.want {
			t.Fatalf("a maxcount %s answered %d with %d entries, eof %v; want %d, not the end", c.name, r.status, len(r.entries), r.eof, c.want)
		}
	}
	last := all.entries[pair-1].cookie
	next := list(last, 4096)
	if len(next.entries) < 2 || next.entries[0].cookie != next.entries[1].cookie || next.entries[0].cookie == last {
		t.Errorf("the page after %#x is %+v, want the colliding pair first, under one cookie", last, next.entries)
	}
	if r := list(last, readdirFixed+a); r.status != statusTooSmall {
		t.Errorf("a maxcount holding one of the pair answered %d with %+v, want NFS4ERR_TOOSMALL", r.status, r.entries)
	}
}

// A page the service read to the directory's end, of which maxcount holds
// only part, is not the end: ten names of 101 bytes at a maxcount of 600
// answer the four that fit with eof false, and the pages resumed from each
// last cookie list the other six, eof on the last alone (RFC 8881 section
// 18.23.3).
func TestReaddirShortenedPageIsNotTheEnd(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, root := rn.Mem.Admin(), rn.Mem.Store.Root
	for i := range 10 {
		must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, root, []byte(fmt.Sprintf("%0101d", i)), vfs.CreateArgs{Kind: vfs.CreateRegular}))
	}
	r := readdir(t, rn, admin, 1, root, readdirCall(0, 0, 600))
	if r.status != statusOK || len(r.entries) != 4 || r.eof {
		t.Fatalf("a maxcount of 600 answered %d with %d entries, eof %v; want the 4 that fit, not the end", r.status, len(r.entries), r.eof)
	}
	listed := map[string]bool{}
	for pages := 1; ; pages++ {
		for _, e := range r.entries {
			listed[e.name] = true
		}
		if r.eof {
			break
		}
		if len(r.entries) == 0 || pages > 10 {
			t.Fatalf("page %d answered %d entries and is not the end", pages, len(r.entries))
		}
		r = readdir(t, rn, admin, 1, root, readdirCall(r.entries[len(r.entries)-1].cookie, 0, 600))
	}
	if len(listed) != 10 {
		t.Errorf("the pages listed %d names, want all 10", len(listed))
	}
}

// An entry past the budget has none of its attributes read: with names long
// enough that the page asks for more entries than fit, a maxcount holding
// the first three of five exactly and the fourth's Spell failing, READDIR
// answers the three, not the fourth's failure.
func TestReaddirReadsNoAttributeOfAnEntryPastTheBudget(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, root := rn.Mem.Admin(), rn.Mem.Store.Root
	for i := range 5 {
		must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, root, []byte(fmt.Sprintf("%040d", i)), vfs.CreateArgs{Kind: vfs.CreateRegular}))
	}
	all := readdir(t, rn, admin, 1, root, readdirCall(0, 0, 4096, 36))
	if all.status != statusOK || len(all.entries) != 5 {
		t.Fatalf("the listing answered %d with %d entries, want the five files", all.status, len(all.entries))
	}
	maxcount := readdirFixed
	for _, e := range all.entries[:3] {
		maxcount += e.size
	}
	// owner, one Spell per entry: the first three pass, the fourth fails.
	for range 3 {
		rn.Faults.Hold(vfs.OpSpell).Release()
	}
	rn.Faults.Fail(vfs.OpSpell, vfs.ErrIO)
	c := newCompound(t, rn, admin, 1)
	c.state().Cur.FH = root
	got, _ := c.counted(codeReadDir, readdirCall(0, 0, uint32(maxcount), 36))
	if r := readDir(t, got, 1); r.status != statusOK || len(r.entries) != 3 || r.eof {
		t.Errorf("a maxcount of three entries answered %d with %d entries, eof %v; want the three, not the end", r.status, len(r.entries), r.eof)
	}
}

// Each entry's filehandle attribute is the handle LOOKUP answers for its
// name, never the listed directory's (RFC 8881 section 5.8.1.13).
func TestReaddirFilehandleIsEachEntrys(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, root := rn.Mem.Admin(), rn.Mem.Store.Root
	numbered(t, rn, root, 4)
	r := readdir(t, rn, admin, 0, root, readdirCall(0, 0, 4096, 19))
	if r.status != statusOK || len(r.entries) != 4 {
		t.Fatalf("READDIR answered %d with %+v, want the four files", r.status, r.entries)
	}
	for _, e := range r.entries {
		fh, _, err := rn.Mem.Lookup(t.Context(), admin, root, []byte(e.name))
		if err != nil || !bytes.Equal(e.attrs.Filehandle, fh) {
			t.Errorf("%s: filehandle %x, want LOOKUP's %x, %v", e.name, e.attrs.Filehandle, fh, err)
		}
	}
}

// Each entry's fattr4 is the bytes GETATTR answers for its file, of the
// attributes asked that this server serves at the request's minor version,
// an attribute not served left out; a set-only attribute asked is
// NFS4ERR_INVAL, as GETATTR answers it (RFC 21 section 8.2).
func TestReaddirAttributesAreGetattrs(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, root := rn.Mem.Admin(), rn.Mem.Store.Root
	numbered(t, rn, root, 3)
	must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, root, []byte("sub"), vfs.CreateArgs{Kind: vfs.CreateDir}))
	// type, change, size, fsid, acl, rdattr_error, filehandle, fileid, mode,
	// numlinks, owner, owner_group, space_used, time_modify,
	// mounted_on_fileid, sec_label, fs_charset_cap, and 256 and 1000, which
	// no attribute is numbered, past the eight words a bitmap once held.
	asked := []int{1, 3, 4, 8, 12, 11, 19, 20, 33, 35, 36, 37, 45, 53, 55, 80, 76, 256, 1000}
	for v := range core.Version(3) {
		r := readdir(t, rn, admin, v, root, readdirCall(0, 0, 1<<16, asked...))
		if r.status != statusOK || len(r.entries) != 4 {
			t.Fatalf("minor %d: READDIR answered %d with %d entries, want 4", v, r.status, len(r.entries))
		}
		for _, e := range r.entries {
			fh := must[vfs.Handle](t)(func() (vfs.Handle, error) {
				h, _, err := rn.Mem.Lookup(t.Context(), admin, root, []byte(e.name))
				return h, err
			}())
			if got := getattr(t, rn, admin, v, fh, asked...); !bytes.Equal(got[:8], opHead(codeGetAttr, statusOK)) || !bytes.Equal(got[8:], e.fattr4) {
				t.Errorf("minor %d: %s's fattr4 is\n%x\nGETATTR answers\n%x", v, e.name, e.fattr4, got[8:])
			}
		}
	}
	c := newCompound(t, rn, admin, 1)
	c.state().Cur.FH = root
	c.want("READDIR asking time_modify_set", codeReadDir, readdirCall(0, 0, 4096, 4, 54), statusInval)
}

// READDIR of a symbolic link's handle is NFS4ERR_NOTDIR at every minor
// version, never NFS4ERR_SYMLINK, which READDIR's valid errors hold in
// neither RFC 7530 section 13.2 nor RFC 8881 section 15.2.
func TestReaddirOfASymlinkIsNotDir(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	link := must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, rn.Mem.Store.Root, []byte("l"), vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("x")}))
	for v := range core.Version(3) {
		if r := readdir(t, rn, admin, v, link.Handle, readdirCall(0, 0, 4096, 1)); r.status != statusNotDir {
			t.Errorf("minor %d: READDIR of a symbolic link answered %d, want NFS4ERR_NOTDIR", v, r.status)
		}
	}
}

// A maxcount below READDIR4resok's fixed bytes is NFS4ERR_TOOSMALL before
// any call; one of the fixed bytes alone holds no entry of a directory that
// has one, NFS4ERR_TOOSMALL, and answers an empty page past the end (RFC 8881
// section 18.23.3).
func TestReaddirTooSmall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, root := rn.Mem.Admin(), rn.Mem.Store.Root
	numbered(t, rn, root, 1)
	c := newCompound(t, rn, admin, 0)
	c.state().Cur.FH = root
	got, made := c.counted(codeReadDir, readdirCall(0, 0, readdirFixed-1), vfs.OpGetAttr, vfs.OpReadDir)
	if !bytes.Equal(got, opHead(codeReadDir, statusTooSmall)) || made[vfs.OpGetAttr]+made[vfs.OpReadDir] != 0 {
		t.Errorf("a maxcount of %d answered %x after %v, want NFS4ERR_TOOSMALL after no call", readdirFixed-1, got, made)
	}
	if r := readdir(t, rn, admin, 0, root, readdirCall(0, 0, readdirFixed)); r.status != statusTooSmall {
		t.Errorf("a maxcount of the fixed bytes answered %d with %+v, want NFS4ERR_TOOSMALL", r.status, r.entries)
	}
	last := readdir(t, rn, admin, 0, root, readdirCall(0, 0, 4096)).entries[0].cookie
	if r := readdir(t, rn, admin, 0, root, readdirCall(last, 0, readdirFixed)); r.status != statusOK || len(r.entries) != 0 || !r.eof {
		t.Errorf("a maxcount of the fixed bytes past the end answered %d with %+v, eof %v; want an empty page, the end", r.status, r.entries, r.eof)
	}
}

// A page asks ReadDir for at most maxEntries, the most READDIR4resok's codec
// holds, and sizes only the attributes served at the request's minor version:
// dacl and sacl asked under NFSv4.0 ask what the mask without them asks.
func TestReaddirAsk(t *testing.T) {
	if got := readdirAsk(math.MaxInt32, [3]uint32{}, 1); got != maxEntries {
		t.Errorf("an unbounded budget asks %d entries, want maxEntries, %d", got, maxEntries)
	}
	plain, acl41 := maskOf(attrSize), maskOf(attrSize, attrDACL, attrSACL)
	if got, want := readdirAsk(1<<16, acl41, 0), readdirAsk(1<<16, plain, 0); got != want {
		t.Errorf("dacl and sacl asked under NFSv4.0 ask %d entries, want %d, as unasked", got, want)
	}
}

// READDIR's row serves every minor version, needs the current filehandle, is
// refused while draining and is not cacheable; its Bound is maxcount, never
// dircount and never clamped to the room, at least the reply's fixed bytes;
// its entries' attribute bound is every attribute a reply carries at its
// attrMax; and each tag's max is the constant the sizes are built from, the
// generated codec's bound the fixed bytes and maxEntries entries (RFC 21
// sections 2.3 and 11.5, RFC 8881 section 18.23.2).
func TestReaddirRow(t *testing.T) {
	op := Table(&Handlers{}).Ops[wire.ProcCompound].Members.Ops[codeReadDir]
	if op == nil || op.Name != "READDIR" || op.Versions != (core.Range{First: 0, Last: 2}) || op.Needs != core.NeedsFH || op.Role != core.RoleNone || op.Cacheable {
		t.Fatalf("READDIR's row is %+v, want minor versions 0 to 2, NeedsFH, no drain role, not cacheable", op)
	}
	for _, c := range []struct {
		maxcount uint32
		room     int
		want     int
	}{{1 << 20, 100, 1 << 20}, {math.MaxUint32, 1 << 20, math.MaxUint32}, {0, 1 << 20, readdirFixed}} {
		// dircount 100, a hint the bound does not read.
		args := readdirCall(0, 0, c.maxcount)
		copy(args[16:], words(100))
		inv, _, err := op.Decode(args, 1)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := inv.Bound(&core.Request{Version: 1, State: &protocol.State{}}, c.room); err != nil || got != c.want {
			t.Errorf("maxcount %d in a room of %d is bounded at %d, %v; want %d", c.maxcount, c.room, got, err, c.want)
		}
	}
	served := (*fattr)(nil).servedXDR(lastMinor)
	sum := 0
	for attr, size := range attrMax {
		if has(served, attr) {
			sum += size
		}
	}
	entryMax := (*entry4)(nil).MaxWire(lastMinor)
	if vals := entryMax - xdrCookie - (xdrLen + maxName) - (xdrLen + xdrWord*maxMaskWords) - xdrLen; maxAttrVals != sum || vals != sum {
		t.Errorf("an entry's attr_vals are bounded at %d, tagged %d; want every attribute a reply carries, %d", maxAttrVals, vals, sum)
	}
	if got, want := (*readdirResOk)(nil).MaxWire(lastMinor), readdirFixed+maxEntries*(xdrFollows+entryMax); got != want {
		t.Errorf("READDIR4resok's codec bounds it at %d bytes, want the fixed bytes and maxEntries entries, %d", got, want)
	}
	for _, c := range []struct {
		of    any
		field string
		want  string
	}{
		{readdirResOk{}, "Entries", fmt.Sprintf("list,max=%d", maxEntries)},
		{entry4{}, "Name", fmt.Sprintf("max=%d", maxName)},
		{entry4{}, "Vals", fmt.Sprintf("max=%d", maxAttrVals)},
	} {
		f, _ := reflect.TypeOf(c.of).FieldByName(c.field)
		if got := f.Tag.Get("xdr"); got != c.want {
			t.Errorf("%T.%s is tagged %q, want %q", c.of, c.field, got, c.want)
		}
	}
}

// The calls the client in knfsd's capture sent decode through READDIR's row
// to the fields the capture holds, bounded at their maxcount; knfsd's replies
// read with GETATTR's fattr decoder and decode and encode back to their bytes
// through READDIR4resok's structs; and the same requests are answered here
// with every entry carrying the attributes knfsd's carry, or for a caller
// who may not search the directory, rdattr_error NFS4ERR_ACCESS as knfsd's
// do (RFC 20 section 5.4, RFC 8881 section 18.23).
func TestReaddirAgainstKnfsdsCaptures(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, alice := rn.Mem.Admin(), adaptertest.OtherUser(t, rn.Mem)
	rn.Mem.Grant(t, rn.Mem.Store.Share.ID, alice.Identity.Evidence.Principal)
	rd := must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, rn.Mem.Store.Root, []byte("rd"), vfs.CreateArgs{Kind: vfs.CreateDir}))
	list := must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, rn.Mem.Store.Root, []byte("rd-list"),
		vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o744)}))
	for _, name := range []string{"a", "b", "c"} {
		for _, d := range []vfs.Handle{rd.Handle, list.Handle} {
			must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, d, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular}))
		}
	}
	row := Table(&Handlers{VFS: rn.Rec}).Ops[wire.ProcCompound].Members.Ops[codeReadDir]
	plain := [3]uint32{1<<1 | 1<<11, 1 << (55 - 32)}
	plus := [3]uint32{0x0018091a, 0x00b4a23a}
	for _, c := range []struct {
		name   string
		v      core.Version
		call   string
		mask   [3]uint32
		reply  string
		head   int // where the READDIR result starts in the reply
		search bool
	}{
		// The reply's RPC header and COMPOUND head take 36 bytes, PUTFH's
		// result 8 and over NFSv4.1 SEQUENCE's 44 before it.
		{"NFSv4.0 plain", 0, "knfsd-nfs4-nfs40-readdir-call", plain, "knfsd-nfs4-nfs40-readdir-reply", 44, true},
		{"NFSv4.0 plain, unsearchable", 0, "knfsd-nfs4-nfs40-readdir-unsearchable-call", plain, "knfsd-nfs4-nfs40-readdir-unsearchable-reply", 44, false},
		{"NFSv4.0 readdirplus", 0, "knfsd-nfs4-nfs40-readdirplus-call", plus, "knfsd-nfs4-nfs40-readdirplus-reply", 44, true},
		{"NFSv4.0 readdirplus, unsearchable", 0, "knfsd-nfs4-nfs40-readdirplus-unsearchable-call", plus, "knfsd-nfs4-nfs40-readdirplus-unsearchable-reply", 44, false},
		{"NFSv4.1 plain", 1, "knfsd-nfs4-nfs41-readdir-call", plain, "knfsd-nfs4-nfs41-readdir-reply", 88, true},
		{"NFSv4.1 plain, unsearchable", 1, "knfsd-nfs4-nfs41-readdir-unsearchable-call", plain, "knfsd-nfs4-nfs41-readdir-unsearchable-reply", 88, false},
		{"NFSv4.1 readdirplus", 1, "knfsd-nfs4-nfs41-readdirplus-call", plus, "knfsd-nfs4-nfs41-readdirplus-reply", 88, true},
		{"NFSv4.1 readdirplus, unsearchable", 1, "knfsd-nfs4-nfs41-readdirplus-unsearchable-call", plus, "knfsd-nfs4-nfs41-readdirplus-unsearchable-reply", 88, false},
	} {
		args := readdirCall(0, 0, 65448, maskBits(c.mask)...)
		call := golden(t, c.call)
		if got := call[len(call)-len(args):]; !bytes.Equal(got, args) || binary.BigEndian.Uint32(call[len(call)-len(args)-4:]) != codeReadDir {
			t.Fatalf("%s: the captured READDIR4args are %x, want %x after OP_READDIR", c.name, got, args)
		}
		inv, n, err := row.Decode(args, c.v)
		if err != nil || n != len(args) {
			t.Fatalf("%s: the captured arguments decode %d of %d bytes, %v", c.name, n, len(args), err)
		}
		if got, err := inv.Bound(&core.Request{Version: c.v, State: &protocol.State{}}, 1); err != nil || got != 65448 {
			t.Errorf("%s: bounded at %d, %v; want maxcount, 65448", c.name, got, err)
		}
		reply := golden(t, c.reply)[c.head:]
		theirs := readDir(t, reply, c.v)
		if theirs.status != statusOK || len(theirs.entries) != 3 || !theirs.eof {
			t.Fatalf("%s: knfsd's reply reads as %+v, want three entries and the end", c.name, theirs)
		}
		var ok readdirResOk
		if n, err := ok.DecodeWire(reply[8:], uint32(c.v)); err != nil || n != len(reply)-8 {
			t.Fatalf("%s: knfsd's READDIR4resok decodes %d of %d bytes, %v", c.name, n, len(reply)-8, err)
		}
		var out resources.Buf
		if err := ok.EncodeWire(uint32(c.v), &out); err != nil || !bytes.Equal(out.B, reply[8:]) {
			t.Errorf("%s: knfsd's READDIR4resok encodes back to\n%x, %v\nnot\n%x", c.name, out.B, err, reply[8:])
		}
		caller, dir := admin, rd.Handle
		if !c.search {
			caller, dir = alice, list.Handle
		}
		ours := readdir(t, rn, caller, c.v, dir, args)
		if ours.status != statusOK || len(ours.entries) != 3 {
			t.Fatalf("%s: answered %d with %d entries, want three", c.name, ours.status, len(ours.entries))
		}
		for i, e := range ours.entries {
			k := theirs.entries[i].attrs
			switch {
			case c.search && e.attrs.Mask != k.Mask:
				t.Errorf("%s: %s carries %#x, knfsd's %#x", c.name, e.name, e.attrs.Mask, k.Mask)
			case !c.search && (k.Mask != maskOf(11) || k.RdattrError != statusAccess || !has(e.attrs.Mask, 11) || e.attrs.RdattrError != k.RdattrError):
				t.Errorf("%s: %s carries rdattr_error %d in %#x, knfsd's %d in %#x; want NFS4ERR_ACCESS in both",
					c.name, e.name, e.attrs.RdattrError, e.attrs.Mask, k.RdattrError, k.Mask)
			}
		}
	}
}

// maskBits is the attribute numbers m names, in order.
func maskBits(m [3]uint32) []int {
	var ns []int
	for n := range 96 {
		if has(m, n) {
			ns = append(ns, n)
		}
	}
	return ns
}
