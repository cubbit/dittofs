package content

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// KeyEncrypts is the namespace's bound encrypts key, as RFC 13 Appendix B
// spells it.
const KeyEncrypts = "encrypts"

// encryptsSetting is whether a namespace's chain has an encrypt stage,
// stated at its creation and never changed (RFC 5 §3.2, RFC 13 §5.1). The
// namespace's create compares it with its store's chain; the bound gate
// refuses every later change.
type encryptsSetting struct {
	Encrypts bool `json:"encrypts" class:"bound"`
}

// Validate accepts either value: which one a namespace may state is judged
// against its store's chain by the create, which knows the store.
func (encryptsSetting) Validate() error { return nil }

// Encrypting reports whether a store's remote.transforms, as stored, holds a
// transform of the encrypt stage: what a namespace created on the store must
// state as its encrypts. An absent row is the default, the empty chain. A
// name this binary does not register counts as encrypting, as the store's
// own encrypt-stage check counts it.
//
// decision: an unregistered name is a guess, and the guess is bound: with
// nodes of mixed releases, an older node creating a namespace, or
// backfilling one, over a newer node's compressor writes encrypts true for
// good, and the namespace refuses every body that compressor writes without
// encryption. Guessing true fails closed, where guessing false would let an
// encrypting namespace hold plaintext. Such a namespace cannot be repaired:
// once it states true over a chain with no encrypt stage, a newer node cannot
// add one, since the store's check refuses adding the encrypt stage while a
// namespace names the store. Replace the guess with the stage each
// transform declares in the stored chain once a chain entry carries it.
func Encrypting(transforms json.RawMessage) (bool, error) {
	if len(transforms) == 0 {
		return false, nil
	}
	var list []transformSetting
	if err := json.Unmarshal(transforms, &list); err != nil {
		return false, fmt.Errorf("remote: the stored %s does not decode: %w", keyTransforms, err)
	}
	return mayEncrypt(list), nil
}

// NamespaceReader is what the Encrypts lookup reads of the control plane:
// the namespaces, one namespace's record, and one setting at a namespace's
// scope.
type NamespaceReader interface {
	Namespaces(ctx context.Context, after entity.NamespaceID) iter.Seq2[entity.Namespace, error]
	Namespace(ctx context.Context, id entity.NamespaceID) (entity.Namespace, bool, error)
	Setting(ctx context.Context, scope entity.SettingScope, key string) (entity.Setting, bool, error)
}

// The backoff between retries of a failed fill: it doubles from
// encryptsRetryMin after each failed round up to encryptsRetryMax.
const (
	encryptsRetryMin = time.Second
	encryptsRetryMax = time.Minute
)

// Encrypts is the chain's Deps.Encrypts: whether each namespace encrypts, as
// its bound setting says, answered from a map alone. The map is filled off
// the decode path, with the filler's own context: every namespace of a store
// when its chain is built (FillStore), and one namespace at its create and
// its open (Fill). A fill that fails is retried by Run, in the background.
//
// ponytail: known keeps a namespace's answer for the process's life, a
// deleted namespace's too, one entry per namespace the node ever filled.
// Drop an entry when the namespace's binding goes, once the node composes
// the chain and its bindings, if the count of namespaces created and deleted
// over a node's life shows in its memory.
type Encrypts struct {
	cp    NamespaceReader
	clock engine.Clock
	log   *slog.Logger
	// known is replaced whole by each fill, a copy with its answers added, so
	// Lookup reads no lock and never sees a map half written.
	known atomic.Pointer[map[entity.NamespaceID]bool]
	// wake asks Run to retry now; one pending signal is enough.
	wake chan struct{}
	// waiting is whether a fill waits for a retry, so Lookup wakes Run only
	// then, without the lock; set with the two sets below.
	waiting atomic.Bool
	// parked, when set, is called each time Run waits, with whether it
	// listens for a wake.
	parked func(wake bool)

	mu sync.Mutex // serialises the copy and replace of known, and guards the two sets below
	// The fills that failed and wait for Run: whole stores, whose listing
	// failed, and namespaces, whose read failed.
	stores     map[[16]byte]struct{}
	namespaces map[entity.NamespaceID]struct{}
}

// NewEncrypts returns a lookup over cp that knows no namespace yet; Run's
// backoff waits on clock, and a round of it that fails is logged to log, or
// nowhere when log is nil.
func NewEncrypts(cp NamespaceReader, clock engine.Clock, log *slog.Logger) *Encrypts {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	e := &Encrypts{
		cp: cp, clock: clock, log: log, wake: make(chan struct{}, 1),
		stores: map[[16]byte]struct{}{}, namespaces: map[entity.NamespaceID]struct{}{},
	}
	e.known.Store(&map[entity.NamespaceID]bool{})
	return e
}

// Lookup reports whether ns encrypts. It reads only the map: a namespace the
// map does not hold is answered true, nothing is stored for it, and, while a
// failed fill waits, Run is woken to retry it, without waiting for it. So the
// chain's owner must Fill each namespace at its create and its open: one no
// fill reached is answered true for good, and wakes nothing, since no retry
// would reach it.
//
// decision: a namespace not yet filled is answered as encrypting, so a body
// without the encrypt stage is refused as malformed until the fill lands,
// rather than trusted: failing closed costs a read refused that should not
// have been, failing open admits a planted plaintext body. On a store whose
// chain does not encrypt, Pin refuses the namespace's puts with
// ErrNoEncryptStage until then too, the same refusal a namespace filled as
// encrypting earns, which is the configuration's fault. No exported query
// tells the two apart today, Known being for tests alone, so the caller that
// pins will need one to retry the refusal for a namespace not yet filled
// rather than report it as a configuration fault. A failed read is never cached, so the answer is
// corrected by the next fill that succeeds. Withdraw it only if the chain's
// decode can wait on a read of the control plane.
func (e *Encrypts) Lookup(ns entity.NamespaceID) bool {
	if v, ok := (*e.known.Load())[ns]; ok {
		return v
	}
	if e.waiting.Load() {
		e.signal()
	}
	return true
}

// Known reports ns's answer as a fill stored it, and whether one did, without
// Lookup's default or its wake.
//
// decision: only tests call Known, to tell a namespace filled as encrypting
// from one Lookup answers true for want of a fill. Drop it if a caller of the
// lookup can tell the two apart otherwise.
func (e *Encrypts) Known(ns entity.NamespaceID) (encrypts, ok bool) {
	encrypts, ok = (*e.known.Load())[ns]
	return encrypts, ok
}

// FillStore reads whether each namespace naming store encrypts, as the
// store's chain is built. A namespace whose read fails is recorded for Run to
// retry, and the fill goes on to the next; a listing that fails records the
// store. It keeps what it read and returns the failures joined.
//
// ponytail: it lists every namespace of the node to find the store's, one
// listing per store whose chain is built. Walk the store's reverse index, the
// one StoreNamed reads, once the control plane lists a store's namespaces
// through it, if the stores' chain builds show in a node's start.
func (e *Encrypts) FillStore(ctx context.Context, store [16]byte) error {
	return e.fillStore(ctx, store, true)
}

// fillStore is FillStore, waking Run on a failure only when wake is set.
func (e *Encrypts) fillStore(ctx context.Context, store [16]byte, wake bool) error {
	got := map[entity.NamespaceID]bool{}
	failed := map[entity.NamespaceID]error{}
	var listErr error
	for n, err := range e.cp.Namespaces(ctx, entity.NamespaceID{}) {
		if err != nil {
			listErr = err
			break
		}
		if n.Store != store {
			continue
		}
		v, gone, err := e.read(ctx, n.ID)
		switch {
		case err != nil:
			failed[n.ID] = err
		case !gone:
			got[n.ID] = v
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.settle()
	e.add(got)
	errs := make([]error, 0, len(failed)+1)
	for id, err := range failed {
		e.namespaces[id] = struct{}{}
		errs = append(errs, fmt.Errorf("namespace %s: %w", id, err))
	}
	for id := range got {
		delete(e.namespaces, id)
	}
	if listErr != nil {
		e.stores[store] = struct{}{}
		errs = append(errs, fmt.Errorf("list the namespaces: %w", listErr))
	} else {
		delete(e.stores, store)
	}
	if len(errs) == 0 {
		return nil
	}
	if wake {
		e.signal()
	}
	return fmt.Errorf("encrypts: fill the namespaces of store %x: %w", store, errors.Join(errs...))
}

// Fill reads whether ns encrypts, at its create or its open, before a
// binding serves it. On a failure it records ns for Run to retry and returns
// the error. A namespace whose record is gone is no longer retried.
func (e *Encrypts) Fill(ctx context.Context, ns entity.NamespaceID) error {
	return e.fill(ctx, ns, true)
}

// fill is Fill, waking Run on a failure only when wake is set.
func (e *Encrypts) fill(ctx context.Context, ns entity.NamespaceID, wake bool) error {
	v, gone, err := e.read(ctx, ns)
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.settle()
	switch {
	case err != nil:
		e.namespaces[ns] = struct{}{}
		if wake {
			e.signal()
		}
		return fmt.Errorf("encrypts: fill namespace %s: %w", ns, err)
	case !gone:
		e.add(map[entity.NamespaceID]bool{ns: v})
	}
	delete(e.namespaces, ns)
	return nil
}

// Run retries the fills that failed until ctx ends: at once when woken, by a
// failed fill or a lookup of a namespace the map lacks, unless the last
// round failed, else after the backoff, which doubles after each round that
// fails, up to encryptsRetryMax, and resets after one that succeeds. With
// nothing to retry it waits for a wake alone.
//
// decision: after a round that fails, a wake waits out the backoff too, so a
// fill that fails for good, a namespace holding no encrypts or one that is
// not true or false, costs one round per backoff however often it is looked
// up, rather than rounds back to back for the process's life. The price is a
// namespace whose fill fails during the backoff waits up to encryptsRetryMax
// for its retry, answered as encrypting meanwhile. The backoff is the whole
// set's: one namespace whose fill fails for good keeps every round failing,
// so the backoff stays up, and every fill that fails later, for the
// process's life, waits up to encryptsRetryMax for its retry. Back off each
// namespace on its own if that wait shows in a namespace's first writes.
func (e *Encrypts) Run(ctx context.Context) {
	backoff := encryptsRetryMin
	failed := false
	for {
		var wait <-chan struct{}
		if e.pending() {
			wait = e.clock.After(backoff)
		}
		wake := e.wake
		if failed && wait != nil {
			wake = nil
		}
		if e.parked != nil {
			e.parked(wake != nil)
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-wait:
		}
		err := e.retry(ctx)
		failed = err != nil
		switch {
		case err == nil:
			backoff = encryptsRetryMin
		case ctx.Err() != nil:
			// The round failed because the node is stopping, not the
			// control plane; Run returns at its next wait.
		default:
			backoff = min(2*backoff, encryptsRetryMax)
			first, fills := err, 1
			if j, ok := err.(interface{ Unwrap() []error }); ok {
				first, fills = j.Unwrap()[0], len(j.Unwrap())
			}
			e.log.Warn("encrypts: a retry of the failed fills failed; namespaces not filled are answered as encrypting",
				"fills_failed", fills, "first_error", first, "retry_in", backoff)
		}
	}
}

// retry runs each failed fill again, and returns their failures joined, one
// per failed fill. The
// round's own failures do not wake Run; a fill of another caller failing
// during the round still does, though Run holds that wake to the backoff
// after a round that failed.
//
// ponytail: each namespace the round fills is added on its own, so a round
// that fills N of them copies the map up to N times, O(N²) entries. Add the
// round's answers in one copy, as a store's fill does, if a round after an
// outage over many namespaces shows in a node's memory.
func (e *Encrypts) retry(ctx context.Context) error {
	e.mu.Lock()
	stores, namespaces := maps.Clone(e.stores), maps.Clone(e.namespaces)
	e.mu.Unlock()
	var errs []error
	for st := range stores {
		errs = append(errs, e.fillStore(ctx, st, false))
	}
	for ns := range namespaces {
		errs = append(errs, e.fill(ctx, ns, false))
	}
	return errors.Join(errs...)
}

// pending reports whether a fill waits for a retry.
func (e *Encrypts) pending() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.stores)+len(e.namespaces) > 0
}

// settle records in waiting whether a fill waits for a retry; e.mu is held.
func (e *Encrypts) settle() {
	e.waiting.Store(len(e.stores)+len(e.namespaces) > 0)
}

// add replaces known with a copy holding got too, unless known already holds
// every answer of got; e.mu is held.
//
// ponytail: each add that brings a new answer copies the whole map, so
// filling N namespaces one at a time, as their creates do, copies O(N²)
// entries. A store's fill at its chain's build adds all of its namespaces in
// one copy, and an open's fill of a namespace already known copies nothing.
// Move to a map of shards, or a sync.Map, if the creates' fills show in a
// node's memory or its creates' latency.
func (e *Encrypts) add(got map[entity.NamespaceID]bool) {
	cur := *e.known.Load()
	same := true
	for ns, v := range got {
		if w, ok := cur[ns]; !ok || w != v {
			same = false
			break
		}
	}
	if same {
		return
	}
	next := maps.Clone(cur)
	maps.Copy(next, got)
	e.known.Store(&next)
}

// signal wakes Run without waiting for it.
func (e *Encrypts) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// read is ns's stored encrypts, or gone when the namespace's record no
// longer exists. A namespace that exists and holds no encrypts is an error,
// so it is answered as encrypting and retried rather than read as false.
func (e *Encrypts) read(ctx context.Context, ns entity.NamespaceID) (v, gone bool, err error) {
	return readEncrypts(ctx, e.cp, ns)
}

// readEncrypts is ns's bound encrypts as cp holds it; gone when ns has no
// record, and an error when ns holds no encrypts or one not true or false.
func readEncrypts(ctx context.Context, cp NamespaceReader, ns entity.NamespaceID) (v, gone bool, err error) {
	row, found, err := cp.Setting(ctx, entity.SettingScope{Kind: entity.ScopeNamespace, ID: ns}, KeyEncrypts)
	if err != nil {
		return false, false, err
	}
	if !found {
		_, exists, err := cp.Namespace(ctx, ns)
		switch {
		case err != nil:
			return false, false, err
		case !exists:
			return false, true, nil
		}
		return false, false, fmt.Errorf("namespace %s holds no %s", ns, KeyEncrypts)
	}
	switch string(row.Value) {
	case "true":
		return true, false, nil
	case "false":
		return false, false, nil
	}
	return false, false, fmt.Errorf("namespace %s: the stored %s is %q, not true or false", ns, KeyEncrypts, row.Value)
}

// BackfillEncrypts gives every namespace that holds no encrypts, one created
// before the key was declared, its value: whether its store's chain encrypts.
// It reads each namespace's row untracked first, so a start over namespaces
// that all hold the key writes nothing; a namespace lacking it is written in
// a write of its own, which reads the row and the store's chain again,
// tracked, so a racing create or chain change conflicts with it.
//
// decision: the value is whether the store's chain encrypts now, which is
// what it was at the namespace's creation: the store's check has held the
// encrypt stage while a namespace names the store since the chain was first
// declared, and before that no chain could encrypt. The write carries no
// audit record, as the node, not a caller, makes it.
//
// decision: the backfill does not check that the namespace's store exists: a
// store holding no rows reads as the empty chain, so its namespaces are given
// false, which is what that store's chain is. The API cannot reach that
// state, since a namespace's create refuses a store with no remote.endpoint
// and a store's delete is refused while a namespace names it, so a start is
// not failed over it, unlike a namespace the backfill cannot give a value;
// the node's own fixtures build namespaces on bare stores. Refuse it, failing
// the start, if a store's rows can ever go while a namespace names it.
//
// ponytail: the first pass reads each namespace's row in a read of its own,
// N reads per start once every namespace holds the key. Read them in one
// snapshot, or drop the pass with the backfill, if a node's start over many
// namespaces shows it.
//
// decision: only the setting is written, and the namespace's Bound record,
// written at its creation, is left without the key, since the metadata store
// keeps Bound opaque and refuses any change of it. So a store's open that
// compares Bound with the settings (RFC 13 §5.3), which none does yet, must
// read a bound key missing from Bound as one declared after the namespace's
// creation, judged by its setting alone. That holds while this backfill runs
// at each start: an installation that skips this release and starts on a
// later one that declares another required bound key finds both missing at
// once, and that release's backfill must give this key's value too, or its
// own open refuses. Withdrawn with the namespaces it mends: once no
// installation holds one created before the key, the backfill and its call
// go.
func BackfillEncrypts(ctx context.Context, cp metadata.ControlPlane, log *slog.Logger) error {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var lack []entity.NamespaceID
	for n, err := range cp.Namespaces(ctx, entity.NamespaceID{}) {
		if err != nil {
			return fmt.Errorf("encrypts: list the namespaces: %w", err)
		}
		_, had, err := cp.Setting(ctx, entity.SettingScope{Kind: entity.ScopeNamespace, ID: n.ID}, KeyEncrypts)
		if err != nil {
			return fmt.Errorf("encrypts: read namespace %s's: %w", n.ID, err)
		}
		if !had {
			lack = append(lack, n.ID)
		}
	}
	for _, id := range lack {
		var wrote, enc bool
		err := cp.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
			wrote = false
			n, found, err := tx.Namespace(id)
			if err != nil || !found {
				return err
			}
			scope := entity.SettingScope{Kind: entity.ScopeNamespace, ID: id}
			if _, had, err := tx.Setting(scope, KeyEncrypts); err != nil || had {
				return err
			}
			chain, _, err := tx.Setting(entity.SettingScope{Kind: entity.ScopeRemote, ID: n.Store}, keyTransforms)
			if err != nil {
				return err
			}
			if enc, err = Encrypting(chain.Value); err != nil {
				return err
			}
			if _, err = tx.PutSetting(entity.Setting{Scope: scope, Key: KeyEncrypts, Value: []byte(strconv.FormatBool(enc))}, 0); err != nil {
				return err
			}
			wrote = true
			return nil
		})
		if err != nil {
			return fmt.Errorf("encrypts: give namespace %s its value: %w", id, err)
		}
		if wrote {
			log.Info("encrypts: gave a namespace created before the key its value, from its store's chain",
				"namespace", id, "encrypts", enc)
		}
	}
	return nil
}
