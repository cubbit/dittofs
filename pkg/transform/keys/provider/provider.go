package provider

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// Row is one key record as the metadata store holds it: its kind, ID and
// state as RFC 5 Appendix B.2 names them ("data-key", "current", …), and the
// rest of the record in the provider's codec. It is an alias of an unnamed
// struct, so the metadata store and keystest satisfy KeyRecords without
// importing this package.
type Row = struct {
	Kind, ID, State string
	Record          []byte
}

// KeyRecords is what the provider needs of the metadata store: one
// namespace's key records and its key lock, the master keys' wrap counts, and
// the namespaces of a remote store.
type KeyRecords interface {
	// Load returns every key record of ns. An ended ctx is its error, and
	// no rows.
	Load(ctx context.Context, ns entity.NamespaceID) ([]Row, error)
	// Update runs fn on ns's key records and on the last sequence recorded
	// for ns's own keys object, in one transaction that conflicts with any
	// other write of either, and writes the rows fn returns, each replacing
	// the record of its kind and ID, and the sequence it returns. It deletes
	// nothing. fn may run more than once and must have no other effect; an
	// error from fn ends the call with that error and writes nothing.
	Update(ctx context.Context, ns entity.NamespaceID, fn func(seq uint64, rows []Row) (uint64, []Row, error)) error
	// RaiseWrapCount adds n to masterKeyFP's wrap count if the sum stays at most
	// limit, and reports whether it did. It refuses a masterKeyFP that is not
	// 32 bytes.
	RaiseWrapCount(ctx context.Context, masterKeyFP []byte, n, limit uint64) (bool, error)
	// Namespaces returns every namespace whose namespace record names the
	// remote store, and every namespace holding a key record whose namespace
	// record is gone, each once. An implementation refuses to record a
	// namespace under the zero store, so the zero store lists the deleted
	// namespaces alone.
	//
	// decision: a deleted namespace keeps its key records until its drain,
	// and the record naming its store is gone, so it is listed on every store
	// and a walk of the namespaces still reaches its keys. A key record under
	// a namespace that was never created, from a namespace's create whose
	// transaction failed after its keys were created, is listed the same way.
	Namespaces(ctx context.Context, store [16]byte) ([]entity.NamespaceID, error)
}

// ControlStore is what the provider needs of a namespace's remote store: its
// control objects, of which it reads and writes only the keys object (RFC 4
// §4.13). An absent object is remote.ErrNotFound. A GetControl after a
// PutControl returned must read that put or a later one: write reads back its
// own bytes, and retries, up to Deps.WriteRetries times, on a store serving
// an older version.
type ControlStore interface {
	PutControl(ctx context.Context, role remote.Role, body []byte) error
	GetControl(ctx context.Context, role remote.Role) (body []byte, v remote.Version, err error)
}

// Config is a store configuration's provider settings.
type Config struct {
	KeyFile string // the master key's file, under whose key every wrap is made
	// RetiredKeyFiles are key files whose master keys still unwrap what they
	// wrapped, opened under Passphrase, and the next key file before it
	// becomes KeyFile (RFC 13 Appendix C's retired files).
	RetiredKeyFiles []string
	Passphrase      string     // the key file's passphrase (RFC 13 Appendix C)
	Escrowed        []Escrow   // the passed escrow checks the store configuration records
	KMIP            KMIPConfig // the key service holding the master key, when KeyFile is empty
}

// Escrow is a passed escrow check: what VerifyEscrow returns and the store
// configuration records.
type Escrow struct {
	MasterKeyID string // as the key file records it
	Fingerprint [32]byte
	// Proof is HMAC-SHA256 under the master key over the escrow-pass label,
	// the master key's ID and the passphrase the copy opened under, so only
	// the key's holder can make a pass, and a passphrase change voids it.
	Proof [32]byte
}

// StorageKey is one storage wrapping key, by its ID and fingerprint.
type StorageKey struct {
	ID          string
	Fingerprint [32]byte // zero when its bytes cannot be read: checked by ID alone
}

// Deps is what the provider is built over.
type Deps struct {
	Records     KeyRecords
	StorageKeys []StorageKey // every storage key the node holds, current and retired
	Logger      *slog.Logger
	Now         func() time.Time
	// Rand draws keys, nonces, IDs and the notice's incarnation, so it must be
	// a CSPRNG, safe for concurrent use: crypto/rand.Reader in production.
	Rand io.Reader
	// KeysObjects returns the remote store holding ns's keys object, which
	// every write of ns's key records puts before it commits. It must answer
	// every namespace KeyRecords.Namespaces lists for Store, so no namespace
	// stalls a rotation's walk: one whose keys object has no place, such as a
	// namespace with no record, is ErrNoKeysObject, which a master-key
	// re-wrap takes as records only and every other write as a failure. A
	// nil store with a nil error is refused as a wiring error,
	// keys.ErrMaterialUnavailable.
	KeysObjects func(ctx context.Context, ns entity.NamespaceID) (ControlStore, error)
	// After returns a channel closed once d has passed, the wait between two
	// tries of a keys object's put; a timer of the real clock when nil.
	After func(d time.Duration) <-chan struct{}
	// WriteRetries is how many failed steps of a bucket, a put or a read
	// the writer retries, one write waits out before it gives up, logged,
	// and releases the namespace's writer lock; defaultWriteRetries when 0.
	WriteRetries int
	// Store is the scope ID of the remote store whose configuration the
	// provider serves, the store a walk of KeyRecords.Namespaces names.
	//
	// New refuses a zero Store: KeyRecords.Namespaces under it answers
	// without an error and lists only namespaces whose record is gone, so a
	// walk over it would report every namespace done.
	Store [16]byte
	// RotationNeeded, when set, is called at open and at every check period
	// with the custody's primary master key while a key record names another
	// master key the provider holds, so a rotate-master-key operation can be
	// started unless one runs. It is called from the check and must not block.
	RotationNeeded func(masterKeyID []byte)
}

// Provider is the material provider of one store configuration. It is safe
// for concurrent use.
type Provider struct {
	records KeyRecords
	rand    io.Reader
	log     *slog.Logger
	now     func() time.Time
	after   func(time.Duration) <-chan struct{}
	// writeRetries is Deps.WriteRetries, or its default.
	writeRetries int
	objects      func(ctx context.Context, ns entity.NamespaceID) (ControlStore, error)
	store        [16]byte // Deps.Store, the store whose namespaces a walk names
	// encrypting is set once any namespace this provider has loaded or
	// written holds a data key; the key-file escrow gate then shuts every
	// wrap, not only an encrypting namespace's.
	encrypting atomic.Bool
	writers    writers
	cache      cache
	calls      atomic.Uint64 // Current and Get calls, failing ones included
	misses     misses
	notice     notice
	check      check
	// rotationNeeded is Deps.RotationNeeded.
	rotationNeeded func(masterKeyID []byte)

	// custody holds the master key: kf for a key file, or a key service.
	custody custody
	// kf is the key-file custody, nil when a key service holds the master
	// key.
	kf *fileCustody

	// cfg is the Config last given to New or Reconfigure.
	cfg atomic.Pointer[config]

	// beforeCreate, nil but in tests, runs in CreateKeys after its wraps and
	// before its write.
	beforeCreate func()
	// afterPut, nil but in tests, runs in a write after its keys object's
	// put and before the read-back.
	afterPut func()
	// beforeCommit, nil but in tests, runs in a write after its read-back
	// matched and before the change's commit.
	beforeCommit func()
	// waiting, nil but in tests, runs in Run once its wait for the next
	// check period is set.
	waiting func()
}

// config is a Config with the key-file master key current under it and the
// escrow proof its passphrase gives that key, which a pass must carry to open
// the gate. The gate reads both from one config, so a Reconfigure between its
// swap of the held keys and of the config never pairs one's key with the
// other's passes: in that window the gate still judges, and passes, the old
// key, and a wrap made under it that the Reconfigure dropped is refused at its
// commit by newWrapsHeld, so the window fails closed.
type config struct {
	Config
	cur   *fileKey // nil over a key service
	proof [32]byte
}

// fingerprintLabel is what a fingerprint is computed over (RFC 5 §2.5).
const fingerprintLabel = "dittofs key check v1"

// fingerprint is material's fingerprint, HMAC-SHA256(material, "dittofs key
// check v1") (RFC 5 §2.5).
func fingerprint(material []byte) (f [32]byte) {
	m := hmac.New(sha256.New, material)
	m.Write([]byte(fingerprintLabel))
	m.Sum(f[:0])
	return f
}

// escrowPassLabel begins what an escrow pass's proof is computed over.
const escrowPassLabel = "dittofs escrow pass v1"

// escrowProof is HMAC-SHA256(key, "dittofs escrow pass v1" ‖ masterKeyID ‖
// passphrase): the proof of a pass for the master key `key`, named masterKeyID,
// whose copy opens under passphrase.
func escrowProof(key []byte, masterKeyID [16]byte, passphrase string) (f [32]byte) {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(escrowPassLabel))
	m.Write(masterKeyID[:])
	m.Write([]byte(passphrase))
	m.Sum(f[:0])
	return f
}

// parseMasterKeyID reads a key file's master key ID, a UUID's canonical text,
// as its 16 bytes.
func parseMasterKeyID(s string) ([16]byte, error) {
	u, err := uuid.Parse(s)
	if err != nil || u.String() != s {
		return [16]byte{}, fmt.Errorf("master key ID %q is not a UUID's text", s)
	}
	return u, nil
}

// sameID reports whether a storage key's ID names the master key id: as one
// UUID in any of its spellings, or as the same text.
func sameID(storage, id string) bool {
	u, err := uuid.Parse(storage)
	return storage == id || (err == nil && u.String() == id)
}

// ValidateConfig checks cfg's shape and reads nothing, so a setting is checked
// where its key file is absent; it dials nothing either. A configuration names
// one custody: a key file, or a key service by its KMIP endpoint.
func ValidateConfig(cfg Config) error {
	if cfg.KeyFile != "" && cfg.KMIP.Endpoint != "" {
		return errors.New("provider: both a key file and a key service: name one")
	}
	if cfg.KMIP.Endpoint != "" {
		if cfg.Passphrase != "" || len(cfg.Escrowed) != 0 || len(cfg.RetiredKeyFiles) != 0 {
			return errors.New("provider: a key service with a key-file Passphrase, Escrowed or RetiredKeyFiles: those belong to a key file")
		}
		return validateKMIP(cfg.KMIP)
	}
	if strings.TrimSpace(cfg.KeyFile) == "" {
		if k := cfg.KMIP; k.ServerName != "" || k.Key != "" || k.ClientCert != "" || len(k.ClientKey) != 0 || k.ServerCA != "" || k.Timeout != 0 {
			return errors.New("provider: KMIP settings with an empty KMIP.Endpoint: name the key service's host:port")
		}
		return errors.New("provider: no key file")
	}
	if cfg.Passphrase == "" {
		return errors.New("provider: no key-file passphrase")
	}
	if slices.ContainsFunc(cfg.RetiredKeyFiles, func(f string) bool { return strings.TrimSpace(f) == "" }) {
		return errors.New("provider: an empty RetiredKeyFiles entry: name each retired key file")
	}
	for _, e := range cfg.Escrowed {
		if _, err := parseMasterKeyID(e.MasterKeyID); err != nil {
			return fmt.Errorf("provider: escrow pass: %w", err)
		}
	}
	return nil
}

// New builds the provider of cfg. With a key file, it reads and unwraps the
// master key from it and from every retired key file cfg names, and fails if
// it cannot, so a store whose master keys are unreadable does not open; it
// refuses a master key that is one of the storage keys in deps. With a key
// service, it loads the client's certificates. Then it walks every namespace
// of the configuration and reads the custody's primary version and the state
// of every master key a record names, and fails if a state read gets no
// answer, as a provider unreachable at start fails; a failed primary-version
// read is reported in Status instead (RFC 5 Appendix B.1).
func New(ctx context.Context, cfg Config, deps Deps) (*Provider, error) {
	return openProvider(ctx, cfg, deps, nil)
}

// openProvider is New, its custody wrapped by wrap, when set, before the check
// at open. New passes a nil wrap; only the tests' hook sets one.
func openProvider(ctx context.Context, cfg Config, deps Deps, wrap func(custody) custody) (*Provider, error) {
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}
	if deps.Records == nil || deps.Rand == nil || deps.KeysObjects == nil {
		return nil, errors.New("provider: Deps needs Records, Rand and KeysObjects")
	}
	if deps.Store == ([16]byte{}) {
		return nil, errors.New("provider: Deps needs Store, the remote store's scope ID")
	}
	var p *Provider
	if cfg.KMIP.Endpoint != "" {
		c, err := newKeyService(cfg.KMIP, deps.StorageKeys, deps.Now)
		if err != nil {
			return nil, err
		}
		p = over(c, deps)
		p.setConfig(cfg, nil)
	} else {
		set, key, err := openKeys(cfg, deps.StorageKeys)
		if err != nil {
			return nil, err
		}
		defer clear(key)

		p = overKeys(set, deps)
		var inc [4]byte
		if _, err := io.ReadFull(deps.Rand, inc[:]); err != nil {
			return nil, fmt.Errorf("provider: draw the notice's incarnation: %w", err)
		}
		p.notice.incarnation = binary.BigEndian.Uint32(inc[:])
		p.setConfig(cfg, key)
	}
	if wrap != nil {
		p.custody = wrap(p.custody)
	}
	if err := p.checkMasterKeys(ctx, true); err != nil {
		return nil, err
	}
	return p, nil
}

// openKeyFile reads and opens the key file at path under passphrase,
// returning its master key ID as the file records it and as 16 bytes, its
// master key, which the caller clears, and the KDF cost the file records.
func openKeyFile(path, passphrase string) (id string, masterKeyID [16]byte, key []byte, cost keyfile.Cost, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", masterKeyID, nil, cost, fmt.Errorf("provider: read the key file: %w", err)
	}
	id, key, err = keyfile.Open(raw, passphrase)
	if err != nil {
		return "", masterKeyID, nil, cost, fmt.Errorf("provider: open key file %s: %w", path, err)
	}
	if masterKeyID, err = parseMasterKeyID(id); err != nil {
		clear(key)
		return "", masterKeyID, nil, cost, fmt.Errorf("provider: key file %s: %w: %w", path, keyfile.ErrCorrupt, err)
	}
	// Open has decoded raw, so this cannot fail.
	cost, _ = keyfile.CostOf(raw)
	return id, masterKeyID, key, cost, nil
}

// openKeys opens cfg's key file and each of its retired key files under its
// passphrase, refusing one that cannot be read or holds a storage key, and
// returns the keys held and the key file's master key, which the caller
// clears.
func openKeys(cfg Config, storage []StorageKey) (*keySet, []byte, error) {
	set := &keySet{held: make(map[[16]byte]*fileKey)}
	var cur []byte
	for i, path := range append([]string{cfg.KeyFile}, cfg.RetiredKeyFiles...) {
		id, masterKeyID, key, cost, err := openKeyFile(path, cfg.Passphrase)
		if err != nil {
			clear(cur)
			return nil, nil, err
		}
		fk, err := newFileKey(masterKeyID, key, path)
		if err == nil {
			fk.cost = cost
			err = notStorageKey(id, fk.fp, storage)
		}
		if old := set.held[masterKeyID]; err == nil && old != nil && old.fp != fk.fp {
			err = fmt.Errorf("provider: key files %s and %s hold other bytes under one master key %x", old.file, path, masterKeyID)
		}
		if err != nil {
			clear(key)
			clear(cur)
			return nil, nil, err
		}
		if i == 0 {
			set.cur, cur = fk, key
		} else {
			clear(key)
		}
		if _, ok := set.held[masterKeyID]; !ok {
			set.held[masterKeyID] = fk
		}
	}
	return set, cur, nil
}

// notStorageKey refuses a master key, named id and of fingerprint fp, that is
// one of the storage keys.
func notStorageKey(id string, fp [32]byte, storage []StorageKey) error {
	for _, sk := range storage {
		// decision: a storage key whose fingerprint is zero, because its
		// bytes cannot be read here, is matched by its ID alone, so its bytes
		// in a key file under another ID are not caught. Withdraw it once
		// every storage key's fingerprint reaches the provider.
		if sameID(sk.ID, id) || (sk.Fingerprint != [32]byte{} && sk.Fingerprint == fp) {
			return fmt.Errorf("provider: master key %s is a storage wrapping key, which never wraps a namespace key", id)
		}
	}
	return nil
}

// overKeys is the key-file provider holding set, over deps.
func overKeys(set *keySet, deps Deps) *Provider {
	kf := &fileCustody{records: deps.Records, rand: deps.Rand, storage: deps.StorageKeys}
	kf.keys.Store(set)
	p := over(kf, deps)
	p.kf = kf
	return p
}

// over is the provider over c and deps.
func over(c custody, deps Deps) *Provider {
	p := &Provider{records: deps.Records, rand: deps.Rand, log: deps.Logger, now: deps.Now, after: deps.After, writeRetries: deps.WriteRetries, objects: deps.KeysObjects, store: deps.Store, custody: c, rotationNeeded: deps.RotationNeeded}
	if p.writeRetries <= 0 {
		p.writeRetries = defaultWriteRetries
	}
	if p.after == nil {
		p.after = realAfter
	}
	if p.log == nil {
		p.log = slog.New(slog.DiscardHandler)
	}
	if p.now == nil {
		p.now = time.Now
	}
	p.cache.sets = make(map[entity.NamespaceID]map[slot]*entry)
	p.cache.epochs = make(map[entity.NamespaceID]uint64)
	p.misses.unknown = make(map[keys.MaterialID]struct{})
	p.misses.unavailable = make(map[keys.MaterialID]struct{})
	p.notice.listed = make(map[keys.MaterialID]struct{})
	p.writers.held = make(map[entity.NamespaceID]chan struct{})
	p.check.states = make(map[string]masterState)
	p.check.refs = make(map[entity.NamespaceID][]masterRef)
	p.check.marking = make(map[string]struct{})
	p.check.destroyed = make(map[string]struct{})
	p.check.repairs = make(map[entity.NamespaceID]bool)
	// A placeholder until setConfig stores the real one, so a provider
	// built here never loads a nil config. Its cur is nil until then, so
	// every reader of cur checks it, and over a key file the escrow gate
	// stays shut.
	p.cfg.Store(&config{})
	return p
}
