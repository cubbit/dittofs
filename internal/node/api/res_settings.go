package api

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cubbit/dittofs/internal/node/api/auth"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// settingsTable is the settings table the node hands in: the components'
// validators, by key prefix, which judge a setting's write inside its
// transaction, the codec that records a namespace's bound settings, and the
// declaration of which keys name a secret, which the write and the read of
// such a key follow.
type settingsTable interface {
	Check(tx entity.ControlPlaneTx, caller entity.APIRole, w settings.Write, holds settings.HoldsContent) error
	Bound(rows []entity.Setting) ([]byte, error)
	SecretKind(key string) (entity.SecretKind, bool)
	RequiredAt(kind entity.ScopeKind) []string
}

var _ settingsTable = settings.Table{}

// componentError is a write a component refused, naming the field it
// refused, the rule it broke when the component names one, and, in text for
// a person, what refused it; the component's error is what the problem table
// answers.
type componentError struct {
	field, rule, detail string
	err                 error
}

func (e *componentError) Error() string { return e.field + ": " + e.err.Error() }
func (e *componentError) Unwrap() error { return e.err }

// refusedKey is the write of key refused by the settings table with err,
// naming the rule it broke when err is the table's refusal of a value. Its
// field is the key the refusal itself names, the first of several: the write
// of one key judges its whole section, so the key at fault may be another,
// a required key the record omits or the member a section's rule refused.
// A refusal naming only the section key sits under stays under key, the one
// change the write made, unless whole says the write is one of a record's,
// where key is only the first judged. An error naming no key is answered
// under key.
func refusedKey(key string, err error, whole bool) error {
	rule := settings.Rule(err)
	detail := "refused by the settings table"
	if rule != "" {
		detail += ": " + rule
	}

	for _, named := range settings.Refusals(err) {
		if whole || !strings.HasPrefix(key, named+".") {
			key = named
		}
		break // the first refusal names the field
	}

	return &componentError{field: key, rule: rule, detail: detail, err: err}
}

// errNoTable refuses a settings-backed write on a node that hands in no
// settings table.
var errNoTable = &refusal{
	code:   apiv1.CodeUnavailable,
	detail: "the node holds no settings table to judge the write with",
}

// checkSetting judges the write w builds for the caller ctx carries through
// the table d holds, inside tx, a refusal naming the key the table refused,
// or key when it names none; whole is true for a write judged as one of a
// record's. w runs only once a table is handed in; without one the write is refused, so no setting is
// written by a table no component declared.
func checkSetting(ctx context.Context, d Deps, tx entity.ControlPlaneTx, key string, whole bool, w func() settings.Write) error {
	if d.Settings == nil {
		return errNoTable
	}
	c, _ := auth.CallerFrom(ctx)
	if err := d.Settings.Check(tx, c.Role, w(), contentIn(tx)); err != nil {
		return refusedKey(key, err, whole)
	}
	return nil
}

// contentIn answers whether the scope holds content, read through tx, the
// write's own transaction, so a write of content under a bound change
// conflicts with it.
//
// decision: a remote store holds content while a namespace names it, read
// tracked, and a namespace never reads empty: once its last share is
// removed it still holds blocks until GC drains them, and a Target or
// chunking key changed then makes that content unreachable, which RFC 13
// §5.1 refuses.
//
// decision: a share's scope answers that it holds content too, since the
// transaction reads no share's files and a bound setting never fails open:
// the change is refused as a bound setting's, 409 bound_setting naming its
// key, on an empty share as on a full one, wider than the rule it guards. No
// section the node declares holds a share-scope bound key. Withdrawn once
// the store records a share's content where the write's transaction reads
// it, so an empty share's bound key can change. Every other kind holds no
// content a read can name and no bound key, so it answers an error.
//
// Two windows stay open until the store records a scope's content, read in
// the write's transaction as RFC 13's HoldsContent describes. A namespace's
// bound settings stay refused for its whole life, wider than the rule it
// guards: once the drain is readable in the transaction, a namespace holds
// content while a share names it or its drain is unfinished. And a store
// reads empty once its last namespace's record is deleted, while GC still
// drains that namespace's blocks in it, because the record goes at once
// with the delete; that window exposes only a store's bound keys other
// than its location ones, since the base refuses a location change with or
// without content, and it closes with the same change, the record kept
// under its drain mark so that the name read stays true until the drain
// ends. Withdrawn when the drain is readable in the transaction.
func contentIn(tx entity.ControlPlaneTx) settings.HoldsContent {
	return func(scope entity.SettingScope) (bool, error) {
		switch scope.Kind {
		case entity.ScopeRemote:
			return tx.StoreNamed(scope.ID)
		case entity.ScopeNamespace, entity.ScopeShare:
			return true, nil
		default:
			return false, fmt.Errorf(
				"settings: nothing answers whether a %s scope holds content", scope.Kind)
		}
	}
}

// putSettings writes each of values at scope, in key order, each judged by
// the settings table first, under the generation tx reads it at.
func putSettings(ctx context.Context, d Deps, tx entity.ControlPlaneTx, scope entity.SettingScope, values map[string]json.RawMessage) error {
	for _, k := range slices.Sorted(maps.Keys(values)) {
		old, _, err := tx.Setting(scope, k)
		if err != nil {
			return err
		}
		if _, err := putSetting(ctx, d, tx, entity.Setting{Scope: scope, Key: k, Value: values[k]}, old.Generation); err != nil {
			return err
		}
	}
	return nil
}

// putSetting writes s under expect, judged by the settings table first, and
// returns its new generation.
func putSetting(ctx context.Context, d Deps, tx entity.ControlPlaneTx, s entity.Setting, expect uint64) (uint64, error) {
	if err := checkSetting(ctx, d, tx, s.Key, false, func() settings.Write { return settings.Put(s) }); err != nil {
		return 0, err
	}
	return tx.PutSetting(s, expect)
}

// createSettings writes every row of values at scope, then judges each as a
// put in key order once the record they belong to is whole in the
// transaction. A key a section at the scope requires and the create leaves
// out is judged too, as its removal, so a section the create sends no key of
// still refuses the record that omits it.
//
// decision: a create is judged as one record, not key by key: RFC 13 §4.2
// refuses the record that omits a required setting, so one that sends a
// required key and leaves another out is refused whichever key its write
// would be judged by, and a refusal names the key the table refused, never
// the key whose write happened to be judged first. The rows are
// written first, and every judged write sees its own row, so the gates that
// compare a value against the one stored read the record as it would be
// committed. A refused create commits nothing, since it all runs in the
// write's transaction.
func createSettings(
	ctx context.Context,
	d Deps,
	tx entity.ControlPlaneTx,
	scope entity.SettingScope,
	values map[string]json.RawMessage,
) error {
	for _, k := range slices.Sorted(maps.Keys(values)) {
		s := entity.Setting{Scope: scope, Key: k, Value: values[k]}
		if _, err := tx.PutSetting(s, 0); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(values)) {
		s := entity.Setting{Scope: scope, Key: k, Value: values[k]}
		if err := checkSetting(ctx, d, tx, k, true, func() settings.Write {
			return settings.Put(s)
		}); err != nil {
			return err
		}
	}

	if d.Settings == nil {
		return nil
	}

	for _, k := range d.Settings.RequiredAt(scope.Kind) {
		if _, sent := values[k]; sent {
			continue
		}

		if err := checkSetting(ctx, d, tx, k, true, func() settings.Write {
			return settings.Delete(scope, k)
		}); err != nil {
			return err
		}
	}

	return nil
}

// deleteSetting removes key's value at scope under expect, judged by the
// settings table first.
//
// ponytail: a key naming a secret removes only its row here, and the
// secret's sealed versions outlive it, since the secret provider's Delete
// takes no transaction; delete them in this one once it does, as the API's
// other secret deletes will.
func deleteSetting(ctx context.Context, d Deps, tx entity.ControlPlaneTx, scope entity.SettingScope, key string, expect uint64) error {
	if err := checkSetting(ctx, d, tx, key, false, func() settings.Write { return settings.Delete(scope, key) }); err != nil {
		return err
	}
	return tx.DeleteSetting(scope, key, expect)
}

// deleteSettings removes each of keys at scope, each judged by the settings
// table first, under the generation tx reads it at; a key already gone is
// left.
func deleteSettings(ctx context.Context, d Deps, tx entity.ControlPlaneTx, scope entity.SettingScope, keys []string) error {
	for _, k := range keys {
		old, ok, err := tx.Setting(scope, k)
		if err != nil {
			return err
		}

		if !ok {
			continue
		}
		if err := deleteSetting(ctx, d, tx, scope, k, old.Generation); err != nil {
			return err
		}
	}
	return nil
}

// removeScope deletes each of keys at scope without judging any change: the
// removal of the scope that holds them, not a change of one setting at a
// time.
//
// decision: a deleted store's or namespace's rows are not checked, since the
// scope removed holds no record an effective value could guard, and the
// route's own role check authorized the removal (RFC 13's Check judges a
// change, never a scope's removal). A setting whose removal needs a check of
// its own, a secret's version that outlives its setting among them, would
// overturn this.
func removeScope(tx entity.ControlPlaneTx, scope entity.SettingScope, keys []string) error {
	for _, k := range keys {
		old, ok, err := tx.Setting(scope, k)
		if err != nil {
			return err
		}

		if !ok {
			continue
		}

		if err := tx.DeleteSetting(scope, k, old.Generation); err != nil {
			return err
		}
	}

	return nil
}

// scopeSettings is every setting at scope, by key, read outside any write.
func scopeSettings(ctx context.Context, st reads, scope entity.SettingScope) (map[string]entity.Setting, error) {
	out := map[string]entity.Setting{}
	for s, err := range st.Settings(ctx, scope) {
		if err != nil {
			return nil, err
		}
		out[s.Key] = s
	}
	return out, nil
}

// settingKeys is the keys of every setting at the scope rq's path names,
// read before the write as its pre-write step, for a write that removes
// them all: a write's transaction reads a setting by its key only.
func settingKeys(scope func([16]byte) entity.SettingScope) func(context.Context, request[none]) ([]string, error) {
	return func(ctx context.Context, rq request[none]) ([]string, error) {
		if rq.d.Store == nil {
			return nil, errNoStore
		}
		all, err := scopeSettings(ctx, rq.d.Store, scope(rq.ID))
		return slices.Sorted(maps.Keys(all)), err
	}
}

// settingDoc is a setting as its PUT carries it: its spec alone.
type settingDoc struct {
	Spec apiv1.SettingSpec `json:"spec"`
}

// settingScopes are the scopes a setting is written at, each with the path
// of its collection, the right its writes ask, the scope its path's ID
// names, and, for a scope of a record, whether that record exists, read in
// the write's transaction, so no setting is written for a node, namespace,
// store or share that has none. A share being removed or retired is refused
// stale there, before the table judges the write.
var settingScopes = []struct {
	path   string
	right  auth.Right
	scope  func([16]byte) entity.SettingScope
	exists func(tx entity.ControlPlaneTx, id [16]byte) (bool, error)
}{
	{"/api/v1/settings", auth.Stores, scopeOf(entity.ScopeInstallation), nil},
	{"/api/v1/nodes/{id}/settings", auth.Stores, scopeOf(entity.ScopeNode), func(tx entity.ControlPlaneTx, id [16]byte) (bool, error) {
		_, ok, err := tx.Node(entity.NodeID(id))
		return ok, err
	}},
	{"/api/v1/namespaces/{id}/settings", auth.Stores, scopeOf(entity.ScopeNamespace), func(tx entity.ControlPlaneTx, id [16]byte) (bool, error) {
		_, ok, err := tx.Namespace(entity.NamespaceID(id))
		return ok, err
	}},
	{"/api/v1/stores/{id}/settings", auth.Stores, scopeOf(entity.ScopeRemote), func(tx entity.ControlPlaneTx, id [16]byte) (bool, error) {
		_, ok, err := tx.Setting(storeScope(id), storeEndpoint)
		return ok, err
	}},
	{
		"/api/v1/shares/{id}/settings", auth.Shares, scopeOf(entity.ScopeShare),
		func(tx entity.ControlPlaneTx, id [16]byte) (bool, error) {
			return tx.ShareLive(entity.ShareID(id))
		},
	},
}

func scopeOf(k entity.ScopeKind) func([16]byte) entity.SettingScope {
	return func(id [16]byte) entity.SettingScope { return entity.SettingScope{Kind: k, ID: id} }
}

// ownKeys are the keys only a resource's own route writes, each with the
// route that does: a store is created with its endpoint and its material
// provider and its PATCH changes them, a store's escrow passes are written
// by verify-escrow alone, and a store's credential's and the keytab's
// references are each written with the secret they name, after their
// route's checks.
var ownKeys = map[string]string{
	storeEndpoint:   "PATCH /api/v1/stores/{id}",
	storeCredential: "PUT /api/v1/stores/{id}/credential",
	storeMaterials:  "PATCH /api/v1/stores/{id}",
	storeEscrowed:   "POST /api/v1/stores/{id}:verify-escrow",
	keytabKey:       "PUT /api/v1/installation/keytab",
}

// maxSettingKey is the longest setting key a route takes.
const maxSettingKey = 255

// settingRoutes are the generic setting resource's rows at every scope: a
// setting read, put and deleted by its key, {sub}, below its scope's path.
// A put states the value; a delete removes the record, so the wider
// scope's value or the default is effective. Every write is judged by the
// settings table, and refused 404 for a record of a scope that does not
// exist, and 400 for a key only a resource's own route writes. A write of
// the installation's identity.ntlm also runs the rule for turning NTLM back
// on, and answers 202 with the NT-hash deletion it starts; one of its
// identity.netbios_name is refused 409 joined while the installation is
// joined. A
// share-scoped setting of a share being removed or retired is refused
// stale, ahead of the table.
func settingRoutes() []route {
	var out []route
	for _, sc := range settingScopes {
		// An installation setting's put may start the NT-hash deletion,
		// which identity.ntlm's rule starts; a delete turns NTLM on, which
		// starts none.

		// Each method takes its own sentence: a put of a key naming a
		// secret states its value while a delete and a get take none, and a
		// get answers the secret's reference and version.
		var may apiv1.OpKind

		var desc, getDesc, putDesc string

		if sc.path == "/api/v1/settings" {
			may = apiv1.OpNTHashDelete
			desc = "A write of " + auth.NTLMKey + " takes the admin role, whatever " +
				"x-dittofs-role names for every other key."
			putDesc = desc + " A key the settings table declares a secret's " +
				"reference takes its value as a JSON string, seals it, and holds " +
				"the secret's reference and version, never its value."
			getDesc = "A key the settings table declares a secret's reference answers " +
				"the secret's reference and version, never its value."
		}
		// The key is the audit target, which an index key holds, so it is
		// bounded before any record is written for it.
		target := func(id [16]byte, key string) ([]byte, error) {
			if key == "" || len(key) > maxSettingKey || !utf8.ValidString(key) {
				return nil, &fieldError{field: "key", detail: "a setting's key is valid UTF-8 of 1 to " + strconv.Itoa(maxSettingKey) + " bytes"}
			}
			return entity.SettingRef(sc.scope(id), key).ID, nil
		}
		w := writing[settingDoc]{
			kind: entity.ResourceSetting, raises: true,
			keyedSecret: func(d Deps, sub, path string) bool {
				if path != "spec.value" || d.Settings == nil {
					return false
				}

				_, named := d.Settings.SecretKind(sub)

				return named
			},
			read: func(tx entity.ControlPlaneTx, id [16]byte, key string) (settingDoc, uint64, bool, error) {
				if via, ok := ownKeys[key]; ok {
					return settingDoc{}, 0, false, &fieldError{field: key, detail: "written by " + via}
				}
				if sc.exists != nil {
					if ok, err := sc.exists(tx, id); err != nil || !ok {
						if err == nil {
							err = errNotFound
						}
						return settingDoc{}, 0, false, err
					}
				}
				s, ok, err := tx.Setting(sc.scope(id), key)
				return settingDoc{apiv1.SettingSpec{Value: s.Value}}, s.Generation, ok, err
			},
			// A setting is managed by its own mark, and one at a managed
			// store's or namespace's scope by that record's: a provisioning
			// file declares the record's whole spec, its settings included,
			// so a key it leaves out holds its default. A share's settings
			// are not its spec, so each keeps its own mark.
			managed: func(tx entity.ControlPlaneTx, id [16]byte, key string) (entity.Managed, error) {
				scope := sc.scope(id)
				s, _, err := tx.Setting(scope, key)
				if err != nil || !s.Managed.IsZero() {
					return s.Managed, err
				}
				switch scope.Kind {
				case entity.ScopeRemote:
					return storeMark(tx, id, key)
				case entity.ScopeNamespace:
					n, _, err := tx.Namespace(entity.NamespaceID(id))
					return n.Managed, err
				}
				return entity.Managed{}, nil
			},
		}
		path := sc.path + "/{sub}"
		out = append(out,
			route{
				method: http.MethodGet, pattern: path, kind: entity.ResourceSetting,
				right: auth.View, target: target, sub: subSetting, desc: getDesc,
				serve: watch(settingRead(sc.scope)),
			},
			route{
				method: http.MethodPut, pattern: path, kind: entity.ResourceSetting,
				right: sc.right, mayStart: may, target: target, sub: subSetting, desc: putDesc,
				serve: write(w,
					func(ctx context.Context, rq request[settingDoc]) (settingStep, error) {
						return sealSetting(ctx, sc.scope(rq.ID), rq)
					}, routed(putSettingDoc)),
			},
			route{method: http.MethodDelete, pattern: path, kind: entity.ResourceSetting, right: sc.right, target: target, sub: subSetting, desc: desc, serve: write(tagsOf(w), nil,
				func(ctx context.Context, rq request[none], _ struct{}, tx entity.ControlPlaneTx) (none, [16]byte, error) {
					scope := sc.scope(rq.ID)
					if err := netbiosRule(tx, scope, rq.Sub); err != nil {
						return none{}, rq.ID, err
					}
					return none{}, rq.ID, ntlmWrite(ctx, tx, rq.start, scope, rq.Sub, func() error {
						return deleteSetting(ctx, rq.d, tx, scope, rq.Sub, rq.Expect)
					})
				})},
		)
	}
	return out
}

// settingStep is the settings resource's pre-write step's result: the scope
// the request's path names, and, for a key the table declares a secret's
// reference, the sealed version and whether the scope then held no row
// naming its reference, so the write re-reads the row against what the step
// saw.
type settingStep struct {
	scope  entity.SettingScope
	secret entity.Secret
	fresh  bool
}

// sealed reports whether the step sealed a version for the key the request
// named, false for a plain setting's write.
func (s settingStep) sealed() bool {
	return s.secret.ID != (entity.SecretRef{})
}

// sealSetting is the settings resource's pre-write step: a key the table
// declares a secret's reference takes its value as a JSON string, its UTF-8
// bytes sealed under the kind the table declares, the secret owned by the
// setting that names it, as the first version of a fresh reference when the
// scope holds no row, or the next version of the reference the row names
// (RFC 13 §7). The decoded value and its byte copy clear from the step on,
// on every path out, so a refusal clears them too; the read's raw body is
// write.go's own recorded decision to clear or leave, a keyed row leaving
// it. A key only a resource's own route writes is
// refused before anything is sealed, and a value that is no JSON string, or
// an empty one, is refused before anything is read of it; a node with no
// sealer is refused 503 before the row is read. Every other key, and a node
// that hands in no table, seals nothing here: the write's transaction gives
// those their answer, as it did before the step existed.
func sealSetting(
	ctx context.Context,
	scope entity.SettingScope,
	rq request[settingDoc],
) (settingStep, error) {
	step := settingStep{scope: scope}

	if rq.d.Settings == nil {
		return step, nil
	}

	kind, named := rq.d.Settings.SecretKind(rq.Sub)
	if !named {
		return step, nil
	}

	if via, ok := ownKeys[rq.Sub]; ok {
		return settingStep{}, &fieldError{field: rq.Sub, detail: "written by " + via}
	}

	v := rq.Body.Spec.Value

	defer clear(v)

	var s string

	if err := json.Unmarshal(v, &s); err != nil {
		return settingStep{}, &fieldError{
			field: "spec.value", detail: "a secret states its value as a JSON string",
		}
	}

	if s == "" {
		return settingStep{}, &fieldError{field: "spec.value", detail: "a secret states its value"}
	}

	if rq.d.Sealer == nil {
		return settingStep{}, errNoSealer
	}

	row, held, err := rq.d.Store.Setting(ctx, scope, rq.Sub)
	if err != nil {
		return settingStep{}, err
	}

	ref := entity.SecretRef(entity.NewShareID())

	step.fresh = true

	if held {
		stored, err := refFrom(row)
		if err != nil {
			return settingStep{}, err
		}

		ref, step.fresh = stored, false
	}

	owner := entity.SecretOwner{Scope: scope, Key: rq.Sub}

	// The byte copy of the decoded string clears too: the string itself is
	// immutable and stays for the collector.
	value := []byte(s)

	defer clear(value)

	if step.secret, err = rq.d.Sealer.Seal(ctx, kind, owner, ref, value, false); err != nil {
		return settingStep{}, err
	}

	return step, nil
}

// staleSeal refuses a write whose row changed between its step and its
// transaction: the sealed version would commit beside a row that no longer
// reads as the step read it, so the write is refused and the caller writes
// again.
func staleSeal(key string) error {
	return &componentError{
		field: key, detail: "the row changed since the value was sealed; write it again",
		err: vfserr.ErrStale,
	}
}

// putSettingDoc is the settings resource's PUT: a key the table declares a
// secret's reference writes the version its step sealed beside the row
// naming it, the row re-read in the transaction so one that changed since
// the step refuses the write, and the row judged by the settings table under
// the caller's role, so the reference names a version judged with the
// caller's own authority. Every other key writes its stated value under the
// write's own rules, unchanged.
func putSettingDoc(ctx context.Context, tx entity.ControlPlaneTx, in writeIn[settingDoc, settingStep]) (apiv1.Setting, [16]byte, error) {
	if !in.Step.sealed() {
		v := in.Body.Spec.Value
		if len(v) == 0 || string(v) == "null" {
			return apiv1.Setting{}, in.ID, &fieldError{
				field:  "spec.value",
				detail: "a put states the value; a DELETE resets the setting to its default",
			}
		}

		st := entity.Setting{Scope: in.Step.scope, Key: in.Sub, Value: v}

		if err := netbiosRule(tx, st.Scope, st.Key); err != nil {
			return apiv1.Setting{}, in.ID, err
		}

		var gen uint64

		err := ntlmWrite(ctx, tx, in.start, st.Scope, st.Key, func() (err error) {
			gen, err = putSetting(ctx, in.d, tx, st, in.Expect)

			return err
		})

		return apiv1.Setting{ID: in.Sub, Generation: gen, Spec: apiv1.SettingSpec{Value: v}},
			in.ID, err
	}

	row, ok, err := tx.Setting(in.Step.scope, in.Sub)
	if err != nil {
		return apiv1.Setting{}, in.ID, err
	}

	// The row re-read in the write's transaction must read as the step read
	// it: a row the scope gained since, or lost since, or pointed at
	// another reference, names a version the step sealed for none of it.
	switch {
	case ok == in.Step.fresh:
		return apiv1.Setting{}, in.ID, staleSeal(in.Sub)
	case ok:
		if r, err := refFrom(row); err != nil || r != in.Step.secret.ID {
			return apiv1.Setting{}, in.ID, staleSeal(in.Sub)
		}
	}

	if err := tx.PutSecret(in.Step.secret, in.Step.secret.Version-1); err != nil {
		return apiv1.Setting{}, in.ID, err
	}

	gen, err := putSetting(ctx, in.d, tx, entity.Setting{
		Scope: in.Step.scope,
		Key:   in.Sub,
		Value: refValue(in.Step.secret.ID),
	}, in.Expect)
	if err != nil {
		return apiv1.Setting{}, in.ID, err
	}

	ref, err := json.Marshal(apiv1.SecretRef{
		Ref: idString(in.Step.secret.ID), Version: in.Step.secret.Version,
	})
	if err != nil {
		return apiv1.Setting{}, in.ID, err
	}

	return apiv1.Setting{ID: in.Sub, Generation: gen, Spec: apiv1.SettingSpec{Value: ref}},
		in.ID, nil
}

// settingRead is GET of a setting at the scope its path names, its
// generation the ETag, with on how many nodes it is applied: those that
// have reconciled the settings generation through its last change. A key
// with no record at the scope is 404; ?wait= returns once its generation
// changes.
func settingRead(scope func([16]byte) entity.SettingScope) watching[apiv1.Setting] {
	return watching[apiv1.Setting]{
		read: func(ctx context.Context, d Deps, rq request[none]) (apiv1.Setting, error) {
			if d.Nodes == nil {
				return apiv1.Setting{}, errNoStore
			}

			s, ok, err := d.Store.Setting(ctx, scope(rq.ID), rq.Sub)
			if err != nil {
				return apiv1.Setting{}, err
			}
			if !ok {
				return apiv1.Setting{}, errNotFound
			}

			value := s.Value

			if d.Settings != nil {
				if _, named := d.Settings.SecretKind(rq.Sub); named {
					if value, err = secretRefValue(ctx, d, s); err != nil {
						return apiv1.Setting{}, err
					}
				}
			}

			pp := perPage{}
			if pp.statuses, err = d.Nodes.RegisteredStatuses(ctx); err != nil {
				return apiv1.Setting{}, err
			}
			a := pp.applied(entity.SettingRef(s.Scope, s.Key), s.Position, func(st entity.NodeStatus) uint64 { return st.Settings })

			return apiv1.Setting{
				ID: s.Key, Generation: s.Generation, Spec: apiv1.SettingSpec{Value: value},
				Status: apiv1.SettingStatus{Applied: &a}, Managed: managedOf(s.Managed),
			}, nil
		},
		tag: func(s apiv1.Setting) uint64 { return s.Generation },
		until: changes(func(first, now apiv1.Setting) bool {
			return first.Generation != now.Generation
		}),
	}
}

// secretRefValue is what a setting naming a secret answers as its value: the
// secret's reference and its current version, never the sealed value,
// as RFC 23 §4.2 reads it, "Secrets are never read. A secret-bearing field
// reads as its reference and version". A row naming no reference, or one
// naming no secret, is
// refused rather than answered, so a broken reference never reads as an
// empty secret.
func secretRefValue(ctx context.Context, d Deps, s entity.Setting) ([]byte, error) {
	ref, err := refFrom(s)
	if err != nil {
		return nil, err
	}

	sec, err := d.Store.Secret(ctx, ref, 0)
	if err != nil {
		return nil, err
	}

	return json.Marshal(apiv1.SecretRef{Ref: idString(ref), Version: sec.Version})
}
