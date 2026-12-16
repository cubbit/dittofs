package metadata

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// A user and a group whose stored name the name rule now refuses, written
// before the rule with the name row such a write left, are still edited on
// their other fields, the name kept as stored and still found by its row.
func TestStoredNameTheRuleRefusesStaysWritable(t *testing.T) {
	const stored = "bob@corp"
	f := newContentFix(t, nil)
	ctx := context.Background()
	cp := f.s.ControlPlane()
	u := entity.User{Principal: entity.NewUser(), Name: "bob"}
	ugen, err := cp.PutUser(ctx, u, 0, entity.Alloc{})
	if err != nil {
		t.Fatal(err)
	}
	g := entity.Group{Principal: entity.NewGroup(), Name: "bob"}
	ggen, err := cp.PutGroup(ctx, g, 0, entity.Alloc{GID: true, RID: true, Range: entity.DefaultIDRange})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		if u, _, err = userIn(tx, u.Principal); err != nil {
			return err
		}
		if g, _, err = groupIn(tx, g.Principal); err != nil {
			return err
		}
		if err := reindex(tx, u.Principal, true, u.Name, stored, u.IDs, u.IDs); err != nil {
			return err
		}
		if err := reindex(tx, g.Principal, true, g.Name, stored, g.IDs, g.IDs); err != nil {
			return err
		}
		u.Name, g.Name = stored, stored
		if err := tx.Set(userKey(u.Principal.ID), encodeUser(u)); err != nil {
			return err
		}
		return tx.Set(groupKey(g.Principal.ID), encodeGroup(g))
	}); err != nil {
		t.Fatal(err)
	}

	u.Disabled = true
	if _, err := cp.PutUser(ctx, u, ugen, entity.Alloc{}); err != nil {
		t.Errorf("disabling a user stored as %q: %v, want accepted", stored, err)
	}
	if got, ok, err := cp.UserNamed(ctx, stored); err != nil || !ok || got.Principal != u.Principal || got.Name != stored || !got.Disabled {
		t.Errorf("user named %q after the edit: %+v, %v, %v; want %v, disabled", stored, got, ok, err, u.Principal)
	}
	for i := range g.IDs {
		if g.IDs[i].Scheme == entity.SchemeGID {
			g.IDs[i].Value = "4242"
		}
	}
	if _, err := cp.PutGroup(ctx, g, ggen, entity.Alloc{}); err != nil {
		t.Errorf("changing the gid of a group stored as %q: %v, want accepted", stored, err)
	}
	got, ok, err := cp.GroupNamed(ctx, stored)
	if err != nil || !ok || got.Principal != g.Principal || got.Name != stored {
		t.Errorf("group named %q after the edit: %+v, %v, %v; want %v", stored, got, ok, err, g.Principal)
	}
	if h, err := f.s.Principals().ByProtocolID(ctx, entity.ProtocolID{Scheme: entity.SchemeGID, Value: "4242"}); err != nil || h != g.Principal {
		t.Errorf("gid 4242 after the edit: held by %v, %v; want %v", h, err, g.Principal)
	}
}
