package api

import (
	"context"
	"net/http"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// markReader reads, tracked in a write's transaction, the provisioning mark
// on the record a write row's path names by its {id} and {sub}: zero for a
// record no provisioning file declares, and for one that does not exist.
type markReader func(tx entity.ControlPlaneTx, id [16]byte, sub string) (entity.Managed, error)

// managedOf is m as a resource's body carries it, nil for a record no
// provisioning file declares.
func managedOf(m entity.Managed) *apiv1.Managed {
	if m.IsZero() {
		return nil
	}
	return &apiv1.Managed{Source: m.Source, Revision: m.Revision}
}

// writesSpec reports whether a write of rt's changes what a provisioning
// file declares of the record its path names: a PUT, a PATCH or a DELETE,
// or a POST action that changes the spec. A create names no record yet.
//
// decision: every other action passes on a managed record, because an
// action writes what the system records, such as a share's state through
// :quiesce, or a create-only field it is the allowed way to change. Among
// them is :set-password: a password is not a field a provisioning file
// declares, so a provisioned user is created with none and an administrator
// sets it. Withdraw the password's pass if a provisioning file may name a
// password by reference.
func writesSpec(rt *route) bool {
	return !rt.creates() && (rt.method != http.MethodPost || rt.serve.changesSpec)
}

// refuseManaged refuses, 409 managed naming its source, a write of rt's to
// the record read finds a provisioning mark on, read tracked in tx. A
// provisioning file declares a record's whole spec, a field it leaves out
// taking its default, so every spec write of a managed record is refused,
// one that would leave the spec as it is among them.
func refuseManaged(rt *route, read markReader, tx entity.ControlPlaneTx, id [16]byte, sub string) error {
	if read == nil || !writesSpec(rt) {
		return nil
	}
	m, err := read(tx, id, sub)
	if err != nil {
		return err
	}
	return managedRefusal(m)
}

// managedRefusal is 409 managed naming m's source, nil for a record no
// provisioning file declares.
func managedRefusal(m entity.Managed) error {
	if m.IsZero() {
		return nil
	}
	return &refusal{code: apiv1.CodeManaged, detail: "the record is declared by the provisioning source " + m.Source + ": change it there and reload", names: []string{m.Source}}
}

// precheckManaged is refuseManaged in a transaction of its own, run before
// a write's pre-write step, so a managed record's refusal answers ahead of
// a step that seals a secret or reaches a remote store, and ahead of a
// step's own refusal. A record hidden from the caller is left to the
// write's own transaction, which answers it 404. The write's transaction
// checks again, tracked, since a record may be marked between the two.
func (s *Server) precheckManaged(ctx context.Context, rt *route, read markReader, hidden func(context.Context, entity.ControlPlaneTx, [16]byte) (bool, error), id [16]byte, sub string) error {
	if read == nil || !writesSpec(rt) {
		return nil
	}
	return s.d.Store.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if hidden != nil {
			if hide, err := hidden(ctx, tx, id); err != nil || hide {
				return nil
			}
		}
		return refuseManaged(rt, read, tx, id, sub)
	})
}

// declaresNothing is the mark reader of a row whose write reaches no field
// a provisioning file declares: a share's export policy, which after the
// share's create is the export-policy resource's alone, written through the
// API, as a provisioning file declares it only in the share's create.
func declaresNothing(entity.ControlPlaneTx, [16]byte, string) (entity.Managed, error) {
	return entity.Managed{}, nil
}

// storeMark is a remote store's mark. A store has no record of its own, so
// a provisioning apply marks every setting at its scope, and the endpoint,
// which every store holds, carries the store's.
func storeMark(tx entity.ControlPlaneTx, id [16]byte, _ string) (entity.Managed, error) {
	s, _, err := tx.Setting(storeScope(id), storeEndpoint)
	return s.Managed, err
}
