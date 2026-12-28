package v4

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The operation codes, statuses and attribute number the VERIFY and NVERIFY
// tests read, written from RFC 8881 sections 16.2, 15.1 and 5.6 rather than
// taken from the package or from wire.
const (
	codeNVerify = 17
	codeVerify  = 37

	statusSame = 10009

	bitRdattrError = 11
)

// calledOps is the operations the last request's calls were, in order.
func calledOps(rn *adaptertest.Runner) []vfs.Op {
	var ops []vfs.Op
	for _, c := range rn.Rec.Calls() {
		ops = append(ops, c.Op)
	}
	return ops
}

// VERIFY answers NFS4_OK where the attributes sent are the file's and
// NFS4ERR_NOT_SAME where one differs, and NVERIFY the reverse, NFS4ERR_SAME
// and NFS4_OK, at every minor version: one attribute, two, and two of which
// one differs (RFC 8881 sections 18.31 and 18.15).
func TestVerifyAndNVerifyCompareTheFilesAttributes(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	setFile(t, rn, h, vfs.Attrs{}.WithSize(9))
	for _, c := range []struct {
		name string
		args []byte
		same bool
	}{
		{"its size", fattrVals(u64(9), bitSize), true},
		{"another size", fattrVals(u64(7), bitSize), false},
		{"its size and mode", fattrVals(append(u64(9), words(0o644)...), bitSize, bitMode), true},
		{"its size, another mode", fattrVals(append(u64(9), words(0o600)...), bitSize, bitMode), false},
		{"its type", fattrVals(words(1), bitType), true},
		{"a directory's type", fattrVals(words(2), bitType), false},
	} {
		verify, nverify := uint32(statusOK), uint32(statusSame)
		if !c.same {
			verify, nverify = statusNotSame, statusOK
		}
		for minor := range core.Version(3) {
			if got, want := member(t, rn, rn.Mem.Admin(), minor, h, codeVerify, c.args, adaptertest.Expect{}), opHead(codeVerify, verify); !bytes.Equal(got, want) {
				t.Errorf("minor %d: VERIFY of %s answered %x, want %x", minor, c.name, got, want)
			}
			if got, want := member(t, rn, rn.Mem.Admin(), minor, h, codeNVerify, c.args, adaptertest.Expect{}), opHead(codeNVerify, nverify); !bytes.Equal(got, want) {
				t.Errorf("minor %d: NVERIFY of %s answered %x, want %x", minor, c.name, got, want)
			}
		}
	}
}

// A VERIFY or NVERIFY naming a set-only attribute or rdattr_error is
// NFS4ERR_INVAL, and one naming an attribute not served at the request's
// minor version, beside mode, NFS4ERR_ATTRNOTSUPP, each before any call;
// change_attr_type, served from NFSv4.2, is compared there (RFC 8881 sections
// 18.31.4 and 18.15.4).
func TestVerifyAndNVerifyRefuseBeforeAnyCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	mode := words(0o644)
	for _, c := range []struct {
		name   string
		minor  core.Version
		args   []byte
		status uint32
	}{
		{"time_modify_set to the server's", 0, fattrVals(serverTime, bitTimeModifySet), statusInval},
		{"time_access_set to the server's beside mode", 1, fattrVals(append(mode, serverTime...), bitMode, bitTimeAccessSet), statusInval},
		{"rdattr_error NFS4_OK", 2, fattrVals(words(0), bitRdattrError), statusInval},
		{"mode_set_masked beside mode", 1, fattrVals(append(mode, words(0o777, 0o777)...), bitMode, bitModeSetMasked), statusInval},
		{"sec_label beside mode", 2, fattrVals(append(mode, opaque([]byte("label"))...), bitMode, bitSecLabel), statusAttrNotSupp},
		{"change_attr_type beside mode at 1", 1, fattrVals(append(mode, words(4)...), bitMode, bitChangeAttrType), statusAttrNotSupp},
		{"a fourth word's bit beside mode", 0, fattrVals(append(mode, words(0)...), bitMode, 96), statusAttrNotSupp},
		{"attribute 1000 beside mode", 0, fattrVals(append(mode, words(0)...), bitMode, 1000), statusAttrNotSupp},
	} {
		for _, code := range []uint32{codeVerify, codeNVerify} {
			if got, want := member(t, rn, rn.Mem.Admin(), c.minor, h, code, c.args, adaptertest.Expect{}), opHead(code, c.status); !bytes.Equal(got, want) {
				t.Errorf("operation %d of %s answered %x, want %x", code, c.name, got, want)
			}
			if ops := calledOps(rn); len(ops) != 0 {
				t.Errorf("operation %d of %s made the calls %v, want none", code, c.name, ops)
			}
		}
	}
	served := fattrVals(append(mode, words(4)...), bitMode, bitChangeAttrType)
	if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeVerify, served, adaptertest.Expect{}), opHead(codeVerify, statusOK); !bytes.Equal(got, want) {
		t.Errorf("VERIFY of mode and change_attr_type at 2 answered %x, want %x", got, want)
	}
}

// ownedByNobody is a file whose owner is a group's principal and whose group
// is a user's, so GETATTR writes each as 65534: no scheme spells either.
func ownedByNobody(t *testing.T, rn *adaptertest.Runner, name string) (vfs.Handle, vfs.File) {
	t.Helper()
	staff := rn.Mem.AddGroup(t, "staff", 3000)
	alice := adaptertest.OtherUser(t, rn.Mem)
	h := newFile(t, rn, name, vfs.CreateArgs{Kind: vfs.CreateRegular})
	setFile(t, rn, h, vfs.Attrs{}.WithOwner(staff).WithGroup(alice.Identity.Evidence.Principal))
	if got, want := getattr(t, rn, rn.Mem.Admin(), 1, h, bitOwner, bitOwnerGroup), attrsResult([]int{bitOwner, bitOwnerGroup}, opaque([]byte("65534")), opaque([]byte("65534"))); !bytes.Equal(got, want) {
		t.Fatalf("GETATTR of the owners answered %x, want %x", got, want)
	}
	return h, file(t, rn, h)
}

// An owner and group no scheme spells compare as GETATTR writes them, 65534:
// VERIFY of 65534 for both succeeds, NVERIFY of it is NFS4ERR_SAME, and
// VERIFY of the anonymous principal's other spelling, nobody's name, is
// NFS4ERR_NOT_SAME (RFC 18 section 4.5, RFC 21 section 11.3).
func TestVerifyComparesAnUnspelledOwnerAs65534(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h, _ := ownedByNobody(t, rn, "f")
	nobodies := fattrVals(append(opaque([]byte("65534")), opaque([]byte("65534"))...), bitOwner, bitOwnerGroup)
	if got, want := member(t, rn, rn.Mem.Admin(), 1, h, codeVerify, nobodies, adaptertest.Expect{}), opHead(codeVerify, statusOK); !bytes.Equal(got, want) {
		t.Errorf("VERIFY of 65534 for both answered %x, want %x", got, want)
	}
	if got, want := member(t, rn, rn.Mem.Admin(), 1, h, codeNVerify, nobodies, adaptertest.Expect{}), opHead(codeNVerify, statusSame); !bytes.Equal(got, want) {
		t.Errorf("NVERIFY of 65534 for both answered %x, want %x", got, want)
	}
	other := fattrVals(opaque([]byte("nobody@localdomain")), bitOwner)
	if got, want := member(t, rn, rn.Mem.Admin(), 1, h, codeVerify, other, adaptertest.Expect{}), opHead(codeVerify, statusNotSame); !bytes.Equal(got, want) {
		t.Errorf("VERIFY of nobody@localdomain answered %x, want %x", got, want)
	}
}

// A SETATTR sending back the 65534 GETATTR gave for an owner and a group no
// scheme spells leaves both as they were, answers both as set and still
// makes its one SetAttr, whose refusal it answers; 65534 sent for a file whose
// owner is spelled hands the file to the principal Find reads it as (RFC 18
// section 4.5, RFC 21 section 11.3).
func TestSetattrOf65534KeepsAnUnspelledOwner(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	h, before := ownedByNobody(t, rn, "f")
	args := append(anonymous, fattrVals(append(opaque([]byte("65534")), opaque([]byte("65534"))...), bitOwner, bitOwnerGroup)...)
	m := mask(bitOwner, bitOwnerGroup)
	if got, want := member(t, rn, admin, 1, h, codeSetAttr, args, setattrDue), append(opHead(codeSetAttr, statusOK), append(words(uint32(len(m))), words(m...)...)...); !bytes.Equal(got, want) {
		t.Errorf("SETATTR of 65534 answered %x, want %x", got, want)
	}
	if f := file(t, rn, h); f.Owner != before.Owner || f.Group != before.Group {
		t.Errorf("after SETATTR of 65534 the owner is %v and group %v, want them unchanged, %v and %v", f.Owner, f.Group, before.Owner, before.Group)
	}

	rn.Faults.Fail(vfs.OpSetAttr, vfs.ErrPerm)
	if got, want := member(t, rn, admin, 1, h, codeSetAttr, args, setattrDue), append(opHead(codeSetAttr, statusPerm), words(0)...); !bytes.Equal(got, want) {
		t.Errorf("SETATTR of 65534 refused ErrPerm answered %x, want %x", got, want)
	}

	spelled := newFile(t, rn, "g", vfs.CreateArgs{Kind: vfs.CreateRegular})
	anon, err := rn.Mem.Find(t.Context(), admin, vfs.Spelling{Scheme: vfs.SchemeOwner, Text: "65534"})
	if err != nil {
		t.Fatalf("Find 65534: %v", err)
	}
	if file(t, rn, spelled).Owner == anon {
		t.Fatal("a new file is owned by 65534's principal already: the case changes nothing")
	}
	got := member(t, rn, admin, 1, spelled, codeSetAttr, append(anonymous, fattrVals(opaque([]byte("65534")), bitOwner)...), setattrDue)
	if s := statusOf(got); s != statusOK {
		t.Errorf("SETATTR of 65534 on a spelled owner answered %d, want %d", s, statusOK)
	}
	if f := file(t, rn, spelled); f.Owner != anon {
		t.Errorf("after SETATTR of 65534 on a spelled owner the owner is %v, want %v", f.Owner, anon)
	}
}

// A caller who is not the owner sending back 65534 for a file whose owner
// and group GETATTR writes as 65534, the anonymous principal's or one no
// scheme spells, is judged as for any change of them, NFS4ERR_PERM, and the
// file is unchanged; the change is never left out and answered as set, as
// chown(2) refuses a non-owner even a chown to the file's own owner. The
// owner sending back its own 65534 succeeds and changes nothing.
func TestSetattrOf65534ByANonOwnerIsJudged(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	unspelled, f := ownedByNobody(t, rn, "unspelled")
	alice := rn.Mem.Admin() // ownedByNobody made the file's group adaptertest.OtherUser's alice
	alice.Identity.Protection = vfs.ProtectionNone
	alice.Identity.Evidence.Principal = f.Group
	rn.Mem.Grant(t, rn.Mem.Store.Share.ID, f.Group)
	anon, err := rn.Mem.Find(t.Context(), rn.Mem.Admin(), vfs.Spelling{Scheme: vfs.SchemeOwner, Text: "65534"})
	if err != nil {
		t.Fatalf("Find 65534: %v", err)
	}
	anonymous65534 := newFile(t, rn, "anon", vfs.CreateArgs{Kind: vfs.CreateRegular})
	setFile(t, rn, anonymous65534, vfs.Attrs{}.WithOwner(anon).WithGroup(vfs.AnonymousGroupPrincipal))
	args := append(anonymous, fattrVals(append(opaque([]byte("65534")), opaque([]byte("65534"))...), bitOwner, bitOwnerGroup)...)
	for name, h := range map[string]vfs.Handle{"owned by anonymous": anonymous65534, "owned by no spelling": unspelled} {
		before := file(t, rn, h)
		got := member(t, rn, alice, 1, h, codeSetAttr, args, setattrDue)
		if want := append(opHead(codeSetAttr, statusPerm), words(0)...); !bytes.Equal(got, want) {
			t.Errorf("a non-owner's SETATTR of 65534 on a file %s answered %x, want NFS4ERR_PERM %x", name, got, want)
		}
		if f := file(t, rn, h); f.Owner != before.Owner || f.Group != before.Group {
			t.Errorf("a non-owner's SETATTR of 65534 on a file %s left owner %v, group %v; want %v, %v", name, f.Owner, f.Group, before.Owner, before.Group)
		}
	}
	// A group-only change by a non-owner is NFS4ERR_PERM too, as chown(2)
	// answers EPERM to a chgrp the caller may not make.
	group := append(anonymous, fattrVals(opaque([]byte("65534")), bitOwnerGroup)...)
	if got, want := member(t, rn, alice, 1, anonymous65534, codeSetAttr, group, setattrDue), append(opHead(codeSetAttr, statusPerm), words(0)...); !bytes.Equal(got, want) {
		t.Errorf("a non-owner's SETATTR of owner_group 65534 answered %x, want NFS4ERR_PERM %x", got, want)
	}

	// The owner sending back its own 65534, as cp -p does, changes nothing
	// and is answered as set.
	owner := claiming(rn, 65534)
	rn.Mem.Grant(t, rn.Mem.Store.Share.ID, vfs.Everyone) // anonymous takes everyone's grant
	got := member(t, rn, owner, 1, anonymous65534, codeSetAttr, args, setattrDue)
	m := mask(bitOwner, bitOwnerGroup)
	if want := append(opHead(codeSetAttr, statusOK), append(words(uint32(len(m))), words(m...)...)...); !bytes.Equal(got, want) {
		t.Errorf("the anonymous owner's SETATTR of 65534 on its own file answered %x, want %x", got, want)
	}
	if f := file(t, rn, anonymous65534); f.Owner != anon || f.Group != vfs.AnonymousGroupPrincipal {
		t.Errorf("the owner's SETATTR of 65534 left owner %v, group %v; want %v, %v", f.Owner, f.Group, anon, vfs.AnonymousGroupPrincipal)
	}
}

// VERIFY and NVERIFY are served from NFSv4.0, each needs the current
// filehandle and, as GETATTR, only reads attributes, so each runs while
// draining and neither is cacheable (RFC 8881 section 18, RFC 21 section
// 11.5).
func TestTheVerifyRowsColumns(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, c := range []struct {
		code uint32
		name string
	}{{codeVerify, "VERIFY"}, {codeNVerify, "NVERIFY"}} {
		op := members.Ops[c.code]
		if op == nil {
			t.Errorf("no row serves %s, code %d", c.name, c.code)
			continue
		}
		if op.Name != c.name || op.Versions != (core.Range{First: 0, Last: 2}) || op.Needs != core.NeedsFH || op.Role != core.RoleContext || op.Cacheable {
			t.Errorf("code %d's row is %s, minor versions %+v, needs %#x, role %d, cacheable %v; want %s, 0 to 2, NeedsFH, context, false",
				c.code, op.Name, op.Versions, op.Needs, op.Role, op.Cacheable, c.name)
		}
	}
}
