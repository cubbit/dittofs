package nfs

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The operations, attributes, argument values and statuses the status rows
// below send and read, beside those the other loopback tests name (RFC 7530
// sections 5.8, 13, 16.19 and 16.31).
const (
	opOpenDowngrade = 21
	opSecInfo       = 33
	attrOwnerGroup  = 37 // FATTR4_OWNER_GROUP
	longComponent   = 512
	nfs4ErrNoEnt    = 2
	nfs4ErrNotDir   = 20
	nfs4ErrInval    = 22
	nfs4ErrNameLong = 63
	nfs4ErrBadChar  = 10040
	nfs4ErrBadName  = 10041
)

// setOwner4 is SETATTR under the anonymous stateid of the owner attribute
// attr, owner or owner_group, to the string s.
func setOwner4(attr uint32, s string) []byte {
	b := append(words(codeSetAttr), make([]byte, stateidLen)...)
	b = append(b, words(ownerWords, 0, 1<<(attr%attrWord))...)
	return append(b, opaque(opaque([]byte(s)))...)
}

// secInfo4 is SECINFO of name in the current filehandle.
func secInfo4(name string) []byte {
	return append(words(opSecInfo), opaque([]byte(name))...)
}

// openDowngrade4 is OPEN_DOWNGRADE of the open stateid sid at the owner's
// seqid to access, denying nothing.
func openDowngrade4(sid []byte, seqid, access uint32) []byte {
	return append(append(words(opOpenDowngrade), sid...), words(seqid, access, shareDenyNone)...)
}

// A SETATTR of an empty owner or owner_group is NFS4ERR_INVAL, the
// zero-length string being no owner string, never NFS4ERR_BADOWNER, which
// names a well-formed one no principal holds, as knfsd answers it and pynfs
// SATT16 and SATT17 expect.
func TestLoopbackAnEmptyOwnerIsInval(t *testing.T) {
	n := newStateNode(t, only4)
	f := putFH(n.file("f", nil))
	cl := n.client40(plainUID, "owners", 1)
	for _, attr := range []struct {
		name string
		n    uint32
	}{{"owner", attrOwner}, {"owner_group", attrOwnerGroup}} {
		cl.do(f, setOwner4(attr.n, "")).want(t, "SETATTR of an empty "+attr.name, nfs4OK, nfs4ErrInval)
	}
}

// SECINFO of a name in a file is NFS4ERR_NOTDIR, and of a name a directory
// does not hold NFS4ERR_NOENT, as LOOKUP of the same name would answer (RFC
// 7530 section 16.31.4).
func TestLoopbackSecInfoJudgesItsName(t *testing.T) {
	n := newStateNode(t, only4)
	file := putFH(n.file("f", nil))
	dir := putFH(n.dir("d"))
	for minor := range uint32(2) {
		cl := n.conn(plainUID, 0)
		if minor == 1 {
			cl = n.client41(plainUID, "secinfo", 1, fewOps)
		}
		cl.do(file, secInfo4("foo")).want(t, "SECINFO in a file", nfs4OK, nfs4ErrNotDir)
		cl.do(dir, secInfo4("vapor")).want(t, "SECINFO of a missing name", nfs4OK, nfs4ErrNoEnt)
	}
}

// On a share whose minimum is a Kerberos ticket, an AUTH_SYS caller's SECINFO
// is answered the share's flavours whatever the name, a missing one and one
// in a file alike: the name is looked up only for a caller that meets the
// share's minimum (RFC 21 section 7.4).
func TestLoopbackSecInfoBelowTheMinimumAnswersTheFlavours(t *testing.T) {
	n := newStateNode(t, only4)
	file := putFH(n.file("f", nil))
	dir := putFH(n.dir("d"))
	n.mem.Admit(t, n.mem.Store.Share.ID, memory.Policy{MinProof: "ticket"})
	cl := n.conn(plainUID, 0)
	cl.do(file, secInfo4("foo")).want(t, "SECINFO in a file below the minimum", nfs4OK, nfs4OK)
	cl.do(dir, secInfo4("vapor")).want(t, "SECINFO of a missing name below the minimum", nfs4OK, nfs4OK)
}

// OPEN_DOWNGRADE to a mode no OPEN of the owner asked is NFS4ERR_INVAL,
// though the mode is within the open's: READ after one OPEN of BOTH, and
// after OPENs of WRITE and BOTH; a mode some OPENs asked between them is
// served (RFC 7530 section 16.19.4).
func TestLoopbackADowngradeToAModeNeverOpenedIsInval(t *testing.T) {
	n := newStateNode(t, only4)
	both, upgraded, served := putFH(n.file("both", nil)), putFH(n.file("upgraded", nil)), putFH(n.file("served", nil))
	cl := n.client40(plainUID, "downgrades", 1)
	root := putFH(n.mem.Store.Root)

	sid := cl.opened("both", "o1", shareAccessBoth)
	cl.do(both, openDowngrade4(sid, 3, shareAccessRead)).want(t, "OPEN_DOWNGRADE to READ after BOTH", nfs4OK, nfs4ErrInval)

	cl.opened("upgraded", "o2", shareAccessWrite)
	r := cl.do(root, open4(3, shareAccessBoth, cl.id, "o2", false, "upgraded"))
	r.want(t, "the OPEN of BOTH", nfs4OK, nfs4OK)
	cl.do(upgraded, openDowngrade4(r.stateid(t, 1), 4, shareAccessRead)).want(t, "OPEN_DOWNGRADE to READ after WRITE and BOTH", nfs4OK, nfs4ErrInval)

	cl.opened("served", "o3", shareAccessRead)
	r = cl.do(root, open4(3, shareAccessWrite, cl.id, "o3", false, "served"))
	r.want(t, "the OPEN of WRITE", nfs4OK, nfs4OK)
	cl.do(served, openDowngrade4(r.stateid(t, 1), 4, shareAccessRead)).want(t, "OPEN_DOWNGRADE to READ after READ and WRITE", nfs4OK, nfs4OK)
}

// LOOKUP in the pseudo-root of a component past the name limit is
// NFS4ERR_NAMETOOLONG, as it is in a share, not NFS4ERR_NOENT (RFC 7530
// section 16.15.5).
func TestLoopbackALongComponentInThePseudoRootIsNameTooLong(t *testing.T) {
	n := newStateNode(t, only4)
	pseudo, _, err := n.mem.Root(t.Context(), n.mem.Admin(), vfs.ShareRef{})
	if err != nil {
		t.Fatal(err)
	}
	cl := n.client40(plainUID, "lookups", 1)
	name := bytes.Repeat([]byte("a"), longComponent)
	cl.do(putFH(pseudo), append(words(opLookup), opaque(name)...)).want(t, "LOOKUP of a long component", nfs4OK, nfs4ErrNameLong)
}

// CREATE of a directory whose name holds a slash is NFS4ERR_BADNAME, the
// name being refused, not NFS4ERR_INVAL (RFC 7530 section 12.7).
func TestLoopbackACreateOfANameWithASlashIsBadName(t *testing.T) {
	n := newStateNode(t, only4)
	cl := n.client40(plainUID, "creates", 1)
	dir := putFH(n.dir("d"))
	create := func(name string) []byte {
		return append(append(words(opCreate, nf4Dir), opaque([]byte(name))...), words(0, 0)...)
	}
	cl.do(dir, create("e")).want(t, "CREATE of e", nfs4OK, nfs4OK)
	r := cl.do(dir, create("e/foo"))
	if len(r.res) != 2 || r.res[1].status != nfs4ErrBadName && r.res[1].status != nfs4ErrBadChar {
		t.Fatalf("CREATE of e/foo answered %+v, want NFS4ERR_BADNAME or NFS4ERR_BADCHAR", r.res)
	}
}
