package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/cubbit/dittofs/internal/node/api/auth"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// idRange is the installation's ID range, read tracked in tx, so a create
// racing a change of the range retries under the new one.
//
// ponytail: the setting row is decoded here as JSON rather than through
// the settings table, which the node does not hand the API yet. Read the
// range through the table once it does.
func idRange(tx entity.ControlPlaneTx) (entity.IDRange, error) {
	s, ok, err := tx.Setting(entity.SettingScope{Kind: entity.ScopeInstallation}, entity.IDRangeSetting)
	if err != nil || !ok {
		return entity.DefaultIDRange, err
	}
	var r entity.IDRange
	if err := json.Unmarshal(s.Value, &r); err != nil {
		return r, &componentError{field: s.Key, detail: "the stored value is not an ID range", err: vfserr.ErrCorrupt}
	}
	return r, nil
}

// idSource is the installation's identity.id_source, read tracked in tx, so
// a write judged against its span retries when the setting changes; the
// default, attributes, where no row sets it.
//
// ponytail: decoded as JSON here, as idRange is, rather than through the
// settings table. Read it through the table once the node hands it in.
func idSource(tx entity.ControlPlaneTx) (identity.IDSource, error) {
	s, ok, err := tx.Setting(entity.SettingScope{Kind: entity.ScopeInstallation}, identity.IDSourceSetting)
	if err != nil || !ok {
		return identity.DefaultIDSource(), err
	}
	var src identity.IDSource
	if err := json.Unmarshal(s.Value, &src); err != nil {
		return src, &componentError{field: s.Key, detail: "the stored value is not an ID source", err: vfserr.ErrCorrupt}
	}
	return src, nil
}

// refuseLocalInSpan refuses, 400 under spec.uid or spec.gid, a create or an
// edit that moves a local principal's uid or gid into the sssd span
// [range_min, range_max), where a client may map the number to another user
// and none maps it to this one; was is the spellings the principal held, nil
// on a create. A number it already holds is kept, and a directory
// principal's number is not judged here. identity.id_source is read only
// when a number moves.
func refuseLocalInSpan(tx entity.ControlPlaneTx, was, ids entity.ProtocolIDs) error {
	if _, dir := spelling(ids, entity.SchemeDir); dir {
		return nil
	}
	for _, f := range []struct {
		scheme entity.ProtocolScheme
		field  string
	}{{entity.SchemeUID, "spec.uid"}, {entity.SchemeGID, "spec.gid"}} {
		n, held := numberOf(ids, f.scheme), numberOf(was, f.scheme)
		if n == nil || held != nil && *held == *n {
			continue
		}
		src, err := idSource(tx)
		if err != nil {
			return err
		}
		if lo, hi, on := src.Span(); on && lo <= uint64(*n) && uint64(*n) < hi {
			return &fieldError{field: f.field, detail: fmt.Sprintf("%d lies in the sssd span [%d, %d) of %s, "+
				"where a client may map it to another user; give a number outside it", *n, lo, hi, identity.IDSourceSetting)}
		}
	}
	return nil
}

// nameField is err with the store's refusal of a user's or group's name
// answered as a *fieldError naming field, since the store's own refusal
// names no field. The store holds the name rule, so every path that writes
// a name, not the API's alone, is refused it.
func nameField(field string, err error) error {
	var se *merrs.StoreError
	if errors.As(err, &se) && errors.Is(se.Cause, entity.ErrLocalName) {
		return &fieldError{field: field, detail: nameDetail(se.Cause)}
	}
	return err
}

// nameDetail is what the name rule's refusal err says is wrong with the
// name, without the sentinel's own text.
func nameDetail(err error) string {
	return strings.TrimPrefix(err.Error(), entity.ErrLocalName.Error()+": ")
}

// spelling is the value of ids' spelling in scheme, and false when it has
// none.
func spelling(ids entity.ProtocolIDs, scheme entity.ProtocolScheme) (string, bool) {
	i := slices.IndexFunc(ids, func(id entity.ProtocolID) bool { return id.Scheme == scheme })
	if i < 0 {
		return "", false
	}
	return ids[i].Value, true
}

// numberOf is the uid or gid ids holds in scheme, nil for none.
func numberOf(ids entity.ProtocolIDs, scheme entity.ProtocolScheme) *uint32 {
	v, ok := spelling(ids, scheme)
	if !ok {
		return nil
	}
	n, _ := strconv.ParseUint(v, 10, 32)
	u := uint32(n)
	return &u
}

// withNumber is ids with its spelling in scheme set to n, removed for nil,
// every other spelling kept as it is. A spec naming 0 is refused naming
// field: 0 is root's and no principal's spelling.
func withNumber(ids entity.ProtocolIDs, scheme entity.ProtocolScheme, n *uint32, field string) (entity.ProtocolIDs, error) {
	if n != nil && *n == 0 {
		return nil, &fieldError{field: field, detail: "0 is root's, held by rule; leave it out to allocate one"}
	}
	out := slices.DeleteFunc(slices.Clone(ids), func(id entity.ProtocolID) bool { return id.Scheme == scheme })
	if n != nil {
		out = append(out, entity.ProtocolID{Scheme: scheme, Value: strconv.FormatUint(uint64(*n), 10)})
	}
	return out, nil
}

// principalSub is the principal ID a path's {sub} names, 404 for one that
// does not parse.
func principalSub(sub string) (entity.PrincipalID, error) {
	p, err := entity.ParsePrincipalID(sub)
	if err != nil {
		return p, errNotFound
	}
	return p, nil
}

// pairRef is the target of a row whose {sub} is a principal below {id}: a
// grant, a quota or a membership, named by {id}'s ID, then the principal's.
func pairRef(id [16]byte, sub string) ([]byte, error) {
	p, err := principalSub(sub)
	if err != nil {
		return nil, err
	}
	return append(id[:], p[:]...), nil
}

// principalIn is the principal of ID id, as a user, a machine, a group or a
// share's default, read tracked in tx; false when it names none of them.
func principalIn(tx entity.ControlPlaneTx, id entity.PrincipalID) (entity.Principal, bool, error) {
	for _, p := range []entity.Principal{entity.AuthenticatedUsers, entity.Everyone} {
		if p.ID == id {
			return p, true, nil
		}
	}
	for _, k := range []entity.PrincipalKind{entity.PrincipalUser, entity.PrincipalMachine} {
		p := entity.Principal{Kind: k, ID: id}
		if _, ok, err := tx.User(p); err != nil || ok {
			return p, ok, err
		}
	}
	p := entity.Principal{Kind: entity.PrincipalGroup, ID: id}
	_, ok, err := tx.Group(p)
	return p, ok, err
}

// tagsOf is w for a write that carries no body: a delete, whose record,
// tag and hidden records w reads.
func tagsOf[B any](w writing[B]) writing[none] {
	return writing[none]{kind: w.kind, raises: w.raises, hidden: w.hidden, self: w.self, managed: w.managed, read: func(tx entity.ControlPlaneTx, id [16]byte, sub string) (none, uint64, bool, error) {
		_, tag, ok, err := w.read(tx, id, sub)
		return none{}, tag, ok, err
	}}
}

// hiddenFrom reports whether the caller ctx carries may not know of u: a
// user holding an API role, to a caller that may not read what the role
// table's auth.Accounts right guards, which only an admin may.
//
// decision: an account with a role is hidden by the role alone, and only on
// /users: there a read answers 404 and a listing leaves it out, and a write
// naming it answers 404 ahead of its precondition, as one naming no user
// does. Grants, memberships and quotas resolve a principal's ID through
// principalIn, which does not hide it, so a grant, membership or quota naming
// an admin's ID succeeds where one naming a missing ID answers 404, telling a
// caller below admin which IDs are accounts; and a create naming a name or
// a uid an account holds answers 409 where a free one answers 201, telling
// an operator which names and uids are accounts'. None of those writes
// changes the account or its role. Overturned if an account's ID, name or
// uid must be secret from an operator: principalIn would then hide it too,
// and a create's conflict on a hidden account would answer as a free one's
// cannot, so the store's uniqueness would need a namespace of its own for
// accounts.
func hiddenFrom(ctx context.Context, u entity.User) bool {
	c, _ := auth.CallerFrom(ctx)
	read, _ := auth.Allowed(c, auth.Accounts)
	return u.Role != entity.RoleNone && !read
}

// checkLastAdmin refuses, 409 last_admin, a write that changes a user from
// before to after, when before is an enabled admin, after is not, and no
// enabled admin is left: a disable, a demotion or, with after the zero User,
// a deletion. The admins are counted tracked in tx after the write, so of two
// writes each removing one of the last two, the second to commit conflicts,
// counts again, and is refused.
func checkLastAdmin(tx entity.ControlPlaneTx, before, after entity.User) error {
	enabledAdmin := func(u entity.User) bool { return u.Role == entity.RoleAdmin && !u.Disabled }
	if !enabledAdmin(before) || enabledAdmin(after) {
		return nil
	}
	n, err := tx.EnabledAdmins()
	if err == nil && n == 0 {
		err = &refusal{code: apiv1.CodeLastAdmin, detail: "the installation's last enabled admin stays"}
	}
	return err
}

// shown is u as the caller ctx carries may read it: its address left out
// for a viewer reading another user, as only operator, admin and the user
// itself read it.
func shown(ctx context.Context, u entity.User) entity.User {
	if c, _ := auth.CallerFrom(ctx); !holds(c, auth.Principals) && c.Principal != u.Principal {
		u.Email = ""
	}
	return u
}

// after16 is a principal ID cursor as the listing decoded it, the zero ID
// for none.
func after16(after []byte) (id [16]byte) {
	copy(id[:], after)
	return id
}
