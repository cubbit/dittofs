package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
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
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return st, path, raw
}

// verifyEscrow posts copy to the store's verify-escrow.
func verifyEscrow(t *testing.T, s *served, st string, copy []byte) reply {
	t.Helper()
	return s.do(t, http.MethodPost, "/api/v1/stores/"+st+":verify-escrow", `{"copy":"`+base64.StdEncoding.EncodeToString(copy)+`"}`)
}

// escrowGate is what the escrow gate of a provider built now, over the store's
// key file and the passes its committed remote.escrowed holds, answers an
// encrypting namespace's key creation: nil once a pass for the key is
// committed, keys.ErrNotEscrowed before.
func escrowGate(t *testing.T, s *served, st, keyFile string) error {
	t.Helper()
	id := idOf(t, st)
	var passes []keyprov.Escrow
	if row, ok := s.settingRow(t, storeAt(id), "remote.escrowed"); ok {
		var entries []struct {
			MasterKeyID string `json:"master_key_id"`
			Fingerprint string `json:"fingerprint"`
			Proof       string `json:"proof"`
		}
		if err := json.Unmarshal([]byte(row), &entries); err != nil {
			t.Fatalf("remote.escrowed %s: %v", row, err)
		}
		for _, e := range entries {
			p := keyprov.Escrow{MasterKeyID: e.MasterKeyID}
			fp, err1 := hex.Decode(p.Fingerprint[:], []byte(e.Fingerprint))
			proof, err2 := hex.Decode(p.Proof[:], []byte(e.Proof))
			if err := errors.Join(err1, err2); err != nil || fp != 32 || proof != 32 {
				t.Fatalf("remote.escrowed %s: a pass that is not 32 bytes of hex twice (%v)", row, err)
			}
			passes = append(passes, p)
		}
	}
	bucket := memory.New(time.Now, remote.ChecksumNone)
	p, err := keyprov.New(t.Context(), keyprov.Config{KeyFile: keyFile, Passphrase: keyPass, Escrowed: passes},
		keyprov.Deps{Records: s.db.KeyRecords(), Rand: rand.Reader, Store: id,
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
	s, _ := escrowServe(t, entity.RoleAdmin)
	st, keyFile, copy := escrowStore(t, s)
	if err := escrowGate(t, s, st, keyFile); !errors.Is(err, keys.ErrNotEscrowed) {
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
	var got apiv1.VerifyEscrow
	if err := json.Unmarshal(r.body, &got); err != nil || len(got.Escrowed) != 1 || got.Escrowed[0].MasterKeyID != id || len(got.Escrowed[0].Fingerprint) != 64 || got.Copy != nil {
		t.Fatalf("verify-escrow's answer %s (%v), want one pass naming master key %s with a 64-digit fingerprint and no copy", r.body, err, id)
	}
	if err := escrowGate(t, s, st, keyFile); err != nil {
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
	s, _ := escrowServe(t, entity.RoleAdmin, func(d *api.Deps) {
		fault.ControlPlane = d.Store.(metadata.ControlPlane)
		d.Store = fault
	})
	st, keyFile, copy := escrowStore(t, s)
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
	if err := escrowGate(t, s, st, keyFile); !errors.Is(err, keys.ErrNotEscrowed) {
		t.Errorf("the gate after a failed commit: %v, want ErrNotEscrowed", err)
	}
}

// A copy of another key file is refused 409 not_escrowed and writes
// nothing; so is a body with no copy, 400, one stating the passes, 400, and
// a store that does not exist, 404.
func TestVerifyEscrowRefusals(t *testing.T) {
	s, _ := escrowServe(t, entity.RoleAdmin)
	st, _, copy := escrowStore(t, s)
	other, _ := writeKeyFile(t, t.TempDir(), "other.key", keyPass)
	otherCopy, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}
	before := s.written(t, storeAt(idOf(t, st)))
	path := "/api/v1/stores/" + st + ":verify-escrow"
	refusedAs(t, "another key file's copy", verifyEscrow(t, s, st, otherCopy), http.StatusConflict, "not_escrowed", "")
	refusedAs(t, "no copy", s.do(t, http.MethodPost, path, `{}`), http.StatusBadRequest, "invalid", "copy")
	refusedAs(t, "the passes stated", s.do(t, http.MethodPost, path, `{"copy":"AA==","escrowed":[{"master_key_id":"x","fingerprint":"00"}]}`),
		http.StatusBadRequest, "invalid", "escrowed")
	refusedAs(t, "a store that does not exist", verifyEscrow(t, s, uuid.NewString(), copy), http.StatusNotFound, "not_found", "")
	if after := s.written(t, storeAt(idOf(t, st))); after != before {
		t.Errorf("a refused check wrote:\n got %s\nwant %s", after, before)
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
// error, over a pass and a refused copy.
func TestVerifyEscrowKeepsTheKeyOut(t *testing.T) {
	s, k := escrowServe(t, entity.RoleAdmin)
	st, _, copy := escrowStore(t, s)
	_, key, err := keyfile.Open(copy, keyPass)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := writeKeyFile(t, t.TempDir(), "other.key", keyPass)
	otherCopy, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}

	var seen [][]byte
	for _, c := range [][]byte{copy, otherCopy, copy} {
		seen = append(seen, verifyEscrow(t, s, st, c).body)
	}
	_, _, _, cerr := k.VerifyEscrow(t.Context(), idOf(t, st), otherCopy)
	if !errors.Is(cerr, keys.ErrNotEscrowed) {
		t.Fatalf("Keys.VerifyEscrow of another file's copy: %v, want ErrNotEscrowed", cerr)
	}
	seen = append(seen, []byte(cerr.Error()), []byte(s.log.String()))
	for _, a := range s.audits(t) {
		b, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, b, a.Change)
	}

	planted := map[string][]byte{"the passphrase": []byte(keyPass)}
	for name, v := range map[string][]byte{"the master key": key, "the copy": copy, "the other copy": otherCopy} {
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
