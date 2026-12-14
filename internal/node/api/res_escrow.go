package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/settings"
)

// escrowedIn is the store's passes as verify-escrow answers and audits
// them, each by its master key's ID and fingerprint, read tracked through
// tx. The row's encoding is the remote section's; the API reads only these
// two members of it, and never its proofs.
func escrowedIn(tx entity.ControlPlaneTx, id [16]byte) (apiv1.EscrowPasses, error) {
	doc := apiv1.EscrowPasses{Escrowed: []apiv1.EscrowPass{}}
	row, ok, err := tx.Setting(storeScope(id), storeEscrowed)
	if err != nil || !ok {
		return doc, err
	}
	if err := json.Unmarshal(row.Value, &doc.Escrowed); err != nil {
		return doc, fmt.Errorf("api: the stored %s does not decode: %w", storeEscrowed, err)
	}
	return doc, nil
}

// escrows is what the write adapter knows of a store's escrow check: the
// store, tagged by its endpoint setting as the store is, and its passes,
// which its audit record names by master key ID and fingerprint. The copy a
// request carries reaches no record: the route is keyless, so its body is
// cleared on every path out.
var escrows = writing[apiv1.VerifyEscrow]{
	kind: entity.ResourceRemoteStore, raises: true, managed: storeMark,
	read: func(tx entity.ControlPlaneTx, id [16]byte, _ string) (apiv1.VerifyEscrow, uint64, bool, error) {
		s, ok, err := tx.Setting(storeScope(id), storeEndpoint)
		return apiv1.VerifyEscrow{}, s.Generation, ok, err
	},
	audited: func(tx entity.ControlPlaneTx, id [16]byte) (any, error) {
		doc, err := escrowedIn(tx, id)
		return doc.Escrowed, err
	},
}

// escrowCheck is verify-escrow's pre-write step's result: the
// remote.materials row the check judged, the pass it made, encoded, and the
// master key IDs of the files that row holds, the key file's first.
type escrowCheck struct {
	materials, pass []byte
	held            []string
}

// checkEscrow is POST /stores/{id}:verify-escrow's pre-write step: the copy
// the body carries checked by the store's material provider, cleared once
// read. No copy is 400, a store with no endpoint 404, a copy of no key file
// the store holds 409 not_escrowed, and a key file the node
// cannot use for good 400 naming it, each before anything is written.
func checkEscrow(ctx context.Context, rq request[apiv1.VerifyEscrow]) (escrowCheck, error) {
	defer clear(rq.Body.Copy)
	switch {
	case len(rq.Body.Copy) == 0:
		return escrowCheck{}, &fieldError{field: "copy", detail: "required: the off-host copy of the store's key file, base64"}
	case rq.d.Keys == nil:
		return escrowCheck{}, &refusal{code: apiv1.CodeUnavailable, detail: "the node reaches no material provider"}
	}
	if _, ok, err := rq.d.Store.Setting(ctx, storeScope(rq.ID), storeEndpoint); err != nil || !ok {
		if err == nil {
			err = errNotFound
		}
		return escrowCheck{}, err
	}
	materials, pass, held, err := rq.d.Keys.VerifyEscrow(ctx, rq.ID, rq.Body.Copy)
	if err != nil {
		return escrowCheck{}, materialsRefusal(err)
	}
	return escrowCheck{materials, pass, held}, nil
}

// materialsRefusal answers a key file the node cannot use for good,
// settings.ErrInvalid from the material provider, as a refusal naming the
// member of remote.materials holding it, the key file when it names none,
// with its text; any other error is returned as it is.
func materialsRefusal(err error) error {
	if !errors.Is(err, settings.ErrInvalid) {
		return err
	}
	field := storeMaterials + ".key_file"
	var named interface{ Field() string }
	if errors.As(err, &named) {
		field = strings.TrimSuffix(storeMaterials+"."+named.Field(), ".")
	}
	return &componentError{field: field, detail: err.Error(), err: err}
}

// recordEscrow is POST /stores/{id}:verify-escrow: the pass the step made
// added to remote.escrowed with a raw put, once, while remote.materials,
// read tracked, still holds the row the check judged: a rotation committed
// since is refused 409 record_changed, retryable, so a 200 always names a
// pass of a master key the store holds as the commit leaves it. Its answer is the store's passes, each naming which of the store's
// key files holds its master key, and whether the key file's is among them.
//
// decision: the pass is written with tx.PutSetting, which no section's check
// judges, since the remote section refuses every other write that changes
// remote.escrowed: verify-escrow is the row's one writer, so no operator can
// type a pass the provider never made, and a provider opens its gate only
// from the committed row. Withdraw it if RFC 16 gains a record of its own for
// the pass.
func recordEscrow(_ context.Context, rq request[apiv1.VerifyEscrow], in escrowCheck, tx entity.ControlPlaneTx) (apiv1.EscrowPasses, [16]byte, error) {
	scope := storeScope(rq.ID)
	if _, ok, err := tx.Setting(scope, storeEndpoint); err != nil || !ok {
		if err == nil {
			err = errNotFound
		}
		return apiv1.EscrowPasses{}, rq.ID, err
	}
	m, _, err := tx.Setting(scope, storeMaterials)
	if err != nil {
		return apiv1.EscrowPasses{}, rq.ID, err
	}
	if !bytes.Equal(m.Value, in.materials) {
		return apiv1.EscrowPasses{}, rq.ID, fmt.Errorf("api: %s changed since the escrow check: %w", storeMaterials, entity.ErrRecordChanged)
	}
	row, ok, err := tx.Setting(scope, storeEscrowed)
	if err != nil {
		return apiv1.EscrowPasses{}, rq.ID, err
	}
	var old []byte
	if ok {
		old = row.Value
	}
	v, err := rq.d.Keys.AppendEscrow(old, in.pass)
	if err != nil {
		return apiv1.EscrowPasses{}, rq.ID, err
	}
	if !bytes.Equal(v, old) {
		if _, err := tx.PutSetting(entity.Setting{Scope: scope, Key: storeEscrowed, Value: v, Managed: row.Managed}, row.Generation); err != nil {
			return apiv1.EscrowPasses{}, rq.ID, err
		}
	}
	doc, err := escrowedIn(tx, rq.ID)
	if err != nil {
		return doc, rq.ID, err
	}
	for i, p := range doc.Escrowed {
		switch at := slices.Index(in.held, p.MasterKeyID); {
		case at == 0:
			doc.Escrowed[i].Key = apiv1.EscrowKeyCurrent
			doc.CurrentEscrowed = true
		case at > 0:
			doc.Escrowed[i].Key = apiv1.EscrowKeyRetired
		default:
			doc.Escrowed[i].Key = apiv1.EscrowKeyNotHeld
		}
	}
	return doc, rq.ID, nil
}
