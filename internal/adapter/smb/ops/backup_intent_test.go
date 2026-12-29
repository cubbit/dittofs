package ops

import (
	"bytes"
	"math"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// An administrator is refused a file whose DACL does not let them in, and is told
// so, until they open it with the backup intent, which grants what they ask and
// serves it; a guest is refused with the intent too. Catches the privilege held
// by every open of an administrator's session, one that stops at the CREATE, and
// an option taken for a privilege.
func TestTheBackupIntentIsAnAdministrators(t *testing.T) {
	f := newSecured(t)
	f.table = Table(&Handlers{VFS: f.calls, Reads: resources.NewBufPool(resources.NewWaitBudget("read", math.MaxInt64))})
	most := []createContext{{Name: []byte("MxAc")}}
	if status, _ := f.create(t, createMessage{Name: "secured", CreateDisposition: openOnly, DesiredAccess: readData}, true); status != statusAccessDenied {
		t.Errorf("a plain open is answered %#x, want %#x", uint32(status), uint32(statusAccessDenied))
	}
	status, res := f.create(t, createMessage{Name: "secured", CreateDisposition: openOnly, Contexts: most}, true)
	if status != 0 || res.Contexts[0].MaximalAccess.MaximalAccess&(readData|writeData) != 0 {
		t.Errorf("a plain open for the attributes is answered %#x and %+v, want success and no right to the data", uint32(status), res.Contexts)
	}
	if status, _ := f.create(t, createMessage{Name: "secured", CreateDisposition: openOnly, DesiredAccess: readData, CreateOptions: backupIntent}, true); status != 0 {
		t.Errorf("an open with the intent is answered %#x, want success", uint32(status))
	}

	f.lets(t, f.h) // nobody
	id := f.open(t, "secured", maximumAllowed, backupIntent)
	data := []byte("restored")
	for _, c := range []struct {
		name string
		msg  []byte
		due  vfs.Op
		want []byte
	}{
		{"write", writeOf(id, 0, 0, data), vfs.OpWrite, nil},
		{"read", readOf(id, 0, uint32(len(data)), uint32(len(data))), 0, readBody(data)},
	} {
		rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: c.msg, Version: 0x0311, Call: f.call, State: f.state, Expect: adaptertest.Expect{Call: c.due}})
		if rep.Status != 0 || c.want != nil && !bytes.Equal(rep.Msg[wire.HeaderLen:], c.want) {
			t.Errorf("a %s through what the intent was granted is answered %#x and % x", c.name, uint32(rep.Status), rep.Msg[wire.HeaderLen:])
		}
	}

	f.lets(t, f.h, vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.ReadAttributes, Who: vfs.Everyone})
	f.Mem.SMBFlags(t, f.Mem.Store.Share.ID, vfs.SMBGuest)
	f.call = keyless()
	f.call.Session = vfs.SessionRef{ID: 2}
	f.connectClient(t)
	f.state = f.trees.state(protocol.SessionGuest, sealed())
	rep, _ := f.run(t, f.state, f.call, connect(t, f.share()))
	connected(t, rep, f.state)
	if status, _ := f.create(t, createMessage{Name: "secured", CreateDisposition: openOnly, CreateOptions: backupIntent}, true); status != 0 {
		t.Fatalf("a guest's open for the attributes is answered %#x, want success", uint32(status))
	}
	if status, _ := f.create(t, createMessage{Name: "secured", CreateDisposition: openOnly, DesiredAccess: readData, CreateOptions: backupIntent}, true); status != statusAccessDenied {
		t.Errorf("a guest's open with the intent is answered %#x, want %#x", uint32(status), uint32(statusAccessDenied))
	}
}
