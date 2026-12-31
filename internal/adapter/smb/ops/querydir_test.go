package ops

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"
	"weak"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The values a QUERY_DIRECTORY carries, from MS-SMB2 2.2.33, not from wire.
const (
	cmdQueryDirectory = 0x000E

	restartScans, singleEntry, byIndex, reopen = 0x01, 0x02, 0x04, 0x10

	ofFull, ofNames, ofIDBoth, ofIDExtd = 2, 12, 37, 60 // information classes
)

const (
	statusNoMoreFiles        core.Status = 0x80000006
	statusInvalidInfoClass   core.Status = 0xC0000003
	statusInfoLengthMismatch core.Status = 0xC0000004
	statusNoSuchFile         core.Status = 0xC000000F
)

// shape is where a class puts what it tells of an entry (MS-FSCC 2.4), 0 for
// what it has no field for.
type shape struct{ length, ea, tag, id, name int }

var shapes = map[uint8]shape{
	1:        {length: 60, name: 64},
	ofFull:   {length: 60, ea: 64, name: 68},
	3:        {length: 60, ea: 64, name: 94},
	ofNames:  {length: 8, name: 12},
	ofIDBoth: {length: 60, ea: 64, id: 96, name: 104},
	38:       {length: 60, ea: 64, id: 72, name: 80},
	ofIDExtd: {length: 60, ea: 64, tag: 68, id: 72, name: 88},
}

// search is a QUERY_DIRECTORY as a test sends it.
type search struct {
	class   uint8 // ofNames when 0
	flags   uint8
	room    int // wholeRoom when 0
	pattern string
}

func (q search) of(id wire.FileID) []byte {
	const nameAt = 96
	name, room := le(q.pattern), cmp.Or(q.room, wholeRoom)
	at := nameAt
	if len(name) == 0 {
		at = 0
	}
	const index = uint32(7) // which the server is to ignore
	body := le(uint16(33), cmp.Or(q.class, ofNames), q.flags, index, id.Persistent, id.Volatile, uint16(at), uint16(len(name)), uint32(room), name)
	return charged(command(cmdQueryDirectory, body...), uint64(room))
}

// told is what an entry of a reply tells.
type told struct {
	name    string
	ea, tag uint32
	id      uint64
}

// toldBy is the entries of a reply in class, each but the first at a multiple of
// 8 right after the one before it and nothing after the last.
func toldBy(t *testing.T, class uint8, info []byte) (es []told) {
	t.Helper()
	s := shapes[class]
	for {
		u32 := func(at int) uint32 { return binary.LittleEndian.Uint32(info[at:]) }
		next, end := int(u32(0)), s.name+int(u32(s.length))
		units := make([]uint16, (end-s.name)/2)
		if _, err := binary.Decode(info[s.name:end], binary.LittleEndian, units); err != nil {
			t.Fatal(err)
		}
		e := told{name: string(utf16.Decode(units))}
		if s.ea != 0 {
			e.ea = u32(s.ea)
		}
		if s.tag != 0 {
			e.tag = u32(s.tag)
		}
		if s.id != 0 {
			e.id = binary.LittleEndian.Uint64(info[s.id:])
		}
		es = append(es, e)
		if next == 0 {
			if end != len(info) {
				t.Errorf("the last entry of class %d, %q, ends at %d of %d bytes", class, e.name, end, len(info))
			}
			return es
		}
		if next != (end+7)/8*8 {
			t.Fatalf("the entry of class %d after %q is at %d, want the multiple of 8 at or past %d", class, e.name, next, end)
		}
		info = info[next:]
	}
}

func (s *asked) ReadDir(ctx context.Context, c vfs.Call, dir vfs.Handle, after vfs.Cursor, most int, want vfs.EntryFields) (vfs.Page, error) {
	s.calls = append(s.calls, "ReadDir")
	return s.Service.ReadDir(ctx, c, dir, after, most, want)
}

func (s *asked) LookupEntry(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte, want vfs.EntryFields) (vfs.DirEntry, error) {
	s.calls = append(s.calls, "LookupEntry")
	return s.Service.LookupEntry(ctx, c, dir, name, want)
}

// directory is the directory "d" of a share, open to be listed.
type directory struct {
	*opened
	asked *asked
	dir   vfs.Handle
	id    wire.FileID
}

// newDirectory is a directory that holds a file under each of names.
func newDirectory(t *testing.T, newMem func(*testing.T) *memory.Service, names ...string) *directory {
	t.Helper()
	f := &directory{opened: newOpenedOver(t, 0, newMem)}
	f.asked = &asked{Service: f.calls}
	f.table = Table(&Handlers{VFS: f.asked, Replies: resources.NewWaitBudget("reply", 64<<20)})
	f.dir = f.make(t, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	for _, name := range names {
		f.adds(t, name, vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o777)})
	}
	f.reopens(t)
	return f
}

func (f *directory) adds(t *testing.T, name string, a vfs.CreateArgs) vfs.Handle {
	t.Helper()
	r, err := f.Mem.Create(t.Context(), f.Mem.Admin(), f.dir, []byte(name), a)
	if err != nil {
		t.Fatal(err)
	}
	return r.Handle
}

// reopens has the directory open anew, its listing at the start.
func (f *directory) reopens(t *testing.T) {
	t.Helper()
	f.id = f.open(t, "d", readData|readAttributes, directoryFile)
}

func (f *directory) sets(t *testing.T, h vfs.Handle, a vfs.Attrs) {
	t.Helper()
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: a}); err != nil {
		t.Fatal(err)
	}
}

// sends is what msg is answered, the reply's body whole.
func (f *directory) sends(t *testing.T, msg []byte) (core.Status, []byte) {
	t.Helper()
	f.asked.calls = nil
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: msg, Version: 0x0311, Call: f.call, State: f.state})
	return rep.Status, rep.Msg[wire.HeaderLen:]
}

// asks is the entries q is answered.
func (f *directory) asks(t *testing.T, q search) (core.Status, []told) {
	t.Helper()
	status, body := f.sends(t, q.of(f.id))
	if status != 0 {
		return status, nil
	}
	info := body[min(8, len(body)):]
	if !bytes.Equal(body, infoBody(info)) || len(info) == 0 || len(info) > cmp.Or(q.room, wholeRoom) {
		t.Fatalf("%+v: a reply of %d bytes, its header % x", q, len(body), body[:min(8, len(body))])
	}
	return status, toldBy(t, cmp.Or(q.class, ofNames), info)
}

// lists is every name q and the queries after it are answered, in order.
func (f *directory) lists(t *testing.T, q search) (names []string) {
	t.Helper()
	const most = 20_000 // which no listing here holds
	for len(names) < most {
		status, es := f.asks(t, q)
		if status == statusNoMoreFiles {
			return names
		}
		if status != 0 {
			t.Fatalf("%+v after %d names: status %#x", q, len(names), uint32(status))
		}
		names = append(names, namesOf(es)...)
		q.flags &^= restartScans | reopen
	}
	t.Fatalf("%+v: a listing of over %d names, the last %q", q, most, names[most-1])
	return nil
}

func namesOf(es []told) (names []string) {
	for _, e := range es {
		names = append(names, e.name)
	}
	return names
}

// An entry is neither lost nor answered twice where one reply ends and the next
// begins, and a name SMB cannot show costs the names after it nothing.
func TestAListingAnswersEachEntryOnce(t *testing.T) {
	const files = 2_000
	f := newDirectory(t, memory.New)
	want := []string{".", ".."}
	for i := range files {
		name := fmt.Sprintf("f%05d", i)
		if want = append(want, name); i%50 == 0 {
			f.adds(t, name+"\xff", vfs.CreateArgs{Kind: vfs.CreateRegular})
		}
		f.adds(t, name, vfs.CreateArgs{Kind: vfs.CreateRegular})
	}
	got := f.lists(t, search{class: ofIDBoth, room: 4096})
	if len(got) < 2 || got[0] != "." || got[1] != ".." {
		t.Fatalf("the listing begins %q, want . and ..", got[:min(2, len(got))])
	}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Errorf("the listing holds %d names, want each of the %d once", len(got), len(want))
	}
}

// . and .. are the directory and its parent, at the share's root the root again.
// A caller who may list the directory and not traverse it is not told of its
// parent, and still gets the names.
func TestADirectorysOwnEntries(t *testing.T) {
	f := newDirectory(t, memory.New, "a")
	number := func(h vfs.Handle) uint64 {
		file, err := f.Mem.GetAttr(t.Context(), f.Mem.Admin(), h)
		if err != nil {
			t.Fatal(err)
		}
		return file.Number
	}
	root, dir := number(f.Mem.Store.Root), number(f.dir)
	status, es := f.asks(t, search{class: ofIDBoth})
	if want := []told{{name: ".", id: dir}, {name: "..", id: root}}; status != 0 || len(es) != 3 || !slices.Equal(es[:2], want) {
		t.Fatalf("a subdirectory: status %#x and %+v, want it to begin with %+v", uint32(status), es, want)
	}
	file := es[2].id

	f.id = f.open(t, "", readData|readAttributes, directoryFile)
	status, es = f.asks(t, search{class: ofIDBoth, pattern: "?"})
	if want := []told{{name: ".", id: root}, {name: "..", id: root}, {name: "d", id: dir}}; status != 0 || !slices.Equal(es, want) {
		t.Errorf("the share's root: status %#x and %+v, want %+v", uint32(status), es, want)
	}

	f.reopens(t)
	f.sets(t, f.dir, vfs.Attrs{}.WithMode(0o444))
	status, es = f.asks(t, search{class: ofIDBoth})
	if want := []told{{name: ".", id: dir}, {name: "a", id: file}}; status != 0 || !slices.Equal(es, want) {
		t.Errorf("a caller who may not traverse the directory: status %#x and %+v, want %+v", uint32(status), es, want)
	}
}

// A caller who may list a directory and not traverse it is told each entry's type
// beside its name, and nothing else of the file: no size, no time and no marker.
func TestAnEntryOfAFileNotToldOf(t *testing.T) {
	f := newDirectory(t, memory.New, "f")
	f.adds(t, "s", vfs.CreateArgs{Kind: vfs.CreateDir})
	f.adds(t, "l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("x")})
	f.sets(t, f.dir, vfs.Attrs{}.WithMode(0o444))
	links, times, sizes := make([]byte, 8), make([]byte, 32), make([]byte, 16)
	for name, is := range map[string]struct{ attributes, tag uint32 }{"f": {}, "s": {attributes: 0x10}, "l": {0x400, 0xA000000C}} {
		want := infoBody(le(links, times, sizes, is.attributes, uint32(2), is.tag, name))
		for _, pattern := range []string{name, name + "*"} {
			if status, body := f.sends(t, search{class: ofFull, flags: restartScans, pattern: pattern}.of(f.id)); status != 0 || !bytes.Equal(body, want) {
				t.Errorf("%q: status %#x and\n% x, want\n% x", pattern, uint32(status), body, want)
			}
		}
	}
}

// A pattern with no wildcard asks the service for the one name, as the share
// compares names, and reads no listing. One with a wildcard compares as the
// share does too.
func TestAPatternIsComparedAsTheShareCompares(t *testing.T) {
	for _, share := range []struct {
		name   string
		newMem func(*testing.T) *memory.Service
		folds  bool
	}{{"compares case", memory.New, false}, {"folds case", memory.NewCaseInsensitive, true}} {
		t.Run(share.name, func(t *testing.T) {
			f := newDirectory(t, share.newMem, "README", "a.txt")
			for _, c := range []struct {
				pattern, name string
				same          bool // the pattern spells it with the same case
			}{{"README", "README", true}, {"readme", "README", false}, {"*.txt", "a.txt", true}, {"*.TXT", "a.txt", false}} {
				f.reopens(t)
				status, es := f.asks(t, search{pattern: c.pattern})
				if found := c.same || share.folds; found && (status != 0 || !slices.Equal(namesOf(es), []string{c.name})) || !found && status != statusNoSuchFile {
					t.Errorf("%q: status %#x and %q, want %q found: %t", c.pattern, uint32(status), namesOf(es), c.name, found)
				}
				if c.name == "README" && !slices.Equal(f.asked.calls, []string{"LookupEntry"}) {
					t.Errorf("%q made the calls %q, want one LookupEntry", c.pattern, f.asked.calls)
				}
				if status, _ = f.asks(t, search{pattern: c.pattern}); status != statusNoMoreFiles || len(f.asked.calls) != 0 {
					t.Errorf("a second query for %q: status %#x and the calls %q, want STATUS_NO_MORE_FILES and none", c.pattern, uint32(status), f.asked.calls)
				}
			}
		})
	}
}

// An enumeration keeps the pattern it began with until it is restarted, and a
// restart with no pattern keeps it still. Only an enumeration's first query that
// finds nothing is answered that no file matches.
func TestAnEnumerationsPattern(t *testing.T) {
	f := newDirectory(t, memory.New, "a", "b.txt")
	all := []string{".", "..", "a", "b.txt"}
	for _, open := range [][]struct {
		search
		status core.Status
		names  []string
	}{
		{
			{search{pattern: "*.txt"}, 0, []string{"b.txt"}},
			{search{pattern: "a"}, statusNoMoreFiles, nil},
			{search{flags: restartScans}, 0, []string{"b.txt"}},
			{search{flags: reopen, pattern: "a"}, 0, []string{"a"}},
			{search{flags: restartScans, pattern: "z*"}, statusNoMoreFiles, nil},
			{search{flags: reopen}, statusNoMoreFiles, nil},
			{search{flags: restartScans | reopen, pattern: "*"}, 0, all},
			{search{}, statusNoMoreFiles, nil},
		},
		{
			{search{flags: byIndex}, 0, all},
			{search{flags: byIndex}, statusNoMoreFiles, nil},
		},
		{
			{search{pattern: "z*"}, statusNoSuchFile, nil},
			{search{}, statusNoMoreFiles, nil},
			{search{flags: restartScans, pattern: "z"}, statusNoMoreFiles, nil},
		},
		{
			{search{pattern: "z", flags: restartScans}, statusNoSuchFile, nil},
			{search{pattern: "a"}, statusNoMoreFiles, nil},
		},
		{
			{search{pattern: "."}, 0, []string{"."}},
			{search{flags: restartScans, pattern: ".."}, 0, []string{".."}},
			{search{flags: restartScans, pattern: "a*"}, 0, []string{"a"}},
			{search{flags: restartScans, pattern: "?"}, 0, []string{".", "..", "a"}},
		},
	} {
		f.reopens(t)
		for i, c := range open {
			status, es := f.asks(t, c.search)
			got := namesOf(es)
			if slices.Sort(got); status != c.status || !slices.Equal(got, c.names) {
				t.Errorf("query %d, %+v: status %#x and %q, want %#x and %q", i, c.search, uint32(status), got, uint32(c.status), c.names)
			}
		}
	}
}

// A client that asks for one entry gets one, the next query the next, and none
// reads a page as long as its buffer could take.
func TestAnEntryAtATime(t *testing.T) {
	f := newDirectory(t, memory.New, "abc")
	m := f.meters("")
	for _, want := range []string{".", "..", "abc"} {
		if status, es := f.asks(t, search{flags: singleEntry}); status != 0 || !slices.Equal(namesOf(es), []string{want}) {
			t.Errorf("status %#x and %q, want %q alone", uint32(status), namesOf(es), want)
		}
	}
	if status, _ := f.asks(t, search{flags: singleEntry}); status != statusNoMoreFiles {
		t.Errorf("status %#x past the last entry, want STATUS_NO_MORE_FILES", uint32(status))
	}
	if want := []int64{64 << 10}; !slices.Equal(m.held, want) {
		t.Errorf("the pages read were charged %d bytes, want %d", m.held, want)
	}
}

// A client that asks for one entry gets all that share its cursor, since the
// listing goes on after a cursor and would skip the rest of them.
func TestEntriesUnderOneCursorComeTogether(t *testing.T) {
	f := newDirectory(t, memory.Colliding, memory.CollideA, memory.CollideB)
	got, want := f.lists(t, search{flags: singleEntry}), []string{".", "..", memory.CollideA, memory.CollideB}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Errorf("asked for one entry at a time, the listing holds %q, want %q", got, want)
	}
}

// A reply holds what its buffer takes to the byte, and never part of an entry. A
// buffer the first entry does not fit is refused, and that entry is not lost.
func TestAReplyFillsItsBuffer(t *testing.T) {
	const name, units = "é\U0001F600b", 4
	f := newDirectory(t, memory.New, name)
	for class, s := range shapes {
		entry := func(units int) int { return s.name + 2*units }
		padded := func(n int) int { return (n + 7) / 8 * 8 }
		whole := padded(entry(1)) + padded(entry(2)) + entry(units)
		for room, want := range map[int][]string{
			entry(1) - 1: nil,
			entry(1):     {"."},
			whole - 1:    {".", ".."},
			whole:        {".", "..", name},
		} {
			f.reopens(t)
			status, es := f.asks(t, search{class: class, room: room})
			if want == nil && status != statusInfoLengthMismatch || want != nil && (status != 0 || !slices.Equal(namesOf(es), want)) {
				t.Errorf("class %d in %d bytes: status %#x and %q, want %q", class, room, uint32(status), namesOf(es), want)
			}
			got := append(namesOf(es), f.lists(t, search{class: class})...)
			if !slices.Equal(got, []string{".", "..", name}) {
				t.Errorf("class %d in %d bytes and then more: %q, want each entry once", class, room, got)
			}
		}
	}
}

// Each class tells of a file what GetAttr answers, at MS-FSCC 2.4's places.
func TestWhatAnEntryTells(t *testing.T) {
	f := newDirectory(t, memory.New)
	f.state.Tree.FileIDHigh = 0x0807060504030201
	h := f.adds(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	if _, err := f.Mem.Write(t.Context(), f.Mem.Admin(), vfs.Anonymous(h), 0, pattern(5000), vfs.FileSync); err != nil {
		t.Fatal(err)
	}
	at := func(sec int64) time.Time { return time.Unix(sec, 0) }
	f.sets(t, h, vfs.Attrs{}.WithBirth(at(1)).WithAccess(at(2)).WithModify(at(3)).WithFlags(vfs.FlagHidden|vfs.FlagArchive))
	file, err := f.Mem.GetAttr(t.Context(), f.Mem.Admin(), h)
	if err != nil {
		t.Fatal(err)
	}
	const epoch, second = 116_444_736_000_000_000, 10_000_000 // 1970 and a second, as FILETIMEs
	links := le(uint32(0), uint32(0))
	all := le(links, uint64(epoch+second), uint64(epoch+2*second), uint64(epoch+3*second), uint64(epoch+file.Change.UnixNano()/100),
		uint64(5000), uint64(8192), uint32(0x22), uint32(2))
	short := make([]byte, 26) // no 8.3 name
	for class, want := range map[uint8][]byte{
		1:        le(all, "f"),
		ofFull:   le(all, uint32(0), "f"),
		3:        le(all, uint32(0), short, "f"),
		ofNames:  le(links, uint32(2), "f"),
		ofIDBoth: le(all, uint32(0), short, uint16(0), file.Number, "f"),
		38:       le(all, uint32(0), uint32(0), file.Number, "f"),
		ofIDExtd: le(all, uint32(0), uint32(0), file.Number, uint64(0x0807060504030201), "f"),
	} {
		f.reopens(t)
		if status, body := f.sends(t, search{class: class, pattern: "f"}.of(f.id)); status != 0 || !bytes.Equal(body, infoBody(want)) {
			t.Errorf("class %d: status %#x and\n% x, want\n% x", class, uint32(status), body, infoBody(want))
		}
	}
}

// A symlink's tag is in the tag field of the class that has one, and in the
// extended attributes' size of the others, which a client reads there.
func TestASymlinksEntryHasItsTag(t *testing.T) {
	const symlink = 0xA000000C
	f := newDirectory(t, memory.New)
	f.adds(t, "l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("x")})
	for class, s := range shapes {
		want := told{name: "l"}
		switch {
		case s.tag != 0:
			want.tag = symlink
		case s.ea != 0:
			want.ea = symlink
		}
		for _, pattern := range []string{"l", "l*"} {
			f.reopens(t)
			status, es := f.asks(t, search{class: class, pattern: pattern})
			if status != 0 || len(es) != 1 {
				t.Fatalf("class %d, %q: status %#x and %+v, want the symlink", class, pattern, uint32(status), es)
			}
			if es[0].id = 0; es[0] != want {
				t.Errorf("class %d, %q: %+v, want %+v", class, pattern, es[0], want)
			}
		}
	}
}

// A name SMB cannot carry is listed in its private-use spelling, and found by
// it, after a restart too, whether the share stores the name as NFS gave it or in
// that spelling. One it cannot show is not listed. Catches a windows share's
// names spelled as a posix share's, which hides them.
func TestAListingSpellsNamesAsSMBDoes(t *testing.T) {
	const shown = "a\uf022b"
	for _, share := range []struct {
		name   string
		newMem func(*testing.T) *memory.Service
		names  []string
	}{{"posix", memory.New, []string{"a:b", "c\xff"}}, {"windows", memory.NewCaseInsensitive, []string{"a:b"}}} {
		t.Run(share.name, func(t *testing.T) {
			f := newDirectory(t, share.newMem, share.names...)
			if got, want := f.lists(t, search{}), []string{".", "..", shown}; !slices.Equal(got, want) {
				t.Errorf("the listing holds %q, want %q", got, want)
			}
			for _, flags := range []uint8{restartScans, reopen} {
				if status, es := f.asks(t, search{flags: flags, pattern: shown}); status != 0 || !slices.Equal(namesOf(es), []string{shown}) {
					t.Errorf("a restarted query for %q: status %#x and %q, want it found", shown, uint32(status), namesOf(es))
				}
			}
		})
	}
}

// A directory that holds only names SMB cannot show is an empty one, to a listing
// and to a pattern such a name begins like.
func TestADirectoryOfHiddenNamesIsEmpty(t *testing.T) {
	f := newDirectory(t, memory.New, "c\xff")
	if got, want := f.lists(t, search{}), []string{".", ".."}; !slices.Equal(got, want) {
		t.Errorf("a directory of names that cannot be shown lists %q, want %q", got, want)
	}
	f.reopens(t)
	if status, _ := f.asks(t, search{pattern: "c*"}); status != statusNoSuchFile {
		t.Errorf("a pattern that only a name that cannot be shown begins like: status %#x, want STATUS_NO_SUCH_FILE", uint32(status))
	}
}

// On a share that hides what a caller cannot read, asking for the name tells no
// more than listing the directory does.
func TestAnUnreadableNameIsNotTold(t *testing.T) {
	f := newDirectory(t, memory.New, "mine", "secret")
	f.Mem.SMBFlags(t, f.Mem.Store.Share.ID, vfs.SMBAccessBasedEnumeration)
	h, _, err := f.Mem.Lookup(t.Context(), f.Mem.Admin(), f.dir, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	other := adaptertest.OtherUser(t, f.Mem).Identity.Evidence.Principal
	f.sets(t, h, vfs.Attrs{}.WithOwner(other).WithMode(0o700))
	if status, _ := f.asks(t, search{pattern: "secret"}); status != statusNoSuchFile {
		t.Errorf("a query for a name the caller cannot read: status %#x, want STATUS_NO_SUCH_FILE", uint32(status))
	}
	if got, want := f.lists(t, search{flags: restartScans, pattern: "*"}), []string{".", "..", "mine"}; !slices.Equal(got, want) {
		t.Errorf("the listing holds %q, want %q", got, want)
	}
}

// What a QUERY_DIRECTORY is refused, in MS-SMB2 3.3.5.18's order: each request
// with two faults is answered the first. None moves the enumeration on.
func TestARefusedQueryOfADirectory(t *testing.T) {
	f := newDirectory(t, memory.New, "a")
	f.adds(t, "file", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o777)})
	dir := f.id
	unlistable := f.open(t, "d", readAttributes, directoryFile)
	file := f.open(t, `d\file`, readData, 0)
	const tooMuch, notServed, unknown, bad = 8<<20 + 1, 80, 4, "a/b"
	unpaid := charged(search{class: unknown, room: 64<<10 + 1}.of(dir), 1)
	for _, c := range []struct {
		name string
		msg  []byte
		want core.Status
	}{
		{"of no open", search{class: unknown}.of(wire.FileID{Persistent: dir.Persistent, Volatile: 99}), statusFileClosed},
		{"of a file", search{class: unknown}.of(file), statusInvalidParameter},
		{"past MaxTransactSize", search{class: unknown, room: tooMuch}.of(dir), statusInvalidParameter},
		{"past its CreditCharge", unpaid, statusInvalidParameter},
		{"a scan with no right to list", search{class: unknown}.of(unlistable), statusAccessDenied},
		{"a name with no right to list", search{pattern: "a"}.of(unlistable), statusAccessDenied},
		{"of a class not served", search{class: notServed, room: 1}.of(dir), statusNotSupported},
		{"of the first class not served", search{class: 78}.of(dir), statusNotSupported},
		{"of the last class not served", search{class: 81}.of(dir), statusNotSupported},
		{"of a file's class", search{class: unknown, room: 1}.of(dir), statusInvalidInfoClass},
		{"of a class past the last", search{class: 82}.of(dir), statusInvalidInfoClass},
		{"with no room for an entry's fixed part", search{class: ofIDExtd, room: 87, pattern: bad}.of(dir), statusInfoLengthMismatch},
		{"with a pattern no name could match", search{pattern: bad}.of(dir), statusObjectNameInvalid},
	} {
		if status, _ := f.sends(t, c.msg); status != c.want {
			t.Errorf("a query %s: status %#x, want %#x", c.name, uint32(status), uint32(c.want))
		}
	}
	f.id = dir
	if got := f.lists(t, search{}); len(got) != 4 {
		t.Errorf("the refused queries leave %q to list, want all four entries", got)
	}
}

// A query that fails has told its client nothing, so the next one answers the
// same entries, and by the pattern the enumeration had.
func TestAFailedQueryMovesNothingOn(t *testing.T) {
	f := newDirectory(t, memory.New, "a")
	all := []string{".", "..", "a"}
	fails := func(q search) {
		t.Helper()
		f.Faults.Fail(vfs.OpReadDir, vfs.ErrUnavailable)
		if status, _ := f.asks(t, q); status == 0 || status == statusNoSuchFile || status == statusNoMoreFiles {
			t.Fatalf("%+v of a listing that failed: status %#x, want the failure's", q, uint32(status))
		}
	}
	fails(search{pattern: "z*"})
	if got := f.lists(t, search{pattern: "*"}); !slices.Equal(got, all) {
		t.Errorf("after a first query that failed: %q, want %q", got, all)
	}
	fails(search{flags: restartScans, pattern: "z*"})
	if status, _ := f.asks(t, search{}); status != statusNoMoreFiles {
		t.Errorf("after a restart that failed: status %#x, want STATUS_NO_MORE_FILES", uint32(status))
	}
	if got := f.lists(t, search{flags: restartScans}); !slices.Equal(got, all) {
		t.Errorf("a restart after one that failed: %q, want %q", got, all)
	}
}

// A query whose request is cancelled as it reads has its reply dropped, so the next
// one answers the same entries, whether the page it was at failed or was read. One
// out of time is sent what it had read, and the next goes on after it.
func TestAQueryThatEndsAsItReads(t *testing.T) {
	all := []string{".", "..", "a", "b"}
	for name, c := range map[string]struct {
		cancelled, fails bool
		want             error
		next             []string
	}{
		"cancelled at a page that fails":   {true, true, context.Canceled, all},
		"cancelled at a page that is read": {true, false, context.Canceled, all},
		"out of time":                      {false, true, nil, all[2:]},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newDirectory(t, memory.New, "a", "b")
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				e := &ending{Service: f.Mem, fails: c.fails, end: func() { <-ctx.Done() }}
				if c.cancelled {
					e.end = cancel
				}
				h := &Handlers{VFS: e, Replies: resources.NewWaitBudget("reply", 1<<20)}
				_, err := h.queryDirectory(ctx, &core.Request{Call: f.call, State: f.state, Version: 0x0311},
					queryDirectoryRequest{Class: ofNames, Persistent: f.id.Persistent, Volatile: f.id.Volatile, OutputBufferLength: 4096})
				if !errors.Is(err, c.want) {
					t.Errorf("the query answers %v, want %v", err, c.want)
				}
				got := f.lists(t, search{})
				if slices.Sort(got); !slices.Equal(got, c.next) { // a directory lists its names in no order
					t.Errorf("the queries after it list %q, want %q", got, c.next)
				}
			})
		})
	}
}

// A query whose pattern matches nothing reads no page once its time is out,
// however many its directory has left: it ends by its call's deadline (RFC 24 §2.6),
// with the answer of one that found no room.
func TestAQueryOutOfTimeReadsNoMore(t *testing.T) {
	var names []string
	for i := range leastPage + 1 {
		names = append(names, fmt.Sprintf("a%03d", i))
	}
	synctest.Test(t, func(t *testing.T) {
		f := newDirectory(t, memory.New, names...)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		e := &ending{Service: f.Mem, end: func() { <-ctx.Done() }}
		h := &Handlers{VFS: e, Replies: resources.NewWaitBudget("reply", 1<<20)}
		_, err := h.queryDirectory(ctx, &core.Request{Call: f.call, State: f.state, Version: 0x0311},
			queryDirectoryRequest{Class: ofNames, Flags: singleEntry, Persistent: f.id.Persistent, Volatile: f.id.Volatile, OutputBufferLength: 4096, Pattern: "z*"})
		status, _, _, _ := errorTable().Map(err, &core.Op{Code: wire.CommandQueryDirectory}, 0x0311)
		if status != 0xC000009A || e.reads != 1 {
			t.Errorf("the query is answered %#x (%v) after %d pages, want STATUS_INSUFFICIENT_RESOURCES after the page it was at", uint32(status), err, e.reads)
		}
	})
}

// ending ends the request as its directory is read, with the page or with none.
type ending struct {
	vfs.Service
	end   func()
	fails bool
	reads int
}

func (e *ending) ReadDir(ctx context.Context, c vfs.Call, dir vfs.Handle, after vfs.Cursor, most int, want vfs.EntryFields) (vfs.Page, error) {
	p, err := e.Service.ReadDir(ctx, c, dir, after, most, want)
	e.reads++
	e.end()
	if e.fails {
		return vfs.Page{}, ctx.Err()
	}
	return p, err
}

// A page that fails once others were read ends the answer with what they held. The
// next query starts at it, so the listing goes on as far as it can be read.
func TestALaterPageThatFailsEndsTheAnswer(t *testing.T) {
	const page = 64 // the entries of the smallest page, each charged a KiB
	var names []string
	for i := range 100 {
		names = append(names, fmt.Sprintf("a%03d", i))
	}
	f := newDirectory(t, memory.New, names...)
	budget := resources.NewWaitBudget("reply", page<<10) // for a page, and nothing kept beside it
	f.table = Table(&Handlers{VFS: f.asked, Replies: budget})
	q := search{class: ofIDBoth, room: 6000}
	if status, es := f.asks(t, q); status != 0 || !slices.Equal(namesOf(es), []string{".", ".."}) {
		t.Fatalf("a listing whose first page is refused: status %#x and %q, want . and ..", uint32(status), namesOf(es))
	}
	if got := f.lists(t, q); len(got) == 0 || !slices.Equal(slices.Sorted(slices.Values(got)), names) {
		t.Errorf("the queries after it list %q, want each of the %d files once", got, len(names))
	}
	if n := budget.Reserved(); n != 0 {
		t.Errorf("%d bytes are still charged", n)
	}
}

// A query whose request ends while another has the listing is one to send again.
func TestAQueryThatGetsNoTurnIsDelayed(t *testing.T) {
	f := newDirectory(t, memory.New)
	o, _ := f.state.Files.Get(f.state.Tree.ID, f.id)
	scan, err := o.Listing.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer o.Listing.End(scan)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h := &Handlers{VFS: f.Mem}
	_, err = h.queryDirectory(ctx, &core.Request{Call: f.call, State: f.state, Version: 0x0311},
		queryDirectoryRequest{Class: ofNames, Persistent: f.id.Persistent, Volatile: f.id.Volatile, OutputBufferLength: 4096})
	if !errors.Is(err, &vfs.Delay{Cause: vfs.DelayResources}) {
		t.Errorf("the handler answers %v, want a delay for want of resources", err)
	}
}

// metered passes a listing's pages through, keeping what the budget had
// charged as each was read and how many entries that begin with begins the pages
// before it had.
type metered struct {
	vfs.Service
	begins string
	budget *resources.WaitBudget
	held   []int64
	kept   []int
	found  int
}

// meters has the directory's queries answered from a metered service.
func (f *directory) meters(begins string) *metered {
	m := &metered{Service: f.calls, begins: begins, budget: resources.NewWaitBudget("reply", 1<<20)}
	f.table = Table(&Handlers{VFS: m, Replies: m.budget})
	return m
}

func (m *metered) ReadDir(ctx context.Context, c vfs.Call, dir vfs.Handle, after vfs.Cursor, most int, want vfs.EntryFields) (vfs.Page, error) {
	m.held, m.kept = append(m.held, m.budget.Reserved()), append(m.kept, m.found)
	p, err := m.Service.ReadDir(ctx, c, dir, after, most, want)
	for _, e := range p.Entries {
		if strings.HasPrefix(string(e.Name), m.begins) {
			m.found++
		}
	}
	return p, err
}

// letsGo passes a listing's pages through, counting those the answer still holds
// as the next one is read.
type letsGo struct {
	vfs.Service
	last       weak.Pointer[vfs.File] // of the page read last
	read, held int
}

func (l *letsGo) ReadDir(ctx context.Context, c vfs.Call, dir vfs.Handle, after vfs.Cursor, most int, want vfs.EntryFields) (vfs.Page, error) {
	if runtime.GC(); l.last.Value() != nil {
		l.held++
	}
	p, err := l.Service.ReadDir(ctx, c, dir, after, most, want)
	if l.read++; len(p.Entries) > 0 {
		l.last = weak.Make(p.Entries[len(p.Entries)-1].File)
	}
	return p, err
}

// An answer holds the entries it keeps, which it is charged for, and nothing of
// the pages they were read in.
func TestAnAnswerHoldsNoPage(t *testing.T) {
	names := make([]string, 0, 200)
	for i := range cap(names) / 2 {
		names = append(names, fmt.Sprintf("a%03d", i), fmt.Sprintf("b%03d", i))
	}
	f := newDirectory(t, memory.New, names...)
	pages := &letsGo{Service: f.calls}
	f.table = Table(&Handlers{VFS: pages, Replies: resources.NewWaitBudget("reply", 1<<20)})
	status, es := f.asks(t, search{class: ofIDBoth, room: 6000, pattern: "a*"})
	if status != 0 || len(es) == 0 || pages.read < 2 {
		t.Fatalf("status %#x and %d entries of %d pages, want an answer of two pages at least", uint32(status), len(es), pages.read)
	}
	if pages.held != 0 {
		t.Errorf("%d of %d pages were still held as the next was read, want none", pages.held, pages.read-1)
	}
}

// An answer ends once its entries are charged 8 MiB, though its buffer takes more,
// and the query after it goes on from there.
func TestAnAnswerKeepsSoMuchAtMost(t *testing.T) {
	if testing.Short() {
		t.Skip("a listing of 6,300 files, minutes under the race detector")
	}
	const most, page = 8 << 20, 1 << 20 // what it keeps, and what the largest page is charged as it is read
	names := make([]string, 6_300)      // of the longest name, a page more than an answer keeps
	for i := range names {
		names[i] = fmt.Sprintf("%0255d", i)
	}
	f := newDirectory(t, memory.New, names...)
	m := &metered{Service: f.calls, begins: "0", budget: resources.NewWaitBudget("reply", 64<<20)}
	f.table = Table(&Handlers{VFS: m, Replies: m.budget})
	q := search{class: ofIDBoth, room: most}
	status, es := f.asks(t, q)
	if status != 0 || len(es) >= len(names) {
		t.Fatalf("status %#x and %d entries of %d, want an answer that ends before the listing does", uint32(status), len(es), len(names))
	}
	if held := slices.Max(m.held); held <= most-page || held > most+page {
		t.Errorf("the answer was charged %d bytes as it read, want it to go on to %d and no further", held, most)
	}
	got := append(namesOf(es), f.lists(t, q)...)
	if slices.Sort(got); !slices.Equal(got, append([]string{".", ".."}, names...)) {
		t.Errorf("the answers hold %d names, want each of the %d once", len(got), len(names)+2)
	}
}

// Each page of a listing is charged to the reply budget before it is read, at a
// KiB an entry with what the entries the answer keeps already hold, and all of it
// is given back once the query is answered. A budget with no room refuses the
// query, which then reads nothing and moves nothing on. A probe for one name is
// not charged. RFC 24 §3.3.
func TestAPageIsChargedBeforeItIsRead(t *testing.T) {
	const page, each = 64, 1 << 10 // the entries of the smallest page, and what one is charged
	names := make([]string, 0, 200)
	for i := range cap(names) / 2 {
		names = append(names, fmt.Sprintf("a%03d", i), fmt.Sprintf("b%03d", i))
	}
	f := newDirectory(t, memory.New, names...)
	refusing := resources.NewWaitBudget("reply", page*each-1)
	f.table = Table(&Handlers{VFS: f.asked, Replies: refusing})
	if status, _ := f.asks(t, search{class: ofIDBoth, room: 4096, pattern: "a*"}); status != 0xC000009A || slices.Contains(f.asked.calls, "ReadDir") {
		t.Errorf("a page over the budget: status %#x after %q, want STATUS_INSUFFICIENT_RESOURCES and no page read", uint32(status), f.asked.calls)
	}
	if status, _ := f.asks(t, search{class: ofIDBoth, room: 4096, flags: restartScans, pattern: "a000"}); status != 0 || refusing.Reserved() != 0 {
		t.Errorf("a probe for one name: status %#x with %d bytes charged, want the entry and none", uint32(status), refusing.Reserved())
	}

	const place, file, name = 256, 512, 3 * len("a000") // what an entry kept is charged
	for _, c := range []struct {
		class  uint8
		room   int // for a page of 64 entries, and more than one page
		begins string
		kept   int
	}{{ofIDBoth, 6000, "a", place + file + name}, {ofNames, 64 * 12, "a00", place + name}} {
		m := f.meters(c.begins)
		f.reopens(t)
		status, es := f.asks(t, search{class: c.class, room: c.room, pattern: c.begins + "*"})
		if status != 0 || len(es) == 0 || len(m.held) < 2 || m.budget.Reserved() != 0 {
			t.Fatalf("class %d: status %#x and %d entries after %d pages, %d bytes still charged; want an answer of two pages at least and none",
				c.class, uint32(status), len(es), len(m.held), m.budget.Reserved())
		}
		for i, held := range m.held {
			if want := int64(page*each + m.kept[i]*c.kept); held != want {
				t.Errorf("class %d: page %d was read with %d bytes charged, want %d for it and the %d entries kept", c.class, i, held, want, m.kept[i])
			}
		}
	}

	size := func(of ...reflect.Type) (n int) {
		for _, x := range of {
			n += int(x.Size())
		}
		return n
	}
	entry, held, least, most := reflect.TypeFor[vfs.DirEntry](), reflect.TypeFor[listed](), reflect.TypeFor[wire.NamesEntry](), reflect.TypeFor[wire.IDExtdDirectoryEntry]()
	for what, n := range map[string][2]int{
		"an entry about to be read, of a name of 64 letters": {size(entry, reflect.TypeFor[vfs.File](), held) + 3*64, each},
		"the places of an entry kept":                        {size(entry, held, least), place},
		"the file of an entry kept":                          {size(reflect.TypeFor[vfs.File](), most) - size(least), file},
	} {
		if n[0] > n[1] {
			t.Errorf("%s: %d bytes, over the %d charged", what, n[0], n[1])
		}
	}
}

// A directory another client removed holds no file, and its open and its tree are
// still there. A share that was removed has neither.
func TestAListingOfWhatWasRemoved(t *testing.T) {
	f := newDirectory(t, memory.New)
	started := f.id
	if status, _ := f.asks(t, search{flags: singleEntry}); status != 0 {
		t.Fatalf("status %#x, want the first entry", uint32(status))
	}
	f.reopens(t)
	if _, err := f.Mem.Rmdir(t.Context(), f.Mem.Admin(), vfs.Target{H: f.Mem.Store.Root}, []byte("d")); err != nil {
		t.Fatal(err)
	}
	if status, _ := f.asks(t, search{pattern: "a"}); status != statusNoSuchFile {
		t.Errorf("a name in a removed directory: status %#x, want STATUS_NO_SUCH_FILE", uint32(status))
	}
	if got, want := f.lists(t, search{flags: restartScans, pattern: "*"}), []string{".", ".."}; !slices.Equal(got, want) {
		t.Errorf("a removed directory lists %q, want %q", got, want)
	}
	f.id = started
	if got, want := f.lists(t, search{}), []string{".."}; !slices.Equal(got, want) {
		t.Errorf("a listing under way when its directory was removed goes on with %q, want %q", got, want)
	}

	f.id = f.open(t, "", readData, directoryFile)
	f.Mem.RemoveShare(t, f.Mem.Store.Share.ID)
	if status, _ := f.asks(t, search{}); status != statusNetworkNameDeleted {
		t.Errorf("a listing of a removed share: status %#x, want STATUS_NETWORK_NAME_DELETED", uint32(status))
	}
}
