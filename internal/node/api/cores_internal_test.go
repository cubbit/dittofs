package api

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/sim"
)

// errCommit is the fault the test's store fails the audit record's write
// with, the last write of a Write's transaction, after every core has run.
var errCommit = errors.New("the commit is faulted")

// A share's write core and a grant's, run in one Write, commit together or
// not at all: with the Write failing after both have run, at its audit
// record, neither the share nor its grant is readable; the same Write
// unfaulted commits both. Catches a core that commits any part of its write
// outside the transaction it is handed.
func TestCoresCommitInTheirCallersTransaction(t *testing.T) {
	db, err := badgerkv.Open(badgerkv.Options{NodeID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f := kvtest.NewFaultKV(db)
	if err := metadata.Init(t.Context(), f, uuid.New()); err != nil {
		t.Fatal(err)
	}
	st, err := metadata.Open(t.Context(), f)
	if err != nil {
		t.Fatal(err)
	}
	cp := st.ControlPlane()

	// A share is created in a namespace, which lives on a remote store, and
	// its grant names a user.
	store, ns, user := entity.NewShareID(), entity.NewNamespaceID(), entity.NewUser()
	if err := cp.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if _, err := tx.PutSetting(entity.Setting{Scope: storeScope(store), Key: storeEndpoint, Value: []byte(`"https://s3.example"`)}, 0); err != nil {
			return err
		}
		if _, err := tx.PutNamespace(entity.Namespace{ID: ns, Store: store}, 0); err != nil {
			return err
		}
		_, err := tx.PutUser(entity.User{Principal: user, Name: "eli"}, 0, entity.Alloc{})
		return err
	}); err != nil {
		t.Fatalf("set up the store, namespace and user: %v", err)
	}

	both := func() (entity.ShareID, error) {
		var id entity.ShareID
		audit := entity.AuditRecord{Target: entity.ResourceRef{Kind: entity.ResourceShare}, Outcome: []byte("applied")}
		err := cp.Write(t.Context(), entity.WriteMeta{Audit: &audit}, func(tx entity.ControlPlaneTx) error {
			_, wrote, err := createShare(t.Context(), tx, writeIn[apiv1.NewShare, struct{}]{Body: apiv1.NewShare{
				Spec:         apiv1.ShareSpec{Name: "photos", Path: "/photos", Namespace: idString(ns)},
				ExportPolicy: apiv1.ExportPolicySpec{Flavors: []string{"sys"}, Clients: []apiv1.ClientRule{}},
			}})
			if err != nil {
				t.Errorf("the share's core: %v, want it written", err)
				return err
			}
			id = entity.ShareID(wrote)
			if _, _, err := putGrant(t.Context(), tx, writeIn[grantDoc, struct{}]{ID: wrote, Sub: idString(user.ID), Body: grantDoc{Spec: apiv1.GrantSpec{Access: "read"}}}); err != nil {
				t.Errorf("the grant's core: %v, want it written", err)
				return err
			}
			return nil
		})
		return id, err
	}
	// found reports whether the share and the grant are each readable.
	found := func(id entity.ShareID) (share, grant bool) {
		t.Helper()
		if err := cp.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) (err error) {
			if _, share, err = tx.Share(id); err != nil {
				return err
			}
			_, grant, err = tx.Grant(id, user)
			return err
		}); err != nil {
			t.Fatalf("read the share and the grant: %v", err)
		}
		return share, grant
	}

	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpSet, Key: "AU‖*", Count: 1, Action: sim.FaultAction{Err: errCommit}})
	if err != nil {
		t.Fatal(err)
	}
	f.SetFault(sched)
	id, err := both()
	if !errors.Is(err, errCommit) {
		t.Fatalf("the Write with its commit faulted: %v, want %v", err, errCommit)
	}
	if share, grant := found(id); share || grant {
		t.Errorf("after the faulted Write: share found %v, grant found %v, want neither", share, grant)
	}

	f.SetFault(nil)
	if id, err = both(); err != nil {
		t.Fatalf("the Write unfaulted: %v, want it committed", err)
	}
	if share, grant := found(id); !share || !grant {
		t.Errorf("after the Write: share found %v, grant found %v, want both", share, grant)
	}
}
