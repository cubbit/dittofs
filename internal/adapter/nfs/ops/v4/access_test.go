package v4

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// accessTable is RFC 21 section 8.1's table written out: each ACCESS4 bit
// (RFC 8881 section 18.1, RFC 8276 section 8.4.1), the rights it reports on a
// file and on a directory, none where it has no meaning, whether one of the
// file's rights is enough, and the first minor version that defines it.
var accessTable = []struct {
	name      string
	bit       uint32
	file, dir vfs.Access
	fileAnyOf bool
	minor     core.Version
}{
	{"READ", 0x01, vfs.ReadData, vfs.ListDirectory, false, 0},
	{"LOOKUP", 0x02, 0, vfs.Execute, false, 0},
	{"MODIFY", 0x04, vfs.WriteData, vfs.AddFile | vfs.DeleteChild, false, 0},
	{"EXTEND", 0x08, vfs.AppendData | vfs.WriteData, vfs.AddFile | vfs.AddSubdirectory, true, 0},
	{"DELETE", 0x10, 0, vfs.DeleteChild, false, 0},
	{"EXECUTE", 0x20, vfs.Execute, 0, false, 0},
	{"XAREAD", 0x40, vfs.ReadNamedAttrs, vfs.ReadNamedAttrs, false, 2},
	{"XAWRITE", 0x80, vfs.WriteNamedAttrs, vfs.WriteNamedAttrs, false, 2},
	{"XALIST", 0x100, vfs.ReadNamedAttrs, vfs.ReadNamedAttrs, false, 2},
}

// grantedUser is a second user, alice, the share grants read and write, so
// what she is granted on a file is the file's to decide.
func grantedUser(t *testing.T, rn *adaptertest.Runner) vfs.Call {
	t.Helper()
	c := adaptertest.OtherUser(t, rn.Mem)
	rn.Mem.Grant(t, rn.Mem.Store.Share.ID, c.Identity.Evidence.Principal)
	return c
}

// ACCESS reports, for every bit, file type, caller and minor version, the bit
// as supported exactly where section 8.1's table gives it a right on that type
// at that version, and as granted exactly where the service grants that right,
// all of it or, for EXTEND on a file, one of it, asked of the service apart;
// every bit asked at once answers the union, and a bit no version defines is
// neither. So no bit is reported with no right, LOOKUP and DELETE never on a
// file, EXECUTE never on a directory, and an extended-attribute bit never
// before NFSv4.2 (RFC 21 section 8.1).
func TestAccessReportsTheTablesRights(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := grantedUser(t, rn)
	types := []struct {
		name string
		h    vfs.Handle
		dir  bool
	}{
		{"a file", newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o754)}), false},
		{"a directory", newFile(t, rn, "d", vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o751)}), true},
		{"a symbolic link", newFile(t, rn, "l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("f")}), false},
		{"a FIFO", newFile(t, rn, "p", vfs.CreateArgs{Kind: vfs.CreateFifo, Attrs: vfs.Attrs{}.WithMode(0o640)}), false},
	}
	callers := []struct {
		name string
		c    vfs.Call
	}{{"the administrator", rn.Mem.Admin()}, {"alice", alice}}
	for _, ty := range types {
		for _, cl := range callers {
			for minor := range core.Version(3) {
				var allSupported, allGranted uint32
				for _, row := range accessTable {
					rights, anyOf := row.file, row.fileAnyOf
					if ty.dir {
						rights, anyOf = row.dir, false
					}
					var supported, granted uint32
					if rights != 0 && minor >= row.minor {
						supported = row.bit
						g, err := rn.Mem.Access(t.Context(), cl.c, ty.h, nil, rights)
						if err != nil {
							t.Fatalf("Access: %v", err)
						}
						if g == rights || anyOf && g != 0 {
							granted = row.bit
						}
					}
					allSupported |= supported
					allGranted |= granted
					name := fmt.Sprintf("%s, %s, minor %d, %s", ty.name, cl.name, minor, row.name)
					got := member(t, rn, cl.c, minor, ty.h, codeAccess, words(row.bit), adaptertest.Expect{})
					if want := append(opHead(codeAccess, statusOK), words(supported, granted)...); !bytes.Equal(got, want) {
						t.Errorf("%s: ACCESS answered %x, want %x", name, got, want)
					}
				}
				name := fmt.Sprintf("%s, %s, minor %d, every bit", ty.name, cl.name, minor)
				got := member(t, rn, cl.c, minor, ty.h, codeAccess, words(0xffffffff), adaptertest.Expect{})
				if want := append(opHead(codeAccess, statusOK), words(allSupported, allGranted)...); !bytes.Equal(got, want) {
					t.Errorf("%s: ACCESS answered %x, want %x", name, got, want)
				}
			}
		}
	}
}

// ACCESS of knfsd's captures, every bit of NFSv4.0 and NFSv4.1 and NFSv4.2's
// with the extended-attribute bits, on a directory a caller may list and
// traverse but not change, answers knfsd's results: READ and LOOKUP granted,
// and from NFSv4.2 XAREAD and XALIST, of every bit asked but EXECUTE
// supported (RFC 20 section 5.4).
func TestAccessAnswersAsKnfsd(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := grantedUser(t, rn)
	d := newFile(t, rn, "d", vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o755)})
	// Each capture's compound: PUTFH then ACCESS over NFSv4.0, SEQUENCE ahead
	// of them from NFSv4.1. ACCESS's argument and its result's offsets.
	for _, c := range []struct {
		minor      core.Version
		arg        int
		from, till int
	}{
		{0, 108, 44, 60},
		{1, 144, 88, 104},
		{2, 144, 88, 104},
	} {
		call := golden(t, fmt.Sprintf("knfsd-nfs4-nfs4%d-access-call", c.minor))
		reply := golden(t, fmt.Sprintf("knfsd-nfs4-nfs4%d-access-reply", c.minor))
		if op := status(call[c.arg-8:]); op != codeAccess {
			t.Fatalf("minor %d: the capture's code reads %d, want ACCESS 3", c.minor, op)
		}
		got := member(t, rn, alice, c.minor, d, codeAccess, call[c.arg:c.arg+4], adaptertest.Expect{})
		if want := reply[c.from:c.till]; !bytes.Equal(got, want) {
			t.Errorf("minor %d: ACCESS answered %x, knfsd %x", c.minor, got, want)
		}
	}
}

// A GetAttr or Access the service refuses is answered its status with no
// result past it.
func TestAccessFaults(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, c := range []struct {
		name string
		op   vfs.Op
		err  error
		want uint32
	}{
		{"GetAttr stale", vfs.OpGetAttr, vfs.ErrStale, statusStale},
		{"Access delayed", vfs.OpAccess, vfs.ErrDelay, statusDelay},
	} {
		rn.Faults.Fail(c.op, c.err)
		if got, want := member(t, rn, rn.Mem.Admin(), 1, f, codeAccess, words(0x3f), adaptertest.Expect{}), opHead(codeAccess, c.want); !bytes.Equal(got, want) {
			t.Errorf("%s: ACCESS answered %x, want %x", c.name, got, want)
		}
	}
}

// SETATTR and ACCESS are served from NFSv4.0, each needs the current
// filehandle, and neither runs while draining; SETATTR, which changes the
// file, is cacheable, and ACCESS is not (RFC 8881 section 18, RFC 21 section
// 11.5).
func TestTheAttributeRowsColumns(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, c := range []struct {
		code      uint32
		name      string
		cacheable bool
	}{{codeSetAttr, "SETATTR", true}, {codeAccess, "ACCESS", false}} {
		op := members.Ops[c.code]
		if op == nil {
			t.Errorf("no row serves %s, code %d", c.name, c.code)
			continue
		}
		if op.Name != c.name || op.Versions != (core.Range{First: 0, Last: 2}) || op.Needs != core.NeedsFH || op.Role != core.RoleNone || op.Cacheable != c.cacheable {
			t.Errorf("code %d's row is %s, minor versions %+v, needs %#x, role %d, cacheable %v; want %s, 0 to 2, NeedsFH, none, %v",
				c.code, op.Name, op.Versions, op.Needs, op.Role, op.Cacheable, c.name, c.cacheable)
		}
	}
}

// ACCESS on a file an SMB client marked read-only reports neither MODIFY nor
// EXTEND, to the administrator and to alice alike, though the file's mode
// still gives both: the mask is the service's, which leaves write data and
// append data out on a marked file, not one the adapter reads off the mode.
// The same ACCESS before the marker grants both, so the marker is what takes
// them away (RFC 21 sections 8.1 and 11.3, RFC 7 section 7.9).
func TestAccessOfAReadOnlyFileGrantsNoModifyOrExtend(t *testing.T) {
	const (
		bitRead   = 0x01
		bitModify = 0x04
		bitExtend = 0x08
		asked     = bitRead | bitModify | bitExtend
	)
	rn := adaptertest.NewRunner(t)
	alice := grantedUser(t, rn)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	callers := []struct {
		name string
		c    vfs.Call
	}{{"the administrator", rn.Mem.Admin()}, {"alice", alice}}
	for _, c := range []struct {
		when    string
		marked  bool
		granted uint32
	}{{"before the marker", false, asked}, {"under the marker", true, bitRead}} {
		if c.marked {
			setFile(t, rn, h, vfs.Attrs{}.WithFlags(vfs.FlagReadOnly))
		}
		for _, cl := range callers {
			got := member(t, rn, cl.c, 1, h, codeAccess, words(asked), adaptertest.Expect{})
			if want := append(opHead(codeAccess, statusOK), words(asked, c.granted)...); !bytes.Equal(got, want) {
				t.Errorf("%s, ACCESS of READ, MODIFY and EXTEND by %s answered %x, want %x", c.when, cl.name, got, want)
			}
		}
	}
}
