package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/cubbit/dittofs/internal/node/api/auth"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// planAction is what a plan does to one declared record.
type planAction uint8

const (
	// planCreate creates a record no name in the store held.
	planCreate planAction = iota + 1
	// planReplace rewrites a record found under its declaring name.
	planReplace
	// planUnchanged writes nothing: the record holds what the file states.
	planUnchanged
	// planCreateOnly writes nothing: the record differs from the file only
	// in fields set when it was created, which are left as they are.
	planCreateOnly
)

func (a planAction) String() string {
	return [...]string{"", "create", "replace", "unchanged", "create-only-differs"}[a]
}

// planItem is one record a provisioning file declares, as its plan found
// it: its kind, the declaring name its mark carries, what the plan did to
// it, the record's reference, and the fields set at its creation whose file
// value differs from the record's, which are left as the record holds them.
type planItem struct {
	kind       entity.ResourceKind
	name       string
	action     planAction
	ref        entity.ResourceRef
	createOnly []string
}

// provisioningPlan is the items of a file's plan, in the order it judged
// them.
type provisioningPlan struct {
	items []planItem
}

// The reasons a plan refuses a file for.
const (
	reasonInvalid     = "invalid"     // an item the API would refuse as malformed, or one at another node's scope
	reasonRefused     = "refused"     // a change the API would refuse
	reasonUnresolved  = "unresolved"  // a name that resolves to no record
	reasonUnavailable = "unavailable" // a write that needs what the node cannot reach
)

// planRefusal refuses a whole provisioning file for one item: the item, by
// its path in the file, the reason, and the refusal itself.
type planRefusal struct {
	reason, item string
	err          error
}

func (e *planRefusal) Error() string { return e.item + ": " + e.reason + ": " + e.err.Error() }
func (e *planRefusal) Unwrap() error { return e.err }

// planSeals is what the plan is handed of the secrets a file names by
// reference, each sealed before its transaction, by the declaring name of
// the setting that holds the reference: a store's credential under
// "stores.<name>.settings.remote.credential", and a setting naming a secret
// under its own.
//
// ponytail: the plan seals nothing and reads no reference's value; its
// caller seals each value before the transaction and hands the versions in.
// A new store takes the ID its credential was sealed for, and a secret
// absent here is judged unchanged where its row exists. An existing store's
// credential is not the plan's to judge, since the API's own patch refuses
// to rotate one.
type planSeals map[string]entity.Secret

// planProvisioning builds, inside tx, the plan of f, a decoded provisioning
// file applied on the node d names: each item's declaring name resolved to
// its record, in the order remote store, namespace, user and group, share,
// grant and quota, setting, and each item that differs judged by running
// the write core its route runs, in tx. A name the file declares resolves
// to the record the plan creates for it; a store's or a namespace's, which
// no record holds, to the one f's source marks; a user's, a group's or a
// share's to the record of that name. A grant or a quota resolves its
// principal by the kind it names, so a user and a group of one name are two
// principals.
//
// Its writes are tx's: the caller commits them, or returns the refusal and
// tx commits nothing. ctx's caller is judged as an admin, keeping its
// principal, so a role-gated key judges the apply as it judges an admin's
// write.
//
// A refusal is a *planRefusal naming the item: unresolved for a name no
// record the store holds or the file declares answers, a directory
// principal not yet resolved to a record and a referent an API call has
// deleted or renamed among them; invalid for an item at another node's
// scope; and the API's own refusal of an item, by its reason. An error of
// the store itself is returned as it is.
func (s *Server) planProvisioning(ctx context.Context, tx entity.ControlPlaneTx, f provisioningFile, seals planSeals) (provisioningPlan, error) {
	c, _ := auth.CallerFrom(ctx)
	c.Role = entity.RoleAdmin
	p := &planner{
		ctx: auth.With(ctx, c), tx: tx, d: s.d, f: f, seals: seals,
		stores: map[string][16]byte{}, namespaces: map[string]entity.NamespaceID{},
		users: map[string]entity.PrincipalID{}, groups: map[string]entity.PrincipalID{}, shares: map[string]entity.ShareID{},
	}
	for _, step := range []func() error{p.nodeScope, p.marked, p.planStores, p.planNamespaces, p.planUsers, p.planGroups, p.planShares, p.planGrants, p.planQuotas, p.planSettings} {
		if err := step(); err != nil {
			return provisioningPlan{}, err
		}
	}
	return p.plan, nil
}

// planner is one plan in the making: what it reads, and the records it has
// resolved so far by declaring name, those f's source marks among them.
type planner struct {
	ctx        context.Context
	tx         entity.ControlPlaneTx
	d          Deps
	f          provisioningFile
	seals      planSeals
	stores     map[string][16]byte
	namespaces map[string]entity.NamespaceID
	users      map[string]entity.PrincipalID // declared in the file
	groups     map[string]entity.PrincipalID // declared in the file
	shares     map[string]entity.ShareID     // declared in the file
	plan       provisioningPlan
}

// settingMark is the declaring name a mark gives the setting of key at the
// scope the file states it under, at: "settings", "nodes.<id>.settings",
// "stores.<name>.settings" or "shares.<name>.settings".
func settingMark(at, key string) string { return at + "." + key }

// storeAt is the path in the file of a store's settings.
func storeAt(name string) string { return "stores." + name + ".settings" }

// nodeScope refuses, invalid, settings declared at a node other than the
// one applying the file: a file's node-scoped records are its reader's.
func (p *planner) nodeScope() error {
	own := idString(p.d.Node)
	for _, k := range slices.Sorted(maps.Keys(p.f.Nodes)) {
		if k != own {
			return &planRefusal{reason: reasonInvalid, item: "nodes." + k, err: errors.New("names another node than the one applying the file, " + own)}
		}
	}
	return nil
}

// marked resolves the stores and namespaces f's source marks, by their
// declaring names: a store by its endpoint's mark, a namespace by its own.
func (p *planner) marked() error {
	refs, err := p.tx.ManagedBy(p.f.Source)
	if err != nil {
		return err
	}
	for _, r := range refs {
		switch r.Kind {
		case entity.ResourceNamespace:
			n, ok, err := p.tx.Namespace(entity.NamespaceID(r.ID))
			if err != nil {
				return err
			}
			if ok {
				p.namespaces[n.Managed.Name] = n.ID
			}
		case entity.ResourceSetting:
			scope, key, ok := settingRefAt(r)
			if !ok || scope.Kind != entity.ScopeRemote || key != storeEndpoint {
				continue
			}
			st, found, err := p.tx.Setting(scope, key)
			if err != nil {
				return err
			}
			name, pre := strings.CutPrefix(st.Managed.Name, "stores.")
			name, suf := strings.CutSuffix(name, ".settings."+storeEndpoint)
			if found && pre && suf {
				p.stores[name] = scope.ID
			}
		}
	}
	return nil
}

// settingRefAt is the scope and key a setting's reference names, false for
// a reference of another form; see entity.SettingRef.
func settingRefAt(r entity.ResourceRef) (entity.SettingScope, string, bool) {
	if len(r.ID) < 1 {
		return entity.SettingScope{}, "", false
	}
	scope := entity.SettingScope{Kind: entity.ScopeKind(r.ID[0])}
	rest := r.ID[1:]
	if scope.Kind != entity.ScopeInstallation {
		if len(rest) < len(scope.ID) {
			return entity.SettingScope{}, "", false
		}
		copy(scope.ID[:], rest)
		rest = rest[len(scope.ID):]
	}
	return scope, string(rest), true
}

// add records an item of the plan.
func (p *planner) add(kind entity.ResourceKind, name string, action planAction, ref entity.ResourceRef, createOnly ...string) {
	p.plan.items = append(p.plan.items, planItem{kind: kind, name: name, action: action, ref: ref, createOnly: createOnly})
}

// coreIn is a core's input for a write of the record id, at sub, holding body
// and step, under expect, with the plan's dependencies and an operation's
// start written in the plan's transaction.
func coreIn[B, S any](p *planner, id [16]byte, sub string, body B, step S, expect uint64) writeIn[B, S] {
	return writeIn[B, S]{ID: id, Sub: sub, Body: body, Expect: expect, Step: step, d: p.d, start: p.start}
}

// start writes, in the plan's transaction, an operation a core starts only
// sometimes, as the write adapter's own does.
func (p *planner) start(kind apiv1.OpKind, target entity.ResourceRef) error {
	_, err := start(p.ctx, p.tx, kind, target, opStart{})
	return err
}

// judged is err, a core's refusal of item, as the plan's refusal of the
// file, by the reason its problem names; an error of the store itself, no
// refusal, is returned as it is.
func judged(item string, err error) error {
	if err == nil {
		return nil
	}
	pr, ok := problemOf(err)
	switch {
	case !ok:
		return err
	case pr.Status == http.StatusBadRequest:
		return &planRefusal{reason: reasonInvalid, item: item, err: err}
	case pr.Code == apiv1.CodeUnavailable:
		return &planRefusal{reason: reasonUnavailable, item: item, err: err}
	}
	return &planRefusal{reason: reasonRefused, item: item, err: err}
}

// unresolved refuses item for a name that resolves to no record.
func unresolved(item, what string) error {
	return &planRefusal{reason: reasonUnresolved, item: item, err: errors.New(what + " resolves to no record the store holds or the file declares")}
}

// jsonEqual reports whether a and b are one JSON value, whatever their
// spelling.
func jsonEqual(a, b []byte) bool {
	va, errA := decodeAny(a)
	vb, errB := decodeAny(b)
	return errA == nil && errB == nil && reflect.DeepEqual(va, vb)
}

// planStores creates each declared store its source does not mark yet, or
// patches the one it marks to the file's settings: each setting the file
// states written, and each the store holds and the file no longer states
// removed by an explicit null, since the store's patch merges.
func (p *planner) planStores() error {
	for _, name := range slices.Sorted(maps.Keys(p.f.Stores)) {
		item, st := "stores."+name, p.f.Stores[name]
		credName := settingMark(storeAt(name), storeCredential)
		id, found := p.stores[name]
		if !found {
			step := sealedStore{id: entity.NewShareID()}
			if sec, ok := p.seals[credName]; ok {
				step = sealedStore{id: sec.Owner.Scope.ID, sealed: &sec}
			} else if st.Credential != nil {
				return fmt.Errorf("api: %s: its credential is sealed before the plan", item)
			}
			if _, _, err := createStore(p.ctx, p.tx, coreIn(p, [16]byte{}, "", storeDoc{apiv1.StoreSpec{Settings: st.Settings}}, step, 0)); err != nil {
				return judged(item, err)
			}
			p.stores[name] = step.id
			p.add(entity.ResourceRemoteStore, name, planCreate, entity.ResourceRef{Kind: entity.ResourceRemoteStore, ID: step.id[:]})
			continue
		}
		ref := entity.ResourceRef{Kind: entity.ResourceRemoteStore, ID: id[:]}
		had, err := scopeSettings(p.ctx, p.d.Store, storeScope(id))
		if err != nil {
			return err
		}
		patch := map[string]json.RawMessage{}
		for k, v := range st.Settings {
			if old, ok := had[k]; !ok || !jsonEqual(old.Value, v) {
				patch[k] = v
			}
		}
		for k := range had {
			if _, stated := st.Settings[k]; !stated && k != storeCredential && k != storeEscrowed {
				patch[k] = json.RawMessage("null")
			}
		}
		if len(patch) == 0 {
			p.add(entity.ResourceRemoteStore, name, planUnchanged, ref)
			continue
		}
		// The body states a credential so the patch reads as keeping the
		// one the store holds: the plan never rotates it.
		body := storeDoc{apiv1.StoreSpec{Settings: st.Settings, Credential: &apiv1.StoreCredential{}}}
		if _, _, err := patchStore(p.ctx, p.tx, coreIn(p, id, "", body, storePatch{settings: patch, had: had}, 0)); err != nil {
			return judged(item, err)
		}
		p.add(entity.ResourceRemoteStore, name, planReplace, ref)
	}
	return nil
}

// store resolves a store's declaring name, for item.
func (p *planner) store(item, name string) ([16]byte, error) {
	if id, ok := p.stores[name]; ok {
		return id, nil
	}
	return [16]byte{}, unresolved(item, "store "+strconv.Quote(name))
}

// planNamespaces creates each declared namespace its source does not mark
// yet, or writes the settings of the one it marks to the file's, each that
// differs put and each the file no longer states removed, through the
// settings resource's own write. A namespace's store is set at its
// creation, so another one stated later is reported, not applied.
func (p *planner) planNamespaces() error {
	for _, name := range slices.Sorted(maps.Keys(p.f.Namespaces)) {
		item, ns := "namespaces."+name, p.f.Namespaces[name]
		st, err := p.store(item, ns.Store)
		if err != nil {
			return err
		}
		id, found := p.namespaces[name]
		if !found {
			spec := ns.NamespaceSpec
			spec.Store = idString(st)
			_, wrote, err := createNamespace(p.ctx, p.tx, coreIn(p, [16]byte{}, "", namespaceDoc{spec}, struct{}{}, 0))
			if err != nil {
				return judged(item, err)
			}
			p.namespaces[name] = entity.NamespaceID(wrote)
			p.add(entity.ResourceNamespace, name, planCreate, entity.ResourceRef{Kind: entity.ResourceNamespace, ID: wrote[:]})
			continue
		}
		ref := entity.ResourceRef{Kind: entity.ResourceNamespace, ID: id[:]}
		n, _, err := p.tx.Namespace(id)
		if err != nil {
			return err
		}
		var createOnly []string
		if n.Store != st {
			createOnly = append(createOnly, "spec.store")
		}
		changed, err := p.scopeSettings(item+".settings", namespaceScope(id), ns.Settings)
		if err != nil {
			return err
		}
		p.add(entity.ResourceNamespace, name, actionOf(changed, createOnly), ref, createOnly...)
	}
	return nil
}

// actionOf is a found record's action: replaced when it changed, else
// create-only-differs when a field set at its creation differs, else
// unchanged.
func actionOf(changed bool, createOnly []string) planAction {
	switch {
	case changed:
		return planReplace
	case len(createOnly) > 0:
		return planCreateOnly
	}
	return planUnchanged
}

// scopeSettings writes the settings at scope, a record's whole set, to
// values: each that differs put, and each the scope holds and values does
// not state removed, every write judged as the settings resource judges
// it. It reports whether it wrote any.
//
// ponytail: the keys the scope holds are listed outside the transaction,
// which reads a setting by its key only, so a key written there between the
// listing and the commit is neither compared nor removed. List the scope in
// the transaction once it can.
func (p *planner) scopeSettings(at string, scope entity.SettingScope, values map[string]json.RawMessage) (bool, error) {
	had, err := scopeSettings(p.ctx, p.d.Store, scope)
	if err != nil {
		return false, err
	}
	changed := false
	for _, k := range slices.Sorted(maps.Keys(values)) {
		wrote, err := p.setting(settingMark(at, k), scope, k, values[k])
		if err != nil {
			return false, err
		}
		changed = changed || wrote
	}
	for _, k := range slices.Sorted(maps.Keys(had)) {
		if _, stated := values[k]; stated {
			continue
		}
		if err := deleteSetting(p.ctx, p.d, p.tx, scope, k, had[k].Generation); err != nil {
			return false, judged(settingMark(at, k), err)
		}
		changed = true
	}
	return changed, nil
}

// setting puts value at scope's key unless the row holds it already, judged
// through the settings resource's write core, and reports whether it wrote.
// A key only a resource's own route writes is refused, as its route refuses
// it. A key naming a secret writes the version its caller sealed under
// item, and is unchanged when none was sealed and the row exists.
func (p *planner) setting(item string, scope entity.SettingScope, key string, value json.RawMessage) (bool, error) {
	if via, ok := ownKeys[key]; ok {
		return false, &planRefusal{reason: reasonInvalid, item: item, err: errors.New("written by " + via)}
	}
	row, held, err := p.tx.Setting(scope, key)
	if err != nil {
		return false, err
	}
	step := settingStep{scope: scope}
	if p.d.Settings != nil {
		if _, secret := p.d.Settings.SecretKind(key); secret {
			sec, sealed := p.seals[item]
			switch {
			case !sealed && held:
				return false, nil
			case !sealed:
				return false, fmt.Errorf("api: %s: a secret's value is sealed before the plan", item)
			}
			step.secret, step.fresh = sec, !held
		}
	}
	if !step.sealed() && held && jsonEqual(row.Value, value) {
		return false, nil
	}
	_, _, err = putSettingDoc(p.ctx, p.tx, coreIn(p, scope.ID, key, settingDoc{apiv1.SettingSpec{Value: value}}, step, row.Generation))
	return true, judged(item, err)
}

// planUsers creates each declared user no user of its name is, or replaces
// the one that is with the file's spec. A uid the file leaves out is the one
// the user holds, since a create allocates one where the spec names none.
//
// ponytail: a new Kerberos name is linked by asking the directory inside
// the plan's transaction, as the route's step asks it before the route's,
// so a conflict retry asks again and the transaction stays open across the
// call. Ask before the transaction once a file declaring many Kerberos
// users shows the cost.
func (p *planner) planUsers() error {
	for _, name := range slices.Sorted(maps.Keys(p.f.Users)) {
		item, sp := "users."+name, p.f.Users[name]
		u, found, err := p.tx.UserNamed(name)
		if err != nil {
			return err
		}
		if found {
			if sp.UID == nil {
				sp.UID = numberOf(u.IDs, entity.SchemeUID)
			}
			if sameUser(userSpecOf(u), sp) {
				p.users[name] = u.Principal.ID
				p.add(entity.ResourceUser, name, planUnchanged, userRef(u.Principal.ID))
				continue
			}
		}
		step, err := kerberosLink(p.ctx, request[userDoc]{ID: u.Principal.ID, Body: userDoc{sp}, d: p.d})
		if err != nil {
			return judged(item, err)
		}
		action, write := planCreate, createUser
		if found {
			action, write = planReplace, putUser
		}
		_, wrote, err := write(p.ctx, p.tx, coreIn(p, u.Principal.ID, "", userDoc{sp}, step, u.Generation))
		if err != nil {
			return judged(item, err)
		}
		p.users[name] = entity.PrincipalID(wrote)
		p.add(entity.ResourceUser, name, action, userRef(wrote))
	}
	return nil
}

func userRef(id [16]byte) entity.ResourceRef {
	return entity.ResourceRef{Kind: entity.ResourceUser, ID: id[:]}
}

// sameUser reports whether a user holding have already holds want, its
// Kerberos name compared in the form it is stored in.
func sameUser(have, want apiv1.UserSpec) bool {
	if k, err := krbName(want.Kerberos); err == nil && want.Kerberos != "" {
		want.Kerberos = k
	}
	return reflect.DeepEqual(have, want)
}

// planGroups creates each declared group no group of its name is, or
// replaces the one that is; a gid the file leaves out is the one the group
// holds.
func (p *planner) planGroups() error {
	for _, name := range slices.Sorted(maps.Keys(p.f.Groups)) {
		item, sp := "groups."+name, p.f.Groups[name]
		g, found, err := p.tx.GroupNamed(name)
		if err != nil {
			return err
		}
		action, write := planCreate, createGroup
		if found {
			if sp.GID == nil {
				sp.GID = numberOf(g.IDs, entity.SchemeGID)
			}
			if reflect.DeepEqual(groupOf(g).Spec, sp) {
				p.groups[name] = g.Principal.ID
				p.add(entity.ResourceGroup, name, planUnchanged, groupRef(g.Principal.ID))
				continue
			}
			action, write = planReplace, putGroup
		}
		_, wrote, err := write(p.ctx, p.tx, coreIn(p, g.Principal.ID, "", groupDoc{sp}, struct{}{}, g.Generation))
		if err != nil {
			return judged(item, err)
		}
		p.groups[name] = entity.PrincipalID(wrote)
		p.add(entity.ResourceGroup, name, action, groupRef(wrote))
	}
	return nil
}

func groupRef(id [16]byte) entity.ResourceRef {
	return entity.ResourceRef{Kind: entity.ResourceGroup, ID: id[:]}
}

// principal resolves a grant's or a quota's principal by the kind it names:
// the user or group the file declares under that name, else the store's.
func (p *planner) principal(item string, n principalName) (entity.Principal, error) {
	if n.User != "" {
		if id, ok := p.users[n.User]; ok {
			return userAt(id), nil
		}
		u, ok, err := p.tx.UserNamed(n.User)
		if err != nil || !ok {
			return entity.Principal{}, cmpErr(err, unresolved(item, principalText(n)))
		}
		return u.Principal, nil
	}
	if id, ok := p.groups[n.Group]; ok {
		return groupAt(id), nil
	}
	g, ok, err := p.tx.GroupNamed(n.Group)
	if err != nil || !ok {
		return entity.Principal{}, cmpErr(err, unresolved(item, principalText(n)))
	}
	return g.Principal, nil
}

// cmpErr is err, or refusal when err is nil.
func cmpErr(err, refusal error) error {
	if err != nil {
		return err
	}
	return refusal
}

// planShares creates each declared share no share of its name is, with its
// export policy and root, or patches the one that is to the file's path.
// Its namespace and case sensitivity are set at its creation, so another
// value stated later is reported, not applied.
//
// decision: a found share's export policy and root are not compared with
// the file's: each is the create's input alone, the policy written after it
// through its own resource and the root's owner, group and mode through a
// protocol's chown and chmod, so neither is the share's spec. Withdraw this
// if a file must hold a share's policy to the one it states.
func (p *planner) planShares() error {
	for _, name := range slices.Sorted(maps.Keys(p.f.Shares)) {
		item, sh := "shares."+name, p.f.Shares[name]
		ns, ok := p.namespaces[sh.Namespace]
		if !ok {
			return unresolved(item, "namespace "+strconv.Quote(sh.Namespace))
		}
		cur, found, err := p.tx.ShareNamed(name)
		if err != nil {
			return err
		}
		if !found {
			body := apiv1.NewShare{Spec: sh.ShareSpec, ExportPolicy: sh.ExportPolicy}
			body.Spec.Namespace = idString(ns)
			if body.Root, err = p.root(item, sh.Root); err != nil {
				return err
			}
			_, wrote, err := createShare(p.ctx, p.tx, coreIn(p, [16]byte{}, "", body, struct{}{}, 0))
			if err != nil {
				return judged(item, err)
			}
			p.shares[name] = entity.ShareID(wrote)
			p.add(entity.ResourceShare, name, planCreate, shareRef(wrote))
			continue
		}
		p.shares[name] = cur.ID
		var createOnly []string
		if idString(ns) != namespaceOf(cur) {
			createOnly = append(createOnly, "spec.namespace")
		}
		if f, ok := foldOf(sh.CaseSensitivity); !ok || f != cur.Fold {
			createOnly = append(createOnly, "spec.case_sensitivity")
		}
		changed := sh.Path != cur.Path
		if changed {
			spec := specOf(cur)
			spec.Path = sh.Path
			if _, _, err := patchShare(p.ctx, p.tx, coreIn(p, cur.ID, "", shareDoc{spec}, struct{}{}, cur.Generation)); err != nil {
				return judged(item, err)
			}
		}
		p.add(entity.ResourceShare, name, actionOf(changed, createOnly), shareRef(cur.ID), createOnly...)
	}
	return nil
}

func shareRef(id [16]byte) entity.ResourceRef {
	return entity.ResourceRef{Kind: entity.ResourceShare, ID: id[:]}
}

// root is a new share's root as its create takes it, its owner and group
// resolved from their declaring names.
func (p *planner) root(item string, r *provisionedRoot) (*apiv1.ShareRoot, error) {
	if r == nil {
		return nil, nil
	}
	out := r.ShareRoot
	if r.Owner != "" {
		u, err := p.principal(item+".root.owner", principalName{User: r.Owner})
		if err != nil {
			return nil, err
		}
		out.Owner = idString(u.ID)
	}
	if r.Group != "" {
		g, err := p.principal(item+".root.group", principalName{Group: r.Group})
		if err != nil {
			return nil, err
		}
		out.Group = idString(g.ID)
	}
	return &out, nil
}

// share resolves a share's declaring name: the share the file declares, or
// the store's of that name.
func (p *planner) share(item, name string) (entity.ShareID, error) {
	if id, ok := p.shares[name]; ok {
		return id, nil
	}
	sh, ok, err := p.tx.ShareNamed(name)
	if err != nil || !ok {
		return entity.ShareID{}, cmpErr(err, unresolved(item, "share "+strconv.Quote(name)))
	}
	return sh.ID, nil
}

// planGrants sets each declared grant whose access differs from the one
// stored, through the grant's write core.
func (p *planner) planGrants() error {
	for _, shareName := range slices.Sorted(maps.Keys(p.f.Grants)) {
		for _, g := range p.f.Grants[shareName] {
			name := shareName + "/" + principalText(g.principalName)
			item := "grants." + shareName + "[" + principalText(g.principalName) + "]"
			share, err := p.share(item, shareName)
			if err != nil {
				return err
			}
			pr, err := p.principal(item, g.principalName)
			if err != nil {
				return err
			}
			ref := entity.ResourceRef{Kind: entity.ResourceGrant, ID: append(share[:], pr.ID[:]...)}
			cur, found, err := p.tx.Grant(share, pr)
			if err != nil {
				return err
			}
			if found && cur.Access.String() == g.Access {
				p.add(entity.ResourceGrant, name, planUnchanged, ref)
				continue
			}
			if _, _, err := putGrant(p.ctx, p.tx, coreIn(p, share, idString(pr.ID), grantDoc{g.GrantSpec}, struct{}{}, cur.Version)); err != nil {
				return judged(item, err)
			}
			p.add(entity.ResourceGrant, name, createdOr(found), ref)
		}
	}
	return nil
}

// createdOr is the action of a write that found a record, or did not.
func createdOr(found bool) planAction {
	if found {
		return planReplace
	}
	return planCreate
}

// planQuotas sets each declared quota whose limits differ from the ones
// stored, a share's own first, through the quota's write core.
func (p *planner) planQuotas() error {
	for _, shareName := range slices.Sorted(maps.Keys(p.f.Shares)) {
		if q := p.f.Shares[shareName].Quota; q != nil {
			if err := p.quota(shareName, shareName, "shares."+shareName+".quota", nil, *q); err != nil {
				return err
			}
		}
	}
	for _, shareName := range slices.Sorted(maps.Keys(p.f.Quotas)) {
		for _, q := range p.f.Quotas[shareName] {
			name := shareName + "/" + principalText(q.principalName)
			item := "quotas." + shareName + "[" + principalText(q.principalName) + "]"
			if err := p.quota(shareName, name, item, &q.principalName, q.QuotaSpec); err != nil {
				return err
			}
		}
	}
	return nil
}

// quota sets share's quota on the principal n names, or its own for a nil
// n, to spec unless it holds it already.
func (p *planner) quota(shareName, name, item string, n *principalName, spec apiv1.QuotaSpec) error {
	share, err := p.share(item, shareName)
	if err != nil {
		return err
	}
	var pr entity.Principal
	sub, ref := "", entity.ResourceRef{Kind: entity.ResourceQuota, ID: share[:]}
	if n != nil {
		if pr, err = p.principal(item, *n); err != nil {
			return err
		}
		sub, ref.ID = idString(pr.ID), append(share[:], pr.ID[:]...)
	}
	cur, found, err := p.tx.Quota(share, pr)
	if err != nil {
		return err
	}
	if have := quotaSpecOf(cur); found && have == spec || !found && spec == (apiv1.QuotaSpec{}) {
		p.add(entity.ResourceQuota, name, planUnchanged, ref)
		return nil
	}
	if _, _, err := putQuota(p.ctx, p.tx, coreIn(p, share, sub, quotaDoc{spec}, struct{}{}, cur.Version)); err != nil {
		return judged(item, err)
	}
	p.add(entity.ResourceQuota, name, createdOr(found), ref)
	return nil
}

// planSettings puts each setting the file states at the installation's
// scope, the applying node's and a share's.
func (p *planner) planSettings() error {
	type scoped struct {
		at       string
		scope    entity.SettingScope
		settings map[string]json.RawMessage
	}
	all := []scoped{{"settings", entity.SettingScope{Kind: entity.ScopeInstallation}, p.f.Settings}}
	for _, k := range slices.Sorted(maps.Keys(p.f.Nodes)) {
		all = append(all, scoped{"nodes." + k + ".settings", entity.SettingScope{Kind: entity.ScopeNode, ID: p.d.Node}, p.f.Nodes[k].Settings})
	}
	for _, name := range slices.Sorted(maps.Keys(p.f.Shares)) {
		if len(p.f.Shares[name].Settings) == 0 {
			continue
		}
		all = append(all, scoped{"shares." + name + ".settings", entity.SettingScope{Kind: entity.ScopeShare, ID: p.shares[name]}, p.f.Shares[name].Settings})
	}
	for _, sc := range all {
		for _, k := range slices.Sorted(maps.Keys(sc.settings)) {
			name := settingMark(sc.at, k)
			ref := entity.SettingRef(sc.scope, k)
			_, held, err := p.tx.Setting(sc.scope, k)
			if err != nil {
				return err
			}
			wrote, err := p.setting(name, sc.scope, k, sc.settings[k])
			if err != nil {
				return err
			}
			action := planUnchanged
			if wrote {
				action = createdOr(held)
			}
			p.add(entity.ResourceSetting, name, action, ref)
		}
	}
	return nil
}
