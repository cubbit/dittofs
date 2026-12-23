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
	"github.com/cubbit/dittofs/pkg/identity"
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
	// planUnchanged writes nothing through a core: the record holds what the
	// file states, though its mark may still need writing.
	planUnchanged
	// planCreateOnly writes nothing: the record differs from the file only
	// in fields set when it was created, which are left as they are.
	planCreateOnly
)

func (a planAction) String() string {
	return [...]string{"", "create", "replace", "unchanged", "create-only-differs"}[a]
}

// planItem is one record a provisioning file declares, as its plan found
// it: the declaring name its mark carries, what the plan did to it, the
// record's reference, its kind among it, and the fields set at its creation
// whose file value differs from the record's, which are left as the record
// holds them. A store, which has no record of its own, is one item, and
// each setting at its scope or at a namespace's another, since a store's
// and a namespace's marks are on their settings. A grant or a quota also
// carries its principal, whose kind its reference lacks.
type planItem struct {
	item       string // its path in the file, as a refusal names it
	name       string
	action     planAction
	ref        entity.ResourceRef
	createOnly []CreateOnlyField
	principal  entity.Principal
}

// errPlanNamespaceKeys refuses a namespace a plan creates on a node that
// makes namespace keys, for good: no wait makes a retry answer otherwise.
var errPlanNamespaceKeys = &refusal{code: apiv1.CodeUnavailable, detail: "a provisioning file cannot create a namespace while the node makes namespace keys; create it with POST /namespaces", wait: -1}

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
// caller seals each value before the transaction, once, and hands the same
// versions to every attempt of it. A secret handed here is written, so the
// caller hands only one whose value changed, and a secret absent here is
// judged unchanged where its row exists. A new store takes the ID its
// credential was sealed for, so that ID too is the caller's, kept across
// attempts. A credential handed for a store that holds one goes through the
// store's patch, which refuses it as the API refuses a second credential.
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
// write. A node that hands in no settings table plans nothing, since only
// the table says which keys name a secret.
//
// decision: settings are judged last, in the order the provisioning file's
// specification gives, so a user or group created by the same file is
// allocated its id from the identity.id_range stored before the file, not
// from one the file states. Withdraw this if a file must state the range
// its own principals are drawn from: plan the installation's settings
// first then. The one rule a setting puts on principals, identity.id_source's
// span, is run again on the file's principals once the settings are
// planned (recheckSpan), so a file turning sssd on cannot slip a local
// number into the span; a file turning it off or moving its span plans the
// source first (planIDSourceFirst), so nothing in it is judged against the
// stored sssd.
//
// A refusal is a *planRefusal naming the item: unresolved for a name no
// record the store holds or the file declares answers, a directory
// principal not yet resolved to a record and a referent an API call has
// deleted or renamed among them; invalid for an item at another node's
// scope; and the API's own refusal of an item, by its reason. An error of
// the store itself is returned as it is.
func (s *Server) planProvisioning(ctx context.Context, tx entity.ControlPlaneTx, f provisioningFile, seals planSeals) ([]planItem, error) {
	if s.d.Settings == nil {
		return nil, errNoTable
	}
	p := &planner{
		ctx: adminOf(ctx), tx: tx, d: s.d, f: f, seals: seals,
		stores: map[string][16]byte{}, namespaces: map[string]entity.NamespaceID{},
		users: map[string]entity.PrincipalID{}, groups: map[string]entity.PrincipalID{}, shares: map[string]entity.ShareID{},
		planned: map[string]string{},
	}
	for _, step := range []func() error{p.nodeScope, p.marked, p.planStores, p.planNamespaces, p.planIDSourceFirst, p.planUsers, p.planGroups, p.planShares, p.planGrants, p.planQuotas, p.planSettings, p.recheckSpan} {
		if err := step(); err != nil {
			return nil, err
		}
	}
	return p.items, nil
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
	items      []planItem
	planned    map[string]string // the declaring name of each record planned, by kind and reference
	numbered   []numbered        // each user and group the plan created or replaced, for recheckSpan
	sourceDone bool              // identity.id_source planned by planIDSourceFirst
}

// numbered is a principal the plan wrote, under its item, with the
// spellings it held before the plan, nil for one the plan created.
type numbered struct {
	item string
	p    entity.Principal
	was  entity.ProtocolIDs
}

// settingMark is the declaring name a mark gives the setting of key at the
// scope the file states it under, at: "settings", "nodes.<id>.settings",
// "stores.<name>.settings" or "shares.<name>.settings".
func settingMark(at, key string) string { return at + "." + key }

// nodeScope refuses, invalid, settings declared at a node other than the
// one applying the file, or at a key naming no node ID: a file's
// node-scoped records are its reader's.
func (p *planner) nodeScope() error {
	own := idString(p.d.Node)
	for _, k := range slices.Sorted(maps.Keys(p.f.Nodes)) {
		if id, err := entity.ParseShareID(k); err != nil || entity.NodeID(id) != p.d.Node {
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
			if name, ok := storeOfMark(st.Managed.Name, storeEndpoint); found && ok {
				p.stores[name] = scope.ID
			}
		}
	}
	return nil
}

// adminOf is ctx, its caller judged as an admin, keeping its principal:
// how an apply's writes are judged.
func adminOf(ctx context.Context) context.Context {
	c, _ := auth.CallerFrom(ctx)
	c.Role = entity.RoleAdmin
	return auth.With(ctx, c)
}

// storeOfMark is the store's declaring name in mark, the mark of the
// setting of key at a store's scope, "stores.<name>.settings.<key>"; false
// for a mark of another form.
func storeOfMark(mark, key string) (string, bool) {
	name, pre := strings.CutPrefix(mark, "stores.")
	name, suf := strings.CutSuffix(name, ".settings."+key)
	return name, pre && suf
}

// settingRefAt is the scope and key a setting's reference names, false for
// a reference of another form; see entity.SettingRef.
func settingRefAt(r entity.ResourceRef) (entity.SettingScope, string, bool) {
	if len(r.ID) == 0 {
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

// add records an item of the plan, refusing it, invalid, when another item
// of the file already planned its record: two names the store folds to one,
// such as Carol and carol, declare one record twice.
func (p *planner) add(item, name string, action planAction, ref entity.ResourceRef, createOnly ...CreateOnlyField) error {
	key := ref.Kind.String() + string(ref.ID)
	if other, ok := p.planned[key]; ok {
		return &planRefusal{reason: reasonInvalid, item: item, err: errors.New("declares the record " + strconv.Quote(other) + " declares")}
	}
	p.planned[key] = name
	p.items = append(p.items, planItem{item: item, name: name, action: action, ref: ref, createOnly: createOnly})
	return nil
}

// recordRef is the reference of the record of kind and id.
func recordRef(kind entity.ResourceKind, id [16]byte) entity.ResourceRef {
	return entity.ResourceRef{Kind: kind, ID: id[:]}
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
// file, by the reason its problem names; an error of the store itself, one
// the API answers 5xx other than unavailable, is returned as it is.
func judged(item string, err error) error {
	if err == nil {
		return nil
	}
	pr, ok := problemOf(err)
	switch {
	case !ok, pr.Status >= http.StatusInternalServerError && pr.Code != apiv1.CodeUnavailable:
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

// replacing is the merge patch that turns the stored value old into want,
// as the store's patch merges a setting's value: each member of an object
// old holds and want does not, at any depth, removed by a null.
func replacing(old, want json.RawMessage) (json.RawMessage, error) {
	o, err := decodeAny(old)
	if err != nil {
		return want, nil // a stored value that is no JSON is replaced whole
	}
	w, err := decodeAny(want)
	if err != nil {
		return nil, &fieldError{detail: err.Error()}
	}
	return json.Marshal(replacingValue(o, w))
}

func replacingValue(old, want any) any {
	om, oObj := old.(map[string]any)
	wm, wObj := want.(map[string]any)
	if !oObj || !wObj {
		return want
	}
	out := make(map[string]any, len(wm))
	for k, v := range wm {
		out[k] = replacingValue(om[k], v)
	}
	for k := range om {
		if _, kept := wm[k]; !kept {
			out[k] = nil
		}
	}
	return out
}

// secret reports whether key names a secret, which the file states only by
// reference and the plan writes only from what its caller sealed.
func (p *planner) secret(key string) bool {
	_, named := p.d.Settings.SecretKind(key)
	return named
}

// planStores creates each declared store its source does not mark yet, or
// patches the one it marks to the file's settings: each setting the file
// states written, its value as a patch that removes the members the file
// dropped, and each the store holds and the file no longer states removed
// by an explicit null, since the store's patch merges. A setting naming a
// secret, its credential aside, is written after, through the settings
// resource's own write, from the version its caller sealed.
//
// ponytail: a store's settings are listed outside the transaction, as
// scopeSettings's are, with the same window.
func (p *planner) planStores() error {
	for _, name := range slices.Sorted(maps.Keys(p.f.Stores)) {
		item, st, at := "stores."+name, p.f.Stores[name], "stores."+name+".settings"
		plain, secrets := map[string]json.RawMessage{}, map[string]json.RawMessage{}
		for k, v := range st.Settings {
			if p.secret(k) {
				secrets[k] = v
			} else {
				plain[k] = v
			}
		}
		sec, sealed := p.seals[settingMark(at, storeCredential)]
		id, found := p.stores[name]
		if !found {
			step := sealedStore{id: entity.NewShareID()}
			switch {
			case sealed:
				step = sealedStore{id: sec.Owner.Scope.ID, sealed: &sec}
			case st.Credential != nil:
				return fmt.Errorf("api: %s: its credential is sealed before the plan", item)
			}
			if _, _, err := createStore(p.ctx, p.tx, coreIn(p, [16]byte{}, "", storeDoc{apiv1.StoreSpec{Settings: plain}}, step, 0)); err != nil {
				return judged(item, err)
			}
			p.stores[name] = step.id
			if err := p.add(item, name, planCreate, recordRef(entity.ResourceRemoteStore, step.id)); err != nil {
				return err
			}
			keys := slices.Collect(maps.Keys(plain))
			if sealed {
				keys = append(keys, storeCredential)
			}
			if err := p.storeSettings(at, step.id, keys, planCreate, secrets); err != nil {
				return err
			}
			continue
		}
		had, err := scopeSettings(p.ctx, p.d.Store, storeScope(id))
		if err != nil {
			return err
		}
		patch := map[string]json.RawMessage{}
		for k, v := range plain {
			old, ok := had[k]
			if ok && jsonEqual(old.Value, v) {
				continue
			}
			if patch[k] = v; ok {
				if patch[k], err = replacing(old.Value, v); err != nil {
					return judged(settingMark(at, k), err)
				}
			}
		}
		for k := range had {
			if _, stated := st.Settings[k]; !stated && k != storeCredential && k != storeEscrowed {
				patch[k] = json.RawMessage("null")
			}
		}
		action := planUnchanged
		if len(patch) > 0 || sealed {
			action = planReplace
			// The body states a credential so the patch reads as keeping the
			// one the store holds, unless the caller sealed another.
			body := storeDoc{apiv1.StoreSpec{Settings: plain, Credential: &apiv1.StoreCredential{}}}
			step := storePatch{settings: patch, had: had}
			if sealed {
				step.cred = &sealedSecret{Secret: sec}
			}
			if _, _, err := patchStore(p.ctx, p.tx, coreIn(p, id, "", body, step, 0)); err != nil {
				return judged(item, err)
			}
		}
		if err := p.add(item, name, action, recordRef(entity.ResourceRemoteStore, id)); err != nil {
			return err
		}
		keys := slices.Collect(maps.Keys(plain))
		if _, ok := had[storeCredential]; ok || sealed {
			keys = append(keys, storeCredential)
		}
		for _, k := range keys {
			a := planUnchanged
			if _, ok := patch[k]; ok {
				a = createdOr(had[k].Generation != 0)
			}
			if err := p.add(settingMark(at, k), settingMark(at, k), a, entity.SettingRef(storeScope(id), k)); err != nil {
				return err
			}
		}
		if err := p.storeSettings(at, id, nil, action, secrets); err != nil {
			return err
		}
	}
	return nil
}

// storeSettings records an item for each of keys, a setting the store's
// own write wrote at the store's scope, with action, and writes each of
// secrets there through the settings resource's write, recording its item.
func (p *planner) storeSettings(at string, id [16]byte, keys []string, action planAction, secrets map[string]json.RawMessage) error {
	slices.Sort(keys)
	for _, k := range keys {
		if err := p.add(settingMark(at, k), settingMark(at, k), action, entity.SettingRef(storeScope(id), k)); err != nil {
			return err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(secrets)) {
		if err := p.settingItem(settingMark(at, k), storeScope(id), k, secrets[k]); err != nil {
			return err
		}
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
			_, wrote, err := createNamespace(p.ctx, p.tx, coreIn(p, [16]byte{}, "", namespaceDoc{spec}, namespaceStep{id: entity.NewNamespaceID()}, 0))
			if err != nil {
				return judged(item, err)
			}
			// decision: a plan runs in one transaction its caller commits, and a
			// namespace's keys are made outside any transaction before its
			// record commits, so while the node makes keys, a remote store
			// composed, a plan creates no namespace rather than commit one
			// without them; the item's own checks run first, and the refusal
			// leaves the transaction uncommitted. It holds for as long as the
			// remote tier is composed, so it is final and a caller must not
			// retry it. With none composed a create makes no keys, as a
			// POST's does. Withdrawn once the apply makes a namespace's keys
			// before its transaction, or the node's reconcile makes them.
			if p.d.Keys != nil && p.d.Keys.MakesKeys() {
				return judged(item, errPlanNamespaceKeys)
			}
			p.namespaces[name] = entity.NamespaceID(wrote)
			if err := p.add(item, name, planCreate, recordRef(entity.ResourceNamespace, wrote)); err != nil {
				return err
			}
			for _, k := range slices.Sorted(maps.Keys(spec.Settings)) {
				if err := p.add(settingMark(item+".settings", k), settingMark(item+".settings", k), planCreate, entity.SettingRef(namespaceScope(wrote), k)); err != nil {
					return err
				}
			}
			continue
		}
		n, _, err := p.tx.Namespace(id)
		if err != nil {
			return err
		}
		var createOnly []CreateOnlyField
		if n.Store != st {
			createOnly = append(createOnly, CreateOnlyField{"spec.store", idString(st), idString(n.Store)})
		}
		if err := p.add(item, name, planUnchanged, recordRef(entity.ResourceNamespace, id), createOnly...); err != nil {
			return err
		}
		at := len(p.items) - 1
		changed, err := p.scopeSettings(item+".settings", namespaceScope(id), ns.Settings)
		if err != nil {
			return err
		}
		p.items[at].action = actionOf(changed, createOnly)
	}
	return nil
}

// actionOf is a found record's action: replaced when it changed, else
// create-only-differs when a field set at its creation differs, else
// unchanged.
func actionOf(changed bool, createOnly []CreateOnlyField) planAction {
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
// it, each stated recording its item. It reports whether it wrote any.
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
		before := len(p.items)
		if err := p.settingItem(settingMark(at, k), scope, k, values[k]); err != nil {
			return false, err
		}
		changed = changed || p.items[before].action != planUnchanged
	}
	for _, k := range slices.Sorted(maps.Keys(had)) {
		if _, stated := values[k]; stated {
			continue
		}
		if err := deleteSettings(p.ctx, p.d, p.tx, scope, []string{k}); err != nil {
			return false, judged(settingMark(at, k), err)
		}
		changed = true
	}
	return changed, nil
}

// settingItem puts value at scope's key unless the row holds it already,
// judged through the settings resource's write core, and records its item
// under name. A key only a resource's own route writes is refused, as its
// route refuses it. A key naming a secret writes the version its caller
// sealed under name, and is unchanged when none was sealed and the row
// exists.
func (p *planner) settingItem(name string, scope entity.SettingScope, key string, value json.RawMessage) error {
	if via, ok := ownKeys[key]; ok {
		return &planRefusal{reason: reasonInvalid, item: name, err: errors.New("written by " + via)}
	}
	row, held, err := p.tx.Setting(scope, key)
	if err != nil {
		return err
	}
	step := settingStep{scope: scope}
	if p.secret(key) {
		sec, sealed := p.seals[name]
		switch {
		case !sealed && held:
			return p.add(name, name, planUnchanged, entity.SettingRef(scope, key))
		case !sealed:
			return fmt.Errorf("api: %s: a secret's value is sealed before the plan", name)
		}
		step.secret, step.fresh = sec, !held
	}
	if !step.sealed() && held && jsonEqual(row.Value, value) {
		return p.add(name, name, planUnchanged, entity.SettingRef(scope, key))
	}
	if _, _, err := putSettingDoc(p.ctx, p.tx, coreIn(p, scope.ID, key, settingDoc{apiv1.SettingSpec{Value: value}}, step, row.Generation)); err != nil {
		return judged(name, err)
	}
	return p.add(name, name, createdOr(held), entity.SettingRef(scope, key))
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
				if err := p.add(item, name, planUnchanged, recordRef(entity.ResourceUser, u.Principal.ID)); err != nil {
					return err
				}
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
		p.numbered = append(p.numbered, numbered{item, entity.Principal{Kind: entity.PrincipalUser, ID: entity.PrincipalID(wrote)}, u.IDs})
		if err := p.add(item, name, action, recordRef(entity.ResourceUser, wrote)); err != nil {
			return err
		}
	}
	return nil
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
				if err := p.add(item, name, planUnchanged, recordRef(entity.ResourceGroup, g.Principal.ID)); err != nil {
					return err
				}
				continue
			}
			action, write = planReplace, putGroup
		}
		_, wrote, err := write(p.ctx, p.tx, coreIn(p, g.Principal.ID, "", groupDoc{sp}, struct{}{}, g.Generation))
		if err != nil {
			return judged(item, err)
		}
		p.groups[name] = entity.PrincipalID(wrote)
		p.numbered = append(p.numbered, numbered{item, entity.Principal{Kind: entity.PrincipalGroup, ID: entity.PrincipalID(wrote)}, g.IDs})
		if err := p.add(item, name, action, recordRef(entity.ResourceGroup, wrote)); err != nil {
			return err
		}
	}
	return nil
}

// principal resolves a grant's or a quota's principal by the kind it names:
// the user or group the file declares under that name, else the store's.
//
// decision: a directory principal is resolved as any other, by the name of
// the record it holds, so one the directory has not yet resolved to a
// record is unresolved, as a name nothing holds is: the plan asks no
// directory. Withdraw this if a file may name a directory principal by its
// directory name, which would need the directory asked before the
// transaction.
func (p *planner) principal(item string, n principalName) (entity.Principal, error) {
	if n.User != "" {
		if id, ok := p.users[n.User]; ok {
			return userAt(id), nil
		}
		u, ok, err := p.tx.UserNamed(n.User)
		if err != nil || !ok {
			return entity.Principal{}, orRefusal(err, unresolved(item, principalText(n)))
		}
		return u.Principal, nil
	}
	if id, ok := p.groups[n.Group]; ok {
		return groupAt(id), nil
	}
	g, ok, err := p.tx.GroupNamed(n.Group)
	if err != nil || !ok {
		return entity.Principal{}, orRefusal(err, unresolved(item, principalText(n)))
	}
	return g.Principal, nil
}

// orRefusal is err, or refusal when err is nil.
func orRefusal(err, refusal error) error {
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
			if err := p.add(item, name, planCreate, recordRef(entity.ResourceShare, wrote)); err != nil {
				return err
			}
			continue
		}
		p.shares[name] = cur.ID
		var createOnly []CreateOnlyField
		if idString(ns) != namespaceOf(cur) {
			createOnly = append(createOnly, CreateOnlyField{"spec.namespace", idString(ns), namespaceOf(cur)})
		}
		f, ok := foldOf(sh.CaseSensitivity)
		if !ok {
			return &planRefusal{reason: reasonInvalid, item: item + ".case_sensitivity", err: errors.New("sensitive or insensitive")}
		}
		if f != cur.Fold {
			createOnly = append(createOnly, CreateOnlyField{"spec.case_sensitivity", caseOf(f), caseOf(cur.Fold)})
		}
		changed := sh.Path != cur.Path
		if changed {
			spec := specOf(cur)
			spec.Path = sh.Path
			if _, _, err := patchShare(p.ctx, p.tx, coreIn(p, cur.ID, "", shareDoc{spec}, struct{}{}, cur.Generation)); err != nil {
				return judged(item, err)
			}
		}
		if err := p.add(item, name, actionOf(changed, createOnly), recordRef(entity.ResourceShare, cur.ID), createOnly...); err != nil {
			return err
		}
	}
	return nil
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
		return entity.ShareID{}, orRefusal(err, unresolved(item, "share "+strconv.Quote(name)))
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
			action := planUnchanged
			if !found || cur.Access.String() != g.Access {
				if _, _, err := putGrant(p.ctx, p.tx, coreIn(p, share, idString(pr.ID), grantDoc{g.GrantSpec}, struct{}{}, cur.Version)); err != nil {
					return judged(item, err)
				}
				action = createdOr(found)
			}
			if err := p.add(item, name, action, ref); err != nil {
				return err
			}
			p.items[len(p.items)-1].principal = pr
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
	action := planUnchanged
	if have := quotaSpecOf(cur); found && have != spec || !found && spec != (apiv1.QuotaSpec{}) {
		if _, _, err := putQuota(p.ctx, p.tx, coreIn(p, share, sub, quotaDoc{spec}, struct{}{}, cur.Version)); err != nil {
			return judged(item, err)
		}
		action = createdOr(found)
	}
	if err := p.add(item, name, action, ref); err != nil {
		return err
	}
	p.items[len(p.items)-1].principal = pr
	return nil
}

// planIDSourceFirst plans the file's identity.id_source first, before its
// principals and its other settings, so every rule that reads the source,
// the span rule on a principal and the directory schema and id_range rules,
// reads the file's own value in tx: a file turning sssd off, or moving its
// span, is not judged against the stored source. A source other than sssd
// is always planned first. A file setting sssd is planned first only if the
// write is accepted against the directory keys and id_range stored; a
// refused one is planned in its sorted place instead, after the file's own
// values of those keys, and recheckSpan judges its principals after it.
// Either way the end state is judged: once sssd is in tx, each later write
// of a key its rules read runs them against it.
//
// decision: the sorted place judges sssd on the file's end state because
// every other key its rules read, identity.directory.* and
// identity.id_range, sorts before identity.id_source. Plan it after the
// other settings if a key its rules read ever sorts after it. A file whose
// span and id_range swap places is refused in both orders, and is applied
// in two files.
func (p *planner) planIDSourceFirst() error {
	raw, ok := p.f.Settings[identity.IDSourceSetting]
	if !ok {
		return nil
	}
	var v struct {
		Source string `json:"source"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	err := p.settingItem(settingMark("settings", identity.IDSourceSetting), entity.SettingScope{Kind: entity.ScopeInstallation}, identity.IDSourceSetting, raw)
	var refused *planRefusal
	if v.Source == identity.SourceSSSD && errors.As(err, &refused) {
		return nil
	}
	p.sourceDone = err == nil
	return err
}

// recheckSpan runs the span rule and the directory-principal number guard
// again on each user and group the plan created or replaced, once the file's
// settings are planned: a file that
// turns identity.id_source to sssd is judged after its principals, so their
// own writes judged them against the source stored before the file.
func (p *planner) recheckSpan() error {
	for _, n := range p.numbered {
		var ids entity.ProtocolIDs
		if n.p.Kind == entity.PrincipalGroup {
			g, _, err := p.tx.Group(n.p)
			if err != nil {
				return err
			}
			ids = g.IDs
		} else {
			u, _, err := p.tx.User(n.p)
			if err != nil {
				return err
			}
			ids = u.IDs
		}
		if err := judged(n.item, refuseLocalInSpan(p.tx, n.was, ids)); err != nil {
			return err
		}
		if err := judged(n.item, refuseDirNumber(p.tx, n.was, ids)); err != nil {
			return err
		}
	}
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
			if sc.scope.Kind == entity.ScopeInstallation && k == identity.IDSourceSetting && p.sourceDone {
				continue
			}
			if err := p.settingItem(settingMark(sc.at, k), sc.scope, k, sc.settings[k]); err != nil {
				return err
			}
		}
	}
	return nil
}
