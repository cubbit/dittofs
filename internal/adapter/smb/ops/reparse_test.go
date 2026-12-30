package ops

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	getReparsePoint, setReparsePoint, deleteReparsePoint = 0x000900A8, 0x000900A4, 0x000900AC

	statusBufferOverflow       core.Status = 0x80000005
	statusBufferTooSmall       core.Status = 0xC0000023
	statusNotAReparsePoint     core.Status = 0xC0000275
	statusIOReparseDataInvalid core.Status = 0xC0000278

	ioctlOutput = wire.HeaderLen + 48 // where an IOCTL response's output lies
)

// noData is the ERROR response's body with no error data (MS-SMB2 2.2.2).
var noData = []byte{9, 0, 0, 0, 0, 0, 0, 0, 0}

// needed8 is the ERROR response's body on 3.1.1 that says 8 bytes are needed:
// one SMB2 ERROR Context, of ErrorId 0 (MS-SMB2 2.2.2.1, 2.2.2.2).
var needed8 = []byte{9, 0, 1, 0, 12, 0, 0, 0, 4, 0, 0, 0, 0, 0, 0, 0, 8, 0, 0, 0}

// units is s as UTF-16LE.
func units(s string) (b []byte) {
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

// linkData is the Symbolic Link Reparse Data Buffer of MS-FSCC 2.1.2.4 for
// target, its reserved field holding unparsed.
func linkData(target string, relative bool, unparsed int) []byte {
	name, flags := units(target), uint32(0)
	if relative {
		flags = 1
	}
	b := []byte{0x0C, 0, 0, 0xA0}
	for _, v := range []int{12 + 2*len(name), unparsed, 0, len(name), len(name), len(name)} {
		b = binary.LittleEndian.AppendUint16(b, uint16(v))
	}
	return slices.Concat(binary.LittleEndian.AppendUint32(b, flags), name, name)
}

// link makes a symbolic link to target as an NFS client does, under dir.
func (f *opened) link(t *testing.T, dir vfs.Handle, name, target string) {
	t.Helper()
	if _, err := f.Mem.Create(t.Context(), f.Mem.Admin(), dir, []byte(name), vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte(target)}); err != nil {
		t.Fatal(err)
	}
}

// openLink opens name itself, a link not followed, and answers its FileId.
func (f *opened) openLink(t *testing.T, name string) wire.FileID {
	t.Helper()
	f.state.Current = nil
	status, res := f.create(t, createMessage{Name: name, CreateOptions: reparsePoint, CreateDisposition: openOnly}, true)
	if status != 0 {
		t.Fatalf("a CREATE of %q itself is answered %#x", name, uint32(status))
	}
	return wire.FileID{Persistent: res.FileIDPersistent, Volatile: res.FileIDVolatile}
}

// ioctl sends msg on the fixture's tree and answers its status and what follows
// the header.
func (f *opened) ioctl(t *testing.T, msg []byte) (core.Status, []byte) {
	t.Helper()
	f.state.Current = nil
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: msg, Version: 0x0311, Call: f.call, State: f.state})
	return rep.Status, rep.Msg[wire.HeaderLen:]
}

// A link's target is answered with backslashes, each component spelled as SMB
// spells a name, and its flag says where it starts; one with a component SMB
// hides, or longer than any shown, is refused.
func TestGetReparsePoint(t *testing.T) {
	f := newOpened(t, 0)
	longest := strings.Repeat("a", translate.MaxTarget)
	for name, c := range map[string]struct {
		target, shown string
		relative      bool
		want          core.Status
	}{
		"up":       {"../a/b", `..\a\b`, true, 0},
		"absolute": {"/srv/x", `\srv\x`, false, 0},
		"reserved": {"a:b/c*", "a\uf022b\\c\uf021", true, 0},
		"longest":  {longest, longest, true, 0},
		"legacy":   {"a/\xe9/b", "", true, statusIOReparseDataInvalid},
		"longer":   {longest + "a", "", true, statusIOReparseDataInvalid},
	} {
		f.link(t, f.Mem.Store.Root, name, c.target)
		msg := ioctlMessage(getReparsePoint, f.openLink(t, name), nil)
		binary.LittleEndian.PutUint32(msg[maxOutput:], 2*oneCredit) // the longest passes one credit's bytes
		binary.LittleEndian.PutUint16(msg[creditCharge:], 2)
		status, body := f.ioctl(t, msg)
		got, want := body, noData
		if c.want == 0 {
			got, want = body[ioctlOutput-wire.HeaderLen:], linkData(c.shown, c.relative, 0)
		}
		if status != c.want || !bytes.Equal(got, want) {
			t.Errorf("the link to %.20q is answered %#x, %.80x; want %#x, %.80x", c.target, uint32(status), got, uint32(c.want), want)
		}
	}
}

// A buffer under the reparse header is refused and told the header's size, one that holds the header and
// not the whole is filled and says so, and a file that is no link is told so
// whatever its buffer.
func TestGetReparsePointSizes(t *testing.T) {
	f := newOpened(t, 0)
	f.link(t, f.Mem.Store.Root, "link", "../a/b")
	f.make(t, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
	whole := linkData(`..\a\b`, true, 0)
	for _, c := range []struct {
		name string
		room int
		want core.Status
	}{
		{"link", 0, statusBufferTooSmall},
		{"link", 7, statusBufferTooSmall},
		{"link", 8, statusBufferOverflow},
		{"link", len(whole) - 1, statusBufferOverflow},
		{"link", len(whole), 0},
		{"file.txt", 0, statusNotAReparsePoint},
		{"file.txt", len(whole), statusNotAReparsePoint},
		{"dir", len(whole), statusNotAReparsePoint},
	} {
		msg := ioctlMessage(getReparsePoint, f.openLink(t, c.name), nil)
		binary.LittleEndian.PutUint32(msg[maxOutput:], uint32(c.room))
		status, body := f.ioctl(t, msg)
		if status != c.want {
			t.Errorf("%s asked with %d bytes of room is answered %#x, want %#x", c.name, c.room, uint32(status), uint32(c.want))
			continue
		}
		if status != 0 && status != statusBufferOverflow {
			want := noData
			if status == statusBufferTooSmall {
				want = needed8
			}
			if !bytes.Equal(body, want) {
				t.Errorf("%s asked with %d bytes of room is answered the body %x, want %x", c.name, c.room, body, want)
			}
			continue
		}
		if out := body[ioctlOutput-wire.HeaderLen:]; !bytes.Equal(out, whole[:c.room]) || body[0] != 49 || int(binary.LittleEndian.Uint32(body[36:])) != c.room {
			t.Errorf("%s asked with %d bytes of room is answered %x, want an IOCTL response of %x", c.name, c.room, body, whole[:c.room])
		}
	}
}

// No request makes a file a reparse point, nor a link a file: each is refused
// with no call made.
func TestSetAndDeleteReparsePoint(t *testing.T) {
	f := newOpened(t, 0)
	f.link(t, f.Mem.Store.Root, "link", "../a/b")
	for _, code := range []uint32{setReparsePoint, deleteReparsePoint} {
		for _, name := range []string{"file.txt", "link"} {
			id := f.openLink(t, name)
			before, _ := f.stat(t, name)
			status, _ := f.ioctl(t, ioctlMessage(code, id, linkData("x", true, 0)))
			if made := f.Rec.Calls(); status != statusNotSupported || len(made) != 0 {
				t.Errorf("control code %#x on %s is answered %#x after the calls %v, want %#x after none", code, name, uint32(status), made, uint32(statusNotSupported))
			}
			if after, ok := f.stat(t, name); !ok || after.Type != before.Type || after.Number != before.Number || !bytes.Equal(after.Target, before.Target) {
				t.Errorf("control code %#x leaves %s as %+v, want %+v", code, name, after, before)
			}
		}
	}
}

// A CREATE that a link stops, the last of its path or one before it, is
// answered the link and how much of the path comes after it, and makes no open.
// A link whose target cannot be shown is refused for that.
func TestCreateStoppedOnASymlink(t *testing.T) {
	f := newOpened(t, 0)
	dir := f.make(t, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
	longest := strings.Repeat("a", translate.MaxTarget)
	f.link(t, f.Mem.Store.Root, "up", "../a/b")
	f.link(t, f.Mem.Store.Root, "longest", longest)
	f.link(t, f.Mem.Store.Root, "legacy", "a/\xe9")
	f.link(t, dir, "srv", "/srv/c:")
	for _, c := range []struct {
		path, shown string
		relative    bool
		options     uint32
		rest        string // the path after the link
	}{
		{"up", `..\a\b`, true, 0, ""},
		{"up::$DATA", `..\a\b`, true, 0, "::$DATA"},
		{`up\é😀\y`, `..\a\b`, true, reparsePoint, `\é😀\y`},
		{`dir\srv`, "\\srv\\c\uf022", false, 0, ""},
		{`dir\srv\x:s`, "\\srv\\c\uf022", false, 0, `\x:s`},
		{"longest", longest, true, 0, ""},
		{"legacy", "", true, 0, ""},
		{`legacy\x`, "", true, 0, ""},
	} {
		for _, dialect := range []core.Version{0x0302, 0x0311} {
			f.state.Current = nil
			out := &resources.Buf{B: command(uint16(wire.CommandCreate))}
			m := createMessage{Name: c.path, DesiredAccess: readAttributes, ShareAccess: shareAll, CreateDisposition: openOnly, CreateOptions: c.options}
			if err := m.EncodeWire(dialect, out); err != nil {
				t.Fatal(err)
			}
			var due adaptertest.Expect
			if !strings.Contains(strings.TrimPrefix(c.path, `dir\`), `\`) {
				due.Call = vfs.OpOpen
			}
			rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: out.B, Version: dialect, Call: f.call, State: f.state, Expect: due})
			status, want := statusStoppedOnSymlink, noData
			if c.shown == "" {
				status = statusIOReparseDataInvalid
			} else {
				link := linkData(c.shown, c.relative, len(units(c.rest)))
				data := binary.LittleEndian.AppendUint32(nil, uint32(4+len(link))) // SymLinkLength
				data = slices.Concat(data, []byte{0x53, 0x59, 0x4D, 0x4C}, link)
				contexts := byte(0)
				if dialect == 0x0311 { // one SMB2 ERROR Context, of ErrorId 0
					contexts = 1
					data = append(binary.LittleEndian.AppendUint64(nil, uint64(len(data))), data...)
				}
				want = append(binary.LittleEndian.AppendUint32([]byte{9, 0, contexts, 0}, uint32(len(data))), data...)
			}
			if got := rep.Msg[wire.HeaderLen:]; rep.Status != status || !bytes.Equal(got, want) {
				t.Errorf("%#x: a CREATE of %q is answered %#x,\n%.120x\nwant %#x,\n%.120x", dialect, c.path, uint32(rep.Status), got, uint32(status), want)
			}
			if f.state.Current != nil {
				t.Errorf("%#x: a CREATE of %q leaves the open %+v", dialect, c.path, f.state.Current)
			}
		}
	}
}

// FuzzGetReparsePoint: whatever target a link has and whatever a request says
// after its FileId, it is answered within the room it gives, and a whole answer
// holds one name twice, which spells the stored target back.
func FuzzGetReparsePoint(f *testing.F) {
	request := ioctlMessage(getReparsePoint, wire.FileID{}, nil)[inputOffset:]
	for _, target := range []string{"../a/b", "/srv/x", "a:b/c*", "a/\xe9", "/", "a//.", "a\uf022", "a\x00"} {
		f.Add([]byte(target), request)
		f.Add([]byte(target), request[:len(request)/2])
	}
	small := bytes.Clone(request)
	binary.LittleEndian.PutUint32(small[maxOutput-inputOffset:], 21)
	f.Add([]byte("../a/b"), small)
	s := memory.NewTB(f)
	codes, errs := ioctls(ioctl.Table(&ioctl.Handlers{VFS: s})), errorTable(holds{})
	f.Fuzz(func(t *testing.T, target, rest []byte) {
		if len(target) == 0 {
			return // no link has an empty target
		}
		made, err := s.Create(t.Context(), s.Admin(), s.Store.Root, []byte("link"), vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: target})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := s.Unlink(t.Context(), s.Admin(), vfs.Target{H: s.Store.Root}, []byte("link")); err != nil {
				t.Fatal(err)
			}
		}()
		state := newChain()
		id, err := state.Files.Add(protocol.Open{Tree: onTree, Ref: vfs.OpenRef{Kind: vfs.RefOpened, State: vfs.StateRef{Shard: 7}, Handle: made.Handle, Open: 10}})
		if err != nil {
			t.Fatal(err)
		}
		var a ioctlRequest
		sent := ioctlMessage(getReparsePoint, id, nil)[wire.HeaderLen:inputOffset]
		if _, err := a.DecodeWire(append(sent[:len(sent):len(sent)], rest...), 0x0311); err != nil {
			return
		}
		rep, err := codes.run(t.Context(), &core.Request{Call: s.Admin(), Version: 0x0311, State: state}, a)
		status, out, room := core.Status(0), rep.Output, a.MaxOutputResponse
		if err != nil {
			status, _, _, _ = errs.Map(err, &core.Op{Code: cmdIoctl}, 0x0311)
		}
		if status != 0 && status != statusBufferOverflow {
			if need := uint32(rep.Need); (need != 0) != (status == statusBufferTooSmall) || need != 0 && need <= room || !rep.ioctlResponse.IsZero() {
				t.Fatalf("answered %#x with %+v", uint32(status), rep)
			}
			return
		}
		if uint64(len(out)) > uint64(room) {
			t.Fatalf("%d bytes answered into %d", len(out), room)
		}
		if status != 0 {
			return
		}
		names := out[20:]
		half := names[:len(names)/2]
		var shown []uint16
		for i := 0; i < len(half); i += 2 {
			shown = append(shown, binary.LittleEndian.Uint16(half[i:]))
		}
		parts := strings.Split(string(utf16.Decode(shown)), `\`)
		for i, p := range parts {
			if p == "" || p == "." || p == ".." {
				continue
			}
			stored, err := translate.NameFromSMB(p, vfs.NamesPOSIX, len(target))
			if err != nil {
				t.Fatalf("the target %q has the component %q, which SMB cannot name: %v", target, p, err)
			}
			parts[i] = string(stored)
		}
		if back := strings.Join(parts, "/"); back != string(target) || !bytes.Equal(half, names[len(half):]) || (out[16] == 0) != (target[0] == '/') {
			t.Fatalf("the target %q is answered %x, which spells %q", target, out, back)
		}
	})
}
