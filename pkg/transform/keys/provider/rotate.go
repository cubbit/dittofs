package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// RotateDataKey makes a new data key current for ns and the one it replaces
// retired, through the writer, so new pins take a new chain ID while every
// body sealed under the old key still decodes (RFC 5 Appendix B.3). It
// returns the new key's ID. The new key is drawn and wrapped once, raising
// the wrap count once, and a write restarted by another writer keeps it,
// retiring whichever data key is current then.
//
// A namespace with no data key, a non-encrypting one, is ErrUnknownMaterial
// and gains none; one whose data key is destroyed is ErrMaterialDestroyed and
// its record stays destroyed; with the key-file escrow gate shut it is
// ErrNotEscrowed; records that cannot be read are ErrMaterialUnavailable, and
// an ended ctx its own error, as loadRecords classes them. Each is refused
// before any wrap when the records show it at the call; a data key destroyed
// after that is refused by the write, its wrap counted, as the wrap count
// allows. A new wrap that does not open to its
// key is ErrMaterialUnavailable and writes no record; under a key file its
// wrap is still counted.
func (p *Provider) RotateDataKey(ctx context.Context, ns entity.NamespaceID) (keys.MaterialID, error) {
	if err := p.refuseClosed(); err != nil {
		return keys.MaterialID{}, err
	}
	rows, err := p.loadRecords(ctx, ns)
	if err != nil {
		return keys.MaterialID{}, err
	}
	if _, err := currentOf(ns, newSet(rows, nil), keys.KindDataKey); err != nil {
		return keys.MaterialID{}, err
	}
	// decision: the escrow gate is read once, before the wrap, and a
	// Reconfigure that shuts it while the write waits on its bucket still
	// commits the key, as CreateKeys does: the gate keeps unescrowed master
	// keys from wrapping, and this wrap was made after the gate was read
	// open. Read it again at the commit if a shut gate must ever stop a wrap
	// already made.
	judged, err := p.escrowed()
	if err != nil {
		return keys.MaterialID{}, err
	}

	key := make([]byte, keyLen)
	defer clear(key)
	if _, err := io.ReadFull(p.rand, key); err != nil {
		return keys.MaterialID{}, fmt.Errorf("provider: draw a data key for namespace %s: %w", ns, err)
	}
	u, err := uuid.NewRandomFromReader(p.rand)
	if err != nil {
		return keys.MaterialID{}, fmt.Errorf("provider: mint a data key ID for namespace %s: %w", ns, err)
	}
	id := string(u[:])
	wraps, err := p.wrapOpened(ctx, judged, sealIn{aad: wrapAAD(ns[:], keys.KindDataKey, id), key: key})
	if err != nil {
		return keys.MaterialID{}, err
	}
	s, err := parseStoredWrap(wraps[0])
	if err != nil {
		// wrapOpened has just opened this wrap, so only a custody whose
		// wrap and unwrap disagree on the format reaches here.
		return keys.MaterialID{}, fmt.Errorf("provider: the new wrap of namespace %s: %w: %w", ns, keys.ErrMaterialUnavailable, err)
	}
	fp, mk := fingerprint(key), bytes.Clone(s.masterKeyID)
	// decision: the wrap is made once and reused by every pass of the
	// write, with no check at the commit that its master key is still the
	// one wraps are made under: the key file's changes only by a master-key
	// rotation, and the key service's whenever it rotates in place (RFC 5
	// Appendix B.1). Once a rotation runs beside this, a key wrapped under
	// the old master key may commit after the re-wrap passed its namespace,
	// and the next rotation re-wraps it. Check the wrap's master key ID at
	// the commit once a re-wrap can run beside a rotation.

	err = p.write(ctx, ns, func(rows []Row) ([]Row, error) {
		cur, err := currentOf(ns, newSet(rows, nil), keys.KindDataKey)
		if err != nil {
			return nil, err
		}
		rec, err := decodeKeyRecord(cur.row.Record)
		if err != nil {
			return nil, fmt.Errorf("provider: data key %x of namespace %s: %w: %w", cur.row.ID, ns, keys.ErrMaterialUnavailable, err)
		}
		// Both records are stamped when this pass computes its change, so the
		// new key is current from when the old one stops being. The stamps are
		// in the keys object's bytes, which the put must match, so they run
		// ahead of the commit by as long as the bucket refuses the put.
		//
		// decision: so a rotation whose put the bucket refuses for a while can
		// commit after a later-stamped one, and Status's CurrentSince can move
		// backwards. Nothing orders by the stamp today; stamp at the commit,
		// or refuse a stamp older than the current one's, once something does.
		now := p.now().UnixNano() // one reading, so the two stamps cannot invert
		rec.since = now
		fresh := Row{Kind: keys.KindDataKey, ID: id, State: stateCurrent, Record: keyRecord{fingerprint: fp, since: now, masterKeyID: mk, key: wraps[0]}.encode()}
		return []Row{{Kind: keys.KindDataKey, ID: cur.row.ID, State: stateRetired, Record: rec.encode()}, fresh}, nil
	})
	if err != nil {
		return keys.MaterialID{}, err
	}
	return keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: id, Fingerprint: fp}, nil
}

// errRotationKeyChanged stops a master-key rotation whose key a Reconfigure
// replaced as current while it ran: the escrow gate no longer judges it.
var errRotationKeyChanged = errors.New("provider: the master key changed during the rotation")

// errStaleRewrap ends a re-wrap's change that found a record wrapped under
// another master key with no new wrap made for it yet.
var errStaleRewrap = errors.New("provider: a record to re-wrap has no wrap yet")

// RotateMasterKey re-wraps, under the custody's primary master key, every key
// record of every namespace of the configuration whose stored wrap names
// another master key, through the writer, so each re-wrapped record is in its
// namespace's keys object before it commits (RFC 5 Appendix B.3). It changes
// no key and no stored body, and leaves a clear chunk-ID key and a destroyed
// record as they are. Each re-wrap is made once and counted once as a wrap;
// a namespace whose records another writer changes meanwhile re-wraps only
// what changed. A namespace already re-wrapped is skipped, so a rotation cut
// short is finished by running it again. A namespace whose re-wrap fails
// keeps its master key and the rotation moves on, returning the failures
// joined. With the key-file escrow gate shut, a configuration where any
// namespace encrypts is ErrNotEscrowed before any wrap. A re-wrap the
// primary's wrap count refuses, keys.ErrWrapLimit, and an ended ctx stop the
// rotation at the next namespace with a stale record, the namespaces not
// reached keeping their master key; each failing namespace before that may
// have spent wraps of the primary's count. The move-on covers only failures
// after the walk: a Load, or a record that does not decode before the walk
// finds a namespace encrypting, fails the whole rotation, and a bucket error
// the writer retries holds the rotation on that namespace until ctx ends.
//
// The primary is read once, after the walk: under a key file it is the key
// the gate judged, and the rotation wraps under it to the end. The gate is
// read again before each namespace with a stale record, and before each
// retry of its re-wrap, so a pass withdrawn meanwhile stops the rotation at
// the next of those, ErrNotEscrowed, and a Reconfigure that made another key
// current stops it there too, since the gate no longer judges
// the key under wrap; a run after it moves what that left behind.
func (p *Provider) RotateMasterKey(ctx context.Context) error {
	if err := p.refuseClosed(); err != nil {
		return err
	}
	type nsRows struct {
		ns   entity.NamespaceID
		rows []Row
	}
	// ponytail: holds every namespace's records for the whole call, where the
	// loop below needs only the IDs and the flag, rewrap reading the rows
	// again on a restart. Stream per namespace, one more Load each, when a
	// rotation over many namespaces shows its memory in a profile.
	var all []nsRows
	encrypting := false
	err := p.walk(ctx, func(ns entity.NamespaceID, rows []Row, owned bool, ownErr error) error {
		all = append(all, nsRows{ns, rows})
		if encrypting || !slices.ContainsFunc(rows, func(r Row) bool { return encryptingKind(r.Kind) }) {
			return nil
		}
		// Only a namespace whose records this custody opens is the
		// configuration's: another's deleted namespace, which the listing
		// also reaches, shuts no gate here.
		encrypting = owned
		return ownErr
	})
	if err != nil {
		return err
	}
	if encrypting {
		p.encrypting.Store(true)
	}
	mk, err := p.wrapGate(encrypting)
	if err != nil {
		return err
	}
	var primary []byte
	if mk != nil {
		primary = bytes.Clone(mk.id[:])
	} else if primary, err = p.custody.primary(ctx); err != nil {
		return fmt.Errorf("provider: read the primary master key: %w", err)
	}
	// decision: a namespace whose write keeps failing on its bucket, a put
	// or a read the writer retries, holds the rotation until ctx ends, and the
	// namespaces after it are not reached: the writer cannot tell a bucket
	// that will recover from one that will not. Give each namespace's re-wrap
	// its own deadline once one refusing bucket must not hold the others.
	//
	// ponytail: a failure every namespace shares, a key service or a records
	// store that is down, is met once per namespace and every failure is
	// joined, however many, and each namespace failing after its wraps (a
	// keys store that does not open, a commit that fails) spends them again on
	// every run. Stop after a run of failures of one cause, and
	// cap what is joined, once a rotation over the namespaces meets one.
	var failed []error
	for _, t := range all {
		// A record that does not decode is reported below, by anyStale or
		// by rewrap, whichever reaches it first. The master keys tell another
		// configuration's draining namespace from this one's records under a
		// key file left out of Config.
		if n, ids := p.unowned(t.ns, t.rows); n > 0 {
			p.log.WarnContext(ctx, "key records under a master key this provider does not own are left as they are", "namespace", t.ns.String(), "records", n, "master_keys", ids)
		}
		// A namespace with nothing to re-wrap is not written, so a rotation
		// run again opens no keys object of a namespace it finished.
		stale, err := p.anyStale(t.ns, t.rows, primary)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		if !stale {
			continue
		}
		// The gate is read again before each namespace with a stale record,
		// and before each retry of its re-wrap, so a pass withdrawn
		// during the rotation stops it: a wrap in flight finishes under the
		// key it started with, and no namespace after it starts. The gate
		// judges the current key, so once a Reconfigure has made another key
		// current it no longer speaks for mk, and the rotation stops too.
		// An ended ctx stops the rotation before the next namespace starts,
		// so that namespace is named as never started; checked before the
		// gate, so a cancelled rotation reports its cancel.
		if err := ctx.Err(); err != nil {
			failed = append(failed, fmt.Errorf("provider: rotation stopped before namespace %s: %w", t.ns, err))
			return errors.Join(failed...)
		}
		// A refusal here comes before the namespace starts, so it carries
		// the same label as a ctx stop at this point.
		if err := p.rotationGate(encrypting, mk); err != nil {
			failed = append(failed, fmt.Errorf("provider: rotation stopped before namespace %s: %w", t.ns, err))
			return errors.Join(failed...)
		}
		// decision: a namespace whose keys object resolves to no store, an
		// orphan of a namespace create that made its keys and then failed, is
		// skipped with a warning before any wrap: no record names its store,
		// so its records could never be written, and failing on it would fail
		// every rotation of the configuration. Its records stay under the old
		// master key, which the retired file's removal then still refuses
		// for, until a namespace's removal erases them. Withdraw it once
		// orphaned records are swept.
		if _, err := p.objects(ctx, t.ns); errors.Is(err, keys.ErrUnknownMaterial) {
			p.log.WarnContext(ctx, "key records of a namespace with no store are left under their master key", "namespace", t.ns.String(), "err", err)
			continue
		}
		if err := p.rewrap(ctx, t.ns, t.rows, primary, mk, encrypting); err != nil {
			// Named, since a joined ctx or wrap-count error names no
			// namespace; a ctx that ends inside it fails this namespace.
			failed = append(failed, fmt.Errorf("provider: re-wrap namespace %s: %w", t.ns, err))
			// The primary at its wrap limit stops the rotation rather than
			// spend its last wraps on a smaller namespace further on; an
			// ended ctx would fail every namespace after it.
			if errors.Is(err, keys.ErrWrapLimit) || ctx.Err() != nil {
				return errors.Join(failed...)
			}
		}
	}
	return errors.Join(failed...)
}

// anyStale reports whether a row of rows, ns's records, is stale.
func (p *Provider) anyStale(ns entity.NamespaceID, rows []Row, primary []byte) (bool, error) {
	for _, row := range rows {
		stale, _, err := p.stale(ns, row, primary)
		if err != nil || stale {
			return stale, err
		}
	}
	return false, nil
}

// walk calls fn with the key records of every namespace of the
// configuration, those KeyRecords.Namespaces lists for Deps.Store, and
// ownsAny's answer on them, stopping at fn's first error; fn decides whether
// ownsAny's error fails the walk.
//
// decision: the listing also reaches every deleted namespace whose records
// await their drain, this configuration's and others', and a deleted
// namespace's records the custody owns are re-wrapped, and pin their key
// against a drop, as a live one's are: until the drain they still open
// readable bodies. Skip them, leaving the old key file in use until the drain
// removes them, if re-wrapping a deleted namespace's keys must ever be
// avoided.
//
// The walk fails closed on a namespace this provider has loaded keys for
// that the listing leaves out while it still holds records: a Store naming
// another store lists only the namespaces whose record is gone, and a walk
// over it would pass a drop check over records it never read.
//
// decision: the cross-check sees only the namespaces loaded since start, so
// a fresh provider whose cache is empty, under a wrong Store, still walks
// too little and a drop check passes. The walk at open time, which loads
// every namespace of the configuration, closes it; until then this catches a
// mis-wired Store on any provider that has served a namespace.
//
// ponytail: loads every namespace of the configuration, one Load each, for
// every master-key rotation and every Reconfigure that drops a key file.
// Index the records by master key ID when a rotation over the namespaces
// shows the walk in a profile.
func (p *Provider) walk(ctx context.Context, fn func(ns entity.NamespaceID, rows []Row, owned bool, ownErr error) error) error {
	// The served namespaces are read before the listing, so one whose first
	// records commit in between is in the listing as well. A namespace cached
	// empty before the snapshot whose first records commit after the listing
	// is still refused: that fails closed, and a rerun passes.
	p.cache.mu.RLock()
	served := slices.Collect(maps.Keys(p.cache.sets))
	p.cache.mu.RUnlock()
	nss, err := p.records.Namespaces(ctx, p.store)
	if err != nil {
		return fmt.Errorf("provider: list the namespaces of the configuration: %w", err)
	}
	if err := p.listsServed(ctx, served, nss); err != nil {
		return err
	}
	foreign := 0
	for _, ns := range nss {
		rows, err := p.loadRecords(ctx, ns)
		if err != nil {
			return err
		}
		// A record that does not decode is left to fn: RotateMasterKey fails
		// on it here or in anyStale or rewrap, and stillWrapping in liveWrap.
		owned, ownErr := p.ownsAny(ns, rows)
		if ownErr == nil && !owned {
			foreign++
		}
		if err := fn(ns, rows, owned, ownErr); err != nil {
			return err
		}
	}
	p.log.DebugContext(ctx, "walked the namespaces of the configuration", "store", fmt.Sprintf("%x", p.store), "namespaces", len(nss), "not_owned", foreign)
	return nil
}

// listsServed refuses nss, a listing of the configuration's namespaces, when
// it leaves out one of served, the namespaces whose keys this provider had
// loaded before the listing, whose records are not gone: a drained namespace
// may stay cached, and holds nothing a walk must reach.
func (p *Provider) listsServed(ctx context.Context, served, nss []entity.NamespaceID) error {
	listed := make(map[entity.NamespaceID]struct{}, len(nss))
	for _, ns := range nss {
		listed[ns] = struct{}{}
	}
	for _, ns := range served {
		if _, ok := listed[ns]; ok {
			continue
		}
		rows, err := p.loadRecords(ctx, ns)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			return fmt.Errorf("provider: namespace %s whose keys this provider serves is not listed under store %x", ns, p.store)
		}
	}
	return nil
}

// unowned counts the rows of rows, ns's records, holding a wrap the custody
// does not own, by its owns, and returns the distinct master key IDs those wraps
// name, in hex, in the order first met.
//
// decision: a row that does not decode is skipped here, since only the Warn
// reads this count, and anyStale or rewrap decode the same rows and fail the
// namespace on it. Report it here too if this count ever gates anything.
func (p *Provider) unowned(ns entity.NamespaceID, rows []Row) (int, []string) {
	n := 0
	var ids []string
	for _, row := range rows {
		rec, live, err := liveWrap(ns, row)
		if err != nil || !live || p.custody.owns(rec.masterKeyID) {
			continue
		}
		n++
		// The ID is read from the store and of any length, so its hex is cut.
		if id := fmt.Sprintf("%x", rec.masterKeyID[:min(len(rec.masterKeyID), maxLoggedKeyID)]); !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return n, ids
}

// rotationGate is the escrow gate a rotation reads before each wrap under
// mk: once Close has run it refuses with ErrClosed; shut, it refuses as
// wrapGate does, and once a Reconfigure has made
// another key current it refuses with errRotationKeyChanged, since the gate
// then judges that key and no longer mk.
func (p *Provider) rotationGate(encrypting bool, mk *fileKey) error {
	// A closed provider opens and wraps no more keys.
	if err := p.refuseClosed(); err != nil {
		return err
	}
	judged, err := p.wrapGate(encrypting)
	if err != nil {
		return err
	}
	if judged != nil && mk != nil && judged.id != mk.id {
		return fmt.Errorf("%w: master key %x, under which the rotation wraps, is no longer current; run RotateMasterKey again", errRotationKeyChanged, mk.id)
	}
	return nil
}

// rewrap re-wraps under primary every record of ns, whose rows were last
// read as rows, that names another master key, through the writer, wrapping
// under mk as wrapWith does. made keeps each new record by the old one it
// replaces, so a change run again on unchanged records wraps nothing more; a
// record the change finds with no new one is wrapped on the next try, against
// the rows then read, until ctx ends or rotationGate, read again with
// encrypting before each retry, refuses.
func (p *Provider) rewrap(ctx context.Context, ns entity.NamespaceID, rows []Row, primary []byte, mk *fileKey, encrypting bool) error {
	made := make(map[rewrapID][]byte)
	// ponytail: an errStaleRewrap retry starts again at once, each spin
	// opening the keys object and raising the wrap count for what it wraps;
	// made keeps progress monotone, so the spins end once writers stop
	// changing ns. Wait as write's backoff does if a profile shows spins.
	for first := true; ; first = false {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A retry wraps again, so the gate is read again before it, as
		// before each namespace.
		if !first {
			if err := p.rotationGate(encrypting, mk); err != nil {
				return err
			}
		}
		if err := p.wrapAgain(ctx, ns, rows, primary, mk, made); err != nil {
			return err
		}
		err := p.write(ctx, ns, func(rows []Row) ([]Row, error) {
			var out []Row
			for _, row := range rows {
				stale, _, err := p.stale(ns, row, primary)
				if err != nil {
					return nil, err
				}
				if !stale {
					continue
				}
				rec, ok := made[rewrapKey(row)]
				if !ok {
					return nil, errStaleRewrap
				}
				out = append(out, Row{Kind: row.Kind, ID: row.ID, State: row.State, Record: rec})
			}
			return out, nil
		})
		if !errors.Is(err, errStaleRewrap) {
			return err
		}
		if rows, err = p.loadRecords(ctx, ns); err != nil {
			return err
		}
	}
}

// wrapAgain makes, in one wrap under primary, the new record of every row of
// ns that names another master key and has none in made yet, and adds them to
// made.
func (p *Provider) wrapAgain(ctx context.Context, ns entity.NamespaceID, rows []Row, primary []byte, mk *fileKey, made map[rewrapID][]byte) error {
	var todo []Row
	var recs []keyRecord
	var seals []sealIn
	defer func() {
		for _, s := range seals {
			clear(s.key)
		}
	}()
	for _, row := range rows {
		stale, rec, err := p.stale(ns, row, primary)
		if err != nil {
			return err
		}
		if !stale || made[rewrapKey(row)] != nil {
			continue
		}
		// open refuses what a read refuses, so no record Get would refuse is
		// re-wrapped into one it serves.
		key, _, err := p.open(ctx, ns, nil, row)
		if err != nil {
			return fmt.Errorf("provider: %s %x of namespace %s: %w: %w", row.Kind, row.ID, ns, keys.ErrMaterialUnavailable, err)
		}
		aad := wrapAAD(ns[:], row.Kind, row.ID)
		todo, recs, seals = append(todo, row), append(recs, rec), append(seals, sealIn{aad: aad, key: key})
	}
	if len(seals) == 0 {
		return nil
	}
	wraps, err := p.wrapOpened(ctx, mk, seals...)
	if err != nil {
		return err
	}
	for i, row := range todo {
		s, err := parseStoredWrap(wraps[i])
		if err != nil {
			return err
		}
		rec := recs[i]
		rec.masterKeyID, rec.key = bytes.Clone(s.masterKeyID), wraps[i]
		made[rewrapKey(row)] = rec.encode()
	}
	return nil
}

// stale reports whether row, one of ns's records, is wrapped under a master
// key other than primary that the custody opens, and returns its record. A
// clear key and a destroyed record are never stale.
//
// decision: a record the custody does not own, by its owns, is not stale and is
// skipped, RotateMasterKey logging its namespace at Warn and returning nil: it is most often a
// record of another configuration, which the listing reaches when its
// namespace record is gone, and this provider must never wrap it under its
// own key. The skip cannot tell such a record from one of this
// configuration's under a key file no longer named: New opens the files its
// Config names and runs no drop check, so a restart that leaves a file out
// strands every record under it, and the rotation still returns nil, after
// which an operator may retire that file. Report the records skipped, as a
// typed error or a count, once a skipped record must be told apart.
func (p *Provider) stale(ns entity.NamespaceID, row Row, primary []byte) (bool, keyRecord, error) {
	rec, live, err := liveWrap(ns, row)
	if err != nil || !live {
		return false, rec, err
	}
	if bytes.Equal(rec.masterKeyID, primary) || !p.custody.owns(rec.masterKeyID) {
		return false, rec, nil
	}
	return true, rec, nil
}

// ownsAny reports whether a live wrap of rows, ns's records, is the
// custody's, by its owns.
func (p *Provider) ownsAny(ns entity.NamespaceID, rows []Row) (bool, error) {
	for _, row := range rows {
		rec, live, err := liveWrap(ns, row)
		if err != nil {
			return false, err
		}
		if live && p.custody.owns(rec.masterKeyID) {
			return true, nil
		}
	}
	return false, nil
}

// liveWrap decodes row, one of ns's records, and reports whether it holds a
// wrap under a master key: a destroyed record and a clear key do not, and a
// destroyed record is not decoded.
//
// decision: a record that does not decode ends every walk that reaches it,
// so a rotation and a key-file drop both refuse until that one row is
// repaired or removed, and nothing skips it: a custody fails closed on a
// record it cannot read. Skip and report such rows instead if an operator
// must ever rotate past one.
func liveWrap(ns entity.NamespaceID, row Row) (keyRecord, bool, error) {
	if row.State == stateDestroyed {
		return keyRecord{}, false, nil
	}
	rec, err := decodeKeyRecord(row.Record)
	if err != nil {
		return keyRecord{}, false, fmt.Errorf("provider: %s %x of namespace %s: %w: %w", row.Kind, row.ID, ns, keys.ErrMaterialUnavailable, err)
	}
	return rec, len(rec.masterKeyID) > 0, nil
}

// rewrapID names a record a re-wrap replaces: its kind, ID and bytes.
type rewrapID struct{ kind, id, record string }

func rewrapKey(row Row) rewrapID { return rewrapID{row.Kind, row.ID, string(row.Record)} }

// MasterKeysNamed returns each master key ID a live wrap of the store's key
// records names, once each, read from records alone, so it answers on a node
// whose provider for the store is not running. It walks the namespaces
// Namespaces lists for store and splits them by own: the keys of a namespace
// own reports in own, the rest, deleted or never-created namespaces of any
// store, in other. A record of an own namespace that does not decode fails
// it, as it fails every walk (liveWrap); one of another namespace is skipped,
// since it is no record of this store's to judge.
//
// ponytail: one Load per namespace on every call, the cost walk carries too.
// Index the records by master key ID when a store's namespaces make a
// retired file's removal slow.
func MasterKeysNamed(ctx context.Context, records KeyRecords, store [16]byte, own func(entity.NamespaceID) (bool, error)) (mine, other [][]byte, err error) {
	nss, err := records.Namespaces(ctx, store)
	if err != nil {
		return nil, nil, fmt.Errorf("provider: list the namespaces of the configuration: %w", err)
	}
	add := func(list [][]byte, id []byte) [][]byte {
		if slices.ContainsFunc(list, func(x []byte) bool { return bytes.Equal(x, id) }) {
			return list
		}
		return append(list, bytes.Clone(id))
	}
	for _, ns := range nss {
		ours, err := own(ns)
		if err != nil {
			return nil, nil, err
		}
		rows, err := records.Load(ctx, ns)
		if err != nil {
			return nil, nil, fmt.Errorf("provider: load the key records of namespace %s: %w", ns, err)
		}
		for _, row := range rows {
			rec, live, err := liveWrap(ns, row)
			switch {
			case err != nil && ours:
				return nil, nil, err
			case err != nil || !live:
			case ours:
				mine = add(mine, rec.masterKeyID)
			default:
				other = add(other, rec.masterKeyID)
			}
		}
	}
	return mine, other, nil
}
