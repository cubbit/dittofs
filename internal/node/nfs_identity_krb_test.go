package node_test

import (
	"context"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// krbRealm is the realm whose keytab the Kerberos rows' node holds: the
// directory's own, so a ticket's client name maps to the directory's entry,
// and the owner strings' domain, corp.example, follows from it.
const krbRealm = "CORP.EXAMPLE"

// krbNode is an idNode also holding krbRealm's keytab as identity.keytab, its
// directory record accepting a ticket without a PAC, so a ticket of the realm
// names a directory user by its name alone.
type krbNode struct {
	*idNode
	realm *identitytest.Realm
}

// newKrbNode starts the node, the directory's entries added by seed.
func newKrbNode(t *testing.T, seed func(d *identitytest.Directory)) *krbNode {
	t.Helper()
	realm := identitytest.NewRealm(krbRealm, nfsService)
	n := newIDNodeKeytab(t, seed, realm.Keytab())
	putSetting(t, n.h, "identity.directory.require_pac", "false")
	caughtUp(t, n.h)
	return &krbNode{idNode: n, realm: realm}
}

// krb dials the node from the source address from and sets client's context
// up on that connection over a ticket of the realm, destroyed when the test
// ends so its charge is back before the node stops.
func (k *krbNode) krb(t *testing.T, from netip.Addr, client string) *krbCaller {
	t.Helper()
	return k.krbPAC(t, from, client, nil)
}

// krbPAC is krb over a ticket carrying a PAC whose logon information is
// logon, or none for nil.
func (k *krbNode) krbPAC(t *testing.T, from netip.Addr, client string, logon *identitytest.LogonInfo) *krbCaller {
	t.Helper()
	c := k.dialFrom(t, from)
	g := gssSetUpPAC(t, k.h, k.realm, c, client, k.h.Clock().Now().Add(time.Hour), logon)
	t.Cleanup(func() { destroyIn(t, context.Background(), c, g) })
	return &krbCaller{c: c, g: g, svc: nfsclient.GSSSvcNone}
}

// krbCaller is one principal's RPCSEC_GSS context on its connection, and the
// service its calls are sent at: none, sec=krb5, unless a row sets another.
type krbCaller struct {
	c   *nfsclient.Client
	g   *nfsclient.GSS
	svc uint32
}

// do sends call on the context at its service, and answers the COMPOUND's
// status and a reader at its last result, as result4 does.
func (k *krbCaller) do(t *testing.T, call nfsclient.Call, what string) (uint32, *nfswire.Reader) {
	t.Helper()
	rep, err := k.c.DoGSS(gssWithin(t), k.g, k.svc, call)
	if err != nil || rep.Denied || rep.Stat != 0 {
		t.Fatalf("%s = %+v, %v; want an accepted reply", what, rep, err)
	}
	return result4(t, rep.Body, what)
}

// find is the principal a proven caller's Find of KORP\name answers, minting
// a directory entry on first use.
func (n *idNode) find(t *testing.T, name string) entity.Principal {
	t.Helper()
	proven := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofSecret}}
	p, err := n.h.Node().Service().Find(t.Context(), proven, vfs.Spelling{Scheme: vfs.SchemeQualified, Text: `KORP\` + name})
	if err != nil {
		t.Fatalf(`Find(KORP\%s) with Mint: %v`, name, err)
	}
	return p
}

// RFC 18 section 10's "one uid, two proofs" over NFSv4.1 on the composed
// node: alice, a directory user in Finance, READs over sec=krb5 a file whose
// ACL grants Finance alone, NFS4_OK; then her uid claimed over AUTH_SYS from
// another host, with a gid no principal holds, is refused NFS4ERR_ACCESS.
// Catches a caller cache keyed on the uid, which would serve the claim the
// proven caller and its groups.
func TestNFSv4OneUIDTwoProofs(t *testing.T) {
	k := newKrbNode(t, func(d *identitytest.Directory) {
		dn := d.AddUser(t, "alice", uidNumber(5000))
		d.AddGroup(t, "Finance", map[string][][]byte{"member": {[]byte(dn)}})
	})
	f := k.file(t, "ledger", 0o600, k.find(t, "Finance")).Handle
	s := newV4Session(t, k.idNode, minor1, "two-proofs")

	alice := k.krb(t, host(1), "alice")
	if st, _ := alice.do(t, s.call(rootSys, putFH(f), read4(op4Read, 0, 1)), "alice's READ over krb5"); st != nfsOK {
		t.Fatalf("alice's READ over sec=krb5 of a Finance-only file: status %d, want NFS4_OK", st)
	}
	claimed := nfsclient.AuthSys(5000, 4999)
	sc := newV4SessionFrom(t, k.idNode, minor1, "claimed", host(2), claimed)
	if st := sc.status(t, claimed, "alice's claimed READ", putFH(f), read4(op4Read, 0, 1)); st != nfs4Access {
		t.Errorf("alice's uid claimed over AUTH_SYS from another host, reading a Finance-only file: status %d, want NFS4ERR_ACCESS", st)
	}
}

// NFS4ERR_BADOWNER (RFC 8881 section 15.1), an owner string no principal
// holds, and the owner string of a principal with no spelling, the anonymous
// uid (RFC 18 sections 4.1 and 4.5).
const (
	nfs4BadOwner = 10039
	nobodyOwner  = "65534"
)

// grant sets each principal's grant on the share to its access, over the
// grant already there if any, and waits for the node to apply them.
func (n *idNode) grant(t *testing.T, grants map[entity.Principal]entity.ShareAccess) {
	t.Helper()
	cp := n.h.Store().ControlPlane()
	for p, a := range grants {
		expect := uint64(0)
		if cur, found, err := cp.ShareGrant(t.Context(), n.share.ID, p); err != nil {
			t.Fatalf("read %v's grant: %v", p, err)
		} else if found {
			expect = cur.Version
		}
		if _, err := cp.SetGrant(t.Context(), entity.ShareGrant{Share: n.share.ID, Principal: p, Access: a}, expect); err != nil {
			t.Fatalf("grant %v %v: %v", p, a, err)
		}
	}
	caughtUp(t, n.h)
}

// give makes p the owner of the file h names, as root.
func (n *idNode) give(t *testing.T, h vfs.Handle, p entity.Principal) {
	t.Helper()
	if _, err := n.h.Node().Service().SetAttr(t.Context(), rootCall(), vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(p)}); err != nil {
		t.Fatalf("give the file to %v: %v", p, err)
	}
}

// owner4 is the owner string a GETATTR of the file h names answers to k.
func (k *krbCaller) owner4(t *testing.T, s *v4Session, h vfs.Handle, what string) string {
	t.Helper()
	st, r := k.do(t, s.call(rootSys, putFH(h), getattrOwner4()), what)
	if st != nfsOK {
		t.Fatalf("%s: status %d, want NFS4_OK", what, st)
	}
	return ownerOf(t, r, what)
}

// RFC 18 section 10's "admin needs proof" and RFC 21 section 13's "§8.1
// privilege", its Kerberos half, over NFSv4.1 on the composed node: with
// Squash=root and carol, a directory user of uid 1500, granted admin, carol
// over sec=krb5 READs dave's mode-0600 file and changes its owner, each
// NFS4_OK, as the grant's admin flag holds for a proven caller. Catches admin
// withheld from the principal the grant names.
func TestNFSv4AdminNeedsProof(t *testing.T) {
	k := newKrbNode(t, func(d *identitytest.Directory) {
		d.AddUser(t, "carol", uidNumber(1500))
		d.AddUser(t, "dave", uidNumber(5000))
		d.AddUser(t, "erin", uidNumber(6000))
	})
	k.grant(t, map[entity.Principal]entity.ShareAccess{k.find(t, "carol"): entity.AccessAdmin})
	f := k.file(t, "daves", 0o600, entity.Principal{}).Handle
	k.give(t, f, k.find(t, "dave"))
	k.find(t, "erin")
	k.policy(t, func(p *entity.ExportPolicy) { p.Squash = entity.SquashRoot })

	s := newV4Session(t, k.idNode, minor1, "admin-proof")
	carol := k.krb(t, host(1), "carol")
	if st, _ := carol.do(t, s.call(rootSys, putFH(f), read4(op4Read, 0, 1)), "carol's READ"); st != nfsOK {
		t.Errorf("carol, granted admin, READing dave's mode-0600 file over sec=krb5: status %d, want NFS4_OK", st)
	}
	if st, _ := carol.do(t, s.call(rootSys, putFH(f), setattrOwner4("erin@corp.example")), "carol's chown"); st != nfsOK {
		t.Errorf("carol, granted admin, changing dave's file's owner over sec=krb5: status %d, want NFS4_OK", st)
	}
	if got := carol.owner4(t, s, f, "GETATTR after carol's chown"); got != "erin@corp.example" {
		t.Errorf("the owner after carol's chown: %q, want erin@corp.example", got)
	}
}

// RFC 18 section 10's "owner strings" over NFSv4.1 on the composed node, with
// carol granted admin calling over sec=krb5: SETATTR of owner to
// alice@corp.example is NFS4_OK and GETATTR answers it, while GETATTR over
// AUTH_SYS answers her uid, "5000"; SETATTR to
// alice@other.example, a name in another domain, NFS4ERR_BADOWNER with the
// owner unchanged. A file whose owner, dave, is deleted answers 65534, which
// RFC 18 section 4.5 allows for a principal with no spelling, where it
// answered dave@corp.example before. Catches a name mapped by guesswork
// across domains, a name answered to a client that names users by number,
// or a deleted owner's stale name or number.
func TestNFSv4OwnerStrings(t *testing.T) {
	k := newKrbNode(t, func(d *identitytest.Directory) {
		d.AddUser(t, "alice", uidNumber(5000))
		d.AddUser(t, "carol", uidNumber(1500))
		d.AddUser(t, "dave", uidNumber(5001))
	})
	k.find(t, "alice")
	k.grant(t, map[entity.Principal]entity.ShareAccess{k.find(t, "carol"): entity.AccessAdmin})
	f := k.file(t, "owned", 0o644, entity.Principal{}).Handle
	s := newV4Session(t, k.idNode, minor1, "owner-strings")
	carol := k.krb(t, host(1), "carol")

	if st, _ := carol.do(t, s.call(rootSys, putFH(f), setattrOwner4("alice@corp.example")), "chown to alice@corp.example"); st != nfsOK {
		t.Fatalf("SETATTR of owner to alice@corp.example over sec=krb5: status %d, want NFS4_OK", st)
	}
	if got := carol.owner4(t, s, f, "GETATTR after the chown"); got != "alice@corp.example" {
		t.Errorf("the owner after SETATTR to alice@corp.example: %q, want alice@corp.example", got)
	}
	st, r := result4(t, replyOf(t, sendRPC(t, k.dialFrom(t, host(1)), s.call(rootSys, putFH(f), getattrOwner4())), "GETATTR over AUTH_SYS"), "GETATTR over AUTH_SYS")
	if st != nfsOK {
		t.Fatalf("GETATTR of alice's file over AUTH_SYS: status %d, want NFS4_OK", st)
	}
	if got := ownerOf(t, r, "GETATTR over AUTH_SYS"); got != "5000" {
		t.Errorf("the owner of alice's file over AUTH_SYS: %q, want \"5000\", her uid, as sec=krb5 answers her name", got)
	}
	if st, _ := carol.do(t, s.call(rootSys, putFH(f), setattrOwner4("alice@other.example")), "chown to alice@other.example"); st != nfs4BadOwner {
		t.Errorf("SETATTR of owner to alice@other.example over sec=krb5: status %d, want NFS4ERR_BADOWNER", st)
	}
	if got := carol.owner4(t, s, f, "GETATTR after the refused chown"); got != "alice@corp.example" {
		t.Errorf("the owner after the refused SETATTR: %q, want alice@corp.example, unchanged", got)
	}

	g := k.file(t, "daves", 0o644, entity.Principal{}).Handle
	dave := k.find(t, "dave")
	k.give(t, g, dave)
	if got := carol.owner4(t, s, g, "GETATTR of dave's file"); got != "dave@corp.example" {
		t.Fatalf("the owner of dave's file: %q, want dave@corp.example", got)
	}
	u, err := k.h.Store().Principals().User(t.Context(), dave)
	if err != nil {
		t.Fatalf("read dave: %v", err)
	}
	if err := k.h.Store().ControlPlane().Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		return tx.DeleteUser(dave, u.Generation)
	}); err != nil {
		t.Fatalf("delete dave: %v", err)
	}
	caughtUp(t, k.h)
	if got := carol.owner4(t, s, g, "GETATTR of the deleted owner's file"); got != nobodyOwner {
		t.Errorf("the owner of a file whose owner was deleted: %q, want %q, neither dave's name nor his uid", got, nobodyOwner)
	}
}

// RFC 18 section 10's "squash order follows the proof", its Kerberos steps,
// over NFSv4.1 on the composed node: Squash all, alice granted read-write,
// bob none and everyone read. Alice over sec=krb5 WRITEs a mode-0644 file
// owned by the anonymous owner, NFS4_OK: her grant admits the write, and the
// squash makes her that owner. Bob over sec=krb5 is refused at the share,
// NFS4ERR_ACCESS. Catches a proven principal's grant ignored on a squashed
// share, the grant chosen by the squashed identity, or no squash at all.
func TestNFSv4SquashOrderProven(t *testing.T) {
	k := newKrbNode(t, func(d *identitytest.Directory) {
		d.AddUser(t, "alice", uidNumber(5000))
		d.AddUser(t, "bob", uidNumber(5001))
	})
	pol, err := k.h.Store().ControlPlane().ExportPolicy(t.Context(), k.share.ID)
	if err != nil {
		t.Fatalf("read the share's export policy: %v", err)
	}
	anon := pol.Anonymous
	if anon.IsZero() {
		anon = entity.AnonymousPrincipal
	}
	// Mode 0644: only the anonymous owner, which alice is squashed to, may
	// write it; alice as herself is refused by its mode.
	fr := k.file(t, "anons", 0o644, entity.Principal{})
	h := fr.Handle
	k.give(t, h, anon)
	// A new journal refuses a write retry-later while it makes its spare
	// segments; the write waits that out before alice's is sent.
	if err := writeSpared(t, k.h, k.share.ID, fr.File.ID, 0, []byte("x")); err != nil {
		t.Fatalf("the warm-up write: %v", err)
	}

	k.grant(t, map[entity.Principal]entity.ShareAccess{
		entity.Everyone:    entity.AccessRead,
		k.find(t, "alice"): entity.AccessReadWrite,
		k.find(t, "bob"):   entity.AccessNone,
	})
	k.policy(t, func(p *entity.ExportPolicy) { p.Squash = entity.SquashAll })
	s := newV4Session(t, k.idNode, minor1, "squash-proven")

	alice := k.krb(t, host(1), "alice")
	if st, _ := alice.do(t, s.call(rootSys, putFH(h), write4(0, []byte("x"))), "alice's WRITE"); st != nfsOK {
		t.Errorf("alice, granted read-write, WRITEing over sec=krb5 the anonymous owner's mode-0644 file on a Squash all share: status %d, want NFS4_OK", st)
	}

	bob := k.krb(t, host(2), "bob")
	if st, _ := bob.do(t, s.call(rootSys, putFH(h), read4(op4Read, 0, 1)), "bob's READ"); st != nfs4Access {
		t.Errorf("bob, granted none, READing over sec=krb5 on a Squash all share: status %d, want NFS4ERR_ACCESS", st)
	}
}

// writeSid4 is WRITE4args of data at off under the stateid sid, FILE_SYNC4.
func writeSid4(sid []byte, off uint64, data []byte) []byte {
	var w nfswire.Writer
	w.Uint32(op4Write)
	w.Fixed(sid)
	w.Uint64(off)
	w.Uint32(uint32(fileSync))
	w.Opaque(data)
	return w.Bytes()
}

// bitmapBits is the attributes, or operations, one bitmap4 word holds.
const bitmapBits = 32

// bitmap4 writes the bitmap4 naming the attribute bit alone.
func bitmap4(w *nfswire.Writer, bit int) {
	words := bit/bitmapBits + 1
	w.Uint32(uint32(words))
	for i := range words {
		if i == bit/bitmapBits {
			w.Uint32(1 << (bit % bitmapBits))
		} else {
			w.Uint32(0)
		}
	}
}

// The statuses the delegation rows read (RFC 8881 section 15.1).
const (
	nfs4BadStateid = 10025
	nfs4OpenMode   = 10038
	fattr4SizeBit  = 4 // FATTR4_SIZE
)

// readSid4 is READ4args of count bytes at off under the stateid sid.
func readSid4(sid []byte, off uint64, count uint32) []byte {
	var w nfswire.Writer
	w.Uint32(op4Read)
	w.Fixed(sid)
	w.Uint64(off)
	w.Uint32(count)
	return w.Bytes()
}

// setattrSize4 is SETATTR4args of the size alone under the stateid sid.
func setattrSize4(sid []byte, size uint64) []byte {
	var w nfswire.Writer
	w.Uint32(op4SetAttr)
	w.Fixed(sid)
	bitmap4(&w, fattr4SizeBit)
	var attrs nfswire.Writer
	attrs.Uint64(size)
	w.Opaque(attrs.Bytes())
	return w.Bytes()
}

// RFC 21 section 13's "§5.2 delegation stateid" under Kerberos, over NFSv4.1
// on the composed node, alice and bob principals of one client whose session
// has a back channel. Alice OPENs a mode-0644 file of hers for read over
// sec=krb5 and is offered a read delegation; bob, from the same client,
// READs under its stateid, NFS4_OK; a second client quoting it is
// NFS4ERR_BAD_STATEID. Under the write delegation alice is offered on a
// second mode-0644 file, bob's WRITE is NFS4ERR_ACCESS. Alice's own WRITE,
// and SETATTR of the size, under the read delegation's stateid are
// NFS4ERR_OPENMODE, and both files stay empty. Catches delegation I/O
// authorised by the stateid alone.
func TestNFSv4DelegationStateidUnderKerberos(t *testing.T) {
	k := newKrbNode(t, func(d *identitytest.Directory) {
		d.AddUser(t, "alice", uidNumber(5000))
		d.AddUser(t, "bob", uidNumber(5001))
	})
	aliceP := k.find(t, "alice")
	k.find(t, "bob")
	var files [2]vfs.CreateResult
	for i, name := range []string{"read-deleg", "write-deleg"} {
		files[i] = k.file(t, name, 0o644, entity.Principal{})
		k.give(t, files[i].Handle, aliceP)
	}
	rf, wf := files[0].Handle, files[1].Handle
	p := newPeer(t, k.addr, "deleg-krb", true)
	other := newPeer(t, k.addr, "deleg-krb-other", false)
	alice := k.krb(t, host(1), "alice")
	bob := k.krb(t, host(2), "bob")

	st, r := alice.do(t, p.call(putFH(rf), openFH(p.clientID, "alice-r", openShareRead, 0)), "alice's OPEN for read")
	if st != nfsOK {
		t.Fatalf("alice's OPEN for read over sec=krb5: status %d, want NFS4_OK", st)
	}
	_, readDeleg, typ := openResult(t, r, "alice's OPEN for read")
	if typ != openDelegRead {
		t.Fatalf("alice's OPEN for read offered delegation type %d, want a read delegation", typ)
	}
	if st, _ := bob.do(t, p.call(putFH(rf), readSid4(readDeleg, 0, 1)), "bob's READ under alice's read delegation"); st != nfsOK {
		t.Errorf("bob's READ under alice's read delegation, from her client: status %d, want NFS4_OK", st)
	}
	if st, _ := bob.do(t, other.call(putFH(rf), readSid4(readDeleg, 0, 1)), "a second client's READ under it"); st != nfs4BadStateid {
		t.Errorf("a second client's READ quoting alice's read delegation: status %d, want NFS4ERR_BAD_STATEID", st)
	}

	st, r = alice.do(t, p.call(putFH(wf), openFH(p.clientID, "alice-w", openShareBoth, 0)), "alice's OPEN for write")
	if st != nfsOK {
		t.Fatalf("alice's OPEN for read and write over sec=krb5: status %d, want NFS4_OK", st)
	}
	_, writeDeleg, typ := openResult(t, r, "alice's OPEN for write")
	if typ != openDelegWrite {
		t.Fatalf("alice's OPEN for read and write offered delegation type %d, want a write delegation", typ)
	}
	if st, _ := bob.do(t, p.call(putFH(wf), writeSid4(writeDeleg, 0, []byte("x"))), "bob's WRITE under alice's write delegation"); st != nfs4Access {
		t.Errorf("bob's WRITE under alice's write delegation, from her client: status %d, want NFS4ERR_ACCESS", st)
	}

	if st, _ := alice.do(t, p.call(putFH(rf), writeSid4(readDeleg, 0, []byte("x"))), "alice's WRITE under her read delegation"); st != nfs4OpenMode {
		t.Errorf("alice's WRITE under her read delegation's stateid: status %d, want NFS4ERR_OPENMODE", st)
	}
	if st, _ := alice.do(t, p.call(putFH(rf), setattrSize4(readDeleg, 1)), "alice's SETATTR of the size under her read delegation"); st != nfs4OpenMode {
		t.Errorf("alice's SETATTR of the size under her read delegation's stateid: status %d, want NFS4ERR_OPENMODE", st)
	}
	for i, h := range []vfs.Handle{rf, wf} {
		f, err := k.h.Node().Service().GetAttr(t.Context(), rootCall(), h)
		if err != nil {
			t.Fatalf("read file %d's attributes: %v", i, err)
		}
		if f.Size != 0 {
			t.Errorf("file %d's size after the refused calls: %d, want 0, unchanged", i, f.Size)
		}
	}
}

// The statuses the state-protection row reads (RFC 8881 section 15.1).
const (
	nfs4WrongCred    = 10082
	nfs4ClientIDBusy = 10074
)

// destroySession4 and destroyClientID4 are DESTROY_SESSION4args and
// DESTROY_CLIENTID4args.
func destroySession4(sid []byte) []byte {
	var w nfswire.Writer
	w.Uint32(op4DestroySess)
	w.Fixed(sid)
	return w.Bytes()
}

func destroyClientID4(clientID uint64) []byte {
	var w nfswire.Writer
	w.Uint32(op4DestroyClientID)
	w.Uint64(clientID)
	return w.Bytes()
}

// RFC 18 section 10's "no file spelling", its SP4_MACH_CRED step, over
// NFSv4.1 on the composed node: a client made by one Kerberos machine
// principal over sec=krb5i under SP4_MACH_CRED, holding a session, is
// refused a second machine principal's DESTROY_CLIENTID with
// NFS4ERR_WRONG_CRED, never NFS4ERR_CLIENTID_BUSY, which its session earns
// any caller allowed to ask; the first principal's DESTROY_SESSION and then
// DESTROY_CLIENTID are each NFS4_OK. Catches the owner check skipped for a
// Kerberos caller, run after the busy check, or refusing every caller.
func TestNFSv4MachineCredentialUnderKerberos(t *testing.T) {
	k := newKrbNode(t, nil)
	m1 := k.krb(t, host(1), "host/client1.corp.example")
	m2 := k.krb(t, host(2), "host/client2.corp.example")
	m1.svc, m2.svc = nfsclient.GSSSvcIntegrity, nfsclient.GSSSvcIntegrity

	st, r := m1.do(t, v4Call(minor1, rootSys, exchangeID4("mach-cred", sp4MachCred)), "the first machine's EXCHANGE_ID")
	if st != nfsOK {
		t.Fatalf("the first machine's EXCHANGE_ID under SP4_MACH_CRED: status %d, want NFS4_OK", st)
	}
	clientID := u64(t, r, "EXCHANGE_ID's client ID")
	csSeq := u32(t, r, "EXCHANGE_ID's sequence ID")
	if _, err := r.Uint32(); err != nil { // eir_flags
		t.Fatalf("EXCHANGE_ID's flags: %v", err)
	}
	if how := u32(t, r, "EXCHANGE_ID's state protection"); how != sp4MachCred {
		t.Fatalf("EXCHANGE_ID's state protection: %d, want SP4_MACH_CRED", how)
	}
	st, r = m1.do(t, v4Call(minor1, rootSys, createSession4(clientID, csSeq)), "the first machine's CREATE_SESSION")
	if st != nfsOK {
		t.Fatalf("the first machine's CREATE_SESSION: status %d, want NFS4_OK", st)
	}
	sid, err := r.Fixed(sessionIDW)
	if err != nil {
		t.Fatalf("CREATE_SESSION's session ID: %v", err)
	}
	sid = append([]byte(nil), sid...)

	switch st, _ := m2.do(t, v4Call(minor1, rootSys, destroyClientID4(clientID)), "the second machine's DESTROY_CLIENTID"); st {
	case nfs4WrongCred:
	case nfs4ClientIDBusy:
		t.Errorf("a second machine principal's DESTROY_CLIENTID of the first's SP4_MACH_CRED client, its session held: NFS4ERR_CLIENTID_BUSY, the busy check run before the owner's; want NFS4ERR_WRONG_CRED")
	default:
		t.Errorf("a second machine principal's DESTROY_CLIENTID of the first's SP4_MACH_CRED client, its session held: status %d, want NFS4ERR_WRONG_CRED", st)
	}
	if st, _ := m1.do(t, v4Call(minor1, rootSys, destroySession4(sid)), "the first machine's DESTROY_SESSION"); st != nfsOK {
		t.Fatalf("the first machine's DESTROY_SESSION: status %d, want NFS4_OK", st)
	}
	if st, _ := m1.do(t, v4Call(minor1, rootSys, destroyClientID4(clientID)), "the first machine's DESTROY_CLIENTID"); st != nfsOK {
		t.Errorf("the first machine's DESTROY_CLIENTID of its own client: status %d, want NFS4_OK", st)
	}
}

// The ACL attributes and their entries' numbers (RFC 8881 sections 5.8 and
// 6.2.1).
const (
	fattr4ACL      = 12
	fattr4SACL     = 59
	ace4Allow      = 0    // ACE4_ACCESS_ALLOWED_ACE_TYPE
	ace4Audit      = 2    // ACE4_SYSTEM_AUDIT_ACE_TYPE
	ace4Successful = 0x10 // ACE4_SUCCESSFUL_ACCESS_ACE_FLAG
	mask4Read      = 0x1  // ACE4_READ_DATA
	mask4Write     = 0x2  // ACE4_WRITE_DATA
	minor0         = 0    // NFSv4.0, whose COMPOUND carries no SEQUENCE
	aclFlagsNone   = 0    // an aclflag4 with no flag set
	whoOwner       = "OWNER@"
	whoEveryone    = "EVERYONE@"
)

// ace4 is an nfsace4.
type ace4 struct {
	typ, flag, mask uint32
	who             string
}

// getattrBit4 is GETATTR4args of the attribute bit alone.
func getattrBit4(bit int) []byte {
	var w nfswire.Writer
	w.Uint32(op4GetAttr)
	bitmap4(&w, bit)
	return w.Bytes()
}

// setattrACL4 is SETATTR4args setting the ACL attribute bit, acl or sacl, to
// aces, sacl's flags none.
func setattrACL4(bit int, aces []ace4) []byte {
	var attrs nfswire.Writer
	if bit == fattr4SACL {
		attrs.Uint32(aclFlagsNone)
	}
	attrs.Uint32(uint32(len(aces)))
	for _, a := range aces {
		attrs.Uint32(a.typ)
		attrs.Uint32(a.flag)
		attrs.Uint32(a.mask)
		attrs.String(a.who)
	}
	var w nfswire.Writer
	w.Uint32(op4SetAttr)
	anonymous(&w)
	bitmap4(&w, bit)
	w.Opaque(attrs.Bytes())
	return w.Bytes()
}

// acesOf reads the entries of the acl or sacl, as bit says, a GETATTR's
// result r holds.
func acesOf(t *testing.T, r *nfswire.Reader, bit int, what string) []ace4 {
	t.Helper()
	words := u32(t, r, what+": the attribute bitmap's words")
	if _, err := r.Fixed(int(words) * xdrWord); err != nil {
		t.Fatalf("%s: the attribute bitmap: %v", what, err)
	}
	attrs, err := r.Opaque()
	if err != nil {
		t.Fatalf("%s: the attribute list: %v", what, err)
	}
	a := nfswire.NewReader(attrs)
	if bit == fattr4SACL {
		u32(t, a, what+": the sacl's flags")
	}
	n := u32(t, a, what+": the entry count")
	var out []ace4
	for range n {
		e := ace4{typ: u32(t, a, what+": an entry's type"), flag: u32(t, a, what+": an entry's flags"), mask: u32(t, a, what+": an entry's mask")}
		who, err := a.Opaque()
		if err != nil {
			t.Fatalf("%s: an entry's who: %v", what, err)
		}
		e.who = string(who)
		out = append(out, e)
	}
	return out
}

// hasAudit reports whether aces holds an audit entry.
func hasAudit(aces []ace4) bool {
	for _, a := range aces {
		if a.typ == ace4Audit {
			return true
		}
	}
	return false
}

// v4At is a COMPOUND of ops at minor: over NFSv4.0 as it is, over NFSv4.1
// after s's SEQUENCE.
func v4At(s *v4Session, minor uint32, ops ...[]byte) nfsclient.Call {
	if minor == minor0 {
		return v4Call(minor0, rootSys, ops...)
	}
	return s.call(rootSys, ops...)
}

// RFC 21 section 13's "§11.3 audit entries", its administrator step and the
// owner's refusals, over sec=krb5 on NFSv4.0 and NFSv4.1 on the composed
// node. Carol, granted admin, SETATTRs acl holding an audit entry, NFS4_OK,
// and her GETATTR of acl shows it; alice, the file's owner without the
// grant, sees the access list alone. Carol's SETATTR of acl holding no audit
// entry keeps the stored one. Over NFSv4.1, alice's GETATTR of sacl is
// NFS4ERR_ACCESS, carol's shows the audit entry, and carol's SETATTR of an
// empty sacl empties the audit list. Catches the system-security right
// withheld from a proven administrator, granted to the owner, or gated on
// one minor version only.
func TestNFSv4AuditEntriesAdministrator(t *testing.T) {
	k := newKrbNode(t, func(d *identitytest.Directory) {
		d.AddUser(t, "alice", uidNumber(5000))
		d.AddUser(t, "carol", uidNumber(1500))
	})
	aliceP := k.find(t, "alice")
	k.grant(t, map[entity.Principal]entity.ShareAccess{k.find(t, "carol"): entity.AccessAdmin})
	s := newV4Session(t, k.idNode, minor1, "audit-entries")
	carol := k.krb(t, host(1), "carol")
	alice := k.krb(t, host(2), "alice")
	access := ace4{typ: ace4Allow, mask: mask4Read | mask4Write, who: whoOwner}
	audit := ace4{typ: ace4Audit, flag: ace4Successful, mask: mask4Read, who: whoEveryone}

	for _, minor := range []uint32{minor0, minor1} {
		f := k.file(t, fmt.Sprintf("audited%d", minor), 0o644, entity.Principal{}).Handle
		k.give(t, f, aliceP)
		aclOf := func(who *krbCaller, name string) []ace4 {
			t.Helper()
			what := fmt.Sprintf("minor %d: %s's GETATTR of acl", minor, name)
			st, r := who.do(t, v4At(s, minor, putFH(f), getattrBit4(fattr4ACL)), what)
			if st != nfsOK {
				t.Fatalf("%s: status %d, want NFS4_OK", what, st)
			}
			return acesOf(t, r, fattr4ACL, what)
		}

		if st, _ := carol.do(t, v4At(s, minor, putFH(f), setattrACL4(fattr4ACL, []ace4{access, audit})), "carol's SETATTR of acl"); st != nfsOK {
			t.Fatalf("minor %d: the administrator's SETATTR of acl holding an audit entry: status %d, want NFS4_OK", minor, st)
		}
		if got := aclOf(carol, "carol"); !hasAudit(got) {
			t.Errorf("minor %d: the administrator's GETATTR of acl: %+v, want the audit entry among them", minor, got)
		}
		if got := aclOf(alice, "alice"); hasAudit(got) || len(got) == 0 {
			t.Errorf("minor %d: the owner's GETATTR of acl: %+v, want the access list alone", minor, got)
		}
		if st, _ := carol.do(t, v4At(s, minor, putFH(f), setattrACL4(fattr4ACL, []ace4{access})), "carol's SETATTR of acl without audit"); st != nfsOK {
			t.Fatalf("minor %d: the administrator's SETATTR of acl holding no audit entry: status %d, want NFS4_OK", minor, st)
		}
		if got := aclOf(carol, "carol"); !hasAudit(got) {
			t.Errorf("minor %d: the administrator's GETATTR of acl after an acl set holding no audit entry: %+v, want the stored audit entry kept", minor, got)
		}
		if minor == minor0 {
			continue
		}

		if st, _ := alice.do(t, v4At(s, minor, putFH(f), getattrBit4(fattr4SACL)), "alice's GETATTR of sacl"); st != nfs4Access {
			t.Errorf("minor %d: the owner's GETATTR of sacl: status %d, want NFS4ERR_ACCESS", minor, st)
		}
		st, r := carol.do(t, v4At(s, minor, putFH(f), getattrBit4(fattr4SACL)), "carol's GETATTR of sacl")
		if st != nfsOK {
			t.Fatalf("minor %d: the administrator's GETATTR of sacl: status %d, want NFS4_OK", minor, st)
		}
		if got := acesOf(t, r, fattr4SACL, "carol's GETATTR of sacl"); len(got) != 1 || got[0] != audit {
			t.Errorf("minor %d: the administrator's GETATTR of sacl: %+v, want [%+v]", minor, got, audit)
		}
		if st, _ := carol.do(t, v4At(s, minor, putFH(f), setattrACL4(fattr4SACL, nil)), "carol's SETATTR of sacl"); st != nfsOK {
			t.Fatalf("minor %d: the administrator's SETATTR of an empty sacl: status %d, want NFS4_OK", minor, st)
		}
		if got := aclOf(carol, "carol"); hasAudit(got) {
			t.Errorf("minor %d: the administrator's GETATTR of acl after an empty sacl: %+v, want no audit entry", minor, got)
		}
	}
}

// The RIDs the PAC rows give alice and Finance in the directory's domain,
// above the RIDs the directory hands out on its own, and the attributes a
// PAC gives a group (MS-PAC 2.2.1, MS-DTYP 2.4.2.4 SE_GROUP_*): an enabled
// one, mandatory, enabled by default and enabled, and a deny-only one, with
// SE_GROUP_ENABLED clear, as Windows writes it.
const (
	pacAliceRID   = 5105
	pacFinanceRID = 5201
	seGroupMember = 0x00000007 // SE_GROUP_MANDATORY | SE_GROUP_ENABLED_BY_DEFAULT | SE_GROUP_ENABLED
	seGroupDeny   = 0x00000010 // SE_GROUP_USE_FOR_DENY_ONLY
)

// seedPAC adds alice, uid 5000, and Finance, with no member, to d under the
// SIDs pacLogon's PAC names, so Finance reaches alice only through a PAC.
func seedPAC(t *testing.T, d *identitytest.Directory) {
	t.Helper()
	sidOf := func(rid uint32) map[string][][]byte {
		return map[string][][]byte{"objectSid": {directory.WithRID(d.DomainSID(), rid)}}
	}
	alice := sidOf(pacAliceRID)
	alice["uidNumber"] = uidNumber(5000)["uidNumber"]
	d.AddUser(t, "alice", alice)
	d.AddGroup(t, "Finance", sidOf(pacFinanceRID))
}

// pacLogon is alice's logon information in the directory's domain, listing
// Finance once with each of attrs, or no group for none.
func (k *krbNode) pacLogon(t *testing.T, attrs ...uint32) *identitytest.LogonInfo {
	t.Helper()
	domain, _, err := sid.DecodeSID(k.d.DomainSID())
	if err != nil {
		t.Fatalf("decode the directory's domain SID: %v", err)
	}
	l := &identitytest.LogonInfo{Name: "alice", Domain: "KORP", DomainSID: sid.FormatSID(domain), UserRID: pacAliceRID}
	for _, a := range attrs {
		l.Groups = append(l.Groups, identitytest.GroupRID{RID: pacFinanceRID, Attributes: a})
	}
	return l
}

// ungrant deletes p's grant on the share and waits for the node to apply it.
func (n *idNode) ungrant(t *testing.T, p entity.Principal) {
	t.Helper()
	cp := n.h.Store().ControlPlane()
	cur, found, err := cp.ShareGrant(t.Context(), n.share.ID, p)
	if err != nil || !found {
		t.Fatalf("read %v's grant: found %v, %v; want a grant", p, found, err)
	}
	if err := cp.DeleteGrant(t.Context(), n.share.ID, p, cur.Version); err != nil {
		t.Fatalf("delete %v's grant: %v", p, err)
	}
	caughtUp(t, n.h)
}

// readStatus is the status of a READ of the file h names, sent on k.
func (k *krbCaller) readStatus(t *testing.T, s *v4Session, h vfs.Handle, what string) uint32 {
	t.Helper()
	st, _ := k.do(t, s.call(rootSys, putFH(h), read4(op4Read, 0, 1)), what)
	return st
}

// RFC 18 section 10's "squash drops SIDs" over NFSv4.1 on the composed node:
// alice's ticket carries a PAC listing Finance, a group the directory does
// not put her in, and a file's ACL lets only Finance read it. With Squash
// none her READ of it is NFS4_OK, so the PAC's SID reached the file
// decision; with Squash all, on a fresh context, her READ of a mode-0644
// file is NFS4_OK, the control that the squashed caller reaches the share
// and a file, and her READ of the Finance-only file is NFS4ERR_ACCESS.
// Catches a squash that kept the PAC's SIDs.
func TestNFSv4SquashDropsSIDs(t *testing.T) {
	k := newKrbNode(t, func(d *identitytest.Directory) { seedPAC(t, d) })
	only := k.file(t, "finance-only", 0o600, k.find(t, "Finance")).Handle
	open := k.file(t, "public", 0o644, entity.Principal{}).Handle
	s := newV4Session(t, k.idNode, minor1, "squash-sids")
	logon := k.pacLogon(t, seGroupMember)

	if st := k.krbPAC(t, host(1), "alice", logon).readStatus(t, s, only, "alice's READ, Squash none"); st != nfsOK {
		t.Fatalf("alice, Finance by her PAC, READing a Finance-only file with Squash none: status %d, want NFS4_OK", st)
	}

	k.policy(t, func(p *entity.ExportPolicy) { p.Squash = entity.SquashAll })
	alice := k.krbPAC(t, host(2), "alice", logon)
	if st := alice.readStatus(t, s, open, "alice's READ of the public file, Squash all"); st != nfsOK {
		t.Fatalf("alice READing a mode-0644 file with Squash all: status %d, want NFS4_OK", st)
	}
	if st := alice.readStatus(t, s, only, "alice's READ, Squash all"); st != nfs4Access {
		t.Errorf("alice, Finance by her PAC, READing a Finance-only file with Squash all: status %d, want NFS4ERR_ACCESS", st)
	}
}

// RFC 18 section 10's "deny-only SIDs" over NFSv4.1 on the composed node,
// alice's tickets carrying a PAC that lists Finance enabled, not at all, or
// deny-only. The deny-only one is refused NFS4ERR_ACCESS a READ of a file
// whose ACL allows Finance read, which the enabled one reads; a READ of a
// file whose ACL denies Finance read and then allows alice, which the one
// without Finance reads; and, once the share's only grant names Finance, a
// READ of a mode-0644 file, which the enabled one reads. Catches a deny-only
// SID dropped, or treated as a group.
func TestNFSv4DenyOnlySIDs(t *testing.T) {
	k := newKrbNode(t, func(d *identitytest.Directory) { seedPAC(t, d) })
	finance := k.find(t, "Finance")
	allowed := k.file(t, "finance-allowed", 0o600, finance).Handle
	denied := k.file(t, "finance-denied", 0o600, entity.Principal{}).Handle
	// decision: the row's ACL that "allows alice and denies Finance read" is
	// written deny first, in canonical order: ACL entries decide in order, so
	// an allow for alice ahead of the deny would grant her read before the
	// deny is reached, whatever her PAC marks. Overturned if the row is ever
	// meant to show a deny reached after an allow.
	acl := entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEDeny, Mask: entity.ReadData, Who: finance},
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes, Who: k.find(t, "alice")},
	}}
	if _, err := k.h.Node().Service().SetACL(t.Context(), rootCall(), vfs.Target{H: denied}, acl); err != nil {
		t.Fatalf("set finance-denied's ACL: %v", err)
	}
	open := k.file(t, "public", 0o644, entity.Principal{}).Handle
	s := newV4Session(t, k.idNode, minor1, "deny-only")
	member, plain, marked := k.pacLogon(t, seGroupMember), k.pacLogon(t), k.pacLogon(t, seGroupDeny)

	for _, row := range []struct {
		logon *identitytest.LogonInfo
		h     vfs.Handle
		want  uint32
		what  string
	}{
		{member, allowed, nfsOK, "alice, Finance enabled, READing a file whose ACL allows Finance"},
		{marked, allowed, nfs4Access, "alice, Finance deny-only, READing a file whose ACL allows Finance"},
		{plain, denied, nfsOK, "alice, no Finance, READing a file whose ACL denies Finance and allows alice"},
		{marked, denied, nfs4Access, "alice, Finance deny-only, READing a file whose ACL denies Finance and allows alice"},
	} {
		if st := k.krbPAC(t, host(1), "alice", row.logon).readStatus(t, s, row.h, row.what); st != row.want {
			t.Errorf("%s: status %d, want %d", row.what, st, row.want)
		}
	}

	k.grant(t, map[entity.Principal]entity.ShareAccess{finance: entity.AccessReadWrite})
	k.ungrant(t, entity.Everyone)
	if st := k.krbPAC(t, host(2), "alice", member).readStatus(t, s, open, "alice, Finance enabled, on a Finance-only share"); st != nfsOK {
		t.Errorf("alice, Finance enabled, READing a mode-0644 file on a share whose only grant names Finance: status %d, want NFS4_OK", st)
	}
	if st := k.krbPAC(t, host(3), "alice", marked).readStatus(t, s, open, "alice, Finance deny-only, on a Finance-only share"); st != nfs4Access {
		t.Errorf("alice, Finance deny-only, READing a mode-0644 file on a share whose only grant names Finance: status %d, want NFS4ERR_ACCESS", st)
	}
}

// RFC 18 section 10's "`none` is stored" over NFSv4.1 on the composed node:
// with the share's grants Finance read-write and alice, a directory member
// of Finance, none, alice's READ over sec=krb5 of a mode-0644 file is
// NFS4ERR_ACCESS; with alice's grant removed, her READ on a fresh context is
// NFS4_OK, granted through Finance, the share's only grant left. Catches
// none stored as no grant.
func TestNFSv4NoneIsStored(t *testing.T) {
	k := newKrbNode(t, func(d *identitytest.Directory) {
		dn := d.AddUser(t, "alice", uidNumber(5000))
		d.AddGroup(t, "Finance", map[string][][]byte{"member": {[]byte(dn)}})
	})
	alice := k.find(t, "alice")
	open := k.file(t, "public", 0o644, entity.Principal{}).Handle
	k.grant(t, map[entity.Principal]entity.ShareAccess{k.find(t, "Finance"): entity.AccessReadWrite, alice: entity.AccessNone})
	k.ungrant(t, entity.Everyone)
	s := newV4Session(t, k.idNode, minor1, "none-stored")

	if st := k.krb(t, host(1), "alice").readStatus(t, s, open, "alice's READ, granted none"); st != nfs4Access {
		t.Errorf("alice, granted none, Finance granted read-write: status %d, want NFS4ERR_ACCESS", st)
	}
	k.ungrant(t, alice)
	if st := k.krb(t, host(2), "alice").readStatus(t, s, open, "alice's READ, her grant removed"); st != nfsOK {
		t.Errorf("alice, her grant removed, Finance granted read-write: status %d, want NFS4_OK, granted through Finance", st)
	}
}
