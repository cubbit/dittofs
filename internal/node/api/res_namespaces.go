package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

func namespaceScope(id [16]byte) entity.SettingScope {
	return entity.SettingScope{Kind: entity.ScopeNamespace, ID: id}
}

// namespaceDoc is a namespace as a write's transaction reads it: the store
// its record names.
type namespaceDoc struct {
	Spec apiv1.NamespaceSpec `json:"spec"`
}

// namespaces is what the write adapter knows of a namespace: its record,
// whose generation is its tag.
var namespaces = writing[namespaceDoc]{kind: entity.ResourceNamespace, raises: true, read: func(tx entity.ControlPlaneTx, id [16]byte, _ string) (namespaceDoc, uint64, bool, error) {
	n, ok, err := tx.Namespace(entity.NamespaceID(id))
	return namespaceDoc{apiv1.NamespaceSpec{Store: idString(n.Store)}}, n.Generation, ok, err
}}

// createNamespace is POST /namespaces: a new namespace on the remote store
// its spec names, which must exist, with its settings, the bound ones
// among them, written at its scope, the record judged as a whole once every
// row is in the transaction. The record's Bound holds every bound key the
// table declares, the ones the create sends with the value sent and the
// others at their default, encoded by the settings table, beside the rows
// that carry the effective values.
//
// decision: a namespace's prefix is judged alone, never against the other
// namespaces of its bucket, so two of them may state one prefix, where two
// stores must not share a namespace (RFC 4 section 4.2) and share a bucket
// only under different prefixes (RFC 4 C.2), or one nested in another's,
// whose listing would then walk both. Nothing puts under a prefix yet. The
// rule is the namespace claim's to hold (RFC 27 section 2.1): the store's
// open refuses a prefix another namespace's claim holds. Withdrawn in the
// release that ships the remote tier's first put, which must ship that
// claim, written and proven at the open, with it; if the put would
// ship first, by a check here against the prefixes of the bucket's other
// namespaces.
//
// decision: encrypts is stated by the operator and checked here against the
// store's chain, read tracked in the write's transaction, since only the
// create knows the store: the section's own check sees the namespace's scope
// alone. Its later change needs no code of its own: the bound gate refuses it,
// every namespace holding content to the API. On the store's side the encrypt
// stage is held while any namespace names the store, so a create and a chain
// change racing each other read each other's row, and one of the two retries.
// Withdrawn if the store's chain is ever read from a record the namespace's
// own section can reach.
func createNamespace(ctx context.Context, rq request[namespaceDoc], _ struct{}, tx entity.ControlPlaneTx) (apiv1.Namespace, [16]byte, error) {
	id := entity.NewNamespaceID()
	spec := rq.Body.Spec
	st, err := entity.ParseShareID(spec.Store)
	if err != nil {
		return apiv1.Namespace{}, id, &fieldError{field: "spec.store", detail: "not a remote store ID"}
	}
	if _, ok, err := tx.Setting(storeScope(st), storeEndpoint); err != nil || !ok {
		if err == nil {
			err = &fieldError{field: "spec.store", detail: "names no remote store"}
		}
		return apiv1.Namespace{}, id, err
	}
	if len(spec.Settings) == 0 {
		return apiv1.Namespace{}, id, &fieldError{
			field: "spec.settings", detail: "a namespace states its bound settings at its creation",
		}
	}

	if err := createSettings(ctx, rq.d, tx, namespaceScope(id), spec.Settings); err != nil {
		return apiv1.Namespace{}, id, err
	}
	if err := encryptsMatches(rq.d, tx, st, spec.Settings[keyEncrypts]); err != nil {
		return apiv1.Namespace{}, id, err
	}

	rows := make([]entity.Setting, 0, len(spec.Settings))
	for _, k := range slices.Sorted(maps.Keys(spec.Settings)) {
		rows = append(rows, entity.Setting{
			Scope: namespaceScope(id),
			Key:   k,
			Value: spec.Settings[k],
		})
	}

	b, err := rq.d.Settings.Bound(rows)
	if err != nil {
		return apiv1.Namespace{}, id, err
	}

	gen, err := tx.PutNamespace(entity.Namespace{ID: id, Store: st, Bound: b}, 0)

	return apiv1.Namespace{ID: idString(id), Generation: gen, Spec: spec}, id, err
}

// keyEncrypts and keyTransforms are the namespace's bound encrypts and the
// store's chain, the two keys encryptsMatches compares. They copy the content
// wiring's names because the API may not import content, which the node's
// import rules hold.
const (
	keyEncrypts   = "encrypts"
	keyTransforms = "remote.transforms"
)

// encryptsMatches refuses a stated encrypts that differs from whether store's
// chain, read tracked, holds a transform of the encrypt stage, naming
// spec.settings.encrypts.
//
// decision: an absent value is read as false rather than refused here, since
// the node's table declares the key required and refuses its absence first;
// only a table without the key, a test's, reaches this with none, and its
// store can then hold no chain that encrypts. Refuse an absent value here if a
// table without the key ever serves a node.
func encryptsMatches(d Deps, tx entity.ControlPlaneTx, store [16]byte, stated json.RawMessage) error {
	if d.Encrypting == nil {
		return errNoEncrypting
	}
	var want bool
	if len(stated) > 0 {
		switch string(stated) {
		case "true":
			want = true
		case "false":
		default:
			return &fieldError{field: "spec.settings." + keyEncrypts, detail: "not true or false"}
		}
	}
	row, _, err := tx.Setting(storeScope(store), keyTransforms)
	if err != nil {
		return err
	}
	has, err := d.Encrypting(row.Value)
	if err != nil {
		return err
	}
	if has != want {
		return &fieldError{field: "spec.settings." + keyEncrypts, detail: fmt.Sprintf(
			"is %t, where the store's remote.transforms say %t: a namespace states whether its store's chain encrypts (RFC 5 §3.2)",
			want, has)}
	}
	return nil
}

// errNoEncrypting refuses a namespace's create on a node that hands in no
// Encrypting.
var errNoEncrypting = &refusal{
	code:   apiv1.CodeUnavailable,
	detail: "the node holds no check of a store's chain to judge the namespace's encrypts with",
}

// deleteNamespace is DELETE /namespaces/{id}: refused 409 not_empty while a
// share names the namespace, one range read, before anything else; then
// refused while the node hands in no settings table, even when no setting
// is left at its scope; then the record under the generation If-Match
// names, and every setting at its scope the pre-write step listed, removed
// with the scope, not judged as a change.
//
// ponytail: a setting written at the namespace's scope between the listing
// and the commit outlives it; delete it in the transaction once it can list
// a scope.
func deleteNamespace(ctx context.Context, rq request[none], keys []string, tx entity.ControlPlaneTx) (none, [16]byte, error) {
	id := entity.NamespaceID(rq.ID)
	named, err := tx.NamespaceNamed(id)
	switch {
	case err != nil:
		return none{}, rq.ID, err
	case named:
		return none{}, rq.ID, fmt.Errorf("namespace %s: a share names it: %w", id, vfserr.ErrNotEmpty)
	case rq.d.Settings == nil:
		return none{}, rq.ID, errNoTable
	}
	// ponytail: the record and its settings go at once, while RFC 9 §7.6
	// drains a namespace no share names under its drain mark, and GC's
	// first start finds one left undrained by its record. Keep the record
	// and write the mark instead once GC's drain lands.
	if err := tx.DeleteNamespace(id, rq.Expect); err != nil {
		return none{}, rq.ID, err
	}

	return none{}, rq.ID, removeScope(tx, namespaceScope(rq.ID), keys)
}

// namespaceOn is n on the wire, with its settings.
func namespaceOn(ctx context.Context, d Deps, n entity.Namespace) (apiv1.Namespace, error) {
	all, err := scopeSettings(ctx, d.Store, namespaceScope(n.ID))
	v := apiv1.Namespace{ID: idString(n.ID), Generation: n.Generation, Spec: apiv1.NamespaceSpec{Store: idString(n.Store), Settings: map[string]json.RawMessage{}}}
	for k, s := range all {
		v.Spec.Settings[k] = s.Value
	}
	return v, err
}

// namespaceList is GET /namespaces: every namespace in ID order, with its
// settings.
var namespaceList = listing[apiv1.Namespace, apiv1.Namespace]{
	records: func(ctx context.Context, d Deps, after []byte, _ map[string]string) iter.Seq2[apiv1.Namespace, error] {
		return func(yield func(apiv1.Namespace, error) bool) {
			var from entity.NamespaceID
			copy(from[:], after)
			for n, err := range d.Store.Namespaces(ctx, from) {
				var v apiv1.Namespace
				if err == nil {
					v, err = namespaceOn(ctx, d, n)
				}
				if !yield(v, err) || err != nil {
					return
				}
			}
		}
	},
	key: func(n apiv1.Namespace) []byte {
		id, _ := entity.ParseShareID(n.ID)
		return bytes.Clone(id[:])
	},
	item: func(n apiv1.Namespace, _ perPage) apiv1.Namespace { return n },
}

// namespace is GET /namespaces/{id}, its generation the ETag; ?wait=
// returns once it changes.
var namespace = watching[apiv1.Namespace]{
	read: func(ctx context.Context, d Deps, rq request[none]) (apiv1.Namespace, error) {
		n, ok, err := d.Store.Namespace(ctx, entity.NamespaceID(rq.ID))
		switch {
		case err != nil:
			return apiv1.Namespace{}, err
		case !ok:
			return apiv1.Namespace{}, errNotFound
		}
		return namespaceOn(ctx, d, n)
	},
	tag: func(n apiv1.Namespace) uint64 { return n.Generation },
	until: changes(func(first, now apiv1.Namespace) bool {
		return first.Generation != now.Generation
	}),
}
