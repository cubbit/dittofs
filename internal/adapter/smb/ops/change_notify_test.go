package ops

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	cmdChangeNotify = 0x000F

	statusDiskFull core.Status = 0xC000007F
)

// notifyOf is a CHANGE_NOTIFY of id, of no more than room bytes, for any change
// (MS-SMB2 2.2.35).
func notifyOf(id wire.FileID, room uint32) []byte {
	b := binary.LittleEndian.AppendUint32([]byte{32, 0, 0, 0}, room)
	b = binary.LittleEndian.AppendUint64(b, id.Persistent)
	b = binary.LittleEndian.AppendUint64(b, id.Volatile)
	b = binary.LittleEndian.AppendUint32(b, 0xFFF)
	return charged(command(cmdChangeNotify, append(b, 0, 0, 0, 0)...), uint64(room))
}

// Each bit of a completion filter selects the changes RFC 22 §8 names for it, two of
// them those of both, and one MS-SMB2 2.2.35 does not name selects none. Catches a bit
// mapped to another's changes: an Explorer window that never hears of what it asked.
func TestAFiltersMask(t *testing.T) {
	const names = vfs.ChangeAddEntry | vfs.ChangeRemove | vfs.ChangeRename
	for _, c := range []struct {
		name   string
		filter uint32
		want   vfs.ChangeMask
	}{
		{"FILE_NAME", 0x001, names},
		{"DIR_NAME", 0x002, names},
		{"ATTRIBUTES", 0x004, vfs.ChangeAttrs},
		{"SIZE", 0x008, vfs.ChangeSize},
		{"LAST_WRITE", 0x010, vfs.ChangeTimes},
		{"LAST_ACCESS", 0x020, vfs.ChangeTimes},
		{"CREATION", 0x040, vfs.ChangeTimes},
		{"EA", 0x080, vfs.ChangeAttrs},
		{"SECURITY", 0x100, vfs.ChangeSecurity},
		{"STREAM_NAME", 0x200, vfs.ChangeStreams},
		{"STREAM_SIZE", 0x400, vfs.ChangeStreams},
		{"STREAM_WRITE", 0x800, vfs.ChangeStreams},
		{"SIZE and SECURITY", 0x108, vfs.ChangeSize | vfs.ChangeSecurity},
		{"a bit of no name", 0x1000, 0},
		{"none", 0, 0},
	} {
		if got := notifyMask(c.filter); got != c.want {
			t.Errorf("%s selects %#x, want %#x", c.name, uint16(got), uint16(c.want))
		}
	}
}

// A CHANGE_NOTIFY is checked before any call is made: its open, what it may ask, what
// the open is of and its right to list, in MS-SMB2 3.3.5.19's order. One that asks for
// all it may reaches the service. Catches a watch of a file, or of a directory whose
// lister was refused, and an answer other than Windows gives where two apply.
func TestAChangeNotifyRefusedBeforeItsCall(t *testing.T) {
	const credit = 64 << 10
	f := newOpenFile(t, nil)
	opens := func(access vfs.Access) wire.FileID {
		res, err := f.Mem.Open(t.Context(), f.call, vfs.OpenRequest{H: f.Mem.Store.Root, Disposition: vfs.OpenExisting, Access: access})
		if err != nil {
			t.Fatal(err)
		}
		id, err := f.s.Files.Add(protocol.Open{Tree: f.s.Tree.ID, Ref: res.Ref, Access: access, Directory: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	lists, stats := opens(vfs.ListDirectory), opens(vfs.ReadAttributes)
	underpaid := notifyOf(lists, credit+1)
	binary.LittleEndian.PutUint16(underpaid[6:], 1)
	for _, c := range []struct {
		name string
		msg  []byte
		want core.Status
	}{
		{"a FileId of no open, past the most it may ask", notifyOf(wire.FileID{Persistent: 99, Volatile: 99}, maxTransfer+1), statusFileClosed},
		{"past the most it may ask, with no right to list", notifyOf(stats, maxTransfer+1), statusInvalidParameter},
		{"more than its credits pay for", underpaid, statusInvalidParameter},
		{"a regular file", notifyOf(f.id, credit), statusInvalidParameter},
		{"no right to list", notifyOf(stats, credit), statusAccessDenied},
	} {
		if got := f.sends(t, 0x0311, c.msg).Status; got != c.want {
			t.Errorf("%s: status %#x, want %#x", c.name, uint32(got), uint32(c.want))
		}
	}
	f.Faults.Fail(vfs.OpWatch, vfs.ErrNoSpace)
	if got := f.sends(t, 0x0311, notifyOf(lists, maxTransfer), vfs.OpWatch).Status; got != statusDiskFull {
		t.Errorf("the most it may ask: status %#x, want the service's own, %#x", uint32(got), uint32(statusDiskFull))
	}
}

// The reply reserved for a CHANGE_NOTIFY holds as many bytes of entries as it may be
// answered. Catches changes answered from a buffer no pool was charged for.
func TestAChangeNotifysBoundHoldsItsLargestReply(t *testing.T) {
	entries := []wire.FileNotifyInformation{{Action: actionAdded, FileName: strings.Repeat("a", 30000)}}
	var out resources.Buf
	if err := (&changeNotifyReply{res: &wire.ChangeNotifyResponse{Entries: entries}}).EncodeWire(0x0311, &out); err != nil {
		t.Fatal(err)
	}
	asks := &wire.ChangeNotifyRequest{OutputBufferLength: uint32(wire.NotifySize(entries))}
	if n, ok := changeNotifyBound(&core.Request{}, asks, 0); !ok || n < len(out.B) {
		t.Errorf("a reply is bounded at %d bytes, %v; one of the entries it asks for takes %d", n, ok, len(out.B))
	}
}

// The directory a CREATE opened is watched, and the file one opened is not. Catches an
// open entered with no word of what it is of, on which every CHANGE_NOTIFY is refused.
func TestWhatACreateOpenedIsWatched(t *testing.T) {
	f := newOpened(t, 0)
	for _, c := range []struct {
		name string // the share's root where empty
		due  vfs.Op
		want core.Status
	}{
		{"", vfs.OpWatch, statusDiskFull},
		{"file.txt", 0, statusInvalidParameter},
	} {
		status, made := f.create(t, createMessage{Name: c.name, CreateDisposition: openOnly, DesiredAccess: readData}, true)
		if status != statusOK {
			t.Fatalf("a CREATE of %q is answered %#x, want a success", c.name, uint32(status))
		}
		if c.due != 0 {
			f.Faults.Fail(c.due, vfs.ErrNoSpace) // so that the request has an answer
		}
		id := wire.FileID{Persistent: made.FileIDPersistent, Volatile: made.FileIDVolatile}
		rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{
			Msg: notifyOf(id, 64<<10), Version: 0x0311, Call: f.call, State: f.state, Expect: adaptertest.Expect{Call: c.due},
		})
		if rep.Status != c.want {
			t.Errorf("a CHANGE_NOTIFY of what a CREATE of %q opened is answered %#x, want %#x", c.name, uint32(rep.Status), uint32(c.want))
		}
	}
}
