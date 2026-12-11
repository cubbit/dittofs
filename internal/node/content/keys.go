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
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/configunits"
	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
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
	// Settings reads a store's committed settings.
	Settings interface {
		Setting(ctx context.Context, scope entity.SettingScope, key string) (entity.Setting, bool, error)
	}
	// Passphrase opens the stores' key files (RFC 13 Appendix C).
	Passphrase string
	// StorageKeys are the node's storage wrapping keys, which no store's key
	// file may hold.
	StorageKeys []provider.StorageKey

	// slot holds one escrow check at a time; once makes it.
	once sync.Once
	slot chan struct{}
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
// settings.ErrInvalid, which no retry passes. An unset passphrase is a plain
// error naming its variable.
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
	if k.Passphrase == "" {
		return nil, nil, nil, errors.New("content: the node holds no key-file passphrase: set DITTOFS_ENCRYPTION_PASSPHRASE")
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

	k.once.Do(func() { k.slot = make(chan struct{}, 1) })
	select {
	case k.slot <- struct{}{}:
		defer func() { <-k.slot }()
	case <-ctx.Done():
		return nil, nil, nil, ctx.Err()
	}
	p, err := provider.New(ctx, cfg, provider.Deps{
		Records: k.Records, Rand: rand.Reader, Store: store, StorageKeys: k.StorageKeys,
		KeysObjects: func(context.Context, entity.NamespaceID) (provider.ControlStore, error) {
			return nil, errors.New("content: an escrow check writes no keys object")
		},
	})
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
