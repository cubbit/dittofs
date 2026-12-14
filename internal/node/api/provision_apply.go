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

// ProvisionReport is what one provisioning apply did: the source, revision
// and content hash it applied, and every item the file declares, with what
// the apply did to it. An item whose CreateOnly is not empty was left as
// created, the fields named there differing from the file: a case the caller
// reports rather than refuses.
type ProvisionReport struct {
	Source   string
	Revision uint64
	Hash     [sha256.Size]byte
	Items    []ProvisionedItem
}

// ProvisionedItem is one item of an apply: its kind, its declaring name,
// what the apply did to it (create, replace, unchanged or
// create-only-differs; for a record the file no longer declares, released,
// pruned or prune-refused), its record's reference, the fields set at the
// record's creation that the file states otherwise with both values, a refused prune's
// refusal, a *planRefusal: a case the caller reports rather than refuses,
// and the ID of the operation a prune started, empty for none.
type ProvisionedItem struct {
	Kind       entity.ResourceKind
	Name       string
	Action     string
	Ref        []byte
	CreateOnly []CreateOnlyField
	Refusal    error
	Operation  string
}

// CreateOnlyField is a field set when its record was created whose value in
// the file differs from the record's: its name, the file's value and the
// record's, which the record keeps.
type CreateOnlyField struct {
	Field, File, Record string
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

// Provision applies file, a provisioning file, as the API would write each
// record it declares, in one Write: it reads the file's source record and
// refuses a revision below the one recorded (stale) and the recorded
// revision with another content (same_revision); plans the file inside the
// transaction, refusing a write to a record another source manages
// (other_source); marks every record the plan names with the file's source,
// declaring name, revision and hash; records the revision and hash; and
// commits one audit record per record written, actor's fields its actor and
// request, the first in the write's Audit and the rest in More; each
// record's change names the source, revision and item, and actor's request
// names what started the apply: a route's request, or, for the node's
// apply at start, the host as actor and the file's path on the host in its
// request, which only the caller knows. An actor request that is a JSON
// object also gains the file's source and revision once the file decodes,
// so the request names what was applied as well as what started it. On an error the report holds the
// source, revision and hash alone. The file's secrets are read from their
// references and sealed in the transaction, after the source is judged,
// each only when its value differs from the version held, and once: a
// retried attempt takes the version the first sealed.
// Every record the source marks that the file no longer declares is then
// released or, with prune, deleted (removeUndeclared); a prune the API
// refuses abandons the attempt, which runs again with that record left
// managed and reported, so a refused prune never refuses the file.
// The recorded revision and hash applied again is no refusal: its plan
// writes only what an API call changed, which managed records refuse, so
// nothing. It never waits for the node to apply what it committed, since at
// start nothing reconciles yet.
//
// A refusal is a *planRefusal naming the item and the reason, which
// ProvisionRefusal reads, and leaves the store as it was; any other error is
// the store's or the node's.
//
// decision: the apply is the API's own writes and judging, not a second
// writer beside it, and its one Write, audited, is the one the API makes
// outside the write adapter, which serves an HTTP request and so cannot
// carry a file. It is exported, beside New, Start, Stop and Close, for the
// node's apply at start alone. Withdraw this if a caller outside the node
// appears.
//
// ponytail: the whole file is one transaction, so a file is bounded by what
// the store commits at once, and one past it is refused too_large: measured
// on Badger with an 8 MiB memtable, a file of bare users passes it near
// 12,000 users. Batch the apply under a durable cursor once a file past that
// limit is needed.
func (s *Server) Provision(ctx context.Context, file []byte, actor entity.AuditRecord) (ProvisionReport, error) {
	if s.d.Store == nil {
		return ProvisionReport{}, errNoStore
	}
	if s.d.Settings == nil {
		return ProvisionReport{}, errNoTable
	}
	f, err := decodeProvisioning(file, s.d.Settings)
	if err != nil {
		var fe *fieldError
		item := ""
		if errors.As(err, &fe) {
			item = fe.field
		}
		return ProvisionReport{}, &planRefusal{reason: reasonInvalid, item: item, err: err}
	}
	hash, err := provisioningHash(f)
	if err != nil {
		return ProvisionReport{}, err
	}
	if req := map[string]any{}; json.Unmarshal(actor.Request, &req) == nil {
		req["source"], req["revision"] = f.Source, f.Revision
		actor.Request, _ = json.Marshal(req) // decoded JSON always encodes
	}
	newStores := map[string][16]byte{}
	for name := range f.Stores {
		newStores[name] = entity.NewShareID()
	}
	sealedOnce := map[string]sealedValue{}
	if actor.Node == (entity.NodeID{}) {
		actor.Node = s.d.Node
	}
	var rep ProvisionReport
	var first entity.AuditRecord
	var more []entity.AuditRecord
	// pruneRefused holds each prune an attempt found refused: the attempt
	// is abandoned and the apply runs again, that record left managed, so
	// each run adds one and the runs end.
	pruneRefused := map[string]error{}
	attempt := func(tx entity.ControlPlaneTx) error {
		rep = ProvisionReport{Source: f.Source, Revision: f.Revision, Hash: hash}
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
			rep.Items = append(rep.Items, ProvisionedItem{Kind: it.ref.Kind, Name: it.name, Action: it.action.String(), Ref: it.ref.ID, CreateOnly: it.createOnly})
			// A store has no record of its own: a new one's settings' items
			// audit it, and a replaced one is audited too, as its PATCH is,
			// since its patch also removes the settings the file dropped,
			// which no item names.
			if audited(it, marked) {
				recs = append(recs, provisionAudit(actor, f, it.ref, it.name, it.action.String()))
			}
		}
		removed, err := s.removeUndeclared(ctx, sourceGuard{tx, f.Source}, f, items, pruneRefused)
		if err != nil {
			return err
		}
		for _, it := range removed {
			rep.Items = append(rep.Items, it)
			if it.Action != actionPruneRefused {
				a := provisionAudit(actor, f, entity.ResourceRef{Kind: it.Kind, ID: it.Ref}, it.Name, it.Action)
				if it.Operation != "" {
					a.Outcome = []byte(it.Operation) // as the API's delete names the removal it started
				}
				recs = append(recs, a)
			}
		}
		if len(recs) == 0 {
			return errNothingWritten
		}
		first, more = recs[0], recs[1:]
		return nil
	}
	// ponytail: each refused prune costs a whole attempt more, the plan and
	// its judging run again, since a delete core may write before it
	// refuses and a transaction cannot undo part of itself. Judge every
	// prune in one probing attempt first, or take a savepoint per prune,
	// once a file pruning many records the API refuses shows the cost.
	for {
		err = s.d.Store.Write(ctx, entity.WriteMeta{Audit: &first, More: &more}, attempt)
		var pr *pruneRefusal
		if !errors.As(err, &pr) {
			break
		}
		if _, again := pruneRefused[pr.key]; again {
			err = fmt.Errorf("api: a prune refused twice: %w", pr.err)
			break
		}
		pruneRefused[pr.key] = pr.err
	}
	switch {
	case errors.Is(err, errNothingWritten):
		err = nil
	case errors.Is(err, kv.ErrTooLarge):
		err = &planRefusal{reason: reasonTooLarge, err: fmt.Errorf("the file's writes pass the store's limit of one transaction's bytes or entries: %w", err)}
	}
	if err != nil {
		return ProvisionReport{Source: f.Source, Revision: f.Revision, Hash: hash}, err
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

// ProvisionRefusal is the reason and the item an apply's refusal names, the
// reason one of invalid, refused, unresolved, unavailable, other_source,
// stale, same_revision and too_large; ok false for an error that is no
// refusal, the store's or the node's own.
func ProvisionRefusal(err error) (reason, item string, ok bool) {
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
// decision: only the puts are guarded, and the setting deletes, a plan's of
// a setting a store or namespace no longer states and a prune's. Every
// record a plan names is marked after, where markItem refuses one another
// source holds, and a prune deletes only a record whose mark it read as its
// own source's, a store's or namespace's settings with it, a scope only the
// source that marks the record can name. So a write the guard lets through
// cannot commit over another source's record. Guard the other deletes too
// if a prune ever deletes a record it did not read the mark of.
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
	if it.ref.Kind == entity.ResourceRemoteStore {
		return false, nil
	}
	r, ok, err := recordMark(tx, it.ref, it.principal)
	switch {
	case err != nil || !ok:
		return false, err
	case r.mark == m:
		return false, nil
	case r.mark.Source != "" && r.mark.Source != m.Source:
		return false, &planRefusal{reason: reasonOtherSource, item: it.item, err: managedRefusal(r.mark)}
	}
	return true, r.put(m)
}

// markedRecord is a record's provisioning mark as read in a transaction,
// its generation or version, which a delete of it expects, and put, which
// writes it again holding another mark.
type markedRecord struct {
	mark entity.Managed
	gen  uint64
	put  func(entity.Managed) error
}

// recordMark reads, in tx, the record ref names, a grant's or a quota's
// with principal; false when it is gone.
func recordMark(tx entity.ControlPlaneTx, ref entity.ResourceRef, principal entity.Principal) (markedRecord, bool, error) {
	id := [16]byte{}
	copy(id[:], ref.ID)
	var r markedRecord
	var ok bool
	var err error
	switch ref.Kind {
	case entity.ResourceNamespace:
		var n entity.Namespace
		n, ok, err = tx.Namespace(entity.NamespaceID(id))
		r = markedRecord{n.Managed, n.Generation, func(m entity.Managed) error { n.Managed = m; _, err := tx.PutNamespace(n, n.Generation); return err }}
	case entity.ResourceUser:
		var u entity.User
		u, ok, err = tx.User(userAt(id))
		r = markedRecord{u.Managed, u.Generation, func(m entity.Managed) error {
			u.Managed = m
			_, err := tx.PutUser(u, u.Generation, entity.Alloc{})
			return err
		}}
	case entity.ResourceGroup:
		var g entity.Group
		g, ok, err = tx.Group(groupAt(id))
		r = markedRecord{g.Managed, g.Generation, func(m entity.Managed) error {
			g.Managed = m
			_, err := tx.PutGroup(g, g.Generation, entity.Alloc{})
			return err
		}}
	case entity.ResourceShare:
		var sh entity.Share
		sh, ok, err = tx.Share(entity.ShareID(id))
		r = markedRecord{sh.Managed, sh.Generation, func(m entity.Managed) error { sh.Managed = m; _, err := tx.PutShare(sh, sh.Generation); return err }}
	case entity.ResourceGrant:
		var g entity.ShareGrant
		g, ok, err = tx.Grant(entity.ShareID(id), principal)
		r = markedRecord{g.Managed, g.Version, func(m entity.Managed) error { g.Managed = m; _, err := tx.SetGrant(g, g.Version); return err }}
	case entity.ResourceQuota:
		var q entity.Quota
		q, ok, err = tx.Quota(entity.ShareID(id), principal)
		r = markedRecord{q.Managed, q.Version, func(m entity.Managed) error { q.Managed = m; _, err := tx.SetQuota(q.Share, q, q.Version); return err }}
	case entity.ResourceSetting:
		scope, key, _ := settingRefAt(ref)
		var st entity.Setting
		st, ok, err = tx.Setting(scope, key)
		r = markedRecord{st.Managed, st.Generation, func(m entity.Managed) error { st.Managed = m; _, err := tx.PutSetting(st, st.Generation); return err }}
	default:
		return markedRecord{}, false, fmt.Errorf("api: a provisioning mark on a %s", ref.Kind)
	}
	if !ok || err != nil {
		return markedRecord{}, false, err
	}
	return r, true, nil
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

// The actions an apply reports for a record its source marks and the file
// no longer declares.
const (
	actionReleased     = "released"      // left in place, its mark dropped
	actionPruned       = "pruned"        // deleted as the API deletes it
	actionPruneRefused = "prune-refused" // its delete refused, the record left managed
)

// pruneRefusal ends an attempt of an apply whose prune of the record key
// names the API refused, err the refusal: the apply runs again leaving that
// record managed, since a delete core may write before it refuses, and
// every write of the attempt goes with it.
type pruneRefusal struct {
	key string
	err error
}

func (e *pruneRefusal) Error() string { return e.err.Error() }

// refKey is ref as a map key.
func refKey(ref entity.ResourceRef) string { return ref.Kind.String() + string(ref.ID) }

// removalOrder is the order an apply removes records in: shares first, so
// the grants, quotas and settings of a share whose removal the prune starts
// count as deleted; grants and quotas before the users and groups they
// name, whose deletion leaves their principal unread; namespaces after
// them, and stores, which their settings stand for, last, after the
// namespaces on them.
var removalOrder = []entity.ResourceKind{
	entity.ResourceShare, entity.ResourceGrant, entity.ResourceQuota, entity.ResourceUser,
	entity.ResourceGroup, entity.ResourceNamespace, entity.ResourceSetting,
}

// removeUndeclared handles, in tx, every record f's source marks that items,
// the file's plan, does not name: without f.Prune it drops the record's
// mark, leaving the record as it is; with it, it deletes the record as the
// API's delete of it does, a share through DeleteShare with f's snapshot
// disposition, its removal's operation started, and a user or group through
// its deletion's mark, its operation started. A store or a namespace no
// longer declared is pruned whole, its settings with it. A record whose
// prune refused names in refused, an earlier attempt's, is left managed and
// reported with its refusal. A node-scoped setting of another node is left
// to that node's apply, and a grant, quota or setting of a share being
// removed or retired is left to that removal, as deleted already.
//
// It returns one item per record it handled, named by the declaring name
// its mark held, or by the store's for a store pruned whole.
//
// decision: the removals run after the plan, in its transaction, so a file
// that drops a record and declares another under its name or path in one
// revision is refused by the plan, the name still held; and a namespace
// pruned with its last share is refused, reported, while that share's
// removal runs, since the share names it until the removal ends; the next
// reload after it prunes the namespace, and its store after. Withdraw this
// if operators need either in one reload: run the removals first, and prune
// a namespace as a follow-on of its shares' removals.
//
// ponytail: a pruned record's sealed secret versions outlive it, as they
// outlive the API's own delete of a setting or a store, since the secret
// provider's Delete takes no transaction. Delete them here when those
// deletes do.
func (s *Server) removeUndeclared(ctx context.Context, tx entity.ControlPlaneTx, f provisioningFile, items []planItem, refused map[string]error) ([]ProvisionedItem, error) {
	declared := map[string]bool{}
	for _, it := range items {
		declared[refKey(it.ref)] = true
	}
	refs, err := tx.ManagedBy(f.Source)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(refs, func(a, b entity.ResourceRef) int {
		return slices.Index(removalOrder, a.Kind) - slices.Index(removalOrder, b.Kind)
	})
	marked := map[string]bool{}
	for _, ref := range refs {
		marked[refKey(ref)] = true
	}
	ctx = adminOf(ctx)
	var out []ProvisionedItem
	whole := map[string]bool{} // the stores pruned whole, by key
	for _, ref := range refs {
		if declared[refKey(ref)] {
			continue
		}
		var scope entity.SettingScope
		var key string
		var principal entity.Principal
		share, child := entity.ShareID{}, false
		switch ref.Kind {
		case entity.ResourceSetting:
			scope, key, _ = settingRefAt(ref)
			if scope.Kind == entity.ScopeNode && entity.NodeID(scope.ID) != s.d.Node {
				continue
			}
			share, child = entity.ShareID(scope.ID), scope.Kind == entity.ScopeShare
		case entity.ResourceGrant, entity.ResourceQuota:
			copy(share[:], ref.ID)
			if len(ref.ID) > len(share) {
				// A quota's key needs its principal's kind, which the
				// reference lacks.
				//
				// decision: a grant or quota whose principal is gone is
				// left, released or not, since the principal's deletion
				// drops its grants and quotas and ManagedBy then drops their
				// rows. Withdraw this if a principal's deletion ever keeps
				// them.
				p, ok, err := principalIn(tx, entity.PrincipalID(ref.ID[len(share):]))
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				principal = p
			}
			child = true
		}
		if child {
			sh, ok, err := tx.Share(share)
			if err != nil {
				return nil, err
			}
			if !ok || sh.State == entity.ShareRemoving || sh.State == entity.ShareRetired {
				continue
			}
		}
		r, ok, err := recordMark(tx, ref, principal)
		if err != nil {
			return nil, err
		}
		if !ok || r.mark.Source != f.Source {
			continue
		}
		target, name := ref, r.mark.Name
		if f.Prune && ref.Kind == entity.ResourceSetting {
			// A store's and a namespace's settings are its spec: each goes
			// with its record's prune, once, when the source marks that
			// record and the file no longer declares it.
			ns, store := refKey(recordRef(entity.ResourceNamespace, scope.ID)), recordRef(entity.ResourceRemoteStore, scope.ID)
			switch storeName, ok := storeOfMark(name, key); {
			case scope.Kind == entity.ScopeNamespace && marked[ns] && !declared[ns]:
				continue
			case scope.Kind == entity.ScopeRemote && ok && !declared[refKey(store)]:
				if whole[refKey(store)] {
					continue
				}
				whole[refKey(store)] = true
				target, name = store, storeName
			}
		}
		it := ProvisionedItem{Kind: target.Kind, Name: name, Ref: target.ID}
		switch rerr, was := refused[refKey(target)]; {
		case !f.Prune:
			if err := r.put(entity.Managed{}); err != nil {
				return nil, err
			}
			it.Action = actionReleased
		case was:
			it.Action, it.Refusal = actionPruneRefused, rerr
		default:
			if it.Operation, err = s.prune(ctx, tx, f, target, r.gen, name); err != nil {
				var pr *planRefusal
				if errors.As(err, &pr) {
					return nil, &pruneRefusal{key: refKey(target), err: err}
				}
				return nil, err
			}
			it.Action = actionPruned
		}
		out = append(out, it)
	}
	return out, nil
}

// prune deletes the record ref names, at generation gen, through its kind's
// delete core, starting the operation the API's delete starts, whose ID it
// returns; a quota through its write, to no limit, since the API deletes
// one so. A refusal is a *planRefusal naming name.
func (s *Server) prune(ctx context.Context, tx entity.ControlPlaneTx, f provisioningFile, ref entity.ResourceRef, gen uint64, name string) (string, error) {
	id := [16]byte{}
	copy(id[:], ref.ID)
	rq := request[none]{ID: id, Expect: gen, d: s.d}
	var op apiv1.OpKind
	var err error
	switch ref.Kind {
	case entity.ResourceShare:
		// deleteShare's own work is this call, fed the disposition its
		// query names.
		err = tx.DeleteShare(entity.ShareID(id), f.PruneSnapshots, gen)
		op = apiv1.OpShareDelete
	case entity.ResourceUser:
		_, _, err = deleteUser(ctx, rq, struct{}{}, tx)
		op = apiv1.OpUserDelete
	case entity.ResourceGroup:
		_, _, err = deleteGroup(ctx, rq, struct{}{}, tx)
		op = apiv1.OpGroupDelete
	case entity.ResourceGrant:
		rq.Sub = idString([16]byte(ref.ID[len(id):]))
		_, _, err = deleteGrant(ctx, rq, struct{}{}, tx)
	case entity.ResourceQuota:
		in := writeIn[quotaDoc, struct{}]{ID: id, Expect: gen, d: s.d}
		if len(ref.ID) > len(id) {
			in.Sub = idString([16]byte(ref.ID[len(id):]))
		}
		_, _, err = putQuota(ctx, tx, in)
	case entity.ResourceNamespace:
		var keys []string
		if keys, err = settingKeys(namespaceScope)(ctx, rq); err == nil {
			_, _, err = deleteNamespace(ctx, rq, keys, tx)
		}
	case entity.ResourceRemoteStore:
		var keys []string
		if keys, err = settingKeys(storeScope)(ctx, rq); err == nil {
			_, _, err = deleteStore(ctx, rq, keys, tx)
		}
	case entity.ResourceSetting:
		scope, key, _ := settingRefAt(ref)
		err = deleteSettings(ctx, s.d, tx, scope, []string{key})
	default:
		return "", fmt.Errorf("api: %s: a prune of a %s", name, ref.Kind)
	}
	var started apiv1.Operation
	if err == nil && op != "" {
		started, err = start(ctx, tx, op, ref, opStart{})
	}
	return started.ID, judged(name, err)
}
