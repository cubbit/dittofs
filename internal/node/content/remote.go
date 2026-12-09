package content

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keys/provider"

	// The shipped transforms, registered at init so a store configuration
	// can name them.
	_ "github.com/cubbit/dittofs/pkg/transform/compress/lz4"
	_ "github.com/cubbit/dittofs/pkg/transform/compress/zstd"
	_ "github.com/cubbit/dittofs/pkg/transform/encrypt/aesgcm"
)

// The remote section's keys this file judges, as written.
const (
	keyTransforms = "remote.transforms"
	keyMaterials  = "remote.materials"
	keyEscrowed   = "remote.escrowed"
)

// transformSettings is the transform chain's and the material provider's part
// of a remote store's section (RFC 5 §3.2, RFC 13 Appendix B).
type transformSettings struct {
	// Transforms is the chain, in stage order; empty compresses and encrypts
	// nothing.
	Transforms []transformSetting `json:"transforms" class:"next write"`
	// Require names configured transforms every body must carry.
	Require []string `json:"require" class:"next write"`
	// Materials names the material provider and how to reach it, by
	// reference only.
	Materials materialsSetting `json:"materials" class:"live"`
	// KMIPClientKey names the sealed secret holding the KMIP client's key.
	KMIPClientKey entity.SecretRef `json:"kmip_client_key" class:"live"`
	// Escrowed is the passed escrow checks, written by verify-escrow alone.
	Escrowed []escrowSetting `json:"escrowed" class:"live"`
}

// transformSetting is one configured transform: its registered name and its
// own settings, which its factory judges.
type transformSetting struct {
	Name     string         `json:"name"`
	Settings map[string]any `json:"settings"`
}

// materialsSetting is the material provider: a key file with its retired
// files, or a key service.
type materialsSetting struct {
	KeyFile      string       `json:"key_file"`
	RetiredFiles []string     `json:"retired_files"`
	KMIP         *kmipSetting `json:"kmip"`
}

// kmipSetting is a key service holding the master key; the client key is
// kmip_client_key, a key of its own since a reference is a top-level field.
type kmipSetting struct {
	Endpoint   string        `json:"endpoint"`
	ServerName string        `json:"server_name"`
	Key        string        `json:"key"`
	ClientCert string        `json:"client_cert"`
	ServerCA   string        `json:"server_ca"`
	Timeout    time.Duration `json:"timeout"`
}

// escrowSetting is one passed escrow check, its fingerprint and proof in hex.
type escrowSetting struct {
	MasterKeyID string `json:"master_key_id"`
	Fingerprint string `json:"fingerprint"`
	Proof       string `json:"proof"`
}

// shapeKey stands in for the KMIP client key and the key file's passphrase,
// neither of which the section holds, when Validate hands provider's shape
// check a Config: the check reads that each is present, not what it is.
const (
	shapePassphrase = "validated without the passphrase"
	shapeClientKey  = "-----BEGIN PRIVATE KEY-----\nAA==\n-----END PRIVATE KEY-----\n"
)

// Validate refuses a chain NewChain refuses and a material provider
// provider.ValidateConfig refuses, each naming its key. The chain is
// validated by building it as a store builds it, with a provider that holds
// no material, so the write and the build share one validator (RFC 13 §6).
func (t transformSettings) Validate() error {
	if err := validateChain(t.Transforms, t.Require); err != nil {
		return err
	}

	// decision: kmip_client_key is not required beside materials.kmip, though
	// the provider cannot reach the key service without it: a store's create
	// seals only its credential, so a store naming a key service is created
	// first and its client key sealed after, through the generic setting
	// route, which names the store's scope as the secret's owner. Require it
	// once a create can seal it.
	kmip := t.Materials.KMIP != nil
	if !kmip && t.KMIPClientKey != (entity.SecretRef{}) {
		return errors.New("kmip_client_key: set without materials.kmip")
	}

	passphrase, clientKey := shapePassphrase, []byte(nil)
	if kmip {
		passphrase, clientKey = "", []byte(shapeClientKey)
	}
	cfg, err := t.providerConfig(passphrase, clientKey)
	if err != nil {
		return fmt.Errorf("escrowed: %w", err)
	}
	if err := provider.ValidateConfig(cfg); err != nil {
		field := "materials"
		if strings.HasPrefix(err.Error(), "provider: escrow pass") {
			field = "escrowed"
		}
		return fmt.Errorf("%s: %w", field, err)
	}

	return nil
}

// validateChain builds the chain of list and require with no material, and
// names require in the refusal when the list alone builds.
func validateChain(list []transformSetting, require []string) error {
	cfg := chainConfig(list)
	err := buildChain(cfg, require)
	if err == nil {
		return nil
	}
	if len(require) > 0 && buildChain(cfg, nil) == nil {
		return fmt.Errorf("require: %w", err)
	}
	return fmt.Errorf("transforms: %w", err)
}

// buildChain is chain.NewChain over cfg with no material, a discarding
// logger and a recorder that keeps nothing.
func buildChain(cfg []transform.Config, require []string) error {
	_, err := chain.NewChain(context.Background(), cfg, noMaterial{}, chain.Deps{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Recorder: noRecorder{},
		Require:  require,
		Encrypts: func(entity.NamespaceID) bool { return false },
	})
	return err
}

// chainConfig is list as the chain takes it.
func chainConfig(list []transformSetting) []transform.Config {
	cfg := make([]transform.Config, len(list))
	for i, s := range list {
		cfg[i] = transform.Config{Name: s.Name, Settings: s.Settings}
	}
	return cfg
}

// providerConfig is the provider's Config of t, with the key file's
// passphrase from the root (RFC 13 Appendix C) and the KMIP client key's
// unsealed value.
func (t transformSettings) providerConfig(passphrase string, clientKey []byte) (provider.Config, error) {
	m := t.Materials
	cfg := provider.Config{KeyFile: m.KeyFile, RetiredKeyFiles: m.RetiredFiles}
	if m.KMIP != nil {
		k := m.KMIP
		cfg.KMIP = provider.KMIPConfig{
			Endpoint: k.Endpoint, ServerName: k.ServerName, Key: k.Key,
			ClientCert: k.ClientCert, ClientKey: clientKey, ServerCA: k.ServerCA, Timeout: k.Timeout,
		}
	} else {
		cfg.Passphrase = passphrase
	}
	for _, e := range t.Escrowed {
		fp, err := hex32(e.Fingerprint)
		if err != nil {
			return provider.Config{}, fmt.Errorf("escrow pass of %q: fingerprint %w", e.MasterKeyID, err)
		}
		proof, err := hex32(e.Proof)
		if err != nil {
			return provider.Config{}, fmt.Errorf("escrow pass of %q: proof %w", e.MasterKeyID, err)
		}
		cfg.Escrowed = append(cfg.Escrowed, provider.Escrow{MasterKeyID: e.MasterKeyID, Fingerprint: fp, Proof: proof})
	}
	return cfg, nil
}

// hex32 reads s as 32 bytes in hex.
func hex32(s string) (out [32]byte, err error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != len(out) {
		return out, errors.New("is not 64 hex digits")
	}
	copy(out[:], b)
	return out, nil
}

// noMaterial is a provider that holds no material, every call
// keys.ErrUnknownMaterial, which no transform's factory reaches.
type noMaterial struct{}

func (noMaterial) Current(context.Context, entity.NamespaceID, string) (keys.MaterialID, error) {
	return keys.MaterialID{}, keys.ErrUnknownMaterial
}

func (noMaterial) Get(context.Context, keys.MaterialID) ([]byte, error) {
	return nil, keys.ErrUnknownMaterial
}

// noRecorder resolves series that keep nothing.
type noRecorder struct{}

func (noRecorder) For(string) chain.TransformRecorder { return noRecorder{} }

func (noRecorder) Encoded(bool, int, int, time.Duration) {}
func (noRecorder) Decoded(int, int, time.Duration)       {}
func (noRecorder) DecodeFailed(chain.FailureReason)      {}

// Keys reads what the remote section's checks need of a store's master keys
// with no provider running: the master keys its key records name, and a key
// file's master key ID. Records is nil until the node opens its metadata
// store, and a check that needs it then refuses as unavailable.
type Keys struct {
	Records provider.KeyRecords
}

// check is the remote section's CheckTx: the master key changes only by
// rotation, a retired key file leaves only when no record still needs it,
// the escrow passes change only by verify-escrow, and the encrypt stage is
// neither gained nor lost while a namespace names the store. Each compares
// the value the write leaves with the row the store holds, which a store's
// create has already written, so a create's first value passes.
func (k *Keys) check(tx entity.ControlPlaneTx, w settings.Write, eff remoteSettings) error {
	switch w.Key {
	case keyMaterials:
		return k.checkMaterials(tx, w, eff.Materials)
	case keyEscrowed:
		var old []escrowSetting
		if _, err := stored(tx, w.Scope, keyEscrowed, &old); err != nil {
			return err
		}
		// decision: verify-escrow is the one writer of remote.escrowed, with
		// a raw put no section's check judges, so no operator can type a pass
		// the provider never made; every write this check sees that changes
		// the list is refused. Withdrawn if RFC 16 gains a record for the
		// pass of its own.
		if !reflect.DeepEqual(norm(old), norm(eff.Escrowed)) {
			return w.Refuse("written only by POST /api/v1/stores/{id}:verify-escrow")
		}
	case keyTransforms:
		var old []transformSetting
		if _, err := stored(tx, w.Scope, keyTransforms, &old); err != nil {
			return err
		}
		if encrypts(old) == encrypts(eff.Transforms) {
			return nil
		}
		// decision: the control plane cannot see a store's content, so the
		// encrypt stage is held while any namespace names the store, read
		// tracked: wider than "holds content", so it fails closed, and a
		// namespace's create racing this write conflicts with it.
		named, err := tx.StoreNamed(w.Scope.ID)
		if err != nil {
			return fmt.Errorf("remote: read whether a namespace names the store: %w", err)
		}
		if named {
			return w.Bound("adding or removing the encrypt stage, while a namespace names the store (RFC 5 §3.2)")
		}
	}
	return nil
}

// norm is list with an empty list read as none.
func norm(list []escrowSetting) []escrowSetting {
	if len(list) == 0 {
		return nil
	}
	return list
}

// checkMaterials refuses a changed master key and a retired file removed
// while a key record of the store still needs it.
//
// decision: the master key, the key file or the KMIP key's name, changes only
// through rotate-master-key, which swaps key_file and retired_files with a
// raw put this check never sees, as its failure hook swaps them back: those
// two writes are the only ones it does not judge. The endpoint, server name,
// certificates and timeout stay writable.
func (k *Keys) checkMaterials(tx entity.ControlPlaneTx, w settings.Write, cur materialsSetting) error {
	var old materialsSetting
	found, err := stored(tx, w.Scope, keyMaterials, &old)
	if err != nil || !found {
		return err
	}
	if old.KeyFile != cur.KeyFile || kmipKey(old) != kmipKey(cur) {
		return w.Refuse("the master key changes only through POST /api/v1/stores/{id}:rotate-master-key")
	}

	var removed []string
	for _, f := range old.RetiredFiles {
		if !slices.Contains(cur.RetiredFiles, f) {
			removed = append(removed, f)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	return k.checkRemoved(w, cur, removed)
}

// checkRemoved refuses removing the retired files removed unless every master
// key the store's records name is key_file's or a remaining retired file's.
// It judges the records, never what a running provider holds, so it answers
// the same on every node; a file that names nothing can go.
func (k *Keys) checkRemoved(w settings.Write, cur materialsSetting, removed []string) error {
	if k == nil || k.Records == nil {
		return fmt.Errorf("%s: the node has not opened the store's key records: %w", w.Key, keys.ErrMaterialUnavailable)
	}
	// CheckTx takes no context; the reads are the metadata store's own.
	named, err := provider.MasterKeysNamed(context.Background(), k.Records, w.Scope.ID)
	if err != nil {
		return fmt.Errorf("%s: read the master keys the store's records name: %w: %w", w.Key, keys.ErrMaterialUnavailable, err)
	}

	held := make([][]byte, 0, 1+len(cur.RetiredFiles))
	for _, f := range append([]string{cur.KeyFile}, cur.RetiredFiles...) {
		id, err := keyFileID(f)
		if err != nil {
			return fmt.Errorf("%s: key file %q: %w: %w", w.Key, f, keys.ErrMaterialUnavailable, err)
		}
		held = append(held, id)
	}
	for _, id := range named {
		if !slices.ContainsFunc(held, func(h []byte) bool { return string(h) == string(id) }) {
			return w.Refuse(fmt.Sprintf("a key record still names master key %x, so retired files %q stay", id, removed))
		}
	}
	return nil
}

// keyFileID is the master key ID path's key file records, its 16 bytes as a
// key record names it, read without the passphrase.
func keyFileID(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s, err := keyfile.MasterKeyID(raw)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("master key ID %q is not a UUID's text", s)
	}
	return id[:], nil
}

// kmipKey is the KMIP name of m's master key, marked so a key service naming
// none differs from a key file; empty for a key file. The endpoint and the
// server name are not in it: they say where the key is reached.
func kmipKey(m materialsSetting) string {
	if m.KMIP == nil {
		return ""
	}
	return "kmip:" + m.KMIP.Key
}

// encrypts reports whether list holds a transform of the encrypt stage.
func encrypts(list []transformSetting) bool {
	return slices.ContainsFunc(list, func(s transformSetting) bool {
		st, ok := chain.StageOf(s.Name)
		return ok && st == transform.StageEncrypt
	})
}

// stored decodes the row key holds at scope into v, read tracked through
// tx, and reports whether one was there.
func stored(tx entity.ControlPlaneTx, scope entity.SettingScope, key string, v any) (bool, error) {
	row, found, err := tx.Setting(scope, key)
	if err != nil {
		return false, fmt.Errorf("remote: read %s: %w", key, err)
	}
	if !found {
		return false, nil
	}
	if err := json.Unmarshal(row.Value, v); err != nil {
		return false, fmt.Errorf("remote: the stored %s does not decode: %w", key, err)
	}
	return true, nil
}
