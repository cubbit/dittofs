package v4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The attribute numbers, aclflag4 bits and access-mask bits the ACL tests
// send, written from RFC 8881 sections 5.6, 5.7, 6.2.1.3 and 6.4.3.2 rather
// than taken from the package.
const (
	bitACL           = 12
	bitACLSupport    = 13
	bitDACL          = 58
	bitSACL          = 59
	bitModeSetMasked = 74
	bitModeUmask     = 81 // RFC 8275 section 3

	acl4AutoInherit = 0x1
	acl4Protected   = 0x2

	mask4Read     = 0x00000001 // ACE4_READ_DATA
	mask4Write    = 0x00000002 // ACE4_WRITE_DATA
	mask4Execute  = 0x00000020 // ACE4_EXECUTE
	mask4Reserved = 0x00200000 // a bit no right holds
	mask4Generic  = 0x10000000 // a bit Windows gives GENERIC_ALL
)

// aceBytes is an nfsace4's encoding: its type, flag and mask, and its who as
// an XDR string (RFC 8881 section 6.2.1).
func aceBytes(typ, flag, mask uint32, who string) []byte {
	return append(words(typ, flag, mask), opaque([]byte(who))...)
}

// aces is an nfsace4<>: its count, then each entry.
func aces(es ...[]byte) []byte { return append(words(uint32(len(es))), bytes.Join(es, nil)...) }

// acl41 is an nfsacl41: its aclflag4, then its entries.
func acl41(flag uint32, es ...[]byte) []byte { return append(words(flag), aces(es...)...) }

// statusROFS is NFS4ERR_ROFS (RFC 8881 section 15.1).
const statusROFS = 30

// setResult is SETATTR's result: on a success attrsset naming bits, on a
// failure the status and an empty attrsset.
func setResult(status uint32, bits ...int) []byte {
	if status != statusOK {
		return append(opHead(codeSetAttr, status), words(0)...)
	}
	return append(opHead(codeSetAttr, statusOK), bitmap(bits...)...)
}

// aclFixture is a file in the share's root owned by alice, a user the share
// grants read and write and who holds no privilege, holding an access list
// and an audit list, and the calls the tests make: alice's and the
// administrator's.
type aclFixture struct {
	rn           *adaptertest.Runner
	h            vfs.Handle
	admin, alice vfs.Call
	domain       string
}

// The fixture's lists as stored, and as NFSv4 spells them.
var (
	ownerRW   = vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.ReadData | vfs.WriteData, Who: vfs.Owner}
	auditFail = vfs.ACE{Type: vfs.ACEAudit, Flags: vfs.ACEFailedAccess, Mask: vfs.WriteData, Who: vfs.Everyone}

	ownerRWBytes   = aceBytes(ace4Allow, 0, mask4Read|mask4Write, "OWNER@")
	auditFailBytes = aceBytes(ace4Audit, ace4Failed, mask4Write, "EVERYONE@")
	// another of each, for a set that changes them.
	everyoneR      = aceBytes(ace4Allow, 0, mask4Read, "EVERYONE@")
	auditOK        = vfs.ACE{Type: vfs.ACEAudit, Flags: vfs.ACESuccessfulAccess, Mask: vfs.ReadData, Who: vfs.Everyone}
	auditOKBytes   = aceBytes(ace4Audit, ace4Successful, mask4Read, "EVERYONE@")
	everyoneRStore = vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: vfs.Everyone}
)

func newACLFixture(t *testing.T) *aclFixture {
	t.Helper()
	rn := adaptertest.NewRunner(t)
	f := &aclFixture{rn: rn, admin: rn.Mem.Admin(), alice: adaptertest.OtherUser(t, rn.Mem)}
	rn.Mem.Grant(t, rn.Mem.Store.Share.ID, f.alice.Identity.Evidence.Principal)
	sp, err := rn.Mem.Spell(t.Context(), rn.Mem.Store.Admin.Principal, vfs.SchemeOwner)
	if err != nil {
		t.Fatalf("Spell of the administrator's owner string: %v", err)
	}
	_, f.domain, _ = strings.Cut(sp.Text, "@")
	f.h = f.listed(t, "f")
	return f
}

// listed is a new file owned by alice, holding the fixture's two lists.
func (f *aclFixture) listed(t *testing.T, name string) vfs.Handle {
	t.Helper()
	h := f.file(t, name)
	setFile(t, f.rn, h, vfs.Attrs{}.WithOwner(f.alice.Identity.Evidence.Principal))
	f.set(t, h, vfs.ACLSet{
		ACL:   vfs.ACL{Entries: []vfs.ACE{ownerRW}, Audit: []vfs.ACE{auditFail}, AuditFlags: vfs.ACLAutoInherited},
		Parts: vfs.ACLAccess | vfs.ACLAudit | vfs.ACLListFlags,
	})
	return h
}

// file is a new regular file in the share's root, made by the administrator.
func (f *aclFixture) file(t *testing.T, name string) vfs.Handle {
	t.Helper()
	return newFile(t, f.rn, name, vfs.CreateArgs{Kind: vfs.CreateRegular})
}

// set applies s to h through the service, as the administrator.
func (f *aclFixture) set(t *testing.T, h vfs.Handle, s vfs.ACLSet) {
	t.Helper()
	if _, err := f.rn.Mem.SetAttr(t.Context(), f.admin, vfs.Target{H: h}, vfs.AttrChange{ACL: &s}); err != nil {
		t.Fatalf("SetAttr of %+v: %v", s, err)
	}
}

// stored is h's whole ACL as the service holds it.
func (f *aclFixture) stored(t *testing.T, h vfs.Handle) vfs.ACL {
	t.Helper()
	a, err := f.rn.Mem.GetACL(t.Context(), f.admin, h, vfs.ACLAccess|vfs.ACLAudit|vfs.ACLListFlags)
	if err != nil {
		t.Fatalf("GetACL: %v", err)
	}
	return a
}

// setattr runs SETATTR of vals, the values of bits, on h as c, due e.
func (f *aclFixture) setattr(t *testing.T, c vfs.Call, minor core.Version, h vfs.Handle, e adaptertest.Expect, vals []byte, bits ...int) []byte {
	t.Helper()
	return member(t, f.rn, c, minor, h, codeSetAttr, append(anonymous, fattrVals(vals, bits...)...), e)
}

// getattr runs GETATTR of bits on h as c.
func (f *aclFixture) getattr(t *testing.T, c vfs.Call, minor core.Version, h vfs.Handle, bits ...int) []byte {
	t.Helper()
	return getattr(t, f.rn, c, minor, h, bits...)
}

// at is name at the fixture's NFSv4 domain.
func (f *aclFixture) at(name string) string { return name + "@" + f.domain }

// RFC 21 section 13's "§11.3 audit entries", over NFSv4.0 and NFSv4.1: as a
// non-administrator owner, sacl is refused NFS4ERR_ACCESS to GETATTR and
// SETATTR, acl reads without the audit entries, a SETATTR of acl holding
// one is NFS4ERR_ACCESS and one holding none keeps them; as the
// administrator each succeeds, acl reading the access list then the audit
// list. Each SETATTR is one SetAttr, its refusal the service's.
func TestTheAuditEntriesRow(t *testing.T) {
	f := newACLFixture(t)
	for minor := range core.Version(2) {
		h := f.listed(t, "f"+strconv.Itoa(int(minor)))
		t.Run("the owner", func(t *testing.T) {
			if got, want := f.getattr(t, f.alice, minor, h, bitACL), attrsResult([]int{bitACL}, aces(ownerRWBytes)); !bytes.Equal(got, want) {
				t.Errorf("minor %d: the owner's GETATTR of acl answered %x, want the access list alone %x", minor, got, want)
			}
			if got := f.setattr(t, f.alice, minor, h, setattrDue, aces(ownerRWBytes, auditOKBytes), bitACL); !bytes.Equal(got, setResult(statusAccess)) {
				t.Errorf("minor %d: the owner's SETATTR of acl holding an audit entry answered %x, want NFS4ERR_ACCESS", minor, got)
			}
			if got := f.stored(t, h); !slices.Equal(got.Audit, []vfs.ACE{auditFail}) {
				t.Errorf("minor %d: a refused SETATTR of acl left the audit list %+v, want %+v", minor, got.Audit, auditFail)
			}
			if got := f.setattr(t, f.alice, minor, h, setattrDue, aces(everyoneR), bitACL); !bytes.Equal(got, setResult(statusOK, bitACL)) {
				t.Errorf("minor %d: the owner's SETATTR of acl holding no audit entry answered %x, want NFS4_OK", minor, got)
			}
			if got := f.stored(t, h); !slices.Equal(got.Entries, []vfs.ACE{everyoneRStore}) || !slices.Equal(got.Audit, []vfs.ACE{auditFail}) {
				t.Errorf("minor %d: the owner's acl set stored %+v and %+v, want the access list it sent and the audit list kept", minor, got.Entries, got.Audit)
			}
			if minor == 0 {
				return
			}
			if got := f.getattr(t, f.alice, minor, h, bitSACL); !bytes.Equal(got, opHead(codeGetAttr, statusAccess)) {
				t.Errorf("minor %d: the owner's GETATTR of sacl answered %x, want NFS4ERR_ACCESS alone", minor, got)
			}
			if got := f.setattr(t, f.alice, minor, h, setattrDue, acl41(0), bitSACL); !bytes.Equal(got, setResult(statusAccess)) {
				t.Errorf("minor %d: the owner's SETATTR of an empty sacl answered %x, want NFS4ERR_ACCESS", minor, got)
			}
			if got := f.stored(t, h); !slices.Equal(got.Audit, []vfs.ACE{auditFail}) {
				t.Errorf("minor %d: a refused SETATTR of sacl left the audit list %+v", minor, got.Audit)
			}
		})
		t.Run("the administrator", func(t *testing.T) {
			if got, want := f.getattr(t, f.admin, minor, h, bitACL), attrsResult([]int{bitACL}, aces(everyoneR, auditFailBytes)); !bytes.Equal(got, want) {
				t.Errorf("minor %d: the administrator's GETATTR of acl answered %x, want the access list then the audit list %x", minor, got, want)
			}
			if got := f.setattr(t, f.admin, minor, h, setattrDue, aces(ownerRWBytes, auditOKBytes), bitACL); !bytes.Equal(got, setResult(statusOK, bitACL)) {
				t.Errorf("minor %d: the administrator's SETATTR of acl holding an audit entry answered %x, want NFS4_OK", minor, got)
			}
			if got := f.stored(t, h); !slices.Equal(got.Entries, []vfs.ACE{ownerRW}) || !slices.Equal(got.Audit, []vfs.ACE{auditOK}) || got.AuditFlags != vfs.ACLAutoInherited {
				t.Errorf("minor %d: the administrator's acl set stored %+v, want both lists as sent and the audit list's flags kept", minor, got)
			}
			if minor == 0 {
				return
			}
			if got, want := f.getattr(t, f.admin, minor, h, bitSACL), attrsResult([]int{bitSACL}, acl41(acl4AutoInherit, auditOKBytes)); !bytes.Equal(got, want) {
				t.Errorf("minor %d: the administrator's GETATTR of sacl answered %x, want %x", minor, got, want)
			}
			if got := f.setattr(t, f.admin, minor, h, setattrDue, acl41(0, auditFailBytes), bitSACL); !bytes.Equal(got, setResult(statusOK, bitSACL)) {
				t.Errorf("minor %d: the administrator's SETATTR of sacl answered %x, want NFS4_OK", minor, got)
			}
			if got := f.stored(t, h); !slices.Equal(got.Entries, []vfs.ACE{ownerRW}) || !slices.Equal(got.Audit, []vfs.ACE{auditFail}) || got.AuditFlags != 0 {
				t.Errorf("minor %d: the administrator's sacl set stored %+v, want the audit list and flags as sent, the access list kept", minor, got)
			}
		})
	}
}

// sacl is refused to an administrator calling over AUTH_SYS, whose claim
// proves nothing, as to an owner, and a VERIFY or NVERIFY of sacl by the
// owner is NFS4ERR_ACCESS, never a comparison's answer that would tell the
// audit list (RFC 21 sections 11.3 and 12, N16).
func TestTheAuditListIsNeverShownOutsideTheRight(t *testing.T) {
	f := newACLFixture(t)
	claimed := claiming(f.rn, uidOf(t, f.rn, f.rn.Mem.Store.Admin.Principal))
	if got := f.getattr(t, claimed, 1, f.h, bitSACL); !bytes.Equal(got, opHead(codeGetAttr, statusAccess)) {
		t.Errorf("the administrator's GETATTR of sacl over AUTH_SYS answered %x, want NFS4ERR_ACCESS alone", got)
	}
	sent := fattr4([]int{bitSACL}, acl41(acl4AutoInherit, auditFailBytes))
	for _, c := range []struct {
		name string
		code uint32
	}{{"VERIFY", codeVerify}, {"NVERIFY", codeNVerify}} {
		if got := member(t, f.rn, f.alice, 1, f.h, c.code, sent, adaptertest.Expect{}); !bytes.Equal(got, opHead(c.code, statusAccess)) {
			t.Errorf("the owner's %s of sacl answered %x, want NFS4ERR_ACCESS", c.name, got)
		}
	}
}

// RFC 21 section 13's "§11.3 ACL attributes": acl with dacl is refused
// NFS4ERR_INVAL before any call, nothing stored; mode 04750 with an acl
// stores the ACL as sent, setuid set, the permission bits the ACL's own; a
// group's name sent without the group flag is resolved as a user's and
// answered NFS4ERR_BADOWNER, with it the group (RFC 21 section 11.3).
func TestTheACLAttributesRow(t *testing.T) {
	f := newACLFixture(t)
	before := f.stored(t, f.h)
	if got := f.setattr(t, f.admin, 1, f.h, setattrRefused, append(aces(everyoneR), acl41(0, everyoneR)...), bitACL, bitDACL); !bytes.Equal(got, setResult(statusInval)) {
		t.Errorf("SETATTR of acl and dacl answered %x, want NFS4ERR_INVAL", got)
	}
	if got := f.stored(t, f.h); !sameACL(got, before) {
		t.Errorf("a refused SETATTR of acl and dacl left %+v, want %+v", got, before)
	}

	// OWNER@ read, write and execute, EVERYONE@ read: mode 0744.
	sent := aces(aceBytes(ace4Allow, 0, mask4Read|mask4Write|mask4Execute, "OWNER@"), everyoneR)
	if got := f.setattr(t, f.admin, 1, f.h, setattrDue, append(sent, words(0o4750)...), bitACL, bitMode); !bytes.Equal(got, setResult(statusOK, bitACL, bitMode)) {
		t.Errorf("SETATTR of acl and mode 04750 answered %x, want NFS4_OK", got)
	}
	want := []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData | vfs.WriteData | vfs.Execute, Who: vfs.Owner}, everyoneRStore}
	if got := f.stored(t, f.h); !slices.Equal(got.Entries, want) {
		t.Errorf("acl with mode stored %+v, want the ACL as sent, %+v", got.Entries, want)
	}
	if got := file(t, f.rn, f.h).Mode; got != 0o4744 {
		t.Errorf("acl with mode 04750 left the mode %#o, want setuid and the ACL's own 0744", got)
	}

	f.rn.Mem.AddGroup(t, "staff", 3000)
	for _, c := range []struct {
		name string
		flag uint32
		e    adaptertest.Expect
		want []byte
	}{
		{"without the group flag", 0, setattrRefused, setResult(statusBadOwner)},
		{"with the group flag", ace4Group, setattrDue, setResult(statusOK, bitACL)},
	} {
		if got := f.setattr(t, f.admin, 0, f.h, c.e, aces(aceBytes(ace4Allow, c.flag, mask4Read, f.at("staff"))), bitACL); !bytes.Equal(got, c.want) {
			t.Errorf("SETATTR of acl naming the group staff %s answered %x, want %x", c.name, got, c.want)
		}
	}
}

// A dacl holding an audit entry is refused NFS4ERR_INVAL before any call, to
// the owner and to the administrator, and the audit list stays as stored:
// the entry is never dropped and the set answered NFS4_OK (RFC 21 section
// 11.3, RFC 19 section 2.2).
func TestADaclHoldingAnAuditEntryIsRefused(t *testing.T) {
	f := newACLFixture(t)
	for _, c := range []struct {
		name string
		call vfs.Call
	}{{"the owner", f.alice}, {"the administrator", f.admin}} {
		if got := f.setattr(t, c.call, 1, f.h, setattrRefused, acl41(0, ownerRWBytes, auditOKBytes), bitDACL); !bytes.Equal(got, setResult(statusInval)) {
			t.Errorf("%s's SETATTR of a dacl holding an audit entry answered %x, want NFS4ERR_INVAL", c.name, got)
		}
		if got := f.stored(t, f.h); !slices.Equal(got.Audit, []vfs.ACE{auditFail}) {
			t.Errorf("%s's refused dacl left the audit list %+v, want %+v", c.name, got.Audit, auditFail)
		}
	}
}

// A dacl set protected keeps its flag through a later set of acl, which
// carries none, and a dacl set by the administrator leaves the audit list
// and its flags as stored, as sacl reads them; a dacl and a sacl in one
// SETATTR set both lists and both flags in its one SetAttr (RFC 21 section
// 11.3, RFC 19 section 5.1).
func TestEachListKeepsWhatASetDoesNotName(t *testing.T) {
	f := newACLFixture(t)
	both := append(acl41(acl4Protected, everyoneR), acl41(0, auditOKBytes)...)
	g := f.listed(t, "g")
	if got := f.setattr(t, f.admin, 1, g, setattrDue, both, bitDACL, bitSACL); !bytes.Equal(got, setResult(statusOK, bitDACL, bitSACL)) {
		t.Fatalf("SETATTR of dacl and sacl answered %x, want NFS4_OK", got)
	}
	want := vfs.ACL{Entries: []vfs.ACE{everyoneRStore}, Flags: vfs.ACLProtected, Audit: []vfs.ACE{auditOK}}
	if got := f.stored(t, g); !sameACL(got, want) {
		t.Errorf("dacl and sacl in one SETATTR stored %+v, want %+v", got, want)
	}
	if got := f.setattr(t, f.admin, 1, f.h, setattrDue, acl41(acl4Protected, ownerRWBytes), bitDACL); !bytes.Equal(got, setResult(statusOK, bitDACL)) {
		t.Fatalf("SETATTR of a protected dacl answered %x, want NFS4_OK", got)
	}
	if got := f.setattr(t, f.admin, 0, f.h, setattrDue, aces(everyoneR), bitACL); !bytes.Equal(got, setResult(statusOK, bitACL)) {
		t.Fatalf("SETATTR of acl answered %x, want NFS4_OK", got)
	}
	if got, want := f.getattr(t, f.admin, 1, f.h, bitDACL), attrsResult([]int{bitDACL}, acl41(acl4Protected, everyoneR)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of dacl after an acl set answered %x, want the protected flag kept, %x", got, want)
	}
	if got, want := f.getattr(t, f.admin, 1, f.h, bitSACL), attrsResult([]int{bitSACL}, acl41(acl4AutoInherit, auditFailBytes)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of sacl after a dacl set answered %x, want the audit list and its flag kept, %x", got, want)
	}
}

// Under an admission narrowed to read-only the administrator reads sacl and
// is refused setting it, NFS4ERR_ROFS, the audit list kept: writing it needs write the
// ACL in the call's ceiling (RFC 21 section 11.3, RFC 19 section 3.5).
func TestSaclUnderAReadOnlyAdmission(t *testing.T) {
	f := newACLFixture(t)
	f.rn.Mem.ReadOnly(t, f.rn.Mem.Store.Share.ID)
	if got, want := f.getattr(t, f.admin, 1, f.h, bitSACL), attrsResult([]int{bitSACL}, acl41(acl4AutoInherit, auditFailBytes)); !bytes.Equal(got, want) {
		t.Errorf("the administrator's GETATTR of sacl on a read-only share answered %x, want %x", got, want)
	}
	if got, want := f.setattr(t, f.admin, 1, f.h, setattrDue, acl41(0), bitSACL), setResult(statusROFS); !bytes.Equal(got, want) {
		t.Errorf("the administrator's SETATTR of sacl on a read-only share answered %x, want NFS4ERR_ROFS, %x", got, want)
	}
	if got := f.stored(t, f.h); !slices.Equal(got.Audit, []vfs.ACE{auditFail}) {
		t.Errorf("a refused sacl on a read-only share left the audit list %+v", got.Audit)
	}
}

// mode_set_masked changes only the bits its mask names; with mode it is
// NFS4ERR_INVAL before any call, and over NFSv4.0, which does not define it,
// NFS4ERR_ATTRNOTSUPP; beside a dacl the ACL is stored as sent and only the
// special bits come from the masked mode (RFC 8881 sections 6.2.5 and 6.4.1.3,
// RFC 21 section 11.3).
func TestModeSetMasked(t *testing.T) {
	f := newACLFixture(t)
	h := newFile(t, f.rn, "m", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if got := f.setattr(t, f.admin, 1, h, setattrDue, words(0o070, 0o070), bitModeSetMasked); !bytes.Equal(got, setResult(statusOK, bitModeSetMasked)) {
		t.Errorf("SETATTR of mode_set_masked answered %x, want NFS4_OK", got)
	}
	if got := file(t, f.rn, h).Mode; got != 0o674 {
		t.Errorf("mode_set_masked of the group bits left the mode %#o, want 0674", got)
	}
	for _, c := range []struct {
		name  string
		minor core.Version
		vals  []byte
		bits  []int
		want  uint32
	}{
		{"with mode", 1, words(0o600, 0o777, 0o777), []int{bitMode, bitModeSetMasked}, statusInval},
		{"over NFSv4.0", 0, words(0o777, 0o777), []int{bitModeSetMasked}, statusAttrNotSupp},
	} {
		if got := f.setattr(t, f.admin, c.minor, h, setattrRefused, c.vals, c.bits...); !bytes.Equal(got, setResult(c.want)) {
			t.Errorf("SETATTR of mode_set_masked %s answered %x, want %d", c.name, got, c.want)
		}
		if got := file(t, f.rn, h).Mode; got != 0o674 {
			t.Errorf("a refused mode_set_masked %s left the mode %#o, want 0674", c.name, got)
		}
	}
	dacl := acl41(0, aceBytes(ace4Allow, 0, mask4Read, "OWNER@"))
	if got := f.setattr(t, f.admin, 1, h, setattrDue, append(dacl, words(0o4777, 0o7777)...), bitDACL, bitModeSetMasked); !bytes.Equal(got, setResult(statusOK, bitDACL, bitModeSetMasked)) {
		t.Errorf("SETATTR of dacl and mode_set_masked answered %x, want NFS4_OK", got)
	}
	want := []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: vfs.Owner}}
	if got := f.stored(t, h); !slices.Equal(got.Entries, want) {
		t.Errorf("dacl with mode_set_masked stored %+v, want the dacl as sent, %+v", got.Entries, want)
	}
	if got := file(t, f.rn, h).Mode; got != 0o4400 {
		t.Errorf("dacl with mode_set_masked of 04777 left the mode %#o, want setuid and the ACL's 0400", got)
	}
}

// knfsd's NFSv4.0 GETATTR and SETATTR of acl decode and encode to the bytes
// the capture holds; the SETATTR, written here, answers knfsd's result, and a
// GETATTR then reads back the four entries nfs4_setfacl sent, in order, two
// OWNER@ entries among them, GROUP@ carrying the group flag knfsd leaves out
// (RFC 21 sections 11.3 and 11.6, RFC 19 section 5.2's round trip).
func TestACLAgainstKnfsdsCapture(t *testing.T) {
	f := newACLFixture(t)
	getCall, getReply := golden(t, "knfsd-nfs4-nfs40-acl-getattr-call"), golden(t, "knfsd-nfs4-nfs40-acl-getattr-reply")
	setCall, setReply := golden(t, "knfsd-nfs4-nfs40-acl-setattr-call"), golden(t, "knfsd-nfs4-nfs40-acl-setattr-reply")
	// Each compound is PUTFH, then GETATTR or SETATTR, the call's operation
	// code at 120 and the reply's at 44, the arguments and the result
	// running to the end.
	for _, c := range []struct {
		name string
		b    []byte
		at   int
		code uint32
	}{{"GETATTR's call", getCall, 120, codeGetAttr}, {"GETATTR's reply", getReply, 44, codeGetAttr},
		{"SETATTR's call", setCall, 120, codeSetAttr}, {"SETATTR's reply", setReply, 44, codeSetAttr}} {
		if op := binary.BigEndian.Uint32(c.b[c.at:]); op != c.code {
			t.Fatalf("%s's code at %d reads %d, want %d", c.name, c.at, op, c.code)
		}
	}
	for _, c := range []struct {
		name string
		b    []byte
		into wireValue
	}{{"GETATTR's reply", getReply[52:], &fattr{}}, {"SETATTR's arguments", setCall[124:], &setattrArgs{}}} {
		n, err := c.into.DecodeWire(c.b, 0)
		if err != nil || n != len(c.b) {
			t.Fatalf("%s decodes %d of %d bytes: %v", c.name, n, len(c.b), err)
		}
		var out resources.Buf
		if err := c.into.EncodeWire(0, &out); err != nil || !bytes.Equal(out.B, c.b) {
			t.Errorf("%s encodes again as %x, %v; the capture holds %x", c.name, out.B, err, c.b)
		}
	}
	h := f.file(t, "knfsd")
	if got, want := member(t, f.rn, f.admin, 0, h, codeSetAttr, setCall[124:], setattrDue), setReply[44:]; !bytes.Equal(got, want) {
		t.Errorf("knfsd's SETATTR of acl answered %x, knfsd %x", got, want)
	}
	sent := slices.Clone(setCall[124+16+4+4+4:])            // past the stateid, the mask and attr_vals' length
	flag := bytes.Index(sent, []byte("GROUP@")) - 4 - 4 - 4 // back past the who's length, the mask and the flag
	binary.BigEndian.PutUint32(sent[flag:], ace4Group)
	if got, want := member(t, f.rn, f.admin, 0, h, codeGetAttr, getCall[124:], adaptertest.Expect{}), attrsResult([]int{bitACL}, sent); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of acl after knfsd's SETATTR answered\n%x\nwant the entries as sent\n%x", got, want)
	}
}

// wireValue is a value the generated codec decodes and encodes.
type wireValue interface {
	DecodeWire(b []byte, v uint32) (int, error)
	EncodeWire(v uint32, out *resources.Buf) error
}

// RFC 19 section 9's "RFC 22 §11 fold", written and read over NFSv4: an
// effective OWNER@ entry followed by CREATOR OWNER's inherit-only twin, its
// who the SID's string form at the domain, is stored and read back as one
// OWNER@ entry inheriting to files and directories (RFC 21 section 11.3).
func TestTheOwnerFoldWrittenAndRead(t *testing.T) {
	f := newACLFixture(t)
	d := newFile(t, f.rn, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	pair := acl41(0, aceBytes(ace4Allow, 0, mask4Read, "OWNER@"),
		aceBytes(ace4Allow, ace4InheritOnly|ace4FileInherit|ace4DirInherit, mask4Read, f.at("S-1-3-0")))
	if got := f.setattr(t, f.admin, 1, d, setattrDue, pair, bitDACL); !bytes.Equal(got, setResult(statusOK, bitDACL)) {
		t.Fatalf("SETATTR of an owner pair answered %x, want NFS4_OK", got)
	}
	want := attrsResult([]int{bitDACL}, acl41(0, aceBytes(ace4Allow, ace4FileInherit|ace4DirInherit, mask4Read, "OWNER@")))
	if got := f.getattr(t, f.admin, 1, d, bitDACL); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of dacl after an owner pair answered %x, want the one folded entry %x", got, want)
	}
}

// RFC 19 section 9's "§2.8 count" over NFSv4: 64 effective, inheritable
// OWNER@ entries, each counting two, are stored; 65 are refused
// NFS4ERR_INVAL before any call, and the 64 stay.
func TestTheEntryLimitOverNFSv4(t *testing.T) {
	f := newACLFixture(t)
	d := newFile(t, f.rn, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	entries := func(n int) [][]byte {
		return slices.Repeat([][]byte{aceBytes(ace4Allow, ace4FileInherit|ace4DirInherit, mask4Read, "OWNER@")}, n)
	}
	if got := f.setattr(t, f.admin, 1, d, setattrDue, acl41(0, entries(64)...), bitDACL); !bytes.Equal(got, setResult(statusOK, bitDACL)) {
		t.Errorf("SETATTR of 64 inheritable OWNER@ entries answered %x, want NFS4_OK", got)
	}
	if got := f.setattr(t, f.admin, 1, d, setattrRefused, acl41(0, entries(65)...), bitDACL); !bytes.Equal(got, setResult(statusInval)) {
		t.Errorf("SETATTR of 65 inheritable OWNER@ entries answered %x, want NFS4ERR_INVAL", got)
	}
	if n := len(f.stored(t, d).Entries); n != 64 {
		t.Errorf("after the refused set the directory holds %d entries, want the 64 stored before", n)
	}
}

// RFC 19 section 9's "§5.2 deleted principal" over NFSv4: an entry naming a
// user since removed reads as the null SID at the domain, and writing back
// what was read stores the ACL without it (RFC 21 section 11.3).
func TestADeletedPrincipalOverNFSv4(t *testing.T) {
	f := newACLFixture(t)
	h := f.file(t, "g")
	bob := f.rn.Mem.AddUser(t, "bob", 1501)
	f.set(t, h, vfs.ACLSet{ACL: vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: bob}, ownerRW}}, Parts: vfs.ACLAccess | vfs.ACLListFlags})
	f.rn.Mem.RemoveUser(t, bob)
	read := acl41(0, aceBytes(ace4Allow, 0, mask4Read, f.at("S-1-0-0")), ownerRWBytes)
	if got, want := f.getattr(t, f.admin, 1, h, bitDACL), attrsResult([]int{bitDACL}, read); !bytes.Equal(got, want) {
		t.Fatalf("GETATTR of dacl naming a removed user answered %x, want the null SID's entry %x", got, want)
	}
	if got := f.setattr(t, f.admin, 1, h, setattrDue, read, bitDACL); !bytes.Equal(got, setResult(statusOK, bitDACL)) {
		t.Errorf("SETATTR of the dacl read back answered %x, want NFS4_OK", got)
	}
	if got := f.stored(t, h).Entries; !slices.Equal(got, []vfs.ACE{ownerRW}) {
		t.Errorf("writing back the dacl read stored %+v, want the null SID's entry left out, %+v", got, ownerRW)
	}
}

// RFC 19 section 9's "Z1, §2.4 masks" over NFSv4: a mask bit no right holds
// is cleared, never stored; a generic bit refuses the set NFS4ERR_INVAL
// before any call, nothing stored.
func TestMasksOverNFSv4(t *testing.T) {
	f := newACLFixture(t)
	h := f.file(t, "g")
	if got := f.setattr(t, f.admin, 1, h, setattrDue, acl41(0, aceBytes(ace4Allow, 0, mask4Read|mask4Reserved, "OWNER@")), bitDACL); !bytes.Equal(got, setResult(statusOK, bitDACL)) {
		t.Errorf("SETATTR of a mask holding a reserved bit answered %x, want NFS4_OK", got)
	}
	want := []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: vfs.Owner}}
	if got := f.stored(t, h).Entries; !slices.Equal(got, want) {
		t.Errorf("a mask holding a reserved bit stored %+v, want the bit cleared, %+v", got, want)
	}
	if got := f.setattr(t, f.admin, 1, h, setattrRefused, acl41(0, aceBytes(ace4Allow, 0, mask4Read|mask4Generic, "EVERYONE@")), bitDACL); !bytes.Equal(got, setResult(statusInval)) {
		t.Errorf("SETATTR of a mask holding a generic bit answered %x, want NFS4ERR_INVAL", got)
	}
	if got := f.stored(t, h).Entries; !slices.Equal(got, want) {
		t.Errorf("a refused generic bit left %+v, want %+v", got, want)
	}
}

// RFC 19 section 9's "Z9" and "§2.7 stored order" over NFSv4: every kind of
// principal an entry names is read with RFC 21 section 11.3's who on a
// proven call, the group flag on a group and GROUP@ alone; and entries of
// both kinds, interleaved, read back in the order they were set.
func TestEveryPrincipalKindAndTheOrderReadOverNFSv4(t *testing.T) {
	f := newACLFixture(t)
	staff := f.rn.Mem.AddGroup(t, "staff", 3000)
	h := f.file(t, "g")
	kinds := []struct {
		p    vfs.Principal
		who  string
		flag uint32
	}{
		{vfs.Owner, "OWNER@", 0}, {vfs.OwnerGroup, "GROUP@", ace4Group}, {vfs.Everyone, "EVERYONE@", 0},
		{vfs.AuthenticatedUsers, "AUTHENTICATED@", 0}, {vfs.Network, "NETWORK@", 0}, {vfs.AnonymousPrincipal, "ANONYMOUS@", 0},
		{vfs.RootPrincipal, "0", 0}, {vfs.OwnerRights, f.at("S-1-3-4"), 0},
		{f.alice.Identity.Evidence.Principal, f.at("alice"), 0}, {staff, f.at("staff"), ace4Group},
	}
	var set []vfs.ACE
	var want [][]byte
	for _, k := range kinds {
		set = append(set, vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: k.p})
		want = append(want, aceBytes(ace4Allow, k.flag, mask4Read, k.who))
	}
	f.set(t, h, vfs.ACLSet{ACL: vfs.ACL{Entries: set}, Parts: vfs.ACLAccess | vfs.ACLListFlags})
	if got, w := f.getattr(t, f.admin, 1, h, bitDACL), attrsResult([]int{bitDACL}, acl41(0, want...)); !bytes.Equal(got, w) {
		t.Errorf("GETATTR of a dacl naming every kind of principal answered\n%x\nwant\n%x", got, w)
	}

	order := acl41(0, aceBytes(ace4Deny, 0, mask4Write, "EVERYONE@"), ownerRWBytes, everyoneR, aceBytes(ace4Deny, ace4Group, mask4Execute, "GROUP@"))
	if got := f.setattr(t, f.admin, 1, h, setattrDue, order, bitDACL); !bytes.Equal(got, setResult(statusOK, bitDACL)) {
		t.Fatalf("SETATTR of interleaved entries answered %x, want NFS4_OK", got)
	}
	if got, w := f.getattr(t, f.admin, 1, h, bitDACL), attrsResult([]int{bitDACL}, order); !bytes.Equal(got, w) {
		t.Errorf("GETATTR of interleaved entries answered %x, want them in the order set, %x", got, w)
	}
}

// RFC 19 section 9's "Z11" over NFSv4: a directory's acl set changes the
// directory alone, every child's Version as it was.
func TestADirectorysACLSetLeavesItsChildren(t *testing.T) {
	f := newACLFixture(t)
	d := newFile(t, f.rn, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	child, err := f.rn.Mem.Create(t.Context(), f.admin, d, []byte("c"), vfs.CreateArgs{Kind: vfs.CreateRegular})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	dir, kid := file(t, f.rn, d).Version, file(t, f.rn, child.Handle).Version
	inherit := aceBytes(ace4Allow, ace4FileInherit|ace4DirInherit, mask4Read, "EVERYONE@")
	if got := f.setattr(t, f.admin, 0, d, setattrDue, aces(ownerRWBytes, inherit), bitACL); !bytes.Equal(got, setResult(statusOK, bitACL)) {
		t.Fatalf("SETATTR of the directory's acl answered %x, want NFS4_OK", got)
	}
	if got := file(t, f.rn, d).Version; got == dir {
		t.Fatalf("the directory's Version stayed %v: the set did not land", got)
	}
	if got := file(t, f.rn, child.Handle).Version; got != kid {
		t.Errorf("the directory's acl set moved its child's Version from %v to %v", kid, got)
	}
}

// A lookup failing while a set resolves its whos fails the SETATTR with the
// lookup's error, NFS4ERR_IO, before any SetAttr, nothing stored; a Spell or
// a GetACL failing while a GETATTR spells the ACL fails it the same way,
// never leaving an entry out (RFC 19 sections 2.8 and 5.1).
func TestLookupFailuresFailTheACLAttributes(t *testing.T) {
	f := newACLFixture(t)
	h := f.file(t, "g")
	before := f.stored(t, h)
	f.rn.Faults.Fail(vfs.OpFind, vfs.ErrIO)
	if got := f.setattr(t, f.admin, 0, h, setattrRefused, aces(aceBytes(ace4Allow, 0, mask4Read, f.at("alice"))), bitACL); !bytes.Equal(got, setResult(statusIO)) {
		t.Errorf("SETATTR of acl with Find failing answered %x, want NFS4ERR_IO", got)
	}
	if got := f.stored(t, h); !sameACL(got, before) {
		t.Errorf("a SETATTR failed by Find left %+v, want %+v", got, before)
	}
	f.set(t, h, vfs.ACLSet{ACL: vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: f.alice.Identity.Evidence.Principal}}}, Parts: vfs.ACLAccess})
	for _, op := range []vfs.Op{vfs.OpSpell, vfs.OpGetACL} {
		f.rn.Faults.Fail(op, vfs.ErrIO)
		if got := f.getattr(t, f.admin, 0, h, bitACL); !bytes.Equal(got, opHead(codeGetAttr, statusIO)) {
			t.Errorf("GETATTR of acl with %v failing answered %x, want NFS4ERR_IO alone", op, got)
		}
	}
}

// The ACL fields' tags spell the constants their bounds are derived from: a
// who holds maxOwner bytes and a list sent aclDecodeMax entries, the most a
// record carries; and acl holding two lists of the stored limit, each who of
// maxOwner bytes, encodes to exactly its reply bound, so no reply passes it.
func TestTheACLBoundsHold(t *testing.T) {
	for _, c := range []struct {
		name string
		typ  reflect.Type
		fld  string
		max  int
	}{
		{"nfsace4.Who", reflect.TypeFor[nfsace4](), "Who", maxOwner},
		{"nfsacl41.ACEs", reflect.TypeFor[nfsacl41](), "ACEs", aclDecodeMax},
		{"fattr.ACL", reflect.TypeFor[fattr](), "ACL", aclDecodeMax},
	} {
		f, ok := c.typ.FieldByName(c.fld)
		if !ok || !slices.Contains(strings.Split(f.Tag.Get("xdr"), ","), fmt.Sprintf("max=%d", c.max)) {
			t.Errorf("%s's tag is %q, want max=%d", c.name, f.Tag.Get("xdr"), c.max)
		}
	}
	if aclDecodeMax*aceFixed > wire.MaxRecord {
		t.Errorf("%d entries of %d bytes pass the record's %d", aclDecodeMax, aceFixed, wire.MaxRecord)
	}
	full := make([]nfsace4, translate.ListLimit)
	for i := range full {
		full[i] = nfsace4{Who: bytes.Repeat([]byte{'w'}, maxOwner)}
	}
	a := fattr{Mask: maskOf(attrACL), ACL: append(slices.Clone(full), full...)}
	head := 3 * wire.XDRUnit // the mask's count, its one word and attr_vals' length
	if got, want := len(encoded(t, a, 0)), replyBound(maskOf(attrACL), 0); got != want || got != head+attrMax[attrACL] {
		t.Errorf("acl at its largest encodes to %d bytes, its reply bound is %d, want both %d", got, want, head+attrMax[attrACL])
	}
}

// modeUmask4 is a mode_umask4: mu_mode, then mu_umask (RFC 8275 section 3).
func modeUmask4(mode, umask uint32) []byte { return words(mode, umask) }

// made is the file name in dir as the service holds it, and whether it was
// made.
func (f *aclFixture) made(t *testing.T, dir vfs.Handle, name string) (vfs.Handle, vfs.File, bool) {
	t.Helper()
	h, file, err := f.rn.Mem.Lookup(t.Context(), f.admin, dir, []byte(name))
	return h, file, err == nil
}

// dirWith is a new directory in the share's root holding s, made by the
// administrator.
func (f *aclFixture) dirWith(t *testing.T, name string, s vfs.ACLSet) vfs.Handle {
	t.Helper()
	d := newDir(t, f.rn, name)
	f.set(t, d, s)
	return d
}

// inheritedByDir is e, inheritable by files and directories, as a new
// directory inherits it: the entry in effect, then an inherit-only copy its
// children inherit, both marked inherited (RFC 8881 section 6.4.3).
func inheritedByDir(e vfs.ACE) []vfs.ACE {
	effective, copied := e, e
	effective.Flags = e.Flags&^(vfs.ACEFileInherit|vfs.ACEDirInherit) | vfs.ACEInherited
	copied.Flags |= vfs.ACEInheritOnly | vfs.ACEInherited
	return []vfs.ACE{effective, copied}
}

// RFC 21 section 13's "App. B mode_umask" on CREATE, over NFSv4.2: a
// directory made with mu_mode 0777 and mu_umask 022 where nothing is
// inherited is 0755; under a parent whose ACL holds an inheritable entry
// granting GROUP@ read, write and execute, the umask is ignored, the
// directory's group bits read write, and its list holds the inherited entry
// alone; under a parent holding only a directory-inherit entry, a FIFO, which
// inherits none, made with 0666 and 022 is 0644, as is one under a parent
// holding only an inheritable audit entry, which grants nothing on the FIFO
// that inherits it; under a parent holding only a file-inherit entry, a
// directory made with 0777 and 022 keeps it inherit-only and is 0755. Each is
// one Create.
func TestTheModeUmaskRow(t *testing.T) {
	f := newACLFixture(t)
	groupRWX := vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.ReadData | vfs.WriteData | vfs.Execute, Who: vfs.OwnerGroup}
	inheritable, dirOnly, fileOnly := groupRWX, groupRWX, groupRWX
	inheritable.Flags = vfs.ACEFileInherit | vfs.ACEDirInherit
	dirOnly.Flags = vfs.ACEDirInherit
	fileOnly.Flags = vfs.ACEFileInherit
	inheritableAudit := vfs.ACE{Type: vfs.ACEAudit, Flags: vfs.ACEFileInherit | vfs.ACEFailedAccess, Mask: vfs.WriteData, Who: vfs.Everyone}
	create := func(dir vfs.Handle, typ uint32, name string, mode uint32) vfs.File {
		t.Helper()
		got, _ := named(t, f.rn, f.admin, 2, dir, nil, codeCreate, createOf(typ, nil, name, fattrVals(modeUmask4(mode, 0o022), bitModeUmask)), dueCreate)
		if statusOf(got) != statusOK || !bytes.HasSuffix(got, bitmap(bitModeUmask)) {
			t.Fatalf("CREATE of %s with mode_umask answered %x, want NFS4_OK and attrset naming mode_umask", name, got)
		}
		_, file, _ := f.made(t, dir, name)
		return file
	}

	plain := newDir(t, f.rn, "plain")
	if got := create(plain, typeDir, "d", 0o777); got.Mode&0o7777 != 0o755 {
		t.Errorf("a directory made with mode_umask {0777, 022}, nothing inherited, has mode %o, want 755", got.Mode&0o7777)
	}

	inherits := f.dirWith(t, "inherits", vfs.ACLSet{ACL: vfs.ACL{Entries: []vfs.ACE{inheritable}}, Parts: vfs.ACLAccess})
	got := create(inherits, typeDir, "d", 0o777)
	if got.Mode&0o020 == 0 {
		t.Errorf("a directory inheriting GROUP@'s write has mode %o, want the group's write bit the umask 022 would clear", got.Mode&0o7777)
	}
	h, _, _ := f.made(t, inherits, "d")
	acl := f.stored(t, h)
	if want := inheritedByDir(inheritable); !slices.Equal(acl.Entries, want) {
		t.Errorf("a directory made with mode_umask under an inheritable entry holds %+v, want the inherited entry alone, %+v", acl.Entries, want)
	}

	parent := f.dirWith(t, "dir-only", vfs.ACLSet{ACL: vfs.ACL{Entries: []vfs.ACE{dirOnly}}, Parts: vfs.ACLAccess})
	if got := create(parent, typeFifo, "p", 0o666); got.Mode&0o7777 != 0o644 {
		t.Errorf("a FIFO made with mode_umask {0666, 022} under a directory-inherit entry alone has mode %o, want 644", got.Mode&0o7777)
	}

	audited := f.dirWith(t, "audited", vfs.ACLSet{ACL: vfs.ACL{Audit: []vfs.ACE{inheritableAudit}}, Parts: vfs.ACLAudit})
	if got := create(audited, typeFifo, "p", 0o666); got.Mode&0o7777 != 0o644 {
		t.Errorf("a FIFO made with mode_umask {0666, 022} inheriting an audit entry alone has mode %o, want 644", got.Mode&0o7777)
	}

	parent = f.dirWith(t, "file-only", vfs.ACLSet{ACL: vfs.ACL{Entries: []vfs.ACE{fileOnly}}, Parts: vfs.ACLAccess})
	if got := create(parent, typeDir, "d", 0o777); got.Mode&0o7777 != 0o755 {
		t.Errorf("a directory made with mode_umask {0777, 022} under a file-inherit entry alone has mode %o, want 755", got.Mode&0o7777)
	}
}

// mode_umask is refused NFS4ERR_INVAL beside mode or mode_set_masked, with a
// mu_umask of 01022, past the permission bits, and in a SETATTR, and
// NFS4ERR_ATTRNOTSUPP under NFSv4.1, which does not define it; no refusal
// makes a call, and no create is made (RFC 8275 section 5, RFC 21 Appendix
// B).
func TestModeUmaskIsRefusedOutsideACreateAt42(t *testing.T) {
	f := newACLFixture(t)
	dir := newDir(t, f.rn, "d")
	mu := modeUmask4(0o755, 0o022)
	for _, c := range []struct {
		name  string
		minor core.Version
		attrs []byte
		want  uint32
	}{
		{"beside mode", 2, fattrVals(append(words(0o755), mu...), bitMode, bitModeUmask), statusInval},
		{"beside mode_set_masked", 2, fattrVals(append(words(0o755, 0o777), mu...), bitModeSetMasked, bitModeUmask), statusInval},
		{"with mu_umask 01022", 2, fattrVals(modeUmask4(0o755, 0o1022), bitModeUmask), statusInval},
		{"under NFSv4.1", 1, fattrVals(mu, bitModeUmask), statusAttrNotSupp},
	} {
		got, _ := named(t, f.rn, f.admin, c.minor, dir, nil, codeCreate, createOf(typeDir, nil, "refused", c.attrs), adaptertest.Expect{})
		if !bytes.Equal(got, opHead(codeCreate, c.want)) {
			t.Errorf("CREATE with mode_umask %s answered %x, want status %d alone", c.name, got, c.want)
		}
		if _, _, ok := f.made(t, dir, "refused"); ok {
			t.Fatalf("CREATE with mode_umask %s made the directory", c.name)
		}
	}
	if got := f.setattr(t, f.admin, 2, f.h, setattrRefused, mu, bitModeUmask); !bytes.Equal(got, setResult(statusInval)) {
		t.Errorf("SETATTR of mode_umask answered %x, want NFS4ERR_INVAL", got)
	}
}

// mode_set_masked in a CREATE's attributes is NFS4ERR_INVAL at NFSv4.1 and
// 4.2, the minor versions that define it, not taken as the whole mode: it is
// a SETATTR's alone. No refusal makes a call, and no create is made (RFC
// 8881 section 6.2.5).
func TestModeSetMaskedIsRefusedInACreate(t *testing.T) {
	f := newACLFixture(t)
	dir := newDir(t, f.rn, "d")
	for _, minor := range []core.Version{1, 2} {
		attrs := fattrVals(words(0o755, 0o777), bitModeSetMasked)
		got, _ := named(t, f.rn, f.admin, minor, dir, nil, codeCreate, createOf(typeDir, nil, "refused", attrs), adaptertest.Expect{})
		if !bytes.Equal(got, opHead(codeCreate, statusInval)) {
			t.Errorf("minor %d: CREATE with mode_set_masked answered %x, want status %d alone", minor, got, statusInval)
		}
		if _, _, ok := f.made(t, dir, "refused"); ok {
			t.Fatalf("minor %d: CREATE with mode_set_masked made the directory", minor)
		}
	}
}

// A CREATE carrying mode_umask and a dacl granting GROUP@ write data stores
// the dacl as sent, as GETATTR reads it back, and a mode whose group bits
// read write, taken from the list and not from mu_mode 0755 or its umask
// 022: the mode and the ACL agree (RFC 21 section 11.3, RFC 19 section 4.4).
func TestACreateWithADACLTakesItsModeFromTheList(t *testing.T) {
	f := newACLFixture(t)
	dir := newDir(t, f.rn, "d")
	dacl := acl41(0, aceBytes(ace4Allow, 0, mask4Read|mask4Write|mask4Execute, "OWNER@"), aceBytes(ace4Allow, ace4Group, mask4Write, "GROUP@"))
	attrs := fattrVals(append(bytes.Clone(dacl), modeUmask4(0o755, 0o022)...), bitDACL, bitModeUmask)
	got, _ := named(t, f.rn, f.admin, 2, dir, nil, codeCreate, createOf(typeDir, nil, "made", attrs), adaptertest.Expect{Call: vfs.OpCreate, NamesPrincipal: true})
	if statusOf(got) != statusOK || !bytes.HasSuffix(got, bitmap(bitDACL, bitModeUmask)) {
		t.Fatalf("CREATE with a dacl and mode_umask answered %x, want NFS4_OK and attrset naming both", got)
	}
	h, file, _ := f.made(t, dir, "made")
	if file.Mode&0o070 != 0o020 {
		t.Errorf("the directory made with a dacl granting GROUP@ write data has group bits %o, want 020 from the list", file.Mode&0o070)
	}
	if got, want := f.getattr(t, f.admin, 2, h, bitDACL), attrsResult([]int{bitDACL}, dacl); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of the new directory's dacl answered %x, want the dacl as sent %x", got, want)
	}
}

// RFC 19 section 9's "§4.4 create-time ACL", its NFS half on CREATE: a
// non-administrator's CREATE carrying an acl with no audit entry, under a
// parent with an inheritable audit entry, stores the access list as sent and
// keeps the inherited audit entry, over NFSv4.0 and NFSv4.1; its acl holding
// an audit entry, and its sacl, are NFS4ERR_ACCESS, the service's refusal,
// with nothing made; the administrator's sacl replaces the inherited list.
// Each is one Create (RFC 21 section 11.3).
func TestACreateTimeACLKeepsTheInheritedAuditList(t *testing.T) {
	f := newACLFixture(t)
	inheritedAudit := vfs.ACE{Type: vfs.ACEAudit, Flags: vfs.ACEFileInherit | vfs.ACEDirInherit | vfs.ACEFailedAccess, Mask: vfs.WriteData, Who: vfs.Everyone}
	all := vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.EntryRights, Who: vfs.Everyone}
	dir := f.dirWith(t, "d", vfs.ACLSet{ACL: vfs.ACL{Entries: []vfs.ACE{all}, Audit: []vfs.ACE{inheritedAudit}}, Parts: vfs.ACLAccess | vfs.ACLAudit})
	kept := inheritedByDir(inheritedAudit)
	create := func(c vfs.Call, minor core.Version, name string, attrs []byte, e adaptertest.Expect) []byte {
		t.Helper()
		got, _ := named(t, f.rn, c, minor, dir, nil, codeCreate, createOf(typeDir, nil, name, attrs), e)
		return got
	}
	for minor := range core.Version(2) {
		name := "acl" + strconv.Itoa(int(minor))
		if got := create(f.alice, minor, name, fattrVals(aces(ownerRWBytes), bitACL), dueCreate); statusOf(got) != statusOK {
			t.Fatalf("minor %d: the owner's CREATE with an acl holding no audit entry answered %x, want NFS4_OK", minor, got)
		}
		h, _, _ := f.made(t, dir, name)
		if got := f.stored(t, h); !slices.Equal(got.Entries, []vfs.ACE{ownerRW}) || !slices.Equal(got.Audit, kept) {
			t.Errorf("minor %d: the new directory holds %+v and audit %+v, want the access list sent and the inherited audit entry %+v", minor, got.Entries, got.Audit, kept)
		}
	}
	for _, c := range []struct {
		name  string
		minor core.Version
		attrs []byte
	}{
		{"an acl holding an audit entry", 0, fattrVals(aces(ownerRWBytes, auditOKBytes), bitACL)},
		{"a sacl", 1, fattrVals(acl41(0, auditOKBytes), bitSACL)},
	} {
		if got := create(f.alice, c.minor, "refused", c.attrs, dueCreate); !bytes.Equal(got, opHead(codeCreate, statusAccess)) {
			t.Errorf("the owner's CREATE with %s answered %x, want NFS4ERR_ACCESS alone", c.name, got)
		}
		if _, _, ok := f.made(t, dir, "refused"); ok {
			t.Fatalf("the owner's refused CREATE with %s made the directory", c.name)
		}
	}
	if got := create(f.admin, 1, "admin", fattrVals(acl41(0, auditOKBytes), bitSACL), dueCreate); statusOf(got) != statusOK {
		t.Fatalf("the administrator's CREATE with a sacl answered %x, want NFS4_OK", got)
	}
	h, _, _ := f.made(t, dir, "admin")
	if got := f.stored(t, h); !slices.Equal(got.Audit, []vfs.ACE{auditOK}) {
		t.Errorf("the administrator's CREATE with a sacl stored the audit list %+v, want the one sent %+v", got.Audit, auditOK)
	}
}

// mode_umask's field tag spells the constants exclCreat and createAttrs read:
// its attribute number and the minor version that defines it.
func TestTheModeUmaskTagSpellsItsConstants(t *testing.T) {
	f, ok := reflect.TypeFor[fattr]().FieldByName("ModeUmask")
	tag := strings.Split(f.Tag.Get("xdr"), ",")
	for _, want := range []string{fmt.Sprintf("attr=%d", attrModeUmask), fmt.Sprintf("since=%d", modeUmaskSince)} {
		if !ok || !slices.Contains(tag, want) {
			t.Errorf("fattr.ModeUmask's tag is %q, want %s", f.Tag.Get("xdr"), want)
		}
	}
}
