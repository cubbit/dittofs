package authz

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

func memKV(tb testing.TB) kv.KV {
	db, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	return db
}

// Each audit policy selects its decisions, and only decisions: an error
// that decides nothing emits nothing, and a write refused by a read-only
// narrowing is a decision.
func TestThePolicySelectsTheEvents(t *testing.T) {
	fs := metadatatest.NewFS(t, memKV)
	admin := Caller{Identity: fs.Admin, Share: fs.Share.ID}
	nobody := Caller{Identity: entity.Identity{Principal: entity.NewUser()}, Share: fs.Share.ID}
	narrowed := admin
	narrowed.ReadOnly = entity.NarrowedByShare
	gone := entity.NewHandle(fs.Share.ID, entity.NewFileID())
	for _, c := range []struct {
		policy Policy
		caller Caller
		op     vfs.Op
		h      entity.Handle
		emits  bool
		want   vfs.Access
	}{
		{AuditOff, nobody, vfs.OpGetAttr, fs.Root, false, entity.ReadAttributes},
		{AuditDenials, nobody, vfs.OpGetAttr, fs.Root, true, entity.ReadAttributes},
		{AuditDenials, admin, vfs.OpSetAttr, fs.Root, false, entity.ReadAttributes},
		{AuditChanges, admin, vfs.OpSetAttr, fs.Root, true, entity.ReadAttributes},
		{AuditChanges, admin, vfs.OpGetAttr, fs.Root, false, entity.ReadAttributes},
		{AuditChanges, nobody, vfs.OpGetAttr, fs.Root, true, entity.ReadAttributes},
		{AuditAll, admin, vfs.OpGetAttr, fs.Root, true, entity.ReadAttributes},
		{AuditAll, admin, vfs.OpGetAttr, gone, false, entity.ReadAttributes},
		{AuditDenials, narrowed, vfs.OpSetAttr, fs.Root, true, entity.WriteAttributes},
	} {
		var got []vfs.AccessEvent
		a := Authz{
			Files:  fs.Store.Files(),
			Policy: func(vfs.ShareID) Policy { return c.policy },
			Emit:   func(_ context.Context, e vfs.AccessEvent) { got = append(got, e) },
		}
		err := a.Decide(t.Context(), c.caller, c.op, c.h, nil, nil, c.want)
		if len(got) != map[bool]int{true: 1}[c.emits] {
			t.Errorf("policy %d, op %v, allowed %v: %d events, want emitted %v", c.policy, c.op, err == nil, len(got), c.emits)
			continue
		}
		if c.emits && (got[0].Allowed != (err == nil) || got[0].Op != c.op || got[0].Share != fs.Share.ID) {
			t.Errorf("policy %d, op %v: event %+v for %v", c.policy, c.op, got[0], err)
		}
	}
}

// Decide and Rights hand the chokepoint the directory a file was resolved
// through, which grants delete on a file whose own mode grants none.
func TestViaReachesTheChokepoint(t *testing.T) {
	ctx := t.Context()
	fs := metadatatest.NewFS(t, memKV)
	cp := fs.Store.ControlPlane()
	u := entity.User{Principal: entity.NewUser(), Name: "bob"}
	if _, err := cp.PutUser(ctx, u, 0, entity.Alloc{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cp.SetGrant(ctx, entity.ShareGrant{Share: fs.Share.ID, Principal: u.Principal, Access: entity.AccessReadWrite}, 0); err != nil {
		t.Fatal(err)
	}
	bob := Caller{Identity: entity.Identity{Principal: u.Principal}, Share: fs.Share.ID}
	dir, _, err := fs.Store.Namespace().Create(ctx, fs.Admin, fs.Root, []byte("pub"), metadata.Dir(0o777))
	if err != nil {
		t.Fatal(err)
	}
	doc, _, err := fs.Store.Namespace().Create(ctx, bob.Identity, dir, []byte("x"), metadata.Regular(0o644))
	if err != nil {
		t.Fatal(err)
	}
	a := Authz{Files: fs.Store.Files()}
	if err := a.Decide(ctx, bob, vfs.OpOpen, doc, nil, nil, entity.Delete); !Refused(err) {
		t.Errorf("delete with no parent: %v", err)
	}
	if err := a.Decide(ctx, bob, vfs.OpOpen, doc, dir, []byte("x"), entity.Delete); err != nil {
		t.Errorf("delete through the writable parent: %v", err)
	}
	if got, err := a.Rights(ctx, bob, doc, dir, entity.Delete); err != nil || got != entity.Delete {
		t.Errorf("Rights through the writable parent: %#x, %v", got, err)
	}
}

// A call through an open is decided by the open's grant alone, whatever the
// caller's own rights, and its refusal is audited as any other.
func TestAnOpensGrantDecidesInPlaceOfTheCallersRights(t *testing.T) {
	ctx := t.Context()
	fs := metadatatest.NewFS(t, memKV)
	dir, _, err := fs.Store.Namespace().Create(ctx, fs.Admin, fs.Root, []byte("d"), metadata.Dir(0o700))
	if err != nil {
		t.Fatal(err)
	}
	h, f, err := fs.Store.Namespace().Create(ctx, fs.Admin, dir, []byte("x"), metadata.Regular(0o600))
	if err != nil {
		t.Fatal(err)
	}
	admin := Caller{Identity: fs.Admin, Share: fs.Share.ID}
	plain := admin
	plain.Privileged, plain.Principal = false, entity.NewUser()
	if _, err := fs.Store.ControlPlane().PutUser(ctx, entity.User{Principal: plain.Principal, Name: "bob"}, 0, entity.Alloc{}); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Store.ControlPlane().SetGrant(ctx, entity.ShareGrant{Share: fs.Share.ID, Principal: plain.Principal, Access: entity.AccessReadWrite}, 0); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name    string
		caller  Caller
		grant   entity.OpenGrant
		allowed bool
	}{
		{"a caller with no right, delete granted", plain, entity.OpenGrant{File: f.ID, Granted: entity.Delete, Via: dir}, true},
		{"a privileged caller, delete not granted", admin, entity.OpenGrant{File: f.ID, Granted: entity.ReadData, Via: dir}, false},
		{"a grant on another file", admin, entity.OpenGrant{File: entity.NewFileID(), Granted: entity.Delete, Via: dir}, false},
		{"a grant through another directory", admin, entity.OpenGrant{File: f.ID, Granted: entity.Delete, Via: fs.Root}, false},
	} {
		var got []vfs.AccessEvent
		a := Authz{
			Files:  fs.Store.Files(),
			Policy: func(vfs.ShareID) Policy { return AuditDenials },
			Emit:   func(_ context.Context, e vfs.AccessEvent) { got = append(got, e) },
		}
		err := a.DecideThrough(ctx, c.caller, vfs.OpUnlink, c.grant, h, dir, []byte("x"))
		if c.allowed && err != nil || !c.allowed && !Refused(err) {
			t.Errorf("%s: %v, want allowed %v", c.name, err, c.allowed)
		}
		if (len(got) == 1) == c.allowed {
			t.Errorf("%s: %d refusals audited, want refused %v", c.name, len(got), !c.allowed)
		}
	}
	for _, c := range []struct {
		name    string
		caller  Caller
		grant   entity.OpenGrant
		allowed bool
	}{
		{"a caller with no right, both granted", plain, entity.OpenGrant{File: f.ID, Granted: entity.ReadACL | entity.WriteACL}, true},
		{"a privileged caller, one granted", admin, entity.OpenGrant{File: f.ID, Granted: entity.ReadACL}, false},
		{"a privileged grant of neither", plain, entity.OpenGrant{File: f.ID, Granted: entity.ReadData, Privileged: true}, false},
		{"a grant on another file", admin, entity.OpenGrant{File: entity.NewFileID(), Granted: entity.ReadACL | entity.WriteACL}, false},
	} {
		var got []vfs.AccessEvent
		a := Authz{
			Files:  fs.Store.Files(),
			Policy: func(vfs.ShareID) Policy { return AuditDenials },
			Emit:   func(_ context.Context, e vfs.AccessEvent) { got = append(got, e) },
		}
		const want = entity.ReadACL | entity.WriteACL
		if err := a.DecideSecurity(ctx, c.caller, vfs.OpSetAttr, c.grant, h, want); c.allowed && err != nil || !c.allowed && !Refused(err) {
			t.Errorf("security, %s: %v, want allowed %v", c.name, err, c.allowed)
		}
		if refused := len(got) == 1 && got[0].Op == vfs.OpSetAttr && got[0].Want == want; refused == c.allowed {
			t.Errorf("security, %s: %+v audited, want refused %v", c.name, got, !c.allowed)
		}
	}
}
