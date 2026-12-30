package ops

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	cmdTreeConnect    = 0x0003
	cmdTreeDisconnect = 0x0004
)

// calls passes each call through to the service, keeping the operations that
// reach a share.
type calls struct {
	vfs.Service
	made    []vfs.Op
	opens   []vfs.OpenRequest
	caps    vfs.Caps // of the last Open's call
	commits []commit

	// farOpen has an Open answer an ID no FileId has room for, a fault the
	// service reaches only after 2^40 opens.
	farOpen bool
}

func (c *calls) Open(ctx context.Context, call vfs.Call, r vfs.OpenRequest) (vfs.OpenResult, error) {
	c.opens, c.caps = append(c.opens, r), call.Caps
	res, err := c.Service.Open(ctx, call, r)
	if c.farOpen {
		res.Ref.Open |= 1 << 40
	}
	return res, err
}

func (c *calls) Root(ctx context.Context, call vfs.Call, s vfs.ShareRef) (vfs.Handle, vfs.ShareInfo, error) {
	c.made = append(c.made, vfs.OpRoot)
	return c.Service.Root(ctx, call, s)
}

func (c *calls) StatFS(ctx context.Context, call vfs.Call, h vfs.Handle) (vfs.FilesystemInfo, error) {
	c.made = append(c.made, vfs.OpStatFS)
	return c.Service.StatFS(ctx, call, h)
}

func (c *calls) ListShares(ctx context.Context, call vfs.Call, name string) ([]vfs.ShareInfo, error) {
	c.made = append(c.made, vfs.OpListShares)
	return c.Service.ListShares(ctx, call, name)
}

func (c *calls) GetAttr(ctx context.Context, call vfs.Call, h vfs.Handle) (vfs.File, error) {
	c.made = append(c.made, vfs.OpGetAttr)
	return c.Service.GetAttr(ctx, call, h)
}

// trees is a node one session connects to: the in-memory service, open to
// everyone, and the pool the session's trees are charged to.
type trees struct {
	*adaptertest.Runner
	calls *calls
	pool  *resources.Budget
	table *core.OpTable
}

func newTrees(t *testing.T, newMem func(*testing.T) *memory.Service) *trees {
	t.Helper()
	rn := adaptertest.NewRunnerOver(t, newMem)
	rn.Mem.OpenToEveryone(t)
	f := &trees{Runner: rn, calls: &calls{Service: rn.Rec}, pool: resources.NewBudget("connection", 1<<20)}
	f.table = Table(&Handlers{VFS: f.calls})
	return f
}

// share is the path of the node's own share.
func (f *trees) share() string { return `\\nas\` + f.Mem.Store.Share.Name }

// signedIn is a call the share's administrator makes over SMB.
func (f *trees) signedIn() vfs.Call {
	c := f.Mem.Admin()
	c.Caps = vfs.SMBCaps
	return c
}

// keyless is a call of a null or a guest session, whose identity is the same.
func keyless() vfs.Call {
	return vfs.Call{Identity: vfs.Identity{Client: netip.AddrFrom4([4]byte{127, 0, 0, 1})}, Caps: vfs.SMBCaps}
}

// state is a request's on a new session of kind, whose connection settled n.
func (f *trees) state(kind protocol.SessionKind, n *protocol.Negotiated) *protocol.State {
	c := protocol.NewConn(allDialects)
	c.Negotiated.Store(n)
	files := &protocol.FileIDs{}
	return &protocol.State{
		Conn: c, Files: files,
		Session: &protocol.Session{ID: 1, Kind: kind, Trees: protocol.NewTrees(f.pool, netip.Addr{}, files), Lookups: &protocol.Lookups{}},
	}
}

// dialect is what a connection on d settles with a client that asks every
// capability and, on 3.1.1, offers ciphers.
func dialect(d uint16, ciphers ...protocol.Cipher) *protocol.Negotiated {
	return protocol.NewNegotiated(d, protocol.Client{Capabilities: 0xFFFFFFFF}, ciphers, nil)
}

// sealed is a 3.1.1 connection that can encrypt.
func sealed() *protocol.Negotiated { return dialect(0x0311, protocol.CipherAES128GCM) }

// run is runAt 3.1.1.
func (f *trees) run(t *testing.T, s *protocol.State, c vfs.Call, msg []byte) (smbharness.Reply, []vfs.Op) {
	t.Helper()
	return f.runAt(t, 0x0311, s, c, msg)
}

// runAt runs a command's message on s at dialect v, and answers the calls it
// made with its reply.
func (f *trees) runAt(t *testing.T, v core.Version, s *protocol.State, c vfs.Call, msg []byte) (smbharness.Reply, []vfs.Op) {
	t.Helper()
	f.calls.made = nil
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: msg, Version: v, Call: c, State: s})
	return rep, f.calls.made
}

// command is an SMB2 message of cmd on no tree, its body behind the header.
func command(cmd uint16, body ...byte) []byte {
	msg := append([]byte{0xFE, 'S', 'M', 'B', 64}, make([]byte, 59)...)
	binary.LittleEndian.PutUint16(msg[12:], cmd)
	return append(msg, body...)
}

// connect is a TREE_CONNECT to path.
func connect(t *testing.T, path string) []byte {
	t.Helper()
	out := &resources.Buf{B: command(cmdTreeConnect)}
	if err := (&wire.TreeConnect{Path: path}).EncodeWire(0x0311, out); err != nil {
		t.Fatal(err)
	}
	return out.B
}

var disconnect = command(cmdTreeDisconnect, 4, 0, 0, 0)

// connected is a TREE_CONNECT's reply, read back, whose header has to name
// the tree the request's state holds.
func connected(t *testing.T, rep smbharness.Reply, s *protocol.State) treeConnectResponse {
	t.Helper()
	if rep.Status != 0 {
		t.Fatalf("a TREE_CONNECT is answered %#x, want success", uint32(rep.Status))
	}
	if s.Tree == nil || !s.TreeMade {
		t.Fatalf("a TREE_CONNECT leaves its chain the tree %+v, made in it: %t", s.Tree, s.TreeMade)
	}
	if got, ok := s.Session.Trees.Get(s.Tree.ID); !ok || got != s.Tree {
		t.Errorf("the session's table answers %+v for the tree its chain holds, %+v", got, s.Tree)
	}
	if id := binary.LittleEndian.Uint32(rep.Msg[36:]); id != s.Tree.ID {
		t.Errorf("the reply names tree %d, want %d", id, s.Tree.ID)
	}
	var res treeConnectResponse
	if n, err := res.DecodeWire(rep.Msg[64:], 0x0311); err != nil || n != len(rep.Msg)-64 {
		t.Fatalf("the reply % x decodes %d bytes: %v", rep.Msg[64:], n, err)
	}
	return res
}

// leftNothing fails t where a refused TREE_CONNECT on s, its session's first,
// left a tree, in the session's FileId table too, an ID or a charge.
func (f *trees) leftNothing(t *testing.T, name string, s *protocol.State) {
	t.Helper()
	if s.Tree != nil || s.TreeMade || f.pool.Reserved() != 0 {
		t.Errorf("%s: refused, it leaves its chain the tree %+v, made in it: %t, and %d bytes charged; want nothing", name, s.Tree, s.TreeMade, f.pool.Reserved())
	}
	if _, err := s.Files.Add(protocol.Open{Tree: 1}); !errors.Is(err, core.ErrNoTree) {
		t.Errorf("%s: an open of tree 1 is answered %v, want core.ErrNoTree: the FileId table holds the refused tree", name, err)
	}
	if tree, err := s.Session.Trees.Add(protocol.Tree{}); err != nil || tree.ID != 1 {
		t.Errorf("%s: the session's next tree is %+v, %v; want ID 1, the refused one having taken none", name, tree, err)
	}
	s.Session.Trees.RemoveAll()
}

// The reference server's client gets from this server what it got from that
// one, but for the signature and the tree's ID.
func TestTreesAgainstTheReferenceServer(t *testing.T) {
	f := newTrees(t, memory.New)
	f.Mem.AddShare(t, "Profiles", "/profiles")
	treeID := smbharness.At("TreeId", 36, 4)
	for _, c := range []struct {
		file   string
		except []smbharness.Field
	}{
		{"treeconnect", []smbharness.Field{treeID}},
		{"treeconnect-ipc", []smbharness.Field{treeID}},
		{"treeconnect-noshare", nil},
		{"treedisconnect", nil},
	} {
		s := f.state(protocol.SessionAuthenticated, sealed())
		if c.file == "treedisconnect" {
			var err error
			if s.Tree, err = s.Session.Trees.Add(protocol.Tree{Pipe: true}); err != nil {
				t.Fatal(err)
			}
		}
		// The captured client's user owns the share's directory there. Here
		// root does, so the caller is one whose privilege opens it whole.
		rep, _ := f.run(t, s, f.Mem.Admin(), golden(t, "samba-tree-"+c.file+"-request"))
		if d := smbharness.Diff(rep.Msg, golden(t, "samba-tree-"+c.file+"-reply"), append(c.except, smbharness.Signature())...); d != "" {
			t.Errorf("%s: the reply's %s", c.file, d)
		}
	}
}

// Each kind of session reaches what RFC 22 section 4.1 lets it: a null one
// IPC$ alone, a guest one also a share that admits guests and does not
// encrypt, and one whose kind was never set nothing. A null session is told
// nothing of a share, not even by a call it makes.
func TestEachKindOfSessionReachesWhatAdmitsIt(t *testing.T) {
	f := newTrees(t, memory.New)
	const unset = protocol.SessionKind(0)
	const ok = core.Status(0)
	lookup, all := []vfs.Op{vfs.OpRoot}, []vfs.Op{vfs.OpRoot, vfs.OpStatFS}
	type want struct {
		status core.Status
		calls  []vfs.Op
	}
	denied := want{statusAccessDenied, nil}
	for _, c := range []struct {
		name                      string
		path                      string
		flags                     vfs.SMBFlags
		signedIn, guest, null, no want
	}{
		{"a plain share", f.share(), 0, want{ok, all}, want{statusAccessDenied, lookup}, denied, denied},
		{"a share for guests", f.share(), vfs.SMBGuest, want{ok, all}, want{ok, all}, denied, denied},
		{"an encrypting share", f.share(), vfs.SMBEncrypt, want{ok, all}, want{statusAccessDenied, lookup}, denied, denied},
		{"an encrypting share for guests", f.share(), vfs.SMBEncrypt | vfs.SMBGuest, want{ok, all}, want{statusAccessDenied, lookup}, denied, denied},
		{"no share", `\\nas\nosuch`, 0, want{statusBadNetworkName, lookup}, want{statusBadNetworkName, lookup}, denied, denied},
		{"IPC$", `\\nas\IPC$`, 0, want{ok, nil}, want{ok, nil}, want{ok, nil}, denied},
		{"ipc$", `\\nas\ipc$`, 0, want{ok, nil}, want{ok, nil}, want{ok, nil}, denied},
	} {
		f.Mem.SMBFlags(t, f.Mem.Store.Share.ID, c.flags)
		for _, k := range []struct {
			name string
			kind protocol.SessionKind
			call vfs.Call
			want want
		}{
			{"a signed-in session", protocol.SessionAuthenticated, f.signedIn(), c.signedIn},
			{"a guest session", protocol.SessionGuest, keyless(), c.guest},
			{"a null session", protocol.SessionNull, keyless(), c.null},
			{"a session of no kind", unset, f.signedIn(), c.no},
		} {
			name := k.name + " to " + c.name
			s := f.state(k.kind, sealed())
			rep, made := f.run(t, s, k.call, connect(t, c.path))
			if rep.Status != k.want.status || !slices.Equal(made, k.want.calls) {
				t.Errorf("%s: status %#x after the calls %v; want %#x after %v", name, uint32(rep.Status), made, uint32(k.want.status), k.want.calls)
			}
			if rep.Status != 0 {
				f.leftNothing(t, name, s)
				continue
			}
			connected(t, rep, s)
			s.Session.Trees.RemoveAll()
		}
	}
}

// A path that names no share is STATUS_INVALID_PARAMETER before any call, and
// so is an offset that names the 3.1.1 extension in place of the path behind
// it, which is read at its true offset.
func TestATreeConnectsPathNamesAShare(t *testing.T) {
	f := newTrees(t, memory.New)
	// MS-SMB2 2.2.9.1's extension: TreeConnectContextOffset, its count of 0
	// and 10 reserved bytes, then the path. An offset inside it is refused even
	// where the bytes there spell a path that connects.
	const extension, header = 16, 64 + 8
	flagged := func(msg []byte) []byte {
		msg[64+2] = 0x04 // SMB2_TREE_CONNECT_FLAG_EXTENSION_PRESENT
		return msg
	}
	true311 := flagged(slices.Insert(connect(t, f.share()), header, make([]byte, extension)...))
	true311[64+4] = header + extension
	inside := flagged(slices.Insert(connect(t, f.share()), header, make([]byte, extension-2)...))
	inside[64+4] = header + extension - 2
	for _, c := range []struct {
		name string
		msg  []byte
		want core.Status
	}{
		{`\\server\share`, connect(t, f.share()), 0},
		{"the extension, and the path's true offset", true311, 0},
		{"the extension, and its own offset", flagged(connect(t, f.share())), statusInvalidParameter},
		{"the extension, and an offset at its last two bytes", inside, statusInvalidParameter},
		{"an empty path", connect(t, ""), statusInvalidParameter},
		{`\\server\`, connect(t, `\\nas\`), statusInvalidParameter},
		{`\\server`, connect(t, `\\nas`), statusInvalidParameter},
		{`\\\share`, connect(t, `\\`+f.share()[len(`\\nas`):]), statusInvalidParameter},
		{`\server\share`, connect(t, f.share()[1:]), statusInvalidParameter},
		{`server\share`, connect(t, f.share()[2:]), statusInvalidParameter},
		{`\\server\share\directory`, connect(t, f.share()+`\directory`), statusInvalidParameter},
	} {
		s := f.state(protocol.SessionAuthenticated, sealed())
		rep, made := f.run(t, s, f.signedIn(), c.msg)
		if rep.Status != c.want || (c.want != 0 && made != nil) {
			t.Errorf("%s: status %#x after the calls %v; want %#x, and no call where it is refused", c.name, uint32(rep.Status), made, uint32(c.want))
		}
		if rep.Status != 0 {
			f.leftNothing(t, c.name, s)
		}
		s.Session.Trees.RemoveAll()
	}
}

// Flags is reserved before 3.1.1, so its extension bit moves no path there.
func TestAnOlderDialectsTreeConnectHasNoExtension(t *testing.T) {
	f := newTrees(t, memory.New)
	msg := connect(t, f.share())
	msg[64+2] = 0x04
	s := f.state(protocol.SessionAuthenticated, dialect(0x0302))
	if rep, _ := f.runAt(t, 0x0302, s, f.signedIn(), msg); rep.Status != 0 {
		t.Errorf("status %#x at 3.0.2 with bit 4 of the reserved field, want success", uint32(rep.Status))
	}
}

// The longest path a client may send is looked up: a server's name of 255
// characters, one UTF-16 unit each, and a share's of 80, two units each.
func TestTheLongestPathIsLookedUp(t *testing.T) {
	f := newTrees(t, memory.New)
	s := f.state(protocol.SessionAuthenticated, sealed())
	path := `\\` + strings.Repeat("s", 255) + `\` + strings.Repeat("\U0001F4C1", 80)
	if rep, _ := f.run(t, s, f.signedIn(), connect(t, path)); rep.Status != statusBadNetworkName {
		t.Errorf("status %#x, want %#x: no share has the name", uint32(rep.Status), uint32(statusBadNetworkName))
	}
}

// The reply's maximal access is the one Root answers its caller, here one a
// read-only share narrows, and the tree keeps what StatFS answers of the
// share: its ID, its name, its files' high half, its fold and its name rule.
func TestATreeHoldsWhatTheServiceAnswers(t *testing.T) {
	f := newTrees(t, memory.NewCaseInsensitive)
	f.Mem.ReadOnly(t, f.Mem.Store.Share.ID)
	root, info, err := f.Mem.Root(t.Context(), f.signedIn(), vfs.ShareRef{Name: f.Mem.Store.Share.Name})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := f.Mem.StatFS(t.Context(), f.signedIn(), root)
	if err != nil {
		t.Fatal(err)
	}
	const readData, writeData = 0x1, 0x2
	if info.MaximalAccess&(readData|writeData) != readData || fs.FileIDHigh == 0 || fs.Capabilities.Fold != vfs.FoldUpcase || fs.Capabilities.Names == 0 {
		t.Fatalf("the share answers access %#x and %+v; want one that may read and not write, and each fact set", uint32(info.MaximalAccess), fs)
	}
	s := f.state(protocol.SessionAuthenticated, sealed())
	rep, _ := f.run(t, s, f.signedIn(), connect(t, f.share()))
	if res := connected(t, rep, s); res.MaximalAccess != uint32(info.MaximalAccess) {
		t.Errorf("the reply's maximal access is %#x, want Root's %#x", res.MaximalAccess, uint32(info.MaximalAccess))
	}
	tree := *s.Tree
	if tree.Share != f.Mem.Store.Share.ID || tree.Name != f.Mem.Store.Share.Name || !slices.Equal(tree.Root, root) || tree.Pipe {
		t.Errorf("the tree is of share %v, %q, at %x, a pipe's: %t; want %v, %q, at %x, a share's", tree.Share, tree.Name, tree.Root, tree.Pipe, f.Mem.Store.Share.ID, f.Mem.Store.Share.Name, root)
	}
	if tree.FileIDHigh != fs.FileIDHigh || tree.Fold != fs.Capabilities.Fold || tree.Names != fs.Capabilities.Names {
		t.Errorf("the tree keeps %#x, fold %v, names %v; want StatFS's %#x, %v, %v", tree.FileIDHigh, tree.Fold, tree.Names, fs.FileIDHigh, fs.Capabilities.Fold, fs.Capabilities.Names)
	}
}

// An encrypting share takes any client that can encrypt, whether or not its
// session does, and refuses one that cannot.
func TestAnEncryptingShareNeedsAClientThatCanEncrypt(t *testing.T) {
	f := newTrees(t, memory.New)
	f.Mem.SMBFlags(t, f.Mem.Store.Share.ID, vfs.SMBEncrypt)
	const capEncryption = 0x40 // SMB2_GLOBAL_CAP_ENCRYPTION
	gcm := []protocol.Cipher{protocol.CipherAES256GCM}
	for _, c := range []struct {
		name    string
		dialect uint16
		asked   uint32
		ciphers []protocol.Cipher
		want    core.Status
	}{
		{"2.1, whatever it asks", 0x0210, capEncryption, gcm, statusAccessDenied},
		{"3.0 without the capability", 0x0300, 0, gcm, statusAccessDenied},
		{"3.0 with it", 0x0300, capEncryption, nil, 0},
		{"3.0.2 without the capability", 0x0302, 0, gcm, statusAccessDenied},
		{"3.0.2 with it", 0x0302, capEncryption, nil, 0},
		{"3.1.1 sharing no cipher", 0x0311, capEncryption, nil, statusAccessDenied},
		{"3.1.1 sharing one", 0x0311, 0, gcm, 0},
	} {
		s := f.state(protocol.SessionAuthenticated, protocol.NewNegotiated(c.dialect, protocol.Client{Capabilities: c.asked}, c.ciphers, nil))
		rep, _ := f.run(t, s, f.signedIn(), connect(t, f.share()))
		if rep.Status != c.want {
			t.Errorf("%s: status %#x, want %#x", c.name, uint32(rep.Status), uint32(c.want))
		}
		if rep.Status != 0 {
			f.leftNothing(t, c.name, s)
			continue
		}
		if !s.Tree.Encrypt {
			t.Errorf("%s: its tree does not require encryption", c.name)
		}
		s.Session.Trees.RemoveAll()
	}
}

// Each flag of a share's policy is reported by its own bits of MS-SMB2 2.2.10,
// the availability ones from 3.0 on, and nothing else is.
func TestATreeConnectReportsTheSharesFlags(t *testing.T) {
	f := newTrees(t, memory.New)
	for _, c := range []struct {
		name               string
		flags              vfs.SMBFlags
		shareFlags         uint32
		capabilities       uint32 // from 3.0 on
		encrypt, available bool
	}{
		{"none", 0, 0, 0, false, false},
		{"encrypt", vfs.SMBEncrypt, 0x8000, 0, true, false},
		{"continuously available", vfs.SMBContinuouslyAvailable, 0, 0x10 | 0x40, false, true},
		{"guest", vfs.SMBGuest, 0, 0, false, false},
		{"access-based enumeration", vfs.SMBAccessBasedEnumeration, 0x0800, 0, false, false},
	} {
		f.Mem.SMBFlags(t, f.Mem.Store.Share.ID, c.flags)
		for _, d := range []uint16{0x0210, 0x0300, 0x0311} {
			if d == 0x0210 && c.encrypt {
				continue // refused: 2.1 cannot encrypt
			}
			s := f.state(protocol.SessionAuthenticated, dialect(d, protocol.CipherAES128GCM))
			rep, _ := f.run(t, s, f.signedIn(), connect(t, f.share()))
			res := connected(t, rep, s)
			capabilities := c.capabilities
			if d == 0x0210 {
				capabilities = 0
			}
			if res.ShareType != 1 || res.ShareFlags != c.shareFlags || res.Capabilities != capabilities {
				t.Errorf("%s at %#x: type %d, flags %#x, capabilities %#x; want 1, %#x, %#x", c.name, d, res.ShareType, res.ShareFlags, res.Capabilities, c.shareFlags, capabilities)
			}
			if s.Tree.Encrypt != c.encrypt || s.Tree.Available != c.available {
				t.Errorf("%s at %#x: the tree's encryption %t, availability %t; want %t, %t", c.name, d, s.Tree.Encrypt, s.Tree.Available, c.encrypt, c.available)
			}
			s.Session.Trees.RemoveAll()
		}
	}

	// A client that asks for no persistent handle is told of availability too.
	f.Mem.SMBFlags(t, f.Mem.Store.Share.ID, vfs.SMBContinuouslyAvailable)
	s := f.state(protocol.SessionAuthenticated, protocol.NewNegotiated(0x0311, protocol.Client{}, nil, nil))
	rep, _ := f.run(t, s, f.signedIn(), connect(t, f.share()))
	if res := connected(t, rep, s); res.Capabilities != 0x10|0x40 {
		t.Errorf("a 3.1.1 client that asks for no capability: capabilities %#x, want 0x50", res.Capabilities)
	}
	s.Session.Trees.RemoveAll()
}

// A share whose policy asks for a Kerberos ticket refuses a session signed in
// with a password, STATUS_ACCESS_DENIED.
func TestAShareThatAsksForATicketRefusesAPassword(t *testing.T) {
	f := newTrees(t, memory.New)
	f.Mem.Admit(t, f.Mem.Store.Share.ID, memory.Policy{MinProof: "ticket"})
	for proof, want := range map[vfs.ProofKind]core.Status{vfs.ProofTicket: 0, vfs.ProofSecret: statusAccessDenied} {
		c := f.signedIn()
		c.Identity.Proof = proof
		s := f.state(protocol.SessionAuthenticated, sealed())
		if rep, _ := f.run(t, s, c, connect(t, f.share())); rep.Status != want {
			t.Errorf("a session proved by %v: status %#x, want %#x", proof, uint32(rep.Status), uint32(want))
		}
		s.Session.Trees.RemoveAll()
	}
}

// An error of either call is answered its status and leaves no tree, one after
// Root succeeded included. A share removed since its name was read is no share.
func TestAFailedCallConnectsNoTree(t *testing.T) {
	f := newTrees(t, memory.New)
	for _, c := range []struct {
		name string
		op   vfs.Op
		err  error
		want core.Status
	}{
		{"Root refused", vfs.OpRoot, vfs.ErrAccess, statusAccessDenied},
		{"Root of a share being removed", vfs.OpRoot, vfs.ErrStale, statusBadNetworkName},
		{"StatFS refused", vfs.OpStatFS, vfs.ErrAccess, statusAccessDenied},
		{"StatFS of a share being removed", vfs.OpStatFS, vfs.ErrStale, statusBadNetworkName},
	} {
		s := f.state(protocol.SessionAuthenticated, sealed())
		f.Faults.Fail(c.op, c.err)
		if rep, _ := f.run(t, s, f.signedIn(), connect(t, f.share())); rep.Status != c.want {
			t.Errorf("%s: status %#x, want %#x", c.name, uint32(rep.Status), uint32(c.want))
		}
		f.leftNothing(t, c.name, s)
	}
}

// A session past its trees, or a pool with room for no more, is
// STATUS_INSUFFICIENT_RESOURCES, and connects once a disconnect gives the
// room back.
func TestATreeConnectPastTheRoomIsRefused(t *testing.T) {
	f := newTrees(t, memory.New)
	f.pool = resources.NewBudget("connection", 512) // one tree (RFC 24 section 4.5)
	s := f.state(protocol.SessionAuthenticated, sealed())
	rep, _ := f.run(t, s, f.signedIn(), connect(t, f.share()))
	connected(t, rep, s)
	first := s.Tree
	if rep, _ = f.run(t, s, f.signedIn(), connect(t, `\\nas\IPC$`)); rep.Status != statusInsufficientResources || s.Tree != first {
		t.Errorf("a second tree: status %#x, the chain's tree %+v; want %#x and the first, %+v", uint32(rep.Status), s.Tree, uint32(statusInsufficientResources), first)
	}
	if rep, _ = f.run(t, s, f.signedIn(), disconnect); rep.Status != 0 {
		t.Fatalf("the first tree's disconnect: status %#x", uint32(rep.Status))
	}
	rep, _ = f.run(t, s, f.signedIn(), connect(t, `\\nas\IPC$`))
	connected(t, rep, s)
	if s.Tree.ID != 2 {
		t.Errorf("the next tree has ID %d, want 2: no freed ID is given again", s.Tree.ID)
	}
	s.Session.Trees.RemoveAll()
}

// A disconnect makes no service call on IPC$ and leaves its chain no tree, so
// a member after it that needs one is STATUS_NETWORK_NAME_DELETED. Of two
// disconnects of one tree, each in a chain of its own, one succeeds.
func TestATreeIsDisconnectedOnce(t *testing.T) {
	f := newTrees(t, memory.New)
	s := f.state(protocol.SessionAuthenticated, sealed())
	rep, _ := f.run(t, s, f.signedIn(), connect(t, `\\nas\IPC$`))
	connected(t, rep, s)
	if !s.Tree.Pipe || s.Tree.Root != nil || s.Tree.Share != (vfs.ShareID{}) {
		t.Errorf("IPC$'s tree is %+v, want a pipe's, of no share", s.Tree)
	}
	other := &protocol.State{Conn: s.Conn, Session: s.Session, Files: s.Files, Tree: s.Tree}

	rep, made := f.run(t, s, f.signedIn(), disconnect)
	if rep.Status != 0 || made != nil || s.Tree != nil || s.TreeMade {
		t.Errorf("a disconnect: status %#x after the calls %v, the chain's tree %+v, made in it: %t; want success, no call and no tree", uint32(rep.Status), made, s.Tree, s.TreeMade)
	}
	for name, again := range map[string]*protocol.State{"a related member after the disconnect": s, "another disconnect of the tree": other} {
		if rep, _ = f.run(t, again, f.signedIn(), disconnect); rep.Status != statusNetworkNameDeleted {
			t.Errorf("%s: status %#x, want %#x", name, uint32(rep.Status), uint32(statusNetworkNameDeleted))
		}
	}
	if got := f.pool.Reserved(); got != 0 {
		t.Errorf("the pool holds %d bytes after the disconnect, want 0", got)
	}
	if _, err := s.Files.Add(protocol.Open{Tree: 1}); !errors.Is(err, core.ErrNoTree) {
		t.Errorf("an open of the disconnected tree: %v, want core.ErrNoTree: the FileId table keeps the tree", err)
	}
}
