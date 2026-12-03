package v4

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The createmode4 values the tests spell (RFC 8881 section 18.16.1), and the
// status and attribute numbers they read beside the other files' (RFC 8881
// sections 15.1, 5.6 and 5.7): bitNotServed is an attribute this server
// serves at no minor version, the first past the mask's three words.
const (
	modeUnchecked        = 0
	modeGuarded          = 1
	modeExclusive        = 2
	modeExclusive1       = 3
	bitTimeCreate        = 50
	bitSuppattrExclcreat = 75
	bitNotServed         = 96
)

// openCreateArgs is OPEN4args by hand as openArgsOf spells it, but
// OPEN4_CREATE with how, a createhow4.
func openCreateArgs(seqid, access, deny uint32, cl vfs.ClientID, owner string, how, claim []byte) []byte {
	b := append(words(seqid, access, deny), u64(uint64(cl))...)
	b = append(b, opaque([]byte(owner))...)
	return append(append(append(b, words(openCreate)...), how...), claim...)
}

// withAttrs is the createhow4 of mode, UNCHECKED4 or GUARDED4, carrying attrs,
// a fattr4; exclusive is EXCLUSIVE4's, carrying verifier v; exclusive1 is
// EXCLUSIVE4_1's, carrying v and attrs.
func withAttrs(mode uint32, attrs []byte) []byte { return append(words(mode), attrs...) }

func exclusive(v [8]byte) []byte { return append(words(modeExclusive), v[:]...) }

func exclusive1(v [8]byte, attrs []byte) []byte {
	return append(append(words(modeExclusive1), v[:]...), attrs...)
}

// createdAs checks got is the success of an OPEN that created its file,
// written by hand: NFS4_OK, a stateid, change_info4 with atomic false and the
// directory's change before and after, the result flags rflags, attrset
// naming set and OPEN_DELEGATE_NONE; it answers the stateid's bytes.
func createdAs(t *testing.T, name string, got []byte, before, after uint64, rflags uint32, set ...int) []byte {
	t.Helper()
	head := opHead(codeOpen, statusOK)
	m := mask(set...)
	tail := append(append(append(words(0), u64(before)...), u64(after)...), words(rflags, uint32(len(m)))...)
	tail = append(append(tail, words(m...)...), words(0)...)
	at := len(head) + stateidLen
	if len(got) != at+len(tail) || !bytes.Equal(got[:len(head)], head) || !bytes.Equal(got[at:], tail) {
		t.Fatalf("%s: OPEN answered %x, want NFS4_OK, a stateid, then %x", name, got, tail)
	}
	return got[len(head):at]
}

// opening runs OPEN over args as c at minor version minor in directory dir,
// due e, and answers its result and the current filehandle it left.
func opening(t *testing.T, rn *adaptertest.Runner, c vfs.Call, minor core.Version, dir vfs.Handle, args []byte, e adaptertest.Expect) ([]byte, vfs.Handle) {
	t.Helper()
	cp := newCompound(t, rn, c, minor)
	protocol.SetFH(cp.r, dir)
	got := nfsharness.Member(t, rn, cp.members, codeOpen, cp.r, args, e)
	return got, cp.state().Cur.FH
}

// Each createmode4 asks the Open written here, at the minor versions that
// define it: UNCHECKED4 opens or creates, an existing file truncated where
// its createattrs set size to zero; GUARDED4 creates; EXCLUSIVE4 and
// EXCLUSIVE4_1 create with their verifier, the attributes left to
// createAttrs, an EXCLUSIVE4_1 taking each attribute suppattr_exclcreat
// names at its minor version, acl among them and mode_umask at NFSv4.2;
// EXCLUSIVE4_1 under NFSv4.0, or setting an attribute outside
// suppattr_exclcreat, dacl, mode_set_masked, mode_umask under NFSv4.1 or one
// not served, and a create whose claim names no file are errCreateHow (RFC
// 8881 section 18.16.3, RFC 21 section 11.3 and Appendix B).
func TestEachCreateModeAsksItsOpen(t *testing.T) {
	cur := vfs.Handle("the current filehandle")
	v := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	none := fattrVals(nil)
	mode := fattrVals(words(0o600), bitMode)
	regular := vfs.CreateArgs{Kind: vfs.CreateRegular}
	verified := vfs.CreateArgs{Kind: vfs.CreateRegular, Verifier: &v}
	cases := []struct {
		name  string
		minor core.Version
		how   []byte
		claim string
		d     vfs.Disposition
		ca    vfs.CreateArgs
		err   error
	}{
		{"UNCHECKED4", 0, withAttrs(modeUnchecked, none), "CLAIM_NULL", vfs.OpenOrCreate, regular, nil},
		{"UNCHECKED4", 1, withAttrs(modeUnchecked, mode), "CLAIM_NULL", vfs.OpenOrCreate, regular, nil},
		{"UNCHECKED4 of size 0", 1, withAttrs(modeUnchecked, fattrVals(u64(0), bitSize)), "CLAIM_NULL", vfs.OverwriteOrCreate, regular, nil},
		{"UNCHECKED4 of size 5", 1, withAttrs(modeUnchecked, fattrVals(u64(5), bitSize)), "CLAIM_NULL", vfs.OpenOrCreate, regular, nil},
		{"GUARDED4", 0, withAttrs(modeGuarded, mode), "CLAIM_NULL", vfs.CreateNew, regular, nil},
		{"GUARDED4 of size 0", 1, withAttrs(modeGuarded, fattrVals(u64(0), bitSize)), "CLAIM_NULL", vfs.CreateNew, regular, nil},
		{"EXCLUSIVE4", 0, exclusive(v), "CLAIM_NULL", vfs.CreateNew, verified, nil},
		{"EXCLUSIVE4", 1, exclusive(v), "CLAIM_NULL", vfs.CreateNew, verified, nil},
		{"EXCLUSIVE4_1 with mode", 1, exclusive1(v, mode), "CLAIM_NULL", vfs.CreateNew, verified, nil},
		{"EXCLUSIVE4_1 with owner and times", 1, exclusive1(v, fattrVals(append(append(opaque([]byte("0")), opaque([]byte("0"))...), append(serverTime, serverTime...)...), bitOwner, bitOwnerGroup, bitTimeAccessSet, bitTimeModifySet)), "CLAIM_NULL", vfs.CreateNew, verified, nil},
		{"EXCLUSIVE4_1 with acl", 1, exclusive1(v, fattrVals(aces(everyoneR), bitACL)), "CLAIM_NULL", vfs.CreateNew, verified, nil},
		{"EXCLUSIVE4_1 with mode_umask", 2, exclusive1(v, fattrVals(modeUmask4(0o644, 0o022), bitModeUmask)), "CLAIM_NULL", vfs.CreateNew, verified, nil},
		{"EXCLUSIVE4_1 under NFSv4.0", 0, exclusive1(v, none), "CLAIM_NULL", 0, vfs.CreateArgs{}, errCreateHow},
		{"EXCLUSIVE4_1 with dacl", 1, exclusive1(v, fattrVals(acl41(0, everyoneR), bitDACL)), "CLAIM_NULL", 0, vfs.CreateArgs{}, errCreateHow},
		{"EXCLUSIVE4_1 with mode_set_masked", 2, exclusive1(v, fattrVals(words(0o640, 0o007), bitModeSetMasked)), "CLAIM_NULL", 0, vfs.CreateArgs{}, errCreateHow},
		{"EXCLUSIVE4_1 with mode_umask", 1, exclusive1(v, fattrVals(modeUmask4(0o644, 0o022), bitModeUmask)), "CLAIM_NULL", 0, vfs.CreateArgs{}, errCreateHow},
		{"EXCLUSIVE4_1 with size", 1, exclusive1(v, fattrVals(u64(0), bitSize)), "CLAIM_NULL", 0, vfs.CreateArgs{}, errCreateHow},
		{"EXCLUSIVE4_1 with time_create", 1, exclusive1(v, fattrVals(append(u64(1), words(0)...), bitTimeCreate)), "CLAIM_NULL", 0, vfs.CreateArgs{}, errCreateHow},
		{"EXCLUSIVE4_1 with suppattr_exclcreat", 1, exclusive1(v, fattrVals(words(0), bitSuppattrExclcreat)), "CLAIM_NULL", 0, vfs.CreateArgs{}, errCreateHow},
		{"EXCLUSIVE4_1 with an attribute not served", 1, exclusive1(v, fattrVals(words(0), bitNotServed)), "CLAIM_NULL", 0, vfs.CreateArgs{}, errCreateHow},
		{"UNCHECKED4 delegate cur", 1, withAttrs(modeUnchecked, none), "CLAIM_DELEGATE_CUR", vfs.OpenOrCreate, regular, nil},
		{"UNCHECKED4 delegate prev", 0, withAttrs(modeUnchecked, none), "CLAIM_DELEGATE_PREV", vfs.OpenOrCreate, regular, nil},
		{"UNCHECKED4 previous", 0, withAttrs(modeUnchecked, none), "CLAIM_PREVIOUS", 0, vfs.CreateArgs{}, errCreateHow},
		{"UNCHECKED4 fh", 1, withAttrs(modeUnchecked, none), "CLAIM_FH", 0, vfs.CreateArgs{}, errCreateHow},
		{"GUARDED4 deleg cur fh", 1, withAttrs(modeGuarded, none), "CLAIM_DELEG_CUR_FH", 0, vfs.CreateArgs{}, errCreateHow},
		{"EXCLUSIVE4 deleg prev fh", 1, exclusive(v), "CLAIM_DELEG_PREV_FH", 0, vfs.CreateArgs{}, errCreateHow},
	}
	for _, c := range cases {
		name := fmt.Sprintf("%s at minor %d", c.name, c.minor)
		var a openArgs
		if _, err := a.DecodeWire(openCreateArgs(1, accessWrite, denyNone, 0, "oo", c.how, claims[c.claim]("f")), c.minor); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		req, err := openRequest(c.minor, cur, a)
		if c.err != nil {
			if err != c.err {
				t.Errorf("%s: asks %+v, %v; want %v", name, req, err, c.err)
			}
			continue
		}
		asks := vfs.OpenRequest{Dir: cur, Name: []byte("f"), Disposition: c.d, Create: c.ca, Access: vfs.WriteData | vfs.WriteAttributes, RegularOnly: true, Reclaim: c.claim == "CLAIM_DELEGATE_PREV"}
		if err != nil || !reflect.DeepEqual(req, asks) {
			t.Errorf("%s: asks %+v, %v; want %+v", name, req, err, asks)
		}
	}
}

// An UNCHECKED4 OPEN of a missing name creates the file with its createattrs,
// translated as SETATTR's are, through one Open, and answers the directory's
// change before and after it with the attributes set; of a name that exists
// it opens the file, its createattrs unused, answering change_info4 zero and
// no attribute set, but for a size of zero, which truncates the file and is
// answered as set; a create never answers a size as set (RFC 8881 section
// 18.16.3, RFC 21 section 11.3).
func TestAnUncheckedOpenCreatesOrOpens(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	put(t, rn, f, 0, []byte("data"))
	c := onSession(t, rn, "c", 1)
	past := time.Unix(315_532_800, 123_456_789)

	before := change(t, rn, root)
	attrs := fattrVals(append(append(u64(5), words(0o640)...), clientTime(past)...), bitSize, bitMode, bitTimeModifySet)
	got, fh := opening(t, rn, c, 1, root, openCreateArgs(0, accessWrite, denyNone, 0, "oo", withAttrs(modeUnchecked, attrs), byName("n")), openDue)
	createdAs(t, "the create", got, before, change(t, rn, root), flagPOSIX, bitMode, bitTimeModifySet)
	made, nf, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), root, []byte("n"))
	if err != nil || !bytes.Equal(fh, made) || nf.Mode&0o7777 != 0o640 || !nf.Modify.Equal(past) || nf.Size != 0 {
		t.Errorf("the new file %x: mode %o, modify %v, size %d, %v; want current %x, 640, %v and 0", made, nf.Mode, nf.Modify, nf.Size, err, fh, past)
	}

	for _, w := range []struct {
		name  string
		attrs []byte
		size  int64
		set   []int
	}{
		{"a mode", fattrVals(words(0o600), bitMode), 4, nil},
		{"a size of 5", fattrVals(u64(5), bitSize), 4, nil},
		{"a size of 0", fattrVals(u64(0), bitSize), 0, []int{bitSize}},
	} {
		got, fh := opening(t, rn, c, 1, root, openCreateArgs(0, accessWrite, denyNone, 0, "oo", withAttrs(modeUnchecked, w.attrs), byName("f")), openDue)
		openedAs(t, "the open with "+w.name, got, flagPOSIX, w.set...)
		if g := file(t, rn, f); !bytes.Equal(fh, f) || g.Mode&0o7777 != 0o644 || g.Size != w.size {
			t.Errorf("the open with %s: current %x, mode %o, size %d; want %x, 644 and %d", w.name, fh, g.Mode, g.Size, f, w.size)
		}
	}
}

// An UNCHECKED4 OPEN asking read alone whose size of zero truncates its file
// holds read alone, the truncate's write right decided but not held: another
// owner's OPEN denying write beside it is granted (RFC 8881 section 18.16.3,
// RFC 21 section 11.4).
func TestATruncatingReadOpenHoldsReadAlone(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	put(t, rn, f, 0, []byte("data"))
	c := onSession(t, rn, "c", 1)
	truncating := withAttrs(modeUnchecked, fattrVals(u64(0), bitSize))
	got, _ := opening(t, rn, c, 1, root, openCreateArgs(0, accessRead, denyNone, 0, "o1", truncating, byName("f")), openDue)
	openedAs(t, "the truncating read open", got, flagPOSIX, bitSize)
	if size := file(t, rn, f).Size; size != 0 {
		t.Errorf("the file after the truncating open: size %d, want 0", size)
	}
	got, _ = opening(t, rn, c, 1, root, openArgsOf(0, accessRead, denyWrite, 0, "o2", byName("f")), openDue)
	openedAs(t, "another owner's open denying write", got, flagPOSIX)
}

// A GUARDED4 OPEN creates a missing name as UNCHECKED4 does, its owner string
// found by Find outside the one-call rule; of a name that exists it is
// NFS4ERR_EXIST, the service's refusal of the one Open; an owner no principal
// holds is NFS4ERR_BADOWNER with no Open, over NFSv4.0 through one Refuse, so
// the owner advances (RFC 8881 section 18.16.3, RFC 21 section 4.2).
func TestAGuardedOpenCreatesOrIsExist(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	alice := adaptertest.OtherUser(t, rn.Mem).Identity.Evidence.Principal
	owner, err := rn.Mem.Spell(t.Context(), alice, vfs.SchemeOwner)
	if err != nil {
		t.Fatalf("Spell alice: %v", err)
	}
	c := onSession(t, rn, "c", 1)
	attrs := fattrVals(append(words(0o604), opaque([]byte(owner.Text))...), bitMode, bitOwner)
	before := change(t, rn, root)
	got, _ := opening(t, rn, c, 1, root, openCreateArgs(0, accessRead, denyNone, 0, "oo", withAttrs(modeGuarded, attrs), byName("g")), adaptertest.Expect{Call: vfs.OpOpen, NamesPrincipal: true})
	createdAs(t, "the create", got, before, change(t, rn, root), flagPOSIX, bitMode, bitOwner)
	if _, g, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), root, []byte("g")); err != nil || g.Mode&0o7777 != 0o604 || g.Owner != alice {
		t.Errorf("the new file's mode %o, owner %v, %v; want 604 and alice %v", g.Mode, g.Owner, err, alice)
	}
	got, _ = opening(t, rn, c, 1, root, openCreateArgs(0, accessRead, denyNone, 0, "oo", withAttrs(modeGuarded, fattrVals(nil)), byName("f")), openDue)
	refusedAs(t, "an existing name", got, statusExist)
	stranger := withAttrs(modeGuarded, fattrVals(opaque([]byte("nobody-here@nowhere")), bitOwner))
	got, _ = opening(t, rn, c, 1, root, openCreateArgs(0, accessRead, denyNone, 0, "oo", stranger, byName("h")), adaptertest.Expect{NamesPrincipal: true})
	refusedAs(t, "an owner no principal holds", got, statusBadOwner)
	got, _ = opening(t, rn, rn.Mem.Admin(), 0, root, openCreateArgs(1, accessRead, denyNone, nfs40(t, rn, "c40"), "oo", stranger, byName("h")), adaptertest.Expect{Call: vfs.OpRefuse, NamesPrincipal: true})
	refusedAs(t, "an owner no principal holds, over NFSv4.0", got, statusBadOwner)
}

// An EXCLUSIVE4 OPEN creates the file with its verifier in CreateVerifier,
// not in a time, and no attribute set; its retransmission answers the same
// create, the same file made current; another verifier is NFS4ERR_EXIST; the
// SETATTR the client then sends clears the verifier, after which the
// retransmission is NFS4ERR_EXIST (RFC 8881 sections 18.16.3 and 18.16.4, RFC
// 21 section 11.3).
func TestAnExclusiveOpensRetransmissionAnswersTheCreate(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	c := onSession(t, rn, "c", 1)
	v := [8]byte{0x7f, 1, 2, 3, 0x7f, 4, 5, 6}
	args := openCreateArgs(0, accessWrite, denyNone, 0, "oo", exclusive(v), byName("x"))

	before := change(t, rn, root)
	got, made := opening(t, rn, c, 1, root, args, openDue)
	after := change(t, rn, root)
	createdAs(t, "the create", got, before, after, flagPOSIX)
	x := file(t, rn, made)
	if !bytes.Equal(x.CreateVerifier, v[:]) || !x.Access.Equal(x.Birth) || !x.Modify.Equal(x.Birth) {
		t.Errorf("the new file's verifier %x, access %v, modify %v; want %x and both its birth, %v", x.CreateVerifier, x.Access, x.Modify, v, x.Birth)
	}
	got, again := opening(t, rn, c, 1, root, args, openDue)
	s := createdAs(t, "the retransmission", got, after, after, flagPOSIX)
	if !bytes.Equal(again, made) {
		t.Errorf("the retransmission made %x current, want %x", again, made)
	}
	other := v
	other[0]++
	got, _ = opening(t, rn, c, 1, root, openCreateArgs(0, accessWrite, denyNone, 0, "oo", exclusive(other), byName("x")), openDue)
	refusedAs(t, "another verifier", got, statusExist)

	if got := member(t, rn, c, 1, made, codeSetAttr, append(bytes.Clone(s), fattrVals(words(0o644), bitMode)...), setattrDue); statusOf(got) != statusOK {
		t.Fatalf("the SETATTR after the create answered %x", got)
	}
	if x := file(t, rn, made); x.CreateVerifier != nil || x.Mode&0o7777 != 0o644 {
		t.Errorf("after the SETATTR: verifier %x, mode %o; want none and 644", x.CreateVerifier, x.Mode)
	}
	got, _ = opening(t, rn, c, 1, root, args, openDue)
	refusedAs(t, "the retransmission after the SETATTR", got, statusExist)
}

// An EXCLUSIVE4_1 OPEN creates the file with the attributes it carries,
// applied by the create's own transaction, which leaves the verifier in
// place, and answers them as set; an attribute outside suppattr_exclcreat, a
// size or one not served, is NFS4ERR_INVAL with no call (RFC 8881 section
// 18.16.3, RFC 21 section 11.3).
func TestAnExclusive41OpenSetsItsAttributesAndKeepsItsVerifier(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	c := onSession(t, rn, "c", 1)
	v := [8]byte{0x7f, 9, 8, 7, 0x7f, 6, 5, 4}
	past := time.Unix(315_532_800, 123_456_789)
	attrs := fattrVals(append(words(0o600), clientTime(past)...), bitMode, bitTimeModifySet)
	before := change(t, rn, root)
	got, made := opening(t, rn, c, 1, root, openCreateArgs(0, accessWrite, denyNone, 0, "oo", exclusive1(v, attrs), byName("x")), openDue)
	createdAs(t, "the create", got, before, change(t, rn, root), flagPOSIX, bitMode, bitTimeModifySet)
	x := file(t, rn, made)
	if !bytes.Equal(x.CreateVerifier, v[:]) || x.Mode&0o7777 != 0o600 || !x.Modify.Equal(past) || !x.Access.Equal(x.Birth) {
		t.Errorf("the new file's verifier %x, mode %o, modify %v, access %v; want %x, 600, %v and its birth %v", x.CreateVerifier, x.Mode, x.Modify, x.Access, v, past, x.Birth)
	}
	for _, w := range []struct {
		name  string
		attrs []byte
	}{
		{"a size", fattrVals(u64(0), bitSize)},
		{"an attribute not served", fattrVals(words(0), bitNotServed)},
	} {
		got, _ := opening(t, rn, c, 1, root, openCreateArgs(0, accessWrite, denyNone, 0, "oo", exclusive1(v, w.attrs), byName("y")), adaptertest.Expect{})
		refusedAs(t, w.name, got, statusInval)
	}
}

// mode_set_masked in an UNCHECKED4 or GUARDED4 OPEN's createattrs is
// NFS4ERR_INVAL at NFSv4.1 and 4.2, the minor versions that define it, with
// no call and no file made: it is a SETATTR's alone (RFC 8881 section
// 6.2.5).
func TestModeSetMaskedIsRefusedInAnOpensCreate(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	c := onSession(t, rn, "c", 1)
	masked := fattrVals(words(0o640, 0o007), bitModeSetMasked)
	for _, mode := range []uint32{modeUnchecked, modeGuarded} {
		for _, minor := range []core.Version{1, 2} {
			name := fmt.Sprintf("createmode %d at minor %d", mode, minor)
			got, _ := opening(t, rn, c, minor, root, openCreateArgs(0, accessWrite, denyNone, 0, "oo", withAttrs(mode, masked), byName("m")), adaptertest.Expect{})
			refusedAs(t, name, got, statusInval)
			if _, _, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), root, []byte("m")); err == nil {
				t.Fatalf("%s: the refused OPEN made the file", name)
			}
		}
	}
}

// An OPEN's create applies the acl, dacl or sacl its createattrs carry in the
// create's own transaction, the new file holding the entries sent, and
// answers the attribute in attrset; EXCLUSIVE4_1 takes acl, which
// suppattr_exclcreat names, and keeps its verifier; a create carrying none
// answers none in attrset (RFC 8881 section 18.16.3, RFC 21 section 11.3).
func TestAnOpensCreateAppliesItsACL(t *testing.T) {
	f := newACLFixture(t)
	root := f.rn.Mem.Store.Root
	c := onSession(t, f.rn, "c", 1)
	v := [8]byte{0x7f, 3, 1, 4, 0x7f, 1, 5, 9}
	for _, w := range []struct {
		name, file string
		how        []byte
		set        []int
		entries    []vfs.ACE // the access list the new file holds, nil where none was sent
		audit      []vfs.ACE // its audit list, nil where none was sent
		verifier   bool      // whether the new file keeps v as its verifier
	}{
		{"a GUARDED4 acl", "acl", withAttrs(modeGuarded, fattrVals(aces(everyoneR), bitACL)), []int{bitACL}, []vfs.ACE{everyoneRStore}, nil, false},
		{"an UNCHECKED4 dacl", "dacl", withAttrs(modeUnchecked, fattrVals(acl41(0, everyoneR), bitDACL)), []int{bitDACL}, []vfs.ACE{everyoneRStore}, nil, false},
		{"an UNCHECKED4 sacl", "sacl", withAttrs(modeUnchecked, fattrVals(acl41(0, auditOKBytes), bitSACL)), []int{bitSACL}, nil, []vfs.ACE{auditOK}, false},
		{"an EXCLUSIVE4_1 acl", "excl", exclusive1(v, fattrVals(aces(everyoneR), bitACL)), []int{bitACL}, []vfs.ACE{everyoneRStore}, nil, true},
		{"a GUARDED4 mode alone", "mode", withAttrs(modeGuarded, fattrVals(words(0o600), bitMode)), []int{bitMode}, nil, nil, false},
	} {
		before := change(t, f.rn, root)
		got, made := opening(t, f.rn, c, 1, root, openCreateArgs(0, accessWrite, denyNone, 0, "oo", w.how, byName(w.file)), openDue)
		createdAs(t, w.name, got, before, change(t, f.rn, root), flagPOSIX, w.set...)
		acl := f.stored(t, made)
		switch {
		case w.entries != nil && !slices.Equal(acl.Entries, w.entries):
			t.Errorf("%s: the new file holds %+v, want the entries sent %+v", w.name, acl.Entries, w.entries)
		case w.entries == nil && slices.Contains(acl.Entries, everyoneRStore):
			t.Errorf("%s: the new file holds %+v, want no entry granting EVERYONE@ read", w.name, acl.Entries)
		}
		if w.audit != nil && !slices.Equal(acl.Audit, w.audit) {
			t.Errorf("%s: the new file's audit list is %+v, want the one sent %+v", w.name, acl.Audit, w.audit)
		}
		if x := file(t, f.rn, made); w.verifier && !bytes.Equal(x.CreateVerifier, v[:]) {
			t.Errorf("%s: the new file's verifier %x, want %x", w.name, x.CreateVerifier, v)
		}
	}
}

// A create whose claim names no file is NFS4ERR_INVAL before any call: over
// NFSv4.1 with none, over NFSv4.0 through one Refuse (RFC 8881 section
// 18.16.3).
func TestACreateNamingNoFileIsInval(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	c41 := onSession(t, rn, "c41", 1)
	cl := nfs40(t, rn, "c40")
	how := withAttrs(modeUnchecked, fattrVals(nil))
	refusedAs(t, "CLAIM_FH", member(t, rn, c41, 1, f, codeOpen, openCreateArgs(0, accessRead, denyNone, 0, "oo", how, claims["CLAIM_FH"]("")), adaptertest.Expect{}), statusInval)
	refusedAs(t, "CLAIM_PREVIOUS", member(t, rn, rn.Mem.Admin(), 0, f, codeOpen, openCreateArgs(1, accessRead, denyNone, cl, "oo", how, claims["CLAIM_PREVIOUS"]("")), refuseDue), statusInval)
}
