package smbharness_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The command codes (MS-SMB2 2.2.1.2) and statuses (MS-ERREF 2.3.1) the rows
// under test serve and answer.
const (
	cmdSessionSetup   = 0x0001
	cmdTreeDisconnect = 0x0004
	cmdCreate         = 0x0005
	cmdRead           = 0x0008
	cmdWrite          = 0x0009
	cmdLock           = 0x000A
	cmdSetInfo        = 0x0011

	statusSuccess          core.Status = 0
	statusInvalidParameter core.Status = 0xC000000D
	statusAccessDenied     core.Status = 0xC0000022
	statusInternalError    core.Status = 0xC00000E5
)

// table is ops under an error table that maps the errors the tests meet.
func table(ops ...*core.Op) *core.OpTable {
	return core.NewOpTable(core.NewErrorTable(statusInternalError,
		core.ErrorRow{Err: core.ErrDecode, Status: statusInvalidParameter},
		core.ErrorRow{Err: vfs.ErrAccess, Status: statusAccessDenied},
		core.ErrorRow{Err: &vfs.StateError{Kind: vfs.StateOpenMode}, Status: statusAccessDenied},
	), false, ops...)
}

// handlers is the handler set of the rows that act on a file.
type handlers struct{ svc vfs.Service }

// create opens the file its request names in the tree's root, and leaves it
// the chain's current open.
func (h handlers) create(ctx context.Context, r *core.Request, a createRequest) (createResponse, error) {
	st := r.State.(*protocol.State)
	res, err := h.svc.Open(ctx, r.Call, vfs.OpenRequest{
		Dir: st.Tree.Root, Name: []byte(a.Name), Disposition: vfs.OpenExisting, Access: vfs.Access(a.DesiredAccess),
	})
	if err != nil {
		return createResponse{}, err
	}
	st.Slot = protocol.Open{Tree: st.Tree.ID, Ref: res.Ref}
	st.Current = &st.Slot
	return createResponse{
		CreateAction:   1, // FILE_OPENED
		EndofFile:      uint64(res.File.Size),
		FileAttributes: 0x80, // FILE_ATTRIBUTE_NORMAL
		FileID:         [16]byte{8: 1},
	}, nil
}

// write writes to the chain's current open.
func (h handlers) write(ctx context.Context, r *core.Request, a writeRequest) (writeResponse, error) {
	w, err := h.svc.Write(ctx, r.Call, r.State.(*protocol.State).Current.Ref, int64(a.Offset), a.Data, vfs.Unstable)
	if err != nil {
		return writeResponse{}, err
	}
	return writeResponse{Count: uint32(w.N)}, nil
}

// golden is the bytes of the file at path: hex digits, with whitespace and
// each line's comment from # on dropped.
func golden(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var digits strings.Builder
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return b
}

// fixture is a runner whose share holds file.txt, 6 bytes long as the
// captured one is, and an SMB client of the share's administrator.
type fixture struct {
	*adaptertest.Runner
	call vfs.Call
	info vfs.ClientInfo
	file vfs.Handle
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	f := fixture{Runner: adaptertest.NewRunner(t)}
	admin := f.Mem.Admin()
	made, err := f.Mem.Create(t.Context(), admin, f.Mem.Store.Root, []byte("file.txt"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o600)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.file = made.Handle
	if _, err := f.Mem.Write(t.Context(), admin, vfs.Anonymous(f.file), 0, []byte("first\n"), vfs.Unstable); err != nil {
		t.Fatalf("Write: %v", err)
	}
	f.info = vfs.ClientInfo{Name: []byte("pc"), Boot: [8]byte{1}}
	if err := f.info.Protocol.UnmarshalText([]byte("smb")); err != nil {
		t.Fatal(err)
	}
	if err := f.info.Recovery.UnmarshalText([]byte("reconnect")); err != nil {
		t.Fatal(err)
	}
	f.call = admin
	f.call.Caps, f.call.Session = vfs.SMBCaps, vfs.SessionRef{ID: 1}
	if f.call.Client, _, err = f.Mem.Connect(t.Context(), f.call, f.info, &vfstest.Callbacks{}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return f
}

// state is a request's on the share's tree, with no open.
func (f fixture) state() *protocol.State {
	return &protocol.State{
		Conn:    &protocol.Conn{},
		Session: &protocol.Session{ID: 0x4f249f35, Kind: protocol.SessionAuthenticated},
		Tree:    &protocol.Tree{ID: 0xc87cf666, Root: f.Mem.Store.Root},
	}
}

// open opens file.txt for access.
func (f fixture) open(t *testing.T, access vfs.Access) vfs.OpenRef {
	t.Helper()
	res, err := f.Mem.Open(t.Context(), f.call, vfs.OpenRequest{H: f.file, Disposition: vfs.OpenExisting, Access: access})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return res.Ref
}

// A CREATE is answered with the reference server's bytes, but for what the
// two servers cannot share, and one the service refuses with its ERROR
// response, whole. The open the reply tells of is held, and the refused
// request made none.
func TestARowAnswersAsTheReferenceServer(t *testing.T) {
	f := newFixture(t)
	tab := table(core.Row(cmdCreate, "CREATE", core.NeedsTree, handlers{f.Rec}.create))
	q := smbharness.Request{
		Msg: golden(t, "testdata/create-request.hex"), Version: 0x0311, Call: f.call, State: f.state(),
		Expect: adaptertest.Expect{Call: vfs.OpOpen},
	}
	got := smbharness.Row(t, f.Runner, tab, q)
	if d := smbharness.Diff(got.Msg, golden(t, "testdata/create-reply.hex"),
		smbharness.At("the four times", 72, 32), smbharness.At("AllocationSize", 104, 8), smbharness.At("FileId", 128, 16),
	); d != "" {
		t.Errorf("the reply's %s", d)
	}
	if q.State.Current == nil {
		t.Fatal("the CREATE left its chain no open")
	}
	if _, err := f.Mem.Close(t.Context(), f.call, q.State.Current.Ref, vfs.Seqs{}); err != nil {
		t.Errorf("Close of the open the reply tells of: %v", err)
	}

	// The capture's refused CREATE, each message after its Direct TCP header.
	q.Msg, q.State = golden(t, "../../smb/wire/testdata/golden/create_request.hex")[4:], f.state()
	f.Faults.Fail(vfs.OpOpen, vfs.ErrAccess)
	got = smbharness.Row(t, f.Runner, tab, q)
	if d := smbharness.Diff(got.Msg, golden(t, "../../smb/wire/testdata/golden/create_response.hex")[4:]); d != "" {
		t.Errorf("the refused CREATE's reply: %s", d)
	}
	if got.Status != statusAccessDenied || q.State.Current != nil {
		t.Errorf("the refused CREATE answers status %#x and leaves the open %v, want %#x and none", uint32(got.Status), q.State.Current, uint32(statusAccessDenied))
	}
}

// A WRITE through an open that may write leaves its bytes at its offset, and
// one through an open that may not is refused by the service and leaves the
// file as it was. The row runs at the dialect the test names.
func TestARowsCallReachesTheService(t *testing.T) {
	f := newFixture(t)
	tab := table(core.Row(cmdWrite, "WRITE", core.NeedsTree, func(ctx context.Context, r *core.Request, a writeRequest) (writeResponse, error) {
		if r.Version != 0x0311 {
			t.Errorf("the WRITE runs at version %#x, want 0x0311", uint32(r.Version))
		}
		return handlers{f.Rec}.write(ctx, r, a)
	}))
	msg := golden(t, "testdata/write-request.hex")
	for _, c := range []struct {
		name   string
		access vfs.Access
		data   string
		status core.Status
	}{
		{"an open that may write", 0x2, "hello", statusSuccess},    // FILE_WRITE_DATA
		{"an open that may not", 0x1, "other", statusAccessDenied}, // FILE_READ_DATA
	} {
		st := f.state()
		st.Current = &protocol.Open{Tree: st.Tree.ID, Ref: f.open(t, c.access)}
		copy(msg[112:], c.data)
		got := smbharness.Row(t, f.Runner, tab, smbharness.Request{
			Msg: msg, Version: 0x0311, Call: f.call, State: st, Expect: adaptertest.Expect{Call: vfs.OpWrite},
		})
		if got.Status != c.status {
			t.Errorf("%s: status %#x, want %#x", c.name, uint32(got.Status), uint32(c.status))
		}
		if c.status == statusSuccess {
			if d := smbharness.Diff(got.Msg, golden(t, "testdata/write-reply.hex")); d != "" {
				t.Errorf("%s: the reply's %s", c.name, d)
			}
		}
		buf := make([]byte, 8)
		if rd, err := f.Mem.Read(t.Context(), f.Mem.Admin(), vfs.Anonymous(f.file), 4096, buf); err != nil || string(buf[:rd.N]) != "hello" {
			t.Errorf("%s: the file holds %q at 4096, %v; want %q", c.name, buf[:rd.N], err, "hello")
		}
	}
}

// failures is a test's TB that keeps what a row fails it with.
type failures struct {
	testing.TB
	got []string
}

func (f *failures) Errorf(format string, args ...any) {
	f.got = append(f.got, fmt.Sprintf(format, args...))
}

// message is a request of command cmd whose body is body.
func message(t *testing.T, cmd uint16, body ...byte) []byte {
	msg := golden(t, "testdata/create-request.hex")[:64]
	binary.LittleEndian.PutUint16(msg[12:], cmd)
	return append(msg, body...)
}

// What a test says of a request reaches the one-call rule: each call SMB
// makes outside the rule passes in the request it belongs to, and fails in
// one it does not, as a second call does.
func TestARowIsHeldToTheOneCallRule(t *testing.T) {
	f := newFixture(t)
	open := func() vfs.OpenRef { return f.open(t, 0x2) } // FILE_WRITE_DATA
	first, second, third, other, held := open(), open(), open(), open(), open()
	write := func(ctx context.Context) { _, _ = f.Rec.Write(ctx, f.call, held, 0, []byte("x"), vfs.Unstable) }
	free := func(ctx context.Context) { _ = f.Rec.FreeState(ctx, f.call, f.call.Client, held.State) }
	find := func(ctx context.Context) {
		_, _ = f.Rec.Find(ctx, f.call, vfs.Spelling{Scheme: vfs.SchemeSID, Text: "S-1-5-21-1-2-3-1000"})
	}
	closeAll := func(refs ...vfs.OpenRef) func(context.Context) {
		return func(ctx context.Context) {
			for _, ref := range refs {
				_, _ = f.Rec.Close(ctx, f.call, ref, vfs.Seqs{})
			}
		}
	}
	signIn := func(ctx context.Context) {
		_, _ = f.Rec.SignIn(ctx, vfs.SignInStep{})
		_, _, _ = f.Rec.Connect(ctx, f.call, f.info, &vfstest.Callbacks{})
	}
	openThenClose := func(ctx context.Context) {
		res, err := f.Rec.Open(ctx, f.call, vfs.OpenRequest{H: f.file, Disposition: vfs.OpenExisting, Access: 0x1})
		if err != nil {
			t.Errorf("Open: %v", err)
			return
		}
		closeAll(res.Ref)(ctx)
	}
	for _, c := range []struct {
		name string
		cmd  uint16
		does func(context.Context)
		e    adaptertest.Expect
		want string // a substring of the failure; "": it passes
	}{
		{"a second WRITE", cmdWrite, func(ctx context.Context) { write(ctx); write(ctx) }, adaptertest.Expect{Call: vfs.OpWrite}, "2 mutating calls, Write, Write"},
		{"a FreeState with no revoked answer before it", cmdWrite, func(ctx context.Context) { write(ctx); free(ctx) }, adaptertest.Expect{Call: vfs.OpWrite}, "2 mutating calls, Write, FreeState"},
		{"a SignIn and a Connect on the leg that completes a session setup", cmdSessionSetup, signIn, adaptertest.Expect{Completes: true}, ""},
		{"a SignIn and a Connect on another leg", cmdSessionSetup, signIn, adaptertest.Expect{SessionSetup: true}, "a Connect call, where the request is due none"},
		{"a Find per SID before one SetAttr", cmdSetInfo, func(ctx context.Context) {
			find(ctx)
			find(ctx)
			_, _ = f.Rec.SetAttr(ctx, f.call, vfs.Target{}, vfs.AttrChange{ACL: &vfs.ACLSet{Parts: vfs.ACLAccess}}) // of no file, so no later row is denied one
		}, adaptertest.Expect{Call: vfs.OpSetAttr, NamesPrincipal: true}, ""},
		{"a Find in a READ", cmdRead, find, adaptertest.Expect{}, "a Find call, where the request is due none"},
		{"a Close of each open of the tree disconnected", cmdTreeDisconnect, closeAll(first, second), adaptertest.Expect{TreeOpens: []vfs.OpenRef{first, second}}, ""},
		{"a Close of an open of another tree", cmdTreeDisconnect, closeAll(third, other), adaptertest.Expect{TreeOpens: []vfs.OpenRef{third}}, "a Close call, where the request is due none"},
		{"a Close of the open a CREATE made on a tree now gone", cmdCreate, openThenClose, adaptertest.Expect{Call: vfs.OpOpen, TreeGone: true}, ""},
		{"a Close of the open a CREATE made on a tree that stands", cmdCreate, openThenClose, adaptertest.Expect{Call: vfs.OpOpen}, "2 mutating calls, Open, Close"},
	} {
		tab := table(core.Row(uint32(c.cmd), "row", core.NeedsNothing, func(ctx context.Context, _ *core.Request, _ empty) (empty, error) {
			c.does(ctx)
			return empty{}, nil
		}))
		tb := &failures{TB: t}
		smbharness.Row(tb, f.Runner, tab, smbharness.Request{Msg: message(t, c.cmd, 4, 0, 0, 0), Call: f.call, State: f.state(), Expect: c.e})
		got := strings.Join(tb.got, "\n")
		if (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s fails the test with %q, want %q", c.name, got, c.want)
		}
	}
}

// A reply carries the role its request has: what its row says of the
// arguments, or the row's own where it says nothing of them.
func TestAReplyCarriesItsRequestsRole(t *testing.T) {
	f := newFixture(t)
	const unlock = 0x00000004 // SMB2_LOCKFLAG_UNLOCK
	lock := core.Row(cmdLock, "LOCK", core.NeedsTree,
		func(context.Context, *core.Request, lockRequest) (empty, error) { return empty{}, nil },
		core.Hooks[lockRequest]{Role: func(_ *core.Request, a *lockRequest) core.Role {
			if a.Flags&unlock != 0 {
				return core.RoleRelease
			}
			return core.RoleNone
		}})
	disconnect := core.Row(cmdTreeDisconnect, "TREE_DISCONNECT", core.NeedsTree,
		func(context.Context, *core.Request, empty) (empty, error) { return empty{}, nil })
	disconnect.Role = core.RoleRelease
	element := func(flags byte) []byte { return append([]byte{0: 48, 2: 1, 40: flags}, 0, 0, 0, 0, 0, 0, 0) }
	for _, c := range []struct {
		name string
		msg  []byte
		want core.Role
	}{
		{"a LOCK that unlocks", message(t, cmdLock, element(unlock)...), core.RoleRelease},
		{"a LOCK that locks", message(t, cmdLock, element(0x02)...), core.RoleNone}, // SMB2_LOCKFLAG_EXCLUSIVE_LOCK
		{"a TREE_DISCONNECT", message(t, cmdTreeDisconnect, 4, 0, 0, 0), core.RoleRelease},
	} {
		got := smbharness.Row(t, f.Runner, table(lock, disconnect), smbharness.Request{Msg: c.msg, Call: f.call, State: f.state()})
		if got.Status != statusSuccess || got.Role != c.want {
			t.Errorf("%s answers status %#x and role %d, want success and role %d", c.name, uint32(got.Status), got.Role, c.want)
		}
	}
}

// Diff leaves out the fields a test names and nothing beside them, in replies
// whose security blobs differ in length too.
func TestDiffComparesAllButTheFieldsNamed(t *testing.T) {
	want := golden(t, "testdata/create-reply.hex")
	set := func(off int, bs ...byte) []byte {
		msg := bytes.Clone(want)
		copy(msg[off:], bs)
		return msg
	}
	signed := set(16, want[16]|0x08) // SIGNED
	copy(signed[48:64], "a signature here")
	signedAsync := bytes.Clone(signed)
	signedAsync[16] |= 0x02 // ASYNC_COMMAND
	fileID := smbharness.At("FileId", 128, 16)

	// setup is a SESSION_SETUP response (MS-SMB2 2.2.6) with a security blob.
	setup := func(flags byte, blob string) []byte {
		return append(append(want[:64:64], 9, 0, flags, 0, 72, 0, byte(len(blob)), 0), blob...)
	}
	blob := []smbharness.Field{
		smbharness.At("SecurityBufferLength", 70, 2),
		{Name: "Buffer", Span: func(msg []byte) (int, int) { return 72, int(binary.LittleEndian.Uint16(msg[70:])) }},
	}
	for _, c := range []struct {
		name      string
		got, want []byte
		except    []smbharness.Field
		diff      string // a substring of it; "": none
	}{
		{"the same bytes", want, want, nil, ""},
		{"a wrong byte", set(68, 2), want, nil, "byte 68 is 0x02, want byte 68's 0x01"},
		{"another FileId", set(128, bytes.Repeat([]byte{9}, 16)...), want, []smbharness.Field{fileID}, ""},
		{"another FileId, not named", set(128, 9), want, nil, "byte 128 "},
		{"a wrong byte before the FileId", set(127, 9), want, []smbharness.Field{fileID}, "byte 127 "},
		{"a wrong byte after the FileId", set(144, 9), want, []smbharness.Field{fileID}, "byte 144 "},
		{"a signature", want, signed, []smbharness.Field{smbharness.Signature()}, ""},
		{"a signature, not named", want, signed, nil, "byte 16 "},
		{"a signature beside another flag", want, signedAsync, []smbharness.Field{smbharness.Signature()}, "byte 16 "},
		{"a longer security blob", setup(0, "longer"), setup(0, "blob"), blob, ""},
		{"a longer security blob beside another flag", setup(1, "longer"), setup(0, "blob"), blob, "byte 66 "},
		{"a byte more", append(bytes.Clone(want), 0), want, nil, "153 bytes compared, want 152"},
		{"a byte fewer", want[:len(want)-1], want, nil, "151 bytes compared, want 152"},
		{"a field past the reply's end", want[:140], want, []smbharness.Field{fileID}, "the reply: FileId, 16 bytes at 128, is not in its 140 bytes"},
	} {
		if got := smbharness.Diff(c.got, c.want, c.except...); (got == "") != (c.diff == "") || !strings.Contains(got, c.diff) {
			t.Errorf("%s: %q, want %q", c.name, got, c.diff)
		}
	}
}
