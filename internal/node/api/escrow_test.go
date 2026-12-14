package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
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
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	keyprov "github.com/cubbit/dittofs/pkg/transform/keys/provider"
)

// escrowServe serves the API as role over the node's own remote sections
// and its Keys, which open the stores' key files under keyPass, each of edit
// then changing the Deps.
func escrowServe(t *testing.T, role entity.APIRole, edit ...func(*api.Deps)) (*served, *content.Keys) {
	t.Helper()
	k := &content.Keys{Passphrase: keyPass}
	s := serve(t, as(role, false), append([]func(*api.Deps){func(d *api.Deps) {
		d.Settings = settings.Table(content.Sections(k))
		d.Sealer = storeSealer(t, d)
		d.Keys = k
	}}, edit...)...)
	k.Records, k.Settings = s.db.KeyRecords(), s.db.ControlPlane()
	return s, k
}

// escrowStore creates a store whose master key is a fresh key file, and
// returns the store's ID, the file's path and its bytes, the copy an
// operator would hand back.
func escrowStore(t *testing.T, s *served) (string, string, []byte) {
	t.Helper()
	path, _ := writeKeyFile(t, t.TempDir(), "master.key", keyPass)
	st := s.createStore(t, storeBody(`"remote.materials":{"key_file":"`+path+`"}`))
	return st, path, readFile(t, path)
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// verifyEscrow posts copy to the store's verify-escrow.
func verifyEscrow(t *testing.T, s *served, st string, copy []byte) reply {
	t.Helper()
	return s.do(t, http.MethodPost, "/api/v1/stores/"+st+":verify-escrow", `{"copy":"`+base64.StdEncoding.EncodeToString(copy)+`"}`)
}

// passKeys is verify-escrow's answer r as each pass's master key ID mapped
// to the key it names, and whether the current key is escrowed.
func passKeys(t *testing.T, r reply) (map[string]string, bool) {
	t.Helper()
	var got apiv1.EscrowPasses
	if err := json.Unmarshal(r.body, &got); err != nil {
		t.Fatalf("verify-escrow's answer %s does not decode: %v", r.body, err)
	}
	m := map[string]string{}
	for _, p := range got.Escrowed {
		m[p.MasterKeyID] = p.Key
	}
	return m, got.CurrentEscrowed
}

// escrowGate is what the escrow gate of a provider built now, from the
// store's committed section as content decodes it, answers an encrypting
// namespace's key creation: nil once a pass for the current key is
// committed, keys.ErrNotEscrowed before.
func escrowGate(t *testing.T, s *served, k *content.Keys, st string) error {
	t.Helper()
	cfg, _, err := k.ProviderConfig(t.Context(), idOf(t, st))
	if err != nil {
		t.Fatalf("the store's provider config: %v", err)
	}
	bucket := memory.New(time.Now, remote.ChecksumNone)
	p, err := keyprov.New(t.Context(), cfg,
		keyprov.Deps{Records: s.db.KeyRecords(), Rand: rand.Reader, Store: idOf(t, st),
			KeysObjects: func(context.Context, entity.NamespaceID) (keyprov.ControlStore, error) { return bucket, nil }})
	if err != nil {
		t.Fatalf("a provider over the committed setting: %v", err)
	}
	return p.CreateKeys(t.Context(), entity.NewNamespaceID(), true)
}

// A passed check is committed to remote.escrowed once and opens the gate of
// a provider built from the committed setting afterwards, its audit record
// naming the master key's ID and fingerprint; a second pass of the same copy
// writes nothing, and the section still takes the row the check wrote.
func TestVerifyEscrowPassOpensTheGateFromTheCommit(t *testing.T) {
	s, k := escrowServe(t, entity.RoleAdmin)
	st, _, copy := escrowStore(t, s)
	if err := escrowGate(t, s, k, st); !errors.Is(err, keys.ErrNotEscrowed) {
		t.Fatalf("the gate before any check: %v, want ErrNotEscrowed", err)
	}

	r := verifyEscrow(t, s, st, copy)
	if r.status != http.StatusOK {
		t.Fatalf("verify-escrow with the key file's copy: answered %d %s, want 200", r.status, r.body)
	}
	id, err := keyfile.MasterKeyID(copy)
	if err != nil {
		t.Fatal(err)
	}
	var got apiv1.EscrowPasses
	if err := json.Unmarshal(r.body, &got); err != nil || len(got.Escrowed) != 1 || got.Escrowed[0].MasterKeyID != id || len(got.Escrowed[0].Fingerprint) != 64 {
		t.Fatalf("verify-escrow's answer %s (%v), want one pass naming master key %s with a 64-digit fingerprint", r.body, err, id)
	}
	if m, cur := passKeys(t, r); m[id] != apiv1.EscrowKeyCurrent || !cur {
		t.Errorf("verify-escrow's answer %s: pass key %q, current_escrowed %v; want %q and true", r.body, m[id], cur, apiv1.EscrowKeyCurrent)
	}
	if err := escrowGate(t, s, k, st); err != nil {
		t.Errorf("the gate of a provider built after the commit: %v, want open", err)
	}
	var audited bool
	for _, a := range s.audits(t) {
		if strings.Contains(string(a.Change), id) && strings.Contains(string(a.Change), got.Escrowed[0].Fingerprint) {
			audited = true
		}
	}
	if !audited {
		t.Errorf("no audit record names the pass's master key %s and fingerprint %s", id, got.Escrowed[0].Fingerprint)
	}

	first, _ := s.settingRow(t, storeAt(idOf(t, st)), "remote.escrowed")
	if r := verifyEscrow(t, s, st, copy); r.status != http.StatusOK {
		t.Fatalf("a second verify-escrow: answered %d %s, want 200", r.status, r.body)
	}
	if row, _ := s.settingRow(t, storeAt(idOf(t, st)), "remote.escrowed"); row != first || strings.Count(row, id) != 1 {
		t.Errorf("remote.escrowed after a second pass of the same copy %s, want it as the first left it, %s", row, first)
	}

	if r := s.patch(t, st, `"remote.require":[]`); r.status != http.StatusOK {
		t.Errorf("a store patch after the pass: answered %d %s, want 200, the section taking the row", r.status, r.body)
	}
}

// failOnce fails the armed write's commit after its function ran, as a
// store whose commit fails would, then lets every later write through.
type failOnce struct {
	metadata.ControlPlane
	armed bool
}

func (f *failOnce) Write(ctx context.Context, meta entity.WriteMeta, fn func(entity.ControlPlaneTx) error) error {
	if !f.armed {
		return f.ControlPlane.Write(ctx, meta, fn)
	}
	f.armed = false
	return f.ControlPlane.Write(ctx, meta, func(tx entity.ControlPlaneTx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return errors.New("the commit failed")
	})
}

// A pass whose transaction fails opens no gate: the check itself records
// nothing, so a provider built afterwards keeps its gate shut and the store
// holds no pass.
func TestVerifyEscrowFailedCommitKeepsTheGateShut(t *testing.T) {
	fault := &failOnce{}
	s, k := escrowServe(t, entity.RoleAdmin, func(d *api.Deps) {
		fault.ControlPlane = d.Store.(metadata.ControlPlane)
		d.Store = fault
	})
	st, _, copy := escrowStore(t, s)
	fault.armed = true
	if r := verifyEscrow(t, s, st, copy); r.status == http.StatusOK {
		t.Fatalf("verify-escrow whose commit failed: answered 200, want a failure")
	}
	if fault.armed {
		t.Fatalf("the failing commit was never reached")
	}
	if _, ok := s.settingRow(t, storeAt(idOf(t, st)), "remote.escrowed"); ok {
		t.Errorf("a pass whose commit failed left remote.escrowed")
	}
	if err := escrowGate(t, s, k, st); !errors.Is(err, keys.ErrNotEscrowed) {
		t.Errorf("the gate after a failed commit: %v, want ErrNotEscrowed", err)
	}
}

// rotateFirst commits a rotation's swap of remote.materials, in a write of
// its own, just before the armed write runs, as a rotation committing
// between verify-escrow's check and its write would.
type rotateFirst struct {
	metadata.ControlPlane
	armed bool
	store [16]byte
	swap  string
}

func (r *rotateFirst) Write(ctx context.Context, meta entity.WriteMeta, fn func(entity.ControlPlaneTx) error) error {
	if r.armed {
		r.armed = false
		if err := r.ControlPlane.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
			old, _, err := tx.Setting(storeAt(r.store), "remote.materials")
			if err != nil {
				return err
			}
			_, err = tx.PutSetting(entity.Setting{Scope: storeAt(r.store), Key: "remote.materials", Value: []byte(r.swap)}, old.Generation)
			return err
		}); err != nil {
			return err
		}
	}
	return r.ControlPlane.Write(ctx, meta, fn)
}

// A rotation that commits between the check and its write refuses the write
// 409 record_changed, retryable, writing nothing, so a 200 always names a
// key of the row the commit leaves; and a copy of the key the rotation
// retired, which the store still holds, passes and is recorded, but opens no
// gate of the new key.
func TestVerifyEscrowHeldKeysAndRace(t *testing.T) {
	race := &rotateFirst{}
	s, k := escrowServe(t, entity.RoleAdmin, func(d *api.Deps) {
		race.ControlPlane = d.Store.(metadata.ControlPlane)
		d.Store = race
	})
	st, a, copyA := escrowStore(t, s)
	b, _ := writeKeyFile(t, t.TempDir(), "next.key", keyPass)
	swap := `{"key_file":"` + b + `","retired_files":["` + a + `"]}`

	race.armed, race.store, race.swap = true, idOf(t, st), swap
	r := verifyEscrow(t, s, st, copyA)
	if race.armed {
		t.Fatalf("the racing rotation never ran")
	}
	if p := r.problem(t); r.status != http.StatusConflict || p.Code != "record_changed" || !p.Retryable {
		t.Errorf("a check a rotation raced: answered %d %s, want 409 record_changed, retryable", r.status, r.body)
	}
	if _, ok := s.settingRow(t, storeAt(idOf(t, st)), "remote.escrowed"); ok {
		t.Errorf("a check a rotation raced wrote remote.escrowed")
	}

	idA, err := keyfile.MasterKeyID(copyA)
	if err != nil {
		t.Fatal(err)
	}
	if r := verifyEscrow(t, s, st, copyA); r.status != http.StatusOK {
		t.Errorf("the retired key's copy: answered %d %s, want 200", r.status, r.body)
	} else if m, cur := passKeys(t, r); m[idA] != apiv1.EscrowKeyRetired || cur {
		t.Errorf("the retired key's pass answered %s: key %q, current_escrowed %v; want %q and false", r.body, m[idA], cur, apiv1.EscrowKeyRetired)
	}
	if row, ok := s.settingRow(t, storeAt(idOf(t, st)), "remote.escrowed"); !ok || !strings.Contains(row, idA) {
		t.Errorf("remote.escrowed after the retired key's pass %q, want a pass of %s", row, idA)
	}
	if err := escrowGate(t, s, k, st); !errors.Is(err, keys.ErrNotEscrowed) {
		t.Errorf("the new key's gate after the retired copy: %v, want ErrNotEscrowed", err)
	}
	copyB := readFile(t, b)
	idB, err := keyfile.MasterKeyID(copyB)
	if err != nil {
		t.Fatal(err)
	}
	if r := verifyEscrow(t, s, st, copyB); r.status != http.StatusOK {
		t.Errorf("the current key's copy after the rotation: answered %d %s, want 200", r.status, r.body)
	} else if m, cur := passKeys(t, r); m[idB] != apiv1.EscrowKeyCurrent || m[idA] != apiv1.EscrowKeyRetired || !cur {
		t.Errorf("the current key's pass answered %s: want B %s %q, A %s %q, current_escrowed true", r.body, idB, apiv1.EscrowKeyCurrent, idA, apiv1.EscrowKeyRetired)
	}
}

// The next key file, added to retired_files, passes its escrow check
// before the rotation that makes it current, and its pass is recorded, as
// the swap requires, the answer naming it a retired_files key and the
// current key unescrowed; once the file leaves retired_files, the answer
// names its pass a key not held.
func TestVerifyEscrowNextKeyBeforeRotation(t *testing.T) {
	s, _ := escrowServe(t, entity.RoleAdmin)
	st, _, copyA := escrowStore(t, s)
	b, _ := writeKeyFile(t, t.TempDir(), "next.key", keyPass)
	if r := s.patch(t, st, `"remote.materials":{"retired_files":["`+b+`"]}`); r.status != http.StatusOK {
		t.Fatalf("adding the next key file as retired: answered %d %s, want 200", r.status, r.body)
	}
	copyB := readFile(t, b)
	id, err := keyfile.MasterKeyID(copyB)
	if err != nil {
		t.Fatal(err)
	}
	if r := verifyEscrow(t, s, st, copyB); r.status != http.StatusOK {
		t.Errorf("verify-escrow of the next key file's copy before the swap: answered %d %s, want 200", r.status, r.body)
	} else if m, cur := passKeys(t, r); m[id] != apiv1.EscrowKeyRetired || cur {
		t.Errorf("the next key's pass answered %s: key %q, current_escrowed %v; want %q and false, the current key unescrowed", r.body, m[id], cur, apiv1.EscrowKeyRetired)
	}
	if row, ok := s.settingRow(t, storeAt(idOf(t, st)), "remote.escrowed"); !ok || !strings.Contains(row, id) {
		t.Errorf("remote.escrowed %q, want a pass of the next master key %s, which the swap needs", row, id)
	}

	// Once the file leaves retired_files, its pass names a key not held.
	if r := s.patch(t, st, `"remote.materials":{"retired_files":[]}`); r.status != http.StatusOK {
		t.Fatalf("removing the next key file: answered %d %s, want 200", r.status, r.body)
	}
	idA, err := keyfile.MasterKeyID(copyA)
	if err != nil {
		t.Fatal(err)
	}
	if r := verifyEscrow(t, s, st, copyA); r.status != http.StatusOK {
		t.Errorf("verify-escrow of the key file's copy: answered %d %s, want 200", r.status, r.body)
	} else if m, cur := passKeys(t, r); m[id] != apiv1.EscrowKeyNotHeld || m[idA] != apiv1.EscrowKeyCurrent || !cur {
		t.Errorf("answered %s: want %s %q, %s %q, current_escrowed true", r.body, id, apiv1.EscrowKeyNotHeld, idA, apiv1.EscrowKeyCurrent)
	}
}

// A copy of a key file the store does not hold is refused 409 not_escrowed
// and writes nothing; so is a body with no copy, 400, and a store that does not exist,
// 404.
func TestVerifyEscrowRefusals(t *testing.T) {
	s, _ := escrowServe(t, entity.RoleAdmin)
	st, _, copy := escrowStore(t, s)
	other, _ := writeKeyFile(t, t.TempDir(), "other.key", keyPass)
	before := s.written(t, storeAt(idOf(t, st)))
	path := "/api/v1/stores/" + st + ":verify-escrow"
	refusedAs(t, "another key file's copy", verifyEscrow(t, s, st, readFile(t, other)), http.StatusConflict, "not_escrowed", "")
	refusedAs(t, "no copy", s.do(t, http.MethodPost, path, `{}`), http.StatusBadRequest, "invalid", "copy")
	refusedAs(t, "a store that does not exist", verifyEscrow(t, s, uuid.NewString(), copy), http.StatusNotFound, "not_found", "")
	if after := s.written(t, storeAt(idOf(t, st))); after != before {
		t.Errorf("a refused check wrote:\n got %s\nwant %s", after, before)
	}
}

// A key file the node cannot use is refused by why: one it cannot read now
// 503 material_unavailable, retryable; one that is corrupt, opens under
// another passphrase or holds a storage key, and a store whose master key
// no key file holds, 400 invalid naming remote.materials.key_file; a node
// with no passphrase 500; and a node reaching no provider 503 unavailable.
// None writes anything.
func TestVerifyEscrowRefusedByCause(t *testing.T) {
	dir := t.TempDir()
	garbage := filepath.Join(dir, "garbage.key")
	if err := os.WriteFile(garbage, []byte("not a key file"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherPass, _ := writeKeyFile(t, dir, "other-pass.key", "another passphrase")
	storage, storageID := writeKeyFile(t, dir, "storage.key", keyPass)
	const kmip = `{"kmip":{"endpoint":"kms:5696","key":"master","client_cert":"/c","server_ca":"/ca"}}`
	for _, tc := range []struct {
		name      string
		materials string
		edit      func(*content.Keys, *api.Deps)
		status    int
		code      apiv1.Code
		field     string
		retryable bool
	}{
		{"a key file that cannot be read", `{"key_file":"` + filepath.Join(dir, "gone.key") + `"}`, nil, http.StatusServiceUnavailable, "material_unavailable", "", true},
		{"a corrupt key file", `{"key_file":"` + garbage + `"}`, nil, http.StatusBadRequest, "invalid", "remote.materials.key_file", false},
		{"a key file under another passphrase", `{"key_file":"` + otherPass + `"}`, nil, http.StatusBadRequest, "invalid", "remote.materials.key_file", false},
		{"a key file holding the storage key", `{"key_file":"` + storage + `"}`, func(k *content.Keys, _ *api.Deps) {
			k.StorageKeys = []keyprov.StorageKey{{ID: uuid.UUID(storageID).String()}}
		}, http.StatusBadRequest, "invalid", "remote.materials.key_file", false},
		{"a key service", kmip, nil, http.StatusBadRequest, "invalid", "remote.materials.key_file", false},
		{"a key service with a timeout", `{"kmip":{"endpoint":"kms:5696","key":"master","client_cert":"/c","server_ca":"/ca","timeout":"5s"}}`, nil,
			http.StatusBadRequest, "invalid", "remote.materials.key_file", false},
		{"no remote.materials", "", nil, http.StatusBadRequest, "invalid", "remote.materials.key_file", false},
		{"no passphrase", `{"key_file":"` + storage + `"}`, func(k *content.Keys, _ *api.Deps) { k.Passphrase = "" },
			http.StatusBadRequest, "invalid", "remote.materials.key_file", false},
		{"no material provider", `{"key_file":"` + storage + `"}`, func(_ *content.Keys, d *api.Deps) { d.Keys = nil },
			http.StatusServiceUnavailable, "unavailable", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := escrowServe(t, entity.RoleAdmin, func(d *api.Deps) {
				if tc.edit != nil {
					tc.edit(d.Keys.(*content.Keys), d)
				}
			})
			materials := tc.materials
			if materials == "" {
				materials = `{"key_file":"` + storage + `"}`
			}
			st := s.createStore(t, storeBody(`"remote.materials":`+materials))
			if tc.materials == "" {
				if err := s.store.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
					row, _, err := tx.Setting(storeAt(idOf(t, st)), "remote.materials")
					if err != nil {
						return err
					}
					return tx.DeleteSetting(storeAt(idOf(t, st)), "remote.materials", row.Generation)
				}); err != nil {
					t.Fatalf("remove remote.materials: %v", err)
				}
			}
			before := s.written(t, storeAt(idOf(t, st)))
			r := verifyEscrow(t, s, st, readFile(t, storage))
			if p := r.problem(t); r.status != tc.status || p.Code != tc.code || p.Field != tc.field || p.Retryable != tc.retryable {
				t.Errorf("answered %d %s, want %d %q naming %q, retryable %v", r.status, r.body, tc.status, tc.code, tc.field, tc.retryable)
			}
			if after := s.written(t, storeAt(idOf(t, st))); after != before {
				t.Errorf("a refused check wrote:\n got %s\nwant %s", after, before)
			}
		})
	}
}

// A retired file the node cannot use is refused 400 invalid naming the
// file that failed, never the key file, which opens: one the provider fails
// to open under the passphrase under remote.materials, as the provider's
// error is not told apart by member, and a corrupt one under
// remote.materials.retired_files.
func TestVerifyEscrowNamesTheRetiredFileThatFails(t *testing.T) {
	dir := t.TempDir()
	garbage := filepath.Join(dir, "garbage.key")
	if err := os.WriteFile(garbage, []byte("not a key file"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherPass, _ := writeKeyFile(t, dir, "other-pass.key", "another passphrase")
	for _, tc := range []struct {
		name, retired, field string
	}{
		{"a retired file under another passphrase", otherPass, "remote.materials"},
		{"a corrupt retired file", garbage, "remote.materials.retired_files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := escrowServe(t, entity.RoleAdmin)
			st, a, copyA := escrowStore(t, s)
			if err := s.store.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
				row, _, err := tx.Setting(storeAt(idOf(t, st)), "remote.materials")
				if err != nil {
					return err
				}
				v := `{"key_file":"` + a + `","retired_files":["` + tc.retired + `"]}`
				_, err = tx.PutSetting(entity.Setting{Scope: storeAt(idOf(t, st)), Key: "remote.materials", Value: []byte(v)}, row.Generation)
				return err
			}); err != nil {
				t.Fatalf("hold %s as retired: %v", tc.retired, err)
			}
			r := verifyEscrow(t, s, st, copyA)
			p := r.problem(t)
			if r.status != http.StatusBadRequest || p.Code != "invalid" || p.Field != tc.field {
				t.Errorf("answered %d %s, want 400 invalid naming %q", r.status, r.body, tc.field)
			}
			if !strings.Contains(p.Detail, tc.retired) || strings.Contains(p.Detail, a) {
				t.Errorf("detail %q, want it naming the retired file %s and not the key file %s", p.Detail, tc.retired, a)
			}
		})
	}
}

// verify-escrow is admin's: an operator, who may create the store, is
// refused 403 and writes nothing.
func TestVerifyEscrowIsAdmins(t *testing.T) {
	op, _ := escrowServe(t, entity.RoleOperator)
	ost, _, ocopy := escrowStore(t, op)
	refusedAs(t, "an operator's check", verifyEscrow(t, op, ost, ocopy), http.StatusForbidden, "forbidden", "")
	if _, ok := op.settingRow(t, storeAt(idOf(t, ost)), "remote.escrowed"); ok {
		t.Errorf("an operator's refused check wrote remote.escrowed")
	}
}

// No byte of the master key, the passphrase or the copy, raw, hex or
// base64, reaches the log, an audit record, an answer or the check's own
// error, over a pass, a refused copy, a key file that cannot be read now
// and one under another passphrase.
func TestVerifyEscrowKeepsTheKeyOut(t *testing.T) {
	s, k := escrowServe(t, entity.RoleAdmin)
	st, _, copy := escrowStore(t, s)
	_, key, err := keyfile.Open(copy, keyPass)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	other, _ := writeKeyFile(t, dir, "other.key", keyPass)
	otherCopy := readFile(t, other)
	gone := s.createStore(t, storeBody(`"remote.materials":{"key_file":"`+filepath.Join(dir, "gone.key")+`"}`))
	wrongPath, _ := writeKeyFile(t, dir, "wrong.key", "another passphrase")
	wrong := s.createStore(t, storeBody(`"remote.materials":{"key_file":"`+wrongPath+`"}`))

	var seen [][]byte
	for _, c := range []struct {
		store string
		copy  []byte
	}{{st, copy}, {st, otherCopy}, {st, copy}, {gone, copy}, {wrong, copy}} {
		seen = append(seen, verifyEscrow(t, s, c.store, c.copy).body)
		if _, _, _, err := k.VerifyEscrow(t.Context(), idOf(t, c.store), c.copy); err != nil {
			seen = append(seen, []byte(err.Error()))
		}
	}
	if len(seen) < 8 {
		t.Fatalf("collected %d outputs, want the answers and the three refusals' errors", len(seen))
	}
	seen = append(seen, []byte(s.log.String()))
	for _, a := range s.audits(t) {
		b, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, b, a.Change)
	}

	planted := map[string][]byte{"the passphrase": []byte(keyPass)}
	encoded := map[string][]byte{"the master key": key, "the copy": copy, "the other copy": otherCopy}
	// A copy is PEM: an output holding part of it holds one of its body's
	// lines, or the body it decodes to. A line under 16 characters, the
	// last one's tail, could match an output by chance, and is left out.
	for name, c := range map[string][]byte{"the copy": copy, "the other copy": otherCopy} {
		block, _ := pem.Decode(c)
		if block == nil {
			t.Fatalf("%s is not PEM", name)
		}
		encoded[name+"'s body"] = block.Bytes
		for i, line := range bytes.Split(c, []byte("\n")) {
			if len(line) >= 16 && !bytes.HasPrefix(line, []byte("-----")) {
				planted[fmt.Sprintf("%s's line %d", name, i+1)] = line
			}
		}
	}
	for name, v := range encoded {
		planted[name] = v
		planted[name+" in hex"] = []byte(hex.EncodeToString(v))
		planted[name+" in base64"] = []byte(base64.StdEncoding.EncodeToString(v))
		planted[name+" in raw base64"] = []byte(base64.RawStdEncoding.EncodeToString(v))
	}
	for i, b := range seen {
		for name, v := range planted {
			if bytes.Contains(b, v) {
				t.Errorf("output %d holds %s: %.200s", i, name, b)
			}
		}
	}
}
