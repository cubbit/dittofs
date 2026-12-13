package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// The reasons an apply refuses a file for, beside the plan's.
const (
	reasonOtherSource  = "other_source"  // a declared record another source manages
	reasonStale        = "stale"         // a revision below the one the source last applied
	reasonSameRevision = "same_revision" // the revision last applied, with another content
	reasonTooLarge     = "too_large"     // writes past what one transaction of the store commits
)

// provisionReport is what one provisioning apply did: the source, revision
// and content hash it applied, and every item the file declares, with what
// the apply did to it. An item whose CreateOnly is not empty was left as
// created, the fields named there differing from the file: a case the caller
// reports rather than refuses.
type provisionReport struct {
	Source   string
	Revision uint64
	Hash     [sha256.Size]byte
	Items    []provisionedItem
}

// provisionedItem is one item of an apply: its kind, its declaring name,
// what the apply did to it (create, replace, unchanged or
// create-only-differs), its record's reference, and the fields set at the
// record's creation that the file states otherwise.
type provisionedItem struct {
	Kind       entity.ResourceKind
	Name       string
	Action     string
	Ref        []byte
	CreateOnly []string
}

// opener opens a secret's current version, as its holder reads it: what an
// apply compares a referenced value with, so a value that did not change is
// not sealed again.
type opener interface {
	Open(ctx context.Context, kind entity.SecretKind, owner entity.SecretOwner, ref entity.SecretRef) ([]byte, error)
}

// errNothingWritten ends an apply's transaction that wrote nothing, so it
// commits nothing, no audit record among it.
var errNothingWritten = errors.New("api: the apply writes nothing")

// provision applies file, a provisioning file, as the API would write each
// record it declares, in one Write: it reads the file's source record and
// refuses a revision below the one recorded (stale) and the recorded
// revision with another content (same_revision); plans the file inside the
// transaction, refusing a write to a record another source manages
// (other_source); marks every record the plan names with the file's source,
// declaring name, revision and hash; records the revision and hash; and
// commits one audit record per record written, actor's fields its actor and
// request, the first in the write's Audit and the rest in More; each
// record's change names the source, revision and item, so actor's request
// names only what started the apply, a route's request or the file's path
// on the host. On an error the report holds the source, revision and hash
// alone. The file's secrets are read from their references and sealed in
// the transaction, after the source is judged, each only when its value
// differs from the version held, and once: a retried attempt takes the
// version the first sealed.
// The recorded revision and hash applied again is no refusal: its plan
// writes only what an API call changed, which managed records refuse, so
// nothing. It never waits for the node to apply what it committed, since at
// start nothing reconciles yet.
//
// A refusal is a *planRefusal naming the item and the reason, and leaves
// the store as it was; any other error is the store's or the node's.
//
// decision: the apply is the API's own writes and judging, not a second
// writer beside it, and its one Write, audited, is the one the API makes
// outside the write adapter, which serves an HTTP request and so cannot
// carry a file. It stays unexported until the node calls it at start;
// export it then, beside New, Start, Stop and Close. Withdraw this if a
// caller outside the node appears.
//
// ponytail: the whole file is one transaction, so a file is bounded by what
// the store commits at once, and one past it is refused too_large: measured
// on Badger with an 8 MiB memtable, a file of bare users passes it near
// 12,000 users. Batch the apply under a durable cursor once a file past that
// limit is needed.
func (s *Server) provision(ctx context.Context, file []byte, actor entity.AuditRecord) (provisionReport, error) {
	if s.d.Store == nil {
		return provisionReport{}, errNoStore
	}
	if s.d.Settings == nil {
		return provisionReport{}, errNoTable
	}
	f, err := decodeProvisioning(file, s.d.Settings)
	if err != nil {
		var fe *fieldError
		item := ""
		if errors.As(err, &fe) {
			item = fe.field
		}
		return provisionReport{}, &planRefusal{reason: reasonInvalid, item: item, err: err}
	}
	hash, err := provisioningHash(f)
	if err != nil {
		return provisionReport{}, err
	}
	newStores := map[string][16]byte{}
	for name := range f.Stores {
		newStores[name] = entity.NewShareID()
	}
	sealedOnce := map[string]sealedValue{}
	if actor.Node == (entity.NodeID{}) {
		actor.Node = s.d.Node
	}
	var rep provisionReport
	var first entity.AuditRecord
	var more []entity.AuditRecord
	err = s.d.Store.Write(ctx, entity.WriteMeta{Audit: &first, More: &more}, func(tx entity.ControlPlaneTx) error {
		rep = provisionReport{Source: f.Source, Revision: f.Revision, Hash: hash}
		src, found, err := judgeSource(tx, f, hash)
		if err != nil {
			return err
		}
		seals, err := s.sealProvisioned(ctx, tx, f, newStores, sealedOnce)
		if err != nil {
			return err
		}
		// decision: the recorded revision and hash applied again runs the
		// whole plan, not only the node-scoped items, and writes whatever
		// differs. Every record the source marks refuses an API write, so
		// what differs is a node-scoped item, a record another path unmarked,
		// or a secret whose referenced value changed, each of which the file
		// still declares. Withdraw this if a same-revision rerun must leave
		// such a record as it finds it.
		items, err := s.planProvisioning(ctx, sourceGuard{tx, f.Source}, f, seals)
		if err != nil {
			return otherSourced(err)
		}
		m := entity.Managed{Source: f.Source, Revision: f.Revision, Hash: hash}
		var recs []entity.AuditRecord
		if !found || src.Revision != f.Revision {
			if err := tx.PutProvisionSource(entity.ProvisionSource{Name: f.Source, Revision: f.Revision, Hash: hash}); err != nil {
				return err
			}
			// The source's record names no resource of its own: its audit
			// record names the node that applied it.
			recs = append(recs, provisionAudit(actor, f, entity.ResourceRef{Kind: entity.ResourceNode, ID: s.d.Node[:]}, "source", "record"))
		}
		for _, it := range items {
			m.Name = it.name
			marked, err := markItem(tx, it, m)
			if err != nil {
				return err
			}
			rep.Items = append(rep.Items, provisionedItem{it.ref.Kind, it.name, it.action.String(), it.ref.ID, it.createOnly})
			// A store has no record of its own: a new one's settings' items
			// audit it, and a replaced one is audited too, as its PATCH is,
			// since its patch also removes the settings the file dropped,
			// which no item names.
			if audited(it, marked) {
				recs = append(recs, provisionAudit(actor, f, it.ref, it.name, it.action.String()))
			}
		}
		if len(recs) == 0 {
			return errNothingWritten
		}
		first, more = recs[0], recs[1:]
		return nil
	})
	switch {
	case errors.Is(err, errNothingWritten):
		err = nil
	case errors.Is(err, kv.ErrTooLarge):
		err = &planRefusal{reason: reasonTooLarge, err: fmt.Errorf("the file's writes pass the store's limit of one transaction's bytes or entries: %w", err)}
	}
	if err != nil {
		return provisionReport{Source: f.Source, Revision: f.Revision, Hash: hash}, err
	}
	return rep, nil
}

// judgeSource reads, tracked in tx, the record of what f's source last
// applied, refusing f stale at a revision below it and same_revision at its
// revision with another hash.
func judgeSource(tx entity.ControlPlaneTx, f provisioningFile, hash [sha256.Size]byte) (entity.ProvisionSource, bool, error) {
	src, found, err := tx.ProvisionSource(f.Source)
	switch {
	case err != nil:
		return src, found, err
	case found && f.Revision < src.Revision:
		return src, found, &planRefusal{reason: reasonStale, item: "revision", err: fmt.Errorf("revision %d is below %d, the one source %q last applied", f.Revision, src.Revision, f.Source)}
	case found && f.Revision == src.Revision && hash != src.Hash:
		return src, found, &planRefusal{reason: reasonSameRevision, item: "revision", err: fmt.Errorf("revision %d of source %q was applied with another content: raise the revision with every edit", f.Revision, f.Source)}
	}
	return src, found, nil
}

// provisionRefusal is the reason and the item an apply's refusal names, the
// reason one of invalid, refused, unresolved, unavailable, other_source,
// stale, same_revision and too_large; ok false for an error that is no
// refusal, the store's or the node's own.
func provisionRefusal(err error) (reason, item string, ok bool) {
	var r *planRefusal
	if !errors.As(err, &r) {
		return "", "", false
	}
	return r.reason, r.item, true
}

// provisionAudit is actor's audit record of an apply's write of the record
// ref names, under the file's declaring name, doing action.
//
// ponytail: the change names the source, revision, item and action, not each
// field's old and new value, which only each kind's own read could render.
// Render the kind's document before and after once an operator needs a
// provisioned field's history from the audit log alone.
func provisionAudit(actor entity.AuditRecord, f provisioningFile, ref entity.ResourceRef, name, action string) entity.AuditRecord {
	a := actor
	a.Target, a.Outcome = ref, []byte("applied")
	a.Change, _ = json.Marshal(map[string]any{"provisioning": map[string]any{ // strings and a number always encode
		"source": f.Source, "revision": f.Revision, "item": name, "action": action,
	}})
	return a
}

// otherSourced is err, a plan's refusal, its reason other_source when the
// write it refused reached a record another source manages.
func otherSourced(err error) error {
	var r *planRefusal
	if errors.As(err, &r) {
		if p, ok := problemOf(r.err); ok && p.Code == apiv1.CodeManaged {
			r.reason = reasonOtherSource
		}
	}
	return err
}

// sourceGuard is a plan's transaction that refuses, 409 managed naming the
// source, every write of a record a source other than source manages, ahead
// of the write: the cores build some records anew, keeping no mark, so the
// mark is read here before a core can drop it.
//
// decision: only the puts are guarded, and the one delete a plan makes, of a
// setting a store or namespace no longer states. A plan deletes no other
// record, and every record it names is marked after, where markItem refuses
// one another source holds, so a write the guard lets through cannot commit
// over another source's record. Guard the deletes too once the apply prunes.
type sourceGuard struct {
	entity.ControlPlaneTx
	source string
}

// own refuses m when it names another source.
func (g sourceGuard) own(m entity.Managed, err error) error {
	if err != nil || m.Source == "" || m.Source == g.source {
		return err
	}
	return managedRefusal(m)
}

func (g sourceGuard) PutSetting(s entity.Setting, expect uint64) (uint64, error) {
	old, _, err := g.Setting(s.Scope, s.Key)
	if err := g.own(old.Managed, err); err != nil {
		return 0, err
	}
	return g.ControlPlaneTx.PutSetting(s, expect)
}

func (g sourceGuard) DeleteSetting(scope entity.SettingScope, key string, expect uint64) error {
	old, _, err := g.Setting(scope, key)
	if err := g.own(old.Managed, err); err != nil {
		return err
	}
	return g.ControlPlaneTx.DeleteSetting(scope, key, expect)
}

func (g sourceGuard) PutUser(u entity.User, expect uint64, a entity.Alloc) (uint64, error) {
	old, _, err := g.User(u.Principal)
	if err := g.own(old.Managed, err); err != nil {
		return 0, err
	}
	return g.ControlPlaneTx.PutUser(u, expect, a)
}

func (g sourceGuard) PutGroup(gr entity.Group, expect uint64, a entity.Alloc) (uint64, error) {
	old, _, err := g.Group(gr.Principal)
	if err := g.own(old.Managed, err); err != nil {
		return 0, err
	}
	return g.ControlPlaneTx.PutGroup(gr, expect, a)
}

func (g sourceGuard) PutShare(s entity.Share, expect uint64) (uint64, error) {
	old, _, err := g.Share(s.ID)
	if err := g.own(old.Managed, err); err != nil {
		return 0, err
	}
	return g.ControlPlaneTx.PutShare(s, expect)
}

func (g sourceGuard) SetGrant(gr entity.ShareGrant, expect uint64) (uint64, error) {
	old, _, err := g.Grant(gr.Share, gr.Principal)
	if err := g.own(old.Managed, err); err != nil {
		return 0, err
	}
	return g.ControlPlaneTx.SetGrant(gr, expect)
}

func (g sourceGuard) SetQuota(share entity.ShareID, q entity.Quota, expect uint64) (uint64, error) {
	old, _, err := g.Quota(share, q.Principal)
	if err := g.own(old.Managed, err); err != nil {
		return 0, err
	}
	return g.ControlPlaneTx.SetQuota(share, q, expect)
}

func (g sourceGuard) PutNamespace(n entity.Namespace, expect uint64) (uint64, error) {
	old, _, err := g.Namespace(n.ID)
	if err := g.own(old.Managed, err); err != nil {
		return 0, err
	}
	return g.ControlPlaneTx.PutNamespace(n, expect)
}

// audited reports whether an apply's item gets an audit record: one it
// marked, created or replaced, but a new store, whose settings' items
// audit it.
func audited(it planItem, marked bool) bool {
	if it.ref.Kind == entity.ResourceRemoteStore {
		return it.action == planReplace
	}
	return marked || it.action == planCreate || it.action == planReplace
}

// markItem writes m on the record it names, unless the record holds m
// already, reporting whether it wrote; it refuses, other_source, a record
// another source manages. A store has no record of its own, its settings
// being items of their own, and a quota that limits nothing has none; an
// item whose record the plan left absent is not marked.
func markItem(tx entity.ControlPlaneTx, it planItem, m entity.Managed) (bool, error) {
	claim := func(cur entity.Managed) (bool, error) {
		switch {
		case cur == m:
			return false, nil
		case cur.Source != "" && cur.Source != m.Source:
			return false, &planRefusal{reason: reasonOtherSource, item: it.item, err: managedRefusal(cur)}
		}
		return true, nil
	}
	id := [16]byte{}
	copy(id[:], it.ref.ID)
	var write func() error
	var cur entity.Managed
	switch it.ref.Kind {
	case entity.ResourceRemoteStore:
		return false, nil
	case entity.ResourceNamespace:
		n, ok, err := tx.Namespace(entity.NamespaceID(id))
		if err != nil || !ok {
			return false, err
		}
		cur, write = n.Managed, func() error { n.Managed = m; _, err := tx.PutNamespace(n, n.Generation); return err }
	case entity.ResourceUser:
		u, ok, err := tx.User(userAt(id))
		if err != nil || !ok {
			return false, err
		}
		cur, write = u.Managed, func() error { u.Managed = m; _, err := tx.PutUser(u, u.Generation, entity.Alloc{}); return err }
	case entity.ResourceGroup:
		g, ok, err := tx.Group(groupAt(id))
		if err != nil || !ok {
			return false, err
		}
		cur, write = g.Managed, func() error { g.Managed = m; _, err := tx.PutGroup(g, g.Generation, entity.Alloc{}); return err }
	case entity.ResourceShare:
		sh, ok, err := tx.Share(entity.ShareID(id))
		if err != nil || !ok {
			return false, err
		}
		cur, write = sh.Managed, func() error { sh.Managed = m; _, err := tx.PutShare(sh, sh.Generation); return err }
	case entity.ResourceGrant:
		g, ok, err := tx.Grant(entity.ShareID(id), it.principal)
		if err != nil || !ok {
			return false, err
		}
		cur, write = g.Managed, func() error { g.Managed = m; _, err := tx.SetGrant(g, g.Version); return err }
	case entity.ResourceQuota:
		q, ok, err := tx.Quota(entity.ShareID(id), it.principal)
		if err != nil || !ok {
			return false, err
		}
		cur, write = q.Managed, func() error { q.Managed = m; _, err := tx.SetQuota(q.Share, q, q.Version); return err }
	case entity.ResourceSetting:
		scope, key, _ := settingRefAt(it.ref)
		st, ok, err := tx.Setting(scope, key)
		if err != nil || !ok {
			return false, err
		}
		cur, write = st.Managed, func() error { st.Managed = m; _, err := tx.PutSetting(st, st.Generation); return err }
	default:
		return false, fmt.Errorf("api: %s: a provisioning mark on a %s", it.name, it.ref.Kind)
	}
	if ok, err := claim(cur); !ok || err != nil {
		return false, err
	}
	return true, write()
}

// sealTarget is one secret a file names by reference: the declaring name of
// the setting that holds it, the reference, and the kind, owner and
// reference it is sealed under, held when a version is stored already.
type sealTarget struct {
	name  string
	from  secretReference
	kind  entity.SecretKind
	owner entity.SecretOwner
	ref   entity.SecretRef
	held  bool
}

// sealProvisioned reads every secret f names by reference and seals each
// whose value differs from the version held, or that has none, keyed as
// planSeals keys it, reading the rows a version is found by in tx. A new
// store's credential is sealed for its ID in newStores, which its create
// then takes, so every attempt creates the store under one ID. once holds
// what an earlier attempt sealed, by declaring name: a secret whose owner,
// and reference when held, are as that attempt found them takes the same
// version, so a conflict retry reads no reference and seals nothing again.
//
// decision: the seal runs inside the apply's one audited Write, once per
// declaring name, a retried attempt taking the version the first sealed,
// rather than before the transaction as the API's pre-write steps run. The
// rows a reference's version is found by are read through the transaction,
// since the store offers no read-only view of them, and a Write of its own
// for those reads would be a Write with no audit record. Move it before the
// transaction once the store has a read-only view of the control plane, or
// once a provider is slow enough that holding the transaction open across
// its seals makes applies conflict.
//
// ponytail: the walk restates the plan's scopes and its resolution of a
// store or namespace by its mark, since the seals are handed to the plan.
// Fold the two walks into one once a kind gains a secret.
//
// ponytail: the provider opens a held version through its own read of the
// store, outside tx, so a version rotated between that read and the commit
// is compared stale; tx's row read makes such a write conflict and retry.
//
// ponytail: a secret at the scope of a namespace or share the same file
// creates is refused, since its owner's ID is the create's, made inside the
// transaction. Mint those IDs here too, as a store's is, once a file needs
// one.
func (s *Server) sealProvisioned(ctx context.Context, tx entity.ControlPlaneTx, f provisioningFile, newStores map[string][16]byte, once map[string]sealedValue) (planSeals, error) {
	var targets []sealTarget
	err := func() error {
		p := &planner{tx: tx, f: f, stores: map[string][16]byte{}, namespaces: map[string]entity.NamespaceID{}}
		if err := p.marked(); err != nil {
			return err
		}
		add := func(at string, scope entity.SettingScope, key string, from secretReference, kind entity.SecretKind) error {
			row, held, err := tx.Setting(scope, key)
			if err != nil {
				return err
			}
			t := sealTarget{name: settingMark(at, key), from: from, kind: kind, owner: entity.SecretOwner{Scope: scope, Key: key}, ref: entity.SecretRef(entity.NewShareID()), held: held}
			if held {
				if t.ref, err = refFrom(row); err != nil {
					return err
				}
			}
			targets = append(targets, t)
			return nil
		}
		scoped := func(at string, scope entity.SettingScope, values map[string]json.RawMessage) error {
			for _, k := range slices.Sorted(maps.Keys(values)) {
				kind, named := s.d.Settings.SecretKind(k)
				if !named {
					continue
				}
				var from secretReference
				if err := decode(values[k], &from); err != nil {
					return &planRefusal{reason: reasonInvalid, item: settingMark(at, k), err: errors.New(byReference)}
				}
				if err := add(at, scope, k, from, kind); err != nil {
					return err
				}
			}
			return nil
		}
		if err := scoped("settings", entity.SettingScope{Kind: entity.ScopeInstallation}, f.Settings); err != nil {
			return err
		}
		for _, k := range slices.Sorted(maps.Keys(f.Nodes)) {
			if err := scoped("nodes."+k+".settings", entity.SettingScope{Kind: entity.ScopeNode, ID: s.d.Node}, f.Nodes[k].Settings); err != nil {
				return err
			}
		}
		for _, name := range slices.Sorted(maps.Keys(f.Stores)) {
			id, ok := p.stores[name]
			if !ok {
				id = newStores[name]
			}
			at, st := "stores."+name+".settings", f.Stores[name]
			if st.Credential != nil {
				if err := add(at, storeScope(id), storeCredential, *st.Credential, entity.SecretRemoteCredential); err != nil {
					return err
				}
			}
			if err := scoped(at, storeScope(id), st.Settings); err != nil {
				return err
			}
		}
		// created refuses a secret at the scope of a record the file creates.
		created := func(at string, values map[string]json.RawMessage) error {
			for _, k := range slices.Sorted(maps.Keys(values)) {
				if _, named := s.d.Settings.SecretKind(k); named {
					return &planRefusal{reason: reasonInvalid, item: settingMark(at, k), err: errors.New("a secret at the scope of a record the file creates: create the record first, then name the secret in the next revision")}
				}
			}
			return nil
		}
		for _, name := range slices.Sorted(maps.Keys(f.Namespaces)) {
			at := "namespaces." + name + ".settings"
			var err error
			if id, ok := p.namespaces[name]; ok {
				err = scoped(at, namespaceScope(id), f.Namespaces[name].Settings)
			} else {
				err = created(at, f.Namespaces[name].Settings)
			}
			if err != nil {
				return err
			}
		}
		for _, name := range slices.Sorted(maps.Keys(f.Shares)) {
			at := "shares." + name + ".settings"
			sh, ok, err := tx.ShareNamed(name)
			switch {
			case err != nil:
			case ok:
				err = scoped(at, entity.SettingScope{Kind: entity.ScopeShare, ID: sh.ID}, f.Shares[name].Settings)
			default:
				err = created(at, f.Shares[name].Settings)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		return nil, err
	}
	seals := planSeals{}
	for _, t := range targets {
		v, ok := once[t.name]
		if !ok || !reflect.DeepEqual(v.owner, t.owner) || v.held != t.held || t.held && v.ref != t.ref {
			v = sealedValue{owner: t.owner, held: t.held, ref: t.ref}
			if v.sec, v.changed, err = s.sealOne(ctx, t); err != nil {
				return nil, err
			}
			once[t.name] = v
		}
		if v.changed {
			seals[t.name] = v.sec
		}
	}
	return seals, nil
}

// sealedValue is what an attempt sealed for one secret, and the owner,
// reference and held state it sealed it under.
type sealedValue struct {
	owner   entity.SecretOwner
	held    bool
	ref     entity.SecretRef
	sec     entity.Secret
	changed bool
}

// sealOne reads t's value from its reference and seals it as the next
// version of t's reference, or its first, reporting false and sealing
// nothing when the version held opens to the same value. A store's
// credential is checked as the store's create checks one. The value is
// cleared once sealed.
func (s *Server) sealOne(ctx context.Context, t sealTarget) (entity.Secret, bool, error) {
	v, err := referenced(t.from)
	if err != nil {
		return entity.Secret{}, false, &planRefusal{reason: reasonInvalid, item: t.name, err: err}
	}
	defer clear(v)
	if t.owner.Key == storeCredential && t.owner.Scope.Kind == entity.ScopeRemote {
		if err := remoteCredential(s.d, v, t.name); err != nil {
			return entity.Secret{}, false, judged(t.name, err)
		}
	}
	if t.held {
		if s.d.Opener == nil {
			return entity.Secret{}, false, errNoSealer
		}
		cur, err := s.d.Opener.Open(ctx, t.kind, t.owner, t.ref)
		if err != nil {
			return entity.Secret{}, false, err
		}
		same := bytes.Equal(cur, v)
		clear(cur)
		if same {
			return entity.Secret{}, false, nil
		}
	}
	if s.d.Sealer == nil {
		return entity.Secret{}, false, errNoSealer
	}
	sec, err := s.d.Sealer.Seal(ctx, t.kind, t.owner, t.ref, v, false)
	return sec, err == nil, judged(t.name, err)
}

// referenced reads the value r names: the environment variable's, or the
// file's with one trailing line ending dropped, as an editor leaves one. An
// empty value is refused, as the API refuses a secret stating none.
//
// ponytail: an env reference reads the node process's environment, which a
// reload cannot change, so a rotated value there needs a restart. Point the
// reference at a file once operators need rotation without one.
func referenced(r secretReference) ([]byte, error) {
	var v []byte
	if r.Env != "" {
		e, ok := os.LookupEnv(r.Env)
		if !ok {
			return nil, fmt.Errorf("the environment variable %s is not set", r.Env)
		}
		v = []byte(e)
	} else {
		b, err := os.ReadFile(r.File)
		if err != nil {
			return nil, fmt.Errorf("read the file %s: %w", r.File, err)
		}
		v = bytes.TrimSuffix(bytes.TrimSuffix(b, []byte("\n")), []byte("\r"))
	}
	if len(v) == 0 {
		return nil, errors.New("the reference names an empty value")
	}
	return v, nil
}
