package metadata

import (
	"context"
	"math/rand/v2"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// oracleGranted is the per-right decision granted replaces: each right of
// want authorized on its own, the ACL read again for each.
func oracleGranted(r kv.Reader, id entity.Identity, f entity.File, want entity.AccessMask) (entity.AccessMask, error) {
	var got entity.AccessMask
	for b := entity.AccessMask(1); b != 0 && b <= want; b <<= 1 {
		if want&b == 0 {
			continue
		}
		err := grantAllows(r, id, f.Share, b)
		if err == nil {
			err = flagsAllow(f, b)
		}
		if err == nil {
			err = markerAllows(f, b)
		}
		if err == nil {
			var ok bool
			if ok, err = oracleAllows(r, id, f, b, false); err == nil && !ok {
				err = merrs.NewAccessDeniedError("denied")
			}
		}
		switch {
		case err == nil:
			got |= b
		case !merrs.IsAccessDeniedError(err) && !denied(err):
			return 0, err
		}
	}
	return got, nil
}

// oracleAllows is allows as it was before allowed computed a mask.
func oracleAllows(r kv.Reader, id entity.Identity, f entity.File, want entity.AccessMask, opened bool) (bool, error) {
	if want&^(entity.EntryRights|entity.SystemSecurity) != 0 || want&entity.SystemSecurity != 0 && !id.Admin {
		return false, nil
	}
	want &^= entity.SystemSecurity
	if id.Privileged {
		return want&entity.Execute == 0 || f.IsDir() || f.Mode&0o111 != 0, nil
	}
	want &^= entity.ReadAttributes
	if opened && id.Principal == f.Owner {
		want &^= entity.ReadData | entity.WriteData | entity.AppendData
	}
	if want == 0 {
		return true, nil
	}
	owner := id.Principal == f.Owner
	b, ok, err := get(r, aclKey(f.Share, f.ID))
	if err != nil {
		return false, err
	}
	if !ok {
		if owner {
			want &^= ownerImplicit
		}
		return want&^modeAllows(id, f) == 0, nil
	}
	acl, err := decodeACL(b)
	if err != nil {
		return false, err
	}
	if owner && !acl.LimitsOwner() {
		want &^= ownerImplicit
	}
	if want == 0 {
		return true, nil
	}
	return oracleACLAllows(id, f, acl, want), nil
}

// oracleACLAllows is aclAllows as it was: the walk stopping at the first
// deny that names a right still undecided.
func oracleACLAllows(id entity.Identity, f entity.File, acl entity.ACL, want entity.AccessMask) bool {
	undecided := want
	for _, e := range acl.Entries {
		if !e.Effective() || !applies(id, f, e) {
			continue
		}
		hit := e.Mask & undecided
		if hit == 0 {
			continue
		}
		if e.Type == entity.ACEDeny {
			return false
		}
		if undecided &^= hit; undecided == 0 {
			return true
		}
	}
	return false
}

// Granted's one-walk mask, and allows over a whole want, answer as the
// per-right decision did for every caller, file, ACL and want a seeded sweep
// draws: special and named principals, deny-only holds, privilege, admin,
// narrowing, every grant level, the flags and the marker, inherit-only
// entries, owner rights and a torn ACL record.
func TestGrantedMatchesPerRightDecision(t *testing.T) {
	const draws = 20000
	s := openStore(t)
	ctx := context.Background()
	share := entity.NewShareID()
	alice, bob := entity.NewUser(), entity.NewUser()
	staff, eng := entity.NewGroup(), entity.NewGroup()
	pool := []entity.Principal{alice, bob, staff, eng, entity.Owner, entity.OwnerGroup, entity.Everyone,
		entity.OwnerRights, entity.AuthenticatedUsers, entity.Administrators, entity.AnonymousPrincipal,
		entity.System, entity.CreatorOwner, entity.Network, entity.BuiltinUsers,
		entity.RootPrincipal, entity.RootGroupPrincipal, entity.AnonymousGroupPrincipal}
	users := []entity.Principal{alice, bob, entity.AnonymousPrincipal, entity.RootPrincipal}
	groups := []entity.Principal{staff, eng, entity.RootGroupPrincipal, entity.AnonymousGroupPrincipal}
	rights := []entity.AccessMask{entity.ReadData, entity.WriteData, entity.AppendData, entity.Execute,
		entity.Delete, entity.DeleteChild, entity.ReadAttributes, entity.WriteAttributes, entity.ReadACL,
		entity.WriteACL, entity.WriteOwner, entity.ReadNamedAttrs, entity.WriteNamedAttrs, entity.Synchronize,
		entity.SystemSecurity}
	rng := rand.New(rand.NewPCG(7693, 1))
	pick := func(p []entity.Principal) entity.Principal { return p[rng.IntN(len(p))] }
	some := func(p []entity.Principal) []entity.Principal {
		var out []entity.Principal
		for _, x := range p {
			if rng.IntN(2) == 0 {
				out = append(out, x)
			}
		}
		return out
	}
	mask := func() entity.AccessMask {
		switch rng.IntN(4) {
		case 0:
			return entity.AccessMask(rng.Uint32())
		case 1:
			return entity.EntryRights
		}
		var m entity.AccessMask
		for range 1 + rng.IntN(4) {
			m |= rights[rng.IntN(len(rights))]
		}
		return m
	}
	flags := []entity.FileFlags{0, entity.FlagReadOnly, entity.FlagImmutable, entity.FlagAppendOnly, entity.FlagReadOnly | entity.FlagAppendOnly}
	aceFlags := []entity.ACEFlags{0, entity.ACEInherited, entity.ACEFileInherit | entity.ACEInheritOnly, entity.ACEDirInherit}

	for i := range draws {
		f := entity.File{ID: entity.NewFileID(), Share: share, Type: entity.Regular, Owner: pick(users), Group: pick(groups),
			Mode: uint32(rng.IntN(0o10000)), Flags: flags[rng.IntN(len(flags))]}
		if rng.IntN(3) == 0 {
			f.Type = entity.Directory
		}
		if rng.IntN(4) != 0 {
			var acl entity.ACL
			for range rng.IntN(6) {
				typ := entity.ACEAllow
				if rng.IntN(3) == 0 {
					typ = entity.ACEDeny
				}
				acl.Entries = append(acl.Entries, entity.ACE{Type: typ, Flags: aceFlags[rng.IntN(len(aceFlags))], Mask: mask(), Who: pick(pool)})
			}
			rec := encodeACL(acl)
			if rng.IntN(50) == 0 {
				rec = rec[:len(rec)/2] // a torn record: both sides must refuse it alike
			}
			rows(t, s, aclKey(share, f.ID), rec)
		}
		id := entity.Identity{Principal: pick(users), Group: pick(append(groups, entity.Principal{})), Groups: some(groups),
			DenyOnly: some(pool[:4]), Privileged: rng.IntN(5) == 0, Authenticated: rng.IntN(2) == 0, Admin: rng.IntN(4) == 0,
			ReadOnly: entity.ReadOnlyCause(rng.IntN(3) % 2), Access: entity.ShareAccess(rng.IntN(4))}
		want, opened := mask(), rng.IntN(2) == 0

		err := s.kv.View(ctx, func(r kv.Reader) error {
			got, err := granted(r, id, f, want)
			wantGot, oerr := oracleGranted(r, id, f, want)
			if (err == nil) != (oerr == nil) || got != wantGot {
				t.Fatalf("draw %d: granted(%#x) = %#x, %v; the per-right decision gives %#x, %v\nfile %+v\ncaller %+v", i, want, got, err, wantGot, oerr, f, id)
			}
			ok, err := allows(r, id, f, want, opened)
			wantOK, oerr := oracleAllows(r, id, f, want, opened)
			if (err == nil) != (oerr == nil) || ok != wantOK {
				t.Fatalf("draw %d: allows(%#x, opened %v) = %v, %v; before the mask it was %v, %v\nfile %+v\ncaller %+v", i, want, opened, ok, err, wantOK, oerr, f, id)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
