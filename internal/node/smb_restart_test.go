package node_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The rows of RFC 22 sections 16.4 and 18 on what an SMB open is when its client takes it
// back: a persistent one after the node was lost, a durable one from another machine.

// What these rows send and read beyond the other SMB rows' numbers (MS-SMB2 and MS-FSCC).
const (
	smbQueryInfo = 0x0010
	smbSetInfo   = 0x0011

	smbBatch = 0x09 // an oplock level (MS-SMB2 2.2.13)

	smbReadOnly      = 0x00120089 // FILE_GENERIC_READ
	smbReadAndDelete = 0x00130089 // and DELETE
	smbReadAndWrite  = 0x0012019F // FILE_GENERIC_READ and FILE_GENERIC_WRITE

	smbWriteThrough  = 0x2 // CreateOptions, and the bit of FileModeInformation
	smbDeleteOnClose = 0x1000

	smbBasicInfo  = 4  // FileBasicInformation (MS-FSCC 2.4.7)
	smbFileAccess = 8  // FileAccessInformation (2.4.1)
	smbFileMode   = 16 // FileModeInformation (2.4.26)
)

// buildAvailable is an smbNode under rows whose share is continuously available, so that its
// opens may be persistent.
func buildAvailable(t *testing.T, rows map[string]string, opts ...nodetest.Option) *smbNode {
	t.Helper()
	n := buildSMBNode(t, rows, nil, opts...)
	cp := n.h.Store().ControlPlane()
	pol, err := cp.ExportPolicy(t.Context(), n.sh.ID)
	if err != nil {
		t.Fatalf("read the share's policy: %v", err)
	}
	pol.SMB |= entity.SMBContinuouslyAvailable
	if _, err := cp.PutExportPolicy(t.Context(), pol, pol.Version); err != nil {
		t.Fatalf("make the share continuously available: %v", err)
	}
	caughtUp(t, n.h)
	return n
}

// smbKept asks that the open of a CREATE be kept once its connection ends, through the loss
// of the node too where persistent is set, and calls the CREATE id (MS-SMB2 2.2.13.2.11).
func smbKept(id byte, persistent bool) smbContext {
	const timeout = 120_000 // milliseconds
	b := binary.LittleEndian.AppendUint32(nil, timeout)
	b = append(b, keptFlags(persistent)...)
	return smbContext{"DH2Q", append(append(b, make([]byte, 8)...), smbCreateID(id)...)}
}

// smbTaken takes back o, the open of a CREATE that asked smbKept of id and persistent (MS-SMB2
// 2.2.13.2.12).
func smbTaken(o *smbOpen, id byte, persistent bool) smbContext {
	return smbContext{"DH2C", append(append(bytes.Clone(o.id), smbCreateID(id)...), keptFlags(persistent)...)}
}

func smbCreateID(id byte) []byte { return append(make([]byte, 15), id) }

func keptFlags(persistent bool) []byte {
	if persistent {
		return []byte{2, 0, 0, 0}
	}
	return make([]byte, 4)
}

// asked is body, an smbOpenBody, that asks for access, all of it, and for options too.
func asked(body []byte, access, options uint32) []byte {
	const accessAt, optionsAt = 24, 40
	le := binary.LittleEndian
	le.PutUint32(body[accessAt:], access)
	le.PutUint32(body[optionsAt:], le.Uint32(body[optionsAt:])|options)
	return body
}

// recorded is the one open the store holds of f.
func (n *smbNode) recorded(t *testing.T, f vfs.CreateResult) entity.OpenRecord {
	t.Helper()
	recs, err := n.h.Store().Opens().Of(t.Context(), n.sh.ID, f.File.ID)
	if err != nil || len(recs) != 1 {
		t.Fatalf("the store holds the opens %+v, %v; want one", recs, err)
	}
	return recs[0]
}

// "§16.4 persistent state", and "§4.3 session after a restart" on the node's own epoch: the
// node is lost under a persistent open with a lease, a deny mode and two locks. A session of
// the same machine then comes and goes, and the open is taken back. A second client's
// requests read what it still holds. Catches a part of it kept in memory only, and an open
// named by a session's number alone, which a new process counts from 1 again: the adapter's
// own test gives a new session the old one's number, which this process never does.
func TestAPersistentOpenIsAsLeftOnceTheNodeIsBack(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	const second = 100 // where the second lock is
	n := buildAvailable(t, nil)
	f := n.file(t, "disk")
	body := func(kept smbContext) []byte {
		return smbAsking(smbSharing("disk", smbShareRead), smbLeaseLevel, kept, smbLease("disk"))
	}
	lost := n.machine(t, 1, 16).signedIn(t).on(t, n.sh).also(t, body(smbKept(1, true)))
	for _, off := range []uint64{0, second} {
		lost.does(t, smbLock, smbLockBody(lost.id, 0, off, smbExclusive|smbFailNow))
	}
	before := n.recorded(t, f)
	n.crash(t)

	passing := n.machine(t, 1, 16).signedIn(t)
	on := n.machine(t, 1, 16).after(t, passing.ID).on(t, n.sh)
	created := on.does(t, smbCreate, body(smbTaken(lost, 1, true))).Body
	back := on.named(created)
	if got := smbLeased(t, "disk", created); got != smbReadWriteHandle {
		t.Errorf("the open was taken back with the lease states %#x, want %#x", got, smbReadWriteHandle)
	}
	after := n.recorded(t, f)
	if after.ID != before.ID || after.Session.ID != back.ID || after.Session.NodeEpoch <= before.Session.NodeEpoch || after.Session.NodeEpoch != n.h.Node().OpenState().Epoch() {
		t.Errorf("open %d of session %+v is open %d of %+v once taken back, want the same open, of session %d at the node's new epoch", before.ID, before.Session, after.ID, after.Session, back.ID)
	}

	other := n.machine(t, 2, 16).signedIn(t).on(t, n.sh)
	const leased = "a lease the node was lost under"
	reads := other.sends(t, smbCreate, 1, asked(smbOpenBody("disk"), smbReadOnly, 0))
	if left := back.broken(t, "disk"); left != smbRead|smbHandle {
		t.Errorf("a reader's CREATE leaves the lease %#x, want reads and handles", left)
	}
	back.keeps(t, "disk", smbRead|smbHandle)
	reader := other.named(reads.ends(t, leased, smbOK, 0).body)
	writes := other.sends(t, smbCreate, 1, smbOpenBody("disk"))
	if left := back.broken(t, "disk"); left != smbRead {
		t.Errorf("a writer's CREATE leaves the lease %#x, want reads", left)
	}
	back.keeps(t, "disk", smbRead)
	writes.ends(t, leased, smbSharingViolation, 0)
	// The first LOCK takes the last of the lease, which no client acknowledges.
	for _, r := range []struct {
		off    uint64
		status uint32
	}{{0, smbLockNotGranted}, {second, smbLockNotGranted}, {second / 2, smbOK}} {
		reader.sends(t, smbLock, 1, smbLockBody(reader.id, 0, r.off, smbExclusive|smbFailNow)).atOnce(t, "a second client's LOCK beside the two", r.status)
	}
}

// "§6.5 replay", its LOCK step: the node is lost before a client reads the reply to a LOCK of
// its persistent open. The client takes the open back and sends the LOCK again, with the same
// sequence: a success, and one lock is held, gone at one unlock. So too for the LOCK before it.
// Catches a sequence kept in memory only, whose replay meets the lock it took itself, and a
// record that keeps the last one alone.
func TestALockSentAgainOnceTheNodeIsBackIsHeldOnce(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	const (
		sent, next = 1<<4 | 1, 1<<4 | 2 // numbers 1 and 2 of the first place (MS-SMB2 2.2.26)
		last       = 2<<4 | 1           // number 1 of the second
	)
	n := buildAvailable(t, nil)
	n.file(t, "f")
	body := func(kept smbContext) []byte { return smbAsking(smbOpenBody("f"), 0, kept) }
	lost := n.machine(t, 1, 16).signedIn(t).on(t, n.sh).also(t, body(smbKept(1, true)))
	lost.does(t, smbLock, smbLockBody(lost.id, sent, 0, smbExclusive|smbFailNow))
	lost.does(t, smbLock, smbLockBody(lost.id, last, nlmRangeLen, smbExclusive|smbFailNow))
	n.crash(t)

	back := n.machine(t, 1, 16).after(t, lost.ID).on(t, n.sh).also(t, body(smbTaken(lost, 1, true)))
	locks := func(what string, sequence uint32, off uint64, status uint32) {
		t.Helper()
		back.sends(t, smbLock, 1, smbLockBody(back.id, sequence, off, smbExclusive|smbFailNow)).atOnce(t, what, status)
	}
	locks("the last LOCK sent again", last, nlmRangeLen, smbOK)
	locks("the one before it sent again", sent, 0, smbOK)
	locks("a new LOCK of the range it holds", next, 0, smbLockNotGranted)
	back.locks(t, smbUnlock).atOnce(t, "its unlock", smbOK)
	n.open(t, n.sh, "f").locks(t, smbExclusive|smbFailNow).atOnce(t, "a second client's LOCK after one unlock", smbOK)
}

// "§16.4 persistent state", its last step: the node is lost under a persistent delete-on-close
// open, and its client is revoked before it comes back. The open goes, and the file with it.
// Catches a mark kept in memory only, and a file left behind when nobody closes its last open.
func TestADeleteOnCloseOpenOfARevokedClientDeletesItsFile(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	n := buildAvailable(t, nil)
	n.file(t, "temporary")
	if _, err := n.h.Node().Service().SetAttr(t.Context(), rootCall(), vfs.Target{H: n.root}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o777)}); err != nil {
		t.Fatalf("let every caller delete in the share's root: %v", err)
	}
	body := asked(smbOpenBody("temporary"), smbReadAndDelete, smbDeleteOnClose)
	n.machine(t, 1, 16).signedIn(t).on(t, n.sh).also(t, smbAsking(body, 0, smbKept(1, true)))
	n.crash(t)

	svc := n.h.Node().Service()
	looks := func() error {
		_, _, err := svc.Lookup(t.Context(), rootCall(), n.root, []byte("temporary"))
		return err
	}
	if err := looks(); err != nil {
		t.Fatalf("the file, before its client is revoked: %v", err)
	}
	guid := [16]byte{1}
	rec, found, _, err := svc.ClientByName(t.Context(), rootCall(), vfs.ProtocolSMB, guid[:])
	if err != nil || !found {
		t.Fatalf("the machine's record once the node is back: found %v, %v", found, err)
	}
	if err := n.h.Node().OpenState().Clients().Revoke(t.Context(), rec.ID); err != nil {
		t.Fatalf("revoke the machine: %v", err)
	}
	for deadline := time.Now().Add(durBackstop); ; time.Sleep(time.Millisecond) {
		if err = looks(); errors.Is(err, vfs.ErrNotFound) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the file %v after its client was revoked: %v, want it gone", durBackstop, err)
		}
	}
}

// "§6.4 client and name", its byte-range lock and its Mode, and "§16.4 granted access", its
// reconnect: the durable opens of a machine are taken back by the same user on another one.
// The lock is the opens' new client's to let go; an open is write-through as its CREATE or a
// SET_INFO left it, so its WRITE outlives the node; and it may do what its CREATE was granted,
// though the file has been read-only since. Catches a lock left with the old client, a
// mode kept on the session's side, and the caller's rights of now given for the open's.
func TestADurableOpenMovesWithItsLockItsModeAndItsAccess(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	n := buildSMBNode(t, nil, nil)
	files := []struct {
		name    string
		options uint32
		set     []byte // the mode a SET_INFO gives it, nil for none
		mode    uint32 // its mode from then on
		of      vfs.CreateResult
		open    *smbOpen
	}{
		{name: "through from its CREATE", options: smbWriteThrough, mode: smbWriteThrough},
		{name: "through from a SET_INFO", set: []byte{smbWriteThrough, 0, 0, 0}, mode: smbWriteThrough},
		{name: "through no more", options: smbWriteThrough, set: []byte{0, 0, 0, 0}},
	}
	lost := n.machine(t, 1, 16).signedIn(t).on(t, n.sh)
	for i := range files {
		f := &files[i]
		f.of = n.file(t, f.name)
		f.open = lost.also(t, smbAsking(asked(smbOpenBody(f.name), smbReadAndWrite, f.options), smbBatch, smbKept(byte(i+1), false)))
		if f.set != nil {
			f.open.does(t, smbSetInfo, smbSetInfoBody(f.open.id, smbFileMode, f.set))
		}
	}
	locked := files[0]
	granted := locked.open.queries(t, smbFileAccess)
	locked.open.does(t, smbLock, smbLockBody(locked.open.id, 0, 0, smbExclusive|smbFailNow))
	const attributesAt, readOnly = 32, 1
	info := make([]byte, 40)
	info[attributesAt] = readOnly
	locked.open.does(t, smbSetInfo, smbSetInfoBody(locked.open.id, smbBasicInfo, info))

	moved := n.machine(t, 2, 16).after(t, lost.ID).on(t, n.sh)
	for i := range files {
		f := &files[i]
		// What a CREATE that takes an open back asks beside that is ignored (MS-SMB2 3.3.5.9.12).
		f.open = moved.also(t, smbAsking(asked(smbOpenBody(f.name), smbReadOnly, 0), 0, smbTaken(f.open, byte(i+1), false)))
		if got := f.open.queries(t, smbFileMode); got != f.mode {
			t.Errorf("the open %s has the mode %#x once taken back, want %#x", f.name, got, f.mode)
		}
	}
	locked = files[0]
	if got := locked.open.queries(t, smbFileAccess); got != granted {
		t.Errorf("the open's access is %#x once taken back, want the %#x its CREATE was granted", got, granted)
	}
	stranger := n.machine(t, 3, 16).signedIn(t).on(t, n.sh)
	stranger.sends(t, smbCreate, 1, smbOpenBody(locked.name)).atOnce(t, "a CREATE of the file that is read-only now", smbAccessDenied)

	data := []byte("written through an open that moved")
	for _, f := range files {
		f.open.writes(t, 0, data, false).atOnce(t, "a WRITE through the open "+f.name, smbOK)
	}
	locked.open.locks(t, smbUnlock).atOnce(t, "the unlock", smbOK)
	locked.open.sends(t, smbClose, 1, append([]byte{24, 0, 0, 0, 0, 0, 0, 0}, locked.open.id...)).atOnce(t, "the CLOSE", smbOK)
	n.crash(t)
	for _, f := range files {
		if f.mode == smbWriteThrough {
			n.has(t, f.of.Handle, 0, data, "what was written through the open "+f.name)
		}
	}
}

// smbSetInfoBody is the body of a SET_INFO that gives the file of id its information class
// (MS-SMB2 2.2.39).
func smbSetInfoBody(id []byte, class byte, info []byte) []byte {
	const fixed, ofFile = 32, 1
	le := binary.LittleEndian
	b := le.AppendUint32([]byte{fixed + 1, 0, ofFile, class}, uint32(len(info)))
	b = append(b, 64+fixed, 0, 0, 0, 0, 0, 0, 0) // where it is, and no more of what is set
	return append(append(b, id...), info...)
}

// queries is the 4 bytes of the information class of o's file, by a QUERY_INFO (MS-SMB2 2.2.37).
func (o *smbOpen) queries(t *testing.T, class byte) uint32 {
	t.Helper()
	const fixed, ofFile, size = 40, 1, 4
	b := append([]byte{fixed + 1, 0, ofFile, class, size, 0, 0, 0}, make([]byte, 16)...)
	r := o.does(t, smbQueryInfo, append(append(b, o.id...), 0)).Body
	const infoAt = 8 // past the reply's header
	return binary.LittleEndian.Uint32(r[infoAt:])
}
