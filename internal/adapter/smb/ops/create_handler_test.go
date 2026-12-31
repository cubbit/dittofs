package ops

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The values a CREATE carries, from MS-SMB2 2.2.13, not from wire.
const (
	supersede, openOnly, makeNew, openIf, overwrite, overwriteIf = 0, 1, 2, 3, 4, 5

	readData, writeData, readAttributes, deleteFile = 0x1, 0x2, 0x80, 0x10000
	maximumAllowed, genericAll                      = 0x02000000, 0x10000000

	directoryFile, writeThrough, unbuffered, nonDirectoryFile = 0x1, 0x2, 0x8, 0x40
	noEAKnowledge, deleteOnClose, byFileID                    = 0x200, 0x1000, 0x2000
	backupIntent, reparsePoint                                = 0x4000, 0x200000

	readOnlyBit, hiddenBit, directoryBit, archiveBit, normalBit = 0x1, 0x2, 0x10, 0x20, 0x80

	shareAll = 7
)

const (
	statusFileIsADirectory core.Status = 0xC00000BA
	statusNotADirectory    core.Status = 0xC0000103
	statusNameCollision    core.Status = 0xC0000035
	statusCannotDelete     core.Status = 0xC0000121
)

// create sends m on the fixture's tree, due the one Open where due, and
// answers its status and its reply, which a success alone has. The options and
// attributes of m are as sent; its access is READ_ATTRIBUTES where it has none
// and it shares everything.
func (f *opened) create(t *testing.T, m createMessage, due bool) (core.Status, createResponse) {
	t.Helper()
	m.DesiredAccess = cmp.Or(m.DesiredAccess, readAttributes)
	m.ShareAccess = shareAll
	return f.send(t, m, due, adaptertest.Expect{})
}

func (f *opened) send(t *testing.T, m createMessage, due bool, e adaptertest.Expect) (core.Status, createResponse) {
	t.Helper()
	out := &resources.Buf{B: command(uint16(wire.CommandCreate))}
	if err := m.EncodeWire(0x0311, out); err != nil {
		t.Fatal(err)
	}
	if due {
		e.Call = vfs.OpOpen
	}
	f.calls.opens = nil
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: out.B, Version: 0x0311, Call: f.call, State: f.state, Expect: e})
	if made := len(f.calls.opens); due != (made == 1) || made > 1 {
		t.Errorf("a CREATE of %q made %d Opens, want one: %t", m.Name, made, due)
	}
	var res createResponse
	if rep.Status == 0 {
		if n, err := res.DecodeWire(rep.Msg[wire.HeaderLen:], 0x0311); err != nil || n != len(rep.Msg)-wire.HeaderLen {
			t.Fatalf("the reply to a CREATE of %q decodes %d of %d bytes: %v", m.Name, n, len(rep.Msg)-wire.HeaderLen, err)
		}
	}
	return rep.Status, res
}

// make makes a file under the root as an administrator, whom no mode refuses.
func (f *opened) make(t *testing.T, name string, a vfs.CreateArgs) vfs.Handle {
	t.Helper()
	if a.Kind != vfs.CreateSymlink {
		a.Attrs = a.Attrs.WithMode(0o777)
	}
	r, err := f.Mem.Create(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte(name), a)
	if err != nil {
		t.Fatal(err)
	}
	return r.Handle
}

// stat is the file name names under the root, and whether there is one.
func (f *opened) stat(t *testing.T, name string) (vfs.File, bool) {
	t.Helper()
	_, file, err := f.Mem.Lookup(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte(name))
	return file, err == nil
}

// Each disposition on a missing file and on one already there answers what it
// did and the file as it then is, its open the chain's current one.
func TestCreateDispositions(t *testing.T) {
	const superseded, wasOpened, wasMade, overwritten = 0, 1, 2, 3
	for d, c := range map[uint32]struct {
		missing, there core.Status
		action         uint32 // of a file already there
	}{
		supersede:   {0, 0, superseded},
		openOnly:    {statusObjectNameNotFound, 0, wasOpened},
		makeNew:     {0, statusNameCollision, 0},
		openIf:      {0, 0, wasOpened},
		overwrite:   {statusObjectNameNotFound, 0, overwritten},
		overwriteIf: {0, 0, overwritten},
	} {
		t.Run(fmt.Sprint(d), func(t *testing.T) {
			f := newOpened(t, 0)
			h := f.make(t, "there", vfs.CreateArgs{Kind: vfs.CreateRegular})
			if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(5000)}); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"missing", "there"} {
				want, action := c.missing, uint32(wasMade)
				if name == "there" {
					want, action = c.there, c.action
				}
				f.state.Current = nil
				status, res := f.create(t, createMessage{Name: name, CreateDisposition: d, DesiredAccess: writeData, CreateOptions: writeThrough}, true)
				if status != want {
					t.Errorf("disposition %d of a file %s is answered %#x, want %#x", d, name, uint32(status), uint32(want))
				}
				if status != 0 {
					if f.state.Current != nil {
						t.Errorf("disposition %d of a file %s is refused and leaves the current open %+v", d, name, f.state.Current)
					}
					continue
				}
				file, _ := f.stat(t, name)
				info := translate.SMBFileInfo(file)
				got := translate.FileInfo{
					CreationTime: res.CreationTime, LastAccessTime: res.LastAccessTime, LastWriteTime: res.LastWriteTime, ChangeTime: res.ChangeTime,
					AllocationSize: res.AllocationSize, EndOfFile: res.EndOfFile, Attributes: res.FileAttributes,
				}
				if res.CreateAction != action || got != info || res.OplockLevel != 0 {
					t.Errorf("disposition %d of a file %s answers action %d, oplock %d, %+v; want %d, 0, %+v", d, name, res.CreateAction, res.OplockLevel, got, action, info)
				}
				id := wire.FileID{Persistent: res.FileIDPersistent, Volatile: res.FileIDVolatile}
				open, ok := f.state.Files.Get(f.state.Tree.ID, id)
				if !ok || !open.WriteThrough || f.state.Current == nil || !reflect.DeepEqual(*f.state.Current, open) {
					t.Errorf("disposition %d of a file %s: its FileId names %+v, %t, and the current open is %+v", d, name, open, ok, f.state.Current)
				}
			}
		})
	}
}

// What the request alone decides is refused with no Open, in its order.
func TestCreateRefusedBeforeTheOpen(t *testing.T) {
	f := newOpened(t, 0)
	durable, durableV2 := createContext{Name: []byte("DHnQ")}, createContext{Name: []byte("DH2Q")}
	reconnect, reconnectV2 := createContext{Name: []byte("DHnC")}, createContext{Name: []byte("DH2C")}
	contexts := func(cs ...createContext) createMessage {
		return createMessage{Name: "file.txt", CreateDisposition: openOnly, Contexts: cs}
	}
	for _, c := range []struct {
		name string
		m    createMessage
		want core.Status
	}{
		{"a leading backslash before an option", createMessage{Name: `\dir`, CreateOptions: byFileID, CreateDisposition: openIf}, statusInvalidParameter},
		{"no such disposition", createMessage{Name: "f", CreateDisposition: 6}, statusInvalidParameter},
		{"no such level", createMessage{Name: "f", ImpersonationLevel: 4, CreateDisposition: openOnly}, statusBadImpersonation},
		{"an open by file ID", createMessage{Name: "f", CreateOptions: byFileID, CreateDisposition: openOnly}, statusNotSupported},
		{"both type options", createMessage{Name: "f", CreateOptions: directoryFile | nonDirectoryFile, CreateDisposition: openOnly}, statusInvalidParameter},
		{"append alone, unbuffered", createMessage{Name: "f", DesiredAccess: 4, CreateOptions: unbuffered, CreateDisposition: openOnly}, statusAccessDenied},
		{"an attribute no create takes", createMessage{Name: "f", FileAttributes: 0x40, CreateDisposition: openOnly}, statusInvalidParameter},
		{"an attribute no create takes, and no right", createMessage{Name: "f", DesiredAccess: 4, CreateOptions: unbuffered, FileAttributes: 0x40, CreateDisposition: openOnly}, statusInvalidParameter},
		{"a device's name for a new file", createMessage{Name: "CON", CreateDisposition: makeNew}, statusObjectNameInvalid},
		{"a character no name holds", createMessage{Name: "a*b", CreateDisposition: openOnly}, statusObjectNameInvalid},
		{"a directory's data", createMessage{Name: "d::$DATA", CreateOptions: directoryFile, CreateDisposition: openOnly}, statusNotADirectory},
		{"a stream deleted on close", createMessage{Name: "f:s", DesiredAccess: deleteFile, CreateOptions: deleteOnClose, CreateDisposition: openOnly}, statusNotSupported},
		{"a stream deleted on close, by GENERIC_ALL", createMessage{Name: "f:s", DesiredAccess: genericAll, CreateOptions: deleteOnClose, CreateDisposition: openOnly}, statusNotSupported},
		{"a v1 reconnect", contexts(reconnect), statusObjectNameNotFound},
		{"a v1 reconnect beside its request", contexts(durable, reconnect), statusObjectNameNotFound},
		{"a v2 reconnect", contexts(reconnectV2), statusObjectNameNotFound},
		{"DH2Q beside DHnQ", contexts(durableV2, durable), statusInvalidParameter},
		{"DH2Q beside DHnC", contexts(durableV2, reconnect), statusInvalidParameter},
		{"DH2Q beside DH2C", contexts(durableV2, reconnectV2), statusInvalidParameter},
		{"DH2C beside DHnQ", contexts(reconnectV2, durable), statusInvalidParameter},
		{"DH2C beside DHnC", contexts(reconnectV2, reconnect), statusInvalidParameter},
		{"a shared virtual disk", contexts(createContext{Name: []byte(contextSharedDisk)}), statusNotSupported},
		{"attributes with no knowledge of them", createMessage{Name: "new", CreateDisposition: makeNew, CreateOptions: noEAKnowledge, Contexts: []createContext{{Name: []byte("ExtA"), Data: capturedEAs}}}, statusAccessDenied},
	} {
		if got, _ := f.create(t, c.m, false); got != c.want {
			t.Errorf("%s is answered %#x, want %#x", c.name, uint32(got), uint32(c.want))
		}
	}
	if got, _ := f.send(t, createMessage{Name: "file.txt", DesiredAccess: readData, ShareAccess: 8, CreateDisposition: openOnly}, false, adaptertest.Expect{}); got != statusInvalidParameter {
		t.Errorf("a share access of no such bit is answered %#x, want %#x", uint32(got), uint32(statusInvalidParameter))
	}
}

// A context that asks for a grant this server does not make, or that it does
// not know, changes nothing: the file opens with no oplock and no context in
// the reply; and a snapshot no token names is no file.
func TestCreateContextsThatGrantNothing(t *testing.T) {
	f := newOpened(t, 0)
	for name, c := range map[string]createContext{
		"DHnQ": {Name: []byte("DHnQ")}, "DH2Q": {Name: []byte("DH2Q")}, "RqLs": {Name: []byte("RqLs"), Data: capturedLease},
		"AAPL": {Name: []byte("AAPL"), Data: []byte("12345678")}, "an unknown tag": {Name: bytes.Repeat([]byte{7}, 16)},
		"AlSi": {Name: []byte("AlSi"), AllocationSize: allocationSize{1 << 20}}, "SecD": {Name: []byte("SecD"), Data: capturedDescriptor},
	} {
		status, res := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, RequestedOplockLevel: 0xff, Contexts: []createContext{c}}, true)
		if status != 0 || res.OplockLevel != 0 || len(res.Contexts) != 0 || res.AllocationSize != 0 {
			t.Errorf("a CREATE with %s: %#x, oplock %d, contexts %+v, allocated %d; want success and none", name, uint32(status), res.OplockLevel, res.Contexts, res.AllocationSize)
		}
	}
	warp := createContext{Name: []byte("TWrp"), TimeWarp: timeWarp{116_444_736_000_000_000}}
	if status, _ := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, Contexts: []createContext{warp}}, true); status != statusObjectNameNotFound {
		t.Errorf("an open of a snapshot is answered %#x, want %#x", uint32(status), uint32(statusObjectNameNotFound))
	}
	if got := string(f.calls.opens[0].Snapshot); got != "@GMT-1970.01.01-00.00.00" {
		t.Errorf("the Open asks the snapshot %q", got)
	}
}

// MxAc answers the access the service worked out, or that the client's copy is
// current, and QFid the file's number and its share's serial.
func TestCreateAnswersMaximalAccessAndDiskID(t *testing.T) {
	f := newOpened(t, 0)
	ask := func(data []byte) createResponse {
		t.Helper()
		status, res := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, Contexts: []createContext{{Name: []byte("MxAc"), Data: data}, {Name: []byte("QFid")}}}, true)
		if status != 0 || len(res.Contexts) != 2 {
			t.Fatalf("a CREATE with MxAc and QFid: %#x, %+v", uint32(status), res.Contexts)
		}
		return res
	}
	res := ask(nil)
	direct, err := f.Mem.Open(t.Context(), f.call, vfs.OpenRequest{Dir: f.Mem.Store.Root, Name: []byte("file.txt"), Disposition: vfs.OpenExisting, Access: vfs.ReadAttributes})
	if err != nil {
		t.Fatal(err)
	}
	want := []createReplyContext{
		{Name: []byte("MxAc"), MaximalAccess: maximalAccessReply{MaximalAccess: uint32(direct.MaximalAccess)}},
		{Name: []byte("QFid"), DiskID: diskIDReply{DiskFileID: direct.File.Number, VolumeID: uint64(translate.VolumeSerial(f.Mem.Store.Share.ID))}},
	}
	if !reflect.DeepEqual(res.Contexts, want) || direct.MaximalAccess == 0 {
		t.Errorf("the reply's contexts are %+v, want %+v", res.Contexts, want)
	}
	var stamp resources.Buf
	if err := (&maximalAccessRequest{Timestamp: res.ChangeTime}).EncodeWire(0x0311, &stamp); err != nil {
		t.Fatal(err)
	}
	const noneMapped = 0xC0000073
	if got := ask(stamp.B).Contexts[0].MaximalAccess; got != (maximalAccessReply{QueryStatus: noneMapped}) {
		t.Errorf("MxAc with the file's own change time answers %+v, want STATUS_NONE_MAPPED alone", got)
	}
}

// A type option takes its own type alone, a link opens only as itself, and
// each refusal leaves what the name named.
func TestCreateTypes(t *testing.T) {
	const either = 0
	for _, c := range []struct {
		name    string
		options uint32
		d       uint32
		want    core.Status
	}{
		{"file", directoryFile, openOnly, statusNotADirectory},
		{"file", directoryFile, openIf, statusNotADirectory},
		{"file", nonDirectoryFile, openOnly, 0},
		{"file::$DATA", either, openOnly, 0},
		{"dir", either, openOnly, 0},
		{"dir", directoryFile, openOnly, 0},
		{"dir", nonDirectoryFile, openOnly, statusFileIsADirectory},
		{"dir", nonDirectoryFile | reparsePoint, openOnly, statusFileIsADirectory},
		{"dir", nonDirectoryFile | reparsePoint, openIf, statusFileIsADirectory},
		{"dir::$DATA", either, openOnly, statusFileIsADirectory},
		{"dir", either, overwrite, statusFileIsADirectory},
		{"", either, openOnly, 0},
		{"", nonDirectoryFile, openOnly, statusFileIsADirectory},
		{"link", either, openOnly, statusStoppedOnSymlink},
		{"link", directoryFile, openOnly, statusStoppedOnSymlink},
		{"link", nonDirectoryFile, openOnly, statusStoppedOnSymlink},
		{"link", either, makeNew, statusStoppedOnSymlink},
		{"link", either, overwriteIf, statusStoppedOnSymlink},
		{"link::$DATA", either, openOnly, statusStoppedOnSymlink},
		{"link", reparsePoint, openOnly, 0},
		{"link", reparsePoint, overwrite, statusInvalidParameter},
		{"link", nonDirectoryFile | reparsePoint, openOnly, 0},
	} {
		for _, onClose := range []uint32{0, deleteOnClose} {
			if onClose != 0 && (c.want == 0 || c.name == "") {
				continue // served, tested by what its close deletes, or a DELETE of the root, refused first
			}
			t.Run(fmt.Sprintf("%s, %#x, %d", c.name, c.options|onClose, c.d), func(t *testing.T) {
				f := newOpened(t, 0)
				f.make(t, "file", vfs.CreateArgs{Kind: vfs.CreateRegular})
				f.make(t, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
				f.make(t, "link", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("file")})
				access := uint32(readAttributes | deleteFile)
				if c.name == "" {
					access = readAttributes // no one is granted DELETE of a share's root
				}
				status, _ := f.create(t, createMessage{Name: c.name, DesiredAccess: access, CreateOptions: c.options | onClose, CreateDisposition: c.d}, true)
				if status != c.want {
					t.Errorf("%q with options %#x and disposition %d is answered %#x, want %#x", c.name, c.options|onClose, c.d, uint32(status), uint32(c.want))
				}
				if _, err := f.Mem.Disconnect(t.Context(), f.call, f.call.Client, f.call.Session, vfs.SessionEnd{Last: true}); err != nil {
					t.Fatalf("Disconnect: %v", err)
				}
				for _, name := range []string{"file", "dir", "link"} {
					if _, ok := f.stat(t, name); !ok {
						t.Errorf("%q with options %#x and disposition %d deleted %q", c.name, c.options|onClose, c.d, name)
					}
				}
			})
		}
	}
}

// The symlink a CREATE is stopped on goes out of the handler with its target.
func TestCreateKeepsTheLinksTarget(t *testing.T) {
	f := newOpened(t, 0)
	f.make(t, "link", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("../x")})
	h := &Handlers{VFS: f.Mem}
	a := createRequest{createMessage: createMessage{Name: "link", DesiredAccess: readAttributes, CreateDisposition: openOnly}}
	_, err := h.create(t.Context(), &core.Request{Call: f.call, State: f.state}, a)
	if link, ok := err.(*symlinkError); !ok || string(link.target) != "../x" {
		t.Errorf("the handler answers %#v, want a symlinkError with the target ../x", err)
	}
}

// A delete on close of the type asked for is served, and one asked without
// DELETE is refused.
func TestCreateDeletesOnClose(t *testing.T) {
	for name, option := range map[string]uint32{"dir": directoryFile, "file": nonDirectoryFile} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			f.make(t, "file", vfs.CreateArgs{Kind: vfs.CreateRegular})
			f.make(t, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
			m := createMessage{Name: name, CreateOptions: option | deleteOnClose, CreateDisposition: openOnly}
			if status, _ := f.create(t, m, true); status != statusInvalidParameter {
				t.Errorf("delete on close of %q without DELETE is answered %#x, want %#x", name, uint32(status), uint32(statusInvalidParameter))
			}
			m.DesiredAccess = deleteFile
			if status, _ := f.create(t, m, true); status != 0 {
				t.Fatalf("delete on close of %q is answered %#x, want success", name, uint32(status))
			}
			if _, err := f.Mem.Close(t.Context(), f.call, f.state.Current.Ref, vfs.Seqs{}); err != nil {
				t.Fatal(err)
			}
			if _, ok := f.stat(t, name); ok {
				t.Errorf("%q is still there after its close", name)
			}
		})
	}
}

// The markers a CREATE asks are its new file's, archive always a file's, and
// an overwrite's; an open keeps the file's own; and an overwrite that does not
// know the file is hidden is refused.
func TestCreateAttributes(t *testing.T) {
	f := newOpened(t, 0)
	for _, c := range []struct {
		name               string
		d, options, asked  uint32
		status             core.Status
		attributes, action uint32
	}{
		{"f", makeNew, 0, normalBit, 0, archiveBit, 2},
		{"f", openOnly, 0, hiddenBit, 0, archiveBit, 1},
		{"f", overwrite, 0, hiddenBit, 0, hiddenBit | archiveBit, 3},
		{"f", overwrite, 0, normalBit, statusAccessDenied, 0, 0},
		{"f", supersede, 0, hiddenBit | readOnlyBit, 0, hiddenBit | archiveBit | readOnlyBit, 0},
		{"d", makeNew, directoryFile, normalBit, 0, directoryBit, 2},
		{"h", makeNew, directoryFile, hiddenBit, 0, directoryBit | hiddenBit, 2},
		{"r", makeNew, 0, readOnlyBit, 0, readOnlyBit | archiveBit, 2},
		{"gone", makeNew, deleteOnClose, readOnlyBit, statusCannotDelete, 0, 0},
	} {
		status, res := f.create(t, createMessage{Name: c.name, DesiredAccess: writeData | deleteFile, FileAttributes: c.asked, CreateDisposition: c.d, CreateOptions: c.options}, true)
		if status != c.status || res.FileAttributes != c.attributes || res.CreateAction != c.action {
			t.Errorf("%q, disposition %d, attributes %#x: %#x, attributes %#x, action %d; want %#x, %#x, %d", c.name, c.d, c.asked, uint32(status), res.FileAttributes, res.CreateAction, uint32(c.status), c.attributes, c.action)
		}
	}
	if _, ok := f.stat(t, "gone"); ok {
		t.Error("a create refused as read-only and deleted on close left its file")
	}
}

// A new file with nothing to inherit is 0644, a directory 0755, and the Open's
// mode limits no inherited entry.
func TestCreateMode(t *testing.T) {
	f := newOpened(t, 0)
	for name, c := range map[string]struct{ options, mode uint32 }{"f": {0, 0o644}, "d": {directoryFile, 0o755}} {
		if status, _ := f.create(t, createMessage{Name: name, CreateDisposition: makeNew, CreateOptions: c.options}, true); status != 0 {
			t.Fatalf("a create of %q is answered %#x", name, uint32(status))
		}
		if file, _ := f.stat(t, name); file.Mode != c.mode {
			t.Errorf("%q is made with mode %#o, want %#o", name, file.Mode, c.mode)
		}
		if got := f.calls.opens[0].Create.Attrs.Mode; got != 0o777 {
			t.Errorf("the Open that makes %q names mode %#o, want 0777", name, got)
		}
	}
}

// A CREATE's extended attributes are the new file's, in their order, and what
// the service is handed is not the request's bytes.
func TestCreateSetsExtendedAttributes(t *testing.T) {
	f := newOpened(t, 0)
	eas := createContext{Name: []byte("ExtA"), Data: capturedEAs}
	if status, _ := f.create(t, createMessage{Name: "f", CreateDisposition: makeNew, Contexts: []createContext{eas}}, true); status != 0 {
		t.Fatalf("a CREATE with ExtA is answered %#x", uint32(status))
	}
	var got []string
	for _, x := range f.calls.opens[0].Create.Xattrs {
		got = append(got, fmt.Sprintf("%s=%s", x.Name, x.Value))
	}
	if want := []string{"EAONE=VALUE1", "SECONDEA=ValueTwo"}; !slices.Equal(got, want) {
		t.Errorf("the Open makes the file with %q, want %q", got, want)
	}
	name := []byte("n")
	req, _, err := openRequest(f.state.Tree, &createRequest{
		createMessage: createMessage{Name: "f", DesiredAccess: readData, CreateDisposition: makeNew},
		Asked:         createContexts{EAs: []createEA{{Name: name, Value: name}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	name[0] = 'x'
	if x := req.Create.Xattrs[0]; string(x.Name) != "n" || string(x.Value) != "n" {
		t.Errorf("the Open holds the request's own bytes: %q=%q", x.Name, x.Value)
	}
}

// What an Open is asked: the directory and the name, the empty name the root
// by its handle, the deny mode the inverse of what is shared.
func TestCreateAsksOneOpen(t *testing.T) {
	f := newOpened(t, 0)
	dir := f.make(t, "a", vfs.CreateArgs{Kind: vfs.CreateDir})
	f.send(t, createMessage{Name: `a\b`, DesiredAccess: maximumAllowed, ShareAccess: 1, CreateDisposition: openIf}, true, adaptertest.Expect{})
	got := f.calls.opens[0]
	want := vfs.OpenRequest{
		Dir: dir, Name: []byte("b"), Disposition: vfs.OpenOrCreate, Access: vfs.MaximumAllowed, Deny: vfs.WriteData | vfs.Delete, RefuseSymlink: true,
		Create: vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithFlags(vfs.FlagArchive).WithMode(0o777), Umask: 0o133},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the Open is asked\n%+v\nwant\n%+v", got, want)
	}
	if got := f.state.Current.Access; got&(readData|writeData) != readData|writeData || got&vfs.MaximumAllowed != 0 {
		t.Errorf("the entry of an open granted all it may have has access %#x, want the rights it was granted", got)
	}
	f.create(t, createMessage{CreateDisposition: openOnly}, true)
	if got := f.calls.opens[0]; !bytes.Equal(got.H, f.Mem.Store.Root) || got.Dir != nil || got.Name != nil {
		t.Errorf("an empty name asks handle %x, directory %x, name %q; want the root's handle alone", got.H, got.Dir, got.Name)
	}
}

// An open whose tree was disconnected while the Open ran is closed, its Close
// repeated until it is done, and the client told its tree is gone.
func TestCreateOnATreeDisconnectedMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOpened(t, 0)
		hold := f.Faults.Hold(vfs.OpOpen)
		f.Faults.Fail(vfs.OpClose, &vfs.Delay{Cause: vfs.DelayConflict})
		go func() {
			<-hold.Reached()
			f.state.Files.RemoveTree(f.state.Tree.ID)
			hold.Release()
		}()
		status, _ := f.send(t, createMessage{Name: "file.txt", DesiredAccess: readData, CreateDisposition: openOnly}, true, adaptertest.Expect{TreeGone: true})
		if status != statusNetworkNameDeleted {
			t.Errorf("the CREATE is answered %#x, want %#x", uint32(status), uint32(statusNetworkNameDeleted))
		}
		if f.state.Current != nil {
			t.Errorf("the chain's current open is %+v, want none", f.state.Current)
		}
		closes := 0
		for _, m := range f.Rec.Calls() {
			if m.Op == vfs.OpClose {
				closes++
			}
		}
		if closes != 2 {
			t.Errorf("the open is closed %d times, want twice, the first delayed", closes)
		}
	})
}

// A directory of the path removed between its lookup and the Open is a path that
// is not found, where the root gone stale, or the whole share, is the share's end.
func TestCreateInADirectoryRemovedMeanwhile(t *testing.T) {
	for name, d := range map[string]uint32{
		"supersede": supersede, "open": openOnly, "create": makeNew,
		"open if": openIf, "overwrite": overwrite, "overwrite if": overwriteIf,
	} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			f.make(t, "a", vfs.CreateArgs{Kind: vfs.CreateDir})
			hold, removed := f.Faults.Hold(vfs.OpOpen), make(chan error, 1)
			go func() {
				<-hold.Reached()
				_, err := f.Mem.Rmdir(t.Context(), f.Mem.Admin(), vfs.Target{H: f.Mem.Store.Root}, []byte("a"))
				removed <- err
				hold.Release()
			}()
			status, _ := f.create(t, createMessage{Name: `a\b`, DesiredAccess: readData | writeData, CreateDisposition: d}, true)
			if err := <-removed; err != nil {
				t.Fatalf("the removal of the directory: %v", err)
			}
			if status != statusObjectPathNotFound {
				t.Errorf("the CREATE is answered %#x, want %#x", uint32(status), uint32(statusObjectPathNotFound))
			}
		})
	}
	t.Run("its share", func(t *testing.T) {
		f := newOpened(t, 0)
		f.make(t, "a", vfs.CreateArgs{Kind: vfs.CreateDir})
		removed := f.removesShareAt(t, vfs.OpOpen)
		status, _ := f.create(t, createMessage{Name: `a\b`, CreateDisposition: openIf}, true)
		<-removed
		if status != statusNetworkNameDeleted {
			t.Errorf("a CREATE as its share is removed is answered %#x, want %#x", uint32(status), uint32(statusNetworkNameDeleted))
		}
	})
	t.Run("the root", func(t *testing.T) {
		f := newOpened(t, 0)
		f.Faults.Fail(vfs.OpOpen, vfs.ErrStale)
		if status, _ := f.create(t, createMessage{Name: "b", CreateDisposition: openIf}, true); status != statusNetworkNameDeleted {
			t.Errorf("a CREATE in a stale root is answered %#x, want %#x", uint32(status), uint32(statusNetworkNameDeleted))
		}
	})
}

// An open the FileId table refuses for any cause but its tree's end is not
// closed: the Open was the CREATE's one call.
func TestCreateWhoseOpenHasNoFileID(t *testing.T) {
	f := newOpened(t, 0)
	f.calls.farOpen = true
	if status, _ := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly}, true); status == 0 {
		t.Error("a CREATE whose open has no FileId is answered success")
	}
	for _, m := range f.Rec.Calls() {
		if m.Op == vfs.OpClose {
			t.Error("the open is closed, a second call that changes state")
		}
	}
	if f.state.Current != nil {
		t.Errorf("the chain's current open is %+v, want none", f.state.Current)
	}
}

// A read-only share opens a file for what reads it and refuses every CREATE
// that would write.
func TestCreateOnAReadOnlyShare(t *testing.T) {
	const statusMediaWriteProtected core.Status = 0xC00000A2
	const writeDAC = 0x40000
	const readRow = 0x1200a9 // RFC 19 §3.2's read row: the file's data, EAs, attributes and descriptor, execute and SYNCHRONIZE
	f := newOpened(t, 0)
	f.Mem.ReadOnly(t, f.Mem.Store.Share.ID)
	for _, c := range []struct {
		name   string
		access uint32
		d      uint32
		want   core.Status
	}{
		{"file.txt", maximumAllowed, openOnly, 0},
		{"file.txt", readData, openOnly, 0},
		{"file.txt", writeData, openOnly, statusMediaWriteProtected},
		{"file.txt", deleteFile, openOnly, statusMediaWriteProtected},
		{"file.txt", writeDAC, openOnly, statusMediaWriteProtected},
		{"file.txt", readData, overwrite, statusMediaWriteProtected},
		{"file.txt", readData, supersede, statusMediaWriteProtected},
		{"new", readData, openOnly, statusObjectNameNotFound},
		{"new", readData, overwrite, statusMediaWriteProtected},
		{"new", readData, supersede, statusMediaWriteProtected},
		{"new", readData, makeNew, statusMediaWriteProtected},
		{"new", readData, openIf, statusMediaWriteProtected},
	} {
		status, res := f.create(t, createMessage{Name: c.name, DesiredAccess: c.access, CreateDisposition: c.d, Contexts: []createContext{{Name: []byte("MxAc")}}}, true)
		if status != c.want {
			t.Errorf("%s asking %#x with disposition %d is answered %#x, want %#x", c.name, c.access, c.d, uint32(status), uint32(c.want))
		}
		if status == 0 && res.Contexts[0].MaximalAccess.MaximalAccess&^readRow != 0 {
			t.Errorf("%s asking %#x answers the maximal access %#x, more than what reads", c.name, c.access, res.Contexts[0].MaximalAccess.MaximalAccess)
		}
	}
}

// A file with no ACL is opened as its mode, its owner and its directory say:
// the group's bits bind a member, and the directory alone decides DELETE, for
// the file's owner too. MxAc offers DELETE exactly where an open asking it is
// granted it.
func TestCreateIsJudgedByModeOwnerAndParent(t *testing.T) {
	f := newOpened(t, 0)
	team, alice := f.Mem.AddGroup(t, "team", 2000), f.Mem.AddUser(t, "alice", 1000)
	f.Mem.AddMember(t, team, alice)
	for _, c := range []struct {
		dir           string
		dirMode, mode uint32
		owner         vfs.Principal
	}{
		{"team", 0o775, 0o664, f.Mem.Store.Admin.Principal},
		{"own", 0o755, 0o644, alice},
		{"other", 0o755, 0o644, f.Mem.Store.Admin.Principal},
	} {
		dir := f.make(t, c.dir, vfs.CreateArgs{Kind: vfs.CreateDir})
		file, err := f.Mem.Create(t.Context(), f.Mem.Admin(), dir, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular})
		if err != nil {
			t.Fatal(err)
		}
		for _, set := range []struct {
			h vfs.Handle
			a vfs.Attrs
		}{
			{dir, vfs.Attrs{}.WithGroup(team).WithMode(c.dirMode)},
			{file.Handle, vfs.Attrs{}.WithOwner(c.owner).WithGroup(team).WithMode(c.mode)},
		} {
			if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: set.h}, vfs.AttrChange{Attrs: set.a}); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.call.Identity.Evidence.Principal = alice
	f.connectClient(t)

	for _, c := range []struct {
		name          string
		write, delete bool
	}{
		{`team\f`, true, true},
		{`own\f`, true, false},
		{`other\f`, false, false},
	} {
		status, res := f.create(t, createMessage{Name: c.name, CreateDisposition: openOnly, Contexts: []createContext{{Name: []byte("MxAc")}}}, true)
		if status != 0 || len(res.Contexts) != 1 {
			t.Fatalf("an open of %s with MxAc: %#x, %+v", c.name, uint32(status), res.Contexts)
		}
		most := res.Contexts[0].MaximalAccess.MaximalAccess
		for _, r := range []struct {
			name    string
			access  uint32
			granted bool
		}{{"write", writeData, c.write}, {"delete", deleteFile, c.delete}} {
			if offered := most&r.access != 0; offered != r.granted {
				t.Errorf("MxAc of %s is %#x, offers %s: %t, want %t", c.name, most, r.name, offered, r.granted)
			}
			want := statusAccessDenied
			if r.granted {
				want = 0
			}
			if status, _ := f.create(t, createMessage{Name: c.name, CreateDisposition: openOnly, DesiredAccess: r.access}, true); status != want {
				t.Errorf("an open of %s for %s is answered %#x, want %#x", c.name, r.name, uint32(status), uint32(want))
			}
		}
	}
}

// The share's export policy is judged at the TREE_CONNECT, and again on each
// request of a tree already connected: one it no longer admits is refused.
func TestTheSharesPolicyBindsEveryRequest(t *testing.T) {
	for name, p := range map[string]memory.Policy{
		"a stronger proof": {MinProof: "ticket"},
		"other clients":    {Clients: []netip.Prefix{netip.MustParsePrefix("10.9.0.0/16")}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			f.call.Identity.Proof = vfs.ProofSecret
			open := createMessage{Name: "file.txt", CreateDisposition: openOnly}
			if status, _ := f.create(t, open, true); status != 0 {
				t.Fatalf("an open before the policy changes is answered %#x, want success", uint32(status))
			}
			f.Mem.Admit(t, f.Mem.Store.Share.ID, p)
			if status, _ := f.create(t, open, true); status != statusAccessDenied {
				t.Errorf("an open on the tree once the policy refuses it is answered %#x, want %#x", uint32(status), uint32(statusAccessDenied))
			}
			s := f.trees.state(protocol.SessionAuthenticated, sealed())
			if rep, _ := f.run(t, s, f.call, connect(t, f.share())); rep.Status != statusAccessDenied {
				t.Errorf("a TREE_CONNECT the policy refuses is answered %#x, want %#x", uint32(rep.Status), uint32(statusAccessDenied))
			}
		})
	}
}

// A session acts on a share as the principal its squash leaves: on an
// all-squash one every caller's new file is the anonymous principal's, on a
// root-squash one only root's is. Root reads another user's private file, with
// backup intent, only where nothing squashes it.
func TestCreateActsAsTheSquashedCaller(t *testing.T) {
	for _, c := range []struct {
		name            string
		root            bool // the caller is root, not alice
		rootSquash, all bool
		squashed        bool
		private         core.Status
	}{
		{"alice, no squash", false, false, false, false, statusAccessDenied},
		{"alice, root squash", false, true, false, false, statusAccessDenied},
		{"alice, all squash", false, false, true, true, statusAccessDenied},
		{"root, no squash", true, false, false, false, 0},
		{"root, root squash", true, true, false, true, statusAccessDenied},
		{"root, all squash", true, false, true, true, statusAccessDenied},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOpened(t, 0)
			f.Mem.SquashRoot(t, f.Mem.Store.Share.ID, c.rootSquash)
			if c.all {
				f.Mem.SquashAll(t, f.Mem.Store.Share.ID)
			}
			want := vfs.RootPrincipal
			if !c.root {
				want = f.Mem.AddUser(t, "alice", 1000)
			}
			f.call.Identity.Evidence.Principal = want
			f.connectClient(t)
			if c.squashed {
				want = f.Mem.Anonymous(t)
			}
			if status, _ := f.create(t, createMessage{Name: "new", CreateDisposition: makeNew}, true); status != 0 {
				t.Fatalf("a create is answered %#x, want success", uint32(status))
			}
			if file, _ := f.stat(t, "new"); file.Owner != want {
				t.Errorf("the new file's owner is %v, want %v", file.Owner, want)
			}
			// newOpened makes file.txt the administrator's own, mode 0600.
			if status, _ := f.create(t, createMessage{Name: "file.txt", CreateDisposition: openOnly, CreateOptions: backupIntent, DesiredAccess: readData}, true); status != c.private {
				t.Errorf("a read of another user's private file is answered %#x, want %#x", uint32(status), uint32(c.private))
			}
		})
	}
}

// A descriptor that cannot be stored, as the captured one's owner is nobody
// here, says nothing of a file that is there: each disposition that opens one does
// to it what it does with no descriptor. It is the answer where the CREATE would
// have made the file, and none is made, and FILE_CREATE's answer always, a file
// that is there included. Catches an open of a file refused for a descriptor it
// ignores, one that empties the file it should only open, and a file made
// without its descriptor.
func TestCreateWithADescriptorThatCannotBeStored(t *testing.T) {
	const superseded, wasOpened, overwritten, content = 0, 1, 3, 5
	for d, c := range map[uint32]struct {
		there, missing core.Status
		due            bool
		action         uint32
		left           int64
	}{
		openOnly:    {0, statusObjectNameNotFound, true, wasOpened, content},
		openIf:      {0, statusInvalidOwner, true, wasOpened, content},
		makeNew:     {statusInvalidOwner, statusInvalidOwner, false, 0, content},
		overwrite:   {0, statusObjectNameNotFound, true, overwritten, 0},
		overwriteIf: {0, statusInvalidOwner, true, overwritten, 0},
		supersede:   {0, statusInvalidOwner, true, superseded, 0},
	} {
		t.Run(fmt.Sprint(d), func(t *testing.T) {
			f := newOpened(t, 0)
			h := f.make(t, "there", vfs.CreateArgs{Kind: vfs.CreateRegular})
			if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(content)}); err != nil {
				t.Fatal(err)
			}
			status, res := f.describes(t, createMessage{Name: "there", CreateDisposition: d}, capturedDescriptor, c.due)
			if status != c.there || res.CreateAction != c.action {
				t.Errorf("on a file that is there: %#x, action %d; want %#x, %d", uint32(status), res.CreateAction, uint32(c.there), c.action)
			}
			if file, _ := f.stat(t, "there"); file.Size != c.left {
				t.Errorf("the file has %d bytes after it, want %d", file.Size, c.left)
			}
			if status, _ := f.describes(t, createMessage{Name: "missing", CreateDisposition: d}, capturedDescriptor, c.due); status != c.missing {
				t.Errorf("on no file: %#x, want %#x", uint32(status), uint32(c.missing))
			}
			if _, ok := f.stat(t, "missing"); ok {
				t.Error("a file is made without its descriptor")
			}
		})
	}
}

// What stops the open of a file that is there is the answer, not the refusal of
// the descriptor sent with it, which is one only where there is no file. Catches a
// client told of a bad owner where a symlink is to be followed or access is
// denied.
func TestAStoppedOpenIsNotAnsweredForItsDescriptor(t *testing.T) {
	f := newOpened(t, 0)
	f.make(t, "link", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("file.txt")})
	f.actsAs(t, f.Mem.AddUser(t, "alice", 1000))
	for _, c := range []struct {
		name string
		want core.Status
	}{
		{"link", statusStoppedOnSymlink},
		{"file.txt", statusAccessDenied}, // newOpened makes it the administrator's own, mode 0600
	} {
		m := createMessage{Name: c.name, CreateDisposition: openIf, DesiredAccess: readData}
		if status, _ := f.describes(t, m, capturedDescriptor, true); status != c.want {
			t.Errorf("%s: answered %#x, want %#x", c.name, uint32(status), uint32(c.want))
		}
	}
}

// FILE_DIRECTORY_FILE makes and opens directories alone, and takes no
// disposition that replaces a file's data.
func TestCreateDirectories(t *testing.T) {
	const made, opened = 2, 1
	for d, c := range map[uint32]struct {
		missing, there core.Status
		due            bool
	}{
		openOnly:    {statusObjectNameNotFound, 0, true},
		makeNew:     {0, statusNameCollision, true},
		openIf:      {0, 0, true},
		supersede:   {statusInvalidParameter, statusInvalidParameter, false},
		overwrite:   {statusInvalidParameter, statusInvalidParameter, false},
		overwriteIf: {statusInvalidParameter, statusInvalidParameter, false},
	} {
		t.Run(fmt.Sprint(d), func(t *testing.T) {
			f := newOpened(t, 0)
			f.make(t, "there", vfs.CreateArgs{Kind: vfs.CreateDir})
			for name, want := range map[string]core.Status{"missing": c.missing, "there": c.there} {
				status, res := f.create(t, createMessage{Name: name, CreateDisposition: d, CreateOptions: directoryFile}, c.due)
				if status != want {
					t.Errorf("a directory %s under disposition %d is answered %#x, want %#x", name, d, uint32(status), uint32(want))
				}
				action := uint32(opened)
				if name == "missing" {
					action = made
				}
				if status == 0 && (res.CreateAction != action || res.FileAttributes != directoryBit) {
					t.Errorf("a directory %s under disposition %d: action %d, attributes %#x; want %d, %#x", name, d, res.CreateAction, res.FileAttributes, action, uint32(directoryBit))
				}
				if file, ok := f.stat(t, name); ok != (name == "there" || want == 0) || ok && !file.IsDir() {
					t.Errorf("after disposition %d, %s is there: %t, a directory: %t", d, name, ok, file.IsDir())
				}
			}
		})
	}
}

// A name NFS gave a character SMB cannot carry opens by its private-use
// spelling, and a new file so named is stored with the character on a posix share
// and as sent on a windows one. Catches a CREATE that asks the service for the
// name as sent, and one that spells a windows share's names as a posix share's.
func TestCreateOpensAMappedName(t *testing.T) {
	for _, share := range []struct {
		name   string
		newMem func(*testing.T) *memory.Service
		stored string
	}{{"posix", memory.New, "x?"}, {"windows", memory.NewCaseInsensitive, "x\uf025"}} {
		t.Run(share.name, func(t *testing.T) {
			f := newOpenedOver(t, 0, share.newMem)
			h := f.make(t, "a*b", vfs.CreateArgs{Kind: vfs.CreateRegular})
			if status, _ := f.create(t, createMessage{Name: "a\uf021b", CreateDisposition: openOnly}, true); status != 0 {
				t.Fatalf("a file named a*b, opened by its private-use spelling, is answered %#x, want 0", uint32(status))
			}
			if got := f.state.Current.Ref.Handle; !bytes.Equal(got, h) {
				t.Errorf("the open is of file %x, want a*b, %x", got, h)
			}

			if status, _ := f.create(t, createMessage{Name: "x\uf025", CreateDisposition: makeNew}, true); status != 0 {
				t.Fatalf("a create of x and U+F025 is answered %#x, want 0", uint32(status))
			}
			if e, err := f.Mem.LookupEntry(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte(share.stored), 0); err != nil || string(e.Name) != share.stored {
				t.Errorf("NFS sees the new file as %q, %v; want %q", e.Name, err, share.stored)
			}
		})
	}
}

// A CREATE that may make no file opens one whose name a new file may not take,
// and a stream is asked by its own name.
func TestCreateNamesNewFilesAlone(t *testing.T) {
	f := newOpened(t, 0)
	f.make(t, "CON", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for d, want := range map[uint32]core.Status{openOnly: 0, overwrite: 0, openIf: statusObjectNameInvalid, overwriteIf: statusObjectNameInvalid} {
		if got, _ := f.create(t, createMessage{Name: "CON", CreateDisposition: d}, want == 0); got != want {
			t.Errorf("a file named CON under disposition %d is answered %#x, want %#x", d, uint32(got), uint32(want))
		}
	}
	// DELETE of a stream without delete on close reaches the service.
	f.create(t, createMessage{Name: "file.txt:s", DesiredAccess: deleteFile, CreateDisposition: openOnly}, true)
	if got := f.calls.opens[0]; string(got.Name) != "file.txt" || string(got.Stream) != "s" {
		t.Errorf("file.txt:s asks the file %q and the stream %q, want file.txt and s", got.Name, got.Stream)
	}
}

// The read-only attribute refuses what writes a file's data and leaves it out
// of what MAXIMUM_ALLOWED grants and MxAc offers.
func TestCreateOfAReadOnlyFile(t *testing.T) {
	const appendData = 0x4
	f := newOpened(t, 0)
	if status, _ := f.create(t, createMessage{Name: "r", CreateDisposition: makeNew, FileAttributes: readOnlyBit, DesiredAccess: writeData}, true); status != 0 {
		t.Fatalf("a create of a read-only file, written through its own open, is answered %#x", uint32(status))
	}
	for _, c := range []struct {
		access, d uint32
		want      core.Status
	}{
		{readData, openOnly, 0},
		{writeData, openOnly, statusAccessDenied},
		{appendData, openOnly, statusAccessDenied},
		{readData, overwrite, statusAccessDenied},
		{readData, overwriteIf, statusAccessDenied},
		{readData, supersede, statusAccessDenied},
		{maximumAllowed, openOnly, 0},
	} {
		status, res := f.create(t, createMessage{Name: "r", DesiredAccess: c.access, FileAttributes: readOnlyBit, CreateDisposition: c.d, Contexts: []createContext{{Name: []byte("MxAc")}}}, true)
		if status != c.want {
			t.Errorf("a read-only file asked %#x under disposition %d is answered %#x, want %#x", c.access, c.d, uint32(status), uint32(c.want))
		}
		if status != 0 {
			continue
		}
		most, granted := res.Contexts[0].MaximalAccess.MaximalAccess, uint32(f.state.Current.Access)
		if (most|granted)&(writeData|appendData) != 0 || most&readData == 0 {
			t.Errorf("a read-only file asked %#x: MxAc %#x, granted %#x; want what reads and no write", c.access, most, granted)
		}
	}
}

// A new file's group is its maker's, and in a setgid directory the
// directory's: the CREATE names none.
func TestCreateGroup(t *testing.T) {
	f := newOpened(t, 0)
	team := f.Mem.AddGroup(t, "team", 2000)
	groups := map[string]vfs.Principal{}
	for name, mode := range map[string]uint32{"plain": 0o777, "setgid": 0o2777} {
		dir := f.make(t, name, vfs.CreateArgs{Kind: vfs.CreateDir})
		if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: dir}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithGroup(team).WithMode(mode)}); err != nil {
			t.Fatal(err)
		}
		if status, _ := f.create(t, createMessage{Name: name + `\f`, CreateDisposition: makeNew}, true); status != 0 {
			t.Fatalf("a create in the %s directory is answered %#x", name, uint32(status))
		}
		_, file, err := f.Mem.Lookup(t.Context(), f.Mem.Admin(), dir, []byte("f"))
		if err != nil {
			t.Fatal(err)
		}
		groups[name] = file.Group
	}
	own, _ := f.stat(t, "file.txt") // made by the same caller in the root
	if groups["plain"] != own.Group || groups["plain"] == team || groups["setgid"] != team {
		t.Errorf("the new files' groups are %v, want the caller's %v and the setgid directory's %v", groups, own.Group, team)
	}
}

// Refused extended attributes make no file, each fault under its own status,
// and served ones are read back as sent.
func TestCreateStoresExtendedAttributes(t *testing.T) {
	const statusEaTooLarge core.Status = 0xC0000050
	f := newOpened(t, 0)
	ea := func(name string, size int) createEA { return createEA{Name: []byte(name), Value: make([]byte, size)} }
	var many []createEA
	for i := range 40 {
		many = append(many, ea(fmt.Sprintf("E%d", i), 60_000))
	}
	h := &Handlers{VFS: f.Mem}
	for _, c := range []struct {
		name string
		eas  []createEA
		want core.Status
	}{
		{"a name no attribute may have", []createEA{ea("a", 1), ea("a*b", 1)}, statusInvalidEaName},
		{"values too large together", many, statusEaTooLarge},
	} {
		a := createRequest{createMessage: createMessage{Name: "f", DesiredAccess: readAttributes, CreateDisposition: makeNew}, Asked: createContexts{EAs: c.eas}}
		_, err := h.create(t.Context(), &core.Request{Call: f.call, State: f.state}, a)
		if got := statusOf(err); got != c.want {
			t.Errorf("%s: %v is answered %#x, want %#x", c.name, err, uint32(got), uint32(c.want))
		}
		if _, ok := f.stat(t, "f"); ok {
			t.Errorf("%s: the refused create made its file", c.name)
		}
	}
	if status, _ := f.create(t, createMessage{Name: "f", CreateDisposition: makeNew, Contexts: []createContext{{Name: []byte("ExtA"), Data: capturedEAs}}}, true); status != 0 {
		t.Fatalf("a CREATE with ExtA is answered %#x", uint32(status))
	}
	hf, _, err := f.Mem.Lookup(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte("f"))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := f.Mem.Xattrs(t.Context(), f.Mem.Admin(), hf)
	got := map[string]string{}
	for _, x := range stored {
		got[string(x.Name)] = string(x.Value)
	}
	if want := map[string]string{"EAONE": "VALUE1", "SECONDEA": "ValueTwo"}; err != nil || !maps.Equal(got, want) {
		t.Errorf("the new file's attributes are %q, %v; want %q", got, err, want)
	}
	for _, how := range []uint32{openOnly, openIf} { // of the file that is there, which set none
		a := createRequest{createMessage: createMessage{Name: "f", DesiredAccess: readAttributes, CreateDisposition: how}, Asked: createContexts{EAs: []createEA{ea("a*b", 1)}}}
		if _, err := h.create(t.Context(), &core.Request{Call: f.call, State: f.state}, a); statusOf(err) != statusInvalidEaName {
			t.Errorf("disposition %d with a name no attribute may have: %v is answered %#x, want %#x", how, err, uint32(statusOf(err)), uint32(statusInvalidEaName))
		}
	}
	if status, _ := f.create(t, createMessage{Name: "g", CreateDisposition: makeNew, CreateOptions: noEAKnowledge}, true); status != 0 {
		t.Errorf("FILE_NO_EA_KNOWLEDGE with no attributes is answered %#x, want success", uint32(status))
	}
}

// QFid tells two files of a share by their number and one share's files from
// another's by the serial.
func TestCreateDiskIDs(t *testing.T) {
	f := newOpened(t, 0)
	f.make(t, "b", vfs.CreateArgs{Kind: vfs.CreateRegular})
	ask := func(name string) diskIDReply {
		t.Helper()
		status, res := f.create(t, createMessage{Name: name, CreateDisposition: openIf, CreateOptions: backupIntent, Contexts: []createContext{{Name: []byte("QFid")}}}, true)
		if status != 0 || len(res.Contexts) != 1 {
			t.Fatalf("a CREATE of %q with QFid: %#x, %+v", name, uint32(status), res.Contexts)
		}
		return res.Contexts[0].DiskID
	}
	a, b := ask("file.txt"), ask("b")
	f.Mem.AddShare(t, "two", "/two")
	rep, _ := f.run(t, f.state, f.call, connect(t, `\\nas\two`))
	connected(t, rep, f.state)
	other := ask("c")
	if a.VolumeID != b.VolumeID || a.DiskFileID == b.DiskFileID || other.VolumeID == a.VolumeID {
		t.Errorf("QFid of two files of a share is %+v and %+v, of another share's %+v; want one serial with two numbers, and another serial", a, b, other)
	}
}

// AlSi is a hint: the file keeps its size, and the reply gives the file's own
// allocation.
func TestCreateAllocationHint(t *testing.T) {
	f := newOpened(t, 0)
	h := f.make(t, "full", vfs.CreateArgs{Kind: vfs.CreateRegular})
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(5000)}); err != nil {
		t.Fatal(err)
	}
	file, _ := f.stat(t, "full")
	want := translate.SMBFileInfo(file).AllocationSize
	for _, hint := range []uint64{1, 1 << 20} {
		status, res := f.create(t, createMessage{Name: "full", DesiredAccess: writeData, CreateDisposition: openOnly, Contexts: []createContext{{Name: []byte("AlSi"), AllocationSize: allocationSize{hint}}}}, true)
		if status != 0 || res.EndOfFile != 5000 || res.AllocationSize != want {
			t.Errorf("AlSi %d on a file of 5000 bytes: %#x, end %d, allocated %d; want success, 5000, %d", hint, uint32(status), res.EndOfFile, res.AllocationSize, want)
		}
	}
}

// RFC 22 §16.4's open rows, from the request's fields to the call and the Open
// they make to the reply and the entry, against testdata/create-open.golden, so
// a change to the mapping shows in review as a change to that file.
func TestCreateOpenRowsGolden(t *testing.T) {
	const golden = "testdata/create-open.golden"
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	f := newOpened(t, 0)
	f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	var got strings.Builder
	for line := range strings.Lines(string(want)) {
		if strings.HasPrefix(line, "#") {
			got.WriteString(line)
			continue
		}
		var access, share, options uint32
		if _, err := fmt.Sscanf(line, "%x %x %x", &access, &share, &options); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		status, _ := f.send(t, createMessage{Name: "f", DesiredAccess: access, ShareAccess: share, CreateOptions: options, CreateDisposition: openOnly}, true, adaptertest.Expect{})
		asked := f.calls.opens[0]
		via := "none"
		if bytes.Equal(asked.Dir, f.Mem.Store.Root) && asked.H == nil {
			via = "root/" + string(asked.Name)
		}
		fmt.Fprintf(&got, "%08x %x %06x -> %08x %05x %t %t %s %v -> %08x", access, share, options, uint32(asked.Access), uint32(asked.Deny), asked.Backup, asked.DeleteOnClose, via, f.calls.caps, uint32(status))
		if status == 0 {
			fmt.Fprintf(&got, " %08x", uint32(f.state.Current.Access))
			if _, err := f.Mem.Close(t.Context(), f.call, f.state.Current.Ref, vfs.Seqs{}); err != nil {
				t.Fatal(err)
			}
			if _, ok := f.stat(t, "f"); !ok {
				f.make(t, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
			}
		}
		got.WriteString("\n")
	}
	if got.String() != string(want) {
		t.Errorf("the open rows are\n%s\nwant %s\n%s", got.String(), golden, want)
	}
}
