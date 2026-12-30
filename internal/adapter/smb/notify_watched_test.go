package smb_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	cmdChangeNotify = 0x000F

	// A CHANGE_NOTIFY's flag, and bits of its filter (MS-SMB2 2.2.35).
	watchTree     = 0x0001
	fileNames     = 0x0001
	dirNames      = 0x0002
	attributes    = 0x0004
	everyKind     = 0x0FFF
	oneCreditPays = 64 << 10 // the bytes of a reply (MS-SMB2 3.3.5.2.5)

	statusNotifyCleanup = 0x0000010B
	statusNotifyEnumDir = 0x0000010C
	statusDeletePending = 0xC0000056
)

// soon is how long a test gives something that must not happen.
const soon = 50 * time.Millisecond

// notices passes the service's callbacks on, and tells of each word it was given.
type notices struct {
	vfs.Callbacks
	taken   chan struct{} // told of each word of a watch, once it is taken
	revoked chan struct{} // told of each word of a client's end, once it is taken
}

func (n *notices) Notify(ctx context.Context, w vfs.WatchID, changes []vfs.Change) error {
	err := n.Callbacks.Notify(ctx, w, changes)
	n.taken <- struct{}{}
	return err
}

func (n *notices) Revoked(ctx context.Context, what vfs.Revocation) {
	n.Callbacks.Revoked(ctx, what)
	n.revoked <- struct{}{}
}

// watchCalls passes every call on, and keeps the watches the service set. set, where a
// test gives it, runs once the service has a watch and before the server hears of it.
type watchCalls struct {
	vfs.Service
	set   func()
	ended chan vfs.WatchID // told of each watch the service was asked to end, and did

	mu    sync.Mutex
	ids   []vfs.WatchID
	specs []vfs.WatchSpec
}

func (s *watchCalls) Watch(ctx context.Context, c vfs.Call, spec vfs.WatchSpec) (vfs.WatchID, error) {
	id, err := s.Service.Watch(ctx, c, spec)
	if err != nil {
		return id, err
	}
	s.mu.Lock()
	s.ids, s.specs = append(s.ids, id), append(s.specs, spec)
	s.mu.Unlock()
	if s.set != nil {
		s.set()
	}
	return id, nil
}

func (s *watchCalls) Unwatch(ctx context.Context, c vfs.Call, id vfs.WatchID) error {
	err := s.Service.Unwatch(ctx, c, id)
	if err == nil {
		s.ended <- id
	}
	return err
}

// last is how many watches the service set, and the last of them.
func (s *watchCalls) last() (n int, id vfs.WatchID, spec vfs.WatchSpec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n = len(s.ids); n > 0 {
		id, spec = s.ids[n-1], s.specs[n-1]
	}
	return n, id, spec
}

// watched is a directory of the share that the server's client has open to list it.
type watched struct {
	*lending
	*holder
	mem   *memory.Service
	admin vfs.Call // a caller of another protocol
	dir   vfs.Handle
	ref   vfs.OpenRef // the client's open
	id    wire.FileID // as it was told of it
	calls *watchCalls
	words *notices
}

func watch(t *testing.T) *watched {
	t.Helper()
	d, svc := withPassword(t)
	return watchOver(t, d, svc)
}

// watchOver is watch of a directory of svc's share, on a server over d.
func watchOver(t *testing.T, d adapter.Deps, svc *memory.Service) *watched {
	t.Helper()
	w := &watched{
		mem: svc, admin: svc.Admin(),
		calls: &watchCalls{Service: svc, ended: make(chan vfs.WatchID, 1<<12)},
		words: &notices{taken: make(chan struct{}, 1<<12), revoked: make(chan struct{}, 1<<4)},
	}
	d.VFS = w.calls
	w.lending = lendOver(t, d, svc)
	w.words.Callbacks = w.handlers.Clients.Callbacks
	w.handlers.Clients.Callbacks = w.words
	w.holder = w.holds(t, adminOn(t, w.at))
	w.dir = w.makes(t, svc.Store.Root, "d", vfs.CreateDir)
	w.ref, w.id = w.lists(t, w.dir)
	return w
}

// makes has the caller of another protocol make name in dir.
func (w *watched) makes(t *testing.T, dir vfs.Handle, name string, kind vfs.CreateKind) vfs.Handle {
	t.Helper()
	made, err := w.mem.Create(t.Context(), w.admin, dir, []byte(name), vfs.CreateArgs{Kind: kind, Attrs: vfs.Attrs{}.WithMode(0o755)})
	if err != nil {
		t.Error(err)
	}
	return made.Handle
}

// removes has it remove the client's directory, whoever has that open.
func (w *watched) removes(t *testing.T) {
	t.Helper()
	if _, err := w.mem.Rmdir(t.Context(), w.admin, vfs.Target{H: w.mem.Store.Root}, []byte("d")); err != nil {
		t.Error(err)
	}
}

// lists opens dir on the client's tree, to list it.
func (w *watched) lists(t *testing.T, dir vfs.Handle) (vfs.OpenRef, wire.FileID) {
	t.Helper()
	res, err := w.mem.Open(t.Context(), w.call, vfs.OpenRequest{H: dir, Disposition: vfs.OpenExisting, Access: vfs.ListDirectory})
	if err != nil {
		t.Fatal(err)
	}
	id, err := w.state.Files.Add(protocol.Open{Tree: w.tree, Ref: res.Ref, Access: vfs.ListDirectory, Directory: true})
	if err != nil {
		t.Fatal(err)
	}
	return res.Ref, id
}

// request is a CHANGE_NOTIFY of the client's open for what filter selects, whose reply may
// take room bytes of entries (MS-SMB2 2.2.35).
func (w *watched) request(flags uint16, room, filter uint32) smbclient.Request {
	b := binary.LittleEndian.AppendUint16([]byte{32, 0}, flags)
	b = binary.LittleEndian.AppendUint32(b, room)
	b = binary.LittleEndian.AppendUint64(b, w.id.Persistent)
	b = binary.LittleEndian.AppendUint64(b, w.id.Volatile)
	b = binary.LittleEndian.AppendUint32(b, filter)
	return w.on(cmdChangeNotify, append(b, 0, 0, 0, 0)...)
}

// waits sends q, and returns it once the client is told that it waits.
func (w *watched) waits(t *testing.T, q smbclient.Request) smbclient.Request {
	t.Helper()
	w.sends(t, q)
	if rs := recv(t, w.Client); len(rs) != 1 || rs[0].ID != q.ID || rs[0].Status != statusPending || rs[0].Async == 0 {
		t.Fatalf("a CHANGE_NOTIFY with nothing to tell was answered %+v, want STATUS_PENDING under an AsyncId", rs)
	}
	return q
}

// waitsFor is waits for a request of what filter selects, with room for any reply here.
func (w *watched) waitsFor(t *testing.T, filter uint32) smbclient.Request {
	t.Helper()
	return w.waits(t, w.request(0, oneCreditPays, filter))
}

// says is the service's word of the client's last watch.
func (w *watched) says(t *testing.T, changes ...vfs.Change) {
	t.Helper()
	_, id, _ := w.calls.last()
	if err := w.words.Notify(t.Context(), id, changes); err != nil {
		t.Errorf("the service's word of a watch was answered %v; want it taken", err)
	}
}

// added is a file made in the directory.
func added(name string) vfs.Change { return vfs.Change{What: vfs.ChangeAddEntry, Name: []byte(name)} }

// replies is the next n replies to the client's requests, none of them of one that
// waits.
func (w *watched) replies(t *testing.T, n int) []reply {
	t.Helper()
	var got []reply
	for len(got) < n {
		for _, r := range recv(t, w.Client) {
			if r.Status == statusPending || !w.Seal && !w.Signed(r) || w.Seal && !r.Sealed {
				t.Fatalf("the client was sent %+v, want the protected answer of a request", r)
			}
			got = append(got, r)
		}
	}
	return got
}

// last is the reply that answers a client's one request for good, whether or not the
// client was told that it waits.
func (w *watched) last(t *testing.T) reply {
	t.Helper()
	for {
		if rs := recv(t, w.Client); len(rs) != 1 || rs[0].Status != statusPending {
			return rs[0]
		}
	}
}

// hears fails t unless the next reply answers q with the changes want, each its action
// (MS-FSCC 2.7.1) and its name.
func (w *watched) hears(t *testing.T, q smbclient.Request, want ...string) {
	t.Helper()
	w.answers(t, w.replies(t, 1)[0], q, want...)
}

// answers fails t unless r answers q with the changes want.
func (w *watched) answers(t *testing.T, r reply, q smbclient.Request, want ...string) {
	t.Helper()
	var res wire.ChangeNotifyResponse
	if r.ID != q.ID || r.Status != 0 {
		t.Fatalf("a CHANGE_NOTIFY, message %d, was answered %#x to message %d, want a success", q.ID, r.Status, r.ID)
	}
	if _, err := res.DecodeWire(r.Body, 0x311); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range res.Entries {
		got = append(got, fmt.Sprintf("%d %s", e.Action, e.FileName))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the client was told %.200q, want %.200q", got, want)
	}
}

// ends fails t unless the next replies answer qs, in their order, with status and no
// changes.
func (w *watched) ends(t *testing.T, status uint32, qs ...smbclient.Request) {
	t.Helper()
	for i, r := range w.replies(t, len(qs)) {
		if r.ID != qs[i].ID || r.Status != status || !slices.Equal(r.Body[:len(errorBody)], errorBody) {
			t.Fatalf("answer %d is %+v, want %#x to message %d, with no changes", i+1, r, status, qs[i].ID)
		}
	}
}

// keeps fails t unless the client's open still has the last of the n watches it is to
// have set: a change reaches its next request.
func (w *watched) keeps(t *testing.T, n int) {
	t.Helper()
	if got, _, _ := w.calls.last(); got != n || len(w.calls.ended) != 0 {
		t.Fatalf("the service set %d watches and ended %d, want %d and none", got, len(w.calls.ended), n)
	}
	w.says(t, added("the next"))
	q := w.request(0, oneCreditPays, everyKind)
	w.sends(t, q)
	w.hears(t, q, "1 the next")
}

// closes sends the CLOSE of the client's open.
func (w *watched) closes(t *testing.T) {
	t.Helper()
	w.sends(t, w.on(cmdClose, closeOf(w.id)...))
}

// closed fails t unless the next reply is a success, that of the CLOSE.
func (w *watched) closed(t *testing.T) {
	t.Helper()
	if r := w.replies(t, 1)[0]; r.Command != cmdClose || r.Status != 0 {
		t.Fatalf("the CLOSE was answered %+v, want a success", r)
	}
}
