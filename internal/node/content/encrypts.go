package content

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/settings"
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
// the namespaces, and one setting at a namespace's scope.
type NamespaceReader interface {
	Namespaces(ctx context.Context, after entity.NamespaceID) iter.Seq2[entity.Namespace, error]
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
type Encrypts struct {
	cp    NamespaceReader
	clock engine.Clock
	// known is replaced whole by each fill, a copy with its answers added, so
	// Lookup reads no lock and never sees a map half written.
	known atomic.Pointer[map[entity.NamespaceID]bool]
	// wake asks Run to retry now; one pending signal is enough.
	wake chan struct{}

	mu sync.Mutex // serialises the copy and replace of known, and guards the two sets below
	// The fills that failed and wait for Run: whole stores, and namespaces.
	stores     map[[16]byte]struct{}
	namespaces map[entity.NamespaceID]struct{}
}

// NewEncrypts returns a lookup over cp that knows no namespace yet; Run's
// backoff waits on clock.
func NewEncrypts(cp NamespaceReader, clock engine.Clock) *Encrypts {
	e := &Encrypts{
		cp: cp, clock: clock, wake: make(chan struct{}, 1),
		stores: map[[16]byte]struct{}{}, namespaces: map[entity.NamespaceID]struct{}{},
	}
	e.known.Store(&map[entity.NamespaceID]bool{})
	return e
}

// Lookup reports whether ns encrypts. It reads only the map: a namespace the
// map does not hold is answered true, nothing is stored for it, and Run is
// woken to retry the fills that failed, without waiting for it.
//
// decision: a namespace not yet filled is answered as encrypting, so a body
// without the encrypt stage is refused as malformed until the fill lands,
// rather than trusted: failing closed costs a read refused that should not
// have been, failing open admits a planted plaintext body. A failed read is
// never cached, so the answer is corrected by the next fill that succeeds.
// Withdraw it only if the chain's decode can wait on a read of the control
// plane.
func (e *Encrypts) Lookup(ns entity.NamespaceID) bool {
	if v, ok := (*e.known.Load())[ns]; ok {
		return v
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
	return true
}

// FillStore reads whether each namespace naming store encrypts, as the
// store's chain is built. On a failure it keeps what it read, records the
// store for Run to retry and returns the error.
func (e *Encrypts) FillStore(ctx context.Context, store [16]byte) error {
	got := map[entity.NamespaceID]bool{}
	err := func() error {
		for n, err := range e.cp.Namespaces(ctx, entity.NamespaceID{}) {
			if err != nil {
				return err
			}
			if n.Store != store {
				continue
			}
			v, err := e.read(ctx, n.ID)
			if err != nil {
				return err
			}
			got[n.ID] = v
		}
		return nil
	}()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.add(got)
	if err != nil {
		e.stores[store] = struct{}{}
		e.signal()
		return fmt.Errorf("encrypts: fill the namespaces of store %x: %w", store, err)
	}
	delete(e.stores, store)
	return nil
}

// Fill reads whether ns encrypts, at its create or its open, before a
// binding serves it. On a failure it records ns for Run to retry and returns
// the error.
func (e *Encrypts) Fill(ctx context.Context, ns entity.NamespaceID) error {
	v, err := e.read(ctx, ns)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.namespaces[ns] = struct{}{}
		e.signal()
		return fmt.Errorf("encrypts: fill namespace %s: %w", ns, err)
	}
	e.add(map[entity.NamespaceID]bool{ns: v})
	delete(e.namespaces, ns)
	return nil
}

// Run retries the fills that failed until ctx ends: at once when woken, by a
// failed fill or a lookup of a namespace the map lacks, else after the
// backoff, which doubles after each round that fails and resets after one
// that succeeds. With nothing to retry it waits for a wake alone.
//
// ponytail: a lookup of a namespace the map lacks wakes a retry at once, so
// while the control plane cannot be read and such lookups keep coming, Run
// retries back to back, one round at a time. Hold a woken retry to the
// backoff too if those rounds show in the control plane's load.
func (e *Encrypts) Run(ctx context.Context) {
	backoff := encryptsRetryMin
	for {
		var wait <-chan struct{}
		if e.pending() {
			wait = e.clock.After(backoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
		case <-wait:
		}
		if e.retry(ctx) {
			backoff = encryptsRetryMin
		} else {
			backoff = min(2*backoff, encryptsRetryMax)
		}
	}
}

// retry runs each failed fill again, and reports whether all succeeded.
func (e *Encrypts) retry(ctx context.Context) bool {
	e.mu.Lock()
	stores, namespaces := maps.Clone(e.stores), maps.Clone(e.namespaces)
	e.mu.Unlock()
	ok := true
	for st := range stores {
		ok = e.FillStore(ctx, st) == nil && ok
	}
	for ns := range namespaces {
		ok = e.Fill(ctx, ns) == nil && ok
	}
	// The failures above signalled wake for themselves; drain it, so the
	// next round waits out its backoff.
	select {
	case <-e.wake:
	default:
	}
	return ok
}

// pending reports whether a fill waits for a retry.
func (e *Encrypts) pending() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.stores)+len(e.namespaces) > 0
}

// add replaces known with a copy holding got too; e.mu is held.
func (e *Encrypts) add(got map[entity.NamespaceID]bool) {
	if len(got) == 0 {
		return
	}
	next := maps.Clone(*e.known.Load())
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

// read is ns's stored encrypts; a namespace holding none is an error, so
// it is answered as encrypting and retried rather than read as false.
func (e *Encrypts) read(ctx context.Context, ns entity.NamespaceID) (bool, error) {
	row, found, err := e.cp.Setting(ctx, entity.SettingScope{Kind: entity.ScopeNamespace, ID: ns}, KeyEncrypts)
	switch {
	case err != nil:
		return false, err
	case !found:
		return false, fmt.Errorf("namespace %s holds no %s", ns, KeyEncrypts)
	}
	var v bool
	if err := json.Unmarshal(row.Value, &v); err != nil {
		return false, fmt.Errorf("namespace %s: the stored %s does not decode: %w", ns, KeyEncrypts, err)
	}
	return v, nil
}

// BackfillEncrypts gives every namespace that holds no encrypts, one created
// before the key was declared, its value, and adds the key to its record's
// Bound where it holds one, each namespace in a write of its own that reads
// its store's chain tracked. table encodes Bound. A namespace holding the key
// is left as it is, so a second run writes nothing.
//
// decision: the value is whether the store's chain encrypts now, which is
// what it was at the namespace's creation: the store's check has held the
// encrypt stage while a namespace names the store since the chain was first
// declared, and before that no chain could encrypt, so every such namespace
// reads false unless its store was created encrypting. The write carries no
// audit record, as the node, not a caller, makes it. Withdrawn with the
// namespaces it mends: once no installation holds one created before the
// key, the backfill and its call go.
func BackfillEncrypts(ctx context.Context, cp metadata.ControlPlane, table settings.Table) error {
	var ids []entity.NamespaceID
	for n, err := range cp.Namespaces(ctx, entity.NamespaceID{}) {
		if err != nil {
			return fmt.Errorf("encrypts: list the namespaces: %w", err)
		}
		ids = append(ids, n.ID)
	}
	for _, id := range ids {
		err := cp.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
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
			enc, err := Encrypting(chain.Value)
			if err != nil {
				return err
			}
			row := entity.Setting{Scope: scope, Key: KeyEncrypts, Value: []byte(strconv.FormatBool(enc))}
			if _, err := tx.PutSetting(row, 0); err != nil {
				return err
			}
			// A namespace written with no Bound record holds none to widen.
			if len(n.Bound) == 0 {
				return nil
			}
			old, err := table.DecodeBound(n.Bound)
			if err != nil {
				return err
			}
			rows := []entity.Setting{row}
			for k, v := range old {
				if k != KeyEncrypts {
					rows = append(rows, entity.Setting{Scope: scope, Key: k, Value: v})
				}
			}
			if n.Bound, err = table.Bound(rows); err != nil {
				return err
			}
			_, err = tx.PutNamespace(n, n.Generation)
			return err
		})
		if err != nil {
			return fmt.Errorf("encrypts: give namespace %s its value: %w", id, err)
		}
	}
	return nil
}
