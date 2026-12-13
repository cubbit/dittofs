package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/transform/keys"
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
}, managed: func(tx entity.ControlPlaneTx, id [16]byte, _ string) (entity.Managed, error) {
	n, _, err := tx.Namespace(entity.NamespaceID(id))
	return n.Managed, err
}}

// createNamespace is POST /namespaces: a new namespace on the remote store
// its spec names, which must exist, with its settings, the bound ones
// among them, written at its scope, the record judged as a whole once every
// row is in the transaction. The record's Bound holds every bound key the
// table declares, the ones the create sends with the value sent and the
// others at their default, encoded by the settings table, beside the rows
// that carry the effective values.
//
// decision: a prefix overlapping another namespace's is refused; see
// prefixFree.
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
func createNamespace(ctx context.Context, tx entity.ControlPlaneTx, in writeIn[namespaceDoc, namespaceStep]) (apiv1.Namespace, [16]byte, error) {
	id := in.Step.id
	spec := in.Body.Spec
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

	if err := createSettings(ctx, in.d, tx, namespaceScope(id), spec.Settings); err != nil {
		return apiv1.Namespace{}, id, err
	}
	if err := encryptsMatches(in.d, tx, st, spec.Settings[keyEncrypts]); err != nil {
		return apiv1.Namespace{}, id, err
	}
	if err := prefixFree(tx, st, spec.Settings[keyPrefix]); err != nil {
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

	b, err := in.d.Settings.Bound(rows)
	if err != nil {
		return apiv1.Namespace{}, id, err
	}

	gen, err := tx.PutNamespace(entity.Namespace{ID: id, Store: st, Bound: b}, 0)

	return apiv1.Namespace{ID: idString(id), Generation: gen, Spec: spec}, id, err
}

// namespaceStep is a namespace create's pre-write step's result: the ID the
// namespace is created under, drawn once per request, and, once its keys are
// made, the Keys holding its registration, which end drops.
type namespaceStep struct {
	id   entity.NamespaceID
	keys storeKeys
}

func (s namespaceStep) end() {
	if s.keys != nil {
		s.keys.Unregister(s.id)
	}
}

// errDryRun ends the transaction that runs a namespace create's refusals
// before its keys are made, so it commits nothing.
var errDryRun = errors.New("api: a namespace create's refusals passed")

// prepareNamespace is POST /namespaces' pre-write step: it draws the new
// namespace's ID and makes its keys before the write commits its record under
// that ID (RFC 5 Appendix B.2), so a conflict retry of the write reuses the ID
// and the keys. Before any key is made it runs the write's own refusals, the
// whole create in a transaction that commits nothing, so a create the write
// would refuse makes no keys.
//
// decision: the API never changes a component, yet this step writes the
// namespace's key records in the provider's own transaction, outside the
// write's and with no audit record of its own, puts its keys object in the
// store's bucket, and registers the ID in Keys: the escrow refusal must leave
// no namespace record, so the keys exist before the record commits. The
// request is held open while the bucket refuses the keys object's put, the
// provider retrying until the request's context ends. Withdrawn once the
// node's reconcile makes a namespace's keys from its committed record.
//
// decision: the dry run is createNamespace itself, run a second time in a
// transaction that commits nothing, so it costs a create's reads twice: every
// namespace's prefix and its store's location, the settings table's walk.
// It is kept whole rather than replaced by a hand-written subset of the
// refusals, which would drift from the write's. Overturned when that second
// pass shows in a profile of creates.
//
// ponytail: the dry run does not close every path to an orphan, keys made
// here under an ID no namespace record takes. These still make one: two
// requests sharing an Idempotency-Key that both miss the replay record and
// both make keys, one of them then answered as the other's replay; a refusal
// the route makes around the core and the dry run does not repeat, a stale
// If-Match (412), a managed record or a hidden one; a create or a chain
// change committed while this request is held open on a refusing bucket,
// which makes the write refuse a prefix or an encrypts the dry run passed, a
// window as long as the bucket's outage; a conflict that turns into a
// refusal, a commit that fails, and a client's retry that finds no
// idempotency record. An orphan costs its stored records, up to four small
// rows, and, under a key file, the four wraps its creation counted; the keys
// object its create put stays in the bucket at the prefix it was made for;
// once one holds a data key the escrow gate counts the configuration as
// encrypting; and every master-key rotation spends wraps re-wrapping its
// records, in the key records alone, so it pins no retired key file. They stay until a namespace's removal erases
// its keys, which lands with the provider's removal; sweep the records whose
// namespace has no record if a store shows them accumulating.
func prepareNamespace(ctx context.Context, rq request[namespaceDoc]) (namespaceStep, error) {
	step := namespaceStep{id: entity.NewNamespaceID()}
	spec := rq.Body.Spec
	if rq.d.Keys == nil {
		return step, nil
	}
	// The dry run refuses a store ID that does not parse and an encrypts that
	// is not true or false before any key is made; CreateKeys runs it first.
	st, _ := entity.ParseShareID(spec.Store)
	refusals := func() error {
		err := rq.d.Store.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
			_, _, err := createNamespace(ctx, tx, writeIn[namespaceDoc, namespaceStep]{Body: rq.Body, Step: step, d: rq.d})
			return cmp.Or(err, errDryRun)
		})
		if errors.Is(err, errDryRun) {
			return nil
		}
		return err
	}
	// The dry run refuses a prefix that is absent or no string too.
	var prefix string
	_ = json.Unmarshal(spec.Settings[keyPrefix], &prefix)
	if err := rq.d.Keys.CreateKeys(ctx, st, prefix, step.id, string(spec.Settings[keyEncrypts]) == "true", refusals); err != nil {
		if errors.Is(err, keys.ErrNotEscrowed) {
			// Its text names the master key by ID, never a byte of it.
			return step, &componentError{field: storeMaterials, detail: err.Error(), err: err}
		}
		return step, err
	}
	step.keys = rq.d.Keys
	return step, nil
}

// keyPrefix and keyBucket are a namespace's prefix and its store's bucket,
// the content wiring's names, copied for the reason keyEncrypts is.
const (
	keyPrefix = "remote.prefix"
	keyBucket = "remote.bucket"
)

// prefixFree refuses prefix, a new namespace's on store, when another
// namespace's prefix overlaps it on the same endpoint and bucket, naming
// spec.settings.remote.prefix, the other namespace and its prefix. It reads
// every namespace tracked, so of two creates racing each other the second
// retries and is refused. An absent row, or an absent or malformed stated
// prefix, which the settings table refuses first, is skipped.
//
// decision: the prefix is judged here rather than by the namespace claim
// (RFC 27 section 2.1), which no plan orders before the remote tier's first
// put: two stores must not share a namespace (RFC 4 section 4.2) and share a
// bucket only under different prefixes (RFC 4 C.2). Only the create is
// judged, never the namespaces already stored: two created before this check
// may overlap each other, and nothing refuses or reports them. A prefix, a
// bucket and an endpoint never change after their first value while the
// location gate holds (pkg/settings/gates.go), so the create is the one place
// a new overlap can start. A deleted namespace's prefix is freed at once,
// with its record, though its objects stay in the bucket until something
// drains them. Any other path that creates a namespace, a provisioning apply
// among them, must run this check in its transaction. Withdrawn once the
// store's open proves the claim.
//
// decision: a corrupt row stops only what it configures (RFC 13 section 6).
// A namespace's prefix row is decoded only once its store is found on this
// create's endpoint and bucket, so a corrupt one refuses only creates at its
// own location; a corrupt endpoint or bucket row on any store refuses every
// create, since it could name this location. The API cannot repair a bound
// prefix row (the location gate refuses its change): an operator deletes the
// namespace once no share names it, or edits the row in the store directly.
func prefixFree(tx entity.ControlPlaneTx, store [16]byte, stated json.RawMessage) error {
	var prefix string
	if json.Unmarshal(stated, &prefix) != nil {
		return nil
	}
	at, ok, err := locationOf(tx, store)
	if err != nil || !ok {
		return err
	}
	all, err := tx.EveryNamespace()
	if err != nil {
		return err
	}
	// Many namespaces share a store, so each store's location is read once.
	type found struct {
		at location
		ok bool
	}
	seen := map[[16]byte]found{}
	for _, n := range all {
		f, read := seen[n.Store]
		if !read {
			there, ok, err := locationOf(tx, n.Store)
			if err != nil {
				return err
			}
			f = found{there, ok}
			seen[n.Store] = f
		}
		if !f.ok || f.at != at {
			continue
		}
		theirs, ok, err := stringRow(tx, namespaceScope(n.ID), keyPrefix)
		if err != nil {
			return err
		}
		if ok && prefixesOverlap(prefix, theirs) {
			return &fieldError{field: "spec.settings." + keyPrefix, detail: fmt.Sprintf(
				"%q overlaps %q, the prefix of namespace %s on the same endpoint and bucket: no two namespaces share a prefix or nest one in another",
				prefix, theirs, idString(n.ID))}
		}
	}
	return nil
}

// stringRow is the setting key at scope as a string, read tracked; false
// when the row is absent, and a corrupt refusal naming key when it is
// present but no JSON string.
func stringRow(tx entity.ControlPlaneTx, scope entity.SettingScope, key string) (string, bool, error) {
	row, ok, err := tx.Setting(scope, key)
	if err != nil || !ok {
		return "", false, err
	}
	var v string
	if err := json.Unmarshal(row.Value, &v); err != nil {
		return "", false, &componentError{field: key, detail: "the stored value is not a JSON string", err: vfserr.ErrCorrupt}
	}
	return v, true, nil
}

// location is where a store's objects live: its endpoint, as endpointKey
// spells it, and its bucket.
type location struct{ endpoint, bucket string }

// locationOf reads store's endpoint and bucket, tracked; false when either
// row is absent.
func locationOf(tx entity.ControlPlaneTx, store [16]byte) (location, bool, error) {
	ep, ok, err := stringRow(tx, storeScope(store), storeEndpoint)
	if err != nil || !ok {
		return location{}, false, err
	}
	b, ok, err := stringRow(tx, storeScope(store), keyBucket)
	if err != nil || !ok {
		return location{}, false, err
	}
	return location{endpoint: endpointKey(ep), bucket: b}, true, nil
}

// prefixesOverlap reports whether one prefix is the other or begins with
// it, compared as bytes, as S3 compares keys: case and Unicode form count.
// Every prefix is non-empty and ends in "/", which the prefix's own check
// holds, so no prefix names the whole bucket and a byte prefix is a whole
// path segment's: ns/ does not overlap ns2/.
func prefixesOverlap(a, b string) bool {
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// endpointKey is endpoint spelled so two spellings of one URL compare equal:
// its host lowercased, the https default port 443 dropped, and its path
// without a trailing "/". An endpoint url.Parse refuses is kept as written.
//
// decision: only these three foldings of one URL's spelling are made. Other
// spellings of it (a port written :0443, a trailing dot on the host, a path
// holding "//") and two names of one service (an alias, an IP beside its host
// name, a virtual-hosted beside a path-style address) compare different, so
// namespaces on them are not judged against each other. Withdrawn by the namespace claim, which finds
// the other namespace's objects wherever its endpoint is spelled.
func endpointKey(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	host := strings.ToLower(u.Hostname())
	if p := u.Port(); p != "" && p != "443" {
		host = net.JoinHostPort(host, p)
	}
	return host + strings.TrimSuffix(u.EscapedPath(), "/")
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

// namespaceOn is n on the wire, with its settings and its current data key's
// ID and fingerprint, read from its key records, never a byte of the key
// (RFC 5 Appendix B.6).
//
// decision: a namespace whose key records cannot be read is answered without
// its data key, logged at Warn by its ID and the error, rather than failing the
// read, or a list over every namespace, on one namespace's keys. Fail the read
// instead if a reader must tell a namespace with no data key from one whose
// key could not be read.
func namespaceOn(ctx context.Context, d Deps, n entity.Namespace) (apiv1.Namespace, error) {
	all, err := scopeSettings(ctx, d.Store, namespaceScope(n.ID))
	v := apiv1.Namespace{ID: idString(n.ID), Generation: n.Generation, Spec: apiv1.NamespaceSpec{Store: idString(n.Store), Settings: map[string]json.RawMessage{}}, Managed: managedOf(n.Managed)}
	for k, s := range all {
		v.Spec.Settings[k] = s.Value
	}
	if err != nil || d.Keys == nil {
		return v, err
	}
	id, fp, ok, kerr := d.Keys.CurrentDataKey(ctx, n.ID)
	switch {
	case kerr != nil:
		d.Logger.WarnContext(ctx, "node api: a namespace's current data key cannot be read; answered without it", "namespace", n.ID.String(), "err", kerr)
	case ok:
		v.Status.DataKey = &apiv1.KeyID{ID: hex.EncodeToString([]byte(id)), Fingerprint: hex.EncodeToString(fp[:])}
	}
	return v, nil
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
	// decision: the ETag and ?wait= follow the record's generation alone, so a
	// rotation of the data key, which writes key records and not the
	// namespace's record, wakes no waiter and leaves the ETag as it was; so
	// does a data key dropped from the answer because its records cannot be
	// read, so a conditional read answered 304 hides that it is gone. Every
	// read of such a namespace logs its Warn again, so a list or a ?wait= loop
	// repeats it once per answer. Overturned if a reader must wait on the
	// data key, or the Warns flood a log: fold its ID into the tag, or log
	// each namespace's failure once, then.
	until: changes(func(first, now apiv1.Namespace) bool {
		return first.Generation != now.Generation
	}),
}
