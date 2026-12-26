package content

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/configunits"
	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/secrets"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keys/provider"
)

// Keys reads what the remote section's checks and the store's key routes
// need of a store's master keys with no provider running: the master keys
// its key records name, a key file's master key ID, and an escrow check of
// its key file. Records and Settings are nil until the node opens its
// metadata store, and a call that needs them then refuses as unavailable.
type Keys struct {
	Records provider.KeyRecords
	// Settings reads a store's committed settings, and a namespace's record,
	// which names its store; and lists the shares and the namespaces, which a
	// salvage key's choice of store reads.
	Settings interface {
		Setting(ctx context.Context, scope entity.SettingScope, key string) (entity.Setting, bool, error)
		Namespace(ctx context.Context, id entity.NamespaceID) (entity.Namespace, bool, error)
		Shares(ctx context.Context) iter.Seq2[entity.Share, error]
		Namespaces(ctx context.Context, after entity.NamespaceID) iter.Seq2[entity.Namespace, error]
	}
	// Passphrase opens the stores' key files (RFC 13 Appendix C).
	Passphrase string
	// StorageKeys are the node's storage wrapping keys, which no store's key
	// file may hold.
	StorageKeys []provider.StorageKey
	// Secrets unseals a store's KMIP client key, which a salvage wrap under
	// a key service needs. Nil while the node opens no secret provider, and
	// such a wrap then fails.
	Secrets SecretResolver

	// KeysObjects returns the remote store holding the keys object of the
	// namespace at prefix on store, its remote.prefix; it never answers a nil
	// store with a nil error, which the provider refuses as a wiring error,
	// keys.ErrMaterialUnavailable.
	// Nil while the node composes no remote store, which keeps the remote and
	// transform composition behind its flag: a namespace's create then makes
	// no keys (CreateKeys).
	KeysObjects func(ctx context.Context, store [16]byte, prefix string) (provider.ControlStore, error)
	// After returns a channel closed once d has passed, the wait between two
	// tries of a keys object's put; nil, a timer of the real clock.
	After func(d time.Duration) <-chan struct{}

	// slot holds one escrow check, or one CreateKeys opening its provider, at
	// a time; once makes it.
	once sync.Once
	slot chan struct{}

	// creating maps each namespace a create is making keys for, and whose
	// record is not committed yet, to its store and prefix, under mu.
	mu       sync.Mutex
	creating map[entity.NamespaceID]place
}

// SecretResolver unseals a stored secret, as the node's secret provider does.
type SecretResolver interface {
	Resolve(ctx context.Context, role secrets.Role, kind entity.SecretKind, owner entity.SecretOwner, ref entity.SecretRef) ([]byte, error)
}

// ProviderConfig is the provider's Config of store's committed remote
// section, its key files opened under Passphrase, and the remote.materials
// row it was read from.
//
// decision: only VerifyEscrow and the tests call it until the node composes
// a provider per store, which builds from it; the tests build their gate
// through it so the row verify-escrow writes is read by the decoder the
// provider's gate is.
func (k *Keys) ProviderConfig(ctx context.Context, store [16]byte) (provider.Config, []byte, error) {
	if k.Records == nil || k.Settings == nil {
		return provider.Config{}, nil, fmt.Errorf("content: the node has not opened the store's key records: %w", keys.ErrMaterialUnavailable)
	}
	scope := entity.SettingScope{Kind: entity.ScopeRemote, ID: store}
	var t transformSettings
	var materials []byte
	for _, key := range []string{keyMaterials, keyEscrowed} {
		row, found, err := k.Settings.Setting(ctx, scope, key)
		if err != nil {
			return provider.Config{}, nil, fmt.Errorf("content: read %s: %w: %w", key, keys.ErrMaterialUnavailable, err)
		}
		if !found {
			continue
		}
		if key == keyMaterials {
			materials = row.Value
			m, err := decodeMaterials(row.Value)
			if err != nil {
				return provider.Config{}, nil, fmt.Errorf("content: the stored %s does not decode: %w", key, err)
			}
			t.Materials = m
		} else if err := json.Unmarshal(row.Value, &t.Escrowed); err != nil {
			return provider.Config{}, nil, fmt.Errorf("content: the stored %s does not decode: %w", key, err)
		}
	}
	cfg, err := t.providerConfig(k.Passphrase, nil)
	return cfg, materials, err
}

// decodeMaterials reads a stored remote.materials row, its kmip block's
// timeout as the section writes it, text with a unit, which the standard
// decode of a time.Duration refuses.
func decodeMaterials(row []byte) (materialsSetting, error) {
	var m struct {
		materialsSetting
		KMIP *struct {
			kmipSetting
			Timeout string `json:"timeout"`
		} `json:"kmip"`
	}
	if err := json.Unmarshal(row, &m); err != nil {
		return materialsSetting{}, err
	}
	if m.KMIP != nil {
		k := m.KMIP.kmipSetting
		if m.KMIP.Timeout != "" {
			d, err := configunits.ParseDuration(m.KMIP.Timeout)
			if err != nil {
				return materialsSetting{}, fmt.Errorf("kmip.timeout: %w", err)
			}
			k.Timeout = d
		}
		m.materialsSetting.KMIP = &k
	}
	return m.materialsSetting, nil
}

// VerifyEscrow runs the escrow check of a key-file master key store holds,
// its key file's or a retired file's, on copy, an off-host copy of that file
// the operator hands back (RFC 5 Appendix B.2), so the next key file's pass
// is recorded while it is retired, before the rotation that makes it
// current. It returns the remote.materials row it judged, the pass, encoded
// as remote.escrowed holds one, and the master key IDs of the files that row
// holds, the key file's first, then each retired file's. It records nothing:
// the caller commits the pass with AppendEscrow, while remote.materials
// still holds the row returned, and a provider opens its gate only from that committed row.
//
// A copy that fails, or holds a master key no file of the store holds, is
// keys.ErrNotEscrowed.
// A read of the key records or of a key file that fails is
// keys.ErrMaterialUnavailable, which may pass on a retry. A store whose
// master key no key file holds, a key file that is corrupt or does not open
// under the passphrase, and one holding a storage key are
// settings.ErrInvalid, which no retry passes, and so is an unset
// passphrase, errNoPassphrase, naming its variable.
//
// ponytail: builds a provider over the store's committed remote.materials
// for each call, as the node composes none yet: one KDF for the key file and
// one for each retired file, a walk of every namespace's key records, then
// the copy's KDF, and the provider keeps the unwrapped master key until the
// GC frees it. One check runs at a time, a caller whose context ends while
// it waits giving up. Ask the store's running provider once the node holds
// one.
func (k *Keys) VerifyEscrow(ctx context.Context, store [16]byte, copy []byte) (materials, pass []byte, held []string, err error) {
	cfg, materials, err := k.ProviderConfig(ctx, store)
	if err != nil {
		return nil, nil, nil, err
	}
	if cfg.KeyFile == "" {
		return nil, nil, nil, fmt.Errorf("%w: the store's master key is held by no key file, so it has no escrow to check", settings.ErrInvalid)
	}
	if err := k.noPassphrase(cfg); err != nil {
		return nil, nil, nil, err
	}
	for i, f := range append([]string{cfg.KeyFile}, cfg.RetiredKeyFiles...) {
		field := "key_file"
		if i > 0 {
			field = "retired_files"
		}
		id, err := keyFileID(f)
		if err != nil {
			return nil, nil, nil, openFailed(field, f, err)
		}
		if slices.ContainsFunc(k.StorageKeys, func(s provider.StorageKey) bool {
			u, err := uuid.Parse(s.ID)
			return err == nil && bytes.Equal(u[:], id)
		}) {
			return nil, nil, nil, &invalidFile{field: field, err: fmt.Errorf("%w: key file %s holds a storage wrapping key", settings.ErrInvalid, f)}
		}
		held = append(held, uuid.UUID(id).String())
	}

	release, err := k.take(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	defer release()
	p, err := provider.New(ctx, cfg, k.deps(store, func(context.Context, entity.NamespaceID) (provider.ControlStore, error) {
		return nil, errors.New("content: an escrow check writes no keys object")
	}))
	if err != nil {
		// The provider opens every held file and its error names the one that
		// failed, which is the key file's only when no retired file is held.
		if len(cfg.RetiredKeyFiles) == 0 {
			return nil, nil, nil, openFailed("key_file", cfg.KeyFile, err)
		}
		return nil, nil, nil, openFailed("", "", err)
	}
	defer p.Close()
	e, err := p.VerifyEscrow(ctx, copy)
	if err != nil {
		return nil, nil, nil, err
	}
	pass, err = json.Marshal(escrowSetting{MasterKeyID: e.MasterKeyID, Fingerprint: hex.EncodeToString(e.Fingerprint[:]), Proof: hex.EncodeToString(e.Proof[:])})
	return materials, pass, held, err
}

// openFailed is a failure to open the key file at path, held in
// remote.materials' field, or, path and field empty, one of the store's key
// files the provider's error names: one that may pass on a retry, a read of
// the file or of the key records, as keys.ErrMaterialUnavailable; one that
// will not, a file that is corrupt or does not open under the passphrase, as
// settings.ErrInvalid naming the field. Neither names a byte of the file.
func openFailed(field, path string, err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		path = pe.Path
	}
	switch {
	case pe != nil, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("content: key file %s cannot be read now: %w", path, keys.ErrMaterialUnavailable)
	case errors.Is(err, keyfile.ErrCorrupt), errors.Is(err, keyfile.ErrUnwrap):
		if path == "" {
			return &invalidFile{field: field, err: fmt.Errorf("%w: a key file is corrupt or does not open under the node's passphrase: %w", settings.ErrInvalid, err)}
		}
		return &invalidFile{field: field, err: fmt.Errorf("%w: key file %s is corrupt or does not open under the node's passphrase", settings.ErrInvalid, path)}
	}
	// The rest is the records' walk, or a provider refusal no read
	// repairs, such as a storage key matched by fingerprint alone.
	return fmt.Errorf("content: open the store's key files: %w: %w", keys.ErrMaterialUnavailable, err)
}

// errNoPassphrase refuses a key-file store on a node holding no passphrase:
// no retry gives the node one, so it is invalid material, never unavailable.
var errNoPassphrase = fmt.Errorf("%w: the node holds no key-file passphrase: set DITTOFS_ENCRYPTION_PASSPHRASE", settings.ErrInvalid)

// noPassphrase is errNoPassphrase for cfg's key file while the node holds no
// passphrase, else nil.
func (k *Keys) noPassphrase(cfg provider.Config) error {
	if cfg.KeyFile != "" && k.Passphrase == "" {
		return errNoPassphrase
	}
	return nil
}

// take waits for the slot, giving up with ctx; the caller calls release once
// its key files are open.
func (k *Keys) take(ctx context.Context) (release func(), err error) {
	k.once.Do(func() { k.slot = make(chan struct{}, 1) })
	select {
	case k.slot <- struct{}{}:
		return func() { <-k.slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// invalidFile is a settings.ErrInvalid refusal of a key file, naming the
// field of remote.materials that holds it, empty when it may be any.
type invalidFile struct {
	field string
	err   error
}

func (e *invalidFile) Error() string { return e.err.Error() }
func (e *invalidFile) Unwrap() error { return e.err }

// Field is the member of remote.materials holding the refused file, empty
// when the file may be the key file or a retired one.
func (e *invalidFile) Field() string { return e.field }

// AppendEscrow is row, remote.escrowed as stored, nil for none, with pass
// added unless it holds it already, when it is row unchanged.
func (k *Keys) AppendEscrow(row, pass []byte) ([]byte, error) {
	var passes []escrowSetting
	if row != nil {
		if err := json.Unmarshal(row, &passes); err != nil {
			return nil, fmt.Errorf("content: the stored %s does not decode: %w", keyEscrowed, err)
		}
	}
	var e escrowSetting
	if err := json.Unmarshal(pass, &e); err != nil {
		return nil, fmt.Errorf("content: an escrow pass does not decode: %w", err)
	}
	if slices.Contains(passes, e) {
		return row, nil
	}
	return json.Marshal(append(passes, e))
}

// deps is what a provider of store's configuration is built over, its keys
// objects reached through objects.
func (k *Keys) deps(store [16]byte, objects func(context.Context, entity.NamespaceID) (provider.ControlStore, error)) provider.Deps {
	return provider.Deps{Records: k.Records, Rand: rand.Reader, Store: store, StorageKeys: k.StorageKeys, KeysObjects: objects, After: k.After}
}

// CreateKeys gives ns, a namespace being created on store whose record is not
// committed yet, its keys (RFC 5 Appendix B.2): a chunk-ID key and an export
// key, and, when encrypts, a data key and a chunking key, made by a provider
// over store's committed remote section. check runs first, and its error
// refuses the call before anything is registered or made. It returns once the
// namespace's keys object holds the keys, the provider retrying a bucket that
// refuses its put until ctx ends or the provider's default write retries run
// out. An encrypting namespace on a key-file master
// key with no committed escrow pass is keys.ErrNotEscrowed, naming the key,
// before any key is made. It first registers ns at store and prefix, the
// create's remote.prefix, refusing it with entity.ErrRecordChanged, a
// retryable conflict, while another create in flight on store holds an
// overlapping prefix, then runs check; so a provider resolves ns's keys object
// before its record names them (objectsOf), and the caller calls Unregister
// once its write has committed or failed; a call that fails holds no
// registration.
//
// decision: two creates in flight at overlapping prefixes would both pass
// their checks, whose prefix refusal sees only committed namespaces, and both
// put a keys object at one place, a late put landing over the winner's live
// object; the registration refuses the second. It keys on the store's ID,
// not on the endpoint and bucket prefixFree judges, so two stores naming one
// bucket are not judged against each other, and it holds in one process
// only: a create on another node is not seen. Withdrawn once the namespace
// claim proves a prefix free across every node.
//
// decision: with KeysObjects nil, the node composing no remote store, it runs
// no check, makes no keys and returns nil, so a namespace's create is what it
// was before the remote tier, its escrow gate included. A namespace created then holds no
// keys, and nothing gives it any later. Withdraw it once the flag that
// composes the remote tier is on by default.
//
// Every settings.ErrInvalid it returns, but its check's, is about the
// store's key materials: the API answers it so, naming remote.materials.
//
// ponytail: builds a provider for each call, as VerifyEscrow does: one KDF per
// key file of the store and a walk of every namespace's key records, one
// open at a time in the escrow checks' slot, released before the keys
// object's put. Two limits follow. A second create on this node opens its own
// provider while an encrypting create is still in its put, and so does not
// count that namespace as encrypting, the latch's gap (Provider.noteEncrypting)
// now within one node; it matters only if remote.materials moves to an
// unescrowed key meanwhile. And through a bucket outage each held create keeps
// its own provider, the unwrapped master key and the records' walk, until its
// request ends; take a second, larger semaphore around the put if outages with
// many creates show. Ask the store's running provider once the node holds one.
func (k *Keys) CreateKeys(ctx context.Context, store [16]byte, prefix string, ns entity.NamespaceID, encrypts bool, check func() error) error {
	if !k.MakesKeys() {
		return nil
	}
	// A prefix that is empty or does not end in "/" is no place a write could
	// take, and the check refuses it; registering it would bounce valid
	// creates on the store as overlapping. A check that passes one anyway
	// makes no keys.
	if prefix == "" || !strings.HasSuffix(prefix, "/") {
		if err := check(); err != nil {
			return err
		}
		return fmt.Errorf("content: prefix %q passed the create's check, which refuses every prefix not ending in \"/\": %w", prefix, keys.ErrMaterialUnavailable)
	}
	k.mu.Lock()
	if k.creating == nil {
		k.creating = map[entity.NamespaceID]place{}
	}
	for other, at := range k.creating {
		if at.store == store && entity.PrefixesOverlap(at.prefix, prefix) {
			k.mu.Unlock()
			return fmt.Errorf("content: namespace %s is being created at %q on the store, which overlaps %q: %w", other, at.prefix, prefix, entity.ErrRecordChanged)
		}
	}
	k.creating[ns] = place{store, prefix}
	k.mu.Unlock()
	done := false
	defer func() {
		// Unregistered unless the call succeeded, a panic included.
		if !done {
			k.Unregister(ns)
		}
	}()
	if err := check(); err != nil {
		return err
	}
	cfg, _, err := k.ProviderConfig(ctx, store)
	if err != nil {
		return err
	}
	if err := k.noPassphrase(cfg); err != nil {
		return err
	}
	release, err := k.take(ctx)
	if err != nil {
		return err
	}
	// The slot covers the provider's open alone: the put below may wait out
	// a refusing bucket, which must hold no other create or check.
	p, err := provider.New(ctx, cfg, k.deps(store, k.objectsOf))
	release()
	if err != nil {
		return openFailed("", "", err)
	}
	defer p.Close()
	if err := p.CreateKeys(ctx, ns, encrypts); err != nil {
		return err
	}
	done = true
	return nil
}

// MakesKeys reports whether CreateKeys makes keys: only while the node
// composes a remote store, KeysObjects set.
func (k *Keys) MakesKeys() bool { return k.KeysObjects != nil }

// Unregister drops CreateKeys' registration of ns, once the create's write
// has committed, its record then naming the store, or failed, its keys left
// as orphans with no record.
func (k *Keys) Unregister(ns entity.NamespaceID) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.creating, ns)
}

// place is where a namespace's keys object lives: its store and its
// remote.prefix.
type place struct {
	store  [16]byte
	prefix string
}

// objectsOf is the Deps.KeysObjects of every provider the content wiring
// builds: ns's keys object at the store and prefix a create in flight
// registered, else at the store its record names and its namespace-scope
// remote.prefix row; for a namespace with neither, provider.ErrNoKeysObject.
// A committed namespace whose prefix row is absent or cannot be read is
// keys.ErrMaterialUnavailable, never ErrNoKeysObject.
//
// decision: a namespace with no record and no registration, deleted and
// awaiting its drain or an orphan of a create that failed after its keys, is
// given no place, never one guessed from the store whose walk found it: its
// prefix is gone, or was never committed, and a new namespace may hold it
// now, so a guess could overwrite a live namespace's keys object or reach
// another store's bucket. A master-key re-wrap then writes its records in the
// control plane alone, so they pin no retired key file; every other write of
// it fails. No rotating provider is built over this wiring in production yet.
// The place is resolved once, before the write's passes, so a write retried
// under a refusing bucket while its namespace is deleted and another takes
// the freed prefix lands its late put over that namespace's keys object, a
// window as long as the bucket's outage; closing it needs a freed prefix kept
// out of reuse until its objects drain. creating is one process's memory, so
// a provider on another node finds neither a registration nor a record for a
// create in flight here: it re-wraps that namespace's records only, and a
// repair it checks then is dropped and never queued again, so the namespace's
// bucket copy lacks the marks until its next write. Overturned if a
// recovery path needs a deleted namespace's bucket copy, or once a key set
// records its own location.
func (k *Keys) objectsOf(ctx context.Context, ns entity.NamespaceID) (provider.ControlStore, error) {
	if k.KeysObjects == nil || k.Settings == nil {
		return nil, fmt.Errorf("content: the node composes no remote store: %w", keys.ErrMaterialUnavailable)
	}
	k.mu.Lock()
	at, ok := k.creating[ns]
	k.mu.Unlock()
	if !ok {
		n, found, err := k.Settings.Namespace(ctx, ns)
		switch {
		case err != nil:
			return nil, fmt.Errorf("content: read namespace %s: %w: %w", ns, keys.ErrMaterialUnavailable, err)
		case !found:
			return nil, fmt.Errorf("content: namespace %s has no record and no create in flight: %w", ns, provider.ErrNoKeysObject)
		}
		row, found, err := k.Settings.Setting(ctx, entity.SettingScope{Kind: entity.ScopeNamespace, ID: ns}, keyNamespacePrefix)
		if err == nil && !found {
			err = errors.New("no prefix is set")
		}
		var prefix string
		if err == nil {
			err = json.Unmarshal(row.Value, &prefix)
		}
		if err != nil {
			return nil, fmt.Errorf("content: the %s of namespace %s: %w: %w", keyNamespacePrefix, ns, keys.ErrMaterialUnavailable, err)
		}
		at = place{n.Store, prefix}
	}
	return k.KeysObjects(ctx, at.store, at.prefix)
}

// keyNamespacePrefix is a namespace's remote.prefix, where its objects, its
// keys object among them, live on its store.
const keyNamespacePrefix = "remote.prefix"

// CurrentDataKey is the ID and fingerprint of ns's current data key, read
// from its key records alone, never its bytes; false for a namespace holding
// no data key, as one that does not encrypt, and, with no read, on a node
// whose KeysObjects is nil, where no create makes keys.
func (k *Keys) CurrentDataKey(ctx context.Context, ns entity.NamespaceID) (id string, fingerprint [32]byte, ok bool, err error) {
	if k.KeysObjects == nil {
		return "", fingerprint, false, nil
	}
	if k.Records == nil {
		return "", fingerprint, false, fmt.Errorf("content: the node has not opened the store's key records: %w", keys.ErrMaterialUnavailable)
	}
	m, ok, err := provider.RecordedCurrent(ctx, k.Records, ns, keys.KindDataKey)
	return m.ID, m.Fingerprint, ok, err
}
