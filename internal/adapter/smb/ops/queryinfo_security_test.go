package ops

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The right over an owner, a group and a DACL a query asks of its open (MS-SMB2
// 2.2.13.1.1), as systemSecurity is the one over a SACL.
const readControl = 0x00020000

// The bits of a query's AdditionalInformation (MS-SMB2 2.2.37).
const (
	askOwner, askGroup, askDACL, askSACL = 0x1, 0x2, 0x4, 0x8
	askLabel, askAttribute, askScope     = 0x10, 0x20, 0x40
	askBackup                            = 0x00010000
)

// secured is a file of alice's and staff's that lets everyone read its ACL and
// records who writes it, on a share an administrator is signed in to.
type secured struct {
	*opened
	*sidRig
	asked *asked
	h     vfs.Handle

	owner, group, sacl, dacl []byte // the parts of its descriptor
}

func newSecured(t *testing.T) *secured {
	t.Helper()
	f := &secured{opened: newOpened(t, 0)}
	f.sidRig = newSIDRig(t, f.Mem)
	f.asked = &asked{Service: f.calls}
	f.table = Table(&Handlers{VFS: f.asked, Replies: resources.NewWaitBudget("reply", 1<<20)})
	f.h = f.file(t, "secured", f.alice, f.staff)
	f.change(t, f.h, vfs.AttrChange{ACL: &vfs.ACLSet{
		Parts: vfs.ACLAccess | vfs.ACLAudit,
		ACL: vfs.ACL{
			Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadACL | vfs.ReadAttributes, Who: vfs.Everyone}},
			Audit:   []vfs.ACE{{Type: vfs.ACEAudit, Flags: vfs.ACESuccessfulAccess, Mask: vfs.WriteData, Who: vfs.Everyone}},
		},
	}})
	f.owner, f.group = f.aliceSID, f.staffSID
	f.dacl = aclBytes(aceBytes(sdAllow, 0, readControl|readAttributes, worldSID))
	f.sacl = aclBytes(aceBytes(sdAudit, 0x40, writeData, worldSID))
	return f
}

// asks queries id for the parts named into a buffer of room bytes at dialect v,
// and answers the status, the reply's body and the calls it made.
func (f *secured) asks(t *testing.T, v core.Version, id wire.FileID, named, room uint32) (status core.Status, body []byte, calls string) {
	t.Helper()
	f.asked.calls = nil
	msg := ask{kind: ofSecurity, room: room, index: named}.of(id)
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: msg, Version: v, Call: f.call, State: f.state, Expect: adaptertest.Expect{}})
	return rep.Status, rep.Msg[wire.HeaderLen:], strings.Join(f.asked.calls, " ")
}

// A query is answered the parts it names, by one read, and by none where it
// names no part. A label, an attribute or a scope is asked for and not found,
// and a bit that names nothing is ignored. Catches a part returned unasked, a
// list returned with the owner whose read it came with, and a query failed for
// a part no descriptor here has.
func TestASecurityQueryAnswersThePartsItNames(t *testing.T) {
	f := newSecured(t)
	id := f.open(t, "secured", readControl|systemSecurity, 0)
	for _, c := range []struct {
		name  string
		named uint32
		calls string
		want  []byte
	}{
		{"nothing", 0, "", sdBytes(0, nil, nil, nil, nil)},
		{"the owner", askOwner, "GetACL", sdBytes(0, f.owner, nil, nil, nil)},
		{"the group", askGroup, "GetACL", sdBytes(0, nil, f.group, nil, nil)},
		{"the DACL", askDACL, "GetACL", sdBytes(0, nil, nil, nil, f.dacl)},
		{"the SACL", askSACL, "GetACL", sdBytes(0, nil, nil, f.sacl, nil)},
		{"a label", askLabel, "GetACL", sdBytes(0, nil, nil, nil, nil)},
		{"an attribute", askAttribute, "GetACL", sdBytes(0, nil, nil, nil, nil)},
		{"a scope", askScope, "GetACL", sdBytes(0, nil, nil, nil, nil)},
		{"a backup", askBackup, "", sdBytes(0, nil, nil, nil, nil)},
		{"all but the SACL", askOwner | askGroup | askDACL, "GetACL", sdBytes(0, f.owner, f.group, nil, f.dacl)},
		{"every bit", 0xFFFFFFFF, "GetACL", sdBytes(0, f.owner, f.group, f.sacl, f.dacl)},
	} {
		status, body, calls := f.asks(t, 0x0311, id, c.named, wholeRoom)
		if status != 0 || !bytes.Equal(body, infoBody(c.want)) {
			t.Errorf("%s: %#x, % x; want % x", c.name, uint32(status), body, infoBody(c.want))
		}
		if calls != c.calls {
			t.Errorf("%s: calls %q, want %q", c.name, calls, c.calls)
		}
	}
}

// Each part is read by the right its open was granted: the owner, the group and
// the parts no descriptor here has with the right to read the DACL, and the
// SACL with system security, which an administrator's open lacks unless it asked
// for it. Catches an owner told to an open that may not read the ACL, a part
// that is not there answered to one that may not ask, and the SACL left out of
// an answer that says success.
func TestASecurityQueryAsksItsOpensRight(t *testing.T) {
	f := newSecured(t)
	plain, reader, auditor := f.open(t, "secured", readAttributes, 0), f.open(t, "secured", readControl, 0), f.open(t, "secured", systemSecurity, 0)
	for _, c := range []struct {
		name                   string
		named                  uint32
		plain, reader, auditor core.Status
	}{
		{"nothing", 0, 0, 0, 0},
		{"a backup", askBackup, 0, 0, 0},
		{"the owner", askOwner, statusAccessDenied, 0, statusAccessDenied},
		{"the group", askGroup, statusAccessDenied, 0, statusAccessDenied},
		{"the DACL", askDACL, statusAccessDenied, 0, statusAccessDenied},
		{"a label", askLabel, statusAccessDenied, 0, statusAccessDenied},
		{"an attribute", askAttribute, statusAccessDenied, 0, statusAccessDenied},
		{"a scope", askScope, statusAccessDenied, 0, statusAccessDenied},
		{"the SACL", askSACL, statusAccessDenied, statusAccessDenied, 0},
		{"the owner and the SACL", askOwner | askSACL, statusAccessDenied, statusAccessDenied, statusAccessDenied},
	} {
		for _, o := range []struct {
			name string
			id   wire.FileID
			want core.Status
		}{{"reads attributes", plain, c.plain}, {"reads the ACL", reader, c.reader}, {"has system security", auditor, c.auditor}} {
			if got, _, _ := f.asks(t, 0x0311, o.id, c.named, wholeRoom); got != o.want {
				t.Errorf("%s through an open that %s: %#x, want %#x", c.name, o.name, uint32(got), uint32(o.want))
			}
		}
	}
}

// An open reads the ACL it was granted the right to read after an entry denies
// its user everything. Catches the query decided by the file as it is now.
func TestASecurityQueryIsDecidedByItsOpen(t *testing.T) {
	f := newSecured(t)
	f.call.Identity.Evidence.Principal = f.carol
	f.connectClient(t)
	id := f.open(t, "secured", readControl, 0)
	f.change(t, f.h, vfs.AttrChange{ACL: &vfs.ACLSet{Parts: vfs.ACLAccess, ACL: vfs.ACL{
		Entries: []vfs.ACE{{Type: vfs.ACEDeny, Mask: vfs.EntryRights, Who: f.carol}},
	}}})
	want := infoBody(sdBytes(0, f.owner, nil, nil, nil))
	if status, body, _ := f.asks(t, 0x0311, id, askOwner, wholeRoom); status != 0 || !bytes.Equal(body, want) {
		t.Errorf("through the open: %#x, % x; want % x", uint32(status), body, want)
	}
	if status, _ := f.create(t, createMessage{Name: "secured", CreateDisposition: openOnly, DesiredAccess: readControl}, true); status != statusAccessDenied {
		t.Errorf("a new open is answered %#x, want %#x", uint32(status), uint32(statusAccessDenied))
	}
}

// An administrator whom the ACL gives nothing reads it through an open made with
// the backup intent, and through no other. Catches a query judged again by its
// caller's rights, which would refuse the open its privilege.
func TestAnAdministratorReadsAnACLThroughTheIntent(t *testing.T) {
	f := newSecured(t)
	f.lets(t, f.h)
	if status, _ := f.create(t, createMessage{Name: "secured", CreateDisposition: openOnly, DesiredAccess: readControl}, true); status != statusAccessDenied {
		t.Errorf("an open without the intent is answered %#x, want %#x", uint32(status), uint32(statusAccessDenied))
	}
	id := f.open(t, "secured", readControl, backupIntent)
	want := infoBody(sdBytes(0, f.owner, f.group, nil, nil))
	if status, body, _ := f.asks(t, 0x0311, id, askOwner|askGroup, wholeRoom); status != 0 || !bytes.Equal(body, want) {
		t.Errorf("through one with it: %#x, % x; want % x", uint32(status), body, want)
	}
}

// A buffer that does not take the descriptor whole is refused with the size it
// takes, and never answered a part of it: inside an error context on 3.1.1, bare
// before it. Catches a cut list, which reads as another one, and a client left
// with no size to ask again with.
func TestADescriptorIsNeverCut(t *testing.T) {
	f := newSecured(t)
	id := f.open(t, "secured", readControl, 0)
	whole := sdBytes(0, f.owner, f.group, nil, f.dacl)
	size := uint32(len(whole))
	bare := le(uint16(9), uint16(0), uint32(4), size)
	inContext := le(uint16(9), uint16(1), uint32(12), uint32(4), uint32(0), size)
	for _, c := range []struct {
		v    core.Version
		want []byte
	}{{0x0210, bare}, {0x0302, bare}, {0x0311, inContext}} {
		for _, room := range []uint32{0, 1, 20, size - 1} {
			if status, body, _ := f.asks(t, c.v, id, askOwner|askGroup|askDACL, room); status != statusBufferTooSmall || !bytes.Equal(body, c.want) {
				t.Errorf("%#x, a buffer of %d: %#x, % x; want %#x, % x", c.v, room, uint32(status), body, uint32(statusBufferTooSmall), c.want)
			}
		}
		if status, body, _ := f.asks(t, c.v, id, askOwner|askGroup|askDACL, size); status != 0 || !bytes.Equal(body, infoBody(whole)) {
			t.Errorf("%#x, the buffer it asked for: %#x, % x; want % x", c.v, uint32(status), body, infoBody(whole))
		}
	}
}

// A query charges the reply budget for the longest descriptor and its access list
// before it reads the list, and gives it back once the answer is made. One the
// budget has no room for reads nothing, and one that names no part is not
// charged. RFC 24 §3.3.
func TestADescriptorIsChargedBeforeItIsRead(t *testing.T) {
	const most = 2 * translate.MaxDescriptor
	f := newSecured(t)
	id := f.open(t, "secured", readControl, 0)
	for _, c := range []struct {
		name    string
		named   uint32
		ceiling int64
		want    core.Status
		held    int64 // as the list is read; -1 where it is not
	}{
		{"the DACL", askDACL, most, 0, most},
		{"the DACL, a byte short", askDACL, most - 1, statusInsufficientResources, -1},
		{"nothing", 0, 1, 0, -1},
	} {
		budget := resources.NewWaitBudget("reply", c.ceiling)
		f.table = Table(&Handlers{VFS: f.asked, Replies: budget})
		held := int64(-1)
		f.asked.before = func() { held = budget.Reserved() }
		if status, _, _ := f.asks(t, 0x0311, id, c.named, wholeRoom); status != c.want || held != c.held || budget.Reserved() != 0 {
			t.Errorf("%s: status %#x, %d bytes charged as the list was read and %d after; want %#x, %d and none", c.name, uint32(status), held, budget.Reserved(), uint32(c.want), c.held)
		}
	}
}

// A name that could not be looked up fails the query. Catches the null SID in
// its place, which a client that writes the descriptor back would store.
func TestASecurityQueryWhoseLookupFails(t *testing.T) {
	f := newSecured(t)
	id := f.open(t, "secured", readControl, 0)
	f.Faults.Fail(vfs.OpSpell, &vfs.Delay{Cause: vfs.DelayResources})
	if status, _, _ := f.asks(t, 0x0311, id, askOwner, wholeRoom); status != statusInsufficientResources {
		t.Errorf("answered %#x, want %#x", uint32(status), uint32(statusInsufficientResources))
	}
}
