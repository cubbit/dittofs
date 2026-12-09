package content

import (
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys/provider"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// The section's chain check and the chain a store builds over real material
// refuse the same lists: the write and the build share one validator.
func TestValidateAgreesWithNewChain(t *testing.T) {
	accept := map[string]any{"with_encryption": "accept"}
	for _, tc := range []struct {
		name    string
		list    []transformSetting
		require []string
		ok      bool
	}{
		{"empty", nil, nil, true},
		{"aes-gcm", []transformSetting{{Name: "aes-gcm"}}, nil, true},
		{"zstd level 9", []transformSetting{{Name: "zstd", Settings: map[string]any{"level": float64(9)}}}, nil, true},
		{"accepted pair", []transformSetting{{Name: "zstd", Settings: accept}, {Name: "aes-gcm"}}, []string{"aes-gcm"}, true},
		{"pair without accept", []transformSetting{{Name: "lz4"}, {Name: "aes-gcm"}}, nil, false},
		{"out of order", []transformSetting{{Name: "aes-gcm"}, {Name: "zstd"}}, nil, false},
		{"two compressors", []transformSetting{{Name: "zstd"}, {Name: "lz4"}}, nil, false},
		{"unregistered", []transformSetting{{Name: "rot13"}}, nil, false},
		{"misspelt setting", []transformSetting{{Name: "zstd", Settings: map[string]any{"levle": float64(3)}}}, nil, false},
		{"level out of range", []transformSetting{{Name: "zstd", Settings: map[string]any{"level": float64(99)}}}, nil, false},
		{"unregistered require", []transformSetting{{Name: "aes-gcm"}}, []string{"rot13"}, false},
		{"compressor required", []transformSetting{{Name: "zstd"}}, []string{"zstd"}, false},
	} {
		section := validateChain(tc.list, tc.require)
		_, built := chain.NewChain(context.Background(), chainConfig(tc.list), keystest.NewMemory(), chain.Deps{
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Recorder: noRecorder{}, Require: tc.require,
			Encrypts: func(entity.NamespaceID) bool { return true },
		})
		if (section == nil) != tc.ok || (built == nil) != tc.ok {
			t.Errorf("%s: the section's check %v, the chain's build %v; want both accepted %v", tc.name, section, built, tc.ok)
		}
	}
}

// The KMIP block converts field by field, a missing server name to an empty
// one, which the custody reads as the endpoint; the escrow passes convert
// from hex.
func TestProviderConfigConverts(t *testing.T) {
	ts := transformSettings{Materials: materialsSetting{KMIP: &kmipSetting{
		Endpoint: "kms:5696", Key: "master", ClientCert: "/c", ServerCA: "/ca", Timeout: time.Second}}}
	cfg, err := ts.providerConfig("ignored", []byte("pem"))
	if err != nil {
		t.Fatalf("providerConfig: %v", err)
	}
	k := cfg.KMIP
	if k.Endpoint != "kms:5696" || k.ServerName != "" || k.Key != "master" || k.ClientCert != "/c" ||
		k.ServerCA != "/ca" || k.Timeout != time.Second || string(k.ClientKey) != "pem" || cfg.Passphrase != "" {
		t.Errorf("the KMIP config %+v, passphrase %q; want each field carried and no passphrase", k, cfg.Passphrase)
	}

	ts = transformSettings{
		Materials: materialsSetting{KeyFile: "/a", RetiredFiles: []string{"/b"}},
		Escrowed:  []escrowSetting{{MasterKeyID: "id", Fingerprint: strings.Repeat("01", 32), Proof: strings.Repeat("02", 32)}},
	}
	cfg, err = ts.providerConfig("pass", nil)
	if err != nil {
		t.Fatalf("providerConfig: %v", err)
	}
	if cfg.KeyFile != "/a" || len(cfg.RetiredKeyFiles) != 1 || cfg.RetiredKeyFiles[0] != "/b" || cfg.Passphrase != "pass" ||
		len(cfg.Escrowed) != 1 || cfg.Escrowed[0].Fingerprint[0] != 1 || cfg.Escrowed[0].Proof[31] != 2 {
		t.Errorf("the key-file config %+v; want the files, the passphrase and the pass carried", cfg)
	}
	ts.Escrowed[0].Proof = "zz"
	if _, err := ts.providerConfig("pass", nil); err == nil {
		t.Error("a proof that is not hex converted; want refused")
	}
}

// A retired key file added to the section reaches a running provider
// through Reconfigure: it opens the file, and a path that names none is
// refused there.
func TestRetiredFileReachesTheProvider(t *testing.T) {
	const pass = "conversion test passphrase"
	dir := t.TempDir()
	file := func(name string) string {
		raw, err := keyfile.Generate(pass, true)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := file("a.key"), file("b.key")
	ts := transformSettings{Materials: materialsSetting{KeyFile: a}}
	cfg, err := ts.providerConfig(pass, nil)
	if err != nil {
		t.Fatalf("providerConfig: %v", err)
	}
	bucket := memory.New(time.Now, remote.ChecksumNone)
	p, err := provider.New(t.Context(), cfg, provider.Deps{Records: keystest.NewRecords(), Rand: rand.Reader, Store: [16]byte{1},
		KeysObjects: func(context.Context, entity.NamespaceID) (provider.ControlStore, error) { return bucket, nil }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ts.Materials.RetiredFiles = []string{b}
	if cfg, err = ts.providerConfig(pass, nil); err != nil {
		t.Fatalf("providerConfig: %v", err)
	}
	if err := p.Reconfigure(t.Context(), cfg); err != nil {
		t.Errorf("Reconfigure with B retired: %v, want accepted", err)
	}
	ts.Materials.RetiredFiles = []string{b, filepath.Join(dir, "missing.key")}
	if cfg, err = ts.providerConfig(pass, nil); err != nil {
		t.Fatalf("providerConfig: %v", err)
	}
	if err := p.Reconfigure(t.Context(), cfg); err == nil {
		t.Error("Reconfigure with a missing retired file: accepted, want refused, the file opened")
	}
}
