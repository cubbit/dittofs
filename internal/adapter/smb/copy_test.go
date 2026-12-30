package smb_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	cmdQueryInfo = 0x0010

	// The control codes (MS-FSCC 2.3, MS-SMB2 2.2.31).
	resumeKey          = 0x00140078
	copychunk          = 0x001440F2
	duplicateExtents   = 0x00098344
	duplicateExtentsEx = 0x000983E8
	setSparse          = 0x000900C4
	queryRanges        = 0x000940CF
	getObjectID        = 0x0009009C

	statusOverflow      = 0x80000005 // STATUS_BUFFER_OVERFLOW
	statusFileClosed    = 0xC0000128
	statusIODeviceError = 0xC0000185

	readWrite = 0x3 // FILE_READ_DATA and FILE_WRITE_DATA

	ioctlReplyLen = 48 // an IOCTL response's fields, which its output follows (MS-SMB2 2.2.32)
	outputCountAt = 36
	copyReplyLen  = 12 // SRV_COPYCHUNK_RESPONSE (2.2.32.1)
	keyReplyLen   = 32 // SRV_REQUEST_RESUME_KEY_RESPONSE (2.2.32.3)
	objectIDLen   = 64 // FILE_OBJECTID_BUFFER (MS-FSCC 2.1.3.1)
	cloneExLen    = 48 // DUPLICATE_EXTENTS_DATA_EX's StructureSize (2.3.9.2)
)

// mover is a copy or a clone by one control code.
type mover struct {
	name string
	code uint32
	op   vfs.Op // the service's call
	room uint32
	done []byte // the output of one of eight bytes
}

var movers = []mover{
	{"copychunk", copychunk, vfs.OpCopy, copyReplyLen, []byte{1, 0, 0, 0, 0, 0, 0, 0, 8, 0, 0, 0}},
	{"duplicate extents", duplicateExtents, vfs.OpClone, 0, nil},
	{"duplicate extents, extended", duplicateExtentsEx, vfs.OpClone, 0, nil},
}

// source is what m names src by, asked on src's tree: a copy's resume key, or
// a clone's FileId.
func (m mover) source(c *signedIn, src fileID) []byte {
	c.t.Helper()
	if m.op == vfs.OpClone {
		return src[:]
	}
	const keyLen = 24
	r := c.ask(control(resumeKey, src, keyReplyLen, nil))
	if r.Status != statusOK || len(output(r)) < keyLen {
		c.t.Fatalf("a resume key is answered %#x with % x", r.Status, r.Body)
	}
	return bytes.Clone(output(r)[:keyLen])
}

// move asks n bytes moved from from in the source to to in dst.
func (m mover) move(source []byte, dst fileID, from, to, n uint64) message {
	var b []byte
	switch m.code {
	case copychunk:
		b = bytes.Join([][]byte{source, words(1, from, to, n)}, nil) // one chunk (MS-SMB2 2.2.31.1)
	case duplicateExtents:
		b = bytes.Join([][]byte{source, words(from, to, n)}, nil) // MS-FSCC 2.3.7.2
	case duplicateExtentsEx:
		b = bytes.Join([][]byte{words(cloneExLen), source, words(from, to, n, 0)}, nil) // its StructureSize and Flags too (2.3.9.2)
	}
	return control(m.code, dst, m.room, b)
}

func words(vs ...uint64) []byte {
	var b []byte
	for _, v := range vs {
		b = binary.LittleEndian.AppendUint64(b, v)
	}
	return b
}

// output is what an IOCTL's reply carries past its fields.
func output(r reply) []byte {
	if len(r.Body) < ioctlReplyLen {
		return nil
	}
	n := binary.LittleEndian.Uint32(r.Body[outputCountAt:])
	return r.Body[ioctlReplyLen:][:min(int(n), len(r.Body)-ioctlReplyLen)]
}

// Ranges that do not fit the client's buffer are a failure that comes with the
// ranges that do, and a related CLOSE after them closes the chain's file
// (RFC 22 §16.5). Catches a failure that leaves its chain's file open, and an
// error body in place of the ranges.
func TestARelatedCloseAfterRangesThatDoNotFit(t *testing.T) {
	const (
		unit            = 64 << 10 // where a Windows server sees a hole too
		writeAttributes = 0x100
	)
	d, mem := withPassword(t)
	h := put(t, mem, mem.Store.Root, "file", bytes.Repeat([]byte{'d'}, unit))
	if _, err := mem.Write(t.Context(), mem.Admin(), vfs.Anonymous(h), 2*unit, bytes.Repeat([]byte{'d'}, unit), vfs.Unstable); err != nil {
		t.Fatal(err)
	}
	c := signIn(t, mem, d.Budgets)
	c.connect(mem.Store.Share.Name)
	if r := c.ask(control(setSparse, c.open("file", readWrite|writeAttributes), 0, nil)); r.Status != statusOK {
		t.Fatalf("FSCTL_SET_SPARSE is answered %#x", r.Status)
	}

	rs := c.chain(create("file", readWrite), control(queryRanges, chained, 16, words(0, 3*unit)), closing(chained))
	if rs[1].Status != statusOverflow || rs[2].Status != statusOK {
		t.Fatalf("CREATE, the ranges and CLOSE are answered %+v, want STATUS_BUFFER_OVERFLOW between two successes", rs)
	}
	if got, want := output(rs[1]), words(0, unit); !bytes.Equal(got, want) {
		t.Errorf("the ranges that fit are % x, want % x", got, want)
	}
	id, _ := c.created(rs[0])
	if r := c.ask(closing(id)); r.Status != statusFileClosed {
		t.Errorf("a second CLOSE of the chain's file is answered %#x, want STATUS_FILE_CLOSED", r.Status)
	}
}

// A CLOSE related to a CREATE closes its file after a command the server does not serve,
// and is answered a refused CREATE's status, as smbtorture's smb2.compound.related4
// expects (RFC 22 §16.5). Catches a request that cancels the CLOSE after it for being
// refused, and a chain that runs on with no file.
func TestARelatedCloseIsAnsweredForItsChainsFile(t *testing.T) {
	const statusNameNotFound = 0xC0000034 // STATUS_OBJECT_NAME_NOT_FOUND
	d, mem := withPassword(t)
	put(t, mem, mem.Store.Root, "file", []byte("d"))
	c := signIn(t, mem, d.Budgets)
	c.connect(mem.Store.Share.Name)

	rs := c.chain(create("file", readWrite), message{cmdUnserved, nil}, closing(chained))
	if rs[1].Status != statusNotSupported || rs[2].Status != statusOK {
		t.Fatalf("CREATE, a command not served and CLOSE are answered %+v, want STATUS_NOT_SUPPORTED between two successes", rs)
	}
	id, _ := c.created(rs[0])
	if r := c.ask(closing(id)); r.Status != statusFileClosed {
		t.Errorf("a second CLOSE of the chain's file is answered %#x, want STATUS_FILE_CLOSED", r.Status)
	}

	if rs := c.chain(create("gone", readWrite), closing(chained)); rs[0].Status != statusNameNotFound || rs[1].Status != statusNameNotFound {
		t.Errorf("a CREATE of a file that is not there and CLOSE are answered %+v, want STATUS_OBJECT_NAME_NOT_FOUND twice", rs)
	}
}

// A CLOSE that comes plain on the encrypting share its chain connected is refused, and
// hands that on to a related ECHO, which needs no tree and would run (RFC 20 §4.3).
// Catches a chain that runs on past a request the router refused.
func TestARequestTheRouterRefusesFailsItsChain(t *testing.T) {
	d, mem := withPassword(t)
	mem.SMBFlags(t, mem.Store.Share.ID, vfs.SMBEncrypt)
	c := signIn(t, mem, d.Budgets)

	rs := c.chain(message{cmdTreeConnect, treeConnect(`\\nas\` + mem.Store.Share.Name)}, closing(chained), message{cmdEcho, empty})
	if rs[0].Status != statusOK || rs[1].Status != statusAccessDenied || rs[2].Status != statusAccessDenied {
		t.Errorf("TREE_CONNECT, a plain CLOSE and an ECHO are answered %+v, want a success and STATUS_ACCESS_DENIED twice", rs)
	}
}

// A copy or a clone onto a range of the same file that overlaps its source is
// refused, whichever tree each open is on, and changes nothing. One onto a range
// that touches it is made. Catches one file not known as such across trees.
func TestAnOverlapAcrossTrees(t *testing.T) {
	const before = "0123456789abcdef"
	for _, m := range movers {
		t.Run(m.name, func(t *testing.T) {
			d, mem := withPassword(t)
			put(t, mem, mem.Store.Root, "file", []byte(before))
			c := signIn(t, mem, d.Budgets)
			first := c.connect(mem.Store.Share.Name)
			src := m.source(c, c.open("file", readWrite))
			if second := c.connect(mem.Store.Share.Name); second == first {
				t.Fatalf("both trees are %d", first)
			}
			dst := c.open("file", readWrite)
			if r := c.ask(m.move(src, dst, 0, 4, 8)); r.Status != statusInvalidParameter || len(output(r)) != 0 {
				t.Errorf("onto an overlapping range: answered %#x with % x, want STATUS_INVALID_PARAMETER alone", r.Status, r.Body)
			}
			if got := c.read(dst, 16); string(got) != before {
				t.Errorf("onto an overlapping range: the file holds %q, want %q", got, before)
			}
			if r := c.ask(m.move(src, dst, 0, 8, 8)); r.Status != statusOK {
				t.Errorf("onto a range that touches: answered %#x, want success", r.Status)
			}
			if got, want := string(c.read(dst, 16)), "0123456701234567"; got != want {
				t.Errorf("onto a range that touches: the file holds %q, want %q", got, want)
			}
		})
	}
}

// moving is a client with the file src, which holds "content.", open on source
// and dst, which holds "before..", open as dst.
func moving(t *testing.T, m mover) (c *signedIn, source []byte, dst fileID) {
	t.Helper()
	d, mem := withPassword(t)
	put(t, mem, mem.Store.Root, "src", []byte("content."))
	put(t, mem, mem.Store.Root, "dst", []byte("before.."))
	c = signIn(t, mem, d.Budgets)
	c.connect(mem.Store.Share.Name)
	return c, m.source(c, c.open("src", readWrite)), c.open("dst", readWrite)
}

// A copy or a clone the service refuses for its source's missing bytes is
// answered STATUS_IO_DEVICE_ERROR at once and changes nothing (RFC 22 §16.5).
// Catches the refusal held as an outage is.
func TestAnIncompleteSourceIsRefusedAtOnce(t *testing.T) {
	for _, m := range movers {
		t.Run(m.name, func(t *testing.T) {
			c, src, dst := moving(t, m)
			c.Faults.Fail(m.op, vfs.ErrIncomplete)
			if r := c.ask(m.move(src, dst, 0, 0, 8)); r.Status != statusIODeviceError || r.Flags&flagAsyncCommand != 0 {
				t.Errorf("answered %#x with flags %#x, want STATUS_IO_DEVICE_ERROR in the sync form, with no interim", r.Status, r.Flags)
			}
			if got := c.read(dst, 8); string(got) != "before.." {
				t.Errorf("the destination holds %q, want it unchanged", got)
			}
		})
	}
}

// A copy or a clone that lasts is put off with an interim, and its own reply
// follows once it is made. A CANCEL between the two changes neither, since the
// service is past stopping. Catches one reported cancelled and made.
func TestACopyThatLastsKeepsItsReply(t *testing.T) {
	for _, m := range movers[:2] { // each waits a second for its interim
		t.Run(m.name, func(t *testing.T) {
			c, src, dst := moving(t, m)
			hold := c.Faults.Hold(m.op)
			t.Cleanup(hold.Release)
			interim := c.ask(m.move(src, dst, 0, 0, 8))
			if interim.Status != statusPending || interim.Flags&flagAsyncCommand == 0 {
				t.Fatalf("answered %#x with flags %#x, want STATUS_PENDING in the async form", interim.Status, interim.Flags)
			}
			cancel := smbclient.Request{Command: cmdCancel, Flags: flagAsyncCommand, Async: interim.Async, Session: c.ID, Body: empty}
			echo := c.Request(cmdEcho, empty...)
			send(t, c.Client, c.Encode(cancel, echo))
			if rs := recv(t, c.Client); len(rs) != 1 || rs[0].ID != echo.ID || rs[0].Status != statusOK { // so the CANCEL before it has run
				t.Fatalf("a CANCEL and an ECHO are answered %+v, want the ECHO's success alone", rs)
			}
			hold.Release()
			rs := recv(t, c.Client)
			if len(rs) != 1 || rs[0].ID != interim.ID || rs[0].Async != interim.Async || rs[0].Flags&flagAsyncCommand == 0 || rs[0].Status != statusOK || !bytes.Equal(output(rs[0]), m.done) {
				t.Errorf("once made, answered %+v, want success with % x under the interim's IDs", rs, m.done)
			}
			if got := c.read(dst, 8); string(got) != "content." {
				t.Errorf("the destination holds %q, want %q", got, "content.")
			}
		})
	}
}

// identity is what a client can learn of which file name is, by each of the
// four answers that say (RFC 22 §9.1).
type identity struct {
	disk     string // QFid: the file's number, its volume's and reserved bytes
	id       string // FileIdInformation: its volume's serial, then its 128-bit ID
	internal string // FileInternalInformation: its number
	object   string // FSCTL_GET_OBJECT_ID: its 128-bit ID, its share's, its own again and none
}

func (c *signedIn) identify(name string) identity {
	c.t.Helper()
	const (
		readAttributes = 0x80
		internalInfo   = 6
		idInfo         = 59
		numberLen      = 8
		idInfoLen      = 24

		structureSize = 41 // MS-SMB2 2.2.37, the one byte of its buffer in it
		typeAt        = 2
		classAt       = 3
		roomAt        = 4
		fileIDAt      = 24
		ofFile        = 1
		infoAt        = 8 // a QUERY_INFO response's buffer (2.2.38)
	)
	id, disk := c.created(c.ask(create(name, readAttributes)))
	info := func(class byte, n int) string {
		b := make([]byte, structureSize)
		binary.LittleEndian.PutUint16(b, structureSize)
		b[typeAt], b[classAt] = ofFile, class
		binary.LittleEndian.PutUint32(b[roomAt:], uint32(n))
		copy(b[fileIDAt:], id[:])
		r := c.ask(message{cmdQueryInfo, b})
		if r.Status != statusOK || len(r.Body) < infoAt+n {
			c.t.Fatalf("information class %d is answered %#x with % x", class, r.Status, r.Body)
		}
		return string(r.Body[infoAt:][:n])
	}
	r := c.ask(control(getObjectID, id, objectIDLen, nil))
	if r.Status != statusOK || len(output(r)) != objectIDLen {
		c.t.Fatalf("FSCTL_GET_OBJECT_ID is answered %#x with % x", r.Status, r.Body)
	}
	return identity{string(disk), info(idInfo, idInfoLen), info(internalInfo, numberLen), string(output(r))}
}

// Every answer that says which file an open is of names the same one, tells
// nothing of the store's own ID, and says the same from a new server over the
// same store. A file on another share differs in its ID's high half (RFC 22
// §9.1). Catches a digest each server makes anew.
func TestAFilesIDsAgreeAndLast(t *testing.T) {
	d, mem := withPassword(t)
	h := put(t, mem, mem.Store.Root, "file", nil)
	file, err := mem.GetAttr(t.Context(), mem.Admin(), h)
	if err != nil {
		t.Fatal(err)
	}
	_, root := mem.AddShare(t, "second", "/second")
	put(t, mem, root, "file", nil)

	c := signIn(t, mem, d.Budgets)
	c.connect(mem.Store.Share.Name)
	got := c.identify("file")
	volume, id, none := got.id[:8], got.id[8:], string(make([]byte, 16))
	share := string(mem.Store.Share.ID[:])
	if got.internal != id[:8] || got.object != id+share+id+none || got.disk != id[:8]+volume+none {
		t.Errorf("the file is % x by its ID, % x by its number, % x by its object ID and % x by QFid; want one file on one volume", got.id, got.internal, got.object, got.disk)
	}
	all := []string{got.disk, got.id, got.internal, got.object}
	for i := range len(file.ID) - 7 {
		for _, a := range all {
			if bytes.Contains([]byte(a), file.ID[i:i+8]) {
				t.Errorf("% x tells bytes %d to %d of the store's ID", a, i, i+8)
			}
		}
	}
	c.connect("second")
	if other := c.identify("file"); other.id[16:] == got.id[16:] {
		t.Errorf("a file on another share is % x, and this one % x: one high half", other.id, got.id)
	}

	if err := c.srv.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	mem = mem.Restart(t)
	c = signIn(t, mem, d.Budgets)
	c.connect(mem.Store.Share.Name)
	if again := c.identify("file"); again != got {
		t.Errorf("after a restart the file is %x, want %x", again, got)
	}
}
