package node_test

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The NFSv4 numbers these rows send beyond those the durability and clone
// rows name: CREATE and LOOKUP (RFC 8881 section 18.4 and 18.15), the minor
// version these rows run at, and NFS4ERR_NOENT they read after a refusal.
const (
	minor1      = 1
	op4Create   = 6
	op4Lookup   = 15
	op4GetAttr  = 9
	op4Open     = 18
	op4SetAttr  = 34
	nfs4NoEnt   = 2
	nfs4Access  = 13
	nfs4Perm    = 1
	nfs4Delay   = 10008
	nfs4ROFS    = 30
	nf4reg      = 1 // NF4REG in createtype4
	authSys     = 1 // AUTH_SYS
	authDH      = 3 // AUTH_DH, which no adapter serves
	authBadCred = 1 // AUTH_BADCRED, an RPC denial's auth_stat
)

// v4Call is a COMPOUND of minor carrying ops over cred.
func v4Call(minor uint32, cred nfsclient.Auth, ops ...[]byte) nfsclient.Call {
	var w nfswire.Writer
	w.String("")
	w.Uint32(minor)
	w.Uint32(uint32(len(ops)))
	args := w.Bytes()
	for _, op := range ops {
		args = append(args, op...)
	}
	return nfsclient.Call{Prog: progNFS, Vers: nfsV4, Proc: procCompound, Cred: cred, Args: args}
}

// create4 is CREATE4args of a regular file named name with no attributes
// (RFC 8881 section 18.4.1): NF4REG, an empty attribute set, the name.
func create4(name string) []byte {
	var w nfswire.Writer
	w.Uint32(op4Create)
	w.Uint32(nf4reg)
	w.String(name)
	w.Uint32(0) // the creation attribute set's bitmap: none
	w.Uint32(0) // its attribute list: empty
	return w.Bytes()
}

// lookup4 is LOOKUP4args (section 18.15.1).
func lookup4(name string) []byte {
	var w nfswire.Writer
	w.Uint32(op4Lookup)
	w.String(name)
	return w.Bytes()
}

// v4Session is one NFSv4.1 client of the idNode: its connection, session ID
// and its one slot's last sequence ID.
type v4Session struct {
	n        *idNode
	c        *nfsclient.Client
	from     netip.Addr
	id       [sessionIDW]byte
	clientID uint64
	seq      uint32
}

// newV4Session sets a client up as root from 127.0.0.1 at minor version
// minor.
func newV4Session(t *testing.T, n *idNode, minor uint32, owner string) *v4Session {
	t.Helper()
	return newV4SessionFrom(t, n, minor, owner, host(1), nfsclient.AuthSys(0, 0))
}

// newV4SessionFrom sets a client up under owner from the source address from,
// over cred: EXCHANGE_ID, CREATE_SESSION with one fore-channel slot, then
// RECLAIM_COMPLETE.
func newV4SessionFrom(t *testing.T, n *idNode, minor uint32, owner string, from netip.Addr, cred nfsclient.Auth) *v4Session {
	t.Helper()
	c := n.dialFrom(t, from)

	st, r := result4(t, replyOf(t, sendRPC(t, c, v4Call(minor, cred, exchangeID4(owner, sp4None))), "EXCHANGE_ID"), "EXCHANGE_ID")
	if st != nfsOK {
		t.Fatalf("EXCHANGE_ID of %s: status %d, want NFS4_OK", owner, st)
	}
	clientID := u64(t, r, "EXCHANGE_ID's client ID")
	csSeq := u32(t, r, "EXCHANGE_ID's sequence ID")
	st, r = result4(t, replyOf(t, sendRPC(t, c, v4Call(minor, cred, createSession4(clientID, csSeq))), "CREATE_SESSION"), "CREATE_SESSION")
	if st != nfsOK {
		t.Fatalf("CREATE_SESSION: status %d, want NFS4_OK", st)
	}
	id, err := r.Fixed(sessionIDW)
	if err != nil {
		t.Fatalf("CREATE_SESSION's session ID: %v", err)
	}
	s := &v4Session{n: n, c: c, from: from, id: [sessionIDW]byte(id), clientID: clientID}
	// csr_sequence, csr_flags, the fore channel, the back channel.
	if _, err := r.Fixed(7 * xdrWord); err != nil {
		t.Fatalf("CREATE_SESSION's fore channel: %v", err)
	}

	var rc nfswire.Writer
	rc.Uint32(op4ReclaimCmp)
	rc.Uint32(0) // rca_one_fs false
	if st, _ := result4(t, replyOf(t, sendRPC(t, c, s.call(cred, rc.Bytes())), "RECLAIM_COMPLETE"), "RECLAIM_COMPLETE"); st != nfsOK {
		t.Fatalf("RECLAIM_COMPLETE: status %d, want NFS4_OK", st)
	}
	return s
}

// The state protections EXCHANGE_ID asks for (RFC 8881 section 18.35.1),
// and the operations beyond those the other rows name that an SP4_MACH_CRED
// client lists.
const (
	sp4None            = 0 // SP4_NONE
	sp4MachCred        = 1 // SP4_MACH_CRED
	op4BindConn        = 41
	op4DestroySess     = 44
	op4DestroyClientID = 57
)

// machEnforced are the operations RFC 8881 section 18.35.3 has an
// SP4_MACH_CRED client list in spo_must_enforce.
var machEnforced = []int{op4BindConn, op4ExchangeID, op4CreateSess, op4DestroySess, op4DestroyClientID}

// exchangeID4 is EXCHANGE_ID4args of owner with no flags and no
// implementation ID, asking the state protection how: under SP4_MACH_CRED
// the operations machEnforced must be enforced and none merely allowed.
func exchangeID4(owner string, how uint32) []byte {
	var w nfswire.Writer
	w.Uint32(op4ExchangeID)
	w.Fixed([]byte("t16ident"))
	w.String(owner)
	w.Uint32(0) // flags
	w.Uint32(how)
	if how == sp4MachCred {
		var words [op4DestroyClientID/bitmapBits + 1]uint32
		for _, op := range machEnforced {
			words[op/bitmapBits] |= 1 << (op % bitmapBits)
		}
		w.Uint32(uint32(len(words)))
		for _, x := range words {
			w.Uint32(x)
		}
		w.Uint32(0) // spo_must_allow: none
	}
	w.Uint32(0) // no implementation ID
	return w.Bytes()
}

// createSession4 is CREATE_SESSION4args confirming clientID at sequence
// seq: no flags, one fore-channel slot, and one AUTH_SYS root callback
// security parameter.
func createSession4(clientID uint64, seq uint32) []byte {
	var w nfswire.Writer
	w.Uint32(op4CreateSess)
	w.Uint64(clientID)
	w.Uint32(seq)
	w.Uint32(0) // no flags
	for _, ch := range [][5]uint32{
		{foreMaxMessage, foreMaxMessage, foreMaxCached, foreMaxOps, 1},
		{backMaxMessage, backMaxMessage, 0, backMaxOps, backSlots},
	} {
		w.Uint32(0) // ca_headerpadsize
		for _, v := range ch {
			w.Uint32(v)
		}
		w.Uint32(0) // ca_rdma_ird: none
	}
	w.Uint32(cbProgram)
	w.Uint32(1) // one security parameter
	w.Uint32(authSys)
	w.Uint32(0) // stamp
	w.String("")
	w.Uint32(0) // uid
	w.Uint32(0) // gid
	w.Uint32(0) // no other gids
	return w.Bytes()
}

// sequence is SEQUENCE4args for this session's one slot at its next sequence
// ID.
func (s *v4Session) sequence() []byte {
	s.seq++
	var w nfswire.Writer
	w.Uint32(op4Sequence)
	w.Fixed(s.id[:])
	w.Uint32(s.seq)
	w.Uint32(0) // slot
	w.Uint32(0) // no other slot in use
	w.Uint32(0) // cachethis false
	return w.Bytes()
}

// call is the COMPOUND of the session's connection carrying SEQUENCE then
// ops over cred.
func (s *v4Session) call(cred nfsclient.Auth, ops ...[]byte) nfsclient.Call {
	return s.callAt(s.sequence(), cred, ops...)
}

// callAt is call with the SEQUENCE ops as given: a call the server refuses
// before its SEQUENCE leaves the slot's number for the next call.
func (s *v4Session) callAt(seq []byte, cred nfsclient.Auth, ops ...[]byte) nfsclient.Call {
	return v4Call(minor1, cred, append([][]byte{seq}, ops...)...)
}

// peekSequence is the SEQUENCE4args the session's next accepted call will
// carry, without taking its number.
func (s *v4Session) peekSequence() []byte {
	var w nfswire.Writer
	w.Uint32(op4Sequence)
	w.Fixed(s.id[:])
	w.Uint32(s.seq + 1)
	w.Uint32(0)
	w.Uint32(0)
	w.Uint32(0)
	return w.Bytes()
}

// status sends ops on a fresh connection over cred and answers the
// COMPOUND's status.
func (s *v4Session) status(t *testing.T, cred nfsclient.Auth, what string, ops ...[]byte) uint32 {
	t.Helper()
	c := s.n.dialFrom(t, s.from)
	st, _ := result4(t, replyOf(t, sendRPC(t, c, s.call(cred, ops...)), what), what)
	return st
}

// authSysParms is an AUTH_SYS credential's body (RFC 5531 Appendix A) with
// a machine name, uid, gid and gids, built so the malformed rows can break
// one rule at a time.
func authSysParms(name string, uid, gid uint32, gids ...uint32) []byte {
	var w nfswire.Writer
	w.Uint32(0) // stamp
	w.String(name)
	w.Uint32(uid)
	w.Uint32(gid)
	w.Uint32(uint32(len(gids)))
	for _, g := range gids {
		w.Uint32(g)
	}
	return w.Bytes()
}

// RFC 21 §13 / RFC 18 §10's "refused credentials" on the composed node over
// NFSv4.1: a truncated AUTH_SYS credential, one with 17 gids, one with a
// 256-byte machine name, an AUTH_DH and an unknown flavour, each sent with
// a CREATE to a share everyone may read and write, are each refused
// AUTH_BADCRED at the RPC, and the share's root stays empty. Catches a
// credential served as anonymous, or decoded past its limits.
func TestNFSv4RefusedCredentials(t *testing.T) {
	n := newIDNode(t, nil)
	s := newV4Session(t, n, minor1, "refused-creds")
	valid := nfsclient.AuthSys(0, 0)
	gids17 := make([]uint32, 17)
	longName := make([]byte, 256)
	for i := range longName {
		longName[i] = 'a'
	}
	truncated := authSysParms("", 0, 0, 1)
	truncated = truncated[:len(truncated)-4]

	for _, tc := range []struct {
		name string
		cred nfsclient.Auth
	}{
		{"a truncated AUTH_SYS", nfsclient.Auth{Flavour: authSys, Body: truncated}},
		{"AUTH_SYS with 17 gids", nfsclient.Auth{Flavour: authSys, Body: authSysParms("", 0, 0, gids17...)}},
		{"AUTH_SYS with a 256-byte machine name", nfsclient.Auth{Flavour: authSys, Body: authSysParms(string(longName), 0, 0)}},
		{"AUTH_DH", nfsclient.Auth{Flavour: authDH, Body: make([]byte, 8)}},
		{"an unknown flavour", nfsclient.Auth{Flavour: 99, Body: make([]byte, 8)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := n.dialFrom(t, host(2))
			call := s.callAt(s.peekSequence(), tc.cred, putFH(n.root), create4("refused"))
			rep, err := c.Do(t.Context(), call)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if !rep.Denied || rep.Stat != authBadCred {
				t.Fatalf("%s: reply denied=%t stat=%d, want a denial AUTH_BADCRED", tc.name, rep.Denied, rep.Stat)
			}
			if st := s.status(t, valid, tc.name+": LOOKUP after the refusal", putFH(n.root), lookup4("refused")); st != nfs4NoEnt {
				t.Errorf("%s: LOOKUP after the refusal: status %d, want NFS4ERR_NOENT", tc.name, st)
			}
		})
	}
}

// RFC 18 §10's "client in the key" over NFSv4.1 on the composed node: hosts
// A, B and C, which the share admits read-write, read-only and not at all,
// send identical AUTH_SYS claims of alice's uid. A's WRITE is NFS4_OK, B's
// NFS4ERR_ROFS and C's NFS4ERR_ACCESS; host D, admitted read-write as A is,
// writes too. Catches the adapter handing admission another address than the
// connection's, and a caller cache keyed without it.
func TestNFSv4ClientInTheKey(t *testing.T) {
	n := newIDNode(t, func(d *identitytest.Directory) { d.AddUser(t, "alice", uidNumber(5000)) })
	fr := n.file(t, "shared", 0o666, entity.Principal{})
	f := fr.Handle
	// A new journal refuses a write retry-later while it makes its spare
	// segments; the write waits that out before any claim is sent.
	if err := writeSpared(t, n.h, n.share.ID, fr.File.ID, 0, []byte("x")); err != nil {
		t.Fatalf("the warm-up write: %v", err)
	}
	a, b, c, d := host(1), host(2), host(3), host(4)
	n.policy(t, func(p *entity.ExportPolicy) {
		p.Clients = []entity.ClientRule{
			{Match: entity.ClientMatch{CIDR: netip.PrefixFrom(a, 32)}, Access: entity.AccessReadWrite},
			{Match: entity.ClientMatch{CIDR: netip.PrefixFrom(b, 32)}, Access: entity.AccessRead},
			{Match: entity.ClientMatch{CIDR: netip.PrefixFrom(c, 32)}, Access: entity.AccessNone},
			{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("127.0.0.0/8")}, Access: entity.AccessReadWrite},
		}
	})
	alice := nfsclient.AuthSys(5000, nobodyGID)
	sa := newV4SessionFrom(t, n, minor1, "host-a", a, alice)
	sb := newV4SessionFrom(t, n, minor1, "host-b", b, alice)
	sc := newV4SessionFrom(t, n, minor1, "host-c", c, alice)
	sd := newV4SessionFrom(t, n, minor1, "host-d", d, alice)

	if st := sa.status(t, alice, "host A's WRITE", putFH(f), write4(0, []byte("x"))); st != nfsOK {
		t.Errorf("host A's WRITE claiming alice's uid: status %d, want NFS4_OK", st)
	}
	if st := sb.status(t, alice, "host B's WRITE", putFH(f), write4(0, []byte("x"))); st != nfs4ROFS {
		t.Errorf("host B's WRITE claiming alice's uid: status %d, want NFS4ERR_ROFS", st)
	}
	if st := sc.status(t, alice, "host C's WRITE", putFH(f), write4(0, []byte("x"))); st != nfs4Access {
		t.Errorf("host C's WRITE claiming alice's uid: status %d, want NFS4ERR_ACCESS", st)
	}
	if st := sd.status(t, alice, "host D's WRITE", putFH(f), write4(0, []byte("x"))); st != nfsOK {
		t.Errorf("host D's WRITE claiming alice's uid: status %d, want NFS4_OK", st)
	}
}

// setattrOwner4 is SETATTR4args changing the owner alone (RFC 8881 section
// 18.30.1), FATTR4_OWNER being attribute 36.
func setattrOwner4(owner string) []byte {
	var w nfswire.Writer
	w.Uint32(op4SetAttr)
	anonymous(&w)    // the anonymous stateid
	w.Uint32(2)      // two bitmap words
	w.Uint32(0)      // attributes 0 to 31
	w.Uint32(1 << 4) // attribute 36, FATTR4_OWNER
	var attrs nfswire.Writer
	attrs.String(owner)
	w.Opaque(attrs.Bytes())
	return w.Bytes()
}

// openRead4 is OPEN4args opening the file PUTFH named for read
// (RFC 8881 section 18.16.1), CLAIM_FH naming it by that handle.
func openRead4(clientID uint64, owner string) []byte {
	var w nfswire.Writer
	w.Uint32(op4Open)
	w.Uint32(0) // seqid
	w.Uint32(1) // share_access READ
	w.Uint32(0) // share_deny none
	w.Uint64(clientID)
	w.String(owner)
	w.Uint32(0) // OPEN4_NOCREATE
	w.Uint32(4) // CLAIM_FH
	return w.Bytes()
}

// RFC 21 §13 / RFC 18 §10's "§8.1 privilege" over NFSv4.1 on the composed
// node, its AUTH_SYS half: with Squash=root and a directory user of uid 1500
// granted admin, AUTH_SYS as 1500 is NFS4ERR_PERM changing another's owner
// and NFS4ERR_ACCESS opening another's mode-0600 file, and AUTH_SYS as root
// is squashed to anonymous and refused NFS4ERR_PERM too. Catches an admin
// grant honoured for a claimed uid.
func TestNFSv4PrivilegeAuthSys(t *testing.T) {
	n := newIDNode(t, func(d *identitytest.Directory) {
		d.AddUser(t, "carol", uidNumber(1500))
		d.AddUser(t, "dave", uidNumber(5000))
		d.AddUser(t, "erin", uidNumber(6000))
	})
	cp, fs := n.h.Store().ControlPlane(), n.h.Node().Service()
	proven := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofSecret}}
	find := func(name string) entity.Principal {
		p, err := fs.Find(t.Context(), proven, vfs.Spelling{Scheme: vfs.SchemeQualified, Text: `KORP\` + name})
		if err != nil {
			t.Fatalf(`Find(KORP\%s) with Mint: %v`, name, err)
		}
		return p
	}
	carol, dave, erin := find("carol"), find("dave"), find("erin")
	_ = erin // the owner string below names it by number
	if _, err := cp.SetGrant(t.Context(), entity.ShareGrant{Share: n.share.ID, Principal: carol, Access: entity.AccessAdmin}, 0); err != nil {
		t.Fatalf("grant carol admin: %v", err)
	}
	caughtUp(t, n.h)

	f := n.file(t, "daves", 0o600, entity.Principal{})
	if _, err := fs.SetAttr(t.Context(), rootCall(), vfs.Target{H: f.Handle}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(dave)}); err != nil {
		t.Fatalf("give the file to dave: %v", err)
	}
	// Root lays the file out unsquashed, then the share squashes root: the
	// rows below run with root anonymous.
	n.policy(t, func(p *entity.ExportPolicy) { p.Squash = entity.SquashRoot })

	cred := nfsclient.AuthSys(1500, nobodyGID)
	s := newV4SessionFrom(t, n, minor1, "carol", host(1), cred)
	if st := s.status(t, cred, "carol's chown", putFH(f.Handle), setattrOwner4("6000")); st != nfs4Perm {
		t.Errorf("AUTH_SYS as uid 1500 changing another's owner: status %d, want NFS4ERR_PERM", st)
	}
	if st := s.status(t, cred, "carol's OPEN", putFH(f.Handle), openRead4(s.clientID, "carol")); st != nfs4Access {
		t.Errorf("AUTH_SYS as uid 1500 opening another's mode-0600 file: status %d, want NFS4ERR_ACCESS", st)
	}

	root := nfsclient.AuthSys(0, 0)
	sr := newV4SessionFrom(t, n, minor1, "root", host(2), root)
	if st := sr.status(t, root, "root's chown", putFH(f.Handle), setattrOwner4("6000")); st != nfs4Perm {
		t.Errorf("squashed root changing another's owner: status %d, want NFS4ERR_PERM", st)
	}
}

// getattrOwner4 is GETATTR4args for the owner alone (RFC 8881 section
// 18.7.1), FATTR4_OWNER being attribute 36.
func getattrOwner4() []byte {
	var w nfswire.Writer
	w.Uint32(op4GetAttr)
	w.Uint32(2)
	w.Uint32(0)
	w.Uint32(1 << 4)
	return w.Bytes()
}

// ownerOf answers the owner string the GETATTR whose result r holds named.
func ownerOf(t *testing.T, r *nfswire.Reader, what string) string {
	t.Helper()
	words := u32(t, r, what+": the attribute bitmap's words")
	if _, err := r.Fixed(int(words) * xdrWord); err != nil {
		t.Fatalf("%s: the attribute bitmap: %v", what, err)
	}
	attrs, err := r.Opaque()
	if err != nil {
		t.Fatalf("%s: the attribute list: %v", what, err)
	}
	b, err := nfswire.NewReader(attrs).Opaque()
	if err != nil {
		t.Fatalf("%s: the owner: %v", what, err)
	}
	return string(b)
}

// RFC 18 §10's "root" over NFSv4.1 on the composed node, with Squash none:
// AUTH_SYS uid 0 with no user record changes another's owner, and a file it
// creates is owned by uid 0, a directory user whose uidNumber is 0 included.
// Catches root acting as anonymous, or a directory supplying uid 0.
func TestNFSv4ClaimedRoot(t *testing.T) {
	n := newIDNode(t, func(d *identitytest.Directory) {
		d.AddUser(t, "dave", uidNumber(5000))
		d.AddUser(t, "erin", uidNumber(6000))
		d.AddUser(t, "zero", uidNumber(0))
	})
	fs := n.h.Node().Service()
	proven := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofSecret}}
	find := func(name string) entity.Principal {
		p, err := fs.Find(t.Context(), proven, vfs.Spelling{Scheme: vfs.SchemeQualified, Text: `KORP\` + name})
		if err != nil {
			t.Fatalf(`Find(KORP\%s) with Mint: %v`, name, err)
		}
		return p
	}
	dave, _ := find("dave"), find("erin")
	f := n.file(t, "daves", 0o666, entity.Principal{})
	if _, err := fs.SetAttr(t.Context(), rootCall(), vfs.Target{H: f.Handle}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(dave)}); err != nil {
		t.Fatalf("give the file to dave: %v", err)
	}

	root := nfsclient.AuthSys(0, 0)
	s := newV4SessionFrom(t, n, minor1, "root", host(1), root)
	if st := s.status(t, root, "root's chown", putFH(f.Handle), setattrOwner4("6000")); st != nfsOK {
		t.Errorf("AUTH_SYS as uid 0 changing another's owner: status %d, want NFS4_OK", st)
	}

	call := s.call(root, putFH(n.root), openCreate4(s.clientID, "root-open", "root-made"))
	if st, _ := result4(t, replyOf(t, sendRPC(t, n.dialFrom(t, host(1)), call), "root's OPEN"), "root's OPEN"); st != nfsOK {
		t.Fatalf("root's OPEN creating a file: status %d, want NFS4_OK", st)
	}
	h, _, err := fs.Lookup(t.Context(), rootCall(), n.root, []byte("root-made"))
	if err != nil {
		t.Fatalf("look root's file up: %v", err)
	}
	st, r := result4(t, replyOf(t, sendRPC(t, n.dialFrom(t, host(1)), s.call(root, putFH(h), getattrOwner4())), "GETATTR owner"), "GETATTR owner")
	if st != nfsOK {
		t.Fatalf("GETATTR of root's file: status %d, want NFS4_OK", st)
	}
	if got := ownerOf(t, r, "root's file"); got != "0" {
		t.Errorf("root's file is owned by %q, want \"0\"", got)
	}

}

// openCreate4 is OPEN4args creating name in the directory PUTFH names as
// an unchecked regular file (RFC 8881 section 18.16.1), CLAIM_NULL, of
// size if one is given.
func openCreate4(clientID uint64, owner, name string, size ...uint64) []byte {
	var w nfswire.Writer
	w.Uint32(op4Open)
	w.Uint32(0) // seqid: a new owner's first open
	w.Uint32(3) // share_access READ and WRITE
	w.Uint32(0) // share_deny none
	w.Uint64(clientID)
	w.String(owner)
	w.Uint32(1) // OPEN4_CREATE
	w.Uint32(0) // UNCHECKED4
	if len(size) > 0 {
		w.Uint32(1)      // the creation attribute set's bitmap: one word
		w.Uint32(1 << 4) // FATTR4_SIZE
		w.Uint32(xdrHyperW)
		w.Uint64(size[0])
	} else {
		w.Uint32(0) // the bitmap: none
		w.Uint32(0) // its attribute list: empty
	}
	w.Uint32(0) // CLAIM_NULL
	w.String(name)
	return w.Bytes()
}

// RFC 18 §10's "error is not unknown" over NFSv4.1 on the composed node: a
// store error on the uid index during a claimed AUTH_SYS create is a
// retryable NFS4ERR_DELAY, and the name is not created.
func TestNFSv4ClaimedStoreError(t *testing.T) {
	n := newIDNodeWith(t, func(d *identitytest.Directory) { d.AddUser(t, "alice", uidNumber(5000)) }, nodetest.Faults())
	alice := nfsclient.AuthSys(5000, nobodyGID)
	s := newV4SessionFrom(t, n, minor1, "alice", host(1), alice)

	sched, err := sim.NewSchedule(1, n.h.Clock(), sim.Rule{
		Op:     kvtest.OpGet,
		Key:    "PX‖01*",
		Action: sim.FaultAction{Err: errors.New("injected uid index fault")},
	})
	if err != nil {
		t.Fatalf("schedule the uid index fault: %v", err)
	}
	n.h.KV().SetFault(sched)
	st := s.status(t, alice, "alice's OPEN creating a file", putFH(n.root), openCreate4(s.clientID, "alice-open", "x"))
	n.h.KV().SetFault(nil)
	if st != nfs4Delay {
		t.Errorf("a claimed create with the uid index failing: status %d, want NFS4ERR_DELAY", st)
	}
	if st := s.status(t, alice, "LOOKUP after the refused create", putFH(n.root), lookup4("x")); st != nfs4NoEnt {
		t.Errorf("the name after the refused create: status %d, want NFS4ERR_NOENT", st)
	}
}

// RFC 18 §10's "squash order follows the proof" over NFSv4.1, its AUTH_SYS
// step: Squash all, alice granted read-write, bob none and everyone read; an
// AUTH_SYS claim of alice's uid is refused a WRITE, by the everyone grant.
// Catches a claimed uid given its principal's grant on a squashed share.
func TestNFSv4SquashOrderClaimed(t *testing.T) {
	n := newIDNode(t, func(d *identitytest.Directory) {
		d.AddUser(t, "alice", uidNumber(5000))
		d.AddUser(t, "bob", uidNumber(5001))
	})
	f := n.file(t, "shared", 0o666, entity.Principal{}).Handle
	cp, fs := n.h.Store().ControlPlane(), n.h.Node().Service()
	proven := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofSecret}}
	find := func(name string) entity.Principal {
		p, err := fs.Find(t.Context(), proven, vfs.Spelling{Scheme: vfs.SchemeQualified, Text: `KORP\` + name})
		if err != nil {
			t.Fatalf(`Find(KORP\%s) with Mint: %v`, name, err)
		}
		return p
	}
	alice, bob := find("alice"), find("bob")
	for _, g := range []entity.ShareGrant{
		{Share: n.share.ID, Principal: entity.Everyone, Access: entity.AccessRead},
		{Share: n.share.ID, Principal: alice, Access: entity.AccessReadWrite},
		{Share: n.share.ID, Principal: bob, Access: entity.AccessNone},
	} {
		expect := uint64(0)
		if cur, found, err := cp.ShareGrant(t.Context(), n.share.ID, g.Principal); err != nil {
			t.Fatalf("read %v's grant: %v", g.Principal, err)
		} else if found {
			expect = cur.Version
		}
		if _, err := cp.SetGrant(t.Context(), g, expect); err != nil {
			t.Fatalf("grant %v: %v", g.Principal, err)
		}
	}
	n.policy(t, func(p *entity.ExportPolicy) { p.Squash = entity.SquashAll })

	claimed := nfsclient.AuthSys(5000, nobodyGID)
	s := newV4SessionFrom(t, n, minor1, "alice", host(1), claimed)
	if st := s.status(t, claimed, "alice's claimed WRITE", putFH(f), write4(0, []byte("x"))); st != nfs4Access {
		t.Errorf("AUTH_SYS claiming alice's uid on a Squash all share: status %d, want a refusal", st)
	}
}
