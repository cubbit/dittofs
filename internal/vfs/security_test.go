package vfs

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// allowing is the stored list of one entry, allowing who mask.
func allowing(who entity.Principal, mask vfs.Access) vfs.ACL {
	return vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: mask, Who: who}}}
}

// setting is a set of acl's access list.
func setting(acl vfs.ACL) vfs.AttrChange {
	return vfs.AttrChange{ACL: &vfs.ACLSet{ACL: acl, Parts: vfs.ACLAccess}}
}

// allow stores allowing(who, mask) on h as an admin, past open state.
func (d *deleter) allow(t *testing.T, h vfs.Handle, who entity.Principal, mask vfs.Access) {
	t.Helper()
	d.must(t, errOf(d.fs.Store.Files().SetACL(t.Context(), d.fs.Admin, h, allowing(who, mask))))
}

// group is a new group alice is in.
func (d *deleter) group(t *testing.T, name string) entity.Principal {
	t.Helper()
	ids := entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: "2000"}, {Scheme: entity.SchemeSID, Value: "sid-" + name}}
	g := entity.Group{Principal: entity.NewGroup(), Name: name, IDs: ids}
	d.must(t, errOf(d.cp.PutGroup(t.Context(), g, 0, entity.Alloc{})))
	d.must(t, d.cp.AddMember(t.Context(), entity.Membership{Group: g.Principal, Member: d.alice.Principal}))
	return g.Principal
}

// An open keeps the rights over its file's security it was granted, once the
// entry that gave them is gone: its holder reads and sets the ACL, takes the
// file and gives it a group of theirs through it, and does none of it on no
// open. Catches a query or a set decided afresh against the file, and a view
// without the owner and group the list was stored with.
func TestAnOpenKeepsItsRightsOverItsFilesSecurity(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	staff := d.group(t, "staff")
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	const held = entity.ReadACL | entity.WriteACL | entity.WriteOwner
	d.allow(t, h, d.alice.Principal, held)
	ref := d.opened(t, "f", held)
	d.allow(t, h, d.fs.Admin.Principal, entity.EntryRights)

	last := allowing(entity.Everyone, entity.ReadData)
	changes := []vfs.AttrChange{
		setting(last),
		{Attrs: entity.Attrs{}.WithGroup(staff)},
		{Attrs: entity.Attrs{}.WithOwner(d.alice.Principal)},
	}
	for _, ch := range changes {
		if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h}, ch); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("%+v on no open: %v, want ErrAccess", ch, err)
		}
	}
	if _, err := d.GetACL(ctx, d.pc, vfs.Target{H: h}, vfs.ACLAccess); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a query on no open: %v, want ErrAccess", err)
	}
	if _, err := d.GetACL(ctx, d.pc, vfs.Target{H: h, Open: &ref}, vfs.ACLAccess); err != nil {
		t.Errorf("a query through the open: %v", err)
	}
	for _, ch := range changes {
		if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, ch); err != nil {
			t.Errorf("%+v through the open: %v", ch, err)
		}
	}
	got, err := d.GetACL(ctx, d.pc, vfs.Target{H: h, Open: &ref}, vfs.ACLAccess)
	if want := (vfs.ACLView{ACL: last, Owner: d.alice.Principal, Group: staff}); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("a query after the sets: %+v, %v; want %+v", got, err, want)
	}
}

// An open is no wider than what it was granted, whoever holds it: the file's
// owner reads and sets nothing of its security through an open granted read
// data, which on no open she may, and an owner sent with an ACL needs both
// rights, or neither is applied. The refusals name no cause and are audited,
// with the rights they asked. Catches the file's ACL widening an open's grant,
// and an owner's rights asked of an open as they are of a call on none.
func TestAnOpenIsNotWidenedByItsFilesACL(t *testing.T) {
	rec := &recorder{}
	d := deleterOver(t, namesOver(t, newShares(t, rec, func(vfs.ShareID) authz.Policy { return authz.AuditDenials })))
	ctx := t.Context()
	staff := d.group(t, "staff")
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.set(t, h, entity.Attrs{}.WithOwner(d.alice.Principal))
	d.allow(t, h, entity.Owner, entity.EntryRights)
	before, err := d.fs.Store.Files().ACL(ctx, d.fs.Admin, h, entity.ACLAccess, nil)
	d.must(t, err)

	mine := entity.Attrs{}.WithOwner(d.alice.Principal)
	both := setting(allowing(entity.Everyone, entity.ReadData))
	both.Attrs = mine
	for _, tc := range []struct {
		name string
		held vfs.Access
		ch   vfs.AttrChange // zero: a query
		want vfs.Access
	}{
		{"a query", entity.ReadData, vfs.AttrChange{}, entity.ReadACL},
		{"a set", entity.ReadData, setting(allowing(entity.Everyone, entity.ReadData)), entity.WriteACL},
		{"her own name as the owner", entity.ReadData | entity.WriteACL, vfs.AttrChange{Attrs: mine}, entity.WriteOwner},
		{"a group of hers", entity.ReadData | entity.WriteACL, vfs.AttrChange{Attrs: entity.Attrs{}.WithGroup(staff)}, entity.WriteOwner},
		{"an owner and an ACL without the ACL's right", entity.WriteOwner, both, entity.WriteOwner | entity.WriteACL},
		{"an owner and an ACL without the owner's right", entity.WriteACL, both, entity.WriteOwner | entity.WriteACL},
	} {
		ref := d.opened(t, "f", tc.held)
		op, err := vfs.OpSetAttr, error(nil)
		if tc.ch.ACL == nil && tc.ch.Mask == 0 {
			op = vfs.OpGetACL
			_, err = d.GetACL(ctx, d.pc, vfs.Target{H: h, Open: &ref}, vfs.ACLAccess)
		} else {
			_, err = d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, tc.ch)
		}
		if !errors.Is(err, vfs.ErrAccess) || errors.As(err, new(*vfs.AccessError)) {
			t.Errorf("%s: %v, want ErrAccess with no cause", tc.name, err)
		}
		if got := refusals(rec, op); len(got) == 0 || got[len(got)-1].Want != tc.want {
			t.Errorf("%s: the refusals audited: %+v, want the last asking %#x", tc.name, got, tc.want)
		}
		d.must(t, errOf(d.Close(ctx, d.pc, ref, vfs.Seqs{})))
	}
	after, err := d.fs.Store.Files().ACL(ctx, d.fs.Admin, h, entity.ACLAccess, nil)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Errorf("the refused sets left %+v, %v; want %+v", after, err, before)
	}
	if _, err := d.GetACL(ctx, d.pc, vfs.Target{H: h}, vfs.ACLAccess); err != nil {
		t.Errorf("the owner's query on no open: %v", err)
	}
}

// A server's time set beside an owner through an open asks write attributes of
// the open, whatever the file gives its caller: write data on the open does not
// stand in for it, and write data on the file is not asked for. Catches the
// time judged by the file's rights beside an owner judged by the open's.
func TestAServerTimeBesideAnOwnerThroughAnOpen(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.allow(t, h, d.alice.Principal, entity.WriteOwner|entity.WriteAttributes|entity.WriteData)
	ch := vfs.AttrChange{Attrs: entity.Attrs{}.WithOwner(d.alice.Principal).WithModifyNow()}
	for _, tc := range []struct {
		name string
		held vfs.Access
		want error
		then entity.Principal // the file's owner after it
	}{
		{"with write data", entity.WriteOwner | entity.WriteData, vfs.ErrAccess, d.fs.Admin.Principal},
		{"with write attributes", entity.WriteOwner | entity.WriteAttributes, nil, d.alice.Principal},
	} {
		ref := d.opened(t, "f", tc.held)
		if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, ch); !errors.Is(err, tc.want) {
			t.Errorf("through an open %s: %v, want %v", tc.name, err, tc.want)
		}
		if f, err := d.fs.Store.Files().Get(ctx, d.fs.Admin, h); err != nil || f.Owner != tc.then {
			t.Errorf("after it, through an open %s, the owner is %v, %v; want %v", tc.name, f.Owner, err, tc.then)
		}
		d.must(t, errOf(d.Close(ctx, d.pc, ref, vfs.Seqs{})))
	}
}

// Privilege over a file's security is the open's, taken with backup intent: an
// admin gives a file away through that open and not through another of theirs,
// granted the same right by the file's ACL. Catches privilege read from the
// caller, or from any open the caller holds.
func TestPrivilegeOverSecurityIsTheOpens(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	carol := d.user(t, "carol", "", d.share, entity.AccessAdmin)
	pc := d.smbClient(t, "carol-pc", carol.Principal)
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.allow(t, h, carol.Principal, entity.WriteOwner)
	open := func(backup bool) *vfs.OpenRef {
		t.Helper()
		req := byName(d.dir, "f", vfs.OpenExisting, entity.WriteOwner)
		req.Backup = backup
		r, err := d.Open(ctx, pc, req)
		d.must(t, err)
		return &r.Ref
	}
	plain, backup := open(false), open(true)
	give := vfs.AttrChange{Attrs: entity.Attrs{}.WithOwner(d.alice.Principal)}
	if _, err := d.SetAttr(ctx, pc, vfs.Target{H: h, Open: plain}, give); !errors.Is(err, vfs.ErrPerm) {
		t.Errorf("a file given away through an open with no backup intent: %v, want ErrPerm", err)
	}
	if _, err := d.SetAttr(ctx, pc, vfs.Target{H: h, Open: backup}, give); err != nil {
		t.Errorf("a file given away through an open with backup intent: %v", err)
	}
	// Privilege widens nothing: the open was not granted write the ACL.
	if _, err := d.SetAttr(ctx, pc, vfs.Target{H: h, Open: backup}, setting(allowing(entity.Everyone, entity.ReadData))); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("an ACL set through a backup-intent open granted change the owner alone: %v, want ErrAccess", err)
	}
}

// The audit list is read and set through an open granted the system-security
// right, which an administrator alone is granted, and through no other open of
// theirs; a query that names it where held leaves it out through that other.
// Once the share is read-only the open reads it and no longer sets it. Catches
// the call's ceiling dropped, or the administrator's right taken from the
// caller, once an open is named.
func TestTheAuditListThroughAnOpen(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	pc := d.smbClient(t, "admin-pc", d.fs.Admin.Principal)
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.allow(t, h, d.fs.Admin.Principal, entity.EntryRights)
	open := func(access vfs.Access) vfs.Target {
		t.Helper()
		r, err := d.Open(ctx, pc, byName(d.dir, "f", vfs.OpenExisting, access))
		d.must(t, err)
		return vfs.Target{H: h, Open: &r.Ref}
	}
	with, without := open(entity.ReadACL|entity.SystemSecurity), open(entity.ReadACL|entity.WriteACL)
	audits := vfs.AttrChange{ACL: &vfs.ACLSet{ACL: vfs.ACL{Audit: []vfs.ACE{everyoneAudit}}, Parts: vfs.ACLAudit}}
	if _, err := d.SetAttr(ctx, pc, without, audits); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a set of the audit list through an open without the right: %v, want ErrAccess", err)
	}
	if _, err := d.GetACL(ctx, pc, without, vfs.ACLAccess|vfs.ACLAudit); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a query of the audit list through an open without the right: %v, want ErrAccess", err)
	}
	if _, err := d.SetAttr(ctx, pc, with, audits); err != nil {
		t.Errorf("a set of the audit list through an open granted the right: %v", err)
	}
	for _, tc := range []struct {
		name  string
		open  vfs.Target
		parts vfs.ACLParts
		want  int
	}{
		{"named through the open granted the right", with, vfs.ACLAudit, 1},
		{"named where held, through the open granted it", with, vfs.ACLAccess | vfs.ACLAuditIfHeld, 1},
		{"named where held, through the open without it", without, vfs.ACLAccess | vfs.ACLAuditIfHeld, 0},
	} {
		if got, err := d.GetACL(ctx, pc, tc.open, tc.parts); err != nil || len(got.ACL.Audit) != tc.want {
			t.Errorf("the audit list %s: %+v, %v; want %d entries", tc.name, got.ACL.Audit, err, tc.want)
		}
	}
	d.must(t, errOf(d.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: d.share, ReadOnly: true}, policyVersion(t, d.cp, d.share))))
	if _, err := d.SetAttr(ctx, pc, with, audits); !errors.Is(err, vfs.ErrReadOnly) {
		t.Errorf("a set of the audit list through the open on a read-only share: %v, want ErrReadOnly", err)
	}
	if got, err := d.GetACL(ctx, pc, with, vfs.ACLAudit); err != nil || len(got.ACL.Audit) != 1 {
		t.Errorf("a query of the audit list through the open on a read-only share: %+v, %v", got.ACL.Audit, err)
	}
}

// A query or a set through an open that is closed or disconnected, or through
// another file's or another client's, is refused, though its caller may make it
// on no open. Catches a grant used past its open, and one of another file's.
func TestSecurityThroughNoOpenOfTheFile(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.fs.Create(t, d.fs.Admin, d.dir, "g", metadata.Regular(0o600))
	const held = entity.ReadACL | entity.WriteACL
	for _, name := range []string{"f", "g"} {
		o, _, err := d.fs.Store.Namespace().Lookup(ctx, d.fs.Admin, d.dir, []byte(name))
		d.must(t, err)
		d.allow(t, o, d.alice.Principal, held|entity.ReadData)
	}
	closed := d.opened(t, "f", held)
	d.must(t, errOf(d.Close(ctx, d.pc, closed, vfs.Seqs{})))
	another := d.opened(t, "g", held)

	gone := d.pc
	gone.Session = vfs.SessionRef{ID: 1}
	req := byName(d.dir, "f", vfs.OpenExisting, held|entity.ReadData)
	req.Durability, req.Timeout, req.CreateID = entity.DurabilityPersistent, time.Hour, [16]byte{1}
	r, err := d.Open(ctx, gone, req)
	d.must(t, err)
	if _, err := d.GetACL(ctx, gone, vfs.Target{H: h, Open: &r.Ref}, vfs.ACLAccess); err != nil {
		t.Fatalf("a query through the open before its session ends: %v", err)
	}
	disconnect(t, d.shares, gone.Client, 1)

	theirs := d.smbClient(t, "other-pc", d.alice.Principal)
	foreign, err := d.Open(ctx, theirs, byName(d.dir, "f", vfs.OpenExisting, held))
	d.must(t, err)
	bad, notYours := vfs.StateBadState, vfs.StateNotYours
	for _, tc := range []struct {
		name string
		call vfs.Call
		ref  vfs.OpenRef
		want vfs.StateKind
	}{
		{"a closed open", d.pc, closed, bad},
		{"a disconnected open", gone, r.Ref, bad},
		{"another file's open", d.pc, another, bad},
		{"another client's open", d.pc, foreign.Ref, notYours},
	} {
		to := vfs.Target{H: h, Open: &tc.ref}
		if _, err := d.GetACL(ctx, tc.call, to, vfs.ACLAccess); !stateKind(err, tc.want) {
			t.Errorf("a query through %s: %v, want a state error of kind %v", tc.name, err, tc.want)
		}
		if _, err := d.SetAttr(ctx, tc.call, to, setting(allowing(entity.Everyone, entity.ReadData))); !stateKind(err, tc.want) {
			t.Errorf("a set through %s: %v, want a state error of kind %v", tc.name, err, tc.want)
		}
	}
	if _, err := d.GetACL(ctx, d.pc, vfs.Target{H: h}, vfs.ACLAccess); err != nil {
		t.Errorf("a query on no open: %v", err)
	}
}

// An NFSv4 SETATTR's stateid names the open its size goes through, which is
// granted reads and writes alone, and decides no security: the file's owner
// sends an ACL beside a size under hers, and sets it on the rights she has on no
// open. Catches the ACL decided by the open a stateid names.
func TestAStateidDecidesNoSecurity(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	alice := s.user(t, "alice", "1000", s.share, entity.AccessReadWrite)
	h, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "f", metadata.Regular(0o600))
	s.must(t, errOf(s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithOwner(alice.Principal), nil, nil, nil)))
	c := s.nfs41(t, "a-host", 1000, 1)
	r, err := s.Open(ctx, c, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData | entity.WriteData})
	s.must(t, err)
	stateid := vfs.OpenRef{Kind: r.Ref.Kind, State: r.Ref.State, Handle: h}
	last := allowing(entity.Everyone, entity.ReadData)
	ch := setting(last)
	ch.Attrs = entity.Attrs{}.WithSize(0)
	if _, err := s.SetAttr(ctx, c, vfs.Target{H: h, Open: &stateid}, ch); err != nil {
		t.Errorf("the owner's ACL beside a size under her stateid: %v", err)
	}
	if got, err := s.fs.Store.Files().ACL(ctx, s.fs.Admin, h, entity.ACLAccess, nil); err != nil || !reflect.DeepEqual(got.ACL, last) {
		t.Errorf("the file's list after it: %+v, %v; want %+v", got.ACL, err, last)
	}
}

// A named stream has no security of its own: a query through its open reads
// its file's ACL. Catches the grant held to the stream's id, which no file has.
func TestAStreamsOpenReadsItsFilesACL(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, f := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	// Opened at open state, since the service opens no stream yet.
	who := openstate.Caller{Client: d.pc.Client, Principal: d.alice.Principal, Caps: d.pc.Caps}
	r, err := d.tab.Opens().Open(ctx, who, keyOf(f), openstate.OpenRequest{Stream: entity.NewFileID(), Access: entity.ReadACL})
	d.must(t, err)
	ref := vfs.OpenRef{Kind: openstate.RefOpened, Open: r.Open.ID, Handle: h}
	if got, err := d.GetACL(ctx, d.pc, vfs.Target{H: h, Open: &ref}, vfs.ACLAccess); err != nil || got.Owner != f.Owner {
		t.Errorf("a query through a stream's open: %+v, %v; want its file's, owned by %v", got, err, f.Owner)
	}
}

// A group given through an open is charged to that group, held to its quota
// though the caller does not own the file. Catches the change judged as one on
// no open, which a caller who is not the owner may not make, so that the
// quota is never asked.
func TestAGroupGivenThroughAnOpenMeetsItsQuota(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	staff := d.group(t, "staff")
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	mine, _ := d.fs.Create(t, d.fs.Admin, d.dir, "g", metadata.Regular(0o600))
	d.set(t, mine, entity.Attrs{}.WithGroup(staff))
	d.must(t, errOf(d.cp.SetQuota(ctx, d.share, entity.Quota{Principal: staff, Hard: entity.Limit{Files: 1}}, 0)))
	d.allow(t, h, d.alice.Principal, entity.WriteOwner)
	ref := d.opened(t, "f", entity.WriteOwner)
	if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, vfs.AttrChange{Attrs: entity.Attrs{}.WithGroup(staff)}); quotaScope(err) != vfs.QuotaGroup {
		t.Errorf("a second file given to a group held to one: %v, want its quota", err)
	}
}

// A change of owner or group through an open is judged by the open's privilege
// before its quota is asked, as the store judges it: a full group is refused its
// quota through an open taken with backup intent, and the change itself through
// one taken without, whatever the caller's share grant says by then. The caller's
// own privilege counts on every call here, so that it differs from the open's in
// both rows. Catches the quota asked by one privilege and the change by another.
func TestTheQuotaOfAGroupGivenFollowsTheOpensPrivilege(t *testing.T) {
	for _, tc := range []struct {
		name   string
		backup bool
		now    entity.ShareAccess // the caller's grant when the group is given
		check  func(err error) bool
		want   string
	}{
		{"with backup intent, by one no longer an administrator", true, entity.AccessReadWrite, func(err error) bool { return quotaScope(err) == vfs.QuotaGroup }, "the group's quota"},
		{"without backup intent, by an administrator", false, entity.AccessAdmin, func(err error) bool { return errors.Is(err, vfs.ErrPerm) }, "ErrPerm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDeleter(t)
			ctx := t.Context()
			carol := d.user(t, "carol", "", d.share, entity.AccessAdmin)
			pc := d.smbClient(t, "carol-pc", carol.Principal)
			pc.Caps |= vfs.PrivilegeOnEveryCall
			staff := d.group(t, "staff")
			h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
			d.allow(t, h, carol.Principal, entity.WriteOwner)
			full, _ := d.fs.Create(t, d.fs.Admin, d.dir, "g", metadata.Regular(0o600))
			d.set(t, full, entity.Attrs{}.WithGroup(staff))
			d.must(t, errOf(d.cp.SetQuota(ctx, d.share, entity.Quota{Principal: staff, Hard: entity.Limit{Files: 1}}, 0)))
			req := byName(d.dir, "f", vfs.OpenExisting, entity.WriteOwner)
			req.Backup = tc.backup
			r, err := d.Open(ctx, pc, req)
			d.must(t, err)
			d.must(t, errOf(d.cp.SetGrant(ctx, entity.ShareGrant{Share: d.share, Principal: carol.Principal, Access: tc.now}, grantVersion(t, d.cp, d.share, carol.Principal))))
			if _, err := d.SetAttr(ctx, pc, vfs.Target{H: h, Open: &r.Ref}, vfs.AttrChange{Attrs: entity.Attrs{}.WithGroup(staff)}); !tc.check(err) {
				t.Errorf("a full group given through an open: %v, want %s", err, tc.want)
			}
		})
	}
}

// The read-only marker refuses a size sent with an ACL as it does a size alone,
// though the open was granted writing before the marker was set. Catches the
// marker left out where the open's grant decides.
func TestTheReadOnlyMarkerRefusesASizeBesideAnACL(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	const held = entity.WriteData | entity.WriteACL
	d.allow(t, h, d.alice.Principal, held)
	ref := d.opened(t, "f", held)
	d.set(t, h, entity.Attrs{}.WithFlags(entity.FlagReadOnly))
	acl := setting(allowing(entity.Everyone, entity.ReadData))
	beside := acl
	beside.Attrs = size(0).Attrs
	for name, ch := range map[string]vfs.AttrChange{"alone": size(0), "beside an ACL": beside} {
		if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, ch); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a size %s on a read-only file: %v, want ErrAccess", name, err)
		}
	}
	if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, acl); err != nil {
		t.Errorf("an ACL alone on a read-only file: %v", err)
	}
}

// An open that asks the system-security right, or a create that names the
// audit list, answers the refusal's cause to a caller who is no administrator,
// and one refused for its directory or its file answers none. Catches one
// status for both, which hides that the right is what is missing.
func TestARefusedSystemSecurityRightNamesItself(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	shut, _ := d.fs.Create(t, d.fs.Admin, d.fs.Root, "shut", metadata.Dir(0o700))
	audits := &vfs.ACLSet{ACL: vfs.ACL{Audit: []vfs.ACE{everyoneAudit}}, Parts: vfs.ACLAudit}
	naming := func(dir vfs.Handle, access vfs.Access, set *vfs.ACLSet) vfs.OpenRequest {
		req := byName(dir, "new", vfs.CreateNew, access)
		req.Create.ACL = set
		return req
	}
	pc := d.smbClient(t, "admin-pc", d.fs.Admin.Principal)
	made, err := d.Open(ctx, pc, naming(d.dir, entity.ReadData, audits))
	d.must(t, err)
	if got, err := d.GetACL(ctx, d.admin, vfs.Target{H: made.Ref.Handle}, vfs.ACLAudit); err != nil || len(got.ACL.Audit) != 1 {
		t.Errorf("an administrator's create naming the audit list stored %+v, %v", got.ACL.Audit, err)
	}
	d.must(t, errOf(d.Close(ctx, pc, made.Ref, vfs.Seqs{})))
	d.must(t, errOf(d.Unlink(ctx, d.admin, vfs.Target{H: d.dir}, []byte("new"))))

	for _, tc := range []struct {
		name  string
		req   vfs.OpenRequest
		named bool
	}{
		{"an open asking the right", byName(d.dir, "f", vfs.OpenExisting, entity.SystemSecurity), true},
		{"a create asking the right", naming(d.dir, entity.ReadData|entity.SystemSecurity, nil), true},
		{"a create naming the audit list", naming(d.dir, entity.ReadData, audits), true},
		{"a create in another's directory", naming(shut, entity.ReadData, nil), false},
		{"an open the file refuses", byName(d.dir, "f", vfs.OpenExisting, entity.ReadData), false},
	} {
		_, err := d.Open(ctx, d.pc, tc.req)
		if named := errors.Is(err, &vfs.AccessError{Cause: vfs.AccessSystemSecurity}); !errors.Is(err, vfs.ErrAccess) || named != tc.named {
			t.Errorf("%s: %v, want ErrAccess, the right named %v", tc.name, err, tc.named)
		}
	}
	if d.named(t, "new") {
		t.Error("a refused create left its file")
	}
	args := vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o600), ACL: audits}
	if _, err := d.Create(ctx, proven(d.alice.Principal, inLab), d.dir, []byte("new"), args); !errors.Is(err, &vfs.AccessError{Cause: vfs.AccessSystemSecurity}) {
		t.Errorf("a create with no open naming the audit list: %v, want the right named", err)
	}
}
