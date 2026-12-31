package ops

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	setRename, setLink = 10, 11

	allInformation = 18
	normalizedName = 48

	statusDeletePending core.Status = 0xC0000056
)

// nameOf is a FileRenameInformation or, which is alike, a FileLinkInformation
// (MS-FSCC 2.4.42.2, 2.4.28.2).
func nameOf(replace uint8, root uint64, name string) []byte {
	units := le(name)
	return le(replace, [7]byte{}, root, uint32(len(units)), units)
}

// makeIn makes name in dir as an administrator.
func (f *opened) makeIn(t *testing.T, dir vfs.Handle, name string, kind vfs.CreateKind) vfs.Handle {
	t.Helper()
	made, err := f.Mem.Create(t.Context(), f.Mem.Admin(), dir, []byte(name), vfs.CreateArgs{Kind: kind, Attrs: vfs.Attrs{}.WithMode(0o777)})
	if err != nil {
		t.Fatal(err)
	}
	return made.Handle
}

// at is the file path names from the store's root, its names parted by slashes,
// and whether there is one.
func (f *opened) at(t *testing.T, path string) (file vfs.File, ok bool) {
	t.Helper()
	dir := f.Mem.Store.Root
	for name := range strings.SplitSeq(path, "/") {
		h, found, err := f.Mem.Lookup(t.Context(), f.Mem.Admin(), dir, []byte(name))
		if errors.Is(err, vfs.ErrNotFound) {
			return vfs.File{}, false
		}
		if err != nil {
			t.Fatal(err)
		}
		dir, file = h, found
	}
	return file, true
}

// A rename moves what its open was made on to the path it names from the share's
// root, a directory with what is in it; it replaces a file no one has open, only
// where asked, and nothing else; and one refused leaves both names as they were.
func TestRename(t *testing.T) {
	const from = "from"
	f := newOpened(t, 0)
	for i, c := range []struct {
		name    string
		dir     bool   // whether "from" is a directory
		there   string // what "there" names already
		replace uint8
		to      string // as sent, after the case's own directory
		want    core.Status
		as      string // where "from" is afterwards
	}{
		{"a file to a new name", false, "", 0, "n", 0, "n"},
		{"a file into another directory", false, "", 1, `sub\n`, 0, "sub/n"},
		{"a file to a name's own data", false, "", 0, "n::$DATA", 0, "n"},
		{"a file to its own name", false, "", 0, from, 0, from},
		{"a file to its own name, replacing", false, "", 1, from, 0, from},
		{"a file into no directory", false, "", 0, `none\n`, statusObjectPathNotFound, from},
		{"a file into a file", false, "a file", 0, `there\n`, statusObjectPathNotFound, from},
		{"a file through a symbolic link", false, "a symbolic link", 0, `there\n`, statusObjectPathNotFound, from},
		{"a file over a file", false, "a file", 0, "there", statusNameCollision, from},
		{"a file over a file, replacing", false, "a file", 1, "there", 0, "there"},
		{"a file over an open file", false, "an open file", 0, "there", statusNameCollision, from},
		{"a file over an open file, replacing", false, "an open file", 1, "there", statusAccessDenied, from},
		{"a file over a read-only file, replacing", false, "a read-only file", 1, "there", statusAccessDenied, from},
		{"a file over a directory", false, "a directory", 0, "there", statusNameCollision, from},
		{"a file over a directory, replacing", false, "a directory", 1, "there", statusAccessDenied, from},
		{"a file onto its other name", false, "its other name", 0, "there", statusNameCollision, from},
		{"a file onto its other name, replacing", false, "its other name", 1, "there", 0, from}, // both are kept
		{"a directory to a new name", true, "", 1, "n", 0, "n"},
		{"a directory into another", true, "", 0, `sub\n`, 0, "sub/n"},
		{"a directory to its own name, replacing", true, "", 1, from, 0, from},
		{"a directory into itself", true, "", 0, `from\n`, statusInvalidParameter, from},
		{"a directory over an empty one", true, "a directory", 0, "there", statusNameCollision, from},
		{"a directory over an empty one, replacing", true, "a directory", 1, "there", statusAccessDenied, from},
		{"a directory over a file, replacing", true, "a file", 1, "there", statusAccessDenied, from},
	} {
		in := fmt.Sprint("c", i)
		dir := f.makeIn(t, f.Mem.Store.Root, in, vfs.CreateDir)
		kinds := map[bool]vfs.CreateKind{false: vfs.CreateRegular, true: vfs.CreateDir}
		f.makeIn(t, dir, "sub", vfs.CreateDir)
		h := f.makeIn(t, dir, from, kinds[c.dir])
		var err error
		switch c.there {
		case "a file", "a directory":
			f.makeIn(t, dir, "there", kinds[c.there == "a directory"])
		case "an open file":
			f.makeIn(t, dir, "there", vfs.CreateRegular)
			f.open(t, in+`\there`, readData, 0)
		case "a read-only file":
			f.marked(t, f.makeIn(t, dir, "there", vfs.CreateRegular), vfs.FlagReadOnly)
		case "a symbolic link":
			_, err = f.Mem.Create(t.Context(), f.Mem.Admin(), dir, []byte("there"), vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("sub")})
		case "its other name":
			_, err = f.Mem.Link(t.Context(), f.Mem.Admin(), dir, []byte("there"), h)
		}
		if err != nil {
			t.Fatal(err)
		}
		moved, _ := f.at(t, in+"/"+from)
		there, _ := f.at(t, in+"/there")
		id := f.open(t, in+`\`+from, deleteFile, 0)
		var due []vfs.Op
		if c.want != statusObjectPathNotFound {
			due = append(due, vfs.OpRename)
		}
		if status := f.sets(t, id, setRename, nameOf(c.replace, 0, in+`\`+c.to), due...); status != c.want {
			t.Errorf("%s: status %#x, want %#x", c.name, uint32(status), uint32(c.want))
		}
		if now, ok := f.at(t, in+"/"+c.as); !ok || now.Number != moved.Number {
			t.Errorf("%s: %q names file %d, %t; want %d, the one renamed", c.name, c.as, now.Number, ok, moved.Number)
		}
		if _, ok := f.at(t, in+"/"+from); ok != (c.as == from) {
			t.Errorf("%s: the old name is there: %t, want %t", c.name, ok, c.as == from)
		}
		if now, _ := f.at(t, in+"/there"); c.as != "there" && now.Number != there.Number {
			t.Errorf("%s: %q names file %d, want %d still", c.name, "there", now.Number, there.Number)
		}
	}

	// The service's answer for the open of a named stream.
	f.filled(t, "f", 1)
	id := f.open(t, "f", deleteFile, 0)
	f.Faults.Fail(vfs.OpRename, vfs.ErrInvalid)
	if status := f.sets(t, id, setRename, nameOf(0, 0, "g"), vfs.OpRename); status != statusNotSupported {
		t.Errorf("a rename of a named stream: status %#x, want %#x", uint32(status), uint32(statusNotSupported))
	}
}

// A directory with an open file in it keeps its name from an SMB client, is
// renamed over NFS all the same, and once the file is closed the open renames it
// from the name NFS gave it.
func TestADirectoryInUseKeepsItsName(t *testing.T) {
	f := newOpened(t, 0)
	root := f.Mem.Store.Root
	f.makeIn(t, f.makeIn(t, root, "d", vfs.CreateDir), "in", vfs.CreateRegular)
	id, child := f.open(t, "d", deleteFile, 0), f.open(t, `d\in`, readData, 0)
	if status := f.sets(t, id, setRename, nameOf(0, 0, "e"), vfs.OpRename); status != statusAccessDenied {
		t.Errorf("a rename of a directory with an open file: status %#x, want %#x", uint32(status), uint32(statusAccessDenied))
	}
	if _, err := f.Mem.Rename(t.Context(), f.Mem.Admin(), vfs.Target{H: root}, []byte("d"), root, []byte("nfs"), false); err != nil {
		t.Errorf("the same rename over NFS: %v", err)
	}
	if status, _ := f.closeOf(t, 0, child, true); status != 0 {
		t.Fatalf("the close of the file: %#x", uint32(status))
	}
	if status := f.sets(t, id, setRename, nameOf(0, 0, "e"), vfs.OpRename); status != 0 {
		t.Errorf("a rename with the file closed: status %#x, want success", uint32(status))
	}
	if _, ok := f.at(t, "e/in"); !ok {
		t.Error("the directory is not at its new name")
	}
}

// What a target's own spelling refuses is refused alike through every open, with
// no call: the names no file has, a stream's, and a path not from the share's
// root, where a link's may have a backslash before it.
func TestANewNameIsJudgedFirst(t *testing.T) {
	f := newOpened(t, 0)
	f.filled(t, "f", 1)
	f.makeIn(t, f.Mem.Store.Root, "d", vfs.CreateDir)
	mayDelete, mayNot := f.open(t, "f", deleteFile, 0), f.open(t, "f", readData, 0)
	type target struct {
		class uint8
		info  []byte
		want  core.Status
	}
	targets := map[string]target{
		"a rename from a backslash":     {setRename, nameOf(0, 0, `\d\n`), statusInvalidParameter},
		"a link from two":               {setLink, nameOf(0, 0, `\\d\n`), statusInvalidParameter},
		"a rename under a directory":    {setRename, nameOf(0, 1, "n"), statusInvalidParameter},
		"a link under a directory":      {setLink, nameOf(0, 1, "n"), statusInvalidParameter},
		"a rename to a name cut short":  {setRename, nameOf(0, 0, "nn")[:22], statusInvalidParameter},
		"a link of an odd name's bytes": {setLink, le([16]byte{}, uint32(3), "nn"), statusInvalidParameter},
	}
	for name, want := range map[string]core.Status{
		"": statusInvalidParameter, ":other": statusNotSupported, "b:s": statusNotSupported, `d\b:s:$DATA`: statusNotSupported,
		"b:": statusObjectNameInvalid, "b::$INDEX_ALLOCATION": statusObjectNameInvalid, `d:s\b`: statusObjectNameInvalid,
		"a*b": statusObjectNameInvalid, "CON": statusObjectNameInvalid, `..\n`: statusObjectNameInvalid, `d\..\..\n`: statusObjectNameInvalid,
		`d\`: statusObjectNameInvalid, strings.Repeat("n", 256): statusObjectNameInvalid,
	} {
		targets[fmt.Sprintf("a rename to %.20q", name)] = target{setRename, nameOf(1, 0, name), want}
		targets[fmt.Sprintf("a link to %.20q", name)] = target{setLink, nameOf(1, 0, name), want}
		targets[fmt.Sprintf("a link to %.20q from a backslash", name)] = target{setLink, nameOf(1, 0, `\`+name), want}
	}
	for name, c := range targets {
		if status := f.sets(t, mayDelete, c.class, c.info); status != c.want {
			t.Errorf("%s: status %#x, want %#x", name, uint32(status), uint32(c.want))
		}
		if status := f.sets(t, mayNot, c.class, c.info); status != c.want {
			t.Errorf("%s, through an open not granted DELETE: status %#x, want %#x", name, uint32(status), uint32(c.want))
		}
	}
	for _, name := range []string{"n", `none\n`} {
		if status := f.sets(t, mayNot, setRename, nameOf(0, 0, name)); status != statusAccessDenied {
			t.Errorf("a rename to %q through an open not granted DELETE: status %#x, want %#x", name, uint32(status), uint32(statusAccessDenied))
		}
	}
	if file, ok := f.at(t, "f"); !ok || file.Nlink != 1 {
		t.Errorf("the file is at its name: %t, and has %d of them; want it there alone", ok, file.Nlink)
	}
}

// A link is one more name of the open's file, whatever the open is granted: a
// change through one is seen through the other. A name that is taken is kept, by
// ReplaceIfExists too, and a directory takes no second name.
func TestLink(t *testing.T) {
	f := newOpened(t, 0)
	f.filled(t, "f", 3)
	f.filled(t, "there", 1)
	f.makeIn(t, f.Mem.Store.Root, "sub", vfs.CreateDir)
	f.make(t, "alias", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("sub")})
	file, _ := f.at(t, "f")
	there, _ := f.at(t, "there")
	id := f.open(t, "f", readData, 0)
	for i, c := range []struct{ name, as string }{{"b", "b"}, {`sub\n`, "sub/n"}, {`\sub\m`, "sub/m"}, {"c::$DATA", "c"}} {
		status := f.sets(t, id, setLink, nameOf(1, 0, c.name), vfs.OpLink)
		if now, ok := f.at(t, c.as); status != 0 || !ok || now.Number != file.Number || int(now.Nlink) != i+2 {
			t.Errorf("a link to %q: status %#x, and %q names file %d of %d names, %t; want success and file %d of %d",
				c.name, uint32(status), c.as, now.Number, now.Nlink, ok, file.Number, i+2)
		}
	}
	if status := f.sets(t, f.open(t, `sub\n`, writeData, 0), setEndOfFile, le(uint64(1)), vfs.OpSetAttr); status != 0 {
		t.Errorf("a new size through the link: status %#x", uint32(status))
	}
	if now, _ := f.at(t, "f"); now.Size != 1 {
		t.Errorf("the file holds %d bytes under its first name, want the 1 set through the link", now.Size)
	}

	for _, c := range []struct {
		name    string
		replace uint8
		want    core.Status
		due     []vfs.Op
	}{
		{"there", 0, statusNameCollision, []vfs.Op{vfs.OpLink}},
		{"there", 1, statusNameCollision, []vfs.Op{vfs.OpLink}},
		{"sub", 1, statusNameCollision, []vfs.Op{vfs.OpLink}},
		{`none\n`, 0, statusObjectPathNotFound, nil},
		{`there\n`, 0, statusObjectPathNotFound, nil},
		{`alias\n`, 0, statusObjectPathNotFound, nil},
	} {
		if status := f.sets(t, id, setLink, nameOf(c.replace, 0, c.name), c.due...); status != c.want {
			t.Errorf("a link to %q, replacing %d: status %#x, want %#x", c.name, c.replace, uint32(status), uint32(c.want))
		}
	}
	if now, _ := f.at(t, "there"); now.Number != there.Number {
		t.Errorf("the name that was taken is of file %d, want %d still", now.Number, there.Number)
	}
	if status := f.sets(t, f.open(t, "sub", deleteFile, 0), setLink, nameOf(0, 0, "n")); status != statusFileIsADirectory {
		t.Errorf("a link to a directory: status %#x, want %#x", uint32(status), uint32(statusFileIsADirectory))
	}
}

// A file whose last name was removed under its open takes no new one, by a link or
// by a rename.
func TestAFileWithNoNameTakesNone(t *testing.T) {
	f := newOpened(t, 0)
	f.filled(t, "f", 1)
	id := f.open(t, "f", deleteFile, 0)
	if _, err := f.Mem.Unlink(t.Context(), f.Mem.Admin(), vfs.Target{H: f.Mem.Store.Root}, []byte("f")); err != nil {
		t.Fatal(err)
	}
	for class, op := range map[uint8]vfs.Op{setRename: vfs.OpRename, setLink: vfs.OpLink} {
		if status := f.sets(t, id, class, nameOf(0, 0, "n"), op); status != statusAccessDenied {
			t.Errorf("class %d: status %#x, want %#x", class, uint32(status), uint32(statusAccessDenied))
		}
	}
	if _, ok := f.at(t, "n"); ok {
		t.Error("the removed file has a name again")
	}
}

// A directory marked for deletion takes no new name, by a create, a link or a
// rename, and a marked file keeps its own.
func TestWhatIsMarkedForDeletionTakesNoName(t *testing.T) {
	f := newOpened(t, 0)
	f.makeIn(t, f.Mem.Store.Root, "d", vfs.CreateDir)
	f.filled(t, "f", 1)
	f.filled(t, "doomed", 1)
	id, doomed := f.open(t, "f", deleteFile, 0), f.open(t, "doomed", deleteFile, 0)
	if a, b := f.sets(t, f.open(t, "d", deleteFile, 0), setDisposition, []byte{1}, vfs.OpSetAttr), f.sets(t, doomed, setDisposition, []byte{1}, vfs.OpSetAttr); a != 0 || b != 0 {
		t.Fatalf("the marks are answered %#x and %#x", uint32(a), uint32(b))
	}
	if status, _ := f.create(t, createMessage{Name: `d\n`, CreateDisposition: makeNew}, true); status != statusDeletePending {
		t.Errorf("a create in a marked directory: status %#x, want %#x", uint32(status), uint32(statusDeletePending))
	}
	if status := f.sets(t, id, setLink, nameOf(0, 0, `d\n`), vfs.OpLink); status != statusDeletePending {
		t.Errorf("a link into it: status %#x, want %#x", uint32(status), uint32(statusDeletePending))
	}
	if status := f.sets(t, id, setRename, nameOf(0, 0, `d\n`), vfs.OpRename); status != statusDeletePending {
		t.Errorf("a rename into it: status %#x, want %#x", uint32(status), uint32(statusDeletePending))
	}
	if status := f.sets(t, doomed, setRename, nameOf(0, 0, "n"), vfs.OpRename); status != statusDeletePending {
		t.Errorf("a rename of a marked file: status %#x, want %#x", uint32(status), uint32(statusDeletePending))
	}
}

// The open answers the name a rename through it gave its file, as the client
// spelled it, and holds that path's bytes in place of the old one's until it is
// closed; a rename refused, and one onto another name of the file, which moves
// nothing, change neither, and one whose path the node has no room to keep is
// refused before it is made.
func TestAnOpenAnswersTheNameItTook(t *testing.T) {
	f := newOpened(t, 0)
	f.makeIn(t, f.Mem.Store.Root, "sub", vfs.CreateDir)
	h := f.filled(t, "f", 1)
	f.filled(t, "there", 1)
	if _, err := f.Mem.Link(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte("another"), h); err != nil {
		t.Fatal(err)
	}
	before := f.pool.Reserved()
	id := f.open(t, "f", deleteFile, 0)
	answers := func(path string) {
		t.Helper()
		if got, want := f.tells(t, id, normalizedName), le(uint32(2*len(path)), path); !bytes.Equal(got, want) {
			t.Errorf("the open's name is % x, want %q", got, path)
		}
		if held := f.pool.Reserved() - before; held != int64(len(path)) {
			t.Errorf("the open holds %d bytes for %q", held, path)
		}
	}
	answers("f")
	for _, c := range []struct {
		replace uint8
		to, as  string
		want    core.Status
	}{
		{1, "another", "f", 0},
		{0, `sub\longer`, `sub\longer`, 0},
		{0, "there", `sub\longer`, statusNameCollision},
		{1, "another", `sub\longer`, 0},
		{0, "n::$DATA", "n", 0},
	} {
		if status := f.sets(t, id, setRename, nameOf(c.replace, 0, c.to), vfs.OpRename); status != c.want {
			t.Errorf("a rename to %q: status %#x, want %#x", c.to, uint32(status), uint32(c.want))
		}
		answers(c.as)
	}
	rest, err := f.pool.Reserve(f.pool.Left(netip.Addr{}))
	if err != nil {
		t.Fatal(err)
	}
	if status := f.sets(t, id, setRename, nameOf(0, 0, "m")); status != statusInsufficientResources {
		t.Errorf("a rename with no room for its path: status %#x, want %#x", uint32(status), uint32(statusInsufficientResources))
	}
	rest.Release()
	answers("n")
	if status, _ := f.closeOf(t, 0, id, true); status != 0 || f.pool.Reserved() != before {
		t.Errorf("the close: status %#x, %d bytes still held", uint32(status), f.pool.Reserved()-before)
	}
}

// A directory of the target's path removed after its lookup is a path that is not
// found, for a rename and for a link.
func TestANewNameInADirectoryRemovedMeanwhile(t *testing.T) {
	for name, c := range map[string]struct {
		class uint8
		op    vfs.Op
	}{"a rename": {setRename, vfs.OpRename}, "a link": {setLink, vfs.OpLink}} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			f.makeIn(t, f.Mem.Store.Root, "d", vfs.CreateDir)
			f.filled(t, "f", 1)
			id := f.open(t, "f", deleteFile, 0)
			hold, removed := f.Faults.Hold(c.op), make(chan error, 1)
			go func() {
				<-hold.Reached()
				_, err := f.Mem.Rmdir(t.Context(), f.Mem.Admin(), vfs.Target{H: f.Mem.Store.Root}, []byte("d"))
				removed <- err
				hold.Release()
			}()
			status := f.sets(t, id, c.class, nameOf(0, 0, `d\n`), c.op)
			if err := <-removed; err != nil {
				t.Fatalf("the removal of the directory: %v", err)
			}
			if status != statusObjectPathNotFound {
				t.Errorf("status %#x, want %#x", uint32(status), uint32(statusObjectPathNotFound))
			}
		})
	}
}

// removesShareAt removes the share once the next op has reached the service, and only
// then lets the op go on. What it returns is closed when that is done, or a minute has
// passed with no op.
func (f *opened) removesShareAt(t *testing.T, op vfs.Op) <-chan struct{} {
	t.Helper()
	share, _, err := f.Mem.Store.Root.Parse()
	if err != nil {
		t.Fatal(err)
	}
	hold, removed := f.Faults.Hold(op), make(chan struct{})
	go func() {
		defer close(removed)
		defer hold.Release()
		select {
		case <-hold.Reached():
			f.Mem.RemoveShare(t, share)
		case <-time.After(time.Minute):
			t.Error("the op never reached the service")
		}
	}()
	return removed
}

// A share removed while a new name is given in one of its directories is told as the
// share's end, not as a path that is not found.
func TestANewNameWhileItsShareIsRemoved(t *testing.T) {
	for name, c := range map[string]struct {
		class uint8
		op    vfs.Op
	}{"a rename": {setRename, vfs.OpRename}, "a link": {setLink, vfs.OpLink}} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			f.makeIn(t, f.Mem.Store.Root, "d", vfs.CreateDir)
			f.filled(t, "f", 1)
			id := f.open(t, "f", deleteFile, 0)
			removed := f.removesShareAt(t, c.op)
			status := f.sets(t, id, c.class, nameOf(0, 0, `d\n`), c.op)
			<-removed
			if status != statusNetworkNameDeleted {
				t.Errorf("status %#x, want %#x", uint32(status), uint32(statusNetworkNameDeleted))
			}
		})
	}
}

// An open whose file has the name asked for already answers that name after a
// rename to it: one another caller gave the file, and one in the letters its share
// holds it by. Catches an open that keeps a name its file does not have.
func TestAnOpenTakesTheNameItsFileHas(t *testing.T) {
	for name, c := range map[string]struct {
		mem       func(*testing.T) *memory.Service
		is, open  string // the file's name, and the one its open is made by
		meanwhile string // the name another caller gives it then, if any
		to        string
	}{
		"given by another caller":  {memory.New, "f", "f", "g", "g"},
		"spelled as the share has": {memory.NewCaseInsensitive, "README", "readme", "", "README"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOpenedOver(t, 0, c.mem)
			f.filled(t, c.is, 1)
			id := f.open(t, c.open, readAttributes|deleteFile, 0)
			if c.meanwhile != "" {
				if _, err := f.Mem.Rename(t.Context(), f.Mem.Admin(), vfs.Target{H: f.Mem.Store.Root}, []byte(c.is), f.Mem.Store.Root, []byte(c.meanwhile), true); err != nil {
					t.Fatal(err)
				}
			}
			if status := f.sets(t, id, setRename, nameOf(0, 0, c.to), vfs.OpRename); status != 0 {
				t.Fatalf("the rename to %q: status %#x, want a success", c.to, uint32(status))
			}
			all, want := f.tells(t, id, allInformation), le(uint32(2+2*len(c.to)), `\`+c.to)
			if !bytes.HasSuffix(all, want) { // FileNormalizedNameInformation is refused on a share that folds case
				t.Errorf("FileAllInformation is % x, want it to end with %q", all, c.to)
			}
		})
	}
}

// A rename and a link on a share that was removed are told so, which has the client
// drop its tree.
func TestANewNameOnARemovedShare(t *testing.T) {
	f := newOpened(t, 0)
	f.filled(t, "f", 1)
	id := f.open(t, "f", deleteFile, 0)
	share, _, err := f.Mem.Store.Root.Parse()
	if err != nil {
		t.Fatal(err)
	}
	f.Mem.RemoveShare(t, share)
	for class, op := range map[uint8]vfs.Op{setRename: vfs.OpRename, setLink: vfs.OpLink} {
		if status := f.sets(t, id, class, nameOf(0, 0, "n"), op); status != statusNetworkNameDeleted {
			t.Errorf("class %d: status %#x, want %#x", class, uint32(status), uint32(statusNetworkNameDeleted))
		}
	}
}

// A new name the share's rule refuses is told as one, whatever takes it. Catches a
// file's answered as the refusal of a named stream's open.
func TestANewNameTheShareRefuses(t *testing.T) {
	f := newOpenedOver(t, 0, memory.NewCaseInsensitive)
	f.makeIn(t, f.Mem.Store.Root, "f", vfs.CreateRegular)
	f.makeIn(t, f.Mem.Store.Root, "d", vfs.CreateDir)
	file, dir := f.open(t, "f", deleteFile, 0), f.open(t, "d", deleteFile, 0)
	for _, to := range []string{"n.", "n "} {
		for name, status := range map[string]core.Status{
			"a file's rename":      f.sets(t, file, setRename, nameOf(0, 0, to), vfs.OpRename),
			"a directory's rename": f.sets(t, dir, setRename, nameOf(0, 0, to), vfs.OpRename),
			"a link":               f.sets(t, file, setLink, nameOf(0, 0, to), vfs.OpLink),
		} {
			if status != statusObjectNameInvalid {
				t.Errorf("%s to %q: status %#x, want %#x", name, to, uint32(status), uint32(statusObjectNameInvalid))
			}
		}
	}
}

// An administrator's delete on close, granted by backup intent of a file that is
// closed to them, is done at the close; one that can't be done by then leaves the
// file, and the CLOSE is a success all the same.
func TestADeleteOnCloseKeepsItsGrant(t *testing.T) {
	const immutable = 1 << 4 // the store's flag, which pkg/vfs does not name
	for name, stays := range map[string]bool{"done": false, "refused at the close": true} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			bob := f.Mem.AddUser(t, "bob", 1001)
			dir := f.makeIn(t, f.Mem.Store.Root, "d", vfs.CreateDir)
			set := func(h vfs.Handle, a vfs.Attrs) {
				t.Helper()
				if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: a}); err != nil {
					t.Fatal(err)
				}
			}
			set(f.makeIn(t, dir, "f", vfs.CreateRegular), vfs.Attrs{}.WithOwner(bob).WithMode(0))
			set(dir, vfs.Attrs{}.WithOwner(bob).WithMode(0o700))
			m := createMessage{Name: `d\f`, DesiredAccess: deleteFile, CreateOptions: deleteOnClose, CreateDisposition: openOnly}
			if status, _ := f.create(t, m, true); status != statusAccessDenied {
				t.Errorf("with no backup intent the CREATE is answered %#x, want %#x", uint32(status), uint32(statusAccessDenied))
			}
			m.CreateOptions |= backupIntent
			if status, _ := f.create(t, m, true); status != 0 {
				t.Fatalf("the CREATE is answered %#x, want success", uint32(status))
			}
			if stays {
				set(dir, vfs.Attrs{}.WithFlags(immutable))
			}
			if status, _ := f.closeOf(t, 0, f.state.Current.ID, true); status != 0 {
				t.Errorf("the CLOSE is answered %#x, want success", uint32(status))
			}
			if _, ok := f.at(t, "d/f"); ok != stays {
				t.Errorf("after the close the file is there: %t, want %t", ok, stays)
			}
		})
	}
}

// Where names compare without case, a file, and a directory, takes a new
// spelling of its own name with no leave to replace.
func TestARenameRespellsAName(t *testing.T) {
	f := newOpenedOver(t, 0, memory.NewCaseInsensitive)
	for name, kind := range map[string]vfs.CreateKind{"file": vfs.CreateRegular, "dir": vfs.CreateDir} {
		f.makeIn(t, f.Mem.Store.Root, name, kind)
		to := strings.ToUpper(name)
		if status := f.sets(t, f.open(t, name, deleteFile, 0), setRename, nameOf(0, 0, to), vfs.OpRename); status != 0 {
			t.Errorf("a rename of %q to %q: status %#x, want success", name, to, uint32(status))
		}
		if e, err := f.Mem.LookupEntry(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte(name), 0); err != nil || string(e.Name) != to {
			t.Errorf("%q is stored as %q, %v; want %q", name, e.Name, err, to)
		}
	}
}

// FuzzNewName: whatever a rename's or a link's target spells, on a tree whose root
// is a directory of the share, the file keeps every one of its names under that
// root: one more after a link, one after a rename, and the one it had where the
// request is refused.
func FuzzNewName(f *testing.F) {
	for _, name := range []string{
		"n", `sub\n`, `\n`, "n::$DATA", ":s", "n:s", "..", `..\n`, `sub\..\..\n`, `sub\.`, "\uf029\uf029\\n", "/n", "../n", "f", "sub", `f\n`, "there", "",
	} {
		units := le(name)
		f.Add(false, uint8(1), units)
		f.Add(true, uint8(0), units)
	}
	errs := errorTable()
	f.Fuzz(func(t *testing.T, link bool, replace uint8, units []byte) {
		if len(units) > 1024 {
			return
		}
		s := memory.NewTB(t) // of this input's own: what one leaves in a store slows the next
		h, ctx := &Handlers{VFS: s}, t.Context()
		call := s.Admin()
		call.Caps, call.Session = vfs.SMBCaps, vfs.SessionRef{ID: 1}
		info := vfs.ClientInfo{Protocol: protocolSMB, Name: []byte("pc"), Recovery: recoverByReconnect}
		var err error
		if call.Client, _, err = s.Connect(ctx, call, info, &vfstest.Callbacks{}); err != nil {
			t.Fatal(err)
		}
		put := func(dir vfs.Handle, name string, kind vfs.CreateKind) vfs.Handle {
			made, err := s.Create(ctx, s.Admin(), dir, []byte(name), vfs.CreateArgs{Kind: kind, Attrs: vfs.Attrs{}.WithMode(0o777)})
			if err != nil {
				t.Fatal(err)
			}
			return made.Handle
		}
		var names func(dir vfs.Handle, of uint64) int
		names = func(dir vfs.Handle, of uint64) (n int) {
			page, err := s.ReadDir(ctx, s.Admin(), dir, 0, 0, vfs.EntryHandle|vfs.EntryFile)
			if err != nil || !page.EOF {
				t.Fatalf("a listing: %v, whole: %t", err, page.EOF)
			}
			for _, e := range page.Entries {
				if e.Number == of {
					n++
				}
				if e.File.IsDir() {
					n += names(e.Handle, of)
				}
			}
			return n
		}
		top := put(s.Store.Root, "top", vfs.CreateDir)
		put(top, "sub", vfs.CreateDir)
		put(top, "there", vfs.CreateRegular)
		file := put(top, "f", vfs.CreateRegular)
		was, err := s.GetAttr(ctx, s.Admin(), file)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Open(ctx, call, vfs.OpenRequest{H: file, Dir: top, Name: []byte("f"), Disposition: vfs.OpenExisting, Access: deleteFile})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := s.Close(ctx, call, res.Ref, vfs.Seqs{}); err != nil {
				t.Fatal(err)
			}
		}()
		state := newChain()
		state.Tree.Root, state.Tree.Names, state.Tree.MaxNameBytes = top, vfs.NamesPOSIX, maxName
		id, err := state.Files.Add(protocol.Open{Tree: onTree, Ref: res.Ref, Access: deleteFile})
		if err != nil {
			t.Fatal(err)
		}
		class, want := uint8(setRename), 1
		if link {
			class, want = setLink, 2
		}
		a := setInfoRequest{InfoType: ofFile, Class: class, Persistent: id.Persistent, Volatile: id.Volatile, Info: le(replace, [15]byte{}, uint32(len(units)), units)}
		if _, err := h.setInfo(ctx, &core.Request{Call: call, Version: 0x0311, State: state}, a); err != nil {
			if status, _, _, _ := errs.Map(err, &core.Op{Code: cmdSetInfo}, 0x0311); status == 0 {
				t.Fatalf("%v is answered success", err)
			}
			want = 1
		}
		now, err := s.GetAttr(ctx, s.Admin(), file)
		if n := names(top, was.Number); err != nil || n != want || int(now.Nlink) != want {
			t.Fatalf("class %d to % x: %d names under the tree's root of the file's %d, %v; want %d", class, units, n, now.Nlink, err, want)
		}
	})
}
