package v4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The operation codes, statuses and nfs_ftype4 values the name operations are
// tested by, written from RFC 8881 sections 16.2, 15.1 and 18.4.1 rather
// than taken from the package or from wire.
const (
	codeCreate   = 6
	codeLink     = 11
	codeReadLink = 27
	codeRemove   = 28
	codeRename   = 29

	statusExist    = 17
	statusXDev     = 18
	statusNoSpc    = 28
	statusNotEmpty = 66
	statusDQuot    = 69
	statusBadType  = 10007
	statusFileOpen = 10046

	typeReg       = 1
	typeDir       = 2
	typeBlk       = 3
	typeChr       = 4
	typeLnk       = 5
	typeSock      = 6
	typeFifo      = 7
	typeAttrDir   = 8
	typeNamedAttr = 9
)

// The widths of a change_info4's fields (RFC 8881 section 3.3.8), and of the
// result's head before it.
const (
	boolLen   = 4 // atomic
	changeLen = 8 // a changeid4
	cinfoLen  = boolLen + 2*changeLen
)

// deleteRight is DELETE, the standard access right an SMB open asks for or
// denies (MS-DTYP section 2.4.3).
const deleteRight vfs.Access = 0x00010000

// What each name operation is due: its one mutating call.
var (
	dueCreate = adaptertest.Expect{Call: vfs.OpCreate}
	dueLink   = adaptertest.Expect{Call: vfs.OpLink}
	dueUnlink = adaptertest.Expect{Call: vfs.OpUnlink}
	dueRename = adaptertest.Expect{Call: vfs.OpRename}
)

// createOf is CREATE4args by hand: the type, what its arm carries, the name,
// and attrs, a fattr4, or an empty one where nil.
func createOf(typ uint32, arm []byte, name string, attrs []byte) []byte {
	b := append(words(typ), arm...)
	b = append(b, opaque([]byte(name))...)
	if attrs == nil {
		attrs = fattrVals(nil)
	}
	return append(b, attrs...)
}

// named runs the member code over args as c at minor version minor, with the
// current filehandle cur and the saved filehandle saved, nil for none, due e,
// and answers its result and the state it left.
func named(t *testing.T, rn *adaptertest.Runner, c vfs.Call, minor core.Version, cur, saved vfs.Handle, code uint32, args []byte, e adaptertest.Expect) ([]byte, *protocol.State) {
	t.Helper()
	cp := newCompound(t, rn, c, minor)
	cp.state().Cur.FH, cp.state().Saved.FH = cur, saved
	return nfsharness.Member(t, rn, cp.members, code, cp.r, args, e), cp.state()
}

// newDir creates name in the share's root as the administrator, a directory.
func newDir(t *testing.T, rn *adaptertest.Runner, name string) vfs.Handle {
	t.Helper()
	return newFile(t, rn, name, vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o755)})
}

// newIn creates name in dir as the administrator.
func newIn(t *testing.T, rn *adaptertest.Runner, dir vfs.Handle, name string, a vfs.CreateArgs) vfs.Handle {
	t.Helper()
	made, err := rn.Mem.Create(t.Context(), rn.Mem.Admin(), dir, []byte(name), a)
	if err != nil {
		t.Fatalf("Create %s: %v", name, err)
	}
	return made.Handle
}

// change is the change attribute of the directory h names now: its Version's
// counter, as GETATTR reports it.
func change(t *testing.T, rn *adaptertest.Runner, h vfs.Handle) uint64 {
	t.Helper()
	return file(t, rn, h).Version.Counter()
}

// withChange is result with its change_info4 at off holding before and after,
// atomic left as result holds it.
func withChange(result []byte, off int, before, after uint64) []byte {
	b := bytes.Clone(result)
	binary.BigEndian.PutUint64(b[off+boolLen:], before)
	binary.BigEndian.PutUint64(b[off+boolLen+changeLen:], after)
	return b
}

// memberArgs is the arguments of the member code in the golden COMPOUND call
// name, each member before it decoded through its row at the call's minor
// version, and that minor version.
func memberArgs(t *testing.T, name string, code uint32) ([]byte, core.Version) {
	t.Helper()
	c, err := wire.ParseCall(golden(t, name))
	if err != nil {
		t.Fatalf("golden %s: %v", name, err)
	}
	minor, _ := c.MinorVersion()
	v := core.Version(minor)
	inv, n, err := decodeCompound(c.Args(), v)
	if err != nil {
		t.Fatalf("golden %s: the COMPOUND does not decode: %v", name, err)
	}
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	rest := c.Args()[n:]
	for range inv.Count {
		op, k, err := readOp(rest)
		if err != nil {
			break
		}
		row := members.Ops[op]
		if row == nil {
			t.Fatalf("golden %s: no row serves its operation %d", name, op)
		}
		_, m, err := row.Decode(rest[k:], v)
		if err != nil {
			t.Fatalf("golden %s: operation %d does not decode: %v", name, op, err)
		}
		if op == code {
			return rest[k : k+m], v
		}
		rest = rest[k+m:]
	}
	t.Fatalf("golden %s holds no operation %d", name, code)
	return nil, 0
}

// A CREATE of a symbolic link with a mode, the hand-written vector's, makes
// it as one Create in the current filehandle: the link holds its target and
// the mode, and becomes the current filehandle. The result is the golden one,
// its change_info4 the directory's change read before and after the CREATE,
// atomic false, and its attrset the mode sent, under every minor version
// (RFC 8881 section 18.4, RFC 21 sections 9.2 and 11.3, Appendix D).
func TestCreateAnswersItsGoldenResult(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	args, _ := memberArgs(t, "rfc-nfs4-create-call", codeCreate)
	for minor := range core.Version(3) {
		dir := newDir(t, rn, fmt.Sprintf("d%d", minor))
		before := change(t, rn, dir)
		got, st := named(t, rn, rn.Mem.Admin(), minor, dir, nil, codeCreate, args, dueCreate)
		want := withChange(golden(t, "rfc-nfs4-create-result"), headLen, before, change(t, rn, dir))
		if !bytes.Equal(got, want) {
			t.Errorf("minor %d: CREATE answered %x, want %x", minor, got, want)
		}
		h, f, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), dir, []byte("l"))
		if err != nil {
			t.Fatalf("minor %d: Lookup of the new link: %v", minor, err)
		}
		if f.Type != vfs.TypeSymlink || string(f.Target) != "target" || f.Mode&0o7777 != 0o777 {
			t.Errorf("minor %d: the new file's type %v, target %q, mode %o; want a symbolic link to %q, 777", minor, f.Type, f.Target, f.Mode, "target")
		}
		if !bytes.Equal(st.Cur.FH, h) {
			t.Errorf("minor %d: the current filehandle is %x after CREATE, want the new link's %x", minor, st.Cur.FH, h)
		}
	}
}

// CREATE makes every type it makes, a device with the major and minor
// numbers its specdata4 carries, each as one Create; a regular file, made by
// OPEN, a named attribute's two types and a value nfs_ftype4 does not define
// are NFS4ERR_BADTYPE with no call, the current filehandle left the directory
// (RFC 8881 sections 18.4.3 and 15.1.4.1).
func TestCreateMakesEachTypeAndRefusesTheRest(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	dir := newDir(t, rn, "d")
	for _, c := range []struct {
		name string
		typ  uint32
		arm  []byte
		want vfs.FileType
		dev  [2]uint32 // major, minor
	}{
		{"dir", typeDir, nil, vfs.TypeDirectory, [2]uint32{}},
		{"link", typeLnk, opaque([]byte("t")), vfs.TypeSymlink, [2]uint32{}},
		{"block", typeBlk, words(8, 1), vfs.TypeBlockDevice, [2]uint32{8, 1}},
		{"char", typeChr, words(4, 64), vfs.TypeCharDevice, [2]uint32{4, 64}},
		{"socket", typeSock, nil, vfs.TypeSocket, [2]uint32{}},
		{"fifo", typeFifo, nil, vfs.TypeFIFO, [2]uint32{}},
	} {
		got, _ := named(t, rn, rn.Mem.Admin(), 1, dir, nil, codeCreate, createOf(c.typ, c.arm, c.name, nil), dueCreate)
		if s := statusOf(got); s != statusOK {
			t.Errorf("CREATE of %s answered %d, want NFS4_OK", c.name, s)
			continue
		}
		_, f, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), dir, []byte(c.name))
		if dev := [2]uint32{f.Device.Major, f.Device.Minor}; err != nil || f.Type != c.want || dev != c.dev {
			t.Errorf("CREATE of %s made type %v, device %v, %v; want %v, %v", c.name, f.Type, dev, err, c.want, c.dev)
		}
	}
	for _, typ := range []uint32{typeReg, typeAttrDir, typeNamedAttr, 0, 99} {
		got, st := named(t, rn, rn.Mem.Admin(), 1, dir, nil, codeCreate, createOf(typ, nil, "x", nil), adaptertest.Expect{})
		if want := opHead(codeCreate, statusBadType); !bytes.Equal(got, want) {
			t.Errorf("CREATE of type %d answered %x, want NFS4ERR_BADTYPE %x", typ, got, want)
		}
		if !bytes.Equal(st.Cur.FH, dir) {
			t.Errorf("CREATE of type %d left the current filehandle %x, want the directory's %x", typ, st.Cur.FH, dir)
		}
	}
}

// A LINK, the hand-written vector's, is one Link of the new name in the
// current filehandle to the saved one's file, which then holds two links; the
// current filehandle stays the directory. The result is the golden one, its
// change_info4 the directory's change before and after, under every minor
// version (RFC 8881 section 18.9, RFC 21 Appendix D).
func TestLinkAnswersItsGoldenResult(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	args, _ := memberArgs(t, "rfc-nfs4-link-call", codeLink)
	for minor := range core.Version(3) {
		dir := newDir(t, rn, fmt.Sprintf("d%d", minor))
		f := newIn(t, rn, dir, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
		before := change(t, rn, dir)
		got, st := named(t, rn, rn.Mem.Admin(), minor, dir, f, codeLink, args, dueLink)
		want := withChange(golden(t, "rfc-nfs4-link-result"), headLen, before, change(t, rn, dir))
		if !bytes.Equal(got, want) {
			t.Errorf("minor %d: LINK answered %x, want %x", minor, got, want)
		}
		if h, _, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), dir, []byte("hard")); err != nil || !bytes.Equal(h, f) {
			t.Errorf("minor %d: the new name reaches %x, %v; want the saved file %x", minor, h, err, f)
		}
		if n := file(t, rn, f).Nlink; n != 2 {
			t.Errorf("minor %d: the linked file's Nlink is %d, want 2", minor, n)
		}
		if !bytes.Equal(st.Cur.FH, dir) || !bytes.Equal(st.Saved.FH, f) {
			t.Errorf("minor %d: LINK left the current filehandle %x and the saved %x, want %x and %x", minor, st.Cur.FH, st.Saved.FH, dir, f)
		}
	}
}

// The REMOVE of knfsd's captures, each minor version's, is one Unlink of the
// captured name in the current filehandle, and answers knfsd's result but
// its change_info4's values: knfsd's atomic, TRUE, which this server never
// answers, is FALSE here, and its before and after, knfsd's own, are the
// directory's change read before and after (RFC 20 section 5.4, RFC 21
// sections 9.2 and 11.3).
func TestRemoveAnswersAsKnfsd(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	// Each capture's compound: PUTFH then REMOVE over NFSv4.0, SEQUENCE
	// ahead of them from NFSv4.1; the name it removes, and where its REMOVE
	// result sits in the reply.
	for _, c := range []struct {
		minor core.Version
		name  string
		from  int
	}{
		{0, "nfs4-file", 44},
		{1, "nfs4-file", 88},
		{2, "nfs42-file", 88},
	} {
		capture := fmt.Sprintf("knfsd-nfs4-nfs4%d-remove", c.minor)
		args, minor := memberArgs(t, capture+"-call", codeRemove)
		if minor != c.minor || !bytes.Equal(args, opaque([]byte(c.name))) {
			t.Fatalf("%s: the REMOVE removes %x at minor %d, want %q at %d", capture, args, minor, c.name, c.minor)
		}
		knfsd := golden(t, capture+"-reply")[c.from:][:headLen+cinfoLen]
		if !bytes.Equal(knfsd[:headLen], opHead(codeRemove, statusOK)) || binary.BigEndian.Uint32(knfsd[headLen:]) != 1 {
			t.Fatalf("%s: the result reads %x, want REMOVE, NFS4_OK and atomic TRUE", capture, knfsd)
		}
		dir := newDir(t, rn, fmt.Sprintf("d%d", c.minor))
		newIn(t, rn, dir, c.name, vfs.CreateArgs{Kind: vfs.CreateRegular})
		before := change(t, rn, dir)
		got, st := named(t, rn, rn.Mem.Admin(), c.minor, dir, nil, codeRemove, args, dueUnlink)
		want := withChange(knfsd, headLen, before, change(t, rn, dir))
		binary.BigEndian.PutUint32(want[headLen:], 0) // atomic FALSE
		if !bytes.Equal(got, want) {
			t.Errorf("minor %d: REMOVE answered %x, want %x", c.minor, got, want)
		}
		if _, _, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), dir, []byte(c.name)); err == nil {
			t.Errorf("minor %d: %s is still in the directory", c.minor, c.name)
		}
		if !bytes.Equal(st.Cur.FH, dir) {
			t.Errorf("minor %d: REMOVE left the current filehandle %x, want the directory's %x", c.minor, st.Cur.FH, dir)
		}
	}
}

// A RENAME, the hand-written vector's, is one Rename of the old name in the
// saved filehandle to the new name in the current one, replacing nothing
// here; neither filehandle changes. The result is the golden one, each
// change_info4 its own directory's change before and after, the source's
// first, under every minor version (RFC 8881 section 18.26, RFC 21 Appendix
// D).
func TestRenameAnswersItsGoldenResult(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	args, _ := memberArgs(t, "rfc-nfs4-rename-call", codeRename)
	for minor := range core.Version(3) {
		from, to := newDir(t, rn, fmt.Sprintf("from%d", minor)), newDir(t, rn, fmt.Sprintf("to%d", minor))
		f := newIn(t, rn, from, "old", vfs.CreateArgs{Kind: vfs.CreateRegular})
		fromBefore, toBefore := change(t, rn, from), change(t, rn, to)
		got, st := named(t, rn, rn.Mem.Admin(), minor, to, from, codeRename, args, dueRename)
		want := withChange(golden(t, "rfc-nfs4-rename-result"), headLen, fromBefore, change(t, rn, from))
		want = withChange(want, headLen+cinfoLen, toBefore, change(t, rn, to))
		if !bytes.Equal(got, want) {
			t.Errorf("minor %d: RENAME answered %x, want %x", minor, got, want)
		}
		if h, _, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), to, []byte("new")); err != nil || !bytes.Equal(h, f) {
			t.Errorf("minor %d: the new name reaches %x, %v; want the moved file %x", minor, h, err, f)
		}
		if !bytes.Equal(st.Cur.FH, to) || !bytes.Equal(st.Saved.FH, from) {
			t.Errorf("minor %d: RENAME left the current filehandle %x and the saved %x, want %x and %x", minor, st.Cur.FH, st.Saved.FH, to, from)
		}
	}
}

// READLINK of a symbolic link answers its stored target, the golden result,
// from one GetAttr and no mutating call; of a regular file or a directory,
// which hold none, NFS4ERR_INVAL over NFSv4.0 and NFS4ERR_WRONG_TYPE from
// NFSv4.1 (RFC 7530 section 16.25.5, RFC 8881 section 18.24.4).
func TestReadlinkAnswersTheStoredTarget(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	args, _ := memberArgs(t, "rfc-nfs4-readlink-call", codeReadLink)
	link := newFile(t, rn, "l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("target")})
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	d := newDir(t, rn, "d")
	for minor := range core.Version(3) {
		if got, want := member(t, rn, rn.Mem.Admin(), minor, link, codeReadLink, args, adaptertest.Expect{}), golden(t, "rfc-nfs4-readlink-result"); !bytes.Equal(got, want) {
			t.Errorf("minor %d: READLINK answered %x, want %x", minor, got, want)
		}
		want := uint32(statusWrongType)
		if minor == 0 {
			want = statusInval
		}
		for name, h := range map[string]vfs.Handle{"a regular file": f, "a directory": d} {
			if got := member(t, rn, rn.Mem.Admin(), minor, h, codeReadLink, args, adaptertest.Expect{}); !bytes.Equal(got, opHead(codeReadLink, want)) {
				t.Errorf("minor %d: READLINK of %s answered %x, want %d", minor, name, got, want)
			}
		}
	}
}

// A change_info4's before is the WCC's before's change, and 0 where the
// service captured none; its after is the WCC's after's; atomic is false
// either way (RFC 21 sections 9.2 and 11.3).
func TestChangeInfoReadsTheWCC(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	dir := newDir(t, rn, "d")
	before := file(t, rn, dir)
	newIn(t, rn, dir, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	after := file(t, rn, dir)
	if before.Version.Counter() == after.Version.Counter() {
		t.Fatalf("the directory's change did not move: %d", after.Version.Counter())
	}
	for _, c := range []struct {
		name string
		w    vfs.WCC
		want changeInfo
	}{
		{"captured", vfs.WCC{Before: &before, After: after}, changeInfo{Before: before.Version.Counter(), After: after.Version.Counter()}},
		{"not captured", vfs.WCC{After: after}, changeInfo{Before: 0, After: after.Version.Counter()}},
	} {
		if got := changeOf(c.w); got != c.want {
			t.Errorf("%s: change_info4 %+v, want %+v", c.name, got, c.want)
		}
	}
}

// Each name a name operation carries, a symbolic link's target CREATE sends
// and the one READLINK answers are bounded at RFC 21 section 2.3's transfer
// size: their tags spell it out, and are read against transferSize here.
func TestTheNameBoundsAreTheTransferSize(t *testing.T) {
	want := fmt.Sprintf("max=%d", transferSize)
	for _, f := range []struct {
		typ   reflect.Type
		field string
	}{
		{reflect.TypeFor[createArgs](), "ObjName"},
		{reflect.TypeFor[createType](), "LinkData"},
		{reflect.TypeFor[linkArgs](), "NewName"},
		{reflect.TypeFor[removeArgs](), "Target"},
		{reflect.TypeFor[renameArgs](), "OldName"},
		{reflect.TypeFor[renameArgs](), "NewName"},
		{reflect.TypeFor[readlinkResOk](), "Link"},
	} {
		sf, ok := f.typ.FieldByName(f.field)
		if tag := sf.Tag.Get("xdr"); !ok || !slices.Contains(strings.Split(tag, ","), want) {
			t.Errorf("%s.%s's tag is %q, want %s", f.typ.Name(), f.field, tag, want)
		}
	}
}

// CREATE's createattrs are translated as SETATTR's attributes: a mode and an
// owner string, found by Find outside the one-call rule, reach the one Create
// and the new directory holds them, the attrset naming both; an attribute not
// served is NFS4ERR_ATTRNOTSUPP, a read-only one NFS4ERR_INVAL, and an owner
// no principal holds NFS4ERR_BADOWNER, each with no Create (RFC 8881 section
// 18.4.3, RFC 21 section 11.3).
func TestCreateAttrsAreTheSetattrTranslation(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := adaptertest.OtherUser(t, rn.Mem).Identity.Evidence.Principal
	owner, err := rn.Mem.Spell(t.Context(), alice, vfs.SchemeOwner)
	if err != nil {
		t.Fatalf("Spell alice: %v", err)
	}
	dir := newDir(t, rn, "d")
	attrs := fattrVals(append(words(0o701), opaque([]byte(owner.Text))...), bitMode, bitOwner)
	got, _ := named(t, rn, rn.Mem.Admin(), 1, dir, nil, codeCreate, createOf(typeDir, nil, "made", attrs), adaptertest.Expect{Call: vfs.OpCreate, NamesPrincipal: true})
	m := mask(bitMode, bitOwner)
	if !bytes.HasSuffix(got, append(words(uint32(len(m))), words(m...)...)) || statusOf(got) != statusOK {
		t.Errorf("CREATE with a mode and an owner answered %x, want NFS4_OK and attrset %x", got, m)
	}
	if _, f, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), dir, []byte("made")); err != nil || f.Mode&0o7777 != 0o701 || f.Owner != alice {
		t.Errorf("the new directory's mode %o, owner %v, %v; want 701 and alice %v", f.Mode, f.Owner, err, alice)
	}
	for _, c := range []struct {
		name  string
		attrs []byte
		e     adaptertest.Expect
		want  uint32
	}{
		{"sec_label, not served", fattrVals(words(0), bitSecLabel), adaptertest.Expect{}, statusAttrNotSupp},
		{"type, read-only", fattrVals(words(typeDir), bitType), adaptertest.Expect{}, statusInval},
		// The service finds the owner once it admits the Create.
		{"an owner no principal holds", fattrVals(opaque([]byte("nobody-here@nowhere")), bitOwner), adaptertest.Expect{Call: vfs.OpCreate, NamesPrincipal: true}, statusBadOwner},
	} {
		got, _ := named(t, rn, rn.Mem.Admin(), 1, dir, nil, codeCreate, createOf(typeDir, nil, "refused", c.attrs), c.e)
		if !bytes.Equal(got, opHead(codeCreate, c.want)) {
			t.Errorf("CREATE with %s answered %x, want %d", c.name, got, c.want)
		}
	}
}

// A size in CREATE's createattrs is neither applied nor answered as set,
// whatever its value: a directory made with a mode and a size of 10 holds the
// mode, its size is not 10, and the attrset names the mode alone; a symbolic
// link made with a size past the largest file is made, never refused
// NFS4ERR_FBIG, which is none of CREATE's errors, and the attrset is empty
// (RFC 8881 sections 18.4.3 and 15.2, RFC 7530 section 13.2).
func TestCreateLeavesASizeUnset(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	dir := newDir(t, rn, "d")
	for _, c := range []struct {
		name    string
		typ     uint32
		arm     []byte
		attrs   []byte
		attrset []uint32
		mode    uint32
	}{
		{"sized", typeDir, nil, fattrVals(append(u64(10), words(0o750)...), bitSize, bitMode), mask(bitMode), 0o750},
		{"huge", typeLnk, opaque([]byte("t")), fattrVals(u64(1<<64-1), bitSize), nil, 0o777},
	} {
		got, _ := named(t, rn, rn.Mem.Admin(), 1, dir, nil, codeCreate, createOf(c.typ, c.arm, c.name, c.attrs), dueCreate)
		want := append(words(uint32(len(c.attrset))), words(c.attrset...)...)
		if statusOf(got) != statusOK || len(got) != headLen+cinfoLen+len(want) || !bytes.HasSuffix(got, want) {
			t.Errorf("CREATE of %s with a size answered %x, want NFS4_OK and attrset %x", c.name, got, want)
		}
		_, f, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), dir, []byte(c.name))
		if err != nil || f.Size == 10 || f.Mode&0o7777 != c.mode {
			t.Errorf("%s holds size %d, mode %o, %v; want no size of 10 and mode %o", c.name, f.Size, f.Mode, err, c.mode)
		}
	}
}

// readsPerOp is how many service calls of each kind that change nothing
// callsOf counts: one more than any operation here is due.
const readsPerOp = 3

// callsOf runs the member code over args with r as core runs it, outside the
// harness, so a fault left armed is not its failure, and answers the
// mutating calls it made, from the record, how many of each call that changes
// nothing it made, from faults, and the handler's error: a hold released
// before its call fires as the call passes through, and Disarm answers those
// no call reached.
func callsOf(t *testing.T, rn *adaptertest.Runner, members *core.OpTable, code uint32, r *core.Request, args []byte) ([]vfs.Op, map[vfs.Op]int, error) {
	t.Helper()
	var reads []vfs.Op
	for op := vfs.Op(1); op <= vfs.OpFind; op++ {
		if !vfs.Mutates(op) {
			reads = append(reads, op)
		}
	}
	rn.Rec.Reset()
	for _, op := range reads {
		for range readsPerOp {
			rn.Faults.Hold(op).Release()
		}
	}
	inv, _, err := members.Ops[code].Decode(args, r.Version)
	if err != nil {
		t.Fatalf("member %d does not decode: %v", code, err)
	}
	// Core asks the bound before the call, which a clamping row's call reads.
	if _, err := inv.Bound(r, wire.MaxRecord); err != nil {
		t.Fatalf("member %d has no room in the record: %v", code, err)
	}
	if err = inv.Resolve(r); err == nil {
		err = inv.Call(t.Context(), r)
	}
	made := map[vfs.Op]int{}
	for _, op := range reads {
		made[op] = readsPerOp
	}
	for _, op := range rn.Faults.Disarm() {
		made[op]--
	}
	for op, n := range made {
		if n == 0 {
			delete(made, op)
		}
	}
	return rn.Rec.Ops(), made, err
}

// Each name operation makes its one call and no other, reads included: CREATE
// one Create, LINK one Link, REMOVE one Unlink, RENAME one Rename, each
// change_info4 read from the WCC that call answers, and READLINK one GetAttr
// (RFC 21 Appendix D, sections 9.2 and 11.3; RFC 20 section 4.3).
func TestEachNameOperationMakesOneCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	link := newFile(t, rn, "l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("target")})
	newFile(t, rn, "gone", vfs.CreateArgs{Kind: vfs.CreateRegular})
	newFile(t, rn, "old", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, c := range []struct {
		name       string
		code       uint32
		cur, saved vfs.Handle
		args       []byte
		mutating   []vfs.Op
		reads      map[vfs.Op]int
	}{
		{"CREATE", codeCreate, root, nil, createOf(typeDir, nil, "d", nil), []vfs.Op{vfs.OpCreate}, map[vfs.Op]int{}},
		{"LINK", codeLink, root, f, opaque([]byte("hard")), []vfs.Op{vfs.OpLink}, map[vfs.Op]int{}},
		{"REMOVE", codeRemove, root, nil, opaque([]byte("gone")), []vfs.Op{vfs.OpUnlink}, map[vfs.Op]int{}},
		{"RENAME", codeRename, root, root, append(opaque([]byte("old")), opaque([]byte("new"))...), []vfs.Op{vfs.OpRename}, map[vfs.Op]int{}},
		{"READLINK", codeReadLink, link, nil, nil, []vfs.Op{}, map[vfs.Op]int{vfs.OpGetAttr: 1}},
	} {
		cp := newCompound(t, rn, rn.Mem.Admin(), 1)
		cp.state().Cur.FH, cp.state().Saved.FH = c.cur, c.saved
		mutating, reads, err := callsOf(t, rn, cp.members, c.code, cp.r, c.args)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if !slices.Equal(mutating, c.mutating) || !maps.Equal(reads, c.reads) {
			t.Errorf("%s made %v and read %v, want %v and reads %v", c.name, mutating, reads, c.mutating, c.reads)
		}
	}
}
