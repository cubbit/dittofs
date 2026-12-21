package v4

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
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

// The extended attribute operations' codes and statuses, and the
// setxattr_option4 values, written from RFC 8276 sections 8.3, 8.4 and 8.1
// rather than taken from the package or from wire.
const (
	codeGetXattr    = 72
	codeSetXattr    = 73
	codeListXattrs  = 74
	codeRemoveXattr = 75

	statusNoXattr   = 10095
	statusXattr2Big = 10096

	optionEither  = 0
	optionCreate  = 1
	optionReplace = 2
)

// The store's bounds on an extended attribute, RFC 13's: a name of at most
// 255 bytes, a value of at most 64 KiB and 1024 of them a file.
const (
	storeNameMax  = 255
	storeValueMax = 64 << 10
	storeCount    = 1024
)

// capturedResultAt is where the result of the operation after PUTFH starts in
// knfsd's NFSv4.2 replies: the accepted RPC reply, the COMPOUND head with an
// empty tag, SEQUENCE's result and PUTFH's.
const capturedResultAt = replyHead + sequenceLen + resultHeader

// What each mutating xattr operation is due: its one call.
var (
	dueSetXattr    = adaptertest.Expect{Call: vfs.OpSetXattr}
	dueRemoveXattr = adaptertest.Expect{Call: vfs.OpRemoveXattr}
)

// setxattrOf is SETXATTR4args by hand.
func setxattrOf(option uint32, name, value string) []byte {
	return append(append(words(option), opaque([]byte(name))...), opaque([]byte(value))...)
}

// listxattrsOf is LISTXATTRS4args by hand.
func listxattrsOf(cookie uint64, maxcount uint32) []byte {
	return append(u64(cookie), words(maxcount)...)
}

// listed is a LISTXATTRS result by hand: NFS4_OK, the cookie, the names and
// eof.
func listed(cookie uint64, eof bool, names ...string) []byte {
	b := append(opHead(codeListXattrs, statusOK), u64(cookie)...)
	b = append(b, words(uint32(len(names)))...)
	for _, n := range names {
		b = append(b, opaque([]byte(n))...)
	}
	e := uint32(0)
	if eof {
		e = 1
	}
	return append(b, words(e)...)
}

// xattr42 runs the member code over args as c at NFSv4.2 on the current
// filehandle h, due e.
func xattr42(t *testing.T, rn *adaptertest.Runner, c vfs.Call, h vfs.Handle, code uint32, args []byte, e adaptertest.Expect) []byte {
	t.Helper()
	return member(t, rn, c, 2, h, code, args, e)
}

// stored is h's xattrs as the service holds them, read as the administrator,
// each name with its value.
func stored(t *testing.T, rn *adaptertest.Runner, h vfs.Handle) map[string]string {
	t.Helper()
	xs, err := rn.Mem.Xattrs(t.Context(), rn.Mem.Admin(), h)
	if err != nil {
		t.Fatalf("Xattrs: %v", err)
	}
	m := map[string]string{}
	for _, x := range xs {
		m[string(x.Name)] = string(x.Value)
	}
	return m
}

// setStored sets name to value on h through the service as c.
func setStored(t *testing.T, rn *adaptertest.Runner, c vfs.Call, h vfs.Handle, name, value string) {
	t.Helper()
	if _, err := rn.Mem.SetXattr(t.Context(), c, vfs.Target{H: h}, vfs.Xattr{Name: []byte(name), Value: []byte(value)}, vfs.XattrEither); err != nil {
		t.Fatalf("SetXattr %q: %v", name, err)
	}
}

// Each extended attribute row is served at NFSv4.2 alone, so the code under
// NFSv4.0 or NFSv4.1 is answered NFS4ERR_OP_ILLEGAL; each needs the current
// filehandle, is refused while draining, and SETXATTR and REMOVEXATTR, which
// change the file, are cacheable (RFC 21 sections 9.3 and 11.5).
func TestTheXattrRowsColumns(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, c := range []struct {
		code      uint32
		name      string
		cacheable bool
	}{
		{codeGetXattr, "GETXATTR", false},
		{codeSetXattr, "SETXATTR", true},
		{codeListXattrs, "LISTXATTRS", false},
		{codeRemoveXattr, "REMOVEXATTR", true},
	} {
		op := members.Ops[c.code]
		if op == nil {
			t.Errorf("no row serves %s, code %d", c.name, c.code)
			continue
		}
		if op.Name != c.name {
			t.Errorf("code %d's row is named %s, want %s", c.code, op.Name, c.name)
		}
		if want := (core.Range{First: 2, Last: 2}); op.Versions != want {
			t.Errorf("%s serves minor versions %+v, want %+v", c.name, op.Versions, want)
		}
		if op.Needs != core.NeedsFH {
			t.Errorf("%s needs %#x, want the current filehandle %#x", c.name, op.Needs, core.NeedsFH)
		}
		if op.Role != core.RoleNone {
			t.Errorf("%s's role while draining is %d, want none", c.name, op.Role)
		}
		if op.Cacheable != c.cacheable {
			t.Errorf("%s is cacheable %v, want %v", c.name, op.Cacheable, c.cacheable)
		}
		for minor := range core.Version(2) {
			if s, reply, _, _ := members.Errors.Map(core.ErrVersion, op, minor); !reply || s != core.Status(wire.NFS4ErrOpIllegal) {
				t.Errorf("%s under minor %d answers %d, reply %v; want NFS4ERR_OP_ILLEGAL", c.name, minor, s, reply)
			}
		}
	}
}

// The extended attribute operations of knfsd's NFSv4.2 captures, run in the
// captures' order on one file: SETXATTR of "dittofs" to "reference", either
// way, answers knfsd's result but its change_info4's values, atomic FALSE and
// the file's own change before and after; GETXATTR answers knfsd's result
// whole, the value; LISTXATTRS knfsd's, the one name, cookie 1 and eof; and
// REMOVEXATTR knfsd's but its change_info4, after which the file holds none
// (RFC 20 section 5.4, RFC 8276 section 8.4, RFC 21 Appendix D).
func TestTheXattrOperationsAnswerAsKnfsd(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	reply := func(op string) []byte {
		return golden(t, "knfsd-nfs4-nfs42-"+op+"-reply")[capturedResultAt:]
	}
	args := func(op string, code uint32) []byte {
		a, minor := memberArgs(t, "knfsd-nfs4-nfs42-"+op+"-call", code)
		if minor != 2 {
			t.Fatalf("the %s capture is of minor version %d, want 2", op, minor)
		}
		return a
	}
	// changed runs a change whose knfsd result is a change_info4, answering
	// atomic FALSE and the file's own change before and after.
	changed := func(op string, code uint32, due adaptertest.Expect) {
		knfsd := reply(op)[:headLen+cinfoLen]
		if !bytes.Equal(knfsd[:headLen], opHead(code, statusOK)) || binary.BigEndian.Uint32(knfsd[headLen:]) != 1 {
			t.Fatalf("%s: the captured result reads %x, want NFS4_OK and atomic TRUE", op, knfsd)
		}
		before := change(t, rn, h)
		got := xattr42(t, rn, rn.Mem.Admin(), h, code, args(op, code), due)
		want := withChange(knfsd, headLen, before, change(t, rn, h))
		binary.BigEndian.PutUint32(want[headLen:], 0) // atomic FALSE
		if !bytes.Equal(got, want) {
			t.Errorf("%s answered %x, want %x", op, got, want)
		}
		if change(t, rn, h) == before {
			t.Errorf("%s left the file's change at %d", op, before)
		}
	}

	changed("setxattr", codeSetXattr, dueSetXattr)
	if got := stored(t, rn, h); !maps.Equal(got, map[string]string{"dittofs": "reference"}) {
		t.Fatalf("after SETXATTR the file holds %v, want dittofs=reference", got)
	}
	for _, c := range []struct {
		op   string
		code uint32
	}{{"getxattr", codeGetXattr}, {"listxattrs", codeListXattrs}} {
		if got, want := xattr42(t, rn, rn.Mem.Admin(), h, c.code, args(c.op, c.code), adaptertest.Expect{}), reply(c.op); !bytes.Equal(got, want) {
			t.Errorf("%s answered %x, want knfsd's %x", c.op, got, want)
		}
	}
	changed("removexattr", codeRemoveXattr, dueRemoveXattr)
	if got := stored(t, rn, h); len(got) != 0 {
		t.Errorf("after REMOVEXATTR the file holds %v, want none", got)
	}
}

// SETXATTR's option is each XattrMode: Create sets a name that is absent and
// is NFS4ERR_EXIST for one present, Replace is NFS4ERR_NOXATTR for one absent
// and replaces one present, and Either sets both ways; GETXATTR reads back
// each value set, and a name the file does not hold is NFS4ERR_NOXATTR, never
// NFS4ERR_NOENT (RFC 8276 sections 8.4.2 and 8.4.3, RFC 21 section 11.5).
func TestSetxattrHonoursItsOption(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	admin := rn.Mem.Admin()
	value := func(name string) []byte {
		return xattr42(t, rn, admin, h, codeGetXattr, opaque([]byte(name)), adaptertest.Expect{})
	}
	got := func(v string) []byte { return append(opHead(codeGetXattr, statusOK), opaque([]byte(v))...) }
	for _, c := range []struct {
		name   string
		option uint32
		key    string
		value  string
		status uint32
		holds  string // the key's value afterwards; "" for none
	}{
		{"Create of an absent name", optionCreate, "a", "1", statusOK, "1"},
		{"Create of a present name", optionCreate, "a", "2", statusExist, "1"},
		{"Replace of an absent name", optionReplace, "b", "1", statusNoXattr, ""},
		{"Replace of a present name", optionReplace, "a", "3", statusOK, "3"},
		{"Either of an absent name", optionEither, "c", "1", statusOK, "1"},
		{"Either of a present name", optionEither, "c", "2", statusOK, "2"},
	} {
		r := xattr42(t, rn, admin, h, codeSetXattr, setxattrOf(c.option, c.key, c.value), dueSetXattr)
		if s := statusOf(r); s != c.status {
			t.Errorf("%s answered %d, want %d", c.name, s, c.status)
		}
		want := opHead(codeGetXattr, statusNoXattr)
		if c.holds != "" {
			want = got(c.holds)
		}
		if g := value(c.key); !bytes.Equal(g, want) {
			t.Errorf("after %s GETXATTR of %q answered %x, want %x", c.name, c.key, g, want)
		}
	}
}

// The option's translation is total: SETXATTR4_EITHER, _CREATE and _REPLACE
// are XattrEither, XattrCreate and XattrReplace, and every other value is a
// refusal, never a default; through the handler such a value is
// NFS4ERR_INVAL with no call. The values below 2^16, the top 2^16 and the
// boundaries between are checked (RFC 21 section 12).
func TestEveryOptionIsAModeOrARefusal(t *testing.T) {
	want := map[uint32]vfs.XattrMode{optionEither: vfs.XattrEither, optionCreate: vfs.XattrCreate, optionReplace: vfs.XattrReplace}
	check := func(o uint32) {
		m, err := xattrMode(o)
		w, ok := want[o]
		switch {
		case ok && (err != nil || m != w):
			t.Fatalf("option %d is mode %d, %v; want mode %d", o, m, err, w)
		case !ok && err != errBadOption:
			t.Fatalf("option %d is mode %d, %v; want errBadOption", o, m, err)
		}
	}
	for o := range uint32(1 << 16) {
		check(o)
	}
	for o := uint32(math.MaxUint32 - 1<<16); ; o++ {
		check(o)
		if o == math.MaxUint32 {
			break
		}
	}

	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, o := range []uint32{3, math.MaxUint32} {
		if got, want := xattr42(t, rn, rn.Mem.Admin(), h, codeSetXattr, setxattrOf(o, "a", "1"), adaptertest.Expect{}), opHead(codeSetXattr, statusInval); !bytes.Equal(got, want) {
			t.Errorf("SETXATTR of option %d answered %x, want NFS4ERR_INVAL %x", o, got, want)
		}
	}
	if got := stored(t, rn, h); len(got) != 0 {
		t.Errorf("after the refused options the file holds %v, want none", got)
	}
}

// What the service refuses a SETXATTR for is answered as RFC 8276 lists it,
// each cause its own status, and nothing is stored: an empty name and one
// holding a NUL NFS4ERR_INVAL, a name past 255 bytes NFS4ERR_NAMETOOLONG, a
// value one byte past 64 KiB NFS4ERR_XATTR2BIG, and a new name on a file
// already holding the store's count NFS4ERR_NOSPC. A value of exactly 64 KiB
// is set and GETXATTR reads it back whole, within its row's bound (RFC 21
// section 11.5, RFC 17 section 4.3).
func TestSetxattrRefusalsHaveTheirOwnStatus(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	full := newFile(t, rn, "full", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for i := range storeCount {
		setStored(t, rn, admin, full, fmt.Sprintf("n%04d", i), "v")
	}
	for _, c := range []struct {
		name   string
		file   vfs.Handle
		args   []byte
		status uint32
	}{
		{"an empty name", h, setxattrOf(optionEither, "", "v"), statusInval},
		{"a name holding a NUL", h, setxattrOf(optionEither, "a\x00b", "v"), statusInval},
		{"a name past the bound", h, setxattrOf(optionEither, strings.Repeat("a", storeNameMax+1), "v"), statusNameTooLong},
		{"a value past the bound", h, setxattrOf(optionEither, "big", strings.Repeat("v", storeValueMax+1)), statusXattr2Big},
		{"a name past the count", full, setxattrOf(optionEither, "more", "v"), statusNoSpc},
	} {
		before := stored(t, rn, c.file)
		if got, want := xattr42(t, rn, admin, c.file, codeSetXattr, c.args, dueSetXattr), opHead(codeSetXattr, c.status); !bytes.Equal(got, want) {
			t.Errorf("SETXATTR of %s answered %x, want %x", c.name, got, want)
		}
		if after := stored(t, rn, c.file); !maps.Equal(after, before) {
			t.Errorf("SETXATTR of %s left %d xattrs, want the %d before unchanged", c.name, len(after), len(before))
		}
	}

	whole := strings.Repeat("w", storeValueMax)
	if got := xattr42(t, rn, admin, h, codeSetXattr, setxattrOf(optionCreate, "whole", whole), dueSetXattr); statusOf(got) != statusOK {
		t.Fatalf("SETXATTR of a 64 KiB value answered %d, want NFS4_OK", statusOf(got))
	}
	got := xattr42(t, rn, admin, h, codeGetXattr, opaque([]byte("whole")), adaptertest.Expect{})
	if want := append(opHead(codeGetXattr, statusOK), opaque([]byte(whole))...); !bytes.Equal(got, want) {
		t.Errorf("GETXATTR of the 64 KiB value answered %s, want %s", short(got), short(want))
	}
}

// listing is the service with its Xattrs calls counted, each passed through
// unchanged.
type listing struct {
	vfs.Service
	calls int
}

func (s *listing) Xattrs(ctx context.Context, c vfs.Call, h vfs.Handle) ([]vfs.Xattr, error) {
	s.calls++
	return s.Service.Xattrs(ctx, c, h)
}

// GETXATTR and REMOVEXATTR of a name SETXATTR is refused for are refused the
// same status, GETXATTR before Xattrs: an empty name and one holding a NUL
// NFS4ERR_INVAL, and a name past 255 bytes NFS4ERR_NAMETOOLONG, never
// NFS4ERR_NOXATTR; a name of exactly 255 bytes is looked up, absent (RFC 8276
// section 8.4.5).
func TestGetxattrAndRemovexattrRefuseTheNamesSetxattrRefuses(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, c := range []struct {
		name, key string
		status    uint32
	}{
		{"an empty name", "", statusInval},
		{"a name holding a NUL", "a\x00b", statusInval},
		{"a name past the bound", strings.Repeat("a", storeNameMax+1), statusNameTooLong},
		{"a name at the bound", strings.Repeat("a", storeNameMax), statusNoXattr},
	} {
		set := statusOf(xattr42(t, rn, admin, h, codeSetXattr, setxattrOf(optionReplace, c.key, "v"), dueSetXattr))
		if got, want := xattr42(t, rn, admin, h, codeGetXattr, opaque([]byte(c.key)), adaptertest.Expect{}), opHead(codeGetXattr, c.status); !bytes.Equal(got, want) || set != c.status {
			t.Errorf("GETXATTR of %s answered %x, SETXATTR of Replace %d; want both %d", c.name, got, set, c.status)
		}
		if got, want := xattr42(t, rn, admin, h, codeRemoveXattr, opaque([]byte(c.key)), dueRemoveXattr), opHead(codeRemoveXattr, c.status); !bytes.Equal(got, want) {
			t.Errorf("REMOVEXATTR of %s answered %x, want %x, as SETXATTR answers it", c.name, got, want)
		}
		if c.status == statusNoXattr {
			continue
		}
		svc := &listing{Service: rn.Rec}
		members := Table(&Handlers{VFS: svc}).Ops[wire.ProcCompound].Members
		r := &core.Request{Call: admin, Version: 2, State: &protocol.State{Cur: protocol.Current{FH: h}}}
		nfsharness.Member(t, rn, members, codeGetXattr, r, opaque([]byte(c.key)), adaptertest.Expect{})
		if svc.calls != 0 {
			t.Errorf("GETXATTR of %s made %d Xattrs calls, want none", c.name, svc.calls)
		}
	}
}

// An extended attribute set by an SMB client through the service is read by
// GETXATTR under the same name, and names set over NFS are stored as sent,
// byte for byte: "foo" and "FOO" are two, each GETXATTR answering its own
// value and an SMB client's Xattrs listing both (RFC 21 section 9.3, RFC 8276
// section 8.1).
func TestXattrNamesAreTheRecordsSMBReaches(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	smb := smbClient(t, rn)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o600)})
	setStored(t, rn, smb, h, "fromsmb", "windows")
	if got, want := xattr42(t, rn, admin, h, codeGetXattr, opaque([]byte("fromsmb")), adaptertest.Expect{}), append(opHead(codeGetXattr, statusOK), opaque([]byte("windows"))...); !bytes.Equal(got, want) {
		t.Errorf("GETXATTR of the SMB client's xattr answered %x, want %x", got, want)
	}

	for _, kv := range [][2]string{{"foo", "lower"}, {"FOO", "upper"}} {
		if got := xattr42(t, rn, admin, h, codeSetXattr, setxattrOf(optionCreate, kv[0], kv[1]), dueSetXattr); statusOf(got) != statusOK {
			t.Fatalf("SETXATTR of %q answered %d, want NFS4_OK", kv[0], statusOf(got))
		}
	}
	for _, kv := range [][2]string{{"foo", "lower"}, {"FOO", "upper"}} {
		if got, want := xattr42(t, rn, admin, h, codeGetXattr, opaque([]byte(kv[0])), adaptertest.Expect{}), append(opHead(codeGetXattr, statusOK), opaque([]byte(kv[1]))...); !bytes.Equal(got, want) {
			t.Errorf("GETXATTR of %q answered %x, want %x", kv[0], got, want)
		}
	}
	xs, err := rn.Mem.Xattrs(t.Context(), smb, h)
	if err != nil {
		t.Fatalf("the SMB client's Xattrs: %v", err)
	}
	var names []string
	for _, x := range xs {
		names = append(names, string(x.Name))
	}
	if want := []string{"FOO", "foo", "fromsmb"}; !slices.Equal(names, want) {
		t.Errorf("the SMB client lists %q, want %q", names, want)
	}
}

// LISTXATTRS pages a static list by its cookie: of 10 names, an lxa_maxcount
// holding 4 answers 4 and the cookie the next page starts from, the last page
// at end of list, no name repeated or skipped; a cookie at or past the list's
// end, a removal between pages included, and cookies past 2^63, answers an
// empty page at end of list; an lxa_maxcount too small for the first name,
// or for the result's fixed fields, is NFS4ERR_TOOSMALL (RFC 8276 section
// 8.4.4).
func TestListxattrsPagesByItsCookie(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for i := range 10 {
		setStored(t, rn, admin, h, fmt.Sprintf("n%d", i), "v")
	}
	const (
		fixed = 8 + 4 + 4 // cookie, the names' count, eof
		entry = 4 + 4     // a two-byte name: its length and one unit
		four  = fixed + 4*entry
	)
	list := func(cookie uint64, maxcount uint32) []byte {
		return xattr42(t, rn, admin, h, codeListXattrs, listxattrsOf(cookie, maxcount), adaptertest.Expect{})
	}
	for _, c := range []struct {
		cookie uint64
		want   []byte
	}{
		{0, listed(4, false, "n0", "n1", "n2", "n3")},
		{4, listed(8, false, "n4", "n5", "n6", "n7")},
		{8, listed(10, true, "n8", "n9")},
		{10, listed(10, true)},
		{1 << 63, listed(1<<63, true)},
		{math.MaxUint64, listed(math.MaxUint64, true)},
	} {
		if got := list(c.cookie, four); !bytes.Equal(got, c.want) {
			t.Errorf("LISTXATTRS from cookie %d answered %x, want %x", c.cookie, got, c.want)
		}
	}
	if _, err := rn.Mem.RemoveXattr(t.Context(), admin, vfs.Target{H: h}, []byte("n9")); err != nil {
		t.Fatalf("RemoveXattr: %v", err)
	}
	if got, want := list(9, four), listed(9, true); !bytes.Equal(got, want) {
		t.Errorf("LISTXATTRS from cookie 9 after a removal answered %x, want %x", got, want)
	}
	for _, maxcount := range []uint32{fixed + entry - 1, fixed - 1, 0} {
		if got, want := list(0, maxcount), opHead(codeListXattrs, statusTooSmall); !bytes.Equal(got, want) {
			t.Errorf("LISTXATTRS of lxa_maxcount %d answered %x, want NFS4ERR_TOOSMALL %x", maxcount, got, want)
		}
	}
}

// REMOVEXATTR of a name the file does not hold is NFS4ERR_NOXATTR, never
// NFS4ERR_NOENT; of one it holds, its change_info4 moves with the file's own
// change (RFC 8276 section 8.4.5, RFC 21 section 11.5).
func TestRemovexattrOfAnAbsentName(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	setStored(t, rn, admin, h, "a", "1")
	if got, want := xattr42(t, rn, admin, h, codeRemoveXattr, opaque([]byte("b")), dueRemoveXattr), opHead(codeRemoveXattr, statusNoXattr); !bytes.Equal(got, want) {
		t.Errorf("REMOVEXATTR of an absent name answered %x, want %x", got, want)
	}
	before := change(t, rn, h)
	got := xattr42(t, rn, admin, h, codeRemoveXattr, opaque([]byte("a")), dueRemoveXattr)
	after := change(t, rn, h)
	want := append(opHead(codeRemoveXattr, statusOK), words(0)...)
	want = append(append(want, u64(before)...), u64(after)...)
	if after == before || !bytes.Equal(got, want) {
		t.Errorf("REMOVEXATTR of a present name answered %x, want %x, the change moving from %d", got, want, before)
	}
}

// A file removed between PUTFH and the operation is NFS4ERR_STALE on a
// REMOVEXATTR and a SETXATTR of Replace, never NFS4ERR_NOXATTR: the service
// answers a gone file ErrStale, so ErrNotFound is the name alone (RFC 21
// section 11.5).
func TestAnXattrOfARemovedFileIsStale(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	for _, c := range []struct {
		name string
		code uint32
		args []byte
		due  adaptertest.Expect
	}{
		{"REMOVEXATTR", codeRemoveXattr, opaque([]byte("a")), dueRemoveXattr},
		{"SETXATTR of Replace", codeSetXattr, setxattrOf(optionReplace, "a", "2"), dueSetXattr},
	} {
		h := newFile(t, rn, "gone", vfs.CreateArgs{Kind: vfs.CreateRegular})
		setStored(t, rn, admin, h, "a", "1")
		cp := newCompound(t, rn, admin, 2)
		cp.state().Cur.FH = h
		if _, err := rn.Mem.Unlink(t.Context(), admin, vfs.Target{H: rn.Mem.Store.Root}, []byte("gone")); err != nil {
			t.Fatalf("Unlink: %v", err)
		}
		if got, want := nfsharness.Member(t, rn, cp.members, c.code, cp.r, c.args, c.due), opHead(c.code, statusStale); !bytes.Equal(got, want) {
			t.Errorf("%s of a removed file answered %x, want NFS4ERR_STALE %x", c.name, got, want)
		}
	}
}

// Each operation reaches the file as the caller: as alice on the
// administrator's 0600 file, each of the four is NFS4ERR_ACCESS and nothing
// changes; on a 0711 file GETXATTR and LISTXATTRS are served, any mode bit
// granting the named attributes' read, and SETXATTR is NFS4ERR_ACCESS (RFC 19
// section 4.1, RFC 21 Appendix D).
func TestXattrsAreJudgedForTheCaller(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin, alice := rn.Mem.Admin(), adaptertest.OtherUser(t, rn.Mem)
	rn.Mem.Grant(t, rn.Mem.Store.Share.ID, alice.Identity.Evidence.Principal)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o600)})
	setStored(t, rn, admin, h, "a", "1")
	ops := []struct {
		name string
		code uint32
		args []byte
		due  adaptertest.Expect
	}{
		{"GETXATTR", codeGetXattr, opaque([]byte("a")), adaptertest.Expect{}},
		{"LISTXATTRS", codeListXattrs, listxattrsOf(0, 1024), adaptertest.Expect{}},
		{"SETXATTR", codeSetXattr, setxattrOf(optionEither, "a", "2"), dueSetXattr},
		{"REMOVEXATTR", codeRemoveXattr, opaque([]byte("a")), dueRemoveXattr},
	}
	for _, op := range ops {
		if got, want := xattr42(t, rn, alice, h, op.code, op.args, op.due), opHead(op.code, statusAccess); !bytes.Equal(got, want) {
			t.Errorf("%s as alice on a 0600 file answered %x, want NFS4ERR_ACCESS %x", op.name, got, want)
		}
	}
	if got := stored(t, rn, h); !maps.Equal(got, map[string]string{"a": "1"}) {
		t.Errorf("after alice's refused calls the file holds %v, want a=1", got)
	}

	setFile(t, rn, h, vfs.Attrs{}.WithMode(0o711))
	if got, want := xattr42(t, rn, alice, h, codeGetXattr, ops[0].args, ops[0].due), append(opHead(codeGetXattr, statusOK), opaque([]byte("1"))...); !bytes.Equal(got, want) {
		t.Errorf("GETXATTR as alice on a 0711 file answered %x, want %x", got, want)
	}
	if got, want := xattr42(t, rn, alice, h, codeListXattrs, ops[1].args, ops[1].due), listed(1, true, "a"); !bytes.Equal(got, want) {
		t.Errorf("LISTXATTRS as alice on a 0711 file answered %x, want %x", got, want)
	}
	if got, want := xattr42(t, rn, alice, h, codeSetXattr, ops[2].args, ops[2].due), opHead(codeSetXattr, statusAccess); !bytes.Equal(got, want) {
		t.Errorf("SETXATTR as alice on a 0711 file answered %x, want NFS4ERR_ACCESS %x", got, want)
	}
}

// Each extended attribute operation makes its one call and no other, reads
// included: GETXATTR and LISTXATTRS one Xattrs, SETXATTR one SetXattr and
// REMOVEXATTR one RemoveXattr, each change_info4 read from the WCC that call
// answers (RFC 21 Appendix D; RFC 20 section 4.3).
func TestEachXattrOperationMakesOneCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	setStored(t, rn, rn.Mem.Admin(), h, "a", "1")
	for _, c := range []struct {
		name     string
		code     uint32
		args     []byte
		mutating []vfs.Op
		reads    map[vfs.Op]int
	}{
		{"GETXATTR", codeGetXattr, opaque([]byte("a")), []vfs.Op{}, map[vfs.Op]int{vfs.OpXattrs: 1}},
		{"LISTXATTRS", codeListXattrs, listxattrsOf(0, 1024), []vfs.Op{}, map[vfs.Op]int{vfs.OpXattrs: 1}},
		{"SETXATTR", codeSetXattr, setxattrOf(optionReplace, "a", "2"), []vfs.Op{vfs.OpSetXattr}, map[vfs.Op]int{}},
		{"REMOVEXATTR", codeRemoveXattr, opaque([]byte("a")), []vfs.Op{vfs.OpRemoveXattr}, map[vfs.Op]int{}},
	} {
		cp := newCompound(t, rn, rn.Mem.Admin(), 2)
		cp.state().Cur.FH = h
		mutating, reads, err := callsOf(t, rn, cp.members, c.code, cp.r, c.args)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if !slices.Equal(mutating, c.mutating) || !maps.Equal(reads, c.reads) {
			t.Errorf("%s made %v and read %v, want %v and reads %v", c.name, mutating, reads, c.mutating, c.reads)
		}
	}
}

// LISTXATTRS's bound is lxa_maxcount clamped to the room, so a COMPOUND
// whose LISTXATTRS of 1 MiB has GETATTRs after it that would take it past
// the record cap is not refused whole: every member runs, the listing held
// to what the GETATTRs leave (RFC 21 section 2.3, RFC 20 section 4.3).
func TestAClampedListxattrsLeavesRoomForTheMembersAfterIt(t *testing.T) {
	n := budgetNode(t)
	id := n.session(t, fore(wire.MaxRecord, 0, 8))
	// Four owner strings' bounds pass the 4 KiB the cap leaves past 1 MiB.
	const getattrs = 4
	c := newLoopCompound(t, 2).sessioned(&loopSession{id: id}).op(codePutRootFH).
		raw(codeListXattrs, listxattrsOf(0, 1<<20))
	for range getattrs {
		c.raw(codeGetAttr, bitmap(bitOwner, bitOwnerGroup))
	}
	c.run(n.c, "a LISTXATTRS of 1 MiB beside four GETATTRs")
}

// The session sizes the tests below open: ca_maxresponsesize of 8 KiB, as
// pynfs's sessions ask, and of 300 bytes, which leaves a member after
// SEQUENCE and PUTFH room for less than a name of storeNameMax bytes.
const (
	smallSession = 8 << 10
	tinySession  = 300
)

// xattrSession is a node whose root holds a file f with the extended
// attributes xs, a session of it granting replies of resp bytes, and f.
func xattrSession(t *testing.T, resp uint32, xs map[string]string) (*budgetServer, *loopSession, vfs.Handle) {
	t.Helper()
	n := budgetNode(t)
	ctx, admin := t.Context(), n.mem.Admin()
	f, err := n.mem.Create(ctx, admin, n.mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for name, value := range xs {
		if _, err := n.mem.SetXattr(ctx, admin, vfs.Target{H: f.Handle}, vfs.Xattr{Name: []byte(name), Value: []byte(value)}, vfs.XattrEither); err != nil {
			t.Fatalf("SetXattr %q: %v", name, err)
		}
	}
	return n, &loopSession{id: n.session(t, fore(resp, 0, 8))}, f.Handle
}

// In a session of 8 KiB replies, far below GETXATTR's 64 KiB value bound,
// GETXATTR of a small value answers it and of a name the file does not hold
// NFS4ERR_NOXATTR, while a value past the room left is NFS4ERR_REP_TOO_BIG
// within the grant; LISTXATTRS asking 64 KiB answers every name. GETXATTR's
// bound is the room left, not the value bound, and LISTXATTRS's lxa_maxcount
// is clamped to it (RFC 8881 section 2.10.6.4, RFC 8276 sections 8.4.1 and
// 8.4.4). Catches either bound reserving more than the session grants.
func TestLoopbackXattrsFitASmallSession(t *testing.T) {
	small, large := strings.Repeat("s", 64), strings.Repeat("l", smallSession+1)
	n, s, f := xattrSession(t, smallSession, map[string]string{"small": small, "large": large})
	get := func(name string) loopReply {
		return newLoopCompound(t, 2).sessioned(s).op(codePutFH, &putfhArgs{Object: f}).
			raw(codeGetXattr, opaque([]byte(name))).do(n.c)
	}

	if r := get("small"); r.status != statusOK || len(r.results) != 2 || !bytes.Equal(r.results[1].xattr.Value, []byte(small)) {
		t.Errorf("GETXATTR of a 64-byte value in an 8 KiB session answered %d with %v, want NFS4_OK and the value", r.status, r.results)
	}
	if r := get("absent"); r.status != statusNoXattr || len(r.results) != 2 || r.results[1].status != statusNoXattr {
		t.Errorf("GETXATTR of an absent name in an 8 KiB session answered %d with %v, want NFS4ERR_NOXATTR", r.status, r.results)
	}
	r := get("large")
	if r.status != statusRepTooBig || len(r.results) != 2 || r.results[1].status != statusRepTooBig {
		t.Errorf("GETXATTR of a value past 8 KiB in an 8 KiB session answered %d with %v, want NFS4ERR_REP_TOO_BIG", r.status, r.results)
	}
	if r.size > smallSession {
		t.Errorf("the refused reply's record is %d bytes, past the grant of %d", r.size, smallSession)
	}

	l := newLoopCompound(t, 2).sessioned(s).op(codePutFH, &putfhArgs{Object: f}).
		raw(codeListXattrs, listxattrsOf(0, storeValueMax)).run(n.c, "LISTXATTRS of 64 KiB in an 8 KiB session")[1].listed
	var names []string
	for _, x := range l.Names {
		names = append(names, string(x.Name))
	}
	if want := []string{"large", "small"}; !slices.Equal(names, want) || !l.EOF {
		t.Errorf("LISTXATTRS of 64 KiB in an 8 KiB session listed %q, eof %v; want %q, eof", names, l.EOF, want)
	}
}

// In a session of 300-byte replies, a LISTXATTRS whose first name is longer
// than the room left is NFS4ERR_REP_TOO_BIG when its lxa_maxcount holds the
// name, and NFS4ERR_TOOSMALL when lxa_maxcount does not, while a GETXATTR of
// that name's short value is served (RFC 8276 section 8.4.4, RFC 8881 section
// 2.10.6.4). Catches a clamped lxa_maxcount answered as the client's own.
func TestLoopbackAListxattrsPastTheRoomIsRepTooBig(t *testing.T) {
	long := strings.Repeat("n", storeNameMax)
	n, s, f := xattrSession(t, tinySession, map[string]string{long: "1"})
	list := func(maxcount uint32) loopReply {
		return newLoopCompound(t, 2).sessioned(s).op(codePutFH, &putfhArgs{Object: f}).
			raw(codeListXattrs, listxattrsOf(0, maxcount)).do(n.c)
	}

	for _, c := range []struct {
		name     string
		maxcount uint32
		want     uint32
	}{
		{"64 KiB", storeValueMax, statusRepTooBig},
		{"32 bytes", 32, statusTooSmall},
	} {
		if r := list(c.maxcount); r.status != c.want || len(r.results) != 2 || r.results[1].status != c.want {
			t.Errorf("LISTXATTRS of %s past a %d-byte name in a %d-byte session answered %d with %v, want %d", c.name, storeNameMax, tinySession, r.status, r.results, c.want)
		}
	}
	got := newLoopCompound(t, 2).sessioned(s).op(codePutFH, &putfhArgs{Object: f}).
		raw(codeGetXattr, opaque([]byte(long))).run(n.c, "GETXATTR of a 1-byte value in a 300-byte session")
	if v := got[1].xattr.Value; string(v) != "1" {
		t.Errorf("GETXATTR in a %d-byte session answered %q, want %q", tinySession, v, "1")
	}
}

// Each limit the xattr operations' tags spell out is the constant it names:
// GETXATTR's value maxXattrValue, the names and value SETXATTR, GETXATTR and
// REMOVEXATTR take the transfer size, and LISTXATTRS's names maxListedNames
// of maxListedName bytes each.
func TestTheXattrTagsAreTheirConstants(t *testing.T) {
	for _, f := range []struct {
		typ   reflect.Type
		field string
		max   int
	}{
		{reflect.TypeFor[getxattrResOk](), "Value", maxXattrValue},
		{reflect.TypeFor[getxattrArgs](), "Name", transferSize},
		{reflect.TypeFor[setxattrArgs](), "Key", transferSize},
		{reflect.TypeFor[setxattrArgs](), "Value", transferSize},
		{reflect.TypeFor[removexattrArgs](), "Name", transferSize},
		{reflect.TypeFor[listxattrsResOk](), "Names", maxListedNames},
		{reflect.TypeFor[listedName](), "Name", maxListedName},
	} {
		want := fmt.Sprintf("max=%d", f.max)
		sf, ok := f.typ.FieldByName(f.field)
		if tag := sf.Tag.Get("xdr"); !ok || !slices.Contains(strings.Split(tag, ","), want) {
			t.Errorf("%s.%s's tag is %q, want %s", f.typ.Name(), f.field, tag, want)
		}
	}
	if maxXattrValue != storeValueMax || maxListedName != storeNameMax {
		t.Errorf("GETXATTR's value bound %d and LISTXATTRS's name bound %d, want the store's %d and %d", maxXattrValue, maxListedName, storeValueMax, storeNameMax)
	}
}
