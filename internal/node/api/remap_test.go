package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/internal/node/api/auth"
	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/sim"
)

const (
	remapPath     = "/api/v1/installation:remap-ids"
	idSourcePath  = "/api/v1/settings/" + pid.IDSourceSetting
	dirRealmKey   = "identity.directory.realm"
	dirRealmPath  = "/api/v1/settings/" + dirRealmKey
	remapMaxTurns = 1000 // far past the turns a walk of an empty installation takes
)

// remapServed is an API over an on-disk store, identity's settings
// sections judging its settings, and an identity server driving its
// remaps, the caller's role read from role at each request.
type remapServed struct {
	*served
	ids *identity.Server
}

// remapSettings is the identity section the remap tests apply.
var remapSettings = identity.Settings{IDRange: entity.DefaultIDRange, NetBIOSName: "DITTOFS", IDSource: pid.DefaultIDSource()}

func serveRemap(t *testing.T, role *atomic.Uint32) *remapServed {
	t.Helper()
	disk := newOnDisk(t)
	ids, err := identity.New(identity.Deps{Store: disk.st, ControlPlane: disk.cp,
		Clock: sim.NewTestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))})
	if err != nil {
		t.Fatal(err)
	}
	if err := ids.Apply(identity.State{Settings: remapSettings}); err != nil {
		t.Fatal(err)
	}
	s := serve(t, func(r *http.Request) (auth.Caller, error) { return as(entity.APIRole(role.Load()), false)(r) },
		disk.use, func(d *api.Deps) {
			d.Joins = &heldJoins{next: ids}
			d.Settings = settings.Table{identity.Section(), identity.DirectorySection()}
		})
	t.Cleanup(func() { _ = ids.Stop(context.Background()) })
	return &remapServed{served: s, ids: ids}
}

// tagOf is the ETag of the installation's setting key, "" for no row.
func (s *remapServed) tagOf(t *testing.T, key string) string {
	t.Helper()
	for st, err := range s.store.Settings(t.Context(), installation) {
		if err != nil {
			t.Fatal(err)
		}
		if st.Key == key {
			return strconv.Quote(strconv.FormatUint(st.Generation, 10))
		}
	}
	return ""
}

// started is the operation r, a 202, started, read from the store by its
// Location.
func (s *remapServed) started(t *testing.T, what string, r reply) entity.Operation {
	t.Helper()
	loc := r.header.Get("Location")
	if r.status != http.StatusAccepted || !strings.HasPrefix(loc, "/api/v1/operations/") {
		t.Fatalf("%s: answered %d %s with Location %q, want 202 naming the operation", what, r.status, r.body, loc)
	}
	id, err := uuid.Parse(strings.TrimPrefix(loc, "/api/v1/operations/"))
	if err != nil {
		t.Fatal(err)
	}
	op, ok, err := s.store.Operation(t.Context(), entity.OperationID(id))
	if err != nil || !ok {
		t.Fatalf("%s: operation %s: %v (found %v)", what, id, err, ok)
	}
	return op
}

// finish applies the directory record the store holds, as the node's
// reconcile would, drives op through identity's step to its end, as the
// runner would, records it succeeded with its result, and returns the
// report.
func (s *remapServed) finish(t *testing.T, op entity.Operation) apiv1.RemapIDsReport {
	t.Helper()
	rec := directory.Record{Schema: directory.SchemaAD}
	for st, err := range s.store.Settings(t.Context(), installation) {
		if err != nil {
			t.Fatal(err)
		}
		switch st.Key {
		case "identity.directory.address":
			_ = json.Unmarshal(st.Value, &rec.Address)
		case dirRealmKey:
			_ = json.Unmarshal(st.Value, &rec.Realm)
		}
	}
	if err := s.ids.Apply(identity.State{Settings: remapSettings, Directory: &rec}); err != nil {
		t.Fatal(err)
	}
	for range remapMaxTurns {
		res, err := s.ids.RemapIDsStep(t.Context(), op)
		if err != nil {
			t.Fatalf("remap step: %v", err)
		}
		if !res.Done {
			op.Step = res.Next
			continue
		}
		op.State, op.Result = entity.OpSucceeded, res.Result
		if _, err := s.store.PutOperation(t.Context(), op, op.Generation); err != nil {
			t.Fatalf("record the remap succeeded: %v", err)
		}
		var r apiv1.RemapIDsReport
		if err := json.Unmarshal(res.Result, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	t.Fatalf("the remap did not end within %d turns", remapMaxTurns)
	return apiv1.RemapIDsReport{}
}

// RFC 18 §10's "remap-ids", its route half: a viewer and an operator are
// refused 403; a run with no If-Match is refused 428, starting nothing; the dry run answers 202 naming its operation, whose result
// holds the identity.id_source ETag it read; while only a dry run runs, a put
// and a delete of identity.id_source and of the directory record are
// accepted; a run naming an ETag from before a change of identity.id_source
// is refused 412, and one naming the current ETag answers 202; while it runs,
// each of those writes is refused 409 operation_running naming it, the
// setting left as it was. Catches
// a non-admin rewriting uids, a run applying settings its dry run did not
// show, and the source or directory changed under a running remap.
func TestRemapIDsRoute(t *testing.T) {
	var role atomic.Uint32
	s := serveRemap(t, &role)
	for _, r := range []entity.APIRole{entity.RoleViewer, entity.RoleOperator} {
		role.Store(uint32(r))
		if got := s.do(t, http.MethodPost, remapPath+"?check=true", "", "Idempotency-Key", "remap-"+r.String()); got.status != http.StatusForbidden {
			t.Errorf("a dry run started by a %s: answered %d %s, want 403", r, got.status, got.body)
		}
	}
	role.Store(uint32(entity.RoleAdmin))
	for _, tc := range []struct{ name, query, field string }{
		{"a check that is no boolean", "?check=maybe", "check"},
		{"after with no check", "?after=user:00000000-0000-0000-0000-000000000001", "after"},
		{"after naming no principal", "?check=true&after=bob", "after"},
	} {
		if r := s.do(t, http.MethodPost, remapPath+tc.query, "", "Idempotency-Key", tc.name); r.status != http.StatusBadRequest || r.problem(t).Field != tc.field {
			t.Errorf("remap-ids with %s: answered %d %s, want 400 naming %s", tc.name, r.status, r.body, tc.field)
		}
	}
	if r := s.do(t, http.MethodPost, remapPath, "", "Idempotency-Key", "blind"); r.status != http.StatusPreconditionRequired || r.problem(t).Code != apiv1.CodePreconditionRequired {
		t.Errorf("a run with no If-Match: answered %d %s, want 428 precondition_required", r.status, r.body)
	}
	if ops := s.operations(t); len(ops) != 0 {
		t.Fatalf("operations after the refusals: %+v, want none", ops)
	}
	src, err := json.Marshal(pid.DefaultIDSource())
	if err != nil {
		t.Fatal(err)
	}
	s.putSetting(t, installation, pid.IDSourceSetting, string(src))
	s.putSetting(t, installation, "identity.directory.address", `"ldaps://dc.example.com"`)
	read := s.tagOf(t, pid.IDSourceSetting)

	check := s.started(t, "the dry run", s.do(t, http.MethodPost, remapPath+"?check=true", "", "Idempotency-Key", "check"))
	if r := s.finish(t, check); r.ETag != read {
		t.Errorf("the dry run's report names ETag %q, want %q, the identity.id_source it read", r.ETag, read)
	}
	check = s.started(t, "a second dry run", s.do(t, http.MethodPost, remapPath+"?check=true", "", "Idempotency-Key", "check-2"))
	body := `{"spec":{"value":` + string(src) + `}}`
	writes := func(what string, want int) {
		t.Helper()
		if want != http.StatusOK {
			// A refused put leaves no realm for the delete to be judged on.
			s.putSetting(t, installation, dirRealmKey, `"AD.EXAMPLE"`)
		}
		for _, w := range []struct {
			name, method, path, body string
			hdr                      func() []string
		}{
			{"a put of identity.id_source", http.MethodPut, idSourcePath, body,
				func() []string { return []string{"If-Match", s.tagOf(t, pid.IDSourceSetting)} }},
			{"a delete of identity.id_source", http.MethodDelete, idSourcePath, "",
				func() []string {
					return []string{"If-Match", s.tagOf(t, pid.IDSourceSetting), "Idempotency-Key", "d-src-" + what}
				}},
			{"a put of the directory record", http.MethodPut, dirRealmPath, `{"spec":{"value":"AD.CORP"}}`,
				func() []string {
					if tag := s.tagOf(t, dirRealmKey); tag != "" {
						return []string{"If-Match", tag}
					}
					return []string{"If-None-Match", "*"}
				}},
			{"a delete of the directory record", http.MethodDelete, dirRealmPath, "",
				func() []string {
					return []string{"If-Match", s.tagOf(t, dirRealmKey), "Idempotency-Key", "d-dir-" + what}
				}},
		} {
			key := strings.TrimPrefix(w.path, "/api/v1/settings/")
			before := s.tagOf(t, key)
			r := s.do(t, w.method, w.path, w.body, w.hdr()...)
			if after := s.tagOf(t, key); want != http.StatusOK && after != before {
				t.Errorf("%s %s: refused, yet %s's tag moved from %s to %s", w.name, what, key, before, after)
			}
			switch {
			case want == http.StatusOK && r.status != http.StatusOK:
				t.Errorf("%s %s: answered %d %s, want 200", w.name, what, r.status, r.body)
			case want != http.StatusOK && (r.status != want || r.problem(t).Code != apiv1.CodeOperationRunning):
				t.Errorf("%s %s: answered %d %s, want %d operation_running", w.name, what, r.status, r.body, want)
			}
			if w.method == http.MethodDelete && w.path == idSourcePath && s.tagOf(t, pid.IDSourceSetting) == "" {
				s.putSetting(t, installation, pid.IDSourceSetting, string(src)) // the next write has a row to name
			}
		}
	}
	writes("while only a dry run runs", http.StatusOK)
	if r := s.do(t, http.MethodPost, remapPath, "", "If-Match", s.tagOf(t, pid.IDSourceSetting), "Idempotency-Key", "run-under-check"); r.status != http.StatusConflict || r.problem(t).Code != apiv1.CodeOperationRunning {
		t.Errorf("a run while a dry run runs: answered %d %s, want 409 operation_running", r.status, r.body)
	}
	s.finish(t, check)

	if r := s.do(t, http.MethodPost, remapPath, "", "If-Match", read, "Idempotency-Key", "stale"); r.status != http.StatusPreconditionFailed {
		t.Errorf("a run naming the dry run's ETag after identity.id_source changed: answered %d %s, want 412", r.status, r.body)
	}
	run := s.started(t, "the run", s.do(t, http.MethodPost, remapPath, "", "If-Match", s.tagOf(t, pid.IDSourceSetting), "Idempotency-Key", "run"))
	var p apiv1.RemapIDsParams
	if err := json.Unmarshal(run.Params, &p); err != nil || p.Check {
		t.Fatalf("the run's params %s (%v), want no dry run", run.Params, err)
	}
	writes("while the run runs", http.StatusConflict)
	r := s.do(t, http.MethodPut, idSourcePath, body, "If-Match", s.tagOf(t, pid.IDSourceSetting))
	if p := r.problem(t); !slices.Equal(p.Names, []string{uuid.UUID(run.ID).String()}) {
		t.Errorf("the refusal while the run runs: %s, want it naming the run %s", r.body, uuid.UUID(run.ID))
	}
}
