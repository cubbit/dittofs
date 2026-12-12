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

	"github.com/prometheus/client_golang/prometheus"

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
	// Every registered transform and envelope has its failures at zero; the
	// names are the ones the chain resolved, so a new registered transform
	// is held to zero too.
	for k := range got {
		if strings.HasPrefix(k, "dittofs_transform_decode_failures_total{") {
			want[k] = 0
		}
	}
	for _, name := range []string{"lz4", "aes-gcm", "envelope"} {
		for r := range chain.NumReasons {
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
		if w := slices.Sorted(slices.Values(s.Labels)); !slices.Equal(labels[name], w) {
			t.Errorf("%s has labels %v, want %v", name, labels[name], w)
		}
	}

	// An encrypt-stage transform that declines, as the chain reports one in
	// a namespace that does not encrypt, counts under applied=false and
	// never as a chunk encrypted. aes-gcm itself never declines, so its
	// recorder is called as the chain would call it.
	rec.For("aes-gcm").Encoded(false, size, size, time.Millisecond)
	after, _, _ := samplesOf(t, m, observed...)
	for k, w := range map[string]float64{
		"dittofs_encryption_chunks_total{}":                               3,
		"dittofs_transform_chunks_total{applied=false,transform=aes-gcm}": 1,
	} {
		if after[k] != w {
			t.Errorf("after aes-gcm declined a chunk, %s = %v, want %v", k, after[k], w)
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
	rec := NewRecorder(metrics.New("test", "test"))
	r, lz := rec.For("aes-gcm"), rec.For("lz4")
	for name, f := range map[string]func(){
		"Encoded":          func() { r.Encoded(true, 4096, 4127, time.Millisecond) },
		"Encoded declined": func() { r.Encoded(false, 4096, 4096, time.Millisecond) },
		"Encoded of lz4":   func() { lz.Encoded(true, 4096, 2048, time.Millisecond) },
		"Decoded":          func() { r.Decoded(4127, 4096, time.Millisecond) },
		"DecodeFailed":     func() { r.DecodeFailed(chain.ReasonMaterialUnknown) },
	} {
		if n := testing.AllocsPerRun(100, f); n != 0 {
			t.Errorf("%s allocates %v per call, want 0", name, n)
		}
	}
}

// Each of a transform's series is resolved once, on its first use, however
// many calls record on it after (RFC 25 §2.9). A recorder that looks its
// series up again at every call fails here.
func TestRecorderResolvesOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := NewRecorder(metrics.New("test", "test")).For("aes-gcm").(*transformRecorder)
	calls := make(map[string]int)
	count := func(name string, res *resolved[prometheus.Counter]) {
		inner := res.resolve
		res.resolve = func() prometheus.Counter { calls[name]++; return inner() }
	}
	for a := range applied {
		count("chunks "+applied[a], r.chunks[a])
	}
	for d := range directions {
		for sd := range sides {
			count("bytes "+directions[d]+" "+sides[sd], r.bytes[d][sd])
		}
		inner := r.seconds[d].resolve
		r.seconds[d].resolve = func() prometheus.Observer { calls["seconds "+directions[d]]++; return inner() }
	}
	count("encrypted", r.encrypted)
	for range 3 {
		r.Encoded(true, 4096, 4127, time.Millisecond)
		r.Encoded(false, 4096, 4096, time.Millisecond)
		r.Decoded(4127, 4096, time.Millisecond)
	}
	if len(calls) != len(directions)*len(sides)+len(directions)+len(applied)+1 {
		t.Errorf("resolved series = %v, want every series of aes-gcm resolved", calls)
	}
	for name, n := range calls {
		if n != 1 {
			t.Errorf("series %s resolved %d times over three calls, want once", name, n)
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
	raw        []byte                                     // the key file
	over       func(*keystest.Records) *provider.Provider // a new provider over the key file and records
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

	f := materialFixture{src: keystest.NewRecords(), live: keystest.NewRecords(), ns: entity.NewNamespaceID(), passphrase: pass, raw: raw}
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
	f.over = over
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
	remove := add(t, s, "store-1", f.p)
	defer func() { remove() }()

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
	got, _, types := samplesOf(t, m, observed...)
	for _, name := range []string{"dittofs_encryption_keys_unavailable", "dittofs_encryption_current_key_age_seconds"} {
		if types[name] != "gauge" {
			t.Errorf("%s has type %q, want gauge", name, types[name])
		}
	}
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

	// Removed, the provider publishes nothing, and a second remove takes
	// nothing more.
	remove()
	remove()
	if got, _, _ := samplesOf(t, m, observed...); got[unavailable] != 0 || got[age] != 0 {
		t.Errorf("after remove, %s = %v and %s = %v (present %v), want 0 and absent", unavailable, got[unavailable], age, got[age], got[age] != 0)
	}
	if _, present := func() (float64, bool) { g, _, _ := samplesOf(t, m, observed...); v, ok := g[age]; return v, ok }(); present {
		t.Errorf("after remove, %s is still exported", age)
	}
	if conds := s.Conditions(nil); len(conds) != 0 {
		t.Errorf("Conditions after remove = %+v, want none", conds)
	}
	remove = add(t, s, "store-1", f.p)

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
// registry and every condition for the namespace's key material and the
// master key of the key file and of each of others, raw, in hex and in
// base64, and for the passphrase.
func plantedKeyCheck(t *testing.T, f materialFixture, m *metrics.Metrics, conds []health.Condition, others ...materialFixture) {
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
	for _, x := range append([]materialFixture{f}, others...) {
		_, key, err := keyfile.Open(x.raw, x.passphrase)
		if err != nil {
			t.Fatalf("open the key file: %v", err)
		}
		needles = append(needles, string(key), hex.EncodeToString(key), base64.StdEncoding.EncodeToString(key))
	}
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

// A master key the provider cannot use raises material_unavailable on its
// store, also before any namespace is loaded, and on each namespace whose
// records it wraps, naming its ID, never on a namespace under another key;
// a destroyed master key raises nothing, since the engine owns
// material_destroyed; and a Status reporting nothing, as after recovery,
// raises nothing. A condition fanned over every namespace, or none raised
// while no namespace is loaded, fails here.
func TestMasterKeyConditions(t *testing.T) {
	a, b := entity.NewNamespaceID(), entity.NewNamespaceID()
	k1, k2, gone := []byte{0xab, 0xcd}, []byte{0x12, 0x34}, []byte{0xde, 0xad}
	store := health.Subject{Scope: health.ScopeStore, ID: "store-1"}
	cond := func(sub health.Subject, mk string) health.Condition {
		return health.Condition{Name: "material_unavailable", Subject: sub, Cause: keys.ErrMaterialUnavailable, Detail: "master key " + mk}
	}
	nsSub := func(ns entity.NamespaceID) health.Subject {
		return health.Subject{Scope: health.ScopeNamespace, ID: ns.String()}
	}
	for _, tc := range []struct {
		name string
		st   provider.Status
		want []health.Condition
	}{
		{"an outage before any namespace loads", provider.Status{MasterKeysUnavailable: [][]byte{k1}},
			[]health.Condition{cond(store, "abcd")}},
		{"K1 unusable, a naming K1 and b K2", provider.Status{
			MasterKeysUnavailable: [][]byte{k1}, MasterKeysDestroyed: [][]byte{gone},
			MasterKeyNamespaces: map[string][]entity.NamespaceID{string(k1): {a}}},
			[]health.Condition{cond(store, "abcd"), cond(nsSub(a), "abcd")}},
		{"K1 and K2 unusable", provider.Status{
			MasterKeysUnavailable: [][]byte{k1, k2},
			MasterKeyNamespaces:   map[string][]entity.NamespaceID{string(k1): {a}, string(k2): {b}}},
			[]health.Condition{cond(store, "abcd"), cond(nsSub(a), "abcd"), cond(store, "1234"), cond(nsSub(b), "1234")}},
		{"recovered", provider.Status{}, nil},
	} {
		if got := materialConditions(nil, "store-1", tc.st); !slices.Equal(got, tc.want) {
			t.Errorf("%s: materialConditions = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// A namespace whose records another key file's master key wraps, read by a
// real provider that does not own that key: the gauge counts the master key
// and the data key it refuses, once each, and material_unavailable names the
// master key on the store and on that namespace alone, never on the
// namespace under the provider's own key. A gauge missing the master key, or
// a condition naming the wrong key or subject, fails here; so does a series
// or condition holding either key file's master key or any namespace key.
func TestMaterialsMasterKeyFromTheProvider(t *testing.T) {
	prof.Watch(t, prof.Options{})
	written := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	f, g := newMaterialFixture(t, written), newMaterialFixture(t, written)
	f.put(t, f.rows[keys.KindDataKey], f.rows[keys.KindChunkingKey], f.rows[keys.KindChunkIDKey])
	if err := f.live.Update(t.Context(), g.ns, func(seq uint64, _ []provider.Row) (uint64, []provider.Row, error) {
		return seq, slices.Collect(maps.Values(g.rows)), nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := f.p.Open(t.Context(), f.ns); err != nil {
		t.Fatalf("Open of the namespace under the provider's key: %v", err)
	}
	if err := f.p.Open(t.Context(), g.ns); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("control: Open of the namespace under another key file = %v, want ErrMaterialUnavailable", err)
	}
	mk, err := keyfile.MasterKeyID(g.raw)
	if err != nil {
		t.Fatal(err)
	}

	m := metrics.New("test", "test")
	s, err := NewMaterials(m, func() time.Time { return written })
	if err != nil {
		t.Fatalf("NewMaterials: %v", err)
	}
	defer add(t, s, "store-1", f.p)()

	st := f.p.Status()
	if len(st.MasterKeysUnavailable) != 1 {
		t.Fatalf("control: Status().MasterKeysUnavailable = %x, want g's master key alone", st.MasterKeysUnavailable)
	}
	got, _, _ := samplesOf(t, m, observed...)
	if w := float64(1 + len(st.Unavailable)); got["dittofs_encryption_keys_unavailable{}"] != w || w != 2 {
		t.Errorf("encryption_keys_unavailable = %v with Status.Unavailable %v, want %v: the master key and the data key it refuses", got["dittofs_encryption_keys_unavailable{}"], st.Unavailable, w)
	}
	detail := "master key " + strings.ReplaceAll(mk, "-", "")
	if !sameMasterKey(st.MasterKeysUnavailable[0], mk) {
		t.Fatalf("control: Status names master key %x, want g's %s", st.MasterKeysUnavailable[0], mk)
	}
	conds := s.Conditions(nil)
	var master []health.Condition
	for _, c := range conds {
		if c.Detail == detail {
			master = append(master, c)
		}
	}
	want := []health.Condition{
		{Name: "material_unavailable", Subject: health.Subject{Scope: health.ScopeStore, ID: "store-1"}, Cause: keys.ErrMaterialUnavailable, Detail: detail},
		{Name: "material_unavailable", Subject: health.Subject{Scope: health.ScopeNamespace, ID: g.ns.String()}, Cause: keys.ErrMaterialUnavailable, Detail: detail},
	}
	if !slices.Equal(master, want) {
		t.Errorf("master-key conditions = %+v, want %+v", master, want)
	}
	for _, c := range conds {
		if c.Subject.ID == f.ns.String() {
			t.Errorf("condition %+v on the namespace under the provider's own key, want none", c)
		}
	}

	// A second provider over the same records, as a replaced one still
	// published, counts each key both report once: the master key, and the
	// keys of g's namespace either was refused.
	second := f.over(f.live)
	if err := second.Open(t.Context(), g.ns); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Fatalf("control: the second provider's Open = %v, want ErrMaterialUnavailable", err)
	}
	defer add(t, s, "store-1", second)()
	refused := make(map[string]bool)
	for _, id := range append(st.Unavailable, second.Status().Unavailable...) {
		refused[id.Kind] = true
	}
	if got, _, _ := samplesOf(t, m, observed...); got["dittofs_encryption_keys_unavailable{}"] != float64(1+len(refused)) {
		t.Errorf("encryption_keys_unavailable with a second provider reporting the same master key = %v, want %d: the master key and the keys %v", got["dittofs_encryption_keys_unavailable{}"], 1+len(refused), refused)
	}
	plantedKeyCheck(t, f, m, conds, g)
}

// encryption_keys_unavailable counts each namespace key and master key once,
// however many providers report it, as a replaced provider still published
// reports the same, and never counts a namespace whose records could not be
// loaded, whose keys are not known. A count summed per provider, or one that
// takes the entry with no kind for a key, fails here.
func TestKeysUnavailable(t *testing.T) {
	ns := entity.NewNamespaceID()
	data := keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: "d1"}
	noRecords := keys.MaterialID{Namespace: entity.NewNamespaceID()}
	withFingerprint := data
	withFingerprint.Fingerprint[0] = 1
	mk := []byte{0xab, 0xcd}
	st := provider.Status{Unavailable: []keys.MaterialID{data, noRecords}, MasterKeysUnavailable: [][]byte{mk}}
	for _, tc := range []struct {
		name string
		sts  []storeStatus
		want int
	}{
		{"one provider", []storeStatus{{"store-1", st}}, 2},
		{"a replaced provider still published", []storeStatus{{"store-1", st}, {"store-1", st}}, 2},
		{"another master key", []storeStatus{{"store-1", st}, {"store-2", provider.Status{MasterKeysUnavailable: [][]byte{{0x12}}}}}, 3},
		{"one key under two fingerprints", []storeStatus{{"store-1", provider.Status{Unavailable: []keys.MaterialID{data}}}, {"store-1", provider.Status{Unavailable: []keys.MaterialID{withFingerprint}}}}, 1},
		{"two keys of one namespace", []storeStatus{{"store-1", provider.Status{Unavailable: []keys.MaterialID{data, {Namespace: ns, Kind: keys.KindChunkingKey, ID: "c1"}}}}}, 2},
		{"none", []storeStatus{{"store-1", provider.Status{}}}, 0},
	} {
		if got := keysUnavailable(tc.sts); got != tc.want {
			t.Errorf("%s: keysUnavailable = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A provider published under one store and added under another is refused
// with an error, and stays published under the first: it serves one store,
// and its conditions would name the first one only.
func TestMaterialsAddUnderASecondStoreIsRefused(t *testing.T) {
	s, err := NewMaterials(metrics.New("test", "test"), nil)
	if err != nil {
		t.Fatalf("NewMaterials: %v", err)
	}
	f := newMaterialFixture(t, time.Now())
	defer add(t, s, "store-1", f.p)()
	if _, err := s.Add("store-2", f.p); err == nil {
		t.Error("Add of a provider published under store-1 under store-2 = nil, want an error")
	}
	if got := s.statuses(); len(got) != 1 || got[0].store != "store-1" {
		t.Errorf("published after the refused Add = %d providers, want one under store-1", len(got))
	}
}

// Two providers reporting one namespace export the age of the one added
// last, the new one during a replacement, and every other namespace once. A
// Collect keeping the first provider's age fails here.
func TestCurrentSinceNewestWins(t *testing.T) {
	ns, other := entity.NewNamespaceID(), entity.NewNamespaceID()
	old, cur := time.Unix(100, 0), time.Unix(200, 0)
	got := currentSince([]storeStatus{
		{"store-1", provider.Status{CurrentSince: map[entity.NamespaceID]time.Time{ns: old, other: old}}},
		{"store-1", provider.Status{CurrentSince: map[entity.NamespaceID]time.Time{ns: cur}}},
	})
	if len(got) != 2 || !got[ns].Equal(cur) || !got[other].Equal(old) {
		t.Errorf("currentSince = %v, want %s at %v (the newer provider's) and %s at %v", got, ns, cur, other, old)
	}
}

// add publishes p on s under store, failing the test if Add refuses.
func add(t *testing.T, s *Materials, store string, p *provider.Provider) (remove func()) {
	t.Helper()
	remove, err := s.Add(store, p)
	if err != nil {
		t.Fatalf("Add under %s: %v", store, err)
	}
	return remove
}

// sameMasterKey reports whether id is the key file ID uuid, a UUID's text.
func sameMasterKey(id []byte, uuid string) bool {
	return fmt.Sprintf("%x", id) == strings.ReplaceAll(uuid, "-", "")
}

// Two published providers reporting one namespace, one replaced by the
// other with the new added before the old is removed, export its key age
// once, so the scrape gathers; adding a provider twice publishes it once. A
// Collect writing the namespace once per provider fails the whole gather.
func TestMaterialsOneNamespaceTwoProviders(t *testing.T) {
	prof.Watch(t, prof.Options{})
	written := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	f := newMaterialFixture(t, written)
	f.put(t, f.rows[keys.KindDataKey], f.rows[keys.KindChunkingKey], f.rows[keys.KindChunkIDKey])
	second := f.over(f.live)
	for _, p := range []*provider.Provider{f.p, second} {
		if err := p.Open(t.Context(), f.ns); err != nil {
			t.Fatalf("Open: %v", err)
		}
	}
	m := metrics.New("test", "test")
	s, err := NewMaterials(m, func() time.Time { return written })
	if err != nil {
		t.Fatalf("NewMaterials: %v", err)
	}
	defer add(t, s, "store-1", f.p)()
	removeSecond := add(t, s, "store-1", second)

	if _, err := m.Registry().Gather(); err != nil {
		t.Fatalf("Gather with two providers reporting namespace %s: %v, want gathered", f.ns, err)
	}
	if got, _, _ := samplesOf(t, m, observed...); len(got) != 2 {
		t.Errorf("scrape = %v, want the gauge and one key age", got)
	}

	// A key age read on a clock behind the record's writer is 0, not
	// negative.
	behind := metrics.New("test", "test")
	sb, err := NewMaterials(behind, func() time.Time { return written.Add(-time.Minute) })
	if err != nil {
		t.Fatalf("NewMaterials: %v", err)
	}
	defer add(t, sb, "store-1", f.p)()
	if got, _, _ := samplesOf(t, behind, observed...); got[fmt.Sprintf("dittofs_encryption_current_key_age_seconds{namespace=%s}", f.ns)] != 0 || len(got) != 2 {
		t.Errorf("scrape with the clock a minute behind the record = %v, want the gauge and a key age of 0", got)
	}

	// A repeated Add publishes nothing more, so its remove takes nothing:
	// with second removed too, the first still publishes the key age.
	add(t, s, "store-1", f.p)()
	removeSecond()
	age := fmt.Sprintf("dittofs_encryption_current_key_age_seconds{namespace=%s}", f.ns)
	if got, _, _ := samplesOf(t, m, observed...); len(got) != 2 {
		t.Errorf("scrape after a repeated Add's remove = %v, want the gauge and %s", got, age)
	}
}
