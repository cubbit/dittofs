package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// nullRecorder keeps no series: a load, nothing asserts on it.
type nullRecorder struct{}

func (nullRecorder) For(string) chain.TransformRecorder    { return nullRecorder{} }
func (nullRecorder) Encoded(bool, int, int, time.Duration) {}
func (nullRecorder) Decoded(int, int, time.Duration)       {}
func (nullRecorder) DecodeFailed(chain.FailureReason)      {}

// namespaceAt is a namespace's setting scope.
func namespaceAt(id [16]byte) entity.SettingScope {
	return entity.SettingScope{Kind: entity.ScopeNamespace, ID: id}
}

// createNS posts a namespace's create on store with settings, a JSON object.
func createNS(s *served, t *testing.T, store, settings string) reply {
	t.Helper()
	return s.do(t, http.MethodPost, "/api/v1/namespaces", `{"spec":{"store":"`+store+`","settings":`+settings+`}}`, "Idempotency-Key", t.Name()+settings)
}

// storeChain is the chain the store's stored remote.transforms configure,
// over mem, its Encrypts the one given.
func storeChain(t *testing.T, s *served, st string, mem keys.Provider, encrypts func(entity.NamespaceID) bool) transform.Chain {
	t.Helper()
	row, _ := s.settingRow(t, storeAt(idOf(t, st)), "remote.transforms")
	var cfg []transform.Config
	if row != "" {
		if err := json.Unmarshal([]byte(row), &cfg); err != nil {
			t.Fatalf("decode the store's remote.transforms %s: %v", row, err)
		}
	}
	c, err := chain.NewChain(t.Context(), cfg, mem, chain.Deps{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Recorder: nullRecorder{}, Encrypts: encrypts,
	})
	if err != nil {
		t.Fatalf("build the store's chain %s: %v", row, err)
	}
	return c
}

// encode is plain's body through c in ns, with its census.
func encode(t *testing.T, c transform.Chain, ns entity.NamespaceID, plain []byte) ([]byte, []transform.Encoded) {
	t.Helper()
	a, err := c.Pin(t.Context(), ns)
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	defer a.Release()
	body, census, err := a.Encode(t.Context(), nil, sha256.Sum256(plain), plain)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return body, census
}

// A namespace states encrypts at its creation: omitted it is 400 required;
// stated against its store's chain, true on a plain store or false on an
// encrypting one, it is 400 naming spec.settings.encrypts, writing nothing;
// matching, it is created. Any later change of it is 409 bound_setting, and
// its removal 400 required, neither writing.
func TestNamespaceStatesEncryptsAtCreation(t *testing.T) {
	s := remoteServe(t, entity.RoleOperator)
	plain := s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials))
	enc := s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials+`,"remote.transforms":[{"name":"aes-gcm"}]`))

	for _, tc := range []struct {
		name, store, settings string
		code, field           string
	}{
		{"encrypts omitted", plain, `{"remote.prefix":"p/"}`, "required", "encrypts"},
		{"true on a plain store", plain, `{"remote.prefix":"p/","encrypts":true}`, "invalid", "spec.settings.encrypts"},
		{"false on an encrypting store", enc, `{"remote.prefix":"p/","encrypts":false}`, "invalid", "spec.settings.encrypts"},
		{"null on a plain store", plain, `{"remote.prefix":"p/","encrypts":null}`, "invalid", "encrypts"},
	} {
		before := s.written(t)
		refusedAs(t, tc.name, createNS(s, t, tc.store, tc.settings), http.StatusBadRequest, tc.code, tc.field)
		if after := s.written(t); after != before {
			t.Errorf("%s: the refused create wrote:\n got %s\nwant %s", tc.name, after, before)
		}
	}

	for _, tc := range []struct{ store, prefix, enc string }{{plain, "p/", "false"}, {enc, "e/", "true"}} {
		ns := s.apiNamespace(t, tc.store, `{"remote.prefix":"`+tc.prefix+`","encrypts":`+tc.enc+`}`)
		if row, _ := s.settingRow(t, namespaceAt(idOf(t, ns)), "encrypts"); row != tc.enc {
			t.Errorf("the created namespace's encrypts %s, want %s", row, tc.enc)
		}
		path := "/api/v1/namespaces/" + ns + "/settings/encrypts"
		tag := s.do(t, http.MethodGet, path, "").header.Get("ETag")
		flip := map[string]string{"true": "false", "false": "true"}[tc.enc]
		refusedAs(t, "encrypts changed to "+flip, s.do(t, http.MethodPut, path, `{"spec":{"value":`+flip+`}}`, "If-Match", tag),
			http.StatusConflict, "bound_setting", "encrypts")
		refusedAs(t, "encrypts removed", s.do(t, http.MethodDelete, path, "", "If-Match", tag, "Idempotency-Key", "delete-"+ns),
			http.StatusBadRequest, "required", "encrypts")
		if row, _ := s.settingRow(t, namespaceAt(idOf(t, ns)), "encrypts"); row != tc.enc {
			t.Errorf("encrypts after the refused change and removal %s, want %s", row, tc.enc)
		}
	}
}

// RFC 5 §8.2's test that a namespace's encrypts is fixed at its creation
// (§3.2, §7), through the API and the chains the store's settings build,
// with the content wiring's lookup over the namespace's bound encrypts:
// removing aes-gcm from a store holding a namespace, or adding it to a plain
// one, is refused; replacing it by another cipher is accepted and the older
// bodies decode through the new chain; a body without the encrypt stage
// planted in the encrypting namespace is ErrMalformed; and compression added
// to the plain store is accepted, the older bodies decoding.
func TestNamespaceEncryptsHoldsAcrossChainChanges(t *testing.T) {
	s := remoteServe(t, entity.RoleOperator)
	plainSt := s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials))
	encSt := s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials+`,"remote.transforms":[{"name":"aes-gcm"}]`))
	plainNS := entity.NamespaceID(idOf(t, s.apiNamespace(t, plainSt, `{"remote.prefix":"p/","encrypts":false}`)))
	encNS := entity.NamespaceID(idOf(t, s.apiNamespace(t, encSt, `{"remote.prefix":"e/","encrypts":true}`)))

	lookup := content.NewEncrypts(s.store, sim.NewTestClock(time.Unix(0, 0)), nil)
	for _, st := range []string{plainSt, encSt} {
		if err := lookup.FillStore(t.Context(), idOf(t, st)); err != nil {
			t.Fatalf("fill the store's namespaces: %v", err)
		}
	}
	// The lookup holds each namespace's stored answer, so the planted body's
	// refusal below is the encrypting namespace's own, not the answer given
	// to a namespace no fill reached.
	for ns, want := range map[entity.NamespaceID]bool{plainNS: false, encNS: true} {
		if v, ok := lookup.Known(ns); !ok || v != want {
			t.Fatalf("the lookup's answer for namespace %s after its store's fill: %v (filled %v), want %v (filled)", ns, v, ok, want)
		}
	}
	mem := keystest.NewMemory()
	mem.Give(encNS, keys.KindDataKey, "d1", bytes.Repeat([]byte{7}, 32))
	data := bytes.Repeat([]byte("held across the chain's change "), 64)

	encBody, encCensus := encode(t, storeChain(t, s, encSt, mem, lookup.Lookup), encNS, data)
	plainBody, plainCensus := encode(t, storeChain(t, s, plainSt, mem, lookup.Lookup), plainNS, data)

	for _, tc := range []struct{ name, store, list string }{
		{"aes-gcm removed", encSt, `[]`},
		{"aes-gcm added", plainSt, `[{"name":"aes-gcm"}]`},
	} {
		refusedAs(t, tc.name, s.patch(t, tc.store, `"remote.transforms":`+tc.list), http.StatusConflict, "bound_setting", "remote.transforms")
	}

	if r := s.patch(t, encSt, `"remote.transforms":[{"name":"other-cipher"}]`); r.status != http.StatusOK {
		t.Fatalf("aes-gcm replaced by another cipher: answered %d %s, want 200", r.status, r.body)
	}
	if out, err := storeChain(t, s, encSt, mem, lookup.Lookup).Decode(t.Context(), encNS, nil, sha256.Sum256(data), encBody, len(data), encCensus); err != nil || !bytes.Equal(out, data) {
		t.Errorf("an aes-gcm body through the replaced chain: %d bytes, %v; want the data", len(out), err)
	}

	// The plain body is planted in the encrypting namespace: its chain, which
	// still decodes every registered transform, finds no encrypt stage.
	if out, err := storeChain(t, s, encSt, mem, lookup.Lookup).Decode(t.Context(), encNS, nil, sha256.Sum256(data), plainBody, len(data), plainCensus); !errors.Is(err, transform.ErrMalformed) {
		t.Errorf("a body without the encrypt stage in an encrypting namespace: %d bytes, %v; want %v", len(out), err, transform.ErrMalformed)
	}

	if r := s.patch(t, plainSt, `"remote.transforms":[{"name":"zstd"}]`); r.status != http.StatusOK {
		t.Fatalf("compression added to a store holding a namespace: answered %d %s, want 200", r.status, r.body)
	}
	if out, err := storeChain(t, s, plainSt, mem, lookup.Lookup).Decode(t.Context(), plainNS, nil, sha256.Sum256(data), plainBody, len(data), plainCensus); err != nil || !bytes.Equal(out, data) {
		t.Errorf("a body written before compression, through the compressing chain: %d bytes, %v; want the data", len(out), err)
	}
}

// A node that hands in no Encrypting answers a namespace's create 503
// unavailable, writing nothing, rather than creating it unchecked.
func TestNamespaceCreateWithoutEncryptingIsUnavailable(t *testing.T) {
	k := &content.Keys{}
	s := serve(t, as(entity.RoleOperator, false), func(d *api.Deps) {
		d.Settings = settings.Table(content.Sections(k))
		d.Sealer = storeSealer(t, d)
		d.Encrypting = nil
	})
	k.Records = s.db.KeyRecords()
	st := s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials))
	before := s.written(t)
	refusedAs(t, "a create with no Encrypting", createNS(s, t, st, `{"remote.prefix":"p/","encrypts":false}`),
		http.StatusServiceUnavailable, "unavailable", "")
	if after := s.written(t); after != before {
		t.Errorf("the refused create wrote:\n got %s\nwant %s", after, before)
	}
}
