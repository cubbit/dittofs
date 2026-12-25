package content

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keys/provider"
)

// Salvage is the engine's Salvage (RFC 1 §3): each export's key is a fresh
// salvage key its wrapper draws and wraps (RFC 5 Appendix B.2), and every
// record is sealed under AES-256-GCM, the AEAD that seals blocks. The key is
// cleared before NewSeal returns: the Seal holds only the cipher built from
// it, whose expanded key stays reachable until the Seal is dropped. The zero
// Salvage holds no wrapper and fails every export.
type Salvage struct {
	wrapper func(ctx context.Context, j journal.JournalID, tag journal.ShareTag) (w keys.SalvageWrapper, release func(), err error)
}

// NewSalvage returns a Salvage that takes each export's key wrapper, and the
// function releasing it once the key is wrapped, from wrapper.
func NewSalvage(wrapper func(ctx context.Context, j journal.JournalID, tag journal.ShareTag) (keys.SalvageWrapper, func(), error)) Salvage {
	return Salvage{wrapper: wrapper}
}

// Salvage returns the Salvage whose keys are wrapped under the master key of
// the store configuration salvageWrapper chooses.
func (k *Keys) Salvage() Salvage { return NewSalvage(k.salvageWrapper) }

var _ engine.Salvage = Salvage{}

// errNoMasterKey fails an export on an installation none of whose store
// configurations holds a master key: a salvage export is never plaintext.
var errNoMasterKey = fmt.Errorf("content: no store configuration holds a master key to wrap a salvage key under: %w", keys.ErrMaterialUnavailable)

// errKeyServiceOnly fails an export on an installation whose only store
// configurations holding a master key hold it in a key service, which a
// salvage key is not wrapped under yet.
var errKeyServiceOnly = fmt.Errorf("content: only key-service store configurations hold a master key, and a salvage key is not wrapped under one: %w", keys.ErrMaterialUnavailable)

const (
	salvageKeyLen = 32 // AES-256
	gcmNonceLen   = 12
	gcmCounterW   = 8                         // a record's uint64 counter
	gcmCounterAt  = gcmNonceLen - gcmCounterW // the counter fills the nonce's tail
)

// NewSeal draws and wraps a salvage key bound to export, and returns the Seal
// over it. A wrapper's error, no master key among them, fails it.
func (s Salvage) NewSeal(ctx context.Context, j journal.JournalID, tag journal.ShareTag, export []byte) (engine.Seal, error) {
	if s.wrapper == nil {
		return nil, errNoMasterKey
	}
	w, release, err := s.wrapper(ctx, j, tag)
	if err != nil {
		return nil, err
	}
	defer release()
	key, wrap, err := w.WrapSalvageKey(ctx, export)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	if len(key) != salvageKeyLen {
		return nil, fmt.Errorf("content: a salvage key of %d bytes, want %d", len(key), salvageKeyLen)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &salvageSeal{aead: aead, wrap: wrap}, nil
}

// salvageSeal is one export's seal. Each record's nonce is a counter, unique
// under the export's one key, written after the sealed bytes so a record
// seals in place. It is not safe for concurrent use.
type salvageSeal struct {
	aead cipher.AEAD
	wrap []byte
	n    uint64
}

func (s *salvageSeal) Wrap() []byte { return s.wrap }

// Seal appends plain sealed under aad to dst, then the nonce: ciphertext ‖
// tag ‖ nonce. dst may be plain[:0] with room for the tag and the nonce.
func (s *salvageSeal) Seal(dst, aad, plain []byte) []byte {
	var nonce [gcmNonceLen]byte
	binary.BigEndian.PutUint64(nonce[gcmCounterAt:], s.n)
	s.n++
	return append(s.aead.Seal(dst, nonce[:], plain, aad), nonce[:]...)
}

// salvageWrapper is the provider of the store configuration whose master key
// wraps journal j's salvage keys, built over that configuration's committed
// remote.materials, and the function that closes it.
//
// decision: the configuration is the one of the shares the journal serves
// that holds a master key, the lowest store ID among them when several do;
// with none, the installation's lowest store ID that holds one; and none at
// all fails the export, never sealing it under nothing. So the export opens
// with the key of whoever holds the journal's shares, else the
// installation's, a key held in a key service aside (below). Nothing records which journal serves a share, and the engine
// attaches every share to its one journal, so every share counts as served by
// j; and the installation's configurations are the ones some namespace names,
// since a store no namespace names is never listed without a scan of every
// setting. Withdrawn when a share records its journal, or the node holds one
// running provider per store and names the configuration itself.
//
// ponytail: builds a provider for each export, as VerifyEscrow does: one KDF
// per key file of the store, in the escrow checks' slot. Ask the store's
// running provider once the node holds one.
//
// decision: a store whose master key lives in a key service counts as holding
// none, so the choice passes over it to the next store: nothing here unseals
// remote.kmip_client_key, and its provider would refuse the configuration
// before dialing. Any other store's failure fails the export, so a failed read
// never moves an export under another store's key. Withdrawn once the client
// key is unsealed here, or the store's running provider is asked.
func (k *Keys) salvageWrapper(ctx context.Context, _ journal.JournalID, _ journal.ShareTag) (keys.SalvageWrapper, func(), error) {
	if k.Records == nil || k.Settings == nil {
		return nil, nil, fmt.Errorf("content: the node has not opened the store's key records: %w", keys.ErrMaterialUnavailable)
	}
	served, all, err := k.salvageStores(ctx)
	if err != nil {
		return nil, nil, err
	}
	kmip := false
	for _, store := range append(served, all...) {
		cfg, _, err := k.ProviderConfig(ctx, store)
		if err != nil {
			return nil, nil, err
		}
		if cfg.KMIP.Endpoint != "" {
			kmip = true
			continue
		}
		if cfg.KeyFile == "" {
			continue
		}
		if err := k.noPassphrase(cfg); err != nil {
			return nil, nil, err
		}
		release, err := k.take(ctx)
		if err != nil {
			return nil, nil, err
		}
		p, err := provider.New(ctx, cfg, k.deps(store, func(context.Context, entity.NamespaceID) (provider.ControlStore, error) {
			return nil, errors.New("content: a salvage wrap writes no keys object")
		}))
		release()
		if err != nil {
			return nil, nil, openFailed("", "", err)
		}
		return p, p.Close, nil
	}
	if kmip {
		return nil, nil, errKeyServiceOnly
	}
	return nil, nil, errNoMasterKey
}

// salvageStores is the stores of the shares' namespaces, then those of the
// other namespaces, each in ID order.
func (k *Keys) salvageStores(ctx context.Context) (served, all [][16]byte, err error) {
	for sh, err := range k.Settings.Shares(ctx) {
		if err != nil {
			return nil, nil, fmt.Errorf("content: list the shares: %w: %w", keys.ErrMaterialUnavailable, err)
		}
		for _, g := range sh.Namespaces {
			n, found, err := k.Settings.Namespace(ctx, g.Namespace)
			if err != nil {
				return nil, nil, fmt.Errorf("content: read namespace %s: %w: %w", g.Namespace, keys.ErrMaterialUnavailable, err)
			}
			if found && n.Store != ([16]byte{}) {
				served = append(served, n.Store)
			}
		}
	}
	for n, err := range k.Settings.Namespaces(ctx, entity.NamespaceID{}) {
		if err != nil {
			return nil, nil, fmt.Errorf("content: list the namespaces: %w: %w", keys.ErrMaterialUnavailable, err)
		}
		if n.Store != ([16]byte{}) && !slices.Contains(served, n.Store) {
			all = append(all, n.Store)
		}
	}
	order := func(s [][16]byte) [][16]byte {
		slices.SortFunc(s, func(a, b [16]byte) int { return bytes.Compare(a[:], b[:]) })
		return slices.Compact(s)
	}
	return order(served), order(all), nil
}
