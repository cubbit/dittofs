package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// escrowEntry is one passed escrow check as remote.escrowed holds it: the
// master key's ID, and its fingerprint and proof in hex, the shape the remote
// section decodes.
type escrowEntry struct {
	MasterKeyID string `json:"master_key_id"`
	Fingerprint string `json:"fingerprint"`
	Proof       string `json:"proof"`
}

// escrowsIn is the passes remote.escrowed holds at scope, read tracked
// through tx, with the row's generation, zero when there is none.
func escrowsIn(tx entity.ControlPlaneTx, scope entity.SettingScope) ([]escrowEntry, uint64, error) {
	row, ok, err := tx.Setting(scope, storeEscrowed)
	if err != nil || !ok {
		return nil, 0, err
	}
	var out []escrowEntry
	if err := json.Unmarshal(row.Value, &out); err != nil {
		return nil, 0, fmt.Errorf("api: the stored %s does not decode: %w", storeEscrowed, err)
	}
	return out, row.Generation, nil
}

// escrowDoc is the store's passes as verify-escrow answers them, each by its
// master key's ID and fingerprint, never its proof.
func escrowDoc(passes []escrowEntry) apiv1.VerifyEscrow {
	var doc apiv1.VerifyEscrow
	for _, e := range passes {
		doc.Escrowed = append(doc.Escrowed, apiv1.EscrowPass{MasterKeyID: e.MasterKeyID, Fingerprint: e.Fingerprint})
	}
	return doc
}

// escrows is what the write adapter knows of a store's escrow passes: the
// passes, by master key ID and fingerprint, which its audit record names,
// tagged by the store's endpoint setting as the store is. The copy a request
// carries is a secret, which the record never holds.
var escrows = writing[apiv1.VerifyEscrow]{
	kind: entity.ResourceRemoteStore, raises: true,
	secret: func(p string) bool { return p == "copy" },
	read: func(tx entity.ControlPlaneTx, id [16]byte, _ string) (apiv1.VerifyEscrow, uint64, bool, error) {
		s, ok, err := tx.Setting(storeScope(id), storeEndpoint)
		if err != nil || !ok {
			return apiv1.VerifyEscrow{}, 0, false, err
		}
		passes, _, err := escrowsIn(tx, storeScope(id))
		return escrowDoc(passes), s.Generation, true, err
	},
}

// escrowPass is verify-escrow's pre-write step's result: the pass the check
// made.
type escrowPass struct {
	id          string
	fingerprint [32]byte
	proof       [32]byte
}

// checkEscrow is POST /stores/{id}:verify-escrow's pre-write step: the copy
// the body carries checked by the store's material provider, cleared once
// read. A body stating escrowed, or no copy, is 400, a store with no
// endpoint 404, and a copy that is not the store's key file 409
// not_escrowed, each before anything is written.
func checkEscrow(ctx context.Context, rq request[apiv1.VerifyEscrow]) (escrowPass, error) {
	defer clear(rq.Body.Copy)
	switch {
	case rq.Body.Escrowed != nil:
		return escrowPass{}, &fieldError{field: "escrowed", detail: "answered by the check, never stated"}
	case len(rq.Body.Copy) == 0:
		return escrowPass{}, &fieldError{field: "copy", detail: "required: the off-host copy of the store's key file, base64"}
	case rq.d.Keys == nil:
		return escrowPass{}, &refusal{code: apiv1.CodeUnavailable, detail: "the node reaches no material provider"}
	}
	if _, ok, err := rq.d.Store.Setting(ctx, storeScope(rq.ID), storeEndpoint); err != nil || !ok {
		if err == nil {
			err = errNotFound
		}
		return escrowPass{}, err
	}
	id, fp, proof, err := rq.d.Keys.VerifyEscrow(ctx, rq.ID, rq.Body.Copy)
	return escrowPass{id: id, fingerprint: fp, proof: proof}, err
}

// recordEscrow is POST /stores/{id}:verify-escrow: the pass the step made
// appended to remote.escrowed with a raw put, once: a pass the row already
// holds writes nothing. Its answer is the store's passes.
//
// decision: the pass is written with tx.PutSetting, which no section's check
// judges, since the remote section refuses every other write that changes
// remote.escrowed: verify-escrow is the row's one writer, so no operator can
// type a pass the provider never made, and a provider opens its gate only
// from the committed row. Withdraw it if RFC 16 gains a record of its own for
// the pass.
func recordEscrow(_ context.Context, rq request[apiv1.VerifyEscrow], in escrowPass, tx entity.ControlPlaneTx) (apiv1.VerifyEscrow, [16]byte, error) {
	scope := storeScope(rq.ID)
	if _, ok, err := tx.Setting(scope, storeEndpoint); err != nil || !ok {
		if err == nil {
			err = errNotFound
		}
		return apiv1.VerifyEscrow{}, rq.ID, err
	}
	passes, gen, err := escrowsIn(tx, scope)
	if err != nil {
		return apiv1.VerifyEscrow{}, rq.ID, err
	}
	e := escrowEntry{MasterKeyID: in.id, Fingerprint: hex.EncodeToString(in.fingerprint[:]), Proof: hex.EncodeToString(in.proof[:])}
	if !slices.Contains(passes, e) {
		passes = append(passes, e)
		v, err := json.Marshal(passes)
		if err != nil {
			return apiv1.VerifyEscrow{}, rq.ID, err
		}
		if _, err := tx.PutSetting(entity.Setting{Scope: scope, Key: storeEscrowed, Value: v}, gen); err != nil {
			return apiv1.VerifyEscrow{}, rq.ID, err
		}
	}
	return escrowDoc(passes), rq.ID, nil
}
