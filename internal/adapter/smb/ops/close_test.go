package ops

import (
	"context"
	"encoding/binary"
	"fmt"
	"reflect"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	cmdClose = 0x0006
	cmdFlush = 0x0007

	headerFlags = 16         // where the header's Flags lie (MS-SMB2 2.2.1.2)
	relatedFlag = 0x00000004 // SMB2_FLAGS_RELATED_OPERATIONS

	postQuery = 0x0001 // SMB2_CLOSE_FLAG_POSTQUERY_ATTRIB

	appendData, addSubdirectory = 0x4, 0x4

	statusUnexpectedIOError core.Status = 0xC00000E9
	statusFileNotAvailable  core.Status = 0xC0000467
)

// byFileIDMessage is a CLOSE or a FLUSH of id, whose bodies differ in what
// their second field means: a related member's where id is all ones.
func byFileIDMessage(cmd, flags uint16, id wire.FileID) []byte {
	body := binary.LittleEndian.AppendUint16(nil, 24)
	body = binary.LittleEndian.AppendUint16(body, flags)
	body = binary.LittleEndian.AppendUint32(body, 0)
	body = binary.LittleEndian.AppendUint64(body, id.Persistent)
	msg := command(cmd, binary.LittleEndian.AppendUint64(body, id.Volatile)...)
	if id == relatedID {
		binary.LittleEndian.PutUint32(msg[headerFlags:], relatedFlag)
	}
	return msg
}

// closeOf sends a CLOSE of id, due the one Close where due, and answers its
// status and its reply, which a success alone has.
func (f *opened) closeOf(t *testing.T, flags uint16, id wire.FileID, due bool) (core.Status, closeResponse) {
	t.Helper()
	var e adaptertest.Expect
	if due {
		e.Call = vfs.OpClose
	}
	f.calls.made = nil
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: byFileIDMessage(cmdClose, flags, id), Version: 0x0311, Call: f.call, State: f.state, Expect: e})
	var res closeResponse
	if rep.Status == 0 {
		if n, err := res.DecodeWire(rep.Msg[wire.HeaderLen:], 0x0311); err != nil || n != len(rep.Msg)-wire.HeaderLen {
			t.Fatalf("the CLOSE's reply decodes %d of %d bytes: %v", n, len(rep.Msg)-wire.HeaderLen, err)
		}
	}
	return rep.Status, res
}

// flushOf sends a FLUSH of id, due the one Commit where due, and answers its
// status.
func (f *opened) flushOf(t *testing.T, id wire.FileID, due bool) core.Status {
	t.Helper()
	var e adaptertest.Expect
	if due {
		e.Call = vfs.OpCommit
	}
	f.calls.commits = nil
	status := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: byFileIDMessage(cmdFlush, 0, id), Version: 0x0311, Call: f.call, State: f.state, Expect: e}).Status
	if made := len(f.calls.commits); due != (made == 1) || made > 1 {
		t.Errorf("a FLUSH of %+v made %d Commits, want one: %t", id, made, due)
	}
	return status
}

// open opens name for access with a CREATE that has to succeed, and answers
// the open's FileId.
func (f *opened) open(t *testing.T, name string, access, options uint32) wire.FileID {
	t.Helper()
	status, _ := f.create(t, createMessage{Name: name, DesiredAccess: access, CreateOptions: options, CreateDisposition: openOnly}, true)
	if status != 0 {
		t.Fatalf("the CREATE of %q is answered %#x, want success", name, uint32(status))
	}
	return f.state.Current.ID
}

// written writes to the file of the chain's current open, past what its CREATE
// reported.
func (f *opened) written(t *testing.T) {
	t.Helper()
	if _, err := f.Mem.Write(t.Context(), f.call, f.state.Current.Ref, 0, make([]byte, 5000), vfs.Unstable); err != nil {
		t.Fatal(err)
	}
}

// attributes is the reply that reports file.
func attributes(file vfs.File) closeResponse {
	i := translate.SMBFileInfo(file)
	return closeResponse{
		Flags: postQuery, CreationTime: i.CreationTime, LastAccessTime: i.LastAccessTime, LastWriteTime: i.LastWriteTime,
		ChangeTime: i.ChangeTime, AllocationSize: i.AllocationSize, EndOfFile: i.EndOfFile, FileAttributes: i.Attributes,
	}
}

// A CLOSE answers the attributes the file has then where it asks for them, and
// zeros where it does not or they cannot be read, and closes the open in each.
func TestCloseAnswersTheAttributesAsked(t *testing.T) {
	for _, c := range []struct {
		name  string
		flags uint16
		fail  bool // the read of the attributes
		want  bool // the attributes in the reply
	}{
		{"not asked", 0, false, false},
		{"another flag", 2, false, false},
		{"asked", postQuery, false, true},
		{"asked, and not to be read", postQuery, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOpened(t, 0)
			id := f.open(t, "file.txt", readData|writeData, 0)
			ref := f.state.Current.Ref
			f.written(t)
			file, _ := f.stat(t, "file.txt")
			var want closeResponse
			if c.want {
				if want = attributes(file); want.EndOfFile != 5000 {
					t.Fatalf("the file has %d bytes, want the 5000 written", want.EndOfFile)
				}
			}
			if c.fail {
				f.Faults.Fail(vfs.OpGetAttr, vfs.ErrIO)
			}
			status, got := f.closeOf(t, c.flags, id, true)
			if status != 0 || !reflect.DeepEqual(got, want) {
				t.Errorf("the CLOSE is answered %#x, %+v; want success, %+v", uint32(status), got, want)
			}
			if asked := c.flags&postQuery != 0; asked != (len(f.calls.made) == 1) {
				t.Errorf("the CLOSE read the attributes %d times, want once: %t", len(f.calls.made), asked)
			}
			if _, err := f.Mem.Close(t.Context(), f.call, ref, vfs.Seqs{}); err == nil {
				t.Error("the service still held the open after its CLOSE")
			}
		})
	}
}

// The CLOSE that deletes its file answers the attributes it had.
func TestCloseReadsTheAttributesBeforeItDeletes(t *testing.T) {
	f := newOpened(t, 0)
	id := f.open(t, "file.txt", readData|writeData|deleteFile, deleteOnClose)
	f.written(t)
	file, _ := f.stat(t, "file.txt")
	status, got := f.closeOf(t, postQuery, id, true)
	if want := attributes(file); status != 0 || !reflect.DeepEqual(got, want) {
		t.Errorf("the CLOSE is answered %#x, %+v; want success, %+v", uint32(status), got, want)
	}
	if _, ok := f.stat(t, "file.txt"); ok {
		t.Error("the file is still there after the close that deletes it")
	}
}

// The FileId of an open that a CLOSE closed, or that the service answered gone,
// names nothing: the next request that sends it, and one that sends all ones
// after no other member, reaches no service call.
func TestAClosedFileIDNamesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		gone, flush, related bool
	}{
		"closed": {false, false, false}, "closed by a related member": {false, false, true},
		"gone at a CLOSE": {true, false, false}, "gone at a FLUSH": {true, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			id := f.open(t, "file.txt", writeData, 0)
			var want core.Status
			if c.gone {
				want = statusFileClosed
				if _, err := f.Mem.Close(t.Context(), f.call, f.state.Current.Ref, vfs.Seqs{}); err != nil {
					t.Fatal(err)
				}
			}
			sent := id
			if c.related {
				sent = relatedID
			}
			var status core.Status
			if c.flush {
				status = f.flushOf(t, sent, true)
			} else {
				status, _ = f.closeOf(t, 0, sent, true)
			}
			if status != want {
				t.Fatalf("the first request is answered %#x, want %#x", uint32(status), uint32(want))
			}
			for _, again := range []wire.FileID{id, relatedID} {
				if status, _ := f.closeOf(t, postQuery, again, false); status != statusFileClosed || len(f.calls.made) != 0 {
					t.Errorf("a CLOSE of %+v after it is answered %#x with %d reads, want %#x with none", again, uint32(status), len(f.calls.made), uint32(statusFileClosed))
				}
				if status := f.flushOf(t, again, false); status != statusFileClosed {
					t.Errorf("a FLUSH of %+v after it is answered %#x, want %#x", again, uint32(status), uint32(statusFileClosed))
				}
			}
		})
	}
}

// An open whose Close failed is closed by the next CLOSE of its FileId.
func TestACloseThatFailedCanBeSentAgain(t *testing.T) {
	f := newOpened(t, 0)
	id := f.open(t, "file.txt", readData, 0)
	f.Faults.Fail(vfs.OpClose, &vfs.Delay{Cause: vfs.DelayConflict})
	if status, _ := f.closeOf(t, 0, id, true); status != statusFileNotAvailable {
		t.Errorf("the CLOSE that failed is answered %#x, want %#x", uint32(status), uint32(statusFileNotAvailable))
	}
	if status, _ := f.closeOf(t, 0, id, true); status != 0 {
		t.Errorf("the CLOSE after it is answered %#x, want success", uint32(status))
	}
}

// commit is one Commit a request made.
type commit struct {
	ref         vfs.OpenRef
	off, length int64
}

func (c *calls) Commit(ctx context.Context, call vfs.Call, ref vfs.OpenRef, off, length int64) (vfs.Verifier, error) {
	c.commits = append(c.commits, commit{ref, off, length})
	return c.Service.Commit(ctx, call, ref, off, length)
}

// A FLUSH commits the open's whole file, and is answered as its Commit was.
func TestFlushCommitsTheFile(t *testing.T) {
	for name, c := range map[string]struct {
		fail error
		want core.Status
	}{
		"synced":     {nil, 0},
		"not synced": {vfs.ErrIO, statusUnexpectedIOError},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			id := f.open(t, "file.txt", writeData, 0)
			if c.fail != nil {
				f.Faults.Fail(vfs.OpCommit, c.fail)
			}
			if status := f.flushOf(t, id, true); status != c.want {
				t.Errorf("the FLUSH is answered %#x, want %#x", uint32(status), uint32(c.want))
			}
			want := []commit{{f.state.Current.Ref, 0, 0}}
			if !reflect.DeepEqual(f.calls.commits, want) {
				t.Errorf("the FLUSH made the Commits %+v, want %+v", f.calls.commits, want)
			}
		})
	}
}

// A loss of a file's writes fails the next FLUSH of each open that was open
// across it, once.
func TestFlushReportsALossOncePerOpen(t *testing.T) {
	f := newOpened(t, 0)
	a, b := f.open(t, "file.txt", writeData, 0), f.open(t, "file.txt", writeData, 0)
	f.written(t)
	file, _ := f.stat(t, "file.txt")
	f.Mem.Content.Lose(file.Share, file.ID)
	after := f.open(t, "file.txt", writeData, 0)
	for _, c := range []struct {
		name string
		id   wire.FileID
		want core.Status
	}{
		{"the first open's", a, statusUnexpectedIOError},
		{"the first open's second", a, 0},
		{"the second open's", b, statusUnexpectedIOError},
		{"the second open's second", b, 0},
		{"that of an open made after the loss", after, 0},
	} {
		if status := f.flushOf(t, c.id, true); status != c.want {
			t.Errorf("%s FLUSH is answered %#x, want %#x", c.name, uint32(status), uint32(c.want))
		}
	}
}

// A FLUSH needs an open that can change what it names, by the access it was
// granted, and one of what holds no content succeeds.
func TestFlushNeedsAnOpenThatWrites(t *testing.T) {
	for _, c := range []struct {
		name            string
		access, options uint32
		want            core.Status
	}{
		{"file.txt", readData | readAttributes, 0, statusAccessDenied},
		{"file.txt", writeData, 0, 0},
		{"file.txt", appendData, 0, 0},
		{"file.txt", maximumAllowed, 0, 0},
		{"dir", readData, directoryFile, statusAccessDenied},
		{"dir", addSubdirectory, directoryFile, 0},
		{"link", writeData, reparsePoint, 0},
	} {
		t.Run(fmt.Sprintf("%s for %#x", c.name, c.access), func(t *testing.T) {
			f := newOpened(t, 0)
			f.make(t, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
			f.make(t, "link", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("file.txt")})
			id := f.open(t, c.name, c.access, c.options)
			if status := f.flushOf(t, id, c.want == 0); status != c.want {
				t.Errorf("the FLUSH is answered %#x, want %#x", uint32(status), uint32(c.want))
			}
		})
	}
}
