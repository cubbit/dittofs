package api_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	keyprov "github.com/cubbit/dittofs/pkg/transform/keys/provider"
)

// otherCipher is a second transform of the encrypt stage, so a chain can
// replace aes-gcm by another of its stage. Nothing encodes through it here.
type otherCipher struct{}

const otherCipherID transform.ID = 0x8f01

func (otherCipher) ID() transform.ID                             { return otherCipherID }
func (otherCipher) Version() uint8                               { return 1 }
func (otherCipher) Stage() transform.Stage                       { return transform.StageEncrypt }
func (otherCipher) Kinds() []string                              { return nil }
func (otherCipher) MaxEncodedLen(n int, _ []keys.MaterialID) int { return n }
func (otherCipher) LengthOf(n int, _ []keys.MaterialID) (int, bool) {
	return n, true
}
func (otherCipher) LengthKey() []byte { return nil }
func (otherCipher) Encode(_ context.Context, _ entity.NamespaceID, _ []keys.MaterialID, _ []byte, _ [32]byte, plain []byte) (transform.Encoded, error) {
	return transform.Encoded{Body: plain}, nil
}
func (otherCipher) Decode(_ context.Context, _ entity.NamespaceID, _ []byte, _ [32]byte, body []byte, _ int, _ keys.Provider) ([]byte, error) {
	return body, nil
}

func init() {
	chain.Register(otherCipherID, "other-cipher", func(context.Context, map[string]any, keys.Provider) (transform.Transform, error) {
		return otherCipher{}, nil
	})
}

// testCredential is a credential value the node's check accepts, base64.
const testCredential = "eyJhY2Nlc3Nfa2V5X2lkIjoiQUtJREZBS0UiLCJzZWNyZXRfYWNjZXNzX2tleSI6InMzLXNlY3JldCJ9"

// keyFileMaterials names a key file at a path no check reads.
const keyFileMaterials = `{"key_file":"/etc/dittofs/master.key"}`

// remoteServe serves the API as role over the node's own remote sections,
// their key-record checks reading the served store.
func remoteServe(t *testing.T, role entity.APIRole) *served {
	t.Helper()
	return remoteServeKeys(t, role, true)
}

// remoteServeKeys is remoteServe, the checks' key records left unset unless
// records, as on a node that has not opened its metadata store.
func remoteServeKeys(t *testing.T, role entity.APIRole, records bool) *served {
	t.Helper()
	k := &content.Keys{}
	s := serve(t, as(role, false), func(d *api.Deps) {
		d.Settings = settings.Table(content.Sections(k))
		d.Sealer = storeSealer(t, d)
	})
	if records {
		k.Records = s.db.KeyRecords()
	}
	return s
}

// storeBody is a store's create with the endpoint, bucket and credential
// beside extra, a JSON object's members or "".
func storeBody(extra string) string {
	if extra != "" {
		extra = "," + extra
	}
	return `{"spec":{"settings":{"remote.endpoint":"https://s3.example","remote.bucket":"bucket-1"` + extra +
		`},"credential":{"value":"` + testCredential + `"}}}`
}

// patch PATCHes the store's settings, the members of an object, at its
// current tag.
func (s *served) patch(t *testing.T, st, members string) reply {
	t.Helper()
	path := "/api/v1/stores/" + st
	tag := s.do(t, http.MethodGet, path, "").header.Get("ETag")
	return s.do(t, http.MethodPatch, path, `{"spec":{"settings":{`+members+`}}}`, "If-Match", tag)
}

// refusedAs fails unless r is status with code naming field and, in its
// detail, each of names.
func refusedAs(t *testing.T, what string, r reply, status int, code, field string, names ...string) {
	t.Helper()
	if r.status != status {
		t.Errorf("%s: answered %d %s, want %d", what, r.status, r.body, status)
		return
	}
	p := r.problem(t)
	if string(p.Code) != code || p.Field != field {
		t.Errorf("%s: answered code %q naming %q, want %q naming %q", what, p.Code, p.Field, code, field)
	}
	for _, n := range names {
		if !strings.Contains(string(r.body), n) {
			t.Errorf("%s: refusal %s does not name %q", what, r.body, n)
		}
	}
}

// A store's chain and material provider are judged by building the chain
// and by the provider's own shape check, at the store's create: the empty
// chain and an encrypt stage alone are accepted, and each list the chain
// refuses is 400 naming the key at fault, writing nothing.
func TestStoreChainValidatedByBuilding(t *testing.T) {
	s := remoteServe(t, entity.RoleOperator)
	m := `"remote.materials":` + keyFileMaterials + `,`
	for _, tc := range []struct {
		name, settings string
		status         int
		code, field    string
	}{
		{"no transforms", m[:len(m)-1], http.StatusCreated, "", ""},
		{"aes-gcm alone", m + `"remote.transforms":[{"name":"aes-gcm"}]`, http.StatusCreated, "", ""},
		{"compression accepted beside encryption", m + `"remote.transforms":[{"name":"zstd","settings":{"with_encryption":"accept"}},{"name":"aes-gcm"}]`, http.StatusCreated, "", ""},
		{"aes-gcm required", m + `"remote.transforms":[{"name":"aes-gcm"}],"remote.require":["aes-gcm"]`, http.StatusCreated, "", ""},
		{"out of stage order", m + `"remote.transforms":[{"name":"aes-gcm"},{"name":"zstd"}]`, http.StatusBadRequest, "invalid", "remote.transforms"},
		{"two of one stage", m + `"remote.transforms":[{"name":"zstd"},{"name":"lz4"}]`, http.StatusBadRequest, "invalid", "remote.transforms"},
		{"an unregistered name", m + `"remote.transforms":[{"name":"rot13"}]`, http.StatusBadRequest, "invalid", "remote.transforms"},
		{"a misspelt setting", m + `"remote.transforms":[{"name":"zstd","settings":{"levle":3}}]`, http.StatusBadRequest, "invalid", "remote.transforms"},
		{"compression beside encryption", m + `"remote.transforms":[{"name":"zstd"},{"name":"aes-gcm"}]`, http.StatusBadRequest, "invalid", "remote.transforms"},
		{"an unregistered required name", m + `"remote.transforms":[{"name":"aes-gcm"}],"remote.require":["rot13"]`, http.StatusBadRequest, "invalid", "remote.require"},
		{"no material provider", `"remote.region":"us-east-1"`, http.StatusBadRequest, "required", "remote.materials"},
		{"a key file and a key service", `"remote.materials":{"key_file":"/k","kmip":{"endpoint":"kms:5696","key":"k","client_cert":"/c","server_ca":"/ca"}}`, http.StatusBadRequest, "invalid", "remote.materials"},
		{"a key service with no key", `"remote.materials":{"kmip":{"endpoint":"kms:5696","client_cert":"/c","server_ca":"/ca"}}`, http.StatusBadRequest, "invalid", "remote.materials"},
		{"neither", `"remote.materials":{}`, http.StatusBadRequest, "invalid", "remote.materials"},
		{"a stray kmip block beside a key file", `"remote.materials":{"key_file":"/k","kmip":{"key":"k"}}`, http.StatusBadRequest, "invalid", "remote.materials"},
		{"the guide's key service", `"remote.materials":{"kmip":{"endpoint":"kms.example:5696","server_name":"kms.example","key":"dittofs-master",` +
			`"client_cert":"/etc/dittofs/kmip-client.pem","server_ca":"/etc/dittofs/kmip-ca.pem","timeout":"5s"}}`, http.StatusCreated, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := s.written(t)
			r := s.do(t, http.MethodPost, "/api/v1/stores", storeBody(tc.settings))
			if tc.status == http.StatusCreated {
				if r.status != http.StatusCreated {
					t.Fatalf("POST /stores %s: answered %d %s, want 201", tc.settings, r.status, r.body)
				}
				return
			}
			refusedAs(t, "POST /stores "+tc.settings, r, tc.status, tc.code, tc.field)
			if after := s.written(t); after != before {
				t.Errorf("a refused create wrote:\n got %s\nwant %s", after, before)
			}
		})
	}
}

// The master key changes only by rotation: on a store, a changed key file
// or KMIP key name is refused through the PATCH naming the rotation's route,
// while a changed KMIP endpoint, server name or timeout, or a retired file
// added, is accepted, on a store whose key service carries a timeout. The
// generic setting route refuses the key whole, naming the PATCH.
func TestStoreMasterKeyChangesOnlyByRotation(t *testing.T) {
	s := remoteServe(t, entity.RoleAdmin)
	file := s.createStore(t, storeBody(`"remote.materials":{"key_file":"/k/a"}`))
	kmip := s.createStore(t, storeBody(`"remote.materials":{"kmip":{"endpoint":"kms:5696","key":"master","client_cert":"/c","server_ca":"/ca","timeout":"5s"}}`))

	for _, tc := range []struct {
		name, store, materials string
		ok                     bool
	}{
		{"a new key file", file, `{"key_file":"/k/b"}`, false},
		{"a retired file added", file, `{"retired_files":["/k/b"]}`, true},
		{"a new KMIP key", kmip, `{"kmip":{"key":"other"}}`, false},
		{"a key file in a key service's place", kmip, `{"key_file":"/k/a","kmip":null}`, false},
		{"a new KMIP endpoint", kmip, `{"kmip":{"endpoint":"kms2:5696"}}`, true},
		{"a new KMIP server name", kmip, `{"kmip":{"server_name":"kms.example"}}`, true},
		{"a new KMIP timeout", kmip, `{"kmip":{"timeout":"10s"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := s.patch(t, tc.store, `"remote.materials":`+tc.materials)
			if tc.ok {
				if r.status != http.StatusOK {
					t.Errorf("PATCH %s: answered %d %s, want 200", tc.materials, r.status, r.body)
				}
				return
			}
			refusedAs(t, "PATCH "+tc.materials, r, http.StatusBadRequest, "invalid", "remote.materials", "rotate-master-key")
		})
	}

	r := s.do(t, http.MethodPut, "/api/v1/stores/"+file+"/settings/remote.materials", `{"spec":{"value":{"key_file":"/k/b"}}}`, "If-None-Match", "*")
	refusedAs(t, "PUT remote.materials", r, http.StatusBadRequest, "invalid", "remote.materials", "PATCH /api/v1/stores/{id}")
}

// remote.escrowed is written by verify-escrow alone: a PATCH changing it, the
// generic setting route, and a store's create carrying it, even an
// operator's, are each refused naming the key, writing nothing.
func TestStoreEscrowedWrittenByVerifyEscrowAlone(t *testing.T) {
	s := remoteServe(t, entity.RoleOperator)
	st := s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials))
	pass := `[{"master_key_id":"` + uuid.NewString() + `","fingerprint":"` + strings.Repeat("ab", 32) + `","proof":"` + strings.Repeat("cd", 32) + `"}]`

	before := s.written(t, storeAt(idOf(t, st)))
	refusedAs(t, "PATCH remote.escrowed", s.patch(t, st, `"remote.escrowed":`+pass),
		http.StatusBadRequest, "invalid", "remote.escrowed", "verify-escrow")
	refusedAs(t, "PUT remote.escrowed",
		s.do(t, http.MethodPut, "/api/v1/stores/"+st+"/settings/remote.escrowed", `{"spec":{"value":`+pass+`}}`, "If-None-Match", "*"),
		http.StatusBadRequest, "invalid", "remote.escrowed", "verify-escrow")
	bad := `[{"master_key_id":"x","fingerprint":"` + strings.Repeat("ab", 32) + `","proof":"` + strings.Repeat("cd", 32) + `"}]`
	refusedAs(t, "PATCH remote.escrowed naming no UUID", s.patch(t, st, `"remote.escrowed":`+bad),
		http.StatusBadRequest, "invalid", "remote.escrowed")
	if after := s.written(t, storeAt(idOf(t, st))); after != before {
		t.Errorf("a refused escrow write changed the store:\n got %s\nwant %s", after, before)
	}

	before = s.written(t)
	refusedAs(t, "POST /stores with remote.escrowed",
		s.do(t, http.MethodPost, "/api/v1/stores", storeBody(`"remote.materials":`+keyFileMaterials+`,"remote.escrowed":`+pass)),
		http.StatusBadRequest, "invalid", "spec.settings.remote.escrowed")
	if after := s.written(t); after != before {
		t.Errorf("a refused create wrote:\n got %s\nwant %s", after, before)
	}
}

// The encrypt stage is neither added nor removed while a namespace names the
// store, 409 bound_setting, writing nothing; with no namespace both are
// accepted, and replacing aes-gcm by another encrypt-stage transform is
// accepted while one does.
func TestStoreEncryptStageBound(t *testing.T) {
	s := remoteServe(t, entity.RoleOperator)
	plain := s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials))
	enc := s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials+`,"remote.transforms":[{"name":"aes-gcm"}]`))
	free := s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials))

	if r := s.patch(t, free, `"remote.transforms":[{"name":"aes-gcm"}]`); r.status != http.StatusOK {
		t.Errorf("adding aes-gcm with no namespace: answered %d %s, want 200", r.status, r.body)
	}
	if r := s.patch(t, free, `"remote.transforms":[]`); r.status != http.StatusOK {
		t.Errorf("removing aes-gcm with no namespace: answered %d %s, want 200", r.status, r.body)
	}

	for _, st := range []string{plain, enc} {
		if _, err := s.store.PutNamespace(t.Context(), entity.Namespace{ID: entity.NewNamespaceID(), Store: idOf(t, st)}, 0); err != nil {
			t.Fatalf("put a namespace naming %s: %v", st, err)
		}
	}
	for _, tc := range []struct{ name, store, list string }{
		{"aes-gcm added", plain, `[{"name":"aes-gcm"}]`},
		{"aes-gcm removed", enc, `[]`},
		{"aes-gcm replaced by a compressor", enc, `[{"name":"zstd"}]`},
	} {
		before := s.written(t, storeAt(idOf(t, tc.store)))
		refusedAs(t, tc.name, s.patch(t, tc.store, `"remote.transforms":`+tc.list), http.StatusConflict, "bound_setting", "remote.transforms")
		if after := s.written(t, storeAt(idOf(t, tc.store))); after != before {
			t.Errorf("%s: the refused change wrote:\n got %s\nwant %s", tc.name, after, before)
		}
	}
	if r := s.patch(t, enc, `"remote.transforms":[{"name":"other-cipher"}]`); r.status != http.StatusOK {
		t.Errorf("aes-gcm replaced by another cipher: answered %d %s, want 200", r.status, r.body)
	}
}

// A stored transform this binary does not register may be of the encrypt
// stage, so removing it from a store a namespace names is refused as the
// encrypt stage's removal, writing nothing.
func TestStoreUnknownTransformCountsAsEncrypting(t *testing.T) {
	s := remoteServe(t, entity.RoleOperator)
	st := s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials))
	s.putSetting(t, storeAt(idOf(t, st)), "remote.transforms", `[{"name":"a-later-cipher"}]`)
	if _, err := s.store.PutNamespace(t.Context(), entity.Namespace{ID: entity.NewNamespaceID(), Store: idOf(t, st)}, 0); err != nil {
		t.Fatalf("put a namespace naming the store: %v", err)
	}
	before := s.written(t, storeAt(idOf(t, st)))
	refusedAs(t, "removing an unknown transform", s.patch(t, st, `"remote.transforms":[]`),
		http.StatusConflict, "bound_setting", "remote.transforms")
	if after := s.written(t, storeAt(idOf(t, st))); after != before {
		t.Errorf("the refused change wrote:\n got %s\nwant %s", after, before)
	}
}

// Moving a store's key service, its endpoint, server name or server CA,
// takes an admin: an operator's PATCH is 403 naming remote.materials and
// writes nothing, and an admin's is accepted and stored.
func TestStoreKMIPMoveTakesAnAdmin(t *testing.T) {
	const kmip = `"remote.materials":{"kmip":{"endpoint":"kms:5696","key":"master","client_cert":"/c","server_ca":"/ca"}}`
	for _, move := range []string{`{"kmip":{"endpoint":"evil:5696"}}`, `{"kmip":{"server_name":"evil"}}`, `{"kmip":{"server_ca":"/etc/ssl/cert.pem"}}`} {
		t.Run("operator moves "+move, func(t *testing.T) {
			s := remoteServe(t, entity.RoleOperator)
			st := s.createStore(t, storeBody(kmip))
			before := s.written(t, storeAt(idOf(t, st)))
			refusedAs(t, "an operator's move "+move, s.patch(t, st, `"remote.materials":`+move), http.StatusForbidden, "forbidden", "remote.materials")
			if after := s.written(t, storeAt(idOf(t, st))); after != before {
				t.Errorf("an operator's refused move wrote:\n got %s\nwant %s", after, before)
			}
		})
	}
	t.Run("operator changes what moves nothing", func(t *testing.T) {
		s := remoteServe(t, entity.RoleOperator)
		st := s.createStore(t, storeBody(kmip))
		if r := s.patch(t, st, `"remote.materials":{"kmip":{"client_cert":"/c2","timeout":"5s"}}`); r.status != http.StatusOK {
			t.Errorf("an operator's change that moves nothing: answered %d %s, want 200", r.status, r.body)
		}
	})
	t.Run("admin moves", func(t *testing.T) {
		s := remoteServe(t, entity.RoleAdmin)
		st := s.createStore(t, storeBody(kmip))
		if r := s.patch(t, st, `"remote.materials":{"kmip":{"endpoint":"kms2:5696"}}`); r.status != http.StatusOK {
			t.Fatalf("an admin's move: answered %d %s, want 200", r.status, r.body)
		}
		if row, _ := s.settingRow(t, storeAt(idOf(t, st)), "remote.materials"); !strings.Contains(row, `"kms2:5696"`) {
			t.Errorf("remote.materials after an admin's move %s, want the new endpoint", row)
		}
	})
}

// The encrypt stage's check reads whether a namespace names the store
// tracked: a namespace committed between its read and its commit conflicts
// with the change, whose retry sees the namespace and is refused.
func TestStoreEncryptStageRacesANamespaceCreate(t *testing.T) {
	s := remoteServe(t, entity.RoleOperator)
	st := idOf(t, s.createStore(t, storeBody(`"remote.materials":`+keyFileMaterials)))
	tb := settings.Table(content.Sections(nil))
	row := entity.Setting{Scope: storeAt(st), Key: "remote.transforms", Value: []byte(`[{"name":"aes-gcm"}]`),
		Schema: settings.Versions()[entity.FormatSettings].Max}

	tries := 0
	err := s.store.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		tries++
		if err := tb.Check(tx, entity.RoleOperator, settings.Put(row), nil); err != nil {
			return err
		}
		if tries == 1 {
			if _, err := s.store.PutNamespace(t.Context(), entity.Namespace{ID: entity.NewNamespaceID(), Store: st}, 0); err != nil {
				t.Fatalf("put the racing namespace: %v", err)
			}
		}
		old, _, err := tx.Setting(row.Scope, row.Key)
		if err != nil {
			return err
		}
		_, err = tx.PutSetting(row, old.Generation)
		return err
	})
	if tries != 2 {
		t.Errorf("the change ran %d times, want 2: its read of the namespaces is not tracked", tries)
	}
	if !errors.Is(err, settings.ErrBound) || !strings.Contains(err.Error(), "remote.transforms") {
		t.Errorf("the change after the racing namespace: %v, want a bound refusal naming remote.transforms", err)
	}
}

// writeKeyFile writes a fresh key file under dir as name, returning its
// path and its master key ID's 16 bytes.
func writeKeyFile(t *testing.T, dir, name, pass string) (string, [16]byte) {
	t.Helper()
	raw, err := keyfile.Generate(pass, true)
	if err != nil {
		t.Fatalf("generate key file %s: %v", name, err)
	}
	id, err := keyfile.MasterKeyID(raw)
	if err != nil {
		t.Fatalf("key file %s's ID: %v", name, err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, uuid.MustParse(id)
}

// A retired key file leaves the section only when no key record still
// names its master key, judged from the records, never from a running
// provider: with records under A and A retired by a swap to B, A's removal
// is refused naming A on a store whose provider here is not running, and
// accepted once every record is re-wrapped under B, though another store's
// orphan records under a third key, and an orphan record that does not
// decode, remain. A retired path that names no file is added and then
// removed.
func TestStoreRetiredFileLeavesOnlyWhenNothingNeedsIt(t *testing.T) {
	s := remoteServe(t, entity.RoleAdmin)
	const pass = keyPass
	dir := t.TempDir()
	a, _ := writeKeyFile(t, dir, "a.key", pass)
	b, _ := writeKeyFile(t, dir, "b.key", pass)
	st := s.createStore(t, storeBody(`"remote.materials":{"key_file":"`+a+`"}`))
	id := idOf(t, st)

	bucket := memory.New(time.Now, remote.ChecksumNone)
	deps := keyprov.Deps{Records: s.db.KeyRecords(), Rand: rand.Reader, Store: id,
		KeysObjects: func(context.Context, entity.NamespaceID) (keyprov.ControlStore, error) { return bucket, nil }}
	underA, err := keyprov.New(t.Context(), keyprov.Config{KeyFile: a, Passphrase: pass}, deps)
	if err != nil {
		t.Fatalf("a provider over A: %v", err)
	}
	ns := entity.NewNamespaceID()
	if err := underA.CreateKeys(t.Context(), ns, false); err != nil {
		t.Fatalf("create keys under A: %v", err)
	}
	if _, err := s.store.PutNamespace(t.Context(), entity.Namespace{ID: ns, Store: id}, 0); err != nil {
		t.Fatalf("put the namespace: %v", err)
	}

	// The swap a rotation makes, written raw, as rotate-master-key writes it.
	s.putSetting(t, storeAt(id), "remote.materials", `{"key_file":"`+b+`","retired_files":["`+a+`"]}`)

	refusedAs(t, "removing A while a record names it", s.patch(t, st, `"remote.materials":{"retired_files":[]}`),
		http.StatusBadRequest, "invalid", "remote.materials", a)

	underB, err := keyprov.New(t.Context(), keyprov.Config{KeyFile: b, RetiredKeyFiles: []string{a}, Passphrase: pass}, deps)
	if err != nil {
		t.Fatalf("a provider over B: %v", err)
	}
	if err := underB.RotateMasterKey(t.Context()); err != nil {
		t.Fatalf("RotateMasterKey to B: %v", err)
	}

	// Another store's namespace whose create failed holds records under
	// its own master key C, and a namespace with no record holds one that
	// does not decode: neither is a record of this store's to judge.
	c, _ := writeKeyFile(t, dir, "c.key", keyPass)
	underC, err := keyprov.New(t.Context(), keyprov.Config{KeyFile: c, Passphrase: keyPass},
		keyprov.Deps{Records: s.db.KeyRecords(), Rand: rand.Reader, Store: uuid.New(), KeysObjects: deps.KeysObjects})
	if err != nil {
		t.Fatalf("a provider over C: %v", err)
	}
	if err := underC.CreateKeys(t.Context(), entity.NewNamespaceID(), false); err != nil {
		t.Fatalf("create orphan keys under C: %v", err)
	}
	putUndecodable(t, s, entity.NewNamespaceID())
	if r := s.patch(t, st, `"remote.materials":{"retired_files":[]}`); r.status != http.StatusOK {
		t.Errorf("removing A once nothing names it: answered %d %s, want 200", r.status, r.body)
	}

	missing := filepath.Join(dir, "mistyped.key")
	if r := s.patch(t, st, `"remote.materials":{"retired_files":["`+missing+`"]}`); r.status != http.StatusOK {
		t.Errorf("adding a path that names no file: answered %d %s, want 200", r.status, r.body)
	}
	if r := s.patch(t, st, `"remote.materials":{"retired_files":[]}`); r.status != http.StatusOK {
		t.Errorf("removing a path that names no file: answered %d %s, want 200", r.status, r.body)
	}
	var m struct {
		RetiredFiles []string `json:"retired_files"`
	}
	row, _ := s.settingRow(t, storeAt(id), "remote.materials")
	if err := json.Unmarshal([]byte(row), &m); err != nil || len(m.RetiredFiles) != 0 {
		t.Errorf("remote.materials after the removals %s (%v), want no retired file", row, err)
	}
}

// An orphan record stops a removal only when it names the removed file's key:
// a namespace whose create failed may have been the store's, so its records
// under A keep A, though no namespace of the store names it.
func TestStoreRetiredFileStaysForAnOrphanUnderIt(t *testing.T) {
	s := remoteServe(t, entity.RoleAdmin)
	dir := t.TempDir()
	a, _ := writeKeyFile(t, dir, "a.key", keyPass)
	b, _ := writeKeyFile(t, dir, "b.key", keyPass)
	st := s.createStore(t, storeBody(`"remote.materials":{"key_file":"`+b+`"}`))
	id := idOf(t, st)
	s.putSetting(t, storeAt(id), "remote.materials", `{"key_file":"`+b+`","retired_files":["`+a+`"]}`)

	bucket := memory.New(time.Now, remote.ChecksumNone)
	underA, err := keyprov.New(t.Context(), keyprov.Config{KeyFile: a, Passphrase: keyPass},
		keyprov.Deps{Records: s.db.KeyRecords(), Rand: rand.Reader, Store: id,
			KeysObjects: func(context.Context, entity.NamespaceID) (keyprov.ControlStore, error) { return bucket, nil }})
	if err != nil {
		t.Fatalf("a provider over A: %v", err)
	}
	if err := underA.CreateKeys(t.Context(), entity.NewNamespaceID(), false); err != nil {
		t.Fatalf("create orphan keys under A: %v", err)
	}

	refusedAs(t, "removing A while an orphan record names it", s.patch(t, st, `"remote.materials":{"retired_files":[]}`),
		http.StatusBadRequest, "invalid", "remote.materials", a)
}

// keyPass is the passphrase of the key files these tests write.
const keyPass = "retired file test passphrase"

// putUndecodable writes ns a key record the provider's codec does not read.
func putUndecodable(t *testing.T, s *served, ns entity.NamespaceID) {
	t.Helper()
	err := s.db.KeyRecords().Update(t.Context(), ns, func(seq uint64, _ []keyprov.Row) (uint64, []keyprov.Row, error) {
		return seq, []keyprov.Row{{Kind: keys.KindDataKey, ID: "junk", State: "current", Record: []byte{0xff}}}, nil
	})
	if err != nil {
		t.Fatalf("put an undecodable record: %v", err)
	}
}

// A retired file's removal fails closed when the store's needs cannot be
// read: with the key records unopened, with key_file no key file, and with a
// record of the store's own namespace that does not decode. Each is refused
// and leaves remote.materials as it was. Each answers 503
// material_unavailable, retryable, as material the node cannot reach now.
func TestStoreRetiredFileRemovalFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		records bool
		spoil   func(t *testing.T, s *served, store [16]byte, keyFile string)
	}{
		{"key records unopened", false, nil},
		{"key_file is no key file", true, func(t *testing.T, _ *served, _ [16]byte, keyFile string) {
			if err := os.WriteFile(keyFile, []byte("not a key file"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"an own record that does not decode", true, func(t *testing.T, s *served, store [16]byte, _ string) {
			ns := entity.NewNamespaceID()
			if _, err := s.store.PutNamespace(t.Context(), entity.Namespace{ID: ns, Store: store}, 0); err != nil {
				t.Fatalf("put the namespace: %v", err)
			}
			putUndecodable(t, s, ns)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := remoteServeKeys(t, entity.RoleAdmin, tc.records)
			dir := t.TempDir()
			a, _ := writeKeyFile(t, dir, "a.key", keyPass)
			b, _ := writeKeyFile(t, dir, "b.key", keyPass)
			st := s.createStore(t, storeBody(`"remote.materials":{"key_file":"`+a+`","retired_files":["`+b+`"]}`))
			if tc.spoil != nil {
				tc.spoil(t, s, idOf(t, st), a)
			}
			before := s.written(t, storeAt(idOf(t, st)))
			r := s.patch(t, st, `"remote.materials":{"retired_files":[]}`)
			if p := r.problem(t); r.status != http.StatusServiceUnavailable || p.Code != "material_unavailable" || !p.Retryable {
				t.Errorf("removing b: answered %d %s, want 503 material_unavailable, retryable", r.status, r.body)
			}
			if after := s.written(t, storeAt(idOf(t, st))); after != before {
				t.Errorf("a refused removal wrote:\n got %s\nwant %s", after, before)
			}
		})
	}
}
