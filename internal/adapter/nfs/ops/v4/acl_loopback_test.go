package v4

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The numbers the ACL loopback rows send: the group the ACL attributes row
// names, the session grant that cannot carry the large acl, and that acl's
// entry count, whose encoding, at 24 or 28 bytes an entry, passes the grant
// while some entries would fit it.
const (
	staffGID      = 3000
	smallGrant    = 512
	largeACLCount = 32
	sessionOps    = 8 // ca_maxoperations of the small session
)

// aclLoop is a node serving NFSv4 over loopback, a scripted client dialled
// to it, and alice, a user the share grants who holds no privilege, calling
// under AUTH_SYS with her uid: the non-administrator RFC 21 section 13's ACL
// rows run as.
type aclLoop struct {
	*loopNode
	cl     *nfsclient.Client
	alice  vfs.Call
	uid    uint32
	domain string
	sess   *loopSession
}

func newACLLoop(t *testing.T) *aclLoop {
	t.Helper()
	n := budgetNode(t)
	alice := adaptertest.OtherUser(t, n.mem)
	n.mem.Grant(t, n.mem.Store.Share.ID, alice.Identity.Evidence.Principal)
	uid, err := n.mem.Spell(t.Context(), alice.Identity.Evidence.Principal, vfs.SchemeUID)
	if err != nil {
		t.Fatalf("Spell of alice's uid: %v", err)
	}
	sp, err := n.mem.Spell(t.Context(), n.mem.Store.Admin.Principal, vfs.SchemeOwner)
	if err != nil {
		t.Fatalf("Spell of the administrator's owner string: %v", err)
	}
	_, domain, _ := strings.Cut(sp.Text, "@")
	return &aclLoop{
		loopNode: n.loopNode,
		cl:       n.dial(t),
		alice:    alice,
		uid:      uid.Num,
		domain:   domain,
		sess:     &loopSession{id: n.session(t, fore(1<<20, 4<<10, 8))},
	}
}

// compound is a COMPOUND at minor sent as alice on h, its PUTFH first, under
// AUTH_SYS claiming her uid as its gid too, which no group holds. From NFSv4.1
// a SEQUENCE opens it, since an operation outside a session is refused.
func (l *aclLoop) compound(t *testing.T, minor uint32, h vfs.Handle) *loopCompound {
	c := newLoopCompound(t, minor)
	if minor >= from41.First {
		c.sessioned(l.sess)
	}
	return c.as(l.uid, l.uid).op(codePutFH, &putfhArgs{Object: h})
}

// setattr is alice's SETATTR of a on h at minor: its result.
func (l *aclLoop) setattr(t *testing.T, minor uint32, h vfs.Handle, a fattr) loopResult {
	t.Helper()
	c := l.compound(t, minor, h).op(codeSetAttr, &setattrArgs{Attrs: a})
	r := c.do(l.cl)
	if len(r.results) != len(c.codes) || r.results[0].status != statusOK {
		t.Fatalf("minor %d: PUTFH and SETATTR answered %d with %v, want both results, PUTFH NFS4_OK", minor, r.status, r.results)
	}
	return r.results[1]
}

// getattr is alice's GETATTR of bits on h at minor: its result.
func (l *aclLoop) getattr(t *testing.T, minor uint32, h vfs.Handle, bits ...int) loopResult {
	t.Helper()
	c := l.compound(t, minor, h).op(codeGetAttr, askFor(bits...))
	r := c.do(l.cl)
	if len(r.results) != len(c.codes) || r.results[0].status != statusOK {
		t.Fatalf("minor %d: PUTFH and GETATTR answered %d with %v, want both results, PUTFH NFS4_OK", minor, r.status, r.results)
	}
	return r.results[1]
}

// listed is a new file in the share's root owned by alice, holding an access
// list granting OWNER@ read and write and an audit list of one failure entry.
func (l *aclLoop) listed(t *testing.T, name string) vfs.Handle {
	t.Helper()
	h := l.made(t, l.mem.Store.Root, name, vfs.CreateRegular)
	l.set(t, h, vfs.ACLSet{
		ACL:   vfs.ACL{Entries: []vfs.ACE{ownerRW}, Audit: []vfs.ACE{auditFail}, AuditFlags: vfs.ACLAutoInherited},
		Parts: vfs.ACLAccess | vfs.ACLAudit | vfs.ACLListFlags,
	})
	return h
}

// made is a new object of kind called name in dir, made by the
// administrator and owned by alice.
func (l *aclLoop) made(t *testing.T, dir vfs.Handle, name string, kind vfs.CreateKind) vfs.Handle {
	t.Helper()
	ctx, admin := t.Context(), l.mem.Admin()
	m, err := l.mem.Create(ctx, admin, dir, []byte(name), vfs.CreateArgs{Kind: kind, Attrs: vfs.Attrs{}.WithMode(0o755)})
	if err != nil {
		t.Fatalf("Create %s: %v", name, err)
	}
	if _, err := l.mem.SetAttr(ctx, admin, vfs.Target{H: m.Handle}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(l.alice.Identity.Evidence.Principal)}); err != nil {
		t.Fatalf("giving %s to alice: %v", name, err)
	}
	return m.Handle
}

// set applies s to h through the service, as the administrator.
func (l *aclLoop) set(t *testing.T, h vfs.Handle, s vfs.ACLSet) {
	t.Helper()
	if _, err := l.mem.SetAttr(t.Context(), l.mem.Admin(), vfs.Target{H: h}, vfs.AttrChange{ACL: &s}); err != nil {
		t.Fatalf("SetAttr of %+v: %v", s, err)
	}
}

// stored is h's whole ACL as the service holds it.
func (l *aclLoop) stored(t *testing.T, h vfs.Handle) vfs.ACL {
	t.Helper()
	a, err := l.mem.GetACL(t.Context(), l.mem.Admin(), vfs.Target{H: h}, vfs.ACLAccess|vfs.ACLAudit|vfs.ACLListFlags)
	if err != nil {
		t.Fatalf("GetACL: %v", err)
	}
	return a.ACL
}

// mode is h's mode as the service holds it.
func (l *aclLoop) mode(t *testing.T, h vfs.Handle) uint32 {
	t.Helper()
	f, err := l.mem.GetAttr(t.Context(), l.mem.Admin(), h)
	if err != nil {
		t.Fatalf("GetAttr: %v", err)
	}
	return f.Mode
}

// ace is an nfsace4.
func ace(typ, flag, mask uint32, who string) nfsace4 {
	return nfsace4{Type: typ, Flag: flag, Mask: mask, Who: []byte(who)}
}

// The entries the rows send, as the generated struct carries them.
var (
	ownerRWACE   = ace(ace4Allow, 0, mask4Read|mask4Write, "OWNER@")
	everyoneRACE = ace(ace4Allow, 0, mask4Read, "EVERYONE@")
	auditOKACE   = ace(ace4Audit, ace4Successful, mask4Read, "EVERYONE@")
)

// setOf is the attrsset a SETATTR answering bits carries.
func setOf(bits ...int) [3]uint32 { return askFor(bits...).Request }

// RFC 21 section 13's "§11.3 audit entries", its non-administrator steps over
// loopback, on every minor version: as a file's owner who holds no
// privilege, calling under AUTH_SYS, GETATTR of acl answers the access list
// alone, SETATTR of acl holding an audit entry is NFS4ERR_ACCESS with the
// audit list kept, one holding none stores the access list sent and keeps
// the audit list, and from NFSv4.1 GETATTR and SETATTR of sacl are
// NFS4ERR_ACCESS (RFC 21 sections 11.3 and 12).
func TestLoopbackTheAuditEntriesRow(t *testing.T) {
	l := newACLLoop(t)
	for minor := range uint32(lastMinor + 1) {
		h := l.listed(t, fmt.Sprintf("audit%d", minor))
		if got := l.getattr(t, minor, h, bitACL); got.status != statusOK || !slices.EqualFunc(got.attrs.ACL, []nfsace4{ownerRWACE}, sameACE) {
			t.Errorf("minor %d: the owner's GETATTR of acl answered status %d, %+v; want NFS4_OK and the access list alone", minor, got.status, got.attrs.ACL)
		}
		withAudit := fattr{Mask: setOf(bitACL), ACL: []nfsace4{ownerRWACE, auditOKACE}}
		if got := l.setattr(t, minor, h, withAudit); got.status != statusAccess || got.set != setOf() {
			t.Errorf("minor %d: the owner's SETATTR of acl holding an audit entry answered status %d attrsset %x, want NFS4ERR_ACCESS and none set", minor, got.status, got.set)
		}
		if got := l.stored(t, h); !slices.Equal(got.Entries, []vfs.ACE{ownerRW}) || !slices.Equal(got.Audit, []vfs.ACE{auditFail}) {
			t.Errorf("minor %d: a refused SETATTR of acl left %+v and audit %+v, want both lists as they were", minor, got.Entries, got.Audit)
		}
		if got := l.setattr(t, minor, h, fattr{Mask: setOf(bitACL), ACL: []nfsace4{everyoneRACE}}); got.status != statusOK || got.set != setOf(bitACL) {
			t.Errorf("minor %d: the owner's SETATTR of acl holding no audit entry answered status %d attrsset %x, want NFS4_OK and acl set", minor, got.status, got.set)
		}
		if got := l.stored(t, h); !slices.Equal(got.Entries, []vfs.ACE{everyoneRStore}) || !slices.Equal(got.Audit, []vfs.ACE{auditFail}) {
			t.Errorf("minor %d: the owner's acl set stored %+v and audit %+v, want the access list sent and the audit list kept", minor, got.Entries, got.Audit)
		}
		if minor == 0 {
			continue
		}
		if got := l.getattr(t, minor, h, bitSACL); got.status != statusAccess {
			t.Errorf("minor %d: the owner's GETATTR of sacl answered status %d, want NFS4ERR_ACCESS", minor, got.status)
		}
		if got := l.setattr(t, minor, h, fattr{Mask: setOf(bitSACL)}); got.status != statusAccess || got.set != setOf() {
			t.Errorf("minor %d: the owner's SETATTR of an empty sacl answered status %d attrsset %x, want NFS4ERR_ACCESS and none set", minor, got.status, got.set)
		}
		if got := l.stored(t, h); !slices.Equal(got.Audit, []vfs.ACE{auditFail}) {
			t.Errorf("minor %d: a refused SETATTR of sacl left the audit list %+v, want %+v", minor, got.Audit, auditFail)
		}
	}
}

// RFC 21 section 13's "§11.3 ACL attributes", its non-administrator steps
// over loopback, on every minor version that serves each attribute: as a
// file's owner who holds no privilege, from NFSv4.1 SETATTR of acl and dacl
// together is NFS4ERR_INVAL with nothing stored; SETATTR of mode 04750 with
// an acl stores the ACL as sent, setuid set and the permission bits the
// ACL's own; an acl naming a group without the group flag is NFS4ERR_BADOWNER,
// resolved as a user's name, and with it is set (RFC 21 section 11.3).
func TestLoopbackTheACLAttributesRow(t *testing.T) {
	l := newACLLoop(t)
	l.mem.AddGroup(t, "staff", staffGID)
	staff := "staff@" + l.domain
	for minor := range uint32(lastMinor + 1) {
		h := l.listed(t, fmt.Sprintf("attrs%d", minor))
		if minor >= 1 {
			before := l.stored(t, h)
			both := fattr{Mask: setOf(bitACL, bitDACL), ACL: []nfsace4{everyoneRACE}, DACL: nfsacl41{ACEs: []nfsace4{everyoneRACE}}}
			if got := l.setattr(t, minor, h, both); got.status != statusInval || got.set != setOf() {
				t.Errorf("minor %d: SETATTR of acl and dacl answered status %d attrsset %x, want NFS4ERR_INVAL and none set", minor, got.status, got.set)
			}
			if got := l.stored(t, h); !sameACL(got, before) {
				t.Errorf("minor %d: a refused SETATTR of acl and dacl left %+v, want %+v", minor, got, before)
			}
		}

		// OWNER@ read, write and execute, EVERYONE@ read: mode 0744.
		sent := fattr{Mask: setOf(bitACL, bitMode), ACL: []nfsace4{ace(ace4Allow, 0, mask4Read|mask4Write|mask4Execute, "OWNER@"), everyoneRACE}, Mode: 0o4750}
		if got := l.setattr(t, minor, h, sent); got.status != statusOK || got.set != setOf(bitACL, bitMode) {
			t.Errorf("minor %d: SETATTR of acl and mode 04750 answered status %d attrsset %x, want NFS4_OK, both set", minor, got.status, got.set)
		}
		want := []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData | vfs.WriteData | vfs.Execute, Who: vfs.Owner}, everyoneRStore}
		if got := l.stored(t, h); !slices.Equal(got.Entries, want) {
			t.Errorf("minor %d: acl with mode stored %+v, want the ACL as sent, %+v", minor, got.Entries, want)
		}
		if got := l.mode(t, h) & 0o7777; got != 0o4744 {
			t.Errorf("minor %d: acl with mode 04750 left the mode %#o, want setuid and the ACL's own 0744", minor, got)
		}

		for _, c := range []struct {
			name string
			flag uint32
			want uint32
			set  [3]uint32
		}{
			{"without the group flag", 0, statusBadOwner, setOf()},
			{"with the group flag", ace4Group, statusOK, setOf(bitACL)},
		} {
			a := fattr{Mask: setOf(bitACL), ACL: []nfsace4{ace(ace4Allow, c.flag, mask4Read, staff)}}
			if got := l.setattr(t, minor, h, a); got.status != c.want || got.set != c.set {
				t.Errorf("minor %d: SETATTR of acl naming the group staff %s answered status %d attrsset %x, want %d and %x", minor, c.name, got.status, got.set, c.want, c.set)
			}
		}
	}
}

// RFC 21 section 13's "App. B mode_umask", over NFSv4.2 and loopback, as a
// directory's owner who holds no privilege: a directory made with mu_mode
// 0777 and mu_umask 022 where nothing is inherited is 0755; under a parent
// whose ACL holds an inheritable entry granting GROUP@ read, write and
// execute, the umask is ignored, the group bits read write, and its list
// holds the inherited entry alone; under a parent holding only a
// directory-inherit entry, a FIFO made with 0666 and 022 inherits none and
// is 0644, as is one under a parent holding only an inheritable audit entry,
// which grants nothing on the FIFO that inherits it (RFC 21 section 11.3);
// under a parent holding only a file-inherit entry, a directory made with
// 0777 and 022 keeps it inherit-only and is 0755.
func TestLoopbackTheModeUmaskRow(t *testing.T) {
	l := newACLLoop(t)
	ownerAll := vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.EntryRights, Who: vfs.Owner}
	groupRWX := vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.ReadData | vfs.WriteData | vfs.Execute, Who: vfs.OwnerGroup}
	inheritable, dirOnly, fileOnly := groupRWX, groupRWX, groupRWX
	inheritable.Flags = vfs.ACEFileInherit | vfs.ACEDirInherit
	dirOnly.Flags = vfs.ACEDirInherit
	fileOnly.Flags = vfs.ACEFileInherit
	inheritableAudit := vfs.ACE{Type: vfs.ACEAudit, Flags: vfs.ACEFileInherit | vfs.ACEFailedAccess, Mask: vfs.WriteData, Who: vfs.Everyone}
	dirWith := func(name string, entries ...vfs.ACE) vfs.Handle {
		t.Helper()
		d := l.made(t, l.mem.Store.Root, name, vfs.CreateDir)
		if len(entries) > 0 {
			l.set(t, d, vfs.ACLSet{ACL: vfs.ACL{Entries: entries}, Parts: vfs.ACLAccess})
		}
		return d
	}
	create := func(dir vfs.Handle, typ uint32, name string, mode uint32) (vfs.Handle, uint32) {
		t.Helper()
		attrs := fattr{Mask: setOf(bitModeUmask), ModeUmask: modeUmask{Mode: mode, Umask: 0o022}}
		res := l.compound(t, 2, dir).op(codeCreate, &createArgs{ObjType: createType{Type: typ}, ObjName: []byte(name), CreateAttrs: attrs}).
			op(codeGetFH).op(codeGetAttr, askFor(bitMode)).run(l.cl, "CREATE of "+name+" with mode_umask")
		return res[2].fh, res[3].attrs.Mode & 0o7777
	}

	if _, got := create(dirWith("plain"), typeDir, "d", 0o777); got != 0o755 {
		t.Errorf("a directory made with mode_umask {0777, 022}, nothing inherited, has mode %o, want 755", got)
	}

	h, got := create(dirWith("inherits", ownerAll, inheritable), typeDir, "d", 0o777)
	if got&0o020 == 0 {
		t.Errorf("a directory inheriting GROUP@'s write has mode %o, want the group's write bit the umask 022 would clear", got)
	}
	if acl, want := l.stored(t, h), inheritedByDir(inheritable); !slices.Equal(acl.Entries, want) {
		t.Errorf("a directory made with mode_umask under an inheritable entry holds %+v, want the inherited entry alone, %+v", acl.Entries, want)
	}

	if _, got := create(dirWith("dir-only", ownerAll, dirOnly), typeFifo, "p", 0o666); got != 0o644 {
		t.Errorf("a FIFO made with mode_umask {0666, 022} under a directory-inherit entry alone has mode %o, want 644", got)
	}

	audited := dirWith("audited", ownerAll)
	l.set(t, audited, vfs.ACLSet{ACL: vfs.ACL{Audit: []vfs.ACE{inheritableAudit}}, Parts: vfs.ACLAudit})
	if _, got := create(audited, typeFifo, "p", 0o666); got != 0o644 {
		t.Errorf("a FIFO made with mode_umask {0666, 022} inheriting an audit entry alone has mode %o, want 644", got)
	}
	if _, got := create(dirWith("file-only", ownerAll, fileOnly), typeDir, "d", 0o777); got != 0o755 {
		t.Errorf("a directory made with mode_umask {0777, 022} under a file-inherit entry alone has mode %o, want 755", got)
	}
}

// A GETATTR of an acl larger than an NFSv4.1 session's ca_maxresponsesize
// can carry is NFS4ERR_REP_TOO_BIG, never answered with fewer entries, while
// a GETATTR of type in the same session and the same acl's GETATTR outside
// it are answered whole (RFC 19 section 2.8, RFC 8881 section 2.10.6.4).
func TestLoopbackALargeACLPastTheGrantIsRepTooBig(t *testing.T) {
	n := budgetNode(t)
	ctx, admin := t.Context(), n.mem.Admin()
	m, err := n.mem.Create(ctx, admin, n.mem.Store.Root, []byte("large"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	whos := []vfs.Principal{vfs.Owner, vfs.OwnerGroup, vfs.Everyone}
	entries := make([]vfs.ACE, largeACLCount)
	for i := range entries {
		entries[i] = vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.ReadData, Who: whos[i%len(whos)]}
	}
	if _, err := n.mem.SetAttr(ctx, admin, vfs.Target{H: m.Handle}, vfs.AttrChange{ACL: &vfs.ACLSet{ACL: vfs.ACL{Entries: entries}, Parts: vfs.ACLAccess}}); err != nil {
		t.Fatalf("SetAttr of the large acl: %v", err)
	}

	whole := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: m.Handle}).op(codeGetAttr, askFor(bitACL)).
		run(n.c, "GETATTR of the large acl outside a session")
	full := whole[1].attrs.ACL
	if len(full) != largeACLCount {
		t.Fatalf("GETATTR of the large acl outside a session answered %d entries, want %d", len(full), largeACLCount)
	}
	if size := encodedACL(t, full); size <= smallGrant {
		t.Fatalf("the large acl encodes to %d bytes, want more than the grant of %d", size, smallGrant)
	}

	id := n.session(t, fore(smallGrant, 0, sessionOps))
	small := newLoopCompound(t, 1).op(opSequence, &sequenceArgs{SessionID: id, SequenceID: 1}).
		op(codePutFH, &putfhArgs{Object: m.Handle}).op(codeGetAttr, askFor(bitType))
	small.run(n.c, "GETATTR of type in the small session")

	c := newLoopCompound(t, 1).op(opSequence, &sequenceArgs{SessionID: id, SequenceID: 2}).
		op(codePutFH, &putfhArgs{Object: m.Handle}).op(codeGetAttr, askFor(bitACL))
	r := c.do(n.c)
	if r.status != statusRepTooBig || len(r.results) != len(c.codes) || r.results[2].status != statusRepTooBig {
		var got int
		if len(r.results) == len(c.codes) {
			got = len(r.results[2].attrs.ACL)
		}
		t.Fatalf("GETATTR of a %d-entry acl in a session granting %d bytes answered %d with %v and %d entries, want NFS4ERR_REP_TOO_BIG and no acl", largeACLCount, smallGrant, r.status, r.results, got)
	}
	if r.size > smallGrant {
		t.Errorf("the refused reply's record is %d bytes, past the grant of %d", r.size, smallGrant)
	}
}

// encodedACL is the bytes acl takes as an nfsace4<> in a reply.
func encodedACL(t *testing.T, acl []nfsace4) int {
	t.Helper()
	var b resources.Buf
	if err := (&fattr{Mask: setOf(bitACL), ACL: acl}).EncodeWire(1, &b); err != nil {
		t.Fatal(err)
	}
	return len(b.B)
}

// sameACE reports whether two nfsace4 are the same entry.
func sameACE(a, b nfsace4) bool {
	return a.Type == b.Type && a.Flag == b.Flag && a.Mask == b.Mask && string(a.Who) == string(b.Who)
}
