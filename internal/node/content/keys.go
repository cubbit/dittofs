package content

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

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
	// Settings reads a store's committed settings, its remote.materials.
	Settings interface {
		Setting(ctx context.Context, scope entity.SettingScope, key string) (entity.Setting, bool, error)
	}
	// Passphrase opens the stores' key files (RFC 13 Appendix C).
	Passphrase string

	// escrow runs one escrow check at a time, each of which runs the key
	// file's KDF twice, so a burst of checks cannot take the node's CPU.
	escrow sync.Mutex
}

// VerifyEscrow runs the escrow check of store's key-file master key on copy,
// an off-host copy of its key file the operator hands back (RFC 5 Appendix
// B.2), and returns the pass: the master key's ID as its key file records it,
// its fingerprint, and the proof the provider's gate reads. It records
// nothing: the caller commits the pass to remote.escrowed, and a provider
// opens its gate only from that committed row. A copy that fails is
// keys.ErrNotEscrowed; a key file this node cannot open is
// keys.ErrMaterialUnavailable; a store whose master key a key service holds
// has no key file to check, and is refused settings.ErrInvalid.
//
// ponytail: builds a provider over the store's committed remote.materials
// for each call, opening its key files again, because the node composes no
// provider yet. Ask the store's running provider once the node holds one.
func (k *Keys) VerifyEscrow(ctx context.Context, store [16]byte, copy []byte) (masterKeyID string, fingerprint, proof [32]byte, err error) {
	if k == nil || k.Records == nil || k.Settings == nil {
		return "", fingerprint, proof, fmt.Errorf("content: the node has not opened the store's key records: %w", keys.ErrMaterialUnavailable)
	}
	row, found, err := k.Settings.Setting(ctx, entity.SettingScope{Kind: entity.ScopeRemote, ID: store}, keyMaterials)
	if err != nil {
		return "", fingerprint, proof, fmt.Errorf("content: read %s: %w", keyMaterials, err)
	}
	var m storedMaterials
	if found {
		if err := json.Unmarshal(row.Value, &m); err != nil {
			return "", fingerprint, proof, fmt.Errorf("content: the stored %s does not decode: %w", keyMaterials, err)
		}
	}
	if m.KeyFile == "" {
		return "", fingerprint, proof, fmt.Errorf("content: the store's master key is held by no key file, so it has no escrow to check: %w", settings.ErrInvalid)
	}

	k.escrow.Lock()
	defer k.escrow.Unlock()
	p, err := provider.New(ctx, provider.Config{KeyFile: m.KeyFile, RetiredKeyFiles: m.RetiredFiles, Passphrase: k.Passphrase}, provider.Deps{
		Records: k.Records, Rand: rand.Reader, Store: store,
		KeysObjects: func(context.Context, entity.NamespaceID) (provider.ControlStore, error) {
			return nil, errors.New("content: an escrow check writes no keys object")
		},
	})
	if err != nil {
		return "", fingerprint, proof, fmt.Errorf("content: open the store's key files: %w: %w", keys.ErrMaterialUnavailable, err)
	}
	e, err := p.VerifyEscrow(ctx, copy)
	return e.MasterKeyID, e.Fingerprint, e.Proof, err
}
