package v4

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The operation codes and statuses the file-handle and name rows are tested
// by, written from RFC 8881 sections 16.2 and 15.1 rather than taken from the
// package or from wire.
const (
	codeGetFH         = 10
	codeLookup        = 15
	codeLookupp       = 16
	codePutFH         = 22
	codePutPubFH      = 23
	codePutRootFH     = 24
	codeRestoreFH     = 31
	codeSaveFH        = 32
	codeSecInfo       = 33
	codeSecInfoNoName = 52

	statusNotDir       = 20
	statusNameTooLong  = 63
	statusStale        = 70
	statusWrongSec     = 10016
	statusNoFileHandle = 10020
	statusRestoreFH    = 10030
	statusBadXDR       = 10036
	statusBadName      = 10041
)

// compound runs members of NFSv4's members' table over a runner's service,
// one request carrying the COMPOUND's state from member to member, as core
// carries it. core's own checks of a row's columns do not run here.
type compound struct {
	t       *testing.T
	rn      *adaptertest.Runner
	members *core.OpTable
	r       *core.Request
}

// newCompound is a COMPOUND at minor version v, called as c, with no current
// filehandle yet.
func newCompound(t *testing.T, rn *adaptertest.Runner, c vfs.Call, v core.Version) *compound {
	return &compound{
		t: t, rn: rn,
		members: Table(&Handlers{VFS: rn.Rec}).Ops[wire.ProcCompound].Members,
		r:       &core.Request{Call: c, Version: v, State: &protocol.State{}},
	}
}

// do runs the member code over args, which no operation here mutates
// anything with, and answers its result: the head and the member's reply.
func (c *compound) do(code uint32, args []byte) []byte {
	c.t.Helper()
	return nfsharness.Member(c.t, c.rn, c.members, code, c.r, args, adaptertest.Expect{})
}

// want runs the member code over args and fails the test unless its status
// is status.
func (c *compound) want(name string, code uint32, args []byte, status uint32) []byte {
	c.t.Helper()
	got := c.do(code, args)
	if s := statusOf(got); s != status {
		c.t.Errorf("%s: operation %d answered %d, want %d", name, code, s, status)
	}
	return got
}

// state is the COMPOUND's state as the members so far left it.
func (c *compound) state() *protocol.State { return c.r.State.(*protocol.State) }

// statusOf is a result's status, or a value no status takes where the result
// holds no head.
func statusOf(b []byte) uint32 {
	if len(b) < 8 {
		return 1<<32 - 1
	}
	return status(b)
}

// opHead is a result's head: its operation code and status.
func opHead(code, status uint32) []byte { return words(code, status) }

// Each row added here serves the minor versions RFC 8881 section 18 and RFC
// 7530 section 16 define it in, needs a current filehandle where its
// operation reads one, and is a context row while draining only for PUTFH,
// every other refused; none is cacheable, since none mutates (RFC 21
// section 11.5). SECINFO_NO_NAME has no row, so a client probing with it is
// answered NFS4ERR_NOTSUPP and falls back.
func TestTheFilehandleRowsColumns(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, c := range []struct {
		code  uint32
		name  string
		first core.Version
		needs core.Needs
		role  core.Role
	}{
		{codePutFH, "PUTFH", 0, core.NeedsNothing, core.RoleContext},
		{codePutRootFH, "PUTROOTFH", 0, core.NeedsNothing, core.RoleNone},
		{codePutPubFH, "PUTPUBFH", 0, core.NeedsNothing, core.RoleNone},
		{codeGetFH, "GETFH", 0, core.NeedsFH, core.RoleNone},
		{codeSaveFH, "SAVEFH", 0, core.NeedsFH, core.RoleNone},
		{codeRestoreFH, "RESTOREFH", 0, core.NeedsNothing, core.RoleNone},
		{codeLookup, "LOOKUP", 0, core.NeedsFH, core.RoleNone},
		{codeLookupp, "LOOKUPP", 0, core.NeedsFH, core.RoleNone},
		{codeSecInfo, "SECINFO", 0, core.NeedsFH, core.RoleNone},
	} {
		op := members.Ops[c.code]
		if op == nil {
			t.Errorf("no row serves %s, code %d", c.name, c.code)
			continue
		}
		if op.Name != c.name {
			t.Errorf("code %d's row is named %s, want %s", c.code, op.Name, c.name)
		}
		if want := (core.Range{First: c.first, Last: 2}); op.Versions != want {
			t.Errorf("%s serves minor versions %+v, want %+v", c.name, op.Versions, want)
		}
		if op.Needs != c.needs {
			t.Errorf("%s needs %#x, want %#x", c.name, op.Needs, c.needs)
		}
		if op.Role != c.role {
			t.Errorf("%s's role while draining is %d, want %d", c.name, op.Role, c.role)
		}
		if op.Cacheable {
			t.Errorf("%s is cacheable, want not: it changes nothing", c.name)
		}
	}
	if op := members.Ops[codeSecInfoNoName]; op != nil {
		t.Errorf("SECINFO_NO_NAME has the row %s, want none", op.Name)
	}
}

// PUTFH sets whatever handle of up to 128 bytes it is sent, with no call to
// the service, so a released directory's handle and 128 bytes that are no
// handle are both set, saved, restored and answered by GETFH, and only the
// LOOKUP after them, whose call admits the handle, answers NFS4ERR_STALE; a
// handle of 129 bytes does not decode (RFC 20 section 4.10, RFC 21 section
// 7.1, RFC 8881 section 18.19).
func TestPutFHIsCheckedByTheNextCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	made, err := rn.Mem.Create(t.Context(), admin, rn.Mem.Store.Root, []byte("gone"), vfs.CreateArgs{Kind: vfs.CreateDir})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := rn.Mem.Rmdir(t.Context(), admin, vfs.Target{H: rn.Mem.Store.Root}, []byte("gone")); err != nil {
		t.Fatalf("Rmdir: %v", err)
	}
	for _, h := range []struct {
		name string
		fh   []byte
	}{
		{"a released directory's handle", made.Handle},
		{"128 bytes that are no handle", bytes.Repeat([]byte{0xa5}, 128)},
	} {
		c := newCompound(t, rn, admin, 1)
		c.want(h.name+": PUTFH", codePutFH, opaque(h.fh), statusOK)
		c.want(h.name+": SAVEFH", codeSaveFH, nil, statusOK)
		c.want(h.name+": RESTOREFH", codeRestoreFH, nil, statusOK)
		if got, want := c.want(h.name+": GETFH", codeGetFH, nil, statusOK), append(opHead(codeGetFH, statusOK), opaque(h.fh)...); !bytes.Equal(got, want) {
			t.Errorf("%s: GETFH answered %x, want %x", h.name, got, want)
		}
		c.want(h.name+": LOOKUP", codeLookup, opaque([]byte("x")), statusStale)
	}
	c := newCompound(t, rn, admin, 1)
	c.want("a 129-byte handle", codePutFH, opaque(bytes.Repeat([]byte{1}, 129)), statusBadXDR)
	if c.state().Cur.FH != nil || c.r.Level&core.NeedsFH != 0 {
		t.Errorf("a 129-byte handle left the current filehandle %x, Level %#x, want none", c.state().Cur.FH, c.r.Level)
	}
}

// PUTROOTFH and PUTPUBFH each set the pseudo-root's handle as Root answers
// it; SAVEFH then RESTOREFH gives back the saved filehandle and stateid over
// an NFSv4.1 SECINFO between them, which consumed the current one, and
// raises NeedsFH again for the rows after it (RFC 20 section 4.10, RFC 8881
// sections 18.20, 18.21, 18.27, 18.28 and 2.6.3.1.1.8).
func TestSaveAndRestoreTheRootFilehandle(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	root, _, err := rn.Mem.Root(t.Context(), admin, vfs.ShareRef{})
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	for _, put := range []struct {
		name string
		code uint32
	}{{"PUTROOTFH", codePutRootFH}, {"PUTPUBFH", codePutPubFH}} {
		c := newCompound(t, rn, admin, 1)
		c.want(put.name, put.code, nil, statusOK)
		if got := c.state().Cur.FH; !bytes.Equal(got, root) || c.r.Level&core.NeedsFH == 0 {
			t.Errorf("%s set %x, Level %#x, want the pseudo-root's %x with NeedsFH", put.name, got, c.r.Level, root)
		}
		// The stateid an OPEN would have set beside the filehandle.
		saved := protocol.Current{FH: c.state().Cur.FH, HasStateid: true, Stateid: protocol.Stateid{Seqid: 5, Other: [12]byte{9}}}
		c.state().Cur = saved
		c.want(put.name+", SAVEFH", codeSaveFH, nil, statusOK)
		c.want(put.name+", SECINFO", codeSecInfo, opaque([]byte("data")), statusOK)
		c.want(put.name+", RESTOREFH", codeRestoreFH, nil, statusOK)
		if got := c.state().Cur; !bytes.Equal(got.FH, saved.FH) || got.Stateid != saved.Stateid || !got.HasStateid {
			t.Errorf("%s, RESTOREFH restored %+v, want %+v", put.name, got, saved)
		}
		if c.r.Level&core.NeedsFH == 0 {
			t.Errorf("%s, RESTOREFH left Level %#x, want NeedsFH raised", put.name, c.r.Level)
		}
		if got, want := c.want(put.name+", GETFH", codeGetFH, nil, statusOK), append(opHead(codeGetFH, statusOK), opaque(root)...); !bytes.Equal(got, want) {
			t.Errorf("%s, GETFH answered %x, want %x", put.name, got, want)
		}
	}
}

// RESTOREFH with nothing saved is NFS4ERR_RESTOREFH over NFSv4.0 and
// NFS4ERR_NOFILEHANDLE from NFSv4.1 on, and leaves the current filehandle
// as it was, never an empty one (RFC 7530 section 16.29.4, RFC 8881
// section 18.27.3).
func TestRestoreFHWithNothingSaved(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	for minor, want := range map[core.Version]uint32{0: statusRestoreFH, 1: statusNoFileHandle, 2: statusNoFileHandle} {
		c := newCompound(t, rn, rn.Mem.Admin(), minor)
		c.want("PUTROOTFH", codePutRootFH, nil, statusOK)
		before := c.state().Cur
		c.want("RESTOREFH", codeRestoreFH, nil, want)
		if got := c.state().Cur; got.FH == nil || !bytes.Equal(got.FH, before.FH) {
			t.Errorf("minor %d: RESTOREFH with nothing saved left the current filehandle %x, want %x", minor, got.FH, before.FH)
		}
	}
}

// The results of PUTFH, PUTROOTFH, LOOKUP and GETFH are the bytes knfsd
// answered in its captures, PUTFH set with the handle its captured call
// carries and GETFH answering the handle its captured reply carries (RFC 20
// section 5.4).
func TestFilehandleResultsAnswerAsKnfsd(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	// The captured LOOKUP compound: PUTFH, LOOKUP of "tmp", GETFH and
	// GETATTR over NFSv4.0. Its call's PUTFH handle is 8 bytes at 96, and
	// its reply's results start at 36: PUTFH's 8 bytes, LOOKUP's 8, then
	// GETFH's 8 and a 20-byte handle.
	call, reply := golden(t, "knfsd-nfs4-nfs40-lookup-call"), golden(t, "knfsd-nfs4-nfs40-lookup-reply")
	fh := call[96:104]
	if want := []byte{1, 0, 1, 0, 0, 0, 0, 0}; !bytes.Equal(fh, want) {
		t.Fatalf("the captured PUTFH handle reads %x, want %x", fh, want)
	}
	c := newCompound(t, rn, admin, 0)
	if got, want := c.do(codePutFH, opaque(fh)), reply[36:44]; !bytes.Equal(got, want) {
		t.Errorf("PUTFH answered %x, knfsd %x", got, want)
	}
	c.state().Cur.FH = reply[64:84]
	if got, want := c.do(codeGetFH, nil), reply[52:84]; !bytes.Equal(got, want) {
		t.Errorf("GETFH answered %x, knfsd %x", got, want)
	}
	c = newCompound(t, rn, admin, 0)
	if got, want := c.do(codePutRootFH, nil), golden(t, "knfsd-nfs4-nfs40-putrootfh-getattr-reply")[36:44]; !bytes.Equal(got, want) {
		t.Errorf("PUTROOTFH answered %x, knfsd %x", got, want)
	}
	if got, want := c.do(codeLookup, opaque([]byte("data"))), reply[44:52]; !bytes.Equal(got, want) {
		t.Errorf("LOOKUP answered %x, knfsd %x", got, want)
	}
}
