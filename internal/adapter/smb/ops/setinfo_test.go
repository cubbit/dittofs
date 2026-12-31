package ops

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The values a SET_INFO carries, from MS-SMB2 2.2.39 and MS-FSCC 2.4, not from
// wire.
const (
	cmdSetInfo = 0x0011

	setBasic, setDisposition, setPosition, setFullEa, setMode = 4, 13, 14, 15, 16
	setAllocation, setEndOfFile, setDispositionEx             = 19, 20, 64

	writeEAs       = 0x10
	sequentialOnly = 0x4

	suspends, resumes = math.MaxUint64, math.MaxUint64 - 1 // a time of -1 and of -2

	filetime1970 = 116_444_736_000_000_000
)

const (
	statusDirectoryNotEmpty  core.Status = 0xC0000101
	statusInvalidEaName      core.Status = 0x80000013
	statusEaListInconsistent core.Status = 0x80000014
	statusEAsNotSupported    core.Status = 0xC000004F
)

// sets is a SET_INFO of class of InfoType kind that carries info.
type sets struct {
	kind, class uint8
	info        []byte
}

// of is the message that makes c through id, paid for.
func (c sets) of(id wire.FileID) []byte {
	return charged(command(cmdSetInfo, le(
		uint16(33), c.kind, c.class, uint32(len(c.info)), uint16(0x60), uint16(0), uint32(0), id.Persistent, id.Volatile, c.info,
	)...), uint64(len(c.info)))
}

// does sends msg on the fixture's tree, due the one call named, if any.
func (f *opened) does(t *testing.T, msg []byte, due ...vfs.Op) smbharness.Reply {
	t.Helper()
	var e adaptertest.Expect
	if len(due) > 0 {
		e.Call = due[0]
	}
	return smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: msg, Version: 0x0311, Call: f.call, State: f.state, Expect: e})
}

// sets sends a SET_INFO of a file class through id, due the one call named, if
// any, and answers its status.
func (f *opened) sets(t *testing.T, id wire.FileID, class uint8, info []byte, due ...vfs.Op) core.Status {
	t.Helper()
	rep := f.does(t, sets{ofFile, class, info}.of(id), due...)
	if body := rep.Msg[wire.HeaderLen:]; rep.Status == 0 && !bytes.Equal(body, []byte{2, 0}) {
		t.Errorf("a set of class %d is answered success and % x, want its structure's 2 bytes alone", class, body)
	}
	return rep.Status
}

// tells is what a query of class through id answers.
func (f *opened) tells(t *testing.T, id wire.FileID, class uint8) []byte {
	t.Helper()
	rep := f.does(t, ask{kind: ofFile, class: class, room: wholeRoom}.of(id))
	if rep.Status != 0 {
		t.Fatalf("a query of class %d is answered %#x", class, uint32(rep.Status))
	}
	return rep.Msg[wire.HeaderLen+8:]
}

// now is the file h as it is.
func (f *opened) now(t *testing.T, h vfs.Handle) vfs.File {
	t.Helper()
	file, err := f.Mem.GetAttr(t.Context(), f.Mem.Admin(), h)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

// filled makes a file of n bytes under the root.
func (f *opened) filled(t *testing.T, name string, n int) vfs.Handle {
	t.Helper()
	h := f.make(t, name, vfs.CreateArgs{Kind: vfs.CreateRegular})
	if _, err := f.Mem.Write(t.Context(), f.Mem.Admin(), vfs.Anonymous(h), 0, pattern(n), vfs.Unstable); err != nil {
		t.Fatal(err)
	}
	return h
}

// marked sets h's flags and gives each of its times one of its own.
func (f *opened) marked(t *testing.T, h vfs.Handle, flags vfs.FileFlags) {
	t.Helper()
	at := func(sec int64) time.Time { return time.Unix(sec, 0) }
	attrs := vfs.Attrs{}.WithBirth(at(1)).WithAccess(at(2)).WithModify(at(3)).WithFlags(flags)
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: attrs}); err != nil {
		t.Fatal(err)
	}
}

// deletes is whether h is marked for deletion.
func (f *opened) deletes(t *testing.T, h vfs.Handle) bool {
	t.Helper()
	marked, err := f.Mem.DeletePending(t.Context(), f.Mem.Admin(), h)
	if err != nil {
		t.Fatal(err)
	}
	return marked
}

// basicOf is a FileBasicInformation.
func basicOf(creation, access, write, change uint64, attributes uint32) []byte {
	return le(creation, access, write, change, attributes, uint32(0))
}

// A Basic set stores the times and the markers it names in one call and leaves
// the others, the sparse marker always; one that names none makes no call; and a
// time or an attribute no file takes is refused with none.
func TestSetBasic(t *testing.T) {
	const at = filetime1970
	const sparse, system, hidden = vfs.FlagSparse, vfs.FlagSystem, vfs.FlagHidden
	f := newOpened(t, 0)
	file, dir := f.filled(t, "f", 1), f.make(t, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	throughFile, throughDir := f.open(t, "f", writeAttributes, 0), f.open(t, "d", writeAttributes, directoryFile)
	for _, c := range []struct {
		name                  string
		info                  []byte
		directory             bool
		birth, access, modify int64 // in seconds
		flags                 vfs.FileFlags
		want                  core.Status
		none                  bool // no call
	}{
		{"every time and a marker", basicOf(at+7e7, at+8e7, at+9e7, at+6e7, hiddenBit), false, 7, 8, 9, sparse | hidden, 0, false},
		{"a write time", basicOf(0, 0, at+9e7, 0, 0), false, 1, 2, 9, sparse | system, 0, false},
		{"NORMAL", basicOf(0, 0, 0, 0, normalBit), false, 1, 2, 3, sparse, 0, false},
		{"a bit no marker has", basicOf(0, 0, 0, 0, 0x100|hiddenBit), false, 1, 2, 3, sparse | hidden, 0, false},
		{"DIRECTORY and a marker on a directory", basicOf(0, 0, 0, 0, directoryBit|hiddenBit), true, 1, 2, 3, hidden, 0, false},
		{"nothing", basicOf(0, 0, 0, 0, 0), false, 1, 2, 3, sparse | system, 0, true},
		{"a change time alone", basicOf(0, 0, 0, at, 0), false, 1, 2, 3, sparse | system, 0, true},
		{"a creation time of -1", basicOf(suspends, 0, 0, 0, 0), false, 1, 2, 3, sparse | system, 0, true},
		{"a creation time of -3", basicOf(resumes-1, 0, 0, 0, hiddenBit), false, 1, 2, 3, sparse | system, statusInvalidParameter, true},
		{"an access time of -3", basicOf(0, resumes-1, 0, 0, hiddenBit), false, 1, 2, 3, sparse | system, statusInvalidParameter, true},
		{"a write time of -3", basicOf(0, 0, resumes-1, 0, hiddenBit), false, 1, 2, 3, sparse | system, statusInvalidParameter, true},
		{"a change time of -3", basicOf(0, 0, 0, resumes-1, hiddenBit), false, 1, 2, 3, sparse | system, statusInvalidParameter, true},
		{"DIRECTORY on a file", basicOf(0, 0, at+9e7, 0, directoryBit), false, 1, 2, 3, sparse | system, statusInvalidParameter, true},
		{"TEMPORARY on a directory", basicOf(0, 0, at+9e7, 0, 0x100), true, 1, 2, 3, system, statusInvalidParameter, true},
	} {
		h, id, flags := file, throughFile, sparse|system
		if c.directory {
			h, id, flags = dir, throughDir, system
		}
		f.marked(t, h, flags)
		due := []vfs.Op{vfs.OpSetAttr}
		if c.none {
			due = nil
		}
		if status := f.sets(t, id, setBasic, c.info, due...); status != c.want {
			t.Errorf("%s: status %#x, want %#x", c.name, uint32(status), uint32(c.want))
		}
		now := f.now(t, h)
		if now.Birth.Unix() != c.birth || now.Access.Unix() != c.access || now.Modify.Unix() != c.modify || now.Flags != c.flags {
			t.Errorf("%s leaves the times %v, %v and %v and the flags %#x, want %d, %d and %d s and %#x",
				c.name, now.Birth, now.Access, now.Modify, now.Flags, c.birth, c.access, c.modify, c.flags)
		}
	}
}

// A time of -1, or one given, keeps the writes of that open from moving it, those
// of another still do, and -2 has them move it again. The change time moves at
// each write whatever its set said, since NFS clients go by it.
func TestAWriteLeavesASuspendedTime(t *testing.T) {
	f := newOpened(t, 0)
	h := f.filled(t, "f", 1)
	one, other := f.open(t, "f", writeData|writeAttributes, 0), f.open(t, "f", writeData, 0)
	f.marked(t, h, 0)
	for _, c := range []struct {
		name          string
		write, change uint64
		moves         bool
	}{
		{"-1", suspends, suspends, false},
		{"-2", resumes, resumes, true},
		{"a time given", filetime1970, 0, false},
		{"-2 again", resumes, 0, true},
	} {
		if status := f.sets(t, one, setBasic, basicOf(0, 0, c.write, c.change, 0), vfs.OpSetAttr); status != 0 {
			t.Fatalf("%s: status %#x", c.name, uint32(status))
		}
		for _, w := range []struct {
			name  string
			id    wire.FileID
			moves bool
		}{{"its open", one, c.moves}, {"another", other, true}} {
			was := f.now(t, h)
			if rep := f.does(t, writeOf(w.id, 0, 0, []byte("x")), vfs.OpWrite); rep.Status != 0 {
				t.Fatalf("a WRITE through %s: status %#x", w.name, uint32(rep.Status))
			}
			now := f.now(t, h)
			if now.Modify.After(was.Modify) != w.moves || !now.Change.After(was.Change) {
				t.Errorf("after %s, a WRITE through %s takes the write time from %v to %v and the change time from %v to %v; want the first moved %t, the second always",
					c.name, w.name, was.Modify, now.Modify, was.Change, now.Change, w.moves)
			}
		}
	}
}

// Who does not own a file sets its times and its markers through an open granted
// write attributes, by the mode's bits here, and neither through one that was not.
// Catches the file's owner rule asked of an open, which fails the delete of a file
// still open: its client hides the file first.
func TestANonOwnerSetsTimesAndMarkers(t *testing.T) {
	const at = filetime1970
	f := newOpened(t, 0)
	h := f.filled(t, "f", 1)
	f.marked(t, h, 0)
	f.call.Identity.Evidence.Principal = adaptertest.OtherUser(t, f.Mem).Identity.Evidence.Principal
	f.connectClient(t)
	both := basicOf(0, 0, at+9e7, 0, hiddenBit)
	for _, c := range []struct {
		name   string
		access uint32
		due    []vfs.Op
		want   core.Status
		modify int64
		flags  vfs.FileFlags
	}{
		{"read data", readData, nil, statusAccessDenied, 3, 0},
		{"write attributes", writeAttributes, []vfs.Op{vfs.OpSetAttr}, 0, 9, vfs.FlagHidden},
	} {
		status := f.sets(t, f.open(t, "f", c.access, 0), setBasic, both, c.due...)
		if now := f.now(t, h); status != c.want || now.Modify.Unix() != c.modify || now.Flags != c.flags {
			t.Errorf("a time and a marker through an open granted %s: status %#x, a write time of %v and the flags %#x; want %#x, %d s and %#x",
				c.name, uint32(status), now.Modify, now.Flags, uint32(c.want), c.modify, c.flags)
		}
	}
}

// An end of file cuts or extends the file to it. An allocation size cuts to its
// whole units and is a hint past the end: neither the size nor the space moves. A
// size below 0 and a directory's are refused.
func TestSetEndOfFileAndAllocation(t *testing.T) {
	const whole = 10_000
	for _, c := range []struct {
		name  string
		class uint8
		to    uint64
		size  int64
		want  core.Status
		none  bool // no call
	}{
		{"an allocation size past the end", setAllocation, 20_000, whole, 0, false},
		{"an allocation size in the last unit", setAllocation, 9000, whole, 0, false},
		{"an allocation size below the end", setAllocation, 5000, 8192, 0, false},
		{"an allocation size of 0", setAllocation, 0, 0, 0, false},
		{"an allocation size below 0", setAllocation, 1 << 63, whole, statusInvalidParameter, true},
		{"an end of file below the size", setEndOfFile, 5000, 5000, 0, false},
		{"an end of file above the size", setEndOfFile, 20_000, 20_000, 0, false},
		{"an end of file below 0", setEndOfFile, 1 << 63, whole, statusInvalidParameter, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOpened(t, 0)
			h := f.filled(t, "f", whole)
			id, was := f.open(t, "f", writeData, 0), f.now(t, h)
			due := []vfs.Op{vfs.OpSetAttr}
			if c.none {
				due = nil
			}
			status, now := f.sets(t, id, c.class, le(c.to), due...), f.now(t, h)
			if status != c.want || now.Size != c.size {
				t.Errorf("status %#x and a file of %d bytes, want %#x and %d", uint32(status), now.Size, uint32(c.want), c.size)
			}
			if c.size == whole && (now.Charged != was.Charged || !now.Modify.Equal(was.Modify)) {
				t.Errorf("it holds %d bytes of space, written at %v; want %d and %v as before", now.Charged, now.Modify, was.Charged, was.Modify)
			}
		})
	}
	f := newOpened(t, 0)
	f.make(t, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	id := f.open(t, "d", writeData, directoryFile)
	for _, class := range []uint8{setAllocation, setEndOfFile} {
		if status := f.sets(t, id, class, le(uint64(0)), vfs.OpSetAttr); status != statusInvalidParameter {
			t.Errorf("class %d of a directory: status %#x, want %#x", class, uint32(status), uint32(statusInvalidParameter))
		}
	}
}

// A disposition marks the file at once or takes the mark back, in either class,
// and is refused, with no mark, for a read-only file and for a directory with an
// entry in it, one SMB does not show included.
func TestSetDisposition(t *testing.T) {
	f := newOpened(t, 0)
	for i, c := range []struct {
		name  string
		kind  vfs.CreateArgs
		entry string // in the directory
		flags vfs.FileFlags
		want  core.Status
	}{
		{"a file", vfs.CreateArgs{Kind: vfs.CreateRegular}, "", 0, 0},
		{"an empty directory", vfs.CreateArgs{Kind: vfs.CreateDir}, "", 0, 0},
		{"a directory with a file", vfs.CreateArgs{Kind: vfs.CreateDir}, "in", 0, statusDirectoryNotEmpty},
		{"a directory with a file SMB hides", vfs.CreateArgs{Kind: vfs.CreateDir}, "\xff", 0, statusDirectoryNotEmpty},
		{"a read-only file", vfs.CreateArgs{Kind: vfs.CreateRegular}, "", vfs.FlagReadOnly, statusCannotDelete},
		{"a read-only directory", vfs.CreateArgs{Kind: vfs.CreateDir}, "", vfs.FlagReadOnly, statusCannotDelete},
	} {
		name := fmt.Sprint("o", i)
		h := f.make(t, name, c.kind)
		if c.entry != "" {
			if _, err := f.Mem.Create(t.Context(), f.Mem.Admin(), h, []byte(c.entry), vfs.CreateArgs{Kind: vfs.CreateRegular}); err != nil {
				t.Fatal(err)
			}
		}
		f.marked(t, h, c.flags)
		id := f.open(t, name, deleteFile, 0)
		for class, as := range map[uint8][2][]byte{
			setDisposition:   {{1}, {0}},
			setDispositionEx: {le(uint32(1)), le(uint32(0))},
		} {
			if status := f.sets(t, id, class, as[0], vfs.OpSetAttr); status != c.want || f.deletes(t, h) != (c.want == 0) {
				t.Errorf("class %d deletes %s: status %#x, marked %t; want %#x", class, c.name, uint32(status), f.deletes(t, h), uint32(c.want))
			}
			if status := f.sets(t, id, class, as[1], vfs.OpSetAttr); status != 0 || f.deletes(t, h) {
				t.Errorf("class %d keeps %s: status %#x, marked %t; want success and no mark", class, c.name, uint32(status), f.deletes(t, h))
			}
		}
	}

	// The service's answer for the open of a named stream.
	f.filled(t, "f", 1)
	id := f.open(t, "f", deleteFile, 0)
	f.Faults.Fail(vfs.OpSetAttr, vfs.ErrInvalid)
	if status := f.sets(t, id, setDisposition, []byte{1}, vfs.OpSetAttr); status != statusNotSupported {
		t.Errorf("a delete of a named stream: status %#x, want %#x", uint32(status), uint32(statusNotSupported))
	}
}

// With POSIX semantics the name goes at the set and nothing is left pending; the
// ignore read-only flag deletes a read-only file through an open that may write
// its attributes; without the delete flag both say nothing; and a flag the server
// does not serve is refused before any call.
func TestTheFlagsOfADisposition(t *testing.T) {
	const deletes, posix, image, onClose, ignoresReadOnly = 0x1, 0x2, 0x4, 0x8, 0x10
	f := newOpened(t, 0)
	f.filled(t, "f", 1)
	id := f.open(t, "f", deleteFile, 0)
	for _, flags := range []uint32{onClose, deletes | onClose, deletes | 0x20, deletes | 1<<31} {
		if status := f.sets(t, id, setDispositionEx, le(flags)); status != statusNotSupported {
			t.Errorf("the flags %#x: status %#x, want %#x", flags, uint32(status), uint32(statusNotSupported))
		}
	}
	if status := f.sets(t, id, setDispositionEx, le(uint32(deletes|posix|image)), vfs.OpSetAttr); status != 0 {
		t.Fatalf("a POSIX delete: status %#x", uint32(status))
	}
	if _, there := f.stat(t, "f"); there {
		t.Error("after a POSIX delete the name is there still")
	}
	const atLinks = 8 + 8 // AllocationSize and EndOfFile
	if standard := f.tells(t, id, 5); !bytes.HasPrefix(standard[atLinks:], append(le(uint32(0)), 0)) {
		t.Errorf("after a POSIX delete Standard is % x, want NumberOfLinks 0 and DeletePending 0", standard)
	}

	h := f.filled(t, "ro", 1)
	f.marked(t, h, vfs.FlagReadOnly)
	may, mayNot := f.open(t, "ro", deleteFile|writeAttributes, 0), f.open(t, "ro", deleteFile, 0)
	for _, c := range []struct {
		name  string
		id    wire.FileID
		flags uint32
		want  core.Status
		marks bool
	}{
		{"without the flag", may, deletes, statusCannotDelete, false},
		{"through an open that may not write attributes", mayNot, deletes | ignoresReadOnly, statusCannotDelete, false},
		{"through one that may", may, deletes | ignoresReadOnly, 0, true},
		{"taken back, its other flags set", may, posix | ignoresReadOnly, 0, false},
	} {
		if status := f.sets(t, c.id, setDispositionEx, le(c.flags), vfs.OpSetAttr); status != c.want || f.deletes(t, h) != c.marks {
			t.Errorf("a read-only file's delete %s: status %#x, marked %t; want %#x, %t", c.name, uint32(status), f.deletes(t, h), uint32(c.want), c.marks)
		}
	}
}

// The read-only attribute keeps a file's data and its name from going, not the
// rest: a new open of the file renames it, sets an extended attribute and clears
// the attribute, and a directory marked so takes a new file. Catches the attribute
// asked of every change of its file, or enforced on a directory's contents.
func TestAReadOnlyFileTakesTheOtherChanges(t *testing.T) {
	f := newOpened(t, 0)
	f.marked(t, f.filled(t, "f", 1), vfs.FlagReadOnly)
	f.marked(t, f.make(t, "d", vfs.CreateArgs{Kind: vfs.CreateDir}), vfs.FlagReadOnly)
	id := f.open(t, "f", deleteFile|writeEAs|writeAttributes, 0)
	for _, c := range []struct {
		name  string
		class uint8
		info  []byte
		due   vfs.Op
	}{
		{"a rename", setRename, nameOf(0, 0, "n"), vfs.OpRename},
		{"an extended attribute", setFullEa, eaSet([2]string{"a", "1"}), vfs.OpChangeXattrs},
		{"the attribute's clear", setBasic, basicOf(0, 0, 0, 0, normalBit), vfs.OpSetAttr},
	} {
		if status := f.sets(t, id, c.class, c.info, c.due); status != 0 {
			t.Errorf("%s of a read-only file: status %#x, want success", c.name, uint32(status))
		}
	}
	if file, ok := f.at(t, "n"); !ok || file.Flags != 0 {
		t.Errorf("the file is at its new name: %t, with the flags %#x; want it there with none", ok, file.Flags)
	}
	if status, _ := f.create(t, createMessage{Name: `d\in`, CreateDisposition: makeNew}, true); status != 0 {
		t.Errorf("a create in a read-only directory: status %#x, want success", uint32(status))
	}
}

// The position and the mode are the open's alone, with no call: its own queries
// answer what it was last set to, a CREATE's options until then, and a value no
// open takes changes neither.
func TestThePositionAndTheModeAreTheOpens(t *testing.T) {
	const at = uint64(0x1122334455667788)
	f := newOpened(t, 0)
	f.filled(t, "f", 1)
	id, other := f.open(t, "f", readAttributes, writeThrough|sequentialOnly), f.open(t, "f", readAttributes, 0)
	asks := func(when string, of wire.FileID, position uint64, mode uint32) {
		t.Helper()
		const inAll = 40 + 24 + 8 + 4 + 4 // Basic, Standard, Internal, Ea and Access
		all := f.tells(t, of, 18)[inAll:]
		if !bytes.Equal(f.tells(t, of, setPosition), le(position)) || !bytes.Equal(f.tells(t, of, setMode), le(mode)) || !bytes.HasPrefix(all, le(position, mode)) {
			t.Errorf("%s: Position % x, Mode % x and both in All % x; want %#x and %#x",
				when, f.tells(t, of, setPosition), f.tells(t, of, setMode), all[:12], position, mode)
		}
	}
	asks("as created", id, 0, writeThrough|sequentialOnly)
	if status := f.sets(t, id, setPosition, le(at)); status != 0 {
		t.Errorf("a position: status %#x", uint32(status))
	}
	for _, mode := range []uint32{sequentialOnly, writeThrough, 0, writeThrough | sequentialOnly} {
		if status := f.sets(t, id, setMode, le(mode)); status != 0 {
			t.Errorf("a mode of %#x: status %#x", mode, uint32(status))
		}
		asks(fmt.Sprintf("a mode of %#x", mode), id, at, mode)
	}
	for class, info := range map[uint8][]byte{setPosition: le(uint64(1 << 63)), setMode: le(uint32(unbuffered))} {
		if status := f.sets(t, id, class, info); status != statusInvalidParameter {
			t.Errorf("class %d set to % x: status %#x, want %#x", class, info, uint32(status), uint32(statusInvalidParameter))
		}
	}
	for _, synchronous := range []uint32{0x10, 0x20} {
		if status := f.sets(t, id, setMode, le(synchronous)); status != statusInvalidParameter {
			t.Errorf("a mode of %#x: status %#x, want %#x", synchronous, uint32(status), uint32(statusInvalidParameter))
		}
	}
	asks("after the refusals", id, at, writeThrough|sequentialOnly)
	asks("the other open", other, 0, 0)
}

// Each WRITE through an open is stable from the set that asks write-through on and
// no more once one takes it back.
func TestAWriteFollowsTheModeSet(t *testing.T) {
	f := newOpenFile(t, pattern(1))
	for _, c := range []struct {
		mode uint32
		want vfs.Stability
	}{{writeThrough, vfs.FileSync}, {0, vfs.Unstable}} {
		if rep := f.sends(t, 0x0311, sets{ofFile, setMode, le(c.mode)}.of(f.id)); rep.Status != 0 {
			t.Fatalf("a mode of %#x: status %#x", c.mode, uint32(rep.Status))
		}
		if rep := f.sends(t, 0x0311, writeOf(f.id, 0, 0, []byte("x")), vfs.OpWrite); rep.Status != 0 || f.svc.stability != c.want {
			t.Errorf("after a mode of %#x a WRITE is answered %#x, asked %v; want success and %v", c.mode, uint32(rep.Status), f.svc.stability, c.want)
		}
	}
}

// eaSet is a FileFullEaInformation of eas, each a name and its value.
func eaSet(eas ...[2]string) []byte {
	var b []byte
	for i, ea := range eas {
		e := entry(0, ea[0], ea[1])
		if i < len(eas)-1 {
			e = append(e, make([]byte, -len(e)&3)...)
			binary.LittleEndian.PutUint32(e, uint32(len(e)))
		}
		b = append(b, e...)
	}
	return b
}

// The attributes of a list are set in one call, by name with letter case aside,
// and an empty value removes one, as the open was granted, whatever the file's mode
// becomes. A list too long, with a name no file takes or not well formed, and one
// set on a symbolic link, change nothing.
func TestSetFullEa(t *testing.T) {
	f := newOpened(t, 0)
	h := f.filled(t, "f", 1)
	id := f.open(t, "f", writeEAs, 0)
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithMode(0)}); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("v", 40_000)
	for _, c := range []struct {
		name string
		list []byte
		want core.Status
		due  []vfs.Op
		left map[string]string
	}{
		{"three, two of one name", eaSet([2]string{"one", "1"}, [2]string{"two", "2"}, [2]string{"ONE", "3"}), 0, []vfs.Op{vfs.OpChangeXattrs}, map[string]string{"one": "3", "two": "2"}},
		{"one removed and one never there", eaSet([2]string{"Two", ""}, [2]string{"none", ""}), 0, []vfs.Op{vfs.OpChangeXattrs}, map[string]string{"one": "3"}},
		{"two too long together", eaSet([2]string{"a", long}, [2]string{"b", long}), 0xC0000050, []vfs.Op{vfs.OpChangeXattrs}, map[string]string{"one": "3"}},
		{"cut short", eaSet([2]string{"a", "1"}, [2]string{"b", "2"})[:21], statusEaListInconsistent, nil, map[string]string{"one": "3"}},
		{"shorter than an entry", []byte{0, 0, 0}, statusEaListInconsistent, nil, map[string]string{"one": "3"}},
		{"more than a file may hold", eaList(1025), statusEaListInconsistent, nil, map[string]string{"one": "3"}},
	} {
		if status := f.sets(t, id, setFullEa, c.list, c.due...); status != c.want {
			t.Errorf("a list of %s: status %#x, want %#x", c.name, uint32(status), uint32(c.want))
		}
		xs, err := f.Mem.Xattrs(t.Context(), f.Mem.Admin(), h)
		left := map[string]string{}
		for _, x := range xs {
			left[string(x.Name)] = string(x.Value)
		}
		if err != nil || !maps.Equal(left, c.left) {
			t.Errorf("a list of %s leaves %.80q, %v; want %q", c.name, fmt.Sprint(left), err, c.left)
		}
	}

	// MS-FSCC 2.4.16's names and flags, each refused behind an entry that is well.
	names := []string{"", strings.Repeat("n", 255)}
	for c := range byte(' ') {
		names = append(names, "a"+string(rune(c))+"b")
	}
	for _, c := range `\/:*?"<>|,+=[];` {
		names = append(names, "a"+string(c)+"b")
	}
	for _, name := range names {
		if status := f.sets(t, id, setFullEa, eaSet([2]string{"a", "1"}, [2]string{name, "2"})); status != statusInvalidEaName {
			t.Errorf("an attribute named %q: status %#x, want %#x", name, uint32(status), uint32(statusInvalidEaName))
		}
	}
	for flags := range 256 {
		one := eaSet([2]string{"f", "1"})
		one[4] = byte(flags) // after NextEntryOffset
		want, due := statusInvalidEaName, []vfs.Op(nil)
		if flags == 0 || flags == 0x80 { // none, and FILE_NEED_EA
			want, due = 0, []vfs.Op{vfs.OpChangeXattrs}
		}
		if status := f.sets(t, id, setFullEa, one, due...); status != want {
			t.Errorf("an attribute of flags %#x: status %#x, want %#x", flags, uint32(status), uint32(want))
		}
	}
	for _, name := range []string{strings.Repeat("n", 254), "user.a b~\x7f", "m\u00fcnchen"} {
		if status := f.sets(t, id, setFullEa, eaSet([2]string{name, "1"}), vfs.OpChangeXattrs); status != 0 {
			t.Errorf("an attribute named %q: status %#x, want success", name, uint32(status))
		}
	}

	f.make(t, "l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("f")})
	id = f.open(t, "l", writeEAs, reparsePoint)
	if status := f.sets(t, id, setFullEa, eaSet([2]string{"a", "1"})); status != statusEAsNotSupported {
		t.Errorf("a symbolic link's: status %#x, want %#x", uint32(status), uint32(statusEAsNotSupported))
	}
}

// Each class asks its right of the open and its structure whole, before the
// service is asked. A class added to SET_INFO is held to the table's values,
// which MS-SMB2 3.3.5.21.1 and MS-FSCC 2.4 give.
func TestASetAsksItsRightAndItsLength(t *testing.T) {
	const lengthMismatch core.Status = 0xC0000004
	classes := map[uint8]struct {
		length int
		right  vfs.Access
	}{
		setBasic: {40, writeAttributes}, setDisposition: {1, deleteFile}, setPosition: {8, 0}, setFullEa: {0, writeEAs},
		setMode: {4, 0}, setAllocation: {8, writeData}, setEndOfFile: {8, writeData}, setDispositionEx: {4, deleteFile},
		setRename: {20, 0}, setLink: {20, 0}, // a rename asks delete once its target is judged
	}
	for class := range setClasses {
		if _, ok := classes[class]; !ok {
			t.Errorf("class %d has no right and length to compare", class)
		}
	}
	f := newOpened(t, 0)
	f.filled(t, "f", 1)
	id := f.open(t, "f", readData, 0)
	granted := func(access vfs.Access) {
		f.state.Files.Change(f.state.Tree.ID, id, func(o *protocol.Open) { o.Access = access })
	}
	for class, c := range classes {
		if c.right != 0 {
			granted(allAccess &^ c.right)
			if status := f.sets(t, id, class, make([]byte, max(c.length, 1))); status != statusAccessDenied {
				t.Errorf("class %d through an open granted all but %#x: status %#x, want %#x", class, c.right, uint32(status), uint32(statusAccessDenied))
			}
		}
		if c.length > 1 {
			granted(c.right)
			if status := f.sets(t, id, class, make([]byte, c.length-1)); status != lengthMismatch {
				t.Errorf("class %d of %d bytes: status %#x, want %#x", class, c.length-1, uint32(status), uint32(lengthMismatch))
			}
		}
	}
}

// A class MS-FSCC lets a client set and the server does not, one it only lets one
// query, one it does not have, and what the management API alone sets, each
// have their refusal, with no call.
func TestTheClassesNotSet(t *testing.T) {
	const invalidClass = 0xC0000003
	f := newOpened(t, 0)
	f.filled(t, "f", 1)
	id := f.open(t, "f", readData, 0)
	f.state.Files.Change(f.state.Tree.ID, id, func(o *protocol.Open) { o.Access = allAccess })
	for _, c := range []struct {
		name        string
		kind, class uint8
		want        core.Status
	}{
		{"a pipe", ofFile, 23, statusNotSupported},
		{"an object ID", ofFile, 29, statusNotSupported},
		{"a quota class", ofFile, 32, statusNotSupported},
		{"a valid data length", ofFile, 39, statusNotSupported},
		{"a short name", ofFile, 40, statusNotSupported},
		{"an extended rename", ofFile, 65, statusNotSupported},
		{"Standard, which is queried only", ofFile, 5, invalidClass},
		{"All, which is queried only", ofFile, 18, invalidClass},
		{"class 0", ofFile, 0, invalidClass},
		{"class 255", ofFile, 255, invalidClass},
		{"a volume's label", ofVolume, 2, statusAccessDenied},
		{"a volume's control", ofVolume, 6, statusAccessDenied},
		{"a volume's object ID", ofVolume, 8, statusNotSupported},
		{"a volume's driver path", ofVolume, 9, statusNotSupported},
		{"a volume's flags", ofVolume, 10, statusNotSupported},
		{"a volume's size, which is queried only", ofVolume, 3, invalidClass},
		{"volume class 12", ofVolume, 12, invalidClass},
		{"a security descriptor", 3, 0, statusNotSupported},
		{"a quota", 4, 0, statusAccessDenied},
		{"InfoType 0", 0, setBasic, statusInvalidParameter},
		{"InfoType 5", 5, setBasic, statusInvalidParameter},
	} {
		if rep := f.does(t, sets{c.kind, c.class, make([]byte, 64)}.of(id)); rep.Status != c.want {
			t.Errorf("%s: status %#x, want %#x", c.name, uint32(rep.Status), uint32(c.want))
		}
	}
	for kind := range 256 {
		for class := range 256 {
			c, err := setClassOf(uint8(kind), uint8(class))
			refused := false
			for _, with := range []error{core.ErrNotSupported, errInfoClass, core.ErrDecode, vfs.ErrAccess} {
				refused = refused || errors.Is(err, with)
			}
			if (err == nil) != (c.run != nil) || err != nil && !refused {
				t.Errorf("class %d of InfoType %d is neither set nor refused by name: %v", class, kind, err)
			}
		}
	}
}

// A SET_INFO of no open, of nothing, or of more than it pays for is refused before
// its class is looked at.
func TestASetInfoRefusedOutright(t *testing.T) {
	f := newOpened(t, 0)
	f.filled(t, "f", 1)
	id := f.open(t, "f", readData, 0)
	paid := sets{ofFile, 255, make([]byte, 65537)}
	unpaid := paid.of(id)
	unpaid[6]--
	nothing := sets{ofFile, 255, []byte{0}}.of(id)
	binary.LittleEndian.PutUint32(nothing[wire.HeaderLen+4:], 0)
	for _, c := range []struct {
		name string
		msg  []byte
		want core.Status
	}{
		{"of no open", paid.of(wire.FileID{Persistent: id.Persistent, Volatile: id.Volatile + 1}), statusFileClosed},
		{"of 64 KiB and a byte, paid for", paid.of(id), 0xC0000003},
		{"of 64 KiB and a byte, a credit short", unpaid, statusInvalidParameter},
		{"of nothing", nothing, statusInvalidParameter},
	} {
		if rep := f.does(t, c.msg); rep.Status != c.want {
			t.Errorf("a SET_INFO %s: status %#x, want %#x", c.name, uint32(rep.Status), uint32(c.want))
		}
	}
}

// An error of the one call a class makes is the answer's: no set is answered
// success that the service refused.
func TestAnErrorOfASetIsAnswered(t *testing.T) {
	f := newOpened(t, 0)
	f.filled(t, "f", 1)
	id := f.open(t, "f", writeData|deleteFile|writeAttributes|writeEAs, 0)
	for class, info := range map[uint8][]byte{
		setBasic: basicOf(0, 0, 0, 0, hiddenBit), setDisposition: {1}, setDispositionEx: le(uint32(1)),
		setAllocation: le(uint64(0)), setEndOfFile: le(uint64(0)), setFullEa: eaSet([2]string{"a", "1"}),
		setRename: nameOf(0, 0, "n"), setLink: nameOf(0, 0, "n"),
	} {
		op := vfs.OpSetAttr
		switch class {
		case setFullEa:
			op = vfs.OpChangeXattrs
		case setRename:
			op = vfs.OpRename
		case setLink:
			op = vfs.OpLink
		}
		f.Faults.Fail(op, &vfs.Delay{Cause: vfs.DelayResources})
		if status := f.sets(t, id, class, info, op); status != statusInsufficientResources {
			t.Errorf("class %d, its call failed: status %#x, want %#x", class, uint32(status), uint32(statusInsufficientResources))
		}
	}

	// An open the service no longer has loses its entry: the second set makes no call.
	f.Faults.Fail(vfs.OpSetAttr, &vfs.StateError{Kind: vfs.StateBadState})
	for _, due := range [][]vfs.Op{{vfs.OpSetAttr}, nil} {
		if status := f.sets(t, id, setEndOfFile, le(uint64(0)), due...); status != statusFileClosed {
			t.Errorf("a set through an open that is gone, %d calls due: status %#x, want %#x", len(due), uint32(status), uint32(statusFileClosed))
		}
	}
}

// Every SET_INFO captured from the reference server's client decodes whole.
func TestTheCapturedSetInfosDecode(t *testing.T) {
	found := 0
	for _, names := range []string{"samba-*-setinfo-*-request.hex", "samba-sd-setsecurity-request.hex"} {
		files, err := filepath.Glob("../wire/testdata/golden/" + names)
		if err != nil {
			t.Fatal(err)
		}
		found += len(files)
		for _, file := range files {
			name := strings.TrimSuffix(filepath.Base(file), ".hex")
			body := golden(t, name)[wire.HeaderLen:]
			var got setInfoRequest
			if n, err := got.DecodeWire(body, 0x0311); err != nil || n != len(body) || got.InfoType != body[2] || got.Class != body[3] || !bytes.Equal(got.Info, body[32:]) {
				t.Errorf("%s decodes to %+v (%d of %d bytes, %v)", name, got, n, len(body), err)
			}
		}
	}
	if found < 7 {
		t.Errorf("%d captures found, want at least 7", found)
	}
}

// FuzzSetInfo: whatever a SET_INFO says after its FileId, through the open of a
// file, a directory or a symbolic link, it is answered with no panic, and one
// refused leaves the file as it was.
func FuzzSetInfo(f *testing.F) {
	for class, info := range map[uint8][]byte{
		setBasic: basicOf(suspends, resumes, filetime1970, 0, hiddenBit), setDisposition: {1}, setPosition: le(uint64(7)), setMode: le(uint32(2)),
		setAllocation: le(uint64(1)), setEndOfFile: le(uint64(1)), setDispositionEx: le(uint32(0x13)),
		setFullEa: eaSet([2]string{"a", "1"}, [2]string{"b", ""}, [2]string{"A", "2"}),
	} {
		for kind := range uint8(3) {
			f.Add(kind, class, info)
			f.Add(kind, class, info[:len(info)/2])
		}
	}
	errs, open := errorTable(), vfs.Attrs{}.WithMode(0o777)
	makes := [3]vfs.CreateArgs{{Kind: vfs.CreateRegular, Attrs: open}, {Kind: vfs.CreateDir, Attrs: open}, {Kind: vfs.CreateSymlink, Target: []byte("x")}}
	f.Fuzz(func(t *testing.T, kind, class uint8, info []byte) {
		const longest = 1 << 20                                        // the in-memory content holds every byte of a file it extends
		if len(info) == 0 || class == setRename || class == setLink || // FuzzNewName's
			class == setEndOfFile && len(info) >= 8 && binary.LittleEndian.Uint64(info)&math.MaxInt64 > longest {
			return
		}
		s := memory.NewTB(t) // of this input's own: what one leaves in a store slows the next
		h, ctx, name := &Handlers{VFS: s}, t.Context(), []byte("f")
		call := s.Admin()
		call.Caps, call.Session = vfs.SMBCaps, vfs.SessionRef{ID: 1}
		client := vfs.ClientInfo{Protocol: protocolSMB, Name: []byte("pc"), Recovery: recoverByReconnect}
		var err error
		if call.Client, _, err = s.Connect(ctx, call, client, &vfstest.Callbacks{}); err != nil {
			t.Fatal(err)
		}
		// Over SMB the administrator deletes a file only where its directory lets it.
		if _, err := s.SetAttr(ctx, s.Admin(), vfs.Target{H: s.Store.Root}, vfs.AttrChange{Attrs: open}); err != nil {
			t.Fatal(err)
		}
		made, err := s.Create(ctx, s.Admin(), s.Store.Root, name, makes[int(kind)%len(makes)])
		if err != nil {
			t.Fatal(err)
		}
		const every = writeData | deleteFile | writeAttributes | writeEAs
		res, err := s.Open(ctx, call, vfs.OpenRequest{Dir: s.Store.Root, Name: name, Disposition: vfs.OpenExisting, Access: every})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := s.Close(ctx, call, res.Ref, vfs.Seqs{}); err != nil {
				t.Fatal(err)
			}
		}()
		state := newChain()
		id, err := state.Files.Add(protocol.Open{Tree: onTree, Ref: res.Ref, Access: every, Directory: res.File.IsDir(), Symlink: res.File.Type == vfs.TypeSymlink})
		if err != nil {
			t.Fatal(err)
		}
		look := func() (vfs.File, []vfs.Xattr) {
			file, err := s.GetAttr(ctx, s.Admin(), made.Handle)
			if err != nil {
				t.Fatal(err)
			}
			xs, err := s.Xattrs(ctx, s.Admin(), made.Handle)
			if err != nil {
				t.Fatal(err)
			}
			return file, xs
		}
		was, had := look()
		a := setInfoRequest{InfoType: ofFile, Class: class, Persistent: id.Persistent, Volatile: id.Volatile, Info: info}
		_, err = h.setInfo(ctx, &core.Request{Call: call, Version: 0x0311, State: state}, a)
		if err == nil {
			return
		}
		status, _, _, _ := errs.Map(err, &core.Op{Code: cmdSetInfo}, 0x0311)
		if status == 0 {
			t.Fatalf("%v is answered success", err)
		}
		if is, has := look(); !reflect.DeepEqual(is, was) || !reflect.DeepEqual(has, had) {
			t.Fatalf("answered %#x, the file went from\n%+v %v to\n%+v %v", uint32(status), was, had, is, has)
		}
	})
}
