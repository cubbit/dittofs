package v4

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// smbClient is a call of an SMB client connected on rn's service, made on
// the service directly, as the SMB adapter makes its opens, after the share's
// root is made writable by everyone, so a name in it may be opened for
// delete.
func smbClient(t *testing.T, rn *adaptertest.Runner) vfs.Call {
	t.Helper()
	setFile(t, rn, rn.Mem.Store.Root, vfs.Attrs{}.WithMode(0o777))
	var proto vfs.Protocol
	var recovery vfs.RecoveryKind
	if err := proto.UnmarshalText([]byte("smb")); err != nil {
		t.Fatal(err)
	}
	if err := recovery.UnmarshalText([]byte("reconnect")); err != nil {
		t.Fatal(err)
	}
	c := rn.Mem.Admin()
	c.Caps = vfs.SMBCaps
	c.Session = vfs.SessionRef{ID: 1}
	id, _, err := rn.Mem.Connect(t.Context(), c, vfs.ClientInfo{Protocol: proto, Name: []byte("pc"), Boot: [8]byte{1}, Recovery: recovery}, &vfstest.Callbacks{})
	if err != nil {
		t.Fatalf("the SMB client's Connect: %v", err)
	}
	c.Client = id
	return c
}

// smbOpen opens name in dir as the SMB client c, asking access and denying
// deny, and answers the open, which it leaves open.
func smbOpen(t *testing.T, rn *adaptertest.Runner, c vfs.Call, dir vfs.Handle, name string, access, deny vfs.Access) vfs.OpenRef {
	t.Helper()
	r, err := rn.Mem.Open(t.Context(), c, vfs.OpenRequest{Dir: dir, Name: []byte(name), Disposition: vfs.OpenExisting, Access: access, Deny: deny})
	if err != nil {
		t.Fatalf("the SMB open of %s: %v", name, err)
	}
	return r.Ref
}

// markDeletePending marks the directory h, named name in the share's root,
// delete on close through an SMB open of it, as an SMB client's disposition
// does, and leaves the open open, so the directory stays delete pending.
func markDeletePending(t *testing.T, rn *adaptertest.Runner, smb vfs.Call, name string, h vfs.Handle) {
	t.Helper()
	ref := smbOpen(t, rn, smb, rn.Mem.Store.Root, name, vfs.ReadData|deleteRight, 0)
	yes := true
	if _, err := rn.Mem.SetAttr(t.Context(), smb, vfs.Target{H: h, Open: &ref}, vfs.AttrChange{DeleteOnClose: &yes}); err != nil {
		t.Fatalf("the delete on close of %s: %v", name, err)
	}
}

// refusedWith fails t unless the request rn ran last made one mutating call,
// which the service answered err.
func refusedWith(t *testing.T, rn *adaptertest.Runner, what string, err error) {
	t.Helper()
	if calls := rn.Rec.Calls(); len(calls) != 1 || !errors.Is(calls[0].Err, err) {
		t.Errorf("%s: the calls made are %+v, want one answered %v", what, calls, err)
	}
}

// CREATE, RENAME and REMOVE pass a name that is not UTF-8 to the service
// byte for byte: the directory CREATE makes is found by Lookup of the same
// bytes and is the current filehandle, RENAME moves it to another such name
// and REMOVE removes that one (RFC 21 section 7.3).
func TestNamesPassANameThatIsNotUTF8Through(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	name, other := []byte{0xff, 0xfe, 'n', 0x80}, []byte{0xc3, 0x28}
	args := append(append(words(typeDir), opaque(name)...), fattrVals(nil)...)
	got, st := named(t, rn, rn.Mem.Admin(), 1, root, nil, codeCreate, args, dueCreate)
	if s := statusOf(got); s != statusOK {
		t.Fatalf("CREATE of %x answered %d, want NFS4_OK", name, s)
	}
	if h, _, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), root, name); err != nil || !bytes.Equal(h, st.Cur.FH) {
		t.Errorf("Lookup of %x found %x, %v; want the CREATE's %x", name, h, err, st.Cur.FH)
	}
	if got, _ := named(t, rn, rn.Mem.Admin(), 1, root, root, codeRename, append(opaque(name), opaque(other)...), dueRename); statusOf(got) != statusOK {
		t.Errorf("RENAME of %x to %x answered %x, want NFS4_OK", name, other, got)
	}
	if got, _ := named(t, rn, rn.Mem.Admin(), 1, root, nil, codeRemove, opaque(other), dueUnlink); statusOf(got) != statusOK {
		t.Errorf("REMOVE of %x answered %x, want NFS4_OK", other, got)
	}
	for _, n := range [][]byte{name, other} {
		if _, _, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), root, n); !errors.Is(err, vfs.ErrNotFound) {
			t.Errorf("Lookup of %x after the REMOVE: %v, want ErrNotFound", n, err)
		}
	}
}

// A CREATE, a LINK and a RENAME into a directory an SMB client marked delete
// on close through the service are each its one call, refused
// ErrDeletePending, answered NFS4ERR_ACCESS under every minor version, and add
// no name (RFC 21 sections 11.3 and 11.5).
func TestNamesIntoADeletePendingDirectoryAreAccess(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	doomed := newDir(t, rn, "doomed")
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	markDeletePending(t, rn, smbClient(t, rn), "doomed", doomed)
	for minor := range core.Version(3) {
		for _, c := range []struct {
			name  string
			code  uint32
			saved vfs.Handle
			args  []byte
			due   adaptertest.Expect
		}{
			{"CREATE", codeCreate, nil, createOf(typeDir, nil, "new", nil), dueCreate},
			{"LINK", codeLink, f, opaque([]byte("new")), dueLink},
			{"RENAME", codeRename, root, append(opaque([]byte("f")), opaque([]byte("new"))...), dueRename},
		} {
			if got, _ := named(t, rn, rn.Mem.Admin(), minor, doomed, c.saved, c.code, c.args, c.due); !bytes.Equal(got, opHead(c.code, statusAccess)) {
				t.Errorf("minor %d: %s into the delete-pending directory answered %x, want NFS4ERR_ACCESS", minor, c.name, got)
			}
			refusedWith(t, rn, c.name, vfs.ErrDeletePending)
		}
	}
	if _, _, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), doomed, []byte("new")); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("a refused change left a name: %v, want ErrNotFound", err)
	}
}

// A REMOVE and a RENAME of a file an SMB open made through the service denies
// delete to are each their one call, refused ErrShareViolation, answered
// NFS4ERR_FILE_OPEN, the file left in place; of a file the read-only marker
// holds, whose refusal the service answers as an AccessError of that cause,
// injected here, NFS4ERR_ACCESS (RFC 21 sections 11.3 and 11.5, RFC 8881
// section 18.25.4).
func TestRemoveAndRenameOfADeniedOrReadOnlyFile(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	denied := newFile(t, rn, "denied", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	smbOpen(t, rn, smbClient(t, rn), root, "denied", vfs.ReadData, deleteRight)
	readOnly := &vfs.AccessError{Cause: vfs.AccessReadOnly}
	for minor := range core.Version(3) {
		for _, c := range []struct {
			name  string
			code  uint32
			saved vfs.Handle
			args  []byte
			due   adaptertest.Expect
		}{
			{"REMOVE", codeRemove, nil, opaque([]byte("denied")), dueUnlink},
			{"RENAME", codeRename, root, append(opaque([]byte("denied")), opaque([]byte("moved"))...), dueRename},
		} {
			if got, _ := named(t, rn, rn.Mem.Admin(), minor, root, c.saved, c.code, c.args, c.due); !bytes.Equal(got, opHead(c.code, statusFileOpen)) {
				t.Errorf("minor %d: %s of a file an open denies delete to answered %x, want NFS4ERR_FILE_OPEN", minor, c.name, got)
			}
			refusedWith(t, rn, c.name, vfs.ErrShareViolation)
			rn.Faults.Fail(c.due.Call, readOnly)
			if got, _ := named(t, rn, rn.Mem.Admin(), minor, root, c.saved, c.code, c.args, c.due); !bytes.Equal(got, opHead(c.code, statusAccess)) {
				t.Errorf("minor %d: %s of a read-only file answered %x, want NFS4ERR_ACCESS", minor, c.name, got)
			}
		}
	}
	if h, _, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), root, []byte("denied")); err != nil || !bytes.Equal(h, denied) {
		t.Errorf("the denied file after its refused changes: %x, %v; want %x", h, err, denied)
	}
}

// An NFS RENAME of a directory holding a file an SMB client has open is
// served, though the same rename by that SMB client is refused: open
// children refuse only an SMB rename, and the adapter adds no check of its
// own (RFC 21 section 7.3).
func TestRenameOfADirectoryHoldingAnOpenFileIsServed(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	d := newDir(t, rn, "moving")
	newIn(t, rn, d, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	smb := smbClient(t, rn)
	smbOpen(t, rn, smb, d, "f", vfs.ReadData, 0)
	if _, err := rn.Mem.Rename(t.Context(), smb, vfs.Target{H: root}, []byte("moving"), root, []byte("smb"), false); !errors.Is(err, vfs.ErrShareViolation) {
		t.Fatalf("the SMB client's rename of the directory: %v, want ErrShareViolation, the open child's refusal", err)
	}
	for minor := range core.Version(3) {
		from, to := []byte("moving"), []byte("moved")
		if minor%2 == 1 {
			from, to = to, from
		}
		if got, _ := named(t, rn, rn.Mem.Admin(), minor, root, root, codeRename, append(opaque(from), opaque(to)...), dueRename); statusOf(got) != statusOK {
			t.Errorf("minor %d: RENAME of the directory holding an open file answered %x, want NFS4_OK", minor, got)
		}
		if h, _, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), root, to); err != nil || !bytes.Equal(h, d) {
			t.Errorf("minor %d: the directory under its new name: %x, %v; want %x", minor, h, err, d)
		}
	}
}

// A transient refusal is NFS4ERR_DELAY, never "no space": ErrDelay of the
// journal's capacity injected on each name operation's one call is
// NFS4ERR_DELAY; ErrNoSpace is NFS4ERR_NOSPC; ErrQuota is NFS4ERR_NOSPC for a
// share-wide or project quota and NFS4ERR_DQUOT for a user or group one (RFC
// 21 sections 9.1 and 11.5).
func TestNameOperationsAnswerCapacityAndQuotaRefusals(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, op := range []struct {
		name  string
		code  uint32
		saved vfs.Handle
		args  []byte
		due   adaptertest.Expect
	}{
		{"CREATE", codeCreate, nil, createOf(typeDir, nil, "d", nil), dueCreate},
		{"LINK", codeLink, f, opaque([]byte("l")), dueLink},
		{"REMOVE", codeRemove, nil, opaque([]byte("f")), dueUnlink},
		{"RENAME", codeRename, root, append(opaque([]byte("f")), opaque([]byte("g"))...), dueRename},
	} {
		for _, c := range []struct {
			name string
			err  error
			want uint32
		}{
			{"a capacity delay", &vfs.Delay{Cause: vfs.DelayCapacity}, statusDelay},
			{"no space", vfs.ErrNoSpace, statusNoSpc},
			{"a share quota", &vfs.QuotaError{Scope: vfs.QuotaShare}, statusNoSpc},
			{"a project quota", &vfs.QuotaError{Scope: vfs.QuotaProject}, statusNoSpc},
			{"a user quota", &vfs.QuotaError{Scope: vfs.QuotaUser}, statusDQuot},
			{"a group quota", &vfs.QuotaError{Scope: vfs.QuotaGroup}, statusDQuot},
		} {
			rn.Faults.Fail(op.due.Call, c.err)
			if got, _ := named(t, rn, rn.Mem.Admin(), 1, root, op.saved, op.code, op.args, op.due); !bytes.Equal(got, opHead(op.code, c.want)) {
				t.Errorf("%s meeting %s answered %x, want %d", op.name, c.name, got, c.want)
			}
		}
	}
}

// CREATE, LINK, REMOVE and RENAME, on either side of RENAME, refuse an empty
// name NFS4ERR_INVAL and "." or ".." NFS4ERR_BADNAME before any call, so no
// name the service reads as the directory or its parent reaches it (RFC 8881
// sections 18.4.3, 18.9.3, 18.25.3 and 18.26.3; RFC 21 section 7.3).
func TestNameOperationsRefuseTheWireNamesBeforeAnyCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, c := range []struct {
		name   string
		status uint32
	}{{"", statusInval}, {".", statusBadName}, {"..", statusBadName}} {
		n := []byte(c.name)
		for _, op := range []struct {
			name  string
			code  uint32
			saved vfs.Handle
			args  []byte
		}{
			{"CREATE", codeCreate, nil, createOf(typeDir, nil, c.name, nil)},
			{"LINK", codeLink, f, opaque(n)},
			{"REMOVE", codeRemove, nil, opaque(n)},
			{"RENAME's old name", codeRename, root, append(opaque(n), opaque([]byte("g"))...)},
			{"RENAME's new name", codeRename, root, append(opaque([]byte("f")), opaque(n)...)},
		} {
			for minor := range core.Version(3) {
				if got, _ := named(t, rn, rn.Mem.Admin(), minor, root, op.saved, op.code, op.args, adaptertest.Expect{}); !bytes.Equal(got, opHead(op.code, c.status)) {
					t.Errorf("minor %d: %s of %q answered %x, want %d", minor, op.name, c.name, got, c.status)
				}
			}
		}
	}
}

// PUTFH then LINK, and PUTFH then RENAME, with no SAVEFH, are
// NFS4ERR_NOFILEHANDLE with no call, under every minor version, NFSv4.0's
// included, whose NFS4ERR_RESTOREFH is RESTOREFH's alone (RFC 8881 section
// 15.1.2.5, RFC 7530 section 13.1.2).
func TestLinkAndRenameWithNothingSavedMakeNoCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for minor := range core.Version(3) {
		c := newCompound(t, rn, rn.Mem.Admin(), minor)
		c.want("PUTFH", codePutFH, opaque(root), statusOK)
		if got := c.do(codeLink, opaque([]byte("l"))); !bytes.Equal(got, opHead(codeLink, statusNoFileHandle)) {
			t.Errorf("minor %d: LINK with nothing saved answered %x, want NFS4ERR_NOFILEHANDLE", minor, got)
		}
		if got := c.do(codeRename, append(opaque([]byte("f")), opaque([]byte("g"))...)); !bytes.Equal(got, opHead(codeRename, statusNoFileHandle)) {
			t.Errorf("minor %d: RENAME with nothing saved answered %x, want NFS4ERR_NOFILEHANDLE", minor, got)
		}
	}
}

// A name operation whose directory handle names a symbolic link is refused by
// its one call for the link's type, and answered from the operation's valid
// errors: LINK NFS4ERR_NOTDIR over NFSv4.0 and NFS4ERR_SYMLINK from NFSv4.1;
// CREATE, REMOVE and RENAME, into the link or out of it, NFS4ERR_NOTDIR under
// every minor version, as their lists hold no NFS4ERR_SYMLINK (RFC 8881
// section 15.2, RFC 7530 section 13.2, RFC 21 section 11.5).
func TestNameOperationsIntoASymlink(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	link := newFile(t, rn, "sl", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("x")})
	f := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for minor := range core.Version(3) {
		linkWant := uint32(statusSymlink)
		if minor == 0 {
			linkWant = statusNotDir
		}
		for _, c := range []struct {
			name       string
			code       uint32
			cur, saved vfs.Handle
			args       []byte
			due        adaptertest.Expect
			want       uint32
		}{
			{"LINK into it", codeLink, link, f, opaque([]byte("n")), dueLink, linkWant},
			{"CREATE in it", codeCreate, link, nil, createOf(typeDir, nil, "n", nil), dueCreate, statusNotDir},
			{"REMOVE from it", codeRemove, link, nil, opaque([]byte("n")), dueUnlink, statusNotDir},
			{"RENAME into it", codeRename, link, root, append(opaque([]byte("f")), opaque([]byte("n"))...), dueRename, statusNotDir},
			{"RENAME out of it", codeRename, root, link, append(opaque([]byte("n")), opaque([]byte("m"))...), dueRename, statusNotDir},
		} {
			if got, _ := named(t, rn, rn.Mem.Admin(), minor, c.cur, c.saved, c.code, c.args, c.due); !bytes.Equal(got, opHead(c.code, c.want)) {
				t.Errorf("minor %d: %s answered %x, want %d", minor, c.name, got, c.want)
			}
		}
	}
}

// CREATE, LINK, REMOVE, RENAME and READLINK are served from NFSv4.0, each
// needs the current filehandle, and none runs while draining; the four that
// change the namespace are cacheable, and READLINK is not (RFC 8881 section
// 18, RFC 21 section 11.5).
func TestTheNameRowsColumns(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, c := range []struct {
		code      uint32
		name      string
		cacheable bool
	}{
		{codeCreate, "CREATE", true}, {codeLink, "LINK", true}, {codeRemove, "REMOVE", true},
		{codeRename, "RENAME", true}, {codeReadLink, "READLINK", false},
	} {
		op := members.Ops[c.code]
		if op == nil {
			t.Errorf("no row serves %s, code %d", c.name, c.code)
			continue
		}
		if op.Name != c.name || op.Versions != (core.Range{First: 0, Last: 2}) || op.Needs != core.NeedsFH || op.Role != core.RoleNone || op.Cacheable != c.cacheable {
			t.Errorf("code %d's row is %s, minor versions %+v, needs %#x, role %d, cacheable %v; want %s, 0 to 2, NeedsFH, none, %v",
				c.code, op.Name, op.Versions, op.Needs, op.Role, op.Cacheable, c.name, c.cacheable)
		}
	}
}

// REMOVE removes an empty directory as it removes a file (RFC 8881 section
// 18.25.3), and a directory that holds a name is refused by its one call,
// ErrNotEmpty, answered NFS4ERR_NOTEMPTY, which REMOVE's valid errors hold,
// the directory left in place (RFC 8881 section 15.2, RFC 21 section 11.5).
func TestRemoveOfADirectory(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	newDir(t, rn, "empty")
	full := newDir(t, rn, "full")
	newIn(t, rn, full, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	if got, _ := named(t, rn, rn.Mem.Admin(), 1, root, nil, codeRemove, opaque([]byte("empty")), dueUnlink); statusOf(got) != statusOK {
		t.Errorf("REMOVE of an empty directory answered %x, want NFS4_OK", got)
	}
	if got, _ := named(t, rn, rn.Mem.Admin(), 1, root, nil, codeRemove, opaque([]byte("full")), dueUnlink); !bytes.Equal(got, opHead(codeRemove, statusNotEmpty)) {
		t.Errorf("REMOVE of a directory holding a name answered %x, want NFS4ERR_NOTEMPTY", got)
	}
	if h, _, err := rn.Mem.Lookup(t.Context(), rn.Mem.Admin(), root, []byte("full")); err != nil || !bytes.Equal(h, full) {
		t.Errorf("the full directory after its refused REMOVE: %x, %v; want %x", h, err, full)
	}
}
