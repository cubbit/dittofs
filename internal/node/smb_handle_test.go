package node_test

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// What a handle lets its client do, whatever its user could ask of a new one.

const (
	smbWriteDACL  = 0x00040000 // rights of a CREATE's DesiredAccess (MS-SMB2 2.2.13.1.1)
	smbWriteOwner = 0x00080000
	smbEveryRight = 0x001F01FF

	smbBackupIntent = 0x4000 // a CreateOptions

	smbOwnerPart = 1 // what a SET_INFO of a descriptor names (MS-SMB2 2.2.39)
	smbDACLPart  = 4
)

// lets gives fh an access list of entries alone, as root.
func (n *smbNode) lets(t *testing.T, fh vfs.Handle, entries ...vfs.ACE) {
	t.Helper()
	list := vfs.AttrChange{ACL: &vfs.ACLSet{Parts: vfs.ACLAccess, ACL: vfs.ACL{Entries: entries}}}
	if _, err := n.h.Node().Service().SetAttr(t.Context(), rootCall(), vfs.Target{H: fh}, list); err != nil {
		t.Fatalf("set the file's access list: %v", err)
	}
}

// secures is the final reply to a SET_INFO, through o, of the descriptor's parts named.
func (o *smbOpen) secures(t *testing.T, named uint32, descriptor []byte) smbFinal {
	t.Helper()
	const infoType, namedAt, ofSecurity = 2, 12, 3
	b := smbSetInfoBody(o.id, 0, descriptor)
	b[infoType] = ofSecurity
	binary.LittleEndian.PutUint32(b[namedAt:], named)
	return o.answers(t, smbSetInfo, b)
}

// smbOwnedBy is a self-relative descriptor of an owner alone (MS-DTYP 2.4.6).
func smbOwnedBy(owner []byte) []byte {
	const header, selfRelative = 20, 0x8000
	le := binary.LittleEndian
	b := le.AppendUint16([]byte{1, 0}, selfRelative)
	b = le.AppendUint32(b, header)
	return append(append(b, make([]byte, 12)...), owner...)
}

// smbOpenToAll is a self-relative descriptor of a DACL alone, which lets everyone do anything.
func smbOpenToAll() []byte {
	const header, listHeader, entryHeader, selfRelative, hasDACL = 20, 8, 8, 0x8000, 0x4
	var everyone bytes.Buffer
	sid.EncodeSID(&everyone, sid.WellKnownEveryone)
	le := binary.LittleEndian
	entry := entryHeader + everyone.Len()
	b := le.AppendUint16([]byte{1, 0}, selfRelative|hasDACL)
	b = append(b, make([]byte, 12)...)
	b = le.AppendUint32(b, header)
	b = le.AppendUint16(append(b, 2, 0), uint16(listHeader+entry))
	b = le.AppendUint32(b, 1) // one entry
	b = le.AppendUint16(append(b, 0, 0), uint16(entry))
	return append(le.AppendUint32(b, smbEveryRight), everyone.Bytes()...)
}

// RFC 19 section 9's "§3.4 what an open holds", for a user the list lets do anything: a handle
// opened to read data alone refuses a WRITE, a DACL and a rename, which one opened for every
// right takes. Catches a request judged by what its user may do and not by what its CREATE
// asked for.
func TestAHandleDoesWhatItWasOpenedForAlone(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	n := buildSMBNode(t, nil, nil)
	f := n.file(t, "f")
	for _, h := range []vfs.Handle{n.root, f.Handle} { // the root for the rename
		n.lets(t, h, vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.EntryRights, Who: vfs.Everyone})
	}
	s := n.machine(t, 1, 16).signedIn(t).on(t, n.sh)
	for _, c := range []struct {
		access uint32
		want   uint32
	}{{smbReadOnly, smbAccessDenied}, {smbEveryRight, smbOK}} {
		o := s.opens(t, smbCreateBody("f", c.access, smbExisting, smbNoDirectory))
		for _, r := range []struct {
			what string
			got  smbFinal
		}{
			{"a WRITE", o.writes(t, 0, []byte("data"), false).answered(t)},
			{"a DACL", o.secures(t, smbDACLPart, smbOpenToAll())},
			{"a rename", o.renames(t, "renamed")},
		} {
			if r.got.err != nil || r.got.status != c.want {
				t.Errorf("%s through a handle opened for %#x was answered %v, want %s", r.what, c.access, r.got, smbStatus(c.want))
			}
		}
		o.ends(t)
	}
}

// The same row for an administrator of the share, on a file whose list leaves them out: a
// backup-intent handle opened to read refuses a DACL and an owner, and one opened to write
// both takes them. Catches the privilege of the intent given to every request of its handle.
func TestABackupHandleDoesWhatItWasOpenedForAlone(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	n := buildSMBNode(t, nil, nil)
	st := n.h.Store()
	bob, err := st.Principals().ByProtocolID(t.Context(), entity.ProtocolID{Scheme: entity.SchemeUID, Value: "60010"})
	if err != nil {
		t.Fatalf("find %s: %v", smbUser, err)
	}
	alice := entity.User{Principal: entity.NewUser(), Name: "alice", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "60011"}}}
	if _, err := st.ControlPlane().PutUser(t.Context(), alice, 0, entity.Alloc{RID: true}); err != nil {
		t.Fatalf("write alice: %v", err)
	}
	if _, err := st.ControlPlane().SetGrant(t.Context(), entity.ShareGrant{Share: n.sh.ID, Principal: bob, Access: entity.AccessAdmin}, 0); err != nil {
		t.Fatalf("make %s an administrator of the share: %v", smbUser, err)
	}
	caughtUp(t, n.h)
	stored, err := st.Principals().User(t.Context(), alice.Principal)
	if err != nil {
		t.Fatalf("read alice: %v", err)
	}
	var owner []byte
	for _, id := range stored.IDs {
		if id.Scheme == entity.SchemeSID {
			owner = []byte(id.Value)
		}
	}
	f := n.file(t, "f")
	n.lets(t, f.Handle, vfs.ACE{Type: vfs.ACEAllow, Mask: vfs.EntryRights, Who: vfs.RootPrincipal})
	s := n.machine(t, 1, 16).signedIn(t).on(t, n.sh)
	if r := s.answers(t, smbCreate, smbCreateBody("f", smbReadOnly, smbExisting, smbNoDirectory)); r.err != nil || r.status != smbAccessDenied {
		t.Fatalf("a CREATE without the backup intent was answered %v, want STATUS_ACCESS_DENIED", r)
	}
	for _, c := range []struct {
		access uint32
		want   uint32
	}{{smbReadOnly, smbAccessDenied}, {smbWriteDACL | smbWriteOwner, smbOK}} {
		o := s.opens(t, smbCreateBody("f", c.access, smbExisting, smbNoDirectory|smbBackupIntent))
		for _, r := range []struct {
			what string
			got  smbFinal
		}{
			{"an owner", o.secures(t, smbOwnerPart, smbOwnedBy(owner))},
			{"a DACL", o.secures(t, smbDACLPart, smbOpenToAll())},
		} {
			if r.got.err != nil || r.got.status != c.want {
				t.Errorf("%s through a backup handle opened for %#x was answered %v, want %s", r.what, c.access, r.got, smbStatus(c.want))
			}
		}
		o.ends(t)
	}
	_, now, err := n.h.Node().Service().Lookup(t.Context(), rootCall(), n.root, []byte("f"))
	if err != nil || now.Owner != alice.Principal {
		t.Errorf("the file's owner is %v, %v; want alice, %v", now.Owner, err, alice.Principal)
	}
}

// RFC 22 section 18's "§13, §9.5 through the handle", its refused unlink: a file is opened to
// go at its close, and its directory is made immutable meanwhile. The CLOSE succeeds, the file
// stays, and vfs_deferred_unlink_refusals_total rises by one. Catches a refusal nobody is told
// of, and one that fails the CLOSE, whose client would send it again.
func TestADeleteOnCloseTheDirectoryRefusesIsCounted(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	n := buildSMBNode(t, nil, nil)
	svc := n.h.Node().Service()
	dir, err := svc.Create(t.Context(), rootCall(), n.root, []byte("dir"), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: entity.Attrs{}.WithMode(0o777)})
	if err != nil {
		t.Fatalf("make the directory: %v", err)
	}
	refusals := func() float64 {
		return seriesValue(t, n.h.Metrics().Registry(), "dittofs_vfs_deferred_unlink_refusals_total", nil)
	}
	s := n.machine(t, 1, 16).signedIn(t).on(t, n.sh)
	o := s.opens(t, smbCreateBody(`dir\f`, smbReadAndDelete, smbNew, smbNoDirectory|smbDeleteOnClose))
	immutable := vfs.AttrChange{Attrs: entity.Attrs{}.WithFlags(entity.FlagImmutable)}
	if _, err := svc.SetAttr(t.Context(), rootCall(), vfs.Target{H: dir.Handle}, immutable); err != nil {
		t.Fatalf("make the directory immutable: %v", err)
	}
	before := refusals()
	o.ends(t)
	for deadline := time.Now().Add(durBackstop); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if refusals() != before {
			break
		}
	}
	if got := refusals() - before; got != 1 {
		t.Errorf("vfs_deferred_unlink_refusals_total rose by %v, want 1", got)
	}
	if _, _, err := svc.Lookup(t.Context(), rootCall(), dir.Handle, []byte("f")); err != nil {
		t.Errorf("look the file up after the refused delete: %v, want it there", err)
	}
}
