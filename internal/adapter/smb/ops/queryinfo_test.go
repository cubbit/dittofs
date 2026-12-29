package ops

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	cmdQueryInfo = 0x0010

	allAccess  = vfs.Access(0x001F01FF) // FILE_ALL_ACCESS
	mayDelete  = vfs.Access(0x00010000)
	mayReadEAs = vfs.Access(0x00000008)
	mayReadAll = vfs.Access(0x00000080) // FILE_READ_ATTRIBUTES

	ofFile     = 1 // InfoType
	ofVolume   = 2
	ofSecurity = 3

	wholeRoom = 65536 // a buffer no answer here fills
)

// ask is a QUERY_INFO of class of InfoType kind, into a buffer of room bytes.
type ask struct {
	kind, class  uint8
	room         uint32
	index, flags uint32
	input        []byte
}

// of is the message that asks a of id, paid for.
func (a ask) of(id wire.FileID) []byte {
	at, input := uint16(0x68), a.input
	if len(input) == 0 {
		at, input = 0, []byte{0}
	}
	return charged(command(cmdQueryInfo, le(
		uint16(41), a.kind, a.class, a.room, at, uint16(0), uint32(len(a.input)), a.index, a.flags, id.Persistent, id.Volatile, input,
	)...), uint64(max(int(a.room), len(a.input))))
}

// le is vs one after another: a number little-endian, a string in UTF-16 and
// bytes as they are.
func le(vs ...any) []byte {
	var b []byte
	for _, v := range vs {
		if s, ok := v.(string); ok {
			v = utf16.Encode([]rune(s))
		}
		var err error
		if b, err = binary.Append(b, binary.LittleEndian, v); err != nil {
			panic(err)
		}
	}
	return b
}

// infoBody is the body of a QUERY_INFO's reply of info (MS-SMB2 2.2.38), which
// goes out without the byte its StructureSize counts where there is none.
func infoBody(info []byte) []byte {
	if len(info) == 0 {
		return []byte{9, 0, 0, 0, 0, 0, 0, 0}
	}
	return le(uint16(9), uint16(0x48), uint32(len(info)), info)
}

// asked passes each call through to the service, keeping the names of those a
// QUERY_INFO makes, and how much it is answered of the extended attributes.
type asked struct {
	vfs.Service
	calls         []string
	listed, value int    // the attributes listed, and the bytes of the values read
	before        func() // runs before values or an access list are read; nil for nothing
}

func (s *asked) GetAttr(ctx context.Context, c vfs.Call, h vfs.Handle) (vfs.File, error) {
	s.calls = append(s.calls, "GetAttr")
	return s.Service.GetAttr(ctx, c, h)
}

func (s *asked) DeletePending(ctx context.Context, c vfs.Call, h vfs.Handle) (bool, error) {
	s.calls = append(s.calls, "DeletePending")
	return s.Service.DeletePending(ctx, c, h)
}

func (s *asked) XattrSizes(ctx context.Context, c vfs.Call, h vfs.Handle, after []byte, room int) ([]vfs.XattrSize, bool, error) {
	s.calls = append(s.calls, "XattrSizes")
	xs, more, err := s.Service.XattrSizes(ctx, c, h, after, room)
	s.listed += len(xs)
	return xs, more, err
}

func (s *asked) XattrValues(ctx context.Context, c vfs.Call, h vfs.Handle, want []vfs.XattrSize) ([]vfs.Xattr, error) {
	s.calls = append(s.calls, "XattrValues")
	if s.before != nil {
		s.before()
	}
	xs, err := s.Service.XattrValues(ctx, c, h, want)
	for _, x := range xs {
		s.value += len(x.Value)
	}
	return xs, err
}

func (s *asked) GetACL(ctx context.Context, c vfs.Call, t vfs.Target, parts vfs.ACLParts) (vfs.ACLView, error) {
	s.calls = append(s.calls, "GetACL")
	if s.before != nil {
		s.before()
	}
	return s.Service.GetACL(ctx, c, t, parts)
}

func (s *asked) StatFS(ctx context.Context, c vfs.Call, h vfs.Handle) (vfs.FilesystemInfo, error) {
	s.calls = append(s.calls, "StatFS")
	return s.Service.StatFS(ctx, c, h)
}

func (s *asked) Quota(ctx context.Context, c vfs.Call, h vfs.Handle, p vfs.Principal) (vfs.Usage, vfs.Quota, error) {
	s.calls = append(s.calls, "Quota")
	return s.Service.Quota(ctx, c, h, p)
}

// described is an open file of 5000 bytes, hidden and marked archive, whose
// times each differ, on a tree whose every field does.
type described struct {
	*openFile
	asked *asked
	now   vfs.File
}

func newDescribed(t *testing.T) *described {
	t.Helper()
	f := &described{openFile: newOpenFile(t, pattern(5000))}
	f.asked = &asked{Service: f.Rec}
	f.table = Table(&Handlers{VFS: f.asked, Replies: resources.NewWaitBudget("reply", 1<<20)})
	at := func(sec int64) time.Time { return time.Unix(sec, 0) }
	attrs := vfs.Attrs{}.WithBirth(at(1)).WithAccess(at(2)).WithModify(at(3)).WithFlags(vfs.FlagHidden | vfs.FlagArchive)
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: f.file}, vfs.AttrChange{Attrs: attrs}); err != nil {
		t.Fatal(err)
	}
	f.s.Tree.Name, f.s.Tree.FileIDHigh = "data", 0x0807060504030201
	f.granted(allAccess)
	f.look(t)
	return f
}

// look reads the file as it is now.
func (f *described) look(t *testing.T) {
	t.Helper()
	var err error
	if f.now, err = f.Mem.GetAttr(t.Context(), f.Mem.Admin(), f.file); err != nil {
		t.Fatal(err)
	}
}

// granted makes the open one that was granted access, on the path a\f.
func (f *described) granted(access vfs.Access) {
	f.s.Files.Change(f.s.Tree.ID, f.id, func(o *protocol.Open) { o.Access, o.Path = access, `a\f` })
}

// carries sets an extended attribute of the file.
func (f *described) carries(t *testing.T, name, value string) {
	t.Helper()
	x := vfs.Xattr{Name: []byte(name), Value: []byte(value)}
	if _, err := f.Mem.SetXattr(t.Context(), f.Mem.Admin(), vfs.Target{H: f.file}, x, vfs.XattrEither); err != nil {
		t.Fatal(err)
	}
	f.look(t)
}

// asks sends a at dialect v and answers its status and what its reply holds.
func (f *described) asks(t *testing.T, v core.Version, a ask) (core.Status, []byte) {
	t.Helper()
	f.asked.calls, f.asked.listed, f.asked.value = nil, 0, 0
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: a.of(f.id), Version: v, Call: f.call, State: f.s, Expect: adaptertest.Expect{}})
	return rep.Status, rep.Msg[wire.HeaderLen:]
}

// answer is what QUERY_INFO answers of one class.
type answer struct {
	name        string
	kind, class uint8
	least       int        // the shortest buffer it takes
	right       vfs.Access // what the open must be granted
	calls       string
	want        []byte
}

// answers is what each class answers of the file, written out from MS-FSCC 2.4
// and 2.5, with the extended attributes EAONE and SECONDEA the reference server
// was asked for and a share limited to 1 MiB.
func (f *described) answers() []answer {
	const epoch = 116_444_736_000_000_000 // 1970 as a FILETIME
	second := func(n uint64) uint64 { return epoch + n*10_000_000 }
	times := le(second(1), second(2), second(3), uint64(epoch+f.now.Change.UnixNano()/100))
	basic := le(times, uint32(0x22), uint32(0))
	standard := le(uint64(8192), uint64(5000), uint32(1), uint8(0), uint8(0), uint16(0))
	eas := le(uint32(20), uint8(0), uint8(5), uint16(6), []byte("EAONE\x00VALUE1"),
		uint32(0), uint8(0), uint8(8), uint16(8), []byte("SECONDEA\x00ValueTwo"))
	id := f.s.Tree.Share
	serial := uint64(binary.LittleEndian.Uint32(id[:]))
	return []answer{
		{"Basic", ofFile, 4, 40, mayReadAll, "GetAttr", basic},
		{"Standard", ofFile, 5, 24, 0, "GetAttr DeletePending", standard},
		{"Internal", ofFile, 6, 8, 0, "GetAttr", le(f.now.Number)},
		{"Ea", ofFile, 7, 4, 0, "XattrSizes", le(uint32(45))},
		{"Access", ofFile, 8, 4, 0, "", le(uint32(allAccess))},
		{"Position", ofFile, 14, 8, 0, "", le(uint64(0))},
		{"FullEa", ofFile, 15, 0, mayReadEAs, "XattrSizes XattrValues", eas},
		{"Mode", ofFile, 16, 4, 0, "", le(uint32(0))},
		{"Alignment", ofFile, 17, 4, 0, "", le(uint32(0))},
		{"All", ofFile, 18, 104, mayReadAll, "GetAttr DeletePending XattrSizes", le(
			basic, standard, f.now.Number, uint32(45), uint32(allAccess), uint64(0), uint32(0), uint32(0), uint32(8), `\a\f`)},
		{"Stream", ofFile, 22, 32, 0, "GetAttr", le(uint32(0), uint32(14), uint64(5000), uint64(8192), "::$DATA")},
		{"Compression", ofFile, 28, 16, 0, "GetAttr", le(uint64(8192), uint64(0))},
		{"NetworkOpen", ofFile, 34, 56, mayReadAll, "GetAttr", le(times, uint64(8192), uint64(5000), uint32(0x22), uint32(0))},
		{"AttributeTag", ofFile, 35, 8, mayReadAll, "GetAttr", le(uint32(0x22), uint32(0))},
		{"NormalizedName", ofFile, 48, 8, 0, "", le(uint32(6), `a\f`)},
		{"Id", ofFile, 59, 24, 0, "GetAttr", le(serial, f.now.Number, uint64(0x0807060504030201))},
		{"FsVolume", ofVolume, 1, 24, 0, "", le(uint64(0), uint32(serial), uint32(8), uint8(1), uint8(0), "data")},
		{"FsSize", ofVolume, 3, 24, 0, "StatFS Quota", le(uint64(256), uint64(254), uint32(8), uint32(512))},
		{"FsDevice", ofVolume, 4, 8, 0, "", le(uint32(7), uint32(0x20))},
		{"FsAttribute", ofVolume, 5, 16, 0, "", le(uint32(0x08C500CF), uint32(255), uint32(8), "NTFS")},
		{"FsFullSize", ofVolume, 7, 32, 0, "StatFS Quota", le(uint64(256), uint64(254), uint64(254), uint32(8), uint32(512))},
		{"FsObjectId", ofVolume, 8, 64, 0, "", le(id[:], make([]byte, 48))},
		{"FsSectorSize", ofVolume, 11, 28, 0, "", le(uint32(512), uint32(4096), uint32(4096), uint32(4096), uint32(3), uint32(0), uint32(0))},
	}
}

// newAnswered is a described file with the attributes and the limit answers
// tells of.
func newAnswered(t *testing.T) *described {
	t.Helper()
	f := newDescribed(t)
	f.carries(t, "SECONDEA", "ValueTwo")
	f.carries(t, "EAONE", "VALUE1")
	f.Mem.Limit(t, f.s.Tree.Share, vfs.Principal{}, 1<<20)
	return f
}

// Each class answers its bytes of MS-FSCC through the calls named for it and no
// other, and none tells any 8 bytes of the store's own ID of the file.
func TestEachClassAnswersItsBytes(t *testing.T) {
	f := newAnswered(t)
	for _, c := range f.answers() {
		status, body := f.asks(t, 0x0311, ask{kind: c.kind, class: c.class, room: wholeRoom})
		if status != 0 || !bytes.Equal(body, infoBody(c.want)) {
			t.Errorf("%s: status %#x and\n% x\nwant\n% x", c.name, uint32(status), body, infoBody(c.want))
		}
		if calls := strings.Join(f.asked.calls, " "); calls != c.calls {
			t.Errorf("%s made the calls %q, want %q", c.name, calls, c.calls)
		}
		for i := range len(f.now.ID) - 7 {
			if bytes.Contains(body, f.now.ID[i:i+8]) {
				t.Errorf("%s tells bytes %d to %d of the FileID: % x", c.name, i, i+8, body)
			}
		}
	}
}

// A CREATE keeps the path its client spelled for the queries on its open, "f" of
// "f::$DATA", and charges it before the Open: one that fails or whose open has no
// FileId gives it back, and one whose path has no room opens nothing.
func TestCreateKeepsItsPath(t *testing.T) {
	f := newOpened(t, 0)
	f.make(t, "Dir", vfs.CreateArgs{Kind: vfs.CreateDir})
	held := f.pool.Reserved()
	for _, c := range []struct {
		name, path  string
		disposition uint32
	}{
		{"", "", openOnly}, {"file.txt", "file.txt", openOnly}, {`Dir\new`, `Dir\new`, makeNew}, {"file.txt::$data", "file.txt", openOnly},
	} {
		if status, _ := f.create(t, createMessage{Name: c.name, CreateDisposition: c.disposition}, true); status != 0 {
			t.Fatalf("a CREATE of %q: status %#x", c.name, uint32(status))
		}
		held += int64(len(c.path))
		if got := f.state.Current.Path; got != c.path || f.pool.Reserved() != held {
			t.Errorf("a CREATE of %q keeps the path %q, the pool holding %d bytes; want %q and %d", c.name, got, f.pool.Reserved(), c.path, held)
		}
	}
	if status, _ := f.create(t, createMessage{Name: "missing", CreateDisposition: openOnly}, true); status == 0 || f.pool.Reserved() != held {
		t.Errorf("a CREATE of a missing file: status %#x, the pool holding %d bytes; want an error and %d", uint32(status), f.pool.Reserved(), held)
	}
	room, err := f.pool.Reserve(f.pool.Left(netip.Addr{}) - 3)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly}, false); status != statusInsufficientResources {
		t.Errorf("a CREATE whose path has no room: status %#x, want %#x", uint32(status), uint32(statusInsufficientResources))
	}
	room.Release()
	f.calls.farOpen = true
	if status, _ := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly}, true); status == 0 || f.pool.Reserved() != held {
		t.Errorf("a CREATE whose open has no FileId: status %#x, the pool holding %d bytes; want an error and %d", uint32(status), f.pool.Reserved(), held)
	}
}

// Every class has its answer in the table above, so a class added to QUERY_INFO
// is held to bytes this package did not write.
func TestEveryClassHasItsBytes(t *testing.T) {
	const alternateName = 21 // refused always, below
	have := map[[2]uint8]bool{{ofFile, alternateName}: true}
	for _, c := range newDescribed(t).answers() {
		have[[2]uint8{c.kind, c.class}] = true
	}
	for kind, classes := range infoTypes {
		for class := range classes.served {
			if !have[[2]uint8{kind, class}] {
				t.Errorf("class %d of InfoType %d has no answer to compare", class, kind)
			}
		}
	}
}

// A buffer shorter than a class's fixed part is refused, and one shorter than
// the whole answer is filled as far as it goes, whole UTF-16 code units, with
// the length of the whole name still in it (MS-SMB2 3.3.5.20.1).
func TestAShortBufferIsRefusedOrFilled(t *testing.T) {
	const lengthMismatch, overflow = 0xC0000004, 0x80000005
	refused := []byte{9, 0, 0, 0, 0, 0, 0, 0, 0} // the ERROR response, with no data
	f := newAnswered(t)
	for _, c := range f.answers() {
		if c.class == 15 && c.kind == ofFile {
			continue // a list, whose entries are answered whole
		}
		a := ask{kind: c.kind, class: c.class, room: uint32(c.least - 1)}
		if status, body := f.asks(t, 0x0311, a); status != lengthMismatch || !bytes.Equal(body, refused) {
			t.Errorf("%s into %d bytes: status %#x and % x, want %#x and the ERROR response", c.name, a.room, uint32(status), body, lengthMismatch)
		}
		a.room = uint32(len(c.want))
		if status, body := f.asks(t, 0x0311, a); status != 0 || !bytes.Equal(body, infoBody(c.want)) {
			t.Errorf("%s into its %d bytes: status %#x and % x", c.name, a.room, uint32(status), body)
		}
		for _, room := range []int{c.least, len(c.want) - 1} {
			if room < c.least || room >= len(c.want) {
				continue // a class with no variable part has nothing to cut
			}
			a.room = uint32(room)
			want := infoBody(c.want[:room&^1])
			if c.name == "Stream" {
				want = refused // a list too, whose one entry goes out whole or not at all
			}
			if status, body := f.asks(t, 0x0311, a); status != overflow || !bytes.Equal(body, want) {
				t.Errorf("%s into %d of its %d bytes: status %#x and % x, want %#x and % x", c.name, room, len(c.want), uint32(status), body, overflow, want)
			}
		}
	}
}

// A list of which the client's buffer takes no entry is a failure, past which a
// chain's related members are refused, and a name cut short is none (MS-SMB2
// 3.3.4.4). Catches the two answered alike, as their status is.
func TestAListWithNoEntryIsAFailure(t *testing.T) {
	f := newDescribed(t)
	for _, c := range []struct {
		name  string
		class uint8
		room  int
		fails bool
	}{
		{"a list of streams", wire.FileStreamInfo, dataStreamLen - 1, true},
		{"All", wire.FileAllInfo, allLeast, false},
	} {
		a := queryInfoRequest{InfoType: ofFile, Class: c.class, Persistent: f.id.Persistent, Volatile: f.id.Volatile, OutputBufferLength: uint32(c.room)}
		_, err := (&Handlers{VFS: f.asked}).queryInfo(t.Context(), &core.Request{Call: f.call, Version: 0x0311, State: f.s}, a)
		status, _, _, none := f.table.Errors.Map(err, f.table.Ops[wire.CommandQueryInfo], 0x0311)
		if status != wire.StatusBufferOverflow || none == c.fails {
			t.Errorf("%s into %d bytes: %v, status %#x, a failure %t; want %#x, %t", c.name, c.room, err, uint32(status), !none, uint32(wire.StatusBufferOverflow), c.fails)
		}
	}
}

// A class with a right of its own is refused through an open granted every other
// right, before the service is asked, and answered through one granted that
// right alone; a class with none is answered through an open granted nothing.
func TestAClassAsksTheOpensRight(t *testing.T) {
	f := newAnswered(t)
	for _, c := range f.answers() {
		a := ask{kind: c.kind, class: c.class, room: wholeRoom}
		f.granted(c.right)
		if status, _ := f.asks(t, 0x0311, a); status != 0 {
			t.Errorf("%s through an open granted %#x alone: status %#x", c.name, c.right, uint32(status))
		}
		if c.right == 0 {
			continue
		}
		f.granted(allAccess &^ c.right)
		if status, _ := f.asks(t, 0x0311, a); status != 0xC0000022 || len(f.asked.calls) != 0 {
			t.Errorf("%s through an open granted all but %#x: status %#x after the calls %q, want STATUS_ACCESS_DENIED and none", c.name, c.right, uint32(status), f.asked.calls)
		}
	}
}

// An error of each call a class makes is the answer's own: none is passed over
// for a zero.
func TestAnErrorOfEachCallIsAnswered(t *testing.T) {
	f := newAnswered(t)
	for _, c := range f.answers() {
		for _, call := range strings.Fields(c.calls) {
			op := map[string]vfs.Op{"GetAttr": vfs.OpGetAttr, "DeletePending": vfs.OpDeletePending, "XattrSizes": vfs.OpXattrSizes, "XattrValues": vfs.OpXattrValues, "StatFS": vfs.OpStatFS, "Quota": vfs.OpQuota}[call]
			f.Faults.Fail(op, &vfs.Delay{Cause: vfs.DelayResources})
			if status, _ := f.asks(t, 0x0311, ask{kind: c.kind, class: c.class, room: wholeRoom}); status != 0xC000009A {
				t.Errorf("%s, its %s failed: status %#x, want STATUS_INSUFFICIENT_RESOURCES", c.name, call, uint32(status))
			}
		}
	}
}

// A caller who may not list a file's extended attributes is told a size of 0
// where a class only counts them, and is refused where it lists them.
func TestTheEASizeOfWhoMayNotListThem(t *testing.T) {
	f := newAnswered(t)
	f.Faults.Fail(vfs.OpXattrSizes, vfs.ErrAccess)
	if status, body := f.asks(t, 0x0311, ask{kind: ofFile, class: 7, room: 4}); status != 0 || !bytes.Equal(body, infoBody(le(uint32(0)))) {
		t.Errorf("Ea: status %#x and % x, want a size of 0", uint32(status), body)
	}
	f.Faults.Fail(vfs.OpXattrSizes, vfs.ErrAccess)
	if status, _ := f.asks(t, 0x0311, ask{kind: ofFile, class: 15, room: wholeRoom}); status != 0xC0000022 {
		t.Errorf("FullEa: status %#x, want STATUS_ACCESS_DENIED", uint32(status))
	}
}

// A class is answered from the dialect that has it on, one MS-FSCC documents
// and this server does not answer is not supported, one it does not document is
// no class, and every InfoType and class is one of these.
func TestTheClassesNotAnswered(t *testing.T) {
	const invalidClass, invalidParameter, notFound, notSupported = 0xC0000003, 0xC000000D, 0xC0000034, 0xC00000BB
	f := newDescribed(t)
	for _, c := range []struct {
		name        string
		kind, class uint8
		dialect     core.Version
		want        core.Status
	}{
		{"FileNameInformation", ofFile, 9, 0x0311, notSupported},
		{"FileStandardLinkInformation", ofFile, 54, 0x0311, notSupported},
		{"class 30", ofFile, 30, 0x0311, invalidClass},
		{"class 255", ofFile, 255, 0x0311, invalidClass},
		{"class 0", ofFile, 0, 0x0311, invalidClass},
		{"FileAlternateNameInformation", ofFile, 21, 0x0311, notFound},
		{"FileIdInformation at 2.1", ofFile, 59, 0x0210, notSupported},
		{"FileNormalizedNameInformation at 3.0.2", ofFile, 48, 0x0302, notSupported},
		{"FileFsLabelInformation", ofVolume, 2, 0x0311, notSupported},
		{"FileFsControlInformation", ofVolume, 6, 0x0311, notSupported},
		{"volume class 12", ofVolume, 12, 0x0311, invalidClass},
		{"a quota", 4, 0, 0x0311, notSupported},
		{"InfoType 0", 0, 4, 0x0311, invalidParameter},
		{"InfoType 5", 5, 4, 0x0311, invalidParameter},
	} {
		if status, _ := f.asks(t, c.dialect, ask{kind: c.kind, class: c.class, room: wholeRoom}); status != c.want || len(f.asked.calls) != 0 {
			t.Errorf("%s: status %#x after the calls %q, want %#x and none", c.name, uint32(status), f.asked.calls, uint32(c.want))
		}
	}
	for kind := range 256 {
		for class := range 256 {
			for _, v := range []uint32{0x0210, 0x0300, 0x0302, 0x0311} {
				c, err := classOf(uint8(kind), uint8(class), v)
				refused := errors.Is(err, core.ErrNotSupported) || errors.Is(err, errInfoClass) || errors.Is(err, core.ErrDecode)
				if (err == nil) != (c.run != nil) || err != nil && !refused {
					t.Errorf("class %d of InfoType %d at %#x is neither answered nor refused by name: %v", class, kind, v, err)
				}
			}
		}
	}
}

// On a share that folds case a volume says it does not tell case apart, and a
// name the client spelled is not answered as the stored one.
func TestAShareThatFoldsCase(t *testing.T) {
	f := newDescribed(t)
	f.s.Tree.Fold = vfs.FoldUpcase
	if status, body := f.asks(t, 0x0311, ask{kind: ofVolume, class: 5, room: wholeRoom}); status != 0 || !bytes.Equal(body[8:12], le(uint32(0x08C500CE))) {
		t.Errorf("FsAttribute: status %#x and % x, want no CASE_SENSITIVE_SEARCH", uint32(status), body)
	}
	if status, _ := f.asks(t, 0x0311, ask{kind: ofFile, class: 48, room: wholeRoom}); status != 0xC00000BB {
		t.Errorf("NormalizedName: status %#x, want STATUS_NOT_SUPPORTED", uint32(status))
	}
}

// A volume's size is the tighter of the share's and the caller's quota, and its
// free space, on its own, the lower of what each leaves. The quota is that of
// whoever the share maps the caller to.
func TestAVolumesSpaceIsTheCallers(t *testing.T) {
	const unit = 4096
	for _, c := range []struct {
		name                string
		set                 func(t *testing.T, f *described)
		total, caller, free uint64
	}{
		{"a quota tighter than the share", func(t *testing.T, f *described) {
			f.Mem.Limit(t, f.s.Tree.Share, vfs.Principal{}, 256*unit)
			f.Mem.Limit(t, f.s.Tree.Share, f.now.Owner, 16*unit)
		}, 16, 14, 254},
		{"a quota under the share's total that leaves more than the share does", func(t *testing.T, f *described) {
			other := adaptertest.OtherUser(t, f.Mem).Identity.Evidence.Principal
			change := vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(other).WithGroup(other)} // it is charged to both
			if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: f.file}, change); err != nil {
				t.Fatal(err)
			}
			f.Mem.Limit(t, f.s.Tree.Share, vfs.Principal{}, 3*unit)
			f.Mem.Limit(t, f.s.Tree.Share, f.now.Owner, 2*unit)
		}, 2, 1, 1},
		{"a share that maps every caller to one user", func(t *testing.T, f *described) {
			f.Mem.Limit(t, f.s.Tree.Share, vfs.Principal{}, 256*unit)
			f.Mem.Limit(t, f.s.Tree.Share, f.now.Owner, 16*unit)
			f.Mem.SquashAll(t, f.s.Tree.Share)
		}, 256, 254, 254},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newDescribed(t)
			c.set(t, f)
			units := le(uint32(8), uint32(512))
			if status, body := f.asks(t, 0x0311, ask{kind: ofVolume, class: 3, room: 24}); status != 0 || !bytes.Equal(body, infoBody(le(c.total, c.caller, units))) {
				t.Errorf("FsSize: status %#x and % x, want %d units, %d of them free", uint32(status), body, c.total, c.caller)
			}
			if status, body := f.asks(t, 0x0311, ask{kind: ofVolume, class: 7, room: 32}); status != 0 || !bytes.Equal(body, infoBody(le(c.total, c.caller, c.free, units))) {
				t.Errorf("FsFullSize: status %#x and % x, want %d units, %d and %d of them free", uint32(status), body, c.total, c.caller, c.free)
			}
		})
	}
}

// A file marked for delete through one open is so through every other: one name
// fewer, and on its way out.
func TestADeleteMarkedThroughAnotherOpenIsReported(t *testing.T) {
	f := newDescribed(t)
	other, err := f.Mem.Open(t.Context(), f.call, vfs.OpenRequest{Dir: f.Mem.Store.Root, Name: []byte("f"), Disposition: vfs.OpenExisting, Access: mayDelete | vfs.ReadData})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := f.Mem.SetAttr(t.Context(), f.call, vfs.Target{H: f.file, Open: &other.Ref}, vfs.AttrChange{DeleteOnClose: &yes}); err != nil {
		t.Fatal(err)
	}
	want := le(uint64(8192), uint64(5000), uint32(0), uint8(1), uint8(0), uint16(0))
	if status, body := f.asks(t, 0x0311, ask{kind: ofFile, class: 5, room: 24}); status != 0 || !bytes.Equal(body, infoBody(want)) {
		t.Errorf("Standard: status %#x and % x, want % x", uint32(status), body, infoBody(want))
	}
	const atStandard = 8 + 40 // the reply's own fields and Basic's come before it in All
	if status, body := f.asks(t, 0x0311, ask{kind: ofFile, class: 18, room: wholeRoom}); status != 0 || !bytes.Equal(body[atStandard:atStandard+24], want) {
		t.Errorf("All: status %#x and % x, want % x in it", uint32(status), body, want)
	}
}

// A file unlinked at once through one open has no name left through another, and
// no delete pending: the mark is what a delete at the last close leaves.
func TestAFileUnlinkedThroughAnotherOpenIsNotPending(t *testing.T) {
	f := newDescribed(t)
	other, err := f.Mem.Open(t.Context(), f.call, vfs.OpenRequest{Dir: f.Mem.Store.Root, Name: []byte("f"), Disposition: vfs.OpenExisting, Access: mayDelete | vfs.WriteAttributes})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := f.Mem.SetAttr(t.Context(), f.call, vfs.Target{H: f.file, Open: &other.Ref}, vfs.AttrChange{DeleteOnClose: &yes, DeleteNow: true}); err != nil {
		t.Fatal(err)
	}
	want := le(uint64(8192), uint64(5000), uint32(0), uint8(0), uint8(0), uint16(0))
	if status, body := f.asks(t, 0x0311, ask{kind: ofFile, class: 5, room: 24}); status != 0 || !bytes.Equal(body, infoBody(want)) {
		t.Errorf("Standard: status %#x and % x, want % x", uint32(status), body, infoBody(want))
	}
	const atStandard = 8 + 40 // the reply's own fields and Basic's come before it in All
	if status, body := f.asks(t, 0x0311, ask{kind: ofFile, class: 18, room: wholeRoom}); status != 0 || !bytes.Equal(body[atStandard:atStandard+24], want) {
		t.Errorf("All: status %#x and % x, want % x in it", uint32(status), body, want)
	}
}

// A directory is one to every class that tells, and has no stream; a symlink's
// tag is that of a reparse point; an open that writes through says so.
func TestWhatTheFilesTypeAndTheOpenTell(t *testing.T) {
	f := newDescribed(t)
	opens := func(name string, a vfs.CreateArgs) {
		t.Helper()
		made, err := f.Mem.Create(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte(name), a)
		if err != nil {
			t.Fatal(err)
		}
		ref := f.ref
		ref.Handle = made.Handle
		if f.id, err = f.s.Files.Add(protocol.Open{Tree: f.s.Tree.ID, Ref: ref, Access: allAccess, WriteThrough: true}); err != nil {
			t.Fatal(err)
		}
	}
	asks := func(class uint8, want []byte) {
		t.Helper()
		if status, body := f.asks(t, 0x0311, ask{kind: ofFile, class: class, room: wholeRoom}); status != 0 || !bytes.Equal(body, infoBody(want)) {
			t.Errorf("class %d: status %#x and % x, want % x", class, uint32(status), body, infoBody(want))
		}
	}
	opens("d", vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o755)})
	asks(5, le(uint64(0), uint64(0), uint32(1), uint8(0), uint8(1), uint16(0)))
	asks(22, nil)
	asks(28, le(uint64(0), uint64(0)))
	asks(35, le(uint32(0x10), uint32(0)))
	asks(16, le(uint32(2)))
	opens("l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("f")})
	asks(35, le(uint32(0x400), uint32(0xA000000C)))
}

// entry is one FILE_FULL_EA_INFORMATION, next bytes before the one after it.
func entry(next uint32, name, value string) []byte {
	return le(next, uint8(0), uint8(len(name)), uint16(len(value)), []byte(name+"\x00"+value))
}

// The extended attributes are listed in order, as many whole ones as fit, and
// the next query of the open goes on after them, unless it says where to start.
func TestAScanOfTheExtendedAttributes(t *testing.T) {
	const overflow, noMore, nonexistent, tooSmall = 0x80000005, 0x80000012, 0xC0000051, 0xC0000023
	const restart, single, index = 1, 2, 4
	one, two := entry(0, "EAONE", "VALUE1"), entry(0, "SECONDEA", "ValueTwo")
	both := append(entry(20, "EAONE", "VALUE1"), two...)
	f := newAnswered(t)
	for i, c := range []struct {
		room, index, flags uint32
		want               core.Status
		info               []byte
	}{
		{19, 0, 0, tooSmall, nil},
		{44, 0, 0, overflow, one},
		{44, 0, 0, 0, two},
		{44, 0, 0, noMore, nil},
		{45, 0, restart, 0, both},
		{45, 0, 0, noMore, nil},
		{45, 0, restart | single, 0, one},
		{45, 0, single, 0, two},
		{45, 0, single, noMore, nil},
		{45, 2, index, 0, two},
		{45, 1, index | restart, 0, both},
		{45, 3, index, noMore, nil},
		{45, 0, index, nonexistent, nil},
		{45, 4, index, nonexistent, nil},
	} {
		status, body := f.asks(t, 0x0311, ask{kind: ofFile, class: 15, room: c.room, index: c.index, flags: c.flags})
		if status != c.want || c.info != nil && !bytes.Equal(body, infoBody(c.info)) {
			t.Errorf("query %d, %+v: status %#x and % x", i, c, uint32(status), body)
		}
	}
}

// A scan goes on after the attribute it answered last, whatever was set before
// that one or removed since, itself included.
func TestAScanGoesOnFromTheLastName(t *testing.T) {
	const single = 2 // SL_RETURN_SINGLE_ENTRY
	f := newDescribed(t)
	f.carries(t, "b", "2")
	f.carries(t, "c", "3")
	next := ask{kind: ofFile, class: 15, room: wholeRoom, flags: single}
	for _, c := range []struct {
		change      func()
		name, value string
	}{
		{func() {}, "b", "2"},
		{func() { f.carries(t, "a", "1") }, "c", "3"},
		{func() { f.carries(t, "d", "4"); f.carries(t, "e", "5"); f.drops(t, "a"); f.drops(t, "c") }, "d", "4"},
	} {
		c.change()
		if status, body := f.asks(t, 0x0311, next); status != 0 || !bytes.Equal(body, infoBody(entry(0, c.name, c.value))) {
			t.Errorf("status %#x and % x, want %s", uint32(status), body, c.name)
		}
	}
}

// A scan past the last attribute is told that there are no more, and one whose
// file has lost every attribute since that the file has none.
func TestAScanPastTheLastAttribute(t *testing.T) {
	f := newDescribed(t)
	f.carries(t, "a", "1")
	next := ask{kind: ofFile, class: 15, room: wholeRoom}
	for _, c := range []struct {
		change func()
		want   core.Status
	}{{func() {}, 0}, {func() {}, 0x80000012}, {func() { f.drops(t, "a") }, 0xC0000052}} {
		c.change()
		if status, _ := f.asks(t, 0x0311, next); status != c.want {
			t.Errorf("status %#x, want %#x", uint32(status), uint32(c.want))
		}
	}
}

// drops removes an extended attribute of the file.
func (f *described) drops(t *testing.T, name string) {
	t.Helper()
	if _, err := f.Mem.RemoveXattr(t.Context(), f.Mem.Admin(), vfs.Target{H: f.file}, []byte(name)); err != nil {
		t.Fatal(err)
	}
}

// A query of the extended attributes reads the values it answers and no other,
// lists no further than the first that does not fit, and one of their size reads
// none to answer it.
func TestAQueryReadsTheValuesItAnswers(t *testing.T) {
	f := newDescribed(t)
	value := strings.Repeat("v", 3000)
	for _, name := range []string{"a", "b", "c", "d"} {
		f.carries(t, name, value)
	}
	const (
		restart, single = 1, 2 // SL_RESTART_SCAN and SL_RETURN_SINGLE_ENTRY
		oneEntry        = 8 + 1 + 1 + 3000
	)
	for _, c := range []struct {
		name          string
		a             ask
		want          core.Status
		listed, value int
	}{
		{"FullEa into two entries", ask{class: 15, room: 2*oneEntry + 2}, 0x80000005, 3, 6000},
		{"the next", ask{class: 15, room: wholeRoom}, 0, 2, 6000},
		{"the first alone", ask{class: 15, room: wholeRoom, flags: restart | single}, 0, 1, 3000},
		{"one by name", ask{class: 15, room: wholeRoom, input: getEAs("c", "none")}, 0, 4, 3000},
		{"Ea", ask{class: 7, room: 4}, 0, 4, 0},
	} {
		c.a.kind = ofFile
		if status, _ := f.asks(t, 0x0311, c.a); status != c.want || f.asked.listed != c.listed || f.asked.value != c.value {
			t.Errorf("%s: status %#x, %d listed and %d bytes of values read; want %#x, %d and %d", c.name, uint32(status), f.asked.listed, f.asked.value, uint32(c.want), c.listed, c.value)
		}
	}
}

// What a query's answer holds beside its reply is charged to the reply budget
// before a value is read, for what it answers alone, and is given back once the
// answer is made; a budget with no room refuses the query with no value read. A
// short answer is not charged. RFC 24 §3.3.
func TestALongAnswerIsChargedBeforeItIsRead(t *testing.T) {
	const (
		restart, single = 1, 2             // SL_RESTART_SCAN and SL_RETURN_SINGLE_ENTRY
		length          = 8 + 1 + 1 + 5000 // an entry of 5000 bytes named by one
	)
	f := newDescribed(t)
	f.carries(t, "a", strings.Repeat("v", 5000))
	f.carries(t, "b", strings.Repeat("v", 5000))
	f.carries(t, "s", "short")
	for _, c := range []struct {
		name    string
		a       ask
		ceiling int64
		held    int64 // as the values are read; -1 where none is
	}{
		{"the first", ask{flags: restart | single}, 2 * length, 2 * length},
		{"the first, a byte short", ask{flags: restart | single}, 2*length - 1, -1},
		{"one by name", ask{input: getEAs("b")}, 2 * length, 2 * length},
		{"one by name, a byte short", ask{input: getEAs("b")}, 2*length - 1, -1},
		{"a short one by name", ask{input: getEAs("s")}, 1, 0},
	} {
		budget := resources.NewWaitBudget("reply", c.ceiling)
		f.table = Table(&Handlers{VFS: f.asked, Replies: budget})
		held := int64(-1)
		f.asked.before = func() { held = budget.Reserved() }
		c.a.kind, c.a.class, c.a.room = ofFile, 15, wholeRoom
		want := core.Status(0)
		if c.held < 0 {
			want = 0xC000009A
		}
		if status, _ := f.asks(t, 0x0311, c.a); status != want || held != c.held || budget.Reserved() != 0 {
			t.Errorf("%s: status %#x, %d bytes charged as the values were read and %d after; want %#x, %d and none", c.name, uint32(status), held, budget.Reserved(), uint32(want), c.held)
		}
	}
}

// A query asks the reply budget for the room of its answer once, and does not
// wait for what others hold: it holds a reservation of that budget itself. RFC 24
// §2.6.
func TestAnAnswersChargeNeverWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const length = 5000
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		budget := resources.NewWaitBudget("reply", 2*length)
		others, err := budget.Reserve(ctx, netip.Addr{}, 1)
		if err != nil {
			t.Fatal(err)
		}
		q, began := query{h: &Handlers{Replies: budget}, beside: &besideReply{}}, time.Now()
		var delay *vfs.Delay
		if err := q.charge(ctx, length); !errors.As(err, &delay) || delay.Cause != vfs.DelayResources || time.Since(began) != 0 {
			t.Errorf("with a byte held by another: %v after %v, want a delay of resources at once", err, time.Since(began))
		}
		others.Release()
		if err := q.charge(ctx, length); err != nil {
			t.Errorf("with none held: %v", err)
		}
		q.beside.cost.Release()
	})
}

// A QUERY_INFO of more than the server sends, which its handler refuses, takes
// no room of the reply budget for the answer it does not get.
func TestARefusedBufferTakesNoRoom(t *testing.T) {
	const most, head = 8 << 20, 8
	f := newDescribed(t)
	for _, c := range []struct {
		room uint32
		want int
	}{{most, most + head}, {most + 1, head}} {
		inv, _, err := f.table.Ops[cmdQueryInfo].Decode(ask{kind: ofFile, class: 15, room: c.room}.of(f.id)[wire.HeaderLen:], 0x0311)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := inv.Bound(&core.Request{Call: f.call, Version: 0x0311, State: f.s}, 2*most); err != nil || n != c.want {
			t.Errorf("a FullEa into %d bytes takes %d, %v; want %d", c.room, n, err, c.want)
		}
	}
}

// A query whose attributes change between their listing and their reading lists
// them again, charged for the last list alone, and gives up after three; one
// given up does not move the scan.
func TestAttributesThatChangeAsTheyAreRead(t *testing.T) {
	const length = 8 + 1 + 1 + 5000
	f := newDescribed(t)
	f.table = Table(&Handlers{VFS: f.asked, Replies: resources.NewWaitBudget("reply", 3*length)})
	size := 5000
	grows := func() { size++; f.carries(t, "a", strings.Repeat("v", size)) }
	for _, c := range []struct {
		name  string
		input []byte
	}{{"a scan", nil}, {"a query by name", getEAs("a")}} {
		size = 5000
		f.carries(t, "a", strings.Repeat("v", size))
		a := ask{kind: ofFile, class: 15, room: wholeRoom, input: c.input}
		f.asked.before = grows
		if status, _ := f.asks(t, 0x0311, a); status != 0xC000009A || size != 5003 {
			t.Errorf("%s of a value that keeps growing: status %#x after %d readings, want STATUS_INSUFFICIENT_RESOURCES after 3", c.name, uint32(status), size-5000)
		}
		f.asked.before = func() { grows(); f.asked.before = nil }
		if status, body := f.asks(t, 0x0311, a); status != 0 || !bytes.Equal(body, infoBody(entry(0, "a", strings.Repeat("v", 5004)))) {
			t.Errorf("%s of a value that grew once: status %#x and %d bytes, want the value of 5004", c.name, uint32(status), len(body))
		}
	}
	f.asked.before = func() { f.drops(t, "a"); f.asked.before = nil }
	if status, body := f.asks(t, 0x0311, ask{kind: ofFile, class: 15, room: wholeRoom, input: getEAs("a")}); status != 0 || !bytes.Equal(body, infoBody(entry(0, "a", ""))) {
		t.Errorf("a query by name of one removed meanwhile: status %#x and %d bytes, want an empty value", uint32(status), len(body))
	}
}

// getEAs is an input that asks for names (MS-FSCC 2.4.16.1).
func getEAs(names ...string) []byte {
	var b []byte
	for i, name := range names {
		e := le(uint32(0), uint8(len(name)), []byte(name+"\x00"))
		if i < len(names)-1 {
			e = append(e, make([]byte, -len(e)&3)...)
			binary.LittleEndian.PutUint32(e, uint32(len(e)))
		}
		b = append(b, e...)
	}
	return b
}

// A query that names attributes is answered those, by the names it used and in
// its order: letter case aside, the first in byte order where two match, once
// where it names one twice, an empty value where the file has none, and the first
// alone where it asks for a single entry.
func TestExtendedAttributesByName(t *testing.T) {
	f := newDescribed(t)
	for _, x := range [][2]string{{"b", "lower"}, {"B", "upper"}, {"other", "x"}} {
		f.carries(t, x[0], x[1])
	}
	want := slices.Concat(entry(16, "b", "upper"), []byte{0}, entry(0, "none", ""))
	a := ask{kind: ofFile, class: 15, room: wholeRoom, input: getEAs("b", "none", "B")}
	if status, body := f.asks(t, 0x0311, a); status != 0 || !bytes.Equal(body, infoBody(want)) {
		t.Errorf("status %#x and % x, want % x", uint32(status), body, infoBody(want))
	}
	a.room = uint32(len(want)) - 1 // the two entries fit but for the byte between them
	if status, body := f.asks(t, 0x0311, a); status != 0x80000005 || !bytes.Equal(body, infoBody(entry(0, "b", "upper"))) {
		t.Errorf("into %d bytes: status %#x and % x, want STATUS_BUFFER_OVERFLOW and the first", a.room, uint32(status), body)
	}
	const single = 2 // SL_RETURN_SINGLE_ENTRY
	a.room, a.flags = wholeRoom, single
	if status, body := f.asks(t, 0x0311, a); status != 0 || !bytes.Equal(body, infoBody(entry(0, "b", "upper"))) {
		t.Errorf("a single entry: status %#x and % x, want success and the first", uint32(status), body)
	}
	a.input = a.input[:len(a.input)-3]
	if status, _ := f.asks(t, 0x0311, a); status != 0xC000000D {
		t.Errorf("a list cut short: status %#x, want STATUS_INVALID_PARAMETER", uint32(status))
	}
}

// A query names at most as many attributes as a file may hold, one named again
// counted each time, as a CREATE lists them.
func TestAQueryNamesAsManyAsAFileHolds(t *testing.T) {
	f := newDescribed(t)
	f.carries(t, "b", "x")
	a := ask{kind: ofFile, class: 15, room: wholeRoom, input: getEAs(slices.Repeat([]string{"b"}, 1024)...)}
	if status, body := f.asks(t, 0x0311, a); status != 0 || !bytes.Equal(body, infoBody(entry(0, "b", "x"))) {
		t.Errorf("1024 names: status %#x and % x, want the one attribute", uint32(status), body)
	}
	a.input = getEAs(slices.Repeat([]string{"b"}, 1025)...)
	if status, _ := f.asks(t, 0x0311, a); status != 0xC000000D {
		t.Errorf("1025 names: status %#x, want STATUS_INVALID_PARAMETER", uint32(status))
	}
}

// A file with no extended attribute says so to a query of all of them. A value
// longer than an entry counts is left out of the list and of its size, and is
// refused to a query that names it.
func TestExtendedAttributesThatCannotBeListed(t *testing.T) {
	f := newDescribed(t)
	all := ask{kind: ofFile, class: 15, room: wholeRoom}
	if status, _ := f.asks(t, 0x0311, all); status != 0xC0000052 {
		t.Errorf("a file with none: status %#x, want STATUS_NO_EAS_ON_FILE", uint32(status))
	}
	f.carries(t, "long", strings.Repeat("v", 65536))
	f.carries(t, "short", "v")
	if status, body := f.asks(t, 0x0311, all); status != 0 || !bytes.Equal(body, infoBody(entry(0, "short", "v"))) {
		t.Errorf("a value of 65536 bytes and a short one: status %#x and %d bytes, want the short one", uint32(status), len(body))
	}
	if status, body := f.asks(t, 0x0311, ask{kind: ofFile, class: 7, room: 4}); status != 0 || !bytes.Equal(body, infoBody(le(uint32(15)))) {
		t.Errorf("Ea: status %#x and % x, want the short one's 15 bytes", uint32(status), body)
	}
	all.input = getEAs("long")
	if status, _ := f.asks(t, 0x0311, all); status != 0xC0000050 {
		t.Errorf("the long value by name: status %#x, want STATUS_EA_TOO_LARGE", uint32(status))
	}
}

// A QUERY_INFO of no open, of more than the server sends, or of more than it
// pays for is refused before its class is looked at.
func TestAQueryInfoRefusedOutright(t *testing.T) {
	f := newDescribed(t)
	a := ask{kind: ofFile, class: 255, room: 8 << 20}
	unpaid := a.of(f.id)
	unpaid[6]--
	over := a
	over.room++
	for _, c := range []struct {
		name string
		msg  []byte
		want core.Status
	}{
		{"of no open", a.of(wire.FileID{Persistent: f.id.Persistent, Volatile: f.id.Volatile + 1}), 0xC0000128},
		{"of 8 MiB, paid for", a.of(f.id), 0xC0000003},
		{"of 8 MiB, a credit short", unpaid, 0xC000000D},
		{"of 8 MiB and a byte", over.of(f.id), 0xC000000D},
	} {
		if rep := f.sends(t, 0x0311, c.msg); rep.Status != c.want {
			t.Errorf("a QUERY_INFO %s: status %#x, want %#x", c.name, uint32(rep.Status), uint32(c.want))
		}
	}
}

// Every QUERY_INFO captured from the reference server's client decodes, the byte
// of an empty input after it left unread.
func TestTheCapturedQueryInfosDecode(t *testing.T) {
	files, err := filepath.Glob("../wire/testdata/golden/samba-info-queryinfo-*-request.hex")
	if err != nil || len(files) == 0 {
		t.Fatalf("no capture found: %v", err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".hex")
		body := golden(t, name)[wire.HeaderLen:]
		var got queryInfoRequest
		if n, err := got.DecodeWire(body, 0x0311); err != nil || n != len(body)-1 || got.InfoType != body[2] || got.Class != body[3] || len(got.Input) != 0 {
			t.Errorf("%s decodes to %+v (%d of %d bytes, %v)", name, got, n, len(body), err)
		}
	}
}

// A QUERY_INFO's codecs allocate nothing, the information itself apart (RFC 20
// section 6.10).
func TestQueryInfoCodecsAllocateNothing(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}
	msg := golden(t, "samba-info-queryinfo-ea-request")[wire.HeaderLen:]
	pool := resources.NewBufPool(resources.NewWaitBudget("allocs", 1<<30))
	reply := &queryInfoResponse{Info: make([]byte, 40)}
	var req queryInfoRequest
	for name, run := range map[string]func() error{
		"the request": func() error { _, err := req.DecodeWire(msg, 0x0311); return err },
		"the reply": func() error {
			out, _ := pool.TryGet(netip.Addr{}, 256)
			defer out.Release()
			return reply.EncodeWire(0x0311, out)
		},
	} {
		var err error
		once := func() { err = run() }
		for range 3 {
			once() // the pool's first buffers
		}
		if n := testing.AllocsPerRun(100, once); n != 0 || err != nil {
			t.Errorf("%s: %v allocations, %v; want none", name, n, err)
		}
	}
}
