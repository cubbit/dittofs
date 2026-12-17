package node_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/api/auth"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/sim"
)

// siteFile2 is siteFile at revision 2, declaring a second user, bob.
const siteFile2 = `source: site
revision: 2
settings:
  open_state.lease: 20s
users:
  alice: {}
  bob: {}
`

// reloader is a node over a provisioning file whose API serves every caller
// as one account, its role the one role holds, and whose runner's turns the
// test waits on.
type reloader struct {
	h     *nodetest.Harness
	path  string
	role  atomic.Uint32
	who   entity.Principal
	turns chan struct{}
}

// newReloader builds and starts a reloader over file, its caller an admin.
func newReloader(t *testing.T, file string, opts ...nodetest.Option) *reloader {
	t.Helper()
	r := &reloader{who: entity.Principal{Kind: entity.PrincipalUser, ID: entity.NewPrincipalID()},
		path: filepath.Join(t.TempDir(), "provisioning.yaml")}
	r.role.Store(uint32(entity.RoleAdmin))
	writeProvisioning(t, r.path, file)
	authn := func(*http.Request) (auth.Caller, error) {
		return auth.Caller{Principal: r.who, Name: "carol", Role: entity.APIRole(r.role.Load())}, nil
	}
	// An idempotent write is keyed by the signing key, so the node holds one.
	signing := func(context.Context) ([]byte, error) { return []byte("installation"), nil }
	r.h = nodetest.New(t, append(opts, nodetest.Watch(), nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		cfg.Bootstrap.Provisioning.File = r.path
		return node.NewSigning(authn, signing)(cfg)
	}))...)
	r.start(t)
	return r
}

// start starts the node, each of its runner's turns delivered on r.turns.
func (r *reloader) start(t *testing.T) {
	t.Helper()
	turns := make(chan struct{}, 1)
	r.turns = turns
	r.h.Node().OnRunnerTurn(func(context.Context) {
		select {
		case turns <- struct{}{}:
		default:
		}
	})
	started(t, r.h)
}

// post sends POST path on the node's API with a fresh Idempotency-Key.
func (r *reloader) post(t *testing.T, path string) (int, string) {
	t.Helper()
	addr, _ := r.h.Node().Addrs()
	return writeOf(t, addr, http.MethodPost, path, "", "Idempotency-Key", uuid.NewString())
}

// reloadPath is the reload's path on the node id names.
func reloadPath(id entity.NodeID) string {
	return "/api/v1/nodes/" + uuid.UUID(id).String() + ":reload-provisioning"
}

// reload starts the node's reload, wanting 202 with the operation's body and
// a Location naming it.
func (r *reloader) reload(t *testing.T) apiv1.Operation {
	t.Helper()
	status, body := r.post(t, reloadPath(r.h.NodeID()))
	var op apiv1.Operation
	if status != http.StatusAccepted || json.Unmarshal([]byte(body), &op) != nil {
		t.Fatalf("POST :reload-provisioning as an admin: answered %d %s, want 202 with the operation", status, body)
	}
	want := apiv1.Ref{Kind: "node", ID: uuid.UUID(r.h.NodeID()).String()}
	if op.Kind != apiv1.OpReloadProvisioning || op.Target != want || op.State != apiv1.OpPending {
		t.Fatalf("POST :reload-provisioning: operation %+v, want a pending %s on %+v", op, apiv1.OpReloadProvisioning, want)
	}
	return op
}

// operation is the operation id names, as the API reads it.
func (r *reloader) operation(t *testing.T, id string) apiv1.Operation {
	t.Helper()
	addr, _ := r.h.Node().Addrs()
	var op apiv1.Operation
	getJSON(t, addr, "/api/v1/operations/"+id, &op)
	return op
}

// turn waits for the runner to end a turn, which it signals once its next
// wait is set on the clock, then advances the clock a second, past that
// wait. The bound is a real-time backstop, never the assertion.
func (r *reloader) turn(t *testing.T) {
	t.Helper()
	select {
	case <-r.turns:
	case <-time.After(10 * time.Second):
		t.Fatal("no runner turn within 10 s")
	}
	r.h.Clock().Advance(time.Second)
}

// maxTurns bounds the runner turns a test waits for a condition.
const maxTurns = 40

// until drives the runner turn by turn until done holds.
func (r *reloader) until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for i := 0; !done(); i++ {
		if i == maxTurns {
			t.Fatalf("%s: not reached after %d runner turns", what, maxTurns)
		}
		r.turn(t)
	}
}

// ended drives the runner until the operation id names has ended, and
// returns it.
func (r *reloader) ended(t *testing.T, id string) apiv1.Operation {
	t.Helper()
	var op apiv1.Operation
	r.until(t, "the reload's end", func() bool {
		op = r.operation(t, id)
		return op.State == apiv1.OpSucceeded || op.State == apiv1.OpFailed
	})
	return op
}

// actorAudits is every audit record of the apply whose actor is who.
func actorAudits(t *testing.T, h *nodetest.Harness, who entity.Principal) []entity.AuditRecord {
	t.Helper()
	var out []entity.AuditRecord
	for a, err := range h.Store().ControlPlane().AuditRecords(t.Context(), entity.AuditFilter{Actor: &who}, nil) {
		if err != nil {
			t.Fatalf("read the audit records: %v", err)
		}
		if strings.Contains(string(a.Change), `"provisioning"`) {
			out = append(out, a)
		}
	}
	return out
}

// userExists reports whether the store holds a user of name.
func userExists(t *testing.T, h *nodetest.Harness, name string) bool {
	t.Helper()
	_, found, err := h.Store().ControlPlane().UserNamed(t.Context(), name)
	if err != nil {
		t.Fatalf("read user %s: %v", name, err)
	}
	return found
}

// The reload is an admin's: an operator's is refused 403 and starts
// nothing. An admin's starts a pending operation on the node, answered 202
// with its Location; a second while it runs is refused 409
// operation_running naming it, its cancel 409 not_cancellable, and a reload
// of a node other than this one 404. The runner then applies the changed
// file with the admin as actor and ends the operation succeeded with the
// source, revision and hash it applied, which GET /nodes shows.
func TestReloadAppliesTheFileAsAnOperation(t *testing.T) {
	r := newReloader(t, siteFile)
	writeProvisioning(t, r.path, siteFile2)

	r.role.Store(uint32(entity.RoleOperator))
	if status, body := r.post(t, reloadPath(r.h.NodeID())); status != http.StatusForbidden || problemOf(t, body).Code != apiv1.CodeForbidden {
		t.Errorf("POST :reload-provisioning as an operator: answered %d %s, want 403 forbidden", status, body)
	}
	r.role.Store(uint32(entity.RoleAdmin))
	self := r.h.NodeID()
	if running, found, err := r.h.Store().ControlPlane().RunningOperation(t.Context(), string(apiv1.OpReloadProvisioning),
		entity.ResourceRef{Kind: entity.ResourceNode, ID: self[:]}); err != nil || found {
		t.Fatalf("a reload after the operator's refusal: %+v (%v), want none started", running, err)
	}

	op := r.reload(t)
	status, body := r.post(t, reloadPath(r.h.NodeID()))
	if p := problemOf(t, body); status != http.StatusConflict || p.Code != apiv1.CodeOperationRunning || !slices.Equal(p.Names, []string{op.ID}) {
		t.Errorf("a second reload while one runs: answered %d %s, want 409 operation_running naming %s", status, body, op.ID)
	}
	status, body = r.post(t, "/api/v1/operations/"+op.ID+":cancel")
	if p := problemOf(t, body); status != http.StatusConflict || p.Code != apiv1.CodeNotCancellable {
		t.Errorf("cancel of the reload: answered %d %s, want 409 not_cancellable", status, body)
	}
	if status, body := r.post(t, reloadPath(entity.NodeID(entity.NewShareID()))); status != http.StatusNotFound {
		t.Errorf("a reload of another node: answered %d %s, want 404", status, body)
	}

	ended := r.ended(t, op.ID)
	src := sourceRecord(t, r.h, "site")
	want, _ := json.Marshal(apiv1.Provisioned{Source: "site", Revision: 2, Hash: hex.EncodeToString(src.Hash[:])})
	if ended.State != apiv1.OpSucceeded || string(ended.Result) != string(want) {
		t.Fatalf("the reload's end: %s with result %s (error %+v), want succeeded with %s", ended.State, ended.Result, ended.Error, want)
	}
	if !userExists(t, r.h, "bob") {
		t.Error("user bob after the reload: none, want the file's revision 2 applied")
	}
	r.until(t, "GET /nodes showing revision 2", func() bool {
		got := provisionedOf(t, r.h)
		return got != nil && got.Revision == 2
	})
	recs := actorAudits(t, r.h, r.who)
	if len(recs) == 0 {
		t.Fatal("the reload's audit records: none of the admin's, want one per record written")
	}
	for _, a := range recs {
		var req struct{ Command, Operation, Path string }
		if err := json.Unmarshal(a.Request, &req); err != nil || req.Command != "reload-provisioning" || req.Operation != op.ID || req.Path != r.path {
			t.Errorf("a reload's audit request %s (%v), want reload-provisioning naming operation %s and the path %s", a.Request, err, op.ID, r.path)
		}
	}
}

// A reload of a file the apply refuses ends the operation failed with the
// refusal's problem, its code the reason and its field the item, and
// changes no record: the lease and GET /nodes stay at revision 1, and the
// refusal is counted and raised. A file that cannot be read fails it too,
// invalid at provisioning.file, rather than being retried.
func TestARefusedReloadFailsTheOperation(t *testing.T) {
	r := newReloader(t, siteFile)
	applied := leaseRow(t, r.h)
	writeProvisioning(t, r.path, strings.Replace(strings.Replace(siteFile2, "20s", "banana", 1), "revision: 2", "revision: 3", 1))

	ended := r.ended(t, r.reload(t).ID)
	if ended.State != apiv1.OpFailed || ended.Error == nil || ended.Error.Code != "invalid" || !strings.Contains(ended.Error.Field, "open_state.lease") {
		t.Fatalf("the refused reload's end: %s with error %+v, want failed invalid at open_state.lease", ended.State, ended.Error)
	}
	if got := leaseRow(t, r.h); got != applied {
		t.Errorf("open_state.lease after the refused reload: %s, want revision 1's %s", got, applied)
	}
	if userExists(t, r.h, "bob") {
		t.Error("user bob after the refused reload: found, want none")
	}
	if got := provisionedOf(t, r.h); got == nil || got.Revision != 1 {
		t.Errorf("GET /nodes after the refused reload: provisioned %+v, want revision 1, the last applied", got)
	}
	if got := refusedCount(t, r.h); got["invalid"] != 1 {
		t.Errorf("config_provisioning_refused_total after the refused reload: %v, want invalid once", got)
	}
	if got := healthConditions(t, r.h, "provisioning_refused"); len(got) != 1 {
		t.Errorf("GET /api/v1/health after the refused reload: provisioning_refused %+v, want one", got)
	}

	if err := os.Remove(r.path); err != nil {
		t.Fatal(err)
	}
	ended = r.ended(t, r.reload(t).ID)
	if ended.State != apiv1.OpFailed || ended.Error == nil || ended.Error.Code != "invalid" || ended.Error.Field != "provisioning.file" {
		t.Errorf("the reload of a file that cannot be read: %s with error %+v, want failed invalid at provisioning.file", ended.State, ended.Error)
	}
}

// A reload of a file giving a user uid 4294967295, or a group gid
// 4294967295, (uid_t)-1, ends failed invalid at that item, and every record
// stays as revision 1 left it: no bob, the lease unchanged and GET /nodes at
// revision 1.
func TestAReloadNamingNoIDIsRefused(t *testing.T) {
	file := strings.Replace(siteFile2, "20s", "30s", 1)
	for _, tc := range []struct {
		name, file, field string
	}{
		{"uid", strings.Replace(file, "bob: {}", "bob: {uid: 4294967295}", 1), "users.bob"},
		{"gid", file + "groups:\n  staff: {gid: 4294967295}\n", "groups.staff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReloader(t, siteFile)
			applied := leaseRow(t, r.h)
			writeProvisioning(t, r.path, tc.file)

			ended := r.ended(t, r.reload(t).ID)
			if ended.State != apiv1.OpFailed || ended.Error == nil || ended.Error.Code != "invalid" || ended.Error.Field != tc.field {
				t.Fatalf("the reload naming %s 4294967295: %s with error %+v, want failed invalid at %s", tc.name, ended.State, ended.Error, tc.field)
			}
			if userExists(t, r.h, "bob") {
				t.Error("user bob after the refused reload: found, want none")
			}
			if _, found, err := r.h.Store().ControlPlane().GroupNamed(t.Context(), "staff"); err != nil || found {
				t.Errorf("group staff after the refused reload: found %v (%v), want none", found, err)
			}
			if got := leaseRow(t, r.h); got != applied {
				t.Errorf("open_state.lease after the refused reload: %s, want revision 1's %s", got, applied)
			}
			if got := provisionedOf(t, r.h); got == nil || got.Revision != 1 {
				t.Errorf("GET /nodes after the refused reload: provisioned %+v, want revision 1, the last applied", got)
			}
		})
	}
}

// errOpWrite is the fault that fails every write of an operation's record.
var errOpWrite = errors.New("the operation's record could not be written")

// A node that applied the reload's file but could not record the
// operation's end, crashed between the two commits, resumes the operation
// once restarted over the same Badger directory, and it succeeds writing
// nothing again: its rerun of the apply adds no audit record, and the
// source's record stays as the first apply wrote it.
func TestAReloadResumedAfterACrashWritesNothingAgain(t *testing.T) {
	r := newReloader(t, siteFile, nodetest.Faults())
	writeProvisioning(t, r.path, siteFile2)
	op := r.reload(t)
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpSet, Key: keys.Describe([]byte{keys.KindOP}) + "‖*",
		Action: sim.FaultAction{Err: errOpWrite}})
	if err != nil {
		t.Fatal(err)
	}
	r.h.KV().SetFault(sched)
	r.until(t, "the reload's apply committed", func() bool { return userExists(t, r.h, "bob") })
	if got := r.operation(t, op.ID); got.State != apiv1.OpPending {
		t.Fatalf("the reload with its end's write failing: %s, want pending, its end unrecorded", got.State)
	}
	applied, src := len(actorAudits(t, r.h, r.who)), sourceRecord(t, r.h, "site")
	if applied == 0 || src.Revision != 2 {
		t.Fatalf("the reload's apply before the crash: %d audit records of the admin's, source at revision %d; want records and revision 2", applied, src.Revision)
	}

	r.h.Crash(t)
	r.start(t)
	if got := r.ended(t, op.ID); got.State != apiv1.OpSucceeded {
		t.Fatalf("the resumed reload's end: %s (error %+v), want succeeded", got.State, got.Error)
	}
	if got := len(actorAudits(t, r.h, r.who)); got != applied {
		t.Errorf("the reload's audit records once resumed: %d, want the %d of its one apply", got, applied)
	}
	if got := sourceRecord(t, r.h, "site"); got != src {
		t.Errorf("the source's record once the reload resumed: %+v, want the first apply's %+v", got, src)
	}
}

// heldBound is how long a reload is given to apply while another apply holds
// the node's lock. No event marks a reload waiting on that lock, so this
// bounded wait is the assertion: a reload that does not wait applies well
// within it.
const heldBound = time.Second

// A reload waits behind an apply already running on the node: while one
// holds the lock, as a signal's apply would, the reload neither returns nor
// writes bob; once it is released, the reload applies revision 2.
func TestAReloadWaitsBehindARunningApply(t *testing.T) {
	r := newReloader(t, siteFile)
	writeProvisioning(t, r.path, siteFile2)

	release := r.h.Node().HoldApplying()
	released := false
	t.Cleanup(func() {
		if !released {
			release()
		}
	})
	done := make(chan error, 1)
	go func() { done <- r.h.Node().ReloadProvisioning(context.Background()) }()

	select {
	case err := <-done:
		t.Fatalf("ReloadProvisioning while another apply held the lock: returned %v, want it waiting for the lock", err)
	case <-time.After(heldBound):
	}
	if userExists(t, r.h, "bob") {
		t.Fatal("user bob while another apply held the lock: written, want the reload waiting")
	}

	released = true
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ReloadProvisioning once the lock was released: %v, want revision 2 applied", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ReloadProvisioning once the lock was released: not returned within 10 s")
	}
	if !userExists(t, r.h, "bob") {
		t.Error("user bob once the lock was released: none, want the file's revision 2 applied")
	}
}
