package content

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keys/provider"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// observed is the prefixes of this component's series.
var observed = []string{"dittofs_transform_", "dittofs_encryption_"}

// observeChain builds lz4 then aes-gcm over m, recording into rec, in a
// namespace that encrypts.
func observeChain(t *testing.T, m keys.Provider, rec chain.Recorder) transform.Chain {
	t.Helper()
	c, err := chain.NewChain(t.Context(), []transform.Config{
		{Name: "lz4", Settings: map[string]any{"with_encryption": "accept"}},
		{Name: "aes-gcm"},
	}, m, chain.Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, Encrypts: func(entity.NamespaceID) bool { return true }})
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}
	return c
}

// failureKey is transform_decode_failures_total's sample for name and reason.
func failureKey(name, reason string) string {
	return fmt.Sprintf("dittofs_transform_decode_failures_total{error=%s,transform=%s}", reason, name)
}

// A scripted run through a real chain of lz4 and aes-gcm, of encodes, an lz4
// decline, decodes and each decode failure aes-gcm can meet, lands in a
// scrape under every series and label RFC 5 §6 and Appendix B.6 name, with
// the type and label names chain.Series gives: an encrypt-stage encode counts
// once in encryption_chunks_total and an lz4 one not at all. A series under
// a wrong name, type, label or side, a count under the wrong transform, or a
// decline counted as encrypted fails here.
func TestRecorderScrape(t *testing.T) {
	prof.Watch(t, prof.Options{})
	ctx := t.Context()
	m := metrics.New("test", "test")
	rec := NewRecorder(m)
	ns := entity.NewNamespaceID()
	key := bytes.Repeat([]byte{7}, 32)
	material := func() *keystest.Memory {
		mem := keystest.NewMemory()
		mem.Give(ns, keys.KindDataKey, "d", key)
		return mem
	}
	writer := material()
	writer.Give(ns, keys.KindChunkingKey, "c", key)
	full := observeChain(t, writer, rec)
	unknown := observeChain(t, keystest.NewMemory(), rec)
	gone := material()
	gone.Destroy(keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "d"})
	destroyed := observeChain(t, gone, rec)
	moved := material()
	moved.Replace(keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "d"}, bytes.Repeat([]byte{8}, 32))
	replaced := observeChain(t, moved, rec)

	const size = 4096
	compressible, random := bytes.Repeat([]byte("a"), size), make([]byte, size)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	encode := func(plain []byte) ([]byte, []transform.Encoded) {
		t.Helper()
		a, err := full.Pin(ctx, ns)
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		defer a.Release()
		body, encs, err := a.Encode(ctx, nil, sha256.Sum256(plain), plain)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		return body, encs
	}
	decode := func(c transform.Chain, plain, body []byte, limit int, encs []transform.Encoded, want error) {
		t.Helper()
		if _, err := c.Decode(ctx, ns, nil, sha256.Sum256(plain), body, limit, encs); !errors.Is(err, want) {
			t.Fatalf("Decode = %v, want %v", err, want)
		}
	}

	body, encs := encode(compressible)
	encode(compressible)
	declined, declinedEncs := encode(random)
	decode(full, compressible, body, size, encs, nil)
	decode(full, random, declined, size, declinedEncs, nil)
	tampered := slices.Clone(body)
	tampered[len(tampered)-1] ^= 1
	decode(full, compressible, tampered, size, encs, transform.ErrMalformed)
	decode(full, compressible, body, 1, encs, transform.ErrTooLarge)
	decode(unknown, compressible, body, size, encs, keys.ErrUnknownMaterial)
	decode(destroyed, compressible, body, size, encs, keys.ErrMaterialDestroyed)
	decode(replaced, compressible, body, size, encs, keys.ErrMaterialUnavailable)

	got, labels, types := samplesOf(t, m, observed...)

	// The bytes depend on lz4's output, so they are checked by their sides:
	// what lz4 hands aes-gcm on encode is what aes-gcm takes in, and what
	// aes-gcm hands lz4 on decode, beside the declined chunk, is lz4's input.
	b := func(name, dir, side string) string {
		return fmt.Sprintf("dittofs_transform_bytes_total{direction=%s,side=%s,transform=%s}", dir, side, name)
	}
	if v := got[b("lz4", "encode", "in")]; v != 3*size {
		t.Errorf("%s = %v, want %d", b("lz4", "encode", "in"), v, 3*size)
	}
	if lz, aes := got[b("lz4", "encode", "out")], got[b("aes-gcm", "encode", "in")]; lz != aes || lz >= 3*size {
		t.Errorf("lz4's encode out %v, aes-gcm's encode in %v: want equal and below lz4's in, %d", lz, aes, 3*size)
	}
	if aes, lz := got[b("aes-gcm", "decode", "out")], got[b("lz4", "decode", "in")]; aes != lz+size {
		t.Errorf("aes-gcm's decode out %v, want lz4's decode in %v plus the declined chunk's %d", aes, lz, size)
	}
	if v := got[b("lz4", "decode", "out")]; v != size {
		t.Errorf("%s = %v, want %d", b("lz4", "decode", "out"), v, size)
	}

	want := map[string]float64{
		"dittofs_encryption_chunks_total{}":                                   3,
		"dittofs_transform_chunks_total{applied=true,transform=lz4}":          2,
		"dittofs_transform_chunks_total{applied=false,transform=lz4}":         1,
		"dittofs_transform_chunks_total{applied=true,transform=aes-gcm}":      3,
		"dittofs_transform_seconds_count{direction=encode,transform=lz4}":     3,
		"dittofs_transform_seconds_count{direction=encode,transform=aes-gcm}": 3,
		"dittofs_transform_seconds_count{direction=decode,transform=lz4}":     1,
		"dittofs_transform_seconds_count{direction=decode,transform=aes-gcm}": 2,
	}
	for _, name := range []string{"lz4", "zstd", "aes-gcm", "envelope"} {
		for r := range numReasons {
			want[failureKey(name, chain.FailureReason(r).String())] = 0
		}
	}
	for _, r := range []string{"malformed", "too_large", "material_unknown", "material_destroyed", "material_unavailable"} {
		want[failureKey("aes-gcm", r)] = 1
	}
	for _, name := range []string{"lz4", "aes-gcm"} {
		for _, dir := range directions {
			for _, side := range sides {
				want[b(name, dir, side)] = got[b(name, dir, side)]
			}
		}
	}
	// A histogram's sum is a time; only its presence is the series'.
	for k := range got {
		if strings.HasPrefix(k, "dittofs_transform_seconds_sum") {
			want[k] = got[k]
		}
	}
	for _, k := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[k]; !ok {
			t.Errorf("scrape holds %s = %v, want no such series", k, got[k])
		}
	}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if v, ok := got[k]; !ok || v != want[k] {
			t.Errorf("%s = %v (present %v), want %v", k, v, ok, want[k])
		}
	}

	for _, s := range chain.Series() {
		if s.Name == "encryption_current_key_age_seconds" || s.Name == "encryption_keys_unavailable" {
			continue // Materials' series
		}
		name := metrics.Namespace + "_" + s.Name
		if types[name] != s.Type {
			t.Errorf("%s has type %q, want %q", name, types[name], s.Type)
		}
		if w := slices.Sorted(slices.Values(s.Labels)); !slices.Equal(labels[name], w) && len(w) > 0 {
			t.Errorf("%s has labels %v, want %v", name, labels[name], w)
		}
	}
}

// A transform under a name no shipped transform has gets the four series
// from its first calls: the recorder serves any registered name, so a custom
// transform writes none. A recorder keyed by a list of known names fails here.
func TestRecorderCustomTransform(t *testing.T) {
	prof.Watch(t, prof.Options{})
	m := metrics.New("test", "test")
	r := NewRecorder(m).For("my-parity")
	r.Encoded(true, 8, 12, time.Millisecond)
	r.Decoded(12, 8, time.Millisecond)
	r.DecodeFailed(chain.ReasonMalformed)

	got, _, _ := samplesOf(t, m, observed...)
	for _, k := range []string{
		"dittofs_transform_chunks_total{applied=true,transform=my-parity}",
		"dittofs_transform_bytes_total{direction=encode,side=out,transform=my-parity}",
		"dittofs_transform_seconds_count{direction=decode,transform=my-parity}",
		failureKey("my-parity", "malformed"),
	} {
		if got[k] == 0 {
			t.Errorf("%s = %v, want recorded", k, got[k])
		}
	}
	if _, ok := got["dittofs_encryption_chunks_total{}"]; ok {
		t.Error("a transform of no stage counted encryption_chunks_total; want only an encrypt-stage transform to")
	}
}

// Once a chain with aes-gcm is built, before any decode, a scrape holds its
// five transform_decode_failures_total series at 0, so an alert reading the
// counter sees it from the store's open. A counter that first appears at 1
// fails here.
func TestDecodeFailuresExistAtZero(t *testing.T) {
	prof.Watch(t, prof.Options{})
	m := metrics.New("test", "test")
	observeChain(t, keystest.NewMemory(), NewRecorder(m))

	got, _, _ := samplesOf(t, m, observed...)
	for _, r := range []string{"malformed", "material_unavailable", "material_unknown", "material_destroyed", "too_large"} {
		if v, ok := got[failureKey("aes-gcm", r)]; !ok || v != 0 {
			t.Errorf("%s = %v (present %v), want 0 and present", failureKey("aes-gcm", r), v, ok)
		}
	}
}

// Recording on resolved series allocates nothing (RFC 25 §2.9).
func TestAllocsRecorder(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	r := NewRecorder(metrics.New("test", "test")).For("aes-gcm")
	for name, f := range map[string]func(){
		"Encoded":      func() { r.Encoded(true, 4096, 4127, time.Millisecond) },
		"Decoded":      func() { r.Decoded(4127, 4096, time.Millisecond) },
		"DecodeFailed": func() { r.DecodeFailed(chain.ReasonMaterialUnknown) },
	} {
		if n := testing.AllocsPerRun(100, f); n != 0 {
			t.Errorf("%s allocates %v per call, want 0", name, n)
		}
	}
}

// materialFixture is a real provider over a key file, whose keys for one
// encrypting namespace were made by another provider over src; live is
// what the provider under test reads.
type materialFixture struct {
	p          *provider.Provider
	src, live  *keystest.Records
	ns         entity.NamespaceID
	rows       map[string]provider.Row // src's rows by kind
	passphrase string
}

func newMaterialFixture(t *testing.T, written time.Time) materialFixture {
	t.Helper()
	const pass = "observe test passphrase"
	raw, err := keyfile.Generate(pass, true)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := transformSettings{Materials: materialsSetting{KeyFile: path}}.providerConfig(pass, nil)
	if err != nil {
		t.Fatalf("providerConfig: %v", err)
	}
	bucket := memory.New(time.Now, remote.ChecksumNone)
	over := func(r *keystest.Records) *provider.Provider {
		p, err := provider.New(t.Context(), cfg, provider.Deps{Records: r, Rand: rand.Reader, Store: [16]byte{1},
			Now:         func() time.Time { return written },
			KeysObjects: func(context.Context, entity.NamespaceID) (provider.ControlStore, error) { return bucket, nil }})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return p
	}

	f := materialFixture{src: keystest.NewRecords(), live: keystest.NewRecords(), ns: entity.NewNamespaceID(), passphrase: pass}
	maker := over(f.src)
	pass1, err := maker.VerifyEscrow(t.Context(), raw)
	if err != nil {
		t.Fatalf("VerifyEscrow: %v", err)
	}
	cfg.Escrowed = []provider.Escrow{pass1}
	if err := maker.Reconfigure(t.Context(), cfg); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if err := maker.CreateKeys(t.Context(), f.ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	rows, err := f.src.Load(t.Context(), f.ns)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	f.rows = make(map[string]provider.Row)
	for _, r := range rows {
		f.rows[r.Kind] = r
	}
	f.p = over(f.live)
	return f
}

// put writes rows into what the provider under test reads.
func (f materialFixture) put(t *testing.T, rows ...provider.Row) {
	t.Helper()
	if err := f.live.Update(t.Context(), f.ns, func(seq uint64, _ []provider.Row) (uint64, []provider.Row, error) { return seq, rows, nil }); err != nil {
		t.Fatalf("Update: %v", err)
	}
}

func (f materialFixture) id(kind string) keys.MaterialID {
	return keys.MaterialID{Namespace: f.ns, Kind: kind, ID: f.rows[kind].ID}
}

// A key whose record was replaced makes encryption_keys_unavailable 1 and
// raises material_unavailable on its namespace naming its ID; a key the
// provider was never given raises material_unknown naming its; both clear at
// the next good read, and the key age is the injected clock's now minus the
// time the data key became current. The real provider's Status is read at
// every scrape and evaluation, so a gauge or condition read from a stale copy
// fails here, and so does a condition with no namespace or no ID.
func TestMaterialsFromTheProvider(t *testing.T) {
	prof.Watch(t, prof.Options{})
	written := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	f := newMaterialFixture(t, written)
	m := metrics.New("test", "test")
	s, err := NewMaterials(m, func() time.Time { return written.Add(90 * time.Second) })
	if err != nil {
		t.Fatalf("NewMaterials: %v", err)
	}
	defer s.Add(f.p)()

	// The data key's record holds the chunking key's wrap, and the chunking
	// key is not given yet.
	swapped := f.rows[keys.KindDataKey]
	swapped.Record = f.rows[keys.KindChunkingKey].Record
	f.put(t, swapped, f.rows[keys.KindChunkIDKey])
	data, chunking := f.id(keys.KindDataKey), f.id(keys.KindChunkingKey)
	if _, err := f.p.Get(t.Context(), data); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("Get of the replaced data key = %v, want ErrMaterialUnavailable", err)
	}
	if _, err := f.p.Get(t.Context(), chunking); !errors.Is(err, keys.ErrUnknownMaterial) {
		t.Fatalf("Get of the chunking key never given = %v, want ErrUnknownMaterial", err)
	}

	const unavailable = "dittofs_encryption_keys_unavailable{}"
	age := fmt.Sprintf("dittofs_encryption_current_key_age_seconds{namespace=%s}", f.ns)
	got, _, _ := samplesOf(t, m, observed...)
	if got[unavailable] != 1 {
		t.Errorf("%s = %v, want 1, the replaced key", unavailable, got[unavailable])
	}
	if got[age] != 90 {
		t.Errorf("%s = %v, want 90", age, got[age])
	}
	conds := s.Conditions(nil)
	wantConds := []health.Condition{
		{Name: "material_unavailable", Subject: health.Subject{Scope: health.ScopeNamespace, ID: f.ns.String()}, Cause: keys.ErrMaterialUnavailable,
			Detail: fmt.Sprintf("%s %x", keys.KindDataKey, data.ID)},
		{Name: "material_unknown", Subject: health.Subject{Scope: health.ScopeNamespace, ID: f.ns.String()}, Cause: keys.ErrUnknownMaterial,
			Detail: fmt.Sprintf("%s %x", keys.KindChunkingKey, chunking.ID)},
	}
	if !slices.Equal(conds, wantConds) {
		t.Errorf("Conditions = %+v, want %+v", conds, wantConds)
	}

	f.put(t, f.rows[keys.KindDataKey], f.rows[keys.KindChunkingKey])
	for _, id := range []keys.MaterialID{data, chunking} {
		if _, err := f.p.Get(t.Context(), id); err != nil {
			t.Fatalf("Get of %s once given right: %v", id.Kind, err)
		}
	}
	if got, _, _ := samplesOf(t, m, observed...); got[unavailable] != 0 {
		t.Errorf("%s after the good reads = %v, want 0", unavailable, got[unavailable])
	}
	if conds := s.Conditions(nil); len(conds) != 0 {
		t.Errorf("Conditions after the good reads = %+v, want none", conds)
	}

	// The namespace's key bytes appear in no series, label or condition
	// raised above: IDs only.
	plantedKeyCheck(t, f, m, conds)
}

// plantedKeyCheck searches every series name, label and value of the
// registry and every condition for the namespace's key material, raw, in
// hex and in base64, and for the passphrase.
func plantedKeyCheck(t *testing.T, f materialFixture, m *metrics.Metrics, conds []health.Condition) {
	t.Helper()
	var hay strings.Builder
	got, _, _ := samplesOf(t, m, "")
	for k := range got {
		hay.WriteString(k + "\n")
	}
	for _, c := range conds {
		fmt.Fprintf(&hay, "%s %v %v %s\n", c.Name, c.Subject, c.Cause, c.Detail)
	}
	needles := []string{f.passphrase}
	for _, kind := range []string{keys.KindChunkIDKey, keys.KindDataKey, keys.KindChunkingKey} {
		key, err := f.p.Get(t.Context(), f.id(kind))
		if err != nil {
			t.Fatalf("Get %s: %v", kind, err)
		}
		needles = append(needles, string(key), hex.EncodeToString(key), base64.StdEncoding.EncodeToString(key))
	}
	for _, n := range needles {
		if strings.Contains(hay.String(), n) {
			t.Errorf("a series or condition holds key material or the passphrase (%d bytes)", len(n))
		}
	}
}

// A master key the provider cannot use raises material_unavailable on every
// namespace it opened, naming the key's ID, and a destroyed master key raises
// nothing, since the engine owns material_destroyed. A condition raised on
// the store, or on no namespace, fails here.
func TestMasterKeyConditionOnEachOpenedNamespace(t *testing.T) {
	a, b := entity.NewNamespaceID(), entity.NewNamespaceID()
	mk, gone := []byte{0xab, 0xcd}, []byte{0xde, 0xad}
	got := materialConditions(nil, provider.Status{Opened: []entity.NamespaceID{a, b}, MasterKeysUnavailable: [][]byte{mk}, MasterKeysDestroyed: [][]byte{gone}})
	want := []health.Condition{
		{Name: "material_unavailable", Subject: health.Subject{Scope: health.ScopeNamespace, ID: a.String()}, Cause: keys.ErrMaterialUnavailable, Detail: "master key abcd"},
		{Name: "material_unavailable", Subject: health.Subject{Scope: health.ScopeNamespace, ID: b.String()}, Cause: keys.ErrMaterialUnavailable, Detail: "master key abcd"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("materialConditions = %+v, want %+v", got, want)
	}
}
