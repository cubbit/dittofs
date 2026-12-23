package node_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/secrets"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The MOUNT and NFSv3 numbers these rows send and read, from RFC 1813, past
// those nfs_gss_test.go names.
const (
	progMount         = 100005
	procMnt           = 1
	procSetattr       = 2
	procRead          = 6
	procWrite         = 7
	mnt3ErrAcces      = 13
	nfs3ErrROFS       = 30
	nfs3ErrFault      = 10006           // NFS3ERR_SERVERFAULT
	nobodyGID         = 65534           // a claimed gid that maps to anonymous, never asked of the directory
	directoryTTL      = 5 * time.Minute // the directory cache's default TTL
	identitySharePath = "/ids"
)

// idNode is a node serving NFS on loopback over identitytest's directory as
// the installation's directory, with one share, /ids, whose root everyone
// may read and write, squashing nobody.
type idNode struct {
	h     *nodetest.Harness
	d     *identitytest.Directory
	share entity.Share
	root  vfs.Handle
	addr  netip.AddrPort
}

// newIDNode starts the node, the directory's entries added by seed before
// it starts. adaptertest.CheckLeaks runs first, so its check follows the
// node's stop.
func newIDNode(t *testing.T, seed func(d *identitytest.Directory)) *idNode {
	t.Helper()
	return newIDNodeWith(t, seed, nodetest.InMemory())
}

// newIDNodeWith is newIDNode over the store and journal the options name: a
// row that faults the store replaces InMemory with Faults.
func newIDNodeWith(t *testing.T, seed func(d *identitytest.Directory), opts ...nodetest.Option) *idNode {
	t.Helper()
	return newIDNodeKeytab(t, seed, nil, opts...)
}

// newIDNodeKeytab is newIDNodeWith holding keytab, when not nil, as
// identity.keytab from before the node starts.
func newIDNodeKeytab(t *testing.T, seed func(d *identitytest.Directory), keytab []byte, opts ...nodetest.Option) *idNode {
	t.Helper()
	return newIDNodeOver(t, identitytest.NewDirectory("DC=corp,DC=example"), seed, keytab, opts...)
}

// newIDNodeOver is newIDNodeKeytab over the directory d, whose naming
// context is DC=corp,DC=example.
func newIDNodeOver(t *testing.T, d *identitytest.Directory, seed func(d *identitytest.Directory), keytab []byte, opts ...nodetest.Option) *idNode {
	t.Helper()
	adaptertest.CheckLeaks(t, nil)
	if seed != nil {
		seed(d)
	}
	h := nodetest.New(t, append(opts, nodetest.WithNew(node.NewWithDirectory(d.Dial, nil)))...)
	p := sealer(t, h)
	rows := adapterRows("adapters.nfs", true, 0)
	if keytab != nil {
		ref := entity.SecretRef(uuid.New())
		seal(t, h, p, secrets.Protocol, entity.SecretKeytab, entity.SecretOwner{Scope: installationScope, Key: "identity.keytab"}, ref, keytab)
		rows["identity.keytab"] = refJSON(ref)
	}
	putSettings(t, h, rows)
	configure(t, h, storeA)
	sh := createShare(t, h, "ids", storeA)
	if _, err := h.Store().ControlPlane().SetGrant(t.Context(), entity.ShareGrant{Share: sh.ID, Principal: entity.Everyone, Access: entity.AccessReadWrite}, 0); err != nil {
		t.Fatalf("grant everyone the share: %v", err)
	}
	started(t, h)
	directoryRecord(t, h, p, d, "KORP")
	n := &idNode{h: h, d: d, share: sh, root: entity.NewHandle(sh.ID, sh.Root),
		addr: nfsAt(t, h)}
	// A new share squashes root; these rows lay out their files as root.
	n.policy(t, func(p *entity.ExportPolicy) { p.Squash = entity.SquashNone })
	return n
}

// host is the loopback address 127.0.0.i, which a client binds as its
// source.
func host(i byte) netip.Addr { return netip.AddrFrom4([4]byte{127, 0, 0, i}) }

// policy rewrites the share's export policy through change.
func (n *idNode) policy(t *testing.T, change func(*entity.ExportPolicy)) {
	t.Helper()
	cp := n.h.Store().ControlPlane()
	pol, err := cp.ExportPolicy(t.Context(), n.share.ID)
	if err != nil {
		t.Fatalf("read the share's export policy: %v", err)
	}
	change(&pol)
	if _, err := cp.PutExportPolicy(t.Context(), pol, pol.Version); err != nil {
		t.Fatalf("write the share's export policy: %v", err)
	}
	caughtUp(t, n.h)
}

// rootCall is the claim of uid 0 from 127.0.0.200, through which the test
// lays out its files on the service: root, privileged on a share that does
// not squash it.
func rootCall() vfs.Call {
	return vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofClaimed, Client: host(200)}, Caps: vfs.NFSv3Caps}
}

// file creates a regular file named name in the share's root as root, mode
// mode, and, when who is set, gives it an ACL letting only who read it.
func (n *idNode) file(t *testing.T, name string, mode uint32, who entity.Principal) vfs.CreateResult {
	t.Helper()
	fs := n.h.Node().Service()
	f, err := fs.Create(t.Context(), rootCall(), n.root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(mode)})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	if !who.IsZero() {
		acl := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes, Who: who}}}
		if _, err := fs.SetACL(t.Context(), rootCall(), vfs.Target{H: f.Handle}, acl); err != nil {
			t.Fatalf("set %s's ACL: %v", name, err)
		}
	}
	return f
}

// dialFrom is the scripted client on the node's NFS port from the source
// address from, closed when the test ends.
func (n *idNode) dialFrom(t *testing.T, from netip.Addr) *nfsclient.Client {
	t.Helper()
	c, err := nfsclient.DialFrom(t.Context(), from, n.addr)
	if err != nil {
		t.Fatalf("dial the node's NFS port from %v: %v", from, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// call sends proc of prog with args over cred and answers the status its
// accepted reply's body opens with: an nfsstat3 or a mountstat3.
func call(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, prog, proc uint32, args []byte, what string) (uint32, []byte) {
	t.Helper()
	rep, err := c.Do(gssWithin(t), nfsclient.Call{Prog: prog, Vers: 3, Proc: proc, Cred: cred, Args: args})
	if err != nil || rep.Denied || rep.Stat != 0 || len(rep.Body) < 4 {
		t.Fatalf("%s = %+v, %v; want an accepted reply carrying a status", what, rep, err)
	}
	return binary.BigEndian.Uint32(rep.Body), rep.Body[4:]
}

// xdrOpaque is b as an XDR variable-length opaque.
func xdrOpaque(b []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(b)))
	out = append(out, b...)
	return append(out, make([]byte, (4-len(b)%4)%4)...)
}

// mnt sends MNT of the share's path over cred and answers its mountstat3.
func (n *idNode) mnt(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, what string) uint32 {
	t.Helper()
	st, _ := call(t, c, cred, progMount, procMnt, xdrOpaque([]byte(identitySharePath)), what)
	return st
}

// getattr sends GETATTR of fh over cred and answers its nfsstat3 and, on
// NFS3_OK, the fattr3's uid.
func getattr(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, fh []byte, what string) (uint32, uint32) {
	t.Helper()
	st, body := call(t, c, cred, progNFS, procGetattr, xdrOpaque(fh), what)
	if st != nfs3OK {
		return st, 0
	}
	if len(body) < 16 {
		t.Fatalf("%s: an fattr3 of %d bytes", what, len(body))
	}
	return st, binary.BigEndian.Uint32(body[12:]) // past type, mode and nlink
}

// read sends a READ of one byte of fh at offset 0 over cred and answers its
// nfsstat3.
func read(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, fh []byte, what string) uint32 {
	t.Helper()
	args := binary.BigEndian.AppendUint64(xdrOpaque(fh), 0)
	st, _ := call(t, c, cred, progNFS, procRead, binary.BigEndian.AppendUint32(args, 1), what)
	return st
}

// write sends an UNSTABLE WRITE of one byte to fh at offset 0 over cred and
// answers its nfsstat3.
func write(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, fh []byte, what string) uint32 {
	t.Helper()
	args := binary.BigEndian.AppendUint64(xdrOpaque(fh), 0)
	args = binary.BigEndian.AppendUint32(args, 1) // count
	args = binary.BigEndian.AppendUint32(args, 0) // UNSTABLE
	st, _ := call(t, c, cred, progNFS, procWrite, append(args, xdrOpaque([]byte{'x'})...), what)
	return st
}

// chown sends a SETATTR of fh setting its uid alone, unguarded, over cred
// and answers its nfsstat3.
func chown(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, fh []byte, uid uint32, what string) uint32 {
	t.Helper()
	args := xdrOpaque(fh)
	// sattr3: mode unset, uid set, gid and size unset, atime and mtime
	// DONT_CHANGE; then no guard.
	for _, w := range []uint32{0, 1, uid, 0, 0, 0, 0, 0} {
		args = binary.BigEndian.AppendUint32(args, w)
	}
	st, _ := call(t, c, cred, progNFS, procSetattr, args, what)
	return st
}

// uidNumber is the directory attribute holding uid.
func uidNumber(uid uint32) map[string][][]byte {
	return map[string][][]byte{"uidNumber": {[]byte(strconv.FormatUint(uint64(uid), 10))}}
}

// holder is the principal the store holds uid for, the zero one for none.
func (n *idNode) holder(t *testing.T, uid uint32) entity.Principal {
	t.Helper()
	p, err := n.h.Store().Principals().ByProtocolID(t.Context(), entity.ProtocolID{Scheme: entity.SchemeUID, Value: strconv.FormatUint(uint64(uid), 10)})
	if err != nil {
		return entity.Principal{}
	}
	return p
}

// RFC 18 section 10's "one uid, two proofs", its AUTH_SYS step through
// NFSv3 on the composed node: alice, a directory user in Finance, reads a
// file whose ACL grants Finance alone, proven by a ticket at the service.
// Her uid claimed over AUTH_SYS from another host, with a gid no principal
// holds, is refused NFS3ERR_ACCES, its call a caller-cache miss. Catches the
// claimed caller served the proven one's caller, or given the directory's
// groups, through the adapter.
func TestNFSv3OneUIDTwoProofs(t *testing.T) {
	var aliceDN string
	n := newIDNode(t, func(d *identitytest.Directory) {
		aliceDN = d.AddUser(t, "alice", uidNumber(5000))
		d.AddGroup(t, "Finance", map[string][][]byte{"member": {[]byte(aliceDN)}})
	})
	ctx, fs := t.Context(), n.h.Node().Service()
	proven := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofSecret}}
	find := func(name string) entity.Principal {
		p, err := fs.Find(ctx, proven, vfs.Spelling{Scheme: vfs.SchemeQualified, Text: `KORP\` + name})
		if err != nil {
			t.Fatalf(`Find(KORP\%s) with Mint: %v`, name, err)
		}
		return p
	}
	finance, alice := find("Finance"), find("alice")
	f := n.file(t, "ledger", 0o600, finance).Handle

	ticket := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofTicket, Protection: vfs.ProtectionPrivacy, Client: host(1),
		Evidence: vfs.Evidence{Principal: alice, Expires: n.h.Clock().Now().Add(24 * time.Hour)}}, Caps: vfs.NFSv4Caps}
	if _, err := fs.Read(ctx, ticket, vfs.Anonymous(f), 0, make([]byte, 1)); err != nil {
		t.Fatalf("alice's read signed in, through Finance: %v, want granted", err)
	}
	hits := series(t, n.h, "dittofs_vfs_caller_cache_hits_total", "")
	misses := series(t, n.h, "dittofs_vfs_caller_cache_misses_total", "")
	c := n.dialFrom(t, host(2))
	if got := read(t, c, nfsclient.AuthSys(5000, 4999), f, "alice's uid claimed from another host"); got != nfs3ErrAcces {
		t.Errorf("alice's uid claimed from another host, reading a Finance-only file: status %d, want NFS3ERR_ACCES", got)
	}
	if got := series(t, n.h, "dittofs_vfs_caller_cache_misses_total", "") - misses; got != 1 {
		t.Errorf("caller cache misses for the claimed READ: %v, want 1", got)
	}
	if got := series(t, n.h, "dittofs_vfs_caller_cache_hits_total", "") - hits; got != 0 {
		t.Errorf("caller cache hits for the claimed READ: %v, want 0", got)
	}
}

// RFC 18 section 10's "client in the key" through NFSv3 on the composed
// node: hosts A, B and C, which the share admits read-write, read-only and
// not at all, send identical AUTH_SYS claims of a directory user's uid. A's
// WRITE is NFS3_OK, B's NFS3ERR_ROFS, and C's MNT MNT3ERR_ACCES; host D,
// admitted read-write as A is, writes too. No call is served a caller another
// host's call built; A's second WRITE is. Catches the adapter handing
// admission another address than the connection's, and a cache key without
// it, through which D would be served A's caller.
func TestNFSv3ClientInTheKey(t *testing.T) {
	n := newIDNode(t, func(d *identitytest.Directory) { d.AddUser(t, "alice", uidNumber(5000)) })
	shared := n.file(t, "shared", 0o666, entity.Principal{})
	f := shared.Handle
	// A new journal refuses a write retry-later while it makes its spare
	// segments; the write waits that out before any claim is sent.
	if err := writeSpared(t, n.h, n.share.ID, shared.File.ID, 0, []byte("x")); err != nil {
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
	root, alice := nfsclient.AuthSys(0, 0), nfsclient.AuthSys(5000, nobodyGID)
	ca, cb, cc, cd := n.dialFrom(t, a), n.dialFrom(t, b), n.dialFrom(t, c), n.dialFrom(t, d)
	// root is a local principal, never cached, so these mounts leave no
	// caller behind.
	for _, m := range []struct {
		name string
		c    *nfsclient.Client
	}{{"A", ca}, {"B", cb}, {"D", cd}} {
		if got := n.mnt(t, m.c, root, "host "+m.name+"'s MNT"); got != 0 {
			t.Fatalf("host %s's MNT as root: status %d, want MNT3_OK", m.name, got)
		}
	}
	hits := series(t, n.h, "dittofs_vfs_caller_cache_hits_total", "")
	if got := write(t, ca, alice, f, "host A's WRITE"); got != nfs3OK {
		t.Errorf("host A's WRITE claiming alice's uid: status %d, want NFS3_OK", got)
	}
	if got := write(t, cb, alice, f, "host B's WRITE"); got != nfs3ErrROFS {
		t.Errorf("host B's WRITE claiming alice's uid: status %d, want NFS3ERR_ROFS", got)
	}
	if got := n.mnt(t, cc, alice, "host C's MNT"); got != mnt3ErrAcces {
		t.Errorf("host C's MNT claiming alice's uid: status %d, want MNT3ERR_ACCES", got)
	}
	if got := write(t, cd, alice, f, "host D's WRITE"); got != nfs3OK {
		t.Errorf("host D's WRITE claiming alice's uid: status %d, want NFS3_OK", got)
	}
	if got := series(t, n.h, "dittofs_vfs_caller_cache_hits_total", "") - hits; got != 0 {
		t.Errorf("caller cache hits across the four hosts: %v, want 0", got)
	}
	if got := write(t, ca, alice, f, "host A's second WRITE"); got != nfs3OK {
		t.Fatalf("host A's second WRITE: status %d, want NFS3_OK", got)
	}
	if got := series(t, n.h, "dittofs_vfs_caller_cache_hits_total", "") - hits; got != 1 {
		t.Errorf("caller cache hits after host A's second WRITE: %v, want 1, alice's claimed caller cached", got)
	}
}

// RFC 18 section 10's "root", its AUTH_SYS clauses through NFSv3 on the
// composed node: with Squash none, uid 0, which no user record holds,
// changes a file's owner with SETATTR, and GETATTR shows the new owner; with
// Squash root, its SETATTR is NFS3ERR_PERM, as chown(2) answers a caller
// that does not own the file, and the owner stays.
// Catches a claimed uid 0 not mapped to root, or kept privileged under a
// root squash.
func TestNFSv3ClaimedRoot(t *testing.T) {
	n := newIDNode(t, nil)
	carol := entity.User{Principal: entity.NewUser(), Name: "carol", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "1500"}}}
	if _, err := n.h.Store().ControlPlane().PutUser(t.Context(), carol, 0, entity.Alloc{RID: true}); err != nil {
		t.Fatalf("write carol: %v", err)
	}
	f := n.file(t, "owned", 0o644, entity.Principal{}).Handle
	c, root := n.dialFrom(t, host(1)), nfsclient.AuthSys(0, 0)
	if got := chown(t, c, root, f, 1500, "root's SETATTR, Squash none"); got != nfs3OK {
		t.Fatalf("root's SETATTR of the owner to uid 1500, Squash none: status %d, want NFS3_OK", got)
	}
	if st, uid := getattr(t, c, root, f, "GETATTR after root's SETATTR"); st != nfs3OK || uid != 1500 {
		t.Errorf("GETATTR after root's SETATTR: status %d, uid %d; want NFS3_OK, 1500", st, uid)
	}
	n.policy(t, func(p *entity.ExportPolicy) { p.Squash = entity.SquashRoot })
	if got := chown(t, c, root, f, 0, "root's SETATTR, Squash root"); got != nfs3ErrPerm {
		t.Errorf("root's SETATTR of the owner to uid 0, Squash root: status %d, want NFS3ERR_PERM", got)
	}
	if st, uid := getattr(t, c, root, f, "GETATTR after the squashed SETATTR"); st != nfs3OK || uid != 1500 {
		t.Errorf("GETATTR after the squashed SETATTR: status %d, uid %d; want NFS3_OK, 1500", st, uid)
	}
}

// RFC 18 section 10's "AUTH_SYS from the directory" through NFSv3 on the
// composed node: the uidNumber of a directory entry no record holds, claimed
// over AUTH_SYS, makes the caller that entry's minted principal, holding the
// entry's uid. It reads a file whose ACL grants that principal alone, NFS3_OK,
// and is refused one whose ACL grants authenticated users alone,
// NFS3ERR_ACCES. Catches the adapter's uid not reaching the directory, and a
// minted claimed caller taken as authenticated.
func TestNFSv3ClaimedUIDFromTheDirectory(t *testing.T) {
	n := newIDNode(t, func(d *identitytest.Directory) { d.AddUser(t, "bob", uidNumber(5000)) })
	c, bob := n.dialFrom(t, host(1)), nfsclient.AuthSys(5000, nobodyGID)
	if got := n.mnt(t, c, bob, "bob's MNT"); got != 0 {
		t.Fatalf("bob's MNT, his uid no record holds: status %d, want MNT3_OK", got)
	}
	p := n.holder(t, 5000)
	u, err := n.h.Store().Principals().User(t.Context(), p)
	if err != nil || u.Name != "bob" {
		t.Fatalf("the store's holder of uid 5000 after bob's MNT: %v named %q, %v; want the minted bob", p, u.Name, err)
	}
	for _, row := range []struct {
		name string
		who  entity.Principal
		want uint32
	}{{"bobs", p, nfs3OK}, {"authenticated", entity.AuthenticatedUsers, nfs3ErrAcces}} {
		if got := read(t, c, bob, n.file(t, row.name, 0o600, row.who).Handle, "bob's READ of "+row.name); got != row.want {
			t.Errorf("bob's claimed READ of a file only %s may read: status %d, want %d", row.name, got, row.want)
		}
	}
}

// RFC 18 section 10's "mint from a claim, guarded" through NFSv3 on the
// composed node, but for its cap step: 100 uids the directory lacks, claimed
// from one address, are each NFS3_OK as anonymous, counted unmapped, and
// write nothing. Three entries claimed and minted then change in the
// directory: past the TTL, the renamed one keeps its principal under the new
// name, and the disabled and the deleted ones are NFS3ERR_ACCES. Catches a
// mint on the client's word, and a minted record bound to the entry's name
// or never refreshed, through the adapter.
func TestNFSv3MintFromAClaimGuarded(t *testing.T) {
	dns := map[string]string{}
	names := []string{"ren", "dis", "del"}
	n := newIDNode(t, func(d *identitytest.Directory) {
		for i, name := range names {
			dns[name] = d.AddUser(t, name, uidNumber(uint32(7000+i)))
		}
	})
	unmapped := seriesValue(t, n.h.Metrics().Registry(), "dittofs_identity_unmapped_total", []string{"uid"})
	before := counters(t, n.h).Principals
	c := n.dialFrom(t, host(4))
	for i := range 100 {
		uid := uint32(100000 + i)
		if st, _ := getattr(t, c, nfsclient.AuthSys(uid, nobodyGID), n.root, "an unknown uid's GETATTR"); st != nfs3OK {
			t.Fatalf("GETATTR claiming uid %d, which the directory lacks: status %d, want NFS3_OK as anonymous", uid, st)
		}
	}
	if got := seriesValue(t, n.h.Metrics().Registry(), "dittofs_identity_unmapped_total", []string{"uid"}) - unmapped; got != 100 {
		t.Errorf("identity_unmapped_total{scheme=uid} over 100 unknown uids: %v, want 100", got)
	}
	if got := counters(t, n.h).Principals; got != before {
		t.Errorf("principals generation after 100 unknown uids: %d, want %d, nothing written", got, before)
	}

	c = n.dialFrom(t, host(1))
	held := map[string]entity.Principal{}
	for i, name := range names {
		if st, _ := getattr(t, c, nfsclient.AuthSys(uint32(7000+i), nobodyGID), n.root, name+"'s GETATTR"); st != nfs3OK {
			t.Fatalf("%s's claimed GETATTR: status %d, want NFS3_OK", name, st)
		}
		held[name] = n.holder(t, uint32(7000+i))
	}
	n.d.Modify(dns["ren"], map[string][][]byte{"sAMAccountName": {[]byte("renamed")}})
	n.d.Modify(dns["dis"], map[string][][]byte{"userAccountControl": {[]byte("514")}})
	n.d.Delete(dns["del"])
	n.h.Clock().Advance(directoryTTL + time.Second)
	if st, _ := getattr(t, c, nfsclient.AuthSys(7000, nobodyGID), n.root, "the renamed entry's GETATTR"); st != nfs3OK {
		t.Errorf("the renamed entry's claimed GETATTR past the TTL: status %d, want NFS3_OK", st)
	}
	if u, err := n.h.Store().Principals().User(t.Context(), held["ren"]); err != nil || u.Name != "renamed" || n.holder(t, 7000) != held["ren"] {
		t.Errorf("the renamed entry's principal past the TTL: %v named %q, %v, uid 7000 held by %v; want %v named renamed", held["ren"], u.Name, err, n.holder(t, 7000), held["ren"])
	}
	for i, name := range []string{"dis", "del"} {
		if st, _ := getattr(t, c, nfsclient.AuthSys(uint32(7001+i), nobodyGID), n.root, name+"'s GETATTR past the TTL"); st != nfs3ErrAcces {
			t.Errorf("the %s entry's claimed GETATTR past the TTL: status %d, want NFS3ERR_ACCES", name, st)
		}
	}
}

// RFC 18 section 10's "mint from a claim, guarded", its cap step through
// NFSv3 on the composed node: 33 directory users with no group claim their
// uids from each of four addresses at once, 132 in all. Each user costs its
// address three lookups, its uid, its closure and its entry read, so no
// address passes its 100; only the node's mint cap refuses. At most 100
// records are minted, each GETATTR NFS3_OK is a minted user's, and every
// other is NFS3ERR_SERVERFAULT, never anonymous. Catches the mint cap gone,
// or its refusal answered as anonymous, through the adapter.
func TestNFSv3MintCap(t *testing.T) {
	const perHost = 33
	froms := []netip.Addr{host(1), host(2), host(4), host(5)}
	n := newIDNode(t, func(d *identitytest.Directory) {
		for i := range len(froms) * perHost {
			d.AddUser(t, fmt.Sprintf("m%03d", i), uidNumber(uint32(50000+i)))
		}
	})
	unmapped := seriesValue(t, n.h.Metrics().Registry(), "dittofs_identity_unmapped_total", []string{"uid"})
	var mu sync.Mutex
	got := map[uint32]int{}
	var wg sync.WaitGroup
	for a, from := range froms {
		c := n.dialFrom(t, from)
		wg.Go(func() {
			for i := range perHost {
				uid := uint32(50000 + a*perHost + i)
				rep, err := c.Do(gssWithin(t), nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procGetattr, Cred: nfsclient.AuthSys(uid, nobodyGID), Args: xdrOpaque(n.root)})
				if err != nil || rep.Denied || rep.Stat != 0 || len(rep.Body) < 4 {
					t.Errorf("uid %d's GETATTR from %v = %+v, %v; want an accepted reply carrying a status", uid, from, rep, err)
					return
				}
				mu.Lock()
				got[binary.BigEndian.Uint32(rep.Body)]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	users := series(t, n.h, "dittofs_identity_mints_total", "user")
	groups := series(t, n.h, "dittofs_identity_mints_total", "group")
	if got[nfs3OK]+got[nfs3ErrFault] != len(froms)*perHost || got[nfs3ErrFault] == 0 {
		t.Errorf("the 132 users' GETATTRs answered %v, want only NFS3_OK and NFS3ERR_SERVERFAULT, some of each", got)
	}
	if float64(got[nfs3OK]) != users {
		t.Errorf("GETATTRs answered NFS3_OK %d, users minted %v: want one minted user per NFS3_OK", got[nfs3OK], users)
	}
	if users+groups > 100 {
		t.Errorf("records minted within the minute: %v users and %v groups, want at most 100", users, groups)
	}
	if d := seriesValue(t, n.h.Metrics().Registry(), "dittofs_identity_unmapped_total", []string{"uid"}) - unmapped; d != 0 {
		t.Errorf("identity_unmapped_total{scheme=uid} over held uids: %v, want 0, none taken as anonymous", d)
	}
}

// RFC 18 section 10's "ManageGIDs" through NFSv3 on the composed node:
// alice, a store user in 20 store groups, claims her uid and the first
// group's gid over AUTH_SYS and READs a file whose ACL grants only the 20th
// group: NFS3ERR_ACCES with ManageGIDs off, NFS3_OK with it on. Catches the
// export policy's ManageGIDs not reaching resolution on a running node.
func TestNFSv3ManageGIDs(t *testing.T) {
	n := newIDNode(t, nil)
	ctx, cp := t.Context(), n.h.Store().ControlPlane()
	alice := entity.User{Principal: entity.NewUser(), Name: "alice", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "6000"}}}
	if _, err := cp.PutUser(ctx, alice, 0, entity.Alloc{RID: true}); err != nil {
		t.Fatalf("write alice: %v", err)
	}
	var last entity.Principal
	for i := range 20 {
		gid := strconv.Itoa(7001 + i)
		g := entity.Group{Principal: entity.NewGroup(), Name: "g" + gid, IDs: entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: gid}}}
		if _, err := cp.PutGroup(ctx, g, 0, entity.Alloc{RID: true}); err != nil {
			t.Fatalf("write group %s: %v", g.Name, err)
		}
		if err := cp.AddMember(ctx, entity.Membership{Group: g.Principal, Member: alice.Principal}); err != nil {
			t.Fatalf("add alice to %s: %v", g.Name, err)
		}
		last = g.Principal
	}
	caughtUp(t, n.h)
	f := n.file(t, "ledger", 0o600, last).Handle
	c, cred := n.dialFrom(t, host(1)), nfsclient.AuthSys(6000, 7001)
	for _, row := range []struct {
		on   bool
		want uint32
	}{{false, nfs3ErrAcces}, {true, nfs3OK}} {
		n.policy(t, func(p *entity.ExportPolicy) { p.ManageGIDs = row.on })
		if got := read(t, c, cred, f, "alice's READ"); got != row.want {
			t.Errorf("alice's claimed READ of a file only her 20th group may read, ManageGIDs %v: status %d, want %d", row.on, got, row.want)
		}
	}
}

// The NFSv3 CREATE numbers TestNFSv3ClaimedUIDUnderSSSD sends (RFC 1813).
const (
	procCreate      = 8
	createUnchecked = 0 // createmode3 UNCHECKED
	sattr3Fields    = 6 // mode, uid, gid, size, atime, mtime, each set_it false
	xdrWordLen      = 4
	sidReadWait     = 30 * time.Second // the backstop the domain SID read is waited for under
	worldWritable   = 0o777
)

// The directory principal the sssd row claims: RID 1107 of
// S-1-5-21-123-456-789, whose formula ID under SSSD's defaults is 1842601107.
const (
	sssdDomain  = "S-1-5-21-123-456-789"
	sssdFormula = 1_842_601_107
)

// create sends a CREATE of name, UNCHECKED and setting nothing, in dir over
// cred, and answers its nfsstat3 and the new file's handle.
func create(t *testing.T, c *nfsclient.Client, cred nfsclient.Auth, dir []byte, name, what string) (uint32, []byte) {
	t.Helper()
	args := append(xdrOpaque(dir), xdrOpaque([]byte(name))...)
	args = binary.BigEndian.AppendUint32(args, createUnchecked)
	args = append(args, make([]byte, sattr3Fields*xdrWordLen)...)
	st, body := call(t, c, cred, progNFS, procCreate, args, what)
	if st != nfs3OK {
		return st, nil
	}
	if len(body) < 2*xdrWordLen || binary.BigEndian.Uint32(body) != 1 {
		t.Fatalf("%s: a CREATE3resok with no handle", what)
	}
	n := binary.BigEndian.Uint32(body[xdrWordLen:])
	if uint32(len(body)-2*xdrWordLen) < n {
		t.Fatalf("%s: a handle of %d bytes in a body of %d", what, n, len(body))
	}
	return st, body[2*xdrWordLen : 2*xdrWordLen+int(n)]
}

// RFC 18 section 10's "claimed uid end to end", its NFSv3 half under sssd: an
// AUTH_SYS CREATE claiming the formula ID of RID 1107, which no record holds,
// mints that entry's principal with the formula ID, owns the file, and
// GETATTR shows the formula ID. Catches the adapter's uid asked by uidNumber
// under sssd, and the formula ID not reaching the owner shown.
func TestNFSv3ClaimedUIDUnderSSSD(t *testing.T) {
	d0, err := sid.ParseSIDString(sssdDomain)
	if err != nil {
		t.Fatal(err)
	}
	var domain bytes.Buffer
	sid.EncodeSID(&domain, d0)
	d := identitytest.NewDirectoryIn("DC=corp,DC=example", domain.Bytes())
	n := newIDNodeOver(t, d, func(d *identitytest.Directory) {
		d.AddUser(t, "bob", map[string][][]byte{"objectSid": {directory.WithRID(domain.Bytes(), 1107)}})
	}, nil)
	putSetting(t, n.h, "identity.id_source", `{"source":"sssd"}`)
	caughtUp(t, n.h)
	stored := func() string {
		in, err := n.h.Store().Installation(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return in.IDMap.DomainSID
	}
	// The read runs on identity's own goroutine, which no hook here reaches,
	// so the test polls the record it writes.
	for deadline := time.Now().Add(sidReadWait); stored() != sssdDomain; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the stored domain SID %q after the sssd apply, want %s", stored(), sssdDomain)
		}
	}
	// The SID is stored and applied under identity's lock; an apply that
	// takes it after the store, of settings leaving RID 1107's slice where
	// it was, so holds the SID.
	putSetting(t, n.h, "identity.id_source", `{"source":"sssd","helpers":9}`)
	caughtUp(t, n.h)

	// A directory any user may create in, so the CREATE's answer is the
	// mapping's, not the root directory's mode.
	open, err := n.h.Node().Service().Create(t.Context(), rootCall(), n.root, []byte("open"),
		vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: entity.Attrs{}.WithMode(worldWritable)})
	if err != nil {
		t.Fatalf("create the open directory: %v", err)
	}
	c, bob := n.dialFrom(t, host(1)), nfsclient.AuthSys(sssdFormula, nobodyGID)
	st, fh := create(t, c, bob, open.Handle, "bobs", "bob's CREATE")
	if st != nfs3OK {
		t.Fatalf("bob's CREATE claiming uid %d: status %d, want NFS3_OK", sssdFormula, st)
	}
	if st, uid := getattr(t, c, bob, fh, "bob's GETATTR"); st != nfs3OK || uid != sssdFormula {
		t.Errorf("GETATTR of bob's file: status %d, owner %d; want NFS3_OK, %d", st, uid, sssdFormula)
	}
	p := n.holder(t, sssdFormula)
	u, err := n.h.Store().Principals().User(t.Context(), p)
	if err != nil {
		t.Fatalf("the holder of uid %d: %v", sssdFormula, err)
	}
	var got string
	for _, id := range u.IDs {
		if id.Scheme == entity.SchemeSID {
			if v, _, err := sid.DecodeSID([]byte(id.Value)); err == nil {
				got = sid.FormatSID(v)
			}
		}
	}
	if got != sssdDomain+"-1107" {
		t.Errorf("the owner's SID %q, want %s-1107", got, sssdDomain)
	}
}
