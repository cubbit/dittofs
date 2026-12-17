package vfs

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	identitysrv "github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// ownerShares is a share over a real identity server, its NFSv4 domain
// corp.example.
func ownerShares(t *testing.T) *shares {
	t.Helper()
	store := metadatatest.NewFS(t, memKV)
	srv, err := identitysrv.New(identitysrv.Deps{Store: store.Store, Clock: sim.NewTestClock(time.Unix(0, 0))})
	if err != nil {
		t.Fatal(err)
	}
	snap, _, err := settings.Read(t.Context(), store.Store.Nodes(), settings.Table{identitysrv.Section()}, entity.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := identitysrv.SettingsOf(snap, entity.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	ids.NFS4Domain = "corp.example"
	if err := srv.Apply(identitysrv.State{Settings: ids}); err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	return startShares(t, newFixtureOver(t, Deps{Identity: srv, Names: srv}, store), nil)
}

// RFC 18 §10's "owner strings" at the service, under identity.nfs4_domain
// corp.example: a proven chown to the owner found from alice@corp.example
// makes alice the file's owner; alice@other.example names no one; and a file
// whose owner was deleted has no owner spelling.
func TestOwnerStrings(t *testing.T) {
	s := ownerShares(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	alice := s.user(t, "alice", "1500", s.share, entity.AccessReadWrite)
	bob := s.user(t, "bob", "1600", s.share, entity.AccessReadWrite)

	// chown sets the owner the string names, then reads it back as the file's.
	chown := func(name string, owner entity.Principal) vfs.Handle {
		t.Helper()
		r, err := s.Create(ctx, admin, s.fs.Root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o644)})
		s.must(t, err)
		_, err = s.SetAttr(ctx, admin, vfs.Target{H: r.Handle}, vfs.AttrChange{Attrs: entity.Attrs{}.WithOwner(owner)})
		s.must(t, err)
		return r.Handle
	}
	p, err := s.Find(ctx, admin, vfs.Spelling{Scheme: vfs.SchemeOwner, Text: "alice@corp.example"})
	if err != nil {
		t.Fatalf("Find(owner alice@corp.example): %v", err)
	}
	h := chown("a", p)
	f, err := s.GetAttr(ctx, admin, h)
	s.must(t, err)
	if f.Owner != alice.Principal {
		t.Errorf("owner after the chown to alice@corp.example = %v, want alice %v", f.Owner, alice.Principal)
	}
	if sp, err := s.Spell(ctx, f.Owner, vfs.SchemeOwner); err != nil || sp.Text != "alice@corp.example" {
		t.Errorf("Spell of the file's owner = %q, %v; want alice@corp.example", sp.Text, err)
	}

	if p, err := s.Find(ctx, admin, vfs.Spelling{Scheme: vfs.SchemeOwner, Text: "alice@other.example"}); !errors.Is(err, vfs.ErrUnknownPrincipal) {
		t.Errorf("Find(owner alice@other.example) = %v, %v; want ErrUnknownPrincipal", p, err)
	}

	h = chown("b", bob.Principal)
	s.must(t, s.cp.DeleteUser(ctx, bob.Principal, userGeneration(t, s.fs.Store, bob.Principal)))
	f, err = s.GetAttr(ctx, admin, h)
	s.must(t, err)
	if f.Owner != bob.Principal {
		t.Fatalf("owner of bob's file after bob's deletion = %v, want bob's %v", f.Owner, bob.Principal)
	}
	if sp, err := s.Spell(ctx, f.Owner, vfs.SchemeOwner); !errors.Is(err, vfs.ErrUnknownPrincipal) {
		t.Errorf("Spell of a deleted owner = %+v, %v; want ErrUnknownPrincipal", sp, err)
	}
}

// A chown to a uid and a gid no record holds owns the file by the bare
// numbers, which stat shows in the uid, gid and owner schemes. A record that
// later takes either number is another principal: the file keeps the number
// until a chown names the record.
func TestChownToBareNumber(t *testing.T) {
	s := ownerShares(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	find := func(sp vfs.Spelling) vfs.Principal {
		t.Helper()
		p, err := s.Find(ctx, admin, sp)
		if err != nil {
			t.Fatalf("Find(%+v): %v", sp, err)
		}
		return p
	}
	chown := func(h vfs.Handle, uid, gid uint32) vfs.File {
		t.Helper()
		a := entity.Attrs{}.WithOwner(find(vfs.Spelling{Scheme: vfs.SchemeUID, Num: uid})).WithGroup(find(vfs.Spelling{Scheme: vfs.SchemeGID, Num: gid}))
		_, err := s.SetAttr(ctx, admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: a})
		s.must(t, err)
		f, err := s.GetAttr(ctx, admin, h)
		s.must(t, err)
		return f
	}
	stat := func(f vfs.File, uid, gid uint32) {
		t.Helper()
		for _, c := range []struct {
			p      vfs.Principal
			scheme vfs.Scheme
			num    uint32
		}{{f.Owner, vfs.SchemeUID, uid}, {f.Group, vfs.SchemeGID, gid}} {
			if sp, err := s.Spell(ctx, c.p, c.scheme); err != nil || sp.Num != c.num {
				t.Errorf("Spell(%v, %d) = %d, %v; want %d", c.p, c.scheme, sp.Num, err, c.num)
			}
		}
		for _, c := range []struct {
			p      vfs.Principal
			scheme vfs.Scheme
			text   string
		}{{f.Owner, vfs.SchemeOwner, strconv.FormatUint(uint64(uid), 10)}, {f.Group, vfs.SchemeOwnerGroup, strconv.FormatUint(uint64(gid), 10)}} {
			if sp, err := s.Spell(ctx, c.p, c.scheme); err != nil || sp.Text != c.text {
				t.Errorf("Spell(%v, %d) = %q, %v; want %q", c.p, c.scheme, sp.Text, err, c.text)
			}
		}
	}

	r, err := s.Create(ctx, admin, s.fs.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o644)})
	s.must(t, err)
	f := chown(r.Handle, 123, 456)
	if f.Owner != entity.NumericUser(123) || f.Group != entity.NumericGroup(456) {
		t.Fatalf("owner %v, group %v after a chown to 123:456; want the numbers' own principals", f.Owner, f.Group)
	}
	stat(f, 123, 456)
	if p := find(vfs.Spelling{Scheme: vfs.SchemeOwner, Text: "123"}); p != f.Owner {
		t.Errorf("Find(owner 123) = %v, want the file's owner %v", p, f.Owner)
	}
	if sp, err := s.Spell(ctx, f.Owner, vfs.SchemeSID); !errors.Is(err, vfs.ErrUnknownPrincipal) {
		t.Errorf("Spell(%v, sid) = %+v, %v; want ErrUnknownPrincipal, which SMB shows as the null SID", f.Owner, sp, err)
	}
	if p, err := s.Find(ctx, admin, vfs.Spelling{Scheme: vfs.SchemeWho, Text: "123"}); !errors.Is(err, vfs.ErrUnknownPrincipal) {
		t.Errorf("Find(who 123) = %v, %v; want ErrUnknownPrincipal, as an ACL entry names only a record", p, err)
	}

	// (uid_t)-1 is never an owner or a group, in any scheme.
	for _, sp := range []vfs.Spelling{{Scheme: vfs.SchemeUID, Num: entity.NoID}, {Scheme: vfs.SchemeGID, Num: entity.NoID},
		{Scheme: vfs.SchemeOwner, Text: "4294967295"}, {Scheme: vfs.SchemeOwnerGroup, Text: "4294967295"}} {
		if p, err := s.Find(ctx, admin, sp); !errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("Find(%+v) = %v, %v; want ErrInvalid", sp, p, err)
		}
	}

	carol := s.user(t, "carol", "123", s.share, entity.AccessReadWrite)
	staff := entity.Group{Principal: entity.NewGroup(), Name: "staff", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: "456"}, {Scheme: entity.SchemeSID, Value: "sid-staff"}}}
	s.must(t, errOf(s.cp.PutGroup(ctx, staff, 0, entity.Alloc{})))
	f, err = s.GetAttr(ctx, admin, r.Handle)
	s.must(t, err)
	if f.Owner != entity.NumericUser(123) || f.Group != entity.NumericGroup(456) {
		t.Errorf("owner %v, group %v once records take 123 and 456; want the numbers kept", f.Owner, f.Group)
	}
	stat(f, 123, 456)
	f = chown(r.Handle, 123, 456)
	if f.Owner != carol.Principal || f.Group != staff.Principal {
		t.Errorf("owner %v, group %v after a chown to 123:456 once records hold them; want carol %v and staff %v", f.Owner, f.Group, carol.Principal, staff.Principal)
	}
}

// An owner or group a change names by spelling is found only once the call
// is admitted: a caller the share refuses gets the same refusal whether the
// owner string names a principal or no one, and an admitted caller's
// SetAttr, Create and creating Open set the owner it names, or answer
// ErrUnknownPrincipal for one no principal holds.
func TestOwnerSpellingsAreFoundAfterAdmission(t *testing.T) {
	s := ownerShares(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	alice := s.user(t, "alice", "1500", s.share, entity.AccessReadWrite)
	stranger := proven(s.user(t, "stranger", "1700", s.share, entity.AccessNone).Principal, inLab)
	r, err := s.Create(ctx, admin, s.fs.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o644)})
	s.must(t, err)
	owner := func(text string) vfs.Owners {
		return vfs.Owners{Owner: &vfs.Spelling{Scheme: vfs.SchemeOwner, Text: text}}
	}
	setAttr := func(c vfs.Call, text string) error {
		_, err := s.SetAttr(ctx, c, vfs.Target{H: r.Handle}, vfs.AttrChange{Owners: owner(text)})
		return err
	}
	create := func(c vfs.Call, text string) (vfs.Handle, error) {
		cr, err := s.Create(ctx, c, s.fs.Root, []byte("by-"+text), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o644), Owners: owner(text)})
		return cr.Handle, err
	}
	// An open is made from a connected client.
	connected := func(c vfs.Call) vfs.Call {
		t.Helper()
		info := vfs.ClientInfo{Protocol: entity.ProtocolSMB, Name: []byte("pc"), Boot: [8]byte{1}, Recovery: entity.RecoverReconnect}
		p, err := s.Propose(ctx, c, info)
		s.must(t, err)
		info.Proposal = &p
		id, _, err := s.Connect(ctx, c, info, &vfstest.Callbacks{})
		s.must(t, err)
		c = smbCall(c)
		c.Client = id
		return c
	}
	adminSMB := connected(admin)
	open := func(c vfs.Call, text string) (vfs.Handle, error) {
		if c.Client == 0 {
			c.Client = adminSMB.Client // a refused caller's open is refused at admission, before its client is read
			c = smbCall(c)
		}
		req := byName(s.fs.Root, "opened-by-"+text, vfs.CreateNew, entity.ReadData)
		req.Create.Owners = owner(text)
		req.Backup = true // an SMB open is privileged, to make a file another principal owns, only with backup intent
		or, err := s.Open(ctx, c, req)
		return or.Ref.Handle, err
	}
	const held, unheld = "alice@corp.example", "nobody-here@corp.example"
	for _, text := range []string{held, unheld} {
		if err := setAttr(stranger, text); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a refused caller's SetAttr to owner %s: %v, want admission's ErrAccess", text, err)
		}
		if _, err := create(stranger, text); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a refused caller's Create owned by %s: %v, want admission's ErrAccess", text, err)
		}
		if _, err := open(stranger, text); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a refused caller's creating Open owned by %s: %v, want admission's ErrAccess", text, err)
		}
	}

	if err := setAttr(admin, unheld); !errors.Is(err, vfs.ErrUnknownPrincipal) {
		t.Errorf("SetAttr to owner %s: %v, want ErrUnknownPrincipal", unheld, err)
	}
	if _, err := create(admin, unheld); !errors.Is(err, vfs.ErrUnknownPrincipal) {
		t.Errorf("Create owned by %s: %v, want ErrUnknownPrincipal", unheld, err)
	}
	if _, err := open(adminSMB, unheld); !errors.Is(err, vfs.ErrUnknownPrincipal) {
		t.Errorf("creating Open owned by %s: %v, want ErrUnknownPrincipal", unheld, err)
	}
	for _, name := range []string{"by-" + unheld, "opened-by-" + unheld} {
		if _, _, err := s.Lookup(ctx, admin, s.fs.Root, []byte(name)); !errors.Is(err, vfs.ErrNotFound) {
			t.Errorf("after the refusal for its owner, %s looks up %v, want ErrNotFound: nothing made", name, err)
		}
	}
	s.must(t, setAttr(admin, held))
	ownerOf := func(h vfs.Handle) entity.Principal {
		t.Helper()
		f, err := s.GetAttr(ctx, admin, h)
		s.must(t, err)
		return f.Owner
	}
	if got := ownerOf(r.Handle); got != alice.Principal {
		t.Errorf("owner after SetAttr to %s = %v, want alice %v", held, got, alice.Principal)
	}
	h, err := create(admin, held)
	s.must(t, err)
	if got := ownerOf(h); got != alice.Principal {
		t.Errorf("owner of a Create owned by %s = %v, want alice %v", held, got, alice.Principal)
	}
	h, err = open(adminSMB, held)
	s.must(t, err)
	if got := ownerOf(h); got != alice.Principal {
		t.Errorf("owner of a creating Open owned by %s = %v, want alice %v", held, got, alice.Principal)
	}
}
