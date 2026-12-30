package node_test

import (
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The rows of RFC 20 section 7.4 and of RFC 22 sections 16.6 and 18 that reach one file, or
// one share, over SMB and over NFS: what is held over one protocol, met over the other.

// What these rows send and read beyond the numbers of each protocol's own.
const (
	op4Close = 4
	op4LockT = 13

	openShareWrite     = 2 // OPEN's share_access and share_deny (RFC 8881 section 18.16.1)
	openDenyWrite      = 2
	nfs4ErrShareDenied = 10015
	lockReadLT         = 1 // READ_LT (section 18.10.1)

	nlmProcShare   = 20 // RFC 1813 section 6
	nlmProcUnshare = 21
	nlmDenyNone    = 0
	nlmDenyWrite   = 2
	nlmAccessRead  = 1
	nlmAccessWrite = 2

	smbShareRead = 1 // a CREATE's ShareAccess (MS-SMB2 2.2.13)
	smbExclusive = 2 // a LOCK element's flags (2.2.26.1)
	smbUnlock    = 4
	smbFailNow   = 0x10
	smbRead      = 1 // a lease's states (2.2.13.2.8)
	smbHandle    = 2
)

// crossNode is a node that serves its share over SMB, to smbUser, and over NFS, to root,
// with a client of each version and a lock manager.
type crossNode struct {
	*smbNode
	nfs3 *v3Client
	nfs4 *peer
	nlm  *lockMgr
}

func newCrossNode(t *testing.T) *crossNode {
	t.Helper()
	adaptertest.CheckLeaks(t, nil)
	n := &crossNode{smbNode: buildSMBNode(t, adapterRows("adapters.nfs", true, 0), nil)}
	n.nfs3, n.nfs4 = n.v3(t), newPeer(t, nfsAt(t, n.h), "cross", false)
	n.nlm = &lockMgr{c: n.v3(t).c, name: "cross-host"}
	return n
}

// opens4 opens fh over NFSv4.1 for access, denying deny, and returns the status and, on a
// success, the open's stateid.
func (n *crossNode) opens4(t *testing.T, fh vfs.Handle, access, deny uint32) (uint32, []byte) {
	t.Helper()
	const denyAt = 12 // openFH's, which it leaves none
	op := openFH(n.nfs4.clientID, "cross", access, openWantNone)
	binary.BigEndian.PutUint32(op[denyAt:], deny)
	st, r := n.nfs4.do(t, "OPEN", putFH(fh), op)
	if st != nfsOK {
		return st, nil
	}
	open, _, _ := openResult(t, r, "OPEN")
	return st, open
}

// closes4 closes open, fh's (RFC 8881 section 18.2.1).
func (n *crossNode) closes4(t *testing.T, fh vfs.Handle, open []byte) {
	t.Helper()
	var w nfswire.Writer
	w.Uint32(op4Close)
	w.Uint32(0) // seqid: NFSv4.1 ignores it
	w.Fixed(open)
	if st, _ := n.nfs4.do(t, "CLOSE", putFH(fh), w.Bytes()); st != nfsOK {
		t.Fatalf("an NFSv4 CLOSE: status %d, want NFS4_OK", st)
	}
}

// writes3 is the status of an NFSv3 WRITE of p at off.
func (n *crossNode) writes3(t *testing.T, fh vfs.Handle, off uint64, p []byte) uint32 {
	t.Helper()
	st, _, err := n.nfs3.write(durWithin(t), fh, off, p, fileSync)
	if err != nil {
		t.Fatalf("an NFSv3 WRITE: %v", err)
	}
	return st
}

// lockT is LOCKT4args of a lock of typ on the first nlmRangeLen bytes (RFC 8881 section
// 18.11.1).
func lockT(typ uint32, clientID uint64, owner string) []byte {
	var w nfswire.Writer
	w.Uint32(op4LockT)
	w.Uint32(typ)
	w.Uint64(0)
	w.Uint64(nlmRangeLen)
	w.Uint64(clientID)
	w.String(owner)
	return w.Bytes()
}

// share sends proc, a SHARE or an UNSHARE of fh for access, denying mode (RFC 1813 sections
// 6.3.8 and 6.3.9).
func (m *lockMgr) share(t *testing.T, proc uint32, fh vfs.Handle, mode, access uint32) uint32 {
	t.Helper()
	args := append(xdrOpaque(nlmCookie), xdrOpaque([]byte(m.name))...)
	args = append(append(args, xdrOpaque(fh)...), xdrOpaque([]byte("cross"))...)
	return m.do(t, proc, append(args, xdrWords(mode, access, 0)...)) // no reclaim
}

// smbSharing is an smbOpenBody whose open shares only what share names.
func smbSharing(path string, share byte) []byte {
	const shareAt = 32
	b := smbOpenBody(path)
	b[shareAt] = share
	return b
}

// closes closes o, before the first of sends on its connection (MS-SMB2 2.2.15).
func (o *smbOpen) closes(t *testing.T) {
	t.Helper()
	const size = 24
	o.does(t, smbClose, append([]byte{size, 0, 0, 0, 0, 0, 0, 0}, o.id...))
}

// locks sends a LOCK of one element, the first nlmRangeLen bytes of o's file, of flags
// (MS-SMB2 2.2.26).
func (o *smbOpen) locks(t *testing.T, flags byte) *smbSent {
	t.Helper()
	return o.sends(t, smbLock, 1, smbLockBody(o.id, 0, 0, flags))
}

// smbLockBody is the body of a LOCK of one element, nlmRangeLen bytes at off, of flags.
// sequence is its place in the open's lock replay, 0 for none.
func smbLockBody(id []byte, sequence uint32, off uint64, flags byte) []byte {
	const size = 48
	le := binary.LittleEndian
	b := append(le.AppendUint32([]byte{size, 0, 1, 0}, sequence), id...)
	b = le.AppendUint64(le.AppendUint64(b, off), nlmRangeLen)
	return append(b, flags, 0, 0, 0, 0, 0, 0, 0)
}

// keeps acknowledges the break of the lease whose key is path, leaving it states (MS-SMB2
// 2.2.24.2).
func (o *smbOpen) keeps(t *testing.T, path string, states uint32) {
	t.Helper()
	const size = 36
	key := smbLeaseKey(path)
	b := append([]byte{size, 0, 0, 0, 0, 0, 0, 0}, key[:]...)
	b = binary.LittleEndian.AppendUint32(b, states)
	o.does(t, smbOplockBreak, append(b, make([]byte, 8)...)) // LeaseDuration
}

// RFC 22 section 16.6's byte-range locks, and RFC 21 section 13's "§6.1 NLM against SMB" and
// "§5.5, §6.1 conflict holder": a range locked over NLM refuses an SMB lock and takes an SMB
// WRITE, since NFS's locks are advisory. One locked over SMB refuses an NLM and an NFSv4
// lock and an NFSv3 WRITE into it, and names to NFSv4 a holder of client 0 and no owner.
// Catches a conflict decided within one protocol, an advisory lock made mandatory, and an
// SMB holder shown as an NFS client.
func TestALockHeldOverOneProtocolIsMetOverTheOther(t *testing.T) {
	n := newCrossNode(t)
	f := n.file(t, "f")
	st, open := n.opens4(t, f.Handle, openShareRead|openShareWrite, 0)
	if st != nfsOK {
		t.Fatalf("an NFSv4 OPEN: status %d, want NFS4_OK", st)
	}
	o := n.open(t, n.sh, "f")
	r, data := nlmRange{fh: f.Handle, svid: 1, oh: "cross", n: nlmRangeLen}, make([]byte, nlmRangeLen)

	byNLM := func(want uint32, what string) {
		t.Helper()
		if got := n.nlm.lock(t, r, false, false); got != want {
			t.Fatalf("%s was answered %d, want %d", what, got, want)
		}
	}
	byNLM(nlmStatGranted, "an NLM LOCK of a free range")
	o.locks(t, smbExclusive|smbFailNow).atOnce(t, "an SMB LOCK of a range NLM holds", smbLockNotGranted)
	o.writes(t, 0, data, false).atOnce(t, "an SMB WRITE into a range NLM holds", smbOK)
	if got := n.nlm.unlock(t, r); got != nlmStatGranted {
		t.Fatalf("an NLM UNLOCK was answered %d, want NLM4_GRANTED", got)
	}
	o.locks(t, smbExclusive|smbFailNow).atOnce(t, "an SMB LOCK of a range NLM let go", smbOK)

	byNLM(nlmStatDenied, "an NLM LOCK of a range SMB holds")
	if st := n.writes3(t, f.Handle, 0, data); st != nfs3ErrAcces {
		t.Errorf("an NFSv3 WRITE into a range SMB holds: status %d, want NFS3ERR_ACCES", st)
	}
	if st := n.writes3(t, f.Handle, nlmRangeLen, data); st != nfsOK {
		t.Errorf("an NFSv3 WRITE past a range SMB holds: status %d, want NFS3_OK", st)
	}
	const owner = "cross-lock"
	for what, op := range map[string][]byte{
		"LOCK":  lockNew(lockWriteLT, 0, nlmRangeLen, open, n.nfs4.clientID, owner),
		"LOCKT": lockT(lockWriteLT, n.nfs4.clientID, owner),
	} {
		st, r := n.nfs4.do(t, what, putFH(f.Handle), op)
		if st != nfs4ErrDenied {
			t.Errorf("an NFSv4 %s of a range SMB holds: status %d, want NFS4ERR_DENIED", what, st)
			continue
		}
		off, length, typ, client := u64(t, r, what), u64(t, r, what), u32(t, r, what), u64(t, r, what) // LOCK4denied
		if holder, err := r.Opaque(); err != nil || off != 0 || length != nlmRangeLen || typ != lockWriteLT || client != 0 || len(holder) != 0 {
			t.Errorf("an NFSv4 %s is denied by a lock of type %d of %d bytes at %d, of client %#x and owner %q, %v; want the SMB lock's %d bytes at 0, of client 0 and no owner",
				what, typ, length, off, client, holder, err, nlmRangeLen)
		}
	}

	o.locks(t, smbUnlock).atOnce(t, "an SMB unlock", smbOK)
	if st := n.writes3(t, f.Handle, 0, data); st != nfsOK {
		t.Errorf("an NFSv3 WRITE into a range SMB let go: status %d, want NFS3_OK", st)
	}
	if st, _ := n.nfs4.do(t, "LOCKT", putFH(f.Handle), lockT(lockWriteLT, n.nfs4.clientID, owner)); st != nfsOK {
		t.Errorf("an NFSv4 LOCKT of a range SMB let go: status %d, want NFS4_OK", st)
	}
	byNLM(nlmStatGranted, "an NLM LOCK of a range SMB let go")
}

// RFC 22 section 16.6's deny modes, and RFC 20 section 7.4's NFS write against one: an SMB
// open that shares only reading refuses an NFSv4 OPEN to write, an NFSv3 WRITE and an NLM
// SHARE to write, and an NFSv4 open or an NLM share that denies writing refuses an SMB
// CREATE to write. Each succeeds once what denied it is closed. Catches a deny mode one
// protocol alone keeps.
func TestADenyModeOfOneProtocolIsMetOverTheOther(t *testing.T) {
	n := newCrossNode(t)
	f := n.file(t, "f")
	writers := func(when string, st4, st3, stNLM uint32) {
		t.Helper()
		if st, _ := n.opens4(t, f.Handle, openShareWrite, 0); st != st4 {
			t.Errorf("%s, an NFSv4 OPEN to write: status %d, want %d", when, st, st4)
		}
		if st := n.writes3(t, f.Handle, 0, []byte("x")); st != st3 {
			t.Errorf("%s, an NFSv3 WRITE: status %d, want %d", when, st, st3)
		}
		if st := n.nlm.share(t, nlmProcShare, f.Handle, nlmDenyNone, nlmAccessWrite); st != stNLM {
			t.Errorf("%s, an NLM SHARE to write was answered %d, want %d", when, st, stNLM)
		}
	}
	denies := n.open(t, n.sh, "warm-up").also(t, smbSharing("f", smbShareRead))
	writers("beside an SMB open that shares only reading", nfs4ErrShareDenied, nfs3ErrAcces, nlmStatDenied)
	denies.closes(t)
	writers("once it is closed", nfsOK, nfsOK, nlmStatGranted)

	o := n.open(t, n.sh, "warm-up")
	creates := func(name, when string, status uint32) {
		t.Helper()
		o.sends(t, smbCreate, 1, smbOpenBody(name)).atOnce(t, when+", an SMB CREATE to write", status)
	}
	by4, byNLM := n.file(t, "by4"), n.file(t, "byNLM")
	st, open := n.opens4(t, by4.Handle, openShareRead, openDenyWrite)
	if st != nfsOK {
		t.Fatalf("an NFSv4 OPEN that denies writing: status %d, want NFS4_OK", st)
	}
	creates("by4", "beside an NFSv4 open that denies writing", smbSharingViolation)
	n.closes4(t, by4.Handle, open)
	creates("by4", "once the NFSv4 open is closed", smbOK)

	if st := n.nlm.share(t, nlmProcShare, byNLM.Handle, nlmDenyWrite, nlmAccessRead); st != nlmStatGranted {
		t.Fatalf("an NLM SHARE that denies writing was answered %d, want NLM4_GRANTED", st)
	}
	creates("byNLM", "beside an NLM share that denies writing", smbSharingViolation)
	if st := n.nlm.share(t, nlmProcUnshare, byNLM.Handle, nlmDenyWrite, nlmAccessRead); st != nlmStatGranted {
		t.Fatalf("an NLM UNSHARE was answered %d, want NLM4_GRANTED", st)
	}
	creates("byNLM", "once the NLM share is let go", smbOK)
}

// RFC 22 section 18's "§6.3 handle before sharing, NFS": an SMB open that shares only
// reading, under a lease that caches its handle, has an NFSv4 OPEN to write and an NFSv3
// WRITE told to come back while the lease is broken. Each succeeds if the client then closes
// the file, and is refused only if it keeps it open. Catches a call refused by a deny mode
// that only a cached handle held.
func TestAnNFSCallBreaksACachedSMBHandleBeforeItIsRefused(t *testing.T) {
	n := newCrossNode(t)
	holder := n.open(t, n.sh, "warm-up")
	for _, c := range []struct {
		what    string
		send    func(fh vfs.Handle) uint32
		refused uint32
	}{
		{"an NFSv4 OPEN to write", func(fh vfs.Handle) uint32 {
			st, _ := n.opens4(t, fh, openShareWrite, 0)
			return st
		}, nfs4ErrShareDenied},
		{"an NFSv3 WRITE", func(fh vfs.Handle) uint32 { return n.writes3(t, fh, 0, []byte("x")) }, nfs3ErrAcces},
	} {
		for _, inUse := range []bool{false, true} {
			name := fmt.Sprint("f", c.refused, inUse)
			f := n.file(t, name)
			answers := func(when string, want uint32) {
				t.Helper()
				if st := c.send(f.Handle); st != want {
					t.Fatalf("%s %s: status %d, want %d", c.what, when, st, want)
				}
			}
			open, got := holder.leases(t, name, smbSharing(name, smbShareRead))
			if got != smbReadWriteHandle {
				t.Fatalf("the lease on %s is granted the states %#x, want all three", name, got)
			}
			answers("beside a cached handle", nfsJukebox)
			left := holder.broken(t, name)
			if left&smbHandle != 0 {
				t.Fatalf("%s breaks the lease to %#x, which still caches the handle", c.what, left)
			}
			answers("while the lease is being broken", nfsJukebox)
			if !inUse {
				open.closes(t)
				answers("once the cached handle is closed", nfsOK)
				continue
			}
			holder.keeps(t, name, left)
			answers("beside a handle in use", c.refused)
		}
	}
}

// RFC 20 section 7.4's NFS lock against an SMB lease: an NLM and an NFSv4 lock on a file
// whose lease caches reads are told to come back while it is broken to none, and are granted
// once the client has let it go. Catches a lock granted beside an SMB client that still
// answers reads and locks from its cache.
func TestAnNFSLockBreaksAnSMBLeaseToNone(t *testing.T) {
	n := newCrossNode(t)
	holder := n.open(t, n.sh, "warm-up")
	byNLM, by4 := n.file(t, "byNLM"), n.file(t, "by4")
	st, open := n.opens4(t, by4.Handle, openShareRead, 0)
	if st != nfsOK {
		t.Fatalf("an NFSv4 OPEN to read: status %d, want NFS4_OK", st)
	}
	for _, c := range []struct {
		name          string
		send          func() uint32
		later, passes uint32
	}{
		{"byNLM", func() uint32 {
			return n.nlm.lock(t, nlmRange{fh: byNLM.Handle, svid: 1, oh: "cross", n: nlmRangeLen}, false, false)
		}, nlmStatGrace, nlmStatGranted},
		{"by4", func() uint32 {
			st, _ := n.nfs4.do(t, "LOCK", putFH(by4.Handle), lockNew(lockReadLT, 0, nlmRangeLen, open, n.nfs4.clientID, "cross-lock"))
			return st
		}, nfsJukebox, nfsOK},
	} {
		if _, got := holder.leases(t, c.name, smbOpenBody(c.name)); got&smbRead == 0 {
			t.Fatalf("the lease on %s is granted the states %#x, want one that caches reads", c.name, got)
		}
		if st := c.send(); st != c.later {
			t.Fatalf("a lock on %s, whose lease caches reads, was answered %d, want %d", c.name, st, c.later)
		}
		if left := holder.broken(t, c.name); left != 0 {
			t.Fatalf("a lock on %s breaks its lease to %#x, want none", c.name, left)
		}
		if st := c.send(); st != c.later {
			t.Fatalf("a lock on %s, whose lease is being broken, was answered %d, want %d", c.name, st, c.later)
		}
		holder.keeps(t, c.name, 0)
		if st := c.send(); st != c.passes {
			t.Fatalf("a lock on %s, whose lease is let go, was answered %d, want %d", c.name, st, c.passes)
		}
	}
}

// RFC 20 section 7.4's share entry, by TREE_CONNECT: a quiesced share has one wait, with no
// interim reply (RFC 22 section 16.5), until pending_timeout refuses it or the share is
// resumed, and a share whose client rule leaves the machine out refuses it at once, and
// takes it once the rule names it. Catches a TREE_CONNECT that skips the share's own state,
// and one put off with a reply its client does not expect.
func TestShareEntryATreeConnectIsRefused(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	const pending = 2 * time.Second
	n := buildSMBNode(t, holdRows(pending), nil)
	o := n.connect(t, 16).signedIn(t)
	connects := func() *smbSent {
		t.Helper()
		return o.sends(t, smbTreeConnect, 1, smbTreeBody(`\\nas\`+n.sh.Name))
	}
	const frozen = "a quiesced share"
	resume := n.freezes(t)
	s := connects()
	s.outlives(t, frozen, pending-100*time.Millisecond)
	s.atOnce(t, "a TREE_CONNECT to "+frozen, smbFileNotAvailable)
	writeRows(t, n.h, holdRows(10*time.Minute))
	s = connects()
	s.outlives(t, frozen, pending+time.Second)
	resume()
	s.atOnce(t, "a TREE_CONNECT to a share resumed while it waits", smbOK)

	cp := n.h.Store().ControlPlane()
	lab := entity.Netgroup{Name: "lab", Members: []string{"10.0.0.0/8"}}
	if _, err := cp.PutNetgroup(t.Context(), lab, 0); err != nil {
		t.Fatalf("create the netgroup: %v", err)
	}
	pol, err := cp.ExportPolicy(t.Context(), n.sh.ID)
	if err != nil {
		t.Fatalf("read the share's policy: %v", err)
	}
	pol.Clients = []entity.ClientRule{{Match: entity.ClientMatch{Netgroup: lab.Name}, Access: entity.AccessReadWrite}}
	if _, err := cp.PutExportPolicy(t.Context(), pol, pol.Version); err != nil {
		t.Fatalf("restrict the share: %v", err)
	}
	caughtUp(t, n.h)
	connects().atOnce(t, "a TREE_CONNECT from a machine outside the share's netgroup", smbAccessDenied)

	lab, found, err := cp.Netgroup(t.Context(), lab.Name)
	if err != nil || !found {
		t.Fatalf("read the netgroup: found %v, %v", found, err)
	}
	lab.Members = append(lab.Members, "127.0.0.1")
	if _, err := cp.PutNetgroup(t.Context(), lab, lab.Version); err != nil {
		t.Fatalf("add the machine to the netgroup: %v", err)
	}
	caughtUp(t, n.h)
	connects().atOnce(t, "a TREE_CONNECT from a machine the netgroup names", smbOK)
}
